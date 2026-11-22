// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package ethutil

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
)

// ErrContractNotDeployedAtBlock means that the view at a block does not show a
// contract yet.
var ErrContractNotDeployedAtBlock = errors.New("contract not deployed at block")

// InputsBeforeScanStartCause names the condition of an application that the
// node does not support. The node log, the stored reason and the CLI use these
// words.
const InputsBeforeScanStartCause = "the InputBox holds inputs before the scan start block"

// DeploymentBlockCaller reads the block that ran the constructor of a contract.
type DeploymentBlockCaller interface {
	GetDeploymentBlockNumber(opts *bind.CallOpts) (*big.Int, error)
}

// InputCountCaller reads the number of inputs that an InputBox holds for an
// application.
type InputCountCaller interface {
	GetNumberOfInputs(opts *bind.CallOpts, appContract common.Address) (*big.Int, error)
}

// InputScanContracts are the contracts that bound the first input of an
// application.
type InputScanContracts struct {
	InputBox           InputCountCaller
	InputBoxAddress    common.Address
	InputBoxBlock      uint64
	Application        DeploymentBlockCaller
	ApplicationAddress common.Address
	// DaveConsensus is the consensus of a PRT application, and nil for the
	// other consensus types.
	DaveConsensus        DeploymentBlockCaller
	DaveConsensusAddress common.Address
}

// InputScanStart is the first block of the input scan of an application, with
// the evidence for it.
type InputScanStart struct {
	InputBox         common.Address
	InputBoxBlock    uint64
	Application      common.Address
	ApplicationBlock uint64
	// DaveConsensusBlock is the deployment block of the consensus of a PRT
	// application, and zero for the other consensus types.
	DaveConsensusBlock uint64
	// InputsBefore is the input count of the application at Block() - 1. It is
	// zero, and not read, when Block() is the InputBox deployment block: no
	// input is older than the InputBox.
	InputsBefore uint64
}

// Block returns the first block of the input scan. The InputBox refuses an input
// for an address that has no code, so no input of the application is older
// than its deployment block or older than the InputBox. A positive
// InputsBefore shows that this premise is false for the application.
//
// For a PRT application the scan starts with epoch 0. The DaveConsensus
// constructor seals epoch 0 with each input that the application has at that
// time, and the application can be deployed before or after its consensus.
// Thus epoch 0 starts at the earlier of the two deployment blocks.
func (s InputScanStart) Block() uint64 {
	first := s.ApplicationBlock
	if s.DaveConsensusBlock != 0 {
		first = min(first, s.DaveConsensusBlock)
	}
	return max(s.InputBoxBlock, first)
}

// Refusal describes an application with inputs before its scan start, in the
// words that the node and the CLI use.
func (s InputScanStart) Refusal() string {
	consensus := ""
	if s.DaveConsensusBlock != 0 {
		consensus = fmt.Sprintf(", consensus deployment block %d", s.DaveConsensusBlock)
	}
	return fmt.Sprintf("unsupported application, %s: InputBox %s holds %d inputs of application %s before block %d, "+
		"the first block of the input scan (InputBox deployment block %d, application deployment block %d%s)",
		InputsBeforeScanStartCause, s.InputBox, s.InputsBefore, s.Application, s.Block(),
		s.InputBoxBlock, s.ApplicationBlock, consensus)
}

// ReadInputScanStart reads, in the view at block, the first block of the input
// scan of an application and the input count of the application at the block
// before it. The error wraps ErrContractNotDeployedAtBlock while the view does
// not show the InputBox or the application.
func ReadInputScanStart(ctx context.Context, block uint64, c InputScanContracts) (InputScanStart, error) {
	if c.InputBoxBlock == 0 {
		return InputScanStart{}, errors.New("application has no InputBox block number defined")
	}
	if c.InputBoxBlock > block {
		return InputScanStart{}, fmt.Errorf("%w: InputBox %s deployed at block %d, after block %d",
			ErrContractNotDeployedAtBlock, c.InputBoxAddress, c.InputBoxBlock, block)
	}
	applicationBlock, err := ReadDeploymentBlock(ctx, c.Application, block)
	if err != nil {
		return InputScanStart{}, fmt.Errorf("application %s: %w", c.ApplicationAddress, err)
	}
	start := InputScanStart{
		InputBox:         c.InputBoxAddress,
		InputBoxBlock:    c.InputBoxBlock,
		Application:      c.ApplicationAddress,
		ApplicationBlock: applicationBlock,
	}
	if c.DaveConsensus != nil {
		start.DaveConsensusBlock, err = ReadDeploymentBlock(ctx, c.DaveConsensus, block)
		if err != nil {
			return InputScanStart{}, fmt.Errorf("consensus %s: %w", c.DaveConsensusAddress, err)
		}
	}
	if start.Block() == start.InputBoxBlock {
		return start, nil
	}
	before := start.Block() - 1
	count, err := c.InputBox.GetNumberOfInputs(
		&bind.CallOpts{Context: ctx, BlockNumber: new(big.Int).SetUint64(before)}, c.ApplicationAddress)
	if err != nil {
		return InputScanStart{}, fmt.Errorf("InputBox %s: read input count at block %d: %w", c.InputBoxAddress, before, err)
	}
	if count == nil || !count.IsUint64() {
		return InputScanStart{}, fmt.Errorf("InputBox %s: invalid input count %v at block %d", c.InputBoxAddress, count, before)
	}
	start.InputsBefore = count.Uint64()
	return start, nil
}

// ReadDeploymentBlock reads the deployment block that a contract reports, in
// the view at block. The error wraps ErrContractNotDeployedAtBlock when the view
// has no code at the contract address. A contract reports the block that ran
// its constructor, so zero, or a block after block, is not a valid answer.
func ReadDeploymentBlock(ctx context.Context, contract DeploymentBlockCaller, block uint64) (uint64, error) {
	deployment, err := contract.GetDeploymentBlockNumber(
		&bind.CallOpts{Context: ctx, BlockNumber: new(big.Int).SetUint64(block)})
	if errors.Is(err, bind.ErrNoCode) {
		return 0, fmt.Errorf("%w %d: %w", ErrContractNotDeployedAtBlock, block, err)
	}
	if err != nil {
		return 0, fmt.Errorf("read deployment block at block %d: %w", block, err)
	}
	if deployment == nil || !deployment.IsUint64() || deployment.Sign() == 0 || deployment.Uint64() > block {
		return 0, fmt.Errorf("invalid deployment block %v at block %d", deployment, block)
	}
	return deployment.Uint64(), nil
}
