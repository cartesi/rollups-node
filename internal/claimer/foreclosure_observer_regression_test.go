// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/stretchr/testify/require"
)

func TestForeclosureObserverDoesNotAnnounceFailedWrite(t *testing.T) {
	app := foreclosedAppHelper(1, 105, model.Consensus_Authority)
	observer, repo, output := newForeclosureObserverFixture(t, app)
	repo.mark = func(req repository.ForeclosureRequest) (repository.ForeclosureResult, error) {
		require.Equal(t, repository.ForeclosureRequest{ApplicationID: app.ID, ObservedBlock: 105}, req)
		return repository.ForeclosureResult{Ready: true, Changed: 1}, repository.ErrNoUpdate
	}

	err := observer.markForeclosed(t.Context(), app, &claimObservation{}, 105)

	require.ErrorIs(t, err, repository.ErrNoUpdate)
	require.NotContains(t, output.String(), "Marked unaccepted epochs foreclosed")
	require.Equal(t, model.ApplicationStatus_OK, app.Status)
	require.Zero(t, repo.statusCalls)
}
