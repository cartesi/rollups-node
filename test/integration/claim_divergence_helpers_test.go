// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"fmt"
	"regexp"
	"strconv"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

type claimDivergenceExpectation struct {
	reason     *regexp.Regexp
	verdict    string
	earlyAlert *regexp.Regexp
}

// The fixture supplies the transaction and both results. The staged proof
// comes from an earlier execution and differs from the result at this epoch.
func expectClaimDivergence(t testing.TB, name string, app common.Address, claimed, local *model.Epoch, stageReceipt *types.Receipt,
) claimDivergenceExpectation {
	t.Helper()
	for _, epoch := range []*model.Epoch{claimed, local} {
		require.NotNil(t, epoch)
		require.NotNil(t, epoch.MachineHash)
		require.NotNil(t, epoch.TxBufferDataBlock)
	}
	require.NotEqual(t, *claimed.MachineHash, *local.MachineHash, "the stale proof must differ from actual target execution")
	observedMachine, observedOutputs := claimed.MachineHash.Hex(), claimed.TxBufferDataBlock.Hex()
	localMachine, localOutputs := local.MachineHash.Hex(), local.TxBufferDataBlock.Hex()
	reason := fmt.Sprintf("epoch %d has a different on-chain result: local machine=%s outputs=%s, chain machine=%s outputs=%s",
		local.Index, localMachine, localOutputs, observedMachine, observedOutputs)
	identity := ` application=` + regexp.QuoteMeta(name) + ` address=(?i:` + regexp.QuoteMeta(app.Hex()) + `)` +
		fmt.Sprintf(` epoch_index=%d\b`, local.Index)
	stage := fmt.Sprintf(` staged_at_block=%d stage_transaction=%s\b`, stageReceipt.BlockNumber.Uint64(), stageReceipt.TxHash.Hex())
	verdict := ` service=claimer condition=epoch_claim_lost phase=staged` + identity +
		` reason=` + regexp.QuoteMeta(strconv.Quote(reason)) + stage
	alert := `A stage needs review while the input reader catches up\..*service=claimer condition=claim_stage_ahead_of_input_coverage` +
		identity + fmt.Sprintf(` covered_block=%d`, local.LastBlock) + stage +
		fmt.Sprintf(` chain_machine_hash=%s chain_outputs_root=%s local_machine_hash=%s local_declared_outputs_root=%s\b`,
			observedMachine, observedOutputs, localMachine, localOutputs)
	return claimDivergenceExpectation{
		reason:     regexp.MustCompile(`(?m)^Reason: (` + regexp.QuoteMeta(reason) + `)$`),
		verdict:    verdict,
		earlyAlert: regexp.MustCompile(alert),
	}
}

func (e claimDivergenceExpectation) requireReason(t testing.TB, status string) string {
	t.Helper()
	match := e.reason.FindStringSubmatch(status)
	require.Len(t, match, 2, "DIVERGED reason must identify the fixture's proven mismatch:\n%s", status)
	return match[1]
}

func (e claimDivergenceExpectation) expectedLogs(active bool) []ExpectedLog {
	message := "Divergent on-chain claim observed"
	if active {
		message += ". If the stage is still open, the guardian must foreclose before acceptance."
	}
	logs := []ExpectedLog{{
		Pattern: regexp.MustCompile(regexp.QuoteMeta(message) + e.verdict), Level: LevelError, Required: active,
		Reason: "the observer records the staged result that differs from this epoch's local result",
	}}
	if active {
		logs = append(logs, ExpectedLog{Pattern: e.earlyAlert, Level: LevelError,
			Reason: "the staged result can be visible before the input reader covers the stage block"})
	}
	return logs
}
