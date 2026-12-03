// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

const (
	sentryNoncePeriod    = uint64(3_000)
	sentryNonceCaseLimit = 10 * time.Minute
	sentryFixtureSlot    = uint64(1)
)

type stagedNonceApp struct {
	sentryTestApp
	hash  common.Hash
	stage uint64
}

type sentryNoncePair struct {
	a, b   stagedNonceApp
	proxy  *sentryRPCProxy
	head   *types.Header
	signer common.Address
	nonce  uint64
	vote   []byte
}

func prepareSentryNoncePair(ctx context.Context, t *testing.T, client *ethclient.Client) sentryNoncePair {
	t.Helper()
	proxy := newSentryRPCProxy(t)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		setAnvilIntervalMining(cleanup, t, 1)
		startSentryTestNode(t, "", false)
	})
	setAnvilIntervalMining(ctx, t, 1)
	startSentryTestNode(t, "", false)

	signer := sentryTestSigner(t)
	external := transactorForMnemonicIndex(ctx, t, client, 7).From
	manager := transactorForMnemonicIndex(ctx, t, client, 9).From
	opts := sentryDeployOptions{
		prefix: "sentry-nonce-a", dappPath: envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp"),
		period: sentryNoncePeriod, manager: manager, roster: []common.Address{signer, external},
	}
	a := deploySentryTestApp(ctx, t, client, opts)
	opts.prefix = "sentry-nonce-b"
	b := deploySentryTestApp(ctx, t, client, opts)
	require.Less(t, a.id, b.id, "the first eligible application must own the first vote")

	// These scenarios test one account's nonce. The deployment's empty
	// epoch lets both candidates use a chain-authenticated initial hash.
	ar := prepareOpenSentryRoot(ctx, t, client, a, 0)
	br := prepareOpenSentryRoot(ctx, t, client, b, 0)
	mineSentryThrough(ctx, t, client, max(ar.close, br.close))
	aa := requireNonceStage(ctx, t, client, a, ar, signer)
	bb := requireNonceStage(ctx, t, client, b, br, signer)

	setAnvilIntervalMining(ctx, t, 0)
	head, err := client.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	n, err := client.NonceAtHash(ctx, signer, head.Hash())
	require.NoError(t, err)
	pending, err := client.PendingNonceAt(ctx, signer)
	require.NoError(t, err)
	require.Equal(t, n, pending, "both candidates must be ready on an idle signer")
	for _, app := range []stagedNonceApp{aa, bb} {
		call := &bind.CallOpts{Context: ctx, BlockHash: head.Hash()}
		accept, err := app.dave.CanAcceptStagedTournamentResult(call)
		require.NoError(t, err)
		require.True(t, accept.IsTournamentResultStaged)
		require.False(t, accept.IsClaimStagingPeriodOver)
		require.False(t, accept.DoAllSentriesAgreeWithStagedTournamentResult)
		require.Less(t, head.Number.Uint64()+2, app.stage+sentryNoncePeriod, "both votes must still have time")
		requireNonceSlotUnused(t, call, app)
	}
	t.Logf("both epochs staged before the optional turn: A=%s at %d B=%s at %d H=%d/%s nonce=%d",
		a.address, aa.stage, b.address, bb.stage, head.Number.Uint64(), head.Hash(), n)
	return sentryNoncePair{a: aa, b: bb, proxy: proxy, head: head, signer: signer, nonce: n,
		vote: sentryMethod(t, "submitSentryClaim")}
}

func requireNonceStage(
	ctx context.Context, t *testing.T, client *ethclient.Client, app sentryTestApp, root sentryTestRoot, signer common.Address,
) stagedNonceApp {
	t.Helper()
	epoch, stage, err := waitForPRTStage(ctx, app.name, 0, app.dave)
	require.NoError(t, err, "ordinary staging must complete with the feature off")
	require.NotNil(t, epoch.Commitment)
	seal, err := app.dave.FilterEpochSealed(
		&bind.FilterOpts{Context: ctx, Start: root.start, End: &root.start}, []*big.Int{new(big.Int)},
	)
	require.NoError(t, err)
	defer seal.Close()
	require.True(t, seal.Next(), "empty epoch has a deployed seal")
	require.Zero(t, seal.Event.InputIndexLowerBound.Sign())
	require.Zero(t, seal.Event.InputIndexUpperBound.Sign())
	require.Equal(t, root.address, seal.Event.Tournament)
	expected := common.Hash(seal.Event.InitialMachineStateHash)
	require.Equal(t, root.initial, expected)
	require.False(t, seal.Next())
	require.NoError(t, seal.Error())
	require.NotNil(t, epoch.StagedAtBlock)
	require.Equal(t, stage, *epoch.StagedAtBlock)
	require.NotNil(t, epoch.MachineHash)
	require.Equal(t, expected, *epoch.MachineHash)
	call := &bind.CallOpts{Context: ctx, BlockNumber: new(big.Int).SetUint64(stage)}
	standing, err := root.view.CommitmentStanding(call, *epoch.Commitment)
	require.NoError(t, err)
	require.True(t, standing.Joined)
	require.Equal(t, signer, standing.Claimer)
	require.Equal(t, expected, common.Hash(standing.FinalState))
	// A winner's bond becomes recoverable before acceptance. Drain this
	// ordinary work while the feature is still off.
	waitForRootBondRecovered(ctx, t, require.New(t), client, root.address)
	recovered, err := root.view.FilterBondRecovered(&bind.FilterOpts{Context: ctx, Start: root.start},
		[][32]byte{*epoch.Commitment}, []common.Address{signer})
	require.NoError(t, err)
	defer recovered.Close()
	require.True(t, recovered.Next(), "the winning claimer receives the bond before the pool is frozen")
	event := recovered.Event
	require.Positive(t, event.Payment.Sign())
	require.False(t, recovered.Next())
	require.NoError(t, recovered.Error())
	receipt, err := client.TransactionReceipt(ctx, event.Raw.TxHash)
	require.NoError(t, err)
	require.Equal(t, uint64(types.ReceiptStatusSuccessful), receipt.Status)
	require.Equal(t, event.Raw.BlockHash, receipt.BlockHash)
	t.Logf("root bond recovered for %s in block %d before enabling the optional turn", app.address, event.Raw.BlockNumber)
	return stagedNonceApp{sentryTestApp: app, hash: expected, stage: stage}
}

func requireNonceSlotUnused(t testing.TB, call *bind.CallOpts, app stagedNonceApp) {
	t.Helper()
	claimed, err := app.dave.HasSentryClaimedInEpoch(call, new(big.Int), new(big.Int).SetUint64(sentryFixtureSlot))
	require.NoError(t, err)
	require.False(t, claimed)
	count, err := app.dave.GetSentryClaimCount(call, new(big.Int), app.hash)
	require.NoError(t, err)
	require.Zero(t, count.Sign())
}

func waitSentryPoolTransaction(
	ctx context.Context, t *testing.T, client *ethclient.Client, proxy *sentryRPCProxy, mark int,
	match func(sentryRPCRequest) bool,
) *types.Transaction {
	t.Helper()
	r := proxy.waitRequest(ctx, t, mark, match)
	require.NotNil(t, r.Tx)
	requireSentryPending(ctx, t, client, r.Tx)
	return r.Tx
}

func requireSentryPending(ctx context.Context, t testing.TB, client *ethclient.Client, tx *types.Transaction) {
	t.Helper()
	pool, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	require.NoError(t, pollUntil(pool, 100*time.Millisecond, func() (bool, error) {
		pooled, pending, err := client.TransactionByHash(ctx, tx.Hash())
		if errors.Is(err, ethereum.NotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !pending {
			return false, fmt.Errorf("expected %s in pool, already mined", tx.Hash())
		}
		require.Equal(t, tx.Hash(), pooled.Hash())
		return true, nil
	}), "wait for signed transaction %s to enter the real pool", tx.Hash())
}

func requireSentryTransactionSender(t testing.TB, tx *types.Transaction, signer common.Address) {
	t.Helper()
	from, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
	require.NoError(t, err)
	require.Equal(t, signer, from)
}

func waitSentryHeldVote(
	ctx context.Context, t *testing.T, client *ethclient.Client, pair sentryNoncePair, mark int,
) *types.Transaction {
	t.Helper()
	// Observe the first POST to either contract so an actual B-first
	// behavior cannot pass by reaching A later.
	pending, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	tx := waitSentryPoolTransaction(pending, t, client, pair.proxy, mark, func(r sentryRPCRequest) bool {
		return r.Tx != nil && (r.matchesMethod(pair.a.consensusAddress, pair.vote) ||
			r.matchesMethod(pair.b.consensusAddress, pair.vote))
	})
	require.Equal(t, &pair.a.consensusAddress, tx.To())
	require.Equal(t, pair.nonce, tx.Nonce())
	requireSentryTransactionSender(t, tx, pair.signer)
	want := append(append([]byte{}, pair.vote...), make([]byte, 32)...)
	want = append(want, pair.a.hash[:]...)
	require.Equal(t, want, tx.Data(), "the held vote carries A's epoch-zero execution hash")
	t.Logf("A admitted in pool: nonce %d hash %s", tx.Nonce(), tx.Hash())
	return tx
}

func (p sentryNoncePair) requireSameHead(ctx context.Context, t testing.TB, client *ethclient.Client) {
	t.Helper()
	h, err := client.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, p.head.Hash(), h.Hash(), "pool fixture must keep the head fixed")
	n, err := client.NonceAtHash(ctx, p.signer, h.Hash())
	require.NoError(t, err)
	require.Equal(t, p.nonce, n, "pending sends do not consume the mined nonce")
}

func (p sentryNoncePair) requireHeldWithoutSiblingPost(
	ctx context.Context, t testing.TB, client *ethclient.Client, mark int, original *types.Transaction,
) {
	t.Helper()
	p.requireSameHead(ctx, t, client)
	requireSentryPending(ctx, t, client, original)
	requireOnlyHeldSentryPosts(t, p.proxy.requestsSince(mark), p.signer, original)
	call := &bind.CallOpts{Context: ctx, BlockHash: p.head.Hash()}
	requireNonceSlotUnused(t, call, p.a)
	requireNonceSlotUnused(t, call, p.b)
}

func requireOnlyHeldSentryPosts(t testing.TB, requests []sentryRPCRequest, signer common.Address, original *types.Transaction) {
	t.Helper()
	for _, request := range requests {
		if request.Tx == nil {
			continue
		}
		from, err := types.Sender(types.LatestSignerForChainID(request.Tx.ChainId()), request.Tx)
		require.NoError(t, err)
		if from == signer {
			require.Equal(t, original.Hash(), request.Tx.Hash(),
				"a repost of A is allowed, but B or another transaction cannot use the held nonce")
		}
	}
}

func waitSentryNonceLog(ctx context.Context, t testing.TB, since time.Time, expected ExpectedLog) {
	t.Helper()
	require.NoError(t, pollUntil(ctx, 100*time.Millisecond, func() (bool, error) {
		_, matches, err := readNodeLogMatches(since.Truncate(time.Millisecond), time.Now(), []ExpectedLog{expected})
		return err == nil && matches[0] > 0, err
	}), "expected %s", expected.Reason)
}

func sentryNonceWarn(pair sentryNoncePair, sibling bool) ExpectedLog {
	// Stable identity and clock fields are derived from the frozen chain
	// and the live pending envelope. Only the diagnostic identifies the
	// reason for holding the decision.
	reason := "signer_not_idle"
	if sibling {
		reason = "sibling_nonce_held"
	}
	// The defense scan has already recorded a valid seal at H before
	// the ordinary stage-read failure. The blocked pass knows B's epoch.
	fields := []string{"address=" + pair.b.address.Hex(), "block_hash=" + pair.head.Hash().Hex(),
		"last_eligible_block=" + pair.head.Number.String(), "last_eligible_block_hash=" + pair.head.Hash().Hex(),
		"epoch=0", "slot=1", "staging_block=" + strconv.FormatUint(pair.b.stage, 10),
		"staging_period=" + strconv.FormatUint(sentryNoncePeriod, 10),
		"last_useful_block_known=true", "last_useful_block=" + strconv.FormatUint(pair.b.stage+sentryNoncePeriod-2, 10)}
	fields = append(fields, "condition=prt_sentry_wait", "reason="+reason)
	if sibling {
		fields = append(fields, "holding_application="+pair.a.address.Hex(),
			"holding_application_id="+strconv.FormatInt(pair.a.id, 10), "holding_action=sentry_claim",
			"holding_epoch=0", "cause=vote_pending", "nonce="+strconv.FormatUint(pair.nonce, 10))
	} else {
		fields = append(fields, "holding_application="+pair.b.address.Hex(),
			"holding_application_id="+strconv.FormatInt(pair.b.id, 10), `holding_action="join tournament"`,
			"holding_epoch=0", "cause=ordinary_planning", "nonce=0", sentryStageReadFailure)
	}
	for i := range fields {
		fields[i] = regexp.QuoteMeta(fields[i])
	}
	return ExpectedLog{Pattern: regexp.MustCompile("(?i)" + strings.Join(fields, ".*")), Level: LevelWarn,
		Reason: reason + " for B at the frozen head"}
}

func (p sentryNoncePair) waitSenderPass(ctx context.Context, t *testing.T, mark int) {
	t.Helper()
	p.proxy.waitRequest(ctx, t, mark, func(r sentryRPCRequest) bool {
		return r.Method == sentryRPCNonce && r.To == p.signer && r.BlockHash == p.head.Hash()
	})
}

func testSentrySiblingWait(t *testing.T, client *ethclient.Client) {
	ctx, cancel := context.WithTimeout(t.Context(), sentryNonceCaseLimit)
	defer cancel()
	pair := prepareSentryNoncePair(ctx, t, client)
	logs := &LogChecker{}
	logs.StartLogCapture()
	stageReadError := ExpectedLog{
		Pattern: regexp.MustCompile(`(?i)\btick\b.*` + regexp.QuoteMeta(sentryStageReadFailure)),
		Level:   LevelError, Required: true, Reason: "the observer also reads the deliberately faulted stage view",
	}
	logs.SetExpectedLogs(t, stageReadError)
	t.Cleanup(func() { logs.CheckLogs(t) })
	mark := pair.proxy.mark()
	startSentryTestNode(t, pair.proxy.URL, true)
	a := waitSentryHeldVote(ctx, t, client, pair, mark)
	initial, cancelInitial := context.WithTimeout(ctx, 45*time.Second)
	waitSentryNonceLog(initial, t, logs.logStart, sentryNonceWarn(pair, true))
	cancelInitial()
	pair.requireHeldWithoutSiblingPost(ctx, t, client, mark, a)

	selector := sentryMethod(t, "canStageTournamentResult")
	fault := &sentryStageReadFault{dave: pair.b.consensusAddress, head: pair.head.Hash(), selector: selector}
	healthy, err := pair.b.dave.CanStageTournamentResult(&bind.CallOpts{Context: ctx, BlockHash: pair.head.Hash()})
	require.NoError(t, err, "direct chain oracle bypasses the test proxy")
	require.True(t, healthy.IsTournamentResultStaged)
	blocked := sentryNonceWarn(pair, false)
	phase1 := time.Now()
	pair.proxy.failStageReads(fault)
	defer pair.proxy.failStageReads(nil)
	first, cancelFirst := context.WithTimeout(ctx, 45*time.Second)
	defer cancelFirst()
	waitSentryNonceLog(first, t, phase1, blocked)
	t.Log("phase 1: B reported signer_not_idle after the injected stage read failed")

	// A successful sibling visit must occur before testing whether the
	// ordinary wait timer survived the interval with A still in the pool.
	firstWarn := time.Now()
	recovered := pair.proxy.mark()
	pair.proxy.failStageReads(nil)
	recoveredAt := time.Now()
	visits, cancelVisits := context.WithTimeout(ctx, 10*time.Second)
	defer cancelVisits()
	pair.waitSenderPass(visits, t, recovered)
	for _, name := range []string{"getSentryId", "hasSentryClaimedInEpoch"} {
		method := sentryMethod(t, name)
		pair.proxy.waitRequest(visits, t, recovered, func(r sentryRPCRequest) bool {
			return r.Method == sentryRPCCall && r.BlockHash == pair.head.Hash() && r.matchesMethod(pair.b.consensusAddress, method)
		})
	}
	waitSentryNonceLog(visits, t, recoveredAt, sentryNonceWarn(pair, true))
	t.Log("phase 2: B reported sibling_nonce_held after the stage read recovered")
	delay := time.NewTimer(time.Until(firstWarn.Add(35 * time.Second)))
	defer delay.Stop()
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-delay.C:
	}
	pair.requireHeldWithoutSiblingPost(ctx, t, client, mark, a)

	phase3 := time.Now()
	resumed := pair.proxy.mark()
	pair.proxy.failStageReads(fault)
	second, cancelSecond := context.WithTimeout(ctx, 10*time.Second)
	defer cancelSecond()
	pair.waitSenderPass(second, t, resumed)
	waitSentryNonceLog(second, t, phase3, stageReadError)
	t.Log("phase 3: the observer reported the reinstated stage read failure")
	waitSentryNonceLog(second, t, phase3, blocked)
	pair.proxy.failStageReads(nil)
	pair.requireHeldWithoutSiblingPost(ctx, t, client, mark, a)
	t.Logf("phase 3: B refreshed signer_not_idle in %s while A still owned %d", time.Since(phase3), pair.nonce)

	require.NoError(t, anvilMine(ctx, 1))
	minedA := requireSentryVote(ctx, t, client, pair.a.sentryTestApp, 0, pair.signer, sentryFixtureSlot, pair.a.hash, 1)
	require.Equal(t, a.Hash(), minedA.tx.Hash())
	mineSentrySiblingVote(ctx, t, client, pair, mark)
}

func mineSentrySiblingVote(ctx context.Context, t *testing.T, client *ethclient.Client, pair sentryNoncePair, mark int) {
	t.Helper()
	pending, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	b := waitSentryPoolTransaction(pending, t, client, pair.proxy, mark, func(r sentryRPCRequest) bool {
		return r.Tx != nil && r.matchesMethod(pair.b.consensusAddress, pair.vote)
	})
	require.Equal(t, pair.nonce+1, b.Nonce(), "B can publish only after the account's previous nonce is mined")
	require.NoError(t, anvilMine(ctx, 1))
	minedB := requireSentryVote(ctx, t, client, pair.b.sentryTestApp, 0, pair.signer, sentryFixtureSlot, pair.b.hash, 1)
	require.Equal(t, b.Hash(), minedB.tx.Hash())
	t.Logf("B mined at nonce %d after nonce %d was consumed", b.Nonce(), pair.nonce)
}

func sentryReplacementMinimum(value *big.Int) *big.Int {
	bump := new(big.Int).Mul(value, big.NewInt(110))
	bump.Add(bump, big.NewInt(99)).Quo(bump, big.NewInt(100))
	single := new(big.Int).Add(value, big.NewInt(1))
	if bump.Cmp(single) < 0 {
		return single
	}
	return bump
}

func testSentryRemovedVote(t *testing.T, client *ethclient.Client) {
	beginSentryLogCheck(t)
	ctx, cancel := context.WithTimeout(t.Context(), sentryNonceCaseLimit)
	defer cancel()
	pair := prepareSentryNoncePair(ctx, t, client)
	gate := pair.proxy.holdNonceAfterVote(pair.signer, pair.a.consensusAddress, pair.head.Hash(), pair.vote)
	defer gate.allow()
	mark := pair.proxy.mark()
	require.NotNil(t, pair.head.BaseFee, "this scenario needs EIP-1559")
	// The fixture quotes a 1 gwei tip with a small base fee. Set the
	// ceiling just above the roughly 1.1 gwei replacement minimum.
	const feeCap = int64(1_211_000_000)
	ceiling := big.NewInt(feeCap * 100 / 110)
	startSentryTestNode(t, pair.proxy.URL, true,
		config.BLOCKCHAIN_TX_MAX_FEE_PER_GAS+"="+strconv.FormatInt(feeCap, 10))
	pid := collectionProcess(t).Pid
	a := waitSentryHeldVote(ctx, t, client, pair, mark)
	require.Equal(t, uint8(types.DynamicFeeTxType), a.Type())
	minCap := sentryReplacementMinimum(a.GasFeeCap())
	minTip := sentryReplacementMinimum(a.GasTipCap())
	require.LessOrEqual(t, minCap.Cmp(ceiling), 0, "A's signed fee must leave room for the neutral replacement")
	gateWait, cancelGate := context.WithTimeout(ctx, 10*time.Second)
	defer cancelGate()
	select {
	case <-gate.arrived:
	case <-gateWait.Done():
		t.Fatal("sender did not reach the nonce gate after its admitted POST")
	}
	pair.requireHeldWithoutSiblingPost(ctx, t, client, mark, a)

	disabledAt := time.Now()
	require.NoError(t, disableApplication(ctx, pair.a.name))
	repo := sentryTestRepository(ctx, t)
	defer repo.Close()
	record, err := repo.GetApplication(ctx, pair.a.name)
	require.NoError(t, err)
	require.NotNil(t, record)
	require.False(t, record.Enabled)
	out, err := runCLI(ctx, "app", "remove", pair.a.name, "--yes", "--allow-abandonment")
	require.NoError(t, err, "actual CLI removal: %s", out)
	removed, err := repo.GetApplication(ctx, pair.a.address.Hex())
	require.NoError(t, err)
	require.Nil(t, removed, "PostgreSQL returns no row for the removed application")
	sibling, err := repo.GetApplication(ctx, pair.b.name)
	require.NoError(t, err)
	require.Equal(t, pair.b.id, sibling.ID)
	require.True(t, sibling.Enabled)
	pair.requireHeldWithoutSiblingPost(ctx, t, client, mark, a)
	require.Equal(t, pid, collectionProcess(t).Pid, "the same process must still own the held nonce")
	t.Logf("DELETE confirmed with A still pending and publisher PID %d held at nonce %d", pid, pair.nonce)

	gate.allow()
	neutralWait, cancelNeutral := context.WithTimeout(ctx, 15*time.Second)
	defer cancelNeutral()
	neutral := waitSentryPoolTransaction(neutralWait, t, client, pair.proxy, mark, func(r sentryRPCRequest) bool {
		return r.Tx != nil && r.Tx.Nonce() == pair.nonce && r.To == pair.signer
	})
	require.Equal(t, pid, collectionProcess(t).Pid)
	pair.requireSameHead(ctx, t, client)
	requireSentryTransactionSender(t, neutral, pair.signer)
	require.Equal(t, uint8(types.DynamicFeeTxType), neutral.Type())
	require.Equal(t, uint64(21_000), neutral.Gas())
	require.Zero(t, neutral.Value().Sign())
	require.Empty(t, neutral.Data())
	require.GreaterOrEqual(t, neutral.GasFeeCap().Cmp(minCap), 0)
	require.GreaterOrEqual(t, neutral.GasTipCap().Cmp(minTip), 0)
	require.LessOrEqual(t, neutral.GasFeeCap().Cmp(ceiling), 0)
	refusal := ExpectedLog{Pattern: regexp.MustCompile("(?i)" + regexp.QuoteMeta("address="+pair.a.address.Hex()) +
		`.*condition=prt_sentry_refused.*reason=application_disabled`), Level: LevelInfo}
	_, matches, err := readNodeLogMatches(disabledAt.Truncate(time.Millisecond), time.Now(), []ExpectedLog{refusal})
	require.NoError(t, err)
	require.Zero(t, matches[0], "only the DELETE may authorize this neutral replacement")
	t.Logf("neutral admitted at nonce %d with cap %s within [%s, %s] and tip %s at least %s",
		neutral.Nonce(), neutral.GasFeeCap(), minCap, ceiling, neutral.GasTipCap(), minTip)

	require.NoError(t, anvilMine(ctx, 1))
	receipt := waitReceipt(ctx, t, client, neutral)
	require.Equal(t, uint64(types.ReceiptStatusSuccessful), receipt.Status)
	require.Equal(t, pair.head.Number.Uint64()+1, receipt.BlockNumber.Uint64())
	_, err = client.TransactionReceipt(ctx, a.Hash())
	require.ErrorIs(t, err, ethereum.NotFound)
	call := &bind.CallOpts{Context: ctx, BlockHash: receipt.BlockHash}
	requireNonceSlotUnused(t, call, pair.a)
	requireNonceSlotUnused(t, call, pair.b)
	mineSentrySiblingVote(ctx, t, client, pair, mark)
}
