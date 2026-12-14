// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestPrtDynamicTableDisputesOutputsRootComputation(t *testing.T) {
	d := newDynamicGame(t, 30, envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp"), []string{dynamicPayload})
	d.play(d.trace.Dispute(t, 0, dynamicOutputsRoot), false)
	d.requireAcceptedEpochRoots()
	voucher, delegate, notice := d.epochOneOutputs()
	app, err := iapplication.NewIApplication(d.appAddress, d.client)
	d.r.NoError(err)
	d.r.Len(notice.OutputHashesSiblings, 63)
	d.r.NoError(app.ValidateOutput(&bind.CallOpts{Context: d.ctx}, notice.RawData, outputValidityProof(&notice)))
	d.assertExecutedDynamicOutput(app, voucher.RawData, outputValidityProof(&voucher), d.relays[0], big.NewInt(0xdeadbeef))
	d.assertExecutedDynamicOutput(app, delegate.RawData, outputValidityProof(&delegate), d.relays[0], new(big.Int))
	for _, executed := range []struct {
		data  []byte
		proof iapplication.OutputValidityProof
	}{{voucher.RawData, outputValidityProof(&voucher)}, {delegate.RawData, outputValidityProof(&delegate)}} {
		_, err := app.ExecuteOutput(d.rival, executed.data, executed.proof)
		_, ok := ethutil.UnpackRevert(err, iapplication.IApplicationMetaData, "OutputNotReexecutable")
		d.r.True(ok, "repeat execution must revert: %v", err)
	}
}

func TestPrtDynamicTableDisputesRejectedInputAfterOutputs(t *testing.T) {
	payloads := []string{"first accepted", "outputs rolled back", "second accepted"}
	d := newDynamicGame(t, 30, envOrDefault("CARTESI_TEST_REJECT_DAPP_PATH", "applications/reject-loop-dapp"), payloads)
	d.play(d.trace.Dispute(t, 1, dynamicRejectedTail), false)
	accepted := d.requireAcceptedEpochRoots()
	d.r.Len(d.trace.Outputs, 3)
	for _, emitted := range d.trace.Outputs {
		d.r.Len(emitted, 2, "the trace must record both automatic yields, also for the rejected input")
	}
	// Compare the rejected yields with the ABI encoding, then prove them in a
	// tree which includes those yields. The contracts must reject its root.
	rejected := d.trace.Outputs[1]
	d.r.Equal(d.encodeDynamicOutput("Voucher(address,uint256,bytes)", []string{"address", "uint256", "bytes"},
		d.relays[1], big.NewInt(0xdeadbeef), []byte(payloads[1])), rejected[0])
	d.r.Equal(d.encodeDynamicOutput("Notice(bytes)", []string{"bytes"}, []byte(payloads[1])), rejected[1])
	kept := append(append([][]byte(nil), d.trace.Outputs[0]...), d.trace.Outputs[2]...)
	observed, err := readOutputs(d.ctx, d.appName)
	d.r.NoError(err)
	var raw [][]byte
	for _, output := range observed.Data {
		if output.EpochIndex == 1 {
			raw = append(raw, output.RawData)
		}
	}
	d.r.Equal(kept, raw, "outputs of the rejected input must be absent")
	hypothetical := append(append(append([][]byte(nil), d.trace.Outputs[0]...), rejected...), d.trace.Outputs[2]...)
	app, err := iapplication.NewIApplication(d.appAddress, d.client)
	d.r.NoError(err)
	opts := &bind.CallOpts{Context: d.ctx}
	invalidRoot, invalidVoucher := dynamicOutputProof(hypothetical, 2)
	_, invalidNotice := dynamicOutputProof(hypothetical, 3)
	d.r.NotEqual(*accepted.ChainOutputsRoot, invalidRoot)
	valid, err := d.consensus.IsOutputsMerkleRootValid(opts, d.appAddress, invalidRoot)
	d.r.NoError(err)
	d.r.False(valid)
	assertInvalidRoot := func(err error) {
		d.t.Helper()
		fields, ok := ethutil.UnpackRevert(err, iapplication.IApplicationMetaData, "InvalidOutputsMerkleRoot")
		d.r.True(ok, "require the invalid hypothetical root, got %v", err)
		d.r.Equal([]any{[32]byte(invalidRoot)}, fields)
	}
	assertInvalidRoot(app.ValidateOutput(opts, rejected[0], invalidVoucher))
	assertInvalidRoot(app.ValidateOutput(opts, rejected[1], invalidNotice))
	_, err = app.ExecuteOutput(d.rival, rejected[0], invalidVoucher)
	assertInvalidRoot(err)

	root, voucher := dynamicOutputProof(kept, 2)
	_, notice := dynamicOutputProof(kept, 3)
	d.r.Equal(*accepted.ChainOutputsRoot, root)
	valid, err = d.consensus.IsOutputsMerkleRootValid(opts, d.appAddress, root)
	d.r.NoError(err)
	d.r.True(valid)
	d.r.NoError(app.ValidateOutput(opts, kept[3], notice))
	d.assertExecutedDynamicOutput(app, kept[2], voucher, d.relays[2], big.NewInt(0xdeadbeef))
}

func (d *dynamicGame) encodeDynamicOutput(signature string, types []string, values ...any) []byte {
	d.t.Helper()
	args := make(abi.Arguments, len(types))
	for index, name := range types {
		kind, err := abi.NewType(name, "", nil)
		d.r.NoError(err)
		args[index].Type = kind
	}
	data, err := args.Pack(values...)
	d.r.NoError(err)
	return append(crypto.Keccak256([]byte(signature))[:4], data...)
}

func dynamicOutputProof(outputs [][]byte, index uint64) (common.Hash, iapplication.OutputValidityProof) {
	layer := make([]common.Hash, len(outputs))
	for i, data := range outputs {
		layer[i] = crypto.Keccak256Hash(data)
	}
	proof := iapplication.OutputValidityProof{OutputIndex: index}
	var empty common.Hash
	for range 63 {
		var sibling = empty
		if candidate := index ^ 1; candidate < uint64(len(layer)) {
			sibling = layer[candidate]
		}
		proof.OutputHashesSiblings = append(proof.OutputHashesSiblings, sibling)
		index >>= 1
		parents := make([]common.Hash, (len(layer)+1)/2)
		for i := range parents {
			left, right := layer[2*i], empty
			if 2*i+1 < len(layer) {
				right = layer[2*i+1]
			}
			parents[i] = crypto.Keccak256Hash(left[:], right[:])
		}
		empty = crypto.Keccak256Hash(empty[:], empty[:])
		layer = parents
	}
	return layer[0], proof
}

func (d *dynamicGame) assertExecutedDynamicOutput(
	app *iapplication.IApplication, raw []byte, proof iapplication.OutputValidityProof, relay common.Address, value *big.Int,
) {
	d.t.Helper()
	d.r.Len(proof.OutputHashesSiblings, 63)
	appBefore, err := d.client.BalanceAt(d.ctx, d.appAddress, nil)
	d.r.NoError(err)
	relayBefore, err := d.client.BalanceAt(d.ctx, relay, nil)
	d.r.NoError(err)
	receipt := d.record(app.ExecuteOutput(d.rival, raw, proof))
	var events int
	for _, log := range receipt.Logs {
		if log.Address != d.appAddress {
			continue
		}
		executed, err := app.ParseOutputExecuted(*log)
		if err == nil {
			d.r.Equal(proof.OutputIndex, executed.OutputIndex)
			d.r.Equal(raw, executed.Output)
			events++
		}
	}
	d.r.Equal(1, events)
	executed, err := app.WasOutputExecuted(&bind.CallOpts{Context: d.ctx}, new(big.Int).SetUint64(proof.OutputIndex))
	d.r.NoError(err)
	d.r.True(executed)
	appAfter, err := d.client.BalanceAt(d.ctx, d.appAddress, nil)
	d.r.NoError(err)
	relayAfter, err := d.client.BalanceAt(d.ctx, relay, nil)
	d.r.NoError(err)
	d.r.Zero(new(big.Int).Sub(appBefore, appAfter).Cmp(value), "application balance change")
	d.r.Zero(new(big.Int).Sub(relayAfter, relayBefore).Cmp(value), "relay balance change")
}
