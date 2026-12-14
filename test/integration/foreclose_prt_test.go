// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"fmt"
	"math/big"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/cli"
	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

// ForeclosePrtSuite is the PRT-consensus counterpart to ForecloseSuite.
// Authority and PRT route foreclosed apps through structurally-different
// code paths (claimer's processForeclosedApps vs prt's handleForeclosedApp,
// each with its own drain gate), but the operator-visible outcome must be
// identical: the app keeps its health status OK, remains enabled for L1
// observation, records foreclose_block, and evmreader continues observing
// post-foreclosure activity. A regression in either service's per-consensus
// drain path would not be caught by the Authority foreclose test.
type ForeclosePrtSuite struct {
	suite.Suite
	LogChecker
	ctx       context.Context
	cancel    context.CancelFunc
	appName   string
	ethClient *ethclient.Client
}

func TestForeclosePrt(t *testing.T) {
	suite.Run(t, new(ForeclosePrtSuite))
}

func (s *ForeclosePrtSuite) SetupSuite() {
	s.ctx, s.cancel = context.WithTimeout(context.Background(), 20*time.Minute)

	endpoint := envOrDefault("CARTESI_BLOCKCHAIN_HTTP_ENDPOINT", "http://localhost:8545")
	client, err := ethclient.Dial(endpoint)
	s.Require().NoError(err, "dial ethclient")
	s.ethClient = client
}

func (s *ForeclosePrtSuite) TearDownSuite() {
	s.cancel()
	s.ethClient.Close()
}

func (s *ForeclosePrtSuite) SetupTest() {
	s.StartLogCapture()
	s.SetExpectedLogs(s.T(), ExpectedLog{
		Pattern: regexp.MustCompile(`BlockOutOfRangeError`),
		Level:   LevelError,
		Reason:  "transient EVM reader race against Anvil during rapid PRT block mining",
	})
	s.appName = ""
}

func (s *ForeclosePrtSuite) TearDownTest() {
	if s.appName != "" {
		_ = disableApplication(s.ctx, s.appName) //nolint:errcheck
	}
	s.CheckLogs(s.T())
}

// TestForeclosePrtLifecycle deploys a PRT app with the second derived
// mnemonic account as guardian, runs the normal PRT lifecycle (input,
// tournament settlement, claim accepted), then forecloses on-chain via the
// CLI. The node must record foreclose_block while keeping health status OK and
// enabled=true for L1 observation — same operator-visible contract as
// the Authority path, but routed through prt.handleForeclosedApp rather than
// claimer.processForeclosedApps.
func (s *ForeclosePrtSuite) TestForeclosePrtLifecycle() {
	r := s.Require()

	builderEnv := os.Getenv("CARTESI_DEVNET_WITHDRAWAL_OUTPUT_BUILDER_ADDRESS")
	r.NotEmpty(builderEnv,
		"CARTESI_DEVNET_WITHDRAWAL_OUTPUT_BUILDER_ADDRESS must be set (run `eval $(make env)`)")

	const guardianIndex = 1
	guardianKey, err := ethutil.MnemonicToPrivateKey(ethutil.FoundryMnemonic, guardianIndex)
	r.NoError(err, "derive guardian key")
	guardianAddr := crypto.PubkeyToAddress(guardianKey.PublicKey)
	s.T().Logf("Guardian address (mnemonic[%d]): %s", guardianIndex, guardianAddr.Hex())

	withdrawalConfigJSON := fmt.Sprintf(`{
		"guardian": "%s",
		"log2_leaves_per_account": 0,
		"log2_max_num_of_accounts": 20,
		"accounts_drive_start_index": 33554432,
		"withdrawal_output_builder": "%s"
	}`, guardianAddr.Hex(), builderEnv)
	withdrawalConfigJSON = strings.ReplaceAll(withdrawalConfigJSON, "\n", "")
	withdrawalConfigJSON = strings.ReplaceAll(withdrawalConfigJSON, "\t", "")

	dappPath := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	s.appName = uniqueAppName("foreclose-prt")

	// Phase 1 — full PRT lifecycle (input + tournament settlement + claim).
	// PreClaimHook settles epoch 0 (sealed-empty at deploy) and epoch 1
	// (carrying our input), matching the existing TestEchoPrtLifecycle.
	ethClient := s.ethClient
	runEchoLifecycleTest(s.ctx, s.T(), r, echoLifecycleConfig{
		AppName:  s.appName,
		DappPath: dappPath,
		Payload:  "hello cartesi (foreclose prt)",
		ExtraDeployArgs: []string{
			"--prt",
			"--withdrawal-config", withdrawalConfigJSON,
		},
		PreClaimHook: func(ctx context.Context, t testing.TB, r *require.Assertions, appName string) {
			finalizePrtEpoch(ctx, t, r, ethClient, appName, 0)
			finalizePrtEpoch(ctx, t, r, ethClient, appName, 1)
		},
	})
	s.T().Log("=== Pre-foreclosure PRT lifecycle complete ===")

	// Phase 2 — guardian forecloses via CLI (signer = mnemonic[1]).
	s.T().Logf("Foreclosing %s with guardian wallet (mnemonic[%d])", s.appName, guardianIndex)
	out, err := runCLIWithEnv(s.ctx,
		[]string{fmt.Sprintf("CARTESI_AUTH_MNEMONIC_ACCOUNT_INDEX=%d", guardianIndex)},
		"foreclose", s.appName, "--yes", "--json",
	)
	r.NoError(err, "guardian foreclose CLI call: %s", out)
	s.T().Logf("    foreclose tx: %s", strings.TrimSpace(out))

	// Phase 3 — wait for the foreclose marker. evmreader is consensus-
	// agnostic; the marker lands the same way regardless of Authority vs
	// PRT, but the next services that read it differ.
	const observeTimeout = 30 * time.Second
	stateCtx, stateCancel := context.WithTimeout(s.ctx, observeTimeout)
	defer stateCancel()
	r.NoError(waitForApplicationForeclosed(stateCtx, s.T(), s.appName),
		"node did not record foreclose_block after guardian foreclose() on PRT app")

	// Sanity: the PRT service's handleForeclosedApp must NOT drive the app to
	// a terminal health status. The operator-visible contract is identical to
	// the Authority path: health status OK, enabled for L1 observation, and the
	// foreclose marker surfaced in `app status`.
	status, err := readApplicationStatus(s.ctx, s.appName)
	r.NoError(err, "read app status after foreclosure")
	r.Equal("OK", firstStatusLine(status),
		"ordinary foreclosure keeps a PRT app's health OK; foreclosure is recorded in foreclose_block")
	r.Contains(status, "Enabled: true",
		"PRT app should stay enabled for L1 observation after foreclosure")
	r.NotContains(status, "DIVERGED",
		"foreclosure must not transition a PRT app to a terminal health status (DIVERGED/CORRUPTED)")
	r.Contains(status, "Foreclose block:",
		"app status must surface the recorded foreclose_block")
	r.Contains(status, "Foreclose transaction:",
		"app status must surface the recorded foreclose_transaction")

	s.T().Logf("Final app status:\n%s", status)
	s.T().Log("=== PRT foreclosure lifecycle complete ===")
}

func (s *ForeclosePrtSuite) TestForeclosePrtWithoutInputs() {
	r := s.Require()

	const guardianIndex = 1
	withdrawalConfigJSON, _ := withdrawalConfigForGuardian(s.T(), guardianIndex)

	dappPath := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	s.appName = uniqueAppName("foreclose-prt-no-input")

	_, err := deployApplication(s.ctx, s.appName, dappPath,
		"--salt", uniqueSalt(),
		"--prt",
		"--withdrawal-config", withdrawalConfigJSON,
	)
	r.NoError(err, "deploy PRT app")

	r.NoError(guardianForeclose(s.ctx, s.appName, guardianIndex),
		"guardian should be able to foreclose a PRT app with no user inputs")

	forecloseCtx, forecloseCancel := context.WithTimeout(s.ctx, 30*time.Second)
	r.NoError(waitForApplicationForeclosed(forecloseCtx, s.T(), s.appName),
		"node did not record PRT foreclosure")
	forecloseCancel()

	status, err := readApplicationStatus(s.ctx, s.appName)
	r.NoError(err, "read app status")
	r.Equal("OK", firstStatusLine(status),
		"ordinary no-input PRT foreclosure keeps health OK; foreclosure is recorded in foreclose_block")
	r.Contains(status, "Enabled: true",
		"foreclosed PRT app remains enabled for post-foreclosure L1 observation")
}

func (s *ForeclosePrtSuite) TestForeclosePrtBeforeTournamentSettlementStopsParticipation() {
	r := s.Require()

	const guardianIndex = 1
	withdrawalConfigJSON, _ := withdrawalConfigForGuardian(s.T(), guardianIndex)

	dappPath := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	s.appName = uniqueAppName("foreclose-prt-mid-tournament")

	appAddr, err := deployApplication(s.ctx, s.appName, dappPath,
		"--salt", uniqueSalt(),
		"--prt",
		"--withdrawal-config", withdrawalConfigJSON,
	)
	r.NoError(err, "deploy PRT app")
	r.NoError(anvilSetBalance(s.ctx, appAddr, oneEtherWei),
		"fund application contract")

	inputIndex, _, err := sendInput(s.ctx, s.appName, "foreclose PRT before settlement")
	r.NoError(err, "send input")
	r.Equal(uint64(0), inputIndex)

	processCtx, processCancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
	input, err := waitForInputProcessed(processCtx, s.T(), s.appName, inputIndex)
	processCancel()
	r.NoError(err, "wait for input processing")
	r.Equal(model.InputCompletionStatus_Accepted, input.Status)

	// PRT starts with an empty epoch 0. Settle it so the service can create
	// the root tournament for the input-carrying epoch, then foreclose before
	// that tournament reaches a winner.
	if input.EpochIndex > 0 {
		finalizePrtEpoch(s.ctx, s.T(), r, s.ethClient, s.appName, 0)
	}
	tournament := waitForTournamentAndCommitment(s.ctx, s.T(), r, s.appName, input.EpochIndex)

	r.NoError(guardianForeclose(s.ctx, s.appName, guardianIndex),
		"guardian foreclose while PRT tournament is unresolved")

	forecloseCtx, forecloseCancel := context.WithTimeout(s.ctx, 30*time.Second)
	r.NoError(waitForApplicationForeclosed(forecloseCtx, s.T(), s.appName),
		"node did not record PRT foreclosure")
	forecloseCancel()

	blocksMined, err := mineForTournamentTimeout(s.ctx, s.ethClient, tournament.Address)
	r.NoError(err, "mine past unresolved tournament timeout")
	s.T().Logf("    mined %d blocks after foreclosure; PRT service must not settle", blocksMined)

	// With no active match, the mined clock boundary makes this root terminal.
	// The node can now compare its final state and close locally without accepting
	// on chain. This does not test an indefinite wait on an unresolved active match.
	claimCtx, claimCancel := context.WithTimeout(s.ctx, claimAcceptedTimeout)
	_, err = waitForEpochForeclosed(claimCtx, s.T(), s.appName, input.EpochIndex)
	claimCancel()
	r.NoError(err, "foreclosed PRT epoch must record foreclosure")

	status, err := readApplicationStatus(s.ctx, s.appName)
	r.NoError(err, "read app status")
	r.Equal("OK", firstStatusLine(status),
		"ordinary mid-tournament PRT foreclosure keeps health OK; foreclosure is recorded in foreclose_block")
}

func (s *ForeclosePrtSuite) TestForeclosePrtLiveMatchReportsItsEndingWindow() {
	t, r := s.T(), s.Require()
	const guardianIndex = 1
	const epochIndex = 0
	guardian, _ := withdrawalConfigForGuardian(t, guardianIndex)
	s.appName = uniqueAppName("foreclose-prt-live-match")
	address, consensus, err := deployApplicationWithConsensus(s.ctx, s.appName,
		envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp"),
		"--salt", uniqueSalt(), "--prt", "--withdrawal-config", guardian)
	r.NoError(err)
	tournament := waitForTournamentAndCommitment(s.ctx, t, r, s.appName, epochIndex)
	// The rival must join after the node's exact join, which the PRT observer
	// records as the join locator.
	epoch, err := waitForEpoch(s.ctx, t, s.appName, epochIndex, func(e *model.Epoch) bool { return e.SubmittedAtBlock != nil })
	r.NoError(err)
	r.Equal(&tournament.Address, epoch.TournamentAddress)
	rival := transactorForMnemonicIndex(s.ctx, t, s.ethClient, passiveActorOneIndex)
	r.NoError(anvilSetBalance(s.ctx, rival.From.Hex(), "0x3635c9adc5dea00000"), "fund the rival bond")
	root, _ := joinForeclosureEvidence(s.ctx, t, s.ethClient, rival, epoch, false)
	created, err := root.GetMatchCreatedCount(&bind.CallOpts{Context: s.ctx})
	r.NoError(err)
	r.Equal(int64(1), created.Int64(), "the root must hold a real match at foreclosure")
	r.NoError(guardianForeclose(s.ctx, s.appName, guardianIndex))

	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()
	r.NoError(waitForApplicationForeclosed(ctx, t, s.appName))
	requirePrtProtectionLogs(ctx, t, &s.LogChecker, ExpectedLog{
		Pattern: regexp.MustCompile(`(?i)Any address can send the call.*partial gas refund from its bond balance.*` +
			`condition=prt_foreclosed_live_match application=` + regexp.QuoteMeta(common.HexToAddress(address).Hex()) +
			` .*tournament=` + regexp.QuoteMeta(tournament.Address.Hex()) + ` .*ending_call=wait `),
		Level: LevelWarn, Required: true,
		Reason: "the live bisection has no ending call before its responder deadline",
	})
	s.requireTimeoutClaimAfterForeclosure(root, epoch, common.HexToAddress(address), common.HexToAddress(consensus))
}

// Values of the ITournament enums MatchDeletionReason, WinnerCommitment and
// TournamentStanding.
const (
	matchDeletedByTimeout   = 1 // TIMEOUT
	matchWonByCommitmentOne = 1 // ONE
	tournamentRootWinner    = 2 // ROOT_WINNER
)

// requireTimeoutClaimAfterForeclosure continues the live root match of a
// foreclosed application. No result can be accepted after a foreclosure, but
// the node still defends its joined commitment for its bond. The rival never
// answers, so when the rival's clock runs out the node must claim the match by
// timeout from its PRT signer. Its commitment then wins the root, and the node
// recovers its bond. The contracts refuse a stage and an accept after a
// foreclosure, so the node must not send or try them.
func (s *ForeclosePrtSuite) requireTimeoutClaimAfterForeclosure(
	root *itournament.ITournament, epoch *model.Epoch, application, consensus common.Address,
) {
	t, r := s.T(), s.Require()
	ctx, cancel := context.WithTimeout(s.ctx, claimAcceptedTimeout)
	defer cancel()
	opts := &bind.CallOpts{Context: ctx}
	rootAddress, local := *epoch.TournamentAddress, *epoch.Commitment
	signerIndex, err := strconv.ParseUint(envOrDefault("CARTESI_PRT_AUTH_MNEMONIC_ACCOUNT_INDEX", "6"), 10, 32)
	r.NoError(err)
	signer := transactorForMnemonicIndex(ctx, t, s.ethClient, uint32(signerIndex)).From
	own, err := root.CommitmentStanding(opts, local)
	r.NoError(err)
	r.Equal(signer, own.Claimer, "the PRT signer of the node joined its commitment")

	// The node joined first, so its commitment is side one of the match.
	descriptor, err := root.TournamentDescriptor(opts)
	r.NoError(err)
	created, err := root.FilterMatchCreated(&bind.FilterOpts{Context: ctx, Start: descriptor.StartInstant},
		nil, [][32]byte{local}, nil)
	r.NoError(err)
	defer created.Close()
	r.True(created.Next(), "the match must have the node's commitment as side one")
	match := created.Event

	// The node answers the new match first. Its move starts the rival's clock.
	var rival itournament.ITournamentCommitmentStandingView
	r.NoError(pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
		var readErr error
		rival, readErr = root.CommitmentStanding(opts, match.Two)
		return readErr == nil && rival.ClockRunning, readErr
	}), "the node must answer the match")
	own, err = root.CommitmentStanding(opts, local)
	r.NoError(err)
	r.False(own.ClockRunning, "only the clock of the rival runs")

	// The deadline is the first block at which the rival's clock is out. From
	// the expiry block on, the paused clock of the node is also out, and the
	// match can no longer be won.
	expiry := rival.ClockDeadline + own.ClockAllowance
	r.NoError(mineToBlock(ctx, s.ethClient, rival.ClockDeadline))
	var deleted *itournament.ITournamentMatchDeleted
	r.NoError(pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
		head, err := s.ethClient.BlockNumber(ctx)
		if err != nil {
			return false, err
		}
		events, err := root.FilterMatchDeleted(&bind.FilterOpts{Context: ctx, Start: match.Raw.BlockNumber, End: &head},
			[][32]byte{match.MatchIdHash}, nil, nil)
		if err != nil {
			return false, err
		}
		defer events.Close()
		if events.Next() {
			deleted = events.Event
			return true, nil
		}
		if head >= expiry {
			return false, fmt.Errorf("no timeout claim through block %d; the match expired at block %d", head, expiry)
		}
		return false, events.Error()
	}), "the node must claim the match after the rival's deadline %d", rival.ClockDeadline)
	r.Equal(local, common.Hash(deleted.One))
	r.Equal(match.Two, deleted.Two)
	r.Equal(uint8(matchDeletedByTimeout), deleted.Reason)
	r.Equal(uint8(matchWonByCommitmentOne), deleted.WinnerCommitment, "the node's commitment wins the match")
	rootABI, err := itournament.ITournamentMetaData.GetAbi()
	r.NoError(err)
	claim := s.requireSentBy(ctx, deleted.Raw.TxHash, signer, rootAddress)
	r.True(bytes.HasPrefix(claim.Data(), rootABI.Methods["winMatchByTimeout"].ID), "the node claims the match by timeout")

	// A root finishes when it is closed and has no match.
	_, err = mineForTournamentTimeout(ctx, s.ethClient, rootAddress)
	r.NoError(err)
	standing, err := root.TournamentStanding(opts)
	r.NoError(err)
	r.Equal(uint8(tournamentRootWinner), standing.Standing, "the root is finished")
	r.True(standing.HasCandidate)
	r.Equal(local, common.Hash(standing.Candidate), "the node's commitment wins the root")
	r.Equal(*epoch.MachineHash, common.Hash(standing.FinalState))
	waitForRootBondRecovered(ctx, t, r, s.ethClient, rootAddress)
	head, err := s.ethClient.BlockNumber(ctx)
	r.NoError(err)
	recovered, err := root.FilterBondRecovered(&bind.FilterOpts{Context: ctx, Start: deleted.Raw.BlockNumber, End: &head},
		[][32]byte{local}, []common.Address{signer})
	r.NoError(err)
	defer recovered.Close()
	r.True(recovered.Next(), "the bond of the node's commitment goes to its PRT signer")
	s.requireSentBy(ctx, recovered.Event.Raw.TxHash, signer, rootAddress)

	// A stage needs a finished root, and the root finished no earlier than the
	// block that deleted its match. In one pass the node plans a stage before a
	// bond recovery, and a bond recovery also waits until the node stores the
	// winner. Thus a stage try comes before the bond recovery, where these
	// scans end. The contracts refuse a stage and an accept after a
	// foreclosure, so a try shows only in the node log: as a publication, a
	// refused publication or a refused consensus action.
	for height := deleted.Raw.BlockNumber; height <= head; height++ {
		block, err := s.ethClient.BlockByNumber(ctx, new(big.Int).SetUint64(height))
		r.NoError(err)
		for _, tx := range block.Transactions() {
			if tx.To() != nil && *tx.To() == consensus {
				sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
				r.NoError(err)
				r.NotEqual(signer, sender, "the node sent %s to the consensus at block %d", tx.Hash(), height)
			}
		}
	}
	attempt := regexp.MustCompile(`(?i)(Transaction publication|could not publish|cannot publish consensus action)\b.* address=` +
		regexp.QuoteMeta(application.Hex()) + ` .*action="(cancel obsolete )?(stage|accept) tournament result"`)
	_, attempts, err := readNodeLogMatches(s.logStart, time.Now(),
		[]ExpectedLog{{Pattern: attempt, Level: LevelInfo}, {Pattern: attempt, Level: LevelWarn}})
	r.NoError(err, "read the node log")
	r.Equal([]int{0, 0}, attempts, "the node must not try a stage or an accept after the foreclosure")
}

// requireSentBy returns the mined transaction with this hash and requires that
// sender sent it to target.
func (s *ForeclosePrtSuite) requireSentBy(ctx context.Context, hash common.Hash, sender, target common.Address) *types.Transaction {
	r := s.Require()
	tx, pending, err := s.ethClient.TransactionByHash(ctx, hash)
	r.NoError(err)
	r.False(pending)
	r.Equal(&target, tx.To())
	from, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
	r.NoError(err)
	r.Equal(sender, from, "transaction %s", hash)
	return tx
}

// mineToBlock mines blocks until the head is at least target.
func mineToBlock(ctx context.Context, client *ethclient.Client, target uint64) error {
	head, err := client.BlockNumber(ctx)
	if err != nil || head >= target {
		return err
	}
	if target-head > maxBlocksToMine {
		return fmt.Errorf("block %d needs %d blocks, more than the cap %d", target, target-head, maxBlocksToMine)
	}
	return anvilMine(ctx, int(target-head)) //nolint:gosec // Bounded by maxBlocksToMine above.
}

func (s *ForeclosePrtSuite) TestForeclosePrtOutputExecutionAfterForeclosureIsRecorded() {
	r := s.Require()

	const guardianIndex = 1
	withdrawalConfigJSON, _ := withdrawalConfigForGuardian(s.T(), guardianIndex)

	dappPath := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	s.appName = uniqueAppName("foreclose-prt-output")

	appAddr, err := deployApplication(s.ctx, s.appName, dappPath,
		"--salt", uniqueSalt(),
		"--prt",
		"--withdrawal-config", withdrawalConfigJSON,
	)
	r.NoError(err, "deploy PRT app")
	r.NoError(anvilSetBalance(s.ctx, appAddr, oneEtherWei),
		"fund application contract")

	inputIndex, _, _ := sendInputThroughRelay(
		s.ctx, s.T(), common.HexToAddress(appAddr), "foreclose PRT output execution")
	r.Equal(uint64(0), inputIndex)

	processCtx, processCancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
	input, err := waitForInputProcessed(processCtx, s.T(), s.appName, inputIndex)
	processCancel()
	r.NoError(err, "wait for PRT input")
	r.Equal(model.InputCompletionStatus_Accepted, input.Status)

	outputsResp, err := readOutputs(s.ctx, s.appName)
	r.NoError(err, "read outputs")
	r.Len(outputsResp.Data, echoOutputsPerInput)
	voucherIdx := firstVoucherOutputIndex(s.T(), outputsResp.Data)

	for epochIndex := uint64(0); epochIndex <= input.EpochIndex; epochIndex++ {
		finalizePrtEpoch(s.ctx, s.T(), r, s.ethClient, s.appName, epochIndex)
	}

	claimCtx, claimCancel := context.WithTimeout(s.ctx, claimAcceptedTimeout)
	_, err = waitForEpochStatus(claimCtx, s.T(), s.appName, input.EpochIndex, model.EpochStatus_ClaimAccepted)
	claimCancel()
	r.NoError(err, "PRT input epoch should reach CLAIM_ACCEPTED")

	r.NoError(guardianForeclose(s.ctx, s.appName, guardianIndex), "guardian foreclose")
	forecloseCtx, forecloseCancel := context.WithTimeout(s.ctx, 30*time.Second)
	r.NoError(waitForApplicationForeclosed(forecloseCtx, s.T(), s.appName),
		"node did not record PRT foreclosure")
	forecloseCancel()

	txHash, err := executeOutput(s.ctx, s.appName, voucherIdx)
	r.NoError(err, "execute accepted PRT voucher after foreclosure")
	r.NotEmpty(txHash)

	execCtx, execCancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
	err = waitForExecutionRecorded(execCtx, s.T(), s.appName, voucherIdx)
	execCancel()
	r.NoError(err, "wait for post-foreclosure PRT output execution in DB")
}

func (s *ForeclosePrtSuite) TestForeclosePrtReregisterReplay() {
	r := s.Require()

	const guardianIndex = 1
	withdrawalConfigJSON, _ := withdrawalConfigForGuardian(s.T(), guardianIndex)

	dappPath := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	appAName := uniqueAppName("foreclose-prt-replay-a")
	s.appName = appAName

	appAddr, err := deployApplication(s.ctx, appAName, dappPath,
		"--salt", uniqueSalt(),
		"--prt",
		"--withdrawal-config", withdrawalConfigJSON,
	)
	r.NoError(err, "deploy PRT app A")
	r.NoError(anvilSetBalance(s.ctx, appAddr, oneEtherWei),
		"fund application contract")

	inputIndex, _, err := sendInput(s.ctx, appAName, "foreclose PRT replay")
	r.NoError(err, "send input")
	r.Equal(uint64(0), inputIndex)

	processCtx, processCancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
	inputA, err := waitForInputProcessed(processCtx, s.T(), appAName, inputIndex)
	processCancel()
	r.NoError(err, "wait for A input")
	r.Equal(model.InputCompletionStatus_Accepted, inputA.Status)

	for epochIndex := uint64(0); epochIndex <= inputA.EpochIndex; epochIndex++ {
		finalizePrtEpoch(s.ctx, s.T(), r, s.ethClient, appAName, epochIndex)
	}

	claimCtx, claimCancel := context.WithTimeout(s.ctx, claimAcceptedTimeout)
	_, err = waitForEpochStatus(claimCtx, s.T(), appAName, inputA.EpochIndex, model.EpochStatus_ClaimAccepted)
	claimCancel()
	r.NoError(err, "A input epoch should reach CLAIM_ACCEPTED")

	r.NoError(guardianForeclose(s.ctx, appAName, guardianIndex), "guardian foreclose A")
	forecloseCtx, forecloseCancel := context.WithTimeout(s.ctx, 30*time.Second)
	r.NoError(waitForApplicationForeclosed(forecloseCtx, s.T(), appAName),
		"A did not record PRT foreclosure")
	forecloseCancel()

	// Removal confirms foreclosure at the configured policy. Latest mode must
	// not pay a separate finalized wait before checking the running-root risks.
	dsn, err := config.GetDatabaseConnection()
	r.NoError(err, "get database connection for A foreclosure")
	repo, err := cli.OpenRepository(s.ctx, dsn)
	r.NoError(err, "open repository for A foreclosure")
	app, err := repo.GetApplication(s.ctx, appAName)
	repo.Close()
	r.NoError(err, "read A foreclosure block")
	r.NotNil(app)
	r.NotZero(app.ForecloseBlock)
	policy, err := config.GetBlockchainDefaultBlock()
	r.NoError(err)
	confirmedCtx, confirmedCancel := context.WithTimeout(s.ctx, claimAcceptedTimeout)
	err = pollUntil(confirmedCtx, time.Second, func() (bool, error) {
		return confirmedBlockAtLeast(confirmedCtx, s.ethClient.HeaderByNumber, policy, app.ForecloseBlock)
	})
	confirmedCancel()
	r.NoError(err, "A foreclosure must be confirmed at the selected policy before acknowledging only running-root risks")

	r.NoError(disableApplication(s.ctx, appAName), "disable A before remove")
	// Acceptance seals the next root, which the node can join before foreclosure.
	// Foreclosure waives D1, but removal still abandons that running root's D2
	// protection. Acknowledge only that expected risk in this replay fixture.
	removalOutput, err := runCLI(s.ctx, "app", "remove", appAName, "--yes", "--allow-abandonment")
	r.NoError(err, "remove A after acknowledging its running root; guard output:\n%s", removalOutput)
	r.NotRegexp(`(?m)^(D1|S|U)(\s|$)`, removalOutput,
		"the acknowledgment must not hide join, status or unknown-chain risks")
	s.T().Logf("A removal output:\n%s", removalOutput)
	s.appName = ""

	s.appName = uniqueAppName("foreclose-prt-replay-b")
	r.NoError(registerPrtApplication(s.ctx, s.appName, appAddr, dappPath),
		"register PRT app B at %s", appAddr)

	processCtx, processCancel = context.WithTimeout(s.ctx, inputProcessingTimeout)
	inputB, err := waitForInputProcessed(processCtx, s.T(), s.appName, inputIndex)
	processCancel()
	r.NoError(err, "B should replay input")
	r.Equal(model.InputCompletionStatus_Accepted, inputB.Status)

	forecloseCtx, forecloseCancel = context.WithTimeout(s.ctx, 30*time.Second)
	r.NoError(waitForApplicationForeclosed(forecloseCtx, s.T(), s.appName),
		"B did not record already-existing PRT foreclosure")
	forecloseCancel()

	// A replayed, already-foreclosed app rebuilds its local epoch and commitment
	// state, then reconciles read-only against the chain: because A settled this
	// epoch on-chain before foreclosure, B observes the seal and reaches the same
	// CLAIM_ACCEPTED state a real-time node did — without sending any Settle
	// transaction or otherwise participating in DaveConsensus.
	claimCtx, claimCancel = context.WithTimeout(s.ctx, claimAcceptedTimeout)
	_, err = waitForEpochStatus(claimCtx, s.T(), s.appName, inputA.EpochIndex, model.EpochStatus_ClaimAccepted)
	claimCancel()
	r.NoError(err, "replayed foreclosed app B should reconcile the pre-foreclosure epoch to CLAIM_ACCEPTED")

	status, err := readApplicationStatus(s.ctx, s.appName)
	r.NoError(err, "read B status")
	r.Equal("OK", firstStatusLine(status))
	r.Contains(status, "Enabled: true")
}

func registerPrtApplication(ctx context.Context, appName, appAddress, templatePath string) error {
	_, err := runCLI(ctx, "app", "register",
		"-n", appName,
		"-a", appAddress,
		"-t", templatePath,
		"--prt",
	)
	return err
}
