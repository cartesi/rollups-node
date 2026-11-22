// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

const (
	claimerIORInputsFinalized = "ior_inputs_finalized"
	claimerIORStage           = "ior_result_staged"
	claimerIORAccepted        = "ior_result_accepted"
	claimerIORObservedBlock   = uint64(100)
	claimerIORRootState       = "IOR"
	claimerHealthyRootState   = "healthy"
)

func claimerIORRecords(t *testing.T, logs *bytes.Buffer, condition string) []map[string]any {
	t.Helper()
	var records []map[string]any
	decoder := json.NewDecoder(bytes.NewReader(logs.Bytes()))
	for decoder.More() {
		var record map[string]any
		require.NoError(t, decoder.Decode(&record))
		if record["condition"] == condition {
			records = append(records, record)
		}
	}
	return records
}

func TestIORSubmittedClaimObservationReportsVerifiedStage(t *testing.T) {
	for _, status := range []model.EpochStatus{model.EpochStatus_ClaimComputed, model.EpochStatus_ClaimSubmitted} {
		t.Run(status.String(), func(t *testing.T) {
			s, repo, _, app, logs := newIORDiagnosticFixture(t)
			app.ClaimStagingPeriod = 20
			epoch := iorEpoch(app)
			epoch.Status = status
			repo.page = repository.ClaimPage{ApplicationID: app.ID, Work: []repository.ClaimWork{{Application: app, Epoch: epoch}}}
			require.NoError(t, s.observeClaimDiagnostics(t.Context(), 100))
			records := claimerIORRecords(t, logs, claimerIORStage)
			require.Len(t, records, 1)
			require.EqualValues(t, *epoch.StagedAtBlock, records[0]["staged_at_block"])
			require.Equal(t, "100", records[0]["acceptance_from_contract_block"])
			require.Equal(t, "value", records[0]["cause"])
			require.Zero(t, repo.statusCalls)
		})
	}
}

func TestIORStoredStageObservationPrecedesWaitAndReaderReturns(t *testing.T) {
	for _, submits := range []bool{false, true} {
		t.Run(fmt.Sprint(submits), func(t *testing.T) {
			s, _, _, app, logs := newIORDiagnosticFixture(t)
			s.submissionEnabled = submits
			app.ClaimStagingPeriod = 25
			epoch := iorEpoch(app)
			require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 81))
			record := claimerIORRecords(t, logs, claimerIORStage)
			require.Len(t, record, 1)
			require.Equal(t, "105", record[0]["acceptance_from_contract_block"])
			require.Empty(t, claimerIORRecords(t, logs, claimerIORAccepted))
		})
	}
}

func TestIORClaimStatusDiagnosticsRequireSuccessfulProjection(t *testing.T) {
	s, repo, _, app, logs := newIORDiagnosticFixture(t)
	epoch := iorEpoch(app)
	repo.readErr = errors.New("cannot read committed facts")
	require.ErrorIs(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100), repo.readErr)
	require.Empty(t, claimerIORRecords(t, logs, claimerIORStage))
	require.Empty(t, claimerIORRecords(t, logs, claimerIORAccepted))
	repo.readErr = nil
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
}

func TestIORStoredStageDiagnosticsFollowChangedBlock(t *testing.T) {
	s, repo, chain, app, logs := newIORDiagnosticFixture(t)
	s.claimObserver.policy, s.defaultBlock = model.DefaultBlock_Safe, model.DefaultBlock_Safe
	epoch := iorEpoch(app)
	repo.epochs = map[uint64]*model.Epoch{epoch.Index: epoch}
	app.ClaimStagingPeriod = 20
	chain.stage = &repository.EpochEvent{Block: 80, TransactionHash: *epoch.StagedTransactionHash}
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
	chain.stage = &repository.EpochEvent{Block: 83, TransactionHash: *epoch.StagedTransactionHash}
	repo.refresh = func(fact repository.ClaimFact) error {
		require.EqualValues(t, 80, fact.ReplacedStage.Block)
		require.EqualValues(t, 83, fact.Stage.Block)
		require.Equal(t, fact.ReplacedStage.TransactionHash, fact.Stage.TransactionHash)
		require.Equal(t, *epoch.ChainOutputsRoot, fact.Outputs)
		return nil
	}
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
	records := claimerIORRecords(t, logs, claimerIORStage)
	require.Len(t, records, 2)
	require.Equal(t, "103", records[1]["acceptance_from_contract_block"])
}

func TestClaimerRetriesStageRefreshAfterLockTimeout(t *testing.T) {
	s, repo, chain, app, logs := newIORDiagnosticFixture(t)
	ctx := t.Context()
	head := &claimerBlockchainMock{}
	head.On("getDefaultBlockNumber", ctx).Return(big.NewInt(100), nil).Twice()
	s.blockchain = head
	s.claimObserver.policy, s.defaultBlock = model.DefaultBlock_Safe, model.DefaultBlock_Safe
	repo.apps = nil // The diagnostic page owns this stage refresh.
	app.ClaimStagingPeriod = 20
	epoch := iorEpoch(app)
	repo.epochs = map[uint64]*model.Epoch{epoch.Index: epoch}
	repo.page = repository.ClaimPage{ApplicationID: app.ID, Work: []repository.ClaimWork{{Application: app, Epoch: epoch}}}
	chain.stage = &repository.EpochEvent{Block: 83, TransactionHash: *epoch.StagedTransactionHash}

	var refreshes int
	repo.refresh = func(fact repository.ClaimFact) error {
		refreshes++
		require.EqualValues(t, 80, fact.ReplacedStage.Block)
		require.Equal(t, chain.stage, fact.Stage)
		if refreshes == 1 {
			return fmt.Errorf("refreshing stage: %w", repository.ErrLockTimeout)
		}
		return nil
	}

	reschedule, err := s.Tick(ctx)
	require.NoError(t, err)
	require.False(t, reschedule)
	require.Contains(t, logs.String(), `"level":"WARN"`)
	require.Contains(t, logs.String(), "retrying at the next tick")
	require.NotContains(t, logs.String(), `"level":"ERROR"`)
	require.EqualValues(t, 80, *epoch.StagedAtBlock)
	require.Empty(t, claimerIORRecords(t, logs, claimerIORStage))

	_, err = s.Tick(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, refreshes)
	require.EqualValues(t, 83, *epoch.StagedAtBlock)
	records := claimerIORRecords(t, logs, claimerIORStage)
	require.Len(t, records, 1)
	require.Equal(t, "103", records[0]["acceptance_from_contract_block"])
	head.AssertExpectations(t)
}

func TestClaimerRetriesQuorumReconciliationAfterLockTimeout(t *testing.T) {
	for _, tc := range []struct {
		name     string
		otherErr error
	}{
		{name: "lock only"},
		{name: "with another failure", otherErr: errors.New("reading claim diagnostics failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, repo, _, app, logs := newIORDiagnosticFixture(t)
			ctx := t.Context()
			head := &claimerBlockchainMock{}
			head.On("getDefaultBlockNumber", ctx).Return(big.NewInt(100), nil).Twice()
			s.blockchain = head
			repo.apps = nil // Exercise reconciliation from the Quorum vote page.
			app.ConsensusType = model.Consensus_Quorum
			epoch := makeComputedEpoch(app, 3)
			repo.epochs = map[uint64]*model.Epoch{epoch.Index: epoch}
			repo.quorumHook = func(repository.ClaimCursor) (repository.ClaimPage, error) {
				return repository.ClaimPage{
					ApplicationID: app.ID, Work: []repository.ClaimWork{{Application: app, Epoch: epoch}},
				}, nil
			}
			repo.readErr = tc.otherErr
			reconciliations := 0
			repo.verdict = func(request repository.EpochClaimRequest) (repository.EpochClaimResult, error) {
				require.Equal(t, app.ID, request.ApplicationID)
				require.Equal(t, epoch.Index, request.Index)
				reconciliations++
				if reconciliations == 1 {
					return repository.EpochClaimResult{}, fmt.Errorf("reconciling verdict: %w", repository.ErrLockTimeout)
				}
				return repository.EpochClaimResult{Status: model.EpochStatus_ClaimComputed}, nil
			}

			reschedule, err := s.Tick(ctx)
			require.False(t, reschedule)
			if tc.otherErr == nil {
				require.NoError(t, err)
				require.Contains(t, logs.String(), `"level":"WARN"`)
				require.Contains(t, logs.String(), "retrying at the next tick")
				require.NotContains(t, logs.String(), `"level":"ERROR"`)
			} else {
				require.ErrorIs(t, err, tc.otherErr)
				require.ErrorIs(t, err, repository.ErrLockTimeout)
			}

			repo.readErr = nil
			_, err = s.Tick(ctx)
			require.NoError(t, err)
			require.Equal(t, 2, reconciliations)
			head.AssertExpectations(t)
		})
	}
}

func TestIORStageRepeatsUntilCoveringAcceptance(t *testing.T) {
	s, repo, _, app, logs := newIORDiagnosticFixture(t)
	epoch := iorEpoch(app)
	ctx := t.Context()
	require.NoError(t, s.observeClaimDiagnostic(ctx, app, epoch, 100))
	require.NoError(t, s.observeClaimDiagnostic(ctx, app, epoch, 100))
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
	key := iorStageKey{app.ID, epoch.Index}
	notice := s.iorStages[key]
	notice.reportedAt = time.Now().Add(-2 * iorStageWarningInterval)
	s.iorStages[key] = notice
	require.NoError(t, s.observeClaimDiagnostic(ctx, app, epoch, 100))
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 2)
	repo.covering = &repository.CoveringClaimAcceptance{WindowEnd: epoch.LastBlock + 10,
		EpochEvent: repository.EpochEvent{Block: 99, TransactionHash: common.HexToHash("0x99")}}
	require.NoError(t, s.observeClaimDiagnostic(ctx, app, epoch, 100))
	require.NoError(t, s.observeClaimDiagnostic(ctx, app, epoch, 101))
	records := claimerIORRecords(t, logs, claimerIORInputsFinalized)
	require.Len(t, records, 1)
	require.EqualValues(t, 99, records[0]["event_block"])
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 2)
}

func TestIORForeclosureEndsStageNoticeAfterProjection(t *testing.T) {
	s, _, _, app, logs := newIORDiagnosticFixture(t)
	epoch := iorEpoch(app)
	ctx := t.Context()
	require.NoError(t, s.observeClaimDiagnostic(ctx, app, epoch, 100))
	app.ForecloseBlock = 101
	epoch.Foreclosed = true
	require.NoError(t, s.observeClaimDiagnostic(ctx, app, epoch, 101))
	require.NoError(t, s.observeClaimDiagnostic(ctx, app, epoch, 102))
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
	closed := claimerIORRecords(t, logs, "ior_result_foreclosed")
	require.Len(t, closed, 1)
	require.EqualValues(t, 101, closed[0]["foreclose_block"])
	require.Equal(t, model.EpochStatus_ClaimStaged, epoch.Status)
}

func TestClaimObserverWarnsOnceForZeroStagingPeriod(t *testing.T) {
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		t.Run(consensus.String(), func(t *testing.T) {
			observer, repo, chain, app := observerFixture(t)
			var logs bytes.Buffer
			observer.logger = slog.New(slog.NewJSONHandler(&logs, nil))
			app.ClaimStagingPeriod, app.ConsensusType = 0, consensus
			epoch := makeComputedEpoch(app, 1)
			machine, declared := *epoch.MachineHash, *epoch.TxBufferDataBlock
			fact := observerFact(19, 25, machine, declared)
			fact.Acceptance = &types.Log{
				BlockNumber: 25, BlockHash: common.HexToHash("0x25"), TxHash: common.HexToHash("0x2"),
			}
			repo.roots[19] = readyRoots(machine, declared)
			chain.scan = func(context.Context, *model.Application, uint64, *claimRead) (*claimScan, error) {
				batch := observerBatch(29, fact)
				batch.Read.Accepted = big.NewInt(1)
				return batch, nil
			}
			for range 2 {
				_, err := observer.observe(t.Context(), 29)
				require.NoError(t, err)
			}
			records := claimerIORRecords(t, &logs, "zero_claim_staging_period")
			require.Len(t, records, 1)
			require.Equal(t, "WARN", records[0]["level"])
			require.Equal(t, float64(0), records[0]["claim_staging_period"])
			require.Contains(t, records[0]["msg"], "accepted in its staging block")
			require.Contains(t, records[0]["msg"], "defect in this node")
			require.Contains(t, records[0]["msg"], "see the stage after accept")
		})
	}
}

func TestIORAcceptanceCannotCloseNoticeWithoutCoherentReference(t *testing.T) {
	s, repo, _, app, logs := newIORDiagnosticFixture(t)
	epoch := iorEpoch(app)
	ctx := t.Context()
	repo.covering = &repository.CoveringClaimAcceptance{WindowEnd: epoch.LastBlock,
		EpochEvent: repository.EpochEvent{Block: 110, TransactionHash: common.HexToHash("0x110")}}
	setMatchingIORAcceptance(epoch, repo.covering.EpochEvent)
	require.NoError(t, s.observeClaimDiagnostic(ctx, app, epoch, 100))
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
	require.Empty(t, claimerIORRecords(t, logs, claimerIORAccepted))
	require.Empty(t, claimerIORRecords(t, logs, claimerIORInputsFinalized))
	epoch.Status = model.EpochStatus_ClaimAccepted
	require.NoError(t, s.observeClaimDiagnostic(ctx, app, epoch, 110))
	require.Len(t, claimerIORRecords(t, logs, claimerIORAccepted), 1)
}

func TestIORProvisionalUnstagedReadSuppressesStoredStageReminder(t *testing.T) {
	s, repo, chain, app, logs := newIORDiagnosticFixture(t)
	s.defaultBlock, s.claimObserver.policy = model.DefaultBlock_Latest, model.DefaultBlock_Latest
	epoch := iorEpoch(app)
	repo.epochs = map[uint64]*model.Epoch{epoch.Index: epoch}
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
	require.Empty(t, claimerIORRecords(t, logs, claimerIORStage))
	chain.stage = &repository.EpochEvent{Block: *epoch.StagedAtBlock, TransactionHash: *epoch.StagedTransactionHash}
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
}

func iorEpoch(app *model.Application) *model.Epoch {
	epoch := makeStagedEpoch(app, 3, 80)
	epoch.CalculatedOutputsRoot = new(common.HexToHash("0xbad"))
	return epoch
}

func TestIOREmptyWindowAcceptanceClosesPriorNoticeAfterRestart(t *testing.T) {
	service, repo, chain, app, logs := newIORDiagnosticFixture(t)
	epoch := iorEpoch(app)
	repo.factCoverage = map[int64]uint64{app.ID: 100}
	event := repository.EpochEvent{Block: 105, TransactionHash: common.HexToHash("0x105")}
	covering := &repository.CoveringClaimAcceptance{WindowEnd: epoch.LastBlock + 10, EpochEvent: event}
	chain.readCovering = func(from uint64, at txsender.BlockRef) (*repository.CoveringClaimAcceptance, error) {
		if at.Number < event.Block {
			return nil, nil
		}
		require.LessOrEqual(t, from, event.Block)
		return covering, nil
	}
	// The covering window contains no local epoch row.
	require.NoError(t, service.observeClaimDiagnostic(t.Context(), app, epoch, 100))
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
	repo.factCoverage[app.ID] = event.Block
	require.NoError(t, service.observeClaimDiagnostic(t.Context(), app, epoch, event.Block))
	records := claimerIORRecords(t, logs, claimerIORInputsFinalized)
	require.Len(t, records, 1)
	require.Equal(t, event.TransactionHash.Hex(), records[0]["event_transaction"])
	restart := &Service{claimObserver: service.claimObserver, defaultBlock: service.defaultBlock}
	restart.Logger = service.Logger
	require.NoError(t, restart.observeClaimDiagnostic(t.Context(), app, epoch, event.Block))
	require.Len(t, claimerIORRecords(t, logs, claimerIORInputsFinalized), 2)
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
}
