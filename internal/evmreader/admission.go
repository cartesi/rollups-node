// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/cartesi/rollups-node/internal/appstatus"
	"github.com/cartesi/rollups-node/internal/errutil"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/ethutil"
)

// The node does not support an application whose InputBox holds inputs of it
// before the first block of its input scan: no scan reads those inputs, and the
// input cursor only moves forward. Before the first scan of an application, the
// admission step reads the input count at the block before the scan start. A
// positive count refuses the application: the reader writes an ERROR line,
// records FAILED with a stable reason, and gives the application to none of its
// scanners. The reader keeps the refusal in memory with the status and reason
// that it left, and reads nothing for the application while the listed pair is
// the same. A restart, a disable, or another pair (an operator enable, or a
// status that another service writes) makes one new check.

const inputsBeforeScanStartCondition = "inputs_before_scan_start"

// admissionRefusal is the status and reason that a refusal left in the
// database.
type admissionRefusal struct {
	status model.ApplicationStatus
	reason string
}

type admission int

const (
	// admissionFailed: a read or a write failed, and the decision is not known.
	// The pass fails and the next pass checks again.
	admissionFailed admission = iota
	// admissionWaits: the view does not show the contracts of the application
	// yet. The next pass checks again; this pass does not fail.
	admissionWaits
	// admissionRefused: the application has inputs before its scan start. It is
	// local to the application; this pass does not fail.
	admissionRefused
	// admissionAdmitted gives the application to the scanners of this pass.
	admissionAdmitted
)

// admitApplications returns the applications that the scanners of this pass
// read, and false when a check failed. An application whose scan started is
// admitted with no chain read. A failed check takes only that application out
// of the pass.
func (r *Service) admitApplications(
	ctx context.Context,
	apps []appContracts,
	block uint64,
) ([]appContracts, bool) {
	r.forgetUnlistedRefusals(apps)
	success := true
	admitted := make([]appContracts, 0, len(apps))
	for _, app := range apps {
		if ctx.Err() != nil {
			return nil, false
		}
		if inputScanStarted(app.application) {
			admitted = append(admitted, app)
			continue
		}
		if r.refusalStands(app.application) {
			continue
		}
		delete(r.refusals, app.application.ID)
		switch r.admitApplication(ctx, app, block) {
		case admissionAdmitted:
			admitted = append(admitted, app)
		case admissionFailed:
			success = false
		case admissionWaits, admissionRefused:
		}
	}
	return admitted, success
}

// inputScanStarted reports whether the reader stored the first cursor of the
// scan of the application: the input cursor for Authority and Quorum, and the
// sealed epoch cursor for PRT, which the reader stores with epoch 0.
func inputScanStarted(app *model.Application) bool {
	if app.IsDaveConsensus() {
		return app.LastEpochCheckBlock != 0
	}
	return app.LastInputCheckBlock != 0
}

// refusalStands reports whether the listed application still has the status
// and reason that its refusal left. Any other pair makes the reader check it
// again: the operator enabled it, or another service wrote a status.
func (r *Service) refusalStands(app *model.Application) bool {
	refusal, ok := r.refusals[app.ID]
	return ok && refusal == admissionRefusal{status: app.Status, reason: reasonText(app.Reason)}
}

// forgetUnlistedRefusals ends the refusal of each application that left the
// enabled list. Its next enable makes a new check.
func (r *Service) forgetUnlistedRefusals(apps []appContracts) {
	if len(r.refusals) == 0 {
		return
	}
	listed := make(map[int64]bool, len(apps))
	for _, app := range apps {
		listed[app.application.ID] = true
	}
	for id := range r.refusals {
		if !listed[id] {
			delete(r.refusals, id)
		}
	}
}

func (r *Service) admitApplication(ctx context.Context, app appContracts, block uint64) admission {
	application := app.application
	contracts := ethutil.InputScanContracts{
		InputBox:           app.inputSource,
		InputBoxAddress:    application.IInputBoxAddress,
		InputBoxBlock:      application.IInputBoxBlock,
		Application:        app.applicationContract,
		ApplicationAddress: application.IApplicationAddress,
	}
	if application.IsDaveConsensus() {
		contracts.DaveConsensus = app.daveConsensus
		contracts.DaveConsensusAddress = application.IConsensusAddress
	}
	start, err := ethutil.ReadInputScanStart(ctx, block, contracts)
	if errors.Is(err, errContractNotDeployedAtBlock) {
		r.Logger.Debug("Skipping application before its deployment is visible",
			"application", application.Name, "observation_block", block, "error", err)
		return admissionWaits
	}
	if err != nil {
		r.reportAdmissionError(ctx, application, block,
			"Cannot check the inputs before the scan start block; the next pass tries again", err)
		return admissionFailed
	}
	if start.InputsBefore > 0 {
		return r.refuseApplication(ctx, application, start, block)
	}
	if application.IsDaveConsensus() {
		// The sealed epoch scan stores epoch 0 from this start.
		return admissionAdmitted
	}
	if err := r.initializeNewApplicationInputSync(ctx, application, start, block); err != nil {
		r.reportAdmissionError(ctx, application, block, "Cannot start the input scan; the next pass tries again", err)
		return admissionFailed
	}
	return admissionAdmitted
}

// refuseApplication records the refusal. If the status write fails, the reader
// keeps no refusal and the next pass checks again.
func (r *Service) refuseApplication(
	ctx context.Context,
	app *model.Application,
	start ethutil.InputScanStart,
	block uint64,
) admission {
	msg := "Application refused: " + ethutil.InputsBeforeScanStartCause
	fields := []any{
		"condition", inputsBeforeScanStartCondition,
		"application", app.Name,
		"address", app.IApplicationAddress,
		"consensus_type", app.ConsensusType,
		"inputbox_address", start.InputBox,
		"inputbox_block", start.InputBoxBlock,
		"application_deployment_block", start.ApplicationBlock,
	}
	if app.IsDaveConsensus() {
		msg += "; the node does not compute, join or defend the tournaments of this application"
		fields = append(fields,
			"consensus_address", app.IConsensusAddress,
			"consensus_deployment_block", start.DaveConsensusBlock,
			"epoch_index", 0,
		)
	}
	fields = append(fields,
		"scan_start_block", start.Block(),
		"inputs_before_scan_start", start.InputsBefore,
		"observation_block", block,
		"action", disableAction(app),
	)
	r.Logger.Error(msg, fields...)
	if err := appstatus.SetFailed(ctx, r.Logger, r.repository, app, inputsBeforeScanStartReason(app, start)); err != nil {
		return admissionFailed
	}
	if r.refusals == nil {
		r.refusals = make(map[int64]admissionRefusal)
	}
	// SetFailed keeps a terminal status. The refusal then records that status.
	r.refusals[app.ID] = admissionRefusal{status: app.Status, reason: reasonText(app.Reason)}
	return admissionRefused
}

// inputsBeforeScanStartReason is the stored reason of a refusal. It holds no
// value that changes between two checks of the same chain, so a new check
// stores the same reason.
func inputsBeforeScanStartReason(app *model.Application, start ethutil.InputScanStart) string {
	tournaments := ""
	if app.IsDaveConsensus() {
		tournaments = " The node does not join or defend its tournaments."
	}
	return fmt.Sprintf("%s. The node stores no input or epoch of this application and computes and settles "+
		"nothing for it.%s %s.", start.Refusal(), tournaments, disableAction(app))
}

func disableAction(app *model.Application) string {
	return fmt.Sprintf("Disable it with `cartesi-rollups-cli app status %s disabled`; "+
		"enabling it again gives the same result", app.IApplicationAddress.Hex())
}

func reasonText(reason *string) string {
	if reason == nil {
		return ""
	}
	return *reason
}

func (r *Service) reportAdmissionError(ctx context.Context, app *model.Application, block uint64, msg string, err error) {
	level := slog.LevelError
	if errors.Is(ctx.Err(), context.Canceled) && errutil.IsOnlyCancellation(err) {
		level = slog.LevelDebug
	}
	r.Logger.Log(ctx, level, msg,
		"application", app.Name,
		"address", app.IApplicationAddress,
		"inputbox_address", app.IInputBoxAddress,
		"observation_block", block,
		"error", err,
	)
}
