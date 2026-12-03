// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"math/big"
	"regexp"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

type sentryLostRoot struct {
	root  sentryTestRoot
	final common.Hash
	wonAt uint64
}

func testSentryDissent(t *testing.T, client *ethclient.Client, waitForLoss bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	logs := beginSentryLogCheck(t)
	proxy := sentryCaseProxy(t)
	signer := sentryTestSigner(t)
	manager := transactorForMnemonicIndex(ctx, t, client, sentryManagerAccount)
	other := transactorForMnemonicIndex(ctx, t, client, sentryOtherAccount)
	member := signer
	if waitForLoss {
		member = other.From
	}

	// The sibling is already stageable when the defeated application restarts.
	// Its separate slot witnesses ordinary sentry progress during the window.
	var sibling sentryTestApp
	var siblingRoot sentryTestRoot
	if !waitForLoss {
		sibling = deploySentryTestApp(ctx, t, client, sentryDeployOptions{
			prefix: "sentry-dissent-sibling", dappPath: sentryEchoPath(), period: 3 * sentryWindowBlocks,
			roster: []common.Address{signer, other.From},
		})
		siblingRoot, _ = stageSentryGenesis(ctx, t, client, sibling)
	}

	app := deploySentryTestApp(ctx, t, client, sentryDeployOptions{
		prefix: "sentry-dissent", dappPath: sentryEchoPath(), period: sentryWindowBlocks,
		manager: manager.From, roster: []common.Address{member},
	})
	expected := logs.expectedLogs
	for _, condition := range []string{"prt_commitment_lost", "epoch_claim_lost", "prt_lost_epoch_waiting_for_stage"} {
		expected = append(expected, ExpectedLog{
			Pattern: regexp.MustCompile(`condition=` + condition + ` application=` + regexp.QuoteMeta(app.name) + `\b`),
			Level:   LevelError,
			Reason:  "the test intentionally leaves the local commitment to expire",
		})
	}
	logs.SetExpectedLogs(t, expected...)
	lost := prepareSentryLoss(ctx, t, client, app)
	latest, policy := sentryFinality(ctx, t, client)
	require.GreaterOrEqual(t, latest, lost.wonAt)
	require.Less(t, latest, lost.wonAt+sentryFinalityLag)
	require.Less(t, policy, lost.wonAt, "restart while the result is ahead of the policy view")
	t.Logf("verified rival result above policy: W=%d latest=%d finalized=%d", lost.wonAt, latest, policy)
	if waitForLoss {
		startSentryTestNode(t, proxy.URL, false)
		mineSentryThrough(ctx, t, client, lost.wonAt+sentryFinalityLag)
		requireSentryLossObserved(ctx, t, app, lost.root.epoch)
		requireUnusedSentrySlot(ctx, t, app, lost.root.epoch, 1)
		absent, err := app.dave.GetSentryId(&bind.CallOpts{Context: ctx}, signer)
		require.NoError(t, err)
		require.Zero(t, absent.Sign())
		stopSharedNode(t)
		tx, err := app.dave.RotateSentry(manager, other.From, signer)
		require.NoError(t, err)
		receipt := waitReceipt(ctx, t, client, tx)
		require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status)
		member, err := app.dave.GetSentryId(&bind.CallOpts{Context: ctx, BlockHash: receipt.BlockHash}, signer)
		require.NoError(t, err)
		require.Equal(t, big.NewInt(1), member)
		t.Logf("verified durable loss and rotated signer to slot 1 in block %d", receipt.BlockNumber.Uint64())
	}
	startSentryTestNode(t, proxy.URL, true)
	vote := requireSentryVote(ctx, t, client, app, lost.root.epoch, signer, 1, lost.final, 1)
	if !waitForLoss {
		siblingVote := requireSentryVote(ctx, t, client, sibling, 0, signer, 1, siblingRoot.initial, 1)
		siblingBlock := siblingVote.receipt.BlockNumber.Uint64()
		require.Greater(t, siblingBlock, lost.wonAt)
		require.Less(t, siblingBlock, lost.wonAt+sentryFinalityLag)
		latest, policy := sentryFinality(ctx, t, client)
		require.Less(t, policy, lost.wonAt)
		require.Greater(t, vote.receipt.BlockNumber.Uint64(), lost.wonAt)
		require.Less(t, vote.receipt.BlockNumber.Uint64(), lost.wonAt+sentryFinalityLag)
		t.Logf("early dissent W=%d, latest=%d, finalized=%d, vote=%d, sibling_vote=%d",
			lost.wonAt, latest, policy, vote.receipt.BlockNumber.Uint64(), siblingBlock)
		epoch, err := readEpoch(ctx, app.name, lost.root.epoch)
		require.NoError(t, err)
		require.NotNil(t, epoch)
		require.NotEqual(t, model.EpochStatus_ClaimLost, epoch.Status, "the node still observes the pre-loss epoch")
		repo := sentryTestRepository(ctx, t)
		defer repo.Close()
		record, err := repo.GetApplication(ctx, app.name)
		require.NoError(t, err)
		require.NotNil(t, record)
		require.NotEqual(t, model.ApplicationStatus_Diverged, record.Status, "the node still observes the pre-loss application")
		mineSentryThrough(ctx, t, client, lost.wonAt+sentryFinalityLag)
		requireSentryLossObserved(ctx, t, app, lost.root.epoch)
	}
}

func prepareSentryLoss(ctx context.Context, t *testing.T, client *ethclient.Client, app sentryTestApp) sentryLostRoot {
	t.Helper()
	// The independent CLI computes the commitment before the rival joins.
	// This empty epoch has the same initial and final hash. The winner vote
	// test uses an input to distinguish those hashes.
	root := prepareOpenSentryRoot(ctx, t, client, app, 0)
	local := assertPrtCommitmentCLI(ctx, t, client, app.name, root.epoch, sentryEchoPath(), cliEpochOptions{})
	require.Equal(t, root.initial, local.final)
	rivalFinal := crypto.Keccak256Hash([]byte("different rival state"), root.initial[:])
	require.NotEqual(t, local.final, rivalFinal)
	descriptor, err := root.view.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	require.NoError(t, err)
	rivalTree := newEqualRivalTree(require.New(t), rivalFinal, root.initial, descriptor.Height)
	rival := transactorForMnemonicIndex(ctx, t, client, passiveActorTwoIndex)
	balance, err := client.BalanceAt(ctx, rival.From, nil)
	require.NoError(t, err)
	const fundedRivalBalance = "0x3635c9adc5dea00000"
	require.NoError(t, anvilSetBalance(ctx, rival.From.Hex(), fundedRivalBalance))
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		require.NoError(t, anvilSetBalance(cleanup, rival.From.Hex(), hexutil.EncodeBig(balance)))
	})
	f := &passiveDisputeFixture{t: t, ctx: ctx, client: client, r: require.New(t), appName: app.name}
	d := &activeDispute{passiveDisputeFixture: f, rival: rival}
	rivalRoot := rivalJoin(f, root.view, rival, rivalTree)
	match := d.matchWithNodeFirst(root.address, local.root, rivalRoot)
	d.rivalPlay(root.view, root.address, match, true, rivalTree, func(moves int) bool { return moves > 0 })

	stopSharedNode(t)
	// A defense sent before shutdown can still be pending. Include it before
	// reading the clock so mining to the deadline cannot switch the responder.
	setAnvilIntervalMining(ctx, t, 0)
	setAnvilAutomine(ctx, t, true)
	require.NoError(t, anvilMine(ctx, 1), "include any pending node move")
	signer := sentryTestSigner(t)
	mined, err := client.NonceAt(ctx, signer, nil)
	require.NoError(t, err)
	pending, err := client.PendingNonceAt(ctx, signer)
	require.NoError(t, err)
	require.Equal(t, mined, pending, "the signer has no executable transaction pending after the drain")
	standing, err := root.view.CommitmentStanding(&bind.CallOpts{Context: ctx}, local.root)
	require.NoError(t, err)
	if !standing.ClockRunning {
		d.rivalPlay(root.view, root.address, match, true, rivalTree, func(moves int) bool { return moves > 0 })
		standing, err = root.view.CommitmentStanding(&bind.CallOpts{Context: ctx}, local.root)
		require.NoError(t, err)
	}
	require.True(t, standing.ClockRunning, "the local clock must be running while the node is off")
	mineSentryThrough(ctx, t, client, standing.ClockDeadline+1)
	outcome, err := root.view.ClassifyMatchTimeout(&bind.CallOpts{Context: ctx}, match)
	require.NoError(t, err)
	const rivalWinsByTimeout uint8 = 2 // MatchClocks.TimeoutOutcome.TWO_WINS.
	require.Equal(t, rivalWinsByTimeout, outcome.Outcome)
	left, right := rivalTree.pairAt(0, descriptor.Height)
	tx, err := root.view.WinMatchByTimeout(rival, match, left, right)
	timeout := f.record(tx, err)
	wonAt := max(root.close, timeout.BlockNumber.Uint64())
	mineSentryThrough(ctx, t, client, wonAt)
	// Interval mining stays off so the winner remains above the finalized sample.
	previous, err := client.HeaderByNumber(ctx, new(big.Int).SetUint64(wonAt-1))
	require.NoError(t, err)
	block, err := client.HeaderByNumber(ctx, new(big.Int).SetUint64(wonAt))
	require.NoError(t, err)
	before, err := app.dave.CanStageTournamentResult(&bind.CallOpts{Context: ctx, BlockHash: previous.Hash()})
	require.NoError(t, err)
	require.False(t, before.IsFinished, "an early candidate is not the root winner")
	winner, err := root.view.TournamentStanding(&bind.CallOpts{Context: ctx, BlockHash: block.Hash()})
	require.NoError(t, err)
	require.True(t, winner.HasCandidate)
	require.Equal(t, wonAt, winner.FinishedAt)
	require.Equal(t, rivalRoot, common.Hash(winner.Candidate))
	require.Equal(t, rivalFinal, common.Hash(winner.FinalState))
	d.requireNoTxFrom(signer, standing.ClockDeadline+1, wonAt)
	t.Logf("competing root %s won in W=%d with timeout in M=%d: local=%s winner=%s",
		root.address, wonAt, timeout.BlockNumber.Uint64(), local.final, rivalFinal)
	return sentryLostRoot{root: root, final: local.final, wonAt: wonAt}
}

func requireSentryLossObserved(ctx context.Context, t testing.TB, app sentryTestApp, epoch uint64) {
	t.Helper()
	_, err := waitForEpochStatus(ctx, t, app.name, epoch, model.EpochStatus_ClaimLost)
	require.NoError(t, err)
	repo := sentryTestRepository(ctx, t)
	defer repo.Close()
	require.NoError(t, pollUntil(ctx, time.Second, func() (bool, error) {
		record, err := repo.GetApplication(ctx, app.name)
		if err != nil {
			return false, err
		}
		return record.Status == model.ApplicationStatus_Diverged, nil
	}))
}
