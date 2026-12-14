// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
)

// StoreDaveSealedEpochs publishes complete Dave seal coverage and the rows it
// certifies. The input cursor covers only complete blocks before the last seal.
// The application row must still have the input source that the reader
// checked: a different source gives ErrDaveInputSourceChanged.
func (r *PostgresRepository) StoreDaveSealedEpochs(
	ctx context.Context, source repository.DaveInputSource, from, through uint64, seals []repository.SealedEpoch,
) (err error) {
	appID := source.ApplicationID
	defer classifyLockTimeout(&err)
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackDeliveryTx(tx)
	if err := setLocalLockTimeout(ctx, tx); err != nil {
		return err
	}
	var enabled bool
	var consensus model.Consensus
	var address, consensusAddress, inputBox common.Address
	var cursor, floor uint64
	err = tx.QueryRow(ctx, `SELECT enabled,consensus_type,iapplication_address,iconsensus_address,
            iinputbox_address,iinputbox_block,last_epoch_check_block
        FROM application WHERE id=$1 FOR NO KEY UPDATE`, appID).
		Scan(&enabled, &consensus, &address, &consensusAddress, &inputBox, &floor, &cursor)
	if errors.Is(err, pgx.ErrNoRows) {
		return repository.ErrNotFound
	}
	if err != nil {
		return err
	}
	if !enabled {
		return repository.ErrApplicationDisabled
	}
	if consensus != model.Consensus_PRT || from > cursor || (from < cursor && through > cursor) || from > through {
		return repository.ErrNoUpdate
	}
	if source.ApplicationAddress != address || source.ConsensusAddress != consensusAddress ||
		source.InputBox != inputBox || source.ScanFloor != floor {
		return repository.ErrDaveInputSourceChanged
	}
	var lastSeal, lastIndex uint64
	for i, seal := range seals {
		e := seal.Epoch
		if e == nil || e.LastBlock <= from || e.LastBlock > through || e.Status != model.EpochStatus_Closed ||
			e.TournamentAddress == nil || e.LastBlock < lastSeal || (i > 0 && e.Index != lastIndex+1) ||
			e.InputIndexUpperBound < e.InputIndexLowerBound ||
			uint64(len(seal.Inputs)) != e.InputIndexUpperBound-e.InputIndexLowerBound {
			return fmt.Errorf("%w: invalid seal projection", repository.ErrEpochEvidenceConflict)
		}
		for offset, input := range seal.Inputs {
			if input == nil || input.Index != e.InputIndexLowerBound+uint64(offset) ||
				input.BlockNumber < e.FirstBlock || input.BlockNumber > e.LastBlock {
				return fmt.Errorf("%w: invalid input range for sealed epoch %d", repository.ErrEpochEvidenceConflict, e.Index)
			}
		}
		if e.Index == 0 {
			if seal.Acceptance != nil || seal.AcceptedResult != nil {
				return fmt.Errorf("%w: initial seal cannot accept an epoch", repository.ErrEpochEvidenceConflict)
			}
		} else {
			event := seal.Acceptance
			if event == nil || event.Block != e.LastBlock || event.TransactionHash == (common.Hash{}) {
				return fmt.Errorf("%w: invalid acceptance for successor epoch %d", repository.ErrEpochEvidenceConflict, e.Index)
			}
			if err := storePRTSealAcceptance(ctx, tx, appID, e.Index-1, *event, seal.AcceptedResult); err != nil {
				if errors.Is(err, repository.ErrEpochEvidenceConflict) {
					return &repository.SealAcceptanceConflict{EpochIndex: e.Index - 1, Acceptance: *event, Cause: err}
				}
				return fmt.Errorf("storing acceptance of epoch %d for application %d: %w", e.Index-1, appID, err)
			}
		}
		if err := storeEpochInputs(ctx, tx, appID, map[*model.Epoch][]*model.Input{e: seal.Inputs}, true); err != nil {
			return err
		}
		lastSeal, lastIndex = e.LastBlock, e.Index
	}
	if lastSeal != 0 {
		if err := publishInputCoverage(ctx, tx, appID, lastSeal-1); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE application SET last_epoch_check_block=$2::text::uint64
        WHERE id=$1 AND last_epoch_check_block<$2::text::uint64`, appID, unsignedText(through))
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Compare the successor seal with any chosen evidence already stored. The
// reader owns only the locator, so the PRT comparator still supplies missing hashes.
func storePRTSealAcceptance(ctx context.Context, tx pgx.Tx, appID int64, index uint64, event repository.EpochEvent,
	result *repository.PRTAcceptedResult,
) error {
	if result != nil {
		var machine, outputs *common.Hash
		err := tx.QueryRow(ctx, `SELECT chain_machine_hash,chain_outputs_root FROM epoch
			WHERE application_id=$1 AND index=$2::text::uint64 FOR NO KEY UPDATE`, appID, unsignedText(index)).
			Scan(&machine, &outputs)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if machine != nil && *machine != result.Machine || outputs != nil && *outputs != result.Outputs {
			return fmt.Errorf("%w: Dave successor seal disagrees with the chosen result", repository.ErrEpochEvidenceConflict)
		}
	}
	return storeEpochAccept(ctx, tx, appID, index, event)
}

func verifySealedEpoch(ctx context.Context, tx pgx.Tx, appID int64, epoch *model.Epoch) (bool, error) {
	var first, last, lower, upper uint64
	var tournament *common.Address
	var status model.EpochStatus
	err := tx.QueryRow(ctx, `SELECT first_block,last_block,input_index_lower_bound,input_index_upper_bound,
        tournament_address,status FROM epoch WHERE application_id=$1 AND index=$2::text::uint64`,
		appID, unsignedText(epoch.Index)).Scan(&first, &last, &lower, &upper, &tournament, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if first != epoch.FirstBlock || lower != epoch.InputIndexLowerBound || upper > epoch.InputIndexUpperBound {
		return false, fmt.Errorf("%w: different bounds for epoch %d", repository.ErrEpochEvidenceConflict, epoch.Index)
	}
	if status == model.EpochStatus_Open {
		return false, nil
	}
	if last != epoch.LastBlock || upper != epoch.InputIndexUpperBound || tournament == nil || *tournament != *epoch.TournamentAddress {
		return false, fmt.Errorf("%w: different seal for epoch %d", repository.ErrEpochEvidenceConflict, epoch.Index)
	}
	return true, nil
}

func verifySealedInputReplay(ctx context.Context, tx pgx.Tx, appID int64, epoch uint64, inputs []*model.Input, complete bool) error {
	indices := make([]string, len(inputs))
	blocks := make([]string, len(inputs))
	txHashes := make([][]byte, len(inputs))
	logs := make([]string, len(inputs))
	data := make([][]byte, len(inputs))
	for i, input := range inputs {
		indices[i] = unsignedText(input.Index)
		blocks[i] = unsignedText(input.BlockNumber)
		txHashes[i] = input.TransactionHash.Bytes()
		logs[i] = unsignedText(input.LogIndex)
		data[i] = input.RawData
	}
	var matches, stored int
	err := tx.QueryRow(ctx, `SELECT count(*), (SELECT count(*) FROM input
          WHERE epoch_application_id=$1 AND epoch_index=$2::text::uint64) FROM
        unnest($3::text[],$4::text[],$5::bytea[],$6::text[],$7::bytea[]) AS replay(idx,block,tx,log,data)
        JOIN input i ON i.epoch_application_id=$1 AND i.epoch_index=$2::text::uint64 AND i.index=replay.idx::uint64
          AND i.block_number=replay.block::uint64 AND i.transaction_hash=replay.tx
          AND i.log_index=replay.log::uint64 AND i.raw_data=replay.data`,
		appID, unsignedText(epoch), indices, blocks, txHashes, logs, data).Scan(&matches, &stored)
	if err != nil {
		return err
	}
	if matches != len(inputs) || complete && stored != matches {
		return fmt.Errorf("%w: different replayed inputs for epoch %d", repository.ErrInputLogIdentityConflict, epoch)
	}
	return nil
}
