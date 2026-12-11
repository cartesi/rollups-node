// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	getOutputsMerkleRootValidatorMethod = "GetOutputsMerkleRootValidator"
	getApplicationContractMethod        = "GetApplicationContract"
)

func TestDaveRegistrationMismatchStopsBothInputScans(t *testing.T) {
	const head = uint64(90)
	const reregister = "PRT registration mismatch. Re-register with the correct contract links"
	for _, test := range []struct{ method, cause, alert string }{
		{getOutputsMerkleRootValidatorMethod, "consensus_address", "PRT registration mismatch. Keep the application " +
			"registered and enabled until each obligation in the obligations field closes and each bond is recovered"},
		{getApplicationContractMethod, "dave_application_address", reregister},
		{"GetInputBox", "input_box", reregister},
	} {
		t.Run(test.cause, func(t *testing.T) {
			repo := newMockRepository()
			inputBox := newMockInputBox()
			dave := newMockDaveConsensus()
			app := newDaveAppContracts(inputBox, dave)
			var output bytes.Buffer
			reader := &Service{client: canonicalTestClient{}, repository: repo}
			reader.Logger = slog.New(slog.NewTextHandler(&output, nil))
			app.application.IInputBoxBlock = 17
			app.application.LastEpochCheckBlock = 80
			app.application.LastInputCheckBlock = 81
			// A record from an earlier pass stays: the reader deletes it only after
			// it reads each registered link and each link matches.
			app.application.Verification.Registration = &model.ApplicationVerification{
				Result: model.VerificationMismatch, Cause: new(test.cause), Block: 80,
			}
			calls := &dave.Mock
			if test.method == getOutputsMerkleRootValidatorMethod {
				calls = &app.applicationContract.(*MockApplicationContract).Mock
			}
			calls.On(test.method, protectedBlockRange(head, head+1)).Return(common.HexToAddress("0x12345"), nil).Times(3)
			// Record the registered reads too. Without an expectation, the mocks return them
			// without a call record, and the order check below cannot fail.
			if test.method != getApplicationContractMethod {
				dave.On(getApplicationContractMethod, mock.Anything).Return(app1Addr, nil).Maybe()
			}
			if test.method != getOutputsMerkleRootValidatorMethod {
				app.applicationContract.(*MockApplicationContract).On(getOutputsMerkleRootValidatorMethod, mock.Anything).
					Return(consensusAddr, nil).Maybe()
			}
			source := repository.DaveInputSource{DeploymentIdentity: repository.DeploymentIdentity{
				ApplicationID: 1, ApplicationAddress: app1Addr, ConsensusAddress: consensusAddr,
			}, InputBox: inputBoxAddr, ScanFloor: 17}
			repo.On("RecordRegistrationMismatch", mock.Anything, source, head, test.cause).Return(repository.ErrNoUpdate).Once()
			repo.On("RecordRegistrationMismatch", mock.Anything, source, head, test.cause).Return(nil).Twice()

			require.True(t, reader.scanDaveConsensusEpochsAndInputs(t.Context(), []appContracts{app}, head))
			require.Contains(t, output.String(), "registration changed before the mismatch could be recorded")
			require.NotContains(t, output.String(), "result=MISMATCH")
			require.NotContains(t, output.String(), "level=ERROR")
			require.Empty(t, reader.registrationNotices)
			output.Reset()

			for range 2 {
				require.True(t, reader.scanDaveConsensusEpochsAndInputs(t.Context(), []appContracts{app}, head))
			}
			require.Len(t, repo.Calls, 3, "only the conditional registration writer may run")
			repo.AssertExpectations(t)
			calls.AssertExpectations(t)
			if test.cause == "dave_application_address" {
				// The reverse validator link cannot classify a registration for a different Dave application.
				app.applicationContract.(*MockApplicationContract).AssertNotCalled(t, getOutputsMerkleRootValidatorMethod, mock.Anything)
			}
			require.Equal(t, uint64(80), app.application.LastEpochCheckBlock)
			require.Equal(t, uint64(81), app.application.LastInputCheckBlock)
			require.Empty(t, inputBox.Calls)
			require.Contains(t, output.String(), "result=MISMATCH")
			require.Contains(t, output.String(), "cause="+test.cause)
			require.Equal(t, 1, strings.Count(output.String(), `level=ERROR msg="`+test.alert+`"`))
		})
	}
}

func TestDaveRegistrationWaitSkipsBothInputScans(t *testing.T) {
	const head uint64 = 90
	rpcErr := errors.New("provider cannot read pinned state")
	for _, test := range []struct {
		name, method, logText string
		err                   error
		scanOK                bool
	}{
		{
			name: "missing Application code", method: getOutputsMerkleRootValidatorMethod, err: bind.ErrNoCode, scanOK: true,
		},
		{
			name: "missing Dave code", method: getApplicationContractMethod, err: bind.ErrNoCode, scanOK: true,
		},
		{
			name: "RPC failure", method: getApplicationContractMethod, err: rpcErr, logText: rpcErr.Error(),
		},
		{
			name: "zero consensus", method: getOutputsMerkleRootValidatorMethod,
			logText: "missing registered Dave linkage consensus_address",
		},
		{
			name: "zero application", method: getApplicationContractMethod,
			logText: "missing registered Dave linkage dave_application_address",
		},
		{
			name: "zero InputBox", method: "GetInputBox", logText: "missing registered Dave linkage input_box",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := newMockRepository()
			inputBox := newMockInputBox()
			dave := newMockDaveConsensus()
			app := newDaveAppContracts(inputBox, dave)
			app.application.LastEpochCheckBlock = 80
			app.application.LastInputCheckBlock = 81
			// An unknown read does not end a stored record.
			app.application.Verification.Registration = &model.ApplicationVerification{
				Result: model.VerificationMismatch, Cause: new("consensus_address"), Block: 80,
			}
			var output bytes.Buffer
			reader := &Service{client: canonicalTestClient{}, repository: repo}
			reader.Logger = slog.New(slog.NewTextHandler(&output, nil))
			calls := &dave.Mock
			if test.method == getOutputsMerkleRootValidatorMethod {
				calls = &app.applicationContract.(*MockApplicationContract).Mock
			}
			calls.On(test.method, protectedBlockRange(head, head+1)).Return(common.Address{}, test.err).Once()

			require.Equal(t, test.scanOK, reader.scanDaveConsensusEpochsAndInputs(t.Context(), []appContracts{app}, head))
			calls.AssertExpectations(t)
			require.Empty(t, repo.Calls)
			require.Empty(t, inputBox.Calls)
			require.Empty(t, reader.registrationNotices)
			require.Equal(t, uint64(80), app.application.LastEpochCheckBlock)
			require.Equal(t, uint64(81), app.application.LastInputCheckBlock)
			if test.logText == "" {
				require.Empty(t, output.String())
			} else {
				require.Contains(t, output.String(), test.logText)
				require.Contains(t, output.String(), "level=WARN")
				require.NotContains(t, output.String(), "result=MISMATCH")
			}
		})
	}
}

func TestDaveRegistrationMismatchRequiresCurrentObservation(t *testing.T) {
	const head uint64 = 90
	repo := newMockRepository()
	inputBox := newMockInputBox()
	dave := newMockDaveConsensus()
	app := newDaveAppContracts(inputBox, dave)
	dave.On("GetInputBox", protectedBlockRange(head, head+1)).Return(common.HexToAddress("0x12345"), nil).Once()
	client := newMockEthClient()
	first, second := makeHeader(head), makeHeader(head)
	second.Extra = []byte{1}
	number := new(big.Int).SetUint64(head)
	client.On("HeaderByNumber", t.Context(), number).Return(&first, nil).Once()
	client.On("HeaderByNumber", t.Context(), number).Return(&second, nil).Once()
	var output bytes.Buffer
	reader := &Service{client: client, repository: repo}
	reader.Logger = slog.New(slog.NewTextHandler(&output, nil))

	require.False(t, reader.scanDaveConsensusEpochsAndInputs(t.Context(), []appContracts{app}, head))
	require.Empty(t, repo.Calls)
	require.Empty(t, inputBox.Calls)
	require.Contains(t, output.String(), "observation block 90 changed")
	require.NotContains(t, output.String(), "result=MISMATCH")
	client.AssertExpectations(t)
	dave.AssertExpectations(t)
}

// A pass that reads the registered links again deletes the stored mismatch
// record. The application list carries that record, so a new reader with no
// notice after a restart deletes it too, and a healthy application costs no
// statement. A failed delete does not stop the scan; the next pass tries again.
// A view older than the record, as from a backend that is behind, keeps the
// record and the alert memory. A different link or an unknown read keeps the
// record:
// TestDaveRegistrationMismatchStopsBothInputScans and
// TestDaveRegistrationWaitSkipsBothInputScans start with a stored record.
func TestDaveRegistrationRecordEndsWhenTheLinksMatchAgain(t *testing.T) {
	const head uint64 = 90
	const resumed = `level=INFO msg="Dave input source check resumed"`
	const deleteWarning = `level=WARN msg="Cannot delete the Dave registration mismatch record; the next pass tries again"`
	for _, test := range []struct {
		name        string
		recordBlock hexutil.Uint64 // the block of the stored record; zero: no record
		deletes     []error
		resumed     int
		warnings    int
		alertKept   bool
	}{
		{name: "restart with a stored record", recordBlock: 80, deletes: []error{nil}, resumed: 1},
		{name: "failed delete", recordBlock: 80, deletes: []error{errors.New("database unavailable"), nil}, resumed: 1, warnings: 1},
		{name: "record already gone", recordBlock: 80, deletes: []error{repository.ErrNoUpdate}},
		{name: "healthy application"},
		{name: "view older than the record", recordBlock: hexutil.Uint64(head + 10), alertKept: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := newMockRepository()
			app := newDaveAppContracts(newMockInputBox(), newMockDaveConsensus())
			if test.recordBlock != 0 {
				app.application.Verification.Registration = &model.ApplicationVerification{
					Result: model.VerificationMismatch, Cause: new("consensus_address"), Block: test.recordBlock,
				}
			}
			source := repository.NewDaveInputSource(app.application)
			for _, err := range test.deletes {
				repo.On("DeleteRegistrationMismatch", mock.Anything, source).Return(err).Once()
			}
			// A delete that the row does not list is recorded too, so the count check below can fail.
			repo.On("DeleteRegistrationMismatch", mock.Anything, source).Return(nil).Maybe()
			var output bytes.Buffer
			reader := &Service{client: canonicalTestClient{}, repository: repo}
			reader.Logger = slog.New(slog.NewTextHandler(&output, nil))
			reader.registrationNotices = map[int64]registrationNotice{source.ApplicationID: {cause: "consensus_address"}}

			for range max(len(test.deletes), 1) {
				// The record stays in the application list until a delete succeeds.
				checked, err := reader.checkDaveInputSource(t.Context(), app, head)
				require.NoError(t, err)
				require.Equal(t, &source, checked, "the scan of the pass continues")
			}
			repo.AssertExpectations(t)
			require.Len(t, repo.Calls, len(test.deletes))
			require.Equal(t, test.resumed, strings.Count(output.String(), resumed))
			require.Equal(t, test.warnings, strings.Count(output.String(), deleteWarning))
			_, alertKept := reader.registrationNotices[source.ApplicationID]
			require.Equal(t, test.alertKept, alertKept, "the alert memory")
		})
	}
}

// The delete can fail in the pass that moves the last cursor of a foreclosed
// application to its foreclose block. The application list of the next pass
// still carries the record, so that pass checks the links again and deletes the
// record. Both scans already cover the foreclose block, and the pass that
// moved them read the stages through it, so this pass reads no input, no epoch
// and no stage. A registration record that is not a mismatch keeps no link
// check.
func TestDaveRegistrationDeleteRetriesAfterTheForecloseBlock(t *testing.T) {
	const forecloseBlock, head uint64 = 100, 120
	repo := newMockRepository()
	inputBox := newMockInputBox()
	dave := newMockDaveConsensus()
	var stages stageReads
	reader := &Service{client: canonicalTestClient{}, repository: stageCountingRepository{repo, &stages}}
	reader.Logger = testLogger(t)
	// listed gives the application as the list of a pass gives it. Its output and
	// post-foreclosure scans have nothing to do at this head.
	listed := func(inputCursor uint64) appContracts {
		app := newDaveAppContracts(inputBox, dave)
		app.daveConsensus = stageCountingDave{dave, &stages}
		application := app.application
		application.Enabled, application.ConsensusType = true, model.Consensus_PRT
		application.ForecloseBlock, application.LastEpochCheckBlock = forecloseBlock, forecloseBlock
		application.LastInputCheckBlock = inputCursor
		application.LastOutputCheckBlock, application.LastAccountsDriveProvedCheckBlock = head, head
		application.Verification.Registration = &model.ApplicationVerification{
			Result: model.VerificationMismatch, Cause: new("consensus_address"), Block: 90,
		}
		return app
	}
	// Its registration record is not a mismatch, so it gets no link check. It has
	// no contract adapters: a link check of it would fail the pass.
	verified := appContracts{application: &model.Application{
		ID: 2, Name: "verified-registration", Enabled: true, ConsensusType: model.Consensus_PRT,
		IApplicationAddress: app2Addr, ForecloseBlock: forecloseBlock, LastEpochCheckBlock: forecloseBlock,
		LastInputCheckBlock: forecloseBlock, LastOutputCheckBlock: head, LastAccountsDriveProvedCheckBlock: head,
		Verification: model.ApplicationVerifications{
			Registration: &model.ApplicationVerification{Result: model.VerificationVerified, Block: 90},
		},
	}}
	first := listed(forecloseBlock - 1)
	source := repository.NewDaveInputSource(first.application)
	repo.On("DeleteRegistrationMismatch", mock.Anything, source).Return(errors.New("database unavailable")).Once()
	repo.On("DeleteRegistrationMismatch", mock.Anything, source).Return(nil).Once()
	// The first pass stores the open epoch through the foreclose block.
	repo.On("GetLastNonOpenEpoch", mock.Anything, app1Addr.Hex()).
		Return(&model.Epoch{Index: 0, LastBlock: 90, Status: model.EpochStatus_Closed}, nil).Once()
	repo.On("GetEpoch", mock.Anything, app1Addr.Hex(), uint64(1)).Return(nil, nil).Once()
	repo.On("GetEventLastCheckBlock", mock.Anything, first.application.ID, model.MonitoredEvent_InputAdded).
		Return(forecloseBlock-1, nil).Once()
	repo.On("GetNumberOfInputs", mock.Anything, app1Addr.Hex()).Return(uint64(0), nil).Once()
	inputBox.On("GetNumberOfInputs", blockRange(forecloseBlock, forecloseBlock+1), app1Addr).Return(new(big.Int), nil).Once()
	repo.On("CreateEpochsAndInputs", mock.Anything, app1Addr.Hex(), mock.Anything, forecloseBlock).Return(nil).Once()

	require.True(t, reader.runBlockScanners(t.Context(), []appContracts{first, verified}, head),
		"a failed delete does not fail the pass, and the verified application gets no link check")
	require.Equal(t, stageReads{current: 1, windows: 1}, stages, "the first pass reads the stages through the foreclose block")
	firstCalls, firstInputReads := len(repo.Calls), len(inputBox.Calls)
	stages = stageReads{}
	require.True(t, reader.runBlockScanners(t.Context(), []appContracts{listed(forecloseBlock), verified}, head))

	repo.AssertExpectations(t)
	inputBox.AssertExpectations(t)
	second := repo.Calls[firstCalls:]
	require.Len(t, second, 1, "the second pass deletes the record; its sealed-epoch and input scans read nothing")
	require.Equal(t, "DeleteRegistrationMismatch", second[0].Method)
	require.Len(t, inputBox.Calls, firstInputReads, "the second pass reads no input")
	require.Empty(t, dave.Calls, "the sealed cursor already covers the foreclose block")
	require.Zero(t, stages, "the second pass reads no stage")
}

// stageReads counts the two stage reads of the Dave scan: the current stage of
// the Dave contract and the accepted epochs with no stage in the epoch table.
// The mocks give both with no call record.
type stageReads struct{ current, windows int }

type stageCountingDave struct {
	*MockDaveConsensus
	reads *stageReads
}

func (d stageCountingDave) ReadCurrentStage(ctx context.Context, head uint64) (*repository.PRTEpochStage, error) {
	d.reads.current++
	return d.MockDaveConsensus.ReadCurrentStage(ctx, head)
}

type stageCountingRepository struct {
	*MockRepository
	reads *stageReads
}

func (r stageCountingRepository) ListAcceptedPRTStageWindows(
	ctx context.Context, appID int64, head, fromIndex uint64,
) ([]repository.PRTStageWindow, error) {
	r.reads.windows++
	return r.MockRepository.ListAcceptedPRTStageWindows(ctx, appID, head, fromIndex)
}

type registrationClockRepository struct {
	*MockRepository
}

func (r registrationClockRepository) GetTournament(ctx context.Context, app, root string) (*model.Tournament, error) {
	result := r.Called(ctx, app, root)
	return result.Get(0).(*model.Tournament), result.Error(1)
}

func TestDaveRegistrationMismatchReportsNumericDeadlines(t *testing.T) {
	const head uint64 = 90
	repo := registrationClockRepository{newMockRepository()}
	app := newDaveAppContracts(nil, nil)
	root, rootWithoutClock := common.HexToAddress("0x987"), common.HexToAddress("0x988")
	repo.On("ListEpochs", mock.Anything, app1Addr.Hex(), mock.Anything, repository.Pagination{}, false).
		Return([]*model.Epoch{
			{ApplicationID: 1, Index: 1, Status: model.EpochStatus_Closed, LastBlock: 70, TournamentAddress: &root},
			{ApplicationID: 1, Index: 2, Status: model.EpochStatus_Closed, LastBlock: 80, TournamentAddress: &rootWithoutClock},
		}, uint64(2), nil).Once()
	repo.On("GetTournament", mock.Anything, app1Addr.Hex(), root.Hex()).
		Return(&model.Tournament{ApplicationID: 1, Address: root, EpochIndex: 1, StartInstant: 70, Allowance: 125}, nil).Once()
	repo.On("GetTournament", mock.Anything, app1Addr.Hex(), rootWithoutClock.Hex()).
		Return((*model.Tournament)(nil), nil).Once()
	var output bytes.Buffer
	reader := &Service{repository: repo}
	reader.Logger = slog.New(slog.NewTextHandler(&output, nil))

	reader.reportRegistrationMismatch(t.Context(), app, head, testBlockHash(head),
		"input_box", inputBoxAddr, common.HexToAddress("0x12345"))

	require.Contains(t, output.String(), "closing_block:195")
	require.Equal(t, 1, bytes.Count(output.Bytes(), []byte("closing_block:")))
	require.Contains(t, output.String(), "clock_available:false")
	require.Contains(t, output.String(), "clock_error:root descriptor is not stored")
	repo.AssertExpectations(t)
}
