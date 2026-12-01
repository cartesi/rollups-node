// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"math/big"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestPrtChildCollectionSweepsTerminalEpoch(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("child collection needs a test-managed node")
	}
	// Accept an empty epoch for the disabled control before starting the real dispute.
	controlName := prepareDisabledCleanupControl(t)
	f := newCollectionFixture(t, 0, false)
	f.joinLocal()

	repo, err := factory.NewRepositoryFromConnectionString(f.ctx, f.dsn)
	f.r.NoError(err)
	defer repo.Close()
	conn, err := pgx.Connect(f.ctx, f.dsn)
	f.r.NoError(err)
	defer conn.Close(f.ctx)

	cycle, err := model.Uint256FromBig(f.child.descriptor.BaseCycle)
	f.r.NoError(err)
	key := repository.ChildOpeningKey{ApplicationID: f.app.ID, EpochIndex: collectionEpoch, BaseCycle: cycle}
	saved, err := repo.GetPublishedChild(f.ctx, key, repository.PublishedChildQuery{JoinProof: true})
	f.r.NoError(err)
	f.r.NotNil(saved)
	f.r.Equal(f.local, saved.Opening.Root)
	f.r.Greater(len(saved.Chunks), 128, "the terminal collection must span multiple sweep statements")
	removeLimit := f.limitSweepDeleteStatements(conn)
	defer removeLimit()

	control, err := repo.GetApplication(f.ctx, controlName)
	f.r.NoError(err)
	f.r.NotNil(control)
	f.r.False(control.Enabled)
	disabled := repository.ChildOpeningKey{ApplicationID: control.ID, EpochIndex: 0, BaseCycle: cycle}
	f.seedDisabledCleanupControl(conn, disabled.ApplicationID, key, len(saved.Chunks))

	// The sole child commitment wins at its natural close. The node's
	// propagation and the successor seal establish the real terminal epoch.
	f.requireCollectionAccepted(repo)
	f.waitForChunkSweep(conn, key)
	opening, err := repo.GetChildOpening(f.ctx, key)
	f.r.NoError(err)
	f.r.Equal(&saved.Opening, opening)
	remaining, err := countCleanupChunks(f.ctx, conn, disabled)
	f.r.NoError(err)
	f.r.Equal(len(saved.Chunks), remaining, "a completed sweep must leave the disabled application intact")

	// Seed the real successor epoch with control material at the same position.
	// A second child dispute is unnecessary for checking the sweep predicate.
	live := key
	live.EpochIndex++
	collection := repository.ChildCollection{Opening: saved.Opening, Chunks: slices.Clone(saved.Chunks)}
	collection.Opening.Attempt = 0
	collector := repository.ChildSession{ID: uuid.New(), Runtime: saved.Opening.Runtime}
	collection.Sessions = []repository.ChildSession{collector}
	collection.ProofSession = repository.ChildSession{ID: uuid.New()}
	for i := range collection.Chunks {
		collection.Chunks[i].Session = collector.ID
	}
	f.r.Len(saved.JoinProof, len(collection.JoinProof)*common.HashLength)
	for i := range collection.JoinProof {
		start := i * common.HashLength
		collection.JoinProof[i] = common.Hash(saved.JoinProof[start : start+common.HashLength])
	}
	_, err = repo.StoreChildContinuousCollection(f.ctx, live, collection)
	f.r.NoError(err)
	_, err = runCLI(f.ctx, "app", "status", controlName, "enabled", "--yes")
	f.r.NoError(err)
	f.waitForChunkSweep(conn, disabled)
	retained, err := repo.GetPublishedChild(f.ctx, live, repository.PublishedChildQuery{})
	f.r.NoError(err)
	f.r.NotNil(retained)
	f.r.Equal(saved.Opening, retained.Opening)
	f.r.Len(retained.Chunks, len(saved.Chunks), "a sweep must preserve chunks of the live successor")
	for i, chunk := range saved.Chunks {
		f.r.Equal(chunk.Index, retained.Chunks[i].Index)
		f.r.Equal(chunk.SpanRoot, retained.Chunks[i].SpanRoot)
		f.r.True(bytes.Equal(chunk.Periods, retained.Chunks[i].Periods), "live chunk %d changed", chunk.Index)
	}
	untouched, err := repo.GetChildOpening(f.ctx, disabled)
	f.r.NoError(err)
	f.r.Equal(&saved.Opening, untouched, "reenabling permits chunk cleanup and preserves the header")

	// This direct repository call tests a late close with arguments captured
	// while the disputed epoch was live. Stop the node so a later sweep cannot hide a write.
	stopCollectionNode(t)
	_, err = repo.StoreChildContinuousCollection(f.ctx, key, collection)
	f.r.ErrorIs(err, repository.ErrChildEpochTerminal)
	headers, chunks := f.countStored()
	f.r.Equal(1, headers)
	f.r.Zero(chunks, "the refused close must leave the swept chunks absent")
}

func prepareDisabledCleanupControl(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	name := uniqueAppName("prt-cleanup-control")
	path := envOrDefault("CARTESI_TEST_REPORT_ECHO_DAPP_PATH", "applications/report-echo-dapp")
	_, err := deployApplication(ctx, name, path, prtFlag, claimStagingPeriodFlag, "5", terminalFixtureSaltFlag, uniqueSalt())
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		require.NoError(t, disableApplication(ctx, name))
		require.NoError(t, removeApplication(ctx, name))
	})
	r := require.New(t)
	finalizePrtEpoch(ctx, t, r, client, name, 0)
	// Wait for the control's next root join before mining blocks for the disputed application.
	waitForTournamentAndCommitment(ctx, t, r, name, 1)
	r.NoError(disableApplication(ctx, name))
	return name
}

func (f *collectionFixture) requireCollectionAccepted(repo repository.Repository) {
	f.t.Helper()
	epoch, err := repo.GetEpoch(f.ctx, f.name, collectionEpoch)
	f.r.NoError(err)
	f.r.NotNil(epoch)
	f.r.NotNil(epoch.Commitment)
	f.r.NotNil(epoch.TxBufferDataBlock)
	tx, returned := f.waitNodeTx(f.root, "winInnerTournament", nil, f.child.closes(), 15*time.Minute)
	f.r.GreaterOrEqual(returned.BlockNumber.Uint64(), f.child.closes())
	const selectorBytes, wordBytes = 4, 32
	f.r.Len(tx.Data(), selectorBytes+3*wordBytes)
	f.r.Equal(f.child.address, common.BytesToAddress(tx.Data()[selectorBytes:selectorBytes+wordBytes]))
	f.r.Equal(*epoch.Commitment, crypto.Keccak256Hash(tx.Data()[selectorBytes+wordBytes:]))

	ctx, cancel := context.WithTimeout(f.ctx, claimAcceptedTimeout)
	defer cancel()
	accepted, err := waitForEpochStatus(ctx, f.t, f.name, collectionEpoch, model.EpochStatus_ClaimAccepted)
	f.r.NoError(err)
	f.r.NotNil(accepted.AcceptedTransactionHash)
	receipt, err := f.client.TransactionReceipt(f.ctx, *accepted.AcceptedTransactionHash)
	f.r.NoError(err)
	f.r.EqualValues(types.ReceiptStatusSuccessful, receipt.Status)
	f.r.Greater(receipt.BlockNumber.Uint64(), returned.BlockNumber.Uint64())
	standing, err := f.root.adapter.Standing(&bind.CallOpts{Context: f.ctx, BlockHash: receipt.BlockHash})
	f.r.NoError(err)
	f.r.Equal(model.TournamentStandingRootWinner, standing.State)
	f.r.Equal(*epoch.Commitment, standing.Candidate)
	f.r.Equal(f.final, standing.FinalState)

	consensus, err := idaveconsensus.NewIDaveConsensus(f.app.IConsensusAddress, f.client)
	f.r.NoError(err)
	for _, entry := range receipt.Logs {
		if entry.Address != f.app.IConsensusAddress {
			continue
		}
		seal, err := consensus.ParseEpochSealed(*entry)
		if err == nil {
			f.r.Equal(big.NewInt(collectionEpoch+1), seal.EpochNumber)
			f.r.Equal(f.final, common.Hash(seal.InitialMachineStateHash))
			f.r.Equal(*epoch.TxBufferDataBlock, common.Hash(seal.OutputsMerkleRoot))
			return
		}
	}
	f.t.Fatal("acceptance receipt must contain the successor seal")
}

// The control epoch was accepted before the test began. Seed its former
// material by SQL because the closing API refuses a terminal epoch.
func (f *collectionFixture) seedDisabledCleanupControl(conn *pgx.Conn, id int64, source repository.ChildOpeningKey, chunks int) {
	f.t.Helper()
	tx, err := conn.Begin(f.ctx)
	f.r.NoError(err)
	defer func() { _ = tx.Rollback(f.ctx) }()
	args := []any{id, source.ApplicationID, strconv.FormatUint(source.EpochIndex, 10), source.BaseCycle.ToBig().String()}
	const sourceKey = ` WHERE h.application_id=$2 AND h.epoch_index=$3::text::uint64 AND h.base_cycle=$4::text::uint256`
	attempt, err := tx.Exec(f.ctx, `
		INSERT INTO prt_child_attempt (application_id,epoch_index,base_cycle,attempt,initial_hash,final_state_hash,mode)
		SELECT $1,0,h.base_cycle,h.attempt,h.initial_hash,h.final_state_hash,a.mode
		FROM prt_child_opening h JOIN prt_child_attempt a USING (application_id,epoch_index,base_cycle,attempt)`+sourceKey, args...)
	f.r.NoError(err)
	f.r.EqualValues(1, attempt.RowsAffected())
	sessions, err := tx.Exec(f.ctx, `
		INSERT INTO prt_child_session (application_id,epoch_index,base_cycle,attempt,session,server_sha256,pristine_hash,library_version)
		SELECT $1,0,h.base_cycle,h.attempt,s.session,s.server_sha256,s.pristine_hash,s.library_version
		FROM prt_child_opening h JOIN prt_child_session s USING (application_id,epoch_index,base_cycle,attempt)`+sourceKey, args...)
	f.r.NoError(err)
	f.r.Positive(sessions.RowsAffected(), "the disabled opening must retain its source session rows")
	header, err := tx.Exec(f.ctx, `
		INSERT INTO prt_child_opening (
			application_id,epoch_index,base_cycle,attempt,root,left_node,right_node,
			initial_hash,final_state_hash,server_sha256,pristine_hash,library_version)
		SELECT $1,0,h.base_cycle,h.attempt,h.root,h.left_node,h.right_node,
			h.initial_hash,h.final_state_hash,h.server_sha256,h.pristine_hash,h.library_version
		FROM prt_child_opening h`+sourceKey, args...)
	f.r.NoError(err)
	f.r.EqualValues(1, header.RowsAffected())
	copied, err := tx.Exec(f.ctx, `
		INSERT INTO prt_child_period_chunk
		    (application_id,epoch_index,base_cycle,attempt,session,chunk_index,periods,span_root,end_state_hash)
		SELECT $1,0,h.base_cycle,h.attempt,c.session,c.chunk_index,c.periods,c.span_root,c.end_state_hash
		FROM prt_child_opening h JOIN prt_child_period_chunk c USING (application_id,epoch_index,base_cycle,attempt)`+sourceKey, args...)
	f.r.NoError(err)
	f.r.EqualValues(chunks, copied.RowsAffected())
	f.r.NoError(tx.Commit(f.ctx))
}

// Apply the documented row limit to the node's real DELETE statements. Remove
// the guard before fixture cleanup, where app remove can cascade a full epoch.
func (f *collectionFixture) limitSweepDeleteStatements(conn *pgx.Conn) func() {
	f.t.Helper()
	_, err := conn.Exec(f.ctx, `
		CREATE FUNCTION test_check_sweep_batch_size() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF (SELECT count(*) FROM removed_chunks) > 128 THEN
				RAISE EXCEPTION 'child chunk sweep exceeded 128 rows';
			END IF;
			RETURN NULL;
		END;
		$$;
		CREATE TRIGGER test_check_sweep_batch_size AFTER DELETE ON prt_child_period_chunk
			REFERENCING OLD TABLE AS removed_chunks
			FOR EACH STATEMENT EXECUTE FUNCTION test_check_sweep_batch_size();
	`)
	f.r.NoError(err)
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := conn.Exec(ctx, `DROP TRIGGER test_check_sweep_batch_size ON prt_child_period_chunk;
			DROP FUNCTION test_check_sweep_batch_size();`)
		f.r.NoError(err)
	}
}

func (f *collectionFixture) waitForChunkSweep(conn *pgx.Conn, key repository.ChildOpeningKey) {
	f.t.Helper()
	f.poll("sweep of terminal child chunks", time.Minute, func() (bool, error) {
		n, err := countCleanupChunks(f.ctx, conn, key)
		return n == 0, err
	})
}

func countCleanupChunks(ctx context.Context, conn *pgx.Conn, key repository.ChildOpeningKey) (int, error) {
	var n int
	err := conn.QueryRow(ctx, `SELECT count(*) FROM prt_child_period_chunk
		WHERE application_id=$1 AND epoch_index=$2::text::uint64 AND base_cycle=$3::text::uint256`,
		key.ApplicationID, strconv.FormatUint(key.EpochIndex, 10), key.BaseCycle.ToBig().String()).Scan(&n)
	return n, err
}
