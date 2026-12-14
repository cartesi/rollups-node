// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"cmp"
	"context"
	"errors"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/stretchr/testify/require"
)

const otherEpochCase = "other epoch"

func TestAcceptClaimUsesCurrentEpochIdentity(t *testing.T) {
	const (
		notVisibleCase = "not visible"
		readErrorCase  = "read error"
		writeErrorCase = "write error"
	)
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		for _, mode := range []string{claimPhaseAccepted, notVisibleCase, otherEpochCase, readErrorCase, writeErrorCase} {
			t.Run(consensus.String()+"/"+mode, func(t *testing.T) {
				observer, repo, chain, app := observerFixture(t)
				app.ConsensusType = consensus
				epoch := makeStagedEpoch(app, 3, 43)
				target := epoch.LastBlock
				if mode == otherEpochCase {
					target -= app.EpochLength
				}
				fact := observerFact(target, 43, *epoch.MachineHash, *epoch.TxBufferDataBlock)
				fact.Acceptance = &types.Log{BlockNumber: 45, TxHash: common.HexToHash("0xabc")}
				batch := observerBatch(50, fact)
				var readErr, writeErr error
				switch mode {
				case notVisibleCase:
					batch = observerBatch(50)
				case readErrorCase:
					readErr = errors.New("event provider unavailable")
				case writeErrorCase:
					writeErr = errors.New("database unavailable")
				}
				chain.scan = func(context.Context, *model.Application, uint64, *claimRead) (*claimScan, error) {
					return batch, readErr
				}
				writes := &acceptFactWriter{observationTestRepo: repo, err: writeErr}
				observer.repository = writes
				repo.epochs = map[uint64]*model.Epoch{epoch.Index: epoch}
				result := repository.EpochClaimResult{Status: model.EpochStatus_ClaimAccepted}
				var reconciles []repository.EpochClaimRequest
				repo.verdict = func(req repository.EpochClaimRequest) (repository.EpochClaimResult, error) {
					reconciles = append(reconciles, req)
					return result, nil
				}
				state := &claimObservation{pending: map[observedClaimKey]*pendingObservedClaim{}}

				_, err := observer.visit(t.Context(), app, state)

				switch mode {
				case readErrorCase, writeErrorCase:
					require.ErrorIs(t, err, cmp.Or(readErr, writeErr))
					require.Zero(t, repo.factCoverage[app.ID])
					require.Empty(t, reconciles)
				case claimPhaseAccepted:
					require.NoError(t, err)
					require.Len(t, reconciles, 1)
					require.Equal(t, epoch.Index, reconciles[0].Index)
					require.Equal(t, app.ID, reconciles[0].ApplicationID)
					require.Equal(t, &repository.EpochEvent{Block: 45, TransactionHash: fact.Acceptance.TxHash},
						repo.facts[app.ID][0].Acceptance)
				case notVisibleCase, otherEpochCase:
					require.NoError(t, err)
					require.Empty(t, reconciles)
				}
				require.Equal(t, model.ApplicationStatus_OK, app.Status)
			})
		}
	}
}

type acceptFactWriter struct {
	*observationTestRepo
	err error
}

func (r *acceptFactWriter) StoreClaimFacts(
	ctx context.Context, appID int64, from, through uint64, facts []repository.ClaimFact,
) error {
	if r.err != nil {
		return r.err
	}
	return r.observationTestRepo.StoreClaimFacts(ctx, appID, from, through, facts)
}

func TestConsensusAddressChangedOnAcceptedClaims(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	api.consensus = common.HexToAddress("0xbad")

	batch, err := chain.scanClaims(t.Context(), app, 0, nil, 0)

	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.ErrorContains(t, err, "differs from observed")
	require.Nil(t, batch)
	require.Empty(t, api.filters)
}

func TestAcceptStagedFrontRunner(t *testing.T) {
	s, backend, _, app, epoch := acceptDeliveryFixture(t)
	backend.claims[app.ID] = makeClaimStatus(claimStatusAccepted, epoch, 43)

	require.NoError(t, s.publisher.tick(t.Context()))
	require.Empty(t, backend.published, "the front-run acceptance makes our call obsolete")
	require.Nil(t, epoch.AcceptedAtBlock, "the publisher leaves acceptance facts to the observer")
}

func TestAcceptStagedBroadcastsWhenClaimStillStaged(t *testing.T) {
	s, backend, _, _, epoch := acceptDeliveryFixture(t)

	require.NoError(t, s.publisher.tick(t.Context()))

	require.Len(t, backend.published, 1)
	require.Equal(t, "acceptClaim", publishedClaimMethod(t, backend.published[0].Data()))
	require.Nil(t, epoch.AcceptedAtBlock, "publication does not create the acceptance fact")
}

func acceptDeliveryFixture(t *testing.T) (*Service, *deliveryBackend, *deliveryLookup, *model.Application, *model.Epoch) {
	t.Helper()
	s, backend, lookup := newDeliveryFixture(t)
	app, _ := queueDelivery(t, backend, lookup, 1)
	app.ClaimStagingPeriod = 5
	epoch := makeStagedEpoch(app, 3, 43)
	lookup.add(app, epoch)
	backend.claims[app.ID] = makeClaimStatus(claimStatusStaged, epoch, 43)
	return s, backend, lookup, app, epoch
}

func TestAcceptStagedFrontRunnerOutputsMismatchSetsDiverged(t *testing.T) {
	observer, repo, chain, app := observerFixture(t)
	app.ConsensusType = model.Consensus_Authority
	epoch := makeStagedEpoch(app, 3, 43)
	projectAcceptedEpoch(t, observer, repo, chain, app, epoch, true)
}

func TestAcceptStagedUnmodeledClaimStatusFailsClosed(t *testing.T) {
	s, backend, _, app, epoch := acceptDeliveryFixture(t)
	backend.claims[app.ID] = makeClaimStatus(3, epoch, 43)

	err := s.publisher.tick(t.Context())

	require.ErrorIs(t, err, txsender.ErrUnsupported)
	require.Empty(t, backend.published)
	require.Equal(t, model.ApplicationStatus_OK, app.Status)
}

func TestAcceptStagedForeclosesForeclosedApp(t *testing.T) {
	assertNoAcceptanceDuringForeclosure(t, claimStatusStaged)
}

func TestAcceptStagedForeclosesForeclosedAppOnUnstaged(t *testing.T) {
	assertNoAcceptanceDuringForeclosure(t, claimStatusUnstaged)
}

func assertNoAcceptanceDuringForeclosure(t *testing.T, claimStatus uint8) {
	t.Helper()
	s, backend, _, app, epoch := acceptDeliveryFixture(t)
	app.ForecloseBlock = backend.last
	backend.claims[app.ID] = makeClaimStatus(claimStatus, epoch, 43)

	_, decision, err := s.publisher.decide(t.Context(), latestDeliveryRef(backend.last),
		repository.ClaimWork{Application: app, Epoch: epoch}, false)

	require.NoError(t, err)
	require.Equal(t, txsender.Obsolete, decision)
	require.Empty(t, backend.claimReads)
	require.Empty(t, backend.published)
	require.Equal(t, model.ApplicationStatus_OK, app.Status)
	require.Equal(t, model.EpochStatus_ClaimStaged, epoch.Status)
}

func TestAcceptStagedPeriodNotElapsed(t *testing.T) {
	s, backend, _, app, epoch := acceptDeliveryFixture(t)
	app.ClaimStagingPeriod = 8 // at block 50, the stage at 43 is one block short

	_, decision, err := s.publisher.decide(t.Context(), latestDeliveryRef(backend.last),
		repository.ClaimWork{Application: app, Epoch: epoch}, false)

	require.NoError(t, err)
	require.Equal(t, txsender.ProtocolWait, decision)
	require.Empty(t, backend.published)
}

func TestAcceptStagedReaderMode(t *testing.T) {
	observer, repo, chain, app := observerFixture(t)
	app.ConsensusType = model.Consensus_Authority
	epoch := makeStagedEpoch(app, 3, 43)
	projectAcceptedEpoch(t, observer, repo, chain, app, epoch, false)
}

func TestAcceptanceDivergence_QuorumStaged(t *testing.T) {
	observer, repo, chain, app := observerFixture(t)
	app.ConsensusType = model.Consensus_Quorum
	epoch := makeStagedEpoch(app, 3, 43)
	projectAcceptedEpoch(t, observer, repo, chain, app, epoch, true)
}

func TestAcceptanceDivergence_QuorumComputed(t *testing.T) {
	observer, repo, chain, app := observerFixture(t)
	app.ConsensusType = model.Consensus_Quorum
	epoch := makeComputedEpoch(app, 3)
	projectAcceptedEpoch(t, observer, repo, chain, app, epoch, true)
}

func TestAcceptanceDivergence_AuthorityComputed(t *testing.T) {
	observer, repo, chain, app := observerFixture(t)
	app.ConsensusType = model.Consensus_Authority
	epoch := makeComputedEpoch(app, 3)
	projectAcceptedEpoch(t, observer, repo, chain, app, epoch, true)
}

func TestAcceptanceDivergence_AuthorityStaged(t *testing.T) {
	observer, repo, chain, app := observerFixture(t)
	app.ConsensusType = model.Consensus_Authority
	epoch := makeStagedEpoch(app, 3, 43)
	projectAcceptedEpoch(t, observer, repo, chain, app, epoch, true)
}

func TestAcceptanceDivergenceReaderMode_Quorum(t *testing.T) {
	observer, repo, chain, app := observerFixture(t)
	app.ConsensusType = model.Consensus_Quorum
	epoch := makeStagedEpoch(app, 3, 43)
	projectAcceptedEpoch(t, observer, repo, chain, app, epoch, true)
}

func projectAcceptedEpoch(t *testing.T, observer *independentClaimObserver, repo *observationTestRepo,
	chain *observationTestChain, app *model.Application, epoch *model.Epoch, mismatch bool,
) {
	t.Helper()
	outputs := *epoch.TxBufferDataBlock
	expected := model.EpochStatus_ClaimAccepted
	if mismatch {
		outputs = common.HexToHash("0xbad")
		expected = model.EpochStatus_ClaimLost
	}
	fact := observerFact(epoch.LastBlock, 43, *epoch.MachineHash, outputs)
	fact.Acceptance = &types.Log{BlockNumber: 45, TxHash: common.HexToHash("0xabc")}
	chain.scan = func(context.Context, *model.Application, uint64, *claimRead) (*claimScan, error) {
		return observerBatch(50, fact), nil
	}
	epoch.ChainMachineHash, epoch.ChainOutputsRoot = epoch.MachineHash, &outputs
	repo.epochs = map[uint64]*model.Epoch{epoch.Index: epoch}
	var requests []repository.EpochClaimRequest
	repo.verdict = func(req repository.EpochClaimRequest) (repository.EpochClaimResult, error) {
		requests = append(requests, req)
		require.Len(t, repo.facts[app.ID], 1, "acceptance is durable before verdict")
		recorded := repo.facts[app.ID][0]
		require.Equal(t, epoch.LastBlock, recorded.WindowEnd)
		require.Equal(t, outputs, recorded.Outputs)
		require.Equal(t, &repository.EpochEvent{Block: 45, TransactionHash: fact.Acceptance.TxHash}, recorded.Acceptance)
		return repository.EpochClaimResult{Status: expected, Changed: true, ApplicationDiverged: mismatch}, nil
	}

	_, err := observer.observe(t.Context(), 50)

	require.NoError(t, err)
	require.Len(t, requests, 1)
	require.Equal(t, app.ID, requests[0].ApplicationID)
	require.Equal(t, epoch.Index, requests[0].Index)
	require.EqualValues(t, 50, requests[0].ObservedBlock)
	require.EqualValues(t, 50, repo.factCoverage[app.ID])
	require.Zero(t, repo.statusCalls, "epoch loss and application status share the verdict write")
}
