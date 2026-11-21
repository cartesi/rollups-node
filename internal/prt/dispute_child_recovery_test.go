// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

func TestChildPlannerResumesBisectionAfterOpeningConflict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		const block = 110
		head := txsender.BlockRef{Number: block}
		end, wrong, peer := common.HexToHash("0x11"), common.HexToHash("0x12"), common.HexToHash("0x13")
		parentRoot, peerRoot := common.HexToHash("0x21"), common.HexToHash("0x22")
		root := &model.Tournament{Address: common.HexToAddress("0x11")}
		parent := &model.Match{
			IDHash: crypto.Keccak256Hash(parentRoot[:], peerRoot[:]), TournamentAddress: root.Address,
			CommitmentOne: parentRoot, CommitmentTwo: peerRoot,
			Snapshot: model.MatchSnapshot{AsOfBlock: block, Phase: model.MatchPhaseSealed},
		}
		retainedTree := merkle.TreeLeaf(end).Iterated(childDisputeHeight)
		left, right, err := retainedTree.Subtrees.Children()
		require.NoError(t, err)
		retained := repository.ChildOpening{Root: retainedTree.RootHash, Left: left.RootHash, Right: right.RootHash}
		child := &model.Tournament{
			Address: common.HexToAddress("0x12"), Level: 1, Height: childDisputeHeight,
			Kind: model.TournamentKindLeaf, ParentMatchIDHash: &parent.IDHash, ParentTournamentAddress: &root.Address,
			StartInstant: 100, Allowance: 90, ContestedFinalStateOne: &end,
			Snapshot: model.TournamentSnapshot{AsOfBlock: block, Standing: model.TournamentStandingMatchesActive,
				InnerResult: &model.TournamentInnerResult{Disposition: model.InnerTournamentUnsettled}},
		}
		match := &model.Match{
			IDHash: crypto.Keccak256Hash(retained.Root[:], peer[:]), TournamentAddress: child.Address,
			CommitmentOne: retained.Root, CommitmentTwo: peer, Snapshot: model.MatchSnapshot{
				AsOfBlock: block, Phase: model.MatchPhaseBisecting, TimeoutOutcome: model.MatchTimeoutNone,
				Bisection: &model.MatchBisectionSnapshot{Responder: model.CommitmentSideOne, RevealingParent: retained.Root,
					WaitingLeft: wrong, WaitingRight: wrong, CurrentHeight: new(uint64(childDisputeHeight))},
			},
		}
		view := recentTournament{batch: &repository.TournamentEventBatch{Tournament: child, Matches: []*model.Match{match},
			Commitments: []*model.Commitment{
				{Commitment: retained.Root, FinalStateHash: end, Snapshot: model.CommitmentSnapshot{
					ClockRunning: true, ClockDeadline: 160, ClockAllowance: 60}},
				{Commitment: peer, FinalStateHash: wrong, Snapshot: model.CommitmentSnapshot{ClockAllowance: 20}},
			}}}
		app := &model.Application{ID: 1, IApplicationAddress: common.HexToAddress("0x10")}
		path := disputePath{app: app, epoch: &model.Epoch{ApplicationID: app.ID, Index: 2}, head: head}
		openings := &conflictingPlannerOpening{retained: retained}
		replay := &conflictingPlannerReplay{next: plannerReplayTree(wrong, end)}
		worker := &disputeWorker{logger: logger, head: head, ready: make(map[disputeWorkKey]preparedDisputeWork),
			retryDelay: time.Second}
		d := &delivery{Service: &Service{Logger: logger}, childOpenings: openings, disputeReplay: replay, disputeWorker: worker}
		pass := func() []plannedAction {
			t.Helper()
			worker.beginPass()
			pass := &deliveryPass{delivery: d, disputeDeliveries: make(map[disputeWorkKey]disputePreparation)}
			d.disputePass = pass
			defer func() { d.disputePass = nil }()
			if ready := worker.handoff; ready != nil {
				pass.disputeDeliveries[ready.key] = ready.data
				worker.handoff = nil
			}
			calls, err := d.planDisputeChild(t.Context(), path, root, parent, view, disputeOpening{}, parentRoot, nil)
			require.NoError(t, err)
			worker.finishPass(t.Context())
			synctest.Wait()
			worker.receive()
			return calls
		}

		for index, delay := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second} {
			require.Empty(t, pass())
			require.Empty(t, worker.ready, "a different replay root must not be ready")
			require.Equal(t, index+1, replay.attempts)
			require.NotEqual(t, retained.Root, openings.lastStore.Root)
			time.Sleep(delay - time.Millisecond)
			require.Empty(t, pass(), "the bisection remains withheld during the conflict")
			require.Equal(t, index+1, replay.attempts, "a retry must wait for the entire interval")
			time.Sleep(time.Millisecond)
		}
		require.Contains(t, logs.String(), "recalculated_root="+openings.lastStore.Root.Hex())
		require.NotContains(t, logs.String(), "condition=prt_child_opening_confirmed")

		replay.next = plannerReplayTree(end, end)
		require.Empty(t, pass(), "the matching tree must be verified before opening a move")
		require.Equal(t, retained, openings.lastStore)
		require.Empty(t, pass(), "the planner must first prepare the bisection calldata")
		calls := pass()
		require.Len(t, calls, 1)
		require.Equal(t, advanceDisputeMatch, calls[0].Key.Move)
		require.Equal(t, uint64(160), calls[0].Deadline)
		subLeft, subRight, err := left.Subtrees.Children()
		require.NoError(t, err)
		expected, err := packDisputeMove("advanceMatch", itournament.MatchId{
			CommitmentOne: retained.Root, CommitmentTwo: peer,
		}, left.RootHash, right.RootHash, subLeft.RootHash, subRight.RootHash)
		require.NoError(t, err)
		require.Equal(t, expected, calls[0].Data)
		require.Contains(t, logs.String(), "condition=prt_child_opening_confirmed")
	})
}

type conflictingLeafReplay struct {
	conflictingPlannerReplay
	witnessCalls int
}

func (r *conflictingLeafReplay) buildLeafWitness(
	context.Context, *model.Application, *model.Epoch, *model.Tournament, *model.Match, common.Hash,
) ([]byte, error) {
	r.witnessCalls++
	return []byte{0xaa}, nil
}

func TestConflictedSealedLeafRecalculatesAndWithholdsStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		const block = 110
		head := txsender.BlockRef{Number: block}
		end, wrong, peer := common.HexToHash("0x11"), common.HexToHash("0x12"), common.HexToHash("0x13")
		parentRoot, peerRoot := common.HexToHash("0x21"), common.HexToHash("0x22")
		root := &model.Tournament{Address: common.HexToAddress("0x11")}
		parent := &model.Match{
			IDHash: crypto.Keccak256Hash(parentRoot[:], peerRoot[:]), TournamentAddress: root.Address,
			CommitmentOne: parentRoot, CommitmentTwo: peerRoot,
			Snapshot: model.MatchSnapshot{AsOfBlock: block, Phase: model.MatchPhaseSealed},
		}
		retainedTree := merkle.TreeLeaf(end).Iterated(childDisputeHeight)
		left, right, err := retainedTree.Subtrees.Children()
		require.NoError(t, err)
		retained := repository.ChildOpening{Root: retainedTree.RootHash, Left: left.RootHash, Right: right.RootHash}
		child := &model.Tournament{
			Address: common.HexToAddress("0x12"), Level: 1, Height: childDisputeHeight,
			Kind: model.TournamentKindLeaf, ParentMatchIDHash: &parent.IDHash, ParentTournamentAddress: &root.Address,
			StartInstant: 100, Allowance: 90, ContestedFinalStateOne: &end,
			Snapshot: model.TournamentSnapshot{AsOfBlock: block, Standing: model.TournamentStandingMatchesActive,
				InnerResult: &model.TournamentInnerResult{Disposition: model.InnerTournamentUnsettled}},
		}
		agree, one, two := common.HexToHash("0x31"), common.HexToHash("0x32"), common.HexToHash("0x33")
		match := &model.Match{
			IDHash: crypto.Keccak256Hash(retained.Root[:], peer[:]), TournamentAddress: child.Address,
			CommitmentOne: retained.Root, CommitmentTwo: peer, Snapshot: model.MatchSnapshot{
				AsOfBlock: block, Phase: model.MatchPhaseSealed, TimeoutOutcome: model.MatchTimeoutNone,
				Sealed: &model.MatchSealedSnapshot{AgreeState: agree, FinalStateOne: one, FinalStateTwo: two},
			},
			LeafSeal: &model.LeafMatchSeal{AgreeState: agree, FinalStateOne: one, FinalStateTwo: two,
				DeadlineOne: 160, DeadlineTwo: 170, EliminableAt: 170, BlockNumber: 105},
		}
		view := recentTournament{batch: &repository.TournamentEventBatch{Tournament: child, Matches: []*model.Match{match},
			Commitments: []*model.Commitment{
				{Commitment: retained.Root, FinalStateHash: end, Snapshot: model.CommitmentSnapshot{
					ClockRunning: true, ClockDeadline: 160, ClockAllowance: 60}},
				{Commitment: peer, FinalStateHash: wrong, Snapshot: model.CommitmentSnapshot{
					ClockRunning: true, ClockDeadline: 170, ClockAllowance: 60}},
			}}}
		app := &model.Application{ID: 1, IApplicationAddress: common.HexToAddress("0x10")}
		path := disputePath{app: app, epoch: &model.Epoch{ApplicationID: app.ID, Index: 2}, head: head}
		openings := &conflictingPlannerOpening{retained: retained}
		replay := &conflictingLeafReplay{conflictingPlannerReplay: conflictingPlannerReplay{next: plannerReplayTree(wrong, end)}}
		worker := &disputeWorker{logger: logger, head: head, ready: make(map[disputeWorkKey]preparedDisputeWork),
			retryDelay: time.Second}
		d := &delivery{Service: &Service{Logger: logger}, childOpenings: openings, disputeReplay: replay, disputeWorker: worker}
		pass := func() []plannedAction {
			t.Helper()
			worker.beginPass()
			calls, err := d.planDisputeChild(t.Context(), path, root, parent, view, disputeOpening{}, parentRoot, nil)
			require.NoError(t, err)
			worker.finishPass(t.Context())
			synctest.Wait()
			worker.receive()
			return calls
		}

		for i, delay := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
			require.Empty(t, pass(), "no move while the child opening conflicts")
			require.Equal(t, i+1, replay.attempts, "the running process must calculate again during the conflict")
			time.Sleep(delay - time.Millisecond)
			require.Empty(t, pass())
			require.Equal(t, i+1, replay.attempts, "a retry must wait for the entire interval")
			require.Zero(t, replay.witnessCalls, "the leaf proof is withheld during the conflict")
			time.Sleep(time.Millisecond)
		}
		replay.next = plannerReplayTree(end, end)
		require.Empty(t, pass(), "the matching replay must confirm the opening before releasing a move")
		require.Equal(t, 4, replay.attempts)
		require.Equal(t, retained, openings.lastStore)
		require.Empty(t, pass(), "the planner must first prepare the leaf proof")
		calls := pass()
		require.Equal(t, 1, replay.witnessCalls)
		require.Len(t, calls, 1)
		require.Equal(t, proveDisputeLeaf, calls[0].Key.Move)
		require.EqualValues(t, 160, calls[0].Deadline)
		expected, err := packDisputeMove("winLeafMatch", itournament.MatchId{
			CommitmentOne: retained.Root, CommitmentTwo: peer,
		}, retained.Left, retained.Right, []byte{0xaa})
		require.NoError(t, err)
		require.Equal(t, expected, calls[0].Data)
		require.Contains(t, logs.String(), "condition=prt_child_opening_confirmed")
	})
}

type conflictingPlannerReplay struct {
	disputeReplaySource
	next     *childDisputeTree
	attempts int
}

func (r *conflictingPlannerReplay) buildChildTree(
	context.Context, *model.Application, *model.Epoch, *model.Tournament, common.Hash,
) (*childDisputeTree, error) {
	r.attempts++
	return r.next, nil
}

func (*conflictingPlannerReplay) checkChildInterior(
	context.Context, *model.Application, *model.Epoch, *model.Tournament, *childDisputeTree,
) error {
	return nil
}

type conflictingPlannerOpening struct {
	repository.DisputeComputationRepository
	retained  repository.ChildOpening
	lastStore repository.ChildOpening
}

func (s *conflictingPlannerOpening) GetChildOpening(context.Context, repository.ChildOpeningKey) (*repository.ChildOpening, error) {
	return &s.retained, repository.ErrChildOpeningConflict
}

func (s *conflictingPlannerOpening) StoreChildOpening(
	_ context.Context, _ repository.ChildOpeningKey, opening repository.ChildOpening,
) error {
	s.lastStore = opening
	return repository.ErrChildOpeningConflict
}

func plannerReplayTree(first, last common.Hash) *childDisputeTree {
	return &childDisputeTree{periods: disputeHashRuns{
		{hash: model.RepeatedStateHashRoot(first, disputePeriodHeight), end: disputePeriodsPerChild - 1},
		{hash: model.RepeatedStateHashRoot(last, disputePeriodHeight), end: disputePeriodsPerChild},
	}, open: func(_ context.Context, period uint64) (disputeHashRuns, error) {
		root := first
		if period == disputePeriodsPerChild-1 {
			root = last
		}
		return disputeHashRuns{{hash: root, end: 1 << disputePeriodHeight}}, nil
	}}
}
