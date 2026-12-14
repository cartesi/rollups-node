// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package cli

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/iinputbox"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

var (
	scanStartTestApplication = common.HexToAddress("0x0000000000000000000000000000000000000022")
	scanStartTestInputBox    = common.HexToAddress("0x0000000000000000000000000000000000000011")
	scanStartTestConsensus   = common.HexToAddress("0x0000000000000000000000000000000000000033")
)

// The reads that the backend records: the last two hex digits of the
// contract address, the method and the block.
const (
	applicationBlockRead = "22:getDeploymentBlockNumber@300"
	countRead            = "11:getNumberOfInputs@119"
)

// scanStartBackend answers the contract reads of the check with the ABI
// encoding of the real contracts, and records the block of each read.
type scanStartBackend struct {
	latest     uint64
	latestErr  error
	deployment *big.Int
	consensus  *big.Int
	inputs     *big.Int
	inputsErr  error
	reads      []string
}

func (b *scanStartBackend) BlockNumber(context.Context) (uint64, error) {
	return b.latest, b.latestErr
}

func (b *scanStartBackend) CodeAt(context.Context, common.Address, *big.Int) ([]byte, error) {
	return []byte{0x1}, nil
}

func (b *scanStartBackend) CallContract(_ context.Context, call ethereum.CallMsg, block *big.Int) ([]byte, error) {
	contract, deployment := iinputbox.IInputBoxMetaData, (*big.Int)(nil)
	switch *call.To {
	case scanStartTestApplication:
		contract, deployment = iapplication.IApplicationMetaData, b.deployment
	case scanStartTestConsensus:
		contract, deployment = idaveconsensus.IDaveConsensusMetaData, b.consensus
	}
	parsed, err := contract.GetAbi()
	if err != nil {
		return nil, err
	}
	method, err := parsed.MethodById(call.Data[:4])
	if err != nil {
		return nil, err
	}
	b.reads = append(b.reads, fmt.Sprintf("%s:%s@%d", call.To.Hex()[40:], method.Name, block))
	switch method.Name {
	case "getDeploymentBlockNumber":
		return method.Outputs.Pack(deployment)
	case "getNumberOfInputs":
		args, err := method.Inputs.Unpack(call.Data[4:])
		if err != nil {
			return nil, err
		}
		if args[0].(common.Address) != scanStartTestApplication {
			return nil, fmt.Errorf("count read for %v", args[0])
		}
		if b.inputsErr != nil {
			return nil, b.inputsErr
		}
		return method.Outputs.Pack(b.inputs)
	}
	return nil, fmt.Errorf("unexpected call of %s", method.Name)
}

func scanStartTestApp(consensus model.Consensus) *model.Application {
	return &model.Application{
		IApplicationAddress: scanStartTestApplication,
		IConsensusAddress:   scanStartTestConsensus,
		IInputBoxAddress:    scanStartTestInputBox,
		IInputBoxBlock:      10,
		ConsensusType:       consensus,
	}
}

// The registration is refused with the words of the node. Every read error is
// an error of the registration, never a pass.
func TestCheckInputsBeforeScanStart(t *testing.T) {
	readErr := errors.New("missing trie node")
	for _, test := range []struct {
		name        string
		backend     *scanStartBackend
		consensus   model.Consensus
		reads       []string
		unsupported bool
		message     string
	}{
		{
			name:        "inputs before the scan start",
			backend:     &scanStartBackend{latest: 300, deployment: big.NewInt(120), inputs: big.NewInt(2)},
			reads:       []string{applicationBlockRead, countRead},
			unsupported: true,
			message: "unsupported application, the InputBox holds inputs before the scan start block: " +
				"InputBox 0x0000000000000000000000000000000000000011 holds 2 inputs of application " +
				"0x0000000000000000000000000000000000000022 before block 120, the first block of the input scan " +
				"(InputBox deployment block 10, application deployment block 120): " +
				"the node does not support this application",
		},
		{
			name:    "no inputs before the scan start",
			backend: &scanStartBackend{latest: 300, deployment: big.NewInt(120), inputs: big.NewInt(0)},
			reads:   []string{applicationBlockRead, countRead},
		},
		{
			name:    "application before InputBox",
			backend: &scanStartBackend{latest: 300, deployment: big.NewInt(5)},
			reads:   []string{applicationBlockRead},
		},
		{
			name:    "count read error",
			backend: &scanStartBackend{latest: 300, deployment: big.NewInt(120), inputsErr: readErr},
			reads:   []string{applicationBlockRead, countRead},
			message: "read the scan start at block 300: InputBox 0x0000000000000000000000000000000000000011: " +
				"read input count at block 119: missing trie node",
		},
		{
			name:    "latest block error",
			backend: &scanStartBackend{latestErr: readErr},
			message: "read the latest block: missing trie node",
		},
		{
			name: "PRT application before its consensus",
			backend: &scanStartBackend{latest: 300, deployment: big.NewInt(60), consensus: big.NewInt(100),
				inputs: big.NewInt(1)},
			consensus: model.Consensus_PRT,
			reads: []string{applicationBlockRead, "33:getDeploymentBlockNumber@300",
				"11:getNumberOfInputs@59"},
			unsupported: true,
			message: "unsupported application, the InputBox holds inputs before the scan start block: " +
				"InputBox 0x0000000000000000000000000000000000000011 holds 1 inputs of application " +
				"0x0000000000000000000000000000000000000022 before block 60, the first block of the input scan " +
				"(InputBox deployment block 10, application deployment block 60, consensus deployment block 100): " +
				"the node does not support this application",
		},
		{
			name: "PRT application with no inputs before epoch 0",
			backend: &scanStartBackend{latest: 300, deployment: big.NewInt(150), consensus: big.NewInt(100),
				inputs: big.NewInt(0)},
			consensus: model.Consensus_PRT,
			reads: []string{applicationBlockRead, "33:getDeploymentBlockNumber@300",
				"11:getNumberOfInputs@99"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			consensus := test.consensus
			if consensus == "" {
				consensus = model.Consensus_Authority
			}

			err := CheckInputsBeforeScanStart(t.Context(), test.backend, scanStartTestApp(consensus))

			require.Equal(t, test.reads, test.backend.reads)
			if test.message == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, test.message)
			require.Equal(t, test.unsupported, errors.Is(err, ErrUnsupportedApplication))
		})
	}
}
