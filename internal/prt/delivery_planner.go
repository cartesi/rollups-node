// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"github.com/cartesi/rollups-node/internal/model"
	"slices"
	"time"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
)

// tick may skip a refused candidate, but ends at the first POST. The bound also
// prevents a failing application from making one publisher pass unbounded.
func (s *delivery) tick(ctx context.Context) (err error) {
	defer func() {
		if txsender.HardFailure(err) {
			s.stopPublication(err)
			s.reportHardPublicationFailure(ctx, err)
		}
	}()
	if err := s.guardPublication(ctx); err != nil {
		return err
	}
	if s.sender == nil {
		return errors.New("PRT submission requires a transaction sender")
	}
	for key, until := range s.candidateCooldown {
		if !time.Now().Before(until) {
			delete(s.candidateCooldown, key)
		}
	}
	var refused error
	pass := &deliveryPass{delivery: s}
	pass.capturePolicy(ctx)
	if txsender.PassInvalid(pass.observationErr) || ctx.Err() != nil {
		return errors.Join(pass.observationErr, ctx.Err())
	}
	for range publicationCandidateLimit {
		pass.selected = nil
		pass.held = nil
		report, publishErr := pass.publishNext(ctx)
		s.recordLiveProgress(report, pass.selected, pass.held, publishErr)
		if publishErr == nil {
			return refused
		}
		refusedAction := pass.selected
		if refusedAction == nil && report.Current != nil {
			refusedAction = &plannedAction{Key: report.Current.Action, Deadline: s.diagnostics.pendingDeadline(report.Current.Action)}
		}
		if refusedAction != nil {
			key := refusedAction.Key
			if !errors.Is(ctx.Err(), context.Canceled) &&
				(!txsender.WaitOnly(publishErr) || errors.Is(publishErr, txsender.ErrLimit)) {
				s.warnPublicationRefusal(*refusedAction, report, publishErr)
			}
			kind := actionName(key.Kind)
			if report.Canceling {
				kind = "cancel obsolete " + kind
			}
			publishErr = fmt.Errorf("PRT application %s, action %s, epoch %d, nonce %d: %w",
				key.Application, kind, key.Epoch, report.Nonce, publishErr)
		}
		if report.Attempted || pass.selected == nil || txsender.PassInvalid(publishErr) ||
			ctx.Err() != nil {
			return errors.Join(refused, publishErr)
		}
		s.candidateCooldown[pass.selected.Key] = time.Now().Add(s.pollInterval)
		refused = errors.Join(refused, publishErr)
	}
	return refused
}

// A pass discovers one bounded candidate window. Each entry gets at most one
// preparation attempt, even when a slow pass outlasts the refusal cooldown.
// Requests remain subject to the sender's exact simulation and fresh Recheck.
type deliveryPass struct {
	*delivery
	observation         txsender.BlockRef // Captured before the sender reads the action account.
	observationErr      error
	planningPolicy      txsender.BlockRef // Available to fresh discovery until a block pair is rejected.
	selectedPolicy      txsender.BlockRef // Anchor of the ordinary request offered to the sender.
	planned             bool
	candidates          []plannedAction
	planErr             error
	selected            *plannedAction
	held                *plannedAction
	heldAttempted       bool
	pending             *txsender.Current[actionID]
	timedJoinUnresolved bool
}

// Capture the policy before the sender reads the action head and account.
func (s *deliveryPass) capturePolicy(ctx context.Context) {
	s.observation, s.observationErr = s.observationReference(ctx)
}

func (s *deliveryPass) publishNext(ctx context.Context) (txsender.Report[actionID], error) {
	report, err := s.sender.PublishNext(ctx, s)
	current := report.Current
	if current == nil || current.Action != s.heldAction {
		s.heldAction, s.heldPolicy = actionID{}, txsender.BlockRef{}
	}
	// A refused attempt can leave the previous request current. Save the
	// selected anchor only when the sender keeps the attempt after POST.
	if current != nil && !current.Neutral && s.selected != nil && current.Action == s.selected.Key &&
		usesPublicationPolicy(current.Action) &&
		(report.Class == txsender.Accepted || report.Class == txsender.Known || report.Class == txsender.Uncertain) {
		s.heldAction, s.heldPolicy = current.Action, s.selectedPolicy
	}
	return report, err
}

func (s *delivery) heldPolicyFor(current *txsender.Current[actionID]) txsender.BlockRef {
	if current != nil && current.Action == s.heldAction {
		return s.heldPolicy
	}
	return txsender.BlockRef{}
}

func checkPublicationPair(policy, action txsender.BlockRef) error {
	if policy.Number > action.Number {
		return fmt.Errorf("policy observation block %d is ahead of action block %d (policy hash %s, action hash %s): %w",
			policy.Number, action.Number, policy.Hash, action.Hash, txsender.ErrInconclusive)
	}
	if policy.Hash == (common.Hash{}) || action.Hash == (common.Hash{}) {
		return fmt.Errorf("missing policy or action hash: policy block %d hash %s, action block %d hash %s: %w",
			policy.Number, policy.Hash, action.Number, action.Hash, txsender.ErrInconclusive)
	}
	if policy.Number == action.Number && policy.Hash != action.Hash {
		return fmt.Errorf("policy block %d hash %s differs from action block %d hash %s: %w",
			policy.Number, policy.Hash, action.Number, action.Hash, txsender.ErrInconclusive)
	}
	return nil
}

// Only consumers of policy evidence walk the action branch. Reuse a proof
// for the same two hashes within this pass, including in the sentry inventory.
func (s *delivery) verifyPublicationPair(ctx context.Context, policy, action txsender.BlockRef) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkPublicationPair(policy, action); err != nil || policy == action {
		return err
	}
	return s.verifyDisputeOrigin(ctx, policy, action)
}

// Next owns selection. The current action is checked before optional backlog
// reads; a failed observation pass cannot stop a still-useful current request.
func (s *deliveryPass) Next(ctx context.Context, block txsender.BlockRef,
	current *txsender.Current[actionID]) (txsender.Decision[actionID], error) {
	s.pending = current
	heldPolicy := s.heldPolicyFor(current)
	var held *plannedAction
	var heldErr error
	var heldEligibility txsender.Eligibility
	if current != nil && !current.Neutral {
		held, heldEligibility, heldErr = s.decide(ctx, block, current.Action, heldPolicy)
		s.held = held
		if heldErr != nil && (txsender.PassInvalid(heldErr) || !txsender.WaitOnly(heldErr) || ctx.Err() != nil) {
			return txsender.Decision[actionID]{}, heldErr
		}
	}
	if !s.planned {
		s.planned = true
		facts, err := s.observation, s.observationErr
		if err == nil {
			err = checkPublicationPair(facts, block)
		}
		if err != nil {
			s.planErr = err
			if held != nil && s.planningWarningDue(actionID{}) {
				s.Logger.Warn("PRT fresh-work observation is unavailable; maintaining current work",
					"block", block.Number, "error", err)
			}
		} else {
			s.planningPolicy = facts
			s.candidates, s.timedJoinUnresolved, s.planErr = s.delivery.candidates(ctx, block, facts)
		}
	} else if s.planningPolicy != (txsender.BlockRef{}) {
		if err := checkPublicationPair(s.planningPolicy, block); err != nil {
			s.planErr = errors.Join(s.planErr, err)
			s.planningPolicy = txsender.BlockRef{}
			s.candidates = nil
		}
	}
	if txsender.PassInvalid(s.planErr) {
		return txsender.Decision[actionID]{}, s.planErr
	}
	for len(s.candidates) != 0 {
		candidate := s.candidates[0]
		s.candidates = s.candidates[1:]
		if time.Now().Before(s.candidateCooldown[candidate.Key]) {
			if candidate.Deadline != 0 {
				s.planErr = errors.Join(s.planErr, txsender.ErrInconclusive)
			}
			continue
		}
		// Healthy held work keeps its nonce unless a verified join has an earlier deadline.
		if current != nil && !current.Neutral && heldErr == nil && heldEligibility != txsender.Obsolete {
			deadline := s.diagnostics.pendingDeadline(current.Action)
			if held != nil && held.Deadline != 0 {
				deadline = held.Deadline
			}
			if candidate.Key == current.Action || candidate.Deadline == 0 ||
				deadline != 0 && candidate.Deadline >= deadline {
				continue
			}
		}
		s.selected = &candidate
		s.selectedPolicy = s.planningPolicy
		if current != nil && !current.Neutral && candidate.Key == current.Action && heldPolicy != (txsender.BlockRef{}) {
			s.selectedPolicy = heldPolicy
		}
		return txsender.Publish(candidate.Key, candidate.Request), nil
	}
	if held != nil && heldEligibility == txsender.Useful {
		if s.heldAttempted || time.Now().Before(s.candidateCooldown[held.Key]) {
			return txsender.Wait[actionID]("current candidate is cooling down after a refusal"), nil
		}
		s.heldAttempted = true
		s.selected = held
		s.selectedPolicy = heldPolicy
		return txsender.Publish(held.Key, held.Request), nil
	}
	if current != nil && !current.Neutral {
		if heldErr != nil {
			return txsender.Decision[actionID]{}, heldErr
		}
		if heldEligibility == txsender.Obsolete {
			if s.planErr != nil || s.timedJoinUnresolved || s.deliverySweeps[joinTournament] != nil {
				return txsender.Wait[actionID]("timed PRT candidate inventory is incomplete"), nil
			}
			return txsender.Cancel[actionID]("current PRT action is no longer useful"), nil
		}
		return txsender.Wait[actionID]("current PRT action waits for its protocol window"), nil
	}
	if current != nil && current.Neutral {
		if s.planErr != nil || s.timedJoinUnresolved || s.deliverySweeps[joinTournament] != nil {
			return txsender.Wait[actionID]("timed PRT candidate inventory is incomplete"), nil
		}
		return txsender.Cancel[actionID]("continue cancellation of obsolete PRT action"), nil
	}
	if s.planErr != nil {
		return txsender.Decision[actionID]{}, s.planErr
	}
	return txsender.Wait[actionID]("no useful PRT action"), nil
}

// Recheck repeats exactly the selected domain decision. It does not advance a
// page, choose another candidate, or consult a second pending-request cache.
func (s *deliveryPass) Recheck(ctx context.Context, block txsender.BlockRef, action actionID) (txsender.Eligibility, error) {
	facts := txsender.BlockRef{}
	if s.pending != nil && s.pending.Action == action {
		facts = s.heldPolicyFor(s.pending)
	}
	if s.selected != nil && s.selected.Key == action {
		facts = s.selectedPolicy
	}
	_, eligibility, err := s.decide(ctx, block, action, facts)
	return eligibility, err
}

func (s *delivery) decide(ctx context.Context, block txsender.BlockRef, action actionID, facts txsender.BlockRef,
) (*plannedAction, txsender.Eligibility, error) {
	app, err := s.repository.GetApplication(ctx, action.Application.Hex())
	if errors.Is(err, repository.ErrNotFound) || err == nil && (app == nil || app.ID != action.ApplicationID) {
		return nil, txsender.ProtocolWait, nil
	}
	if err != nil {
		return nil, txsender.ProtocolWait, err
	}
	var call *plannedAction
	if action.Kind == recoverBond {
		call, err = s.recoveryCall(withLiveBlock(ctx, block.Number, block.Hash), app, action.Epoch, action.Target, block)
	} else {
		call, err = s.planEpochAction(ctx, app, action.Kind, block, facts, &action)
	}
	var refusal *model.DeploymentRefusal
	if errors.As(err, &refusal) {
		if s.planningWarningDue(action) {
			s.Logger.Warn("PRT action waits for deployment verification", "application", app.Name, "address", action.Application,
				"action", actionName(action.Kind), "epoch", action.Epoch, "target", action.Target,
				"block", block.Number, "block_hash", block.Hash, "action_deadline", s.diagnostics.pendingDeadline(action),
				"conclusive", refusal.Conclusive, "cause", refusal.Cause)
		}
		return nil, txsender.ProtocolWait, nil
	}
	if errors.Is(err, errProtocolWait) {
		return nil, txsender.ProtocolWait, nil
	}
	if errors.Is(err, txsender.ErrIneligible) {
		return nil, txsender.Obsolete, nil
	}
	if err != nil {
		return nil, txsender.ProtocolWait, err
	}
	if call == nil {
		return nil, txsender.Obsolete, nil
	}
	if call.Key != action {
		return nil, txsender.ProtocolWait, nil
	}
	return call, txsender.Useful, nil
}

var errProtocolWait = errors.New("PRT action waits for its protocol window")

func (s *delivery) candidates(ctx context.Context, block, facts txsender.BlockRef) ([]plannedAction, bool, error) {
	var calls []plannedAction
	var timedJoinUnresolved bool
	var errs []error
	for _, kind := range []actionKind{joinTournament, recoverBond, acceptTournament, stageTournament} {
		apps, err := s.nextDeliveryApplications(ctx, kind)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, app := range apps {
			if err := ctx.Err(); err != nil {
				return calls, timedJoinUnresolved, errors.Join(append(errs, err)...)
			}
			call, planErr := s.planAction(ctx, app, kind, block, facts)
			s.warnJoinPlanningRefusal(app, block, planErr)
			s.warnPlanningPause(app, kind, block, planErr)
			var refusal *model.DeploymentRefusal
			if errors.As(planErr, &refusal) {
				timedJoinUnresolved = timedJoinUnresolved || kind == joinTournament && !refusal.Conclusive
			} else if planErr != nil && !errors.Is(planErr, txsender.ErrIneligible) {
				errs = append(errs, fmt.Errorf("planning PRT application %s, action %s: %w", app.Name, actionName(kind), planErr))
			}
			if txsender.PassInvalid(planErr) {
				return calls, timedJoinUnresolved, errors.Join(errs...)
			}
			if call != nil && planErr == nil {
				calls = append(calls, *call)
			}
		}
	}
	slices.SortStableFunc(calls, func(a, b plannedAction) int {
		if a.Deadline != b.Deadline {
			if a.Deadline == 0 {
				return 1
			}
			if b.Deadline == 0 || a.Deadline < b.Deadline {
				return -1
			}
			return 1
		}
		return int(a.Key.Kind) - int(b.Key.Kind)
	})
	return calls, timedJoinUnresolved, errors.Join(errs...)
}
