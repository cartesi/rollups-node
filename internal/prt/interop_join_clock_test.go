// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"math"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestInteropJoinedRootReportsClockAndDelayBudget(t *testing.T) {
	for _, test := range []struct {
		name      string
		allowance uint64
		response  uint64
		delay     uint64
		used      uint64
		remaining uint64
		excess    uint64
		adjust    func(*deploymentSnapshot)
		wantError bool
	}{
		{name: "interop profile E", allowance: 700, response: 25, excess: 5},
		{name: "delay budget remains", allowance: 725, response: 25, delay: 25, used: 5, remaining: 20},
		{name: "delay budget exhausted", allowance: 705, response: 25, delay: 5, used: 5},
		{name: "delay budget exceeded", allowance: 702, response: 25, delay: 2, used: 2, excess: 3},
		{name: "profile missing", allowance: 700, response: 25, wantError: true,
			adjust: func(d *deploymentSnapshot) { d.Evidence.Rows = nil }},
		{name: "profile not verified", allowance: 700, response: 25, wantError: true,
			adjust: func(d *deploymentSnapshot) { d.Admission = nil }},
		{name: "profile disagrees with root", allowance: 700, response: 25, wantError: true,
			adjust: func(d *deploymentSnapshot) { d.Evidence.Rows[RootLevel].MaxAllowance++ }},
		{name: "profile budgets are asymmetric", allowance: 700, response: 25, wantError: true,
			adjust: func(d *deploymentSnapshot) { d.Evidence.Rows[1].CommitmentBudget++ }},
		{name: "reserves exceed allowance", allowance: 699, response: 25, wantError: true},
		{name: "reserves overflow uint64", allowance: 700, response: math.MaxUint64/4 + 1, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newLateRootJoinFixture(t)
			f.epoch.Index = 6
			f.epoch.LastBlock = 4271
			join := repository.EpochEvent{Block: 4276}

			// The release's two-level profile reserves one child computation (600
			// blocks) and four response budgets (25 blocks each in profile E).
			evidence := compatibleDeploymentEvidence(lateJoinBlock(4280))
			evidence.Consensus = f.app.IConsensusAddress
			for level := range evidence.Rows {
				row := &evidence.Rows[level]
				row.MaxAllowance, row.CommitmentBudget, row.ResponseBudget = test.allowance, 600, test.response
			}
			deployment := deploymentSnapshot{State: deploymentCompatible, Evidence: evidence, Admission: fixtureAdmission(f.app)}
			profile := evidence.Rows[RootLevel]
			if test.adjust != nil {
				test.adjust(&deployment)
			}
			f.repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.TournamentAddress.Hex()).
				Return(&model.Tournament{
					ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: *f.epoch.TournamentAddress,
					StartInstant: f.epoch.LastBlock, Allowance: profile.MaxAllowance,
					MaxLevel: profile.Levels, Log2Step: profile.Log2Step, Height: profile.Height,
				}, nil).Once()
			f.service.logRootJoinClock(t.Context(), f.app, f.epoch, join, deployment)

			records := prtIORRecords(t, &f.logs, rootJoinClockCondition)
			require.Len(t, records, 1)
			require.NotContains(t, records[0], "clock_rest")
			require.Subset(t, records[0], map[string]any{
				"clock_use": float64(5), commitmentClockRemainingField: float64(test.allowance - 5),
				"join_close_block": float64(f.epoch.LastBlock + test.allowance),
			})
			if test.wantError {
				require.NotEmpty(t, records[0][delayBudgetErrorField])
				for _, key := range []string{delayBudgetField, delayBudgetUsedField,
					delayBudgetRemainingField, delayBudgetExcessField} {
					require.NotContains(t, records[0], key)
				}
				return
			}
			require.NotContains(t, records[0], delayBudgetErrorField)
			require.Subset(t, records[0], map[string]any{
				delayBudgetField: float64(test.delay), delayBudgetUsedField: float64(test.used),
				delayBudgetRemainingField: float64(test.remaining), delayBudgetExcessField: float64(test.excess),
			})
		})
	}
}
