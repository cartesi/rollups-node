// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
)

func deploymentIdentity(app *model.Application) repository.DeploymentIdentity {
	return repository.NewDeploymentIdentity(app)
}

func (s *Service) deploymentNotice(ctx context.Context, app *model.Application,
	previous deploymentSnapshot, next *deploymentSnapshot, cause error,
) {
	changed := previous.State != next.State || previous.Cause != next.Cause
	if !changed && !warningDue(previous.LastNotice) {
		return
	}
	next.LastNotice = time.Now()
	fields := append([]any{stageApplicationField, app.Name, stageAddressField, app.IApplicationAddress}, deploymentLogFields(*next)...)
	switch next.State {
	case deploymentNone:
		if ctx.Err() == nil {
			level := slog.LevelWarn
			if next.Cause == deploymentCauseIdentityInvalid {
				level = slog.LevelError
			}
			s.Logger.Log(ctx, level, "PRT deployment verification waits for evidence", append(fields, "error", cause)...)
		}
	case deploymentMismatch:
		s.Logger.Error("PRT deployment is incompatible", fields...)
	case deploymentCompatible:
		if changed || next.Measured.Version != previous.Measured.Version {
			s.Logger.Info("Verified PRT deployment", fields...)
		}
	}
}

func incompatibleDeploymentRemedy(cause deploymentCause) string {
	if cause == deploymentCauseUnsupportedTable {
		return "This node binary does not support the tournament table. A configuration or emulator change does not remove the stop"
	}
	if cause == deploymentCauseRootLog2StepMismatch {
		return "Disable, remove, and register the application again with the CLI. Removal deletes the stored application data"
	}
	return "Run a compatible node and emulator to continue protection and recover bonds"
}

func deploymentLogFields(snapshot deploymentSnapshot) []any {
	evidence, measured := snapshot.Evidence, snapshot.Measured
	fields := []any{"block", evidence.Head.Number, "block_hash", evidence.Head.Hash,
		"reason", snapshot.Cause, "factory", evidence.Factory, "state_transition", evidence.Transition}
	if evidence.MarchID != 0 || evidence.Cause == deploymentCauseMarchID {
		fields = append(fields, "contract_marchid", evidence.MarchID, "expected_marchid", model.CartesiMachineMarchID)
	}
	if evidence.Pristine != (common.Hash{}) || evidence.Cause == deploymentCausePristine {
		fields = append(fields, "contract_pristine_hash", evidence.Pristine, "expected_pristine_hash", model.UarchPristineStateHash())
	}
	if measured.Validate() == nil {
		fields = append(fields, "advancer_marchid", measured.MarchID, "advancer_pristine_hash", measured.PristineHash,
			"emulator_version", measured.Version.String())
	} else {
		fields = append(fields, "advancer_identity_available", false)
	}
	if evidence.Count != 0 || evidence.Cause == deploymentCauseUnsupportedTable {
		fields = append(fields, "contract_level_count", evidence.Count, "supported_level_count", model.TournamentLevelCount)
	}
	if len(evidence.Rows) != 0 && snapshot.State == deploymentMismatch {
		fields = append(fields, "contract_geometry", evidence.Rows, "geometry_rows_read", len(evidence.Rows),
			"registered_root_log2step", snapshot.RegisteredRootLog2Step, "factory_root_log2step", evidence.Rows[0].Log2Step,
			"minimum_root_log2step", model.MinPRTRootLog2Step, "maximum_root_log2step", model.MaxPRTRootLog2Step)
	}
	if evidence.Malformed != nil {
		fields = append(fields, "malformed_call", *evidence.Malformed)
	}
	if snapshot.State == deploymentMismatch {
		fields = append(fields, "operator_action", incompatibleDeploymentRemedy(snapshot.Cause))
	}
	return fields
}

func (snapshot deploymentSnapshot) actionRefusal() error {
	return deploymentRefusal(snapshot.State, snapshot.Cause)
}

func deploymentRefusal(state deploymentState, cause deploymentCause) error {
	switch {
	case state == deploymentMismatch:
		return &model.DeploymentRefusal{Conclusive: true, Cause: string(cause)}
	case !deploymentAllowsVerdict(state):
		return &model.DeploymentRefusal{Cause: fmt.Sprintf("PRT deployment verification awaits evidence (%s)", cause)}
	default:
		return nil
	}
}
