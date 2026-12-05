// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"archive/tar"
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

const corpusArchiveName = "computation-hash-corpus.tar.gz"

type corpusManifestEntry struct {
	ID       string   `json:"id"`
	Template string   `json:"template"`
	Inputs   []string `json:"inputs"`
	Result   string   `json:"result"`
	Geometry struct {
		InitialMCycle     json.RawMessage `json:"initial_mcycle"`
		Log2MCyclePeriod  uint64          `json:"log2_mcycle_period"`
		MCyclePeriodIndex uint64          `json:"mcycle_period_index"`
	} `json:"geometry"`
	Expected struct {
		ComputationHash string `json:"computation_hash"`
	} `json:"expected"`
}

// TestDisputeChunkCollectorMatchesReleaseCorpus verifies the node's chunk
// collector against dense 512-period vectors published with the release emulator.
func TestDisputeChunkCollectorMatchesReleaseCorpus(t *testing.T) {
	corpusDir := loadReleaseCorpusDir(t)
	rawManifest, err := os.ReadFile(filepath.Join(corpusDir, "manifest.json"))
	require.NoError(t, err)
	var manifest []corpusManifestEntry
	require.NoError(t, json.Unmarshal(rawManifest, &manifest))
	byID := make(map[string]corpusManifestEntry, len(manifest))
	for _, entry := range manifest {
		byID[entry.ID] = entry
	}

	// The corpus uses 2^16-cycle bundles and the node one 2^20 bundle per
	// mcycle; the bundle size does not change the root of an mcycle subtree.
	const (
		periodHeight = model.Log2MaxUarchCyclesPerMCycle
		chunkPeriods = uint64(128)
	)
	for _, tc := range []struct {
		id              string
		fixedAtBoundary bool
	}{
		{id: "uarch-final", fixedAtBoundary: true},
		{id: "uarch-after-window", fixedAtBoundary: false},
		{id: "uarch-output", fixedAtBoundary: true},
	} {
		t.Run(tc.id, func(t *testing.T) {
			entry, ok := byID[tc.id]
			require.True(t, ok, "corpus manifest must include %s", tc.id)
			require.Len(t, entry.Inputs, 1)
			initialMCycle := parseCorpusUint64(t, entry.Geometry.InitialMCycle)
			windowPeriods := uint64(1) << entry.Geometry.Log2MCyclePeriod
			require.Zero(t, windowPeriods%chunkPeriods)
			offset := entry.Geometry.MCyclePeriodIndex * windowPeriods

			inputBytes, err := os.ReadFile(filepath.Join(corpusDir, entry.Inputs[0]))
			require.NoError(t, err)
			wantBytes, err := os.ReadFile(filepath.Join(corpusDir, entry.Result))
			require.NoError(t, err)
			require.Len(t, wantBytes, common.HashLength)

			ctx := t.Context()
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			templatePath := filepath.Join(corpusDir, entry.Template)
			runtime, err := new(PrivateReplay).Load(ctx, log, DefaultConfig(templatePath))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, runtime.Close()) })

			before, err := runtime.Hash(ctx)
			require.NoError(t, err)
			tail, err := ReadDisputeRevertTail(ctx, runtime, before)
			require.NoError(t, err)
			pos, err := PositionDisputeInput(ctx, runtime, before, inputBytes, offset)
			require.NoError(t, err)
			require.False(t, pos.Rejected)
			require.Equal(t, initialMCycle, pos.Origin)
			require.Equal(t, initialMCycle+offset, pos.Cycle)

			var tree merkle.StreamingBuilder
			chunks := windowPeriods / chunkPeriods
			for i := range chunks {
				chunk, err := CollectDisputePeriodChunk(ctx, runtime, chunkPeriods, int32(periodHeight), before, tail)
				require.NoError(t, err)
				switch {
				case i+1 < chunks:
					require.Nil(t, chunk.FixedRoot, "dense window must not hit a fixed point before its boundary")
				case tc.fixedAtBoundary:
					require.NotNil(t, chunk.FixedRoot, "expected fixed point at the window boundary")
				default:
					require.Nil(t, chunk.FixedRoot, "expected execution to continue beyond the window")
				}
				var collected uint64
				for _, run := range chunk.Runs {
					require.EqualValues(t, 1, run.Count, "every period in the dense window must execute without fixed padding")
					collected += run.Count
					require.NoError(t, tree.AppendRepeated(merkle.OpaqueTree(common.Hash(run.Root), uint32(periodHeight)), run.Count))
				}
				require.Equal(t, chunkPeriods, collected)
			}

			built, err := tree.Build()
			require.NoError(t, err)
			require.Equal(t, wantBytes, built.RootHash[:])
			require.Equal(t, strings.ToLower(entry.Expected.ComputationHash), "0x"+hex.EncodeToString(built.RootHash[:]))
		})
	}
}

func parseCorpusUint64(t *testing.T, raw json.RawMessage) uint64 {
	t.Helper()
	text := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	value, err := strconv.ParseUint(text, 10, 64)
	require.NoError(t, err)
	return value
}

// The release corpus is a test image, so it is in the directory of the test
// machine images, as in test/tooling/snapshot.
func loadReleaseCorpusDir(t *testing.T) string {
	t.Helper()
	images := "/usr/share/cartesi-machine/images/"
	if value := os.Getenv("CARTESI_TEST_MACHINE_IMAGES_PATH"); value != "" {
		images = value
	}
	archive := filepath.Join(images, corpusArchiveName)
	if _, err := os.Stat(archive); err != nil { //nolint:gosec // Test helper reads the release archive from the test image directory.
		t.Fatalf("release %s not found: %v; run 'make download-test-dependencies' and put it with the test machine images",
			corpusArchiveName, err)
	}
	return extractReleaseCorpusArchive(t, archive)
}

func extractReleaseCorpusArchive(t *testing.T, archivePath string) string {
	t.Helper()
	dest := t.TempDir()
	file, err := os.Open(archivePath) //nolint:gosec // Test helper opens the pinned release test archive.
	require.NoError(t, err)
	defer func() { _ = file.Close() }()

	gz, err := gzip.NewReader(file)
	require.NoError(t, err)
	defer func() { _ = gz.Close() }()

	const maxEntryBytes = 64 << 20
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		clean := filepath.Clean(header.Name)
		require.False(t, filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)),
			"invalid corpus archive entry %q", header.Name)
		target := filepath.Join(dest, clean)
		require.True(t, target == dest || strings.HasPrefix(target, dest+string(os.PathSeparator)),
			"archive entry %q escapes temp dir", header.Name)
		switch header.Typeflag {
		case tar.TypeDir:
			require.NoError(t, os.MkdirAll(target, 0o750)) //nolint:gosec // Target path validated under dest.
		case tar.TypeReg:
			require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o750))               //nolint:gosec // Target path validated under dest.
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // Target path validated under dest.
			require.NoError(t, err)
			_, copyErr := io.Copy(out, io.LimitReader(tr, maxEntryBytes))
			closeErr := out.Close()
			require.NoError(t, copyErr)
			require.NoError(t, closeErr)
		}
	}
	root := filepath.Join(dest, "computation-hash-corpus")
	if _, err := os.Stat(filepath.Join(root, "manifest.json")); err == nil {
		return root
	}
	return dest
}
