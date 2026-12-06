// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/test/tooling/db"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func newRootSampleFixture(t *testing.T, rootStep uint64) (*PostgresRepository, *model.Application, repository.RootSampleKey) {
	t.Helper()
	endpoint, err := db.GetTestDatabaseEndpoint()
	if err != nil {
		t.Skip(err)
	}
	require.NoError(t, db.SetupTestPostgres(endpoint))
	raw, err := NewPostgresRepository(t.Context(), endpoint, 1, 0)
	require.NoError(t, err)
	t.Cleanup(raw.Close)
	r := raw.(*PostgresRepository)
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).
		WithPRTRootLog2Step(rootStep).Create(t.Context(), t, r)
	epoch := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Closed).
		WithBlocks(0, 9).WithInputBounds(0, 1).Build()
	input := repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()
	require.NoError(t, r.CreateEpochsAndInputs(t.Context(), app, map[*model.Epoch][]*model.Input{epoch: {input}}, 10))
	return r, app, repository.RootSampleKey{ApplicationID: app.ID, EpochIndex: epoch.Index, InputIndex: input.Index}
}

func TestStoreRootSampleChecksReturningAndPreservesWinner(t *testing.T) {
	r, _, key := newRootSampleFixture(t, repotest.CanonicalPRTRootLog2Step)
	ctx := t.Context()
	payload := bytes.Repeat([]byte{0x16}, 2048)
	other := bytes.Repeat([]byte{0x22}, 2048)
	// The schema accepts 4 KiB for another step. This application requires 2 KiB.
	_, err := r.StoreRootSample(ctx, key, make([]byte, 4096))
	require.ErrorContains(t, err, "invalid root entry sample shape")
	empty, err := r.GetRootSample(ctx, key)
	require.NoError(t, err)
	require.Nil(t, empty)
	receipt, err := r.StoreRootSample(ctx, key, payload)
	require.NoError(t, err)
	require.Equal(t, repository.DisputeArtifactReceipt{Digest: sha256.Sum256(payload), Inserted: true}, receipt)
	receipt, err = r.StoreRootSample(ctx, key, payload)
	require.NoError(t, err)
	require.Equal(t, repository.DisputeArtifactReceipt{Digest: sha256.Sum256(payload)}, receipt)
	_, err = r.StoreRootSample(ctx, key, other)
	require.ErrorIs(t, err, repository.ErrDisputeArtifactOccupied)
	stored, err := r.GetRootSample(ctx, key)
	require.NoError(t, err)
	require.Equal(t, payload, stored)
	gotDigest, err := r.RootSampleDigest(ctx, key)
	require.NoError(t, err)
	require.Equal(t, new(sha256.Sum256(payload)), gotDigest)

	_, err = r.db.Exec(ctx, `
		CREATE OR REPLACE FUNCTION change_sample_on_insert() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			NEW.payload := set_byte(NEW.payload, 0, 1);
			RETURN NEW;
		END $$;
		CREATE TRIGGER change_sample_on_insert BEFORE INSERT ON prt_root_entry_samples
		FOR EACH ROW EXECUTE FUNCTION change_sample_on_insert()`)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := r.db.Exec(cleanupCtx, "DROP FUNCTION change_sample_on_insert() CASCADE")
		require.NoError(t, err)
	})
	key.BundleIndex++
	_, err = r.StoreRootSample(ctx, key, payload)
	require.ErrorIs(t, err, repository.ErrDisputeArtifactTransport)
	stored, err = r.GetRootSample(ctx, key)
	require.NoError(t, err)
	require.Nil(t, stored, "the ROW and digest comparison must take place before COMMIT")
}

func TestStoreRootSampleRejectsTerminalEpoch(t *testing.T) {
	r, app, key := newRootSampleFixture(t, repotest.CanonicalPRTRootLog2Step)
	ctx := t.Context()
	payload := bytes.Repeat([]byte{0x16}, 2048)
	_, err := r.StoreRootSample(ctx, key, payload)
	require.NoError(t, err)
	computeProgressPRTEpoch(t, r, app.ID, key.EpochIndex)
	tag, err := r.db.Exec(ctx, "UPDATE epoch SET status='CLAIM_NO_WINNER' WHERE application_id=$1 AND index=$2::text::uint64",
		app.ID, unsignedText(key.EpochIndex))
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())

	_, err = r.StoreRootSample(ctx, key, payload)
	require.ErrorIs(t, err, repository.ErrDisputeArtifactEpochTerminal)
	key.BundleIndex++
	_, err = r.StoreRootSample(ctx, key, payload)
	require.ErrorIs(t, err, repository.ErrDisputeArtifactEpochTerminal)
	stored, err := r.GetRootSample(ctx, key)
	require.NoError(t, err)
	require.Nil(t, stored)
}

// The statement locks the epoch at execution and reads the committed status
// after the wait.
func TestStoreRootSampleRereadsEpochAfterLockWait(t *testing.T) {
	r, app, key := newRootSampleFixture(t, repotest.CanonicalPRTRootLog2Step)
	ctx := t.Context()
	computeProgressPRTEpoch(t, r, app.ID, key.EpochIndex)
	holder, err := r.db.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(holder)
	var holderPID uint32
	require.NoError(t, holder.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&holderPID))
	_, err = holder.Exec(ctx, "UPDATE epoch SET status='CLAIM_NO_WINNER' WHERE application_id=$1 AND index=$2::text::uint64",
		app.ID, unsignedText(key.EpochIndex))
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		_, err := r.StoreRootSample(ctx, key, bytes.Repeat([]byte{0x16}, 2048))
		done <- err
	}()
	// The writer's lock_timeout is 2 s. Commit as soon as it waits.
	waitForLockWait(t, r.db, "FOR SHARE OF e", holderPID)
	require.NoError(t, holder.Commit(ctx))
	require.ErrorIs(t, <-done, repository.ErrDisputeArtifactEpochTerminal)
	stored, err := r.GetRootSample(ctx, key)
	require.NoError(t, err)
	require.Nil(t, stored)
}

func disputeOperatorBlock(t *testing.T, title string) string {
	t.Helper()
	path := filepath.Join("..", "..", "..", "docs", "prt-dispute-store-operations.md")
	doc, err := os.ReadFile(path)
	require.NoError(t, err)
	_, section, ok := strings.Cut("\n"+string(doc), "\n"+title+"\n")
	require.True(t, ok, "runbook section %q", title)
	section, _, _ = strings.Cut(section, "\n## ")
	_, body, ok := strings.Cut(section, "```sql\n")
	require.True(t, ok, "runbook block %q", title)
	block, _, ok := strings.Cut(body, "```")
	require.True(t, ok, "end of runbook block %q", title)
	return block
}

func TestDisputeOperatorRootSampleBlock(t *testing.T) {
	r, app, key := newRootSampleFixture(t, repotest.CanonicalPRTRootLog2Step)
	ctx := t.Context()
	endpoint, err := db.GetTestDatabaseEndpoint()
	require.NoError(t, err)
	payload := bytes.Repeat([]byte{0x16}, 2048)
	_, err = r.StoreRootSample(ctx, key, payload)
	require.NoError(t, err)
	neighbor := key
	neighbor.BundleIndex++
	_, err = r.StoreRootSample(ctx, neighbor, payload)
	require.NoError(t, err)
	_, err = r.db.Exec(ctx, `
		CREATE ROLE prt_sample_operator;
		GRANT SELECT (id, iapplication_address) ON application TO prt_sample_operator;
		GRANT SELECT ON epoch, prt_root_entry_samples TO prt_sample_operator;
		GRANT UPDATE (updated_at) ON epoch TO prt_sample_operator;
		GRANT UPDATE (bundle_index), DELETE ON prt_root_entry_samples TO prt_sample_operator;`)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := r.db.Exec(cleanupCtx, "DROP OWNED BY prt_sample_operator; DROP ROLE prt_sample_operator;")
		require.NoError(t, err)
	})
	script := filepath.Join(t.TempDir(), "root-sample.sql")
	require.NoError(t, os.WriteFile(script, []byte(disputeOperatorBlock(t, "## Wrong root entry sample")), 0o600))
	digest := fmt.Sprintf("%x", sha256.Sum256(payload))
	run := func(address, expectedDigest, destination string) ([]byte, error) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "psql", "-X", endpoint, "-f", script,
			"-v", "operator_role=prt_sample_operator",
			"-v", fmt.Sprintf("app_id=%d", app.ID),
			"-v", "app_address="+address,
			"-v", fmt.Sprintf("epoch_index=%d", key.EpochIndex),
			"-v", fmt.Sprintf("input_index=%d", key.InputIndex),
			"-v", fmt.Sprintf("bundle_index=%d", key.BundleIndex),
			"-v", "observed_sha256="+expectedDigest,
			"-v", "backup_file="+destination)
		return cmd.CombinedOutput()
	}
	address := app.IApplicationAddress.Hex()
	badPath := filepath.Join(t.TempDir(), "guard.csv")
	_, err = run(address, strings.Repeat("0", 64), badPath)
	require.Error(t, err)
	require.NoFileExists(t, badPath)
	_, err = run("0x0000000000000000000000000000000000000000", digest, badPath)
	require.Error(t, err)
	require.NoFileExists(t, badPath)
	require.NoError(t, os.WriteFile(badPath, []byte("preserve"), 0o600))
	_, err = run(address, digest, badPath)
	require.Error(t, err)
	actual, err := os.ReadFile(badPath)
	require.NoError(t, err)
	require.Equal(t, "preserve", string(actual))

	backup := filepath.Join(t.TempDir(), "sample.csv")
	out, err := run(address, digest, backup)
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "Committed exact guarded deletion.")
	saved, err := os.ReadFile(backup)
	require.NoError(t, err)
	require.Len(t, strings.Split(strings.TrimSpace(string(saved)), "\n"), 2)
	require.Contains(t, string(saved), fmt.Sprintf("%x", payload))
	stored, err := r.GetRootSample(ctx, key)
	require.NoError(t, err)
	require.Nil(t, stored)
	stored, err = r.GetRootSample(ctx, neighbor)
	require.NoError(t, err)
	require.Equal(t, payload, stored)
}

func TestDisputeReadErrorIdentifiesCurrentIndexAndToast(t *testing.T) {
	r, _, _ := newRootSampleFixture(t, repotest.CanonicalPRTRootLog2Step)
	ctx := t.Context()
	for _, fixture := range []struct {
		relation, parent, kind, code string
	}{
		{"prt_root_entry_samples_pkey", "", "i", "XX002"},
		{"prt_root_entry_samples", "", "r", "58P01"},
		{"prt_root_entry_samples", "public.prt_root_entry_samples", "t", "XX001"},
	} {
		t.Run(fixture.kind, func(t *testing.T) {
			const query = `SELECT pg_relation_filepath(c.oid)
				FROM pg_class base JOIN pg_class c ON c.oid = CASE WHEN $2 THEN base.reltoastrelid ELSE base.oid END
				WHERE base.oid=$1::text::regclass`
			var path string
			require.NoError(t, r.db.QueryRow(ctx, query, fixture.relation, fixture.parent != "").Scan(&path))
			incident := &pgconn.PgError{Code: fixture.code, Message: fmt.Sprintf("could not read block 4 in file %q", path+"_vm.1")}
			got := identifyDisputeRelation(ctx, r.db, incident)
			var relation *repository.DisputeRelationReadError
			require.ErrorAs(t, got, &relation)
			require.ErrorIs(t, got, incident)
			require.Equal(t, fixture.kind, relation.Kind)
			require.Equal(t, fixture.parent, relation.Owner)
			if fixture.parent == "" {
				require.Equal(t, "public."+fixture.relation, relation.Name)
			} else {
				require.Contains(t, relation.Name, "pg_toast.pg_toast_")
			}
			// A live filenode under an obsolete database path is inconclusive.
			parts := strings.Split(path, "/")
			require.Len(t, parts, 3)
			incident.Message = fmt.Sprintf("could not read block 4 in file %q", "base/0/"+parts[2])
			require.Same(t, incident, identifyDisputeRelation(ctx, r.db, incident))
		})
	}
}
