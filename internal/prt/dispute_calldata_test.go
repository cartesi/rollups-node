// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"io"
	"log/slog"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

type smallDisputeTree struct{ *merkle.Tree }

func (t smallDisputeTree) subtree(_ context.Context, start, height uint64) (common.Hash, error) {
	node := t.Tree
	for uint64(node.Height) > height {
		left, right, err := node.Subtrees.Children()
		if err != nil {
			return common.Hash{}, err
		}
		node = left
		if start&(1<<left.Height) != 0 {
			node = right
		}
	}
	return node.RootHash, nil
}

func (t smallDisputeTree) proof(_ context.Context, position uint64) (*merkle.Proof, error) {
	return t.ProveLeaf(new(big.Int).SetUint64(position))
}

func TestPrepareDisputeAdvanceOpensFirstDivergentBranch(t *testing.T) {
	a, b := merkle.TreeLeaf(common.HexToHash("0xaa")), merkle.TreeLeaf(common.HexToHash("0xbb"))
	c, d := merkle.TreeLeaf(common.HexToHash("0xcc")), merkle.TreeLeaf(common.HexToHash("0xdd"))
	revealing := a.Join(b).Join(c.Join(d))
	commitment := revealing
	match := &model.Match{CommitmentOne: commitment.RootHash, CommitmentTwo: common.HexToHash("0x55")}
	match.IDHash = crypto.Keccak256Hash(match.CommitmentOne[:], match.CommitmentTwo[:])
	left, right, err := revealing.Subtrees.Children()
	require.NoError(t, err)
	match.Snapshot = model.MatchSnapshot{Phase: model.MatchPhaseBisecting,
		Bisection: &model.MatchBisectionSnapshot{Responder: model.CommitmentSideOne,
			CurrentHeight: new(uint64(2)), RevealingParent: revealing.RootHash,
			WaitingLeft: left.RootHash, WaitingRight: common.HexToHash("0x99")}}
	tree := smallDisputeTree{commitment}
	tournament := &model.Tournament{Height: 2}
	data, err := prepareDisputeBisection(t.Context(), tree, tournament, match, commitment.RootHash, advanceDisputeMatch)
	require.NoError(t, err)
	abi, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	method, err := abi.MethodById(data[:4])
	require.NoError(t, err)
	require.Equal(t, "advanceMatch", method.Name)
	args, err := method.Inputs.Unpack(data[4:])
	require.NoError(t, err)
	require.Equal(t, [32]byte(left.RootHash), args[1])
	require.Equal(t, [32]byte(right.RootHash), args[2])
	require.Equal(t, [32]byte(c.RootHash), args[3])
	require.Equal(t, [32]byte(d.RootHash), args[4])

	match.Snapshot.Bisection.RevealingParent = right.RootHash
	_, err = prepareDisputeBisection(t.Context(), tree, tournament, match, commitment.RootHash, advanceDisputeMatch)
	require.ErrorContains(t, err, "dispute opening")
}

func TestPrepareDisputeSealCarriesVerifiedPredecessor(t *testing.T) {
	a, b := merkle.TreeLeaf(common.HexToHash("0xaa")), merkle.TreeLeaf(common.HexToHash("0xbb"))
	revealing := a.Join(b)
	commitment := revealing.Iterated(1)
	match := &model.Match{CommitmentOne: common.HexToHash("0x55"), CommitmentTwo: commitment.RootHash}
	match.IDHash = crypto.Keccak256Hash(match.CommitmentOne[:], match.CommitmentTwo[:])
	match.Snapshot = model.MatchSnapshot{Phase: model.MatchPhaseReadyToSeal,
		Bisection: &model.MatchBisectionSnapshot{Responder: model.CommitmentSideTwo,
			RevealingParent: revealing.RootHash, WaitingLeft: a.RootHash, WaitingRight: common.HexToHash("0x99")}}
	tree := smallDisputeTree{commitment}
	tournament := &model.Tournament{Height: 2}
	data, err := prepareDisputeBisection(t.Context(), tree, tournament, match, commitment.RootHash, sealDisputeLeaf)
	require.NoError(t, err)
	abi, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	method, err := abi.MethodById(data[:4])
	require.NoError(t, err)
	require.Equal(t, "sealLeafMatch", method.Name)
	args, err := method.Inputs.Unpack(data[4:])
	require.NoError(t, err)
	require.Equal(t, [32]byte(a.RootHash), args[3])
	require.Equal(t, [][32]byte{b.RootHash, revealing.RootHash}, args[4])

	match.Snapshot.Bisection.WaitingRight = b.RootHash
	_, err = prepareDisputeBisection(t.Context(), tree, tournament, match, commitment.RootHash, sealDisputeLeaf)
	require.ErrorContains(t, err, "no divergent branch")
}

func TestDisputeMoveRoutesReplayWithoutWaitingForStoredWorker(t *testing.T) {
	app := &model.Application{ID: 1}
	epoch := &model.Epoch{Index: 1, MachineHash: new(common.HexToHash("0x31")), InputIndexUpperBound: 1}
	root := &rootDisputeTree{epoch: epoch}
	leaf := &childDisputeTree{}
	for _, test := range []struct {
		name       string
		tree       disputeTree
		move       disputeMove
		position   uint64
		height     *uint64
		wantReplay bool
	}{
		{name: "root seal over input", tree: root, move: sealDisputeInner, wantReplay: true},
		{name: "root seal at first padded leaf", tree: root, move: sealDisputeInner,
			position: model.InputHashCollectionCapacity << model.Log2StateHashesPerEntry},
		{name: "root bisection opens below entries", tree: root, move: advanceDisputeMatch,
			height: new(uint64(model.Log2StateHashesPerEntry + 1)), wantReplay: true},
		{name: "root bisection opens whole entries", tree: root, move: advanceDisputeMatch,
			height: new(uint64(model.Log2StateHashesPerEntry + 2))},
		{name: "child seal", tree: leaf, move: sealDisputeLeaf, wantReplay: true},
		{name: "child bisection opens whole periods", tree: leaf, move: advanceDisputeMatch, height: new(disputePeriodHeight + 2)},
	} {
		t.Run(test.name, func(t *testing.T) {
			position, err := model.Uint256FromBig(new(big.Int).SetUint64(test.position))
			require.NoError(t, err)
			match := &model.Match{Snapshot: model.MatchSnapshot{
				Bisection: &model.MatchBisectionSnapshot{CurrentHeight: test.height, SegmentStartPosition: position},
			}}
			tournament := &model.Tournament{Height: model.Log2EpochComputationHashLeafCount}
			path := disputePath{app: app, epoch: epoch}
			unrelated := &activeDisputeWork{
				request: disputeWorkRequest{key: disputeWorkKey{application: 2}},
				cancel:  func() { t.Fatal("an untimed offer canceled the stored job") },
			}
			d := delivery{
				disputeWorker: &disputeWorker{},
				storedDisputeWorker: &disputeWorker{
					logger: slog.New(slog.NewTextHandler(io.Discard, nil)), active: unrelated,
				},
			}
			data, err := d.prepareDisputeMove(path, tournament, match, common.Hash{}, test.move, 100, 0, test.tree)
			require.NoError(t, err)
			require.Empty(t, data)
			require.Same(t, unrelated, d.storedDisputeWorker.active)
			if test.wantReplay {
				require.Nil(t, d.storedDisputeWorker.best)
				require.NotNil(t, d.disputeWorker.best)
				require.Equal(t, app.ID, d.disputeWorker.best.key.application)
			} else {
				require.Nil(t, d.disputeWorker.best)
				require.NotNil(t, d.storedDisputeWorker.best)
			}
		})
	}
}
