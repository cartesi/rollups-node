// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/ethereum/go-ethereum/common"
	"github.com/lmittmann/tint"
	"github.com/stretchr/testify/require"
)

func TestIntegrationLogScanner(t *testing.T) {
	t.Run("PRT protection stop identity", testPrtProtectionStopLogs)
	t.Run("PRT protection stop reporter", testPrtProtectionStopReporter)
	t.Run("exactly one occurrence", testExactNodeLogMatch)
	t.Run("root match snapshot race", testRootMatchSnapshotRaceLog)
	const anvilError = "BlockOutOfRangeError: block height is 3051 but requested was 3040"
	for _, tc := range []struct {
		name    string
		message string
		allow   bool
		matched bool
	}{
		{name: "Anvil error with allowance", message: anvilError, allow: true, matched: true},
		{name: "Anvil error without allowance", message: anvilError},
		{name: "shutdown cancellation", message: "context canceled", allow: true},
		{name: "query deadline", message: "context deadline exceeded", allow: true},
		{name: "database error", message: "connection refused", allow: true},
		{name: "provider error", message: "missing trie node", allow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Millisecond)
			line := now.Format(nodeLogTimeFmt) + ` ERR Tick service=claimer error="` + tc.message + `"`
			path := filepath.Join(t.TempDir(), "node.log")
			require.NoError(t, os.WriteFile(path, []byte(line+"\n"), 0600))
			t.Setenv("CARTESI_TEST_NODE_LOG_FILE", path)

			var checker LogChecker
			if tc.allow {
				checker.SetExpectedLogs(t, anvilBlockOutOfRangeAllowlist)
			}
			unexpected, unmatched := scanNodeLogsBetween(t, now, now, checker.expectedLogs)
			if tc.matched {
				require.Empty(t, unexpected)
			} else {
				require.Equal(t, []string{line}, unexpected)
			}
			if tc.allow && !tc.matched {
				require.Equal(t, []int{0}, unmatched)
			} else {
				require.Empty(t, unmatched)
			}
		})
	}
}

// testRootMatchSnapshotRaceLog checks the expected line of one refused root
// interval against a line that a CI run logged, and against the same pass when
// the observer also joins another failure into the error value, before or after
// the Anvil cause. Only the line with the Anvil cause alone may match.
func testRootMatchSnapshotRaceLog(t *testing.T) {
	const ciError = "observing PRT application prt-child-collection-5ea2cba7: " +
		"tournament 0x745e3ea6D765feD4751aAF323D0ec287BE1CbD6b interval: " +
		"projecting tournament 0x745e3ea6D765feD4751aAF323D0ec287BE1CbD6b events: " +
		"reading match 0xa593d3b5e8773a1979c15a417fce9c6d6b359187970b8f9ddc98ab3b27a8adde " +
		"snapshot: execution reverted: panic: arithmetic underflow or overflow (0x11)"
	const other = "observing PRT application prt-child-collection-5ea2cba7: " +
		"tournament 0x00000000000000000000000000000000000000C1 interval: connection refused"
	expected := rootMatchSnapshotRaceLog("prt-child-collection-5ea2cba7",
		common.HexToAddress("0x745e3ea6D765feD4751aAF323D0ec287BE1CbD6b"))
	for _, tc := range []struct {
		name    string
		value   string
		matched bool
	}{
		{name: "the CI line", value: ciError, matched: true},
		// The logger writes the newline of a joined error as the two characters \n.
		{name: "another failure before", value: other + `\n` + ciError},
		{name: "another failure after", value: ciError + `\n` + other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Millisecond)
			line := now.Format(nodeLogTimeFmt) +
				` ERR Tick service=prt duration=26.435581ms reschedule=false error="` + tc.value + `"`
			path := filepath.Join(t.TempDir(), "node.log")
			require.NoError(t, os.WriteFile(path, []byte(line+"\n"), 0600))
			t.Setenv("CARTESI_TEST_NODE_LOG_FILE", path)

			var checker LogChecker
			checker.SetExpectedLogs(t, expected)
			unexpected, unmatched := scanNodeLogsBetween(t, now, now, checker.expectedLogs)
			if tc.matched {
				require.Empty(t, unexpected)
				require.Empty(t, unmatched)
			} else {
				require.Equal(t, []string{line}, unexpected)
				require.Equal(t, []int{0}, unmatched)
			}
		})
	}
}

func testExactNodeLogMatch(t *testing.T) {
	const report = "condition=ior_inputs_finalized application=sample-app epoch_index=2"
	expected := []ExpectedLog{{
		Pattern: regexp.MustCompile(regexp.QuoteMeta(report) + `$`), Level: LevelError, ExactlyOnce: true,
	}}
	start := time.Now().Truncate(time.Millisecond)
	file := filepath.Join(t.TempDir(), "node.log")
	for _, path := range []string{"", file} {
		t.Setenv("CARTESI_TEST_NODE_LOG_FILE", path)
		_, _, err := readNodeLogMatches(start, start, expected)
		require.ErrorIs(t, err, errNodeLogUnavailable)
	}
	// A directory opens successfully but cannot be scanned as a log file.
	t.Setenv("CARTESI_TEST_NODE_LOG_FILE", filepath.Dir(file))
	_, _, err := readNodeLogMatches(start, start, expected)
	require.Error(t, err)
	t.Setenv("CARTESI_TEST_NODE_LOG_FILE", file)
	otherLevel := start.Format(nodeLogTimeFmt) + " INF " + report + "\n"
	matching := start.Format(nodeLogTimeFmt) + " ERR " + report + "\n"
	last := start.Add(3 * time.Second)
	lateMatch := last.Format(nodeLogTimeFmt) + " ERR " + report + "\n"
	require.NoError(t, os.WriteFile(file, []byte(otherLevel+matching+lateMatch), 0600))
	_, matches, err := readNodeLogMatches(start, start, expected)
	require.NoError(t, err)
	require.Equal(t, []int{1}, matches, "polling sees only the first ERROR")
	_, _, err = readNodeLogMatches(start, last, expected)
	require.ErrorContains(t, err, "got 2", "the final scan rejects a later duplicate")
	_, unmatched := scanNodeLogsBetween(t, last.Add(time.Second), last.Add(time.Second), expected)
	require.Equal(t, []int{0}, unmatched, "a successful scan can find no matching event")
}

func testPrtProtectionStopReporter(t *testing.T) {
	const cause = "epoch 2: invalid root"
	app := &model.Application{
		Name: "stopped-prt-ABC", IApplicationAddress: common.HexToAddress("0xfc098287aa9dae54e2505e3793558f74745dc0c2"),
	}
	root := common.HexToAddress("0xa5012ed4755e2769361ba032b8612d9afe351f56")
	require.NotEqual(t, strings.ToLower(app.IApplicationAddress.Hex()), app.IApplicationAddress.Hex())
	require.NotEqual(t, strings.ToLower(root.Hex()), root.Hex())
	for _, color := range []bool{false, true} {
		for _, tc := range []struct {
			name, source string
			available    bool
			fields       []any
		}{
			{name: "pinned", source: prtPinnedClockSource, available: true, fields: []any{"observation_block", uint64(90)}},
			{name: "stored", source: prtStoredClockSource, available: true},
			{
				name: "committed", source: prtCommittedClockSource, available: true,
				fields: []any{"observation_block", uint64(91), "block", uint64(89), "block_hash", common.Hash{1}, "reason", "marchid"},
			},
			{name: "stored before projection", source: prtStoredClockSource},
		} {
			t.Run(fmt.Sprintf("%s/color=%t", tc.name, color), func(t *testing.T) {
				var output bytes.Buffer
				logger := slog.New(tint.NewTextHandler(&output, &tint.Options{NoColor: !color, TimeFormat: nodeLogTimeFmt})).
					With("service", "prt")
				clock := prtprotection.Clock{EpochIndex: 2, Root: root, Source: tc.source}
				switch tc.source {
				case prtPinnedClockSource:
					clock.Source += " at block 90 (" + common.Hash{}.Hex() + ")"
				case prtCommittedClockSource:
					clock.Source += " at block 90"
				}
				if tc.available {
					clock.ClosingBlock = new(uint64(123))
				} else {
					clock.Err = errors.New("root descriptor is not stored")
				}
				now := time.Now().Truncate(time.Millisecond)
				prtprotection.ReportClock(logger, app, clock, errors.New(cause), tc.fields...)
				path := filepath.Join(t.TempDir(), "node.log")
				require.NoError(t, os.WriteFile(path, output.Bytes(), 0600))
				t.Setenv("CARTESI_TEST_NODE_LOG_FILE", path)
				expected := prtProtectionStopLog(app.Name, app.IApplicationAddress, 2, root, 123, cause, tc.source)
				unexpected, unmatched := scanNodeLogsBetween(t, now, time.Now(), []ExpectedLog{expected})
				require.Empty(t, unexpected, "the actual stop reporter must match the integration oracle")
				require.Empty(t, unmatched)
			})
		}
	}
}

func testPrtProtectionStopLogs(t *testing.T) {
	const application = "stopped-prt"
	const cause = "epoch 2: invalid root"
	address := common.HexToAddress("0x1001")
	root := common.HexToAddress("0x2002")
	now := time.Now().Truncate(time.Millisecond)
	line := now.Format(nodeLogTimeFmt) + fmt.Sprintf(
		` ERR PRT protection stopped service=prt application=%s address=%s epoch_index=2 root_tournament=%s cause="%s"`,
		application, address.Hex(), root.Hex(), cause)
	pinned := ` clock_source="pinned root descriptor at block 90 (` + common.Hash{}.Hex() + `)"`
	stored := ` clock_source="stored root descriptor"`
	committed := ` clock_source="committed root descriptor at block 90"`
	available := ` clock_available=true join_close_block=123`
	missing := ` clock_available=false clock_error="root descriptor is not stored"`
	const observation = ` observation_block=90`
	for _, tc := range []struct {
		name   string
		source string
		line   string
		valid  bool
	}{
		{name: "pinned exact end", line: line + pinned + available + observation, valid: true},
		{name: "observer wrong close with matching prefix", line: line + pinned + available + "4" + observation},
		{name: "observer nonnumeric observation block", line: line + pinned + available + ` observation_block=unknown`},
		{name: "stored exact end", source: prtStoredClockSource, line: line + stored + available, valid: true},
		{name: "committed exact end", source: prtCommittedClockSource, line: line + committed + available, valid: true},
		{name: "committed missing block", source: prtCommittedClockSource,
			line: line + ` clock_source="committed root descriptor"` + available},
		{name: "committed wrong close", source: prtCommittedClockSource, line: line + committed +
			strings.Replace(available, "123", "124", 1)},
		{name: "committed missing clock", source: prtCommittedClockSource, line: line + committed + missing},
		{name: "stored before projection", source: prtStoredClockSource, line: line + stored + missing, valid: true},
		{name: "wrong application", line: strings.Replace(line, "application="+application, "application="+application+"-other", 1) +
			pinned + available},
		{name: "wrong application case", line: strings.Replace(line, "application="+application,
			"application="+strings.ToUpper(application), 1) + pinned + available},
		{name: "wrong address", line: strings.Replace(line, "address="+address.Hex(), "address="+root.Hex(), 1) + pinned + available},
		{name: "wrong epoch", line: strings.Replace(line, "epoch_index=2", "epoch_index=1", 1) + pinned + available},
		{name: "wrong root", line: strings.Replace(line, "root_tournament="+root.Hex(), "root_tournament="+address.Hex(), 1) +
			pinned + available},
		{name: "wrong close", line: line + pinned + strings.Replace(available, "123", "124", 1)},
		{name: "stored wrong close", source: prtStoredClockSource, line: line + stored + strings.Replace(available, "123", "124", 1)},
		{name: "wrong source", line: line + stored + available},
		{name: "wrong source case", line: line +
			strings.Replace(pinned, prtPinnedClockSource, strings.ToUpper(prtPinnedClockSource), 1) + available},
		{name: "direct wrong source", source: prtStoredClockSource, line: line + pinned + available},
		{name: "observer missing clock", line: line + pinned + missing},
		{name: "wrong unavailable error", source: prtStoredClockSource, line: line + stored +
			strings.Replace(missing, "root descriptor is not stored", "connection refused", 1)},
		{name: "wrong cause", line: strings.Replace(line, cause, "epoch 2: another failure", 1) + pinned + available},
		{name: "unreported end", line: line + pinned + ` clock_available=true`},
		{name: "extra clock error", line: line + pinned + available + ` clock_error="connection refused"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := tc.source
			if source == "" {
				source = prtPinnedClockSource
			}
			expected := prtProtectionStopLog(application, address, 2, root, 123, cause, source)
			require.True(t, expected.Required)
			path := filepath.Join(t.TempDir(), "node.log")
			require.NoError(t, os.WriteFile(path, []byte(tc.line+"\n"), 0600))
			t.Setenv("CARTESI_TEST_NODE_LOG_FILE", path)
			unexpected, unmatched := scanNodeLogsBetween(t, now, now, []ExpectedLog{expected})
			if tc.valid {
				require.Empty(t, unexpected)
				require.Empty(t, unmatched)
			} else {
				require.Equal(t, []string{tc.line}, unexpected)
				require.Equal(t, []int{0}, unmatched)
			}
		})
	}
	t.Run("both sources are required", func(t *testing.T) {
		expected := []ExpectedLog{
			prtProtectionStopLog(application, address, 2, root, 123, cause, prtStoredClockSource),
			prtProtectionStopLog(application, address, 2, root, 123, cause, prtPinnedClockSource),
		}
		path := filepath.Join(t.TempDir(), "node.log")
		t.Setenv("CARTESI_TEST_NODE_LOG_FILE", path)
		for _, source := range []struct {
			line    string
			missing int
		}{
			{line: line + stored + available, missing: 1},
			{line: line + pinned + available, missing: 0},
		} {
			require.NoError(t, os.WriteFile(path, []byte(source.line+"\n"), 0600))
			unexpected, unmatched := scanNodeLogsBetween(t, now, now, expected)
			require.Empty(t, unexpected)
			require.Equal(t, []int{source.missing}, unmatched)
		}
	})
}
