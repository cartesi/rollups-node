// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type childOpeningConflictError struct {
	retained, recalculated common.Hash
}

func (e *childOpeningConflictError) Error() string {
	return fmt.Sprintf("retained root %s, recalculated root %s", e.retained, e.recalculated)
}

func (*childOpeningConflictError) Unwrap() error { return repository.ErrChildOpeningConflict }

const childOpeningWithheldMoves = "join, bisection, seal, step"
const childOpeningOperatorAction = "restore the previous node binary and emulator"

func (s *delivery) planDisputeChildren(
	ctx context.Context, path disputePath, rootView recentTournament,
	rootOpening disputeOpening, localParent common.Hash, expected *actionID,
) ([]plannedAction, error) {
	root := rootView.batch.Tournament
	parents := make(map[common.Hash]*model.Match)
	for _, match := range rootView.batch.Matches {
		if expected == nil && match.Snapshot.Phase == model.MatchPhaseUninitialized && match.Snapshot.AsOfBlock == path.head.Number {
			for _, worker := range s.disputeWorkers() {
				if worker != nil && worker.active != nil {
					key := worker.active.request.key
					if key.application == path.app.ID && key.epoch == path.epoch.Index &&
						key.parentMatch != (common.Hash{}) && key.parentMatch == match.IDHash {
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
	if path.foreclosed && expected == nil {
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
		if err != nil && err != errProtocolWait {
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

func (s *delivery) planDisputeChild(
	ctx context.Context, path disputePath, root *model.Tournament, parent *model.Match,
	recent recentTournament, rootOpening disputeOpening, localParent common.Hash, expected *actionID,
) ([]plannedAction, error) {
	batch := recent.batch
	child := batch.Tournament
	path.parentMatch = parent.IDHash
	if child.Kind != model.TournamentKindLeaf || child.Log2Step != 0 || child.Height != childDisputeHeight {
		return nil, errProtocolWait
	}
	decision, err := planChildReturn(path.head.Number, parent, child, localParent)
	if err != nil {
		return nil, err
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
	var expectedEnd *common.Hash
	switch matchSide(parent, localParent) {
	case model.CommitmentSideOne:
		expectedEnd = child.ContestedFinalStateOne
	case model.CommitmentSideTwo:
		expectedEnd = child.ContestedFinalStateTwo
	}
	if expectedEnd == nil {
		return s.planDisputeMatches(path, batch, nil, disputeOpening{}, common.Hash{}, expected)
	}
	if child.Allowance > math.MaxUint64-child.StartInstant {
		return nil, fmt.Errorf("child %s join clock overflows", child.Address)
	}
	closes := child.StartInstant + child.Allowance
	deadline := childPreparationExpiry(path.head.Number, closes, batch, *expectedEnd, s.disputeBudget.leafTiming(false))
	key := disputeWorkKey{application: path.app.ID, address: path.app.IApplicationAddress, epoch: path.epoch.Index,
		tournament: child.Address, parentMatch: parent.IDHash,
		facts: crypto.Keccak256Hash(path.generation[:], recent.generation[:], localParent[:], expectedEnd[:])}
	storageKey := repository.ChildOpeningKey{ApplicationID: key.application, EpochIndex: key.epoch,
		Tournament: key.tournament, Generation: key.facts}
	path.generation = recent.generation
	prepared, ready := s.disputeWorker.prepared(key)
	if !ready {
		return s.planChildWithoutTree(ctx, path, batch, expected, *expectedEnd, key, storageKey, deadline)
	}
	if prepared.openingConflict {
		retained, err := s.childOpenings.GetChildOpening(ctx, storageKey)
		if err != nil && !errors.Is(err, repository.ErrChildOpeningConflict) {
			return nil, err
		}
		if retained == nil || *retained != prepared.opening {
			return s.planChildWithoutTree(ctx, path, batch, expected, *expectedEnd, key, storageKey, deadline)
		}
	}
	tree, proof := prepared.tree, prepared.proof
	s.offerChildInteriorDiagnostic(path, child, tree, key, deadline)
	local := prepared.opening.Root
	opening := disputeOpening{prepared.opening.Left, prepared.opening.Right}
	joined := commitmentOnPath(batch.Commitments, local)
	if joined == nil {
		for _, previous := range batch.Commitments {
			if previous.SubmitterAddress == s.txOptsFactory.From() {
				if s.planningWarningDue(actionID{ApplicationID: path.app.ID, Target: child.Address, Move: joinDisputeChild}) {
					s.Logger.Error("PRT already joined this child with a different commitment",
						"application", path.app.IApplicationAddress, "epoch", path.epoch.Index,
						"tournament", child.Address, "prior_commitment", previous.Commitment, "computed_commitment", local)
				}
				return nil, nil
			}
		}
		return s.joinDisputeChild(ctx, path, child, parent, local, opening, proof.Siblings, *expectedEnd, closes)
	}
	if joined.FinalStateHash != *expectedEnd {
		return nil, fmt.Errorf("local child commitment has different final state")
	}
	return s.planDisputeMatches(path, batch, tree, opening, local, expected)
}

func (s *delivery) planChildWithoutTree(
	ctx context.Context, path disputePath, batch *repository.TournamentEventBatch, expected *actionID, expectedEnd common.Hash,
	key disputeWorkKey, storageKey repository.ChildOpeningKey, deadline uint64,
) ([]plannedAction, error) {
	child := batch.Tournament
	stored, err := s.childOpenings.GetChildOpening(ctx, storageKey)
	conflicted := errors.Is(err, repository.ErrChildOpeningConflict)
	path.openingConflict = conflicted
	var local common.Hash
	var opening disputeOpening
	if stored != nil && (err == nil || conflicted) {
		if !stored.Valid() {
			err = fmt.Errorf("stored child opening for %s differs from its root", child.Address)
		} else if joined := commitmentOnPath(batch.Commitments, stored.Root); joined != nil {
			if joined.FinalStateHash != expectedEnd {
				err = fmt.Errorf("stored child commitment for %s differs from its parent state", child.Address)
			} else {
				local, opening = stored.Root, disputeOpening{stored.Left, stored.Right}
			}
		}
	}
	// A cold process can defend with the verified opening while the private
	// replay slot is occupied. Only bisection, sealing and a new join need a tree.
	calls, planErr := s.planDisputeMatches(path, batch, nil, opening, local, expected)
	if err != nil && !errors.Is(err, repository.ErrChildOpeningConflict) {
		return calls, errors.Join(err, planErr)
	}
	if conflicted {
		var retained common.Hash
		if stored != nil {
			retained = stored.Root
		}
		s.warnChildOpeningConflict(path, child, deadline, retained)
	}
	if !conflicted && local != (common.Hash{}) && !childNeedsTree(batch.Matches, local) {
		return calls, planErr
	}
	budget := path.budgets[child.Level]
	var joinMargin uint64
	if child.Snapshot.AcceptsJoins && deadline == child.StartInstant+child.Allowance {
		joinMargin = budget.ResponseBudget + min(budget.CommitmentBudget, math.MaxUint64-budget.ResponseBudget)
	}
	_, _, err = s.disputeWorker.offer(disputeWorkRequest{
		key: key, freeUntil: disputeFreeBudgetEnd(child.StartInstant, joinMargin), expiresAt: deadline,
		sendBlocks: s.disputeBudget.leafTiming(true).proofBlocks,
		shared:     true,
		prepare: func(ctx context.Context) (disputePreparation, error) {
			tree, err := s.disputeReplay.buildChildTree(ctx, path.app, path.epoch, child, expectedEnd)
			if err != nil {
				return disputePreparation{}, err
			}
			proof, err := tree.proof(ctx, (1<<child.Height)-1)
			if err != nil {
				return disputePreparation{}, err
			}
			if proof.Node != expectedEnd {
				return disputePreparation{}, fmt.Errorf("child %s proof ends at a different parent state", child.Address)
			}
			left, right, err := proof.BuildRootChildren()
			if err != nil {
				return disputePreparation{}, err
			}
			value := repository.ChildOpening{Root: proof.BuildRoot(), Left: left, Right: right}
			err = s.childOpenings.StoreChildOpening(ctx, storageKey, value)
			conflicted := errors.Is(err, repository.ErrChildOpeningConflict)
			if err != nil && !conflicted {
				return disputePreparation{}, err
			}
			if conflicted {
				// The durable record remains the authority across retries. A
				// mismatching tree must never occupy the worker's ready cache.
				kept, readErr := s.childOpenings.GetChildOpening(ctx, storageKey)
				if readErr != nil && !errors.Is(readErr, repository.ErrChildOpeningConflict) {
					return disputePreparation{}, readErr
				}
				if kept == nil || *kept != value {
					var retained common.Hash
					if kept != nil {
						retained = kept.Root
					}
					return disputePreparation{}, &childOpeningConflictError{retained: retained, recalculated: value.Root}
				}
			}
			return disputePreparation{tree: tree, proof: proof, opening: value, openingConflict: conflicted}, nil
		}})
	return calls, errors.Join(err, planErr)
}

func (s *delivery) warnChildOpeningConflict(
	path disputePath, child *model.Tournament, deadline uint64, retained common.Hash,
) {
	scope := actionID{ApplicationID: path.app.ID, Epoch: path.epoch.Index, Target: child.Address, Kind: defendDispute}
	if s.planningWarningDue(scope) {
		s.Logger.Warn("PRT child opening needs a matching replay", "condition", "prt_child_opening_replay_pending",
			"application", path.app.IApplicationAddress, "epoch", path.epoch.Index, "tournament", child.Address,
			"deadline_block", deadline, "block", path.head.Number, "retained_root", retained,
			"withheld_moves", childOpeningWithheldMoves, "waits_for", "a replay of the retained opening",
			"operator_action", childOpeningOperatorAction)
	}
}

func childNeedsTree(matches []*model.Match, local common.Hash) bool {
	for _, match := range matches {
		if match.Snapshot.Bisection != nil && matchSide(match, local) != "" {
			return true
		}
	}
	return false
}

// A verified construction is ready before this optional job is offered.
// A required preparation preempts this diagnostic when both need the slot.
func (s *delivery) offerChildInteriorDiagnostic(
	path disputePath, child *model.Tournament, tree *childDisputeTree, key disputeWorkKey, deadline uint64,
) {
	const diagnosticHeadroom = 4
	if s.disputeWorker.ready[key].interiorChecked ||
		deadline != 0 && !canIncludeBefore(path.head.Number, diagnosticHeadroom, deadline) {
		return
	}
	key.diagnostic = true
	_, _, _ = s.disputeWorker.offer(disputeWorkRequest{
		key: key, expiresAt: deadline,
		prepare: func(ctx context.Context) (disputePreparation, error) {
			const budget = 2 * time.Second
			check, cancel := context.WithTimeout(ctx, budget)
			defer cancel()
			err := s.disputeReplay.checkChildInterior(check, path.app, path.epoch, child, tree)
			if errors.Is(err, machine.ErrOrphanServer) || ctx.Err() != nil {
				return disputePreparation{}, errors.Join(err, ctx.Err())
			}
			if check.Err() != nil {
				s.Logger.Info("PRT child interior diagnostic exceeded its time budget",
					"application", path.app.IApplicationAddress, "epoch", path.epoch.Index, "tournament", child.Address)
			} else if err != nil {
				s.Logger.Error("PRT child interior diagnostic failed", "condition", "prt_machine_interior_check_failed",
					"application", path.app.IApplicationAddress, "epoch", path.epoch.Index, "tournament", child.Address, "error", err)
			}
			return disputePreparation{}, nil
		},
	})
}

// A paused commitment pays the blocks after the rival's deadline from its remaining allowance.
func pausedCommitmentDeadline(rivalDeadline, allowance uint64) (uint64, bool) {
	if allowance > math.MaxUint64-rivalDeadline {
		return 0, false
	}
	return rivalDeadline + allowance, true
}

func childPreparationExpiry(
	head, closes uint64, batch *repository.TournamentEventBatch, final common.Hash, timing leafTiming,
) uint64 {
	var expiry uint64
	if batch.Tournament.Snapshot.AcceptsJoins && canIncludeBefore(head, 1, closes) {
		expiry = closes
	}
	for _, match := range batch.Matches {
		for _, pair := range [][2]common.Hash{{match.CommitmentOne, match.CommitmentTwo}, {match.CommitmentTwo, match.CommitmentOne}} {
			local := commitmentOnPath(batch.Commitments, pair[0])
			if local == nil || local.FinalStateHash != final {
				continue
			}
			if seal := match.LeafSeal; match.Snapshot.Phase == model.MatchPhaseSealed && seal != nil {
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

func (s *delivery) joinDisputeChild(
	ctx context.Context, path disputePath, child *model.Tournament, parent *model.Match, local common.Hash,
	opening disputeOpening, siblings []common.Hash, final common.Hash, closes uint64,
) ([]plannedAction, error) {
	if child.CreationEvent == nil || path.policy.Hash == (common.Hash{}) || child.CreationEvent.BlockNumber > path.policy.Number ||
		!child.Snapshot.AcceptsJoins || !canIncludeBefore(path.head.Number, 1, closes) || !opening.verify(local) {
		return nil, nil
	}
	policyChild, err := s.policyChildJoin(ctx, path, child, parent.IDHash)
	if err != nil {
		return nil, err
	}
	bond := policyChild.BondValue.ToBig()
	if bond.Sign() <= 0 || policyChild.BondValue != child.BondValue {
		return nil, fmt.Errorf("child %s join bond contradicts its policy creation", child.Address)
	}
	data, err := packDisputeMove("joinTournament", final, hashSliceToByteSlice(siblings), opening.left, opening.right)
	if err != nil {
		return nil, err
	}
	return []plannedAction{*s.disputeCall(path, child, parent.IDHash, joinDisputeChild, data, bond, closes)}, nil
}

// A policy view supplies the child generation, parent link and bond. The
// latest view supplies independent eligibility for the same exact payload.
func (s *delivery) policyChildJoin(
	ctx context.Context, path disputePath, child *model.Tournament, parentID common.Hash,
) (*model.Tournament, error) {
	if err := s.verifyDisputeOrigin(ctx, path.policy, path.head); err != nil {
		return nil, fmt.Errorf("verify child join policy ancestry: %w", err)
	}
	if path.policy.Number == path.head.Number && path.policy.Hash == path.head.Hash {
		// The caller already verified the complete path at this exact hash.
		return child, nil
	}
	adapter, err := s.adapterFactory.CreateDaveConsensusAdapter(path.app.IConsensusAddress)
	if err != nil {
		return nil, err
	}
	root, err := s.recentDisputeRoot(ctx, path.app, path.epoch, adapter, path.policy)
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
	return projection, nil
}
