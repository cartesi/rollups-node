// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// sealNoticeInterval is the repeat interval of the PRT protection notices
// (publicationWarningInterval in internal/prt).
const sealNoticeInterval = 30 * time.Second

// The node joined the root of epoch 1 and stored the join. Then the epoch list
// fails while the seal read still shows that root. The local result is unknown,
// so it cannot prove a delay, also when the policy head alone is more than G
// blocks after the anchor of the root. The backlog line stays DEBUG with
// epoch_status=unavailable and the discovery alert shows the failed read. When
// the list recovers, the joined epoch gives no backlog line.
func (s *EchoPrtSuite) TestJoinedSealStaysQuietWhileEpochListFails() {
	ctx, t, r := s.ctx, s.T(), s.Require()
	policy, err := config.GetBlockchainDefaultBlock()
	r.NoError(err)
	name, endpoint, repo, app, control := s.prepareSealDiagnosticApplication(policy)
	database := pgx.Identifier{control.Config().Database}.Sanitize()
	_, err = control.Exec(ctx, "ALTER DATABASE "+database+" SET lock_timeout = '250ms'")
	r.NoError(err)
	s.SetExpectedLogs(t, anvilBlockOutOfRangeAllowlist,
		ExpectedLog{Pattern: regexp.MustCompile(`canceling statement due to lock timeout`), Level: LevelError})
	startSharedNodeWithEnv(t, config.DATABASE_CONNECTION+"="+endpoint, config.SNAPSHOTS_DIR+"="+t.TempDir(),
		config.LOG_LEVEL_PRT+"=debug")
	s.appName = name
	defer func() { s.appName = "" }()

	// The service sees the new root while the list fails. Its first pass with a
	// readable list captures the anchor F (a seal new to a running service).
	successor := s.sealSuccessorWhileEpochListFails(repo, app, control, policy, 0)
	released := time.Now()
	r.NoError(successor.lock.Commit(ctx))
	joined := s.waitForRecoveryFixtureCommitment(repo, policy, 1)
	r.Equal(successor.root, joined.Address, "the node joins the root of epoch 1")
	var epoch *model.Epoch
	stored, stopStored := context.WithTimeout(ctx, time.Minute)
	defer stopStored()
	r.NoError(pollUntil(stored, time.Second, func() (bool, error) {
		if _, finalityErr := advanceFixtureFinality(stored, s.ethClient, policy); finalityErr != nil {
			return false, finalityErr
		}
		var readErr error
		epoch, readErr = repo.GetEpoch(stored, name, 1)
		return epoch != nil && epoch.SubmittedAtBlock != nil, readErr
	}), "the observer stores the join locator of epoch 1")
	r.NotNil(epoch.Commitment)
	r.NotNil(epoch.SubmittedTransactionHash)
	r.Equal(&successor.root, epoch.TournamentAddress)
	// The node observed the root before it stored the join, so F is at most
	// this latest block.
	latestAtJoin, err := s.ethClient.BlockNumber(ctx)
	r.NoError(err)
	r.GreaterOrEqual(latestAtJoin, *epoch.SubmittedAtBlock)
	anchorEvidence := "none"
	for _, line := range readSealBacklogLines(t, released, name, 1, successor.root) {
		if line.latest != nil {
			anchorEvidence = fmt.Sprintf("%s P=%d latest_block=%d", line.level, line.head, *line.latest)
			break
		}
	}
	t.Logf("%s: E1 root=%s S=%d G=%d C=%d join block=%d tx=%s commitment=%s status=%s latest at join=%d first backlog after anchor=%s",
		policy, successor.root, successor.start, successor.budget, successor.close, *epoch.SubmittedAtBlock,
		epoch.SubmittedTransactionHash, epoch.Commitment, epoch.Status, latestAtJoin, anchorEvidence)

	// The policy alone shows more than G blocks after any anchor of the root.
	const margin = 5
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, latestAtJoin+successor.budget+margin+1))
	lockHead := readSealPolicyHead(ctx, t, s.ethClient, policy).Number.Uint64()
	lockLatest, err := s.ethClient.BlockNumber(ctx)
	r.NoError(err)
	r.Greater(lockHead-latestAtJoin, successor.budget+margin)
	r.Less(lockLatest, successor.close, "the join window of the root stays open")
	lock := s.lockEpochTable(control)
	exposure := time.Now()
	t.Logf("%s: epoch list locked at P=%d L=%d: P-F >= %d > G=%d", policy, lockHead, lockLatest,
		lockHead-latestAtJoin, successor.budget)

	discovery := ExpectedLog{Level: LevelError, Pattern: regexp.MustCompile(
		`PRT protection deadline discovery unavailable .*\bapplication=` + regexp.QuoteMeta(name) + `\b.*lock timeout`)}
	unknown := regexp.MustCompile(sealBacklogLog + `.*` + sealLogIdentity(name, 1, successor.root) +
		` epoch_status=unavailable\b.*\bclock_available=true\b.*\bjoin_window_closed=false\b.*\bpending_execution_inputs=0\b`)
	first, stopFirst := context.WithTimeout(ctx, 15*time.Second)
	defer stopFirst()
	r.NoError(pollUntil(first, 100*time.Millisecond, func() (bool, error) {
		_, counts, err := readNodeLogMatches(exposure, time.Now(), []ExpectedLog{discovery})
		return err == nil && counts[0] > 0 && len(readSealBacklogLines(t, exposure, name, 1, successor.root)) > 0, err
	}), "the node reports the joined root and the failed epoch list")
	requireNoSealBacklogWarning(t, readSealBacklogLines(t, exposure, name, 1, successor.root),
		"an unknown local result of a joined root cannot prove a delay")

	// Hold the failure for two repeat intervals of the notices.
	s.waitUntil(exposure.Add(2*sealNoticeInterval + 5*time.Second))
	held := readSealBacklogLines(t, exposure, name, 1, successor.root)
	requireNoSealBacklogWarning(t, held, "an unknown local result of a joined root cannot prove a delay")
	r.NotEmpty(held)
	for _, line := range held {
		r.Equal(LevelDebug, line.level, "the empty epoch has no pending input: %s", line.text)
		r.Regexp(unknown, line.text)
		r.GreaterOrEqual(line.head, lockHead)
		r.Greater(line.head-latestAtJoin, successor.budget, "the policy alone shows a delay after the anchor: %s", line.text)
	}
	last := held[len(held)-1]
	r.False(last.at.Before(exposure.Add(2*sealNoticeInterval)), "the node reports the root through the failure: %s", last.text)
	_, counts, err := readNodeLogMatches(exposure, time.Now(), []ExpectedLog{discovery})
	r.NoError(err)
	r.Positive(counts[0])
	t.Logf("%s: epoch list failed for %s: backlog DEBUG=%d WARN=0, discovery ERROR=%d, first P=%d last P=%d",
		policy, time.Since(exposure).Round(time.Second), len(held), counts[0], held[0].head, last.head)

	// The list recovers. A pass at a later policy head reads the joined epoch.
	recovered := time.Now()
	r.NoError(lock.Commit(ctx))
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, last.head+1))
	after := readSealPolicyHead(ctx, t, s.ethClient, policy).Number.Uint64()
	observed, stopObserved := context.WithTimeout(ctx, 30*time.Second)
	defer stopObserved()
	r.NoError(pollUntil(observed, 250*time.Millisecond, func() (bool, error) {
		root, readErr := repo.GetTournament(observed, name, successor.root.Hex())
		return root != nil && root.Snapshot.AsOfBlock >= after, readErr
	}), "the node observes the root at P=%d after the list recovers", after)
	for _, line := range readSealBacklogLines(t, recovered, name, 1, successor.root) {
		r.NotEqual(LevelWarn, line.level, "no WARN after recovery: %s", line.text)
		r.Less(line.head, after, "the joined epoch gives no backlog line after recovery: %s", line.text)
	}
	recorded, err := repo.GetEpoch(ctx, name, 1)
	r.NoError(err)
	r.Equal(epoch.SubmittedAtBlock, recorded.SubmittedAtBlock)
	t.Logf("%s: list recovered, E1 observed at P=%d with no backlog line", policy, after)
}

// The local epoch 1 is listed and its result is not ready. The service has
// the anchor F of the root. Then the read of the current seal fails. The delay
// is measured from F with the latest block of the pass: no WARN while
// latest - F <= G, also when P - S > G, and a WARN once latest - F > G. The
// failed reads do not move the anchor of the root.
func (s *EchoPrtSuite) TestSealReadFailureMeasuresDelayFromRootAnchor() {
	ctx, t, r := s.ctx, s.T(), s.Require()
	policy, err := config.GetBlockchainDefaultBlock()
	r.NoError(err)
	name, endpoint, repo, app, control := s.prepareSealDiagnosticApplication(policy)
	database := pgx.Identifier{control.Config().Database}.Sanitize()
	_, err = control.Exec(ctx, "ALTER DATABASE "+database+" SET lock_timeout = '250ms'")
	r.NoError(err)
	// Hold the result of epoch 1: the validator retries, and reads are not blocked.
	_, err = control.Exec(ctx, fmt.Sprintf(`
		CREATE FUNCTION hold_seal_result() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION '%s';
		END $$;
		CREATE TRIGGER hold_seal_result BEFORE UPDATE OF commitment ON epoch FOR EACH ROW
			WHEN (NEW.application_id = %d AND NEW.index = 1 AND NEW.commitment IS NOT NULL)
			EXECUTE FUNCTION hold_seal_result();`, sealResultRefusal, app.ID))
	r.NoError(err)
	proxy, sealReadRefused, refusals := s.sealReadProxy(app.IConsensusAddress)
	s.SetExpectedLogs(t, anvilBlockOutOfRangeAllowlist,
		ExpectedLog{Pattern: regexp.MustCompile(`canceling statement due to lock timeout`), Level: LevelError},
		ExpectedLog{Pattern: regexp.MustCompile(sealResultRefusal), Level: LevelError},
		ExpectedLog{Pattern: regexp.MustCompile(sealReadFailure), Level: LevelError})
	startSharedNodeWithEnv(t, config.DATABASE_CONNECTION+"="+endpoint, config.SNAPSHOTS_DIR+"="+t.TempDir(),
		config.BLOCKCHAIN_HTTP_ENDPOINT+"="+proxy.URL, config.LOG_LEVEL_PRT+"=debug")
	s.appName = name
	defer func() { s.appName = "" }()

	// The service first measures the root when P - S = 20, so latest - F <= G
	// holds over a range of policy heads with P - S > G.
	const anchorAfterStart = 20
	successor := s.sealSuccessorWhileEpochListFails(repo, app, control, policy, anchorAfterStart)
	r.LessOrEqual(uint64(anchorAfterStart), successor.budget)
	root, start, budget := successor.root, successor.start, successor.budget
	// The first pass with a readable list captures F. It reads latest after the release.
	floor, err := s.ethClient.BlockNumber(ctx)
	r.NoError(err)
	released := time.Now()
	r.NoError(successor.lock.Commit(ctx))

	refusal := ExpectedLog{Level: LevelError, Pattern: regexp.MustCompile(sealResultRefusal)}
	var anchor sealBacklogLine
	listed, stopListed := context.WithTimeout(ctx, time.Minute)
	defer stopListed()
	r.NoError(pollUntil(listed, 250*time.Millisecond, func() (bool, error) {
		_, counts, err := readNodeLogMatches(released, time.Now(), []ExpectedLog{refusal})
		if err != nil || counts[0] == 0 {
			return false, err
		}
		for _, line := range readSealBacklogLines(t, released, name, 1, root) {
			if line.status == model.EpochStatus_InputsProcessed.String() && line.latest != nil {
				anchor = line
				return true, nil
			}
		}
		return false, nil
	}), "epoch 1 is listed while the validator write of its result is refused")
	held, err := repo.GetEpoch(ctx, name, 1)
	r.NoError(err)
	r.NotNil(held)
	r.Equal(model.EpochStatus_InputsProcessed, held.Status)
	r.Nil(held.Commitment, "the local result is not ready")
	r.Equal(&root, held.TournamentAddress)
	r.Equal(start, held.LastBlock)
	// A pass with a listed epoch comes at or after the anchor pass, so F is at
	// most its latest block.
	ceiling := *anchor.latest
	r.LessOrEqual(floor, ceiling)
	r.LessOrEqual(ceiling-floor, uint64(3), "the node mined few blocks while it captured F")
	r.LessOrEqual(anchor.head-start, budget)
	requireNoSealBacklogWarning(t, readSealBacklogLines(t, released, name, 1, root), "no delay before the seal read fails")
	t.Logf("%s: E1 root=%s S=%d G=%d C=%d, first listed backlog P=%d latest_block=%d, F in [%d, %d]",
		policy, root, start, budget, successor.close, anchor.head, ceiling, floor, ceiling)

	faulted := time.Now()
	sealReadRefused.Store(true)
	discovery := ExpectedLog{Level: LevelError, Pattern: regexp.MustCompile(
		`PRT protection deadline discovery unavailable .*\bapplication=` + regexp.QuoteMeta(name) + `\b.*` + sealReadFailure)}
	failed, stopFailed := context.WithTimeout(ctx, 15*time.Second)
	defer stopFailed()
	r.NoError(pollUntil(failed, 100*time.Millisecond, func() (bool, error) {
		_, counts, err := readNodeLogMatches(faulted, time.Now(), []ExpectedLog{discovery})
		return err == nil && counts[0] > 0, err
	}), "the discovery alert shows the failed seal read")

	// Phase A: P - S > G while latest - F <= G.
	inside := start + budget + 3
	warned := false
	for !warned {
		head := readSealPolicyHead(ctx, t, s.ethClient, policy).Number.Uint64()
		if head >= inside {
			// One more pass at the last head.
			s.waitForSealBacklog(time.Now(), name, root, head)
			break
		}
		latest, err := s.ethClient.BlockNumber(ctx)
		r.NoError(err)
		r.Less(latest, floor+budget, "the fixture keeps latest - F <= G")
		r.NoError(anvilMine(ctx, 1))
		warned = s.waitForSealBacklog(faulted, name, root, head+1)
	}
	latestEnd, err := s.ethClient.BlockNumber(ctx)
	r.NoError(err)
	r.LessOrEqual(latestEnd, floor+budget, "the fixture keeps latest - F <= G")
	window := readSealBacklogLines(t, faulted, name, 1, root)
	for _, line := range window {
		t.Logf("seal read failed: %s P=%d P-S=%d latest_block=%s", line.level, line.head, line.head-start,
			sealLogValue(line.text, "latest_block"))
	}
	requireNoSealBacklogWarning(t, window, "latest - F <= G: the failed seal read cannot use the restart reserve P - S")
	r.True(slices.ContainsFunc(window, func(line sealBacklogLine) bool { return line.head-start > budget }),
		"the node measures the root at a policy head more than G after the start")

	// Phase B: mine until the latest block is more than G after F.
	for {
		lines := readSealBacklogLines(t, faulted, name, 1, root)
		if slices.ContainsFunc(lines, func(line sealBacklogLine) bool { return line.level == LevelWarn }) {
			break
		}
		for _, line := range lines {
			r.False(line.latest != nil && *line.latest > ceiling+budget,
				"the node must warn once latest - F > G: %s", line.text)
		}
		head := readSealPolicyHead(ctx, t, s.ethClient, policy).Number.Uint64()
		r.NoError(anvilMine(ctx, 1))
		s.waitForSealBacklog(faulted, name, root, head+1)
	}
	r.Positive(refusals.Load(), "the proxy refused the seal reads")
	restored := time.Now()
	sealReadRefused.Store(false)

	// After the reads recover, the late join check gives the anchor of the root.
	late := regexp.MustCompile(`\bcondition=prt_root_join_late\b.*` + sealLogIdentity(name, 1, root))
	var anchored uint64
	recovered, stopRecovered := context.WithTimeout(ctx, 30*time.Second)
	defer stopRecovered()
	r.NoError(pollUntil(recovered, 250*time.Millisecond, func() (bool, error) {
		for _, line := range rootLogLines(t, late, sealObservationBlockField) {
			level, _ := parseLogLevel(line.text)
			if value := sealLogValue(line.text, firstObservedLatestField); level == LevelWarn && !line.at.Before(restored) && value != "" {
				var parseErr error
				anchored, parseErr = strconv.ParseUint(value, 10, 64)
				return true, parseErr
			}
		}
		return false, nil
	}), "the late join WARN names the anchor of the root")
	r.GreaterOrEqual(anchored, floor, "the failed seal reads keep the anchor of the root")
	r.LessOrEqual(anchored, ceiling, "the failed seal reads keep the anchor of the root")

	// The service measures from F to the later of P and its latest sample. Under
	// the latest policy, P is the latest block, so a WARN proved at P has no latest_block.
	measured := func(line sealBacklogLine) uint64 {
		if line.latest != nil {
			return max(line.head, *line.latest)
		}
		return line.head
	}
	var warning *sealBacklogLine
	quiet := 0
	for _, line := range readSealBacklogLines(t, faulted, name, 1, root) {
		if line.at.After(restored) {
			break
		}
		if line.level == LevelWarn {
			r.Greater(measured(line)-anchored, budget, "no WARN while latest - F <= G: %s", line.text)
			r.Contains(line.text, " join_window_closed=false ")
			r.NotContains(line.text, " latest_block_error=")
			if warning == nil {
				first := line
				warning = &first
			}
			continue
		}
		if line.latest != nil && line.head-start > budget && measured(line)-anchored <= budget {
			quiet++
		}
	}
	r.NotNil(warning, "the delay from the anchor gives a WARN")
	r.Positive(quiet, "the root is measured quietly with P - S > G and latest - F <= G")
	t.Logf("%s: F=%d, %d quiet passes with P-S>G, first WARN P=%d measured head=%d (head-F=%d), seal reads refused=%d",
		policy, anchored, quiet, warning.head, measured(*warning), measured(*warning)-anchored, refusals.Load())

	_, err = control.Exec(ctx, "DROP TRIGGER hold_seal_result ON epoch")
	r.NoError(err)
	joined := s.waitForRecoveryFixtureCommitment(repo, policy, 1)
	r.Equal(root, joined.Address, "the node joins the root after the result is released")
}

// sealDiagnosticSuccessor is the root of epoch 1. An external signer sealed it
// while the epoch table was locked, so the node saw it only at the policy view.
type sealDiagnosticSuccessor struct {
	lock   pgx.Tx
	root   common.Address
	start  uint64 // S: the block of the acceptance of epoch 0.
	close  uint64 // C: the join close block of the root.
	budget uint64 // G: the root response budget.
}

// sealSuccessorWhileEpochListFails waits for the join of epoch 0, locks the
// epoch table, finishes the root of epoch 0, accepts it with an external signer
// and advances the policy through S + after. The caller releases the lock.
func (s *EchoPrtSuite) sealSuccessorWhileEpochListFails(repo repository.Repository, app *model.Application,
	control *pgx.Conn, policy model.DefaultBlock, after uint64,
) sealDiagnosticSuccessor {
	ctx, t, r := s.ctx, s.T(), s.Require()
	t.Helper()
	oldRoot := s.waitForRecoveryFixtureCommitment(repo, policy, 0)
	empty, err := repo.GetEpoch(ctx, s.appName, 0)
	r.NoError(err)
	r.NotNil(empty)
	r.NotNil(empty.Commitment)
	commitment, err := repo.GetCommitment(ctx, s.appName, 0, oldRoot.Address.Hex(), empty.Commitment.Hex())
	r.NoError(err)
	r.NotNil(commitment)
	lock := s.lockEpochTable(control)
	_, err = mineForTournamentTimeout(ctx, s.ethClient, oldRoot.Address)
	r.NoError(err)
	consensus, err := idaveconsensus.NewIDaveConsensus(app.IConsensusAddress, s.ethClient)
	r.NoError(err)
	accept := s.acceptPrtEpochAsExternalSigner(consensus, app.IConsensusAddress, empty, commitment.SubmitterAddress)
	sealed := s.requirePrtEpochSealed(consensus, app.IConsensusAddress, accept, 1)
	r.NotEqual(oldRoot.Address, sealed.Tournament)
	root, closeBlock := prtProtectionEnd(ctx, t, s.ethClient, app.IConsensusAddress, 1)
	r.Equal(sealed.Tournament, root)
	opts := &bind.CallOpts{Context: ctx, BlockHash: accept.BlockHash}
	factoryAddress, err := consensus.GetTournamentFactory(opts)
	r.NoError(err)
	tournamentFactory, err := imultileveltournamentfactory.NewIMultiLevelTournamentFactory(factoryAddress, s.ethClient)
	r.NoError(err)
	profile, err := tournamentFactory.TournamentParameters(opts, 0)
	r.NoError(err)
	start := accept.BlockNumber.Uint64()
	r.Less(start+after+profile.ResponseBudget, closeBlock, "the root must stay open through the fixture")
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, start+after))
	return sealDiagnosticSuccessor{lock: lock, root: root, start: start, close: closeBlock, budget: profile.ResponseBudget}
}

func (s *EchoPrtSuite) lockEpochTable(control *pgx.Conn) pgx.Tx {
	ctx, t, r := s.ctx, s.T(), s.Require()
	t.Helper()
	lock, err := control.Begin(ctx)
	r.NoError(err)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = lock.Rollback(cleanup)
	})
	_, err = lock.Exec(ctx, "LOCK TABLE epoch IN ACCESS EXCLUSIVE MODE")
	r.NoError(err)
	return lock
}

func (s *EchoPrtSuite) waitUntil(at time.Time) {
	timer := time.NewTimer(time.Until(at))
	defer timer.Stop()
	select {
	case <-s.ctx.Done():
		s.Require().NoError(s.ctx.Err())
	case <-timer.C:
	}
}

// waitForSealBacklog waits for a backlog line of the root of epoch 1 at the
// policy head or later. It returns true when a backlog WARN exists from since on: a WARN
// stops the lines of its root for the repeat interval.
func (s *EchoPrtSuite) waitForSealBacklog(since time.Time, name string, root common.Address, head uint64) bool {
	t := s.T()
	t.Helper()
	warned := false
	observed, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	s.Require().NoError(pollUntil(observed, 100*time.Millisecond, func() (bool, error) {
		for _, line := range readSealBacklogLines(t, since, name, 1, root) {
			warned = warned || line.level == LevelWarn
			if warned || line.head >= head {
				return true, nil
			}
		}
		return false, nil
	}), "the node reports root %s at policy head %d", root, head)
	return warned
}

type sealBacklogLine struct {
	level  LogLevel
	at     time.Time
	head   uint64  // configured_head
	latest *uint64 // latest_block, when the pass read it
	status string
	text   string
}

const firstObservedLatestField = "first_observed_latest_block"

// readSealBacklogLines returns the backlog lines of one root from since on, in log order.
func readSealBacklogLines(t *testing.T, since time.Time, name string, epoch uint64, root common.Address) []sealBacklogLine {
	t.Helper()
	pattern := regexp.MustCompile(sealBacklogLog + `.*` + sealLogIdentity(name, epoch, root))
	var lines []sealBacklogLine
	for _, line := range rootLogLines(t, pattern, "configured_head") {
		if line.at.Before(since) {
			continue
		}
		level, ok := parseLogLevel(line.text)
		require.True(t, ok && line.hasBlock, "a backlog line needs a level and configured_head: %s", line.text)
		backlog := sealBacklogLine{level: level, at: line.at, head: line.block,
			status: sealLogValue(line.text, "epoch_status"), text: line.text}
		if value := sealLogValue(line.text, "latest_block"); value != "" {
			latest, err := strconv.ParseUint(value, 10, 64)
			require.NoError(t, err)
			backlog.latest = &latest
		}
		lines = append(lines, backlog)
	}
	return lines
}

func requireNoSealBacklogWarning(t *testing.T, lines []sealBacklogLine, reason string) {
	t.Helper()
	var warnings []string
	for _, line := range lines {
		if line.level == LevelWarn {
			warnings = append(warnings, line.text)
		}
	}
	require.Empty(t, warnings, reason)
}

const (
	sealResultRefusal = "seal fixture refuses the epoch 1 commitment"
	sealReadFailure   = "seal fixture refuses the current seal read"
)

// sealReadProxy forwards the node RPC to the devnet. While refused is set, it
// fails each getCurrentSealedEpoch call to the consensus and counts it.
func (s *EchoPrtSuite) sealReadProxy(consensus common.Address) (*httptest.Server, *atomic.Bool, *atomic.Int64) {
	t, r := s.T(), s.Require()
	t.Helper()
	upstream, err := url.Parse(envOrDefault(config.BLOCKCHAIN_HTTP_ENDPOINT, "http://localhost:8545"))
	r.NoError(err)
	contract, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	r.NoError(err)
	selector := contract.Methods["getCurrentSealedEpoch"].ID
	r.Len(selector, 4)
	forward := httputil.NewSingleHostReverseProxy(upstream)
	var refused atomic.Bool
	var refusals atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if refused.Load() {
			body, readErr := io.ReadAll(req.Body)
			if readErr != nil {
				http.Error(w, readErr.Error(), http.StatusBadRequest)
				return
			}
			_ = req.Body.Close()
			req.Body = io.NopCloser(bytes.NewReader(body))
			var call struct {
				publisherRPCRequest
				Version string `json:"jsonrpc"`
			}
			if json.Unmarshal(body, &call) == nil && call.isCall(consensus, selector) {
				refusals.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(struct {
					JSONRPC string          `json:"jsonrpc"`
					ID      json.RawMessage `json:"id"`
					Error   json.RawMessage `json:"error"`
				}{JSONRPC: call.Version, ID: call.ID, Error: json.RawMessage(`{"code":-32000,"message":"` + sealReadFailure + `"}`)})
				return
			}
		}
		forward.ServeHTTP(w, req)
	}))
	t.Cleanup(proxy.Close)
	return proxy, &refused, &refusals
}
