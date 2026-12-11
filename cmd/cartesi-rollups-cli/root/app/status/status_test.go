// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package status

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/postgres"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/test/tooling/db"
	"github.com/jackc/pgx/v5"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

const enabledStatus = "enabled"

func statusRepository(t *testing.T) (repository.Repository, string) {
	t.Helper()
	endpoint, err := db.GetTestDatabaseEndpoint()
	if err != nil {
		t.Skip(err)
	}
	unlock, err := db.LockTestPostgres(t.Context(), endpoint)
	require.NoError(t, err)
	t.Cleanup(unlock)
	require.NoError(t, db.SetupTestPostgres(endpoint))
	r, err := postgres.NewPostgresRepository(t.Context(), endpoint, 1, 0)
	require.NoError(t, err)
	t.Cleanup(r.Close)
	previous := viper.Get(config.DATABASE_CONNECTION)
	viper.Set(config.DATABASE_CONNECTION, endpoint)
	t.Cleanup(func() { viper.Set(config.DATABASE_CONNECTION, previous) })
	originalContext, originalYes := Cmd.Context(), yesFlag
	yesFlag = false
	t.Cleanup(func() { Cmd.SetContext(originalContext); Cmd.SetArgs(nil); yesFlag = originalYes })
	return r, endpoint
}

func TestExplicitEnablePreservesVerification(t *testing.T) {
	r, _ := statusRepository(t)
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(t.Context(), t, r)
	require.NoError(t, r.RecordRegistrationMismatch(t.Context(), repository.NewDaveInputSource(app), 100, "input_box"))
	before, err := r.GetApplication(t.Context(), app.Name)
	require.NoError(t, err)
	require.NotNil(t, before.Verification.Registration)
	for _, spelling := range []string{enabledStatus, "enable", "disabled", "enabled"} {
		Cmd.SetArgs([]string{app.Name, spelling})
		require.NoError(t, Cmd.ExecuteContext(t.Context()))
		got, err := r.GetApplication(t.Context(), app.Name)
		require.NoError(t, err)
		require.Equal(t, before.Verification, got.Verification)
	}
}

func TestExplicitEnablePreservesFailureNotObservedByCLI(t *testing.T) {
	for _, skipPrompt := range []bool{false, true} {
		name := "without yes"
		if skipPrompt {
			name = "with yes"
		}
		t.Run(name, func(t *testing.T) {
			r, endpoint := statusRepository(t)
			app := repotest.NewApplicationBuilder().WithEnabled(false).Create(t.Context(), t, r)
			control, err := pgx.Connect(t.Context(), endpoint)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, control.Close(context.Background())) })
			failure, err := control.Begin(t.Context())
			require.NoError(t, err)
			t.Cleanup(func() { _ = failure.Rollback(context.Background()) })
			_, err = failure.Exec(t.Context(), "UPDATE application SET status='FAILED',reason=$2 WHERE id=$1", app.ID, "new failure")
			require.NoError(t, err)
			args := []string{app.Name, enabledStatus}
			if skipPrompt {
				args = append(args, "--yes")
			}
			Cmd.SetArgs(args)
			done := make(chan error, 1)
			go func() { done <- Cmd.ExecuteContext(t.Context()) }()
			// The uncommitted failure is invisible to the CLI's read. Its enable then waits for this transaction.
			var waiting bool
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
				_, err := failure.Exec(t.Context(), "SELECT pg_stat_clear_snapshot()")
				require.NoError(t, err)
				err = failure.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
					WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid))
					AND query LIKE '%UPDATE public.application%')`, control.PgConn().PID()).Scan(&waiting)
				require.NoError(t, err)
				if waiting {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			require.True(t, waiting, "CLI enable must wait after reading the old healthy status")
			require.NoError(t, failure.Commit(t.Context()))
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("CLI enable did not finish after the failure committed")
			}
			got, err := r.GetApplication(t.Context(), app.Name)
			require.NoError(t, err)
			require.True(t, got.Enabled)
			require.Equal(t, model.ApplicationStatus_Failed, got.Status)
			require.Equal(t, new("new failure"), got.Reason)

		})
	}
}

func TestExplicitEnableClearsObservedFailureWithYes(t *testing.T) {
	r, _ := statusRepository(t)
	for _, enabled := range []bool{false, true} {
		app := repotest.NewApplicationBuilder().WithEnabled(enabled).Create(t.Context(), t, r)
		require.NoError(t, r.UpdateApplicationStatus(t.Context(), app.ID, model.ApplicationStatus_Failed, new("repaired failure")))
		Cmd.SetArgs([]string{app.Name, "enable", "--yes"})
		require.NoError(t, Cmd.ExecuteContext(t.Context()))
		got, err := r.GetApplication(t.Context(), app.Name)
		require.NoError(t, err)
		require.True(t, got.Enabled)
		require.Equal(t, model.ApplicationStatus_OK, got.Status)
		require.Nil(t, got.Reason)

	}
}

const statusOutputProcess = "CARTESI_TEST_STATUS_OUTPUT_PROCESS"

func TestStatusOutputProcess(t *testing.T) {
	if os.Getenv(statusOutputProcess) != "1" {
		return
	}
	viper.Set(config.DATABASE_CONNECTION, os.Getenv(config.DATABASE_CONNECTION))
	for i, arg := range os.Args {
		if arg == "--" {
			Cmd.SetArgs(os.Args[i+1:])
			require.NoError(t, Cmd.ExecuteContext(t.Context()))
			return
		}
	}
	t.Fatal("missing subprocess argument separator")
}

func TestShowStatusPrintsVerificationSeparatelyFromHealth(t *testing.T) {
	r, endpoint := statusRepository(t)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, r)
	executable, err := os.Executable()
	require.NoError(t, err)
	showStatus := func() string {
		const processTimeout = 20 * time.Second
		commandCtx, cancel := context.WithTimeout(ctx, processTimeout)
		defer cancel()
		//nolint:gosec // Launch the current test executable with a name from the test fixture.
		process := exec.CommandContext(commandCtx, executable, "-test.run=^TestStatusOutputProcess$", "--", app.Name)
		process.Env = append(os.Environ(), statusOutputProcess+"=1", config.DATABASE_CONNECTION+"="+endpoint, "GOCOVERDIR="+t.TempDir())
		var stdout, stderr bytes.Buffer
		process.Stdout, process.Stderr = &stdout, &stderr
		require.NoError(t, process.Run(), stderr.String())
		return stdout.String()
	}

	require.Equal(t, "OK\nEnabled: true\nRegistration verification: unavailable\n"+
		"Dispute deployment verification: unavailable\n", showStatus())
	require.NoError(t, r.RecordRegistrationMismatch(ctx, repository.NewDaveInputSource(app), 42, "input_box"))
	require.NoError(t, r.StoreDisputeDeploymentVerification(ctx, repository.DisputeDeploymentVerification{
		DeploymentAssessment: repository.DeploymentAssessment{Identity: repository.NewDeploymentIdentity(app)},
		Result:               model.VerificationMismatch,
		Cause:                new("marchid"),
		Block:                51,
	}))
	require.Equal(t, "OK\nEnabled: true\nRegistration verification: MISMATCH at block 0x2a (input_box)\n"+
		"Dispute deployment verification: MISMATCH at block 0x33 (marchid)\n", showStatus())
}
