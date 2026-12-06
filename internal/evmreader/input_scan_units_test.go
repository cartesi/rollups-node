// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"math/big"
	"testing"

	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/service"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestBuildIConsensusInputScanUnits_GroupsByInputBoxAndCursor(t *testing.T) {
	reader := &Service{
		TickServiceTemplate: service.TickServiceTemplate{
			BaseTemplate: service.BaseTemplate{Logger: testLogger(t)},
		},
	}
	inputBoxA := common.HexToAddress("0x00000000000000000000000000000000000000a1")
	inputBoxB := common.HexToAddress("0x00000000000000000000000000000000000000b1")

	tests := []struct {
		name  string
		apps  []appContracts
		units map[common.Address]map[iConsensusInputScanRange][]int64
	}{
		{
			name: "same input box and cursor share one unit",
			apps: []appContracts{
				inputUnitApp(1, inputBoxA, 10),
				inputUnitApp(2, inputBoxA, 10),
			},
			units: map[common.Address]map[iConsensusInputScanRange][]int64{
				inputBoxA: {{10, 20}: {1, 2}},
			},
		},
		{
			name: "same input box and different cursor produce separate units",
			apps: []appContracts{
				inputUnitApp(1, inputBoxA, 10),
				inputUnitApp(2, inputBoxA, 11),
			},
			units: map[common.Address]map[iConsensusInputScanRange][]int64{
				inputBoxA: {{10, 20}: {1}, {11, 20}: {2}},
			},
		},
		{
			name: "different input boxes produce separate units",
			apps: []appContracts{
				inputUnitApp(1, inputBoxA, 10),
				inputUnitApp(2, inputBoxB, 10),
			},
			units: map[common.Address]map[iConsensusInputScanRange][]int64{
				inputBoxA: {{10, 20}: {1}},
				inputBoxB: {{10, 20}: {2}},
			},
		},
		{
			name: "foreclosed app scans only through the foreclose block",
			apps: []appContracts{
				inputUnitAppWithForeclose(1, inputBoxA, 10, 15),
			},
			units: map[common.Address]map[iConsensusInputScanRange][]int64{
				inputBoxA: {{10, 15}: {1}},
			},
		},
		{
			name: "foreclosed app already checked through foreclosure is excluded",
			apps: []appContracts{
				inputUnitAppWithForeclose(1, inputBoxA, 15, 15),
			},
			units: map[common.Address]map[iConsensusInputScanRange][]int64{},
		},
		{
			name: "same input box and cursor split when foreclosure changes end block",
			apps: []appContracts{
				inputUnitApp(1, inputBoxA, 10),
				inputUnitAppWithForeclose(2, inputBoxA, 10, 15),
			},
			units: map[common.Address]map[iConsensusInputScanRange][]int64{
				inputBoxA: {{10, 20}: {1}, {10, 15}: {2}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			units := reader.buildIConsensusInputScanUnits(tt.apps, 20)
			require.Equal(t, tt.units, inputScanUnitIDs(units))
		})
	}
}

func inputUnitApp(id int64, inputBox common.Address, cursor uint64) appContracts {
	return inputUnitAppWithForeclose(id, inputBox, cursor, 0)
}

func inputUnitAppWithForeclose(
	id int64,
	inputBox common.Address,
	cursor uint64,
	forecloseBlock uint64,
) appContracts {
	return appContracts{application: &Application{
		ID:                  id,
		Name:                "app",
		IApplicationAddress: common.BigToAddress(big.NewInt(id)),
		IInputBoxAddress:    inputBox,
		IInputBoxBlock:      1,
		Enabled:             true,
		Status:              ApplicationStatus_OK,
		LastInputCheckBlock: cursor,
		ForecloseBlock:      forecloseBlock,
	}}
}

func inputScanUnitIDs(units []iConsensusInputScanUnit) map[common.Address]map[iConsensusInputScanRange][]int64 {
	result := map[common.Address]map[iConsensusInputScanRange][]int64{}
	for _, unit := range units {
		byCursor := result[unit.inputBoxAddress]
		if byCursor == nil {
			byCursor = map[iConsensusInputScanRange][]int64{}
			result[unit.inputBoxAddress] = byCursor
		}
		byCursor[iConsensusInputScanRange{
			lastInputCheckBlock: unit.lastInputCheckBlock,
			endBlock:            unit.endBlock,
		}] = planTargetIDs(unit.apps)
	}
	return result
}
