// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestPendingJoinPreservesPriorityDuringLocalRefusal(t *testing.T) {
	for _, refusal := range []string{"epoch prefix", "changed join key"} {
		t.Run(refusal, func(t *testing.T) {
			ctx := t.Context()
			f, held, _ := preparePRTAction(t, joinTournament)
			submitPRTAction(t, f, held)
			laterApp := addDeliveryJoinCandidate(f, 8, 51)
			later, err := f.d.planAction(ctx, laterApp, joinTournament, f.block, f.chainRef(100))
			require.NoError(t, err)
			require.NotNil(t, later)
			require.Greater(t, later.Deadline, held.Deadline)
			earlierApp := addDeliveryJoinCandidate(f, 9, 49)
			earlier, err := f.d.planAction(ctx, earlierApp, joinTournament, f.block, f.chainRef(100))
			require.NoError(t, err)
			require.NotNil(t, earlier)
			require.Less(t, earlier.Deadline, held.Deadline)

			if refusal == "epoch prefix" {
				setPRTTestStop(f, model.ApplicationStatus_MachineHalted, f.epoch.Index+1)
				f.repo.problems[f.app.ID].EpochIndex = f.epoch.Index
			} else {
				// The root still accepts the same commitment, but the payable bond has changed.
				f.factory.On("CreateTournamentAdapter", held.Key.Target).Unset()
				deliveryJoinAdapter(f, f.epoch, 50)
				adapter, err := f.factory.CreateTournamentAdapter(held.Key.Target)
				require.NoError(t, err)
				current := adapter.(*tournamentAdapterMock)
				current.On("BondValue", mock.Anything).Unset()
				current.On("BondValue", mock.Anything).Return(big.NewInt(51), nil)
			}

			_, eligibility, err := f.d.decide(ctx, f.block, held.Key, f.d.observedFacts)
			require.ErrorIs(t, err, txsender.ErrInconclusive)
			require.Equal(t, txsender.ProtocolWait, eligibility)

			pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, candidates: []plannedAction{*later},
				planningPolicy: f.d.observedFacts}
			report, err := f.d.sender.PublishNext(ctx, pass)
			require.NoError(t, err)
			require.False(t, report.Attempted)
			require.Equal(t, &txsender.Current[actionID]{Action: held.Key}, report.Current)
			require.Len(t, f.backend.published, 1)

			pass = &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, candidates: []plannedAction{*earlier},
				planningPolicy: f.d.observedFacts}
			report, err = f.d.sender.PublishNext(ctx, pass)
			require.NoError(t, err)
			require.True(t, report.Attempted)
			require.Equal(t, &txsender.Current[actionID]{Action: earlier.Key}, report.Current)
			require.Len(t, f.backend.published, 2)
			require.Equal(t, f.backend.published[0].Nonce(), f.backend.published[1].Nonce())
		})
	}
}

func TestPendingStageWaitsWhenTheActionKeyDiffers(t *testing.T) {
	f, stage, _ := preparePRTAction(t, stageTournament)
	// The same eligible stage now produces a different action identity from the retained one.
	retained := stage.Key
	retained.Identity = common.HexToHash("0xbad")
	_, eligibility, err := f.d.decide(t.Context(), f.block, retained, f.d.observedFacts)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.Equal(t, txsender.ProtocolWait, eligibility)
}

func TestPendingDefenseWaitsWhenThePreparedActionKeyDiffers(t *testing.T) {
	f := newDeliveryFixture(t)
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
	f.d.storedDisputeWorker = &disputeWorker{logger: f.d.Logger}
	f.d.rootSamples = &rootSampleTestRepository{}
	path := disputePath{app: f.app, epoch: f.epoch, head: f.block, layout: canonicalDisputeLayout(t),
		assessment: deploymentSnapshot{Evidence: compatibleDeploymentEvidence(f.block)}}
	tournament := &model.Tournament{Address: *f.epoch.TournamentAddress, Kind: model.TournamentKindNonLeaf}
	local, peer := common.HexToHash("0x11"), common.HexToHash("0x22")
	match := &model.Match{CommitmentOne: local, CommitmentTwo: peer, IDHash: crypto.Keccak256Hash(local[:], peer[:]),
		Snapshot: model.MatchSnapshot{AsOfBlock: f.block.Number, Phase: model.MatchPhaseBisecting,
			TimeoutOutcome: model.MatchTimeoutNone,
			Bisection:      &model.MatchBisectionSnapshot{Responder: model.CommitmentSideOne}}}
	own := &model.Commitment{Commitment: local, Snapshot: model.CommitmentSnapshot{ClockRunning: true, ClockDeadline: 130}}
	opponent := &model.Commitment{Commitment: peer, Snapshot: model.CommitmentSnapshot{ClockAllowance: 60}}
	batch := &repository.TournamentEventBatch{Tournament: tournament, Matches: []*model.Match{match},
		Commitments: []*model.Commitment{own, opponent}}
	key, err := disputeMoveKey(path, tournament, match, local, advanceDisputeMatch)
	require.NoError(t, err)
	f.d.disputePass = &deliveryPass{disputeDeliveries: map[disputeWorkKey]disputePreparation{key: {data: []byte{1, 2, 3}}}}
	tree := &rootDisputeTree{}
	ready, err := f.d.planDisputeMatches(t.Context(), path, batch, tree, disputeOpening{}, local, nil)
	require.NoError(t, err)
	require.Len(t, ready, 1)

	retained := ready[0].Key
	retained.Identity = common.HexToHash("0xbad")
	calls, err := f.d.planDisputeMatches(t.Context(), path, batch, tree, disputeOpening{}, local, &retained)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.Empty(t, calls)
}

func TestPagedJoinSweepWithholdsNeutralReplacement(t *testing.T) {
	const selection = "selection"
	for _, check := range []string{selection, "recheck after signing"} {
		t.Run(check, func(t *testing.T) {
			f, stage, _ := preparePRTAction(t, stageTournament)
			ctx := t.Context()
			startSweep := func() {
				f.d.deliverySweeps[joinTournament] = &applicationSweep{after: f.app.ID, through: f.app.ID + 10}
			}
			signatures := 0
			factory := deliverySigningFactory{TransactOptsFactory: f.d.txOptsFactory, afterSign: func() {
				signatures++
				if signatures == 2 && check == "recheck after signing" {
					startSweep()
				}
			}}
			var err error
			f.d.sender, err = txsender.New[actionID](f.backend, factory, 31337, f.d.deliveryPolicy, f.d.guardPublication, f.d.Logger)
			require.NoError(t, err)
			before := submitPRTAction(t, f, stage)
			updatePRTView(f, f.block.Number+1, resultTestSnapshot(f.epoch, true))
			eligibility, err := f.d.Recheck(ctx, f.block, stage.Key)
			require.NoError(t, err)
			require.Equal(t, txsender.Obsolete, eligibility, "the held stage is obsolete")

			if check == selection {
				startSweep()
			}
			pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block}
			report, err := f.d.sender.PublishNext(ctx, pass)
			if check == selection {
				require.NoError(t, err)
				require.Equal(t, 1, signatures)
			} else {
				require.ErrorIs(t, err, txsender.ErrInconclusive)
				require.Equal(t, 2, signatures)
			}
			require.False(t, report.Attempted)
			require.Equal(t, before.Current, report.Current)
			require.Equal(t, before.Nonce, report.Nonce)
			require.Len(t, f.backend.published, 1)
		})
	}
}
