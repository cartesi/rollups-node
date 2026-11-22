// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestForeclosedClassificationKeepsIndependentRecoveryOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name                                                       string
		ready, failObservation, failClassification, cancelRecovery bool
	}{
		{name: "observation failure", failObservation: true},
		{name: "incomplete coverage"},
		{name: "classified", ready: true},
		{name: "classification storage failure", failClassification: true},
		{name: "recovery shutdown", ready: true, cancelRecovery: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f := newDeliveryFixture(t)
			f.d.submissionEnabled = true
			f.d.defaultBlock = model.DefaultBlock_Finalized
			f.app.ForecloseBlock = 90
			f.app.LastInputCheckBlock, f.app.LastEpochCheckBlock = 100, 100
			client := &ethClientMock{}
			header := &types.Header{Number: big.NewInt(100)}
			client.On("HeaderByNumber", mock.Anything, big.NewInt(rpc.FinalizedBlockNumber.Int64())).Return(header, nil).Once()
			client.On("HeaderByNumber", mock.Anything, big.NewInt(100)).Return(header, nil)
			f.d.client = client
			storageFailure := errors.New("foreclosure observation storage failed")
			var loadErr, markErr error
			if tc.failObservation {
				loadErr = storageFailure
			}
			if tc.failClassification {
				markErr = storageFailure
			}
			f.repo.On("ListEpochs", mock.Anything, f.app.Name, repository.EpochFilter{HasTournament: new(true)},
				repository.Pagination{}, false).Return([]*model.Epoch(nil), uint64(0), loadErr).Once()
			if loadErr == nil {
				expectMarkForeclosed(f.repo.prtRepositoryMock, f.app, 100, 1, repository.ForeclosureResult{Ready: tc.ready}, markErr)
			}
			f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, f.app.IApplicationAddress.Hex()).Return(new(uint64(3)), nil)
			failure := errors.New("recovery provider unavailable")
			recovery := &recoveryRepositoryPort{deliveryRepoFake: f.repo, err: failure}
			if tc.cancelRecovery {
				recovery.beforeQuery = cancel
				recovery.err = errors.Join(failure, context.Canceled)
			}
			f.d.repository = recovery
			expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(100))
			observationErr := f.d.observeApplication(ctx, f.app, observerFacts(100))
			err := errors.Join(observationErr, f.d.tick(ctx))
			require.ErrorIs(t, err, failure)
			if tc.cancelRecovery {
				require.ErrorIs(t, err, context.Canceled)
			}
			if loadErr != nil || markErr != nil {
				require.ErrorIs(t, err, storageFailure)
			}
			require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
			f.repo.AssertExpectations(t)
		})
	}
}
