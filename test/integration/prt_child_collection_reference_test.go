// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"encoding/base64"
	"encoding/json"
	"math/big"
	"os"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/iinputbox"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type referenceChildCollection struct {
	root               common.Hash
	origin, fixedCycle uint64
	periods            []common.Hash
	joinSiblings       []common.Hash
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
	inputBytes := f.referenceInputBytes()
	repo, err := factory.NewRepositoryFromConnectionString(f.ctx, f.dsn)
	f.r.NoError(err)
	defer repo.Close()
	input, err := repo.GetInput(f.ctx, f.name, 0)
	f.r.NoError(err)
	f.r.NotNil(input)
	f.r.EqualValues(collectionEpoch, input.EpochIndex)
	f.r.Equal(inputBytes, input.RawData, "the node ingests the complete contract input")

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
	cycle, revert := f.referenceRevertTail(vm)
	f.r.NoError(vm.SendCmioResponse(uint16(machine.AdvanceStateRequest), inputBytes, &before))
	origin, err := vm.ReadReg(emulator.REG_MCYCLE)
	f.r.NoError(err)

	const height = model.Log2MaxUarchCyclesPerMCycle
	total := uint64(1) << (f.child.descriptor.Height - height)
	roots := make([]common.Hash, 0, total)
	target := origin + total
	var fixedCycle uint64
	var joinSiblings []common.Hash
	for uint64(len(roots)) < total && fixedCycle == 0 {
		f.r.NoError(f.ctx.Err())
		to, bundleHeight := target, int32(height)
		if f.activeChild {
			// Keep the final period unbundled to form an independent join proof.
			if cycle == target-1 {
				bundleHeight = 0
			} else {
				to = min(target-1, origin+uint64(len(roots))+1024)
			}
		}
		raw, err := vm.CollectUarchCycleRootHashes(to, bundleHeight, revert)
		f.r.NoError(err)
		var periods referencePeriods
		f.r.NoError(json.Unmarshal(raw, &periods))
		reached, err := vm.ReadReg(emulator.REG_MCYCLE)
		f.r.NoError(err)
		f.r.Greater(reached, cycle)
		if f.activeChild {
			f.r.LessOrEqual(reached, target)
		} else {
			f.r.Less(reached, target, "the report fixture must finish within one child")
		}
		f.r.NotEmpty(periods.Offsets)
		f.r.Zero(periods.Offsets[0])
		if f.activeChild && cycle == target-1 {
			f.r.Len(periods.Offsets, 2)
			root, siblings := f.referenceLastPeriod(periods.Hashes[:periods.Offsets[1]])
			roots = append(roots, root)
			joinSiblings = siblings
		} else {
			for _, offset := range periods.Offsets[1:] {
				f.r.Positive(offset)
				f.r.LessOrEqual(offset, uint64(len(periods.Hashes)))
				bytes, err := base64.StdEncoding.DecodeString(periods.Hashes[offset-1])
				f.r.NoError(err)
				f.r.Len(bytes, common.HashLength)
				roots = append(roots, common.BytesToHash(bytes))
			}
		}
		switch periods.Reason {
		case "reached_target_mcycle":
			f.r.True(f.activeChild, "the short fixture must reach its fixed state before the target")
			f.r.Equal(to, reached)
			f.r.Equal(reached-origin, uint64(len(roots)))
			cycle = reached
		case automaticYieldRPCBreak:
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
	if f.activeChild {
		f.r.Zero(fixedCycle, "the dense child must remain active through its final period")
	}
	idle := roots[len(roots)-1]
	for uint64(len(roots)) < total {
		roots = append(roots, idle)
	}
	periodRoots := append([]common.Hash(nil), roots...)
	for len(roots) > 1 {
		if f.activeChild {
			joinSiblings = append(joinSiblings, roots[len(roots)-2])
		}
		for i := 0; i < len(roots); i += 2 {
			roots[i/2] = crypto.Keccak256Hash(roots[i][:], roots[i+1][:])
		}
		roots = roots[:len(roots)/2]
	}
	f.t.Logf("independent continuous SDK reference %s, origin %d, fixed cycle %d, elapsed %s",
		roots[0].Hex(), origin, fixedCycle, time.Since(started))
	return referenceChildCollection{
		root: roots[0], origin: origin, fixedCycle: fixedCycle, periods: periodRoots, joinSiblings: joinSiblings,
	}
}

func (f *collectionFixture) referenceRevertTail(vm *emulator.Machine) (uint64, emulator.RevertUarchTail) {
	f.t.Helper()
	cycle, err := vm.ReadReg(emulator.REG_MCYCLE)
	f.r.NoError(err)
	raw, err := vm.CollectUarchCycleRootHashes(cycle, 0, nil)
	f.r.NoError(err)
	var tail referencePeriods
	f.r.NoError(json.Unmarshal(raw, &tail))
	f.r.Len(tail.Offsets, 2)
	revert, err := json.Marshal(tail.Hashes)
	f.r.NoError(err)
	return cycle, revert
}

func (f *collectionFixture) referenceInputBytes() []byte {
	f.t.Helper()
	boxAddr := os.Getenv("CARTESI_CONTRACTS_INPUT_BOX_ADDRESS")
	f.r.True(common.IsHexAddress(boxAddr), "test devnet InputBox address")
	box, err := iinputbox.NewIInputBox(common.HexToAddress(boxAddr), f.client)
	f.r.NoError(err)
	events, err := box.FilterInputAdded(&bind.FilterOpts{Context: f.ctx},
		[]common.Address{f.app.IApplicationAddress}, []*big.Int{new(big.Int)})
	f.r.NoError(err)
	defer events.Close()
	f.r.True(events.Next(), "the release contract must contain input zero")
	inputBytes := append([]byte(nil), events.Event.Input...)
	f.r.False(events.Next(), "the application has only one input at index zero")
	f.r.NoError(events.Error())
	return inputBytes
}

// The raw SDK trace ends in the halted uarch root and the reset root. The
// halted root fills the rest of the period before the final reset leaf.
func (f *collectionFixture) referenceLastPeriod(raw []string) (common.Hash, []common.Hash) {
	f.t.Helper()
	const width = 1 << model.Log2MaxUarchCyclesPerMCycle
	f.r.Greater(len(raw), 2, "the last dense period must execute before halting")
	f.r.LessOrEqual(len(raw), width)
	level := make([]common.Hash, width)
	for index := range len(raw) - 2 {
		decoded, err := base64.StdEncoding.DecodeString(raw[index])
		f.r.NoError(err)
		f.r.Len(decoded, common.HashLength)
		level[index] = common.BytesToHash(decoded)
	}
	padding, err := base64.StdEncoding.DecodeString(raw[len(raw)-2])
	f.r.NoError(err)
	f.r.Len(padding, common.HashLength)
	for index := len(raw) - 2; index < width-1; index++ {
		level[index] = common.BytesToHash(padding)
	}
	last, err := base64.StdEncoding.DecodeString(raw[len(raw)-1])
	f.r.NoError(err)
	f.r.Len(last, common.HashLength)
	level[width-1] = common.BytesToHash(last)
	f.r.Equal(f.final, level[width-1])
	f.r.NotEqual(level[0], level[width-2])
	var siblings []common.Hash
	for len(level) > 1 {
		siblings = append(siblings, level[len(level)-2])
		for index := range len(level) / 2 {
			level[index] = crypto.Keccak256Hash(level[index*2][:], level[index*2+1][:])
		}
		level = level[:len(level)/2]
	}
	return level[0], siblings
}
