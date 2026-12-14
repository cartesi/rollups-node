// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
)

// A root join uses blocks of the clock that the commitment has for the full
// dispute: the contract gives the joined commitment the root allowance minus
// the blocks from the tournament start to the join block. The node logs the
// remaining commitment clock and the use of the deployment's delay budget
// for each root join of its commitment. It warns while the join has not
// landed and the use is more than the expected use. The node can join only
// after its policy view shows the sealed root, and on a chain whose finality
// moves in steps that view can show the seal some blocks after the start. So
// the expected use is the use at the latest head of the first pass that showed
// the seal, plus the response budget of the root level. The first seal that
// the service sees for an application, for example after a restart, can be
// older than the service, unless an earlier pass saw no code at the policy
// block. Then the expected use is the finality distance
// (latest head minus policy head) plus the response budget.

// lateRootJoinWarningInterval repeats the late root join WARN for one root.
// The wait can continue for days, so a short interval fills the log.
const lateRootJoinWarningInterval = 10 * time.Minute
const lateJoinLatestBlockField = "latest_block"

const (
	rootJoinClockCondition         = "prt_root_join_clock_use"
	lateRootJoinCondition          = "prt_root_join_late"
	rootJoinTimingUnknownCondition = "prt_root_join_timing_unknown"
	firstObservedLatestBlockField  = "first_observed_latest_block"
	startBlockField                = "start_block"
	clockUseField                  = "clock_use"
	expectedUseField               = "expected_use"
	joinCloseBlockField            = "join_close_block"
	commitmentClockRemainingField  = "commitment_clock_remaining_blocks"
	delayBudgetField               = "delay_budget_blocks"
	delayBudgetUsedField           = "delay_budget_used_blocks"
	delayBudgetRemainingField      = "delay_budget_remaining_blocks"
	delayBudgetExcessField         = "delay_budget_excess_blocks"
	delayBudgetErrorField          = "delay_budget_error"
)

// rootSeal is the current seal of an application in the policy view of the
// observer. firstLatest is the latest head of the first pass that showed the
// seal. It is nil for the first seal that the service sees for the
// application, unless an earlier pass saw the deployment with no code at the
// policy block. resultUnknown is set only on the copy that one protection
// pass evaluates, when its epoch list failed. It is never stored.
type rootSeal struct {
	root           common.Address
	firstLatest    *uint64
	awaitingAnchor bool
	resultUnknown  bool
	latestFailure  time.Time
}

// logRootJoinClock logs the clock use of the root join of the local
// commitment. The observer calls it when it stores the join locator of the
// epoch, which occurs one time for each join.
func (s *Service) logRootJoinClock(
	ctx context.Context, app *model.Application, epoch *model.Epoch, join repository.EpochEvent, deployment deploymentSnapshot,
) {
	if !s.submissionEnabled || epoch.TournamentAddress == nil || join.Block < epoch.LastBlock {
		return
	}
	// The root tournament starts at the block that seals the epoch.
	use := join.Block - epoch.LastBlock
	fields := []any{stopNoticeConditionField, rootJoinClockCondition, stageApplicationField, app.Name,
		stageEpochIndexField, epoch.Index, stopRootTournamentField, *epoch.TournamentAddress,
		rootJoinCommitmentField, epoch.Commitment, startBlockField, epoch.LastBlock, "join_block", join.Block,
		"join_tx", join.TransactionHash, clockUseField, use}
	root, err := s.repository.GetTournament(ctx, app.IApplicationAddress.Hex(), epoch.TournamentAddress.Hex())
	if err == nil && (root == nil || root.ApplicationID != app.ID || root.EpochIndex != epoch.Index ||
		root.Address != *epoch.TournamentAddress || !isRootTournament(root) ||
		root.StartInstant != epoch.LastBlock || root.Allowance <= use) {
		err = errors.New("the stored root does not contain this join")
	}
	if err != nil {
		// The locator is stored one time, so log the use even without the root evidence.
		fields = append(fields, "allowance_error", err, delayBudgetErrorField, "root tournament evidence is unavailable")
		s.Logger.Info("The local commitment joined the root tournament", fields...)
		return
	}
	fields = append(fields, "allowance", root.Allowance, commitmentClockRemainingField, root.Allowance-use)
	if closeBlock, err := prtprotection.ClosingBlock(root.StartInstant, root.Allowance); err == nil {
		fields = append(fields, joinCloseBlockField, closeBlock)
	}
	if budget, err := rootJoinDelayBudget(root, deployment); err != nil {
		fields = append(fields, delayBudgetErrorField, err.Error())
	} else {
		used := min(use, budget)
		fields = append(fields, delayBudgetField, budget, delayBudgetUsedField, used,
			delayBudgetRemainingField, budget-used, delayBudgetExcessField, use-used)
	}
	s.Logger.Info("The local commitment joined the root tournament", fields...)
}

// The verified factory supplies immutable parameters for current and historical roots.
// The release budget formula applies when all rows use the same two budgets.
func rootJoinDelayBudget(root *model.Tournament, deployment deploymentSnapshot) (uint64, error) {
	evidence := deployment.Evidence
	levels := evidence.Count
	if deployment.Admission == nil || !deploymentAllowsVerdict(deployment.State) ||
		levels == 0 || levels != uint64(len(evidence.Rows)) {
		return 0, errors.New("verified tournament profile is unavailable")
	}
	profile := evidence.Rows[RootLevel]
	if root.MaxLevel != levels || root.Log2Step != profile.Log2Step || root.Height != profile.Height ||
		root.Allowance != profile.MaxAllowance {
		return 0, errors.New("stored root does not match the verified tournament profile")
	}
	for _, row := range evidence.Rows[1:] {
		if row.ResponseBudget != profile.ResponseBudget || row.CommitmentBudget != profile.CommitmentBudget {
			return 0, errors.New("verified tournament profile has asymmetric budgets")
		}
	}

	// C = A - 2G - (L-1)(T+2G). Combine the response terms, then
	// check each product against the available allowance before multiplying.
	if profile.ResponseBudget > root.Allowance/levels/2 {
		return 0, errors.New("response reserves exceed the root allowance")
	}
	budget := root.Allowance - 2*profile.ResponseBudget*levels
	if innerLevels := levels - 1; innerLevels > 0 {
		if profile.CommitmentBudget > budget/innerLevels {
			return 0, errors.New("commitment reserves exceed the root allowance after response reserves")
		}
		budget -= profile.CommitmentBudget * innerLevels
	}
	return budget, nil
}

// A replacement seal starts with its own pending anchor and latest failure timer.
func (s *Service) rememberRootSeal(appID int64, root common.Address) rootSeal {
	seal, seen := s.rootSeals[appID]
	if !seen || seal.root != root {
		seal = rootSeal{root: root, awaitingAnchor: seen}
		if s.rootSeals == nil {
			s.rootSeals = make(map[int64]rootSeal)
		}
		s.rootSeals[appID] = seal
	}
	return seal
}

// A failed latest read leaves the anchor pending for the next pass.
func (s *Service) observeRootSeal(ctx context.Context, app *model.Application, root common.Address, facts txsender.BlockRef) {
	seal := s.rememberRootSeal(app.ID, root)
	if !seal.awaitingAnchor {
		return
	}
	latest := s.readSealLatest(ctx, app.ID, root, facts)
	if latest.err != nil {
		if !txsender.ShutdownOnly(ctx, latest.err) {
			s.Logger.Debug("PRT could not read the latest block for a new root seal", stageApplicationField, app.Name,
				stopRootTournamentField, root, observationBlockField, facts.Number, "error", latest.err)
		}
		return
	}
	seal = s.rootSeals[app.ID]
	seal.firstLatest, seal.awaitingAnchor = new(latest.head.Number), false
	s.rootSeals[app.ID] = seal
}

const rootJoinSeen = "joined"
const rootJoinLatestUnavailable = "latest unavailable"

// While a warning for an open window is rate-limited, read only the header.
// The transition to a closed window can warn before the timer runs out.
func (s *Service) warnLateRootJoin(ctx context.Context, app *model.Application, epoch *model.Epoch, closeBlock uint64,
	facts txsender.BlockRef, deployment deploymentSnapshot,
) {
	key := protectionNoticeKey{root: *epoch.TournamentAddress, kind: protectionLateRootJoin}
	for old := range s.protectionNotices[app.ID] {
		if old.kind == protectionLateRootJoin && old != key {
			delete(s.protectionNotices[app.ID], old)
		}
	}
	if app.IsForeclosed() || len(deployment.Evidence.Rows) == 0 {
		return
	}
	previous := s.protectionNotices[app.ID][key]
	repeatDue := previous.identity.epoch != epoch.Index || time.Since(previous.warnedAt) >= lateRootJoinWarningInterval
	if !repeatDue && (previous.identity.closed || previous.identity.cause == rootJoinSeen) {
		return
	}
	seal := s.rootSeals[app.ID]
	if seal.root != *epoch.TournamentAddress {
		seal = rootSeal{}
	}
	start, budget := epoch.LastBlock, deployment.Evidence.Rows[RootLevel].ResponseBudget
	policyWarning := sealWarningAt(seal, start, budget, closeBlock, facts.Number, sealLatestSample{})
	if seal.firstLatest == nil && !seal.awaitingAnchor && policyWarning == sealWithinGrace {
		return
	}

	var latest sealLatestSample
	if !repeatDue {
		latest = s.readSealLatest(ctx, app.ID, *epoch.TournamentAddress, facts)
		warning := sealWarningAt(seal, start, budget, closeBlock, facts.Number, latest)
		overdueAfterError := previous.identity.cause == rootJoinLatestUnavailable && warning == sealOverdue
		if warning != sealWindowClosed && !overdueAfterError {
			return
		}
	}
	commitment, allowed, err := s.rootJoinCommitment(ctx, app, epoch)
	if err != nil {
		s.logLateRootJoinCheckError(ctx, app, epoch, facts, err)
		return
	}
	if !allowed {
		s.recordProtectionNotice(app.ID, key, protectionNoticeIdentity{epoch: epoch.Index, cause: rootJoinSeen})
		return
	}
	if repeatDue {
		latest = s.readSealLatest(ctx, app.ID, *epoch.TournamentAddress, facts)
	}
	warning := sealWarningAt(seal, start, budget, closeBlock, facts.Number, latest)
	head := facts
	if latest.err != nil {
		if txsender.ShutdownOnly(ctx, latest.err) || warning == sealWithinGrace {
			return
		}
		if warning == sealLatestUnavailable {
			if previous.identity.cause == rootJoinSeen {
				return
			}
			s.recordProtectionNotice(app.ID, key, protectionNoticeIdentity{epoch: epoch.Index, cause: rootJoinLatestUnavailable})
			fields := []any{stopNoticeConditionField, rootJoinTimingUnknownCondition,
				stageApplicationField, app.Name, stageEpochIndexField, epoch.Index, stopRootTournamentField, *epoch.TournamentAddress,
				observationBlockField, facts.Number, observationPolicyField, s.defaultBlock,
				joinCloseBlockField, closeBlock, "latest_block_error", latest.err}
			if seal.firstLatest != nil {
				fields = append(fields, firstObservedLatestBlockField, *seal.firstLatest)
			}
			s.Logger.Warn("PRT could not determine root join timing at latest", fields...)
			return
		}
	} else {
		head = *latest.head
	}
	owed, err := s.rootJoinOwedAt(ctx, *epoch.TournamentAddress, commitment, head)
	if err != nil {
		s.logLateRootJoinCheckError(ctx, app, epoch, facts, err)
		return
	}
	if !owed {
		s.recordProtectionNotice(app.ID, key, protectionNoticeIdentity{epoch: epoch.Index, cause: rootJoinSeen})
		return
	}
	if warning == sealWithinGrace {
		return
	}
	closed := warning == sealWindowClosed
	s.recordProtectionNotice(app.ID, key, protectionNoticeIdentity{epoch: epoch.Index, closed: closed})
	rest := closeBlock - min(closeBlock, head.Number)
	offset := head.Number - facts.Number
	if seal.firstLatest != nil && *seal.firstLatest >= start {
		offset = *seal.firstLatest - start
	}
	message := "The commitment of the node has not joined the root tournament, and the join uses more of the clock " +
		"than expected. A later join leaves less clock for the full dispute. This warning is not final."
	fields := []any{stopNoticeConditionField, lateRootJoinCondition, stageApplicationField, app.Name,
		stageEpochIndexField, epoch.Index, stopRootTournamentField, *epoch.TournamentAddress,
		rootJoinCommitmentField, commitment, startBlockField, start,
		observationBlockField, facts.Number, observationPolicyField, s.defaultBlock}
	switch {
	case latest.err != nil:
		message = "The policy view shows an overdue root join. The node could not check the join at latest."
		fields = append(fields, "latest_block_error", latest.err)
	case closed:
		message = "The commitment of the node has not joined the root tournament, and its join window closed in the latest view."
	}
	if latest.head != nil {
		fields = append(fields, lateJoinLatestBlockField, head.Number)
	}
	if seal.firstLatest != nil {
		fields = append(fields, firstObservedLatestBlockField, *seal.firstLatest)
	}
	if budget <= math.MaxUint64-offset {
		fields = append(fields, expectedUseField, offset+budget)
	}
	fields = append(fields, "response_budget", budget, clockUseField, head.Number-start,
		"clock_rest", rest, joinCloseBlockField, closeBlock)
	s.Logger.Warn(message, fields...)
}

func (s *Service) logLateRootJoinCheckError(ctx context.Context, app *model.Application, epoch *model.Epoch,
	facts txsender.BlockRef, err error,
) {
	if !txsender.ShutdownOnly(ctx, err) {
		s.Logger.Debug("PRT could not check for a late root join", stageApplicationField, app.Name,
			stageEpochIndexField, epoch.Index, observationBlockField, facts.Number, "error", err)
	}
}

func (s *Service) rootJoinCommitment(ctx context.Context, app *model.Application, epoch *model.Epoch) (*common.Hash, bool, error) {
	state, err := s.repository.GetEpochCompletionState(ctx, app.IApplicationAddress.Hex(), epoch.Index)
	if err != nil {
		return nil, false, err
	}
	if state == nil || state.Application == nil || state.Application.ID != app.ID || state.Epoch == nil ||
		state.Epoch.TournamentAddress == nil || *state.Epoch.TournamentAddress != *epoch.TournamentAddress {
		return nil, false, fmt.Errorf("epoch %d completion state does not match the root: %w",
			epoch.Index, txsender.ErrInconclusive)
	}
	// The prefix rule of the publisher: after a stop, only the stop epoch gets a root join.
	allowed, err := state.AllowsRootJoin()
	return state.Epoch.Commitment, allowed, err
}

// rootJoinOwedAt checks the eligible commitment at one pinned head.
func (s *Service) rootJoinOwedAt(ctx context.Context, root common.Address, commitment *common.Hash, head txsender.BlockRef) (bool, error) {
	if commitment == nil {
		return true, nil // The local result is not ready, so the node sent no join.
	}
	adapter, err := s.adapterFactory.CreateTournamentAdapter(root)
	if err != nil {
		return false, err
	}
	opts := pinnedCallOpts(withLiveBlock(ctx, head.Number, head.Hash), head.Number)
	standing, err := adapter.CommitmentStanding(opts, *commitment)
	return !standing.Joined, err
}

type observationLatestKey struct{}

type observationLatest struct {
	appID  int64
	policy txsender.BlockRef
	read   func() (txsender.BlockRef, error)
}

// The observer shares a single latest read across the pass. A cached error
// also keeps all three consumers on the same evidence for this application pass.
func (s *Service) withObservationLatest(ctx context.Context, appID int64, facts txsender.BlockRef) context.Context {
	if sample, ok := ctx.Value(observationLatestKey{}).(observationLatest); ok && sample.appID == appID && sample.policy == facts {
		return ctx
	}
	sample := observationLatest{appID: appID, policy: facts, read: sync.OnceValues(func() (txsender.BlockRef, error) {
		return s.readLatestBlock(ctx, facts)
	})}
	return context.WithValue(ctx, observationLatestKey{}, sample)
}

// latestBlock returns the latest head for a measure of the clock use. Under
// the latest policy, the observation block is that head.
func (s *Service) latestBlock(ctx context.Context, observed txsender.BlockRef) (txsender.BlockRef, error) {
	if s.defaultBlock == model.DefaultBlock_Latest {
		return observed, nil
	}
	if sample, ok := ctx.Value(observationLatestKey{}).(observationLatest); ok && sample.policy == observed {
		return sample.read()
	}
	return s.readLatestBlock(ctx, observed)
}

func (s *Service) readLatestBlock(ctx context.Context, observed txsender.BlockRef) (txsender.BlockRef, error) {
	header, err := s.client.HeaderByNumber(ctx, nil)
	if err != nil {
		return txsender.BlockRef{}, fmt.Errorf("read latest block: %w", err)
	}
	if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() < observed.Number {
		return txsender.BlockRef{}, fmt.Errorf("latest block is behind the observation block: %w", txsender.ErrInconclusive)
	}
	return txsender.BlockRef{Number: header.Number.Uint64(), Hash: header.Hash()}, nil
}
