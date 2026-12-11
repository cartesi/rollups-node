// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

// These tests check decision 1 of 2026-12-04: the stage, the accept and the
// sentry declaration wait while the outputs validator field of the application
// is not the registered DaveConsensus. The other actions do not read the field.

var otherOutputsValidator = common.HexToAddress("0x0715")

// watchOutputsValidator counts the field reads of application. A non-nil
// failure makes each of these reads fail.
func watchOutputsValidator(f *deliveryFixture, application common.Address, failure error) *int {
	selector := crypto.Keccak256([]byte("getOutputsMerkleRootValidator()"))[:4]
	reads := new(int)
	f.backend.onCall = func(_ context.Context, msg ethereum.CallMsg, _ txsender.BlockRef) error {
		if msg.To != nil && *msg.To == application && bytes.Equal(msg.Data, selector) {
			*reads++
			return failure
		}
		return nil
	}
	return reads
}

func requireOutputsValidatorWait(t *testing.T, logs *bytes.Buffer, app *model.Application, kind actionKind,
	read common.Address, failure error,
) {
	t.Helper()
	records := prtIORRecords(t, logs, "prt_outputs_validator_wait")
	require.Len(t, records, 1)
	record := records[0]
	require.Equal(t, "WARN", record["level"])
	require.Equal(t, outputsValidatorWaitMessage, record["msg"])
	require.Equal(t, actionName(kind), record["action"])
	require.Equal(t, strings.ToLower(app.IApplicationAddress.Hex()), record["address"])
	require.Equal(t, strings.ToLower(app.IConsensusAddress.Hex()), record["registered_consensus"])
	require.Equal(t, strings.ToLower(read.Hex()), record["outputs_validator"])
	require.NotNil(t, record["epoch"])
	if failure != nil {
		require.Equal(t, failure.Error(), record["error"])
	} else {
		require.Nil(t, record["error"])
	}
}

// PRTDefenseLifecycle Action_SendNeedsField and Safety_FieldReturnResumes:
// a new stage or accept waits for each value other than the registered
// consensus, and it is planned again as soon as the field is correct.
func TestNewSettlementActionWaitsForRegisteredOutputsValidator(t *testing.T) {
	readFailure := errors.New("outputs validator read failed")
	for _, kind := range []actionKind{stageTournament, acceptTournament} {
		for _, test := range []struct {
			name    string
			read    common.Address
			failure error
		}{
			{"another address", otherOutputsValidator, nil},
			{"zero address", common.Address{}, nil},
			{"failed read", common.Address{}, readFailure},
		} {
			t.Run(actionName(kind)+"/"+test.name, func(t *testing.T) {
				f, want, _ := preparePRTAction(t, kind)
				var logs bytes.Buffer
				f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
				reads := watchOutputsValidator(f, f.app.IApplicationAddress, test.failure)
				if test.failure == nil {
					f.backend.validators = map[common.Address]common.Address{f.app.IApplicationAddress: test.read}
				}
				call, err := f.d.planAction(t.Context(), f.app, kind, f.block, f.chainRef(100))
				require.NoError(t, err, "a new action waits without a planning error")
				require.Nil(t, call)
				require.Equal(t, 1, *reads)
				requireOutputsValidatorWait(t, &logs, f.app, kind, test.read, test.failure)

				f.backend.validators = nil
				watchOutputsValidator(f, f.app.IApplicationAddress, nil)
				call, err = f.d.planAction(t.Context(), f.app, kind, f.block, f.chainRef(100))
				require.NoError(t, err)
				require.NotNil(t, call, "no earlier wait is stored")
				require.Equal(t, want.Key, call.Key)
			})
		}
	}
}

// The rate limit of the field WARN has the key action, epoch and address read, as
// decided on 2026-12-04. Another address or another epoch logs at once. Another
// planning WARN of the same application and action does not hold it back, also
// for epoch 0 and the zero address of a failed read.
func TestOutputsValidatorWaitWarningKey(t *testing.T) {
	secondOther := common.HexToAddress("0x0717")
	waits := []struct {
		name  string
		epoch uint64
		read  common.Address
	}{
		{"another address read", 1, secondOther},
		{"another epoch", 2, otherOutputsValidator},
	}
	for _, second := range waits {
		t.Run(second.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			for _, wait := range []struct {
				epoch uint64
				read  common.Address
			}{{1, otherOutputsValidator}, {1, otherOutputsValidator}, {second.epoch, second.read}} {
				f.backend.validators = map[common.Address]common.Address{f.app.IApplicationAddress: wait.read}
				err := f.d.checkOutputsValidator(t.Context(), f.app, stageTournament, wait.epoch, f.block)
				require.ErrorIs(t, err, errProtocolWait)
			}
			records := prtIORRecords(t, &logs, "prt_outputs_validator_wait")
			require.Len(t, records, 2, "the repeated wait does not log, the new one logs at once")
			require.InDelta(t, second.epoch, records[1]["epoch"], 0)
			require.Equal(t, strings.ToLower(second.read.Hex()), records[1]["outputs_validator"])
		})
	}
	t.Run("another planning warning", func(t *testing.T) {
		f := newDeliveryFixture(t)
		var logs bytes.Buffer
		f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		f.d.warnPlanningPause(f.app, stageTournament, f.block, errors.New("stage planning failed"))
		require.Contains(t, logs.String(), "PRT application action could not be planned")
		readFailure := errors.New("outputs validator read failed")
		watchOutputsValidator(f, f.app.IApplicationAddress, readFailure)
		require.ErrorIs(t, f.d.checkOutputsValidator(t.Context(), f.app, stageTournament, 0, f.block), errProtocolWait)
		requireOutputsValidatorWait(t, &logs, f.app, stageTournament, common.Address{}, readFailure)
	})
}

// settledPRTView is the Dave view after another account made the stage or the
// accept of the fixture epoch.
func settledPRTView(f *deliveryFixture, kind actionKind) daveConsensusSnapshot {
	if kind == stageTournament {
		return resultTestSnapshot(f.epoch, true)
	}
	// The accept seals the next epoch with a new root.
	next := *f.epoch
	next.Index++
	next.TournamentAddress = new(common.HexToAddress("0x0716"))
	settled := resultTestSnapshot(&next, false)
	settled.stage.IsFinished = false
	return settled
}

// PRTDefenseLifecycle Action_ReleaseOnlyObsolete and Safety_ObsoleteFirst: a change of
// the field releases no sent stage or accept, and the node does not publish it again
// while the field differs. The stage of another application, with no deadline, then
// uses its nonce, as for each sent action with no deadline that waits. With the
// registered field, the node publishes the sent action again and the other stage
// waits. With the field still different, the sent action becomes obsolete when
// another account settles the epoch.
func TestSentSettlementActionYieldsNonceWhileOutputsValidatorDiffers(t *testing.T) {
	for _, kind := range []actionKind{stageTournament, acceptTournament} {
		for _, differs := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/field differs %v", actionName(kind), differs), func(t *testing.T) {
				f, sent, _ := preparePRTAction(t, kind)
				submitPRTAction(t, f, sent)
				nonce := f.backend.published[0].Nonce()
				other := addSecondStageApplication(f)
				competing, err := f.d.planAction(t.Context(), other, stageTournament, f.block, f.chainRef(100))
				require.NoError(t, err)
				require.NotNil(t, competing)
				require.Zero(t, competing.Deadline, "the stage of the other application has no deadline")
				if differs {
					f.backend.validators = map[common.Address]common.Address{f.app.IApplicationAddress: otherOutputsValidator}
					_, eligibility, err := f.d.decide(t.Context(), f.block, sent.Key, f.d.observedFacts)
					require.ErrorIs(t, err, errProtocolWait)
					require.Equal(t, txsender.ProtocolWait, eligibility)
				}

				require.NoError(t, f.d.tick(t.Context()))
				require.Len(t, f.backend.published, 2, "no neutral transaction")
				next := f.backend.published[1]
				require.Equal(t, nonce, next.Nonce())
				if !differs {
					require.Equal(t, f.app.IConsensusAddress, *next.To(), "the sent action is published again")
					require.Equal(t, sent.Data, next.Data())
					return
				}
				require.Equal(t, other.IConsensusAddress, *next.To(), "the stage of the other application uses the nonce")
				require.Equal(t, competing.Data, next.Data())

				updatePRTView(f, 111, settledPRTView(f, kind))
				_, eligibility, err := f.d.decide(t.Context(), f.block, sent.Key, f.d.observedFacts)
				require.NoError(t, err)
				require.Equal(t, txsender.Obsolete, eligibility, "another account settled the epoch")
			})
		}
	}
}

// PRTDefenseLifecycle HeldDecision checks the foreclosure before obsolescence,
// and Action_ForeclosureKeepsSent checks that order (its control is
// mut_defense_obsolete_before_foreclosure). A sent stage or accept of an application
// that is foreclosed at the action block waits, also after another account settled
// the epoch: the pass sends no neutral. DaveConsensus reverts a stage or an accept
// after a foreclosure.
func TestSentSettlementActionAtForeclosureWaitsBeforeObsolescence(t *testing.T) {
	for _, kind := range []actionKind{stageTournament, acceptTournament} {
		t.Run(actionName(kind), func(t *testing.T) {
			f, sent, _ := preparePRTAction(t, kind)
			submitPRTAction(t, f, sent)
			updatePRTView(f, 111, settledPRTView(f, kind))
			current := &txsender.Current[actionID]{Action: sent.Key}
			pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block}
			decision, err := pass.nextForTest(t.Context(), f.block, current)
			require.NoError(t, err)
			require.Equal(t, txsender.Cancel[actionID]("current PRT action is no longer useful"), decision)

			f.backend.foreclosure = true
			pass = &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block}
			decision, err = pass.nextForTest(t.Context(), f.block, current)
			require.NoError(t, err)
			require.Equal(t, txsender.Wait[actionID]("current PRT action waits for its protocol window"), decision,
				"the foreclosure comes before obsolescence")
		})
	}
}

// PRTDefenseLifecycle Safety_FieldKeepsDefense and Safety_JoinAtClose: the root join,
// a defense move and a bond recovery do not read the field. A foreclosure stops a
// stage before the field read.
func TestOnlySettlementActionsReadOutputsValidator(t *testing.T) {
	otherField := func(f *deliveryFixture) *int {
		reads := watchOutputsValidator(f, f.app.IApplicationAddress, nil)
		f.backend.validators = map[common.Address]common.Address{f.app.IApplicationAddress: otherOutputsValidator}
		return reads
	}
	f, join, _ := preparePRTAction(t, joinTournament)
	reads := otherField(f)
	call, err := f.d.planAction(t.Context(), f.app, joinTournament, f.block, f.chainRef(100))
	require.NoError(t, err)
	require.NotNil(t, call)
	require.Equal(t, join.Key, call.Key)
	require.Zero(t, *reads)

	defense := newTimeoutDefense(t)
	reads = otherField(defense.deliveryFixture)
	calls, err := defense.d.disputeCalls(t.Context(), defense.app, defense.block, defense.block, nil)
	require.NoError(t, err)
	defense.requireTimeoutClaim(t, calls)
	require.Zero(t, *reads, "a defense move does not read the field")

	recovery := newRecoveryPortFixture(t)
	reads = otherField(recovery.deliveryFixture)
	call, err = recovery.plan(t.Context())
	require.NoError(t, err)
	require.NotNil(t, call)
	require.Equal(t, recoverBond, call.Key.Kind)
	require.Zero(t, *reads, "a bond recovery does not read the field")

	f, _, _ = preparePRTAction(t, stageTournament)
	reads = otherField(f)
	f.backend.foreclosure = true
	call, err = f.d.planAction(t.Context(), f.app, stageTournament, f.block, f.chainRef(100))
	require.ErrorIs(t, err, errProtocolWait)
	require.Nil(t, call)
	require.Zero(t, *reads, "the foreclosure rule comes first")
}

// PRTSentry Safety_VoteNeedsField, Safety_VoteInWindow and Safety_ObsoleteReleasable:
// a declaration waits while the field at the action block differs, a field wait
// releases no held vote, and a window that closes during the wait closes the vote.
// It never goes late.
func TestSentryDeclarationWaitsForRegisteredOutputsValidator(t *testing.T) {
	f, dave := newSentryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	ctx := t.Context()
	ready, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.NotNil(t, ready.call, ready.reason)
	held := ready.call.Key

	// The field differs only at the action block f.block. The policy block still
	// reads the registered consensus, so a read there would plan the vote.
	selector := crypto.Keccak256([]byte("getOutputsMerkleRootValidator()"))[:4]
	f.backend.onCall = func(_ context.Context, msg ethereum.CallMsg, ref txsender.BlockRef) error {
		if msg.To != nil && *msg.To == f.app.IApplicationAddress && bytes.Equal(msg.Data, selector) {
			f.backend.validators = nil
			if ref == f.block {
				f.backend.validators = map[common.Address]common.Address{f.app.IApplicationAddress: otherOutputsValidator}
			}
		}
		return nil
	}
	for _, expected := range []*actionID{nil, &held} {
		plan, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), expected)
		require.NoError(t, err)
		require.Nil(t, plan.call)
		require.Equal(t, sentryOutputsValidator, plan.reason)
		require.Equal(t, txsender.ProtocolWait, plan.eligibility(), "a field change releases no held vote")
	}
	requireOutputsValidatorWait(t, &logs, f.app, sentryClaim, otherOutputsValidator, nil)

	// The staging period ends during the wait. Each pass reads the window again.
	f.backend.onCall = nil
	dave.period = new(big.Int).SetUint64(f.block.Number - dave.view.sealed.StagingBlockNumber)
	dave.view.accept.IsClaimStagingPeriodOver = true
	for _, field := range []map[common.Address]common.Address{{f.app.IApplicationAddress: otherOutputsValidator}, nil} {
		f.backend.validators = field
		plan, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), &held)
		require.NoError(t, err)
		require.True(t, plan.closed)
		require.Equal(t, sentryPeriodElapsed, plan.reason)
	}
}

// A declaration is never an existing obligation. A foreclosure closes a held vote
// also when the deployment gate refuses it and a link read fails.
func TestHeldSentryVoteClosesAtForeclosureBeforeLinkRead(t *testing.T) {
	f, _ := newSentryFixture(t)
	ctx := t.Context()
	ready, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.NotNil(t, ready.call, ready.reason)
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentGeneration)
	f.backend.foreclosure, f.backend.wrongConsensus = true, true
	plan, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), &ready.call.Key)
	require.NoError(t, err)
	require.True(t, plan.closed)
	require.Equal(t, sentryForeclosed, plan.reason)
}

// PRTSentry live_field_stuck.cfg and live_field_stuck_unknown.cfg, and the maintainer
// decision of 2026-12-05 on a failed read: a new stage that waits on the field of its
// application, also after a failed read, is not ordinary work for the optional turn,
// and the vote of another application goes out. This holds for a new plan only: a
// stage, an accept or a vote that the node sent and that waits holds the signer: no
// other application gets the optional turn until that nonce advances. The check after
// signing plans again with a private limiter, so the pass logs one field WARN.
func TestSettlementFieldWaitLeavesTheSentryTurnOpen(t *testing.T) {
	readFailure := errors.New("outputs validator read failed")
	for _, test := range []struct {
		name    string
		read    *common.Address
		failure error
	}{
		{"registered field", nil, nil},
		{"another address", &otherOutputsValidator, nil},
		{"failed read", nil, readFailure},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, _ := newSentryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			sibling, epoch := addSentryInventorySibling(t, f)
			f.d.adapterFactory.(sentryFixtureFactory).dave[sibling.IConsensusAddress].view = resultTestSnapshot(epoch, false)
			stage, err := f.d.planAction(t.Context(), sibling, stageTournament, f.block, f.chainRef(100))
			require.NoError(t, err)
			require.NotNil(t, stage, "the sibling has a stage")
			watchOutputsValidator(f, sibling.IApplicationAddress, test.failure)
			if test.read != nil {
				f.backend.validators = map[common.Address]common.Address{sibling.IApplicationAddress: *test.read}
			}

			require.NoError(t, f.d.tick(t.Context()))
			records := prtIORRecords(t, &logs, "prt_outputs_validator_wait")
			if test.read == nil && test.failure == nil {
				require.Empty(t, records)
				require.Len(t, f.backend.published, 1)
				require.Equal(t, stage.Data, f.backend.published[0].Data(), "the ordinary stage goes before the vote")
				return
			}
			require.Len(t, records, 1, "the check after signing does not log the field wait again")
			requireSentryInventoryVote(t, f)
		})
	}
}

// One write of the application storage changes the field of the sibling and can set its
// foreclosure flag with no Foreclosure event, so the database can lack the foreclosure.
// DaveConsensus refuses a stage or an accept after a foreclosure, so a new stage or
// accept of the foreclosed sibling is no ordinary work, and the vote of the other
// application goes out (PRTSentry live_held_vote.cfg: Witness_NoTurnDuringSiblingForeclosure
// with the control mut_foreclosure_blocks_idle.cfg for the stage, and
// Witness_NoTurnDuringForeclosedAccept with the control mut_foreclosed_accept_blocks_idle.cfg
// for the accept). The tournament has no foreclosure check, so a new root join of the
// sibling at a foreclosure that the database lacks stays ordinary work and keeps the
// turn closed. PRTSentry has no root join of the sibling; that case follows the decided
// rule of the specification.
func TestSentryTurnWithForeclosedSiblingWork(t *testing.T) {
	const none, chainOnly, stored = "no foreclosure", "foreclosure on the chain only", "foreclosure in the database"
	for _, test := range []struct {
		work        actionKind
		foreclosure string
		vote        bool
	}{
		{stageTournament, none, true},
		{stageTournament, chainOnly, true},
		{stageTournament, stored, true},
		{acceptTournament, chainOnly, true},
		{joinTournament, chainOnly, false},
	} {
		t.Run(actionName(test.work)+"/"+test.foreclosure, func(t *testing.T) {
			t.Parallel()
			f, _ := newSentryFixture(t)
			sibling, epoch := addSentryInventorySibling(t, f)
			view := resultTestSnapshot(epoch, test.work == acceptTournament)
			view.accept.IsClaimStagingPeriodOver = test.work == acceptTournament
			if test.work == joinTournament {
				view.stage.IsFinished = false
				deliveryJoinAdapter(f, epoch, 50)
			}
			f.d.adapterFactory.(sentryFixtureFactory).dave[sibling.IConsensusAddress].view = view
			work, err := f.d.planAction(t.Context(), sibling, test.work, f.block, f.chainRef(100))
			require.NoError(t, err)
			require.NotNil(t, work, "the sibling has this ordinary work")
			f.backend.validators = map[common.Address]common.Address{sibling.IApplicationAddress: otherOutputsValidator}
			if test.foreclosure != none {
				f.backend.foreclosed = map[common.Address]bool{sibling.IApplicationAddress: true}
			}
			if test.foreclosure == stored {
				sibling.ForecloseBlock = 50
			}

			err = f.d.tick(t.Context())
			if test.foreclosure == chainOnly {
				require.ErrorIs(t, err, errProtocolWait, "the work of the sibling still waits and the pass reports it")
			} else {
				require.NoError(t, err)
			}
			if !test.vote {
				require.Empty(t, f.backend.published, "the root join of the sibling keeps the optional turn closed")
				return
			}
			requireSentryInventoryVote(t, f)
		})
	}
}

// A vote that waits on the field of its own application ends nothing for another
// application: the same visit goes on and plans the vote of the next application. In
// PRTSentry, the vote of one application reads only the field of that application.
func TestSentryFieldWaitLeavesTheNextVoteInTheVisit(t *testing.T) {
	f, _ := newSentryFixture(t)
	sibling, epoch := addSentryVotingSibling(t, f)
	f.backend.validators = map[common.Address]common.Address{f.app.IApplicationAddress: otherOutputsValidator}

	require.NoError(t, f.d.tick(t.Context()))
	require.Len(t, f.backend.published, 1)
	vote := f.backend.published[0]
	require.Equal(t, sibling.IConsensusAddress, *vote.To(), "the vote of the next application in the visit")
	require.Equal(t, sentryClaimCalldata(epoch.Index, *epoch.MachineHash), vote.Data())
}

// PRTSentry Safety_VoteNeedsField: the check after signing reads the field again.
func TestSentryRecheckWaitsForRegisteredOutputsValidator(t *testing.T) {
	f, _ := newSentryFixture(t)
	ctx := t.Context()
	plan, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.NotNil(t, plan.call, plan.reason)
	pass := &deliveryPass{delivery: f.d}
	result, err := pass.recheckSentryForTest(ctx, f.block, plan.call.Key)
	require.NoError(t, err)
	require.Equal(t, txsender.Useful, result)

	f.backend.validators = map[common.Address]common.Address{f.app.IApplicationAddress: otherOutputsValidator}
	result, err = pass.recheckSentryForTest(ctx, f.block, plan.call.Key)
	require.NoError(t, err)
	require.Equal(t, txsender.ProtocolWait, result)
}

// A vote that waits on the field until its staging period ends is lost. The WARN
// prt_sentry_missed names the field wait in last_wait, and the sentry report adds
// no second WARN for that wait.
func TestLostSentryVoteNamesTheFieldWait(t *testing.T) {
	f, dave := newSentryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	ctx := t.Context()
	plan, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.NotNil(t, plan.call, plan.reason)
	f.d.reportSentryPlan(ctx, f.app, f.block, plan, nil, false)

	f.backend.validators = map[common.Address]common.Address{f.app.IApplicationAddress: otherOutputsValidator}
	plan, err = f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.Equal(t, sentryOutputsValidator, plan.reason)
	f.d.reportSentryPlan(ctx, f.app, f.block, plan, nil, false)
	require.NotContains(t, logs.String(), "condition=prt_sentry_wait")

	dave.period = new(big.Int).SetUint64(f.block.Number - dave.view.sealed.StagingBlockNumber)
	dave.view.accept.IsClaimStagingPeriodOver = true
	plan, err = f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.Equal(t, sentryPeriodElapsed, plan.reason)
	f.d.reportSentryPlan(ctx, f.app, f.block, plan, nil, false)

	var missed []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "condition=prt_sentry_missed") {
			missed = append(missed, line)
		}
	}
	require.Len(t, missed, 1)
	require.Contains(t, missed[0], "last_wait="+string(sentryOutputsValidator))
}

// A vote that waited on the field goes out in the first pass that reads the registered
// DaveConsensus again. The sentry report keeps the field wait only for last_wait of the
// missed-slot WARN; each plan reads the field again (PRTSentry live_field_returns.cfg;
// the control mut_stored_field_wait.cfg fails).
func TestReportedFieldWaitDoesNotHoldTheVote(t *testing.T) {
	f, _ := newSentryFixture(t)
	f.backend.validators = map[common.Address]common.Address{f.app.IApplicationAddress: otherOutputsValidator}
	require.NoError(t, f.d.tick(t.Context()))
	require.Empty(t, f.backend.published)
	require.Equal(t, sentryOutputsValidator, f.d.sentry.application(f.app).wait, "the report keeps the field wait")

	f.backend.validators = nil
	require.NoError(t, f.d.tick(t.Context()))
	requireSentryInventoryVote(t, f)
}
