// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestSealBacklogUsesFirstLatestAndPreservesWarningCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLateRootJoinFixture(t)
		f.app.ExecutionParameters.AdvanceMaxDeadline = 2 * time.Second
		f.app.ProcessedInputs = 1
		f.epoch.Status = model.EpochStatus_Closed
		f.epoch.Commitment = nil
		root := *f.epoch.TournamentAddress
		clock := prtprotection.Clock{Root: root, EpochIndex: f.epoch.Index, ClosingBlock: new(lateJoinClose)}
		target := protectionTarget{epoch: f.epoch, root: root, index: f.epoch.Index, lower: 1, upper: 4}
		f.service.rootSeals = map[int64]rootSeal{f.app.ID: {root: root, firstLatest: new(uint64(1_092))}}
		report := func(latest uint64) {
			f.latest = latest
			f.service.reportSealBacklog(t.Context(), f.app, target, clock, lateJoinBlock(1_028),
				f.service.rootSeals[f.app.ID], new(lateJoinBudget), &f.epoch.LastBlock, nil)
		}

		report(1_092)
		require.Contains(t, f.logs.String(), `"level":"INFO"`)
		require.Contains(t, f.logs.String(), `"pending_execution_inputs":3`)
		require.Contains(t, f.logs.String(), `"execution_budget_ns":"6000000000"`)
		require.Contains(t, f.logs.String(), `"join_close_block":3000`)
		f.logs.Reset()

		f.epoch.Status = model.EpochStatus_InputsProcessed
		time.Sleep(publicationWarningInterval)
		report(1_117)
		require.Empty(t, f.logs.String(), "the status change and timer do not repeat the grace INFO")
		report(1_118)
		require.Contains(t, f.logs.String(), `"level":"WARN"`)
		require.Contains(t, f.logs.String(), sealBacklogMessage)
		f.logs.Reset()

		report(1_119)
		require.Empty(t, f.logs.String(), "the warning keeps its existing rate limit")
		time.Sleep(publicationWarningInterval)
		report(1_120)
		require.Contains(t, f.logs.String(), `"level":"WARN"`)
	})
}

func TestSealBacklogWithNoInputsUsesDebugUntilPolicyPassesGrace(t *testing.T) {
	f := newLateRootJoinFixture(t)
	f.app.ProcessedInputs = 4
	f.epoch.Status = model.EpochStatus_InputsProcessed
	f.epoch.Commitment = nil
	root := *f.epoch.TournamentAddress
	clock := prtprotection.Clock{Root: root, EpochIndex: f.epoch.Index, ClosingBlock: new(lateJoinClose)}
	target := protectionTarget{epoch: f.epoch, root: root, index: f.epoch.Index, lower: 1, upper: 4}

	f.service.reportSealBacklog(t.Context(), f.app, target, clock, lateJoinBlock(1_025), rootSeal{root: root},
		new(lateJoinBudget), &target.epoch.LastBlock, nil)
	require.Contains(t, f.logs.String(), `"level":"DEBUG"`)
	require.Contains(t, f.logs.String(), `"pending_execution_inputs":0`)
	require.NotContains(t, f.logs.String(), `"level":"WARN"`)
	f.logs.Reset()

	f.service.reportSealBacklog(t.Context(), f.app, target, clock, lateJoinBlock(1_026), rootSeal{root: root},
		new(lateJoinBudget), &target.epoch.LastBlock, nil)
	require.Contains(t, f.logs.String(), `"level":"WARN"`)
	require.Contains(t, f.logs.String(), sealBacklogMessage)
	f.client.AssertNotCalled(t, "HeaderByNumber", mock.Anything, mock.Anything)
}

func TestSealBacklogUsesFixedStateQueueOnlyAtStopEpoch(t *testing.T) {
	f := newLateRootJoinFixture(t)
	f.app.Status = model.ApplicationStatus_GuestException
	f.app.MachineStop = prtTestProblem(f.app.Status, f.epoch.Index)
	f.epoch.Status = model.EpochStatus_InputsProcessed
	f.epoch.Commitment = nil
	root := *f.epoch.TournamentAddress
	clock := prtprotection.Clock{Root: root, EpochIndex: f.epoch.Index, ClosingBlock: new(lateJoinClose)}
	target := protectionTarget{epoch: f.epoch, root: root, index: f.epoch.Index, lower: 1, upper: 4}

	f.service.reportSealBacklog(t.Context(), f.app, target, clock, lateJoinBlock(1_026), rootSeal{root: root},
		new(lateJoinBudget), &target.epoch.LastBlock, nil)
	require.Contains(t, f.logs.String(), stopBacklogMessage)
	require.Contains(t, f.logs.String(), `"pending_fixed_state_inputs":3`)

	f.logs.Reset()
	f.epoch.Index++
	f.epoch.MachineStopped = true
	clock.EpochIndex++
	target.index++
	f.service.reportSealBacklog(t.Context(), f.app, target, clock, lateJoinBlock(1_026), rootSeal{root: root},
		new(lateJoinBudget), &target.epoch.LastBlock, nil)
	require.Empty(t, f.logs.String(), "a later epoch has no join backlog")
}

func TestLateRootJoinReportsClosureInLatestView(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLateRootJoinFixture(t)
		const lag = uint64(75)
		f.check(lateJoinClose-lag-5, lateJoinClose-5, false)
		require.Len(t, f.warnings(), 1)
		require.Contains(t, f.warnings()[0][slog.MessageKey], "This warning is not final")
		// The prior warning is still rate-limited when latest reaches the close.
		time.Sleep(time.Minute)
		f.check(lateJoinClose-lag, lateJoinClose, false)
		records := f.warnings()
		require.Len(t, records, 2)
		closed := records[1]
		require.Subset(t, closed, map[string]any{
			slog.LevelKey: slog.LevelWarn.String(), "clock_rest": float64(0), lateJoinLatestBlockField: float64(lateJoinClose),
		})
		require.Contains(t, closed[slog.MessageKey], "join window closed in the latest view")
		require.NotContains(t, closed[slog.MessageKey], "This warning is not final")
		f.observe(lateJoinClose-lag+1, lateJoinClose+1)
		require.Len(t, f.warnings(), 2, "the closed warning is also rate-limited")
	})
}

func TestSealBacklogWarnsFromPolicyWhenLatestIsUnavailable(t *testing.T) {
	f := newLateRootJoinFixture(t)
	f.epoch.Status, f.epoch.Commitment = model.EpochStatus_InputsProcessed, nil
	const policy = lateJoinStart + lateJoinBudget + 8
	root := *f.epoch.TournamentAddress
	clock := prtprotection.Clock{Root: root, EpochIndex: f.epoch.Index, ClosingBlock: new(lateJoinClose)}
	target := protectionTarget{epoch: f.epoch, root: root, index: f.epoch.Index}
	// The provider returned a head behind the policy. That cannot prove grace.
	f.latest = policy - 1
	seal := rootSeal{root: root, firstLatest: new(policy - lateJoinBudget - 1)}
	f.service.reportSealBacklog(t.Context(), f.app, target, clock, lateJoinBlock(policy), seal,
		new(lateJoinBudget), &target.epoch.LastBlock, nil)
	require.Contains(t, f.logs.String(), `"level":"WARN"`)
	require.Contains(t, f.logs.String(), sealBacklogMessage)
}

func TestLateRootJoinFallsBackToPolicyStanding(t *testing.T) {
	f := newLateRootJoinFixture(t)
	const policy = lateJoinStart + lateJoinBudget + 8
	f.expectCompletionState()
	f.expectStandingAtLatest(policy, false)
	f.observe(policy, policy-1)
	records := f.warnings()
	require.Len(t, records, 1)
	require.Equal(t, slog.LevelWarn.String(), records[0][slog.LevelKey])
	require.Equal(t, float64(policy), records[0][observationBlockField])
	require.NotContains(t, records[0], lateJoinLatestBlockField)
	require.Contains(t, records[0], "latest_block_error")
	require.Contains(t, records[0][slog.MessageKey], "policy view")
}

func expectBacklogProtectionReads(f *lateRootJoinFixture, facts txsender.BlockRef, descriptorErr error) {
	f.t.Helper()
	f.deployment.Admission = &repository.DeploymentAssessment{}
	f.consensus.On("GetCurrentSealedEpoch", protectionOpts(facts)).Return(f.sealed, nil).Once()
	f.repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), f.sealed.Tournament.Hex()).
		Return((*model.Tournament)(nil), nil).Once()
	f.root.On("Descriptor", protectionOpts(facts)).Return(TournamentDescriptor{
		StartInstant: lateJoinStart, Allowance: lateJoinAllowance,
	}, descriptorErr).Once()
}

func TestReaderKeepsSealAnchorAcrossFinalityJump(t *testing.T) {
	f := newLateRootJoinFixture(t)
	f.service.submissionEnabled = false
	f.epoch.Status, f.epoch.Commitment = model.EpochStatus_InputsProcessed, nil
	f.observePreviousSeal(996, 1_060)
	facts := lateJoinBlock(1_028)
	f.latest = 1_092
	expectBacklogProtectionReads(f, facts, nil)
	epochs := []*model.Epoch{f.epoch}
	clocks, sealed, err := f.service.observeProtection(f.t.Context(), f.app, epochs, f.consensus, facts, f.deployment, nil, nil)
	require.NoError(t, err)
	f.service.reportRootJoinClosures(f.t.Context(), f.app, epochs, clocks, f.consensus, facts, sealed, f.deployment)
	require.NotContains(t, f.logs.String(), `"level":"WARN"`)
	seal := f.service.rootSeals[f.app.ID]
	require.Equal(t, *f.epoch.TournamentAddress, seal.root)
	require.Equal(t, new(f.latest), seal.firstLatest)
}

func TestUnavailableSealWithDescriptorErrorKeepsWarning(t *testing.T) {
	f := newLateRootJoinFixture(t)
	facts := lateJoinBlock(lateJoinClose + 100)
	expectBacklogProtectionReads(f, facts, errors.New("descriptor unavailable"))
	_, _, err := f.service.observeProtection(t.Context(), f.app, nil, f.consensus, facts, f.deployment, nil, nil)
	require.NoError(t, err)
	require.Contains(t, f.logs.String(), `"level":"WARN"`)
	require.Contains(t, f.logs.String(), `"epoch_status":"unavailable"`)
	require.Contains(t, f.logs.String(), `"clock_error":"descriptor unavailable"`)
}

func TestBacklogErrorWarnsDuringGraceAndReadinessClearsInfo(t *testing.T) {
	f := newLateRootJoinFixture(t)
	ready := *f.epoch
	f.epoch.Status, f.epoch.Commitment = model.EpochStatus_InputsProcessed, nil
	root := *f.epoch.TournamentAddress
	clock := prtprotection.Clock{Root: root, EpochIndex: f.epoch.Index, ClosingBlock: new(lateJoinClose)}
	seal := rootSeal{root: root}
	facts := lateJoinBlock(lateJoinStart + 1)
	report := func(target protectionTarget) {
		f.service.reportSealBacklog(t.Context(), f.app, target, clock, facts, seal, new(lateJoinBudget), &target.epoch.LastBlock, nil)
	}
	report(protectionTarget{epoch: f.epoch, root: root, index: f.epoch.Index, lower: 2, upper: 1})
	require.Contains(t, f.logs.String(), `"level":"WARN"`)
	require.Contains(t, f.logs.String(), "backlog_error")
	f.logs.Reset()

	// A real queue can first get its one grace notice, then finish locally.
	target := protectionTarget{epoch: f.epoch, root: root, index: f.epoch.Index, lower: 1, upper: 2}
	report(target)
	require.Contains(t, f.logs.String(), `"level":"INFO"`)
	target.epoch = &ready
	require.True(t, protectionLocallyReady(target.epoch))
	report(target)
	require.NotContains(t, f.service.protectionNotices[f.app.ID], protectionNoticeKey{root: root, kind: protectionBacklogInfo})
}

func TestSealDiagnosticsShareOneLatestHeaderPerPass(t *testing.T) {
	f := newLateRootJoinFixture(t)
	f.epoch.Status, f.epoch.Commitment = model.EpochStatus_InputsProcessed, nil
	f.observePreviousSeal(996, 1_060)
	facts := lateJoinBlock(1_028)
	f.latest = 1_092
	expectBacklogProtectionReads(f, facts, nil)
	epochs := []*model.Epoch{f.epoch}
	ctx := f.service.withObservationLatest(t.Context(), f.app.ID, facts)
	clocks, sealed, err := f.service.observeProtection(ctx, f.app, epochs, f.consensus, facts, f.deployment, nil, nil)
	require.NoError(t, err)
	f.expectCompletionState()
	f.service.reportRootJoinClosures(ctx, f.app, epochs, clocks, f.consensus, facts, sealed, f.deployment)
	require.Empty(t, f.warnings())
	f.client.AssertNumberOfCalls(t, "HeaderByNumber", 1)
}

func TestBacklogWarningSkipsLatestAfterPolicyProvesDelay(t *testing.T) {
	f := newLateRootJoinFixture(t)
	f.epoch.Status, f.epoch.Commitment = model.EpochStatus_InputsProcessed, nil
	root := *f.epoch.TournamentAddress
	clock := prtprotection.Clock{Root: root, EpochIndex: f.epoch.Index, ClosingBlock: new(lateJoinClose)}
	target := protectionTarget{epoch: f.epoch, root: root, index: f.epoch.Index}
	seal := rootSeal{root: root, firstLatest: new(uint64(1_030))}
	for _, policy := range []uint64{1_056, 1_057} {
		f.latest = policy + 1
		f.service.reportSealBacklog(t.Context(), f.app, target, clock, lateJoinBlock(policy), seal,
			new(lateJoinBudget), &f.epoch.LastBlock, nil)
	}
	require.Contains(t, f.logs.String(), `"level":"WARN"`)
	f.client.AssertNotCalled(t, "HeaderByNumber", mock.Anything, mock.Anything)
}
