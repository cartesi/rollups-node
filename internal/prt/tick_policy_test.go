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

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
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
	for _, writer := range []string{storeEpochSubmissionWriter, storePRTChosenResultWriter} {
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
			admission := &repository.DeploymentAssessment{Identity: deploymentIdentity(f.app), ResetGeneration: 1}
			for range 2 {
				tickHead(client, head)
				expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(head), f.epoch)
				switch writer {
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
					f.repo.On(storePRTChosenResultWriter, mock.Anything, admission.Identity, admission.ResetGeneration, f.epoch.Index,
						repository.EpochEvent{Block: head, TransactionHash: raw.TxHash}, machine, outputs).
						Return(repository.ErrNoUpdate).Once()
				case storeEpochSubmissionWriter:
					verdict := expectPRTVerdict(f.repo.prtRepositoryMock, f.app, f.epoch, head, repository.EpochClaimResult{}, nil)
					event := repository.EpochEvent{Block: 80, TransactionHash: common.HexToHash("0x80")}
					find := f.repo.On("FindRootJoinByCommitment", mock.Anything, f.app.ID, f.epoch.Index,
						*f.epoch.TournamentAddress, *f.epoch.Commitment, *f.epoch.MachineHash, head).
						Return(&event, nil).Once().NotBefore(verdict)
					f.repo.On(storeEpochSubmissionWriter, mock.Anything, f.app.ID, f.epoch.Index, event, admission).
						Return(repository.ErrNoUpdate).Once().NotBefore(find)
				}
				_, err := f.d.Tick(t.Context())
				require.NoError(t, err, "the supervisor must not log a tick ERROR for an admission wait")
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
}
