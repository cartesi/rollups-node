// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type disputePath struct {
	app         *model.Application
	epoch       *model.Epoch
	head        txsender.BlockRef
	policy      txsender.BlockRef
	generation  common.Hash
	parentMatch common.Hash
	foreclosed  bool
	layout      model.PRTLayout
	// Check each tournament with matchesStoredTournament before indexing assessment.Evidence.Rows by its level.
	assessment  deploymentSnapshot
	witnessScan *leafWitnessScan
}

// FAILED keeps the checked work of an existing obligation eligible for defense.
func applicationAllowsDisputeWork(app *model.Application) bool {
	return app != nil && app.Enabled &&
		app.Status != model.ApplicationStatus_Corrupted && app.Status != model.ApplicationStatus_Diverged
}

var errDisputeReadLimit = fmt.Errorf("dispute read time limit reached: %w", context.Canceled)

func (s *delivery) disputeReadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.disputeReadTimeout <= 0 {
		return context.WithCancel(ctx)
	}
	// The planner owns this cutoff. Cancel the request so the transport
	// does not report it as the provider's request timeout.
	path, cancel := context.WithCancelCause(ctx)
	timer := time.AfterFunc(s.disputeReadTimeout, func() { cancel(errDisputeReadLimit) })
	return path, func() {
		timer.Stop()
		cancel(nil)
	}
}

// stoppedByContext reports whether a read stopped because its context ended: err contains
// a cancellation or a deadline, and each other cause is a wait. A plain wait is the
// answer of the read, also when the read limit ends the context after that answer.
func stoppedByContext(err error) bool {
	return (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) &&
		txsender.WaitOnly(err, context.Canceled, context.DeadlineExceeded)
}

func disputeReadError(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) && errors.Is(context.Cause(ctx), errDisputeReadLimit) {
		return fmt.Errorf("%w: %v", context.DeadlineExceeded, err)
	}
	return err
}

// A new live seal can precede its local row. Ordinary defense still waits.
type disputeSealUnobserved struct{}

func (*disputeSealUnobserved) Error() string { return errProtocolWait.Error() }
func (*disputeSealUnobserved) Unwrap() error { return errProtocolWait }

func disputeSealAwaitsObservation(epoch *model.Epoch, appID int64, sealedIndex uint64) bool {
	if epoch == nil {
		return true
	}
	if epoch.ApplicationID != appID {
		return false
	}
	// The reader creates the open successor before it can observe that
	// successor's seal. Its bounds can still reflect a partial input scan.
	return epoch.Index < sealedIndex ||
		epoch.Index == sealedIndex && epoch.Status == model.EpochStatus_Open && epoch.TournamentAddress == nil
}

func (s *delivery) disputeCalls(
	ctx context.Context, app *model.Application, head, policy txsender.BlockRef, expected *actionID,
) (_ []plannedAction, err error) {
	defer func() {
		if !errors.Is(err, txsender.ErrStale) || txsender.HardFailure(err) {
			return
		}
		headErr := s.checkDisputeActionHead(ctx, head)
		if txsender.PassInvalid(headErr) || ctx.Err() != nil {
			err = errors.Join(err, headErr, ctx.Err())
			return
		}
		// A changed policy or origin block only invalidates this path.
		err = errors.Join(fmt.Errorf("%w: %v", txsender.ErrInconclusive, err), headErr)
	}()
	if !applicationAllowsDisputeWork(app) {
		return nil, errDisputeInactive
	}
	ctx = withLiveBlock(ctx, head.Number, head.Hash)
	rootCtx, cancel := s.disputeReadContext(ctx)
	defer func() {
		err = disputeReadError(rootCtx, err)
		cancel()
	}()
	consensus, err := s.adapterFactory.CreateDaveConsensusAdapter(app.IConsensusAddress)
	if err != nil {
		return nil, err
	}
	sealed, err := consensus.GetCurrentSealedEpoch(pinnedCallOpts(rootCtx, head.Number))
	if err != nil {
		return nil, err
	}
	sentryInventoryOf(ctx).rememberSeal(app.IConsensusAddress, head, sealed)
	if expected != nil && sealed.EpochNumber != expected.Epoch {
		if sealed.EpochNumber < expected.Epoch {
			return nil, txsender.ErrInconclusive
		}
		return nil, errDisputeInactive
	}
	// The factory and the budget rows come from the assessment that the completion read was checked against.
	view, assessment, err := s.readDeploymentCompletion(rootCtx, app, sealed.EpochNumber,
		s.repository.GetDeploymentCompletionState)
	if err != nil {
		return nil, err
	}
	completion := view.Completion
	current, epoch := completion.Application, completion.Epoch
	if sentryInventoryOf(ctx) != nil && expected == nil && disputeSealAwaitsObservation(epoch, app.ID, sealed.EpochNumber) {
		return nil, &disputeSealUnobserved{}
	}
	if epoch == nil || epoch.TournamentAddress == nil || epoch.Index != sealed.EpochNumber || epoch.ApplicationID != app.ID ||
		*epoch.TournamentAddress != sealed.Tournament || epoch.InputIndexLowerBound != sealed.InputIndexLowerBound ||
		epoch.InputIndexUpperBound != sealed.InputIndexUpperBound {
		return nil, errProtocolWait
	}
	if !applicationAllowsDisputeWork(current) {
		return nil, errDisputeInactive
	}
	if current.Status != model.ApplicationStatus_Failed {
		allowed, err := completion.AllowsRootJoin()
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, errProtocolWait
		}
	}
	foreclosed, err := s.validateDeployedApplication(rootCtx, current, head, assessment.snapshot.Evidence.Factory, true)
	if err != nil {
		return nil, err
	}
	retirementPolicy := policy
	if expected != nil {
		// An action that is already under consideration needs its fresh view.
		retirementPolicy = txsender.BlockRef{}
	}
	recent, err := s.recentDisputeRoot(rootCtx, current, epoch, consensus, head, retirementPolicy)
	if err == errDisputeInactive {
		return nil, nil
	}
	if err != nil {
		scope := actionID{ApplicationID: current.ID, Application: current.IApplicationAddress, Epoch: epoch.Index,
			Kind: defendDispute, Target: *epoch.TournamentAddress}
		return nil, &disputeEvidenceError{scope: scope, cause: disputeReadError(rootCtx, err), includesChildren: true}
	}
	root := recent.batch.Tournament
	layout, err := current.PRTLayout()
	if err != nil {
		return nil, err
	}
	witnessScan, _ := ctx.Value(leafWitnessScanContext{}).(*leafWitnessScan)
	p := disputePath{app: current, epoch: epoch, head: head, policy: policy, generation: recent.generation,
		foreclosed: foreclosed, layout: layout, assessment: assessment.snapshot, witnessScan: witnessScan}
	var local common.Hash
	var opening disputeOpening
	if epoch.Commitment != nil && epoch.MachineHash != nil && uint64(len(epoch.CommitmentProof)) == layout.RootHeight() {
		local = *epoch.Commitment
		present := commitmentOnPath(recent.batch.Commitments, local)
		if present != nil && present.FinalStateHash == *epoch.MachineHash {
			left, right, err := merkle.RootChildrenFromProof(*epoch.MachineHash, epoch.CommitmentProof, (uint64(1)<<layout.RootHeight())-1)
			if err != nil {
				return nil, err
			}
			opening = disputeOpening{left, right}
			if !opening.verify(local) {
				return nil, fmt.Errorf("root %s has an inconsistent local final-state proof", root.Address)
			}
		} else {
			local = common.Hash{}
		}
	}
	if !matchesStoredTournament(p.assessment, layout, uint64(RootLevel), root) {
		open := s.rootDescriptorObligations(rootCtx, p, recent, local)
		s.warnDescriptorMismatch(current, epoch.Index, head, root.Address, p.assessment, layout,
			root.Level, root.Log2Step, root.Height, root.Kind, defendDispute, open)
		return nil, errProtocolWait
	}
	if expected != nil && (expected.Target != root.Address ||
		expected.Move == returnDisputeChild || expected.Move == eliminateDisputeChild) {
		return s.planDisputeChildren(ctx, p, recent, opening, local, expected, nil)
	}
	tree := &rootDisputeTree{epoch: epoch, rows: s.disputeRows, layout: layout,
		open: func(ctx context.Context, index, bundle uint64) (*merkle.Tree, error) {
			return s.disputeReplay.openSampleEntry(ctx, current, epoch, index, bundle)
		}}
	calls, err := s.planDisputeMatches(rootCtx, p, recent.batch, tree, opening, local, expected)
	if expected == nil && err == nil {
		s.cancelSupersededPreparation(p.app.ID, root.Address)
	}
	if expected != nil {
		return calls, err
	}
	// planDisputeChildren gives each child its own read budget.
	childCalls, childErr := s.planDisputeChildren(ctx, p, recent, opening, local, expected, nil)
	return append(calls, childCalls...), errors.Join(err, childErr)
}

func commitmentOnPath(commitments []*model.Commitment, hash common.Hash) *model.Commitment {
	for _, commitment := range commitments {
		if commitment.Commitment == hash {
			return commitment
		}
	}
	return nil
}

func disputeStanding(commitment *model.Commitment) CommitmentStanding {
	return CommitmentStanding{Joined: true, FinalState: commitment.FinalStateHash, Claimer: commitment.Snapshot.Claimer,
		ClockRunning: commitment.Snapshot.ClockRunning, ClockDeadline: commitment.Snapshot.ClockDeadline,
		ClockAllowance: commitment.Snapshot.ClockAllowance}
}

func (s *delivery) planDisputeMatches(
	ctx context.Context, path disputePath, batch *repository.TournamentEventBatch, tree disputeTree,
	opening disputeOpening, local common.Hash, expected *actionID,
) ([]plannedAction, error) {
	if expected != nil && expected.Identity != (common.Hash{}) && expected.Generation != path.generation {
		return nil, errDisputeInactive
	}
	heldMove := waitForDisputeMove
	if expected != nil {
		heldMove = expected.Move
	}
	var calls []plannedAction
	var errs []error
	found := false
	participants := make(map[common.Hash]*model.Commitment, len(batch.Commitments))
	for _, commitment := range batch.Commitments {
		participants[commitment.Commitment] = commitment
	}
	for _, match := range batch.Matches {
		if expected != nil && match.IDHash != expected.Match {
			continue
		}
		if match.Snapshot.Phase == model.MatchPhaseUninitialized {
			continue
		}
		found = true
		one, two := participants[match.CommitmentOne], participants[match.CommitmentTwo]
		if one == nil || two == nil {
			errs = append(errs, fmt.Errorf("%w: match %s has no complete participants", txsender.ErrInconclusive, match.IDHash))
			continue
		}
		if path.foreclosed && (batch.Tournament.Kind != model.TournamentKindNonLeaf || match.Snapshot.Phase != model.MatchPhaseSealed) {
			s.warnForeclosedDisputeMatch(path, batch.Tournament, match, one.Snapshot, two.Snapshot, nil)
		}
		call, err := s.disputeMatchCall(ctx, path, batch.Tournament, match, tree, opening, local,
			disputeStanding(one), disputeStanding(two), heldMove)
		if err != nil {
			errs = append(errs, err)
		}
		if call != nil {
			if expected == nil || call.Key == *expected {
				calls = append(calls, *call)
			} else if expected.Identity != (common.Hash{}) && err == nil {
				return nil, errProtocolWait
			}
		}
	}
	if expected != nil && expected.Identity != (common.Hash{}) && !found {
		return nil, errDisputeInactive
	}
	return calls, errors.Join(errs...)
}

func (s *delivery) disputeMatchCall(
	ctx context.Context, path disputePath, tournament *model.Tournament, match *model.Match, tree disputeTree,
	opening disputeOpening, local common.Hash, one, two CommitmentStanding, heldMove disputeMove,
) (*plannedAction, error) {
	id, err := disputeMatchID(match)
	if err != nil {
		return nil, err
	}
	timing := s.disputeBudget.leafTiming(false)
	decision, err := planDisputeAction(path.head.Number, tournament.Kind, match, local, one, two, timing)
	if err != nil {
		return nil, err
	}
	var witness []byte
	if tournament.Kind == model.TournamentKindLeaf && match.Snapshot.Phase == model.MatchPhaseSealed {
		switch {
		case local == (common.Hash{}):
			if path.witnessScan != nil && s.disputeWorker.hasLeafWitness(path.app.ID, tournament.Address) {
				path.witnessScan.incomplete = true
			}
		case matchSide(match, local) != "":
			key, err := disputeMoveKey(path, tournament, match, local, proveDisputeLeaf)
			if err != nil {
				return nil, err
			}
			path.witnessScan.record(key)
			seal := match.LeafSeal // planDisputeAction checked the seal and both clocks.
			if ready, found := s.disputeWorker.witnesses[key]; found &&
				canIncludeBefore(path.head.Number, 1, ready.expiresAt) {
				witness = ready.data
				timing = s.disputeBudget.leafTiming(true)
				decision, err = planDisputeAction(path.head.Number, tournament.Kind, match, local, one, two, timing)
				if err != nil {
					return nil, err
				}
			} else if decision.awaitProof {
				free := path.assessment.Evidence.Rows[tournament.Level].ResponseBudget
				err := s.disputeWorker.offer(disputeWorkRequest{
					key: key, freeUntil: disputeFreeBudgetEnd(seal.BlockNumber, free),
					expiresAt:  min(seal.DeadlineOne, seal.DeadlineTwo),
					sendBlocks: s.disputeBudget.leafTiming(true).proofBlocks,
					witness:    true,
					prepare: func(ctx context.Context) (disputePreparation, error) {
						data, err := s.disputeReplay.buildLeafWitness(ctx, path.app, path.epoch, tournament, match, local)
						return disputePreparation{data: data}, err
					}})
				if err != nil {
					return nil, err
				}
			}
		}
	}
	if side := matchSide(match, local); side != "" {
		s.rememberDisputeClock(path, tournament, match, side, one, two)
		s.recordDisputeReservation(path, tournament, match, side, decision, timing)
	}
	var data []byte
	switch decision.move { //nolint:exhaustive // This prepares match actions only.
	case waitForDisputeMove:
		if decision.budgetMissed && s.planningWarningDue(actionID{
			ApplicationID: path.app.ID, Epoch: path.epoch.Index, Target: tournament.Address, Match: match.IDHash, Kind: defendDispute,
		}) {
			s.Logger.Warn("PRT dispute work may miss its clock", "condition", "prt_dispute_budget_missed",
				"application", path.app.IApplicationAddress, "epoch", path.epoch.Index, "tournament", tournament.Address,
				"match", match.IDHash, "block", path.head.Number, "exclusive_expiry", decision.expiresAt)
		}
		if heldMove == proveDisputeLeaf && (decision.awaitProof || decision.reserveSigner) {
			// The posted proof can still land even if preparing a new proof would take too long.
			seal := match.LeafSeal
			if canIncludeBefore(path.head.Number, 1, min(seal.DeadlineOne, seal.DeadlineTwo)) {
				return nil, txsender.ErrInconclusive
			}
		}
		return nil, nil
	case advanceDisputeMatch, sealDisputeLeaf, sealDisputeInner:
		if tree == nil {
			break
		}
		running := one
		if matchSide(match, local) == model.CommitmentSideTwo {
			running = two
		}
		// The contract returns the undiscounted allowance of the running clock.
		due := running.ClockDeadline - min(running.ClockDeadline, running.ClockAllowance)
		data, err = s.prepareDisputeMove(ctx, path, tournament, match, local, decision.move, decision.expiresAt, due, tree)
	case eliminateTimedOutMatch:
		data, err = packDisputeMove("eliminateMatchByTimeout", id)
	case winDisputeByTimeout:
		data, err = packDisputeMove("winMatchByTimeout", id, opening.left, opening.right)
	case proveDisputeLeaf:
		data, err = packDisputeMove("winLeafMatch", id, opening.left, opening.right, witness)
	default:
		return nil, fmt.Errorf("unsupported match move %d", decision.move)
	}
	// Missing local bytes do not prove that a posted move became stale.
	if err == nil && data == nil && decision.move == heldMove {
		return nil, errDisputeDataUnavailable
	}
	if err != nil || data == nil {
		return nil, err
	}
	call := s.disputeCall(path, tournament, match.IDHash, decision.move, data, new(big.Int), decision.expiresAt)
	if decision.move == winDisputeByTimeout && tournament.Kind == model.TournamentKindLeaf {
		scope := disputeReservationScope(call.Key)
		if reservation, ok := s.disputeReservations[scope]; ok {
			reservation.timeout = call.Key
			s.disputeReservations[scope] = reservation
		}
	}
	return call, nil
}

// prepareDisputeMove builds the calldata of a move from stored rows. A root tree reads its stored
// samples, and a later preparation replays a missing sample on the replay slot. A child tree reads its
// published collection.
func (s *delivery) prepareDisputeMove(
	ctx context.Context, path disputePath, tournament *model.Tournament, match *model.Match, local common.Hash,
	move disputeMove, expires, due uint64, tree disputeTree,
) ([]byte, error) {
	key, err := disputeMoveKey(path, tournament, match, local, move)
	if err != nil {
		return nil, err
	}
	free := path.assessment.Evidence.Rows[tournament.Level].ResponseBudget
	request := disputeWorkRequest{
		key: key, freeUntil: disputeFreeBudgetEnd(due, free), expiresAt: expires,
		sendBlocks: s.disputeBudget.leafTiming(true).proofBlocks,
		handoff:    true,
	}
	switch source := tree.(type) {
	case *rootDisputeTree:
		return s.prepareStoredRootMove(request, path, source, match, tournament, local, move)
	case *publishedChildTree:
		return s.preparePublishedTreeMove(ctx, request, source, match, tournament, local, move)
	default:
		return nil, fmt.Errorf("unsupported dispute tree %T", tree)
	}
}

func disputeMoveKey(
	path disputePath, tournament *model.Tournament, match *model.Match, local common.Hash, move disputeMove,
) (disputeWorkKey, error) {
	raw, err := json.Marshal(struct {
		Bisection *model.MatchBisectionSnapshot
		Sealed    *model.MatchSealedSnapshot
		Move      disputeMove
	}{match.Snapshot.Bisection, match.Snapshot.Sealed, move})
	if err != nil {
		return disputeWorkKey{}, err
	}
	return disputeWorkKey{application: path.app.ID, address: path.app.IApplicationAddress, epoch: path.epoch.Index,
		tournament: tournament.Address, match: match.IDHash, parentMatch: path.parentMatch,
		facts: crypto.Keccak256Hash(path.generation[:], local[:], match.IDHash[:], raw)}, nil
}

func disputeFreeBudgetEnd(due, free uint64) uint64 {
	if free == 0 {
		return 0
	}
	return due + min(free, math.MaxUint64-due)
}

func (s *delivery) disputeCall(
	path disputePath, tournament *model.Tournament, match common.Hash, move disputeMove, data []byte, value *big.Int, deadline uint64,
) *plannedAction {
	call := s.call(path.app, path.epoch.Index, defendDispute, tournament.Address, data, value, deadline)
	call.Key.Match, call.Key.Move, call.Key.Generation = match, move, path.generation
	call.disputeDepth = tournament.Level
	call.EstimateWithZeroFees = move == joinDisputeChild
	call.Logger = call.Logger.With("tournament", tournament.Address, "match", match, "move", move)
	return &call
}

type recentDisputeRootKey struct {
	application int64
	epoch       uint64
	root        common.Address
	head        txsender.BlockRef
}

// Reuse a complete immutable RPC view when estimation and recheck stay at the
// same canonical hash. Hold no previous-head authorization between passes.
func (s *delivery) recentDisputeRoot(
	ctx context.Context, app *model.Application, epoch *model.Epoch, consensus DaveConsensusAdapter,
	head, retirementPolicy txsender.BlockRef,
) (recentTournament, error) {
	key := recentDisputeRootKey{application: app.ID, epoch: epoch.Index, root: *epoch.TournamentAddress, head: head}
	if view, ok := s.recentDisputeRoots[key]; ok {
		return view, nil
	}
	view, err := s.readRecentRoot(ctx, app, epoch, consensus, head, retirementPolicy)
	if err == nil && s.recentDisputeRoots != nil {
		s.recentDisputeRoots[key] = view
	}
	return view, err
}
