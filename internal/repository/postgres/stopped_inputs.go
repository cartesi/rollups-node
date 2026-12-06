// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
)

type stoppedInputRange struct {
	epoch uint64
	first uint64
	end   uint64
}

// StoreStoppedInputs records a contiguous batch without loading a machine.
func (r *PostgresRepository) StoreStoppedInputs(
	ctx context.Context, appID int64, limit uint64,
) (repository.StoppedInputBatch, error) {
	if limit == 0 || limit > math.MaxInt64 {
		return repository.StoppedInputBatch{}, fmt.Errorf("invalid stopped input batch size %d", limit)
	}
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return repository.StoppedInputBatch{}, err
	}
	defer rollbackDeliveryTx(tx)

	var address common.Address
	var enabled bool
	var status model.ApplicationStatus
	app := model.Application{ID: appID}
	var cursor uint64
	var stopEpoch, stopInput *uint64
	var stopKind *model.ApplicationStatus
	err = tx.QueryRow(ctx, `
        SELECT iapplication_address, enabled, status, consensus_type, prt_root_log2_step, processed_inputs,
            problem_epoch_index, problem_kind, problem_input_index
        FROM application WHERE id=$1 FOR NO KEY UPDATE`, appID).
		Scan(&address, &enabled, &status, &app.ConsensusType, &app.PRTRootLog2Step, &cursor, &stopEpoch, &stopKind, &stopInput)
	if errors.Is(err, pgx.ErrNoRows) {
		return repository.StoppedInputBatch{}, nil
	}
	if err != nil {
		return repository.StoppedInputBatch{}, fmt.Errorf("lock application for stopped inputs: %w", err)
	}
	if !enabled || !status.IsExecutionTerminal() {
		return repository.StoppedInputBatch{}, nil
	}
	problem, err := decodeApplicationProblem(stopEpoch, stopKind, stopInput)
	if err != nil {
		return repository.StoppedInputBatch{}, err
	}
	if problem == nil || problem.Kind != status || cursor <= *problem.InputIndex {
		return repository.StoppedInputBatch{}, fmt.Errorf("application %d has an inconsistent machine stop and cursor %d", appID, cursor)
	}
	ranges, end, err := readStoppedInputRanges(ctx, tx, appID, cursor, problem.EpochIndex, int64(limit))
	if err != nil {
		return repository.StoppedInputBatch{}, err
	}
	if end-cursor < limit {
		if err := checkStoppedInputTail(ctx, tx, appID, problem.EpochIndex, end); err != nil {
			return repository.StoppedInputBatch{}, err
		}
	}
	// Leave room for every touched epoch and bound the extra proof-only
	// work. One more row identifies where to stop a batch before a backlog.
	touched := int64(len(ranges))
	publicationLimit := min(int64(limit), math.MaxInt64-touched-1) + touched
	candidates, err := stoppedEpochCandidates(ctx, tx, appID, problem.EpochIndex, end, publicationLimit+1)
	if err != nil {
		return repository.StoppedInputBatch{}, err
	}
	if int64(len(candidates)) > publicationLimit {
		cutoff := candidates[publicationLimit].lower
		candidates = candidates[:publicationLimit]
		end = cursor
		for i, inputs := range ranges {
			if inputs.first >= cutoff {
				ranges = ranges[:i]
				break
			}
			if inputs.end > cutoff {
				return repository.StoppedInputBatch{}, fmt.Errorf("%w: stopped epochs overlap at input %d",
					repository.ErrAdvanceCursorMismatch, cutoff)
			}
			end = inputs.end
		}
	}
	if len(ranges) == 0 && len(candidates) == 0 {
		return repository.StoppedInputBatch{}, nil
	}
	epoch, err := getEpoch(ctx, tx, address.Hex(), problem.EpochIndex)
	if err != nil {
		return repository.StoppedInputBatch{}, err
	}
	proof, stopStatus, err := readStoppedStateProof(ctx, tx, appID, epoch, *problem)
	if err != nil {
		return repository.StoppedInputBatch{}, err
	}
	batch := repository.StoppedInputBatch{Stop: *problem, StopStatus: stopStatus, FirstInput: cursor, InputCount: end - cursor}
	var layout *model.PRTLayout
	if app.IsDaveConsensus() {
		geometry, err := app.PRTLayout()
		if err != nil {
			return repository.StoppedInputBatch{}, fmt.Errorf("read stopped input layout for application %d: %w", appID, err)
		}
		layout = &geometry
	}
	for _, inputs := range ranges {
		if err := storeStoppedInputRange(ctx, tx, appID, layout, inputs, proof); err != nil {
			return repository.StoppedInputBatch{}, err
		}
		batch.Epochs = append(batch.Epochs, inputs.epoch)
	}
	batch.PublishedEpochs, batch.WaitingForPredecessor, err = publishStoppedEpochs(ctx, tx, appID, candidates, proof)
	if err != nil {
		return repository.StoppedInputBatch{}, err
	}
	if end != cursor {
		if _, err := tx.Exec(ctx, `UPDATE application SET processed_inputs=$2::numeric WHERE id=$1`,
			appID, strconv.FormatUint(end, 10)); err != nil {
			return repository.StoppedInputBatch{}, fmt.Errorf("update stopped input cursor: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return repository.StoppedInputBatch{}, fmt.Errorf("commit stopped inputs: %w", err)
	}
	return batch, nil
}

func readStoppedStateProof(
	ctx context.Context, tx pgx.Tx, appID int64, epoch *model.Epoch, stop model.ApplicationProblem,
) (*model.StateProof, model.InputCompletionStatus, error) {
	if stop.InputIndex == nil || epoch == nil || epoch.ApplicationID != appID || epoch.Index != stop.EpochIndex ||
		!epoch.MachineStopped || epoch.Settles() {
		return nil, model.InputCompletionStatus_None, fmt.Errorf("epoch %d has no terminal state: %w",
			stop.EpochIndex, repository.ErrInvalidStateProof)
	}
	proof, err := epoch.StateProof()
	if err != nil {
		return nil, model.InputCompletionStatus_None, fmt.Errorf("read stop epoch %d proof: %w", stop.EpochIndex, err)
	}
	var status model.InputCompletionStatus
	var machineHash, declared *common.Hash
	err = tx.QueryRow(ctx, `
        SELECT status, machine_hash, tx_buffer_data_block FROM input
        WHERE epoch_application_id=$1 AND epoch_index=$2::numeric AND index=$3::numeric`,
		appID, strconv.FormatUint(stop.EpochIndex, 10), strconv.FormatUint(*stop.InputIndex, 10)).
		Scan(&status, &machineHash, &declared)
	if err != nil {
		return nil, model.InputCompletionStatus_None, fmt.Errorf("read stop input %d: %w", *stop.InputIndex, err)
	}
	kind, terminal := status.TerminalApplicationStatus()
	if !terminal || kind != stop.Kind || machineHash == nil || declared == nil ||
		*machineHash != proof.MachineHash || *declared != proof.TxBufferDataBlock {
		return nil, model.InputCompletionStatus_None, fmt.Errorf("stop input %d does not match epoch %d: %w",
			*stop.InputIndex, stop.EpochIndex, repository.ErrInvalidStateProof)
	}
	return &proof, status, nil
}

func readStoppedInputRanges(
	ctx context.Context, tx pgx.Tx, appID int64, cursor, stopEpoch uint64, limit int64,
) ([]stoppedInputRange, uint64, error) {
	rows, err := tx.Query(ctx, `
        SELECT i.index, i.epoch_index, i.status, e.input_index_lower_bound, e.input_index_upper_bound
        FROM input i JOIN epoch e ON e.application_id=i.epoch_application_id AND e.index=i.epoch_index
        WHERE i.epoch_application_id=$1 AND i.index >= $2::numeric
        ORDER BY i.index LIMIT $3 FOR UPDATE OF i`, appID, strconv.FormatUint(cursor, 10), limit)
	if err != nil {
		return nil, cursor, err
	}
	defer rows.Close()

	end := cursor
	var ranges []stoppedInputRange
	for rows.Next() {
		var index, epoch, lower, upper uint64
		var status model.InputCompletionStatus
		if err := rows.Scan(&index, &epoch, &status, &lower, &upper); err != nil {
			return nil, cursor, err
		}
		if index != end || status != model.InputCompletionStatus_None ||
			epoch < stopEpoch || index < lower || index >= upper || index == math.MaxUint64 {
			return nil, cursor, fmt.Errorf("%w: expected pending input %d, got %d in epoch %d with status %q",
				repository.ErrAdvanceCursorMismatch, end, index, epoch, status)
		}
		if len(ranges) == 0 || ranges[len(ranges)-1].epoch != epoch {
			ranges = append(ranges, stoppedInputRange{epoch: epoch, first: index})
		}
		end++
		ranges[len(ranges)-1].end = end
	}
	return ranges, end, rows.Err()
}

// A closed epoch declares every input in its bounds. An open epoch can
// still wait for ingestion to extend those bounds.
func checkStoppedInputTail(ctx context.Context, tx pgx.Tx, appID int64, stopEpoch, next uint64) error {
	var epoch uint64
	err := tx.QueryRow(ctx, `
        SELECT index FROM epoch WHERE application_id=$1 AND index >= $2::numeric AND status='CLOSED'
            AND input_index_lower_bound <= $3::numeric AND input_index_upper_bound > $3::numeric
        LIMIT 1`, appID, strconv.FormatUint(stopEpoch, 10), strconv.FormatUint(next, 10)).Scan(&epoch)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("check stopped input coverage: %w", err)
	default:
		return fmt.Errorf("%w: closed epoch %d is missing input %d", repository.ErrAdvanceCursorMismatch, epoch, next)
	}
}

func storeStoppedInputRange(
	ctx context.Context, tx pgx.Tx, appID int64, layout *model.PRTLayout,
	inputs stoppedInputRange, proof *model.StateProof,
) error {
	args := []any{appID, strconv.FormatUint(inputs.epoch, 10), strconv.FormatUint(inputs.first, 10), strconv.FormatUint(inputs.end, 10)}
	result, err := tx.Exec(ctx, `
        UPDATE input SET status='NOT_EXECUTED', machine_hash=$5, tx_buffer_data_block=$6
        WHERE epoch_application_id=$1 AND epoch_index=$2::numeric AND index >= $3::numeric AND index < $4::numeric AND status='NONE'`,
		append(args, proof.MachineHash[:], proof.TxBufferDataBlock[:])...)
	if err != nil {
		return fmt.Errorf("store stopped inputs in epoch %d: %w", inputs.epoch, err)
	}
	// Each range contains at most the validated signed query limit.
	if result.RowsAffected() != int64(inputs.end-inputs.first) { //nolint:gosec // The query limit fits in int64.
		return fmt.Errorf("%w: stopped epoch %d input range changed", repository.ErrAdvanceCursorMismatch, inputs.epoch)
	}
	if layout != nil {
		ordinal, err := getStateHashNextIndex(ctx, tx, appID, inputs.epoch)
		if err != nil {
			return err
		}
		entry := model.FinalStateEntry(proof.MachineHash, layout.BundleHeight())
		if _, err := tx.Exec(ctx, `
            INSERT INTO state_hashes (input_epoch_application_id, epoch_index, input_index, index, machine_hash, repetitions)
            SELECT $1, $2::numeric, i.index, $5::numeric + (i.index - $3::numeric), $6, $7::numeric
            FROM input i WHERE i.epoch_application_id=$1 AND i.epoch_index=$2::numeric AND
                i.index >= $3::numeric AND i.index < $4::numeric`,
			append(args, strconv.FormatUint(ordinal, 10), entry[:],
				strconv.FormatUint(model.InputHashCollectionCapacity, 10))...); err != nil {
			return fmt.Errorf("store fixed state hashes in epoch %d: %w", inputs.epoch, err)
		}
	}
	return updateEpochState(ctx, tx, appID, inputs.epoch, proof, true)
}

type stoppedEpochCandidate struct {
	index, lower, upper uint64
	stopped             bool
}

func stoppedEpochCandidates(
	ctx context.Context, tx pgx.Tx, appID int64, stopEpoch, end uint64, limit int64,
) ([]stoppedEpochCandidate, error) {
	rows, err := tx.Query(ctx, `
        SELECT index, input_index_lower_bound, input_index_upper_bound, machine_stopped FROM epoch
        WHERE application_id=$1 AND index >= $2::numeric AND status='CLOSED' AND input_index_upper_bound <= $3::numeric
        ORDER BY virtual_index LIMIT $4 FOR UPDATE`, appID, strconv.FormatUint(stopEpoch, 10), strconv.FormatUint(end, 10), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (stoppedEpochCandidate, error) {
		var epoch stoppedEpochCandidate
		err := row.Scan(&epoch.index, &epoch.lower, &epoch.upper, &epoch.stopped)
		return epoch, err
	})
}

func publishStoppedEpochs(
	ctx context.Context, tx pgx.Tx, appID int64, candidates []stoppedEpochCandidate, proof *model.StateProof,
) (uint64, *uint64, error) {
	var published uint64
	for _, epoch := range candidates {
		index := strconv.FormatUint(epoch.index, 10)
		if epoch.upper > epoch.lower {
			var count uint64
			err := tx.QueryRow(ctx, `
                SELECT count(*) FROM input i WHERE i.epoch_application_id=$1 AND i.epoch_index=$2::numeric AND
                    i.index >= $3::numeric AND i.index < $4::numeric AND i.status <> 'NONE'`, appID, index,
				strconv.FormatUint(epoch.lower, 10), strconv.FormatUint(epoch.upper, 10)).Scan(&count)
			if err != nil {
				return 0, nil, err
			}
			if count != epoch.upper-epoch.lower {
				return 0, nil, fmt.Errorf("%w: incomplete inputs in closed epoch %d", repository.ErrAdvanceCursorMismatch, epoch.index)
			}
		}
		var hasPredecessorProof bool
		err := tx.QueryRow(ctx, `
            SELECT e.virtual_index=0 OR EXISTS (
                SELECT 1 FROM epoch p WHERE p.application_id=e.application_id AND p.virtual_index=e.virtual_index-1
                    AND p.status NOT IN ('OPEN','CLOSED') AND p.machine_hash IS NOT NULL AND
                    p.tx_buffer_data_block IS NOT NULL AND p.tx_buffer_proof IS NOT NULL AND
                    p.iflags_y_data_block IS NOT NULL AND p.iflags_y_proof IS NOT NULL AND
                    p.htif_tohost_data_block IS NOT NULL AND p.htif_tohost_proof IS NOT NULL)
            FROM epoch e WHERE e.application_id=$1 AND e.index=$2::numeric`, appID, index).Scan(&hasPredecessorProof)
		if err != nil {
			return 0, nil, fmt.Errorf("read proof prefix for stopped epoch %d: %w", epoch.index, err)
		}
		if !hasPredecessorProof {
			return published, &epoch.index, nil
		}
		if !epoch.stopped {
			if err := updateEpochState(ctx, tx, appID, epoch.index, proof, true); err != nil {
				return 0, nil, err
			}
		}
		result, err := tx.Exec(ctx, `
            UPDATE epoch SET status='INPUTS_PROCESSED'
            WHERE application_id=$1 AND index=$2::numeric AND status='CLOSED'`, appID, index)
		if err != nil {
			return 0, nil, fmt.Errorf("publish stopped epoch %d: %w", epoch.index, err)
		}
		if result.RowsAffected() == 0 {
			return published, nil, nil
		}
		published++
	}
	return published, nil, nil
}
