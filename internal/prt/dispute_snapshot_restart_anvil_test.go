// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package prt

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestAnvilPRTDefendsAfterRestartWithVerifiedSnapshot(t *testing.T) {
	anvilDefendTrueRoot(t, anvilWrongSnapshotRestart)
}

func requireAnvilRestartRejectsForeignSnapshot(
	ctx context.Context, t *testing.T, chain *anvilDefenseChain, repo repository.Repository,
	dsn, snapshots string, app *model.Application, child common.Address, key repository.ChildOpeningKey,
	opening repository.ChildOpening, pair itournament.MatchId,
) {
	t.Helper()
	const position = 1
	ref, err := repo.SnapshotAtOrBefore(ctx, app.ID, position, position)
	require.NoError(t, err)
	require.NotNil(t, ref)
	canonicalInput, err := repo.GetInput(ctx, app.Name, position-1)
	require.NoError(t, err)
	require.NotNil(t, canonicalInput)
	require.NotNil(t, canonicalInput.MachineHash)
	require.Equal(t, ref.MachineHash, *canonicalInput.MachineHash)
	foreign, foreignRoot := storeForeignAnvilSnapshot(ctx, t, repo, app, *ref)

	client := chain.client
	head := anvilDisputeHead(ctx, t, client)
	anvilDisputeMineTo(ctx, t, client, head.Number+4)
	head = anvilDisputeHead(ctx, t, client)
	leaf, err := NewITournamentAdapter(child, client)
	require.NoError(t, err)
	opts := &bind.CallOpts{Context: ctx, BlockHash: head.Hash}
	before, err := leaf.MatchSnapshot(opts, pair.CommitmentOne, pair.CommitmentTwo)
	require.NoError(t, err)
	require.Equal(t, model.MatchPhaseSealed, before.Phase)
	ours, err := leaf.CommitmentStanding(opts, pair.CommitmentOne)
	require.NoError(t, err)
	peer, err := leaf.CommitmentStanding(opts, pair.CommitmentTwo)
	require.NoError(t, err)
	require.True(t, ours.ClockRunning && peer.ClockRunning)
	deadline := min(ours.ClockDeadline, peer.ClockDeadline)
	// The defaults reserve two blocks for proof preparation and three for publication.
	require.True(t, canIncludeBefore(head.Number, 5, deadline), "keep the proof path available")
	nonce, err := client.PendingNonceAt(ctx, chain.signer.From)
	require.NoError(t, err)
	require.NoError(t, client.Client().CallContext(ctx, nil, "evm_setAutomine", false))
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, client.Client().CallContext(cleanup, nil, "evm_setAutomine", true))
	})

	bad, badLog := startAnvilPRTProcess(ctx, t, dsn, chain.key, "foreign-snapshot", foreign)
	require.Eventually(t, func() bool {
		log, readErr := os.ReadFile(badLog)
		return readErr == nil && bytes.Contains(log, []byte("condition=prt_replay_failed"))
	}, 30*time.Second, 100*time.Millisecond, "the restarted process must attempt the leaf proof")
	require.NoError(t, bad.Process.Signal(os.Interrupt))
	require.NoError(t, bad.Wait())
	refusal, err := os.ReadFile(badLog)
	require.NoError(t, err)
	require.Contains(t, string(refusal), "Snapshot machine root differs from its registered root")
	require.Contains(t, string(refusal), "expected_machine_root="+ref.MachineHash.Hex())
	require.Contains(t, string(refusal), "observed_machine_root="+foreignRoot.Hex())
	require.NotContains(t, string(refusal), "Transaction publication", "a wrong starting state cannot authorize a POST")
	pending, err := client.PendingNonceAt(ctx, chain.signer.From)
	require.NoError(t, err)
	require.Equal(t, nonce, pending)
	afterRefusal := anvilDisputeHead(ctx, t, client)
	current, err := leaf.MatchSnapshot(&bind.CallOpts{Context: ctx, BlockHash: afterRefusal.Hash}, pair.CommitmentOne, pair.CommitmentTwo)
	require.NoError(t, err)
	require.Equal(t, before.Phase, current.Phase)
	saved, err := repo.GetChildOpening(ctx, key)
	require.NoError(t, err)
	require.Equal(t, &opening, saved)
	boundary, err := repo.SnapshotAtOrBefore(ctx, app.ID, position, position)
	require.NoError(t, err)
	require.Equal(t, ref, boundary)
	input, err := repo.GetInput(ctx, app.Name, position-1)
	require.NoError(t, err)
	require.Equal(t, canonicalInput, input)

	good, goodLog := startAnvilPRTProcess(ctx, t, dsn, chain.key, "restored-snapshot", snapshots)
	abi, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	method := abi.Methods["winLeafMatch"]
	move := waitForAnvilProcessMove(ctx, t, client, goodLog, child, method.ID)
	require.Equal(t, nonce, move.Nonce())
	args, err := method.Inputs.Unpack(move.Data()[len(method.ID):])
	require.NoError(t, err)
	require.Equal(t, [32]byte(opening.Left), args[1])
	require.Equal(t, [32]byte(opening.Right), args[2])
	encoded, err := method.Inputs.Pack(pair, opening.Left, opening.Right, args[3])
	require.NoError(t, err)
	require.Equal(t, encoded, move.Data()[len(method.ID):])
	require.NoError(t, client.Client().CallContext(ctx, nil, "evm_mine"))
	receipt := anvilDisputeMined(ctx, t, client, move)
	require.Less(t, receipt.BlockNumber.Uint64(), deadline)
	require.NoError(t, good.Process.Signal(os.Interrupt))
	require.NoError(t, good.Wait())
	recoveryLog, err := os.ReadFile(goodLog)
	require.NoError(t, err)
	require.Regexp(t, `phase=snapshot_load[^\n]*source=snapshot boundary_position=1 error=<nil>`, string(recoveryLog))
	saved, err = repo.GetChildOpening(ctx, key)
	require.NoError(t, err)
	require.Equal(t, &opening, saved)
}

func storeForeignAnvilSnapshot(
	ctx context.Context, t *testing.T, repo repository.Repository, app *model.Application, ref repository.SnapshotReference,
) (string, common.Hash) {
	t.Helper()
	template, root := storeDisputeAnvilMachine(t, emulator.ManualYieldReasonAccepted, 1)
	require.NotEqual(t, ref.MachineHash, root)
	source, err := snapshot.OpenVerified(ctx, slog.Default(), app, template, root)
	require.NoError(t, err)
	defer func() { require.NoError(t, source.Close()) }()
	directory := t.TempDir()
	databaseID, err := repo.SnapshotDatabaseID(ctx)
	require.NoError(t, err)
	area, err := snapshot.OpenArea(directory, databaseID, app, true)
	require.NoError(t, err)
	defer func() { require.NoError(t, area.Close()) }()
	uri, err := area.Publish(ctx, ref.Position, source.Store, func(ctx context.Context, path string) error {
		image, err := snapshot.OpenVerified(ctx, slog.Default(), app, path, root)
		if err != nil {
			return err
		}
		return image.Close()
	})
	require.NoError(t, err)
	require.Equal(t, ref.URI, uri)
	return directory, root
}
