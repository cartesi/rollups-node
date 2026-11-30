// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"log/slog"
	"math/big"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
)

type sentryDiagnostics struct {
	apps map[repository.DeploymentIdentity]*sentryApplicationNotice
}

type sentryApplicationNotice struct {
	epoch          uint64
	hasEpoch       bool
	failedWarnedAt time.Time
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

func (s *delivery) reportSentryPlan(
	ctx context.Context, app *model.Application, head txsender.BlockRef, plan sentryPlan, err error,
) {
	if ctx.Err() != nil {
		return
	}
	notice := s.sentry.application(app)
	log := s.sentryLogger(app, head)
	if plan.root != (common.Address{}) {
		log = log.With("epoch", plan.epoch, "tournament", plan.root)
	}
	if plan.root != (common.Address{}) && (!notice.hasEpoch || plan.epoch != notice.epoch) {
		notice.epoch, notice.hasEpoch = plan.epoch, true
		notice.clearWaits()
	}
	if plan.call != nil {
		notice.clearWaits()
		return
	}
	log = plan.window.logger(log, "")
	if plan.reason == sentryApplicationFailed {
		notice.warnFailed(log, err)
		return
	}
	if plan.closed {
		notice.clearWaits()
	}
}

func (n *sentryApplicationNotice) clearWaits() {
	n.failedWarnedAt = time.Time{}
}

func (n *sentryApplicationNotice) warnFailed(log *slog.Logger, err error) {
	if !warningDue(n.failedWarnedAt) {
		return
	}
	n.failedWarnedAt = time.Now()
	log.Warn("PRT sentry declaration waits", "condition", "prt_sentry_wait", "reason", sentryApplicationFailed, "error", err)
}
