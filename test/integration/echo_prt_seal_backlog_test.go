// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"errors"
	"fmt"
	"regexp"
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
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func (s *EchoPrtSuite) TestHealthySealedEpochReportsPendingInputOnce() {
	if !isNodeSelfManaged() {
		s.T().Skip("the fixture seals the epoch while the test-managed node is stopped")
	}
	t, r, ctx := s.T(), s.Require(), s.ctx
	terminalPrefixMining(ctx, t)
	s.SetExpectedLogs(t, anvilBlockOutOfRangeAllowlist)
	readerConfig, prtConfig, err := loadRecoveryFixtureConfig()
	r.NoError(err)
	policy := readerConfig.BlockchainDefaultBlock
	dsn, err := config.GetDatabaseConnection()
	r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	r.NoError(err)
	defer repo.Close()

	s.appName = uniqueAppName("prt-seal-backlog")
	path := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	_, err = deployApplication(ctx, s.appName, path, prtFlag, "--salt", uniqueSalt(), claimStagingPeriodFlag, "5")
	r.NoError(err)
	root0 := s.waitForRecoveryFixtureCommitment(repo, policy, 0)
	app, err := repo.GetApplication(ctx, s.appName)
	r.NoError(err)
	r.NotNil(app)
	empty, err := repo.GetEpoch(ctx, s.appName, 0)
	r.NoError(err)
	r.NotNil(empty)
	r.NotNil(empty.Commitment)
	commitment, err := repo.GetCommitment(ctx, s.appName, 0, root0.Address.Hex(), empty.Commitment.Hex())
	r.NoError(err)
	r.NotNil(commitment)

	// Seal epoch 1 with one real input before the node can advance it.
	stopSharedNode(t)
	index, _, err := sendInput(ctx, app.IApplicationAddress.Hex(), "healthy seal backlog")
	r.NoError(err)
	r.Zero(index)
	_, err = mineForTournamentTimeout(ctx, s.ethClient, root0.Address)
	r.NoError(err)
	consensus, err := idaveconsensus.NewIDaveConsensus(app.IConsensusAddress, s.ethClient)
	r.NoError(err)
	seal := s.acceptPrtEpochAsExternalSigner(consensus, app.IConsensusAddress, empty, commitment.SubmitterAddress)
	const epochIndex uint64 = 1
	start := seal.BlockNumber.Uint64()
	// The root descriptor must agree with the unique seal at this block.
	address, closeBlock := prtProtectionEnd(ctx, t, s.ethClient, app.IConsensusAddress, epochIndex)
	root, err := itournament.NewITournament(address, s.ethClient)
	r.NoError(err)
	opts := &bind.CallOpts{Context: ctx, BlockHash: seal.BlockHash}
	factoryAddress, err := consensus.GetTournamentFactory(opts)
	r.NoError(err)
	tournamentFactory, err := imultileveltournamentfactory.NewIMultiLevelTournamentFactory(factoryAddress, s.ethClient)
	r.NoError(err)
	profile, err := tournamentFactory.TournamentParameters(opts, 0)
	r.NoError(err)
	budget := profile.ResponseBudget
	r.Greater(closeBlock, start, "the contract must give the root a join window")
	r.Less(budget, closeBlock-start, "the root must be open throughout the response budget")
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, start))
	configured := readSealPolicyHead(ctx, t, s.ethClient, policy).Number.Uint64()
	r.GreaterOrEqual(configured, start)
	r.LessOrEqual(configured-start, budget, "the policy must cover the seal within the response budget")
	latest, err := s.ethClient.BlockNumber(ctx)
	r.NoError(err)
	r.Less(latest, closeBlock, "the first opportunity must leave the join window open")

	// Hold the first input completion so the observation pass is guaranteed
	// to see pending execution work, regardless of service start order.
	release := holdBacklogAdvance(ctx, t, dsn.Raw(), app.ID)
	defer release()
	startSharedNode(t)
	identity := fmt.Sprintf(`\bapplication=%s\b.*\bepoch_index=%d\b.*\broot_tournament=(?i:%s)\b`,
		regexp.QuoteMeta(s.appName), epochIndex, regexp.QuoteMeta(address.Hex()))
	backlog := `PRT sealed epoch is not locally ready for a root join .*` + identity
	info := ExpectedLog{
		Pattern: regexp.MustCompile(backlog + fmt.Sprintf(
			`.*\bclock_available=true\b.*\bvalidation_pending=true\b.*\bjoin_close_block=%d\b`+
				`.*\bjoin_window_closed=false\b.*\bpending_execution_inputs=1\b`, closeBlock)),
		Level: LevelInfo, ExactlyOnce: true,
		Reason: "within grace the healthy seal emits one INFO for the pending input",
	}
	observe, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	requirePrtProtectionLogs(observe, t, &s.LogChecker, info)
	// Give the observer two further polling intervals with the input held.
	timer := time.NewTimer(2 * prtConfig.PrtPollingInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		r.NoError(ctx.Err())
	case <-timer.C:
	}
	pending, err := repo.GetInput(ctx, s.appName, index)
	r.NoError(err)
	r.NotNil(pending)
	r.Equal(epochIndex, pending.EpochIndex)
	r.Equal(model.InputCompletionStatus_None, pending.Status, "the INFO must come while the input completion is held")
	held := readSealPolicyHead(ctx, t, s.ethClient, policy).Number.Uint64()
	r.GreaterOrEqual(held, start)
	r.LessOrEqual(held-start, budget, "the held input must stay within the policy response budget")
	r.Empty(readSealWarnings(t, s.logStart, s.appName, epochIndex, address),
		"the sealed root must emit no WARN while the input is held within the response budget")

	release()
	input, err := waitForInputProcessed(ctx, t, s.appName, index)
	r.NoError(err)
	r.Equal(model.InputCompletionStatus_Accepted, input.Status)
	r.Equal(epochIndex, input.EpochIndex)

	// The join may land in latest while the E0 bond recovery is still
	// provisional. Mine successors only after finding the canonical join.
	joinCtx, cancelJoin := context.WithTimeout(ctx, time.Minute)
	defer cancelJoin()
	var joins []*itournament.ITournamentCommitmentJoined
	err = pollUntil(joinCtx, 250*time.Millisecond, func() (bool, error) {
		var readErr error
		joins, readErr = rootCommitmentJoins(joinCtx, root)
		return len(joins) > 0, readErr
	})
	policyAtJoin := readSealPolicyHead(ctx, t, s.ethClient, policy).Number.Uint64()
	s.logBacklogBondState(ctx, start, policyAtJoin, root0.Address, commitment)
	r.NoError(err, "join E1 in latest before mining successors for finality")
	r.Len(joins, 1, "only the node joins the input-carrying root")
	join := joins[0]
	r.Equal(commitment.SubmitterAddress, join.Submitter)
	requireCanonicalRootJoin(ctx, t, s.ethClient, join.Raw, address, start, closeBlock)
	if policy == model.DefaultBlock_Finalized {
		r.Less(policyAtJoin, join.Raw.BlockNumber, "the join must be proved in latest before covering it in finalized")
		pendingJoin, err := repo.GetEpoch(ctx, s.appName, epochIndex)
		r.NoError(err)
		r.NotNil(pendingJoin)
		r.Nil(pendingJoin.SubmittedAtBlock, "the join locator must wait for the policy to cover its block")
	}
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, join.Raw.BlockNumber))
	recordCtx, cancelRecord := context.WithTimeout(ctx, time.Minute)
	defer cancelRecord()
	var recorded *model.Epoch
	r.NoError(pollUntil(recordCtx, 250*time.Millisecond, func() (bool, error) {
		var readErr error
		recorded, readErr = repo.GetEpoch(recordCtx, s.appName, epochIndex)
		return recorded != nil && recorded.SubmittedAtBlock != nil, readErr
	}), "record the join after the policy covers the canonical event")
	r.Equal(app.ID, recorded.ApplicationID)
	r.Equal(epochIndex, recorded.Index)
	r.Equal(&address, recorded.TournamentAddress)
	localCommitment := common.Hash(join.Commitment)
	r.Equal(&localCommitment, recorded.Commitment)
	finalState := common.Hash(join.FinalStateHash)
	r.Equal(&finalState, recorded.MachineHash)
	r.Equal(&join.Raw.TxHash, recorded.SubmittedTransactionHash)
	r.Equal(&join.Raw.BlockNumber, recorded.SubmittedAtBlock)

	count := 0
	for _, line := range rootLogLines(t, regexp.MustCompile(backlog), "configured_head") {
		level, _ := parseLogLevel(line.text)
		if level != LevelInfo {
			continue
		}
		count++
		r.True(info.Pattern.MatchString(line.text), "the INFO must name the pending input and open window: %s", line.text)
		r.True(line.hasBlock, "the INFO must name the configured head: %s", line.text)
		r.GreaterOrEqual(line.block, start)
		r.LessOrEqual(line.block-start, budget, "the INFO must occur within the response budget")
	}
	r.Equal(1, count, "the root emits one pending-input INFO")
	warnings := readSealWarnings(t, s.logStart, s.appName, epochIndex, address)
	for _, warning := range warnings {
		requireSealTimingWarning(ctx, t, s.ethClient, warning, address, localCommitment, start, closeBlock, budget)
	}
	t.Logf("%s: E1 root %s started at %d, first P=%d latest=%d, G=%d, close=%d, canonical join=%d, P at join=%d, INFO=1, WARN=%d",
		policy, address, start, configured, latest, budget, closeBlock, join.Raw.BlockNumber, policyAtJoin, len(warnings))
}

func (s *EchoPrtSuite) logBacklogBondState(ctx context.Context, start, policyHead uint64,
	address common.Address, commitment *model.Commitment,
) {
	t, r := s.T(), s.Require()
	t.Helper()
	head, err := s.ethClient.BlockNumber(ctx)
	r.NoError(err)
	root, err := itournament.NewITournament(address, s.ethClient)
	r.NoError(err)
	events, err := root.FilterBondRecovered(&bind.FilterOpts{Context: ctx, Start: start, End: &head},
		[][32]byte{commitment.Commitment}, []common.Address{commitment.SubmitterAddress})
	r.NoError(err)
	if events.Next() {
		t.Logf("E0 bond recovery at block %d, tx=%s, at E1 join check P=%d latest=%d",
			events.Event.Raw.BlockNumber, events.Event.Raw.TxHash, policyHead, head)
	} else {
		t.Logf("E0 bond recovery has no event through latest=%d at E1 join check P=%d", head, policyHead)
	}
	r.NoError(errors.Join(events.Error(), events.Close()))
}

func holdBacklogAdvance(ctx context.Context, t *testing.T, dsn string, appID int64) func() {
	t.Helper()
	gate, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, gate.Close(closeCtx))
	})
	_, err = gate.Exec(ctx, fmt.Sprintf(`
		SELECT pg_advisory_lock(hashtext('prt_backlog_advance'));
		CREATE FUNCTION prt_backlog_advance() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_advisory_xact_lock(hashtext('prt_backlog_advance'));
			RETURN NEW;
		END;
		$$;
		CREATE TRIGGER prt_backlog_advance BEFORE UPDATE OF status ON input
		FOR EACH ROW WHEN (OLD.epoch_application_id = %d AND OLD.status = 'NONE' AND NEW.status = 'ACCEPTED')
		EXECUTE FUNCTION prt_backlog_advance();`, appID))
	require.NoError(t, err)
	held := true
	unlock := func(releaseCtx context.Context) error {
		if !held {
			return nil
		}
		_, err := gate.Exec(releaseCtx, `SELECT pg_advisory_unlock(hashtext('prt_backlog_advance'))`)
		if err == nil {
			held = false
		}
		return err
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		require.NoError(t, unlock(cleanupCtx))
		_, err := gate.Exec(cleanupCtx, `DROP TRIGGER prt_backlog_advance ON input; DROP FUNCTION prt_backlog_advance();`)
		require.NoError(t, err)
	})
	return func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, unlock(releaseCtx))
	}
}
