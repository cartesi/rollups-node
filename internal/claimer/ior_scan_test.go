// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
)

const (
	iorSubmittedStream = "submitted"
	iorStagedStream    = "staged"
	iorAcceptedStream  = "accepted"
)

func advanceIORHead(chain *claimerBlockchain, api *watchRPCHistory, app *model.Application, head uint64) {
	api.head, app.LastInputCheckBlock = head, head
	chain.observed = txsender.BlockRef{Number: head, Hash: api.header(head).Hash()}
}

func requireIORRange(t *testing.T, filter acceptedOrderFilter, from, to uint64) {
	t.Helper()
	require.Equal(t, from, filter.FromBlock.ToInt().Uint64())
	require.Equal(t, to, filter.ToBlock.ToInt().Uint64())
}

type iorReferenceBackend struct {
	txsender.Backend
	check func(context.Context, txsender.BlockRef) (bool, error)
}

func (b iorReferenceBackend) Canonical(ctx context.Context, ref txsender.BlockRef) (bool, error) {
	return b.check(ctx, ref)
}

type iorPointRPC struct {
	*watchRPCHistory
	pointError error
}

func (s iorPointRPC) Call(ctx context.Context, call watchCallArgs, ref rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if s.pointError != nil && len(call.Input) >= 4 &&
		bytes.Equal(call.Input[:4], crypto.Keccak256([]byte("getClaim(address,uint256,bytes32)"))[:4]) {
		return nil, s.pointError
	}
	return s.watchRPCHistory.Call(ctx, call, ref)
}

func setIORPointError(t *testing.T, chain *claimerBlockchain, api *watchRPCHistory, err error) {
	t.Helper()
	server := rpc.NewServer()
	require.NoError(t, server.RegisterName("eth", iorPointRPC{watchRPCHistory: api, pointError: err}))
	t.Cleanup(server.Stop)
	chain.client = ethclient.NewClient(rpc.DialInProc(server))
	t.Cleanup(chain.client.Close)
	chain.backend = txsender.ProtectedClient{Client: chain.client}
}

func TestIORFinalizedScanRetainsCompletedPrefixAndReadsExactSuffix(t *testing.T) {
	for _, phase := range []string{computedVisibilityPath, iorSubmittedStream} {
		t.Run(phase, func(t *testing.T) {
			chain, api, app := newClaimScanHistory(t)
			first, err := chain.scanClaims(t.Context(), app, 0, nil, 0)
			require.NoError(t, err)
			require.EqualValues(t, 100, first.Read.At.Number)
			require.Len(t, api.filters, 1)
			requireIORRange(t, api.filters[0], 1, 100)
			again, err := chain.scanClaims(t.Context(), app, 100, &first.Read, 0)
			require.NoError(t, err)
			require.Nil(t, again)
			require.Len(t, api.filters, 1)
			event := watchAcceptedAfterStage(api, 101)
			advanceIORHead(chain, api, app, 101)
			next, err := chain.scanClaims(t.Context(), app, 100, &first.Read, 0)
			require.NoError(t, err)
			require.Len(t, api.filters, 2)
			requireIORRange(t, api.filters[1], 101, 101)
			require.Len(t, next.Claims, 1)
			require.Equal(t, &event, next.Claims[0].Acceptance)
		})
	}
}

func TestIORScanDetectsAcceptanceAtFirstUnreadBlockAndKeepsEventHash(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	stage, err := chain.scanClaims(t.Context(), app, 0, nil, 0)
	require.NoError(t, err)
	accept := watchAcceptedAfterStage(api, 101)
	advanceIORHead(chain, api, app, 101)
	next, err := chain.scanClaims(t.Context(), app, 100, &stage.Read, 0)
	require.NoError(t, err)
	require.Len(t, next.Claims, 1)
	require.Equal(t, claimEvent(&accept), claimEvent(next.Claims[0].Acceptance))
	requireIORRange(t, api.filters[len(api.filters)-1], 101, 101)

	s, repo, _, app, logs := newIORDiagnosticFixture(t)
	epoch := iorEpoch(app)
	epoch.Status = model.EpochStatus_ClaimAccepted
	repo.covering = &repository.CoveringClaimAcceptance{WindowEnd: epoch.LastBlock, EpochEvent: *claimEvent(&accept)}
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 101))
	records := claimerIORRecords(t, logs, claimerIORAccepted)
	require.Len(t, records, 1)
	require.Equal(t, "claim_facts", records[0]["observation_source"])
	require.Equal(t, accept.TxHash.Hex(), records[0]["accepted_transaction"])
	require.Empty(t, claimerIORRecords(t, logs, claimerIORInputsFinalized))
}

func TestIORPointFailureAndUnstagedStatePreserveForeignAcceptance(t *testing.T) {
	for _, name := range []string{"unstaged local key", "point RPC fails"} {
		t.Run(name, func(t *testing.T) {
			chain, api, app := newClaimScanHistory(t)
			previous := certifiedStagePrefix(api)
			accept := watchAcceptedAfterStage(api, 41)
			api.claimAt = func(*big.Int) (uint8, *big.Int) { return claimStatusUnstaged, new(big.Int) }
			if name == "point RPC fails" {
				setIORPointError(t, chain, api, errors.New("point endpoint unavailable"))
			}
			batch, err := chain.scanClaims(t.Context(), app, 40, previous, 0)
			require.NoError(t, err)
			require.Len(t, batch.Claims, 1)
			require.Equal(t, &accept, batch.Claims[0].Acceptance)
			require.Equal(t, api.machine, batch.Claims[0].Key.Machine)
			require.NotEqual(t, *makeComputedEpoch(app, 2).MachineHash, batch.Claims[0].Key.Machine)
			require.Zero(t, api.claimReads, "a separately certified stage supports the accept suffix")
		})
	}
}

func TestIORScanFailureStillProjectsPointEvidence(t *testing.T) {
	for _, phase := range []string{computedVisibilityPath, iorSubmittedStream} {
		for _, stream := range []string{iorStagedStream, iorAcceptedStream} {
			t.Run(phase+"/"+stream, func(t *testing.T) {
				requireMissingIOREventDoesNotAdvance(t, stream == iorAcceptedStream, errIORLoggedRange)
			})
		}
	}
}

func TestIORFailedProjectionDoesNotReportAndRetryUsesOriginalRange(t *testing.T) {
	requireAtomicIORFacts(t, errors.New("write failed"))
	requireIOREvidenceErrorRetry(t, errors.New("diagnostic read failed"))
}

func TestIORSharedPrefixWaitsForBothStreamsAndCancellation(t *testing.T) {
	t.Run("submitted scan fails", func(t *testing.T) {
		chain, api, app := newClaimScanHistory(t)
		app.ConsensusType = model.Consensus_Quorum
		api.votesThrough = func(block uint64) uint64 {
			if block >= 41 {
				return 1
			}
			return 0
		}
		observer, stored, _, _ := observerFixture(t)
		stored.apps = []*model.Application{app}
		observer.blockchain = chain
		stored.verdict = func(repository.EpochClaimRequest) (repository.EpochClaimResult, error) {
			return repository.EpochClaimResult{Status: model.EpochStatus_ClaimComputed}, nil
		}
		_, err := observer.observe(t.Context(), 100)
		require.NoError(t, err)
		state := observer.apps[app.ID]
		epoch := makeComputedEpoch(app, 2)
		_, err = observer.observeEpoch(t.Context(), app, epoch, state, chain.observed)
		require.ErrorIs(t, err, txsender.ErrInconclusive)
		require.EqualValues(t, 100, stored.factCoverage[app.ID])
		require.EqualValues(t, 100, state.read.At.Number)
		require.Empty(t, state.voteThrough, "the failed vote range stays retryable")
	})
	t.Run("cancel during accepted scan", func(t *testing.T) {
		chain, api, app := newClaimScanHistory(t)
		watchAcceptedAfterStage(api, 41)
		previous := certifiedStagePrefix(api)
		requireClaimScanCancelledDuringLogs(t, chain, api, app, previous)
		batch, err := chain.scanClaims(t.Context(), app, 40, previous, 0)
		require.NoError(t, err)
		require.EqualValues(t, 100, batch.Read.At.Number)
		requireIORRange(t, api.filters[len(api.filters)-1], 41, 100)
	})
}

func TestIORProvisionalObservationsAlwaysReplayFullHistory(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Safe, model.DefaultBlock_Latest} {
		for _, phase := range []string{computedVisibilityPath, iorSubmittedStream, iorStagedStream} {
			t.Run(policy.String()+"/"+phase, func(t *testing.T) {
				chain, api, app := newClaimScanHistory(t)
				chain.defaultBlock = policy
				first, err := chain.scanClaims(t.Context(), app, 0, nil, 0)
				require.NoError(t, err)
				for _, head := range []uint64{100, 101} {
					advanceIORHead(chain, api, app, head)
					batch, err := chain.scanClaims(t.Context(), app, first.Read.At.Number, &first.Read, 0)
					require.NoError(t, err)
					if head == 100 {
						require.Nil(t, batch)
					} else {
						require.Empty(t, batch.Claims)
					}
				}
				require.Len(t, api.filters, 1, "a canonical prefix remains reusable")
				fork := types.CopyHeader(api.header(100))
				fork.Extra = []byte("fork")
				api.headers[100], api.byHash[fork.Hash()] = fork, 100
				batch, err := chain.scanClaims(t.Context(), app, 100, &first.Read, 0)
				require.ErrorIs(t, err, txsender.ErrNonCanonical)
				require.Nil(t, batch)
				advanceIORHead(chain, api, app, 99)
				batch, err = chain.scanClaims(t.Context(), app, 100, &first.Read, 0)
				require.ErrorIs(t, err, txsender.ErrInconclusive)
				require.Nil(t, batch)
				batch, err = chain.scanClaims(t.Context(), app, 0, nil, 0)
				require.NoError(t, err)
				require.Len(t, batch.Claims, 1)
				requireIORRange(t, api.filters[len(api.filters)-1], 1, 99)
			})
		}
	}
}

func TestIORFinalizedReferenceContradictionStopsProjection(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	chain.defaultBlock = model.DefaultBlock_Finalized
	prefix, err := chain.scanClaims(t.Context(), app, 0, nil, 0)
	require.NoError(t, err)
	advanceIORHead(chain, api, app, 101)
	backend := chain.backend
	chain.backend = iorReferenceBackend{Backend: backend, check: func(ctx context.Context, ref txsender.BlockRef) (bool, error) {
		if ref == prefix.Read.At {
			return false, txsender.ErrFinality
		}
		return backend.Canonical(ctx, ref)
	}}
	batch, err := chain.scanClaims(t.Context(), app, 100, &prefix.Read, 0)
	require.ErrorIs(t, err, txsender.ErrFinality)
	require.Nil(t, batch)
	require.Len(t, api.filters, 1)
}

func TestIORFailedEndReferenceDoesNotAcknowledgeHistory(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	backend := chain.backend
	chain.backend = iorReferenceBackend{Backend: backend, check: func(ctx context.Context, ref txsender.BlockRef) (bool, error) {
		if ref == chain.observed {
			return false, txsender.ErrInconclusive
		}
		return backend.Canonical(ctx, ref)
	}}
	batch, err := chain.scanClaims(t.Context(), app, 0, nil, 0)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.Nil(t, batch)
	chain.backend = backend
	batch, err = chain.scanClaims(t.Context(), app, 0, nil, 0)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.Len(t, api.filters, 2)
	for _, filter := range api.filters {
		requireIORRange(t, filter, 1, 100)
	}
}

func TestIORScanLifetimePreservesPagedTailsAndStageMarkers(t *testing.T) {
	s, repo, _, app, logs := newIORDiagnosticFixture(t)
	epoch := iorEpoch(app)
	tail := iorEpoch(app)
	tail.Index++
	repo.page = repository.ClaimPage{
		ApplicationID: app.ID, NextEpoch: &tail.Index,
		Work: []repository.ClaimWork{{Application: app, Epoch: epoch}, {Application: app, Epoch: tail}},
	}
	require.NoError(t, s.observeClaimDiagnostics(t.Context(), 100))
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 2)
	marker := s.iorStages[iorStageKey{app.ID, tail.Index}]
	repo.page = repository.ClaimPage{ApplicationID: app.ID}
	require.NoError(t, s.observeClaimDiagnostics(t.Context(), 101))
	require.Equal(t, tail.Index, s.claimDiagnostics.Epochs[app.ID])
	require.Equal(t, marker, s.iorStages[iorStageKey{app.ID, tail.Index}])
	repo.page = repository.ClaimPage{ApplicationID: app.ID, Work: []repository.ClaimWork{{Application: app, Epoch: tail}}}
	require.NoError(t, s.observeClaimDiagnostics(t.Context(), 101))
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 2)
}

type iorScanRepository struct {
	*observationTestRepo
	submissions []repository.EpochEvent
	page        repository.ClaimPage
}

func (r *iorScanRepository) StoreClaimFacts(
	ctx context.Context, appID int64, from, through uint64, facts []repository.ClaimFact,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.observationTestRepo.StoreClaimFacts(ctx, appID, from, through, facts)
}

func (r *iorScanRepository) StoreEpochSubmission(
	ctx context.Context, _ int64, _ uint64, event repository.EpochEvent, _ *repository.DeploymentAssessment,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.submissions = append(r.submissions, event)
	return nil
}

func (r *iorScanRepository) SelectQuorumSubmissionsPage(context.Context, repository.ClaimCursor, uint64) (repository.ClaimPage, error) {
	return r.page, nil
}

func TestIORReaderQuorumTickKeepsSubmittedScanAndObservesExternalStage(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	app.ConsensusType = model.Consensus_Quorum
	epoch := makeComputedEpoch(app, 2)
	epoch.CalculatedOutputsRoot = new(common.HexToHash("0xbad"))
	vote := watchVote(api, 35, 0, common.HexToAddress("0x2"), *epoch.MachineHash, *epoch.TxBufferDataBlock)
	api.machine, api.roots = *epoch.MachineHash, *epoch.TxBufferDataBlock
	stage := watchLog(api, watchStageTopic, new(big.Int).SetUint64(epoch.LastBlock), 40, 0)
	api.logs = []types.Log{vote}
	api.votesThrough = func(block uint64) uint64 {
		if block >= vote.BlockNumber {
			return 1
		}
		return 0
	}
	obs, state, _, _ := observerFixture(t)
	state.apps, state.epochs = []*model.Application{app}, map[uint64]*model.Epoch{epoch.Index: epoch}
	repo := &iorScanRepository{observationTestRepo: state,
		page: repository.ClaimPage{ApplicationID: app.ID, Work: []repository.ClaimWork{{Application: app, Epoch: epoch}}}}
	obs.repository, obs.blockchain = repo, chain
	state.verdict = func(request repository.EpochClaimRequest) (repository.EpochClaimResult, error) {
		require.Equal(t, epoch.Index, request.Index)
		if facts := state.facts[app.ID]; len(facts) != 0 {
			require.Equal(t, *epoch.MachineHash, facts[0].Machine)
			require.Equal(t, *epoch.TxBufferDataBlock, facts[0].Outputs)
			return repository.EpochClaimResult{Status: model.EpochStatus_ClaimStaged}, nil
		}
		if len(repo.submissions) != 0 {
			return repository.EpochClaimResult{Status: model.EpochStatus_ClaimSubmitted}, nil
		}
		return repository.EpochClaimResult{Status: model.EpochStatus_ClaimComputed}, nil
	}
	require.NoError(t, obs.observeQuorumSubmissions(t.Context(), 100))
	require.Equal(t, []repository.EpochEvent{*claimEvent(&vote)}, repo.submissions)
	require.NoError(t, obs.observeQuorumSubmissions(t.Context(), 100))
	require.Len(t, repo.submissions, 1)

	api.logs = append(api.logs, stage)
	_, err := obs.observe(t.Context(), 100)
	require.NoError(t, err)
	require.Len(t, state.facts[app.ID], 1)
	require.Equal(t, claimEvent(&stage), state.facts[app.ID][0].Stage)
	require.Len(t, repo.submissions, 1, "stage locator does not replace a vote locator")
}

func TestIORRestartReconstructsHistoryWithoutReusingMemory(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	prefix, err := chain.scanClaims(t.Context(), app, 0, nil, 0)
	require.NoError(t, err)
	require.Len(t, prefix.Claims, 1)
	replayed, err := chain.scanClaims(t.Context(), app, 39, nil, 0)
	require.NoError(t, err)
	require.Equal(t, prefix.Claims, replayed.Claims)
	require.Len(t, api.filters, 2)
	requireIORRange(t, api.filters[1], 40, 100)
}

func TestIORPointStageReportsBeforeProvisionalAuditRepair(t *testing.T) {
	for _, repairFails := range []bool{false, true} {
		t.Run(map[bool]string{false: "repair succeeds", true: "repair fails"}[repairFails], func(t *testing.T) {
			s, repo, chain, app, logs := newIORDiagnosticFixture(t)
			s.defaultBlock, s.claimObserver.policy = model.DefaultBlock_Latest, model.DefaultBlock_Latest
			epoch := iorEpoch(app)
			repo.epochs = map[uint64]*model.Epoch{epoch.Index: epoch}
			before := repository.EpochEvent{Block: *epoch.StagedAtBlock, TransactionHash: *epoch.StagedTransactionHash}
			chain.stage = &repository.EpochEvent{Block: before.Block + 2, TransactionHash: common.HexToHash("0xfeed")}
			fail := errors.New("staging compare-and-set failed")
			repo.refresh = func(fact repository.ClaimFact) error {
				require.Empty(t, claimerIORRecords(t, logs, claimerIORStage), "the certified repair commits before reporting")
				require.Equal(t, &before, fact.ReplacedStage)
				require.Equal(t, chain.stage, fact.Stage)
				if repairFails {
					return fail
				}
				return nil
			}
			err := s.observeClaimDiagnostic(t.Context(), app, epoch, 100)
			if repairFails {
				require.ErrorIs(t, err, fail)
				require.Empty(t, claimerIORRecords(t, logs, claimerIORStage))
				require.Equal(t, &before.Block, epoch.StagedAtBlock)
			} else {
				require.NoError(t, err)
				require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
				require.Equal(t, &chain.stage.Block, epoch.StagedAtBlock)
			}
			require.Equal(t, &before.TransactionHash, epoch.StagedTransactionHash)
		})
	}
}

func TestIORPointStageNeverAttributesPeerVoteToSubmittingQuorum(t *testing.T) {
	requireFirstQuorumVote(t, 40, false)
	s, repo, _, app, logs := newIORDiagnosticFixture(t)
	app.ConsensusType = model.Consensus_Quorum
	epoch := iorEpoch(app)
	epoch.SubmittedAtBlock, epoch.SubmittedTransactionHash = nil, nil
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
	require.Nil(t, epoch.SubmittedTransactionHash, "a stage diagnostic cannot synthesize a vote receipt")
	require.Empty(t, repo.facts)
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
}

func TestIORPointFallbackRechecksOriginalHeadAfterReorg(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	chain.defaultBlock = model.DefaultBlock_Latest
	api.getLogs = func(uint64, uint64) ([]types.Log, error) {
		fork := types.CopyHeader(api.header(100))
		fork.Extra = []byte("fork")
		api.headers[100], api.byHash[fork.Hash()] = fork, 100
		return api.logs, nil
	}
	batch, err := chain.scanClaims(t.Context(), app, 0, nil, 0)
	require.ErrorIs(t, err, txsender.ErrNonCanonical)
	require.Nil(t, batch)
	require.Equal(t, 1, api.claimReads, "even a successful point read cannot certify a replaced head")
}

func TestIORCancellationDuringEndReferenceDoesNotSavePrefix(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observer, repo, _, _ := observerFixture(t)
	repo.apps = []*model.Application{app}
	observer.repository, observer.blockchain = &iorScanRepository{observationTestRepo: repo}, chain
	backend := chain.backend
	chain.backend = iorReferenceBackend{Backend: backend, check: func(ctx context.Context, ref txsender.BlockRef) (bool, error) {
		valid, err := backend.Canonical(ctx, ref)
		if ref == chain.observed {
			cancel()
		}
		return valid, err // A successful response can race with cancellation.
	}}
	_, err := observer.observe(ctx, 100)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, repo.factCoverage[app.ID])
	require.Nil(t, observer.apps[app.ID].read)
	chain.backend = backend
	_, err = observer.observe(t.Context(), 100)
	require.NoError(t, err)
	require.EqualValues(t, 100, repo.factCoverage[app.ID])
	requireIORRange(t, api.filters[len(api.filters)-1], 1, 100)
}

func TestIORSubmittedProvisionalAuditReplaysAndFindsEarlierLocalVote(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Safe, model.DefaultBlock_Latest} {
		for _, previous := range []string{"missing hash", "orphaned hash"} {
			t.Run(policy.String()+"/"+previous, func(t *testing.T) {
				chain, api, app := newClaimScanHistory(t)
				app.ConsensusType, chain.defaultBlock = model.Consensus_Quorum, policy
				epoch := makeComputedEpoch(app, 2)
				api.logs = nil
				var oldHash *common.Hash
				if previous == "orphaned hash" {
					oldHash = new(common.HexToHash("0xbad"))
					epoch.SubmittedAtBlock, epoch.SubmittedTransactionHash = new(uint64(90)), oldHash
				}
				vote := watchVote(api, 40, 0, common.HexToAddress("0x1"), *epoch.MachineHash, *epoch.TxBufferDataBlock)
				api.votesThrough = func(block uint64) uint64 {
					if block >= vote.BlockNumber {
						return 1
					}
					return 0
				}
				locator, err := chain.firstEqualVote(t.Context(), app, epoch, epoch.LastBlock+1, chain.observed)
				require.ErrorIs(t, err, txsender.ErrInconclusive)
				require.Nil(t, locator)
				api.logs = []types.Log{vote}
				advanceIORHead(chain, api, app, 101)
				locator, err = chain.firstEqualVote(t.Context(), app, epoch, epoch.LastBlock+1, chain.observed)
				require.NoError(t, err)
				require.Equal(t, claimEvent(&vote), locator)
				require.Equal(t, oldHash, epoch.SubmittedTransactionHash, "reading a vote cannot mutate published evidence")
			})
		}
	}
}

func TestIORInvalidPointClockNeverProjects(t *testing.T) {
	for name, clock := range map[string]*big.Int{
		"nil": nil, "negative": new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1)),
		"overflow": new(big.Int).Lsh(big.NewInt(1), 64), "future": big.NewInt(101),
	} {
		t.Run(name, func(t *testing.T) {
			chain, api, app := newClaimScanHistory(t)
			if clock == nil {
				setIORPointError(t, chain, api, errors.New("missing point clock word"))
			} else {
				api.clock = clock
			}
			batch, err := chain.scanClaims(t.Context(), app, 0, nil, 0)
			if name == "future" {
				require.Equal(t, 1, api.claimReads, "the scan must reach the block-pinned claim state")
				require.ErrorIs(t, err, txsender.ErrInconclusive, "future staging alone must leave the scan retryable")
			} else {
				require.Error(t, err)
			}
			require.Nil(t, batch)
		})
	}
}

func TestIORPointReadFailureDoesNotAcknowledgeOrForeclose(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	chain.defaultBlock = model.DefaultBlock_Finalized
	app.ForecloseBlock = 80
	setIORPointError(t, chain, api, errors.New("point state unknown"))
	obs, repo, _, _ := observerFixture(t)
	repo.apps, obs.blockchain = []*model.Application{app}, chain
	_, err := obs.observe(t.Context(), 100)
	require.NoError(t, err)
	require.Zero(t, repo.safe[app.ID])
	require.Zero(t, repo.factCoverage[app.ID])
	require.Empty(t, repo.facts[app.ID])
	require.Nil(t, obs.apps[app.ID].read)
}

func TestIORForeignQuorumVoteContextDoesNotRepeatOldVotes(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	app.ConsensusType = model.Consensus_Quorum
	epoch := makeComputedEpoch(app, 2)
	epoch.CalculatedOutputsRoot = new(common.HexToHash("0xbad"))
	vote := watchVote(api, 100, 0, common.HexToAddress("0x2"), *epoch.MachineHash, common.HexToHash("0xff"))
	next := watchVote(api, 101, 1, common.HexToAddress("0x3"), *epoch.MachineHash, *epoch.TxBufferDataBlock)
	api.logs = []types.Log{vote}
	api.votesThrough = func(block uint64) uint64 {
		switch {
		case block >= 101:
			return 2
		case block == 100:
			return 1
		default:
			return 0
		}
	}
	obs, r, _, _ := observerFixture(t)
	repo := &iorScanRepository{observationTestRepo: r}
	obs.repository, obs.blockchain = repo, chain
	r.verdict = func(repository.EpochClaimRequest) (repository.EpochClaimResult, error) {
		return repository.EpochClaimResult{Status: model.EpochStatus_ClaimComputed}, nil
	}
	state := &claimObservation{}
	_, err := obs.observeEpoch(t.Context(), app, epoch, state, chain.observed)
	require.NoError(t, err)
	require.Len(t, api.filters, 1)
	require.Empty(t, repo.submissions)
	_, err = obs.observeEpoch(t.Context(), app, epoch, state, chain.observed)
	require.NoError(t, err)
	require.Len(t, api.filters, 1)
	api.logs = append(api.logs, next)
	advanceIORHead(chain, api, app, 101)
	_, err = obs.observeEpoch(t.Context(), app, epoch, state, chain.observed)
	require.NoError(t, err)
	require.Equal(t, []repository.EpochEvent{*claimEvent(&next)}, repo.submissions)
	requireIORRange(t, api.filters[len(api.filters)-1], 101, 101)
}

func TestIORCoveringAcceptancePrecedesStageProjection(t *testing.T) {
	for _, phase := range []string{computedVisibilityPath, iorSubmittedStream} {
		t.Run(phase, func(t *testing.T) {
			s, repo, _, app, logs := newIORDiagnosticFixture(t)
			epoch := iorEpoch(app)
			stage := epoch.StagedAtBlock
			epoch.StagedAtBlock = nil
			repo.covering = &repository.CoveringClaimAcceptance{WindowEnd: epoch.LastBlock + 10,
				EpochEvent: repository.EpochEvent{Block: 99, TransactionHash: common.HexToHash("0xfeed")}}
			require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
			records := claimerIORRecords(t, logs, claimerIORInputsFinalized)
			require.Len(t, records, 1)
			require.Equal(t, float64(repo.covering.WindowEnd), records[0]["accepted_last_block"])
			epoch.StagedAtBlock = stage
			key := iorStageKey{app.ID, epoch.Index}
			notice := s.iorStages[key]
			notice.reportedAt = time.Now().Add(-time.Hour)
			s.iorStages[key] = notice
			require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 101))
			require.Empty(t, claimerIORRecords(t, logs, claimerIORStage))
			require.Len(t, claimerIORRecords(t, logs, claimerIORInputsFinalized), 1)
		})
	}
}

func TestIORExactAcceptancePrecedesCoveringAcceptance(t *testing.T) {
	for _, phase := range []string{computedVisibilityPath, iorSubmittedStream, iorStagedStream} {
		t.Run(phase, func(t *testing.T) {
			s, repo, _, app, logs := newIORDiagnosticFixture(t)
			epoch := iorEpoch(app)
			epoch.Status = model.EpochStatus_ClaimAccepted
			exact := repository.CoveringClaimAcceptance{WindowEnd: epoch.LastBlock,
				EpochEvent: repository.EpochEvent{Block: 100, TransactionHash: common.HexToHash("0xfeed")}}
			repo.covering = &exact
			require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
			records := claimerIORRecords(t, logs, claimerIORAccepted)
			require.Len(t, records, 1)
			require.Equal(t, exact.TransactionHash.Hex(), records[0]["accepted_transaction"])
			repo.covering = &repository.CoveringClaimAcceptance{WindowEnd: epoch.LastBlock + 10,
				EpochEvent: repository.EpochEvent{Block: 101, TransactionHash: common.HexToHash("0xeeee")}}
			require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 101))
			require.Empty(t, claimerIORRecords(t, logs, claimerIORInputsFinalized))
			require.Empty(t, claimerIORRecords(t, logs, claimerIORStage))
		})
	}
}

func TestIORCoveringAcceptanceSuppressesStoredStageAfterRestart(t *testing.T) {
	s, repo, _, app, logs := newIORDiagnosticFixture(t)
	epoch := iorEpoch(app)
	repo.covering = &repository.CoveringClaimAcceptance{WindowEnd: epoch.LastBlock + 10,
		EpochEvent: repository.EpochEvent{Block: 99, TransactionHash: common.HexToHash("0xfeed")}}
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
	records := claimerIORRecords(t, logs, claimerIORInputsFinalized)
	require.Len(t, records, 1)
	require.Equal(t, float64(repo.covering.WindowEnd), records[0]["accepted_last_block"])
	require.Empty(t, claimerIORRecords(t, logs, claimerIORStage))
	require.Empty(t, claimerIORRecords(t, logs, claimerIORAccepted))
}

func TestIORUnstagedDivergentAcceptanceReportsCoverageBeforeDivergence(t *testing.T) {
	for _, phase := range []string{computedVisibilityPath, iorSubmittedStream} {
		t.Run(phase, func(t *testing.T) {
			o, r, chain, app := observerFixture(t)
			fact := observerFact(29, 40, common.HexToHash("0xab"), common.HexToHash("0xcd"))
			fact.Stage = nil
			fact.Acceptance = &types.Log{BlockNumber: 100, TxHash: common.HexToHash("0xfeed")}
			chain.scan = func(context.Context, *model.Application, uint64, *claimRead) (*claimScan, error) {
				return observerBatch(100, fact), nil
			}
			r.rootHook = func(block uint64) (repository.ClaimRoots, error) {
				require.EqualValues(t, 29, block)
				require.EqualValues(t, 100, r.factCoverage[app.ID], "commit coverage before the local divergence comparison")
				require.Len(t, r.facts[app.ID], 1)
				require.Equal(t, claimEvent(fact.Acceptance), r.facts[app.ID][0].Acceptance)
				return readyRoots(common.HexToHash("0xee"), fact.Outputs), nil
			}
			_, err := o.observe(t.Context(), 100)
			require.NoError(t, err)
			require.Equal(t, model.ApplicationStatus_Diverged, app.Status)
			require.Equal(t, 1, r.statusCalls)
		})
	}
}

func TestIORDivergentAcceptanceUsesIndependentScanEvidence(t *testing.T) {
	for _, coherent := range []bool{false, true} {
		t.Run(map[bool]string{false: "unconfirmed scan", true: "confirmed scan"}[coherent], func(t *testing.T) {
			chain, api, app := newClaimScanHistory(t)
			o, r, _, _ := observerFixture(t)
			o.blockchain = chain
			r.apps = []*model.Application{app}
			accept := watchAcceptedAfterStage(api, 41)
			r.roots[29] = readyRoots(common.HexToHash("0xaa"), api.roots)
			r.safe[app.ID] = 40
			setIORPointError(t, chain, api, errors.New("getClaim temporarily unavailable"))
			if !coherent {
				api.getLogs = func(uint64, uint64) ([]types.Log, error) { return nil, txsender.ErrNonCanonical }
			}
			_, err := o.observe(t.Context(), 100)
			require.NoError(t, err)
			if coherent {
				require.Equal(t, model.ApplicationStatus_Diverged, app.Status)
				require.Len(t, r.facts[app.ID], 1)
				require.Equal(t, claimEvent(&accept), r.facts[app.ID][0].Acceptance)
			} else {
				require.Equal(t, model.ApplicationStatus_OK, app.Status)
				require.Empty(t, r.facts[app.ID])
				require.Zero(t, r.statusCalls)
				require.EqualValues(t, 40, r.safe[app.ID])
			}
		})
	}
}

func TestIORExactAcceptanceSurvivesDelayedVerdict(t *testing.T) {
	s, repo, _, app, logs := newIORDiagnosticFixture(t)
	epoch := iorEpoch(app)
	epoch.Status = model.EpochStatus_ClaimComputed
	exact := repository.CoveringClaimAcceptance{WindowEnd: epoch.LastBlock,
		EpochEvent: repository.EpochEvent{Block: 100, TransactionHash: common.HexToHash("0xfeed")}}
	repo.covering = &exact
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
	require.Len(t, claimerIORRecords(t, logs, claimerIORInputsFinalized), 1)

	epoch.AcceptedAtBlock, epoch.AcceptedTransactionHash = &exact.Block, &exact.TransactionHash
	epoch.ChainMachineHash, epoch.ChainOutputsRoot = epoch.MachineHash, epoch.TxBufferDataBlock
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 101))
	epoch.Status = model.EpochStatus_ClaimAccepted
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 102))
	records := claimerIORRecords(t, logs, claimerIORAccepted)
	require.Len(t, records, 1)
	require.Equal(t, exact.TransactionHash.Hex(), records[0]["accepted_transaction"])
}
