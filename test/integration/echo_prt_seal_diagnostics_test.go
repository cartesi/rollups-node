// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/jackc/pgx/v5"
)

func (s *EchoPrtSuite) TestFirstVerificationWriteKeepsHealthySealQuiet() {
	ctx, t, r := s.ctx, s.T(), s.Require()
	if !isNodeSelfManaged() {
		t.Skip("the seal diagnostic requires a test-managed node")
	}
	policy, err := config.GetBlockchainDefaultBlock()
	r.NoError(err)
	// The test runner starts with no applications. Advancer publishes its
	// measured identity when it opens a Dave machine, after HTTP readiness.
	seed := uniqueAppName("prt-measure-runtime")
	path := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	_, err = deployApplication(ctx, seed, path, prtFlag, "--salt", uniqueSalt())
	r.NoError(err)
	s.appName = seed
	initial, err := config.GetDatabaseConnection()
	r.NoError(err)
	source, err := pgx.Connect(ctx, initial.Raw())
	r.NoError(err)
	var identity string
	const identityQuery = "SELECT value::text FROM node_config WHERE key=$1"
	measured, stopMeasuring := context.WithTimeout(ctx, 30*time.Second)
	err = pollUntil(measured, 100*time.Millisecond, func() (bool, error) {
		err := source.QueryRow(measured, identityQuery, model.AdvancerMachineIdentityKey).Scan(&identity)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	})
	stopMeasuring()
	r.NoError(source.Close(ctx))
	r.NoError(err, "wait for Advancer to record %s after opening the seed Dave application", model.AdvancerMachineIdentityKey)
	t.Logf("Advancer recorded %s in the original fixture database", model.AdvancerMachineIdentityKey)
	r.NoError(disableApplication(ctx, seed))
	s.appName = ""
	name, endpoint, repo, app, control := s.prepareSealDiagnosticApplication(policy)

	// Preserve the actual machine identity while holding Advancer startup.
	// This lets PRT first verify the profile with an empty, uncomputed epoch.
	_, err = control.Exec(ctx, "INSERT INTO node_config (key,value) VALUES ($1,$2::jsonb)", model.AdvancerMachineIdentityKey, identity)
	r.NoError(err)
	var copied string
	r.NoError(control.QueryRow(ctx, identityQuery, model.AdvancerMachineIdentityKey).Scan(&copied))
	r.Equal(identity, copied)
	gate := holdFirstAdvancerIdentity(ctx, t, endpoint)
	const failure = "seal fixture refuses deployment verification write"
	_, err = control.Exec(ctx, `
		CREATE FUNCTION refuse_seal_verification() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'seal fixture refuses deployment verification write' USING ERRCODE='23514';
		END $$;
		CREATE TRIGGER refuse_seal_verification BEFORE INSERT ON application_verification
			FOR EACH ROW WHEN (NEW.kind='DISPUTE_DEPLOYMENT' AND NEW.result='VERIFIED')
			EXECUTE FUNCTION refuse_seal_verification();
	`)
	r.NoError(err)
	s.SetExpectedLogs(t, anvilBlockOutOfRangeAllowlist,
		ExpectedLog{Pattern: regexp.MustCompile(failure), Level: LevelError})
	startSharedNodeWithEnv(t, config.DATABASE_CONNECTION+"="+endpoint,
		config.SNAPSHOTS_DIR+"="+t.TempDir(), config.LOG_LEVEL_PRT+"=debug")

	appField := `\bapplication=` + regexp.QuoteMeta(name) + `\b`
	backlog := `PRT sealed epoch is not locally ready for a root join .*` + appField + `.*\bepoch_index=0\b`
	write := ExpectedLog{Level: LevelWarn, Pattern: regexp.MustCompile(
		`PRT deployment verification waits for evidence .*` + appField + `.*reason=verification_write_unconfirmed.*` + failure)}
	quiet := ExpectedLog{Level: LevelDebug, Pattern: regexp.MustCompile(
		backlog + `.*\bclock_available=true\b.*\bpending_execution_inputs=0\b`)}
	warn := ExpectedLog{Level: LevelWarn, Pattern: regexp.MustCompile(backlog)}
	observed, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var notices []int
	r.NoError(pollUntil(observed, 100*time.Millisecond, func() (bool, error) {
		_, counts, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{write, quiet, warn})
		notices = counts
		return err == nil && counts[0] > 0 && counts[1]+counts[2] > 0, err
	}), "observe the verified profile's failed write and unavailable empty-epoch result")
	var verified bool
	r.NoError(control.QueryRow(ctx, `SELECT EXISTS (SELECT FROM application_verification
		WHERE application_id=$1 AND kind='DISPUTE_DEPLOYMENT')`, app.ID).Scan(&verified))
	r.False(verified, "the failed initial write must leave deployment verification pending")
	t.Logf("%s: verified identity copied, initial verification write refused, backlog DBG=%d WARN=%d", policy, notices[1], notices[2])
	r.Zero(notices[2], "a failed verification write must not turn the healthy seal backlog into a profile WARN")
	r.Positive(notices[1], "the empty seal inside its budget logs backlog at DEBUG")

	_, err = control.Exec(ctx, "DROP TRIGGER refuse_seal_verification ON application_verification")
	r.NoError(err)
	r.NoError(pollUntil(observed, 100*time.Millisecond, func() (bool, error) {
		err := control.QueryRow(ctx, `SELECT EXISTS (SELECT FROM application_verification
			WHERE application_id=$1 AND kind='DISPUTE_DEPLOYMENT' AND result='VERIFIED')`, app.ID).Scan(&verified)
		return verified, err
	}), "the retry must persist verification before Advancer is released")
	var unlocked bool
	r.NoError(gate.QueryRow(ctx, "SELECT pg_advisory_unlock(hashtext($1))", model.AdvancerMachineIdentityKey).Scan(&unlocked))
	r.True(unlocked)
	s.appName = name
	defer func() { s.appName = "" }()
	s.waitForRecoveryFixtureCommitment(repo, policy, 0)
	t.Logf("%s: initial verification pending after its failed write, empty seal backlog DEBUG, canonical E0 join after retry", policy)
}

func (s *EchoPrtSuite) TestSuccessorSealWarnsWhileDiscoveryAndLatestAreUnavailable() {
	ctx, t, r := s.ctx, s.T(), s.Require()
	policy, err := config.GetBlockchainDefaultBlock()
	r.NoError(err)
	if policy == model.DefaultBlock_Latest {
		t.Skip("the latest policy uses its observed head without a second latest header read")
	}
	name, endpoint, repo, app, control := s.prepareSealDiagnosticApplication(policy)
	database := pgx.Identifier{control.Config().Database}.Sanitize()
	_, err = control.Exec(ctx, "ALTER DATABASE "+database+" SET lock_timeout = '250ms'")
	r.NoError(err)
	proxy, latestUnavailable := s.sealLatestProxy()
	s.SetExpectedLogs(t, anvilBlockOutOfRangeAllowlist,
		ExpectedLog{Pattern: regexp.MustCompile(`canceling statement due to lock timeout`), Level: LevelError},
		ExpectedLog{Pattern: regexp.MustCompile(sealLatestFailure), Level: LevelError})
	startSharedNodeWithEnv(t, config.DATABASE_CONNECTION+"="+endpoint, config.SNAPSHOTS_DIR+"="+t.TempDir(),
		config.BLOCKCHAIN_HTTP_ENDPOINT+"="+proxy.URL, config.LOG_LEVEL_PRT+"=debug")
	s.appName = name
	defer func() { s.appName = "" }()
	oldRoot := s.waitForRecoveryFixtureCommitment(repo, policy, 0)
	empty, err := repo.GetEpoch(ctx, name, 0)
	r.NoError(err)
	r.NotNil(empty)
	r.NotNil(empty.Commitment)
	commitment, err := repo.GetCommitment(ctx, name, 0, oldRoot.Address.Hex(), empty.Commitment.Hex())
	r.NoError(err)
	r.NotNil(commitment)
	descriptorReader, err := itournament.NewITournament(oldRoot.Address, s.ethClient)
	r.NoError(err)
	descriptor, err := descriptorReader.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	r.NoError(err)
	head, err := s.ethClient.BlockNumber(ctx)
	r.NoError(err)
	r.Less(head, descriptor.StartInstant+descriptor.Allowance, "the preceding root must be open when the faults begin")
	t.Logf("E0 observed with its canonical join stored at root %s, head=%d", oldRoot.Address, head)

	lock, err := control.Begin(ctx)
	r.NoError(err)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = lock.Rollback(cleanup)
	})
	_, err = lock.Exec(ctx, "LOCK TABLE epoch IN ACCESS EXCLUSIVE MODE")
	r.NoError(err)
	latestUnavailable.Store(true)
	_, err = mineForTournamentTimeout(ctx, s.ethClient, oldRoot.Address)
	r.NoError(err)
	consensus, err := idaveconsensus.NewIDaveConsensus(app.IConsensusAddress, s.ethClient)
	r.NoError(err)
	seal := s.acceptPrtEpochAsExternalSigner(consensus, app.IConsensusAddress, empty, commitment.SubmitterAddress)
	firstSeal := s.requirePrtEpochSealed(consensus, app.IConsensusAddress, seal, 1)
	acceptBlock := seal.BlockNumber.Uint64()
	stages, err := consensus.FilterEpochStaged(&bind.FilterOpts{Context: ctx, Start: head + 1, End: &acceptBlock}, []*big.Int{new(big.Int)})
	r.NoError(err)
	r.True(stages.Next(), "the external actor must stage E0 before the successor is sealed")
	stage := stages.Event
	r.Equal(app.IConsensusAddress, stage.Raw.Address)
	r.Equal(firstSeal.InitialMachineStateHash, stage.StagedPostEpochMachineStateHash)
	r.Equal(firstSeal.OutputsMerkleRoot, stage.StagedPostEpochOutputsMerkleRoot)
	r.False(stages.Next(), "E0 is staged once")
	r.NoError(stages.Error())
	r.NoError(stages.Close())
	t.Logf("E0 stage block=%d tx=%s consensus=%s machine=%x outputs=%x", stage.Raw.BlockNumber, stage.Raw.TxHash,
		stage.Raw.Address, stage.StagedPostEpochMachineStateHash, stage.StagedPostEpochOutputsMerkleRoot)
	t.Logf("E0 accept block=%d tx=%s emitted EpochSealed epoch=%s consensus=%s root=%s", acceptBlock, seal.TxHash,
		firstSeal.EpochNumber, firstSeal.Raw.Address, firstSeal.Tournament)
	successor, err := consensus.GetCurrentSealedEpoch(&bind.CallOpts{Context: ctx, BlockHash: seal.BlockHash})
	r.NoError(err)
	r.Equal(firstSeal.EpochNumber, successor.EpochNumber)
	r.Equal(firstSeal.Tournament, successor.Tournament)
	r.NotEqual(oldRoot.Address, successor.Tournament)
	exposure := time.Now()
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, seal.BlockNumber.Uint64()))

	backlog := `PRT sealed epoch is not locally ready for a root join .*\bapplication=` + regexp.QuoteMeta(name) +
		`\b.*\bepoch_index=1\b.*\broot_tournament=` + regexp.QuoteMeta(strings.ToLower(successor.Tournament.Hex())) + `\b`
	quiet := ExpectedLog{Level: LevelDebug, Pattern: regexp.MustCompile(
		backlog + `.*\bclock_available=true\b.*\bjoin_window_closed=false\b`)}
	warn := ExpectedLog{Level: LevelWarn, Pattern: regexp.MustCompile(backlog)}
	d12 := ExpectedLog{Level: LevelWarn, Pattern: regexp.MustCompile(
		backlog + `.*\bjoin_window_closed=false\b.*\blatest_block_error=.*` + sealLatestFailure)}
	discovery := ExpectedLog{Level: LevelError, Pattern: regexp.MustCompile(
		`PRT protection deadline discovery unavailable .*\bapplication=` + regexp.QuoteMeta(name) + `\b.*lock timeout`)}
	initial, stopInitial := context.WithTimeout(ctx, 12*time.Second)
	defer stopInitial()
	r.NoError(pollUntil(initial, 100*time.Millisecond, func() (bool, error) {
		_, counts, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{quiet, discovery})
		return err == nil && counts[0] > 0 && counts[1] > 0, err
	}), "observe the open successor while discovery is blocked")
	before, cancelBefore := context.WithDeadline(ctx, exposure.Add(28*time.Second))
	defer cancelBefore()
	<-before.Done()
	_, beforeWarnings, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{warn})
	r.NoError(err)
	r.Zero(beforeWarnings[0], "the successor must not borrow the preceding anchor or count its outage")

	overdue, stopOverdue := context.WithDeadline(ctx, exposure.Add(45*time.Second))
	defer stopOverdue()
	r.NoError(pollUntil(overdue, 100*time.Millisecond, func() (bool, error) {
		_, counts, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{d12})
		return err == nil && counts[0] > 0, err
	}), "the open successor must report persistent latest failure while epoch discovery is still blocked")
	t.Logf("%s: E1 %s D12 after %s with discovery still blocked", policy, successor.Tournament, time.Since(exposure))

	recovery := time.Now()
	latestUnavailable.Store(false)
	recovered, cancelRecovered := context.WithTimeout(ctx, 12*time.Second)
	defer cancelRecovered()
	r.NoError(pollUntil(recovered, 100*time.Millisecond, func() (bool, error) {
		_, counts, err := readNodeLogMatches(recovery, time.Now(), []ExpectedLog{quiet})
		return err == nil && counts[0] > 0, err
	}), "a good latest sample clears the timing warning while epoch discovery is still blocked")
	r.NoError(lock.Commit(ctx))
	joined := s.waitForRecoveryFixtureCommitment(repo, policy, 1)
	r.Equal(successor.Tournament, joined.Address, "the node resumes on the real successor")
}

func (s *EchoPrtSuite) prepareSealDiagnosticApplication(policy model.DefaultBlock) (
	string, string, repository.Repository, *model.Application, *pgx.Conn,
) {
	ctx, t, r := s.ctx, s.T(), s.Require()
	t.Helper()
	if !isNodeSelfManaged() {
		t.Skip("the seal diagnostic requires a test-managed node")
	}
	terminalPrefixMining(ctx, t)
	endpoint := newColdStartDatabase(ctx, t)
	databaseEnv := config.DATABASE_CONNECTION + "=" + endpoint
	_, err := runCLIWithEnv(ctx, []string{databaseEnv}, "db", "init")
	r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, endpoint)
	r.NoError(err)
	t.Cleanup(repo.Close)
	control, err := pgx.Connect(ctx, endpoint)
	r.NoError(err)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		r.NoError(control.Close(cleanup))
	})
	stopSharedNode(t)
	name := uniqueAppName("prt-seal-diagnostic")
	path := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	args, err := applicationDeployArgs(name, path, prtFlag, "--salt", uniqueSalt(), claimStagingPeriodFlag, "5")
	r.NoError(err)
	_, err = runCLIWithEnv(ctx, []string{databaseEnv}, args...)
	r.NoError(err)
	_, err = advanceFixtureFinality(ctx, s.ethClient, policy)
	r.NoError(err)
	app, err := repo.GetApplication(ctx, name)
	r.NoError(err)
	r.NotNil(app)
	t.Cleanup(func() {
		if sharedNode != nil {
			stopSharedNode(t)
		}
	})
	return name, endpoint, repo, app, control
}

const sealLatestFailure = "seal fixture refuses latest header"

func (s *EchoPrtSuite) sealLatestProxy() (*httptest.Server, *atomic.Bool) {
	t, r := s.T(), s.Require()
	t.Helper()
	upstream, err := url.Parse(envOrDefault(config.BLOCKCHAIN_HTTP_ENDPOINT, "http://localhost:8545"))
	r.NoError(err)
	forward := httputil.NewSingleHostReverseProxy(upstream)
	var failed atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if failed.Load() {
			body, readErr := io.ReadAll(req.Body)
			if readErr != nil {
				http.Error(w, readErr.Error(), http.StatusBadRequest)
				return
			}
			_ = req.Body.Close()
			req.Body = io.NopCloser(bytes.NewReader(body))
			var call struct {
				publisherRPCRequest
				Version string `json:"jsonrpc"`
			}
			if json.Unmarshal(body, &call) == nil && call.Method == "eth_getBlockByNumber" &&
				len(call.Params) == 2 && string(call.Params[0]) == `"latest"` {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(struct {
					JSONRPC string          `json:"jsonrpc"`
					ID      json.RawMessage `json:"id"`
					Error   json.RawMessage `json:"error"`
				}{JSONRPC: call.Version, ID: call.ID, Error: json.RawMessage(`{"code":-32000,"message":"` + sealLatestFailure + `"}`)})
				return
			}
		}
		forward.ServeHTTP(w, req)
	}))
	t.Cleanup(proxy.Close)
	return proxy, &failed
}
