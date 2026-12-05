// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/service"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	joinFundingMessage = "PRT signer cannot fund tournament join; fund the signer now; join must be included before the closing block"
	// The fixture charges a 50 wei bond and quotes 3 wei per gas. Its estimate
	// is 21,000 gas; the prepared join adds 150,000 gas.
	joinMinimumFundsWei  = 63_050
	joinPreparedFundsWei = 513_050
)

func fundingErrors(t *testing.T, logs *bytes.Buffer) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		if record["level"] == "ERROR" {
			records = append(records, record)
		}
	}
	return records
}

func TestPRTJoinFundingRefusalsReportActualSenderAmounts(t *testing.T) {
	for _, test := range []struct {
		name      string
		balance   int64
		required  string
		available string
	}{
		{"minimum before estimation", 0, "63050", "0"},
		{"minimum fits but prepared join does not", joinMinimumFundsWei, "513050", "63050"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, _, _ := preparePRTAction(t, joinTournament)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.backend.balance = big.NewInt(test.balance)
			err := f.d.tick(t.Context())
			require.ErrorIs(t, err, txsender.ErrLimit)
			var limit *txsender.LimitError
			require.ErrorAs(t, err, &limit)
			records := fundingErrors(t, &logs)
			require.Len(t, records, 1)
			record := records[0]
			require.Equal(t, joinFundingMessage, record["msg"])
			require.Equal(t, strings.ToLower(f.app.IApplicationAddress.Hex()), record["address"])
			require.Equal(t, float64(f.epoch.Index), record["epoch"])
			require.Equal(t, strings.ToLower(f.epoch.TournamentAddress.Hex()), record["tournament"])
			require.Equal(t, float64(150), record["join_closes_at_block"])
			require.Equal(t, strings.ToLower(f.d.txOptsFactory.From().Hex()), record["signer"])
			require.Equal(t, "join tournament", record["action"])
			require.Equal(t, test.required, record["required_wei"])
			require.Equal(t, test.available, record["available_wei"])
			require.Equal(t, false, record["retained_attempt"], "no earlier transaction was signed")
			require.Equal(t, limit.Required.String(), record["required_wei"])
			require.Equal(t, limit.Available.String(), record["available_wei"])
			errorText, ok := record["error"].(string)
			require.True(t, ok, "the funding error must contain a string description")
			require.Equal(t, test.balance == 0, strings.Contains(errorText, "minimum funding before gas estimation"))
			require.NotContains(t, logs.String(), "PRT transaction could not publish", "the funding ERROR replaces the generic WARN")
			require.Empty(t, f.backend.published)
			require.Empty(t, f.repo.windows)
			require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
			require.False(t, f.d.publicationStopped())
			f.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

// A refused join comes back at the next pass, so each pass repeats the funding
// ERROR (JOIN-6). These passes have no time between them.
func TestPRTJoinFundingErrorRepeatsUntilSignerIsFunded(t *testing.T) {
	f, _, _ := preparePRTAction(t, joinTournament)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.backend.balance = new(big.Int)
	for pass := range 3 {
		require.ErrorIs(t, f.d.tick(t.Context()), txsender.ErrLimit)
		require.Len(t, fundingErrors(t, &logs), pass+1, "each pass needs an ERROR for its refusal")
	}
	f.backend.balance.SetInt64(joinPreparedFundsWei)
	require.NoError(t, f.d.tick(t.Context()))
	require.Len(t, fundingErrors(t, &logs), 3, "funding must stop the ERROR")
	require.Len(t, f.backend.published, 1, "the exact prepared budget must permit the join")
	require.Equal(t, big.NewInt(50), f.backend.published[0].Value())
	require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
}

// The publisher loop (Service.serveLoops) starts the first pass at once and
// each later pass at a tick of a real ticker. A pass longer than the interval
// leaves one tick waiting: the next pass starts when it ends, and the pass
// after that can start less than one interval later. The refused join comes
// back at each pass, and each pass gives the funding ERROR.
func TestPRTJoinFundingErrorAtEachTickerPass(t *testing.T) {
	const passes, slowPass = 8, 3
	f, _, _ := preparePRTAction(t, joinTournament)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.backend.balance = new(big.Int)
	f.d.pollInterval = 100 * time.Millisecond
	slow := false
	f.backend.onHeader = func(context.Context) error {
		if slow {
			slow = false
			time.Sleep(f.d.pollInterval * 3 / 2)
		}
		return nil
	}
	ticker := time.NewTicker(f.d.pollInterval)
	defer ticker.Stop()
	for pass := range passes {
		if pass > 0 {
			<-ticker.C
		}
		slow = pass == slowPass
		require.ErrorIs(t, f.d.tick(t.Context()), txsender.ErrLimit, "pass %d must try the join again", pass)
		require.Len(t, fundingErrors(t, &logs), pass+1, "pass %d must give the funding ERROR", pass)
	}
}

// The publisher loop (Service.serveLoops) also starts a pass when a dispute
// preparation ends, without a tick. The join that the first pass refused
// comes back in that pass: the pass tries it one time and gives one funding
// ERROR. It does not try the join a second time in the same pass.
func TestPRTJoinFundingErrorOnceInPreparationWakePass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, _, _ := preparePRTAction(t, joinTournament)
		var logs bytes.Buffer
		f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		f.d.delivery, f.d.submissionEnabled, f.d.pollInterval = f.d, true, time.Hour
		// Each try passes the minimum funds check, estimates one time and fails the prepared join budget.
		f.backend.balance = big.NewInt(joinMinimumFundsWei)
		backend := useBalanceCappedEstimator(t, f, intrinsicGasFloor, false)
		worker := &disputeWorker{logger: f.d.Logger, ready: make(map[disputeWorkKey]preparedDisputeWork), wake: make(chan struct{}, 1)}
		f.d.disputeWorker = worker
		// Each pass scans disputes. The hook puts this root, with no match, in the root cache of the
		// pass, so the scan does not read the root from the chain and finds no move to defend.
		root := &model.Tournament{Address: *f.epoch.TournamentAddress, MaxLevel: model.TournamentLevelCount}
		f.backend.onHeader = func(context.Context) error {
			if f.d.recentDisputeRoots != nil {
				key := recentDisputeRootKey{application: f.app.ID, epoch: f.epoch.Index, root: root.Address, head: f.block}
				f.d.recentDisputeRoots[key] = recentTournament{batch: &repository.TournamentEventBatch{Tournament: root}}
			}
			return nil
		}
		// The preparation ends only when the test calls endPreparation. A pass that finds no dispute
		// work for it cancels it; a canceled preparation also wakes the loop when it ends.
		finish := make(chan struct{})
		endPreparation := sync.OnceFunc(func() { close(finish) })
		_, _, err := worker.offer(disputeWorkRequest{key: disputeWorkKey{application: f.app.ID, address: f.app.IApplicationAddress},
			prepare: func(context.Context) (disputePreparation, error) {
				<-finish
				return disputePreparation{}, nil
			}})
		require.NoError(t, err)
		worker.finishPass(t.Context())
		observer := &startupTickFixture{fn: func(ctx context.Context) (bool, error) {
			<-ctx.Done()
			return false, nil
		}}
		require.NoError(t, service.InitTickServiceTemplate(&f.d.TickServiceTemplate, &service.TickServiceConfigs{
			BaseConfigs: service.BaseConfigs{Logger: f.d.Logger}, PollInterval: time.Hour,
		}, observer))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		// In the bubble, time does not move while the test waits, so the hourly ticker starts no pass.
		go func() { done <- f.d.Serve(ctx) }()
		defer func() { // Also after a failed check, so that all goroutines of the bubble end.
			endPreparation()
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
		}()
		synctest.Wait()
		require.Len(t, backend.estimates, 1, "the first pass tries the join")
		require.Len(t, fundingErrors(t, &logs), 1, "the first pass refuses the join")
		endPreparation()
		synctest.Wait()
		require.Nil(t, worker.active, "a pass after the wake received the ended preparation")
		require.Len(t, backend.estimates, 2, "that pass tries the refused join one time")
		require.Len(t, fundingErrors(t, &logs), 2, "that pass gives one funding ERROR")
	})
}

func TestPRTFundedJoinDoesNotReportFundingError(t *testing.T) {
	for _, balance := range []int64{joinPreparedFundsWei, joinPreparedFundsWei + 1} {
		f, _, _ := preparePRTAction(t, joinTournament)
		var logs bytes.Buffer
		f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		f.backend.balance = big.NewInt(balance)
		require.NoError(t, f.d.tick(t.Context()))
		require.Empty(t, fundingErrors(t, &logs))
		require.Len(t, f.backend.published, 1)
	}
}

// signerBalanceLimit is the txsender limit name of a signer that cannot pay.
const signerBalanceLimit = "signer balance"

// Both funding ERRORs keep one text and carry retained_attempt: true only when
// the sender holds an earlier signed transaction, not a neutral one, for the
// same action at this nonce.
func TestPRTFundingErrorsReportRetainedAttempt(t *testing.T) {
	for _, kind := range []actionKind{joinTournament, defendDispute} {
		for _, test := range []struct {
			name     string
			current  func(actionID) *txsender.Current[actionID]
			retained bool
		}{
			{"no earlier transaction", func(actionID) *txsender.Current[actionID] { return nil }, false},
			{"earlier transaction of this action", func(a actionID) *txsender.Current[actionID] {
				return &txsender.Current[actionID]{Action: a}
			}, true},
			{"earlier neutral transaction", func(a actionID) *txsender.Current[actionID] {
				return &txsender.Current[actionID]{Action: a, Neutral: true}
			}, false},
			{"earlier transaction of another action", func(a actionID) *txsender.Current[actionID] {
				other := a
				other.Epoch++
				return &txsender.Current[actionID]{Action: other}
			}, false},
		} {
			t.Run(actionName(kind)+"/"+test.name, func(t *testing.T) {
				f := newDeliveryFixture(t)
				var logs bytes.Buffer
				f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
				call := plannedAction{Key: actionID{Kind: kind, Epoch: 1}, Deadline: 150}
				err := errors.Join(txsender.ErrLimit, &txsender.LimitError{
					Limit: signerBalanceLimit, Required: big.NewInt(2), Available: big.NewInt(1),
				})
				f.d.warnPublicationRefusal(call, txsender.Report[actionID]{Current: test.current(call.Key)}, err)
				records := fundingErrors(t, &logs)
				require.Len(t, records, 1)
				require.Equal(t, test.retained, records[0]["retained_attempt"])
				require.Equal(t, "1", records[0]["missing_wei"])
			})
		}
	}
}

func TestPRTFundingErrorDoesNotMislabelOtherRefusals(t *testing.T) {
	for _, test := range []struct {
		name      string
		kind      actionKind
		resource  string
		canceling bool
	}{
		{"base fee", joinTournament, "base fee", false},
		{"gas limit", joinTournament, "transaction gas", false},
		{"stage funds", stageTournament, signerBalanceLimit, false},
		{"cancellation funds", joinTournament, signerBalanceLimit, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, call, _ := preparePRTAction(t, test.kind)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			err := errors.Join(txsender.ErrLimit, &txsender.LimitError{
				Limit: test.resource, Required: big.NewInt(2), Available: big.NewInt(1),
			})
			f.d.warnPublicationRefusal(call, txsender.Report[actionID]{Canceling: test.canceling}, err)
			require.Empty(t, fundingErrors(t, &logs))
			require.Contains(t, logs.String(), "PRT transaction could not publish")
		})
	}
}

func TestPRTFirstPublisherTickChecksFundsWhenAdmissionIsReady(t *testing.T) {
	for _, admitted := range []bool{false, true} {
		name := "awaits deployment admission"
		if admitted {
			name = "eligible join checks funds immediately"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, _, _ := preparePRTAction(t, joinTournament)
				var logs bytes.Buffer
				f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
				f.d.delivery, f.d.submissionEnabled, f.d.pollInterval = f.d, true, time.Hour
				f.backend.balance = new(big.Int)
				if !admitted {
					f.d.deployments = deploymentCache{}
				}
				observer := &startupTickFixture{fn: func(ctx context.Context) (bool, error) {
					<-ctx.Done()
					return false, nil
				}}
				require.NoError(t, service.InitTickServiceTemplate(&f.d.TickServiceTemplate, &service.TickServiceConfigs{
					BaseConfigs: service.BaseConfigs{Logger: f.d.Logger}, PollInterval: time.Hour,
				}, observer))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- f.d.Serve(ctx) }()
				synctest.Wait()
				require.NotEmpty(t, f.backend.headerReads, "the first publisher tick runs without waiting an hour")
				if admitted {
					require.Len(t, fundingErrors(t, &logs), 1)
				} else {
					require.Empty(t, fundingErrors(t, &logs), "no funding verdict before a join can be planned")
				}
				require.Empty(t, f.backend.published)
				cancel()
				require.ErrorIs(t, <-done, context.Canceled)
			})
		})
	}
}

func TestPRTJoinFundingErrorCoversBalanceCappedEstimation(t *testing.T) {
	const estimate = 100_000
	const preparedFunds = 750_050 // (100,000 + 150,000) gas * 3 wei/gas + 50 wei bond.
	for _, legacy := range []bool{false, true} {
		for _, balance := range []int64{joinMinimumFundsWei, 250_000, 300_049, 300_050, preparedFunds - 1, preparedFunds} {
			t.Run(fmt.Sprintf("legacy=%t/balance=%d", legacy, balance), func(t *testing.T) {
				f, _, _ := preparePRTAction(t, joinTournament)
				var logs bytes.Buffer
				f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
				f.backend.balance = big.NewInt(balance)
				backend := useBalanceCappedEstimator(t, f, estimate, legacy)
				err := f.d.tick(t.Context())
				require.NotEmpty(t, backend.estimates)
				if balance < preparedFunds {
					require.ErrorIs(t, err, txsender.ErrLimit)
					records := fundingErrors(t, &logs)
					require.Len(t, records, 1)
					require.Equal(t, "750050", records[0]["required_wei"])
					require.Equal(t, fmt.Sprint(balance), records[0]["available_wei"])
					require.Empty(t, f.backend.published)
				} else {
					require.NoError(t, err)
					require.Empty(t, fundingErrors(t, &logs))
					require.Len(t, f.backend.published, 1)
				}
			})
		}
	}
}

// A provider can refuse the real-fee estimate of a dispute move because the balance
// cannot pay its gas, after the check before estimation passed. For a move with a
// deadline, the sender estimates again with zero fees, and the node gives the funding
// ERROR with the deadline and the missing amount, not the refusal WARN. A move with no
// deadline keeps the refusal WARN.
func TestPRTRefusedDisputeEstimateGivesTheFundingError(t *testing.T) {
	const moveGas = 100_000
	// The fixture quotes 3 wei per gas. The balance passes the check before estimation
	// (21,000 gas, that is 63,000 wei) and cannot pay the move (300,000 wei). The
	// padded move needs 100,000 + 150,000 gas, that is 750,000 wei.
	const balance = 100_000
	for _, deadline := range []uint64{150, 0} {
		t.Run(fmt.Sprintf("deadline=%d", deadline), func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.backend.balance = big.NewInt(balance)
			backend := useBalanceCappedEstimator(t, f, moveGas, false)
			path := disputePath{app: f.app, epoch: f.epoch, head: f.block}
			// The estimator does not read the calldata.
			move := f.d.disputeCall(path, &model.Tournament{Address: common.HexToAddress("0x88")}, common.HexToHash("0x99"),
				advanceDisputeMatch, []byte("dispute move"), new(big.Int), deadline)
			pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, candidates: []plannedAction{*move},
				refused: make(map[actionID]struct{})}

			report, err := f.d.sender.PublishNext(t.Context(), pass)
			require.Error(t, err)
			require.NotNil(t, pass.selected)
			require.Equal(t, move.Key, pass.selected.Key)
			f.d.warnPublicationRefusal(*pass.selected, report, err) // As delivery.tick does for a refused candidate.
			require.Empty(t, f.backend.published)
			refusals := prtIORRecords(t, &logs, "prt_dispute_publication_refused")
			if deadline == 0 {
				require.Len(t, backend.estimates, 1, "a move with no deadline gets no zero-fee estimate")
				require.NotErrorIs(t, err, txsender.ErrLimit)
				require.Empty(t, fundingErrors(t, &logs))
				require.Len(t, refusals, 1)
				return
			}
			require.Empty(t, refusals, "the funding ERROR replaces the refusal WARN")
			records := fundingErrors(t, &logs)
			require.Len(t, records, 1)
			record := records[0]
			require.Equal(t, "prt_dispute_insufficient_funds", record["condition"])
			require.Equal(t, float64(deadline), record["exclusive_expiry"])
			require.Equal(t, "750000", record["required_wei"])
			require.Equal(t, "100000", record["available_wei"])
			require.Equal(t, "650000", record["missing_wei"])
			require.ErrorIs(t, err, txsender.ErrLimit)
			require.Len(t, backend.estimates, 2)
			require.Zero(t, backend.estimates[1].GasFeeCap.Sign(), "the second estimate has zero fees")
		})
	}
}

func TestPRTHeldJoinFundingRefusalAndAffordableReuse(t *testing.T) {
	for _, test := range []struct {
		name         string
		baseFee, tip int64
		refused      bool
	}{
		{"retained bytes remain affordable", 2, 1, false},
		{"replacement exceeds balance", 1, 2, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, call, view := preparePRTAction(t, joinTournament)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			backend := useBalanceCappedEstimator(t, f, intrinsicGasFloor, false)
			submitPRTAction(t, f, call)
			f.backend.balance = big.NewInt(joinPreparedFundsWei)
			backend.tip = big.NewInt(test.tip)
			updatePRTView(f, 111, view)
			f.backend.headers[111].BaseFee.SetInt64(test.baseFee)
			f.block.Hash = f.backend.headers[111].Hash()
			f.consensus.ExpectedCalls = nil
			f.snapshot(view)
			err := f.d.tick(t.Context())
			if test.refused {
				require.ErrorIs(t, err, txsender.ErrLimit)
				records := fundingErrors(t, &logs)
				require.Len(t, records, 1, "a retained transaction must not suppress the current funding refusal")
				require.Equal(t, joinFundingMessage, records[0]["msg"], "one text for the funding condition")
				require.Equal(t, true, records[0]["retained_attempt"])
				require.Equal(t, "684050", records[0]["required_wei"])
				require.Equal(t, "513050", records[0]["available_wei"])
				require.Len(t, f.backend.published, 1)
			} else {
				require.NoError(t, err)
				require.Empty(t, fundingErrors(t, &logs))
				require.Len(t, f.backend.published, 2)
				require.Equal(t, f.backend.raw[0], f.backend.raw[1])
			}
			require.Equal(t, common.Big1, f.backend.published[0].GasTipCap())
		})
	}
}
