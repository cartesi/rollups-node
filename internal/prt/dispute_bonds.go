// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
)

type disputeBondReader interface {
	ListRecoverableChildBonds(context.Context, int64, common.Address, *common.Address, uint64) (
		[]repository.ChildBondRecoveryCandidate, error)
}

func (s *delivery) planChildRecovery(
	ctx context.Context, app *model.Application, head, facts txsender.BlockRef,
) (*plannedAction, error) {
	if s.disputeBonds == nil || facts.Hash == (common.Hash{}) || facts.Number > head.Number {
		return nil, nil
	}
	after := s.childRecoveryAfter[app.ID]
	if after != nil {
		recordSentryRecovery(ctx, app, "partial_child_recovery", nil)
	}
	candidates, err := s.disputeBonds.ListRecoverableChildBonds(ctx, app.ID, s.txOptsFactory.From(),
		after, rootBondRecoveryPageSize)
	if err != nil {
		return nil, err
	}
	for _, candidate := range candidates {
		s.childRecoveryAfter[app.ID] = new(candidate.Tournament)
		call, err := s.childRecoveryCall(ctx, app, candidate.EpochIndex, candidate.Tournament, head, facts, false)
		if err != nil {
			if txsender.PassInvalid(err) || ctx.Err() != nil {
				return nil, err
			}
			recordSentryRecovery(ctx, app, "child_recovery", err)
			scope := actionID{ApplicationID: app.ID, Target: candidate.Tournament, Kind: recoverBond}
			if !sentryPostSign(ctx) && s.planningWarningDue(scope) {
				s.Logger.Warn("PRT child bond recovery deferred", "application", app.IApplicationAddress, "epoch",
					candidate.EpochIndex, "tournament", candidate.Tournament, "error", err)
			}
			continue
		}
		if call != nil {
			return call, nil
		}
	}
	if len(candidates) < rootBondRecoveryPageSize {
		delete(s.childRecoveryAfter, app.ID)
	} else {
		recordSentryRecovery(ctx, app, "partial_child_recovery", nil)
	}
	return nil, nil
}

// Check the certified child and policy before planning a recovery. A
// conclusive deployment refusal still permits a closure read for a retained
// recovery so a closed bond can release its nonce without permitting a send.
func (s *delivery) childRecoveryCall(
	ctx context.Context, app *model.Application, epoch uint64, target common.Address, head, facts txsender.BlockRef,
	retained bool,
) (*plannedAction, error) {
	ctx = withLiveBlock(ctx, head.Number, head.Hash)
	completion, err := s.deploymentCompletion(ctx, app, epoch)
	if err != nil {
		refusal, conclusive := errors.AsType[*model.DeploymentRefusal](err)
		if retained && conclusive && refusal.Conclusive {
			if pairErr := s.verifyPublicationPair(ctx, facts, head); pairErr != nil {
				return nil, fmt.Errorf("verify retained child bond policy ancestry: %w", pairErr)
			}
			if recoverable, closeErr := s.bondRecoverable(ctx, target, head); closeErr != nil || !recoverable {
				return nil, closeErr
			}
		}
		return nil, err
	}
	if !completion.Application.Enabled {
		return nil, errProtocolWait
	}
	app = completion.Application
	name := app.IApplicationAddress.Hex()
	child, err := s.repository.GetTournament(ctx, name, target.Hex())
	if err != nil {
		return nil, err
	}
	if child == nil || child.Address != target || child.EpochIndex != epoch || child.ApplicationID != app.ID ||
		child.Level == 0 || child.CreationEvent == nil || child.ParentMatchIDHash == nil || child.ParentTournamentAddress == nil {
		return nil, txsender.ErrInconclusive
	}
	if created := child.CreationEvent; created.BlockNumber > facts.Number {
		return nil, fmt.Errorf("child creation block %d (transaction %s, log %d) is ahead of policy block %d hash %s: %w",
			created.BlockNumber, created.TxHash, created.LogIndex, facts.Number, facts.Hash, txsender.ErrInconclusive)
	}
	if err := s.verifyPublicationPair(ctx, facts, head); err != nil {
		return nil, fmt.Errorf("verify child bond recovery policy ancestry: %w", err)
	}
	root, err := s.repository.GetTournament(ctx, name, child.ParentTournamentAddress.Hex())
	if err != nil {
		return nil, err
	}
	parent, err := s.repository.GetMatch(ctx, name, epoch, child.ParentTournamentAddress.Hex(), child.ParentMatchIDHash.Hex())
	if err != nil {
		return nil, err
	}
	if root == nil || parent == nil || root.Address != *child.ParentTournamentAddress ||
		root.ApplicationID != app.ID || root.EpochIndex != epoch ||
		parent.IDHash != *child.ParentMatchIDHash || parent.TournamentAddress != root.Address || child.Level != root.Level+1 {
		return nil, fmt.Errorf("%w: child %s bond has no certified parent", txsender.ErrInconclusive, target)
	}
	creation, err := s.readStoredChildCreation(ctx, root, parent, child, head)
	if err != nil {
		return nil, err
	}
	projection := *child
	if err := applyTournamentCreationEvent(&projection, creation); err != nil {
		return nil, err
	}
	if recoverable, err := s.bondRecoverable(ctx, target, head); err != nil || !recoverable {
		return nil, err
	}
	call, err := s.recoveryCall(ctx, app, epoch, target, head)
	if call != nil {
		call.Key.Generation = child.CreationEvent.TxHash
	}
	return call, err
}
