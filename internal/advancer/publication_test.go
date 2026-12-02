// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package advancer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
)

func (s *AdvancerSuite) TestFinalizeEpochPublicationOutcome() {
	for _, test := range []struct {
		name     string
		storeErr error
		// discarded is the INFO message of a refusal that ends the pass.
		discarded string
	}{
		{name: "published"},
		{name: "foreclosed during publication", storeErr: fmt.Errorf("state changed: %w", repository.ErrEpochForeclosed),
			discarded: "Epoch was foreclosed before state-proof publication; discarding obsolete publication"},
		{name: "application status changed during publication",
			storeErr:  fmt.Errorf(`%w: application 1 has status "DIVERGED"`, repository.ErrApplicationNotRunnable),
			discarded: "Application status changed before state-proof publication; discarding obsolete publication"},
		{name: "application removed during publication", storeErr: fmt.Errorf("%w: app", repository.ErrApplicationRemoved),
			discarded: "Application was removed before state-proof publication; discarding obsolete publication"},
		{name: "unexpected state", storeErr: repository.ErrNoUpdate},
		{name: "database failure", storeErr: errors.New("database write failed")},
	} {
		s.Run(test.name, func() {
			env := s.setupOneApp()
			logs := &advancerLogCapture{}
			env.service.Logger = slog.New(logs)
			env.repo.UpdateEpochsError = test.storeErr
			epoch := &Epoch{ApplicationID: env.app.Application.ID, Index: 2, Status: EpochStatus_Closed}

			err := env.service.finalizeEpoch(context.Background(), env.app.Application, epoch)

			if test.storeErr == nil {
				s.Require().NoError(err)
			} else {
				s.Require().ErrorIs(err, test.storeErr)
			}
			s.Equal(test.discarded != "", isEndedPass(err), "only a change by another writer ends the pass without an error")
			s.Equal(1, env.repo.EpochInputsProcessedCount, "make one publication attempt; do not retry a rejected write")
			s.Equal(test.storeErr == nil, logs.contains(slog.LevelInfo, "Epoch updated to Inputs Processed"))
			if test.discarded != "" {
				s.True(logs.contains(slog.LevelInfo, test.discarded))
			}
			s.Zero(env.repo.ApplicationStatusUpdates)
			s.Equal(EpochStatus_Closed, epoch.Status, "the stale input object must not be used to reset stored state")
		})
	}
}

// Another writer changes or removes the application after this pass read it,
// so the repository refuses the next operation for that application. The
// Advancer logs the reason without an ERROR and ends the pass of only that
// application: its next input waits for the next pass, and a sibling still
// advances.
func (s *AdvancerSuite) TestApplicationChangeEndsStalePassWithoutError() {
	notRunnable := fmt.Errorf(`%w: application 1 has status "DIVERGED"`, repository.ErrApplicationNotRunnable)
	for _, test := range []struct {
		name       string
		publishErr error
		cadenceErr error
		storeErr   error
		inputOwner int64 // another application registered at the address
		level      slog.Level
		message    string
		advances   int
	}{
		{name: "status changed before publication", publishErr: notRunnable, level: slog.LevelInfo,
			message: "Application status changed before state-proof publication; discarding obsolete publication"},
		{name: "removed before publication", publishErr: fmt.Errorf("%w: app", repository.ErrApplicationRemoved), level: slog.LevelInfo,
			message: "Application was removed before state-proof publication; discarding obsolete publication"},
		{name: "status changed before the advance result", storeErr: notRunnable, level: slog.LevelWarn,
			message: "Advance result lost an application status race; closing stale machine", advances: 1},
		{name: "removed before the advance result", storeErr: fmt.Errorf("%w: application 1", repository.ErrApplicationRemoved),
			level: slog.LevelInfo, advances: 1,
			message: "Application was removed before its advance result was stored; discarding the result and closing the machine"},
		{name: "removed before the snapshot cadence read", cadenceErr: repository.ErrApplicationRemoved, level: slog.LevelInfo,
			message: "Application was removed before its snapshot cadence was read; ending its pass"},
		{name: "removed and replaced at its address before the inputs were read", inputOwner: 99, level: slog.LevelInfo,
			message: "Application was removed before its inputs were read; ending its pass"},
	} {
		s.Run(test.name, func() {
			env := s.setupOneApp()
			writer := enableSnapshotTest(env, 0)
			logs := &advancerLogCapture{}
			env.service.Logger = slog.New(logs)
			app := env.app.Application
			app.Status = ApplicationStatus_OK
			app.ProcessedInputs, env.app.processedInputs = 1, 1
			sibling := newMockMachine(2)
			env.mm.Map[sibling.Application.ID] = newMockInstance(sibling)
			// Epoch 0 is ready for publication. Epoch 1 has two inputs.
			env.repo.GetEpochsReturn = map[common.Address][]*Epoch{
				app.IApplicationAddress: {
					{ApplicationID: app.ID, Index: 0, Status: EpochStatus_Closed, InputIndexUpperBound: 1},
					{ApplicationID: app.ID, Index: 1, Status: EpochStatus_Open, InputIndexLowerBound: 1, InputIndexUpperBound: 3},
				},
				sibling.Application.IApplicationAddress: {{Status: EpochStatus_Open}},
			}
			env.repo.GetInputsReturn = map[common.Address][]*Input{
				app.IApplicationAddress: {
					newInput(app.ID, 1, 1, marshal(randomAdvanceResult(1))),
					newInput(app.ID, 1, 2, marshal(randomAdvanceResult(2))),
				},
				sibling.Application.IApplicationAddress: {newInput(sibling.Application.ID, 0, 0, marshal(randomAdvanceResult(0)))},
			}
			if test.inputOwner != 0 {
				for _, input := range env.repo.GetInputsReturn[app.IApplicationAddress] {
					input.EpochApplicationID = test.inputOwner
				}
				// The removed application has no cadence row, so the guard
				// must come before the cadence read.
				env.repo.SnapshotCadenceErrors = map[int64]error{app.ID: errors.New("no cadence row")}
			} else if test.cadenceErr != nil {
				env.repo.SnapshotCadenceErrors = map[int64]error{app.ID: test.cadenceErr}
			}
			env.repo.UpdateEpochsError = test.publishErr
			env.repo.StoreAdvanceRefusals = map[int64]error{app.ID: test.storeErr}

			hadWork, err := env.service.Step(s.T().Context())

			s.Require().NoError(err, "the tick logs no ERROR for a change by another writer")
			s.False(hadWork, "an ended pass asks for no immediate new tick")
			s.False(logs.hasLevel(slog.LevelError))
			s.True(logs.contains(test.level, test.message))
			if test.level == slog.LevelInfo {
				s.False(logs.hasLevel(slog.LevelWarn), "a removal does not reuse the WARN of the status race")
			}
			s.Equal(test.advances, env.mm.Map[app.ID].advanceCalls, "the pass ends at the refused operation")
			s.Equal(test.advances, env.mm.Map[app.ID].closeCalls, "only the stale runtime of a refused advance result closes")
			s.False(env.supervisor.StopCalled.Load())
			s.Zero(env.repo.ApplicationStatusRequests)
			if test.publishErr != nil {
				s.Equal([]int64{app.ID}, env.repo.PublishedAppIDs, "the publication names the application of the pass")
				s.Equal([]int64{app.ID}, writer.invalidated)
			}
			s.Equal(1, env.mm.Map[sibling.Application.ID].advanceCalls)
			s.Equal([]int64{sibling.Application.ID}, env.repo.StoredAppIDs)
		})
	}
}
