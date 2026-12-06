// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestPrtLeafWitnessReplacesPendingStep(t *testing.T) {
	for _, test := range []struct {
		name         string
		tip, cap     int64
		signatures   int
		childWaiting bool
	}{
		{name: "retransmit", tip: 1, cap: 3, signatures: 1},
		{name: "replace fees", tip: 3, cap: 5, signatures: 2},
		{name: "retransmit after incomplete child view", tip: 1, cap: 3, signatures: 1, childWaiting: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, view, match, opening, observeMined := preparePendingStep(t)
				ctx := t.Context()
				replay := &childPlannerReplay{}
				f.d.disputeReplay = replay
				f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
				f.d.delivery = f.d
				f.d.disputeAttempts = make(chan knownDisputeAttempt, 2)

				abi, err := itournament.ITournamentMetaData.GetAbi()
				require.NoError(t, err)
				chainView, err := f.factory.CreateTournamentAdapter(match.TournamentAddress)
				require.NoError(t, err)
				adapter, ok := chainView.(*tournamentAdapterMock)
				require.True(t, ok)
				assertSealedRead := func(block txsender.BlockRef) {
					adapter.AssertCalled(t, "MatchSnapshot", siblingEvidenceCallOpts(block.Hash),
						[32]byte(match.CommitmentOne), [32]byte(match.CommitmentTwo))
				}
				// The replay fixture supplies one byte. Pack the expected STEP with the release ABI.
				witness := []byte{0xaa}
				want, err := abi.Pack("winLeafMatch", itournament.MatchId{
					CommitmentOne: match.CommitmentOne, CommitmentTwo: match.CommitmentTwo,
				}, opening.Left, opening.Right, witness)
				require.NoError(t, err)
				backend := &pendingStepBackend{deliveryBackendFake: f.backend, tip: 1, calldata: want}
				nextHead := func() { updatePRTView(f, f.block.Number+1, view) }
				signatures := 0
				factory := deliverySigningFactory{TransactOptsFactory: f.d.txOptsFactory, afterSign: func() {
					signatures++
					nextHead()
				}}
				f.d.sender, err = txsender.New[actionID](backend, factory, 31337, f.d.deliveryPolicy, f.d.guardPublication, f.d.Logger)
				require.NoError(t, err)

				initial := f.block
				// Later passes sample a newer head and read the events after the stored prefix.
				adapter.On("RetrieveAllEvents", mock.Anything, mock.MatchedBy(func(query TournamentEventQuery) bool {
					return query.Start == initial.Number+1 && query.End == f.block.Number
				})).Return(&TournamentEvents{}, nil)
				require.NoError(t, f.d.tick(ctx))
				synctest.Wait()
				require.Equal(t, 1, replay.witnessCalls)
				require.Empty(t, f.backend.published, "the replay and the first POST use different passes")
				require.NoError(t, f.d.tick(ctx))
				require.Len(t, f.backend.published, 1)
				require.Len(t, f.d.disputeAttempts, 1)
				first := <-f.d.disputeAttempts
				original := f.backend.published[0]
				require.Equal(t, []txsender.BlockRef{initial, f.block}, backend.preflights)
				assertSealedRead(initial)
				assertSealedRead(f.block)
				require.Equal(t, proveDisputeLeaf, first.action.Move)
				require.Equal(t, match.IDHash, first.action.Match)
				require.Equal(t, big.NewInt(3), original.GasFeeCap())
				require.Equal(t, big.NewInt(1), original.GasTipCap())

				if test.childWaiting {
					// Omit only the child view. The application's root scan
					// and the rest of the application inventory still succeed.
					index := slices.IndexFunc(adapter.ExpectedCalls, func(call *mock.Call) bool { return call.Method == "Descriptor" })
					require.GreaterOrEqual(t, index, 0)
					descriptor := adapter.ExpectedCalls[index]
					healthy := descriptor.ReturnArguments
					previousHook := descriptor.RunFn
					reads := 0
					descriptor.Return(TournamentDescriptor{}, errProtocolWait)
					descriptor.Run(func(mock.Arguments) { reads++ })

					held := maps.Clone(f.d.disputeWorker.witnesses)
					require.Len(t, held, 1)
					require.NoError(t, f.d.tick(ctx))
					synctest.Wait()
					require.Positive(t, reads, "the child read must reach its protocol wait")
					require.Equal(t, held, f.d.disputeWorker.witnesses, "an incomplete scan cannot retire the witness")
					require.Len(t, backend.preflights, 2, "an incomplete view cannot authorize another STEP")
					require.Len(t, f.backend.published, 1)
					require.Empty(t, f.d.disputeAttempts)
					require.Equal(t, 1, replay.witnessCalls)
					descriptor.Return(healthy...).Run(previousHook)
				}

				if test.signatures > 1 {
					backend.tip = test.tip
				} else {
					// The sender can reuse the signature. Advance after its first preflight instead.
					backend.afterPreflight = nextHead
				}
				before := f.block
				require.NoError(t, f.d.tick(ctx))
				synctest.Wait()
				require.Len(t, f.backend.published, 2)
				require.Len(t, f.d.disputeAttempts, 1)
				second := <-f.d.disputeAttempts
				sent := f.backend.published[1]
				last := f.block
				require.Equal(t, before.Number+1, last.Number)
				require.Equal(t, []txsender.BlockRef{before, last}, backend.preflights[2:])
				assertSealedRead(last)
				require.Equal(t, first.action, second.action)
				require.Equal(t, first.nonce, second.nonce)
				for _, tx := range f.backend.published {
					require.Equal(t, original.Nonce(), tx.Nonce())
					require.Equal(t, &match.TournamentAddress, tx.To())
					require.Zero(t, tx.Value().Sign())
					require.Equal(t, want, tx.Data())
				}
				require.Equal(t, big.NewInt(test.cap), sent.GasFeeCap())
				require.Equal(t, big.NewInt(test.tip), sent.GasTipCap())
				require.Equal(t, test.signatures, signatures)
				if test.signatures == 1 {
					require.Equal(t, f.backend.raw[0], f.backend.raw[1], "the retransmission uses the original envelope")
				} else {
					require.NotEqual(t, original.Hash(), sent.Hash())
				}
				require.Equal(t, 1, replay.witnessCalls, "neither pending path prepares another witness")
				require.Len(t, f.d.disputeWorker.witnesses, 1)

				// Simulate the local transaction's inclusion and the complete observer projection.
				nextHead()
				f.backend.nonce++
				f.d.disputeAttempts <- second
				client, ok := f.d.client.(*ethClientMock)
				require.True(t, ok)
				client.On("TransactionReceipt", mock.Anything, sent.Hash()).Return(&types.Receipt{
					TxHash: sent.Hash(), Status: types.ReceiptStatusSuccessful, BlockHash: f.block.Hash,
					BlockNumber: new(big.Int).SetUint64(f.block.Number),
				}, nil).Once()
				f.d.diagnoseDisputeAttempts(ctx)
				require.Empty(t, f.d.receiptDiagnostics)
				require.Len(t, f.d.disputeWorker.witnesses, 1, "the sender receipt alone does not change the match")
				observeMined(sent)
				require.NoError(t, f.d.tick(ctx))
				require.Empty(t, f.d.disputeWorker.witnesses, "a complete scan retires the STEP witness")
				require.Len(t, f.backend.published, 2)
				require.Equal(t, 1, replay.witnessCalls)
			})
		})
	}
}

func TestSelectedStepHidesPublicationErrorText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, _, match, opening, _ := preparePendingStep(t)
		ctx := t.Context()
		var logs bytes.Buffer
		f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		replay := &childPlannerReplay{}
		f.d.disputeReplay = replay
		f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
		f.d.delivery = f.d

		abi, err := itournament.ITournamentMetaData.GetAbi()
		require.NoError(t, err)
		// Match the exact STEP call, including the single byte from the replay fixture.
		calldata, err := abi.Pack("winLeafMatch", itournament.MatchId{
			CommitmentOne: match.CommitmentOne, CommitmentTwo: match.CommitmentTwo,
		}, opening.Left, opening.Right, []byte{0xaa})
		require.NoError(t, err)
		echoed := common.Bytes2Hex(calldata)
		reply := fmt.Errorf("provider repeated STEP calldata 0x%s", echoed)
		backend := &pendingStepBackend{deliveryBackendFake: f.backend, tip: 1, calldata: calldata, preflightErr: reply}
		f.d.sender, err = txsender.New[actionID](backend, f.d.txOptsFactory, 31337, f.d.deliveryPolicy, f.d.guardPublication, f.d.Logger)
		require.NoError(t, err)

		require.NoError(t, f.d.tick(ctx))
		synctest.Wait()
		require.Equal(t, 1, replay.witnessCalls)
		require.Empty(t, backend.preflights, "the first pass prepares the witness")
		require.Empty(t, f.backend.published)

		err = f.d.tick(ctx)
		require.Equal(t, []txsender.BlockRef{f.block}, backend.preflights, "the selected STEP reached the publication preflight")
		require.Empty(t, f.backend.published)
		require.ErrorIs(t, err, reply)
		require.ErrorContains(t, err, "PRT STEP publication failed")
		require.NotContains(t, err.Error(), echoed)
		require.Contains(t, logs.String(), "level=WARN")
		require.Contains(t, logs.String(), "condition=prt_dispute_publication_refused")
		require.Contains(t, logs.String(), "match="+match.IDHash.Hex())
		require.Contains(t, logs.String(), `error="PRT STEP publication failed"`)
		require.NotContains(t, logs.String(), echoed)
	})
}

func TestDisputeScanDropsUnusedChildArtifactWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, _, _, opening, _ := preparePendingStep(t)
		f.d.disputeReplay = &childPlannerReplay{}
		f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
		f.d.delivery = f.d

		// The fixture has one live child at base cycle zero. The other
		// write belongs to a child position the same scan no longer needs.
		live := repository.ChildOpeningKey{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index}
		obsolete := live
		obsolete.BaseCycle = model.Uint256{1 << childDisputeHeight}
		kept := &childArtifactWrite{opening: opening, periods: map[uint64]childPeriodWrite{0: {payload: []byte{0x01}}}}
		f.d.childArtifactWrites = map[repository.ChildOpeningKey]*childArtifactWrite{
			live:     kept,
			obsolete: {periods: map[uint64]childPeriodWrite{0: {payload: []byte{0x02}}}},
		}

		require.NoError(t, f.d.tick(t.Context()))
		synctest.Wait()
		require.NotContains(t, f.d.childArtifactWrites, obsolete)
		require.Len(t, f.d.childArtifactWrites, 1)
		require.Same(t, kept, f.d.childArtifactWrites[live])
	})
}

type pendingStepBackend struct {
	*deliveryBackendFake
	tip            int64
	calldata       []byte
	preflights     []txsender.BlockRef
	afterPreflight func()
	preflightErr   error
}

func (b *pendingStepBackend) Tip(context.Context) (*big.Int, error) { return big.NewInt(b.tip), nil }

func (b *pendingStepBackend) Call(ctx context.Context, msg ethereum.CallMsg, block txsender.BlockRef) ([]byte, error) {
	if !bytes.Equal(msg.Data, b.calldata) {
		return b.deliveryBackendFake.Call(ctx, msg, block)
	}
	b.preflights = append(b.preflights, block)
	if after := b.afterPreflight; after != nil {
		b.afterPreflight = nil
		after()
	}
	return nil, b.preflightErr
}

func preparePendingStep(t *testing.T) (
	*deliveryFixture, daveConsensusSnapshot, *model.Match, repository.ChildOpening, func(*types.Transaction),
) {
	t.Helper()
	f := newDeliveryFixture(t)
	admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
	f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, f.app.IApplicationAddress.Hex()).Return((*uint64)(nil), nil).Maybe()
	view := resultTestSnapshot(f.epoch, false)
	view.stage.IsFinished = false
	f.snapshot(view)
	root := &model.Tournament{Address: *f.epoch.TournamentAddress, ApplicationID: f.app.ID,
		EpochIndex: f.epoch.Index, MaxLevel: 2, Kind: model.TournamentKindNonLeaf, Height: repotest.CanonicalPRTRootHeight,
		Log2Step: repotest.CanonicalPRTRootLog2Step, StartInstant: f.epoch.LastBlock}
	local, peer := *f.epoch.Commitment, [32]byte{0x42}
	parent := siblingEvidenceParent(root.Address, f.block.Number, local, peer)
	creation := siblingEvidenceCreation(root.Address, parent, [20]byte{0x12, 0x34}, f.chainRef(105), 0)
	rootAdapter := &tournamentAdapterMock{}
	f.factory.On("CreateTournamentAdapter", root.Address).Return(rootAdapter, nil)
	rootAdapter.On("CommitmentStanding", mock.Anything, [32]byte(local)).
		Return(CommitmentStanding{Joined: true, FinalState: *f.epoch.MachineHash}, nil)
	f.backend.onHeader = func(context.Context) error {
		current := *parent
		current.Snapshot.AsOfBlock = f.block.Number
		key := recentDisputeRootKey{application: f.app.ID, epoch: f.epoch.Index, root: root.Address, head: f.block}
		f.d.recentDisputeRoots[key] = recentTournament{generation: [32]byte{0x51},
			children: []*itournament.ITournamentNewInnerTournament{creation},
			batch: &repository.TournamentEventBatch{Tournament: root, Matches: []*model.Match{&current},
				Commitments: []*model.Commitment{{Commitment: local, FinalStateHash: *f.epoch.MachineHash}, {Commitment: peer}}}}
		return nil
	}
	// Reuse the stored creation and participants from the child fixture, with
	// both leaf clocks running and fresh snapshots at every requested head.
	match, opening := f.expectHealthyChildTimeout(t, root, parent, creation, 1)
	match.LeafSeal.DeadlineOne, match.LeafSeal.DeadlineTwo, match.LeafSeal.EliminableAt = 130, 135, 135
	raw, err := f.factory.CreateTournamentAdapter(creation.ChildTournament)
	require.NoError(t, err)
	adapter, ok := raw.(*tournamentAdapterMock)
	require.True(t, ok)
	expectChildRead := mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockHash == f.block.Hash && opts.BlockNumber == nil && !opts.Pending
	})
	for _, call := range adapter.ExpectedCalls {
		call.Arguments[0] = expectChildRead
		call.Times(0)
		switch call.Method {
		case "CommitmentStanding":
			standing, ok := call.ReturnArguments[0].(CommitmentStanding)
			require.True(t, ok)
			standing.ClockDeadline = match.LeafSeal.DeadlineTwo
			if call.Arguments[1] == [32]byte(match.CommitmentOne) {
				standing.ClockDeadline = match.LeafSeal.DeadlineOne
			}
			call.Return(standing, nil)
		case "MatchSnapshot":
			sealed, ok := call.ReturnArguments[0].(ObservedMatchSnapshot)
			require.True(t, ok)
			sealed.TimeoutOutcome = model.MatchTimeoutNone
			call.Return(sealed, nil)
		}
	}
	filter := repository.TournamentFilter{EpochIndex: &f.epoch.Index, ParentTournamentAddress: &root.Address}
	children, _, err := f.repo.ListTournaments(t.Context(), f.app.IApplicationAddress.Hex(), filter, repository.Pagination{}, false)
	require.NoError(t, err)
	require.Len(t, children, 1)
	observeMined := func(tx *types.Transaction) {
		match.DeletionBlockNumber, match.DeletionLogIndex, match.DeletionTxHash = f.block.Number, new(uint64(0)), new(tx.Hash())
		match.DeletionReason, match.Winner = model.MatchDeletionReason_STEP, model.WinnerCommitment_ONE
		match.Snapshot = model.MatchSnapshot{AsOfBlock: f.block.Number, Phase: model.MatchPhaseUninitialized,
			TimeoutOutcome: model.MatchTimeoutNone}
		children[0].Snapshot.AsOfBlock = f.block.Number
		counts := f.repo.eventCounts[creation.ChildTournament]
		counts.MatchDeleted++
		counts.StandingChanged++
		f.repo.eventCounts[creation.ChildTournament] = counts
		for _, call := range adapter.ExpectedCalls {
			switch call.Method {
			case "StructuralEventCounts":
				call.Return(structuralEventCounts(counts), nil)
			case "Standing":
				call.Return(TournamentStanding{State: model.TournamentStandingAwaitingClosure, AcceptsJoins: true,
					HasCandidate: true, Candidate: opening.Root}, nil)
			case "MatchSnapshot":
				call.Return(ObservedMatchSnapshot{Phase: model.MatchPhaseUninitialized, TimeoutOutcome: model.MatchTimeoutNone}, nil)
			}
		}
	}
	return f, view, match, opening, observeMined
}

func TestLeafWitnessDiscardedWhenChildCommitmentIsConclusiveAbsent(t *testing.T) {
	f, _, match, opening, _ := preparePendingStep(t)
	ctx := t.Context()
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
	f.d.storedDisputeWorker = &disputeWorker{logger: f.d.Logger}
	path := disputePath{app: f.app, epoch: f.epoch, head: f.block, generation: [32]byte{0x51}}
	tournament := &model.Tournament{Address: match.TournamentAddress, Kind: model.TournamentKindLeaf}
	key, err := disputeMoveKey(path, tournament, match, opening.Root, proveDisputeLeaf)
	require.NoError(t, err)
	f.d.disputeWorker.witnesses = map[disputeWorkKey]leafWitness{key: {data: []byte{0xaa}, expiresAt: 130}}

	// Keep the stored opening so the planner knows the local child root. The
	// complete child tournament view has no local commitment: its only match is
	// a sealed leaf match between two other commitments.
	seal := *match.LeafSeal
	one, two := common.HexToHash("0x81"), common.HexToHash("0x82")
	others := []*model.Commitment{
		{Commitment: one, FinalStateHash: seal.FinalStateOne, BlockNumber: match.BlockNumber},
		{Commitment: two, FinalStateHash: seal.FinalStateTwo, BlockNumber: match.BlockNumber},
	}
	foreign := &model.Match{IDHash: crypto.Keccak256Hash(one[:], two[:]), TournamentAddress: match.TournamentAddress,
		CommitmentOne: one, CommitmentTwo: two, BlockNumber: match.BlockNumber, LeafSeal: &seal}
	addr := match.TournamentAddress.Hex()
	for _, call := range f.repo.ExpectedCalls {
		if call.Method == "ListCommitments" && len(call.Arguments) >= 3 {
			filter, ok := call.Arguments[2].(repository.CommitmentFilter)
			if ok && filter.TournamentAddress != nil && *filter.TournamentAddress == addr {
				call.Return(others, uint64(len(others)), nil)
			}
		}
		if call.Method == "ListMatches" && len(call.Arguments) >= 3 {
			filter, ok := call.Arguments[2].(repository.MatchFilter)
			if ok && filter.TournamentAddress != nil && *filter.TournamentAddress == addr {
				call.Return([]*model.Match{foreign}, uint64(1), nil)
			}
		}
	}
	f.repo.eventCounts[match.TournamentAddress] = repository.TournamentEventCounts{}
	raw, err := f.factory.CreateTournamentAdapter(match.TournamentAddress)
	require.NoError(t, err)
	adapter, ok := raw.(*tournamentAdapterMock)
	require.True(t, ok)
	for _, call := range adapter.ExpectedCalls {
		if call.Method == "StructuralEventCounts" {
			call.Return(structuralEventCounts(repository.TournamentEventCounts{}), nil)
		} else {
			call.Maybe()
		}
	}
	for i, commitment := range others {
		adapter.On("CommitmentStanding", mock.Anything, [32]byte(commitment.Commitment)).Return(CommitmentStanding{
			Joined: true, FinalState: commitment.FinalStateHash, ClockRunning: true,
			ClockDeadline: [2]uint64{seal.DeadlineOne, seal.DeadlineTwo}[i],
		}, nil)
	}
	adapter.On("MatchSnapshot", mock.Anything, [32]byte(one), [32]byte(two)).Return(ObservedMatchSnapshot{
		Phase: model.MatchPhaseSealed, TimeoutOutcome: timeoutWinner(seal.DeadlineOne, seal.DeadlineTwo, f.block.Number),
		Sealed: &SealedMatch{AgreeState: seal.AgreeState, DivergencePosition: new(big.Int), DivergenceCycle: new(big.Int),
			FinalStateOne: seal.FinalStateOne, FinalStateTwo: seal.FinalStateTwo},
	}, nil)
	f.d.recentDisputeRoots = make(map[recentDisputeRootKey]recentTournament)
	require.NoError(t, f.backend.onHeader(ctx))

	calls, err := f.d.scanDisputeCandidates(ctx, f.block, f.block, nil)
	require.NoError(t, err)
	require.Empty(t, calls)
	require.Empty(t, f.d.disputeWorker.witnesses, "a complete scan with no local commitment must discard the witness")
}
