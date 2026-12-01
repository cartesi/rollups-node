// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

func (f *collectionFixture) requireStepReceipt(receipt *types.Receipt, id itournament.MatchId, winner model.CommitmentSide) {
	f.t.Helper()
	f.requireMatchWinner(receipt, id, winner)
	match := crypto.Keccak256Hash(id.CommitmentOne[:], id.CommitmentTwo[:])
	for _, entry := range receipt.Logs {
		event, err := f.child.contract.ParseMatchDeleted(*entry)
		if err == nil && entry.Address == f.child.address && match == common.Hash(event.MatchIdHash) {
			const contractSTEP = 0
			f.r.EqualValues(contractSTEP, event.Reason)
			return
		}
	}
	f.t.Fatal("receipt must include STEP for the requested match")
}
