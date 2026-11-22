// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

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
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func foreclosedAppHelper(id int64, block uint64, consensus model.Consensus) *model.Application {
	txHash := common.HexToHash("0xdeadbeef")
	return &model.Application{
		ID:                   id,
		Name:                 "app",
		IApplicationAddress:  common.BigToAddress(big.NewInt(id)),
		ConsensusType:        consensus,
		Enabled:              true,
		Status:               model.ApplicationStatus_OK,
		ForecloseBlock:       block,
		ForecloseTransaction: &txHash,
		LastInputCheckBlock:  block,
	}
}

type foreclosureAdmissionRepository struct {
	*observationTestRepo
	filters []repository.ApplicationFilter
	mark    func(repository.ForeclosureRequest) (repository.ForeclosureResult, error)
}

func (r *foreclosureAdmissionRepository) ListApplicationsByID(
	ctx context.Context, filter repository.ApplicationFilter, after, through int64, limit uint64,
) ([]*model.Application, error) {
	r.filters = append(r.filters, filter)
	return r.observationTestRepo.ListApplicationsByID(ctx, filter, after, through, limit)
}

func (r *foreclosureAdmissionRepository) MarkForeclosedEpochs(
	_ context.Context, req repository.ForeclosureRequest,
) (repository.ForeclosureResult, error) {
	r.closureCalls = append(r.closureCalls, req)
	return r.mark(req)
}

func newForeclosureObserverFixture(t *testing.T, apps ...*model.Application) (
	*independentClaimObserver, *foreclosureAdmissionRepository, *bytes.Buffer,
) {
	t.Helper()
	observer, repo, chain, _ := observerFixture(t)
	repo.apps = apps
	combined := &foreclosureAdmissionRepository{observationTestRepo: repo}
	observer.repository = combined
	chain.scan = func(context.Context, *model.Application, uint64, *claimRead) (*claimScan, error) { return nil, nil }
	var output bytes.Buffer
	observer.logger = slog.New(slog.NewTextHandler(&output, nil))
	return observer, combined, &output
}

func TestForeclosureObserverUsesAuthorityAndQuorumSelection(t *testing.T) {
	auth := foreclosedAppHelper(1, 100, model.Consensus_Authority)
	quorum := foreclosedAppHelper(2, 100, model.Consensus_Quorum)
	quorum.Status = model.ApplicationStatus_Diverged
	o, repo, _ := newForeclosureObserverFixture(t, auth, quorum)
	repo.mark = func(repository.ForeclosureRequest) (repository.ForeclosureResult, error) {
		return repository.ForeclosureResult{}, nil
	}

	_, err := o.observe(t.Context(), 100)

	require.NoError(t, err)
	require.NotEmpty(t, repo.filters)
	for _, filter := range repo.filters {
		require.Equal(t, new(true), filter.Enabled)
		require.ElementsMatch(t, []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum}, filter.ConsensusTypes)
		require.Empty(t, filter.Statuses, "the repository admits the foreclosure flag using current application health")
	}
	require.Equal(t, []repository.ForeclosureRequest{
		{ApplicationID: auth.ID, ObservedBlock: 100}, {ApplicationID: quorum.ID, ObservedBlock: 100},
	}, repo.closureCalls)
	require.Zero(t, repo.statusCalls)
}

func TestForeclosureObserverContinuesAfterApplicationWriteError(t *testing.T) {
	app1 := foreclosedAppHelper(1, 100, model.Consensus_Authority)
	app2 := foreclosedAppHelper(2, 100, model.Consensus_Quorum)
	o, repo, output := newForeclosureObserverFixture(t, app1, app2)
	repo.mark = func(req repository.ForeclosureRequest) (repository.ForeclosureResult, error) {
		if req.ApplicationID == app1.ID {
			return repository.ForeclosureResult{}, errors.New("foreclosure write unavailable")
		}
		return repository.ForeclosureResult{Ready: true, Changed: 2, Block: 100}, nil
	}

	_, err := o.observe(t.Context(), 100)

	require.NoError(t, err)
	require.Len(t, repo.closureCalls, 2)
	require.Contains(t, output.String(), "foreclosure write unavailable")
	require.Contains(t, output.String(), "Marked unaccepted epochs foreclosed")
	require.Equal(t, model.ApplicationStatus_OK, app1.Status)
	require.Equal(t, model.ApplicationStatus_OK, app2.Status)
}

func TestForeclosureObserverAdmitsByCoverageIndependentlyOfDrain(t *testing.T) {
	for _, test := range []struct {
		name    string
		inputs  uint64
		facts   uint64
		ready   bool
		changed int64
	}{
		{name: "input backfill incomplete", inputs: 99, facts: 100},
		{name: "claim facts incomplete", inputs: 100, facts: 99},
		{name: "covered without eligible rows", inputs: 100, facts: 100, ready: true},
		{name: "covered overlap can be classified while its input drains", inputs: 100, facts: 100, ready: true, changed: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := foreclosedAppHelper(1, 100, model.Consensus_Authority)
			app.LastInputCheckBlock = test.inputs
			o, repo, output := newForeclosureObserverFixture(t, app)
			repo.mark = func(req repository.ForeclosureRequest) (repository.ForeclosureResult, error) {
				require.Equal(t, repository.ForeclosureRequest{ApplicationID: app.ID, ObservedBlock: 100}, req)
				return repository.ForeclosureResult{Block: 100, InputCoverage: test.inputs, ConsensusCoverage: test.facts,
					Ready: test.ready, Changed: test.changed}, nil
			}

			_, err := o.observe(t.Context(), 100)

			require.NoError(t, err)
			require.Len(t, repo.closureCalls, 1)
			if test.ready {
				require.NotContains(t, output.String(), "Waiting to classify foreclosed epochs")
			} else {
				require.Contains(t, output.String(), "Waiting to classify foreclosed epochs")
			}
			if test.changed > 0 {
				require.Contains(t, output.String(), "Marked unaccepted epochs foreclosed")
			} else {
				require.NotContains(t, output.String(), "Marked unaccepted epochs foreclosed")
			}
			require.Zero(t, repo.statusCalls)
		})
	}
}

func TestForeclosureObserverSkipsWithoutFinalizedObservationOfForeclosure(t *testing.T) {
	for _, test := range []struct {
		name   string
		policy model.DefaultBlock
		block  uint64
	}{
		{name: "no foreclosure", policy: model.DefaultBlock_Finalized},
		{name: model.DefaultBlock_Safe.Tag(), policy: model.DefaultBlock_Safe, block: 100},
		{name: model.DefaultBlock_Latest.Tag(), policy: model.DefaultBlock_Latest, block: 100},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := foreclosedAppHelper(1, test.block, model.Consensus_Authority)
			o, repo, logs := newForeclosureObserverFixture(t, app)
			o.policy = test.policy

			_, err := o.observe(t.Context(), 100)

			require.NoError(t, err)
			require.Empty(t, repo.closureCalls)
			_, err = o.observe(t.Context(), 100)
			require.NoError(t, err)
			if app.IsForeclosed() {
				require.Equal(t, 1, strings.Count(logs.String(), "cause=observation_policy"))
			} else {
				require.NotContains(t, logs.String(), "Waiting to classify foreclosed epochs")
			}
			require.Zero(t, repo.statusCalls)
		})
	}
}

func TestForeclosureWaitEndsWithNoRowsToFlag(t *testing.T) {
	app := foreclosedAppHelper(1, 100, model.Consensus_Authority)
	o, repo, logs := newForeclosureObserverFixture(t, app)
	state := &claimObservation{}
	repo.mark = func(repository.ForeclosureRequest) (repository.ForeclosureResult, error) {
		return repository.ForeclosureResult{WaitCause: repository.ForeclosureApplicationHealth,
			ApplicationStatus: model.ApplicationStatus_Corrupted, Block: 100}, nil
	}
	for range 2 {
		require.NoError(t, o.markForeclosed(t.Context(), app, state, 101))
	}
	require.Equal(t, 1, strings.Count(logs.String(), "cause=application_health"))
	require.Contains(t, logs.String(), "application_status=CORRUPTED")
	repo.mark = func(repository.ForeclosureRequest) (repository.ForeclosureResult, error) {
		return repository.ForeclosureResult{Ready: true, Block: 100, InputCoverage: 100, ConsensusCoverage: 100}, nil
	}
	for range 2 {
		require.NoError(t, o.markForeclosed(t.Context(), app, state, 101))
	}
	require.Equal(t, 1, strings.Count(logs.String(), "Foreclosed epoch classification is up to date"))
}
