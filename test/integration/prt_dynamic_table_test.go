// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	jsonrpcclient "github.com/cartesi/rollups-node/pkg/jsonrpc/client"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

const dynamicPayload = "factory table dispute"

type dynamicGame struct {
	*activeDispute
	collection *dynamicCollection
	trace      *dynamicDisputeTrace
	relays     []common.Address
	step       uint64
}

func newDynamicGame(t *testing.T, step uint64, dapp string, payloads []string, deploymentFlags ...string) *dynamicGame {
	t.Helper()
	if !isNodeSelfManaged() {
		t.Skip("dynamic table disputes need a test-managed node")
	}
	collection := startDynamicCollectionFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), passiveObserverTimeout)
	t.Cleanup(cancel)
	client := newIntegrationEthClient(ctx, t)
	t.Cleanup(client.Close)
	factoryAddress := deployTestPRTFactory(ctx, t, client,
		[]testTournamentLevel{{Log2Step: step, Height: 92 - step}, {Height: step}})
	setAnvilIntervalMining(ctx, t, 0)
	setAnvilAutomine(ctx, t, true)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		require.NoError(t, anvilRPC(cleanup, "evm_setAutomine", true))
		require.NoError(t, anvilRPC(cleanup, "evm_setIntervalMining", 1))
	})
	f := &passiveDisputeFixture{t: t, r: require.New(t), ctx: ctx, client: client,
		rpc:     jsonrpcclient.NewClient(jsonrpcAPIURL()),
		appName: uniqueAppName("prt-dynamic-table"), localWins: true}
	d := &activeDispute{passiveDisputeFixture: f}
	flags := []string{prtFlag, claimStagingPeriodFlag, "5", testPRTFactoryFlag, factoryAddress.Hex(), terminalFixtureSaltFlag, uniqueSalt()}
	deployedAddress, err := deployApplication(ctx, f.appName, dapp, append(flags, deploymentFlags...)...)
	f.r.NoError(err)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		f.r.NoError(disableApplication(cleanup, f.appName))
	})

	dsn, err := config.GetDatabaseConnection()
	f.r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	f.r.NoError(err)
	defer repo.Close()
	app, err := repo.GetApplication(ctx, f.appName)
	f.r.NoError(err)
	f.r.Equal(new(step), app.PRTRootLog2Step)
	f.appAddress = common.HexToAddress(deployedAddress)
	f.r.Equal(f.appAddress, app.IApplicationAddress)
	application, err := iapplication.NewIApplication(f.appAddress, client)
	f.r.NoError(err)
	consensusAddress, err := application.GetOutputsMerkleRootValidator(&bind.CallOpts{Context: ctx})
	f.r.NoError(err)
	f.r.Equal(consensusAddress, app.IConsensusAddress, "the registered consensus must match the application contract")
	f.consensus, err = idaveconsensus.NewIDaveConsensus(consensusAddress, client)
	f.r.NoError(err)
	d.rival = transactorForMnemonicIndex(ctx, t, client, passiveActorTwoIndex)
	d.r.NoError(anvilSetBalance(ctx, d.rival.From.Hex(), "0x3635c9adc5dea00000"))
	d.nodeSigner = dynamicPRTSigner(ctx, t, client)

	d.epoch0, err = waitForEpoch(ctx, t, f.appName, 0, hasDynamicCommitment)
	d.r.NoError(err)
	d.r.Equal(d.epoch0.InputIndexLowerBound, d.epoch0.InputIndexUpperBound)
	d.r.Equal(app.TemplateHash, *d.epoch0.MachineHash)
	d.r.NoError(anvilSetBalance(ctx, f.appAddress.Hex(), oneEtherWei))
	relays := make([]common.Address, 0, len(payloads))
	for i, payload := range payloads {
		index, _, relay := sendInputThroughRelay(ctx, t, f.appAddress, payload)
		d.r.EqualValues(i, index)
		relays = append(relays, relay)
	}
	emptyRoot, err := itournament.NewITournament(*d.epoch0.TournamentAddress, client)
	d.r.NoError(err)
	d.waitNodeJoined(emptyRoot, *d.epoch0.Commitment)
	opts := &bind.CallOpts{Context: ctx}
	emptyDescriptor, err := emptyRoot.TournamentDescriptor(opts)
	d.r.NoError(err)
	d.mineTo(emptyDescriptor.StartInstant + emptyDescriptor.Allowance)
	_, staged, err := waitForPRTStage(ctx, f.appName, 0, f.consensus)
	d.r.NoError(err)
	period, err := f.consensus.GetClaimStagingPeriod(opts)
	d.r.NoError(err)
	d.r.True(period.IsUint64())
	d.mineTo(staged + period.Uint64())
	_, err = waitForEpochStatus(ctx, t, f.appName, 0, model.EpochStatus_ClaimAccepted)
	d.r.NoError(err)

	d.epoch, err = waitForEpoch(ctx, t, f.appName, 1, hasDynamicCommitment)
	d.r.NoError(err)
	head, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	seals, err := f.consensus.FilterEpochSealed(&bind.FilterOpts{Context: ctx, Start: staged, End: &head}, []*big.Int{big.NewInt(1)})
	d.r.NoError(err)
	defer func() { d.r.NoError(seals.Close()) }()
	d.r.True(seals.Next(), "the chain must seal epoch 1")
	seal := *seals.Event
	d.r.False(seals.Next(), "epoch 1 must have exactly one seal")
	d.r.NoError(seals.Error())
	d.r.True(seal.InputIndexLowerBound.IsUint64())
	d.r.True(seal.InputIndexUpperBound.IsUint64())
	lower, upper := seal.InputIndexLowerBound.Uint64(), seal.InputIndexUpperBound.Uint64()
	d.r.Zero(lower)
	d.r.Equal(uint64(len(payloads)), upper)
	d.r.Equal(lower, d.epoch.InputIndexLowerBound)
	d.r.Equal(upper, d.epoch.InputIndexUpperBound)
	d.r.Equal(seal.Tournament, *d.epoch.TournamentAddress)
	rawInputs := make([][]byte, len(payloads))
	for i := range payloads {
		input, err := repo.GetInput(ctx, f.appName, uint64(i))
		d.r.NoError(err)
		d.r.NotNil(input)
		rawInputs[i] = input.RawData
	}
	trace := readDynamicDisputeTrace(t, dapp, rawInputs, step)
	d.r.Equal(*d.epoch.Commitment, trace.HonestRoot(), "independent root must match before introducing the divergence")
	d.r.Equal(*d.epoch.MachineHash, trace.FinalState)
	return &dynamicGame{activeDispute: d, collection: collection, trace: trace, relays: relays, step: step}
}

func dynamicPRTSigner(ctx context.Context, t testing.TB, client *ethclient.Client) common.Address {
	t.Helper()
	fallback, declared := config.DeclaredDefault(config.PRT_AUTH_MNEMONIC_ACCOUNT_INDEX)
	require.True(t, declared, "the test and managed node need the same signer default")
	index, err := config.ToRedactedUint32FromString(envOrDefault(config.PRT_AUTH_MNEMONIC_ACCOUNT_INDEX, fallback))
	require.NoError(t, err)
	return transactorForMnemonicIndex(ctx, t, client, index.Value).From
}

func hasDynamicCommitment(e *model.Epoch) bool {
	return e.Commitment != nil && e.MachineHash != nil && e.TournamentAddress != nil
}

func (d *dynamicGame) requireDynamicJoinOrder(tournament *itournament.ITournament, from uint64, node, rival common.Hash) {
	d.t.Helper()
	head, err := d.client.BlockNumber(d.ctx)
	d.r.NoError(err)
	joins, err := tournament.FilterCommitmentJoined(&bind.FilterOpts{Context: d.ctx, Start: from, End: &head}, nil, nil)
	d.r.NoError(err)
	defer func() { d.r.NoError(joins.Close()) }()
	d.r.True(joins.Next(), "the node must join first")
	d.r.Equal(node, common.Hash(joins.Event.Commitment))
	d.r.Equal(d.nodeSigner, joins.Event.Submitter)
	d.r.True(joins.Next(), "the rival must join second")
	d.r.Equal(rival, common.Hash(joins.Event.Commitment))
	d.r.Equal(d.rival.From, joins.Event.Submitter)
	d.r.False(joins.Next(), "there must be only two joins")
	d.r.NoError(joins.Error())
}

type dynamicRival struct {
	tree     *dynamicDisputeTree
	height   uint64
	position uint64
	initial  common.Hash
}

func (d dynamicRival) pairAt(position, height uint64) (common.Hash, common.Hash) {
	return d.tree.pairAt(position, height)
}

func (d dynamicRival) agree() (common.Hash, []common.Hash) {
	if d.position == 0 {
		return d.initial, nil
	}
	return d.tree.proof(d.position - 1)
}

func (d dynamicRival) leafProof() (common.Hash, []common.Hash) {
	return d.tree.proof((uint64(1) << d.height) - 1)
}

func (d dynamicRival) root() common.Hash { return d.tree.root() }

func (d dynamicRival) treeHeight() uint64 { return d.height }

func (d *dynamicGame) play(oracle dynamicDisputeOracle, restart bool) {
	d.t.Helper()
	rootAddress := *d.epoch.TournamentAddress
	root, err := itournament.NewITournament(rootAddress, d.client)
	d.r.NoError(err)
	d.waitNodeJoined(root, *d.epoch.Commitment)
	rootTree := dynamicRival{oracle.Root, 92 - d.step, oracle.RootPosition, d.trace.Initial}
	rivalRoot := rivalJoin(d.passiveDisputeFixture, root, d.rival, rootTree)
	d.requireDynamicJoinOrder(root, d.epoch.LastBlock, *d.epoch.Commitment, rivalRoot)
	rootID := d.matchWithNodeFirst(rootAddress, *d.epoch.Commitment, rivalRoot)
	setAnvilIntervalMining(d.ctx, d.t, 1)
	d.rivalPlay(root, rootAddress, rootID, true, rootTree, nil)

	rootMatch := d.matchView(rootAddress, rootID)
	d.r.Equal(model.MatchPhaseSealed, rootMatch.Phase, "read position before return removes the root match")
	d.r.NotNil(rootMatch.Sealed)
	d.r.True(rootMatch.Sealed.DivergencePosition.IsUint64())
	d.r.Equal(oracle.RootPosition, rootMatch.Sealed.DivergencePosition.Uint64())
	d.r.Equal(oracle.ChildInitial, rootMatch.Sealed.AgreeState)
	innerEvents, err := root.FilterNewInnerTournament(&bind.FilterOpts{Context: d.ctx, Start: d.epoch.LastBlock},
		[][32]byte{dynamicMatchID(rootID)}, nil)
	d.r.NoError(err)
	defer func() { d.r.NoError(innerEvents.Close()) }()
	d.r.True(innerEvents.Next())
	inner := *innerEvents.Event
	d.r.False(innerEvents.Next())
	d.r.NoError(innerEvents.Error())
	d.r.Zero(oracle.ChildBase.Cmp(inner.Descriptor.BaseCycle))
	d.r.Equal(oracle.ChildFinal, common.Hash(inner.ContestedFinalStateOne))
	d.r.Equal(oracle.ChildInitial, common.Hash(inner.Descriptor.InitialHash))
	// The player at (height − 1) % 2 seals, with the node as commitment one.
	// The root height 92 − step and the child height step have the parity of
	// step, so the node seals both matches when step is odd.
	sealer := d.rival.From
	if d.step%2 == 1 {
		sealer = d.nodeSigner
	}
	d.assertDynamicSender(inner.Raw.TxHash, sealer, "sealInnerMatchAndCreateInnerTournament")

	child, err := itournament.NewITournament(inner.ChildTournament, d.client)
	d.r.NoError(err)
	var nodeChild common.Hash
	d.r.NoError(pollUntil(d.ctx, passiveObserverPoll, func() (bool, error) {
		standing, err := child.TournamentStanding(&bind.CallOpts{Context: d.ctx})
		if err == nil && standing.HasCandidate {
			nodeChild = common.Hash(standing.Candidate)
		}
		return nodeChild != (common.Hash{}), err
	}), "node must join the leaf tournament before the rival")
	nodeStanding, err := child.CommitmentStanding(&bind.CallOpts{Context: d.ctx}, nodeChild)
	d.r.NoError(err)
	d.r.True(nodeStanding.Joined)
	d.r.Equal(d.nodeSigner, nodeStanding.Claimer, "the node signer must be the child's first claimer")
	prep, found := d.nodeLogLine(d.childCollectionEndPattern(inner.ChildTournament))
	d.r.True(found, "record the real collection duration")
	d.t.Logf("step %d, collection %s", d.step, prep)
	if restart {
		d.restartFromStoredChild(oracle, nodeChild)
	}
	joinBlock, err := d.client.BlockNumber(d.ctx)
	d.r.NoError(err)
	childTree := dynamicRival{oracle.Child, d.step, oracle.LeafPosition, oracle.ChildInitial}
	rivalChild := rivalJoin(d.passiveDisputeFixture, child, d.rival, childTree)
	d.requireDynamicJoinOrder(child, inner.Raw.BlockNumber, nodeChild, rivalChild)
	childID := d.matchWithNodeFirst(inner.ChildTournament, nodeChild, rivalChild)
	if restart {
		d.requireFirstStoredAdvance(inner.ChildTournament, childID, oracle, joinBlock)
	}
	d.rivalPlay(child, inner.ChildTournament, childID, false, childTree, nil)

	seals, err := child.FilterLeafMatchSealed(&bind.FilterOpts{Context: d.ctx, Start: joinBlock}, [][32]byte{dynamicMatchID(childID)})
	d.r.NoError(err)
	defer func() { d.r.NoError(seals.Close()) }()
	d.r.True(seals.Next())
	seal := *seals.Event
	d.r.True(seal.DivergencePosition.IsUint64())
	d.r.Equal(oracle.LeafPosition, seal.DivergencePosition.Uint64())
	d.r.False(seals.Next())
	d.r.NoError(seals.Error())
	sealReceipt := d.assertDynamicSender(seal.Raw.TxHash, sealer, "sealLeafMatch")
	var checked bool
	for _, log := range sealReceipt.Logs {
		if log.Address == inner.ChildTournament && log.Index == seal.Raw.Index {
			event, err := child.ParseLeafMatchSealed(*log)
			d.r.NoError(err)
			d.r.Equal(dynamicMatchID(childID), event.MatchIdHash)
			d.r.True(event.DivergencePosition.IsUint64())
			d.r.Equal(oracle.LeafPosition, event.DivergencePosition.Uint64())
			checked = true
		}
	}
	d.r.True(checked, "the leaf position must come from the seal receipt")

	d.finishWonLeafDispute(root, rootAddress, rootID, child, inner.ChildTournament, joinBlock)
	d.assertDynamicDeletion(child, joinBlock, childID, 0, "winLeafMatch")             // STEP
	d.assertDynamicDeletion(root, d.epoch.LastBlock, rootID, 2, "winInnerTournament") // CHILD_TOURNAMENT
	if oracle.MCycle == 0 && oracle.UCycle == 0 {
		d.requireDynamicOpeningWitness(inner.ChildTournament, childID, joinBlock, d.trace.rawInputs[oracle.InputIndex])
	}
	d.logDynamicCollectionTimes(oracle)
}

func dynamicMatchID(id itournament.MatchId) [32]byte {
	return crypto.Keccak256Hash(id.CommitmentOne[:], id.CommitmentTwo[:])
}

func (d *dynamicGame) assertDynamicDeletion(
	tournament *itournament.ITournament, from uint64, id itournament.MatchId, reason uint8, method string,
) {
	d.t.Helper()
	outcomes, err := tournament.FilterMatchDeleted(&bind.FilterOpts{Context: d.ctx, Start: from}, [][32]byte{dynamicMatchID(id)}, nil, nil)
	d.r.NoError(err)
	defer func() { d.r.NoError(outcomes.Close()) }()
	d.r.True(outcomes.Next())
	ev := *outcomes.Event
	d.r.Equal(reason, ev.Reason, "a timeout must never win a dynamic-table match")
	d.r.Equal(uint8(1), ev.WinnerCommitment)
	d.r.Equal(id.CommitmentOne, ev.One)
	d.r.Equal(id.CommitmentTwo, ev.Two)
	d.r.False(outcomes.Next())
	d.r.NoError(outcomes.Error())
	var sender common.Address
	if method == "winLeafMatch" {
		sender = d.nodeSigner
	}
	d.assertDynamicSender(ev.Raw.TxHash, sender, method)
}

func (d *dynamicGame) assertDynamicSender(hash common.Hash, sender common.Address, method string) *types.Receipt {
	d.t.Helper()
	meta, err := itournament.ITournamentMetaData.GetAbi()
	d.r.NoError(err)
	tx, pending, err := d.client.TransactionByHash(d.ctx, hash)
	d.r.NoError(err)
	d.r.False(pending)
	d.r.True(bytes.HasPrefix(tx.Data(), meta.Methods[method].ID), "need receipt for %s", method)
	actual, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
	d.r.NoError(err)
	if sender != (common.Address{}) {
		d.r.Equal(sender, actual)
	}
	receipt, err := d.client.TransactionReceipt(d.ctx, hash)
	d.r.NoError(err)
	d.r.Equal(types.ReceiptStatusSuccessful, receipt.Status)
	return receipt
}

func TestPrtDynamicTableWinsAndAccepts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target dynamicDisputeTarget
	}{
		{"interior yield", dynamicInteriorYield},
		{"CMIO opening", dynamicFirstStep},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDynamicGame(t, 30, envOrDefault("CARTESI_TEST_REPORT_ECHO_DAPP_PATH", "applications/report-echo-dapp"),
				[]string{dynamicPayload})
			oracle := d.trace.Dispute(t, 0, tc.target)
			if tc.target == dynamicInteriorYield {
				d.r.True(oracle.ChildHasAutomaticYield)
			}
			d.play(oracle, false)
		})
	}
}

func TestPrtDynamicTableRestartsFromFullRow(t *testing.T) {
	d := newDynamicGame(t, 30, envOrDefault("CARTESI_TEST_REPORT_ECHO_DAPP_PATH", "applications/report-echo-dapp"),
		[]string{dynamicPayload})
	d.play(d.trace.Dispute(t, 0, dynamicInteriorYield), true)
}

func TestPrtDynamicTableRestartsFromShortRow(t *testing.T) {
	// Register a capped increment and a ten-second increment deadline for the replay after restart.
	params := machine.DefaultConfig("").ExecutionParameters
	params.SnapshotGapInputs = model.PrtDefaultSnapshotGapInputs
	params.AdvanceIncCycles = 1 << 24
	params.AdvanceIncDeadline = 10 * time.Second
	params.MaxConcurrentInspects = 1
	raw, err := json.Marshal(&params)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "execution-parameters.json")
	require.NoError(t, os.WriteFile(path, raw, 0600))
	d := newDynamicGame(t, 29, envOrDefault("CARTESI_TEST_REPORT_ECHO_DAPP_PATH", "applications/report-echo-dapp"),
		[]string{dynamicPayload}, "--execution-parameters-file", path)
	dump, err := runCLI(d.ctx, "app", "execution-parameters", "dump", d.appName)
	d.r.NoError(err)
	var registered model.ExecutionParameters
	d.r.NoError(json.Unmarshal([]byte(dump), &registered))
	d.r.Equal(params.AdvanceIncCycles, registered.AdvanceIncCycles)
	d.r.Equal(params.AdvanceIncDeadline, registered.AdvanceIncDeadline)

	input, err := readInput(d.ctx, d.appName, 0)
	d.r.NoError(err)
	d.r.Equal(model.InputCompletionStatus_Accepted, input.Status)

	// Start the root dispute after the restart so it reopens a bundle from
	// the input the Advancer had already accepted.
	d.restartCollectionNode()
	t.Logf("step %d: restarted after accepting input 0 with advance increment %d and deadline %s",
		d.step, registered.AdvanceIncCycles, registered.AdvanceIncDeadline)
	d.play(d.trace.Dispute(t, 0, dynamicInteriorYield), true)
}
