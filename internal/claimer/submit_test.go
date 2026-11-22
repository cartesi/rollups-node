// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"strconv"
	"strings"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/iconsensus"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/stretchr/testify/require"
)

func TestSubmitFirstClaim(t *testing.T) {
	s, backend, lookup := newDeliveryFixture(t)
	app, _ := deliveryApplication(1, model.Consensus_Authority)
	epoch := makeComputedEpoch(app, 0)
	lookup.add(app, epoch)
	backend.apps[app.IApplicationAddress] = app

	require.NoError(t, s.publisher.tick(t.Context()))

	require.Len(t, backend.published, 1)
	require.Equal(t, claimSubmitMethod, publishedClaimMethod(t, backend.published[0].Data()))
	require.Nil(t, epoch.SubmittedAtBlock)
}

func TestSubmitClaimRejectsIncompletePersistedStateProofBeforeBroadcast(t *testing.T) {
	s, backend, lookup := newDeliveryFixture(t)
	_, epoch := queueDelivery(t, backend, lookup, 1)
	epoch.HtifTohostProof = nil

	require.ErrorIs(t, s.publisher.tick(t.Context()), model.ErrIncompleteStateProof)
	require.Empty(t, backend.published)
}

func TestSubmitClaimForeclosesUnstagedForeclosedApp(t *testing.T) {
	s, backend, lookup := newDeliveryFixture(t)
	app, epoch := queueDelivery(t, backend, lookup, 1)
	app.ForecloseBlock = backend.last

	_, state, err := s.publisher.decide(t.Context(), latestDeliveryRef(backend.last),
		repository.ClaimWork{Application: app, Epoch: epoch}, false)

	require.NoError(t, err)
	require.Equal(t, txsender.Obsolete, state)
	require.Empty(t, backend.claimReads)
	require.Empty(t, backend.published)
	require.Equal(t, model.EpochStatus_ClaimComputed, epoch.Status)
}

func TestSubmitClaimForeclosesUnstagedForeclosedAppWhenSubmissionDisabled(t *testing.T) {
	app := foreclosedAppHelper(1, 50, model.Consensus_Authority)
	epoch := makeComputedEpoch(app, 3)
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
	require.Equal(t, model.EpochStatus_ClaimComputed, epoch.Status)
}

func TestSubmitClaimReconcilesAcceptedForForeclosedApp(t *testing.T) {
	observer, repo, chain, app := observerFixture(t)
	app.ForecloseBlock = 50
	projectAcceptedEpoch(t, observer, repo, chain, app, makeSubmittedEpoch(app, 3), false)
	require.Equal(t, []repository.ForeclosureRequest{{ApplicationID: app.ID, ObservedBlock: 50}}, repo.closureCalls)
}

func TestSubmitClaimReconcilesStagedBeforeBroadcast(t *testing.T) {
	s, backend, lookup, app, epoch := acceptDeliveryFixture(t)
	epoch = makeComputedEpoch(app, epoch.Index)
	lookup.add(app, epoch)

	candidate, state, err := s.publisher.decide(t.Context(), latestDeliveryRef(backend.last),
		repository.ClaimWork{Application: app, Epoch: epoch}, false)

	require.NoError(t, err)
	require.Equal(t, txsender.Useful, state)
	require.Equal(t, acceptClaimKind, candidate.action.Kind)
	require.Empty(t, backend.published)
	require.Nil(t, epoch.StagedAtBlock)
}

func TestReconcileBeforeSubmitAcceptedOutputsMismatchSetsDiverged(t *testing.T) {
	observer, repo, chain, app := observerFixture(t)
	projectAcceptedEpoch(t, observer, repo, chain, app, makeComputedEpoch(app, 3), true)
}

func TestSubmitClaimWithAntecessor(t *testing.T) {
	assertSubmissionWithPredecessor(t, model.EpochStatus_ClaimAccepted, true)
}

func TestSubmitClaimWithAcceptedAntecessorWithoutClaimTransactionHash(t *testing.T) {
	assertSubmissionWithPredecessor(t, model.EpochStatus_ClaimAccepted, false)
}

func TestPlanSubmitClaimWithStagedAntecessor(t *testing.T) {
	assertSubmissionWithPredecessor(t, model.EpochStatus_ClaimStaged, true)
}

func assertSubmissionWithPredecessor(t *testing.T, status model.EpochStatus, locator bool) {
	t.Helper()
	s, backend, lookup := newDeliveryFixture(t)
	app, epoch := queueDelivery(t, backend, lookup, 1)
	previous := makeEpoch(app.ID, status, epoch.Index-1)
	if !locator {
		previous.AcceptedTransactionHash = nil
	}
	lookup.add(app, previous)
	candidate, state, err := s.publisher.decide(t.Context(), latestDeliveryRef(backend.last),
		repository.ClaimWork{Application: app, Epoch: epoch}, false)
	require.NoError(t, err)
	require.Equal(t, txsender.Useful, state)
	require.True(t, isClaimSubmission(candidate.action.Kind))
	require.Equal(t, epoch.Index, candidate.action.Epoch)
	require.Equal(t, status, previous.Status)
	require.Nil(t, epoch.SubmittedAtBlock)
	require.Empty(t, backend.published)
}

func TestSkipSubmitFirstClaim(t *testing.T) {
	assertReadOnlyLeavesUnstagedClaimPending(t, false)
}

func TestSkipSubmitClaimWithAntecessor(t *testing.T) {
	assertReadOnlyLeavesUnstagedClaimPending(t, true)
}

func assertReadOnlyLeavesUnstagedClaimPending(t *testing.T, previous bool) {
	t.Helper()
	observer, repo, chain, app := observerFixture(t)
	index := uint64(0)
	repo.epochs = map[uint64]*model.Epoch{}
	if previous {
		index = 3
		repo.epochs[2] = makeAcceptedEpoch(app, 2)
	}
	epoch := makeComputedEpoch(app, index)
	repo.epochs[epoch.Index] = epoch
	chain.scan = func(context.Context, *model.Application, uint64, *claimRead) (*claimScan, error) {
		return observerBatch(50), nil
	}

	_, err := observer.observe(t.Context(), 50)

	require.NoError(t, err)
	require.Empty(t, repo.facts[app.ID])
	require.EqualValues(t, 50, repo.factCoverage[app.ID])
	require.Nil(t, epoch.SubmittedAtBlock)
}

func TestUpdateFirstClaim(t *testing.T) {
	assertAuthorityStageProvidesSubmission(t, 0)
}

func TestUpdateClaimWithAntecessor(t *testing.T) {
	assertAuthorityStageProvidesSubmission(t, 3)
}

type submissionWriteProbe struct {
	*observationTestRepo
	save func(int64, uint64, repository.EpochEvent) error
}

func (r *submissionWriteProbe) StoreEpochSubmission(
	_ context.Context, appID int64, index uint64, event repository.EpochEvent, _ *repository.DeploymentAssessment,
) error {
	return r.save(appID, index, event)
}

func assertAuthorityStageProvidesSubmission(t *testing.T, index uint64) {
	t.Helper()
	observer, repo, _, app := observerFixture(t)
	app.ConsensusType = model.Consensus_Authority
	epoch := makeComputedEpoch(app, index)
	stage := repository.EpochEvent{Block: 43, TransactionHash: common.HexToHash("0x4321")}
	epoch.ChainMachineHash, epoch.ChainOutputsRoot = epoch.MachineHash, epoch.TxBufferDataBlock
	epoch.StagedAtBlock, epoch.StagedTransactionHash = &stage.Block, &stage.TransactionHash
	expectedStatus := model.EpochStatus_ClaimStaged
	calls := 0
	observer.repository = &submissionWriteProbe{observationTestRepo: repo,
		save: func(appID int64, gotIndex uint64, event repository.EpochEvent) error {
			require.Equal(t, app.ID, appID)
			require.Equal(t, epoch.Index, gotIndex)
			require.Equal(t, stage, event)
			return nil
		}}
	repo.verdict = func(repository.EpochClaimRequest) (repository.EpochClaimResult, error) {
		calls++
		if calls == 1 {
			return repository.EpochClaimResult{Status: epoch.Status}, nil
		}
		return repository.EpochClaimResult{Status: expectedStatus, Changed: true}, nil
	}

	result, err := observer.observeEpoch(t.Context(), app, epoch, &claimObservation{}, observerBatch(50).Read.At)

	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Equal(t, expectedStatus, result.Status)
	require.Equal(t, &stage.Block, epoch.SubmittedAtBlock)
}

func TestQuorumSubmittedEventsIgnoresForeignDifferentOutputsAndUpdatesMatchingEvent(t *testing.T) {
	chain, history, app, epoch := newQuorumVoteFixture(t)
	var output bytes.Buffer
	chain.logger = slog.New(slog.NewJSONHandler(&output, nil))
	epoch.MachineStopped = true
	history.logs = []types.Log{
		makeVoteLog(t, history, epoch, common.HexToHash("0xa"), *epoch.MachineHash, common.HexToHash("0xbad"), 0),
		makeVoteLog(t, history, epoch, common.HexToHash("0xb"), *epoch.MachineHash, *epoch.TxBufferDataBlock, 1),
		makeVoteLog(t, history, epoch, common.HexToHash("0xc"), *epoch.MachineHash, *epoch.TxBufferDataBlock, 2),
	}
	history.count = 3

	first, err := chain.firstEqualVote(t.Context(), app, epoch, epoch.LastBlock+1, chain.observed)

	require.NoError(t, err)
	require.Equal(t, &repository.EpochEvent{Block: epoch.LastBlock + 1, TransactionHash: history.logs[1].TxHash}, first)
	require.Contains(t, output.String(), `"condition":"quorum_different_claim_voted"`)
	require.Contains(t, output.String(), history.logs[0].TxHash.Hex())
	require.Contains(t, output.String(), "The true epoch result cannot be accepted.")
}

func TestQuorumCertifiesOwnSignerAlertWithoutWritingVerdict(t *testing.T) {
	chain, history, app, epoch := newQuorumVoteFixture(t)
	var logs bytes.Buffer
	chain.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	signer := &captureSigningDeadline{}
	chain.txOptsFactory = signer
	topic := common.BytesToHash(signer.From().Bytes())
	votedOutputs := common.HexToHash("0xbad")
	history.logs = []types.Log{
		makeVoteLog(t, history, epoch, topic, *epoch.MachineHash, votedOutputs, 0),
	}
	history.count = 1
	equal, err := chain.firstEqualVote(t.Context(), app, epoch, epoch.LastBlock+1, chain.observed)
	require.NoError(t, err)
	require.Nil(t, equal)
	require.Contains(t, logs.String(), `"condition":"quorum_own_signer_voted_different_claim"`)
	require.Contains(t, logs.String(), `"voted_machine_hash":"`+epoch.MachineHash.Hex()+`"`)
	require.Contains(t, logs.String(), `"voted_outputs_root":"`+votedOutputs.Hex()+`"`)
	require.Contains(t, logs.String(), `"vote_block":`+strconv.FormatUint(history.logs[0].BlockNumber, 10))
	require.Contains(t, logs.String(), `"vote_tx":"`+history.logs[0].TxHash.Hex()+`"`)
	require.Equal(t, model.ApplicationStatus_OK, app.Status)
}

func TestQuorumDifferentOutputSubmittedEventStillSubmitsLocalClaim(t *testing.T) {
	assertQuorumVoteAndLiveSubmission(t, false, true, false)
}

func TestQuorumForeignMatchingSubmittedEventStillSubmitsLocalClaim(t *testing.T) {
	assertQuorumVoteAndLiveSubmission(t, true, true, false)
}

func TestQuorumReaderModeRecordsForeignMatchingSubmittedEvent(t *testing.T) {
	chain, history, app, epoch := newQuorumVoteFixture(t)
	history.logs = []types.Log{makeVoteLog(t, history, epoch, common.HexToHash("0xa"), *epoch.MachineHash, *epoch.TxBufferDataBlock, 0)}
	history.count = 1
	observer, repo, _, _ := observerFixture(t)
	observer.blockchain = chain
	calls := 0
	observer.repository = &submissionWriteProbe{observationTestRepo: repo,
		save: func(appID int64, index uint64, event repository.EpochEvent) error {
			require.Equal(t, app.ID, appID)
			require.Equal(t, epoch.Index, index)
			require.Equal(t, repository.EpochEvent{Block: epoch.LastBlock + 1, TransactionHash: history.logs[0].TxHash}, event)
			calls++
			return nil
		}}
	repo.verdict = func(repository.EpochClaimRequest) (repository.EpochClaimResult, error) {
		return repository.EpochClaimResult{Status: model.EpochStatus_ClaimSubmitted}, nil
	}

	_, err := observer.observeEpoch(t.Context(), app, epoch, &claimObservation{}, chain.observed)

	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Equal(t, new(epoch.LastBlock+1), epoch.SubmittedAtBlock)
}

func TestQuorumSubmittedEventsIgnoresForeignAdversarialProofAndSubmitsLocalClaim(t *testing.T) {
	assertQuorumVoteAndLiveSubmission(t, true, false, false)
}

func TestQuorumOwnDifferentVotePreventsDuplicateVote(t *testing.T) {
	assertQuorumVoteAndLiveSubmission(t, true, false, true)
}

func TestQuorumPublisherReportsDifferentOwnVoteAfterPeerSubmission(t *testing.T) {
	for _, matching := range []bool{false, true} {
		name := "different"
		if matching {
			name = "equal"
		}
		t.Run(name, func(t *testing.T) {
			service, backend, lookup := newDeliveryFixture(t)
			app, epoch := deliveryApplication(1, model.Consensus_Quorum)
			epoch.Status = model.EpochStatus_ClaimSubmitted
			epoch.SubmittedAtBlock = new(epoch.LastBlock + 1) // The observer recorded a peer's equal vote.
			epoch.SubmittedTransactionHash = new(common.HexToHash("0xcafe"))
			lookup.add(app, epoch)
			backend.apps[app.IApplicationAddress] = app
			backend.voted, backend.matchingVote = true, matching
			var logs bytes.Buffer
			service.publisher.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			at := latestDeliveryRef(backend.last)
			backend.matchingVoteErr = errors.New("temporary vote lookup failure")
			_, state, err := service.publisher.decide(t.Context(), at, repository.ClaimWork{Application: app, Epoch: epoch}, false)
			require.NoError(t, err)
			require.Equal(t, txsender.Obsolete, state)
			require.Contains(t, logs.String(), "temporary vote lookup failure")
			require.NotContains(t, logs.String(), ownSignerDifferentVoteCondition)
			backend.matchingVoteErr = nil
			for range 2 {
				_, state, err := service.publisher.decide(t.Context(), at,
					repository.ClaimWork{Application: app, Epoch: epoch}, false)
				require.NoError(t, err)
				require.Equal(t, txsender.Obsolete, state)
			}
			for _, ref := range backend.callRefs {
				require.Equal(t, at, ref)
			}
			count := strings.Count(logs.String(), ownSignerDifferentVoteCondition)
			if matching {
				require.Zero(t, count)
			} else {
				require.Equal(t, 1, count)
				require.Contains(t, logs.String(), `"epoch_index":3`)
				require.Contains(t, logs.String(), `"source":"publication"`)
				address := strings.ToLower(app.IConsensusAddress.Hex())
				require.Contains(t, strings.ToLower(logs.String()), `"consensus_address":"`+address+`"`)
				require.Contains(t, logs.String(), at.Hash.Hex())
				require.NotContains(t, logs.String(), `"voted_machine_hash":`)
				require.NotContains(t, logs.String(), `"voted_outputs_root":`)
				require.NotContains(t, logs.String(), `"vote_block":`)
				require.NotContains(t, logs.String(), `"vote_tx":`)
			}
			require.Equal(t, model.ApplicationStatus_OK, app.Status)
			require.Empty(t, backend.published)
		})
	}
}

func TestQuorumReaderModeIgnoresNonMatchingSubmittedEvent(t *testing.T) {
	chain, history, app, epoch := newQuorumVoteFixture(t)
	history.logs = []types.Log{
		makeVoteLog(t, history, epoch, common.HexToHash("0xa"), common.HexToHash("0xbad"), *epoch.TxBufferDataBlock, 0),
	}
	history.count = 1
	observer, repo, _, _ := observerFixture(t)
	observer.blockchain = chain
	repo.verdict = func(repository.EpochClaimRequest) (repository.EpochClaimResult, error) {
		return repository.EpochClaimResult{Status: model.EpochStatus_ClaimComputed}, nil
	}

	result, err := observer.observeEpoch(t.Context(), app, epoch, &claimObservation{}, chain.observed)

	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimComputed, result.Status)
	require.Nil(t, epoch.SubmittedAtBlock)
}

func TestSubmitClaimWithEventMismatch(t *testing.T) {
	observer, repo, _, app := observerFixture(t)
	epoch := makeComputedEpoch(app, 3)
	wrong := common.HexToHash("0xbad")
	epoch.ChainMachineHash, epoch.ChainOutputsRoot = &wrong, &wrong
	epoch.StagedAtBlock, epoch.StagedTransactionHash = new(uint64(43)), new(common.HexToHash("0x43"))
	repo.verdict = func(req repository.EpochClaimRequest) (repository.EpochClaimResult, error) {
		require.Equal(t, epoch.Index, req.Index)
		require.Contains(t, req.Reason, "different on-chain result")
		return repository.EpochClaimResult{Status: model.EpochStatus_ClaimLost, Changed: true, ApplicationDiverged: true}, nil
	}

	result, err := observer.observeEpoch(t.Context(), app, epoch, &claimObservation{}, observerBatch(50).Read.At)

	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimLost, result.Status)
	require.True(t, result.ApplicationDiverged)
	require.Nil(t, epoch.SubmittedAtBlock, "different chosen roots cannot supply the Authority submission locator")
}

func TestQuorumPreviousSubmittedEventsIgnoresForeignMismatchAndSubmitsCurrentClaim(t *testing.T) {
	chain, history, app, epoch := newQuorumVoteFixture(t)
	previous := makeComputedEpoch(app, epoch.Index-1)
	history.logs = []types.Log{
		makeVoteLog(t, history, previous, common.HexToHash("0xa"), common.HexToHash("0xbad"), *previous.TxBufferDataBlock, 0),
	}
	history.first = previous.LastBlock + 1
	history.count = 1

	event, err := chain.firstEqualVote(t.Context(), app, epoch, epoch.LastBlock+1, chain.observed)

	require.NoError(t, err)
	require.Nil(t, event)
	require.Empty(t, history.filters, "the earlier vote is part of the baseline counter")
	assertQuorumVoteAndLiveSubmission(t, true, false, false)
}

func TestConsensusAddressChangedOnSubmittedClaims(t *testing.T) {
	chain, history, app, epoch := newQuorumVoteFixture(t)
	history.consensus = common.HexToAddress("0xbeef")

	event, err := chain.firstEqualVote(t.Context(), app, epoch, epoch.LastBlock+1, chain.observed)

	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.Nil(t, event)
	require.Empty(t, history.filters)
}

func TestCheckConsensusForAddressChangeUsesTickBlock(t *testing.T) {
	s, backend, lookup := newDeliveryFixture(t)
	app, epoch := queueDelivery(t, backend, lookup, 1)
	ref := latestDeliveryRef(123)

	_, state, err := s.publisher.decide(t.Context(), ref, repository.ClaimWork{Application: app, Epoch: epoch}, false)

	require.NoError(t, err)
	require.Equal(t, txsender.Useful, state)
	require.NotEmpty(t, backend.callRefs)
	for _, callRef := range backend.callRefs {
		require.Equal(t, ref, callRef)
	}
}

func TestCheckConsensusForAddressChangeCachesTickResult(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	batch, err := chain.scanClaims(t.Context(), app, 0, nil, 0)
	require.NoError(t, err)
	require.NotNil(t, batch)
	selectors := len(api.selectors)

	repeat, err := chain.scanClaims(t.Context(), app, batch.Read.At.Number, &batch.Read, 0)

	require.NoError(t, err)
	require.Nil(t, repeat)
	require.Len(t, api.selectors, selectors, "a complete certificate at the same observed block avoids repeat binding reads")
}

func TestComputedClaimIncompleteProofRefusesPublicationDuringExecutionStop(t *testing.T) {
	for _, status := range []model.ApplicationStatus{model.ApplicationStatus_GuestException,
		model.ApplicationStatus_MachineHalted, model.ApplicationStatus_McycleOverflow, model.ApplicationStatus_UnexpectedYield} {
		t.Run(status.String(), func(t *testing.T) {
			s, backend, lookup := newDeliveryFixture(t)
			app, epoch := queueDelivery(t, backend, lookup, 1)
			setClaimTestStop(lookup, app, epoch.Index+1, status)
			epoch.HtifTohostProof = nil

			_, _, err := s.publisher.decide(t.Context(), latestDeliveryRef(backend.last),
				repository.ClaimWork{Application: app, Epoch: epoch}, false)

			require.ErrorIs(t, err, model.ErrIncompleteStateProof)
			require.Equal(t, status, app.Status)
			require.Empty(t, backend.published)
		})
	}
}

type quorumVoteHistory struct {
	*watchRPCHistory
	first, count uint64
}

func newQuorumVoteFixture(t *testing.T) (*claimerBlockchain, *quorumVoteHistory, *model.Application, *model.Epoch) {
	t.Helper()
	app, epoch := deliveryApplication(1, model.Consensus_Quorum)
	api := &watchRPCHistory{app: app.IApplicationAddress, consensus: app.IConsensusAddress, head: 50,
		epochLength: app.EpochLength, headers: map[uint64]*types.Header{}, byHash: map[common.Hash]uint64{}}
	history := &quorumVoteHistory{watchRPCHistory: api, first: epoch.LastBlock + 1}
	api.votesThrough = func(height uint64) uint64 {
		if height < history.first {
			return 0
		}
		return history.count
	}
	server := rpc.NewServer()
	require.NoError(t, server.RegisterName("eth", history))
	t.Cleanup(server.Stop)
	client := ethclient.NewClient(rpc.DialInProc(server))
	t.Cleanup(client.Close)
	chain := &claimerBlockchain{client: client, logger: slog.New(slog.DiscardHandler),
		backend:  txsender.ProtectedClient{Client: client},
		observed: txsender.BlockRef{Number: api.head, Hash: api.header(api.head).Hash()}}
	return chain, history, app, epoch
}

func makeVoteLog(
	t *testing.T, history *quorumVoteHistory, epoch *model.Epoch, submitter, machine, outputs common.Hash, index uint,
) types.Log {
	t.Helper()
	parsed, err := iconsensus.IConsensusMetaData.GetAbi()
	require.NoError(t, err)
	history.machine, history.roots = machine, outputs
	log := watchLog(history.watchRPCHistory, parsed.Events["ClaimSubmitted"].ID,
		new(big.Int).SetUint64(epoch.LastBlock), epoch.LastBlock+1, index)
	log.Topics = []common.Hash{log.Topics[0], submitter, log.Topics[1]}
	log.TxHash = common.BigToHash(new(big.Int).SetUint64(uint64(index) + 100))
	log.TxIndex = index
	return log
}

func assertQuorumVoteAndLiveSubmission(t *testing.T, sameOutputs, sameMachine, priorOwnVote bool) {
	t.Helper()
	s, backend, lookup := newDeliveryFixture(t)
	app, epoch := deliveryApplication(1, model.Consensus_Quorum)
	lookup.add(app, epoch)
	backend.apps[app.IApplicationAddress] = app
	backend.voted = priorOwnVote
	chain, history, _, voteEpoch := newQuorumVoteFixture(t)
	machine, outputs := *voteEpoch.MachineHash, *voteEpoch.TxBufferDataBlock
	if !sameMachine {
		machine = common.HexToHash("0xbeef")
	}
	if !sameOutputs {
		outputs = common.HexToHash("0xdead")
	}
	sender := common.HexToHash("0xa")
	if priorOwnVote {
		sender = common.BytesToHash(s.publisher.signer.Bytes())
	}
	history.logs = []types.Log{makeVoteLog(t, history, voteEpoch, sender, machine, outputs, 0)}
	history.count = 1
	vote, err := chain.firstEqualVote(t.Context(), app, voteEpoch, voteEpoch.LastBlock+1, chain.observed)
	require.NoError(t, err)
	require.Equal(t, sameOutputs && sameMachine, vote != nil)

	candidate, state, err := s.publisher.decide(t.Context(), latestDeliveryRef(backend.last),
		repository.ClaimWork{Application: app, Epoch: epoch}, false)

	require.NoError(t, err)
	if priorOwnVote {
		require.Equal(t, txsender.Obsolete, state)
	} else {
		require.Equal(t, txsender.Useful, state)
		require.True(t, isClaimSubmission(candidate.action.Kind))
	}
	require.Equal(t, model.ApplicationStatus_OK, app.Status)
	require.Empty(t, backend.published)
}
