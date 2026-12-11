// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package model

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/keccak"
)

// PRT collections store roots of consecutive sample bundles as entries.
// Each sampled entry has repetition one. Its last bundle may contain final-state padding.
// Remaining entries repeat FinalStateEntry of the input's final machine hash.
// Entry repetitions total InputHashCollectionCapacity; a full sampled span has no padding row.
const (
	// Log2MaxAdvanceStatesPerEpoch is the number of input-index bits reserved
	// by the protocol computation-hash tree for one epoch.
	Log2MaxAdvanceStatesPerEpoch uint64 = 24

	// MaxAdvanceStatesPerEpoch is the number of input slots reserved by the
	// protocol computation-hash tree for one epoch.
	MaxAdvanceStatesPerEpoch uint64 = 1 << Log2MaxAdvanceStatesPerEpoch

	// Log2MaxUarchCyclesPerMCycle is the emulator's maximum uarch-cycle span
	// exponent for one mcycle.
	Log2MaxUarchCyclesPerMCycle uint64 = 20

	// Log2MCyclesPerStateHashEntry fixes the storage density in mcycles per entry.
	Log2MCyclesPerStateHashEntry uint64 = 24

	// Log2InputHashCollectionCapacity is the number of entry-index bits
	// reserved for one input in the protocol computation-hash tree.
	Log2InputHashCollectionCapacity uint64 = Log2MaxExecutionCycles - Log2MCyclesPerStateHashEntry

	// InputHashCollectionCapacity is the number of entries reserved for one input.
	InputHashCollectionCapacity uint64 = 1 << Log2InputHashCollectionCapacity
)

// RepeatedStateHashRoot returns the root of 2^log2Count copies of h.
func RepeatedStateHashRoot(h common.Hash, log2Count uint64) common.Hash {
	hasher := keccak.NewLegacyKeccak256()
	for range log2Count {
		hasher.Reset()
		_, _ = hasher.Write(h[:])
		_, _ = hasher.Write(h[:])
		hasher.Sum(h[:0])
	}
	return h
}

// FinalStateEntry returns the entry root used to pad an input's final state.
func FinalStateEntry(h common.Hash, bundleHeight uint64) common.Hash {
	return RepeatedStateHashRoot(h, bundleHeight)
}

// FinalBundleRoot folds a proof of the rightmost leaf in leaf-to-root order.
func FinalBundleRoot(leaf common.Hash, siblings []common.Hash) common.Hash {
	root := leaf
	for _, sibling := range siblings {
		root = crypto.Keccak256Hash(sibling[:], root[:])
	}
	return root
}

// inputHashCollectionCounts maps a completed input's cycle delta to
// the emulator's raw count, the retained entry count, and final-state padding.
func (layout PRTLayout) inputHashCollectionCounts(deltaMCycles uint64) (
	rawCount, keptCount, padding uint64, err error,
) {
	bundleHeight := layout.BundleHeight()
	var periodicSamples uint64
	if deltaMCycles != 0 {
		periodicSamples = (deltaMCycles - 1) >> layout.PeriodLog2()
	}
	// Count the final sample bundle and its additional final-state-only entry.
	const finalSampleAndStateEntries = 2
	rawCount = (periodicSamples >> bundleHeight) + finalSampleAndStateEntries
	keptCount = periodicSamples >> bundleHeight
	if periodicSamples&((uint64(1)<<bundleHeight)-1) != 0 {
		keptCount++
	}
	if keptCount > InputHashCollectionCapacity {
		return 0, 0, 0, ValidateInputHashCollectionSpan(keptCount, 0)
	}
	return rawCount, keptCount, InputHashCollectionCapacity - keptCount, nil
}

// InputHashCollection retains entries containing periodic samples.
// It folds discarded final-state-only entries into padding and returns their root.
func (layout PRTLayout) InputHashCollection(collected [][32]byte, deltaMCycles uint64) (
	kept [][32]byte, padding uint64, final [32]byte, err error,
) {
	rawCount, keptCount, padding, err := layout.inputHashCollectionCounts(deltaMCycles)
	if err != nil {
		return nil, 0, [32]byte{}, err
	}
	if uint64(len(collected)) != rawCount {
		return nil, 0, [32]byte{}, fmt.Errorf("collected %d state hash entries, expected %d", len(collected), rawCount)
	}
	final = collected[len(collected)-1]
	for _, entry := range collected[keptCount : len(collected)-1] {
		if entry != final {
			return nil, 0, [32]byte{}, errors.New("discarded state hash entry differs from final-state entry")
		}
	}
	return collected[:keptCount], padding, final, nil
}

// ValidateInputHashCollectionSpan verifies that periodic state hashes and the
// final-state padding cover exactly one persisted input hash collection.
func ValidateInputHashCollectionSpan(hashCount, paddingRepetitions uint64) error {
	if hashCount > InputHashCollectionCapacity {
		return fmt.Errorf(
			"collected state hash count %d exceeds input hash collection capacity %d",
			hashCount,
			InputHashCollectionCapacity,
		)
	}
	expectedPaddingRepetitions := InputHashCollectionCapacity - hashCount
	if paddingRepetitions != expectedPaddingRepetitions {
		return fmt.Errorf(
			"collected state hash count %d with padding repetitions %d does not cover input hash collection capacity %d",
			hashCount,
			paddingRepetitions,
			InputHashCollectionCapacity,
		)
	}
	return nil
}
