// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import "github.com/cartesi/rollups-node/internal/model"

type blockScanPlan struct {
	iConsensusInputTargets []appContracts
	daveEpochTargets       []appContracts
	outputTargets          []appContracts
	postForeclosureTargets []appContracts
}

func buildBlockScanPlan(apps []appContracts) blockScanPlan {
	var plan blockScanPlan
	for _, app := range apps {
		application := app.application
		if application == nil || !application.NeedsL1Observation() {
			continue
		}

		if application.IsForeclosed() {
			plan.outputTargets = append(plan.outputTargets, app)
			plan.postForeclosureTargets = append(plan.postForeclosureTargets, app)

			if application.IsDaveConsensus() {
				// After both cursors reach the foreclose block, a stored
				// registration mismatch keeps the link check: the delete of
				// that record can fail in the pass that moves the cursors.
				if !daveScansCoverForecloseBlock(application) || registrationMismatchRecorded(application) {
					plan.daveEpochTargets = append(plan.daveEpochTargets, app)
				}
				continue
			}

			if application.LastInputCheckBlock < application.ForecloseBlock {
				plan.iConsensusInputTargets = append(plan.iConsensusInputTargets, app)
			}
			continue
		}

		// Execution health controls machine work, not L1 observation. Keep
		// indexing inputs/epochs and output executions while an external
		// watchdog observes the durable failure and eventually forecloses.
		// The one exception is an application that the admission step
		// refused: it does not reach this plan.
		plan.outputTargets = append(plan.outputTargets, app)
		if application.IsDaveConsensus() {
			plan.daveEpochTargets = append(plan.daveEpochTargets, app)
		} else {
			plan.iConsensusInputTargets = append(plan.iConsensusInputTargets, app)
		}
	}
	return plan
}

// daveScansCoverForecloseBlock reports whether the sealed-epoch and input
// cursors of a foreclosed application reached its foreclose block.
func daveScansCoverForecloseBlock(application *model.Application) bool {
	return application.IsForeclosed() &&
		application.LastEpochCheckBlock >= application.ForecloseBlock &&
		application.LastInputCheckBlock >= application.ForecloseBlock
}
