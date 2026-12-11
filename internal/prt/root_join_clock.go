// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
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

const (
	rootJoinClockCondition        = "prt_root_join_clock_use"
	lateRootJoinCondition         = "prt_root_join_late"
	startBlockField               = "start_block"
	clockUseField                 = "clock_use"
	expectedUseField              = "expected_use"
	joinCloseBlockField           = "join_close_block"
	commitmentClockRemainingField = "commitment_clock_remaining_blocks"
	delayBudgetField              = "delay_budget_blocks"
	delayBudgetUsedField          = "delay_budget_used_blocks"
	delayBudgetRemainingField     = "delay_budget_remaining_blocks"
	delayBudgetExcessField        = "delay_budget_excess_blocks"
	delayBudgetErrorField         = "delay_budget_error"
)

// rootSeal is the current seal of an application in the policy view of the
// observer. firstLatest is the latest head of the first pass that showed the
// seal. It is nil for the first seal that the service sees for the
// application, unless an earlier pass saw the deployment with no code at the
// policy block.
type rootSeal struct {
	root        common.Address
	firstLatest *uint64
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

// observeRootSeal records the current seal of the application at each pass
// of the observer. A seal that replaces the seal of an earlier pass shows for
// the first time in this pass, so the latest head of this pass is its first
// latest head. If that read fails, the earlier seal stays and the next pass
// reads again.
func (s *Service) observeRootSeal(ctx context.Context, app *model.Application, root common.Address, facts txsender.BlockRef) {
	previous, seen := s.rootSeals[app.ID]
	if seen && previous.root == root {
		return
	}
	seal := rootSeal{root: root}
	if seen {
		latest, err := s.latestBlock(ctx, facts)
		if err != nil {
			if !txsender.ShutdownOnly(ctx, err) {
				s.Logger.Debug("PRT could not read the latest block for a new root seal", stageApplicationField, app.Name,
					stopRootTournamentField, root, observationBlockField, facts.Number, "error", err)
			}
			return
		}
		seal.firstLatest = new(latest.Number)
	}
	if s.rootSeals == nil {
		s.rootSeals = make(map[int64]rootSeal)
	}
	s.rootSeals[app.ID] = seal
}

// warnLateRootJoin checks the epoch that is sealed in the policy view while
// its root join window is open and the view has no join of the node. A check
// reads the latest view, and it warns if the node still owes the join there
// and the use is above the expected use. Without the first latest head of the
// seal, the first check comes at the first pass that finds the use above the
// expected use. With it, each pass checks until the node joins at latest or
// the use passes the expected use, at most the response budget in blocks. The
// next check of the root comes lateRootJoinWarningInterval later, so a join
// that the policy view does not show yet costs one check.
func (s *Service) warnLateRootJoin(ctx context.Context, app *model.Application, epoch *model.Epoch, closeBlock uint64,
	facts txsender.BlockRef, deployment deploymentSnapshot,
) {
	// One timer for each application and root. Only the current seal can warn.
	key := protectionNoticeKey{root: *epoch.TournamentAddress, kind: protectionLateRootJoin}
	for old := range s.protectionNotices[app.ID] {
		if old.kind == protectionLateRootJoin && old != key {
			delete(s.protectionNotices[app.ID], old)
		}
	}
	// A foreclosed application sends no root join.
	if app.IsForeclosed() || len(deployment.Evidence.Rows) == 0 {
		return
	}
	// The record keeps the earlier root while the latest read of the new seal fails.
	seal := s.rootSeals[app.ID]
	identity := protectionNoticeIdentity{epoch: epoch.Index}
	if seal.root != *epoch.TournamentAddress || !s.protectionNoticeDueAfter(app.ID, key, identity, lateRootJoinWarningInterval) {
		return
	}
	start, budget := epoch.LastBlock, deployment.Evidence.Rows[RootLevel].ResponseBudget
	// Without the first latest head, the use (latest - start) is more than the expected use
	// (latest - policy + budget) exactly when the policy head is more than budget blocks after the start.
	if seal.firstLatest == nil && facts.Number-start <= budget {
		return
	}
	latest, owed, err := s.rootJoinOwedAtLatest(ctx, app, epoch, facts)
	if err != nil {
		// No record: the next pass checks again.
		if !txsender.ShutdownOnly(ctx, err) {
			s.Logger.Debug("PRT could not check for a late root join", stageApplicationField, app.Name,
				stageEpochIndexField, epoch.Index, observationBlockField, facts.Number, "error", err)
		}
		return
	}
	// The node is late budget blocks after the first latest head of the seal. Without that
	// head, the expected use is the finality distance of this pass plus the budget.
	expected := latest.Number - facts.Number + budget
	if seal.firstLatest != nil {
		expected = *seal.firstLatest - start + budget
	}
	if owed && latest.Number-start <= expected {
		return // No record: the next pass checks again.
	}
	s.recordProtectionNotice(app.ID, key, identity)
	if !owed {
		return
	}
	var rest uint64
	if latest.Number < closeBlock {
		rest = closeBlock - latest.Number
	}
	fields := []any{stopNoticeConditionField, lateRootJoinCondition, stageApplicationField, app.Name,
		stageEpochIndexField, epoch.Index, stopRootTournamentField, *epoch.TournamentAddress,
		rootJoinCommitmentField, epoch.Commitment, startBlockField, start, "latest_block", latest.Number,
		observationBlockField, facts.Number, observationPolicyField, s.defaultBlock}
	if seal.firstLatest != nil {
		fields = append(fields, "first_observed_latest_block", *seal.firstLatest)
	}
	fields = append(fields, "response_budget", budget, clockUseField, latest.Number-start, expectedUseField, expected,
		"clock_rest", rest, joinCloseBlockField, closeBlock)
	s.Logger.Warn("The commitment of the node has not joined the root tournament, and the join uses more of the clock "+
		"than expected. A later join leaves less clock for the full dispute. This warning is not final.", fields...)
}

// rootJoinOwedAtLatest reports whether the node must join the root of the
// epoch and the local commitment has not joined at the latest head. The
// policy view does not show a join of the last finality distance yet.
func (s *Service) rootJoinOwedAtLatest(
	ctx context.Context, app *model.Application, epoch *model.Epoch, facts txsender.BlockRef,
) (txsender.BlockRef, bool, error) {
	state, err := s.repository.GetEpochCompletionState(ctx, app.IApplicationAddress.Hex(), epoch.Index)
	if err != nil {
		return txsender.BlockRef{}, false, err
	}
	if state == nil || state.Application == nil || state.Application.ID != app.ID || state.Epoch == nil ||
		state.Epoch.TournamentAddress == nil || *state.Epoch.TournamentAddress != *epoch.TournamentAddress {
		return txsender.BlockRef{}, false, fmt.Errorf("epoch %d completion state does not match the root: %w",
			epoch.Index, txsender.ErrInconclusive)
	}
	// The prefix rule of the publisher: after a stop, only the stop epoch gets a root join.
	if allowed, err := state.AllowsRootJoin(); err != nil || !allowed {
		return txsender.BlockRef{}, false, err
	}
	latest, err := s.latestBlock(ctx, facts)
	if err != nil {
		return txsender.BlockRef{}, false, err
	}
	if state.Epoch.Commitment == nil {
		return latest, true, nil // The local result is not ready, so the node sent no join.
	}
	adapter, err := s.adapterFactory.CreateTournamentAdapter(*epoch.TournamentAddress)
	if err != nil {
		return txsender.BlockRef{}, false, err
	}
	opts := pinnedCallOpts(withLiveBlock(ctx, latest.Number, latest.Hash), latest.Number)
	standing, err := adapter.CommitmentStanding(opts, *state.Epoch.Commitment)
	if err != nil {
		return txsender.BlockRef{}, false, err
	}
	return latest, !standing.Joined, nil
}

// latestBlock returns the latest head for a measure of the clock use. Under
// the latest policy, the observation block is that head.
func (s *Service) latestBlock(ctx context.Context, observed txsender.BlockRef) (txsender.BlockRef, error) {
	if s.defaultBlock == model.DefaultBlock_Latest {
		return observed, nil
	}
	header, err := s.client.HeaderByNumber(ctx, nil)
	if err != nil {
		return txsender.BlockRef{}, fmt.Errorf("read latest block: %w", err)
	}
	if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() < observed.Number {
		return txsender.BlockRef{}, fmt.Errorf("latest block is behind the observation block: %w", txsender.ErrInconclusive)
	}
	return txsender.BlockRef{Number: header.Number.Uint64(), Hash: header.Hash()}, nil
}
