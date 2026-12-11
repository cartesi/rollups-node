// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestSealWarningTiming(t *testing.T) {
	const start, budget, anchor, closeBlock = uint64(1000), uint64(25), uint64(1092), uint64(3000)
	anchored := rootSeal{firstLatest: new(anchor)}
	awaiting := rootSeal{awaitingAnchor: true}
	rpcErr := errors.New("latest unavailable")
	read := func(height uint64) sealLatestSample {
		block := lateJoinBlock(height)
		return sealLatestSample{head: &block}
	}
	transient := sealLatestSample{err: rpcErr}
	persistent := sealLatestSample{err: rpcErr, persistent: true}
	for _, test := range []struct {
		name   string
		seal   rootSeal
		policy uint64
		latest sealLatestSample
		want   sealWarning
	}{
		{"D08 policy closes while anchor capture waits", awaiting, closeBlock, persistent, sealWindowClosed},
		{"D09 latest closes regardless of the remaining budget", rootSeal{firstLatest: new(closeBlock)}, closeBlock - 1,
			read(closeBlock), sealWindowClosed},
		{"D10 transient error still allows proved delay", anchored, anchor + budget + 1, transient, sealOverdue},
		{"D10 persistent error still allows proved delay", anchored, anchor + budget + 1, persistent, sealOverdue},
		{"D10 restart delay from policy", rootSeal{}, start + budget + 1, transient, sealOverdue},
		{"D11 transient error when policy precedes anchor", anchored, anchor - 1, transient, sealWithinGrace},
		{"D11 transient error at anchor", anchored, anchor, transient, sealWithinGrace},
		{"D11 transient error at budget boundary", anchored, anchor + budget, transient, sealWithinGrace},
		{"D11 new seal awaiting anchor", awaiting, anchor + budget + 1, transient, sealWithinGrace},
		{"D12 persistent error when policy precedes anchor", anchored, anchor - 1, persistent, sealLatestUnavailable},
		{"D12 persistent error with policy within grace", anchored, anchor + budget, persistent, sealLatestUnavailable},
		{"D12 persistent error capturing anchor", awaiting, anchor + budget + 1, persistent, sealLatestUnavailable},
		{"D13 latest precedes anchor", anchored, start + budget + 1, read(anchor - 1), sealWithinGrace},
		{"D13 latest meets anchor", anchored, start + budget + 1, read(anchor), sealWithinGrace},
		{"D13 within G at the boundary", anchored, start + budget + 1, read(anchor + budget), sealWithinGrace},
		{"D14 first block after grace", anchored, start + budget + 1, read(anchor + budget + 1), sealOverdue},
		{"D14 last open block", anchored, start + budget + 1, read(closeBlock - 1), sealOverdue},
		{"D15 restart on seal", rootSeal{}, start, sealLatestSample{}, sealWithinGrace},
		{"D15 restart at G", rootSeal{}, start + budget, sealLatestSample{}, sealWithinGrace},
		{"D16 restart uses policy age", rootSeal{}, start + budget + 1, read(anchor), sealOverdue},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, sealWarningAt(test.seal, start, budget, closeBlock, test.policy, test.latest))
		})
	}
}

func TestSealBacklogLevel(t *testing.T) {
	failure := errors.New("evidence unavailable")
	for _, test := range []struct {
		name                       string
		pending                    uint64
		warning                    sealWarning
		queueErr, clockErr, budget error
		level                      slog.Level
	}{
		{"D03 invalid input queue", 0, sealWithinGrace, failure, nil, nil, slog.LevelWarn},
		{"D04 missing descriptor", 0, sealWithinGrace, nil, failure, nil, slog.LevelWarn},
		{"D05 missing profile", 1, sealWithinGrace, nil, nil, failure, slog.LevelWarn},
		{"D06 empty queue during grace", 0, sealWithinGrace, nil, nil, nil, slog.LevelDebug},
		{"D06 pending inputs during grace", 1, sealWithinGrace, nil, nil, nil, slog.LevelInfo},
		{"D08 closed window", 0, sealWindowClosed, nil, nil, nil, slog.LevelWarn},
		{"D12 unavailable latest", 0, sealLatestUnavailable, nil, nil, nil, slog.LevelWarn},
		{"D14 delayed backlog", 0, sealOverdue, nil, nil, nil, slog.LevelWarn},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.level, sealBacklogLevel(test.pending, test.warning, test.queueErr, test.clockErr, test.budget))
		})
	}
}

func TestSealLatestFailurePersistsAndClears(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLateRootJoinFixture(t)
		facts := lateJoinBlock(1028)
		root := *f.epoch.TournamentAddress
		f.service.rootSeals = map[int64]rootSeal{f.app.ID: {root: root, firstLatest: new(uint64(1092))}}
		f.epoch.Status, f.epoch.Commitment = model.EpochStatus_InputsProcessed, nil
		target := protectionTarget{epoch: f.epoch, root: root, index: f.epoch.Index}
		clock := prtprotection.Clock{Root: root, EpochIndex: f.epoch.Index, ClosingBlock: new(lateJoinClose)}
		report := func() {
			f.expectCompletionState()
			ctx := f.service.withObservationLatest(t.Context(), f.app.ID, facts)
			f.service.reportSealBacklog(ctx, f.app, target, clock, facts, f.service.rootSeals[f.app.ID],
				new(lateJoinBudget), &f.epoch.LastBlock, nil)
			f.service.warnLateRootJoin(ctx, f.app, f.epoch, lateJoinClose, facts, f.deployment)
		}

		f.latest = facts.Number - 1
		report()
		require.NotContains(t, f.logs.String(), "latest_block_error")
		time.Sleep(publicationWarningInterval)
		report()
		require.Contains(t, f.logs.String(), "latest_block_error")
		require.Empty(t, f.warnings())
		unknown := prtIORRecords(t, &f.logs, rootJoinTimingUnknownCondition)
		require.Len(t, unknown, 1)
		require.Contains(t, unknown[0][slog.MessageKey], "could not determine root join timing")
		f.root.AssertNotCalled(t, "CommitmentStanding", mock.Anything, mock.Anything)

		f.latest = 1093
		resolved := f.service.readSealLatest(t.Context(), f.app.ID, root, facts)
		require.NoError(t, resolved.err)
		require.True(t, f.service.rootSeals[f.app.ID].latestFailure.IsZero())
		f.latest = facts.Number - 1
		time.Sleep(publicationWarningInterval)
		require.False(t, f.service.readSealLatest(t.Context(), f.app.ID, root, facts).persistent)
	})
}

func TestSealLatestSampleIsScopedToApplication(t *testing.T) {
	client := &ethClientMock{}
	failure := errors.New("transient latest failure")
	client.On("HeaderByNumber", mock.Anything, (*big.Int)(nil)).Return((*types.Header)(nil), failure).Once()
	client.On("HeaderByNumber", mock.Anything, (*big.Int)(nil)).Return(lateJoinHeader(1092), nil).Once()
	s := &Service{client: client, defaultBlock: model.DefaultBlock_Finalized}
	facts := lateJoinBlock(1028)
	first := s.withObservationLatest(t.Context(), 1, facts)
	_, err := s.latestBlock(first, facts)
	require.ErrorIs(t, err, failure)
	_, err = s.latestBlock(s.withObservationLatest(first, 1, facts), facts)
	require.ErrorIs(t, err, failure)
	second := s.withObservationLatest(first, 2, facts)
	latest, err := s.latestBlock(second, facts)
	require.NoError(t, err)
	require.Equal(t, uint64(1092), latest.Number)
	client.AssertExpectations(t)
}

func TestSealLatestShutdownDoesNotStartFailure(t *testing.T) {
	f := newLateRootJoinFixture(t)
	root := *f.epoch.TournamentAddress
	f.service.rootSeals = map[int64]rootSeal{f.app.ID: {root: root}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	client := &ethClientMock{}
	client.On("HeaderByNumber", mock.Anything, (*big.Int)(nil)).Return((*types.Header)(nil), context.Canceled).Once()
	f.service.client = client
	latest := f.service.readSealLatest(ctx, f.app.ID, root, lateJoinBlock(1028))
	require.ErrorIs(t, latest.err, context.Canceled)
	require.False(t, latest.persistent)
	require.True(t, f.service.rootSeals[f.app.ID].latestFailure.IsZero())
	client.AssertExpectations(t)
}

func TestSealBacklogShowsClosedLatestWindow(t *testing.T) {
	f := newLateRootJoinFixture(t)
	f.epoch.Status, f.epoch.Commitment = model.EpochStatus_InputsProcessed, nil
	root := *f.epoch.TournamentAddress
	clock := prtprotection.Clock{Root: root, EpochIndex: f.epoch.Index, ClosingBlock: new(lateJoinClose)}
	target := protectionTarget{epoch: f.epoch, root: root, index: f.epoch.Index}
	f.latest = lateJoinClose
	seal := rootSeal{root: root, firstLatest: new(lateJoinClose - 10)}
	f.service.reportSealBacklog(t.Context(), f.app, target, clock, lateJoinBlock(lateJoinClose-1),
		seal, new(lateJoinBudget), &f.epoch.LastBlock, nil)
	require.Contains(t, f.logs.String(), `"level":"WARN"`)
	require.Contains(t, f.logs.String(), `"join_window_closed":true`)
	require.Contains(t, f.logs.String(), `"latest_block":3000`)
}

func TestLateRootJoinRetriesStandingReadBeforeWarning(t *testing.T) {
	f := newLateRootJoinFixture(t)
	const policy, latest = uint64(1030), uint64(1092)
	f.expectCompletionState()
	f.root.On("CommitmentStanding", protectionOpts(lateJoinBlock(latest)), [32]byte(*f.epoch.Commitment)).
		Return(CommitmentStanding{}, errors.New("standing timeout")).Once()
	f.observe(policy, latest)
	require.Empty(t, f.warnings())
	require.Contains(t, f.logs.String(), "standing timeout")
	f.check(policy, latest, false)
	require.Len(t, f.warnings(), 1)
}

func TestSealBacklogReportsUnavailableProfile(t *testing.T) {
	f := newLateRootJoinFixture(t)
	facts := lateJoinBlock(lateJoinStart)
	expectBacklogProtectionReads(f, facts, nil)
	f.deployment.Evidence.Candidate = deploymentNone
	_, _, err := f.service.observeProtection(t.Context(), f.app, nil, f.consensus, facts, f.deployment, nil, nil)
	require.NoError(t, err)
	require.Contains(t, f.logs.String(), `"level":"WARN"`)
	require.Contains(t, f.logs.String(), `"profile_error":"checked root response budget is unavailable"`)
}
