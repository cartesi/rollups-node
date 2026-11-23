// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"fmt"
	"math/big"
	"testing"

	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestBuildBlockScanPlan_RoutesScannerTargets(t *testing.T) {
	tests := []struct {
		name                string
		apps                []appContracts
		wantIConsensusInput []int64
		wantDaveEpoch       []int64
		wantOutput          []int64
		wantPostForeclosure []int64
	}{
		{
			name:                "OK IConsensus app is executable",
			apps:                []appContracts{planApp(1, planAppConfig{})},
			wantIConsensusInput: []int64{1},
			wantOutput:          []int64{1},
		},
		{
			name: "OK DaveConsensus app is executable",
			apps: []appContracts{planApp(3, planAppConfig{
				consensus: Consensus_PRT,
			})},
			wantDaveEpoch: []int64{3},
			wantOutput:    []int64{3},
		},
		{
			name: "non-executing apps remain observable before foreclosure",
			apps: []appContracts{
				planApp(40, planAppConfig{status: ApplicationStatus_Failed}),
				planApp(41, planAppConfig{status: ApplicationStatus_Diverged}),
				planApp(42, planAppConfig{status: ApplicationStatus_Corrupted}),
				planApp(43, planAppConfig{status: ApplicationStatus_GuestException}),
				planApp(44, planAppConfig{status: ApplicationStatus_MachineHalted}),
				planApp(45, planAppConfig{status: ApplicationStatus_McycleOverflow}),
				planApp(46, planAppConfig{status: ApplicationStatus_UnexpectedYield}),
				planApp(47, planAppConfig{status: ApplicationStatus_MachineHalted}),
			},
			wantIConsensusInput: []int64{40, 41, 42, 43, 44, 45, 46, 47},
			wantOutput:          []int64{40, 41, 42, 43, 44, 45, 46, 47},
		},
		{
			name: "foreclosed IConsensus app with input cursor behind gets final input catch-up",
			apps: []appContracts{planApp(5, planAppConfig{
				forecloseBlock:      100,
				lastInputCheckBlock: 99,
			})},
			wantIConsensusInput: []int64{5},
			wantOutput:          []int64{5},
			wantPostForeclosure: []int64{5},
		},
		{
			name: "foreclosed DaveConsensus app with epoch cursor behind gets sealed-epoch catch-up",
			apps: []appContracts{planApp(7, planAppConfig{
				consensus:           Consensus_PRT,
				forecloseBlock:      100,
				lastEpochCheckBlock: 99,
			})},
			wantDaveEpoch:       []int64{7},
			wantOutput:          []int64{7},
			wantPostForeclosure: []int64{7},
		},
		{
			name: "foreclosed DaveConsensus app with open-input cursor behind gets input catch-up",
			apps: []appContracts{planApp(71, planAppConfig{
				consensus:           Consensus_PRT,
				forecloseBlock:      100,
				lastEpochCheckBlock: 100,
				lastInputCheckBlock: 99,
			})},
			wantDaveEpoch:       []int64{71},
			wantOutput:          []int64{71},
			wantPostForeclosure: []int64{71},
		},
		{
			name: "foreclosed DaveConsensus app with both cursors at foreclose block leaves the epoch scan",
			apps: []appContracts{planApp(72, planAppConfig{
				consensus:           Consensus_PRT,
				forecloseBlock:      100,
				lastEpochCheckBlock: 100,
				lastInputCheckBlock: 100,
			})},
			wantOutput:          []int64{72},
			wantPostForeclosure: []int64{72},
		},
		{
			name: "foreclosed DaveConsensus app keeps the link check while a registration mismatch is stored",
			apps: []appContracts{
				planApp(73, planAppConfig{
					consensus:           Consensus_PRT,
					forecloseBlock:      100,
					lastEpochCheckBlock: 100,
					lastInputCheckBlock: 100,
					registration:        &ApplicationVerification{Result: VerificationMismatch, Cause: new("input_box"), Block: 90},
				}),
				planApp(74, planAppConfig{
					consensus:           Consensus_PRT,
					forecloseBlock:      100,
					lastEpochCheckBlock: 100,
					lastInputCheckBlock: 100,
					registration:        &ApplicationVerification{Result: VerificationVerified, Block: 90},
				}),
			},
			wantDaveEpoch:       []int64{73},
			wantOutput:          []int64{73, 74},
			wantPostForeclosure: []int64{73, 74},
		},
		{
			name: "foreclosed diverged app still catches up pre-foreclosure work",
			apps: []appContracts{planApp(8, planAppConfig{
				status:              ApplicationStatus_Diverged,
				forecloseBlock:      100,
				lastInputCheckBlock: 99,
			})},
			wantIConsensusInput: []int64{8},
			wantOutput:          []int64{8},
			wantPostForeclosure: []int64{8},
		},
		{
			name: "foreclosed execution-terminal Dave app remains observable",
			apps: []appContracts{planApp(81, planAppConfig{
				status:              ApplicationStatus_UnexpectedYield,
				consensus:           Consensus_PRT,
				forecloseBlock:      100,
				lastEpochCheckBlock: 99,
				lastInputCheckBlock: 99,
			})},
			wantDaveEpoch:       []int64{81},
			wantOutput:          []int64{81},
			wantPostForeclosure: []int64{81},
		},
		{
			name: "foreclosed app with cursor at foreclose block only keeps post-foreclosure observation",
			apps: []appContracts{planApp(9, planAppConfig{
				forecloseBlock:      100,
				lastInputCheckBlock: 100,
			})},
			wantOutput:          []int64{9},
			wantPostForeclosure: []int64{9},
		},
		{
			name: "foreclosed OK app is routed once through the foreclosed path",
			apps: []appContracts{planApp(10, planAppConfig{
				status:              ApplicationStatus_OK,
				forecloseBlock:      100,
				lastInputCheckBlock: 99,
			})},
			wantIConsensusInput: []int64{10},
			wantOutput:          []int64{10},
			wantPostForeclosure: []int64{10},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := buildBlockScanPlan(tt.apps)

			require.ElementsMatch(t, tt.wantIConsensusInput, planTargetIDs(plan.iConsensusInputTargets))
			require.ElementsMatch(t, tt.wantDaveEpoch, planTargetIDs(plan.daveEpochTargets))
			require.ElementsMatch(t, tt.wantOutput, planTargetIDs(plan.outputTargets))
			require.ElementsMatch(t, tt.wantPostForeclosure, planTargetIDs(plan.postForeclosureTargets))
			require.NoError(t, requireNoDuplicatePlanTargets(plan))
		})
	}
}

func requireNoDuplicatePlanTargets(plan blockScanPlan) error {
	targets := [][]appContracts{
		plan.iConsensusInputTargets,
		plan.daveEpochTargets,
		plan.outputTargets,
		plan.postForeclosureTargets,
	}
	for _, apps := range targets {
		seen := map[int64]struct{}{}
		for _, app := range apps {
			if _, ok := seen[app.application.ID]; ok {
				return fmt.Errorf("duplicate target for application %d", app.application.ID)
			}
			seen[app.application.ID] = struct{}{}
		}
	}
	return nil
}

type planAppConfig struct {
	status              ApplicationStatus
	consensus           Consensus
	forecloseBlock      uint64
	lastInputCheckBlock uint64
	lastEpochCheckBlock uint64
	registration        *ApplicationVerification
}

func planApp(id int64, cfg planAppConfig) appContracts {
	status := cfg.status
	if status == "" {
		status = ApplicationStatus_OK
	}
	consensus := cfg.consensus
	if consensus == "" {
		consensus = Consensus_Authority
	}
	return appContracts{application: &Application{
		ID:                  id,
		IInputBoxAddress:    common.BigToAddress(big.NewInt(id)),
		Enabled:             true,
		Status:              status,
		ConsensusType:       consensus,
		ForecloseBlock:      cfg.forecloseBlock,
		LastInputCheckBlock: cfg.lastInputCheckBlock,
		LastEpochCheckBlock: cfg.lastEpochCheckBlock,
		Verification:        ApplicationVerifications{Registration: cfg.registration},
	}}
}

func planTargetIDs(apps []appContracts) []int64 {
	ids := make([]int64, 0, len(apps))
	for _, app := range apps {
		ids = append(ids, app.application.ID)
	}
	return ids
}
