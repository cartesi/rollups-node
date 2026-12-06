// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestOrdinaryRootJoinWarnsOnlyOnItsOwnReadLimit(t *testing.T) {
	for _, tc := range []struct {
		name         string
		parentLimits bool
		postSign     bool
		transportErr bool
		plainWait    bool
		wantWarning  bool
		unknownClock bool
	}{
		{name: "known close", wantWarning: true},
		{name: "cut before descriptor", wantWarning: true, unknownClock: true},
		{name: "parent cancellation", parentLimits: true},
		{name: "post sign inventory", postSign: true},
		{name: "provider error", transportErr: true},
		// The read returns a plain wait at the cutoff. The reply does not show that the limit stopped the read.
		{name: "plain wait at the cutoff", plainWait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newDeliveryFixture(t)
				f.epoch.LastBlock = 100
				f.d.pollInterval = time.Hour
				f.d.disputeReadTimeout = time.Second
				var logs bytes.Buffer
				f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
				view := resultTestSnapshot(f.epoch, false)
				view.stage.IsFinished = false
				f.snapshot(view)

				adapter := &tournamentAdapterMock{}
				adapter.On("CommitmentStanding", mock.Anything, [32]byte(*f.epoch.Commitment)).
					Return(CommitmentStanding{}, nil)
				descriptor := TournamentDescriptor{
					Height: repotest.CanonicalPRTRootHeight, Log2Stride: repotest.CanonicalPRTRootLog2Step,
					StartInstant: f.epoch.LastBlock, Allowance: 50, Kind: model.TournamentKindNonLeaf, BaseCycle: new(big.Int),
				}
				waitForCancellation := func(args mock.Arguments) {
					<-args.Get(0).(*bind.CallOpts).Context.Done()
				}
				descriptorRead := adapter.On("Descriptor", mock.Anything)
				rpcErr := errors.New("provider transport failed")
				if tc.unknownClock {
					descriptorRead.Run(waitForCancellation).Return(TournamentDescriptor{}, context.Canceled)
				} else {
					descriptorRead.Return(descriptor, nil)
					adapter.On("Standing", mock.Anything).Return(TournamentStanding{AcceptsJoins: true}, nil)
					bondRead := adapter.On("BondValue", mock.Anything)
					switch {
					case tc.transportErr:
						bondRead.Return((*big.Int)(nil), rpcErr)
					case tc.plainWait:
						bondRead.Run(waitForCancellation).Return((*big.Int)(nil), txsender.ErrInconclusive)
					default:
						bondRead.Run(waitForCancellation).Return((*big.Int)(nil), context.Canceled)
					}
				}
				f.factory.On("CreateTournamentAdapter", *f.epoch.TournamentAddress).Return(adapter, nil)
				facts := f.chainRef(100)
				parentBudget := 5 * time.Second
				if tc.parentLimits {
					parentBudget = 100 * time.Millisecond
				}
				for range 2 {
					started := time.Now()
					ctx, cancel := context.WithTimeout(t.Context(), parentBudget)
					if tc.postSign {
						ctx = context.WithValue(ctx, sentryInventoryKey{}, newSentryInventory(f.block, facts, true))
					}
					plan := f.d.planOrdinaryApplication(ctx, f.app, joinTournament, f.block, facts)
					cancel()
					require.Nil(t, plan.call)
					require.Equal(t, !tc.parentLimits && !tc.transportErr, plan.cutoff)
					if !tc.parentLimits && !tc.transportErr {
						require.Equal(t, time.Second, time.Since(started), "the read limit is independent of the polling interval")
					}
				}
				const warn = "PRT root join read timed out"
				if tc.wantWarning {
					require.Equal(t, 1, strings.Count(logs.String(), warn))
					if tc.unknownClock {
						require.Contains(t, logs.String(), "join_close_block=<nil>")
					} else {
						require.Contains(t, logs.String(), "join_close_block=150")
					}
					require.Contains(t, logs.String(), "epoch_index=3")
					require.Contains(t, logs.String(), "elapsed=1s")
				} else {
					require.NotContains(t, logs.String(), warn)
				}
				adapter.AssertExpectations(t)
			})
		})
	}
}

func TestOrdinaryRootJoinDoesNotWarnWhenTheCommitmentIsAlreadyJoined(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newDeliveryFixture(t)
		f.epoch.LastBlock = 100
		f.d.disputeReadTimeout = time.Second
		var logs bytes.Buffer
		f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		view := resultTestSnapshot(f.epoch, false)
		view.stage.IsFinished = false
		f.snapshot(view)
		adapter := &tournamentAdapterMock{}
		adapter.On("CommitmentStanding", mock.Anything, [32]byte(*f.epoch.Commitment)).Run(func(args mock.Arguments) {
			<-args.Get(0).(*bind.CallOpts).Context.Done()
		}).Return(CommitmentStanding{Joined: true, FinalState: *f.epoch.MachineHash}, nil).Once()
		f.factory.On("CreateTournamentAdapter", *f.epoch.TournamentAddress).Return(adapter, nil)
		plan := f.d.planOrdinaryApplication(t.Context(), f.app, joinTournament, f.block, f.chainRef(100))
		require.True(t, plan.cutoff)
		require.NoError(t, plan.err)
		require.Nil(t, plan.call)
		require.NotContains(t, logs.String(), "PRT root join read timed out")
		adapter.AssertExpectations(t)
	})
}

func TestPRTRejectsInvalidReadTimeoutInBothModes(t *testing.T) {
	for _, submission := range []bool{false, true} {
		for _, limit := range []time.Duration{0, -time.Second} {
			cfg := prtStartupConfig(submission)
			cfg.PrtDisputeReadTimeout = limit
			svc, err := Create(t.Context(), &CreateInfo{Config: cfg, Repository: &prtBlockPolicyCreateRepository{}})
			require.ErrorContains(t, err, config.PRT_DISPUTE_READ_TIMEOUT)
			require.Nil(t, svc)
		}
	}
}
