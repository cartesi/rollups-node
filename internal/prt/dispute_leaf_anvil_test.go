// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package prt

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"math"
	"math/big"
	"path/filepath"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/pkg/contracts/cartesistatetransition"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

// verifyAnvilLeafWitnesses lets the production buildLeafWitness prove one
// step in the middle of an input window. The state-transition contract of the
// Dave release deployment judges each witness.
func verifyAnvilLeafWitnesses(ctx context.Context, t *testing.T, client *ethclient.Client, consensusAddress common.Address) {
	t.Helper()
	consensus, err := idaveconsensus.NewIDaveConsensus(consensusAddress, client)
	require.NoError(t, err)
	opts := &bind.CallOpts{Context: ctx}
	factoryAddress, err := consensus.GetTournamentFactory(opts)
	require.NoError(t, err)
	factory, err := imultileveltournamentfactory.NewIMultiLevelTournamentFactory(factoryAddress, client)
	require.NoError(t, err)
	address, err := factory.StateTransition(opts)
	require.NoError(t, err)
	require.NotEqual(t, common.Address{}, address)
	verifier, err := cartesistatetransition.NewCartesiStateTransition(address, client)
	require.NoError(t, err)
	const unexpectedReason = emulator.CmioYieldReason(9)
	for _, tc := range []struct {
		name   string
		status model.InputCompletionStatus
		brk    emulator.BreakReason
		yield  emulator.CmioYieldReason
		// ucycle is the disputed uarch cycle inside the disputed mcycle.
		ucycle uint64
	}{
		{"rejected_middle", model.InputCompletionStatus_Rejected, emulator.BreakReasonYieldedManually,
			emulator.ManualYieldReasonRejected, 0},
		{"rejected_middle_ucycle", model.InputCompletionStatus_Rejected, emulator.BreakReasonYieldedManually,
			emulator.ManualYieldReasonRejected, 7},
		{"halted", model.InputCompletionStatus_MachineHalted, emulator.BreakReasonHalted, 0, 0},
		{"mcycle_overflow", model.InputCompletionStatus_Overflow, emulator.BreakReasonMcycleOverflow, 0, 0},
		{"unexpected_yield", model.InputCompletionStatus_UnexpectedYield, emulator.BreakReasonYieldedManually, unexpectedReason, 0},
	} {
		if !t.Run(tc.name, func(t *testing.T) {
			var path string
			var initial common.Hash
			if tc.brk == emulator.BreakReasonYieldedManually {
				path, initial = storeDisputeAnvilMachine(t, tc.yield, 0)
			} else {
				path, initial = storeAnvilTerminalWitnessGuest(t, tc.brk)
			}
			payload := []byte("leaf witness")
			oracle, _, _, err := emulator.SpawnServer("127.0.0.1:0", 2*time.Second)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, oracle.ShutdownServer()); oracle.Delete() })
			require.NoError(t, oracle.Load(path, ""))
			start := emulator.Hash(initial)
			require.NoError(t, oracle.SendCmioResponse(uint16(machine.AdvanceStateRequest), payload, &start))
			reason, err := oracle.Run(math.MaxUint64)
			require.NoError(t, err)
			require.Equal(t, tc.brk, reason)
			if reason == emulator.BreakReasonYieldedManually {
				yield, err := oracle.ReadReg(emulator.REG_HTIF_TOHOST_REASON)
				require.NoError(t, err)
				require.Equal(t, uint64(tc.yield), yield)
			}
			machineHash, err := oracle.GetRootHash()
			require.NoError(t, err)
			require.NotEqual(t, initial, common.Hash(machineHash), "the input must reach its real terminal state")
			if tc.status == model.InputCompletionStatus_Rejected {
				// The durable result of rejection is the pre-input state.
				// Restart the native oracle at that state before the disputed step.
				machineHash = start
				require.NoError(t, oracle.Destroy())
				require.NoError(t, oracle.Load(path, ""))
			}
			// The step from tc.ucycle to the next uarch cycle is disputed.
			require.NoError(t, oracle.RunUarch(tc.ucycle))
			agree, err := oracle.GetRootHash()
			require.NoError(t, err)
			require.NoError(t, oracle.RunUarch(tc.ucycle+1))
			after, err := oracle.GetRootHash()
			require.NoError(t, err)

			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			private := new(machine.PrivateReplay)
			app := &model.Application{ID: 1, TemplateHash: initial, TemplateURI: path,
				ExecutionParameters: machine.DefaultConfig(path).ExecutionParameters}
			epoch := &model.Epoch{ApplicationID: app.ID, InputIndexUpperBound: 1}
			replay := disputeReplay{
				inputs: disputeInputsFixture{
					0: {EpochApplicationID: app.ID, MachineHash: new(common.Hash(machineHash)), Status: tc.status, RawData: payload},
				},
				loader: anvilTemplateLoader{snapshot.NewPrivateLoader(nil, "", log, private)},
				logger: log,
			}
			// Halfway through the input window, the guest has already
			// rejected or reached its permanent stop. This is an ordinary
			// uarch step inside the window, with no input delivery or reset.
			const middleCycle = 1 << (model.Log2MaxExecutionCycles - 1)
			counter := new(big.Int).Lsh(big.NewInt(middleCycle), uint(model.Log2MaxUarchCyclesPerMCycle))
			base, err := model.Uint256FromBig(counter)
			require.NoError(t, err)
			disputed := new(big.Int).Add(counter, new(big.Int).SetUint64(tc.ucycle))
			divergenceCycle, err := model.Uint256FromBig(disputed)
			require.NoError(t, err)
			divergencePosition, err := model.Uint256FromBig(new(big.Int).SetUint64(tc.ucycle))
			require.NoError(t, err)
			local := common.HexToHash("0xa1")
			tournament := &model.Tournament{Kind: model.TournamentKindLeaf, Height: childDisputeHeight, BaseCycle: base}
			match := &model.Match{CommitmentOne: local, Snapshot: model.MatchSnapshot{Sealed: &model.MatchSealedSnapshot{
				AgreeState: common.Hash(agree), FinalStateOne: common.Hash(after), DivergenceCycle: divergenceCycle,
				DivergencePosition: divergencePosition,
			}}}
			witness, err := replay.buildLeafWitness(ctx, app, epoch, tournament, match, local)
			require.NoError(t, err)
			require.True(t, private.Available())
			got, err := verifier.TransitionState(opts, agree, disputed, witness, common.Address{})
			require.NoError(t, err, "released transition verifier %s rejected the node witness at %s", address, disputed)
			require.Equal(t, after, emulator.Hash(got))
			t.Logf("verified deployed transition=%s counter=%s expected=%x", address, disputed, after)
		}) {
			break
		}
	}
}

func storeAnvilTerminalWitnessGuest(t *testing.T, terminal emulator.BreakReason) (string, common.Hash) {
	t.Helper()
	const cfg = `{"processor":{"registers":{"pc":2147483648,"htif":{"iyield":3}}},"ram":{"length":4096},` +
		`"cmio":{"rx_buffer":{},"tx_buffer":{}}}`
	guest, err := emulator.CreateMachine(cfg, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, guest.Destroy()); guest.Delete() })
	accepted := uint64(emulator.HtifDeviceYield)<<56 | uint64(emulator.YieldManual)<<48 |
		uint64(emulator.ManualYieldReasonAccepted)<<32 | 32
	require.NoError(t, guest.WriteReg(emulator.REG_IFLAGS_Y, 1))
	require.NoError(t, guest.WriteReg(emulator.REG_HTIF_TOHOST, accepted))
	words := []uint32{0x0000006f} // jal zero,0: run until the native cycle counter overflows.
	if terminal == emulator.BreakReasonHalted {
		words = []uint32{
			0x400082b7, // lui t0,0x40008: HTIF MMIO.
			0x00100313, // li t1,1: halt with exit status zero.
			0x0062b023, // sd t1,0(t0): write tohost.
		}
	} else {
		require.Equal(t, emulator.BreakReasonMcycleOverflow, terminal)
		require.NoError(t, guest.WriteReg(emulator.REG_MCYCLE, math.MaxUint64-2))
	}
	program := make([]byte, 4*len(words))
	for i, word := range words {
		binary.LittleEndian.PutUint32(program[4*i:], word)
	}
	require.NoError(t, guest.WriteMemory(0x80000000, program))
	initial, err := guest.GetRootHash()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "machine")
	require.NoError(t, guest.Store(path))
	return path, common.Hash(initial)
}
