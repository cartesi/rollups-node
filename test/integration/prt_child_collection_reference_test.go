// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type referenceChildCollection struct {
	root               common.Hash
	origin, fixedCycle uint64
}

type referencePeriods struct {
	Hashes  []string `json:"hashes"`
	Offsets []uint64 `json:"mcycle_hash_offsets"`
	Reason  string   `json:"break_reason"`
}

// Run the raw SDK continuously in an independent machine before restarting
// the node. InputBox makes the canonical input depend on this deployment.
// The source for the expected root is the template and the actual input, and
// the collector does not use the production cursor, lock or proof builders.
func (f *collectionFixture) referenceChildCommitment() referenceChildCollection {
	f.t.Helper()
	started := time.Now()
	repo, err := factory.NewRepositoryFromConnectionString(f.ctx, f.dsn)
	f.r.NoError(err)
	defer repo.Close()
	input, err := repo.GetInput(f.ctx, f.name, 0)
	f.r.NoError(err)
	f.r.NotNil(input)
	f.r.EqualValues(collectionEpoch, input.EpochIndex)

	// Create a local C API handle and empty it before loading the template.
	// A zero Go Machine has no handle for cm_load.
	vm, err := emulator.CreateMachine(`{"ram":{"length":4096}}`, "", "")
	f.r.NoError(err)
	defer vm.Delete()
	f.r.NoError(vm.Destroy())
	f.r.NoError(vm.Load(f.app.TemplateURI, ""))
	defer func() { f.r.NoError(vm.Destroy()) }()
	before, err := vm.GetRootHash()
	f.r.NoError(err)
	f.r.Equal(f.begin, common.Hash(before))
	cycle, err := vm.ReadReg(emulator.REG_MCYCLE)
	f.r.NoError(err)
	raw, err := vm.CollectUarchCycleRootHashes(cycle, 0, nil)
	f.r.NoError(err)
	tail := referencePeriods{}
	f.r.NoError(json.Unmarshal(raw, &tail))
	f.r.Len(tail.Offsets, 2)
	revert, err := json.Marshal(tail.Hashes)
	f.r.NoError(err)
	f.r.NoError(vm.SendCmioResponse(uint16(machine.AdvanceStateRequest), input.RawData, &before))
	origin, err := vm.ReadReg(emulator.REG_MCYCLE)
	f.r.NoError(err)

	const height = model.Log2MaxUarchCyclesPerMCycle
	total := uint64(1) << (f.child.descriptor.Height - height)
	roots := make([]common.Hash, 0, total)
	target := origin + total
	var fixedCycle uint64
	for fixedCycle == 0 {
		f.r.NoError(f.ctx.Err())
		raw, err := vm.CollectUarchCycleRootHashes(target, int32(height), revert)
		f.r.NoError(err)
		var periods referencePeriods
		f.r.NoError(json.Unmarshal(raw, &periods))
		reached, err := vm.ReadReg(emulator.REG_MCYCLE)
		f.r.NoError(err)
		f.r.Greater(reached, cycle)
		f.r.Less(reached, target, "the report fixture must finish within one child")
		f.r.NotEmpty(periods.Offsets)
		f.r.Zero(periods.Offsets[0])
		for _, offset := range periods.Offsets[1:] {
			f.r.Positive(offset)
			f.r.LessOrEqual(offset, uint64(len(periods.Hashes)))
			bytes, err := base64.StdEncoding.DecodeString(periods.Hashes[offset-1])
			f.r.NoError(err)
			f.r.Len(bytes, common.HashLength)
			roots = append(roots, common.BytesToHash(bytes))
		}
		switch periods.Reason {
		case "yielded_automatically":
			f.r.Equal(reached-origin, uint64(len(roots)))
			cycle = reached
		case "yielded_manually":
			f.r.Equal(reached-origin+1, uint64(len(roots)), "the SDK includes one idle period at the fixed point")
			fixedCycle = reached
		default:
			f.t.Fatalf("unexpected report state in the reference collector: %s", periods.Reason)
		}
	}
	end, err := vm.GetRootHash()
	f.r.NoError(err)
	f.r.Equal(f.final, common.Hash(end))
	idle := roots[len(roots)-1]
	for uint64(len(roots)) < total {
		roots = append(roots, idle)
	}
	for len(roots) > 1 {
		for i := 0; i < len(roots); i += 2 {
			roots[i/2] = crypto.Keccak256Hash(roots[i][:], roots[i+1][:])
		}
		roots = roots[:len(roots)/2]
	}
	f.t.Logf("independent continuous SDK reference %s, origin %d, fixed cycle %d, elapsed %s",
		roots[0].Hex(), origin, fixedCycle, time.Since(started))
	return referenceChildCollection{root: roots[0], origin: origin, fixedCycle: fixedCycle}
}
