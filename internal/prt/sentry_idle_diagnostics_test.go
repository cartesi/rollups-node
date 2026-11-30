// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestSentryClosesPriorOpportunityWithoutHeldVote(t *testing.T) {
	for _, busy := range []bool{false, true} {
		name := "new plan"
		if busy {
			name = "busy and later seal in cache"
		}
		t.Run(name, func(t *testing.T) {
			f, dave := newSentryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			ctx := t.Context()
			plan, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), nil)
			require.NoError(t, err)
			require.NotNil(t, plan.call)
			f.d.reportSentryPlan(ctx, f.app, f.block, plan, nil, false)
			oldSlot, oldEpoch := dave.role, f.epoch.Index
			dave.roleErr = errors.New("new epoch membership unavailable")
			dave.view.sealed.EpochNumber++
			dave.view.stage.EpochNumber++
			dave.view.accept.EpochNumber++
			if busy {
				i := newSentryInventory(f.block, f.chainRef(100), false)
				i.apps = []*model.Application{f.app}
				i.blockAll("ordinary_inventory_incomplete", nil)
				planCtx := context.WithValue(ctx, sentryInventoryKey{}, i)
				_, err := readEpochSnapshot(withLiveBlock(planCtx, f.block.Number, f.block.Hash),
					f.app.IConsensusAddress, dave, f.block)
				require.NoError(t, err)
				pass := &deliveryPass{delivery: f.d, sentryInventory: i}
				_, err = pass.nextSentry(ctx, f.block, nil)
				require.NoError(t, err)
			} else {
				next, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), nil)
				require.ErrorIs(t, err, dave.roleErr)
				f.d.reportSentryPlan(ctx, f.app, f.block, next, err, false)
			}
			require.Equal(t, oldEpoch, dave.bitmapEpoch)
			require.Equal(t, oldSlot, dave.bitmapSlot)
			require.Nil(t, f.d.sentry.application(f.app).lastEligible)
			require.Contains(t, logs.String(), "prt_sentry_missed")
			require.NotContains(t, logs.String(), "signer_not_idle")
		})
	}
}

func TestSentryReportsIntegrityWaitsAtWarn(t *testing.T) {
	for _, reason := range []sentryReason{
		"result_identity_conflict", "invalid_stop_boundary", "missing_stop_boundary", "application_status_unknown",
	} {
		t.Run(string(reason), func(t *testing.T) {
			f, _ := newSentryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			f.d.reportSentryPlan(t.Context(), f.app, f.block, sentryPlan{reason: reason}, nil, false)
			require.Contains(t, logs.String(), "level=WARN")
			require.Contains(t, logs.String(), "reason="+string(reason))
		})
	}
}

// A different hash at decision gives a WARN with the local and winner hashes.
// Rechecks can repeat, so warn once per application, Dave, epoch and declared hash. The foreign winner exists
// only in the fixture state.
func TestSentryDissentWarnsOncePerEpochAndHash(t *testing.T) {
	f, dave := newSentryFixture(t)
	f.app.Status, f.epoch.Status = model.ApplicationStatus_Diverged, model.EpochStatus_ClaimLost
	dave.view = resultTestSnapshot(f.epoch, false)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	ctx := t.Context()
	pass := &deliveryPass{delivery: f.d}
	var plan sentryPlan
	recheck := func(sends int) {
		t.Helper()
		var err error
		plan, err = f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), nil)
		require.NoError(t, err)
		require.NotNil(t, plan.call, plan.reason)
		for range sends {
			result, err := pass.recheckSentryForTest(ctx, f.block, plan.call.Key)
			require.NoError(t, err)
			require.Equal(t, txsender.Useful, result)
		}
	}
	dissents := func() []string {
		var lines []string
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, "condition=prt_sentry_dissent") {
				lines = append(lines, line)
			}
		}
		return lines
	}

	// A distinct commitment alone gives no dissent.
	dave.view.stage.WinnerCommitment = common.HexToHash("0x4300")
	recheck(2)
	require.Empty(t, dissents(), "same final state with another commitment")

	winner := common.HexToHash("0x4200")
	dave.view.stage.WinnerPostEpochMachineStateHash = winner
	recheck(3)
	lines := dissents()
	require.Len(t, lines, 1, "repeated sends of one vote")
	first := *f.epoch.MachineHash
	for _, field := range []string{
		"level=WARN", fmt.Sprintf("epoch=%d", f.epoch.Index), "declared_hash=" + first.Hex(), "winner_hash=" + winner.Hex(),
		"dave=" + f.app.IConsensusAddress.Hex(), "tournament=" + f.epoch.TournamentAddress.Hex(),
		"block_hash=" + f.block.Hash.Hex(), "phase=root_winner",
	} {
		require.Contains(t, lines[0], field)
	}

	// The stored result of the same epoch now has another hash.
	second := common.HexToHash("0x401")
	f.epoch.MachineHash = &second
	setFixtureCommitment(f.epoch)
	recheck(2)
	lines = dissents()
	require.Len(t, lines, 2, "a new declared hash in the same epoch")
	require.Contains(t, lines[1], fmt.Sprintf("epoch=%d", f.epoch.Index))
	require.Contains(t, lines[1], "declared_hash="+second.Hex())

	// The next epoch declares the same hash again.
	next := *f.epoch
	next.Index++
	next.InputIndexLowerBound, next.InputIndexUpperBound = f.epoch.InputIndexUpperBound, f.epoch.InputIndexUpperBound+3
	next.TournamentAddress = new(common.HexToAddress("0x201"))
	f.repo.On("GetEpoch", mock.Anything, f.app.IApplicationAddress.Hex(), next.Index).Return(&next, nil)
	f.repo.publishRoot(f.app, &next, 100)
	root := &tournamentAdapterMock{}
	root.On("Descriptor", mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockHash == f.chainRef(100).Hash
	})).Return(TournamentDescriptor{InitialHash: f.app.TemplateHash}, nil)
	f.factory.On("CreateTournamentAdapter", *next.TournamentAddress).Return(root, nil)
	dave.view = resultTestSnapshot(&next, false)
	dave.view.stage.WinnerPostEpochMachineStateHash = winner
	recheck(2)
	lines = dissents()
	require.Len(t, lines, 3, "the same declared hash in the next epoch")
	require.Contains(t, lines[2], fmt.Sprintf("epoch=%d", next.Index))
	require.Contains(t, lines[2], "declared_hash="+second.Hex())

	// The record belongs to one application and Dave. A second voter needs a
	// second complete fixture, so these two scopes call the reporter directly
	// with the plan of the last recheck: the earlier epoch and the same hash.
	plan.epoch, plan.root = f.epoch.Index, *f.epoch.TournamentAddress
	sibling := *f.app
	sibling.ID++
	sibling.IApplicationAddress = common.HexToAddress("0xb100")
	redeployed := *f.app
	redeployed.IConsensusAddress = common.HexToAddress("0xd200")
	for i, app := range []*model.Application{&sibling, &redeployed} {
		f.d.reportSentryDissent(app, f.block, plan)
		f.d.reportSentryDissent(app, f.block, plan)
		lines = dissents()
		require.Len(t, lines, 4+i, "another application or Dave")
		// The text handler writes addresses in lower case.
		require.Contains(t, lines[3+i], "address="+strings.ToLower(app.IApplicationAddress.Hex()))
		require.Contains(t, lines[3+i], "dave="+strings.ToLower(app.IConsensusAddress.Hex()))
	}
}

func TestSentryBusyWarningWithoutCurrentSealUsesHistoricalEpoch(t *testing.T) {
	f, _ := newSentryFixture(t)
	f.app.Status = model.ApplicationStatus_Diverged
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	ctx := t.Context()
	plan, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.NotNil(t, plan.call)
	f.d.reportSentryPlan(ctx, f.app, f.block, plan, nil, false)
	notice := f.d.sentry.application(f.app)
	notice.waitTimes = map[sentryReason]sentryWaitTimes{
		sentrySignerNotIdle: {since: time.Now().Add(-2 * publicationWarningInterval)},
	}

	i := newSentryInventory(f.block, f.chainRef(100), false)
	i.apps = []*model.Application{f.app}
	i.blockAll("ordinary_inventory_incomplete", nil)
	pass := &deliveryPass{delivery: f.d, sentryInventory: i}
	_, err = pass.nextSentry(ctx, f.block, nil)
	require.NoError(t, err)

	require.Contains(t, logs.String(), "reason=signer_not_idle")
	require.Contains(t, logs.String(), "current_epoch_known=false")
	require.Contains(t, logs.String(), "last_eligible_epoch=3")
	require.NotContains(t, logs.String(), " epoch=3")
	require.Contains(t, logs.String(), " last_useful_block_known=false")
	require.Contains(t, logs.String(), "last_eligible_staging_block=10")
	require.Contains(t, logs.String(), "last_eligible_staging_period=150")
	require.Contains(t, logs.String(), "last_eligible_last_useful_block=158")
	require.NotContains(t, logs.String(), " last_useful_block=158")
}

func TestSentryWarningCadenceIsIndependentPerReason(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	notice := new(sentryApplicationNotice)

	notice.warn(log, sentryApplicationFailed, true, "error", nil)
	notice.warn(log, sentryChainRead, false)
	notice.warn(log, sentryApplicationFailed, true, "error", nil)
	require.Equal(t, 1, strings.Count(logs.String(), "reason=application_failed"))

	since := time.Now().Add(-2 * publicationWarningInterval)
	notice.waitTimes[sentrySignerNotIdle] = sentryWaitTimes{since: since}
	notice.waitTimes[sentrySiblingNonceHeld] = sentryWaitTimes{since: since}
	for range 2 {
		notice.warn(log, sentrySignerNotIdle, false)
		notice.warn(log, sentrySiblingNonceHeld, false)
	}
	require.Equal(t, 1, strings.Count(logs.String(), "reason=signer_not_idle"))
	require.Equal(t, 1, strings.Count(logs.String(), "reason=sibling_nonce_held"))

	notice.clearWaits()
	notice.warn(log, sentrySignerNotIdle, false)
	notice.warn(log, sentryApplicationFailed, true, "error", nil)
	require.Equal(t, 1, strings.Count(logs.String(), "reason=signer_not_idle"))
	require.Equal(t, 2, strings.Count(logs.String(), "reason=application_failed"))
}

// A FAILED application gets one WARN in each throttle interval. An eligible plan or the next sealed epoch ends
// that wait. A later FAILED report starts a new wait, so it must WARN at once, before the interval of the
// first WARN ends.
func TestSentryFailedWarnRepeatsAtOnceAfterEligiblePlanOrNextEpoch(t *testing.T) {
	eligible := func(held bool) func(*testing.T, *deliveryFixture, *sentryTestDave) uint64 {
		return func(t *testing.T, f *deliveryFixture, _ *sentryTestDave) uint64 {
			t.Helper()
			f.app.Status = model.ApplicationStatus_OK
			plan, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
			require.NoError(t, err)
			require.NotNil(t, plan.call, plan.reason)
			f.d.reportSentryPlan(t.Context(), f.app, f.block, plan, nil, held)
			return f.epoch.Index
		}
	}
	for _, tc := range []struct {
		name string
		// between ends the first FAILED wait and returns the epoch of the next FAILED report.
		between func(*testing.T, *deliveryFixture, *sentryTestDave) uint64
	}{
		{"eligible plan", eligible(false)},
		{"eligible plan while a sibling holds the nonce", eligible(true)},
		{"next epoch", func(t *testing.T, f *deliveryFixture, dave *sentryTestDave) uint64 {
			t.Helper()
			next := *f.epoch
			next.Index++
			next.TournamentAddress = new(common.HexToAddress("0x201"))
			f.repo.On("GetEpoch", mock.Anything, f.app.IApplicationAddress.Hex(), next.Index).Return(&next, nil)
			dave.view = resultTestSnapshot(&next, true)
			return next.Index
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, dave := newSentryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			reportFailed := func(epoch uint64) {
				t.Helper()
				f.app.Status = model.ApplicationStatus_Failed
				plan, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
				require.NoError(t, err)
				require.Nil(t, plan.call)
				require.Equal(t, sentryApplicationFailed, plan.reason)
				require.Equal(t, epoch, plan.epoch)
				f.d.reportSentryPlan(t.Context(), f.app, f.block, plan, err, false)
			}
			failedWarns := func() []string {
				var lines []string
				for _, line := range strings.Split(logs.String(), "\n") {
					if strings.Contains(line, "level=WARN") && strings.Contains(line, "reason=application_failed") {
						lines = append(lines, line)
					}
				}
				return lines
			}

			start := time.Now()
			reportFailed(f.epoch.Index)
			reportFailed(f.epoch.Index)
			require.Len(t, failedWarns(), 1, "one FAILED wait warns once in an interval")

			epoch := tc.between(t, f, dave)
			reportFailed(epoch)
			// A later WARN after the interval would not show the reset.
			require.Less(t, time.Since(start), publicationWarningInterval)
			lines := failedWarns()
			require.Len(t, lines, 2, "a new FAILED wait must warn at once")
			require.Contains(t, lines[1], fmt.Sprintf(" epoch=%d ", epoch))
		})
	}
}

func TestSentryCoherentMembershipReadRestartsWait(t *testing.T) {
	f, dave := newSentryFixture(t)
	dave.view = resultTestSnapshot(f.epoch, false)
	dave.view.stage.IsFinished = false
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	report := func(expected sentryReason) {
		plan, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
		require.Equal(t, expected, plan.reason)
		require.Nil(t, plan.call)
		f.d.reportSentryPlan(t.Context(), f.app, f.block, plan, err, false)
	}
	roleErr := errors.New("cannot read sentry ID")
	dave.roleErr = roleErr
	report(sentryMembershipUnread)
	notice := f.d.sentry.application(f.app)
	notice.waitTimes[sentryMembershipUnread] = sentryWaitTimes{since: time.Now().Add(-2 * publicationWarningInterval)}
	report(sentryMembershipUnread)
	require.Equal(t, 1, strings.Count(logs.String(), "reason=membership_unavailable"))

	dave.roleErr = nil
	report(sentryRootRunning)
	dave.roleErr = roleErr
	report(sentryMembershipUnread)
	require.Equal(t, 1, strings.Count(logs.String(), "reason=membership_unavailable"),
		"the new membership outage must wait a full interval")
}

func TestSentryDeploymentDiagnosticDistinguishesRefusalFromWait(t *testing.T) {
	for _, tc := range []struct {
		name      string
		state     deploymentState
		cause     deploymentCause
		condition string
		message   string
	}{
		{"proved mismatch", deploymentMismatch, deploymentCauseUnsupportedTable,
			"prt_sentry_deployment_refused", "PRT sentry declaration refused"},
		{"evidence pending", deploymentNone, deploymentCauseEmpty, "prt_sentry_deployment_unverified", "PRT sentry declaration waits"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newSentryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			f.d.deployments.publish(deploymentIdentity(f.app), deploymentSnapshot{State: tc.state, Cause: tc.cause})
			plan, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
			require.NoError(t, err)
			require.Equal(t, txsender.ProtocolWait, plan.eligibility())
			f.d.reportSentryPlan(t.Context(), f.app, f.block, plan, nil, false)
			require.Contains(t, logs.String(), "condition="+tc.condition)
			require.Contains(t, logs.String(), tc.message)
		})
	}
}
