// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"context"
	"math"
	"time"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/cartesi/rollups-node/internal/model"
)

// The time between two reports of a block that stays old. While the latest
// block is old, the node does not see the moves of an opponent, and a
// response time can be a few minutes. An alert rule with a window of some
// minutes stays active only if the ERROR repeats in that window. An old safe
// or finalized block delays work that uses the observation policy.
const (
	oldLatestHeadReportInterval = time.Minute
	oldPolicyHeadReportInterval = 10 * time.Minute
)

// oldHeadReports keeps the time of the last latest and policy reports. A zero
// time means that the next old block logs at once.
type oldHeadReports struct {
	latest, policy time.Time
}

// reportOldHead compares block timestamps with the host clock. The deadline
// alerts of the node count blocks, so they stay silent when the head stops.
// This check finds that case. A latest block older than its limit means that
// the provider does not follow the chain, that the chain stopped or that the
// host clock is ahead. When the latest block is recent, check the safe or
// finalized policy block used by the reader. The check only logs. A zero limit
// turns off its check. A failed read of the latest block leaves both reports
// as they are, because an unknown age does not show a new block.
func (r *Service) reportOldHead(ctx context.Context, policyHead *types.Header, now time.Time) {
	if r.latestBlockMaxAge > 0 {
		latest := policyHead
		if r.defaultBlock != model.DefaultBlock_Latest {
			var err error
			if latest, err = r.fetchMostRecentHeader(ctx, model.DefaultBlock_Latest); err != nil {
				r.Logger.Debug("Could not read the latest block for its age check", "error", err)
				return
			}
		}
		if age := blockAge(latest, now); age >= r.latestBlockMaxAge {
			if oldHeadReportDue(&r.oldHeadReports.latest, now, oldLatestHeadReportInterval) {
				r.Logger.Error("Latest block is old: the node does not see new moves of an opponent "+
					"while the dispute clocks run, and claims wait", "condition", "latest_block_old", "block", latest.Number,
					"age", age.Round(time.Second), "limit", r.latestBlockMaxAge)
			}
			return
		}
	}
	r.oldHeadReports.latest = time.Time{}

	if r.policyBlockMaxAge <= 0 || (r.defaultBlock != model.DefaultBlock_Safe && r.defaultBlock != model.DefaultBlock_Finalized) {
		return
	}
	age := blockAge(policyHead, now)
	if age < r.policyBlockMaxAge {
		r.oldHeadReports.policy = time.Time{}
		return
	}
	if !oldHeadReportDue(&r.oldHeadReports.policy, now, oldPolicyHeadReportInterval) {
		return
	}
	message := "Finalized block is old: input reading, tournament joins and epoch completion wait for finality"
	condition := "finalized_block_old"
	if r.defaultBlock == model.DefaultBlock_Safe {
		message = "Safe block is old: input reading, tournament joins and epoch completion wait for a new safe block"
		condition = "safe_block_old"
	}
	r.Logger.Error(message, "condition", condition, "block", policyHead.Number,
		"age", age.Round(time.Second), "limit", r.policyBlockMaxAge)
}

// oldHeadReportDue is true for the first report of an old block, and then
// each interval while the block stays old.
func oldHeadReportDue(last *time.Time, now time.Time, interval time.Duration) bool {
	if !last.IsZero() && now.Sub(*last) < interval {
		return false
	}
	*last = now
	return true
}

// blockAge is the time from the block timestamp to now. A block with a
// timestamp after now has age zero.
func blockAge(header *types.Header, now time.Time) time.Duration {
	produced := time.Unix(int64(min(header.Time, math.MaxInt64)), 0)
	return max(now.Sub(produced), 0)
}
