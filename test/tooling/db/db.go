// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package db

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/cartesi/rollups-node/internal/repository/postgres/schema"
	"github.com/jackc/pgx/v5"
)

const testDatabaseLockID int64 = 0x4352545349544553 // "CRTSITES"

// lastSetup describes the test database as the last successful
// SetupTestPostgres call of this process left it.
var lastSetup struct {
	sync.Mutex
	fingerprint string      // the catalog fingerprint after that call
	seed        []tableRows // the rows that the migration wrote, read after the last rebuild
}

// tableRows holds the rows of one table in the binary COPY format.
type tableRows struct {
	table string
	rows  []byte
}

func GetTestDatabaseEndpoint() (string, error) {
	endpoint, ok := os.LookupEnv("CARTESI_TEST_DATABASE_CONNECTION")
	if !ok {
		return "", fmt.Errorf("environment variable CARTESI_TEST_DATABASE_CONNECTION not set")
	}
	return endpoint, nil
}

// LockTestPostgres serializes package test processes that reset the shared test
// schema. The session-level advisory lock is held until the returned connection
// closer is called.
func LockTestPostgres(ctx context.Context, endpoint string) (func(), error) {
	conn, err := pgx.Connect(ctx, endpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to connect for test database lock: %w", err)
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", testDatabaseLockID); err != nil {
		_ = conn.Close(context.Background())
		return nil, fmt.Errorf("failed to lock test database: %w", err)
	}
	return func() { _ = conn.Close(context.Background()) }, nil
}

// SetupTestPostgres leaves the public schema of the test database as the
// migration creates it: the current version, and only the rows that the
// migration writes.
//
// Some packages call it before each of hundreds of tests, and a migration
// costs several times more than emptying the tables. So it only empties the
// tables when the catalog is still the one that the last call of this process
// left. It rebuilds the schema in all other cases: at the first call of a
// process, after a test changed the schema, after another process used the
// database, and after a process stopped during a migration.
func SetupTestPostgres(endpoint string) error {
	lastSetup.Lock()
	defer lastSetup.Unlock()
	reference, seed := lastSetup.fingerprint, lastSetup.seed
	lastSetup.fingerprint, lastSetup.seed = "", nil

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, endpoint)
	if err != nil {
		return fmt.Errorf("failed to connect to test database: %w", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	unchanged, err := schemaUnchanged(ctx, conn, reference)
	if err != nil {
		return fmt.Errorf("failed to inspect test database schema: %w", err)
	}
	if unchanged {
		err = emptyTables(ctx, conn, seed)
	} else {
		seed, err = rebuildSchema(ctx, conn, endpoint)
	}
	if err != nil {
		return err
	}

	fingerprint, err := catalogFingerprint(ctx, conn)
	if err != nil {
		return fmt.Errorf("failed to read test database catalog: %w", err)
	}
	lastSetup.fingerprint, lastSetup.seed = fingerprint, seed
	return nil
}

// schemaUnchanged reports whether the catalog still matches the reference
// fingerprint and the migration version is the expected one and clean.
func schemaUnchanged(ctx context.Context, conn *pgx.Conn, reference string) (bool, error) {
	if reference == "" {
		return false, nil
	}
	fingerprint, err := catalogFingerprint(ctx, conn)
	if err != nil || fingerprint != reference {
		return false, err
	}
	var clean bool
	err = conn.QueryRow(ctx, `SELECT EXISTS (SELECT FROM public.schema_migrations WHERE version = $1 AND NOT dirty)`,
		schema.ExpectedVersion).Scan(&clean)
	return clean, err
}

// emptyTables empties the tables, restarts their identity sequences, clears
// their column statistics and writes the seed rows back.
func emptyTables(ctx context.Context, conn *pgx.Conn, seed []tableRows) error {
	tables, err := publicTables(ctx, conn)
	if err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, "TRUNCATE "+strings.Join(tables, ", ")+" RESTART IDENTITY"); err != nil {
		return fmt.Errorf("failed to empty test database tables: %w", err)
	}
	// TRUNCATE keeps the statistics that ANALYZE and autovacuum wrote from the
	// rows of earlier tests. A new table has none, and the planner must not
	// choose plans from them.
	_, err = conn.Exec(ctx, `SELECT pg_clear_attribute_stats(schemaname, tablename, attname, inherited)
		FROM pg_stats WHERE schemaname = 'public'`)
	if err != nil {
		return fmt.Errorf("failed to clear test database statistics: %w", err)
	}
	for _, s := range seed {
		_, err := conn.PgConn().CopyFrom(ctx, bytes.NewReader(s.rows), "COPY "+s.table+" FROM STDIN (FORMAT binary)")
		if err != nil {
			return fmt.Errorf("failed to write the migration rows of %s: %w", s.table, err)
		}
	}
	return nil
}

// rebuildSchema replaces the public schema, migrates it from the start and
// returns the rows that the migration wrote.
//
// It does not read the migration version first. A process that stopped during
// a migration leaves the version dirty, with or without the objects of that
// migration, and the drop of the schema removes both.
func rebuildSchema(ctx context.Context, conn *pgx.Conn, endpoint string) ([]tableRows, error) {
	// The new schema gets the owner and privileges that CREATE DATABASE gives it.
	_, err := conn.Exec(ctx, `
		DROP SCHEMA IF EXISTS public CASCADE;
		CREATE SCHEMA public AUTHORIZATION pg_database_owner;
		GRANT USAGE ON SCHEMA public TO PUBLIC;`)
	if err != nil {
		return nil, fmt.Errorf("failed to replace test database schema: %w", err)
	}

	migration, err := schema.New(endpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to create schema: %w", err)
	}
	defer migration.Close()
	if err := migration.Upgrade(); err != nil {
		return nil, fmt.Errorf("failed to upgrade schema: %w", err)
	}

	tables, err := publicTables(ctx, conn)
	if err != nil {
		return nil, err
	}
	var seed []tableRows
	for _, table := range tables {
		var rows bytes.Buffer
		tag, err := conn.PgConn().CopyTo(ctx, &rows, "COPY "+table+" TO STDOUT (FORMAT binary)")
		if err != nil {
			return nil, fmt.Errorf("failed to read the migration rows of %s: %w", table, err)
		}
		if tag.RowsAffected() > 0 {
			seed = append(seed, tableRows{table: table, rows: rows.Bytes()})
		}
	}
	return seed, nil
}

// publicTables lists the tables of the public schema, except the migration
// version, as quoted names. The list comes from the catalog because the
// migration changes.
func publicTables(ctx context.Context, conn *pgx.Conn) ([]string, error) {
	rows, err := conn.Query(ctx, `SELECT format('public.%I', relname) FROM pg_class
		WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'p') AND relname <> 'schema_migrations'
		ORDER BY relname`)
	if err != nil {
		return nil, fmt.Errorf("failed to list test database tables: %w", err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("failed to list test database tables: %w", err)
	}
	return tables, nil
}

// catalogFingerprintSQL summarizes the catalog rows that describe the public
// schema or an object in it: their count, and the XOR of a hash of each row
// version, which is its catalog, location (ctid) and writing transaction (xmin).
// PostgreSQL writes a new row version for each catalog row that a statement
// creates or changes, and it deletes the rows of a dropped object. So the
// result changes when a statement changes the privileges of the schema, or
// creates, changes or drops one of its tables, columns, defaults, constraints,
// indexes, triggers, rules, policies, sequences, functions, types or enum
// labels. VACUUM and ANALYZE write their statistics in place and do not change
// it. TRUNCATE changes it, because it gives each table a new file.
const catalogFingerprintSQL = `
WITH relation AS (SELECT oid FROM pg_class WHERE relnamespace = to_regnamespace('public')),
	public_type AS (SELECT oid FROM pg_type WHERE typnamespace = to_regnamespace('public')),
	catalog_row AS (
		SELECT tableoid, ctid, xmin FROM pg_namespace WHERE oid = to_regnamespace('public')
		UNION ALL SELECT tableoid, ctid, xmin FROM pg_class WHERE oid IN (SELECT oid FROM relation)
		UNION ALL SELECT tableoid, ctid, xmin FROM pg_attribute WHERE attrelid IN (SELECT oid FROM relation)
		UNION ALL SELECT tableoid, ctid, xmin FROM pg_attrdef WHERE adrelid IN (SELECT oid FROM relation)
		UNION ALL SELECT tableoid, ctid, xmin FROM pg_index WHERE indexrelid IN (SELECT oid FROM relation)
		UNION ALL SELECT tableoid, ctid, xmin FROM pg_trigger WHERE tgrelid IN (SELECT oid FROM relation)
		UNION ALL SELECT tableoid, ctid, xmin FROM pg_rewrite WHERE ev_class IN (SELECT oid FROM relation)
		UNION ALL SELECT tableoid, ctid, xmin FROM pg_policy WHERE polrelid IN (SELECT oid FROM relation)
		UNION ALL SELECT tableoid, ctid, xmin FROM pg_sequence WHERE seqrelid IN (SELECT oid FROM relation)
		UNION ALL SELECT tableoid, ctid, xmin FROM pg_constraint WHERE connamespace = to_regnamespace('public')
		UNION ALL SELECT tableoid, ctid, xmin FROM pg_proc WHERE pronamespace = to_regnamespace('public')
		UNION ALL SELECT tableoid, ctid, xmin FROM pg_type WHERE oid IN (SELECT oid FROM public_type)
		UNION ALL SELECT tableoid, ctid, xmin FROM pg_enum WHERE enumtypid IN (SELECT oid FROM public_type)
	)
SELECT count(*) || ' ' || coalesce(bit_xor(hash_record_extended((tableoid, ctid, xmin), 0)), 0) FROM catalog_row`

// catalogFingerprint returns a value that changes with each change to the
// schema of the test database.
func catalogFingerprint(ctx context.Context, conn *pgx.Conn) (string, error) {
	var fingerprint string
	err := conn.QueryRow(ctx, catalogFingerprintSQL).Scan(&fingerprint)
	return fingerprint, err
}
