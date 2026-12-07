// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package db

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	endpoint, err := GetTestDatabaseEndpoint()
	if err != nil {
		os.Exit(m.Run())
	}
	release, err := LockTestPostgres(context.Background(), endpoint)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	release()
	os.Exit(code)
}

// describeSchemaSQL describes the public schema by the definitions of its
// objects, the keys of its rows and its column statistics, not by object
// identifiers. A schema that the migration builds again has the same
// description.
const describeSchemaSQL = `
SELECT string_agg(item, E'\n' ORDER BY item) FROM (
	SELECT 'schema ' || nspowner::regrole || ' ' || coalesce(nspacl::text, '') AS item FROM pg_namespace WHERE nspname = 'public'
	UNION ALL SELECT 'relation ' || relname || ' ' || relkind::text || ' ' || coalesce(relacl::text, '')
		FROM pg_class WHERE relnamespace = 'public'::regnamespace
	UNION ALL SELECT 'column ' || attrelid::regclass || '.' || attname || ' ' || format_type(atttypid, atttypmod) || ' ' || attnotnull
		FROM pg_attribute WHERE attrelid IN (SELECT oid FROM pg_class WHERE relnamespace = 'public'::regnamespace)
			AND attnum > 0 AND NOT attisdropped
	UNION ALL SELECT 'constraint ' || conname || ' ' || pg_get_constraintdef(oid)
		FROM pg_constraint WHERE connamespace = 'public'::regnamespace
	UNION ALL SELECT 'trigger ' || tgname || ' ' || tgenabled::text || ' ' || pg_get_triggerdef(oid)
		FROM pg_trigger WHERE tgrelid IN (SELECT oid FROM pg_class WHERE relnamespace = 'public'::regnamespace) AND NOT tgisinternal
	UNION ALL SELECT 'function ' || oid::regprocedure || ' ' || md5(prosrc) FROM pg_proc WHERE pronamespace = 'public'::regnamespace
	UNION ALL SELECT 'sequence ' || sequencename || ' ' || coalesce(last_value::text, 'unread')
		FROM pg_sequences WHERE schemaname = 'public'
	UNION ALL SELECT 'statistics ' || tablename || '.' || attname FROM pg_stats WHERE schemaname = 'public'
	UNION ALL SELECT 'version ' || version || ' ' || dirty FROM public.schema_migrations
	UNION ALL SELECT 'row node_config ' || key FROM public.node_config
) AS description`

func describeSchema(t *testing.T, conn *pgx.Conn) string {
	t.Helper()
	var description string
	require.NoError(t, conn.QueryRow(t.Context(), describeSchemaSQL).Scan(&description))
	return description
}

func connectTestPostgres(t *testing.T) (string, *pgx.Conn) {
	t.Helper()
	endpoint, err := GetTestDatabaseEndpoint()
	if err != nil {
		t.Skip(err)
	}
	conn, err := pgx.Connect(t.Context(), endpoint)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close(context.Background())) })
	return endpoint, conn
}

func TestSetupTestPostgresUndoesTestChanges(t *testing.T) {
	endpoint, conn := connectTestPostgres(t)
	require.NoError(t, SetupTestPostgres(endpoint))
	fresh := describeSchema(t, conn)

	for _, change := range []struct{ name, sql string }{
		{"rows, sequences and statistics", `INSERT INTO node_config (key, value) VALUES ('test', '1');
			UPDATE node_config SET value = '"changed"' WHERE key = 'snapshot_database_id';
			SELECT nextval(oid) FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'S';
			ANALYZE node_config`},
		{"constraint", `ALTER TABLE application ADD CONSTRAINT test_setup CHECK (id < 0) NOT VALID`},
		{"trigger", `CREATE FUNCTION test_setup() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
			CREATE TRIGGER test_setup BEFORE INSERT ON epoch FOR EACH ROW EXECUTE FUNCTION test_setup()`},
		{"disabled trigger", `ALTER TABLE application DISABLE TRIGGER application_set_updated_at`},
		{"function body", `CREATE OR REPLACE FUNCTION update_updated_at_column() RETURNS trigger LANGUAGE plpgsql
			AS $$ BEGIN RETURN NEW; END $$`},
		{"privilege", `GRANT SELECT ON epoch TO PUBLIC`},
		{"dropped table", `DROP TABLE standing_changes`},
	} {
		t.Run(change.name, func(t *testing.T) {
			_, err := conn.Exec(t.Context(), change.sql)
			require.NoError(t, err)
			require.NotEqual(t, fresh, describeSchema(t, conn), "the change must be visible in the description")
			require.NoError(t, SetupTestPostgres(endpoint))
			require.Equal(t, fresh, describeSchema(t, conn))
		})
	}
}

// The version states are those that golang-migrate leaves when its process
// stops during a migration: it marks the version dirty before it runs the
// migration, and PostgreSQL commits or rolls back the migration as a whole.
func TestSetupTestPostgresRecoversInterruptedMigration(t *testing.T) {
	endpoint, conn := connectTestPostgres(t)
	require.NoError(t, SetupTestPostgres(endpoint))
	fresh := describeSchema(t, conn)

	for _, state := range []struct{ name, sql string }{
		{"up rolled back", `DROP SCHEMA public CASCADE; CREATE SCHEMA public;
			CREATE TABLE public.schema_migrations (version bigint PRIMARY KEY, dirty boolean NOT NULL);
			INSERT INTO public.schema_migrations VALUES (1, true)`},
		{"up committed", `UPDATE public.schema_migrations SET dirty = true`},
		{"down rolled back", `UPDATE public.schema_migrations SET version = -1, dirty = true`},
	} {
		for _, process := range []string{"same process", "new process"} {
			t.Run(state.name+"/"+process, func(t *testing.T) {
				require.NoError(t, SetupTestPostgres(endpoint))
				_, err := conn.Exec(t.Context(), state.sql)
				require.NoError(t, err)
				if process == "new process" {
					lastSetup.fingerprint = ""
				}
				require.NoError(t, SetupTestPostgres(endpoint))
				require.Equal(t, fresh, describeSchema(t, conn))
			})
		}
	}
}
