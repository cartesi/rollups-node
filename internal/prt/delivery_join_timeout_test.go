// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/stretchr/testify/require"
)

func TestPRTRejectsInvalidReadTimeoutInBothModes(t *testing.T) {
	for _, submission := range []bool{false, true} {
		for _, limit := range []time.Duration{0, -time.Second} {
			cfg := prtStartupConfig(submission)
			cfg.PrtDisputeReadTimeout = limit
			svc, err := Create(t.Context(), &CreateInfo{Config: cfg, Repository: &prtBlockPolicyCreateRepository{}})
			require.ErrorContains(t, err, config.PRT_DISPUTE_READ_TIMEOUT)
			require.Nil(t, svc)
		}
	}
}
