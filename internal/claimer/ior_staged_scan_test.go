// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"errors"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestIORStagedDiagnosticReportsFirstAcceptanceFactAtSelectedHead(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Finalized, model.DefaultBlock_Safe, model.DefaultBlock_Latest} {
		for _, foreclosed := range []bool{false, true} {
			name := policy.String() + "/reader"
			if foreclosed {
				name = policy.String() + "/foreclosed"
			}
			t.Run(name, func(t *testing.T) {
				s, repo, chain, app, logs := newIORDiagnosticFixture(t)
				s.defaultBlock, s.claimObserver.policy = policy, policy
				epoch := iorEpoch(app)
				repo.epochs = map[uint64]*model.Epoch{epoch.Index: epoch}
				chain.stage = &repository.EpochEvent{Block: *epoch.StagedAtBlock, TransactionHash: *epoch.StagedTransactionHash}
				acceptance := repository.EpochEvent{Block: 101, TransactionHash: common.HexToHash("0xacce")}
				repo.covering = &repository.CoveringClaimAcceptance{WindowEnd: epoch.LastBlock, EpochEvent: acceptance}

				for range 2 {
					require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
				}
				require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
				require.Empty(t, claimerIORRecords(t, logs, claimerIORAccepted))
				require.Equal(t, model.EpochStatus_ClaimStaged, epoch.Status)

				// The fact projection and local verdict own the epoch fields.
				epoch.AcceptedAtBlock, epoch.AcceptedTransactionHash = &acceptance.Block, &acceptance.TransactionHash
				epoch.Status = model.EpochStatus_ClaimAccepted
				if foreclosed {
					app.ForecloseBlock = 102
				}
				for range 2 {
					require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 102))
				}
				records := claimerIORRecords(t, logs, claimerIORAccepted)
				require.Len(t, records, 1)
				require.Equal(t, "ERROR", records[0]["level"])
				require.Equal(t, "claim_facts", records[0]["observation_source"])
				require.Equal(t, acceptance.TransactionHash.Hex(), records[0]["accepted_transaction"])
				require.EqualValues(t, acceptance.Block, records[0]["accepted_at_block"])
				require.Empty(t, claimerIORRecords(t, logs, "ior_result_foreclosed"))
				require.Equal(t, model.ApplicationStatus_OK, app.Status)
			})
		}
	}
}

func TestIORProvisionalStageRefreshDoesNotRewriteSubmission(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Safe, model.DefaultBlock_Latest} {
		t.Run(policy.String(), func(t *testing.T) {
			s, repo, chain, app, logs := newIORDiagnosticFixture(t)
			s.defaultBlock, s.claimObserver.policy = policy, policy
			app.ConsensusType = model.Consensus_Quorum
			epoch := iorEpoch(app)
			submission := repository.EpochEvent{Block: 44, TransactionHash: common.HexToHash("0x444")}
			epoch.SubmittedAtBlock, epoch.SubmittedTransactionHash = &submission.Block, &submission.TransactionHash
			repo.epochs = map[uint64]*model.Epoch{epoch.Index: epoch}
			original := repository.EpochEvent{Block: *epoch.StagedAtBlock, TransactionHash: *epoch.StagedTransactionHash}

			// The old stage is absent on the selected head. The old vote remains independent evidence.
			require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
			require.Empty(t, claimerIORRecords(t, logs, claimerIORStage))
			require.Equal(t, submission.TransactionHash, *epoch.SubmittedTransactionHash)

			replacement := repository.EpochEvent{Block: original.Block + 1, TransactionHash: common.HexToHash("0xcafe")}
			chain.stage = &replacement
			conflict := repository.ErrNoUpdate
			var writes int
			repo.refresh = func(fact repository.ClaimFact) error {
				writes++
				require.Equal(t, repository.ClaimFact{
					WindowEnd: epoch.LastBlock, Machine: *epoch.ChainMachineHash, Outputs: *epoch.ChainOutputsRoot,
					Stage: &replacement, ReplacedStage: &original,
				}, fact)
				if writes == 1 {
					return conflict
				}
				epoch.StagedTransactionHash = &fact.Stage.TransactionHash
				return nil
			}
			require.ErrorIs(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100), conflict)
			require.Equal(t, original.Block, *epoch.StagedAtBlock)
			require.Equal(t, original.TransactionHash, *epoch.StagedTransactionHash)
			require.Empty(t, claimerIORRecords(t, logs, claimerIORStage))
			require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 101))
			require.Equal(t, replacement.Block, *epoch.StagedAtBlock)
			require.Equal(t, replacement.TransactionHash, *epoch.StagedTransactionHash)
			require.Equal(t, submission.Block, *epoch.SubmittedAtBlock)
			require.Equal(t, submission.TransactionHash, *epoch.SubmittedTransactionHash)
			require.Equal(t, model.EpochStatus_ClaimStaged, epoch.Status)
			records := claimerIORRecords(t, logs, claimerIORStage)
			require.Len(t, records, 1)
			require.EqualValues(t, replacement.Block, records[0]["staged_at_block"])
			require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 101))
			require.Equal(t, 2, writes, "an unchanged locator needs no second write")
			require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
		})
	}
}

func TestIORStageDiagnosticRetriesUnavailableCanonicalStage(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Safe, model.DefaultBlock_Latest} {
		t.Run(policy.String(), func(t *testing.T) {
			s, repo, chain, app, logs := newIORDiagnosticFixture(t)
			s.defaultBlock, s.claimObserver.policy = policy, policy
			epoch := iorEpoch(app)
			repo.epochs = map[uint64]*model.Epoch{epoch.Index: epoch}
			chain.stageErr = txsender.ErrNonCanonical
			require.ErrorIs(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100), txsender.ErrNonCanonical)
			require.Empty(t, claimerIORRecords(t, logs, claimerIORStage))
			require.Empty(t, claimerIORRecords(t, logs, claimerIORAccepted))
			require.Empty(t, repo.facts)
			chain.stageErr = nil
			chain.stage = &repository.EpochEvent{Block: *epoch.StagedAtBlock, TransactionHash: *epoch.StagedTransactionHash}
			require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 101))
			require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
		})
	}
}

func TestIORHealthyStagedFactsProduceNoDiagnostic(t *testing.T) {
	s, repo, _, app, logs := newIORDiagnosticFixture(t)
	epoch := iorEpoch(app)
	epoch.CalculatedOutputsRoot = new(*epoch.TxBufferDataBlock)
	repo.readErr = errors.New("unnecessary coverage read")
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
	require.Empty(t, claimerIORRecords(t, logs, claimerIORStage))
	require.Empty(t, claimerIORRecords(t, logs, claimerIORAccepted))
	require.Empty(t, s.iorStages)
}

func TestIORUnconfirmedCoverageKeepsStagingNoticeActive(t *testing.T) {
	s, repo, _, app, logs := newIORDiagnosticFixture(t)
	epoch := iorEpoch(app)
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
	key := iorStageKey{app.ID, epoch.Index}
	notice := s.iorStages[key]
	notice.reportedAt = time.Now().Add(-iorStageWarningInterval)
	s.iorStages[key] = notice

	failure := errors.New("acceptance coverage unavailable")
	repo.readErr = failure
	require.ErrorIs(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 101), failure)
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
	require.Equal(t, notice, s.iorStages[key])

	repo.readErr = nil
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 101))
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 2)
	require.Empty(t, claimerIORRecords(t, logs, claimerIORAccepted))
	require.Empty(t, claimerIORRecords(t, logs, claimerIORInputsFinalized))
	require.Equal(t, model.EpochStatus_ClaimStaged, epoch.Status)
}

func TestProvisionalIORForeclosureIsDeduplicatedAndAcceptanceRemainsObservable(t *testing.T) {
	s, repo, chain, app, logs := newIORDiagnosticFixture(t)
	s.defaultBlock, s.claimObserver.policy = model.DefaultBlock_Safe, model.DefaultBlock_Safe
	app.ForecloseBlock = 100
	epoch := iorEpoch(app)
	repo.epochs = map[uint64]*model.Epoch{epoch.Index: epoch}
	chain.stage = &repository.EpochEvent{Block: *epoch.StagedAtBlock, TransactionHash: *epoch.StagedTransactionHash}
	for range 2 {
		require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
	}
	require.Len(t, claimerIORRecords(t, logs, "ior_foreclosure_provisional"), 1)
	require.False(t, s.iorStages[iorStageKey{app.ID, epoch.Index}].closed)
	chain.foreclosureAt = func() (bool, error) { return false, nil }
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 101))
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
	repo.covering = &repository.CoveringClaimAcceptance{WindowEnd: epoch.LastBlock,
		EpochEvent: repository.EpochEvent{Block: 102, TransactionHash: common.HexToHash("0xabc")}}
	epoch.AcceptedAtBlock = &repo.covering.Block
	epoch.Status = model.EpochStatus_ClaimAccepted
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 102))
	require.Len(t, claimerIORRecords(t, logs, claimerIORAccepted), 1)
}
