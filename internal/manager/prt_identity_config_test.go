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
			if tc.want {
				app.PRTRootLog2Step = new(uint64(29))
			}
			runtime := &MockRollupsMachine{}
			calls := 0
			loader := func(_ context.Context, _ *slog.Logger, cfg *machine.MachineConfig) (machine.Machine, error) {
				calls++
				require.Equal(t, tc.want, cfg.RequirePrtMachineIdentity)
				require.Equal(t, app.ExecutionParameters, cfg.ExecutionParameters)
				require.Equal(t, app.TemplateURI, cfg.Path)
				require.Equal(t, new(machine.Hash(expectedHash)), cfg.ExpectedTemplateRoot)
				return runtime, nil
			}
			factory := &DefaultMachineRuntimeFactory{loader: loader}
			loaded, err := factory.CreateMachineRuntime(t.Context(), app, slog.New(slog.NewTextHandler(io.Discard, nil)))
			require.NoError(t, err)
			require.Same(t, runtime, loaded)
			require.Equal(t, 1, calls)
			require.NoError(t, loaded.Close())
		})
	}
}

// The template runtime must take the advance limits and the layout from the application.
func TestTemplateFactoryRequiresPRTLayout(t *testing.T) {
	app := &model.Application{Name: "missing-step", ConsensusType: model.Consensus_PRT, TemplateURI: "identity-template"}
	factory := &DefaultMachineRuntimeFactory{loader: func(context.Context, *slog.Logger, *machine.MachineConfig) (machine.Machine, error) {
		t.Fatal("a PRT runtime without its layout must not load")
		return nil, nil
	}}
	_, err := factory.CreateMachineRuntime(t.Context(), app, slog.New(slog.DiscardHandler))
	require.ErrorContains(t, err, "has no PRT root log2step")
}
