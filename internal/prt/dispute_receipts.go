// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

type knownDisputeAttempt struct {
	hash     common.Hash
	action   actionID
	nonce    uint64
	deadline uint64
}

const disputeReceiptQueue = 128
const disputeReceiptBatch = 8

// The publisher records known hashes without waiting on the observer's RPCs.
func (d *delivery) recordDisputeAttempt(report txsender.Report[actionID]) {
	if d.disputeAttempts == nil || !report.Attempted || report.Canceling || report.Current == nil ||
		report.Hash == (common.Hash{}) ||
		(report.Class != txsender.Accepted && report.Class != txsender.Known && report.Class != txsender.Uncertain) {
		return
	}
	attempt := knownDisputeAttempt{hash: report.Hash, action: report.Current.Action, nonce: report.Nonce,
		deadline: d.diagnostics.pendingDeadline(report.Current.Action)}
	select {
	case d.disputeAttempts <- attempt:
	default:
		if d.planningWarningDue(attempt.action) {
			d.Logger.Warn("PRT attempt receipt diagnostics could not keep up",
				"application", attempt.action.Application, "tournament", attempt.action.Target, "transaction", attempt.hash)
		}
	}
}

// The observer owns the receipt queue. Receipt evidence never changes
// publication eligibility or writes a result.
func (s *Service) diagnoseDisputeAttempts(ctx context.Context) {
	if s.delivery.disputeAttempts == nil {
		return
	}
drain:
	for len(s.receiptDiagnostics) < disputeReceiptQueue {
		select {
		case attempt := <-s.delivery.disputeAttempts:
			if !s.knownReceiptHash(attempt.hash) {
				s.receiptDiagnostics = append(s.receiptDiagnostics, attempt)
			}
		default:
			break drain
		}
	}
	var consumed uint64
	knownConsumed := false
	for range min(disputeReceiptBatch, len(s.receiptDiagnostics)) {
		attempt := s.receiptDiagnostics[0]
		s.receiptDiagnostics = s.receiptDiagnostics[1:]
		if s.diagnoseDisputeAttempt(ctx, attempt) {
			if !knownConsumed || attempt.nonce > consumed {
				consumed, knownConsumed = attempt.nonce, true
			}
		} else {
			s.receiptDiagnostics = append(s.receiptDiagnostics, attempt)
		}
	}
	if knownConsumed {
		keep := s.receiptDiagnostics[:0]
		for _, attempt := range s.receiptDiagnostics {
			if attempt.nonce > consumed {
				keep = append(keep, attempt)
			}
		}
		s.receiptDiagnostics = keep
	}
}

func (s *Service) knownReceiptHash(hash common.Hash) bool {
	for _, attempt := range s.receiptDiagnostics {
		if attempt.hash == hash {
			return true
		}
	}
	return false
}

func (s *Service) diagnoseDisputeAttempt(ctx context.Context, attempt knownDisputeAttempt) bool {
	receipt, err := s.client.TransactionReceipt(ctx, attempt.hash)
	if err != nil || receipt == nil || receipt.TxHash != attempt.hash ||
		receipt.BlockNumber == nil || !receipt.BlockNumber.IsUint64() ||
		(receipt.Status != types.ReceiptStatusFailed && receipt.Status != types.ReceiptStatusSuccessful) {
		if err != nil && !errors.Is(err, ethereum.NotFound) && ctx.Err() == nil {
			s.Logger.Debug("PRT attempt receipt unavailable", "transaction", attempt.hash, "error", err)
		}
		return false
	}
	block := txsender.BlockRef{Number: receipt.BlockNumber.Uint64(), Hash: receipt.BlockHash}
	canonical, err := s.delivery.deliveryBackend.Canonical(ctx, block)
	if err != nil || !canonical {
		return false
	}
	if attempt.deadline != 0 && (attempt.action.Kind == defendDispute || attempt.action.Kind == joinTournament) {
		result := "included"
		if receipt.Status == types.ReceiptStatusFailed {
			result = "reverted"
		}
		s.Logger.Info("PRT observed the mined result of a pending timed action", "condition", "prt_pending_priority_receipt",
			"reason", result, "transaction", attempt.hash, "nonce", attempt.nonce, "deadline_block", attempt.deadline,
			"address", attempt.action.Application, "epoch", attempt.action.Epoch, "tournament", attempt.action.Target,
			"match", attempt.action.Match, "block", block.Number, "block_hash", block.Hash)
	}
	if receipt.Status == types.ReceiptStatusFailed {
		state, err := s.readRevertedDisputeState(ctx, attempt, block)
		if err != nil {
			state = "unknown"
		}
		s.Logger.Warn("PRT transaction reverted in a canonical block",
			"application", attempt.action.Application, "epoch", attempt.action.Epoch, "target", attempt.action.Target,
			"action", actionName(attempt.action.Kind), "move", attempt.action.Move, "match", attempt.action.Match, "nonce", attempt.nonce,
			"transaction", attempt.hash, "block", block.Number, "block_hash", block.Hash, "action_state", state, "state_error", err)
	}
	return true
}

func (s *Service) serveDisputeReceipts(ctx context.Context) {
	poll := time.NewTicker(s.pollInterval)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
			s.diagnoseDisputeAttempts(ctx)
		}
	}
}

// The receipt-block view can show a completed or changed obligation. This
// diagnosis is independent of the provider's execution-error name.
func (s *Service) readRevertedDisputeState(
	ctx context.Context, attempt knownDisputeAttempt, block txsender.BlockRef,
) (string, error) {
	action := attempt.action
	if action.Kind != defendDispute && action.Kind != recoverBond && action.Kind != joinTournament {
		return "check_consensus_result", nil
	}
	tx, pending, err := s.client.TransactionByHash(ctx, attempt.hash)
	if err != nil {
		return "", err
	}
	if pending || tx == nil || tx.Hash() != attempt.hash || tx.Nonce() != attempt.nonce || tx.To() == nil || *tx.To() != action.Target {
		return "", txsender.ErrInconclusive
	}
	data := tx.Data()
	if crypto.Keccak256Hash(action.Target[:], common.LeftPadBytes(tx.Value().Bytes(), common.HashLength), data) != action.Identity {
		return "", txsender.ErrInconclusive
	}
	adapter, err := s.adapterFactory.CreateTournamentAdapter(action.Target)
	if err != nil {
		return "", err
	}
	opts := pinnedCallOpts(withLiveBlock(ctx, block.Number, block.Hash), block.Number)
	switch {
	case action.Kind == recoverBond:
		bond, err := adapter.BondRecovery(opts)
		if err != nil {
			return "", err
		}
		return string(bond.Disposition), nil
	case action.Kind == joinTournament || action.Move == joinDisputeChild:
		const selector, joinWords, openingStartWord = 4, 4, 2
		if len(data) < selector+joinWords*common.HashLength {
			return "", txsender.ErrInconclusive
		}
		left := selector + openingStartWord*common.HashLength
		root := crypto.Keccak256Hash(data[left : selector+joinWords*common.HashLength])
		joined, err := adapter.CommitmentStanding(opts, root)
		if err != nil {
			return "", err
		}
		if joined.Joined {
			return "commitment_joined", nil
		}
		standing, err := adapter.Standing(opts)
		if err != nil {
			return "", err
		}
		if !standing.AcceptsJoins {
			return "join_closed", nil
		}
		return "join_still_open", nil
	default:
		return revertedDisputeMatchState(opts, adapter, action, data)
	}
}

func revertedDisputeMatchState(opts *bind.CallOpts, adapter TournamentAdapter, action actionID, data []byte) (string, error) {
	const selector = 4
	if len(data) < selector+2*common.HashLength {
		return "check_parent_link", nil
	}
	one := common.BytesToHash(data[selector : selector+common.HashLength])
	two := common.BytesToHash(data[selector+common.HashLength : selector+2*common.HashLength])
	if crypto.Keccak256Hash(one[:], two[:]) != action.Match {
		return "", txsender.ErrInconclusive
	}
	view, err := adapter.MatchSnapshot(opts, one, two)
	if err != nil {
		return "", err
	}
	if view.Phase == model.MatchPhaseUninitialized {
		return "match_consumed", nil
	}
	return string(view.Phase) + "/" + string(view.TimeoutOutcome), nil
}
