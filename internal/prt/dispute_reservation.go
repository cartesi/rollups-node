// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
)

type disputeReservation struct {
	head       txsender.BlockRef
	from       uint64
	opensAt    uint64
	exclusive  uint64
	sendBlocks uint64
	timeout    actionID
}

func disputeReservationScope(key actionID) actionID {
	key.Identity, key.Generation, key.Move = common.Hash{}, common.Hash{}, waitForDisputeMove
	return key
}

func (s *delivery) recordDisputeReservation(
	path disputePath, tournament *model.Tournament, match *model.Match, local model.CommitmentSide,
	decision disputeDecision, timing leafTiming,
) {
	scope := actionID{ApplicationID: path.app.ID, Application: path.app.IApplicationAddress, Epoch: path.epoch.Index,
		Kind: defendDispute, Match: match.IDHash, Target: tournament.Address}
	if tournament.Kind != model.TournamentKindLeaf || match.Snapshot.Phase != model.MatchPhaseSealed || local == "" ||
		match.LeafSeal == nil {
		delete(s.disputeReservations, scope)
		return
	}
	own, opponent := match.LeafSeal.DeadlineOne, match.LeafSeal.DeadlineTwo
	if local == model.CommitmentSideTwo {
		own, opponent = opponent, own
	}
	if own <= opponent || !canIncludeBefore(opponent, timing.timeoutBlocks, own) ||
		!canIncludeBefore(path.head.Number, 1, own) {
		delete(s.disputeReservations, scope)
		return
	}
	if s.disputeReservations == nil {
		s.disputeReservations = make(map[actionID]disputeReservation)
	}
	from := opponent - min(opponent, max(timing.proofBlocks, timing.timeoutBlocks, 1))
	if decision.reserveSigner || decision.move == winDisputeByTimeout {
		from = min(from, path.head.Number)
	}
	s.disputeReservations[scope] = disputeReservation{head: path.head, from: from, opensAt: opponent, exclusive: own,
		sendBlocks: timing.timeoutBlocks}
}

func (s *delivery) expireDisputeReservations(head uint64) {
	for scope, reservation := range s.disputeReservations {
		if !canIncludeBefore(head, 1, reservation.exclusive) {
			delete(s.disputeReservations, scope)
		}
	}
}

func (s *delivery) disputeReserves(
	ctx context.Context, head txsender.BlockRef, action actionID, deadline uint64, unavailable func(actionID) bool,
) (bool, error) {
	if len(s.disputeReservations) == 0 {
		return false, nil
	}
	timing := s.disputeBudget.leafTiming(true)
	publication := timing.proofBlocks
	if action.Move == winDisputeByTimeout {
		publication = timing.timeoutBlocks
	}
	blocking := func(reservation disputeReservation) bool {
		return reservation.blocks(head.Number, deadline, publication) &&
			(deadline == 0 || reservation.timeout == (actionID{}) || !unavailable(reservation.timeout))
	}
	err := s.refreshDisputeReservations(ctx, head, blocking)
	if txsender.PassInvalid(err) || ctx.Err() != nil || err != nil && deadline == 0 {
		return true, errors.Join(err, ctx.Err())
	}
	for _, reservation := range s.disputeReservations {
		if reservation.head == head && blocking(reservation) {
			return true, nil
		}
	}
	return false, nil
}

func (r disputeReservation) blocks(head, deadline, publication uint64) bool {
	if head < r.from || !canIncludeBefore(head, 1, r.exclusive) {
		return false
	}
	if deadline == 0 {
		return true
	}
	if deadline <= r.exclusive {
		return false
	}
	// The other move can use this nonce when both moves can still land.
	// The timeout can first be planned at opensAt and expires exclusively.
	firstInclusion := head + min(max(publication, 1), math.MaxUint64-head)
	return !canIncludeBefore(max(firstInclusion, r.opensAt), r.sendBlocks, r.exclusive)
}

func (s *delivery) refreshDisputeReservations(
	ctx context.Context, head txsender.BlockRef, blocking func(disputeReservation) bool,
) error {
	var errs []error
	for scope, reservation := range s.disputeReservations {
		if !blocking(reservation) {
			continue
		}
		app, err := s.repository.GetApplication(ctx, scope.Application.Hex())
		if errors.Is(err, repository.ErrNotFound) || err == nil && (!applicationAllowsDisputeWork(app) || app.ID != scope.ApplicationID) {
			delete(s.disputeReservations, scope)
			continue
		}
		if err == nil && reservation.head == head {
			continue
		}
		if err == nil {
			delete(s.disputeReservations, scope)
			_, err = s.disputeCalls(ctx, app, head, txsender.BlockRef{}, &scope)
			err = disputeRefusalWait(err)
			if err == nil || err == errProtocolWait || err == errDisputeInactive {
				continue
			}
			s.disputeReservations[scope] = reservation
		}
		if current, exists := s.disputeReservations[scope]; exists && current.head == head && err != nil {
			current.head = txsender.BlockRef{}
			s.disputeReservations[scope] = current
		}
		err = fmt.Errorf("refresh PRT reserve for match %s in %s: %w", scope.Match, scope.Target, err)
		if s.planningWarningDue(scope) {
			s.Logger.Warn("PRT cannot verify a leaf reservation", "application", scope.Application, "epoch", scope.Epoch,
				"tournament", scope.Target, "match", scope.Match, "deadline_block", reservation.exclusive, "error", err)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
