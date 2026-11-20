// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// storeTemplateAtYield stores a small machine at a manual yield. The mark byte
// at the start of RAM gives images with the same yield different roots.
func storeTemplateAtYield(t *testing.T, reason emulator.CmioYieldReason, mark byte) (string, common.Hash) {
	t.Helper()
	const ramStart = uint64(0x80000000)
	local, err := emulator.CreateMachine(`{"ram":{"length":4096},"cmio":{"rx_buffer":{},"tx_buffer":{}}}`, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, local.Destroy()); local.Delete() })
	yield := emulator.HtifDeviceYield<<emulator.HtifDeviceShift |
		uint64(emulator.YieldManual)<<emulator.HtifCommandShift | uint64(reason)<<emulator.HtifReasonShift | machine.HashSize
	require.NoError(t, local.WriteReg(emulator.REG_IFLAGS_Y, 1))
	require.NoError(t, local.WriteReg(emulator.REG_HTIF_TOHOST, yield))
	require.NoError(t, local.WriteMemory(ramStart, []byte{mark}))
	root, err := local.GetRootHash()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "template")
	require.NoError(t, local.Store(path))
	return path, common.Hash(root)
}

// Two local images stop at a rejected yield, and the registered template hash is
// the root of one of them. The template load of each image decides the stored
// reason of FAILED: only the registered template gets the guardian instruction.
// Without the hash check, the node cannot tell the two images apart: an invalid
// yield gives a local cause, and a different image at an accepted yield loads.
func TestTemplateRootDecidesBoundaryGuidance(t *testing.T) {
	registeredPath, registered := storeTemplateAtYield(t, emulator.ManualYieldReasonRejected, 1)
	otherPath, other := storeTemplateAtYield(t, emulator.ManualYieldReasonRejected, 2)
	acceptedPath, accepted := storeTemplateAtYield(t, emulator.ManualYieldReasonAccepted, 3)
	require.NotEqual(t, registered, other)
	require.NotEqual(t, registered, accepted)

	const failedLoad = `level=ERROR msg="Failed to create machine instance"`
	guardian := []string{"No true epoch result can be accepted", "guardian", "foreclose"}
	for _, tc := range []struct {
		name    string
		path    string
		check   bool
		reason  []string // nil when the template loads
		absent  []string
		logLine string
	}{
		{
			name: "registered template", path: registeredPath, check: true,
			reason: append([]string{"template must wait at a manual RX_ACCEPTED yield", machine.ErrRejected.Error()}, guardian...),
		},
		{
			name: "different image", path: otherPath, check: true,
			reason:  []string{"machine hash mismatch: expected " + registered.Hex() + ", got " + other.Hex()},
			absent:  append([]string{"RX_ACCEPTED", machine.ErrRejected.Error()}, guardian...),
			logLine: `level=ERROR msg="Machine hash mismatch"`,
		},
		{
			name: "unchecked image", path: registeredPath, check: false,
			reason: []string{
				"local template image must wait at a manual RX_ACCEPTED yield",
				"The machine hash check is disabled", machine.ErrRejected.Error(),
			},
			absent: guardian,
		},
		{name: "unchecked different image at an accepted yield", path: acceptedPath, check: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := machine.DefaultConfig(tc.path).ExecutionParameters
			params.MaxConcurrentInspects = 1
			app := &model.Application{
				ID: 1, Name: "template-root", IApplicationAddress: common.HexToAddress("0x123"),
				Enabled: true, Status: model.ApplicationStatus_OK, ConsensusType: model.Consensus_Authority,
				TemplateURI: tc.path, TemplateHash: registered, ExecutionParameters: params,
			}
			repo := &MockMachineRepository{}
			repo.On("ListApplications", mock.Anything, repository.ExecutableApplicationsFilter(), repository.Pagination{}, false).
				Return([]*model.Application{app}, uint64(1), nil).Once()
			repo.On("ListApplications", mock.Anything, foreclosedMachineDrainFilter(), repository.Pagination{}, false).
				Return([]*model.Application{}, uint64(0), nil).Once()
			var reason *string
			if tc.reason != nil {
				repo.On("UpdateApplicationStatus", mock.Anything, app.ID, model.ApplicationStatus_Failed, mock.Anything).
					Run(func(args mock.Arguments) { reason = args.Get(3).(*string) }).Return(nil).Once()
			}
			var output bytes.Buffer
			manager := newTestMachineManager(repo, captureLogger(&output), tc.check, 10)
			t.Cleanup(manager.Close)

			require.NoError(t, manager.UpdateMachines(t.Context(), nil))
			repo.AssertExpectations(t)
			if tc.reason == nil {
				require.True(t, manager.HasMachine(app.ID))
				require.Equal(t, model.ApplicationStatus_OK, app.Status)
				require.NotContains(t, output.String(), "level=ERROR")
				return
			}
			require.False(t, manager.HasMachine(app.ID))
			require.Equal(t, model.ApplicationStatus_Failed, app.Status)
			require.NotNil(t, reason)
			require.Contains(t, output.String(), failedLoad)
			if tc.logLine != "" {
				require.Contains(t, output.String(), tc.logLine)
			}
			for _, message := range tc.reason {
				require.Contains(t, *reason, message)
				require.Contains(t, output.String(), message)
			}
			for _, message := range tc.absent {
				require.NotContains(t, *reason, message)
				require.NotContains(t, output.String(), message)
			}
		})
	}
}
