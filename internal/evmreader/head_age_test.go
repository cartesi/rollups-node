// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
)

// latestHeadClient answers only reads of the latest block.
type latestHeadClient struct {
	header *types.Header
	err    error
	reads  int
}

func (c *latestHeadClient) HeaderByNumber(_ context.Context, number *big.Int) (*types.Header, error) {
	if number.Int64() != rpc.LatestBlockNumber.Int64() {
		return nil, fmt.Errorf("unexpected read of block %v", number)
	}
	c.reads++
	return c.header, c.err
}

func (c *latestHeadClient) ChainID(context.Context) (*big.Int, error) { return big.NewInt(1), nil }

var headAgeNow = time.Unix(1_800_000_000, 0)

const latestOld, safeOld, finalizedOld = "latest_block_old", "safe_block_old", "finalized_block_old"

func headAt(number int64, produced time.Time) *types.Header {
	return &types.Header{Number: big.NewInt(number), Time: uint64(produced.Unix())} //nolint:gosec // Test times are after 1970.
}

func newHeadAgeReader(policy model.DefaultBlock, latestLimit, policyLimit time.Duration,
	client *latestHeadClient) (*Service, *bytes.Buffer) {
	var output bytes.Buffer
	r := &Service{client: client, defaultBlock: policy,
		latestBlockMaxAge: latestLimit, policyBlockMaxAge: policyLimit}
	r.Logger = slog.New(slog.NewTextHandler(&output, nil))
	return r, &output
}

// oldHeadErrors gives the condition of each ERROR line in the output.
func oldHeadErrors(output *bytes.Buffer) []string {
	var conditions []string
	for line := range strings.SplitSeq(output.String(), "\n") {
		if !strings.Contains(line, "level=ERROR") {
			continue
		}
		_, condition, _ := strings.Cut(line, "condition=")
		condition, _, _ = strings.Cut(condition, " ")
		conditions = append(conditions, condition)
	}
	output.Reset()
	return conditions
}

func TestOldLatestBlockReportsAtItsLimit(t *testing.T) {
	const limit = 5 * time.Minute
	t.Run("finalized policy reads the latest block", func(t *testing.T) {
		client := &latestHeadClient{header: headAt(200, headAgeNow.Add(-limit+time.Second))}
		r, output := newHeadAgeReader(model.DefaultBlock_Finalized, limit, time.Hour, client)
		finalized := headAt(180, headAgeNow.Add(-2*time.Minute))

		r.reportOldHead(t.Context(), finalized, headAgeNow)
		require.Empty(t, oldHeadErrors(output), "a block one second below the limit is not old")

		client.header = headAt(200, headAgeNow.Add(-limit))
		r.reportOldHead(t.Context(), finalized, headAgeNow)
		logged := output.String()
		require.Equal(t, []string{latestOld}, oldHeadErrors(output))
		require.Contains(t, logged, "block=200 age=5m0s limit=5m0s")
		require.Equal(t, 2, client.reads)
	})
	t.Run("latest policy uses its own head", func(t *testing.T) {
		client := &latestHeadClient{err: errors.New("the check must not read again")}
		r, output := newHeadAgeReader(model.DefaultBlock_Latest, limit, time.Hour, client)

		r.reportOldHead(t.Context(), headAt(300, headAgeNow.Add(-limit)), headAgeNow)
		require.Equal(t, []string{latestOld}, oldHeadErrors(output))
		require.Zero(t, client.reads)
	})
	t.Run("a block after the host clock is not old", func(t *testing.T) {
		r, output := newHeadAgeReader(model.DefaultBlock_Latest, limit, time.Hour, &latestHeadClient{})

		r.reportOldHead(t.Context(), headAt(300, headAgeNow.Add(time.Hour)), headAgeNow)
		require.Empty(t, oldHeadErrors(output))
	})
}

func TestOldPolicyBlockReportsAtItsLimit(t *testing.T) {
	const limit = time.Hour
	for _, test := range []struct {
		policy    model.DefaultBlock
		condition string
		message   string
	}{
		{model.DefaultBlock_Finalized, finalizedOld, "Finalized block is old"},
		{model.DefaultBlock_Safe, safeOld, "Safe block is old"},
	} {
		t.Run(test.policy.String(), func(t *testing.T) {
			client := &latestHeadClient{header: headAt(500, headAgeNow.Add(-10*time.Second))}
			r, output := newHeadAgeReader(test.policy, 5*time.Minute, limit, client)

			r.reportOldHead(t.Context(), headAt(400, headAgeNow.Add(-limit+time.Second)), headAgeNow)
			require.Empty(t, oldHeadErrors(output), "a block one second below the limit is not old")

			r.reportOldHead(t.Context(), headAt(400, headAgeNow.Add(-limit)), headAgeNow)
			logged := output.String()
			require.Equal(t, []string{test.condition}, oldHeadErrors(output))
			require.Contains(t, logged, test.message)
			require.Contains(t, logged, "block=400 age=1h0m0s limit=1h0m0s")
		})
	}

	r, output := newHeadAgeReader(model.DefaultBlock_Latest, 0, limit, &latestHeadClient{})
	r.reportOldHead(t.Context(), headAt(400, headAgeNow.Add(-2*limit)), headAgeNow)
	require.Empty(t, oldHeadErrors(output), "only the latest block limit applies to the latest policy")
}

func TestZeroTurnsOffEachHeadAgeLimit(t *testing.T) {
	old := headAgeNow.Add(-24 * time.Hour)
	t.Run("latest", func(t *testing.T) {
		client := &latestHeadClient{header: headAt(200, old)}
		r, output := newHeadAgeReader(model.DefaultBlock_Finalized, 0, time.Hour, client)

		r.reportOldHead(t.Context(), headAt(180, headAgeNow.Add(-time.Minute)), headAgeNow)
		require.Empty(t, oldHeadErrors(output))
		require.Zero(t, client.reads, "a check that is off does not read the latest block")
	})
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Finalized, model.DefaultBlock_Safe} {
		t.Run(policy.String(), func(t *testing.T) {
			client := &latestHeadClient{header: headAt(200, headAgeNow)}
			r, output := newHeadAgeReader(policy, 5*time.Minute, 0, client)

			r.reportOldHead(t.Context(), headAt(180, old), headAgeNow)
			require.Empty(t, oldHeadErrors(output))
		})
	}
}

func TestOldLatestBlockComesBeforeOldFinalizedBlock(t *testing.T) {
	client := &latestHeadClient{header: headAt(200, headAgeNow.Add(-6*time.Minute))}
	r, output := newHeadAgeReader(model.DefaultBlock_Finalized, 5*time.Minute, time.Hour, client)
	finalized := headAt(100, headAgeNow.Add(-2*time.Hour))

	r.reportOldHead(t.Context(), finalized, headAgeNow)
	require.Equal(t, []string{latestOld}, oldHeadErrors(output), "an old latest block hides the finalized one")

	// The latest block moves first after a stop. The finalized block has its
	// own report, so it logs at once.
	now := headAgeNow.Add(time.Minute)
	client.header = headAt(260, now)
	r.reportOldHead(t.Context(), finalized, now)
	require.Equal(t, []string{finalizedOld}, oldHeadErrors(output))
}

func TestOldHeadReportRepeatsAtItsInterval(t *testing.T) {
	for _, test := range []struct {
		name      string
		policy    model.DefaultBlock
		condition string
		interval  time.Duration
	}{
		// The ERROR of the latest block repeats each minute, and the ERROR of
		// the finalized block each 10 minutes.
		{"latest", model.DefaultBlock_Latest, latestOld, time.Minute},
		{"finalized", model.DefaultBlock_Finalized, finalizedOld, 10 * time.Minute},
		{"safe", model.DefaultBlock_Safe, safeOld, 10 * time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &latestHeadClient{header: headAt(900, headAgeNow)}
			r, output := newHeadAgeReader(test.policy, 5*time.Minute, time.Hour, client)
			old := headAt(100, headAgeNow.Add(-2*time.Hour))
			// The latest block of the client stays new. With the latest
			// policy the reader uses the policy head and does not read it.
			report := func(head *types.Header, now time.Time) []string {
				client.header = headAt(900, now)
				r.reportOldHead(t.Context(), head, now)
				return oldHeadErrors(output)
			}

			require.Equal(t, []string{test.condition}, report(old, headAgeNow))
			require.Empty(t, report(old, headAgeNow.Add(test.interval-time.Second)))
			require.Equal(t, []string{test.condition}, report(old, headAgeNow.Add(test.interval)))

			// A new block ends the report, so the next old block logs at once.
			now := headAgeNow.Add(test.interval + time.Second)
			require.Empty(t, report(headAt(901, now), now))
			require.Equal(t, []string{test.condition}, report(old, now.Add(time.Second)))
		})
	}
}

func TestFailedLatestReadKeepsTheReports(t *testing.T) {
	client := &latestHeadClient{header: headAt(200, headAgeNow.Add(-6*time.Minute))}
	r, output := newHeadAgeReader(model.DefaultBlock_Finalized, 5*time.Minute, time.Hour, client)
	finalized := headAt(100, headAgeNow.Add(-2*time.Hour))
	r.reportOldHead(t.Context(), finalized, headAgeNow)
	require.Equal(t, []string{latestOld}, oldHeadErrors(output))

	// Both reads come before the ERROR of the latest block is due again,
	// one minute after the first.
	client.header, client.err = nil, errors.New("provider unavailable")
	r.reportOldHead(t.Context(), finalized, headAgeNow.Add(30*time.Second))
	require.Empty(t, oldHeadErrors(output), "an unknown latest age reports neither block")

	client.header, client.err = headAt(200, headAgeNow.Add(-6*time.Minute)), nil
	r.reportOldHead(t.Context(), finalized, headAgeNow.Add(31*time.Second))
	require.Empty(t, oldHeadErrors(output), "the failed read did not end the open report")
}

func TestTickReportsOldHeadBeforeTheScan(t *testing.T) {
	client := newMockEthClient()
	client.On("HeaderByNumber", mock.Anything, mock.Anything).
		Return(headAt(110, time.Now().Add(-time.Hour)), nil)
	repo := newMockRepository()
	r := &Service{client: client, repository: repo, defaultBlock: model.DefaultBlock_Latest,
		readyMaxStaleness: time.Hour, latestBlockMaxAge: 5 * time.Minute}
	var output bytes.Buffer
	r.Logger = slog.New(slog.NewTextHandler(&output, nil))
	repo.On("ListApplications", mock.Anything, mock.Anything, mock.Anything, false).
		Run(func(mock.Arguments) {
			require.Contains(t, output.String(), "condition=latest_block_old", "the report comes before the scan")
		}).
		Return([]*model.Application{}, uint64(0), nil).Once()

	_, err := r.Tick(t.Context())
	require.NoError(t, err)
	require.True(t, r.Ready(), "the report does not change readiness")
	require.Equal(t, []string{latestOld}, oldHeadErrors(&output))
	repo.AssertExpectations(t)
}

func TestCreateRejectsNegativeHeadAgeLimits(t *testing.T) {
	for _, cfg := range []config.EvmreaderConfig{
		{EvmReaderLatestBlockMaxAge: -time.Second},
		{EvmReaderFinalizedBlockMaxAge: -time.Second},
	} {
		_, err := Create(t.Context(), &CreateInfo{Config: cfg})
		require.ErrorContains(t, err, "must be non-negative")
	}
}
