// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/iinputbox"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
)

// ErrUnsupportedApplication marks an application that the node refuses.
var ErrUnsupportedApplication = errors.New("the node does not support this application")

// InputScanStartClient is the part of an Ethereum client that
// CheckInputsBeforeScanStart reads.
type InputScanStartClient interface {
	bind.ContractCaller
	BlockNumber(ctx context.Context) (uint64, error)
}

// CheckInputsBeforeScanStart returns an error that wraps
// ErrUnsupportedApplication when the InputBox holds inputs of the application
// before the first block of its input scan. The EVM Reader refuses such an
// application with the same rule; this check gives the refusal before the
// registration. All reads use the latest block. A failed read is an error, never
// a pass.
func CheckInputsBeforeScanStart(ctx context.Context, client InputScanStartClient, app *model.Application) error {
	block, err := client.BlockNumber(ctx)
	if err != nil {
		return fmt.Errorf("read the latest block: %w", err)
	}
	inputBox, err := iinputbox.NewIInputBoxCaller(app.IInputBoxAddress, client)
	if err != nil {
		return fmt.Errorf("bind InputBox %s: %w", app.IInputBoxAddress, err)
	}
	application, err := iapplication.NewIApplicationCaller(app.IApplicationAddress, client)
	if err != nil {
		return fmt.Errorf("bind application %s: %w", app.IApplicationAddress, err)
	}
	contracts := ethutil.InputScanContracts{
		InputBox:           inputBox,
		InputBoxAddress:    app.IInputBoxAddress,
		InputBoxBlock:      app.IInputBoxBlock,
		Application:        application,
		ApplicationAddress: app.IApplicationAddress,
	}
	if app.IsDaveConsensus() {
		consensus, err := idaveconsensus.NewIDaveConsensusCaller(app.IConsensusAddress, client)
		if err != nil {
			return fmt.Errorf("bind DaveConsensus %s: %w", app.IConsensusAddress, err)
		}
		contracts.DaveConsensus, contracts.DaveConsensusAddress = consensus, app.IConsensusAddress
	}
	start, err := ethutil.ReadInputScanStart(ctx, block, contracts)
	if err != nil {
		return fmt.Errorf("read the scan start at block %d: %w", block, err)
	}
	if start.InputsBefore > 0 {
		return fmt.Errorf("%s: %w", start.Refusal(), ErrUnsupportedApplication)
	}
	return nil
}
