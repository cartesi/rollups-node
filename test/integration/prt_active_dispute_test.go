// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/jsonrpc/api"
	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

func TestPrtActiveDisputes(t *testing.T) {
	t.Run("pinned_match_read_retry", testPinnedMatchReadRetry)
	if !isNodeSelfManaged() {
		t.Skip("active disputes require a test-managed node that plays the game")
	}
	t.Run("rival_plays_to_the_leaf", func(t *testing.T) { runRivalPlaysToTheLeaf(t) })
	t.Run("silent_rival", func(t *testing.T) { runSilentRival(t) })
	t.Run("node_off_during_its_clock", func(t *testing.T) { runNodeOffDuringItsClock(t) })
	t.Run("signer_without_funds", func(t *testing.T) { runSignerWithoutFunds(t) })
	t.Run("report_echo_plays_to_the_leaf", func(t *testing.T) { runReportEchoPlaysToTheLeaf(t) })
	t.Run("unexpected_yield_plays_to_the_leaf", runUnexpectedYieldPlaysToTheLeaf)
	t.Run("restart_during_child_collection", func(t *testing.T) { runRestartDuringChildCollection(t) })
}

type pinnedReadRevert string

func (r pinnedReadRevert) Error() string  { return "execution reverted" }
func (r pinnedReadRevert) ErrorData() any { return string(r) }

func testPinnedMatchReadRetry(t *testing.T) {
	phaseChanged := errors.New("tournament match phase changed within pinned observation")
	underflow := pinnedReadRevert("0x4e487b710000000000000000000000000000000000000000000000000000000000000011")
	otherPanic := pinnedReadRevert("0x4e487b710000000000000000000000000000000000000000000000000000000000000012")
	require.True(t, retryPinnedMatchRead(phaseChanged, 1))
	require.True(t, retryPinnedMatchRead(underflow, 1))
	require.False(t, retryPinnedMatchRead(phaseChanged, matchViewAttempts))
	require.False(t, retryPinnedMatchRead(underflow, matchViewAttempts))
	require.False(t, retryPinnedMatchRead(errors.New("tournament match phase changed"), 1))
	require.False(t, retryPinnedMatchRead(otherPanic, 1))
	require.False(t, retryPinnedMatchRead(nil, 1))
}

// nodeLogLine returns the last line of the node log, ANSI codes removed,
// that matches pattern, if any. The test waits on a node log line this way
// when the line is not a receipt or a database row.
func (d *activeDispute) nodeLogLine(pattern *regexp.Regexp) (string, bool) {
	lines := d.nodeLogLines(pattern)
	if len(lines) == 0 {
		return "", false
	}
	return lines[len(lines)-1], true
}

// nodeLogLines returns every line of the node log, ANSI codes removed, that
// matches pattern, in file order.
func (d *activeDispute) nodeLogLines(pattern *regexp.Regexp) []string {
	logFile := os.Getenv("CARTESI_TEST_NODE_LOG_FILE")
	d.r.NotEmpty(logFile, "CARTESI_TEST_NODE_LOG_FILE must be set to read the node log")
	data, err := os.ReadFile(logFile) //nolint:gosec
	d.r.NoError(err)
	lines := []string{}
	for _, raw := range strings.Split(string(data), "\n") {
		clean := ansiPattern.ReplaceAllString(raw, "")
		if pattern.MatchString(clean) {
			lines = append(lines, clean)
		}
	}
	return lines
}

// childDiscoveryPattern matches the node's first sight of the child tournament.
func (d *activeDispute) childDiscoveryPattern(child common.Address) *regexp.Regexp {
	return regexp.MustCompile("(?i)Found open tournament service=prt level=inner application=" +
		regexp.QuoteMeta(d.appName) + " epoch=1 tournament_address=" + regexp.QuoteMeta(child.Hex()))
}

// childCollectionEndPattern matches the line that ends each collection of the child, also a canceled one.
func (d *activeDispute) childCollectionEndPattern(child common.Address) *regexp.Regexp {
	return regexp.MustCompile("(?i)Dispute preparation service=prt phase=disputed_input elapsed=[^ ]+ application=" +
		regexp.QuoteMeta(d.appAddress.Hex()) + " epoch=1 tournament=" + regexp.QuoteMeta(child.Hex()) + " error=")
}

func runSilentRival(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), passiveObserverTimeout)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	d := newActiveDispute(ctx, t, client, envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp"))
	rootAddress := *d.epoch.TournamentAddress
	root, err := itournament.NewITournament(rootAddress, client)
	d.r.NoError(err)
	d.waitNodeJoined(root, *d.epoch.Commitment)
	descriptor, err := root.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	rivalTree := newEqualRivalTree(d.r, d.state, common.Hash(descriptor.InitialHash), model.Log2EpochComputationHashLeafCount)
	rivalRoot := rivalJoin(d.passiveDisputeFixture, root, d.rival, rivalTree)
	joinFrom, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	// The match must exist with the node's commitment as commitment one.
	d.matchWithNodeFirst(rootAddress, *d.epoch.Commitment, rivalRoot)
	// The rival never moves: the node must outlast the rival's clock and win
	// the match by timeout from its own PRT signer.
	clockCtx, clockCancel := context.WithTimeout(ctx, 3*time.Minute)
	defer clockCancel()
	d.r.NoError(pollUntil(clockCtx, passiveObserverPoll, func() (bool, error) {
		standing, err := root.CommitmentStanding(&bind.CallOpts{Context: clockCtx}, rivalRoot)
		if err != nil {
			return false, err
		}
		return standing.Joined && standing.ClockRunning, nil
	}), "the rival's clock must run once both commitments joined")
	standing, err := root.CommitmentStanding(&bind.CallOpts{Context: ctx}, rivalRoot)
	d.r.NoError(err)
	d.mineTo(standing.ClockDeadline + 1)
	descriptor, err = root.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.mineTo(descriptor.StartInstant + descriptor.Allowance)
	rootCtx, rootCancel := context.WithTimeout(ctx, claimAcceptedTimeout)
	defer rootCancel()
	d.r.NoError(pollUntil(rootCtx, passiveObserverPoll, func() (bool, error) {
		standing, err := root.TournamentStanding(&bind.CallOpts{Context: rootCtx})
		if err != nil {
			return false, err
		}
		return standing.HasCandidate, nil
	}), "the node must win the match by timeout")
	tournamentStanding, err := root.TournamentStanding(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.True(tournamentStanding.HasCandidate)
	d.r.Equal(*d.epoch.Commitment, common.Hash(tournamentStanding.Candidate))
	d.r.Equal(*d.epoch.MachineHash, common.Hash(tournamentStanding.FinalState))
	stageCtx, stageCancel := context.WithTimeout(ctx, claimAcceptedTimeout)
	defer stageCancel()
	_, stageBlock, err := waitForPRTStage(stageCtx, d.appName, 1, d.consensus)
	d.r.NoError(err, "the node must stage epoch 1")
	period, err := d.consensus.GetClaimStagingPeriod(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.True(period.IsUint64())
	d.mineTo(stageBlock + period.Uint64())
	acceptCtx, acceptCancel := context.WithTimeout(ctx, claimAcceptedTimeout)
	defer acceptCancel()
	_, err = waitForEpochStatus(acceptCtx, t, d.appName, 1, model.EpochStatus_ClaimAccepted)
	d.r.NoError(err, "the node must accept epoch 1")
	abi, err := itournament.ITournamentMetaData.GetAbi()
	d.r.NoError(err)
	selector := abi.Methods["winMatchByTimeout"].ID
	head, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	found := false
	for height := joinFrom; height <= head; height++ {
		block, err := client.BlockByNumber(ctx, new(big.Int).SetUint64(height))
		d.r.NoError(err)
		for _, tx := range block.Transactions() {
			if tx.To() == nil || *tx.To() != rootAddress || !bytes.HasPrefix(tx.Data(), selector) {
				continue
			}
			sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
			d.r.NoError(err)
			if sender == d.nodeSigner {
				found = true
			}
		}
	}
	d.r.True(found, "the node must win the match by timeout from its PRT signer")
	bondCtx, bondCancel := context.WithTimeout(ctx, claimAcceptedTimeout)
	defer bondCancel()
	waitForRootBondRecovered(bondCtx, t, d.r, client, rootAddress)
	recoveryHead, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	events, err := root.FilterBondRecovered(&bind.FilterOpts{Context: ctx, Start: joinFrom, End: &recoveryHead},
		[][32]byte{[32]byte(*d.epoch.Commitment)}, []common.Address{d.nodeSigner})
	d.r.NoError(err, "read the node's BondRecovered event")
	defer func() { d.r.NoError(events.Close()) }()
	d.r.True(events.Next(), "the node must recover its root bond")
	event := events.Event
	d.r.False(events.Next(), "a root bond must be paid only once")
	d.r.NoError(events.Error())
	d.r.Equal(rootAddress, event.Raw.Address)
	d.r.Equal(*d.epoch.Commitment, common.Hash(event.Commitment))
	d.r.Equal(d.nodeSigner, event.Claimer)
	d.r.Positive(event.Payment.Sign(), "the winner must receive its bond")
	d.requireWonEpochOutputs()
}

// differentFinalStateReason is the reason of the required alert that the node
// logs when the rival joins with a different final machine state.
const differentFinalStateReason = "the rival commitment has a different final machine state"

// anvilPinnedCallReason is the reason of the expected ERR lines that Anvil
// causes when it answers a call pinned to the latest block hash from the block
// that it is mining.
const anvilPinnedCallReason = "Anvil can answer a call pinned to the latest block hash from the block that it is mining"

// leafDisputeExpectedLogs is the closed list of ERR lines that a leaf dispute
// with block production on may log after the rival joined. It also checks
// the INFO for the rival's different final state. The ERR lines are the
// shared block-out-of-range allowlist and the
// transient errors that Anvil causes when it answers a call pinned to the
// latest block hash from the block it is mining.
func (d *activeDispute) leafDisputeExpectedLogs(rootAddress common.Address, rivalRoot common.Hash) []ExpectedLog {
	return []ExpectedLog{
		prtBlockOutOfRangeAllowlist,
		{
			Pattern: regexp.MustCompile("(?i)condition=prt_different_final_state_joined application=" +
				regexp.QuoteMeta(d.appName) + " address=" + regexp.QuoteMeta(d.appAddress.Hex()) +
				" epoch_index=1 root_tournament=" + regexp.QuoteMeta(rootAddress.Hex()) +
				" commitment=" + regexp.QuoteMeta(rivalRoot.Hex()) +
				".*" + regexp.QuoteMeta("joined_final_state="+d.state.Hex())),
			Level: LevelInfo, Required: true, Reason: differentFinalStateReason,
		},
		{
			Pattern: regexp.MustCompile(`ERR Tick service=prt .*observing PRT application ` + regexp.QuoteMeta(d.appName) +
				`: .*standing active matches do not match current view`),
			Level:  LevelError,
			Reason: anvilPinnedCallReason,
		},
		{
			Pattern: regexp.MustCompile(`ERR Tick service=prt .*observing PRT application ` + regexp.QuoteMeta(d.appName) +
				`: .*reading match 0x[0-9a-f]+ snapshot: execution reverted: panic: arithmetic underflow or overflow \(0x11\)`),
			Level:  LevelError,
			Reason: anvilPinnedCallReason,
		},
		{
			Pattern: regexp.MustCompile(`ERR Tick service=prt .*observing PRT application ` + regexp.QuoteMeta(d.appName) +
				`: .*reading match 0x[0-9a-f]+ snapshot: tournament match phase changed within pinned observation`),
			Level:  LevelError,
			Reason: anvilPinnedCallReason,
		},
		// The standing read at the observed block can return the finish that
		// a move of the node causes in the next block.
		{
			Pattern: regexp.MustCompile(`ERR failed to check if tournament was finished service=prt level=(?:root|inner) application=` +
				regexp.QuoteMeta(d.appName) + ` .*: tournament finished at block [0-9]+ after observed block [0-9]+"`),
			Level:  LevelError,
			Reason: anvilPinnedCallReason,
		},
		{
			Pattern: regexp.MustCompile(`ERR Tick service=prt .*observing PRT application ` + regexp.QuoteMeta(d.appName) +
				`: .*tournament finished at block [0-9]+ after observed block [0-9]+`),
			Level:  LevelError,
			Reason: anvilPinnedCallReason,
		},
	}
}

func runRivalPlaysToTheLeaf(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), passiveObserverTimeout)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	var logs LogChecker
	logs.StartLogCapture()
	logs.SetExpectedLogs(t, prtBlockOutOfRangeAllowlist)
	t.Cleanup(func() { logs.CheckLogs(t) })
	// 1. The disputed epoch 1 and the node's join in its root tournament.
	d := newActiveDispute(ctx, t, client, envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp"))
	rootAddress := *d.epoch.TournamentAddress
	root, err := itournament.NewITournament(rootAddress, client)
	d.r.NoError(err)
	d.waitNodeJoined(root, *d.epoch.Commitment)
	// 2. The node's tree ends in padding: every sibling of its last leaf below
	// the top level is a repeated node state, and the commitment folds the node
	// state with these siblings. The rival tree reuses these siblings and
	// changes only the last leaf.
	dsn, err := config.GetDatabaseConnection()
	d.r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	d.r.NoError(err)
	defer repo.Close()
	epoch1, err := repo.GetEpoch(ctx, d.appName, 1)
	d.r.NoError(err)
	d.r.NotNil(epoch1)
	d.r.NotNil(epoch1.MachineHash)
	d.r.NotNil(epoch1.Commitment)
	d.r.Len(epoch1.CommitmentProof, int(model.Log2EpochComputationHashLeafCount),
		"the commitment must prove its last leaf with one sibling per level")
	for k := 0; k < int(model.Log2EpochComputationHashLeafCount)-1; k++ {
		d.r.Equal(model.RepeatedStateHashRoot(*epoch1.MachineHash, uint64(k)), epoch1.CommitmentProof[k],
			"sibling %d must be a repeated node state", k)
	}
	proof := &merkle.Proof{Pos: new(big.Int).SetUint64((1 << model.Log2EpochComputationHashLeafCount) - 1),
		Node: *epoch1.MachineHash, Siblings: epoch1.CommitmentProof}
	d.r.Equal(*epoch1.Commitment, proof.BuildRoot(), "the commitment must fold the node state with its siblings")
	// 3. Build the rival tree that differs from the node's tree only at the
	// last leaf, and join it.
	tree := newLastLeafRivalTree(d.r, d.state, epoch1.CommitmentProof, model.Log2EpochComputationHashLeafCount)
	rivalRoot := rivalJoin(d.passiveDisputeFixture, root, d.rival, tree)
	id := d.matchWithNodeFirst(rootAddress, *d.epoch.Commitment, rivalRoot)
	// The node logs the rival join; the full list needs the rival root.
	logs.SetExpectedLogs(t, d.leafDisputeExpectedLogs(rootAddress, rivalRoot)...)
	// 4. Turn block production on. From here the test does not stop the chain.
	setAnvilIntervalMining(ctx, t, 1)
	// 5. Play the root match until the rival seals it. The seal creates the
	// child tournament, where the node wins with the step proof.
	d.rivalPlay(root, rootAddress, id, true, tree, nil)
	// 6. The sealed root match: the divergence is at the last leaf, so the child
	// is in the padding and the agree state is the node machine hash.
	view := d.matchView(rootAddress, id)
	d.r.Equal(model.MatchPhaseSealed, view.Phase, "the root match must be sealed")
	d.r.NotNil(view.Sealed)
	d.r.Equal(*epoch1.MachineHash, view.Sealed.AgreeState, "the agree state must be the node machine hash")
	lastLeaf := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), uint(model.Log2EpochComputationHashLeafCount)), big.NewInt(1))
	d.r.Equal(0, view.Sealed.DivergencePosition.Cmp(lastLeaf), "the divergence must be at the last leaf")
	// 7. The sealed match created a child tournament that starts at the agree state.
	childAddress := d.childOf(root, id)
	child, err := itournament.NewITournament(childAddress, client)
	d.r.NoError(err)
	childDescriptor, err := child.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.Equal(*epoch1.MachineHash, common.Hash(childDescriptor.InitialHash), "the child must start at the agree state")
	// 8. Wait for the node's join in the child.
	childJoinCtx, childJoinCancel := context.WithTimeout(ctx, 3*time.Minute)
	defer childJoinCancel()
	waitStart := time.Now()
	var nodeChild common.Hash
	d.r.NoError(pollUntil(childJoinCtx, passiveObserverPoll, func() (bool, error) {
		standing, err := child.TournamentStanding(&bind.CallOpts{Context: childJoinCtx})
		if err != nil {
			return false, err
		}
		if standing.HasCandidate {
			nodeChild = common.Hash(standing.Candidate)
		}
		return nodeChild != (common.Hash{}), nil
	}), "the node must join the child tournament")
	t.Logf("node joined the child tournament after %s", time.Since(waitStart))
	prepLine, prepFound := d.nodeLogLine(d.childCollectionEndPattern(childAddress))
	t.Logf("node disputed_input preparation for the child: found=%v line=%q", prepFound, prepLine)
	// 9. The rival joins the child with the tree of equal leaves of its state.
	childTree := newEqualRivalTree(d.r, d.state, common.Hash(childDescriptor.InitialHash), model.Log2RootTournamentStride)
	rivalChild := rivalJoin(d.passiveDisputeFixture, child, d.rival, childTree)
	childJoinFrom, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	childID := d.matchWithNodeFirst(childAddress, nodeChild, rivalChild)
	// 10. Play the leaf match to the end. The rival seals with the child initial
	// hash and an empty proof; the node wins the leaf with the step proof.
	d.rivalPlay(child, childAddress, childID, false, childTree, nil)
	// 11. The node won the leaf match, resolved the root, and accepted epoch 1.
	d.finishWonLeafDispute(root, rootAddress, id, child, childAddress, childJoinFrom)
	// 12. The outputs of the disputed epoch survive the win: they fold to the
	// accepted root, they execute on chain, and the executed ones refuse to run twice.
	d.requireWonEpochOutputs()
}

// finishWonLeafDispute finishes the leaf dispute the node won: it checks the
// node's winLeafMatch, mines while the node resolves the root match and stages
// and accepts epoch 1 from its signer, and requires the application to remain
// OK. The winning leaf subtests call it after the leaf match was deleted;
// searchFrom is a head before the node's winLeafMatch, where the search for it
// starts.
func (d *activeDispute) finishWonLeafDispute(
	root *itournament.ITournament, rootAddress common.Address, id itournament.MatchId,
	child *itournament.ITournament, childAddress common.Address, searchFrom uint64,
) {
	d.t.Helper()
	childDescriptor, err := child.TournamentDescriptor(&bind.CallOpts{Context: d.ctx})
	d.r.NoError(err)
	d.requireLeafWin(childAddress, searchFrom)
	// The node resolves the root match: the test mines to the child deadline,
	// waits for the root match to be deleted, mines to the root deadline, and
	// waits for the root candidate.
	d.mineTo(childDescriptor.StartInstant + childDescriptor.Allowance)
	rootResolveCtx, rootResolveCancel := context.WithTimeout(d.ctx, claimAcceptedTimeout)
	defer rootResolveCancel()
	d.r.NoError(pollUntil(rootResolveCtx, passiveObserverPoll, func() (bool, error) {
		view := d.matchView(rootAddress, id)
		return view.Phase == model.MatchPhaseUninitialized, nil
	}), "the node must resolve the root match with the child's winner")
	rootDescriptor, err := root.TournamentDescriptor(&bind.CallOpts{Context: d.ctx})
	d.r.NoError(err)
	d.mineTo(rootDescriptor.StartInstant + rootDescriptor.Allowance)
	rootStandingCtx, rootStandingCancel := context.WithTimeout(d.ctx, claimAcceptedTimeout)
	defer rootStandingCancel()
	d.r.NoError(pollUntil(rootStandingCtx, passiveObserverPoll, func() (bool, error) {
		standing, err := root.TournamentStanding(&bind.CallOpts{Context: rootStandingCtx})
		if err != nil {
			return false, err
		}
		return standing.HasCandidate, nil
	}), "the root must have a candidate")
	rootStanding, err := root.TournamentStanding(&bind.CallOpts{Context: d.ctx})
	d.r.NoError(err)
	d.r.True(rootStanding.HasCandidate)
	d.r.Equal(*d.epoch.Commitment, common.Hash(rootStanding.Candidate), "the node must win the root match")
	d.r.Equal(*d.epoch.MachineHash, common.Hash(rootStanding.FinalState), "the node must win the root match")
	// The node can stage and accept while the fixture mines the dispute deadlines.
	// Use the stored block to check the stage event even after acceptance.
	stageCtx, stageCancel := context.WithTimeout(d.ctx, claimAcceptedTimeout)
	defer stageCancel()
	stage, err := waitForEpoch(stageCtx, d.t, d.appName, 1, func(epoch *model.Epoch) bool {
		return epoch.StagedAtBlock != nil && epoch.StagedTransactionHash != nil
	})
	d.r.NoError(err, "the node must record the stage of epoch 1")
	stageBlock := *stage.StagedAtBlock
	d.r.NotZero(stageBlock)
	stagedEpoch, err := waitForObservedPRTStage(stageCtx, d.appName, 1, stageBlock, d.consensus)
	d.r.NoError(err, "the recorded stage must match the contract event")
	period, err := d.consensus.GetClaimStagingPeriod(&bind.CallOpts{Context: d.ctx})
	d.r.NoError(err)
	d.r.True(period.IsUint64())
	sentries, err := d.consensus.GetNumberOfSentries(&bind.CallOpts{Context: d.ctx})
	d.r.NoError(err)
	d.r.Zero(sentries.Sign(), "the fixture uses the staging period to permit acceptance")
	acceptanceBlock := stageBlock + period.Uint64()
	d.mineTo(acceptanceBlock)
	acceptCtx, acceptCancel := context.WithTimeout(d.ctx, claimAcceptedTimeout)
	defer acceptCancel()
	acceptedEpoch, err := waitForEpochStatus(acceptCtx, d.t, d.appName, 1, model.EpochStatus_ClaimAccepted)
	d.r.NoError(err, "the node must accept epoch 1")
	d.r.NotNil(stagedEpoch.StagedTransactionHash, "the stage transaction must be recorded")
	d.r.NotNil(acceptedEpoch.AcceptedTransactionHash, "the accept transaction must be recorded")
	d.r.Equal(&stageBlock, acceptedEpoch.StagedAtBlock)
	d.r.Equal(stagedEpoch.StagedTransactionHash, acceptedEpoch.StagedTransactionHash)
	acceptReceipt, err := d.client.TransactionReceipt(d.ctx, *acceptedEpoch.AcceptedTransactionHash)
	d.r.NoError(err)
	d.r.Equal(types.ReceiptStatusSuccessful, acceptReceipt.Status)
	d.r.Equal(new(acceptReceipt.BlockNumber.Uint64()), acceptedEpoch.AcceptedAtBlock)
	d.r.GreaterOrEqual(acceptReceipt.BlockNumber.Uint64(), acceptanceBlock, "the node must accept after the staging period")
	stageTx, pending, err := d.client.TransactionByHash(d.ctx, *stagedEpoch.StagedTransactionHash)
	d.r.NoError(err)
	d.r.False(pending)
	stageSender, err := types.Sender(types.LatestSignerForChainID(stageTx.ChainId()), stageTx)
	d.r.NoError(err)
	d.r.Equal(d.nodeSigner, stageSender, "the stage must come from the node signer")
	acceptTx, pending, err := d.client.TransactionByHash(d.ctx, *acceptedEpoch.AcceptedTransactionHash)
	d.r.NoError(err)
	d.r.False(pending)
	acceptSender, err := types.Sender(types.LatestSignerForChainID(acceptTx.ChainId()), acceptTx)
	d.r.NoError(err)
	d.r.Equal(d.nodeSigner, acceptSender, "the accept must come from the node signer")
	// The application must remain healthy.
	var appResponse api.SingleResponse[*model.Application]
	d.r.NoError(d.rpc.Call(d.ctx, "cartesi_getApplication", api.GetApplicationParams{Application: d.appName}, &appResponse))
	d.r.NotNil(appResponse.Data)
	d.r.Equal(model.ApplicationStatus_OK, appResponse.Data.Status, "the node won the dispute, so the application must be OK")
}

// requireLeafWin finds the node's winLeafMatch transaction and checks that
// the deployed leaf tournament accepted it.
func (d *activeDispute) requireLeafWin(childAddress common.Address, searchFrom uint64) *types.Transaction {
	d.t.Helper()
	// Find the node's successful winLeafMatch transaction.
	abi, err := itournament.ITournamentMetaData.GetAbi()
	d.r.NoError(err)
	selector := abi.Methods["winLeafMatch"].ID
	head, err := d.client.BlockNumber(d.ctx)
	d.r.NoError(err)
	var winTx *types.Transaction
	for height := searchFrom; height <= head; height++ {
		block, err := d.client.BlockByNumber(d.ctx, new(big.Int).SetUint64(height))
		d.r.NoError(err)
		for _, tx := range block.Transactions() {
			if tx.To() == nil || *tx.To() != childAddress || !bytes.HasPrefix(tx.Data(), selector) {
				continue
			}
			sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
			d.r.NoError(err)
			if sender == d.nodeSigner {
				winTx = tx
			}
		}
	}
	d.r.NotNil(winTx, "the node must win the leaf match from its PRT signer")
	receipt, err := d.client.TransactionReceipt(d.ctx, winTx.Hash())
	d.r.NoError(err)
	d.r.Equal(uint64(1), receipt.Status, "the leaf win must be mined successfully")
	return winTx
}

func runNodeOffDuringItsClock(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), passiveObserverTimeout)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	var logs LogChecker
	logs.StartLogCapture()
	logs.SetExpectedLogs(t, prtBlockOutOfRangeAllowlist)
	t.Cleanup(func() { logs.CheckLogs(t) })
	// 1. The disputed epoch 1, the node's join in its root tournament, and the
	// rival's join with a tree of equal leaves.
	d := newActiveDispute(ctx, t, client, envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp"))
	rootAddress := *d.epoch.TournamentAddress
	root, err := itournament.NewITournament(rootAddress, client)
	d.r.NoError(err)
	d.waitNodeJoined(root, *d.epoch.Commitment)
	descriptor, err := root.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	rivalTree := newEqualRivalTree(d.r, d.state, common.Hash(descriptor.InitialHash), model.Log2EpochComputationHashLeafCount)
	rivalRoot := rivalJoin(d.passiveDisputeFixture, root, d.rival, rivalTree)
	id := d.matchWithNodeFirst(rootAddress, *d.epoch.Commitment, rivalRoot)
	joinIdentity := "condition=prt_different_final_state_joined application=" + regexp.QuoteMeta(d.appName) +
		" address=" + regexp.QuoteMeta(d.appAddress.Hex()) + " epoch_index=1 root_tournament=" +
		regexp.QuoteMeta(rootAddress.Hex()) + " commitment=" + regexp.QuoteMeta(rivalRoot.Hex())
	logs.SetExpectedLogs(t,
		prtBlockOutOfRangeAllowlist,
		ExpectedLog{
			Pattern: regexp.MustCompile("(?i)" + joinIdentity +
				".*" + regexp.QuoteMeta("joined_final_state="+d.state.Hex())),
			Level: LevelInfo, Required: true, Reason: differentFinalStateReason,
		},
		ExpectedLog{
			Pattern: regexp.MustCompile("(?i)condition=prt_commitment_lost application=" +
				regexp.QuoteMeta(d.appName) + " address=" + regexp.QuoteMeta(d.appAddress.Hex()) +
				".*" + regexp.QuoteMeta("root_tournament="+rootAddress.Hex())),
			Level: LevelError, Required: true, Reason: "the node's defended commitment loses the match by timeout",
		},
		ExpectedLog{
			Pattern: regexp.MustCompile("(?i)condition=epoch_claim_lost application=" +
				regexp.QuoteMeta(d.appName) + " epoch_index=1 root=" + regexp.QuoteMeta(rootAddress.Hex()) +
				".*" + regexp.QuoteMeta("local machine="+d.epoch.MachineHash.Hex()) +
				".*" + regexp.QuoteMeta("chain machine="+d.state.Hex())),
			Level: LevelError, Required: true, Reason: "the on-chain result of epoch 1 differs from the node's local machine state",
		},
		ExpectedLog{
			Pattern: regexp.MustCompile("(?i)condition=prt_lost_epoch_waiting_for_stage application=" +
				regexp.QuoteMeta(d.appName) + ".*tournament=" + regexp.QuoteMeta(rootAddress.Hex())),
			Level: LevelError, Reason: "the root chose the rival result before a stage was observed",
		},
		ExpectedLog{
			Pattern: regexp.MustCompile("(?i)condition=prt_lost_epoch_staged application=" +
				regexp.QuoteMeta(d.appName) + ".*epoch_index=1.*tournament=" + regexp.QuoteMeta(rootAddress.Hex())),
			Level: LevelError, Required: true, Reason: "a different result was staged on-chain while the node was off",
		},
		ExpectedLog{
			Pattern: regexp.MustCompile(`PRT protection stopped.*application=` + regexp.QuoteMeta(d.appName) +
				`.*epoch_index=2.*cause="application status DIVERGED`),
			Level: LevelError, Required: true, Reason: "the DIVERGED application stops the protection of the root of epoch 2",
		})
	// 2. The rival moves one time, so it is now the node's turn to respond.
	d.rivalPlay(root, rootAddress, id, true, rivalTree, func(moves int) bool { return moves >= 1 })
	// 3. The node stops before it can answer its turn.
	stopSharedNode(t)
	t.Cleanup(func() {
		if !isNodeSelfManaged() {
			startSharedNode(t)
		}
	})
	// 4. The node's clock is the one that must run; let it expire.
	nodeStanding, err := root.CommitmentStanding(&bind.CallOpts{Context: ctx}, *d.epoch.Commitment)
	d.r.NoError(err)
	if !nodeStanding.ClockRunning {
		// The node answered before it stopped; the rival moves again so the node owes the next move.
		d.rivalPlay(root, rootAddress, id, true, rivalTree, func(moves int) bool { return moves >= 1 })
		nodeStanding, err = root.CommitmentStanding(&bind.CallOpts{Context: ctx}, *d.epoch.Commitment)
		d.r.NoError(err)
	}
	d.r.True(nodeStanding.ClockRunning, "the stopped node must be the commitment whose clock runs")
	from, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	d.mineTo(nodeStanding.ClockDeadline + 1)
	// 5. The rival wins the match by timeout while the node is off. Dave checks the
	// winner's commitment against its two top children, so the rival presents the
	// top-level children of its equal-leaf tree.
	top := model.RepeatedStateHashRoot(d.state, model.Log2EpochComputationHashLeafCount-1)
	tx, err := root.WinMatchByTimeout(d.rival, id, [32]byte(top), [32]byte(top))
	d.record(tx, err)
	rootDescriptor, err := root.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.mineTo(rootDescriptor.StartInstant + rootDescriptor.Allowance)
	rootCtx, rootCancel := context.WithTimeout(ctx, claimAcceptedTimeout)
	defer rootCancel()
	d.r.NoError(pollUntil(rootCtx, passiveObserverPoll, func() (bool, error) {
		standing, err := root.TournamentStanding(&bind.CallOpts{Context: rootCtx})
		if err != nil {
			return false, err
		}
		return standing.HasCandidate, nil
	}), "the rival must win the match by timeout")
	winStanding, err := root.TournamentStanding(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.True(winStanding.HasCandidate)
	d.r.Equal(rivalRoot, common.Hash(winStanding.Candidate))
	d.r.Equal(d.state, common.Hash(winStanding.FinalState))
	// 6. The node sent nothing while it was stopped.
	head, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	d.requireNoTxFrom(d.nodeSigner, from, head)
	// 7. The node restarts and must report the loss.
	startSharedNode(t)
	restartFrom, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	// 8. The node logs the lost commitment and the lost claim (checked in cleanup);
	// wait for the loss to be reconciled.
	lossCtx, lossCancel := context.WithTimeout(ctx, claimAcceptedTimeout)
	defer lossCancel()
	d.r.NoError(pollUntil(lossCtx, 2*time.Second, func() (bool, error) {
		var response api.SingleResponse[*model.Epoch]
		params := api.GetEpochParams{Application: d.appName, EpochIndex: "0x1"}
		if err := d.rpc.Call(lossCtx, "cartesi_getEpoch", params, &response); err != nil {
			return false, err
		}
		if response.Data == nil {
			return false, nil
		}
		return response.Data.Status == model.EpochStatus_ClaimLost, nil
	}), "the restarted node must record epoch 1 as lost")
	// 9. Assert by JSON-RPC that epoch 1 is lost and the application diverged.
	var lostEpoch api.SingleResponse[*model.Epoch]
	d.r.NoError(d.rpc.Call(ctx, "cartesi_getEpoch", api.GetEpochParams{Application: d.appName, EpochIndex: "0x1"}, &lostEpoch))
	d.r.NotNil(lostEpoch.Data)
	d.r.Equal(model.EpochStatus_ClaimLost, lostEpoch.Data.Status)
	divergeCtx, divergeCancel := context.WithTimeout(ctx, claimAcceptedTimeout)
	defer divergeCancel()
	d.r.NoError(pollUntil(divergeCtx, 2*time.Second, func() (bool, error) {
		var response api.SingleResponse[*model.Application]
		params := api.GetApplicationParams{Application: d.appName}
		if err := d.rpc.Call(divergeCtx, "cartesi_getApplication", params, &response); err != nil {
			return false, err
		}
		if response.Data == nil {
			return false, nil
		}
		return response.Data.Status == model.ApplicationStatus_Diverged, nil
	}), "the application must reach DIVERGED")
	var diverged api.SingleResponse[*model.Application]
	d.r.NoError(d.rpc.Call(ctx, "cartesi_getApplication", api.GetApplicationParams{Application: d.appName}, &diverged))
	d.r.NotNil(diverged.Data)
	d.r.Equal(model.ApplicationStatus_Diverged, diverged.Data.Status)
	// 10. The rival stages and accepts epoch 1 with its state.
	index := big.NewInt(1)
	tx, err = d.consensus.StageTournamentResult(d.rival, index, d.proof)
	d.record(tx, err)
	_, stageBlock, err := waitForPRTStage(ctx, d.appName, 1, d.consensus)
	d.r.NoError(err, "the rival must stage epoch 1")
	period, err := d.consensus.GetClaimStagingPeriod(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.True(period.IsUint64())
	d.mineTo(stageBlock + period.Uint64())
	tx, err = d.consensus.AcceptStagedTournamentResult(d.rival, index)
	d.record(tx, err)
	_, err = waitForEpochStatus(ctx, t, d.appName, 1, model.EpochStatus_ClaimLost)
	d.r.NoError(err, "the accepted on-chain result must keep epoch 1 lost")
	// 11. The rival accept closed epoch 1 and created the root tournament of
	// epoch 2. The node must not join it, because the application is DIVERGED,
	// and it must warn the operator with the join deadline. Wait for the line,
	// without mining.
	protPattern := regexp.MustCompile(`PRT protection stopped.*application=` + regexp.QuoteMeta(d.appName) +
		`.*epoch_index=2.*cause="application status DIVERGED.*join_close_block=[0-9]+`)
	protCtx, protCancel := context.WithTimeout(ctx, time.Minute)
	defer protCancel()
	d.r.NoError(pollUntil(protCtx, time.Second, func() (bool, error) {
		_, ok := d.nodeLogLine(protPattern)
		return ok, nil
	}), "the node must stop the PRT protection of epoch 2 and warn the operator")
	// The node sent no stage, no accept, and no new join after it restarted.
	endHead, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	d.requireNoTxFrom(d.nodeSigner, restartFrom, endHead)
	// 12. The node reports the lost epoch with the rival outputs root.
	d.requireLostEpochOutputs()
}

func runSignerWithoutFunds(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), passiveObserverTimeout)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	var logs LogChecker
	logs.StartLogCapture()
	logs.SetExpectedLogs(t, prtBlockOutOfRangeAllowlist)
	t.Cleanup(func() { logs.CheckLogs(t) })
	// 1. The disputed epoch 1 and the node's join in its root tournament.
	d := newActiveDispute(ctx, t, client, envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp"))
	rootAddress := *d.epoch.TournamentAddress
	root, err := itournament.NewITournament(rootAddress, client)
	d.r.NoError(err)
	d.waitNodeJoined(root, *d.epoch.Commitment)
	// 2. The node signer must not be able to pay for a move.
	d.r.NoError(anvilSetBalance(ctx, d.nodeSigner.Hex(), "0x1"), "drain the node signer")
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
		defer cleanupCancel()
		d.r.NoError(anvilSetBalance(cleanupCtx, d.nodeSigner.Hex(), "0x3635c9adc5dea00000"), "refund the node signer")
	})
	wei, err := client.BalanceAt(ctx, d.nodeSigner, nil)
	d.r.NoError(err)
	d.r.Equal(big.NewInt(1), wei, "the node signer must hold exactly 1 wei")
	// 3. The rival joins. The rival moves only if it owes the next move; when
	// the node owes the move the rival plays none, because the unfunded node
	// cannot answer.
	descriptor, err := root.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	rivalTree := newEqualRivalTree(d.r, d.state, common.Hash(descriptor.InitialHash), model.Log2EpochComputationHashLeafCount)
	rivalRoot := rivalJoin(d.passiveDisputeFixture, root, d.rival, rivalTree)
	id := d.matchWithNodeFirst(rootAddress, *d.epoch.Commitment, rivalRoot)
	stop := func(int) bool { return true }
	view := d.matchView(rootAddress, id)
	if (view.Phase == model.MatchPhaseBisecting && view.Bisecting.Responder == model.CommitmentSideTwo) ||
		(view.Phase == model.MatchPhaseReadyToSeal && view.ReadyToSeal.Responder == model.CommitmentSideTwo) {
		stop = func(moves int) bool { return moves >= 1 }
	}
	d.rivalPlay(root, rootAddress, id, true, rivalTree, stop)
	logs.SetExpectedLogs(t,
		prtBlockOutOfRangeAllowlist,
		ExpectedLog{
			Pattern: regexp.MustCompile("(?i)condition=prt_different_final_state_joined application=" +
				regexp.QuoteMeta(d.appName) + " address=" + regexp.QuoteMeta(d.appAddress.Hex()) +
				" epoch_index=1 root_tournament=" + regexp.QuoteMeta(rootAddress.Hex()) +
				" commitment=" + regexp.QuoteMeta(rivalRoot.Hex()) +
				".*" + regexp.QuoteMeta("joined_final_state="+d.state.Hex())),
			Level: LevelInfo, Required: true, Reason: differentFinalStateReason,
		},
		ExpectedLog{
			Pattern: regexp.MustCompile("(?i)condition=prt_commitment_lost application=" +
				regexp.QuoteMeta(d.appName) + " address=" + regexp.QuoteMeta(d.appAddress.Hex()) +
				".*root_tournament=" + regexp.QuoteMeta(rootAddress.Hex())),
			Level: LevelError, Required: true, Reason: "the node's defended commitment loses the match by timeout",
		},
		ExpectedLog{
			Pattern: regexp.MustCompile("(?i)condition=epoch_claim_lost application=" +
				regexp.QuoteMeta(d.appName) + " epoch_index=1 root=" + regexp.QuoteMeta(rootAddress.Hex()) +
				".*local machine=" + regexp.QuoteMeta(d.epoch.MachineHash.Hex()) +
				".*chain machine=" + regexp.QuoteMeta(d.state.Hex())),
			Level: LevelError, Required: true, Reason: "the on-chain result of epoch 1 differs from the node's local machine state",
		},
		ExpectedLog{
			Pattern: regexp.MustCompile("(?i)condition=prt_lost_epoch_waiting_for_stage application=" +
				regexp.QuoteMeta(d.appName) + ".*tournament=" + regexp.QuoteMeta(rootAddress.Hex())),
			Level: LevelError, Reason: "the root chose the rival result before a stage was observed",
		},
		ExpectedLog{
			Pattern: regexp.MustCompile("(?i)condition=prt_lost_epoch_staged application=" +
				regexp.QuoteMeta(d.appName) + ".*epoch_index=1.*tournament=" + regexp.QuoteMeta(rootAddress.Hex())),
			Level: LevelError, Required: true, Reason: "a different result was staged on-chain while the node was on",
		},
		ExpectedLog{
			Pattern: regexp.MustCompile("(?i)condition=prt_dispute_insufficient_funds address=" +
				regexp.QuoteMeta(d.appAddress.Hex()) + ".*signer=" + regexp.QuoteMeta(d.nodeSigner.Hex())),
			Level: LevelError, Required: true, Reason: "the drained PRT signer cannot fund the node's dispute move",
		},
		ExpectedLog{
			Pattern: regexp.MustCompile(`PRT protection stopped.*application=` + regexp.QuoteMeta(d.appName) +
				`.*epoch_index=2.*cause="application status DIVERGED`),
			Level: LevelError, Required: true, Reason: "the DIVERGED application stops the protection of the root of epoch 2",
		})
	// 4. The node warns the operator that its signer cannot fund the move.
	alertCtx, alertCancel := context.WithTimeout(ctx, 3*time.Minute)
	defer alertCancel()
	alertPattern := regexp.MustCompile("(?i)" + regexp.QuoteMeta("condition=prt_dispute_insufficient_funds") +
		".*address=" + regexp.QuoteMeta(d.appAddress.Hex()))
	var alertLine string
	d.r.NoError(pollUntil(alertCtx, time.Second, func() (bool, error) {
		line, ok := d.nodeLogLine(alertPattern)
		if ok {
			alertLine = line
		}
		return ok, nil
	}), "the node must warn that its PRT signer cannot fund the dispute action")
	d.r.Contains(strings.ToLower(alertLine), "signer="+strings.ToLower(d.nodeSigner.Hex()),
		"the alert must name the drained signer")
	d.r.Regexp(`exclusive_expiry=[0-9]+`, alertLine, "the alert must carry the move deadline block")
	d.r.Contains(alertLine, "minimum funding before gas estimation", "1 wei fails the check before gas estimation")
	// The same ERROR comes when the balance passes the check before gas estimation
	// and cannot pay the move. Then the provider refuses the estimate with the real
	// fees, and the node estimates again with zero fees. The balance is 10% above
	// the minimum of the first ERROR: with the empty blocks of the devnet, the base
	// fee goes down and the minimum does not increase.
	weiField := func(line, name string) *big.Int {
		match := regexp.MustCompile(name + `=([0-9]+)`).FindStringSubmatch(line)
		d.r.Len(match, 2, "the alert must carry %s", name)
		value, ok := new(big.Int).SetString(match[1], 10)
		d.r.True(ok)
		return value
	}
	minimum := weiField(alertLine, "required_wei")
	balance := new(big.Int).Add(minimum, new(big.Int).Div(minimum, big.NewInt(10)))
	refusedFrom := time.Now()
	d.r.NoError(anvilSetBalance(ctx, d.nodeSigner.Hex(), "0x"+balance.Text(16)), "fund the node signer above the minimum")
	refusedPattern := regexp.MustCompile("(?i)" + regexp.QuoteMeta("condition=prt_dispute_insufficient_funds") +
		".*address=" + regexp.QuoteMeta(d.appAddress.Hex()) + ".* available_wei=" + balance.String() + " ")
	refusedCtx, refusedCancel := context.WithTimeout(ctx, time.Minute)
	defer refusedCancel()
	var refusedLine string
	d.r.NoError(pollUntil(refusedCtx, time.Second, func() (bool, error) {
		line, ok := d.nodeLogLine(refusedPattern)
		refusedLine = line
		return ok, nil
	}), "the node must give the funding ERROR after the provider refuses the real-fee estimate")
	d.r.Contains(refusedLine, "funding after a refused real-fee gas estimate", "the node estimated again with zero fees")
	d.r.Regexp(`exclusive_expiry=[0-9]+`, refusedLine, "the alert must carry the move deadline block")
	required := weiField(refusedLine, "required_wei")
	d.r.Positive(required.Cmp(balance), "the padded move costs more than the balance")
	d.r.Equal(new(big.Int).Sub(required, balance), weiField(refusedLine, "missing_wei"))
	_, refusals, err := readNodeLogMatches(refusedFrom, time.Now(), []ExpectedLog{{
		Pattern: regexp.MustCompile("(?i)condition=prt_dispute_publication_refused address=" + regexp.QuoteMeta(d.appAddress.Hex())),
		Level:   LevelWarn,
	}})
	d.r.NoError(err)
	d.r.Zero(refusals[0], "the funding ERROR replaces the WARN of a refused publication")
	// 5. The node's clock expires and the rival wins by timeout, also when the
	// rival made no move.
	nodeStanding, err := root.CommitmentStanding(&bind.CallOpts{Context: ctx}, *d.epoch.Commitment)
	d.r.NoError(err)
	d.r.True(nodeStanding.ClockRunning, "the unfunded node must be the commitment whose clock runs")
	lossFrom, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	d.mineTo(nodeStanding.ClockDeadline + 1)
	top := model.RepeatedStateHashRoot(d.state, model.Log2EpochComputationHashLeafCount-1)
	tx, err := root.WinMatchByTimeout(d.rival, id, [32]byte(top), [32]byte(top))
	d.record(tx, err)
	rootDescriptor, err := root.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.mineTo(rootDescriptor.StartInstant + rootDescriptor.Allowance)
	rootCtx, rootCancel := context.WithTimeout(ctx, claimAcceptedTimeout)
	defer rootCancel()
	d.r.NoError(pollUntil(rootCtx, passiveObserverPoll, func() (bool, error) {
		standing, err := root.TournamentStanding(&bind.CallOpts{Context: rootCtx})
		if err != nil {
			return false, err
		}
		return standing.HasCandidate, nil
	}), "the rival must win the match by timeout")
	winStanding, err := root.TournamentStanding(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.True(winStanding.HasCandidate)
	d.r.Equal(rivalRoot, common.Hash(winStanding.Candidate))
	d.r.Equal(d.state, common.Hash(winStanding.FinalState))
	// 6. The node must reconcile the loss.
	lossCtx, lossCancel := context.WithTimeout(ctx, claimAcceptedTimeout)
	defer lossCancel()
	d.r.NoError(pollUntil(lossCtx, 2*time.Second, func() (bool, error) {
		var response api.SingleResponse[*model.Epoch]
		params := api.GetEpochParams{Application: d.appName, EpochIndex: "0x1"}
		if err := d.rpc.Call(lossCtx, "cartesi_getEpoch", params, &response); err != nil {
			return false, err
		}
		if response.Data == nil {
			return false, nil
		}
		return response.Data.Status == model.EpochStatus_ClaimLost, nil
	}), "the node must record epoch 1 as lost")
	// 7. The loss and the divergence must be visible by JSON-RPC.
	var lostEpoch api.SingleResponse[*model.Epoch]
	d.r.NoError(d.rpc.Call(ctx, "cartesi_getEpoch", api.GetEpochParams{Application: d.appName, EpochIndex: "0x1"}, &lostEpoch))
	d.r.NotNil(lostEpoch.Data)
	d.r.Equal(model.EpochStatus_ClaimLost, lostEpoch.Data.Status)
	divergeCtx, divergeCancel := context.WithTimeout(ctx, claimAcceptedTimeout)
	defer divergeCancel()
	d.r.NoError(pollUntil(divergeCtx, 2*time.Second, func() (bool, error) {
		var response api.SingleResponse[*model.Application]
		params := api.GetApplicationParams{Application: d.appName}
		if err := d.rpc.Call(divergeCtx, "cartesi_getApplication", params, &response); err != nil {
			return false, err
		}
		if response.Data == nil {
			return false, nil
		}
		return response.Data.Status == model.ApplicationStatus_Diverged, nil
	}), "the application must reach DIVERGED")
	var diverged api.SingleResponse[*model.Application]
	d.r.NoError(d.rpc.Call(ctx, "cartesi_getApplication", api.GetApplicationParams{Application: d.appName}, &diverged))
	d.r.NotNil(diverged.Data)
	d.r.Equal(model.ApplicationStatus_Diverged, diverged.Data.Status)
	// 8. The rival stages and accepts the different result.
	index := big.NewInt(1)
	tx, err = d.consensus.StageTournamentResult(d.rival, index, d.proof)
	d.record(tx, err)
	_, stageBlock, err := waitForPRTStage(ctx, d.appName, 1, d.consensus)
	d.r.NoError(err, "the rival must stage epoch 1")
	period, err := d.consensus.GetClaimStagingPeriod(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.True(period.IsUint64())
	d.mineTo(stageBlock + period.Uint64())
	tx, err = d.consensus.AcceptStagedTournamentResult(d.rival, index)
	d.record(tx, err)
	_, err = waitForEpochStatus(ctx, t, d.appName, 1, model.EpochStatus_ClaimLost)
	d.r.NoError(err, "the accepted on-chain result must keep epoch 1 lost")
	// 9. The rival accept closed epoch 1 and created the root tournament of
	// epoch 2. The node must not join it, because the application is DIVERGED,
	// and it must warn the operator with the join deadline. Wait for the line,
	// without mining.
	protPattern := regexp.MustCompile(`PRT protection stopped.*application=` + regexp.QuoteMeta(d.appName) +
		`.*epoch_index=2.*cause="application status DIVERGED.*join_close_block=[0-9]+`)
	protCtx, protCancel := context.WithTimeout(ctx, time.Minute)
	defer protCancel()
	d.r.NoError(pollUntil(protCtx, time.Second, func() (bool, error) {
		_, ok := d.nodeLogLine(protPattern)
		return ok, nil
	}), "the node must stop the PRT protection of epoch 2 and warn the operator")
	head, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	// No transaction from the node signer is in the blocks from the loss to
	// that head.
	d.requireNoTxFrom(d.nodeSigner, lossFrom, head)
	// 10. The node reports the lost epoch with the rival outputs root, before the refund.
	d.requireLostEpochOutputs()
	// 11. The node signer gets its balance back before the subtest ends. Only
	// the balance check follows the refund.
	d.r.NoError(anvilSetBalance(ctx, d.nodeSigner.Hex(), "0x3635c9adc5dea00000"), "refund the node signer")
	refunded, err := client.BalanceAt(ctx, d.nodeSigner, nil)
	d.r.NoError(err)
	fullBalance := big.NewInt(1000)
	fullBalance.Mul(fullBalance, big.NewInt(1e18))
	d.r.Equal(fullBalance, refunded, "the node signer must hold its balance back")
}

// firstLeafDispute has a child tournament for the first sample of an epoch.
type firstLeafDispute struct {
	d            *activeDispute
	root         *itournament.ITournament
	rootAddress  common.Address
	id           itournament.MatchId
	child        *itournament.ITournament
	childAddress common.Address
}

// reportEchoChild sets up the report-echo dispute: the echo application with
// reports only, the rival tree of equal leaves, the rival join, and the root
// match sealed at leaf 0. The subtest then waits for the node in the child and
// calls finish.
func reportEchoChild(ctx context.Context, t *testing.T, client *ethclient.Client, logs *LogChecker) firstLeafDispute {
	t.Helper()
	reportPath := os.Getenv("CARTESI_TEST_REPORT_ECHO_DAPP_PATH")
	if reportPath == "" {
		t.Fatal("CARTESI_TEST_REPORT_ECHO_DAPP_PATH must be set")
	}
	logs.StartLogCapture()
	logs.SetExpectedLogs(t, prtBlockOutOfRangeAllowlist)
	d := newActiveDispute(ctx, t, client, reportPath)
	return openFirstLeafDispute(ctx, t, client, logs, d)
}

func openFirstLeafDispute(
	ctx context.Context, t *testing.T, client *ethclient.Client, logs *LogChecker, d *activeDispute, extraLogs ...ExpectedLog,
) firstLeafDispute {
	t.Helper()
	rootAddress := *d.epoch.TournamentAddress
	root, err := itournament.NewITournament(rootAddress, client)
	d.r.NoError(err)
	d.waitNodeJoined(root, *d.epoch.Commitment)
	descriptor, err := root.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.Equal(d.start, common.Hash(descriptor.InitialHash), "the root must start at the epoch 1 state")
	tree := newEqualRivalTree(d.r, d.state, d.start, model.Log2EpochComputationHashLeafCount)
	rivalRoot := rivalJoin(d.passiveDisputeFixture, root, d.rival, tree)
	id := d.matchWithNodeFirst(rootAddress, *d.epoch.Commitment, rivalRoot)
	// The node logs the rival join; the full list needs the rival root.
	logs.SetExpectedLogs(t, append(d.leafDisputeExpectedLogs(rootAddress, rivalRoot), extraLogs...)...)
	// Turn block production on. From here the test does not mine during the collection.
	setAnvilIntervalMining(ctx, t, 1)
	// Play the root match until the rival seals it at leaf 0. The seal creates
	// the child tournament, where the node wins with the step proof.
	d.rivalPlay(root, rootAddress, id, true, tree, nil)
	view := d.matchView(rootAddress, id)
	d.r.Equal(model.MatchPhaseSealed, view.Phase, "the root match must be sealed")
	d.r.NotNil(view.Sealed)
	d.r.Equal(d.start, view.Sealed.AgreeState, "the rival shares every leaf with the node, so the agree state is the initial hash")
	d.r.Equal(0, view.Sealed.DivergencePosition.Cmp(big.NewInt(0)), "the only divergent leaf is leaf 0")
	childAddress := d.childOf(root, id)
	child, err := itournament.NewITournament(childAddress, client)
	d.r.NoError(err)
	childDescriptor, err := child.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.Equal(d.start, common.Hash(childDescriptor.InitialHash), "the child must start at the agree state")
	return firstLeafDispute{d: d, root: root, rootAddress: rootAddress, id: id, child: child, childAddress: childAddress}
}

// playLeaf drives the existing local rival fixture through the child match.
// It returns the first block in which to look for the node's leaf proof.
func (s firstLeafDispute) playLeaf(nodeChild common.Hash) uint64 {
	s.d.t.Helper()
	d := s.d
	childJoinFrom, err := d.client.BlockNumber(d.ctx)
	d.r.NoError(err)
	childTree := newEqualRivalTree(d.r, d.state, d.start, model.Log2RootTournamentStride)
	rivalChild := rivalJoin(d.passiveDisputeFixture, s.child, d.rival, childTree)
	childID := d.matchWithNodeFirst(s.childAddress, nodeChild, rivalChild)
	d.rivalPlay(s.child, s.childAddress, childID, false, childTree, nil)
	return childJoinFrom
}

// finishReportEcho verifies settlement and the report after the leaf win.
func (s firstLeafDispute) finishReportEcho(nodeChild common.Hash) {
	s.d.t.Helper()
	d := s.d
	childJoinFrom := s.playLeaf(nodeChild)
	d.finishWonLeafDispute(s.root, s.rootAddress, s.id, s.child, s.childAddress, childJoinFrom)
	d.requireAcceptedEpochRoots()
	outputs, err := readOutputs(d.ctx, d.appName)
	d.r.NoError(err, "read the node outputs")
	for _, output := range outputs.Data {
		d.r.NotEqual(uint64(1), output.EpochIndex, "the report echo must not output the input in epoch 1")
	}
	reports, err := readReports(d.ctx, d.appName)
	d.r.NoError(err, "read the node reports")
	var report *model.Report
	for i := range reports.Data {
		if reports.Data[i].EpochIndex == 1 {
			d.r.Nil(report, "epoch 1 must hold exactly one report")
			report = &reports.Data[i]
		}
	}
	d.r.NotNil(report, "the report-echo application must report the input in epoch 1")
	d.r.Equal([]byte(activeDisputePayload), report.RawData, "the report must be the automatic yield of the input")
}

func runReportEchoPlaysToTheLeaf(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	var logs LogChecker
	t.Cleanup(func() { logs.CheckLogs(t) })
	s := reportEchoChild(ctx, t, client, &logs)
	d, child := s.d, s.child
	// Wait for the node's join in the child. The node collects the child with
	// real execution of the input, in about three minutes; the subtest logs the
	// margin of the join to the join deadline.
	joinStart := time.Now()
	nodeChild := common.Hash{}
	joinCtx, joinCancel := context.WithTimeout(ctx, 8*time.Minute)
	defer joinCancel()
	d.r.NoError(pollUntil(joinCtx, passiveObserverPoll, func() (bool, error) {
		standing, err := child.TournamentStanding(&bind.CallOpts{Context: joinCtx})
		if err != nil {
			return false, err
		}
		if standing.HasCandidate {
			nodeChild = common.Hash(standing.Candidate)
		}
		return nodeChild != (common.Hash{}), nil
	}), "the node must join the child tournament")
	t.Logf("the node joined the child tournament after %s", time.Since(joinStart))
	for _, line := range d.nodeLogLines(d.childCollectionEndPattern(s.childAddress)) {
		t.Logf("node child collection end: %s", line)
	}
	head, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	childDescriptor, err := child.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	margin := new(big.Int).Sub(new(big.Int).SetUint64(childDescriptor.StartInstant+childDescriptor.Allowance), new(big.Int).SetUint64(head))
	t.Logf("the node joined the child with %s blocks before its join deadline", margin)
	s.finishReportEcho(nodeChild)
}

func runRestartDuringChildCollection(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Minute)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	var logs LogChecker
	t.Cleanup(func() { logs.CheckLogs(t) })
	// 1. The report-echo dispute, the root match sealed at leaf 0.
	s := reportEchoChild(ctx, t, client, &logs)
	d, child, childAddress := s.d, s.child, s.childAddress
	// 2. The node found the child tournament and started its collection.
	discoveryCtx, discoveryCancel := context.WithTimeout(ctx, 2*time.Minute)
	defer discoveryCancel()
	var discoveryLine string
	d.r.NoError(pollUntil(discoveryCtx, time.Second, func() (bool, error) {
		line, ok := d.nodeLogLine(d.childDiscoveryPattern(childAddress))
		if ok {
			discoveryLine = line
		}
		return ok, nil
	}), "the node must find the child tournament")
	t.Logf("the node found the child tournament: %s", discoveryLine)
	// 3. Inside the collection the child must have no candidate yet and the
	// collection must not have ended.
	time.Sleep(60 * time.Second)
	standing, err := child.TournamentStanding(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.False(standing.HasCandidate, "the collection is still open, so the child must have no candidate")
	endLines := d.nodeLogLines(d.childCollectionEndPattern(childAddress))
	d.r.Empty(endLines, "the collection is still open, so it must not have ended")
	// 4. Stopping the node cancels the collection.
	stopSharedNode(t)
	t.Cleanup(func() {
		if !isNodeSelfManaged() {
			startSharedNode(t)
		}
	})
	stoppedAt := time.Now()
	time.Sleep(5 * time.Second)
	endElapsed := regexp.MustCompile(`(?i)elapsed=([^ ]+)`)
	elapsedOf := func(line string) string {
		if match := endElapsed.FindStringSubmatch(line); match != nil {
			return match[1]
		}
		return ""
	}
	canceled := d.nodeLogLines(d.childCollectionEndPattern(childAddress))
	d.r.Len(canceled, 1, "the stop must end the collection exactly once")
	d.r.NotContains(canceled[0], "error=<nil>", "the stop must interrupt the collection, not finish it")
	t.Logf("the canceled child collection: elapsed=%s line=%s", elapsedOf(canceled[0]), canceled[0])
	// 5. The node restarts and collects the child again.
	startSharedNode(t)
	// 6. The node joins the child after the restart.
	nodeChild := common.Hash{}
	joinCtx, joinCancel := context.WithTimeout(ctx, 10*time.Minute)
	defer joinCancel()
	d.r.NoError(pollUntil(joinCtx, passiveObserverPoll, func() (bool, error) {
		standing, err := child.TournamentStanding(&bind.CallOpts{Context: joinCtx})
		if err != nil {
			return false, err
		}
		if standing.HasCandidate {
			nodeChild = common.Hash(standing.Candidate)
		}
		return nodeChild != (common.Hash{}), nil
	}), "the node must join the child tournament after the restart")
	t.Logf("the node joined the child tournament %s after the stop", time.Since(stoppedAt))
	head, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	childDescriptor, err := child.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	margin := new(big.Int).Sub(new(big.Int).SetUint64(childDescriptor.StartInstant+childDescriptor.Allowance), new(big.Int).SetUint64(head))
	t.Logf("the node joined the child with %s blocks before its join deadline", margin)
	// 7. The restarted collection ends normally.
	done := d.nodeLogLines(d.childCollectionEndPattern(childAddress))
	d.r.Len(done, 2, "the restart must end the collection exactly once more")
	d.r.Contains(done[1], "error=<nil>", "the restarted collection must end without error")
	for _, line := range done {
		t.Logf("child collection end: elapsed=%s line=%s", elapsedOf(line), line)
	}
	// 8. The rival plays the leaf and the node wins the dispute.
	s.finishReportEcho(nodeChild)
}
