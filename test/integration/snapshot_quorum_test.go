// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
)

func (s *EchoQuorumSuite) TestSnapshotRetentionFollowsQuorumWithdrawalRoot() {
	if !isNodeSelfManaged() {
		s.T().Skip("requires control of node process to order the two acceptances")
	}
	s.SetExpectedLogs(s.T(), anvilBlockOutOfRangeAllowlist)
	r := s.Require()
	app := s.deployQuorumEchoApp("quorum-snapshot-retention")
	older := s.prepareQuorumEpochAtInput(app.appName, "older", 0)
	newer := s.prepareQuorumEpochAtInput(app.appName, "newer", 1)
	r.Less(older.LastBlock, newer.LastBlock)
	r.NotEqual(*older.MachineHash, *newer.MachineHash)
	repo, err := factory.NewRepositoryFromConnectionString(s.ctx, os.Getenv("CARTESI_DATABASE_CONNECTION"))
	r.NoError(err)
	defer repo.Close()

	snapshotsDir := os.Getenv("CARTESI_SNAPSHOTS_DIR")
	r.NotEmpty(snapshotsDir)
	if !filepath.IsAbs(snapshotsDir) {
		snapshotsDir = filepath.Join(os.Getenv("CARTESI_TEST_NODE_WORKDIR"), snapshotsDir)
	}
	var imagePaths [2]string
	for _, index := range []uint64{0, 1} {
		input, err := repo.GetInput(s.ctx, app.appName, index)
		r.NoError(err)
		r.NotNil(input.SnapshotURI, "the closed epoch must already have a boundary")
		path := filepath.FromSlash(*input.SnapshotURI)
		r.True(filepath.IsLocal(path))
		imagePaths[index] = filepath.Join(snapshotsDir, path)
		r.FileExists(filepath.Join(imagePaths[index], "config.json"))
	}
	stopSharedNode(s.T())
	defer func() {
		if !isNodeSelfManaged() {
			startSharedNode(s.T())
		}
	}()

	accept := func(epoch *model.Epoch) {
		s.submitQuorumClaim(app, epoch, quorumValidatorIndexA, epoch)
		s.submitQuorumClaim(app, epoch, quorumValidatorIndexB, epoch)
		call := &bind.CallOpts{Context: s.ctx}
		block := new(big.Int).SetUint64(epoch.LastBlock)
		claim, err := app.quorum.GetClaim(call, app.appAddress, block, *epoch.MachineHash)
		r.NoError(err)
		s.minePastBlock(claim.StagingBlockNumber.Uint64() + quorumClaimStagingPeriod)
		key, err := ethutil.MnemonicToPrivateKey(ethutil.FoundryMnemonic, quorumValidatorIndexA)
		r.NoError(err)
		opts, err := bind.NewKeyedTransactorWithChainID(key, s.chainID)
		r.NoError(err)
		opts.Context = s.ctx
		tx, err := app.quorum.AcceptClaim(opts, app.appAddress, block, *epoch.MachineHash)
		r.NoError(err)
		receipt, err := bind.WaitMined(s.ctx, s.client, tx)
		r.NoError(err)
		r.Equal(uint64(1), receipt.Status)
	}

	accept(newer)
	accept(older)
	canonical, err := app.quorum.GetLastFinalizedMachineMerkleRoot(&bind.CallOpts{Context: s.ctx}, app.appAddress)
	r.NoError(err)
	r.Equal(*newer.MachineHash, common.Hash(canonical), "the contract's withdrawal root must remain at the newer block")

	startSharedNode(s.T())
	ctx, cancel := context.WithTimeout(s.ctx, claimAcceptedTimeout)
	defer cancel()
	for _, epoch := range []*model.Epoch{older, newer} {
		_, err := waitForEpochStatus(ctx, s.T(), app.appName, epoch.Index, model.EpochStatus_ClaimAccepted)
		r.NoError(err, "reconcile an externally accepted epoch")
	}
	r.NoError(pollUntil(ctx, time.Second, func() (bool, error) {
		input, err := repo.GetInput(ctx, app.appName, 0)
		if err != nil || input.SnapshotURI != nil {
			return false, err
		}
		_, err = os.Stat(imagePaths[0]) //nolint:gosec // The URI passed filepath.IsLocal under the test snapshot root.
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return false, err
	}), "release the older position and retire its image")
	retained, err := repo.GetInput(s.ctx, app.appName, 1)
	r.NoError(err)
	r.NotNil(retained.SnapshotURI)
	r.Equal(common.Hash(canonical), *retained.MachineHash)
	r.Equal(imagePaths[1], filepath.Join(snapshotsDir, filepath.FromSlash(*retained.SnapshotURI)))
	registered, err := repo.GetApplication(s.ctx, app.appName)
	r.NoError(err)
	r.NotNil(registered)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	runtime, err := snapshot.OpenVerified(s.ctx, logger, registered, imagePaths[1], common.Hash(canonical))
	r.NoError(err, "the retained image must reconstruct to the contract's withdrawal root")
	r.NoError(runtime.Close())
}
