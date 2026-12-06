// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
)

func (s *delivery) planDisputeChildren(
	ctx context.Context, path disputePath, rootView recentTournament,
	rootOpening disputeOpening, localParent common.Hash, expected *actionID,
	descriptorClocks map[common.Hash][]descriptorObligation,
) ([]plannedAction, error) {
	root := rootView.batch.Tournament
	parents := make(map[common.Hash]*model.Match)
	for _, match := range rootView.batch.Matches {
		if descriptorClocks != nil {
			if _, present := descriptorClocks[match.IDHash]; present {
				parents[match.IDHash] = match
			}
			continue
		}
		if expected == nil && match.Snapshot.Phase == model.MatchPhaseUninitialized && match.Snapshot.AsOfBlock == path.head.Number {
			// A child collection can serve another match in the same application scan.
			for _, worker := range s.disputeWorkers() {
				if worker != nil && worker.active != nil {
					key := worker.active.request.key
					if key.application == path.app.ID && key.epoch == path.epoch.Index &&
						key.childStage == 0 && key.parentMatch != (common.Hash{}) && key.parentMatch == match.IDHash {
						worker.active.cancel()
					}
				}
			}
		}
		if match.Snapshot.Phase == model.MatchPhaseSealed &&
			(expected == nil || expected.Target != root.Address || expected.Match == match.IDHash) {
			parents[match.IDHash] = match
		}
	}
	if len(parents) == 0 {
		if expected != nil && expected.Target == root.Address && expected.Identity != (common.Hash{}) {
			return nil, errDisputeInactive
		}
		return nil, nil
	}
	var childViews map[common.Hash]*model.Tournament
	if path.foreclosed && expected == nil && descriptorClocks == nil {
		// Report each sealed parent even if the child evidence is unavailable.
		childViews = make(map[common.Hash]*model.Tournament)
		defer func() {
			for _, parent := range parents {
				one := commitmentOnPath(rootView.batch.Commitments, parent.CommitmentOne)
				two := commitmentOnPath(rootView.batch.Commitments, parent.CommitmentTwo)
				if one != nil && two != nil {
					s.warnForeclosedDisputeMatch(path, root, parent, one.Snapshot, two.Snapshot, childViews[parent.IDHash])
				}
			}
		}()
	}
	filter := repository.TournamentFilter{EpochIndex: &path.epoch.Index, ParentTournamentAddress: &root.Address}
	inventoryCtx, cancel := s.disputeReadContext(ctx)
	stored, _, err := s.repository.ListTournaments(inventoryCtx, path.app.IApplicationAddress.Hex(), filter, repository.Pagination{}, false)
	err = disputeReadError(inventoryCtx, err)
	cancel()
	if err != nil {
		return nil, err
	}
	creations := make(map[common.Address]*TournamentCreation)
	rejected := make(map[common.Address]struct{})
	var calls []plannedAction
	var errs []error
	for _, event := range rootView.children {
		parent := parents[event.MatchIdHash]
		if parent == nil || expected != nil && expected.Target != root.Address && expected.Target != event.ChildTournament {
			continue
		}
		if _, invalid := rejected[event.ChildTournament]; invalid {
			continue
		}
		creation, err := childTournamentCreation(root, parent, event)
		if creations[event.ChildTournament] != nil {
			err = fmt.Errorf("multiple creations of child tournament %s", event.ChildTournament)
		}
		if err != nil {
			scope := actionID{ApplicationID: path.app.ID, Application: path.app.IApplicationAddress, Epoch: path.epoch.Index,
				Kind: defendDispute, Target: event.ChildTournament}
			errs = append(errs, &disputeEvidenceError{scope: scope, cause: err})
			rejected[event.ChildTournament] = struct{}{}
			delete(creations, event.ChildTournament)
			continue
		}
		creations[creation.Address] = creation
	}

	plan := func(parent *model.Match, stored *model.Tournament, creation *TournamentCreation) {
		childCtx, cancel := s.disputeReadContext(ctx)
		defer cancel()
		recent, err := s.readRecentChild(childCtx, path.app, path.epoch, root, parent, stored, creation, path.head)
		if descriptorClocks != nil {
			// Keep the unknown clock unless the child evidence establishes its obligations.
			if err != nil {
				return
			}
			child := recent.batch.Tournament
			decision, err := planChildReturn(path.head.Number, parent, child, localParent)
			if err != nil {
				return
			}
			closes, canJoin, err := childJoinWindow(child, path.head.Number)
			if err == nil {
				expectedEnd := childExpectedFinalState(parent, child, localParent)
				descriptorClocks[parent.IDHash] = s.childDescriptorObligations(childCtx, path, parent, recent.batch,
					decision, expectedEnd, canJoin, closes)
			}
			return
		}
		if err == nil {
			if childViews != nil {
				child := recent.batch.Tournament
				previous, seen := childViews[parent.IDHash]
				if !seen {
					childViews[parent.IDHash] = child
				} else if previous == nil || previous.Address != child.Address {
					childViews[parent.IDHash] = nil // Conflicting evidence cannot identify an ending call.
				}
			}
			var planned []plannedAction
			planned, err = s.planDisputeChild(childCtx, path, root, parent, recent, rootOpening, localParent, expected)
			if expected == nil && err == nil {
				s.cancelSupersededPreparation(path.app.ID, recent.batch.Tournament.Address)
			}
			for _, call := range planned {
				if expected == nil || call.Key == *expected {
					calls = append(calls, call)
				} else if call.Key.Move == expected.Move && call.Key.Match == expected.Match {
					err = errors.Join(err, errProtocolWait)
				}
			}
		}
		err = disputeReadError(childCtx, err)
		if path.witnessScan != nil && errors.Is(err, errProtocolWait) {
			path.witnessScan.incomplete = true
		}
		if err != nil && err != errProtocolWait && err != errDisputeInactive {
			var target common.Address
			if stored != nil {
				target = stored.Address
			} else if creation != nil {
				target = creation.Address
			}
			scope := actionID{ApplicationID: path.app.ID, Application: path.app.IApplicationAddress, Epoch: path.epoch.Index,
				Kind: defendDispute, Target: target}
			err = &disputeEvidenceError{scope: scope, cause: err}
		}
		if err == errProtocolWait {
			sentryInventoryOf(ctx).result(path.app, defendDispute, nil, err)
		} else if err != nil {
			errs = append(errs, err)
		}
	}
	for _, child := range stored {
		if _, invalid := rejected[child.Address]; invalid {
			continue
		}
		if child.ParentMatchIDHash == nil || parents[*child.ParentMatchIDHash] == nil ||
			expected != nil && expected.Target != root.Address && expected.Target != child.Address {
			continue
		}
		plan(parents[*child.ParentMatchIDHash], child, creations[child.Address])
		delete(creations, child.Address)
	}
	for _, event := range rootView.children {
		if creation := creations[event.ChildTournament]; creation != nil {
			if expected == nil || expected.Target == root.Address || expected.Target == creation.Address {
				plan(parents[event.MatchIdHash], nil, creation)
			}
		}
	}
	if len(errs) == 1 {
		return calls, errs[0]
	}
	return calls, errors.Join(errs...)
}

// The caller checks InnerResult with planChildReturn first.
func childJoinWindow(child *model.Tournament, head uint64) (uint64, bool, error) {
	if child.Snapshot.InnerResult.Disposition != model.InnerTournamentUnsettled {
		return 0, false, nil
	}
	closes, valid := descriptorJoinEnd(child.StartInstant, child.Allowance, head)
	if !valid {
		return 0, false, fmt.Errorf("child %s has an invalid join clock", child.Address)
	}
	return closes, child.Snapshot.AcceptsJoins && canIncludeBefore(head, 1, closes), nil
}

func (s *delivery) planDisputeChild(
	ctx context.Context, path disputePath, root *model.Tournament, parent *model.Match,
	recent recentTournament, rootOpening disputeOpening, localParent common.Hash, expected *actionID,
) ([]plannedAction, error) {
	batch := recent.batch
	child := batch.Tournament
	path.parentMatch = parent.IDHash
	decision, err := planChildReturn(path.head.Number, parent, child, localParent)
	if err != nil {
		return nil, err
	}
	layout := path.layout
	expectedEnd := childExpectedFinalState(parent, child, localParent)
	// The descriptor warning runs before the move switch and needs the join
	// clock of an unsettled child. A settled child gives no clock and no error.
	// The projection rejects a clock that starts after the head.
	closes, canJoin, err := childJoinWindow(child, path.head.Number)
	if err != nil {
		return nil, err
	}
	if !matchesStoredTournament(path.assessment, layout, model.TournamentLevelCount-1, child) {
		key := descriptorWarningKey(path.app, path.epoch.Index, child.Address, defendDispute)
		if warningDue(s.diagnostics.planningWarnings[key]) {
			open := s.childDescriptorObligations(ctx, path, parent, batch, decision, expectedEnd, canJoin, closes)
			s.warnDescriptorMismatch(path.app, path.epoch.Index, path.head, child.Address, path.assessment, layout,
				child.Level, child.Log2Step, child.Height, child.Kind, defendDispute, open)
		}
		return nil, errProtocolWait
	}
	switch decision.move { //nolint:exhaustive // planChildReturn selects return, cleanup or wait.
	case returnDisputeChild:
		if !rootOpening.verify(localParent) {
			return nil, fmt.Errorf("parent opening does not match the commitment supported by the child")
		}
		data, err := packDisputeMove("winInnerTournament", child.Address, rootOpening.left, rootOpening.right)
		if err != nil {
			return nil, err
		}
		return []plannedAction{*s.disputeCall(path, root, parent.IDHash, decision.move, data, new(big.Int), decision.expiresAt)}, nil
	case eliminateDisputeChild:
		data, err := packDisputeMove("eliminateInnerTournament", child.Address)
		if err != nil {
			return nil, err
		}
		call := s.disputeCall(path, root, parent.IDHash, decision.move, data, new(big.Int), 0)
		call.disputeDepth = child.Level
		return []plannedAction{*call}, nil
	}
	if child.Snapshot.InnerResult.Disposition != model.InnerTournamentUnsettled ||
		!child.Snapshot.AcceptsJoins && child.Snapshot.Standing != model.TournamentStandingMatchesActive {
		return nil, nil
	}
	if expectedEnd == nil {
		return s.planDisputeMatches(ctx, path, batch, nil, disputeOpening{}, common.Hash{}, expected)
	}
	path.generation = recent.generation
	position, err := childDisputePosition(child, layout)
	if err != nil {
		return nil, err
	}
	key := repository.ChildOpeningKey{ApplicationID: path.app.ID, EpochIndex: path.epoch.Index, BaseCycle: child.BaseCycle}
	initial, final := child.InitialHash, *expectedEnd
	state, err := s.childCollection(ctx, key, initial, final)
	if err != nil {
		calls, planErr := s.planDisputeMatches(ctx, path, batch, nil, disputeOpening{}, common.Hash{}, expected)
		return calls, errors.Join(planErr, err)
	}
	if s.childInventory != nil {
		if s.childInventory[key] == nil {
			s.childInventory[key] = make(map[repository.ChildFacts]bool)
		}
		s.childInventory[key][repository.ChildFacts{InitialHash: initial, FinalStateHash: final}] = true
	}
	known := state.opening
	if known == nil {
		known = state.pending
	}
	var local common.Hash
	var opening disputeOpening
	if known != nil {
		local = known.Root
		opening = disputeOpening{known.Left, known.Right}
		if !known.Valid() || known.InitialHash != initial || known.FinalStateHash != final {
			s.warnInvalidChildOpening(path, child, closes, final, known)
			var calls []plannedAction
			var planErr error
			if expected == nil || expected.Move != joinDisputeChild {
				calls, planErr = s.planDisputeMatches(ctx, path, batch, nil, disputeOpening{}, common.Hash{}, expected)
			}
			if s.pendingChildActionNeedsOpening(path.head.Number, expected) {
				planErr = errors.Join(planErr, errDisputeDataUnavailable)
			}
			return calls, planErr
		}
	}
	joined := commitmentOnPath(batch.Commitments, local)
	if joined != nil && joined.FinalStateHash != final {
		return nil, fmt.Errorf("local child commitment has different final state")
	}
	// Check the stored opening here. The later guard checks a pending opening before storage.
	if joined == nil && canJoin && state.opening != nil && s.refuseSecondChildJoin(path, batch, local, closes, closes) {
		canJoin = false
	}
	var calls []plannedAction
	var planErr error
	if state.opening != nil && joined != nil {
		tree := &publishedChildTree{work: childCollectionWork{path: path, child: child, key: key, position: position,
			final: final, closes: closes}, opening: *state.opening}
		calls, planErr = s.planDisputeMatches(ctx, path, batch, tree, opening, local, expected)
	} else if expected == nil || expected.Move != joinDisputeChild {
		// A valid opening identifies the local root even if this complete
		// tournament view contains no commitment for it, so the leaf-witness
		// scan stays complete.
		var knownRoot common.Hash
		if state.opening != nil {
			knownRoot = local
		}
		calls, planErr = s.planDisputeMatches(ctx, path, batch, nil, disputeOpening{}, knownRoot, expected)
	}

	needsJoin := canJoin && joined == nil
	// The join window allows storage of a pending opening whose root another sender joined.
	deadline := childPreparationExpiry(path.head.Number, closes, batch, final, local,
		needsJoin || canJoin && state.pending != nil, state.opening == nil, s.disputeBudget.leafTiming(false))
	// A collection can finish after the join window with a different root.
	// Check the current signer commitment before closing the candidate or leaving it idle.
	if state.pending != nil && s.refuseSecondChildJoin(path, batch, local, closes, deadline) {
		return calls, planErr
	}
	if deadline == 0 || state.terminal {
		return calls, planErr
	}
	signer := s.txOptsFactory.From()
	ownCommitmentObserved := slices.ContainsFunc(batch.Commitments, func(c *model.Commitment) bool {
		return c.SubmitterAddress == signer
	})
	work := childCollectionWork{
		path: path, child: child, position: position, final: final, key: key, closes: closes, expires: deadline,
		ownCommitmentObserved: ownCommitmentObserved,
	}
	switch {
	case state.opening == nil:
		if _, held := s.childMetadataHolds[key]; state.pending == nil || held {
			var writable bool
			writable, err = s.checkChildArtifactWrite(ctx, work, nil)
			if !writable {
				break
			}
		}
		if state.pending != nil {
			err = s.closeChildCollection(work, state)
		} else {
			err = s.replayChildCollection(work, state)
		}
	default:
		if needsJoin && child.CreationEvent != nil &&
			child.CreationEvent.BlockNumber <= path.policy.Number && path.policy.Hash != (common.Hash{}) {
			var joins []plannedAction
			joins, err = s.preparePublishedChildJoin(ctx, work, batch, parent, *state.opening)
			calls = append(calls, joins...)
		}
		if needsJoin && expected != nil && expected.Move == joinDisputeChild && len(calls) == 0 && err == nil {
			err = errDisputeDataUnavailable
		}
	}
	if state.opening == nil && planErr == nil && s.pendingChildActionNeedsOpening(path.head.Number, expected) {
		// A new candidate cannot release a pending nonce until the durable
		// opening can be read. The job above only offers a write.
		planErr = errDisputeDataUnavailable
	}
	return calls, errors.Join(planErr, err)
}

// The calldata of a pending child join, bisection, seal, timeout or leaf proof
// comes from the stored opening. While the opening is absent or invalid, such a
// pending action stays inconclusive. The guard turns off only when the deadline
// recorded for the action is known and the next block can no longer precede it,
// because then the action cannot land in time. An unknown deadline keeps the
// guard on.
func (s *delivery) pendingChildActionNeedsOpening(head uint64, pending *actionID) bool {
	if pending == nil {
		return false
	}
	if deadline := s.diagnostics.pendingDeadline(*pending); deadline != 0 && !canIncludeBefore(head, 1, deadline) {
		return false
	}
	move := pending.Move
	return move == joinDisputeChild || move == advanceDisputeMatch || move == sealDisputeLeaf || move == sealDisputeInner ||
		move == winDisputeByTimeout || move == proveDisputeLeaf
}

func (s *delivery) refuseSecondChildJoin(
	path disputePath, batch *repository.TournamentEventBatch, proposed common.Hash, closes, deadline uint64,
) bool {
	child := batch.Tournament
	for _, prior := range batch.Commitments {
		if prior.SubmitterAddress != s.txOptsFactory.From() || prior.Commitment == proposed {
			continue
		}
		scope := actionID{ApplicationID: path.app.ID, Application: path.app.IApplicationAddress,
			Epoch: path.epoch.Index, Target: child.Address, Kind: defendDispute, Move: joinDisputeChild}
		if s.planningWarningDue(scope) {
			priorDeadline := priorChildCommitmentDeadline(batch, prior)
			if deadline == 0 {
				deadline = priorDeadline
				if path.head.Number < closes {
					deadline = max(deadline, closes)
				}
			}
			s.Logger.Error("PRT signer already joined this child with a different commitment",
				"condition", "prt_child_second_join_refused", "application", path.app.IApplicationAddress, "epoch", path.epoch.Index,
				"tournament", child.Address, "parent_match", path.parentMatch, "prior_commitment", prior.Commitment,
				"computed_commitment", proposed, "join_close_block", closes, "deadline_block", deadline,
				"prior_clock_deadline_block", priorDeadline, "prior_clock_running", prior.Snapshot.ClockRunning,
				"own_commitment_observed", true)
		}
		return true
	}
	return false
}

// A paused commitment has a projected deadline while its opponent's clock is running.
func priorChildCommitmentDeadline(batch *repository.TournamentEventBatch, prior *model.Commitment) uint64 {
	ours := disputeStanding(prior)
	if ours.ClockRunning {
		return ours.ClockDeadline
	}
	for _, match := range batch.Matches {
		if match.Snapshot.Bisection == nil {
			continue
		}
		var opponent common.Hash
		switch matchSide(match, prior.Commitment) {
		case model.CommitmentSideOne:
			opponent = match.CommitmentTwo
		case model.CommitmentSideTwo:
			opponent = match.CommitmentOne
		default:
			continue
		}
		if theirs := commitmentOnPath(batch.Commitments, opponent); theirs != nil {
			return observedDisputeDeadline(ours, disputeStanding(theirs))
		}
	}
	return ours.ClockDeadline
}

func (s *delivery) warnInvalidChildOpening(
	path disputePath, child *model.Tournament, closes uint64, expectedEnd common.Hash, stored *repository.ChildOpening,
) {
	condition := "prt_child_opening_invalid"
	if stored.Valid() {
		condition = "prt_child_computation_key_conflict"
	}
	scope := actionID{ApplicationID: path.app.ID, Epoch: path.epoch.Index, Target: child.Address, Kind: defendDispute}
	if s.planningWarningDue(scope) {
		s.Logger.Error("PRT child opening does not verify on this path", "condition", condition,
			"application", path.app.IApplicationAddress, "epoch", path.epoch.Index, "tournament", child.Address,
			"base_cycle", child.BaseCycle.ToBig(), "join_close_block", closes, "root", stored.Root,
			"expected_initial", child.InitialHash, "stored_initial", stored.InitialHash,
			"expected_final", expectedEnd, "stored_final", stored.FinalStateHash)
	}
}

// A paused commitment pays the blocks after the rival's deadline from its remaining allowance.
func pausedCommitmentDeadline(rivalDeadline, allowance uint64) (uint64, bool) {
	if allowance > math.MaxUint64-rivalDeadline {
		return 0, false
	}
	return rivalDeadline + allowance, true
}

// A feasible join can use the work until the join-close block. A sealed match
// uses it only to reconstruct a missing header for the step or timeout.
func childPreparationExpiry(
	head, closes uint64, batch *repository.TournamentEventBatch, final, root common.Hash,
	canJoin, needsHeader bool, timing leafTiming,
) uint64 {
	var expiry uint64
	if canJoin {
		expiry = closes
	}
	for _, match := range batch.Matches {
		sealed := match.Snapshot.Phase == model.MatchPhaseSealed
		if sealed {
			if !needsHeader || match.LeafSeal == nil {
				continue
			}
		} else if match.Snapshot.Bisection == nil {
			continue
		}
		for _, pair := range [][2]common.Hash{{match.CommitmentOne, match.CommitmentTwo}, {match.CommitmentTwo, match.CommitmentOne}} {
			local := commitmentOnPath(batch.Commitments, pair[0])
			if local == nil || local.FinalStateHash != final || root != (common.Hash{}) && local.Commitment != root {
				continue
			}
			if sealed {
				seal := match.LeafSeal
				own, opponent := seal.DeadlineOne, seal.DeadlineTwo
				if local.Commitment == match.CommitmentTwo {
					own, opponent = opponent, own
				}
				decision := planLeafAction(head, own, opponent, timing)
				if (decision.awaitProof || decision.reserveSigner || decision.move == winDisputeByTimeout) &&
					(expiry == 0 || decision.expiresAt < expiry) {
					expiry = decision.expiresAt
				}
				continue
			}
			deadline := local.Snapshot.ClockDeadline
			if !local.Snapshot.ClockRunning && match.Snapshot.Bisection != nil {
				other := commitmentOnPath(batch.Commitments, pair[1])
				if other == nil || !other.Snapshot.ClockRunning {
					continue
				}
				// If the elimination block does not fit, retain preparation until the rival's deadline.
				deadline = other.Snapshot.ClockDeadline
				if pausedDeadline, ok := pausedCommitmentDeadline(deadline, local.Snapshot.ClockAllowance); ok {
					deadline = pausedDeadline
				}
			}
			if canIncludeBefore(head, 1, deadline) && (expiry == 0 || deadline < expiry) {
				expiry = deadline
			}
		}
	}
	return expiry
}

func (s *delivery) childJoinCall(
	path disputePath, child, policyChild *model.Tournament, parent common.Hash, opening disputeOpening,
	siblings []common.Hash, final common.Hash, closes uint64,
) ([]plannedAction, error) {
	bond := policyChild.BondValue.ToBig()
	if bond.Sign() <= 0 || policyChild.BondValue != child.BondValue {
		return nil, fmt.Errorf("child %s join bond contradicts its policy creation", child.Address)
	}
	if got, want := uint64(len(siblings)), path.layout.RootLog2Step(); got != want {
		return nil, fmt.Errorf("child %s proof has %d siblings, expected %d", child.Address, got, want)
	}
	data, err := packDisputeMove("joinTournament", final, hashSliceToByteSlice(siblings), opening.left, opening.right)
	if err != nil {
		return nil, err
	}
	return []plannedAction{*s.disputeCall(path, child, parent, joinDisputeChild, data, bond, closes)}, nil
}

// A policy view supplies the child generation, parent link and bond. The
// latest view supplies independent eligibility for the same exact payload.
func (s *delivery) policyChildJoinView(
	ctx context.Context, path disputePath, child *model.Tournament, parentID common.Hash,
) (*repository.TournamentEventBatch, error) {
	if err := s.verifyPublicationPair(ctx, path.policy, path.head); err != nil {
		return nil, fmt.Errorf("verify child join policy ancestry: %w", err)
	}
	if path.policy.Number == path.head.Number && path.policy.Hash == path.head.Hash {
		// The caller already verified the complete path at this exact hash.
		return &repository.TournamentEventBatch{Tournament: child}, nil
	}
	adapter, err := s.adapterFactory.CreateDaveConsensusAdapter(path.app.IConsensusAddress)
	if err != nil {
		return nil, err
	}
	root, err := s.recentDisputeRoot(ctx, path.app, path.epoch, adapter, path.policy, txsender.BlockRef{})
	if err != nil {
		return nil, err
	}
	var parent *model.Match
	for _, candidate := range root.batch.Matches {
		if candidate.IDHash == parentID && candidate.Snapshot.Phase == model.MatchPhaseSealed {
			parent = candidate
			break
		}
	}
	if parent == nil {
		return nil, errProtocolWait
	}
	var creation *TournamentCreation
	for _, event := range root.children {
		if event.ChildTournament == child.Address && event.MatchIdHash == parentID {
			if creation != nil {
				return nil, txsender.ErrInconclusive
			}
			creation, err = childTournamentCreation(root.batch.Tournament, parent, event)
			if err != nil {
				return nil, err
			}
		}
	}
	stored, err := s.repository.GetTournament(ctx, path.app.IApplicationAddress.Hex(), child.Address.Hex())
	if err != nil {
		return nil, err
	}
	policyChild, err := s.readRecentChild(ctx, path.app, path.epoch, root.batch.Tournament, parent, stored, creation, path.policy)
	if err != nil {
		return nil, err
	}
	projection := policyChild.batch.Tournament
	if projection.CreationEvent == nil || *projection.CreationEvent != *child.CreationEvent ||
		projection.InitialHash != child.InitialHash || projection.BaseCycle != child.BaseCycle ||
		projection.Height != child.Height || projection.Log2Step != child.Log2Step || projection.Kind != child.Kind {
		return nil, fmt.Errorf("%w: child %s changes across latest and policy views", txsender.ErrInconclusive, child.Address)
	}
	return policyChild.batch, nil
}
