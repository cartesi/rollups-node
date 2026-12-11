// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
)

// tick may skip a refused candidate, but ends at the first POST. The bound also
// prevents a failing application from making one publisher pass unbounded.
func (s *delivery) tick(ctx context.Context) (err error) {
	defer func() {
		s.disputePass = nil
		s.freshDefenses, s.defenseInventoryErr = nil, nil
		s.defensesScannedAt = txsender.BlockRef{}
	}()
	defer func() {
		if txsender.HardFailure(err) || s.publicationStopped() || ctx.Err() != nil {
			for _, worker := range s.disputeWorkers() {
				if worker != nil && worker.active != nil {
					worker.active.cancel()
				}
			}
		}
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
	pass := &deliveryPass{delivery: s, refused: make(map[actionID]struct{})}
	pass.capturePolicy(ctx)
	if txsender.PassInvalid(pass.observationErr) || ctx.Err() != nil {
		return errors.Join(pass.observationErr, ctx.Err())
	}
	s.disputePass = pass
	ctx = context.WithValue(ctx, publicationPairsKey{}, make(map[publicationPair]struct{}))
	if s.disputeWorker != nil {
		s.recentDisputeRoots = make(map[recentDisputeRootKey]recentTournament)
		defer func() { s.recentDisputeRoots = nil }()
		for _, worker := range s.disputeWorkers() {
			if worker == nil {
				continue
			}
			worker.beginPass()
			if ready := worker.handoff; ready != nil {
				if pass.disputeDeliveries == nil {
					pass.disputeDeliveries = make(map[disputeWorkKey]disputePreparation)
				}
				pass.disputeDeliveries[ready.key] = ready.data
				worker.handoff = nil
			}
			s.stopIneligibleDisputePreparation(ctx, worker)
			defer func() {
				if txsender.HardFailure(err) || s.publicationStopped() || ctx.Err() != nil {
					return
				}
				worker.finishPass(ctx)
			}()
		}
	}
	var refused error
	defer func() { s.previousRefusals = pass.refused }()
	for range publicationCandidateLimit {
		pass.selected = nil
		pass.held = nil
		pass.priorityChanged = false
		pass.sentryTurn = false
		report, publishErr := pass.publishNext(ctx)
		if publishErr != nil && (pass.selected != nil && pass.selected.Key.Move == proveDisputeLeaf ||
			pass.selected == nil && report.Current != nil && report.Current.Action.Move == proveDisputeLeaf) {
			publishErr = &stepPublicationError{cause: publishErr}
		}
		s.recordLiveProgress(report, pass.selected, pass.held, publishErr)
		s.recordDisputeAttempt(report)
		if publishErr == nil {
			if pass.sentryTurn {
				return errors.Join(refused, pass.planErr)
			}
			return refused
		}
		refusedAction := pass.selected
		// A pass-invalid ordinary error can stop selection before the held
		// vote is read. Keep that error out of the held vote's refusal log.
		if refusedAction == nil && report.Current != nil &&
			(report.Current.Action.Kind != sentryClaim || !txsender.PassInvalid(pass.planErr)) {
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
		if report.Attempted || pass.selected == nil || pass.selected.Key.Kind == sentryClaim || txsender.PassInvalid(publishErr) ||
			ctx.Err() != nil {
			if pass.sentryTurn {
				return errors.Join(refused, publishErr, pass.planErr)
			}
			return errors.Join(refused, publishErr)
		}
		if pass.priorityChanged {
			pass.candidates = append(pass.candidates, *pass.selected)
			sortPlannedActions(pass.candidates)
		} else {
			pass.refused[pass.selected.Key] = struct{}{}
		}
		refused = errors.Join(refused, publishErr)
	}
	return refused
}

func (s *delivery) disputeWorkers() [2]*disputeWorker {
	return [2]*disputeWorker{s.disputeWorker, s.storedDisputeWorker}
}

func (s *delivery) stopIneligibleDisputePreparation(ctx context.Context, worker *disputeWorker) {
	active := worker.active
	if active == nil {
		return
	}
	key := active.request.key
	app, err := s.repository.GetApplication(ctx, key.address.Hex())
	if errors.Is(err, repository.ErrNotFound) || err == nil && (!applicationAllowsDisputeWork(app) || app.ID != key.application) {
		active.supersede()
		if s.planningWarningDue(actionID{ApplicationID: key.application, Target: key.tournament, Kind: defendDispute}) {
			level, condition := slog.LevelWarn, "prt_defense_stopped"
			switch {
			case app != nil && !app.Enabled:
				condition = "prt_disabled_open_bond"
			case app != nil:
				level = slog.LevelError
			}
			s.Logger.Log(ctx, level, "PRT stopped replay for an ineligible application; a pending transaction can still land",
				"condition", condition, "application", key.address, "epoch", key.epoch,
				"tournament", key.tournament, "match", key.match, "deadline_block", active.request.expiresAt)
		}
	}
}

// A pass discovers one bounded candidate window. Each entry gets at most one
// preparation attempt in the pass; a refused entry comes back at the next pass.
// Requests remain subject to the sender's exact simulation and fresh Recheck.
type deliveryPass struct {
	*delivery
	observation         txsender.BlockRef // Captured before the sender reads the action account.
	observationErr      error
	planningPolicy      txsender.BlockRef // Available to fresh discovery until a block pair is rejected.
	selectedPolicy      txsender.BlockRef // Anchor of the ordinary request offered to the sender.
	recheckPolicy       txsender.BlockRef // One vote observation from PrepareRecheck, consumed by recheckSentry.
	planned             bool
	candidates          []plannedAction
	planErr             error
	selected            *plannedAction
	held                *plannedAction
	heldAttempted       bool
	plannedAt           txsender.BlockRef
	pending             *txsender.Current[actionID]
	refused             map[actionID]struct{}
	priorityChanged     bool
	timedJoinUnresolved bool
	joinInventoryHead   txsender.BlockRef
	disputeDeliveries   map[disputeWorkKey]disputePreparation
	childMetadataChecks map[repository.ChildOpeningKey]error
	sentryInventory     *sentryInventory
	sentryTurn          bool // The optional selector leaves planErr for the tick to join once.
}

// The worker hands a result to this pass once. Every decision in the pass
// can read it, after it rechecks the obligation and reconstructs the key.
func (s *delivery) disputeHandoff(key disputeWorkKey) (disputePreparation, bool) {
	if s.disputePass == nil {
		return disputePreparation{}, false
	}
	data, ok := s.disputePass.disputeDeliveries[key]
	return data, ok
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

type publicationPair struct {
	policy, action txsender.BlockRef
}

// The temporary sentry inventory delivery shares the pass cache through
// the context. Only the publisher goroutine uses the map.
type publicationPairsKey struct{}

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
	pairs, _ := ctx.Value(publicationPairsKey{}).(map[publicationPair]struct{})
	pair := publicationPair{policy: policy, action: action}
	if _, verified := pairs[pair]; verified {
		return nil
	}
	readCtx, cancel := s.disputeReadContext(ctx)
	defer cancel()
	err := s.verifyDisputeOrigin(readCtx, policy, action)
	if err != nil {
		return disputeReadError(readCtx, err)
	}
	if pairs != nil {
		pairs[pair] = struct{}{}
	}
	return nil
}

// An unusable observation remains unavailable for fresh work for the rest of this pass.
func (s *deliveryPass) policyAt(block txsender.BlockRef) (txsender.BlockRef, error) {
	if s.planningPolicy != (txsender.BlockRef{}) {
		if err := checkPublicationPair(s.planningPolicy, block); err != nil {
			return txsender.BlockRef{}, err
		}
	}
	return s.planningPolicy, nil
}

// Next owns selection. The current action is checked before optional backlog
// reads; a failed observation pass cannot stop a still-useful current request.
func (s *deliveryPass) Next(ctx context.Context, block txsender.BlockRef,
	current *txsender.Current[actionID]) (txsender.Decision[actionID], error) {
	s.observeDisputeHead(block)
	s.expireDisputeReservations(block.Number)
	s.pending = current
	heldPolicy := s.heldPolicyFor(current)
	usesHeldPolicy := func(candidate plannedAction) bool {
		return current != nil && !current.Neutral && candidate.Key == current.Action && heldPolicy != (txsender.BlockRef{})
	}
	var held *plannedAction
	var heldErr error
	var heldEligibility txsender.Eligibility
	optionalCurrent := current != nil && current.Action.Kind == sentryClaim
	if current != nil && !current.Neutral && !optionalCurrent {
		held, heldEligibility, heldErr = s.decide(ctx, block, current.Action, heldPolicy)
		s.held = held
		if heldErr != nil && (txsender.PassInvalid(heldErr) || ctx.Err() != nil) {
			return txsender.Decision[actionID]{}, heldErr
		}
	}
	retained := s.retainedDeadline(block, held, heldEligibility)
	var expired bool
	if current != nil && !current.Neutral && !optionalCurrent {
		deadline := s.diagnostics.pendingDeadline(current.Action)
		expired = deadline != 0 && !canIncludeBefore(block.Number, 1, deadline)
	}
	if heldErr == errDisputeInactive {
		heldErr = nil
	}
	if !s.planned {
		s.planned = true
		s.plannedAt = block
		facts, err := s.observation, s.observationErr
		if err == nil {
			err = checkPublicationPair(facts, block)
		}
		if err != nil {
			s.planErr = err
			if !txsender.PassInvalid(err) && ctx.Err() == nil {
				moves, moveErr := s.collectDisputeCandidates(ctx, block, txsender.BlockRef{})
				s.candidates = moves
				sortPlannedActions(s.candidates)
				s.planErr = errors.Join(err, moveErr)
			}
			if held != nil && s.planningWarningDue(actionID{}) {
				s.Logger.Warn("PRT fresh-work observation is unavailable; maintaining current work",
					"block", block.Number, "error", err)
			}
		} else {
			s.planningPolicy = facts
			planCtx := ctx
			if s.sentry != nil {
				s.sentryInventory = newSentryInventory(block, facts, false)
				planCtx = context.WithValue(ctx, sentryInventoryKey{}, s.sentryInventory)
			}
			s.candidates, s.timedJoinUnresolved, s.planErr = s.delivery.candidates(planCtx, block, facts)
			s.joinInventoryHead = block
		}
	} else if s.plannedAt != block {
		s.plannedAt = block
		heldQueued := slices.ContainsFunc(s.candidates, usesHeldPolicy)
		facts, pairErr := s.policyAt(block)
		if pairErr != nil {
			s.planErr = errors.Join(s.planErr, pairErr)
			s.planningPolicy = txsender.BlockRef{}
			s.candidates = nil
		}
		if s.disputeWorker != nil && !txsender.PassInvalid(s.planErr) && ctx.Err() == nil {
			if pairErr != nil || s.defensesScannedAt != block {
				_, scanErr := s.scanDisputeCandidates(ctx, block, facts, nil)
				s.planErr = errors.Join(s.planErr, scanErr)
			}
			s.candidates = slices.DeleteFunc(s.candidates, func(call plannedAction) bool { return call.Key.Kind == defendDispute })
			s.candidates = append(s.candidates, s.freshDefenses...)
			sortPlannedActions(s.candidates)
		}
		// If refreshing the inventory removed the requeued request,
		// the held path can still offer the request checked above.
		if heldQueued && !slices.ContainsFunc(s.candidates, usesHeldPolicy) {
			s.heldAttempted = false
		}
	}
	if txsender.PassInvalid(s.planErr) || ctx.Err() != nil {
		return txsender.Decision[actionID]{}, errors.Join(s.planErr, ctx.Err())
	}
	for len(s.candidates) != 0 {
		candidate := s.candidates[0]
		s.candidates = s.candidates[1:]
		// A requeued held action can use the request checked at this head.
		requeuedHeld := held != nil && heldEligibility == txsender.Useful && usesHeldPolicy(candidate)
		if requeuedHeld {
			candidate = *held
		}
		if s.candidateUnavailable(candidate.Key) ||
			candidate.Deadline == 0 && s.disputeInventoryError(block) != nil {
			continue
		}
		if s.earlierDispute(block, candidate.Key, candidate.Deadline, s.candidateUnavailable) ||
			candidate.Deadline == 0 && s.disputePreparationUrgent(block.Number) {
			continue
		}
		if !requeuedHeld && pendingDisputeBlocks(retained, candidate.Key, candidate.Deadline, held == nil && heldErr == nil) {
			if heldErr != nil && candidate.Deadline > block.Number && candidate.Key != current.Action &&
				candidate.Deadline-block.Number <= s.disputeBudget.leafTiming(true).proofBlocks &&
				s.planningWarningDue(candidate.Key) {
				s.Logger.Warn("PRT timed action is waiting for a pending transaction with inconclusive evidence",
					"condition", "prt_defense_waiting_for_nonce", "address", candidate.Key.Application,
					"epoch", candidate.Key.Epoch, "tournament", candidate.Key.Target, "match", candidate.Key.Match,
					"move", candidate.Key.Move, "deadline_block", candidate.Deadline,
					"pending_tournament", current.Action.Target, "pending_match", current.Action.Match,
					"pending_deadline_block", retained, "block", block.Number, "error", heldErr)
			}
			continue
		}
		if reserved, err := s.disputeReserves(ctx, block, candidate.Key, candidate.Deadline, s.candidateUnavailable); reserved {
			if txsender.PassInvalid(err) || ctx.Err() != nil {
				return txsender.Decision[actionID]{}, err
			}
			s.planErr = errors.Join(s.planErr, err)
			continue
		}
		if retained == 0 && !expired && heldErr != nil && !txsender.WaitOnly(heldErr) {
			urgentJoin := candidate.Key.Kind == joinTournament && candidate.Deadline > block.Number &&
				candidate.Deadline-block.Number <= max(joinWarningMargin, s.disputeBudget.leafTiming(false).proofBlocks)
			samePath := candidate.Key.ApplicationID == current.Action.ApplicationID && candidate.Key.Target == current.Action.Target
			if candidate.Deadline == 0 || samePath || candidate.Key.Kind != defendDispute && !urgentJoin {
				continue
			}
		}
		// A useful held request competes on deadline. A local permission
		// wait cannot reserve the nonce against independent useful work.
		if held != nil && heldEligibility == txsender.Useful && !s.heldAttempted &&
			!s.candidateUnavailable(held.Key) {
			if candidate.Key == current.Action || candidate.Deadline == 0 ||
				held.Deadline != 0 && candidate.Deadline >= held.Deadline {
				continue
			}
		}
		policy := s.planningPolicy
		// A priority change in Recheck can requeue the held request.
		// It still uses the anchor from its original POST.
		if usesHeldPolicy(candidate) {
			policy = heldPolicy
		}
		// A subsequent account read can move the head past the ordinary
		// inventory. A candidate that uses policy still needs a valid pair.
		if usesPublicationPolicy(candidate.Key) && s.joinInventoryHead != (txsender.BlockRef{}) && s.joinInventoryHead != block {
			if err := s.verifyPublicationPair(ctx, policy, block); err != nil {
				if txsender.PassInvalid(err) || ctx.Err() != nil {
					return txsender.Decision[actionID]{}, errors.Join(err, ctx.Err())
				}
				s.planErr = errors.Join(s.planErr, err)
				if policy == s.planningPolicy {
					s.candidates = slices.DeleteFunc(s.candidates, func(call plannedAction) bool {
						return usesPublicationPolicy(call.Key) && (!usesHeldPolicy(call) || heldPolicy == policy)
					})
					s.planningPolicy = txsender.BlockRef{}
				}
				continue
			}
		}
		s.selected = &candidate
		s.selectedPolicy = policy
		return txsender.Publish(candidate.Key, candidate.Request), nil
	}
	if s.sentry != nil && (current == nil || optionalCurrent) {
		return s.nextSentry(ctx, block, current)
	}
	if held == nil || held.Deadline == 0 {
		if err := s.disputeInventoryError(block); err != nil {
			return txsender.Wait[actionID]("live dispute inventory is unavailable"), err
		}
	}
	if held != nil && heldEligibility == txsender.Useful {
		if s.earlierDispute(block, held.Key, held.Deadline, s.candidateUnavailable) ||
			held.Deadline == 0 && s.disputePreparationUrgent(block.Number) {
			return txsender.Wait[actionID]("a dispute preparation is inside its publication margin"), nil
		}
		reserved, err := s.disputeReserves(ctx, block, held.Key, held.Deadline, s.candidateUnavailable)
		if reserved {
			return txsender.Wait[actionID]("the signer is reserved for a pending dispute timeout"), err
		}
		if s.heldAttempted || s.candidateUnavailable(held.Key) {
			return txsender.Wait[actionID]("current candidate was already tried in this pass; the next pass can try it again"), nil
		}
		s.heldAttempted = true
		s.selected = held
		s.selectedPolicy = heldPolicy
		return txsender.Publish(held.Key, held.Request), nil
	}
	if s.disputePreparationUrgent(block.Number) {
		return txsender.Wait[actionID]("a dispute preparation is inside its publication margin"), nil
	}
	if reserved, err := s.disputeReserves(ctx, block, actionID{}, 0, s.candidateUnavailable); reserved {
		return txsender.Wait[actionID]("the signer is reserved for a pending dispute timeout"), err
	}
	if current != nil && !current.Neutral {
		if heldErr != nil && heldErr != errProtocolWait {
			return txsender.Decision[actionID]{}, heldErr
		}
		if retained != 0 {
			return txsender.Wait[actionID]("pending timed dispute retains priority until its nonce is mined or its deadline passes"), nil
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
	s.observeDisputeHead(block)
	if action.Kind == sentryClaim {
		return s.recheckSentry(ctx, block, action)
	}
	facts := txsender.BlockRef{}
	if s.pending != nil && s.pending.Action == action {
		facts = s.heldPolicyFor(s.pending)
	}
	if s.selected != nil && s.selected.Key == action {
		facts = s.selectedPolicy
	}
	call, eligibility, err := s.decide(ctx, block, action, facts)
	if err == errDisputeInactive || err == errProtocolWait {
		return txsender.ProtocolWait, nil
	}
	if err != nil && action.Kind == defendDispute && ctx.Err() == nil {
		s.reportDisputeEvidence(action, block, err)
	}
	var deadline uint64
	if call != nil {
		deadline = call.Deadline
		if s.selected != nil && s.selected.Key == action {
			s.selected.Deadline = deadline
		}
	}
	if err == nil && eligibility != txsender.ProtocolWait {
		if eligibility == txsender.Obsolete && s.selected == nil &&
			(s.planErr != nil || s.timedJoinUnresolved || s.deliverySweeps[joinTournament] != nil ||
				s.joinInventoryHead != (txsender.BlockRef{}) && s.joinInventoryHead != block) {
			return txsender.ProtocolWait, nil
		}
		if s.disputeWorker != nil && block != s.defensesScannedAt {
			policy, pairErr := s.policyAt(block)
			if ctx.Err() != nil {
				return txsender.ProtocolWait, errors.Join(pairErr, ctx.Err())
			}
			if pairErr != nil {
				s.planningPolicy = txsender.BlockRef{}
				s.planErr = errors.Join(s.planErr, pairErr)
				if deadline == 0 {
					return txsender.ProtocolWait, pairErr
				}
			}
			_, scanErr := s.scanDisputeCandidates(ctx, block, policy, nil)
			if txsender.PassInvalid(scanErr) || ctx.Err() != nil {
				return txsender.ProtocolWait, errors.Join(scanErr, ctx.Err())
			}
		}
		if deadline == 0 {
			if err := s.disputeInventoryError(block); err != nil {
				return txsender.ProtocolWait, err
			}
		}
		if s.pending != nil && !s.pending.Neutral && s.pending.Action != action &&
			s.diagnostics.pendingDeadline(s.pending.Action) != 0 {
			held, heldEligibility, heldErr := s.decide(ctx, block, s.pending.Action, s.heldPolicyFor(s.pending))
			s.held = held
			if txsender.PassInvalid(heldErr) || ctx.Err() != nil {
				return txsender.ProtocolWait, errors.Join(heldErr, ctx.Err())
			}
			conclusiveWait := held == nil && (heldErr == nil || heldErr == errDisputeInactive)
			if pendingDisputeBlocks(s.retainedDeadline(block, held, heldEligibility), action, deadline, conclusiveWait) {
				s.priorityChanged = true
				return txsender.ProtocolWait, nil
			}
		}
		if s.earlierDispute(block, action, deadline, s.candidateUnavailable) ||
			deadline == 0 && s.disputePreparationUrgent(block.Number) {
			s.priorityChanged = true
			return txsender.ProtocolWait, nil
		}
		if reserved, err := s.disputeReserves(ctx, block, action, deadline, s.candidateUnavailable); reserved {
			s.priorityChanged = err == nil
			return txsender.ProtocolWait, err
		}
	}
	return eligibility, err
}

func (s *deliveryPass) retainedDeadline(block txsender.BlockRef, call *plannedAction, eligibility txsender.Eligibility) uint64 {
	if s.pending == nil || s.pending.Neutral || (s.pending.Action.Kind != defendDispute && s.pending.Action.Kind != joinTournament) {
		return 0
	}
	// A root join that is obsolete on chain can release its nonce, including
	// when another account has already joined the exact commitment.
	if s.pending.Action.Kind == joinTournament && eligibility == txsender.Obsolete {
		return 0
	}
	deadline := s.diagnostics.pendingDeadline(s.pending.Action)
	if call != nil && call.Deadline != 0 {
		deadline = call.Deadline
	}
	if !canIncludeBefore(block.Number, 1, deadline) {
		return 0
	}
	// This is an in-memory priority for a transaction already in the sender.
	// A local stop leaves the posted bytes live until the nonce is mined or
	// the deadline passes. The priority authorizes no retry or cancellation.
	return deadline
}

func pendingDisputeBlocks(retained uint64, candidate actionID, deadline uint64, conclusiveWait bool) bool {
	if retained == 0 {
		return false
	}
	if deadline == 0 || (candidate.Kind != defendDispute && candidate.Kind != joinTournament) {
		return true
	}
	return !conclusiveWait && deadline >= retained
}

func (s *deliveryPass) candidateUnavailable(key actionID) bool {
	_, refused := s.refused[key]
	return refused
}

// refusedInPreviousPass lets the planning of untimed work pass a timed dispute
// move that the sender refused in the previous pass. The move still comes first
// in this pass; if the sender refuses it again, the untimed work can use the signer.
func (s *delivery) refusedInPreviousPass(key actionID) bool {
	_, refused := s.previousRefusals[key]
	return refused
}

func (s *delivery) decide(ctx context.Context, block txsender.BlockRef, action actionID, facts txsender.BlockRef,
) (*plannedAction, txsender.Eligibility, error) {
	app, err := s.repository.GetApplication(ctx, action.Application.Hex())
	if errors.Is(err, repository.ErrNotFound) || err == nil && (app == nil || app.ID != action.ApplicationID) {
		if action.Kind == defendDispute {
			return nil, txsender.ProtocolWait, errDisputeInactive
		}
		return nil, txsender.ProtocolWait, nil
	}
	if err != nil {
		return nil, txsender.ProtocolWait, err
	}
	var call *plannedAction
	if action.Kind == defendDispute && s.disputeWorker != nil {
		calls, err := s.disputeCalls(ctx, app, block, facts, &action)
		for _, candidate := range calls {
			if candidate.Key == action {
				return &candidate, txsender.Useful, nil
			}
		}
		return nil, txsender.ProtocolWait, s.classifyActionRefusal(app, block, action, err)
	}
	switch {
	case action.Kind == recoverBond && action.Generation != (common.Hash{}):
		call, err = s.childRecoveryCall(ctx, app, action.Epoch, action.Target, block, facts, true)
	case action.Kind == recoverBond:
		call, err = s.rootRecoveryCall(ctx, app, action.Epoch, action.Target, block)
	default:
		call, err = s.planEpochAction(ctx, app, action.Kind, block, facts, &action)
	}
	err = s.classifyActionRefusal(app, block, action, err)
	if errors.Is(err, txsender.ErrIneligible) && txsender.WaitOnly(err) {
		return nil, txsender.Obsolete, nil
	}
	if err != nil {
		return nil, txsender.ProtocolWait, err
	}
	if call == nil {
		return nil, txsender.Obsolete, nil
	}
	if call.Key != action {
		return nil, txsender.ProtocolWait, errProtocolWait
	}
	return call, txsender.Useful, nil
}

// disputeRefusalWait is the one translation of a deployment refusal into the
// planner's waits: conclusive ends the dispute work, inconclusive waits.
func disputeRefusalWait(err error) error {
	if refusal, ok := errors.AsType[*model.DeploymentRefusal](err); ok && txsender.WaitOnly(err, refusal) {
		if refusal.Conclusive {
			return errDisputeInactive
		}
		return errProtocolWait
	}
	return err
}

func (s *delivery) classifyActionRefusal(app *model.Application, block txsender.BlockRef, action actionID, err error) error {
	if err == nil || err == errDisputeInactive {
		return err
	}
	var refusal *model.DeploymentRefusal
	if errors.As(err, &refusal) && txsender.WaitOnly(err, refusal) {
		if s.planningWarningDue(action) {
			message := "PRT action waits for deployment verification"
			if refusal.Conclusive {
				message = "PRT action refused by deployment verification"
			}
			s.Logger.Warn(message, "application", app.Name, "address", action.Application,
				"action", actionName(action.Kind), "epoch", action.Epoch, "target", action.Target,
				"block", block.Number, "block_hash", block.Hash, "action_deadline", s.diagnostics.pendingDeadline(action),
				"conclusive", refusal.Conclusive, "cause", refusal.Cause)
		}
		return disputeRefusalWait(err)
	}
	if !errors.Is(err, errDisputeDataUnavailable) && errors.Is(err, errProtocolWait) && txsender.WaitOnly(err, errProtocolWait) {
		return errProtocolWait
	}
	return err
}

var (
	errProtocolWait           = fmt.Errorf("PRT action waits for its protocol window: %w", txsender.ErrInconclusive)
	errDisputeInactive        = errors.New("PRT dispute no longer permits this action")
	errDisputeDataUnavailable = fmt.Errorf("PRT dispute action awaits local values: %w", txsender.ErrInconclusive)
)

func (s *delivery) candidates(ctx context.Context, block, facts txsender.BlockRef) ([]plannedAction, bool, error) {
	calls, disputeErr := s.collectDisputeCandidates(ctx, block, facts)
	var timedJoinUnresolved bool
	var errs []error
	if disputeErr != nil {
		errs = append(errs, disputeErr)
	}
	inventory := sentryInventoryOf(ctx)
	for _, kind := range ordinaryEpochActions {
		if kind != joinTournament &&
			(s.disputePreparationUrgent(block.Number) || s.earlierDispute(block, actionID{}, 0, s.refusedInPreviousPass)) {
			break
		}
		previousPage := s.deliverySweeps[kind]
		if kind == joinTournament && previousPage != nil {
			timedJoinUnresolved = previousPage.unresolvedJoin
		}
		apps, err := s.nextDeliveryApplications(ctx, kind)
		if err != nil {
			inventory.blockAll("application_inventory_read", err)
			errs = append(errs, err)
			continue
		}
		for _, app := range apps {
			if err := ctx.Err(); err != nil {
				return calls, timedJoinUnresolved, errors.Join(append(errs, err)...)
			}
			result := s.planOrdinaryApplication(ctx, app, kind, block, facts)
			call, planErr, childErr := result.call, result.err, result.childErr
			if err := errors.Join(planErr, childErr, ctx.Err()); ctx.Err() != nil || txsender.PassInvalid(err) {
				if active := s.deliverySweeps[kind]; kind == joinTournament && active != nil {
					active.unresolvedJoin = true
				}
				return calls, timedJoinUnresolved, errors.Join(append(errs, err)...)
			}
			if result.cutoff {
				// An incomplete join still protects the nonce against a neutral send.
				// Keep any independent failure returned together with cancellation.
				if planErr == nil && call == nil || txsender.WaitOnly(planErr, context.Canceled, context.DeadlineExceeded) {
					timedJoinUnresolved = timedJoinUnresolved || kind == joinTournament
					planErr = nil
				}
				if txsender.WaitOnly(childErr, context.Canceled, context.DeadlineExceeded) {
					childErr = nil
				}
			}
			s.warnJoinPlanningRefusal(app, block, planErr)
			s.warnPlanningPause(app, kind, block, planErr)
			var refusal *model.DeploymentRefusal
			if errors.As(planErr, &refusal) && txsender.WaitOnly(planErr, refusal) {
				timedJoinUnresolved = timedJoinUnresolved || kind == joinTournament && !refusal.Conclusive
			} else if planErr != nil && !errors.Is(planErr, txsender.ErrIneligible) {
				errs = append(errs, fmt.Errorf("planning PRT application %s, action %s: %w", app.Name, actionName(kind), planErr))
			}
			if call != nil && planErr == nil {
				calls = append(calls, *call)
			}
			if childErr != nil {
				errs = append(errs, childErr)
			}
			if result.child != nil {
				calls = append(calls, *result.child)
			}
		}
		if active := s.deliverySweeps[kind]; kind == joinTournament && active != nil {
			active.unresolvedJoin = timedJoinUnresolved || len(errs) != 0
		}
	}
	sortPlannedActions(calls)
	return calls, timedJoinUnresolved, errors.Join(errs...)
}

type ordinaryApplicationPlan struct {
	call, child   *plannedAction
	err, childErr error
	cutoff        bool
}

func (s *delivery) planOrdinaryApplication(ctx context.Context, app *model.Application, kind actionKind,
	block, facts txsender.BlockRef,
) ordinaryApplicationPlan {
	inventory := sentryInventoryOf(ctx)
	inventory.start(s, app)
	started := time.Now()
	appCtx, cancel := ctx, func() {}
	if kind == joinTournament || kind == recoverBond {
		appCtx, cancel = s.disputeReadContext(ctx)
	}
	defer cancel()
	call, err := s.planAction(appCtx, app, kind, block, facts)
	result := ordinaryApplicationPlan{call: call, err: err}
	inventory.result(app, kind, call, err)
	lastCall, lastErr := call, err
	if kind == recoverBond && appCtx.Err() == nil && !txsender.PassInvalid(err) {
		result.child, result.childErr = s.planChildRecovery(appCtx, app, block, facts)
		inventory.result(app, kind, result.child, result.childErr)
		// The child read shares the limit. A prior root error cannot describe this cutoff.
		lastCall, lastErr = result.child, result.childErr
	}
	result.cutoff = context.Cause(appCtx) == errDisputeReadLimit
	if result.cutoff {
		// A cutoff can suppress an ordinary planning error. It is not proof of an idle signer.
		inventory.result(app, kind, nil, errDisputeReadLimit)
		if !sentryPostSign(ctx) && ctx.Err() == nil && lastCall == nil && stoppedByContext(lastErr) {
			// Only a join and a bond recovery read under the limit.
			if kind == joinTournament {
				s.warnRootJoinReadTimeout(app, lastErr, time.Since(started))
			} else {
				scope := actionID{ApplicationID: app.ID, Application: app.IApplicationAddress, Kind: recoverBond}
				s.warnDisputeEvidence(scope, block, disputeClock{}, disputeReadError(appCtx, lastErr))
			}
		}
	}
	return result
}

func (s *delivery) disputeInventoryError(head txsender.BlockRef) error {
	if s.disputeWorker != nil && s.defensesScannedAt != head {
		return txsender.ErrInconclusive
	}
	return s.defenseInventoryErr
}

func (s *delivery) earlierDispute(head txsender.BlockRef, action actionID, deadline uint64, unavailable func(actionID) bool) bool {
	if s.defensesScannedAt != head {
		return false
	}
	for _, move := range s.freshDefenses {
		if move.Key != action && move.Deadline != 0 && (deadline == 0 || move.Deadline < deadline) &&
			!unavailable(move.Key) {
			return true
		}
	}
	return false
}

func (s *delivery) observeDisputeHead(head txsender.BlockRef) {
	for _, worker := range s.disputeWorkers() {
		if worker != nil {
			worker.observeHead(head)
		}
	}
}

func (s *delivery) disputePreparationUrgent(head uint64) bool {
	for _, worker := range s.disputeWorkers() {
		if worker == nil {
			continue
		}
		work := worker.freeSlotChoice()
		if work == nil || work.expiresAt == 0 {
			continue
		}
		latest := worker.lastUsefulHead(*work)
		if latest <= head || latest-head <= max(work.sendBlocks, 1) {
			return true
		}
	}
	return false
}

func (s *delivery) cancelSupersededPreparation(application int64, tournament common.Address) {
	// A tournament scan can cancel only its own work. A child preparationKey can serve several tournaments.
	// scanDisputeCandidates checks all the consumers in the application before it cancels shared child work.
	for _, worker := range s.disputeWorkers() {
		if worker != nil && worker.active != nil && !worker.active.offered {
			active := worker.active
			key := active.request.key
			if !active.request.witness && key.application == application &&
				(tournament == (common.Address{}) || !active.request.shared && key.tournament == tournament) {
				active.supersede()
			}
		}
	}
}

func (s *delivery) collectDisputeCandidates(ctx context.Context, head, policy txsender.BlockRef) ([]plannedAction, error) {
	if s.disputeWorker == nil {
		return nil, nil
	}
	// The background page also finds permissionless cleanup for applications
	// that have no local commitment. It never limits the live defense set.
	background, pageErr := s.nextDeliveryApplications(ctx, defendDispute)
	if pageErr != nil {
		sentryInventoryOf(ctx).blockAll("cleanup_inventory_read", pageErr)
	}
	calls, err := s.scanDisputeCandidates(ctx, head, policy, background)
	return calls, errors.Join(pageErr, err)
}

func (s *delivery) scanDisputeCandidates(
	ctx context.Context, head, policy txsender.BlockRef, background []*model.Application,
) (calls []plannedAction, scanErr error) {
	var inventoryErr error
	inventory := sentryInventoryOf(ctx)
	defer func() {
		if inventoryErr != nil {
			inventory.blockAll("live_dispute_inventory", inventoryErr)
		}
		s.defensesScannedAt, s.freshDefenses = head, slices.Clone(calls)
		s.defenseInventoryErr = inventoryErr
		if inventoryErr != nil && ctx.Err() == nil {
			s.reportUnconfirmedChildProgress(0, inventoryErr)
		}
		s.childInventory = nil
	}()
	filter := repository.ApplicationFilter{
		ConsensusType: new(model.Consensus_PRT), Enabled: new(true), HasDisputeCommitment: true,
	}
	through, err := s.repository.GetApplicationIDBoundary(ctx, filter)
	var errs []error
	checked := make(map[int64]struct{})
	complete := make(map[int64]bool)
	s.childInventory = make(map[repository.ChildOpeningKey]map[repository.ChildFacts]bool)
	scan := func(app *model.Application) {
		if _, seen := checked[app.ID]; seen {
			return
		}
		checked[app.ID] = struct{}{}
		for _, worker := range s.disputeWorkers() {
			if worker != nil && worker.active != nil && worker.active.request.key.application == app.ID {
				worker.active.offered = false
			}
		}
		var witnesses leafWitnessScan
		appCtx := context.WithValue(ctx, leafWitnessScanContext{}, &witnesses)
		inventory.start(s, app)
		moves, err := s.disputeCalls(appCtx, app, head, policy, nil)
		inventory.result(app, defendDispute, nil, err)
		// The typed wait is only for the optional inventory. The scanner's
		// ordinary error and clock handling still need the original sentinel.
		if _, unobserved := err.(*disputeSealUnobserved); unobserved {
			err = errProtocolWait
		}
		for j := range moves {
			inventory.result(app, defendDispute, &moves[j], nil)
		}
		err = disputeRefusalWait(err)
		if !applicationAllowsDisputeWork(app) || (err == nil || err == errDisputeInactive) && !witnesses.incomplete {
			s.disputeWorker.finishLeafWitnessScan(app.ID, witnesses.seen)
		}
		if err == errDisputeInactive {
			s.reportInactiveDisputeClocks(app.ID, head)
		}
		if err == nil || err == errDisputeInactive {
			// Shared child preparations can be canceled once the scan has offered
			// every consumer of the application.
			s.cancelSupersededPreparation(app.ID, common.Address{})
			complete[app.ID] = true
		}
		calls = append(calls, moves...)
		if err != nil && err != errProtocolWait && err != errDisputeInactive {
			scope := actionID{ApplicationID: app.ID, Application: app.IApplicationAddress, Kind: defendDispute}
			s.reportDisputeEvidence(scope, head, err)
			if ctx.Err() == nil {
				s.reportUnconfirmedChildProgress(app.ID, err)
			}
			errs = append(errs, fmt.Errorf("planning PRT dispute for %s: %w", app.IApplicationAddress, err))
		} else if err == nil || err == errDisputeInactive {
			for key, clock := range s.disputeClocks {
				if key.ApplicationID == app.ID && clock.asOf != head {
					delete(s.disputeClocks, key)
				}
			}
		}
	}
	if err != nil {
		inventoryErr = fmt.Errorf("read last application in live dispute inventory: %w", err)
	}
	var live []*model.Application
	for after := int64(0); inventoryErr == nil && after < through; {
		apps, err := s.repository.ListApplicationsByID(ctx, filter, after, through, deliveryApplicationPageSize)
		if err != nil {
			inventoryErr = fmt.Errorf("read live dispute inventory after application %d: %w", after, err)
			break
		}
		if len(apps) == 0 {
			if inventory != nil {
				inventory.blockAll("live_dispute_inventory_incomplete", nil)
			}
			break
		}
		live = append(live, apps...)
		after = apps[len(apps)-1].ID
	}
	deadlines := make(map[int64]uint64)
	for key, clock := range s.disputeClocks {
		if clock.deadline > head.Number && (deadlines[key.ApplicationID] == 0 || clock.deadline < deadlines[key.ApplicationID]) {
			deadlines[key.ApplicationID] = clock.deadline
		}
	}
	deadline := func(app *model.Application) uint64 {
		if block := deadlines[app.ID]; block != 0 {
			return block
		}
		return math.MaxUint64
	}
	slices.SortStableFunc(live, func(a, b *model.Application) int { return cmp.Compare(deadline(a), deadline(b)) })
	for _, apps := range [][]*model.Application{live, background} {
		for _, app := range apps {
			if err := ctx.Err(); err != nil {
				inventoryErr = err
				return calls, errors.Join(append(errs, err)...)
			}
			scan(app)
		}
	}
	if inventoryErr == nil {
		for key := range s.disputeClocks {
			if _, seen := checked[key.ApplicationID]; !seen {
				s.reportInactiveDisputeClocks(key.ApplicationID, head)
			}
		}
	}
	for _, worker := range s.disputeWorkers() {
		if worker == nil || worker.active == nil {
			continue
		}
		active := worker.active
		key := active.request.key
		if _, seen := checked[key.application]; !seen && inventoryErr == nil {
			app, err := s.repository.GetApplication(ctx, key.address.Hex())
			switch {
			case errors.Is(err, repository.ErrNotFound), err == nil && (app == nil || app.ID != key.application):
				active.supersede()
			case err == nil:
				scan(app)
			default:
				inventory.blockAll("live_dispute_inventory_read", err)
				errs = append(errs, err)
			}
		}
	}
	// Drop a collection that no child used after a complete scan of its application,
	// or when the complete inventory no longer lists the application. A failed read can hide a child that still needs it.
	settled := func(applicationID int64) bool {
		_, sawApplication := checked[applicationID]
		return complete[applicationID] || inventoryErr == nil && !sawApplication
	}
	for key, state := range s.childCollections {
		if !settled(key.ApplicationID) {
			continue
		}
		facts := s.childInventory[key]
		if len(facts) == 0 {
			delete(s.childCollections, key)
			continue
		}
		for pair := range state.prepared {
			if !facts[pair] {
				delete(state.prepared, pair)
			}
		}
	}
	unused := func(key repository.ChildOpeningKey) bool {
		return len(s.childInventory[key]) == 0 && settled(key.ApplicationID)
	}
	maps.DeleteFunc(s.childMetadataHolds, func(key repository.ChildOpeningKey, _ childMetadataHold) bool { return unused(key) })
	maps.DeleteFunc(s.childArtifactWrites, func(key repository.ChildOpeningKey, _ *childArtifactWrite) bool { return unused(key) })
	if inventoryErr == nil {
		s.pruneUnlistedLeafWitnesses(ctx, checked)
	}
	return calls, errors.Join(append(errs, inventoryErr)...)
}

func sortPlannedActions(calls []plannedAction) {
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
		if a.Key.Kind == defendDispute && b.Key.Kind == defendDispute && a.Deadline == 0 && b.Deadline == 0 {
			return cmp.Compare(b.disputeDepth, a.disputeDepth)
		}
		return int(a.Key.Kind) - int(b.Key.Kind)
	})
}
