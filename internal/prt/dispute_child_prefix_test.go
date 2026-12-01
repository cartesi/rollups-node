// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestSelectChildReplayUsesOnlyTheNewSnapshot(t *testing.T) {
	facts := repository.ChildFacts{InitialHash: common.Hash{1}, FinalStateHash: common.Hash{2}}
	opening := &repository.ChildOpening{InitialHash: facts.InitialHash, FinalStateHash: facts.FinalStateHash}
	other := &repository.ChildOpening{InitialHash: facts.InitialHash, FinalStateHash: common.Hash{3}}
	partial := &repository.ChildAttempt{Number: 1, FailedCheck: repository.ChildCheckNone, Chunks: make([]repository.ChildPeriodChunk, 1)}
	full := &repository.ChildAttempt{Number: 1, FailedCheck: repository.ChildCheckNone, Chunks: make([]repository.ChildPeriodChunk, 2)}
	marked := &repository.ChildAttempt{Number: 1, FailedCheck: repository.ChildCheckPosition}

	for _, test := range []struct {
		name     string
		snapshot repository.ChildAttemptSnapshot
		want     childReplayPath
	}{
		{"accepted facts take priority", repository.ChildAttemptSnapshot{Opening: opening, Attempt: partial}, reuseChildOpening},
		{"different accepted facts take priority", repository.ChildAttemptSnapshot{Opening: other, Attempt: full}, refuseChildOpening},
		{"marked attempts require continuous replay", repository.ChildAttemptSnapshot{Attempt: marked}, replayChildContinuously},
		{"partial prefix resumes", repository.ChildAttemptSnapshot{Attempt: partial}, resumeChildPrefix},
		{"full prefix needs only a proof", repository.ChildAttemptSnapshot{Attempt: full}, proveCompleteChildPrefix},
		{"missing attempt starts at zero", repository.ChildAttemptSnapshot{}, startChildPrefix},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, selectChildReplay(test.snapshot, facts, childChunkLayout{width: 4, count: 2}))
		})
	}
}

func TestPreparedChildBytesRequireComparisonAfterDurablePrefixGrows(t *testing.T) {
	f := newChildPlannerFixture()
	child := f.batch.Tournament
	work := childCollectionWork{path: f.path, child: child, final: f.end, key: f.key}
	layout, err := childPeriodLayout(childDisputeHeight)
	require.NoError(t, err)
	const attempt = 7
	crashed := repository.ChildSession{ID: uuid.New()}
	ours := repository.ChildSession{ID: uuid.New()}
	hash := common.Hash{0x23}
	const width = 1024
	require.EqualValues(t, width, layout.width)
	period := merkle.OpaqueTree(hash, uint32(disputePeriodHeight))
	span := period.Iterated(10).RootHash
	row := repository.ChildPeriodChunk{Periods: bytes.Repeat(hash[:], width), SpanRoot: span, Session: crashed.ID}
	backlog := []repository.ChildPeriodChunk{row}
	backlog[0].Index, backlog[0].Session = 1, ours.ID
	rows := []repository.ChildPeriodChunk{row, row}
	rows[1].Index = 1
	rows[1].EndStateHash[0] = 0x99

	store := &lateChildPrefixStore{read: func() repository.ChildAttemptSnapshot {
		return repository.ChildAttemptSnapshot{Attempt: &repository.ChildAttempt{
			Number: attempt, FailedCheck: repository.ChildCheckNone, Chunks: rows,
		}}
	}}
	store.write = func(number int32, session repository.ChildSession, chunks []repository.ChildPeriodChunk) (int32, error) {
		require.True(t, store.hasRead, "before offering prepared data the job must select durable facts")
		require.EqualValues(t, attempt, number)
		require.Equal(t, ours, session)
		require.Equal(t, backlog, chunks, "durable count greater than the first delayed index cannot clear its bytes")
		return attempt, repository.ErrChildChunkConflict
	}
	f.d.childAttempts, f.d.disputeReplay = store, nil
	result, err := f.d.prepareChildReplay(t.Context(), work, &preparedChildReplay{
		attempt: attempt, session: ours, unwritten: backlog, notice: newChildWriteNotice(work),
	})
	var conflict *childChainCheckError
	require.ErrorAs(t, err, &conflict)
	require.True(t, conflict.retained)
	require.EqualValues(t, attempt, conflict.attempt)
	require.Nil(t, result.childPrepared, "a confirmed semantic conflict discards the prepared range")
}

type lateChildPrefixStore struct {
	repository.ChildAttemptRepository
	read    func() repository.ChildAttemptSnapshot
	write   func(int32, repository.ChildSession, []repository.ChildPeriodChunk) (int32, error)
	hasRead bool
}

func (s *lateChildPrefixStore) GetChildAttempt(
	context.Context, repository.ChildOpeningKey, repository.ChildFacts,
) (repository.ChildAttemptSnapshot, error) {
	s.hasRead = true
	return s.read(), nil
}

func (s *lateChildPrefixStore) StoreChildProgress(
	_ context.Context, _ repository.ChildOpeningKey, _ repository.ChildFacts, n int32, session repository.ChildSession,
	chunks []repository.ChildPeriodChunk, _ int32,
) (int32, error) {
	return s.write(n, session, chunks)
}

func TestChildPreparedWriteAlertsThroughFreshReadOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		f.batch.Tournament.Snapshot.AcceptsJoins = true
		store := &preparedChildStore{readErr: repository.ErrChildDatabaseUnavailable}
		f.d.childAttempts = store
		f.d.disputeReplay = nil // Each retry must keep the already verified material.
		child := f.batch.Tournament
		work := childCollectionWork{path: f.path, child: child, final: f.end, key: f.key, closes: child.StartInstant + child.Allowance}
		facts := work.facts()
		layout, err := childPeriodLayout(childDisputeHeight)
		require.NoError(t, err)
		confirmed, err := encodeChildChunk(t.Context(), disputeHashRuns{{hash: f.end, end: layout.width}}, 0, layout.width)
		require.NoError(t, err)
		session := repository.ChildSession{ID: uuid.New()}
		confirmed.Session = session.ID
		first, last := confirmed, confirmed
		first.Index, last.Index = 1, 2
		prepared := &preparedChildReplay{
			attempt: 1, session: session, unwritten: []repository.ChildPeriodChunk{first, last},
			notice: newChildWriteNotice(work),
		}
		state := &childCollectionState{prepared: map[repository.ChildFacts]*preparedChildReplay{facts: prepared}}
		f.d.childCollections = map[repository.ChildOpeningKey]*childCollectionState{f.key: state}
		store.write = func(number int32, got repository.ChildSession, chunks []repository.ChildPeriodChunk) (int32, error) {
			require.Equal(t, prepared.attempt, number)
			require.Equal(t, session, got)
			require.Equal(t, prepared.unwritten, chunks)
			return number, nil
		}

		listAlertLines := func() []string {
			var lines []string
			for _, line := range strings.Split(f.logs.String(), "\n") {
				if strings.Contains(line, "condition=prt_child_chunk_write_failed") {
					lines = append(lines, line)
				}
			}
			return lines
		}
		// A collector already reported the outage before returning this material.
		prepared.writeFailure(store.readErr).report(f.d.Logger, true)
		require.Empty(t, f.pass(t, nil))
		lines := listAlertLines()
		require.Len(t, lines, 1, "the first prepared retry shares the collector’s rate limit")
		for _, field := range []string{"level=ERROR", "join_close_block=190", "attempt=1", "first_chunk=1", "last_chunk=2"} {
			require.Contains(t, lines[0], field)
		}
		require.Equal(t, 1, store.reads)
		require.Same(t, prepared, state.prepared[facts])
		time.Sleep(5 * time.Second)
		require.Empty(t, f.pass(t, nil))
		require.Equal(t, 2, store.reads)
		require.Len(t, listAlertLines(), 1, "suppress another ERROR within the warning interval")
		require.Same(t, prepared, state.prepared[facts])

		time.Sleep(31 * time.Second)
		require.Empty(t, f.pass(t, nil))
		require.Len(t, listAlertLines(), 2, "emit another ERROR after the warning interval")
		require.Equal(t, 3, store.reads)
		require.Same(t, prepared, state.prepared[facts])
		require.Zero(t, store.writes, "an incomplete fresh read never authorizes a write")

		store.readErr = nil
		store.snapshot = repository.ChildAttemptSnapshot{Attempt: &repository.ChildAttempt{
			Number: prepared.attempt, FailedCheck: repository.ChildCheckNone, Chunks: []repository.ChildPeriodChunk{confirmed},
		}}
		time.Sleep(2 * time.Second)
		require.Empty(t, f.pass(t, nil))
		require.Equal(t, 4, store.reads)
		require.Equal(t, 1, store.writes)
		require.Empty(t, state.prepared, "confirmed progress discards the in-memory copy")
		require.NotContains(t, f.logs.String(), "condition=prt_replay_failed")
		require.Regexp(t, `level=INFO[^\n]*condition=prt_child_chunks_resumed[^\n]*chunks_written=2[^\n]*join_close_block=190`,
			f.logs.String())
	})
}

func TestChildPreparedWriteAlertsWhenInventoryCannotOfferReplay(t *testing.T) {
	discoveryFailure := errors.New("discovery read failed")
	chainFailure := errors.New("sealed epoch read from L1 failed")
	for _, tc := range []struct {
		name         string
		global       bool
		chainFailure error
	}{
		{"cannot list the defending applications", true, nil},
		{"cannot read the defending application", false, nil},
		{"cannot read the sealed epoch from L1", false, chainFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				repo := &deliveryRepoFake{}
				f.d.repository = repo
				if tc.global {
					repo.boundaryError = discoveryFailure
				} else {
					prepareUnavailableDisputeApplication(f, repo, discoveryFailure, tc.chainFailure)
				}
				store := &preparedChildStore{}
				f.d.childAttempts = store
				child := f.batch.Tournament
				work := childCollectionWork{path: f.path, child: child, final: f.end, key: f.key,
					closes: child.StartInstant + child.Allowance}
				facts := work.facts()
				prepared := &preparedChildReplay{
					attempt: 1, unwritten: []repository.ChildPeriodChunk{{Index: 3}}, notice: newChildWriteNotice(work),
				}
				state := &childCollectionState{prepared: map[repository.ChildFacts]*preparedChildReplay{facts: prepared}}
				f.d.childCollections = map[repository.ChildOpeningKey]*childCollectionState{f.key: state}
				if !tc.global {
					// A failure scoped to this application must not alert on the other key.
					other := work
					other.path.app = &model.Application{ID: 2, IApplicationAddress: common.Address{0x22}}
					other.key.ApplicationID = other.path.app.ID
					f.d.childCollections[other.key] = &childCollectionState{prepared: map[repository.ChildFacts]*preparedChildReplay{
						facts: {attempt: 9, notice: newChildWriteNotice(other)},
					}}
				}

				wantFailure := discoveryFailure
				if tc.chainFailure != nil {
					wantFailure = tc.chainFailure
				}
				pass := func() {
					t.Helper()
					calls, err := f.d.scanDisputeCandidates(t.Context(), f.path.head, f.path.policy, nil)
					require.Empty(t, calls)
					require.ErrorIs(t, err, wantFailure)
					require.Same(t, state, f.d.childCollections[f.key])
					require.Same(t, prepared, state.prepared[facts])
					require.Zero(t, store.reads)
					require.Zero(t, store.writes)
				}
				pass()
				const alert = `level=ERROR[^\n]*condition=prt_child_chunk_write_failed[^\n]*join_close_block=190` +
					`[^\n]*error=[^\n]*`
				require.Regexp(t, alert+regexp.QuoteMeta(wantFailure.Error()), f.logs.String(), "the alert includes the cause of the wait")
				require.Equal(t, 1, strings.Count(f.logs.String(), "condition=prt_child_chunk_write_failed"))
				time.Sleep(5 * time.Second)
				pass()
				require.Equal(t, 1, strings.Count(f.logs.String(), "condition=prt_child_chunk_write_failed"))
				time.Sleep(31 * time.Second)
				pass()
				require.Equal(t, 2, strings.Count(f.logs.String(), "condition=prt_child_chunk_write_failed"))
			})
		})
	}
}

func prepareUnavailableDisputeApplication(f *childPlannerFixture, repo *deliveryRepoFake, repoErr, chainErr error) {
	app := f.path.app
	app.Enabled = true
	repo.apps = []*model.Application{app}
	repo.prtRepositoryMock = &prtRepositoryMock{
		deploymentCompletion: func(context.Context, repository.DeploymentIdentity, uint64) (*repository.DeploymentCompletionState, error) {
			return nil, repoErr
		},
	}
	consensus := new(daveConsensusAdapterMock)
	consensus.On("GetCurrentSealedEpoch", mock.Anything).Return(CurrentSealedEpoch{EpochNumber: f.path.epoch.Index}, chainErr)
	factory := new(adapterFactoryMock)
	factory.On("CreateDaveConsensusAdapter", app.IConsensusAddress).Return(consensus, nil)
	f.d.adapterFactory = factory
}

func TestChildPreparedWriteDiscardsMaterialWhenOpeningOrEpochTakesPriority(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		name := "durable opening"
		if terminal {
			name = "terminal epoch"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				f.batch.Tournament.Snapshot.AcceptsJoins = true
				f.d.disputeReplay = nil
				child := f.batch.Tournament
				work := childCollectionWork{path: f.path, child: child, final: f.end, key: f.key,
					closes: child.StartInstant + child.Allowance}
				facts := work.facts()
				other := repository.ChildFacts{InitialHash: facts.InitialHash, FinalStateHash: f.wrong}
				opening, _ := f.repeatedOpening(t)
				store := &preparedChildStore{snapshot: repository.ChildAttemptSnapshot{Opening: &opening}}
				if terminal {
					store.snapshot = repository.ChildAttemptSnapshot{}
					store.readErr = repository.ErrChildEpochTerminal
				}
				f.d.childAttempts = store
				state := &childCollectionState{prepared: map[repository.ChildFacts]*preparedChildReplay{
					facts: {attempt: 1, notice: newChildWriteNotice(work)},
					other: {attempt: 2, notice: newChildWriteNotice(work)},
				}}
				f.d.childCollections = map[repository.ChildOpeningKey]*childCollectionState{f.key: state}

				require.Empty(t, f.pass(t, nil))
				require.Equal(t, 1, store.reads)
				require.Zero(t, store.writes)
				require.Empty(t, state.prepared, "durable resolution discards all material at this key")
				require.Equal(t, terminal, state.terminal)
				if terminal {
					require.Nil(t, state.opening)
				} else {
					require.Equal(t, &opening, state.opening)
				}
			})
		})
	}
}

func TestChildPreparedMarkAfterDatabaseRecovers(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"confirmed mark reports the chain check", nil},
		{"a terminal epoch ends processing", repository.ErrChildEpochTerminal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				child := f.batch.Tournament
				child.Snapshot.AcceptsJoins = true
				work := childCollectionWork{path: f.path, child: child, final: f.end, key: f.key,
					closes: child.StartInstant + child.Allowance}
				facts := work.facts()
				layout, err := childPeriodLayout(childDisputeHeight)
				require.NoError(t, err)
				confirmed, err := encodeChildChunk(t.Context(), disputeHashRuns{{hash: f.end, end: layout.width}}, 0, layout.width)
				require.NoError(t, err)
				session := repository.ChildSession{ID: uuid.New()}
				confirmed.Session = session.ID
				attempt := &repository.ChildAttempt{
					Number: 1, FailedCheck: repository.ChildCheckNone, Chunks: []repository.ChildPeriodChunk{confirmed},
				}
				unconfirmed := confirmed
				unconfirmed.Index++
				prepared := &preparedChildReplay{
					attempt: attempt.Number, session: session, notice: newChildWriteNotice(work),
					check: repository.ChildCheckFinal, failure: &childChainCheckError{phase: childCheckPhaseFinal},
					unwritten: []repository.ChildPeriodChunk{unconfirmed},
				}
				state := &childCollectionState{prepared: map[repository.ChildFacts]*preparedChildReplay{facts: prepared}}
				f.d.childCollections = map[repository.ChildOpeningKey]*childCollectionState{f.key: state}
				store := &preparedChildStore{
					snapshot: repository.ChildAttemptSnapshot{Attempt: attempt}, markErr: repository.ErrChildDatabaseUnavailable,
				}
				f.d.childAttempts, f.d.disputeReplay = store, nil

				require.Empty(t, f.pass(t, nil))
				logs := f.logs.String()
				const pendingMarkAlert = `level=ERROR[^\n]*condition=prt_child_chunk_write_failed[^\n]*join_close_block=190` +
					`[^\n]*phase=final[^\n]*failed_check=FINAL[^\n]*`
				line := regexp.MustCompile(pendingMarkAlert).FindString(logs)
				require.NotEmpty(t, line, logs)
				require.NotContains(t, line, "first_chunk=", "a mark does not append the unconfirmed range")
				require.NotContains(t, logs, "condition=prt_child_chain_check_failed")
				require.NotNil(t, state.prepared[facts])

				store.markErr = tc.err
				time.Sleep(5 * time.Second)
				require.Empty(t, f.pass(t, nil))
				require.Equal(t, 2, store.marks)
				require.Zero(t, store.writes)
				require.Empty(t, state.prepared)
				logs = f.logs.String()
				if tc.err != nil {
					require.True(t, state.terminal)
					require.NotContains(t, logs, "condition=prt_child_chain_check_failed")
					return
				}
				require.False(t, state.terminal)
				require.Regexp(t, `level=ERROR[^\n]*condition=prt_child_chain_check_failed[^\n]*failed_check=FINAL`, logs,
					"the write outage must not suppress the confirmed check in the same interval")
			})
		})
	}
}

type preparedChildStore struct {
	repository.ChildAttemptRepository
	snapshot             repository.ChildAttemptSnapshot
	readErr, markErr     error
	reads, writes, marks int
	write                func(int32, repository.ChildSession, []repository.ChildPeriodChunk) (int32, error)
}

func (s *preparedChildStore) GetChildAttempt(
	context.Context, repository.ChildOpeningKey, repository.ChildFacts,
) (repository.ChildAttemptSnapshot, error) {
	s.reads++
	return s.snapshot, s.readErr
}

func (s *preparedChildStore) StoreChildProgress(
	_ context.Context, _ repository.ChildOpeningKey, _ repository.ChildFacts, number int32, session repository.ChildSession,
	chunks []repository.ChildPeriodChunk, _ int32,
) (int32, error) {
	s.writes++
	return s.write(number, session, chunks)
}

func (s *preparedChildStore) MarkChildAttemptFailed(
	_ context.Context, _ repository.ChildOpeningKey, _ repository.ChildFacts, number int32, _ *repository.ChildSession,
	check repository.ChildAttemptCheck, _ int32, _ int,
) (int32, repository.ChildAttemptCheck, error) {
	s.marks++
	if s.markErr != nil {
		return 0, repository.ChildCheckNone, s.markErr
	}
	return number, check, nil
}
