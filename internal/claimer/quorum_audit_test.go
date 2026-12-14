// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"context"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func TestQuorumStagingPreservesLocalVoteIdentityThroughBothObservationPaths(t *testing.T) {
	for _, path := range []string{"submitted to staged", "refresh staged"} {
		for _, evidence := range []string{"canonical own vote", "re-included own vote", "only peer votes", "reader mode"} {
			t.Run(path+"/"+evidence, func(t *testing.T) {
				chain, api, app := newClaimScanHistory(t)
				app.ConsensusType = model.Consensus_Quorum
				epoch := makeComputedEpoch(app, 2)
				machine, outputs := *epoch.MachineHash, *epoch.TxBufferDataBlock
				own := common.HexToAddress("0xa")
				peer := common.HexToAddress("0xb")
				earlierSender, laterSender := own, peer
				if evidence != "canonical own vote" {
					earlierSender, laterSender = peer, own
				}
				if evidence == "only peer votes" || evidence == "reader mode" {
					laterSender = common.HexToAddress("0xc")
				}
				first := watchVote(api, 41, 0, earlierSender, machine, outputs)
				second := watchVote(api, 42, 1, laterSender, machine, outputs)
				api.logs = []types.Log{first, second}
				api.votesThrough = func(height uint64) uint64 {
					if height >= 42 {
						return 2
					}
					if height >= 41 {
						return 1
					}
					return 0
				}
				submitted, err := chain.firstEqualVote(t.Context(), app, epoch, epoch.LastBlock+1, chain.observed)
				require.NoError(t, err)
				require.Equal(t, &repository.EpochEvent{Block: 41, TransactionHash: first.TxHash}, submitted)
				stage := repository.EpochEvent{Block: 42, TransactionHash: second.TxHash}
				if path == "refresh staged" {
					stage.Block = 43
				}
				require.NotEqual(t, stage.TransactionHash, submitted.TransactionHash)
				require.Less(t, submitted.Block, stage.Block)
			})
		}
	}
}

func TestUnrelatedClaimEventCannotSetDivergenceForTheSelectedEpoch(t *testing.T) {
	for _, path := range []string{"computed acceptance", "submitted staging"} {
		for _, identity := range []string{"application", "epoch"} {
			t.Run(path+"/"+identity, func(t *testing.T) {
				observer, repo, chain, app := observerFixture(t)
				selected := makeComputedEpoch(app, 2)
				repo.epochs = map[uint64]*model.Epoch{selected.Index: selected}
				if path == "submitted staging" {
					selected.Status = model.EpochStatus_ClaimSubmitted
				}
				unrelated := observerFact(39, 45, common.HexToHash("0xbad"), common.HexToHash("0x99"))
				if path == "computed acceptance" {
					unrelated.Acceptance = unrelated.Stage
					unrelated.Stage = nil
				}
				chain.scan = func(_ context.Context, _ *model.Application, _ uint64, _ *claimRead) (*claimScan, error) {
					if identity == "application" {
						return observerBatch(60), nil
					}
					return observerBatch(60, unrelated), nil
				}
				_, err := observer.observe(t.Context(), 60)
				require.NoError(t, err)
				require.Equal(t, model.ApplicationStatus_OK, app.Status)
				require.Zero(t, repo.statusCalls)
				require.Nil(t, selected.ChainMachineHash)
				require.Nil(t, selected.AcceptedAtBlock)
			})
		}
	}
}
