// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
)

// pollUntil polls fn at the given interval until it returns true or the context
// is cancelled. An error of fn ends the poll with that error. When the context
// ends, the error starts with "poll timed out", also when the end of the
// context cuts a check of fn that uses it, such as an HTTP request.
func pollUntil(ctx context.Context, interval time.Duration, fn func() (bool, error)) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("poll timed out: %w", ctx.Err())
		default:
		}

		done, err := fn()
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("poll timed out: %w (last check: %w)", ctx.Err(), err)
			}
			return err
		}
		if done {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("poll timed out: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// waitForInputProcessed polls until the given input has been processed
// (status != NONE) using the CLI.
//
// Error discrimination: CLI exit errors (the input doesn't exist yet) are
// retried. Structural errors (JSON parse failure, context cancellation) fail
// immediately.
func waitForInputProcessed(
	ctx context.Context,
	t testing.TB,
	appName string,
	inputIndex uint64,
) (*model.Input, error) {
	var lastErr error
	var result *model.Input
	err := pollUntil(ctx, 2*time.Second, func() (bool, error) {
		input, err := readInput(ctx, appName, inputIndex)
		if err != nil {
			if isCLIExitError(err) {
				lastErr = err
				t.Logf("poll input %d: %v (retrying)", inputIndex, err)
				return false, nil // Input may not exist yet; keep polling.
			}
			return false, fmt.Errorf("poll input %d: %w", inputIndex, err)
		}
		if input.Status != model.InputCompletionStatus_None {
			result = input
			return true, nil
		}
		return false, nil
	})
	if err != nil && lastErr != nil {
		return nil, fmt.Errorf("%w (last poll error: %v)", err, lastErr)
	}
	return result, err
}

// waitForEpochStatus polls until the epoch at the given index reaches the
// desired status using the CLI.
//
// Error discrimination: CLI exit errors (the epoch doesn't exist yet) are
// retried. Structural errors fail immediately.
func waitForEpochStatus(
	ctx context.Context,
	t testing.TB,
	appName string,
	epochIndex uint64,
	status model.EpochStatus,
) (*model.Epoch, error) {
	return waitForEpoch(ctx, t, appName, epochIndex, func(epoch *model.Epoch) bool {
		return epoch.Status == status
	})
}

func waitForEpochForeclosed(ctx context.Context, t testing.TB, appName string, epochIndex uint64) (*model.Epoch, error) {
	policy, err := config.GetBlockchainDefaultBlock()
	if err != nil {
		return nil, err
	}
	if policy == model.DefaultBlock_Finalized {
		return waitForEpoch(ctx, t, appName, epochIndex, func(epoch *model.Epoch) bool { return epoch.Foreclosed })
	}
	dsn, err := config.GetDatabaseConnection()
	if err != nil {
		return nil, err
	}
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	if err != nil {
		return nil, err
	}
	defer repo.Close()
	var result *model.Epoch
	err = pollUntil(ctx, time.Second, func() (bool, error) {
		app, err := repo.GetApplication(ctx, appName)
		if err != nil || app == nil || !app.IsForeclosed() || !app.ForeclosureScanCaughtUp() {
			return false, err
		}
		event := model.MonitoredEvent_ClaimFacts
		if app.IsDaveConsensus() {
			event = model.MonitoredEvent_EpochSealed
		}
		through, err := repo.GetEventLastCheckBlock(ctx, app.ID, event)
		if err != nil || through < app.ForecloseBlock {
			return false, err
		}
		result, err = repo.GetEpoch(ctx, appName, epochIndex)
		if result != nil && (result.Foreclosed || result.AcceptedAtBlock != nil) {
			return false, fmt.Errorf("epoch %d has an unexpected terminal chain outcome under %s", epochIndex, policy)
		}
		return result != nil, err
	})
	return result, err
}

func waitForEpoch(ctx context.Context, t testing.TB, appName string, epochIndex uint64,
	matches func(*model.Epoch) bool,
) (*model.Epoch, error) {
	var lastErr error
	var result *model.Epoch
	err := pollUntil(ctx, 3*time.Second, func() (bool, error) {
		epoch, err := readEpoch(ctx, appName, epochIndex)
		if err != nil {
			if isCLIExitError(err) {
				lastErr = err
				t.Logf("poll epoch %d: %v (retrying)", epochIndex, err)
				return false, nil // Epoch may not exist yet; keep polling.
			}
			return false, fmt.Errorf("poll epoch %d: %w", epochIndex, err)
		}
		if matches(epoch) {
			result = epoch
			return true, nil
		}
		return false, nil
	})
	if err != nil && lastErr != nil {
		return nil, fmt.Errorf("%w (last poll error: %v)", err, lastErr)
	}
	return result, err
}

// waitForExecutionRecorded polls until the output's execution transaction hash
// is recorded in the database.
//
// Error discrimination: CLI exit errors are retried. Structural errors
// (JSON parse failure, context cancellation) fail immediately.
func waitForExecutionRecorded(
	ctx context.Context,
	t testing.TB,
	appName string,
	outputIdx uint64,
) error {
	var lastErr error
	err := pollUntil(ctx, 3*time.Second, func() (bool, error) {
		out, err := readOutput(ctx, appName, outputIdx)
		if err != nil {
			if isCLIExitError(err) {
				lastErr = err
				t.Logf("    poll execution tx hash for output %d: %v (retrying)", outputIdx, err)
				return false, nil
			}
			return false, fmt.Errorf("poll execution tx hash: %w", err)
		}
		return out.ExecutionTransactionHash != nil, nil
	})
	if err != nil && lastErr != nil {
		return fmt.Errorf("%w (last poll error: %v)", err, lastErr)
	}
	return err
}

// readOutput is used above and returns *api.DecodedOutput, which embeds
// *model.Output. The ExecutionTransactionHash field is *common.Hash — a nil
// check correctly detects whether the execution event has been recorded.

// timed logs the duration of a test phase. Usage:
//
//	defer timed(t, "deploy echo-dapp")()
func timed(t testing.TB, phase string) func() {
	t.Helper()
	start := time.Now()
	return func() {
		t.Logf("    [timing] %s took %s", phase, time.Since(start).Round(time.Millisecond))
	}
}

func waitForPRTStage(ctx context.Context, appName string, epochIndex uint64, consensus *idaveconsensus.IDaveConsensus,
) (*model.Epoch, uint64, error) {
	stage, err := waitForPRTStageBlock(ctx, epochIndex, consensus)
	if err != nil {
		return nil, 0, err
	}
	epoch, err := waitForObservedPRTStage(ctx, appName, epochIndex, stage, consensus)
	return epoch, stage, err
}

func waitForPRTStageBlock(ctx context.Context, epochIndex uint64, consensus *idaveconsensus.IDaveConsensus) (uint64, error) {
	var stage uint64
	err := pollUntil(ctx, time.Second, func() (bool, error) {
		sealed, err := consensus.GetCurrentSealedEpoch(&bind.CallOpts{Context: ctx})
		if err != nil {
			return false, err
		}
		if sealed.EpochNumber == nil || !sealed.EpochNumber.IsUint64() {
			return false, fmt.Errorf("invalid current sealed epoch number")
		}
		current := sealed.EpochNumber.Uint64()
		if current > epochIndex {
			return false, fmt.Errorf("current sealed epoch %d has passed the expected stage of epoch %d", current, epochIndex)
		}
		if current < epochIndex || !sealed.IsTournamentResultStaged {
			return false, nil
		}
		if sealed.StagingBlockNumber == nil || !sealed.StagingBlockNumber.IsUint64() || sealed.StagingBlockNumber.Sign() == 0 {
			return false, fmt.Errorf("invalid staging block for epoch %d", epochIndex)
		}
		stage = sealed.StagingBlockNumber.Uint64()
		return true, nil
	})
	if err != nil {
		return 0, err
	}
	return stage, nil
}

func waitForObservedPRTStage(
	ctx context.Context, appName string, epochIndex, stage uint64, consensus *idaveconsensus.IDaveConsensus,
) (*model.Epoch, error) {
	event, err := consensus.FilterEpochStaged(
		&bind.FilterOpts{Context: ctx, Start: stage, End: &stage}, []*big.Int{new(big.Int).SetUint64(epochIndex)},
	)
	if err != nil {
		return nil, err
	}
	defer event.Close()
	if !event.Next() {
		return nil, errors.Join(event.Error(), fmt.Errorf("missing EpochStaged event for epoch %d at block %d", epochIndex, stage))
	}
	expected := event.Event.Raw
	if event.Next() {
		return nil, fmt.Errorf("multiple EpochStaged events for epoch %d at block %d", epochIndex, stage)
	}
	if err := event.Error(); err != nil {
		return nil, err
	}
	var epoch *model.Epoch
	err = pollUntil(ctx, time.Second, func() (bool, error) {
		var err error
		epoch, err = readEpoch(ctx, appName, epochIndex)
		if err != nil {
			return false, err
		}
		if epoch.StagedAtBlock == nil || epoch.StagedTransactionHash == nil {
			return false, nil
		}
		if *epoch.StagedAtBlock != expected.BlockNumber || *epoch.StagedTransactionHash != expected.TxHash {
			return false, fmt.Errorf("epoch %d stage locator differs from observed EpochStaged", epochIndex)
		}
		return true, nil
	})
	return epoch, err
}
