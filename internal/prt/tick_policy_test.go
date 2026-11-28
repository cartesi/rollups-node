// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	activeApplicationName     = "active application"
	foreclosedApplicationName = "foreclosed application"
	secondApplicationName     = "second"
	boundaryReadName          = "application boundary"
	applicationPageName       = "application page"
	configuredHeadName        = "configured head"
)

func tickFixture(t *testing.T) (*deliveryFixture, *ethClientMock) {
	t.Helper()
	f := newDeliveryFixture(t)
	f.d.delivery = f.d
	f.d.defaultBlock = model.DefaultBlock_Finalized
	f.d.pollInterval = time.Second
	client := &ethClientMock{}
	f.d.client = client
	expectNumericWindowHeaders(client)
	return f, client
}

func tickHead(client *ethClientMock, head uint64) {
	client.On("HeaderByNumber", mock.Anything, big.NewInt(rpc.FinalizedBlockNumber.Int64())).
		Return(&types.Header{Number: new(big.Int).SetUint64(head)}, nil).Once()
}

func TestPRTTickOnlyObservesAndDoesNotCreateEmptyCoverage(t *testing.T) {
	f, client := tickFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.d.submissionEnabled = true
	f.repo.publishedRoots = nil
	f.repo.storedTournaments = nil
	f.app.Status = model.ApplicationStatus_Failed
	second := *f.app
	second.ID++
	second.Name = secondApplicationName
	f.app.ClaimStagingPeriod = 0
	second.ClaimStagingPeriod = 1
	second.IApplicationAddress = common.HexToAddress("0x901")
	second.IConsensusAddress = common.HexToAddress("0x902")
	f.repo.apps = append(f.repo.apps, &second)
	secondConsensus := newCompatibleDaveConsensusAdapterMock(second.IConsensusAddress)
	f.factory.On("CreateDaveConsensusAdapter", second.IConsensusAddress).Return(secondConsensus, nil)
	f.repo.On("ListEpochs", mock.Anything, mock.Anything, repository.EpochFilter{HasTournament: new(true)},
		repository.Pagination{}, false).Return([]*model.Epoch{}, uint64(0), nil)
	f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, mock.Anything).Return((*uint64)(nil), nil)
	for tick := range 2 {
		head := uint64(101 + tick)
		tickHead(client, head)
		f.block.Number = uint64(120 + tick)
		expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(head))
		expectProtectionReads(t, &f.repo.Mock, f.factory, secondConsensus, observerFacts(head))
		reschedule, err := f.d.Tick(t.Context())
		require.False(t, reschedule)
		require.NoError(t, err)
		require.Equal(t, uint64(100), f.app.LastTournamentCheckBlock)
		require.Equal(t, uint64(100), second.LastTournamentCheckBlock)
	}
	require.Empty(t, f.backend.headerReads, "the observer never calls the sender")
	require.Empty(t, f.repo.windows, "no tournament means no fabricated interval")
	require.Empty(t, f.backend.published)
	warnings := prtIORRecords(t, &logs, "zero_claim_staging_period")
	require.Len(t, warnings, 1)
	require.Equal(t, "WARN", warnings[0]["level"])
	client.AssertNotCalled(t, "BlockNumber", mock.Anything)
	client.AssertExpectations(t)
}

func TestPRTSweepRetriesEvenWhenObservationFails(t *testing.T) {
	f, _ := tickFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	observationErr := errors.New("cannot list applications for observation")
	sweepErr := errors.New("database unavailable")
	f.repo.boundaryError = observationErr
	const appID int64 = 11
	var sweeps int
	f.repo.sweepChildChunks = func(ctx context.Context) (map[int64]int64, error) {
		require.NoError(t, ctx.Err())
		sweeps++
		switch sweeps {
		case 1:
			return nil, sweepErr
		case 2:
			return map[int64]int64{appID: 1}, nil
		default:
			return nil, nil
		}
	}

	_, err := f.d.Tick(t.Context())
	require.ErrorIs(t, err, observationErr)
	failures := prtIORRecords(t, &logs, "prt_child_chunk_sweep_failed")
	require.Len(t, failures, 1)
	require.Equal(t, "ERROR", failures[0]["level"])
	require.Contains(t, failures[0]["error"], sweepErr.Error())
	require.Equal(t, 1, sweeps, "retry must wait for the next tick")

	_, err = f.d.Tick(t.Context())
	require.ErrorIs(t, err, observationErr)
	removed := prtIORRecords(t, &logs, "prt_child_chunks_swept")
	require.Len(t, removed, 1)
	require.EqualValues(t, appID, removed[0]["application_id"])
	require.EqualValues(t, 1, removed[0]["chunks"])
	require.Equal(t, 3, sweeps, "the successful retry continues until the repository is empty")
}

func TestPRTSweepReportsCommittedBatchBeforeDatabaseError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, _ := tickFixture(t)
		var logs bytes.Buffer
		f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		f.repo.apps = nil
		var observed bool
		f.repo.onBoundary = func() { observed = true }
		const appID, removed int64 = 11, 17
		dbErr := errors.New("database unavailable during the second batch")
		var sweeps int
		f.repo.sweepChildChunks = func(ctx context.Context) (map[int64]int64, error) {
			require.NoError(t, ctx.Err())
			sweeps++
			require.LessOrEqual(t, sweeps, 2, "a database error must end the sweep for this tick")
			if sweeps == 1 {
				return map[int64]int64{appID: removed}, nil
			}
			return nil, dbErr
		}

		_, err := f.d.Tick(t.Context())
		require.NoError(t, err)
		require.Equal(t, 2, sweeps)
		require.True(t, observed, "the observation must still run")

		failures := prtIORRecords(t, &logs, "prt_child_chunk_sweep_failed")
		require.Len(t, failures, 1)
		require.Equal(t, "ERROR", failures[0]["level"])
		require.Contains(t, failures[0]["error"], dbErr.Error())
		require.Empty(t, prtIORRecords(t, &logs, "prt_child_chunk_sweep_budget_exhausted"))

		progress := prtIORRecords(t, &logs, "prt_child_chunks_swept")
		require.Len(t, progress, 1, "report the committed first batch after the second batch fails")
		require.Equal(t, "INFO", progress[0]["level"])
		require.Equal(t, float64(appID), progress[0]["application_id"])
		require.Equal(t, float64(removed), progress[0]["chunks"])
	})
}

func TestPRTSweepMakesProgressAcrossTickBudgets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, _ := tickFixture(t)
		const budget, batchDuration = 5 * time.Second, 2 * time.Second
		const firstApp, secondApp int64 = 11, 12
		f.d.pollInterval = budget
		var logs bytes.Buffer
		f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		f.repo.apps = nil
		var observed int
		f.repo.onBoundary = func() { observed++ }

		batches := []map[int64]int64{
			{firstApp: 4, secondApp: 3},
			{firstApp: 6},
			{secondApp: 9},
			{firstApp: 12},
			{secondApp: 1},
		}
		var committed, calls int
		var started time.Time
		f.repo.sweepChildChunks = func(ctx context.Context) (map[int64]int64, error) {
			calls++
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			require.Equal(t, started.Add(budget), deadline, "all batches in a tick share one deadline")
			if committed == len(batches) {
				return nil, nil
			}
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("cancel in-flight batch: %w", ctx.Err())
			case <-time.After(batchDuration):
				batch := batches[committed]
				committed++
				return batch, nil
			}
		}

		for i, pass := range []struct {
			committed int
			calls     int
			elapsed   time.Duration
			removed   map[int64]int64
		}{
			{2, 3, budget, map[int64]int64{firstApp: 10, secondApp: 3}},
			{4, 6, budget, map[int64]int64{firstApp: 12, secondApp: 9}},
			{5, 8, batchDuration, map[int64]int64{secondApp: 1}},
		} {
			logs.Reset()
			started = time.Now()
			_, err := f.d.Tick(t.Context())
			require.NoError(t, err)
			require.Equal(t, pass.elapsed, time.Since(started))
			require.Equal(t, pass.committed, committed)
			require.Equal(t, pass.calls, calls)
			require.Equal(t, i+1, observed, "observation must continue after maintenance")
			require.Empty(t, prtIORRecords(t, &logs, "prt_child_chunk_sweep_failed"))

			removed := make(map[int64]int64)
			for _, record := range prtIORRecords(t, &logs, "prt_child_chunks_swept") {
				require.Equal(t, "INFO", record["level"])
				appID, ok := record["application_id"].(float64)
				require.True(t, ok)
				chunks, ok := record["chunks"].(float64)
				require.True(t, ok)
				require.NotContains(t, removed, int64(appID), "one log per application in the tick")
				removed[int64(appID)] = int64(chunks)
			}
			require.Equal(t, pass.removed, removed, "report every committed batch, including before expiration")
		}
	})
}

func TestPRTSweepRateLimitsBudgetWarnings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, _ := tickFixture(t)
		var logs bytes.Buffer
		f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		f.repo.apps = nil
		committed := []map[int64]int64{{11: 4, 12: 3}, {11: 6}}
		f.repo.sweepChildChunks = func(ctx context.Context) (map[int64]int64, error) {
			if len(committed) > 0 {
				batch := committed[0]
				committed = committed[1:]
				return batch, nil
			}
			<-ctx.Done()
			return nil, fmt.Errorf("cancel sweep batch: %w", ctx.Err())
		}
		tick := func(warnings, removed int) {
			started := time.Now()
			_, err := f.d.Tick(t.Context())
			require.NoError(t, err)
			require.Equal(t, f.d.pollInterval, time.Since(started))
			records := prtIORRecords(t, &logs, "prt_child_chunk_sweep_budget_exhausted")
			require.Len(t, records, warnings)
			require.Equal(t, "WARN", records[warnings-1]["level"])
			require.Equal(t, float64(removed), records[warnings-1]["removed_chunks"])
			require.Empty(t, prtIORRecords(t, &logs, "prt_child_chunk_sweep_failed"))
		}

		tick(1, 13)
		tick(1, 13) // The repeated timeout has no progress and cannot emit another warning yet.
		time.Sleep(publicationWarningInterval - 2*f.d.pollInterval)
		tick(2, 0)
	})
}

func TestPRTSweepReportsDatabaseErrorAtBudgetDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, _ := tickFixture(t)
		var logs bytes.Buffer
		f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		f.repo.apps = nil
		dbErr := errors.New("database failure at the sweep deadline")
		f.repo.sweepChildChunks = func(ctx context.Context) (map[int64]int64, error) {
			<-ctx.Done()
			return nil, dbErr
		}

		_, err := f.d.Tick(t.Context())
		require.NoError(t, err)
		failures := prtIORRecords(t, &logs, "prt_child_chunk_sweep_failed")
		require.Len(t, failures, 1)
		require.Equal(t, "ERROR", failures[0]["level"])
		require.Contains(t, failures[0]["error"], dbErr.Error())
		require.Empty(t, prtIORRecords(t, &logs, "prt_child_chunk_sweep_budget_exhausted"))
	})
}

func TestPRTSweepHandlesShutdownCancellation(t *testing.T) {
	dbErr := errors.New("database unavailable")
	for _, tc := range []struct {
		name      string
		shutdown  bool
		sweepErr  error
		wantError bool
	}{
		{"parent cancellation", true, context.Canceled, false},
		{"dependency cancellation", false, context.Canceled, true},
		{"database error during shutdown", true, errors.Join(context.Canceled, dbErr), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := tickFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.repo.apps = nil
			var observed bool
			f.repo.onBoundary = func() { observed = true }
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.repo.sweepChildChunks = func(sweepCtx context.Context) (map[int64]int64, error) {
				if tc.shutdown {
					cancel()
					require.ErrorIs(t, sweepCtx.Err(), context.Canceled)
				}
				return nil, fmt.Errorf("child chunk sweep: %w", tc.sweepErr)
			}

			_, err := f.d.Tick(ctx)
			require.NoError(t, err)
			failures := prtIORRecords(t, &logs, "prt_child_chunk_sweep_failed")
			if tc.wantError {
				require.Len(t, failures, 1)
				require.Equal(t, "ERROR", failures[0]["level"])
				require.Contains(t, failures[0]["error"], tc.sweepErr.Error())
			} else {
				require.Empty(t, failures)
			}
			require.Empty(t, prtIORRecords(t, &logs, "prt_child_chunk_sweep_budget_exhausted"))
			require.Equal(t, !tc.shutdown, observed)
		})
	}
}

func TestPRTTickWithoutApplicationsDoesNotReadHead(t *testing.T) {
	f, client := tickFixture(t)
	f.repo.apps = nil
	reschedule, err := f.d.Tick(t.Context())
	require.False(t, reschedule)
	require.NoError(t, err)
	require.Empty(t, client.Calls)
}

func TestPRTTickSuppressesHeadReadCancellationDuringShutdown(t *testing.T) {
	f, client := tickFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client.On("HeaderByNumber", mock.Anything, big.NewInt(rpc.FinalizedBlockNumber.Int64())).
		Run(func(mock.Arguments) { cancel() }).Return((*types.Header)(nil), context.Canceled).Once()
	_, err := f.d.Tick(ctx)
	require.NoError(t, err)
	require.Empty(t, f.backend.published)
}

func TestPRTTickPreservesDependencyCancellationAndDeadlines(t *testing.T) {
	dbError := errors.New("database unavailable")
	branches := []string{boundaryReadName, applicationPageName, configuredHeadName, activeApplicationName, foreclosedApplicationName}
	for _, branch := range branches {
		for _, test := range []struct {
			name     string
			shutdown bool
			cause    error
			quiet    bool
		}{
			{"shutdown cancellation", true, context.Canceled, true},
			{"wrapped shutdown", true, fmt.Errorf("read: %w", context.Canceled), true},
			{"joined shutdown", true, errors.Join(context.Canceled, fmt.Errorf("read: %w", context.Canceled)), true},
			{"dependency cancellation", false, context.Canceled, false},
			{"database during shutdown", true, dbError, false},
			{"mixed database during shutdown", true, errors.Join(context.Canceled, dbError), false},
			{"deadline during shutdown", true, errors.Join(context.Canceled, context.DeadlineExceeded), false},
		} {
			t.Run(branch+"/"+test.name, func(t *testing.T) {
				f, client := tickFixture(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if branch == foreclosedApplicationName {
					f.app.ForecloseBlock = 100
				}
				switch branch {
				case boundaryReadName:
					f.repo.boundaryError = test.cause
				case applicationPageName:
					f.repo.pageError = test.cause
					tickHead(client, 100)
				case configuredHeadName:
					client.On("HeaderByNumber", mock.Anything, big.NewInt(rpc.FinalizedBlockNumber.Int64())).
						Return((*types.Header)(nil), test.cause).Once()
				default:
					tickHead(client, 100)
					f.repo.On("ListEpochs", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
						Return([]*model.Epoch(nil), uint64(0), test.cause).Run(func(mock.Arguments) {
						if test.shutdown {
							cancel()
						}
					}).Once()
				}
				if test.shutdown && branch != activeApplicationName && branch != foreclosedApplicationName {
					// Cancellation happens at the failing dependency, after Tick's entry check.
					f.repo.onBoundary = func() {
						if branch == boundaryReadName {
							cancel()
						}
					}
					f.repo.onPage = func() {
						if branch == applicationPageName {
							cancel()
						}
					}
					if branch == configuredHeadName {
						client.ExpectedCalls[len(client.ExpectedCalls)-1].Run(func(mock.Arguments) { cancel() })
					}
				}
				if !test.shutdown && (branch == activeApplicationName || branch == foreclosedApplicationName) {
					expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(100))
				}
				_, err := f.d.Tick(ctx)
				if test.quiet {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, test.cause)
				}
				require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
				require.Empty(t, f.backend.published)
			})
		}
	}
}

func TestPRTTickRetainsEarlierApplicationErrorDuringShutdown(t *testing.T) {
	f, client := tickFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	firstError := errors.New("first observation failed")
	second := *f.app
	second.ID++
	second.Name = "second"
	second.ForecloseBlock = 100
	f.repo.apps = append(f.repo.apps, &second)
	tickHead(client, 100)
	f.repo.On("ListEpochs", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
		Return([]*model.Epoch(nil), uint64(0), firstError).Once()
	f.repo.On("ListEpochs", mock.Anything, second.Name, mock.Anything, repository.Pagination{}, false).
		Run(func(mock.Arguments) { cancel() }).Return([]*model.Epoch(nil), uint64(0), context.Canceled).Once()
	expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(100))
	_, err := f.d.Tick(ctx)
	require.ErrorIs(t, err, firstError)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, f.backend.published)
}

func TestPRTTickWaitsForEpochWriteAdmission(t *testing.T) {
	for _, writer := range []string{reconcileEpochClaimWriter, storeEpochSubmissionWriter, storePRTChosenResultWriter} {
		t.Run(writer, func(t *testing.T) {
			f, client := tickFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			f.repo.storedTournaments = nil
			f.repo.On("ListEpochs", mock.Anything, f.app.Name, repository.EpochFilter{HasTournament: new(true)},
				repository.Pagination{}, false).Return([]*model.Epoch{f.epoch}, uint64(1), nil).Twice()
			const head = uint64(100)
			if writer == storePRTChosenResultWriter {
				f.epoch.AcceptedAtBlock = new(head)
				f.epoch.AcceptedTransactionHash = new(common.HexToHash("0x900"))
				f.epoch.Status = model.EpochStatus_Closed
				f.epoch.CalculatedOutputsRoot = nil
			} else {
				f.repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.TournamentAddress.Hex()).
					Return((*model.Tournament)(nil), nil).Twice()
			}
			key := deploymentIdentity(f.app)
			for range 2 {
				tickHead(client, head)
				expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(head), f.epoch)
				switch writer {
				case reconcileEpochClaimWriter:
					expectPRTVerdict(f.repo.prtRepositoryMock, f.app, f.epoch, head, repository.EpochClaimResult{}, repository.ErrNoUpdate)
				case storePRTChosenResultWriter:
					raw := &types.Log{Address: f.app.IConsensusAddress, TxHash: *f.epoch.AcceptedTransactionHash,
						BlockNumber: head, BlockHash: observerFacts(head).Hash}
					client.On("TransactionReceipt", mock.Anything, raw.TxHash).Return(&types.Receipt{
						TxHash: raw.TxHash, BlockNumber: new(big.Int).SetUint64(head), BlockHash: raw.BlockHash,
						Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{raw},
					}, nil).Once()
					machine, outputs := *f.epoch.MachineHash, *f.epoch.TxBufferDataBlock
					f.consensus.On("ParseEpochSealed", *raw).Return(&idaveconsensus.IDaveConsensusEpochSealed{
						EpochNumber: new(big.Int).SetUint64(f.epoch.Index + 1), InitialMachineStateHash: machine,
						OutputsMerkleRoot: outputs, Raw: *raw,
					}, nil).Once()
					f.repo.On(storePRTChosenResultWriter, mock.Anything, *fixtureAdmission(f.app), f.epoch.Index,
						repository.EpochEvent{Block: head, TransactionHash: raw.TxHash}, machine, outputs).
						Return(repository.ErrNoUpdate).Once()
				case storeEpochSubmissionWriter:
					verdict := expectPRTVerdict(f.repo.prtRepositoryMock, f.app, f.epoch, head, repository.EpochClaimResult{}, nil)
					event := repository.EpochEvent{Block: 80, TransactionHash: common.HexToHash("0x80")}
					find := f.repo.On("FindRootJoinByCommitment", mock.Anything, f.app.ID, f.epoch.Index,
						*f.epoch.TournamentAddress, *f.epoch.Commitment, *f.epoch.MachineHash, head).
						Return(&event, nil).Once().NotBefore(verdict)
					f.repo.On(storeEpochSubmissionWriter, mock.Anything, f.app.ID, f.epoch.Index, event, fixtureAdmission(f.app)).
						Return(repository.ErrNoUpdate).Once().NotBefore(find)
				}
				_, err := f.d.Tick(t.Context())
				require.NoError(t, err, "the supervisor must not log a tick ERROR for an admission wait")
				require.False(t, f.d.deployments.capture(key).snapshot.Recheck, "a refused write requests no new verification")
			}

			require.NotContains(t, logs.String(), "level=ERROR")
			require.Equal(t, 1, strings.Count(logs.String(), `level=WARN msg="PRT observation waits for deployment admission"`))
			require.Contains(t, logs.String(), "writer="+writer)
			if writer != storeEpochSubmissionWriter {
				f.repo.AssertNumberOfCalls(t, storeEpochSubmissionWriter, 0)
			}
			if writer == storePRTChosenResultWriter {
				require.Nil(t, f.epoch.ChainMachineHash)
				require.Nil(t, f.epoch.ChainOutputsRoot)
			}
			f.repo.AssertExpectations(t)
			f.consensus.AssertExpectations(t)
			client.AssertExpectations(t)
		})
	}
	t.Run("derived stage", testPRTTickWaitsForDerivedStageAdmission)
}

func testPRTTickWaitsForDerivedStageAdmission(t *testing.T) {
	f, client := tickFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	f.repo.storedTournaments = nil
	f.epoch.Status = model.EpochStatus_ClaimWon
	const head = uint64(100)
	stage := repository.PRTEpochStage{Index: f.epoch.Index,
		Event:   repository.EpochEvent{Block: 98, TransactionHash: common.HexToHash("0x98")},
		Machine: *f.epoch.MachineHash, Outputs: *f.epoch.TxBufferDataBlock}
	f.epoch.StagedAtBlock, f.epoch.StagedTransactionHash = &stage.Event.Block, &stage.Event.TransactionHash
	view := resultTestSnapshot(f.epoch, true)
	view.sealed.StagingBlockNumber = stage.Event.Block

	abi, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	require.NoError(t, err)
	event := abi.Events["EpochStaged"]
	data, err := event.Inputs.NonIndexed().Pack(stage.Machine, stage.Outputs)
	require.NoError(t, err)
	raw := &types.Log{Address: f.app.IConsensusAddress, TxHash: stage.Event.TransactionHash,
		BlockNumber: stage.Event.Block, BlockHash: observerFacts(stage.Event.Block).Hash, Data: data,
		Topics: []common.Hash{event.ID, common.BigToHash(new(big.Int).SetUint64(stage.Index))}}
	client.On("TransactionReceipt", mock.Anything, raw.TxHash).Return(&types.Receipt{
		TxHash: raw.TxHash, BlockNumber: new(big.Int).SetUint64(raw.BlockNumber), BlockHash: raw.BlockHash,
		Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{raw},
	}, nil).Twice()
	f.consensus.On("GetCurrentSealedEpoch", protectionOpts(observerFacts(head))).Return(view.sealed, nil).Twice()
	f.consensus.On("CanStageTournamentResult", protectionOpts(observerFacts(head))).Return(view.stage, nil).Twice()
	f.consensus.On("CanAcceptStagedTournamentResult", protectionOpts(observerFacts(head))).Return(view.accept, nil).Twice()
	f.repo.On("ListEpochs", mock.Anything, f.app.Name, repository.EpochFilter{HasTournament: new(true)},
		repository.Pagination{}, false).Return([]*model.Epoch{f.epoch}, uint64(1), nil).Twice()
	f.repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.TournamentAddress.Hex()).
		Return((*model.Tournament)(nil), nil).Twice()

	for range 2 {
		tickHead(client, head)
		expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(head), f.epoch)
		ordinary := expectPRTVerdict(f.repo.prtRepositoryMock, f.app, f.epoch, head, repository.EpochClaimResult{}, nil)
		f.repo.On(reconcileEpochClaimWriter, mock.Anything, mock.MatchedBy(func(req repository.EpochClaimRequest) bool {
			return req.ApplicationID == f.app.ID && req.Index == stage.Index && req.ObservedBlock == head &&
				req.PRTStage != nil && *req.PRTStage == stage && req.PRTAcceptance == nil &&
				req.Deployment != nil && req.Deployment.Identity == deploymentIdentity(f.app)
		})).Return(repository.EpochClaimResult{}, repository.ErrNoUpdate).Once().NotBefore(ordinary)

		_, err := f.d.Tick(t.Context())
		require.NoError(t, err, "the supervisor must not log a tick ERROR for a stage admission wait")
		require.False(t, f.d.deployments.capture(deploymentIdentity(f.app)).snapshot.Recheck,
			"a refused write requests no new verification")
		require.Equal(t, model.EpochStatus_ClaimWon, f.epoch.Status)
		require.Equal(t, &stage.Event.TransactionHash, f.epoch.StagedTransactionHash)
	}

	require.NotContains(t, logs.String(), "level=ERROR")
	require.Equal(t, 1, strings.Count(logs.String(), `level=WARN msg="PRT observation waits for deployment admission"`))
	require.Contains(t, logs.String(), "writer="+reconcileEpochClaimWriter)
	f.repo.AssertExpectations(t)
	f.consensus.AssertExpectations(t)
	client.AssertExpectations(t)
}

func TestPRTTickWaitsForDeploymentVerificationWrite(t *testing.T) {
	dbErr := errors.New("verification database unavailable")
	for _, test := range []struct {
		name     string
		refresh  bool
		writeErr error
	}{
		{name: "full check", writeErr: repository.ErrNoUpdate},
		{name: "compatible refresh", refresh: true, writeErr: repository.ErrNoUpdate},
		{name: "independent failure", writeErr: errors.Join(repository.ErrNoUpdate, dbErr)},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, client := tickFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			key := deploymentIdentity(f.app)
			previous := f.d.deployments.capture(key)
			if test.refresh {
				f.repo.measuredIdentity = encodeMeasuredIdentity(t, testedMachineIdentity.MarchID, 22007)
				f.consensus.deploymentRead = func(context.Context, txsender.BlockRef) (DeploymentEvidence, error) {
					t.Fatal("patch-only refresh must reuse the deployment check")
					return DeploymentEvidence{}, nil
				}
			} else {
				f.d.deployments = deploymentCache{}
			}
			const head = uint64(100)
			f.epoch.Status = model.EpochStatus_ClaimAccepted
			f.epoch.AcceptedAtBlock = new(head)
			f.repo.storedTournaments = nil
			f.repo.On("ListEpochs", mock.Anything, f.app.Name, repository.EpochFilter{HasTournament: new(true)},
				repository.Pagination{}, false).Return([]*model.Epoch{f.epoch}, uint64(1), nil).Twice()
			writes := 0
			f.repo.deploymentWrite = func(_ context.Context, req repository.DisputeDeploymentVerification) error {
				writes++
				require.Equal(t, key, req.Identity)
				require.Equal(t, model.VerificationVerified, req.Result)
				return test.writeErr
			}
			for range 2 {
				tickHead(client, head)
				expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(head), f.epoch)
				_, err := f.d.Tick(t.Context())
				if errors.Is(test.writeErr, dbErr) {
					require.ErrorIs(t, err, dbErr)
					require.ErrorIs(t, err, repository.ErrNoUpdate)
					require.ErrorContains(t, err, deploymentVerificationWriter)
				} else {
					require.NoError(t, err, "the supervisor must not log a tick ERROR for a refused verification")
				}
			}
			require.Equal(t, 2, writes)
			if !errors.Is(test.writeErr, dbErr) {
				require.NotContains(t, logs.String(), "level=ERROR")
			}
			require.Equal(t, 1, strings.Count(logs.String(), `level=WARN msg="PRT deployment verification waits for evidence"`))
			require.Contains(t, logs.String(), "reason=verification_write_unconfirmed")
			require.Contains(t, logs.String(), deploymentVerificationWriter)
			current := f.d.deployments.capture(key)
			if test.refresh {
				require.Equal(t, previous, current)
			} else {
				require.Equal(t, deploymentNone, current.snapshot.State)
				require.Nil(t, current.snapshot.Admission)
			}
			f.repo.AssertExpectations(t)
			f.consensus.AssertExpectations(t)
			client.AssertExpectations(t)
		})
	}
}

func TestPRTTickWaitsForApplicationLinks(t *testing.T) {
	refused := &model.DeploymentRefusal{Cause: "foreign application addresses"}
	readErr := errors.New("independent RPC failure")
	for _, test := range []struct {
		name    string
		linkErr error
		root    bool
		joined  bool
	}{
		{name: "refusal without a known root", linkErr: refused},
		{name: "refusal with an open root", linkErr: refused, root: true},
		{name: "refusal with a live commitment", linkErr: refused, root: true, joined: true},
		{name: "unconfirmed Dave application link", linkErr: txsender.ErrInconclusive},
		{name: "unconfirmed Dave application link with an open root", linkErr: txsender.ErrInconclusive, root: true},
		{name: "refusal with a failed read", linkErr: errors.Join(refused, readErr)},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, client := tickFixture(t)
			var out bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&out, nil))
			f.d.deployments = deploymentCache{}
			f.repo.storedTournaments = nil
			f.repo.publishedRoots = nil
			f.consensus.daveApplication = func(context.Context, common.Address, txsender.BlockRef) error {
				return test.linkErr
			}
			const head, deadline = uint64(100), uint64(110)
			facts := observerFacts(head)
			var epochs []*model.Epoch
			if test.root || test.linkErr != refused {
				epochs = []*model.Epoch{f.epoch}
			}
			f.repo.On("ListEpochs", mock.Anything, f.app.Name, repository.EpochFilter{HasTournament: new(true)},
				repository.Pagination{}, false).Return(epochs, uint64(len(epochs)), nil).Twice()
			wantNotice := `level=WARN msg="PRT deployment verification waits for evidence"`
			if test.root {
				wantNotice = `level=WARN msg="PRT protection waits for evidence"`
			}
			if test.root && test.linkErr == refused {
				if test.joined {
					f.epoch.SubmittedAtBlock = new(head - 1)
					f.repo.On("GetCommitment", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.Index,
						f.epoch.TournamentAddress.Hex(), f.epoch.Commitment.Hex()).Return(&model.Commitment{
						Snapshot: model.CommitmentSnapshot{AsOfBlock: head, ClockRunning: true, ClockDeadline: deadline},
					}, nil).Twice()
				} else {
					f.repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.TournamentAddress.Hex()).
						Return((*model.Tournament)(nil), nil).Twice()
					root := &tournamentAdapterMock{}
					f.factory.On("CreateTournamentAdapter", *f.epoch.TournamentAddress).Return(root, nil).Twice()
					root.On("Descriptor", protectionOpts(facts)).
						Return(TournamentDescriptor{StartInstant: f.epoch.LastBlock, Allowance: deadline - f.epoch.LastBlock}, nil).Twice()
				}
			} else if !test.root && test.linkErr != refused {
				// An unconfirmed read still allows the observer to look for a protection clock.
				f.epoch.AcceptedAtBlock = new(head)
			}

			for range 2 {
				tickHead(client, head)
				if test.linkErr != refused {
					// The protection fixture can read an open root with allowance 300.
					// It does not use the deadline-110 fixtures for conclusive refusals.
					expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, facts, f.epoch)
				}
				_, err := f.d.Tick(t.Context())
				if errors.Is(test.linkErr, readErr) {
					require.ErrorIs(t, err, readErr)
				} else {
					require.NoError(t, err)
				}
			}
			if !errors.Is(test.linkErr, readErr) {
				require.NotContains(t, out.String(), "level=ERROR")
				require.Equal(t, 1, strings.Count(out.String(), wantNotice), out.String())
				require.Contains(t, out.String(), "application="+f.app.Name)
				require.NotContains(t, out.String(), refused.Cause)
				reason := "application_link_unavailable"
				if test.linkErr == refused {
					reason = "application_link_mismatch"
					require.Contains(t, out.String(), `operator_action="Re-register with the correct contract links"`)
				} else {
					require.NotContains(t, out.String(), "operator_action=")
				}
				require.Contains(t, out.String(), "reason="+reason)
			}
			if test.root && test.linkErr == refused {
				clock := "join_close_block=110"
				if test.joined {
					clock = "commitment_close_block=110"
				}
				require.Contains(t, out.String(), clock)
			}
			f.repo.AssertExpectations(t)
			f.factory.AssertExpectations(t)
			f.consensus.AssertExpectations(t)
			client.AssertExpectations(t)
		})
	}
}
