// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"encoding/json"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

var testedMachineIdentity = model.AdvancerMachineIdentity{
	MarchID: model.CartesiMachineMarchID, PristineHash: model.UarchPristineStateHash(), Version: 22000,
}

var testedMachineIdentityJSON, _ = json.Marshal(testedMachineIdentity)

func (m *prtRepositoryMock) StoreDisputeDeploymentVerification(ctx context.Context, req repository.DisputeDeploymentVerification) error {
	if m.deploymentWrite != nil {
		return m.deploymentWrite(ctx, req)
	}
	m.deploymentMu.Lock()
	defer m.deploymentMu.Unlock()
	m.verificationRows[req.Identity.ApplicationID] = &model.ApplicationVerification{
		Result: req.Result, Cause: req.Cause, Block: hexutil.Uint64(req.Block),
	}
	return nil
}

func (m *prtRepositoryMock) deploymentView(completion *repository.EpochCompletionState) *repository.DeploymentCompletionState {
	m.deploymentMu.Lock()
	defer m.deploymentMu.Unlock()
	if completion != nil && completion.Application != nil {
		current := *completion
		app := *completion.Application
		app.Verification.DisputeDeployment = m.verificationRows[app.ID]
		current.Application = &app
		completion = &current
	}
	return &repository.DeploymentCompletionState{Completion: completion, MachineIdentity: m.measuredIdentity}
}

func (m *prtRepositoryMock) GetDeploymentCompletionState(ctx context.Context,
	identity repository.DeploymentIdentity, epoch uint64,
) (*repository.DeploymentCompletionState, error) {
	if m.deploymentCompletion != nil {
		return m.deploymentCompletion(ctx, identity, epoch)
	}
	completion, err := m.GetEpochCompletionState(ctx, identity.ApplicationAddress.Hex(), epoch)
	return m.deploymentView(completion), err
}

func fixtureAdmission(app *model.Application) *repository.DeploymentAssessment {
	return &repository.DeploymentAssessment{Identity: deploymentIdentity(app), MachineIdentity: testedMachineIdentityJSON}
}

func admitTestDeployment(s *Service, repo *prtRepositoryMock, app *model.Application) {
	setTestDeployment(s, repo, app, deploymentCompatible)
}

func newDeploymentObserverService() *Service {
	s, _ := newPRTServiceMock()
	s.deployments = deploymentCache{}
	return s
}

func setTestDeployment(s *Service, repo *prtRepositoryMock, app *model.Application, state deploymentState) {
	repo.deploymentMu.Lock()
	defer repo.deploymentMu.Unlock()
	if repo.verificationRows == nil {
		repo.verificationRows = map[int64]*model.ApplicationVerification{}
	}
	repo.measuredIdentity = testedMachineIdentityJSON
	var record *model.ApplicationVerification
	snapshot := deploymentSnapshot{State: state, Evidence: compatibleDeploymentEvidence(observerFacts(100)),
		Measured: testedMachineIdentity, Cause: deploymentCauseComplete}
	snapshot.Evidence.Candidate = state
	snapshot.Evidence.Factory = common.HexToAddress("0xfa")
	if deploymentAllowsVerdict(state) {
		record = &model.ApplicationVerification{Result: model.VerificationVerified}
		snapshot.Admission = fixtureAdmission(app)
	} else if state == deploymentGeneration {
		snapshot.Cause = deploymentCauseMarchID
		record = &model.ApplicationVerification{Result: model.VerificationMismatch, Cause: new(string(snapshot.Cause))}
		snapshot.Admission = fixtureAdmission(app)
	}
	repo.verificationRows[app.ID] = record
	app.Verification.DisputeDeployment = record
	s.deployments.publish(deploymentIdentity(app), snapshot)
}

func (r *deliveryRepoFake) GetDeploymentCompletionState(ctx context.Context,
	identity repository.DeploymentIdentity, epoch uint64,
) (*repository.DeploymentCompletionState, error) {
	if r.deploymentCompletion != nil {
		return r.deploymentCompletion(ctx, identity, epoch)
	}
	completion, err := r.GetEpochCompletionState(ctx, identity.ApplicationAddress.Hex(), epoch)
	return r.deploymentView(completion), err
}
