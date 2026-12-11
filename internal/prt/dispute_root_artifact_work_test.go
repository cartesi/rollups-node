// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

const (
	rootTestRead           = "read"
	rootTestWrite          = "write"
	rootTestInput          = "input 18"
	rootTestDigest         = "digest"
	invalidRootPredecessor = "wrong preceding state"
	paddedRootEntry        = "epoch padding"
)

type rootSampleTestRepository struct {
	prtRepository
	key        repository.RootSampleKey
	inputs     map[uint64]*model.Input
	stored     []byte
	digest     *[sha256.Size]byte
	digestErr  error
	written    []byte
	writeErr   error
	operations []string
	beforeRead func(context.Context, string) error
}

func (r *rootSampleTestRepository) GetInput(ctx context.Context, _ string, index uint64) (*model.Input, error) {
	operation := fmt.Sprintf("input %d", index)
	r.operations = append(r.operations, operation)
	if r.beforeRead != nil {
		if err := r.beforeRead(ctx, operation); err != nil {
			return nil, err
		}
	}
	return r.inputs[index], nil
}

func (r *rootSampleTestRepository) GetRootSample(ctx context.Context, key repository.RootSampleKey) ([]byte, error) {
	if key != r.key {
		return nil, fmt.Errorf("unexpected read key %+v", key)
	}
	r.operations = append(r.operations, rootTestRead)
	if r.beforeRead != nil {
		if err := r.beforeRead(ctx, rootTestRead); err != nil {
			return nil, err
		}
	}
	return bytes.Clone(r.stored), nil
}

func (r *rootSampleTestRepository) RootSampleDigest(_ context.Context, key repository.RootSampleKey) (*[sha256.Size]byte, error) {
	if key != r.key {
		return nil, fmt.Errorf("unexpected digest key %+v", key)
	}
	r.operations = append(r.operations, rootTestDigest)
	return r.digest, r.digestErr
}

func (r *rootSampleTestRepository) StoreRootSample(
	_ context.Context, key repository.RootSampleKey, payload []byte,
) (repository.DisputeArtifactReceipt, error) {
	if key != r.key {
		return repository.DisputeArtifactReceipt{}, fmt.Errorf("unexpected write key %+v", key)
	}
	r.operations = append(r.operations, rootTestWrite)
	r.written = bytes.Clone(payload)
	if r.writeErr != nil {
		return repository.DisputeArtifactReceipt{}, r.writeErr
	}
	// Model an acknowledged INSERT separately from the row that a later
	// read can access. The test controls when or whether the row is visible.
	return repository.DisputeArtifactReceipt{Inserted: true, Digest: sha256.Sum256(payload)}, nil
}

type storedRootMoveFixture struct {
	d          *delivery
	repo       *rootSampleTestRepository
	tree       *rootDisputeTree
	match      *model.Match
	tournament *model.Tournament
	path       disputePath
	data       []byte
	payload    []byte
	entry      common.Hash
	replays    int
	log        bytes.Buffer
}

func newStoredRootMoveFixture(t *testing.T, fixed bool) *storedRootMoveFixture {
	t.Helper()
	return storedRootMoveFixtureWithLayout(t, fixed, canonicalDisputeLayout(t))
}

func storedRootMoveFixtureWithLayout(t *testing.T, fixed bool, layout model.PRTLayout) *storedRootMoveFixture {
	t.Helper()
	const epochIndex, inputIndex = 7, 18
	app := &model.Application{ID: 3, IApplicationAddress: common.Address{0xa1}, ConsensusType: model.Consensus_PRT,
		PRTRootLog2Step: new(layout.RootLog2Step())}
	final := common.Hash{0xff}
	epoch := &model.Epoch{
		ApplicationID: app.ID, Index: epochIndex, InputIndexLowerBound: inputIndex, InputIndexUpperBound: inputIndex + 1,
		MachineHash: &final,
	}
	input := &model.Input{EpochApplicationID: app.ID, EpochIndex: epochIndex, Index: inputIndex, MachineHash: &final}
	left, right := common.Hash{0x11}, common.Hash{0x22}
	if fixed {
		left, right = final, final
		input.Status = model.InputCompletionStatus_NotExecuted
		app.MachineStop = &model.ApplicationProblem{Kind: model.ApplicationStatus_MachineHalted, EpochIndex: epochIndex,
			InputIndex: new(uint64(inputIndex - 1))}
	}
	pair := merkle.TreeLeaf(left).Join(merkle.TreeLeaf(right))
	entry := pair.Iterated(layout.BundleHeight() - 1)
	parent := pair.Join(pair)
	root := common.Hash{0x33}
	rival := common.Hash{0x44}
	responder := model.CommitmentSideOne
	if layout.RootHeight()%2 != 0 {
		// A frontier of height two has the second responder on an odd root.
		responder = model.CommitmentSideTwo
	}
	match := &model.Match{
		CommitmentOne: root, CommitmentTwo: rival, IDHash: crypto.Keccak256Hash(root[:], rival[:]),
		Snapshot: model.MatchSnapshot{Phase: model.MatchPhaseBisecting, Bisection: &model.MatchBisectionSnapshot{
			Responder: responder, CurrentHeight: new(uint64(2)), RevealingParent: parent.RootHash,
		}},
	}
	tournament := &model.Tournament{
		Height: layout.RootHeight(), Log2Step: layout.RootLog2Step(),
		Kind: model.TournamentKindNonLeaf, MaxLevel: model.TournamentLevelCount,
	}
	abi, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	want, err := abi.Pack("advanceMatch", itournament.MatchId{CommitmentOne: root, CommitmentTwo: rival},
		pair.RootHash, pair.RootHash, left, right)
	require.NoError(t, err)
	repo := &rootSampleTestRepository{key: repository.RootSampleKey{
		ApplicationID: app.ID, EpochIndex: epochIndex, InputIndex: inputIndex,
	}, inputs: map[uint64]*model.Input{inputIndex: input, inputIndex - 1: {
		EpochApplicationID: app.ID, EpochIndex: epochIndex, Index: inputIndex - 1, MachineHash: &final,
	}}}
	evidence := compatibleDeploymentEvidence(txsender.BlockRef{})
	evidence.Rows[0].Log2Step, evidence.Rows[0].Height = layout.RootLog2Step(), layout.RootHeight()
	evidence.Rows[1].Height = layout.RootLog2Step()
	path := disputePath{app: app, epoch: epoch, layout: layout, assessment: deploymentSnapshot{Evidence: evidence}}
	f := &storedRootMoveFixture{repo: repo, path: path, match: match, tournament: tournament,
		data: want, entry: entry.RootHash,
		payload: bytes.Repeat(append(bytes.Clone(left[:]), right[:]...), (1<<layout.BundleHeight())/2)}
	service := &Service{repository: repo}
	service.Logger = slog.New(slog.NewTextHandler(&f.log, nil))
	f.d = &delivery{Service: service, rootSamples: repo, disputeWorker: &disputeWorker{}, storedDisputeWorker: &disputeWorker{}}
	f.tree = &rootDisputeTree{layout: layout, epoch: epoch,
		rows: disputeHashRows{
			{InputIndex: inputIndex, Index: 1, MachineHash: entry.RootHash, Repetitions: model.InputHashCollectionCapacity},
		},
		open: func(_ context.Context, input, bundle uint64) (*merkle.Tree, error) {
			if input != inputIndex || bundle != 0 {
				return nil, fmt.Errorf("unexpected replay coordinate %d/%d", input, bundle)
			}
			f.replays++
			return entry, nil
		},
	}
	return f
}

func (f *storedRootMoveFixture) offer(t *testing.T) ([]byte, error) {
	t.Helper()
	local := f.match.CommitmentOne
	if f.match.Snapshot.Bisection.Responder == model.CommitmentSideTwo {
		local = f.match.CommitmentTwo
	}
	return f.d.prepareDisputeMove(t.Context(), f.path, f.tournament, f.match, local, advanceDisputeMatch, 100, 0, f.tree)
}

func (f *storedRootMoveFixture) prepare(t *testing.T, worker *disputeWorker) (disputePreparation, error) {
	t.Helper()
	other := f.d.disputeWorker
	if other == worker {
		other = f.d.storedDisputeWorker
	}
	require.Nil(t, other.best, "the other worker must remain available")
	require.NotNil(t, worker.best)
	request := worker.best
	worker.best, worker.fitting = nil, nil
	result, err := request.prepare(t.Context())
	f.d.disputePass = nil
	if err == nil {
		request.complete(result)
		f.d.disputePass = &deliveryPass{disputeDeliveries: map[disputeWorkKey]disputePreparation{request.key: result}}
	}
	return result, err
}

func TestDisputeArtifactReadBudgetKeepsIndependentMoves(t *testing.T) {
	for _, lateReader := range []bool{false, true} {
		name := "one budget for sample and input reads"
		if lateReader {
			name = "a late reader cannot hand off data"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				blocked := newStoredRootMoveFixture(t, false)
				service := blocked.d
				const budget = time.Second
				const delay = 600 * time.Millisecond
				service.disputeReadTimeout = budget
				blocked.repo.beforeRead = func(ctx context.Context, _ string) error {
					if lateReader {
						time.Sleep(budget + delay)
						return nil
					}
					select {
					case <-time.After(delay):
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				if lateReader {
					blocked.repo.stored = blocked.payload
				}
				data, err := blocked.offer(t)
				require.NoError(t, err)
				require.Empty(t, data)
				start := time.Now()
				result, err := blocked.prepare(t, service.storedDisputeWorker)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				wantElapsed, wantReads := budget, []string{rootTestRead, rootTestInput}
				if lateReader {
					wantElapsed, wantReads = budget+delay, []string{rootTestRead}
				}
				require.Equal(t, wantElapsed, time.Since(start))
				require.Equal(t, wantReads, blocked.repo.operations)
				require.False(t, result.readMiss, "a time limit is inconclusive, not evidence of absence")
				require.Empty(t, result.data)
				require.Zero(t, blocked.replays)
				require.Nil(t, blocked.repo.written)

				sibling := newStoredRootMoveFixture(t, false)
				sibling.path.app.ID++
				sibling.path.epoch.ApplicationID = sibling.path.app.ID
				sibling.repo.key.ApplicationID = sibling.path.app.ID
				sibling.repo.stored = sibling.payload
				service.rootSamples, service.repository = sibling.repo, sibling.repo
				sibling.d = service
				data, err = sibling.offer(t)
				require.NoError(t, err)
				require.Empty(t, data)
				result, err = sibling.prepare(t, service.storedDisputeWorker)
				require.NoError(t, err)
				require.Equal(t, sibling.data, result.data)
				require.Zero(t, sibling.replays)
			})
		})
	}
}

func TestStoredRootMoveRetriesWriteAndRequiresNewRead(t *testing.T) {
	for _, step := range []uint64{29, 38} {
		t.Run(fmt.Sprintf("step %d", step), func(t *testing.T) {
			layout, err := model.NewPRTLayout(step)
			require.NoError(t, err)
			testStoredRootMoveReadback(t, layout)
		})
	}
}

func testStoredRootMoveReadback(t *testing.T, layout model.PRTLayout) {
	f := storedRootMoveFixtureWithLayout(t, false, layout)
	data, err := f.offer(t)
	require.NoError(t, err)
	require.Empty(t, data)
	miss, err := f.prepare(t, f.d.storedDisputeWorker)
	require.NoError(t, err)
	require.True(t, miss.readMiss)

	data, err = f.offer(t)
	require.NoError(t, err)
	require.Empty(t, data)
	replay, err := f.prepare(t, f.d.disputeWorker)
	require.NoError(t, err)
	require.Empty(t, replay.data)
	require.Equal(t, f.payload, f.d.rootSampleWrites[f.repo.key].payload)
	require.Equal(t, []string{rootTestRead, rootTestInput, rootTestRead, rootTestInput}, f.repo.operations)

	f.repo.writeErr = errors.New("injected database failure")
	for failure := 1; failure <= 2; failure++ {
		data, err = f.offer(t)
		require.NoError(t, err)
		require.Empty(t, data)
		result, err := f.prepare(t, f.d.storedDisputeWorker)
		require.NoError(t, err)
		require.Empty(t, result.data)
		require.Equal(t, f.payload, f.repo.written)
		require.Equal(t, f.payload, f.d.rootSampleWrites[f.repo.key].payload)
		if failure == 1 {
			require.NotContains(t, f.log.String(), "prt_dispute_artifact_store_failed")
		}
	}
	require.Contains(t, f.log.String(), "prt_dispute_artifact_store_failed")
	f.repo.writeErr = nil

	data, err = f.offer(t)
	require.NoError(t, err)
	require.Empty(t, data)
	ack, err := f.prepare(t, f.d.storedDisputeWorker)
	require.NoError(t, err)
	require.Empty(t, ack.data)
	receipt := f.d.rootSampleWrites[f.repo.key]
	require.True(t, receipt.confirmed)
	require.Zero(t, receipt.failures)
	require.Equal(t, sha256.Sum256(f.payload), receipt.receipt.Digest)
	require.Nil(t, receipt.payload, "only the readback receipt remains after this INSERT")

	data, err = f.offer(t)
	require.NoError(t, err)
	require.Empty(t, data)
	missing, err := f.prepare(t, f.d.storedDisputeWorker)
	require.NoError(t, err)
	require.Empty(t, missing.data)
	require.Contains(t, f.log.String(), "prt_dispute_artifact_readback_invalid")
	require.Contains(t, f.log.String(), "deadline_block=100")
	require.NotContains(t, f.log.String(), "guarded sample deletion")

	f.repo.stored = f.payload
	data, err = f.offer(t)
	require.NoError(t, err)
	require.Empty(t, data)
	checked, err := f.prepare(t, f.d.storedDisputeWorker)
	require.NoError(t, err)
	require.Equal(t, f.data, checked.data)
	data, err = f.offer(t)
	require.NoError(t, err)
	require.Equal(t, f.data, data)
	require.Empty(t, f.d.rootSampleWrites)
	require.Equal(t, 1, f.replays)
	require.Equal(t, []string{
		rootTestRead, rootTestInput, rootTestRead, rootTestInput,
		rootTestRead, rootTestWrite, rootTestRead, rootTestWrite, rootTestRead, rootTestWrite, rootTestRead, rootTestRead,
	}, f.repo.operations)
}

func TestStoredRootMovePreservesInvalidSample(t *testing.T) {
	f := newStoredRootMoveFixture(t, false)
	invalid := bytes.Clone(f.payload)
	invalid[len(invalid)-1] ^= 1 // A different leaf outside the revealing frontier.
	f.repo.stored = invalid
	_, err := f.offer(t)
	require.NoError(t, err)
	result, err := f.prepare(t, f.d.storedDisputeWorker)
	require.NoError(t, err)
	require.Empty(t, result.data)
	require.False(t, result.readMiss)
	require.Contains(t, f.log.String(), "prt_dispute_artifact_invalid")
	require.Contains(t, f.log.String(), fmt.Sprintf("observed_sha256=%x", sha256.Sum256(invalid)))
	require.Contains(t, f.log.String(), "guarded sample deletion")
	require.Equal(t, invalid, f.repo.stored)
	require.Equal(t, []string{rootTestRead}, f.repo.operations)
	require.Empty(t, f.d.rootSampleWrites)
	require.Zero(t, f.replays)
}

func TestStoredRootMoveChecksFixedBoundary(t *testing.T) {
	for _, name := range []string{"verified stop", invalidRootPredecessor, paddedRootEntry} {
		t.Run(name, func(t *testing.T) {
			f := newStoredRootMoveFixture(t, true)
			switch name {
			case invalidRootPredecessor:
				f.repo.inputs[17].MachineHash = new(common.Hash{0xee})
			case paddedRootEntry:
				firstPadding := model.InputHashCollectionCapacity << f.tree.layout.BundleHeight()
				position, err := model.Uint256FromBig(new(big.Int).SetUint64(firstPadding))
				require.NoError(t, err)
				cycle, err := model.Uint256FromBig(new(big.Int).Lsh(position.ToBig(), uint(f.tournament.Log2Step)))
				require.NoError(t, err)
				f.match.Snapshot.Bisection.SegmentStartPosition = position
				f.match.Snapshot.Bisection.SegmentStartCycle = cycle
			}
			_, err := f.offer(t)
			require.NoError(t, err)
			result, err := f.prepare(t, f.d.storedDisputeWorker)
			switch name {
			case invalidRootPredecessor:
				require.ErrorContains(t, err, "does not preserve a verified stop boundary")
				require.Empty(t, result.data)
				require.Equal(t, []string{rootTestRead, rootTestInput, "input 17"}, f.repo.operations)
			case paddedRootEntry:
				require.NoError(t, err)
				require.Equal(t, f.data, result.data)
				require.Empty(t, f.repo.operations)
			default:
				require.NoError(t, err)
				require.Equal(t, f.data, result.data)
				require.Equal(t, []string{rootTestRead, rootTestInput, "input 17"}, f.repo.operations)
			}
			require.False(t, result.readMiss)
			require.Empty(t, f.d.rootSampleWrites)
			require.Zero(t, f.replays)
		})
	}
}

// An executed input yields in its first bundle, so each later bundle of the
// input is a copy of its final state. The stored worker has no machine and
// still opens such a bundle, because its stored root is the root of the copies.
func TestStoredRootMoveOpensFinalStateBundleWithoutMachine(t *testing.T) {
	f := newStoredRootMoveFixture(t, false)
	final := *f.repo.inputs[18].MachineHash
	f.repo.key.BundleIndex = 1
	f.tree.rows = disputeHashRows{
		{InputIndex: 18, Index: 1, MachineHash: f.entry, Repetitions: 1},
		{
			InputIndex: 18, Index: 2, MachineHash: model.FinalStateEntry(final, f.tree.layout.BundleHeight()),
			Repetitions: model.InputHashCollectionCapacity - 1,
		},
	}
	position, err := model.Uint256FromBig(new(big.Int).SetUint64(1 << f.tree.layout.BundleHeight()))
	require.NoError(t, err)
	half := crypto.Keccak256Hash(final[:], final[:])
	frontier := f.match.Snapshot.Bisection
	cycle, err := model.Uint256FromBig(new(big.Int).Lsh(position.ToBig(), uint(f.tournament.Log2Step)))
	require.NoError(t, err)
	frontier.SegmentStartPosition, frontier.SegmentStartCycle = position, cycle
	frontier.RevealingParent = crypto.Keccak256Hash(half[:], half[:])
	abi, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	id := itournament.MatchId{CommitmentOne: f.match.CommitmentOne, CommitmentTwo: f.match.CommitmentTwo}
	want, err := abi.Pack("advanceMatch", id, half, half, final, final)
	require.NoError(t, err)

	_, err = f.offer(t)
	require.NoError(t, err)
	result, err := f.prepare(t, f.d.storedDisputeWorker)
	require.NoError(t, err)
	require.False(t, result.readMiss, "a copy of the final state needs no machine")
	require.Equal(t, want, result.data)
	require.Zero(t, f.replays)
	require.Empty(t, f.d.rootSampleWrites, "a copy of the final state is not stored")
	require.Equal(t, []string{rootTestRead, rootTestInput}, f.repo.operations)
}

func TestDisputeArtifactReadBackClassifiesCommittedBytes(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		digest       func([]byte, []byte) *[sha256.Size]byte
		err          error
	}{
		{
			name: "same bytes", action: "investigate the node decoder and its checks",
			digest: func(original, _ []byte) *[sha256.Size]byte { return new(sha256.Sum256(original)) },
		},
		{
			name: "changed bytes", action: "restore the storage or use a verified physical standby",
			digest: func(_, read []byte) *[sha256.Size]byte { return new(sha256.Sum256(read)) },
		},
		{
			name: "digest unavailable", action: "rebuild the identified index with REINDEX",
			digest: func(_, _ []byte) *[sha256.Size]byte { return nil },
			err: &repository.DisputeRelationReadError{
				Name: "public.prt_root_entry_samples_pkey", Kind: "i", Cause: &pgconn.PgError{Code: "XX002"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStoredRootMoveFixture(t, false)
			wrong := bytes.Clone(f.payload)
			wrong[len(wrong)-1] ^= 1
			f.repo.stored, f.repo.digest, f.repo.digestErr = wrong, tc.digest(f.payload, wrong), tc.err
			expected := sha256.Sum256(f.payload)
			f.d.rootSampleWrites = map[repository.RootSampleKey]rootSampleWrite{
				f.repo.key: {root: f.entry, expiresAt: 100, confirmed: true,
					receipt: repository.DisputeArtifactReceipt{Inserted: true, Digest: expected}},
			}
			for pass := range 3 {
				_, err := f.offer(t)
				require.NoError(t, err)
				result, err := f.prepare(t, f.d.storedDisputeWorker)
				require.NoError(t, err)
				require.Empty(t, result.data)
				require.False(t, result.readMiss)
				if pass == 1 {
					require.Equal(t, 1, bytes.Count(f.log.Bytes(), []byte("prt_dispute_artifact_readback_invalid")))
					for key := range f.d.disputeArtifactWarnings {
						f.d.disputeArtifactWarnings[key] = time.Now().Add(-publicationWarningInterval)
					}
				}
			}
			require.Equal(t, 2, bytes.Count(f.log.Bytes(), []byte("prt_dispute_artifact_readback_invalid")))
			require.Contains(t, f.log.String(), tc.action)
			require.Contains(t, f.log.String(), fmt.Sprintf("expected_sha256=%x", expected))
			require.Contains(t, f.log.String(), "deadline_block=100")
			if f.repo.digest == nil {
				require.Contains(t, f.log.String(), "observed_sha256=unavailable")
				require.Contains(t, f.log.String(), "sqlstate=XX002")
				require.Contains(t, f.log.String(), "relation=public.prt_root_entry_samples_pkey")
			} else {
				require.Contains(t, f.log.String(), fmt.Sprintf("observed_sha256=%x", *f.repo.digest))
			}
			require.NotContains(t, f.log.String(), "guarded sample deletion")
			want := []string{rootTestRead, rootTestDigest, rootTestRead, rootTestDigest, rootTestRead, rootTestDigest}
			require.Equal(t, want, f.repo.operations)
			require.Zero(t, f.replays)
		})
	}
}
