// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

func (s *EchoPrtSuite) TestRivalWarningWaitsForSendingMargin() {
	if !isNodeSelfManaged() {
		s.T().Skip("the fixture restarts the test-managed sending node")
	}
	s.SetExpectedLogs(s.T(), anvilBlockOutOfRangeAllowlist)
	for _, scenario := range []struct {
		name      string
		unfunded  bool
		otherJoin bool
	}{
		{name: "node_joins"},
		{name: "no_join", unfunded: true},
		{name: "third_party_joins", unfunded: true, otherJoin: true},
	} {
		s.T().Run(scenario.name, func(t *testing.T) {
			s.checkRivalWarning(t, scenario.unfunded, scenario.otherJoin)
		})
	}
}

func (s *EchoPrtSuite) checkRivalWarning(t *testing.T, unfunded, otherJoin bool) {
	t.Helper()
	r := require.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	opts := &bind.CallOpts{Context: ctx}
	policy, err := config.GetBlockchainDefaultBlock()
	r.NoError(err)

	// Keep the height steady until the first INFO proves the observer saw the rival.
	setAnvilIntervalMining(ctx, t, 0)
	setAnvilAutomine(ctx, t, true)
	signerIndex, err := strconv.ParseUint(envOrDefault("CARTESI_PRT_AUTH_MNEMONIC_ACCOUNT_INDEX", "6"), 10, 32)
	r.NoError(err)
	signer := transactorForMnemonicIndex(ctx, t, s.ethClient, uint32(signerIndex)).From
	balance, err := s.ethClient.BalanceAt(ctx, signer, nil)
	r.NoError(err)
	var app string
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		if app != "" {
			r.NoError(disableApplication(cleanup, app))
		}
		if unfunded {
			r.NoError(anvilSetBalance(cleanup, signer.Hex(), hexutil.EncodeBig(balance)))
		}
		r.NoError(anvilRPC(cleanup, "evm_setAutomine", true))
		r.NoError(anvilRPC(cleanup, "evm_setIntervalMining", 1))
		if sharedNode == nil {
			startSharedNode(t)
		}
	})
	stopSharedNode(t)
	name := uniqueAppName("prt-rival-warning")
	appAddress, dave, err := deployApplicationWithConsensus(ctx, name,
		envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp"), prtFlag, "--salt", uniqueSalt())
	r.NoError(err)
	app = name
	rootAddress, joinClose := prtProtectionEnd(ctx, t, s.ethClient, common.HexToAddress(dave), 0)
	root, err := itournament.NewITournament(rootAddress, s.ethClient)
	r.NoError(err)
	consensus, err := idaveconsensus.NewIDaveConsensus(common.HexToAddress(dave), s.ethClient)
	r.NoError(err)
	factoryAddress, err := consensus.GetTournamentFactory(opts)
	r.NoError(err)
	factory, err := imultileveltournamentfactory.NewIMultiLevelTournamentFactory(factoryAddress, s.ethClient)
	r.NoError(err)
	budgets, err := factory.TournamentParameters(opts, 0)
	r.NoError(err)
	r.Positive(budgets.ResponseBudget)

	joinRivalBeforeNode(ctx, t, s, root)
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, rivalFixtureHead(ctx, t, s)))
	first := rivalFixtureHead(ctx, t, s)
	margin := first + budgets.ResponseBudget
	r.Less(margin+1, joinClose, "the fixture must still have time to join after the response margin")
	if unfunded {
		r.NoError(anvilSetBalance(ctx, signer.Hex(), "0x0"))
		balance, err := s.ethClient.BalanceAt(ctx, signer, nil)
		r.NoError(err)
		bond, err := root.BondValue(opts)
		r.NoError(err)
		r.Positive(bond.Cmp(balance), "the sending account cannot pay the join bond")
		s.SetExpectedLogs(t, append(s.expectedLogs, rootJoinFundingLog(appAddress, rootAddress, signer))...)
	}

	start := time.Now()
	startSharedNode(t)
	// The node stores the commitment with the computed result. When the node
	// joins, the status can pass CLAIM_COMPUTED before a poll reads it.
	epoch, err := waitForEpoch(ctx, t, app, 0, func(epoch *model.Epoch) bool { return epoch.Commitment != nil })
	r.NoError(err)
	identity := regexp.QuoteMeta(" application=" + app + " ")
	info := ExpectedLog{Level: LevelInfo, Pattern: regexp.MustCompile("condition=prt_different_final_state_joined" + identity)}
	warn := ExpectedLog{Level: LevelWarn, Pattern: regexp.MustCompile("condition=prt_rival_without_node_join" + identity)}
	lateJoin := ExpectedLog{Level: LevelWarn, Pattern: regexp.MustCompile("condition=prt_root_join_late" + identity)}
	r.NoError(pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
		_, matches, err := readNodeLogMatches(start, time.Now(), []ExpectedLog{info})
		return err == nil && matches[0] == 1, err
	}), "the sending node must observe the different final state")
	_, matches, err := readNodeLogMatches(start, time.Now(), []ExpectedLog{warn})
	r.NoError(err)
	r.Equal([]int{0}, matches, "the rival INFO must not cause an immediate WARN")

	switch {
	case otherJoin:
		actor := transactorForMnemonicIndex(ctx, t, s.ethClient, passiveActorTwoIndex)
		r.NoError(anvilSetBalance(ctx, actor.From.Hex(), "0x3635c9adc5dea00000"))
		joinForeclosureEvidence(ctx, t, s.ethClient, actor, epoch, true)
		r.LessOrEqual(rivalFixtureHead(ctx, t, s), margin)
	case !unfunded:
		r.NoError(pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
			standing, err := root.CommitmentStanding(opts, *epoch.Commitment)
			return err == nil && standing.Joined && standing.Claimer == signer, err
		}), "the sender must join its own commitment")
		join := rivalFixtureHead(ctx, t, s)
		r.Greater(join, first, "the rival was already joined before the local join")
		r.LessOrEqual(join, margin)
		if policy == model.DefaultBlock_Latest {
			finalized, err := confirmedBlockAtLeast(ctx, s.ethClient.HeaderByNumber, model.DefaultBlock_Finalized, join)
			r.NoError(err)
			r.False(finalized, "restart with the join included and still unfinalized")
			stopSharedNode(t)
			startSharedNode(t)
		}
	}

	// Advance the selected view through A+G and wait for the root projection,
	// also after a latest-mode restart. A stored projection can be read before
	// the observer emits the log of the same pass, so let that pass finish.
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, margin-1))
	waitRivalWarningRootObservation(ctx, t, app, rootAddress, margin-1)
	_, matches, err = readNodeLogMatches(start, time.Now(), []ExpectedLog{warn})
	r.NoError(err)
	r.Equal([]int{0}, matches, "no WARN before the covered response margin")
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, margin+1))
	waitRivalWarningRootObservation(ctx, t, app, rootAddress, margin+1)
	if unfunded && !otherJoin {
		standing, err := root.CommitmentStanding(opts, *epoch.Commitment)
		r.NoError(err)
		r.False(standing.Joined)
		requirePrtProtectionLogs(ctx, t, &s.LogChecker, ExpectedLog{
			Level: LevelWarn, ExactlyOnce: true, Pattern: regexp.MustCompile(
				regexp.QuoteMeta(fmt.Sprintf("first_observed_latest_block=%d response_budget=%d condition=prt_rival_without_node_join",
					first, budgets.ResponseBudget)) + identity + ".*" +
					regexp.QuoteMeta(fmt.Sprintf("join_close_block=%d", joinClose)) +
					fmt.Sprintf(` observation_block=(%d|%d)\b`, margin, margin+1)),
			Reason: "the still missing commitment requires one WARN at or after A+G before the join window closes",
		})
		s.requireLateRootJoinWarning(ctx, t, app, root, budgets.ResponseBudget, joinClose)
	} else {
		standing, err := root.CommitmentStanding(opts, *epoch.Commitment)
		r.NoError(err)
		r.True(standing.Joined)
		if otherJoin {
			r.NotEqual(signer, standing.Claimer)
		}
		// Neither an earlier warning nor a delayed one after the governed
		// observation may match. Stopping waits for the observer to stop.
		stopSharedNode(t)
		_, matches, err = readNodeLogMatches(start, time.Now(), []ExpectedLog{warn})
		r.NoError(err)
		r.Equal([]int{0}, matches, "a covered join within the response margin suppresses the rival WARN")
		// The policy view at the start covers the rival join, a few blocks after
		// the root start. It passes the response budget only after the local
		// commitment joined, and the latest view shows that join.
		_, matches, err = readNodeLogMatches(start, time.Now(), []ExpectedLog{lateJoin})
		r.NoError(err)
		r.Equal([]int{0}, matches, "a join of the local commitment within the expected use gives no late join WARN")
	}
}

// requireLateRootJoinWarning checks the late root join WARN against chain data.
// The scenario is shorter than the 10 minute repetition interval, so the WARN
// comes exactly one time. The node starts after the seal, so the WARN has no
// first latest head of the seal, and the finality distance gives the expected use.
func (s *EchoPrtSuite) requireLateRootJoinWarning(ctx context.Context, t *testing.T, app string,
	root *itournament.ITournament, budget, joinClose uint64,
) {
	t.Helper()
	r := require.New(t)
	descriptor, err := root.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	r.NoError(err)
	start := descriptor.StartInstant
	pattern := regexp.MustCompile(regexp.QuoteMeta("condition=prt_root_join_late application="+app+" epoch_index=0 ") +
		".*" + regexp.QuoteMeta(fmt.Sprintf("start_block=%d ", start)) + `latest_block=(\d+) observation_block=(\d+) .*` +
		regexp.QuoteMeta(fmt.Sprintf("response_budget=%d ", budget)) + `clock_use=(\d+) expected_use=(\d+) clock_rest=(\d+) ` +
		regexp.QuoteMeta(fmt.Sprintf("join_close_block=%d", joinClose)) + `\b`)
	requirePrtProtectionLogs(ctx, t, &s.LogChecker, ExpectedLog{Level: LevelWarn, ExactlyOnce: true, Pattern: pattern,
		Reason: "the local commitment did not join within the expected use of the root clock"})
	logs, err := os.ReadFile(os.Getenv("CARTESI_TEST_NODE_LOG_FILE")) //nolint:gosec // The node log of this test run.
	r.NoError(err)
	found := pattern.FindAllStringSubmatch(stripANSI(string(logs)), -1)
	r.Len(found, 1)
	r.NotContains(found[0][0], "first_observed_latest_block=", "the node did not see the seal before its start")
	var values [5]uint64
	for i := range values {
		values[i], err = strconv.ParseUint(found[0][i+1], 10, 64)
		r.NoError(err)
	}
	latest, observed, use, expected, rest := values[0], values[1], values[2], values[3], values[4]
	r.LessOrEqual(observed, latest)
	r.LessOrEqual(latest, rivalFixtureHead(ctx, t, s))
	r.Less(latest, joinClose)
	r.Equal(latest-start, use, "the use counts from the root start to the latest head")
	r.Equal(latest-observed+budget, expected, "the expected use is the finality distance plus the response budget")
	r.Greater(observed-start, budget, "the policy view is more than the response budget after the start")
	r.Equal(observed-start-budget, use-expected)
	r.Equal(joinClose-latest, rest, "the rest of the clock ends at the join close")
}

// Under FAILED the node sends no root join (PERM-2). A rival join of an epoch
// with a stored local result gets the INFO and the WARN at the first
// observation that contains the join, without the response margin of a
// sending node. The report changes no status.
func (s *EchoPrtSuite) TestRivalWarningUnderFailedAtFirstObservation() {
	r := s.Require()
	ctx, cancel := context.WithTimeout(s.ctx, 3*time.Minute)
	defer cancel()
	opts := &bind.CallOpts{Context: ctx}
	policy, err := config.GetBlockchainDefaultBlock()
	r.NoError(err)
	dsn, err := config.GetDatabaseConnection()
	r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	r.NoError(err)
	defer repo.Close()
	s.SetExpectedLogs(s.T(), anvilBlockOutOfRangeAllowlist)

	// The sending account cannot pay a join bond, so the node computes the
	// result but does not join before the FAILED write. Only the fixture mines.
	// With no funds, this test alone does not show that a funded FAILED node
	// withholds its root join; the cold-timeout case of anvilDefendTrueRoot in
	// internal/prt/dispute_anvil_test.go shows it with a funded signer.
	signerIndex, err := strconv.ParseUint(envOrDefault("CARTESI_PRT_AUTH_MNEMONIC_ACCOUNT_INDEX", "6"), 10, 32)
	r.NoError(err)
	signer := transactorForMnemonicIndex(ctx, s.T(), s.ethClient, uint32(signerIndex)).From
	balance, err := s.ethClient.BalanceAt(ctx, signer, nil)
	r.NoError(err)
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		s.NoError(anvilSetBalance(cleanup, signer.Hex(), hexutil.EncodeBig(balance)))
		s.NoError(anvilRPC(cleanup, "evm_setAutomine", true))
		s.NoError(anvilRPC(cleanup, "evm_setIntervalMining", 1))
	}()
	setAnvilIntervalMining(ctx, s.T(), 0)
	setAnvilAutomine(ctx, s.T(), true)
	r.NoError(anvilSetBalance(ctx, signer.Hex(), "0x0"))
	s.appName = uniqueAppName("prt-failed-rival")
	_, err = deployApplication(ctx, s.appName, envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp"),
		prtFlag, "--salt", uniqueSalt())
	r.NoError(err)
	app, err := repo.GetApplication(ctx, s.appName)
	r.NoError(err)
	r.NotNil(app)
	rootAddress, joinClose := prtProtectionEnd(ctx, s.T(), s.ethClient, app.IConsensusAddress, 0)
	root, err := itournament.NewITournament(rootAddress, s.ethClient)
	r.NoError(err)
	bond, err := root.BondValue(opts)
	r.NoError(err)
	r.Positive(bond.Sign(), "an empty account cannot pay the join bond")
	s.SetExpectedLogs(s.T(), append(s.expectedLogs, rootJoinFundingLog(app.IApplicationAddress.Hex(), rootAddress, signer))...)
	_, err = advanceFixtureFinality(ctx, s.ethClient, policy)
	r.NoError(err)
	_, err = waitForEpoch(ctx, s.T(), s.appName, 0, func(epoch *model.Epoch) bool { return epoch.Commitment != nil })
	r.NoError(err)

	s.allowFailedStageProtectionStop(app, 0, rootAddress)
	r.NoError(repo.UpdateApplicationStatus(ctx, app.ID, model.ApplicationStatus_Failed, new(failedStageFixtureReason)))
	epoch, err := repo.GetEpoch(ctx, s.appName, 0)
	r.NoError(err)
	r.Equal(model.EpochStatus_ClaimComputed, epoch.Status, "the node has a stored local result and no join")
	r.NotNil(epoch.MachineHash)
	r.NotNil(epoch.CalculatedOutputsRoot)

	// Each observation that contains the rival join starts after the FAILED write.
	actor := transactorForMnemonicIndex(ctx, s.T(), s.ethClient, passiveActorOneIndex)
	r.NoError(anvilSetBalance(ctx, actor.From.Hex(), "0x3635c9adc5dea00000"))
	_, final := joinForeclosureEvidence(ctx, s.T(), s.ethClient, actor, epoch, false)
	observed, err := advanceFixtureFinality(ctx, s.ethClient, policy)
	r.NoError(err)
	head := rivalFixtureHead(ctx, s.T(), s)

	// No block comes after the first observation that contains the join, so
	// no response margin can pass. A sending node puts its margin fields
	// between the service and the condition fields.
	identity := "application=" + regexp.QuoteMeta(app.Name) + " address=(?i:" + regexp.QuoteMeta(app.IApplicationAddress.Hex()) +
		") epoch_index=0 root_tournament=(?i:" + regexp.QuoteMeta(rootAddress.Hex()) + ") "
	requirePrtProtectionLogs(ctx, s.T(), &s.LogChecker, ExpectedLog{
		Level: LevelInfo, ExactlyOnce: true, Pattern: regexp.MustCompile("condition=prt_different_final_state_joined " + identity +
			".*" + regexp.QuoteMeta("local_final_state="+epoch.MachineHash.Hex()+" joined_final_state="+final.Hex()) +
			fmt.Sprintf(`.* observation_block=%d\b`, observed)),
		Reason: "a FAILED node reports a different final state joined against its stored local result",
	}, ExpectedLog{
		Level: LevelWarn, ExactlyOnce: true, Pattern: regexp.MustCompile(`stored local result[^=]*FAILED[^=]* service=prt ` +
			"condition=prt_rival_without_node_join " + identity +
			fmt.Sprintf(`.* join_close_block=%d observation_block=%d\b`, joinClose, observed)),
		Reason: "a FAILED node cannot join its root, so it warns at the first observation of the rival",
	})
	_, matches, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{
		{Level: LevelWarn, Pattern: regexp.MustCompile(`late join[^=]* service=prt condition=prt_rival_without_node_join ` + identity)},
		{Level: LevelWarn, Pattern: regexp.MustCompile("condition=prt_rival_without_node_join " + identity)},
	})
	r.NoError(err)
	r.Equal([]int{0, 1}, matches, "the only rival WARN must not say that a late join can land")

	r.Equal(head, rivalFixtureHead(ctx, s.T(), s), "neither the node nor the fixture mined after the join observation")
	standing, err := root.CommitmentStanding(opts, *epoch.Commitment)
	r.NoError(err)
	r.False(standing.Joined, "the node must not join its root while FAILED")
	current, err := repo.GetApplication(ctx, s.appName)
	r.NoError(err)
	r.Equal(model.ApplicationStatus_Failed, current.Status)
	after, err := repo.GetEpoch(ctx, s.appName, 0)
	r.NoError(err)
	r.Equal(model.EpochStatus_ClaimComputed, after.Status)
}

// rootJoinFundingLog allows the funding ERROR of a node whose sending account
// cannot pay the join bond of the root of epoch 0.
func rootJoinFundingLog(appAddress string, root, signer common.Address) ExpectedLog {
	funding := "PRT signer cannot fund tournament join; fund the signer now; join must be included before the closing block"
	return ExpectedLog{
		Level: LevelError,
		Pattern: regexp.MustCompile("(?i)" + regexp.QuoteMeta(funding+" service=prt address="+appAddress+
			" epoch=0 tournament="+root.Hex()) + ".*" +
			regexp.QuoteMeta(" signer="+signer.Hex()+` action="join tournament"`) + `.*\bavailable_wei=0\b`),
		Reason: "this fixture deliberately leaves this signer's account unable to fund this root join",
	}
}

func joinRivalBeforeNode(ctx context.Context, t *testing.T, s *EchoPrtSuite, root *itournament.ITournament) {
	t.Helper()
	r := require.New(t)
	opts := &bind.CallOpts{Context: ctx}
	descriptor, err := root.TournamentDescriptor(opts)
	r.NoError(err)
	initial := common.Hash(descriptor.InitialHash)
	final := crypto.Keccak256Hash(initial[:], []byte("rival with a different final state"))
	tree, err := newSparseDisputeCommitment(descriptor.Height, initial, final)
	r.NoError(err)
	left, right, err := tree.rightmostChildren(descriptor.Height)
	r.NoError(err)
	_, proof, err := tree.proof(tree.leafCount() - 1)
	r.NoError(err)
	actor := transactorForMnemonicIndex(ctx, t, s.ethClient, passiveActorOneIndex)
	r.NoError(anvilSetBalance(ctx, actor.From.Hex(), "0x3635c9adc5dea00000"))
	actor.Value, err = root.BondValue(opts)
	r.NoError(err)
	tx, err := root.JoinTournament(actor, final, proof, left, right)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, waitReceipt(ctx, t, s.ethClient, tx).Status)
}

func rivalFixtureHead(ctx context.Context, t *testing.T, s *EchoPrtSuite) uint64 {
	t.Helper()
	head, err := s.ethClient.BlockNumber(ctx)
	require.NoError(t, err)
	return head
}

func waitRivalWarningRootObservation(ctx context.Context, t *testing.T, app string, root common.Address, block uint64) {
	t.Helper()
	require.NoError(t, pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
		rows, err := readTournaments(ctx, app)
		if err != nil {
			return false, err
		}
		for _, tournament := range rows.Data {
			if tournament.Address == root && tournament.Snapshot.AsOfBlock >= block {
				return true, nil
			}
		}
		return false, nil
	}), "the node must publish the governed root observation")
}
