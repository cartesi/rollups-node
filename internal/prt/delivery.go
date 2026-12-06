// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// delivery belongs to the publisher goroutine. It stores traversal positions,
// the refusals of the previous pass and diagnostics; signed requests belong only to txsender.
type delivery struct {
	*Service
	sender                  *txsender.Sender[actionID]
	deliveryBackend         txsender.Backend
	deliveryPolicy          txsender.Policy
	deliverySweeps          map[actionKind]*applicationSweep
	rootBondRecoveryScans   map[int64]*rootBondRecoveryScan
	previousRefusals        map[actionID]struct{}
	observedFacts           txsender.BlockRef // Publisher finality watermark.
	heldAction              actionID
	heldPolicy              txsender.BlockRef // Anchor of the current ordinary action, also during cancellation.
	diagnostics             publicationDiagnostics
	disputeBudget           disputeBudget
	defensesScannedAt       txsender.BlockRef
	defenseInventoryErr     error
	freshDefenses           []plannedAction
	disputePass             *deliveryPass
	childOpenings           repository.DisputeComputationRepository
	childAttempts           repository.ChildAttemptRepository
	childArtifacts          repository.ChildArtifactRepository
	childMetadataHolds      map[repository.ChildOpeningKey]childMetadataHold
	childArtifactWrites     map[repository.ChildOpeningKey]*childArtifactWrite
	childCollections        map[repository.ChildOpeningKey]*childCollectionState
	childInventory          map[repository.ChildOpeningKey]map[repository.ChildFacts]bool
	disputeReplay           disputeReplaySource
	disputeWorker           *disputeWorker
	storedDisputeWorker     *disputeWorker
	disputeRows             disputeStateHashReader
	disputeBonds            disputeBondReader
	childRecoveryAfter      map[int64]*common.Address
	disputeAttempts         chan knownDisputeAttempt
	disputeReservations     map[actionID]disputeReservation
	recentDisputeRoots      map[recentDisputeRootKey]recentTournament
	disputeClocks           map[actionID]disputeClock
	rootSamples             repository.RootSampleRepository
	rootSampleWrites        map[repository.RootSampleKey]rootSampleWrite
	disputeArtifactWarnings map[disputeArtifactWarning]time.Time
	sentry                  *sentryDiagnostics
}

type actionID struct {
	ApplicationID int64
	Application   common.Address
	Target        common.Address
	Kind          actionKind
	Epoch         uint64
	Identity      common.Hash
	Commitment    common.Hash
	Match         common.Hash
	Generation    common.Hash
	Move          disputeMove
}

type plannedAction struct {
	Key actionID
	txsender.Request
	Deadline     uint64
	disputeDepth uint64
}

// usesPublicationPolicy identifies ordinary actions that need a policy anchor.
// Sentry votes obtain their recheck policy through PrepareRecheck.
func usesPublicationPolicy(action actionID) bool {
	switch action.Kind {
	case joinTournament, stageTournament, acceptTournament:
		return true
	case defendDispute:
		return action.Move == joinDisputeChild
	case recoverBond:
		return action.Generation != (common.Hash{})
	case noAction, sentryClaim:
	}
	return false
}

type applicationSweep struct {
	after, through int64
	unresolvedJoin bool
}

const (
	deliveryApplicationPageSize uint64 = 8
	joinWarningMargin           uint64 = 6
	publicationCandidateLimit          = 16
)

func (s *delivery) nextDeliveryApplications(ctx context.Context, kind actionKind) ([]*model.Application, error) {
	filter := repository.ApplicationFilter{ConsensusType: new(model.Consensus_PRT), Enabled: new(true)}
	sweep := s.deliverySweeps[kind]
	if sweep == nil {
		end, err := s.repository.GetApplicationIDBoundary(ctx, filter)
		if err != nil {
			return nil, err
		}
		sweep = &applicationSweep{through: end}
		s.deliverySweeps[kind] = sweep
	}
	apps, err := s.repository.ListApplicationsByID(ctx, filter, sweep.after, sweep.through, deliveryApplicationPageSize)
	if err == nil {
		sentryInventoryOf(ctx).page(kind, sweep.after, sweep.through, apps)
		if len(apps) == 0 {
			delete(s.deliverySweeps, kind)
		} else {
			sweep.after = apps[len(apps)-1].ID
			if sweep.after >= sweep.through {
				delete(s.deliverySweeps, kind)
			}
		}
	}
	return apps, err
}

func (s *delivery) guardPublication(ctx context.Context) error {
	if s.publicationStopped() {
		return s.publicationFailure()
	}
	return ctx.Err()
}

func (s *delivery) observationReference(ctx context.Context) (txsender.BlockRef, error) {
	if s.publicationStopped() {
		return txsender.BlockRef{}, s.publicationFailure()
	}
	candidate, err := s.validatedObservationReference(ctx, s.observedFacts)
	if errors.Is(err, txsender.ErrFinality) {
		s.stopPublication(err)
	}
	if err == nil {
		s.observedFacts = candidate
	}
	return candidate, err
}

func applicationEligible(app *model.Application, snapshot txsender.BlockRef) error {
	if !app.Enabled {
		return txsender.ErrIneligible
	}
	if app.ForecloseBlock > snapshot.Number {
		return txsender.ErrInconclusive
	}
	if !completionStatusAllowed(app.Status) || app.IsForeclosed() {
		return txsender.ErrIneligible
	}
	return nil
}

func (s *delivery) planAction(
	ctx context.Context, app *model.Application, kind actionKind, snap txsender.BlockRef, facts txsender.BlockRef,
) (*plannedAction, error) {
	return s.planEpochAction(ctx, app, kind, snap, facts, nil)
}

// Fixed-action validation remains independent of incomplete fresh-work observation.
// Current protected protocol checks still apply.
func (s *delivery) planEpochAction(
	ctx context.Context, app *model.Application, kind actionKind, snap txsender.BlockRef,
	facts txsender.BlockRef, expected *actionID,
) (_ *plannedAction, resultErr error) {
	ctx = withLiveBlock(ctx, snap.Number, snap.Hash)
	if kind == recoverBond {
		return s.planRecovery(ctx, app, snap)
	}
	var joinRead rootJoinRead
	if kind == joinTournament && expected == nil {
		defer func() {
			if context.Cause(ctx) == errDisputeReadLimit && stoppedByContext(resultErr) {
				resultErr = &rootJoinReadTimeout{rootJoinRead: joinRead, cause: resultErr}
			}
		}()
	}
	revalidating := expected != nil
	retained := revalidating
	key := deploymentIdentity(app)
	// captured is the observer's assessment for this plan. It refuses a new action,
	// joinCall compares the root descriptor with it, and a join is sent only if
	// the final check below still sees its revision.
	captured := s.deployments.capture(key)
	var state *repository.EpochCompletionState
	var gateErr error
	if expected != nil {
		state, gateErr = s.checkDeploymentAction(ctx, app, expected.Epoch, kind, snap)
		if gateErr != nil && state == nil {
			return nil, gateErr
		}
		// Unknown admission does not prevent fresh protocol evidence from proving
		// obsolescence. Useful work still needs the final deployment check below.
		app = state.Application
	} else {
		if err := applicationEligible(app, snap); err != nil {
			return nil, err
		}
		snapshot := captured.snapshot
		if refusal := snapshot.actionRefusal(); refusal != nil {
			return nil, refusal
		}
	}
	consensus, err := s.adapterFactory.CreateDaveConsensusAdapter(app.IConsensusAddress)
	if err != nil {
		return nil, err
	}
	if expected != nil && kind != joinTournament && expected.Target != app.IConsensusAddress {
		return nil, &model.DeploymentRefusal{Cause: "retained action uses a different Dave consensus"}
	}
	if revalidating {
		if err := s.validateApplicationLinks(ctx, app, snap); err != nil {
			return nil, err
		}
	}
	view, err := readEpochSnapshot(ctx, app.IConsensusAddress, consensus, snap)
	if err != nil {
		return nil, fmt.Errorf("application %s (%s), consensus snapshot block %d hash %s: %w",
			app.Name, app.IApplicationAddress, snap.Number, snap.Hash, err)
	}
	if kind == joinTournament {
		joinRead.epoch = &view.sealed.EpochNumber
	}
	if revalidating {
		if state.Epoch != nil && state.Epoch.LastBlock > snap.Number {
			return nil, txsender.ErrInconclusive
		}
		if view.sealed.EpochNumber < expected.Epoch {
			return nil, txsender.ErrInconclusive
		}
		if view.sealed.EpochNumber > expected.Epoch {
			return nil, txsender.ErrIneligible
		}
		if kind == joinTournament && view.sealed.Tournament != expected.Target {
			return nil, &model.DeploymentRefusal{Cause: "retained join uses a different root tournament"}
		}
	}
	if state == nil {
		state, err = s.repository.GetEpochCompletionState(ctx, app.IApplicationAddress.Hex(), view.sealed.EpochNumber)
		if err != nil {
			return nil, err
		}
	}
	if state == nil || state.Application == nil || state.Application.ID != app.ID {
		return nil, txsender.ErrIneligible
	}
	current := state.Application
	if current.ConsensusType != model.Consensus_PRT || current.IConsensusAddress != app.IConsensusAddress {
		return nil, txsender.ErrIneligible
	}
	if err := applicationEligible(current, snap); err != nil {
		return nil, err
	}
	if state.Epoch == nil {
		if retained {
			return nil, txsender.ErrInconclusive
		}
		return nil, txsender.ErrIneligible
	}
	allowed, err := rootActionAllowed(state, kind)
	if err != nil {
		return nil, fmt.Errorf("%w: application %s epoch %d: %w", txsender.ErrInconclusive, current.Name, view.sealed.EpochNumber, err)
	}
	if !allowed {
		return nil, txsender.ErrIneligible
	}
	app, epoch := current, state.Epoch
	if epoch.Index != view.sealed.EpochNumber {
		return nil, txsender.ErrInconclusive
	}
	if epoch.TournamentAddress == nil || epoch.Commitment == nil || epoch.MachineHash == nil || epoch.TxBufferDataBlock == nil {
		if revalidating {
			return nil, txsender.ErrInconclusive
		}
		return nil, txsender.ErrIneligible
	}
	if revalidating && kind == joinTournament && expected.Commitment != *epoch.Commitment {
		return nil, &model.DeploymentRefusal{Cause: "current epoch commitment differs from the pending join"}
	}
	if err := checkEpochOutputsRoot(epoch, kind); err != nil {
		if revalidating {
			err = epochOutputsRefusal(err)
		}
		return nil, err
	}
	if err = matchConsensusSnapshotToEpoch(epoch, view); err != nil {
		if revalidating {
			return nil, &model.DeploymentRefusal{Cause: err.Error()}
		}
		return nil, err
	}
	if !revalidating && epoch.LastBlock > facts.Number {
		return nil, fmt.Errorf("%w: observation block %d precedes epoch %d seal block %d",
			txsender.ErrInconclusive, facts.Number, epoch.Index, epoch.LastBlock)
	}
	if view.sealed.Tournament != *epoch.TournamentAddress {
		return nil, txsender.ErrIneligible
	}
	switch kind {
	case joinTournament:
		if view.stage.IsFinished || view.stage.IsTournamentFailed || view.sealed.IsTournamentResultStaged {
			return nil, nil
		}
	case stageTournament:
		if !view.stage.IsFinished || view.stage.IsTournamentFailed || view.sealed.IsTournamentResultStaged {
			if revalidating && !view.stage.IsFinished && !view.stage.IsTournamentFailed &&
				!view.sealed.IsTournamentResultStaged {
				return nil, errProtocolWait
			}
			return nil, nil
		}
	case acceptTournament:
		if !view.sealed.IsTournamentResultStaged {
			return nil, nil
		}
		if !view.accept.DoAllSentriesAgreeWithStagedTournamentResult && !view.accept.IsClaimStagingPeriodOver {
			if revalidating {
				return nil, errProtocolWait
			}
			return nil, nil
		}
	case noAction:
		return nil, errors.New("neutral resolution has no PRT protocol plan")
	case recoverBond, defendDispute, sentryClaim:
		return nil, fmt.Errorf("%s uses its own plan", actionName(kind))
	default:
		return nil, fmt.Errorf("unsupported PRT action %d", kind)
	}
	// Registration is the operator's trust boundary for deployed consensus,
	// factory, clone implementation and economic parameters. Verify relationships
	// and supported geometry here; code presence alone does not establish trust.
	if !revalidating {
		if err := s.validateApplicationLinks(ctx, app, snap); err != nil {
			var refusal *model.DeploymentRefusal
			if errors.As(err, &refusal) {
				if kind == joinTournament {
					return nil, &joinRefusal{epoch: epoch.Index, tournament: *epoch.TournamentAddress,
						reason: err.Error(), cause: err}
				}
				return nil, &consensusRefusal{key: actionID{ApplicationID: app.ID, Kind: kind, Epoch: epoch.Index}, reason: err}
			}
			if err == errProtocolWait && kind != joinTournament {
				// The links wait only on a foreclosure at the action block.
				return nil, &actionBlockForeclosure{}
			}
			return nil, err
		}
	}
	var call plannedAction
	if kind == joinTournament {
		call, err = s.joinCall(ctx, app, epoch, snap, facts, &joinRead, captured.snapshot, gateErr)
		// A conclusive refusal replaces an unreadable join only when the read did
		// not prove closure and the action block can still be used.
		var refusal *model.DeploymentRefusal
		if err != nil && errors.As(gateErr, &refusal) && refusal.Conclusive && !txsender.PassInvalid(err) && ctx.Err() == nil &&
			(!errors.Is(err, txsender.ErrIneligible) || !txsender.WaitOnly(err)) {
			err = gateErr
		}
	} else {
		if err := s.verifyPublicationPair(ctx, facts, snap); err != nil {
			return nil, fmt.Errorf("verify %s policy ancestry: %w", actionName(kind), err)
		}
		data, e := consensusActionData(epoch, kind)
		if e != nil {
			return nil, e
		}
		call = s.call(app, epoch.Index, kind, app.IConsensusAddress, data, new(big.Int), 0)
	}
	if err != nil {
		return nil, err
	}
	if call.Key.Kind == 0 {
		return nil, nil
	}
	// Check current admission again after building the call.
	final, err := s.checkDeploymentAction(ctx, app, epoch.Index, kind, snap)
	if err != nil {
		return nil, err
	}
	currentEpoch := final.Epoch
	if currentEpoch.TournamentAddress == nil || currentEpoch.MachineHash == nil || currentEpoch.Commitment == nil ||
		currentEpoch.TxBufferDataBlock == nil || *currentEpoch.TournamentAddress != *epoch.TournamentAddress ||
		*currentEpoch.MachineHash != *epoch.MachineHash || *currentEpoch.Commitment != *epoch.Commitment ||
		*currentEpoch.TxBufferDataBlock != *epoch.TxBufferDataBlock {
		return nil, txsender.ErrInconclusive
	}
	if err = matchConsensusSnapshotToEpoch(currentEpoch, view); err != nil {
		return nil, txsender.ErrInconclusive
	}
	var exactData []byte
	if kind == joinTournament {
		// joinCall compared the descriptor with captured. The final check above
		// used the current capture. The same revision proves both are one assessment.
		if !s.deployments.same(key, captured) {
			return nil, txsender.ErrInconclusive
		}
		layout, layoutErr := final.Application.PRTLayout()
		if layoutErr != nil {
			return nil, layoutErr
		}
		exactData, err = joinData(currentEpoch, layout.RootHeight())
	} else {
		exactData, err = consensusActionData(currentEpoch, kind)
	}
	if err != nil || !bytes.Equal(exactData, call.Data) {
		return nil, errors.Join(txsender.ErrInconclusive, err)
	}
	if kind == stageTournament || kind == acceptTournament {
		// The foreclosure and the obsolescence checks come first. Thus a stage or an accept
		// that is obsolete is released also while the field differs (PRTDefenseLifecycle
		// Safety_ObsoleteFirst), and only a registered field sends (Action_SendNeedsField).
		if err := s.checkOutputsValidator(ctx, app, kind, epoch.Index, snap); err != nil {
			if err == errProtocolWait && !revalidating {
				// A new stage or accept that waits on the field gives no candidate and no
				// planning error, also after a failed read of the field. A planning error
				// would hold back the neutral of an obsolete pending action and close the
				// optional sentry turn of every other application, although the wait
				// concerns only this action. After a failed read, the action that waits
				// has no deadline, while the vote of another application must land in its
				// window (PRTSentry live_field_stuck_unknown.cfg).
				return nil, nil
			}
			// A change of the field neither sends nor cancels a transaction: the pass does not
			// release a sent stage or accept that waits here (Action_ReleaseOnlyObsolete). Next
			// does not publish it again while it waits, and other ordinary work can use its
			// nonce, as for each sent action with no deadline that waits.
			return nil, err
		}
	}
	return &call, nil
}

func (s *delivery) call(
	app *model.Application, epoch uint64, kind actionKind, to common.Address, data []byte, value *big.Int, deadline uint64,
) plannedAction {
	// Include every content field, including target/value. model.Epoch is also explicit.
	valueBytes := common.LeftPadBytes(value.Bytes(), common.HashLength)
	key := actionID{ApplicationID: app.ID, Application: app.IApplicationAddress, Target: to, Kind: kind, Epoch: epoch,
		Identity: crypto.Keccak256Hash(to[:], valueBytes, data)}
	request := txsender.Request{To: to, Data: data, Value: value,
		// Dave 3.0.0-alpha.6 join does not use the price-dependent refund path.
		EstimateWithZeroFees: kind == joinTournament,
		// The operator of an action with a deadline needs the funding ERROR, with
		// the missing amount, also when the provider refuses the estimate.
		CheckFundsAfterRefusedEstimate: deadline != 0,
		Logger: s.Logger.With("application", app.Name, "address", app.IApplicationAddress,
			"action", actionName(kind), "epoch", epoch)}
	if kind == recoverBond {
		request.GasLimit = recoveryGasLimit
	}
	return plannedAction{Key: key, Request: request, Deadline: deadline}
}

// actionBlockForeclosure is the wait of a new stage or accept whose application is
// foreclosed at the action block. The EVM Reader can lack this foreclosure: one write
// of the application storage can set the flag with no Foreclosure event. The planner
// and its logs use errors.Is, which finds errProtocolWait in this error, and the text
// is that of errProtocolWait. A comparison with == does not match it: no check of a
// new stage or accept compares its error with errProtocolWait by ==, and a sent action,
// whose checks do, keeps errProtocolWait. Its own type lets the optional sentry turn
// treat this wait as no ordinary work: DaveConsensus reverts a stage or an accept after
// a foreclosure, so the wait of one application does not close the optional turn of
// the others (PRTSentry live_held_vote.cfg; the old rule fails
// mut_foreclosure_blocks_idle.cfg and mut_foreclosed_accept_blocks_idle.cfg). It
// stays a planning error of the pass, as errProtocolWait does. Thus it holds back the
// neutral of an obsolete action that the node sent for another application. A new
// root join keeps errProtocolWait: the tournament has no foreclosure check, and only
// the rule of the node withholds the join. Thus the wait of a root join stays ordinary
// work and closes the optional turn.
type actionBlockForeclosure struct{}

func (*actionBlockForeclosure) Error() string { return errProtocolWait.Error() }
func (*actionBlockForeclosure) Unwrap() error { return errProtocolWait }

func (s *delivery) validateApplicationLinks(ctx context.Context, app *model.Application, snap txsender.BlockRef) error {
	factory := s.deployments.capture(deploymentIdentity(app)).snapshot.Evidence.Factory
	_, err := s.validateDeployedApplication(ctx, app, snap, factory, false)
	if err == nil || errors.Is(err, txsender.ErrIneligible) || err == errProtocolWait || txsender.PassInvalid(err) || ctx.Err() != nil {
		return err
	}
	return &model.DeploymentRefusal{Cause: err.Error()}
}

// checkOutputsValidator reads getOutputsMerkleRootValidator of the application
// at the action block (decision 1 of 2026-12-04). Only actions that the
// registered DaveConsensus executes call it: stage, accept and the sentry declaration.
// A root join, a defense and a bond recovery do not read the field.
// The result is errProtocolWait unless the field is the registered DaveConsensus,
// whose code the deployment check of the same pass read. Thus another address,
// zero or a failed read is a wait, and a later pass reads the field again.
// Nothing is stored, so the action continues when the field is correct again.
func (s *delivery) checkOutputsValidator(
	ctx context.Context, app *model.Application, kind actionKind, epoch uint64, snap txsender.BlockRef,
) error {
	read, err := s.readOutputsValidator(ctx, app.IApplicationAddress, snap)
	if txsender.PassInvalid(err) || ctx.Err() != nil {
		return errors.Join(err, ctx.Err())
	}
	if err == nil && read == app.IConsensusAddress {
		return nil
	}
	key := outputsValidatorWarning{application: app.ID, kind: kind, epoch: epoch, read: read}
	// The check after signing a sentry vote plans again with a private limiter. Only the
	// planning pass logs.
	if !sentryPostSign(ctx) && s.planningWarningDue(key) {
		s.Logger.Warn(outputsValidatorWaitMessage, "condition", "prt_outputs_validator_wait",
			"application", app.Name, "address", app.IApplicationAddress, "action", actionName(kind), "epoch", epoch,
			"registered_consensus", app.IConsensusAddress, "outputs_validator", read,
			"block", snap.Number, "block_hash", snap.Hash, "error", err)
	}
	return errProtocolWait
}

const outputsValidatorWaitMessage = "PRT action waits until the application outputs validator is the registered Dave consensus"

// outputsValidatorWarning is the rate-limit key of the field WARN. Another epoch or
// another address read logs at once. The key has its own type, so no actionID key,
// for example the key of warnPlanningPause, shares its limit.
type outputsValidatorWarning struct {
	application int64
	kind        actionKind
	epoch       uint64
	read        common.Address
}

func (s *delivery) readOutputsValidator(ctx context.Context, application common.Address, snap txsender.BlockRef) (
	common.Address, error,
) {
	contract, err := iapplication.IApplicationMetaData.GetAbi()
	if err != nil {
		return common.Address{}, err
	}
	const method = "getOutputsMerkleRootValidator"
	data, err := contract.Pack(method)
	if err != nil {
		return common.Address{}, err
	}
	vals, err := s.readABI(ctx, snap, application, data, contract.Methods[method].Outputs)
	if err != nil {
		return common.Address{}, err
	}
	if len(vals) != 1 {
		return common.Address{}, errors.New("invalid outputs validator view")
	}
	read, ok := vals[0].(common.Address)
	if !ok {
		return common.Address{}, txsender.ErrInconclusive
	}
	return read, nil
}

// validateDeployedApplication reads the registered contracts at snap and
// reports the foreclosure. A foreclosure ends new work with errProtocolWait.
// An existing obligation continues after foreclosure and still needs the links.
func (s *delivery) validateDeployedApplication(
	ctx context.Context, app *model.Application, snap txsender.BlockRef, factory common.Address, existingObligation bool,
) (bool, error) {
	for _, addr := range []common.Address{app.IApplicationAddress, app.IConsensusAddress} {
		code, e := s.deliveryBackend.Code(ctx, addr, snap)
		if e != nil {
			return false, e
		}
		if len(code) == 0 {
			return false, fmt.Errorf("registered contract %s has no code", addr)
		}
	}
	abi, err := iapplication.IApplicationMetaData.GetAbi()
	if err != nil {
		return false, err
	}
	data, err := abi.Pack("isForeclosed")
	if err != nil {
		return false, err
	}
	vals, err := s.readABI(ctx, snap, app.IApplicationAddress, data, abi.Methods["isForeclosed"].Outputs)
	if err != nil {
		return false, err
	}
	if len(vals) != 1 {
		return false, errors.New("invalid foreclosure view")
	}
	foreclosed, ok := vals[0].(bool)
	if !ok {
		return false, txsender.ErrInconclusive
	}
	if foreclosed && !existingObligation {
		return true, errProtocolWait
	}
	dave, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	if err != nil {
		return false, err
	}
	for _, name := range []string{"getApplicationContract", "getTournamentFactory"} {
		data, err = dave.Pack(name)
		if err != nil {
			return false, err
		}
		vals, err = s.readABI(ctx, snap, app.IConsensusAddress, data, dave.Methods[name].Outputs)
		if err != nil {
			return false, err
		}
		if len(vals) != 1 {
			return false, errors.New("invalid Dave relationship view")
		}
		addr, ok := vals[0].(common.Address)
		if !ok || addr == (common.Address{}) {
			return false, fmt.Errorf("DaveConsensus %s has no valid %s", app.IConsensusAddress, name)
		}
		if name == "getApplicationContract" && addr != app.IApplicationAddress {
			return false, fmt.Errorf("DaveConsensus application %s differs from registered application %s", addr, app.IApplicationAddress)
		}
		if name == "getTournamentFactory" {
			if factory != (common.Address{}) && addr != factory {
				return false, fmt.Errorf("latest tournament factory %s differs from policy verification %s", addr, factory)
			}
			code, e := s.deliveryBackend.Code(ctx, addr, snap)
			if e != nil {
				return false, e
			}
			if len(code) == 0 {
				return false, fmt.Errorf("registered tournament factory %s has no code", addr)
			}
		}
	}
	return foreclosed, nil
}

// joinCall builds the root join at snap. It first checks whether the commitment
// already joined, the tournament clock is invalid, no block is left before the
// deadline, or the tournament no longer accepts joins. Each makes a held join
// obsolete under any admission.
// gateErr is the admission error of a held join and nil for a new one. It is
// returned only after those reads. A pending verification keeps the nonce and
// its timed priority. A conclusive refusal releases the timed priority.
// planEpochAction applies a conclusive gateErr also to an earlier read error.
// assessment is the capture of planEpochAction. The descriptor must match its
// checked factory row.
func (s *delivery) joinCall(
	ctx context.Context, app *model.Application, epoch *model.Epoch, snap, facts txsender.BlockRef, read *rootJoinRead,
	assessment deploymentSnapshot, gateErr error,
) (plannedAction, error) {
	target := *epoch.TournamentAddress
	code, err := s.deliveryBackend.Code(ctx, target, snap)
	if err != nil {
		return plannedAction{}, err
	}
	if len(code) == 0 {
		return plannedAction{}, &joinRefusal{epoch: epoch.Index, tournament: target, reason: "tournament has no code",
			cause: &model.DeploymentRefusal{Cause: "latest root tournament code is unavailable"}}
	}
	if !app.Enabled {
		return plannedAction{}, txsender.ErrIneligible
	}
	adapter, err := s.adapterFactory.CreateTournamentAdapter(target)
	if err != nil {
		return plannedAction{}, err
	}
	opts := pinnedCallOpts(ctx, snap.Number)
	standing, err := adapter.CommitmentStanding(opts, *epoch.Commitment)
	if err != nil {
		return plannedAction{}, err
	}
	if standing.Joined {
		if standing.FinalState != *epoch.MachineHash {
			return plannedAction{}, fmt.Errorf("epoch %d joined commitment has an inconsistent final state", epoch.Index)
		}
		return plannedAction{}, nil
	}
	if facts.Hash != (common.Hash{}) && facts.Number < epoch.LastBlock {
		return plannedAction{}, fmt.Errorf("root join seal block %d is after policy block %d hash %s (action block %d hash %s): %w",
			epoch.LastBlock, facts.Number, facts.Hash, snap.Number, snap.Hash, txsender.ErrInconclusive)
	}
	if err := s.verifyPublicationPair(ctx, facts, snap); err != nil {
		return plannedAction{}, fmt.Errorf("verify root join policy ancestry: %w", err)
	}
	policyOpts := pinnedCallOpts(withLiveBlock(ctx, facts.Number, facts.Hash), facts.Number)
	descriptor, err := adapter.Descriptor(policyOpts)
	if err != nil {
		return plannedAction{}, err
	}
	deadline, clockErr := prtprotection.ClosingBlock(descriptor.StartInstant, descriptor.Allowance)
	if clockErr != nil || descriptor.StartInstant != epoch.LastBlock {
		return plannedAction{}, &joinRefusal{epoch: epoch.Index, tournament: target,
			reason: fmt.Sprintf("invalid tournament clock: start=%d seal=%d allowance=%d",
				descriptor.StartInstant, epoch.LastBlock, descriptor.Allowance)}
	}
	read.closeBlock = &deadline
	if snap.Number == math.MaxUint64 || snap.Number+1 >= deadline {
		return plannedAction{}, &joinRefusal{epoch: epoch.Index, tournament: target, deadline: deadline,
			reason: "join deadline leaves no block in which this transaction can execute"}
	}
	state, err := adapter.Standing(opts)
	if err != nil {
		return plannedAction{}, err
	}
	if !state.AcceptsJoins {
		return plannedAction{}, &joinRefusal{epoch: epoch.Index, tournament: target, deadline: deadline,
			reason: "tournament no longer accepts joins"}
	}
	if gateErr != nil {
		return plannedAction{}, gateErr
	}
	// A held join was admitted with a capture that can be newer than assessment.
	// Compare the descriptor only with a compatible assessment. planEpochAction
	// rejects a changed capture after the final check.
	if !deploymentAllowsVerdict(assessment.State) {
		return plannedAction{}, txsender.ErrInconclusive
	}
	layout, err := app.PRTLayout()
	if err != nil {
		return plannedAction{}, err
	}
	if !matchesLiveRootDescriptor(assessment, layout, descriptor) {
		s.warnDescriptorMismatch(app, epoch.Index, facts, target, assessment, layout, descriptor.Level, descriptor.Log2Stride,
			descriptor.Height, descriptor.Kind, joinTournament, []descriptorObligation{{End: deadline, Kind: "root_join"}})
		return plannedAction{}, &joinRefusal{epoch: epoch.Index, tournament: target, deadline: deadline, reported: true,
			cause:  &model.DeploymentRefusal{Cause: "root tournament descriptor differs from the checked factory row"},
			reason: "root tournament descriptor differs from the checked factory row"}
	}
	initialHash, err := s.localEpochStart(ctx, app, epoch)
	if err != nil {
		return plannedAction{}, err
	}
	if descriptor.InitialHash != initialHash {
		return plannedAction{}, &joinRefusal{epoch: epoch.Index, tournament: target, deadline: deadline,
			reason: fmt.Sprintf("root initial hash %s differs from verified epoch start %s", descriptor.InitialHash, initialHash),
			cause:  errProtocolWait}
	}
	bond, err := adapter.BondValue(policyOpts)
	if err != nil {
		return plannedAction{}, err
	}
	if bond == nil || bond.Sign() <= 0 {
		return plannedAction{}, fmt.Errorf("tournament join bond must be positive")
	}
	data, err := joinData(epoch, layout.RootHeight())
	if err != nil {
		return plannedAction{}, err
	}
	call := s.call(app, epoch.Index, joinTournament, target, data, bond, deadline)
	call.Key.Commitment = *epoch.Commitment
	return call, nil
}

// localEpochStart uses the last verified input boundary, which also covers an
// empty preceding epoch. An unverified or unprocessed boundary cannot authorize a join.
func (s *delivery) localEpochStart(ctx context.Context, app *model.Application, epoch *model.Epoch) (common.Hash, error) {
	if epoch.InputIndexLowerBound == 0 {
		return app.TemplateHash, nil
	}
	priorIndex := epoch.InputIndexLowerBound - 1
	prior, err := s.repository.GetInput(ctx, app.IApplicationAddress.Hex(), priorIndex)
	if err != nil {
		return common.Hash{}, fmt.Errorf("read initial machine state for epoch %d: %w", epoch.Index, err)
	}
	if prior == nil || prior.EpochApplicationID != app.ID || prior.Index != priorIndex ||
		prior.EpochIndex >= epoch.Index || prior.MachineHash == nil ||
		(prior.Status != model.InputCompletionStatus_Accepted && prior.Status != model.InputCompletionStatus_Rejected) {
		return common.Hash{}, fmt.Errorf("%w: epoch %d has no verified preceding input boundary", txsender.ErrInconclusive, epoch.Index)
	}
	return *prior.MachineHash, nil
}

func joinData(epoch *model.Epoch, height uint64) ([]byte, error) {
	if epoch.Commitment == nil || epoch.MachineHash == nil ||
		uint64(len(epoch.CommitmentProof)) != height {
		return nil, fmt.Errorf("epoch %d lacks a complete root commitment opening", epoch.Index)
	}
	idx := (uint64(1) << height) - 1
	left, right, err := merkle.RootChildrenFromProof(*epoch.MachineHash, epoch.CommitmentProof, idx)
	if err != nil {
		return nil, err
	}
	if rebuilt := crypto.Keccak256Hash(left[:], right[:]); rebuilt != *epoch.Commitment {
		return nil, fmt.Errorf("epoch %d last leaf opens %s instead of commitment %s", epoch.Index, rebuilt, epoch.Commitment)
	}
	contract, err := itournament.ITournamentMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	return contract.Pack("joinTournament", *epoch.MachineHash, hashSliceToByteSlice(epoch.CommitmentProof), left, right)
}

func consensusActionData(epoch *model.Epoch, kind actionKind) ([]byte, error) {
	contract, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	switch kind {
	case stageTournament:
		proof, err := epoch.StateProof()
		if err != nil {
			return nil, err
		}
		return contract.Pack("stageTournamentResult", new(big.Int).SetUint64(epoch.Index), daveMachineValidityProof(proof))
	case acceptTournament:
		return contract.Pack("acceptStagedTournamentResult", new(big.Int).SetUint64(epoch.Index))
	case noAction:
		return nil, errors.New("neutral resolution has no consensus calldata")
	case joinTournament, recoverBond, defendDispute, sentryClaim:
		return nil, fmt.Errorf("unsupported consensus action %d", kind)
	default:
		return nil, fmt.Errorf("unsupported consensus action %d", kind)
	}
}

func (s *delivery) planRecovery(
	ctx context.Context, app *model.Application, snap txsender.BlockRef,
) (*plannedAction, error) {
	if !app.Enabled {
		return nil, nil
	}
	snapshot := s.deployments.capture(deploymentIdentity(app)).snapshot
	if refusal := snapshot.actionRefusal(); refusal != nil {
		return nil, refusal
	}
	scan := s.rootBondRecoveryScans[app.ID]
	if scan != nil {
		recordSentryRecovery(ctx, app, "partial_root_recovery", nil)
	}
	if scan == nil {
		last, e := s.repository.GetLastNonOpenEpochIndex(ctx, app.IApplicationAddress.Hex())
		if e != nil {
			return nil, e
		}
		if last == nil {
			return nil, nil
		}
		scan = &rootBondRecoveryScan{ThroughEpoch: *last}
		s.rootBondRecoveryScans[app.ID] = scan
	}
	candidates, err := s.repository.ListRecoverableRootBonds(
		ctx, app.ID, s.txOptsFactory.From(), scan.AfterEpoch, scan.ThroughEpoch, rootBondRecoveryPageSize,
	)
	if err != nil {
		return nil, err
	}
	for _, candidate := range candidates {
		scan.AfterEpoch = new(candidate.EpochIndex)
		call, e := s.rootRecoveryCall(ctx, app, candidate.EpochIndex, candidate.Tournament, snap)
		if e != nil {
			if txsender.PassInvalid(e) || ctx.Err() != nil {
				return nil, errors.Join(e, ctx.Err())
			}
			recordSentryRecovery(ctx, app, "root_recovery", e)
			if !sentryPostSign(ctx) {
				s.Logger.Warn("PRT bond recovery candidate deferred", "application", app.Name,
					"address", app.IApplicationAddress, "tournament", candidate.Tournament, "error", e)
			}
			continue
		}
		if call != nil {
			return call, nil
		}
	}
	if len(candidates) < rootBondRecoveryPageSize || scan.AfterEpoch != nil && *scan.AfterEpoch >= scan.ThroughEpoch {
		delete(s.rootBondRecoveryScans, app.ID)
	} else {
		recordSentryRecovery(ctx, app, "partial_root_recovery", nil)
	}
	return nil, nil
}

func (s *delivery) rootRecoveryCall(
	ctx context.Context, app *model.Application, epoch uint64, target common.Address,
	head txsender.BlockRef,
) (*plannedAction, error) {
	ctx = withLiveBlock(ctx, head.Number, head.Hash)
	completion, gateErr := s.deploymentCompletion(ctx, app, epoch)
	if completion == nil {
		return nil, gateErr
	}
	if gateErr != nil {
		refusal, ok := errors.AsType[*model.DeploymentRefusal](gateErr)
		if !ok || !refusal.Conclusive {
			return nil, gateErr
		}
	}
	if !completion.Application.Enabled || completion.Epoch == nil || completion.Epoch.TournamentAddress == nil ||
		*completion.Epoch.TournamentAddress != target {
		if gateErr != nil {
			return nil, gateErr
		}
		return nil, &model.DeploymentRefusal{Cause: "current local recovery target is unavailable"}
	}
	// The registered epoch confirmed the target. A closure read can release a
	// held recovery's nonce under a conclusive refusal. New recoveries stop in
	// planRecovery before this read.
	if recoverable, err := s.bondRecoverable(ctx, target, head); err != nil || !recoverable {
		return nil, err
	}
	if gateErr != nil {
		return nil, gateErr
	}
	return s.recoveryCall(ctx, completion.Application, epoch, target, head)
}

func (s *delivery) bondRecoverable(ctx context.Context, target common.Address, snap txsender.BlockRef) (bool, error) {
	adapter, err := s.adapterFactory.CreateTournamentAdapter(target)
	if err != nil {
		return false, err
	}
	recovery, err := adapter.BondRecovery(pinnedCallOpts(ctx, snap.Number))
	if err != nil {
		return false, err
	}
	return recovery.Disposition == model.BondDispositionRecoverable && recovery.Claimer == s.txOptsFactory.From(), nil
}

func (s *delivery) recoveryCall(
	ctx context.Context, app *model.Application, epoch uint64, target common.Address,
	snap txsender.BlockRef,
) (*plannedAction, error) {
	if !app.Enabled {
		return nil, &model.DeploymentRefusal{Conclusive: true, Cause: "local application is disabled"}
	}
	code, err := s.deliveryBackend.Code(ctx, app.IApplicationAddress, snap)
	if err != nil {
		return nil, err
	}
	if len(code) == 0 {
		return nil, &model.DeploymentRefusal{Cause: "registered application has no code"}
	}
	code, err = s.deliveryBackend.Code(ctx, s.txOptsFactory.From(), snap)
	if err != nil {
		return nil, err
	}
	if len(code) != 0 {
		return nil, errors.New("configured bond recipient has unsupported code")
	}
	abi, err := itournament.ITournamentMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	data, err := abi.Pack("tryRecoveringBond")
	if err != nil {
		return nil, err
	}
	call := s.call(app, epoch, recoverBond, target, data, new(big.Int), 0)
	call.CheckReturn = func(raw []byte) bool {
		v, e := abi.Unpack("tryRecoveringBond", raw)
		if e != nil || len(v) != 1 {
			return false
		}
		useful, ok := v[0].(bool)
		return ok && useful
	}
	consensus, err := s.adapterFactory.CreateDaveConsensusAdapter(app.IConsensusAddress)
	if err != nil {
		return nil, err
	}
	if linkErr := consensus.CheckDaveApplication(ctx, app.IApplicationAddress, snap); linkErr != nil {
		if txsender.PassInvalid(linkErr) || ctx.Err() != nil {
			return nil, linkErr
		}
		return nil, &model.DeploymentRefusal{Cause: linkErr.Error()}
	}
	return &call, nil
}

func (s *delivery) readABI(
	ctx context.Context, snap txsender.BlockRef, to common.Address, data []byte, outputs abi.Arguments,
) ([]any, error) {
	msg := ethereum.CallMsg{From: s.txOptsFactory.From(), To: &to, Data: data, Gas: maximumJoinGas}
	raw, err := s.deliveryBackend.Call(ctx, msg, snap)
	if err != nil {
		return nil, err
	}
	return outputs.Unpack(raw)
}
