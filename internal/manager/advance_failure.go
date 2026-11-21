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
	prtAdvanceLimitEffect  = "While the application is FAILED, this version of the node sends no new root join, stage or accept" +
		" for any epoch. Moves, child-tournament joins with their bonds, cleanup calls and bond recovery continue for a commitment" +
		" that the node computed and checked, whoever joined it. Cleanup calls can also serve roots without that commitment."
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
