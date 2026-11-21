// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

// timeoutDefense has one root match of the local commitment at the fixture
// head. The rival must respond and its clock ran out, so the local commitment
// can win the match by timeout. That claim is an existing dispute obligation.
type timeoutDefense struct {
	*deliveryFixture
	logs *bytes.Buffer
	root common.Address
	// data is the winMatchByTimeout call, packed with the tournament ABI.
	data []byte
	// deadline is the block at which the local clock also runs out.
	deadline uint64
}

func newTimeoutDefense(t *testing.T) *timeoutDefense {
	t.Helper()
	const rivalDeadline, localAllowance = 105, 20
	f := newDeliveryFixture(t)
	logs := new(bytes.Buffer)
	f.d.Logger = slog.New(slog.NewTextHandler(logs, nil))
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger, ready: make(map[disputeWorkKey]preparedDisputeWork)}
	admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)

	// Each leaf of the local root tree is the final state of the epoch.
	tree := merkle.TreeLeaf(*f.epoch.MachineHash).Iterated(model.Log2EpochComputationHashLeafCount)
	proof, err := tree.ProveLast()
	require.NoError(t, err)
	f.epoch.Commitment, f.epoch.CommitmentProof = &tree.RootHash, proof.Siblings
	left, right, err := tree.Subtrees.Children()
	require.NoError(t, err)
	view := resultTestSnapshot(f.epoch, false)
	view.stage.IsFinished = false
	f.snapshot(view)

	head := f.block.Number
	require.Greater(t, head, uint64(rivalDeadline), "the rival clock ran out before the head")
	local, rival := tree.RootHash, common.HexToHash("0x42")
	root := &model.Tournament{
		Address: *f.epoch.TournamentAddress, ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		MaxLevel: model.TournamentLevelCount, Kind: model.TournamentKindNonLeaf, Height: model.Log2EpochComputationHashLeafCount,
		Log2Step: model.Log2RootTournamentStride, StartInstant: f.epoch.LastBlock,
	}
	match := &model.Match{IDHash: crypto.Keccak256Hash(local[:], rival[:]), TournamentAddress: root.Address,
		CommitmentOne: local, CommitmentTwo: rival,
		Snapshot: model.MatchSnapshot{AsOfBlock: head, Phase: model.MatchPhaseBisecting,
			Bisection:      &model.MatchBisectionSnapshot{Responder: model.CommitmentSideTwo},
			TimeoutOutcome: model.MatchTimeoutOneWins, DeferredCharge: head - rivalDeadline}}
	commitments := []*model.Commitment{
		{Commitment: local, FinalStateHash: *f.epoch.MachineHash,
			Snapshot: model.CommitmentSnapshot{ClockAllowance: localAllowance}},
		{Commitment: rival, Snapshot: model.CommitmentSnapshot{ClockRunning: true, ClockDeadline: rivalDeadline}},
	}
	f.d.recentDisputeRoots = map[recentDisputeRootKey]recentTournament{
		{application: f.app.ID, epoch: f.epoch.Index, root: root.Address, head: f.block}: {
			generation: common.HexToHash("0x51"),
			batch:      &repository.TournamentEventBatch{Tournament: root, Matches: []*model.Match{match}, Commitments: commitments},
		},
	}

	contract, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	data, err := contract.Pack("winMatchByTimeout", itournament.MatchId{CommitmentOne: local, CommitmentTwo: rival},
		left.RootHash, right.RootHash)
	require.NoError(t, err)
	return &timeoutDefense{deliveryFixture: f, logs: logs, root: root.Address, data: data,
		deadline: rivalDeadline + localAllowance}
}

func (f *timeoutDefense) requireTimeoutClaim(t *testing.T, calls []plannedAction) {
	t.Helper()
	require.Len(t, calls, 1)
	require.Equal(t, defendDispute, calls[0].Key.Kind)
	require.Equal(t, winDisputeByTimeout, calls[0].Key.Move)
	require.Equal(t, f.root, calls[0].To)
	require.Equal(t, f.data, calls[0].Data)
	require.Equal(t, f.deadline, calls[0].Deadline)
}

// OPS-3a: after a foreclosure the node continues each action of an existing
// obligation, here a timeout claim of its joined commitment. OPS-3 and OPS-3a:
// it makes no new root join, stage or accept. These new actions share one link
// check, which must stop at the same foreclosure view.
func TestDisputeTimeoutClaimContinuesAfterForeclosureWhileNewWorkStops(t *testing.T) {
	t.Parallel()
	for _, foreclosed := range []bool{false, true} {
		t.Run(map[bool]string{false: "open application", true: foreclosedApplicationName}[foreclosed], func(t *testing.T) {
			t.Parallel()
			f := newTimeoutDefense(t)
			f.backend.foreclosure = foreclosed

			calls, err := f.d.disputeCalls(t.Context(), f.app, f.block, f.block, nil)
			require.NoError(t, err)
			f.requireTimeoutClaim(t, calls)

			newWork := f.d.validateApplicationLinks(t.Context(), f.app, f.block)
			if foreclosed {
				require.ErrorIs(t, newWork, errProtocolWait)
				require.Contains(t, f.logs.String(), "condition=prt_foreclosed_live_match",
					"the defense saw the foreclosure")
			} else {
				require.NoError(t, newWork)
				require.NotContains(t, f.logs.String(), "prt_foreclosed_live_match")
			}
		})
	}
}
