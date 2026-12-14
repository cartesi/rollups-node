// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package txsender

import (
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func TestReservedFeesLeaveOrdinaryReplacementAtCeiling(t *testing.T) {
	for _, tc := range []struct{ ceiling, want int64 }{{109, 99}, {110, 100}} {
		for _, legacy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/legacy=%t", tc.ceiling, legacy), func(t *testing.T) {
				s, b, _ := testSender(t)
				s.policy.Legacy, s.policy.MaxFee = legacy, big.NewInt(tc.ceiling)
				b.price, b.tip = big.NewInt(150), big.NewInt(150)
				b.publishFn = poolRule(t)
				p := newPlanner()
				p.request.ReserveFeeIncrease = true

				report, err := s.PublishNext(t.Context(), p)
				require.NoError(t, err)
				require.Equal(t, Accepted, report.Class)
				require.Len(t, b.published, 1)
				vote := publishedTx(t, b, 0)
				require.Equal(t, big.NewInt(tc.want), vote.GasFeeCap())
				require.Equal(t, big.NewInt(tc.want), vote.GasTipCap())
				if legacy {
					require.Equal(t, uint8(types.LegacyTxType), vote.Type())
					require.Equal(t, big.NewInt(tc.want), vote.GasPrice())
				} else {
					require.Equal(t, uint8(types.DynamicFeeTxType), vote.Type())
				}

				p.action++
				p.request.ReserveFeeIncrease = false
				report, err = s.PublishNext(t.Context(), p)
				require.NoError(t, err)
				require.Equal(t, Accepted, report.Class)
				require.Len(t, b.published, 2)
				replacement := publishedTx(t, b, 1)
				require.Equal(t, vote.Nonce(), replacement.Nonce())
				require.Equal(t, big.NewInt(tc.ceiling), replacement.GasFeeCap())
				require.Equal(t, big.NewInt(tc.ceiling), replacement.GasTipCap())
			})
		}
	}
}

func TestReservedFeesRequirePositiveCap(t *testing.T) {
	s, b, signer := testSender(t)
	s.policy.MaxFee = big.NewInt(1)
	b.head.BaseFee, b.tip = big.NewInt(0), big.NewInt(1)
	b.nonces[b.head.Hash()] = 0
	p := newPlanner()
	p.request.ReserveFeeIncrease = true

	report, err := s.PublishNext(t.Context(), p)
	require.ErrorIs(t, err, ErrLimit)
	var limit *LimitError
	require.ErrorAs(t, err, &limit)
	require.Equal(t, big.NewInt(2), limit.Required)
	require.Equal(t, big.NewInt(1), limit.Available)
	require.False(t, report.Attempted)
	require.Zero(t, signer.signs)

	p.request.ReserveFeeIncrease = false
	report, err = s.PublishNext(t.Context(), p)
	require.NoError(t, err)
	require.Equal(t, Accepted, report.Class)
	require.Len(t, b.published, 1)
	require.Equal(t, big.NewInt(1), publishedTx(t, b, 0).GasFeeCap())
}

func TestReservedFeesDisablePriceRetry(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			s, b, _ := testSender(t)
			s.policy.Legacy, s.policy.MaxFee = legacy, big.NewInt(109)
			b.price = big.NewInt(50)
			b.publishErr = testRPCError{replacementUnderpricedMessage, -32000}
			p := newPlanner()
			p.request.ReserveFeeIncrease = true

			report, err := s.PublishNext(t.Context(), p)
			require.Error(t, err)
			require.Equal(t, ReplacementUnderpriced, report.Class)
			require.Len(t, b.published, 1)
			require.Nil(t, report.Current)

			p.request.ReserveFeeIncrease = false
			_, err = s.PublishNext(t.Context(), p)
			require.Error(t, err)
			require.Len(t, b.published, 3, "the ordinary request still gets one price retry")
		})
	}
}

func TestReservedFeesCapNeutralAndPreserveCurrentOnRefusal(t *testing.T) {
	s, b, _ := testSender(t)
	s.policy.MaxFee = big.NewInt(110)
	b.tip = big.NewInt(100)
	b.publishFn = poolRule(t)
	p := newPlanner()
	p.request.ReserveFeeIncrease = true
	_, err := s.PublishNext(t.Context(), p)
	require.NoError(t, err)
	vote := publishedTx(t, b, 0)
	require.Equal(t, big.NewInt(100), vote.GasFeeCap())
	require.Equal(t, big.NewInt(100), vote.GasTipCap())

	p.decision, p.eligibility = cancelDecision, Obsolete
	report, err := s.PublishNext(t.Context(), p)
	require.Error(t, err)
	require.Equal(t, ReplacementUnderpriced, report.Class)
	require.Equal(t, &Current[int]{Action: p.action}, report.Current)
	require.Len(t, b.published, 2)
	neutral := publishedTx(t, b, 1)
	require.Equal(t, vote.Nonce(), neutral.Nonce())
	require.Equal(t, s.From(), *neutral.To())
	require.Equal(t, big.NewInt(100), neutral.GasFeeCap())
	require.Equal(t, big.NewInt(100), neutral.GasTipCap())

	// After the pool drops the old bytes, the same capped neutral can progress.
	b.publishFn = poolRule(t)
	report, err = s.PublishNext(t.Context(), p)
	require.NoError(t, err)
	require.Equal(t, Accepted, report.Class)
	require.Equal(t, &Current[int]{Action: p.action, Neutral: true}, report.Current)
	require.Len(t, b.published, 3)
	require.Equal(t, neutral.Hash(), publishedTx(t, b, 2).Hash())
}

func TestReservedFeesUseCurrentQuoteWithoutOperatorCeiling(t *testing.T) {
	s, b, _ := testSender(t)
	b.tip = big.NewInt(90)
	b.publishFn = poolRule(t)
	p := newPlanner()
	p.request.ReserveFeeIncrease = true

	_, err := s.PublishNext(t.Context(), p)
	require.NoError(t, err)
	vote := publishedTx(t, b, 0)
	require.Equal(t, big.NewInt(100), vote.GasFeeCap())
	require.Equal(t, big.NewInt(90), vote.GasTipCap())

	b.tip = big.NewInt(46)
	report, err := s.PublishNext(t.Context(), p)
	require.Error(t, err)
	require.Equal(t, ReplacementUnderpriced, report.Class)
	require.Equal(t, &Current[int]{Action: p.action}, report.Current)
	require.Len(t, b.published, 2)
	attempt := publishedTx(t, b, 1)
	require.NotEqual(t, vote.Hash(), attempt.Hash(), "old bytes exceed the new reduced ceiling")
	require.Equal(t, vote.Nonce(), attempt.Nonce())
	require.Equal(t, big.NewInt(60), attempt.GasFeeCap())
	require.Equal(t, big.NewInt(46), attempt.GasTipCap())
	require.Equal(t, vote.Hash(), s.current.hash)
}

func TestLowerOrdinaryCapAfterRestartCanLeaveReservedVotePending(t *testing.T) {
	s, b, signer := testSender(t)
	s.policy.MaxFee = big.NewInt(110)
	b.tip = big.NewInt(150)
	b.publishFn = poolRule(t)
	p := newPlanner()
	p.request.ReserveFeeIncrease = true

	_, err := s.PublishNext(t.Context(), p)
	require.NoError(t, err)
	vote := publishedTx(t, b, 0)
	require.Equal(t, big.NewInt(100), vote.GasFeeCap())

	restarted, err := New[int](b, signer, s.chainID, Policy{MaxFee: big.NewInt(109)}, s.guard, testLogger())
	require.NoError(t, err)
	p.request.ReserveFeeIncrease = false
	p.action++
	report, err := restarted.PublishNext(t.Context(), p)
	require.Error(t, err)
	require.Equal(t, ReplacementUnderpriced, report.Class)
	require.Nil(t, report.Current)
	require.Len(t, b.published, 2)
	attempt := publishedTx(t, b, 1)
	require.Equal(t, vote.Nonce(), attempt.Nonce())
	require.Equal(t, big.NewInt(109), attempt.GasFeeCap())
	require.Equal(t, big.NewInt(109), attempt.GasTipCap())
}
