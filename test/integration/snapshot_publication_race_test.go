// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/iinputbox"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// These tests change an application row while one Advancer pass is between
// its read of the application list and a later step of that pass: the read of
// its inputs by address, the read of its snapshot cadence, the store of an
// advance result or the publication of an epoch state proof. A test transaction
// takes a lock that the pass needs. When pg_blocking_pids shows the pass waiting
// on the lock, the same transaction changes the application and commits.

const (
	// The Advancer processes an input sent in the first blocks of a
	// 20-block Authority epoch before that epoch closes.
	publicationRaceEpochLength = 20
	publicationRaceSendWindow  = 4
	publicationRaceAttempts    = 3
	publicationRacePoll        = 10 * time.Millisecond
	publicationRaceBlockPoll   = 500 * time.Millisecond
	publicationRaceWaitLimit   = 90 * time.Second
	// Bounds the lock request of the test, so that node statements queued
	// behind it do not wait for long.
	publicationRaceLockTimeout = "200ms"
	publicationRaceDMLTimeout  = "10s"
	// A held input table is released and taken again after this time when
	// the Advancer waits at another read. Advancer statements with a 2 s
	// lock_timeout then do not fail because of the hold.
	publicationRaceStepHold = 250 * time.Millisecond
	// The Advancer can store a result some milliseconds after the EVM Reader
	// stores its input, so the test looks for a new input row more often.
	advanceRaceRowPoll = time.Millisecond

	publicationStatusChangedMessage = "Application status changed before state-proof publication; discarding obsolete publication"
	publicationRemovedMessage       = "Application was removed before state-proof publication; discarding obsolete publication"
	advanceRemovedMessage           = "Application was removed before its advance result was stored; " +
		"discarding the result and closing the machine"
	advanceStatusRaceMessage = "Advance result lost an application status race; closing stale machine"
	inputReadRemovedMessage  = "Application was removed before its inputs were read; ending its pass"

	// Each iteration of the finite-loop guest takes two machine cycles. One
	// input runs for some tens of seconds on a development host: the time of
	// the operator commands and of the EVM Reader in the race.
	inputReadRaceIterations = 1 << 32
	inputReadRaceLogPoll    = 100 * time.Millisecond

	epochStatusOpen   = "OPEN"
	epochStatusClosed = "CLOSED"
)

// raceApplication is one registered application of a publication race test.
type raceApplication struct {
	name    string
	address common.Address
	id      int64
}

// publicationRace owns the database sessions of one test. observer reads in
// autocommit mode; holder runs the transaction that holds the Advancer. relay
// takes that hold over in relayHold, and the two sessions then swap roles.
type publicationRace struct {
	s        *SnapshotCadenceSuite
	observer *pgx.Conn
	holder   *pgx.Conn
	relay    *pgx.Conn
	app      raceApplication
	control  raceApplication
}

// publicationHold describes where the test holds the Advancer pass.
type publicationHold struct {
	// lock takes the hold in a new transaction.
	lock string
	args []any
	// target recognizes the Advancer statement that must wait on the hold.
	target func(query string) bool
	// before recognizes a statement that the pass runs before target. The
	// hold is released at once when one waits, so that the pass gets to target.
	before func(query string) bool
	// step releases the hold and takes it again after this time when target
	// does not wait. Zero keeps the hold until target waits.
	step time.Duration
}

type rowQueryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// UpdateEpochInputsProcessed locks the application row with this statement.
// No other node statement reads template_hash with FOR NO KEY UPDATE.
func isPublicationLockQuery(query string) bool {
	return strings.Contains(query, "FOR NO KEY UPDATE") && strings.Contains(query, "template_hash")
}

// StoreAdvanceResult locks the application row with this statement. No other
// node statement reads application.processed_inputs with FOR NO KEY UPDATE.
func isAdvanceStoreLockQuery(query string) bool {
	return strings.Contains(query, "FOR NO KEY UPDATE") && strings.Contains(query, "application.processed_inputs")
}

// SnapshotAtOrBefore is the boundary read of captureEpochBoundary. It runs
// after the state proof and before the publication lock.
func isBoundaryReadQuery(query string) bool {
	return strings.Contains(query, "SELECT index, epoch_index, snapshot_uri, machine_hash")
}

// SnapshotReleaseReference is the retention read of a pass. The Advancer runs
// it for each application of its list before stepApp reads the epochs and the
// inputs of that application by its address. No other node statement selects
// these columns of the subquery ref.
func isReleaseReferenceQuery(query string) bool {
	return strings.Contains(query, "SELECT ref.input_index_upper_bound, ref.index, ref.machine_hash")
}

// WithSnapshotReferences and ReleaseSnapshots run these statements with a
// 2 s lock_timeout. The hold is released at once when one of them waits.
func isTimedSnapshotQuery(query string) bool {
	return strings.Contains(query, "FOR SHARE") ||
		strings.Contains(query, "status = 'OK' FOR NO KEY UPDATE") ||
		strings.Contains(query, "SELECT index, snapshot_uri FROM input")
}

// applicationRowHold takes FOR SHARE on the application row. The snapshot
// catalog lock of the pass (also FOR SHARE) does not wait on it; the advance
// result lock and the publication lock (FOR NO KEY UPDATE) do.
func (race *publicationRace) applicationRowHold(target func(query string) bool) publicationHold {
	return publicationHold{
		lock:   `SELECT id FROM application WHERE id = $1 FOR SHARE`,
		args:   []any{race.app.id},
		target: target,
	}
}

// advanceStoreHold makes the advance result lock wait. A pass publishes a
// closed epoch before it advances the inputs of the next epoch, so the hold
// lets that publication lock go first.
func (race *publicationRace) advanceStoreHold() publicationHold {
	hold := race.applicationRowHold(isAdvanceStoreLockQuery)
	hold.before = isPublicationLockQuery
	return hold
}

// releaseReadHold makes the retention read of a pass wait. The pass has read
// the application list and has not read epochs or inputs by address yet. The
// retention read also reads the epoch table, but the EVM Reader closes an
// epoch with the application row locked and no input write. A hold on the
// epoch table could then make the removal in the holder wait on that row lock
// while the EVM Reader waits on the hold.
func (race *publicationRace) releaseReadHold() publicationHold {
	return publicationHold{
		lock:   `LOCK TABLE input IN ACCESS EXCLUSIVE MODE`,
		target: isReleaseReferenceQuery,
		step:   publicationRaceStepHold,
	}
}

func newPublicationRace(s *SnapshotCadenceSuite, prefix string) *publicationRace {
	race := connectPublicationRace(s)
	race.app = race.deploy(prefix, echoTemplate())
	race.control = race.deploy(prefix+"-ctl", echoTemplate())
	// TearDownTest disables the control application. Each test cleans up
	// the application that it races.
	s.appName = race.control.name
	return race
}

// connectPublicationRace opens the database sessions of a test.
func connectPublicationRace(s *SnapshotCadenceSuite) *publicationRace {
	r := s.Require()
	dsn, err := config.GetDatabaseConnection()
	r.NoError(err)
	race := &publicationRace{s: s}
	race.observer, err = pgx.Connect(s.ctx, dsn.Raw())
	r.NoError(err)
	s.T().Cleanup(func() { _ = race.observer.Close(context.Background()) })
	race.holder, err = pgx.Connect(s.ctx, dsn.Raw())
	r.NoError(err)
	s.T().Cleanup(func() { _ = race.holder.Close(context.Background()) })
	race.relay, err = pgx.Connect(s.ctx, dsn.Raw())
	r.NoError(err)
	s.T().Cleanup(func() { _ = race.relay.Close(context.Background()) })
	return race
}

func echoTemplate() string {
	return envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
}

// of returns a copy of the race that reads the rows of another application.
func (race *publicationRace) of(app raceApplication) *publicationRace {
	view := *race
	view.app = app
	return &view
}

func (race *publicationRace) deploy(prefix, template string) raceApplication {
	s := race.s
	r := s.Require()
	name := uniqueAppName(prefix)
	address, err := deployApplication(s.ctx, name, template,
		"--salt", uniqueSalt(), "--epoch-length", strconv.Itoa(publicationRaceEpochLength))
	r.NoError(err, "deploy %s", name)
	app := raceApplication{name: name, address: common.HexToAddress(address)}
	r.NoError(race.observer.QueryRow(s.ctx, `SELECT id FROM application WHERE name = $1`, name).Scan(&app.id))
	s.T().Logf("    deployed %s at %s (id %d)", name, address, app.id)
	return app
}

// sendInputNearEpochStart sends one input in the first blocks of an epoch.
func (race *publicationRace) sendInputNearEpochStart(payload string) uint64 {
	s := race.s
	r := s.Require()
	client := newIntegrationEthClient(s.ctx, s.T())
	defer client.Close()
	for {
		block, err := client.BlockNumber(s.ctx)
		r.NoError(err)
		if block%publicationRaceEpochLength <= publicationRaceSendWindow {
			break
		}
		select {
		case <-s.ctx.Done():
			r.FailNow("waiting for an epoch start", "%v", s.ctx.Err())
		case <-time.After(publicationRaceBlockPoll):
		}
	}
	index, block, err := sendInput(s.ctx, race.app.name, payload)
	r.NoError(err)
	s.T().Logf("    input %d sent to %s at block %d", index, race.app.name, block)
	return index
}

// waitForClosedEpoch waits until the input is processed and its epoch is no
// longer open. It returns the epoch index and the first status seen.
func (race *publicationRace) waitForClosedEpoch(inputIndex uint64) (uint64, string) {
	s := race.s
	r := s.Require()
	deadline := time.Now().Add(inputProcessingTimeout)
	for time.Now().Before(deadline) {
		var inputStatus, epochIndex, epochStatus string
		err := race.observer.QueryRow(s.ctx, `
			SELECT i.status::text, i.epoch_index::text, e.status::text
			FROM input i JOIN epoch e ON e.application_id = i.epoch_application_id AND e.index = i.epoch_index
			WHERE i.epoch_application_id = $1 AND i.index = $2::text::uint64`,
			race.app.id, strconv.FormatUint(inputIndex, 10)).Scan(&inputStatus, &epochIndex, &epochStatus)
		if !errors.Is(err, pgx.ErrNoRows) {
			r.NoError(err)
		}
		if err == nil && inputStatus != string(model.InputCompletionStatus_None) && epochStatus != epochStatusOpen {
			r.Equal(string(model.InputCompletionStatus_Accepted), inputStatus, "the echo application accepts each input")
			index, err := strconv.ParseUint(epochIndex, 10, 64)
			r.NoError(err)
			return index, epochStatus
		}
		time.Sleep(publicationRacePoll)
	}
	r.FailNow("input was not processed in a closed epoch", "input %d of %s", inputIndex, race.app.name)
	return 0, ""
}

// waitingQueries lists the statements of node sessions that wait on a lock of
// the holder, directly or behind another session that waits on it.
func (race *publicationRace) waitingQueries() []string {
	s := race.s
	rows, err := race.observer.Query(s.ctx, `
		WITH RECURSIVE waiting AS (
			SELECT pid, query FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
		), blocked AS (
			SELECT pid, query FROM waiting WHERE $1::int = ANY(pg_blocking_pids(pid))
			UNION
			SELECT w.pid, w.query FROM waiting w JOIN blocked b ON b.pid = ANY(pg_blocking_pids(w.pid))
		)
		SELECT query FROM blocked`, int64(race.holder.PgConn().PID()))
	s.Require().NoError(err)
	queries, err := pgx.CollectRows(rows, pgx.RowTo[string])
	s.Require().NoError(err)
	return queries
}

// holdPassBeforePublication sends inputs until the Advancer pass of a closed
// epoch waits on the hold. It returns the transaction that holds the pass and
// the epoch index. Each attempt uses a new epoch.
func (race *publicationRace) holdPassBeforePublication(hold publicationHold) (pgx.Tx, uint64) {
	s := race.s
	for attempt := 1; attempt <= publicationRaceAttempts; attempt++ {
		input := race.sendInputNearEpochStart(fmt.Sprintf("publication-race-%d", attempt))
		epoch, status := race.waitForClosedEpoch(input)
		if status != epochStatusClosed {
			s.T().Logf("    attempt %d: epoch %d was already %s; the publication finished first", attempt, epoch, status)
			continue
		}
		unpublished := func(tx pgx.Tx) bool { return race.epochStatus(tx, epoch) == epochStatusClosed }
		if tx := race.hold(hold, unpublished); tx != nil {
			s.T().Logf("    attempt %d: the Advancer pass of epoch %d waits on the hold", attempt, epoch)
			return tx, epoch
		}
		s.T().Logf("    attempt %d: the publication of epoch %d finished first", attempt, epoch)
	}
	s.Require().FailNow("no attempt held the Advancer pass before the publication")
	return nil, 0
}

// holdPassBeforeStore sends inputs until the Advancer pass waits on the hold
// before it stores the result of one of them. It returns the transaction that
// holds the pass and the index of that input.
func (race *publicationRace) holdPassBeforeStore() (pgx.Tx, uint64) {
	s := race.s
	for attempt := 1; attempt <= publicationRaceAttempts; attempt++ {
		index := race.addInput(fmt.Sprintf("advance-race-%d", attempt))
		// The EVM Reader locks the application row to store the input, so
		// the hold starts after the input row exists.
		race.waitForInputRow(index)
		unstored := func(tx pgx.Tx) bool { return race.inputStatus(tx, index) == string(model.InputCompletionStatus_None) }
		if tx := race.hold(race.advanceStoreHold(), unstored); tx != nil {
			s.T().Logf("    attempt %d: the Advancer pass waits on the hold to store input %d", attempt, index)
			return tx, index
		}
		s.T().Logf("    attempt %d: the result of input %d was stored first", attempt, index)
	}
	s.Require().FailNow("no attempt held the Advancer pass before the store of an advance result")
	return nil, 0
}

// hold returns the open transaction when the target statement waits on it,
// or nil when pending is false under the hold: the pass wrote first.
func (race *publicationRace) hold(hold publicationHold, pending func(tx pgx.Tx) bool) pgx.Tx {
	s := race.s
	r := s.Require()
	deadline := time.Now().Add(publicationRaceWaitLimit)
	for time.Now().Before(deadline) {
		tx, err := race.holder.Begin(s.ctx)
		r.NoError(err)
		_, err = tx.Exec(s.ctx, `SELECT set_config('lock_timeout', $1, true)`, publicationRaceLockTimeout)
		r.NoError(err)
		if _, err = tx.Exec(s.ctx, hold.lock, hold.args...); err != nil {
			var pgErr *pgconn.PgError
			r.True(errors.As(err, &pgErr) && pgErr.Code == "55P03", "take the hold: %v", err)
			r.NoError(tx.Rollback(s.ctx))
			continue
		}
		_, err = tx.Exec(s.ctx, `SELECT set_config('lock_timeout', $1, true)`, publicationRaceDMLTimeout)
		r.NoError(err)
		if !pending(tx) {
			r.NoError(tx.Rollback(s.ctx))
			return nil
		}
		if race.waitForTarget(hold, deadline) {
			return tx
		}
		r.NoError(tx.Rollback(s.ctx))
	}
	r.FailNow("the Advancer pass did not wait on the hold", "application %s", race.app.name)
	return nil
}

// waitForTarget reports whether the target statement waits on the hold. It
// returns false when the hold must be released first: a timed snapshot
// statement or a statement before target waits on it, or the hold step has
// passed.
func (race *publicationRace) waitForTarget(hold publicationHold, deadline time.Time) bool {
	heldSince := time.Now()
	for time.Now().Before(deadline) {
		release := hold.step > 0 && time.Since(heldSince) > hold.step
		for _, query := range race.waitingQueries() {
			if hold.target(query) {
				return true
			}
			release = release || isTimedSnapshotQuery(query) || (hold.before != nil && hold.before(query))
		}
		if release {
			return false
		}
		time.Sleep(publicationRacePoll)
	}
	return false
}

// holdBoundaryRead holds the input table from before the input of the race
// exists until the boundary read of the pass that publishes the epoch of that
// input waits on the hold. It returns the transaction that holds that pass and
// the epoch index. The publication lock of that pass starts after the holder
// commits, so it sees an application that the holder registers.
//
// The node statements that use the input table wait on the hold, among them
// the input read that the same pass runs before its boundary read. relayHold
// lets them run with no moment in which the table is free, so the boundary
// read cannot pass, however late the test reacts.
func (race *publicationRace) holdBoundaryRead() (pgx.Tx, uint64) {
	s := race.s
	r := s.Require()
	const lock = `LOCK TABLE input IN ACCESS EXCLUSIVE MODE`
	tx, locked := race.requestHold(race.holder, lock)
	r.NoError(<-locked, "take the hold")
	index := race.addInput("publication-race")
	deadline := time.Now().Add(inputProcessingTimeout)
	handovers := 0
	for {
		if epoch, held := race.heldBoundaryRead(tx, index); held {
			s.T().Logf("    the boundary read of epoch %d waits on the hold after %d handovers", epoch, handovers)
			return tx, epoch
		}
		if time.Now().After(deadline) {
			r.FailNow("the boundary read of the publication did not wait on the hold", "input %d of %s", index, race.app.name)
		}
		if len(race.waitingQueries()) > 0 {
			next := race.relayHold(tx, lock, func() bool {
				_, held := race.heldBoundaryRead(tx, index)
				return held
			})
			if next != tx {
				tx = next
				handovers++
			}
		}
		time.Sleep(publicationRacePoll)
	}
}

// heldBoundaryRead returns the epoch of the input, and whether the boundary
// read of the pass that publishes that epoch waits on the hold of tx. The
// Advancer also runs that statement for other reasons, for example when it
// creates a machine. So a waiting boundary read counts only when the input has
// a result and its epoch is CLOSED: before that, no pass can publish the epoch.
func (race *publicationRace) heldBoundaryRead(tx pgx.Tx, index uint64) (uint64, bool) {
	s := race.s
	if !slices.ContainsFunc(race.waitingQueries(), isBoundaryReadQuery) {
		return 0, false
	}
	var epoch uint64
	var inputStatus, epochStatus string
	err := tx.QueryRow(s.ctx, `
		SELECT i.epoch_index::text::bigint, i.status::text, e.status::text
		FROM input i JOIN epoch e ON e.application_id = i.epoch_application_id AND e.index = i.epoch_index
		WHERE i.epoch_application_id = $1 AND i.index = $2::text::uint64`,
		race.app.id, strconv.FormatUint(index, 10)).Scan(&epoch, &inputStatus, &epochStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false
	}
	s.Require().NoError(err)
	return epoch, inputStatus != string(model.InputCompletionStatus_None) && epochStatus == epochStatusClosed
}

// relayHold lets the statements that wait on the hold of tx run, and returns
// the transaction that holds the table after them. The relay session
// asks for the table while tx still holds it. A statement that asks for the
// table after that request waits behind it, so only the statements that
// waited before it run. When the read of the race is one of them,
// relayHold cancels the request and returns tx, which keeps the hold.
func (race *publicationRace) relayHold(tx pgx.Tx, lock string, held func() bool) pgx.Tx {
	s := race.s
	r := s.Require()
	next, locked := race.requestHold(race.relay, lock)
	race.waitForLockRequest(race.relay, locked)
	if held() {
		race.cancelLockRequest(race.relay, locked)
		r.NoError(next.Rollback(s.ctx))
		return tx
	}
	r.NoError(tx.Rollback(s.ctx))
	r.NoError(<-locked, "take the hold over")
	race.holder, race.relay = race.relay, race.holder
	return next
}

// requestHold begins a transaction in conn and requests the table lock.
// The channel receives the result of that request. The request waits for the
// hold of the test and for the node statements that use the table before it,
// so it has the DML lock_timeout.
func (race *publicationRace) requestHold(conn *pgx.Conn, lock string) (pgx.Tx, <-chan error) {
	s := race.s
	r := s.Require()
	tx, err := conn.Begin(s.ctx)
	r.NoError(err)
	_, err = tx.Exec(s.ctx, `SELECT set_config('lock_timeout', $1, true)`, publicationRaceDMLTimeout)
	r.NoError(err)
	locked := make(chan error, 1)
	go func() {
		_, err := tx.Exec(s.ctx, lock)
		locked <- err
	}()
	return tx, locked
}

// waitForLockRequest waits until the lock request of conn is in the lock
// queue of the table.
func (race *publicationRace) waitForLockRequest(conn *pgx.Conn, locked <-chan error) {
	s := race.s
	for {
		var waiting bool
		s.Require().NoError(race.observer.QueryRow(s.ctx,
			`SELECT EXISTS (SELECT FROM pg_stat_activity WHERE pid = $1::int AND wait_event_type = 'Lock')`,
			int64(conn.PgConn().PID())).Scan(&waiting))
		if waiting {
			return
		}
		select {
		case err := <-locked:
			s.Require().FailNow("the lock request of the relay session ended while the hold was held", "%v", err)
		case <-time.After(publicationRacePoll):
		}
	}
}

// cancelLockRequest cancels the lock request of conn, which waits while the
// hold is held, and waits for the end of that request.
func (race *publicationRace) cancelLockRequest(conn *pgx.Conn, locked <-chan error) {
	s := race.s
	r := s.Require()
	var canceled bool
	r.NoError(race.observer.QueryRow(s.ctx, `SELECT pg_cancel_backend($1::int)`, int64(conn.PgConn().PID())).Scan(&canceled))
	r.True(canceled, "cancel the lock request of the relay session")
	err := <-locked
	var pgErr *pgconn.PgError
	r.True(errors.As(err, &pgErr) && pgErr.Code == "57014", "the lock request of the relay session must end canceled: %v", err)
}

func (race *publicationRace) epochStatus(q rowQueryer, epoch uint64) string {
	var status string
	race.s.Require().NoError(q.QueryRow(race.s.ctx,
		`SELECT status::text FROM epoch WHERE application_id = $1 AND index = $2::text::uint64`,
		race.app.id, strconv.FormatUint(epoch, 10)).Scan(&status))
	return status
}

// inputStatus returns the completion status of an input, or "" when its row
// does not exist.
func (race *publicationRace) inputStatus(q rowQueryer, index uint64) string {
	var status string
	err := q.QueryRow(race.s.ctx,
		`SELECT status::text FROM input WHERE epoch_application_id = $1 AND index = $2::text::uint64`,
		race.app.id, strconv.FormatUint(index, 10)).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	race.s.Require().NoError(err)
	return status
}

// addInput submits an input without waiting for its receipt and returns its
// index. The CLI send returns after the receipt, often after the Advancer
// stored the result.
func (race *publicationRace) addInput(payload string) uint64 {
	s := race.s
	r := s.Require()
	client := newIntegrationEthClient(s.ctx, s.T())
	defer client.Close()
	inputBox := inputBoxAddress(s.T())
	index := inputBoxInputCount(s.ctx, s.T(), client, inputBox, race.app.address)
	binding, err := iinputbox.NewIInputBox(inputBox, client)
	r.NoError(err)
	opts := transactorForMnemonicIndex(s.ctx, s.T(), client, integrationCLIAccountIndex)
	_, err = binding.AddInput(opts, race.app.address, []byte(payload))
	r.NoError(err)
	s.T().Logf("    input %d submitted to %s", index, race.app.name)
	return index
}

// waitForInputRow waits until the EVM Reader stores the input.
func (race *publicationRace) waitForInputRow(index uint64) {
	deadline := time.Now().Add(inputProcessingTimeout)
	for race.inputStatus(race.observer, index) == "" {
		if time.Now().After(deadline) {
			race.s.Require().FailNow("the EVM Reader did not store the input", "input %d of %s", index, race.app.name)
		}
		time.Sleep(advanceRaceRowPoll)
	}
}

// processedInputs returns the input cursor of the application.
func (race *publicationRace) processedInputs(q rowQueryer) uint64 {
	var cursor uint64
	race.s.Require().NoError(q.QueryRow(race.s.ctx,
		`SELECT processed_inputs::text::bigint FROM application WHERE id = $1`, race.app.id).Scan(&cursor))
	return cursor
}

// resultRows counts the outputs and reports stored for an input.
func (race *publicationRace) resultRows(index uint64) int64 {
	var count int64
	race.s.Require().NoError(race.observer.QueryRow(race.s.ctx, `
		SELECT (SELECT count(*) FROM output WHERE input_epoch_application_id = $1 AND input_index = $2::text::uint64)
		     + (SELECT count(*) FROM report WHERE input_epoch_application_id = $1 AND input_index = $2::text::uint64)`,
		race.app.id, strconv.FormatUint(index, 10)).Scan(&count))
	return count
}

// epochRows returns the epoch and its inputs as JSON without updated_at. The
// publication writes the proof to the epoch and the boundary to an input.
func (race *publicationRace) epochRows(q rowQueryer, epoch uint64) string {
	var rows string
	race.s.Require().NoError(q.QueryRow(race.s.ctx, `
		SELECT jsonb_build_object(
			'epoch', (SELECT to_jsonb(e) - 'updated_at' FROM epoch e
				WHERE e.application_id = $1 AND e.index = $2::text::uint64),
			'inputs', (SELECT coalesce(jsonb_agg(to_jsonb(i) - 'updated_at' ORDER BY i.index), '[]'::jsonb) FROM input i
				WHERE i.epoch_application_id = $1 AND i.epoch_index = $2::text::uint64))::text`,
		race.app.id, strconv.FormatUint(epoch, 10)).Scan(&rows))
	return rows
}

// registrationRows returns the rows that a registration creates, as JSON
// without updated_at.
func (race *publicationRace) registrationRows(q rowQueryer, appID int64) string {
	var rows string
	race.s.Require().NoError(q.QueryRow(race.s.ctx, `
		SELECT jsonb_build_object(
			'application', (SELECT to_jsonb(a) - 'updated_at' FROM application a WHERE a.id = $1),
			'execution_parameters', (SELECT to_jsonb(p) - 'updated_at' FROM execution_parameters p WHERE p.application_id = $1)
		)::text`,
		appID).Scan(&rows))
	return rows
}

// dependentRows counts the rows of every other table that has an application
// column, except the tables named in skip, and returns the nonzero counts.
func (race *publicationRace) dependentRows(appID int64, skip ...string) map[string]int64 {
	s := race.s
	r := s.Require()
	rows, err := race.observer.Query(s.ctx, `
		SELECT c.table_name::text, c.column_name::text FROM information_schema.columns c
		JOIN information_schema.tables t ON t.table_schema = c.table_schema AND t.table_name = c.table_name
		WHERE c.table_schema = 'public' AND t.table_type = 'BASE TABLE' AND c.table_name <> 'application'
		  AND c.column_name IN ('application_id', 'epoch_application_id', 'input_epoch_application_id')
		ORDER BY 1, 2`)
	r.NoError(err)
	type column struct{ table, name string }
	columns, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (column, error) {
		var c column
		return c, row.Scan(&c.table, &c.name)
	})
	r.NoError(err)
	r.NotEmpty(columns)
	counts := map[string]int64{}
	for _, c := range columns {
		if slices.Contains(skip, c.table) {
			continue
		}
		var count int64
		query := fmt.Sprintf("SELECT count(*) FROM %s WHERE %s = $1",
			pgx.Identifier{"public", c.table}.Sanitize(), pgx.Identifier{c.name}.Sanitize())
		r.NoError(race.observer.QueryRow(s.ctx, query, appID).Scan(&count))
		if count != 0 {
			counts[c.table+"."+c.name] = count
		}
	}
	return counts
}

// requireControlInputProcessed sends an input to the control application and
// waits for its result. The Advancer runs one pass at a time, so the result
// also shows that the held pass has ended and that the node still advances.
func (race *publicationRace) requireControlInputProcessed() {
	s := race.s
	r := s.Require()
	index, _, err := sendInput(s.ctx, race.control.name, "after-publication-race")
	r.NoError(err)
	ctx, cancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
	defer cancel()
	input, err := waitForInputProcessed(ctx, s.T(), race.control.name, index)
	r.NoError(err, "the node must process an input of another application after the race")
	r.Equal(model.InputCompletionStatus_Accepted, input.Status)
}

func (race *publicationRace) requireNodeRunning() {
	if checker, ok := sharedNode.(nodeExitChecker); ok {
		race.s.Require().NoError(checker.exitedProcessError(), "the node process must keep running")
	}
}

// passLog matches the Advancer line that names this application.
func (race *publicationRace) passLog(message string) *regexp.Regexp {
	return regexp.MustCompile(regexp.QuoteMeta(message) + `.* application=` + regexp.QuoteMeta(race.app.name) + `(\s|$)`)
}

// nodeLogLines returns the node log lines at or after since that keep is true
// for, without ANSI sequences.
func (race *publicationRace) nodeLogLines(since time.Time, keep func(line string) bool) []string {
	s := race.s
	path := os.Getenv("CARTESI_TEST_NODE_LOG_FILE")
	s.Require().NotEmpty(path, "CARTESI_TEST_NODE_LOG_FILE must name the node log")
	file, err := os.Open(path) //nolint:gosec // The test harness owns this log and supplies its path.
	s.Require().NoError(err)
	defer file.Close()
	var lines []string
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024) // the log checker limits
	for scanner.Scan() {
		line := stripANSI(scanner.Text())
		if ts, ok := parseLogTimestamp(line); ok && ts.Before(since) {
			continue
		}
		if keep(line) {
			lines = append(lines, line)
		}
	}
	s.Require().NoError(scanner.Err())
	return lines
}

// countPassLog counts the Advancer lines at want that name this application.
func (race *publicationRace) countPassLog(since time.Time, want LogLevel, message string) int {
	pattern := race.passLog(message)
	return len(race.nodeLogLines(since, func(line string) bool {
		level, ok := parseLogLevel(line)
		return ok && level == want && pattern.MatchString(line)
	}))
}

func (race *publicationRace) snapshotArea(appID int64) string {
	s := race.s
	r := s.Require()
	directory := os.Getenv("CARTESI_SNAPSHOTS_DIR")
	r.NotEmpty(directory, "CARTESI_SNAPSHOTS_DIR must name the node snapshot directory")
	if !filepath.IsAbs(directory) {
		directory = filepath.Join(os.Getenv("CARTESI_TEST_NODE_WORKDIR"), directory)
	}
	var databaseID string
	r.NoError(race.observer.QueryRow(s.ctx,
		`SELECT value #>> '{}' FROM node_config WHERE key = 'snapshot_database_id'`).Scan(&databaseID))
	return filepath.Join(directory, "boundaries", databaseID, fmt.Sprintf("%d-%s", appID, race.app.address.Hex()))
}

// TestPublicationRaceDivergedStatusEndsPass stores DIVERGED while the Advancer
// pass waits for the publication lock of a closed epoch. The pass must end
// without an error, log the obsolete publication once and leave the epoch
// CLOSED without a state proof or a boundary reference.
func (s *SnapshotCadenceSuite) TestPublicationRaceDivergedStatusEndsPass() {
	r := s.Require()
	start := time.Now()
	race := newPublicationRace(s, "race-diverged")
	defer race.disable()
	s.SetExpectedLogs(s.T(), ExpectedLog{
		Pattern: race.passLog(publicationStatusChangedMessage), Level: LevelInfo, Required: true,
		Reason: "the Advancer ends the pass when the status changed before the publication",
	})

	tx, epoch := race.holdPassBeforePublication(race.applicationRowHold(isPublicationLockQuery))
	before := race.epochRows(tx, epoch)
	race.diverge(tx)
	r.NoError(tx.Commit(s.ctx))

	race.requireControlInputProcessed()
	r.Equal(1, race.countPassLog(start, LevelInfo, publicationStatusChangedMessage),
		"the pass must log the obsolete publication once")
	r.Equal(epochStatusClosed, race.epochStatus(race.observer, epoch))
	r.Equal(before, race.epochRows(race.observer, epoch),
		"a refused publication must not store a proof or a boundary reference")
	race.requireDiverged()
	race.requireNodeRunning()
}

// disable disables the raced application at the end of a test that keeps it.
func (race *publicationRace) disable() {
	if err := disableApplication(race.s.ctx, race.app.name); err != nil {
		race.s.T().Logf("warning: failed to disable %s: %v", race.app.name, err)
	}
}

// diverge stores DIVERGED in tx with the statement of UpdateApplicationStatus.
// The node writer also logs its own ERROR line, which belongs to the writer
// and is not part of these tests.
func (race *publicationRace) diverge(tx pgx.Tx) {
	s := race.s
	reason := "race test: the claim diverged during the Advancer pass"
	tag, err := tx.Exec(s.ctx, `UPDATE application SET status = 'DIVERGED', reason = $2 WHERE id = $1`,
		race.app.id, reason)
	s.Require().NoError(err)
	s.Require().EqualValues(1, tag.RowsAffected())
}

// requireDiverged checks that the raced application keeps the status DIVERGED.
func (race *publicationRace) requireDiverged() {
	var status string
	race.s.Require().NoError(race.observer.QueryRow(race.s.ctx,
		`SELECT status::text FROM application WHERE id = $1`, race.app.id).Scan(&status))
	race.s.Require().Equal(string(model.ApplicationStatus_Diverged), status)
}

// TestPublicationRaceRemovalEndsPass removes the application, as
// `app status disabled` and `app remove` do, while the Advancer pass waits for
// the publication lock. The pass must end without an error and log the
// obsolete publication once; no row of the removed application may remain.
func (s *SnapshotCadenceSuite) TestPublicationRaceRemovalEndsPass() {
	r := s.Require()
	start := time.Now()
	race := newPublicationRace(s, "race-removed")
	s.SetExpectedLogs(s.T(), ExpectedLog{
		Pattern: race.passLog(publicationRemovedMessage), Level: LevelInfo, Required: true,
		Reason: "the Advancer ends the pass when the application was removed before the publication",
	})

	tx, _ := race.holdPassBeforePublication(race.applicationRowHold(isPublicationLockQuery))
	race.removeApplication(tx)
	r.NoError(tx.Commit(s.ctx))

	race.requireControlInputProcessed()
	r.Equal(1, race.countPassLog(start, LevelInfo, publicationRemovedMessage),
		"the pass must log the obsolete publication once")
	race.requireRemoved()
	race.requireNodeRunning()
}

// removeApplication does in tx what `app status disabled` and `app remove`
// (UpdateApplicationEnabled and DeleteApplication) do.
func (race *publicationRace) removeApplication(tx pgx.Tx) {
	s := race.s
	r := s.Require()
	tag, err := tx.Exec(s.ctx, `UPDATE application SET enabled = false WHERE id = $1`, race.app.id)
	r.NoError(err)
	r.EqualValues(1, tag.RowsAffected())
	tag, err = tx.Exec(s.ctx, `DELETE FROM application WHERE id = $1 AND enabled = false`, race.app.id)
	r.NoError(err)
	r.EqualValues(1, tag.RowsAffected())
}

// requireRemoved checks that no application is registered at the address of
// the raced application and that no row of that application remains.
func (race *publicationRace) requireRemoved() {
	r := race.s.Require()
	var registered int
	r.NoError(race.observer.QueryRow(race.s.ctx, `SELECT count(*) FROM application WHERE iapplication_address = $1`,
		race.app.address.Bytes()).Scan(&registered))
	r.Zero(registered)
	r.Empty(race.dependentRows(race.app.id), "no row of the removed application may remain")
}

// TestCadenceReadRaceRemovalEndsPass deletes the application after the
// Advancer read its inputs, while the cadence lookup waits for the table lock.
func (s *SnapshotCadenceSuite) TestCadenceReadRaceRemovalEndsPass() {
	const removedMessage = "Application was removed before its snapshot cadence was read; ending its pass"
	r := s.Require()
	start := time.Now()
	race := newPublicationRace(s, "cadence-removed")
	s.SetExpectedLogs(s.T(), ExpectedLog{
		Pattern: race.passLog(removedMessage), Level: LevelInfo, Required: true,
		Reason: "the Advancer ends the pass when the application was removed before it could read the cadence",
	})

	const lock = `LOCK TABLE execution_parameters IN ACCESS EXCLUSIVE MODE`
	tx, locked := race.requestHold(race.holder, lock)
	defer func() { _ = tx.Rollback(s.ctx) }()
	r.NoError(<-locked, "take the cadence table lock")
	index := race.addInput("cadence-race")
	isCadenceRead := func(query string) bool {
		return strings.Contains(query, "coalesce(e.snapshot_gap_inputs, p.snapshot_gap_inputs)")
	}
	deadline := time.Now().Add(inputProcessingTimeout)
	for {
		waiting := race.waitingQueries()
		if slices.ContainsFunc(waiting, isCadenceRead) {
			break
		}
		if time.Now().After(deadline) {
			r.FailNow("the cadence read did not wait on the table lock", "input %d of %s", index, race.app.name)
		}
		// App list reads also need execution_parameters. Let them finish
		// while keeping the cadence read behind the next lock request.
		if len(waiting) > 0 {
			tx = race.relayHold(tx, lock, func() bool {
				return slices.ContainsFunc(race.waitingQueries(), isCadenceRead)
			})
		}
		time.Sleep(publicationRacePoll)
	}
	r.Equal(string(model.InputCompletionStatus_None), race.inputStatus(tx, index))
	race.removeApplication(tx)
	r.NoError(tx.Commit(s.ctx))

	race.requireControlInputProcessed()
	r.Equal(1, race.countPassLog(start, LevelInfo, removedMessage), "the pass must log the removal once")
	r.Zero(race.countPassLog(start, LevelInfo, "Processing input"), "the removed application's machine must not advance")
	race.requireRemoved()
	race.requireNodeRunning()
}

// TestAdvanceResultRaceRemovalEndsPass removes the application, as
// `app status disabled` and `app remove` do, while the Advancer pass waits to
// lock the application row and store the result of an input. The pass must
// discard the result without an error and log it once; the node keeps
// running and no row of the removed application may remain.
func (s *SnapshotCadenceSuite) TestAdvanceResultRaceRemovalEndsPass() {
	r := s.Require()
	start := time.Now()
	race := newPublicationRace(s, "advance-removed")
	s.SetExpectedLogs(s.T(), ExpectedLog{
		Pattern: race.passLog(advanceRemovedMessage), Level: LevelInfo, Required: true,
		Reason: "the Advancer discards the result when the application was removed before the store",
	})

	tx, _ := race.holdPassBeforeStore()
	race.removeApplication(tx)
	r.NoError(tx.Commit(s.ctx))

	race.requireControlInputProcessed()
	r.Equal(1, race.countPassLog(start, LevelInfo, advanceRemovedMessage),
		"the pass must log the discarded result once")
	race.requireRemoved()
	race.requireNodeRunning()
}

// TestAdvanceResultRaceDivergedStatusEndsPass stores DIVERGED while the
// Advancer pass waits to lock the application row and store the result of an
// input. The pass must discard the result without an error and log the lost
// race once. The input stays unprocessed and the cursor stays at that input.
func (s *SnapshotCadenceSuite) TestAdvanceResultRaceDivergedStatusEndsPass() {
	r := s.Require()
	start := time.Now()
	race := newPublicationRace(s, "advance-diverged")
	defer race.disable()
	s.SetExpectedLogs(s.T(), ExpectedLog{
		Pattern: race.passLog(advanceStatusRaceMessage), Level: LevelWarn, Required: true,
		Reason: "the Advancer discards the result when the status changed before the store",
	})

	tx, input := race.holdPassBeforeStore()
	r.Equal(input, race.processedInputs(tx), "the held input must be the next input of the cursor")
	race.diverge(tx)
	r.NoError(tx.Commit(s.ctx))

	race.requireControlInputProcessed()
	r.Equal(1, race.countPassLog(start, LevelWarn, advanceStatusRaceMessage),
		"the pass must log the lost race once")
	r.Equal(string(model.InputCompletionStatus_None), race.inputStatus(race.observer, input),
		"the discarded result must not complete the input")
	r.Equal(input, race.processedInputs(race.observer), "the discarded result must not move the cursor")
	r.Zero(race.resultRows(input), "the discarded result must not store outputs or reports")
	race.requireDiverged()
	race.requireNodeRunning()
}

// TestPublicationRaceReregisteredAddressAtLock removes application A and
// registers application B at the same address while the pass of A waits on
// its publication lock. The waiting statement
// started before B existed, so it cannot select B: the pass must find no
// application, log the removal once and leave every row of B unchanged.
func (s *SnapshotCadenceSuite) TestPublicationRaceReregisteredAddressAtLock() {
	start := time.Now()
	race := newPublicationRace(s, "race-rereg-lock")
	s.SetExpectedLogs(s.T(), ExpectedLog{
		Pattern: race.passLog(publicationRemovedMessage), Level: LevelInfo, Required: true,
		Reason: "the waiting publication lock does not see the application registered after it started",
	})
	tx, epoch := race.holdPassBeforePublication(race.applicationRowHold(isPublicationLockQuery))
	heldAt := time.Now()
	position := race.boundaryPosition(tx, epoch)
	other, registered := race.reregister(tx)
	s.Require().NoError(tx.Commit(s.ctx))

	race.requireControlInputProcessed()
	race.logPass(heldAt, position)
	s.Require().Equal(1, race.countPassLog(start, LevelInfo, publicationRemovedMessage),
		"the pass must log the obsolete publication once")
	race.requireRegistrationUnchanged(heldAt, other, registered)
}

// TestPublicationRaceReregisteredAddressBeforeLock removes application A and
// registers application B at the same address while the pass of A waits at
// its boundary read, before its publication lock. That lock selects the
// application by address and finds B. The pass must see that B is not A, log
// the removal once and leave every row of B as the registration created it.
func (s *SnapshotCadenceSuite) TestPublicationRaceReregisteredAddressBeforeLock() {
	start := time.Now()
	race := newPublicationRace(s, "race-rereg")
	s.SetExpectedLogs(s.T(), ExpectedLog{
		Pattern: race.passLog(publicationRemovedMessage), Level: LevelInfo, Required: true,
		Reason: "the publication lock finds an application with another ID at the address of the pass",
	})
	tx, epoch := race.holdBoundaryRead()
	heldAt := time.Now()
	position := race.boundaryPosition(tx, epoch)
	other, registered := race.reregister(tx)
	s.Require().NoError(tx.Commit(s.ctx))
	s.T().Logf("    removed %s (id %d) and registered %s (id %d) at %s; epoch %d, boundary position %d",
		race.app.name, race.app.id, other.name, other.id, race.app.address.Hex(), epoch, position)

	race.requireControlInputProcessed()
	race.logPass(heldAt, position)
	s.Require().Equal(1, race.countPassLog(start, LevelInfo, publicationRemovedMessage),
		"the pass must log the obsolete publication once")
	race.requireRegistrationUnchanged(heldAt, other, registered)
}

// TestInputReadRaceReregisteredAddressBeforeRead removes application A and
// registers application B at its address while the Advancer pass of A waits
// at its retention read, before it reads epochs and inputs by the address of
// A. B gets the rows that its EVM Reader stores for the chain input that A
// processed. The pass of A must read the input of B, log the removal once with
// the ID of B, log no ERROR and execute no input. B must then process that
// input with its own machine and reach the machine root that A reached.
func (s *SnapshotCadenceSuite) TestInputReadRaceReregisteredAddressBeforeRead() {
	r := s.Require()
	start := time.Now()
	// No other application of the test comes after A in the list of a pass,
	// so the pass that waits on the hold reaches A after the commit.
	race := connectPublicationRace(s)
	race.app = race.deploy("input-rereg", echoTemplate())
	s.appName = race.app.name
	index := race.sendInputNearEpochStart("input-read-race")
	epoch := race.waitForInputCompleted(index)

	open := func(tx pgx.Tx) bool { return race.epochStatus(tx, epoch) == epochStatusOpen }
	tx := race.hold(race.releaseReadHold(), open)
	r.NotNil(tx, "epoch %d of %s closed before the Advancer pass waited on the hold", epoch, race.app.name)
	heldAt := time.Now()
	stored := race.readChainRows(tx)
	other, _ := race.reregister(tx)
	race.storeChainRows(tx, other, stored)
	r.NoError(tx.Commit(s.ctx))
	s.appName = other.name
	s.T().Logf("    removed %s (id %d) and registered %s (id %d) at %s with input %d of epoch %d",
		race.app.name, race.app.id, other.name, other.id, race.app.address.Hex(), index, epoch)

	removed := regexp.MustCompile(regexp.QuoteMeta(inputReadRemovedMessage) + `.* application=` +
		regexp.QuoteMeta(race.app.name) + `\s.*\binput_application_id=` + strconv.FormatInt(other.id, 10) + `(\s|$)`)
	s.SetExpectedLogs(s.T(), ExpectedLog{
		Pattern: removed, Level: LevelInfo, Required: true,
		Reason: "the pass of A reads the input of B at the address of A",
	})
	_, err := runCLI(s.ctx, "app", "status", other.name, "enabled", "--yes")
	r.NoError(err)

	// B gets its machine in a later step than the held pass of A.
	ctx, cancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
	defer cancel()
	processed, err := waitForInputProcessed(ctx, s.T(), other.name, index)
	r.NoError(err, "B must process its input")
	race.logInputReadPass(heldAt)

	r.Empty(race.nodeLogLines(start, func(line string) bool {
		level, ok := parseLogLevel(line)
		return ok && level == LevelError
	}), "the pass of the removed application must not log an ERROR")
	r.Len(race.nodeLogLines(start, removed.MatchString), 1, "the pass of A must log the removal once, with the ID of B")
	r.Zero(race.countPassLog(heldAt, LevelInfo, "Processing input"), "the machine of A must not execute an input of B")

	b := race.of(other)
	r.Equal(1, b.countPassLog(heldAt, LevelInfo, "Creating new machine instance"), "B must get its own machine")
	r.Equal(1, b.countPassLog(heldAt, LevelInfo, "Processing input finished"), "the machine of B must execute its input once")
	r.Equal(model.InputCompletionStatus_Accepted, processed.Status, "the echo application accepts each input")
	r.Equal(stored.machineHash, b.inputMachineHash(index),
		"the machine of B must reach the root that the machine of A reached for the same chain input")
	r.Equal(index+1, b.processedInputs(race.observer))
	var status string
	r.NoError(race.observer.QueryRow(s.ctx, `SELECT status::text FROM application WHERE id = $1`, other.id).Scan(&status))
	r.Equal(string(model.ApplicationStatus_OK), status)
	race.requireNodeRunning()
}

// waitForInputCompleted waits until the Advancer stores the result of the
// input and returns the index of its epoch.
func (race *publicationRace) waitForInputCompleted(index uint64) uint64 {
	deadline := time.Now().Add(inputProcessingTimeout)
	for {
		status := race.inputStatus(race.observer, index)
		if status != "" && status != string(model.InputCompletionStatus_None) {
			break
		}
		if time.Now().After(deadline) {
			race.s.Require().FailNow("the Advancer did not process the input", "input %d of %s", index, race.app.name)
		}
		time.Sleep(publicationRacePoll)
	}
	var epoch uint64
	race.s.Require().NoError(race.observer.QueryRow(race.s.ctx, `SELECT epoch_index::text::bigint FROM input
		WHERE epoch_application_id = $1 AND index = $2::text::uint64`,
		race.app.id, strconv.FormatUint(index, 10)).Scan(&epoch))
	return epoch
}

// chainRows are the epoch and input rows that the EVM Reader stored for the
// chain input of the raced application, its input cursor and the machine root
// after that input.
type chainRows struct {
	epochs, inputs, inputCursor string
	machineHash                 string
}

// readChainRows reads the chain rows of the raced application in tx. The
// race sends one input, so the application has one epoch and one input.
func (race *publicationRace) readChainRows(tx pgx.Tx) chainRows {
	r := race.s.Require()
	var rows chainRows
	var epochs, inputs int
	r.NoError(tx.QueryRow(race.s.ctx, `
		SELECT (SELECT jsonb_agg(to_jsonb(e)) FROM epoch e WHERE e.application_id = a.id)::text,
		       (SELECT count(*) FROM epoch e WHERE e.application_id = a.id),
		       (SELECT jsonb_agg(to_jsonb(i)) FROM input i WHERE i.epoch_application_id = a.id)::text,
		       (SELECT count(*) FROM input i WHERE i.epoch_application_id = a.id),
		       (SELECT encode(i.machine_hash, 'hex') FROM input i WHERE i.epoch_application_id = a.id),
		       a.last_input_check_block::text
		FROM application a WHERE a.id = $1`, race.app.id).
		Scan(&rows.epochs, &epochs, &rows.inputs, &inputs, &rows.machineHash, &rows.inputCursor))
	r.Equal(1, epochs)
	r.Equal(1, inputs)
	return rows
}

// storeChainRows stores in tx for other the rows that its EVM Reader stores
// for the same chain input (CreateEpochsAndInputs): the epoch with its block
// and input bounds, its status and its virtual index, the input unprocessed,
// and the input cursor after that input. The EVM Reader of other then goes on
// from that cursor and does not store the input again.
func (race *publicationRace) storeChainRows(tx pgx.Tx, other raceApplication, rows chainRows) {
	s := race.s
	r := s.Require()
	tag, err := tx.Exec(s.ctx, `
		INSERT INTO epoch (application_id, index, first_block, last_block, input_index_lower_bound,
			input_index_upper_bound, tournament_address, status, virtual_index)
		SELECT $2, e.index, e.first_block, e.last_block, e.input_index_lower_bound,
			e.input_index_upper_bound, e.tournament_address, e.status, e.virtual_index
		FROM jsonb_populate_recordset(NULL::epoch, $1::jsonb) e`, rows.epochs, other.id)
	r.NoError(err)
	r.EqualValues(1, tag.RowsAffected())
	tag, err = tx.Exec(s.ctx, `
		INSERT INTO input (epoch_application_id, epoch_index, index, block_number, raw_data, status,
			transaction_hash, log_index)
		SELECT $2, i.epoch_index, i.index, i.block_number, i.raw_data, 'NONE', i.transaction_hash, i.log_index
		FROM jsonb_populate_recordset(NULL::input, $1::jsonb) i`, rows.inputs, other.id)
	r.NoError(err)
	r.EqualValues(1, tag.RowsAffected())
	tag, err = tx.Exec(s.ctx, `UPDATE application SET last_input_check_block = $2::text::uint64 WHERE id = $1`,
		other.id, rows.inputCursor)
	r.NoError(err)
	r.EqualValues(1, tag.RowsAffected())
}

// inputMachineHash returns the machine root stored with the result of an input.
func (race *publicationRace) inputMachineHash(index uint64) string {
	var hash string
	race.s.Require().NoError(race.observer.QueryRow(race.s.ctx, `SELECT encode(machine_hash, 'hex') FROM input
		WHERE epoch_application_id = $1 AND index = $2::text::uint64`,
		race.app.id, strconv.FormatUint(index, 10)).Scan(&hash))
	return hash
}

// logInputReadPass reports the Advancer lines that name the raced application
// at or after since.
func (race *publicationRace) logInputReadPass(since time.Time) {
	for _, line := range race.nodeLogLines(since, func(line string) bool {
		return strings.Contains(line, "service=advancer") && strings.Contains(line, race.app.name)
	}) {
		race.s.T().Logf("    pass of %s: %s", race.app.name, line)
	}
}

func (race *publicationRace) boundaryPosition(tx pgx.Tx, epoch uint64) uint64 {
	var position uint64
	race.s.Require().NoError(tx.QueryRow(race.s.ctx, `SELECT input_index_upper_bound::text::bigint FROM epoch
		WHERE application_id = $1 AND index = $2::text::uint64`, race.app.id, strconv.FormatUint(epoch, 10)).Scan(&position))
	return position
}

// reregister removes the raced application A in tx and registers application
// B at its address as `app register --enable=false` (CreateApplication) does:
// the contract data of the address, zero cursors, status OK and the
// execution parameters of A. It returns B and its registration rows.
func (race *publicationRace) reregister(tx pgx.Tx) (raceApplication, string) {
	s := race.s
	r := s.Require()
	var registration, parameters string
	r.NoError(tx.QueryRow(s.ctx, `SELECT to_jsonb(a)::text FROM application a WHERE id = $1`, race.app.id).Scan(&registration))
	r.NoError(tx.QueryRow(s.ctx, `SELECT to_jsonb(p)::text FROM execution_parameters p WHERE application_id = $1`,
		race.app.id).Scan(&parameters))
	race.removeApplication(tx)

	other := raceApplication{name: race.app.name + "-b", address: race.app.address}
	r.NoError(tx.QueryRow(s.ctx, `
		INSERT INTO application (name, iapplication_address, iconsensus_address, iinputbox_address, template_hash,
			template_uri, epoch_length, claim_staging_period, withdrawal_guardian, withdrawal_log2_leaves_per_account,
			withdrawal_log2_max_num_of_accounts, withdrawal_accounts_drive_start_index, withdrawal_output_builder,
			consensus_type, enabled, status, iinputbox_block, last_epoch_check_block, last_input_check_block,
			last_output_check_block, last_tournament_check_block, last_foreclose_check_block,
			last_accounts_drive_proved_check_block, last_withdrawal_check_block, processed_inputs)
		SELECT $2, a.iapplication_address, a.iconsensus_address, a.iinputbox_address, a.template_hash,
			a.template_uri, a.epoch_length, a.claim_staging_period, a.withdrawal_guardian, a.withdrawal_log2_leaves_per_account,
			a.withdrawal_log2_max_num_of_accounts, a.withdrawal_accounts_drive_start_index, a.withdrawal_output_builder,
			a.consensus_type, false, 'OK', a.iinputbox_block, 0, 0, 0, 0, 0, 0, 0, 0
		FROM jsonb_populate_record(NULL::application, $1::jsonb) a
		RETURNING id`, registration, other.name).Scan(&other.id))
	_, err := tx.Exec(s.ctx, `INSERT INTO execution_parameters
		SELECT (jsonb_populate_record(NULL::execution_parameters, $1::jsonb || jsonb_build_object('application_id', $2::int))).*`,
		parameters, other.id)
	r.NoError(err)
	return other, race.registrationRows(tx, other.id)
}

// logPass reports the Advancer lines of the pass of A and whether that pass
// published a boundary image in the snapshot area of A after the removal.
func (race *publicationRace) logPass(since time.Time, position uint64) {
	s := race.s
	for _, line := range race.nodeLogLines(since, func(line string) bool {
		return strings.Contains(line, "service=advancer") && strings.Contains(line, race.app.name)
	}) {
		s.T().Logf("    pass of %s: %s", race.app.name, line)
	}
	if _, err := os.Stat(filepath.Join(race.snapshotArea(race.app.id), strconv.FormatUint(position, 10))); err == nil {
		s.T().Logf("    the pass published the boundary image of %s after its removal", race.app.name)
	}
}

// requireRegistrationUnchanged checks that no row or image of B came from the
// pass of A. B is disabled, so B's own processing cannot write or hide them.
func (race *publicationRace) requireRegistrationUnchanged(since time.Time, other raceApplication, registered string) {
	r := race.s.Require()
	r.Empty(race.nodeLogLines(since, func(line string) bool {
		return strings.Contains(line, "application="+other.name)
	}), "no service may process the disabled application B")
	r.Equal(registered, race.registrationRows(race.observer, other.id),
		"the pass of A must not change the registration of B")
	r.Empty(race.dependentRows(other.id, "execution_parameters"),
		"the pass of A must not store an epoch, input, output, report or proof for B")
	r.NoDirExists(race.snapshotArea(other.id), "the pass of A must not publish an image for B")
	race.requireNodeRunning()
}

// TestInputReadRaceReregisteredAddressEndsPass removes application A and
// registers application B at its address with the CLI while the Advancer
// executes a long input of an application that comes before A in the same
// pass. B's input is stored before the pass reaches A, so the inputs that the
// pass reads at the address of A belong to B. The pass of A must log the
// removal once with the ID of B, log no ERROR and execute no input. B must
// then process its input with its own machine.
func (s *SnapshotCadenceSuite) TestInputReadRaceReregisteredAddressEndsPass() {
	r := s.Require()
	start := time.Now()
	guest := filepath.Join(s.T().TempDir(), "finite-loop")
	buildFiniteLoopGuest(s.ctx, s.T(), guest, inputReadRaceIterations)

	race := connectPublicationRace(s)
	// The Advancer handles the applications of a pass in ID order.
	long := race.of(race.deploy("input-race-long", guest))
	defer long.disable()
	race.app = race.deploy("input-race-a", echoTemplate())
	s.appName = race.app.name
	// A has a machine before the long input arrives, so A is in its pass.
	race.waitForLog(start, race.passLog("Creating new machine instance"))
	longIndex, _, err := sendInput(s.ctx, long.app.name, "long")
	r.NoError(err)
	long.waitForLog(start, long.passLog("Processing input"))

	r.NoError(disableApplication(s.ctx, race.app.name))
	r.NoError(removeApplication(s.ctx, race.app.name))
	other := raceApplication{name: uniqueAppName("input-race-b"), address: race.app.address}
	r.NoError(registerApplication(s.ctx, other.name, other.address.Hex(), echoTemplate()))
	s.appName = other.name
	r.NoError(race.observer.QueryRow(s.ctx, `SELECT id FROM application WHERE name = $1`, other.name).Scan(&other.id))
	removed := regexp.MustCompile(regexp.QuoteMeta(inputReadRemovedMessage) + `.* application=` +
		regexp.QuoteMeta(race.app.name) + `\s.*\binput_application_id=` + strconv.FormatInt(other.id, 10) + `(\s|$)`)
	s.SetExpectedLogs(s.T(), ExpectedLog{
		Pattern: removed, Level: LevelInfo, Required: true, ExactlyOnce: true,
		Reason: "the pass of A reads the inputs of B at the address of A",
	})
	index, _, err := sendInput(s.ctx, other.name, "for-b")
	r.NoError(err)
	b := race.of(other)
	b.waitForInputRow(index)
	r.Equal(string(model.InputCompletionStatus_None), long.inputStatus(race.observer, longIndex),
		"the long input must still run when B's input is stored; the pass reached A first")

	ctx, cancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
	defer cancel()
	processed, err := waitForInputProcessed(ctx, s.T(), other.name, index)
	r.NoError(err, "B must process its input")
	r.Equal(model.InputCompletionStatus_Accepted, processed.Status)
	r.Equal(string(model.InputCompletionStatus_Accepted), long.inputStatus(race.observer, longIndex))

	r.Empty(race.nodeLogLines(start, func(line string) bool {
		level, ok := parseLogLevel(line)
		return ok && level == LevelError
	}), "the pass of the removed application must not log an ERROR")
	r.Len(race.nodeLogLines(start, removed.MatchString), 1, "the pass of A must log the removal once, with the ID of B")
	r.Zero(race.countPassLog(start, LevelInfo, "Processing input"), "the machine of A must not execute an input of B")
	r.Equal(1, b.countPassLog(start, LevelInfo, "Creating new machine instance"), "B must get its own machine")
	r.NotZero(b.countPassLog(start, LevelInfo, "Processing input"), "the machine of B must execute its input")
	r.Equal(index+1, b.processedInputs(race.observer))
	var status string
	r.NoError(race.observer.QueryRow(s.ctx, `SELECT status::text FROM application WHERE id = $1`, other.id).Scan(&status))
	r.Equal(string(model.ApplicationStatus_OK), status)
	race.requireNodeRunning()
}

// waitForLog waits until a node log line at or after since matches pattern.
func (race *publicationRace) waitForLog(since time.Time, pattern *regexp.Regexp) {
	deadline := time.Now().Add(publicationRaceWaitLimit)
	for len(race.nodeLogLines(since, pattern.MatchString)) == 0 {
		if time.Now().After(deadline) {
			race.s.Require().FailNow("the node did not log the expected line", "%s", pattern)
		}
		time.Sleep(inputReadRaceLogPoll)
	}
}
