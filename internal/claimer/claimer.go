// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

// Package claimer observes Authority and Quorum claims and publishes eligible claims.
package claimer

import (
	"context"
	"errors"
	"time"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
)

func (s *Service) Tick(ctx context.Context) (reschedule bool, err error) {
	defer func() {
		if txsender.HardFailure(err) {
			cause := err
			s.failure.CompareAndSwap(nil, &cause)
			if time.Since(s.observationHardWarnedAt) < claimWarningInterval {
				err = nil
			} else {
				s.observationHardWarnedAt = time.Now()
			}
		}
		switch {
		case txsender.ShutdownOnly(ctx, err, txsender.ErrLimit, repository.ErrLockTimeout):
			reschedule, err = false, nil
		case errors.Is(err, repository.ErrLockTimeout) && txsender.WaitOnly(err, repository.ErrLockTimeout):
			s.Logger.Warn("Claim observation waits for a database lock; retrying at the next tick", "error", err)
			err = nil
		case txsender.WaitOnly(err):
			s.Logger.Debug("Claim observation deferred", "error", err)
			err = nil
		}
	}()
	block, err := s.blockchain.getDefaultBlockNumber(ctx)
	if err != nil {
		return false, err
	}
	if s.claimObserver == nil {
		return false, nil
	}
	reschedule, err = s.claimObserver.observe(ctx, block.Uint64())
	if err != nil {
		return reschedule, err
	}
	voteErr := s.claimObserver.observeQuorumSubmissions(ctx, block.Uint64())
	if txsender.HardFailure(voteErr) || ctx.Err() != nil {
		return reschedule, errors.Join(voteErr, ctx.Err())
	}
	return reschedule, errors.Join(voteErr, s.observeClaimDiagnostics(ctx, block.Uint64()))
}

func (s *Service) Ready() bool {
	return s.failure.Load() == nil && (!s.submissionEnabled || s.publicationReady.Load())
}
