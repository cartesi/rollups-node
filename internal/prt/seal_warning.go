// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"time"

	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
)

type sealWarning uint8

const (
	sealWithinGrace sealWarning = iota
	sealOverdue
	sealWindowClosed
	sealLatestUnavailable
)

type sealLatestSample struct {
	head       *txsender.BlockRef
	err        error
	persistent bool
}

// sealWarningAt uses one clock origin for both emitters. A head before the
// anchor or an unknown local result cannot prove delay. A known close takes
// precedence over the budget.
func sealWarningAt(seal rootSeal, start, budget, closeBlock, policy uint64, latest sealLatestSample) sealWarning {
	head := policy
	if latest.head != nil {
		head = max(policy, latest.head.Number)
	}
	if head >= closeBlock {
		return sealWindowClosed
	}
	origin, elapsedAt := start, policy // The restart fallback subtracts the finality distance.
	if seal.firstLatest != nil {
		origin, elapsedAt = *seal.firstLatest, head
	}
	if !seal.awaitingAnchor && !seal.resultUnknown && elapsedAt >= origin && elapsedAt-origin > budget {
		return sealOverdue
	}
	if latest.persistent {
		return sealLatestUnavailable
	}
	return sealWithinGrace
}

func (s *Service) readSealLatest(ctx context.Context, appID int64, root common.Address, facts txsender.BlockRef) sealLatestSample {
	head, err := s.latestBlock(ctx, facts)
	seal, tracked := s.rootSeals[appID]
	if err == nil {
		if tracked && seal.root == root && !seal.latestFailure.IsZero() {
			seal.latestFailure = time.Time{}
			s.rootSeals[appID] = seal
		}
		return sealLatestSample{head: &head}
	}
	if !tracked || seal.root != root || txsender.ShutdownOnly(ctx, err) {
		return sealLatestSample{err: err}
	}
	if seal.latestFailure.IsZero() {
		seal.latestFailure = time.Now()
		s.rootSeals[appID] = seal
	}
	return sealLatestSample{err: err, persistent: time.Since(seal.latestFailure) >= publicationWarningInterval}
}
