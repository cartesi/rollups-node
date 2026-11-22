// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"context"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"

	"github.com/ethereum/go-ethereum/common"

	"github.com/stretchr/testify/require"
)

func TestStageByObservation(t *testing.T) {
	observer, repo, chain, app := observerFixture(t)
	epoch := makeSubmittedEpoch(app, 3)
	fact := observerFact(epoch.LastBlock, 43, *epoch.MachineHash, *epoch.TxBufferDataBlock)
	chain.scan = func(context.Context, *model.Application, uint64, *claimRead) (*claimScan, error) {
		return observerBatch(50, fact), nil
	}
	repo.epochs = map[uint64]*model.Epoch{epoch.Index: epoch}
	repo.verdict = func(req repository.EpochClaimRequest) (repository.EpochClaimResult, error) {
		require.Equal(t, app.ID, req.ApplicationID)
		require.Equal(t, epoch.Index, req.Index)
		require.EqualValues(t, 50, req.ObservedBlock)
		require.Equal(t, []repository.ClaimFact{{
			WindowEnd: epoch.LastBlock, Machine: *epoch.MachineHash, Outputs: *epoch.TxBufferDataBlock,
			Stage: &repository.EpochEvent{Block: 43, TransactionHash: fact.Stage.TxHash},
		}}, repo.facts[app.ID], "stage facts must be published before comparison")
		return repository.EpochClaimResult{Status: model.EpochStatus_ClaimStaged, Changed: true}, nil
	}

	_, err := observer.observe(t.Context(), 50)

	require.NoError(t, err)
	require.EqualValues(t, 50, repo.factCoverage[app.ID])
	require.EqualValues(t, 50, repo.safe[app.ID])
	require.Empty(t, observer.apps[app.ID].pending)
}

func TestStageForeclosesSubmittedForeclosedApp(t *testing.T) {
	app := foreclosedAppHelper(1, 50, model.Consensus_Authority)
	epoch := makeSubmittedEpoch(app, 3)
	observer, repo, output := newForeclosureObserverFixture(t, app)
	repo.epochs = map[uint64]*model.Epoch{epoch.Index: epoch}
	repo.mark = func(req repository.ForeclosureRequest) (repository.ForeclosureResult, error) {
		require.Equal(t, repository.ForeclosureRequest{ApplicationID: app.ID, ObservedBlock: 50}, req)
		return repository.ForeclosureResult{Ready: true, Changed: 1, Block: 50}, nil
	}

	_, err := observer.observe(t.Context(), 50)

	require.NoError(t, err)
	require.Len(t, repo.closureCalls, 1)
	require.Contains(t, output.String(), "Marked unaccepted epochs foreclosed")
	require.Equal(t, model.EpochStatus_ClaimSubmitted, epoch.Status)
	require.Zero(t, repo.statusCalls)
}

func TestStagingDivergence_Quorum(t *testing.T) {
	assertStagingDivergence(t, model.Consensus_Quorum)
}

func TestStagingDivergence_Authority(t *testing.T) {
	assertStagingDivergence(t, model.Consensus_Authority)
}

func TestStagingWithoutLocalProofKeepsFactAndWaitsForComparison(t *testing.T) {
	observer, repo, chain, app := observerFixture(t)
	epoch := makeSubmittedEpoch(app, 3)
	fact := observerFact(epoch.LastBlock, 43, *epoch.MachineHash, *epoch.TxBufferDataBlock)
	epoch.MachineHash, epoch.CalculatedOutputsRoot = nil, nil
	repo.epochs = map[uint64]*model.Epoch{epoch.Index: epoch}
	chain.scan = func(context.Context, *model.Application, uint64, *claimRead) (*claimScan, error) {
		return observerBatch(50, fact), nil
	}
	repo.verdict = func(repository.EpochClaimRequest) (repository.EpochClaimResult, error) {
		t.Fatal("comparison ran while waiting for the local epoch result")
		return repository.EpochClaimResult{}, nil
	}

	_, err := observer.observe(t.Context(), 50)

	require.NoError(t, err)
	require.EqualValues(t, 50, repo.factCoverage[app.ID])
	require.Len(t, repo.facts[app.ID], 1)
	require.Contains(t, observer.apps[app.ID].pending, fact.Key)
	require.Equal(t, model.ApplicationStatus_OK, app.Status)
	require.Zero(t, repo.statusCalls)
}

func TestStagingDivergenceReaderMode_Quorum(t *testing.T) {
	// The standalone observer has no publisher or submitter dependency.
	assertStagingDivergence(t, model.Consensus_Quorum)
}

func assertStagingDivergence(t *testing.T, consensus model.Consensus) {
	t.Helper()
	observer, repo, chain, app := observerFixture(t)
	app.ConsensusType = consensus
	epoch := makeSubmittedEpoch(app, 3)
	foreignMachine := common.HexToHash("0xfeed")
	fact := observerFact(epoch.LastBlock, 43, foreignMachine, *epoch.TxBufferDataBlock)
	epoch.ChainMachineHash, epoch.ChainOutputsRoot = &foreignMachine, epoch.TxBufferDataBlock
	repo.epochs = map[uint64]*model.Epoch{epoch.Index: epoch}
	chain.scan = func(context.Context, *model.Application, uint64, *claimRead) (*claimScan, error) {
		return observerBatch(50, fact), nil
	}
	var verdicts []repository.EpochClaimRequest
	repo.verdict = func(req repository.EpochClaimRequest) (repository.EpochClaimResult, error) {
		verdicts = append(verdicts, req)
		return repository.EpochClaimResult{Status: model.EpochStatus_ClaimLost, Changed: true, ApplicationDiverged: true}, nil
	}

	_, err := observer.observe(t.Context(), 50)

	require.NoError(t, err)
	require.Len(t, verdicts, 1)
	require.Equal(t, app.ID, verdicts[0].ApplicationID)
	require.Equal(t, epoch.Index, verdicts[0].Index)
	require.Contains(t, verdicts[0].Reason, "different on-chain result")
	require.Equal(t, foreignMachine, repo.facts[app.ID][0].Machine)
	require.Empty(t, observer.apps[app.ID].pending)
	require.Zero(t, repo.statusCalls, "the repository verdict commits loss and divergence together")
}
