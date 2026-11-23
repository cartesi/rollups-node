// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
)

func (s *EchoPrtSuite) TestEchoPrtJoinedProtectionDeadline() {
	t, r := s.T(), s.Require()
	if !isNodeSelfManaged() {
		t.Skip("the fixture restarts the node after the rival joins")
	}
	policy, err := config.GetBlockchainDefaultBlock()
	r.NoError(err)
	if policy != model.DefaultBlock_Latest {
		t.Skip("the fixture stops mining at the observation block of the running clock")
	}
	ctx, cancel := context.WithTimeout(s.ctx, 3*time.Minute)
	defer cancel()
	s.SetExpectedLogs(t)
	t.Cleanup(func() {
		restore, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		setAnvilAutomine(restore, t, true)
		setAnvilIntervalMining(restore, t, 1)
	})
	setAnvilIntervalMining(ctx, t, 0)
	setAnvilAutomine(ctx, t, true)
	s.appName = uniqueAppName("echo-prt-running-clock")
	dapp := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	address, dave, err := deployApplicationWithConsensus(ctx, s.appName, dapp, prtFlag,
		"--salt", uniqueSalt(), claimStagingPeriodFlag, "5")
	r.NoError(err)
	input := sendCLIOracleInput(ctx, t, s.appName, "running protection clock")
	r.Equal(model.InputCompletionStatus_Accepted, input.Status)
	const epochIndex = 0
	epoch, err := waitForEpoch(ctx, t, s.appName, epochIndex, func(e *model.Epoch) bool {
		return e.SubmittedAtBlock != nil && e.SubmittedTransactionHash != nil &&
			e.Status == model.EpochStatus_ClaimSubmitted
	})
	r.NoError(err)
	r.NotNil(epoch.TournamentAddress)
	r.NotNil(epoch.Commitment)
	r.NotNil(epoch.MachineHash)
	joinReceipt, err := s.ethClient.TransactionReceipt(ctx, *epoch.SubmittedTransactionHash)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, joinReceipt.Status)
	r.Equal(*epoch.SubmittedAtBlock, joinReceipt.BlockNumber.Uint64())
	actor := transactorForMnemonicIndex(ctx, t, s.ethClient, passiveActorOneIndex)
	r.NoError(anvilSetBalance(ctx, actor.From.Hex(), "0x3635c9adc5dea00000"))
	proxy := withoutPrtFactoryEvidence(t, common.HexToAddress(dave))
	// Stop the node before pairing. The restarted observer checks the block
	// that starts the first joiner's clock.
	t.Cleanup(func() {
		if sharedNode != nil {
			stopSharedNode(t)
		}
		startSharedNode(t)
	})
	stopSharedNode(t)
	root, _ := joinForeclosureEvidence(ctx, t, s.ethClient, actor, epoch, false)
	r.True(slices.ContainsFunc(joinReceipt.Logs, func(entry *types.Log) bool {
		if entry.Address != *epoch.TournamentAddress {
			return false
		}
		joined, err := root.ParseCommitmentJoined(*entry)
		return err == nil && common.Hash(joined.Commitment) == *epoch.Commitment &&
			common.Hash(joined.FinalStateHash) == *epoch.MachineHash
	}), "the submission must join the local commitment to the root tournament")
	head, err := s.ethClient.HeaderByNumber(ctx, nil)
	r.NoError(err)
	standing, err := root.CommitmentStanding(&bind.CallOpts{Context: ctx, BlockHash: head.Hash()}, *epoch.Commitment)
	r.NoError(err)
	r.True(standing.Joined)
	r.True(standing.ClockRunning)
	r.Greater(standing.ClockDeadline, head.Number.Uint64(), "the joined commitment still has time to defend")
	descriptor, err := root.TournamentDescriptor(&bind.CallOpts{Context: ctx, BlockHash: head.Hash()})
	r.NoError(err)
	r.NotEqual(descriptor.StartInstant+descriptor.Allowance, standing.ClockDeadline,
		"the commitment deadline must differ from the deadline to join the root")
	setAnvilAutomine(ctx, t, false)
	startSharedNodeWithEnv(t, config.BLOCKCHAIN_HTTP_ENDPOINT+"="+proxy.URL)
	requirePrtProtectionLogs(ctx, t, &s.LogChecker, ExpectedLog{
		Pattern: regexp.MustCompile(`(?i)PRT protection waits for evidence .*application=` + regexp.QuoteMeta(s.appName) +
			` address=` + regexp.QuoteMeta(address) + ` epoch_index=0 root_tournament=` + regexp.QuoteMeta(epoch.TournamentAddress.Hex()) +
			` .*clock_available=true commitment=` + regexp.QuoteMeta(epoch.Commitment.Hex()) +
			fmt.Sprintf(` commitment_close_block=%d observation_block=%d .*reason=empty_return\b`,
				standing.ClockDeadline, head.Number.Uint64())),
		Level: LevelWarn, Required: true,
		Reason: "the protection warning gives the exact deadline of the joined commitment at the observation block",
	})
	observed, err := s.ethClient.HeaderByNumber(ctx, nil)
	r.NoError(err)
	r.Equal(head.Hash(), observed.Hash())
}

// withoutPrtFactoryEvidence supplies an empty reply to this Dave deployment's
// factory getter. The same provider still serves the seal and clock reads.
func withoutPrtFactoryEvidence(t *testing.T, dave common.Address) *httptest.Server {
	t.Helper()
	upstream, err := url.Parse(envOrDefault(config.BLOCKCHAIN_HTTP_ENDPOINT, "http://localhost:8545"))
	require.NoError(t, err)
	contract, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	require.NoError(t, err)
	selector := contract.Methods["getTournamentFactory"].ID
	forward := httputil.NewSingleHostReverseProxy(upstream)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var request struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		var call struct {
			To    common.Address `json:"to"`
			Input hexutil.Bytes  `json:"input"`
			Data  hexutil.Bytes  `json:"data"`
		}
		if json.Unmarshal(body, &request) == nil && request.Method == stateReadCall && len(request.Params) == 2 &&
			json.Unmarshal(request.Params[0], &call) == nil && call.To == dave &&
			(bytes.Equal(call.Input, selector) || bytes.Equal(call.Data, selector)) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0x"}`, request.ID)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	return proxy
}
