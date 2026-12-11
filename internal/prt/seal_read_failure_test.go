// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// latestReads counts the latest header reads of the fixture client.
func latestReads(f *lateRootJoinFixture) int {
	count := 0
	for _, call := range f.client.Calls {
		if number, ok := call.Arguments.Get(1).(*big.Int); call.Method == "HeaderByNumber" && ok && number == nil {
			count++
		}
	}
	return count
}

func failLatest(f *lateRootJoinFixture, err error) {
	f.client.ExpectedCalls = nil
	f.client.On("HeaderByNumber", mock.Anything, (*big.Int)(nil)).Return((*types.Header)(nil), err).Once()
}

// A failed epoch list leaves the local result of the sealed root unknown, also
// for a root that the node already joined. The unknown result cannot prove a
// delay. Closure, a persistent latest failure and a valid empty list keep the WARN.
func TestSealBacklogWithFailedEpochListDoesNotWarnForDelay(t *testing.T) {
	const anchor = lateJoinStart + 10
	const policy = anchor + lateJoinBudget + 50 // The policy alone shows 75 blocks after the anchor.
	discoveryErr := errors.New("list epochs: connection reset")
	newFixture := func(t *testing.T, seals map[int64]rootSeal) *lateRootJoinFixture {
		f := newLateRootJoinFixture(t)
		f.service.rootSeals = seals
		f.sealed.InputIndexUpperBound = f.sealed.InputIndexLowerBound
		return f
	}
	anchored := func(f *lateRootJoinFixture) map[int64]rootSeal {
		return map[int64]rootSeal{f.app.ID: {root: f.sealed.Tournament, firstLatest: new(anchor)}}
	}

	t.Run("joined root while the list fails", func(t *testing.T) {
		f := newFixture(t, nil)
		f.service.rootSeals = anchored(f)
		f.latest = policy + 64
		reportReview59SealBacklog(f, lateJoinBlock(policy), f.deployment, discoveryErr, nil)
		t.Logf("latest_reads=%d", latestReads(f))
		require.False(t, containsSealBacklogWarning(f), "an unknown local result cannot prove a delay")
		require.Equal(t, 1, latestReads(f), "an anchored root reads latest once for closure and D12")
		require.Contains(t, f.logs.String(), `"level":"DEBUG","msg":"`+sealBacklogMessage)
		require.Contains(t, f.logs.String(), `"epoch_status":"unavailable"`)
		require.Contains(t, f.logs.String(), discoveryErr.Error(), "the discovery error stays visible")
		require.Equal(t, anchored(f)[f.app.ID], f.service.rootSeals[f.app.ID], "the anchor of the root does not change")

		// The next valid list shows the joined result. Nothing remains to report.
		f.logs.Reset()
		epoch := resultTestEpoch(model.EpochStatus_ClaimSubmitted)
		epoch.LastBlock = lateJoinStart
		facts := lateJoinBlock(policy + 1)
		expectBacklogProtectionReads(f, facts, nil)
		_, _, err := f.service.observeProtection(t.Context(), f.app, []*model.Epoch{epoch}, f.consensus, facts,
			f.deployment, nil, nil)
		require.NoError(t, err)
		require.NotContains(t, f.logs.String(), sealBacklogMessage)
	})
	t.Run("restart without an anchor while the list fails", func(t *testing.T) {
		f := newFixture(t, nil)
		f.latest = policy + 64
		reportReview59SealBacklog(f, lateJoinBlock(policy), f.deployment, discoveryErr, nil)
		t.Logf("latest_reads=%d", latestReads(f))
		require.False(t, containsSealBacklogWarning(f), "the restart reserve cannot prove a delay of an unknown result")
		require.Contains(t, f.logs.String(), `"level":"DEBUG","msg":"`+sealBacklogMessage)
		require.Zero(t, latestReads(f), "without an anchor the backlog reads no latest block, as with a valid list")
	})
	t.Run("valid empty list keeps the delay warning", func(t *testing.T) {
		f := newFixture(t, nil)
		f.service.rootSeals = anchored(f)
		reportReview59SealBacklog(f, lateJoinBlock(policy), f.deployment, nil, nil)
		require.True(t, containsSealBacklogWarning(f), "a root missing from a valid list is a real delay")
		require.Contains(t, f.logs.String(), `"join_window_closed":false`)
	})
	t.Run("closure keeps the warning", func(t *testing.T) {
		f := newFixture(t, nil)
		f.service.rootSeals = anchored(f)
		reportReview59SealBacklog(f, lateJoinBlock(lateJoinClose), f.deployment, discoveryErr, nil)
		require.True(t, containsSealBacklogWarning(f))
		require.Contains(t, f.logs.String(), `"join_window_closed":true`)
	})
	t.Run("closure at latest keeps the warning", func(t *testing.T) {
		f := newFixture(t, nil)
		f.service.rootSeals = anchored(f)
		f.latest = lateJoinClose
		reportReview59SealBacklog(f, lateJoinBlock(policy), f.deployment, discoveryErr, nil)
		require.True(t, containsSealBacklogWarning(f))
		require.Contains(t, f.logs.String(), `"join_window_closed":true`)
		require.Contains(t, f.logs.String(), `"latest_block":3000`)
	})
	t.Run("latest failure for 30 seconds keeps D12", func(t *testing.T) {
		f := newFixture(t, nil)
		seals := anchored(f)
		seal := seals[f.app.ID]
		seal.latestFailure = time.Now().Add(-publicationWarningInterval)
		f.service.rootSeals = map[int64]rootSeal{f.app.ID: seal}
		latestErr := errors.New("latest header unavailable")
		failLatest(f, latestErr)
		reportReview59SealBacklog(f, lateJoinBlock(policy), f.deployment, discoveryErr, nil)
		require.True(t, containsSealBacklogWarning(f))
		require.Contains(t, f.logs.String(), `"latest_block_error":"read latest block: latest header unavailable"`)
	})
}

// A failed seal read keeps the anchor of the same root: the delay is measured
// from the latest block at the first observation of that root. The anchor
// does not move to another root or application, and the root does not become
// the current seal.
func TestSealBacklogKeepsRootAnchorWhenSealReadFails(t *testing.T) {
	// The example of instruction 15 with the root start at block 1,000 and G = 25:
	// the seal is first observed at P = 1,010 with L = 1,040.
	const firstPolicy, anchor = lateJoinStart + 10, lateJoinStart + 40
	sealErr := errors.New("get current sealed epoch: rpc unavailable")
	newFixture := func(t *testing.T) *lateRootJoinFixture {
		f := newLateRootJoinFixture(t)
		f.epoch.Status, f.epoch.Commitment = model.EpochStatus_InputsProcessed, nil
		f.epoch.InputIndexUpperBound = f.epoch.InputIndexLowerBound
		f.sealed.InputIndexUpperBound = f.sealed.InputIndexLowerBound
		return f
	}
	// pass runs one protection observation with a known local epoch.
	pass := func(f *lateRootJoinFixture, policy, latest uint64, sealReadErr error) error {
		f.t.Helper()
		f.logs.Reset()
		f.latest = latest
		facts := lateJoinBlock(policy)
		expectBacklogProtectionReads(f, facts, nil)
		if sealReadErr != nil {
			f.consensus.ExpectedCalls = nil
			f.consensus.On("GetCurrentSealedEpoch", protectionOpts(facts)).Return(CurrentSealedEpoch{}, sealReadErr).Once()
		}
		ctx := f.service.withObservationLatest(f.t.Context(), f.app.ID, facts)
		_, _, err := f.service.observeProtection(ctx, f.app, []*model.Epoch{f.epoch}, f.consensus, facts, f.deployment, nil, nil)
		return err
	}
	// capture observes the new root after an earlier root, as the service does.
	capture := func(f *lateRootJoinFixture) {
		f.t.Helper()
		f.service.rootSeals = map[int64]rootSeal{f.app.ID: {root: common.HexToAddress("0x1ff"), firstLatest: new(uint64(900))}}
		require.NoError(f.t, pass(f, firstPolicy, anchor, nil))
		require.Equal(f.t, rootSeal{root: f.sealed.Tournament, firstLatest: new(anchor)}, f.service.rootSeals[f.app.ID])
	}

	t.Run("same root measures from its anchor", func(t *testing.T) {
		f := newFixture(t)
		capture(f)
		for i, step := range []struct {
			policy, latest uint64
			warn           bool
		}{
			{lateJoinStart + 30, anchor + 20, false}, // P − S = 30 would be the restart reserve.
			{lateJoinStart + 35, anchor + lateJoinBudget, false},
			{lateJoinStart + 36, anchor + lateJoinBudget + 1, true},
		} {
			reads := latestReads(f)
			err := pass(f, step.policy, step.latest, sealErr)
			t.Logf("policy=%d latest=%d delay=%d warn=%t latest_reads=%d", step.policy, step.latest,
				step.latest-anchor, containsSealBacklogWarning(f), latestReads(f)-reads)
			require.ErrorIs(t, err, sealErr, "the seal read error stays visible")
			if i == 0 {
				// The discovery WARN repeats at its own 30 s interval.
				require.Contains(t, f.logs.String(), sealErr.Error())
			}
			require.Equal(t, step.warn, containsSealBacklogWarning(f), "latest %d", step.latest)
			require.Equal(t, 1, latestReads(f)-reads, "one shared latest read for each pass")
			require.Equal(t, rootSeal{root: f.sealed.Tournament, firstLatest: new(anchor)}, f.service.rootSeals[f.app.ID],
				"a failed seal read does not change the tracked root")
		}
		require.Contains(t, f.logs.String(), `"latest_block":1066`)
	})
	t.Run("capture pending stays pending", func(t *testing.T) {
		f := newFixture(t)
		f.service.rootSeals = map[int64]rootSeal{f.app.ID: {root: f.sealed.Tournament, awaitingAnchor: true}}
		require.ErrorIs(t, pass(f, lateJoinStart+30, anchor+20, sealErr), sealErr)
		require.False(t, containsSealBacklogWarning(f), "D11: a pending anchor cannot prove a delay")
		require.True(t, f.service.rootSeals[f.app.ID].awaitingAnchor)
	})
	for _, test := range []struct {
		name  string
		seals func(f *lateRootJoinFixture) map[int64]rootSeal
	}{
		{"another root keeps the restart reserve", func(f *lateRootJoinFixture) map[int64]rootSeal {
			return map[int64]rootSeal{f.app.ID: {root: common.HexToAddress("0x1ff"), firstLatest: new(anchor)}}
		}},
		{"another application keeps the restart reserve", func(f *lateRootJoinFixture) map[int64]rootSeal {
			return map[int64]rootSeal{f.app.ID + 1: {root: f.sealed.Tournament, firstLatest: new(anchor)}}
		}},
		{"restart without a reference", func(*lateRootJoinFixture) map[int64]rootSeal { return nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			f.service.rootSeals = test.seals(f)
			require.ErrorIs(t, pass(f, lateJoinStart+lateJoinBudget, anchor+20, sealErr), sealErr)
			require.False(t, containsSealBacklogWarning(f), "D15: P <= S+G")
			require.ErrorIs(t, pass(f, lateJoinStart+30, anchor+20, sealErr), sealErr)
			require.True(t, containsSealBacklogWarning(f), "D16: the reserve measures P − S = 30")
		})
	}
	t.Run("latest failure for 30 seconds keeps D12", func(t *testing.T) {
		f := newFixture(t)
		capture(f)
		seal := f.service.rootSeals[f.app.ID]
		seal.latestFailure = time.Now().Add(-publicationWarningInterval)
		f.service.rootSeals[f.app.ID] = seal
		latestErr := errors.New("latest header unavailable")
		f.logs.Reset()
		facts := lateJoinBlock(lateJoinStart + 30)
		expectBacklogProtectionReads(f, facts, nil)
		f.consensus.ExpectedCalls = nil
		f.consensus.On("GetCurrentSealedEpoch", protectionOpts(facts)).Return(CurrentSealedEpoch{}, sealErr).Once()
		failLatest(f, latestErr)
		ctx := f.service.withObservationLatest(t.Context(), f.app.ID, facts)
		_, _, err := f.service.observeProtection(ctx, f.app, []*model.Epoch{f.epoch}, f.consensus, facts, f.deployment, nil, nil)
		require.ErrorIs(t, err, sealErr)
		require.True(t, containsSealBacklogWarning(f))
		require.Contains(t, f.logs.String(), `"latest_block_error":"read latest block: latest header unavailable"`)
	})
	t.Run("closure keeps the warning", func(t *testing.T) {
		f := newFixture(t)
		capture(f)
		require.ErrorIs(t, pass(f, lateJoinClose, lateJoinClose+64, sealErr), sealErr)
		require.True(t, containsSealBacklogWarning(f))
		require.Contains(t, f.logs.String(), `"join_window_closed":true`)
	})
}
