// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package validator

import (
	"math"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/merkle/merkletest"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestFinishCommitmentFullEpochWithPadding(t *testing.T) {
	const (
		epochHeight    = 54
		bundleHeight   = 6
		bundleLeaves   = 1 << bundleHeight
		paddingEntries = 3
		prefixEntries  = (1 << (epochHeight - bundleHeight)) - paddingEntries
	)
	r, s, app, epoch := newPagedCommitmentFixture(t, 0, model.MaxAdvanceStatesPerEpoch)
	allowCommitmentFailureReport(r.Mockrepo, app)

	prefix := common.Hash{0x51}
	final := *epoch.MachineHash
	prefixRoot := merkletest.Root([]merkletest.Run{{Hash: prefix, Count: bundleLeaves}}, bundleHeight)
	lastIndex := epoch.InputIndexUpperBound - 1
	builder := newEntryBuilder(final, bundleHeight)
	builder.appendRow(model.EpochStateHash{MachineHash: prefixRoot, Repetitions: prefixEntries})
	builder.appendRow(model.EpochStateHash{
		Index: 1, InputIndex: lastIndex, MachineHash: model.FinalStateEntry(final), Repetitions: paddingEntries,
	})
	lastInput := &model.Input{Index: lastIndex, MachineHash: &final}
	runs := []merkletest.Run{
		{Hash: prefix, Count: prefixEntries * bundleLeaves},
		{Hash: final, Count: paddingEntries * bundleLeaves},
	}
	wantRoot := merkletest.Root(runs, epochHeight)
	_, wantSiblings := merkletest.LastProof(runs, epochHeight)

	commitment, proof, err := s.finishCommitment(t.Context(), app, epoch, lastInput, builder, model.MaxAdvanceStatesPerEpoch)
	require.NoError(t, err)
	require.Equal(t, wantRoot, *commitment)
	require.Equal(t, &merkle.Proof{
		Pos: new(big.Int).SetUint64((1 << epochHeight) - 1), Node: final, Siblings: wantSiblings,
	}, proof)
	require.Equal(t, model.ApplicationStatus_OK, app.Status)
	r.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

// Accept either validator stop so an unexpected failure reports its cause.
func allowCommitmentFailureReport(repo *Mockrepo, app *model.Application) {
	for _, status := range []model.ApplicationStatus{model.ApplicationStatus_Corrupted, model.ApplicationStatus_Failed} {
		repo.On("UpdateApplicationStatus", mock.Anything, app.ID, status, mock.Anything).
			Return(nil).Maybe().Run(func(mock.Arguments) { expectNoStoredProtectionRoots(repo, app) })
	}
}

func TestFinishCommitmentOpensOpaqueFinalBundle(t *testing.T) {
	const (
		epochHeight  = 54
		bundleHeight = 6
		bundleLeaves = 1 << bundleHeight
	)
	final := common.HexToHash("0x9876543210")
	prefix := common.HexToHash("0x5432")
	bundle := make([]merkletest.Run, bundleLeaves)
	for i := range bundle {
		bundle[i] = merkletest.Run{Hash: common.Hash{byte(i + 1)}, Count: 1}
	}
	bundle[bundleLeaves-1].Hash = final
	bundleRoot := merkletest.Root(bundle, bundleHeight)
	prefixRoot := merkletest.Root([]merkletest.Run{{Hash: prefix, Count: bundleLeaves}}, bundleHeight)
	prefixLeaves := uint64(1<<epochHeight) - bundleLeaves
	runs := append([]merkletest.Run{{Hash: prefix, Count: prefixLeaves}}, bundle...)
	wantRoot := merkletest.Root(runs, epochHeight)
	_, wantSiblings := merkletest.LastProof(runs, epochHeight)

	for _, test := range []struct {
		name           string
		repetitions    uint64
		editProof      func(*model.Input)
		overflowPrefix bool
		wantError      string
	}{
		{name: "valid", repetitions: 1},
		{name: "null", repetitions: 1, editProof: func(input *model.Input) {
			input.FinalBundleSiblingHashes = nil
		}, wantError: "missing final bundle proof"},
		{name: "altered sibling", repetitions: 1, editProof: func(input *model.Input) {
			input.FinalBundleSiblingHashes[2][0] ^= 1
		}, wantError: "does not open stored root"},
		{name: "swapped siblings", repetitions: 1, editProof: func(input *model.Input) {
			proof := input.FinalBundleSiblingHashes
			proof[0], proof[1] = proof[1], proof[0]
		}, wantError: "does not open stored root"},
		{name: "repeated opaque root", repetitions: 2, wantError: "opaque final bundle has 2 repetitions, expected 1"},
		{name: "overflowing prefix", repetitions: 1, overflowPrefix: true, wantError: "merkle tree overflow"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, s, app, epoch := newPagedCommitmentFixture(t, 0, model.MaxAdvanceStatesPerEpoch)
			epoch.MachineHash = &final
			builder := newEntryBuilder(final, bundleHeight)
			totalEntries := uint64(1) << (epochHeight - bundleHeight)
			prefix := []uint64{totalEntries - test.repetitions}
			if test.overflowPrefix {
				// Each repetition count fits in SQL. The final append exceeds uint64.
				prefix = []uint64{math.MaxInt64, math.MaxInt64, 1}
			}
			for i, repetitions := range prefix {
				builder.appendRow(model.EpochStateHash{Index: 70 + uint64(i), MachineHash: prefixRoot, Repetitions: repetitions})
			}
			lastIndex := epoch.InputIndexUpperBound - 1
			builder.appendRow(model.EpochStateHash{
				Index: 78, InputIndex: lastIndex, MachineHash: bundleRoot, Repetitions: test.repetitions,
			})
			siblings := &[bundleHeight]common.Hash{}
			copy(siblings[:], wantSiblings[:bundleHeight])
			input := &model.Input{Index: lastIndex, MachineHash: epoch.MachineHash, FinalBundleSiblingHashes: siblings}
			if test.editProof != nil {
				test.editProof(input)
			}
			if test.wantError != "" {
				expectPagedCorruption(r, app, test.wantError)
			}
			allowCommitmentFailureReport(r.Mockrepo, app)
			commitment, proof, err := s.finishCommitment(t.Context(), app, epoch, input, builder, model.MaxAdvanceStatesPerEpoch)
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				require.ErrorContains(t, err, "epoch 83")
				if !test.overflowPrefix {
					require.ErrorContains(t, err, "state hash row 78")
				}
				require.Nil(t, commitment)
				require.Nil(t, proof)
				require.Equal(t, model.ApplicationStatus_Corrupted, app.Status)
				r.AssertExpectations(t)
				return
			}
			require.NoError(t, err)
			require.Equal(t, wantRoot, *commitment)
			require.Equal(t, &merkle.Proof{
				Pos: new(big.Int).SetUint64((1 << epochHeight) - 1), Node: final, Siblings: wantSiblings,
			}, proof)
			require.Equal(t, model.ApplicationStatus_OK, app.Status)
			r.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

func TestFinishCommitmentWithNativeBundle(t *testing.T) {
	// Frozen vector from the Cartesi Machine 0.23.0 exact-completion fixture.
	// TestNativeFinalBundleProofAcrossCalls compares its live reply with dense k=0 samples.
	final := common.HexToHash("0x5ab3b178ea4cc9716af7fcf0739415797f29130e5801cc6471aa94cae26430de")
	bundle := common.HexToHash("0x0a2ddfd4ce79f247529b5710c74c1c2d0a8f594992cdec4bcf37fc6bedc47383")
	siblings := &[6]common.Hash{
		common.HexToHash("0xf493a720a40f4cc37ee2dfa40364302d0d98463621555b7f14d7e307db5662b2"),
		common.HexToHash("0x82422de648bf5cba22039d155773c06ccf5463ca04ed773544e0237b26b9ad80"),
		common.HexToHash("0x5d13c38a99610963ccd98cecedacf0491d6e77d683be97109695a903751b593d"),
		common.HexToHash("0xf842d1b52edbe37d1749df1d6cfbaa2eb2c36466011bb595a0ce66db83ac9fa8"),
		common.HexToHash("0x1f7419ab79f967bdf9dc59862145e6b963f20e381580d49a496d17e3f3fccd0b"),
		common.HexToHash("0x2e24090238f966e213e716facbc5c94d492ab21f4de16c88e989d47298ee18cf"),
	}
	const upperHeight = 48
	prefix := common.HexToHash("0xabc")
	runs := []merkletest.Run{{Hash: prefix, Count: (1 << upperHeight) - 1}, {Hash: bundle, Count: 1}}
	wantRoot := merkletest.Root(runs, upperHeight)
	_, upperSiblings := merkletest.LastProof(runs, upperHeight)

	r, service, app, epoch := newPagedCommitmentFixture(t, 0, model.MaxAdvanceStatesPerEpoch)
	allowCommitmentFailureReport(r.Mockrepo, app)
	epoch.MachineHash = &final
	lastIndex := epoch.InputIndexUpperBound - 1
	builder := newEntryBuilder(final, 6)
	builder.appendRow(model.EpochStateHash{MachineHash: prefix, Repetitions: runs[0].Count})
	builder.appendRow(model.EpochStateHash{Index: 1, InputIndex: lastIndex, MachineHash: bundle, Repetitions: 1})
	input := &model.Input{Index: lastIndex, MachineHash: &final, FinalBundleSiblingHashes: siblings}
	commitment, proof, err := service.finishCommitment(t.Context(), app, epoch, input, builder, model.MaxAdvanceStatesPerEpoch)
	require.NoError(t, err)
	require.Equal(t, wantRoot, *commitment)
	require.Equal(t, &merkle.Proof{
		Pos: new(big.Int).SetUint64((1 << 54) - 1), Node: final, Siblings: append(siblings[:], upperSiblings...),
	}, proof)
	require.Equal(t, model.ApplicationStatus_OK, app.Status)
}
