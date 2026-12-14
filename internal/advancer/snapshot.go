// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package advancer

import (
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/appstatus"
	"github.com/cartesi/rollups-node/internal/manager"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/snapshot"
	pkgmachine "github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
)

type snapshotWriter interface {
	Prepare(context.Context, *model.Application) error
	Publish(context.Context, *model.Application, uint64, common.Hash, func(context.Context, string) error) (string, error)
	Verify(context.Context, *model.Application, repository.SnapshotReference) error
	Release(context.Context, *model.Application) error
	Invalidate(int64)
}

func (s *Service) prepareSnapshots(ctx context.Context, app *model.Application) error {
	if err := s.snapshots.Prepare(ctx, app); err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return errors.Join(ctx.Err(), err)
		}
		s.Logger.Error("Snapshot reconciliation deferred", "application", app.Name,
			"address", app.IApplicationAddress, "phase", "before advance", "error", err)
		return fmt.Errorf("prepare snapshot area for application %s: %w", app.Name, err)
	}
	return nil
}

func (s *Service) captureEpochBoundary(
	ctx context.Context, app *model.Application, epoch *model.Epoch, proof *model.StateProof,
) (repository.SnapshotBoundary, error) {
	position := epoch.InputIndexUpperBound
	boundary := repository.SnapshotBoundary{Position: position}
	machine, exists := s.machineManager.GetMachine(app.ID)
	if !exists {
		return boundary, fmt.Errorf("%w: %d", ErrNoApp, app.ID)
	}
	if machine.ProcessedInputs() != position {
		return boundary, fmt.Errorf("cannot publish position %d from a machine at %d", position, machine.ProcessedInputs())
	}
	if position == 0 {
		return boundary, nil
	}
	ref, err := s.repository.SnapshotAtOrBefore(ctx, app.ID, position, position)
	if err != nil {
		return boundary, fmt.Errorf("read epoch boundary snapshot: %w", err)
	}
	if ref != nil {
		if ref.MachineHash != proof.MachineHash {
			err := &repository.SnapshotProofRootMismatch{Position: position, Proof: proof.MachineHash, Canonical: ref.MachineHash}
			return boundary, s.corruptSnapshot(ctx, app, machine, epoch.Index, position, err)
		}
		err = s.snapshots.Verify(ctx, app, *ref)
		var mismatch *pkgmachine.SnapshotRootMismatch
		switch {
		case err == nil:
			return ref.SnapshotBoundary, nil
		case errors.As(err, &mismatch):
			return boundary, s.corruptSnapshot(ctx, app, machine, epoch.Index, position, err)
		case errors.Is(ctx.Err(), context.Canceled):
			return boundary, ctx.Err()
		case errors.Is(err, snapshot.ErrMissingDirectory):
			s.Logger.Error("Registered epoch snapshot directory is missing", "application", app.Name,
				"address", app.IApplicationAddress, "epoch_index", epoch.Index, "position", position, "snapshot_uri", ref.URI,
				"expected_machine_root", ref.MachineHash, "action", "republish the canonical image", "error", err)
		default:
			s.Logger.Error("Registered epoch snapshot verification deferred", "application", app.Name,
				"address", app.IApplicationAddress, "epoch_index", epoch.Index, "position", position, "snapshot_uri", ref.URI,
				"expected_machine_root", ref.MachineHash, "action", "keep the image and retry verification", "error", err)
			return boundary, err
		}
	}
	boundary.URI, err = s.publishSnapshot(ctx, app, machine, epoch.Index, position, proof.MachineHash)
	if err == nil && ref != nil && boundary.URI != ref.URI {
		s.snapshots.Invalidate(app.ID)
		return boundary, repository.ErrSnapshotReferenceChanged
	}
	return boundary, err
}

func (s *Service) publishSnapshot(
	ctx context.Context, app *model.Application, machine manager.MachineInstance, epoch, position uint64, root common.Hash,
) (string, error) {
	uri, err := s.snapshots.Publish(ctx, app, position, root, func(ctx context.Context, path string) error {
		return machine.CreateSnapshot(ctx, position, path)
	})
	if err != nil {
		return "", s.snapshotFailure(ctx, app, machine, epoch, position, err)
	}
	return uri, nil
}

func (s *Service) snapshotFailure(
	ctx context.Context, app *model.Application, machine manager.MachineInstance, epoch, position uint64, cause error,
) error {
	if !errors.Is(ctx.Err(), context.Canceled) {
		s.Logger.Error("Required snapshot could not be published", "application", app.Name, "address", app.IApplicationAddress,
			"epoch_index", epoch, "position", position, "phase", "publication", "error", cause)
		s.markApplicationFailed(ctx, app, cause.Error())
	}
	if errors.Is(cause, manager.ErrMachineClosed) {
		return cause
	}
	return errors.Join(cause, machine.Close())
}

func (s *Service) corruptSnapshot(
	ctx context.Context, app *model.Application, machine manager.MachineInstance, epoch, position uint64, cause error,
) error {
	reason := fmt.Sprintf("snapshot boundary for epoch %d at position %d: %v. Restore the verified image or reconstruct canonical inputs",
		epoch, position, cause)
	if ctx.Err() == nil {
		s.Logger.Error("Epoch snapshot boundary failed integrity verification", "application", app.Name,
			"address", app.IApplicationAddress, "epoch_index", epoch, "position", position, "error", cause)
		statusErr := appstatus.RecordCorruption(ctx, s.Logger, s.repository, app, reason)
		if statusErr != nil {
			s.machineManager.FenceSnapshotCorruption(app, reason)
		}
		prtprotection.ReportStop(ctx, s.Logger, s.repository, app, epoch, cause)
		return errors.Join(cause, statusErr, machine.Close())
	}
	return errors.Join(cause, ctx.Err(), machine.Close())
}
