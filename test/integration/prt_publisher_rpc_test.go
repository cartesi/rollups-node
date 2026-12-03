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
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/require"
)

type publisherRPCRequest struct {
	ID     json.RawMessage   `json:"id"`
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

type publisherRPCBlock struct {
	Hash   common.Hash `json:"blockHash"`
	Number string      `json:"blockNumber"`
	Object bool
}

func (r publisherRPCRequest) block() publisherRPCBlock {
	if len(r.Params) < 2 {
		return publisherRPCBlock{}
	}
	var block publisherRPCBlock
	if bytes.HasPrefix(bytes.TrimSpace(r.Params[1]), []byte("{")) {
		if json.Unmarshal(r.Params[1], &block) == nil {
			block.Object = true
		}
	} else {
		_ = json.Unmarshal(r.Params[1], &block.Number)
	}
	return block
}

type publisherRPCCall struct {
	From  common.Address `json:"from"`
	To    common.Address `json:"to"`
	Input hexutil.Bytes  `json:"input"`
	Data  hexutil.Bytes  `json:"data"`
	Gas   hexutil.Uint64 `json:"gas"`
}

func (r publisherRPCRequest) call() publisherRPCCall {
	var call publisherRPCCall
	if len(r.Params) == 0 || json.Unmarshal(r.Params[0], &call) != nil {
		return publisherRPCCall{}
	}
	if len(call.Input) == 0 {
		call.Input = call.Data
	}
	return call
}

func (r publisherRPCRequest) isNonce(signer common.Address) bool {
	var who common.Address
	return r.Method == "eth_getTransactionCount" && len(r.Params) == 2 &&
		json.Unmarshal(r.Params[0], &who) == nil && who == signer
}

func (r publisherRPCRequest) isCall(to common.Address, selector []byte) bool {
	if r.Method != "eth_call" {
		return false
	}
	call := r.call()
	return call.To == to && bytes.HasPrefix(call.Input, selector)
}

type publisherRPCTicket struct {
	index  int
	query  publisherRPCRequest
	resume chan struct{}
	once   sync.Once
}

func (t *publisherRPCTicket) allow() { t.once.Do(func() { close(t.resume) }) }

type publisherRPCGate struct {
	match func(publisherRPCRequest) bool
	hit   chan *publisherRPCTicket
	open  chan struct{}
	once  sync.Once
}

func (g *publisherRPCGate) release() { g.once.Do(func() { close(g.open) }) }

func (g *publisherRPCGate) next(ctx context.Context, t testing.TB) *publisherRPCTicket {
	t.Helper()
	select {
	case hit := <-g.hit:
		return hit
	case <-ctx.Done():
		t.Fatalf("wait for gated RPC request: %v", ctx.Err())
		return nil
	}
}

type publisherRPCResponse struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

type publisherRPCRecord struct {
	publisherRPCRequest
	index    int
	response publisherRPCResponse
	canceled bool
}

// publisherRPCProxy uses the real upstream for queries and transactions. Its
// gates change request order. A gate can release either one request or all
// requests it holds, and a canceled client never needs a test to release it.
type publisherRPCProxy struct {
	*httptest.Server
	mu      sync.Mutex
	gates   []*publisherRPCGate
	records []publisherRPCRecord
}

func newPublisherRPCProxy(t testing.TB, upstream string) *publisherRPCProxy {
	t.Helper()
	p := new(publisherRPCProxy)
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.forward(w, r, upstream)
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *publisherRPCProxy) hold(match func(publisherRPCRequest) bool) *publisherRPCGate {
	gate := &publisherRPCGate{match: match, hit: make(chan *publisherRPCTicket, 1), open: make(chan struct{})}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gates = append(p.gates, gate)
	return gate
}

func (p *publisherRPCProxy) releaseAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, gate := range p.gates {
		gate.release()
	}
}

func (p *publisherRPCProxy) recordCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.records)
}

func (p *publisherRPCProxy) recordsSince(start int) []publisherRPCRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.records[start:])
}

func (p *publisherRPCProxy) waitRecord(ctx context.Context, t testing.TB, start int, label string,
	match func(publisherRPCRecord) bool,
) publisherRPCRecord {
	t.Helper()
	var found publisherRPCRecord
	err := pollUntil(ctx, 50*time.Millisecond, func() (bool, error) {
		for _, record := range p.recordsSince(start) {
			if match(record) {
				found = record
				return true, nil
			}
		}
		return false, nil
	})
	require.NoError(t, err, label)
	return found
}

func (p *publisherRPCProxy) admit(ctx context.Context, request publisherRPCRequest) (int, bool) {
	p.mu.Lock()
	index := len(p.records)
	p.records = append(p.records, publisherRPCRecord{publisherRPCRequest: request, index: index})
	var selected *publisherRPCGate
	for _, gate := range p.gates {
		select {
		case <-gate.open:
			continue
		default:
		}
		if gate.match(request) {
			selected = gate
			break
		}
	}
	p.mu.Unlock()
	if selected == nil {
		return index, true
	}
	ticket := &publisherRPCTicket{index: index, query: request, resume: make(chan struct{})}
	select {
	case selected.hit <- ticket:
	case <-selected.open:
		return index, ctx.Err() == nil
	case <-ctx.Done():
		return index, false
	}
	select {
	case <-selected.open:
	case <-ticket.resume:
	case <-ctx.Done():
		return index, false
	}
	return index, ctx.Err() == nil
}

func decodePublisherRPCBatch[T any](body []byte) ([]T, error) {
	var batch []T
	if bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")) {
		err := json.Unmarshal(body, &batch)
		return batch, err
	}
	var one T
	err := json.Unmarshal(body, &one)
	return []T{one}, err
}

func (p *publisherRPCProxy) forward(w http.ResponseWriter, r *http.Request, upstream string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	requests, err := decodePublisherRPCBatch[publisherRPCRequest](body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ids := make(map[string]int, len(requests))
	for _, request := range requests {
		index, admitted := p.admit(r.Context(), request)
		ids[string(request.ID)] = index
		if !admitted {
			p.markCanceled(ids)
			return
		}
	}
	forward, err := http.NewRequestWithContext(r.Context(), r.Method, upstream, bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	forward.Header = r.Header.Clone()
	reply, err := http.DefaultClient.Do(forward) //nolint:gosec // The fixture fixes the upstream before receiving requests.
	if err != nil {
		if r.Context().Err() != nil {
			p.markCanceled(ids)
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer reply.Body.Close()
	result, err := io.ReadAll(reply.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	responses, err := decodePublisherRPCBatch[publisherRPCResponse](result)
	if err == nil {
		p.mu.Lock()
		for _, response := range responses {
			if index, ok := ids[string(response.ID)]; ok {
				p.records[index].response = response
			}
		}
		p.mu.Unlock()
	}
	w.Header().Set("Content-Type", reply.Header.Get("Content-Type"))
	w.WriteHeader(reply.StatusCode)
	_, _ = w.Write(result)
}

func (p *publisherRPCProxy) markCanceled(ids map[string]int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, index := range ids {
		p.records[index].canceled = true
	}
}

// A sender round begins with the nonce at the sampled head. The same
// signer reads a fresh nonce after the exact transaction preflight.
type publisherSenderRound struct {
	signer common.Address
	first  *publisherRPCTicket
	nonces *publisherRPCGate
}

func waitPublisherSenderRound(ctx context.Context, t testing.TB, signer common.Address, head common.Hash,
	gate *publisherRPCGate,
) publisherSenderRound {
	t.Helper()
	first := gate.next(ctx, t)
	require.True(t, first.query.isNonce(signer))
	require.Equal(t, publisherRPCBlock{Object: true, Hash: head}, first.query.block())
	return publisherSenderRound{signer: signer, first: first, nonces: gate}
}

func (r publisherSenderRound) allowRecheck(ctx context.Context, t testing.TB, p *publisherRPCProxy,
	target common.Address, selector []byte,
) publisherRPCRecord {
	t.Helper()
	recheck := r.nonces.next(ctx, t)
	simulation, found := r.preflightBefore(t, p, recheck, target, selector)
	require.True(t, found, "the held sender round must reach exact preflight before the next nonce")
	recheck.allow()
	return simulation
}

func (r publisherSenderRound) preflightBefore(t testing.TB, p *publisherRPCProxy,
	next *publisherRPCTicket, target common.Address, selector []byte,
) (publisherRPCRecord, bool) {
	t.Helper()
	require.True(t, next.query.isNonce(r.signer))
	require.True(t, next.query.block().Object)
	// An estimate is not a preflight. The exact call at the sampled hash
	// carries the selected gas and succeeds before the recheck nonce.
	for _, record := range p.recordsSince(r.first.index + 1) {
		if record.index >= next.index {
			break
		}
		if record.isCall(target, selector) && record.block() == r.first.query.block() && record.succeeded() {
			call := record.call()
			if call.From == r.signer && call.Gas > 0 {
				return record, true
			}
		}
	}
	return publisherRPCRecord{}, false
}

func (r publisherRPCRecord) succeeded() bool {
	return len(r.response.Result) != 0 && (len(r.response.Error) == 0 || bytes.Equal(r.response.Error, []byte("null")))
}

func (s *EchoPrtSuite) TestPublisherRPCProxy() {
	t, r := s.T(), s.Require()
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		batch, err := decodePublisherRPCBatch[publisherRPCRequest](body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var replies []publisherRPCResponse
		for _, rpc := range batch {
			reply, _ := json.Marshal(rpc.Method)
			replies = append(replies, publisherRPCResponse{ID: rpc.ID, Result: reply})
		}
		if bytes.HasPrefix(body, []byte("[")) {
			slices.Reverse(replies) // The proxy correlates responses by ID.
			_ = json.NewEncoder(w).Encode(replies)
		} else {
			_ = json.NewEncoder(w).Encode(replies[0])
		}
	}))
	defer upstream.Close()
	proxy := newPublisherRPCProxy(t, upstream.URL)
	address := common.HexToAddress("0x01")
	hash := common.HexToHash("0x03")
	method := "eth_getTransactionCount"
	gate := proxy.hold(func(q publisherRPCRequest) bool {
		return q.isNonce(address) && q.block() == (publisherRPCBlock{Object: true, Hash: hash})
	})
	other := proxy.hold(func(q publisherRPCRequest) bool { return q.Method == "eth_blockNumber" })
	post := func(ctx context.Context, body string) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxy.URL, bytes.NewBufferString(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		_, err = io.Copy(io.Discard, res.Body)
		return err
	}
	query := func(id, block string) string {
		body, err := json.Marshal(publisherRPCRequest{
			ID: json.RawMessage(id), Method: method,
			Params: []json.RawMessage{json.RawMessage(`"` + address.Hex() + `"`), json.RawMessage(block)},
		})
		r.NoError(err)
		return string(body)
	}
	pinned := `{"blockHash":"` + hash.Hex() + `","requireCanonical":true}`
	firstRequest := query("3", pinned)
	latest := query("1", `"latest"`)
	number := query("2", `"0x3"`)
	r.NoError(post(ctx, "["+latest+","+number+"]"))
	batch := proxy.recordsSince(0)
	r.Len(batch, 2)
	r.Equal(publisherRPCBlock{Number: "latest"}, batch[0].block())
	r.Equal(publisherRPCBlock{Number: "0x3"}, batch[1].block())
	for _, item := range batch {
		r.True(item.succeeded())
		r.Equal(item.ID, item.response.ID)
	}
	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() { first <- post(ctx, firstRequest) }()
	round := waitPublisherSenderRound(ctx, t, address, hash, gate)
	secondCtx, cancelSecond := context.WithCancel(ctx)
	defer cancelSecond()
	go func() { second <- post(secondCtx, `{"id":4,"method":"eth_blockNumber","params":[]}`) }()
	otherHit := other.next(ctx, t)
	round.first.allow()
	r.NoError(<-first)
	cancelSecond()
	r.ErrorIs(<-second, context.Canceled)
	proxy.waitRecord(ctx, t, otherHit.index, "record cancellation of the independently held request", func(record publisherRPCRecord) bool {
		return record.index == otherHit.index && record.canceled
	})
	target := common.HexToAddress("0x04")
	selector := common.FromHex("0x01020304")
	preflight := `{"id":5,"method":"eth_call","params":[{"from":"` + address.Hex() +
		`","to":"` + target.Hex() + `","gas":"0x5208","input":"0x01020304"},` + pinned + ` ]}`
	r.NoError(post(ctx, preflight))
	freshHash := common.HexToHash("0x06")
	fresh := `{"blockHash":"` + freshHash.Hex() + `","requireCanonical":true}`
	recheckGate := proxy.hold(func(q publisherRPCRequest) bool {
		return q.isNonce(address) && q.block() == (publisherRPCBlock{Object: true, Hash: freshHash})
	})
	round.nonces = recheckGate
	recheckRequest := query("6", fresh)
	go func() { first <- post(ctx, recheckRequest) }()
	simulation := round.allowRecheck(ctx, t, proxy, target, selector)
	r.Equal(publisherRPCBlock{Object: true, Hash: hash}, simulation.block())
	r.NoError(<-first)
	go func() { first <- post(ctx, recheckRequest) }()
	next := recheckGate.next(ctx, t)
	r.Greater(next.index, simulation.index)
	// The recheck allowed one request. A later round still needs release.
	recheckGate.release()
	r.NoError(<-first)
	gate.release()
	r.NoError(post(ctx, firstRequest))
	other.release()

	same := proxy.hold(func(q publisherRPCRequest) bool { return q.isNonce(address) })
	from := proxy.recordCount()
	requestOne, requestTwo := query("7", pinned), query("8", pinned)
	go func() { first <- post(ctx, requestOne) }()
	go func() { second <- post(ctx, requestTwo) }()
	r.NoError(pollUntil(ctx, time.Millisecond, func() (bool, error) {
		return proxy.recordCount() == from+2, nil
	}), "both requests must reach the same gate before either is admitted")
	one, two := same.next(ctx, t), same.next(ctx, t)
	r.NotEqual(one.index, two.index)
	one.allow()
	two.allow()
	r.NoError(<-first)
	r.NoError(<-second)
	same.release()
}
