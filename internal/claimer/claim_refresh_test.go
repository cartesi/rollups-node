// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func claimRefreshEpoch(api *watchRPCHistory, app *model.Application) *model.Epoch {
	epoch := makeStagedEpoch(app, 2, 40)
	epoch.LastBlock = 29
	epoch.ChainMachineHash, epoch.ChainOutputsRoot = &api.machine, &api.roots
	epoch.StagedTransactionHash = new(api.logs[0].TxHash)
	return epoch
}

func claimWatchReceipt(log types.Log, logs ...*types.Log) *types.Receipt {
	return &types.Receipt{TxHash: log.TxHash, BlockNumber: new(big.Int).SetUint64(log.BlockNumber),
		BlockHash: log.BlockHash, Status: types.ReceiptStatusSuccessful, Logs: append([]*types.Log{}, logs...)}
}

func TestProvisionalObserverRefreshesMatchingStageMetadataAtSelectedView(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Latest, model.DefaultBlock_Safe} {
		for _, sameHeight := range []bool{false, true} {
			t.Run(policy.String()+map[bool]string{false: "/new block", true: "/same block"}[sameHeight], func(t *testing.T) {
				chain, api, app := newClaimScanHistory(t)
				chain.defaultBlock = policy
				epoch := claimRefreshEpoch(api, app)
				old := api.logs[0]
				// The vote transaction was re-included, but it no longer emitted the stage.
				api.receipts = map[common.Hash]*types.Receipt{old.TxHash: claimWatchReceipt(old)}
				if !sameHeight {
					api.clock.SetUint64(46)
				}
				raw := watchLog(api, watchStageTopic, big.NewInt(29), api.clock.Uint64(), 1)
				raw.TxHash = common.HexToHash("0xcafe")
				api.logs = []types.Log{raw}
				replacement, err := chain.findReplacementStage(t.Context(), app, epoch, chain.observed)
				require.NoError(t, err)
				require.Equal(t, &repository.EpochEvent{Block: raw.BlockNumber, TransactionHash: raw.TxHash}, replacement)
				require.Equal(t, old.TxHash, *epoch.StagedTransactionHash, "the lookup waits for the caller's atomic write")
				require.Equal(t, uint64(40), *epoch.StagedAtBlock)
				require.Len(t, api.filters, 1)
				require.EqualValues(t, raw.BlockNumber, api.filters[0].FromBlock.ToInt().Uint64())
				require.EqualValues(t, raw.BlockNumber, api.filters[0].ToBlock.ToInt().Uint64())
			})
		}
	}
}

func TestProvisionalObserverRejectsInconsistentStageReplacement(t *testing.T) {
	for _, conflict := range []string{otherEpochCase, "different root", "different block", "removed event", "duplicate stage"} {
		t.Run(conflict, func(t *testing.T) {
			chain, api, app := newClaimScanHistory(t)
			epoch := claimRefreshEpoch(api, app)
			original := *epoch.StagedTransactionHash
			api.clock.SetUint64(46)
			raw := watchLog(api, watchStageTopic, big.NewInt(29), 46, 1)
			raw.TxHash = common.HexToHash("0xcafe")
			switch conflict {
			case otherEpochCase:
				raw.Data[31] = 39
			case "different root":
				raw.Data[63] ^= 1
			case "different block":
				raw.BlockNumber = 47
			case "removed event":
				raw.Removed = true
			}
			api.getLogs = func(uint64, uint64) ([]types.Log, error) {
				if conflict == "duplicate stage" {
					other := raw
					other.Index++
					other.TxHash = common.HexToHash("0xbee")
					return []types.Log{raw, other}, nil
				}
				return []types.Log{raw}, nil
			}
			replacement, err := chain.findReplacementStage(t.Context(), app, epoch, chain.observed)
			require.ErrorIs(t, err, txsender.ErrInconclusive)
			require.Nil(t, replacement)
			require.Equal(t, original, *epoch.StagedTransactionHash)
			require.Equal(t, uint64(40), *epoch.StagedAtBlock)
		})
	}
}

func TestUnchangedCanonicalStageLocatorDoesNotRescanHistory(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	epoch := claimRefreshEpoch(api, app)
	raw := api.logs[0]
	api.receipts = map[common.Hash]*types.Receipt{raw.TxHash: claimWatchReceipt(raw, &raw)}
	replacement, err := chain.findReplacementStage(t.Context(), app, epoch, chain.observed)
	require.NoError(t, err)
	require.Equal(t, &repository.EpochEvent{Block: raw.BlockNumber, TransactionHash: raw.TxHash}, replacement)
	require.Empty(t, api.filters)
	require.Zero(t, api.claimReads)
}

func TestQuorumFirstEqualVoteCanBelongToAnotherSigner(t *testing.T) {
	t.Run("complete", func(t *testing.T) { requireFirstQuorumVote(t, 41, false) })
	t.Run("missing equal vote log", func(t *testing.T) { requireFirstQuorumVote(t, 41, true) })
}

func TestQuorumFirstEqualVoteRespectsSelectedHeadAndCanResume(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	app.ConsensusType = model.Consensus_Quorum
	epoch := makeComputedEpoch(app, 2)
	epoch.LastBlock = 29
	voteLog := watchVote(api, 101, 1, common.HexToAddress("0xcafe"), *epoch.MachineHash, *epoch.TxBufferDataBlock)
	api.logs = []types.Log{voteLog}
	api.votesThrough = func(height uint64) uint64 {
		if height >= 101 {
			return 1
		}
		return 0
	}
	vote, err := chain.firstEqualVote(t.Context(), app, epoch, 30, chain.observed)
	require.NoError(t, err)
	require.Nil(t, vote)
	require.Empty(t, api.filters)
	api.head = 101
	chain.observed = txsender.BlockRef{Number: 101, Hash: api.header(101).Hash()}
	vote, err = chain.firstEqualVote(t.Context(), app, epoch, 101, chain.observed)
	require.NoError(t, err)
	require.Equal(t, &repository.EpochEvent{Block: 101, TransactionHash: voteLog.TxHash}, vote)
	require.Len(t, api.filters, 1)
	require.EqualValues(t, 101, api.filters[0].FromBlock.ToInt().Uint64())
}

func TestRepairedStageAndAcceptanceBetweenPollsPublishTogether(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Latest, model.DefaultBlock_Safe} {
		t.Run(policy.String(), func(t *testing.T) {
			s, repo, chain, app, _ := newIORDiagnosticFixture(t)
			s.claimObserver.policy = policy
			epoch := iorEpoch(app)
			original := repository.EpochEvent{Block: *epoch.StagedAtBlock, TransactionHash: *epoch.StagedTransactionHash}
			repo.epochs = map[uint64]*model.Epoch{epoch.LastBlock / app.EpochLength: epoch}
			chain.stage = &repository.EpochEvent{Block: 82, TransactionHash: common.HexToHash("0xcafe")}
			fact := observerFact(epoch.LastBlock, 82, *epoch.ChainMachineHash, *epoch.ChainOutputsRoot)
			fact.Stage = nil
			fact.Acceptance = &types.Log{BlockNumber: 91, TxHash: common.HexToHash("0xacc")}
			require.NoError(t, s.claimObserver.publishClaimFacts(t.Context(), app, 90, observerBatch(100, fact)))
			require.Equal(t, []repository.ClaimFact{{
				WindowEnd: epoch.LastBlock, Stage: chain.stage, ReplacedStage: &original,
				Acceptance: &repository.EpochEvent{Block: 91, TransactionHash: fact.Acceptance.TxHash},
				Machine:    *epoch.ChainMachineHash, Outputs: *epoch.ChainOutputsRoot,
			}}, repo.facts[app.ID])
			require.Equal(t, uint64(100), repo.factCoverage[app.ID])
		})
	}
}

func TestReplacementStageCannotCertifyRemovedObservationHead(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	epoch := claimRefreshEpoch(api, app)
	api.clock.SetUint64(46)
	raw := watchLog(api, watchStageTopic, big.NewInt(29), 46, 1)
	raw.TxHash = common.HexToHash("0xcafe")
	api.getLogs = func(uint64, uint64) ([]types.Log, error) {
		original := api.header(api.head)
		replacement := types.CopyHeader(original)
		replacement.Extra = []byte("reorganization during stage recovery")
		api.headers[api.head] = replacement
		api.byHash[replacement.Hash()] = api.head
		return []types.Log{raw}, nil
	}
	replacement, err := chain.findReplacementStage(t.Context(), app, epoch, chain.observed)
	require.ErrorIs(t, err, txsender.ErrNonCanonical)
	require.Nil(t, replacement)
	require.Equal(t, uint64(40), *epoch.StagedAtBlock)
}
