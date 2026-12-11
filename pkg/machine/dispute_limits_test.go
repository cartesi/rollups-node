// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/require"
)

const (
	testFastMilliseconds = int64(7_000)
	testLoadMilliseconds = int64(11_000)
)

// testDisputeMachine is a dispute machine whose server records the timeout
// that each request receives.
func testDisputeMachine(source *limitRecordingSource) *machineImpl {
	return &machineImpl{
		backend: &LibCartesiBackend{inner: source},
		params: model.ExecutionParameters{
			AdvanceIncCycles: 3,
			FastDeadline:     time.Duration(testFastMilliseconds) * time.Millisecond,
			LoadDeadline:     time.Duration(testLoadMilliseconds) * time.Millisecond,
		},
		dispute: true,
	}
}

// The class of each request follows from what it does and, for a root read,
// from what the machine did since the last root read: control requests get
// fast_deadline, guest work gets no limit (-1), a root read after work pays
// the hash debt with no limit, and a root read at a clean boundary gets
// load_deadline. The expected values come from that rule, not from the code.
func TestDisputeRequestLimitsFollowTheMachineState(t *testing.T) {
	const noLimit = int64(-1)
	t.Run("the sample bundle has no budget", func(t *testing.T) {
		source := &limitRecordingSource{}
		m := testDisputeMachine(source)
		hashes, err := ReadDisputeSamples(t.Context(), m, []byte{1}, Hash{1}, 1, 2, 0)
		require.NoError(t, err)
		require.Equal(t, []Hash{{}}, hashes)
		require.Equal(t, []string{
			fmt.Sprint("send_cmio_response ", testFastMilliseconds),
			fmt.Sprint("collect_mcycle_bundle(1, 2, 0) ", noLimit),
		}, source.requests)
	})
	t.Run("a run after a root read leaves a hash debt, and the witness pays it", func(t *testing.T) {
		source := &limitRecordingSource{}
		m := testDisputeMachine(source)
		_, err := m.Hash(t.Context())
		require.NoError(t, err)
		_, err = reachDisputeMCycle(t.Context(), m, source, 5)
		require.NoError(t, err)
		_, err = buildDisputeWitness(t.Context(), m, source, DisputeTransition{Opening: true, Input: []byte{1}, Closing: true})
		require.NoError(t, err)
		_, err = m.Hash(t.Context())
		require.NoError(t, err)
		require.Equal(t, []string{
			fmt.Sprint("get_root_hash ", testLoadMilliseconds), // clean boundary
			fmt.Sprint("read_reg ", testFastMilliseconds),
			fmt.Sprint("run ", noLimit), fmt.Sprint("run ", noLimit),
			fmt.Sprint("get_root_hash ", noLimit), // after the runs
			fmt.Sprint("log_input ", noLimit),
			fmt.Sprint("log_uarch ", noLimit), fmt.Sprint("log_uarch ", noLimit),
			fmt.Sprint("get_root_hash ", noLimit), // the logged steps changed the machine
		}, source.requests)
	})
	t.Run("an input delivery alone leaves a hash debt", func(t *testing.T) {
		source := &limitRecordingSource{}
		m := testDisputeMachine(source)
		_, err := PositionDisputeMachine(t.Context(), m, Hash{}, []byte{1}, 0, 0)
		require.NoError(t, err)
		_, err = m.Hash(t.Context())
		require.NoError(t, err)
		require.Equal(t, []string{
			fmt.Sprint("send_cmio_response ", testFastMilliseconds),
			fmt.Sprint("read_reg ", testFastMilliseconds),
			fmt.Sprint("get_root_hash ", noLimit),
		}, source.requests)
	})
	t.Run("position at the input origin leaves a hash debt", func(t *testing.T) {
		source := &limitRecordingSource{}
		m := testDisputeMachine(source)
		_, err := m.Hash(t.Context())
		require.NoError(t, err)
		_, err = PositionDisputeInput(t.Context(), m, Hash{}, []byte{1}, 0)
		require.NoError(t, err)
		_, err = m.Hash(t.Context())
		require.NoError(t, err)
		require.Equal(t, []string{
			fmt.Sprint("get_root_hash ", testLoadMilliseconds),
			fmt.Sprint("send_cmio_response ", testFastMilliseconds),
			fmt.Sprint("read_reg ", testFastMilliseconds),
			fmt.Sprint("get_root_hash ", noLimit),
		}, source.requests)
	})
	t.Run("splice reads the reached cycle as a control request", func(t *testing.T) {
		source := &limitRecordingSource{}
		m := testDisputeMachine(source)
		_, err := m.Hash(t.Context())
		require.NoError(t, err)
		// Four cycles require two run requests with advance_inc_cycles set to three.
		reached, _, err := ReachDisputeMCycle(t.Context(), m, 4)
		require.NoError(t, err)
		require.Equal(t, uint64(4), reached)
		_, err = m.Hash(t.Context())
		require.NoError(t, err)
		require.Equal(t, []string{
			fmt.Sprint("get_root_hash ", testLoadMilliseconds),
			fmt.Sprint("read_reg ", testFastMilliseconds),
			fmt.Sprint("run ", noLimit), fmt.Sprint("run ", noLimit),
			fmt.Sprint("read_reg ", testFastMilliseconds),
			fmt.Sprint("get_root_hash ", noLimit),
		}, source.requests)
	})
	t.Run("a microarchitecture run leaves a hash debt", func(t *testing.T) {
		source := &limitRecordingSource{}
		m := testDisputeMachine(source)
		_, err := m.Hash(t.Context())
		require.NoError(t, err)
		_, err = PositionDisputeMachine(t.Context(), m, Hash{}, nil, 0, 7)
		require.NoError(t, err)
		_, err = m.Hash(t.Context())
		require.NoError(t, err)
		require.Equal(t, []string{
			fmt.Sprint("get_root_hash ", testLoadMilliseconds),
			fmt.Sprint("run_uarch ", noLimit),
			fmt.Sprint("get_root_hash ", noLimit),
		}, source.requests)
	})
	t.Run("a machine that is not a dispute machine keeps load_deadline", func(t *testing.T) {
		source := &limitRecordingSource{}
		m := testDisputeMachine(source)
		m.dispute = false
		_, err := PositionDisputeMachine(t.Context(), m, Hash{}, []byte{1}, 3, 0)
		require.NoError(t, err)
		_, err = m.Hash(t.Context())
		require.NoError(t, err)
		require.Equal(t, fmt.Sprint("get_root_hash ", testLoadMilliseconds), source.requests[len(source.requests)-1])
	})
	t.Run("position, open a period with no root read, then read roots", func(t *testing.T) {
		source := &limitRecordingSource{}
		m := testDisputeMachine(source)
		_, err := m.Hash(t.Context())
		require.NoError(t, err)
		rejected, err := PositionDisputeMachine(t.Context(), m, Hash{}, []byte{1}, 5, 0)
		require.NoError(t, err)
		require.False(t, rejected)
		_, err = OpenDisputePeriod(t.Context(), m, 4, nil)
		require.NoError(t, err)
		_, err = m.Hash(t.Context())
		require.NoError(t, err)
		_, err = m.Hash(t.Context())
		require.NoError(t, err)
		require.Equal(t, []string{
			fmt.Sprint("get_root_hash ", testLoadMilliseconds), // clean boundary
			fmt.Sprint("send_cmio_response ", testFastMilliseconds),
			fmt.Sprint("read_reg ", testFastMilliseconds),
			fmt.Sprint("run ", noLimit), fmt.Sprint("run ", noLimit),
			fmt.Sprint("read_reg ", testFastMilliseconds),
			// The period collection is work with no limit; the root read after it
			// pays the hash of the pages that it and the positioning changed.
			fmt.Sprint("collect_uarch_cycle_root_hashes ", noLimit),
			fmt.Sprint("get_root_hash ", noLimit), // after work
			fmt.Sprint("get_root_hash ", testLoadMilliseconds),
		}, source.requests)
	})
}

// The replay of an accepted input on a dispute machine has no limit for each
// run request and no per-input limit: the configured values would stop this
// input after 1 ms or 5 cycles of its 9 cycles.
func TestDisputeReplayHasNoTimeOrCycleLimit(t *testing.T) {
	backend := &timeoutRecordingAdvanceBackend{statefulAdvanceBackend: &statefulAdvanceBackend{
		outputsHash: randomFakeHash(), hashes: []Hash{randomFakeHash()},
	}}
	params := disputeExecutionParameters(model.ExecutionParameters{
		AdvanceIncCycles: 2, AdvanceIncDeadline: time.Millisecond,
		AdvanceMaxDeadline: time.Millisecond, AdvanceMaxCycles: 5,
		FastDeadline: time.Second, LoadDeadline: 11 * time.Second,
	})
	m := &machineImpl{backend: backend, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), params: params, dispute: true}
	time.Sleep(2 * time.Millisecond) // longer than the configured advance_max_deadline

	result, err := m.Advance(context.Background(), []byte("stable-input"), Hash{}, nil)
	require.NoError(t, err)
	require.Equal(t, CompletionStatusAccepted, result.Status)
	require.NotEmpty(t, backend.runTimeouts)
	for _, timeout := range backend.runTimeouts {
		require.Equal(t, int64(-1), emulatorTimeout(timeout))
	}
	_, err = m.Hash(t.Context())
	require.NoError(t, err)
	_, err = m.Hash(t.Context())
	require.NoError(t, err)
	require.Equal(t, []time.Duration{noTimeLimit, 11 * time.Second}, backend.rootTimeouts)
}

func TestEmulatorTimeoutSendsMinusOneForNoLimit(t *testing.T) {
	require.Equal(t, int64(-1), emulatorTimeout(noTimeLimit))
	require.Equal(t, int64(1), emulatorTimeout(time.Microsecond))
	require.Equal(t, int64(60_000), emulatorTimeout(time.Minute))
}

type timeoutRecordingAdvanceBackend struct {
	*statefulAdvanceBackend
	runTimeouts, rootTimeouts []time.Duration
}

func (b *timeoutRecordingAdvanceBackend) Run(end uint64, timeout time.Duration) (BreakReason, error) {
	b.runTimeouts = append(b.runTimeouts, timeout)
	return b.statefulAdvanceBackend.Run(end, timeout)
}

func (b *timeoutRecordingAdvanceBackend) GetRootHash(timeout time.Duration) (Hash, error) {
	b.rootTimeouts = append(b.rootTimeouts, timeout)
	return b.statefulAdvanceBackend.GetRootHash(timeout)
}

// zeroRootBase64 is the zero machine root as the emulator encodes it in JSON.
var zeroRootBase64 = base64.StdEncoding.EncodeToString(make([]byte, emulator.HashSize))

// limitRecordingSource is an emulator server that records each request with
// the timeout set before it. Run and a period collection reach their target,
// a period has two roots, a bundle has the requested number of roots, and a
// logged step has no access.
type limitRecordingSource struct {
	RemoteMachineInterface
	timeout  int64
	cycle    uint64
	requests []string
}

func (s *limitRecordingSource) record(name string) {
	s.requests = append(s.requests, fmt.Sprint(name, " ", s.timeout))
}

func (s *limitRecordingSource) SetTimeout(milliseconds int64) error {
	s.timeout = milliseconds
	return nil
}

func (s *limitRecordingSource) ReadReg(emulator.RegID) (uint64, error) {
	s.record("read_reg")
	return s.cycle, nil
}

func (s *limitRecordingSource) SendCmioResponse(uint16, []byte, *emulator.Hash) error {
	s.record("send_cmio_response")
	return nil
}

func (s *limitRecordingSource) Run(target uint64) (emulator.BreakReason, error) {
	s.record("run")
	s.cycle = target
	return emulator.BreakReasonReachedTargetMcycle, nil
}

func (s *limitRecordingSource) RunUarch(uint64) error {
	s.record("run_uarch")
	return nil
}

func (s *limitRecordingSource) GetRootHash() (emulator.Hash, error) {
	s.record("get_root_hash")
	return emulator.Hash{}, nil
}

func (s *limitRecordingSource) CollectUarchCycleRootHashes(target uint64, _ int32, _ emulator.RevertUarchTail) ([]byte, error) {
	s.record("collect_uarch_cycle_root_hashes")
	s.cycle = target
	return json.Marshal(disputePeriods{
		Hashes: []string{zeroRootBase64, zeroRootBase64}, Offsets: []uint64{0, 2}, BreakReason: testDisputeReachedTarget,
	})
}

func (s *limitRecordingSource) LogDisputeInput(uint16, []byte, emulator.Hash) ([]byte, emulator.Hash, error) {
	s.record("log_input")
	return []byte(`{"accesses":[]}`), emulator.Hash{}, nil
}

func (s *limitRecordingSource) LogDisputeUarch(emulator.Hash, bool) ([]byte, emulator.Hash, error) {
	s.record("log_uarch")
	return []byte(`{"accesses":[]}`), emulator.Hash{}, nil
}

func (s *limitRecordingSource) CollectMCycleBundle(offset, period uint64, log2Count int32) ([]byte, error) {
	s.record(fmt.Sprintf("collect_mcycle_bundle(%d, %d, %d)", offset, period, log2Count))
	hashes := make([]string, 1<<log2Count)
	for i := range hashes {
		hashes[i] = zeroRootBase64
	}
	return json.Marshal(hashes)
}

func TestDisputeSampleBundleHasNoTimeLimitAtSupportedHeights(t *testing.T) {
	for _, test := range []struct {
		step       uint64
		log2Period uint64
		height     int32
	}{
		{29, 9, 15},
		{30, 10, 14},
		{31, 11, 13},
		{32, 12, 12},
		{33, 13, 11},
		{34, 14, 10},
		{35, 15, 9},
		{36, 16, 8},
		{37, 17, 7},
		{38, 18, 6},
	} {
		t.Run(fmt.Sprint("step_", test.step), func(t *testing.T) {
			source := &limitRecordingSource{}
			m := testDisputeMachine(source)
			m.params.AdvanceIncCycles = 1 << 22
			m.params.AdvanceIncDeadline = 500 * time.Millisecond
			hashes, err := ReadDisputeSamples(t.Context(), m, []byte{1}, Hash{1}, 0, test.log2Period, test.height)
			require.NoError(t, err)
			require.Len(t, hashes, 1<<test.height)
			require.Equal(t, []string{
				fmt.Sprint("send_cmio_response ", testFastMilliseconds),
				fmt.Sprintf("collect_mcycle_bundle(0, %d, %d) -1", test.log2Period, test.height),
			}, source.requests)
		})
	}
}

func TestDisputeSamplesRejectOversizedBundleBeforeReadingTheMachine(t *testing.T) {
	source := &limitRecordingSource{}
	// The span is 2^24 cycles, but the height is outside the supported range.
	hashes, err := ReadDisputeSamples(t.Context(), testDisputeMachine(source), []byte{1}, Hash{1}, 0, 8, 16)
	require.ErrorContains(t, err, "invalid dispute sample dimensions")
	require.Nil(t, hashes)
	require.Empty(t, source.requests)
}
