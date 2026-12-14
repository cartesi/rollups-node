// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	rpcCountSeal     = 10
	rpcCountCreation = 12
	rpcCountPolicy   = 13
	rpcCountLatest   = 14
	rpcCountCursor   = 15
)

// Count the tournament reads with fresh publisher caches and a row ahead of
// both supplied heads. This excludes head sampling, deployment and current-seal
// selection, proof preparation, simulation, and publication. Each subtest
// starts with a fresh service. The root read has its own time limit. The two
// reads of a child join share one time limit. The saved prefix covers
// the supplied heads, and ancestry fits in one batch. In this fixture the
// counts are a lower bound on a read that also needs a remote event tail or
// more ancestry batches, not a limit on production requests.
func TestPublisherTournamentReadRPCCount(t *testing.T) {
	// Derive numbers from call sites, before any request is made.
	// Root: seal header and log; two factory calls; descriptor, standing and
	// bond; six counters; two commitment standings; timeout and sealed match;
	// canonical recheck and seal recheck. A cold root adds one ancestry POST
	// containing five messages for blocks 14 through 10.
	const root = 1 + 1 + 2 + 3 + 6 + 2 + 2 + 1 + 1
	const rootRead = "root"
	// Child: creation header and log; descriptor, standing, inner result and
	// bond; six counters; canonical recheck. A cold child adds one ancestry
	// POST containing three messages for blocks 14 through 12.
	const child = 1 + 1 + 4 + 6 + 1

	for _, tc := range []struct {
		name                  string
		rootPosts, childPosts int
		messages              int
		roots, children       []uint64
	}{
		{rootRead, root + 1, 0, root + 5, []uint64{rpcCountLatest}, nil},
		{"child", 0, child + 1, child + 3, nil, []uint64{rpcCountLatest}},
		// Once the root proves 14 down to 10, creation at 12 and policy at
		// 13 reuse that ancestry. Root and child data are read again at P.
		{"child_join_latest_to_policy", root + 1, root + 2*child, 2*root + 2*child + 5,
			[]uint64{rpcCountLatest, rpcCountPolicy}, []uint64{rpcCountLatest, rpcCountPolicy}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPublisherRPCCountFixture(t, tc.roots, tc.children)
			var parent *model.Match
			if len(tc.roots) != 0 {
				adapter, err := f.publisher.adapterFactory.CreateDaveConsensusAdapter(f.app.IConsensusAddress)
				require.NoError(t, err)
				ctx, cancel := f.publisher.disputeReadContext(t.Context())
				view, err := f.publisher.recentDisputeRoot(ctx, f.app, f.epoch, adapter, f.latest, txsender.BlockRef{})
				cancel()
				require.NoError(t, err)
				require.Equal(t, uint64(rpcCountLatest), view.batch.Tournament.Snapshot.AsOfBlock)
				require.Len(t, view.batch.Commitments, 2, "the join above the head must be excluded")
				require.Len(t, view.batch.Matches, 1)
				f.wire.mu.Lock()
				rootPosts := f.wire.posts
				f.wire.mu.Unlock()
				require.Equal(t, tc.rootPosts, rootPosts, "the root read has its own time limit")
				parent = view.batch.Matches[0]
			} else {
				parent = &f.parent
			}
			if len(tc.children) != 0 {
				ctx, cancel := f.publisher.disputeReadContext(t.Context())
				defer cancel()
				view, err := f.publisher.readRecentChild(ctx, f.app, f.epoch, f.root, parent, f.child, nil, f.latest)
				require.NoError(t, err)
				require.True(t, view.batch.Tournament.Snapshot.AcceptsJoins)
				require.Equal(t, uint64(rpcCountLatest), view.batch.Tournament.Snapshot.AsOfBlock)
				require.Empty(t, view.batch.Commitments, "the join above the head must be excluded")
				if len(tc.children) == 2 {
					path := disputePath{app: f.app, epoch: f.epoch, head: f.latest, policy: f.policy}
					view, err := f.publisher.policyChildJoinView(ctx, path, view.batch.Tournament, parent.IDHash)
					require.NoError(t, err)
					require.Equal(t, uint64(rpcCountPolicy), view.Tournament.Snapshot.AsOfBlock)
				}
			}

			f.wire.mu.Lock()
			defer f.wire.mu.Unlock()
			require.Equal(t, tc.rootPosts+tc.childPosts, f.wire.posts)
			require.Equal(t, tc.messages, f.wire.messages)
			require.Equal(t, len(tc.roots)+len(tc.children), f.wire.methods["eth_getLogs"],
				"there is one exact-block creation log query per read and no unread tail")
			require.Equal(t, f.cuts, f.countCuts, "counters must start at the captured head")
			require.Equal(t, f.cuts, f.bondCuts, "bond history must stop at the captured head")
			wantHashCalls := make(map[publisherRPCBlock]int)
			for _, head := range tc.roots {
				hash := f.headers[head].Hash()
				// The factory and consensus supply the level count in two calls.
				wantHashCalls[publisherRPCBlock{f.app.IConsensusAddress, hash}] = 1
				wantHashCalls[publisherRPCBlock{publisherRPCFactory, hash}] = 1
				wantHashCalls[publisherRPCBlock{f.root.Address, hash}] = 3 + 6 + 2 + 2
			}
			for _, head := range tc.children {
				wantHashCalls[publisherRPCBlock{f.child.Address, f.headers[head].Hash()}] = 4 + 6
			}
			require.Equal(t, wantHashCalls, f.wire.hashCalls, "each view must be read at its own pinned hash")

			// Arithmetic for a serialized link with constant RTT and no
			// provider time. This fixture neither sleeps nor measures a provider.
			t.Logf("%d HTTP POSTs and %d JSON-RPC messages across the complete fixture", tc.rootPosts+tc.childPosts, tc.messages)
			for _, budget := range []struct {
				name  string
				posts int
			}{{rootRead, tc.rootPosts}, {"child path", tc.childPosts}} {
				if budget.posts == 0 {
					continue
				}
				for _, rtt := range []time.Duration{150 * time.Millisecond, 300 * time.Millisecond} {
					elapsed := time.Duration(budget.posts) * rtt
					t.Logf("%s: %d POSTs at %s RTT take %s, %d such reads in 30s", budget.name, budget.posts, rtt,
						elapsed, 30*time.Second/elapsed)
				}
			}
		})
	}
}

var publisherRPCFactory = common.HexToAddress("0x7777")

type publisherRPCBlock struct {
	address common.Address
	hash    common.Hash
}

type publisherRPCCut struct {
	tournament common.Address
	height     uint64
}

type publisherRPCCountFixture struct {
	publisher                 *delivery
	wire                      *publisherRPCWire
	app                       *model.Application
	epoch                     *model.Epoch
	root, child               *model.Tournament
	parent                    model.Match
	headers                   map[uint64]*types.Header
	policy, latest            txsender.BlockRef
	cuts, countCuts, bondCuts []publisherRPCCut
}

func newPublisherRPCCountFixture(t *testing.T, rootReads, childReads []uint64) *publisherRPCCountFixture {
	t.Helper()
	service, repo := newPRTServiceMock()
	f := &publisherRPCCountFixture{
		publisher: &delivery{Service: service},
		app:       prtRevertTestApp(), epoch: resultTestEpoch(model.EpochStatus_ClaimComputed),
		headers: make(map[uint64]*types.Header),
	}
	f.epoch.ApplicationID, f.epoch.LastBlock = f.app.ID, rpcCountSeal
	var parentHash common.Hash
	for height := uint64(rpcCountSeal); height <= rpcCountCursor; height++ {
		header := &types.Header{Number: new(big.Int).SetUint64(height), Difficulty: new(big.Int), ParentHash: parentHash}
		f.headers[height] = header
		parentHash = header.Hash()
	}
	f.policy = txsender.BlockRef{Number: rpcCountPolicy, Hash: f.headers[rpcCountPolicy].Hash()}
	f.latest = txsender.BlockRef{Number: rpcCountLatest, Hash: f.headers[rpcCountLatest].Hash()}
	f.root = &model.Tournament{
		Address: *f.epoch.TournamentAddress, ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		Kind: model.TournamentKindNonLeaf, MaxLevel: 2, Height: repotest.CanonicalPRTRootHeight,
		Log2Step: repotest.CanonicalPRTRootLog2Step, StartInstant: rpcCountSeal, InitialHash: f.app.TemplateHash,
		Allowance: 50, Snapshot: model.TournamentSnapshot{AsOfBlock: rpcCountCursor},
	}
	one, two := common.HexToHash("0x11"), common.HexToHash("0x22")
	firstFinal, secondFinal, agree := common.HexToHash("0x33"), common.HexToHash("0x44"), common.HexToHash("0x55")
	base := new(big.Int).Lsh(big.NewInt(1), uint(repotest.CanonicalPRTRootLog2Step))
	baseCycle, err := model.Uint256FromBig(base)
	require.NoError(t, err)
	f.parent = model.Match{
		IDHash: crypto.Keccak256Hash(one[:], two[:]), TournamentAddress: f.root.Address, BlockNumber: rpcCountSeal + 1,
		CommitmentOne: one, CommitmentTwo: two,
		Snapshot: model.MatchSnapshot{AsOfBlock: rpcCountLatest, Phase: model.MatchPhaseSealed,
			Sealed: &model.MatchSealedSnapshot{AgreeState: agree, DivergenceCycle: baseCycle,
				FinalStateOne: firstFinal, FinalStateTwo: secondFinal}},
	}
	creation := model.TournamentCreationEvent{BlockNumber: rpcCountCreation, TxHash: common.HexToHash("0xcd"), LogIndex: 1}
	bond, err := model.Uint256FromBig(big.NewInt(10))
	require.NoError(t, err)
	f.child = &model.Tournament{
		Address: common.HexToAddress("0x1234"), ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		ParentTournamentAddress: &f.root.Address, ParentMatchIDHash: &f.parent.IDHash, CreationEvent: &creation,
		Kind: model.TournamentKindLeaf, Level: 1, MaxLevel: 2, Height: repotest.CanonicalPRTRootLog2Step,
		BaseCycle: baseCycle, StartInstant: rpcCountCreation, InitialHash: agree, Allowance: 50, BondValue: bond,
		ContestedFinalStateOne: &firstFinal, ContestedFinalStateTwo: &secondFinal,
		Snapshot: model.TournamentSnapshot{AsOfBlock: rpcCountCursor},
	}

	if len(rootReads) > 0 {
		repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), f.root.Address.Hex()).
			Return(f.root, nil).Times(len(rootReads))
	}
	if slices.Contains(childReads, rpcCountPolicy) {
		repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), f.child.Address.Hex()).
			Return(f.child, nil).Once()
	}
	rootCounts := repository.TournamentEventCounts{CommitmentJoined: 2, MatchCreated: 1, MatchAdvanced: 53,
		NewInnerTournament: 1, StandingChanged: 2}
	repo.eventCounts = map[common.Address]repository.TournamentEventCounts{f.root.Address: rootCounts}
	repo.eventCountRead = func(appID int64, epoch uint64, address common.Address, through uint64) {
		require.Equal(t, f.app.ID, appID)
		require.Equal(t, f.epoch.Index, epoch)
		f.countCuts = append(f.countCuts, publisherRPCCut{address, through})
	}
	repo.bondRecoveryRead = func(appID int64, epoch uint64, address common.Address, through uint64) (bool, error) {
		require.Equal(t, f.app.ID, appID)
		require.Equal(t, f.epoch.Index, epoch)
		f.bondCuts = append(f.bondCuts, publisherRPCCut{address, through})
		return false, nil
	}
	// The participant rows include a join that is not yet visible at L or P.
	future := &model.Commitment{Commitment: common.HexToHash("0xee"), BlockNumber: rpcCountCursor}
	commitments := []*model.Commitment{
		{Commitment: one, FinalStateHash: firstFinal, BlockNumber: rpcCountSeal + 1},
		{Commitment: two, FinalStateHash: secondFinal, BlockNumber: rpcCountSeal + 1},
		future,
	}
	f.expectParticipants(t, repo, f.root.Address, len(rootReads), commitments, []*model.Match{&f.parent})
	f.expectParticipants(t, repo, f.child.Address, len(childReads), []*model.Commitment{future}, nil)
	for _, head := range []uint64{rpcCountLatest, rpcCountPolicy} {
		if slices.Contains(rootReads, head) {
			f.cuts = append(f.cuts, publisherRPCCut{f.root.Address, head})
		}
		if slices.Contains(childReads, head) {
			f.cuts = append(f.cuts, publisherRPCCut{f.child.Address, head})
		}
	}

	chain := &publisherRPCChain{
		headers: f.headers,
		calls:   make(map[publisherRPCCall]hexutil.Bytes),
		logs:    make(map[common.Hash]types.Log),
		pins:    map[common.Hash]bool{f.policy.Hash: true, f.latest.Hash: true},
	}
	f.serveContractViews(t, chain, rootCounts)
	rpcServer := rpc.NewServer()
	require.NoError(t, rpcServer.RegisterName("eth", chain))
	t.Cleanup(rpcServer.Stop)
	f.wire = &publisherRPCWire{
		next: rpcServer, methods: make(map[string]int), hashCalls: make(map[publisherRPCBlock]int),
	}
	server := httptest.NewServer(f.wire)
	t.Cleanup(server.Close)
	client, err := ethutil.NewEthClient(t.Context(), server.URL, service.Logger, ethutil.RetryConfig{})
	require.NoError(t, err)
	t.Cleanup(client.Close)
	service.client, service.adapterFactory = client, NewDefaultAdapterFactory(client)
	service.disputeReadTimeout = 30 * time.Second
	t.Cleanup(func() { repo.AssertExpectations(t) })
	return f
}

func (f *publisherRPCCountFixture) expectParticipants(t *testing.T, repo *prtRepositoryMock, address common.Address,
	reads int, commitments []*model.Commitment, matches []*model.Match,
) {
	t.Helper()
	if reads == 0 {
		return
	}
	hex := address.Hex()
	repo.On("ListCommitments", mock.Anything, f.app.Name,
		repository.CommitmentFilter{EpochIndex: &f.epoch.Index, TournamentAddress: &hex}, repository.Pagination{}, false).
		Return(commitments, uint64(len(commitments)), nil).Times(reads)
	repo.On("ListMatches", mock.Anything, f.app.Name,
		repository.MatchFilter{EpochIndex: &f.epoch.Index, TournamentAddress: &hex}, repository.Pagination{}, false).
		Return(matches, uint64(len(matches)), nil).Times(reads)
}

func (f *publisherRPCCountFixture) serveContractViews(t *testing.T, chain *publisherRPCChain, rootCounts repository.TournamentEventCounts) {
	t.Helper()
	consensusABI, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	require.NoError(t, err)
	factoryABI, err := imultileveltournamentfactory.IMultiLevelTournamentFactoryMetaData.GetAbi()
	require.NoError(t, err)
	tournamentABI, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	chain.serveCall(t, consensusABI, f.app.IConsensusAddress, "getTournamentFactory", nil, publisherRPCFactory)
	chain.serveCall(t, factoryABI, publisherRPCFactory, "tournamentLevelCount", nil, uint64(2))
	chain.serveLog(t, consensusABI.Events["EpochSealed"], f.app.IConsensusAddress, rpcCountSeal, common.HexToHash("0xab"), 0,
		[]common.Hash{common.BigToHash(new(big.Int).SetUint64(f.epoch.Index))}, new(big.Int).SetUint64(f.epoch.InputIndexLowerBound),
		new(big.Int).SetUint64(f.epoch.InputIndexUpperBound), f.root.InitialHash, common.Hash{}, f.root.Address)

	for _, tournament := range []*model.Tournament{f.root, f.child} {
		descriptor := itournament.ITournamentTournamentDescriptor{
			InitialHash: tournament.InitialHash, BaseCycle: tournament.BaseCycle.ToBig(), Log2Stride: tournament.Log2Step,
			Height: tournament.Height, Level: tournament.Level,
			StartInstant: tournament.StartInstant, Allowance: tournament.Allowance,
		}
		if tournament == f.root {
			descriptor.Kind = 1 // Non-leaf in the contract.
		}
		address := tournament.Address
		chain.serveCall(t, tournamentABI, address, "tournamentDescriptor", nil, descriptor)
		chain.serveCall(t, tournamentABI, address, "tournamentStanding", nil,
			itournament.ITournamentTournamentStandingView{AcceptsJoins: tournament == f.child})
		chain.serveCall(t, tournamentABI, address, "bondRecovery", nil, uint8(0), common.Address{}, new(big.Int))
		counts := rootCounts
		if tournament == f.child {
			counts = repository.TournamentEventCounts{}
			chain.serveCall(t, tournamentABI, address, "innerResult", nil, itournament.ITournamentInnerResultView{})
			chain.serveLog(t, tournamentABI.Events["NewInnerTournament"], f.root.Address, rpcCountCreation, tournament.CreationEvent.TxHash,
				uint(tournament.CreationEvent.LogIndex), []common.Hash{f.parent.IDHash, common.BytesToHash(address.Bytes())},
				f.parent.CommitmentOne, f.parent.CommitmentTwo, *tournament.ContestedFinalStateOne, *tournament.ContestedFinalStateTwo,
				descriptor, tournament.BondValue.ToBig())
		}
		for method, count := range map[string]uint64{
			"getCommitmentJoinedCount": counts.CommitmentJoined, "getMatchCreatedCount": counts.MatchCreated,
			"getMatchAdvancedCount": counts.MatchAdvanced, "getLeafMatchSealedCount": counts.LeafMatchSealed,
			"getMatchDeletedCount": counts.MatchDeleted, "getNewInnerTournamentCount": counts.NewInnerTournament,
		} {
			chain.serveCall(t, tournamentABI, address, method, nil, new(big.Int).SetUint64(count))
		}
	}
	sealed := f.parent.Snapshot.Sealed
	chain.serveCall(t, tournamentABI, f.root.Address, "commitmentStanding", []any{f.parent.CommitmentOne},
		itournament.ITournamentCommitmentStandingView{Joined: true, FinalState: sealed.FinalStateOne})
	chain.serveCall(t, tournamentABI, f.root.Address, "commitmentStanding", []any{f.parent.CommitmentTwo},
		itournament.ITournamentCommitmentStandingView{Joined: true, FinalState: sealed.FinalStateTwo})
	pair := itournament.MatchId{CommitmentOne: f.parent.CommitmentOne, CommitmentTwo: f.parent.CommitmentTwo}
	const phase = uint8(3) // Sealed in the contract.
	chain.serveCall(t, tournamentABI, f.root.Address, "classifyMatchTimeout", []any{pair}, phase, uint8(0), uint64(0))
	chain.serveCall(t, tournamentABI, f.root.Address, "sealedMatch", []any{f.parent.IDHash}, phase,
		itournament.ITournamentSealedMatchView{AgreeState: sealed.AgreeState, DivergencePosition: big.NewInt(1),
			DivergenceCycle: sealed.DivergenceCycle.ToBig(), FinalStateOne: sealed.FinalStateOne, FinalStateTwo: sealed.FinalStateTwo})
}

type publisherRPCCall struct {
	address common.Address
	input   string
}

type publisherRPCChain struct {
	headers map[uint64]*types.Header
	calls   map[publisherRPCCall]hexutil.Bytes
	logs    map[common.Hash]types.Log
	pins    map[common.Hash]bool
}

type publisherRPCCallArgs struct {
	To    common.Address `json:"to"`
	Input hexutil.Bytes  `json:"input"`
}

type publisherRPCLogFilter struct {
	BlockHash common.Hash      `json:"blockHash"`
	Addresses []common.Address `json:"address"`
	Topics    [][]common.Hash  `json:"topics"`
}

func (s *publisherRPCChain) GetBlockByNumber(_ context.Context, block hexutil.Uint64, _ bool) (*types.Header, error) {
	if header := s.headers[uint64(block)]; header != nil {
		return header, nil
	}
	return nil, fmt.Errorf("unexpected chain block %d", block)
}

func (s *publisherRPCChain) Call(_ context.Context, args publisherRPCCallArgs, block rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if block.BlockHash == nil || !block.RequireCanonical || !s.pins[*block.BlockHash] {
		return nil, fmt.Errorf("unexpected contract call block %+v", block)
	}
	if result, found := s.calls[publisherRPCCall{args.To, string(args.Input)}]; found {
		return result, nil
	}
	return nil, fmt.Errorf("unexpected call at %s with input %x", args.To, args.Input)
}

func (s *publisherRPCChain) GetLogs(_ context.Context, filter publisherRPCLogFilter) ([]types.Log, error) {
	log, found := s.logs[filter.BlockHash]
	if !found || len(filter.Addresses) != 1 || filter.Addresses[0] != log.Address ||
		len(filter.Topics) != 2 || len(filter.Topics[0]) != 1 || len(filter.Topics[1]) != 1 ||
		filter.Topics[0][0] != log.Topics[0] || filter.Topics[1][0] != log.Topics[1] {
		return nil, fmt.Errorf("unexpected log query %+v", filter)
	}
	return []types.Log{log}, nil
}

func (s *publisherRPCChain) serveCall(t *testing.T, contract *abi.ABI, address common.Address,
	method string, inputs []any, outputs ...any,
) {
	t.Helper()
	input, err := contract.Pack(method, inputs...)
	require.NoError(t, err)
	output, err := contract.Methods[method].Outputs.Pack(outputs...)
	require.NoError(t, err, method)
	s.calls[publisherRPCCall{address, string(input)}] = output
}

func (s *publisherRPCChain) serveLog(t *testing.T, event abi.Event, address common.Address, block uint64, tx common.Hash,
	index uint, topics []common.Hash, fields ...any,
) {
	t.Helper()
	data, err := event.Inputs.NonIndexed().Pack(fields...)
	require.NoError(t, err, event.Name)
	hash := s.headers[block].Hash()
	s.logs[hash] = types.Log{Address: address, BlockHash: hash, BlockNumber: block, TxHash: tx, Index: index,
		Topics: append([]common.Hash{event.ID}, topics...), Data: data}
}

type publisherRPCMessage struct {
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

type publisherRPCWire struct {
	mu              sync.Mutex
	next            http.Handler
	posts, messages int
	methods         map[string]int
	hashCalls       map[publisherRPCBlock]int
}

func (w *publisherRPCWire) ServeHTTP(resp http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(resp, err.Error(), http.StatusBadRequest)
		return
	}
	var batch []publisherRPCMessage
	if bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")) {
		err = json.Unmarshal(body, &batch)
	} else {
		var message publisherRPCMessage
		err = json.Unmarshal(body, &message)
		batch = []publisherRPCMessage{message}
	}
	if err != nil {
		http.Error(resp, err.Error(), http.StatusBadRequest)
		return
	}
	w.mu.Lock()
	if req.Method == http.MethodPost {
		w.posts++
	}
	w.messages += len(batch)
	for _, message := range batch {
		w.methods[message.Method]++
		if message.Method == "eth_call" && len(message.Params) == 2 {
			var args publisherRPCCallArgs
			var block rpc.BlockNumberOrHash
			if json.Unmarshal(message.Params[0], &args) == nil &&
				json.Unmarshal(message.Params[1], &block) == nil && block.BlockHash != nil {
				w.hashCalls[publisherRPCBlock{args.To, *block.BlockHash}]++
			}
		}
	}
	w.mu.Unlock()
	req.Body = io.NopCloser(bytes.NewReader(body))
	w.next.ServeHTTP(resp, req)
}
