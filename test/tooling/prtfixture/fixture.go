// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build cgo

// Package prtfixture prepares the recorded Dave commitment fixture for tests.
package prtfixture

import (
	_ "embed"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/require"
)

const (
	emulatorVersionNum = 23000
	marchID            = 23
	inputCount         = 2
	tableCount         = 2
)

//go:embed dave_lua_rows.json
var daveLuaRows []byte

type Fixture struct {
	EmulatorVersion    string          `json:"emulator_version"`
	EmulatorVersionNum uint64          `json:"emulator_version_num"`
	MarchID            uint64          `json:"marchid"`
	TemplateHash       common.Hash     `json:"template_hash"`
	FinalStateHash     common.Hash     `json:"final_state_hash"`
	Inputs             []hexutil.Bytes `json:"inputs"`
	// Boundary[i] is the machine state before input i.
	Boundary []common.Hash `json:"boundary"`
	Tables   []Table       `json:"tables"`
}

type Table struct {
	Step         uint64        `json:"s"`
	ChildBase    model.Uint256 `json:"child_base"`
	Root         common.Hash   `json:"root"`
	Child        common.Hash   `json:"child"`
	ChildInitial common.Hash   `json:"child_initial"`
	ChildFinal   common.Hash   `json:"child_final"`
}

// Prepare loads the recorded data and makes a fresh report-echo template with
// the release CLI. It uses the same pinned test images and command as the
// integration Makefile and the recorded Lua run.
func Prepare(t testing.TB) (Fixture, string) {
	t.Helper()
	var fixture Fixture
	require.NoError(t, json.Unmarshal(daveLuaRows, &fixture))
	require.Len(t, fixture.Inputs, inputCount)
	require.Len(t, fixture.Boundary, inputCount)
	require.Len(t, fixture.Tables, tableCount, "one table for step 30 and one for step 29")
	require.Equal(t, []uint64{30, 29}, []uint64{fixture.Tables[0].Step, fixture.Tables[1].Step})
	require.Equal(t, uint64(emulatorVersionNum), fixture.EmulatorVersionNum)
	require.Equal(t, uint64(marchID), fixture.MarchID)
	version := emulator.GetVersion()
	require.Equal(t, fixture.EmulatorVersionNum, version, "linked emulator version")
	require.Equal(t, fixture.EmulatorVersion, model.EmulatorVersion(version).String())
	march, err := emulator.DefaultMarchID()
	require.NoError(t, err)
	require.Equal(t, fixture.MarchID, march, "default MARCHID")

	const archiveName = "report-echo-dapp"
	cmd := exec.CommandContext(t.Context(), "cartesi-machine", "--ram-length=128Mi", "--store="+archiveName,
		"--final-hash", "--assert-rolling-template", "--", "ioctl-echo-loop", "--vouchers=0",
		"--delegate-call-vouchers=0", "--notices=0", "--reports=1", "--verbose=1")
	if images := os.Getenv("CARTESI_TEST_MACHINE_IMAGES_PATH"); images != "" {
		path, err := filepath.Abs(images)
		require.NoError(t, err)
		cmd.Env = append(cmd.Environ(), "CARTESI_IMAGES_PATH="+path)
	}
	cmd.Dir = t.TempDir()
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "create report-echo template: %s", output)
	return fixture, filepath.Join(cmd.Dir, archiveName)
}

// Open loads the template through the same machine API as the node and verifies
// the release identity and exact image hash before the caller feeds any input.
func (f Fixture) Open(t testing.TB, logger *slog.Logger, path string) machine.Machine {
	t.Helper()
	cfg := machine.DefaultConfig(path)
	cfg.RequirePrtMachineIdentity = true
	runtime, err := machine.Load(t.Context(), logger, cfg)
	require.NoError(t, err)
	ok := false
	defer func() {
		if !ok {
			require.NoError(t, runtime.Close())
		}
	}()
	identity, err := machine.LoadedIdentity(runtime)
	require.NoError(t, err)
	require.Equal(t, f.MarchID, identity.MarchID, "loaded MARCHID")
	require.Equal(t, f.EmulatorVersionNum, uint64(identity.Version), "loaded emulator version")
	hash, err := runtime.Hash(t.Context())
	require.NoError(t, err)
	require.Equal(t, f.TemplateHash, common.Hash(hash), "report-echo template hash")
	ok = true
	return runtime
}
