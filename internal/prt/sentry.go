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
	"github.com/ethereum/go-ethereum/common"
)

type sentryReason string

const (
	sentryApplicationDisabled   sentryReason = "application_disabled"
	sentryApplicationRemoved    sentryReason = "application_removed"
	sentryApplicationMissing    sentryReason = "application_unavailable"
	sentryApplicationCorrupted  sentryReason = "application_corrupted"
	sentryApplicationFailed     sentryReason = "application_failed"
	sentryUnknownStatus         sentryReason = "application_status_unknown"
	sentryDeploymentChanged     sentryReason = "deployment_changed"
	sentryDeploymentUnverified  sentryReason = "deployment_unverified"
	sentryDeploymentRefused     sentryReason = "deployment_refused"
	sentryUnverifiedOrigin      sentryReason = "unverified_deployment_origin"
	sentryUnverifiedObservation sentryReason = "unverified_observation"
	sentryForeclosed            sentryReason = "application_foreclosed"
	sentryChainRead             sentryReason = "chain_read"
	sentryEpochChanged          sentryReason = "epoch_changed"
	sentryRootChanged           sentryReason = "root_changed"
	sentryRootFailed            sentryReason = "root_failed"
	sentryRootRunning           sentryReason = "root_running"
	sentryPeriodElapsed         sentryReason = "staging_period_elapsed"
	sentryPeriodUnverified      sentryReason = "staging_period_unverified"
	sentryMembershipUnread      sentryReason = "membership_unavailable"
	sentryNotRegistered         sentryReason = "not_registered"
	sentrySignerNotRegistered   sentryReason = "signer_not_registered"
	sentrySlotUsed              sentryReason = "slot_used"
	sentrySlotUnread            sentryReason = "slot_unavailable"
	sentryInvalidStopProof      sentryReason = "invalid_stop_proof"
	sentryCompletionRead        sentryReason = "completion_read"
	sentryAcceptanceConflict    sentryReason = "acceptance_conflict"
	sentryResultUnavailable     sentryReason = "result_unavailable"
	sentryResultIdentity        sentryReason = "result_identity_conflict"
	sentryEpochSealConflict     sentryReason = "current_seal_conflict"
	sentrySealUnobserved        sentryReason = "seal_unobserved"
	sentryPolicySealUnread      sentryReason = "policy_seal_unavailable"
	sentryPolicySealConflict    sentryReason = "policy_seal_conflict"
	sentryUnverifiedRoot        sentryReason = "unverified_policy_root"
	sentryDescriptorMismatch    sentryReason = "tournament_descriptor_mismatch"
	sentryStartUnverified       sentryReason = "epoch_start_unverified"
	sentryWrongStart            sentryReason = "wrong_epoch_start"
	sentryCalldataUnavailable   sentryReason = "calldata_unavailable"
	sentryFixedVoteChanged      sentryReason = "fixed_vote_changed"
	sentryOutputsValidator      sentryReason = "outputs_validator_unconfirmed"
	sentryInvalidOutputsRoot    sentryReason = "invalid_outputs_root"
	sentryInvalidStopBoundary   sentryReason = "invalid_stop_boundary"
	sentryStoppedSuffix         sentryReason = "stopped_suffix"
	sentryUnverifiedStopProof   sentryReason = "unverified_stop_proof"
	sentryMissingStopBoundary   sentryReason = "missing_stop_boundary"
	sentryCertificateUnread     sentryReason = "certificate_unavailable"
	sentrySignerNotIdle         sentryReason = "signer_not_idle"
	sentrySiblingNonceHeld      sentryReason = "sibling_nonce_held"
)

type sentryWindow struct {
	stage  uint64
	period *big.Int
}

type sentryPlan struct {
	call     *plannedAction
	epoch    uint64
	root     common.Address
	slot     *big.Int
	reason   sentryReason
	closed   bool
	hash     common.Hash
	evidence daveConsensusSnapshot
	window   sentryWindow
}

func (p sentryPlan) eligibility() txsender.Eligibility {
	if p.closed {
		return txsender.Obsolete
	}
	if p.call != nil {
		return txsender.Useful
	}
	return txsender.ProtocolWait
}

func (p sentryPlan) wait(reason sentryReason, err error) (sentryPlan, error) {
	p.reason = reason
	return p, err
}

func (p sentryPlan) close(reason sentryReason) (sentryPlan, error) {
	p.reason, p.closed = reason, true
	return p, nil
}

// Plan a new declaration or revalidate a fixed intent. A missing fact withholds
// publication. Only a positive closure can release a held declaration.
func (s *delivery) planSentryDeclaration(
	ctx context.Context, app *model.Application, head, facts txsender.BlockRef, expected *actionID,
) (sentryPlan, error) {
	var plan sentryPlan
	if !app.Enabled {
		return plan.close(sentryApplicationDisabled)
	}
	if !app.IsDaveConsensus() || expected != nil && expected.Target != app.IConsensusAddress {
		return plan.close(sentryDeploymentChanged)
	}
	if err := s.verifyPublicationPair(ctx, facts, head); err != nil {
		return plan.wait(sentryUnverifiedObservation, err)
	}
	key := deploymentIdentity(app)
	captured := s.deployments.capture(key)
	snapshot := captured.snapshot
	// A deployment refusal withholds a new vote or repost. For a held vote,
	// verify the live Dave links and check closure at this head before waiting.
	// Only the independent closure checks can release its nonce.
	gateErr := snapshot.actionRefusal()
	if gateErr != nil {
		if expected == nil {
			return plan.wait(sentryDeploymentReason(gateErr), nil)
		}
	} else {
		first, last := snapshot.Evidence.Head, head
		if first.Number > last.Number {
			first, last = last, first
		}
		if err := s.verifyDisputeOrigin(ctx, first, last); err != nil {
			return plan.wait(sentryUnverifiedOrigin, err)
		}
	}

	// A declaration is never an existing obligation: a foreclosure closes it first.
	foreclosed, err := s.validateDeployedApplication(ctx, app, head, snapshot.Evidence.Factory, false)
	if foreclosed {
		return plan.close(sentryForeclosed)
	}
	if err != nil {
		return plan.wait(sentryChainRead, fmt.Errorf("verify sentry deployment links: %w", err))
	}
	consensus, err := s.adapterFactory.CreateDaveConsensusAdapter(app.IConsensusAddress)
	if err != nil {
		return plan.wait(sentryChainRead, fmt.Errorf("create sentry Dave adapter: %w", err))
	}
	dave, ok := consensus.(sentryDaveConsensus)
	if !ok {
		return plan.wait(sentryChainRead, fmt.Errorf("cannot read sentry state with Dave adapter: %w", txsender.ErrUnsupported))
	}
	view, err := sentrySnapshot(withLiveBlock(ctx, head.Number, head.Hash), app.IConsensusAddress, consensus, head)
	if err != nil {
		return plan.wait(sentryChainRead, err)
	}
	plan.evidence = view
	plan.epoch, plan.root = view.sealed.EpochNumber, view.sealed.Tournament
	if expected != nil && plan.epoch < expected.Epoch {
		return plan.wait(sentryEpochChanged, nil)
	}
	if expected != nil && plan.epoch > expected.Epoch {
		return plan.close(sentryEpochChanged)
	}
	// The generation of a sentry request identifies its root inside the Dave epoch.
	rootIdentity := common.BytesToHash(plan.root[:])
	if expected != nil && rootIdentity != expected.Generation {
		return plan.close(sentryRootChanged)
	}
	if view.stage.IsTournamentFailed {
		return plan.close(sentryRootFailed)
	}
	if view.sealed.IsTournamentResultStaged {
		plan.window.stage = view.sealed.StagingBlockNumber
		period, err := dave.ClaimStagingPeriod(ctx, head)
		if err != nil {
			return plan.wait(sentryPeriodUnverified, err)
		}
		elapsed := new(big.Int).SetUint64(head.Number - view.sealed.StagingBlockNumber)
		if period == nil || period.Sign() < 0 || (elapsed.Cmp(period) >= 0) != view.accept.IsClaimStagingPeriodOver {
			return plan.wait(sentryPeriodUnverified, fmt.Errorf("%w: inconsistent Dave staging period", txsender.ErrInconclusive))
		}
		plan.window.period = new(big.Int).Set(period)
		if elapsed.Cmp(period) >= 0 {
			return plan.close(sentryPeriodElapsed)
		}
	}
	plan.slot, err = s.readSentryRole(ctx, head, dave)
	if err != nil {
		return plan.wait(sentryMembershipUnread, err)
	}
	s.reportSentryRole(ctx, app, head, dave, plan.slot)
	if plan.slot.Sign() == 0 {
		return plan.close(sentryNotRegistered)
	}
	used, err := dave.SentryClaimed(ctx, plan.epoch, plan.slot, head)
	if err != nil {
		return plan.wait(sentrySlotUnread, err)
	}
	if used {
		return plan.close(sentrySlotUsed)
	}
	if gateErr != nil {
		return plan.wait(sentryDeploymentReason(gateErr), nil)
	}

	state, _, err := s.readDeploymentCompletion(ctx, app, plan.epoch, s.repository.GetSentryCompletionState)
	if err != nil {
		_, deploymentRefused := errors.AsType[*model.DeploymentRefusal](err)
		switch {
		case errors.Is(err, repository.ErrInvalidStateProof):
			return plan.wait(sentryInvalidStopProof, err)
		case deploymentRefused:
			return plan.wait(sentryDeploymentReason(err), err)
		default:
			return plan.wait(sentryCompletionRead, err)
		}
	}
	if !s.deployments.same(key, captured) {
		return plan.wait(sentryDeploymentUnverified, txsender.ErrInconclusive)
	}
	completion := state.Completion
	if reason, closed := sentryResultRefusal(completion, state.StopProofVerified); reason != "" {
		if closed {
			return plan.close(reason)
		}
		if reason == sentryAcceptanceConflict {
			return plan.wait(reason, txsender.ErrInconclusive)
		}
		return plan.wait(reason, nil)
	}
	epoch := completion.Epoch
	if !matchesCurrentSeal(epoch, view.sealed) {
		return plan.wait(sentryEpochSealConflict, txsender.ErrInconclusive)
	}
	if epoch.LastBlock > facts.Number {
		return plan.wait(sentrySealUnobserved, nil)
	}
	policyOpts := pinnedCallOpts(withLiveBlock(ctx, facts.Number, facts.Hash), facts.Number)
	policySeal := view.sealed
	if facts != head {
		policySeal, err = consensus.GetCurrentSealedEpoch(policyOpts)
		if err != nil {
			err = fmt.Errorf("read sentry epoch %d policy seal at %d: %w", plan.epoch, facts.Number, err)
			return plan.wait(sentryPolicySealUnread, err)
		}
	}
	if !matchesCurrentSeal(epoch, policySeal) {
		return plan.wait(sentryPolicySealConflict, txsender.ErrInconclusive)
	}
	tournament, err := s.adapterFactory.CreateTournamentAdapter(plan.root)
	if err != nil {
		return plan.wait(sentryUnverifiedRoot, fmt.Errorf("create sentry root %s adapter: %w", plan.root, err))
	}
	root, err := tournament.Descriptor(policyOpts)
	if err != nil {
		err = fmt.Errorf("read sentry root %s descriptor at policy block %d: %w", plan.root, facts.Number, err)
		return plan.wait(sentryUnverifiedRoot, err)
	}
	layout, err := completion.Application.PRTLayout()
	if err != nil {
		return plan.wait(sentryUnverifiedRoot, err)
	}
	if !matchesLiveRootDescriptor(snapshot, layout, root) {
		level, log2step, height, kind := root.Level, root.Log2Stride, root.Height, root.Kind
		var end uint64
		if plan.window.period != nil {
			bound := new(big.Int).Add(new(big.Int).SetUint64(plan.window.stage), plan.window.period)
			if bound.IsUint64() {
				end = bound.Uint64()
			}
		}
		s.warnDescriptorMismatch(completion.Application, epoch.Index, facts, plan.root, snapshot, layout,
			level, log2step, height, kind, sentryClaim,
			appendDescriptorObligation(nil, head.Number, descriptorObligation{End: end, Kind: "sentry"}))
		return plan.wait(sentryDescriptorMismatch, nil)
	}
	start, err := s.localEpochStart(ctx, completion.Application, epoch)
	if err != nil {
		return plan.wait(sentryStartUnverified, fmt.Errorf("verify sentry epoch %d start: %w", plan.epoch, err))
	}
	if root.InitialHash != start {
		return plan.close(sentryWrongStart)
	}
	if !view.stage.IsFinished {
		return plan.wait(sentryRootRunning, nil)
	}

	plan.hash = *epoch.MachineHash
	data, err := packSentryClaim(epoch.Index, plan.hash)
	if err != nil {
		return plan.wait(sentryCalldataUnavailable, err)
	}
	call := s.call(completion.Application, epoch.Index, sentryClaim, completion.Application.IConsensusAddress, data, new(big.Int), 0)
	call.Key.Generation = rootIdentity
	call.ReserveFeeIncrease = true
	call.Logger = call.Logger.With("declared_hash", plan.hash)
	if expected != nil && call.Key != *expected {
		return plan.close(sentryFixedVoteChanged)
	}
	if !s.deployments.same(key, captured) {
		return plan.wait(sentryDeploymentUnverified, txsender.ErrInconclusive)
	}
	// The field is the last check, after the foreclosure and every closure, so a closed
	// opportunity still releases a held vote (PRTSentry Safety_ObsoleteReleasable). Each pass
	// reads the window and the field again: a vote that waits here can lose its window and
	// never goes late (Safety_VoteInWindow).
	if err := s.checkOutputsValidator(ctx, completion.Application, sentryClaim, epoch.Index, head); err != nil {
		if err == errProtocolWait {
			return plan.wait(sentryOutputsValidator, nil)
		}
		return plan.wait(sentryChainRead, err)
	}
	plan.call = &call
	return plan, nil
}

func sentryDeploymentReason(err error) sentryReason {
	if refusal, ok := errors.AsType[*model.DeploymentRefusal](err); ok && refusal.Conclusive {
		return sentryDeploymentRefused
	}
	return sentryDeploymentUnverified
}

func (s *delivery) readSentryRole(ctx context.Context, head txsender.BlockRef, adapter sentryDaveConsensus) (*big.Int, error) {
	slot, err := adapter.SentryID(ctx, s.txOptsFactory.From(), head)
	if err != nil {
		return nil, err
	}
	if slot == nil || slot.Sign() < 0 || slot.BitLen() > 256 {
		return nil, txsender.ErrInconclusive
	}
	return slot, nil
}

func sentryResultRefusal(view *repository.EpochCompletionState, stopProof bool) (reason sentryReason, closed bool) {
	app, epoch := view.Application, view.Epoch
	switch {
	case !app.Enabled:
		return sentryApplicationDisabled, true
	case app.Status == model.ApplicationStatus_Corrupted:
		return sentryApplicationCorrupted, true
	case app.Status == model.ApplicationStatus_Failed:
		return sentryApplicationFailed, false
	case app.Status != model.ApplicationStatus_OK && app.Status != model.ApplicationStatus_Diverged && !app.Status.IsExecutionTerminal():
		return sentryUnknownStatus, false
	case epoch == nil:
		return sentryResultUnavailable, false
	case epoch.ApplicationID != app.ID:
		return sentryResultIdentity, false
	case epoch.AcceptedAtBlock != nil || epoch.Status == model.EpochStatus_ClaimAccepted:
		// The protected Dave view still reads this seal as current. Wait on
		// the contradiction unless a live close or later epoch proves it.
		return sentryAcceptanceConflict, false
	case epoch.MachineHash == nil || epoch.CalculatedOutputsRoot == nil || epoch.TxBufferDataBlock == nil:
		return sentryResultUnavailable, false
	}
	switch epoch.Status {
	case model.EpochStatus_ClaimComputed, model.EpochStatus_ClaimSubmitted, model.EpochStatus_ClaimWon,
		model.EpochStatus_ClaimStaged, model.EpochStatus_ClaimLost:
	case model.EpochStatus_Open, model.EpochStatus_Closed, model.EpochStatus_InputsProcessed, model.EpochStatus_ClaimAccepted,
		model.EpochStatus_ClaimNoWinner:
		return sentryResultUnavailable, false
	default:
		return sentryResultUnavailable, false
	}
	if epoch.HasInvalidOutputsRoot() {
		return sentryInvalidOutputsRoot, true
	}
	if problem := view.Problem; problem != nil {
		if !problem.Kind.IsExecutionTerminal() || problem.InputIndex == nil {
			return sentryInvalidStopBoundary, false
		}
		switch {
		case epoch.Index > problem.EpochIndex:
			return sentryStoppedSuffix, true
		case epoch.Index == problem.EpochIndex:
			if !epoch.MachineStopped || !stopProof {
				return sentryUnverifiedStopProof, false
			}
			return "", false
		}
	} else if app.Status.IsExecutionTerminal() || epoch.MachineStopped {
		return sentryMissingStopBoundary, false
	}
	if !epoch.HasMatchingOutputsRoot() {
		return sentryCertificateUnread, false
	}
	return "", false
}
