// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package prt

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"maps"
	"math"
	"math/big"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/appstatus"
	"github.com/cartesi/rollups-node/internal/evmreader"
	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/cartesistatetransition"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveappfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/iinputbox"
	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Run the dispute cases on an isolated alpha.6 Anvil with --prune-history 4096
// to retain the historical states required by the count and proof checks.
func TestAnvilPRTDefendsTrueRootWithLeafProof(t *testing.T) {
	anvilDefendTrueRoot(t, anvilEmptyEpoch)
}

func TestAnvilPRTDefendsNonemptyRootWithLeafProof(t *testing.T) {
	anvilDefendTrueRoot(t, anvilInputEpoch)
}

func TestAnvilPRTTimeoutSurvivesColdReplayRestart(t *testing.T) {
	anvilDefendTrueRoot(t, anvilColdTimeout)
}

func TestAnvilPRTDefendsSecondCommitmentWithInteriorProof(t *testing.T) {
	anvilDefendTrueRoot(t, anvilAgreedPrefix)
}

func TestAnvilPRTDefendsCommitmentsJoinedByAnotherAddress(t *testing.T) {
	anvilDefendTrueRoot(t, anvilCopiedJoins)
}

func TestAnvilPRTDefendsExistingCommitmentAfterForeclosure(t *testing.T) {
	anvilDefendTrueRoot(t, anvilForeclosed)
}

func TestAnvilPRTDefendsExceptionAndUnexecutedSuffix(t *testing.T) {
	anvilDefendTrueRoot(t, anvilStoppedEpoch)
}

func TestAnvilPRTDefendsAfterProcessRestart(t *testing.T) {
	anvilDefendTrueRoot(t, anvilProcessRestart)
}

func TestAnvilPRTDefendsFromReadOnlySnapshot(t *testing.T) {
	anvilDefendTrueRoot(t, anvilReadOnlySnapshot)
}

func TestAnvilPRTUrgentJoinResumesPendingStage(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	chain := newAnvilDefenseChain(ctx, t, false)
	client := chain.client
	f := newDeliveryFixture(t)
	deployed := prepareAnvilDefenseApp(t, "urgent join", emulator.ManualYieldReasonAccepted)
	maintenance, stageEpoch := prepareAnvilMaintenance(ctx, t, client, chain.factory, chain.signer, f,
		deployed.path, deployed.initial)
	deployed = deployAnvilDefenseApp(ctx, t, chain, deployed, false)

	consensus, err := NewDaveConsensusAdapter(deployed.consensus, client)
	require.NoError(t, err)
	sealed, err := consensus.GetCurrentSealedEpoch(&bind.CallOpts{Context: ctx})
	require.NoError(t, err)
	require.Equal(t, sealed.InputIndexLowerBound, sealed.InputIndexUpperBound)
	urgent, joinEpoch := *maintenance, *stageEpoch
	urgent.ID, urgent.Name = maintenance.ID+1, deployed.name
	urgent.IApplicationAddress, urgent.IConsensusAddress = deployed.address, deployed.consensus
	joinEpoch.ApplicationID, joinEpoch.Index, joinEpoch.LastBlock = urgent.ID, sealed.EpochNumber, deployed.seal.BlockNumber.Uint64()
	joinEpoch.InputIndexLowerBound, joinEpoch.InputIndexUpperBound = sealed.InputIndexLowerBound, sealed.InputIndexUpperBound
	joinEpoch.TournamentAddress = &sealed.Tournament

	f.repo.apps, f.repo.signer = nil, chain.signer.From
	f.d.client, f.d.adapterFactory, f.d.defaultBlock = client, NewDefaultAdapterFactory(client), model.DefaultBlock_Latest
	f.d.txOptsFactory = ethutil.NewStaticTransactOptsFactory(chain.signer)
	backend := &joinRevertBackend{joinGasBackend: &joinGasBackend{ProtectedClient: txsender.ProtectedClient{Client: client}}}
	f.d.deliveryBackend = backend
	f.d.sender, err = txsender.New[actionID](backend, f.d.txOptsFactory, chain.chainID.Uint64(), txsender.Policy{},
		f.d.guardPublication, f.d.Logger)
	require.NoError(t, err)
	f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, mock.Anything).Return((*uint64)(nil), nil).Maybe()
	admit := func(app *model.Application, epoch *model.Epoch) {
		f.repo.apps = append(f.repo.apps, app)
		f.repo.On("GetEpoch", mock.Anything, app.IApplicationAddress.Hex(), epoch.Index).Return(epoch, nil)
		head := anvilDisputeHead(ctx, t, client)
		admitAnvilDeployment(ctx, t, f, app, head)
		f.repo.publishRoot(app, epoch, head.Number)
	}
	admit(maintenance, stageEpoch)

	require.NoError(t, client.Client().CallContext(ctx, nil, "evm_setAutomine", false))
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		require.NoError(t, client.Client().CallContext(cleanup, nil, "evm_setAutomine", true))
	})
	require.NoError(t, f.d.tick(ctx))
	require.Len(t, backend.publications, 1)
	stage := backend.publications[0]
	require.Equal(t, &maintenance.IConsensusAddress, stage.To())
	daveABI, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(stage.Data()), 4)
	require.Equal(t, daveABI.Methods["stageTournamentResult"].ID, stage.Data()[:4])
	_, pending, err := client.TransactionByHash(ctx, stage.Hash())
	require.NoError(t, err)
	require.True(t, pending)

	admit(&urgent, &joinEpoch)
	require.NoError(t, f.d.tick(ctx))
	require.Len(t, backend.publications, 2)
	join := backend.publications[1]
	require.Equal(t, joinEpoch.TournamentAddress, join.To())
	require.Equal(t, stage.Nonce(), join.Nonce())
	require.NoError(t, client.Client().CallContext(ctx, nil, "evm_mine"))
	anvilDisputeMined(ctx, t, client, join)
	_, err = client.TransactionReceipt(ctx, stage.Hash())
	require.ErrorIs(t, err, ethereum.NotFound)
	nonce, err := client.NonceAt(ctx, chain.signer.From, nil)
	require.NoError(t, err)
	require.Equal(t, stage.Nonce()+1, nonce)
	root, err := NewITournamentAdapter(sealed.Tournament, client)
	require.NoError(t, err)
	standing, err := root.CommitmentStanding(&bind.CallOpts{Context: ctx}, *joinEpoch.Commitment)
	require.NoError(t, err)
	require.True(t, standing.Joined)
	require.Equal(t, *joinEpoch.MachineHash, standing.FinalState)

	require.NoError(t, f.d.tick(ctx))
	require.Len(t, backend.publications, 3)
	retried := backend.publications[2]
	require.Equal(t, nonce, retried.Nonce())
	require.Equal(t, stage.To(), retried.To())
	require.Equal(t, stage.Data(), retried.Data())
	require.Equal(t, stage.Value(), retried.Value())
	require.NoError(t, client.Client().CallContext(ctx, nil, "evm_mine"))
	anvilDisputeMined(ctx, t, client, retried)
}

type anvilDisputeCase int

const (
	anvilEmptyEpoch anvilDisputeCase = iota
	anvilInputEpoch
	anvilColdTimeout
	anvilAgreedPrefix
	anvilForeclosed
	anvilStoppedEpoch
	anvilProcessRestart
	anvilPairedLeaf
	anvilCopiedJoins
	anvilReadOnlySnapshot
	anvilWrongSnapshotRestart
)

type anvilDefenseChain struct {
	client  *ethclient.Client
	signer  *bind.TransactOpts
	chainID *big.Int
	key     string
	factory *idaveappfactory.IDaveAppFactory

	checkRootDefense func(*delivery, *itournament.ITournament, common.Address, *bind.TransactOpts, itournament.MatchId, common.Hash)
	// checkLeafProof receives the mined winLeafMatch of the node and the disputed input.
	checkLeafProof func(*types.Transaction, *model.Input)
}

type anvilDefenseApp struct {
	name, path         string
	initial            common.Hash
	address, consensus common.Address
	seal               *types.Receipt
	payload            string // The disputed input. Empty selects a short text.
}

func newAnvilDefenseChain(ctx context.Context, t *testing.T, subprocess bool) *anvilDefenseChain {
	t.Helper()
	if os.Getenv("CARTESI_PRT_ANVIL_TEST") != "1" {
		t.Skip("set CARTESI_PRT_ANVIL_TEST=1 for the alpha.6 dispute fixture")
	}
	client, signer, chainID := prtCapacityChain(ctx, t)
	var key string
	if subprocess {
		privateKey, err := crypto.GenerateKey()
		require.NoError(t, err)
		signer, err = bind.NewKeyedTransactorWithChainID(privateKey, chainID)
		require.NoError(t, err)
		signer.Context = ctx
		key = hex.EncodeToString(crypto.FromECDSA(privateKey))
		require.NoError(t, client.Client().CallContext(ctx, nil, "anvil_setBalance", signer.From, "0x56bc75e2d63100000"))
	}
	var snapshotID string
	require.NoError(t, client.Client().CallContext(ctx, &snapshotID, "evm_snapshot"))
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		var reverted bool
		require.NoError(t, client.Client().CallContext(cleanup, &reverted, "evm_revert", snapshotID))
		require.True(t, reverted)
	})
	factoryAddress := common.HexToAddress(os.Getenv("CARTESI_CONTRACTS_DAVE_APP_FACTORY_ADDRESS"))
	require.NotEqual(t, common.Address{}, factoryAddress)
	factory, err := idaveappfactory.NewIDaveAppFactory(factoryAddress, client)
	require.NoError(t, err)
	return &anvilDefenseChain{client: client, signer: signer, chainID: chainID, key: key, factory: factory}
}

func prepareAnvilDefenseApp(t *testing.T, name string, reason emulator.CmioYieldReason) anvilDefenseApp {
	t.Helper()
	path, initial := storeDisputeAnvilMachine(t, reason, 0)
	return anvilDefenseApp{name: name, path: path, initial: initial}
}

func deployAnvilDefenseApp(ctx context.Context, t *testing.T, chain *anvilDefenseChain, app anvilDefenseApp,
	foreclosed bool,
) anvilDefenseApp {
	t.Helper()
	salt := crypto.Keccak256Hash(chain.signer.From.Bytes(), []byte(app.name))
	staging := big.NewInt(1)
	withdrawal := idaveappfactory.WithdrawalConfig{}
	if foreclosed {
		withdrawal.Guardian = chain.signer.From
	}
	opts := &bind.CallOpts{Context: ctx}
	addresses, err := chain.factory.CalculateDaveAppAddress(opts, app.initial, staging, chain.signer.From, nil, withdrawal, salt)
	require.NoError(t, err)
	tx, err := chain.factory.NewDaveApp(chain.signer, app.initial, staging, chain.signer.From, nil, withdrawal, salt)
	require.NoError(t, err)
	app.address, app.consensus = addresses.AppContractAddress, addresses.DaveConsensusAddress
	app.seal = anvilDisputeMined(ctx, t, chain.client, tx)
	return app
}

func anvilDefendTrueRoot(t *testing.T, scenario anvilDisputeCase) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	process := scenario == anvilProcessRestart || scenario == anvilReadOnlySnapshot || scenario == anvilWrongSnapshotRestart
	chain := newAnvilDefenseChain(ctx, t, process)
	reason := emulator.ManualYieldReasonAccepted
	if scenario == anvilStoppedEpoch {
		reason = emulator.ManualYieldReasonException
	}
	app := prepareAnvilDefenseApp(t, "prt-app", reason)
	if scenario != anvilColdTimeout {
		app = deployAnvilDefenseApp(ctx, t, chain, app, scenario == anvilForeclosed)
	}
	var repo repository.Repository
	var dsn string
	if process {
		repo, dsn = newAnvilPRTRepository(ctx, t)
	}
	playAnvilDefense(ctx, t, chain, app, scenario, repo, dsn)
}

func playAnvilDefense(ctx context.Context, t *testing.T, chain *anvilDefenseChain, deployed anvilDefenseApp,
	scenario anvilDisputeCase, processRepo repository.Repository, processDSN string,
) anvilSealedLeaf {
	t.Helper()
	restart := scenario == anvilProcessRestart
	wrongSnapshotRestart := scenario == anvilWrongSnapshotRestart
	withSnapshot := scenario == anvilReadOnlySnapshot || wrongSnapshotRestart
	paired := scenario == anvilPairedLeaf
	copied := scenario == anvilCopiedJoins
	withInput := scenario != anvilEmptyEpoch && !restart && !paired
	coldTimeout := scenario == anvilColdTimeout
	agreedPrefix := scenario == anvilAgreedPrefix
	foreclosed := scenario == anvilForeclosed
	stopped := scenario == anvilStoppedEpoch
	client, ours, chainID := chain.client, chain.signer, chain.chainID
	path, initial := deployed.path, deployed.initial
	peer := joinGasSigner(ctx, t, client)
	var copier *bind.TransactOpts
	if copied {
		copier = joinGasSigner(ctx, t, client)
		require.NotEqual(t, ours.From, copier.From)
		require.NotEqual(t, peer.From, copier.From)
	}
	f := newDeliveryFixture(t)
	f.app.Name = deployed.name
	f.d.pollInterval = 5 * time.Second
	var maintenanceApp *model.Application
	var maintenanceEpoch *model.Epoch
	if coldTimeout {
		f.app.ID, f.epoch.ApplicationID = 20, 20
		maintenanceApp, maintenanceEpoch = prepareAnvilMaintenance(ctx, t, client, chain.factory, ours, f, path, initial)
		// Maintenance advances the chain past its root join deadline. Deploy
		// the contested application after that so its initial join can fit.
		deployed = deployAnvilDefenseApp(ctx, t, chain, deployed, false)
	}
	opts := &bind.CallOpts{Context: ctx}
	consensus, err := NewDaveConsensusAdapter(deployed.consensus, client)
	require.NoError(t, err)
	sealed, err := consensus.GetCurrentSealedEpoch(opts)
	require.NoError(t, err)
	sealReceipt := deployed.seal
	inputCount := uint64(0)
	var input, suffix *model.Input
	finalState := initial
	var stateRows disputeHashRows
	if withInput {
		input, stateRows, finalState = prepareAnvilDisputeInput(ctx, t, client, ours, deployed.address, path, initial,
			cmp.Or(deployed.payload, "anvil dispute input"), stopped)
		inputCount = 1
		if stopped {
			suffix = addAnvilDisputeInput(ctx, t, client, ours, deployed.address, "not executed after exception")
			suffix.Status, suffix.MachineHash = model.InputCompletionStatus_NotExecuted, &finalState
			stateRows = append(stateRows, model.EpochStateHash{
				Index: stateRows[0].Index + 1, InputIndex: suffix.Index,
				MachineHash: model.FinalStateEntry(finalState, canonicalBundleHeight), Repetitions: model.InputHashCollectionCapacity,
			})
			inputCount++
		}
		sealReceipt = advanceAnvilDisputeEpoch(ctx, t, client, ours, deployed.consensus, sealed.Tournament, path, initial)
		sealed, err = consensus.GetCurrentSealedEpoch(opts)
		require.NoError(t, err)
	}
	require.Equal(t, inputCount, sealed.InputIndexUpperBound-sealed.InputIndexLowerBound)
	f.app.IApplicationAddress, f.app.IConsensusAddress = deployed.address, deployed.consensus
	f.app.TemplateURI, f.app.TemplateHash = path, initial
	f.app.ExecutionParameters = machine.DefaultConfig(path).ExecutionParameters
	f.epoch.Index, f.epoch.LastBlock = sealed.EpochNumber, sealReceipt.BlockNumber.Uint64()
	f.epoch.InputIndexLowerBound, f.epoch.InputIndexUpperBound = sealed.InputIndexLowerBound, sealed.InputIndexUpperBound
	f.epoch.TournamentAddress = &sealed.Tournament
	if stopped {
		require.Equal(t, uint64(1), suffix.Index)
		kind, terminal := input.Status.TerminalApplicationStatus()
		require.True(t, terminal)
		f.app.Status = kind
		f.app.MachineStop = &model.ApplicationProblem{EpochIndex: f.epoch.Index, InputIndex: &input.Index, Kind: kind}
		f.epoch.MachineStopped = true
		f.repo.problems = map[int64]*model.ApplicationProblem{f.app.ID: f.app.MachineStop}
		suffix.EpochApplicationID, suffix.EpochIndex = f.app.ID, f.epoch.Index
	}
	validity := anvilDisputeStateProof(ctx, t, path, initial, input)
	require.Equal(t, finalState, validity.MachineHash)
	applyPRTStateProof(f.epoch, validity)
	tree := merkle.TreeLeaf(finalState).Iterated(canonicalRootHeight)
	proof, err := tree.ProveLast()
	require.NoError(t, err)
	f.epoch.Commitment, f.epoch.CommitmentProof = &tree.RootHash, proof.Siblings
	var snapshotPath string
	if processRepo != nil {
		registerAnvilProcessApp(ctx, t, processRepo, f, chainID.Uint64(), ours.From)
		if withSnapshot {
			snapshotPath = storeAnvilReadOnlySnapshot(ctx, t, processRepo, f, input, validity)
		} else {
			storeAnvilProcessEpoch(ctx, t, processRepo, f, nil, validity, "")
		}
	}
	f.repo.signer, f.repo.publishedRoots = ours.From, nil
	appAddress := f.app.IApplicationAddress.Hex()
	f.repo.On("GetEpoch", mock.Anything, appAddress, f.epoch.Index).Return(f.epoch, nil)
	if input != nil {
		input.EpochApplicationID, input.EpochIndex = f.app.ID, f.epoch.Index
		f.repo.On("GetInput", mock.Anything, appAddress, input.Index).Return(input, nil)
	}
	if suffix != nil {
		f.repo.On("GetInput", mock.Anything, appAddress, suffix.Index).Return(suffix, nil)
	}
	f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, mock.Anything).Return((*uint64)(nil), nil)
	observed := &anvilDisputeRepository{deliveryRepoFake: f.repo, batches: make(map[common.Address]*repository.TournamentEventBatch)}
	if coldTimeout {
		observed.health = newAnvilDisputeHealth(ctx, t, f.app)
	}
	f.d.repository = observed
	f.d.rootSamples = observed
	observed.samples = make(map[repository.RootSampleKey][]byte)
	f.d.childOpenings, f.d.childAttempts, f.d.childArtifacts = observed, observed, observed
	observed.collections = make(map[repository.ChildOpeningKey]repository.ChildCollection)
	observed.periods = make(map[repository.ChildOpeningKey]map[uint64][]byte)
	var logs bytes.Buffer
	defer func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	}()
	log := slog.New(slog.NewTextHandler(&logs, nil))
	f.d.Logger = log
	f.d.client, f.d.adapterFactory, f.d.defaultBlock = client, NewDefaultAdapterFactory(client), model.DefaultBlock_Latest
	admitAnvilDeployment(ctx, t, f, f.app, anvilDisputeHead(ctx, t, client))
	f.d.txOptsFactory = ethutil.NewStaticTransactOptsFactory(ours)
	backend := &joinRevertBackend{joinGasBackend: &joinGasBackend{ProtectedClient: txsender.ProtectedClient{Client: client}}}
	f.d.deliveryBackend = backend
	f.d.sender, err = txsender.New[actionID](backend, f.d.txOptsFactory, chainID.Uint64(), txsender.Policy{},
		f.d.guardPublication, log)
	require.NoError(t, err)
	private := new(machine.PrivateReplay)
	f.d.disputeWorker = &disputeWorker{logger: log, runtime: private}
	f.d.storedDisputeWorker = &disputeWorker{logger: log}
	t.Cleanup(func() {
		require.NoError(t, f.d.disputeWorker.stop())
		require.NoError(t, f.d.storedDisputeWorker.stop())
	})
	f.d.disputeRows = stateRows
	loader := anvilTemplateLoader{snapshot.NewPrivateLoader(nil, "", log, private)}
	f.d.disputeReplay = &disputeReplay{inputs: f.repo, loader: loader, logger: log}
	published, err := f.d.readRecentRoot(ctx, f.app, f.epoch, consensus, anvilDisputeHead(ctx, t, client), txsender.BlockRef{})
	require.NoError(t, err)
	f.repo.publishedRoots = map[string]*model.Tournament{appAddress + sealed.Tournament.Hex(): published.batch.Tournament}
	root, err := itournament.NewITournament(sealed.Tournament, client)
	require.NoError(t, err)

	wrong := common.HexToHash("0xdead")
	wrong = crypto.Keccak256Hash(wrong[:], initial[:])
	if copied {
		anvilJoinDisputeTree(ctx, t, client, root, copier, tree)
		local, err := root.CommitmentStanding(opts, tree.RootHash)
		require.NoError(t, err)
		require.Equal(t, copier.From, local.Claimer)
	}
	var rootPair itournament.MatchId
	if coldTimeout {
		// The root is ready to join. Keep the fixture FAILED for one pass to
		// prove the health gate before creating the existing obligation.
		observed.health.set(ctx, t, f.app, true, model.ApplicationStatus_Failed)
		requireAnvilNoNewSettlement(ctx, t, f.d, backend, f.app, sealed.Tournament)
		absent, err := root.CommitmentStanding(opts, tree.RootHash)
		require.NoError(t, err)
		require.False(t, absent.Joined)
		observed.health.set(ctx, t, f.app, true, model.ApplicationStatus_OK)
	}
	failedPublications := 0
	if agreedPrefix || withSnapshot {
		peerTree := anvilDisputePrefixTree(finalState, wrong, canonicalRootHeight)
		if withSnapshot {
			// The disagreement is in epoch padding, after the registered input boundary.
			half := uint64(canonicalRootHeight - 1)
			peerTree = merkle.TreeLeaf(finalState).Iterated(half).Join(merkle.TreeLeaf(wrong).Iterated(half))
		}
		anvilJoinDisputeTree(ctx, t, client, root, peer, peerTree)
		rootPair = itournament.MatchId{CommitmentOne: peerTree.RootHash, CommitmentTwo: tree.RootHash}
		anvilDriveSecondCommitment(ctx, t, client, f.d, root, sealed.Tournament, peer, rootPair, peerTree, nil)
	} else {
		anvilDisputeUntil(ctx, t, f.d, func() bool {
			standing, err := root.CommitmentStanding(opts, tree.RootHash)
			require.NoError(t, err)
			return standing.Joined
		})
		wrongRoot := anvilJoinDisputeCommitment(ctx, t, client, root, peer, wrong, canonicalRootHeight)
		rootPair = itournament.MatchId{CommitmentOne: tree.RootHash, CommitmentTwo: wrongRoot}
		if foreclosed {
			app, err := iapplication.NewIApplication(deployed.address, client)
			require.NoError(t, err)
			tx, err := app.Foreclose(ours)
			require.NoError(t, err)
			anvilDisputeMined(ctx, t, client, tx)
			fclosed, err := app.IsForeclosed(opts)
			require.NoError(t, err)
			require.True(t, fclosed)
		}
		if coldTimeout {
			failedPublications = requireAnvilStoredAdvance(ctx, t, client, f.d, f.app, sealed.Tournament, backend, log, observed.health)
		}
		if chain.checkRootDefense != nil {
			chain.checkRootDefense(f.d, root, sealed.Tournament, peer, rootPair, wrong)
		}
		anvilDriveDispute(ctx, t, client, f.d, root, sealed.Tournament, peer, rootPair, wrong, initial, true, nil)
	}
	rootMatchID := crypto.Keccak256Hash(rootPair.CommitmentOne[:], rootPair.CommitmentTwo[:])
	iter, err := root.FilterNewInnerTournament(&bind.FilterOpts{Start: f.epoch.LastBlock, Context: ctx}, [][32]byte{rootMatchID}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, iter.Close()) })
	require.True(t, iter.Next())
	childAddress := iter.Event.ChildTournament
	require.False(t, iter.Next())
	require.NoError(t, iter.Error())
	child, err := itournament.NewITournament(childAddress, client)
	require.NoError(t, err)
	if scenario == anvilReadOnlySnapshot {
		requireAnvilSnapshotJoin(ctx, t, chain, processDSN, snapshotPath, child, childAddress, finalState)
		return anvilSealedLeaf{}
	}
	var policy *anvilPolicyBlock
	var publishedChild *repository.PublishedChildSnapshot
	if coldTimeout || agreedPrefix || copied {
		policy = &anvilPolicyBlock{Client: client, number: iter.Event.Raw.BlockNumber - 1}
		f.d.client = policy
		f.d.defaultBlock = model.DefaultBlock_Finalized
		f.d.observedFacts = txsender.BlockRef{}
		baseCycle, err := model.Uint256FromBig(iter.Event.Descriptor.BaseCycle)
		require.NoError(t, err)
		key := repository.ChildOpeningKey{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, BaseCycle: baseCycle}
		before := len(backend.publications)
		anvilDisputeUntil(ctx, t, f.d, func() bool {
			require.Len(t, backend.publications, before, "latest alone must not authorize a child join")
			publishedChild, err = observed.GetPublishedChild(ctx, key, repository.PublishedChildQuery{JoinProof: true})
			require.NoError(t, err)
			return publishedChild != nil && publishedChild.Opening.Valid()
		})
		// The fresh action head and the policy view are different hashes.
		policy.number = iter.Event.Raw.BlockNumber
		anvilDisputeMineTo(ctx, t, client, policy.number+1)
	}
	if copied {
		opening := publishedChild.Opening
		siblings, err := publishedChildJoinSiblings(ctx, opening,
			childRunsFromChunks(publishedChild.Chunks), publishedChild.JoinProof, childDisputeHeight)
		require.NoError(t, err)
		bond, err := child.BondValue(opts)
		require.NoError(t, err)
		join := *copier
		join.Value = bond
		tx, err := child.JoinTournament(&join, opening.FinalStateHash, hashSliceToByteSlice(siblings), opening.Left, opening.Right)
		require.NoError(t, err)
		anvilDisputeMined(ctx, t, client, tx)
		local, err := child.CommitmentStanding(opts, opening.Root)
		require.NoError(t, err)
		require.Equal(t, copier.From, local.Claimer)
	}
	var childPair itournament.MatchId
	if agreedPrefix {
		localChild := publishedChild.Opening.Root
		adapter, err := NewITournamentAdapter(childAddress, client)
		require.NoError(t, err)
		head := anvilDisputeHead(ctx, t, client)
		descriptor, err := adapter.Descriptor(&bind.CallOpts{Context: ctx, BlockHash: head.Hash})
		require.NoError(t, err)
		position, err := decodeDisputeCycle(descriptor.BaseCycle)
		require.NoError(t, err)
		peerLoader := anvilTemplateLoader{snapshot.NewPrivateLoader(nil, "", log, new(machine.PrivateReplay))}
		peerReplay := &disputeReplay{inputs: f.repo, loader: peerLoader, logger: log}
		runtime, _, tail, err := peerReplay.openChildSpanPosition(ctx, f.app, f.epoch, position)
		require.NoError(t, err)
		runs, err := machine.OpenDisputePeriod(ctx, runtime, 1<<disputePeriodHeight, tail)
		require.NoError(t, errors.Join(err, runtime.Close()))
		require.NotEmpty(t, runs)
		firstLeaf := common.Hash(runs[0].Root)
		peerTree := anvilDisputePrefixTree(firstLeaf, wrong, childDisputeHeight)
		anvilJoinDisputeTree(ctx, t, client, child, peer, peerTree)
		childPair = itournament.MatchId{CommitmentOne: peerTree.RootHash, CommitmentTwo: localChild}
		f.d.client, f.d.defaultBlock = client, model.DefaultBlock_Latest
		anvilDriveSecondCommitment(ctx, t, client, f.d, child, childAddress, peer, childPair, peerTree, &firstLeaf)
	} else {
		var localChild common.Hash
		anvilDisputeUntil(ctx, t, f.d, func() bool {
			state, err := child.TournamentStanding(opts)
			require.NoError(t, err)
			if state.HasCandidate {
				localChild = state.Candidate
			}
			return localChild != (common.Hash{})
		})
		if policy != nil {
			f.d.client, f.d.defaultBlock = client, model.DefaultBlock_Latest
		}
		if coldTimeout {
			stored, err := observed.GetApplication(ctx, f.app.IApplicationAddress.Hex())
			require.NoError(t, err)
			require.Equal(t, model.ApplicationStatus_Failed, stored.Status)
			require.True(t, stored.Enabled)
			stand, err := child.CommitmentStanding(opts, localChild)
			require.NoError(t, err)
			require.Equal(t, ours.From, stand.Claimer)
			require.True(t, stand.Joined, "the node must join the child while FAILED")
			bond, err := child.BondValue(opts)
			require.NoError(t, err)
			joined := backend.publications[len(backend.publications)-1]
			require.Equal(t, &childAddress, joined.To())
			require.Equal(t, bond, joined.Value())
		}
		wrongChild := anvilJoinDisputeCommitment(ctx, t, client, child, peer, wrong, childDisputeHeight)
		childPair = itournament.MatchId{CommitmentOne: localChild, CommitmentTwo: wrongChild}
		var duringSeal func(uint64, func())
		agreeState := initial
		if wrongSnapshotRestart {
			agreeState = finalState
			// Leave both clocks running when the fresh process tries the leaf proof.
			duringSeal = func(_ uint64, seal func()) { seal() }
		}
		if coldTimeout || restart || paired {
			duringSeal = func(deadline uint64, seal func()) {
				end := deadline - 2
				if paired {
					head := anvilDisputeHead(ctx, t, client)
					end = min(end, head.Number+64)
				}
				anvilDisputeMineTo(ctx, t, client, end)
				if restart || paired {
					seal()
					return
				}
				defer func() { maintenanceApp.Enabled = false }()
				requireAnvilMaintenanceWithheld(ctx, t, client, f, observed, backend, ours, chainID, maintenanceApp, maintenanceEpoch, seal)
			}
		}
		anvilDriveDispute(ctx, t, client, f.d, child, childAddress, peer, childPair, wrong, agreeState, false, duringSeal)
	}
	if wrongSnapshotRestart {
		key, opening := storeAnvilLeafOpening(ctx, t, observed, processRepo, childPair.CommitmentOne)
		requireAnvilRestartRejectsForeignSnapshot(ctx, t, chain, processRepo, processDSN, snapshotPath,
			f.app, childAddress, key, opening, childPair)
		return anvilSealedLeaf{}
	}
	if paired {
		_, opening := storeAnvilLeafOpening(ctx, t, observed, processRepo, childPair.CommitmentOne)
		return readAnvilSealedLeaf(ctx, t, client, f.app.ID, childAddress, childPair, opening)
	}
	abi, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	method := "winLeafMatch"
	if restart {
		result := restartAtAnvilLeaf(ctx, t, client, observed, processRepo, processDSN, chain.key, ours.From, childAddress, childPair)
		require.Equal(t, &childAddress, result.To())
		require.Equal(t, abi.Methods["winMatchByTimeout"].ID, result.Data()[:4])
		return anvilSealedLeaf{}
	}
	if coldTimeout {
		method = "winMatchByTimeout"
		for id := int64(1); id <= int64(deliveryApplicationPageSize); id++ {
			f.repo.apps = append(f.repo.apps, &model.Application{
				ID: id, ConsensusType: model.Consensus_PRT, PRTRootLog2Step: new(childDisputeHeight),
			})
		}
		anvilResumeLeafTimeout(ctx, t, client, f.d, backend, childAddress, childPair, ours, chainID, log)
	}
	require.Equal(t, &childAddress, backend.publications[len(backend.publications)-1].To())
	require.Equal(t, abi.Methods[method].ID, backend.publications[len(backend.publications)-1].Data()[:4])
	if chain.checkLeafProof != nil {
		chain.checkLeafProof(backend.publications[len(backend.publications)-1], input)
	}
	if copied {
		for _, tournament := range []common.Address{sealed.Tournament, childAddress} {
			var advanced bool
			for _, tx := range backend.publications {
				if tx.To() == nil || *tx.To() != tournament {
					continue
				}
				id := tx.Data()[:4]
				require.NotEqual(t, abi.Methods["joinTournament"].ID, id, "the exact commitment is already joined")
				if bytes.Equal(abi.Methods["advanceMatch"].ID, id) {
					advanced = true
				}
			}
			require.True(t, advanced, "the node must publish a bisection move for the commitment copied into %s", tournament)
		}
	}

	childAdapter, err := NewITournamentAdapter(childAddress, client)
	require.NoError(t, err)
	head := anvilDisputeHead(ctx, t, client)
	descriptor, err := childAdapter.Descriptor(&bind.CallOpts{Context: ctx, BlockHash: head.Hash})
	require.NoError(t, err)
	rootBatch, err := f.d.readRecentRoot(ctx, f.app, f.epoch, consensus, head, txsender.BlockRef{})
	require.NoError(t, err)
	parent := findAnvilDisputeParent(t, rootBatch.batch.Matches, rootMatchID)
	creation, err := childTournamentCreation(rootBatch.batch.Tournament, parent, rootBatch.children[0])
	require.NoError(t, err)
	childBatch, err := f.d.readRecentChild(ctx, f.app, f.epoch, rootBatch.batch.Tournament, parent, nil, creation, head)
	require.NoError(t, err)
	observed.publish(ctx, t, f.d, head, rootBatch.batch, childBatch.batch)
	anvilDisputeMineTo(ctx, t, client, descriptor.StartInstant+descriptor.Allowance)
	anvilDisputeUntil(ctx, t, f.d, func() bool {
		head := anvilDisputeHead(ctx, t, client)
		adapter, err := NewITournamentAdapter(sealed.Tournament, client)
		require.NoError(t, err)
		opts := &bind.CallOpts{Context: ctx, BlockHash: head.Hash}
		match, err := adapter.MatchSnapshot(opts, rootPair.CommitmentOne, rootPair.CommitmentTwo)
		require.NoError(t, err)
		return match.Phase == model.MatchPhaseUninitialized
	})
	rootAdapter, err := NewITournamentAdapter(sealed.Tournament, client)
	require.NoError(t, err)
	head = anvilDisputeHead(ctx, t, client)
	descriptor, err = rootAdapter.Descriptor(&bind.CallOpts{Context: ctx, BlockHash: head.Hash})
	require.NoError(t, err)
	anvilDisputeMineTo(ctx, t, client, descriptor.StartInstant+descriptor.Allowance)
	head = anvilDisputeHead(ctx, t, client)
	winner, err := rootAdapter.Standing(&bind.CallOpts{Context: ctx, BlockHash: head.Hash})
	require.NoError(t, err)
	require.Equal(t, model.TournamentStandingRootWinner, winner.State)
	require.Equal(t, finalState, winner.FinalState)
	require.Equal(t, tree.RootHash, winner.Candidate)
	rootBatch, err = f.d.readRecentRoot(ctx, f.app, f.epoch, consensus, head, txsender.BlockRef{})
	require.NoError(t, err)
	observed.publish(ctx, t, f.d, head, rootBatch.batch)
	if stopped {
		sel := abi.Methods[method].ID
		t.Logf("deployed STEP resolved method=%x child=%s with local final state=%s", sel, childAddress, finalState)
		verifyAnvilWitnessBoundaries(ctx, t, client, deployed.consensus, path, initial, input, suffix)
		verifyAnvilLeafWitnesses(ctx, t, client, deployed.consensus)
	}
	if foreclosed || stopped {
		before := len(backend.publications)
		if err := f.d.tick(ctx); !deliveryWaitOnly(err) {
			require.NoError(t, err)
		}
		active, err := consensus.GetCurrentSealedEpoch(opts)
		require.NoError(t, err)
		require.Equal(t, sealed.EpochNumber, active.EpochNumber)
		require.False(t, active.IsTournamentResultStaged)
		require.Len(t, backend.publications, before, "the node must withhold stage and accept")
		t.Logf("PRT returned the winning child and left epoch %d unstaged", active.EpochNumber)
		return anvilSealedLeaf{}
	}
	if coldTimeout {
		stored, err := observed.GetApplication(ctx, f.app.IApplicationAddress.Hex())
		require.NoError(t, err)
		require.Equal(t, model.ApplicationStatus_Failed, stored.Status)
		require.True(t, stored.Enabled)
		requireAnvilNoNewSettlement(ctx, t, f.d, backend, f.app, sealed.Tournament)
		for _, tx := range backend.publications[failedPublications:] {
			requireAnvilDisputePublication(t, tx, sealed.Tournament, f.app.IConsensusAddress)
		}
		active, err := consensus.GetCurrentSealedEpoch(opts)
		require.NoError(t, err)
		require.Equal(t, sealed.EpochNumber, active.EpochNumber)
		require.False(t, active.IsTournamentResultStaged, "the verified winner must remain unstaged while FAILED")
		observed.health.set(ctx, t, f.app, true, model.ApplicationStatus_OK)
	}
	anvilDisputeUntil(ctx, t, f.d, func() bool {
		stage, err := consensus.GetCurrentSealedEpoch(opts)
		require.NoError(t, err)
		if stage.IsTournamentResultStaged {
			require.Equal(t, finalState, stage.StagedPostEpochMachineStateHash)
			return true
		}
		return false
	})
	head = anvilDisputeHead(ctx, t, client)
	reader, err := evmreader.NewDaveConsensusAdapter(deployed.consensus, client, ethutil.Filter{Logger: f.d.Logger})
	require.NoError(t, err)
	stage, err := reader.ReadCurrentStage(ctx, head.Number)
	require.NoError(t, err)
	require.NotNil(t, stage)
	require.Equal(t, sealed.EpochNumber, stage.Index)
	require.Equal(t, finalState, stage.Machine)
	require.Equal(t, *f.epoch.TxBufferDataBlock, stage.Outputs)
	anvilDisputeMineTo(ctx, t, client, head.Number+1)
	if coldTimeout {
		// A stage sent while healthy remains live. The now-mature stage
		// cannot produce a new accept during the persisted failure.
		observed.health.set(ctx, t, f.app, true, model.ApplicationStatus_Failed)
		requireAnvilNoNewSettlement(ctx, t, f.d, backend, f.app, sealed.Tournament)
		active, err := consensus.GetCurrentSealedEpoch(opts)
		require.NoError(t, err)
		require.Equal(t, sealed.EpochNumber, active.EpochNumber)
		require.True(t, active.IsTournamentResultStaged)
		observed.health.set(ctx, t, f.app, true, model.ApplicationStatus_OK)
	}
	anvilDisputeUntil(ctx, t, f.d, func() bool {
		next, err := consensus.GetCurrentSealedEpoch(opts)
		require.NoError(t, err)
		return next.EpochNumber == sealed.EpochNumber+1
	})
	chainConsensus, err := idaveconsensus.NewIDaveConsensus(deployed.consensus, client)
	require.NoError(t, err)
	accepted, err := chainConsensus.GetLastFinalizedMachineMerkleRoot(opts, deployed.address)
	require.NoError(t, err)
	require.Equal(t, finalState, common.Hash(accepted))
	head = anvilDisputeHead(ctx, t, client)
	historical, err := reader.ReadStageWindow(ctx, repository.PRTStageWindow{
		Index: stage.Index, From: f.epoch.LastBlock, Through: head.Number,
		AcceptanceTx: backend.publications[len(backend.publications)-1].Hash(),
	})
	require.NoError(t, err)
	require.Equal(t, stage, historical)
	require.NoError(t, f.d.disputeWorker.stop())
	require.NoError(t, f.d.storedDisputeWorker.stop())
	for _, phase := range []string{"snapshot_load", "prefix_replay", "disputed_input"} {
		printed := false
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, "phase="+phase+" ") {
				t.Log(line)
				printed = true
				break
			}
		}
		require.True(t, printed, "PRT logs the duration of %s", phase)
	}
	t.Logf("PRT published the defense and accepted the true result in %d signed transactions", len(backend.publications))
	return anvilSealedLeaf{}
}

type anvilDisputeRepository struct {
	*deliveryRepoFake
	repository.ChildAttemptRepository // The fixture exercises the continuous fallback writer.
	repository.ChildArtifactRepository
	health      *anvilDisputeHealth
	batches     map[common.Address]*repository.TournamentEventBatch
	artifactMu  sync.Mutex
	samples     map[repository.RootSampleKey][]byte
	collections map[repository.ChildOpeningKey]repository.ChildCollection
	periods     map[repository.ChildOpeningKey]map[uint64][]byte
}

// Only the tested application's health comes from PostgreSQL. The fixture
// still provides epochs, execution evidence and the tournament observation rows.
type anvilDisputeHealth struct {
	repo    repository.ApplicationRepository
	address common.Address
	id      int64
}

func newAnvilDisputeHealth(ctx context.Context, t *testing.T, app *model.Application) *anvilDisputeHealth {
	t.Helper()
	repo := newPRTCapacityRepository(ctx, t)
	id, err := repo.CreateApplication(ctx, app, repository.ApplicationCreateOptions{})
	require.NoError(t, err)
	return &anvilDisputeHealth{repo: repo, address: app.IApplicationAddress, id: id}
}

func (h *anvilDisputeHealth) read(ctx context.Context, app *model.Application) (*model.Application, error) {
	if h == nil || app == nil || app.IApplicationAddress != h.address {
		return app, nil
	}
	stored, err := h.repo.GetApplication(ctx, h.address.Hex())
	if err != nil {
		return nil, err
	}
	current := *app
	current.Enabled, current.Status, current.Reason = stored.Enabled, stored.Status, stored.Reason
	return &current, nil
}

func (h *anvilDisputeHealth) set(
	ctx context.Context, t *testing.T, app *model.Application, enabled bool, status model.ApplicationStatus,
) {
	t.Helper()
	stored, err := h.repo.GetApplication(ctx, h.address.Hex())
	require.NoError(t, err)
	switch {
	case status == model.ApplicationStatus_Failed && stored.Status != status:
		require.NoError(t, appstatus.SetFailed(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), h.repo, stored, "test failure"))
	case status == model.ApplicationStatus_OK && stored.Status == model.ApplicationStatus_Failed:
		require.NoError(t, h.repo.EnableApplication(ctx, h.id, true))
	}
	require.NoError(t, h.repo.UpdateApplicationEnabled(ctx, h.id, enabled))
	current, err := h.read(ctx, app)
	require.NoError(t, err)
	require.Equal(t, status, current.Status)
	require.Equal(t, enabled, current.Enabled)
	// The discovery fixture keeps its ordinary paging behavior.
	app.Enabled, app.Status, app.Reason = current.Enabled, current.Status, current.Reason
}

func (r *anvilDisputeRepository) GetApplication(ctx context.Context, address string) (*model.Application, error) {
	app, err := r.deliveryRepoFake.GetApplication(ctx, address)
	if err != nil {
		return nil, err
	}
	return r.health.read(ctx, app)
}

func (r *anvilDisputeRepository) GetDeploymentCompletionState(
	ctx context.Context, identity repository.DeploymentIdentity, index uint64,
) (*repository.DeploymentCompletionState, error) {
	view, err := r.deliveryRepoFake.GetDeploymentCompletionState(ctx, identity, index)
	if err != nil || view == nil || view.Completion == nil {
		return view, err
	}
	view.Completion.Application, err = r.health.read(ctx, view.Completion.Application)
	return view, err
}

func (r *anvilDisputeRepository) GetRootSample(_ context.Context, key repository.RootSampleKey) ([]byte, error) {
	r.artifactMu.Lock()
	defer r.artifactMu.Unlock()
	return bytes.Clone(r.samples[key]), nil
}

func (r *anvilDisputeRepository) RootSampleDigest(ctx context.Context, key repository.RootSampleKey) (*[32]byte, error) {
	payload, err := r.GetRootSample(ctx, key)
	if err != nil || payload == nil {
		return nil, err
	}
	return new(sha256.Sum256(payload)), nil
}

func (r *anvilDisputeRepository) StoreRootSample(
	_ context.Context, key repository.RootSampleKey, payload []byte,
) (repository.DisputeArtifactReceipt, error) {
	r.artifactMu.Lock()
	defer r.artifactMu.Unlock()
	if _, exists := r.samples[key]; exists {
		return repository.DisputeArtifactReceipt{}, repository.ErrDisputeArtifactOccupied
	}
	r.samples[key] = bytes.Clone(payload)
	return repository.DisputeArtifactReceipt{Inserted: true, Digest: sha256.Sum256(payload)}, nil
}

func (r *anvilDisputeRepository) GetChildOpening(_ context.Context, key repository.ChildOpeningKey) (*repository.ChildOpening, error) {
	r.artifactMu.Lock()
	defer r.artifactMu.Unlock()
	collection, ok := r.collections[key]
	if !ok {
		return nil, nil
	}
	return &collection.Opening, nil
}

func (r *anvilDisputeRepository) GetChildAttempt(
	ctx context.Context, key repository.ChildOpeningKey, _ repository.ChildFacts,
) (repository.ChildAttemptSnapshot, error) {
	opening, err := r.GetChildOpening(ctx, key)
	if opening != nil || err != nil {
		return repository.ChildAttemptSnapshot{Opening: opening}, err
	}
	return repository.ChildAttemptSnapshot{Attempt: &repository.ChildAttempt{Number: 1, FailedCheck: repository.ChildCheckFinal}}, nil
}

func (r *anvilDisputeRepository) StoreChildContinuousCollection(
	_ context.Context, key repository.ChildOpeningKey, value repository.ChildCollection,
) (repository.ChildOpening, error) {
	r.artifactMu.Lock()
	defer r.artifactMu.Unlock()
	if known, ok := r.collections[key]; ok {
		if !sameChildOpening(known.Opening, value.Opening) {
			return repository.ChildOpening{}, repository.ErrChildOpeningConflict
		}
		return known.Opening, nil
	}
	value.Opening.Attempt = 2
	value.Opening.ProofSession = value.ProofSession.ID
	r.collections[key] = value
	return value.Opening, nil
}

func (*anvilDisputeRepository) CheckChildAttemptCreation(context.Context, repository.ChildOpeningKey) error {
	return nil
}

func (r *anvilDisputeRepository) CheckPublishedChildAttempt(
	ctx context.Context, key repository.ChildOpeningKey, opening repository.ChildOpening,
) error {
	stored, err := r.GetChildOpening(ctx, key)
	if err == nil && (stored == nil || !equalPublishedChild(*stored, opening)) {
		return repository.ErrChildOpeningConflict
	}
	return err
}

func (r *anvilDisputeRepository) GetPublishedChild(
	ctx context.Context, key repository.ChildOpeningKey, query repository.PublishedChildQuery,
) (*repository.PublishedChildSnapshot, error) {
	r.artifactMu.Lock()
	collection, ok := r.collections[key]
	periods := maps.Clone(r.periods[key])
	r.artifactMu.Unlock()
	if !ok {
		return nil, nil
	}
	store := childPlannerStore{saved: &collection, periods: periods}
	return store.GetPublishedChild(ctx, key, query)
}

func (r *anvilDisputeRepository) StoreOpenedChildPeriod(
	ctx context.Context, key repository.ChildOpeningKey, opening repository.ChildOpening, index uint64, payload []byte,
) (repository.ChildPeriodReceipt, error) {
	r.artifactMu.Lock()
	defer r.artifactMu.Unlock()
	value, ok := r.collections[key]
	if !ok {
		return repository.ChildPeriodReceipt{}, repository.ErrChildOpeningConflict
	}
	if r.periods[key] == nil {
		r.periods[key] = make(map[uint64][]byte)
	}
	store := childPlannerStore{saved: &value, periods: r.periods[key]}
	return store.StoreOpenedChildPeriod(ctx, key, opening, index, payload)
}

func (r *anvilDisputeRepository) ListCommitments(
	_ context.Context, _ string, filter repository.CommitmentFilter, _ repository.Pagination, _ bool,
) ([]*model.Commitment, uint64, error) {
	if batch := r.batches[common.HexToAddress(*filter.TournamentAddress)]; batch != nil {
		return batch.Commitments, uint64(len(batch.Commitments)), nil
	}
	return nil, 0, nil
}

func (r *anvilDisputeRepository) ListMatches(
	_ context.Context, _ string, filter repository.MatchFilter, _ repository.Pagination, _ bool,
) ([]*model.Match, uint64, error) {
	if batch := r.batches[common.HexToAddress(*filter.TournamentAddress)]; batch != nil {
		return batch.Matches, uint64(len(batch.Matches)), nil
	}
	return nil, 0, nil
}

func (r *anvilDisputeRepository) ListTournaments(
	_ context.Context, _ string, filter repository.TournamentFilter, _ repository.Pagination, _ bool,
) ([]*model.Tournament, uint64, error) {
	var children []*model.Tournament
	for _, batch := range r.batches {
		parent := batch.Tournament.ParentTournamentAddress
		if parent != nil && filter.ParentTournamentAddress != nil && *parent == *filter.ParentTournamentAddress {
			children = append(children, batch.Tournament)
		}
	}
	return children, uint64(len(children)), nil
}

func (r *anvilDisputeRepository) publish(
	ctx context.Context, t *testing.T, d *delivery, head txsender.BlockRef, batches ...*repository.TournamentEventBatch,
) {
	t.Helper()
	r.eventCounts = make(map[common.Address]repository.TournamentEventCounts)
	for _, batch := range batches {
		addr := batch.Tournament.Address
		adapter, err := d.adapterFactory.CreateTournamentAdapter(addr)
		require.NoError(t, err)
		counts, err := adapter.StructuralEventCounts(&bind.CallOpts{Context: ctx, BlockHash: head.Hash})
		require.NoError(t, err)
		r.eventCounts[addr] = repository.TournamentEventCounts{
			CommitmentJoined: counts.CommitmentJoined.Uint64(), MatchCreated: counts.MatchCreated.Uint64(),
			MatchAdvanced: counts.MatchAdvanced.Uint64(), LeafMatchSealed: counts.LeafMatchSealed.Uint64(),
			MatchDeleted: counts.MatchDeleted.Uint64(), NewInnerTournament: counts.NewInnerTournament.Uint64(),
			StandingChanged: counts.CommitmentJoined.Uint64() + counts.MatchDeleted.Uint64(),
		}
		r.batches[addr] = batch
		for _, app := range r.apps {
			if app.ID == batch.Tournament.ApplicationID {
				r.publishedRoots[app.IApplicationAddress.Hex()+addr.Hex()] = batch.Tournament
				break
			}
		}
	}
}

func findAnvilDisputeParent(t *testing.T, matches []*model.Match, id common.Hash) *model.Match {
	t.Helper()
	for _, match := range matches {
		if match.IDHash == id {
			return match
		}
	}
	t.Fatal("the observed root did not contain the sealed parent match")
	return nil
}

type anvilPolicyBlock struct {
	*ethclient.Client
	number uint64
}

func (p *anvilPolicyBlock) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	if number != nil && number.Cmp(big.NewInt(int64(rpc.FinalizedBlockNumber))) == 0 {
		number = new(big.Int).SetUint64(p.number)
	}
	return p.Client.HeaderByNumber(ctx, number)
}

func advanceAnvilDisputeEpoch(
	ctx context.Context, t *testing.T, client *ethclient.Client, signer *bind.TransactOpts,
	consensusAddress, rootAddress common.Address, template string, initial common.Hash,
) *types.Receipt {
	t.Helper()
	root, err := itournament.NewITournament(rootAddress, client)
	require.NoError(t, err)
	anvilJoinDisputeCommitment(ctx, t, client, root, signer, initial, canonicalRootHeight)
	adapter, err := NewITournamentAdapter(rootAddress, client)
	require.NoError(t, err)
	head := anvilDisputeHead(ctx, t, client)
	descriptor, err := adapter.Descriptor(&bind.CallOpts{Context: ctx, BlockHash: head.Hash})
	require.NoError(t, err)
	anvilDisputeMineTo(ctx, t, client, descriptor.StartInstant+descriptor.Allowance)
	proof := anvilDisputeStateProof(ctx, t, template, initial, nil)
	require.Equal(t, initial, proof.MachineHash)
	validity := daveMachineValidityProof(proof)
	consensus, err := idaveconsensus.NewIDaveConsensus(consensusAddress, client)
	require.NoError(t, err)
	tx, err := consensus.StageTournamentResult(signer, new(big.Int), validity)
	require.NoError(t, err)
	staged := anvilDisputeMined(ctx, t, client, tx)
	anvilDisputeMineTo(ctx, t, client, staged.BlockNumber.Uint64()+1)
	tx, err = consensus.AcceptStagedTournamentResult(signer, new(big.Int))
	require.NoError(t, err)
	return anvilDisputeMined(ctx, t, client, tx)
}

func anvilDisputeStateProof(
	ctx context.Context, t *testing.T, template string, initial common.Hash, input *model.Input,
) model.StateProof {
	t.Helper()
	runtime, err := machine.Load(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), machine.DefaultConfig(template))
	require.NoError(t, err)
	defer func() { require.NoError(t, runtime.Close()) }()
	if input != nil {
		result, err := runtime.Advance(ctx, input.RawData, machine.Hash(initial), nil)
		require.NoError(t, err)
		want := machine.CompletionStatusAccepted
		if input.Status.IsTerminal() {
			want = disputeStopCompletion(input.Status)
		}
		require.Equal(t, want, result.Status)
	}
	proof, err := runtime.StateProof(ctx)
	require.NoError(t, err)
	return model.StateProof{
		MachineHash: proof.MachineHash, TxBufferDataBlock: proof.TxBufferProof.DataBlock, TxBufferProof: proof.TxBufferProof.Siblings,
		IflagsYDataBlock: proof.IflagsYProof.DataBlock, IflagsYProof: proof.IflagsYProof.Siblings,
		HtifTohostDataBlock: proof.HtifTohostProof.DataBlock, HtifTohostProof: proof.HtifTohostProof.Siblings,
	}
}

func prepareAnvilDisputeInput(
	ctx context.Context, t *testing.T, client *ethclient.Client, signer *bind.TransactOpts,
	address common.Address, template string, initial common.Hash, payload string, stopped bool,
) (*model.Input, disputeHashRows, common.Hash) {
	t.Helper()
	input := addAnvilDisputeInput(ctx, t, client, signer, address, payload)
	require.Zero(t, input.Index)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	runtime, err := machine.Load(ctx, log, machine.DefaultConfig(template))
	require.NoError(t, err)
	defer func() { require.NoError(t, runtime.Close()) }()
	result, err := runtime.Advance(ctx, input.RawData, machine.Hash(initial), new(canonicalDisputeLayout(t)))
	require.NoError(t, err)
	want := machine.CompletionStatusAccepted
	input.Status = model.InputCompletionStatus_Accepted
	if stopped {
		want = machine.CompletionStatusException
		input.Status = model.InputCompletionStatus_Exception
	}
	require.Equal(t, want, result.Status)
	require.Empty(t, result.PeriodicStateHashes, "the guest yields before the first periodic sample")
	require.Equal(t, model.InputHashCollectionCapacity, result.PaddingRepetitions)
	hash, err := runtime.Hash(ctx)
	require.NoError(t, err)
	final := common.Hash(hash)
	require.NotEqual(t, initial, final)
	input.MachineHash = &final
	require.Equal(t, model.FinalStateEntry(final, canonicalBundleHeight), common.Hash(result.FinalStateEntry))
	rows := disputeHashRows{{MachineHash: model.FinalStateEntry(final, canonicalBundleHeight), Repetitions: result.PaddingRepetitions}}
	return input, rows, final
}

func addAnvilDisputeInput(ctx context.Context, t *testing.T, client *ethclient.Client, signer *bind.TransactOpts,
	address common.Address, payload string,
) *model.Input {
	t.Helper()
	boxAddress := os.Getenv("CARTESI_CONTRACTS_INPUT_BOX_ADDRESS")
	if boxAddress == "" {
		boxAddress = "0xEbE9f4Dfc04ae10bBeE663859c3dc5A23f94eA3C"
	}
	box, err := iinputbox.NewIInputBox(common.HexToAddress(boxAddress), client)
	require.NoError(t, err)
	tx, err := box.AddInput(signer, address, []byte(payload))
	require.NoError(t, err)
	receipt := anvilDisputeMined(ctx, t, client, tx)
	require.Len(t, receipt.Logs, 1)
	event, err := box.ParseInputAdded(*receipt.Logs[0])
	require.NoError(t, err)
	require.Equal(t, address, event.AppContract)
	return &model.Input{Index: event.Index.Uint64(), RawData: event.Input, BlockNumber: receipt.BlockNumber.Uint64(),
		TransactionHash: receipt.TxHash, LogIndex: uint64(event.Raw.Index)}
}

func admitAnvilDeployment(ctx context.Context, t *testing.T, f *deliveryFixture, app *model.Application, head txsender.BlockRef) {
	t.Helper()
	consensus, err := f.d.adapterFactory.CreateDaveConsensusAdapter(app.IConsensusAddress)
	require.NoError(t, err)
	snapshot, err := f.d.observeDeployment(ctx, app, consensus, head)
	require.NoError(t, err)
	require.Equal(t, deploymentCompatible, snapshot.State, "deployment assessment: %s", snapshot.Cause)
	require.NotNil(t, snapshot.Admission)
	require.Equal(t, head, snapshot.Evidence.Head)
	require.NotEmpty(t, snapshot.Evidence.Rows)
	// The mock stores the verification separately from the application read.
	app.Verification.DisputeDeployment = f.repo.verificationRows[app.ID]
}

func anvilDisputeHead(ctx context.Context, t *testing.T, client *ethclient.Client) txsender.BlockRef {
	t.Helper()
	header, err := client.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	return txsender.BlockRef{Number: header.Number.Uint64(), Hash: header.Hash()}
}

func anvilDisputeUntil(ctx context.Context, t *testing.T, delivery *delivery, done func() bool) {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	backend := delivery.deliveryBackend.(*joinRevertBackend)
	for !done() {
		before := len(backend.publications)
		err := delivery.tick(ctx)
		if !deliveryWaitOnly(err) {
			require.NoError(t, err)
		}
		for _, tx := range backend.publications[before:] {
			anvilDisputeMined(ctx, t, backend.Client, tx)
		}
		select {
		case <-ctx.Done():
			require.NoError(t, ctx.Err())
		case <-ticker.C:
		}
	}
}

func anvilJoinDisputeCommitment(ctx context.Context, t *testing.T, client *ethclient.Client,
	tournament *itournament.ITournament, peer *bind.TransactOpts, state common.Hash, height uint64,
) common.Hash {
	t.Helper()
	tree := merkle.TreeLeaf(state).Iterated(height)
	anvilJoinDisputeTree(ctx, t, client, tournament, peer, tree)
	return tree.RootHash
}

func anvilJoinDisputeTree(ctx context.Context, t *testing.T, client *ethclient.Client,
	tournament *itournament.ITournament, peer *bind.TransactOpts, tree *merkle.Tree,
) {
	t.Helper()
	proof, err := tree.ProveLast()
	require.NoError(t, err)
	left, right, err := tree.Subtrees.Children()
	require.NoError(t, err)
	bond, err := tournament.BondValue(&bind.CallOpts{Context: ctx})
	require.NoError(t, err)
	opts := *peer
	opts.Value = bond
	tx, err := tournament.JoinTournament(&opts, proof.Node, hashSliceToByteSlice(proof.Siblings), left.RootHash, right.RootHash)
	require.NoError(t, err)
	anvilDisputeMined(ctx, t, client, tx)
}

func anvilDisputePrefixTree(first, rest common.Hash, height uint64) *merkle.Tree {
	prefix, suffix := merkle.TreeLeaf(first), merkle.TreeLeaf(rest)
	for range height {
		prefix = prefix.Join(suffix)
		suffix = suffix.Join(suffix)
	}
	return prefix
}

func anvilDriveSecondCommitment(ctx context.Context, t *testing.T, client *ethclient.Client, d *delivery,
	tournament *itournament.ITournament, address common.Address, peer *bind.TransactOpts, pair itournament.MatchId,
	peerTree *merkle.Tree, agree *common.Hash,
) {
	t.Helper()
	adapter, err := NewITournamentAdapter(address, client)
	require.NoError(t, err)
	contractABI, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	backend := d.deliveryBackend.(*joinRevertBackend)
	readyToSeal := false
	leafSealed := false
	anvilDisputeUntil(ctx, t, d, func() bool {
		head := anvilDisputeHead(ctx, t, client)
		view, err := adapter.MatchSnapshot(&bind.CallOpts{Context: ctx, BlockHash: head.Hash}, pair.CommitmentOne, pair.CommitmentTwo)
		require.NoError(t, err)
		switch view.Phase {
		case model.MatchPhaseBisecting:
			frontier := view.Bisecting
			if frontier.Responder == model.CommitmentSideOne {
				node := peerTree
				for h := uint64(node.Height); h > frontier.CurrentHeight; h-- {
					left, right, err := node.Subtrees.Children()
					require.NoError(t, err)
					node = left
					if frontier.SegmentStartPosition.Uint64()&(uint64(1)<<(h-1)) != 0 {
						node = right
					}
				}
				left, right, err := node.Subtrees.Children()
				require.NoError(t, err)
				divergent := right
				if left.RootHash != frontier.WaitingLeft {
					divergent = left
				}
				nextLeft, nextRight, err := divergent.Subtrees.Children()
				require.NoError(t, err)
				tx, err := tournament.AdvanceMatch(peer, pair, left.RootHash, right.RootHash, nextLeft.RootHash, nextRight.RootHash)
				require.NoError(t, err)
				anvilDisputeMined(ctx, t, client, tx)
			}
		case model.MatchPhaseReadyToSeal:
			require.Equal(t, model.CommitmentSideTwo, view.ReadyToSeal.Responder)
			readyToSeal = true
		case model.MatchPhaseSealed:
			require.True(t, readyToSeal)
			if agree == nil {
				last := backend.publications[len(backend.publications)-1]
				require.Equal(t, &address, last.To())
				require.Equal(t, contractABI.Methods["sealInnerMatchAndCreateInnerTournament"].ID, last.Data()[:4])
				return true
			}
			require.Equal(t, *agree, view.Sealed.AgreeState)
			require.Equal(t, big.NewInt(1), view.Sealed.DivergencePosition)
			position, err := decodeDisputeCycle(view.Sealed.DivergenceCycle)
			require.NoError(t, err)
			require.NotZero(t, position.ucycle)
			require.Less(t, position.ucycle, (uint64(1)<<model.Log2MaxUarchCyclesPerMCycle)-1)
			leafSealed = true
		case model.MatchPhaseUninitialized:
			return leafSealed
		}
		return false
	})
}

func anvilDriveDispute(ctx context.Context, t *testing.T, client *ethclient.Client, d *delivery,
	tournament *itournament.ITournament, address common.Address, peer *bind.TransactOpts, id itournament.MatchId,
	state, initial common.Hash, inner bool, duringSeal func(uint64, func()),
) {
	t.Helper()
	adapter, err := NewITournamentAdapter(address, client)
	require.NoError(t, err)
	anvilDisputeUntil(ctx, t, d, func() bool {
		head := anvilDisputeHead(ctx, t, client)
		view, err := adapter.MatchSnapshot(&bind.CallOpts{Context: ctx, BlockHash: head.Hash}, id.CommitmentOne, id.CommitmentTwo)
		require.NoError(t, err)
		var tx *types.Transaction
		switch view.Phase {
		case model.MatchPhaseUninitialized:
			require.False(t, inner, "the parent is live while the child is created")
			return true
		case model.MatchPhaseBisecting:
			if view.Bisecting.Responder == model.CommitmentSideTwo {
				children := model.RepeatedStateHashRoot(state, view.Bisecting.CurrentHeight-1)
				next := model.RepeatedStateHashRoot(state, view.Bisecting.CurrentHeight-2)
				tx, err = tournament.AdvanceMatch(peer, id, children, children, next, next)
			}
		case model.MatchPhaseReadyToSeal:
			if view.ReadyToSeal.Responder == model.CommitmentSideTwo {
				if inner {
					tx, err = tournament.SealInnerMatchAndCreateInnerTournament(peer, id, state, state, initial, nil)
				} else {
					if duringSeal != nil {
						standing, err := adapter.CommitmentStanding(&bind.CallOpts{Context: ctx, BlockHash: head.Hash}, id.CommitmentTwo)
						require.NoError(t, err)
						require.Greater(t, standing.ClockDeadline, head.Number+2)
						duringSeal(standing.ClockDeadline, func() {
							tx, err := tournament.SealLeafMatch(peer, id, state, state, initial, nil)
							require.NoError(t, err)
							anvilDisputeMined(ctx, t, client, tx)
						})
						return true
					}
					tx, err = tournament.SealLeafMatch(peer, id, state, state, initial, nil)
				}
			}
		case model.MatchPhaseSealed:
			return inner
		}
		require.NoError(t, err)
		if tx != nil {
			anvilDisputeMined(ctx, t, client, tx)
		}
		return false
	})
}

func prepareAnvilMaintenance(
	ctx context.Context, t *testing.T, client *ethclient.Client, factory *idaveappfactory.IDaveAppFactory,
	signer *bind.TransactOpts, f *deliveryFixture, template string, initial common.Hash,
) (*model.Application, *model.Epoch) {
	t.Helper()
	opts := &bind.CallOpts{Context: ctx}
	salt := crypto.Keccak256Hash(signer.From.Bytes(), []byte("stage during leaf seal"))
	withdrawal := idaveappfactory.WithdrawalConfig{}
	addresses, err := factory.CalculateDaveAppAddress(opts, initial, big.NewInt(1), signer.From, nil, withdrawal, salt)
	require.NoError(t, err)
	tx, err := factory.NewDaveApp(signer, initial, big.NewInt(1), signer.From, nil, withdrawal, salt)
	require.NoError(t, err)
	receipt := anvilDisputeMined(ctx, t, client, tx)
	consensus, err := NewDaveConsensusAdapter(addresses.DaveConsensusAddress, client)
	require.NoError(t, err)
	sealed, err := consensus.GetCurrentSealedEpoch(opts)
	require.NoError(t, err)
	root, err := itournament.NewITournament(sealed.Tournament, client)
	require.NoError(t, err)
	commitment := anvilJoinDisputeCommitment(ctx, t, client, root, signer, initial, canonicalRootHeight)
	rootAdapter, err := NewITournamentAdapter(sealed.Tournament, client)
	require.NoError(t, err)
	descriptor, err := rootAdapter.Descriptor(opts)
	require.NoError(t, err)
	anvilDisputeMineTo(ctx, t, client, descriptor.StartInstant+descriptor.Allowance)

	app, epoch := *f.app, *f.epoch
	app.ID, app.Name = 21, "maintenance application"
	app.IApplicationAddress, app.IConsensusAddress = addresses.AppContractAddress, addresses.DaveConsensusAddress
	app.TemplateURI, app.TemplateHash = template, initial
	epoch.ApplicationID, epoch.Index, epoch.LastBlock = app.ID, sealed.EpochNumber, receipt.BlockNumber.Uint64()
	epoch.InputIndexLowerBound, epoch.InputIndexUpperBound = sealed.InputIndexLowerBound, sealed.InputIndexUpperBound
	epoch.TournamentAddress = &sealed.Tournament
	applyPRTStateProof(&epoch, anvilDisputeStateProof(ctx, t, template, initial, nil))
	proof, err := merkle.TreeLeaf(initial).Iterated(canonicalRootHeight).ProveLast()
	require.NoError(t, err)
	epoch.Commitment, epoch.CommitmentProof = &commitment, proof.Siblings
	return &app, &epoch
}

func requireAnvilMaintenanceWithheld(
	ctx context.Context, t *testing.T, client *ethclient.Client, f *deliveryFixture, observed *anvilDisputeRepository,
	backend *joinRevertBackend, signer *bind.TransactOpts, chainID *big.Int,
	app *model.Application, epoch *model.Epoch, seal func(),
) {
	t.Helper()
	f.repo.apps = append(f.repo.apps, app)
	f.repo.On("GetEpoch", mock.Anything, app.IApplicationAddress.Hex(), epoch.Index).Return(epoch, nil)
	adapter, err := NewDaveConsensusAdapter(app.IConsensusAddress, client)
	require.NoError(t, err)
	head := anvilDisputeHead(ctx, t, client)
	admitAnvilDeployment(ctx, t, f, app, head)
	root, err := f.d.readRecentRoot(ctx, app, epoch, adapter, head, txsender.BlockRef{})
	require.NoError(t, err)
	observed.publish(ctx, t, f.d, head, root.batch)
	// The delay is deliberately larger than the newly sealed opponent clock.
	f.d.disputeBudget.proofPublication = 100
	f.d.deliverySweeps = make(map[actionKind]*applicationSweep)

	wrapped := *signer
	signedMaintenance := false
	wrapped.Signer = func(addr common.Address, tx *types.Transaction) (*types.Transaction, error) {
		require.Equal(t, &app.IConsensusAddress, tx.To())
		require.False(t, signedMaintenance)
		signedMaintenance = true
		signed, err := signer.Signer(addr, tx)
		require.NoError(t, err)
		seal()
		return signed, nil
	}
	f.d.txOptsFactory = ethutil.NewStaticTransactOptsFactory(&wrapped)
	f.d.sender, err = txsender.New[actionID](backend, f.d.txOptsFactory, chainID.Uint64(), txsender.Policy{},
		f.d.guardPublication, f.d.Logger)
	require.NoError(t, err)
	before := len(backend.publications)
	err = f.d.tick(ctx)
	require.ErrorIs(t, err, txsender.ErrInconclusive, "the new leaf is visible before POST")
	require.True(t, signedMaintenance)
	require.Len(t, backend.publications, before, "maintenance must leave the nonce available for the new leaf")
}

func requireAnvilStoredAdvance(
	ctx context.Context, t *testing.T, client *ethclient.Client, d *delivery, app *model.Application,
	root common.Address, backend *joinRevertBackend, log *slog.Logger, health *anvilDisputeHealth,
) int {
	t.Helper()
	before := len(backend.publications)
	health.set(ctx, t, app, false, model.ApplicationStatus_OK)
	require.NoError(t, d.tick(ctx))
	require.Len(t, backend.publications, before, "disable holds moves for an existing obligation")
	health.set(ctx, t, app, true, model.ApplicationStatus_Failed)

	worker := d.disputeWorker
	d.disputeWorker = &disputeWorker{logger: log, orphaned: true}
	defer func() { d.disputeWorker = worker }()
	head := anvilDisputeHead(ctx, t, client)
	anvilDisputeUntil(ctx, t, d, func() bool { return len(backend.publications) > before })
	require.Len(t, backend.publications, before+1, "stored bisection can publish while the replay slot is unavailable")
	tx := backend.publications[before]
	require.Equal(t, &root, tx.To())
	abi, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	require.Equal(t, abi.Methods["advanceMatch"].ID, tx.Data()[:4])
	receipt := anvilDisputeMined(ctx, t, client, tx)
	require.Equal(t, head.Number+1, receipt.BlockNumber.Uint64())
	return before
}

func requireAnvilNoNewSettlement(
	ctx context.Context, t *testing.T, d *delivery, backend *joinRevertBackend, app *model.Application, root common.Address,
) {
	t.Helper()
	before := len(backend.publications)
	if err := d.tick(ctx); !deliveryWaitOnly(err) {
		require.NoError(t, err)
	}
	for _, tx := range backend.publications[before:] {
		requireAnvilDisputePublication(t, tx, root, app.IConsensusAddress)
	}
}

func requireAnvilDisputePublication(t *testing.T, tx *types.Transaction, root, consensus common.Address) {
	t.Helper()
	require.NotNil(t, tx.To())
	require.GreaterOrEqual(t, len(tx.Data()), 4)
	selector := tx.Data()[:4]
	switch *tx.To() {
	case root:
		tournamentABI, err := itournament.ITournamentMetaData.GetAbi()
		require.NoError(t, err)
		require.NotEqual(t, tournamentABI.Methods["joinTournament"].ID, selector, "FAILED withholds a new root join")
	case consensus:
		consensusABI, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
		require.NoError(t, err)
		require.NotEqual(t, consensusABI.Methods["stageTournamentResult"].ID, selector, "FAILED withholds a new stage")
		require.NotEqual(t, consensusABI.Methods["acceptStagedTournamentResult"].ID, selector, "FAILED withholds a new accept")
	}
}

func anvilResumeLeafTimeout(
	ctx context.Context, t *testing.T, client *ethclient.Client, d *delivery, backend *joinRevertBackend,
	child common.Address, pair itournament.MatchId, signer *bind.TransactOpts, chainID *big.Int, log *slog.Logger,
) {
	t.Helper()
	adapter, err := NewITournamentAdapter(child, client)
	require.NoError(t, err)
	head := anvilDisputeHead(ctx, t, client)
	opts := &bind.CallOpts{Context: ctx, BlockHash: head.Hash}
	ours, err := adapter.CommitmentStanding(opts, pair.CommitmentOne)
	require.NoError(t, err)
	peer, err := adapter.CommitmentStanding(opts, pair.CommitmentTwo)
	require.NoError(t, err)
	require.Greater(t, ours.ClockDeadline, peer.ClockDeadline+1)
	anvilDisputeMineTo(ctx, t, client, peer.ClockDeadline)

	// Publish a genuine eligible dispute move using the nonce and fee policy
	// of the previous publisher. Keep it pending across the cold restart.
	nonce, err := client.NonceAt(ctx, signer.From, nil)
	require.NoError(t, err)
	header, err := client.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	observed := d.childOpenings.(*anvilDisputeRepository)
	observed.artifactMu.Lock()
	var opening repository.ChildOpening
	var openingKey repository.ChildOpeningKey
	for key, value := range observed.collections {
		if value.Opening.Root == pair.CommitmentOne {
			openingKey, opening = key, value.Opening
		}
	}
	observed.artifactMu.Unlock()
	require.True(t, opening.Valid())
	binding, err := itournament.NewITournament(child, client)
	require.NoError(t, err)
	prior := *signer
	prior.Context = ctx
	prior.Nonce = new(big.Int).SetUint64(nonce)
	prior.GasTipCap = big.NewInt(20_000_000)
	prior.GasFeeCap = new(big.Int).Add(header.BaseFee, prior.GasTipCap)
	require.NoError(t, client.Client().CallContext(ctx, nil, "evm_setAutomine", false))
	defer func() { require.NoError(t, client.Client().CallContext(ctx, nil, "evm_setAutomine", true)) }()
	pending, err := binding.WinMatchByTimeout(&prior, pair, opening.Left, opening.Right)
	require.NoError(t, err)
	require.Equal(t, nonce, pending.Nonce())

	require.NoError(t, d.disputeWorker.stop())
	observed.artifactMu.Lock()
	observed.collections[openingKey] = repository.ChildCollection{Opening: opening}
	observed.artifactMu.Unlock()
	d.childCollections = nil
	d.disputeWorker = &disputeWorker{logger: log, orphaned: true}
	d.disputeReservations = nil
	d.deliverySweeps = make(map[actionKind]*applicationSweep)
	d.txOptsFactory = ethutil.NewStaticTransactOptsFactory(signer)

	// First demonstrate the failed fee premise, with the old bid still in the
	// pool and a ceiling that prevents increasing both replacement prices.
	d.sender, err = txsender.New[actionID](backend, d.txOptsFactory, chainID.Uint64(),
		txsender.Policy{MaxFee: pending.GasFeeCap()}, d.guardPublication, log)
	require.NoError(t, err)
	before := len(backend.publications)
	err = d.tick(ctx)
	require.ErrorContains(t, err, "replacement transaction underpriced")
	require.Greater(t, len(backend.publications), before)
	for _, rejected := range backend.publications[before:] {
		require.Equal(t, nonce, rejected.Nonce())
		_, err := client.TransactionReceipt(ctx, rejected.Hash())
		require.ErrorIs(t, err, ethereum.NotFound)
	}
	seen, stillPending, err := client.TransactionByHash(ctx, pending.Hash())
	require.NoError(t, err)
	require.True(t, stillPending)
	require.Equal(t, pending.Hash(), seen.Hash())

	d.sender, err = txsender.New[actionID](backend, d.txOptsFactory, chainID.Uint64(), txsender.Policy{}, d.guardPublication, log)
	require.NoError(t, err)
	before = len(backend.publications)
	require.NoError(t, d.tick(ctx))
	require.Len(t, backend.publications, before+1, "the first pass finds a timeout beyond the first application page")
	tx := backend.publications[before]
	require.Equal(t, nonce, tx.Nonce(), "the restarted publisher replaces the old pending nonce")
	require.NoError(t, client.Client().CallContext(ctx, nil, "evm_mine"))
	receipt := anvilDisputeMined(ctx, t, client, tx)
	_, err = client.TransactionReceipt(ctx, pending.Hash())
	require.ErrorIs(t, err, ethereum.NotFound)
	latest := anvilDisputeHead(ctx, t, client)
	match, err := adapter.MatchSnapshot(&bind.CallOpts{Context: ctx, BlockHash: latest.Hash}, pair.CommitmentOne, pair.CommitmentTwo)
	require.NoError(t, err)
	require.Equal(t, model.MatchPhaseUninitialized, match.Phase)
	require.GreaterOrEqual(t, receipt.BlockNumber.Uint64(), peer.ClockDeadline)
	require.Less(t, receipt.BlockNumber.Uint64(), ours.ClockDeadline)
	stored, err := observed.GetPublishedChild(ctx, openingKey, repository.PublishedChildQuery{JoinProof: true})
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, opening, stored.Opening)
	require.Empty(t, stored.Chunks, "the restarted publisher did not reconstruct the chunks")
	require.Empty(t, stored.JoinProof, "the timeout uses only the opened halves")
	// The rest of the test continues with the same restarted sender.
	d.disputeWorker.orphaned = false
}

func anvilDisputeMineTo(ctx context.Context, t *testing.T, client *ethclient.Client, target uint64) {
	t.Helper()
	head := anvilDisputeHead(ctx, t, client)
	// Single-block mining retains each header used by the counted scan.
	// Anvil's bulk mining can skip the interval's intermediate state.
	for number := head.Number; number < target; number++ {
		var mined any
		require.NoError(t, client.Client().CallContext(ctx, &mined, "evm_mine"))
	}
}

func anvilDisputeMined(ctx context.Context, t *testing.T, client *ethclient.Client, tx *types.Transaction) *types.Receipt {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		receipt, err := client.TransactionReceipt(ctx, tx.Hash())
		if !errors.Is(err, ethereum.NotFound) {
			require.NoError(t, err)
			require.Equal(t, uint64(types.ReceiptStatusSuccessful), receipt.Status, tx.Hash().Hex())
			return receipt
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
}

func verifyAnvilWitnessBoundaries(
	ctx context.Context, t *testing.T, client *ethclient.Client, consensusAddress common.Address,
	stoppedTemplate string, start common.Hash, stopped, suffix *model.Input,
) {
	t.Helper()
	consensus, err := idaveconsensus.NewIDaveConsensus(consensusAddress, client)
	require.NoError(t, err)
	opts := &bind.CallOpts{Context: ctx}
	factoryAddress, err := consensus.GetTournamentFactory(opts)
	require.NoError(t, err)
	factory, err := imultileveltournamentfactory.NewIMultiLevelTournamentFactory(factoryAddress, client)
	require.NoError(t, err)
	verifier, err := factory.StateTransition(opts)
	require.NoError(t, err)
	require.NotEqual(t, common.Address{}, verifier)

	step, err := cartesistatetransition.NewCartesiStateTransition(verifier, client)
	require.NoError(t, err)
	inputSpanBits := model.Log2MaxExecutionCycles + model.Log2MaxUarchCyclesPerMCycle
	closeCycle := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), uint(inputSpanBits)), big.NewInt(1))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tc := range []struct {
		name   string
		reason emulator.CmioYieldReason
		start  uint64
	}{
		{"rejected closing", emulator.ManualYieldReasonRejected, 0},
		{"saturated closing", emulator.ManualYieldReasonAccepted, math.MaxUint64 - 2},
		{"opening after exception", emulator.ManualYieldReasonException, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, boundary, payload := stoppedTemplate, start, stopped.RawData
			if tc.reason != emulator.ManualYieldReasonException {
				path, boundary = storeDisputeAnvilMachine(t, tc.reason, tc.start)
			}
			runtime, err := machine.Load(ctx, log, machine.DefaultConfig(path))
			require.NoError(t, err)
			defer func() { require.NoError(t, runtime.Close()) }()
			oracle, _, _, err := emulator.SpawnServer("127.0.0.1:0", 2*time.Second)
			require.NoError(t, err)
			defer func() { require.NoError(t, oracle.ShutdownServer()); oracle.Delete() }()
			require.NoError(t, oracle.Load(path, ""))
			nativeStart := emulator.Hash(boundary)
			require.NoError(t, oracle.SendCmioResponse(uint16(machine.AdvanceStateRequest), payload, &nativeStart))
			_, err = oracle.Run(math.MaxUint64)
			require.NoError(t, err)
			before, err := oracle.GetRootHash()
			require.NoError(t, err)
			provider, counter := common.Address{}, closeCycle
			var transition machine.DisputeTransition
			if tc.reason == emulator.ManualYieldReasonException {
				result, err := runtime.Advance(ctx, payload, machine.Hash(boundary), nil)
				require.NoError(t, err)
				require.Equal(t, machine.CompletionStatusException, result.Status)
				require.Equal(t, *stopped.MachineHash, common.Hash(before))
				require.NoError(t, oracle.SendCmioResponse(uint16(machine.AdvanceStateRequest), suffix.RawData, &before))
				unexecuted, err := oracle.GetRootHash()
				require.NoError(t, err)
				require.Equal(t, *suffix.MachineHash, common.Hash(unexecuted))
				// CMIO leaves the native state fixed. STEP still runs the
				// first microarchitecture step of the input window.
				require.NoError(t, oracle.RunUarch(1))
				after, err := oracle.GetRootHash()
				require.NoError(t, err)
				transition = machine.DisputeTransition{Before: machine.Hash(before),
					After: machine.Hash(after), Opening: true, Input: suffix.RawData}
				provider = consensusAddress
				counter = new(big.Int).Lsh(big.NewInt(1), uint(inputSpanBits))
			} else {
				rejected, err := machine.PositionDisputeMachine(ctx, runtime, machine.Hash(boundary), payload, 1<<18, 0)
				require.NoError(t, err)
				require.Equal(t, tc.reason == emulator.ManualYieldReasonRejected, rejected)
				want := before
				if rejected {
					want = nativeStart
					require.NotEqual(t, before, want, "rejected input must change the root before the closing rollback")
				}
				transition = machine.DisputeTransition{Before: machine.Hash(before), After: machine.Hash(want), Closing: true}
			}
			proof, err := machine.BuildDisputeWitness(ctx, runtime, transition)
			require.NoError(t, err)
			got, err := step.TransitionState(opts, transition.Before, counter, proof, provider)
			require.NoError(t, err)
			require.Equal(t, transition.After, machine.Hash(got))
			t.Logf("verified deployed transition=%s counter=%s expected=%x", verifier, counter, transition.After)
		})
	}
}
