// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	disabledApplicationCase = "disabled"
	removedApplicationCase  = "removed"
)

func preparePRTAction(t *testing.T, kind actionKind) (*deliveryFixture, plannedAction, daveConsensusSnapshot) {
	t.Helper()
	f := newDeliveryFixture(t)
	view := resultTestSnapshot(f.epoch, kind == acceptTournament)
	view.stage.IsFinished = kind != joinTournament
	view.accept.IsClaimStagingPeriodOver = true
	f.snapshot(view)
	f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, mock.Anything).Return((*uint64)(nil), nil).Maybe()
	f.d.observedFacts = f.chainRef(100)
	if kind == joinTournament {
		deliveryJoinAdapter(f, f.epoch, 50)
	}
	call, err := f.d.planAction(t.Context(), f.app, kind, f.block, f.d.observedFacts)
	require.NoError(t, err)
	require.NotNil(t, call)
	return f, *call, view
}

func updatePRTView(f *deliveryFixture, block uint64, view daveConsensusSnapshot) {
	f.backend.advance(block)
	f.block = txsender.BlockRef{Number: block, Hash: f.backend.headers[block].Hash()}
	f.consensus.ExpectedCalls = nil
	f.snapshot(view)
}

func submitPRTAction(t *testing.T, f *deliveryFixture, call plannedAction) txsender.Report[actionID] {
	t.Helper()
	report, err := f.d.sender.PublishNext(t.Context(), singleAction{f.d, call})
	require.NoError(t, err)
	require.True(t, report.Attempted)
	require.NotNil(t, report.Current)
	require.Equal(t, call.Key, report.Current.Action)
	if usesPublicationPolicy(call.Key) {
		f.d.heldAction, f.d.heldPolicy = call.Key, f.d.observedFacts
	}
	f.d.recordLiveProgress(report, &call, nil, nil)
	return report
}

func TestPRTTransientLatestLinkReadIsLocal(t *testing.T) {
	for _, kind := range []actionKind{joinTournament, recoverBond} {
		t.Run(actionName(kind), func(t *testing.T) {
			var f *deliveryFixture
			var call *plannedAction
			latestReads := 0
			readLink := func(ref txsender.BlockRef) error {
				require.Equal(t, f.block, ref)
				latestReads++
				if latestReads == 1 {
					return errors.New("transient latest link read failure")
				}
				return nil
			}
			if kind == joinTournament {
				fixture, plan, _ := preparePRTAction(t, kind)
				f, call = fixture, &plan
				abi, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
				require.NoError(t, err)
				selector := abi.Methods["getApplicationContract"].ID
				f.backend.onCall = func(_ context.Context, msg ethereum.CallMsg, ref txsender.BlockRef) error {
					if msg.To != nil && *msg.To == f.app.IConsensusAddress && bytes.Equal(msg.Data, selector) {
						return readLink(ref)
					}
					return nil
				}
			} else {
				fixture := newRecoveryPortFixture(t)
				plan, err := fixture.plan(t.Context())
				require.NoError(t, err)
				require.NotNil(t, plan)
				f, call = fixture.deliveryFixture, plan
				f.consensus.daveApplication = func(_ context.Context, app common.Address, ref txsender.BlockRef) error {
					require.Equal(t, f.app.IApplicationAddress, app)
					if ref == f.block {
						return readLink(ref)
					}
					return nil
				}
			}
			admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
			key := deploymentIdentity(f.app)
			confirmed := f.d.deployments.capture(key)
			ctx := t.Context()

			eligibility, err := f.d.Recheck(ctx, f.block, call.Key)
			require.NoError(t, err)
			require.Equal(t, txsender.ProtocolWait, eligibility)
			require.Equal(t, 1, latestReads)

			f.consensus.deploymentRead = func(ctx context.Context, ref txsender.BlockRef) (DeploymentEvidence, error) {
				_, gateErr := f.d.deploymentCompletion(ctx, f.app, f.epoch.Index, acceptTournament)
				require.NoError(t, gateErr, "the observer must not close admission for another action after a transient latest read")
				return compatibleDeploymentEvidence(ref), nil
			}
			observed, err := f.d.observeDeployment(ctx, f.app, f.consensus, observerFacts(100))
			require.NoError(t, err)
			require.NotNil(t, observed.Admission)
			require.True(t, f.d.deployments.same(key, confirmed), "the observer must reuse the confirmed policy check")
			_, err = f.d.deploymentCompletion(ctx, f.app, f.epoch.Index, acceptTournament)
			require.NoError(t, err)

			eligibility, err = f.d.Recheck(ctx, f.block, call.Key)
			require.NoError(t, err)
			require.Equal(t, txsender.Useful, eligibility)
			require.Equal(t, 2, latestReads, "even at the same head the retry needs its own latest read")
		})
	}
}

func TestPRTPublicationUsesRealSenderAndDoesNotWriteProtocolFacts(t *testing.T) {
	for _, kind := range []actionKind{joinTournament, stageTournament, acceptTournament} {
		t.Run(actionName(kind), func(t *testing.T) {
			f, call, _ := preparePRTAction(t, kind)
			report := submitPRTAction(t, f, call)
			require.Equal(t, uint64(7), report.Nonce)
			require.Len(t, f.backend.published, 1)
			tx := f.backend.published[0]
			require.Equal(t, call.To, *tx.To())
			require.Equal(t, call.Data, tx.Data())
			require.Equal(t, call.Value, tx.Value())
			require.Equal(t, uint64(intrinsicGasFloor+150_000), tx.Gas())
			for _, block := range f.backend.calls {
				require.Equal(t, f.block, block)
			}
			require.Equal(t, model.EpochStatus_ClaimComputed, f.epoch.Status)
			require.Empty(t, f.repo.windows)
			f.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

func TestPRTCurrentBytesSurviveLostReplyAndRebroadcastWithoutNewDomainWrites(t *testing.T) {
	f, call, _ := preparePRTAction(t, stageTournament)
	lost := errors.New("connection reset after accepted POST")
	f.backend.publishError = lost
	pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block,
		planningPolicy: f.d.observedFacts, candidates: []plannedAction{call}}
	report, err := pass.publishNext(t.Context())
	require.ErrorIs(t, err, lost)
	require.True(t, report.Attempted)
	require.NotNil(t, report.Current)
	f.backend.publishError = nil
	report, err = f.d.sender.PublishNext(t.Context(), f.d)
	require.NoError(t, err)
	require.True(t, report.Attempted)
	require.Len(t, f.backend.raw, 2)
	require.Equal(t, f.backend.raw[0], f.backend.raw[1])
	require.Equal(t, call.Key, report.Current.Action)
	require.Empty(t, f.repo.windows)
}

func TestPRTHeldActionEligibilityUsesCurrentContractState(t *testing.T) {
	for _, kind := range []actionKind{joinTournament, stageTournament, acceptTournament} {
		for _, change := range []string{disabledApplicationCase, "unhealthy", "foreclosed",
			removedApplicationCase, "epoch advanced", "contract foreclosed"} {
			t.Run(actionName(kind)+"/"+change, func(t *testing.T) {
				f, call, view := preparePRTAction(t, kind)
				submitPRTAction(t, f, call)
				switch change {
				case disabledApplicationCase:
					f.app.Enabled = false
				case "unhealthy":
					f.app.Status = model.ApplicationStatus_Diverged
				case "foreclosed":
					f.app.ForecloseBlock = 100
				case removedApplicationCase:
					f.repo.apps = nil
				case "epoch advanced":
					view.sealed.EpochNumber++
					view.stage.EpochNumber++
					view.accept.EpochNumber++
					f.repo.On("GetEpoch", mock.Anything, f.app.IApplicationAddress.Hex(), view.sealed.EpochNumber).
						Return((*model.Epoch)(nil), nil)
					updatePRTView(f, 111, view)
				case "contract foreclosed":
					f.backend.foreclosure = true
				}
				report, err := f.d.sender.PublishNext(t.Context(), f.d)
				require.NoError(t, err)
				if change != "epoch advanced" {
					require.False(t, report.Attempted)
					require.False(t, report.Current.Neutral)
					require.Len(t, f.backend.published, 1)
					return
				}
				require.True(t, report.Attempted)
				require.True(t, report.Current.Neutral)
				require.Len(t, f.backend.published, 2)
				neutral := f.backend.published[1]
				require.Equal(t, f.d.txOptsFactory.From(), *neutral.To())
				require.Empty(t, neutral.Data())
				require.Zero(t, neutral.Value().Sign())
				require.Equal(t, uint64(7), neutral.Nonce())
			})
		}
	}
}

func TestPRTHeldReadFailureNeverAuthorizesCancellation(t *testing.T) {
	const rpcFailure = "RPC failure"
	for _, fault := range []string{rpcFailure, "future foreclosure", "future staging",
		"missing tournament", "missing commitment", "missing machine hash", "missing outputs"} {
		t.Run(fault, func(t *testing.T) {
			f, call, view := preparePRTAction(t, stageTournament)
			submitPRTAction(t, f, call)
			switch fault {
			case rpcFailure:
				f.backend.callError = errors.New("application view unavailable")
			case "future foreclosure":
				f.app.ForecloseBlock = 120
			case "future staging":
				view = resultTestSnapshot(f.epoch, true)
				view.sealed.StagingBlockNumber = 120
				updatePRTView(f, 111, view)
			case "missing tournament":
				f.epoch.TournamentAddress = nil
			case "missing commitment":
				f.epoch.Commitment = nil
			case "missing machine hash":
				f.epoch.MachineHash = nil
			case "missing outputs":
				f.epoch.TxBufferDataBlock = nil
			}
			report, err := f.d.sender.PublishNext(t.Context(), f.d)
			if fault == rpcFailure {
				require.NoError(t, err) // Latest linkage returns typed protocol wait.
			} else {
				require.Error(t, err)
			}
			require.False(t, report.Attempted)
			require.NotNil(t, report.Current)
			require.False(t, report.Current.Neutral)
			require.Equal(t, call.Key, report.Current.Action)
			require.Len(t, f.backend.published, 1)
		})
	}
}

func TestPRTHeldAcceptanceDistinguishesMissingStageFromTimedWait(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(map[bool]string{false: "stage orphaned", true: "staging wait"}[staged], func(t *testing.T) {
			f, call, _ := preparePRTAction(t, acceptTournament)
			submitPRTAction(t, f, call)
			view := resultTestSnapshot(f.epoch, staged)
			if staged {
				view.sealed.StagingBlockNumber = 111
			}
			updatePRTView(f, 111, view)
			report, err := f.d.sender.PublishNext(t.Context(), f.d)
			require.NoError(t, err)
			require.Equal(t, !staged, report.Attempted)
			require.False(t, report.Current.Neutral)
			if !staged {
				require.Equal(t, stageTournament, report.Current.Action.Kind)
			}
			require.Len(t, f.backend.published, map[bool]int{true: 1, false: 2}[staged])
		})
	}
}

func TestPRTFreshAndFixedSelectionUseTheLiveState(t *testing.T) {
	for _, kind := range []actionKind{joinTournament, stageTournament, acceptTournament} {
		t.Run(actionName(kind), func(t *testing.T) {
			f, call, view := preparePRTAction(t, kind)
			f.epoch.Status = model.EpochStatus_ClaimAccepted
			fresh, err := f.d.planAction(t.Context(), f.app, kind, f.block, f.chainRef(100))
			require.NoError(t, err)
			require.NotNil(t, fresh)
			require.Equal(t, call.Key, fresh.Key)
			// Both discovery and fixed selection use the current seal and contract predicates.
			eligibility, err := f.d.Recheck(t.Context(), f.block, call.Key)
			require.NoError(t, err)
			require.Equal(t, txsender.Useful, eligibility)
			// Canonical completion (the consensus advanced) suppresses the same action.
			view.sealed.EpochNumber++
			view.stage.EpochNumber++
			view.accept.EpochNumber++
			updatePRTView(f, 111, view)
			eligibility, err = f.d.Recheck(t.Context(), f.block, call.Key)
			require.NoError(t, err)
			require.Equal(t, txsender.Obsolete, eligibility)
			require.Empty(t, f.backend.published)
		})
	}
}

func TestPRTHeldTerminalProjectionDoesNotVetoFreshWorkAfterReorg(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Latest, model.DefaultBlock_Safe, model.DefaultBlock_Finalized} {
		t.Run(policy.String(), func(t *testing.T) {
			f, call, view := preparePRTAction(t, acceptTournament)
			f.d.defaultBlock = policy
			submitPRTAction(t, f, call)
			f.epoch.Status = model.EpochStatus_ClaimAccepted
			updatePRTView(f, 111, view)
			report, err := f.d.sender.PublishNext(t.Context(), f.d)
			require.NoError(t, err)
			require.True(t, report.Attempted)
			require.Equal(t, call.Key, report.Current.Action)
			f.backend.nonce = 8
			report, err = f.d.sender.PublishNext(t.Context(), f.d)
			require.NoError(t, err)
			require.True(t, report.Attempted)
			require.NotNil(t, report.Current)
			require.Equal(t, uint64(8), report.Nonce)
			require.Equal(t, call.Key, report.Current.Action)
			require.Equal(t, model.EpochStatus_ClaimAccepted, f.epoch.Status)
		})
	}
}

func TestPRTObservationFailureDoesNotStopUsefulCurrentRebroadcast(t *testing.T) {
	f, call, _ := preparePRTAction(t, stageTournament)
	submitPRTAction(t, f, call)
	client := &ethClientMock{}
	client.On("HeaderByNumber", mock.Anything, mock.Anything).Return((*types.Header)(nil), errors.New("selected head delayed"))
	f.d.client = client
	report, err := f.d.sender.PublishNext(t.Context(), f.d)
	require.NoError(t, err)
	require.True(t, report.Attempted)
	require.Equal(t, f.backend.raw[0], f.backend.raw[1])
}

func TestPRTUrgentJoinReplacesOnlyLaterDeadlineCurrent(t *testing.T) {
	for _, allowance := range []uint64{25, 50, 80} {
		t.Run(new(big.Int).SetUint64(allowance).String(), func(t *testing.T) {
			f, call, _ := preparePRTAction(t, joinTournament)
			submitPRTAction(t, f, call)
			other := addDeliveryJoinCandidate(f, 8, allowance)
			report, err := f.d.sender.PublishNext(t.Context(), f.d)
			require.NoError(t, err)
			require.True(t, report.Attempted)
			if allowance < 50 {
				require.Equal(t, other.ID, report.Current.Action.ApplicationID)
			} else {
				require.Equal(t, f.app.ID, report.Current.Action.ApplicationID)
				require.Equal(t, f.backend.raw[0], f.backend.raw[1])
			}
			require.Equal(t, uint64(7), f.backend.published[1].Nonce())
		})
	}
}

func TestPRTNeutralReplacementIsNotSticky(t *testing.T) {
	f, call, _ := preparePRTAction(t, stageTournament)
	submitPRTAction(t, f, call)
	updatePRTView(f, f.block.Number, resultTestSnapshot(f.epoch, true))
	report, err := f.d.sender.PublishNext(t.Context(), f.d)
	require.NoError(t, err)
	require.True(t, report.Current.Neutral)
	f.backend.foreclosure = false
	f.app.Enabled = false
	other := addDeliveryJoinCandidate(f, 8, 25)
	other.Enabled = true
	report, err = f.d.sender.PublishNext(t.Context(), f.d)
	require.NoError(t, err)
	require.True(t, report.Attempted)
	require.False(t, report.Current.Neutral)
	require.Equal(t, other.ID, report.Current.Action.ApplicationID)
	require.Equal(t, uint64(7), f.backend.published[2].Nonce())
}

func TestPRTRecoveryExplicitGasAndUsefulReturnWithRealSender(t *testing.T) {
	for _, useful := range []bool{true, false} {
		t.Run(map[bool]string{true: "payment succeeds", false: "callback returns false"}[useful], func(t *testing.T) {
			f := newRecoveryPortFixture(t)
			f.backend.recoveryFalse = !useful
			call, err := f.plan(t.Context())
			require.NoError(t, err)
			require.NotNil(t, call)
			report, err := f.d.sender.PublishNext(t.Context(), singleAction{f.d, *call})
			if useful {
				require.NoError(t, err)
				require.True(t, report.Attempted)
				require.Equal(t, uint64(recoveryGasLimit), f.backend.published[0].Gas())
			} else {
				require.ErrorIs(t, err, txsender.ErrIneligible)
				require.False(t, report.Attempted)
				require.Empty(t, f.backend.published)
			}
			require.Empty(t, f.repo.windows)
		})
	}
}

func TestPRTUnfundedJoinFallsThroughToAffordableAction(t *testing.T) {
	f, call, _ := preparePRTAction(t, stageTournament)
	other := addDeliveryJoinCandidate(f, 8, 25)
	// The urgent join's bond is unaffordable; an ordinary zero-value stage fits.
	f.backend.balance = big.NewInt(int64((intrinsicGasFloor + 150_000) * 3))
	require.Zero(t, call.Value.Sign())
	err := f.d.tick(t.Context())
	require.ErrorIs(t, err, txsender.ErrLimit)
	require.Len(t, f.backend.published, 1)
	require.Equal(t, f.app.IConsensusAddress, *f.backend.published[0].To())
	require.NotEqual(t, other.IConsensusAddress, *f.backend.published[0].To())
	require.NotEmpty(t, f.d.previousRefusals)
}

func TestPRTIncludedLostRacesDoNotPauseLaterEpochs(t *testing.T) {
	f, call, _ := preparePRTAction(t, stageTournament)
	for range 8 {
		report := submitPRTAction(t, f, call)
		require.False(t, report.Current.Neutral)
		f.backend.nonce++ // Included revert still consumes a nonce; no receipt breaker exists.
	}
	require.Len(t, f.backend.published, 8)
	require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
	require.False(t, f.d.publicationStopped())
}

func TestPRTReorgReconstructsCurrentNonceWithoutOldGenerationInventory(t *testing.T) {
	f, call, view := preparePRTAction(t, stageTournament)
	submitPRTAction(t, f, call)
	f.backend.nonce = 8
	submitPRTAction(t, f, call)
	f.backend.nonce = 7
	f.backend.headers[110].Extra = []byte("replacement branch")
	updatePRTView(f, 111, view)
	report, err := f.d.sender.PublishNext(t.Context(), f.d)
	require.NoError(t, err)
	require.True(t, report.Attempted)
	require.Equal(t, uint64(7), f.backend.published[2].Nonce())
	require.Equal(t, call.Key, report.Current.Action)
	require.Equal(t, uint64(8), f.backend.published[1].Nonce(), "old higher-nonce bytes remain distributed")
}

func TestPRTPublicationWarningsHaveApplicationAndActionContext(t *testing.T) {
	f, call, _ := preparePRTAction(t, stageTournament)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	f.d.warnPublicationRefusal(call, txsender.Report[actionID]{Nonce: 7, Block: f.block}, errors.New("fee cap too low"))
	first := logs.String()
	require.Contains(t, first, f.app.IApplicationAddress.Hex())
	require.Contains(t, first, "stage tournament result")
	require.Contains(t, first, "epoch=")
	f.d.warnPublicationRefusal(call, txsender.Report[actionID]{Nonce: 7, Block: f.block}, errors.New("same refusal"))
	require.Equal(t, first, logs.String())
	f.d.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	f.d.diagnostics.head, f.d.diagnostics.headSince = f.block, time.Now().Add(-2*frozenLiveHeadInterval)
	f.d.recordLiveProgress(txsender.Report[actionID]{Block: f.block, Nonce: 7,
		Current: &txsender.Current[actionID]{Action: call.Key}}, nil, nil, nil)
	require.False(t, f.d.diagnostics.warnedHead.IsZero())
}

func TestPRTMissingEpochEvidenceWaitsRatherThanCancelling(t *testing.T) {
	f, call, _ := preparePRTAction(t, stageTournament)
	f.repo.ExpectedCalls = nil
	f.repo.On("GetEpoch", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.Index).Return((*model.Epoch)(nil), nil)
	eligibility, err := f.d.Recheck(t.Context(), f.block, call.Key)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.True(t, txsender.WaitOnly(err))
	require.Equal(t, txsender.ProtocolWait, eligibility)
	require.False(t, f.d.publicationStopped())
}

func TestJoinWaitsForPolicyHashOnTheActionBranch(t *testing.T) {
	f, _, _ := preparePRTAction(t, joinTournament)
	source := f.chainRef(100)
	head := f.chainRef(110)
	require.NoError(t, f.d.verifyDisputeOrigin(t.Context(), source, head))
	foreign := types.CopyHeader(f.backend.headers[100])
	foreign.Extra = []byte("different provider replica")
	foreignSource := txsender.BlockRef{Number: 100, Hash: foreign.Hash()}
	f.backend.headers[100] = foreign
	_, err := f.d.planAction(t.Context(), f.app, joinTournament, head, foreignSource)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.ErrorContains(t, err, "verify root join policy ancestry")
	require.Empty(t, f.backend.published)
}

func TestJoinRefusesForeignPolicyHashAfterSigning(t *testing.T) {
	f, call, _ := preparePRTAction(t, joinTournament)
	ctx := t.Context()
	opts, err := f.d.txOptsFactory.NewTransactOpts(ctx)
	require.NoError(t, err)
	sign := opts.Signer
	signed := false
	opts.Signer = func(addr common.Address, tx *types.Transaction) (*types.Transaction, error) {
		result, err := sign(addr, tx)
		require.NoError(t, err)
		foreign := types.CopyHeader(f.backend.headers[100])
		foreign.Extra = []byte("foreign policy replica")
		f.backend.headers[100] = foreign
		f.d.observedFacts = f.chainRef(100)
		signed = true
		return result, nil
	}
	f.d.txOptsFactory = ethutil.NewStaticTransactOptsFactory(opts)
	f.d.sender, err = txsender.New[actionID](f.backend, f.d.txOptsFactory, 31337, f.d.deliveryPolicy, f.d.guardPublication, f.d.Logger)
	require.NoError(t, err)
	report, err := f.d.sender.PublishNext(ctx, singleAction{f.d, call})
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.ErrorContains(t, err, "verify root join policy ancestry")
	require.True(t, signed)
	require.False(t, report.Attempted)
	require.Empty(t, f.backend.published)
}

func TestRecheckRetainsFreshPriorityAndSkipsARefusedDefense(t *testing.T) {
	f, first, _ := preparePRTAction(t, stageTournament)
	other := addSecondStageApplication(f)
	ctx := t.Context()
	second, err := f.d.planAction(ctx, other, stageTournament, f.block, f.chainRef(100))
	require.NoError(t, err)
	require.NotNil(t, second)
	urgent := plannedAction{Key: actionID{ApplicationID: 100, Kind: defendDispute}, Deadline: f.block.Number + 2}
	f.d.defensesScannedAt = f.block
	f.d.freshDefenses = []plannedAction{urgent}
	for _, candidate := range []plannedAction{first, *second} {
		report, err := f.d.sender.PublishNext(ctx, singleAction{f.d, candidate})
		require.ErrorIs(t, err, txsender.ErrInconclusive)
		require.False(t, report.Attempted)
	}
	require.Empty(t, f.backend.published)
	pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, candidates: []plannedAction{*second},
		planningPolicy: f.d.observedFacts, refused: map[actionID]struct{}{urgent.Key: {}}}
	report, err := f.d.sender.PublishNext(ctx, pass)
	require.NoError(t, err)
	require.True(t, report.Attempted)
	require.Equal(t, second.Key, report.Current.Action)
}

func TestIncompleteDisputeInventoryWithholdsUntimedPublication(t *testing.T) {
	for _, listFailed := range []bool{false, true} {
		f, stage, _ := preparePRTAction(t, stageTournament)
		cause := errors.New("dispute inventory unavailable")
		if listFailed {
			f.repo.pageError = cause
		} else {
			f.repo.boundaryError = cause
		}
		f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
		report, err := f.d.sender.PublishNext(t.Context(), singleAction{f.d, stage})
		require.ErrorIs(t, err, cause)
		require.False(t, report.Attempted)
		require.Empty(t, f.backend.published)

		pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block}
		current := &txsender.Current[actionID]{Action: stage.Key, Neutral: true}
		_, err = pass.nextForTest(t.Context(), f.block, current)
		require.ErrorIs(t, err, cause, "the same incomplete inventory also withholds neutral cancellation")
	}
}

func TestIncompleteDisputeInventoryAllowsTimedJoin(t *testing.T) {
	f, join, _ := preparePRTAction(t, joinTournament)
	f.repo.boundaryError = errors.New("dispute inventory unavailable")
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
	require.NotZero(t, join.Deadline)
	submitPRTAction(t, f, join)
}

func TestRefusedHeldActionYieldsToIndependentCandidate(t *testing.T) {
	f, held, _ := preparePRTAction(t, stageTournament)
	other := addSecondStageApplication(f)
	candidate, err := f.d.planAction(t.Context(), other, stageTournament, f.block, f.chainRef(100))
	require.NoError(t, err)
	require.NotNil(t, candidate)
	pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, candidates: []plannedAction{*candidate},
		refused: map[actionID]struct{}{held.Key: {}}}
	decision, err := pass.nextForTest(t.Context(), f.block, &txsender.Current[actionID]{Action: held.Key})
	require.NoError(t, err)
	require.Equal(t, txsender.Publish(candidate.Key, candidate.Request), decision)
}

// The first publication fixes the pending bytes in the real sender. The
// fixture then exercises the domain planner after its evidence becomes unusable.
type previouslyEligibleDispute struct{ singleAction }

func (previouslyEligibleDispute) Recheck(context.Context, txsender.BlockRef, actionID) (txsender.Eligibility, error) {
	return txsender.Useful, nil
}

func TestPendingDisputeRetainsPriorityUntilItsDeadline(t *testing.T) {
	const pathReadFailure = "path read failure"
	for _, state := range []string{"inconclusive", pathReadFailure, disabledApplicationCase, "stopped locally"} {
		t.Run(state, func(t *testing.T) {
			f, stage, view := preparePRTAction(t, stageTournament)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			other := addSecondStageApplication(f)
			cause := txsender.ErrInconclusive
			if state == pathReadFailure {
				cause = errors.New("dispute path read failed")
			}
			f.factory.On("CreateDaveConsensusAdapter", other.IConsensusAddress).Unset()
			f.factory.On("CreateDaveConsensusAdapter", other.IConsensusAddress).Return(nil, cause)
			held := stage
			held.Key.Application, held.Key.ApplicationID = other.IApplicationAddress, other.ID
			held.Key.Kind, held.Key.Move = defendDispute, proveDisputeLeaf
			held.Deadline = f.block.Number + 4
			report, err := f.d.sender.PublishNext(t.Context(), previouslyEligibleDispute{singleAction{f.d, held}})
			require.NoError(t, err)
			require.True(t, report.Attempted)
			f.d.recordLiveProgress(report, &held, nil, err)
			f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
			switch state {
			case disabledApplicationCase:
				other.Enabled = false
			case "stopped locally":
				other.Status = model.ApplicationStatus_Corrupted
			}

			publish := func(block txsender.BlockRef, candidates ...plannedAction) txsender.Report[actionID] {
				f.d.defensesScannedAt = block
				pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: block, candidates: candidates,
					planningPolicy: f.d.observedFacts}
				report, err := f.d.sender.PublishNext(t.Context(), pass)
				if (state == "inconclusive" || state == pathReadFailure) && (block.Number < held.Deadline || len(candidates) == 0) {
					require.ErrorIs(t, err, cause)
				} else {
					require.NoError(t, err)
				}
				f.d.recordLiveProgress(report, pass.selected, pass.held, err)
				return report
			}
			report = publish(f.block, stage)
			require.False(t, report.Attempted, "a stage cannot replace a posted defense before its deadline")
			require.Equal(t, held.Key, report.Current.Action)

			updatePRTView(f, held.Deadline, view)
			report = publish(f.block)
			require.False(t, report.Attempted, "there is no eligible replacement in this pass")
			require.Equal(t, held.Key, report.Current.Action)

			updatePRTView(f, held.Deadline+1, view)
			report = publish(f.block, stage)
			require.Equal(t, 1, strings.Count(logs.String(), "condition=prt_pending_priority_released reason=deadline_passed"))
			require.True(t, report.Attempted, "after expiry the pending defense no longer protects the nonce")
			require.Equal(t, stage.Key, report.Current.Action)
		})
	}
}

// A provider can repeat request bytes in its error text, and a STEP request
// holds the leaf witness. While a STEP is the pending action, tick returns and
// logs a failed publication pass with a fixed text. The error keeps its causes,
// so the callers still classify it. Here the account read of the pass fails,
// so the pass selects no action. A pending stage keeps the full text.
func TestPendingStepHidesPublicationErrorText(t *testing.T) {
	const echoed = "deadbeefcafebabe"
	for _, step := range []bool{true, false} {
		name := "pending stage"
		if step {
			name = "pending STEP"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, pending, _ := preparePRTAction(t, stageTournament)
			if step {
				// Only the key makes the action a STEP for tick. The backend fake
				// simulates a stage, so the request keeps the stage calldata.
				pending.Key.Kind, pending.Key.Move = defendDispute, proveDisputeLeaf
			}
			report, err := f.d.sender.PublishNext(t.Context(), previouslyEligibleDispute{singleAction{f.d, pending}})
			require.NoError(t, err)
			require.Equal(t, pending.Key, report.Current.Action)

			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			reply := errors.New("provider reply repeats calldata 0x" + echoed)
			f.backend.headerError = reply
			err = f.d.tick(t.Context())
			require.ErrorIs(t, err, reply)
			require.ErrorIs(t, err, txsender.ErrInconclusive)
			require.Contains(t, logs.String(), "level=WARN")
			if !step {
				require.ErrorContains(t, err, echoed)
				require.Contains(t, logs.String(), echoed)
				return
			}
			require.ErrorContains(t, err, "PRT STEP publication failed")
			require.NotContains(t, err.Error(), echoed)
			require.Contains(t, logs.String(), `condition=prt_dispute_publication_refused`)
			require.Contains(t, logs.String(), `error="PRT STEP publication failed"`)
			require.NotContains(t, logs.String(), echoed)
		})
	}
}

func TestRefusedDefenseStaysUnavailableDuringFallbackSignature(t *testing.T) {
	f, join, _ := preparePRTAction(t, joinTournament)
	earlier := plannedAction{Key: actionID{ApplicationID: 100, Kind: defendDispute}, Deadline: f.block.Number + 2}
	require.Greater(t, join.Deadline, earlier.Deadline)
	f.d.defensesScannedAt = f.block
	f.d.freshDefenses = []plannedAction{earlier}
	pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, candidates: []plannedAction{join},
		planningPolicy: f.d.observedFacts, refused: map[actionID]struct{}{earlier.Key: {}}}
	report, err := f.d.sender.PublishNext(t.Context(), pass)
	require.NoError(t, err)
	require.True(t, report.Attempted)
	require.Equal(t, join.Key, report.Current.Action)
}

// A timed defense that the sender refuses at each pass comes first at each pass.
// A pass plans untimed work only when the defense was refused in the previous
// pass; that work can then use the signer after this pass refuses the defense again.
func TestRefusedDefenseAdmitsUntimedWorkFromTheNextPass(t *testing.T) {
	f, stage, _ := preparePRTAction(t, stageTournament)
	defense := plannedAction{Key: actionID{ApplicationID: 100, Kind: defendDispute}, Deadline: f.block.Number + 2}
	f.d.defensesScannedAt, f.d.freshDefenses = f.block, []plannedAction{defense}
	for _, previous := range []bool{false, true} {
		f.d.previousRefusals = nil
		if previous {
			f.d.previousRefusals = map[actionID]struct{}{defense.Key: {}}
		}
		// This pass has already refused the defense.
		pass := &deliveryPass{delivery: f.d, refused: map[actionID]struct{}{defense.Key: {}}}
		pass.capturePolicy(t.Context())
		report, err := f.d.sender.PublishNext(t.Context(), pass)
		require.NoError(t, err)
		if !previous {
			require.False(t, report.Attempted, "the first refusal pass did not plan untimed work")
			require.Empty(t, f.backend.published)
			continue
		}
		require.True(t, report.Attempted, "the pass after a refusal plans untimed work")
		require.Equal(t, stage.Key, report.Current.Action)
	}
}

func TestIncompleteRootEvidenceReportsLastVerifiedChildClock(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	app := f.app
	scope := actionID{ApplicationID: app.ID, Application: app.IApplicationAddress, Epoch: f.epoch.Index,
		Kind: defendDispute, Target: common.HexToAddress("0x61")}
	child := scope
	child.Target, child.Match = common.HexToAddress("0x62"), common.HexToHash("0x63")
	f.d.disputeClocks = map[actionID]disputeClock{child: {asOf: f.chainRef(100), deadline: 123, running: true}}
	err := &disputeEvidenceError{scope: scope, cause: txsender.ErrInconclusive, includesChildren: true}
	f.d.reportDisputeEvidence(scope, f.block, err)
	f.d.reportDisputeEvidence(scope, f.block, err)
	logged := logs.String()
	require.Equal(t, 1, strings.Count(logged, "condition=prt_tournament_evidence_incomplete"))
	require.Contains(t, logged, "level=WARN")
	require.Contains(t, logged, "deadline_block=123")
	require.Contains(t, logged, "as_of_block=100")
	require.Contains(t, logged, child.Target.Hex())
}

func TestConsumedParentReleasesReplayDespiteUnavailableSibling(t *testing.T) {
	f := newDeliveryFixture(t)
	parentID := common.HexToHash("0x61")
	rootAddress := common.HexToAddress("0x62")
	canceled := false
	f.d.disputeWorker = &disputeWorker{active: &activeDisputeWork{
		request: disputeWorkRequest{key: disputeWorkKey{application: f.app.ID, epoch: f.epoch.Index, parentMatch: parentID}},
		cancel:  func() { canceled = true },
	}}
	path := disputePath{app: f.app, epoch: f.epoch, head: f.block}
	sibling := &model.Match{IDHash: common.HexToHash("0x63"),
		Snapshot: model.MatchSnapshot{AsOfBlock: f.block.Number, Phase: model.MatchPhaseSealed}}
	root := recentTournament{batch: &repository.TournamentEventBatch{Tournament: &model.Tournament{Address: rootAddress},
		Matches: []*model.Match{
			{IDHash: parentID, Snapshot: model.MatchSnapshot{AsOfBlock: f.block.Number, Phase: model.MatchPhaseUninitialized}},
			sibling,
		},
	}}
	failure := errors.New("could not read other children")
	filter := repository.TournamentFilter{EpochIndex: &f.epoch.Index, ParentTournamentAddress: &rootAddress}
	f.repo.On("ListTournaments", mock.Anything, f.app.IApplicationAddress.Hex(), filter, repository.Pagination{}, false).
		Return([]*model.Tournament(nil), uint64(0), failure)
	_, err := f.d.planDisputeChildren(t.Context(), path, root, disputeOpening{}, common.Hash{}, nil)
	require.ErrorIs(t, err, failure)
	require.True(t, canceled, "the complete root proves that this preparation has no live parent")
}
