// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
)

func (s *EchoPrtSuite) requirePublisherPolicy(policy model.DefaultBlock) {
	s.T().Helper()
	if !isNodeSelfManaged() {
		s.T().Skip("publisher scenarios require a test-managed node")
	}
	actual, err := config.GetBlockchainDefaultBlock()
	s.Require().NoError(err)
	if actual != policy {
		s.T().Skipf("publisher scenario runs under %s, configured policy is %s", policy, actual)
	}
}

func (s *EchoPrtSuite) publisherProxy() *publisherRPCProxy {
	s.T().Helper()
	ctx, t := s.ctx, s.T()
	setAnvilIntervalMining(ctx, t, 0)
	setAnvilAutomine(ctx, t, true)
	terminateCollectionNodeAtSuiteEnd = true
	proxy := newPublisherRPCProxy(t, envOrDefault(config.BLOCKCHAIN_HTTP_ENDPOINT, "http://localhost:8545"))
	t.Cleanup(func() {
		proxy.releaseAll()
		if sharedNode != nil {
			stopCollectionNode(t)
		}
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		require.NoError(t, anvilRPC(cleanup, "evm_setAutomine", true))
		require.NoError(t, anvilRPC(cleanup, "evm_setIntervalMining", 1))
		startSharedNode(t)
	})
	return proxy
}

func startPublisherNode(t *testing.T, proxy *publisherRPCProxy, readLimit, cadence string, env ...string) {
	t.Helper()
	if sharedNode != nil {
		stopCollectionNode(t)
	}
	settings := append([]string{
		config.BLOCKCHAIN_HTTP_ENDPOINT + "=" + proxy.URL,
		config.PRT_DISPUTE_READ_TIMEOUT + "=" + readLimit,
		config.PRT_POLLING_INTERVAL + "=" + cadence,
	}, env...)
	startSharedNodeWithEnv(t, settings...)
}

func publisherRepository(ctx context.Context, t testing.TB) repository.Repository {
	t.Helper()
	dsn, err := config.GetDatabaseConnection()
	require.NoError(t, err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	require.NoError(t, err)
	t.Cleanup(func() { repo.Close() })
	return repo
}

func publisherCursor(ctx context.Context, t testing.TB, repo repository.Repository, app string,
	target common.Address, height uint64,
) *model.Tournament {
	t.Helper()
	var row *model.Tournament
	err := pollUntil(ctx, 100*time.Millisecond, func() (bool, error) {
		var err error
		row, err = repo.GetTournament(ctx, app, target.Hex())
		return row != nil && row.Snapshot.AsOfBlock >= height, err
	})
	require.NoError(t, err, "wait for %s tournament cursor through %d", target.Hex(), height)
	return row
}

func publisherSelector(t testing.TB, method string) []byte {
	t.Helper()
	contract, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	fn, ok := contract.Methods[method]
	require.True(t, ok, "fixture references method %s on Dave beta.1", method)
	return fn.ID
}

func publisherSigner(ctx context.Context, t testing.TB, client *ethclient.Client) common.Address {
	t.Helper()
	const devnetPrtSignerIndex uint32 = 6
	return transactorForMnemonicIndex(ctx, t, client, devnetPrtSignerIndex).From
}

func (s *EchoPrtSuite) TestPublisherLatestCutsAheadRoot() {
	s.requirePublisherPolicy(model.DefaultBlock_Latest)
	ctx, cancel := context.WithTimeout(s.ctx, 3*time.Minute)
	defer cancel()
	t, r := s.T(), s.Require()
	s.SetExpectedLogs(t, anvilBlockOutOfRangeAllowlist)
	setAnvilIntervalMining(ctx, t, 0)
	setAnvilAutomine(ctx, t, true)
	f := newActiveFixture(ctx, t, s.ethClient, envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp"), model.DefaultBlock_Latest)
	d := &activeDispute{passiveDisputeFixture: f, rival: f.actors[0], nodeSigner: publisherSigner(ctx, t, s.ethClient)}
	rootAddress := *f.epoch.TournamentAddress
	root := f.layers[0].contract
	r.NoError(anvilMine(ctx, 1))
	d.waitNodeJoined(root, *f.epoch.Commitment)

	// At L the node owes the first advance. Its earlier join gives it the
	// running clock. Stop before pairing so it cannot advance during setup.
	proxy := s.publisherProxy()
	stopCollectionNode(t)
	rivalState := crypto.Keccak256Hash(f.epoch.MachineHash[:], []byte("first fixture participant"))
	rival := newEqualRivalTree(r, rivalState, *f.epoch.MachineHash, f.layers[0].descriptor.Height)
	rivalRoot := rivalJoin(f, root, d.rival, rival)
	id := d.matchWithNodeFirst(rootAddress, *f.epoch.Commitment, rivalRoot)
	view := d.matchView(rootAddress, id)
	r.Equal(model.MatchPhaseBisecting, view.Phase)
	r.Equal(model.CommitmentSideOne, view.Bisecting.Responder)
	live, err := s.ethClient.HeaderByNumber(ctx, nil)
	r.NoError(err)
	advance := publisherSelector(t, "advanceMatch")
	exactCall := proxy.hold(func(query publisherRPCRequest) bool {
		call := query.call()
		return query.isCall(rootAddress, advance) && call.From == d.nodeSigner && call.Gas > 0
	})
	startPublisherNode(t, proxy, "20", "1")
	// Let the stored worker prepare the move. Before its exact simulation
	// returns, advance to L. A recheck at a new hash has to read the root
	// again, while a recheck at the same hash can reuse the checked view.
	preflight := exactCall.next(ctx, t)
	r.Equal(publisherRPCBlock{Object: true, Hash: live.Hash()}, preflight.query.block())
	r.NoError(anvilMine(ctx, 1))
	live, err = s.ethClient.HeaderByNumber(ctx, nil)
	r.NoError(err)
	gate := proxy.hold(func(query publisherRPCRequest) bool { return query.isNonce(d.nodeSigner) })
	exactCall.release()
	round := waitPublisherSenderRound(ctx, t, d.nodeSigner, live.Hash(), gate)
	recheck := round.first
	r.Greater(recheck.index, preflight.index)

	// The third join stays dangling and cannot change the existing match.
	otherState := crypto.Keccak256Hash(f.epoch.MachineHash[:], []byte("independent fixture participant"))
	third := newEqualRivalTree(r, otherState, *f.epoch.MachineHash, f.layers[0].descriptor.Height)
	thirdRoot := rivalJoin(f, root, f.actors[1], third)
	thirdJoin := f.receipts[len(f.receipts)-1]
	r.Equal(live.Number.Uint64()+1, thirdJoin.BlockNumber.Uint64())
	repo := publisherRepository(ctx, t)
	row := publisherCursor(ctx, t, repo, f.appName, rootAddress, thirdJoin.BlockNumber.Uint64())
	r.Equal(thirdJoin.BlockNumber.Uint64(), row.Snapshot.AsOfBlock)
	stored, err := repo.GetCommitment(ctx, f.appName, f.epoch.Index, rootAddress.Hex(), thirdRoot.Hex())
	r.NoError(err)
	r.NotNil(stored)
	r.Equal(thirdJoin.BlockNumber.Uint64(), stored.BlockNumber)
	t.Logf("held root recheck at L=%d with committed C=%d and third join J=%d",
		live.Number.Uint64(), row.Snapshot.AsOfBlock, stored.BlockNumber)
	// The observer already committed C. Start the trace here so its reads
	// at L from before the projection advanced cannot satisfy the witness.
	afterProjection := proxy.recordCount()
	recheck.allow()
	next := gate.next(ctx, t)
	simulation, found := round.preflightBefore(t, proxy, next, rootAddress, advance)
	r.True(found, "the recheck must preflight the same move before a new sender round")
	tx, receipt := publisherMinedAction(ctx, t, s.ethClient, proxy, simulation.index, d.nodeSigner, rootAddress, advance)
	requirePublisherCounters(t, proxy, afterProjection, simulation.index, rootAddress, live.Hash())
	requireNoPublisherColdLogs(ctx, t, s.ethClient, proxy, afterProjection, simulation.index, rootAddress, live.Number.Uint64())
	r.Equal(thirdJoin.BlockNumber.Uint64()+1, receipt.BlockNumber.Uint64())
	after := d.matchView(rootAddress, id)
	r.Equal(model.CommitmentSideTwo, after.Bisecting.Responder)
	r.Equal(view.Bisecting.CurrentHeight-1, after.Bisecting.CurrentHeight)
	t.Logf("publisher advanced %s in the held round at L=%d with C=%d, tx=%s", rootAddress,
		live.Number.Uint64(), row.Snapshot.AsOfBlock, tx.Hash())
	gate.release()
}

func publisherMinedAction(ctx context.Context, t testing.TB, client *ethclient.Client, proxy *publisherRPCProxy, from int,
	signer, target common.Address, selector []byte,
) (*types.Transaction, *types.Receipt) {
	t.Helper()
	var tx types.Transaction
	request := proxy.waitRecord(ctx, t, from, "sender must publish the transaction in its admitted round",
		func(record publisherRPCRecord) bool {
			if record.Method != "eth_sendRawTransaction" || len(record.Params) != 1 || !record.succeeded() {
				return false
			}
			var wire hexutil.Bytes
			if err := json.Unmarshal(record.Params[0], &wire); err != nil || tx.UnmarshalBinary(wire) != nil ||
				tx.To() == nil || *tx.To() != target || !bytes.HasPrefix(tx.Data(), selector) {
				return false
			}
			from, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), &tx)
			return err == nil && from == signer
		})
	var accepted common.Hash
	require.NoError(t, json.Unmarshal(request.response.Result, &accepted))
	require.Equal(t, tx.Hash(), accepted)
	receipt := waitReceipt(ctx, t, client, &tx)
	require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status)
	require.Equal(t, tx.Hash(), receipt.TxHash)
	return &tx, receipt
}

func requirePublisherCounters(t testing.TB, proxy *publisherRPCProxy, first, last int, target common.Address, hash common.Hash) {
	t.Helper()
	require.Empty(t, publisherMissingCounter(t, proxy, first, last, target, hash), "compare all six counters at %s", hash)
}

func publisherMissingCounter(t testing.TB, proxy *publisherRPCProxy, first, last int, target common.Address, hash common.Hash) string {
	t.Helper()
	records := proxy.recordsSince(first)
	block := publisherRPCBlock{Object: true, Hash: hash}
	for _, method := range []string{"getCommitmentJoinedCount", "getMatchCreatedCount", "getMatchAdvancedCount",
		"getLeafMatchSealedCount", "getMatchDeletedCount", "getNewInnerTournamentCount"} {
		selector := publisherSelector(t, method)
		found := false
		for _, entry := range records {
			if entry.index >= last {
				break
			}
			if entry.isCall(target, selector) && entry.succeeded() && entry.block() == block {
				found = true
				break
			}
		}
		if !found {
			return method
		}
	}
	return ""
}

func requireNoPublisherColdLogs(ctx context.Context, t testing.TB, client *ethclient.Client, proxy *publisherRPCProxy,
	first, last int, target common.Address, through uint64,
) {
	t.Helper()
	for _, record := range proxy.recordsSince(first) {
		if record.index >= last || record.Method != "eth_getLogs" || len(record.Params) != 1 ||
			!bytes.Contains(bytes.ToLower(record.Params[0]), []byte(fmt.Sprintf("0x%x", target[:]))) {
			continue
		}
		var filter struct {
			Hash common.Hash `json:"blockHash"`
		}
		require.NoError(t, json.Unmarshal(record.Params[0], &filter))
		require.NotEqual(t, common.Hash{}, filter.Hash, "do not perform ranged log reads for the root")
		header, err := client.HeaderByHash(ctx, filter.Hash)
		require.NoError(t, err)
		require.Greater(t, header.Number.Uint64(), through, "only the observer may need the newer block's logs")
	}
}

type publisherRootFixture struct {
	name         string
	app          common.Address
	consensus    common.Address
	address      common.Address
	root         *itournament.ITournament
	close        uint64
	beforeDeploy uint64
}

func deployPublisherRoot(ctx context.Context, t testing.TB, client *ethclient.Client, name string) publisherRootFixture {
	t.Helper()
	// Start before the deploy transaction so the foreclosure scan also covers
	// any interval between deploying the application and sealing the root.
	beforeDeploy, err := client.BlockNumber(ctx)
	require.NoError(t, err)
	app, consensus, err := deployApplicationWithConsensus(ctx, name,
		envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp"), prtFlag, "--salt", uniqueSalt())
	require.NoError(t, err)
	address, closeBlock := prtProtectionEnd(ctx, t, client, common.HexToAddress(consensus), 0)
	root, err := itournament.NewITournament(address, client)
	require.NoError(t, err)
	return publisherRootFixture{
		name: name, app: common.HexToAddress(app), consensus: common.HexToAddress(consensus),
		address: address, root: root, close: closeBlock, beforeDeploy: beforeDeploy,
	}
}

func (f publisherRootFixture) computed(ctx context.Context, t testing.TB) *model.Epoch {
	t.Helper()
	epoch, err := waitForEpochStatus(ctx, t, f.name, 0, model.EpochStatus_ClaimComputed)
	require.NoError(t, err)
	require.Equal(t, &f.address, epoch.TournamentAddress)
	require.NotNil(t, epoch.Commitment)
	require.NotNil(t, epoch.MachineHash)
	return epoch
}

func (f publisherRootFixture) requireJoin(ctx context.Context, t testing.TB, client *ethclient.Client, proxy *publisherRPCProxy,
	from int, epoch *model.Epoch,
) *types.Receipt {
	t.Helper()
	signer := publisherSigner(ctx, t, client)
	tx, receipt := publisherMinedAction(ctx, t, client, proxy, from, signer, f.address, publisherSelector(t, "joinTournament"))
	opts := &bind.CallOpts{Context: ctx, BlockHash: receipt.BlockHash}
	bond, err := f.root.BondValue(opts)
	require.NoError(t, err)
	require.Positive(t, bond.Sign())
	require.Zero(t, bond.Cmp(tx.Value()), "publish exactly the factory bond")
	require.Less(t, receipt.BlockNumber.Uint64(), f.close)
	standing, err := f.root.CommitmentStanding(opts, *epoch.Commitment)
	require.NoError(t, err)
	require.True(t, standing.Joined)
	require.Equal(t, *epoch.MachineHash, common.Hash(standing.FinalState))
	require.Equal(t, signer, standing.Claimer)
	return receipt
}

func (s *EchoPrtSuite) TestPublisherReportsReadLimitAndRetries() {
	s.requirePublisherPolicy(model.DefaultBlock_Latest)
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
	defer cancel()
	t, r := s.T(), s.Require()
	proxy := s.publisherProxy()
	stopCollectionNode(t)
	s.appName = uniqueAppName("publisher-read-limit")
	f := deployPublisherRoot(ctx, t, s.ethClient, s.appName)
	// Keep the same head for policy and action while the node prepares the join.
	r.NoError(anvilMine(ctx, 1))
	head, err := s.ethClient.HeaderByNumber(ctx, nil)
	r.NoError(err)
	signer := publisherSigner(ctx, t, s.ethClient)
	nonces := proxy.hold(func(query publisherRPCRequest) bool { return query.isNonce(signer) })
	const readLimitSeconds = 2
	startPublisherNode(t, proxy, strconv.Itoa(readLimitSeconds), "4")
	round := waitPublisherSenderRound(ctx, t, signer, head.Hash(), nonces)
	repo := publisherRepository(ctx, t)
	epoch := f.computed(ctx, t)
	publisherCursor(ctx, t, repo, f.name, f.address, head.Number.Uint64())
	bond := publisherSelector(t, "bondValue")
	holdBond := proxy.hold(func(query publisherRPCRequest) bool {
		return query.isCall(f.address, bond) && query.block() == (publisherRPCBlock{Object: true, Hash: head.Hash()})
	})
	nonces.release()
	hit := holdBond.next(ctx, t)
	r.Greater(hit.index, round.first.index)
	proxy.waitRecord(ctx, t, hit.index, "the read limit must cancel the held bond request", func(record publisherRPCRecord) bool {
		return record.index == hit.index && record.canceled
	})
	timeout := ExpectedLog{
		Pattern: regexp.MustCompile(fmt.Sprintf(
			`(?i)PRT root join read timed out.*application=%s.*epoch_index=0.*join_close_block=%d.*\belapsed=(\S+)`,
			regexp.QuoteMeta(f.name), f.close)),
		Level: LevelWarn, Required: true, Reason: "cut read reports the authenticated root deadline and elapsed time",
	}
	requirePrtProtectionLogs(ctx, t, &s.LogChecker, timeout)
	logs, err := os.ReadFile(os.Getenv("CARTESI_TEST_NODE_LOG_FILE")) //nolint:gosec // The fixture supplies the node log path.
	r.NoError(err)
	match := timeout.Pattern.FindStringSubmatch(stripANSI(string(logs)))
	r.Len(match, 2)
	elapsed, err := time.ParseDuration(match[1])
	r.NoError(err)
	r.GreaterOrEqual(elapsed, readLimitSeconds*time.Second)
	standing, err := f.root.CommitmentStanding(&bind.CallOpts{Context: ctx}, *epoch.Commitment)
	r.NoError(err)
	r.False(standing.Joined)
	holdBond.release()
	receipt := f.requireJoin(ctx, t, s.ethClient, proxy, hit.index+1, epoch)
	t.Logf("publisher canceled bounded read of %s and then joined in block %d before %d", f.address, receipt.BlockNumber, f.close)
	s.requirePublisherRecoveryReadLimit(ctx, proxy, repo, f, epoch, signer, strconv.Itoa(readLimitSeconds))
}

func (s *EchoPrtSuite) requirePublisherRecoveryReadLimit(
	ctx context.Context, proxy *publisherRPCProxy, repo repository.Repository, f publisherRootFixture,
	epoch *model.Epoch, signer common.Address, readLimit string,
) {
	t, r := s.T(), s.Require()
	t.Helper()

	// Settle through a distinct signer while the publisher is stopped. An
	// accepted root with an unpaid bond is a recovery candidate, not a defense.
	stopCollectionNode(t)
	publisherMineTo(ctx, t, s.ethClient, f.close)
	dave, err := idaveconsensus.NewIDaveConsensus(f.consensus, s.ethClient)
	r.NoError(err)
	accepted := s.acceptPrtEpochAsExternalSigner(dave, f.consensus, epoch, signer)
	opts := &bind.CallOpts{Context: ctx, BlockHash: accepted.BlockHash}
	recovery, err := f.root.BondRecovery(opts)
	r.NoError(err)
	r.Equal(uint8(bondDispositionRecoverable), recovery.Disposition)
	r.Equal(signer, recovery.Claimer)
	r.Positive(recovery.Payment.Sign())

	nonces := proxy.hold(func(query publisherRPCRequest) bool { return query.isNonce(signer) })
	startPublisherNode(t, proxy, readLimit, "4")
	row := publisherCursor(ctx, t, repo, f.name, f.address, accepted.BlockNumber.Uint64())
	r.Equal(model.BondDispositionRecoverable, row.Snapshot.BondRecovery.Disposition)
	r.Equal(&signer, row.Snapshot.BondRecovery.Claimer)
	recoverySelector := publisherSelector(t, "bondRecovery")
	holdRecovery := proxy.hold(func(query publisherRPCRequest) bool {
		return query.isCall(f.address, recoverySelector) && query.block() == (publisherRPCBlock{Object: true, Hash: accepted.BlockHash})
	})
	nonces.release()
	hit := holdRecovery.next(ctx, t)
	proxy.waitRecord(ctx, t, hit.index, "the read limit must cancel the held recovery request", func(record publisherRPCRecord) bool {
		return record.index == hit.index && record.canceled
	})
	timeout := ExpectedLog{
		Pattern: regexp.MustCompile(fmt.Sprintf(
			`(?i)condition=prt_tournament_evidence_incomplete.*application=%s.*cause=path_timeout.*action="recover bond"`,
			regexp.QuoteMeta(f.app.Hex()))),
		Level: LevelWarn, Required: true, Reason: "the bounded recovery reports which read was cut",
	}
	requirePrtProtectionLogs(ctx, t, &s.LogChecker, timeout)
	stillRecoverable, err := f.root.BondRecovery(&bind.CallOpts{Context: ctx})
	r.NoError(err)
	r.Equal(uint8(bondDispositionRecoverable), stillRecoverable.Disposition)
	holdRecovery.release()

	recoverBond := publisherSelector(t, "tryRecoveringBond")
	_, receipt := publisherMinedAction(ctx, t, s.ethClient, proxy, hit.index+1, signer, f.address, recoverBond)
	recovered, err := f.root.BondRecovery(&bind.CallOpts{Context: ctx, BlockHash: receipt.BlockHash})
	r.NoError(err)
	r.Equal(uint8(bondDispositionRecovered), recovered.Disposition)
	events, err := f.root.FilterBondRecovered(&bind.FilterOpts{
		Start: receipt.BlockNumber.Uint64(), End: new(receipt.BlockNumber.Uint64()), Context: ctx,
	}, [][32]byte{*epoch.Commitment}, []common.Address{signer})
	r.NoError(err)
	defer events.Close()
	r.True(events.Next())
	r.Equal(receipt.TxHash, events.Event.Raw.TxHash)
	r.Equal(receipt.BlockHash, events.Event.Raw.BlockHash)
	r.NoError(events.Error())
	t.Logf("publisher canceled bounded recovery of %s at block %d and recovered in tx %s",
		f.address, accepted.BlockNumber.Uint64(), receipt.TxHash)
}

func (s *EchoPrtSuite) TestPublisherReportsClosedRootWithoutReaderCursor() {
	ctx, cancel := context.WithTimeout(s.ctx, 3*time.Minute)
	defer cancel()
	t, r := s.T(), s.Require()
	if !isNodeSelfManaged() {
		t.Skip("publisher scenarios require a test-managed node")
	}
	policy, err := config.GetBlockchainDefaultBlock()
	r.NoError(err)
	if policy != model.DefaultBlock_Latest && policy != model.DefaultBlock_Finalized {
		t.Skipf("closure scenario runs under latest or finalized, configured policy is %s", policy)
	}
	proxy := s.publisherProxy()
	stopCollectionNode(t)
	signer := publisherSigner(ctx, t, s.ethClient)
	balance, err := s.ethClient.BalanceAt(ctx, signer, nil)
	r.NoError(err)
	r.NoError(anvilSetBalance(ctx, signer.Hex(), "0x0"))
	defer func() {
		restore, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		r.NoError(anvilSetBalance(restore, signer.Hex(), hexutil.EncodeBig(balance)))
	}()

	s.appName = uniqueAppName("publisher-closed-root")
	unjoined := deployPublisherRoot(ctx, t, s.ethClient, s.appName)
	joined := deployPublisherRoot(ctx, t, s.ethClient, uniqueAppName("publisher-exact-join"))
	deployed, err := s.ethClient.BlockNumber(ctx)
	r.NoError(err)
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, deployed))
	s.SetExpectedLogs(t, anvilBlockOutOfRangeAllowlist, ExpectedLog{
		Pattern: regexp.MustCompile(fmt.Sprintf("(?i)PRT signer cannot fund tournament join.*address=(%s|%s)",
			unjoined.app.Hex(), joined.app.Hex())),
		Level: LevelError, Required: true, Reason: "the fixture leaves the node signer without funds",
	}, ExpectedLog{
		Pattern: regexp.MustCompile(fmt.Sprintf("(?i)condition=prt_root_no_winner.*address=%s", unjoined.app.Hex())),
		Level:   LevelError, Required: true, Reason: "the unjoined root has no winner at close",
	})
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		r.NoError(disableApplication(cleanup, joined.name))
	})
	startPublisherNode(t, proxy, "15", "1", config.LOG_LEVEL+"=debug")
	repo := publisherRepository(ctx, t)
	unjoinedEpoch := unjoined.computed(ctx, t)
	joinedEpoch := joined.computed(ctx, t)
	actor := transactorForMnemonicIndex(ctx, t, s.ethClient, passiveActorOneIndex)
	r.NotEqual(signer, actor.From)
	_, exactFinal := joinForeclosureEvidence(ctx, t, s.ethClient, actor, joinedEpoch, true)
	r.Equal(*joinedEpoch.MachineHash, exactFinal)

	application, err := iapplication.IApplicationMetaData.GetAbi()
	r.NoError(err)
	predicate := application.Methods["isForeclosed"].ID
	// The reader uses a block number. The observer's closure evidence is
	// pinned by hash and can progress while the reader's call stays held.
	reader := proxy.hold(func(query publisherRPCRequest) bool {
		block := query.block()
		return !block.Object && (query.isCall(unjoined.app, predicate) || query.isCall(joined.app, predicate))
	})
	before := min(unjoined.close, joined.close) - 1
	publisherMineTo(ctx, t, s.ethClient, before)
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, before))
	reader.next(ctx, t)
	for _, f := range []publisherRootFixture{unjoined, joined} {
		app, err := repo.GetApplication(ctx, f.name)
		r.NoError(err)
		r.Less(app.LastForecloseCheckBlock, f.close)
	}
	publisherCursor(ctx, t, repo, unjoined.name, unjoined.address, before)
	open, err := unjoined.root.TournamentStanding(&bind.CallOpts{Context: ctx, BlockNumber: new(big.Int).SetUint64(before)})
	r.NoError(err)
	r.True(open.AcceptsJoins)
	closePattern := fmt.Sprintf("(?i)PRT root join window closed without the exact commitment.*%s.*%s.*join_close_block=%d",
		unjoined.address.Hex(), unjoinedEpoch.Commitment.Hex(), unjoined.close)
	const closeCondition = ".*condition=prt_root_join_window_closed"
	closedReport := ExpectedLog{
		Pattern: regexp.MustCompile(closePattern + closeCondition),
		Level:   LevelError, Required: true, ExactlyOnce: true, Reason: "unjoined eligible epoch closes while reader coverage is behind",
	}
	_, unmatched := scanNodeLogsBetween(t, s.logStart, time.Now(), []ExpectedLog{closedReport})
	r.Equal([]int{0}, unmatched, "the closure diagnostic must wait for D")
	checks := []struct {
		fixture publisherRootFixture
		epoch   *model.Epoch
		joined  bool
	}{
		{unjoined, unjoinedEpoch, false}, {joined, joinedEpoch, true},
	}
	for _, check := range checks {
		f := check.fixture
		publisherMineTo(ctx, t, s.ethClient, f.close)
		r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, f.close))
		h, err := s.ethClient.HeaderByNumber(ctx, new(big.Int).SetUint64(f.close))
		r.NoError(err)
		atClose := &bind.CallOpts{Context: ctx, BlockHash: h.Hash()}
		standing, err := f.root.CommitmentStanding(atClose, *check.epoch.Commitment)
		r.NoError(err)
		r.Equal(check.joined, standing.Joined)
		if !check.joined {
			window, err := f.root.TournamentStanding(atClose)
			r.NoError(err)
			r.False(window.AcceptsJoins)
			r.False(window.HasCandidate)
			r.Equal(f.close, window.FinishedAt)
			count, err := f.root.GetCommitmentJoinedCount(atClose)
			r.NoError(err)
			r.Zero(count.Sign())
		}
		contract, err := iapplication.NewIApplication(f.app, s.ethClient)
		r.NoError(err)
		foreclosed, err := contract.IsForeclosed(&bind.CallOpts{Context: ctx, BlockHash: h.Hash()})
		r.NoError(err)
		r.False(foreclosed)
		through := f.close
		events, err := contract.FilterForeclosure(&bind.FilterOpts{Context: ctx, Start: f.beforeDeploy, End: &through})
		r.NoError(err)
		r.False(events.Next(), "no foreclosure occurred before or at the close")
		r.NoError(events.Error())
		r.NoError(events.Close())
		if !check.joined {
			// The fixture stops the policy at D. Require the diagnostic's
			// own observation block, not just a log after we mined to D.
			atDeadline := closedReport
			atDeadline.Pattern = regexp.MustCompile(closePattern + fmt.Sprintf(`.*\bobservation_block=%d\b`, f.close) + closeCondition)
			requirePrtProtectionLogs(ctx, t, &s.LogChecker, atDeadline)
		}
	}
	requirePrtProtectionLogs(ctx, t, &s.LogChecker, ExpectedLog{
		Pattern: regexp.MustCompile(fmt.Sprintf("(?i)PRT root join window covered by exact commitment.*%s.*%s.*join_close_block=%d",
			joined.address.Hex(), joinedEpoch.Commitment.Hex(), joined.close)),
		Level: LevelDebug, Required: true, Reason: "closure checked a join of the exact commitment by another signer",
	})
	for _, f := range []publisherRootFixture{unjoined, joined} {
		app, err := repo.GetApplication(ctx, f.name)
		r.NoError(err)
		r.Less(app.LastForecloseCheckBlock, f.close, "reader must still be behind at the observed close")
		t.Logf("closure checked %s at D=%d with reader cursor=%d", f.address, f.close, app.LastForecloseCheckBlock)
	}
	reader.release()
}

func publisherMineTo(ctx context.Context, t testing.TB, client *ethclient.Client, target uint64) {
	t.Helper()
	head, err := client.BlockNumber(ctx)
	require.NoError(t, err)
	if target <= head {
		return
	}
	require.LessOrEqual(t, target-head, uint64(maxBlocksToMine))
	require.NoError(t, anvilMine(ctx, int(target-head))) //nolint:gosec // Bounded by maxBlocksToMine.
}

func (s *EchoPrtSuite) TestPublisherFinalizedCutsAheadChild() {
	const policy = model.DefaultBlock_Finalized
	s.requirePublisherPolicy(policy)
	ctx, cancel := context.WithTimeout(s.ctx, 7*time.Minute)
	defer cancel()
	t, r := s.T(), s.Require()
	s.SetExpectedLogs(t, anvilBlockOutOfRangeAllowlist)
	d, app, input := prepareActiveDisputeInputAtPolicy(ctx, t, s.ethClient,
		envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp"), policy)
	d.state, _ = rivalState(ctx, t, app.TemplateURI, d.start, input.RawData)
	r.NotEqual(*d.epoch.MachineHash, d.state)
	rootAddress := *d.epoch.TournamentAddress
	root, err := itournament.NewITournament(rootAddress, s.ethClient)
	r.NoError(err)
	d.waitNodeJoined(root, *d.epoch.Commitment)
	// Use the last leaf in the padding. This keeps the test on the real
	// emulated opening path without collecting an entire input at cycle 0.
	rivalRootTree := newLastLeafRivalTree(r, d.state, d.epoch.CommitmentProof, model.Log2EpochComputationHashLeafCount)
	rivalRoot := rivalJoin(d.passiveDisputeFixture, root, d.rival, rivalRootTree)
	id := d.matchWithNodeFirst(rootAddress, *d.epoch.Commitment, rivalRoot)
	d.rivalPlay(root, rootAddress, id, true, rivalRootTree, nil)
	childAddress := d.childOf(root, id)
	child, err := itournament.NewITournament(childAddress, s.ethClient)
	r.NoError(err)
	descriptor, err := child.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	r.NoError(err)
	created := descriptor.StartInstant
	repo := publisherRepository(ctx, t)
	baseCycle, err := model.Uint256FromBig(descriptor.BaseCycle)
	r.NoError(err)
	key := repository.ChildOpeningKey{ApplicationID: app.ID, EpochIndex: d.epoch.Index, BaseCycle: baseCycle}
	var opening *repository.ChildOpening
	r.NoError(pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
		opening, err = repo.GetChildOpening(ctx, key)
		return opening != nil, err
	}), "the node prepares the child while policy is still below its creation")
	r.True(opening.Valid())
	policyBefore, err := s.ethClient.HeaderByNumber(ctx, big.NewInt(rpc.FinalizedBlockNumber.Int64()))
	r.NoError(err)
	r.Less(policyBefore.Number.Uint64(), created)
	proxy := s.publisherProxy()
	stopCollectionNode(t)
	join := publisherSelector(t, "joinTournament")
	policyAfter, err := s.ethClient.HeaderByNumber(ctx, big.NewInt(rpc.FinalizedBlockNumber.Int64()))
	r.NoError(err)
	r.Equal(policyBefore.Hash(), policyAfter.Hash(), "policy must stay below child creation during shutdown")
	local, err := child.CommitmentStanding(&bind.CallOpts{Context: ctx}, opening.Root)
	r.NoError(err)
	r.False(local.Joined, "the local child commitment must be absent before advancing policy")

	// J belongs to the first live read and to a subsequently committed
	// prefix. It must not be returned as a policy standing at P=X.
	thirdTree := newEqualRivalTree(r, d.state, common.Hash(descriptor.InitialHash), descriptor.Height)
	thirdRoot := rivalJoin(d.passiveDisputeFixture, child, d.rival, thirdTree)
	thirdJoin := d.receipts[len(d.receipts)-1]
	r.Equal(created+1, thirdJoin.BlockNumber.Uint64(), "the competing join must be exactly one block beyond P")
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, created))
	pinned, err := s.ethClient.HeaderByNumber(ctx, big.NewInt(rpc.FinalizedBlockNumber.Int64()))
	r.NoError(err)
	r.Equal(created, pinned.Number.Uint64())
	live, err := s.ethClient.HeaderByNumber(ctx, nil)
	r.NoError(err)
	r.GreaterOrEqual(live.Number.Uint64()-created, uint64(64), "run this scenario in delivery-finalized with a 32-slot epoch")
	r.GreaterOrEqual(live.Number.Uint64(), thirdJoin.BlockNumber.Uint64())
	nonces := proxy.hold(func(query publisherRPCRequest) bool { return query.isNonce(d.nodeSigner) })
	startPublisherNode(t, proxy, "30", "1")
	round := waitPublisherSenderRound(ctx, t, d.nodeSigner, live.Hash(), nonces)
	for _, tournament := range []common.Address{rootAddress, childAddress} {
		row := publisherCursor(ctx, t, repo, d.appName, tournament, created)
		r.Equal(created, row.Snapshot.AsOfBlock)
	}
	daveABI, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	r.NoError(err)
	factoryCall := daveABI.Methods["getTournamentFactory"].ID
	secondRead := proxy.hold(func(query publisherRPCRequest) bool {
		return query.isCall(app.IConsensusAddress, factoryCall) &&
			query.block() == (publisherRPCBlock{Object: true, Hash: pinned.Hash()})
	})
	round, policyRead := allowRoundsUntilPolicyRead(ctx, t, round, secondRead)
	r.Equal(pinned.Hash(), policyRead.query.block().Hash)
	r.Greater(policyRead.index, round.first.index)

	// Observe J at the newer finalized head while the policy read stays at X.
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, thirdJoin.BlockNumber.Uint64()))
	row := publisherCursor(ctx, t, repo, d.appName, childAddress, thirdJoin.BlockNumber.Uint64())
	r.Greater(row.Snapshot.AsOfBlock, created)
	r.LessOrEqual(row.Snapshot.AsOfBlock, live.Number.Uint64())
	stored, err := repo.GetCommitment(ctx, d.appName, d.epoch.Index, childAddress.Hex(), thirdRoot.Hex())
	r.NoError(err)
	r.NotNil(stored)
	r.Equal(thirdJoin.BlockNumber.Uint64(), stored.BlockNumber)
	oldThird, err := child.CommitmentStanding(&bind.CallOpts{Context: ctx, BlockHash: pinned.Hash()}, thirdRoot)
	r.NoError(err)
	r.False(oldThird.Joined, "the third-party join is not part of P")
	t.Logf("held child policy read at P=%d with committed C=%d, live L=%d and third join J=%d",
		created, row.Snapshot.AsOfBlock, live.Number.Uint64(), stored.BlockNumber)
	secondRead.release()

	simulation := round.allowRecheck(ctx, t, proxy, childAddress, join)
	requirePublisherCounters(t, proxy, round.first.index, policyRead.index, childAddress, live.Hash())
	requirePublisherCounters(t, proxy, policyRead.index, simulation.index, childAddress, pinned.Hash())
	requireNoPublisherColdLogs(ctx, t, s.ethClient, proxy, policyRead.index, simulation.index, childAddress, created)
	_, receipt := publisherMinedAction(ctx, t, s.ethClient, proxy, simulation.index, d.nodeSigner, childAddress, join)
	standing, err := child.CommitmentStanding(&bind.CallOpts{Context: ctx, BlockHash: receipt.BlockHash}, opening.Root)
	r.NoError(err)
	r.True(standing.Joined)
	r.Equal(d.nodeSigner, standing.Claimer)
	r.Equal(opening.FinalStateHash, common.Hash(standing.FinalState))
	t.Logf("publisher joined %s with P=%d, C=%d, L=%d and third join J=%d in its admitted round, tx=%s",
		childAddress, created, row.Snapshot.AsOfBlock, live.Number.Uint64(), thirdJoin.BlockNumber.Uint64(), receipt.TxHash)
	nonces.release()
}

func allowRoundsUntilPolicyRead(ctx context.Context, t testing.TB, round publisherSenderRound,
	secondRead *publisherRPCGate,
) (publisherSenderRound, *publisherRPCTicket) {
	t.Helper()
	head := round.first.query.block()
	for {
		round.first.allow()
		select {
		case hit := <-secondRead.hit:
			return round, hit
		case next := <-round.nonces.hit:
			// A cold restart can need another local worker pass to load the
			// stored proof. Every such pass still uses the original L and P.
			require.Equal(t, head, next.query.block())
			round.first = next
		case <-ctx.Done():
			t.Fatal("the publisher did not reach its policy child read")
		}
	}
}
