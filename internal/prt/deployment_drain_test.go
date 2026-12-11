// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestForeclosureRequiresCompatibleDeployment(t *testing.T) {
	for _, state := range []deploymentState{deploymentNone, deploymentGeneration} {
		t.Run(string(state), func(t *testing.T) {
			f := newDeliveryFixture(t)
			f.d.defaultBlock = model.DefaultBlock_Finalized
			f.app.ForecloseBlock = 100
			f.repo.publishedRoots = nil
			f.repo.On("ListEpochs", mock.Anything, f.app.Name, mock.Anything, mock.Anything, false).
				Return([]*model.Epoch{}, uint64(0), nil).Once()
			expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(100))
			setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, state)
			if state == deploymentNone {
				f.repo.measuredIdentity = nil
			}
			require.NoError(t, f.d.observeApplication(t.Context(), f.app, observerFacts(100)))
			f.repo.AssertNotCalled(t, "MarkForeclosedEpochs", mock.Anything, mock.Anything)
			require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
			f.repo.AssertExpectations(t)
		})
	}
}
