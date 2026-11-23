// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestForeclosureSetUpdateRetriesWithoutRepeatingSuccessNotice(t *testing.T) {
	s, repo := newPRTServiceMock()
	s.defaultBlock = model.DefaultBlock_Finalized
	app := prtForeclosedApp(1, 100)
	var logs bytes.Buffer
	s.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	result := repository.ForeclosureResult{Ready: true, Block: 100, Changed: 2, TransactionHash: app.ForecloseTransaction}
	mock.InOrder(
		expectMarkForeclosed(repo, app, 100, repository.ForeclosureResult{}, repository.ErrLockTimeout),
		expectMarkForeclosed(repo, app, 101, result, nil),
		expectMarkForeclosed(repo, app, 102, repository.ForeclosureResult{Ready: true, Block: 100}, nil),
	)
	require.ErrorIs(t, s.markForeclosedEpochs(t.Context(), app, 100, fixtureAdmission(app)), repository.ErrLockTimeout)
	require.Empty(t, logs.String())
	require.NoError(t, s.markForeclosedEpochs(t.Context(), app, 101, fixtureAdmission(app)))
	require.NoError(t, s.markForeclosedEpochs(t.Context(), app, 102, fixtureAdmission(app)))
	require.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("Marked unaccepted epochs foreclosed")))
	require.Contains(t, logs.String(), "epochs=2")
	require.Contains(t, logs.String(), "foreclose_block=100")
	repo.AssertExpectations(t)
}

func TestForeclosureSetUpdateRequiresFinalizedPolicy(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Safe, model.DefaultBlock_Latest} {
		t.Run(string(policy), func(t *testing.T) {
			s, repo := newPRTServiceMock()
			s.defaultBlock = policy
			app := prtForeclosedApp(1, 100)
			require.NoError(t, s.markForeclosedEpochs(t.Context(), app, 100, fixtureAdmission(app)))
			repo.AssertNotCalled(t, "MarkForeclosedEpochs", mock.Anything, mock.Anything)
		})
	}
}
