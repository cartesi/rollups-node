// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package ethutil

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

type deploymentBlockStub struct {
	block *big.Int
	err   error
	reads []uint64
}

func (s *deploymentBlockStub) GetDeploymentBlockNumber(opts *bind.CallOpts) (*big.Int, error) {
	s.reads = append(s.reads, opts.BlockNumber.Uint64())
	return s.block, s.err
}

type inputCountStub struct {
	count *big.Int
	err   error
	app   common.Address
	reads []uint64
}

func (s *inputCountStub) GetNumberOfInputs(opts *bind.CallOpts, app common.Address) (*big.Int, error) {
	s.app = app
	s.reads = append(s.reads, opts.BlockNumber.Uint64())
	return s.count, s.err
}

var (
	scanStartInputBox    = common.HexToAddress("0x0000000000000000000000000000000000000011")
	scanStartApplication = common.HexToAddress("0x0000000000000000000000000000000000000022")
	scanStartConsensus   = common.HexToAddress("0x0000000000000000000000000000000000000033")
)

// The scan starts at the later of the InputBox and application deployment
// blocks. For PRT, the earlier of the application and consensus deployment
// blocks takes the place of the application block. The count is read at the
// block before the start, in the history below the view, and only when the
// start is after the InputBox block.
func TestReadInputScanStart(t *testing.T) {
	const view uint64 = 200
	for _, test := range []struct {
		name        string
		application uint64
		consensus   uint64 // zero for Authority and Quorum
		count       uint64
		start       uint64
		countReads  []uint64
	}{
		{name: "application after InputBox", application: 120, count: 3, start: 120, countReads: []uint64{119}},
		{name: "application at view block", application: view, start: view, countReads: []uint64{view - 1}},
		{name: "application before InputBox", application: 5, start: 10},
		{name: "application with InputBox", application: 10, start: 10},
		{name: "PRT application before consensus", application: 60, consensus: 100, count: 1, start: 60,
			countReads: []uint64{59}},
		{name: "PRT application after consensus", application: 150, consensus: 100, start: 100, countReads: []uint64{99}},
		{name: "PRT application with consensus", application: 120, consensus: 120, start: 120, countReads: []uint64{119}},
		{name: "PRT consensus before InputBox", application: 120, consensus: 5, start: 10},
	} {
		t.Run(test.name, func(t *testing.T) {
			application := &deploymentBlockStub{block: new(big.Int).SetUint64(test.application)}
			inputBox := &inputCountStub{count: new(big.Int).SetUint64(test.count)}
			contracts := InputScanContracts{
				InputBox: inputBox, InputBoxAddress: scanStartInputBox, InputBoxBlock: 10,
				Application: application, ApplicationAddress: scanStartApplication,
			}
			consensus := &deploymentBlockStub{block: new(big.Int).SetUint64(test.consensus)}
			if test.consensus != 0 {
				contracts.DaveConsensus, contracts.DaveConsensusAddress = consensus, scanStartConsensus
			}

			start, err := ReadInputScanStart(t.Context(), view, contracts)

			require.NoError(t, err)
			require.Equal(t, test.start, start.Block())
			require.Equal(t, []uint64{view}, application.reads)
			if test.consensus != 0 {
				require.Equal(t, []uint64{view}, consensus.reads)
			}
			require.Equal(t, test.countReads, inputBox.reads)
			wantBefore := uint64(0)
			if test.countReads != nil {
				wantBefore = test.count
				require.Equal(t, scanStartApplication, inputBox.app)
			}
			require.Equal(t, InputScanStart{
				InputBox: scanStartInputBox, InputBoxBlock: 10,
				Application: scanStartApplication, ApplicationBlock: test.application,
				DaveConsensusBlock: test.consensus, InputsBefore: wantBefore,
			}, start)
		})
	}
}

// A view that does not show a contract is not an answer: the error says so.
// Every other failure is an error that never reads as a count of zero.
func TestReadInputScanStartErrors(t *testing.T) {
	const view uint64 = 200
	readErr := errors.New("missing trie node")
	for _, test := range []struct {
		name          string
		inputBoxBlock uint64
		application   *big.Int
		applicationEr error
		consensus     *big.Int
		consensusErr  error
		count         *big.Int
		countErr      error
		notDeployed   bool
		message       string
	}{
		{name: "no InputBox block", inputBoxBlock: 0, message: "application has no InputBox block number defined"},
		{name: "InputBox after view", inputBoxBlock: view + 1, notDeployed: true,
			message: "InputBox 0x0000000000000000000000000000000000000011 deployed at block 201, after block 200"},
		{name: "application without code", inputBoxBlock: 10, application: new(big.Int), applicationEr: bind.ErrNoCode,
			notDeployed: true, message: "contract not deployed at block 200"},
		{name: "application read error", inputBoxBlock: 10, application: new(big.Int), applicationEr: readErr,
			message: "read deployment block at block 200: missing trie node"},
		{name: "zero application block", inputBoxBlock: 10, application: new(big.Int),
			message: "invalid deployment block 0 at block 200"},
		{name: "application block after view", inputBoxBlock: 10, application: big.NewInt(201),
			message: "invalid deployment block 201 at block 200"},
		{name: "count read error", inputBoxBlock: 10, application: big.NewInt(120), countErr: readErr,
			message: "read input count at block 119: missing trie node"},
		{name: "InputBox without code at the count block", inputBoxBlock: 10, application: big.NewInt(120),
			countErr: bind.ErrNoCode, message: "read input count at block 119"},
		{name: "count without value", inputBoxBlock: 10, application: big.NewInt(120),
			message: "invalid input count <nil> at block 119"},
		{name: "consensus without code", inputBoxBlock: 10, application: big.NewInt(120), consensus: new(big.Int),
			consensusErr: bind.ErrNoCode, notDeployed: true,
			message: "consensus 0x0000000000000000000000000000000000000033: contract not deployed at block 200"},
		{name: "consensus block after view", inputBoxBlock: 10, application: big.NewInt(120), consensus: big.NewInt(201),
			message: "consensus 0x0000000000000000000000000000000000000033: invalid deployment block 201 at block 200"},
	} {
		t.Run(test.name, func(t *testing.T) {
			application := &deploymentBlockStub{block: test.application, err: test.applicationEr}
			inputBox := &inputCountStub{count: test.count, err: test.countErr}
			contracts := InputScanContracts{
				InputBox: inputBox, InputBoxAddress: scanStartInputBox, InputBoxBlock: test.inputBoxBlock,
				Application: application, ApplicationAddress: scanStartApplication,
			}
			if test.consensus != nil {
				contracts.DaveConsensus = &deploymentBlockStub{block: test.consensus, err: test.consensusErr}
				contracts.DaveConsensusAddress = scanStartConsensus
			}

			start, err := ReadInputScanStart(t.Context(), view, contracts)

			require.ErrorContains(t, err, test.message)
			require.Equal(t, test.notDeployed, errors.Is(err, ErrContractNotDeployedAtBlock))
			require.Equal(t, InputScanStart{}, start)
			if test.application == nil {
				require.Empty(t, application.reads)
			}
			if test.consensus != nil {
				require.Empty(t, inputBox.reads, "no count read before the consensus block is known")
			}
		})
	}
}

func TestInputScanStartRefusal(t *testing.T) {
	start := InputScanStart{
		InputBox: scanStartInputBox, InputBoxBlock: 10,
		Application: scanStartApplication, ApplicationBlock: 120,
		InputsBefore: 2,
	}
	require.Equal(t, "unsupported application, the InputBox holds inputs before the scan start block: "+
		"InputBox 0x0000000000000000000000000000000000000011 holds 2 inputs of application "+
		"0x0000000000000000000000000000000000000022 before block 120, the first block of the input scan "+
		"(InputBox deployment block 10, application deployment block 120)", start.Refusal())

	start.ApplicationBlock, start.DaveConsensusBlock = 100, 90
	require.Equal(t, "unsupported application, the InputBox holds inputs before the scan start block: "+
		"InputBox 0x0000000000000000000000000000000000000011 holds 2 inputs of application "+
		"0x0000000000000000000000000000000000000022 before block 90, the first block of the input scan "+
		"(InputBox deployment block 10, application deployment block 100, consensus deployment block 90)",
		start.Refusal())
}
