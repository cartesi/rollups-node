// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/iconsensus"
)

// claimSubmittedEventMatchesEpoch checks only app and lastBlock.
//
// The scan preserves the result of each vote for comparison.
func claimSubmittedEventMatchesEpoch(application *model.Application, epoch *model.Epoch, event *iconsensus.IConsensusClaimSubmitted) bool {
	if application == nil || epoch == nil || event == nil {
		return false
	}
	return application.IApplicationAddress == event.AppContract &&
		epoch.LastBlock == event.LastProcessedBlockNumber.Uint64()
}

// claimStagedEventMatchesEpoch checks only app and lastBlock.
//
// The scan preserves the staged result for comparison.
func claimStagedEventMatchesEpoch(application *model.Application, epoch *model.Epoch, event *iconsensus.IConsensusClaimStaged) bool {
	if application == nil || epoch == nil || event == nil {
		return false
	}
	return application.IApplicationAddress == event.AppContract &&
		epoch.LastBlock == event.LastProcessedBlockNumber.Uint64()
}
