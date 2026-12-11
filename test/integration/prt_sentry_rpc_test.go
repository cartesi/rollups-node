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
	"strconv"
	"sync"
	"testing"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

const (
	sentryStageReadFailure = "injected sentry fixture stage read failure"
	sentryRPCCall          = "eth_call"
	sentryRPCNonce         = "eth_getTransactionCount"
)

type sentryRPCRequest struct {
	ID        json.RawMessage    `json:"id"`
	Method    string             `json:"method"`
	Params    []json.RawMessage  `json:"params"`
	To        common.Address     `json:"-"`
	Input     []byte             `json:"-"`
	BlockHash common.Hash        `json:"-"`
	Tx        *types.Transaction `json:"-"`
}

func (r *sentryRPCRequest) decode() {
	if len(r.Params) == 0 {
		return
	}
	switch r.Method {
	case sentryRPCCall, "eth_estimateGas":
		var call struct {
			To    common.Address `json:"to"`
			Input hexutil.Bytes  `json:"input"`
			Data  hexutil.Bytes  `json:"data"`
		}
		if json.Unmarshal(r.Params[0], &call) == nil {
			r.To, r.Input = call.To, call.Input
			if len(r.Input) == 0 {
				r.Input = call.Data
			}
		}
	case sentryRPCNonce:
		_ = json.Unmarshal(r.Params[0], &r.To)
	case "eth_sendRawTransaction":
		var wire hexutil.Bytes
		var tx types.Transaction
		if json.Unmarshal(r.Params[0], &wire) == nil && tx.UnmarshalBinary(wire) == nil && tx.To() != nil {
			r.Tx, r.To, r.Input = &tx, *tx.To(), tx.Data()
		}
	}
	if len(r.Params) > 1 {
		var block struct {
			Hash common.Hash `json:"blockHash"`
		}
		if json.Unmarshal(r.Params[1], &block) == nil {
			r.BlockHash = block.Hash
		}
	}
}

func (r sentryRPCRequest) matchesMethod(to common.Address, selector []byte) bool {
	return r.To == to && bytes.HasPrefix(r.Input, selector)
}

func sentryMethod(t testing.TB, name string) []byte {
	t.Helper()
	abi, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	require.NoError(t, err)
	method, ok := abi.Methods[name]
	require.True(t, ok, "Dave ABI has %s", name)
	return method.ID
}

type sentryStageReadFault struct {
	dave     common.Address
	head     common.Hash
	selector []byte
}

type sentryNonceGate struct {
	signer   common.Address
	dave     common.Address
	head     common.Hash
	selector []byte
	armed    bool
	arrived  chan struct{}
	open     chan struct{}
	hit      sync.Once
	release  sync.Once
}

func (g *sentryNonceGate) allow() { g.release.Do(func() { close(g.open) }) }

// sentryRPCProxy forwards the node's requests to the devnet. The test itself
// reads the chain directly. The only interventions are an optional stage-read
// error and an optional gate on the nonce read after an admitted vote.
type sentryRPCProxy struct {
	URL string

	mu       sync.Mutex
	trace    []sentryRPCRequest
	changed  chan struct{}
	stageErr *sentryStageReadFault
	gate     *sentryNonceGate
}

type sentryProxyResponseKey struct{}

type sentryProxyResponse struct {
	batch    bool
	faultIDs map[string]struct{}
	voteID   string
	voteHash common.Hash
	gate     *sentryNonceGate
}

func newSentryRPCProxy(t testing.TB) *sentryRPCProxy {
	t.Helper()
	proxy, closeProxy, err := startSentryRPCProxy()
	require.NoError(t, err)
	t.Cleanup(closeProxy)
	return proxy
}

func startSentryRPCProxy() (*sentryRPCProxy, func(), error) {
	upstream, err := url.Parse(envOrDefault(config.BLOCKCHAIN_HTTP_ENDPOINT, "http://localhost:8545"))
	if err != nil {
		return nil, nil, err
	}
	p := &sentryRPCProxy{changed: make(chan struct{})}
	forward := httputil.NewSingleHostReverseProxy(upstream)
	forward.ModifyResponse = p.modifyResponse
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		data := bytes.TrimSpace(body)
		var requests []sentryRPCRequest
		batch := len(data) != 0 && data[0] == '['
		if batch {
			err = json.Unmarshal(data, &requests)
		} else {
			requests = make([]sentryRPCRequest, 1)
			err = json.Unmarshal(data, &requests[0])
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for i := range requests {
			requests[i].decode()
		}
		response, hold := p.observe(requests, batch)
		if hold != nil {
			hold.hit.Do(func() { close(hold.arrived) })
			select {
			case <-hold.open:
			case <-r.Context().Done():
				return
			}
		}
		forward.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sentryProxyResponseKey{}, response)))
	}))
	p.URL = server.URL
	return p, func() {
		p.mu.Lock()
		if p.gate != nil {
			p.gate.allow()
		}
		p.mu.Unlock()
		server.Close()
	}, nil
}

func (p *sentryRPCProxy) observe(requests []sentryRPCRequest, batch bool) (sentryProxyResponse, *sentryNonceGate) {
	p.mu.Lock()
	defer p.mu.Unlock()
	response := sentryProxyResponse{batch: batch}
	var hold *sentryNonceGate
	for _, r := range requests {
		if f := p.stageErr; f != nil && r.Method == sentryRPCCall &&
			r.BlockHash == f.head && r.matchesMethod(f.dave, f.selector) {
			if response.faultIDs == nil {
				response.faultIDs = make(map[string]struct{})
			}
			response.faultIDs[string(r.ID)] = struct{}{}
		}
		if g := p.gate; g != nil {
			switch {
			case g.armed && r.Method == sentryRPCNonce && r.To == g.signer && r.BlockHash == g.head:
				hold = g
			case !g.armed && r.Tx != nil && r.matchesMethod(g.dave, g.selector):
				signer, err := types.Sender(types.LatestSignerForChainID(r.Tx.ChainId()), r.Tx)
				if err == nil && signer == g.signer {
					response.voteID, response.voteHash, response.gate = string(r.ID), r.Tx.Hash(), g
				}
			}
		}
	}
	p.trace = append(p.trace, requests...)
	close(p.changed)
	p.changed = make(chan struct{})
	return response, hold
}

func (p *sentryRPCProxy) modifyResponse(resp *http.Response) error {
	info, _ := resp.Request.Context().Value(sentryProxyResponseKey{}).(sentryProxyResponse)
	if len(info.faultIDs) == 0 && info.gate == nil {
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return err
	}
	var replies []json.RawMessage
	if info.batch {
		err = json.Unmarshal(body, &replies)
	} else {
		replies = []json.RawMessage{body}
	}
	if err != nil {
		return err
	}
	for i, raw := range replies {
		var reply struct {
			ID     json.RawMessage `json:"id"`
			Result common.Hash     `json:"result"`
		}
		// Only the result of eth_sendRawTransaction has hash shape. Inspect
		// other responses by ID without interpretation.
		var id struct {
			Value json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(raw, &id); err != nil {
			return err
		}
		if g := info.gate; g != nil && string(id.Value) == info.voteID {
			if err := json.Unmarshal(raw, &reply); err != nil {
				return err
			}
			if resp.StatusCode == http.StatusOK && reply.Result == info.voteHash {
				// Arm before returning the successful POST response. The
				// next matching nonce read precedes the next planner pass.
				p.mu.Lock()
				g.armed = true
				p.mu.Unlock()
			}
		}
		if _, fail := info.faultIDs[string(id.Value)]; fail {
			replies[i] = json.RawMessage(fmt.Sprintf(
				`{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":%q}}`, id.Value, sentryStageReadFailure))
		}
	}
	if len(info.faultIDs) != 0 {
		resp.StatusCode = http.StatusOK
		resp.Status = "200 OK"
		if info.batch {
			body, err = json.Marshal(replies)
			if err != nil {
				return err
			}
		} else {
			body = replies[0]
		}
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

func (p *sentryRPCProxy) mark() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.trace)
}

func (p *sentryRPCProxy) requestsSince(mark int) []sentryRPCRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]sentryRPCRequest(nil), p.trace[mark:]...)
}

func (p *sentryRPCProxy) waitRequest(
	ctx context.Context, t testing.TB, mark int, match func(sentryRPCRequest) bool,
) sentryRPCRequest {
	t.Helper()
	for {
		p.mu.Lock()
		requests := append([]sentryRPCRequest(nil), p.trace[mark:]...)
		mark += len(requests)
		changed := p.changed
		p.mu.Unlock()
		for _, request := range requests {
			if match(request) {
				return request
			}
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("wait for sentry RPC trace: %v", ctx.Err())
			return sentryRPCRequest{}
		}
	}
}

func (p *sentryRPCProxy) failStageReads(fault *sentryStageReadFault) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stageErr = fault
}

func (p *sentryRPCProxy) holdNonceAfterVote(
	signer, dave common.Address, head common.Hash, selector []byte,
) *sentryNonceGate {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gate = &sentryNonceGate{
		signer: signer, dave: dave, head: head, selector: selector,
		arrived: make(chan struct{}), open: make(chan struct{}),
	}
	return p.gate
}
