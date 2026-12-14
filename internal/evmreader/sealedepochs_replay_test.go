// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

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
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestSealedEpochTransitionValidatesCompletePageBeforeWrites(t *testing.T) {
	const block uint64 = 150
	tournament := common.HexToAddress("0x1234")
	for _, test := range []struct {
		name    string
		indices []uint
		change  func(*idaveconsensus.IDaveConsensusEpochSealed)
	}{
		{name: "empty"},
		{name: "missing first", indices: []uint{2, 3}},
		{name: "missing middle", indices: []uint{1, 3}},
		{name: "missing last", indices: []uint{1, 2}},
		{name: "duplicate", indices: []uint{1, 1, 3}},
		{name: "out of order", indices: []uint{2, 1, 3}},
		{name: "wrong block", indices: []uint{1, 2, 3}, change: func(e *idaveconsensus.IDaveConsensusEpochSealed) {
			e.Raw.BlockNumber++
		}},
		{name: "removed log", indices: []uint{1, 2, 3}, change: func(e *idaveconsensus.IDaveConsensusEpochSealed) {
			e.Raw.Removed = true
		}},
		{name: "wrong block hash", indices: []uint{1, 2, 3}, change: func(e *idaveconsensus.IDaveConsensusEpochSealed) {
			e.Raw.BlockHash = testBlockHash(block + 1)
		}},
		{name: "wrong emitter", indices: []uint{1, 2, 3}, change: func(e *idaveconsensus.IDaveConsensusEpochSealed) {
			e.Raw.Address = app2Addr
		}},
		{name: "missing transaction hash", indices: []uint{1, 2, 3}, change: func(e *idaveconsensus.IDaveConsensusEpochSealed) {
			e.Raw.TxHash = common.Hash{}
		}},
		{name: "wrong lower bound", indices: []uint{1, 2, 3}, change: func(e *idaveconsensus.IDaveConsensusEpochSealed) {
			e.InputIndexLowerBound.SetUint64(1)
		}},
		{name: "wrong upper bound", indices: []uint{1, 2, 3}, change: func(e *idaveconsensus.IDaveConsensusEpochSealed) {
			e.InputIndexUpperBound.SetUint64(1)
		}},
		{name: "wrong tournament", indices: []uint{1, 2, 3}, change: func(e *idaveconsensus.IDaveConsensusEpochSealed) {
			e.Tournament = common.HexToAddress("0x5678")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := newMockRepository()
			dave := newMockDaveConsensus()
			r := &Service{client: canonicalTestClient{}, repository: repo}
			var output bytes.Buffer
			r.Logger = slog.New(slog.NewTextHandler(&output, nil))
			app := newDaveAppContracts(newMockInputBox(), dave)
			app.application.LastEpochCheckBlock = block - 1
			app.application.Status = model.ApplicationStatus_OK
			events := make([]*idaveconsensus.IDaveConsensusEpochSealed, 0, len(test.indices))
			for _, index := range test.indices {
				events = append(events, makeSealedEpochEvent(index, 0, 0, block, tournament))
			}
			if test.change != nil {
				test.change(events[len(events)-1])
			}
			dave.On("GetCurrentSealedEpoch", protectedBlockRange(block-1, block)).
				Return(makeSealedEpochResult(0, 0, 0, tournament), nil).Twice()
			dave.On("GetCurrentSealedEpoch", protectedBlockRange(block, block+1)).
				Return(makeSealedEpochResult(3, 0, 0, tournament), nil).Times(4)
			dave.On("RetrieveSealedEpochs", mock.MatchedBy(func(opts *bind.FilterOpts) bool {
				return opts.Start == block && opts.End != nil && *opts.End == block
			})).Return(events, nil).Twice()

			require.ErrorIs(t, r.processApplicationSealedEpochs(t.Context(), app, block), errInconclusiveEpochView)
			output.Reset()
			require.False(t, r.scanDaveConsensusEpochsAndInputs(t.Context(), []appContracts{withDaveSourceFixture(app)}, block))
			require.Contains(t, output.String(), "level=WARN")
			require.Contains(t, output.String(), "Sealed epoch reads disagree; retrying from the saved cursor")
			require.NotContains(t, output.String(), "level=ERROR")
			require.Empty(t, repo.Calls, "the entire page must be checked before any repository work")
			require.Equal(t, block-1, app.application.LastEpochCheckBlock)
			require.Equal(t, model.ApplicationStatus_OK, app.application.Status)
			dave.AssertExpectations(t)
		})
	}
}

// This fake keeps complete published blocks across restarts. Reads return copies.
type sealedEpochReplayRepository struct {
	*MockRepository
	epochs    map[uint64]*model.Epoch
	stores    []uint64
	failEpoch uint64
	storeErr  error
	cursor    uint64
}

func (r *sealedEpochReplayRepository) GetEpoch(_ context.Context, _ string, index uint64) (*model.Epoch, error) {
	if epoch := r.epochs[index]; epoch != nil {
		copyEpoch := *epoch
		return &copyEpoch, nil
	}
	return nil, nil
}

func (r *sealedEpochReplayRepository) StoreDaveSealedEpochs(
	_ context.Context, _ repository.DaveInputSource, from, through uint64, seals []repository.SealedEpoch,
) error {
	if from != r.cursor {
		return errors.New("unexpected seal cursor")
	}
	for _, seal := range seals {
		if seal.Epoch.Index == r.failEpoch && r.storeErr != nil {
			return r.storeErr
		}
	}
	for _, seal := range seals {
		if seal.Acceptance != nil {
			predecessor := r.epochs[seal.Epoch.Index-1]
			predecessor.AcceptedAtBlock = new(seal.Acceptance.Block)
			predecessor.AcceptedTransactionHash = new(seal.Acceptance.TransactionHash)
		}
		copyEpoch := *seal.Epoch
		r.epochs[seal.Epoch.Index] = &copyEpoch
		r.stores = append(r.stores, seal.Epoch.Index)
	}
	r.cursor = through
	return nil
}

func TestSealedEpochScanReplaysCommittedPrefix(t *testing.T) {
	const (
		cursor      uint64 = 100
		firstBlock  uint64 = 150
		secondBlock uint64 = 175
		head        uint64 = 200
	)
	tournament := common.HexToAddress("0x1234")
	for _, sameBlockFailure := range []bool{true, false} {
		name := "later transition page omitted"
		if sameBlockFailure {
			name = "second seal in same block fails to store"
		}
		t.Run(name, func(t *testing.T) {
			repo := &sealedEpochReplayRepository{
				MockRepository: newMockRepository(),
				cursor:         cursor,
				epochs: map[uint64]*model.Epoch{0: {
					Index: 0, FirstBlock: 10, LastBlock: cursor, Status: model.EpochStatus_Closed, TournamentAddress: &tournament,
				}},
			}
			if sameBlockFailure {
				repo.failEpoch = 2
				repo.storeErr = errors.New("second seal write interrupted")
			}
			dave := newMockDaveConsensus()
			r := &Service{client: canonicalTestClient{}, repository: repo}
			r.Logger = testLogger(t)
			app := newDaveAppContracts(nil, dave)
			app.application.LastEpochCheckBlock = cursor
			app.application.IInputBoxBlock = 10
			app.application.Status = model.ApplicationStatus_OK
			dave.On("GetCurrentSealedEpoch", protectedBlockRange(cursor, firstBlock)).
				Return(makeSealedEpochResult(0, 0, 0, tournament), nil)
			dave.On("GetCurrentSealedEpoch", protectedBlockRange(firstBlock, secondBlock)).
				Return(makeSealedEpochResult(2, 0, 0, tournament), nil)
			dave.On("GetCurrentSealedEpoch", protectedBlockRange(secondBlock, head+1)).
				Return(makeSealedEpochResult(3, 0, 0, tournament), nil)
			firstPage := dave.On("RetrieveSealedEpochs", mock.MatchedBy(func(opts *bind.FilterOpts) bool {
				return opts.Start == firstBlock && opts.End != nil && *opts.End == firstBlock
			})).Return([]*idaveconsensus.IDaveConsensusEpochSealed{
				makeSealedEpochEvent(1, 0, 0, firstBlock, tournament),
				makeSealedEpochEvent(2, 0, 0, firstBlock, tournament),
			}, nil)
			if sameBlockFailure {
				firstPage.Twice()
			} else {
				firstPage.Once()
			}
			secondPage := mock.MatchedBy(func(opts *bind.FilterOpts) bool {
				return opts.Start == secondBlock && opts.End != nil && *opts.End == secondBlock
			})
			if !sameBlockFailure {
				dave.On("RetrieveSealedEpochs", secondPage).Return([]*idaveconsensus.IDaveConsensusEpochSealed{}, nil).Once()
			}
			dave.On("RetrieveSealedEpochs", secondPage).Return([]*idaveconsensus.IDaveConsensusEpochSealed{
				makeSealedEpochEvent(3, 0, 0, secondBlock, tournament),
			}, nil).Once()
			require.Error(t, r.processApplicationSealedEpochs(t.Context(), withCheckedDaveSource(app), head))
			expectedCursor := firstBlock
			if sameBlockFailure {
				expectedCursor = cursor
				require.Nil(t, repo.epochs[1])
				require.Nil(t, repo.epochs[0].AcceptedAtBlock)
			} else {
				require.NotNil(t, repo.epochs[1])
				require.Equal(t, firstBlock, *repo.epochs[0].AcceptedAtBlock)
			}
			require.Equal(t, expectedCursor, repo.cursor)
			require.Equal(t, expectedCursor, app.application.LastEpochCheckBlock)
			require.Equal(t, model.ApplicationStatus_OK, app.application.Status)

			// A validator can compute the committed prefix before the reader restarts.
			var before *model.Epoch
			if epoch := repo.epochs[1]; epoch != nil {
				epoch.Status = model.EpochStatus_ClaimComputed
				epoch.Commitment = new(common.HexToHash("0x4567"))
				epoch.CommitmentProof = []common.Hash{common.HexToHash("0x89ab")}
				before = new(*epoch)
			}
			repo.storeErr = nil
			restarted := &Service{client: canonicalTestClient{}, repository: repo}
			restarted.Logger = testLogger(t)
			app.application.LastEpochCheckBlock = repo.cursor
			require.NoError(t, restarted.processApplicationSealedEpochs(t.Context(), withCheckedDaveSource(app), head))
			require.Equal(t, head, repo.cursor)
			if before != nil {
				require.Equal(t, *before, *repo.epochs[1], "retry must preserve claim and proof progress on the committed prefix")
			}
			require.Equal(t, []uint64{1, 2, 3}, repo.stores, "already sealed rows must not be re-stored")
			require.Equal(t, firstBlock, repo.epochs[2].LastBlock, "the second same-block seal must survive retry")
			require.Equal(t, model.ApplicationStatus_OK, app.application.Status)
			repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			repo.AssertExpectations(t)
			dave.AssertExpectations(t)
		})
	}
}

func TestSealedEpochReplayRejectsConflictingStoredFields(t *testing.T) {
	const block uint64 = 100
	tournament := common.HexToAddress("0x1234")
	for _, field := range []string{"last block", "upper bound", "missing tournament", "different tournament"} {
		t.Run(field, func(t *testing.T) {
			repo := newMockRepository()
			dave := newMockDaveConsensus()
			reader := &Service{client: canonicalTestClient{}, repository: repo}
			var output bytes.Buffer
			reader.Logger = slog.New(slog.NewTextHandler(&output, nil))
			app := newDaveAppContracts(nil, dave)
			app.application.Enabled = true
			app.application.Status = model.ApplicationStatus_OK
			app.application.IInputBoxBlock = 10
			stored := &model.Epoch{Index: 0, FirstBlock: block, LastBlock: block,
				Status: model.EpochStatus_ClaimComputed, TournamentAddress: &tournament}
			switch field {
			case "last block":
				stored.LastBlock++
			case "upper bound":
				stored.InputIndexUpperBound++
			case "missing tournament":
				stored.TournamentAddress = nil
			case "different tournament":
				stored.TournamentAddress = new(common.HexToAddress("0x5678"))
			}
			before := *stored
			dave.On("GetDeploymentBlockNumber", blockRange(block, block+1)).Return(new(big.Int).SetUint64(block), nil).Once()
			expectApplicationDeployment(&app, block, block)
			dave.On("GetCurrentSealedEpoch", protectedBlockRange(block, block+1)).
				Return(makeSealedEpochResult(0, 0, 0, tournament), nil).Twice()
			dave.On("RetrieveSealedEpochs", inputLogBlock(block)).
				Return([]*idaveconsensus.IDaveConsensusEpochSealed{makeSealedEpochEvent(0, 0, 0, block, tournament)}, nil).Once()
			repo.On("StoreSealedEpochs", t.Context(), app.application.ID, uint64(0), block, mock.Anything).
				Run(func(args mock.Arguments) {
					seals := args.Get(4).([]repository.SealedEpoch)
					require.Len(t, seals, 1)
					got := seals[0].Epoch
					require.EqualValues(t, 0, got.Index)
					switch field {
					case "last block":
						require.NotEqual(t, stored.LastBlock, got.LastBlock)
					case "upper bound":
						require.NotEqual(t, stored.InputIndexUpperBound, got.InputIndexUpperBound)
					default:
						require.NotEqual(t, stored.TournamentAddress, got.TournamentAddress)
					}
				}).Return(repository.ErrEpochEvidenceConflict).Once()
			repo.On("GetApplication", t.Context(), app.application.IApplicationAddress.Hex()).Return(app.application, nil).Once()
			repo.On("UpdateApplicationStatus", t.Context(), app.application.ID, model.ApplicationStatus_Corrupted, mock.Anything).
				Return(nil).Once()

			err := reader.processApplicationSealedEpochs(t.Context(), withCheckedDaveSource(app), block)
			require.ErrorContains(t, err, "Dave seal projection conflicts")
			require.Equal(t, before, *stored)
			require.Zero(t, app.application.LastEpochCheckBlock)
			require.Equal(t, model.ApplicationStatus_Corrupted, app.application.Status)
			require.Equal(t, 1, strings.Count(output.String(), "condition=dave_seal_evidence_conflict"))
			repo.AssertExpectations(t)
			dave.AssertExpectations(t)
		})
	}
}

func TestSealedEpochDisappearingTransitionRetriesWithoutProgress(t *testing.T) {
	const block uint64 = 150
	repo := newMockRepository()
	dave := newMockDaveConsensus()
	r := &Service{client: canonicalTestClient{}, repository: repo}
	r.Logger = testLogger(t)
	app := newDaveAppContracts(newMockInputBox(), dave)
	app.application.LastEpochCheckBlock = block - 1
	app.application.IInputBoxBlock = 10
	app.application.Status = model.ApplicationStatus_OK
	tournament := common.HexToAddress("0x1234")
	atTransition := protectedBlockRange(block, block+1)
	page := mock.MatchedBy(func(opts *bind.FilterOpts) bool {
		return opts.Start == block && opts.End != nil && *opts.End == block
	})
	dave.On("GetCurrentSealedEpoch", protectedBlockRange(block-1, block)).
		Return(makeSealedEpochResult(0, 0, 0, tournament), nil).Twice()
	dave.On("GetCurrentSealedEpoch", atTransition).
		Return(makeSealedEpochResult(1, 0, 0, tournament), nil).Once()
	// The transition found by the search disappears when its page is read.
	dave.On("GetCurrentSealedEpoch", atTransition).
		Return(makeSealedEpochResult(0, 0, 0, tournament), nil).Once()
	dave.On("RetrieveSealedEpochs", page).Return([]*idaveconsensus.IDaveConsensusEpochSealed{}, nil).Once()

	err := r.processApplicationSealedEpochs(t.Context(), withCheckedDaveSource(app), block)
	require.ErrorIs(t, err, errInconclusiveEpochView)
	require.ErrorContains(t, err, "incomplete or inconsistent seal events")
	require.Empty(t, repo.Calls, "a disappearing transition cannot store epochs or advance a cursor")
	require.Equal(t, block-1, app.application.LastEpochCheckBlock)
	require.Equal(t, model.ApplicationStatus_OK, app.application.Status)

	// A coherent next tick must recover from the same persisted boundary.
	dave.On("GetCurrentSealedEpoch", atTransition).
		Return(makeSealedEpochResult(1, 0, 0, tournament), nil).Twice()
	dave.On("RetrieveSealedEpochs", page).Return([]*idaveconsensus.IDaveConsensusEpochSealed{
		makeSealedEpochEvent(1, 0, 0, block, tournament),
	}, nil).Once()
	previous := &model.Epoch{Index: 0, LastBlock: 100, Status: model.EpochStatus_Closed}
	repo.On("GetEpoch", t.Context(), app1Addr.Hex(), uint64(0)).Return(previous, nil).Once()
	repo.On("StoreSealedEpochs", t.Context(), app.application.ID, block-1, block, mock.Anything).Return(nil).Once()
	require.NoError(t, r.processApplicationSealedEpochs(t.Context(), withCheckedDaveSource(app), block))
	repo.AssertExpectations(t)
	dave.AssertExpectations(t)
}
