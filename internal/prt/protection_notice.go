// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/txsender"
)

// Prune only stop and backlog notices. Other observers own their notice lifetimes.
func (s *Service) reportProtectionStops(ctx context.Context, app *model.Application, clocks []prtprotection.Clock,
	facts txsender.BlockRef, state deploymentState, deploymentErr error,
) {
	if txsender.ShutdownOnly(ctx, deploymentErr) {
		return
	}
	first, stopErr := s.protectionStopBoundary(ctx, app, clocks)
	if len(clocks) > 0 && !txsender.ShutdownOnly(ctx, stopErr) {
		s.reportProtectionDiscovery(app, protectionBoundaryDiscovery, stopErr)
	}
	current := make(map[protectionNoticeKey]struct{})
	assessment := s.deployments.capture(deploymentIdentity(app)).snapshot
	assessment.State = state
	assessmentCause := assessment.Cause
	var linkAction []any
	if assessmentCause == deploymentCauseApplicationLinkMismatch {
		linkAction = []any{"operator_action", "Re-register with the correct contract links"}
	}
	linkNotice := protectionNoticeKey{kind: protectionApplicationLinks}
	if len(clocks) == 0 && errors.Is(deploymentErr, errApplicationLinkWait) {
		if ctx.Err() == nil && s.protectionNoticeDue(app.ID, linkNotice, protectionNoticeIdentity{cause: string(assessmentCause)}) {
			s.Logger.With(stageApplicationField, app.Name, "reason", assessmentCause).
				Warn("PRT deployment verification waits for evidence", linkAction...)
		}
	} else {
		delete(s.protectionNotices[app.ID], linkNotice)
	}
	for _, clock := range clocks {
		current[protectionNoticeKey{root: clock.Root, kind: protectionBacklog}] = struct{}{}
		current[protectionNoticeKey{root: clock.Root, kind: protectionBacklogInfo}] = struct{}{}
		var cause error
		if first != nil && clock.EpochIndex >= *first {
			// FAILED withholds new root joins. An already checked and joined
			// commitment can still be defended, regardless of who joined it.
			failedUnjoined := !app.IsForeclosed() && clock.Commitment == nil && clock.LocalJoinErr == nil
			if app.Status != model.ApplicationStatus_OK && (app.Status != model.ApplicationStatus_Failed || failedUnjoined) {
				cause = fmt.Errorf("application status %s", app.Status)
				if app.Reason != nil {
					cause = fmt.Errorf("application status %s: %s", app.Status, *app.Reason)
				}
			}
			if s.publicationStopped() {
				cause = errors.Join(cause, s.publicationFailure())
			}
		}
		identity := protectionNoticeIdentity{epoch: clock.EpochIndex}
		if cause != nil {
			identity.cause = cause.Error()
		}
		stopped := cause != nil || state == deploymentGeneration || assessmentCause == deploymentCauseIdentityInvalid
		if state != deploymentCompatible {
			identity.cause += "|deployment " + string(state)
			identity.cause += ":" + string(assessmentCause)
			detail := deploymentErr
			if state == deploymentNone {
				detail = errors.Join(txsender.ErrInconclusive, detail)
			}
			cause = errors.Join(cause, fmt.Errorf("deployment assessment %s", state), detail)
		}
		if cause == nil {
			continue
		}
		identity = protectionClockIdentity(identity, clock, facts)
		key := protectionNoticeKey{root: clock.Root, kind: protectionRootStop}
		if s.protectionNoticeDue(app.ID, key, identity) {
			fields := []any{observationBlockField, facts.Number}
			if state != deploymentCompatible {
				fields = append(fields, deploymentLogFields(assessment)...)
				fields = append(fields, linkAction...)
			}
			if stopped {
				prtprotection.ReportClock(s.Logger, app, clock, cause, fields...)
			} else {
				prtprotection.ReportClockWait(s.Logger, app, clock, cause, fields...)
			}
		}
		current[key] = struct{}{}
	}
	for key := range s.protectionNotices[app.ID] {
		if key.kind != protectionRootStop && key.kind != protectionBacklog && key.kind != protectionBacklogInfo {
			continue
		}
		if _, present := current[key]; !present {
			delete(s.protectionNotices[app.ID], key)
		}
	}
	if len(s.protectionNotices[app.ID]) == 0 {
		delete(s.protectionNotices, app.ID)
	}
}

// Report recoverable bonds from the same stored inventory used by observation.
func (s *Service) reportIncompatibleBonds(app *model.Application, stored []*model.Tournament, facts txsender.BlockRef,
	assessment deploymentSnapshot,
) {
	current := make(map[protectionNoticeKey]struct{})
	if assessment.State == deploymentGeneration && s.txOptsFactory != nil {
		signer := s.txOptsFactory.From()
		for _, root := range stored {
			bond := root.Snapshot.BondRecovery
			if root.Level != 0 || root.Snapshot.AsOfBlock == 0 || root.Snapshot.AsOfBlock > facts.Number ||
				bond.Disposition != model.BondDispositionRecoverable || bond.Claimer == nil || *bond.Claimer != signer {
				continue
			}
			key := protectionNoticeKey{kind: protectionBondBlocked, root: root.Address}
			current[key] = struct{}{}
			identity := protectionNoticeIdentity{cause: string(assessment.Cause), epoch: root.EpochIndex}
			if s.protectionNoticeDue(app.ID, key, identity) {
				fields := []any{stageApplicationField, app.Name, stageAddressField, app.IApplicationAddress,
					stageEpochIndexField, root.EpochIndex, stopRootTournamentField, root.Address,
					"bond_claimer", signer, "bond_observation_block", root.Snapshot.AsOfBlock,
					"clock_available", false, "clock_unavailable_reason", "root bond recovery has no deadline"}
				if root.Snapshot.WinnerCommitment != nil {
					fields = append(fields, "commitment", *root.Snapshot.WinnerCommitment)
				}
				fields = append(fields, deploymentLogFields(assessment)...)
				s.Logger.Error("PRT recoverable bond waits for a compatible deployment", fields...)
			}
		}
	}
	for key := range s.protectionNotices[app.ID] {
		if _, present := current[key]; key.kind == protectionBondBlocked && !present {
			delete(s.protectionNotices[app.ID], key)
		}
	}
	if len(s.protectionNotices[app.ID]) == 0 {
		delete(s.protectionNotices, app.ID)
	}
}

func protectionClockIdentity(identity protectionNoticeIdentity, clock prtprotection.Clock,
	facts txsender.BlockRef,
) protectionNoticeIdentity {
	if clock.ClosingBlock != nil {
		identity.available, identity.close = true, *clock.ClosingBlock
		identity.closed = facts.Number >= identity.close
		identity.lastChance = identity.close > 0 && facts.Number == identity.close-1
	}
	return identity
}
