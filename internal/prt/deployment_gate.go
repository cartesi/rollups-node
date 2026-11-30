// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
)

func deploymentAllowsVerdict(state deploymentState) bool {
	return state == deploymentCompatible || state == deploymentTable
}

// The repository returns completion, verification and measured identity in
// one read-only snapshot. Check that the observer's assessment stayed current.
func (s *Service) deploymentCompletion(ctx context.Context, app *model.Application, index uint64, kind actionKind,
) (*repository.EpochCompletionState, error) {
	view, _, err := s.readDeploymentCompletion(ctx, app, index, kind, s.repository.GetDeploymentCompletionState)
	if view == nil {
		return nil, err
	}
	return view.Completion, err
}

type deploymentCompletionReader func(context.Context, repository.DeploymentIdentity, uint64) (*repository.DeploymentCompletionState, error)

// readDeploymentCompletion also returns the capture of the deployment assessment
// that it checked the completion read against.
func (s *Service) readDeploymentCompletion(ctx context.Context, app *model.Application, index uint64, kind actionKind,
	read deploymentCompletionReader,
) (*repository.DeploymentCompletionState, deploymentCapture, error) {
	key := deploymentIdentity(app)
	captured := s.deployments.capture(key)
	view, err := read(ctx, key, index)
	if err != nil {
		if errors.Is(err, repository.ErrNoUpdate) {
			s.deployments.requestRecheck(key, captured)
			return nil, captured, &model.DeploymentRefusal{Cause: "registered deployment changed"}
		}
		return nil, captured, err
	}
	if view == nil || view.Completion == nil || view.Completion.Application == nil ||
		!view.Completion.Application.IsDaveConsensus() {
		return nil, captured, &model.DeploymentRefusal{Cause: "current registered deployment is unavailable"}
	}
	completion, snapshot := view.Completion, captured.snapshot
	if !s.deployments.same(key, captured) {
		return view, captured, &model.DeploymentRefusal{Cause: "policy deployment assessment changed"}
	}
	if refusal := snapshot.actionRefusal(kind); refusal != nil {
		return view, captured, refusal
	}
	record := completion.Application.Verification.DisputeDeployment
	if snapshot.Admission == nil || !verificationMatches(record, snapshot) {
		s.deployments.requestRecheck(key, captured)
		return view, captured, &model.DeploymentRefusal{Cause: "current deployment verification is unavailable"}
	}
	identity, err := repository.DecodeAdvancerMachineIdentity(view.MachineIdentity)
	if err != nil {
		s.deployments.requestRecheck(key, captured)
		return view, captured, &model.DeploymentRefusal{Cause: err.Error()}
	}
	state, cause := classifyDeployment(snapshot.Evidence, identity)
	if state != snapshot.State || identity.Version.MajorMinor() != snapshot.Measured.Version.MajorMinor() {
		s.deployments.requestRecheck(key, captured)
		if state == snapshot.State {
			return view, captured, &model.DeploymentRefusal{Cause: "Advancer emulator generation changed; policy verification must refresh"}
		}
		return view, captured, deploymentRefusal(state, cause, kind)
	}
	return view, captured, nil
}

func (s *delivery) checkDeploymentAction(ctx context.Context, app *model.Application, index uint64,
	kind actionKind, block txsender.BlockRef,
) (*repository.EpochCompletionState, error) {
	completion, gateErr := s.deploymentCompletion(ctx, app, index, kind)
	if completion == nil {
		return nil, gateErr
	}
	if completion.Epoch == nil {
		return nil, txsender.ErrInconclusive
	}
	allowed, err := rootActionAllowed(completion, kind)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", txsender.ErrInconclusive, err)
	}
	if err := applicationEligible(completion.Application, block); err != nil {
		if errors.Is(err, txsender.ErrIneligible) {
			return nil, &model.DeploymentRefusal{Conclusive: true, Cause: "local application permission was withdrawn"}
		}
		return nil, err
	}
	if !allowed {
		return nil, &model.DeploymentRefusal{Cause: "local epoch prefix does not authorize the action"}
	}
	if err := checkEpochOutputsRoot(completion.Epoch, kind); err != nil {
		return completion, epochOutputsRefusal(err)
	}
	return completion, gateErr
}

func rootActionAllowed(state *repository.EpochCompletionState, kind actionKind) (bool, error) {
	if kind == joinTournament {
		return state.AllowsRootJoin()
	}
	return state.AllowsEpochCompletion()
}

// A complete local root permits joining the execution. Settlement also needs
// the declared root to match the locally calculated outputs.
func checkEpochOutputsRoot(epoch *model.Epoch, kind actionKind) error {
	if kind != joinTournament && kind != stageTournament && kind != acceptTournament {
		return nil
	}
	if epoch.CalculatedOutputsRoot == nil || epoch.TxBufferDataBlock == nil {
		return txsender.ErrInconclusive
	}
	if kind != joinTournament && !epoch.HasMatchingOutputsRoot() {
		return txsender.ErrIneligible
	}
	return nil
}

func epochOutputsRefusal(err error) error {
	if errors.Is(err, txsender.ErrIneligible) {
		return &model.DeploymentRefusal{Conclusive: true, Cause: "local declared outputs root differs from the calculated root"}
	}
	return err
}
