// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestLateRootJoinRechecksPolicyAfterProvisionalJoin(t *testing.T) {
	for _, tc := range []struct {
		name   string
		joined bool
	}{
		{"join absent in policy", false},
		{"join present in policy", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newLateRootJoinFixture(t)
				f.observePreviousSeal(996, 1_060)
				f.check(1_028, 1_092, false)
				f.check(1_028, 1_095, true)
				require.Empty(t, f.warnings())

				// The expired provisional observation does not answer the
				// standing query at the finalized block beyond F + G.
				time.Sleep(lateRootJoinWarningInterval)
				f.expectCompletionState()
				f.expectStandingAtLatest(1_120, tc.joined)
				f.observe(1_120, 1_119) // Rejected as older than policy.
				if tc.joined {
					require.Empty(t, f.warnings())
					return
				}
				records := f.warnings()
				require.Len(t, records, 1)
				require.Equal(t, float64(1_120), records[0][observationBlockField])
				require.Contains(t, records[0], "latest_block_error")
				require.NotContains(t, records[0], lateJoinLatestBlockField)
			})
		})
	}
}

func TestLateRootJoinSeparatesMissingTimingFromDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLateRootJoinFixture(t)
		f.observePreviousSeal(996, 1_060)
		f.check(1_028, 1_092, false)
		for _, elapsed := range []time.Duration{0, publicationWarningInterval} {
			time.Sleep(elapsed)
			f.expectCompletionState()
			f.observe(1_028, 1_027)
		}
		require.Empty(t, f.warnings(), "a missing header cannot prove a late join")
		records := prtIORRecords(t, &f.logs, "prt_root_join_timing_unknown")
		require.Len(t, records, 1)
		require.Subset(t, records[0], map[string]any{
			slog.LevelKey:                 slog.LevelWarn.String(),
			observationBlockField:         float64(1_028),
			observationPolicyField:        model.DefaultBlock_Finalized.String(),
			"first_observed_latest_block": float64(1_092),
		})
		require.Contains(t, records[0], "latest_block_error")
		require.NotContains(t, records[0], lateJoinLatestBlockField)
	})
}

func TestSealBacklogResumesTimingAfterUnavailableLatest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		latest uint64
		closed bool
	}{
		{"proved overdue", 1_118, false},
		{"proved closed", lateJoinClose, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newLateRootJoinFixture(t)
				facts := lateJoinBlock(1_028)
				root := *f.epoch.TournamentAddress
				f.service.rootSeals = map[int64]rootSeal{f.app.ID: {root: root, firstLatest: new(uint64(1_092))}}
				target := protectionTarget{root: root, index: f.epoch.Index}
				clock := prtprotection.Clock{Root: root, EpochIndex: target.index, ClosingBlock: new(lateJoinClose)}
				report := func() {
					ctx := f.service.withObservationLatest(t.Context(), f.app.ID, facts)
					f.service.reportSealBacklog(ctx, f.app, target, clock, facts, f.service.rootSeals[f.app.ID],
						new(lateJoinBudget), &f.epoch.LastBlock, nil)
				}

				f.latest = facts.Number - 1
				report()
				time.Sleep(publicationWarningInterval)
				report()
				require.Contains(t, f.logs.String(), "latest_block_error")
				f.logs.Reset()

				time.Sleep(time.Second)
				report()
				require.Empty(t, f.logs.String(), "the same fault remains rate-limited")

				f.latest = tc.latest
				report()
				require.Contains(t, f.logs.String(), `"level":"WARN"`)
				require.NotContains(t, f.logs.String(), "latest_block_error")
				if tc.closed {
					require.Contains(t, f.logs.String(), `"join_window_closed":true`)
				}
			})
		})
	}
}

func TestSealTimingUsesPolicyWhenSamplePrecedesIt(t *testing.T) {
	head := lateJoinBlock(lateJoinClose - 1)
	seal := rootSeal{firstLatest: new(lateJoinStart)}
	require.Equal(t, sealWindowClosed,
		sealWarningAt(seal, lateJoinStart, lateJoinBudget, lateJoinClose, lateJoinClose, sealLatestSample{head: &head}))
	require.Equal(t, sealWithinGrace,
		sealWarningAt(rootSeal{}, lateJoinStart, lateJoinBudget, lateJoinClose, lateJoinStart-1, sealLatestSample{}))
}

func TestLateRootJoinLogsTheCommitmentCheckedAtLatest(t *testing.T) {
	f := newLateRootJoinFixture(t)
	const policy, latest = uint64(1_028), uint64(1_092)
	fresh := *f.epoch
	fresh.Commitment = new(common.HexToHash("0xcafe"))
	f.repo.On("GetEpochCompletionState", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.Index).
		Return(&repository.EpochCompletionState{Application: f.app, Epoch: &fresh}, nil).Once()
	f.root.On("CommitmentStanding", protectionOpts(lateJoinBlock(latest)), [32]byte(*fresh.Commitment)).
		Return(CommitmentStanding{}, nil).Once()
	f.observe(policy, latest)
	records := f.warnings()
	require.Len(t, records, 1)
	require.Equal(t, fresh.Commitment.Hex(), records[0][rootJoinCommitmentField])
}
