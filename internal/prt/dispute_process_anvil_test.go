// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package prt

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func registerAnvilProcessApp(
	ctx context.Context, t *testing.T, repo repository.Repository, f *deliveryFixture,
	chainID uint64, signer common.Address,
) {
	t.Helper()
	_, err := repo.RegisterObserver(ctx, "evm-reader", config.PersistentChainConfig{
		DefaultBlock: model.DefaultBlock_Finalized, ChainID: chainID,
	})
	require.NoError(t, err)
	_, err = repo.RegisterSubmitter(ctx, PrtConfigKey, config.PersistentSubmitterConfig{
		DefaultBlock: model.DefaultBlock_Finalized, ChainID: chainID, ClaimSubmissionEnabled: true, ResolvedSignerAddress: signer,
	})
	require.NoError(t, err)
	app, epoch := f.app, f.epoch
	// The fixture supplies the Advancer's measured identity before the PRT process starts.
	machineConfig := machine.DefaultConfig(app.TemplateURI)
	machineConfig.RequirePrtMachineIdentity = true
	loaded, err := machine.Load(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), machineConfig)
	require.NoError(t, err)
	identity, err := machine.LoadedIdentity(loaded)
	closeErr := loaded.Close()
	require.NoError(t, err)
	require.NoError(t, closeErr)
	_, err = repo.StoreAdvancerMachineIdentity(ctx, identity)
	require.NoError(t, err)

	app.IInputBoxAddress = common.HexToAddress(os.Getenv("CARTESI_CONTRACTS_INPUT_BOX_ADDRESS"))
	app.IInputBoxBlock, app.LastInputCheckBlock = epoch.LastBlock, epoch.LastBlock
	app.ClaimStagingPeriod = 1
	app.ID, err = repo.CreateApplication(ctx, app, repository.ApplicationCreateOptions{})
	require.NoError(t, err)
	epoch.ApplicationID = app.ID
}

func storeAnvilProcessEpoch(ctx context.Context, t *testing.T, repo repository.Repository, f *deliveryFixture,
	input *model.Input, validity model.StateProof, snapshotURI string,
) {
	t.Helper()
	app, epoch := f.app, f.epoch
	first := epoch.LastBlock
	var inputs []*model.Input
	if input != nil {
		first = input.BlockNumber
		pending := *input
		pending.Status, pending.MachineHash = model.InputCompletionStatus_None, nil
		inputs = []*model.Input{&pending}
	}
	closed := repotest.NewEpochBuilder(app.ID).WithIndex(epoch.Index).WithStatus(model.EpochStatus_Closed).
		WithBlocks(first, epoch.LastBlock).WithInputBounds(epoch.InputIndexLowerBound, epoch.InputIndexUpperBound).Build()
	closed.TournamentAddress = epoch.TournamentAddress
	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{closed: inputs}, epoch.LastBlock))
	boundary := repository.SnapshotBoundary{Position: epoch.InputIndexUpperBound}
	if input != nil {
		boundary.URI = snapshotURI
		require.NoError(t, repo.StoreAdvanceResult(ctx, app.ID, &model.AdvanceResult{
			InputIndex: input.Index, EpochIndex: epoch.Index, Status: input.Status, StateProof: validity,
			PaddingRepetitions: model.InputHashCollectionCapacity, SnapshotURI: &snapshotURI, IsDaveConsensus: true,
		}))
	}
	require.NoError(t, repo.UpdateEpochInputsProcessed(ctx, app.ID, app.Name, epoch.Index, &validity, boundary))
	durable, err := repo.GetEpoch(ctx, app.Name, epoch.Index)
	require.NoError(t, err)
	durable.Commitment, durable.CommitmentProof = epoch.Commitment, epoch.CommitmentProof
	durable.CalculatedOutputsRoot = durable.TxBufferDataBlock
	require.NoError(t, repo.StoreClaimAndProofs(ctx, durable, nil))
}

func restartAtAnvilLeaf(
	ctx context.Context, t *testing.T, client *ethclient.Client, recorded *anvilDisputeRepository,
	repo repository.Repository, dsn, signingKey string, signer, child common.Address, pair itournament.MatchId,
) *types.Transaction {
	t.Helper()
	storeAnvilLeafOpening(ctx, t, recorded, repo, pair.CommitmentOne)
	adapter, err := NewITournamentAdapter(child, client)
	require.NoError(t, err)
	opts := &bind.CallOpts{Context: ctx}
	local, err := adapter.CommitmentStanding(opts, pair.CommitmentOne)
	require.NoError(t, err)
	peer, err := adapter.CommitmentStanding(opts, pair.CommitmentTwo)
	require.NoError(t, err)
	require.Greater(t, local.ClockDeadline, peer.ClockDeadline+1)
	anvilDisputeMineTo(ctx, t, client, peer.ClockDeadline)
	protected := txsender.ProtectedClient{Client: client}
	finalized, err := protected.Header(ctx, "finalized")
	require.NoError(t, err)
	latest := anvilDisputeHead(ctx, t, client)
	require.Less(t, finalized.Number.Uint64(), latest.Number)
	opts.BlockHash = latest.Hash
	view, err := adapter.MatchSnapshot(opts, pair.CommitmentOne, pair.CommitmentTwo)
	require.NoError(t, err)
	require.Equal(t, model.MatchPhaseSealed, view.Phase)
	require.NoError(t, client.Client().CallContext(ctx, nil, "evm_setAutomine", false))
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, client.Client().CallContext(cleanup, nil, "evm_setAutomine", true))
	})
	nonce, err := client.NonceAt(ctx, signer, nil)
	require.NoError(t, err)
	abi, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	method := abi.Methods["winMatchByTimeout"].ID
	started := time.Now()
	first, firstLog := startAnvilPRTProcess(ctx, t, dsn, signingKey, "before-restart", t.TempDir())
	prior := waitForAnvilProcessMove(ctx, t, client, firstLog, child, method)
	require.Equal(t, nonce, prior.Nonce())
	require.NoError(t, first.Process.Kill())
	require.Error(t, first.Wait(), "the fixture must terminate the old PRT process before starting a new one")
	t.Logf("before restart pid=%d nonce=%d opening_block=%d expiry=%d", first.Process.Pid, nonce, peer.ClockDeadline, local.ClockDeadline)

	restarted, newLog := startAnvilPRTProcess(ctx, t, dsn, signingKey, "after-restart", t.TempDir())
	t.Logf("restarted PRT pid=%d after %s", restarted.Process.Pid, time.Since(started).Round(time.Millisecond))
	replacement := waitForAnvilProcessMove(ctx, t, client, newLog, child, method)
	require.Equal(t, nonce, replacement.Nonce(), "the fresh PRT process must recheck the held signer nonce")
	require.NoError(t, client.Client().CallContext(ctx, nil, "evm_mine"))
	receipt := anvilDisputeMined(ctx, t, client, replacement)
	require.GreaterOrEqual(t, receipt.BlockNumber.Uint64(), peer.ClockDeadline)
	require.Less(t, receipt.BlockNumber.Uint64(), local.ClockDeadline)
	opts.BlockHash = anvilDisputeHead(ctx, t, client).Hash
	view, err = adapter.MatchSnapshot(opts, pair.CommitmentOne, pair.CommitmentTwo)
	require.NoError(t, err)
	require.Equal(t, model.MatchPhaseUninitialized, view.Phase)
	require.NoError(t, restarted.Process.Signal(os.Interrupt))
	require.NoError(t, restarted.Wait())
	contents, err := os.ReadFile(newLog)
	require.NoError(t, err)
	require.NotContains(t, string(contents), "phase=snapshot_load",
		"the first timeout must use the opening from PostgreSQL without loading a snapshot")
	t.Logf("stored opening sent by fresh pid=%d block=%d nonce=%d method=%x hash=%s",
		restarted.Process.Pid, receipt.BlockNumber.Uint64(), replacement.Nonce(), method, replacement.Hash())
	return replacement
}

func storeAnvilLeafOpening(ctx context.Context, t *testing.T, recorded *anvilDisputeRepository,
	repo repository.Repository, root common.Hash,
) (repository.ChildOpeningKey, repository.ChildOpening) {
	t.Helper()
	var storageKey repository.ChildOpeningKey
	var collection repository.ChildCollection
	recorded.artifactMu.Lock()
	for key, value := range recorded.collections {
		if value.Opening.Root == root {
			storageKey, collection = key, value
			break
		}
	}
	recorded.artifactMu.Unlock()
	opening := collection.Opening
	require.True(t, opening.Valid())
	collection.Opening.Attempt = 0
	collection.ProofSession.ID = uuid.New()
	_, err := repo.StoreChildContinuousCollection(ctx, storageKey, collection)
	require.NoError(t, err)
	stored, err := repo.GetChildOpening(ctx, storageKey)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Positive(t, stored.Attempt)
	// The repository assigns the attempt when it closes the collection.
	opening.Attempt = stored.Attempt
	opening.ProofSession = collection.ProofSession.ID
	require.Equal(t, &opening, stored, "the new process must recover the same verified opening")

	return storageKey, opening
}

func startAnvilPRTProcess(ctx context.Context, t *testing.T, dsn, signingKey, name, snapshots string) (*exec.Cmd, string) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), name+".log")
	log, err := os.Create(logPath)
	require.NoError(t, err)
	defer func() { require.NoError(t, log.Close()) }()
	//nolint:gosec // The operator supplies the locally built test binary through this variable.
	command := exec.CommandContext(ctx, os.Getenv("CARTESI_PRT_RESTART_BINARY"),
		"--telemetry-address", "127.0.0.1:0", "--default-block", "finalized", "--poll-interval", "1",
		"--log-level", "info", "--log-color=false")
	command.Stdout, command.Stderr = log, log
	command.Env = append(os.Environ(), "CARTESI_DATABASE_CONNECTION="+dsn,
		"CARTESI_SNAPSHOTS_DIR="+snapshots, "CARTESI_FEATURE_CLAIM_SUBMISSION_ENABLED=true",
		"CARTESI_PRT_AUTH_KIND=private_key", "CARTESI_PRT_AUTH_PRIVATE_KEY="+signingKey)
	require.NoError(t, command.Start())
	t.Cleanup(func() {
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
		if t.Failed() {
			contents, err := os.ReadFile(logPath)
			require.NoError(t, err)
			t.Logf("PRT process %s log\n%s", name, contents)
		}
	})
	return command, logPath
}

func waitForAnvilProcessMove(
	ctx context.Context, t *testing.T, client *ethclient.Client, path string, target common.Address, selector []byte,
) *types.Transaction {
	t.Helper()
	var transaction *types.Transaction
	require.Eventually(t, func() bool {
		logs, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		for _, line := range strings.Split(string(logs), "\n") {
			published := strings.Contains(line, "reply=accepted") || strings.Contains(line, "reply=already-known")
			if !strings.Contains(line, "Transaction publication") || !published ||
				!strings.Contains(strings.ToLower(line), "to="+strings.ToLower(target.Hex())) {
				continue
			}
			for _, field := range strings.Fields(line) {
				hash, hasHash := strings.CutPrefix(field, "tx=")
				if !hasHash {
					continue
				}
				tx, pending, err := client.TransactionByHash(ctx, common.HexToHash(hash))
				if err == nil && pending && tx.To() != nil && *tx.To() == target && len(tx.Data()) >= len(selector) &&
					string(tx.Data()[:len(selector)]) == string(selector) {
					transaction = tx
					return true
				}
			}
		}
		return false
	}, 30*time.Second, 100*time.Millisecond, "expected pending move %x for %s", selector, target)
	return transaction
}
