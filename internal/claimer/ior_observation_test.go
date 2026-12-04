// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/iconsensus"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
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
	for _, invalid := range []bool{false, true} {
		t.Run(map[bool]string{false: claimerHealthyRootState, true: "invalid root"}[invalid], func(t *testing.T) {
			s, repo, chain := newServiceMock(t)
			var logs bytes.Buffer
			s.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			s.defaultBlock = model.DefaultBlock_Finalized
			app := makeApplication()
			epoch := makeSubmittedEpoch(app, 3)
			if invalid {
				epoch.CalculatedOutputsRoot = new(common.HexToHash("0xdecaf"))
				chain.On("getClaimStatus", mock.Anything, app, epoch, mock.Anything).
					Return(makeClaimStatus(claimStatusUnstaged, epoch, 0), nil).Once()
				ref := txsender.BlockRef{Number: claimerIORObservedBlock, Hash: deliveryHeader(claimerIORObservedBlock).Hash()}
				chain.On("claimReference", mock.Anything, claimerIORObservedBlock).Return(ref, nil).Once()
			}
			event := makeStagedEvent(app, epoch)
			chain.On("getConsensusAddress", mock.Anything, app, mock.Anything).Return(app.IConsensusAddress, nil).Once()
			chain.On("findClaimStagedEventAndSucc", mock.Anything, app, epoch, epoch.LastBlock+1, claimerIORObservedBlock).
				Return(&iconsensus.IConsensus{}, event, (*iconsensus.IConsensusClaimStaged)(nil), nil).Once()
			repo.On("UpdateEpochToStaged", mock.Anything, app.ID, epoch.Index, event.Raw.BlockNumber).Return(nil).Once()
			result := s.processSubmittedClaim(t.Context(), claimWork{app: app, epoch: epoch},
				new(big.Int).SetUint64(claimerIORObservedBlock))
			require.NoError(t, result.err)
			require.Equal(t, 1, result.progress)
			records := claimerIORRecords(t, &logs, claimerIORStage)
			if invalid {
				require.Len(t, records, 1)
				require.Equal(t, "ERROR", records[0]["level"])
				require.Equal(t, epoch.TxBufferDataBlock.Hex(), records[0]["declared_outputs_root"])
				require.Equal(t, epoch.CalculatedOutputsRoot.Hex(), records[0]["calculated_outputs_root"])
				require.Equal(t, float64(event.Raw.BlockNumber), records[0]["staged_at_block"])
				require.Equal(t, float64(app.ClaimStagingPeriod), records[0]["staging_period"])
				require.Equal(t, float64(claimerIORObservedBlock), records[0]["observation_block"])
				require.Equal(t, "claim_staged_event", records[0]["observation_source"])
			} else {
				require.Empty(t, records)
			}
			require.Equal(t, model.ApplicationStatus_OK, app.Status)
			repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			repo.AssertExpectations(t)
			chain.AssertExpectations(t)
		})
	}
}

func TestIORStoredStageObservationPrecedesWaitAndReaderReturns(t *testing.T) {
	const (
		stagedAt      = uint64(80)
		stagingPeriod = uint64(30)
		iterations    = 2
	)
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		t.Run(string(consensus), func(t *testing.T) {
			app := makeApplication()
			app.ConsensusType, app.ClaimStagingPeriod = consensus, stagingPeriod
			epochs := []*model.Epoch{makeStagedEpoch(app, 3, stagedAt), makeStagedEpoch(app, 4, stagedAt)}
			for _, epoch := range epochs {
				epoch.CalculatedOutputsRoot = new(common.HexToHash("0xdecaf"))
			}
			for _, readerMode := range []bool{false, true} {
				// Each instance starts with only persisted application/epoch state.
				s, repo, chain := newServiceMock(t)
				s.submissionEnabled = !readerMode
				var logs bytes.Buffer
				s.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
				block := stagedAt
				if readerMode {
					block += stagingPeriod
				}
				chain.On("getConsensusAddress", mock.Anything, app, mock.Anything).
					Return(app.IConsensusAddress, nil).Times(iterations * len(epochs))
				for range iterations {
					for _, epoch := range epochs {
						work := claimWork{app: app, epoch: epoch}
						_, result, done := s.stagedClaimReadyForAccept(t.Context(), work, new(big.Int).SetUint64(block))
						require.True(t, done)
						require.NoError(t, result.err)
						require.Zero(t, result.progress)
					}
				}
				records := claimerIORRecords(t, &logs, claimerIORStage)
				require.Len(t, records, len(epochs), "alternating epochs must retain separate markers and restart must reconstruct both")
				require.Equal(t, float64(epochs[0].Index), records[0]["epoch_index"])
				require.Equal(t, float64(epochs[1].Index), records[1]["epoch_index"])
				require.Equal(t, "stored", records[0]["observation_source"])
				require.Equal(t, model.ApplicationStatus_OK, app.Status)
				repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
				chain.AssertNotCalled(t, "getClaimStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
				chain.AssertExpectations(t)
			}
		})
	}
}

func TestIORClaimStatusDiagnosticsRequireSuccessfulProjection(t *testing.T) {
	const stagedAt = uint64(80)
	for _, accepted := range []bool{false, true} {
		for _, rootState := range []string{claimerHealthyRootState, claimerIORRootState, "unknown"} {
			for _, writeFails := range []bool{false, true} {
				name := "stage/" + rootState
				if accepted {
					name = "accept/" + rootState
				}
				if writeFails {
					name += "/write fails"
				}
				t.Run(name, func(t *testing.T) {
					s, repo, chain := newServiceMock(t)
					var logs bytes.Buffer
					s.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
					app := makeApplication()
					epoch := makeSubmittedEpoch(app, 3)
					switch rootState {
					case claimerIORRootState:
						epoch.CalculatedOutputsRoot = new(common.HexToHash("0xdecaf"))
					case "unknown":
						epoch.CalculatedOutputsRoot = nil
					}
					declared := *epoch.TxBufferDataBlock
					var calculated *common.Hash
					if epoch.CalculatedOutputsRoot != nil {
						calculated = new(*epoch.CalculatedOutputsRoot)
					}
					var writeErr error
					if writeFails {
						writeErr = errors.New("projection unavailable")
					}
					condition := claimerIORStage
					if accepted {
						condition = claimerIORAccepted
						repo.On("UpdateEpochWithAcceptedClaim", mock.Anything, app.ID, epoch.Index, (*common.Hash)(nil)).
							Return(writeErr).Once()
						err := s.updateEpochAcceptedFromClaimStatus(t.Context(), app, epoch,
							makeClaimStatus(claimStatusAccepted, epoch, stagedAt), "test", claimerIORObservedBlock)
						require.ErrorIs(t, err, writeErr)
					} else {
						repo.On("UpdateEpochToStaged", mock.Anything, app.ID, epoch.Index, stagedAt).Return(writeErr).Once()
						_, err := s.updateEpochStagedFromClaimStatus(t.Context(), app, epoch,
							makeClaimStatus(claimStatusStaged, epoch, stagedAt), "test", claimerIORObservedBlock)
						require.ErrorIs(t, err, writeErr)
					}
					records := claimerIORRecords(t, &logs, condition)
					if writeFails || rootState != claimerIORRootState {
						require.Empty(t, records)
					} else {
						require.Len(t, records, 1)
						require.Equal(t, "ERROR", records[0]["level"])
						require.Equal(t, "claim_status", records[0]["observation_source"])
					}
					require.Equal(t, declared, *epoch.TxBufferDataBlock)
					require.Equal(t, calculated, epoch.CalculatedOutputsRoot)
					require.Equal(t, model.ApplicationStatus_OK, app.Status)
					repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
					require.Empty(t, chain.Calls, "projection uses the supplied observation without another chain read")
					repo.AssertExpectations(t)
				})
			}
		}
	}
}

func TestIORStoredStageDiagnosticsFollowChangedBlock(t *testing.T) {
	const (
		firstStage = uint64(80)
		nextStage  = uint64(81)
		period     = uint64(30)
	)
	for _, foreclosed := range []bool{false, true} {
		name := "open"
		if foreclosed {
			name = "after foreclosure"
		}
		t.Run(name, func(t *testing.T) {
			s, _, chain := newServiceMock(t)
			var logs bytes.Buffer
			s.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			s.defaultBlock = model.DefaultBlock_Finalized
			app := makeApplication()
			app.ClaimStagingPeriod = period
			if foreclosed {
				app.ForecloseBlock = claimerIORObservedBlock
			}
			epoch := makeStagedEpoch(app, 3, firstStage)
			epoch.CalculatedOutputsRoot = new(common.HexToHash("0xdecaf"))
			stages := []uint64{firstStage, firstStage, nextStage, nextStage}
			counts := []int{1, 1, 2, 2}
			chain.On("getConsensusAddress", mock.Anything, app, mock.Anything).
				Return(app.IConsensusAddress, nil).Times(len(stages))
			for index, stagedAt := range stages {
				epoch.StagedAtBlock = new(stagedAt)
				_, result, _ := s.stagedClaimReadyForAccept(t.Context(), claimWork{app: app, epoch: epoch},
					new(big.Int).SetUint64(claimerIORObservedBlock))
				require.NoError(t, result.err)
				records := claimerIORRecords(t, &logs, claimerIORStage)
				if foreclosed {
					require.Empty(t, records, "foreclosure ends the stage alarm")
					continue
				}
				require.Len(t, records, counts[index], "same block stays quiet; a newly observed staging block reports")
				require.Equal(t, float64(stagedAt), records[len(records)-1]["staged_at_block"])
				require.Equal(t, float64(app.ForecloseBlock), records[len(records)-1]["foreclose_block"])
			}
			chain.AssertExpectations(t)
		})
	}
}

func TestIORStageRepeatsUntilCoveringAcceptance(t *testing.T) {
	s, repo, chain := newServiceMock(t)
	s.defaultBlock = model.DefaultBlock_Finalized
	var logs bytes.Buffer
	s.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	app := makeApplication()
	app.ClaimStagingPeriod = 30
	epoch := makeStagedEpoch(app, 3, 80)
	epoch.HtifTohostDataBlock[16] = 31
	head := new(big.Int).SetUint64(claimerIORObservedBlock)

	s.reportStagedIOR(app, epoch, 80, "stored", head.Uint64())
	s.reportStagedIOR(app, epoch, 80, "stored", head.Uint64())
	require.Len(t, claimerIORRecords(t, &logs, claimerIORStage), 1)
	key := iorStageKey{app.ID, epoch.Index}
	s.iorStages[key] = iorStageNotice{block: 80, reportedAt: time.Now().Add(-30 * time.Second)}
	s.reportStagedIOR(app, epoch, 80, "stored", head.Uint64())
	records := claimerIORRecords(t, &logs, claimerIORStage)
	require.Len(t, records, 2)
	require.Equal(t, "110", records[1]["acceptance_from_contract_block"])
	require.Equal(t, "length", records[1]["cause"])

	later := makeAcceptedEvent(app, makeComputedEpoch(app, epoch.Index+1))
	later.Raw.BlockNumber = head.Uint64() - 1
	ref := txsender.BlockRef{Number: head.Uint64(), Hash: deliveryHeader(head.Uint64()).Hash()}
	chain.On("getConsensusAddress", mock.Anything, app, head).Return(app.IConsensusAddress, nil).Twice()
	chain.On("claimReference", mock.Anything, head.Uint64()).Return(ref, nil).Once()
	chain.On("getClaimStatus", mock.Anything, app, epoch, head).
		Return(makeClaimStatus(claimStatusStaged, epoch, 80), nil).Once()
	chain.On("findClaimAcceptedEventAndSucc", mock.Anything, app, epoch, epoch.LastBlock+1, head.Uint64()).
		Return(&iconsensus.IConsensus{}, (*iconsensus.IConsensusClaimAccepted)(nil), later, nil).Once()
	chain.On("checkClaimReference", mock.Anything, ref).Return(nil).Once()
	got := s.processAcceptedClaimEvent(t.Context(), claimWork{app: app, epoch: epoch}, head)
	require.NoError(t, got.err)
	require.Zero(t, got.progress)
	require.Equal(t, model.EpochStatus_ClaimStaged, epoch.Status)
	records = claimerIORRecords(t, &logs, claimerIORInputsFinalized)
	require.Len(t, records, 1)
	require.Equal(t, float64(epoch.Index), records[0]["epoch_index"])
	require.Equal(t, float64(later.LastProcessedBlockNumber.Uint64()), records[0]["accepted_last_block"])
	s.reportCoveredIOR(app, epoch, later, head.Uint64())
	s.reportStagedIOR(app, epoch, 80, "stored", head.Uint64())
	require.Len(t, claimerIORRecords(t, &logs, claimerIORInputsFinalized), 1)
	require.Len(t, claimerIORRecords(t, &logs, claimerIORStage), 2)
	repo.AssertNotCalled(t, "UpdateEpochWithAcceptedClaim", mock.Anything, mock.Anything, mock.Anything, mock.Anything)

	// The original claim can still be accepted after the later window covered its inputs.
	own := makeAcceptedEvent(app, epoch)
	own.Raw.BlockNumber = *epoch.StagedAtBlock + app.ClaimStagingPeriod
	newHead := new(big.Int).SetUint64(own.Raw.BlockNumber)
	newRef := txsender.BlockRef{Number: newHead.Uint64(), Hash: deliveryHeader(newHead.Uint64()).Hash()}
	chain.On("getConsensusAddress", mock.Anything, app, newHead).Return(app.IConsensusAddress, nil).Once()
	chain.On("claimReference", mock.Anything, newHead.Uint64()).Return(newRef, nil).Once()
	chain.On("getClaimStatus", mock.Anything, app, epoch, newHead).
		Return(makeClaimStatus(claimStatusAccepted, epoch, 80), nil).Once()
	chain.On("checkClaimReference", mock.Anything, ref).Return(nil).Once()
	chain.On("findClaimAcceptedEventAndSucc", mock.Anything, app, epoch, head.Uint64()+1, newHead.Uint64()).
		Return(&iconsensus.IConsensus{}, own, (*iconsensus.IConsensusClaimAccepted)(nil), nil).Once()
	chain.On("checkClaimReference", mock.Anything, newRef).Return(nil).Once()
	repo.On("UpdateEpochWithAcceptedClaim", mock.Anything, app.ID, epoch.Index, &own.Raw.TxHash).Return(nil).Once()
	got = s.processAcceptedClaimEvent(t.Context(), claimWork{app: app, epoch: epoch}, newHead)
	require.NoError(t, got.err)
	require.Equal(t, 1, got.progress)
	records = claimerIORRecords(t, &logs, claimerIORAccepted)
	require.Len(t, records, 1)
	require.Equal(t, "Accepted invalid outputs-root result.", records[0]["msg"])
	require.Len(t, claimerIORRecords(t, &logs, claimerIORInputsFinalized), 1)
	require.Empty(t, s.iorStages)
	repo.AssertExpectations(t)
	chain.AssertExpectations(t)
}

func TestIORForeclosureEndsStageNoticeAfterProjection(t *testing.T) {
	s, repo, _ := newServiceMock(t)
	var logs bytes.Buffer
	s.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	app := makeApplication()
	epoch := makeStagedEpoch(app, 3, 80)
	epoch.HtifTohostDataBlock[16] = 31
	s.reportStagedIOR(app, epoch, 80, "stored", 90)
	app.ForecloseBlock = 95

	writeErr := errors.New("foreclosure projection unavailable")
	repo.On("UpdateEpochWithForeclosedClaim", mock.Anything, app.ID, epoch.Index).Return(writeErr).Once()
	require.ErrorIs(t, s.forecloseClaim(t.Context(), app, epoch, 100, "test"), writeErr)
	require.Empty(t, claimerIORRecords(t, &logs, "ior_result_foreclosed"))

	repo.On("UpdateEpochWithForeclosedClaim", mock.Anything, app.ID, epoch.Index).Return(nil).Once()
	require.NoError(t, s.forecloseClaim(t.Context(), app, epoch, 100, "test"))
	records := claimerIORRecords(t, &logs, "ior_result_foreclosed")
	require.Len(t, records, 1)
	require.Equal(t, float64(95), records[0]["foreclose_block"])
	require.Empty(t, claimerIORRecords(t, &logs, claimerIORInputsFinalized))
	require.Empty(t, s.iorStages)
	s.reportStagedIOR(app, epoch, 80, "stored", 100)
	require.Len(t, claimerIORRecords(t, &logs, claimerIORStage), 1)
	repo.AssertExpectations(t)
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
	for _, laterWindow := range []bool{false, true} {
		name := "different result for the same epoch"
		if laterWindow {
			name = "later window"
		}
		t.Run(name, func(t *testing.T) {
			s, repo, chain := newServiceMock(t)
			s.defaultBlock = model.DefaultBlock_Finalized
			var logs bytes.Buffer
			s.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			app := makeApplication()
			epoch := makeStagedEpoch(app, 3, 80)
			epoch.HtifTohostDataBlock[16] = 31
			head := new(big.Int).SetUint64(claimerIORObservedBlock)
			ref := txsender.BlockRef{Number: head.Uint64(), Hash: deliveryHeader(head.Uint64()).Hash()}
			event := makeAcceptedEvent(app, epoch)
			event.Raw.BlockNumber = head.Uint64() - 1
			event.OutputsMerkleRoot = common.HexToHash("0xbeef")
			var current, covering *iconsensus.IConsensusClaimAccepted
			if laterWindow {
				event.LastProcessedBlockNumber = new(big.Int).SetUint64(epoch.LastBlock + 10)
				covering = event
			} else {
				current = event
			}

			chain.On("getConsensusAddress", mock.Anything, app, head).Return(app.IConsensusAddress, nil).Once()
			chain.On("claimReference", mock.Anything, head.Uint64()).Return(ref, nil).Once()
			chain.On("getClaimStatus", mock.Anything, app, epoch, head).
				Return(makeClaimStatus(claimStatusStaged, epoch, 80), nil).Once()
			chain.On("findClaimAcceptedEventAndSucc", mock.Anything, app, epoch, epoch.LastBlock+1, head.Uint64()).
				Return(&iconsensus.IConsensus{}, current, covering, txsender.ErrInconclusive).Once()

			result := s.processAcceptedClaimEvent(t.Context(), claimWork{app: app, epoch: epoch}, head)

			require.ErrorIs(t, result.err, txsender.ErrInconclusive)
			require.Empty(t, claimerIORRecords(t, &logs, claimerIORInputsFinalized))
			require.Empty(t, claimerIORRecords(t, &logs, claimerIORAccepted))
			require.Len(t, claimerIORRecords(t, &logs, claimerIORStage), 1, "the stored stage remains visible")
			require.False(t, s.iorStages[iorStageKey{app.ID, epoch.Index}].finalized)
			require.Empty(t, s.iorScans)
			require.Empty(t, repo.Calls)
			chain.AssertExpectations(t)
		})
	}
}

func TestIORProvisionalUnstagedReadSuppressesStoredStageReminder(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Safe, model.DefaultBlock_Latest} {
		for _, scanFails := range []bool{false, true} {
			name := policy.String() + "/complete scan"
			if scanFails {
				name = policy.String() + "/incomplete scan"
			}
			t.Run(name, func(t *testing.T) {
				s, repo, chain, app, epoch, logs := newIORScanFixture(t, claimAcceptPage)
				s.defaultBlock, s.submissionEnabled = policy, true
				app.ClaimStagingPeriod = 0
				chain.pointStatus = claimStatusUnstaged
				wantErr := txsender.ErrInconclusive
				if scanFails {
					wantErr = errors.New("accepted history incomplete")
					chain.scanErrors[iorAcceptedStream] = wantErr
				}
				result := runIORScan(t.Context(), s, claimAcceptPage, app, epoch, chain.head)
				require.ErrorIs(t, result.err, wantErr)
				require.Empty(t, claimerIORRecords(t, logs, claimerIORStage))
				require.Empty(t, repo.Calls)
				require.Empty(t, s.iorStages)

				delete(chain.scanErrors, iorAcceptedStream)
				s.submissionEnabled = false
				chain.pointStatus = claimStatusStaged
				chain.pointBlock = iorScanTestStage
				result = runIORScan(t.Context(), s, claimAcceptPage, app, epoch, chain.head)
				require.NoError(t, result.err)
				require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
			})
		}
	}
}

func TestIORProvisionalRestageReminderUsesCanonicalClock(t *testing.T) {
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		t.Run(string(consensus), func(t *testing.T) {
			s, repo, chain, app, epoch, logs := newIORScanFixture(t, claimAcceptPage)
			s.defaultBlock, s.submissionEnabled = model.DefaultBlock_Latest, false
			app.ConsensusType, app.ClaimStagingPeriod = consensus, 30
			chain.pointBlock = iorScanTestStage + 5

			chain.referenceError = func(txsender.BlockRef) error { return txsender.ErrNonCanonical }
			result := runIORScan(t.Context(), s, claimAcceptPage, app, epoch, chain.head)
			require.NoError(t, result.err)
			require.Empty(t, claimerIORRecords(t, logs, claimerIORStage))

			chain.referenceError = nil
			result = runIORScan(t.Context(), s, claimAcceptPage, app, epoch, chain.head)
			require.NoError(t, result.err)
			records := claimerIORRecords(t, logs, claimerIORStage)
			require.Len(t, records, 1)
			require.Equal(t, float64(chain.pointBlock), records[0]["staged_at_block"])
			require.Equal(t, "115", records[0]["acceptance_from_contract_block"])
			require.Equal(t, "claim_status", records[0]["observation_source"])
			require.Empty(t, repo.Calls)
		})
	}
}
