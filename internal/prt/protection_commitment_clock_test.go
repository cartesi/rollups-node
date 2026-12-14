// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"errors"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestJoinedRootProtectionClockUsesPinnedStandingWhenStoredViewLacksCoverage(t *testing.T) {
	const head, standingDeadline, storedDeadline uint64 = 100, 125, 120
	rpcErr := errors.New("pinned clock read failed")
	dbErr := errors.New("stored clock read failed")
	for _, test := range []struct {
		name                     string
		storedBlock              uint64
		storedPaused, pinnedRead bool
		wrongRoot                bool
		paused, unjoined         bool
		foreignState, eliminated bool
		dbErr, rpcErr            error
		deadline                 uint64
	}{
		{name: "fresh stored clock", storedBlock: head, deadline: storedDeadline},
		{name: "fresh stored clock paused", storedBlock: head, storedPaused: true},
		{name: "stored read failure", dbErr: dbErr},
		{name: "stale stored clock", storedBlock: head - 1, pinnedRead: true, deadline: standingDeadline},
		{name: "missing stored clock", pinnedRead: true, deadline: standingDeadline},
		{name: "pinned clock paused", storedBlock: head - 1, pinnedRead: true, paused: true},
		{name: "pinned read failure", storedBlock: head - 1, pinnedRead: true, rpcErr: rpcErr},
		{name: "pinned standing unjoined", pinnedRead: true, unjoined: true},
		{name: "pinned standing for another result", pinnedRead: true, foreignState: true},
		{name: "pinned standing eliminated", pinnedRead: true, eliminated: true},
		{name: "root different from sealed epoch", wrongRoot: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newObserverCheckpointFixture(t)
			epoch := checkpointEpoch(1, "0x100")
			epoch.ApplicationID = f.app.ID
			epoch.SubmittedAtBlock = new(uint64(90))
			root := *epoch.TournamentAddress
			if test.wrongRoot {
				root = common.HexToAddress("0x999")
			}
			var stored *model.Commitment
			if test.storedBlock != 0 {
				stored = &model.Commitment{Snapshot: model.CommitmentSnapshot{
					AsOfBlock: test.storedBlock, ClockRunning: !test.storedPaused, ClockDeadline: storedDeadline,
				}}
			}
			ctx := t.Context()
			f.repo.On("GetCommitment", ctx, f.app.IApplicationAddress.Hex(), epoch.Index, root.Hex(), epoch.Commitment.Hex()).
				Return(stored, test.dbErr).Once()
			facts := observerFacts(head)
			adapter := &tournamentAdapterMock{}
			if test.pinnedRead {
				standing := CommitmentStanding{
					Joined: !test.unjoined, FinalState: *epoch.MachineHash, Claimer: common.Address{1},
					ClockRunning: !test.paused, ClockDeadline: standingDeadline,
				}
				if test.foreignState {
					standing.FinalState = common.Hash{2}
				}
				if test.eliminated {
					standing.Claimer = common.Address{}
				}
				f.factory.On("CreateTournamentAdapter", root).Return(adapter, nil).Once()
				adapter.On("CommitmentStanding", protectionOpts(facts), [32]byte(*epoch.Commitment)).
					Return(standing, test.rpcErr).Once()
			}

			clock := f.s.readProtectionClock(ctx, f.app, protectionTarget{epoch: epoch, index: epoch.Index, root: root}, facts)
			require.Equal(t, epoch.Commitment, clock.Commitment)
			if test.deadline != 0 {
				require.Equal(t, new(test.deadline), clock.ClosingBlock)
				require.NoError(t, clock.Err)
			} else {
				require.Nil(t, clock.ClosingBlock)
				require.Error(t, clock.Err)
			}
			if test.pinnedRead {
				require.Contains(t, clock.Source, "pinned commitment standing at block 100")
			}
			adapter.AssertNotCalled(t, "Descriptor", mock.Anything)
			adapter.AssertExpectations(t)
		})
	}
}
