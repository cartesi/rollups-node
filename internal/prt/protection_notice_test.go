// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestProtectionNoticesKeepImmediateTransitions(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	var output bytes.Buffer
	f.s.Logger = slog.New(slog.NewTextHandler(&output, nil))
	clock := prtprotection.Clock{EpochIndex: 1, Root: common.HexToAddress("0x123"), ClosingBlock: new(uint64(110))}
	state, readErr := deploymentNone, errors.New("read unavailable")
	facts := observerFacts(100)
	report := func(want int) {
		t.Helper()
		output.Reset()
		f.s.reportProtectionStops(t.Context(), f.app, []prtprotection.Clock{clock}, facts, state, readErr)
		require.Equal(t, want, strings.Count(output.String(), "PRT protection waits for evidence")+
			strings.Count(output.String(), "PRT protection stopped"), output.String())
	}
	report(1)
	report(0)
	facts = observerFacts(109)
	report(1)
	facts = observerFacts(110)
	report(1)
	require.Contains(t, output.String(), "join_close_block=110")
	require.NotContains(t, output.String(), "join_window_closed=")
	report(0)
	clock.ClosingBlock, clock.Err = nil, errors.New("descriptor unavailable")
	report(1)
	require.Contains(t, output.String(), "clock_available=false")
	clock.ClosingBlock, clock.Err = new(uint64(120)), nil
	report(1)
	readErr = errors.New("same provider failure at another pinned head")
	report(0)
	state, readErr = deploymentMismatch, nil
	report(1)
	clock.Root = common.HexToAddress("0x456")
	report(1)
	require.Len(t, f.s.protectionNotices[f.app.ID], 1, "retired roots must not accumulate")
	notice := f.s.protectionNotices[f.app.ID][protectionNoticeKey{root: clock.Root}]
	notice.warnedAt = time.Now().Add(-publicationWarningInterval)
	f.s.protectionNotices[f.app.ID][protectionNoticeKey{root: clock.Root}] = notice
	report(1)
	state = deploymentCompatible
	report(0)
	require.Empty(t, f.s.protectionNotices)
	state = deploymentNone
	report(1)
}

func TestProtectionNoticesCombineHealthAndDeploymentStops(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.app.Status = model.ApplicationStatus_Failed
	var output bytes.Buffer
	f.s.Logger = slog.New(slog.NewTextHandler(&output, nil))
	clock := prtprotection.Clock{Root: common.HexToAddress("0x123"), ClosingBlock: new(uint64(110))}
	for range 2 {
		f.s.reportProtectionStops(t.Context(), f.app, []prtprotection.Clock{clock}, observerFacts(100), deploymentNone, nil)
	}
	require.Equal(t, 1, strings.Count(output.String(), "PRT protection stopped"))
	require.Contains(t, output.String(), "application status FAILED")
	require.Contains(t, output.String(), "deployment assessment none")
}

func TestProtectionNoticesStopReportingFailedAfterForeclosure(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.app.Status = model.ApplicationStatus_Failed
	f.app.Reason = new("advance limit")
	var output bytes.Buffer
	f.s.Logger = slog.New(slog.NewTextHandler(&output, nil))
	clock := prtprotection.Clock{Root: common.HexToAddress("0x123"), ClosingBlock: new(uint64(110))}
	clocks := []prtprotection.Clock{clock}
	key := protectionNoticeKey{root: clock.Root, kind: protectionRootStop}
	report := func(block uint64, state deploymentState) {
		output.Reset()
		f.s.reportProtectionStops(t.Context(), f.app, clocks, observerFacts(block), state, nil)
	}
	report(100, deploymentCompatible)
	require.Contains(t, output.String(), "PRT protection stopped")
	require.Contains(t, output.String(), "advance limit")
	require.Contains(t, f.s.protectionNotices[f.app.ID], key)

	// Test a repeat that would be due without the observed foreclosure.
	previous := f.s.protectionNotices[f.app.ID][key]
	previous.warnedAt = time.Now().Add(-publicationWarningInterval)
	f.s.protectionNotices[f.app.ID][key] = previous
	f.app.ForecloseBlock = 101
	report(101, deploymentCompatible)
	require.Empty(t, output.String())
	require.NotContains(t, f.s.protectionNotices[f.app.ID], key)

	// Independent causes still report after foreclosure.
	report(101, deploymentMismatch)
	require.Contains(t, output.String(), "PRT protection stopped")
	require.Contains(t, output.String(), "deployment assessment mismatch")
	require.NotContains(t, output.String(), "advance limit")

	f.app.Status = model.ApplicationStatus_Diverged
	f.app.Reason = nil
	report(101, deploymentCompatible)
	require.Contains(t, output.String(), "PRT protection stopped")
	require.Contains(t, output.String(), "application status DIVERGED")

	f.app.Status = model.ApplicationStatus_Failed
	f.s.stopPublication(errors.New("publication failed"))
	report(101, deploymentCompatible)
	require.Contains(t, output.String(), "PRT protection stopped")
	require.Contains(t, output.String(), "publication failed")
	require.NotContains(t, output.String(), "application status FAILED")
}

func TestProtectionNoticesStopReportingFailedAfterClear(t *testing.T) {
	type stopLog struct {
		Level            string `json:"level"`
		Message          string `json:"msg"`
		Application      string `json:"application"`
		Address          string `json:"address"`
		EpochIndex       uint64 `json:"epoch_index"`
		RootTournament   string `json:"root_tournament"`
		Cause            string `json:"cause"`
		ClockAvailable   bool   `json:"clock_available"`
		JoinCloseBlock   uint64 `json:"join_close_block"`
		ObservationBlock uint64 `json:"observation_block"`
	}
	for _, tc := range []struct {
		name  string
		clear bool
	}{
		{name: "remains_failed"},
		{name: "cleared", clear: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newObserverCheckpointFixture(t)
				admitTestDeployment(f.s, f.repo, f.app)
				f.app.Status, f.app.Reason = model.ApplicationStatus_Failed, new("advance limit")

				var output bytes.Buffer
				f.s.Logger = slog.New(slog.NewJSONHandler(&output, nil))
				clock := prtprotection.Clock{
					EpochIndex: 1, Root: common.HexToAddress("0x123"), ClosingBlock: new(uint64(110)),
					Source: "stored root descriptor",
				}
				clocks := []prtprotection.Clock{clock}
				facts := observerFacts(100)
				key := protectionNoticeKey{root: clock.Root, kind: protectionRootStop}
				report := func() {
					output.Reset()
					f.s.reportProtectionStops(t.Context(), f.app, clocks, facts, deploymentCompatible, nil)
				}
				requireFailedStop := func() {
					t.Helper()
					var notice stopLog
					require.NoError(t, json.Unmarshal(output.Bytes(), &notice), "expected exactly one log record: %s", &output)
					require.Equal(t, stopLog{
						Level:            slog.LevelError.String(),
						Message:          "PRT protection stopped",
						Application:      f.app.Name,
						Address:          f.app.IApplicationAddress.Hex(),
						EpochIndex:       clock.EpochIndex,
						RootTournament:   clock.Root.Hex(),
						Cause:            "application status FAILED: advance limit",
						ClockAvailable:   true,
						JoinCloseBlock:   *clock.ClosingBlock,
						ObservationBlock: facts.Number,
					}, notice)
				}

				require.Empty(t, f.s.protectionNotices)
				firstReport := time.Now()
				report()
				requireFailedStop()
				previous, present := f.s.protectionNotices[f.app.ID][key]
				require.True(t, present)
				require.Equal(t, firstReport, previous.warnedAt)

				time.Sleep(publicationWarningInterval - time.Nanosecond)
				report()
				require.Empty(t, output.String(), "the notice must stay quiet before the repeat is due")
				require.Equal(t, previous, f.s.protectionNotices[f.app.ID][key])
				time.Sleep(time.Nanosecond)
				require.Equal(t, publicationWarningInterval, time.Since(previous.warnedAt))

				if tc.clear {
					f.app.Status, f.app.Reason = model.ApplicationStatus_OK, nil
					report()
					require.Empty(t, output.String(), "the cleared application must stop reporting FAILED")
					require.NotContains(t, f.s.protectionNotices[f.app.ID], key)
					return
				}

				report()
				requireFailedStop()
				require.Equal(t, time.Now(), f.s.protectionNotices[f.app.ID][key].warnedAt)
			})
		})
	}
}

func TestProtectionNoticesKeepSiblingClocksOnOneHead(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	var output bytes.Buffer
	f.s.Logger = slog.New(slog.NewTextHandler(&output, nil))
	clocks := []prtprotection.Clock{
		{EpochIndex: 1, Root: common.HexToAddress("0x123"), Err: errors.New("descriptor unavailable")},
		{EpochIndex: 2, Root: common.HexToAddress("0x456"), ClosingBlock: new(uint64(110))},
	}
	for range 2 {
		f.s.reportProtectionStops(t.Context(), f.app, clocks, observerFacts(100), deploymentNone, nil)
	}
	require.Equal(t, 2, strings.Count(output.String(), "PRT protection waits for evidence"))
	output.Reset()
	clocks[0].ClosingBlock, clocks[0].Err = new(uint64(120)), nil
	f.s.reportProtectionStops(t.Context(), f.app, clocks, observerFacts(100), deploymentNone, nil)
	require.Equal(t, 1, strings.Count(output.String(), "PRT protection waits for evidence"))
	require.Contains(t, output.String(), clocks[0].Root.Hex())
}

func TestProtectionBacklogNoticeKeepsClockTransitions(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	var output bytes.Buffer
	f.s.Logger = slog.New(slog.NewTextHandler(&output, nil))
	epoch := checkpointEpoch(1, "0x123")
	epoch.Status = model.EpochStatus_InputsProcessed
	epoch.LastBlock = 70
	clock := prtprotection.Clock{EpochIndex: epoch.Index, Root: *epoch.TournamentAddress}
	target := protectionTarget{epoch: epoch, index: epoch.Index, root: clock.Root}
	for range 2 {
		f.s.reportSealBacklog(t.Context(), f.app, target, clock, observerFacts(100), rootSeal{root: clock.Root},
			new(lateJoinBudget), &target.epoch.LastBlock, nil)
	}
	require.Equal(t, 1, strings.Count(output.String(), "PRT sealed epoch is not locally ready"))
	output.Reset()
	clock.ClosingBlock = new(uint64(110))
	f.s.reportSealBacklog(t.Context(), f.app, target, clock, observerFacts(100), rootSeal{root: clock.Root},
		new(lateJoinBudget), &target.epoch.LastBlock, nil)
	require.Contains(t, output.String(), "join_close_block=110")
	output.Reset()
	f.s.reportSealBacklog(t.Context(), f.app, target, clock, observerFacts(109), rootSeal{root: clock.Root},
		new(lateJoinBudget), &target.epoch.LastBlock, nil)
	require.Contains(t, output.String(), "PRT sealed epoch is not locally ready")
	output.Reset()
	f.s.reportSealBacklog(t.Context(), f.app, target, clock, observerFacts(110), rootSeal{root: clock.Root},
		new(lateJoinBudget), &target.epoch.LastBlock, nil)
	require.Contains(t, output.String(), "join_window_closed=true")
}

func TestProtectionReadinessRequiresCalculatedSourceButAllowsIOR(t *testing.T) {
	epoch := resultTestEpoch(model.EpochStatus_ClaimComputed)
	require.True(t, protectionLocallyReady(epoch))
	epoch.CalculatedOutputsRoot = nil
	require.False(t, protectionLocallyReady(epoch))
	epoch.CalculatedOutputsRoot = new(common.HexToHash("0xbad"))
	require.True(t, epoch.HasInvalidOutputsRoot())
	require.True(t, protectionLocallyReady(epoch), "true execution is ready to join despite its invalid declaration")
	for _, status := range []model.EpochStatus{model.EpochStatus_ClaimWon, model.EpochStatus_ClaimStaged} {
		epoch = resultTestEpoch(status)
		epoch.SubmittedAtBlock = nil
		require.True(t, protectionLocallyReady(epoch))
		epoch.CalculatedOutputsRoot = nil
		require.False(t, protectionLocallyReady(epoch))
	}
}

func TestMissingAndMalformedAdvancerIdentityHaveDifferentProtectionSignals(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	var logs bytes.Buffer
	f.s.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	f.s.deployments = deploymentCache{}
	facts := observerFacts(100)
	clock := prtprotection.Clock{EpochIndex: 1, Root: common.Address{1}, ClosingBlock: new(uint64(110))}
	f.repo.measuredIdentity = nil
	next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, facts)
	require.NoError(t, err)
	f.s.reportProtectionStops(t.Context(), f.app, []prtprotection.Clock{clock}, facts, next.State, err)
	require.Contains(t, logs.String(), "level=WARN")
	require.Contains(t, logs.String(), "PRT protection waits for evidence")
	require.Contains(t, logs.String(), "reason=advancer_identity_unavailable")
	require.Contains(t, logs.String(), "join_close_block=110")
	require.NotContains(t, logs.String(), "PRT protection stopped")
	require.NotContains(t, logs.String(), "level=ERROR", "a missing identity is a wait at the root as well")

	logs.Reset()
	f.repo.measuredIdentity = []byte("{\"marchid\":22}")
	next, err = f.s.observeDeployment(t.Context(), f.app, f.consensus, facts)
	require.NoError(t, err)
	f.s.reportProtectionStops(t.Context(), f.app, []prtprotection.Clock{clock}, facts, next.State, err)
	require.Contains(t, logs.String(), "level=ERROR")
	require.Contains(t, logs.String(), "PRT protection stopped")
	require.Contains(t, logs.String(), "reason=advancer_identity_invalid")
	require.Contains(t, logs.String(), "join_close_block=110")
}

func TestIncompatibleNoticeRepeatsFromCacheAndIncludesTheCommitmentClock(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	var logs bytes.Buffer
	f.s.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	setTestDeployment(f.s, f.repo, f.app, deploymentMismatch)
	key := deploymentIdentity(f.app)
	snapshot := f.s.deployments.capture(key).snapshot
	snapshot.Cause = deploymentCauseUnsupportedTable
	snapshot.Evidence.Count = 3
	snapshot.Evidence.Rows = []DeploymentParameters{{Levels: 3, Height: 1}}
	f.app.Verification.DisputeDeployment.Cause = new(string(snapshot.Cause))
	snapshot.LastNotice = time.Now().Add(-publicationWarningInterval)
	f.s.deployments.publish(key, snapshot)
	f.consensus.deploymentRead = nil // The repeated alert uses the cached assessment.
	facts := observerFacts(101)
	next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, facts)
	require.NoError(t, err)
	require.Equal(t, deploymentMismatch, next.State)
	require.Contains(t, logs.String(), "PRT deployment is incompatible")
	require.Contains(t, logs.String(), "contract_level_count=3")
	require.Contains(t, logs.String(), "supported_level_count=2")

	logs.Reset()
	commitment := common.Hash{1}
	clock := prtprotection.Clock{
		EpochIndex: 1, Root: common.Address{2}, Commitment: &commitment, ClosingBlock: new(uint64(110)),
	}
	f.s.reportProtectionStops(t.Context(), f.app, []prtprotection.Clock{clock}, facts, next.State, nil)
	require.Contains(t, logs.String(), "PRT protection stopped")
	require.Contains(t, logs.String(), "commitment_close_block=110")
	require.Contains(t, logs.String(), commitment.Hex())
	require.Contains(t, logs.String(), `operator_action="This node binary does not support the tournament table. `+
		`A configuration or emulator change does not remove the stop"`)
	require.Contains(t, logs.String(), "contract_geometry=")
	require.NotContains(t, logs.String(), "join_close_block")
}

func TestIncompatibilityListsOnlyObservedRecoverableBondsOfTheSigner(t *testing.T) {
	f := newDeliveryFixture(t)
	service := f.d.Service
	var logs bytes.Buffer
	service.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	mismatch := deploymentSnapshot{State: deploymentMismatch, Cause: deploymentCauseMarchID}
	facts := observerFacts(100)
	own := &model.Tournament{EpochIndex: 2, Address: common.Address{2}, Snapshot: model.TournamentSnapshot{
		AsOfBlock: 99, BondRecovery: model.TournamentBondRecovery{
			Disposition: model.BondDispositionRecoverable, Claimer: new(f.repo.signer),
		},
	}}
	foreign := *own
	foreign.Address = common.Address{3}
	foreign.Snapshot.BondRecovery.Claimer = new(common.Address{9})
	future := *own
	future.Address = common.Address{4}
	future.Snapshot.AsOfBlock = 101
	roots := []*model.Tournament{own, &foreign, &future}
	for range 2 {
		service.reportIncompatibleBonds(f.app, roots, facts, mismatch)
	}
	require.Equal(t, 1, strings.Count(logs.String(), "PRT recoverable bond waits"))
	require.Contains(t, logs.String(), own.Address.Hex())
	require.Contains(t, logs.String(), "root bond recovery has no deadline")
	require.Contains(t, logs.String(), "operator_action=")
	require.NotContains(t, logs.String(), foreign.Address.Hex())
	require.NotContains(t, logs.String(), future.Address.Hex())

	service.reportIncompatibleBonds(f.app, roots, facts, deploymentSnapshot{State: deploymentCompatible})
	require.Empty(t, service.protectionNotices[f.app.ID])
}
