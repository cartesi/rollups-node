// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package prt

import (
	"bytes"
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
	"github.com/cartesi/rollups-node/pkg/contracts/iinputbox"
	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
)

// The release InputBox (rollups-contracts 3.0.0-beta.1) reverts InputTooLarge
// when the EvmAdvance encoding is larger than CanonicalMachine.INPUT_MAX_SIZE.
// The encoding is a 4-byte selector, 8 head words, a length word and the
// payload padded to 32 bytes: 4 + 9*32 + 65,216 = 65,508 bytes. One more
// payload byte pads the encoding to 65,540 bytes.
const (
	anvilInputMaxSize     = 1 << 16
	anvilLargestPayload   = 65_216
	anvilLargestEncoding  = 65_508
	anvilTooLargeEncoding = 65_540
	// The node's sender refuses more call data (defaultCallBytes in
	// internal/txsender/policy.go), and the geth transaction pool refuses a
	// larger signed transaction (txMaxSize). Anvil 1.5.1 accepts about 1 MiB.
	publicTransactionBytes = 128 << 10
	// The sender's gas ceiling (supportedTransactionGasCeiling), which is also
	// the EIP-7825 transaction gas cap of Osaka.
	senderGasCeiling = 1 << 24
	// Dave 3.0.0-beta.1 refunds at most this gas for winLeafMatch (Gas.WIN_LEAF_MATCH).
	daveLeafRefundGas = 5_536_000
)

// TestAnvilPRTDefendsLargestInputWithLeafProof disputes the opening step of the
// largest input that the release InputBox accepts. The deployed release
// contracts are the oracle: InputBox refuses one more payload byte, and
// winLeafMatch checks the node's witness against the input hash in InputBox
// and deletes the match by STEP in favor of the node. The fixture then lets
// the node win the root and accept the epoch. The test also compares the
// witness, the signed transaction and its gas with the sender, block and pool
// limits.
func TestAnvilPRTDefendsLargestInputWithLeafProof(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	chain := newAnvilDefenseChain(ctx, t, false)
	app := prepareAnvilDefenseApp(t, "prt-largest-input", emulator.ManualYieldReasonAccepted)
	app = deployAnvilDefenseApp(ctx, t, chain, app, false)
	requireAnvilInputTooLarge(ctx, t, chain, app)
	payload := make([]byte, anvilLargestPayload)
	for i := range payload {
		payload[i] = byte(i%255) + 1 // Nonzero call data has the highest gas price.
	}
	app.payload = string(payload)
	proved := false
	chain.checkLeafProof = func(tx *types.Transaction, input *model.Input) {
		proved = true
		requireAnvilLargestLeafProof(ctx, t, chain.client, tx, input)
	}
	playAnvilDefense(ctx, t, chain, app, anvilInputEpoch, nil, "")
	require.True(t, proved, "the node must win the leaf match with winLeafMatch")
}

// requireAnvilInputTooLarge asks the InputBox that the consensus reads to add
// one payload byte more than the largest input.
func requireAnvilInputTooLarge(ctx context.Context, t *testing.T, chain *anvilDefenseChain, app anvilDefenseApp) {
	t.Helper()
	consensus, err := idaveconsensus.NewIDaveConsensus(app.consensus, chain.client)
	require.NoError(t, err)
	box, err := consensus.GetInputBox(&bind.CallOpts{Context: ctx})
	require.NoError(t, err)
	boxABI, err := iinputbox.IInputBoxMetaData.GetAbi()
	require.NoError(t, err)
	call, err := boxABI.Pack("addInput", app.address, make([]byte, anvilLargestPayload+1))
	require.NoError(t, err)
	_, err = chain.client.CallContract(ctx, ethereum.CallMsg{From: chain.signer.From, To: &box, Data: call}, nil)
	var refusal rpc.DataError
	require.ErrorAs(t, err, &refusal)
	encoded, ok := refusal.ErrorData().(string)
	require.True(t, ok, "revert data %v", refusal.ErrorData())
	reason, err := hexutil.Decode(encoded)
	require.NoError(t, err)
	tooLarge := boxABI.Errors["InputTooLarge"]
	values, err := tooLarge.Unpack(reason)
	require.NoError(t, err)
	fields, ok := values.([]any)
	require.True(t, ok)
	require.Len(t, fields, 3)
	require.Equal(t, app.address, fields[0])
	require.Equal(t, big.NewInt(anvilTooLargeEncoding).String(), fields[1].(*big.Int).String())
	require.Equal(t, big.NewInt(anvilInputMaxSize).String(), fields[2].(*big.Int).String())
}

// requireAnvilLargestLeafProof checks that the mined winLeafMatch of the node
// opens the largest input and wins the match, and compares it with the limits.
func requireAnvilLargestLeafProof(
	ctx context.Context, t *testing.T, client *ethclient.Client, tx *types.Transaction, input *model.Input,
) {
	t.Helper()
	require.Len(t, input.RawData, anvilLargestEncoding, "InputAdded carries the EvmAdvance encoding")
	tournamentABI, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	args, err := tournamentABI.Methods["winLeafMatch"].Inputs.Unpack(tx.Data()[4:])
	require.NoError(t, err)
	require.Len(t, args, 4)
	id, ok := abi.ConvertType(args[0], new(itournament.MatchId)).(*itournament.MatchId)
	require.True(t, ok)
	left, right, witness := args[1].([32]byte), args[2].([32]byte), args[3].([]byte)
	// CartesiStateTransition opens an input window with an 8-byte big-endian
	// length and the input bytes, and DaveConsensus hashes them against InputBox.
	require.Greater(t, len(witness), 8+anvilLargestEncoding)
	require.Equal(t, uint64(anvilLargestEncoding), binary.BigEndian.Uint64(witness[:8]))
	require.True(t, bytes.Equal(input.RawData, witness[8:8+anvilLargestEncoding]), "the disputed step must open the largest input")

	receipt, err := client.TransactionReceipt(ctx, tx.Hash())
	require.NoError(t, err)
	require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status)
	// The proof names the winner by the children of its commitment.
	winner, side := crypto.Keccak256Hash(left[:], right[:]), uint8(1) // ITournament.WinnerCommitment.ONE
	if winner != id.CommitmentOne {
		require.Equal(t, common.Hash(id.CommitmentTwo), winner)
		side = 2
	}
	view, err := itournament.NewITournament(*tx.To(), client)
	require.NoError(t, err)
	var deleted []*itournament.ITournamentMatchDeleted
	for _, log := range receipt.Logs {
		if log.Address == *tx.To() && len(log.Topics) > 0 && log.Topics[0] == tournamentABI.Events["MatchDeleted"].ID {
			event, err := view.ParseMatchDeleted(*log)
			require.NoError(t, err)
			deleted = append(deleted, event)
		}
	}
	require.Len(t, deleted, 1)
	require.Equal(t, id.CommitmentOne, deleted[0].One)
	require.Equal(t, id.CommitmentTwo, deleted[0].Two)
	require.Equal(t, uint8(0), deleted[0].Reason, "ITournament.MatchDeletionReason.STEP")
	require.Equal(t, side, deleted[0].WinnerCommitment)

	block, err := client.HeaderByNumber(ctx, receipt.BlockNumber)
	require.NoError(t, err)
	require.LessOrEqual(t, len(tx.Data()), publicTransactionBytes, "call data")
	require.LessOrEqual(t, tx.Size(), uint64(publicTransactionBytes), "signed transaction")
	require.LessOrEqual(t, tx.Gas(), block.GasLimit, "block gas limit")
	require.LessOrEqual(t, tx.Gas(), uint64(senderGasCeiling), "sender gas ceiling")
	require.LessOrEqual(t, receipt.GasUsed, tx.Gas())
	// EIP-2028 counts one call-data token for a zero byte and four for another
	// byte, at 4 gas each. The EIP-7623 floor of Prague is 10 gas per token.
	var tokens uint64
	for _, b := range tx.Data() {
		tokens += 4
		if b == 0 {
			tokens -= 3
		}
	}
	standard, floor := 21_000+4*tokens, 21_000+10*tokens
	t.Logf("largest input: encoding=%d witness=%d (prefix %d, access logs %d) call_data=%d signed=%d limit=%d",
		len(input.RawData), len(witness), 8+anvilLargestEncoding, len(witness)-8-anvilLargestEncoding,
		len(tx.Data()), tx.Size(), publicTransactionBytes)
	t.Logf("gas used=%d tx_limit=%d block_limit=%d sender_ceiling=%d dave_refund_allocation=%d",
		receipt.GasUsed, tx.Gas(), block.GasLimit, senderGasCeiling, daveLeafRefundGas)
	t.Logf("call data zero_bytes=%d tokens=%d intrinsic=%d eip7623_floor=%d floor_binds=%t execution_after_refund=%d",
		bytes.Count(tx.Data(), []byte{0}), tokens, standard, floor, receipt.GasUsed <= floor,
		receipt.GasUsed-min(receipt.GasUsed, standard))
}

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
