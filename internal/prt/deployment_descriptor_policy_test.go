// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func testDescriptorMismatchOnRootMove(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  uint64
		want bool
	}{
		{"clock available after restart", 150, true}, {"expired", 110, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, batch, _ := readyRootMove(t, tc.end)
			batch.Tournament.Height--
			require.Empty(t, f.d.disputeClocks)
			var log bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&log, nil))
			ctx := t.Context()

			calls, err := f.d.disputeCalls(ctx, f.app, f.block, f.chainRef(100), nil)
			require.Equal(t, errProtocolWait, err)
			require.Empty(t, calls)
			calls, err = f.d.scanDisputeCandidates(ctx, f.block, f.chainRef(100), []*model.Application{f.app})
			require.NoError(t, err)
			require.Empty(t, calls)
			held := actionID{ApplicationID: f.app.ID, Application: f.app.IApplicationAddress, Epoch: f.epoch.Index,
				Target: batch.Tournament.Address, Match: batch.Matches[0].IDHash, Kind: defendDispute, Move: advanceDisputeMatch}
			eligibility, err := f.d.Recheck(ctx, f.block, held)
			require.NoError(t, err)
			require.Equal(t, txsender.ProtocolWait, eligibility)

			got := strings.Count(log.String(), "condition=prt_tournament_descriptor_mismatch")
			if tc.want {
				require.Equal(t, 1, got)
				require.Contains(t, log.String(), "deadline_block=150")
				require.Contains(t, log.String(), "clock_available=true")
			} else {
				require.Zero(t, got)
			}
			require.Equal(t, model.VerificationVerified, f.app.Verification.DisputeDeployment.Result)
			require.Empty(t, f.backend.published)
		})
	}
}

func emitRootDisputeDescriptorWarning(t *testing.T, f *deliveryFixture, descriptor TournamentDescriptor) {
	t.Helper()
	layout, err := f.app.PRTLayout()
	require.NoError(t, err)
	snapshot := f.d.deployments.capture(deploymentIdentity(f.app)).snapshot
	f.d.warnDescriptorMismatch(f.app, f.epoch.Index, f.block, *f.epoch.TournamentAddress, snapshot, layout,
		descriptor.Level, descriptor.Log2Stride, descriptor.Height, descriptor.Kind, defendDispute,
		[]descriptorObligation{{Match: common.Hash{0x42}, End: f.block.Number + 30}})
}

func testDescriptorMismatchOnSentry(t *testing.T) {
	f, dave := newSentryFixture(t)
	ctx := t.Context()
	ready, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.NotNil(t, ready.call)

	var log bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&log, nil))
	root, err := f.factory.CreateTournamentAdapter(*f.epoch.TournamentAddress)
	require.NoError(t, err)
	adapter := root.(*tournamentAdapterMock)
	adapter.ExpectedCalls = nil
	descriptor := TournamentDescriptor{
		Kind: model.TournamentKindNonLeaf, Height: 53, Log2Stride: 38, InitialHash: f.app.TemplateHash,
	}
	adapter.On("Descriptor", mock.Anything).Return(descriptor, nil)
	// The earlier defense warning must not hide the sentry deadline.
	emitRootDisputeDescriptorWarning(t, f, descriptor)
	log.Reset()
	// A generic path warning at the same tournament must not hide the descriptor alert.
	scope := actionID{ApplicationID: f.app.ID, Application: f.app.IApplicationAddress, Epoch: f.epoch.Index,
		Target: *f.epoch.TournamentAddress, Kind: defendDispute}
	f.d.warnDisputeEvidence(scope, f.block, disputeClock{}, txsender.ErrInconclusive)
	retained, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), &ready.call.Key)
	require.NoError(t, err)
	require.Nil(t, retained.call)
	require.Equal(t, sentryDescriptorMismatch, retained.reason)
	require.Contains(t, log.String(), "condition="+descriptorMismatchCondition)
	require.Contains(t, log.String(), "obligation=sentry")
	require.Contains(t, log.String(), "condition=prt_tournament_evidence_incomplete")
	require.Contains(t, log.String(), "block=100")
	require.Contains(t, log.String(), "block_hash="+f.chainRef(100).Hash.Hex())
	_, err = f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), &ready.call.Key)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(log.String(), "condition="+descriptorMismatchCondition))
	end := dave.view.sealed.StagingBlockNumber + dave.period.Uint64()
	require.Contains(t, log.String(), fmt.Sprintf("deadline_block=%d", end))
	require.Equal(t, model.VerificationVerified, f.app.Verification.DisputeDeployment.Result)
	require.Empty(t, f.backend.published)
}

func TestSentryDeclarationUsesFinalStateAcrossTables(t *testing.T) {
	for _, tc := range []struct {
		name         string
		step, height uint64
		unsupported  bool
	}{
		{"small table", 30, 62, false},
		{"canonical table", 38, 54, false},
		{"three levels", 38, 54, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newSentryFixture(t)
			f.app.PRTRootLog2Step = new(tc.step)
			state := deploymentCompatible
			if tc.unsupported {
				state = deploymentMismatch
			}
			setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, state)
			key := deploymentIdentity(f.app)
			snapshot := f.d.deployments.capture(key).snapshot
			snapshot.Evidence.Head = f.chainRef(100)
			snapshot.RegisteredRootLog2Step = tc.step
			snapshot.Evidence.Rows[0].Log2Step, snapshot.Evidence.Rows[0].Height = tc.step, tc.height
			snapshot.Evidence.Rows[1].Height = tc.step
			if tc.unsupported {
				snapshot.Cause = deploymentCauseUnsupportedTable
				snapshot.Evidence.Rows = []DeploymentParameters{
					{Levels: 3, Log2Step: 44, Height: 48},
					{Levels: 3, Log2Step: 27, Height: 17},
					{Levels: 3, Log2Step: 0, Height: 27},
				}
			}
			f.d.deployments.publish(key, snapshot)
			root := f.repo.publishedRoots[f.app.IApplicationAddress.Hex()+f.epoch.TournamentAddress.Hex()]
			root.Height, root.Log2Step = tc.height, tc.step
			adapter, err := f.factory.CreateTournamentAdapter(root.Address)
			require.NoError(t, err)
			contract := adapter.(*tournamentAdapterMock)
			contract.ExpectedCalls = nil
			descriptor := sentryRootDescriptor(f.app.TemplateHash)
			descriptor.Height, descriptor.Log2Stride = tc.height, tc.step
			contract.On("Descriptor", mock.Anything).Return(descriptor, nil).Maybe()

			plan, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
			require.NoError(t, err)
			if tc.unsupported {
				require.Nil(t, plan.call)
				require.Equal(t, sentryDeploymentRefused, plan.reason)
				contract.AssertNotCalled(t, "Descriptor", mock.Anything)
				return
			}
			require.NotNil(t, plan.call, plan.reason)
			require.Equal(t, sentryClaimCalldata(f.epoch.Index, *f.epoch.MachineHash), plan.call.Data)
		})
	}
}
