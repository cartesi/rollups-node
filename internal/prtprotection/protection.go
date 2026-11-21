// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

// Package prtprotection reports the remaining opportunity to protect sealed epochs.
package prtprotection

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
)

// Repository supplies sealed roots and their stored clock metadata.
type Repository interface {
	ListEpochs(context.Context, string, repository.EpochFilter, repository.Pagination, bool) ([]*model.Epoch, uint64, error)
	GetTournament(context.Context, string, string) (*model.Tournament, error)
}

// Clock retains the identity and provenance of one protection deadline.
// A nil ClosingBlock means that numerical clock evidence is unavailable.
type Clock struct {
	EpochIndex   uint64
	Root         common.Address
	ClosingBlock *uint64
	Commitment   *common.Hash
	Source       string
	Err          error
	// A FAILED stop requires evidence that the local commitment is absent.
	LocalJoinErr error
}

// ClosingBlock derives the exclusive end of the root's join window.
func ClosingBlock(start, allowance uint64) (uint64, error) {
	if allowance > math.MaxUint64-start {
		return 0, errors.New("root protection deadline overflows uint64")
	}
	return start + allowance, nil
}

// StoredClocks reads each open obligation without discarding siblings on error.
// Stored metadata does not establish current chain canonicality or freshness.
func StoredClocks(ctx context.Context, repo Repository, app *model.Application, firstEpoch uint64) ([]Clock, error) {
	return storedClocks(ctx, repo, app, firstEpoch, false)
}

func storedClocks(
	ctx context.Context, repo Repository, app *model.Application, firstEpoch uint64, unjoinedOnly bool,
) ([]Clock, error) {
	statuses := model.NonTerminalEpochStatuses()
	epochs, _, err := repo.ListEpochs(ctx, app.IApplicationAddress.Hex(), repository.EpochFilter{
		HasTournament: new(true), Status: statuses,
	}, repository.Pagination{}, false)
	if err != nil {
		return nil, err
	}
	clocks := make([]Clock, 0, len(epochs))
	for _, epoch := range epochs {
		if epoch.Index < firstEpoch || epoch.TournamentAddress == nil || epoch.AcceptedAtBlock != nil ||
			!slices.Contains(statuses, epoch.Status) {
			continue
		}
		// The saved view can lag a join by another party. Leave epochs with
		// a local commitment to the observer's pinned standing check.
		if unjoinedOnly && epoch.Commitment != nil {
			continue
		}
		clocks = append(clocks, storedRootClock(ctx, repo, app, epoch))
	}
	return clocks, nil
}

// StoredEpochClock reads the clock of the requested epoch only.
func StoredEpochClock(ctx context.Context, repo Repository, app *model.Application, index uint64) (*Clock, error) {
	epochs, _, err := repo.ListEpochs(ctx, app.IApplicationAddress.Hex(), repository.EpochFilter{
		HasTournament: new(true), IndexRange: &repository.Range{Start: index, End: index},
	}, repository.Pagination{Limit: 1}, false)
	if err != nil || len(epochs) == 0 {
		return nil, err
	}
	epoch := epochs[0]
	if epoch.Index != index || epoch.TournamentAddress == nil {
		return nil, errors.New("stored epoch does not match the requested root")
	}
	clock := storedRootClock(ctx, repo, app, epoch)
	return &clock, nil
}

func storedRootClock(ctx context.Context, repo Repository, app *model.Application, epoch *model.Epoch) Clock {
	clock := Clock{EpochIndex: epoch.Index, Root: *epoch.TournamentAddress, Source: "stored root descriptor"}
	if epoch.SubmittedAtBlock != nil {
		clock.Commitment = epoch.Commitment
		return ReadStoredCommitmentClock(ctx, repo, app, clock, 0)
	}
	root, readErr := repo.GetTournament(ctx, app.IApplicationAddress.Hex(), clock.Root.Hex())
	switch {
	case readErr != nil:
		clock.Err = readErr
	case root == nil:
		clock.Err = errors.New("root descriptor is not stored")
	case epoch.ApplicationID != app.ID || root.ApplicationID != app.ID || root.EpochIndex != epoch.Index ||
		root.Address != clock.Root || root.Level != 0 || root.StartInstant != epoch.LastBlock:
		clock.Err = errors.New("stored root descriptor does not match the sealed epoch")
	default:
		closeBlock, addErr := ClosingBlock(root.StartInstant, root.Allowance)
		clock.Err = addErr
		if addErr == nil {
			clock.ClosingBlock = new(closeBlock)
		}
	}
	return clock
}

type commitmentReader interface {
	GetCommitment(context.Context, string, uint64, string, string) (*model.Commitment, error)
}

// ErrCommitmentClockUncovered means that the stored view does not cover the requested block.
var ErrCommitmentClockUncovered = errors.New("joined commitment clock has no observation coverage")

// ReadStoredCommitmentClock resolves the clock of an observed joined commitment.
func ReadStoredCommitmentClock(
	ctx context.Context, repo Repository, app *model.Application, clock Clock, through uint64,
) Clock {
	clock.ClosingBlock = nil
	clock.Source = "stored commitment snapshot"
	reader, ok := repo.(commitmentReader)
	if !ok || clock.Commitment == nil {
		clock.Err = errors.New("joined commitment clock is unavailable")
		return clock
	}
	commitment, err := reader.GetCommitment(ctx, app.IApplicationAddress.Hex(), clock.EpochIndex, clock.Root.Hex(), clock.Commitment.Hex())
	switch {
	case err != nil:
		clock.Err = err
	case commitment == nil || commitment.Snapshot.AsOfBlock == 0 ||
		through != 0 && commitment.Snapshot.AsOfBlock != through:
		clock.Err = ErrCommitmentClockUncovered
	case !commitment.Snapshot.ClockRunning || commitment.Snapshot.ClockDeadline == 0:
		clock.Err = errors.New("joined commitment clock is stopped or paused")
	default:
		clock.Err = nil
		clock.ClosingBlock = new(commitment.Snapshot.ClockDeadline)
	}
	return clock
}

// ReportClock reports an automatic stop for one identified sealed root.
func ReportClock(logger *slog.Logger, app *model.Application, clock Clock, cause error, fields ...any) {
	logger.Error("PRT protection stopped", append(clockLogFields(app, clock, cause), fields...)...)
}

// ReportClockWait reports a protection wait for one identified sealed root.
func ReportClockWait(logger *slog.Logger, app *model.Application, clock Clock, cause error, fields ...any) {
	logger.Warn("PRT protection waits for evidence", append(clockLogFields(app, clock, cause), fields...)...)
}

func clockLogFields(app *model.Application, clock Clock, cause error) []any {
	attrs := []any{"application", app.Name, "address", app.IApplicationAddress, "epoch_index", clock.EpochIndex,
		"root_tournament", clock.Root, "cause", cause, "clock_source", clock.Source, "clock_available", clock.ClosingBlock != nil}
	if clock.Commitment != nil {
		attrs = append(attrs, "commitment", *clock.Commitment)
	}
	if clock.ClosingBlock != nil {
		field := "join_close_block"
		if clock.Commitment != nil {
			field = "commitment_close_block"
		}
		attrs = append(attrs, field, *clock.ClosingBlock)
	}
	if clock.Err != nil {
		attrs = append(attrs, "clock_error", clock.Err)
	}
	return attrs
}

// ReportUnavailable reports unavailable discovery without inventing root identity.
func ReportUnavailable(logger *slog.Logger, app *model.Application, cause error) {
	logger.Error("PRT protection deadline discovery unavailable", "application", app.Name, "address", app.IApplicationAddress,
		"cause", cause, "clock_available", false, "clock_source", "unavailable")
}

// ReportStop reports the affected open obligations without changing service state.
func ReportStop(ctx context.Context, logger *slog.Logger, repo Repository, app *model.Application, firstEpoch uint64, cause error) {
	reportStop(ctx, logger, repo, app, firstEpoch, cause, false)
}

// ReportFailedStop reports the loss of new root joins while the application is
// fenced as FAILED. A verified join by any party can still be defended.
func ReportFailedStop(ctx context.Context, logger *slog.Logger, repo Repository, app *model.Application, cause error) {
	if !app.IsForeclosed() {
		reportStop(ctx, logger, repo, app, 0, cause, true)
	}
}

func reportStop(
	ctx context.Context, logger *slog.Logger, repo Repository, app *model.Application, firstEpoch uint64, cause error, unjoinedOnly bool,
) {
	if !app.IsDaveConsensus() {
		return
	}
	clocks, err := storedClocks(ctx, repo, app, firstEpoch, unjoinedOnly)
	if err != nil {
		ReportUnavailable(logger, app, errors.Join(cause, err))
	}
	for _, clock := range clocks {
		ReportClock(logger, app, clock, cause)
	}
}

// ReportGlobalUnavailable reports a service stop without delaying it for discovery.
func ReportGlobalUnavailable(logger *slog.Logger, cause error) {
	logger.Error("PRT global protection deadline inventory unavailable",
		"affected_applications", "all enabled PRT applications", "cause", cause,
		"clock_available", false, "clock_source", "unavailable")
}
