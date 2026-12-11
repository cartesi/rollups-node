// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/stretchr/testify/require"
)

const computedVisibilityPath = "computed"

func latestDeliveryRef(block uint64) txsender.BlockRef {
	return txsender.BlockRef{Number: block, Hash: deliveryHeader(block).Hash()}
}

func TestForeclosureWaitsForObservationAcrossClaimPaths(t *testing.T) {
	for _, status := range []model.EpochStatus{
		model.EpochStatus_ClaimComputed, model.EpochStatus_ClaimSubmitted, model.EpochStatus_ClaimStaged,
	} {
		t.Run(status.String(), func(t *testing.T) {
			s, backend, lookup := newDeliveryFixture(t)
			app, epoch := queueDelivery(t, backend, lookup, 1)
			app.ForecloseBlock = 105
			epoch.Status = status
			if status == model.EpochStatus_ClaimStaged {
				epoch.StagedAtBlock = new(uint64(101))
			}
			work := repository.ClaimWork{Application: app, Epoch: epoch}

			_, _, err := s.publisher.decide(t.Context(), latestDeliveryRef(100), work, true)
			require.ErrorIs(t, err, txsender.ErrInconclusive)
			_, decision, err := s.publisher.decide(t.Context(), latestDeliveryRef(105), work, true)
			require.NoError(t, err)
			require.Equal(t, txsender.Obsolete, decision)
			require.Empty(t, backend.callRefs, "saved foreclosure relative to the selected head determines the publication boundary")
			require.Empty(t, backend.published)
			require.Equal(t, status, epoch.Status)
		})
	}
}

func TestFutureForeclosureDoesNotBypassStagingVisibility(t *testing.T) {
	s, backend, lookup := newDeliveryFixture(t)
	app, epoch := queueDelivery(t, backend, lookup, 1)
	app.ForecloseBlock, epoch.StagedAtBlock = 107, new(uint64(105))
	epoch.Status = model.EpochStatus_ClaimStaged

	_, _, err := s.publisher.decide(t.Context(), latestDeliveryRef(100), repository.ClaimWork{Application: app, Epoch: epoch}, false)

	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.Empty(t, backend.claimReads)
	require.Empty(t, backend.callRefs)
}

func TestBulkForeclosureWaitsForClaimerView(t *testing.T) {
	app := foreclosedAppHelper(1, 105, model.Consensus_Authority)
	require.True(t, app.ForeclosureScanCaughtUp(), "reader catch-up is independent of Claimer view")
	observer, repo, output := newForeclosureObserverFixture(t, app)
	repo.mark = func(req repository.ForeclosureRequest) (repository.ForeclosureResult, error) {
		require.Equal(t, repository.ForeclosureRequest{ApplicationID: app.ID, ObservedBlock: 100}, req)
		return repository.ForeclosureResult{
			Block: 105, InputCoverage: 105, ConsensusCoverage: 105, WaitCause: repository.ForeclosureAheadOfObservation,
		}, nil
	}

	_, err := observer.observe(t.Context(), 100)

	require.NoError(t, err)
	require.Len(t, repo.closureCalls, 1)
	require.Contains(t, output.String(), "observed_head=100")
	require.NotContains(t, output.String(), "Marked unaccepted epochs foreclosed")
}

func TestForeclosureAtObservationBoundaryPreservesHealth(t *testing.T) {
	for _, health := range []model.ApplicationStatus{model.ApplicationStatus_OK, model.ApplicationStatus_Failed,
		model.ApplicationStatus_Diverged, model.ApplicationStatus_Corrupted} {
		t.Run(health.String(), func(t *testing.T) {
			app := foreclosedAppHelper(1, 105, model.Consensus_Authority)
			app.Status = health
			observer, repo, output := newForeclosureObserverFixture(t, app)
			admitted := health == model.ApplicationStatus_OK || health == model.ApplicationStatus_Diverged
			repo.mark = func(req repository.ForeclosureRequest) (repository.ForeclosureResult, error) {
				require.Equal(t, repository.ForeclosureRequest{ApplicationID: app.ID, ObservedBlock: 105}, req)
				result := repository.ForeclosureResult{Ready: admitted, Block: 105, InputCoverage: 105, ConsensusCoverage: 105}
				if admitted {
					result.Changed = 3
				}
				return result, nil
			}

			_, err := observer.observe(t.Context(), 105)

			require.NoError(t, err)
			require.Len(t, repo.closureCalls, 1)
			require.Equal(t, health, app.Status)
			require.Zero(t, repo.statusCalls)
			if admitted {
				require.Contains(t, output.String(), "Marked unaccepted epochs foreclosed")
			} else {
				require.NotContains(t, output.String(), "Marked unaccepted epochs foreclosed")
			}
		})
	}
}

func TestPreAcceptUnstagedContradictionRequiresVisibleStagingBlock(t *testing.T) {
	s, backend, lookup := newDeliveryFixture(t)
	app, epoch := queueDelivery(t, backend, lookup, 1)
	app.ClaimStagingPeriod = 0
	epoch.Status, epoch.StagedAtBlock = model.EpochStatus_ClaimStaged, new(uint64(50))
	work := repository.ClaimWork{Application: app, Epoch: epoch}

	_, _, err := s.publisher.decide(t.Context(), latestDeliveryRef(49), work, false)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.Empty(t, backend.claimReads)

	_, _, err = s.publisher.decide(t.Context(), latestDeliveryRef(50), work, false)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.ErrorContains(t, err, "UNSTAGED")
	require.Equal(t, []uint64{epoch.LastBlock}, backend.claimReads)
	require.Empty(t, backend.published)
	require.Equal(t, model.ApplicationStatus_OK, app.Status)
	require.Equal(t, model.EpochStatus_ClaimStaged, epoch.Status)
}

func TestForeclosureObservationWaitRetainsHeldTransaction(t *testing.T) {
	s, backend, lookup := newDeliveryFixture(t)
	app, _ := queueDelivery(t, backend, lookup, 1)
	require.NoError(t, s.publisher.tick(t.Context()))
	require.Len(t, backend.published, 1)
	// Another service observes foreclosure beyond the publishing RPC's latest block.
	app.ForecloseBlock = backend.last + 5

	require.ErrorIs(t, s.publisher.tick(t.Context()), txsender.ErrInconclusive)
	require.Len(t, backend.published, 1, "a lagged RPC view must retain the signed transaction")
}
