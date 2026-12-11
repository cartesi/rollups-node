// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/cartesi/rollups-node/internal/appstatus"
	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/errutil"
	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/ethutil"
)

// Interface for the node repository
type EvmReaderRepository interface {
	repository.DaveInputRepository
	RecordRegistrationMismatch(context.Context, repository.DaveInputSource, uint64, string) error
	DeleteRegistrationMismatch(context.Context, repository.DaveInputSource) error
	ListAcceptedPRTStageWindows(ctx context.Context, appID int64, head, fromIndex uint64) ([]repository.PRTStageWindow, error)
	StorePRTEpochStage(ctx context.Context, appID int64, stage repository.PRTEpochStage) error
	GetApplication(ctx context.Context, nameOrAddress string) (*Application, error)
	UpdateApplicationForeclosure(
		ctx context.Context,
		appID int64,
		block uint64,
		txHash common.Hash,
		blockNumber uint64,
	) error
	UpdateApplicationLastForecloseCheckBlock(ctx context.Context, appID int64, blockNumber uint64) error
	UpdateAccountsDriveProved(
		ctx context.Context,
		appID int64,
		block uint64,
		txHash common.Hash,
		root common.Hash,
		blockNumber uint64,
	) error
	UpdateApplicationLastAccountsDriveProvedCheckBlock(ctx context.Context, appID int64, blockNumber uint64) error
	StoreWithdrawalEvents(
		ctx context.Context,
		appID int64,
		withdrawals []*Withdrawal,
		blockNumber uint64,
	) error
	GetNumberOfWithdrawals(ctx context.Context, appID int64) (uint64, error)
	ListApplications(
		ctx context.Context, f repository.ApplicationFilter, p repository.Pagination, descending bool,
	) ([]*Application, uint64, error)
	UpdateApplicationStatus(ctx context.Context, appID int64, status ApplicationStatus, reason *string) error
	UpdateEventLastCheckBlock(ctx context.Context, appIDs []int64, event MonitoredEvent, blockNumber uint64) error
	GetEventLastCheckBlock(ctx context.Context, appID int64, event MonitoredEvent) (uint64, error)

	RegisterObserver(
		ctx context.Context, key string, requested config.PersistentChainConfig,
	) (config.PersistentChainConfig, error)
	LoadNodeConfigRaw(ctx context.Context, key string) (rawJSON []byte, createdAt, updatedAt time.Time, err error)

	// Input monitor
	CreateEpochsAndInputs(
		ctx context.Context, app *Application,
		epochInputMap map[*Epoch][]*Input, blockNumber uint64,
	) error
	GetEpoch(ctx context.Context, nameOrAddress string, index uint64) (*Epoch, error)
	ListEpochs(ctx context.Context, nameOrAddress string, f repository.EpochFilter,
		p repository.Pagination, descending bool) ([]*Epoch, uint64, error)
	GetLastNonOpenEpoch(ctx context.Context, nameOrAddress string) (*Epoch, error)

	GetNumberOfInputs(ctx context.Context, nameOrAddress string) (uint64, error)

	// Output execution monitor
	GetOutput(ctx context.Context, nameOrAddress string, indexKey uint64) (*Output, error)
	UpdateOutputsExecution(ctx context.Context, app *Application, executedOutputs []*Output, blockNumber uint64) error
	GetNumberOfExecutedOutputs(ctx context.Context, nameOrAddress string) (uint64, error)
	GetNumberOfPendingExecutableOutputs(ctx context.Context, nameOrAddress string) (uint64, error)
}

// EthClientInterface defines the methods we need from ethclient.Client
type EthClientInterface interface {
	HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error)
	ChainID(ctx context.Context) (*big.Int, error)
}

// Internal struct to hold application and it's contracts together
type appContracts struct {
	application         *Application
	applicationContract ApplicationContractAdapter
	inputSource         InputSourceAdapter
	daveConsensus       DaveConsensusAdapter
	// The Dave input source that checkDaveInputSource confirmed for this scan.
	// The sealed-epoch and open-epoch writes of a Dave application require it.
	checkedInputSource *repository.DaveInputSource
}

func listEnabledApplications(ctx context.Context, er EvmReaderRepository) ([]*Application, uint64, error) {
	return er.ListApplications(ctx, repository.ApplicationFilter{Enabled: new(true)}, repository.Pagination{}, false)
}

// The status helper logs its reason and any failed status write. Outer scan
// loops can consume this marker without repeating those logs or continuing work.
var errApplicationStatusReported = errors.New("application status already reported")

func (r *Service) setApplicationCorrupted(ctx context.Context, app *Application, reasonFmt string, args ...any) error {
	err := appstatus.SetCorruptedf(ctx, r.Logger, r.repository, app, reasonFmt, args...)
	return fmt.Errorf("%w: %w", errApplicationStatusReported, err)
}

func (r *Service) Tick(ctx context.Context) (bool, error) {
	header, err := r.fetchMostRecentHeader(ctx, r.defaultBlock)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return false, nil
		}
		return false, err
	}
	blockNumber := header.Number.Uint64()

	if blockNumber != r.lastBlockNumber.Load() {
		r.lastBlockNumber.Store(blockNumber)
		r.Logger.Info("Got new block header", "block", blockNumber, "policy", r.defaultBlock)
	}

	// Before the scan: a long scan must not delay or stretch the report.
	r.reportOldHead(ctx, header, time.Now())

	// Scans run under the service context: cancellable on shutdown, free to take
	// as long as catch-up needs. Per-request bounds live on the HTTP transport.
	scanOK := r.processBlockHead(ctx, blockNumber, r.resolver)
	if ctx.Err() != nil {
		return false, nil
	}
	if scanOK {
		r.consecutiveScanFailures.Store(0)
	} else if r.consecutiveScanFailures.Load() < maxConsecutiveScanFailures {
		r.consecutiveScanFailures.Add(1)
	}

	now := time.Now()
	r.lastSuccessfulPoll.Store(&now)

	return false, nil
}

func (r *Service) Ready() bool {
	lastPoll := r.lastSuccessfulPoll.Load()
	return r.consecutiveScanFailures.Load() < maxConsecutiveScanFailures &&
		lastPoll != nil && !lastPoll.IsZero() && time.Since(*lastPoll) < r.readyMaxStaleness
}

// A few failed cycles tolerate transient errors without hiding persistent stalls.
const maxConsecutiveScanFailures = 3

func (r *Service) processBlockHead(
	ctx context.Context,
	blockNumber uint64,
	resolver *applicationAdapterResolver,
) bool {
	r.Logger.Debug("Retrieving enabled applications")
	observableApps, _, err := listEnabledApplications(ctx, r.repository)
	if err != nil {
		level := slog.LevelError
		if errors.Is(ctx.Err(), context.Canceled) && errutil.IsOnlyCancellation(err) {
			level = slog.LevelDebug
		}
		r.Logger.Log(ctx, level, "Error retrieving L1-observable applications", "error", err)
		return false
	}

	if len(observableApps) == 0 {
		if r.hasEnabledApps {
			r.Logger.Info("No registered applications enabled for L1 observation")
		}
		r.hasEnabledApps = false
		return true
	}
	if !r.hasEnabledApps {
		r.Logger.Info("Found applications enabled for L1 observation")
	}
	r.hasEnabledApps = true

	apps := resolver.buildAppContracts(observableApps)
	if len(apps) == 0 {
		r.Logger.Info("No correctly configured applications running")
		return false
	}

	return r.runBlockScanners(ctx, apps, blockNumber) && len(apps) == len(observableApps)
}

// runBlockScanners reports whether observation completed without shared failures.
// Known input corruption with a persisted integrity status is application-local
// degradation; observation still runs on later ticks. An idle scan is healthy.
// A refused application is also local: no scanner reads it.
// Always run remaining scanners so one application's stall cannot block others.
// Stop dispatching new work when the service context ends; the active scanner
// has already handled its operation's error.
func (r *Service) runBlockScanners(
	ctx context.Context,
	apps []appContracts,
	blockNumber uint64,
) bool {
	if ctx.Err() != nil {
		return false
	}
	// Admit each new application before any scanner reads it.
	apps, success := r.admitApplications(ctx, apps, blockNumber)
	if ctx.Err() != nil {
		return false
	}
	// Detect foreclosure first so later scanners use the marker observed in this same tick.
	success = r.checkForForeclosure(ctx, apps, blockNumber) && success
	if ctx.Err() != nil {
		return false
	}

	plan := buildBlockScanPlan(apps)

	success = r.scanDaveConsensusEpochsAndInputs(ctx, plan.daveEpochTargets, blockNumber) && success
	if ctx.Err() != nil {
		return false
	}
	success = r.scanIConsensusInputs(ctx, plan.iConsensusInputTargets, blockNumber) && success
	if ctx.Err() != nil {
		return false
	}

	success = r.checkForOutputExecution(ctx, plan.outputTargets, blockNumber) && success
	if ctx.Err() != nil {
		return false
	}

	// Post-foreclosure observation dispatches to drive-prove discovery or withdrawal indexing.
	success = r.checkPostForeclosure(ctx, plan.postForeclosureTargets, blockNumber) && success
	return success
}

// fetchMostRecentHeader fetches the most recent header up till the
// given default block
func (r *Service) fetchMostRecentHeader(
	ctx context.Context,
	defaultBlock DefaultBlock,
) (*types.Header, error) {

	var defaultBlockNumber int64
	switch defaultBlock {
	case DefaultBlock_Pending:
		defaultBlockNumber = rpc.PendingBlockNumber.Int64()
	case DefaultBlock_Latest:
		defaultBlockNumber = rpc.LatestBlockNumber.Int64()
	case DefaultBlock_Finalized:
		defaultBlockNumber = rpc.FinalizedBlockNumber.Int64()
	case DefaultBlock_Safe:
		defaultBlockNumber = rpc.SafeBlockNumber.Int64()
	default:
		return nil, fmt.Errorf("default block '%v' not supported", defaultBlock)
	}

	header, err :=
		r.client.HeaderByNumber(
			ctx,
			new(big.Int).SetInt64(defaultBlockNumber))
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve header: %w", err)
	}

	if header == nil {
		return nil, fmt.Errorf("returned header is nil")
	}
	if header.Number == nil {
		return nil, fmt.Errorf("returned header number is nil")
	}
	return header, nil
}

type AdapterFactory interface {
	CreateAdapters(app *Application) (ApplicationContractAdapter, InputSourceAdapter, DaveConsensusAdapter, error)
}

type DefaultAdapterFactory struct {
	Client *ethclient.Client
	Filter ethutil.Filter
}

func (f *DefaultAdapterFactory) CreateAdapters(
	app *Application,
) (ApplicationContractAdapter, InputSourceAdapter, DaveConsensusAdapter, error) {
	if app == nil {
		return nil, nil, nil, fmt.Errorf("application reference is nil, should never happen")
	}

	applicationContract, err := NewApplicationContractAdapter(app.IApplicationAddress, f.Client, f.Filter)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("error building application contract: %w", err)
	}

	inputSource, err := NewInputSourceAdapter(app.IInputBoxAddress, f.Client, f.Filter)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("error building inputbox contract: %w", err)
	}

	var daveConsensus DaveConsensusAdapter
	if app.IsDaveConsensus() {
		daveConsensus, err = NewDaveConsensusAdapter(app.IConsensusAddress, f.Client, f.Filter)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("error building daveconsensus contract: %w", err)
		}
	}

	return applicationContract, inputSource, daveConsensus, nil
}
