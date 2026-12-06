// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

const rootJoinCommitmentField = "commitment"

// Dave reports a foreclosure that the application row does not place at or below the policy block yet.
var errForeclosureUnlocated = fmt.Errorf("%w: foreclosure event not recorded at the policy block", txsender.ErrInconclusive)

type closedRootJoin struct {
	epoch      uint64
	root       common.Address
	commitment common.Hash
}

// The observation loop owns closure notices and the late join WARN. A failed
// read leaves the target eligible for a retry and has no effect on the
// tournament projection.
func (s *Service) reportRootJoinClosures(
	ctx context.Context, app *model.Application, epochs []*model.Epoch, clocks []prtprotection.Clock,
	consensus DaveConsensusAdapter, facts txsender.BlockRef, sealed *CurrentSealedEpoch, deployment deploymentSnapshot,
) {
	if !s.submissionEnabled || !app.Enabled || !completionStatusAllowed(app.Status) {
		delete(s.closedRootJoins, app.ID)
		delete(s.rootSeals, app.ID)
		return
	}
	// A refused join also uses the clock, so the seal is recorded first.
	if sealed != nil {
		s.observeRootSeal(ctx, app, sealed.Tournament, facts)
	}
	if deployment.actionRefusal() != nil || consensus == nil || facts.Hash == (common.Hash{}) || sealed == nil {
		return
	}
	// A verified Dave exposes only one current seal in the pinned policy view.
	for _, epoch := range epochs {
		if epoch == nil || epoch.LastBlock > facts.Number || epoch.AcceptedAtBlock != nil ||
			!slices.Contains(model.NonTerminalEpochStatuses(), epoch.Status) || epoch.ApplicationID != app.ID ||
			!matchesCurrentSeal(epoch, *sealed) {
			continue
		}
		// An unjoined root clock can rule out an early check. A commitment
		// clock cannot determine the root join close. While the window is
		// open, the join of the node can be late but not missed.
		if open := slices.IndexFunc(clocks, func(clock prtprotection.Clock) bool {
			return clock.EpochIndex == epoch.Index && clock.Root == sealed.Tournament && clock.Commitment == nil &&
				clock.ClosingBlock != nil && facts.Number < *clock.ClosingBlock
		}); open >= 0 {
			s.warnLateRootJoin(ctx, app, epoch, *clocks[open].ClosingBlock, facts, deployment)
			return
		}
		if epoch.Commitment == nil || epoch.MachineHash == nil {
			continue
		}
		key := closedRootJoin{epoch.Index, sealed.Tournament, *epoch.Commitment}
		if s.closedRootJoins[app.ID] == key {
			return
		}
		closed, err := s.reportRootJoinClosure(ctx, app, epoch, consensus, facts, deployment)
		if closed {
			if s.closedRootJoins == nil {
				s.closedRootJoins = make(map[int64]closedRootJoin)
			}
			s.closedRootJoins[app.ID] = key
		}
		// A failed check cannot give the closure ERROR. Report the failure at a limited rate.
		if err != nil && !txsender.ShutdownOnly(ctx, err) &&
			s.protectionNoticeDue(app.ID, protectionNoticeKey{kind: protectionRootJoinCheck}, protectionNoticeIdentity{epoch: key.epoch}) {
			s.Logger.Warn("PRT could not check the root join window", stopNoticeConditionField, "prt_root_join_window_unknown",
				stageApplicationField, app.Name, stageEpochIndexField, key.epoch, stopRootTournamentField, key.root,
				rootJoinCommitmentField, key.commitment, observationBlockField, facts.Number, "error", err)
		}
		return
	}
	delete(s.closedRootJoins, app.ID)
}

// reportRootJoinClosure returns true when it reports the outcome for the epoch. It returns an error when
// a read or a check fails, for example when the foreclosure evidence conflicts with the policy view. An
// open window, a foreclosure that the reader did not record yet and a target that the checks exclude give no error.
func (s *Service) reportRootJoinClosure(
	ctx context.Context, app *model.Application, epoch *model.Epoch, consensus DaveConsensusAdapter,
	facts txsender.BlockRef, deployment deploymentSnapshot,
) (bool, error) {
	ctx = withLiveBlock(ctx, facts.Number, facts.Hash)
	adapter, err := s.adapterFactory.CreateTournamentAdapter(*epoch.TournamentAddress)
	if err != nil {
		return false, err
	}
	descriptor, err := adapter.Descriptor(pinnedCallOpts(ctx, facts.Number))
	if err != nil {
		return false, err
	}
	layout, err := app.PRTLayout()
	if err != nil {
		return false, err
	}
	if descriptor.StartInstant != epoch.LastBlock || !matchesLiveRootDescriptor(deployment, layout, descriptor) {
		return false, nil
	}
	closeBlock, err := prtprotection.ClosingBlock(descriptor.StartInstant, descriptor.Allowance)
	if err != nil || facts.Number < closeBlock {
		return false, err
	}
	state, err := s.repository.GetEpochCompletionState(ctx, app.IApplicationAddress.Hex(), epoch.Index)
	if err != nil || state == nil || state.Application == nil || !state.Application.Enabled ||
		state.Application.ID != app.ID || state.Application.IConsensusAddress != app.IConsensusAddress ||
		state.Epoch == nil || state.Epoch.TournamentAddress == nil || *state.Epoch.TournamentAddress != *epoch.TournamentAddress ||
		state.Epoch.Commitment == nil || *state.Epoch.Commitment != *epoch.Commitment ||
		state.Epoch.MachineHash == nil || *state.Epoch.MachineHash != *epoch.MachineHash {
		return false, err
	}
	allowed, err := state.AllowsRootJoin()
	if err != nil || !allowed || checkEpochOutputsRoot(state.Epoch, joinTournament) != nil {
		return false, err
	}
	standing, err := adapter.CommitmentStanding(pinnedCallOpts(ctx, facts.Number), *epoch.Commitment)
	if err != nil || standing.Joined && standing.FinalState != *epoch.MachineHash {
		return false, err
	}
	if !standing.Joined {
		foreclosed, err := s.foreclosedBeforeJoinClose(ctx, state.Application, consensus, facts, closeBlock)
		if errors.Is(err, errForeclosureUnlocated) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if foreclosed {
			err = s.validateObservationBlock(ctx, facts)
			return err == nil, err
		}
	}
	if err = s.validateObservationBlock(ctx, facts); err != nil {
		return false, err
	}
	fields := []any{stageApplicationField, app.Name, stageEpochIndexField, epoch.Index,
		stopRootTournamentField, *epoch.TournamentAddress, rootJoinCommitmentField, *epoch.Commitment, "join_close_block", closeBlock,
		observationBlockField, facts.Number, observationHashField, facts.Hash, observationPolicyField, s.defaultBlock}
	if standing.Joined {
		s.Logger.Debug("PRT root join window covered by exact commitment", fields...)
	} else {
		s.Logger.Error("PRT root join window closed without the exact commitment",
			append(fields, stopNoticeConditionField, "prt_root_join_window_closed")...)
	}
	return true, nil
}

func (s *Service) foreclosedBeforeJoinClose(
	ctx context.Context, app *model.Application, consensus DaveConsensusAdapter, facts txsender.BlockRef, closeBlock uint64,
) (bool, error) {
	foreclosed, err := consensus.IsApplicationForeclosed(ctx, app.IApplicationAddress, facts)
	if err != nil {
		return false, err
	}
	located := app.ForecloseTransaction != nil && app.ForecloseBlock <= facts.Number
	// A false predicate excludes earlier foreclosure on a chain where
	// application execution preserves the foreclosure state.
	if !foreclosed {
		if located {
			return false, fmt.Errorf("%w: foreclosure locator conflicts with the policy view", txsender.ErrInconclusive)
		}
		return false, nil
	}
	if !located {
		return false, errForeclosureUnlocated
	}
	tx := *app.ForecloseTransaction
	receipt, err := s.client.TransactionReceipt(ctx, tx)
	if err != nil {
		return false, err
	}
	if receipt == nil || receipt.TxHash != tx || receipt.Status != types.ReceiptStatusSuccessful ||
		!matchesDisputeUint64(receipt.BlockNumber, app.ForecloseBlock) || receipt.BlockHash == (common.Hash{}) {
		return false, txsender.ErrInconclusive
	}
	abi, err := iapplication.IApplicationMetaData.GetAbi()
	if err != nil {
		return false, err
	}
	topic := abi.Events["Foreclosure"].ID
	events := 0
	for _, entry := range receipt.Logs {
		if entry != nil && entry.Address == app.IApplicationAddress && !entry.Removed &&
			entry.TxHash == tx && entry.BlockHash == receipt.BlockHash && entry.BlockNumber == app.ForecloseBlock &&
			len(entry.Topics) == 1 && entry.Topics[0] == topic && len(entry.Data) == 0 {
			events++
		}
	}
	if events != 1 {
		return false, fmt.Errorf("%w: foreclosure proof conflicts with the policy view", txsender.ErrInconclusive)
	}
	origin := txsender.BlockRef{Number: app.ForecloseBlock, Hash: receipt.BlockHash}
	if err := s.verifyForeclosureAncestry(ctx, origin, facts); err != nil {
		return false, err
	}
	return app.ForecloseBlock < closeBlock, nil
}

// An observer checks ancestry without the publisher's shared branch memory.
func (s *Service) verifyForeclosureAncestry(ctx context.Context, origin, facts txsender.BlockRef) error {
	if origin.Number == facts.Number {
		if origin.Hash != facts.Hash {
			return txsender.ErrInconclusive
		}
		return nil
	}
	window := tournamentEventWindow{client: s.client, hashes: map[uint64]common.Hash{
		origin.Number: origin.Hash, facts.Number: facts.Hash,
	}}
	return window.verifyAncestry(ctx, origin.Number, facts.Number)
}
