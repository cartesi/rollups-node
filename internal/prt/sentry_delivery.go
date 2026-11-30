// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
)

func (s *deliveryPass) nextSentry(
	ctx context.Context, head txsender.BlockRef, current *txsender.Current[actionID],
) (txsender.Decision[actionID], error) {
	s.sentryTurn = true
	i := s.sentryInventory
	if i == nil || i.head != head {
		return txsender.Wait[actionID]("optional PRT inventory is unavailable at the action head"), nil
	}
	if i.pageLimit {
		s.reportSentryPageLimit(head, i.boundary)
	}
	if i.firstPage && i.global == nil {
		s.sentry.prune(i.apps)
	}
	blocker, err := s.sentryBlocker(ctx, head, i)
	if err != nil {
		return txsender.Wait[actionID]("optional PRT priority was not verified"), err
	}
	if blocker != nil {
		s.reportBlockedSentryApplications(ctx, head, i, blocker)
		return txsender.Wait[actionID]("ordinary PRT inventory does not allow optional work"), nil
	}
	if current == nil && len(i.apps) == 0 {
		return txsender.Wait[actionID]("no actionable PRT declaration"), nil
	}
	if err := s.verifyPublicationPair(ctx, i.facts, head); err != nil {
		i.blockAll("unverified_observation", err)
		return txsender.Wait[actionID]("optional PRT inventory is unavailable at the action head"), err
	}
	if current != nil {
		plan, app, err := s.fixedSentryPlan(context.WithValue(ctx, sentryInventoryKey{}, i), head, i.facts, current.Action)
		if app != nil {
			s.reportSentryPlan(ctx, app, head, plan, err, false)
		}
		if txsender.PassInvalid(err) || ctx.Err() != nil {
			return txsender.Wait[actionID]("optional PRT eligibility is unavailable"), errors.Join(err, ctx.Err())
		}
		hold := &sentryBlocker{action: current.Action, reason: string(plan.reason), nonce: s.diagnostics.nonce, err: err}
		if hold.reason == "" {
			hold.reason = "vote_pending"
		}
		if siblingErr := s.reportHeldSentrySiblings(ctx, head, i, hold); siblingErr != nil {
			return txsender.Wait[actionID]("optional PRT eligibility is unavailable"), errors.Join(err, siblingErr)
		}
		if err != nil {
			return txsender.Wait[actionID]("current sentry eligibility is unavailable"), err
		}
		switch {
		case plan.closed:
			return txsender.Cancel[actionID]("current sentry opportunity closed"), nil
		case plan.call != nil:
			s.selected = plan.call
			return txsender.Publish(plan.call.Key, plan.call.Request), nil
		default:
			return txsender.Wait[actionID]("current sentry transaction waits"), nil
		}
	}
	plan, err := s.visitSentryApplications(ctx, head, i)
	if err != nil {
		return txsender.Wait[actionID]("optional PRT eligibility is unavailable"), err
	}
	if plan != nil {
		s.selected = plan
		return txsender.Publish(plan.Key, plan.Request), nil
	}
	return txsender.Wait[actionID]("no actionable PRT declaration"), nil
}

func (s *deliveryPass) visitSentryApplications(
	ctx context.Context, head txsender.BlockRef, i *sentryInventory,
) (*plannedAction, error) {
	ctx = context.WithValue(ctx, sentryInventoryKey{}, i)
	for _, app := range i.apps {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if refusal, excluded := i.deploymentExclusion(app); excluded {
			s.reportSentryPlan(ctx, app, head, sentryPlan{reason: sentryDeploymentReason(refusal)}, refusal, false)
			continue
		}
		plan, err := s.planSentryDeclaration(ctx, app, head, i.facts, nil)
		s.reportSentryPlan(ctx, app, head, plan, err, false)
		if txsender.PassInvalid(err) {
			return nil, err
		}
		if plan.call != nil {
			return plan.call, nil
		}
	}
	return nil, ctx.Err()
}

func (s *delivery) fixedSentryPlan(ctx context.Context, head, facts txsender.BlockRef, action actionID) (
	sentryPlan, *model.Application, error,
) {
	app, err := s.repository.GetApplication(ctx, action.Application.Hex())
	if errors.Is(err, repository.ErrNotFound) || err == nil && (app == nil || app.ID != action.ApplicationID) {
		return sentryPlan{closed: true, reason: sentryApplicationRemoved}, nil, nil
	}
	if err != nil {
		return sentryPlan{reason: sentryApplicationMissing}, nil, errors.Join(err, txsender.ErrInconclusive)
	}
	plan, err := s.planSentryDeclaration(ctx, app, head, facts, &action)
	return plan, app, err
}

// PrepareRecheck captures the vote policy before the sender reads its fresh account.
func (s *deliveryPass) PrepareRecheck(ctx context.Context, action actionID) error {
	if action.Kind != sentryClaim || s.sentry == nil {
		return nil
	}
	s.recheckPolicy = txsender.BlockRef{}
	facts, err := s.observationReference(ctx)
	if err != nil {
		if txsender.PassInvalid(err) || ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		return errors.Join(txsender.ErrInconclusive, err)
	}
	s.recheckPolicy = facts
	return nil
}

func (s *deliveryPass) recheckSentry(ctx context.Context, head txsender.BlockRef, action actionID) (txsender.Eligibility, error) {
	if s.sentry == nil {
		return txsender.ProtocolWait, nil
	}
	facts := s.recheckPolicy
	s.recheckPolicy = txsender.BlockRef{}
	i, err := s.refreshSentryInventory(ctx, head, facts)
	if err != nil {
		return txsender.ProtocolWait, err
	}
	if i.pageLimit {
		s.reportSentryPageLimit(head, i.boundary)
	}
	blocker, err := s.sentryBlocker(ctx, head, i)
	if err != nil {
		return txsender.ProtocolWait, err
	}
	if blocker != nil {
		s.reportBlockedSentryApplications(ctx, head, i, blocker)
		return txsender.ProtocolWait, nil
	}
	plan, app, err := s.fixedSentryPlan(context.WithValue(ctx, sentryInventoryKey{}, i), head, i.facts, action)
	if app != nil {
		s.reportSentryPlan(ctx, app, head, plan, err, false)
	}
	if err != nil {
		return txsender.ProtocolWait, err
	}
	if plan.call != nil && app != nil {
		s.reportSentryDissent(app, head, plan)
	}
	return plan.eligibility(), nil
}
