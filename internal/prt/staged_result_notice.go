// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"log/slog"
	"math/big"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
)

const (
	stageApplicationField = "application"
	stageAddressField     = "address"
	stageEpochIndexField  = "epoch_index"
)

type stagedResultKey struct {
	applicationID int64
	epochIndex    uint64
}

type stagedResultIdentity struct {
	tournament common.Address
	block      uint64
}

// The observer owns both reports and their closing marker for each epoch.
type stagedResultNotice struct {
	identity      stagedResultIdentity
	reportedAt    time.Time
	earlyEligible *uint64
	finalized     bool
	comparison    failedStageComparison // The last generic report. Zero indicates an IOR report or no report.
	sentriesAgree bool
	closedAt      txsender.BlockRef
}

// Both stage reports use the same nominal clock and the same pinned
// observation of eligibility before the end of the staging period.
func (s *Service) stageAcceptanceFields(app *model.Application, notice *stagedResultNotice,
	view daveConsensusSnapshot, observed txsender.BlockRef, foreclosureUnconfirmed bool,
) []any {
	deadline := new(big.Int).Add(new(big.Int).SetUint64(notice.identity.block), new(big.Int).SetUint64(app.ClaimStagingPeriod))
	earlyEligible := notice.earlyEligible
	if earlyEligible == nil && view.accept.DoAllSentriesAgreeWithStagedTournamentResult &&
		new(big.Int).SetUint64(observed.Number).Cmp(deadline) < 0 {
		earlyEligible = new(observed.Number)
		if !s.defaultBlock.Provisional() {
			notice.earlyEligible = earlyEligible
		}
	}
	attrs := []any{"staged_at_block", notice.identity.block, "staging_period", app.ClaimStagingPeriod,
		"acceptance_from_contract_block", deadline.String(), "sentries_agree", view.accept.DoAllSentriesAgreeWithStagedTournamentResult,
		"staging_period_over", view.accept.IsClaimStagingPeriodOver, "foreclose_block", app.ForecloseBlock,
		"observation_source", "consensus_snapshot", "observation_policy", s.defaultBlock,
		"observation_block", observed.Number, "observation_hash", observed.Hash}
	if earlyEligible != nil {
		attrs = append(attrs, "acceptance_observed_eligible_block", *earlyEligible)
	}
	if foreclosureUnconfirmed {
		attrs = append(attrs, "foreclosure_unconfirmed", true)
	}
	return attrs
}

func (s *Service) rememberStageClosure(key stagedResultKey, facts txsender.BlockRef) {
	if s.stagedResults == nil {
		s.stagedResults = make(map[stagedResultKey]stagedResultNotice)
	}
	s.stagedResults[key] = stagedResultNotice{closedAt: facts}
}

type stageEnd string

const (
	stageEndAccepted   stageEnd = "accepted"
	stageEndForeclosed stageEnd = "foreclosed"
)

func (s *Service) logStageEnd(app *model.Application, epochIndex uint64, condition string,
	outcome stageEnd, level slog.Level, evidence ...any,
) {
	message := "An accepted epoch finalized the inputs of this withheld epoch. Their refunds are unavailable."
	if outcome == stageEndForeclosed {
		message = "Foreclosure ended the staging window for the withheld result. Refunds remain available for unfinalized inputs."
	}
	attrs := []any{"condition", condition, stageApplicationField, app.Name, stageAddressField, app.IApplicationAddress,
		stageEpochIndexField, epochIndex, "observation_policy", s.defaultBlock}
	s.Logger.Log(context.Background(), level, message, append(attrs, evidence...)...)
}
