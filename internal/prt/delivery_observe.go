// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
)

// validatedObservationReference validates the selected head itself and the
// previously accepted finalized hash. Callers own their separate watermarks.
func (s *Service) validatedObservationReference(ctx context.Context, previous txsender.BlockRef) (txsender.BlockRef, error) {
	header, err := s.getDefaultBlockHeader(ctx)
	if err != nil {
		return txsender.BlockRef{}, err
	}
	candidate := txsender.BlockRef{Number: header.Number.Uint64(), Hash: header.Hash()}
	canonical, err := s.client.HeaderByNumber(ctx, new(big.Int).SetUint64(candidate.Number))
	if err != nil {
		return txsender.BlockRef{}, err
	}
	if canonical == nil {
		return txsender.BlockRef{}, fmt.Errorf("missing canonical header for policy block %d hash %s: %w",
			candidate.Number, candidate.Hash, txsender.ErrInconclusive)
	}
	if canonicalHash := canonical.Hash(); canonicalHash != candidate.Hash {
		return txsender.BlockRef{}, fmt.Errorf("policy block %d hash %s differs from canonical hash %s at that height: %w",
			candidate.Number, candidate.Hash, canonicalHash, txsender.ErrInconclusive)
	}
	if s.defaultBlock == model.DefaultBlock_Finalized && previous.Hash != (common.Hash{}) {
		if candidate.Number < previous.Number {
			return txsender.BlockRef{}, fmt.Errorf("finalized policy block %d hash %s is behind saved block %d hash %s: %w",
				candidate.Number, candidate.Hash, previous.Number, previous.Hash, txsender.ErrInconclusive)
		}
		old, readErr := s.client.HeaderByNumber(ctx, new(big.Int).SetUint64(previous.Number))
		if readErr != nil {
			return txsender.BlockRef{}, readErr
		}
		if old == nil {
			return txsender.BlockRef{}, fmt.Errorf(
				"missing canonical header for saved finalized block %d hash %s while checking policy block %d hash %s: %w",
				previous.Number, previous.Hash, candidate.Number, candidate.Hash, txsender.ErrInconclusive)
		}
		if old.Hash() != previous.Hash {
			return txsender.BlockRef{}, fmt.Errorf("%w: block %d saved_hash=%s canonical_hash=%s",
				txsender.ErrFinality, previous.Number, previous.Hash, old.Hash())
		}
	}
	return candidate, nil
}

// observe owns traversal and domain writes at the selected policy. A failed tournament
// rolls back its own interval, without discarding another tournament's progress.
func (s *Service) observe(ctx context.Context) error {
	filter := repository.ApplicationFilter{ConsensusType: new(model.Consensus_PRT), Enabled: new(true)}
	through, err := s.repository.GetApplicationIDBoundary(ctx, filter)
	if err != nil || through == 0 {
		if err == nil {
			s.deployments.removeInactive(nil)
			s.protectionNotices = nil
			s.closedRootJoins = nil
			s.rootSeals = nil
			s.stagedResults = nil
			s.iorWinners = nil
		}
		return err
	}
	wasStopped := s.publicationStopped()
	defer func() {
		if !wasStopped && s.publicationStopped() {
			s.reportGlobalProtectionStop(ctx, through, s.publicationFailure())
		}
	}()
	facts, err := s.validatedObservationReference(ctx, s.observerFacts)
	if err != nil {
		if errors.Is(err, txsender.ErrFinality) {
			s.stopPublication(err)
		}
		return err
	}
	s.observerFacts = facts
	var errs []error
	active := make(map[int64]struct{})
	activeDeployments := make(map[repository.DeploymentIdentity]struct{})
	for after := int64(0); after < through; {
		apps, listErr := s.repository.ListApplicationsByID(ctx, filter, after, through, deliveryApplicationPageSize)
		if listErr != nil {
			return errors.Join(append(errs, listErr)...)
		}
		if len(apps) == 0 {
			break
		}
		for _, app := range apps {
			active[app.ID] = struct{}{}
			activeDeployments[deploymentIdentity(app)] = struct{}{}
			after = app.ID
			if err = s.observeApplication(ctx, app, facts); err != nil {
				errs = append(errs, fmt.Errorf("observing PRT application %s: %w", app.Name, err))
			}
			if errors.Is(err, txsender.ErrFinality) || ctx.Err() != nil {
				return errors.Join(append(errs, ctx.Err())...)
			}
		}
	}
	s.deployments.removeInactive(activeDeployments)
	for key := range s.stagedResults {
		if _, ok := active[key.applicationID]; !ok {
			delete(s.stagedResults, key)
		}
	}
	for id := range s.iorWinners {
		if _, ok := active[id]; !ok {
			delete(s.iorWinners, id)
		}
	}
	for id := range s.protectionNotices {
		if _, ok := active[id]; !ok {
			delete(s.protectionNotices, id)
		}
	}
	for id := range s.closedRootJoins {
		if _, ok := active[id]; !ok {
			delete(s.closedRootJoins, id)
		}
	}
	for id := range s.rootSeals {
		if _, ok := active[id]; !ok {
			delete(s.rootSeals, id)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) observeApplication(ctx context.Context, app *model.Application, facts txsender.BlockRef) (resultErr error) {
	if !app.Enabled {
		s.clearTournamentObservationFailure(app.ID)
		delete(s.protectionNotices, app.ID)
		delete(s.closedRootJoins, app.ID)
		delete(s.rootSeals, app.ID)
		delete(s.iorWinners, app.ID)
		return nil
	}
	stored, storedErr := s.loadObservedTournaments(ctx, app, facts.Number)
	var deploymentErr error
	defer func() { resultErr = errors.Join(resultErr, deploymentErr, storedErr) }()
	ctx = s.withObservationLatest(ctx, app.ID, facts)
	s.warnZeroStagingPeriod(app)
	epochs, _, epochErr := getTournamentObservationEpochs(ctx, s.repository, app.Name)
	consensus, err := s.adapterFactory.CreateDaveConsensusAdapter(app.IConsensusAddress)
	if epochErr == nil && err == nil && len(epochs) == 0 &&
		app.Status == model.ApplicationStatus_OK && app.LastTournamentCheckBlock == 0 {
		// Registration at latest does not establish visibility at this observation block.
		opts := pinnedCallOpts(withLiveBlock(ctx, facts.Number, facts.Hash), facts.Number)
		if _, visibilityErr := consensus.GetCurrentSealedEpoch(opts); errors.Is(visibilityErr, bind.ErrNoCode) {
			// No seal is visible yet, so the first seal of the deployment is new in a later pass.
			s.observeRootSeal(ctx, app, common.Address{}, facts)
			return nil
		}
	}
	var deployment deploymentSnapshot
	if err == nil {
		deployment, deploymentErr = s.observeDeployment(ctx, app, consensus, facts)
	}
	protectionConsensus := consensus
	if deployment.Cause == deploymentCauseApplicationLinkMismatch {
		// The refused Dave cannot supply a root for this application. Keep
		// reporting clocks from the application's authenticated local epochs.
		protectionConsensus = nil
	}
	clocks, sealed, sealErr := s.observeProtection(ctx, app, epochs, protectionConsensus, facts, deployment,
		errors.Join(epochErr, err), deploymentErr)
	state := deployment.State
	if errors.Is(deploymentErr, txsender.ErrFinality) {
		return nil // The deferred result includes the finality contradiction.
	}
	canCompare := completionStatusAllowed(app.Status) && deploymentAllowsVerdict(state)
	for key := range s.protectionNotices[app.ID] {
		if key.kind == protectionStopWinner && (app.IsForeclosed() || !canCompare) ||
			key.kind == protectionFailedRoot && app.IsForeclosed() {
			delete(s.protectionNotices[app.ID], key)
		}
	}
	if deploymentErr == nil && epochErr == nil && sealErr == nil {
		s.reportRootJoinClosures(ctx, app, epochs, clocks, protectionConsensus, facts, sealed, deployment)
	}
	s.reportProtectionStops(ctx, app, clocks, facts, state, deploymentErr)
	s.reportIncompatibleBonds(app, stored, facts, deployment)
	if ctx.Err() != nil {
		return errors.Join(epochErr, err, ctx.Err())
	}
	if epochErr != nil || err != nil {
		return errors.Join(epochErr, err)
	}
	var admission *repository.DeploymentAssessment
	identityMismatch := false
	if deploymentErr == nil && deployment.Evidence.Alpha6Shape && deploymentAllowsVerdict(state) &&
		app.Status != model.ApplicationStatus_Corrupted && app.Status != model.ApplicationStatus_Failed {
		if sealErr == nil && sealed != nil {
			sealErr = s.validateObservationBlock(ctx, facts)
			if errors.Is(sealErr, txsender.ErrFinality) {
				return sealErr
			}
		}
		if sealErr == nil && sealed != nil {
			for _, epoch := range epochs {
				if epoch.Index == sealed.EpochNumber && epoch.LastBlock <= facts.Number &&
					!matchesCurrentSeal(epoch, *sealed) {
					identityMismatch = true
					sealErr = s.setAssessedApplicationCorrupted(ctx, app, deployment.Admission,
						"epoch %d has inconsistent Dave root identity or input bounds", epoch.Index)
					break
				}
			}
		}
		if sealErr == nil && sealed != nil {
			admission = deployment.Admission
		}
	}
	var observeErr error
	if deployment.Evidence.Alpha6Shape && storedErr == nil {
		observeErr = s.observeStoredTournaments(ctx, app, epochs, consensus, facts, stored, admission)
		if errors.Is(observeErr, txsender.ErrFinality) {
			return errors.Join(observeErr, sealErr)
		}
		// The rival report reads stored rows and writes nothing. It also runs
		// while the application is FAILED (STAT-6 has no exception for FAILED).
		if canCompare || app.Status == model.ApplicationStatus_Failed && deploymentAllowsVerdict(state) {
			observeErr = errors.Join(observeErr, s.reportDifferentRootJoins(ctx, app, epochs, facts))
		}
		if deploymentAllowsVerdict(state) && app.Status != model.ApplicationStatus_Corrupted && !identityMismatch {
			observeErr = errors.Join(observeErr, s.reportObservedDisputeLosses(ctx, app, facts))
		}
	}
	if ctx.Err() != nil {
		return errors.Join(observeErr, ctx.Err())
	}
	if deploymentErr != nil || !deploymentAllowsVerdict(state) {
		return observeErr
	}
	viewErr := errors.Join(observeErr, sealErr)
	if invalidObservation(viewErr) {
		return viewErr
	}
	if app.Status == model.ApplicationStatus_Failed {
		return errors.Join(observeErr, s.observeFailedStage(ctx, app, epochs, consensus, facts))
	}
	if app.Status == model.ApplicationStatus_Corrupted || identityMismatch {
		return errors.Join(observeErr, sealErr)
	}
	if app.IsForeclosed() {
		observeErr = errors.Join(observeErr, s.markForeclosedEpochs(ctx, app, facts.Number, deployment.Admission))
	}
	reconcileErr := s.reconcileAcceptedEpochs(ctx, app, epochs, consensus, facts.Number, admission != nil)
	if s.reportEpochAdmissionWait(ctx, app, facts, reconcileErr) || admission == nil || invalidObservation(reconcileErr) {
		return errors.Join(observeErr, sealErr, reconcileErr)
	}
	stageErr := s.observeCurrentStage(ctx, app, epochs, consensus, facts, admission)
	s.reportEpochAdmissionWait(ctx, app, facts, stageErr)
	return errors.Join(observeErr, reconcileErr, stageErr)
}

func (s *Service) reportEpochAdmissionWait(ctx context.Context, app *model.Application, facts txsender.BlockRef, err error) bool {
	wait, waiting := errors.AsType[*epochAdmissionWait](err)
	if waiting && ctx.Err() == nil {
		if s.protectionNoticeDue(app.ID, protectionNoticeKey{kind: protectionEpochAdmission}, protectionNoticeIdentity{}) {
			s.Logger.Warn("PRT observation waits for deployment admission", "writer", wait.writer,
				stageApplicationField, app.Name, "epoch_index", wait.epoch, observationBlockField, facts.Number)
		}
	}
	return waiting
}

// loadObservedTournaments reports durable failures independently of live
// consensus reads. The same inventory supplies the observation targets.
func (s *Service) loadObservedTournaments(ctx context.Context, app *model.Application, head uint64) ([]*model.Tournament, error) {
	stored, _, err := s.repository.ListTournaments(ctx, app.Name, repository.TournamentFilter{}, repository.Pagination{}, false)
	if err != nil {
		return nil, err
	}
	for _, tournament := range stored {
		s.logFailedRootTournament(app, tournament, head)
	}
	return stored, nil
}

func (s *Service) observeStoredTournaments(
	ctx context.Context, app *model.Application, epochs []*model.Epoch, consensus DaveConsensusAdapter, facts txsender.BlockRef,
	stored []*model.Tournament, admission *repository.DeploymentAssessment,
) error {
	known := make(map[common.Address]bool, len(stored))
	var targets []*model.Tournament
	for _, tournament := range stored {
		known[tournament.Address] = true
		if tournament.Snapshot.AsOfBlock < facts.Number &&
			!s.tournamentObservationComplete(tournament, tournament.Snapshot.AsOfBlock, facts.Number) {
			targets = append(targets, tournament)
		}
	}
	for _, epoch := range epochs {
		if epoch.TournamentAddress != nil && epoch.LastBlock <= facts.Number && !known[*epoch.TournamentAddress] {
			targets = append(targets, &model.Tournament{ApplicationID: app.ID, EpochIndex: epoch.Index,
				Address: *epoch.TournamentAddress, StartInstant: epoch.LastBlock})
		}
	}
	if len(targets) == 0 {
		if failure, exists := s.observationFailures[app.ID]; exists && facts.Number >= failure.lastHead {
			s.clearTournamentObservationFailure(app.ID)
		}
		return nil
	}
	if err := s.validateObservationBlock(ctx, facts); err != nil {
		return err
	}
	ctx = withLiveBlock(ctx, facts.Number, facts.Hash)
	levels, err := consensus.TournamentLevelCount(pinnedCallOpts(ctx, facts.Number))
	if err == nil && levels == 0 {
		err = errors.New("tournament level count is zero")
	}
	if err != nil {
		s.recordTournamentObservationFailure(ctx, app, facts.Number, tournamentObservationStart(targets[0]), err)
		return err
	}
	epochsByIndex := make(map[uint64]*model.Epoch, len(epochs))
	for _, epoch := range epochs {
		epochsByIndex[epoch.Index] = epoch
	}
	var errs []error
	var failedFrom *uint64
	completed := false
	for _, target := range targets {
		epoch := epochsByIndex[target.EpochIndex]
		var loadErr error
		if epoch == nil {
			epoch, loadErr = s.repository.GetEpoch(ctx, app.IApplicationAddress.Hex(), target.EpochIndex)
		}
		if loadErr != nil || epoch == nil {
			errs = append(errs, errors.Join(loadErr, fmt.Errorf("missing epoch for %s", target.Address)))
			if failedFrom == nil {
				failedFrom = new(tournamentObservationStart(target))
			}
			continue
		}
		var expected *uint64
		if known[target.Address] {
			expected = new(target.Snapshot.AsOfBlock)
		}
		batches, readErr := s.gatherTournamentData(ctx, app, epoch, TournamentLevel(target.Level), target.ParentMatchIDHash,
			target.ParentTournamentAddress, target.Address, levels, facts.Number, nil, nil)
		if errors.Is(readErr, txsender.ErrStale) {
			// An interior block can become stale. If the protected endpoint
			// also changed, apply the configured policy's contradiction rule.
			readErr = errors.Join(readErr, s.validateObservationBlock(ctx, facts))
		}
		if readErr == nil && len(batches) > 0 {
			// Revalidate after all reads and before publishing this complete unit.
			readErr = s.validateObservationBlock(ctx, facts)
			if readErr == nil {
				root := batches[0].Tournament
				if root.Level == uint64(RootLevel) && root.Snapshot.FinalStateHash != nil {
					batches[0].RootResultAdmission = admission
				}
				readErr = s.repository.StoreTournamentInterval(ctx, app.ID, expected, batches)
				if errors.Is(readErr, repository.ErrEpochEvidenceConflict) {
					readErr = s.setAssessedApplicationCorrupted(ctx, app, admission,
						"root %s result conflicts with epoch evidence: %v", target.Address, readErr)
				}
				if readErr == nil {
					app.LastTournamentCheckBlock = max(app.LastTournamentCheckBlock, facts.Number)
					s.logTournamentObservationRetirement(app, batches, facts.Number)
					for _, batch := range batches {
						s.logFailedRootTournament(app, batch.Tournament, facts.Number)
					}
				}
			}
		}
		if readErr != nil {
			errs = append(errs, fmt.Errorf("tournament %s interval: %w", target.Address, readErr))
			if !errors.Is(readErr, repository.ErrTournamentIntervalStale) && failedFrom == nil {
				failedFrom = new(tournamentObservationStart(target))
			}
		} else if len(batches) > 0 {
			completed = true
		}
		if errors.Is(readErr, txsender.ErrFinality) || ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
	}
	passErr := errors.Join(errs...)
	if failedFrom != nil {
		s.recordTournamentObservationFailure(ctx, app, facts.Number, *failedFrom, passErr)
	} else if completed {
		s.clearTournamentObservationFailure(app.ID)
	}
	return passErr
}

func tournamentObservationStart(tournament *model.Tournament) uint64 {
	return max(tournament.StartInstant, tournament.Snapshot.AsOfBlock+1)
}

// An invalidated view cannot authorize another observation write.
func invalidObservation(err error) bool {
	return txsender.HardFailure(err) || errors.Is(err, txsender.ErrNonCanonical) || errors.Is(err, txsender.ErrStale)
}

func (s *Service) validateObservationBlock(ctx context.Context, facts txsender.BlockRef) error {
	header, err := s.client.HeaderByNumber(ctx, new(big.Int).SetUint64(facts.Number))
	if err != nil {
		return err
	}
	if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != facts.Number {
		return txsender.ErrInconclusive
	}
	if header.Hash() == facts.Hash {
		return nil
	}
	if s.defaultBlock != model.DefaultBlock_Finalized {
		return txsender.ErrStale
	}
	err = fmt.Errorf("%w: observation block %d selected_hash=%s canonical_hash=%s",
		txsender.ErrFinality, facts.Number, facts.Hash, header.Hash())
	s.stopPublication(err)
	return err
}

func completionStatusAllowed(status model.ApplicationStatus) bool {
	return status == model.ApplicationStatus_OK || status.IsExecutionTerminal()
}

const tournamentRetirementReasonField = "reason"

// logTournamentObservationRetirement runs only for newly committed observation units.
func (s *Service) logTournamentObservationRetirement(app *model.Application, batches []*repository.TournamentEventBatch, head uint64) {
	for _, batch := range batches {
		t := batch.Tournament
		reason := s.tournamentObservationRetirementReason(t, t.Snapshot.AsOfBlock, head)
		if reason == "" {
			continue
		}
		mode := tournamentReaderOnly
		if s.submissionEnabled {
			mode = "submitting"
		}
		fields := []any{"application", app.Name, childEpochLogField, t.EpochIndex, disputeTournamentField, t.Address,
			"last_observed_block", t.Snapshot.AsOfBlock, tournamentRetirementReasonField, reason, "mode", mode,
			"standing", t.Snapshot.Standing}
		if t.Snapshot.BondRecovery.Claimer != nil {
			fields = append(fields, "recipient", *t.Snapshot.BondRecovery.Claimer)
		}
		if s.submissionEnabled && s.txOptsFactory != nil {
			fields = append(fields, "signer", s.txOptsFactory.From())
		}
		s.Logger.Info("Stopped observing completed tournament", fields...)
	}
}
