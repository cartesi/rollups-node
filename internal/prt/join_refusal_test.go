// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"fmt"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"log/slog"
	"math/big"
	"strings"
	"testing"
)

func TestJoinPlanningRefusalsWarnWithApplicationAndTournamentContext(t *testing.T) {
	const wrongGeometry = "geometry"
	const registrationLinkCase = "registration link"
	for _, test := range []struct{ name, reason string }{
		{wrongGeometry, "PRT protection waits for the tournament descriptor to match the checked factory row"},
		{"expired deadline", "join deadline leaves no block"},
		{"closed window", "no longer accepts joins"}, {registrationLinkCase, "differs from registered application"},
	} {
		t.Run(test.name, func(t *testing.T) {
			refusal := test.name
			f := newDeliveryFixture(t)
			backend, snapshot := f.backend, f.block
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			f.epoch.LastBlock = 95
			f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, mock.Anything).Return((*uint64)(nil), nil)
			view := resultTestSnapshot(f.epoch, false)
			view.stage.IsFinished = false
			f.snapshot(view)
			adapter := &tournamentAdapterMock{}
			adapter.On("CommitmentStanding", mock.Anything, [32]byte(*f.epoch.Commitment)).Return(CommitmentStanding{}, nil)
			descriptor := TournamentDescriptor{
				Height:       canonicalRootHeight,
				Log2Stride:   childDisputeHeight,
				StartInstant: f.epoch.LastBlock, Allowance: 30,
				Kind: model.TournamentKindNonLeaf, BaseCycle: big.NewInt(0),
			}
			if refusal == wrongGeometry {
				descriptor.Height++
			}
			if refusal == "expired deadline" {
				descriptor.Allowance = 10
			}
			adapter.On("Descriptor", mock.Anything).Return(descriptor, nil)
			adapter.On("Standing", mock.Anything).Return(TournamentStanding{AcceptsJoins: refusal != "closed window"}, nil)
			adapter.On("BondValue", mock.Anything).Return(big.NewInt(50), nil)
			f.factory.On("CreateTournamentAdapter", *f.epoch.TournamentAddress).Return(adapter, nil)
			if refusal == registrationLinkCase {
				backend.wrongConsensus = true
			}
			facts := f.chainRef(100)
			for range 3 {
				candidates, _, err := f.d.candidates(t.Context(), snapshot, facts)
				require.NoError(t, err, "a refused join must not block other applications")
				require.Empty(t, candidates)
			}
			message := logs.String()
			deadlineField, epochField, blockField := "deadline=", "epoch=3", "block=110"
			if refusal == wrongGeometry {
				require.Equal(t, 1, strings.Count(message, "condition=prt_tournament_descriptor_mismatch"))
				deadlineField, epochField, blockField = "deadline_block=", "epoch_index=3", "block=100"
			} else {
				require.Equal(t, 3, strings.Count(message, "PRT cannot join tournament"))
			}
			for _, context := range []string{f.app.Name, strings.ToLower(f.app.IApplicationAddress.Hex()),
				strings.ToLower(f.epoch.TournamentAddress.Hex()), epochField, blockField, deadlineField} {
				require.Contains(t, strings.ToLower(message), strings.ToLower(context))
			}
			if refusal == registrationLinkCase {
				// The refusal precedes the authenticated descriptor read.
				require.Equal(t, 3, strings.Count(message, "deadline=unknown "))
			}
			require.Contains(t, message, test.reason)
			require.Empty(t, backend.published)
			require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
			f.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

func TestOrdinaryIneligibilityDoesNotWarnAboutJoinProtection(t *testing.T) {
	for _, cause := range []error{txsender.ErrIneligible, fmt.Errorf("epoch unavailable: %w", txsender.ErrIneligible)} {
		f := newDeliveryFixture(t)
		var logs bytes.Buffer
		f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		f.d.warnJoinPlanningRefusal(f.app, f.block, cause)
		require.Empty(t, logs.String())
	}
}
