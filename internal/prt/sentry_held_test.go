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

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	closedSentryDecision  = "current sentry opportunity closed"
	waitingSentryDecision = "current sentry transaction waits"
)

func confirmedSentryIntent(t *testing.T, f *deliveryFixture) actionID {
	t.Helper()
	plan, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.NotNil(t, plan.call, plan.reason)
	return plan.call.Key
}

func TestHeldSentryConclusiveClosures(t *testing.T) {
	for _, test := range []struct {
		name  string
		close func(*deliveryFixture, *sentryTestDave, *actionID)
	}{
		{"elapsed staging period", func(f *deliveryFixture, d *sentryTestDave, _ *actionID) {
			d.period = new(big.Int).SetUint64(f.block.Number - d.view.sealed.StagingBlockNumber)
			d.view.accept.IsClaimStagingPeriodOver = true
			d.roleErr = errors.New("role unavailable after the vote window ended")
		}},
		{"foreclosed application", func(f *deliveryFixture, _ *sentryTestDave, _ *actionID) {
			f.backend.foreclosure = true
		}},
		{"held root no longer current", func(_ *deliveryFixture, d *sentryTestDave, held *actionID) {
			// Keep the single normal on-chain root and supply an older held identity.
			held.Generation[0] ^= 1
			d.roleErr = errors.New("role unavailable after the root ceased to be current")
		}},
		{"held calldata no longer current", func(_ *deliveryFixture, _ *sentryTestDave, held *actionID) {
			held.Identity[0] ^= 1
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, dave := newSentryFixture(t)
			f.app.Status = model.ApplicationStatus_Diverged
			action := confirmedSentryIntent(t, f)
			test.close(f, dave, &action)

			pass := &deliveryPass{delivery: f.d}
			decision, err := pass.nextForTest(t.Context(), f.block, &txsender.Current[actionID]{Action: action})
			require.NoError(t, err)
			require.Equal(t, txsender.Cancel[actionID](closedSentryDecision), decision)
			got, err := pass.recheckSentryForTest(t.Context(), f.block, action)
			require.NoError(t, err)
			require.Equal(t, txsender.Obsolete, got)
		})
	}
}

func TestHeldSentryUnknownEvidenceWaits(t *testing.T) {
	viewUnavailable := errors.New("evidence unavailable")
	for _, test := range []struct {
		name   string
		change func(*deliveryFixture, *sentryTestDave)
		err    error
	}{
		{"completion read", func(f *deliveryFixture, _ *sentryTestDave) {
			f.repo.stateRead = func(context.Context, string, uint64) (*repository.EpochCompletionState, error) {
				return nil, viewUnavailable
			}
		}, viewUnavailable},
		{"slot membership read", func(_ *deliveryFixture, d *sentryTestDave) {
			d.roleErr = viewUnavailable
		}, viewUnavailable},
		{"slot bitmap read", func(_ *deliveryFixture, d *sentryTestDave) {
			d.bitmapErr = viewUnavailable
		}, viewUnavailable},
		{"acceptance conflict", func(f *deliveryFixture, _ *sentryTestDave) {
			f.epoch.Status = model.EpochStatus_ClaimAccepted
		}, txsender.ErrInconclusive},
		{"unknown application status", func(f *deliveryFixture, _ *sentryTestDave) {
			f.app.Status = model.ApplicationStatus("UNRECOGNIZED")
		}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, dave := newSentryFixture(t)
			f.app.Status = model.ApplicationStatus_Diverged
			action := confirmedSentryIntent(t, f)
			test.change(f, dave)

			pass := &deliveryPass{delivery: f.d}
			decision, err := pass.nextForTest(t.Context(), f.block, &txsender.Current[actionID]{Action: action})
			if test.err != nil {
				require.ErrorIs(t, err, test.err)
				require.Equal(t, txsender.Wait[actionID]("current sentry eligibility is unavailable"), decision)
			} else {
				require.NoError(t, err)
				require.Equal(t, txsender.Wait[actionID](waitingSentryDecision), decision)
			}
			got, err := pass.recheckSentryForTest(t.Context(), f.block, action)
			require.ErrorIs(t, err, test.err)
			require.Equal(t, txsender.ProtocolWait, got)
		})
	}
}

func TestClosedHeldSentryVoteGetsNeutralWhileFailed(t *testing.T) {
	f, dave := newSentryFixture(t)
	f.app.Status = model.ApplicationStatus_Diverged
	dave.view = resultTestSnapshot(f.epoch, false)
	require.NoError(t, f.d.tick(t.Context()))
	require.Len(t, f.backend.published, 1)
	vote := f.backend.published[0]
	require.Equal(t, f.app.IConsensusAddress, *vote.To())
	require.NotEmpty(t, vote.Data())

	f.app.Status = model.ApplicationStatus_Failed
	dave.view.stage.IsTournamentFailed = true
	require.NoError(t, f.d.tick(t.Context()))
	require.Len(t, f.backend.published, 2)
	neutral := f.backend.published[1]
	require.Equal(t, vote.Nonce(), neutral.Nonce())
	require.Equal(t, f.d.txOptsFactory.From(), *neutral.To())
	require.Empty(t, neutral.Data())
	require.Zero(t, neutral.Value().Sign())
}

func TestHeldSentryWaitsWhileOrdinaryCandidateIsRefused(t *testing.T) {
	for _, used := range []bool{false, true} {
		name := "held vote still useful"
		if used {
			name = "held vote closed"
		}
		t.Run(name, func(t *testing.T) {
			f, dave := newSentryFixture(t)
			f.app.Status = model.ApplicationStatus_Diverged
			dave.view = resultTestSnapshot(f.epoch, false)
			action := confirmedSentryIntent(t, f)
			require.NoError(t, f.d.tick(t.Context()))
			require.Len(t, f.backend.published, 1)
			vote := f.backend.published[0]

			f.app.Status = model.ApplicationStatus_OK
			dave.bitmap = used
			stage, err := f.d.planAction(t.Context(), f.app, stageTournament, f.block, f.chainRef(100))
			require.NoError(t, err)
			require.NotNil(t, stage)
			reads := len(dave.roleHeads)

			pass := &deliveryPass{delivery: f.d, refused: map[actionID]struct{}{stage.Key: {}}}
			decision, err := pass.nextForTest(t.Context(), f.block, &txsender.Current[actionID]{Action: action})
			require.NoError(t, err)
			require.Equal(t, txsender.Wait[actionID]("ordinary PRT inventory does not allow optional work"), decision)
			got, err := pass.recheckSentryForTest(t.Context(), f.block, action)
			require.NoError(t, err)
			require.Equal(t, txsender.ProtocolWait, got)
			refusal := refuseSimulation(f, func(msg ethereum.CallMsg) bool { return bytes.Equal(msg.Data, stage.Data) })
			require.ErrorIs(t, f.d.tick(t.Context()), refusal)
			require.Len(t, f.backend.published, 1)
			require.Len(t, dave.roleHeads, reads)

			f.backend.onPreflight = nil
			require.NoError(t, f.d.tick(t.Context()))
			require.Len(t, f.backend.published, 2)
			require.Equal(t, vote.Nonce(), f.backend.published[1].Nonce())
			require.Equal(t, stage.Data, f.backend.published[1].Data())
		})
	}
}

func TestHeldSentryDeploymentRefusalsWait(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*deploymentSnapshot)
	}{
		{"confirmed incompatible deployment", func(snapshot *deploymentSnapshot) {
			snapshot.State = deploymentGeneration
			snapshot.Cause = deploymentCauseMarchID
		}},
		{"transient deployment wait", func(snapshot *deploymentSnapshot) {
			snapshot.State = deploymentNone
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, _ := newSentryFixture(t)
			f.app.Status = model.ApplicationStatus_Diverged
			action := confirmedSentryIntent(t, f)
			key := deploymentIdentity(f.app)
			snapshot := f.d.deployments.capture(key).snapshot
			test.change(&snapshot)
			f.d.deployments.publish(key, snapshot)

			pass := &deliveryPass{delivery: f.d}
			decision, err := pass.nextForTest(t.Context(), f.block, &txsender.Current[actionID]{Action: action})
			require.NoError(t, err)
			require.Equal(t, txsender.Wait[actionID](waitingSentryDecision), decision)
			got, err := pass.recheckSentryForTest(t.Context(), f.block, action)
			require.NoError(t, err)
			require.Equal(t, txsender.ProtocolWait, got)
		})
	}
}

func TestHeldSentryClosureCanPrecedeTransientDeploymentWait(t *testing.T) {
	f, dave := newSentryFixture(t)
	f.app.Status = model.ApplicationStatus_Diverged
	action := confirmedSentryIntent(t, f)
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentNone)
	dave.view.stage.IsTournamentFailed = true

	pass := &deliveryPass{delivery: f.d}
	decision, err := pass.nextForTest(t.Context(), f.block, &txsender.Current[actionID]{Action: action})
	require.NoError(t, err)
	require.Equal(t, txsender.Cancel[actionID](closedSentryDecision), decision)
	got, err := pass.recheckSentryForTest(t.Context(), f.block, action)
	require.NoError(t, err)
	require.Equal(t, txsender.Obsolete, got)
}

func TestHeldSentryClosureCanPrecedeConclusiveDeploymentWait(t *testing.T) {
	for _, gate := range []struct {
		name   string
		change func(*deploymentSnapshot)
	}{
		{"incompatible deployment", func(snapshot *deploymentSnapshot) {
			snapshot.State, snapshot.Cause = deploymentGeneration, deploymentCauseMarchID
		}},
	} {
		t.Run(gate.name, func(t *testing.T) {
			for _, closure := range []struct {
				name  string
				close func(*deliveryFixture, *sentryTestDave)
			}{
				{"period elapsed", func(f *deliveryFixture, d *sentryTestDave) {
					d.period = new(big.Int).SetUint64(f.block.Number - d.view.sealed.StagingBlockNumber)
					d.view.accept.IsClaimStagingPeriodOver = true
				}},
				{"new sealed epoch", func(_ *deliveryFixture, d *sentryTestDave) {
					d.view.sealed.EpochNumber++
					d.view.stage.EpochNumber++
					d.view.accept.EpochNumber++
				}},
				{"Dave root reached ROOT_FAILED", func(f *deliveryFixture, d *sentryTestDave) {
					d.view = resultTestSnapshot(f.epoch, false)
					d.view.stage.IsFinished, d.view.stage.IsTournamentFailed = false, true
				}},
			} {
				t.Run(closure.name, func(t *testing.T) {
					f, dave := newSentryFixture(t)
					f.app.Status = model.ApplicationStatus_Diverged
					action := confirmedSentryIntent(t, f)
					key := deploymentIdentity(f.app)
					snapshot := f.d.deployments.capture(key).snapshot
					gate.change(&snapshot)
					f.d.deployments.publish(key, snapshot)
					closure.close(f, dave)

					pass := &deliveryPass{delivery: f.d}
					decision, err := pass.nextForTest(t.Context(), f.block, &txsender.Current[actionID]{Action: action})
					require.NoError(t, err)
					require.Equal(t, txsender.Cancel[actionID](closedSentryDecision), decision)
					eligibility, err := pass.recheckSentryForTest(t.Context(), f.block, action)
					require.NoError(t, err)
					require.Equal(t, txsender.Obsolete, eligibility)
				})
			}
		})
	}
}

// A held sentry vote holds the optional turn until that nonce advances. The held vote waits when its role read fails
// and when its application is FAILED. While it waits, the vote of an eligible sibling must not use that nonce: it would
// replace the held vote. The sibling's declaration waits.
func TestHeldSentryVoteKeepsNonceFromEligibleSibling(t *testing.T) {
	t.Parallel()
	roleUnavailable := errors.New("held vote role unavailable")
	for _, test := range []struct {
		name     string
		hold     func(*deliveryFixture, *sentryTestDave)
		decision string
		err      error
	}{
		{
			name:     "role read fails",
			hold:     func(_ *deliveryFixture, d *sentryTestDave) { d.roleErr = roleUnavailable },
			decision: "current sentry eligibility is unavailable",
			err:      roleUnavailable,
		},
		{
			name:     "application FAILED",
			hold:     func(f *deliveryFixture, _ *sentryTestDave) { f.app.Status = model.ApplicationStatus_Failed },
			decision: waitingSentryDecision,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, dave := newSentryFixture(t)
			f.app.Status = model.ApplicationStatus_Diverged
			action := confirmedSentryIntent(t, f)
			sibling, _ := addSentryVotingSibling(t, f)
			ctx := t.Context()
			vote, err := f.d.planSentryDeclaration(ctx, sibling, f.block, f.chainRef(100), nil)
			require.NoError(t, err)
			require.NotNil(t, vote.call, "the sibling is eligible for its own vote at this head")

			// The first application in ID order publishes its vote. The sender now holds that nonce.
			require.NoError(t, f.d.tick(ctx))
			require.Len(t, f.backend.published, 1)
			held := f.backend.published[0]
			require.Equal(t, f.app.IConsensusAddress, *held.To())
			require.Equal(t, sentryClaimCalldata(f.epoch.Index, *f.epoch.MachineHash), held.Data())

			test.hold(f, dave)
			pass := &deliveryPass{delivery: f.d}
			decision, err := pass.nextForTest(ctx, f.block, &txsender.Current[actionID]{Action: action})
			require.Equal(t, txsender.Wait[actionID](test.decision), decision)
			require.ErrorIs(t, err, test.err)
			require.Nil(t, pass.selected, "no sibling vote is selected for the held nonce")

			// The publisher's own pass with the held vote also sends nothing.
			require.ErrorIs(t, f.d.tick(ctx), test.err)
			require.Len(t, f.backend.published, 1, "no sibling vote replaces the held vote")
		})
	}
}

func TestCreateWiresSentrySettingToDelivery(t *testing.T) {
	for _, test := range []struct {
		name, mode, level   string
		submission, enabled bool
	}{
		{name: "default off", mode: "off", level: "INFO", submission: true},
		{name: "enabled submitter", mode: "on", level: "INFO", submission: true, enabled: true},
		{name: "enabled reader", mode: "reader", level: "WARN", enabled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			repo := &prtBlockPolicyCreateRepository{register: func(
				_ context.Context, _ string, requested PersistentConfig,
			) (PersistentConfig, error) {
				return requested, nil
			}}
			client := &ethClientMock{}
			client.On("ChainID", mock.Anything).Return(big.NewInt(42), nil).Once()
			cfg := prtStartupConfig(test.submission)
			cfg.FeatureSentryEnabled = test.enabled
			service, err := Create(t.Context(), &CreateInfo{
				Config:              cfg,
				Logger:              slog.New(slog.NewTextHandler(&logs, nil)),
				Repository:          repo,
				EthClient:           client,
				AdapterFactory:      &adapterFactoryMock{},
				DeliveryBackend:     &deliveryBackendFake{},
				TransactOptsFactory: ethutil.NewStaticTransactOptsFactory(&bind.TransactOpts{From: common.HexToAddress("0x600")}),
			})
			require.NoError(t, err)
			delivery := service.(*Service).delivery
			require.Equal(t, test.mode == "on", delivery.sentry != nil)
			require.Equal(t, test.submission, delivery.sender != nil)
			require.Equal(t, 1, strings.Count(logs.String(), "condition=prt_sentry_config"))
			line := "level=" + test.level + ` msg="PRT sentry configuration" condition=prt_sentry_config effective=` + test.mode
			require.Contains(t, logs.String(), line)
			client.AssertExpectations(t)
		})
	}
}
