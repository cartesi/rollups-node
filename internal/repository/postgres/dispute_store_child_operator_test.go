// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/test/tooling/db"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestDisputeStoreChildOperatorCommands(t *testing.T) {
	const (
		openedPeriodCase   = "opened period"
		publishedChunkCase = "published chunk"
		joinProofCase      = "join proof"
		attemptColumn      = "attempt"
		baseCycleColumn    = "base_cycle"
	)
	_, err := exec.LookPath("psql")
	require.NoError(t, err)
	for _, test := range []struct {
		name, heading, deleteTable, lockTable, lockColumn string
		inventory                                         bool
	}{
		{openedPeriodCase, "Incorrect opened period", "prt_opened_child_period", "prt_opened_child_period", "period_index", false},
		{publishedChunkCase, "Incorrect published chunk", "prt_child_period_chunk", "prt_child_period_chunk", "chunk_index", false},
		{joinProofCase, "Incorrect siblings before join", "prt_child_attempt", "prt_child_join_proof", baseCycleColumn, true},
		{"collection", "Invalid opening, invalid collection root, or missing proof", "prt_child_attempt", "", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, app, _, key := childCollectionFixture(t)
			ctx := t.Context()
			dsn, err := db.GetTestDatabaseEndpoint()
			require.NoError(t, err)
			dir := t.TempDir()
			sqlFile := filepath.Join(dir, "command.sql")
			statement := disputeOperatorBlock(t, "## "+test.heading)
			require.NoError(t, os.WriteFile(sqlFile, []byte(statement), 0o600))
			role := grantChildOperator(t, r, test.deleteTable, test.lockTable, test.lockColumn, test.inventory)
			collection := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())

			publish := func() (*repository.PublishedChildSnapshot, []byte) {
				t.Helper()
				collection.ProofSession = progressSession()
				require.NoError(t, storeTestChildCollection(ctx, r, key, collection))
				index := uint64(12)
				opening, err := r.GetChildOpening(ctx, key)
				require.NoError(t, err)
				_, err = r.StoreOpenedChildPeriod(ctx, key, *opening, index, make([]byte, 32))
				require.NoError(t, err)
				snapshot, period, err := getPublishedChildPeriod(ctx, r, key, index, repository.PublishedChildQuery{
					JoinProof:            true,
					NeedCollectionDigest: func(*repository.PublishedChildSnapshot) bool { return true },
				})
				require.NoError(t, err)
				require.NoError(t, snapshot.CollectionDigestError)
				return snapshot, period
			}
			snapshot, period := publish()
			attempt := snapshot.Opening.Attempt
			chunkDigest := repository.ChildChunkDigest(snapshot.Chunks[0])
			proofDigest := sha256.Sum256(snapshot.JoinProof)
			periodDigest := sha256.Sum256(period)
			digest := map[string][32]byte{
				openedPeriodCase: periodDigest, publishedChunkCase: chunkDigest,
				joinProofCase: proofDigest, "collection": snapshot.CollectionDigest,
			}[test.name]
			var commandCount int
			run := func(overrides map[string]string, allowAbsentBackup bool, success bool, expected ...string) [][]string {
				t.Helper()
				commandCount++
				backup := filepath.Join(dir, fmt.Sprintf("backup-%d.csv", commandCount))
				variables := map[string]string{
					"backup_file": backup, "operator_role": role,
					"app_id": fmt.Sprint(key.ApplicationID), "app_address": app.IApplicationAddress.Hex(),
					"epoch_index": fmt.Sprint(key.EpochIndex), baseCycleColumn: key.BaseCycle.ToBig().String(),
					attemptColumn:  fmt.Sprint(attempt),
					"period_index": "12", "chunk_index": "0", "observed_sha256": hex.EncodeToString(digest[:]),
					"observed_collection_sha256": hex.EncodeToString(snapshot.CollectionDigest[:]),
				}
				for k, value := range overrides {
					variables[k] = value
				}
				args := []string{"-X", "-d", dsn, "-v", "VERBOSITY=verbose", "-f", sqlFile}
				for k, value := range variables {
					args = append(args, "-v", k+"="+value)
				}
				output, err := exec.CommandContext(ctx, "psql", args...).CombinedOutput()
				if !success {
					require.Error(t, err, "%s", output)
					require.NotContains(t, string(output), "Committed exact guarded")
					for _, text := range expected {
						require.Contains(t, string(output), text)
					}
					if !allowAbsentBackup {
						_, err := os.Stat(backup)
						require.ErrorIs(t, err, os.ErrNotExist)
					}
					return nil
				}
				require.NoError(t, err, "%s", output)
				require.Contains(t, string(output), "Committed exact guarded")
				data, err := os.ReadFile(backup)
				require.NoError(t, err)
				out, err := csv.NewReader(strings.NewReader(string(data))).ReadAll()
				require.NoError(t, err)
				return out
			}

			run(map[string]string{"observed_sha256": strings.Repeat("0", 64)}, false, false)
			run(map[string]string{"app_address": "0x0000000000000000000000000000000000000000"}, false, false)
			run(map[string]string{attemptColumn: fmt.Sprint(attempt + 1)}, false, false)
			run(map[string]string{"backup_file": "|invalid-backup"}, false, false)
			_, err = r.db.Exec(ctx, "DELETE FROM prt_child_join_proof WHERE application_id=$1", key.ApplicationID)
			requireDisputeSchemaError(t, err, "23514", "prt_child_opening_requires_proof")
			if test.name == joinProofCase {
				run(map[string]string{"observed_collection_sha256": strings.Repeat("0", 64)}, false, false)
			}
			if test.name == publishedChunkCase {
				writer, err := r.beginChildWrite(ctx, key)
				require.NoError(t, err)
				defer writer.rollback()
				require.NoError(t, lockChildOpeningAttempt(writer.ctx, writer, key, attempt))
				run(nil, false, false, "55P03")
				writer.rollback()
			}
			rows := run(nil, false, true)
			if test.inventory {
				require.Equal(t, []string{"kind", "data"}, rows[0])
				require.Len(t, rows, 8) // Header, attempt, opening, proof, two chunks, two sessions.
				for i, kind := range []string{attemptColumn, "opening", "proof", "chunk", "chunk", "session", "session"} {
					require.Equal(t, kind, rows[i+1][0])
				}
				stored, err := r.GetChildOpening(ctx, key)
				require.NoError(t, err)
				require.Nil(t, stored)
				newGeneration, _ := publish()
				require.Equal(t, attempt, newGeneration.Opening.Attempt)
				require.Equal(t, snapshot.JoinProof, newGeneration.JoinProof)
				require.NotEqual(t, snapshot.Opening.ProofSession, newGeneration.Opening.ProofSession)
				// The same ordinal and same proof cannot authorize today's
				// removal with yesterday's collection digest.
				run(nil, false, false)
			} else {
				require.Len(t, rows, 2)
				require.Equal(t, []string{"application_id", "epoch_index", baseCycleColumn}, rows[0][:3])
				identity := []string{fmt.Sprint(key.ApplicationID), fmt.Sprint(key.EpochIndex), key.BaseCycle.ToBig().String()}
				require.Equal(t, identity, rows[1][:3])
				index := uint64(12)
				left, leftPeriod, err := getPublishedChildPeriod(ctx, r, key, index, repository.PublishedChildQuery{JoinProof: true})
				require.NoError(t, err)
				require.Equal(t, snapshot.Opening, left.Opening)
				require.Equal(t, snapshot.JoinProof, left.JoinProof)
				if test.name == openedPeriodCase {
					require.Nil(t, leftPeriod)
					require.Equal(t, snapshot.Chunks, left.Chunks)
				} else {
					require.Equal(t, period, leftPeriod)
					require.Equal(t, snapshot.Chunks[1:], left.Chunks)
				}
			}
		})
	}
}

func grantChildOperator(t *testing.T, r *PostgresRepository, table, lockTable, lockColumn string, inventory bool) string {
	t.Helper()
	ctx := t.Context()
	role := "prt_store_op_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	var database string
	require.NoError(t, r.db.QueryRow(ctx, "SELECT current_database()").Scan(&database))
	database = fmt.Sprintf("%q", database)
	_, err := r.db.Exec(ctx, "CREATE ROLE "+role+" NOLOGIN")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := r.db.Exec(context.WithoutCancel(ctx), "DROP OWNED BY "+role+"; DROP ROLE "+role)
		require.NoError(t, err)
	})
	grants := []string{
		"GRANT USAGE ON SCHEMA public TO " + role,
		"GRANT SELECT(id,iapplication_address) ON application TO " + role,
		"GRANT SELECT,UPDATE(updated_at) ON epoch TO " + role,
		"GRANT SELECT,UPDATE(attempt) ON prt_child_attempt TO " + role,
		"GRANT SELECT ON prt_child_opening TO " + role,
		"GRANT DELETE ON " + table + " TO " + role,
	}
	if lockTable != "" {
		grants = append(grants, "GRANT SELECT,UPDATE("+lockColumn+") ON "+lockTable+" TO "+role)
	}
	if inventory {
		grants = append(grants, "GRANT SELECT ON prt_child_period_chunk,prt_child_session,prt_child_join_proof TO "+role,
			"GRANT TEMPORARY ON DATABASE "+database+" TO "+role)
	}
	for _, grant := range grants {
		_, err := r.db.Exec(ctx, grant)
		require.NoError(t, err)
	}
	return role
}
