// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/config/auth"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prt"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const (
	collectionPoll        = 250 * time.Millisecond
	collectionEpoch       = 1
	collectionReportInput = "child collection"
	shallowAdvanceHeight  = 22
)

var terminateCollectionNodeAtSuiteEnd bool

const (
	childProxyStarted = "proxy_started"
	childBundleName   = "machine.collect_mcycle_bundle"
	childWitnessName  = "machine.log_send_cmio_response"
)

type collectionTraceEvent struct {
	Kind       string  `json:"kind"`
	PID        int     `json:"pid"`
	Parent     int     `json:"parent"`
	Server     int     `json:"server"`
	Method     string  `json:"method"`
	Height     *int    `json:"height"`
	Target     uint64  `json:"target"`
	StartCycle *uint64 `json:"start_cycle"`
	Sequence   uint64  `json:"sequence"`
	Altered    bool    `json:"altered"`
	Nanos      int64   `json:"nanos"`
}

type collectionProxy struct {
	path  string
	trace string
}

func buildCollectionProxy(t *testing.T) collectionProxy {
	t.Helper()
	dir := t.TempDir()
	executable := filepath.Join(dir, "prt-child-proxy")
	cmd := exec.Command("go", "build", "-o", executable, "./test/tooling/prtchildproxy")
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	return collectionProxy{path: executable, trace: filepath.Join(dir, "emulator.jsonl")}
}

type collectionProxyOptions struct {
	AlterInterior bool    `json:"alter_interior"`
	AlterEnd      bool    `json:"alter_end"`
	HoldAfter     *uint64 `json:"hold_after"`
	AlterSpliceAt *uint64 `json:"alter_splice_at"`
}

func (p collectionProxy) configure(t *testing.T, options collectionProxyOptions) {
	t.Helper()
	p.write(t, map[string]any{
		"alter_interior":  options.AlterInterior,
		"alter_end":       options.AlterEnd,
		"hold_after":      options.HoldAfter,
		"alter_splice_at": options.AlterSpliceAt,
		"trace_starts":    true,
	})
}

// configureBundleHold makes the proxy hold each reply of the root sample
// bundle collection for hold and then release it.
func (p collectionProxy) configureBundleHold(t *testing.T, hold time.Duration) {
	t.Helper()
	p.write(t, map[string]any{"hold_bundle_ms": hold.Milliseconds()})
}

// write stores the proxy settings with the real emulator server and the trace file.
func (p collectionProxy) write(t *testing.T, settings map[string]any) {
	t.Helper()
	server := os.Getenv("CARTESI_JSONRPC_MACHINE")
	if server == "" {
		server = "cartesi-jsonrpc-machine"
	}
	resolved, err := exec.LookPath(server)
	require.NoError(t, err)
	absolute, err := filepath.Abs(resolved)
	require.NoError(t, err)
	settings["server"], settings["trace"] = absolute, p.trace
	raw, err := json.Marshal(settings)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(p.path+".json", raw, 0600))
}

// startNodeWithProxy restarts the managed node with the proxy as its machine
// server. When the test ends, it stops that node, requires that every emulator
// process of the proxy exited, and starts the plain node again.
func startNodeWithProxy(t *testing.T, proxy collectionProxy, extraEnv ...string) {
	t.Helper()
	terminateCollectionNodeAtSuiteEnd = true
	t.Cleanup(func() {
		if sharedNode != nil {
			stopCollectionNode(t)
		}
		proxy.requireProcessesExited(t)
		startSharedNode(t)
	})
	stopCollectionNode(t)
	startSharedNodeWithEnv(t, append(extraEnv, "CARTESI_JSONRPC_MACHINE="+proxy.path)...)
}

func (p collectionProxy) events(t *testing.T) []collectionTraceEvent {
	t.Helper()
	raw, err := os.ReadFile(p.trace)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	// The proxy writes each record with one append. Ignore an incomplete
	// trailing record if it arrives after this particular read.
	end := bytes.LastIndexByte(raw, '\n')
	if end < 0 {
		return nil
	}
	s := bufio.NewScanner(bytes.NewReader(raw[:end+1]))
	var events []collectionTraceEvent
	for s.Scan() {
		var e collectionTraceEvent
		require.NoError(t, json.Unmarshal(s.Bytes(), &e))
		events = append(events, e)
	}
	require.NoError(t, s.Err())
	return events
}

func (p collectionProxy) requireProcessesExited(t *testing.T) {
	t.Helper()
	pids := map[int]bool{}
	for _, e := range p.events(t) {
		switch e.Kind {
		case childProxyStarted, "upstream_started":
			pids[e.PID], pids[e.Server] = true, true
		case "exec_direct":
			pids[e.PID] = true
		}
	}
	for pid := range pids {
		require.Positive(t, pid)
		// The real emulator can finish an in-flight native call before
		// handling SIGTERM. Wait for its guard to reap it.
		require.Eventually(t, func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH },
			30*time.Second, 50*time.Millisecond, "owned emulator process %d must exit", pid)
	}
}

func collectionCalls(events []collectionTraceEvent, kind string) []collectionTraceEvent {
	var calls []collectionTraceEvent
	for _, e := range events {
		if e.Kind == kind && e.Method == "machine.collect_uarch_cycle_root_hashes" &&
			e.Height != nil && *e.Height == int(model.Log2MaxUarchCyclesPerMCycle) {
			calls = append(calls, e)
		}
	}
	return calls
}

type collectionTournament struct {
	address    common.Address
	contract   *itournament.ITournament
	adapter    prt.TournamentAdapter
	descriptor itournament.ITournamentTournamentDescriptor
}

func (c collectionTournament) closes() uint64 {
	return c.descriptor.StartInstant + c.descriptor.Allowance
}

type collectionFixture struct {
	activeChild bool
	longWaits   bool
	t           *testing.T
	r           *require.Assertions
	ctx         context.Context
	client      *ethclient.Client
	dsn         string
	proxy       collectionProxy
	logs        *LogChecker
	name        string
	app         *model.Application
	signer      common.Address
	actors      [2]*bind.TransactOpts
	badState    common.Hash
	begin       common.Hash
	final       common.Hash
	root        collectionTournament
	child       collectionTournament
	local       common.Hash
	join        *types.Transaction
	initial     []collectionTraceEvent
}

func newCollectionFixture(t *testing.T, deadline time.Duration, finalFault bool) *collectionFixture {
	t.Helper()
	return newCollectionFixtureWithProxy(t, deadline, collectionProxyOptions{AlterEnd: finalFault})
}

func newCollectionFixtureWithProxy(t *testing.T, deadline time.Duration, proxyOptions collectionProxyOptions) *collectionFixture {
	t.Helper()
	path := envOrDefault("CARTESI_TEST_REPORT_ECHO_DAPP_PATH", "applications/report-echo-dapp")
	return newCollectionFixtureWithTemplate(t, deadline, proxyOptions, path)
}

func newCollectionFixtureWithTemplate(
	t *testing.T, deadline time.Duration, proxyOptions collectionProxyOptions, path string, extraEnv ...string,
) *collectionFixture {
	t.Helper()
	f, root := prepareCollectionRoot(t, deadline, proxyOptions, path, false, extraEnv...)
	return f.openCollectionChild(root, false)
}

func (f *collectionFixture) openCollectionChild(root common.Hash, fullyActive bool) *collectionFixture {
	f.t.Helper()
	foreignRoot, _ := f.joinEqual(f.root, f.actors[0], f.badState, f.badState)
	pair := itournament.MatchId{CommitmentOne: root, CommitmentTwo: foreignRoot}
	frontier := f.advanceEqualToSeal(f.root, pair, f.badState)
	f.r.Zero(frontier.SegmentStartPosition.Sign())
	f.r.Equal(model.CommitmentSideTwo, frontier.Responder)
	receipt := f.receipt(f.root.contract.SealInnerMatchAndCreateInnerTournament(
		f.actors[0], pair, f.badState, f.badState, f.begin, nil))
	for _, entry := range receipt.Logs {
		event, err := f.root.contract.ParseNewInnerTournament(*entry)
		if err == nil && entry.Address == f.root.address {
			f.r.Equal(crypto.Keccak256Hash(pair.CommitmentOne[:], pair.CommitmentTwo[:]), common.Hash(event.MatchIdHash))
			if fullyActive {
				// A dense Linux input is still running at the end of this child.
				f.r.NotEqual(f.final, common.Hash(event.ContestedFinalStateOne), "the first child must end before the input")
				f.final = common.Hash(event.ContestedFinalStateOne)
				f.activeChild = true
			} else {
				f.r.Equal(f.final, common.Hash(event.ContestedFinalStateOne))
			}
			f.r.Equal(f.badState, common.Hash(event.ContestedFinalStateTwo))
			f.child = f.tournament(event.ChildTournament)
			f.r.Zero(f.child.descriptor.BaseCycle.Sign())
			f.r.Equal(f.begin, common.Hash(f.child.descriptor.InitialHash))
			f.r.NotNil(f.app.PRTRootLog2Step)
			f.r.Equal(*f.app.PRTRootLog2Step, f.child.descriptor.Height)
			f.r.Zero(f.child.descriptor.Log2Stride)
			return f
		}
	}
	f.t.Fatal("parent seal receipt did not contain the child creation")
	return nil
}

func prepareCollectionRoot(
	t *testing.T, deadline time.Duration, proxyOptions collectionProxyOptions, path string, longWaits bool, extraEnv ...string,
) (*collectionFixture, common.Hash) {
	t.Helper()
	f := startCollectionFixture(t, proxyOptions, longWaits, extraEnv...)
	index := f.addCollectionApplication(path, deadline)
	return f, f.finishCollectionDeployment(index, deadline)
}

// longWaits gives the 180-minute test limit and the 150-minute child join wait
// of the release-table dense guest.
func startCollectionFixture(
	t *testing.T, proxyOptions collectionProxyOptions, longWaits bool, extraEnv ...string,
) *collectionFixture {
	t.Helper()
	if !isNodeSelfManaged() {
		t.Skip("child collection needs a test-managed node")
	}
	testLimit := 19 * time.Minute
	if longWaits {
		testLimit = 180 * time.Minute
	}
	ctx, cancel := context.WithTimeout(t.Context(), testLimit)
	t.Cleanup(cancel)
	f := &collectionFixture{t: t, r: require.New(t), ctx: ctx, logs: new(LogChecker), longWaits: longWaits}
	for _, setting := range []string{config.PRT_AUTH_KIND, config.PRT_AUTH_MNEMONIC_ACCOUNT_INDEX} {
		if _, defined := os.LookupEnv(setting); defined {
			continue
		}
		value, declared := config.DeclaredDefault(setting)
		f.r.True(declared, "the test and managed node need the same signer defaults")
		t.Setenv(setting, value)
	}
	f.proxy = buildCollectionProxy(t)
	f.proxy.configure(t, proxyOptions)
	startNodeWithProxy(t, f.proxy, extraEnv...)
	f.logs.StartLogCapture()
	f.logs.SetExpectedLogs(t, anvilBlockOutOfRangeAllowlist)
	t.Cleanup(func() { f.logs.CheckLogs(t) })

	f.client = newIntegrationEthClient(ctx, t)
	t.Cleanup(f.client.Close)
	dsn, err := config.GetDatabaseConnection()
	f.r.NoError(err)
	f.dsn = dsn.Raw()
	chainID, err := f.client.ChainID(ctx)
	f.r.NoError(err)
	node, err := auth.GetPrtTransactOptsFactory(ctx, chainID)
	f.r.NoError(err)
	f.signer = node.From()
	for i, index := range []uint32{passiveActorOneIndex, passiveActorTwoIndex} {
		actor := transactorForMnemonicIndex(ctx, t, f.client, index)
		f.r.NotEqual(f.signer, actor.From)
		f.r.NoError(anvilSetBalance(ctx, actor.From.Hex(), "0x3635c9adc5dea00000"))
		f.actors[i] = actor
	}
	return f
}

func (f *collectionFixture) addCollectionApplication(path string, deadline time.Duration) uint64 {
	f.t.Helper()
	f.deployCollectionApplication(path, deadline)
	return f.sendCollectionInput()
}

func (f *collectionFixture) deployCollectionApplication(path string, deadline time.Duration, extraFlags ...string) {
	f.t.Helper()
	t, ctx := f.t, f.ctx
	f.name = uniqueAppName("prt-child-collection")
	_, err := os.Stat(path)
	f.r.NoError(err, "build the collection fixture machine")
	deployment := append([]string{prtFlag, claimStagingPeriodFlag, "5", terminalFixtureSaltFlag, uniqueSalt()}, extraFlags...)
	if deadline > 0 {
		params := model.ExecutionParameters{
			SnapshotGapInputs:  model.PrtDefaultSnapshotGapInputs,
			AdvanceIncCycles:   1 << canonicalPRTPeriodLog2,
			InspectIncCycles:   1 << canonicalPRTPeriodLog2,
			AdvanceIncDeadline: deadline,
			AdvanceMaxDeadline: deadline,
			InspectIncDeadline: deadline,
			InspectMaxDeadline: deadline,
			LoadDeadline:       5 * time.Minute, StoreDeadline: time.Minute, FastDeadline: 5 * time.Second,
			MaxConcurrentInspects: 1,
		}
		raw, err := json.Marshal(&params)
		f.r.NoError(err)
		paramPath := filepath.Join(t.TempDir(), "execution.json")
		f.r.NoError(os.WriteFile(paramPath, raw, 0600))
		deployment = append(deployment, "--execution-parameters-file", paramPath)
	}
	_, err = deployApplication(ctx, f.name, path, deployment...)
	f.r.NoError(err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		f.r.NoError(disableApplication(ctx, f.name))
	})
}

func (f *collectionFixture) sendCollectionInput() uint64 {
	f.t.Helper()
	index, _, err := sendInput(f.ctx, f.name, collectionReportInput)
	f.r.NoError(err)
	f.r.Zero(index)
	return index
}

func (f *collectionFixture) finishCollectionDeployment(index uint64, deadline time.Duration) common.Hash {
	f.t.Helper()
	f.waitForCollectionInput(index, deadline)
	t, ctx := f.t, f.ctx
	root := waitForTournamentAndCommitment(ctx, t, f.r, f.name, collectionEpoch)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, f.dsn)
	f.r.NoError(err)
	defer repo.Close()
	epoch, err := repo.GetEpoch(ctx, f.name, collectionEpoch)
	f.r.NoError(err)
	f.r.NotNil(epoch.Commitment)
	f.r.NotNil(epoch.MachineHash)
	f.final = *epoch.MachineHash
	f.r.NotEqual(f.badState, f.final)
	f.root = f.tournament(root.Address)
	f.r.Equal(f.begin, common.Hash(f.root.descriptor.InitialHash))
	f.requireStanding(f.root, *epoch.Commitment, f.final)

	reports, err := readReports(ctx, f.name)
	f.r.NoError(err)
	var actual [][]byte
	for _, report := range reports.Data {
		if report.EpochIndex == collectionEpoch {
			actual = append(actual, report.RawData)
		}
	}
	f.r.Equal([][]byte{[]byte(collectionReportInput)}, actual)
	return *epoch.Commitment
}

func (f *collectionFixture) waitForCollectionInput(index uint64, deadline time.Duration) {
	f.t.Helper()
	t, ctx := f.t, f.ctx
	fixtureStart := time.Now()

	// Accelerate only the empty deployment epoch. The contested epoch and
	// all child tournament clocks run with interval mining.
	finalizePrtEpoch(ctx, t, f.r, f.client, f.name, 0)
	t.Logf("empty deployment epoch prepared in %s", time.Since(fixtureStart))
	input, err := waitForInputProcessed(ctx, t, f.name, index)
	f.r.NoError(err)
	f.r.Equal(model.InputCompletionStatus_Accepted, input.Status)
	f.r.EqualValues(collectionEpoch, input.EpochIndex)

	repo, err := factory.NewRepositoryFromConnectionString(ctx, f.dsn)
	f.r.NoError(err)
	defer repo.Close()
	f.app, err = repo.GetApplication(ctx, f.name)
	f.r.NoError(err)
	f.r.NotNil(f.app)
	if deadline > 0 {
		f.r.Equal(deadline, f.app.ExecutionParameters.AdvanceMaxDeadline)
	}
	empty, err := repo.GetEpoch(ctx, f.name, 0)
	f.r.NoError(err)
	f.r.NotNil(empty.MachineHash)
	f.begin = *empty.MachineHash
	f.badState = f.begin
}

func (f *collectionFixture) tournament(address common.Address) collectionTournament {
	f.t.Helper()
	contract, err := itournament.NewITournament(address, f.client)
	f.r.NoError(err)
	adapter, err := prt.NewITournamentAdapter(address, f.client)
	f.r.NoError(err)
	descriptor, err := contract.TournamentDescriptor(&bind.CallOpts{Context: f.ctx})
	f.r.NoError(err)
	f.r.Greater(descriptor.StartInstant+descriptor.Allowance, descriptor.StartInstant)
	return collectionTournament{address: address, contract: contract, adapter: adapter, descriptor: descriptor}
}

func (f *collectionFixture) head() uint64 {
	f.t.Helper()
	head, err := f.client.BlockNumber(f.ctx)
	f.r.NoError(err)
	return head
}

func (f *collectionFixture) receipt(tx *types.Transaction, err error) *types.Receipt {
	f.t.Helper()
	f.r.NoError(err)
	f.r.NotNil(tx)
	ctx, cancel := context.WithTimeout(f.ctx, time.Minute)
	defer cancel()
	receipt := waitReceipt(ctx, f.t, f.client, tx)
	f.r.EqualValues(types.ReceiptStatusSuccessful, receipt.Status)
	return receipt
}

func (f *collectionFixture) requireStanding(tournament collectionTournament, commitment, state common.Hash) {
	f.t.Helper()
	standing, err := tournament.contract.CommitmentStanding(&bind.CallOpts{Context: f.ctx}, commitment)
	f.r.NoError(err)
	f.r.True(standing.Joined)
	f.r.Equal(f.signer, standing.Claimer)
	f.r.Equal(state, common.Hash(standing.FinalState))
}

func (f *collectionFixture) joinEqual(
	tournament collectionTournament, actor *bind.TransactOpts, leaf, last common.Hash,
) (common.Hash, *types.Receipt) {
	f.t.Helper()
	tree, err := newSparseDisputeCommitment(tournament.descriptor.Height, leaf, last)
	f.r.NoError(err)
	left, right, err := tree.rightmostChildren(tournament.descriptor.Height)
	f.r.NoError(err)
	final, proof, err := tree.proof(tree.leafCount() - 1)
	f.r.NoError(err)
	return tree.root(), f.joinTree(tournament, actor, final, proof, left, right)
}

func (f *collectionFixture) joinTree(
	tournament collectionTournament, actor *bind.TransactOpts, final common.Hash,
	proof [][32]byte, left, right common.Hash,
) *types.Receipt {
	f.t.Helper()
	bond, err := tournament.contract.BondValue(&bind.CallOpts{Context: f.ctx})
	f.r.NoError(err)
	opts := *actor
	opts.Value = bond
	return f.receipt(tournament.contract.JoinTournament(&opts, final, proof, left, right))
}

func (f *collectionFixture) poll(label string, limit time.Duration, fn func() (bool, error)) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, limit)
	defer cancel()
	f.r.NoError(pollUntil(ctx, collectionPoll, fn), "%s (head=%d)", label, f.head())
}

func (f *collectionFixture) snapshot(tournament collectionTournament, id itournament.MatchId) (prt.ObservedMatchSnapshot, error) {
	// A completed block avoids reading the interval-mining block in flight.
	head, err := f.client.BlockNumber(f.ctx)
	if err != nil {
		return prt.ObservedMatchSnapshot{}, err
	}
	return tournament.adapter.MatchSnapshot(&bind.CallOpts{
		Context: f.ctx, BlockNumber: new(big.Int).SetUint64(head - 1),
	}, id.CommitmentOne, id.CommitmentTwo)
}

func (f *collectionFixture) advanceEqual(
	tournament collectionTournament, id itournament.MatchId,
	view *prt.BisectingMatch, seed common.Hash,
) *types.Receipt {
	f.t.Helper()
	f.r.Greater(view.CurrentHeight, uint64(1))
	half := model.RepeatedStateHashRoot(seed, view.CurrentHeight-1)
	f.r.Equal(view.RevealingParent, crypto.Keccak256Hash(half[:], half[:]))
	quarter := model.RepeatedStateHashRoot(seed, view.CurrentHeight-2)
	return f.receipt(tournament.contract.AdvanceMatch(f.actors[0], id, half, half, quarter, quarter))
}

func (f *collectionFixture) advanceEqualToSeal(
	tournament collectionTournament, id itournament.MatchId, seed common.Hash,
) *prt.ReadyToSealMatch {
	f.t.Helper()
	return f.advanceEqualToSealWithin(tournament, id, seed, 3*time.Minute)
}

func (f *collectionFixture) advanceEqualToSealWithin(
	tournament collectionTournament, id itournament.MatchId, seed common.Hash, timeout time.Duration,
) *prt.ReadyToSealMatch {
	f.t.Helper()
	var ready *prt.ReadyToSealMatch
	var lastMove uint64
	f.poll("bisection reaches its final pair", timeout, func() (bool, error) {
		if f.head() <= lastMove {
			return false, nil
		}
		view, err := f.snapshot(tournament, id)
		if err != nil {
			return false, err
		}
		if view.ReadyToSeal != nil {
			ready = view.ReadyToSeal
			return true, nil
		}
		if front := view.Bisecting; front != nil && front.Responder == model.CommitmentSideTwo {
			lastMove = f.advanceEqual(tournament, id, front, seed).BlockNumber.Uint64() + 1
		}
		return false, nil
	})
	return ready
}

func (f *collectionFixture) addError(condition string, address common.Address, fields string, required bool) {
	f.t.Helper()
	key := regexp.QuoteMeta("condition=" + condition)
	target := regexp.QuoteMeta(address.Hex())
	pattern := `(?i)(?:` + key + `.*` + target + `|` + target + `.*` + key + `)`
	if fields != "" {
		pattern += `.*` + fields
	}
	expected := ExpectedLog{Pattern: regexp.MustCompile(pattern), Level: LevelError, Required: required,
		Reason: "the fixture observes this dispute condition"}
	f.logs.SetExpectedLogs(f.t, append(f.logs.expectedLogs, expected)...)
}

func (f *collectionFixture) scanLog(from int64, conditions ...string) []string {
	f.t.Helper()
	return f.scanTournamentLog(from, f.child.address, conditions...)
}

func (f *collectionFixture) scanTournamentLog(from int64, tournament common.Address, conditions ...string) []string {
	f.t.Helper()
	path := os.Getenv("CARTESI_TEST_NODE_LOG_FILE")
	//nolint:gosec // This is the managed node log set by TestMain.
	raw, err := os.ReadFile(path)
	f.r.NoError(err)
	f.r.LessOrEqual(from, int64(len(raw)))
	var matches []string
	for _, line := range strings.Split(string(raw[from:]), "\n") {
		line = stripANSI(line)
		if !strings.Contains(strings.ToLower(line), strings.ToLower(tournament.Hex())) {
			continue
		}
		all := true
		for _, field := range conditions {
			all = all && strings.Contains(strings.ToLower(line), strings.ToLower(field))
		}
		if all {
			matches = append(matches, line)
		}
	}
	return matches
}

func (f *collectionFixture) logOffset() int64 {
	f.t.Helper()
	//nolint:gosec // This is the managed node log set by TestMain.
	info, err := os.Stat(os.Getenv("CARTESI_TEST_NODE_LOG_FILE"))
	f.r.NoError(err)
	return info.Size()
}

func (f *collectionFixture) nodeTx(
	tournament collectionTournament, method string, id *itournament.MatchId, from, to uint64,
) (*types.Transaction, *types.Receipt, error) {
	abi, err := itournament.ITournamentMetaData.GetAbi()
	if err != nil {
		return nil, nil, err
	}
	selector := abi.Methods[method].ID
	for number := from; number <= to; number++ {
		block, err := f.client.BlockByNumber(f.ctx, new(big.Int).SetUint64(number))
		if err != nil {
			return nil, nil, err
		}
		for _, tx := range block.Transactions() {
			if tx.To() == nil || *tx.To() != tournament.address || !bytes.HasPrefix(tx.Data(), selector) {
				continue
			}
			if id != nil && (len(tx.Data()) < 68 || !bytes.Equal(tx.Data()[4:36], id.CommitmentOne[:]) ||
				!bytes.Equal(tx.Data()[36:68], id.CommitmentTwo[:])) {
				continue
			}
			sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
			if err != nil {
				return nil, nil, err
			}
			if sender == f.signer {
				receipt, err := f.client.TransactionReceipt(f.ctx, tx.Hash())
				return tx, receipt, err
			}
		}
	}
	return nil, nil, nil
}

func (f *collectionFixture) waitNodeTx(
	tournament collectionTournament, method string, id *itournament.MatchId, from uint64, limit time.Duration,
) (*types.Transaction, *types.Receipt) {
	f.t.Helper()
	var tx *types.Transaction
	var receipt *types.Receipt
	f.poll("signed "+method, limit, func() (bool, error) {
		head := f.head()
		var err error
		tx, receipt, err = f.nodeTx(tournament, method, id, from, head)
		from = head + 1
		return tx != nil, err
	})
	f.r.EqualValues(types.ReceiptStatusSuccessful, receipt.Status)
	return tx, receipt
}

func (f *collectionFixture) waitLocalChildJoin() uint64 {
	f.t.Helper()
	budget := 8 * time.Minute
	if f.longWaits {
		budget = 150 * time.Minute
	}
	tx, receipt := f.waitNodeTx(f.child, "joinTournament", nil, f.child.descriptor.StartInstant, budget)
	f.r.Less(receipt.BlockNumber.Uint64(), f.child.closes())
	var seen bool
	for _, entry := range receipt.Logs {
		event, err := f.child.contract.ParseCommitmentJoined(*entry)
		if err == nil && entry.Address == f.child.address {
			f.r.Equal(f.final, common.Hash(event.FinalStateHash))
			f.r.Equal(f.signer, event.Submitter)
			f.local = event.Commitment
			seen = true
		}
	}
	f.r.True(seen, "local join must emit a commitment event")
	f.join = tx
	f.requireStanding(f.child, f.local, f.final)
	f.requireStoredOpening()
	return receipt.BlockNumber.Uint64()
}

func (f *collectionFixture) joinLocal() {
	f.t.Helper()
	started := time.Now()
	block := f.waitLocalChildJoin()
	trace := f.proxy.events(f.t)
	f.initial = collectionCalls(trace, "finished")
	f.r.Greater(len(f.initial), 1, "report echo must span more than one aggregate call")
	starts := collectionCalls(trace, "started")
	f.r.Equal(collectionTargets(f.initial), collectionTargets(starts), "the first collection records every call start")
	for i, e := range f.initial {
		f.r.Equal(f.initial[0].PID, e.PID, "the first collection must run in one process")
		f.r.Equal(e.PID, starts[i].PID)
		f.r.False(e.Altered)
	}
	f.t.Logf("child joined in %s with %d aggregate RPCs and %d blocks left",
		time.Since(started), len(f.initial), f.child.closes()-block)
}

func (f *collectionFixture) countStored() (headers, chunks int) {
	f.t.Helper()
	conn, err := pgx.Connect(f.ctx, f.dsn)
	f.r.NoError(err)
	defer conn.Close(f.ctx)
	args := []any{f.app.ID, collectionEpoch, f.child.descriptor.BaseCycle.String()}
	const match = `WHERE application_id=$1 AND epoch_index=$2 AND base_cycle=$3::text::numeric`
	err = conn.QueryRow(f.ctx, `SELECT
		(SELECT count(*) FROM prt_child_opening `+match+`),
		(SELECT count(*) FROM prt_child_period_chunk `+match+`)`, args...).Scan(&headers, &chunks)
	f.r.NoError(err)
	return headers, chunks
}

func (f *collectionFixture) requireStoredOpening() {
	f.t.Helper()
	conn, err := pgx.Connect(f.ctx, f.dsn)
	f.r.NoError(err)
	defer conn.Close(f.ctx)
	var root, initial, final []byte
	var bytesStored int
	err = conn.QueryRow(f.ctx, `
		SELECT h.root::bytea, h.initial_hash::bytea, h.final_state_hash::bytea,
		       sum(octet_length(c.periods))
		FROM prt_child_opening h
		JOIN prt_child_period_chunk c USING (application_id,epoch_index,base_cycle,attempt)
		WHERE h.application_id=$1 AND h.epoch_index=$2 AND h.base_cycle=$3::text::numeric
		GROUP BY h.root,h.initial_hash,h.final_state_hash`,
		f.app.ID, collectionEpoch, f.child.descriptor.BaseCycle.String()).Scan(&root, &initial, &final, &bytesStored)
	f.r.NoError(err)
	f.r.Equal(f.local[:], root)
	f.r.Equal(f.child.descriptor.InitialHash[:], initial)
	f.r.Equal(f.final[:], final)
	periods := 1 << (f.child.descriptor.Height - model.Log2MaxUarchCyclesPerMCycle)
	f.r.Equal(periods*common.HashLength, bytesStored, "all period roots must be durable when the join is observed")
}

func (f *collectionFixture) corruptRow() []byte {
	f.t.Helper()
	conn, err := pgx.Connect(f.ctx, f.dsn)
	f.r.NoError(err)
	defer conn.Close(f.ctx)
	tx, err := conn.Begin(f.ctx)
	f.r.NoError(err)
	defer func() { _ = tx.Rollback(f.ctx) }()
	var periods, span, endHash []byte
	var attempt int32
	var session string
	args := []any{f.app.ID, collectionEpoch, f.child.descriptor.BaseCycle.String()}
	err = tx.QueryRow(f.ctx, `
		DELETE FROM prt_child_period_chunk c USING prt_child_opening h
		WHERE h.application_id=$1 AND h.epoch_index=$2 AND h.base_cycle=$3::text::numeric
		  AND (c.application_id,c.epoch_index,c.base_cycle,c.attempt) =
		      (h.application_id,h.epoch_index,h.base_cycle,h.attempt) AND c.chunk_index=0
		RETURNING c.attempt,c.session::text,c.periods,c.span_root::bytea,c.end_state_hash::bytea`,
		args...).Scan(&attempt, &session, &periods, &span, &endHash)
	f.r.NoError(err)
	f.r.Greater(len(periods), 3*common.HashLength)
	periods[common.HashLength] ^= 1
	_, err = tx.Exec(f.ctx, `
		INSERT INTO prt_child_period_chunk
		    (application_id,epoch_index,base_cycle,attempt,session,chunk_index,periods,span_root,end_state_hash)
		VALUES ($1,$2,$3::text::numeric,$4,$5::text::uuid,0,$6,$7::bytea,$8::bytea)`,
		append(args, attempt, session, periods, span, endHash)...)
	f.r.NoError(err)
	f.r.NoError(tx.Commit(f.ctx))
	return periods
}

func (f *collectionFixture) requireRow(periods []byte) {
	f.t.Helper()
	f.requireStoredOpening()
	conn, err := pgx.Connect(f.ctx, f.dsn)
	f.r.NoError(err)
	defer conn.Close(f.ctx)
	var actual []byte
	err = conn.QueryRow(f.ctx, `
		SELECT c.periods FROM prt_child_opening h
		JOIN prt_child_period_chunk c USING (application_id,epoch_index,base_cycle,attempt)
		WHERE h.application_id=$1 AND h.epoch_index=$2 AND h.base_cycle=$3::text::numeric AND c.chunk_index=0`,
		f.app.ID, collectionEpoch, f.child.descriptor.BaseCycle.String()).Scan(&actual)
	f.r.NoError(err)
	f.r.Equal(periods, actual, "replay must leave the damaged durable row unchanged")
}

func stopCollectionNode(t *testing.T) {
	t.Helper()
	require.NoError(t, terminateCollectionNode(sharedNode))
	sharedNode = nil
}

func terminateCollectionNode(handle nodeHandle) error {
	var processes []*nodeSubprocess
	var tty, log *os.File
	switch node := handle.(type) {
	case *nodeProcess:
		processes = []*nodeSubprocess{node.nodeSubprocess, node.tail}
		tty, log = node.tty, node.logFile
	case *multiNode:
		processes = append(append([]*nodeSubprocess(nil), node.procs...), node.tail)
		tty, log = node.tty, node.logFile
	default:
		return fmt.Errorf("cannot stop unknown managed node %T", handle)
	}
	var errs []error
	for _, process := range processes {
		if process == nil || process.isDone() {
			continue
		}
		if err := process.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			errs = append(errs, fmt.Errorf("signal %s: %w", process.name, err))
		}
	}
	deadline := time.Now().Add(30 * time.Second)
	for _, process := range processes {
		if process != nil && !process.wait(max(0, time.Until(deadline))) {
			errs = append(errs, fmt.Errorf("%s did not exit after SIGTERM", process.name))
		}
	}
	if tty != nil {
		errs = append(errs, tty.Close())
	}
	errs = append(errs, log.Close())
	return errors.Join(errs...)
}

func collectionProcess(t *testing.T) *os.Process {
	t.Helper()
	switch node := sharedNode.(type) {
	case *nodeProcess:
		return node.cmd.Process
	case *multiNode:
		for _, process := range node.procs {
			if process.name == "cartesi-rollups-prt" {
				return process.cmd.Process
			}
		}
	}
	t.Fatalf("test-managed PRT process unavailable in %T", sharedNode)
	return nil
}

func (f *collectionFixture) requireNoMove(method string, id *itournament.MatchId, from uint64) {
	f.t.Helper()
	tx, _, err := f.nodeTx(f.child, method, id, from, f.head())
	f.r.NoError(err)
	f.r.Nil(tx, "unexpected %s from node signer", method)
}
