// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"errors"
	"log/slog"
	"math/big"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestSealWarningsKeepFirstLatestAcrossRPCProblems(t *testing.T) {
	const policy, firstLatest = uint64(1_028), uint64(1_092)
	for _, tc := range []struct {
		name         string
		header       *types.Header
		err          error
		standingHead uint64
	}{
		{"transient latest error", nil, errors.New("latest transport unavailable"), policy},
		{"latest behind first observation", lateJoinHeader(firstLatest - 1), nil, firstLatest - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, emitter := range []string{"backlog", "late join"} {
				t.Run(emitter, func(t *testing.T) {
					f := newLateRootJoinFixture(t)
					facts := lateJoinBlock(policy)
					root := *f.epoch.TournamentAddress
					seal := rootSeal{root: root, firstLatest: new(firstLatest)}
					f.service.rootSeals = map[int64]rootSeal{f.app.ID: seal}
					f.client.ExpectedCalls = nil
					f.client.On("HeaderByNumber", mock.Anything, (*big.Int)(nil)).Return(tc.header, tc.err).Once()

					switch emitter {
					case "backlog":
						f.epoch.Status, f.epoch.Commitment = model.EpochStatus_InputsProcessed, nil
						clock := prtprotection.Clock{Root: root, EpochIndex: f.epoch.Index, ClosingBlock: new(lateJoinClose)}
						target := protectionTarget{epoch: f.epoch, root: root, index: f.epoch.Index}
						f.service.reportSealBacklog(t.Context(), f.app, target, clock, facts, seal,
							new(lateJoinBudget), &f.epoch.LastBlock, nil)
						require.Contains(t, f.logs.String(), `"level":"DEBUG"`)
					case "late join":
						f.repo.On("GetEpochCompletionState", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.Index).
							Return(&repository.EpochCompletionState{Application: f.app, Epoch: f.epoch}, nil).Maybe()
						f.root.On("CommitmentStanding", protectionOpts(lateJoinBlock(tc.standingHead)), [32]byte(*f.epoch.Commitment)).
							Return(CommitmentStanding{}, nil).Maybe()
						f.observe(policy, 0)
					}
					require.NotContains(t, f.logs.String(), `"level":"WARN"`)
					require.Equal(t, new(firstLatest), f.service.rootSeals[f.app.ID].firstLatest)
				})
			}
		})
	}
}

func TestSealWarningDoesNotReportTimelyJoinMissingDuringTransientLatestError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLateRootJoinFixture(t)
		const policy, firstLatest, joinBlock = uint64(1_028), uint64(1_092), uint64(1_095)
		root := *f.epoch.TournamentAddress
		f.service.rootSeals = map[int64]rootSeal{f.app.ID: {root: root, firstLatest: new(firstLatest)}}
		// The join landed before the deadline, but it is still ahead of policy.
		latest := firstLatest + lateJoinBudget + 1
		f.expectCompletionState()
		f.root.On("CommitmentStanding", protectionOpts(lateJoinBlock(latest)), [32]byte(*f.epoch.Commitment)).
			Return(CommitmentStanding{Joined: true, FinalState: *f.epoch.MachineHash,
				ClockAllowance: lateJoinAllowance - (joinBlock - lateJoinStart)}, nil).Once()
		f.observe(policy, latest)
		require.Empty(t, f.warnings())

		time.Sleep(lateRootJoinWarningInterval)
		const laterPolicy = uint64(1_060)
		f.client.ExpectedCalls = nil
		f.client.On("HeaderByNumber", mock.Anything, (*big.Int)(nil)).
			Return((*types.Header)(nil), errors.New("one failed latest read")).Maybe()
		f.repo.On("GetEpochCompletionState", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.Index).
			Return(&repository.EpochCompletionState{Application: f.app, Epoch: f.epoch}, nil).Maybe()
		f.root.On("CommitmentStanding", protectionOpts(lateJoinBlock(laterPolicy)), [32]byte(*f.epoch.Commitment)).
			Return(CommitmentStanding{}, nil).Maybe()
		f.observe(laterPolicy, 0)
		require.Empty(t, f.warnings())
	})
}

func TestSealBacklogUsesCheckedTableWhileAwaitingDeploymentVerification(t *testing.T) {
	const waitingForIdentity deploymentCause = "advancer_identity_unavailable"
	for _, tc := range []struct {
		name       string
		state      deploymentState
		cause      deploymentCause
		pending    uint64
		passed     uint64
		refreshErr error
		wantLevel  string
	}{
		{name: "clean database and empty backlog", state: deploymentNone, cause: waitingForIdentity, wantLevel: slog.LevelDebug.String()},
		{name: "clean database and pending inputs at the budget limit", state: deploymentNone, cause: waitingForIdentity,
			pending: 1, passed: lateJoinBudget, wantLevel: slog.LevelInfo.String()},
		{name: "compatible deployment refresh", state: deploymentCompatible, cause: deploymentCauseComplete,
			refreshErr: errDeploymentVerificationWait, wantLevel: slog.LevelDebug.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLateRootJoinFixture(t)
			facts := lateJoinBlock(lateJoinStart + tc.passed)
			f.sealed.EpochNumber = 0
			f.sealed.InputIndexLowerBound, f.sealed.InputIndexUpperBound = 0, tc.pending
			expectBacklogProtectionReads(f, facts, nil)
			f.deployment.State, f.deployment.Cause = tc.state, tc.cause
			f.deployment.Evidence = compatibleDeploymentEvidence(facts)
			f.deployment.Evidence.Rows[RootLevel].MaxAllowance = lateJoinAllowance
			for i := range f.deployment.Evidence.Rows {
				f.deployment.Evidence.Rows[i].ResponseBudget = lateJoinBudget
			}
			if tc.state == deploymentNone {
				f.deployment.Admission = nil
			}

			_, _, err := f.service.observeProtection(t.Context(), f.app, nil, f.consensus, facts, f.deployment, nil, tc.refreshErr)
			require.NoError(t, err)
			logs := f.logs.String()
			require.Contains(t, logs, sealBacklogMessage)
			require.Contains(t, logs, `"epoch_index":0`)
			require.Contains(t, logs, `"epoch_status":"unavailable"`)
			require.Contains(t, logs, `"level":"`+tc.wantLevel+`"`)
			require.NotContains(t, logs, `"level":"WARN"`)
		})
	}
}
