// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package txsender

import (
	"fmt"
	"io"
	"math/big"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
)

func TestZeroFeeEstimationDoesNotChangeExecutionOrSignedFees(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		for _, optIn := range []bool{false, true} {
			for _, value := range []int64{0, 77} {
				t.Run(fmt.Sprintf("legacy=%t/opt_in=%t/value=%d", legacy, optIn, value), func(t *testing.T) {
					s, b, _ := testSender(t)
					s.policy.Legacy = legacy
					p := newPlanner()
					p.request.Value = big.NewInt(value)
					p.request.EstimateWithZeroFees = optIn
					feeCap, tip := big.NewInt(22), big.NewInt(2)
					if legacy {
						feeCap, tip = big.NewInt(12), big.NewInt(12)
					}
					b.estimateFn = func(msg ethereum.CallMsg) (uint64, error) {
						require.Equal(t, p.request.Value, msg.Value)
						require.Equal(t, p.request.Data, msg.Data)
						require.Equal(t, p.request.To, *msg.To)
						if legacy {
							want := feeCap
							if optIn {
								want = new(big.Int)
							}
							require.Equal(t, want, msg.GasPrice)
							require.Nil(t, msg.GasFeeCap)
						} else {
							wantCap, wantTip := feeCap, tip
							if optIn {
								wantCap, wantTip = new(big.Int), new(big.Int)
							}
							require.Equal(t, wantCap, msg.GasFeeCap)
							require.Equal(t, wantTip, msg.GasTipCap)
							require.Nil(t, msg.GasPrice)
						}
						return b.estimate, nil
					}
					report, err := s.PublishNext(t.Context(), p)
					require.NoError(t, err)
					require.True(t, report.Attempted)
					require.NotEmpty(t, b.estimateBlocks)
					require.NotEmpty(t, b.calls)
					for _, msg := range b.calls {
						if legacy {
							require.Equal(t, feeCap, msg.GasPrice)
						} else {
							require.Equal(t, feeCap, msg.GasFeeCap)
							require.Equal(t, tip, msg.GasTipCap)
						}
					}
					tx := publishedTx(t, b, 0)
					require.Equal(t, feeCap, tx.GasFeeCap())
					require.Equal(t, tip, tx.GasTipCap())
					require.Equal(t, p.request.Value, tx.Value())
				})
			}
		}
	}
}

// zeroFeeRefusalText is the reply of a provider that enforces the base fee for
// a zero-fee estimate.
const zeroFeeRefusalText = "max fee per gas less than block base fee"

func TestZeroFeeEstimationRetriesWithRealFees(t *testing.T) {
	zeroFeeRefusal := testRPCError{zeroFeeRefusalText, -32000}
	executionRefusal := testRPCError{"execution reverted: invalid commitment", 3}
	const realEstimate uint64 = 41_000

	for _, tt := range []struct {
		name       string
		realFeeErr error
	}{
		{name: "real fees accepted"},
		{name: "both estimates refused", realFeeErr: executionRefusal},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, b, signer := testSender(t)
			p := newPlanner()
			p.request.EstimateWithZeroFees = true
			var fees, tips []*big.Int
			b.estimateFn = func(msg ethereum.CallMsg) (uint64, error) {
				require.Equal(t, p.request.Value, msg.Value)
				require.Equal(t, p.request.Data, msg.Data)
				require.Equal(t, p.request.To, *msg.To)
				fees = append(fees, msg.GasFeeCap)
				tips = append(tips, msg.GasTipCap)
				if msg.GasFeeCap.Sign() == 0 {
					return 0, zeroFeeRefusal
				}
				return realEstimate, tt.realFeeErr
			}

			report, err := s.PublishNext(t.Context(), p)
			require.Equal(t, []*big.Int{new(big.Int), big.NewInt(22)}, fees)
			require.Equal(t, []*big.Int{new(big.Int), big.NewInt(2)}, tips)
			require.Equal(t, []BlockRef{report.Block, report.Block}, b.estimateBlocks)
			if tt.realFeeErr != nil {
				require.ErrorContains(t, err, "gas estimate refused")
				require.ErrorIs(t, err, executionRefusal)
				require.ErrorIs(t, err, zeroFeeRefusal)
				var firstRefusal rpc.Error
				require.ErrorAs(t, err, &firstRefusal)
				require.Equal(t, executionRefusal, firstRefusal)
				require.ErrorContains(t, err, executionRefusal.Error()+" (zero-fee estimate: "+zeroFeeRefusal.Error()+")")
				require.NotErrorIs(t, err, ErrLimit)
				require.Zero(t, signer.signs)
				require.Empty(t, b.published)
				return
			}

			require.NoError(t, err)
			require.True(t, report.Attempted)
			require.Len(t, b.published, 1)
			tx := publishedTx(t, b, 0)
			require.Equal(t, realEstimate+150_000, tx.Gas())
			require.Equal(t, big.NewInt(22), tx.GasFeeCap())
			require.Equal(t, big.NewInt(2), tx.GasTipCap())
		})
	}
}

func TestZeroFeeEstimationTransportErrorDoesNotRetry(t *testing.T) {
	s, b, signer := testSender(t)
	p := newPlanner()
	p.request.EstimateWithZeroFees = true
	b.estimateFn = func(msg ethereum.CallMsg) (uint64, error) {
		if msg.GasFeeCap.Sign() == 0 {
			return 0, io.ErrUnexpectedEOF
		}
		return b.estimate, nil
	}

	report, err := s.PublishNext(t.Context(), p)
	require.Equal(t, []BlockRef{report.Block}, b.estimateBlocks)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.ErrorContains(t, err, "gas estimate unavailable")
	require.Zero(t, signer.signs)
	require.Empty(t, b.published)
}

// A transport failure of the real-fee retry is an unavailable estimate, not a
// refusal: a held request reuses its gas after exact simulation, and new work
// waits for the estimator.
func TestRealFeeRetryTimeoutReusesOnlyRetainedGas(t *testing.T) {
	for _, retained := range []bool{false, true} {
		t.Run(fmt.Sprintf("retained=%t", retained), func(t *testing.T) {
			s, b, signer := testSender(t)
			p := newPlanner()
			p.request.EstimateWithZeroFees = true
			if retained {
				_, err := s.PublishNext(t.Context(), p)
				require.NoError(t, err)
			}

			b.estimateBlocks = nil
			b.calls = nil
			b.estimateFn = func(msg ethereum.CallMsg) (uint64, error) {
				if msg.GasFeeCap.Sign() == 0 {
					return 0, testRPCError{zeroFeeRefusalText, -32000}
				}
				return 0, os.ErrDeadlineExceeded
			}
			report, err := s.PublishNext(t.Context(), p)
			require.Equal(t, []BlockRef{report.Block, report.Block}, b.estimateBlocks)
			if !retained {
				require.ErrorIs(t, err, os.ErrDeadlineExceeded)
				require.ErrorContains(t, err, "gas estimate unavailable")
				require.Zero(t, signer.signs)
				require.Empty(t, b.published)
				return
			}
			require.NoError(t, err)
			require.True(t, report.Attempted)
			require.NotEmpty(t, b.calls, "reused gas still requires exact simulation")
			require.Len(t, b.published, 2)
			require.Equal(t, b.published[0], b.published[1])
			require.Equal(t, 1, signer.signs)
		})
	}
}

func TestCancellationDoesNotInheritZeroFeeEstimation(t *testing.T) {
	s, b, _ := testSender(t)
	p := newPlanner()
	p.request.EstimateWithZeroFees = true
	_, err := s.PublishNext(t.Context(), p)
	require.NoError(t, err)
	b.estimateFn = func(msg ethereum.CallMsg) (uint64, error) {
		require.Positive(t, msg.GasFeeCap.Sign())
		require.Positive(t, msg.GasTipCap.Sign())
		return b.estimate, nil
	}
	p.decision, p.eligibility = cancelDecision, Obsolete
	report, err := s.PublishNext(t.Context(), p)
	require.NoError(t, err)
	require.True(t, report.Attempted)
	require.True(t, report.Canceling)
}

// The provider caps the gas of a real-fee estimate by the balance and refuses the
// estimate when the call needs more, as Anvil does. A zero-fee estimate has no cap.
func TestRefusedEstimateChecksFundsWithZeroFees(t *testing.T) {
	const moveGas uint64 = 100_000
	// The fee cap is 22 wei per gas: twice the base fee of 10 wei and the tip of 2
	// wei. The check before estimation needs 21,000 gas, that is 462,000 wei. The
	// padded move needs 100,000 + 150,000 gas, that is 5,500,000 wei.
	const minimumFunds, paddedFunds = 462_000, 5_500_000
	balanceRefusal := testRPCError{"gas required exceeds allowance (21500)", -32000}
	zeroFeeRefusal := testRPCError{zeroFeeRefusalText, -32000}
	for _, tt := range []struct {
		name       string
		check      bool
		value      int64
		balance    int64
		zeroFeeErr error
		limit      bool
	}{
		{name: "balance below the padded move", check: true, balance: minimumFunds + 11_000, limit: true},
		{name: "balance below the padded move and its value", check: true, value: 77, balance: paddedFunds, limit: true},
		{name: "no check for this request", balance: minimumFunds + 11_000},
		{name: "zero-fee estimate refused", check: true, balance: minimumFunds + 11_000, zeroFeeErr: zeroFeeRefusal},
		{name: "balance pays the padded move", check: true, balance: paddedFunds},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, b, signer := testSender(t)
			b.balance = big.NewInt(tt.balance)
			p := newPlanner()
			p.request.Value = big.NewInt(tt.value)
			p.request.CheckFundsAfterRefusedEstimate = tt.check
			var fees []*big.Int
			b.estimateFn = func(msg ethereum.CallMsg) (uint64, error) {
				fees = append(fees, msg.GasFeeCap)
				if msg.GasFeeCap.Sign() == 0 {
					return moveGas, tt.zeroFeeErr
				}
				return 0, balanceRefusal // The call needs more than the balance pays at 22 wei per gas.
			}

			report, err := s.PublishNext(t.Context(), p)
			require.Zero(t, signer.signs)
			require.Empty(t, b.published)
			if tt.limit {
				var limit *LimitError
				require.ErrorAs(t, err, &limit)
				require.Equal(t, "signer balance", limit.Limit)
				require.Equal(t, big.NewInt(paddedFunds+tt.value), limit.Required, "the padded gas at the fee cap plus the value")
				require.Equal(t, big.NewInt(tt.balance), limit.Available)
				require.ErrorContains(t, err, balanceRefusal.Error(), "the error keeps the reply of the provider")
				require.True(t, WaitOnly(err, ErrLimit), "a funds limit waits, as after a successful estimate")
			} else {
				require.ErrorContains(t, err, "gas estimate refused")
				require.ErrorIs(t, err, balanceRefusal)
				require.NotErrorIs(t, err, ErrLimit)
			}
			if !tt.check {
				require.Equal(t, []*big.Int{big.NewInt(22)}, fees, "no zero-fee estimate")
				return
			}
			require.Equal(t, []*big.Int{big.NewInt(22), new(big.Int)}, fees)
			require.Equal(t, []BlockRef{report.Block, report.Block}, b.estimateBlocks)
		})
	}
}
