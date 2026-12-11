// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const leafProofObligation = "leaf_proof"

func TestPRTActiveDisputeWarningRequiresConclusiveEvidence(t *testing.T) {
	for _, state := range []deploymentState{deploymentMismatch, deploymentCompatible} {
		t.Run(string(state), func(t *testing.T) {
			f := newDeliveryFixture(t)
			var output bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&output, nil))
			f.d.submissionEnabled = true
			f.d.delivery = f.d
			f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
			root := &model.Tournament{Address: common.HexToAddress("0x5150"), MaxLevel: 2,
				Log2Step: 38, Height: 54, Kind: model.TournamentKindNonLeaf}
			root.Snapshot.Standing = model.TournamentStandingMatchesActive

			setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentNone)
			f.d.warnIfDisputeActive(f.app, f.epoch.Index, root)
			require.NotContains(t, output.String(), "prt_match_defense_unavailable")
			require.NotContains(t, output.String(), "the guardian must foreclose")

			setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, state)
			if state == deploymentCompatible {
				f.d.warnIfDisputeActive(f.app, f.epoch.Index, root)
				require.NotContains(t, output.String(), "prt_match_defense_unavailable")
				root.Height--
			}
			f.d.warnIfDisputeActive(f.app, f.epoch.Index, root)
			require.Contains(t, output.String(), "prt_match_defense_unavailable")
			require.Contains(t, output.String(), "sends no dispute moves")
			require.Contains(t, output.String(), "the guardian must foreclose before acceptance")
		})
	}
}

func TestPRTHeldJoinReleasesTimedPriorityOnDeploymentMismatch(t *testing.T) {
	for _, state := range []deploymentState{deploymentNone, deploymentMismatch} {
		t.Run(string(state), func(t *testing.T) {
			ctx := t.Context()
			f, held, _ := preparePRTAction(t, joinTournament)
			sibling := addDeliveryJoinCandidate(f, 8, 60)
			later, err := f.d.planAction(ctx, sibling, joinTournament, f.block, f.chainRef(100))
			require.NoError(t, err)
			require.NotNil(t, later)
			require.Greater(t, later.Deadline, held.Deadline)
			require.Greater(t, held.Deadline, f.block.Number)
			posted := submitPRTAction(t, f, held)
			descriptorReads := 0
			if state == deploymentMismatch {
				created, err := f.d.adapterFactory.CreateTournamentAdapter(*f.epoch.TournamentAddress)
				require.NoError(t, err)
				adapter := created.(*tournamentAdapterMock)
				kept := adapter.ExpectedCalls[:0]
				for _, call := range adapter.ExpectedCalls {
					if call.Method != "Descriptor" {
						kept = append(kept, call)
					}
				}
				adapter.ExpectedCalls = kept
				adapter.On("Descriptor", mock.Anything).
					Run(func(mock.Arguments) { descriptorReads++ }).
					Return(TournamentDescriptor{}, errors.New("root descriptor read failed")).Maybe()
			}

			var output bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&output, nil))
			setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, state)
			_, _, err = f.d.decide(ctx, f.block, held.Key, f.d.heldPolicy)
			if state == deploymentNone {
				require.ErrorIs(t, err, errProtocolWait)
			} else {
				require.ErrorIs(t, err, errDisputeInactive)
			}
			require.NotContains(t, output.String(), "prt_tournament_descriptor_mismatch")

			pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block,
				planningPolicy: f.d.observedFacts, candidates: []plannedAction{*later}}
			report, err := f.d.sender.PublishNext(ctx, pass)
			require.NoError(t, err)
			require.Equal(t, posted.Nonce, report.Nonce)
			require.NotNil(t, report.Current)
			if state == deploymentNone {
				require.False(t, report.Attempted)
				require.Equal(t, held.Key, report.Current.Action)
				require.Len(t, f.backend.published, 1)
			} else {
				require.True(t, report.Attempted)
				require.Equal(t, later.Key, report.Current.Action)
				require.Len(t, f.backend.published, 2)
				require.Equal(t, &later.To, f.backend.published[1].To())
				require.Equal(t, later.Data, f.backend.published[1].Data())
				require.Positive(t, descriptorReads, "try to verify closure before using the conclusive refusal")
			}
			require.NotContains(t, output.String(), "prt_tournament_descriptor_mismatch")
		})
	}
}

func TestHeldJoinPendingVerificationSkipsDescriptorCheck(t *testing.T) {
	ctx := t.Context()
	f, held, _ := preparePRTAction(t, joinTournament)
	submitPRTAction(t, f, held)
	var output bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&output, nil))
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentNone)
	key := deploymentIdentity(f.app)
	snapshot := f.d.deployments.capture(key).snapshot
	snapshot.Evidence.Rows = nil
	f.d.deployments.publish(key, snapshot)

	_, _, err := f.d.decide(ctx, f.block, held.Key, f.d.heldPolicy)
	require.ErrorIs(t, err, errProtocolWait)
	require.NotContains(t, output.String(), "prt_tournament_descriptor_mismatch")
}

// The gate admitted the held join with a newer capture, while the capture of
// planEpochAction still waits for evidence and has no factory rows.
func TestHeldJoinStaleCaptureSkipsDescriptorCheck(t *testing.T) {
	f, _, _ := preparePRTAction(t, joinTournament)
	var output bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&output, nil))
	stale := f.d.deployments.capture(deploymentIdentity(f.app)).snapshot
	stale.State = deploymentNone
	stale.Evidence.Rows = nil
	var read rootJoinRead
	call, err := f.d.joinCall(t.Context(), f.app, f.epoch, f.block, f.chainRef(100), &read, stale, nil)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.Zero(t, call.Key.Kind)
	require.NotContains(t, output.String(), "prt_tournament_descriptor_mismatch")
}

func TestPRTDescriptorWaitDoesNotDelayAnotherApplication(t *testing.T) {
	ctx := t.Context()
	f, affected, _ := readyRootMove(t, 150)
	affected.Tournament.Height--
	sibling := addDeliveryJoinCandidate(f, 8, 60)
	for _, app := range []*model.Application{f.app, sibling} {
		f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, app.IApplicationAddress.Hex()).Return((*uint64)(nil), nil).Maybe()
	}
	f.app.Status = model.ApplicationStatus_Failed // The affected app has moves and cannot start a new join.

	var output bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&output, nil))
	siblingEpoch, err := f.repo.GetEpoch(ctx, sibling.IApplicationAddress.Hex(), f.epoch.Index)
	require.NoError(t, err)
	siblingKey := recentDisputeRootKey{application: sibling.ID, epoch: siblingEpoch.Index,
		root: *siblingEpoch.TournamentAddress, head: f.block}
	f.d.recentDisputeRoots[siblingKey] = recentTournament{batch: &repository.TournamentEventBatch{
		Tournament: &model.Tournament{ApplicationID: sibling.ID, EpochIndex: siblingEpoch.Index,
			Address: *siblingEpoch.TournamentAddress, Kind: model.TournamentKindNonLeaf,
			MaxLevel: 2, Log2Step: 38, Height: 54},
	}}

	report, err := f.d.sender.PublishNext(ctx, f.d)
	require.NoError(t, err)
	require.True(t, report.Attempted)
	require.NotNil(t, report.Current)
	require.Equal(t, sibling.ID, report.Current.Action.ApplicationID)
	require.Equal(t, joinTournament, report.Current.Action.Kind)
	require.Len(t, f.backend.published, 1)
	require.Equal(t, siblingEpoch.TournamentAddress, f.backend.published[0].To())
	require.Contains(t, output.String(), "condition="+descriptorMismatchCondition)
	require.Contains(t, output.String(), "tournament="+affected.Tournament.Address.Hex())
}

func TestPRTDescriptorAlertKeepsLeafTimeoutWindow(t *testing.T) {
	one, two := common.Hash{1}, common.Hash{2}
	match := &model.Match{IDHash: common.Hash{0x34}, CommitmentOne: one, CommitmentTwo: two,
		Snapshot: model.MatchSnapshot{Phase: model.MatchPhaseSealed},
		LeafSeal: &model.LeafMatchSeal{DeadlineOne: 125, DeadlineTwo: 120}}
	batch := &repository.TournamentEventBatch{
		Tournament: &model.Tournament{Level: 1, Kind: model.TournamentKindLeaf},
		Matches:    []*model.Match{match},
	}
	require.Equal(t, []descriptorObligation{
		{Match: match.IDHash, End: 120, Kind: leafProofObligation},
		{Match: match.IDHash, End: 125, Kind: "leaf_timeout"},
	}, descriptorMatchObligations(batch, one, 110, false))
	require.Equal(t, []descriptorObligation{{Match: match.IDHash, End: 125, Kind: "leaf_timeout"}},
		descriptorMatchObligations(batch, one, 120, false), "the local clock still permits a timeout win")
	require.Empty(t, descriptorMatchObligations(batch, one, 124, false), "no block remains in which the claim can land")
	require.Equal(t, []descriptorObligation{{Match: match.IDHash, End: 120, Kind: leafProofObligation}},
		descriptorMatchObligations(batch, two, 110, false), "the shorter clock permits a proof only")
}

func TestPRTDescriptorAlertSealedMatchWithoutSeal(t *testing.T) {
	one, two := common.Hash{1}, common.Hash{2}
	match := &model.Match{IDHash: common.Hash{0x34}, CommitmentOne: one, CommitmentTwo: two,
		Snapshot: model.MatchSnapshot{Phase: model.MatchPhaseSealed}}
	for _, tc := range []struct {
		name          string
		level, levels uint64
		kind          model.TournamentKind
	}{
		{"leaf_child", 1, 2, model.TournamentKindLeaf},
		{"non_leaf_child", 1, 3, model.TournamentKindNonLeaf},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch := &repository.TournamentEventBatch{
				Tournament: &model.Tournament{Level: tc.level, MaxLevel: tc.levels, Kind: tc.kind},
				Matches:    []*model.Match{match},
			}
			open := descriptorMatchObligations(batch, one, 110, false)
			require.Equal(t, []descriptorObligation{{Match: match.IDHash}}, open)
			require.Contains(t, open[0].fields(), false)
		})
	}
}

func TestPRTDescriptorAlertJoinedNonLeafChildKeepsUnknownClock(t *testing.T) {
	f := newChildPlannerFixture()
	stored, _ := f.repeatedOpening(t)
	stored.Attempt = 1
	f.store.saved = &repository.ChildCollection{Opening: stored}
	match := f.bisecting(stored.Root, f.signer)
	match.Snapshot.Phase, match.Snapshot.Bisection = model.MatchPhaseSealed, nil
	f.batch.Tournament.Kind, f.batch.Tournament.MaxLevel = model.TournamentKindNonLeaf, 3

	open := f.d.childDescriptorObligations(t.Context(), f.path, f.parent, f.batch, disputeDecision{}, &f.end, false, 190)
	require.Equal(t, []descriptorObligation{{Match: match.IDHash}}, open)
}

func TestPRTDescriptorAlertRootKeepsUnknownClock(t *testing.T) {
	for _, tc := range []struct {
		name       string
		levels     uint64
		kind       model.TournamentKind
		stale      bool
		child      bool
		listErr    error
		party      bool
		wantClocks int
		wantLists  int
	}{
		{name: "three_levels_child_read_fails", levels: 3, kind: model.TournamentKindNonLeaf,
			stale: true, child: true, party: true, wantClocks: 1, wantLists: 1},
		{name: "three_levels_inventory_error", levels: 3, kind: model.TournamentKindNonLeaf,
			listErr: errors.New("child inventory unavailable"), party: true, wantClocks: 1, wantLists: 1},
		{name: "three_levels_child_missing", levels: 3, kind: model.TournamentKindNonLeaf,
			party: true, wantClocks: 1, wantLists: 1},
		{name: "three_levels_not_a_party", levels: 3, kind: model.TournamentKindNonLeaf, child: true},
		// A Leaf root has no child. Without a stored row there is no child read.
		// With a stored row, readRecentChild stops at the kind guard.
		{name: "leaf_root_without_stored_child", levels: 1, kind: model.TournamentKindLeaf, party: true, wantClocks: 1, wantLists: 1},
		{name: "leaf_root_with_stored_child", levels: 1, kind: model.TournamentKindLeaf,
			child: true, party: true, wantClocks: 1, wantLists: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			local, peer := common.Hash{0x11}, common.Hash{0x22}
			first := local
			if !tc.party {
				first = common.Hash{0x33}
			}
			asOfBlock := f.block.Number
			if tc.stale {
				asOfBlock-- // A stale parent stops readRecentChild at its first guard.
			}
			root := &model.Tournament{Address: *f.epoch.TournamentAddress, Level: 0, MaxLevel: tc.levels, Kind: tc.kind}
			match := &model.Match{IDHash: crypto.Keccak256Hash(first[:], peer[:]), CommitmentOne: first, CommitmentTwo: peer,
				TournamentAddress: root.Address, Snapshot: model.MatchSnapshot{Phase: model.MatchPhaseSealed, AsOfBlock: asOfBlock}}
			var rows []*model.Tournament
			if tc.child {
				rows = append(rows, &model.Tournament{Address: common.HexToAddress("0xc1"), Level: 1, MaxLevel: tc.levels,
					ParentMatchIDHash: &match.IDHash, ParentTournamentAddress: &root.Address})
			}
			f.repo.On("ListTournaments", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return(rows, uint64(len(rows)), tc.listErr).Maybe()
			view := recentTournament{batch: &repository.TournamentEventBatch{Tournament: root, Matches: []*model.Match{match}}}
			path := disputePath{app: f.app, epoch: f.epoch, head: f.block}

			open := f.d.rootDescriptorObligations(t.Context(), path, view, local)
			require.Len(t, open, tc.wantClocks)
			if tc.wantClocks == 1 {
				require.Equal(t, descriptorObligation{Match: match.IDHash}, open[0])
			}
			f.repo.AssertNumberOfCalls(t, "ListTournaments", tc.wantLists)
		})
	}
}

func TestPRTDescriptorAlertRateLimitsEachAction(t *testing.T) {
	f := newDeliveryFixture(t)
	var output bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&output, nil))
	target := *f.epoch.TournamentAddress
	layout, err := f.app.PRTLayout()
	require.NoError(t, err)
	assessment := deploymentSnapshot{Evidence: compatibleDeploymentEvidence(f.block)}

	for range 2 {
		for _, tc := range []struct {
			action     actionKind
			obligation string
		}{
			{sentryClaim, "sentry"},
			{defendDispute, leafProofObligation},
			{joinTournament, "root_join"},
		} {
			f.d.warnDescriptorMismatch(f.app, f.epoch.Index, f.block, target, assessment, layout,
				uint64(RootLevel), 39, 53, model.TournamentKindNonLeaf, tc.action,
				[]descriptorObligation{{End: f.block.Number + 20, Kind: tc.obligation}})
		}
	}
	require.Equal(t, 1, strings.Count(output.String(), "obligation=sentry"))
	require.Equal(t, 1, strings.Count(output.String(), "obligation="+leafProofObligation))
	require.Equal(t, 1, strings.Count(output.String(), "obligation=root_join"))
}

func TestPRTDescriptorAlertIncludesJoinedPendingChild(t *testing.T) {
	f := newChildPlannerFixture()
	pending, _ := f.repeatedOpening(t)
	f.d.childCollections = map[repository.ChildOpeningKey]*childCollectionState{f.key: {pending: &pending}}
	match := f.bisecting(pending.Root, f.signer)
	f.batch.Tournament.Snapshot.AcceptsJoins = true

	open := f.d.childDescriptorObligations(t.Context(), f.path, f.parent, f.batch, disputeDecision{}, &f.end, true, 190)
	require.Equal(t, []descriptorObligation{{Match: match.IDHash, End: 160}}, open)
}

type unavailableDescriptorOpening struct {
	repository.DisputeComputationRepository
}

func (unavailableDescriptorOpening) GetChildOpening(context.Context, repository.ChildOpeningKey) (*repository.ChildOpening, error) {
	return nil, errors.New("cannot read child opening")
}

func TestPRTDescriptorAlertRetainsUnreadableChildObligation(t *testing.T) {
	f := newDeliveryFixture(t)
	f.d.childOpenings = unavailableDescriptorOpening{}
	parent := &model.Match{IDHash: common.Hash{0x34}}
	batch := &repository.TournamentEventBatch{Tournament: &model.Tournament{
		Snapshot: model.TournamentSnapshot{InnerResult: &model.TournamentInnerResult{Disposition: model.InnerTournamentUnsettled}},
	}}
	path := disputePath{app: f.app, epoch: f.epoch, head: f.block}
	open := f.d.childDescriptorObligations(t.Context(), path, parent, batch, disputeDecision{}, new(common.Hash{0x51}), true, 125)
	require.Equal(t, []descriptorObligation{{Match: parent.IDHash}}, open)
	require.Contains(t, open[0].fields(), false)
}
