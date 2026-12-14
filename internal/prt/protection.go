// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
)

type protectionTarget struct {
	epoch        *model.Epoch
	index        uint64
	root         common.Address
	lower, upper uint64
}

// observeProtection returns the protected seal and reports clocks independently.
// Errors in clock discovery have no effect on projection.
func (s *Service) observeProtection(ctx context.Context, app *model.Application, epochs []*model.Epoch,
	consensus DaveConsensusAdapter, facts txsender.BlockRef, deployment deploymentSnapshot, discoveryErr, deploymentErr error,
) ([]prtprotection.Clock, *CurrentSealedEpoch, error) {
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	ctx = withLiveBlock(ctx, facts.Number, facts.Hash)
	var targets []protectionTarget
	for _, epoch := range epochs {
		if epoch != nil && epoch.TournamentAddress != nil && epoch.LastBlock <= facts.Number &&
			epoch.AcceptedAtBlock == nil && slices.Contains(model.NonTerminalEpochStatuses(), epoch.Status) {
			targets = append(targets, protectionTarget{epoch, epoch.Index, *epoch.TournamentAddress,
				epoch.InputIndexLowerBound, epoch.InputIndexUpperBound})
		}
	}
	// The sealed view is independent of stage/accept readiness and event decoding.
	// A nonempty local list cannot prove that a newer root was ingested.
	var sealedErr error
	var current *CurrentSealedEpoch
	if consensus != nil {
		sealed, err := consensus.GetCurrentSealedEpoch(pinnedCallOpts(ctx, facts.Number))
		sealedErr = err
		if err == nil && sealed.Tournament != (common.Address{}) {
			current = &sealed
			known := false
			for _, epoch := range epochs {
				if epoch != nil && epoch.Index == sealed.EpochNumber && epoch.TournamentAddress != nil &&
					*epoch.TournamentAddress == sealed.Tournament {
					known = true // Preserve observed acceptance and foreclosure facts.
					if epoch.LastBlock > facts.Number && epoch.AcceptedAtBlock == nil &&
						slices.Contains(model.NonTerminalEpochStatuses(), epoch.Status) {
						// Current chain evidence identifies this obligation even when
						// its local sealing boundary cannot authenticate the clock.
						targets = append(targets, protectionTarget{epoch, epoch.Index, sealed.Tournament,
							sealed.InputIndexLowerBound, sealed.InputIndexUpperBound})
					}
					break
				}
			}
			if !known {
				targets = append(targets, protectionTarget{index: sealed.EpochNumber, root: sealed.Tournament,
					lower: sealed.InputIndexLowerBound, upper: sealed.InputIndexUpperBound})
			}
		} else if err == nil {
			sealedErr = errors.New("current sealed epoch has no root tournament")
		}
	}
	if txsender.ShutdownOnly(ctx, errors.Join(discoveryErr, sealedErr)) {
		return nil, current, errors.Join(ctx.Err(), sealedErr)
	}
	reportErr := errors.Join(discoveryErr, sealedErr)
	defer func() {
		if !txsender.ShutdownOnly(ctx, reportErr) {
			s.reportProtectionDiscovery(app, protectionClockDiscovery, reportErr)
		}
	}()
	// Track the new seal before either diagnostic checks its response budget.
	trackSeal := app.Enabled && !app.IsForeclosed() && completionStatusAllowed(app.Status)
	if !trackSeal {
		delete(s.rootSeals, app.ID)
	} else if current != nil && !txsender.PassInvalid(deploymentErr) {
		if discoveryErr == nil {
			s.observeRootSeal(ctx, app, current.Tournament, facts)
		} else {
			// Attribute latest failures to the root visible at the policy block.
			s.rememberRootSeal(app.ID, current.Tournament)
		}
	}
	responseBudget, profileErr := sealResponseBudget(deployment, deploymentErr)
	clocks := make([]prtprotection.Clock, 0, len(targets))
	for _, target := range targets {
		clock, start := s.readProtectionClock(ctx, app, target, facts)
		if errors.Is(ctx.Err(), context.Canceled) {
			return clocks, current, sealedErr
		}
		reportErr = errors.Join(reportErr, clock.LocalJoinErr)
		clocks = append(clocks, clock)
		seal := rootSeal{root: target.root}
		if tracked, seen := s.rootSeals[app.ID]; seen && trackSeal {
			switch {
			case current != nil && target.root == current.Tournament && tracked.root == target.root:
				seal = tracked
			case current != nil && target.root == current.Tournament:
				// The new seal is visible, but this pass could not capture its anchor.
				seal.awaitingAnchor = true
			case sealedErr != nil && tracked.root == target.root:
				// The seal read failed. The anchor of this root still measures
				// its delay, but the root does not become the current seal.
				seal = tracked
			}
		}
		// The epoch list failed, so the local result of this root is unknown.
		seal.resultUnknown = target.epoch == nil && discoveryErr != nil
		s.reportSealBacklog(ctx, app, target, clock, facts, seal, responseBudget, start, profileErr)
	}
	return clocks, current, sealedErr
}

// A compatible deployment supplies the clock budget while the advancer
// identity or the verification write is pending. A refresh can reuse
// already verified evidence if the observation block remains valid.
func sealResponseBudget(deployment deploymentSnapshot, observationErr error) (*uint64, error) {
	evidence := deployment.Evidence
	checked := evidence.Candidate == deploymentCompatible && len(evidence.Rows) != 0 &&
		deployment.State != deploymentGeneration && deployment.Cause != deploymentCauseIdentityInvalid
	verified := observationErr == nil || deployment.State == deploymentCompatible ||
		deployment.CompatibleVerificationWritePending
	if checked && verified && !txsender.PassInvalid(observationErr) {
		return &evidence.Rows[RootLevel].ResponseBudget, nil
	}
	if observationErr != nil {
		return nil, observationErr
	}
	cause := deployment.Cause
	if cause == "" {
		cause = evidence.Cause
	}
	if cause == deploymentCauseComplete && evidence.Candidate != deploymentCompatible {
		cause = deploymentCause(evidence.Candidate)
	}
	if cause != "" {
		return nil, fmt.Errorf("root response budget unavailable: %s", cause)
	}
	return nil, errors.New("checked root response budget is unavailable")
}

func (s *Service) readProtectionClock(ctx context.Context, app *model.Application,
	target protectionTarget, facts txsender.BlockRef,
) (prtprotection.Clock, *uint64) {
	clock := prtprotection.Clock{EpochIndex: target.index, Root: target.root,
		Source: fmt.Sprintf("pinned root descriptor at block %d (%s)", facts.Number, facts.Hash)}
	if target.root == (common.Address{}) {
		clock.Err = errors.New("sealed root tournament identity is unavailable")
		return clock, nil
	}
	if target.epoch != nil && (target.epoch.ApplicationID != app.ID || target.epoch.Index != target.index) {
		clock.Err = errors.New("sealed epoch identity does not match application")
		return clock, nil
	}
	if target.epoch != nil && target.epoch.SubmittedAtBlock != nil && *target.epoch.SubmittedAtBlock <= facts.Number {
		clock.Commitment = target.epoch.Commitment
		clock = prtprotection.ReadStoredCommitmentClock(ctx, s.repository, app, clock, facts.Number)
		if errors.Is(clock.Err, prtprotection.ErrCommitmentClockUncovered) {
			return s.readUncoveredCommitmentClock(ctx, target.epoch, clock, facts), nil
		}
		return clock, nil
	}
	if app.Status == model.ApplicationStatus_Failed && !app.IsForeclosed() && target.epoch != nil &&
		target.epoch.Commitment != nil && target.epoch.MachineHash != nil {
		// FAILED observation does not fill submission locators. A third-party
		// join can protect the root before the local epoch has a locator.
		standing, err := s.readPinnedLocalStanding(ctx, target.epoch, clock.Root, facts)
		if err != nil {
			clock.LocalJoinErr = fmt.Errorf("read local commitment at root %s: %w", clock.Root, err)
		} else if standing.Joined {
			clock.Commitment = target.epoch.Commitment
			return pinnedCommitmentClock(clock, standing, facts), nil
		}
	}
	var descriptor TournamentDescriptor
	var err error
	stored, loadErr := s.repository.GetTournament(ctx, app.IApplicationAddress.Hex(), target.root.Hex())
	if loadErr != nil {
		s.Logger.Debug("failed to load committed root protection clock", "application", app.Name,
			"epoch", target.index, "root_tournament", target.root, "error", loadErr)
	}
	if loadErr == nil && stored != nil && stored.ApplicationID == app.ID && stored.EpochIndex == target.index &&
		stored.Address == target.root && isRootTournament(stored) &&
		stored.Snapshot.AsOfBlock >= stored.StartInstant &&
		s.tournamentObservationComplete(stored, stored.Snapshot.AsOfBlock, facts.Number) {
		// A completed observation already contains the immutable root clock.
		descriptor = TournamentDescriptor{Level: stored.Level, StartInstant: stored.StartInstant, Allowance: stored.Allowance}
		clock.Source = fmt.Sprintf("committed root descriptor at block %d", stored.Snapshot.AsOfBlock)
	} else {
		adapter, createErr := s.adapterFactory.CreateTournamentAdapter(target.root)
		if createErr != nil {
			clock.Err = createErr
			return clock, nil
		}
		descriptor, err = adapter.Descriptor(pinnedCallOpts(ctx, facts.Number))
	}
	switch {
	case err != nil:
		clock.Err = err
	case descriptor.Level != uint64(RootLevel):
		clock.Err = errors.New("protection descriptor is not a root tournament")
	case target.epoch != nil && descriptor.StartInstant != target.epoch.LastBlock:
		clock.Err = errors.New("root protection start does not match sealed epoch")
	default:
		end, addErr := prtprotection.ClosingBlock(descriptor.StartInstant, descriptor.Allowance)
		clock.Err = addErr
		if addErr == nil {
			clock.ClosingBlock = new(end)
			return clock, new(descriptor.StartInstant)
		}
	}
	return clock, nil
}

func (s *Service) readUncoveredCommitmentClock(ctx context.Context, epoch *model.Epoch, clock prtprotection.Clock,
	facts txsender.BlockRef,
) prtprotection.Clock {
	clock.Source = fmt.Sprintf("pinned commitment standing at block %d (%s)", facts.Number, facts.Hash)
	standing, err := s.readPinnedLocalStanding(ctx, epoch, clock.Root, facts)
	if err != nil {
		clock.Err = err
		return clock
	}
	return pinnedCommitmentClock(clock, standing, facts)
}

func (s *Service) readPinnedLocalStanding(
	ctx context.Context, epoch *model.Epoch, root common.Address, facts txsender.BlockRef,
) (CommitmentStanding, error) {
	if facts.Hash == (common.Hash{}) {
		return CommitmentStanding{}, errors.New("observation block hash is unavailable")
	}
	if epoch.TournamentAddress == nil || *epoch.TournamentAddress != root || epoch.LastBlock > facts.Number ||
		epoch.MachineHash == nil || epoch.Commitment == nil || *epoch.Commitment == (common.Hash{}) {
		return CommitmentStanding{}, errors.New("sealed epoch cannot authenticate the local commitment")
	}
	adapter, err := s.adapterFactory.CreateTournamentAdapter(root)
	if err != nil {
		return CommitmentStanding{}, err
	}
	ctx = withLiveBlock(ctx, facts.Number, facts.Hash)
	standing, err := adapter.CommitmentStanding(pinnedCallOpts(ctx, facts.Number), *epoch.Commitment)
	if err == nil && standing.Joined && (standing.FinalState != *epoch.MachineHash || standing.Claimer == (common.Address{})) {
		err = errors.New("pinned standing does not identify a live joined commitment")
	}
	return standing, err
}

func pinnedCommitmentClock(clock prtprotection.Clock, standing CommitmentStanding, facts txsender.BlockRef) prtprotection.Clock {
	clock.Source = fmt.Sprintf("pinned commitment standing at block %d (%s)", facts.Number, facts.Hash)
	switch {
	case !standing.Joined:
		clock.Err = errors.New("pinned standing does not identify a live joined commitment")
	case !standing.ClockRunning || standing.ClockDeadline == 0:
		clock.Err = errors.New("joined commitment clock is stopped or paused")
	default:
		clock.Err = nil
		clock.ClosingBlock = new(standing.ClockDeadline)
	}
	return clock
}

func (s *Service) protectionStopBoundary(ctx context.Context, app *model.Application, clocks []prtprotection.Clock) (*uint64, error) {
	if s.publicationStopped() {
		return new(uint64(0)), nil
	}
	if app.Status == model.ApplicationStatus_Failed || app.Status == model.ApplicationStatus_Diverged ||
		app.Status == model.ApplicationStatus_Corrupted {
		return new(uint64(0)), nil
	}
	if !app.Status.IsExecutionTerminal() || len(clocks) == 0 {
		return nil, nil
	}
	state, err := s.repository.GetEpochCompletionState(ctx, app.IApplicationAddress.Hex(), clocks[0].EpochIndex)
	if err != nil {
		return nil, err
	}
	if state == nil || state.Application == nil || state.Application.ID != app.ID ||
		state.Epoch == nil || state.Epoch.Index != clocks[0].EpochIndex {
		return nil, errors.New("protection stop boundary identity is unavailable")
	}
	if !state.Application.Enabled || !state.Application.Status.IsExecutionTerminal() {
		return nil, nil
	}
	if _, err := state.AllowsEpochCompletion(); err != nil {
		return nil, err
	}
	if state.Problem == nil || state.Problem.EpochIndex == math.MaxUint64 {
		return nil, nil
	}
	return new(state.Problem.EpochIndex + 1), nil
}

// The publication latch is set before this diagnostic scan. Failed root reads
// retain their own unavailable evidence and do not suppress another application.
func (s *Service) reportGlobalProtectionStop(ctx context.Context, through int64, cause error) {
	filter := repository.ApplicationFilter{ConsensusType: new(model.Consensus_PRT), Enabled: new(true)}
	for after := int64(0); after < through; {
		apps, err := s.repository.ListApplicationsByID(ctx, filter, after, through, deliveryApplicationPageSize)
		if err != nil {
			s.Logger.Error("PRT global stop deadline discovery unavailable", "clock_available", false, "cause", errors.Join(cause, err))
			return
		}
		if len(apps) == 0 {
			return
		}
		for _, app := range apps {
			after = app.ID
			prtprotection.ReportStop(ctx, s.Logger, s.repository, app, 0, cause)
			if ctx.Err() != nil {
				return
			}
		}
	}
}
