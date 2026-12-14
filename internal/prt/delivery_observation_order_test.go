// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"testing"

	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestPRTRootJoinUsesPolicyBondAndActionStanding(t *testing.T) {
	f := newJoinInclusionFixture(t)
	f.epoch.CommitmentProof[0] = common.HexToHash("0x42")
	setFixtureCommitment(f.epoch)
	backend := f.advanceDuringObservation(t)

	require.NoError(t, f.d.tick(t.Context()))
	require.Len(t, f.backend.published, 1)
	tx := f.backend.published[0]
	f.adapter.AssertCalled(t, "BondValue", mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockHash == backend.policyBlock.Hash && opts.BlockNumber == nil && !opts.Pending
	}))
	f.adapter.AssertNotCalled(t, "BondValue", mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockHash == f.block.Hash
	}))
	f.adapter.AssertCalled(t, "Standing", mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockHash == f.block.Hash && opts.BlockNumber == nil && !opts.Pending
	}))

	contract, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	method := contract.Methods["joinTournament"]
	data := tx.Data()
	require.GreaterOrEqual(t, len(data), len(method.ID))
	require.Equal(t, method.ID, data[:len(method.ID)])
	args, err := method.Inputs.Unpack(data[len(method.ID):])
	require.NoError(t, err)
	proof := make([][32]byte, len(f.epoch.CommitmentProof))
	for i, sibling := range f.epoch.CommitmentProof {
		proof[i] = sibling
	}
	last := len(proof) - 1
	right := *f.epoch.MachineHash
	for _, sibling := range proof[:last] {
		right = crypto.Keccak256Hash(sibling[:], right[:])
	}
	require.Equal(t, []any{[32]byte(*f.epoch.MachineHash), proof, proof[last], [32]byte(right)}, args)
}
