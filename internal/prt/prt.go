// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/cartesi/rollups-node/internal/appstatus"
	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
)

type prtRepository interface {
	MarkAssessedPRTCorrupted(context.Context, repository.DeploymentAssessment, string) error
	disputeInputReader
	repository.DeliveryRepository
	StoreDisputeDeploymentVerification(context.Context, repository.DisputeDeploymentVerification) error
	GetDeploymentCompletionState(context.Context, repository.DeploymentIdentity, uint64) (*repository.DeploymentCompletionState, error)
	GetSentryCompletionState(context.Context, repository.DeploymentIdentity, uint64) (*repository.DeploymentCompletionState, error)
	GetApplication(ctx context.Context, address string) (*Application, error)
	ListApplications(ctx context.Context, f repository.ApplicationFilter,
		p repository.Pagination, descending bool) ([]*Application, uint64, error)
	MarkForeclosedEpochs(context.Context, repository.ForeclosureRequest) (repository.ForeclosureResult, error)
	SweepChildPeriodChunks(context.Context) (map[int64]int64, error)
	StoreEpochSubmission(context.Context, int64, uint64, repository.EpochEvent, *repository.DeploymentAssessment) error
	StorePRTChosenResult(context.Context, repository.DeploymentAssessment, uint64,
		repository.EpochEvent, common.Hash, common.Hash) error
	FindRootJoinByCommitment(context.Context, int64, uint64, common.Address,
		common.Hash, common.Hash, uint64) (*repository.EpochEvent, error)
	ListAcceptedPRTSubmissions(context.Context, int64, uint64) ([]repository.EpochSubmission, error)
	ReconcileEpochClaim(context.Context, repository.EpochClaimRequest) (repository.EpochClaimResult, error)

	ListEpochs(ctx context.Context, nameOrAddress string, f repository.EpochFilter,
		p repository.Pagination, descending bool) ([]*Epoch, uint64, error)
	GetEpoch(ctx context.Context, nameOrAddress string, index uint64) (*Epoch, error)
	GetEpochCompletionState(ctx context.Context, nameOrAddress string, index uint64) (*repository.EpochCompletionState, error)
	GetLastNonOpenEpochIndex(ctx context.Context, nameOrAddress string) (*uint64, error)

	GetTournament(ctx context.Context, nameOrAddress string, address string) (*Tournament, error)
	GetMatch(ctx context.Context, nameOrAddress string, epochIndex uint64, tournamentAddress, idHash string) (*Match, error)
	ListTournaments(ctx context.Context, nameOrAddress string, f repository.TournamentFilter,
		p repository.Pagination, descending bool) ([]*Tournament, uint64, error)
	GetCommitment(ctx context.Context, nameOrAddress string, epochIndex uint64,
		tournamentAddress string, commitmentHex string) (*Commitment, error)
	ListCommitments(ctx context.Context, nameOrAddress string, filter repository.CommitmentFilter,
		pagination repository.Pagination, descending bool) ([]*Commitment, uint64, error)
	ListMatches(ctx context.Context, nameOrAddress string, filter repository.MatchFilter,
		pagination repository.Pagination, descending bool) ([]*Match, uint64, error)

	LoadNodeConfigRaw(ctx context.Context, key string) (rawJSON []byte, createdAt, updatedAt time.Time, err error)
}

// EthClientInterface defines the methods we need from ethclient.Client
type EthClientInterface interface {
	SuggestGasPrice(ctx context.Context) (*big.Int, error)
	TransactionReceipt(ctx context.Context, txHash common.Hash) (*types.Receipt, error)
	ChainID(ctx context.Context) (*big.Int, error)
	BlockNumber(ctx context.Context) (uint64, error)
	HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error)
	TransactionByHash(ctx context.Context, hash common.Hash) (*types.Transaction, bool, error)
}

// DefaultAdapterFactory creates adapters using a concrete *ethclient.Client.
type DefaultAdapterFactory struct {
	client *ethclient.Client
}

// NewDefaultAdapterFactory creates a DefaultAdapterFactory.
func NewDefaultAdapterFactory(client *ethclient.Client) *DefaultAdapterFactory {
	return &DefaultAdapterFactory{client: client}
}

func (f *DefaultAdapterFactory) CreateTournamentAdapter(addr common.Address) (TournamentAdapter, error) {
	return NewITournamentAdapter(addr, f.client)
}

func (f *DefaultAdapterFactory) CreateDaveConsensusAdapter(addr common.Address) (DaveConsensusAdapter, error) {
	return NewDaveConsensusAdapter(addr, f.client)
}

func getTournamentObservationEpochs(ctx context.Context, r prtRepository, nameOrAddress string) ([]*Epoch, uint64, error) {
	f := repository.EpochFilter{HasTournament: new(true)}
	return r.ListEpochs(ctx, nameOrAddress, f, repository.Pagination{}, false)
}

// getDefaultBlockNumber selects the block used for stored chain state. Live
// transaction checks use a separate latest block and cannot advance this view.
func (s *Service) getDefaultBlockNumber(ctx context.Context) (uint64, error) {
	header, err := s.getDefaultBlockHeader(ctx)
	if err != nil {
		return 0, err
	}
	return header.Number.Uint64(), nil
}

func (s *Service) getDefaultBlockHeader(ctx context.Context) (*types.Header, error) {
	var tag rpc.BlockNumber
	switch s.defaultBlock {
	case DefaultBlock_Pending:
		tag = rpc.PendingBlockNumber
	case DefaultBlock_Latest:
		tag = rpc.LatestBlockNumber
	case DefaultBlock_Finalized:
		tag = rpc.FinalizedBlockNumber
	case DefaultBlock_Safe:
		tag = rpc.SafeBlockNumber
	default:
		return nil, fmt.Errorf("default block %v not supported", s.defaultBlock)
	}
	header, err := s.client.HeaderByNumber(ctx, big.NewInt(tag.Int64()))
	if err != nil {
		return nil, fmt.Errorf("fetching %s block header: %w", tag, err)
	}
	if header == nil || header.Number == nil || !header.Number.IsUint64() {
		return nil, fmt.Errorf("returned %s block header is invalid", tag)
	}
	return header, nil
}

func getAllSubTournaments(
	ctx context.Context,
	r prtRepository,
	nameOrAddress string,
	epochIndex uint64,
	tournamentAddress *common.Address,
	level TournamentLevel,
) ([]*Tournament, uint64, error) {
	f := repository.TournamentFilter{EpochIndex: &epochIndex, ParentTournamentAddress: tournamentAddress, Level: (*uint64)(&level)}
	return r.ListTournaments(ctx, nameOrAddress, f, repository.Pagination{}, false)
}

type assessedStatusWriter struct {
	repository prtRepository
	assessment repository.DeploymentAssessment
}

func (w assessedStatusWriter) UpdateApplicationStatus(
	ctx context.Context, _ int64, _ ApplicationStatus, reason *string,
) error {
	return nameNoUpdateWriter("MarkAssessedPRTCorrupted", w.repository.MarkAssessedPRTCorrupted(ctx, w.assessment, *reason))
}

func (s *Service) setAssessedApplicationCorrupted(ctx context.Context, app *Application,
	admission *repository.DeploymentAssessment, reason string, args ...any,
) error {
	if admission == nil {
		return nameNoUpdateWriter("MarkAssessedPRTCorrupted", repository.ErrNoUpdate)
	}
	message := fmt.Sprintf(reason, args...)
	err := appstatus.RecordCorruption(ctx, s.Logger, assessedStatusWriter{s.repository, *admission}, app, message)
	if err == nil {
		prtprotection.ReportStop(ctx, s.Logger, s.repository, app, 0, errors.New(message))
	}
	return errors.Join(err, errors.New(message))
}

func (s *Service) readTournament(
	ctx context.Context, app *Application, epoch *Epoch, level TournamentLevel, parentMatchIDHash *common.Hash,
	parentTournamentAddress *common.Address, address common.Address, adapter TournamentAdapter, levelCount, block uint64,
) (*Tournament, error) {
	t, err := s.readTournamentProjection(ctx, app, epoch, level, parentMatchIDHash, parentTournamentAddress, address,
		adapter, levelCount, block)
	if err != nil {
		return nil, err
	}
	s.warnIfDisputeActive(app, epoch.Index, t)
	if t.Snapshot.FinishedAtBlock == 0 {
		s.Logger.Info("Found open tournament", "level", level, "application", app.Name,
			"epoch", epoch.Index, "tournament_address", t.Address.String())
	}
	return t, nil
}

func (s *Service) readTournamentProjection(
	ctx context.Context,
	app *Application,
	epoch *Epoch,
	level TournamentLevel,
	parentMatchIDHash *common.Hash,
	parentTournamentAddress *common.Address,
	tournamentAddress common.Address,
	adapter TournamentAdapter,
	levelCount uint64,
	mostRecentBlock uint64,
) (*Tournament, error) {
	callOpts := pinnedCallOpts(ctx, mostRecentBlock)
	descriptor, err := adapter.Descriptor(callOpts)
	if err != nil {
		s.logErrorUnlessShutdown(ctx, "failed to fetch tournament descriptor", err, "level", level, "application", app.Name,
			"epoch", epoch.Index, "tournament_address", tournamentAddress.String())
		return nil, err
	}
	if err := validateTournamentDescriptor(descriptor, level, levelCount); err != nil {
		return nil, fmt.Errorf("tournament %s: %w", tournamentAddress, err)
	}
	if descriptor.StartInstant > mostRecentBlock {
		return nil, fmt.Errorf("tournament %s starts at block %d after observed block %d",
			tournamentAddress, descriptor.StartInstant, mostRecentBlock)
	}
	baseCycle, err := Uint256FromBig(descriptor.BaseCycle)
	if err != nil {
		return nil, fmt.Errorf("tournament %s base cycle: %w", tournamentAddress, err)
	}

	t := &Tournament{
		ApplicationID:           app.ID,
		EpochIndex:              epoch.Index,
		Address:                 tournamentAddress,
		ParentMatchIDHash:       parentMatchIDHash,
		ParentTournamentAddress: parentTournamentAddress,
		MaxLevel:                levelCount,
		Level:                   descriptor.Level,
		Log2Step:                descriptor.Log2Stride,
		Height:                  descriptor.Height,
		InitialHash:             descriptor.InitialHash,
		BaseCycle:               baseCycle,
		Kind:                    descriptor.Kind,
		StartInstant:            descriptor.StartInstant,
		Allowance:               descriptor.Allowance,
	}
	bond, err := adapter.BondValue(callOpts)
	if err != nil {
		return nil, fmt.Errorf("reading tournament bond: %w", err)
	}
	t.BondValue, err = Uint256FromBig(bond)
	if err != nil {
		return nil, fmt.Errorf("tournament %s bond: %w", tournamentAddress, err)
	}
	if t.BondValue.ToBig().Sign() == 0 {
		return nil, fmt.Errorf("tournament %s has zero bond", tournamentAddress)
	}
	if err := s.updateTournamentStanding(ctx, app, epoch, level, adapter, t, mostRecentBlock); err != nil {
		return nil, err
	}
	return t, nil
}

func (s *Service) logFailedRootTournament(app *Application, tournament *Tournament, head uint64) {
	if !app.Enabled || app.IsForeclosed() || !isRootTournament(tournament) ||
		tournament.Snapshot.Standing != TournamentStandingRootFailed ||
		!s.tournamentObservationComplete(tournament, tournament.Snapshot.AsOfBlock, head) {
		return
	}
	key := protectionNoticeKey{kind: protectionFailedRoot, root: tournament.Address}
	identity := protectionNoticeIdentity{epoch: tournament.EpochIndex, close: tournament.Snapshot.FinishedAtBlock}
	if !s.protectionNoticeDue(app.ID, key, identity) {
		return
	}
	s.Logger.Error("Root tournament finished without a winner; consensus cannot advance. "+
		"If a guardian is configured, ask the guardian now to confirm the failure and call IApplication.foreclose(). "+
		"New inputs and portal deposits can still be accepted until foreclosure. "+
		"No protocol deadline applies to this call.",
		"condition", "prt_root_no_winner", "finished_at_block", tournament.Snapshot.FinishedAtBlock, "observation_block", head,
		"application", app.Name, "address", app.IApplicationAddress,
		"epoch_index", tournament.EpochIndex, "tournament", tournament.Address)
}

func validateTournamentDescriptor(descriptor TournamentDescriptor, expectedLevel TournamentLevel, levelCount uint64) error {
	if levelCount == 0 {
		return errors.New("tournament level count is zero")
	}
	if descriptor.BaseCycle == nil || descriptor.BaseCycle.Sign() < 0 {
		return errors.New("tournament descriptor has invalid base cycle")
	}
	if descriptor.Level != uint64(expectedLevel) {
		return fmt.Errorf("tournament descriptor level %d does not match expected level %d",
			descriptor.Level, expectedLevel)
	}
	if descriptor.Level >= levelCount {
		return fmt.Errorf("tournament descriptor level %d is outside level count %d",
			descriptor.Level, levelCount)
	}
	if descriptor.Kind != TournamentKindLeaf && descriptor.Kind != TournamentKindNonLeaf {
		return fmt.Errorf("tournament descriptor has unknown kind %s", descriptor.Kind)
	}
	expectedKind := TournamentKindNonLeaf
	if descriptor.Level+1 == levelCount {
		expectedKind = TournamentKindLeaf
	}
	if descriptor.Kind != expectedKind {
		return fmt.Errorf("tournament descriptor level %d has kind %s, expected %s",
			descriptor.Level, descriptor.Kind, expectedKind)
	}
	return nil
}

func validateTournamentStanding(standing TournamentStanding, mostRecentBlock uint64) error {
	switch standing.State {
	case TournamentStandingMatchesActive, TournamentStandingAwaitingClosure,
		TournamentStandingRootWinner, TournamentStandingRootFailed, TournamentStandingInnerWinner,
		TournamentStandingInnerEliminableNoWinner, TournamentStandingInnerEliminableWinnerExpired:
	default:
		return fmt.Errorf("tournament has unknown standing %s", standing.State)
	}
	if isTerminalTournamentStanding(standing.State) {
		if standing.FinishedAt == 0 {
			return errors.New("terminal tournament has zero finished block")
		}
		if standing.FinishedAt > mostRecentBlock {
			return fmt.Errorf("tournament finished at block %d after observed block %d",
				standing.FinishedAt, mostRecentBlock)
		}
	}
	return nil
}

func isTerminalTournamentStanding(state TournamentStandingState) bool {
	switch state {
	case TournamentStandingRootWinner, TournamentStandingRootFailed, TournamentStandingInnerWinner,
		TournamentStandingInnerEliminableNoWinner, TournamentStandingInnerEliminableWinnerExpired:
		return true
	case TournamentStandingMatchesActive, TournamentStandingAwaitingClosure:
		return false
	default:
		return false
	}
}

func (s *Service) refreshTournament(
	ctx context.Context, app *Application, epoch *Epoch, level TournamentLevel,
	adapter TournamentAdapter, t *Tournament, mostRecentBlock uint64,
) error {
	if err := s.refreshTournamentProjection(ctx, app, epoch, level, adapter, t, mostRecentBlock); err != nil {
		return err
	}
	s.warnIfDisputeActive(app, epoch.Index, t)
	return nil
}

func (s *Service) warnIfDisputeActive(app *Application, epoch uint64, t *Tournament) {
	if t.Snapshot.Standing != TournamentStandingMatchesActive {
		return
	}
	snapshot := s.deployments.capture(deploymentIdentity(app)).snapshot
	if !s.submissionEnabled || snapshot.State == deploymentMismatch {
		s.warnUnsupportedDispute(app, epoch, t)
		return
	}
	if !deploymentAllowsVerdict(snapshot.State) || uint64(len(snapshot.Evidence.Rows)) != TournamentLevelCount {
		return
	}
	layout, err := app.PRTLayout()
	if err == nil && !matchesStoredTournament(snapshot, layout, t.Level, t) {
		s.warnUnsupportedDispute(app, epoch, t)
	}
}

func (s *Service) refreshTournamentProjection(
	ctx context.Context,
	app *Application,
	epoch *Epoch,
	level TournamentLevel,
	adapter TournamentAdapter,
	t *Tournament,
	mostRecentBlock uint64,
) error {
	callOpts := pinnedCallOpts(ctx, mostRecentBlock)

	descriptor, err := adapter.Descriptor(callOpts)
	if err != nil {
		s.logErrorUnlessShutdown(ctx, "failed to fetch tournament descriptor", err, "level", level, "application", app.Name,
			"epoch", epoch.Index, "tournament_address", t.Address.String())
		return err
	}
	if err := validateTournamentDescriptor(descriptor, level, t.MaxLevel); err != nil {
		return fmt.Errorf("tournament %s: %w", t.Address, err)
	}
	if t.Level != descriptor.Level || t.Log2Step != descriptor.Log2Stride || t.Height != descriptor.Height {
		return fmt.Errorf("tournament %s descriptor does not match stored geometry", t.Address)
	}
	if t.InitialHash != descriptor.InitialHash || descriptor.BaseCycle == nil || t.BaseCycle.ToBig().Cmp(descriptor.BaseCycle) != 0 ||
		t.Kind != descriptor.Kind || t.StartInstant != descriptor.StartInstant || t.Allowance != descriptor.Allowance {
		return fmt.Errorf("tournament %s descriptor does not match stored configuration", t.Address)
	}
	return s.updateTournamentStanding(ctx, app, epoch, level, adapter, t, mostRecentBlock)
}

// updateTournamentStanding applies the current chain view. A prior winner can
// expire, so a finished tournament must still be refreshed.
func (s *Service) updateTournamentStanding(
	ctx context.Context,
	app *Application,
	epoch *Epoch,
	level TournamentLevel,
	adapter TournamentAdapter,
	t *Tournament,
	mostRecentBlock uint64,
) error {
	callOpts := pinnedCallOpts(ctx, mostRecentBlock)
	standing, err := adapter.Standing(callOpts)
	if err != nil {
		s.logErrorUnlessShutdown(ctx, "failed to fetch tournament standing", err, "level", level, "application", app.Name,
			"epoch", epoch.Index, "tournament_address", t.Address.String())
		return err
	}
	if err := validateTournamentStanding(standing, mostRecentBlock); err != nil {
		return fmt.Errorf("tournament %s: %w", t.Address, err)
	}
	snapshot := TournamentSnapshot{
		AsOfBlock: mostRecentBlock, Standing: standing.State, AcceptsJoins: standing.AcceptsJoins,
		FinishedAtBlock: standing.FinishedAt,
	}
	if standing.HasCandidate {
		snapshot.Candidate = new(standing.Candidate)
	}
	if standing.State == TournamentStandingRootWinner || standing.State == TournamentStandingInnerWinner {
		snapshot.WinnerCommitment = new(standing.Candidate)
		snapshot.FinalStateHash = new(standing.FinalState)
	}
	if standing.State == TournamentStandingInnerWinner {
		snapshot.ParentCommitment = new(standing.ParentCommitment)
		snapshot.WinnerExpiresAt = standing.WinnerExpiresAt
	}
	if level != RootLevel {
		result, err := adapter.InnerResult(callOpts)
		if err != nil {
			s.logErrorUnlessShutdown(ctx, "failed to fetch inner tournament result", err,
				"application", app.Name, "tournament", t.Address)
			return err
		}
		snapshot.InnerResult = &TournamentInnerResult{Disposition: result.Disposition}
		switch result.Disposition {
		case InnerTournamentWinner:
			snapshot.InnerResult.ParentCommitment = new(result.ParentCommitment)
			snapshot.InnerResult.PausedAllowance = result.PausedAllowance
		case InnerTournamentUnsettled, InnerTournamentEliminable:
		default:
			return fmt.Errorf("tournament %s has unknown inner disposition %s", t.Address, result.Disposition)
		}
	}
	recovery, err := adapter.BondRecovery(callOpts)
	if err != nil {
		s.logErrorUnlessShutdown(ctx, "failed to fetch tournament bond recovery", err,
			"application", app.Name, "tournament", t.Address)
		return err
	}
	snapshot.BondRecovery.Disposition = recovery.Disposition
	switch recovery.Disposition {
	case BondDispositionRecoverable:
		payment, err := Uint256FromBig(recovery.Payment)
		if err != nil {
			return fmt.Errorf("tournament %s bond payment: %w", t.Address, err)
		}
		snapshot.BondRecovery.Claimer = new(recovery.Claimer)
		snapshot.BondRecovery.Payment = &payment
	case BondDispositionTournamentRunning, BondDispositionNoWinner, BondDispositionRecovered:
	default:
		return fmt.Errorf("tournament %s has unknown bond disposition %s", t.Address, recovery.Disposition)
	}
	t.Snapshot = snapshot
	return nil
}

func nameNoUpdateWriter(writer string, err error) error {
	if errors.Is(err, repository.ErrNoUpdate) {
		return fmt.Errorf("%s: %w", writer, err)
	}
	return err
}

const (
	reconcileEpochClaimWriter  = "ReconcileEpochClaim"
	storeEpochSubmissionWriter = "StoreEpochSubmission"
	storePRTChosenResultWriter = "StorePRTChosenResult"
)

// epochAdmissionWait is a derived epoch write that the database refused: the
// application was disabled, became FAILED or CORRUPTED, or lost its deployment
// admission after this pass read it. The next pass reads the application again.
type epochAdmissionWait struct {
	writer string
	epoch  uint64
}

func (err *epochAdmissionWait) Error() string {
	return fmt.Sprintf("%s: deployment admission refused for epoch %d", err.writer, err.epoch)
}

func (err *epochAdmissionWait) Unwrap() error { return txsender.ErrInconclusive }

func observerWriteRefused(err error) bool {
	return errors.Is(err, repository.ErrNoUpdate) && !invalidObservation(err) && txsender.WaitOnly(err, repository.ErrNoUpdate)
}

func epochWriteError(writer string, index uint64, err error) error {
	if observerWriteRefused(err) {
		return &epochAdmissionWait{writer: writer, epoch: index}
	}
	return nameNoUpdateWriter(writer, err)
}

// reconcileAcceptedEpochs compares observed results in epoch order.
func (s *Service) reconcileAcceptedEpochs(
	ctx context.Context, app *Application, epochs []*Epoch, consensus DaveConsensusAdapter, mostRecentBlock uint64, backfillRoot bool,
) error {
	deployment := s.deployments.capture(deploymentIdentity(app)).snapshot
	if deployment.Admission == nil || !deploymentAllowsVerdict(deployment.State) {
		return nil
	}
	var errs error
	var missingAcceptedSubmission bool
	for _, epoch := range epochs {
		if err := ctx.Err(); err != nil {
			return errors.Join(errs, err)
		}
		err := s.compareObservedEpoch(ctx, app, epoch, consensus, deployment, mostRecentBlock, backfillRoot)
		if errors.Is(err, repository.ErrEpochEvidenceConflict) {
			return errors.Join(errs, err,
				s.setAssessedApplicationCorrupted(ctx, app, deployment.Admission,
					"epoch %d result evidence conflicts: %v", epoch.Index, err))
		}
		errs = errors.Join(errs, err)
		if _, wait := errors.AsType[*epochAdmissionWait](err); wait || invalidObservation(err) {
			return errs
		}
		if epoch != nil && epoch.Status == EpochStatus_ClaimAccepted &&
			epoch.SubmittedAtBlock == nil && epoch.LastBlock <= mostRecentBlock {
			missingAcceptedSubmission = true
		}
	}
	if !missingAcceptedSubmission {
		return errs
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(errs, err)
	}
	return errors.Join(errs, s.recoverAcceptedSubmissions(ctx, app, deployment, mostRecentBlock))
}

// recoverAcceptedSubmissions fills locators without reopening accepted verdicts.
func (s *Service) recoverAcceptedSubmissions(
	ctx context.Context, app *Application, deployment deploymentSnapshot, head uint64,
) error {
	admission := deployment.Admission
	submissions, err := s.repository.ListAcceptedPRTSubmissions(ctx, app.ID, head)
	if errors.Is(err, repository.ErrEpochEvidenceConflict) {
		return errors.Join(err, s.setAssessedApplicationCorrupted(ctx, app, admission, "Dave submission evidence conflicts: %v", err))
	}
	if err != nil {
		return err
	}
	var errs error
	for _, submission := range submissions {
		if err := ctx.Err(); err != nil {
			return errors.Join(errs, err)
		}
		err := s.repository.StoreEpochSubmission(ctx, app.ID, submission.Index, submission.Event, admission)
		errs = errors.Join(errs, epochWriteError(storeEpochSubmissionWriter, submission.Index, err))
		if errors.Is(err, repository.ErrEpochEvidenceConflict) {
			return errors.Join(errs,
				s.setAssessedApplicationCorrupted(ctx, app, admission, "epoch %d submission evidence conflicts: %v", submission.Index, err))
		}
		if errors.Is(err, repository.ErrNoUpdate) || invalidObservation(err) {
			break
		}
		if err == nil && s.submissionEnabled {
			// Like compareObservedEpoch, this loop stores the locator of the root join of the local
			// commitment one time, so it also logs the clock use.
			epoch, loadErr := s.repository.GetEpoch(ctx, app.IApplicationAddress.Hex(), submission.Index)
			if loadErr != nil || epoch == nil {
				errs = errors.Join(errs, loadErr, fmt.Errorf("missing epoch %d for its root join clock use", submission.Index))
			} else {
				s.logRootJoinClock(ctx, app, epoch, submission.Event, deployment)
			}
		}
	}
	return errs
}

func (s *Service) compareObservedEpoch(
	ctx context.Context, app *Application, epoch *Epoch, consensus DaveConsensusAdapter,
	deployment deploymentSnapshot, head uint64, backfillRoot bool,
) error {
	if epoch == nil || epoch.TournamentAddress == nil || epoch.LastBlock > head {
		return nil
	}
	if epoch.CalculatedOutputsRoot != nil {
		s.reportAcceptedDifferentStoppedResult(app, epoch, head, nil)
	}
	if epoch.Status == EpochStatus_ClaimAccepted || epoch.Status == EpochStatus_ClaimLost && epoch.SubmittedAtBlock != nil &&
		(epoch.AcceptedAtBlock == nil || epoch.ChainOutputsRoot != nil) ||
		epoch.CalculatedOutputsRoot == nil && (epoch.AcceptedAtBlock == nil || epoch.ChainOutputsRoot != nil) {
		return nil
	}
	if epoch.CalculatedOutputsRoot != nil &&
		(epoch.MachineHash == nil || epoch.TxBufferDataBlock == nil || epoch.Commitment == nil) {
		return fmt.Errorf("%w: epoch %d has an incomplete local result", repository.ErrEpochEvidenceConflict, epoch.Index)
	}
	admission := deployment.Admission
	resultErr := s.observeEpochAcceptance(ctx, app, epoch, consensus, admission, head, backfillRoot)
	_, waiting := errors.AsType[*epochAdmissionWait](resultErr)
	if epoch.CalculatedOutputsRoot == nil || epoch.Status == EpochStatus_ClaimAccepted || epoch.SubmittedAtBlock != nil ||
		waiting || invalidObservation(resultErr) || errors.Is(resultErr, repository.ErrEpochEvidenceConflict) ||
		errors.Is(resultErr, repository.ErrNoUpdate) || ctx.Err() != nil {
		return errors.Join(resultErr, ctx.Err())
	}
	// A transient acceptance read failure does not invalidate a covered root join.
	// The exact join can be observed before the root has a winner.
	submission, err := s.repository.FindRootJoinByCommitment(ctx, app.ID, epoch.Index,
		*epoch.TournamentAddress, *epoch.Commitment, *epoch.MachineHash, head)
	if err != nil || submission == nil {
		return errors.Join(resultErr, err)
	}
	err = s.repository.StoreEpochSubmission(ctx, app.ID, epoch.Index, *submission, admission)
	if err == nil {
		s.logRootJoinClock(ctx, app, epoch, *submission, deployment)
	}
	return errors.Join(resultErr, epochWriteError(storeEpochSubmissionWriter, epoch.Index, err))
}

func (s *Service) observeEpochAcceptance(
	ctx context.Context, app *Application, epoch *Epoch, consensus DaveConsensusAdapter,
	admission *repository.DeploymentAssessment, head uint64, backfillRoot bool,
) error {
	// A root verdict must survive a transient failure to read the successor.
	if epoch.CalculatedOutputsRoot != nil {
		if err := s.commitObservedPRTVerdict(ctx, app, epoch, consensus, admission, head, nil, backfillRoot, nil); err != nil {
			return err
		}
	}
	var acceptanceLog *types.Log
	// The stage can already provide both hashes. A nonterminal epoch still
	// needs the successor seal to prove that this is the accepted pair.
	if epoch.AcceptedAtBlock != nil && *epoch.AcceptedAtBlock <= head &&
		(epoch.ChainOutputsRoot == nil || epoch.Status != EpochStatus_ClaimLost) {
		event, err := s.readEpochAcceptance(ctx, app, epoch, consensus, head)
		if err != nil {
			return err
		}
		if event != nil {
			acceptance := repository.EpochEvent{Block: event.Raw.BlockNumber, TransactionHash: event.Raw.TxHash}
			machine, outputs := common.Hash(event.InitialMachineStateHash), common.Hash(event.OutputsMerkleRoot)
			if err := s.repository.StorePRTChosenResult(ctx, *admission, epoch.Index,
				acceptance, machine, outputs); err != nil {
				return epochWriteError(storePRTChosenResultWriter, epoch.Index, err)
			}
			epoch.ChainMachineHash, epoch.ChainOutputsRoot = &machine, &outputs
			acceptanceLog = &event.Raw
		}
	}
	if epoch.CalculatedOutputsRoot == nil {
		return nil
	}
	if acceptanceLog != nil {
		s.reportAcceptedDifferentStoppedResult(app, epoch, head, acceptanceLog)
		if epoch.Status == EpochStatus_ClaimLost {
			s.reportDivergentAcceptanceIOR(app, epoch, acceptanceLog)
		}
		if err := s.commitObservedPRTVerdict(ctx, app, epoch, consensus, admission, head, acceptanceLog, backfillRoot, nil); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) commitObservedPRTVerdict(ctx context.Context, app *Application, epoch *Epoch,
	consensus DaveConsensusAdapter, admission *repository.DeploymentAssessment, head uint64, acceptanceLog *types.Log, backfillRoot bool,
	stage *repository.PRTEpochStage,
) error {
	request := repository.EpochClaimRequest{
		ApplicationID: app.ID, Index: epoch.Index, ObservedBlock: head, BackfillRoot: backfillRoot, PRTStage: stage,
		Deployment: admission,
	}
	if acceptanceLog != nil {
		request.PRTAcceptance = &repository.EpochEvent{Block: acceptanceLog.BlockNumber, TransactionHash: acceptanceLog.TxHash}
	}
	result, err := s.repository.ReconcileEpochClaim(ctx, request)
	if err != nil || !result.Changed {
		return epochWriteError(reconcileEpochClaimWriter, epoch.Index, err)
	}
	epoch.Status = result.Status
	var viewErr error
	if result.Status == EpochStatus_ClaimLost {
		reason := result.Reason
		var acceptedAt any
		if epoch.AcceptedAtBlock != nil {
			acceptedAt = *epoch.AcceptedAtBlock
		}
		attrs := []any{"condition", "epoch_claim_lost", stageApplicationField, app.Name,
			"epoch_index", epoch.Index, "root", epoch.TournamentAddress, "reason", reason, "observation_block", head,
			"accepted_at_block", acceptedAt, "accepted_transaction", epoch.AcceptedTransactionHash}
		at := s.observerFacts
		if at.Number == head && at.Hash != (common.Hash{}) {
			snapshot, err := readDaveConsensusSnapshot(withLiveBlock(ctx, at.Number, at.Hash), consensus, at.Number)
			if err == nil {
				err = s.validateObservationBlock(ctx, at)
				if invalidObservation(err) {
					viewErr = err
				}
			}
			if err == nil && matchesCurrentSeal(epoch, snapshot.sealed) && snapshot.sealed.IsTournamentResultStaged {
				stage := snapshot.sealed.StagingBlockNumber
				eligible := new(big.Int).Add(new(big.Int).SetUint64(stage), new(big.Int).SetUint64(app.ClaimStagingPeriod))
				attrs = append(attrs, "staged_at_block", stage, "acceptance_from_contract_block", eligible.String(),
					"sentries_agree", snapshot.accept.DoAllSentriesAgreeWithStagedTournamentResult)
			} else {
				attrs = append(attrs, "acceptance_clock_available", false, "acceptance_clock_error", err)
			}
		}
		s.Logger.Error("Observed a different Dave result", attrs...)
		if result.ApplicationDiverged {
			app.Status = ApplicationStatus_Diverged
			prtprotection.ReportStop(ctx, s.Logger, s.repository, app, 0, errors.New(reason))
		}
	}
	if acceptanceLog == nil && epoch.AcceptedAtBlock != nil && epoch.AcceptedTransactionHash != nil && *epoch.AcceptedAtBlock <= head {
		acceptanceLog = &types.Log{BlockNumber: *epoch.AcceptedAtBlock, TxHash: *epoch.AcceptedTransactionHash}
	}
	if acceptanceLog == nil {
		return viewErr
	}
	switch result.Status {
	case EpochStatus_ClaimAccepted:
		s.reportAcceptedIOR(app, epoch, acceptanceLog)
	case EpochStatus_ClaimLost:
		s.reportDivergentAcceptanceIOR(app, epoch, acceptanceLog)
	case EpochStatus_Open, EpochStatus_Closed, EpochStatus_InputsProcessed,
		EpochStatus_ClaimComputed, EpochStatus_ClaimSubmitted, EpochStatus_ClaimWon, EpochStatus_ClaimStaged, EpochStatus_ClaimNoWinner:
	}
	return viewErr
}

// gatherTournamentData reads one tournament and only newly discovered
// descendants. Already stored children receive their own independent turn.
func (s *Service) gatherTournamentData(
	ctx context.Context, app *Application, epoch *Epoch, level TournamentLevel,
	parentMatchIDHash *common.Hash, parentTournamentAddress *common.Address,
	tournamentAddress common.Address, levelCount, mostRecentBlock uint64, creation *TournamentCreation, parent *Match,
) ([]*repository.TournamentEventBatch, error) {
	t, err := s.repository.GetTournament(ctx, app.IApplicationAddress.Hex(), tournamentAddress.Hex())
	if err != nil {
		s.logErrorUnlessShutdown(ctx, "failed to load tournament from database", err, "level", level, "application", app.Name,
			"epoch", epoch.Index, "tournament_address", tournamentAddress.String())
		return nil, err
	}
	created := t == nil
	var previous *tournamentPrefix
	if !created {
		if t.MaxLevel != levelCount || t.Level != uint64(level) {
			return nil, fmt.Errorf("tournament %s database geometry does not match observed hierarchy", tournamentAddress)
		}
		if t.Snapshot.AsOfBlock >= mostRecentBlock || s.tournamentObservationComplete(t, t.Snapshot.AsOfBlock, mostRecentBlock) {
			return nil, nil
		}
		// The observer captured this snapshot before refresh. Its recovery
		// event and cursor were committed with the snapshot in one interval.
		previous = &tournamentPrefix{
			through: t.Snapshot.AsOfBlock, bondRecovered: t.Snapshot.BondRecovery.Disposition == BondDispositionRecovered,
		}
	}
	adapter, err := s.adapterFactory.CreateTournamentAdapter(tournamentAddress)
	if err != nil {
		s.Logger.Error("failed to create tournament adapter", "level", level, "application", app.Name,
			"epoch", epoch.Index, "tournament_address", tournamentAddress.String(), "error", err)
		return nil, err
	}
	if created {
		t, err = s.readTournament(ctx, app, epoch, level,
			parentMatchIDHash, parentTournamentAddress, tournamentAddress, adapter, levelCount, mostRecentBlock)
		if err != nil {
			s.logErrorUnlessShutdown(ctx, "failed to create new tournament", err,
				"level", level, "application", app.Name,
				"epoch", epoch.Index, "tournament_address", tournamentAddress.String())
			return nil, err
		}
	}
	if created {
		if level == RootLevel && t.StartInstant != epoch.LastBlock {
			return nil, fmt.Errorf("root creation start does not match observed epoch seal block")
		}
		if level != RootLevel {
			if err := applyTournamentCreationEvent(t, creation); err != nil {
				return nil, err
			}
			t.ContestedFinalStateOne, t.ContestedFinalStateTwo = creation.ContestedFinalStateOne, creation.ContestedFinalStateTwo
		}
	}
	if !created {
		// Do not mutate a repository-owned projection before the window commits.
		projection := *t
		t = &projection
		previousFinish := t.Snapshot.FinishedAtBlock
		err = s.refreshTournament(ctx, app, epoch, level, adapter, t, mostRecentBlock)
		if err != nil {
			s.logErrorUnlessShutdown(ctx, "failed to check if tournament was finished", err, "level", level, "application", app.Name,
				"epoch", epoch.Index, "tournament_address", tournamentAddress.String())
			return nil, err
		}
		if previousFinish == 0 && t.Snapshot.FinishedAtBlock != 0 {
			s.Logger.Info("Found finished tournament", "level", level, "application", app.Name,
				"epoch", epoch.Index, "tournament_address", t.Address.String())
		}
	}

	events, err := s.readTournamentWindow(ctx, t, adapter, previous)
	if err != nil {
		return nil, err
	}
	batch, err := s.tournamentEventBatch(ctx, app, epoch, t, adapter, events, mostRecentBlock, parent)
	if err != nil {
		return nil, fmt.Errorf("projecting tournament %s events: %w", tournamentAddress, err)
	}
	children, err := s.gatherInnerTournamentData(ctx, app, epoch, batch, events, mostRecentBlock)
	if err != nil {
		return nil, err
	}
	return append([]*repository.TournamentEventBatch{batch}, children...), nil
}

// tournamentPrefix contains the committed evidence before the RPC window.
type tournamentPrefix struct {
	through       uint64
	bondRecovered bool
}

// readTournamentWindow authenticates the count delta from the last complete
// observation. A first observation includes the clone's entire history.
func (s *Service) readTournamentWindow(
	ctx context.Context, t *Tournament, adapter TournamentAdapter, previous *tournamentPrefix,
) (*TournamentEvents, error) {
	nextSearchBlock := t.StartInstant
	if previous != nil {
		if previous.through == math.MaxUint64 {
			return nil, errors.New("tournament cursor overflow")
		}
		nextSearchBlock = max(t.StartInstant, previous.through+1)
	}

	endBlock := t.Snapshot.AsOfBlock
	bondWasRecovered := previous != nil && previous.bondRecovered
	previousCounts := zeroStructuralEventCounts()
	if previous != nil && nextSearchBlock > t.StartInstant {
		// Committed events supply the seed without a historical cursor read.
		// Changed counters still need state within the unread interval.
		counts, countErr := s.repository.GetTournamentEventCounts(ctx, t.ApplicationID, t.EpochIndex, t.Address, previous.through)
		if countErr != nil {
			return nil, fmt.Errorf("reading committed tournament event counts: %w", countErr)
		}
		if err := validateStoredStandingCount(counts); err != nil {
			return nil, err
		}
		previousCounts = structuralEventCounts(counts)
	}
	currentCounts, err := adapter.StructuralEventCounts(pinnedCallOpts(ctx, endBlock))
	if err != nil {
		return nil, fmt.Errorf("reading current tournament event counts: %w", err)
	}

	events := &TournamentEvents{}
	if nextSearchBlock <= endBlock {
		s.Logger.Debug("Searching for tournament events", "level", t.Level, "application_id", t.ApplicationID,
			"epoch", t.EpochIndex, "tournament_address", t.Address,
			"next_search_block", nextSearchBlock, "end_block", endBlock)
		events, err = adapter.RetrieveAllEvents(ctx, TournamentEventQuery{
			Start: nextSearchBlock, End: endBlock, Previous: previousCounts, Current: currentCounts,
			FindRecovery: !bondWasRecovered &&
				t.Snapshot.BondRecovery.Disposition == BondDispositionRecovered,
		})
		if err != nil {
			return nil, fmt.Errorf("retrieving tournament %s events: %w", t.Address, err)
		}
		if events == nil {
			return nil, fmt.Errorf("tournament %s returned nil events", t.Address)
		}
	}

	s.Logger.Debug("Retrieved events for tournament", "level", t.Level, "address", t.Address,
		"epoch", t.EpochIndex,
		"commitmentJoined", len(events.CommitmentJoined),
		"matchCreated", len(events.MatchCreated),
		"matchAdvanced", len(events.MatchAdvanced),
		"matchDeleted", len(events.MatchDeleted),
		"newInnerTournament", len(events.NewInnerTournament))

	if err := validateTournamentEventCounts(previousCounts, currentCounts, events); err != nil {
		return nil, fmt.Errorf("tournament %s: %w", t.Address, err)
	}
	if err := validateTournamentFinancialEvents(bondWasRecovered, t.Snapshot.BondRecovery.Disposition, events); err != nil {
		return nil, fmt.Errorf("tournament %s: %w", t.Address, err)
	}
	return events, nil
}

// rootObservationCovers separates completed tournament observation from later
// DaveConsensus stage/accept transitions. Retirement never advances a cursor.
func (s *Service) rootObservationCovers(root *Tournament, head uint64) bool {
	if root == nil || root.Snapshot.AsOfBlock > head {
		return false
	}
	return root.Snapshot.AsOfBlock == head || s.tournamentObservationComplete(root, root.Snapshot.AsOfBlock, head)
}

func isRootTournament(t *Tournament) bool {
	return t.Level == uint64(RootLevel) && t.ParentTournamentAddress == nil &&
		t.ParentMatchIDHash == nil && t.CreationEvent == nil
}

// tournamentObservationComplete requires a complete committed terminal snapshot.
// Reader-only roots and foreign root bonds stop at that snapshot. Submitting
// nodes retain their own pending bonds. An inner winner can still expire.
func (s *Service) tournamentObservationComplete(t *Tournament, cursor, head uint64) bool {
	return s.tournamentObservationRetirementReason(t, cursor, head) != ""
}

const tournamentReaderOnly = "reader_only"

func (s *Service) tournamentObservationRetirementReason(t *Tournament, cursor, head uint64) string {
	snapshot := t.Snapshot
	if snapshot.AcceptsJoins || snapshot.FinishedAtBlock == 0 || snapshot.FinishedAtBlock > snapshot.AsOfBlock ||
		snapshot.AsOfBlock < t.StartInstant || snapshot.AsOfBlock > cursor || snapshot.AsOfBlock > head ||
		(t.Level != 0 && t.CreationEvent == nil) {
		return ""
	}
	bond := snapshot.BondRecovery
	switch snapshot.Standing {
	case TournamentStandingRootFailed:
		if isRootTournament(t) && bond.Disposition == BondDispositionNoWinner {
			return "no_winner"
		}
	case TournamentStandingInnerEliminableNoWinner:
		if t.Level != 0 && bond.Disposition == BondDispositionNoWinner {
			return "no_winner"
		}
	case TournamentStandingInnerEliminableWinnerExpired:
		if t.Level != 0 && bond.Disposition == BondDispositionRecovered {
			return "bond_recovered"
		}
	case TournamentStandingRootWinner:
		if !isRootTournament(t) {
			return ""
		}
		if bond.Disposition == BondDispositionRecovered {
			return "bond_recovered"
		}
		if bond.Disposition != BondDispositionRecoverable || bond.Claimer == nil ||
			*bond.Claimer == (common.Address{}) || bond.Payment == nil {
			return ""
		}
		if !s.submissionEnabled {
			return tournamentReaderOnly
		}
		if s.txOptsFactory != nil && s.txOptsFactory.From() != (common.Address{}) && *bond.Claimer != s.txOptsFactory.From() {
			return "foreign_beneficiary"
		}
	case TournamentStandingMatchesActive, TournamentStandingAwaitingClosure, TournamentStandingInnerWinner:
		return ""
	default:
		return ""
	}
	return ""
}

func (s *Service) gatherInnerTournamentData(
	ctx context.Context, app *Application, epoch *Epoch, batch *repository.TournamentEventBatch, events *TournamentEvents, head uint64,
) ([]*repository.TournamentEventBatch, error) {
	t := batch.Tournament
	if len(events.NewInnerTournament) > 0 && (t.Kind != TournamentKindNonLeaf || t.Level+1 >= t.MaxLevel) {
		return nil, fmt.Errorf("child creation requires a non-leaf tournament")
	}
	seen := make(map[common.Address]bool)
	var batches []*repository.TournamentEventBatch
	for _, event := range events.NewInnerTournament {
		if seen[event.ChildTournament] {
			return nil, fmt.Errorf("duplicate child creation for %s", event.ChildTournament)
		}
		seen[event.ChildTournament] = true
		var parent *Match
		for _, match := range batch.Matches {
			if match.IDHash == event.MatchIdHash {
				parent = match
				break
			}
		}
		if parent == nil {
			return nil, fmt.Errorf("child creation has no parent match")
		}
		creation, err := childTournamentCreation(t, parent, event)
		if err != nil {
			return nil, err
		}
		stored, err := s.repository.GetTournament(ctx, app.IApplicationAddress.Hex(), event.ChildTournament.Hex())
		if err != nil {
			return nil, err
		}
		if stored != nil {
			projection := *stored
			if err = applyTournamentCreationEvent(&projection, creation); err != nil {
				return nil, err
			}
			if projection.ContestedFinalStateOne == nil || projection.ContestedFinalStateTwo == nil ||
				*projection.ContestedFinalStateOne != *creation.ContestedFinalStateOne ||
				*projection.ContestedFinalStateTwo != *creation.ContestedFinalStateTwo {
				return nil, fmt.Errorf("child has conflicting contested states")
			}
			if err = validateChildContestedStates(&projection, parent); err != nil {
				return nil, err
			}
			continue
		}
		hash := common.Hash(event.MatchIdHash)
		children, err := s.gatherTournamentData(ctx, app, epoch, TournamentLevel(t.Level+1), &hash, &t.Address,
			event.ChildTournament, t.MaxLevel, head, creation, parent)
		if err != nil {
			return nil, err
		}
		if len(children) == 0 {
			return nil, fmt.Errorf("new child tournament %s has no initial observation", event.ChildTournament)
		}
		child := children[0].Tournament
		if err = validateChildContestedStates(child, parent); err != nil {
			return nil, err
		}
		batches = append(batches, children...)
	}
	return batches, nil
}
