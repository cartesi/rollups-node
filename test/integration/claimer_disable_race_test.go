// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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
	"github.com/cartesi/rollups-node/pkg/contracts/iquorum"
	"github.com/cartesi/rollups-node/test/tooling/db"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/jackc/pgx/v5"
)

func (s *EchoQuorumSuite) TestDisableDuringClaimFactPublication() {
	t := s.T()
	if !isNodeSelfManaged() {
		t.Skip("the test controls when the Claimer starts observing an application")
	}
	r := s.Require()
	ctx, cancel := context.WithTimeout(s.ctx, claimAcceptedTimeout)
	defer cancel()
	stopSharedNode(t)
	var proxy *httptest.Server
	defer func() {
		if sharedNode != nil {
			stopSharedNode(t)
		}
		if proxy != nil {
			proxy.Close()
		}
		startSharedNode(t)
	}()
	// Let the input reader advance without also advancing claim fact coverage.
	startSharedNodeWithEnv(t, "CARTESI_CLAIMER_POLLING_INTERVAL=3600")
	app := s.deployQuorumEchoApp("quorum-disable-claim-facts")
	epoch := s.prepareQuorumEpoch(app.appName, "input before disabling the application")
	stopSharedNode(t)

	dsn, err := db.GetTestDatabaseEndpoint()
	r.NoError(err)
	observer, err := pgx.Connect(ctx, dsn)
	r.NoError(err)
	defer func() { _ = observer.Close(context.Background()) }()
	var coverage, inputCoverage uint64
	r.NoError(observer.QueryRow(ctx, `SELECT last_claim_fact_check_block, last_input_check_block
		FROM application WHERE name=$1`, app.appName).Scan(&coverage, &inputCoverage))
	r.Less(coverage, inputCoverage, "the Claimer must have a range to publish")

	// Hold the first claim counter read after the Claimer selects the app.
	// Disable the app before forwarding the request that completes its scan.
	abi, err := iquorum.IQuorumMetaData.GetAbi()
	r.NoError(err)
	selector := hexutil.Encode(abi.Methods["getNumberOfAcceptedClaims"].ID)
	upstream, err := url.Parse(envOrDefault(config.BLOCKCHAIN_HTTP_ENDPOINT, "http://localhost:8545"))
	r.NoError(err)
	forward := httputil.NewSingleHostReverseProxy(upstream)
	arrived, release := make(chan struct{}), make(chan struct{})
	gateCtx, stopGate := context.WithCancel(ctx)
	defer stopGate()
	var held atomic.Bool
	proxy = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, readErr := io.ReadAll(req.Body)
		if readErr != nil {
			http.Error(w, readErr.Error(), http.StatusBadRequest)
			return
		}
		var call struct {
			Method string
			Params []json.RawMessage
		}
		var target struct {
			To    common.Address
			Input string
		}
		if json.Unmarshal(body, &call) == nil && call.Method == stateReadCall && len(call.Params) != 0 &&
			json.Unmarshal(call.Params[0], &target) == nil && target.To == app.consensusAddress &&
			strings.HasPrefix(target.Input, selector) && held.CompareAndSwap(false, true) {
			close(arrived)
			select {
			case <-release:
			case <-gateCtx.Done():
				return
			case <-req.Context().Done():
				return
			}
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		forward.ServeHTTP(w, req)
	}))
	startSharedNodeWithEnv(t, "CARTESI_LOG_LEVEL_CLAIMER=debug", config.BLOCKCHAIN_HTTP_ENDPOINT+"="+proxy.URL)
	select {
	case <-arrived:
	case <-ctx.Done():
		r.FailNow("the Claimer did not scan claim facts", "%v", ctx.Err())
	}
	r.NoError(disableApplication(ctx, app.appName))
	observed := time.Now().Truncate(time.Millisecond)
	close(release)
	finished := ExpectedLog{Pattern: regexp.MustCompile(`\bTick service=claimer\b`), Level: LevelDebug}
	r.NoError(pollUntil(ctx, 10*time.Millisecond, func() (bool, error) {
		_, matches, err := readNodeLogMatches(observed, time.Now(), []ExpectedLog{finished})
		return err == nil && matches[0] > 0, err
	}), "the Claimer finishes the tick after the operator disables the application")
	refusal := ExpectedLog{Pattern: regexp.MustCompile(`\bapplication=` + regexp.QuoteMeta(app.appName) +
		`\b.*\bcause="?update did not take effect`), Level: LevelWarn}
	_, matches, err := readNodeLogMatches(observed, time.Now(), []ExpectedLog{refusal})
	r.NoError(err)
	r.Zero(matches[0], "disabling the application is an ordinary end to claim observation")

	var after uint64
	r.NoError(observer.QueryRow(ctx, `SELECT last_claim_fact_check_block FROM application WHERE name=$1`, app.appName).Scan(&after))
	r.Equal(coverage, after, "the disabled pass leaves claim fact coverage unchanged")
	_, err = runCLI(ctx, "app", "status", app.appName, "enabled", "--yes")
	r.NoError(err)
	epoch, err = waitForEpochStatus(ctx, t, app.appName, epoch.Index, model.EpochStatus_ClaimSubmitted)
	r.NoError(err)
	s.submitQuorumClaim(app, epoch, quorumValidatorIndexA, epoch)
	s.submitQuorumClaim(app, epoch, quorumValidatorIndexB, epoch)
	s.waitForQuorumAccepted(app.appName, epoch.Index)
	r.NoError(disableApplication(ctx, app.appName))
}
