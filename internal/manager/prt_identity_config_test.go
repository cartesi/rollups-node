// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestTemplateFactorySelectsPrtMachineIdentity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		consensus model.Consensus
		want      bool
	}{
		{"authority", model.Consensus_Authority, false},
		{"quorum", model.Consensus_Quorum, false},
		{"prt", model.Consensus_PRT, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectedHash := common.HexToHash("0x123")
			app := &model.Application{
				ConsensusType: tc.consensus, TemplateURI: "identity-template", TemplateHash: expectedHash,
				ExecutionParameters: model.ExecutionParameters{AdvanceMaxDeadline: time.Second},
			}
			runtime := &MockRollupsMachine{HashReturn: machine.Hash(expectedHash)}
			calls := 0
			loader := func(_ context.Context, _ *slog.Logger, cfg *machine.MachineConfig) (machine.Machine, error) {
				calls++
				require.Equal(t, tc.want, cfg.RequirePrtMachineIdentity)
				require.Equal(t, app.ExecutionParameters, cfg.ExecutionParameters)
				require.Equal(t, app.TemplateURI, cfg.Path)
				return runtime, nil
			}
			factory := &DefaultMachineRuntimeFactory{CheckTemplateHash: true, loader: loader}
			loaded, err := factory.CreateMachineRuntime(t.Context(), app, slog.New(slog.NewTextHandler(io.Discard, nil)))
			require.NoError(t, err)
			require.Same(t, runtime, loaded)
			require.Equal(t, 1, calls)
			require.EqualValues(t, 1, runtime.HashCalls.Load())
			require.NoError(t, loaded.Close())
		})
	}
}
