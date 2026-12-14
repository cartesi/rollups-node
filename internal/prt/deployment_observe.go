// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
)

const deploymentVerificationWriter = "StoreDisputeDeploymentVerification"

var (
	errDeploymentVerificationWait = fmt.Errorf("%s: write refused: %w", deploymentVerificationWriter, txsender.ErrInconclusive)
	errApplicationLinkWait        = fmt.Errorf("CheckDaveApplication waits for the registered links: %w", txsender.ErrInconclusive)
)

func (s *Service) observeDeployment(
	ctx context.Context, app *model.Application, consensus DaveConsensusAdapter, head txsender.BlockRef,
) (deploymentSnapshot, error) {
	key := deploymentIdentity(app)
	previous := s.deployments.capture(key).snapshot
	identity, raw, identityErr := repository.LoadAdvancerMachineIdentity(ctx, s.repository)
	if errors.Is(identityErr, repository.ErrNotFound) {
		identityErr = nil
	}
	policyCurrent := previous.Admission != nil && !previous.Recheck &&
		verificationMatches(app.Verification.DisputeDeployment, previous)
	independentMismatch := previous.State == deploymentMismatch && previous.Evidence.Candidate == deploymentMismatch
	if policyCurrent && (independentMismatch || identityErr == nil && bytes.Equal(previous.Admission.MachineIdentity, raw)) {
		if previous.State == deploymentMismatch && warningDue(previous.LastNotice) {
			next := previous
			s.deploymentNotice(ctx, app, previous, &next, nil)
			s.deployments.publish(key, next)
			return next, nil
		}
		return previous, nil
	}
	compatibleRefresh := policyCurrent && deploymentAllowsVerdict(previous.State) && identityErr == nil &&
		identity.MarchID == previous.Measured.MarchID && identity.PristineHash == previous.Measured.PristineHash &&
		identity.Version.MajorMinor() == previous.Measured.Version.MajorMinor()

	next := deploymentSnapshot{State: deploymentNone, LastNotice: previous.LastNotice, Measured: identity,
		RegisteredRootLog2Step: key.PRTRootLog2Step}
	next.Evidence.Head = head
	var resultErr error
	if compatibleRefresh {
		// A patch or encoding change can reuse checked immutable policy evidence.
		next.Evidence = previous.Evidence
		next.State, next.Cause = previous.State, previous.Cause
	} else {
		// Keep the gate closed until the new observation commits.
		s.deployments.publish(key, next)
		if linkErr := consensus.CheckDaveApplication(ctx, app.IApplicationAddress, head); linkErr != nil {
			next.Cause = "application_link_unavailable"
			if refusal, ok := errors.AsType[*model.DeploymentRefusal](linkErr); ok &&
				!txsender.PassInvalid(linkErr) && txsender.WaitOnly(linkErr, refusal) {
				next.Cause = deploymentCauseApplicationLinkMismatch
				linkErr = errApplicationLinkWait
			} else if !txsender.PassInvalid(linkErr) && txsender.WaitOnly(linkErr) {
				linkErr = errApplicationLinkWait
			}
			s.deployments.publish(key, next)
			return next, linkErr
		}
		evidence, readErr := consensus.ReadDeployment(ctx, head)
		next.Evidence, next.Cause = evidence, evidence.Cause
		resultErr = readErr
		if evidence.TableChecked && !txsender.PassInvalid(readErr) {
			step := evidence.Rows[0].Log2Step
			layout, err := app.PRTLayout()
			if err != nil {
				return next, fmt.Errorf("verify registered PRT geometry: %w", err)
			}
			// A checked step mismatch suffices even if a later read fails
			// or reports a different mismatch.
			if step != layout.RootLog2Step() {
				next.Evidence.Candidate, next.Evidence.Cause = deploymentMismatch, deploymentCauseRootLog2StepMismatch
				resultErr = nil
			}
		}
		if resultErr == nil {
			next.State, next.Cause = classifyDeployment(next.Evidence, identity)
			if identityErr != nil && next.State == deploymentNone {
				next.Cause = deploymentCauseIdentityReadUnavailable
				if errors.Is(identityErr, repository.ErrInvalidAdvancerMachineIdentity) {
					next.Cause = deploymentCauseIdentityInvalid
				}
				resultErr = identityErr
			}
		}
	}
	if next.State != deploymentNone {
		admission := repository.DeploymentAssessment{Identity: key, MachineIdentity: raw}
		if next.Evidence.Candidate == deploymentMismatch {
			// A checked contract mismatch does not depend on what the Advancer recorded.
			admission.MachineIdentity = nil
		}
		request := repository.DisputeDeploymentVerification{DeploymentAssessment: admission, Block: next.Evidence.Head.Number,
			Result: model.VerificationVerified}
		if next.State == deploymentMismatch {
			request.Result = model.VerificationMismatch
			request.Cause = new(string(next.Cause))
		}
		writeErr := s.validateObservationBlock(ctx, next.Evidence.Head)
		if writeErr == nil {
			writeErr = s.repository.StoreDisputeDeploymentVerification(ctx, request)
			next.CompatibleVerificationWritePending = writeErr != nil && next.State == deploymentCompatible
			if observerWriteRefused(writeErr) {
				writeErr = errDeploymentVerificationWait
			} else {
				writeErr = nameNoUpdateWriter(deploymentVerificationWriter, writeErr)
			}
		}
		if writeErr != nil {
			next.State, next.Cause = deploymentNone, "verification_write_unconfirmed"
			if compatibleRefresh && !errors.Is(writeErr, txsender.ErrFinality) {
				// Keep the previous assessment and its revision on a patch-only refresh.
				notice := protectionNoticeKey{kind: protectionVerificationRefresh}
				if writeErr == errDeploymentVerificationWait && ctx.Err() == nil &&
					s.protectionNoticeDue(app.ID, notice, protectionNoticeIdentity{}) {
					s.deploymentNotice(ctx, app, previous, &next, writeErr)
				}
				return previous, writeErr
			}
			resultErr = errors.Join(resultErr, writeErr)
		} else {
			next.Admission = &admission
		}
	}
	s.deploymentNotice(ctx, app, previous, &next, resultErr)
	s.deployments.publish(key, next)
	if next.Cause == deploymentCauseIdentityReadUnavailable || next.Cause == deploymentCauseIdentityInvalid {
		// The notice above owns this diagnostic. The empty assessment still
		// withholds actions and derived results on this pass.
		return next, ctx.Err()
	}
	return next, resultErr
}

func verificationMatches(record *model.ApplicationVerification, snapshot deploymentSnapshot) bool {
	if record == nil {
		return false
	}
	if deploymentAllowsVerdict(snapshot.State) {
		return record.Result == model.VerificationVerified
	}
	return snapshot.State == deploymentMismatch && record.Result == model.VerificationMismatch &&
		record.Cause != nil && *record.Cause == string(snapshot.Cause)
}
