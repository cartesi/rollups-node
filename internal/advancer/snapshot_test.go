// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package advancer

import (
	"context"
	"errors"
	"fmt"
	"syscall"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/snapshot"
	pkgmachine "github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
)

const positionTwoURI = "boundary/2"

type snapshotTestWriter struct {
	positions   []uint64
	verified    []uint64
	verifyErr   error
	prepare     func(int64) error
	release     func(int64) error
	invalidated []int64
}

func (w *snapshotTestWriter) Prepare(_ context.Context, app *model.Application) error {
	if w.prepare != nil {
		return w.prepare(app.ID)
	}
	return nil
}

func (w *snapshotTestWriter) Release(_ context.Context, app *model.Application) error {
	if w.release != nil {
		return w.release(app.ID)
	}
	return nil
}

func (w *snapshotTestWriter) Invalidate(appID int64) {
	w.invalidated = append(w.invalidated, appID)
}

func (w *snapshotTestWriter) Publish(
	ctx context.Context, _ *model.Application, position uint64, _ common.Hash,
	store func(context.Context, string) error,
) (string, error) {
	uri := fmt.Sprintf("boundary/%d", position)
	if err := store(ctx, uri); err != nil {
		return "", err
	}
	w.positions = append(w.positions, position)
	return uri, nil
}

func (w *snapshotTestWriter) Verify(_ context.Context, _ *model.Application, ref repository.SnapshotReference) error {
	w.verified = append(w.verified, ref.Position)
	return w.verifyErr
}

func enableSnapshotTest(env testEnv, gap uint64) *snapshotTestWriter {
	writer := &snapshotTestWriter{}
	env.service.snapshots = writer
	env.repo.TestSnapshotCadence = repository.SnapshotCadence{Gap: gap}
	return writer
}

func (r *MockRepository) SnapshotCadence(_ context.Context, appID int64, _ uint64) (repository.SnapshotCadence, error) {
	if err := r.SnapshotCadenceErrors[appID]; err != nil {
		return repository.SnapshotCadence{}, err
	}
	return r.TestSnapshotCadence, nil
}

func (r *MockRepository) SnapshotAtOrBefore(_ context.Context, _ int64, minimum, target uint64) (*repository.SnapshotReference, error) {
	for pos := target; pos > 0 && pos >= minimum; pos-- {
		if ref, exists := r.TestSnapshotReferences[pos]; exists {
			return &ref, nil
		}
	}
	return nil, nil
}

func (s *AdvancerSuite) TestSnapshotCadenceIncludesRejectionButStopsAtTerminalInput() {
	env := s.setupOneApp()
	writer := enableSnapshotTest(env, 2)
	app := env.app.Application
	results := []*model.AdvanceResult{
		randomAdvanceResult(0),
		randomAdvanceResult(1),
		randomAdvanceResult(2),
		randomAdvanceResult(3),
	}
	results[1].Status = model.InputCompletionStatus_Rejected
	results[1].Outputs = nil
	results[3].Status = model.InputCompletionStatus_MachineHalted
	results[3].Outputs = nil
	inputs := make([]*model.Input, 0, len(results))
	for i, result := range results {
		inputs = append(inputs, newInput(app.ID, 0, uint64(i), marshal(result)))
	}
	processed, terminal, err := env.service.processInputs(s.T().Context(), app, inputs)
	s.Require().NoError(err)
	s.Equal(uint64(4), processed)
	s.True(terminal)
	s.Equal([]uint64{2}, writer.positions)
	s.Require().Len(env.repo.StoredResults, 4)
	s.Equal(positionTwoURI, *env.repo.StoredResults[1].SnapshotURI)
	s.Equal(uint64(2), *env.repo.StoredResults[0].SnapshotGapInputs)
	s.Nil(env.repo.StoredResults[3].SnapshotURI)
}

func (s *AdvancerSuite) TestSnapshotEpochEndReusesPeriodicAndEmptyPositions() {
	env := s.setupOneApp()
	writer := enableSnapshotTest(env, 0)
	app := env.app.Application
	app.ProcessedInputs, env.app.processedInputs = 2, 2
	epoch := &model.Epoch{ApplicationID: app.ID, Index: 4, Status: model.EpochStatus_Closed,
		InputIndexLowerBound: 0, InputIndexUpperBound: 2}

	s.Require().NoError(env.service.finalizeEpoch(s.T().Context(), app, epoch))
	s.Equal([]uint64{2}, writer.positions)
	s.Equal([]repository.SnapshotBoundary{{URI: positionTwoURI, Position: 2}}, env.repo.TestPublishedBoundary)

	env.repo.TestSnapshotReferences = map[uint64]repository.SnapshotReference{
		2: {SnapshotBoundary: env.repo.TestPublishedBoundary[0], MachineHash: env.app.StateProofReturn.MachineHash},
	}
	epoch.Index++
	epoch.InputIndexLowerBound = 2
	s.Require().NoError(env.service.finalizeEpoch(s.T().Context(), app, epoch))
	s.Equal([]uint64{2}, writer.positions)
	s.Equal([]uint64{2}, writer.verified)
	s.Equal([]repository.SnapshotBoundary{{Position: 2, URI: positionTwoURI}}, env.repo.TestPublishedBoundary)
}

func (s *AdvancerSuite) TestSnapshotEpochEndRestoresMissingRegisteredDirectory() {
	env := s.setupOneApp()
	writer := enableSnapshotTest(env, 1)
	writer.verifyErr = snapshot.ErrMissingDirectory
	app := env.app.Application
	app.ProcessedInputs, env.app.processedInputs = 2, 2
	expected := repository.SnapshotBoundary{Position: 2, URI: positionTwoURI}
	env.repo.TestSnapshotReferences = map[uint64]repository.SnapshotReference{
		2: {SnapshotBoundary: expected, MachineHash: env.app.StateProofReturn.MachineHash},
	}

	epoch := &model.Epoch{ApplicationID: app.ID, Index: 2, Status: model.EpochStatus_Closed,
		InputIndexLowerBound: 1, InputIndexUpperBound: 2}
	s.Require().NoError(env.service.finalizeEpoch(s.T().Context(), app, epoch))
	s.Equal([]uint64{2}, writer.positions)
	s.Equal([]repository.SnapshotBoundary{expected}, env.repo.TestPublishedBoundary)
	s.Zero(env.repo.ApplicationStatusRequests)
}

func (s *AdvancerSuite) TestSnapshotCadenceStartsAtFirstInputOfEpoch() {
	env := s.setupOneApp()
	writer := enableSnapshotTest(env, 2)
	app := env.app.Application
	app.ProcessedInputs, env.app.processedInputs = 3, 3
	env.repo.TestSnapshotCadence.EpochStart = 3
	var inputs []*model.Input
	for index := uint64(3); index <= 6; index++ {
		result := randomAdvanceResult(index)
		inputs = append(inputs, newInput(app.ID, 1, index, marshal(result)))
	}

	processed, terminal, err := env.service.processInputs(s.T().Context(), app, inputs)

	s.Require().NoError(err)
	s.Equal(uint64(4), processed)
	s.False(terminal)
	s.Equal([]uint64{5, 7}, writer.positions)
	s.Require().Len(env.repo.StoredResults, 4)
	s.Require().NotNil(env.repo.StoredResults[0].SnapshotGapInputs)
	s.Equal(uint64(2), *env.repo.StoredResults[0].SnapshotGapInputs)
	for _, result := range env.repo.StoredResults[1:] {
		s.Nil(result.SnapshotGapInputs)
	}
	s.Nil(env.repo.StoredResults[0].SnapshotURI)
	s.Equal("boundary/5", *env.repo.StoredResults[1].SnapshotURI)
	s.Nil(env.repo.StoredResults[2].SnapshotURI)
	s.Equal("boundary/7", *env.repo.StoredResults[3].SnapshotURI)
}

func (s *AdvancerSuite) TestRetentionUncertaintyReconcilesBeforeNextAdvance() {
	env := s.setupOneApp()
	writer := enableSnapshotTest(env, 1)
	app := env.app.Application
	app.Status = model.ApplicationStatus_OK
	sibling := newMockMachine(2)
	env.mm.Map[sibling.Application.ID] = newMockInstance(sibling)
	env.repo.GetEpochsReturn = map[common.Address][]*model.Epoch{}
	env.repo.GetInputsReturn = map[common.Address][]*model.Input{}
	for _, a := range []*model.Application{app, sibling.Application} {
		env.repo.GetEpochsReturn[a.IApplicationAddress] = []*model.Epoch{{Status: model.EpochStatus_Open}}
		env.repo.GetInputsReturn[a.IApplicationAddress] = []*model.Input{newInput(a.ID, 0, 0, marshal(randomAdvanceResult(0)))}
	}
	catalogErr := errors.New("cannot read catalog to confirm release")
	writer.release = func(id int64) error {
		if id == app.ID {
			writer.Invalidate(id)
			return repository.ErrSnapshotReleaseUncertain
		}
		return nil
	}
	writer.prepare = func(id int64) error {
		if id == app.ID && len(writer.invalidated) > 0 {
			return catalogErr
		}
		return nil
	}

	_, err := env.service.Step(s.T().Context())

	s.Require().ErrorIs(err, catalogErr)
	s.Zero(env.mm.Map[app.ID].advanceCalls)
	s.Equal(1, env.mm.Map[sibling.Application.ID].advanceCalls)
	s.Equal([]int64{sibling.Application.ID}, env.repo.StoredAppIDs)
	s.Zero(env.repo.ApplicationStatusRequests)
	s.Equal(model.ApplicationStatus_OK, app.Status)
}

func (s *AdvancerSuite) TestEpochSnapshotVerificationPreservesOrFencesApplication() {
	corruptBytes := &pkgmachine.SnapshotRootMismatch{Expected: [32]byte{1}, Observed: [32]byte{2}}
	canonicalMismatch := &repository.SnapshotProofRootMismatch{Position: 2, Proof: common.Hash{1}, Canonical: common.Hash{2}}
	for _, tc := range []struct {
		name         string
		verifyErr    error
		publishErr   error
		position     uint64
		wantCorrupt  bool
		wantCaptures int
	}{
		{name: "present image with I/O error", verifyErr: syscall.EIO, position: 2},
		{name: "present image with a different root", verifyErr: corruptBytes, position: 2, wantCorrupt: true},
		{name: "new image with proof inconsistent with input", publishErr: canonicalMismatch, position: 2,
			wantCorrupt: true, wantCaptures: 1},
		{name: "position zero with proof inconsistent with template", publishErr: &repository.SnapshotProofRootMismatch{
			Proof: common.Hash{1}, Canonical: common.Hash{2}}, wantCorrupt: true},
	} {
		s.Run(tc.name, func() {
			env := s.setupOneApp()
			writer := enableSnapshotTest(env, 0)
			app := env.app.Application
			app.Status = model.ApplicationStatus_OK
			app.ProcessedInputs, env.app.processedInputs = tc.position, tc.position
			if tc.verifyErr != nil {
				env.repo.TestSnapshotReferences = map[uint64]repository.SnapshotReference{
					tc.position: {SnapshotBoundary: repository.SnapshotBoundary{URI: positionTwoURI, Position: tc.position},
						MachineHash: env.app.StateProofReturn.MachineHash},
				}
			}
			writer.verifyErr = tc.verifyErr
			env.repo.UpdateEpochsError = tc.publishErr
			epoch := &model.Epoch{ApplicationID: app.ID, Index: 4, Status: model.EpochStatus_Closed,
				InputIndexLowerBound: tc.position, InputIndexUpperBound: tc.position}

			err := env.service.finalizeEpoch(s.T().Context(), app, epoch)

			if tc.verifyErr != nil {
				s.Require().ErrorIs(err, tc.verifyErr)
			} else {
				s.Require().ErrorIs(err, tc.publishErr)
			}
			s.Len(writer.positions, tc.wantCaptures)
			if tc.wantCorrupt {
				s.Equal(model.ApplicationStatus_Corrupted, app.Status)
				s.Equal(1, env.mm.Map[app.ID].closeCalls)
			} else {
				s.Zero(env.repo.ApplicationStatusRequests)
				s.Zero(env.repo.EpochInputsProcessedCount)
				s.Equal(model.ApplicationStatus_OK, app.Status)
				s.Zero(env.mm.Map[app.ID].closeCalls)
			}
		})
	}
}

func (s *AdvancerSuite) TestRegisteredSnapshotRootDisagreementStopsBeforeOpeningImage() {
	env := s.setupOneApp()
	writer := enableSnapshotTest(env, 0)
	app := env.app.Application
	app.Status = model.ApplicationStatus_OK
	app.ProcessedInputs, env.app.processedInputs = 2, 2
	proofRoot := env.app.StateProofReturn.MachineHash
	registeredRoot := proofRoot
	registeredRoot[0] ^= 1
	env.repo.TestSnapshotReferences = map[uint64]repository.SnapshotReference{
		2: {SnapshotBoundary: repository.SnapshotBoundary{URI: positionTwoURI, Position: 2}, MachineHash: registeredRoot},
	}
	epoch := &model.Epoch{ApplicationID: app.ID, Index: 4, Status: model.EpochStatus_Closed,
		InputIndexLowerBound: 1, InputIndexUpperBound: 2}

	err := env.service.finalizeEpoch(s.T().Context(), app, epoch)

	var mismatch *repository.SnapshotProofRootMismatch
	s.Require().ErrorAs(err, &mismatch)
	s.Equal(proofRoot, mismatch.Proof)
	s.Equal(registeredRoot, mismatch.Canonical)
	s.Equal(model.ApplicationStatus_Corrupted, env.repo.LastApplicationStatus)
	s.Equal(1, env.mm.Map[app.ID].closeCalls)
	s.Empty(writer.verified)
	s.Empty(writer.positions)
	s.Zero(env.repo.EpochInputsProcessedCount)
}

func (s *AdvancerSuite) TestForeclosureFlagDoesNotDiscardAdmittedStateProof() {
	env := s.setupOneApp()
	writer := enableSnapshotTest(env, 0)
	app := env.app.Application
	app.Status = model.ApplicationStatus_OK
	app.ProcessedInputs, env.app.processedInputs = 1, 1
	sibling := newMockMachine(2)
	env.mm.Map[sibling.Application.ID] = newMockInstance(sibling)
	env.repo.GetEpochsReturn = map[common.Address][]*model.Epoch{
		app.IApplicationAddress: {
			{ApplicationID: app.ID, Index: 0, Status: model.EpochStatus_Closed, InputIndexUpperBound: 1},
			{ApplicationID: app.ID, Index: 1, Status: model.EpochStatus_Open, InputIndexLowerBound: 1, InputIndexUpperBound: 2},
		},
		sibling.Application.IApplicationAddress: {{Status: model.EpochStatus_Open}},
	}
	env.repo.GetInputsReturn = map[common.Address][]*model.Input{
		app.IApplicationAddress:                 {newInput(app.ID, 1, 1, marshal(randomAdvanceResult(1)))},
		sibling.Application.IApplicationAddress: {newInput(sibling.Application.ID, 0, 0, marshal(randomAdvanceResult(0)))},
	}
	flagWritten := false
	env.repo.BeforeEpochPublication = func() { flagWritten = true }

	_, err := env.service.Step(s.T().Context())

	s.Require().NoError(err)
	s.Equal([]uint64{1}, writer.positions)
	s.True(flagWritten)
	s.Empty(writer.invalidated)
	s.Equal(1, env.mm.Map[app.ID].advanceCalls)
	s.Zero(env.mm.Map[app.ID].closeCalls)
	s.Zero(env.repo.ApplicationStatusRequests)
	s.Equal(model.ApplicationStatus_OK, app.Status)
	s.Equal(1, env.mm.Map[sibling.Application.ID].advanceCalls)
	s.ElementsMatch([]int64{app.ID, sibling.Application.ID}, env.repo.StoredAppIDs)
}
