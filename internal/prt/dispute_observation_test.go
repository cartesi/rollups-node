// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"errors"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestRecentTournamentProjectsLeafSealDuringConcurrentObservation(t *testing.T) {
	one, two := common.HexToHash("0x11"), common.HexToHash("0x22")
	matchID := common.HexToHash("0x33")
	agree, tx := common.HexToHash("0x44"), common.HexToHash("0x55")
	// The participant list can already include facts beyond the captured prefix.
	future := &model.Match{BlockNumber: 103, IDHash: common.HexToHash("0xf1")}
	match := &model.Match{BlockNumber: 99, IDHash: matchID, CommitmentOne: one, CommitmentTwo: two,
		LeafSeal:            &model.LeafMatchSeal{BlockNumber: 101, TxHash: tx, AgreeState: agree},
		DeletionBlockNumber: 102, DeletionTxHash: new(common.HexToHash("0x99")), DeletionLogIndex: new(uint64),
		DeletionReason: model.MatchDeletionReason_TIMEOUT}
	f := newEventBatchFixture(t, nil, []*model.Match{match, future})
	f.tournament.Snapshot.AsOfBlock = 101
	events := &TournamentEvents{LeafMatchSealed: []*itournament.ITournamentLeafMatchSealed{{
		MatchIdHash: matchID, One: one, Two: two, AgreeState: agree, DivergencePosition: new(big.Int),
		Raw: types.Log{BlockNumber: 101, TxHash: tx},
	}}}
	opts := mock.MatchedBy(func(opts *bind.CallOpts) bool { return opts.BlockHash == observerFacts(101).Hash })
	f.adapter.On("MatchSnapshot", opts, [32]byte(one), [32]byte(two)).Return(ObservedMatchSnapshot{
		Phase: model.MatchPhaseSealed, TimeoutOutcome: model.MatchTimeoutNone,
		Sealed: &SealedMatch{AgreeState: agree, DivergencePosition: new(big.Int), DivergenceCycle: new(big.Int)},
	}, nil).Once()
	head := observerFacts(101)
	ctx := withLiveBlock(t.Context(), head.Number, head.Hash)
	prefix := uint64(100)
	batch, err := f.s.projectTournamentWindow(ctx, f.app, f.epoch, f.tournament, f.adapter, events, head.Number, nil, &prefix)
	require.NoError(t, err)
	require.Len(t, batch.Matches, 1)
	live := batch.Matches[0]
	require.Equal(t, uint64(101), live.Snapshot.AsOfBlock)
	require.Equal(t, model.MatchPhaseSealed, live.Snapshot.Phase)
	require.Equal(t, tx, live.LeafSeal.TxHash)
	require.Nil(t, live.DeletionTxHash)
	require.NotNil(t, match.DeletionTxHash)
}

func TestRecentTournamentRechecksActionHashBeforeReturning(t *testing.T) {
	f := newEventBatchFixture(t, nil, nil)
	f.tournament.StartInstant = 100
	f.tournament.Snapshot.AsOfBlock = 100
	f.tournament.Snapshot.BondRecovery.Disposition = model.BondDispositionTournamentRunning
	f.adapter.On("StructuralEventCounts", mock.Anything).Return(zeroStructuralEventCounts(), nil).Once()
	f.adapter.On("RetrieveAllEvents", mock.Anything, mock.Anything).Return(&TournamentEvents{}, nil).Once()
	header := &types.Header{Number: big.NewInt(100), Extra: []byte("replacement")}
	client := &ethClientMock{}
	client.On("HeaderByNumber", mock.Anything, big.NewInt(100)).Return(header, nil).Once()
	f.s.client = client
	head := observerFacts(100)
	ctx := withLiveBlock(t.Context(), head.Number, head.Hash)
	recent, err := f.s.completeRecentTournament(ctx, f.app, f.epoch, f.tournament, nil, f.adapter, nil, head)
	require.ErrorIs(t, err, txsender.ErrStale)
	require.Nil(t, recent.batch)
	client.AssertExpectations(t)
}

func (f *eventBatchFixture) serveRecentTournament(cursor uint64, head txsender.BlockRef, recovery BondRecovery) *ethClientMock {
	f.t.Helper()
	row := f.tournament
	row.ApplicationID, row.EpochIndex = f.app.ID, f.epoch.Index
	if row.MaxLevel == 0 {
		row.StartInstant, row.MaxLevel, row.Allowance = 90, 1, 20
	}
	row.Snapshot.AsOfBlock = cursor
	factory := &adapterFactoryMock{}
	factory.On("CreateTournamentAdapter", row.Address).Return(f.adapter, nil).Once()
	f.s.adapterFactory = factory
	f.t.Cleanup(func() { factory.AssertExpectations(f.t) })
	opts := mock.MatchedBy(func(opts *bind.CallOpts) bool { return opts.BlockHash == head.Hash })
	f.adapter.On("Descriptor", opts).Return(TournamentDescriptor{
		BaseCycle: row.BaseCycle.ToBig(), Kind: row.Kind, Height: row.Height, Level: row.Level,
		StartInstant: row.StartInstant, Allowance: row.Allowance,
	}, nil).Once()
	f.adapter.On("Standing", opts).Return(TournamentStanding{State: model.TournamentStandingMatchesActive}, nil).Once()
	f.adapter.On("BondRecovery", opts).Return(recovery, nil).Once()
	client := &ethClientMock{}
	f.s.client = client
	f.t.Cleanup(func() { client.AssertExpectations(f.t) })
	return client
}

func TestReadRecentTournamentCutsPublishedFactsAtSampledBlock(t *testing.T) {
	head := observerFacts(100)
	futureBlock := head.Number + 1
	one := &model.Commitment{BlockNumber: 99, Commitment: common.HexToHash("0x11"), FinalStateHash: common.HexToHash("0xa1")}
	two := &model.Commitment{BlockNumber: 100, Commitment: common.HexToHash("0x22"), FinalStateHash: common.HexToHash("0xa2")}
	later := &model.Commitment{BlockNumber: futureBlock, Commitment: common.HexToHash("0x33"), FinalStateHash: common.HexToHash("0xa3")}
	participants := []*model.Commitment{one, two, later}
	for _, value := range participants {
		value.Snapshot = model.CommitmentSnapshot{AsOfBlock: 105, ClockDeadline: 149}
	}
	match := &model.Match{BlockNumber: 100, IDHash: common.HexToHash("0x44"), CommitmentOne: one.Commitment,
		CommitmentTwo: two.Commitment, DeletionBlockNumber: futureBlock, DeletionTxHash: new(common.HexToHash("0xb1")),
		DeletionLogIndex: new(uint64), DeletionReason: model.MatchDeletionReason_TIMEOUT,
		LeafSeal: &model.LeafMatchSeal{BlockNumber: futureBlock}, Snapshot: model.MatchSnapshot{AsOfBlock: 105}}
	laterMatch := &model.Match{BlockNumber: futureBlock, IDHash: common.HexToHash("0x45"),
		CommitmentOne: common.HexToHash("0x51"), CommitmentTwo: common.HexToHash("0x52")}
	f := newEventBatchFixture(t, participants, []*model.Match{match, laterMatch})
	client := f.serveRecentTournament(105, head, BondRecovery{Disposition: model.BondDispositionTournamentRunning})
	client.On("HeaderByNumber", mock.Anything, big.NewInt(100)).Return(&types.Header{Number: big.NewInt(100)}, nil).Once()
	f.tournament.Snapshot.Standing = model.TournamentStandingRootWinner
	f.tournament.Snapshot.FinishedAtBlock = 105
	f.repo.eventCounts = make(map[common.Address]repository.TournamentEventCounts)
	f.repo.eventCountRead = func(_ int64, _ uint64, addr common.Address, through uint64) {
		counts := repository.TournamentEventCounts{MatchCreated: 1}
		for _, value := range participants {
			if value.BlockNumber <= through {
				counts.CommitmentJoined++
				counts.StandingChanged++
			}
		}
		if laterMatch.BlockNumber <= through {
			counts.MatchCreated++
		}
		if match.LeafSeal.BlockNumber <= through {
			counts.LeafMatchSealed++
		}
		if match.DeletionBlockNumber <= through {
			counts.MatchDeleted++
			counts.StandingChanged++
		}
		f.repo.eventCounts[addr] = counts
	}

	opts := mock.MatchedBy(func(opts *bind.CallOpts) bool { return opts.BlockHash == head.Hash })
	counts := zeroStructuralEventCounts()
	counts.CommitmentJoined.SetUint64(2)
	counts.MatchCreated.SetUint64(1)
	f.adapter.On("StructuralEventCounts", opts).Return(counts, nil).Once()
	for _, value := range participants {
		standing := CommitmentStanding{Joined: value != later, FinalState: value.FinalStateHash, ClockDeadline: 120}
		call := f.adapter.On("CommitmentStanding", opts, [32]byte(value.Commitment)).Return(standing, nil)
		if value == later {
			call.Maybe()
		} else {
			call.Once()
		}
	}
	recentMatch := ObservedMatchSnapshot{Phase: model.MatchPhaseBisecting, Bisecting: &BisectingMatch{
		SegmentStartPosition: new(big.Int), SegmentStartCycle: new(big.Int),
	}}
	f.adapter.On("MatchSnapshot", opts, [32]byte(one.Commitment), [32]byte(two.Commitment)).Return(recentMatch, nil).Once()
	f.adapter.On("MatchSnapshot", opts, [32]byte(laterMatch.CommitmentOne), [32]byte(laterMatch.CommitmentTwo)).
		Return(ObservedMatchSnapshot{Phase: model.MatchPhaseUninitialized}, nil).Maybe()

	recent, err := f.s.readRecentTournament(t.Context(), f.app, f.epoch, f.tournament, nil, head)
	require.NoError(t, err)
	require.Equal(t, model.TournamentStandingMatchesActive, recent.batch.Tournament.Snapshot.Standing)
	require.Zero(t, recent.batch.Tournament.Snapshot.FinishedAtBlock)
	require.Equal(t, uint64(105), f.tournament.Snapshot.FinishedAtBlock)
	require.Equal(t, head.Number, recent.batch.Tournament.Snapshot.AsOfBlock)
	require.Len(t, recent.batch.Commitments, 2, "the join at V+1 is outside the sampled view")
	require.Equal(t, two.Commitment, recent.batch.Commitments[1].Commitment, "include an event at the sampled block")
	require.Equal(t, uint64(120), recent.batch.Commitments[1].Snapshot.ClockDeadline)
	require.Len(t, recent.batch.Matches, 1, "the match created at V+1 is outside the sampled view")
	require.Equal(t, model.MatchPhaseBisecting, recent.batch.Matches[0].Snapshot.Phase)
	require.Nil(t, recent.batch.Matches[0].LeafSeal, "the seal at V+1 is outside the sampled view")
	require.Nil(t, recent.batch.Matches[0].DeletionTxHash, "the deletion at V+1 is outside the sampled view")
	require.NotNil(t, match.DeletionTxHash)
	f.adapter.AssertNotCalled(t, "RetrieveAllEvents", mock.Anything, mock.Anything)

	// Rebuild the same view from independently supplied chain logs and
	// an empty repository. The two reads must expose the same live facts.
	cold := newEventBatchFixture(t, nil, nil)
	coldClient := cold.serveRecentTournament(0, head, BondRecovery{Disposition: model.BondDispositionTournamentRunning})
	coldClient.On("HeaderByNumber", mock.Anything, big.NewInt(100)).Return(&types.Header{Number: big.NewInt(100)}, nil).Once()
	cold.adapter.On("BondValue", opts).Return(big.NewInt(1), nil).Once()
	cold.adapter.On("StructuralEventCounts", opts).Return(counts, nil).Once()
	for _, value := range participants[:2] {
		cold.adapter.On("CommitmentStanding", opts, [32]byte(value.Commitment)).
			Return(CommitmentStanding{Joined: true, FinalState: value.FinalStateHash, ClockDeadline: 120}, nil).Once()
	}
	cold.adapter.On("MatchSnapshot", opts, [32]byte(one.Commitment), [32]byte(two.Commitment)).Return(recentMatch, nil).Once()
	joinEvents := []*itournament.ITournamentCommitmentJoined{
		{Commitment: one.Commitment, FinalStateHash: one.FinalStateHash, Raw: types.Log{BlockNumber: 99}},
		{Commitment: two.Commitment, FinalStateHash: two.FinalStateHash, Raw: types.Log{BlockNumber: 100}},
	}
	events := &TournamentEvents{
		CommitmentJoined: joinEvents,
		MatchCreated: []*itournament.ITournamentMatchCreated{{
			MatchIdHash: match.IDHash, One: one.Commitment, Two: two.Commitment, Raw: types.Log{BlockNumber: 100},
		}},
		StandingChanged: []*itournament.ITournamentStandingChanged{
			{MatchCount: big.NewInt(0), Dangling: one.Commitment, ResultAt: 110, Raw: types.Log{BlockNumber: 99}},
			{MatchCount: big.NewInt(1), Raw: types.Log{BlockNumber: 100}},
		},
	}
	cold.adapter.On("RetrieveAllEvents", mock.Anything, mock.MatchedBy(func(q TournamentEventQuery) bool {
		return q.Start == 90 && q.End == head.Number
	})).Return(events, nil).Once()
	fromCreation, err := cold.s.readNewRecentRoot(
		withLiveBlock(t.Context(), head.Number, head.Hash), cold.app, cold.epoch, cold.tournament.Address, 1, head,
	)
	require.NoError(t, err)
	require.Equal(t, fromCreation.batch.Tournament.Snapshot, recent.batch.Tournament.Snapshot)
	require.Equal(t, fromCreation.batch.Matches[0].Snapshot, recent.batch.Matches[0].Snapshot)
	for i, value := range fromCreation.batch.Commitments {
		require.Equal(t, value.Commitment, recent.batch.Commitments[i].Commitment)
		require.Equal(t, value.Snapshot, recent.batch.Commitments[i].Snapshot)
	}
}

func TestReadRecentTournamentBondRecoveryUsesCapturedPrefix(t *testing.T) {
	for _, test := range []struct {
		name              string
		cursor            uint64
		recoveryBlock     uint64
		publishDuringRead bool
	}{
		{"before view", 105, 98, false},
		{"at view", 105, 100, false},
		{"after view", 105, 103, false},
		{"no recovery", 105, 0, false},
		{"at cursor", 95, 95, false},
		{"in RPC tail", 95, 98, false},
		{"observer publishes the RPC tail after row capture", 95, 98, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			head := observerFacts(100)
			commitment := &model.Commitment{BlockNumber: 91, Commitment: common.HexToHash("0xc1"), FinalStateHash: common.HexToHash("0xf1")}
			f := newEventBatchFixture(t, []*model.Commitment{commitment}, nil)
			recovery := canonicalBondRecovery(model.BondDispositionRecoverable, common.HexToAddress("0xa1"), 1)
			if test.recoveryBlock > 0 && test.recoveryBlock <= head.Number {
				recovery = BondRecovery{Disposition: model.BondDispositionRecovered}
			}
			client := f.serveRecentTournament(test.cursor, head, recovery)
			client.On("HeaderByNumber", mock.Anything, big.NewInt(100)).Return(&types.Header{Number: big.NewInt(100)}, nil).Once()
			if test.recoveryBlock > 0 && test.recoveryBlock <= test.cursor {
				f.tournament.Snapshot.BondRecovery.Disposition = model.BondDispositionRecovered
			} else {
				f.tournament.Snapshot.BondRecovery.Disposition = model.BondDispositionRecoverable
			}
			committedThrough := test.cursor
			var bondReadLimits []uint64
			f.repo.bondRecoveryRead = func(appID int64, epoch uint64, address common.Address, through uint64) (bool, error) {
				require.Equal(t, f.app.ID, appID)
				require.Equal(t, f.epoch.Index, epoch)
				require.Equal(t, f.tournament.Address, address)
				if test.publishDuringRead {
					// The writer has committed its interval before the SQL
					// statement starts. The publisher's captured row is older.
					committedThrough = 105
				}
				bondReadLimits = append(bondReadLimits, through)
				return test.recoveryBlock > 0 && test.recoveryBlock <= min(committedThrough, through), nil
			}
			f.repo.eventCounts = map[common.Address]repository.TournamentEventCounts{
				f.tournament.Address: {CommitmentJoined: 1, StandingChanged: 1},
			}
			opts := mock.MatchedBy(func(opts *bind.CallOpts) bool { return opts.BlockHash == head.Hash })
			counts := zeroStructuralEventCounts()
			counts.CommitmentJoined.SetUint64(1)
			f.adapter.On("StructuralEventCounts", opts).Return(counts, nil).Once()
			f.adapter.On("CommitmentStanding", opts, [32]byte(commitment.Commitment)).
				Return(CommitmentStanding{Joined: true, FinalState: commitment.FinalStateHash}, nil).Once()

			var tailRequests []TournamentEventQuery
			if test.cursor < head.Number {
				events := &TournamentEvents{BondRecovered: []*itournament.ITournamentBondRecovered{{
					Commitment: commitment.Commitment, Payment: big.NewInt(1), Burned: new(big.Int),
					Raw: types.Log{BlockNumber: test.recoveryBlock, TxHash: common.HexToHash("0x82")},
				}}}
				if test.recoveryBlock <= test.cursor {
					events.BondRecovered = nil
				}
				f.adapter.On("RetrieveAllEvents", mock.Anything, mock.MatchedBy(func(q TournamentEventQuery) bool {
					return q.Start == test.cursor+1 && q.End == head.Number
				})).Run(func(args mock.Arguments) {
					tailRequests = append(tailRequests, args.Get(1).(TournamentEventQuery))
				}).Return(events, nil).Once()
			}

			recent, err := f.s.readRecentTournament(t.Context(), f.app, f.epoch, f.tournament, nil, head)
			require.NoError(t, err)
			require.Equal(t, []uint64{min(test.cursor, head.Number)}, bondReadLimits)
			require.Equal(t, recovery.Disposition, recent.batch.Tournament.Snapshot.BondRecovery.Disposition)
			if test.cursor < head.Number {
				require.Len(t, tailRequests, 1)
				require.Equal(t, test.recoveryBlock > test.cursor, tailRequests[0].FindRecovery)
			}
			if test.publishDuringRead {
				require.Equal(t, uint64(105), committedThrough)
				require.Len(t, recent.batch.BondEvents, 1, "the tail still supplies recovery after C")
			}
		})
	}
}

func TestReadRecentTournamentRechecksCanonicalBlockWithNoTail(t *testing.T) {
	head := observerFacts(100)
	f := newEventBatchFixture(t, nil, nil)
	client := f.serveRecentTournament(105, head, BondRecovery{Disposition: model.BondDispositionTournamentRunning})
	client.On("HeaderByNumber", mock.Anything, big.NewInt(100)).
		Return(&types.Header{Number: big.NewInt(100), Extra: []byte("replacement")}, nil).Once()
	f.adapter.On("StructuralEventCounts", mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockHash == head.Hash
	})).Return(zeroStructuralEventCounts(), nil).Once()

	recent, err := f.s.readRecentTournament(t.Context(), f.app, f.epoch, f.tournament, nil, head)
	require.ErrorIs(t, err, txsender.ErrStale)
	require.Nil(t, recent.batch)
	f.adapter.AssertNotCalled(t, "RetrieveAllEvents", mock.Anything, mock.Anything)
}

func TestReadRecentTournamentRejectsViewBeforeCreation(t *testing.T) {
	s, _ := newPRTServiceMock()
	app, epoch := &model.Application{ID: 1}, &model.Epoch{Index: 2}
	tournament := &model.Tournament{ApplicationID: app.ID, EpochIndex: epoch.Index, StartInstant: 101,
		Snapshot: model.TournamentSnapshot{AsOfBlock: 102}}
	factory := &adapterFactoryMock{}
	factory.On("CreateTournamentAdapter", tournament.Address).Return(nil, errors.New("tournament unavailable")).Maybe()
	s.adapterFactory = factory
	_, err := s.readRecentTournament(t.Context(), app, epoch, tournament, nil, observerFacts(100))
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	factory.AssertNotCalled(t, "CreateTournamentAdapter", tournament.Address)
}

func TestReadRecentTournamentRejectsMismatchedCountWithNoTail(t *testing.T) {
	head := observerFacts(100)
	f := newEventBatchFixture(t, nil, nil)
	// Projection reads are only possible if the earlier count check lets the mismatch through.
	for _, call := range f.repo.ExpectedCalls {
		call.Repeatability = 0
		call.Maybe()
	}
	client := f.serveRecentTournament(105, head, BondRecovery{Disposition: model.BondDispositionTournamentRunning})
	client.On("HeaderByNumber", mock.Anything, big.NewInt(100)).Return(&types.Header{Number: big.NewInt(100)}, nil).Maybe()
	counts := zeroStructuralEventCounts()
	counts.MatchAdvanced.SetUint64(1) // The stored prefix has no advance.
	f.adapter.On("StructuralEventCounts", mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockHash == head.Hash
	})).Return(counts, nil).Once()

	recent, err := f.s.readRecentTournament(t.Context(), f.app, f.epoch, f.tournament, nil, head)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.ErrorContains(t, err, tournamentEventMatchAdvanced+" event count mismatch")
	require.Nil(t, recent.batch)
	f.adapter.AssertNotCalled(t, "RetrieveAllEvents", mock.Anything, mock.Anything)
}

func TestReadRecentChildUsesPrefixWhenCursorIsAhead(t *testing.T) {
	head := observerFacts(100)
	joined := &model.Commitment{BlockNumber: head.Number, Commitment: common.HexToHash("0x01"), FinalStateHash: common.HexToHash("0x02")}
	f := newEventBatchFixture(t, []*model.Commitment{joined}, nil)
	root := &model.Tournament{Address: common.HexToAddress("0x200"), Kind: model.TournamentKindNonLeaf, MaxLevel: 2}
	one, two := common.HexToHash("0x11"), common.HexToHash("0x22")
	parent := &model.Match{IDHash: common.HexToHash("0x44"), TournamentAddress: root.Address,
		Snapshot: model.MatchSnapshot{AsOfBlock: head.Number, Phase: model.MatchPhaseSealed,
			Sealed: &model.MatchSealedSnapshot{FinalStateOne: one, FinalStateTwo: two}}}
	child := f.tournament
	child.Level, child.MaxLevel, child.StartInstant, child.Allowance = 1, root.MaxLevel, head.Number, 20
	child.BondValue = model.Uint256{1}
	child.ParentTournamentAddress, child.ParentMatchIDHash = &root.Address, &parent.IDHash
	child.ContestedFinalStateOne, child.ContestedFinalStateTwo = &one, &two
	creation := &TournamentCreation{
		Address: child.Address, BlockHash: head.Hash, BondValue: child.BondValue,
		Descriptor: TournamentDescriptor{Level: child.Level, Kind: child.Kind, Height: child.Height,
			BaseCycle: child.BaseCycle.ToBig(), StartInstant: child.StartInstant, Allowance: child.Allowance},
		ContestedFinalStateOne: &one, ContestedFinalStateTwo: &two,
		Event: model.TournamentCreationEvent{BlockNumber: head.Number, TxHash: common.HexToHash("0x99")},
	}
	client := f.serveRecentTournament(105, head, BondRecovery{Disposition: model.BondDispositionTournamentRunning})
	client.On("HeaderByNumber", mock.Anything, big.NewInt(100)).Return(&types.Header{Number: big.NewInt(100)}, nil).Once()
	opts := mock.MatchedBy(func(opts *bind.CallOpts) bool { return opts.BlockHash == head.Hash })
	f.adapter.On("InnerResult", opts).Return(InnerResult{Disposition: model.InnerTournamentUnsettled}, nil).Once()
	f.repo.eventCountRead = func(_ int64, _ uint64, _ common.Address, through uint64) {
		require.Equal(t, head.Number, through)
	}
	f.repo.eventCounts = map[common.Address]repository.TournamentEventCounts{child.Address: {CommitmentJoined: 1, StandingChanged: 1}}
	counts := zeroStructuralEventCounts()
	counts.CommitmentJoined.SetUint64(1)
	f.adapter.On("StructuralEventCounts", opts).Return(counts, nil).Once()
	f.adapter.On("CommitmentStanding", opts, [32]byte(joined.Commitment)).
		Return(CommitmentStanding{Joined: true, FinalState: joined.FinalStateHash}, nil).Once()

	recent, err := f.s.readRecentChild(t.Context(), f.app, f.epoch, root, parent, child, creation, head)
	require.NoError(t, err)
	require.Equal(t, head.Number, recent.batch.Tournament.Snapshot.AsOfBlock)
	require.Equal(t, creation.Event, *recent.batch.Tournament.CreationEvent)
	require.Len(t, recent.batch.Commitments, 1)
	require.Equal(t, joined.Commitment, recent.batch.Commitments[0].Commitment)
	f.adapter.AssertNotCalled(t, "RetrieveAllEvents", mock.Anything, mock.Anything)
}
