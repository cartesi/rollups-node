// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func (s *EchoPrtSuite) TestColdStartDoesNotWarnForHealthySeal() {
	s.runColdStartSeal(false)
}

func (s *EchoPrtSuite) TestColdStartWarnsForIncompleteDeploymentProfile() {
	s.runColdStartSeal(true)
}

func (s *EchoPrtSuite) runColdStartSeal(incompleteProfile bool) {
	if !isNodeSelfManaged() {
		s.T().Skip("the cold start needs a test-managed node")
	}
	t, r, ctx := s.T(), s.Require(), s.ctx
	terminalPrefixMining(ctx, t)
	s.SetExpectedLogs(t, anvilBlockOutOfRangeAllowlist)
	policy, err := config.GetBlockchainDefaultBlock()
	r.NoError(err)
	endpoint := newColdStartDatabase(ctx, t)
	databaseEnv := config.DATABASE_CONNECTION + "=" + endpoint
	_, err = runCLIWithEnv(ctx, []string{databaseEnv}, "db", "init")
	r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, endpoint)
	r.NoError(err)
	defer repo.Close()

	// Register the application before the node starts on the empty database.
	stopSharedNode(t)
	name := uniqueAppName("prt-cold-start")
	path := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	args, err := applicationDeployArgs(name, path, prtFlag, "--salt", uniqueSalt())
	r.NoError(err)
	_, err = runCLIWithEnv(ctx, []string{databaseEnv}, args...)
	r.NoError(err)
	registered, err := repo.GetApplication(ctx, name)
	r.NoError(err)
	consensus, err := idaveconsensus.NewIDaveConsensus(registered.IConsensusAddress, s.ethClient)
	r.NoError(err)
	rootAddress, closeBlock := prtProtectionEnd(ctx, t, s.ethClient, registered.IConsensusAddress, 0)
	root, err := itournament.NewITournament(rootAddress, s.ethClient)
	r.NoError(err)
	deployHead, err := s.ethClient.HeaderByNumber(ctx, nil)
	r.NoError(err)
	opts := &bind.CallOpts{Context: ctx, BlockHash: deployHead.Hash()}
	descriptor, err := root.TournamentDescriptor(opts)
	r.NoError(err)
	sealBlock := descriptor.StartInstant
	factoryAddress, err := consensus.GetTournamentFactory(opts)
	r.NoError(err)
	tournamentFactory, err := imultileveltournamentfactory.NewIMultiLevelTournamentFactory(factoryAddress, s.ethClient)
	r.NoError(err)
	profile, err := tournamentFactory.TournamentParameters(opts, 0)
	r.NoError(err)
	budget := profile.ResponseBudget

	if policy == model.DefaultBlock_Finalized {
		r.Less(readSealPolicyHead(ctx, t, s.ethClient, policy).Number.Uint64(), sealBlock,
			"the fixture must prepare the deployed application before finalized covers the seal")
	}
	var restoreProfile func() *types.Header
	var transition common.Address
	var incompleteEvidence map[uint64]coldStartProfileEvidence
	if incompleteProfile {
		incompleteEvidence = make(map[uint64]coldStartProfileEvidence)
		transition, restoreProfile = s.hideColdStartTransition(tournamentFactory, opts, policy, incompleteEvidence)
	} else {
		r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, sealBlock))
	}
	policyHead := readSealPolicyHead(ctx, t, s.ethClient, policy)
	observedSeal, err := consensus.GetCurrentSealedEpoch(&bind.CallOpts{Context: ctx, BlockHash: policyHead.Hash()})
	r.NoError(err)
	r.Zero(observedSeal.EpochNumber.Uint64())
	r.Equal(rootAddress, observedSeal.Tournament, "the configured policy covers the seal of the same root")
	r.GreaterOrEqual(policyHead.Number.Uint64(), sealBlock)
	r.LessOrEqual(policyHead.Number.Uint64()-sealBlock, budget, "the first observed seal is within grace")
	if !incompleteProfile {
		r.Equal(sealBlock, policyHead.Number.Uint64(), "the policy has just reached the healthy seal")
	}
	opportunity, err := s.ethClient.HeaderByNumber(ctx, nil)
	r.NoError(err)
	r.Less(opportunity.Number.Uint64(), closeBlock, "the contract still accepts a join at the first opportunity")
	t.Logf("%s first seal opportunity: S=%d P=%d L=%d G=%d C=%d",
		policy, sealBlock, policyHead.Number.Uint64(), opportunity.Number.Uint64(), budget, closeBlock)

	// Hold only the first Advancer identity insert. The PRT service can read
	// the empty identity row set and process the real on-chain seal meanwhile.
	gate := holdFirstAdvancerIdentity(ctx, t, endpoint)
	snapshotEnv := config.SNAPSHOTS_DIR + "=" + t.TempDir()
	t.Cleanup(func() {
		if sharedNode != nil {
			stopSharedNode(t)
		}
	})
	startSharedNodeWithEnv(t, databaseEnv, snapshotEnv)
	identity := sealLogIdentity(name, 0, rootAddress)
	recoveredHead := policyHead
	if incompleteProfile {
		profileWarning := ExpectedLog{Level: LevelWarn, Pattern: regexp.MustCompile(
			sealBacklogLog + `.*` + identity + `.*\bclock_available=true\b.*\bprofile_error=.*\bempty_return\b`)}
		observed, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		r.NoError(pollUntil(observed, 250*time.Millisecond, func() (bool, error) {
			_, matches, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{profileWarning})
			return err == nil && matches[0] > 0, err
		}), "the unavailable getter must emit a profile WARN with empty_return")
		warnHead := readSealPolicyHead(ctx, t, s.ethClient, policy)
		r.Equal(policyHead.Hash(), warnHead.Hash(), "the profile WARN must come from the held policy head")
		// Anvil can change the state at latest when it restores the code.
		// Save the evidence for this policy head before making that change.
		incompleteEvidence[warnHead.Number.Uint64()] = s.readColdStartProfile(transition, warnHead)
		profileWarnings := readSealWarnings(t, s.logStart, name, 0, rootAddress)
		r.NotEmpty(profileWarnings, "the root must have a captured WARN before the profile is restored")
		for _, warning := range profileWarnings {
			r.Equal(sealBacklogWarning, warning.kind, "no temporal WARN during the incomplete profile: %s", warning.text)
			r.True(profileWarning.Pattern.MatchString(warning.text), "only the profile can warn in this phase: %s", warning.text)
			r.Equal(policyHead.Number.Uint64(), warning.block, "the profile WARN must come from the held policy head")
			requireColdStartProfileWarning(t, warning, incompleteEvidence, closeBlock)
			evidence := incompleteEvidence[warning.block]
			t.Logf("%s profile WARN: application=%s epoch=0 root=%s P=%d hash=%s code_hash=%s getter_bytes=%d",
				policy, name, rootAddress, warning.block, evidence.head.Hash(), crypto.Keccak256Hash(evidence.code), len(evidence.getter))
		}
		recoveredHead = restoreProfile()
		r.Greater(recoveredHead.Number.Uint64(), policyHead.Number.Uint64())
		opportunity, err = s.ethClient.HeaderByNumber(ctx, nil)
		r.NoError(err)
		t.Logf("%s recovery opportunity: P=%d L=%d", policy, recoveredHead.Number.Uint64(), opportunity.Number.Uint64())
	}
	wait := ExpectedLog{Level: LevelWarn, Pattern: regexp.MustCompile(
		`PRT protection waits for evidence .*` + identity + `.*\bclock_available=true\b.*\bblock_hash=` +
			recoveredHead.Hash().Hex() + `\b.*\breason=advancer_identity_unavailable\b`)}
	observed, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	r.NoError(pollUntil(observed, 250*time.Millisecond, func() (bool, error) {
		_, matches, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{wait})
		return err == nil && matches[0] > 0, err
	}), "the PRT service must see the seal at the selected block while the Advancer identity is absent")
	held, err := s.ethClient.HeaderByNumber(ctx, nil)
	r.NoError(err)
	r.Equal(opportunity.Hash(), held.Hash(), "the opportunity head must hold until the identity is released")
	r.Less(held.Number.Uint64(), closeBlock, "the contract window must remain open at release")

	if incompleteProfile {
		recoveryBlock := recoveredHead.Number.Uint64()
		recoveryWarnings := readSealWarnings(t, s.logStart, name, 0, rootAddress)
		// The identity gate keeps the result pending in this observer pass.
		// Recovering the profile supplies G and keeps the seal's original start.
		if recoveryBlock > sealBlock+budget {
			r.True(slices.ContainsFunc(recoveryWarnings, func(warning sealTestWarning) bool {
				return warning.kind == sealBacklogWarning && warning.block == recoveryBlock &&
					!strings.Contains(warning.text, " profile_error=")
			}), "the overdue seal must warn at recovery without resetting its clock")
		}
	}

	var hasIdentity bool
	err = gate.QueryRow(ctx, "SELECT EXISTS (SELECT FROM node_config WHERE key=$1)", model.AdvancerMachineIdentityKey).
		Scan(&hasIdentity)
	r.NoError(err)
	r.False(hasIdentity)

	var released bool
	err = gate.QueryRow(ctx, "SELECT pg_advisory_unlock(hashtext($1))", model.AdvancerMachineIdentityKey).Scan(&released)
	r.NoError(err)
	r.True(released)
	var epoch *model.Epoch
	r.NoError(pollUntil(ctx, 250*time.Millisecond, func() (bool, error) {
		var readErr error
		epoch, readErr = repo.GetEpoch(ctx, name, 0)
		return epoch != nil && epoch.Commitment != nil && epoch.TournamentAddress != nil, readErr
	}), "the healthy local result must become ready after the identity is recorded")
	r.Equal(epoch.InputIndexLowerBound, epoch.InputIndexUpperBound, "epoch zero is healthy and empty")
	r.Equal(rootAddress, *epoch.TournamentAddress, "the local result belongs to the contract root")
	r.Equal(sealBlock, epoch.LastBlock)
	var joined types.Log
	r.NoError(pollUntil(ctx, 250*time.Millisecond, func() (bool, error) {
		joins, err := root.FilterCommitmentJoined(&bind.FilterOpts{Context: ctx, Start: epoch.LastBlock},
			[][32]byte{*epoch.Commitment}, nil)
		if err != nil {
			return false, err
		}
		found := joins.Next()
		if found {
			joined = joins.Event.Raw
		}
		return found, errors.Join(joins.Error(), joins.Close())
	}), "the healthy epoch must join after the identity is recorded")
	requireCanonicalRootJoin(ctx, t, s.ethClient, joined, rootAddress, sealBlock, closeBlock)
	r.Greater(joined.BlockNumber, opportunity.Number.Uint64(), "the join must follow the opportunity at the held latest head")
	response := joined.BlockNumber - opportunity.Number.Uint64()
	r.LessOrEqual(response, budget, "the node must join within G from the opportunity at latest")
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, joined.BlockNumber))
	var recorded *model.Epoch
	r.NoError(pollUntil(ctx, 250*time.Millisecond, func() (bool, error) {
		var readErr error
		recorded, readErr = repo.GetEpoch(ctx, name, 0)
		return recorded != nil && recorded.SubmittedAtBlock != nil, readErr
	}), "the observer must persist the local join")
	r.Equal(&joined.TxHash, recorded.SubmittedTransactionHash)
	r.Equal(&joined.BlockNumber, recorded.SubmittedAtBlock)
	registered, err = repo.GetApplication(ctx, name)
	r.NoError(err)
	r.Equal(model.ApplicationStatus_OK, registered.Status)
	warnings := readSealWarnings(t, s.logStart, name, 0, rootAddress)
	if incompleteProfile {
		profileWarnings := 0
		for _, warning := range warnings {
			if warning.kind == sealBacklogWarning && strings.Contains(warning.text, " profile_error=") {
				r.Less(warning.block, recoveredHead.Number.Uint64(), "the profile error must cease at recovery: %s", warning.text)
				r.GreaterOrEqual(warning.block, policyHead.Number.Uint64(), "the profile error must follow the first observation")
				requireColdStartProfileWarning(t, warning, incompleteEvidence, closeBlock)
				profileWarnings++
				continue
			}
			r.GreaterOrEqual(warning.block, recoveredHead.Number.Uint64(), "no temporal WARN before profile recovery: %s", warning.text)
			requireSealTimingWarning(ctx, t, s.ethClient, warning, rootAddress, *epoch.Commitment, sealBlock, closeBlock, budget)
		}
		r.Positive(profileWarnings, "the incomplete profile emits an explicit diagnostic")
		t.Logf("%s: E0 profile WARN=%d, verified temporal WARN=%d", policy, profileWarnings, len(warnings)-profileWarnings)
	} else {
		r.Empty(warnings, "the healthy seal emits no backlog or join timing WARN")
	}
	t.Logf("%s: E0 join=%d consumption=%d response=%d G=%d C=%d", policy, joined.BlockNumber,
		joined.BlockNumber-sealBlock, response, budget, closeBlock)
}

const coldStartIncompleteCode = "0x60006000f3"

type coldStartProfileEvidence struct {
	head   *types.Header
	code   []byte
	getter []byte
}

func (s *EchoPrtSuite) readColdStartProfile(transition common.Address, head *types.Header) coldStartProfileEvidence {
	s.T().Helper()
	code, err := s.ethClient.CodeAtHash(s.ctx, transition, head.Hash())
	s.Require().NoError(err)
	selector := crypto.Keccak256([]byte("CM_MARCHID()"))[:4]
	getter, err := s.ethClient.CallContractAtHash(s.ctx, ethereum.CallMsg{To: &transition, Data: selector}, head.Hash())
	s.Require().NoError(err)
	return coldStartProfileEvidence{head, code, getter}
}

func requireColdStartProfileWarning(
	t testing.TB, warning sealTestWarning, evidence map[uint64]coldStartProfileEvidence, closeBlock uint64,
) {
	t.Helper()
	observed, ok := evidence[warning.block]
	require.True(t, ok, "missing captured profile evidence for WARN at block %d: %s", warning.block, warning.text)
	require.Equal(t, warning.block, observed.head.Number.Uint64())
	require.Equal(t, common.FromHex(coldStartIncompleteCode), observed.code, "the WARN must refer to the incomplete profile")
	require.Empty(t, observed.getter, "the getter must return no data at the WARN block")
	require.Contains(t, warning.text, ` profile_error="root response budget unavailable: empty_return"`,
		"the profile WARN must name the empty getter in profile_error")
	requireSealLogValue(t, warning.text, "clock_available", "true")
	requireSealLogValue(t, warning.text, "join_close_block", strconv.FormatUint(closeBlock, 10))
	requireSealLogValue(t, warning.text, "join_window_closed", "false")
	// A committed descriptor may predate the policy block. A pinned source
	// identifies the block used for this read and must match our capture.
	_, source, ok := strings.Cut(warning.text, ` clock_source="`)
	require.True(t, ok, "missing clock_source for the profile WARN: %s", warning.text)
	source, _, ok = strings.Cut(source, `"`)
	require.True(t, ok, "invalid clock_source for the profile WARN: %s", warning.text)
	if block, committed := strings.CutPrefix(source, "committed root descriptor at block "); committed {
		height, err := strconv.ParseUint(block, 10, 64)
		require.NoError(t, err, "invalid committed descriptor height in clock_source: %s", warning.text)
		require.LessOrEqual(t, height, warning.block, "the committed descriptor must be covered by the WARN head")
		return
	}
	pinned := fmt.Sprintf("pinned root descriptor at block %d (", warning.block)
	hash, ok := strings.CutPrefix(source, pinned)
	require.True(t, ok, "the pinned clock_source must name the WARN block: %s", warning.text)
	hash, complete := strings.CutSuffix(hash, ")")
	require.True(t, complete && hash != "", "missing pinned hash in clock_source: %s", warning.text)
	require.Equal(t, observed.head.Hash().Hex(), hash, "the pinned clock_source hash must match the captured policy head")
}

func (s *EchoPrtSuite) hideColdStartTransition(
	tournamentFactory *imultileveltournamentfactory.IMultiLevelTournamentFactory, opts *bind.CallOpts, policy model.DefaultBlock,
	incompleteEvidence map[uint64]coldStartProfileEvidence,
) (common.Address, func() *types.Header) {
	t, r, ctx := s.T(), s.Require(), s.ctx
	t.Helper()
	transition, err := tournamentFactory.StateTransition(opts)
	r.NoError(err)
	originalHead, err := s.ethClient.HeaderByHash(ctx, opts.BlockHash)
	r.NoError(err)
	original := s.readColdStartProfile(transition, originalHead)
	r.NotEmpty(original.code)
	r.Len(original.getter, 32, "the original getter returns the machine architecture word")
	restored := false
	t.Cleanup(func() {
		if !restored {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			r.NoError(anvilRPC(cleanup, "anvil_setCode", transition, hexutil.Encode(original.code)))
		}
	})

	// This test-only bytecode returns zero bytes from the profile getter.
	incomplete := common.FromHex(coldStartIncompleteCode)
	r.NoError(anvilRPC(ctx, "anvil_setCode", transition, hexutil.Encode(incomplete)))
	r.NoError(anvilMine(ctx, 1))
	height, err := s.ethClient.BlockNumber(ctx)
	r.NoError(err)
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, height))
	initial := s.readColdStartProfile(transition, readSealPolicyHead(ctx, t, s.ethClient, policy))
	r.Equal(incomplete, initial.code, "the policy must see the incomplete code")
	r.Empty(initial.getter)

	return transition, func() *types.Header {
		r.NoError(anvilRPC(ctx, "anvil_setCode", transition, hexutil.Encode(original.code)))
		for range 129 {
			r.NoError(anvilMine(ctx, 1))
			head := readSealPolicyHead(ctx, t, s.ethClient, policy)
			block := head.Number.Uint64()
			if _, captured := incompleteEvidence[block]; captured {
				continue
			}
			observed := s.readColdStartProfile(transition, head)
			if slices.Equal(original.code, observed.code) {
				r.Equal(original.getter, observed.getter, "the restored getter returns the original machine architecture word")
				t.Logf("%s restored profile: block=%d hash=%s code_hash=%s getter_bytes=%d", policy, block,
					head.Hash(), crypto.Keccak256Hash(observed.code), len(observed.getter))
				restored = true
				return head
			}
			// Record each new policy head before mining the next block.
			// The observer can still emit a profile WARN at this height.
			r.Equal(incomplete, observed.code, "the policy must see the incomplete code until recovery")
			r.Empty(observed.getter)
			incompleteEvidence[block] = observed
		}
		t.Fatalf("the %s policy did not reach the restored profile", policy)
		return nil
	}
}

const (
	sealBacklogLog            = "PRT sealed epoch is not locally ready for a root join"
	sealBacklogWarning        = "backlog"
	sealObservationBlockField = "observation_block"
)

type sealTestWarning struct {
	kind  string
	block uint64
	text  string
}

func sealLogIdentity(app string, epoch uint64, root common.Address) string {
	return fmt.Sprintf(`\bapplication=%s\b.*\bepoch_index=%d\b root_tournament=(?i:%s)\b`,
		regexp.QuoteMeta(app), epoch, regexp.QuoteMeta(root.Hex()))
}

func readSealPolicyHead(ctx context.Context, t testing.TB, client *ethclient.Client, policy model.DefaultBlock) *types.Header {
	t.Helper()
	var tag rpc.BlockNumber
	require.NoError(t, tag.UnmarshalJSON([]byte(strconv.Quote(policy.Tag()))))
	head, err := client.HeaderByNumber(ctx, big.NewInt(tag.Int64()))
	require.NoError(t, err)
	require.NotNil(t, head)
	require.True(t, head.Number.IsUint64())
	return head
}

func readSealWarnings(t *testing.T, since time.Time, name string, epoch uint64, root common.Address) []sealTestWarning {
	t.Helper()
	identity := sealLogIdentity(name, epoch, root)
	var result []sealTestWarning
	for _, report := range []struct {
		kind, pattern, blockField string
	}{
		{sealBacklogWarning, sealBacklogLog, "configured_head"},
		{"late", `\bcondition=prt_root_join_late\b`, sealObservationBlockField},
		{"unknown", `\bcondition=prt_root_join_(?:timing|window)_unknown\b`, sealObservationBlockField},
	} {
		pattern := regexp.MustCompile(report.pattern + `.*` + identity)
		for _, line := range rootLogLines(t, pattern, report.blockField) {
			level, ok := parseLogLevel(line.text)
			if !ok || level != LevelWarn || line.at.Before(since) {
				continue
			}
			require.True(t, line.hasBlock, "missing %s in %s", report.blockField, line.text)
			result = append(result, sealTestWarning{report.kind, line.block, line.text})
		}
	}
	return result
}

func sealLogValue(line, field string) string {
	_, tail, found := strings.Cut(line, " "+field+"=")
	if !found {
		return ""
	}
	value, _, _ := strings.Cut(tail, " ")
	return value
}

func requireSealLogValue(t testing.TB, line, field, value string) {
	t.Helper()
	require.Equal(t, value, sealLogValue(line, field), "incorrect %s in %s", field, line)
}

func requireSealTimingWarning(ctx context.Context, t testing.TB, client *ethclient.Client, warning sealTestWarning,
	root common.Address, commitment common.Hash, start, closeBlock, budget uint64,
) {
	t.Helper()
	require.NotEqual(t, "unknown", warning.kind, "the fixture must have a known latest head: %s", warning.text)
	require.NotContains(t, warning.text, " latest_block_error=", "latest must be readable: %s", warning.text)
	require.NotContains(t, warning.text, " first_observed_latest_block=",
		"this seal starts without a previous anchor: %s", warning.text)
	requireSealLogValue(t, warning.text, "join_close_block", strconv.FormatUint(closeBlock, 10))
	require.GreaterOrEqual(t, warning.block, start, "the seal WARN must follow the seal: %s", warning.text)
	head := warning.block
	if latest := sealLogValue(warning.text, "latest_block"); latest != "" {
		parsed, err := strconv.ParseUint(latest, 10, 64)
		require.NoError(t, err, "invalid latest block in %s", warning.text)
		require.GreaterOrEqual(t, parsed, warning.block, "latest must cover the observation: %s", warning.text)
		head = parsed
	} else {
		require.Equal(t, sealBacklogWarning, warning.kind, "the join WARN must have a latest block: %s", warning.text)
	}
	header, err := client.HeaderByNumber(ctx, new(big.Int).SetUint64(head))
	require.NoError(t, err)
	closed := head >= closeBlock
	if !closed {
		require.Greater(t, warning.block, start+budget, "premature seal WARN while the join window is open: %s", warning.text)
	}
	if warning.kind == sealBacklogWarning {
		requireSealLogValue(t, warning.text, "clock_available", "true")
		requireSealLogValue(t, warning.text, "join_window_closed", strconv.FormatBool(closed))
		require.NotRegexp(t, ` (backlog|clock|profile)_error=`, warning.text)
		return
	}
	requireSealLogValue(t, warning.text, "condition", "prt_root_join_late")
	requireSealLogValue(t, warning.text, "start_block", strconv.FormatUint(start, 10))
	requireSealLogValue(t, warning.text, "response_budget", strconv.FormatUint(budget, 10))
	requireSealLogValue(t, warning.text, "expected_use", strconv.FormatUint(head-warning.block+budget, 10))
	requireSealLogValue(t, warning.text, "clock_use", strconv.FormatUint(head-start, 10))
	requireSealLogValue(t, warning.text, "clock_rest", strconv.FormatUint(closeBlock-min(closeBlock, head), 10))
	// A nil commitment in the WARN means the local result was still pending.
	// Check that the fixture's exact result had not already joined in that view.
	if reported := sealLogValue(warning.text, "commitment"); reported != "<nil>" {
		require.True(t, strings.EqualFold(commitment.Hex(), reported), "the join WARN refers to the local result: %s", warning.text)
	}
	tournament, err := itournament.NewITournament(root, client)
	require.NoError(t, err)
	standing, err := tournament.CommitmentStanding(&bind.CallOpts{Context: ctx, BlockHash: header.Hash()}, commitment)
	require.NoError(t, err)
	require.False(t, standing.Joined, "the commitment must still owe a join in the WARN latest view: %s", warning.text)
}

func requireCanonicalRootJoin(ctx context.Context, t testing.TB, client *ethclient.Client, joined types.Log,
	root common.Address, start, closeBlock uint64,
) {
	t.Helper()
	require.Equal(t, root, joined.Address)
	require.False(t, joined.Removed)
	require.GreaterOrEqual(t, joined.BlockNumber, start)
	require.Less(t, joined.BlockNumber, closeBlock, "the join must land before the contract closes")
	receipt, err := client.TransactionReceipt(ctx, joined.TxHash)
	require.NoError(t, err)
	require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status)
	require.Equal(t, joined.TxHash, receipt.TxHash)
	require.Equal(t, joined.BlockNumber, receipt.BlockNumber.Uint64())
	require.Equal(t, joined.BlockHash, receipt.BlockHash)
	require.True(t, slices.ContainsFunc(receipt.Logs, func(log *types.Log) bool {
		return log.Address == root && log.Index == joined.Index && slices.Equal(log.Topics, joined.Topics) &&
			slices.Equal(log.Data, joined.Data)
	}), "the receipt must contain the same join event")
	header, err := client.HeaderByNumber(ctx, receipt.BlockNumber)
	require.NoError(t, err)
	require.Equal(t, header.Hash(), receipt.BlockHash, "the join receipt is canonical")
}

func newColdStartDatabase(ctx context.Context, t *testing.T) string {
	t.Helper()
	dsn, err := config.GetDatabaseConnection()
	require.NoError(t, err)
	admin, err := pgx.Connect(ctx, dsn.Raw())
	require.NoError(t, err)
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, admin.Close(closeCtx))
	})
	name := uniqueAppName("prt-cold-start-db")
	identifier := pgx.Identifier{name}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE DATABASE "+identifier)
	require.NoError(t, err)
	t.Cleanup(func() {
		dropCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := admin.Exec(dropCtx, "DROP DATABASE "+identifier)
		require.NoError(t, err)
	})
	isolated, err := url.Parse(dsn.Raw())
	require.NoError(t, err)
	isolated.Path = "/" + name
	return isolated.String()
}

func holdFirstAdvancerIdentity(ctx context.Context, t *testing.T, endpoint string) *pgx.Conn {
	t.Helper()
	gate, err := pgx.Connect(ctx, endpoint)
	require.NoError(t, err)
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, gate.Close(closeCtx))
	})
	_, err = gate.Exec(ctx, `
		CREATE FUNCTION wait_for_cold_start_observation() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_advisory_xact_lock(hashtext(NEW.key));
			RETURN NEW;
		END;
		$$;
		CREATE TRIGGER wait_for_cold_start_observation BEFORE INSERT ON node_config
		FOR EACH ROW WHEN (NEW.key = 'advancer-machine-identity')
		EXECUTE FUNCTION wait_for_cold_start_observation();`)
	require.NoError(t, err)
	_, err = gate.Exec(ctx, "SELECT pg_advisory_lock(hashtext($1))", model.AdvancerMachineIdentityKey)
	require.NoError(t, err)
	return gate
}
