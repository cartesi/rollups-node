// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"log/slog"
	"strconv"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
)

// Callers establish deployment compatibility before comparing tournament geometry.
// The descriptor, the registered layout and the checked factory row must agree.
func matchesCheckedTournament(snapshot deploymentSnapshot, layout model.PRTLayout, level, log2step, height uint64,
	kind model.TournamentKind,
) bool {
	if uint64(len(snapshot.Evidence.Rows)) != model.TournamentLevelCount ||
		!layout.MatchesTournamentLevel(level, log2step, height) {
		return false
	}
	row := snapshot.Evidence.Rows[level]
	if row.Levels != model.TournamentLevelCount || row.Log2Step != log2step || row.Height != height {
		return false
	}
	if level == uint64(RootLevel) {
		return kind == model.TournamentKindNonLeaf
	}
	return kind == model.TournamentKindLeaf
}

func matchesStoredTournament(snapshot deploymentSnapshot, layout model.PRTLayout, level uint64, t *model.Tournament) bool {
	return t.Level == level && t.MaxLevel == model.TournamentLevelCount &&
		matchesCheckedTournament(snapshot, layout, t.Level, t.Log2Step, t.Height, t.Kind)
}

func matchesLiveRootDescriptor(snapshot deploymentSnapshot, layout model.PRTLayout, descriptor TournamentDescriptor) bool {
	return descriptor.Level == uint64(RootLevel) && descriptor.BaseCycle != nil && descriptor.BaseCycle.Sign() == 0 &&
		matchesCheckedTournament(snapshot, layout, descriptor.Level, descriptor.Log2Stride, descriptor.Height, descriptor.Kind)
}

const (
	descriptorMismatchCondition   = "prt_tournament_descriptor_mismatch"
	descriptorClockAvailableField = "clock_available"
	descriptorDeadlineBlockField  = "deadline_block"
	descriptorBlockField          = "block"
	descriptorBlockHashField      = "block_hash"
)

// End is zero when the clock is unknown. Match is zero for a root join or
// sentry declaration. A child join or return uses the parent's match ID.
type descriptorObligation struct {
	Match common.Hash
	End   uint64
	Kind  string
}

func (obligation descriptorObligation) fields() []any {
	fields := []any{descriptorDeadlineBlockField, obligation.End, descriptorClockAvailableField, obligation.End != 0}
	if obligation.Match != (common.Hash{}) {
		fields = append(fields, "match", obligation.Match)
	}
	if obligation.Kind != "" {
		fields = append(fields, "obligation", obligation.Kind)
	}
	return fields
}

// Keep unknown clocks and omit obligations with no block left for publication.
func appendDescriptorObligation(open []descriptorObligation, head uint64, obligation descriptorObligation) []descriptorObligation {
	if obligation.End == 0 || canIncludeBefore(head, 1, obligation.End) {
		return append(open, obligation)
	}
	return open
}

// Use the authenticated match batch even on the first planning pass after a restart.
// Only the caller that reads child clocks can replace an unknown sealed-match clock.
func descriptorMatchObligations(
	batch *repository.TournamentEventBatch, local common.Hash, head uint64, childClocksRead bool,
) []descriptorObligation {
	var open []descriptorObligation
	if local == (common.Hash{}) {
		return open
	}
	participants := make(map[common.Hash]*model.Commitment, len(batch.Commitments))
	for _, commitment := range batch.Commitments {
		participants[commitment.Commitment] = commitment
	}
	own := participants[local]
	for _, match := range batch.Matches {
		side := matchSide(match, local)
		if side == "" || match.Snapshot.Phase == model.MatchPhaseUninitialized {
			continue
		}
		var end uint64
		switch match.Snapshot.Phase { //nolint:exhaustive // Other active phases use the commitment clocks.
		case model.MatchPhaseSealed:
			if match.LeafSeal == nil {
				if !childClocksRead {
					open = append(open, descriptorObligation{Match: match.IDHash})
				}
				continue
			}
			ownEnd, otherEnd := match.LeafSeal.DeadlineOne, match.LeafSeal.DeadlineTwo
			if side == model.CommitmentSideTwo {
				ownEnd, otherEnd = otherEnd, ownEnd
			}
			if ownEnd == 0 || otherEnd == 0 {
				open = append(open, descriptorObligation{Match: match.IDHash})
				continue
			}
			open = appendDescriptorObligation(open, head, descriptorObligation{
				Match: match.IDHash, End: min(ownEnd, otherEnd), Kind: "leaf_proof",
			})
			// The alert reports any window with a block left for publication.
			// Signer reservations also require the estimated publication time.
			if otherEnd < ownEnd && canIncludeBefore(max(head, otherEnd), 1, ownEnd) {
				open = append(open, descriptorObligation{Match: match.IDHash, End: ownEnd, Kind: "leaf_timeout"})
			}
			continue
		default:
			other := match.CommitmentOne
			if side == model.CommitmentSideOne {
				other = match.CommitmentTwo
			}
			opponent := participants[other]
			if own != nil && opponent != nil {
				end = observedDisputeDeadline(disputeStanding(own), disputeStanding(opponent))
			}
		}
		open = appendDescriptorObligation(open, head, descriptorObligation{Match: match.IDHash, End: end})
	}
	return open
}

// A warning from another action must not hide this action's clock.
func descriptorWarningKey(app *model.Application, epoch uint64, target common.Address, caller actionKind) planningWarningKey {
	return planningWarningKey{
		action:    actionID{ApplicationID: app.ID, Application: app.IApplicationAddress, Epoch: epoch, Target: target, Kind: defendDispute},
		condition: descriptorMismatchCondition + ":" + actionName(caller),
	}
}

func (s *delivery) rootDescriptorObligations(
	ctx context.Context, path disputePath, rootView recentTournament, local common.Hash,
) []descriptorObligation {
	batch := rootView.batch
	key := descriptorWarningKey(path.app, path.epoch.Index, batch.Tournament.Address, defendDispute)
	// An empty inventory gives no alert and leaves the next tick free to read again.
	if local == (common.Hash{}) || !warningDue(s.diagnostics.planningWarnings[key]) {
		return nil
	}
	open := descriptorMatchObligations(batch, local, path.head.Number, true)
	// The first pass omits sealed matches without seal evidence. Keep each
	// clock unknown here until a child read supplies its obligations.
	childClocks := make(map[common.Hash][]descriptorObligation)
	for _, match := range batch.Matches {
		if match.Snapshot.Phase == model.MatchPhaseSealed && match.LeafSeal == nil && matchSide(match, local) != "" {
			childClocks[match.IDHash] = []descriptorObligation{{Match: match.IDHash}}
		}
	}
	if len(childClocks) == 0 {
		return open
	}
	// Keep the unknown clock when the child cannot be verified. That local
	// evidence failure must not enter the candidate scan's error set.
	_, _ = s.planDisputeChildren(ctx, path, rootView, disputeOpening{}, local, nil, childClocks)
	for _, match := range batch.Matches {
		open = append(open, childClocks[match.IDHash]...)
	}
	return open
}

// The caller checks InnerResult with planChildReturn first.
func (s *delivery) childDescriptorObligations(
	ctx context.Context, path disputePath, parent *model.Match, batch *repository.TournamentEventBatch,
	decision disputeDecision, expectedEnd *common.Hash, canJoin bool, closes uint64,
) []descriptorObligation {
	child := batch.Tournament
	head := path.head.Number
	switch {
	case decision.move == returnDisputeChild:
		return appendDescriptorObligation(nil, head, descriptorObligation{
			Match: parent.IDHash, End: decision.expiresAt, Kind: "child_return",
		})
	case child.Snapshot.InnerResult.Disposition != model.InnerTournamentUnsettled || expectedEnd == nil:
		return nil
	}
	key := repository.ChildOpeningKey{ApplicationID: path.app.ID, EpochIndex: path.epoch.Index, BaseCycle: child.BaseCycle}
	state, err := s.childCollection(ctx, key, child.InitialHash, *expectedEnd)
	if err != nil {
		return []descriptorObligation{{Match: parent.IDHash}}
	}
	opening := state.opening
	if opening == nil {
		opening = state.pending
	}
	if opening != nil && opening.Valid() && opening.InitialHash == child.InitialHash && opening.FinalStateHash == *expectedEnd {
		joined := commitmentOnPath(batch.Commitments, opening.Root)
		if joined != nil && joined.FinalStateHash == *expectedEnd {
			return descriptorMatchObligations(batch, joined.Commitment, head, false)
		}
	}
	if canJoin {
		return []descriptorObligation{{Match: parent.IDHash, End: closes, Kind: "child_join"}}
	}
	return nil
}

func childExpectedFinalState(parent *model.Match, child *model.Tournament, localParent common.Hash) *common.Hash {
	switch matchSide(parent, localParent) {
	case model.CommitmentSideOne:
		return child.ContestedFinalStateOne
	case model.CommitmentSideTwo:
		return child.ContestedFinalStateTwo
	default:
		return nil
	}
}

func (s *delivery) warnDescriptorMismatch(
	app *model.Application, epoch uint64, block txsender.BlockRef, target common.Address,
	assessment deploymentSnapshot, layout model.PRTLayout, level, log2step, height uint64,
	kind model.TournamentKind, caller actionKind, open []descriptorObligation,
) {
	if len(open) == 0 || !s.planningWarningDue(descriptorWarningKey(app, epoch, target, caller)) {
		return
	}
	fields := []any{stopNoticeConditionField, descriptorMismatchCondition,
		disputeApplicationField, app.Name, stageAddressField, app.IApplicationAddress,
		stageEpochIndexField, epoch, disputeTournamentField, target,
		descriptorBlockField, block.Number, descriptorBlockHashField, block.Hash,
		"registered_root_log2step", layout.RootLog2Step(), "level", level, "log2step", log2step, "height", height,
		"kind", kind}
	if expectedStep, expectedHeight, err := layout.TournamentLevelGeometry(level); err == nil {
		fields = append(fields, "expected_log2step", expectedStep, "expected_height", expectedHeight)
	}
	checked := assessment.Evidence.Rows
	if level < uint64(len(checked)) {
		fields = append(fields, "factory_log2step", checked[level].Log2Step, "factory_height", checked[level].Height)
	}
	if len(open) == 1 {
		fields = append(fields, open[0].fields()...)
	} else {
		obligations := make([]any, 0, len(open))
		for i, clock := range open {
			obligations = append(obligations, slog.Group(strconv.Itoa(i), clock.fields()...))
		}
		fields = append(fields, slog.Group("obligations", obligations...))
	}
	s.Logger.Warn("PRT protection waits for the tournament descriptor to match the checked factory row", fields...)
}

func descriptorJoinEnd(start, allowance, head uint64) (uint64, bool) {
	// A clock that starts after the read block is inconsistent evidence.
	if start > head {
		return 0, false
	}
	deadline, err := prtprotection.ClosingBlock(start, allowance)
	return deadline, err == nil
}
