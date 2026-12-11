// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestLeafWitnessSurvivesWithoutLookup(t *testing.T) {
	f := newDeliveryFixture(t)
	synctest.Test(t, func(t *testing.T) {
		worker := &disputeWorker{logger: f.d.Logger}
		f.d.disputeWorker = worker
		path, tournament, match, local, one, two := witnessMatchFixture(f)
		key, err := disputeMoveKey(path, tournament, match, local, proveDisputeLeaf)
		require.NoError(t, err)
		record := func(key disputeWorkKey, data []byte) {
			worker.active = completedDisputeWork(disputeWorkRequest{key: key, witness: true, expiresAt: 130},
				disputeWorkResult{data: disputePreparation{data: data}})
			worker.beginPass()
		}
		record(key, []byte{1, 2, 3})
		for i := range 16 {
			sibling := key
			sibling.match[0] = byte(i + 10)
			record(sibling, []byte{4, 5})
		}
		// Advance the chain more slowly than the wall clock. Each pass gets a
		// stale leaf view and cannot look up the witness.
		stale := *match
		for range 11 {
			time.Sleep(6 * time.Second)
			path.head = observerFacts(path.head.Number + 1)
			worker.observeHead(path.head)
			worker.beginPass()
			stale.Snapshot.AsOfBlock = path.head.Number - 1
			call, err := f.d.disputeMatchCall(
				t.Context(), path, tournament, &stale, nil, disputeOpening{}, local, one, two, waitForDisputeMove,
			)
			require.ErrorContains(t, err, "differs from action block")
			require.Nil(t, call)
			require.Nil(t, worker.best)
		}
		require.Less(t, path.head.Number+1, one.ClockDeadline)
		require.Len(t, worker.witnesses, 17)
		match.Snapshot.AsOfBlock = path.head.Number
		call, err := f.d.disputeMatchCall(t.Context(), path, tournament, match, nil, disputeOpening{}, local, one, two, waitForDisputeMove)
		require.NoError(t, err)
		require.NotNil(t, call)
		require.Equal(t, proveDisputeLeaf, call.Key.Move)
		require.Nil(t, worker.best, "the checked witness supplies the STEP without another job")
	})
}

func TestLeafWitnessDiscardsLateResults(t *testing.T) {
	for _, discard := range []struct {
		name string
		run  func(*disputeWorker)
	}{
		{"clock expired without seeing the leaf", func(w *disputeWorker) { w.observeHead(observerFacts(129)) }},
		{"complete scan found no matching seal", func(w *disputeWorker) { w.finishLeafWitnessScan(7, nil) }},
	} {
		t.Run(discard.name, func(t *testing.T) {
			key := disputeWorkKey{application: 7, match: common.Hash{1}}
			worker := &disputeWorker{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			worker.witnesses = map[disputeWorkKey]leafWitness{key: {data: []byte{9}, expiresAt: 130}}
			worker.active = completedDisputeWork(disputeWorkRequest{key: key, witness: true, expiresAt: 130},
				disputeWorkResult{data: disputePreparation{data: []byte{9}}})
			discard.run(worker)
			require.Empty(t, worker.witnesses)
			worker.beginPass()
			require.Nil(t, worker.active)
			require.Empty(t, worker.witnesses, "a completed job drained after cancellation cannot restore the witness")
			require.Empty(t, worker.failures, "expiration or loss of the match is not a preparation failure")
		})
	}
}

func TestSealedLeafWithoutLocalRootLeavesWitnessScanIncomplete(t *testing.T) {
	f := newDeliveryFixture(t)
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
	path, tournament, match, local, one, two := witnessMatchFixture(f)
	key, err := disputeMoveKey(path, tournament, match, local, proveDisputeLeaf)
	require.NoError(t, err)
	f.d.disputeWorker.witnesses = map[disputeWorkKey]leafWitness{key: {data: []byte{1}, expiresAt: 130}}
	path.witnessScan = new(leafWitnessScan)

	call, err := f.d.disputeMatchCall(
		t.Context(), path, tournament, match, nil, disputeOpening{}, common.Hash{}, one, two, waitForDisputeMove,
	)
	require.NoError(t, err)
	require.Nil(t, call)
	require.True(t, path.witnessScan.incomplete)
	require.Empty(t, path.witnessScan.seen)
	call, err = f.d.disputeMatchCall(t.Context(), path, tournament, match, nil, disputeOpening{}, local, one, two, waitForDisputeMove)
	require.NoError(t, err)
	require.NotNil(t, call)
	require.Contains(t, path.witnessScan.seen, key)
}

// The live filter can omit a still-enabled application when it has no
// commitment listed. Only an independent read can prove the witness is obsolete.
type omittedWitnessInventory struct {
	*deliveryRepoFake
	epochErr error
}

func (r omittedWitnessInventory) ListApplicationsByID(
	context.Context, repository.ApplicationFilter, int64, int64, uint64,
) ([]*model.Application, error) {
	return nil, nil
}

func (r omittedWitnessInventory) GetEpoch(ctx context.Context, app string, index uint64) (*model.Epoch, error) {
	if r.epochErr != nil {
		return nil, r.epochErr
	}
	return r.deliveryRepoFake.GetEpoch(ctx, app, index)
}

func TestLeafWitnessInventoryPrunesOnlyConfirmedLoss(t *testing.T) {
	inventoryFailure := errors.New("application inventory unavailable")
	epochFailure := errors.New("epoch lookup unavailable")
	for _, tc := range []struct {
		name     string
		change   func(*deliveryFixture)
		epochErr error
		keep     bool
		err      error
	}{
		{name: "enabled application with an unresolved epoch", change: func(*deliveryFixture) {}, keep: true},
		{name: "accepted epoch", change: func(f *deliveryFixture) { f.epoch.AcceptedAtBlock = new(uint64(109)) }},
		{name: "lost terminal epoch without accept", change: func(f *deliveryFixture) { f.epoch.Status = model.EpochStatus_ClaimLost }},
		{name: "no-winner terminal epoch without accept", change: func(f *deliveryFixture) {
			f.epoch.Status = model.EpochStatus_ClaimNoWinner
		}},
		{name: "unreadable epoch preserves witness", change: func(*deliveryFixture) {}, epochErr: epochFailure, keep: true},
		{name: "disabled application", change: func(f *deliveryFixture) { f.app.Enabled = false }},
		{name: "removed application", change: func(f *deliveryFixture) { f.repo.apps = nil }},
		{
			name: "incomplete inventory", keep: true, err: inventoryFailure,
			change: func(f *deliveryFixture) {
				f.repo.apps = nil
				f.repo.boundaryError = inventoryFailure
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			path, tournament, match, local, _, _ := witnessMatchFixture(f)
			key, err := disputeMoveKey(path, tournament, match, local, proveDisputeLeaf)
			require.NoError(t, err)
			guarded := leafWitness{data: []byte{9}, expiresAt: 130}
			f.d.disputeWorker = &disputeWorker{witnesses: map[disputeWorkKey]leafWitness{key: guarded}}
			f.d.repository = omittedWitnessInventory{deliveryRepoFake: f.repo, epochErr: tc.epochErr}
			tc.change(f)

			calls, err := f.d.scanDisputeCandidates(t.Context(), f.block, f.block, nil)
			require.ErrorIs(t, err, tc.err)
			require.Empty(t, calls)
			if tc.keep {
				require.Equal(t, guarded, f.d.disputeWorker.witnesses[key])
			} else {
				require.NotContains(t, f.d.disputeWorker.witnesses, key)
			}
		})
	}
}

func TestLeafWitnessScanPreservesOnErrorAndDiscardsOnSealChange(t *testing.T) {
	t.Run("incomplete application scan preserves witness", func(t *testing.T) {
		f := newDeliveryFixture(t)
		var logs bytes.Buffer
		f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		path, tournament, match, local, _, _ := witnessMatchFixture(f)
		key, err := disputeMoveKey(path, tournament, match, local, proveDisputeLeaf)
		require.NoError(t, err)
		guarded := leafWitness{data: []byte{0xde, 0xad, 0xbe, 0xef}, expiresAt: 130}
		f.d.disputeWorker = &disputeWorker{logger: f.d.Logger, witnesses: map[disputeWorkKey]leafWitness{key: guarded}}
		readErr := errors.New("provider read failed")
		f.consensus.On("GetCurrentSealedEpoch", mock.Anything).Return(CurrentSealedEpoch{}, readErr).Once()

		calls, err := f.d.scanDisputeCandidates(t.Context(), f.block, f.block, nil)
		require.ErrorIs(t, err, readErr)
		require.Empty(t, calls)
		require.Equal(t, guarded, f.d.disputeWorker.witnesses[key])
		require.NotContains(t, logs.String(), "deadbeef", "the witness bytes must not go to the log")
	})

	t.Run("changed sealed fields invalidate old witness key", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*disputePath, *model.Match)
		}{
			{"agree state", func(_ *disputePath, m *model.Match) {
				m.Snapshot.Sealed.AgreeState, m.LeafSeal.AgreeState = common.Hash{0xaa}, common.Hash{0xaa}
			}},
			{"final state one", func(_ *disputePath, m *model.Match) {
				m.Snapshot.Sealed.FinalStateOne, m.LeafSeal.FinalStateOne = common.Hash{0xbb}, common.Hash{0xbb}
			}},
			{"final state two", func(_ *disputePath, m *model.Match) {
				m.Snapshot.Sealed.FinalStateTwo, m.LeafSeal.FinalStateTwo = common.Hash{0xcc}, common.Hash{0xcc}
			}},
			{"position", func(_ *disputePath, m *model.Match) {
				m.Snapshot.Sealed.DivergencePosition, m.LeafSeal.DivergencePosition = model.Uint256{7}, model.Uint256{7}
			}},
			{"generation", func(p *disputePath, _ *model.Match) { p.generation = common.Hash{0xdd} }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newDeliveryFixture(t)
				worker := &disputeWorker{logger: f.d.Logger}
				f.d.disputeWorker = worker
				path, tournament, match, local, one, two := witnessMatchFixture(f)
				oldKey, err := disputeMoveKey(path, tournament, match, local, proveDisputeLeaf)
				require.NoError(t, err)
				worker.witnesses = map[disputeWorkKey]leafWitness{oldKey: {data: []byte{9}, expiresAt: 130}}

				tc.mutate(&path, match)
				scan := new(leafWitnessScan)
				path.witnessScan = scan
				call, err := f.d.disputeMatchCall(
					t.Context(), path, tournament, match, nil, disputeOpening{}, local, one, two, waitForDisputeMove,
				)
				require.NoError(t, err)
				require.Nil(t, call, "witness from different sealed fields must not be used")
				require.NotNil(t, worker.best, "the new sealed fields must offer a fresh proof")
				require.NotEqual(t, oldKey, worker.best.key)
				worker.finishLeafWitnessScan(path.app.ID, scan.seen)
				require.NotContains(t, worker.witnesses, oldKey)
			})
		}
	})

	t.Run("advanced epoch discards old witness", func(t *testing.T) {
		f := newDeliveryFixture(t)
		admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
		path, tournament, match, local, _, _ := witnessMatchFixture(f)
		key, err := disputeMoveKey(path, tournament, match, local, proveDisputeLeaf)
		require.NoError(t, err)
		f.d.disputeWorker = &disputeWorker{logger: f.d.Logger,
			witnesses: map[disputeWorkKey]leafWitness{key: {data: []byte{9}, expiresAt: 130}}}
		nextEpoch := resultTestEpoch(model.EpochStatus_ClaimComputed)
		nextEpoch.Index = f.epoch.Index + 1
		nextTournament := common.HexToAddress("0x201")
		nextEpoch.TournamentAddress = &nextTournament
		view := resultTestSnapshot(nextEpoch, false)
		f.snapshot(view)
		f.repo.On("GetEpoch", mock.Anything, f.app.IApplicationAddress.Hex(), nextEpoch.Index).Return(nextEpoch, nil)
		f.repo.publishRoot(f.app, nextEpoch, 100)
		f.d.recentDisputeRoots = map[recentDisputeRootKey]recentTournament{
			{application: f.app.ID, epoch: nextEpoch.Index, root: nextTournament, head: f.block}: {
				generation: common.Hash{0x55},
				batch: &repository.TournamentEventBatch{Tournament: &model.Tournament{
					Address: nextTournament, ApplicationID: f.app.ID, EpochIndex: nextEpoch.Index,
					MaxLevel: model.TournamentLevelCount, Kind: model.TournamentKindNonLeaf,
					Height: repotest.CanonicalPRTRootHeight, Log2Step: repotest.CanonicalPRTRootLog2Step,
				}},
			},
		}

		calls, err := f.d.scanDisputeCandidates(t.Context(), f.block, f.block, nil)
		require.NoError(t, err)
		require.Empty(t, calls)
		require.Empty(t, f.d.disputeWorker.witnesses)
	})

	t.Run("stop clears witnesses and step error hides witness bytes", func(t *testing.T) {
		worker := &disputeWorker{logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			witnesses: map[disputeWorkKey]leafWitness{{application: 7}: {data: []byte{0xde, 0xad, 0xbe, 0xef}, expiresAt: 130}}}
		require.NoError(t, worker.stop())
		require.Empty(t, worker.witnesses)

		echoed := fmt.Errorf("provider echoed calldata 0xdeadbeefcafebabe: %w", txsender.ErrInconclusive)
		wrapped := &stepPublicationError{cause: echoed}
		require.Equal(t, "PRT STEP publication failed", wrapped.Error())
		require.NotContains(t, wrapped.Error(), "deadbeefcafebabe")
		require.ErrorIs(t, wrapped, txsender.ErrInconclusive)
	})
}

func TestDisputePassDropsHandoffAndInventoryAtSameHead(t *testing.T) {
	f := newDeliveryFixture(t)
	key := disputeWorkKey{application: f.app.ID, match: common.Hash{1}}
	w := &disputeWorker{logger: f.d.Logger}
	f.d.disputeWorker = w
	w.active = completedDisputeWork(disputeWorkRequest{key: key, handoff: true},
		disputeWorkResult{data: disputePreparation{data: []byte{1, 2, 3}}})
	f.d.defensesScannedAt, f.d.freshDefenses = f.block, []plannedAction{{}}
	f.d.defenseInventoryErr = errors.New("last inventory read")
	const readsDuringFirstPass = 2
	cut := errors.New("stop the pass after reading the handoff")
	f.backend.onHeader = func(context.Context) error {
		for range readsDuringFirstPass {
			result, ok := f.d.disputeHandoff(key)
			require.True(t, ok)
			require.Equal(t, []byte{1, 2, 3}, result.data)
		}
		require.Nil(t, w.handoff, "a result is transferred out of the worker once")
		return cut
	}
	require.ErrorIs(t, f.d.tick(t.Context()), cut)
	require.Empty(t, f.d.freshDefenses)
	require.Empty(t, f.d.defensesScannedAt)
	require.NoError(t, f.d.defenseInventoryErr)
	f.backend.onHeader = func(context.Context) error {
		_, ok := f.d.disputeHandoff(key)
		require.False(t, ok, "the following pass at the same head has no old bytes")
		return cut
	}
	require.ErrorIs(t, f.d.tick(t.Context()), cut)
}

func TestDisputeEvidenceSkipsOnlyWrappedLocalHandoffWait(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	scope := actionID{ApplicationID: f.app.ID, Application: f.app.IApplicationAddress,
		Target: common.Address{7}, Kind: defendDispute}
	local := &disputeEvidenceError{scope: scope, cause: fmt.Errorf("unavailable tree: %w", errDisputeDataUnavailable)}
	f.d.reportDisputeEvidence(scope, f.block, local)
	require.Empty(t, logs.String())

	f.d.reportDisputeEvidence(scope, f.block, &disputeEvidenceError{scope: scope,
		cause: errors.Join(local, errors.New("provider unavailable"))})
	require.Contains(t, logs.String(), "prt_tournament_evidence_incomplete")
	require.Contains(t, logs.String(), "provider unavailable")
	require.NotContains(t, logs.String(), "unavailable tree")
}

func completedDisputeWork(request disputeWorkRequest, result disputeWorkResult) *activeDisputeWork {
	done := make(chan disputeWorkResult, 1)
	done <- result
	return &activeDisputeWork{request: request, cancel: func() {}, done: done}
}

func witnessMatchFixture(
	f *deliveryFixture,
) (disputePath, *model.Tournament, *model.Match, common.Hash, CommitmentStanding, CommitmentStanding) {
	path := disputePath{app: f.app, epoch: f.epoch, head: f.block,
		assessment: f.d.deployments.capture(deploymentIdentity(f.app)).snapshot}
	tournament := &model.Tournament{Address: common.Address{1}, Kind: model.TournamentKindLeaf}
	local := common.Hash{1}
	match := &model.Match{CommitmentOne: local, CommitmentTwo: common.Hash{2},
		Snapshot: model.MatchSnapshot{AsOfBlock: f.block.Number, Phase: model.MatchPhaseSealed,
			TimeoutOutcome: model.MatchTimeoutNone, Sealed: &model.MatchSealedSnapshot{}},
		LeafSeal: &model.LeafMatchSeal{BlockNumber: 100, DeadlineOne: 130, DeadlineTwo: 135, EliminableAt: 135}}
	match.IDHash = crypto.Keccak256Hash(match.CommitmentOne[:], match.CommitmentTwo[:])
	return path, tournament, match, local,
		CommitmentStanding{ClockRunning: true, ClockDeadline: 130},
		CommitmentStanding{ClockRunning: true, ClockDeadline: 135}
}
