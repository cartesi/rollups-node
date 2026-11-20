// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package advancer

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/snapshot"
)

func (s *AdvancerSuite) TestBoundaryVerificationCancellationLogging() {
	for _, tc := range []struct {
		name   string
		verify error
		ctxErr error
	}{
		{"shutdown with canceled load", errors.New("could not load the machine: context canceled"), context.Canceled},
		{"shutdown with missing directory", snapshot.ErrMissingDirectory, context.Canceled},
		{"missing directory", snapshot.ErrMissingDirectory, nil},
		{"verification deadline", context.DeadlineExceeded, context.DeadlineExceeded},
	} {
		s.Run(tc.name, func() {
			env := s.setupOneApp()
			writer := enableSnapshotTest(env, 0)
			app := env.app.Application
			app.ProcessedInputs, env.app.processedInputs = 2, 2
			proof := env.app.StateProofReturn
			env.repo.TestSnapshotReferences = map[uint64]repository.SnapshotReference{
				2: {SnapshotBoundary: repository.SnapshotBoundary{Position: 2, URI: positionTwoURI}, MachineHash: proof.MachineHash},
			}
			writer.verifyErr = tc.verify
			var logs bytes.Buffer
			env.service.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			ctx := s.T().Context()
			switch tc.ctxErr {
			case context.Canceled:
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case context.DeadlineExceeded:
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Time{})
				defer cancel()
			}

			epoch := &model.Epoch{Index: 4, InputIndexUpperBound: 2}
			_, err := env.service.captureEpochBoundary(ctx, app, epoch, proof)
			s.Equal([]uint64{2}, writer.verified)
			switch tc.ctxErr {
			case context.Canceled:
				s.NotContains(logs.String(), "level=ERROR")
				s.Equal(context.Canceled, err, "the tick must see shutdown without the emulator's text error")
				s.Empty(writer.positions, "do not republish during shutdown")
			case context.DeadlineExceeded:
				s.Contains(logs.String(), "level=ERROR msg=\"Registered epoch snapshot verification deferred\"")
				s.ErrorIs(err, context.DeadlineExceeded)
			default:
				s.Contains(logs.String(), "level=ERROR msg=\"Registered epoch snapshot directory is missing\"")
				s.Equal([]uint64{2}, writer.positions)
			}
		})
	}
}
