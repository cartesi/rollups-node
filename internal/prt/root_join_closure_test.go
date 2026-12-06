// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	closureTestStart = uint64(100)
	closureTestEnd   = uint64(102)
	closureCondition = "prt_root_join_window_closed"
)

type rootJoinClosureFixture struct {
	t          *testing.T
	service    *Service
	app        *model.Application
	epoch      *model.Epoch
	sealed     CurrentSealedEpoch
	deployment deploymentSnapshot
	repo       *prtRepositoryMock
	client     *ethClientMock
	factory    *adapterFactoryMock
	consensus  *daveConsensusAdapterMock
	root       *tournamentAdapterMock
	headers    map[uint64]*types.Header
	logs       bytes.Buffer
}

func newRootJoinClosureFixture(t *testing.T) *rootJoinClosureFixture {
	t.Helper()
	service, repo := newPRTServiceMock()
	f := &rootJoinClosureFixture{
		t: t, service: service, repo: repo, app: prtRevertTestApp(),
		epoch: resultTestEpoch(model.EpochStatus_ClaimComputed), deployment: deploymentSnapshot{State: deploymentCompatible},
		client: &ethClientMock{}, factory: &adapterFactoryMock{}, consensus: &daveConsensusAdapterMock{},
		root: &tournamentAdapterMock{}, headers: make(map[uint64]*types.Header),
	}
	f.epoch.LastBlock = closureTestStart
	f.deployment.Evidence = compatibleDeploymentEvidence(txsender.BlockRef{})
	f.sealed = CurrentSealedEpoch{
		EpochNumber: f.epoch.Index, Tournament: *f.epoch.TournamentAddress,
		InputIndexLowerBound: f.epoch.InputIndexLowerBound, InputIndexUpperBound: f.epoch.InputIndexUpperBound,
	}
	f.app.LastForecloseCheckBlock = closureTestStart
	var parent common.Hash
	for height := closureTestStart; height <= closureTestEnd+2; height++ {
		header := &types.Header{Number: new(big.Int).SetUint64(height), ParentHash: parent}
		f.headers[height] = header
		parent = header.Hash()
	}
	service.client, service.adapterFactory = f.client, f.factory
	service.defaultBlock, service.submissionEnabled = model.DefaultBlock_Finalized, true
	service.Logger = slog.New(slog.NewJSONHandler(&f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.client.On("HeaderByNumber", mock.Anything, mock.Anything).
		Return(func(_ context.Context, number *big.Int) *types.Header { return f.headers[number.Uint64()] }, nil).Maybe()
	f.factory.On("CreateTournamentAdapter", *f.epoch.TournamentAddress).Return(f.root, nil).Maybe()
	t.Cleanup(func() {
		f.repo.AssertExpectations(t)
		f.root.AssertExpectations(t)
		f.consensus.AssertExpectations(t)
		f.client.AssertExpectations(t)
	})
	return f
}

func (f *rootJoinClosureFixture) facts(height uint64) txsender.BlockRef {
	return txsender.BlockRef{Number: height, Hash: f.headers[height].Hash()}
}

func (f *rootJoinClosureFixture) expectDescriptor(height uint64) {
	f.root.On("Descriptor", protectionOpts(f.facts(height))).Return(TournamentDescriptor{
		InitialHash: f.app.TemplateHash, BaseCycle: new(big.Int), Kind: model.TournamentKindNonLeaf,
		Height: repotest.CanonicalPRTRootHeight, Log2Stride: repotest.CanonicalPRTRootLog2Step,
		StartInstant: closureTestStart, Allowance: closureTestEnd - closureTestStart,
	}, nil).Once()
}

func (f *rootJoinClosureFixture) expectClosedRead(height uint64, standing CommitmentStanding) {
	f.expectDescriptor(height)
	f.repo.On("GetEpochCompletionState", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.Index).
		Return(&repository.EpochCompletionState{Application: f.app, Epoch: f.epoch}, nil).Once()
	f.root.On("CommitmentStanding", protectionOpts(f.facts(height)), [32]byte(*f.epoch.Commitment)).
		Return(standing, nil).Once()
}

func (f *rootJoinClosureFixture) observe(height uint64, clocks ...prtprotection.Clock) {
	f.service.reportRootJoinClosures(f.t.Context(), f.app, []*model.Epoch{f.epoch}, clocks, f.consensus,
		f.facts(height), &f.sealed, f.deployment)
}

func (f *rootJoinClosureFixture) closureErrors() []map[string]any {
	f.t.Helper()
	return prtIORRecords(f.t, &f.logs, closureCondition)
}

func TestRootJoinClosureReportsAtCloseWithoutReaderCoverage(t *testing.T) {
	f := newRootJoinClosureFixture(t)
	f.service.stopPublication(errors.New("publisher stopped independently of the observer"))
	f.expectDescriptor(closureTestEnd - 1)
	f.observe(closureTestEnd - 1)
	require.Empty(t, f.closureErrors())
	f.root.AssertNotCalled(t, "CommitmentStanding", mock.Anything, mock.Anything)

	f.expectClosedRead(closureTestEnd, CommitmentStanding{})
	f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, f.facts(closureTestEnd)).
		Return(false, nil).Once()
	// A running commitment clock is not the root's join deadline.
	f.observe(closureTestEnd, prtprotection.Clock{
		EpochIndex: f.epoch.Index, Root: *f.epoch.TournamentAddress, Commitment: f.epoch.Commitment, ClosingBlock: new(closureTestEnd + 1),
	})
	records := f.closureErrors()
	require.Len(t, records, 1)
	require.Subset(t, records[0], map[string]any{
		slog.LevelKey: slog.LevelError.String(), "application": f.app.Name, "epoch_index": float64(f.epoch.Index),
		"root_tournament": f.epoch.TournamentAddress.Hex(), rootJoinCommitmentField: f.epoch.Commitment.Hex(),
		"join_close_block": float64(closureTestEnd), "observation_block": float64(closureTestEnd),
		"observation_hash": f.facts(closureTestEnd).Hash.Hex(), "observation_policy": "FINALIZED",
	})
	require.Equal(t, model.EpochStatus_ClaimComputed, f.epoch.Status, "the epoch is still an eligible target")
	f.observe(closureTestEnd + 1)
	require.Len(t, f.closureErrors(), 1)
	f.root.AssertNumberOfCalls(t, "CommitmentStanding", 1)
	f.client.AssertNotCalled(t, "TransactionReceipt", mock.Anything, mock.Anything)
	require.Equal(t, [2]disputeBranch{}, f.service.disputeBranches, "observer ancestry must not touch the publisher cache")
}

func TestRootJoinClosureConfirmsExactJoinAfterBondRecovery(t *testing.T) {
	f := newRootJoinClosureFixture(t)
	f.expectClosedRead(closureTestEnd, CommitmentStanding{Joined: true, FinalState: *f.epoch.MachineHash})
	f.observe(closureTestEnd)
	require.Empty(t, f.closureErrors())
	require.Contains(t, f.logs.String(), "PRT root join window covered by exact commitment")
	f.observe(closureTestEnd + 1)
	require.Equal(t, 1, strings.Count(f.logs.String(), "PRT root join window covered by exact commitment"))
	f.consensus.AssertNotCalled(t, "IsApplicationForeclosed", mock.Anything, mock.Anything, mock.Anything)
}

func TestRootJoinClosureOrdersForeclosureByAuthenticatedEvent(t *testing.T) {
	for _, test := range []struct {
		name          string
		foreclose     uint64
		foreclosed    bool
		missingEvent  bool
		differentFork bool
		report        bool
	}{
		{name: "before the close", foreclose: closureTestEnd - 1, foreclosed: true},
		{name: "at the exclusive close", foreclose: closureTestEnd, foreclosed: true, report: true},
		{name: "after the close", foreclose: closureTestEnd + 1, foreclosed: true, report: true},
		{name: "no locator", foreclosed: true},
		{name: "locator ahead of the policy block", foreclose: closureTestEnd + 3, foreclosed: true},
		{name: "locator ahead while still open", foreclose: closureTestEnd + 3, report: true},
		{name: "receipt without the event", foreclose: closureTestEnd, foreclosed: true, missingEvent: true},
		{name: "receipt on another branch", foreclose: closureTestEnd, foreclosed: true, differentFork: true},
		{name: "negative predicate contradicts canonical event", foreclose: closureTestEnd},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRootJoinClosureFixture(t)
			const height = closureTestEnd + 2
			f.expectClosedRead(height, CommitmentStanding{})
			f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, f.facts(height)).
				Return(test.foreclosed, nil).Once()
			if test.foreclose != 0 {
				f.app.ForecloseBlock, f.app.ForecloseTransaction = test.foreclose, new(common.HexToHash("0x2000"))
				if test.foreclosed && test.foreclose <= height {
					f.expectForeclosureReceipt(test.missingEvent, test.differentFork)
				}
			}
			f.observe(height)
			if test.report {
				require.Len(t, f.closureErrors(), 1)
			} else {
				require.Empty(t, f.closureErrors())
			}
		})
	}
}

func (f *rootJoinClosureFixture) expectForeclosureReceipt(missingEvent, differentFork bool) {
	f.t.Helper()
	height, tx := f.app.ForecloseBlock, *f.app.ForecloseTransaction
	block := f.facts(height).Hash
	if differentFork {
		block = common.HexToHash("0x3000")
	}
	receipt := &types.Receipt{TxHash: tx, BlockHash: block, BlockNumber: new(big.Int).SetUint64(height),
		Status: types.ReceiptStatusSuccessful}
	if !missingEvent {
		abi, err := iapplication.IApplicationMetaData.GetAbi()
		require.NoError(f.t, err)
		receipt.Logs = []*types.Log{{Address: f.app.IApplicationAddress, BlockHash: block, BlockNumber: height, TxHash: tx,
			Topics: []common.Hash{abi.Events["Foreclosure"].ID}}}
	}
	f.client.On("TransactionReceipt", mock.Anything, tx).Return(receipt, nil).Once()
}

func TestRootJoinClosureRetriesInconclusiveReadWithTheSameTarget(t *testing.T) {
	f := newRootJoinClosureFixture(t)
	f.expectClosedRead(closureTestEnd, CommitmentStanding{})
	f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, f.facts(closureTestEnd)).
		Return(true, nil).Once()
	f.observe(closureTestEnd)
	require.Empty(t, f.closureErrors(), "a positive predicate does not locate the event relative to the join window")

	f.app.ForecloseBlock, f.app.ForecloseTransaction = closureTestEnd, new(common.HexToHash("0x2000"))
	f.expectClosedRead(closureTestEnd+1, CommitmentStanding{})
	f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, f.facts(closureTestEnd+1)).
		Return(true, nil).Once()
	f.expectForeclosureReceipt(false, false)
	f.observe(closureTestEnd + 1)
	require.Len(t, f.closureErrors(), 1)
}

func TestRootJoinClosureWarnsWhenTheCheckFails(t *testing.T) {
	const height = closureTestEnd + 2
	const unknown = "prt_root_join_window_unknown"
	t.Run("foreclosure evidence conflict", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newRootJoinClosureFixture(t)
			f.app.ForecloseBlock, f.app.ForecloseTransaction = closureTestEnd, new(common.HexToHash("0x2000"))
			check := func() {
				f.expectClosedRead(height, CommitmentStanding{})
				f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, f.facts(height)).
					Return(true, nil).Once()
				f.expectForeclosureReceipt(true, false)
				f.observe(height)
			}
			check()
			records := prtIORRecords(t, &f.logs, unknown)
			require.Len(t, records, 1)
			require.Subset(t, records[0], map[string]any{
				slog.LevelKey: slog.LevelWarn.String(), "application": f.app.Name, "epoch_index": float64(f.epoch.Index),
				"root_tournament": f.epoch.TournamentAddress.Hex(), rootJoinCommitmentField: f.epoch.Commitment.Hex(),
				"observation_block": float64(height),
			})
			require.Contains(t, records[0]["error"], "foreclosure proof conflicts with the policy view")
			check()
			require.Len(t, prtIORRecords(t, &f.logs, unknown), 1, "the next failure is within the warning interval")
			time.Sleep(publicationWarningInterval)
			check()
			require.Len(t, prtIORRecords(t, &f.logs, unknown), 2, "the warning is due again after the interval")
			require.Empty(t, f.closureErrors())
		})
	})
	t.Run("foreclosure not recorded yet", func(t *testing.T) {
		f := newRootJoinClosureFixture(t)
		f.expectClosedRead(height, CommitmentStanding{})
		f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, f.facts(height)).
			Return(true, nil).Once()
		f.observe(height)
		require.Empty(t, prtIORRecords(t, &f.logs, unknown))
		require.Empty(t, f.closureErrors())
	})
	t.Run("shutdown", func(t *testing.T) {
		f := newRootJoinClosureFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		f.root.On("Descriptor", protectionOpts(f.facts(height))).Return(TournamentDescriptor{}, context.Canceled).Once()
		f.service.reportRootJoinClosures(ctx, f.app, []*model.Epoch{f.epoch}, nil, f.consensus, f.facts(height), &f.sealed,
			f.deployment)
		require.Empty(t, f.logs.String())
	})
}

func TestRootJoinClosureRejectsPolicyHashChangedAfterEvidence(t *testing.T) {
	f := newRootJoinClosureFixture(t)
	f.expectClosedRead(closureTestEnd, CommitmentStanding{})
	f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, f.facts(closureTestEnd)).
		Return(false, nil).Run(func(mock.Arguments) {
		changed := types.CopyHeader(f.headers[closureTestEnd])
		changed.Extra = []byte("different block at the policy height")
		f.headers[closureTestEnd] = changed
	}).Once()
	f.observe(closureTestEnd)
	require.Empty(t, f.closureErrors())
	require.ErrorIs(t, f.service.publicationFailure(), txsender.ErrFinality)
}

func TestRootJoinClosureReadsAtMostThePolicyHeaderWithoutForeclosureLocator(t *testing.T) {
	for _, test := range []struct {
		name               string
		joined, foreclosed bool
		wantHeaders        int
	}{
		{name: "joined", joined: true, wantHeaders: 1},
		{name: "unjoined root at close", wantHeaders: 1},
		{name: "foreclosed before recorder catches up", foreclosed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRootJoinClosureFixture(t)
			const height = closureTestStart + 51_100
			f.headers[height] = &types.Header{Number: new(big.Int).SetUint64(height)}
			f.expectClosedRead(height, CommitmentStanding{Joined: test.joined, FinalState: *f.epoch.MachineHash})
			if !test.joined {
				f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, f.facts(height)).
					Return(test.foreclosed, nil).Once()
			}
			f.observe(height)
			f.client.AssertNumberOfCalls(t, "HeaderByNumber", test.wantHeaders)
			f.consensus.AssertNotCalled(t, "EpochSealedAt", mock.Anything, mock.Anything, mock.Anything)
			if test.wantHeaders > 0 {
				f.client.AssertCalled(t, "HeaderByNumber", mock.Anything, new(big.Int).SetUint64(height))
			}
		})
	}
}

func TestRootJoinClosureKeepsDeduplicationAcrossDeploymentWait(t *testing.T) {
	f := newRootJoinClosureFixture(t)
	f.expectClosedRead(closureTestEnd, CommitmentStanding{})
	f.consensus.On("IsApplicationForeclosed", mock.Anything, f.app.IApplicationAddress, f.facts(closureTestEnd)).
		Return(false, nil).Once()
	f.observe(closureTestEnd)
	require.Len(t, f.closureErrors(), 1)
	f.deployment.State = deploymentNone
	f.observe(closureTestEnd + 1)
	f.deployment.State = deploymentCompatible
	f.observe(closureTestEnd + 2)
	require.Len(t, f.closureErrors(), 1)
	f.root.AssertNumberOfCalls(t, "CommitmentStanding", 1)
}

func TestRootJoinClosureSkipsExcludedApplicationsAndEpochs(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(*rootJoinClosureFixture)
	}{
		{"reader mode", func(f *rootJoinClosureFixture) { f.service.submissionEnabled = false }},
		{"disabled application", func(f *rootJoinClosureFixture) { f.app.Enabled = false }},
		{"application failed", func(f *rootJoinClosureFixture) { f.app.Status = model.ApplicationStatus_Failed }},
		{"incompatible deployment", func(f *rootJoinClosureFixture) { f.deployment.State = deploymentMismatch }},
		{"local result missing", func(f *rootJoinClosureFixture) { f.epoch.Commitment = nil }},
		{"settled epoch", func(f *rootJoinClosureFixture) { f.epoch.Status = model.EpochStatus_ClaimNoWinner }},
		{"different sealed epoch", func(f *rootJoinClosureFixture) { f.sealed.EpochNumber++ }},
		{"different sealed root", func(f *rootJoinClosureFixture) { f.sealed.Tournament = common.HexToAddress("0xdead") }},
		{"different sealed input bounds", func(f *rootJoinClosureFixture) { f.sealed.InputIndexUpperBound++ }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRootJoinClosureFixture(t)
			test.setup(f)
			f.observe(closureTestEnd)
			require.Empty(t, f.logs.String())
			f.factory.AssertNotCalled(t, "CreateTournamentAdapter", mock.Anything)
		})
	}
}
