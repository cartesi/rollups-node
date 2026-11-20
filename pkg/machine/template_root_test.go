// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

// Load compares an expected template root before it reads the yield. An image
// with a different root fails as a mismatch, whatever its yield. An image with
// the expected root, or a load without an expected root, gets the result of its yield.
func TestLoadComparesTemplateRootBeforeYield(t *testing.T) {
	require.NoError(t, ValidateEmulatorComputationHashLimits())
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tc := range []struct {
		name     string
		reason   uint64
		yieldErr error // nil for the accepted yield
	}{
		{"accepted yield", uint64(ManualYieldReasonAccepted), nil},
		{"rejected yield", uint64(ManualYieldReasonRejected), ErrRejected},
		{"exception yield", uint64(ManualYieldReasonException), ErrException},
		{"unexpected yield", 9, ErrUnexpectedYield},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := uint64(2)<<56 | uint64(1)<<48 | tc.reason<<32 | HashSize
			path, root := storeManualYieldArchive(t, header, make([]byte, HashSize))
			other := root
			other[0] ^= 1

			for _, expected := range []*Hash{nil, &root} {
				config := DefaultConfig(path)
				config.ExpectedTemplateRoot = expected
				loaded, err := Load(t.Context(), logger, config)
				if tc.yieldErr == nil {
					require.NoError(t, err)
					require.NoError(t, loaded.Close())
					continue
				}
				require.ErrorIs(t, err, tc.yieldErr)
				require.Nil(t, loaded)
			}

			config := DefaultConfig(path)
			config.ExpectedTemplateRoot = &other
			loaded, err := Load(t.Context(), logger, config)
			require.Nil(t, loaded)
			var mismatch *TemplateRootMismatch
			require.ErrorAs(t, err, &mismatch)
			require.Equal(t, TemplateRootMismatch{Expected: other, Observed: root}, *mismatch)
			for _, yieldErr := range []error{ErrNotAtManualYield, ErrRejected, ErrException, ErrUnexpectedYield} {
				require.NotErrorIs(t, err, yieldErr)
			}
			var snapshotMismatch *SnapshotRootMismatch
			require.False(t, errors.As(err, &snapshotMismatch), "a template mismatch is not a snapshot corruption")
		})
	}
}
