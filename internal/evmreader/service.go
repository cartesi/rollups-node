// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"context"
	"fmt"
	"log/slog"
	"math/big"
	"sync/atomic"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/cartesi/rollups-node/pkg/service"
	"github.com/ethereum/go-ethereum/ethclient"
)

type CreateInfo struct {
	Config         config.EvmreaderConfig
	Logger         *slog.Logger
	Repository     EvmReaderRepository
	EthClient      EthClientInterface
	AdapterFactory AdapterFactory
}

type Service struct {
	service.TickServiceTemplate

	client                  EthClientInterface
	adapterFactory          AdapterFactory
	resolver                *applicationAdapterResolver
	repository              EvmReaderRepository
	chainID                 uint64
	defaultBlock            model.DefaultBlock
	hasEnabledApps          bool
	refusals                map[int64]admissionRefusal
	lastBlockNumber         atomic.Uint64
	lastSuccessfulPoll      atomic.Pointer[time.Time]
	consecutiveScanFailures atomic.Uint32
	readyMaxStaleness       time.Duration
	latestBlockMaxAge       time.Duration
	policyBlockMaxAge       time.Duration
	oldHeadReports          oldHeadReports
	sealConflicts           map[int64]sealConflictNotice
	registrationNotices     map[int64]registrationNotice
	stageSearchFrom         map[int64]uint64
	stageWarnings           map[int64]time.Time
}

const EvmReaderConfigKey = "evm-reader"

type PersistentConfig = config.PersistentChainConfig

func Create(ctx context.Context, c *CreateInfo) (service.SupervisedService, error) {
	err := ctx.Err()
	if err != nil {
		return nil, err // This returns context.Canceled or context.DeadlineExceeded.
	}

	readyMaxStaleness, err := readinessBudget(&c.Config)
	if err != nil {
		return nil, err
	}
	if c.Config.EvmReaderLatestBlockMaxAge < 0 || c.Config.EvmReaderFinalizedBlockMaxAge < 0 {
		return nil, fmt.Errorf("CARTESI_EVM_READER_LATEST_BLOCK_MAX_AGE and " +
			"CARTESI_EVM_READER_FINALIZED_BLOCK_MAX_AGE must be non-negative")
	}

	s := &Service{}
	tickCfg := &service.TickServiceConfigs{
		BaseConfigs: service.BaseConfigs{
			Name:     config.ServiceEvmReader,
			Logger:   c.Logger,
			LogLevel: c.Config.LogLevel,
			LogColor: c.Config.LogColor,
		},
		PollInterval: c.Config.EvmReaderPollingInterval,
	}
	err = service.InitTickServiceTemplate(&s.TickServiceTemplate, tickCfg, s)
	if err != nil {
		return nil, err
	}

	authOpt, err := config.HTTPAuthorizationOption()
	if err != nil {
		return nil, err
	}

	ethClient := c.EthClient
	if ethClient == nil {
		//nolint:forbidigo // Protected Ethereum connection.
		ethClient, err = ethutil.NewEthClient(ctx, c.Config.BlockchainHttpEndpoint.Raw(), s.Logger,
			ethutil.RetryConfig{
				MaxRetries:     c.Config.BlockchainHttpMaxRetries,
				RetryMinWait:   c.Config.BlockchainHttpRetryMinWait,
				RetryMaxWait:   c.Config.BlockchainHttpRetryMaxWait,
				RequestTimeout: c.Config.BlockchainHttpRequestTimeout,
			}, authOpt)
		if err != nil {
			return nil, err
		}
	}

	chainID, err := ethClient.ChainID(ctx)
	if err != nil {
		return nil, err
	}
	if err := config.CheckNetworkChainID(chainID, c.Config.BlockchainId); err != nil {
		return nil, err
	}

	s.repository = c.Repository
	if s.repository == nil {
		return nil, fmt.Errorf("repository on evmreader service Create is nil")
	}

	nodeConfig, err := s.setupPersistentConfig(ctx, &c.Config)
	if err != nil {
		return nil, err
	}

	s.client = ethClient
	s.chainID = nodeConfig.ChainID
	s.defaultBlock = nodeConfig.DefaultBlock
	if s.defaultBlock != model.DefaultBlock_Finalized {
		s.Logger.Warn("EVM Reader stores provisional observations; reorg rollback is unsupported",
			"block_policy", s.defaultBlock)
	}
	s.hasEnabledApps = true

	if c.AdapterFactory != nil {
		s.adapterFactory = c.AdapterFactory
	} else {
		fullEthClient, ok := ethClient.(*ethclient.Client)
		if !ok {
			return nil, fmt.Errorf("EthClient must be *ethclient.Client when AdapterFactory is not provided")
		}
		s.adapterFactory = &DefaultAdapterFactory{
			Client: fullEthClient,
			Filter: ethutil.Filter{
				MaxChunkSize: new(big.Int).SetUint64(c.Config.BlockchainMaxBlockRange),
				Logger:       s.Logger,
			},
		}
	}

	s.resolver = newApplicationAdapterResolver(s.Logger, s.adapterFactory)
	s.readyMaxStaleness = readyMaxStaleness
	s.latestBlockMaxAge = c.Config.EvmReaderLatestBlockMaxAge
	s.policyBlockMaxAge = c.Config.EvmReaderFinalizedBlockMaxAge
	s.lastSuccessfulPoll.Store(&time.Time{})

	s.Logger.Info("Created", "config", c.Config)

	return s, nil
}

func (s *Service) setupPersistentConfig(
	ctx context.Context,
	c *config.EvmreaderConfig,
) (*PersistentConfig, error) {
	requested := PersistentConfig{DefaultBlock: c.BlockchainDefaultBlock, ChainID: c.BlockchainId}
	if err := requested.Validate(); err != nil {
		return nil, fmt.Errorf("invalid evm-reader config: %w", err)
	}
	saved, err := s.repository.RegisterObserver(ctx, EvmReaderConfigKey, requested)
	if err != nil {
		return nil, fmt.Errorf("register evm-reader observation policy: %w", err)
	}
	s.Logger.Info("Evm-reader observation policy registered", "config", saved)
	return &saved, nil
}

// readinessBudget is independent of the HTTP retry-backoff cap.
func readinessBudget(c *config.EvmreaderConfig) (time.Duration, error) {
	if c.EvmReaderReadyMaxStaleness < 0 {
		return 0, fmt.Errorf("CARTESI_EVM_READER_READY_MAX_STALENESS must be non-negative")
	}
	if c.EvmReaderReadyMaxStaleness > 0 {
		return c.EvmReaderReadyMaxStaleness, nil
	}

	// Saturate large configured durations instead of overflowing to a small budget.
	multiply := func(d time.Duration, n uint64) time.Duration {
		const limit = time.Duration(1<<63 - 1)
		if d <= 0 {
			return 0
		}
		if n > uint64(limit/d) {
			return limit
		}
		return d * time.Duration(n)
	}
	requestBudget := multiply(c.BlockchainHttpRequestTimeout, c.BlockchainHttpMaxRetries)
	const limit = time.Duration(1<<63 - 1)
	if c.BlockchainHttpRequestTimeout > 0 {
		requestBudget += min(c.BlockchainHttpRequestTimeout, limit-requestBudget)
	}
	return max(time.Second, multiply(c.EvmReaderPollingInterval, 3), requestBudget), nil
}
