// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

const missingFinalBundleSiblings = "missing final bundle siblings"

func finalBundleProofFixture(t *testing.T, leaf common.Hash, height uint64) (root common.Hash, encoded []string, proof []common.Hash) {
	t.Helper()
	level := make([]*merkle.Tree, 1<<height)
	for i := range level {
		var hash common.Hash
		binary.BigEndian.PutUint64(hash[24:], uint64(i)+1)
		level[i] = merkle.TreeLeaf(hash)
	}
	level[len(level)-1] = merkle.TreeLeaf(leaf)
	for width := len(level); width > 1; width /= 2 {
		for i := range width / 2 {
			level[i] = level[2*i].Join(level[2*i+1])
		}
	}
	last, err := level[0].ProveLast()
	require.NoError(t, err)
	encoded = make([]string, len(last.Siblings))
	for i, sibling := range last.Siblings {
		encoded[i] = base64.StdEncoding.EncodeToString(sibling[:])
	}
	return level[0].RootHash, encoded, last.Siblings
}

func TestValidateFinalBundleProof(t *testing.T) {
	leaf := common.Hash{0x80}
	root, encoded, siblings := finalBundleProofFixture(t, leaf, 6)
	valid, err := json.Marshal(encoded)
	require.NoError(t, err)
	got, err := validateFinalBundleProof(valid, [][32]byte{root}, leaf, 6)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, siblings, got)

	unpadded := slices.Clone(encoded)
	for i, sibling := range unpadded {
		unpadded[i] = strings.TrimRight(sibling, "=")
	}
	raw, err := json.Marshal(unpadded)
	require.NoError(t, err)
	got, err = validateFinalBundleProof(raw, [][32]byte{root}, leaf, 6)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, siblings, got)

	reversed := slices.Clone(encoded)
	slices.Reverse(reversed)
	altered := slices.Clone(encoded)
	altered[0] = base64.StdEncoding.EncodeToString(make([]byte, common.HashLength))
	oversized := slices.Clone(encoded)
	oversized[0] = base64.StdEncoding.EncodeToString(make([]byte, common.HashLength+1))
	undersized := slices.Clone(encoded)
	undersized[0] = base64.StdEncoding.EncodeToString(make([]byte, common.HashLength-1))
	malformed := slices.Clone(encoded)
	malformed[0] = "!"
	for _, test := range []struct {
		name    string
		encoded []string
		want    string
	}{
		{"reversed", reversed, "reconstruct"},
		{"altered", altered, "reconstruct"},
		{"oversized", oversized, "provided hash base64 size is 33 bytes"},
		{"oversized encoded payload", append([]string{strings.Repeat("A", 64)}, encoded[1:]...), "provided hash base64 size is 48 bytes"},
		{"undersized", undersized, "provided hash base64 size is 31 bytes"},
		{"malformed base64", malformed, "decoding final bundle sibling 0"},
		{"too few siblings", encoded[:len(encoded)-1], "expected 6 final bundle siblings, got 5"},
		{"too many siblings", append(slices.Clone(encoded), encoded[0]), "expected 6 final bundle siblings, got 7"},
		{"empty array", []string{}, "expected 6 final bundle siblings, got 0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			data, err := json.Marshal(test.encoded)
			require.NoError(t, err)
			got, err := validateFinalBundleProof(data, [][32]byte{root}, leaf, 6)
			require.ErrorContains(t, err, test.want)
			require.Nil(t, got)
		})
	}
	_, err = validateFinalBundleProof(nil, [][32]byte{root}, leaf, 6)
	require.ErrorContains(t, err, missingFinalBundleSiblings)
	_, err = validateFinalBundleProof(json.RawMessage("null"), [][32]byte{root}, leaf, 6)
	require.ErrorContains(t, err, missingFinalBundleSiblings)
	_, err = validateFinalBundleProof(valid, nil, leaf, 6)
	require.ErrorContains(t, err, "missing final sampled entry")
	_, err = validateFinalBundleProof(valid, [][32]byte{{0x33}, root, {0x34}}, leaf, 6)
	require.ErrorContains(t, err, "reconstruct")
	_, err = validateFinalBundleProof(valid, [][32]byte{root}, common.Hash{0x81}, 6)
	require.ErrorContains(t, err, "reconstruct")
	_, err = validateFinalBundleProof(json.RawMessage(`{}`), [][32]byte{root}, leaf, 6)
	require.ErrorContains(t, err, "decoding final bundle siblings")
}

// Advance on the mock derives the final entry from StateProofReturn. The
// manager still needs the accepted predecessor proof before it calls Advance.
func setBundleAdvanceProofs(fork *MockRollupsMachine, pre, post *machine.StateProof) {
	fork.StateProofReturn = post
	proofCalls := 0
	fork.StateProofFunc = func(context.Context) (*machine.StateProof, error) {
		proofCalls++
		if proofCalls == 1 {
			return pre, nil
		}
		return post, nil
	}
}

// bundlePostProof supplies the relevant HTIF values of each completion. An
// overflow keeps the predecessor's tohost word, but input delivery clears Y.
func bundlePostProof(status machine.CompletionStatus) *machine.StateProof {
	post := acceptedStateProof(newHash(0x21), newHash(0x22))
	const (
		tohostOffset = 16
		haltExitZero = 1
	)
	switch status {
	case machine.CompletionStatusUnknown, machine.CompletionStatusAccepted, machine.CompletionStatusRejected:
		// The test uses the default proof for a non-terminal result.
	case machine.CompletionStatusHalted:
		post.IflagsYProof.DataBlock = machine.Hash{}
		binary.LittleEndian.PutUint64(post.HtifTohostProof.DataBlock[tohostOffset:], haltExitZero)
	case machine.CompletionStatusOverflow:
		post.IflagsYProof.DataBlock = machine.Hash{}
	case machine.CompletionStatusException:
		post.HtifTohostProof.DataBlock[tohostOffset+4] = byte(machine.ManualYieldReasonException)
	case machine.CompletionStatusUnexpectedYield:
		const unsupportedManualReason = 3
		post.HtifTohostProof.DataBlock[tohostOffset+4] = unsupportedManualReason
	}
	return post
}

func (s *MachineInstanceSuite) TestAdvanceFinalBundleProofUsesCanonicalLeaf() {
	for _, test := range []struct {
		name   string
		status machine.CompletionStatus
	}{
		{"accepted", machine.CompletionStatusAccepted},
		{"rejected", machine.CompletionStatusRejected},
		{"halt", machine.CompletionStatusHalted},
		{"overflow", machine.CompletionStatusOverflow},
		{"exception", machine.CompletionStatusException},
		{"unexpected yield", machine.CompletionStatusUnexpectedYield},
	} {
		s.Run(test.name, func() {
			inner, fork, instance := s.setupAdvance()
			check := s.Require()
			pre := acceptedStateProof(newHash(0x11), newHash(0x12))
			post := bundlePostProof(test.status)
			setBundleAdvanceProofs(fork, pre, post)
			fork.CloseError = nil
			fork.CompletionStatusReturn = test.status
			if test.status == machine.CompletionStatusException {
				fork.ExceptionDataReturn = []byte("exception")
			}
			leaf := common.Hash(post.MachineHash)
			if test.status == machine.CompletionStatusRejected {
				leaf = pre.MachineHash
			}
			root, encoded, siblings := finalBundleProofFixture(s.T(), leaf, 6)
			data, err := json.Marshal(encoded)
			check.NoError(err)
			fork.AdvanceFinalBundleSiblingHashesReturn = data
			// A short list tests the manager's choice of the last entry.
			fork.AdvanceLeafsReturn = []machine.Hash{newHash(0x35), root}
			fork.AdvanceFillsInputSpan = true
			input := instance.ProcessedInputs()
			result, err := instance.Advance(s.T().Context(), []byte("input"), 2, input, canonicalTestPRTLayout)
			check.NoError(err)
			check.NotNil(result.FinalBundleSiblingHashes)
			check.Equal(siblings, result.FinalBundleSiblingHashes)
			check.Equal(leaf, result.MachineHash)
			check.Equal(input+1, instance.ProcessedInputs())
			switch test.status {
			case machine.CompletionStatusAccepted:
				check.Same(fork, instance.runtime)
				check.Equal(int64(1), inner.CloseCalls.Load())
				check.Zero(fork.CloseCalls.Load())
			case machine.CompletionStatusRejected:
				check.Same(inner, instance.runtime)
				check.Zero(inner.CloseCalls.Load())
				check.Equal(int64(1), fork.CloseCalls.Load())
			case machine.CompletionStatusHalted, machine.CompletionStatusOverflow,
				machine.CompletionStatusException, machine.CompletionStatusUnexpectedYield:
				check.Nil(instance.runtime)
				check.Equal(int64(1), inner.CloseCalls.Load())
				check.Equal(int64(1), fork.CloseCalls.Load())
			case machine.CompletionStatusUnknown:
				s.FailNow("unexpected completion status in final bundle fixture")
			}
		})
	}
}

func (s *MachineInstanceSuite) TestAdvanceFinalBundleProofMatchesLayout() {
	for _, tc := range []struct {
		step, proofHeight uint64
		wantError         string
	}{
		{29, 15, ""},
		{30, 14, ""},
		{29, 14, "expected 15 final bundle siblings, got 14"},
		{30, 15, "expected 14 final bundle siblings, got 15"},
	} {
		s.Run(fmt.Sprintf("step=%d/height=%d", tc.step, tc.proofHeight), func() {
			check := s.Require()
			layout, err := model.NewPRTLayout(tc.step)
			check.NoError(err)
			inner, fork, instance := s.setupAdvance()
			fork.CloseError = nil
			const status = machine.CompletionStatusAccepted
			post := bundlePostProof(status)
			setBundleAdvanceProofs(fork, fork.StateProofReturn, post)
			fork.CompletionStatusReturn = status
			fork.AdvanceFillsInputSpan = true
			root, encoded, siblings := finalBundleProofFixture(s.T(), common.Hash(post.MachineHash), tc.proofHeight)
			data, err := json.Marshal(encoded)
			check.NoError(err)
			fork.AdvanceFinalBundleSiblingHashesReturn = data
			fork.AdvanceLeafsReturn = []machine.Hash{root}
			index := instance.ProcessedInputs()
			result, err := instance.Advance(s.T().Context(), []byte("input"), 2, index, &layout)
			if tc.wantError != "" {
				check.ErrorContains(err, tc.wantError)
				check.Nil(result)
				check.Same(inner, instance.runtime)
				check.Equal(index, instance.ProcessedInputs())
				check.Equal(int64(1), fork.CloseCalls.Load())
				return
			}
			check.NoError(err)
			check.Equal(siblings, result.FinalBundleSiblingHashes)
			check.Equal(index+1, instance.ProcessedInputs())
		})
	}
}

func (s *MachineInstanceSuite) TestAdvanceFinalBundleProofFailureKeepsPredecessor() {
	for _, test := range []struct {
		name   string
		status machine.CompletionStatus
		data   json.RawMessage
		want   string
	}{
		{"accepted without siblings", machine.CompletionStatusAccepted, nil, missingFinalBundleSiblings},
		{"rejected without siblings", machine.CompletionStatusRejected, nil, missingFinalBundleSiblings},
		{"overflow without siblings", machine.CompletionStatusOverflow, nil, missingFinalBundleSiblings},
		{"overflow with invalid siblings", machine.CompletionStatusOverflow, json.RawMessage(`{}`), "decoding final bundle siblings"},
	} {
		s.Run(test.name, func() {
			inner, fork, instance := s.setupAdvance()
			check := s.Require()
			instance.application.Name = "echo"
			setBundleAdvanceProofs(fork, fork.StateProofReturn, bundlePostProof(test.status))
			fork.CompletionStatusReturn = test.status
			fork.AdvanceFillsInputSpan = true
			fork.AdvanceLeafsReturn = []machine.Hash{newHash(0x36)}
			fork.AdvanceFinalBundleSiblingHashesReturn = test.data
			closeErr := errors.New("fork close failed")
			fork.CloseError = closeErr
			input := instance.ProcessedInputs()
			result, err := instance.Advance(s.T().Context(), []byte("input"), 2, input, canonicalTestPRTLayout)
			check.Nil(result)
			check.ErrorIs(err, closeErr)
			check.ErrorContains(err, "application echo epoch 2 input 5: invalid final bundle proof from emulator")
			check.ErrorContains(err, test.want)
			check.Same(inner, instance.runtime)
			check.Equal(input, instance.ProcessedInputs())
			check.Equal(int64(1), fork.CloseCalls.Load())
			check.Zero(inner.CloseCalls.Load())
		})
	}
}

func (s *MachineInstanceSuite) TestAdvanceIgnoresFinalBundleProofWithPadding() {
	for _, test := range []struct {
		rawShape string
		retained []machine.Hash
	}{
		{"F,F", nil},
		{"R0,F,F", []machine.Hash{newHash(0x37)}},
	} {
		s.Run(test.rawShape, func() {
			_, fork, instance := s.setupAdvance()
			check := s.Require()
			fork.AdvanceLeafsReturn = test.retained
			fork.AdvanceFinalBundleSiblingHashesReturn = json.RawMessage("{}")
			result, err := instance.Advance(s.T().Context(), []byte("input"), 0, instance.ProcessedInputs(), canonicalTestPRTLayout)
			check.NoError(err)
			check.Nil(result.FinalBundleSiblingHashes)
			check.Equal(test.retained, result.PeriodicStateHashes)
			check.Equal(model.InputHashCollectionCapacity-uint64(len(test.retained)), result.PaddingRepetitions)
		})
	}
}

func (s *MachineInstanceSuite) TestAdvanceRefusesSettlingTerminalsBeforeFinalBundleProof() {
	for _, test := range []struct {
		name   string
		status machine.CompletionStatus
	}{
		{"halt", machine.CompletionStatusHalted},
		{"overflow", machine.CompletionStatusOverflow},
		{"exception", machine.CompletionStatusException},
		{"unexpected yield", machine.CompletionStatusUnexpectedYield},
	} {
		s.Run(test.name, func() {
			inner, fork, instance := s.setupAdvance()
			check := s.Require()
			// Both the terminal state and the missing siblings are invalid.
			// On this path the terminal-state error takes precedence.
			setBundleAdvanceProofs(fork, fork.StateProofReturn, acceptedStateProof(newHash(0x21), newHash(0x22)))
			fork.CompletionStatusReturn = test.status
			if test.status == machine.CompletionStatusException {
				fork.ExceptionDataReturn = []byte("exception")
			}
			fork.AdvanceFillsInputSpan = true
			fork.AdvanceLeafsReturn = []machine.Hash{newHash(0x36)}
			closeErr := errors.New("fork close failed")
			fork.CloseError = closeErr

			input := instance.ProcessedInputs()
			result, err := instance.Advance(s.T().Context(), []byte("input"), 2, input, canonicalTestPRTLayout)
			check.Nil(result)
			check.ErrorIs(err, machine.ErrMachineInternal)
			check.ErrorIs(err, machine.ErrInvalidMachineProof)
			check.ErrorIs(err, closeErr)
			check.ErrorContains(err, "has a settling state proof")
			check.Same(inner, instance.runtime)
			check.Equal(input, instance.ProcessedInputs())
			check.Equal(int64(1), fork.CloseCalls.Load())
			check.Zero(inner.CloseCalls.Load())
		})
	}
}
