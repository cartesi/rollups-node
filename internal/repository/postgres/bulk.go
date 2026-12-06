// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"os"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/postgres/db/rollupsdb/public/table"
)

func encodeSiblings[T ~[32]byte](siblings []T) [][]byte {
	arr := make([][]byte, len(siblings))
	for i, h := range siblings {
		arr[i] = make([]byte, len(h))
		copy(arr[i], h[:])
	}
	return arr
}

func getOutputNextIndex(
	ctx context.Context,
	tx pgx.Tx,
	appID int64,
) (uint64, error) {

	query := table.Output.SELECT(
		postgres.COALESCE(
			postgres.Float(1).ADD(postgres.MAXf(table.Output.Index)),
			postgres.Float(0),
		),
	).FROM(
		table.Output.INNER_JOIN(table.Input, table.Input.EpochApplicationID.EQ(table.Output.InputEpochApplicationID).
			AND(table.Input.Index.EQ(table.Output.InputIndex))),
	).WHERE(
		table.Output.InputEpochApplicationID.EQ(postgres.Int64(appID)).
			AND(table.Input.Status.EQ(postgres.NewEnumValue(model.InputCompletionStatus_Accepted.String()))),
	)

	queryStr, args := query.Sql()
	var currentIndex uint64
	err := tx.QueryRow(ctx, queryStr, args...).Scan(&currentIndex)
	if err != nil {
		return 0, fmt.Errorf("failed to get the next output index: %w", err)
	}
	return currentIndex, nil
}

func getReportNextIndex(
	ctx context.Context,
	tx pgx.Tx,
	appID int64,
) (uint64, error) {

	query := table.Report.SELECT(
		postgres.COALESCE(
			postgres.Float(1).ADD(postgres.MAXf(table.Report.Index)),
			postgres.Float(0),
		),
	).FROM(table.Report).WHERE(
		table.Report.InputEpochApplicationID.EQ(postgres.Int64(appID)),
	)

	queryStr, args := query.Sql()
	var currentIndex uint64
	err := tx.QueryRow(ctx, queryStr, args...).Scan(&currentIndex)
	if err != nil {
		return 0, fmt.Errorf("failed to get the next report index: %w", err)
	}
	return currentIndex, nil
}

func getStateHashNextIndex(
	ctx context.Context,
	tx pgx.Tx,
	appID int64,
	epochIndex uint64,
) (uint64, error) {

	query := table.StateHashes.SELECT(table.StateHashes.Index).
		WHERE(
			table.StateHashes.InputEpochApplicationID.EQ(postgres.Int64(appID)).
				AND(table.StateHashes.EpochIndex.EQ(uint64Expr(epochIndex))),
		).
		ORDER_BY(table.StateHashes.Index.DESC()).
		LIMIT(1)
	queryStr, args := query.Sql()
	var maxIndex uint64
	if err := tx.QueryRow(ctx, queryStr, args...).Scan(&maxIndex); errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	} else if err != nil {
		return 0, fmt.Errorf("failed to get the last state hash index: %w", err)
	}
	if maxIndex == math.MaxUint64 {
		return 0, errors.New("state hash index space is exhausted")
	}
	return maxIndex + 1, nil
}

func insertOutputs(
	ctx context.Context,
	tx pgx.Tx,
	appID int64,
	inputIndex uint64,
	dataArray [][]byte,
) error {
	if len(dataArray) < 1 {
		return nil
	}

	nextIndex, err := getOutputNextIndex(ctx, tx, appID)
	if err != nil {
		return err
	}

	return copyAdvanceData(ctx, tx, table.Output, postgres.ColumnList{
		table.Output.InputEpochApplicationID, table.Output.InputIndex, table.Output.Index, table.Output.RawData,
	}, appID, inputIndex, nextIndex, dataArray)
}

func insertReports(
	ctx context.Context,
	tx pgx.Tx,
	appID int64,
	inputIndex uint64,
	dataArray [][]byte,
) error {
	if len(dataArray) < 1 {
		return nil
	}

	nextIndex, err := getReportNextIndex(ctx, tx, appID)
	if err != nil {
		return err
	}

	return copyAdvanceData(ctx, tx, table.Report, postgres.ColumnList{
		table.Report.InputEpochApplicationID, table.Report.InputIndex, table.Report.Index, table.Report.RawData,
	}, appID, inputIndex, nextIndex, dataArray)
}

// copyAdvanceData streams rows within the result transaction, avoiding the
// extended protocol's parameter-count and aggregate Bind-message size limits.
func copyAdvanceData(
	ctx context.Context,
	tx pgx.Tx,
	destination postgres.Table,
	columns postgres.ColumnList,
	appID int64,
	inputIndex uint64,
	nextIndex uint64,
	dataArray [][]byte,
) error {
	columnNames := make([]string, len(columns))
	for i, column := range columns {
		columnNames[i] = column.Name()
	}
	tableName := destination.TableName()
	copied, err := tx.CopyFrom(
		ctx,
		pgx.Identifier{destination.SchemaName(), tableName},
		columnNames,
		pgx.CopyFromSlice(len(dataArray), func(i int) ([]any, error) {
			index := nextIndex + uint64(i) //nolint:gosec // CopyFromSlice supplies nonnegative row positions.
			return []any{appID, inputIndex, index, dataArray[i]}, nil
		}),
	)
	if err != nil {
		return fmt.Errorf("failed to copy %s rows for application %d input %d: %w",
			tableName, appID, inputIndex, normalizeCopyError(ctx, err))
	}
	if copied != int64(len(dataArray)) {
		return fmt.Errorf("copied %d %s rows for application %d input %d, expected %d",
			copied, tableName, appID, inputIndex, len(dataArray))
	}
	return nil
}

// COPY's concurrent reader and writer can report a locally closed socket after
// cancellation sets its deadline. Normalize only local socket closure or deadline on a
// canceled context; server errors, peer disconnections, and mixed causes remain failures.
func normalizeCopyError(ctx context.Context, err error) error {
	if ctx.Err() != context.Canceled || err == nil {
		return err
	}
	cause := err
	for {
		if _, mixed := cause.(interface{ Unwrap() []error }); mixed {
			return err
		}
		wrapper, ok := cause.(interface{ Unwrap() error })
		if !ok || wrapper.Unwrap() == nil {
			break
		}
		cause = wrapper.Unwrap()
	}
	if errors.Is(cause, net.ErrClosed) || errors.Is(cause, os.ErrDeadlineExceeded) {
		// Preserve the transport diagnostic while exposing cancellation as the cause.
		return fmt.Errorf("COPY interrupted (%v): %w", err, context.Canceled)
	}
	return err
}

func insertStateHashes(
	ctx context.Context,
	tx pgx.Tx,
	appID int64,
	epochIndex uint64,
	inputIndex uint64,
	hashes [][32]byte,
	machineHash common.Hash,
	paddingRepetitions uint64,
	bundleHeight uint64,
) error {
	rowCount, err := stateHashInsertShape(uint64(len(hashes)), paddingRepetitions)
	if err != nil {
		return err
	}

	nextIndex, err := getStateHashNextIndex(ctx, tx, appID, epochIndex)
	if err != nil {
		return err
	}
	if rowCount-1 > math.MaxUint64-nextIndex {
		return fmt.Errorf(
			"state hash index range overflows uint64: start=%d rows=%d",
			nextIndex,
			rowCount,
		)
	}

	source := &stateHashCopySource{
		appID:              appID,
		epochIndex:         epochIndex,
		inputIndex:         inputIndex,
		nextIndex:          nextIndex,
		hashes:             hashes,
		finalEntry:         model.FinalStateEntry(machineHash, bundleHeight),
		paddingRepetitions: paddingRepetitions,
		rowCount:           rowCount,
	}
	copied, err := tx.CopyFrom(
		ctx,
		pgx.Identifier{"public", "state_hashes"},
		[]string{
			"input_epoch_application_id",
			"epoch_index",
			"input_index",
			"index",
			"machine_hash",
			"repetitions",
		},
		source,
	)
	if err != nil {
		return normalizeCopyError(ctx, err)
	}
	expectedCopied := int64(rowCount) //nolint:gosec // Span validation bounds rowCount far below MaxInt64.
	if copied != expectedCopied {
		return fmt.Errorf("copied %d state hashes, expected %d", copied, expectedCopied)
	}
	return nil
}

// stateHashCopySource streams one input hash collection directly into PostgreSQL. It
// holds only the caller's hash slice and one row of CopyFrom values, so even a
// full input-span collection does not create a second multi-million-row object.
type stateHashCopySource struct {
	appID              int64
	epochIndex         uint64
	inputIndex         uint64
	nextIndex          uint64
	hashes             [][32]byte
	finalEntry         common.Hash
	paddingRepetitions uint64
	rowCount           uint64
	nextRow            uint64
	currentRow         uint64
	values             [6]any
}

func (source *stateHashCopySource) Next() bool {
	if source.nextRow >= source.rowCount {
		return false
	}
	source.currentRow = source.nextRow
	source.nextRow++
	return true
}

func (source *stateHashCopySource) Values() ([]any, error) {
	source.values[0] = source.appID
	source.values[1] = source.epochIndex
	source.values[2] = source.inputIndex
	source.values[3] = source.nextIndex + source.currentRow
	if source.currentRow < uint64(len(source.hashes)) {
		source.values[4] = source.hashes[source.currentRow][:]
		source.values[5] = int64(1)
		return source.values[:], nil
	}
	source.values[4] = source.finalEntry[:]
	source.values[5] = source.paddingRepetitions
	return source.values[:], nil
}

func (*stateHashCopySource) Err() error { return nil }

func stateHashInsertShape(
	hashCount uint64,
	paddingRepetitions uint64,
) (rowCount uint64, err error) {
	if err := model.ValidateInputHashCollectionSpan(hashCount, paddingRepetitions); err != nil {
		return 0, fmt.Errorf("invalid input hash collection shape: %w", err)
	}
	if paddingRepetitions == 0 {
		return hashCount, nil
	}
	// Span validation bounds hashCount by the collection capacity, so appending the
	// padding row cannot overflow uint64.
	return hashCount + 1, nil
}

func updateInput(
	ctx context.Context,
	tx pgx.Tx,
	appID int64,
	res *model.AdvanceResult,
	locked advanceApplication,
) error {
	var finalBundleProof []byte
	if res.FinalBundleSiblingHashes != nil {
		if locked.layout == nil {
			return fmt.Errorf("%w: unexpected final bundle proof for non-PRT input", repository.ErrInvalidFinalBundleProof)
		}
		height := int(locked.layout.BundleHeight()) //nolint:gosec // The registered layout bounds the proof height.
		if len(res.FinalBundleSiblingHashes) != height {
			return fmt.Errorf("%w: application %d input %d proof length: expected %d bytes, received %d",
				repository.ErrInvalidFinalBundleProof, appID, res.InputIndex, height*common.HashLength,
				len(res.FinalBundleSiblingHashes)*common.HashLength)
		}
		finalBundleProof = make([]byte, 0, height*common.HashLength)
		for _, sibling := range res.FinalBundleSiblingHashes {
			finalBundleProof = append(finalBundleProof, sibling[:]...)
		}
	}

	updStmt := table.Input.
		UPDATE(
			table.Input.Status,
			table.Input.ExceptionData,
			table.Input.MachineHash,
			table.Input.TxBufferDataBlock,
			table.Input.FinalBundleSiblingHashes,
		).
		SET(
			res.Status,
			res.ExceptionData,
			res.MachineHash[:],
			res.TxBufferDataBlock[:],
			finalBundleProof,
		).
		WHERE(
			table.Input.EpochApplicationID.EQ(postgres.Int64(appID)).
				AND(table.Input.EpochIndex.EQ(uint64Expr(res.EpochIndex))).
				AND(table.Input.Index.EQ(uint64Expr(res.InputIndex))).
				AND(table.Input.Status.EQ(postgres.NewEnumValue(model.InputCompletionStatus_None.String()))),
		)

	sqlStr, args := updStmt.Sql()
	cmd, err := tx.Exec(ctx, sqlStr, args...)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return repository.ErrNotFound
	}
	return nil
}

func updateEpochState(
	ctx context.Context,
	tx pgx.Tx,
	appID int64,
	epochIndex uint64,
	proof *model.StateProof,
	machineStopped bool,
) error {

	updStmt := table.Epoch.
		UPDATE(
			table.Epoch.TxBufferDataBlock,
			table.Epoch.TxBufferProof,
			table.Epoch.MachineHash,
			table.Epoch.IflagsYDataBlock,
			table.Epoch.IflagsYProof,
			table.Epoch.HtifTohostDataBlock,
			table.Epoch.HtifTohostProof,
			table.Epoch.MachineStopped,
		).
		SET(
			proof.TxBufferDataBlock[:],
			encodeSiblings(proof.TxBufferProof),
			proof.MachineHash[:],
			proof.IflagsYDataBlock[:],
			encodeSiblings(proof.IflagsYProof),
			proof.HtifTohostDataBlock[:],
			encodeSiblings(proof.HtifTohostProof),
			machineStopped,
		).
		WHERE(
			table.Epoch.ApplicationID.EQ(postgres.Int64(appID)).
				AND(table.Epoch.Index.EQ(uint64Expr(epochIndex))),
		)

	sqlStr, args := updStmt.Sql()
	cmd, err := tx.Exec(ctx, sqlStr, args...)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return repository.ErrNotFound
	}
	return nil
}

type advanceApplication struct {
	consensus model.Consensus
	layout    *model.PRTLayout
}

// lockAdvanceRows acquires and validates StoreAdvanceResult's lock set in the
// shared Application -> child-row order. The application row is the aggregate
// lock that serializes multi-row work for one application; the input row lock
// then keeps the exact input's epoch and completion status stable until the
// result transaction finishes.
//
// These are PostgreSQL transaction-scoped row locks, not Go mutexes or session
// advisory locks. Commit or rollback releases them. If the node connection is
// lost, PostgreSQL aborts its transaction when it detects the disconnect; if
// PostgreSQL itself restarts, crash recovery discards the uncommitted
// transaction. A network failure can delay release until the server detects
// the dead connection (or a configured timeout terminates it), but the lock has
// no lifetime independent of that transaction and server backend.
func lockAdvanceRows(
	ctx context.Context,
	tx pgx.Tx,
	appID int64,
	epochIndex uint64,
	inputIndex uint64,
) (advanceApplication, error) {
	// SELECT FOR NO KEY UPDATE reads the cursor, status and layout while taking a row
	// lock that conflicts with concurrent updates of this application. It does
	// not modify the row and does not block ordinary SELECTs. Because each
	// participating multi-row writer takes this row before an input or epoch,
	// two writers cannot form an Application <-> child-row deadlock cycle.
	appStmt := table.Application.
		SELECT(table.Application.ProcessedInputs, table.Application.Status,
			table.Application.ConsensusType, table.Application.PrtRootLog2Step).
		WHERE(table.Application.ID.EQ(postgres.Int64(appID))).
		FOR(postgres.NO_KEY_UPDATE())
	appSQL, appArgs := appStmt.Sql()
	var processedInputs uint64
	app := model.Application{ID: appID}
	if err := tx.QueryRow(ctx, appSQL, appArgs...).Scan(
		&processedInputs, &app.Status, &app.ConsensusType, &app.PRTRootLog2Step,
	); errors.Is(err, pgx.ErrNoRows) {
		return advanceApplication{}, fmt.Errorf("%w: no row for application %d", repository.ErrApplicationRemoved, appID)
	} else if err != nil {
		return advanceApplication{}, err
	}
	if app.Status != model.ApplicationStatus_OK {
		classification := repository.ErrApplicationNotRunnable
		if app.Status.IsTerminal() {
			classification = errors.Join(classification, repository.ErrAdvanceAfterTerminal)
		}
		return advanceApplication{}, fmt.Errorf(
			"%w: application %d has status %q",
			classification,
			appID,
			app.Status,
		)
	}
	if processedInputs != inputIndex {
		return advanceApplication{}, fmt.Errorf(
			"%w: application %d expects input %d, got %d",
			repository.ErrAdvanceCursorMismatch,
			appID,
			processedInputs,
			inputIndex,
		)
	}

	// SELECT FOR UPDATE is stronger because this exact input will be updated.
	// Taking it after the aggregate lock makes the preflight check durable: no
	// concurrent writer can change its epoch or completion status between this
	// validation and the result's output/proof/application writes.
	inputStmt := table.Input.
		SELECT(table.Input.EpochIndex, table.Input.Status).
		WHERE(
			table.Input.EpochApplicationID.EQ(postgres.Int64(appID)).
				AND(table.Input.Index.EQ(uint64Expr(inputIndex))),
		).
		FOR(postgres.UPDATE())
	inputSQL, inputArgs := inputStmt.Sql()
	var storedEpochIndex uint64
	var storedStatus model.InputCompletionStatus
	if err := tx.QueryRow(ctx, inputSQL, inputArgs...).Scan(&storedEpochIndex, &storedStatus); errors.Is(err, pgx.ErrNoRows) {
		// The application row is locked, so a missing input is not a removal.
		return advanceApplication{}, repository.ErrNotFound
	} else if err != nil {
		return advanceApplication{}, err
	}
	if storedEpochIndex != epochIndex || storedStatus != model.InputCompletionStatus_None {
		return advanceApplication{}, fmt.Errorf(
			"%w: input %d has epoch %d and status %q, result has epoch %d",
			repository.ErrAdvanceCursorMismatch,
			inputIndex,
			storedEpochIndex,
			storedStatus,
			epochIndex,
		)
	}

	locked := advanceApplication{consensus: app.ConsensusType}
	if app.IsDaveConsensus() {
		layout, err := app.PRTLayout()
		if err != nil {
			return advanceApplication{}, fmt.Errorf("lock advance layout for application %d: %w", appID, err)
		}
		locked.layout = &layout
	}
	return locked, nil
}

func updateApp(
	ctx context.Context,
	tx pgx.Tx,
	appID int64,
	inputIndex uint64,
	completionStatus model.InputCompletionStatus,
) error {
	where := table.Application.ID.EQ(postgres.Int64(appID)).
		AND(table.Application.ProcessedInputs.EQ(uint64Expr(inputIndex))).
		AND(table.Application.Status.EQ(
			postgres.NewEnumValue(model.ApplicationStatus_OK.String()),
		))

	if applicationStatus, terminal := completionStatus.TerminalApplicationStatus(); terminal {
		reason := fmt.Sprintf("input %d completed with %s", inputIndex, completionStatus)
		updStmt := table.Application.
			UPDATE(
				table.Application.ProcessedInputs,
				table.Application.Status,
				table.Application.Reason,
			).
			SET(
				uint64Expr(inputIndex+1),
				postgres.NewEnumValue(applicationStatus.String()),
				reason,
			).
			WHERE(where)
		return executeApplicationAdvanceUpdate(ctx, tx, updStmt)
	}

	updStmt := table.Application.
		UPDATE(
			table.Application.ProcessedInputs,
		).
		SET(
			uint64Expr(inputIndex + 1),
		).
		WHERE(where)
	return executeApplicationAdvanceUpdate(ctx, tx, updStmt)
}

func executeApplicationAdvanceUpdate(
	ctx context.Context,
	tx pgx.Tx,
	updStmt postgres.UpdateStatement,
) error {
	sqlStr, args := updStmt.Sql()
	cmd, err := tx.Exec(ctx, sqlStr, args...)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return repository.ErrApplicationNotRunnable
	}
	return nil
}

func (r *PostgresRepository) StoreAdvanceResult(
	ctx context.Context,
	appID int64,
	res *model.AdvanceResult,
) error {
	if res == nil {
		return errors.New("advance result must not be nil")
	}
	if !res.Status.IsCompleted() || res.Status == model.InputCompletionStatus_NotExecuted {
		return fmt.Errorf("cannot store advance result with noncompleted status %q", res.Status)
	}
	if err := validateAdvanceExceptionData(res.Status, res.ExceptionData); err != nil {
		return err
	}
	if res.InputIndex == math.MaxUint64 {
		return errors.New("cannot store an advance result at the maximum input index")
	}
	if res.Status != model.InputCompletionStatus_Accepted && len(res.Outputs) != 0 {
		return fmt.Errorf("advance result with status %q must not contain outputs", res.Status)
	}
	if !res.IsComplete() || res.Status.IsTerminal() && res.Settles() {
		return repository.ErrInvalidStateProof
	}
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Acquire and validate the transaction-scoped Application -> Input lock set
	// before inserting any effects. Holding both rows through Commit keeps the
	// application cursor/status and the pending input used by this result
	// unchanged while outputs, reports, proofs, and terminal status are written.
	// Cancellation makes the waiting query return; the deferred rollback then
	// releases any lock that this transaction had already acquired.
	locked, err := lockAdvanceRows(ctx, tx, appID, res.EpochIndex, res.InputIndex)
	if err != nil {
		return err
	}
	isPRT := locked.layout != nil
	if res.IsDaveConsensus != isPRT {
		return fmt.Errorf("advance consensus flag disagrees with locked application %d consensus %s", appID, locked.consensus)
	}

	if res.SnapshotGapInputs != nil {
		if err := freezeSnapshotCadence(ctx, tx, appID, res.EpochIndex, res.InputIndex, *res.SnapshotGapInputs); err != nil {
			return err
		}
	}

	err = updateInput(ctx, tx, appID, res, locked)
	if err != nil {
		return err
	}

	if res.Status == model.InputCompletionStatus_Accepted {
		err = insertOutputs(ctx, tx, appID, res.InputIndex, res.Outputs)
		if err != nil {
			return err
		}
	}
	// Reports are diagnostics for every completed input, independent of outputs.
	if err := insertReports(ctx, tx, appID, res.InputIndex, res.Reports); err != nil {
		return err
	}

	if isPRT {
		err = insertStateHashes(
			ctx, tx, appID, res.EpochIndex, res.InputIndex,
			res.PeriodicStateHashes, res.MachineHash, res.PaddingRepetitions, locked.layout.BundleHeight(),
		)
		if err != nil {
			return err
		}
	}

	if res.SnapshotURI != nil {
		if err := registerSnapshot(ctx, tx, appID, res.InputIndex+1, *res.SnapshotURI, res.MachineHash); err != nil {
			return err
		}
	}

	switch res.Status {
	case model.InputCompletionStatus_Accepted:
		err = updateEpochState(ctx, tx, appID, res.EpochIndex, &res.StateProof, false)
	case model.InputCompletionStatus_Rejected:
		// A rejection consumes the input but leaves the pre-input epoch state
		// and proof tuple unchanged.
	case model.InputCompletionStatus_Exception,
		model.InputCompletionStatus_MachineHalted,
		model.InputCompletionStatus_Overflow,
		model.InputCompletionStatus_UnexpectedYield:
		err = updateEpochState(ctx, tx, appID, res.EpochIndex, &res.StateProof, true)
	case model.InputCompletionStatus_None, model.InputCompletionStatus_NotExecuted:
		return fmt.Errorf("unsupported advance status %q", res.Status)
	default:
		return fmt.Errorf("unsupported completed advance status %q", res.Status)
	}
	if err != nil {
		return err
	}

	if kind, terminal := res.Status.TerminalApplicationStatus(); terminal {
		if err := recordApplicationProblem(ctx, tx, appID, model.ApplicationProblem{
			EpochIndex: res.EpochIndex, Kind: kind, InputIndex: new(res.InputIndex),
		}); err != nil {
			return err
		}
	}

	err = updateApp(ctx, tx, appID, res.InputIndex, res.Status)
	if err != nil {
		return err
	}

	return tx.Commit(ctx)
}

func validateAdvanceExceptionData(status model.InputCompletionStatus, data []byte) error {
	switch {
	case status == model.InputCompletionStatus_Exception && data == nil:
		return errors.New("exception advance result must include exception data")
	case status != model.InputCompletionStatus_Exception && data != nil:
		return fmt.Errorf("advance result with status %q must not include exception data", status)
	default:
		return nil
	}
}

func updateEpochClaim(ctx context.Context, tx pgx.Tx, e *model.Epoch) error {
	// The statement snapshot admits computation. The application does not
	// stay locked while the validator writes the proof batch.
	const admit = `
        UPDATE epoch e SET commitment = $3, commitment_proof = $4,
            calculated_outputs_root = $5, status = 'CLAIM_COMPUTED'
        FROM application a
        WHERE e.application_id = $1 AND e.index = $2::text::uint64
          AND e.status = 'INPUTS_PROCESSED' AND a.id = e.application_id AND a.enabled
          AND a.status IN ('OK','GUEST_EXCEPTION','MACHINE_HALTED','MCYCLE_OVERFLOW','UNEXPECTED_YIELD')
          AND (a.problem_epoch_index IS NULL AND a.status = 'OK'
                OR e.index < a.problem_epoch_index
                OR a.status IN ('GUEST_EXCEPTION','MACHINE_HALTED','MCYCLE_OVERFLOW','UNEXPECTED_YIELD') AND e.machine_stopped)
          AND (a.consensus_type = 'PRT' OR a.foreclose_block = 0 OR e.last_block < a.foreclose_block
               OR NOT EXISTS (SELECT FROM node_config
                   WHERE key = 'evm-reader' AND value->>'DefaultBlock' = 'FINALIZED'))`
	updated, err := tx.Exec(ctx, admit, e.ApplicationID, unsignedText(e.Index),
		hashToBytes(e.Commitment), encodeSiblings(e.CommitmentProof), hashToBytes(e.CalculatedOutputsRoot))
	if err != nil {
		return fmt.Errorf("admitting epoch claim and proof publication: %w", err)
	}
	if updated.RowsAffected() == 1 {
		return nil
	}
	var status model.EpochStatus
	err = tx.QueryRow(ctx, `SELECT status FROM epoch WHERE application_id = $1 AND index = $2::text::uint64`,
		e.ApplicationID, unsignedText(e.Index)).Scan(&status)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("reading epoch status after refused proof publication: %w", err)
	}
	if status == model.EpochStatus_InputsProcessed {
		return repository.ErrApplicationNotRunnable
	}
	return repository.ErrNoUpdate
}

func (r *PostgresRepository) StoreClaimAndProofs(
	ctx context.Context, epoch *model.Epoch, write repository.ClaimProofWriteFunc,
) error {
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("SetEpochClaimAndInsertProofsTransaction failed: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if err := updateEpochClaim(ctx, tx, epoch); err != nil {
		return err
	}
	if write != nil {
		writer := &claimProofWriter{tx: tx, appID: epoch.ApplicationID}
		if err := write(ctx, writer); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func updateLastProcessedBlock(ctx context.Context, tx pgx.Tx, appID int64, lastProcessedBlock uint64) error {
	lastBlock := uint64Expr(lastProcessedBlock)
	appUpdateStmt := table.Application.
		UPDATE(
			table.Application.LastTournamentCheckBlock,
		).
		SET(
			lastBlock,
		).
		WHERE(postgres.AND(
			table.Application.ID.EQ(postgres.Int64(appID)),
			table.Application.LastTournamentCheckBlock.LT(lastBlock),
		))

	sqlStr, args := appUpdateStmt.Sql()
	_, err := tx.Exec(ctx, sqlStr, args...)
	return err
}
