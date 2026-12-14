// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"log/slog"
	"math/big"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Example values: the root starts at block 1,000, the response budget is 25 blocks
// and the finality distance is 75 blocks. The expected use is 25 + 75 = 100 blocks.
const (
	lateJoinStart     = uint64(1_000)
	lateJoinBudget    = uint64(25)
	lateJoinAllowance = uint64(2_000)
	lateJoinClose     = lateJoinStart + lateJoinAllowance
)

type lateRootJoinFixture struct {
	t          *testing.T
	service    *Service
	repo       *prtRepositoryMock
	client     *ethClientMock
	factory    *adapterFactoryMock
	root       *tournamentAdapterMock
	consensus  *daveConsensusAdapterMock
	app        *model.Application
	epoch      *model.Epoch
	sealed     CurrentSealedEpoch
	deployment deploymentSnapshot
	latest     uint64
	logs       bytes.Buffer
}

func newLateRootJoinFixture(t *testing.T) *lateRootJoinFixture {
	t.Helper()
	service, repo := newPRTServiceMock()
	f := &lateRootJoinFixture{
		t: t, service: service, repo: repo, client: &ethClientMock{}, factory: &adapterFactoryMock{},
		root: &tournamentAdapterMock{}, consensus: &daveConsensusAdapterMock{}, app: prtRevertTestApp(),
		epoch: resultTestEpoch(model.EpochStatus_ClaimComputed),
		deployment: deploymentSnapshot{State: deploymentCompatible,
			Evidence: DeploymentEvidence{Candidate: deploymentCompatible, TableChecked: true,
				Rows: []DeploymentParameters{{ResponseBudget: lateJoinBudget}}}},
	}
	f.epoch.LastBlock = lateJoinStart
	f.sealed = CurrentSealedEpoch{EpochNumber: f.epoch.Index, Tournament: *f.epoch.TournamentAddress,
		InputIndexLowerBound: f.epoch.InputIndexLowerBound, InputIndexUpperBound: f.epoch.InputIndexUpperBound}
	service.client, service.adapterFactory = f.client, f.factory
	service.defaultBlock, service.submissionEnabled = model.DefaultBlock_Finalized, true
	service.Logger = slog.New(slog.NewJSONHandler(&f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.client.On("HeaderByNumber", mock.Anything, mock.Anything).
		Return(func(_ context.Context, number *big.Int) *types.Header {
			if number == nil {
				return lateJoinHeader(f.latest)
			}
			return lateJoinHeader(number.Uint64())
		}, nil).Maybe()
	f.factory.On("CreateTournamentAdapter", *f.epoch.TournamentAddress).Return(f.root, nil).Maybe()
	t.Cleanup(func() {
		f.repo.AssertExpectations(t)
		f.root.AssertExpectations(t)
		f.client.AssertExpectations(t)
	})
	return f
}

func lateJoinHeader(number uint64) *types.Header {
	return &types.Header{Number: new(big.Int).SetUint64(number)}
}

func lateJoinBlock(number uint64) txsender.BlockRef {
	return txsender.BlockRef{Number: number, Hash: lateJoinHeader(number).Hash()}
}

// observe runs the closure check of the observer for the policy head while the
// root clock has no join of the node.
func (f *lateRootJoinFixture) observe(policy, latest uint64) {
	f.latest = latest
	facts := lateJoinBlock(policy)
	ctx := f.service.withObservationLatest(f.t.Context(), f.app.ID, facts)
	if f.app.Enabled && !f.app.IsForeclosed() && completionStatusAllowed(f.app.Status) {
		f.service.observeRootSeal(ctx, f.app, f.sealed.Tournament, facts)
	}
	clock := prtprotection.Clock{EpochIndex: f.epoch.Index, Root: *f.epoch.TournamentAddress, ClosingBlock: new(lateJoinClose)}
	f.service.reportRootJoinClosures(ctx, f.app, []*model.Epoch{f.epoch}, []prtprotection.Clock{clock},
		f.consensus, facts, &f.sealed, f.deployment)
}

// observePreviousSeal runs the closure check of the observer for a policy head
// before the start of the root: the current seal is the root of the epoch
// before.
func (f *lateRootJoinFixture) observePreviousSeal(policy, latest uint64) {
	f.latest = latest
	f.service.observeRootSeal(f.t.Context(), f.app, common.HexToAddress("0x1ff"), lateJoinBlock(policy))
}

func (f *lateRootJoinFixture) expectCompletionState() {
	f.repo.On("GetEpochCompletionState", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.Index).
		Return(&repository.EpochCompletionState{Application: f.app, Epoch: f.epoch}, nil).Once()
}

func (f *lateRootJoinFixture) expectStandingAtLatest(latest uint64, joined bool) {
	f.root.On("CommitmentStanding", protectionOpts(lateJoinBlock(latest)), [32]byte(*f.epoch.Commitment)).
		Return(CommitmentStanding{Joined: joined, FinalState: *f.epoch.MachineHash}, nil).Once()
}

// check runs a pass that checks the join of the node at the latest head.
func (f *lateRootJoinFixture) check(policy, latest uint64, joined bool) {
	f.expectCompletionState()
	f.expectStandingAtLatest(latest, joined)
	f.observe(policy, latest)
}

// expectJoinedAtLatest declares the reads of one check for a late root join,
// with the commitment of the node joined at latest. A nil repo means that the
// fixture has its own completion state. A nil client means that the
// observation block is the latest head.
func expectJoinedAtLatest(t *testing.T, repo *prtRepositoryMock, factory *adapterFactoryMock, client *ethClientMock,
	app *model.Application, epoch *model.Epoch, latest uint64,
) {
	t.Helper()
	if repo != nil {
		repo.On("GetEpochCompletionState", mock.Anything, app.IApplicationAddress.Hex(), epoch.Index).
			Return(&repository.EpochCompletionState{Application: app, Epoch: epoch}, nil).Once()
	}
	header := lateJoinHeader(latest)
	if client != nil {
		client.On("HeaderByNumber", mock.Anything, (*big.Int)(nil)).Return(header, nil).Once()
	}
	adapter := &tournamentAdapterMock{}
	call := factory.On("CreateTournamentAdapter", *epoch.TournamentAddress).Return(adapter, nil).Once()
	factory.ExpectedCalls = append([]*mock.Call{call}, factory.ExpectedCalls[:len(factory.ExpectedCalls)-1]...)
	adapter.On("CommitmentStanding", protectionOpts(txsender.BlockRef{Number: latest, Hash: header.Hash()}),
		[32]byte(*epoch.Commitment)).Return(CommitmentStanding{Joined: true, FinalState: *epoch.MachineHash}, nil).Once()
	t.Cleanup(func() { adapter.AssertExpectations(t) })
}

func (f *lateRootJoinFixture) warnings() []map[string]any {
	f.t.Helper()
	return prtIORRecords(f.t, &f.logs, lateRootJoinCondition)
}

func TestLateRootJoinWarnsAtTheFirstCheckAfterARestart(t *testing.T) {
	// A node starts at block 1,400 without a join: a new service has no state.
	f := newLateRootJoinFixture(t)
	f.expectCompletionState()
	f.expectStandingAtLatest(1_400, false)
	f.observe(1_325, 1_400)
	records := f.warnings()
	require.Len(t, records, 1)
	require.Subset(t, records[0], map[string]any{
		slog.LevelKey: slog.LevelWarn.String(), stageApplicationField: f.app.Name, stageEpochIndexField: float64(f.epoch.Index),
		stopRootTournamentField: f.epoch.TournamentAddress.Hex(), rootJoinCommitmentField: f.epoch.Commitment.Hex(),
		startBlockField: float64(lateJoinStart), lateJoinLatestBlockField: float64(1_400), observationBlockField: float64(1_325),
		observationPolicyField: model.DefaultBlock_Finalized.String(), "response_budget": float64(lateJoinBudget),
		clockUseField: float64(400), expectedUseField: float64(100), "clock_rest": float64(lateJoinClose - 1_400),
		joinCloseBlockField: float64(lateJoinClose),
	})
}

// The finalized head moves in steps of 32 blocks. It goes from block 996 to
// block 1,028 when the latest head is 1,092, so the first pass that shows the
// seal is 28 blocks after the start, more than the response budget. The node
// can join only after that pass, so it is late 25 blocks after latest 1,092.
func TestLateRootJoinCountsFromTheFirstPassThatShowsTheSeal(t *testing.T) {
	t.Run("join within the response budget", func(t *testing.T) {
		f := newLateRootJoinFixture(t)
		f.observePreviousSeal(996, 1_060)
		f.check(1_028, 1_092, false)
		f.check(1_028, 1_100, true)
		// The check found the join, so the next pass makes no check.
		f.observe(1_028, 1_118)
		require.Empty(t, f.warnings())
	})
	t.Run("no join within the response budget", func(t *testing.T) {
		f := newLateRootJoinFixture(t)
		f.observePreviousSeal(996, 1_060)
		f.check(1_028, 1_092, false)
		f.check(1_028, 1_117, false)
		require.Empty(t, f.warnings(), "the node is not late until 25 blocks after latest 1,092")
		f.check(1_028, 1_118, false)
		records := f.warnings()
		require.Len(t, records, 1)
		// The use of 118 blocks is the use at latest 1,118.
		require.Subset(t, records[0], map[string]any{
			startBlockField: float64(lateJoinStart), observationBlockField: float64(1_028),
			"first_observed_latest_block": float64(1_092), "response_budget": float64(lateJoinBudget),
			clockUseField: float64(118), expectedUseField: float64(92 + lateJoinBudget),
		})
		// The next check of the root comes after the repetition interval.
		f.observe(1_028, 1_119)
		require.Len(t, f.warnings(), 1)
	})
}

// After a restart the service has no first latest head of the seal, so the
// expected use is the finality distance plus the response budget.
func TestLateRootJoinUsesTheFinalityDistanceAfterARestart(t *testing.T) {
	f := newLateRootJoinFixture(t)
	f.check(1_028, 1_092, false)
	records := f.warnings()
	require.Len(t, records, 1)
	require.Subset(t, records[0], map[string]any{clockUseField: float64(92), expectedUseField: float64(64 + lateJoinBudget)})
	require.NotContains(t, records[0], "first_observed_latest_block")
}

// With a finality distance that does not change, the first latest head of the
// seal gives the same result as the finality distance. Only the checks before
// the result differ.
func TestLateRootJoinGivesTheSameResultWithAConstantFinalityDistance(t *testing.T) {
	for _, joined := range []bool{true, false} {
		// A join at block 1,080 shows at latest 1,100.
		passes := func(t *testing.T, sawPreviousSeal bool) []map[string]any {
			f := newLateRootJoinFixture(t)
			if sawPreviousSeal {
				f.observePreviousSeal(999, 1_074)
				f.check(1_000, 1_075, false)
				f.check(1_025, 1_100, joined)
			} else {
				f.observe(1_000, 1_075)
				f.observe(1_025, 1_100)
				f.repo.AssertNotCalled(t, "GetEpochCompletionState", mock.Anything, mock.Anything, mock.Anything)
			}
			require.Empty(t, f.warnings())
			if sawPreviousSeal && joined {
				f.observe(1_026, 1_101)
			} else {
				f.check(1_026, 1_101, joined)
			}
			records := f.warnings()
			for _, record := range records {
				delete(record, slog.TimeKey)
			}
			return records
		}
		t.Run(map[bool]string{true: "join at block 1,080", false: "no join"}[joined], func(t *testing.T) {
			anchored, restarted := passes(t, true), passes(t, false)
			if joined {
				require.Empty(t, anchored)
				require.Empty(t, restarted)
				return
			}
			require.Len(t, anchored, 1)
			require.Equal(t, float64(1_075), anchored[0]["first_observed_latest_block"])
			delete(anchored[0], "first_observed_latest_block")
			require.Equal(t, restarted, anchored)
			require.Subset(t, anchored[0], map[string]any{clockUseField: float64(101), expectedUseField: float64(100)})
		})
	}
}

// A failed latest read keeps the earlier seal, so the next pass reads the
// first latest head of the new seal.
func TestLateRootJoinReadsTheFirstLatestHeadAgainAfterAFailedRead(t *testing.T) {
	f := newLateRootJoinFixture(t)
	f.observePreviousSeal(996, 1_060)
	// A latest head behind the policy head is a failed read.
	f.expectCompletionState()
	f.observe(1_028, 1_000)
	require.Empty(t, f.warnings())
	f.check(1_028, 1_093, false)
	require.Equal(t, new(uint64(1_093)), f.service.rootSeals[f.app.ID].firstLatest)
	require.Empty(t, f.warnings())
	f.check(1_028, 1_119, false)
	require.Len(t, f.warnings(), 1, "the recovered anchor governs the actual delay")
}

// The service keeps the seal only while the application can join. A seal that
// shows first while the application cannot join has no first latest head.
func TestLateRootJoinForgetsTheSealWhileTheApplicationCannotJoin(t *testing.T) {
	f := newLateRootJoinFixture(t)
	f.observePreviousSeal(996, 1_060)
	f.app.Status = model.ApplicationStatus_Failed
	f.observe(1_028, 1_092)
	f.app.Status = model.ApplicationStatus_OK
	f.check(1_028, 1_093, false)
	records := f.warnings()
	require.Len(t, records, 1)
	require.Subset(t, records[0], map[string]any{clockUseField: float64(93), expectedUseField: float64(65 + lateJoinBudget)})
	require.NotContains(t, records[0], "first_observed_latest_block")
}

// An application that is missing from the enabled list of a pass with other
// applications loses its seal, so its first latest head does not survive to a
// later return.
func TestLateRootJoinForgetsTheSealWhenTheApplicationLeavesTheList(t *testing.T) {
	f := newDeliveryFixture(t)
	firstLatest := uint64(1_092)
	f.d.rootSeals = map[int64]rootSeal{f.app.ID: {root: common.HexToAddress("0x777"), firstLatest: &firstLatest}}
	other := *f.app
	other.ID = f.app.ID + 1
	other.Enabled = false
	f.repo.apps = []*model.Application{&other}
	require.NoError(t, f.d.observe(t.Context()))
	require.NotContains(t, f.d.rootSeals, f.app.ID)
}

func TestLateRootJoinStaysSilentWithinTheExpectedUse(t *testing.T) {
	t.Run("policy view within the response budget", func(t *testing.T) {
		// Use 100 at latest 1,100: equal to the expected use, so no reads and no WARN.
		f := newLateRootJoinFixture(t)
		f.observe(1_025, 1_100)
		require.Empty(t, f.warnings())
		f.client.AssertNotCalled(t, "HeaderByNumber", mock.Anything, mock.Anything)
		f.root.AssertNotCalled(t, "CommitmentStanding", mock.Anything, mock.Anything)
	})
	t.Run("join landed after the policy view", func(t *testing.T) {
		// The join landed at block 1,080 (use 80). The policy view at 1,030 does
		// not show it yet, but the latest view at 1,105 does.
		f := newLateRootJoinFixture(t)
		f.expectCompletionState()
		f.expectStandingAtLatest(1_105, true)
		f.observe(1_030, 1_105)
		require.Empty(t, f.warnings())
		// Until the policy view shows the join, the next passes make no check.
		f.observe(1_031, 1_106)
		require.Empty(t, f.warnings())
		f.repo.AssertNumberOfCalls(t, "GetEpochCompletionState", 1)
	})
}

func TestLateRootJoinRepeatsEveryTenMinutesForEachRoot(t *testing.T) {
	const interval = 10 * time.Minute // The repetition interval of the late-join WARN.
	synctest.Test(t, func(t *testing.T) {
		f := newLateRootJoinFixture(t)
		check := func(policy uint64, joined bool) {
			f.expectCompletionState()
			f.expectStandingAtLatest(policy+75, joined)
			f.observe(policy, policy+75)
		}
		check(1_100, false)
		require.Len(t, f.warnings(), 1, "the first check that finds the condition warns")
		f.observe(1_101, 1_176)
		require.Len(t, f.warnings(), 1, "the warning is not due again at once")
		f.repo.AssertNumberOfCalls(t, "GetEpochCompletionState", 1)

		time.Sleep(interval - time.Second)
		f.observe(1_150, 1_225)
		require.Len(t, f.warnings(), 1, "the warning is not due before the interval")
		f.repo.AssertNumberOfCalls(t, "GetEpochCompletionState", 1)
		time.Sleep(time.Second)
		check(1_151, false)
		require.Len(t, f.warnings(), 2, "the warning is due again after the interval")

		// Another application with the same root address has its own timer.
		first := f.app
		f.app = prtRevertTestApp()
		f.app.ID, f.app.Name, f.app.IApplicationAddress = first.ID+1, "other-prt-app", common.HexToAddress("0x2")
		f.epoch.ApplicationID = f.app.ID
		check(1_151, false)
		require.Len(t, f.warnings(), 3, "the warning of one application does not wait for another")
		require.Equal(t, "other-prt-app", f.warnings()[2][stageApplicationField])
		f.app, f.epoch.ApplicationID = first, first.ID

		// A check that finds the join at latest gives no WARN.
		time.Sleep(interval)
		check(1_300, true)
		require.Len(t, f.warnings(), 3)
	})
}

func TestLateRootJoinWarnsBeforeTheLocalResult(t *testing.T) {
	f := newLateRootJoinFixture(t)
	f.epoch.Commitment, f.epoch.MachineHash = nil, nil
	f.expectCompletionState()
	f.observe(1_325, 1_400)
	records := f.warnings()
	require.Len(t, records, 1)
	require.Subset(t, records[0], map[string]any{clockUseField: float64(400), rootJoinCommitmentField: nil})
	f.root.AssertNotCalled(t, "CommitmentStanding", mock.Anything, mock.Anything)
}

func TestLateRootJoinUsesThePolicyHeadUnderLatest(t *testing.T) {
	f := newLateRootJoinFixture(t)
	f.service.defaultBlock = model.DefaultBlock_Latest
	f.expectCompletionState()
	f.expectStandingAtLatest(1_030, false)
	f.observe(1_030, 1_030)
	records := f.warnings()
	require.Len(t, records, 1)
	require.Subset(t, records[0], map[string]any{lateJoinLatestBlockField: float64(1_030), clockUseField: float64(30),
		expectedUseField: float64(lateJoinBudget)})
	f.client.AssertNotCalled(t, "HeaderByNumber", mock.Anything, mock.Anything)
}

func TestLateRootJoinSkipsApplicationsWithoutAJoinObligation(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(*lateRootJoinFixture)
		state bool
	}{
		{name: "without submission", setup: func(f *lateRootJoinFixture) { f.service.submissionEnabled = false }},
		{name: foreclosedApplicationName, setup: func(f *lateRootJoinFixture) { f.app.ForecloseBlock = 1_200 }},
		{name: "epoch after the stop epoch", state: true, setup: func(f *lateRootJoinFixture) {
			f.app.Status = model.ApplicationStatus_GuestException
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newLateRootJoinFixture(t)
			test.setup(f)
			if test.state {
				f.repo.On("GetEpochCompletionState", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.Index).
					Return(&repository.EpochCompletionState{Application: f.app, Epoch: f.epoch, Problem: &model.ApplicationProblem{
						EpochIndex: f.epoch.Index - 1, Kind: model.ApplicationStatus_GuestException, InputIndex: new(uint64(3)),
					}}, nil).Once()
			}
			f.observe(1_325, 1_400)
			require.Empty(t, f.warnings())
			f.root.AssertNotCalled(t, "CommitmentStanding", mock.Anything, mock.Anything)
		})
	}
}

func TestRootJoinClockLogsTheUseOnceWhenTheJoinIsRecorded(t *testing.T) {
	for _, submission := range []bool{true, false} {
		t.Run(map[bool]string{true: "with submission", false: "without submission"}[submission], func(t *testing.T) {
			f := newAcceptanceReceiptFixture(t)
			var logs bytes.Buffer
			f.service.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.service.submissionEnabled = submission
			f.epoch.LastBlock, f.epoch.SubmittedAtBlock = lateJoinStart, nil
			f.epoch.AcceptedAtBlock, f.epoch.AcceptedTransactionHash = nil, nil
			const head = uint64(1_200)
			join := repository.EpochEvent{Block: 1_080, TransactionHash: common.HexToHash("0x1080")}
			expectPRTVerdict(f.repo, f.app, f.epoch, head, repository.EpochClaimResult{}, nil)
			f.repo.On("FindRootJoinByCommitment", mock.Anything, f.app.ID, f.epoch.Index,
				*f.epoch.TournamentAddress, *f.epoch.Commitment, *f.epoch.MachineHash, head).Return(&join, nil).Once()
			f.repo.On("StoreEpochSubmission", mock.Anything, f.app.ID, f.epoch.Index, join,
				fixtureAdmission(f.app)).Return(nil).Once()
			if submission {
				key := deploymentIdentity(f.app)
				deployment := f.service.deployments.capture(key).snapshot
				deployment.Evidence.Rows = append([]DeploymentParameters(nil), deployment.Evidence.Rows...)
				for i := range deployment.Evidence.Rows {
					row := &deployment.Evidence.Rows[i]
					row.MaxAllowance, row.ResponseBudget, row.CommitmentBudget = lateJoinAllowance, lateJoinBudget, 600
				}
				f.service.deployments.publish(key, deployment)
				profile := deployment.Evidence.Rows[RootLevel]
				f.repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.TournamentAddress.Hex()).
					Return(&model.Tournament{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: *f.epoch.TournamentAddress,
						StartInstant: lateJoinStart, Allowance: lateJoinAllowance,
						MaxLevel: profile.Levels, Log2Step: profile.Log2Step, Height: profile.Height}, nil).Once()
			}
			epochs := []*model.Epoch{f.epoch}
			require.NoError(t, f.service.reconcileAcceptedEpochs(t.Context(), f.app, epochs, f.consensus, head, false))

			// The next pass reads the stored locator and records nothing new.
			f.epoch.SubmittedAtBlock = new(join.Block)
			expectPRTVerdict(f.repo, f.app, f.epoch, head+1, repository.EpochClaimResult{}, nil)
			require.NoError(t, f.service.reconcileAcceptedEpochs(t.Context(), f.app, epochs, f.consensus, head+1, false))

			records := prtIORRecords(t, &logs, rootJoinClockCondition)
			if !submission {
				require.Empty(t, records, "a reader sends no root join")
				return
			}
			require.Len(t, records, 1)
			require.NotContains(t, records[0], delayBudgetErrorField)
			require.Subset(t, records[0], map[string]any{
				slog.LevelKey: slog.LevelInfo.String(), stageApplicationField: f.app.Name, stageEpochIndexField: float64(f.epoch.Index),
				stopRootTournamentField: f.epoch.TournamentAddress.Hex(), rootJoinCommitmentField: f.epoch.Commitment.Hex(),
				startBlockField: float64(lateJoinStart), "join_block": float64(1_080), "join_tx": join.TransactionHash.Hex(),
				clockUseField: float64(80), "allowance": float64(lateJoinAllowance),
				commitmentClockRemainingField: float64(1_920),
				joinCloseBlockField:           float64(lateJoinClose),
				delayBudgetField:              float64(1_300), delayBudgetUsedField: float64(80),
				delayBudgetRemainingField: float64(1_220), delayBudgetExcessField: float64(0),
			})
		})
	}
}

func TestRootJoinClockLogsTheUseWhenTheAcceptedEpochRecordsTheJoin(t *testing.T) {
	f := newAcceptanceReceiptFixture(t)
	var logs bytes.Buffer
	f.service.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.service.submissionEnabled = true
	f.epoch.Status, f.epoch.LastBlock, f.epoch.SubmittedAtBlock = model.EpochStatus_ClaimAccepted, lateJoinStart, nil
	const head = uint64(1_200)
	key := deploymentIdentity(f.app)
	deployment := f.service.deployments.capture(key).snapshot
	deployment.Evidence.Head = lateJoinBlock(head)
	deployment.Evidence.Rows = append([]DeploymentParameters(nil), deployment.Evidence.Rows...)
	for i := range deployment.Evidence.Rows {
		row := &deployment.Evidence.Rows[i]
		row.MaxAllowance, row.ResponseBudget, row.CommitmentBudget = lateJoinAllowance, 25, 600
	}
	f.service.deployments.publish(key, deployment)
	root := deployment.Evidence.Rows[RootLevel]
	join := repository.EpochSubmission{Index: f.epoch.Index,
		Event: repository.EpochEvent{Block: 1_080, TransactionHash: common.HexToHash("0x1080")}}
	f.repo.On("ListAcceptedPRTSubmissions", mock.Anything, f.app.ID, head).
		Return([]repository.EpochSubmission{join}, nil).Once()
	f.repo.On("StoreEpochSubmission", mock.Anything, f.app.ID, join.Index, join.Event, fixtureAdmission(f.app)).
		Return(nil).Once()
	f.repo.On("GetEpoch", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.Index).Return(f.epoch, nil).Once()
	f.repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.TournamentAddress.Hex()).
		Return(&model.Tournament{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: *f.epoch.TournamentAddress,
			StartInstant: lateJoinStart, Allowance: lateJoinAllowance,
			MaxLevel: root.Levels, Log2Step: root.Log2Step, Height: root.Height}, nil).Once()
	epochs := []*model.Epoch{f.epoch}
	require.NoError(t, f.service.reconcileAcceptedEpochs(t.Context(), f.app, epochs, f.consensus, head, false))

	// The next pass finds no accepted epoch without a locator and records nothing new.
	f.repo.On("ListAcceptedPRTSubmissions", mock.Anything, f.app.ID, head+1).Return(nil, nil).Once()
	require.NoError(t, f.service.reconcileAcceptedEpochs(t.Context(), f.app, epochs, f.consensus, head+1, false))

	records := prtIORRecords(t, &logs, rootJoinClockCondition)
	require.Len(t, records, 1)
	require.Subset(t, records[0], map[string]any{
		slog.LevelKey: slog.LevelInfo.String(), stageEpochIndexField: float64(f.epoch.Index),
		"join_block": float64(1_080), clockUseField: float64(80), joinCloseBlockField: float64(lateJoinClose),
		commitmentClockRemainingField: float64(1_920), delayBudgetField: float64(1_300),
		delayBudgetUsedField: float64(80), delayBudgetRemainingField: float64(1_220),
		delayBudgetExcessField: float64(0),
	})
}
