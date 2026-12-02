// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
)

func (s *RestartSuite) TestStartupReplaySIGTERM() {
	const loopIterations = 1 << 32
	t, r := s.T(), s.Require()
	ctx, cancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
	defer cancel()
	guest := filepath.Join(t.TempDir(), "finite-loop")
	buildFiniteLoopGuest(ctx, t, guest, loopIterations)

	name := uniqueAppName("startup-replay")
	// A long epoch and no periodic snapshots leave the completed input
	// available to replay from the template.
	_, err := deployApplication(ctx, name, guest, "--salt", uniqueSalt(),
		"--epoch-length", "1000000000", "--snapshot-gap-inputs", "0")
	r.NoError(err)
	s.app1Name = name
	index, _, err := sendInput(ctx, name, "replay this completed input")
	r.NoError(err)
	before, err := waitForInputProcessed(ctx, t, name, index)
	r.NoError(err)
	r.Equal(model.InputCompletionStatus_Accepted, before.Status)
	r.NotNil(before.MachineHash)

	dsn, err := config.GetDatabaseConnection()
	r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	r.NoError(err)
	defer repo.Close()
	app, err := repo.GetApplication(ctx, name)
	r.NoError(err)
	r.Equal(model.ApplicationStatus_OK, app.Status)
	r.EqualValues(1, app.ProcessedInputs)

	appField := " application=" + name + " "
	replayInput := fmt.Sprintf("failed to replay machine execution: epoch %d input %d:", before.EpochIndex, index)
	s.SetExpectedLogs(t, ExpectedLog{
		Pattern: regexp.MustCompile(`Machine replay canceled during shutdown .*` + regexp.QuoteMeta(appField) +
			`.*error="` + regexp.QuoteMeta(replayInput)),
		Level: LevelDebug, Required: true, ExactlyOnce: true,
		Reason: "SIGTERM interrupts execution of the persisted input during startup replay",
	})
	defer func() {
		if sharedNode == nil {
			cleanup, end := context.WithTimeout(context.Background(), time.Minute)
			defer end()
			if s.NoError(disableApplication(cleanup, name)) {
				s.app1Name = ""
			}
			startSharedNode(t)
		}
	}()
	stopSharedNode(t)
	snapshot, err := repo.SnapshotAtOrBefore(ctx, app.ID, 1, app.ProcessedInputs)
	r.NoError(err)
	r.Nil(snapshot, "startup must replay the persisted input")

	logPath := os.Getenv("CARTESI_TEST_NODE_LOG_FILE")
	logFile, err := os.Open(logPath) //nolint:gosec // The integration harness supplies its node log.
	r.NoError(err)
	defer logFile.Close()
	start, err := logFile.Seek(0, io.SeekEnd)
	r.NoError(err)
	var node interface {
		nodeHandle
		nodeExitChecker
	}
	const (
		debugEnv             = "CARTESI_LOG_LEVEL_ADVANCER=debug"
		multiprocessTopology = "multiprocess"
	)
	if nodeTopology == multiprocessTopology {
		node, err = startMultiNode(logPath, debugEnv)
	} else {
		node, err = startNodeWithLog(logPath, debugEnv)
	}
	r.NoError(err)
	defer func() {
		if node != nil {
			node.stop(t)
		}
	}()

	// Startup readiness can wait for replay. Read the Advancer log as soon
	// as the processes start and stop them when replay executes a step.
	r.NoError(pollUntil(ctx, 20*time.Millisecond, func() (bool, error) {
		if err := node.exitedProcessError(); err != nil {
			return false, err
		}
		if _, err := logFile.Seek(start, io.SeekStart); err != nil {
			return false, err
		}
		scanner := bufio.NewScanner(logFile)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		targetLoaded := false
		for scanner.Scan() {
			line := stripANSI(scanner.Text())
			if !strings.Contains(line, "service=advancer ") {
				continue
			}
			switch {
			case strings.Contains(line, "Creating new machine instance "):
				targetLoaded = false
			case strings.Contains(line, "Machine loaded from template "):
				targetLoaded = strings.Contains(line, appField)
			case targetLoaded && strings.Contains(line, "machine step before run "):
				t.Logf("Startup replay entered a machine step for %s", name)
				return true, nil
			}
		}
		return false, scanner.Err()
	}))
	node.stop(t)
	node = nil

	after, err := repo.GetApplication(ctx, name)
	r.NoError(err)
	r.Equal(model.ApplicationStatus_OK, after.Status)
	r.Nil(after.Reason)
	r.True(after.Enabled)
	r.Equal(app.ProcessedInputs, after.ProcessedInputs)
	recorded, err := repo.GetInput(ctx, name, index)
	r.NoError(err)
	r.Equal(before.Status, recorded.Status)
	r.Equal(before.MachineHash, recorded.MachineHash)
}
