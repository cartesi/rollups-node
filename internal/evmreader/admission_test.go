// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// The application of these tests has its InputBox at block 10 and its own
// deployment at block 120. Its input scan starts at block 120, so the check
// reads the input count at block 119. The view is block 200.
const (
	admissionHead          uint64 = 200
	admissionInputBoxBlock uint64 = 10
	admissionDeployment    uint64 = 120
)

const refusalReason = "unsupported application, the InputBox holds inputs before the scan start block: " +
	"InputBox 0xBa3Cf8fB82E43D370117A0b7296f91ED674E94e3 holds 2 inputs of application " +
	"0x2E663fe9aE92275242406A185AA4fC8174339D3E before block 120, the first block of the input scan " +
	"(InputBox deployment block 10, application deployment block 120). The node stores no input or epoch " +
	"of this application and computes and settles nothing for it. Disable it with " +
	"`cartesi-rollups-cli app status 0x2E663fe9aE92275242406A185AA4fC8174339D3E disabled`; " +
	"enabling it again gives the same result."

type admissionCase struct {
	reader   *Service
	repo     *MockRepository
	contract *MockApplicationContract
	inputBox *MockInputBox
	app      appContracts
	logs     *bytes.Buffer
}

func newAdmissionCase() *admissionCase {
	c := &admissionCase{
		repo:     newMockRepository(),
		contract: newMockApplicationContract(),
		inputBox: newMockInputBox(),
		logs:     &bytes.Buffer{},
	}
	c.reader = &Service{repository: c.repo}
	c.reader.Logger = slog.New(slog.NewTextHandler(c.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c.app = appContracts{
		application: &model.Application{
			ID: 1, Name: "refused", Enabled: true, Status: model.ApplicationStatus_OK, ConsensusType: model.Consensus_Authority,
			IApplicationAddress: app1Addr, IConsensusAddress: consensusAddr, IInputBoxAddress: inputBoxAddr,
			IInputBoxBlock: admissionInputBoxBlock, EpochLength: 10,
		},
		applicationContract: c.contract,
		inputSource:         c.inputBox,
	}
	return c
}

func (c *admissionCase) onDeployment() *mock.Call {
	return c.contract.On("GetDeploymentBlockNumber", blockRange(admissionHead, admissionHead+1)).
		Return(new(big.Int).SetUint64(admissionDeployment), nil)
}

func (c *admissionCase) onCount(count int64) *mock.Call {
	return c.inputBox.On("GetNumberOfInputs", blockRange(admissionDeployment-1, admissionDeployment), app1Addr).
		Return(big.NewInt(count), nil)
}

func (c *admissionCase) onRefusalWrite() *mock.Call {
	return c.repo.On("UpdateApplicationStatus", mock.Anything, int64(1), model.ApplicationStatus_Failed,
		mock.MatchedBy(func(reason *string) bool { return reason != nil && *reason == refusalReason }))
}

// assertNotScanned checks that no scanner read or wrote the application: no
// cursor, no foreclosure read, no output read and no input read.
func (c *admissionCase) assertNotScanned(t *testing.T) {
	t.Helper()
	c.repo.AssertNotCalled(t, "UpdateEventLastCheckBlock", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	c.repo.AssertNotCalled(t, "UpdateApplicationLastForecloseCheckBlock", mock.Anything, mock.Anything, mock.Anything)
	c.repo.AssertNotCalled(t, "CreateEpochsAndInputs", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	c.contract.AssertNotCalled(t, "IsForeclosed", mock.Anything)
	c.contract.AssertNotCalled(t, "RetrieveOutputExecutionEvents", mock.Anything)
	c.inputBox.AssertNotCalled(t, "RetrieveInputs", mock.Anything, mock.Anything, mock.Anything)
	require.Zero(t, c.app.application.LastInputCheckBlock)
	require.Zero(t, c.app.application.LastOutputCheckBlock)
	require.Zero(t, c.app.application.LastForecloseCheckBlock)
}

func (c *admissionCase) refusalLines() int {
	return strings.Count(c.logs.String(),
		`level=ERROR msg="Application refused: the InputBox holds inputs before the scan start block"`)
}

func TestAdmissionRefusesInputsBeforeScanStart(t *testing.T) {
	c := newAdmissionCase()
	c.onDeployment().Once()
	c.onCount(2).Once()
	c.onRefusalWrite().Return(nil).Once()

	// An application whose scan started is read in the same pass.
	startedContract := newMockApplicationContract()
	started := appContracts{
		application: &model.Application{
			ID: 2, Name: "started", Enabled: true, Status: model.ApplicationStatus_OK, ConsensusType: model.Consensus_Authority,
			IApplicationAddress: app2Addr, IConsensusAddress: consensusAddr, IInputBoxAddress: inputBoxAddr,
			IInputBoxBlock: admissionInputBoxBlock, EpochLength: 10, LastInputCheckBlock: 150,
			LastOutputCheckBlock: admissionHead, LastForecloseCheckBlock: admissionHead,
		},
		applicationContract: startedContract,
		inputSource:         c.inputBox,
	}
	c.inputBox.On("GetNumberOfInputs", mock.Anything, app2Addr).Return(big.NewInt(0), nil)
	c.repo.On("GetNumberOfInputs", mock.Anything, app2Addr.String()).Return(uint64(0), nil)
	c.repo.On("GetEpoch", mock.Anything, app2Addr.String(), uint64(15)).Return((*model.Epoch)(nil), nil)
	c.repo.On("UpdateEventLastCheckBlock", mock.Anything, []int64{2}, model.MonitoredEvent_InputAdded, admissionHead).
		Return(nil).Once()

	require.True(t, c.reader.runBlockScanners(t.Context(), []appContracts{c.app, started}, admissionHead),
		"a refusal is local to the application and does not fail the pass")

	require.Equal(t, model.ApplicationStatus_Failed, c.app.application.Status)
	require.Equal(t, refusalReason, *c.app.application.Reason)
	require.Contains(t, c.logs.String(),
		`level=ERROR msg="Application refused: the InputBox holds inputs before the scan start block" `+
			`condition=inputs_before_scan_start application=refused address=0x2e663fe9ae92275242406a185aa4fc8174339d3e `+
			`consensus_type=AUTHORITY inputbox_address=0xba3cf8fb82e43d370117a0b7296f91ed674e94e3 inputbox_block=10 `+
			`application_deployment_block=120 scan_start_block=120 inputs_before_scan_start=2 observation_block=200 `+
			"action=\"Disable it with `cartesi-rollups-cli app status 0x2E663fe9aE92275242406A185AA4fC8174339D3E disabled`; "+
			`enabling it again gives the same result"`)
	c.repo.AssertNotCalled(t, "UpdateEventLastCheckBlock", mock.Anything, []int64{1}, mock.Anything, mock.Anything)
	c.repo.AssertNotCalled(t, "UpdateApplicationLastForecloseCheckBlock", mock.Anything, int64(1), mock.Anything)
	c.contract.AssertNotCalled(t, "IsForeclosed", mock.Anything)
	c.contract.AssertNotCalled(t, "RetrieveOutputExecutionEvents", mock.Anything)
	c.inputBox.AssertNotCalled(t, "RetrieveInputs", mock.Anything, []common.Address{app1Addr}, mock.Anything)
	c.repo.AssertExpectations(t)
	c.contract.AssertExpectations(t)
}

func TestAdmissionAdmitsWithNoInputsBeforeScanStart(t *testing.T) {
	for _, test := range []struct {
		name            string
		deploymentBlock uint64
		// Zero means that the check must not read the input count.
		countBlock uint64
		cursor     uint64
	}{
		{name: "application after InputBox", deploymentBlock: 120, countBlock: 119, cursor: 119},
		{name: "application at observation block", deploymentBlock: admissionHead, countBlock: admissionHead - 1,
			cursor: admissionHead - 1},
		{name: "application before InputBox", deploymentBlock: 5, cursor: admissionInputBoxBlock - 1},
		{name: "application with InputBox", deploymentBlock: admissionInputBoxBlock, cursor: admissionInputBoxBlock - 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newAdmissionCase()
			c.contract.On("GetDeploymentBlockNumber", blockRange(admissionHead, admissionHead+1)).
				Return(new(big.Int).SetUint64(test.deploymentBlock), nil).Once()
			if test.countBlock != 0 {
				c.inputBox.On("GetNumberOfInputs", blockRange(test.countBlock, test.countBlock+1), app1Addr).
					Return(big.NewInt(0), nil).Once()
			}
			c.repo.On("UpdateEventLastCheckBlock", mock.Anything, []int64{1}, model.MonitoredEvent_InputAdded, test.cursor).
				Return(nil).Once()

			admitted, ok := c.reader.admitApplications(t.Context(), []appContracts{c.app}, admissionHead)

			require.True(t, ok)
			require.Equal(t, []int64{1}, planTargetIDs(admitted))
			require.Equal(t, test.cursor, c.app.application.LastInputCheckBlock)
			require.Equal(t, model.ApplicationStatus_OK, c.app.application.Status)
			c.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			c.repo.AssertExpectations(t)
			c.contract.AssertExpectations(t)
			c.inputBox.AssertExpectations(t)
			if test.countBlock == 0 {
				c.inputBox.AssertNotCalled(t, "GetNumberOfInputs", mock.Anything, mock.Anything)
			}
		})
	}
}

// A started scan needs no check: an application with a stored cursor is
// admitted with no chain read.
func TestAdmissionSkipsStartedScan(t *testing.T) {
	c := newAdmissionCase()
	c.app.application.LastInputCheckBlock = 150

	admitted, ok := c.reader.admitApplications(t.Context(), []appContracts{c.app}, admissionHead)

	require.True(t, ok)
	require.Equal(t, []int64{1}, planTargetIDs(admitted))
	c.contract.AssertNotCalled(t, "GetDeploymentBlockNumber", mock.Anything)
	c.inputBox.AssertNotCalled(t, "GetNumberOfInputs", mock.Anything, mock.Anything)
}

// The reader keeps the refusal while the listed status and reason are those
// that the refusal left: a later pass reads nothing for the application and
// writes nothing.
func TestAdmissionKeepsRefusalInMemory(t *testing.T) {
	c := newAdmissionCase()
	c.onDeployment().Once()
	c.onCount(2).Once()
	c.onRefusalWrite().Return(nil).Once()

	require.True(t, c.reader.runBlockScanners(t.Context(), []appContracts{c.app}, admissionHead))
	for range 3 {
		listed := *c.app.application // The next pass lists the stored row.
		require.True(t, c.reader.runBlockScanners(t.Context(), []appContracts{{application: &listed,
			applicationContract: c.contract, inputSource: c.inputBox}}, admissionHead+1))
	}

	require.Equal(t, 1, c.refusalLines())
	c.assertNotScanned(t)
	c.repo.AssertExpectations(t)
	c.contract.AssertExpectations(t)
	c.inputBox.AssertExpectations(t)
}

// Each change of the stored status or reason makes one new check, and the
// check writes the refusal reason again.
func TestAdmissionChecksAgainWhenStoredStatusChanges(t *testing.T) {
	otherReason := "template machine does not load"
	for _, test := range []struct {
		name   string
		status model.ApplicationStatus
		reason *string
	}{
		// The operator enable sets OK, and the database clears the reason.
		{name: "operator enable", status: model.ApplicationStatus_OK},
		// Another service can write FAILED between the enable and the next pass.
		{name: "enable then failure from another service", status: model.ApplicationStatus_Failed, reason: &otherReason},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newAdmissionCase()
			c.onDeployment().Twice()
			c.onCount(2).Twice()
			c.onRefusalWrite().Return(nil).Twice()

			require.True(t, c.reader.runBlockScanners(t.Context(), []appContracts{c.app}, admissionHead))
			listed := *c.app.application
			listed.Status, listed.Reason = test.status, test.reason
			again := appContracts{application: &listed, applicationContract: c.contract, inputSource: c.inputBox}
			require.True(t, c.reader.runBlockScanners(t.Context(), []appContracts{again}, admissionHead))
			// The second refusal stands for a third pass.
			third := listed
			require.True(t, c.reader.runBlockScanners(t.Context(), []appContracts{{application: &third,
				applicationContract: c.contract, inputSource: c.inputBox}}, admissionHead))

			require.Equal(t, model.ApplicationStatus_Failed, listed.Status)
			require.Equal(t, refusalReason, *listed.Reason)
			require.Equal(t, 2, c.refusalLines())
			c.assertNotScanned(t)
			c.repo.AssertExpectations(t)
			c.contract.AssertExpectations(t)
			c.inputBox.AssertExpectations(t)
		})
	}
}

// A disable ends the refusal in memory. The next enable makes a new check.
func TestAdmissionForgetsRefusalOfUnlistedApplication(t *testing.T) {
	c := newAdmissionCase()
	c.onDeployment().Twice()
	c.onCount(2).Twice()
	c.onRefusalWrite().Return(nil).Twice()

	require.True(t, c.reader.runBlockScanners(t.Context(), []appContracts{c.app}, admissionHead))
	require.True(t, c.reader.runBlockScanners(t.Context(), nil, admissionHead))
	listed := *c.app.application
	require.True(t, c.reader.runBlockScanners(t.Context(), []appContracts{{application: &listed,
		applicationContract: c.contract, inputSource: c.inputBox}}, admissionHead))

	require.Equal(t, 2, c.refusalLines())
	c.repo.AssertExpectations(t)
}

// After a restart the reader has no refusal in memory. A stored FAILED with the
// refusal reason is neither an admission nor a refusal: the new reader checks
// again before any scanner reads the application.
func TestAdmissionChecksAgainAfterRestart(t *testing.T) {
	c := newAdmissionCase()
	reason := refusalReason
	c.app.application.Status, c.app.application.Reason = model.ApplicationStatus_Failed, &reason
	c.onDeployment().Once()
	c.onCount(2).Once()
	c.onRefusalWrite().Return(nil).Once()

	require.True(t, c.reader.runBlockScanners(t.Context(), []appContracts{c.app}, admissionHead))

	require.Equal(t, 1, c.refusalLines())
	c.assertNotScanned(t)
	c.repo.AssertExpectations(t)
	c.contract.AssertExpectations(t)
	c.inputBox.AssertExpectations(t)
}

// A FAILED status that another service wrote before the first check does not
// hold the admission.
func TestAdmissionIgnoresFailureOfAnotherService(t *testing.T) {
	c := newAdmissionCase()
	otherReason := "template machine does not load"
	c.app.application.Status, c.app.application.Reason = model.ApplicationStatus_Failed, &otherReason
	c.onDeployment().Once()
	c.onCount(0).Once()
	c.repo.On("UpdateEventLastCheckBlock", mock.Anything, []int64{1}, model.MonitoredEvent_InputAdded, uint64(119)).
		Return(nil).Once()

	admitted, ok := c.reader.admitApplications(t.Context(), []appContracts{c.app}, admissionHead)

	require.True(t, ok)
	require.Equal(t, []int64{1}, planTargetIDs(admitted))
	c.repo.AssertExpectations(t)
}

// An unknown decision writes nothing: no status, no cursor and no refusal in
// memory. The application leaves the pass. A failed read or an invalid answer
// fails the pass; a view that does not show the contracts yet does not.
func TestAdmissionUnknownWritesNothing(t *testing.T) {
	readErr := errors.New("missing trie node")
	for _, test := range []struct {
		name          string
		inputBoxBlock uint64
		deployment    *big.Int
		deploymentErr error
		count         *big.Int
		countErr      error
		passOK        bool
	}{
		{name: "InputBox not visible", inputBoxBlock: admissionHead + 1, passOK: true},
		{name: "application not visible", deployment: new(big.Int), deploymentErr: bind.ErrNoCode, passOK: true},
		{name: "deployment read error", deployment: new(big.Int), deploymentErr: readErr},
		{name: "zero deployment block", deployment: new(big.Int)},
		{name: "deployment after observation block", deployment: new(big.Int).SetUint64(admissionHead + 1)},
		{name: "count read error", count: new(big.Int), countErr: readErr},
		{name: "count without value", count: (*big.Int)(nil)},
		{name: "InputBox without code at the count block", count: new(big.Int), countErr: bind.ErrNoCode},
		{name: "no InputBox block", inputBoxBlock: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newAdmissionCase()
			if test.name == "no InputBox block" || test.inputBoxBlock != 0 {
				c.app.application.IInputBoxBlock = test.inputBoxBlock
			}
			if test.deployment != nil {
				c.contract.On("GetDeploymentBlockNumber", blockRange(admissionHead, admissionHead+1)).
					Return(test.deployment, test.deploymentErr).Once()
			} else if test.count != nil || test.countErr != nil || test.name == "count without value" {
				c.onDeployment().Once()
				c.inputBox.On("GetNumberOfInputs", blockRange(admissionDeployment-1, admissionDeployment), app1Addr).
					Return(test.count, test.countErr).Once()
			}

			require.Equal(t, test.passOK, c.reader.runBlockScanners(t.Context(), []appContracts{c.app}, admissionHead))

			c.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			require.Empty(t, c.reader.refusals)
			require.Equal(t, model.ApplicationStatus_OK, c.app.application.Status)
			c.assertNotScanned(t)
			c.contract.AssertExpectations(t)
			c.inputBox.AssertExpectations(t)
		})
	}
}

// A failed status write keeps no refusal: the pass fails, the application
// leaves it, and the next pass checks again.
func TestAdmissionFailedStatusWriteKeepsNoRefusal(t *testing.T) {
	c := newAdmissionCase()
	c.onDeployment().Twice()
	c.onCount(2).Twice()
	c.onRefusalWrite().Return(errors.New("database unavailable")).Once()
	c.onRefusalWrite().Return(nil).Once()

	require.False(t, c.reader.runBlockScanners(t.Context(), []appContracts{c.app}, admissionHead))
	require.Empty(t, c.reader.refusals)
	require.Equal(t, model.ApplicationStatus_OK, c.app.application.Status)
	require.True(t, c.reader.runBlockScanners(t.Context(), []appContracts{c.app}, admissionHead))

	require.Equal(t, model.ApplicationStatus_Failed, c.app.application.Status)
	require.Equal(t, 2, c.refusalLines())
	c.assertNotScanned(t)
	c.repo.AssertExpectations(t)
}

// A failed cursor write fails the pass and leaves the application out of it.
func TestAdmissionFailedCursorWriteFailsPass(t *testing.T) {
	c := newAdmissionCase()
	c.onDeployment().Once()
	c.onCount(0).Once()
	c.repo.On("UpdateEventLastCheckBlock", mock.Anything, []int64{1}, model.MonitoredEvent_InputAdded, uint64(119)).
		Return(errors.New("database unavailable")).Once()

	admitted, ok := c.reader.admitApplications(t.Context(), []appContracts{c.app}, admissionHead)

	require.False(t, ok)
	require.Empty(t, admitted)
	require.Zero(t, c.app.application.LastInputCheckBlock)
	c.repo.AssertExpectations(t)
}

// A refusal leaves the reader ready over many passes. A failed check makes it
// unready after the same number of passes as any failed scan.
func TestReadinessSeparatesAdmissionRefusalFromFailedCheck(t *testing.T) {
	for _, test := range []struct {
		name      string
		countErr  error
		wantReady bool
	}{
		{name: "refusal", wantReady: true},
		{name: "failed check", countErr: errors.New("missing trie node")},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newAdmissionCase()
			// The list returns the same row each pass, so it shows each status write.
			c.repo.On("ListApplications", mock.Anything, mock.Anything, mock.Anything, false).
				Return([]*model.Application{c.app.application}, uint64(1), nil)
			c.contract.On("GetDeploymentBlockNumber", blockRange(admissionHead, admissionHead+1)).
				Return(new(big.Int).SetUint64(admissionDeployment), nil)
			c.inputBox.On("GetNumberOfInputs", blockRange(admissionDeployment-1, admissionDeployment), app1Addr).
				Return(big.NewInt(2), test.countErr)
			c.onRefusalWrite().Return(nil)
			client := newMockEthClient()
			client.On("HeaderByNumber", mock.Anything, mock.Anything).
				Return(&types.Header{Number: new(big.Int).SetUint64(admissionHead)}, nil)
			c.reader.client = client
			c.reader.defaultBlock = model.DefaultBlock_Latest
			c.reader.readyMaxStaleness = time.Hour
			c.reader.lastSuccessfulPoll.Store(&time.Time{})
			c.reader.resolver = newApplicationAdapterResolver(c.reader.Logger,
				newMockAdapterFactory().SetupDefaultBehaviorSingleApp(c.contract, c.inputBox))

			for i := 1; i <= maxConsecutiveScanFailures+1; i++ {
				_, err := c.reader.Tick(t.Context())
				require.NoError(t, err)
				require.Equal(t, test.wantReady || i < maxConsecutiveScanFailures, c.reader.Ready(), "tick %d", i)
			}
			wantReads := 1
			if !test.wantReady {
				wantReads = maxConsecutiveScanFailures + 1
			}
			c.inputBox.AssertNumberOfCalls(t, "GetNumberOfInputs", wantReads)
			c.assertNotScanned(t)
		})
	}
}

// A failed check takes only that application out of the pass. The other
// applications are read in the same pass.
func TestAdmissionFailedCheckExcludesOnlyThatApp(t *testing.T) {
	c := newAdmissionCase()
	c.onDeployment().Once()
	c.inputBox.On("GetNumberOfInputs", blockRange(admissionDeployment-1, admissionDeployment), app1Addr).
		Return((*big.Int)(nil), errors.New("missing trie node")).Once()
	started := inputUnitApp(2, inputBoxAddr, 150)

	admitted, ok := c.reader.admitApplications(t.Context(), []appContracts{c.app, started}, admissionHead)

	require.False(t, ok)
	require.Equal(t, []int64{2}, planTargetIDs(admitted))
}

// The check owns its error line. A cancellation at shutdown is quiet; any
// other failure is an ERROR that names the application and the view.
func TestAdmissionErrorReporting(t *testing.T) {
	dbErr := errors.New("database unavailable")
	for _, operation := range []string{"deployment read", "count read", "cursor write"} {
		for _, test := range []struct {
			name   string
			err    error
			cancel bool
			quiet  bool
		}{
			{name: "canceled", err: fmt.Errorf("query: %w", context.Canceled), cancel: true, quiet: true},
			{name: "two cancellations", err: errors.Join(context.Canceled, fmt.Errorf("query: %w", context.Canceled)),
				cancel: true, quiet: true},
			{name: "failure", err: dbErr},
			{name: "failure while canceled", err: dbErr, cancel: true},
			{name: "failure with a cancellation", err: errors.Join(context.Canceled, dbErr), cancel: true},
		} {
			t.Run(operation+"/"+test.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				during := func(mock.Arguments) {
					if test.cancel {
						cancel()
					}
				}
				c := newAdmissionCase()
				deployment := c.onDeployment().Once()
				switch operation {
				case "deployment read":
					deployment.Run(during).Return((*big.Int)(nil), test.err)
				case "count read":
					c.onCount(0).Run(during).Return((*big.Int)(nil), test.err).Once()
				case "cursor write":
					c.onCount(0).Once()
					c.repo.On("UpdateEventLastCheckBlock", mock.Anything, []int64{1}, model.MonitoredEvent_InputAdded, uint64(119)).
						Run(during).Return(test.err).Once()
				}

				admitted, ok := c.reader.admitApplications(ctx, []appContracts{c.app}, admissionHead)

				require.False(t, ok)
				require.Empty(t, admitted)
				logs := c.logs.String()
				if test.quiet {
					require.NotContains(t, logs, "level=ERROR")
				} else {
					require.Equal(t, 1, strings.Count(logs, "level=ERROR"), logs)
					require.Contains(t, logs, "application=refused address=0x2e663fe9ae92275242406a185aa4fc8174339d3e "+
						"inputbox_address=0xba3cf8fb82e43d370117a0b7296f91ed674e94e3 observation_block=200")
				}
				c.repo.AssertExpectations(t)
			})
		}
	}
}

// newPRTAdmissionCase is the application of newAdmissionCase with a Dave
// consensus deployed at block consensusBlock.
func newPRTAdmissionCase(consensusBlock uint64) (*admissionCase, *MockDaveConsensus) {
	c := newAdmissionCase()
	dave := newMockDaveConsensus()
	c.app.application.ConsensusType = model.Consensus_PRT
	c.app.daveConsensus = dave
	dave.On("GetDeploymentBlockNumber", blockRange(admissionHead, admissionHead+1)).
		Return(new(big.Int).SetUint64(consensusBlock), nil)
	return c, dave
}

// A PRT application with inputs before epoch 0 gets no sealed epoch, open
// epoch, output or foreclosure read. The line and the reason name the
// consensus and say that the node does not defend the application.
func TestAdmissionRefusesPRTApplication(t *testing.T) {
	const prtReason = "unsupported application, the InputBox holds inputs before the scan start block: " +
		"InputBox 0xBa3Cf8fB82E43D370117A0b7296f91ED674E94e3 holds 2 inputs of application " +
		"0x2E663fe9aE92275242406A185AA4fC8174339D3E before block 120, the first block of the input scan " +
		"(InputBox deployment block 10, application deployment block 120, consensus deployment block 150). " +
		"The node stores no input or epoch of this application and computes and settles nothing for it. " +
		"The node does not join or defend its tournaments. Disable it with " +
		"`cartesi-rollups-cli app status 0x2E663fe9aE92275242406A185AA4fC8174339D3E disabled`; " +
		"enabling it again gives the same result."
	c, dave := newPRTAdmissionCase(150)
	c.onDeployment().Once()
	c.onCount(2).Once()
	c.repo.On("UpdateApplicationStatus", mock.Anything, int64(1), model.ApplicationStatus_Failed,
		mock.MatchedBy(func(reason *string) bool { return reason != nil && *reason == prtReason })).Return(nil).Once()

	for range 2 {
		require.True(t, c.reader.runBlockScanners(t.Context(), []appContracts{c.app}, admissionHead))
	}

	require.Contains(t, c.logs.String(),
		`level=ERROR msg="Application refused: the InputBox holds inputs before the scan start block; `+
			`the node does not compute, join or defend the tournaments of this application" `+
			`condition=inputs_before_scan_start application=refused address=0x2e663fe9ae92275242406a185aa4fc8174339d3e `+
			`consensus_type=PRT inputbox_address=0xba3cf8fb82e43d370117a0b7296f91ed674e94e3 inputbox_block=10 `+
			`application_deployment_block=120 consensus_address=`+strings.ToLower(consensusAddr.Hex())+` `+
			`consensus_deployment_block=150 epoch_index=0 scan_start_block=120 inputs_before_scan_start=2 `+
			`observation_block=200 action=`)
	require.Equal(t, 1, strings.Count(c.logs.String(), "level=ERROR"))
	dave.AssertNumberOfCalls(t, "GetDeploymentBlockNumber", 1)
	dave.AssertNotCalled(t, "GetCurrentSealedEpoch", mock.Anything)
	dave.AssertNotCalled(t, "RetrieveSealedEpochs", mock.Anything)
	c.repo.AssertNotCalled(t, "GetLastNonOpenEpoch", mock.Anything, mock.Anything)
	c.repo.AssertNotCalled(t, "StoreSealedEpochs", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	c.assertNotScanned(t)
	require.Zero(t, c.app.application.LastEpochCheckBlock)
	c.repo.AssertExpectations(t)
}

// Epoch 0 starts at the earlier of the application and consensus deployment
// blocks. A zero count there admits the application, with inputs in epoch 0 or
// with none, and the admission writes nothing: the sealed epoch scan stores
// epoch 0. An application with a stored epoch needs no check.
func TestAdmissionAdmitsPRTApplication(t *testing.T) {
	for _, test := range []struct {
		name        string
		application uint64
		consensus   uint64
		epochCursor uint64
		// Zero means that the check must not read the count.
		countBlock uint64
	}{
		{name: "empty epoch 0", application: 120, consensus: 120, countBlock: 119},
		{name: "epoch 0 with inputs", application: 60, consensus: 100, countBlock: 59},
		{name: "application after consensus", application: 150, consensus: 100, countBlock: 99},
		{name: "epoch 0 stored", application: 120, consensus: 120, epochCursor: 150},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, dave := newPRTAdmissionCase(test.consensus)
			c.app.application.LastEpochCheckBlock = test.epochCursor
			c.contract.On("GetDeploymentBlockNumber", blockRange(admissionHead, admissionHead+1)).
				Return(new(big.Int).SetUint64(test.application), nil).Maybe()
			if test.countBlock != 0 {
				c.inputBox.On("GetNumberOfInputs", blockRange(test.countBlock, test.countBlock+1), app1Addr).
					Return(big.NewInt(0), nil).Once()
			}

			admitted, ok := c.reader.admitApplications(t.Context(), []appContracts{c.app}, admissionHead)

			require.True(t, ok)
			require.Equal(t, []int64{1}, planTargetIDs(admitted))
			c.repo.AssertNotCalled(t, "UpdateEventLastCheckBlock", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			c.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			c.inputBox.AssertExpectations(t)
			if test.epochCursor != 0 {
				dave.AssertNotCalled(t, "GetDeploymentBlockNumber", mock.Anything)
				c.contract.AssertNotCalled(t, "GetDeploymentBlockNumber", mock.Anything)
				c.inputBox.AssertNotCalled(t, "GetNumberOfInputs", mock.Anything, mock.Anything)
			}
		})
	}
}
