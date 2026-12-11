// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

const stopEpochFalseResultStagingPeriod = 10

// A reader node computes the stop epoch of a halted machine and sends no
// transaction. An external account joins the stop epoch root with the
// commitment of the empty epoch zero. Its final state is the template state,
// which the contract can stage. With no other join, that false result wins
// the root. The external account then stages and accepts it, and the
// guardian does not foreclose. The node must report the different result
// before the accept, and the accepted false result with its block after it.
func (s *ForeclosePrtSuite) TestForeclosePrtStopEpochReportsFalseResultBeforeAndAfterAcceptance() {
	if !isNodeSelfManaged() {
		s.T().Skip("the reader node requires a test-managed node")
	}
	t, r := s.T(), s.Require()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	policy, err := config.GetBlockchainDefaultBlock()
	r.NoError(err)
	startReaderNodeWithPolicy(ctx, t, policy)
	t.Logf("Reader observation policy: %s", policy)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
		defer cleanupCancel()
		r.NoError(anvilRPC(cleanupCtx, "evm_setAutomine", true))
		r.NoError(anvilRPC(cleanupCtx, "evm_setIntervalMining", 1))
	})
	// The chain advances only with the transactions and the blocks of this test.
	setAnvilIntervalMining(ctx, t, 0)
	setAnvilAutomine(ctx, t, true)

	dsn, err := config.GetDatabaseConnection()
	r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	r.NoError(err)
	defer repo.Close()

	name := uniqueAppName("stop-epoch-false-result")
	s.appName = name
	dapp := envOrDefault("CARTESI_TEST_HALT_DAPP_PATH", "applications/halt-loop-dapp")
	_, err = deployApplication(ctx, name, dapp, prtFlag, "--salt", uniqueSalt(),
		claimStagingPeriodFlag, fmt.Sprint(stopEpochFalseResultStagingPeriod))
	r.NoError(err)
	_, err = advanceFixtureFinality(ctx, s.ethClient, policy)
	r.NoError(err)
	app, err := repo.GetApplication(ctx, name)
	r.NoError(err)
	r.NotNil(app)
	r.Equal(model.ApplicationStatus_OK, app.Status)
	consensus, err := idaveconsensus.NewIDaveConsensus(app.IConsensusAddress, s.ethClient)
	r.NoError(err)

	// The external account joins the empty epoch while the guest is healthy.
	_, err = waitForEpochStatus(ctx, t, name, 0, model.EpochStatus_ClaimComputed)
	r.NoError(err)
	empty, err := repo.GetEpoch(ctx, name, 0)
	r.NoError(err)
	r.NotNil(empty)
	r.Equal(empty.InputIndexLowerBound, empty.InputIndexUpperBound)
	r.NotNil(empty.TxBufferDataBlock)
	s.requireComputedEpochHasNoBacklogWarning(ctx, app, empty, policy)
	actor := transactorForMnemonicIndex(ctx, t, s.ethClient, passiveActorOneIndex)
	r.NoError(anvilSetBalance(ctx, actor.From.Hex(), "0x3635c9adc5dea00000"))
	joinForeclosureEvidence(ctx, t, s.ethClient, actor, empty, true)
	s.requireHealthyEpochHasNoSealWarning(ctx, app, empty, consensus)

	// The guest accepts one input and halts in the next one.
	var stopState common.Hash
	for index, status := range []model.InputCompletionStatus{
		model.InputCompletionStatus_Accepted, model.InputCompletionStatus_MachineHalted,
	} {
		inputIndex, block, err := sendInput(ctx, name, fmt.Sprintf("stop-epoch-%d", index))
		r.NoError(err)
		r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, block))
		input, err := waitForInputProcessed(ctx, t, name, inputIndex)
		r.NoError(err)
		r.Equal(uint64(index), input.Index)
		r.Equal(uint64(1), input.EpochIndex)
		r.Equal(status, input.Status)
		r.NotNil(input.MachineHash)
		stopState = *input.MachineHash // The last input is the stop input.
	}

	// The external account accepts epoch zero and seals the stop epoch.
	_, err = mineForTournamentTimeout(ctx, s.ethClient, *empty.TournamentAddress)
	r.NoError(err)
	sealedAt := acceptForeclosureEvidencePrefix(ctx, t, s.ethClient, consensus, actor, empty, app.IApplicationAddress, false)
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, sealedAt))

	_, err = waitForEpochStatus(ctx, t, name, 1, model.EpochStatus_ClaimComputed)
	r.NoError(err)
	target, err := repo.GetEpoch(ctx, name, 1)
	r.NoError(err)
	r.NotNil(target)
	r.Equal(sealedAt, target.LastBlock, "the accept of epoch zero seals the stop epoch")
	r.True(target.MachineStopped)
	r.NotNil(target.TournamentAddress)
	r.NotNil(target.TxBufferDataBlock)
	r.Equal(&stopState, target.MachineHash, "the local result of the stop epoch is the state after the stop input")
	s.requireComputedEpochHasNoBacklogWarning(ctx, app, target, policy)

	// The rival commitment has the template state as its final leaf. The root
	// checks only that the final state is in the commitment.
	rival := *empty
	rival.TournamentAddress = target.TournamentAddress
	root, falseState := joinForeclosureEvidence(ctx, t, s.ethClient, actor, &rival, true)
	r.Equal(*empty.MachineHash, falseState)
	r.NotEqual(stopState, falseState)

	alerts := newStopEpochAlerts(app, target, falseState)
	s.SetExpectedLogs(t, append([]ExpectedLog{alerts.winner, anvilBlockOutOfRangeAllowlist},
		stopEpochOtherErrors(app, target, falseState)...)...)

	_, err = mineForTournamentTimeout(ctx, s.ethClient, *target.TournamentAddress)
	r.NoError(err)
	head, err := s.ethClient.BlockNumber(ctx)
	r.NoError(err)
	standing, err := root.TournamentStanding(&bind.CallOpts{Context: ctx, BlockNumber: new(big.Int).SetUint64(head)})
	r.NoError(err)
	r.Equal(uint8(2), standing.Standing, "ITournament.Standing.ROOT_WINNER")
	r.Equal(*empty.Commitment, common.Hash(standing.Candidate))
	r.Equal(falseState, common.Hash(standing.FinalState))
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, standing.FinishedAt))

	// The root winner alone is a different result. No stage and no accept exist yet.
	s.waitForStopEpochAlert(ctx, alerts.winner, "the different root winner")
	r.NoError(waitForApplicationStatus(ctx, t, name, model.ApplicationStatus_Diverged.String()))
	s.requireNoStopEpochAlert(alerts.anyAccepted, "a root winner is not an accept")

	stage := s.stageStopEpochResult(ctx, consensus, actor, empty, target)
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, stage.BlockNumber.Uint64()))
	staged := alerts.stagedAt(stage.BlockNumber.Uint64(), *empty.TxBufferDataBlock, stopEpochFalseResultStagingPeriod)
	// The staged line also matches the winner pattern. The first match counts.
	s.SetExpectedLogs(t, append([]ExpectedLog{staged}, s.expectedLogs...)...)
	s.waitForStopEpochAlert(ctx, staged, "the different staged result")
	s.requireNoStopEpochAlert(alerts.anyAccepted, "a stage is not an accept")

	r.NoError(anvilMine(ctx, stopEpochFalseResultStagingPeriod))
	// The contract confirms the first accept block that the staged alert gives.
	firstAccept := stage.BlockNumber.Uint64() + stopEpochFalseResultStagingPeriod
	for block, over := range map[uint64]bool{firstAccept - 1: false, firstAccept: true} {
		ready, readErr := consensus.CanAcceptStagedTournamentResult(
			&bind.CallOpts{Context: ctx, BlockNumber: new(big.Int).SetUint64(block)})
		r.NoError(readErr)
		r.Equal(over, ready.IsClaimStagingPeriodOver, "staging period over at block %d", block)
	}
	tx, err := consensus.AcceptStagedTournamentResult(actor, new(big.Int).SetUint64(target.Index))
	r.NoError(err)
	accept := waitReceipt(ctx, t, s.ethClient, tx)
	r.Equal(types.ReceiptStatusSuccessful, accept.Status)
	next := requireSealInReceipt(t, consensus, accept, target.Index+1)
	r.Equal(falseState, common.Hash(next.InitialMachineStateHash), "the contract accepted the false final state")
	r.Equal(*empty.TxBufferDataBlock, common.Hash(next.OutputsMerkleRoot))
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, accept.BlockNumber.Uint64()))

	accepted := alerts.acceptedAt(common.Hash(next.OutputsMerkleRoot), accept.BlockNumber.Uint64(), accept.TxHash)
	s.SetExpectedLogs(t, append([]ExpectedLog{accepted}, s.expectedLogs...)...)
	s.waitForStopEpochAlert(ctx, accepted, "the accepted false result")

	status, err := readApplicationStatus(ctx, name)
	r.NoError(err)
	r.Equal(model.ApplicationStatus_Diverged.String(), firstStatusLine(status))
	sealed, err := consensus.GetCurrentSealedEpoch(&bind.CallOpts{Context: ctx})
	r.NoError(err)
	r.Equal(target.Index+1, sealed.EpochNumber.Uint64(), "the false result moved the application past the stop epoch")
}

func (s *ForeclosePrtSuite) requireHealthyEpochHasNoSealWarning(
	ctx context.Context, app *model.Application, epoch *model.Epoch, consensus *idaveconsensus.IDaveConsensus,
) {
	t, r := s.T(), s.Require()
	t.Helper()
	// Automine includes the join in the latest block. The reader node sends
	// no transactions and interval mining is off.
	join, err := s.ethClient.HeaderByNumber(ctx, nil)
	r.NoError(err)
	opts := &bind.CallOpts{Context: ctx, BlockHash: join.Hash()}
	factoryAddress, err := consensus.GetTournamentFactory(opts)
	r.NoError(err)
	factory, err := imultileveltournamentfactory.NewIMultiLevelTournamentFactory(factoryAddress, s.ethClient)
	r.NoError(err)
	profile, err := factory.TournamentParameters(opts, 0)
	r.NoError(err)
	r.GreaterOrEqual(join.Number.Uint64(), epoch.LastBlock)
	r.LessOrEqual(join.Number.Uint64()-epoch.LastBlock, profile.ResponseBudget,
		"the healthy epoch must join within the response budget after the seal")

	identity := fmt.Sprintf("application=%s address=%s epoch_index=%d root_tournament=%s ",
		app.Name, app.IApplicationAddress.Hex(), epoch.Index, epoch.TournamentAddress.Hex())
	_, warnings, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{{
		Pattern: regexp.MustCompile(`(?i)` + regexp.QuoteMeta(identity) + `.*\bvalidation_pending=true\b`),
		Level:   LevelWarn,
	}})
	r.NoError(err, "read the node log from the seal through the join")
	r.Equal([]int{0}, warnings, "the healthy epoch within its response budget must emit no seal backlog warning")
}

func (s *ForeclosePrtSuite) requireComputedEpochHasNoBacklogWarning(
	ctx context.Context, app *model.Application, epoch *model.Epoch, policy model.DefaultBlock,
) {
	t, r := s.T(), s.Require()
	t.Helper()
	r.Equal(model.EpochStatus_ClaimComputed, epoch.Status)
	r.True(epoch.HasCompleteStateProof())
	r.Nil(epoch.SubmittedAtBlock, "exercise the observer before any local join")
	r.NotNil(epoch.TournamentAddress)

	// The observer checks protection before it stores a tournament interval.
	// Advance the policy view after the result is stored to guarantee a pass with it.
	before, err := advanceFixtureFinality(ctx, s.ethClient, policy)
	r.NoError(err)
	block := before + 1
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, block))
	observed, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	r.NoError(pollUntil(observed, 250*time.Millisecond, func() (bool, error) {
		tournaments, err := readTournaments(observed, app.Name)
		if err != nil {
			return false, err
		}
		root := findRootTournament(tournaments.Data, epoch.Index)
		return root != nil && root.Address == *epoch.TournamentAddress && root.Snapshot.AsOfBlock >= block, nil
	}), "the PRT observer must process a fresh interval for epoch %d", epoch.Index)

	identity := fmt.Sprintf("application=%s address=%s epoch_index=%d root_tournament=%s epoch_status=CLAIM_COMPUTED",
		app.Name, app.IApplicationAddress.Hex(), epoch.Index, epoch.TournamentAddress.Hex())
	_, warnings, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{{
		Pattern: regexp.MustCompile(`(?i)` + regexp.QuoteMeta(identity) + ` .*\bvalidation_pending=true\b`),
		Level:   LevelWarn,
	}})
	r.NoError(err, "read the node log")
	r.Equal([]int{0}, warnings, "a complete result must not emit a validation backlog warning")
}

// stopEpochAlerts builds the patterns of the two stop epoch alerts of one
// epoch. Each pattern names the application, the epoch, its root, the local
// stop state and the false final state.
type stopEpochAlerts struct {
	differs     string
	accepted    string
	local       *model.Epoch
	other       common.Hash
	winner      ExpectedLog
	anyAccepted ExpectedLog
}

func stopEpochAlertIdentity(condition string, app *model.Application, epoch *model.Epoch) string {
	return regexp.QuoteMeta(fmt.Sprintf("condition=%s application=%s address=%s epoch_index=%d root_tournament=%s",
		condition, app.Name, strings.ToLower(app.IApplicationAddress.Hex()), epoch.Index,
		strings.ToLower(epoch.TournamentAddress.Hex())))
}

func newStopEpochAlerts(app *model.Application, local *model.Epoch, other common.Hash) stopEpochAlerts {
	a := stopEpochAlerts{
		differs:  stopEpochAlertIdentity("stop_epoch_result_differs", app, local),
		accepted: stopEpochAlertIdentity("stop_epoch_false_result_accepted", app, local),
		local:    local, other: other,
	}
	a.winner = ExpectedLog{
		Pattern: regexp.MustCompile(a.differs + ` .*` + regexp.QuoteMeta("local_final_state="+local.MachineHash.Hex()) +
			` .*` + regexp.QuoteMeta("winner_final_state="+other.Hex()) + ` `),
		Level: LevelError, Required: true,
		Reason: "the root winner of the stop epoch has a final state that differs from the local stop state",
	}
	// Any accepted alert for this epoch. Only the test reads it, before the accept exists.
	a.anyAccepted = ExpectedLog{Pattern: regexp.MustCompile(a.accepted), Level: LevelError}
	return a
}

func (a stopEpochAlerts) stagedAt(block uint64, outputs common.Hash, period uint64) ExpectedLog {
	return ExpectedLog{
		Pattern: regexp.MustCompile(a.differs + ` .*` + regexp.QuoteMeta("local_final_state="+a.local.MachineHash.Hex()) +
			` .*` + regexp.QuoteMeta("winner_final_state="+a.other.Hex()) + ` .*` +
			regexp.QuoteMeta(fmt.Sprintf("staged_at_block=%d staged_outputs_root=%s acceptance_from_contract_block=%d ",
				block, outputs.Hex(), block+period))),
		Level: LevelError, Required: true,
		Reason: "the staged result of the stop epoch differs from the local stop state; the line gives the stage block",
	}
}

func (a stopEpochAlerts) acceptedAt(outputs common.Hash, block uint64, tx common.Hash) ExpectedLog {
	result := fmt.Sprintf("local_final_state=%s accepted_final_state=%s local_declared_outputs_root=%s accepted_outputs_root=%s ",
		a.local.MachineHash.Hex(), a.other.Hex(), a.local.TxBufferDataBlock.Hex(), outputs.Hex())
	return ExpectedLog{
		Pattern: regexp.MustCompile(a.accepted + ` ` + regexp.QuoteMeta(result) +
			`.*` + regexp.QuoteMeta(fmt.Sprintf("acceptance_block=%d ", block)) + `.*` + regexp.QuoteMeta("acceptance_tx="+tx.Hex())),
		Level: LevelError, Required: true,
		Reason: "the contract accepted a stop epoch result that differs from the local stop state; the line gives the accept",
	}
}

// stopEpochOtherErrors declares the other ERROR lines of this scenario. The
// record of the divergence and its cause have two wordings in the node
// versions that this test covers, and the patterns accept both.
func stopEpochOtherErrors(app *model.Application, local *model.Epoch, other common.Hash) []ExpectedLog {
	name := regexp.QuoteMeta(app.Name)
	inconsistent := regexp.QuoteMeta(fmt.Sprintf("Epoch %d has inconsistent machine hash between off-chain (%s) and on-chain (%s)",
		local.Index, local.MachineHash.Hex(), other.Hex()))
	different := regexp.QuoteMeta(fmt.Sprintf(
		"epoch %d has a different on-chain result: local machine=%s outputs=%s, chain machine=%s outputs=",
		local.Index, local.MachineHash.Hex(), local.TxBufferDataBlock.Hex(), other.Hex())) + `(?:<nil>|0x[[:xdigit:]]{64})`
	return []ExpectedLog{{
		Pattern: regexp.MustCompile(`Application execution terminated\. .*condition=application_machine_stopped application=` +
			name + ` .*` + regexp.QuoteMeta(fmt.Sprintf("epoch=%d input=1 completion_status=MACHINE_HALTED ", local.Index))),
		Level: LevelError, Required: true,
		Reason: "the advancer reports the stop input before the stop epoch closes",
	}, {
		Pattern: regexp.MustCompile(`(?:marking application as diverged .*application=` + name + ` .*reason="` + inconsistent +
			`"|Observed a different Dave result service=prt condition=epoch_claim_lost application=` + name +
			regexp.QuoteMeta(fmt.Sprintf(" epoch_index=%d root=%s", local.Index, strings.ToLower(local.TournamentAddress.Hex()))) +
			` reason="` + different + `")`),
		Level:  LevelError,
		Reason: "the different root winner makes the application DIVERGED, and the node records the cause",
	}, {
		Pattern: regexp.MustCompile(`Tick service=prt .*error="observing PRT application ` + name + `: ` + inconsistent + `"`),
		Level:   LevelError,
		Reason:  "the PRT tick returns the same mismatch when it marks the application DIVERGED",
	}, {
		Pattern: regexp.MustCompile(`PRT protection stopped service=prt application=` + name + ` address=` +
			regexp.QuoteMeta(strings.ToLower(app.IApplicationAddress.Hex())) + ` epoch_index=[12] root_tournament=0x[[:xdigit:]]{40} ` +
			`cause="(?:application status DIVERGED: )?(?:` + inconsistent + `|` + different + `)"`),
		Level:  LevelError,
		Reason: "DIVERGED stops the defense of each open root of the application, also of the root that the false accept opens",
	}}
}

func (s *ForeclosePrtSuite) stageStopEpochResult(ctx context.Context, consensus *idaveconsensus.IDaveConsensus,
	actor *bind.TransactOpts, source, target *model.Epoch,
) *types.Receipt {
	s.T().Helper()
	r := s.Require()
	proof, err := source.StateProof()
	r.NoError(err)
	witness := idaveconsensus.MachineValidityProof{
		IflagsYProof:    idaveconsensus.LeafProof{DataBlock: proof.IflagsYDataBlock, Siblings: proof.IflagsYProof},
		HtifTohostProof: idaveconsensus.LeafProof{DataBlock: proof.HtifTohostDataBlock, Siblings: proof.HtifTohostProof},
		TxBufferProof:   idaveconsensus.LeafProof{DataBlock: proof.TxBufferDataBlock, Siblings: proof.TxBufferProof},
	}
	tx, err := consensus.StageTournamentResult(actor, new(big.Int).SetUint64(target.Index), witness)
	r.NoError(err)
	receipt := waitReceipt(ctx, s.T(), s.ethClient, tx)
	r.Equal(types.ReceiptStatusSuccessful, receipt.Status)
	sealed, err := consensus.GetCurrentSealedEpoch(&bind.CallOpts{Context: ctx, BlockNumber: receipt.BlockNumber})
	r.NoError(err)
	r.True(sealed.IsTournamentResultStaged)
	r.Equal(target.Index, sealed.EpochNumber.Uint64())
	r.Equal(*target.TournamentAddress, sealed.Tournament)
	r.Equal(receipt.BlockNumber.Uint64(), sealed.StagingBlockNumber.Uint64())
	r.Equal(proof.MachineHash, common.Hash(sealed.StagedPostEpochMachineStateHash))
	r.Equal(proof.TxBufferDataBlock, common.Hash(sealed.StagedPostEpochOutputsMerkleRoot))
	return receipt
}

func requireSealInReceipt(t testing.TB, consensus *idaveconsensus.IDaveConsensus, receipt *types.Receipt, epoch uint64,
) *idaveconsensus.IDaveConsensusEpochSealed {
	t.Helper()
	for _, log := range receipt.Logs {
		event, err := consensus.ParseEpochSealed(*log)
		if err == nil && event.EpochNumber.IsUint64() && event.EpochNumber.Uint64() == epoch {
			return event
		}
	}
	require.FailNow(t, "the receipt has no seal of the next epoch", "epoch %d", epoch)
	return nil
}

func (s *ForeclosePrtSuite) waitForStopEpochAlert(ctx context.Context, expected ExpectedLog, what string) {
	s.T().Helper()
	waitCtx, cancel := context.WithTimeout(ctx, claimAcceptedTimeout)
	defer cancel()
	s.Require().NoError(pollUntil(waitCtx, 250*time.Millisecond, func() (bool, error) {
		_, counts, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{expected})
		return err == nil && counts[0] > 0, err
	}), "the node must report %s: %s", what, expected.Pattern)
}

func (s *ForeclosePrtSuite) requireNoStopEpochAlert(expected ExpectedLog, why string) {
	s.T().Helper()
	_, counts, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{expected})
	s.Require().NoError(err)
	s.Require().Equal([]int{0}, counts, why)
}
