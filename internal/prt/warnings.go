// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
)

func (s *Service) warnUnsupportedDispute(app *Application, epochIndex uint64, tournament common.Address) {
	if _, warned := s.disputeWarnings[tournament]; warned {
		return
	}
	s.disputeWarnings[tournament] = struct{}{}
	s.Logger.Warn("This node release sends no dispute moves; the commitment can lose by timeout",
		"application", app.Name, "epoch_index", epochIndex, "tournament", tournament)
}

func (s *Service) warnZeroStagingPeriod(app *Application) {
	if app.ClaimStagingPeriod != 0 {
		return
	}
	if _, warned := s.zeroStagingWarnings[app.ID]; warned {
		return
	}
	if s.zeroStagingWarnings == nil {
		s.zeroStagingWarnings = make(map[int64]struct{})
	}
	s.zeroStagingWarnings[app.ID] = struct{}{}
	s.Logger.Warn("The claim staging period is zero. A claim can be accepted in its staging block. "+
		"The guardian cannot rely on foreclosure after observing the stage, even if this node gave a wrong result. "+
		"A finalized observation can first report the stage after acceptance.",
		"condition", "zero_claim_staging_period", "application", app.Name, "address", app.IApplicationAddress,
		"consensus", app.ConsensusType, "claim_staging_period", app.ClaimStagingPeriod)
}
