// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

func TestLibCartesi(t *testing.T) {
	suite.Run(t, new(LibCartesiSuite))
}

func TestValidateEmulatorComputationHashLimits(t *testing.T) {
	require.NoError(t, ValidateEmulatorComputationHashLimits())
	require.NoError(t, validateEmulatorComputationHashLimit("LOG2_MAX_MCYCLES_PER_ADVANCE_STATE", 48, 48))

	err := validateEmulatorComputationHashLimit("LOG2_MAX_MCYCLES_PER_ADVANCE_STATE", 48, 47)
	require.ErrorIs(t, err, ErrMachineInternal)
	require.ErrorContains(t, err, "node computation-hash dimension 2^48")
	require.ErrorContains(t, err, "CM_ROLLUP_LOG2_MAX_MCYCLES_PER_ADVANCE_STATE=47")
}

func TestStateProofConstantsMatchEmulator(t *testing.T) {
	require.EqualValues(t, emulator.CmioTxBufferStart, TxBufferAddress)
	require.EqualValues(t, uint64(1)<<emulator.CmioTxBufferLog2Size, TxBufferSize)
	require.EqualValues(t, emulator.HashTreeLog2WordSize, HashLog2Size)
	require.EqualValues(t, emulator.HashTreeLog2RootSize, machineMemoryLog2Size)
	require.EqualValues(t, emulator.HtifDeviceYield, htifDeviceYield)
	require.EqualValues(t, emulator.YieldManual, htifCommandManual)
	require.EqualValues(t, emulator.ManualYieldReasonAccepted, htifReasonInputAccepted)
	require.EqualValues(t, emulator.AutomaticYieldReasonProgress, AutomaticYieldReasonProgress)
	require.EqualValues(t, emulator.AutomaticYieldReasonOutput, AutomaticYieldReasonOutput)
	require.EqualValues(t, emulator.AutomaticYieldReasonReport, AutomaticYieldReasonReport)
	require.EqualValues(t, emulator.HtifDeviceShift, htifDeviceShift)
	require.EqualValues(t, emulator.HtifCommandShift, htifCommandShift)
	require.EqualValues(t, emulator.HtifReasonShift, htifReasonShift)

	// cm_get_reg_address accepts a nil local machine and returns the static
	// address defined by the linked emulator.
	var localMachine emulator.Machine
	actualIflagsYAddress, err := localMachine.GetRegAddress(emulator.REG_IFLAGS_Y)
	require.NoError(t, err)
	require.Equal(t, iflagsYAddress, actualIflagsYAddress)
	actualHtifTohostAddress, err := localMachine.GetRegAddress(emulator.REG_HTIF_TOHOST)
	require.NoError(t, err)
	require.Equal(t, htifTohostAddress, actualHtifTohostAddress)
}

type LibCartesiSuite struct {
	suite.Suite
	mockRemoteMachine *MockRemoteMachine
	backend           *LibCartesiBackend
}

func (s *LibCartesiSuite) SetupTest() {
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
}

func (s *LibCartesiSuite) TestLoad() {
	require := s.Require()

	// Test successful load
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("Load", "/test/dir", "config").Return(nil)

	err := s.backend.Load("/test/dir", "config", 5*time.Second)
	require.NoError(err)
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test load with timeout error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(errors.New("timeout error"))

	err = s.backend.Load("/test/dir", "config", 5*time.Second)
	require.Error(err)
	require.Contains(err.Error(), "failed to set operation timeout")
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test load with load error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("Load", "/test/dir", "config").Return(errors.New("load error"))

	err = s.backend.Load("/test/dir", "config", 5*time.Second)
	require.Error(err)
	require.Contains(err.Error(), "load error")
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestRun() {
	require := s.Require()

	// Test successful run
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("Run", uint64(1000)).Return(emulator.BreakReason(YieldedManually), nil)

	breakReason, err := s.backend.Run(1000, 5*time.Second)
	require.NoError(err)
	require.Equal(YieldedManually, breakReason)
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test run with timeout error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(errors.New("timeout error"))

	_, err = s.backend.Run(1000, 5*time.Second)
	require.Error(err)
	require.Contains(err.Error(), "failed to set operation timeout")
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test run with run error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("Run", uint64(1000)).Return(emulator.BreakReason(Failed), errors.New("run error"))

	_, err = s.backend.Run(1000, 5*time.Second)
	require.Error(err)
	require.Contains(err.Error(), "run error")
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestRunMcycleOverflow() {
	require := s.Require()

	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("Run", uint64(1000)).Return(emulator.BreakReasonMcycleOverflow, nil)

	breakReason, err := s.backend.Run(1000, 5*time.Second)
	require.NoError(err)
	require.Equal(McycleOverflow, breakReason)
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestRunAndCollectRootHashesMcycleOverflow() {
	require := s.Require()
	state := &HashCollectorState{MCycleSamplingPeriod: 1}
	result := []byte(`{"hashes":[],"mcycle_phase":0,"break_reason":"mcycle_overflow"}`)

	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On(
		"CollectMCycleRootHashes",
		uint64(1000),
		uint64(0),
		uint64(0),
		int32(0),
		json.RawMessage(nil),
	).Return(result, nil)

	breakReason, err := s.backend.RunAndCollectRootHashes(1000, state, 5*time.Second)
	require.NoError(err)
	require.Equal(McycleOverflow, breakReason)
	require.Nil(state.PartialBundle)
	s.mockRemoteMachine.AssertExpectations(s.T())
}

// A dispute machine has no limit on a collection; the emulator client gets -1,
// not the milliseconds of the largest duration (which expire at once).
func (s *LibCartesiSuite) TestRunAndCollectRootHashesSendsMinusOneForNoLimit() {
	require := s.Require()
	state := &HashCollectorState{MCycleSamplingPeriod: 1}
	result := []byte(`{"hashes":[],"mcycle_phase":0,"break_reason":"mcycle_overflow"}`)

	s.mockRemoteMachine.On("SetTimeout", int64(-1)).Return(nil)
	s.mockRemoteMachine.On(
		"CollectMCycleRootHashes",
		uint64(1000),
		uint64(0),
		uint64(0),
		int32(0),
		json.RawMessage(nil),
	).Return(result, nil)

	_, err := s.backend.RunAndCollectRootHashes(1000, state, noTimeLimit)
	require.NoError(err)
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestRunAndCollectRootHashesContinuesPartialBundle() {
	require := s.Require()
	previousPartialBundle := json.RawMessage(
		`{"log2_max_leaves":2,"hash_function":"keccak256","leaf_count":1,"context":["AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="]}`,
	)
	nextPartialBundle := json.RawMessage(
		`{"log2_max_leaves":2,"hash_function":"keccak256","leaf_count":2,"context":["AgAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="]}`,
	)
	previousHash := Hash{0x11}
	collectedHash := Hash{0x22}
	state := &HashCollectorState{
		MCycleSamplingPeriod:  4,
		MCyclePhase:           3,
		Log2BundleMCycleCount: 2,
		Hashes:                []Hash{previousHash},
		PartialBundle:         previousPartialBundle,
	}
	result, err := json.Marshal(struct {
		Hashes         []string        `json:"hashes"`
		MCyclePhase    uint64          `json:"mcycle_phase"`
		BreakReason    string          `json:"break_reason"`
		PartialBundle  json.RawMessage `json:"partial_bundle"`
		ConsoleIOError string          `json:"console_io_error"`
	}{
		Hashes:         []string{base64.StdEncoding.EncodeToString(collectedHash[:])},
		MCyclePhase:    1,
		BreakReason:    "reached_target_mcycle",
		PartialBundle:  nextPartialBundle,
		ConsoleIOError: "console write failed",
	})
	require.NoError(err)

	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On(
		"CollectMCycleRootHashes",
		uint64(1000),
		uint64(2),
		uint64(3),
		int32(2),
		previousPartialBundle,
	).Return(result, nil)

	breakReason, err := s.backend.RunAndCollectRootHashes(1000, state, 5*time.Second)
	require.NoError(err)
	require.Equal(ReachedTargetMcycle, breakReason)
	require.Equal(uint64(1), state.MCyclePhase)
	require.Equal([]Hash{previousHash, collectedHash}, state.Hashes)
	require.Equal(nextPartialBundle, state.PartialBundle)
	require.Equal("console write failed", state.ConsoleIOError)
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestRunAndCollectRootHashesClearsPartialBundleAtFixedPoint() {
	require := s.Require()
	previousPartialBundle := json.RawMessage(
		`{"log2_max_leaves":2,"hash_function":"keccak256","leaf_count":3,"context":["AwAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="]}`,
	)
	state := &HashCollectorState{
		MCycleSamplingPeriod:     4,
		MCyclePhase:              2,
		Log2BundleMCycleCount:    2,
		PartialBundle:            previousPartialBundle,
		FinalBundleSiblingHashes: json.RawMessage(`["stale"]`),
	}
	// Deliberately invalid fixed-point reply: the SDK would include the proof.
	result := []byte(`{"hashes":[],"mcycle_phase":2,"break_reason":"halted"}`)

	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On(
		"CollectMCycleRootHashes",
		uint64(1000),
		uint64(2),
		uint64(2),
		int32(2),
		previousPartialBundle,
	).Return(result, nil)

	breakReason, err := s.backend.RunAndCollectRootHashes(1000, state, 5*time.Second)
	require.NoError(err)
	require.Equal(Halted, breakReason)
	require.Nil(state.PartialBundle)
	require.Empty(state.FinalBundleSiblingHashes)
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestRunAndCollectRootHashesInvalidHashLeavesStateUnchanged() {
	require := s.Require()
	previousPartialBundle := json.RawMessage(
		`{"log2_max_leaves":2,"hash_function":"keccak256","leaf_count":1,"context":["AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="]}`,
	)
	nextPartialBundle := json.RawMessage(
		`{"log2_max_leaves":2,"hash_function":"keccak256","leaf_count":2,"context":["AgAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="]}`,
	)
	previousHash := Hash{0x11}
	validHash := Hash{0x22}
	state := &HashCollectorState{
		MCycleSamplingPeriod:  4,
		MCyclePhase:           3,
		Log2BundleMCycleCount: 2,
		Hashes:                []Hash{previousHash},
		PartialBundle:         previousPartialBundle,
	}
	originalState := *state
	originalState.Hashes = append([]Hash(nil), state.Hashes...)
	originalState.PartialBundle = append(json.RawMessage(nil), state.PartialBundle...)
	result, err := json.Marshal(struct {
		Hashes        []string        `json:"hashes"`
		MCyclePhase   uint64          `json:"mcycle_phase"`
		BreakReason   string          `json:"break_reason"`
		PartialBundle json.RawMessage `json:"partial_bundle"`
	}{
		Hashes: []string{
			base64.StdEncoding.EncodeToString(validHash[:]),
			"not-base64",
		},
		MCyclePhase:   1,
		BreakReason:   "reached_target_mcycle",
		PartialBundle: nextPartialBundle,
	})
	require.NoError(err)

	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On(
		"CollectMCycleRootHashes",
		uint64(1000),
		uint64(2),
		uint64(3),
		int32(2),
		previousPartialBundle,
	).Return(result, nil)

	breakReason, err := s.backend.RunAndCollectRootHashes(1000, state, 5*time.Second)
	require.Error(err)
	require.Equal(Failed, breakReason)
	require.Equal(originalState, *state)
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestRunAndCollectRootHashesInvalidBreakReasonLeavesStateUnchanged() {
	require := s.Require()
	previousHash := Hash{0x11}
	state := &HashCollectorState{
		MCycleSamplingPeriod: 4,
		MCyclePhase:          3,
		Hashes:               []Hash{previousHash},
	}
	originalState := *state
	originalState.Hashes = append([]Hash(nil), state.Hashes...)
	result := []byte(`{"hashes":[],"mcycle_phase":1,"break_reason":"future_reason"}`)

	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On(
		"CollectMCycleRootHashes",
		uint64(1000),
		uint64(2),
		uint64(3),
		int32(0),
		json.RawMessage(nil),
	).Return(result, nil)

	breakReason, err := s.backend.RunAndCollectRootHashes(1000, state, 5*time.Second)
	require.ErrorContains(err, "unknown break reason")
	require.Equal(Failed, breakReason)
	require.Equal(originalState, *state)
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestRunAndCollectRootHashesInvalidResultPhaseLeavesStateUnchanged() {
	require := s.Require()
	state := &HashCollectorState{MCycleSamplingPeriod: 4, MCyclePhase: 3}
	originalState := *state
	result := []byte(`{"hashes":[],"mcycle_phase":4,"break_reason":"reached_target_mcycle"}`)

	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On(
		"CollectMCycleRootHashes",
		uint64(1000),
		uint64(2),
		uint64(3),
		int32(0),
		json.RawMessage(nil),
	).Return(result, nil)

	breakReason, err := s.backend.RunAndCollectRootHashes(1000, state, 5*time.Second)
	require.ErrorContains(err, "phase 4 must be less than period 4")
	require.Equal(Failed, breakReason)
	require.Equal(originalState, *state)
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestRunAndCollectRootHashesRejectsInvalidInputPhase() {
	require := s.Require()
	state := &HashCollectorState{MCycleSamplingPeriod: 4, MCyclePhase: 4}

	breakReason, err := s.backend.RunAndCollectRootHashes(1000, state, 5*time.Second)
	require.ErrorContains(err, "phase must be less than period")
	require.Equal(Failed, breakReason)
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestGetRootHash() {
	require := s.Require()

	expectedHash := randomFakeHash()

	// Test successful get root hash
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("GetRootHash").Return(expectedHash, nil)

	hash, err := s.backend.GetRootHash(5 * time.Second)
	require.NoError(err)
	require.Equal(expectedHash, hash)
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with timeout error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(errors.New("timeout error"))

	_, err = s.backend.GetRootHash(5 * time.Second)
	require.Error(err)
	require.Contains(err.Error(), "failed to set operation timeout")
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with get hash error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("GetRootHash").Return(Hash{}, errors.New("hash error"))

	_, err = s.backend.GetRootHash(5 * time.Second)
	require.Error(err)
	require.Contains(err.Error(), "hash error")
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestGetProofPreservesEmulatorMetadata() {
	require := s.Require()
	expected := MemoryProof{
		Log2RootSize:   64,
		Log2TargetSize: 5,
		RootHash:       randomFakeHash(),
		Siblings:       []Hash{randomFakeHash(), randomFakeHash()},
		TargetAddress:  0x60800000,
		TargetHash:     randomFakeHash(),
	}
	siblingHashes := make([]string, len(expected.Siblings))
	for i := range expected.Siblings {
		siblingHashes[i] = base64.StdEncoding.EncodeToString(expected.Siblings[i][:])
	}
	encoded, err := json.Marshal(map[string]any{
		"log2_root_size":   expected.Log2RootSize,
		"log2_target_size": expected.Log2TargetSize,
		"root_hash":        base64.StdEncoding.EncodeToString(expected.RootHash[:]),
		"sibling_hashes":   siblingHashes,
		"target_address":   expected.TargetAddress,
		"target_hash":      base64.StdEncoding.EncodeToString(expected.TargetHash[:]),
	})
	require.NoError(err)

	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("GetProof", expected.TargetAddress, expected.Log2TargetSize, expected.Log2RootSize).
		Return(string(encoded), nil)

	actual, err := s.backend.GetProof(
		expected.TargetAddress,
		expected.Log2TargetSize,
		expected.Log2RootSize,
		5*time.Second,
	)
	require.NoError(err)
	require.Equal(expected, actual)
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestReadMemory() {
	require := s.Require()
	expected := []byte{0xde, 0xad, 0xbe, 0xef}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("ReadMemory", uint64(0x300), uint64(len(expected))).
		Return(expected, nil)

	actual, err := s.backend.ReadMemory(0x300, uint64(len(expected)), 5*time.Second)
	require.NoError(err)
	require.Equal(expected, actual)
	s.mockRemoteMachine.AssertExpectations(s.T())

	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(errors.New("timeout error"))
	actual, err = s.backend.ReadMemory(0x300, uint64(len(expected)), 5*time.Second)
	require.Nil(actual)
	require.ErrorContains(err, "failed to set operation timeout")
	s.mockRemoteMachine.AssertExpectations(s.T())

	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("ReadMemory", uint64(0x300), uint64(len(expected))).
		Return([]byte(nil), errors.New("read error"))
	actual, err = s.backend.ReadMemory(0x300, uint64(len(expected)), 5*time.Second)
	require.Nil(actual)
	require.ErrorContains(err, "read error")
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestIsAtManualYield() {
	require := s.Require()

	// Any nonzero flag denotes a manual yield; its value is not a CMIO reason.
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("ReadReg", emulator.REG_IFLAGS_Y).Return(uint64(2), nil)

	isAtYield, err := s.backend.IsAtManualYield(5 * time.Second)
	require.NoError(err)
	require.True(isAtYield)
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test manual yield false
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("ReadReg", emulator.REG_IFLAGS_Y).Return(uint64(0), nil)

	isAtYield, err = s.backend.IsAtManualYield(5 * time.Second)
	require.NoError(err)
	require.False(isAtYield)
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with timeout error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(errors.New("timeout error"))

	_, err = s.backend.IsAtManualYield(5 * time.Second)
	require.Error(err)
	require.Contains(err.Error(), "failed to set operation timeout")
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with read register error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("ReadReg", emulator.REG_IFLAGS_Y).Return(uint64(0), errors.New("read error"))

	_, err = s.backend.IsAtManualYield(5 * time.Second)
	require.Error(err)
	require.Contains(err.Error(), "read error")
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestReadMCycle() {
	require := s.Require()

	// Test successful read
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("ReadReg", emulator.REG_MCYCLE).Return(uint64(12345), nil)

	cycle, err := s.backend.ReadMCycle(5 * time.Second)
	require.NoError(err)
	require.Equal(uint64(12345), cycle)
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with timeout error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(errors.New("timeout error"))

	_, err = s.backend.ReadMCycle(5 * time.Second)
	require.Error(err)
	require.Contains(err.Error(), "failed to set operation timeout")
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with read error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("ReadReg", emulator.REG_MCYCLE).Return(uint64(0), errors.New("read error"))

	_, err = s.backend.ReadMCycle(5 * time.Second)
	require.Error(err)
	require.Contains(err.Error(), "read error")
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestSendCmioResponse() {
	require := s.Require()

	data := []byte("test data")
	expectedHash := randomFakeHash()

	// Test successful send
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("SendCmioResponse", uint16(1), data, &expectedHash).Return(nil)

	err := s.backend.SendCmioResponse(1, data, &expectedHash, 5*time.Second)
	require.NoError(err)
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with timeout error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(errors.New("timeout error"))

	err = s.backend.SendCmioResponse(1, data, &expectedHash, 5*time.Second)
	require.Error(err)
	require.Contains(err.Error(), "failed to set operation timeout")
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with send error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("SendCmioResponse", uint16(1), data, &expectedHash).Return(errors.New("send error"))

	err = s.backend.SendCmioResponse(1, data, &expectedHash, 5*time.Second)
	require.Error(err)
	require.Contains(err.Error(), "send error")
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestReceiveCmioRequest() {
	require := s.Require()

	expectedData := []byte("response data")

	// Test successful receive
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("ReceiveCmioRequest").Return(uint8(1), uint16(2), expectedData, nil)

	cmd, reason, data, err := s.backend.ReceiveCmioRequest(5 * time.Second)
	require.NoError(err)
	require.Equal(uint8(1), cmd)
	require.Equal(uint16(2), reason)
	require.Equal(expectedData, data)
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with timeout error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(errors.New("timeout error"))

	_, _, _, err = s.backend.ReceiveCmioRequest(5 * time.Second)
	require.Error(err)
	require.Contains(err.Error(), "failed to set operation timeout")
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with receive error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("ReceiveCmioRequest").Return(uint8(0), uint16(0), []byte(nil), errors.New("receive error"))

	_, _, _, err = s.backend.ReceiveCmioRequest(5 * time.Second)
	require.Error(err)
	require.Contains(err.Error(), "receive error")
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestStore() {
	require := s.Require()

	// Test successful store
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("Store", "/test/dir").Return(nil)

	err := s.backend.Store("/test/dir", 5*time.Second)
	require.NoError(err)
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with timeout error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(errors.New("timeout error"))

	err = s.backend.Store("/test/dir", 5*time.Second)
	require.Error(err)
	require.Contains(err.Error(), "failed to set operation timeout")
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with store error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("Store", "/test/dir").Return(errors.New("store error"))

	err = s.backend.Store("/test/dir", 5*time.Second)
	require.Error(err)
	require.Contains(err.Error(), "store error")
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestDelete() {
	s.mockRemoteMachine.On("Delete").Return()

	s.backend.Delete()
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestForkServer() {
	require := s.Require()

	forkedMachine := new(emulator.RemoteMachine)

	// Test successful fork
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("ForkServer").Return(forkedMachine, "127.0.0.1:54321", uint32(54321), nil)

	backend, address, pid, err := s.backend.ForkServer(5 * time.Second)
	require.NoError(err)
	require.NotNil(backend)
	require.Equal("127.0.0.1:54321", address)
	require.Equal(uint32(54321), pid)
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with timeout error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(errors.New("timeout error"))

	_, _, _, err = s.backend.ForkServer(5 * time.Second)
	require.Error(err)
	require.Contains(err.Error(), "failed to set operation timeout")
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with fork error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("ForkServer").Return((*emulator.RemoteMachine)(nil), "", uint32(0), errors.New("fork error"))

	_, _, _, err = s.backend.ForkServer(5 * time.Second)
	require.Error(err)
	require.Contains(err.Error(), "fork error")
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestShutdownServer() {
	require := s.Require()

	// Test successful shutdown
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("ShutdownServer").Return(nil)

	err := s.backend.ShutdownServer(5 * time.Second)
	require.NoError(err)
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with timeout error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(errors.New("timeout error"))

	err = s.backend.ShutdownServer(5 * time.Second)
	require.Error(err)
	require.Contains(err.Error(), "failed to set operation timeout")
	s.mockRemoteMachine.AssertExpectations(s.T())

	// Test with shutdown error
	s.mockRemoteMachine = new(MockRemoteMachine)
	s.backend = &LibCartesiBackend{inner: s.mockRemoteMachine}
	s.mockRemoteMachine.On("SetTimeout", int64(5000)).Return(nil)
	s.mockRemoteMachine.On("ShutdownServer").Return(errors.New("shutdown error"))

	err = s.backend.ShutdownServer(5 * time.Second)
	require.Error(err)
	require.Contains(err.Error(), "shutdown error")
	s.mockRemoteMachine.AssertExpectations(s.T())
}

func (s *LibCartesiSuite) TestNewMachineRuntimeConfig() {
	require := s.Require()

	config, err := s.backend.NewMachineRuntimeConfig()
	require.NoError(err)
	machine, err := emulator.CreateMachine(`{"ram":{"length":4096}}`, config, "")
	require.NoError(err)
	s.T().Cleanup(func() {
		require.NoError(machine.Destroy())
		machine.Delete()
	})
	applied, err := machine.GetRuntimeConfig()
	require.NoError(err)
	var sent, kept map[string]any
	require.NoError(json.Unmarshal([]byte(config), &sent))
	require.NoError(json.Unmarshal([]byte(applied), &kept))
	require.Subset(kept, sent)
}

func (s *LibCartesiSuite) TestCmioRxBufferSize() {
	require := s.Require()

	size := s.backend.CmioRxBufferSize()
	require.Equal(uint64(1<<emulator.CmioRxBufferLog2Size), size)
	require.Greater(size, uint64(0))
}

// MockRemoteMachine mocks the emulator.RemoteMachine
type MockRemoteMachine struct {
	mock.Mock
}

func (m *MockRemoteMachine) SetTimeout(timeoutMs int64) error {
	args := m.Called(timeoutMs)
	return args.Error(0)
}

func (m *MockRemoteMachine) Load(dir string, runtimeConfig string) error {
	args := m.Called(dir, runtimeConfig)
	return args.Error(0)
}

func (m *MockRemoteMachine) GetInitialConfig() (string, error) {
	args := m.Called()
	return args.String(0), args.Error(1)
}

func (m *MockRemoteMachine) Run(mcycleEnd uint64) (emulator.BreakReason, error) {
	args := m.Called(mcycleEnd)
	return args.Get(0).(emulator.BreakReason), args.Error(1)
}

func (m *MockRemoteMachine) GetRootHash() (emulator.Hash, error) {
	args := m.Called()
	return args.Get(0).(Hash), args.Error(1)
}

func (m *MockRemoteMachine) GetNodeHash(address uint64, log2Size int32) (emulator.Hash, error) {
	args := m.Called(address, log2Size)
	return args.Get(0).(emulator.Hash), args.Error(1)
}

func (m *MockRemoteMachine) GetUarchPristineHash() (emulator.Hash, error) {
	args := m.Called()
	return args.Get(0).(emulator.Hash), args.Error(1)
}

func (m *MockRemoteMachine) GetProof(address uint64, log2TargetSize, log2RootSize int32) (string, error) {
	args := m.Called(address, log2TargetSize, log2RootSize)
	return args.Get(0).(string), args.Error(1)
}

func (m *MockRemoteMachine) ReadReg(reg emulator.RegID) (uint64, error) {
	args := m.Called(reg)
	return args.Get(0).(uint64), args.Error(1)
}

func (m *MockRemoteMachine) SendCmioResponse(reason uint16, data []byte, revertRootHash *Hash) error {
	args := m.Called(reason, data, revertRootHash)
	return args.Error(0)
}

func (m *MockRemoteMachine) ReceiveCmioRequest() (uint8, uint16, []byte, error) {
	args := m.Called()
	return args.Get(0).(uint8), args.Get(1).(uint16), args.Get(2).([]byte), args.Error(3)
}

func (m *MockRemoteMachine) Store(directory string) error {
	args := m.Called(directory)
	return args.Error(0)
}

func (m *MockRemoteMachine) WriteMemory(address uint64, data []byte) error {
	args := m.Called(address, data)
	return args.Error(0)
}

func (m *MockRemoteMachine) ReadMemory(address uint64, length uint64) ([]byte, error) {
	args := m.Called(address, length)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).([]byte), args.Error(1)
}

func (m *MockRemoteMachine) Delete() {
	m.Called()
}

func (m *MockRemoteMachine) ForkServer() (*emulator.RemoteMachine, string, uint32, error) {
	args := m.Called()
	if args.Get(0) == nil {
		return nil, args.String(1), args.Get(2).(uint32), args.Error(3)
	}
	return args.Get(0).(*emulator.RemoteMachine), args.String(1), args.Get(2).(uint32), args.Error(3)
}

func (m *MockRemoteMachine) ShutdownServer() error {
	args := m.Called()
	return args.Error(0)
}

func (m *MockRemoteMachine) CollectMCycleRootHashes(
	mcycleEnd,
	log2McyclePeriod,
	mcyclePhase uint64,
	log2BundleMcycleCount int32,
	previousPartialBundle json.RawMessage,
) ([]byte, error) {
	args := m.Called(mcycleEnd, log2McyclePeriod, mcyclePhase, log2BundleMcycleCount, previousPartialBundle)
	return args.Get(0).([]byte), args.Error(1)
}
