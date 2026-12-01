// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"errors"
	"testing"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestPublishedChildReplayRemainsOfferedAcrossPasses(t *testing.T) {
	for _, test := range []struct {
		name                 string
		shared, other, keep  bool
		replaceStoredOpening bool
	}{
		{name: "same period consumer", keep: true},
		{name: "different period consumer", other: true},
		{name: "same chunk consumer", shared: true, keep: true},
		{name: "sibling needs same chunks", shared: true, other: true, keep: true},
		{name: "the publication changed", shared: true, keep: false, replaceStoredOpening: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newChildPlannerFixture()
			opening := f.seedPublishedChild(t)
			work := childCollectionWork{path: f.path, child: f.batch.Tournament, key: f.key, expires: 160}
			consumer := disputeWorkKey{application: f.key.ApplicationID, tournament: work.child.Address, match: common.Hash{1}}
			request := disputeWorkRequest{key: consumer, expiresAt: 159, sendBlocks: 1}
			canceled := false
			worker := f.d.disputeWorker
			worker.active = &activeDisputeWork{
				request: disputeWorkRequest{
					key: f.d.childRequestKey(work, replayPublishedChildArtifact), shared: test.shared,
					childOpeningKey: f.key, replayOpening: &opening, replayConsumer: consumer, expiresAt: 160,
				},
				cancel: func() { canceled = true },
				done:   make(chan disputeWorkResult),
			}
			if test.other {
				request.key.tournament = common.Address{2}
			}
			current := opening
			if test.replaceStoredOpening {
				current.ProofSession[0] ^= 1
			}
			require.NoError(t, f.d.offerChildArtifact(t.Context(), request, work, current, false, nil))
			f.d.cancelSupersededPreparation(f.key.ApplicationID, common.Address{})
			require.Equal(t, test.keep, worker.active.offered)
			require.Equal(t, !test.keep, canceled)
			if test.keep {
				require.Equal(t, request.expiresAt, worker.active.request.expiresAt)
				require.Equal(t, request.key.tournament, worker.active.request.key.tournament)
				require.Nil(t, f.d.storedDisputeWorker.best)
			} else {
				require.NotNil(t, f.d.storedDisputeWorker.best)
			}
		})
	}
}

func TestPrtChildAttemptMetadataHoldKeepsMachineSlotFree(t *testing.T) {
	f := newChildPlannerFixture()
	work := childCollectionWork{path: f.path, child: f.batch.Tournament, key: f.key, expires: 160}
	missing := &repository.ChildAttemptMetadataMissingError{Key: f.key, Attempts: []int32{2, 4}}
	unavailable := errors.New("test database read interrupted")
	var response error = missing
	var queried []repository.ChildOpeningKey
	f.store.metadataCheck = func(key repository.ChildOpeningKey) error {
		queried = append(queried, key)
		if key == f.key {
			return response
		}
		return nil
	}
	worker := f.d.disputeWorker
	canceled := false
	worker.active = &activeDisputeWork{
		request: disputeWorkRequest{childOpeningKey: f.key},
		cancel:  func() { canceled = true },
	}
	f.d.disputePass = &deliveryPass{}
	for range 2 {
		require.ErrorIs(t, f.d.preflightChildArtifact(t.Context(), work, nil), repository.ErrChildAttemptMetadataMissing)
	}
	require.Equal(t, []repository.ChildOpeningKey{f.key}, queried)
	require.True(t, canceled)
	require.True(t, worker.active.superseded)
	require.Empty(t, worker.failures, "metadata loss uses the base hold, not replay failure backoff")
	require.Contains(t, f.logs.String(), "condition=prt_dispute_storage_metadata_missing")
	require.Contains(t, f.logs.String(), "deadline_block=160")

	response = unavailable
	f.d.disputePass = &deliveryPass{}
	require.ErrorIs(t, f.d.preflightChildArtifact(t.Context(), work, nil), unavailable)
	require.Same(t, missing, f.d.childMetadataHolds[f.key].cause)
	other := work
	other.key.ApplicationID++
	require.NoError(t, f.d.preflightChildArtifact(t.Context(), other, nil))
	require.Len(t, f.d.childMetadataHolds, 1, "the other base does not change this hold")

	response = nil
	f.d.disputePass = &deliveryPass{}
	require.NoError(t, f.d.preflightChildArtifact(t.Context(), work, nil))
	require.Empty(t, f.d.childMetadataHolds)
	require.Equal(t, []repository.ChildOpeningKey{f.key, f.key, other.key, f.key}, queried)
}

func TestChildReadCompletionPreservesConcurrentReplay(t *testing.T) {
	f := newChildPlannerFixture()
	opening := f.seedPublishedChild(t)
	work := childCollectionWork{path: f.path, child: f.batch.Tournament, key: f.key, expires: 160}
	consumer := disputeWorkKey{application: f.key.ApplicationID, tournament: work.child.Address, match: common.Hash{1}}
	request := disputeWorkRequest{key: consumer, expiresAt: 159, sendBlocks: 1}
	const first, second = uint64(3), uint64(7)
	old := childPeriodWrite{root: common.Hash{1}, payload: []byte{1}}
	candidate := childPeriodWrite{root: common.Hash{2}, payload: []byte{2}}
	confirmed := repository.ChildPeriodReceipt{Digest: [32]byte{3}}
	f.d.keepChildArtifactWrite(f.key, &childArtifactWrite{opening: opening, periods: map[uint64]childPeriodWrite{first: old}})

	// While the stored worker is running, a different consumer of the same
	// publication can finish a machine job for period 7.
	require.NoError(t, f.d.offerChildArtifact(t.Context(), request, work, opening, false, nil))
	read := *f.d.storedDisputeWorker.best
	f.d.keepChildArtifactWrite(f.key,
		&childArtifactWrite{opening: opening, periods: map[uint64]childPeriodWrite{first: old, second: candidate}})
	result := &childPublishedResult{
		opening: opening, need: childArtifactNeed{period: new(second), root: candidate.root},
		write: &childArtifactWrite{opening: opening, periods: map[uint64]childPeriodWrite{
			first: {root: old.root, receipt: confirmed, confirmed: true},
		}},
	}
	read.complete(disputePreparation{childArtifact: result})
	got := f.d.childArtifactWrites[f.key]
	require.Equal(t, confirmed, got.periods[first].receipt)
	require.Equal(t, candidate, got.periods[second])
	require.Nil(t, result.need.period, "the later replay already provided this candidate")

	// A stale reply cannot remove the material of a new publication.
	f.d.storedDisputeWorker.best = nil
	require.NoError(t, f.d.offerChildArtifact(t.Context(), request, work, opening, false, nil))
	read = *f.d.storedDisputeWorker.best
	replacement := opening
	replacement.ProofSession[0] ^= 1
	newWrite := &childArtifactWrite{opening: replacement, periods: map[uint64]childPeriodWrite{first: candidate}}
	f.d.keepChildArtifactWrite(f.key, newWrite)
	read.complete(disputePreparation{childArtifact: &childPublishedResult{clearWrite: true}})
	require.Same(t, newWrite, f.d.childArtifactWrites[f.key])
}
