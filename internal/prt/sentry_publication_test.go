// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestSentrySiblingSealObservationDoesNotCloseIdleTurn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status model.EpochStatus
		upper  uint64
		root   *common.Address
		idle   bool
	}{
		{name: "absent", idle: true},
		{name: "open with part of the inputs", status: model.EpochStatus_Open, upper: 11, idle: true},
		{name: "open with all inputs", status: model.EpochStatus_Open, upper: 12, idle: true},
		{name: "closed with a different root", status: model.EpochStatus_Closed, upper: 12, root: new(common.HexToAddress("0xb400"))},
		{name: "closed without a root", status: model.EpochStatus_Closed, upper: 12},
		{name: "closed with conflicting bounds", status: model.EpochStatus_Closed, upper: 11, root: new(common.HexToAddress("0xb300"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, dave := newSentryFixture(t)
			dave.view = resultTestSnapshot(f.epoch, true)
			f.app.Status = model.ApplicationStatus_Diverged
			sibling := *f.app
			sibling.ID++
			sibling.Name = "syncing"
			sibling.Status = model.ApplicationStatus_OK
			sibling.IApplicationAddress = common.HexToAddress("0xb100")
			sibling.IConsensusAddress = common.HexToAddress("0xb200")
			f.repo.apps = append(f.repo.apps, &sibling)
			admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, &sibling)
			f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, sibling.IApplicationAddress.Hex()).Return((*uint64)(nil), nil).Maybe()
			view := resultTestSnapshot(f.epoch, false)
			index := f.epoch.Index + 1
			view.sealed.EpochNumber, view.stage.EpochNumber, view.accept.EpochNumber = index, index, index
			view.stage.IsFinished = false
			view.sealed.InputIndexLowerBound, view.sealed.InputIndexUpperBound = f.epoch.InputIndexUpperBound, 12
			view.sealed.Tournament = common.HexToAddress("0xb300")
			var row *model.Epoch
			if tc.status != "" {
				row = &model.Epoch{
					ApplicationID: sibling.ID, Index: index, Status: tc.status, TournamentAddress: tc.root,
					FirstBlock: f.epoch.LastBlock, LastBlock: 100,
					InputIndexLowerBound: view.sealed.InputIndexLowerBound, InputIndexUpperBound: tc.upper,
				}
			}
			f.repo.On("GetEpoch", mock.Anything, sibling.IApplicationAddress.Hex(), index).Return(row, nil).Maybe()
			f.d.adapterFactory.(sentryFixtureFactory).dave[sibling.IConsensusAddress] = &sentryTestDave{view: view}
			f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}

			ctx := t.Context()
			_, joinErr := f.d.planAction(ctx, &sibling, joinTournament, f.block, f.chainRef(100))
			require.ErrorIs(t, joinErr, txsender.ErrIneligible)
			_, disputeErr := f.d.disputeCalls(ctx, &sibling, f.block, f.chainRef(100), nil)
			require.Equal(t, errProtocolWait, disputeErr, "ordinary defense keeps its original wait")
			inventory := newSentryInventory(f.block, f.chainRef(100), false)
			planCtx := context.WithValue(ctx, sentryInventoryKey{}, inventory)
			calls, _, planErr := f.d.candidates(planCtx, f.block, f.chainRef(100))
			require.Empty(t, calls)
			require.NoError(t, planErr, "ordinary scans keep their original wait")
			blocker, err := (&deliveryPass{delivery: f.d}).sentryBlocker(ctx, f.block, inventory)
			require.NoError(t, err)
			if !tc.idle {
				require.NotNil(t, blocker)
				require.Equal(t, sibling.ID, blocker.action.ApplicationID)
				return
			}
			require.Nil(t, blocker)
			plan, err := (&deliveryPass{delivery: f.d}).visitSentryApplications(ctx, f.block, inventory)
			require.NoError(t, err)
			require.NotNil(t, plan)
			require.Equal(t, f.app.ID, plan.Key.ApplicationID)
		})
	}
}

func TestSentryIdleIgnoresRefreshOfAllKindDeploymentFence(t *testing.T) {
	for _, name := range []string{"still closed", "opened", "ordinary call"} {
		t.Run(name, func(t *testing.T) {
			f, _ := newSentryFixture(t)
			i := newSentryInventory(f.block, f.chainRef(100), false)
			for _, kind := range ordinaryEpochActions {
				i.page(kind, 0, f.app.ID, []*model.Application{f.app})
			}
			key := deploymentIdentity(f.app)
			closed := deploymentSnapshot{State: deploymentNone}
			f.d.deployments.publish(key, closed)
			i.start(f.d, f.app)
			i.result(f.app, defendDispute, nil, errors.New("unreadable seal"))
			if name == "ordinary call" {
				i.result(f.app, recoverBond, &plannedAction{Key: actionID{Kind: recoverBond}}, nil)
			}
			refreshed := closed
			if name == "opened" {
				refreshed.State = deploymentCompatible
			}
			f.d.deployments.publish(key, refreshed)
			blocker := i.signerIdleAt(f.d, f.block)
			if name == "still closed" {
				require.Nil(t, blocker)
			} else {
				require.NotNil(t, blocker)
				require.Equal(t, "deployment_gate_changed", blocker.reason)
			}
		})
	}
}

func TestSentryIdleChecksReopenedDeploymentGate(t *testing.T) {
	const gateChanged = "deployment_gate_changed"
	compatible := deploymentSnapshot{State: deploymentCompatible}
	closed := deploymentSnapshot{State: deploymentNone}
	incompatible := deploymentSnapshot{State: deploymentMismatch}
	for _, tc := range []struct {
		name     string
		captured deploymentSnapshot
		current  deploymentSnapshot
		record   func(*sentryInventory, *model.Application)
		want     string
	}{
		{name: "same incompatibility", captured: incompatible, current: incompatible},
		{name: "incompatibility becomes inconclusive", captured: incompatible, current: closed},
		{name: "compatible becomes incompatible", captured: compatible, current: incompatible},
		{name: "incompatible gate reopens", captured: incompatible, current: compatible, want: gateChanged},
		{name: "inconclusive gate reopens", captured: closed, current: compatible, want: gateChanged},
		{name: "ordinary call was found", captured: incompatible, current: incompatible, want: gateChanged,
			record: func(i *sentryInventory, app *model.Application) {
				i.result(app, recoverBond, &plannedAction{Key: actionID{Kind: recoverBond}}, nil)
			}},
		{name: "unresolved recovery was found", captured: compatible, current: closed, want: "ordinary_planning",
			record: func(i *sentryInventory, app *model.Application) {
				i.result(app, recoverBond, nil, errors.New("recovery read unavailable"))
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newSentryFixture(t)
			i := newSentryInventory(f.block, f.chainRef(100), false)
			for _, kind := range ordinaryEpochActions {
				i.page(kind, 0, f.app.ID, []*model.Application{f.app})
			}
			key := deploymentIdentity(f.app)
			f.d.deployments.publish(key, tc.captured)
			i.start(f.d, f.app)
			for _, kind := range ordinaryEpochActions {
				i.result(f.app, kind, nil, tc.captured.actionRefusal())
			}
			require.Nil(t, i.signerIdleAt(f.d, f.block), "initial inventory has no blocking work")

			if tc.record != nil {
				tc.record(i, f.app)
			}
			// The observer can publish an interim closed gate and then its assessed gate.
			f.d.deployments.publish(key, closed)
			f.d.deployments.publish(key, tc.current)
			blocker := i.signerIdleAt(f.d, f.block)
			if tc.want == "" {
				require.Nil(t, blocker)
			} else {
				require.NotNil(t, blocker)
				require.Equal(t, tc.want, blocker.reason)
				require.Equal(t, f.app.ID, blocker.action.ApplicationID)
			}
		})
	}
}

func TestSentryHeldVoteDoesNotOwnOrdinaryPlanningError(t *testing.T) {
	f, _ := newSentryFixture(t)
	f.app.Status = model.ApplicationStatus_Diverged
	sibling, _ := addSentryInventorySibling(t, f)
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, sibling, deploymentMismatch)
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))

	readErr := errors.New("sibling ordinary scan unavailable")
	f.repo.deploymentCompletion = func(ctx context.Context, key repository.DeploymentIdentity, epoch uint64) (
		*repository.DeploymentCompletionState, error,
	) {
		if key.ApplicationID == sibling.ID {
			return nil, readErr
		}
		completion, err := f.repo.GetEpochCompletionState(ctx, key.ApplicationAddress.Hex(), epoch)
		return f.repo.deploymentView(completion), err
	}
	require.ErrorIs(t, f.d.tick(t.Context()), readErr)
	requireSentryInventoryVote(t, f)
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, sibling, deploymentCompatible)
	logs.Reset()

	err := f.d.tick(t.Context())
	require.ErrorIs(t, err, readErr)
	require.Equal(t, 1, strings.Count(err.Error(), readErr.Error()))
	require.Contains(t, err.Error(), sibling.IApplicationAddress.Hex())
	require.NotContains(t, logs.String(), "PRT transaction could not publish")
	require.Len(t, f.backend.published, 1)
}

func TestSentryWaitReportsLatestUsefulBlock(t *testing.T) {
	for _, staged := range []bool{false, true} {
		name := "before stage"
		if staged {
			name = "after stage"
		}
		t.Run(name, func(t *testing.T) {
			f, dave := newSentryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			f.app.Status = model.ApplicationStatus_Failed
			dave.view = resultTestSnapshot(f.epoch, staged)
			plan, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
			require.NoError(t, err)
			require.Nil(t, plan.call)
			f.d.reportSentryPlan(t.Context(), f.app, f.block, plan, nil, false)
			output := logs.String()
			require.Contains(t, output, "level=WARN")
			f.d.reportSentryPlan(t.Context(), f.app, f.block, plan, nil, false)
			require.Equal(t, 1, strings.Count(logs.String(), "reason=application_failed"))
			require.Contains(t, output, "reason=application_failed")
			if staged {
				require.Contains(t, output, "staging_block=10")
				require.Contains(t, output, "staging_period=150")
				require.Contains(t, output, "last_useful_block_known=true")
				require.Contains(t, output, "last_useful_block=158")
			} else {
				require.Contains(t, output, "last_useful_block_known=false")
			}
		})
	}
}
