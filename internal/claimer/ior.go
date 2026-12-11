// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"context"
	"errors"
	"math/big"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
)

const iorStageWarningInterval = 30 * time.Second

type iorStageKey struct {
	applicationID int64
	epochIndex    uint64
}

type iorStageNotice struct {
	block                  uint64
	reportedAt             time.Time
	finalized              bool
	accepted               bool
	closed                 bool
	checked                txsender.BlockRef
	provisionalForeclosure uint64
}

// Only the epoch observer owns this marker. Restart reconstructs it from
// the persisted stage and the accepted event stream.
func (s *Service) reportStagedIOR(
	app *model.Application, epoch *model.Epoch, stagedAt uint64, source string, observedBlock uint64,
) {
	if app.IsForeclosed() || !epoch.HasInvalidOutputsRoot() {
		return
	}
	key := iorStageKey{app.ID, epoch.Index}
	previous := s.iorStages[key]
	if previous.finalized || previous.closed || previous.block == stagedAt && time.Since(previous.reportedAt) < iorStageWarningInterval {
		return
	}
	length, _ := epoch.DeclaredOutputsRootLength()
	deadline := new(big.Int).Add(new(big.Int).SetUint64(stagedAt), new(big.Int).SetUint64(app.ClaimStagingPeriod))
	s.Logger.Error("Observed staged result with invalid outputs root", "condition", "ior_result_staged",
		"application", app.Name, "address", app.IApplicationAddress, "epoch_index", epoch.Index,
		"cause", epoch.InvalidOutputsRootCause(), "declared_length", length,
		"declared_outputs_root", epoch.TxBufferDataBlock, "calculated_outputs_root", epoch.CalculatedOutputsRoot,
		"staged_at_block", stagedAt, "staging_period", app.ClaimStagingPeriod,
		"acceptance_from_contract_block", deadline.String(), "foreclose_block", app.ForecloseBlock,
		"observation_source", source, "observation_policy", s.defaultBlock, "observation_block", observedBlock)
	if s.iorStages == nil {
		s.iorStages = make(map[iorStageKey]iorStageNotice)
	}
	previous.block, previous.reportedAt = stagedAt, time.Now()
	s.iorStages[key] = previous
}

func (s *Service) reportAcceptedIOR(
	app *model.Application, epoch *model.Epoch, source string, observedBlock uint64, observation ...any,
) {
	key := iorStageKey{app.ID, epoch.Index}
	previous := s.iorStages[key]
	if previous.accepted || !epoch.HasInvalidOutputsRoot() {
		return
	}
	message := "Accepted invalid outputs-root result."
	if !previous.finalized {
		message += " Its inputs are finalized and their refunds are unavailable."
	}
	attrs := make([]any, 0, 18+len(observation))
	attrs = append(attrs, "condition", "ior_result_accepted", "application", app.Name, "address", app.IApplicationAddress,
		"epoch_index", epoch.Index, "declared_outputs_root", epoch.TxBufferDataBlock,
		"calculated_outputs_root", epoch.CalculatedOutputsRoot, "observation_source", source,
		"observation_policy", s.defaultBlock, "observation_block", observedBlock)
	s.Logger.Error(message, append(attrs, observation...)...)
	previous.accepted = true
	s.markIORFinalized(key, previous)
}

// A claim that covers these inputs ends the alert independently of whether
// this epoch's own claim was accepted. Its local claim status is unchanged.
func (s *Service) reportCoveredIOR(
	app *model.Application, epoch *model.Epoch, event *repository.CoveringClaimAcceptance, observedBlock uint64,
) {
	if !epoch.HasInvalidOutputsRoot() {
		return
	}
	key := iorStageKey{app.ID, epoch.Index}
	notice := s.iorStages[key]
	if notice.finalized {
		return
	}
	s.Logger.Error("An accepted claim finalized the inputs of this withheld epoch. Their refunds are unavailable.",
		"condition", "ior_inputs_finalized", "application", app.Name, "address", app.IApplicationAddress,
		"epoch_index", epoch.Index, "accepted_last_block", event.WindowEnd,
		"event_block", event.Block, "event_transaction", event.TransactionHash,
		"observation_policy", s.defaultBlock, "observation_block", observedBlock)
	s.markIORFinalized(key, notice)
}

func (s *Service) markIORFinalized(key iorStageKey, notice iorStageNotice) {
	if s.iorStages == nil {
		s.iorStages = make(map[iorStageKey]iorStageNotice)
	}
	notice.finalized = true
	s.iorStages[key] = notice
}

func (s *Service) reportForeclosedIOR(app *model.Application, epoch *model.Epoch, observedBlock uint64) {
	key := iorStageKey{app.ID, epoch.Index}
	previous := s.iorStages[key]
	if previous.finalized || previous.closed || epoch.StagedAtBlock == nil || !epoch.HasInvalidOutputsRoot() {
		return
	}
	s.Logger.Error("Foreclosure ended the staging window for the withheld result. Refunds remain available for unfinalized inputs.",
		"condition", "ior_result_foreclosed", "application", app.Name, "address", app.IApplicationAddress,
		"epoch_index", epoch.Index, "foreclose_block", app.ForecloseBlock, "foreclose_transaction", app.ForecloseTransaction,
		"observation_policy", s.defaultBlock, "observation_block", observedBlock)
	if s.iorStages == nil {
		s.iorStages = make(map[iorStageKey]iorStageNotice)
	}
	previous.closed = true
	s.iorStages[key] = previous
}

func (s *Service) observeClaimDiagnostics(ctx context.Context, head uint64) error {
	observer := s.claimObserver
	page, err := observer.repository.SelectClaimDiagnosticsPage(ctx, s.claimDiagnostics, claimPageSize, observer.policy.Provisional())
	if err != nil {
		return err
	}
	s.claimDiagnostics.AfterApplicationID = page.ApplicationID
	var result error
	for _, work := range page.Work {
		s.claimDiagnostics.Advance(work, page)
		err := s.observeClaimDiagnostic(ctx, work.Application, work.Epoch, head)
		result = errors.Join(result, observer.reportFactError(ctx, work.Application, err))
		if ctx.Err() != nil || txsender.HardFailure(err) {
			return errors.Join(result, ctx.Err())
		}
	}
	return result
}

func (s *Service) observeClaimDiagnostic(ctx context.Context, app *model.Application, epoch *model.Epoch, head uint64) error {
	observer := s.claimObserver
	if epoch.LastBlock >= head {
		return nil
	}
	stageVisible := epoch.StagedAtBlock != nil && *epoch.StagedAtBlock <= head
	if observer.policy.Provisional() && epoch.StagedAtBlock != nil && epoch.AcceptedAtBlock == nil {
		current, err := observer.repository.GetEpoch(ctx, app.IApplicationAddress.Hex(), epoch.Index)
		if err != nil || current == nil {
			return err
		}
		epoch = current
		at, err := observer.blockchain.claimReference(ctx, head)
		if err != nil {
			return err
		}
		replacement, err := observer.blockchain.findReplacementStage(ctx, app, epoch, at)
		if err != nil {
			return err
		}
		stageVisible = replacement != nil
		if replacement != nil && (*epoch.StagedAtBlock != replacement.Block ||
			*epoch.StagedTransactionHash != replacement.TransactionHash) {
			previous := &repository.EpochEvent{Block: *epoch.StagedAtBlock, TransactionHash: *epoch.StagedTransactionHash}
			if err := observer.repository.RefreshEpochStage(ctx, app.ID, epoch.Index, repository.ClaimFact{
				WindowEnd: epoch.LastBlock, Stage: replacement, ReplacedStage: previous,
				Machine: *epoch.ChainMachineHash, Outputs: *epoch.ChainOutputsRoot,
			}); err != nil {
				return err
			}
			epoch.StagedAtBlock = &replacement.Block
		}
	}
	if !epoch.HasInvalidOutputsRoot() {
		return nil
	}
	key := iorStageKey{app.ID, epoch.Index}
	notice := s.iorStages[key]
	// Exact chain acceptance is visible before a local verdict if submission
	// evidence is still being recovered. A covering notice can precede it.
	if epoch.AcceptedAtBlock != nil && *epoch.AcceptedAtBlock <= head && epoch.AcceptedTransactionHash != nil &&
		epoch.MachineHash != nil && epoch.ChainMachineHash != nil && *epoch.MachineHash == *epoch.ChainMachineHash &&
		epoch.ChainOutputsRoot != nil && *epoch.TxBufferDataBlock == *epoch.ChainOutputsRoot {
		s.reportAcceptedIOR(app, epoch, "claim_facts", head,
			"accepted_at_block", *epoch.AcceptedAtBlock, "accepted_transaction", *epoch.AcceptedTransactionHash)
		return nil
	}
	if notice.finalized || notice.closed {
		return nil
	}
	covering, err := observer.repository.ReadCoveringClaimAcceptance(ctx, app.ID, epoch.LastBlock, head)
	if err != nil {
		return err
	}
	if covering == nil {
		covering, err = s.findUnprojectedCoveringAcceptance(ctx, app, epoch, head, key, notice)
		if err != nil {
			return err
		}
	}
	switch {
	case covering != nil:
		if epoch.Status == model.EpochStatus_ClaimAccepted && covering.WindowEnd == epoch.LastBlock {
			s.reportAcceptedIOR(app, epoch, "claim_facts", head,
				"accepted_at_block", covering.Block, "accepted_transaction", covering.TransactionHash)
		} else {
			s.reportCoveredIOR(app, epoch, covering, head)
		}
	case epoch.Foreclosed:
		s.reportForeclosedIOR(app, epoch, head)
	case stageVisible && observer.policy.Provisional() && app.IsForeclosed():
		return s.observeProvisionalIORForeclosure(ctx, app, epoch, key, head)
	case stageVisible:
		s.reportStagedIOR(app, epoch, *epoch.StagedAtBlock, "claim_facts", head)
	}
	return nil
}

// A provisional closure can disappear on a later view. Keep monitoring for
// an accepted result and keep the durable foreclosure flag independent.
func (s *Service) observeProvisionalIORForeclosure(ctx context.Context, app *model.Application,
	epoch *model.Epoch, key iorStageKey, head uint64,
) error {
	observer := s.claimObserver
	at, err := observer.blockchain.claimReference(ctx, head)
	if err != nil {
		return err
	}
	foreclosed, err := observer.blockchain.claimForeclosedAt(ctx, app, at)
	if err != nil {
		return err
	}
	notice := s.iorStages[key]
	if foreclosed && notice.provisionalForeclosure != app.ForecloseBlock {
		s.Logger.Warn("Foreclosure is visible in the provisional view for the withheld result",
			"condition", "ior_foreclosure_provisional", "application", app.Name, "address", app.IApplicationAddress,
			"epoch_index", epoch.Index, "observation_policy", observer.policy, "observation_block", at.Number,
			"observation_hash", at.Hash, "recorded_foreclose_block", app.ForecloseBlock,
			"recorded_foreclose_transaction", app.ForecloseTransaction)
		notice.provisionalForeclosure = app.ForecloseBlock
	}
	if !foreclosed {
		notice.provisionalForeclosure = 0
	}
	if s.iorStages == nil {
		s.iorStages = make(map[iorStageKey]iorStageNotice)
	}
	s.iorStages[key] = notice
	if !foreclosed {
		observedApp := *app
		observedApp.ForecloseBlock = 0
		s.reportStagedIOR(&observedApp, epoch, *epoch.StagedAtBlock, "claim_facts", head)
	}
	return nil
}

func (s *Service) findUnprojectedCoveringAcceptance(ctx context.Context, app *model.Application,
	epoch *model.Epoch, head uint64, key iorStageKey, notice iorStageNotice,
) (*repository.CoveringClaimAcceptance, error) {
	observer := s.claimObserver
	through, err := observer.repository.GetEventLastCheckBlock(ctx, app.ID, model.MonitoredEvent_ClaimFacts)
	if err != nil {
		return nil, err
	}
	through = min(through, head)
	if through <= epoch.LastBlock {
		return nil, nil
	}
	at, err := observer.blockchain.claimReference(ctx, through)
	if err != nil {
		return nil, err
	}
	from := epoch.LastBlock + 1
	if notice.checked.Number >= from && notice.checked.Number <= through {
		if notice.checked == at {
			return nil, nil
		}
		if err := observer.blockchain.checkClaimRead(ctx, notice.checked); err == nil {
			from = notice.checked.Number + 1
		}
	}
	covering, err := observer.blockchain.findCoveringAcceptance(ctx, app, epoch, from, at)
	if covering == nil && err == nil {
		if s.iorStages == nil {
			s.iorStages = make(map[iorStageKey]iorStageNotice)
		}
		notice.checked = at
		s.iorStages[key] = notice
	}
	return covering, err
}
