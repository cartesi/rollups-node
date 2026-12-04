// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package schema

import (
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/database/stub"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/stretchr/testify/require"
)

func TestReinitializedSchemaUsesNewBaseline(t *testing.T) {
	source, err := iofs.New(content, "migrations")
	require.NoError(t, err)
	driver := &stub.Stub{CurrentVersion: 1}
	migrations, err := migrate.NewWithInstance("iofs", source, "stub", driver)
	require.NoError(t, err)
	schema := &Schema{migrate: migrations}
	t.Cleanup(schema.Close)

	_, err = schema.ValidateVersion()
	require.ErrorAs(t, err, new(*VersionMismatchError))
	require.ErrorContains(t, schema.Upgrade(), "initialize a fresh database and re-ingest the chain")
	require.Equal(t, 1, driver.CurrentVersion)
	require.False(t, driver.IsDirty)
	require.Empty(t, driver.MigrationSequence)

	require.NoError(t, driver.SetVersion(database.NilVersion, false))
	require.NoError(t, schema.Upgrade())
	version, err := schema.ValidateVersion()
	require.NoError(t, err)
	require.Equal(t, uint(2), version)
	require.NoError(t, schema.Upgrade())
	require.Len(t, driver.MigrationSequence, 1)
	require.NoError(t, schema.Downgrade())
	require.Equal(t, database.NilVersion, driver.CurrentVersion)
	require.Len(t, driver.MigrationSequence, 2)
}
