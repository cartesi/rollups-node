// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

// The machine calls of the node's defense that run guest code have no
// wall-clock limit, and the replay of accepted inputs does not apply the
// per-input limits of the current execution parameters. The tests below play
// one root dispute in which the node must replay an accepted input to open a
// sample bundle, after a change that a limit on that work could not survive.

// TestPrtDisputeReplayIgnoresReducedAdvanceLimits sets, after the node joined,
// a per-input limit below the work of input 0, which the node accepted before.
// The node must still replay input 0 in its defense and win.
func TestPrtDisputeReplayIgnoresReducedAdvanceLimits(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("the dispute needs a test-managed node that plays the game")
	}
	t.Run("advance_max_cycles", func(t *testing.T) {
		playReplayedPrefixDispute(t, func(p *replayedPrefixDispute) (string, string) {
			// 90 % of the mcycles of input 0.
			value := p.span - p.span/10
			p.r.Positive(value)
			p.r.Less(value, p.span, "the new limit must stop the replay of input 0")
			return "advance_max_cycles", strconv.FormatUint(value, 10)
		})
	})
	t.Run("advance_max_deadline", func(t *testing.T) {
		playReplayedPrefixDispute(t, func(p *replayedPrefixDispute) (string, string) {
			p.r.Greater(p.elapsed, time.Millisecond, "the new limit must stop the replay of input 0")
			return "advance_max_deadline", "1ms"
		})
	})
}

// TestPrtDisputeWaitsForHeldBundleReply holds each reply of the root sample
// bundle collection for longer than the increments of one bundle take at the
// configured advance_inc_deadline, ceil(2^24 / advance_inc_cycles) x
// advance_inc_deadline. A collection limit taken from the advance parameters
// would expire. The node must wait for the reply and win.
func TestPrtDisputeWaitsForHeldBundleReply(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("the proxy needs a test-managed node")
	}
	const hold = 10 * time.Second
	const incDeadline = 500 * time.Millisecond
	proxy := buildCollectionProxy(t)
	proxy.configureBundleHold(t, hold)
	startNodeWithProxy(t, proxy)
	playReplayedPrefixDispute(t, func(p *replayedPrefixDispute) (string, string) {
		// The increments of one bundle take increments x incDeadline. That is
		// shorter than the hold when increments is less than hold / incDeadline.
		const bundleCycles = uint64(1) << (model.Log2MCycleComputationHashPeriod + model.Log2StateHashesPerEntry)
		step := p.app.ExecutionParameters.AdvanceIncCycles
		increments := (bundleCycles + step - 1) / step
		p.r.Less(increments, uint64(hold/incDeadline), "the hold must outlast the increments of one bundle")
		t.Logf("one bundle: %d increments of %s; hold: %s", increments, incDeadline, hold)
		return "advance_inc_deadline", incDeadline.String()
	})
	var held, finished, failed int
	for _, e := range proxy.events(t) {
		if e.Method != "machine.collect_mcycle_bundle" {
			continue
		}
		switch e.Kind {
		case "bundle_reply_held":
			held++
		case "finished":
			finished++
			require.GreaterOrEqual(t, time.Duration(e.Nanos), hold, "the proxy must release each reply after the hold")
		case "failed":
			failed++
		}
	}
	t.Logf("bundle replies: %d held, %d delivered, %d abandoned by the client", held, finished, failed)
	require.Positive(t, finished, "the node must receive at least one held bundle reply")
	require.Zero(t, failed, "the node must not give up a held bundle reply")
}

// replayedPrefixDispute is a root dispute in epoch 1, which holds two accepted
// inputs. The rival shares the node's leaves up to the middle leaf of the first
// sample bundle of input 1 and claims one other state from there to the end of
// the tree. Input 1 yields in the first half of that bundle. So the agree state
// is the state after input 1, and the child, which starts there, does not
// change: its collection is short. The first half of the bundle holds the run
// of input 1, so the node must open the bundle with a machine to reveal the
// children of its root. A bundle of copies of one state needs no machine.
// Epoch 1 has no snapshot inside it, so each opening, also of the child and of
// the leaf proof, loads the template and replays input 0.
type replayedPrefixDispute struct {
	*activeDispute
	app     *model.Application
	inputs  []*model.Input
	span    uint64        // the mcycles of input 0, measured by the test from the template
	elapsed time.Duration // the time of the Advance call of that measurement
	log     *nodeLogFollower
}

// playReplayedPrefixDispute plays the dispute to the node's win. After the
// node joined the root and before the rival joins, the operator sets the
// execution parameter that change returns, with the CLI.
func playReplayedPrefixDispute(t *testing.T, change func(*replayedPrefixDispute) (parameter, value string)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Minute)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	var logs LogChecker
	logs.StartLogCapture()
	logs.SetExpectedLogs(t, prtBlockOutOfRangeAllowlist)
	t.Cleanup(func() { logs.CheckLogs(t) })

	// 1. Epoch 0 is accepted; epoch 1 holds the accepted inputs 0 and 1.
	d, app, inputs := prepareActiveDisputeInputs(ctx, t, client, envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp"),
		model.DefaultBlock_Latest,
		"replayed prefix input zero", "replayed prefix input one")
	d.r.Zero(d.epoch.InputIndexLowerBound)
	d.r.Equal(uint64(2), d.epoch.InputIndexUpperBound, "epoch 1 must hold inputs 0 and 1")
	for i, input := range inputs {
		d.r.Equal(model.InputCompletionStatus_Accepted, input.Status, "input %d", i)
		d.r.Equal(uint64(1), input.EpochIndex, "input %d", i)
		d.r.NotNil(input.MachineHash, "input %d", i)
	}
	d.r.Equal(*inputs[1].MachineHash, *d.epoch.MachineHash, "input 1 ends epoch 1")
	p := &replayedPrefixDispute{activeDispute: d, app: app, inputs: inputs, log: newNodeLogFollower(t, d.appAddress)}
	// The divergence is the middle leaf of the first sample bundle of input 1.
	const bundle = 0
	entryLeaves := uint64(1) << model.Log2StateHashesPerEntry
	inputLeaves := uint64(1) << model.Log2InputComputationHashLeafCount
	bundleStart := inputLeaves + bundle*entryLeaves
	divergence := bundleStart + entryLeaves/2
	var leaves []common.Hash
	p.span, p.elapsed, leaves = runTemplatePrefix(ctx, t, app, d.start, inputs, bundle)
	t.Logf("input 0 runs %d mcycles from the template in %s", p.span, p.elapsed)
	d.r.NotEqual(*inputs[1].MachineHash, leaves[0],
		"the bundle must hold the run of input 1, or the node opens it with no machine")

	// 2. The node's tree from its stored state hashes, with the leaves that the
	// test read for the bundle, must give its commitment. The rival tree keeps
	// the node's runs before the divergence and holds its own state after it.
	const height = model.Log2EpochComputationHashLeafCount
	rows := listEpochStateHashes(ctx, t, app.ID, d.epoch.Index)
	nodeRuns := append(inputLeafRuns(d.r, rows, inputs[0], 0), inputLeafRuns(d.r, rows, inputs[1], inputLeaves)...)
	nodeRuns = append(nodeRuns, leafRun{start: 2 * inputLeaves, end: 1 << height, hash: *d.epoch.MachineHash})
	nodeRuns = openEntryRuns(d.r, nodeRuns, bundleStart, leaves)
	nodeTree := &leafRunTree{r: d.r, height: height, runs: nodeRuns}
	d.r.Equal(*d.epoch.Commitment, nodeTree.node(0, height), "the stored state hashes must give the node's commitment")
	d.r.Equal(*inputs[1].MachineHash, nodeTree.node(divergence-1, 0), "input 1 must end before the divergence")
	d.state = crypto.Keccak256Hash([]byte("replayed prefix rival state"))
	rivalRuns := append(runsBefore(d.r, nodeRuns, divergence), leafRun{start: divergence, end: 1 << height, hash: d.state})
	rival := &runRivalTree{tree: &leafRunTree{r: d.r, height: height, runs: rivalRuns}, divergence: divergence}

	// 3. The node joins the root of epoch 1. Then the operator changes one parameter.
	rootAddress := *d.epoch.TournamentAddress
	root, err := itournament.NewITournament(rootAddress, client)
	d.r.NoError(err)
	d.waitNodeJoined(root, *d.epoch.Commitment)
	parameter, value := change(p)
	out, err := runCLI(ctx, "app", "execution-parameters", "set", d.appName, parameter, value)
	d.r.NoError(err, "operator command: %s", out)
	stored, err := runCLI(ctx, "app", "execution-parameters", "get", d.appName, parameter)
	d.r.NoError(err)
	d.r.Equal(value, strings.TrimSpace(stored), "the node must store the operator's %s", parameter)
	t.Logf("operator command: cartesi-rollups-cli app execution-parameters set %s %s %s", d.appName, parameter, value)

	// 4. The rival joins and plays the root match to the seal. The agree state
	// is the state after input 1.
	rivalRoot := rivalJoin(d.passiveDisputeFixture, root, d.rival, rival)
	id := d.matchWithNodeFirst(rootAddress, *d.epoch.Commitment, rivalRoot)
	logs.SetExpectedLogs(t, d.leafDisputeExpectedLogs(rootAddress, rivalRoot)...)
	setAnvilIntervalMining(ctx, t, 1)
	guard := func(int) bool {
		p.requireNoPreparationFailure()
		return false
	}
	d.rivalPlay(root, rootAddress, id, true, rival, guard)
	view := d.matchView(rootAddress, id)
	d.r.Equal(model.MatchPhaseSealed, view.Phase, "the root match must be sealed")
	d.r.NotNil(view.Sealed)
	d.r.True(view.Sealed.DivergencePosition.IsUint64())
	d.r.Equal(divergence, view.Sealed.DivergencePosition.Uint64(), "the divergence must be the rival's first own leaf")
	d.r.Equal(*inputs[1].MachineHash, view.Sealed.AgreeState, "the agree state must be the state after input 1")
	childAddress := d.childOf(root, id)
	child, err := itournament.NewITournament(childAddress, client)
	d.r.NoError(err)
	childDescriptor, err := child.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.Equal(*inputs[1].MachineHash, common.Hash(childDescriptor.InitialHash), "the child must start after input 1")

	// 5. The node collects the child and joins it.
	var nodeChild common.Hash
	joinCtx, joinCancel := context.WithTimeout(ctx, 5*time.Minute)
	defer joinCancel()
	d.r.NoError(pollUntil(joinCtx, passiveObserverPoll, func() (bool, error) {
		p.requireNoPreparationFailure()
		standing, err := child.TournamentStanding(&bind.CallOpts{Context: joinCtx})
		if err != nil {
			return false, err
		}
		if standing.HasCandidate {
			nodeChild = common.Hash(standing.Candidate)
		}
		return nodeChild != (common.Hash{}), nil
	}), "the node must join the child tournament")

	// 6. The rival joins the child with equal leaves of its state, and the node
	// wins the leaf match with the step proof from the state after input 1.
	childJoinFrom, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	childTree := newEqualRivalTree(d.r, d.state, *inputs[1].MachineHash, model.Log2RootTournamentStride)
	rivalChild := rivalJoin(d.passiveDisputeFixture, child, d.rival, childTree)
	childID := d.matchWithNodeFirst(childAddress, nodeChild, rivalChild)
	d.rivalPlay(child, childAddress, childID, false, childTree, guard)

	// 7. The node wins the root, and the chain accepts epoch 1 with its result.
	d.finishWonLeafDispute(root, rootAddress, id, child, childAddress, childJoinFrom)
	d.requireAcceptedEpochRoots()

	// 8. The node replayed input 0 from the template with the changed parameter
	// in force, and it opened the bundle of input 1 with no failure.
	p.requireNoPreparationFailure()
	replays := p.log.matching("dispute preparation", "phase=prefix_replay", "target_input=1 ",
		"boundary_position=0 input_distance=1 error=<nil>")
	bundles := p.log.matching("dispute preparation", "phase=disputed_input",
		"input=1 bundle="+strconv.Itoa(bundle)+" error=<nil>")
	for _, line := range append(replays, bundles...) {
		t.Logf("node: %s", line)
	}
	d.r.NotEmpty(replays, "the node must replay input 0 from the template")
	d.r.NotEmpty(bundles, "the node must open the sample bundle of input 1 at the divergence")
	stored, err = runCLI(ctx, "app", "execution-parameters", "get", d.appName, parameter)
	d.r.NoError(err)
	d.r.Equal(value, strings.TrimSpace(stored), "the operator's %s must stay in force for the whole dispute", parameter)
}

// preparationResult matches the line that ends each phase of a dispute
// preparation. Its error field gives the result of the phase. The level, and at
// DEBUG the source of the line, come before the message, so the pattern starts
// at the message. Other lines of the node also name a preparation, for example
// the prt_replay_queued warning of a preparation that waits for the replay slot;
// their messages start with "PRT dispute preparation".
var preparationResult = regexp.MustCompile(`Dispute preparation \w+=`)

// requireNoPreparationFailure fails the test at the first dispute preparation
// of the application that ends with an error other than a cancellation, and
// at the first prt_replay_failed alert of the application. A wait for the
// replay slot is not a failure.
func (p *replayedPrefixDispute) requireNoPreparationFailure() {
	p.t.Helper()
	for _, line := range p.log.read() {
		lower := strings.ToLower(line)
		failed := strings.Contains(lower, "condition=prt_replay_failed") ||
			preparationResult.MatchString(line) && !strings.Contains(lower, "error=<nil>") &&
				!strings.Contains(lower, "context canceled")
		p.r.False(failed, "the node must prepare each dispute move without a failure: %s", line)
	}
}

// runTemplatePrefix runs input 0 on a machine loaded from the template and
// returns its mcycles and the time of the Advance call. The run must give the
// stored state of input 0, so it is the run that the node replays. Then it
// reads the leaves of one sample bundle of input 1 on that machine, as the
// node opens that bundle.
func runTemplatePrefix(
	ctx context.Context, t *testing.T, app *model.Application, start common.Hash, inputs []*model.Input, bundle uint64,
) (uint64, time.Duration, []common.Hash) {
	t.Helper()
	input := inputs[0]
	cfg := machine.DefaultConfig(app.TemplateURI)
	cfg.ExecutionParameters = app.ExecutionParameters
	var backend machine.Backend
	cfg.BackendFactoryFn = func(address string, timeout time.Duration) (machine.Backend, string, uint32, error) {
		created, bound, pid, err := machine.DefaultBackendFactory(address, timeout)
		backend = created
		return created, bound, pid, err
	}
	runtime, err := machine.Load(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), cfg)
	require.NoError(t, err)
	defer func() { require.NoError(t, runtime.Close()) }()
	require.NotNil(t, backend)
	before, err := backend.ReadMCycle(cfg.ExecutionParameters.FastDeadline)
	require.NoError(t, err)
	started := time.Now()
	result, err := runtime.Advance(ctx, input.RawData, machine.Hash(start), false)
	elapsed := time.Since(started)
	require.NoError(t, err)
	require.Equal(t, machine.CompletionStatusAccepted, result.Status)
	after, err := backend.ReadMCycle(cfg.ExecutionParameters.FastDeadline)
	require.NoError(t, err)
	hash, err := runtime.Hash(ctx)
	require.NoError(t, err)
	require.Equal(t, *input.MachineHash, common.Hash(hash), "the run must give the stored state of input %d", input.Index)
	require.Greater(t, after, before)
	samples, err := machine.ReadDisputeSamples(ctx, runtime, inputs[1].RawData, hash, bundle,
		model.Log2MCycleComputationHashPeriod, int32(model.Log2StateHashesPerEntry))
	require.NoError(t, err)
	leaves := make([]common.Hash, 0, len(samples))
	for _, sample := range samples {
		leaves = append(leaves, common.Hash(sample))
	}
	return after - before, elapsed, leaves
}

// listEpochStateHashes reads every stored state hash row of one epoch.
func listEpochStateHashes(ctx context.Context, t *testing.T, appID int64, epoch uint64) []model.EpochStateHash {
	t.Helper()
	dsn, err := config.GetDatabaseConnection()
	require.NoError(t, err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	require.NoError(t, err)
	defer repo.Close()
	var rows []model.EpochStateHash
	var cursor *uint64
	for {
		page, err := repo.ListEpochStateHashes(ctx, appID, epoch, cursor, repository.MaxStateHashPageSize)
		require.NoError(t, err)
		rows = append(rows, page...)
		if uint64(len(page)) < repository.MaxStateHashPageSize {
			return rows
		}
		last := page[len(page)-1].Index
		cursor = &last
	}
}

// leafRun covers the leaves [start, end) of a computation-hash tree with equal
// subtrees of 2^level leaves whose root is hash. At level 0 every leaf is hash,
// so every node inside the run is known. A run at a higher level is a stored
// sample entry: the run does not know the nodes below that level.
type leafRun struct {
	start, end uint64
	level      uint64
	hash       common.Hash
}

// inputLeafRuns gives the runs of one input from its stored state hash rows,
// from the leaf first. A row equal to the final-state entry of the input holds
// copies of the input's final state; another row holds sample entries.
func inputLeafRuns(r *require.Assertions, rows []model.EpochStateHash, input *model.Input, first uint64) []leafRun {
	const entryLeaves = uint64(1) << model.Log2StateHashesPerEntry
	padding := model.FinalStateEntry(*input.MachineHash)
	var runs []leafRun
	var entries uint64
	position := first
	for _, row := range rows {
		if row.InputIndex != input.Index {
			continue
		}
		run := leafRun{start: position, end: position + row.Repetitions*entryLeaves,
			level: model.Log2StateHashesPerEntry, hash: row.MachineHash}
		if row.MachineHash == padding {
			run.level, run.hash = 0, *input.MachineHash
		}
		runs = append(runs, run)
		position, entries = run.end, entries+row.Repetitions
	}
	r.Equal(model.InputHashCollectionCapacity, entries, "the rows of input %d must fill its span", input.Index)
	return runs
}

// openEntryRuns replaces the run of the stored sample entry that starts at
// start with one run for each of its leaves. The leaves must give the stored
// root of the entry.
func openEntryRuns(r *require.Assertions, runs []leafRun, start uint64, leaves []common.Hash) []leafRun {
	const entryHeight = model.Log2StateHashesPerEntry
	r.Len(leaves, 1<<entryHeight)
	opened := make([]leafRun, 0, len(leaves))
	position := start
	for _, leaf := range leaves {
		opened = append(opened, leafRun{start: position, end: position + 1, hash: leaf})
		position++
	}
	for i, run := range runs {
		if run.start == start && run.level == entryHeight && run.end == position {
			entry := &leafRunTree{r: r, height: entryHeight, runs: opened}
			r.Equal(run.hash, entry.node(start, entryHeight), "the leaves must give the stored sample entry")
			return append(append(append([]leafRun(nil), runs[:i]...), opened...), runs[i+1:]...)
		}
	}
	r.Failf("no stored sample entry", "no stored sample entry starts at leaf %d", start)
	return nil
}

// runsBefore copies the runs of the leaves before end. end must not split a
// sample entry.
func runsBefore(r *require.Assertions, runs []leafRun, end uint64) []leafRun {
	var kept []leafRun
	for _, run := range runs {
		if run.start >= end {
			break
		}
		if run.end > end {
			r.Zero((end-run.start)%(uint64(1)<<run.level), "leaf %d splits a sample entry", end)
			run.end = end
		}
		kept = append(kept, run)
	}
	return kept
}

// leafRunTree is a computation-hash tree of 2^height leaves given by
// consecutive runs that cover every leaf.
type leafRunTree struct {
	r      *require.Assertions
	height uint64
	runs   []leafRun
}

// node is the root of the subtree of 2^height leaves from the aligned leaf position.
func (t *leafRunTree) node(position, height uint64) common.Hash {
	end := position + uint64(1)<<height
	for _, run := range t.runs {
		if run.start <= position && end <= run.end {
			t.r.GreaterOrEqual(height, run.level, "node %d at height %d is inside a sample entry", position, height)
			return model.RepeatedStateHashRoot(run.hash, height-run.level)
		}
	}
	t.r.Positive(height, "leaf %d is outside the runs", position)
	left := t.node(position, height-1)
	right := t.node(position+uint64(1)<<(height-1), height-1)
	return crypto.Keccak256Hash(left[:], right[:])
}

// proof is the leaf at position and its siblings from the leaf level to the root.
func (t *leafRunTree) proof(position uint64) (common.Hash, []common.Hash) {
	siblings := make([]common.Hash, t.height)
	for level := range siblings {
		siblings[level] = t.node(((position>>level)^1)<<level, uint64(level))
	}
	return t.node(position, 0), siblings
}

// runRivalTree is a rival commitment given by leaf runs. divergence is the
// first leaf that differs from the node's tree, so the agree state is the leaf
// before it.
type runRivalTree struct {
	tree       *leafRunTree
	divergence uint64
}

func (r *runRivalTree) root() common.Hash  { return r.tree.node(0, r.tree.height) }
func (r *runRivalTree) treeHeight() uint64 { return r.tree.height }

func (r *runRivalTree) leafProof() (common.Hash, []common.Hash) {
	return r.tree.proof(uint64(1)<<r.tree.height - 1)
}

func (r *runRivalTree) pairAt(position, height uint64) (common.Hash, common.Hash) {
	return r.tree.node(position, height-1), r.tree.node(position+uint64(1)<<(height-1), height-1)
}

func (r *runRivalTree) agree() (common.Hash, []common.Hash) {
	return r.tree.proof(r.divergence - 1)
}

// nodeLogFollower reads the node log lines of one application that the node
// writes after the follower starts, with the ANSI codes removed.
type nodeLogFollower struct {
	t       *testing.T
	path    string
	address string // the application address in lower case
	offset  int64
	lines   []string
}

func newNodeLogFollower(t *testing.T, address common.Address) *nodeLogFollower {
	t.Helper()
	path := os.Getenv("CARTESI_TEST_NODE_LOG_FILE")
	require.NotEmpty(t, path, "CARTESI_TEST_NODE_LOG_FILE must be set to read the node log")
	info, err := os.Stat(path) //nolint:gosec // The node log of this test run.
	require.NoError(t, err)
	return &nodeLogFollower{t: t, path: path, address: strings.ToLower(address.Hex()), offset: info.Size()}
}

// read keeps and returns the complete lines of the application that the node
// wrote after the previous read.
func (f *nodeLogFollower) read() []string {
	f.t.Helper()
	file, err := os.Open(f.path)
	require.NoError(f.t, err)
	defer file.Close()
	_, err = file.Seek(f.offset, io.SeekStart)
	require.NoError(f.t, err)
	data, err := io.ReadAll(file)
	require.NoError(f.t, err)
	end := bytes.LastIndexByte(data, '\n')
	if end < 0 {
		return nil
	}
	f.offset += int64(end + 1)
	var lines []string
	for _, raw := range strings.Split(string(data[:end]), "\n") {
		line := ansiPattern.ReplaceAllString(raw, "")
		if strings.Contains(strings.ToLower(line), "application="+f.address) {
			lines = append(lines, line)
		}
	}
	f.lines = append(f.lines, lines...)
	return lines
}

// matching returns every kept line that contains each part, without regard to case.
func (f *nodeLogFollower) matching(parts ...string) []string {
	f.t.Helper()
	f.read()
	var found []string
	for _, line := range f.lines {
		lower := strings.ToLower(line)
		all := true
		for _, part := range parts {
			all = all && strings.Contains(lower, strings.ToLower(part))
		}
		if all {
			found = append(found, line)
		}
	}
	return found
}
