// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/config/auth"
	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/cartesi/rollups-node/pkg/service"
	"github.com/ethereum/go-ethereum/common"
)

type CreateInfo struct {
	TransactOptsFactory ethutil.TransactOptsFactory
	Config              config.PrtConfig
	Logger              *slog.Logger
	Repository          repository.Repository
	EthClient           EthClientInterface
	AdapterFactory      AdapterFactory
	DeliveryBackend     txsender.Backend
}

type Service struct {
	reportedRivalJoins      map[rivalRoot]map[common.Hash]struct{}             // Owned by the observer.
	rivalJoinWarnings       map[rivalRoot]rivalJoinWarning                     // Owned by the observer.
	protectionNotices       map[int64]map[protectionNoticeKey]protectionNotice // Owned by the observer.
	closedRootJoins         map[int64]closedRootJoin                           // Owned by the observer.
	rootSeals               map[int64]rootSeal                                 // Owned by the observer.
	deployments             deploymentCache
	observationHardWarnedAt time.Time
	childSweepWarnedAt      time.Time // Owned by the observer.
	service.TickServiceTemplate
	delivery            *delivery
	pollInterval        time.Duration
	disputeReadTimeout  time.Duration
	observerFacts       txsender.BlockRef
	receiptDiagnostics  []knownDisputeAttempt
	disputeBranches     [2]disputeBranch // Owned by the publisher.
	hardFailureReason   atomic.Pointer[prtFailure]
	repository          prtRepository
	client              EthClientInterface
	adapterFactory      AdapterFactory
	submissionEnabled   bool
	publicationReady    atomic.Bool
	defaultBlock        DefaultBlock
	txOptsFactory       ethutil.TransactOptsFactory            // Set by Create whenever submission is enabled.
	stagedResults       map[stagedResultKey]stagedResultNotice // Owned by the observer.
	iorWinners          map[int64]iorWinnerIdentity            // Only the current sealed epoch of each observed application.
	disputeWarnings     map[common.Address]struct{}
	zeroStagingWarnings map[int64]struct{}
	observationFailures map[int64]tournamentObservationFailure // Owned only by the observer; Ready does not read it.
}

type prtFailure struct{ err error }

func (s *Service) stopPublication(err error) {
	s.hardFailureReason.CompareAndSwap(nil, &prtFailure{err: err})
}
func (s *Service) publicationStopped() bool { return s.hardFailureReason.Load() != nil }

func (s *Service) publicationFailure() error {
	if reason := s.hardFailureReason.Load(); reason != nil {
		return reason.err
	}
	return fmt.Errorf("%w: PRT protected publication prerequisite failed", txsender.ErrContent)
}

const PrtConfigKey = "prt"

type PersistentConfig = config.PersistentSubmitterConfig

func Create(ctx context.Context, c *CreateInfo) (service.SupervisedService, error) {
	var err error
	if c == nil {
		return nil, errors.New("invalid CreateInfo is nil")
	}
	if err = ctx.Err(); err != nil {
		return nil, err // This returns context.Canceled or context.DeadlineExceeded.
	}
	if c.Repository == nil {
		return nil, fmt.Errorf("repository on prt service Create is nil")
	}

	if c.Config.PrtDisputeReadTimeout <= 0 {
		return nil, fmt.Errorf("%s must be positive", config.PRT_DISPUTE_READ_TIMEOUT)
	}
	s := &Service{pollInterval: c.Config.PrtPollingInterval, disputeReadTimeout: c.Config.PrtDisputeReadTimeout}
	if s.pollInterval <= 0 {
		s.pollInterval = time.Minute
	}
	tickCfg := &service.TickServiceConfigs{
		BaseConfigs: service.BaseConfigs{
			Name:     config.ServicePrt,
			Logger:   c.Logger,
			LogLevel: c.Config.LogLevel,
			LogColor: c.Config.LogColor,
		},
		PollInterval: c.Config.PrtPollingInterval,
	}
	err = service.InitTickServiceTemplate(&s.TickServiceTemplate, tickCfg, s)
	if err != nil {
		return nil, err
	}

	if err := machine.ValidateEmulatorComputationHashLimits(); err != nil {
		return nil, fmt.Errorf("validate PRT emulator computation limits: %w", err)
	}
	if err := machine.ValidateEmulatorMarchID(); err != nil {
		return nil, fmt.Errorf("validate PRT emulator architecture: %w", err)
	}
	identity, err := machine.LinkedEmulatorIdentity()
	if err != nil {
		return nil, fmt.Errorf("read PRT linked emulator identity: %w", err)
	}
	s.Logger.Info("PRT linked emulator identity", "runtime_version", emulator.GetVersion(),
		"marchid", identity.RuntimeMarchID, "uarch_pristine_state_hash", identity.UarchPristineStateHash)

	ethClient := c.EthClient
	if ethClient == nil {
		authOpt, err := config.HTTPAuthorizationOption()
		if err != nil {
			return nil, err
		}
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

	var signer common.Address
	if c.Config.FeatureClaimSubmissionEnabled {
		if c.Config.BlockchainHttpRequestTimeout <= 0 {
			return nil, fmt.Errorf("BlockchainHttpRequestTimeout must be positive")
		}
		s.txOptsFactory = c.TransactOptsFactory
		if s.txOptsFactory == nil {
			s.txOptsFactory, err = auth.GetPrtTransactOptsFactory(ctx, chainID)
		}
		if err != nil {
			return nil, fmt.Errorf("PRT submission is enabled and requires signer configuration "+
				"(CARTESI_PRT_AUTH_*); the standalone node always starts PRT: %w", err)
		}
		signer = s.txOptsFactory.From()
		s.Logger.Info("PRT submitter identity", "address", signer)
	}
	nodeConfig, err := s.setupPersistentConfig(ctx, &c.Config, c.Repository, signer)
	if err != nil {
		return nil, err
	}

	s.client = ethClient
	s.submissionEnabled = nodeConfig.ClaimSubmissionEnabled
	s.defaultBlock = nodeConfig.DefaultBlock
	if s.defaultBlock != DefaultBlock_Finalized {
		s.Logger.Warn("PRT stores provisional observations; reorg rollback is unsupported", "block_policy", s.defaultBlock)
	}

	s.disputeWarnings = map[common.Address]struct{}{}
	s.zeroStagingWarnings = map[int64]struct{}{}
	s.observationFailures = map[int64]tournamentObservationFailure{}

	s.delivery, err = newDelivery(ctx, c, s, nodeConfig, chainID)
	if err != nil {
		return nil, err
	}

	s.Logger.Info("Created", "config", c.Config)

	return s, nil
}

// logErrorUnlessShutdown suppresses shutdown cancellations and ordinary waits.
// Any real failure or expired operation deadline remains visible.
func (s *Service) logErrorUnlessShutdown(ctx context.Context, message string, err error, args ...any) {
	if txsender.ShutdownOnly(ctx, err, repository.ErrTournamentIntervalStale, txsender.ErrLimit) {
		return
	}
	args = append(args, "error", err)
	s.Logger.Error(message, args...)
}

// Serve runs the PRT observer and publisher independently of Claimer.
// Temporary publication failures retain the current transaction for the next pass.
func (s *Service) Serve(ctx context.Context) error {
	if !s.submissionEnabled {
		return s.TickServiceTemplate.Serve(ctx)
	}
	if s.delivery == nil {
		return errors.New("PRT delivery is not initialized")
	}
	if err := s.waitForObserver(ctx); err != nil {
		return err
	}
	s.publicationReady.Store(true)
	defer s.publicationReady.Store(false)
	return s.serveLoops(ctx)
}

// Tick is the observer loop. The publisher runs independently in Serve.
func (s *Service) Tick(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.Canceled) {
			return false, nil
		}
		return false, err
	}
	if s.delivery == nil {
		return false, errors.New("PRT delivery is not initialized")
	}
	s.sweepChildPeriodChunks(ctx)
	// Shutdown can start while maintenance is in progress.
	if ctx.Err() == context.Canceled {
		return false, nil
	}
	err := s.observe(ctx)
	if txsender.ShutdownOnly(ctx, err, repository.ErrTournamentIntervalStale, txsender.ErrLimit, repository.ErrLockTimeout) {
		return false, nil
	}
	if errors.Is(err, txsender.ErrFinality) || errors.Is(err, txsender.ErrContent) {
		if !warningDue(s.observationHardWarnedAt) {
			return false, nil
		}
		s.observationHardWarnedAt = time.Now()
	}
	if errors.Is(err, repository.ErrLockTimeout) &&
		txsender.WaitOnly(err, repository.ErrTournamentIntervalStale, txsender.ErrLimit, repository.ErrLockTimeout) {
		s.Logger.Warn("PRT observation waits for a database lock; retrying at the next tick", "error", err)
		return false, nil
	}
	if deliveryWaitOnly(err) {
		s.logDeliveryWait(err)
		return false, nil
	}
	return false, err
}

// A poll interval bounds the time maintenance can delay observation. Report
// a sweep failure here so the same tick can still observe the chain.
func (s *Service) sweepChildPeriodChunks(ctx context.Context) {
	sweepCtx, cancel := context.WithTimeout(ctx, s.pollInterval)
	defer cancel()
	removed := make(map[int64]int64)
	var sweepErr error
	for {
		if sweepErr = sweepCtx.Err(); sweepErr != nil {
			break
		}
		batch, err := s.repository.SweepChildPeriodChunks(sweepCtx)
		if err != nil || len(batch) == 0 {
			sweepErr = err
			break
		}
		// Each statement commits separately. Keep its progress if a later batch fails.
		for appID, count := range batch {
			removed[appID] += count
		}
	}
	// The default pgx DeadlineContextWatcherHandler sets a socket deadline.
	// For a read that the deadline interrupts, pgx wraps the context error so errors.Is can match it.
	// Warn only when the sweep's own budget expires. With a polling interval above two minutes, the
	// repository's operation limit can expire first. An expired parent deadline or a shutdown that
	// starts after the sweep deadline keeps the error classification.
	budgetExhausted := errors.Is(sweepErr, context.DeadlineExceeded) &&
		errors.Is(sweepCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	var removedChunks int64
	for appID, count := range removed {
		removedChunks += count
		s.Logger.Info("PRT swept terminal child period chunks", "condition", "prt_child_chunks_swept",
			"application_id", appID, "chunks", count)
	}
	switch {
	case sweepErr == nil:
		return
	case budgetExhausted:
		if warningDue(s.childSweepWarnedAt) {
			s.childSweepWarnedAt = time.Now()
			s.Logger.Warn("PRT child chunk sweep will continue at the next tick",
				"condition", "prt_child_chunk_sweep_budget_exhausted", "budget", s.pollInterval, "removed_chunks", removedChunks)
		}
	default:
		s.logErrorUnlessShutdown(ctx, "PRT could not sweep terminal child period chunks",
			sweepErr, "condition", "prt_child_chunk_sweep_failed")
	}
}

// serveLoops waits for both workers before returning from service shutdown.
func (s *Service) serveLoops(ctx context.Context) (err error) {
	var replayDone <-chan struct{}
	if s.delivery.disputeWorker != nil {
		replayDone = s.delivery.disputeWorker.wake
		for _, worker := range s.delivery.disputeWorkers() {
			if worker != nil {
				defer func() { err = errors.Join(err, worker.stop()) }()
			}
		}
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if s.delivery.disputeAttempts != nil {
		receiptsDone := make(chan struct{})
		go func() {
			defer close(receiptsDone)
			s.serveDisputeReceipts(runCtx)
		}()
		defer func() {
			cancel()
			<-receiptsDone
		}()
	}
	observerDone := make(chan error, 1)
	go func() { observerDone <- s.TickServiceTemplate.Serve(runCtx) }()
	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()
	for {
		err := s.delivery.tick(runCtx)
		if deliveryWaitOnly(err) {
			s.logDeliveryWait(err)
		} else if err != nil && !s.publicationStopped() {
			s.delivery.reportPublicationError(runCtx, err)
		}
		select {
		case <-ctx.Done():
			cancel()
			return errors.Join(ctx.Err(), <-observerDone)
		case err := <-observerDone:
			cancel()
			return err
		case <-ticker.C:
		case <-replayDone:
		}
	}
}

func (s *Service) markForeclosedEpochs(
	ctx context.Context, app *Application, mostRecentBlock uint64, admission *repository.DeploymentAssessment,
) error {
	result := repository.ForeclosureResult{
		WaitCause: repository.ForeclosureObservationPolicy,
		Block:     app.ForecloseBlock, TransactionHash: app.ForecloseTransaction,
		InputCoverage: app.LastInputCheckBlock, ConsensusCoverage: app.LastEpochCheckBlock, ApplicationStatus: app.Status,
	}
	if s.defaultBlock == DefaultBlock_Finalized {
		var err error
		result, err = s.repository.MarkForeclosedEpochs(ctx, repository.ForeclosureRequest{
			ApplicationID: app.ID, ObservedBlock: mostRecentBlock, Deployment: admission,
		})
		if err != nil {
			return nameNoUpdateWriter("MarkForeclosedEpochs", err)
		}
	}
	const foreclosureBlockField = "foreclose_block"
	fields := []any{stageApplicationField, app.Name, stageAddressField, app.IApplicationAddress, foreclosureBlockField, result.Block,
		"foreclose_transaction", result.TransactionHash, "application_status", result.ApplicationStatus,
		"observation_policy", s.defaultBlock, "input_coverage", result.InputCoverage,
		"seal_coverage", result.ConsensusCoverage, "observed_head", mostRecentBlock}
	key := protectionNoticeKey{kind: protectionForeclosureWait}
	previous, wasWaiting := s.protectionNotices[app.ID][key]
	if !result.Ready {
		identity := protectionNoticeIdentity{cause: string(result.WaitCause), close: result.Block}
		repeat := result.WaitCause != repository.ForeclosureObservationPolicy
		if (repeat || !wasWaiting || previous.identity != identity) && s.protectionNoticeDue(app.ID, key, identity) {
			s.Logger.Warn("Waiting to classify foreclosed epochs", append(fields, "cause", result.WaitCause)...)
		}
	} else {
		switch {
		case result.Changed > 0:
			s.Logger.Info("Marked unaccepted epochs foreclosed", append(fields, "epochs", result.Changed)...)
		case wasWaiting:
			s.Logger.Info("Foreclosed epoch classification is up to date", fields...)
		}
		delete(s.protectionNotices[app.ID], key)
	}
	return nil
}

func (s *Service) setupPersistentConfig(
	ctx context.Context,
	c *config.PrtConfig,
	repo repository.DeliveryRepository,
	signer common.Address,
) (*PersistentConfig, error) {
	requested := PersistentConfig{
		DefaultBlock: c.BlockchainDefaultBlock, ChainID: c.BlockchainId,
		ClaimSubmissionEnabled: c.FeatureClaimSubmissionEnabled,
		ResolvedSignerAddress:  signer,
	}
	saved, err := repo.RegisterSubmitter(ctx, PrtConfigKey, requested)
	if err != nil {
		return nil, err
	}
	s.Logger.Info("PRT persistent config matches requested config", "config", saved)
	return &saved, nil
}
