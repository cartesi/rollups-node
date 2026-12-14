// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	stagedIORCondition      = "ior_result_staged"
	failedStageCondition    = "prt_failed_result_staged"
	failedStageEndCondition = "prt_failed_stage_finished"
	iorMatchingRootsCase    = "matching roots"
	iorMismatchingRootsCase = "mismatching roots"
	iorWrongLengthCase      = "wrong length with equal roots"
	finalityStopCase        = "finality contradiction"
	ordinaryErrorCase       = "ordinary error"
)

func prtIORRecords(t *testing.T, logs *bytes.Buffer, condition string) []map[string]any {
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

func TestIORStageObservationReconstructsDiagnosticFromCurrentView(t *testing.T) {
	const stagingPeriod = uint64(17)
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.app.ClaimStagingPeriod = stagingPeriod
	f.epoch.CalculatedOutputsRoot = new(common.HexToHash("0xdecaf"))
	declared, calculated := *f.epoch.TxBufferDataBlock, *f.epoch.CalculatedOutputsRoot
	view := resultTestSnapshot(f.epoch, true)
	observed := resultTestObservation(f.epoch, view)

	require.NoError(t, f.d.recordTournamentResult(t.Context(), f.app, f.epoch, view, observed))
	require.Len(t, prtIORRecords(t, &logs, stagedIORCondition), 1, "the first projection must report immediately")
	require.NoError(t, f.d.recordTournamentResult(t.Context(), f.app, f.epoch, view, observed))
	records := prtIORRecords(t, &logs, stagedIORCondition)
	require.Len(t, records, 1, "an unchanged observer snapshot must not repeat the stage alarm")
	record := records[0]
	require.Equal(t, "ERROR", record["level"])
	require.Equal(t, declared.Hex(), record["declared_outputs_root"])
	require.Equal(t, calculated.Hex(), record["calculated_outputs_root"])
	require.Equal(t, float64(stagingPeriod), record["staging_period"])
	require.Equal(t, float64(view.sealed.StagingBlockNumber), record["staged_at_block"])
	require.Equal(t, f.epoch.TournamentAddress.Hex(), record["root_tournament"])
	require.Equal(t, float64(observed.Number), record["observation_block"])
	require.Equal(t, observed.Hash.Hex(), record["observation_hash"])
	require.Equal(t, "consensus_snapshot", record["observation_source"])
	require.Equal(t, "FINALIZED", record["observation_policy"])

	// A new service has no volatile marker and can reconstruct the condition
	// from the current stage, without running the validator.
	restarted := newDeliveryFixture(t)
	var restartedLogs bytes.Buffer
	restarted.d.Logger = slog.New(slog.NewJSONHandler(&restartedLogs, nil))
	persisted := *f.epoch
	require.NoError(t, restarted.d.recordTournamentResult(t.Context(), f.app, &persisted, view, observed))
	require.Len(t, prtIORRecords(t, &restartedLogs, stagedIORCondition), 1)

	// A different provisional stage identity is a new observation, not spam.
	f.d.defaultBlock = model.DefaultBlock_Latest
	view.sealed.StagingBlockNumber++

	observed = resultTestObservation(f.epoch, view)
	require.NoError(t, f.d.recordTournamentResult(t.Context(), f.app, f.epoch, view, observed))
	require.Len(t, prtIORRecords(t, &logs, stagedIORCondition), 2)
	require.Equal(t, declared, *f.epoch.TxBufferDataBlock)
	require.Equal(t, calculated, *f.epoch.CalculatedOutputsRoot)
	require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
	require.Empty(t, f.backend.published)
	f.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	f.repo.AssertExpectations(t)
}

func TestIORStageObservationRequiresKnownMismatchingRoots(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(map[bool]string{false: iorMatchingRootsCase, true: "unknown calculated root"}[unknown], func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			if unknown {
				f.epoch.CalculatedOutputsRoot = nil
			}
			view := resultTestSnapshot(f.epoch, true)

			require.NoError(t, f.d.recordTournamentResult(t.Context(), f.app, f.epoch, view, resultTestObservation(f.epoch, view)))
			require.Empty(t, prtIORRecords(t, &logs, stagedIORCondition))
			require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
			f.repo.AssertExpectations(t)
		})
	}
}

func TestIORAcceptanceObservationFollowsVerifiedProjection(t *testing.T) {
	for _, roots := range []string{iorMismatchingRootsCase, iorMatchingRootsCase, iorWrongLengthCase, "unknown"} {
		t.Run(roots, func(t *testing.T) {
			f := newAcceptanceReceiptFixture(t)
			var logs bytes.Buffer
			f.service.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			switch roots {
			case iorMismatchingRootsCase:
				f.epoch.CalculatedOutputsRoot = new(common.HexToHash("0xdecaf"))
			case iorWrongLengthCase:
				f.epoch.HtifTohostDataBlock[16] = 31
			case "unknown":
				f.epoch.CalculatedOutputsRoot = nil
			}
			f.service.iorWinners = map[int64]iorWinnerIdentity{f.app.ID: {epochIndex: f.epoch.Index}}
			f.expectReceipt()
			f.expectAcceptance()
			err := f.service.reconcileAcceptedEpochs(t.Context(), f.app,
				[]*model.Epoch{f.epoch}, f.consensus, f.log.BlockNumber, false)
			require.NoError(t, err)

			records := prtIORRecords(t, &logs, "ior_result_accepted")
			if roots == iorMismatchingRootsCase || roots == iorWrongLengthCase {
				require.Len(t, records, 1)
				require.Equal(t, "ERROR", records[0]["level"])
				require.Equal(t, f.epoch.TxBufferDataBlock.Hex(), records[0]["declared_outputs_root"])
				require.Equal(t, f.epoch.CalculatedOutputsRoot.Hex(), records[0]["calculated_outputs_root"])
				require.Equal(t, f.log.TxHash.Hex(), records[0]["event_transaction"])
			} else {
				require.Empty(t, records, "acceptance is projected but only known IOR has its diagnostic")
			}
			if roots != "unknown" {
				require.Empty(t, f.service.iorWinners, "a decided acceptance retires the current-winner signal")
			} else {
				require.Nil(t, f.epoch.CalculatedOutputsRoot)
				require.Equal(t, *f.epoch.TxBufferDataBlock, *f.epoch.ChainOutputsRoot)
				require.Equal(t, model.EpochStatus_ClaimComputed, f.epoch.Status)
			}
			require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
			f.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

func TestIORStageRepeatsWithObservedUnanimity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newDeliveryFixture(t)
		var logs bytes.Buffer
		f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		f.app.ClaimStagingPeriod = 200
		f.epoch.Status = model.EpochStatus_ClaimStaged
		f.epoch.StagedAtBlock = new(uint64(10))
		f.epoch.HtifTohostDataBlock[16] = 31
		view := resultTestSnapshot(f.epoch, true)
		observed := resultTestObservation(f.epoch, view)
		f.d.reportStagedIOR(f.app, f.epoch, view, observed)
		f.d.reportStagedIOR(f.app, f.epoch, view, observed)
		records := prtIORRecords(t, &logs, stagedIORCondition)
		require.Len(t, records, 1)
		require.Equal(t, "210", records[0]["acceptance_from_contract_block"])
		require.NotContains(t, records[0], "acceptance_observed_eligible_block")

		view.accept.DoAllSentriesAgreeWithStagedTournamentResult = true
		early := observerFacts(observed.Number + 1)
		f.d.reportStagedIOR(f.app, f.epoch, view, early)
		require.Len(t, prtIORRecords(t, &logs, stagedIORCondition), 1)

		time.Sleep(30*time.Second - time.Nanosecond)
		f.d.reportStagedIOR(f.app, f.epoch, view, observerFacts(early.Number+1))
		require.Len(t, prtIORRecords(t, &logs, stagedIORCondition), 1)
		time.Sleep(time.Nanosecond)
		f.d.reportStagedIOR(f.app, f.epoch, view, observerFacts(early.Number+1))
		records = prtIORRecords(t, &logs, stagedIORCondition)
		require.Len(t, records, 2)
		require.Equal(t, float64(early.Number), records[1]["acceptance_observed_eligible_block"])
		require.Equal(t, "210", records[1]["acceptance_from_contract_block"])
		require.Equal(t, "length", records[1]["cause"])
	})
}

func TestIORStageTimerDoesNotImplyAnEarlierUnanimousBlock(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.app.ClaimStagingPeriod = 20
	f.epoch.StagedAtBlock = new(uint64(10))
	f.epoch.HtifTohostDataBlock[16] = 31
	view := resultTestSnapshot(f.epoch, true)
	view.accept.IsClaimStagingPeriodOver = true
	view.accept.DoAllSentriesAgreeWithStagedTournamentResult = true
	f.d.reportStagedIOR(f.app, f.epoch, view, observerFacts(65))
	records := prtIORRecords(t, &logs, stagedIORCondition)
	require.Len(t, records, 1)
	require.Equal(t, "30", records[0]["acceptance_from_contract_block"])
	require.NotContains(t, records[0], "acceptance_observed_eligible_block")
}

func TestProvisionalIORStageReportsCurrentUnanimity(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Safe, model.DefaultBlock_Latest} {
		t.Run(policy.String(), func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.d.defaultBlock = policy
			f.app.ClaimStagingPeriod = 100
			f.epoch.StagedAtBlock = new(uint64(10))
			f.epoch.HtifTohostDataBlock[16] = 31
			view := resultTestSnapshot(f.epoch, true)
			key := stagedResultKey{f.app.ID, f.epoch.Index}
			for i, unanimous := range []bool{true, true, false} {
				view.accept.DoAllSentriesAgreeWithStagedTournamentResult = unanimous
				f.d.reportStagedIOR(f.app, f.epoch, view, observerFacts(uint64(60+i)))
				notice := f.d.stagedResults[key]
				notice.reportedAt = time.Now().Add(-time.Minute)
				f.d.stagedResults[key] = notice
			}
			records := prtIORRecords(t, &logs, stagedIORCondition)
			require.Len(t, records, 3)
			require.Equal(t, float64(60), records[0]["acceptance_observed_eligible_block"])
			require.Equal(t, float64(61), records[1]["acceptance_observed_eligible_block"])
			require.NotContains(t, records[2], "acceptance_observed_eligible_block")
		})
	}
}

func TestFailedPRTObserverReportsStagedIORWithoutCompleting(t *testing.T) {
	f, _ := tickFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.app.Status = model.ApplicationStatus_Failed
	f.app.ClaimStagingPeriod = 100
	f.epoch.HtifTohostDataBlock[16] = 31
	f.repo.storedTournaments = nil
	view := resultTestSnapshot(f.epoch, true)
	view.sealed.StagingBlockNumber = 95
	f.repo.On("ListEpochs", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
		Return([]*model.Epoch{f.epoch}, uint64(1), nil).Twice()
	for range 2 {
		facts := observerFacts(100)
		expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, facts, f.epoch)
		f.consensus.On("GetCurrentSealedEpoch", protectionOpts(facts)).Return(view.sealed, nil).Once()
		f.consensus.On("CanStageTournamentResult", protectionOpts(facts)).Return(view.stage, nil).Once()
		f.consensus.On("CanAcceptStagedTournamentResult", protectionOpts(facts)).Return(view.accept, nil).Once()
		require.NoError(t, f.d.observeApplication(t.Context(), f.app, facts))
		key := stagedResultKey{f.app.ID, f.epoch.Index}
		notice := f.d.stagedResults[key]
		notice.reportedAt = time.Now().Add(-time.Minute)
		f.d.stagedResults[key] = notice
	}
	records := prtIORRecords(t, &logs, stagedIORCondition)
	require.Len(t, records, 2)
	for _, record := range records {
		require.Equal(t, "195", record["acceptance_from_contract_block"])
		require.Equal(t, "ERROR", record["level"])
	}
	require.Equal(t, model.ApplicationStatus_Failed, f.app.Status)
	require.Equal(t, model.EpochStatus_ClaimComputed, f.epoch.Status)
	require.Nil(t, f.epoch.StagedAtBlock)
	require.Empty(t, f.backend.published)

	f.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestFailedPRTObserverEndsCoveredIORNotice(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.app.Status = model.ApplicationStatus_Failed
	f.app.ForecloseBlock = 99
	f.epoch.HtifTohostDataBlock[16] = 31
	facts := observerFacts(100)
	successor := *f.epoch
	successor.Index++
	successor.InputIndexLowerBound = f.epoch.InputIndexUpperBound
	successor.InputIndexUpperBound = successor.InputIndexLowerBound + 1
	successor.TournamentAddress = new(common.HexToAddress("0xcafe"))
	view := resultTestSnapshot(&successor, false)
	f.consensus.On("GetCurrentSealedEpoch", protectionOpts(facts)).Return(view.sealed, nil).Twice()
	f.consensus.On("CanStageTournamentResult", protectionOpts(facts)).Return(view.stage, nil).Twice()
	f.consensus.On("CanAcceptStagedTournamentResult", protectionOpts(facts)).Return(view.accept, nil).Twice()
	for range 2 {
		require.NoError(t, f.d.observeFailedStage(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, facts))
	}
	records := prtIORRecords(t, &logs, "ior_inputs_finalized")
	require.Len(t, records, 1)
	require.Equal(t, "ERROR", records[0]["level"])
	require.Equal(t, float64(successor.Index), records[0]["current_sealed_epoch_index"])
	require.Empty(t, prtIORRecords(t, &logs, stagedIORCondition))
	require.Empty(t, prtIORRecords(t, &logs, "ior_result_foreclosed"))
	f.consensus.AssertNotCalled(t, "IsApplicationForeclosed", mock.Anything, mock.Anything, mock.Anything)
}

func TestFailedPRTObserverRequiresCompatibleDeployment(t *testing.T) {
	f, _ := tickFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.app.Status = model.ApplicationStatus_Failed
	f.epoch.HtifTohostDataBlock[16] = 31
	f.repo.storedTournaments = nil
	row := f.repo.deploymentRows[f.app.ID]
	row.ConfirmedTier = new(model.DeploymentTierGeneration)
	f.repo.deploymentRows[f.app.ID] = row
	f.repo.On("ListEpochs", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
		Return([]*model.Epoch{f.epoch}, uint64(1), nil).Once()
	facts := observerFacts(100)
	expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, facts, f.epoch)
	require.NoError(t, f.d.observeApplication(t.Context(), f.app, facts))
	require.Empty(t, prtIORRecords(t, &logs, stagedIORCondition))
	f.consensus.AssertNotCalled(t, "CanStageTournamentResult", mock.Anything)
}

func TestFailedPRTObserverKeepsCurrentDeadlineOnEarlierEpochError(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.d.defaultBlock = model.DefaultBlock_Latest
	f.app.Status = model.ApplicationStatus_Failed
	f.epoch.HtifTohostDataBlock[16] = 31
	earlier := *f.epoch
	earlier.Index--
	f.d.rememberStageClosure(stagedResultKey{f.app.ID, earlier.Index}, observerFacts(90))
	view := resultTestSnapshot(f.epoch, true)
	header := &types.Header{Number: big.NewInt(100)}
	facts := txsender.BlockRef{Number: 100, Hash: header.Hash()}
	expectFailedStageView(f, facts, view, 1)
	client := &ethClientMock{}
	f.d.client = client
	client.On("HeaderByNumber", mock.Anything, header.Number).Return(header, nil).Once()
	readErr := errors.New("earlier observation block unavailable")
	client.On("HeaderByNumber", mock.Anything, big.NewInt(90)).Return((*types.Header)(nil), readErr).Once()

	err := f.d.observeFailedStage(t.Context(), f.app, []*model.Epoch{&earlier, f.epoch}, f.consensus, facts)
	require.ErrorIs(t, err, readErr)
	staged := prtIORRecords(t, &logs, stagedIORCondition)
	require.Len(t, staged, 1)
	require.Equal(t, float64(f.epoch.Index), staged[0]["epoch_index"])
}

func TestFailedPRTObserverFinalityStopsVisitingEpochs(t *testing.T) {
	ordinaryErr := errors.New("observation block temporarily unavailable")
	header := &types.Header{Number: big.NewInt(100)}
	conflict := types.CopyHeader(header)
	conflict.Extra = []byte("different finalized hash")
	for _, test := range []struct {
		name       string
		recheck    *types.Header
		recheckErr error
		wantErr    error
	}{
		{name: finalityStopCase, recheck: conflict, wantErr: txsender.ErrFinality},
		{name: ordinaryErrorCase, recheckErr: ordinaryErr, wantErr: ordinaryErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			require.Equal(t, model.DefaultBlock_Finalized, f.d.defaultBlock)
			f.app.Status = model.ApplicationStatus_Failed
			f.app.ForecloseBlock = 99
			facts := txsender.BlockRef{Number: 100, Hash: header.Hash()}

			// The result of the current epoch is staged. The stored foreclosure marker makes its
			// unit read the application state and then check the observation block again.
			expectFailedStageView(f, facts, resultTestSnapshot(f.epoch, true), 1)
			f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, facts).Return(false, nil).Once()
			client := &ethClientMock{}
			f.d.client = client
			client.On("HeaderByNumber", mock.Anything, header.Number).Return(header, nil).Once()
			client.On("HeaderByNumber", mock.Anything, header.Number).Return(test.recheck, test.recheckErr).Once()

			// The sealed epoch covers the inputs of the earlier epoch, so a visit ends its reported
			// stage. Only the unit of the sealed epoch can find the contradiction, and only an
			// earlier epoch has work under that view, so the earlier epoch comes second. The
			// service lists epochs in ascending order, so there the sealed epoch is last: the stop
			// keeps the pass correct for any order of the list.
			earlier := *f.epoch
			earlier.Index--
			earlier.Status = model.EpochStatus_Closed
			earlier.InputIndexLowerBound, earlier.InputIndexUpperBound = 0, f.epoch.InputIndexLowerBound
			earlier.TournamentAddress = new(common.HexToAddress("0x1ff"))
			earlierKey := stagedResultKey{f.app.ID, earlier.Index}
			reported := stagedResultNotice{identity: stagedResultIdentity{*earlier.TournamentAddress, 5},
				comparison: failedStageNoLocalResult, reportedAt: time.Now()}
			f.d.stagedResults = map[stagedResultKey]stagedResultNotice{earlierKey: reported}

			err := f.d.observeFailedStage(t.Context(), f.app, []*model.Epoch{f.epoch, &earlier}, f.consensus, facts)
			require.ErrorIs(t, err, test.wantErr)
			require.ErrorContains(t, err, fmt.Sprintf("reporting withheld epoch %d", f.epoch.Index))
			client.AssertExpectations(t)
			f.consensus.AssertExpectations(t)
			require.Empty(t, prtIORRecords(t, &logs, failedStageCondition))
			ends := prtIORRecords(t, &logs, failedStageEndCondition)
			if errors.Is(test.wantErr, txsender.ErrFinality) {
				require.True(t, f.d.publicationStopped())
				require.Empty(t, ends, "the pass visited an epoch after the finality contradiction")
				require.Equal(t, reported, f.d.stagedResults[earlierKey])
				return
			}
			require.NotErrorIs(t, err, txsender.ErrFinality)
			require.False(t, f.d.publicationStopped())
			require.Len(t, ends, 1)
			require.EqualValues(t, earlier.Index, ends[0]["epoch_index"])
			require.Equal(t, "accepted", ends[0]["outcome"])
			require.EqualValues(t, facts.Number, ends[0]["observation_block"])
			require.Equal(t, stagedResultNotice{closedAt: facts}, f.d.stagedResults[earlierKey])
		})
	}
}

func TestFailedPRTObserverResumesIORNoticeAfterProvisionalReorg(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.app.Status = model.ApplicationStatus_Failed
	f.app.ForecloseBlock = 99
	f.d.defaultBlock = model.DefaultBlock_Latest
	f.epoch.HtifTohostDataBlock[16] = 31
	old := observerFacts(100)
	key := stagedResultKey{f.app.ID, f.epoch.Index}
	f.d.rememberStageClosure(key, old)
	client := &ethClientMock{}
	f.d.client = client
	changed := &types.Header{Number: new(big.Int).SetUint64(old.Number), Extra: []byte("replacement")}
	client.On("HeaderByNumber", mock.Anything, changed.Number).Return(changed, nil).Once()
	view := resultTestSnapshot(f.epoch, true)
	facts := observerFacts(101)
	f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, facts).Return(false, nil).Once()
	client.On("HeaderByNumber", mock.Anything, big.NewInt(101)).Return(&types.Header{Number: big.NewInt(101)}, nil).Once()
	require.NoError(t, f.d.reportFailedStage(t.Context(), f.app, f.epoch, f.consensus, view, facts))
	staged := prtIORRecords(t, &logs, stagedIORCondition)
	require.Len(t, staged, 1)
	require.Equal(t, true, staged[0]["foreclosure_unconfirmed"])
	require.Empty(t, prtIORRecords(t, &logs, "ior_result_foreclosed"))
}

func TestFailedPRTObserverConfirmsForeclosureBeforeClosingIORNotice(t *testing.T) {
	for _, storedBlock := range []uint64{101, 102} {
		t.Run(fmt.Sprintf("stored block %d", storedBlock), func(t *testing.T) {
			f, client := tickFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.d.submissionEnabled = false
			f.d.sender, f.d.deliveryBackend, f.d.txOptsFactory = nil, nil, nil
			f.app.Status = model.ApplicationStatus_Failed
			f.app.ForecloseBlock = storedBlock
			f.epoch.HtifTohostDataBlock[16] = 31
			view := resultTestSnapshot(f.epoch, true)
			view.sealed.StagingBlockNumber = 95
			f.app.ClaimStagingPeriod = 20
			before, after := observerFacts(100), observerFacts(101)
			expectFailedStageView(f, before, view, 1)
			expectFailedStageView(f, after, view, 2)
			f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, before).
				Return(false, nil).Once()
			f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, after).
				Return(true, nil).Once()
			observe := func(facts txsender.BlockRef) error {
				return f.d.observeFailedStage(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, facts)
			}
			require.NoError(t, observe(before))
			staged := prtIORRecords(t, &logs, stagedIORCondition)
			require.Len(t, staged, 1)
			require.Equal(t, true, staged[0]["foreclosure_unconfirmed"])
			require.Equal(t, "115", staged[0]["acceptance_from_contract_block"])
			require.Empty(t, prtIORRecords(t, &logs, "ior_result_foreclosed"))

			require.NoError(t, observe(after))
			require.NoError(t, observe(after))
			closed := prtIORRecords(t, &logs, "ior_result_foreclosed")
			require.Len(t, closed, 1)
			require.Equal(t, "ERROR", closed[0]["level"])
			require.Equal(t, "application_state", closed[0]["observation_source"])
			require.Equal(t, float64(after.Number), closed[0]["observation_block"])
			require.Equal(t, after.Hash.Hex(), closed[0]["observation_hash"])
			require.NotContains(t, closed[0], "foreclose_transaction")
			require.NotContains(t, closed[0], "foreclose_block")
			require.Len(t, prtIORRecords(t, &logs, stagedIORCondition), 1)
			require.Empty(t, prtIORRecords(t, &logs, "ior_inputs_finalized"))
			require.Equal(t, model.EpochStatus_ClaimComputed, f.epoch.Status)
			client.AssertNotCalled(t, "TransactionReceipt", mock.Anything, mock.Anything)
			f.consensus.AssertExpectations(t)
		})
	}
}

func TestFailedPRTObserverReportsDeadlineWhenForeclosureReadFails(t *testing.T) {
	f, _ := tickFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.app.Status = model.ApplicationStatus_Failed
	f.app.ForecloseBlock = 99
	f.app.ClaimStagingPeriod = 20
	f.epoch.HtifTohostDataBlock[16] = 31
	view := resultTestSnapshot(f.epoch, true)
	view.sealed.StagingBlockNumber = 95
	facts := observerFacts(100)
	expectFailedStageView(f, facts, view, 1)
	readErr := errors.New("application state unavailable")
	f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, facts).
		Return(false, readErr).Once()

	err := f.d.observeFailedStage(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, facts)
	require.ErrorIs(t, err, readErr)
	staged := prtIORRecords(t, &logs, stagedIORCondition)
	require.Len(t, staged, 1)
	require.Equal(t, true, staged[0]["foreclosure_unconfirmed"])
	require.Equal(t, "115", staged[0]["acceptance_from_contract_block"])
	require.Empty(t, prtIORRecords(t, &logs, "ior_result_foreclosed"))
}

func TestFailedPRTObserverDiscardsNoticeWhenSelectedBlockChanges(t *testing.T) {
	for _, foreclosed := range []bool{false, true} {
		t.Run(fmt.Sprintf("foreclosed %t", foreclosed), func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.d.defaultBlock = model.DefaultBlock_Latest
			f.app.Status = model.ApplicationStatus_Failed
			f.app.ForecloseBlock = 99
			f.epoch.HtifTohostDataBlock[16] = 31
			view := resultTestSnapshot(f.epoch, true)
			header := &types.Header{Number: big.NewInt(100)}
			facts := txsender.BlockRef{Number: 100, Hash: header.Hash()}
			expectFailedStageView(f, facts, view, 1)
			client := &ethClientMock{}
			f.d.client = client
			client.On("HeaderByNumber", mock.Anything, header.Number).Return(header, nil).Once()
			f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, facts).
				Return(foreclosed, nil).Once()
			replacement := &types.Header{Number: header.Number, Extra: []byte("replacement")}
			client.On("HeaderByNumber", mock.Anything, header.Number).Return(replacement, nil).Once()
			err := f.d.observeFailedStage(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, facts)
			require.ErrorIs(t, err, txsender.ErrStale)
			require.Empty(t, prtIORRecords(t, &logs, stagedIORCondition))
			require.Empty(t, prtIORRecords(t, &logs, "ior_result_foreclosed"))
			client.AssertExpectations(t)
			f.consensus.AssertExpectations(t)
		})
	}
}

func expectFailedStageView(f *deliveryFixture, facts txsender.BlockRef, view daveConsensusSnapshot, visits int) {
	f.consensus.On("GetCurrentSealedEpoch", protectionOpts(facts)).Return(view.sealed, nil).Times(visits)
	f.consensus.On("CanStageTournamentResult", protectionOpts(facts)).Return(view.stage, nil).Times(visits)
	f.consensus.On("CanAcceptStagedTournamentResult", protectionOpts(facts)).Return(view.accept, nil).Times(visits)
}

func TestFailedPRTObserverReportsStageWithoutWritingVerdict(t *testing.T) {
	for _, test := range []struct{ name, relation, level, guidance string }{
		{"equal", "equal", "WARN", "Foreclose only if the application is wrong."},
		{"equal without verdict", "equal", "ERROR", "This node did not verify the outputs root."},
		{"different machine", "different", "ERROR", "Check this node first."},
		{"different outputs", "different", "ERROR", "Check this node first."},
		{"no local result", "no_local_result", "ERROR", "The staged result can be correct. Read the reason for FAILED"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newDeliveryFixture(t)
				var logs bytes.Buffer
				f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
				f.app.Status = model.ApplicationStatus_Failed
				f.app.ClaimStagingPeriod = 20
				view := resultTestSnapshot(f.epoch, true)
				view.sealed.StagingBlockNumber = 95
				switch test.name {
				case "equal without verdict":
					f.epoch.Status = model.EpochStatus_InputsProcessed
					f.epoch.CalculatedOutputsRoot = nil
				case "different machine":
					other := common.HexToHash("0xdead")
					view.stage.WinnerPostEpochMachineStateHash = other
					view.sealed.StagedPostEpochMachineStateHash = other
					view.accept.StagedPostEpochMachineStateHash = other
				case "different outputs":
					other := common.HexToHash("0xbeef")
					view.sealed.StagedPostEpochOutputsMerkleRoot = other
					view.accept.StagedPostEpochOutputsMerkleRoot = other
				case "no local result":
					f.epoch.Status = model.EpochStatus_Closed
					f.epoch.MachineHash, f.epoch.TxBufferDataBlock = nil, nil
				}
				status := f.epoch.Status
				facts := observerFacts(100)
				expectFailedStageView(f, facts, view, 4)
				observe := func() {
					t.Helper()
					require.NoError(t, f.d.observeFailedStage(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, facts))
				}
				observe()
				f.d.reportProtectionStops(t.Context(), f.app, nil, facts, deploymentCompatible, 0, nil)
				observe()
				require.Len(t, prtIORRecords(t, &logs, failedStageCondition), 1)
				time.Sleep(30*time.Second - time.Nanosecond)
				observe()
				require.Len(t, prtIORRecords(t, &logs, failedStageCondition), 1)
				time.Sleep(time.Nanosecond)
				observe()
				records := prtIORRecords(t, &logs, failedStageCondition)
				require.Len(t, records, 2)
				for _, record := range records {
					require.Equal(t, test.level, record["level"])
					require.Equal(t, test.relation, record["local_result"])
					require.Contains(t, record["msg"], test.guidance)
					if test.name == "equal without verdict" {
						require.Equal(t, "unknown", record["outputs_root_verdict"])
					}
					require.EqualValues(t, 95, record["staged_at_block"])
					require.Equal(t, "115", record["acceptance_from_contract_block"])
					require.EqualValues(t, 20, record["staging_period"])
					require.NotContains(t, record, "foreclosure_unconfirmed")
					require.Equal(t, common.Hash(view.sealed.StagedPostEpochMachineStateHash).Hex(), record["staged_machine_hash"])
					require.Equal(t, common.Hash(view.sealed.StagedPostEpochOutputsMerkleRoot).Hex(), record["staged_outputs_root"])
				}
				require.Equal(t, model.ApplicationStatus_Failed, f.app.Status)
				require.Equal(t, status, f.epoch.Status)
				require.Nil(t, f.epoch.StagedAtBlock)
				require.Empty(t, f.repo.Calls)
			})
		})
	}
}

func TestFailedPRTObserverEndsStageOnConfirmedForeclosure(t *testing.T) {
	for _, test := range []struct{ name, level string }{
		{"no local result", "ERROR"},
		{"equal with verdict", "WARN"},
		{"stage was not observed", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.app.Status = model.ApplicationStatus_Failed
			f.app.ClaimStagingPeriod = 20
			view := resultTestSnapshot(f.epoch, true)
			if test.level == "ERROR" {
				f.epoch.Status = model.EpochStatus_Closed
				f.epoch.MachineHash, f.epoch.TxBufferDataBlock = nil, nil
			} else {
				require.True(t, f.epoch.HasMatchingOutputsRoot())
			}
			view.sealed.StagingBlockNumber = 95
			before, after := observerFacts(100), observerFacts(101)
			f.app.ForecloseBlock = after.Number
			f.consensus.On("GetCurrentSealedEpoch", protectionOpts(after)).Return(view.sealed, nil).Maybe()
			f.consensus.On("CanStageTournamentResult", protectionOpts(after)).Return(view.stage, nil).Maybe()
			f.consensus.On("CanAcceptStagedTournamentResult", protectionOpts(after)).Return(view.accept, nil).Maybe()
			f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, after).Return(true, nil).Once()

			observe := func(facts txsender.BlockRef) {
				t.Helper()
				require.NoError(t, f.d.observeFailedStage(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, facts))
			}
			stageCount := 0
			if test.level != "" {
				expectFailedStageView(f, before, view, 1)
				f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, before).Return(false, nil).Once()
				observe(before)
				staged := prtIORRecords(t, &logs, failedStageCondition)
				require.Len(t, staged, 1)
				require.Equal(t, test.level, staged[0]["level"])
				require.Equal(t, true, staged[0]["foreclosure_unconfirmed"])
				require.Empty(t, prtIORRecords(t, &logs, failedStageEndCondition))

				key := stagedResultKey{f.app.ID, f.epoch.Index}
				notice := f.d.stagedResults[key]
				notice.reportedAt = time.Now().Add(-time.Minute)
				f.d.stagedResults[key] = notice
				stageCount = 1
			}
			observe(after)
			require.Len(t, prtIORRecords(t, &logs, failedStageCondition), stageCount)
			require.Empty(t, prtIORRecords(t, &logs, "ior_result_foreclosed"))
			ends := prtIORRecords(t, &logs, failedStageEndCondition)
			if test.level == "" {
				require.Empty(t, ends)
				observe(after)
				require.Empty(t, prtIORRecords(t, &logs, failedStageEndCondition))
				f.consensus.AssertExpectations(t)
				return
			}
			require.Len(t, ends, 1)
			require.Equal(t, test.level, ends[0]["level"])
			require.Equal(t, "foreclosed", ends[0]["outcome"])
			require.Equal(t, "Foreclosure ended the staging window for the withheld result. "+
				"Refunds remain available for unfinalized inputs.", ends[0]["msg"])
			require.EqualValues(t, f.epoch.Index, ends[0]["epoch_index"])
			require.Equal(t, string(f.d.defaultBlock), ends[0]["observation_policy"])
			require.EqualValues(t, after.Number, ends[0]["observation_block"])
			require.Equal(t, after.Hash.Hex(), ends[0]["observation_hash"])
			observe(after)
			require.Len(t, prtIORRecords(t, &logs, failedStageCondition), stageCount)
			require.Len(t, prtIORRecords(t, &logs, failedStageEndCondition), 1)
			f.consensus.AssertExpectations(t)
		})
	}
}

func TestFailedPRTObserverReportsNewStageIdentityWithoutWaiting(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*daveConsensusSnapshot)
		field  string
		want   any
	}{
		{"staging block", func(view *daveConsensusSnapshot) { view.sealed.StagingBlockNumber++ }, "staged_at_block", float64(96)},
		{"relation", func(view *daveConsensusSnapshot) {
			other := common.HexToHash("0xdecaf")
			view.sealed.StagedPostEpochOutputsMerkleRoot = other
			view.accept.StagedPostEpochOutputsMerkleRoot = other
		}, "local_result", "different"},
		{"unanimity", func(view *daveConsensusSnapshot) {
			view.accept.DoAllSentriesAgreeWithStagedTournamentResult = true
		}, "acceptance_observed_eligible_block", float64(101)},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.app.Status = model.ApplicationStatus_Failed
			f.app.ClaimStagingPeriod = 20
			view := resultTestSnapshot(f.epoch, true)
			view.sealed.StagingBlockNumber = 95
			observe := func(facts txsender.BlockRef) {
				t.Helper()
				expectFailedStageView(f, facts, view, 1)
				require.NoError(t, f.d.observeFailedStage(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, facts))
			}
			observe(observerFacts(100))
			test.change(&view)
			observe(observerFacts(101))
			observe(observerFacts(102))
			records := prtIORRecords(t, &logs, failedStageCondition)
			require.Len(t, records, 2)
			require.Equal(t, test.want, records[1][test.field])
			if test.name == "unanimity" {
				require.NotContains(t, records[0], test.field)
				require.Equal(t, "115", records[1]["acceptance_from_contract_block"])
				key := stagedResultKey{f.app.ID, f.epoch.Index}
				notice := f.d.stagedResults[key]
				notice.reportedAt = time.Now().Add(-time.Minute)
				f.d.stagedResults[key] = notice
				observe(observerFacts(103))
				records = prtIORRecords(t, &logs, failedStageCondition)
				require.Len(t, records, 3)
				require.Equal(t, test.want, records[2][test.field])
			}
			f.consensus.AssertExpectations(t)
		})
	}
}

func TestFailedPRTObserverRejectsContradictoryStage(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*daveConsensusSnapshot)
	}{
		{"input bounds", func(view *daveConsensusSnapshot) { view.sealed.InputIndexUpperBound++ }},
		{"root tournament", func(view *daveConsensusSnapshot) { view.sealed.Tournament = common.HexToAddress("0xcafe") }},
		// An honest tournament cannot fail with a staged winner. The RPC stub
		// keeps the three epoch views consistent to exercise this separate check.
		{"failed tournament", func(view *daveConsensusSnapshot) { view.stage.IsTournamentFailed = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.app.Status = model.ApplicationStatus_Failed
			view := resultTestSnapshot(f.epoch, true)
			test.change(&view)
			facts := observerFacts(100)
			expectFailedStageView(f, facts, view, 1)
			err := f.d.observeFailedStage(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, facts)
			require.ErrorIs(t, err, txsender.ErrInconclusive)
			require.Empty(t, prtIORRecords(t, &logs, failedStageCondition))
			require.Empty(t, prtIORRecords(t, &logs, stagedIORCondition))
		})
	}
}

func TestFailedPRTObserverEndsOnlyStagesCoveredByAcceptance(t *testing.T) {
	for _, test := range []struct {
		name        string
		sealedSteps uint64
		covered     bool
		sawStage    bool
		wantLevel   string
	}{
		{"same epoch accepted", 1, true, true, "WARN"},
		{"later epoch accepted", 2, true, true, "WARN"},
		{"acceptance without local verdict", 1, true, true, "ERROR"},
		{"later epoch does not cover inputs", 2, false, true, "WARN"},
		{"stage was not observed", 1, true, false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.app.Status = model.ApplicationStatus_Failed
			f.app.ClaimStagingPeriod = 20
			if test.wantLevel == "ERROR" {
				f.epoch.CalculatedOutputsRoot = nil
			}
			observe := func(facts txsender.BlockRef) {
				t.Helper()
				require.NoError(t, f.d.observeFailedStage(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, facts))
			}
			if test.sawStage {
				staged := resultTestSnapshot(f.epoch, true)
				staged.sealed.StagingBlockNumber = 95
				before := observerFacts(100)
				expectFailedStageView(f, before, staged, 1)
				observe(before)
				require.Len(t, prtIORRecords(t, &logs, failedStageCondition), 1)
				require.Empty(t, prtIORRecords(t, &logs, failedStageEndCondition))
			}

			successor := *f.epoch
			successor.Index += test.sealedSteps
			successor.InputIndexLowerBound = f.epoch.InputIndexUpperBound
			if !test.covered {
				successor.InputIndexLowerBound--
			}
			successor.InputIndexUpperBound = successor.InputIndexLowerBound + 1
			successor.TournamentAddress = new(common.HexToAddress("0xcafe"))
			view := resultTestSnapshot(&successor, false)
			after := observerFacts(116)
			f.consensus.On("GetCurrentSealedEpoch", protectionOpts(after)).Return(view.sealed, nil).Maybe()
			f.consensus.On("CanStageTournamentResult", protectionOpts(after)).Return(view.stage, nil).Maybe()
			f.consensus.On("CanAcceptStagedTournamentResult", protectionOpts(after)).Return(view.accept, nil).Maybe()
			observe(after)
			observe(after)
			f.consensus.AssertCalled(t, "GetCurrentSealedEpoch", protectionOpts(after))
			ends := prtIORRecords(t, &logs, failedStageEndCondition)
			require.Empty(t, prtIORRecords(t, &logs, "ior_inputs_finalized"))
			if !test.sawStage {
				require.Empty(t, prtIORRecords(t, &logs, failedStageCondition))
				require.Empty(t, ends)
				return
			}
			require.Len(t, prtIORRecords(t, &logs, failedStageCondition), 1)
			if !test.covered {
				require.Empty(t, ends)
				return
			}
			require.Len(t, ends, 1)
			require.Equal(t, test.wantLevel, ends[0]["level"])
			require.Equal(t, "accepted", ends[0]["outcome"])
			require.Equal(t, "An accepted epoch finalized the inputs of this withheld epoch. Their refunds are unavailable.",
				ends[0]["msg"])
			require.EqualValues(t, f.epoch.Index, ends[0]["epoch_index"])
			require.Equal(t, string(f.d.defaultBlock), ends[0]["observation_policy"])
			require.EqualValues(t, after.Number, ends[0]["observation_block"])
			require.Equal(t, after.Hash.Hex(), ends[0]["observation_hash"])
		})
	}
}

func TestFailedPRTObserverDoesNotReadStageForFutureEpoch(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.app.Status = model.ApplicationStatus_Failed
	facts := observerFacts(100)
	f.epoch.LastBlock = facts.Number + 1
	view := resultTestSnapshot(f.epoch, true)
	f.consensus.On("GetCurrentSealedEpoch", protectionOpts(facts)).Return(view.sealed, nil).Maybe()
	f.consensus.On("CanStageTournamentResult", protectionOpts(facts)).Return(view.stage, nil).Maybe()
	f.consensus.On("CanAcceptStagedTournamentResult", protectionOpts(facts)).Return(view.accept, nil).Maybe()
	require.NoError(t, f.d.observeFailedStage(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, facts))
	f.consensus.AssertNotCalled(t, "GetCurrentSealedEpoch", mock.Anything)
	require.Empty(t, prtIORRecords(t, &logs, failedStageCondition))
}

func TestIORAcceptedEpochEndsOnlyCoveredStageNotices(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	covered := stagedResultKey{f.app.ID, f.epoch.Index - 1}
	future := stagedResultKey{f.app.ID, f.epoch.Index + 1}
	other := stagedResultKey{f.app.ID + 1, f.epoch.Index - 1}
	notice := stagedResultNotice{identity: stagedResultIdentity{tournament: *f.epoch.TournamentAddress, block: 10}, reportedAt: time.Now()}
	f.d.stagedResults = map[stagedResultKey]stagedResultNotice{covered: notice, future: notice, other: notice}
	event := &types.Log{BlockNumber: 100, TxHash: common.HexToHash("0xacce9")}
	f.d.reportAcceptedIOR(f.app, f.epoch, event)
	f.d.reportAcceptedIOR(f.app, f.epoch, event)
	require.NotContains(t, f.d.stagedResults, covered)
	require.Contains(t, f.d.stagedResults, future)
	require.Contains(t, f.d.stagedResults, other)
	records := prtIORRecords(t, &logs, "ior_inputs_finalized")
	require.Len(t, records, 1)
	require.Equal(t, "ERROR", records[0]["level"])
	require.Equal(t, float64(covered.epochIndex), records[0]["epoch_index"])
	require.Equal(t, event.TxHash.Hex(), records[0]["event_transaction"])
}

func TestIORForeclosureEndsStageNoticeAfterProjection(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.epoch.HtifTohostDataBlock[16] = 31
	f.app.ForecloseBlock = 95
	view := resultTestSnapshot(f.epoch, true)
	require.NoError(t, f.d.recordTournamentResult(t.Context(), f.app, f.epoch, view, observerFacts(100)))
	require.Equal(t, model.EpochStatus_ClaimComputed, f.epoch.Status)
	require.Nil(t, f.epoch.StagedAtBlock)
	records := prtIORRecords(t, &logs, "ior_result_foreclosed")
	require.Len(t, records, 1, "the current stage supplies the signal without a persisted stage")
	require.Equal(t, "ERROR", records[0]["level"])
	require.Equal(t, float64(95), records[0]["foreclose_block"])
	require.Empty(t, prtIORRecords(t, &logs, "ior_inputs_finalized"))
	f.repo.AssertExpectations(t)
}

func TestPRTWarnsOnceForZeroStagingPeriod(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.app.ClaimStagingPeriod = 0
	f.d.warnZeroStagingPeriod(f.app)
	f.d.warnZeroStagingPeriod(f.app)
	f.app.ClaimStagingPeriod = 1
	f.d.warnZeroStagingPeriod(f.app)
	records := prtIORRecords(t, &logs, "zero_claim_staging_period")
	require.Len(t, records, 1)
	require.Equal(t, "WARN", records[0]["level"])
	require.Equal(t, float64(0), records[0]["claim_staging_period"])
}
