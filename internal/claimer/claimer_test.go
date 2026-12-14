// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"bytes"
	"context"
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

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestDoNothing(t *testing.T) {
	s, chain := newServiceMock()
	observer, repo, _, _ := observerFixture(t)
	repo.apps = nil
	s.claimObserver = observer
	chain.On("getDefaultBlockNumber", mock.Anything).Return(big.NewInt(0), nil).Once()
	more, err := s.Tick(t.Context())
	require.NoError(t, err)
	require.False(t, more)
	require.Empty(t, repo.factCoverage)
	chain.AssertExpectations(t)
}

func TestTickInterleavesStagesWithPinnedBlockAndReschedulesOnProgress(t *testing.T) {
	s, blockchain := newServiceMock()
	observer, repo, chain, app := observerFixture(t)
	s.claimObserver = observer
	blockchain.On("getDefaultBlockNumber", mock.Anything).Return(big.NewInt(100), nil).Once()
	stage := observerFact(39, 90, common.HexToHash("0x33"), common.HexToHash("0x44"))
	stage.Acceptance = &types.Log{BlockNumber: 90, TxHash: common.HexToHash("0x90")}
	chain.scan = func(_ context.Context, _ *model.Application, cursor uint64, _ *claimRead) (*claimScan, error) {
		require.Zero(t, cursor)
		return observerBatch(99, stage), nil
	}
	more, err := s.Tick(t.Context())
	require.NoError(t, err)
	require.True(t, more)
	require.EqualValues(t, 99, repo.factCoverage[app.ID])
	require.EqualValues(t, 89, repo.safe[app.ID])
	require.Equal(t, stage.Acceptance.TxHash, repo.facts[app.ID][0].Acceptance.TransactionHash)
	blockchain.AssertExpectations(t)
}

func TestTickCancellationRequiresCanceledServiceContext(t *testing.T) {
	stages := []string{"getDefaultBlockNumber", "list enabled applications", "quorum submission page", "diagnostics page"}
	for stage, name := range stages {
		for _, canceled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/canceled=%t", name, canceled), func(t *testing.T) {
				s, blockchain := newServiceMock()
				observer, repo, _, _ := observerFixture(t)
				s.claimObserver = observer
				repo.apps = nil
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				fail := func() error {
					if canceled {
						cancel()
					}
					return fmt.Errorf("dependency: %w", context.Canceled)
				}
				var blockErr error
				if stage == 0 {
					blockErr = fail()
				}
				blockchain.On("getDefaultBlockNumber", mock.Anything).Return(big.NewInt(100), blockErr).Once()
				switch stage {
				case 1:
					repo.listHook = func(repository.ApplicationFilter) error { return fail() }
				case 2:
					repo.quorumHook = func(repository.ClaimCursor) (repository.ClaimPage, error) { return repository.ClaimPage{}, fail() }
				case 3:
					repo.diagnosticsHook = func(repository.ClaimCursor) (repository.ClaimPage, error) {
						return repository.ClaimPage{}, fail()
					}
				}
				more, err := s.Tick(ctx)
				require.False(t, more)
				if canceled || stage == 1 {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, context.Canceled)
					require.NoError(t, ctx.Err())
				}
				blockchain.AssertExpectations(t)
			})
		}
	}
}

func TestTickShutdownErrorClassification(t *testing.T) {
	const canceledState = "canceled"
	dbErr := errors.New("database unavailable")
	for _, state := range []string{"active", canceledState, "deadline exceeded"} {
		for _, test := range []struct {
			name             string
			err              error
			cancellationOnly bool
		}{
			{"cancellation", context.Canceled, true},
			{"wrapped cancellation", fmt.Errorf("query: %w", context.Canceled), true},
			{"joined cancellations", errors.Join(context.Canceled, fmt.Errorf("query: %w", context.Canceled)), true},
			{"wait joined with cancellation", errors.Join(txsender.ErrInconclusive, context.Canceled), true},
			{"database failure", dbErr, false},
			{"deadline", context.DeadlineExceeded, false},
			{"cancellation and deadline", errors.Join(context.Canceled, context.DeadlineExceeded), false},
			{"cancellation and database failure", errors.Join(context.Canceled, dbErr), false},
			{"wait, cancellation and database failure", errors.Join(txsender.ErrInconclusive, context.Canceled, dbErr), false},
			{"nested database failure", fmt.Errorf("read: %w", errors.Join(context.Canceled, dbErr)), false},
		} {
			t.Run(state+"/"+test.name, func(t *testing.T) {
				m, blockchain := newServiceMock()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				switch state {
				case canceledState:
					cancel()
				case "deadline exceeded":
					var deadlineCancel context.CancelFunc
					ctx, deadlineCancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
					defer deadlineCancel()
				}
				blockchain.On("getDefaultBlockNumber", mock.Anything).Return(big.NewInt(100), test.err).Once()

				reschedule, err := m.Tick(ctx)

				require.False(t, reschedule)
				if state == canceledState && test.cancellationOnly {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, test.err, "keep the complete operational error")
				}
				blockchain.AssertExpectations(t)
			})
		}
	}
}

func TestTickClaimFactRefusalDuringShutdown(t *testing.T) {
	for _, test := range []struct {
		name             string
		refusal          error
		cancelAfterWrite bool
		wantErr          bool
	}{
		{name: "operator disable", refusal: repository.ErrApplicationDisabled},
		{name: "operator disable and shutdown", refusal: repository.ErrApplicationDisabled, cancelAfterWrite: true},
		{name: "invalid coverage", refusal: repository.ErrNoUpdate, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, blockchain := newServiceMock()
			observer, repo, chain, app := observerFixture(t)
			s.claimObserver = observer
			app.ConsensusType = model.Consensus_Quorum
			app.LastInputCheckBlock = 29
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			blockchain.On("getDefaultBlockNumber", mock.Anything).Return(big.NewInt(30), nil).Once()
			chain.scan = func(context.Context, *model.Application, uint64, *claimRead) (*claimScan, error) {
				return observerBatch(29), nil
			}
			repo.storeFactHook = func(appID int64, _, through uint64, _ []repository.ClaimFact) error {
				require.Equal(t, app.ID, appID)
				require.EqualValues(t, 29, through)
				if !test.wantErr {
					app.Enabled = false
				}
				if test.cancelAfterWrite {
					cancel()
				}
				return test.refusal
			}
			chain.alertScan = func(uint64, *claimRead) (*claimScan, error) {
				cancel()
				return nil, context.Canceled
			}

			more, err := s.Tick(ctx)

			require.False(t, more)
			require.Empty(t, repo.factCoverage)
			if test.wantErr {
				require.EqualError(t, err, "update did not take effect\ncontext canceled")
			} else {
				require.NoError(t, err)
				require.NotContains(t, observer.apps, app.ID)
				if !test.cancelAfterWrite {
					require.NoError(t, ctx.Err(), "skip the stage alert scan for a disabled application")
				}
			}
			blockchain.AssertExpectations(t)
		})
	}
}

func TestClaimObserverKeepsUnhealthyApplicationsInEveryPageSource(t *testing.T) {
	s, blockchain := newServiceMock()
	observer, repo, chain, _ := observerFixture(t)
	s.claimObserver = observer
	repo.apps = nil
	for i, status := range []model.ApplicationStatus{
		model.ApplicationStatus_OK, model.ApplicationStatus_Failed, model.ApplicationStatus_Diverged, model.ApplicationStatus_Corrupted,
	} {
		app, _ := deliveryApplication(int64(i+1), model.Consensus_Quorum)
		app.Status = status
		repo.apps = append(repo.apps, app)
	}
	repo.listHook = func(filter repository.ApplicationFilter) error {
		require.Equal(t, []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum}, filter.ConsensusTypes)
		require.NotNil(t, filter.Enabled)
		return nil
	}
	for _, hook := range []*func(repository.ClaimCursor) (repository.ClaimPage, error){&repo.quorumHook, &repo.diagnosticsHook} {
		*hook = func(cursor repository.ClaimCursor) (repository.ClaimPage, error) {
			require.False(t, cursor.PublishableOnly, "observation accepts all health states")
			return repository.ClaimPage{}, nil
		}
	}
	chain.scan = func(context.Context, *model.Application, uint64, *claimRead) (*claimScan, error) {
		return observerBatch(100), nil
	}
	blockchain.On("getDefaultBlockNumber", mock.Anything).Return(big.NewInt(100), nil).Once()
	_, err := s.Tick(t.Context())
	require.NoError(t, err)
	require.Len(t, repo.factCoverage, 4)
	for _, app := range repo.apps {
		require.EqualValues(t, 100, repo.factCoverage[app.ID])
	}
}

// Exercise the receipt-to-database path that shutdown interrupted in the
// snapshot integration test. Also run it through Serve to check the ERROR log.
func TestTickStagingWriteShutdown(t *testing.T) {
	dbErr := errors.New("database unavailable")
	for _, tc := range []struct {
		name    string
		failure error
		atRead  bool
		wantErr error
	}{
		{"shutdown at next query", context.Canceled, true, nil},
		{"shutdown at tick end", fmt.Errorf("write: %w", context.Canceled), false, nil},
		{"shutdown after completed write", nil, false, nil},
		{"database failure before shutdown", dbErr, true, dbErr},
		{"mixed failure at tick end", errors.Join(context.Canceled, dbErr), false, dbErr},
		{"timeout before shutdown", context.DeadlineExceeded, true, context.DeadlineExceeded},
	} {
		for _, throughServe := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/serve=%t", tc.name, throughServe), func(t *testing.T) {
				s, blockchain := newServiceMock()
				observer, repo, chain, app := observerFixture(t)
				s.claimObserver = observer
				var logs bytes.Buffer
				s.Logger = slog.New(slog.NewTextHandler(&logs, nil))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				blockchain.On("getDefaultBlockNumber", mock.Anything).Return(big.NewInt(100), nil).Once()
				chain.scan = func(context.Context, *model.Application, uint64, *claimRead) (*claimScan, error) {
					if tc.atRead {
						cancel()
						return nil, tc.failure
					}
					return observerBatch(100, observerFact(39, 90, common.Hash{}, common.Hash{})), nil
				}
				repo.storeFactHook = func(int64, uint64, uint64, []repository.ClaimFact) error { cancel(); return tc.failure }
				if throughServe {
					require.ErrorIs(t, s.TickServiceTemplate.Serve(ctx), context.Canceled)
					if tc.wantErr == nil {
						require.NotContains(t, logs.String(), "level=ERROR")
					} else {
						require.Contains(t, logs.String(), tc.wantErr.Error())
					}
				} else {
					more, err := s.Tick(ctx)
					require.False(t, more)
					require.ErrorIs(t, err, tc.wantErr)
				}
				if tc.failure == nil {
					require.EqualValues(t, 100, repo.factCoverage[app.ID])
				} else {
					require.Zero(t, repo.factCoverage[app.ID])
				}
				blockchain.AssertExpectations(t)
			})
		}
	}
}

func TestTickPreservesEarlierErrorsOnShutdown(t *testing.T) {
	for _, source := range []string{"facts", "votes", "diagnostics"} {
		t.Run(source, func(t *testing.T) {
			s, blockchain := newServiceMock()
			observer, repo, chain, _ := observerFixture(t)
			s.claimObserver = observer
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			workErr := errors.New("claim work RPC failed")
			fail := func() error { cancel(); return errors.Join(workErr, context.Canceled) }
			blockchain.On("getDefaultBlockNumber", mock.Anything).Return(big.NewInt(100), nil).Once()
			chain.scan = func(context.Context, *model.Application, uint64, *claimRead) (*claimScan, error) {
				if source == "facts" {
					return nil, fail()
				}
				return nil, nil
			}
			switch source {
			case "votes":
				repo.quorumHook = func(repository.ClaimCursor) (repository.ClaimPage, error) { return repository.ClaimPage{}, fail() }
			case "diagnostics":
				repo.diagnosticsHook = func(repository.ClaimCursor) (repository.ClaimPage, error) { return repository.ClaimPage{}, fail() }
			}
			more, err := s.Tick(ctx)
			require.False(t, more)
			require.ErrorIs(t, err, workErr)
			require.ErrorIs(t, err, context.Canceled)
			blockchain.AssertExpectations(t)
		})
	}
}
