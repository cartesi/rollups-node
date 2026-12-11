// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestPRTForeclosureClassifiesDuringExecutionStopAndDivergence(t *testing.T) {
	for _, status := range []model.ApplicationStatus{
		model.ApplicationStatus_OK, model.ApplicationStatus_MachineHalted, model.ApplicationStatus_Diverged,
	} {
		t.Run(status.String(), func(t *testing.T) {
			f := newDeliveryFixture(t)
			f.d.defaultBlock = model.DefaultBlock_Finalized
			f.app.Status = status
			f.app.ForecloseBlock = 100
			f.repo.publishedRoots = nil
			f.epoch.CalculatedOutputsRoot = nil
			f.epoch.Status = model.EpochStatus_Closed
			f.repo.On("ListEpochs", mock.Anything, f.app.Name, mock.Anything, mock.Anything, false).
				Return([]*model.Epoch{f.epoch}, uint64(1), nil).Once()
			f.repo.publishRoot(f.app, f.epoch, 100)
			root := f.repo.publishedRoots[f.app.IApplicationAddress.Hex()+f.epoch.TournamentAddress.Hex()]
			f.repo.storedTournaments = []*model.Tournament{root}
			expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(100), f.epoch)
			expectMarkForeclosed(f.repo.prtRepositoryMock, f.app, 100, 1,
				repository.ForeclosureResult{Ready: true, Block: 100, Changed: 1}, nil)
			require.NoError(t, f.d.observeApplication(t.Context(), f.app, observerFacts(100)))
			require.Equal(t, status, f.app.Status)
			require.Empty(t, f.backend.published)
			f.repo.AssertExpectations(t)
		})
	}
}

func TestPRTForeclosureRefusesDisabledFailedAndCorruptedApplications(t *testing.T) {
	for _, status := range []model.ApplicationStatus{
		model.ApplicationStatus_OK, model.ApplicationStatus_Failed, model.ApplicationStatus_Corrupted,
	} {
		t.Run(status.String(), func(t *testing.T) {
			f := newDeliveryFixture(t)
			f.d.defaultBlock = model.DefaultBlock_Finalized
			f.app.ForecloseBlock, f.app.Status = 100, status
			if status == model.ApplicationStatus_OK {
				f.app.Enabled = false
			} else {
				f.repo.On("ListEpochs", mock.Anything, f.app.Name, mock.Anything, mock.Anything, false).
					Return([]*model.Epoch{}, uint64(0), nil).Once()
				expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(100))
			}
			f.repo.publishedRoots = nil
			require.NoError(t, f.d.observeApplication(t.Context(), f.app, observerFacts(100)))
			f.repo.AssertNotCalled(t, "MarkForeclosedEpochs", mock.Anything, mock.Anything)
			require.Equal(t, status, f.app.Status)
			f.repo.AssertExpectations(t)
		})
	}
}

func TestPRTForeclosedStoppedPrefixCanStillReconcileAcceptance(t *testing.T) {
	f := newAcceptanceReceiptFixture(t)
	f.app.Status = model.ApplicationStatus_MachineHalted
	f.app.ForecloseBlock = 100
	f.expectReceipt()
	f.expectAcceptance()
	err := f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimAccepted, f.epoch.Status)
	require.Equal(t, model.ApplicationStatus_MachineHalted, f.app.Status)
}
