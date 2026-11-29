// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/machine"
)

const (
	keepApplicationEnabled = "Keep the application enabled."
	prtAdvanceLimitEffect  = "While the application is FAILED, the node does not join, stage or accept any epoch of the application." +
		" The PRT service reports join-close blocks for open roots when it knows their clocks."
)

// AdvanceLimitFailureReason gives recovery instructions only for a local
// limit reached by the executing instance. The active limit comes from the
// error because the stored parameters can change while that instance runs.
func AdvanceLimitFailureReason(app *model.Application, err error) string {
	var deadline *machine.AdvanceDeadlineError
	var cycles *machine.AdvanceCycleLimitError
	var reason string
	switch {
	case errors.As(err, &deadline):
		reason = deadline.Error()
	case errors.As(err, &cycles):
		reason = fmt.Sprintf("advance cycle limit exceeded (advance_max_cycles=%d)", cycles.Limit)
	default:
		return ""
	}

	if app.IsDaveConsensus() {
		reason += ". " + prtAdvanceLimitEffect
	} else {
		reason += ". While the application is FAILED, the node does not submit claims for it."
	}
	return reason + " " + keepApplicationEnabled + " Review the execution limits with the developer." +
		" If the application behaves incorrectly, do not clear FAILED. Ask the guardian to foreclose before a false result is accepted."
}
