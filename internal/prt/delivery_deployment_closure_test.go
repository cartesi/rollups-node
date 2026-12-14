// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"errors"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// A conclusive refusal releases timed priority when the descriptor read fails.
func TestHeldJoinUnreadableDescriptorYieldsUnderMismatch(t *testing.T) {
	f, held, _ := preparePRTAction(t, joinTournament)
	submitPRTAction(t, f, held)
	sibling := addDeliveryJoinCandidate(f, 9, 50)
	join, err := f.d.planAction(t.Context(), sibling, joinTournament, f.block, f.d.observedFacts)
	require.NoError(t, err)
	require.NotNil(t, join)
	require.Equal(t, held.Deadline, join.Deadline)
	f.d.diagnostics.deadlineAction, f.d.diagnostics.deadline = held.Key, held.Deadline
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentMismatch)
	adapter := &tournamentAdapterMock{}
	adapter.On("CommitmentStanding", mock.Anything, [32]byte(*f.epoch.Commitment)).Return(CommitmentStanding{}, nil)
	adapter.On("Descriptor", mock.Anything).Return(TournamentDescriptor{}, errors.New("descriptor read failed"))
	f.factory.On("CreateTournamentAdapter", *f.epoch.TournamentAddress).Unset()
	f.factory.On("CreateTournamentAdapter", *f.epoch.TournamentAddress).Return(adapter, nil)
	pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, refused: map[actionID]struct{}{},
		planningPolicy: f.d.observedFacts, candidates: []plannedAction{*join}}
	report, err := f.d.sender.PublishNext(t.Context(), pass)
	require.NoError(t, err)
	require.True(t, report.Attempted)
	require.Equal(t, join.Key, report.Current.Action)
}

// Closing the join window gives the sender evidence to release the nonce.
func TestHeldJoinClosedWindowCancelsUnderMismatch(t *testing.T) {
	f, held, view := preparePRTAction(t, joinTournament)
	submitPRTAction(t, f, held)
	require.EqualValues(t, 150, held.Deadline)
	f.d.diagnostics.deadlineAction, f.d.diagnostics.deadline = held.Key, held.Deadline
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentMismatch)
	updatePRTView(f, 150, view)
	_, eligibility, err := f.d.decide(t.Context(), f.block, held.Key, f.d.heldPolicy)
	require.NoError(t, err)
	pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, refused: map[actionID]struct{}{}}
	report, err := f.d.sender.PublishNext(t.Context(), pass)
	require.NoError(t, err)
	require.Equal(t, txsender.Obsolete, eligibility)
	require.True(t, report.Attempted)
	require.True(t, report.Canceling)
	require.Len(t, f.backend.published, 2)
	require.Equal(t, f.d.txOptsFactory.From(), *f.backend.published[1].To())
}

func TestHeldRootRecoveryClosesUnderMismatch(t *testing.T) {
	f := newRecoveryPortFixture(t)
	call, err := f.plan(t.Context())
	require.NoError(t, err)
	require.NotNil(t, call)
	submitPRTAction(t, f.deliveryFixture, *call)
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentMismatch)

	_, eligibility, err := f.d.decide(t.Context(), f.block, call.Key, f.d.heldPolicy)
	require.ErrorIs(t, err, errDisputeInactive)
	require.Equal(t, txsender.ProtocolWait, eligibility)

	f.adapter.recovery = canonicalBondRecovery(model.BondDispositionRecovered, common.Address{}, 0)
	readsBefore := len(f.adapter.reads)
	_, eligibility, err = f.d.decide(t.Context(), f.block, call.Key, f.d.heldPolicy)
	require.NoError(t, err)
	require.Equal(t, txsender.Obsolete, eligibility)
	require.Len(t, f.adapter.reads, readsBefore+1)

	pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, refused: map[actionID]struct{}{}}
	report, err := f.d.sender.PublishNext(t.Context(), pass)
	require.NoError(t, err)
	require.True(t, report.Canceling)
	require.Len(t, f.backend.published, 2)
	require.Equal(t, f.d.txOptsFactory.From(), *f.backend.published[1].To())
}

func TestHeldRootRecoveryWaitsForDeploymentBeforeReadingBond(t *testing.T) {
	f := newRecoveryPortFixture(t)
	call, err := f.plan(t.Context())
	require.NoError(t, err)
	require.NotNil(t, call)
	submitPRTAction(t, f.deliveryFixture, *call)
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentNone)
	f.adapter.recovery = canonicalBondRecovery(model.BondDispositionRecovered, common.Address{}, 0)
	readsBefore := len(f.adapter.reads)

	_, eligibility, err := f.d.decide(t.Context(), f.block, call.Key, f.d.heldPolicy)
	require.ErrorIs(t, err, errProtocolWait)
	require.Equal(t, txsender.ProtocolWait, eligibility)
	require.Len(t, f.adapter.reads, readsBefore)
}

func TestChildRecoveryClosesUnderMismatch(t *testing.T) {
	f := newDeliveryFixture(t)
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentMismatch)
	target := common.HexToAddress("0x9870")
	adapter := &recoveryPortAdapter{recovery: canonicalBondRecovery(model.BondDispositionRecovered, common.Address{}, 0)}
	f.factory.On("CreateTournamentAdapter", target).Return(adapter, nil).Once()

	key := actionID{ApplicationID: f.app.ID, Application: f.app.IApplicationAddress, Target: target,
		Kind: recoverBond, Epoch: f.epoch.Index, Generation: common.HexToHash("0xc1")}
	_, eligibility, err := f.d.decide(t.Context(), f.block, key, f.chainRef(100))
	require.NoError(t, err)
	require.Equal(t, txsender.Obsolete, eligibility)
	require.Len(t, adapter.reads, 1)
}
