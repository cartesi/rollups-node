// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"context"
	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/contracts/iconsensus"
	"github.com/stretchr/testify/mock"
	"math/big"
	"time"
)

type claimerCreateRepositoryMock struct {
	repository.Repository
	mock.Mock
}

func (m *claimerCreateRepositoryMock) InitializeNodeConfigRaw(ctx context.Context, key string, rawJSON []byte) error {
	args := m.Called(ctx, key, rawJSON)
	return args.Error(0)
}

func (m *claimerCreateRepositoryMock) SaveNodeConfigRaw(
	ctx context.Context,
	key string,
	rawJSON []byte,
) error {
	args := m.Called(ctx, key, rawJSON)
	return args.Error(0)
}

func (m *claimerCreateRepositoryMock) LoadNodeConfigRaw(ctx context.Context, key string) (
	rawJSON []byte,
	createdAt, updatedAt time.Time,
	err error,
) {
	args := m.Called(ctx, key)
	raw, _ := args.Get(0).([]byte)
	return raw, args.Get(1).(time.Time), args.Get(2).(time.Time), args.Error(3)
}

type claimerBlockchainMock struct {
	mock.Mock
}

func (m *claimerBlockchainMock) getDefaultBlockNumber(ctx context.Context) (*big.Int, error) {
	args := m.Called(ctx)
	return args.Get(0).(*big.Int),
		args.Error(1)
}

func makeClaimStatus(status uint8, epoch *model.Epoch, stagedAtBlock uint64) iconsensus.IConsensusClaim {
	claim := iconsensus.IConsensusClaim{Status: status}
	if epoch.TxBufferDataBlock != nil {
		claim.StagedOutputsMerkleRoot = *epoch.TxBufferDataBlock
	}
	if stagedAtBlock != 0 {
		claim.StagingBlockNumber = new(big.Int).SetUint64(stagedAtBlock)
	}
	return claim
}

func (m *claimerCreateRepositoryMock) RegisterSubmitter(
	ctx context.Context, key string, requested config.PersistentSubmitterConfig,
) (config.PersistentSubmitterConfig, error) {
	args := m.Called(ctx, key, requested)
	return args.Get(0).(config.PersistentSubmitterConfig), args.Error(1)
}
