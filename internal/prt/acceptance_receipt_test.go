// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type acceptanceReceiptFixture struct {
	service   *Service
	repo      *prtRepositoryMock
	client    *ethClientMock
	consensus *daveConsensusAdapterMock
	app       *model.Application
	epoch     *model.Epoch
	header    *types.Header
	headerErr error
	receipt   *types.Receipt
	log       *types.Log
}

func newAcceptanceReceiptFixture(t *testing.T) *acceptanceReceiptFixture {
	t.Helper()
	s, repo := newPRTServiceMock()
	app := prtRevertTestApp()
	app.LastTournamentCheckBlock = 100
	epoch := checkpointEpoch(0, "0x100")
	epoch.AcceptedTransactionHash = new(common.HexToHash("0x900"))
	epoch.AcceptedAtBlock = new(uint64(100))
	epoch.SubmittedAtBlock = new(uint64(90))
	header := &types.Header{Number: big.NewInt(100)}
	raw := &types.Log{Address: app.IConsensusAddress, TxHash: *epoch.AcceptedTransactionHash,
		BlockNumber: 100, BlockHash: header.Hash()}
	receipt := &types.Receipt{TxHash: raw.TxHash, BlockNumber: big.NewInt(100), BlockHash: raw.BlockHash,
		Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{raw}}
	client := &ethClientMock{}
	s.client = client
	f := &acceptanceReceiptFixture{service: s, repo: repo, client: client,
		consensus: newCompatibleDaveConsensusAdapterMock(), app: app, epoch: epoch, header: header, receipt: receipt, log: raw}
	t.Cleanup(func() {
		repo.AssertExpectations(t)
		client.AssertExpectations(t)
		f.consensus.AssertExpectations(t)
	})
	return f
}

func (f *acceptanceReceiptFixture) expectReceipt() {
	f.client.On("TransactionReceipt", mock.Anything, *f.epoch.AcceptedTransactionHash).Return(f.receipt, nil).Once()
	if f.receipt.BlockHash != (common.Hash{}) {
		f.client.On("HeaderByNumber", mock.Anything, f.receipt.BlockNumber).Return(f.header, f.headerErr).Once()
	}
}

func (f *acceptanceReceiptFixture) expectAcceptance() {
	f.consensus.On("ParseEpochSealed", *f.log).Return(&idaveconsensus.IDaveConsensusEpochSealed{
		EpochNumber: big.NewInt(1), InitialMachineStateHash: *f.epoch.MachineHash,
		OutputsMerkleRoot: *f.epoch.TxBufferDataBlock, Raw: *f.log,
	}, nil).Once()
	f.expectChosenResult(*f.epoch.MachineHash, *f.epoch.TxBufferDataBlock, nil)
	if f.epoch.CalculatedOutputsRoot != nil {
		expectPRTVerdict(f.repo, f.app, f.epoch, 100, repository.EpochClaimResult{}, nil)
		expectPRTVerdict(f.repo, f.app, f.epoch, 100, repository.EpochClaimResult{
			Changed: true, Status: model.EpochStatus_ClaimAccepted,
		}, nil)
	}
}

func (f *acceptanceReceiptFixture) expectChosenResult(machine, outputs common.Hash, err error) {
	f.repo.On("StorePRTChosenResult", mock.Anything, deploymentIdentity(f.app), int64(1), f.epoch.Index,
		repository.EpochEvent{Block: f.log.BlockNumber, TransactionHash: f.log.TxHash}, machine, outputs).Return(err).Once()
}

func expectPRTVerdict(repo *prtRepositoryMock, app *model.Application, epoch *model.Epoch, head uint64,
	result repository.EpochClaimResult, err error,
) *mock.Call {
	return repo.On("ReconcileEpochClaim", mock.Anything, mock.MatchedBy(func(req repository.EpochClaimRequest) bool {
		return req.ApplicationID == app.ID && req.Index == epoch.Index && req.ObservedBlock == head &&
			req.Deployment != nil && req.Deployment.Identity == deploymentIdentity(app) &&
			req.Deployment.ResetGeneration == 1
	})).Return(result, err).Once()
}

func TestAcceptanceReceiptRequiresCanonicalBlockAndMatchingLog(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*acceptanceReceiptFixture)
		cause  error
	}{
		{"orphaned receipt", func(f *acceptanceReceiptFixture) {
			f.receipt.BlockHash = common.HexToHash("0xbad")
			f.log.BlockHash = f.receipt.BlockHash
		}, txsender.ErrInconclusive},
		{"missing receipt block hash", func(f *acceptanceReceiptFixture) {
			f.receipt.BlockHash = common.Hash{}
		}, txsender.ErrInconclusive},
		{"unavailable canonical header", func(f *acceptanceReceiptFixture) {
			f.header = nil
		}, txsender.ErrInconclusive},
		{"header has no number", func(f *acceptanceReceiptFixture) {
			f.header = &types.Header{}
		}, txsender.ErrInconclusive},
		{"header has another height", func(f *acceptanceReceiptFixture) {
			f.header = &types.Header{Number: big.NewInt(99)}
		}, txsender.ErrInconclusive},
		{"removed log", func(f *acceptanceReceiptFixture) {
			f.log.Removed = true
		}, txsender.ErrInconclusive},
		{"log has another block hash", func(f *acceptanceReceiptFixture) {
			f.log.BlockHash = common.HexToHash("0xbad")
		}, txsender.ErrInconclusive},
		{"log has no block hash", func(f *acceptanceReceiptFixture) {
			f.log.BlockHash = common.Hash{}
		}, txsender.ErrInconclusive},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAcceptanceReceiptFixture(t)
			test.change(f)
			f.expectReceipt()
			err := f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false)
			require.ErrorIs(t, err, test.cause)
			require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
			f.consensus.AssertNotCalled(t, "ParseEpochSealed", mock.Anything)
			f.repo.AssertNotCalled(t, "StorePRTChosenResult", mock.Anything, mock.Anything, mock.Anything,
				mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			f.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

func TestAcceptanceReceiptCanonicalHeaderFailureCanRecover(t *testing.T) {
	f := newAcceptanceReceiptFixture(t)
	f.headerErr = errors.New("temporary canonical header outage")
	f.expectReceipt()
	err := f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.ErrorIs(t, err, f.headerErr)
	f.repo.AssertNotCalled(t, "StorePRTChosenResult", mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	f.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	f.headerErr = nil
	f.expectReceipt()
	f.expectAcceptance()
	err = f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false)
	require.NoError(t, err)
}

func TestOrphanedAcceptanceReceiptCanRecoverOnCanonicalBranch(t *testing.T) {
	f := newAcceptanceReceiptFixture(t)
	canonicalHash := f.header.Hash()
	f.receipt.BlockHash = common.HexToHash("0xbad")
	f.log.BlockHash = f.receipt.BlockHash
	f.expectReceipt()
	// An orphaned event must never reach the decoder or a durable decision.
	// The same transaction can later execute on the canonical branch.
	err := f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	f.consensus.AssertNotCalled(t, "ParseEpochSealed", mock.Anything)
	f.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	f.receipt.BlockHash, f.log.BlockHash = canonicalHash, canonicalHash
	f.expectReceipt()
	f.expectAcceptance()
	err = f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false)
	require.NoError(t, err)
}

func TestCanonicalAcceptanceReceiptStillDetectsDivergence(t *testing.T) {
	for _, field := range []string{"machine", "outputs"} {
		t.Run(field, func(t *testing.T) {
			f := newAcceptanceReceiptFixture(t)
			var logs bytes.Buffer
			f.service.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.service.defaultBlock = model.DefaultBlock_Latest
			f.epoch.HtifTohostDataBlock[16] = 31
			f.expectReceipt()
			event := &idaveconsensus.IDaveConsensusEpochSealed{
				EpochNumber: big.NewInt(1), InitialMachineStateHash: *f.epoch.MachineHash,
				OutputsMerkleRoot: *f.epoch.TxBufferDataBlock, Raw: *f.log,
			}
			if field == "machine" {
				event.InitialMachineStateHash = common.HexToHash("0xbad")
			} else {
				event.OutputsMerkleRoot = common.HexToHash("0xbad")
			}
			f.consensus.On("ParseEpochSealed", *f.log).Return(event, nil).Once()
			f.expectChosenResult(event.InitialMachineStateHash, event.OutputsMerkleRoot, nil)
			expectPRTVerdict(f.repo, f.app, f.epoch, 100, repository.EpochClaimResult{}, nil)
			expectPRTVerdict(f.repo, f.app, f.epoch, 100, repository.EpochClaimResult{
				Changed: true, Status: model.EpochStatus_ClaimLost, ApplicationDiverged: true,
			}, nil)
			expectStoredProtection(t, f.repo, f.app, f.epoch)
			err := f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false)
			require.NoError(t, err)
			require.Equal(t, model.EpochStatus_ClaimLost, f.epoch.Status)
			require.Equal(t, model.ApplicationStatus_Diverged, f.app.Status)
			records := prtIORRecords(t, &logs, "ior_inputs_finalized")
			require.Len(t, records, 1)
			require.Equal(t, f.log.TxHash.Hex(), records[0]["event_transaction"])
			require.Empty(t, prtIORRecords(t, &logs, "ior_result_accepted"))
		})
	}
}

func TestVerifiedAcceptancePrecedesExactJoinRecovery(t *testing.T) {
	f := newAcceptanceReceiptFixture(t)
	f.epoch.SubmittedAtBlock = nil
	f.expectReceipt()
	f.expectAcceptance()
	f.repo.On("ListAcceptedPRTSubmissions", mock.Anything, f.app.ID, uint64(100)).
		Return(nil, nil).Once()
	f.repo.On("FindRootJoinByCommitment", mock.Anything, f.app.ID, f.epoch.Index,
		*f.epoch.TournamentAddress, *f.epoch.Commitment, *f.epoch.MachineHash, uint64(100)).Return(nil, nil).Maybe()

	err := f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimAccepted, f.epoch.Status)
	require.Equal(t, *f.epoch.TxBufferDataBlock, *f.epoch.ChainOutputsRoot)
	require.Nil(t, f.epoch.SubmittedAtBlock)
	f.repo.AssertNumberOfCalls(t, "FindRootJoinByCommitment", 0)

	f.app.Status = model.ApplicationStatus_Diverged
	join := repository.EpochEvent{Block: 80, TransactionHash: common.HexToHash("0x80")}
	f.repo.On("ListAcceptedPRTSubmissions", mock.Anything, f.app.ID, uint64(100)).
		Return([]repository.EpochSubmission{{Index: f.epoch.Index, Event: join}}, nil).Once()
	f.repo.On("StoreEpochSubmission", mock.Anything, f.app.ID, f.epoch.Index, join,
		&repository.DeploymentAssessment{Identity: deploymentIdentity(f.app), ResetGeneration: 1}).Return(nil).Once()
	sibling := checkpointEpoch(1, "0x101")
	ordinary := errors.New("root result read failed")
	expectPRTVerdict(f.repo, f.app, sibling, 100, repository.EpochClaimResult{}, ordinary)
	f.repo.On("FindRootJoinByCommitment", mock.Anything, f.app.ID, sibling.Index,
		*sibling.TournamentAddress, *sibling.Commitment, *sibling.MachineHash, uint64(100)).Return(nil, nil).Once()
	restarted, _ := newPRTServiceMock()
	restarted.repository, restarted.client = f.repo, f.client
	admitTestDeployment(restarted, f.repo, f.app)
	err = restarted.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch, sibling}, f.consensus, 100, false)
	require.ErrorIs(t, err, ordinary)
	require.Equal(t, model.EpochStatus_ClaimAccepted, f.epoch.Status)
	f.client.AssertNumberOfCalls(t, "TransactionReceipt", 1)
}

func TestExactJoinCanBeStoredAfterDaveLoss(t *testing.T) {
	f := newAcceptanceReceiptFixture(t)
	f.app.Status = model.ApplicationStatus_Diverged
	f.epoch.Status = model.EpochStatus_ClaimLost
	f.epoch.SubmittedAtBlock = nil
	f.epoch.AcceptedAtBlock = nil
	f.epoch.AcceptedTransactionHash = nil
	join := repository.EpochEvent{Block: 80, TransactionHash: common.HexToHash("0x80")}
	expectPRTVerdict(f.repo, f.app, f.epoch, 100, repository.EpochClaimResult{Status: model.EpochStatus_ClaimLost}, nil)
	f.repo.On("FindRootJoinByCommitment", mock.Anything, f.app.ID, f.epoch.Index,
		*f.epoch.TournamentAddress, *f.epoch.Commitment, *f.epoch.MachineHash, uint64(100)).Return(&join, nil).Once()
	f.repo.On("StoreEpochSubmission", mock.Anything, f.app.ID, f.epoch.Index, join,
		&repository.DeploymentAssessment{Identity: deploymentIdentity(f.app), ResetGeneration: 1}).Return(nil).Once()

	require.NoError(t, f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false))
	require.Equal(t, model.EpochStatus_ClaimLost, f.epoch.Status)
	require.Equal(t, model.ApplicationStatus_Diverged, f.app.Status)
}

func TestDaveJoinRecoveryContinuesWithoutAcceptanceReceipt(t *testing.T) {
	unavailable := errors.New("receipt temporarily unavailable")
	for _, test := range []struct {
		name string
		want error
	}{
		{name: "unavailable receipt", want: unavailable},
		{name: "orphaned receipt", want: txsender.ErrInconclusive},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAcceptanceReceiptFixture(t)
			f.app.Status = model.ApplicationStatus_Diverged
			f.epoch.Status = model.EpochStatus_ClaimLost
			f.epoch.SubmittedAtBlock = nil
			accepted := checkpointEpoch(1, "0x101")
			accepted.Status = model.EpochStatus_ClaimAccepted
			expectPRTVerdict(f.repo, f.app, f.epoch, 100, repository.EpochClaimResult{Status: model.EpochStatus_ClaimLost}, nil)
			if test.want == unavailable {
				f.client.On("TransactionReceipt", mock.Anything, *f.epoch.AcceptedTransactionHash).Return(nil, unavailable).Once()
			} else {
				f.receipt.BlockHash = common.HexToHash("0xbad")
				f.log.BlockHash = f.receipt.BlockHash
				f.expectReceipt()
			}

			join := repository.EpochEvent{Block: 80, TransactionHash: common.HexToHash("0x80")}
			f.repo.On("FindRootJoinByCommitment", mock.Anything, f.app.ID, f.epoch.Index,
				*f.epoch.TournamentAddress, *f.epoch.Commitment, *f.epoch.MachineHash, uint64(100)).Return(&join, nil).Once()
			f.repo.On("StoreEpochSubmission", mock.Anything, f.app.ID, f.epoch.Index, join,
				&repository.DeploymentAssessment{Identity: deploymentIdentity(f.app), ResetGeneration: 1}).Return(nil).Once()
			f.repo.On("ListAcceptedPRTSubmissions", mock.Anything, f.app.ID, uint64(100)).Return(nil, nil).Once()

			err := f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch, accepted}, f.consensus, 100, false)
			require.ErrorIs(t, err, test.want)
			f.repo.AssertNumberOfCalls(t, "StorePRTChosenResult", 0)
			require.Equal(t, model.ApplicationStatus_Diverged, f.app.Status)
		})
	}
}

func TestDaveSubmissionEvidenceConflictCorruptsApplication(t *testing.T) {
	const pointLookup = "point lookup"
	for _, source := range []string{pointLookup, "recovery selection", "recovery write"} {
		t.Run(source, func(t *testing.T) {
			f := newAcceptanceReceiptFixture(t)
			f.epoch.Status = model.EpochStatus_ClaimAccepted
			f.epoch.SubmittedAtBlock = nil
			f.repo.On("UpdateApplicationStatus", mock.Anything, f.app.ID, model.ApplicationStatus_Corrupted,
				mock.Anything).Return(nil).Once()
			expectStoredProtection(t, f.repo, f.app)
			epochs := []*model.Epoch{f.epoch}
			wantWrites := 0

			switch source {
			case pointLookup:
				computed := checkpointEpoch(1, "0x101")
				epochs = append(epochs, computed)
				f.repo.On("FindRootJoinByCommitment", mock.Anything, f.app.ID, computed.Index,
					*computed.TournamentAddress, *computed.Commitment, *computed.MachineHash, uint64(100)).
					Return(nil, repository.ErrEpochEvidenceConflict).Once()
				f.repo.On("ListAcceptedPRTSubmissions", mock.Anything, f.app.ID, uint64(100)).Return(nil, nil).Maybe()
			case "recovery selection":
				f.repo.On("ListAcceptedPRTSubmissions", mock.Anything, f.app.ID, uint64(100)).
					Return(nil, repository.ErrEpochEvidenceConflict).Once()
			case "recovery write":
				first := repository.EpochSubmission{
					Index: 0, Event: repository.EpochEvent{Block: 80, TransactionHash: common.HexToHash("0x80")}}
				second := repository.EpochSubmission{
					Index: 1, Event: repository.EpochEvent{Block: 81, TransactionHash: common.HexToHash("0x81")}}
				f.repo.On("ListAcceptedPRTSubmissions", mock.Anything, f.app.ID, uint64(100)).
					Return([]repository.EpochSubmission{first, second}, nil).Once()
				f.repo.On("StoreEpochSubmission", mock.Anything, f.app.ID, first.Index, first.Event,
					&repository.DeploymentAssessment{Identity: deploymentIdentity(f.app), ResetGeneration: 1}).
					Return(repository.ErrEpochEvidenceConflict).Once()
				wantWrites = 1
			}

			err := f.service.reconcileAcceptedEpochs(t.Context(), f.app, epochs, f.consensus, 100, false)
			require.ErrorIs(t, err, repository.ErrEpochEvidenceConflict)
			require.Equal(t, model.ApplicationStatus_Corrupted, f.app.Status)
			f.repo.AssertNumberOfCalls(t, "StoreEpochSubmission", wantWrites)
			if source == pointLookup {
				f.repo.AssertNumberOfCalls(t, "ListAcceptedPRTSubmissions", 0)
			}
		})
	}
}

func TestDaveAcceptedJoinRecoveryStopsAfterCancellation(t *testing.T) {
	f := newAcceptanceReceiptFixture(t)
	f.epoch.Status = model.EpochStatus_ClaimAccepted
	f.epoch.SubmittedAtBlock = nil
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := repository.EpochSubmission{Index: 0, Event: repository.EpochEvent{Block: 80, TransactionHash: common.HexToHash("0x80")}}
	second := repository.EpochSubmission{Index: 1, Event: repository.EpochEvent{Block: 81, TransactionHash: common.HexToHash("0x81")}}
	f.repo.On("ListAcceptedPRTSubmissions", mock.Anything, f.app.ID, uint64(100)).
		Return([]repository.EpochSubmission{first, second}, nil).Once()
	f.repo.On("StoreEpochSubmission", mock.Anything, f.app.ID, first.Index, first.Event,
		&repository.DeploymentAssessment{Identity: deploymentIdentity(f.app), ResetGeneration: 1}).
		Run(func(mock.Arguments) { cancel() }).Return(nil).Once()

	err := f.service.reconcileAcceptedEpochs(ctx, f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false)
	require.ErrorIs(t, err, context.Canceled)
	f.repo.AssertNumberOfCalls(t, "StoreEpochSubmission", 1)
}

func TestDaveAcceptedJoinRecoveryStopsWhenDeploymentAdmissionChanges(t *testing.T) {
	f := newAcceptanceReceiptFixture(t)
	f.epoch.Status = model.EpochStatus_ClaimAccepted
	f.epoch.SubmittedAtBlock = nil
	first := repository.EpochSubmission{Index: 0, Event: repository.EpochEvent{Block: 80, TransactionHash: common.HexToHash("0x80")}}
	second := repository.EpochSubmission{Index: 1, Event: repository.EpochEvent{Block: 81, TransactionHash: common.HexToHash("0x81")}}
	f.repo.On("ListAcceptedPRTSubmissions", mock.Anything, f.app.ID, uint64(100)).
		Return([]repository.EpochSubmission{first, second}, nil).Once()
	f.repo.On("StoreEpochSubmission", mock.Anything, f.app.ID, first.Index, first.Event,
		&repository.DeploymentAssessment{Identity: deploymentIdentity(f.app), ResetGeneration: 1}).Return(repository.ErrNoUpdate).Once()

	err := f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.ErrorContains(t, err, "StoreEpochSubmission")
	f.repo.AssertNumberOfCalls(t, "StoreEpochSubmission", 1)
}

func TestDaveComparisonRejectsMissingPublishedCommitment(t *testing.T) {
	f := newAcceptanceReceiptFixture(t)
	f.epoch.Commitment = nil
	err := f.service.compareObservedEpoch(t.Context(), f.app, f.epoch, f.consensus, 1, 100, false)
	require.ErrorIs(t, err, repository.ErrEpochEvidenceConflict)
	f.client.AssertNumberOfCalls(t, "TransactionReceipt", 0)
}

func TestDaveAcceptanceRejectsChangedObservationHead(t *testing.T) {
	f := newAcceptanceReceiptFixture(t)
	f.service.defaultBlock = model.DefaultBlock_Finalized
	f.expectReceipt()
	expectPRTVerdict(f.repo, f.app, f.epoch, 100, repository.EpochClaimResult{}, nil)
	f.consensus.On("ParseEpochSealed", *f.log).Return(&idaveconsensus.IDaveConsensusEpochSealed{
		EpochNumber: big.NewInt(1), Raw: *f.log,
	}, nil).Once()
	changed := types.CopyHeader(f.header)
	changed.Extra = []byte("replacement")
	f.client.On("HeaderByNumber", mock.Anything, f.header.Number).Return(changed, nil).Once()

	ctx := withLiveBlock(t.Context(), 100, f.header.Hash())
	err := f.service.compareObservedEpoch(ctx, f.app, f.epoch, f.consensus, 1, 100, false)
	require.ErrorIs(t, err, txsender.ErrFinality)
	require.True(t, f.service.publicationStopped())
	f.repo.AssertNumberOfCalls(t, "StorePRTChosenResult", 0)
	f.repo.AssertNumberOfCalls(t, "ReconcileEpochClaim", 1)
}
