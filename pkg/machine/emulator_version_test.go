// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/stretchr/testify/require"
)

func TestEmulatorRuntimeVersionMustMatchBuildMajorAndMinor(t *testing.T) {
	const build model.EmulatorVersion = 22000
	require.NoError(t, checkEmulatorVersion(build, build))
	require.NoError(t, checkEmulatorVersion(build, 22007))
	for _, runtime := range []model.EmulatorVersion{0, 23000, 1022000} {
		err := checkEmulatorVersion(build, runtime)
		require.ErrorContains(t, err, build.String())
		require.ErrorContains(t, err, runtime.String())
	}
}
