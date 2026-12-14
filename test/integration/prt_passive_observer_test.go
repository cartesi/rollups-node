// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"
	"math/big"
	"regexp"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/jsonrpc/api"
	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	jsonrpcclient "github.com/cartesi/rollups-node/pkg/jsonrpc/client"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

const (
	passiveObserverTimeout       = 10 * time.Minute
	passiveObserverPoll          = 250 * time.Millisecond
	passiveActorOneIndex         = 12
	passiveActorTwoIndex         = 13
	passiveLeafJoinDelay         = 64
	passiveLeafKind        uint8 = 0 // ITournament.TournamentKind.LEAF
)

// TestPrtPassiveDisputeObserver uses external actors, not node dispute logic.
// One actor submits exactly the node's empty-epoch commitment; the other changes
// only its final leaf. Both use valid membership proofs through the official
// canonical levels. Actor A wins by timeout; no VM step witness is fabricated.
// The node must expose all phases, both when its local commitment wins and when
// it loses. Only the matching winner is staged with a real machine-state proof.
func TestPrtPassiveDisputeObserver(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("passive dispute fixture requires a test-managed node to disable claim submission")
	}
	for _, scenario := range []struct {
		name      string
		localWins bool
	}{
		{name: "matching_external_winner", localWins: true},
		{name: "losing_local_commitment", localWins: false},
	} {
		t.Run(scenario.name, func(t *testing.T) { runPassiveDisputeObserver(t, scenario.localWins) })
	}
}

func runPassiveDisputeObserver(t *testing.T, localWins bool) {
	ctx, cancel := context.WithTimeout(context.Background(), passiveObserverTimeout)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	startReaderNode(ctx, t)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
		defer cleanupCancel()
		require.NoError(t, anvilRPC(cleanupCtx, "evm_setAutomine", true))
		require.NoError(t, anvilRPC(cleanupCtx, "evm_setIntervalMining", 1))
	})
	setAnvilIntervalMining(ctx, t, 0)
	setAnvilAutomine(ctx, t, true)
	var logs LogChecker
	logs.StartLogCapture()
	logs.SetExpectedLogs(t, prtBlockOutOfRangeAllowlist)
	t.Cleanup(func() { logs.CheckLogs(t) })
	fixture := newPassiveDisputeFixture(ctx, t, client, localWins)
	root := fixture.layers[0]
	foreign := root.trees[0]
	if localWins {
		foreign = root.trees[1]
	}
	joinIdentity := fmt.Sprintf("condition=prt_different_final_state_joined application=%s address=%s "+
		"epoch_index=0 root_tournament=%s commitment=%s", fixture.appName, fixture.appAddress.Hex(),
		root.address.Hex(), foreign.root().Hex())
	// Only a losing local result requires a loss alert. Both roots finish, so
	// the log check rejects a protection-stop alert for either root.
	expected := []ExpectedLog{
		prtBlockOutOfRangeAllowlist,
		{
			Pattern: regexp.MustCompile("(?i)" + regexp.QuoteMeta(joinIdentity) +
				".*" + regexp.QuoteMeta("joined_final_state="+foreign.final[0].Hex())),
			Level: LevelInfo, Required: true, ExactlyOnce: !localWins,
			Reason: "the external commitment has a different final machine state",
		},
	}
	if !localWins {
		expected = append(expected, ExpectedLog{
			Pattern: regexp.MustCompile("(?i)condition=prt_commitment_lost application=" +
				regexp.QuoteMeta(fixture.appName) + " address=" + regexp.QuoteMeta(fixture.appAddress.Hex()) +
				".*root_tournament=" + regexp.QuoteMeta(root.address.Hex())),
			Level: LevelError, Required: true, Reason: "the observer sees the local commitment lose",
		}, ExpectedLog{
			Pattern: regexp.MustCompile("(?i)condition=epoch_claim_lost application=" + regexp.QuoteMeta(fixture.appName) +
				" epoch_index=0 root=" + regexp.QuoteMeta(root.address.Hex()) +
				".*local machine=" + regexp.QuoteMeta(fixture.epoch.MachineHash.Hex()) +
				".*chain machine=" + regexp.QuoteMeta(foreign.final[0].Hex())),
			Level: LevelError, Required: true,
			Reason: "the external timeout winner has a different final machine state",
		}, ExpectedLog{
			Pattern: regexp.MustCompile("(?i)condition=prt_lost_epoch_waiting_for_stage application=" + regexp.QuoteMeta(fixture.appName) +
				".*tournament=" + regexp.QuoteMeta(root.address.Hex())),
			Level: LevelError, Reason: "the root chose a different result before a stage was observed",
		})
	}
	logs.SetExpectedLogs(t, expected...)
	fixture.joinPair(root)
	// Check the first process before stopping it. The managed node appends to
	// the same log, so the restarted case expects two records in total.
	firstProcess := expected[1]
	firstProcess.ExactlyOnce = true
	require.NoError(t, pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
		_, matches, err := readNodeLogMatches(logs.logStart, time.Now(), []ExpectedLog{firstProcess})
		return err == nil && matches[0] == 1, err
	}), "report the rival before restarting")
	wantReports := 1
	if localWins {
		stopSharedNode(t)
		_, matches, err := readNodeLogMatches(logs.logStart, time.Now(), []ExpectedLog{firstProcess})
		require.NoError(t, err)
		require.Equal(t, []int{1}, matches, "the stopped process reported the rival once")
		startSharedNodeWithEnv(t, "CARTESI_FEATURE_CLAIM_SUBMISSION_ENABLED=false",
			"CARTESI_BLOCKCHAIN_DEFAULT_BLOCK=latest")
		wantReports++
	}
	fixture.run()
	if localWins {
		_, matches, err := readNodeLogMatches(logs.logStart, time.Now(), []ExpectedLog{expected[1]})
		require.NoError(t, err)
		require.Equal(t, []int{wantReports}, matches, "one INFO for the rival in each process")
	}

}

type passiveDisputeFixture struct {
	t          *testing.T
	r          *require.Assertions
	ctx        context.Context
	client     *ethclient.Client
	rpc        *jsonrpcclient.Client
	appName    string
	appAddress common.Address
	localWins  bool
	epoch      *Epoch
	consensus  *idaveconsensus.IDaveConsensus
	levelCount uint64
	actors     [2]*bind.TransactOpts
	layers     []*passiveDisputeLayer
	receipts   []*types.Receipt
}

type passiveDisputeLayer struct {
	address    common.Address
	contract   *itournament.ITournament
	descriptor itournament.ITournamentTournamentDescriptor
	trees      [2]*sparseDisputeCommitment
	matchID    itournament.MatchId
	matchHash  common.Hash
}

func newPassiveDisputeFixture(ctx context.Context, t *testing.T, client *ethclient.Client, localWins bool) *passiveDisputeFixture {
	t.Helper()
	f := &passiveDisputeFixture{t: t, r: require.New(t), ctx: ctx, client: client,
		rpc:     jsonrpcclient.NewClient(envOrDefault("CARTESI_JSONRPC_API_URL", "http://localhost:10011/rpc")),
		appName: uniqueAppName("prt-passive-dispute"), localWins: localWins}
	f.actors[0] = transactorForMnemonicIndex(ctx, t, client, passiveActorOneIndex)
	f.actors[1] = transactorForMnemonicIndex(ctx, t, client, passiveActorTwoIndex)
	for _, actor := range f.actors {
		f.r.NoError(anvilSetBalance(ctx, actor.From.Hex(), "0x3635c9adc5dea00000"), "fund external dispute actor")
	}
	_, err := deployApplication(ctx, f.appName, envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp"),
		prtFlag, claimStagingPeriodFlag, "5", "--salt", uniqueSalt())
	f.r.NoError(err)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
		defer cleanupCancel()
		f.r.NoError(disableApplication(cleanupCtx, f.appName))
	})
	_, err = waitForEpochStatus(ctx, t, f.appName, 0, EpochStatus_ClaimComputed)
	f.r.NoError(err, "compute the empty epoch without node submission")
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
	f.r.Equal(TournamentLevelCount, f.levelCount)
	f.newLayer(*f.epoch.TournamentAddress)
	localActor := 0
	if !localWins {
		localActor = 1
	}
	f.r.Equal(*f.epoch.Commitment, f.layers[0].trees[localActor].root(), "one actor must submit the node's exact commitment")
	f.r.Equal(*f.epoch.MachineHash, common.Hash(f.layers[0].descriptor.InitialHash), "empty epoch state must remain unchanged")
	return f
}

func (f *passiveDisputeFixture) run() {
	for level := uint64(0); level < f.levelCount; level++ {
		layer := f.layers[level]
		if level != 0 { // The test joins at the root before any observer restart.
			f.joinPair(layer)
		}
		f.assertCurrent(layer, MatchPhaseBisecting)
		f.bisect(layer)
		f.assertCurrent(layer, MatchPhaseReadyToSeal)
		child := f.seal(layer)
		f.assertCurrent(layer, MatchPhaseSealed)
		if child != (common.Address{}) {
			f.newLayer(child)
		}
	}
	f.winLeafByTimeout()
	for level := len(f.layers) - 2; level >= 0; level-- {
		parent, child := f.layers[level], f.layers[level+1]
		f.assertWinner(child, TournamentStandingInnerWinner)
		left, right, err := parent.trees[0].rightmostChildren(parent.descriptor.Height)
		f.r.NoError(err)
		tx, err := parent.contract.WinInnerTournament(f.actors[0], child.address, left, right)
		f.record(tx, err)
		f.assertCurrent(parent, MatchPhaseUninitialized)
	}
	root := f.layers[0]
	retiredRoot := f.assertWinner(root, TournamentStandingRootWinner)
	f.r.Equal(BondDispositionRecoverable, retiredRoot.Snapshot.BondRecovery.Disposition)
	f.r.NotNil(retiredRoot.Snapshot.BondRecovery.Claimer)
	f.r.Equal(f.actors[0].From, *retiredRoot.Snapshot.BondRecovery.Claimer)
	f.r.NotNil(retiredRoot.Snapshot.BondRecovery.Payment)
	if f.localWins {
		f.stageAndAccept()
	} else {
		f.assertLocalDivergence()
		f.assertSubmission(f.receipts[1])
	}
	// Recovery changes the chain, while the reader keeps its retired root snapshot.
	tx, err := root.contract.TryRecoveringBond(f.actors[0])
	receipt := f.record(tx, err)
	f.r.Greater(receipt.BlockNumber.Uint64(), retiredRoot.Snapshot.AsOfBlock)
	recovery, err := root.contract.BondRecovery(&bind.CallOpts{Context: f.ctx, BlockNumber: receipt.BlockNumber})
	f.r.NoError(err)
	f.r.Equal(uint8(bondDispositionRecovered), recovery.Disposition)
	f.r.Equal(common.Address{}, recovery.Claimer)
	f.r.Zero(recovery.Payment.Sign())
	f.assertRetiredRoot(retiredRoot)
	// Mutable children still receive no-event updates after the root retires.
	f.assertInnerWinnersExpire()
	f.assertRetiredRoot(retiredRoot)
	f.assertAllEvents(retiredRoot.Snapshot.AsOfBlock)
	f.assertOnlyExternalTransactions()
	if !f.localWins {
		f.assertLocalDivergence()
	}
}

func (f *passiveDisputeFixture) newLayer(address common.Address) {
	contract, err := itournament.NewITournament(address, f.client)
	f.r.NoError(err)
	descriptor, err := contract.TournamentDescriptor(&bind.CallOpts{Context: f.ctx})
	f.r.NoError(err)
	level := uint64(len(f.layers))
	f.r.Less(level, f.levelCount)
	stride, height, err := TournamentLevelGeometry(level)
	f.r.NoError(err)
	f.r.Equal(level, descriptor.Level)
	f.r.Equal(height, descriptor.Height)
	f.r.Equal(stride, descriptor.Log2Stride)
	f.r.Greater(descriptor.Allowance, descriptor.Height+passiveLeafJoinDelay,
		"official allowance must leave time for the complete fixture")
	state := *f.epoch.MachineHash
	falseState := crypto.Keccak256Hash(state[:], []byte("external incorrect final state"))
	correct, err := newSparseDisputeCommitment(descriptor.Height, state, state)
	f.r.NoError(err)
	incorrect, err := newSparseDisputeCommitment(descriptor.Height, state, falseState)
	f.r.NoError(err)
	oneTree, twoTree := correct, incorrect
	if !f.localWins {
		oneTree, twoTree = incorrect, correct
	}
	one, two := oneTree.root(), twoTree.root()
	f.layers = append(f.layers, &passiveDisputeLayer{address: address, contract: contract, descriptor: descriptor,
		trees:   [2]*sparseDisputeCommitment{oneTree, twoTree},
		matchID: itournament.MatchId{CommitmentOne: one, CommitmentTwo: two}, matchHash: crypto.Keccak256Hash(one[:], two[:])})
}

func (f *passiveDisputeFixture) record(tx *types.Transaction, err error) *types.Receipt {
	f.t.Helper()
	f.r.NoError(err, "send external participant transaction")
	f.r.NotNil(tx)
	ctx, cancel := context.WithTimeout(f.ctx, time.Minute)
	defer cancel()
	receipt := waitReceipt(ctx, f.t, f.client, tx)
	f.r.Equal(types.ReceiptStatusSuccessful, receipt.Status)
	f.receipts = append(f.receipts, receipt)
	return receipt
}

func (f *passiveDisputeFixture) mineTo(target uint64) {
	f.t.Helper()
	head, err := f.client.BlockNumber(f.ctx)
	f.r.NoError(err)
	if target <= head {
		return
	}
	f.r.LessOrEqual(target-head, uint64(maxBlocksToMine))
	f.r.NoError(anvilMine(f.ctx, int(target-head)), //nolint:gosec // Bounded by maxBlocksToMine above.
		"mine a bounded timeout or staging interval")
}

func (f *passiveDisputeFixture) stageAndAccept() *Epoch {
	f.t.Helper()
	epoch := f.epoch
	index := new(big.Int).SetUint64(epoch.Index)
	f.r.NotNil(epoch.IflagsYDataBlock)
	f.r.NotNil(epoch.HtifTohostDataBlock)
	f.r.NotNil(epoch.TxBufferDataBlock)
	leaf := func(data common.Hash, siblings []common.Hash) idaveconsensus.LeafProof {
		proof := make([][32]byte, len(siblings))
		for i, sibling := range siblings {
			proof[i] = sibling
		}
		return idaveconsensus.LeafProof{DataBlock: data, Siblings: proof}
	}
	proof := idaveconsensus.MachineValidityProof{
		IflagsYProof:    leaf(*epoch.IflagsYDataBlock, epoch.IflagsYProof),
		HtifTohostProof: leaf(*epoch.HtifTohostDataBlock, epoch.HtifTohostProof),
		TxBufferProof:   leaf(*epoch.TxBufferDataBlock, epoch.TxBufferProof),
	}
	tx, err := f.consensus.StageTournamentResult(f.actors[0], index, proof)
	stagedReceipt := f.record(tx, err)
	staged, stageBlock, err := waitForPRTStage(f.ctx, f.appName, epoch.Index, f.consensus)
	f.r.NoError(err)
	f.r.Equal(stagedReceipt.TxHash, *staged.StagedTransactionHash)
	f.r.Equal(stagedReceipt.BlockNumber.Uint64(), stageBlock)
	period, err := f.consensus.GetClaimStagingPeriod(&bind.CallOpts{Context: f.ctx})
	f.r.NoError(err)
	f.r.True(period.IsUint64())
	f.mineTo(stageBlock + period.Uint64())
	tx, err = f.consensus.AcceptStagedTournamentResult(f.actors[0], index)
	acceptedReceipt := f.record(tx, err)
	accepted, err := waitForEpochStatus(f.ctx, f.t, f.appName, epoch.Index, EpochStatus_ClaimAccepted)
	f.r.NoError(err)
	f.r.Equal(epoch.MachineHash, accepted.MachineHash)
	f.r.Equal(epoch.Commitment, accepted.Commitment)
	f.r.Equal(new(acceptedReceipt.TxHash), accepted.AcceptedTransactionHash)
	f.r.Equal(new(acceptedReceipt.BlockNumber.Uint64()), accepted.AcceptedAtBlock)
	var seal *idaveconsensus.IDaveConsensusEpochSealed
	for _, log := range acceptedReceipt.Logs {
		if log.Address == *tx.To() {
			if event, err := f.consensus.ParseEpochSealed(*log); err == nil {
				seal = event
				break
			}
		}
	}
	f.r.NotNil(seal, "acceptance must seal the successor")
	f.r.Equal(new(big.Int).SetUint64(epoch.Index+1), seal.EpochNumber)
	f.r.Equal(epoch.MachineHash, accepted.ChainMachineHash)
	f.r.Equal(epoch.TxBufferDataBlock, accepted.ChainOutputsRoot)
	f.r.Equal(new(common.Hash(seal.InitialMachineStateHash)), accepted.ChainMachineHash)
	f.r.Equal(new(common.Hash(seal.OutputsMerkleRoot)), accepted.ChainOutputsRoot)
	var app api.SingleResponse[*Application]
	f.r.NoError(f.rpc.Call(f.ctx, "cartesi_getApplication", api.GetApplicationParams{Application: f.appName}, &app))
	f.r.NotNil(app.Data)
	f.r.Equal(ApplicationStatus_OK, app.Data.Status, "an identical external winner must not cause divergence")
	f.r.True(app.Data.Enabled)
	return accepted
}
