// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/jsonrpc/api"
	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/merkle/merkletest"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prt"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	jsonrpcclient "github.com/cartesi/rollups-node/pkg/jsonrpc/client"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

const (
	canonicalPRTRootHeight   uint64 = 54
	canonicalPRTPeriodLog2   uint64 = 18
	canonicalPRTBundleHeight uint64 = 6
)

// rivalState runs the application machine one time with the canonical input changed in
// one byte and returns the resulting state with the three proofs Dave accepts. The
// canonical input is the ABI-encoded EvmAdvance word sequence stored by the node, and
// its payload sits in the last 32-byte word, which is where the byte is swapped. The
// swapped input is never sent to the chain.
func rivalState(
	ctx context.Context, t *testing.T, templatePath string, start common.Hash, rawInput []byte,
) (common.Hash, idaveconsensus.MachineValidityProof) {
	t.Helper()
	require.GreaterOrEqual(t, len(rawInput), 32, "the canonical input must contain the 32-byte payload word")
	swapped := append([]byte(nil), rawInput...)
	swapped[len(swapped)-32] ^= 0xff
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	runtime, err := machine.Load(ctx, logger, machine.DefaultConfig(templatePath))
	require.NoError(t, err)
	defer func() { require.NoError(t, runtime.Close()) }()
	result, err := runtime.Advance(ctx, swapped, machine.Hash(start), nil)
	require.NoError(t, err)
	require.Equal(t, machine.CompletionStatusAccepted, result.Status)
	proof, err := runtime.StateProof(ctx)
	require.NoError(t, err)
	require.NotEqual(t, machine.Hash(start), proof.MachineHash, "the swapped input must change the final state")
	leaf := func(entry machine.LeafProof) idaveconsensus.LeafProof {
		siblings := make([][32]byte, len(entry.Siblings))
		copy(siblings, entry.Siblings)
		return idaveconsensus.LeafProof{DataBlock: entry.DataBlock, Siblings: siblings}
	}
	return common.Hash(proof.MachineHash), idaveconsensus.MachineValidityProof{
		IflagsYProof:    leaf(proof.IflagsYProof),
		HtifTohostProof: leaf(proof.HtifTohostProof),
		TxBufferProof:   leaf(proof.TxBufferProof),
	}
}

// rivalCommitment is the rival's commitment in one match, as rivalJoin and
// rivalPlay use it: the root and its height, the join proof of the last leaf,
// the frontier pair the rival reveals, and the agree state with its proof for
// the seal.
type rivalCommitment interface {
	root() common.Hash
	treeHeight() uint64
	leafProof() (common.Hash, []common.Hash)
	pairAt(position, height uint64) (common.Hash, common.Hash)
	agree() (common.Hash, []common.Hash)
}

// rivalTree is the rival's commitment in one match: the root, the frontier
// pair the rival reveals, and the agree state with its proof for the seal.
// There are two shapes: a tree of equal leaves, and the node's own tree with
// only the last leaf set to the rival state. pairAt takes the position as well
// as the height: the equal shape has the same node at every position, and the
// last-leaf shape supports only its right edge, which pairAt checks.
type rivalTree struct {
	r        *require.Assertions
	equal    bool // every leaf holds final; otherwise only the last leaf does
	height   uint64
	final    common.Hash   // the last leaf in both shapes; every leaf when equal
	initial  common.Hash   // the agree state of an equal-leaf seal: the tournament initial hash
	siblings []common.Hash // the node's commitment proof: one sibling per level, bottom up
}

// newEqualRivalTree is a tree whose 2^height leaves all hold state. Its agree
// state is the tournament's initial hash with an empty proof: the two
// commitments share no leaf of their own, so the contract accepts the initial
// hash (Dave Match.sol _requireAgreeState).
func newEqualRivalTree(r *require.Assertions, state, initial common.Hash, height uint64) *rivalTree {
	return &rivalTree{r: r, equal: true, height: height, final: state, initial: initial}
}

// newLastLeafRivalTree is the node's own tree with only the last leaf set to
// the rival state: it reuses the node's commitment proof as its siblings, from
// which every revealed value is derived.
func newLastLeafRivalTree(r *require.Assertions, final common.Hash, siblings []common.Hash, height uint64) *rivalTree {
	r.Equal(uint64(len(siblings)), height, "the commitment proof must hold one sibling per tree level")
	return &rivalTree{r: r, height: height, final: final, siblings: siblings}
}

// root is the commitment the tree joins with.
func (t *rivalTree) root() common.Hash {
	if t.equal {
		return model.RepeatedStateHashRoot(t.final, t.height)
	}
	proof := &merkle.Proof{Pos: new(big.Int).SetUint64((1 << t.height) - 1), Node: t.final, Siblings: t.siblings}
	return proof.BuildRoot()
}

func (t *rivalTree) treeHeight() uint64 {
	return t.height
}

// leafProof is the join proof of the last leaf: its value with the siblings
// that reach the commitment, bottom up.
func (t *rivalTree) leafProof() (common.Hash, []common.Hash) {
	if t.equal {
		siblings := make([]common.Hash, t.height)
		for i := range siblings {
			siblings[i] = model.RepeatedStateHashRoot(t.final, uint64(i))
		}
		return t.final, siblings
	}
	return t.final, t.siblings
}

// pairAt is the frontier pair the rival reveals at position and height: the two
// children of the node there when the height is two or more, and the two
// leaves of the frontier when the height is one. The left child is the sibling
// of the last leaf at that level, so the last-leaf shape reads it from the
// siblings instead of assuming every leaf is equal.
func (t *rivalTree) pairAt(position, height uint64) (common.Hash, common.Hash) {
	t.r.GreaterOrEqual(height, uint64(1))
	t.r.LessOrEqual(height, t.height)
	if t.equal {
		node := model.RepeatedStateHashRoot(t.final, height-1)
		return node, node
	}
	t.r.Equal(position, (uint64(1)<<t.height)-(uint64(1)<<height), "the last-leaf tree plays only on its right edge")
	left := t.siblings[height-1] // the sibling of the last leaf at this level is the left child
	proof := &merkle.Proof{Pos: new(big.Int).SetUint64((1 << t.height) - 1),
		Node: t.final, Siblings: t.siblings[:height-1]}
	return left, proof.BuildRoot()
}

// agree is the state the contract requires when the rival seals: for equal
// leaves, the tournament initial hash with an empty proof (the divergence is
// at leaf 0); otherwise, the leaf next to the divergent last leaf with its
// proof against the rival commitment.
func (t *rivalTree) agree() (common.Hash, []common.Hash) {
	if t.equal {
		return t.initial, nil
	}
	proof := make([]common.Hash, 0, t.height)
	proof = append(proof, t.final)
	proof = append(proof, t.siblings[1:]...)
	return t.siblings[0], proof
}

// rivalJoin joins the tournament with the rival's commitment and returns the
// commitment. In the active dispute tests the node joins first, so the rival
// commitment is the second one of the match.
func rivalJoin(
	f *passiveDisputeFixture, tournament *itournament.ITournament, rival *bind.TransactOpts, tree rivalCommitment,
) common.Hash {
	f.t.Helper()
	final, siblings := tree.leafProof()
	left, right := tree.pairAt(0, tree.treeHeight())
	bond, err := tournament.BondValue(&bind.CallOpts{Context: f.ctx})
	f.r.NoError(err)
	opts := *rival
	opts.Value = bond
	proof := make([][32]byte, len(siblings))
	for i, sibling := range siblings {
		proof[i] = sibling
	}
	tx, err := tournament.JoinTournament(&opts, [32]byte(final), proof, [32]byte(left), [32]byte(right))
	f.r.NoError(err)
	f.record(tx, err)
	return tree.root()
}

// activeDisputePayload is the payload of the input of epoch 1; the echo application returns it in each output.
const activeDisputePayload = "active dispute input"

// activeDispute is one application whose playing node defends its claim while
// the test plays the rival, whose final state differs from the node's result.
// start is the machine hash at the end of epoch 0, which is also the start
// state of epoch 1; state is the rival's final state.
type activeDispute struct {
	*passiveDisputeFixture
	rival      *bind.TransactOpts
	nodeSigner common.Address
	relay      common.Address // relay is the contract that sent the last input of epoch 1.
	epoch0     *model.Epoch
	start      common.Hash
	state      common.Hash
	proof      idaveconsensus.MachineValidityProof
}

// newActiveFixture is the passive dispute fixture with localWins true: the node
// commits the correct tree. It deploys the application at dappPath, waits for
// the computed empty epoch, and builds the root layer.
func newActiveFixture(ctx context.Context, t *testing.T, client *ethclient.Client, dappPath string,
	policy model.DefaultBlock,
) *passiveDisputeFixture {
	t.Helper()
	f := &passiveDisputeFixture{t: t, r: require.New(t), ctx: ctx, client: client,
		rpc:     jsonrpcclient.NewClient(jsonrpcAPIURL()),
		appName: uniqueAppName("prt-active-dispute"), localWins: true}
	f.actors[0] = transactorForMnemonicIndex(ctx, t, client, passiveActorOneIndex)
	f.actors[1] = transactorForMnemonicIndex(ctx, t, client, passiveActorTwoIndex)
	for _, actor := range f.actors {
		f.r.NoError(anvilSetBalance(ctx, actor.From.Hex(), "0x3635c9adc5dea00000"), "fund external dispute actor")
	}
	_, err := deployApplication(ctx, f.appName, dappPath,
		prtFlag, claimStagingPeriodFlag, "5", "--salt", uniqueSalt())
	f.r.NoError(err)
	if policy == model.DefaultBlock_Finalized {
		deployment, err := client.BlockNumber(ctx)
		f.r.NoError(err)
		f.r.NoError(advancePrtFixturePolicyThrough(ctx, client, policy, deployment))
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
		defer cleanupCancel()
		f.r.NoError(disableApplication(cleanupCtx, f.appName))
	})
	// The playing node moves the epoch past CLAIM_COMPUTED, so wait for the
	// computed claim instead of a status that a fast node can skip.
	_, err = waitForEpoch(ctx, t, f.appName, 0, func(e *model.Epoch) bool {
		return e.MachineHash != nil && e.Commitment != nil && e.TournamentAddress != nil
	})
	f.r.NoError(err, "compute the empty epoch with its commitment and tournament")
	dsn, err := config.GetDatabaseConnection()
	f.r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	f.r.NoError(err)
	defer repo.Close()
	f.epoch, err = repo.GetEpoch(ctx, f.appName, 0)
	f.r.NoError(err)
	f.r.NotNil(f.epoch)
	f.r.NotNil(f.epoch.MachineHash)
	f.r.NotNil(f.epoch.Commitment)
	f.r.NotNil(f.epoch.TournamentAddress)
	f.r.Equal(f.epoch.InputIndexLowerBound, f.epoch.InputIndexUpperBound, "epoch 0 must be empty")
	app, err := repo.GetApplication(ctx, f.appName)
	f.r.NoError(err)
	f.r.NotNil(app)
	f.appAddress = app.IApplicationAddress
	f.consensus, err = idaveconsensus.NewIDaveConsensus(app.IConsensusAddress, client)
	f.r.NoError(err)
	factoryAddress, err := f.consensus.GetTournamentFactory(&bind.CallOpts{Context: ctx})
	f.r.NoError(err)
	tournamentFactory, err := imultileveltournamentfactory.NewIMultiLevelTournamentFactory(factoryAddress, client)
	f.r.NoError(err)
	f.levelCount, err = tournamentFactory.TournamentLevelCount(&bind.CallOpts{Context: ctx})
	f.r.NoError(err)
	f.r.Equal(model.TournamentLevelCount, f.levelCount)
	f.newLayer(*f.epoch.TournamentAddress)
	localActor := 0
	if !f.localWins {
		localActor = 1
	}
	f.r.Equal(*f.epoch.Commitment, f.layers[0].trees[localActor].root(),
		"one actor must submit the node's exact commitment")
	f.r.Equal(*f.epoch.MachineHash, common.Hash(f.layers[0].descriptor.InitialHash),
		"empty epoch state must remain unchanged")
	return f
}

// newActiveDispute leaves the shared node in its default playing mode: it joins,
// defends, stages, and accepts epoch 0, while the test closes epoch 1 with one
// input and derives the rival state from that input with one byte swapped.
func newActiveDispute(ctx context.Context, t *testing.T, client *ethclient.Client, dappPath string) *activeDispute {
	t.Helper()
	d, app, input := prepareActiveDisputeInput(ctx, t, client, dappPath)
	d.state, d.proof = rivalState(ctx, t, app.TemplateURI, d.start, input.RawData)
	d.r.NotEqual(*d.epoch.MachineHash, d.state, "the swapped input must change the final state")
	return d
}

// prepareActiveDisputeInput settles epoch zero and leaves the input in sealed epoch one.
func prepareActiveDisputeInput(
	ctx context.Context, t *testing.T, client *ethclient.Client, dappPath string,
) (*activeDispute, *model.Application, *model.Input) {
	t.Helper()
	return prepareActiveDisputeInputAtPolicy(ctx, t, client, dappPath, model.DefaultBlock_Latest)
}

// prepareActiveDisputeInputAtPolicy is prepareActiveDisputeInput under the given block policy.
func prepareActiveDisputeInputAtPolicy(
	ctx context.Context, t *testing.T, client *ethclient.Client, dappPath string, policy model.DefaultBlock,
) (*activeDispute, *model.Application, *model.Input) {
	t.Helper()
	d, app, inputs := prepareActiveDisputeInputs(ctx, t, client, dappPath, policy, activeDisputePayload)
	return d, app, inputs[0]
}

// prepareActiveDisputeInputs settles epoch zero and leaves one input for each
// payload, in order, in sealed epoch one. It returns those inputs. A finalized
// fixture advances the policy explicitly when the next phase depends on a seal,
// a stage or an accepted epoch.
func prepareActiveDisputeInputs(
	ctx context.Context, t *testing.T, client *ethclient.Client, dappPath string, policy model.DefaultBlock,
	payloads ...string,
) (*activeDispute, *model.Application, []*model.Input) {
	t.Helper()
	d := &activeDispute{}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		require.NoError(t, anvilRPC(cleanup, "evm_setAutomine", true))
		require.NoError(t, anvilRPC(cleanup, "evm_setIntervalMining", 1))
	})
	setAnvilIntervalMining(ctx, t, 0)
	setAnvilAutomine(ctx, t, true)
	f := newActiveFixture(ctx, t, client, dappPath, policy)
	d.passiveDisputeFixture = f
	epoch0 := f.epoch
	d.epoch0 = epoch0
	d.start = *epoch0.MachineHash
	// The echo voucher sends value to the input sender, and a call with a payload to an address
	// without code reverts: the input comes from the relay, a contract with a payable fallback.
	d.r.NoError(anvilSetBalance(ctx, f.appAddress.Hex(), oneEtherWei), "fund the application")
	for i, payload := range payloads {
		index, _, relay := sendInputThroughRelay(ctx, t, f.appAddress, payload)
		d.r.Equal(uint64(i), index, "the fixture reads input %d", i)
		d.relay = relay
	}
	joinCtx, joinCancel := context.WithTimeout(ctx, 3*time.Minute)
	defer joinCancel()
	d.r.NoError(pollUntil(joinCtx, passiveObserverPoll, func() (bool, error) {
		standing, err := f.layers[0].contract.CommitmentStanding(&bind.CallOpts{Context: joinCtx}, *epoch0.Commitment)
		if err != nil {
			return false, err
		}
		return standing.Joined, nil
	}), "the playing node must join the epoch 0 root tournament")
	closeBlock := f.layers[0].descriptor.StartInstant + f.layers[0].descriptor.Allowance
	f.mineTo(closeBlock)
	// The node stages when latest shows the end of the root tournament; the
	// policy already covers the seal of epoch 0. Empty blocks before this read
	// could pass the staging period and let the node accept epoch 0 first.
	stageBlock, err := waitForPRTStageBlock(ctx, 0, f.consensus)
	d.r.NoError(err, "the playing node must stage epoch 0")
	if policy == model.DefaultBlock_Finalized {
		d.r.NoError(advancePrtFixturePolicyThrough(ctx, client, policy, stageBlock))
	}
	_, err = waitForObservedPRTStage(ctx, f.appName, 0, stageBlock, f.consensus)
	d.r.NoError(err, "the observer must store the stage of epoch 0")
	period, err := f.consensus.GetClaimStagingPeriod(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.True(period.IsUint64())
	f.mineTo(stageBlock + period.Uint64())
	if policy == model.DefaultBlock_Finalized {
		d.r.NoError(pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
			sealed, err := f.consensus.GetCurrentSealedEpoch(&bind.CallOpts{Context: ctx})
			return err == nil && sealed.EpochNumber.Uint64() == 1, err
		}), "the node must accept epoch 0 on chain")
		acceptance, err := client.BlockNumber(ctx)
		d.r.NoError(err)
		d.r.NoError(advancePrtFixturePolicyThrough(ctx, client, policy, acceptance))
	}
	_, err = waitForEpochStatus(ctx, t, f.appName, 0, model.EpochStatus_ClaimAccepted)
	d.r.NoError(err, "the playing node must accept epoch 0")
	epoch1, err := waitForEpoch(ctx, t, f.appName, 1, func(e *model.Epoch) bool {
		return e.MachineHash != nil && e.Commitment != nil && e.TournamentAddress != nil
	})
	d.r.NoError(err, "the playing node must compute epoch 1")
	d.r.GreaterOrEqual(epoch1.InputIndexUpperBound-epoch1.InputIndexLowerBound, uint64(len(payloads)),
		"epoch 1 must contain the sent inputs")
	f.epoch = epoch1
	d.rival = f.actors[1]
	d.nodeSigner = transactorForMnemonicIndex(ctx, t, client, 6).From // the node PRT signer: foundry mnemonic index 6
	dsn, err := config.GetDatabaseConnection()
	d.r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	d.r.NoError(err)
	defer repo.Close()
	app, err := repo.GetApplication(ctx, f.appName)
	d.r.NoError(err)
	d.r.NotNil(app)
	d.r.Zero(app.ExecutionParameters.AdvanceMaxDeadline, "PRT uses the default of no total advance deadline")
	inputs := make([]*model.Input, len(payloads))
	for i := range inputs {
		inputs[i], err = repo.GetInput(ctx, f.appName, uint64(i))
		d.r.NoError(err)
		d.r.NotNil(inputs[i])
	}
	return d, app, inputs
}

// waitNodeJoined waits for the node's own join of a tournament commitment.
// The node sends the join; the test only observes it on the chain.
func (d *activeDispute) waitNodeJoined(tournament *itournament.ITournament, commitment common.Hash) {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(d.ctx, 3*time.Minute)
	defer cancel()
	d.r.NoError(pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
		standing, err := tournament.CommitmentStanding(&bind.CallOpts{Context: ctx}, commitment)
		if err != nil {
			return false, err
		}
		return standing.Joined, nil
	}), "the node must join the tournament with its commitment")
}

// matchView is the only place that reads a match. Each read takes the head
// first and pins the read to it, so the whole snapshot comes from one block.
// Anvil can answer a pinned read with the state of the next block. If this
// causes a Panic(0x11) revert or changes the phase within the snapshot,
// read again at the new head. Fail immediately on other errors.
func (d *activeDispute) matchView(address common.Address, id itournament.MatchId) prt.ObservedMatchSnapshot {
	d.t.Helper()
	adapter, err := prt.NewITournamentAdapter(address, d.client)
	d.r.NoError(err)
	for attempt := 1; ; attempt++ {
		head, err := d.client.HeaderByNumber(d.ctx, nil)
		d.r.NoError(err)
		view, err := adapter.MatchSnapshot(&bind.CallOpts{Context: d.ctx, BlockHash: head.Hash()}, id.CommitmentOne, id.CommitmentTwo)
		if !retryPinnedMatchRead(err, attempt) {
			d.r.NoError(err)
			return view
		}
		d.t.Logf("%s: pinned match read at block %d (%s), attempt %d of %d, returned %v; reading again",
			d.t.Name(), head.Number, head.Hash(), attempt, matchViewAttempts, err)
		time.Sleep(passiveObserverPoll)
	}
}

const matchViewAttempts = 5

func retryPinnedMatchRead(err error, attempt int) bool {
	return err != nil && attempt < matchViewAttempts &&
		(isPanicUnderflowRevert(err) || err.Error() == "tournament match phase changed within pinned observation")
}

// panicUnderflowRevert is the revert data of Solidity's Panic(0x11), an
// arithmetic underflow or overflow.
var panicUnderflowRevert = common.FromHex("0x4e487b710000000000000000000000000000000000000000000000000000000000000011")

// isPanicUnderflowRevert reports whether err is a call that reverted with
// Panic(0x11). Any other error, also another revert, returns false.
func isPanicUnderflowRevert(err error) bool {
	info, ok := ethutil.ExtractJSONErrorInfo(err)
	if !ok || !info.HasData {
		return false
	}
	var data []byte
	switch value := info.Data.(type) {
	case string:
		data = common.FromHex(value)
	case []byte:
		data = value
	default:
		return false
	}
	return bytes.Equal(data, panicUnderflowRevert)
}

// rivalPlay moves the rival, with its tree, through one match. The node is a
// separate process, so the rival polls the chain; the rival only moves on the
// responder side. It returns when stop returns true, or when the match reaches
// the phase the caller waits for: sealed for an inner match, uninitialized for
// a leaf match. A nil stop plays to the end.
func (d *activeDispute) rivalPlay(
	tournament *itournament.ITournament, address common.Address, id itournament.MatchId, inner bool,
	tree rivalCommitment, stop func(moves int) bool,
) {
	d.t.Helper()
	moves := 0
	d.r.NoError(pollUntil(d.ctx, passiveObserverPoll, func() (bool, error) {
		if stop != nil && stop(moves) {
			return true, nil
		}
		view := d.matchView(address, id)
		switch view.Phase {
		case model.MatchPhaseUninitialized:
			return !inner, nil
		case model.MatchPhaseBisecting:
			if view.Bisecting.Responder == model.CommitmentSideTwo {
				height := view.Bisecting.CurrentHeight
				d.r.NotNil(view.Bisecting.SegmentStartPosition)
				position := view.Bisecting.SegmentStartPosition.Uint64()
				left, right := tree.pairAt(position, height)
				// The revealing side selects its divergent child, as the node does
				// (internal/prt/dispute_calldata.go):
				divergent := position
				if left == view.Bisecting.WaitingLeft {
					d.r.NotEqual(right, view.Bisecting.WaitingRight, "the revealing frontier has no divergent branch")
					divergent += 1 << (height - 1)
				}
				nextLeft, nextRight := tree.pairAt(divergent, height-1)
				tx, advanceErr := tournament.AdvanceMatch(d.rival, id, [32]byte(left), [32]byte(right),
					[32]byte(nextLeft), [32]byte(nextRight))
				d.record(tx, advanceErr)
				moves++
			}
		case model.MatchPhaseReadyToSeal:
			if view.ReadyToSeal.Responder == model.CommitmentSideTwo {
				d.r.NotNil(view.ReadyToSeal.SegmentStartPosition)
				position := view.ReadyToSeal.SegmentStartPosition.Uint64()
				leftLeaf, rightLeaf := tree.pairAt(position, 1)
				agree, siblings := tree.agree()
				proof := make([][32]byte, len(siblings))
				for i, sibling := range siblings {
					proof[i] = sibling
				}
				var tx *types.Transaction
				var sealErr error
				if inner {
					tx, sealErr = tournament.SealInnerMatchAndCreateInnerTournament(d.rival, id, [32]byte(leftLeaf),
						[32]byte(rightLeaf), [32]byte(agree), proof)
				} else {
					tx, sealErr = tournament.SealLeafMatch(d.rival, id, [32]byte(leftLeaf),
						[32]byte(rightLeaf), [32]byte(agree), proof)
				}
				d.record(tx, sealErr)
				moves++
			}
		case model.MatchPhaseSealed:
			return inner, nil
		}
		return false, nil
	}), "the match must reach the phase the caller waits for")
}

// childOf returns the address of the inner tournament created by the sealed
// match at id of root.
func (d *activeDispute) childOf(root *itournament.ITournament, id itournament.MatchId) common.Address {
	d.t.Helper()
	matchHash := crypto.Keccak256Hash(id.CommitmentOne[:], id.CommitmentTwo[:])
	iter, err := root.FilterNewInnerTournament(&bind.FilterOpts{Start: d.epoch0.LastBlock, Context: d.ctx},
		[][32]byte{matchHash}, nil)
	d.r.NoError(err)
	d.t.Cleanup(func() { d.r.NoError(iter.Close()) })
	d.r.True(iter.Next(), "the sealed match must create exactly one inner tournament")
	child := iter.Event.ChildTournament
	d.r.False(iter.Next())
	d.r.NoError(iter.Error())
	return child
}

// matchWithNodeFirst returns the id of the match with the node's commitment as
// commitment one, the order the fixed join order (node first, rival second)
// requires on the chain.
func (d *activeDispute) matchWithNodeFirst(address common.Address, node, rival common.Hash) itournament.MatchId {
	d.t.Helper()
	id := itournament.MatchId{CommitmentOne: node, CommitmentTwo: rival}
	view := d.matchView(address, id)
	d.r.NotEqual(model.MatchPhaseUninitialized, view.Phase, "the node joined first, so it is commitment one")
	return id
}

// requireNoTxFrom asserts that no transaction signed by signer is in the blocks
// from from to to, inclusive. The callers use it to prove that the node sent
// nothing in a block range.
func (d *activeDispute) requireNoTxFrom(signer common.Address, from, to uint64) {
	d.t.Helper()
	for height := from; height <= to; height++ {
		block, err := d.client.BlockByNumber(d.ctx, new(big.Int).SetUint64(height))
		d.r.NoError(err)
		for _, tx := range block.Transactions() {
			sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
			d.r.NoError(err)
			d.r.False(sender == signer,
				"the node signer must not send a transaction in block %d (tx %s)", height, tx.Hash().Hex())
		}
	}
}

// epochOutputsView is the part of a cartesi_getEpoch answer that the output checks read.
// It is not decoded into model.Epoch, whose decoder drops the outputs_executable field.
type epochOutputsView struct {
	Status                string       `json:"status"`
	MachineHash           *common.Hash `json:"machine_hash"`
	ChainMachineHash      *common.Hash `json:"chain_machine_hash"`
	TxBufferDataBlock     *common.Hash `json:"tx_buffer_data_block"`
	CalculatedOutputsRoot *common.Hash `json:"calculated_outputs_root"`
	ChainOutputsRoot      *common.Hash `json:"chain_outputs_root"`
	OutputsExecutable     bool         `json:"outputs_executable"`
}

// epochOutputs reads the output fields of one epoch by JSON-RPC.
func (d *activeDispute) epochOutputs(index uint64) epochOutputsView {
	d.t.Helper()
	var response api.SingleResponse[epochOutputsView]
	d.r.NoError(d.rpc.Call(d.ctx, "cartesi_getEpoch",
		api.GetEpochParams{Application: d.appName, EpochIndex: fmt.Sprintf("0x%x", index)}, &response))
	return response.Data
}

// epochOneOutputs returns the outputs the node recorded for epoch 1, exactly
// one of each of the three types the echo application emits per input.
func (d *activeDispute) epochOneOutputs() (voucher, delegate, notice api.DecodedOutput) {
	d.t.Helper()
	outputs, err := readOutputs(d.ctx, d.appName)
	d.r.NoError(err, "read the node outputs")
	const (
		voucherType             = "Voucher"
		delegateCallVoucherType = "DelegateCallVoucher"
		noticeType              = "Notice"
	)
	count := make(map[string]int)
	for _, output := range outputs.Data {
		if output.EpochIndex != 1 {
			continue
		}
		d.r.NotNil(output.DecodedData, "output %d must be decoded", output.Index)
		switch output.DecodedData.Type {
		case voucherType:
			voucher = output
		case delegateCallVoucherType:
			delegate = output
		case noticeType:
			notice = output
		default:
			d.r.True(false, "output %d has the unknown decoded type %s", output.Index, output.DecodedData.Type)
		}
		count[output.DecodedData.Type]++
	}
	d.r.Equal(1, count[voucherType], "epoch 1 must hold exactly one voucher")
	d.r.Equal(1, count[delegateCallVoucherType], "epoch 1 must hold exactly one delegate call voucher")
	d.r.Equal(1, count[noticeType], "epoch 1 must hold exactly one notice")
	return voucher, delegate, notice
}

// requireAcceptedEpochRoots proves that the node and the chain agree on the
// accepted epoch: the node view holds the accepted status with the three equal
// roots and the executable outputs, and the chain validates the accepted
// outputs root without the node. It returns the node view.
func (d *activeDispute) requireAcceptedEpochRoots() epochOutputsView {
	d.t.Helper()
	accepted, err := waitForEpochStatus(d.ctx, d.t, d.appName, 1, model.EpochStatus_ClaimAccepted)
	d.r.NoError(err, "epoch 1 must be accepted")
	d.r.NotNil(accepted.AcceptedTransactionHash, "the accept must be recorded")
	// 1. The node's own view: the three roots agree and the outputs are executable.
	outView := d.epochOutputs(1)
	d.r.Equal(string(model.EpochStatus_ClaimAccepted), outView.Status, "epoch 1 must be accepted by the node")
	d.r.NotNil(outView.MachineHash)
	d.r.NotNil(outView.ChainMachineHash)
	d.r.NotNil(outView.TxBufferDataBlock)
	d.r.NotNil(outView.CalculatedOutputsRoot)
	d.r.NotNil(outView.ChainOutputsRoot)
	d.r.Equal(*outView.TxBufferDataBlock, *outView.CalculatedOutputsRoot, "the calculated outputs root must be the tx buffer block")
	d.r.Equal(*outView.CalculatedOutputsRoot, *outView.ChainOutputsRoot, "the node outputs root must be the chain outputs root")
	d.r.Equal(*outView.MachineHash, *outView.ChainMachineHash, "the node machine hash must be the chain machine hash")
	d.r.True(outView.OutputsExecutable, "the node must offer the outputs of the accepted epoch as executable")
	// 2. The chain agrees, independent of the node.
	acceptReceipt, err := d.client.TransactionReceipt(d.ctx, *accepted.AcceptedTransactionHash)
	d.r.NoError(err, "read the accept receipt")
	var sealed *idaveconsensus.IDaveConsensusEpochSealed
	for i := range acceptReceipt.Logs {
		seal, err := d.consensus.ParseEpochSealed(*acceptReceipt.Logs[i])
		if err != nil {
			continue
		}
		if seal.EpochNumber.Cmp(big.NewInt(2)) == 0 {
			sealed = seal
		}
	}
	d.r.NotNil(sealed, "the accept must emit EpochSealed for epoch 2")
	d.r.Equal(*outView.ChainOutputsRoot, common.Hash(sealed.OutputsMerkleRoot), "the sealed epoch 2 must start at the chain outputs root")
	valid, err := d.consensus.IsOutputsMerkleRootValid(&bind.CallOpts{Context: d.ctx}, d.appAddress, [32]byte(*outView.ChainOutputsRoot))
	d.r.NoError(err, "ask Dave about the accepted outputs root")
	d.r.True(valid, "Dave must validate the accepted outputs root")
	return outView
}

// requireWonEpochOutputs proves that the outputs of epoch 1 survive the node's
// win: the node and the chain agree on the accepted roots, every output proof
// folds to the accepted root, the voucher and the delegate call voucher
// execute on chain, the notice validates, and the executed outputs refuse to
// run twice. The subtests on the echo application with outputs call it at the
// end of a win.
func (d *activeDispute) requireWonEpochOutputs() {
	d.t.Helper()
	start := time.Now()
	defer func() { d.t.Logf("the won-epoch output checks took %s", time.Since(start)) }()
	outView := d.requireAcceptedEpochRoots()
	// 1. Each output proof folds to the accepted root, with the sent payload.
	voucher, delegate, notice := d.epochOneOutputs()
	for _, o := range []api.DecodedOutput{voucher, delegate, notice} {
		d.r.NotNil(o.Hash, "output %d must have a hash", o.Index)
		d.r.Equal(*o.Hash, crypto.Keccak256Hash(o.RawData), "output %d hash must cover its raw data", o.Index)
		d.r.Len(o.OutputHashesSiblings, 63, "output %d proof must hold one sibling per outputs-tree level", o.Index)
		d.r.Equal(*outView.ChainOutputsRoot, merkletest.ComputeRootHashFromProof(o.Index, *o.Hash, o.OutputHashesSiblings),
			"output %d must fold to the chain outputs root", o.Index)
		d.r.Equal(hexutil.Encode([]byte(activeDisputePayload)), o.DecodedData.Payload,
			"the echo must return the sent input payload in output %d", o.Index)
	}
	// 2. The voucher pays the relay.
	d.r.True(strings.EqualFold(voucher.DecodedData.Destination, d.relay.Hex()),
		"the voucher must pay the input sender, the relay")
	d.r.Equal("0xdeadbeef", voucher.DecodedData.Value, "the echo voucher must carry its fixed value")
	appBalanceBefore, err := d.client.BalanceAt(d.ctx, d.appAddress, nil)
	d.r.NoError(err)
	relayBalanceBefore, err := d.client.BalanceAt(d.ctx, d.relay, nil)
	d.r.NoError(err)
	_, err = executeOutput(d.ctx, d.appName, voucher.Index)
	d.r.NoError(err, "the voucher must execute on chain")
	execCtx, execCancel := context.WithTimeout(d.ctx, inputProcessingTimeout)
	defer execCancel()
	d.r.NoError(waitForExecutionRecorded(execCtx, d.t, d.appName, voucher.Index), "the node must record the voucher execution")
	appBalanceAfter, err := d.client.BalanceAt(d.ctx, d.appAddress, nil)
	d.r.NoError(err)
	relayBalanceAfter, err := d.client.BalanceAt(d.ctx, d.relay, nil)
	d.r.NoError(err)
	voucherValue := big.NewInt(3735928559) // 0xdeadbeef
	d.r.Equal(0, new(big.Int).Sub(relayBalanceAfter, relayBalanceBefore).Cmp(voucherValue),
		"the relay must receive the voucher value")
	d.r.Equal(0, new(big.Int).Sub(appBalanceBefore, appBalanceAfter).Cmp(voucherValue),
		"the application must pay the voucher value")
	app, err := iapplication.NewIApplication(d.appAddress, d.client)
	d.r.NoError(err, "bind the application")
	executed, err := app.WasOutputExecuted(&bind.CallOpts{Context: d.ctx}, new(big.Int).SetUint64(voucher.Index))
	d.r.NoError(err)
	d.r.True(executed, "the contract must mark the voucher executed")
	// 3. The delegate call runs in the relay and moves no value.
	d.r.True(strings.EqualFold(delegate.DecodedData.Destination, d.relay.Hex()),
		"the delegate call must run in the relay")
	_, err = executeOutput(d.ctx, d.appName, delegate.Index)
	d.r.NoError(err, "the delegate call voucher must execute on chain")
	execCtx2, execCancel2 := context.WithTimeout(d.ctx, inputProcessingTimeout)
	defer execCancel2()
	d.r.NoError(waitForExecutionRecorded(execCtx2, d.t, d.appName, delegate.Index),
		"the node must record the delegate call execution")
	executed, err = app.WasOutputExecuted(&bind.CallOpts{Context: d.ctx}, new(big.Int).SetUint64(delegate.Index))
	d.r.NoError(err)
	d.r.True(executed, "the contract must mark the delegate call voucher executed")
	appBalanceAfterDelegate, err := d.client.BalanceAt(d.ctx, d.appAddress, nil)
	d.r.NoError(err)
	relayBalanceAfterDelegate, err := d.client.BalanceAt(d.ctx, d.relay, nil)
	d.r.NoError(err)
	d.r.Equal(appBalanceAfter, appBalanceAfterDelegate, "the delegate call must move no value")
	d.r.Equal(relayBalanceAfter, relayBalanceAfterDelegate, "the delegate call must move no value")
	// 4. The notice validates on chain.
	d.r.NoError(validateOutput(d.ctx, d.appName, notice.Index), "the notice must validate on chain")
	// 5. An executed output cannot run twice.
	_, err = executeOutput(d.ctx, d.appName, voucher.Index)
	d.r.Error(err, "the executed voucher must not run twice")
	d.r.ErrorContains(err, "OutputNotReexecutable", "the contract must refuse the second execution of the voucher")
	_, err = executeOutput(d.ctx, d.appName, delegate.Index)
	d.r.Error(err, "the executed delegate call must not run twice")
	d.r.ErrorContains(err, "OutputNotReexecutable", "the contract must refuse the second execution of the delegate call")
}

// requireLostEpochOutputs proves that the node reports its lost epoch
// correctly: the chain outputs root is the rival's, the node keeps its own
// calculated root, it does not offer its outputs as executable, and the
// contract refuses the node's output proofs. The losing subtests call it after
// the loss.
func (d *activeDispute) requireLostEpochOutputs() {
	d.t.Helper()
	// 1. The status is lost before the rival stages, so poll for the chain root.
	var outView epochOutputsView
	pollCtx, pollCancel := context.WithTimeout(d.ctx, time.Minute)
	defer pollCancel()
	d.r.NoError(pollUntil(pollCtx, time.Second, func() (bool, error) {
		outView = d.epochOutputs(1)
		return outView.ChainOutputsRoot != nil, nil
	}), "the node must record the rival outputs root of the lost epoch")
	d.r.Equal(string(model.EpochStatus_ClaimLost), outView.Status, "epoch 1 must be lost")
	d.r.NotNil(outView.CalculatedOutputsRoot, "the node must keep its calculated outputs root")
	d.r.NotNil(outView.ChainOutputsRoot)
	d.r.Equal(common.Hash(d.proof.TxBufferProof.DataBlock), *outView.ChainOutputsRoot,
		"the chain outputs root must be the rival declared root")
	d.r.NotEqual(*outView.CalculatedOutputsRoot, *outView.ChainOutputsRoot,
		"the node outputs root must differ from the rival outputs root")
	d.r.False(outView.OutputsExecutable, "the node must not offer the outputs of a lost epoch as executable")
	// 2. The contract refuses the node's output proofs.
	voucher, _, _ := d.epochOneOutputs()
	d.r.Len(voucher.OutputHashesSiblings, 63, "the node output proof must hold one sibling per outputs-tree level")
	_, err := executeOutput(d.ctx, d.appName, voucher.Index)
	d.r.Error(err, "the node voucher of a lost epoch must not execute")
	d.r.ErrorContains(err, "decoded revert: InvalidOutputsMerkleRoot(outputsMerkleRoot="+outView.CalculatedOutputsRoot.Hex()+")",
		"Dave must refuse the node proof, which folds to the node root, not the accepted root")
	// 3. Independent chain checks.
	calculatedValid, err := d.consensus.IsOutputsMerkleRootValid(&bind.CallOpts{Context: d.ctx}, d.appAddress,
		[32]byte(*outView.CalculatedOutputsRoot))
	d.r.NoError(err, "ask Dave about the node outputs root")
	d.r.False(calculatedValid, "Dave must not validate the node outputs root of a lost epoch")
	chainValid, err := d.consensus.IsOutputsMerkleRootValid(&bind.CallOpts{Context: d.ctx}, d.appAddress,
		[32]byte(*outView.ChainOutputsRoot))
	d.r.NoError(err, "ask Dave about the accepted outputs root")
	d.r.True(chainValid, "Dave must validate the accepted rival outputs root")
	app, err := iapplication.NewIApplication(d.appAddress, d.client)
	d.r.NoError(err, "bind the application")
	executed, err := app.WasOutputExecuted(&bind.CallOpts{Context: d.ctx}, new(big.Int).SetUint64(voucher.Index))
	d.r.NoError(err)
	d.r.False(executed, "the node voucher of a lost epoch must not be executed")
}
