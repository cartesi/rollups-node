// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
)

type sentryDiagnostics struct {
	apps     map[repository.DeploymentIdentity]*sentryApplicationNotice
	pageWarn time.Time
}

type sentryApplicationNotice struct {
	role          string
	rosterChecked bool
	epoch         uint64
	hasEpoch      bool
	usedSlots     map[string]struct{}
	lastEligible  *sentryOpportunity
	closedReason  sentryReason
	missed        bool
	dissentEpoch  uint64
	dissentHashes map[common.Hash]struct{}
	wait          sentryReason
	waitTimes     map[sentryReason]sentryWaitTimes
}

type sentryWaitTimes struct {
	since    time.Time
	warnedAt time.Time
}

type sentryOpportunity struct {
	epoch  uint64
	slot   *big.Int
	head   txsender.BlockRef
	window sentryWindow
}

func (w sentryWindow) logger(log *slog.Logger, prefix string) *slog.Logger {
	if w.period == nil {
		if w.stage != 0 {
			log = log.With(prefix+"staging_block", w.stage)
		}
		return log.With(prefix+"last_useful_block_known", false)
	}
	// Inclusion in the next block must be strictly before expiry.
	const lastUsefulHeadOffset = 2
	expiry := new(big.Int).Add(new(big.Int).SetUint64(w.stage), w.period)
	lastUseful := expiry.Sub(expiry, big.NewInt(lastUsefulHeadOffset))
	log = log.With(prefix+"staging_block", w.stage, prefix+"staging_period", w.period.String())
	if lastUseful.Sign() < 0 {
		return log.With(prefix+"last_useful_block_known", false)
	}
	return log.With(prefix+"last_useful_block_known", true, prefix+"last_useful_block", lastUseful.String())
}

func newSentryDiagnostics() *sentryDiagnostics {
	return &sentryDiagnostics{apps: make(map[repository.DeploymentIdentity]*sentryApplicationNotice)}
}

func (d *sentryDiagnostics) application(app *model.Application) *sentryApplicationNotice {
	key := deploymentIdentity(app)
	if d.apps[key] == nil {
		d.apps[key] = new(sentryApplicationNotice)
	}
	return d.apps[key]
}

func (d *sentryDiagnostics) prune(apps []*model.Application) {
	current := make(map[repository.DeploymentIdentity]struct{}, len(apps))
	for _, app := range apps {
		current[deploymentIdentity(app)] = struct{}{}
	}
	for key := range d.apps {
		if _, found := current[key]; !found {
			delete(d.apps, key)
		}
	}
}

func (s *delivery) sentryLogger(app *model.Application, head txsender.BlockRef) *slog.Logger {
	return s.Logger.With("application", app.Name, "address", app.IApplicationAddress,
		"dave", app.IConsensusAddress, "block", head.Number, "block_hash", head.Hash)
}

func (s *delivery) reportSentryRole(
	ctx context.Context, app *model.Application, head txsender.BlockRef, adapter sentryDaveConsensus, slot *big.Int,
) {
	notice := s.sentry.application(app)
	// The role read can recover while the root is still waiting for a winner.
	delete(notice.waitTimes, sentryMembershipUnread)
	if slot.Sign() != 0 {
		delete(notice.waitTimes, sentrySignerNotRegistered)
	}
	log := s.sentryLogger(app, head)
	if notice.role != slot.String() {
		log.Info("PRT sentry role changed", "condition", "prt_sentry_role_checked",
			"signer", s.txOptsFactory.From(), "previous_slot", notice.role, "slot", slot.String())
		notice.role = slot.String()
	}
	if !notice.rosterChecked {
		count, manager, err := adapter.SentryRoster(ctx, head)
		if err == nil && count != nil {
			notice.rosterChecked = true
			if count.Sign() == 0 || slot.Sign() == 0 && manager == (common.Address{}) {
				log.Warn("PRT sentry role cannot be assigned by rotation", "condition", "prt_sentry_role_permanent",
					"sentry_count", count.String(), "manager", manager, "slot", slot.String())
			}
		}
	}
}

func (s *delivery) reportSentryPlan(
	ctx context.Context, app *model.Application, head txsender.BlockRef, plan sentryPlan, err error, held bool,
) {
	if ctx.Err() != nil {
		return
	}
	notice := s.sentry.application(app)
	log := s.sentryLogger(app, head)
	if plan.root != (common.Address{}) {
		log = log.With("epoch", plan.epoch, "tournament", plan.root)
	}
	if !s.sentryEpochAdvanced(ctx, app, head, plan, notice) && plan.closed {
		s.reportSentryClosure(ctx, app, head, plan, notice, log)
	}
	if plan.root != (common.Address{}) && (!notice.hasEpoch || plan.epoch != notice.epoch) {
		notice.epoch, notice.hasEpoch = plan.epoch, true
		notice.usedSlots = make(map[string]struct{})
		notice.closedReason, notice.missed = "", false
		notice.clearWaits()
	}
	if plan.closed && plan.reason == sentrySlotUsed && plan.slot != nil {
		if _, logged := notice.usedSlots[plan.slot.String()]; !logged {
			log.Info("PRT sentry slot used", "condition", "prt_sentry_slot_used", "slot", plan.slot.String())
			if notice.usedSlots == nil {
				notice.usedSlots = make(map[string]struct{})
			}
			notice.usedSlots[plan.slot.String()] = struct{}{}
		}
	}
	if plan.call != nil {
		notice.lastEligible = &sentryOpportunity{epoch: plan.epoch, slot: new(big.Int).Set(plan.slot), head: head, window: plan.window}
		notice.closedReason = ""
		if !held {
			notice.clearWaits()
		} else {
			// A pass with a held vote keeps the signer_not_idle wait of this
			// application, so the operator gets that WARN before its vote is
			// lost (decided 2026-12-02).
			for reason := range notice.waitTimes {
				if reason != sentrySignerNotIdle && reason != sentrySiblingNonceHeld {
					delete(notice.waitTimes, reason)
				}
			}
		}
		return
	}
	log = plan.window.logger(log, "")
	if plan.reason == sentryNotRegistered {
		notice.warn(log, sentrySignerNotRegistered, true, "signer", s.txOptsFactory.From())
		return
	}
	if plan.reason == sentryApplicationFailed {
		notice.warn(log, sentryApplicationFailed, true, "error", err)
		return
	}
	if plan.reason == sentryDeploymentUnverified || plan.reason == sentryDeploymentRefused || plan.reason == sentryInvalidStopProof ||
		plan.reason == sentryResultIdentity || plan.reason == sentryInvalidStopBoundary ||
		plan.reason == sentryMissingStopBoundary || plan.reason == sentryUnknownStatus {
		notice.warn(log, plan.reason, true, "error", err)
		return
	}
	switch {
	case plan.closed || err != nil && (plan.reason == sentryEpochSealConflict ||
		plan.reason == sentryPolicySealConflict || plan.reason == sentryAcceptanceConflict):
		if plan.closed {
			notice.clearWaits()
		}
		if notice.closedReason != plan.reason {
			notice.closedReason = plan.reason
			level := slog.LevelInfo
			if err != nil {
				level = slog.LevelWarn
			}
			log.Log(ctx, level, "PRT sentry declaration refused",
				"condition", "prt_sentry_refused", "reason", plan.reason, "error", err)
		}
	case err != nil:
		notice.warn(log, plan.reason, false, "error", err)
	default:
		// last_wait names the last wait that has a WARN. The field wait has its own WARN,
		// prt_outputs_validator_wait, so a vote that it holds until the window closes names it.
		notice.wait = ""
		if plan.reason == sentryOutputsValidator {
			notice.wait = plan.reason
		}
		log.Debug("PRT sentry declaration waits", "condition", "prt_sentry_wait", "reason", plan.reason)
	}
}

func (s *delivery) sentryEpochAdvanced(ctx context.Context, app *model.Application, head txsender.BlockRef,
	plan sentryPlan, notice *sentryApplicationNotice,
) bool {
	if notice.lastEligible == nil || plan.root == (common.Address{}) || plan.epoch <= notice.lastEligible.epoch {
		return false
	}
	plan.reason = sentryEpochChanged
	s.reportSentryClosure(ctx, app, head, plan, notice, s.sentryLogger(app, head))
	notice.lastEligible = nil
	notice.clearWaits()
	return true
}

func (n *sentryApplicationNotice) clearWaits() {
	n.wait = ""
	clear(n.waitTimes)
}

func (n *sentryApplicationNotice) warn(log *slog.Logger, reason sentryReason, immediate bool, args ...any) {
	now := time.Now()
	n.wait = reason
	if n.waitTimes == nil {
		n.waitTimes = make(map[sentryReason]sentryWaitTimes)
	}
	times := n.waitTimes[reason]
	if times.since.IsZero() {
		times.since = now
		n.waitTimes[reason] = times
	}
	if !immediate && now.Sub(times.since) < publicationWarningInterval || now.Sub(times.warnedAt) < publicationWarningInterval {
		return
	}
	times.warnedAt = now
	n.waitTimes[reason] = times
	condition, message := "prt_sentry_wait", "PRT sentry declaration waits"
	switch reason { //nolint:exhaustive // Other reasons keep the generic wait condition.
	case sentrySignerNotRegistered:
		condition = "prt_sentry_signer_not_registered"
	case sentryDeploymentUnverified:
		condition = "prt_sentry_deployment_unverified"
	case sentryDeploymentRefused:
		condition, message = "prt_sentry_deployment_refused", "PRT sentry declaration refused"
	}
	log.With("condition", condition, "reason", reason).Warn(message, args...)
}

func (s *delivery) reportSentryClosure(
	ctx context.Context, app *model.Application, head txsender.BlockRef, plan sentryPlan,
	n *sentryApplicationNotice, log *slog.Logger,
) {
	previous := n.lastEligible
	if previous == nil || n.missed {
		return
	}
	if plan.reason == sentrySlotUsed && plan.epoch == previous.epoch && plan.slot.Cmp(previous.slot) == 0 {
		n.lastEligible = nil
		return
	}
	// Read the exact old bitmap. A used slot on the next epoch is unrelated.
	var used bool
	var err error
	if plan.reason == sentryDeploymentChanged || plan.reason == sentryApplicationDisabled {
		err = txsender.ErrInconclusive
	} else {
		used, err = s.readClosedSlot(ctx, app, head, previous)
	}
	n.lastEligible = nil
	switch {
	case err != nil:
		log.Info("PRT sentry opportunity closed with vote status unknown", "condition", "prt_sentry_refused",
			"reason", plan.reason, "closed_epoch", previous.epoch, "slot", previous.slot.String(), "error", err)
	case used:
		log.Info("PRT sentry slot used", "condition", "prt_sentry_slot_used",
			"closed_epoch", previous.epoch, "slot", previous.slot.String())
	default:
		n.missed = true
		log.Warn("PRT sentry opportunity closed with unused slot", "condition", "prt_sentry_missed",
			"reason", plan.reason, "closed_epoch", previous.epoch, "slot", previous.slot.String(), "last_wait", n.wait)
	}
}

func (s *delivery) readClosedSlot(ctx context.Context, app *model.Application, head txsender.BlockRef,
	previous *sentryOpportunity,
) (bool, error) {
	reader, err := s.adapterFactory.CreateDaveConsensusAdapter(app.IConsensusAddress)
	if err != nil {
		return false, err
	}
	adapter, ok := reader.(sentryDaveConsensus)
	if !ok {
		return false, txsender.ErrUnsupported
	}
	return adapter.SentryClaimed(ctx, previous.epoch, previous.slot, head)
}

func (s *delivery) reportSentryDissent(app *model.Application, head txsender.BlockRef, p sentryPlan) {
	winner := p.evidence.stage.WinnerPostEpochMachineStateHash
	if p.hash == winner {
		return
	}
	notice := s.sentry.application(app)
	if p.epoch < notice.dissentEpoch {
		return
	}
	if p.epoch > notice.dissentEpoch || notice.dissentHashes == nil {
		notice.dissentEpoch = p.epoch
		notice.dissentHashes = make(map[common.Hash]struct{})
	}
	if _, reported := notice.dissentHashes[p.hash]; reported {
		return
	}
	notice.dissentHashes[p.hash] = struct{}{}
	phase := "root_winner"
	if p.evidence.sealed.IsTournamentResultStaged {
		phase = "staged"
	}
	s.sentryLogger(app, head).Warn("PRT sentry plans to declare a different computed hash", "condition", "prt_sentry_dissent",
		"epoch", p.epoch, "tournament", p.root, "declared_hash", p.hash, "winner_hash", winner,
		"phase", phase, "staging_block", p.evidence.sealed.StagingBlockNumber)
}

func (s *delivery) reportSentryPageLimit(head txsender.BlockRef, boundary int64) {
	if !warningDue(s.sentry.pageWarn) {
		return
	}
	s.sentry.pageWarn = time.Now()
	s.Logger.Warn("PRT sentry application inventory exceeds one page",
		"condition", "prt_sentry_wait", "reason", "application_page_limit", "last_useful_block_known", false,
		"page_size", deliveryApplicationPageSize, "enabled_lower_bound", deliveryApplicationPageSize+1,
		"application_boundary", boundary, "block", head.Number, "block_hash", head.Hash)
}

func (s *delivery) reportHeldSentrySiblings(ctx context.Context, head txsender.BlockRef, i *sentryInventory, blocker *sentryBlocker) error {
	ctx = context.WithValue(ctx, sentryInventoryKey{}, i)
	for _, app := range i.apps {
		if app.ID == blocker.action.ApplicationID {
			continue
		}
		if refusal, excluded := i.deploymentExclusion(app); excluded {
			s.reportSentryPlan(ctx, app, head, sentryPlan{reason: sentryDeploymentReason(refusal)}, refusal, false)
			continue
		}
		plan, err := s.planSentryDeclaration(ctx, app, head, i.facts, nil)
		if txsender.PassInvalid(err) || ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		s.reportSentryPlan(ctx, app, head, plan, err, true)
		if plan.call != nil {
			s.reportSentryBlocker(app, head, sentrySiblingNonceHeld, blocker, &plan.epoch)
		}
	}
	return nil
}

func (s *delivery) reportBlockedSentryApplications(
	ctx context.Context, head txsender.BlockRef, i *sentryInventory, blocker *sentryBlocker,
) {
	for _, app := range i.apps {
		var currentEpoch *uint64
		if seal, ok := i.seals[sentrySnapshotKey{dave: app.IConsensusAddress, head: head}]; ok {
			s.sentryEpochAdvanced(ctx, app, head, sentryPlan{epoch: seal.EpochNumber, root: seal.Tournament}, s.sentry.application(app))
			currentEpoch = &seal.EpochNumber
		}
		if refusal, excluded := i.deploymentExclusion(app); excluded {
			log := s.sentryLogger(app, head).With("last_useful_block_known", false)
			s.sentry.application(app).warn(log, sentryDeploymentReason(refusal), true, "error", refusal)
		} else {
			s.reportSentryBlocker(app, head, sentrySignerNotIdle, blocker, currentEpoch)
		}
	}
}

func (s *delivery) reportSentryBlocker(
	app *model.Application, head txsender.BlockRef, reason sentryReason, blocker *sentryBlocker, currentEpoch *uint64,
) {
	notice := s.sentry.application(app)
	previous := notice.lastEligible
	if previous == nil {
		return
	}
	log := s.sentryLogger(app, head).With("last_eligible_block", previous.head.Number, "last_eligible_block_hash", previous.head.Hash)
	var window sentryWindow
	if currentEpoch != nil && *currentEpoch == previous.epoch {
		log = log.With("epoch", previous.epoch, "slot", previous.slot.String())
		window = previous.window
	} else {
		// Ordinary admission can skip the Dave read, for example under DIVERGED.
		log = log.With("current_epoch_known", false, "last_eligible_epoch", previous.epoch)
		log = previous.window.logger(log, "last_eligible_")
	}
	notice.warn(window.logger(log, ""), reason, false,
		"holding_application", blocker.action.Application, "holding_application_id", blocker.action.ApplicationID,
		"holding_action", actionName(blocker.action.Kind), "holding_epoch", blocker.action.Epoch,
		"cause", blocker.reason, "nonce", blocker.nonce, "error", blocker.err)
}
