// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"slices"
	"time"

	"github.com/cartesi/rollups-node/internal/appstatus"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/core/types"
)

type claimObservationRepository interface {
	ListApplicationsByID(context.Context, repository.ApplicationFilter, int64, int64, uint64) ([]*model.Application, error)
	GetApplication(context.Context, string) (*model.Application, error)
	GetEventLastCheckBlock(context.Context, int64, model.MonitoredEvent) (uint64, error)
	UpdateEventLastCheckBlock(context.Context, []int64, model.MonitoredEvent, uint64) error
	ReadClaimRoots(context.Context, int64, uint64) (repository.ClaimRoots, error)
	GetEpoch(context.Context, string, uint64) (*model.Epoch, error)
	StoreClaimFacts(context.Context, int64, uint64, uint64, []repository.ClaimFact) error
	SelectClaimDiagnosticsPage(context.Context, repository.ClaimCursor, uint64, bool) (repository.ClaimPage, error)
	ReadCoveringClaimAcceptance(context.Context, int64, uint64, uint64) (*repository.CoveringClaimAcceptance, error)
	RefreshEpochStage(context.Context, int64, uint64, repository.ClaimFact) error
	SelectQuorumSubmissionsPage(context.Context, repository.ClaimCursor, uint64) (repository.ClaimPage, error)
	StoreEpochSubmission(context.Context, int64, uint64, repository.EpochEvent, *repository.DeploymentAssessment) error
	ReconcileEpochClaim(context.Context, repository.EpochClaimRequest) (repository.EpochClaimResult, error)
	MarkForeclosedEpochs(context.Context, repository.ForeclosureRequest) (repository.ForeclosureResult, error)
	appstatus.Repository
}

type claimObservationBlockchain interface {
	claimReference(context.Context, uint64) (txsender.BlockRef, error)
	scanClaims(context.Context, *model.Application, uint64, *claimRead, uint64) (*claimScan, error)
	scanClaimAlerts(context.Context, *model.Application, uint64, *claimRead, uint64) (*claimScan, error)
	claimForeclosedAt(context.Context, *model.Application, txsender.BlockRef) (bool, error)
	claimStageOpenAt(context.Context, *model.Application, *model.Epoch, observedClaim, txsender.BlockRef) (bool, error)
	checkClaimRead(context.Context, txsender.BlockRef) error
	claimStageLocatorCanonical(context.Context, *model.Application, *model.Epoch, uint64) (bool, error)
	findCoveringAcceptance(
		context.Context, *model.Application, *model.Epoch, uint64, txsender.BlockRef,
	) (*repository.CoveringClaimAcceptance, error)
	findReplacementStage(context.Context, *model.Application, *model.Epoch, txsender.BlockRef) (*repository.EpochEvent, error)
	firstEqualVote(context.Context, *model.Application, *model.Epoch, uint64, txsender.BlockRef) (*repository.EpochEvent, error)
}

type pendingObservedClaim struct {
	observedClaim
	element                                *list.Element
	reason                                 string
	cause                                  string
	mismatch                               string
	machineStopped, reportedStopAcceptance bool
}

// The verification cursor can lag. After a restart, replay from it and
// compare already committed fact ranges without depending on local proofs.
type claimObservation struct {
	safe            uint64
	loaded          bool
	read            *claimRead
	pending         map[observedClaimKey]*pendingObservedClaim
	order           list.List
	fresh           []observedClaimKey
	voteThrough     map[uint64]txsender.BlockRef
	warnings        [claimWarningKinds]claimWarning
	foreclosureWait claimWarning
	alertRead       *claimRead
	alertPending    map[observedClaimKey]observedClaim
}

const (
	claimApplicationField = "application"
	claimAddressField     = "address"
	claimSourceField      = "source"
	claimPhaseStaged      = "staged"
	claimPhaseAccepted    = "accepted"
)

type claimWarningKind uint8

const (
	claimWarningPending claimWarningKind = iota
	claimWarningObservation
	claimWarningCheckpoint
	claimWarningStageAlert
	claimWarningKinds
)

type claimWarning struct {
	cause string
	at    time.Time
}

type claimVisitProgress struct {
	advanced  bool
	completed bool
}

type independentClaimObserver struct {
	repository          claimObservationRepository
	blockchain          claimObservationBlockchain
	logger              *slog.Logger
	policy              model.DefaultBlock
	maxRange            uint64
	budget              time.Duration
	quorumPage          repository.ClaimCursor
	after               int64
	apps                map[int64]*claimObservation
	zeroStagingWarnings map[int64]struct{}
	selectionWarnedAt   time.Time
}

var errClaimObservationInactive = errors.New("claim observation application is inactive")

func (o *independentClaimObserver) observe(ctx context.Context, head uint64) (bool, error) {
	started := time.Now()
	visited := map[int64]bool{}
	reschedule := false
	for len(visited) < int(claimPageSize) && (len(visited) == 0 || time.Since(started) < o.budget) {
		filter := repository.ApplicationFilter{Enabled: new(true),
			ConsensusTypes: []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum}}
		apps, err := o.repository.ListApplicationsByID(ctx, filter, o.after, math.MaxInt64, 1)
		if err == nil && len(apps) == 0 && o.after != 0 {
			apps, err = o.repository.ListApplicationsByID(ctx, filter, 0, math.MaxInt64, 1)
		}
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if time.Since(o.selectionWarnedAt) >= claimWarningInterval {
				o.logger.Warn("Cannot select applications for claim observation", "error", err)
				o.selectionWarnedAt = time.Now()
			}
			return reschedule, nil
		}
		if len(apps) == 0 {
			o.apps = nil
			o.after = 0
			break
		}
		app := apps[0]
		// An eligible-ID gap proves these cached owners were removed or disabled.
		// Dropping the whole unit is safe because the durable R has not moved.
		for id := range o.apps {
			passed := o.after < id && id <= app.ID
			if app.ID <= o.after {
				passed = o.after < id || id <= app.ID
			}
			if passed && id != app.ID {
				delete(o.apps, id)
			}
		}
		if visited[app.ID] {
			break
		}
		visited[app.ID] = true
		o.warnZeroStagingPeriod(app)
		o.after = app.ID
		state := o.apps[app.ID]
		if state == nil {
			state = &claimObservation{pending: map[observedClaimKey]*pendingObservedClaim{}}
			if o.apps == nil {
				o.apps = map[int64]*claimObservation{}
			}
			o.apps[app.ID] = state
		}
		if !state.loaded {
			safe, readErr := o.repository.GetEventLastCheckBlock(ctx, app.ID, model.MonitoredEvent_ClaimAccepted)
			if readErr != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				if errors.Is(readErr, repository.ErrNotFound) {
					delete(o.apps, app.ID)
					continue
				}
				o.warn(app, state, claimWarningCheckpoint, "checkpoint_read", readErr.Error())
				continue
			}
			state.safe, state.loaded = safe, true
		}
		progressed, visitErr := o.visit(ctx, app, state)
		if visitErr == repository.ErrApplicationDisabled {
			delete(o.apps, app.ID)
			if err := ctx.Err(); err != nil {
				return false, err
			}
			continue
		}
		if !txsender.HardFailure(visitErr) && !errors.Is(visitErr, repository.ErrEpochEvidenceConflict) &&
			app.IsForeclosed() && ctx.Err() == nil {
			visitErr = errors.Join(visitErr, o.markForeclosed(ctx, app, state, head))
		}
		if !txsender.HardFailure(visitErr) && !errors.Is(visitErr, txsender.ErrNonCanonical) &&
			!errors.Is(visitErr, repository.ErrEpochEvidenceConflict) && ctx.Err() == nil &&
			!app.IsForeclosed() && app.LastInputCheckBlock < head {
			alertErr := o.observeStageAlerts(ctx, app, state, head)
			if errors.Is(alertErr, txsender.ErrNonCanonical) {
				state.alertRead, state.alertPending = nil, nil
			}
			// The alert scan cannot block projection or write a verdict.
			if txsender.HardFailure(alertErr) {
				return false, alertErr
			}
			if alertErr != nil && !errors.Is(alertErr, errClaimDeploymentPending) {
				o.warn(app, state, claimWarningStageAlert, claimErrorCause(alertErr), alertErr.Error())
			}
		} else if app.IsForeclosed() || app.LastInputCheckBlock >= head {
			state.alertRead, state.alertPending = nil, nil
		}
		if ctx.Err() != nil {
			return false, errors.Join(visitErr, ctx.Err())
		}
		if txsender.HardFailure(visitErr) {
			return false, visitErr
		}
		if errors.Is(visitErr, errClaimObservationInactive) || errors.Is(visitErr, repository.ErrNotFound) {
			delete(o.apps, app.ID)
			continue
		}
		if errors.Is(visitErr, txsender.ErrNonCanonical) {
			delete(o.apps, app.ID)
		}
		if visitErr != nil {
			if errors.Is(visitErr, errClaimDeploymentPending) {
				o.logger.Debug("Claim observation waits for deployment", claimApplicationField, app.Name)
			} else {
				o.warn(app, state, claimWarningObservation, claimErrorCause(visitErr), visitErr.Error())
			}
		} else if claim := state.example(); claim != nil {
			reason, cause := claim.reason, claim.cause
			if reason == "" {
				reason = "input coverage or local validation is incomplete"
			}
			o.warn(app, state, claimWarningPending, cause, reason)
		}
		reschedule = reschedule || progressed.advanced && state.read != nil && state.read.At.Number < head ||
			progressed.completed && len(state.pending) > 0
	}
	return reschedule, nil
}

// Votes are independent of the stage-and-accept stream. In particular, a
// peer's equal vote can precede this node's own vote by more than one tick.
func (o *independentClaimObserver) observeQuorumSubmissions(ctx context.Context, head uint64) error {
	page, err := o.repository.SelectQuorumSubmissionsPage(ctx, o.quorumPage, claimPageSize)
	if err != nil {
		return err
	}
	o.quorumPage.AfterApplicationID = page.ApplicationID
	var result error
	for _, work := range page.Work {
		app := work.Application
		observed := head
		if app.IsForeclosed() && observed > app.ForecloseBlock {
			observed = app.ForecloseBlock
		}
		o.quorumPage.Advance(work, page)
		if work.Epoch.LastBlock >= observed {
			continue
		}
		at, err := o.blockchain.claimReference(ctx, observed)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		state := o.apps[app.ID]
		if state == nil {
			state = &claimObservation{pending: make(map[observedClaimKey]*pendingObservedClaim)}
			if o.apps == nil {
				o.apps = make(map[int64]*claimObservation)
			}
			o.apps[app.ID] = state
		}
		epoch, err := o.repository.GetEpoch(ctx, app.IApplicationAddress.Hex(), work.Epoch.Index)
		if err != nil || epoch == nil {
			result = errors.Join(result, err)
			continue
		}
		_, err = o.observeEpoch(ctx, app, epoch, state, at)
		result = errors.Join(result, err)
		if ctx.Err() != nil || txsender.HardFailure(err) {
			break
		}
	}
	return result
}

func (o *independentClaimObserver) warnZeroStagingPeriod(app *model.Application) {
	if app.ClaimStagingPeriod != 0 {
		return
	}
	if _, warned := o.zeroStagingWarnings[app.ID]; warned {
		return
	}
	if o.zeroStagingWarnings == nil {
		o.zeroStagingWarnings = make(map[int64]struct{})
	}
	o.zeroStagingWarnings[app.ID] = struct{}{}
	o.logger.Warn("The claim staging period is zero. A claim can be accepted in its staging block. "+
		"The guardian has no guaranteed time to foreclose in response to a wrong result, including one caused by a defect in this node. "+
		"With finalized observation, the node can first see the stage after accept.",
		"condition", "zero_claim_staging_period", claimApplicationField, app.Name, claimAddressField, app.IApplicationAddress,
		"consensus", app.ConsensusType, "claim_staging_period", app.ClaimStagingPeriod)
}

// Admission is soft and applies between app visits. Complete this finite unit
// without a poll-derived child deadline. Ordinary I/O timeouts and shutdown apply.
func (o *independentClaimObserver) visit(ctx context.Context, app *model.Application, s *claimObservation) (claimVisitProgress, error) {
	progressed := claimVisitProgress{}
	cursor := s.safe
	if s.read != nil {
		if err := o.blockchain.checkClaimRead(ctx, s.read.At); err != nil {
			return progressed, err
		}
		cursor = s.read.At.Number
	}

	old := s.order.Front()
	// Publish the next complete range before doing any comparison. A local
	// proof, vote lookup, or verdict error cannot hold the fact cursor.
	batch, factErr := o.blockchain.scanClaims(ctx, app, cursor, s.read, o.maxRange)
	if factErr == nil && batch != nil {
		factErr = o.publishClaimFacts(ctx, app, cursor, batch)
		if factErr == repository.ErrApplicationDisabled {
			return progressed, factErr
		}
		if factErr == nil {
			factErr = s.adopt(batch)
			progressed.advanced = factErr == nil && batch.Read.At.Number > cursor
		}
	}
	factErr = o.reportFactError(ctx, app, factErr)
	if txsender.HardFailure(factErr) || errors.Is(factErr, txsender.ErrNonCanonical) ||
		errors.Is(factErr, repository.ErrEpochEvidenceConflict) || ctx.Err() != nil {
		return progressed, errors.Join(factErr, ctx.Err())
	}

	var compareErr error
	pendingBefore := len(s.pending)
	if old != nil {
		claim := old.Value.(*pendingObservedClaim)
		if !slices.Contains(s.fresh, claim.Key) {
			compareErr = o.visitClaim(ctx, app, s, claim)
		}
	}
	for _, key := range s.fresh {
		if claim := s.pending[key]; claim != nil {
			compareErr = errors.Join(compareErr, o.visitClaim(ctx, app, s, claim))
		}
		if ctx.Err() != nil {
			return progressed, errors.Join(compareErr, ctx.Err())
		}
	}
	compareErr = errors.Join(factErr, compareErr)
	if errors.Is(compareErr, errClaimObservationInactive) || errors.Is(compareErr, repository.ErrNotFound) {
		return progressed, compareErr
	}
	progressed.completed = len(s.pending) < pendingBefore
	s.fresh = nil
	safe := cursor
	if s.read != nil {
		safe = s.read.At.Number
	}
	for _, claim := range s.pending {
		source := claim.Stage
		if source == nil {
			source = claim.Acceptance
		}
		if source == nil || source.BlockNumber == 0 {
			return progressed, errors.Join(compareErr, txsender.ErrInconclusive)
		}
		if source.BlockNumber <= safe {
			safe = source.BlockNumber - 1
		}
	}
	if safe > s.safe {
		if err := o.repository.UpdateEventLastCheckBlock(ctx, []int64{app.ID}, model.MonitoredEvent_ClaimAccepted, safe); err != nil {
			return progressed, errors.Join(compareErr, fmt.Errorf("save claim verification checkpoint: %w", err))
		}
		s.safe = safe
	}
	return progressed, compareErr
}

func (o *independentClaimObserver) visitClaim(
	ctx context.Context, app *model.Application, state *claimObservation, claim *pendingObservedClaim,
) error {
	err := o.evaluate(ctx, app, state, claim)
	if state.pending[claim.Key] != nil {
		state.order.MoveToBack(claim.element)
	}
	return err
}

func (o *independentClaimObserver) publishClaimFacts(ctx context.Context, app *model.Application, from uint64, batch *claimScan) error {
	facts := make([]repository.ClaimFact, 0, len(batch.Claims))
	for _, claim := range batch.Claims {
		covered, ok := new(big.Int).SetString(claim.Key.Covered, claimDecimalRadix)
		if !ok || !covered.IsUint64() {
			return fmt.Errorf("%w: invalid claim window %q", repository.ErrEpochEvidenceConflict, claim.Key.Covered)
		}
		fact := repository.ClaimFact{WindowEnd: covered.Uint64(), Machine: claim.Key.Machine, Outputs: claim.Outputs,
			Stage: claimEvent(claim.Stage), Acceptance: claimEvent(claim.Acceptance)}
		if o.policy.Provisional() {
			old, err := o.readEpoch(ctx, app, fact.WindowEnd)
			if err != nil {
				return err
			}
			if old != nil && old.StagedAtBlock != nil && old.StagedTransactionHash != nil {
				original := repository.EpochEvent{Block: *old.StagedAtBlock, TransactionHash: *old.StagedTransactionHash}
				if fact.Stage != nil && *fact.Stage != original {
					canonical, err := o.blockchain.claimStageLocatorCanonical(ctx, app, old, batch.Read.At.Number)
					if err != nil {
						return err
					}
					if !canonical {
						fact.ReplacedStage = &original
					}
				} else if fact.Stage == nil && old.AcceptedAtBlock == nil {
					replacement, err := o.blockchain.findReplacementStage(ctx, app, old, batch.Read.At)
					if err != nil {
						return err
					}
					if replacement != nil && *replacement != original {
						fact.Stage, fact.ReplacedStage = replacement, &original
					}
				}
			}
		}
		facts = append(facts, fact)
	}
	return o.repository.StoreClaimFacts(ctx, app.ID, from, batch.Read.At.Number, facts)
}

func claimEvent(log *types.Log) *repository.EpochEvent {
	if log == nil {
		return nil
	}
	return &repository.EpochEvent{Block: log.BlockNumber, TransactionHash: log.TxHash}
}

func (o *independentClaimObserver) reportFactError(ctx context.Context, app *model.Application, err error) error {
	if !errors.Is(err, repository.ErrEpochEvidenceConflict) {
		return err
	}
	current, readErr := o.repository.GetApplication(ctx, app.IApplicationAddress.Hex())
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	if current == nil || current.ID != app.ID || !current.Enabled {
		return errClaimObservationInactive
	}
	if current.Status == model.ApplicationStatus_Corrupted || current.Status == model.ApplicationStatus_Diverged {
		return err
	}
	return errors.Join(err, appstatus.RecordCorruption(ctx, o.logger, o.repository, current,
		fmt.Sprintf("claim fact projection conflict: %v", err)))
}

func (o *independentClaimObserver) markForeclosed(
	ctx context.Context, app *model.Application, state *claimObservation, head uint64,
) error {
	result := repository.ForeclosureResult{
		WaitCause: repository.ForeclosureObservationPolicy,
		Block:     app.ForecloseBlock, TransactionHash: app.ForecloseTransaction,
		InputCoverage: app.LastInputCheckBlock, ApplicationStatus: app.Status,
	}
	if o.policy == model.DefaultBlock_Finalized {
		var err error
		result, err = o.repository.MarkForeclosedEpochs(ctx, repository.ForeclosureRequest{ApplicationID: app.ID, ObservedBlock: head})
		if err != nil {
			return err
		}
	}
	fields := []any{claimApplicationField, app.Name, claimAddressField, app.IApplicationAddress,
		"foreclose_block", result.Block, "foreclose_transaction", result.TransactionHash, "observation_policy", o.policy,
		"observed_head", head, "application_status", result.ApplicationStatus, "input_coverage", result.InputCoverage}
	if o.policy == model.DefaultBlock_Finalized {
		fields = append(fields, "claim_fact_coverage", result.ConsensusCoverage)
	}
	wait := &state.foreclosureWait
	if !result.Ready {
		cause := string(result.WaitCause)
		if wait.at.IsZero() || cause != wait.cause ||
			(result.WaitCause != repository.ForeclosureObservationPolicy && time.Since(wait.at) >= claimWarningInterval) {
			o.logger.Warn("Waiting to classify foreclosed epochs", append(fields, "cause", result.WaitCause)...)
			*wait = claimWarning{cause: cause, at: time.Now()}
		}
	} else {
		switch {
		case result.Changed > 0:
			o.logger.Info("Marked unaccepted epochs foreclosed", append(fields, "epochs", result.Changed)...)
		case !wait.at.IsZero():
			o.logger.Info("Foreclosed epoch classification is up to date", fields...)
		}
		*wait = claimWarning{}
	}
	return nil
}

func (s *claimObservation) adopt(batch *claimScan) error {
	// Validate all cross-range merges before changing any cached fact or read.
	for _, fact := range batch.Claims {
		if old := s.pending[fact.Key]; old != nil && (old.Outputs != fact.Outputs || fact.Stage != nil ||
			fact.Acceptance != nil && old.Acceptance != nil) {
			return txsender.ErrInconclusive
		}
	}
	s.fresh = nil
	for _, fact := range batch.Claims {
		claim := s.pending[fact.Key]
		if claim == nil {
			claim = &pendingObservedClaim{observedClaim: fact}
			claim.element = s.order.PushBack(claim)
			s.pending[fact.Key] = claim
		}
		if fact.Acceptance != nil {
			claim.Acceptance = fact.Acceptance
		}
		s.fresh = append(s.fresh, fact.Key)
	}
	read := batch.Read
	s.read = &read
	return nil
}

func (s *claimObservation) remove(claim *pendingObservedClaim) {
	delete(s.pending, claim.Key)
	s.order.Remove(claim.element)
}

func (o *independentClaimObserver) evaluate(ctx context.Context, app *model.Application, s *claimObservation,
	claim *pendingObservedClaim) error {
	covered, ok := new(big.Int).SetString(claim.Key.Covered, claimDecimalRadix)
	if !ok {
		return txsender.ErrInconclusive
	}
	if !covered.IsUint64() {
		return txsender.ErrInconclusive
	}
	epoch, err := o.readEpoch(ctx, app, covered.Uint64())
	if err != nil {
		return err
	}
	if epoch != nil {
		if epoch.CalculatedOutputsRoot == nil {
			claim.cause, claim.reason = "local_validation", "waiting for the local epoch result"
			return nil
		}
		result, err := o.observeEpoch(ctx, app, epoch, s, s.read.At)
		if result.Status == model.EpochStatus_ClaimLost && epoch.MachineStopped && claim.Acceptance != nil &&
			!claim.reportedStopAcceptance {
			o.reportStoppedClaimAcceptance(app, claim)
		}
		switch result.Status {
		case model.EpochStatus_ClaimLost, model.EpochStatus_ClaimAccepted, model.EpochStatus_ClaimStaged:
			// The vote page can fill a missing submission independently.
			s.remove(claim)
		case model.EpochStatus_Open, model.EpochStatus_Closed, model.EpochStatus_InputsProcessed,
			model.EpochStatus_ClaimComputed, model.EpochStatus_ClaimSubmitted:
		}
		return err
	}
	if claim.mismatch != "" {
		return o.recordIndependentMismatch(ctx, app, s, claim)
	}
	roots, err := o.repository.ReadClaimRoots(ctx, app.ID, covered.Uint64())
	if err != nil {
		return fmt.Errorf("read local roots for covered block %s: %w", claim.Key.Covered, err)
	}
	claim.reason, claim.cause = roots.Reason, roots.ReasonClass
	claim.machineStopped = roots.MachineStopped
	if !roots.Ready {
		return nil
	}
	if (roots.MachineHash != claim.Key.Machine || roots.OutputsRoot != claim.Outputs) &&
		(!app.IsForeclosed() || app.Status != model.ApplicationStatus_Failed) {
		claim.mismatch = fmt.Sprintf("independent_claim_mismatch: covered block %s, on-chain machine=%s outputs=%s, "+
			"validated local machine=%s outputs=%s",
			claim.Key.Covered, claim.Key.Machine, claim.Outputs, roots.MachineHash, roots.OutputsRoot)
		return o.recordIndependentMismatch(ctx, app, s, claim)
	}
	s.remove(claim)
	return nil
}

func (o *independentClaimObserver) recordIndependentMismatch(ctx context.Context, app *model.Application,
	state *claimObservation, claim *pendingObservedClaim,
) error {
	if err := o.persistMismatch(ctx, app, claim.mismatch); err != nil {
		return err
	}
	source, phase := claim.Stage, claimPhaseStaged
	if claim.Acceptance != nil {
		source, phase = claim.Acceptance, claimPhaseAccepted
	}
	if claim.machineStopped && claim.Acceptance != nil {
		o.reportStoppedClaimAcceptance(app, claim)
	} else {
		message := "Divergent on-chain claim observed"
		if claim.machineStopped {
			message += stoppedClaimStageNotice(app)
		} else if claim.Acceptance == nil && !app.IsForeclosed() {
			message += ". If the stage is still open, the guardian must foreclose before acceptance."
		}
		o.logger.Error(message,
			"condition", "claim_result_diverged", claimSourceField, "independent_claim_observer",
			claimApplicationField, app.Name, claimAddressField, app.IApplicationAddress,
			"covered_block", claim.Key.Covered, "reason", claim.mismatch,
			"source_block", source.BlockNumber, "source_transaction", source.TxHash,
			"phase", phase, "acceptance_from_contract_block", claim.acceptanceFrom())
	}
	state.remove(claim)
	return nil
}

func stoppedClaimStageNotice(app *model.Application) string {
	if app.IsForeclosed() {
		return ". The true epoch result cannot be accepted."
	}
	return ". The true epoch result cannot be accepted. The guardian must foreclose before acceptance."
}

func (o *independentClaimObserver) reportStoppedClaimAcceptance(app *model.Application, claim *pendingObservedClaim) {
	accept := claim.Acceptance
	attrs := []any{"condition", "stopped_claim_accepted", claimSourceField, "independent_claim_observer",
		claimApplicationField, app.Name, claimAddressField, app.IApplicationAddress,
		"covered_block", claim.Key.Covered, "phase", claimPhaseAccepted, "machine_stopped", true,
		"acceptance_block", accept.BlockNumber, "acceptance_block_hash", accept.BlockHash, "acceptance_tx", accept.TxHash}
	if claim.Stage != nil {
		attrs = append(attrs, "staged_at_block", claim.Stage.BlockNumber, "stage_transaction", claim.Stage.TxHash)
	}
	if app.MachineStop != nil {
		var inputIndex any
		if app.MachineStop.InputIndex != nil {
			inputIndex = *app.MachineStop.InputIndex
		}
		attrs = append(attrs, "stop_kind", app.MachineStop.Kind, "stop_input_index", inputIndex)
	}
	o.logger.Error("A different result was accepted. The covered inputs are finalized and their refunds are unavailable.", attrs...)
	claim.reportedStopAcceptance = true
}

func (o *independentClaimObserver) readEpoch(
	ctx context.Context, app *model.Application, covered uint64,
) (*model.Epoch, error) {
	if app.EpochLength == 0 {
		return nil, txsender.ErrInconclusive
	}
	return o.repository.GetEpoch(ctx, app.IApplicationAddress.Hex(), covered/app.EpochLength)
}

func (o *independentClaimObserver) observeEpoch(
	ctx context.Context, app *model.Application, epoch *model.Epoch, state *claimObservation, at txsender.BlockRef,
) (repository.EpochClaimResult, error) {
	reason := fmt.Sprintf("epoch %d has a different on-chain result: local machine=%v outputs=%v, chain machine=%v outputs=%v",
		epoch.Index, epoch.MachineHash, epoch.TxBufferDataBlock, epoch.ChainMachineHash, epoch.ChainOutputsRoot)
	if epoch.MachineStopped && epoch.AcceptedAtBlock == nil {
		reason += stoppedClaimStageNotice(app)
	}
	// Project a loss before looking for the first equal submission. A vote
	// read error cannot hide a decided result.
	result, err := o.reconcile(ctx, app, epoch, at.Number, reason)
	if err != nil || result.Status == "" || epoch.SubmittedAtBlock != nil || epoch.CalculatedOutputsRoot == nil {
		return result, err
	}
	var submission *repository.EpochEvent
	if app.ConsensusType == model.Consensus_Authority {
		if epoch.StagedAtBlock != nil && epoch.StagedTransactionHash != nil && result.Status != model.EpochStatus_ClaimLost &&
			epoch.ChainMachineHash != nil && epoch.ChainOutputsRoot != nil &&
			epoch.MachineHash != nil && epoch.TxBufferDataBlock != nil &&
			*epoch.ChainMachineHash == *epoch.MachineHash && *epoch.ChainOutputsRoot == *epoch.TxBufferDataBlock {
			submission = &repository.EpochEvent{Block: *epoch.StagedAtBlock, TransactionHash: *epoch.StagedTransactionHash}
		}
	} else if at.Number > epoch.LastBlock {
		previous := state.voteThrough[epoch.Index]
		if previous == at {
			return result, nil
		}
		from := epoch.LastBlock + 1
		if previous.Number > epoch.LastBlock && previous.Number < at.Number {
			if o.blockchain.checkClaimRead(ctx, previous) == nil {
				from = previous.Number + 1
			}
		}
		through := at
		if at.Number-from >= claimScanBlockLimit {
			through, err = o.blockchain.claimReference(ctx, from+claimScanBlockLimit-1)
			if err != nil {
				return result, err
			}
		}
		submission, err = o.blockchain.firstEqualVote(ctx, app, epoch, from, through)
		if err != nil {
			return result, err
		}
		if submission == nil {
			if state.voteThrough == nil {
				state.voteThrough = make(map[uint64]txsender.BlockRef)
			}
			state.voteThrough[epoch.Index] = through
		}
	}
	if submission == nil {
		return result, nil
	}
	if err := o.repository.StoreEpochSubmission(ctx, app.ID, epoch.Index, *submission, nil); err != nil {
		return result, o.reportFactError(ctx, app, err)
	}
	delete(state.voteThrough, epoch.Index)
	epoch.SubmittedAtBlock = &submission.Block
	return o.reconcile(ctx, app, epoch, at.Number, reason)
}

func (o *independentClaimObserver) reconcile(
	ctx context.Context, app *model.Application, epoch *model.Epoch, head uint64, reason string,
) (repository.EpochClaimResult, error) {
	result, err := o.repository.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{
		ApplicationID: app.ID, Index: epoch.Index, Reason: reason, ObservedBlock: head,
	})
	if err != nil {
		return result, o.reportFactError(ctx, app, err)
	}
	if result.Changed && result.Status == model.EpochStatus_ClaimLost {
		var stagedAt, acceptedAt any
		var eligibleFrom *big.Int
		if epoch.StagedAtBlock != nil {
			stagedAt = *epoch.StagedAtBlock
			eligibleFrom = new(big.Int).Add(new(big.Int).SetUint64(*epoch.StagedAtBlock),
				new(big.Int).SetUint64(app.ClaimStagingPeriod))
		}
		message, phase := "Divergent on-chain claim observed", claimPhaseStaged
		acceptedBlock, acceptedTx := epoch.AcceptedAtBlock, epoch.AcceptedTransactionHash
		if acceptedBlock != nil && *acceptedBlock > head {
			acceptedBlock, acceptedTx = nil, nil
		}
		if acceptedBlock != nil {
			acceptedAt = *acceptedBlock
			phase = claimPhaseAccepted
		} else if epoch.StagedAtBlock != nil && !app.IsForeclosed() {
			message += ". If the stage is still open, the guardian must foreclose before acceptance."
		}
		o.logger.Error(message, "condition", "epoch_claim_lost", "phase", phase,
			claimApplicationField, app.Name, claimAddressField, app.IApplicationAddress, "epoch_index", epoch.Index, "reason", reason,
			"staged_at_block", stagedAt, "stage_transaction", epoch.StagedTransactionHash,
			"accepted_at_block", acceptedAt, "accept_transaction", acceptedTx,
			"acceptance_from_contract_block", eligibleFrom, "observation_block", head, "observation_policy", o.policy)
	}
	return result, nil
}

func (o *independentClaimObserver) persistMismatch(ctx context.Context, app *model.Application, reason string) error {
	current, err := o.repository.GetApplication(ctx, app.IApplicationAddress.Hex())
	if err != nil {
		return err
	}
	if current == nil || current.ID != app.ID || !current.Enabled {
		return errClaimObservationInactive
	}
	if current.Status == model.ApplicationStatus_Diverged || current.Status == model.ApplicationStatus_Corrupted {
		return nil
	}
	writeErr := appstatus.SetDiverged(ctx, o.logger, o.repository, current, reason)
	// A concurrent integrity writer or a committed write with a lost response
	// is success only after current durable state confirms its integrity effect.
	confirmed, readErr := o.repository.GetApplication(ctx, app.IApplicationAddress.Hex())
	if readErr != nil {
		return errors.Join(writeErr, readErr)
	}
	if confirmed == nil || confirmed.ID != app.ID || !confirmed.Enabled {
		return errClaimObservationInactive
	}
	if confirmed.Status == model.ApplicationStatus_Diverged || confirmed.Status == model.ApplicationStatus_Corrupted {
		return nil
	}
	return writeErr
}

// Choose the oldest source independently of FIFO rotation and map iteration.
func (s *claimObservation) example() *pendingObservedClaim {
	var first *pendingObservedClaim
	var firstBlock uint64
	for _, claim := range s.pending {
		source := claim.Stage
		if source == nil {
			source = claim.Acceptance
		}
		if source == nil {
			continue
		}
		if first == nil || source.BlockNumber < firstBlock ||
			source.BlockNumber == firstBlock && (claim.Key.Covered < first.Key.Covered ||
				claim.Key.Covered == first.Key.Covered && claim.Key.Machine.Hex() < first.Key.Machine.Hex()) {
			first, firstBlock = claim, source.BlockNumber
		}
	}
	return first
}

func claimErrorCause(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, txsender.ErrNonCanonical):
		return "noncanonical"
	case errors.Is(err, txsender.ErrInconclusive):
		return "inconclusive"
	default:
		return "dependency"
	}
}

func (o *independentClaimObserver) warn(app *model.Application, s *claimObservation,
	kind claimWarningKind, cause, reason string) {
	warning := &s.warnings[kind]
	if !warning.at.IsZero() && warning.cause == cause && time.Since(warning.at) < claimWarningInterval {
		return
	}
	warning.cause, warning.at = cause, time.Now()
	var read, safe any = "unscanned", "unloaded"
	if s.loaded {
		safe = s.safe
	}
	if s.read != nil {
		read = s.read.At.Number
	}
	fields := []any{claimSourceField, "independent_claim_observer", claimApplicationField, app.Name,
		claimAddressField, app.IApplicationAddress, "safe_claim_block", safe, "read_claim_block", read,
		"pending_claims", len(s.pending), "observation_policy", o.policy, "cause_class", cause, "cause", reason}
	if claim := s.example(); claim != nil {
		phase := claimPhaseStaged
		if claim.Acceptance != nil {
			phase = claimPhaseAccepted
		}
		fields = append(fields, "example_covered_block", claim.Key.Covered, "example_machine_root", claim.Key.Machine,
			"example_outputs_root", claim.Outputs, "example_phase", phase, "acceptance_from_contract_block", claim.acceptanceFrom())
	}
	o.logger.Warn("Independent claim verification is incomplete", fields...)
}
