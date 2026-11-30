// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build cgo

package validator

import (
	"context"
	"fmt"
	"log/slog"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/cartesi/rollups-node/test/tooling/prtfixture"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestRootCommitmentMatchesDaveLuaFixture(t *testing.T) {
	fixture, template := prtfixture.Prepare(t)
	for _, table := range fixture.Tables {
		t.Run(fmt.Sprintf("log2step_%d", table.Step), func(t *testing.T) {
			logger := slog.New(slog.DiscardHandler)
			runtime := fixture.Open(t, logger, template)
			t.Cleanup(func() { require.NoError(t, runtime.Close()) })

			app := &model.Application{ID: 1, Name: "report-echo", ConsensusType: model.Consensus_PRT,
				PRTRootLog2Step: &table.Step, Status: model.ApplicationStatus_OK}
			layout, err := app.PRTLayout()
			require.NoError(t, err)
			rows := &daveLuaStateHashRepo{}
			service := &Service{repository: rows}
			service.Logger = logger
			previous := machine.Hash(fixture.TemplateHash)
			for i, raw := range fixture.Inputs {
				result, advanceErr := runtime.Advance(t.Context(), raw, previous, &layout)
				require.NoError(t, advanceErr)
				require.Equal(t, machine.CompletionStatusAccepted, result.Status)
				for _, hash := range result.PeriodicStateHashes {
					rows.append(uint64(i), common.Hash(hash), 1)
				}
				previous, err = runtime.Hash(t.Context())
				require.NoError(t, err)
				if result.PaddingRepetitions != 0 {
					finalEntry := model.FinalStateEntry(common.Hash(previous), layout.BundleHeight())
					rows.append(uint64(i), finalEntry, result.PaddingRepetitions)
				}
			}

			final := common.Hash(previous)
			require.Equal(t, fixture.FinalStateHash, final)
			epoch := &model.Epoch{ApplicationID: app.ID, InputIndexUpperBound: uint64(len(fixture.Inputs)), MachineHash: &final}
			root, _, err := service.buildCommitment(t.Context(), app, epoch, nil)
			require.NoError(t, err)
			require.NotNil(t, root)
			require.Equal(t, table.Root, *root)
		})
	}
}

type daveLuaStateHashRepo struct {
	ValidatorRepository
	rows []model.EpochStateHash
}

func (r *daveLuaStateHashRepo) append(input uint64, hash common.Hash, repetitions uint64) {
	r.rows = append(r.rows, model.EpochStateHash{
		Index: uint64(len(r.rows)), InputIndex: input, MachineHash: hash, Repetitions: repetitions,
	})
}

func (*daveLuaStateHashRepo) UpdateApplicationStatus(_ context.Context, appID int64, status model.ApplicationStatus, reason *string) error {
	return fmt.Errorf("unexpected application %d status write to %s: %s", appID, status, *reason)
}

func (*daveLuaStateHashRepo) ListEpochs(context.Context, string, repository.EpochFilter, repository.Pagination, bool) (
	[]*model.Epoch, uint64, error,
) {
	// This fixture has no stored dispute obligations to report on corruption.
	return nil, 0, nil
}

func (r *daveLuaStateHashRepo) CountEpochStateHashes(context.Context, int64, uint64) (uint64, error) {
	return uint64(len(r.rows)), nil
}

func (r *daveLuaStateHashRepo) ListEpochStateHashes(_ context.Context, _ int64, _ uint64, after *uint64, limit uint64) (
	[]model.EpochStateHash, error,
) {
	var start uint64
	if after != nil {
		start = *after + 1
	}
	end := min(start+limit, uint64(len(r.rows)))
	return r.rows[start:end], nil
}
