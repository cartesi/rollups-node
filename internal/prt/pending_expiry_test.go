// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"fmt"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

func TestPendingDefenseReleasesPriorityAtLastLegalBlock(t *testing.T) {
	for _, offset := range []uint64{0, 1, 2} {
		t.Run(fmt.Sprintf("pending deadline head+%d", offset), func(t *testing.T) {
			checkPendingDefenseExpiry(t, offset)
		})
	}
}

func checkPendingDefenseExpiry(t *testing.T, offset uint64) {
	f, join, _ := preparePRTAction(t, joinTournament)
	other := addSecondStageApplication(f)
	path := disputePath{app: other, epoch: f.epoch, head: f.block}
	id := itournament.MatchId{CommitmentOne: common.HexToHash("0x11"), CommitmentTwo: common.HexToHash("0x22")}
	match := crypto.Keccak256Hash(id.CommitmentOne[:], id.CommitmentTwo[:])
	data, err := packDisputeMove("winMatchByTimeout", id, common.Hash{}, common.Hash{})
	require.NoError(t, err)
	heldDeadline := f.block.Number + offset // exclusive: with offset 1 the last legal block is the current head
	held := f.d.disputeCall(path, &model.Tournament{Address: common.HexToAddress("0x88")}, match,
		winDisputeByTimeout, data, new(big.Int), heldDeadline)
	f.factory.On("CreateDaveConsensusAdapter", other.IConsensusAddress).Unset()
	f.factory.On("CreateDaveConsensusAdapter", other.IConsensusAddress).Return(nil, txsender.ErrInconclusive)
	original, err := f.d.sender.PublishNext(t.Context(), previouslyEligibleDispute{singleAction{f.d, *held}})
	require.NoError(t, err)
	f.d.recordLiveProgress(original, held, nil, err)
	require.True(t, original.Attempted)
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
	f.d.defensesScannedAt = f.block
	pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block,
		candidates: []plannedAction{join}, planningPolicy: f.d.observedFacts}
	report, err := f.d.sender.PublishNext(t.Context(), pass)
	t.Logf("head=%d pending exclusive deadline=%d candidate deadline=%d attempted=%v err=%v",
		f.block.Number, heldDeadline, join.Deadline, report.Attempted, err)
	// Exclusive expiry: the pending can still be included only if head+1 < heldDeadline.
	require.Equal(t, f.block.Number+1 >= heldDeadline, report.Attempted,
		"the later join should wait exactly while the pending defense can still be included")
}
