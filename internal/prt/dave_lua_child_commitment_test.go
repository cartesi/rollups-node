// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"fmt"
	"log/slog"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/cartesi/rollups-node/test/tooling/prtfixture"
	"github.com/stretchr/testify/require"
)

func TestChildCommitmentMatchesDaveLuaFixture(t *testing.T) {
	fixture, template := prtfixture.Prepare(t)
	for _, table := range fixture.Tables {
		t.Run(fmt.Sprintf("log2step_%d", table.Step), func(t *testing.T) {
			logger := slog.New(slog.DiscardHandler)
			app := &model.Application{ID: 1, ConsensusType: model.Consensus_PRT,
				PRTRootLog2Step: &table.Step, TemplateHash: fixture.TemplateHash}
			epoch := &model.Epoch{ApplicationID: app.ID, InputIndexUpperBound: uint64(len(fixture.Inputs))}
			const disputedInput = 1
			// JSON uses zero-based indices. boundary[1] is the state of input
			// 0 after acceptance, before the disputed input starts.
			inputs := daveLuaInputs{
				{EpochApplicationID: app.ID, RawData: fixture.Inputs[0],
					Status: model.InputCompletionStatus_Accepted, MachineHash: &fixture.Boundary[disputedInput]},
				{EpochApplicationID: app.ID, Index: disputedInput, RawData: fixture.Inputs[disputedInput],
					Status: model.InputCompletionStatus_Accepted, MachineHash: &fixture.FinalStateHash},
			}
			replay := disputeReplay{
				inputs: inputs,
				loader: daveLuaBoundaryLoader{open: func() machine.Machine { return fixture.Open(t, logger, template) }},
				logger: logger,
			}
			descriptor := &model.Tournament{ApplicationID: app.ID, Level: 1, MaxLevel: 1,
				Kind: model.TournamentKindLeaf, Height: table.Step, BaseCycle: table.ChildBase, InitialHash: table.ChildInitial}
			tree, err := replay.buildChildTree(t.Context(), app, epoch, descriptor, table.ChildFinal)
			require.NoError(t, err)
			root, err := tree.subtree(t.Context(), 0, descriptor.Height)
			require.NoError(t, err)
			require.Equal(t, table.Child, root)
		})
	}
}

type daveLuaInputs []model.Input

func (inputs daveLuaInputs) GetInput(_ context.Context, _ string, index uint64) (*model.Input, error) {
	if index >= uint64(len(inputs)) {
		return nil, repository.ErrNotFound
	}
	return &inputs[index], nil
}

type daveLuaBoundaryLoader struct {
	open func() machine.Machine
}

func (l daveLuaBoundaryLoader) LoadNearest(
	context.Context, *model.Application, string, uint64, uint64,
) (machine.Machine, uint64, error) {
	return nil, 0, snapshot.ErrNoBoundary
}

func (l daveLuaBoundaryLoader) OpenTemplate(context.Context, *model.Application) (machine.Machine, error) {
	return l.open(), nil
}
