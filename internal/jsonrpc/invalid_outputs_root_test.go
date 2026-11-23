// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package jsonrpc

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

type invalidOutputsRootAPIRepository struct {
	repository.Repository
	app   *model.Application
	input *model.Input
	epoch *model.Epoch
}

func (r *invalidOutputsRootAPIRepository) GetApplication(context.Context, string) (*model.Application, error) {
	return r.app, nil
}

func (r *invalidOutputsRootAPIRepository) GetInput(context.Context, string, uint64) (*model.Input, error) {
	return r.input, nil
}

func (r *invalidOutputsRootAPIRepository) GetEpoch(context.Context, string, uint64) (*model.Epoch, error) {
	return r.epoch, nil
}

func TestInvalidOutputsRootAPIResponses(t *testing.T) {
	root := common.HexToHash("0xcafe")
	repo := &invalidOutputsRootAPIRepository{
		app:   &model.Application{Name: "invalid-root", Status: model.ApplicationStatus_OK},
		input: &model.Input{Index: 7, Status: model.InputCompletionStatus_Accepted},
		epoch: &model.Epoch{
			Index: 3, Status: model.EpochStatus_ClaimComputed,
			TxBufferDataBlock: &root, CalculatedOutputsRoot: &root,
			IflagsYDataBlock:    new(common.Hash{8: 1}),
			HtifTohostDataBlock: new(common.Hash{16: 31, 20: 1, 22: 1, 23: 2}),
		},
	}
	s := &Service{repository: repo}
	s.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tc := range []struct {
		method string
		params string
		status string
		cause  string
	}{
		{method: "cartesi_getApplication", params: `{"application":"invalid-root"}`, status: "OK"},
		{method: "cartesi_getInput", params: `{"application":"invalid-root","input_index":"0x7"}`, status: "ACCEPTED"},
		{
			method: "cartesi_getEpoch", params: `{"application":"invalid-root","epoch_index":"0x3"}`,
			status: "CLAIM_COMPUTED", cause: "length",
		},
	} {
		t.Run(tc.method, func(t *testing.T) {
			result, err := jsonrpcHandlers[tc.method](s, httptest.NewRequest(http.MethodPost, "/", nil),
				RPCRequest{Params: json.RawMessage(tc.params)})
			require.NoError(t, err)
			encoded, err := json.Marshal(result)
			require.NoError(t, err)
			var response struct {
				Data struct {
					Status             string  `json:"status"`
					Reason             *string `json:"reason"`
					InvalidOutputsRoot string  `json:"invalid_outputs_root"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(encoded, &response))
			require.Equal(t, tc.status, response.Data.Status)
			require.Equal(t, tc.cause, response.Data.InvalidOutputsRoot)
			require.Nil(t, response.Data.Reason)
		})
	}
}

func TestDiscoveryDeclaresInvalidOutputsRoot(t *testing.T) {
	data, err := discoverSpec.ReadFile("jsonrpc-discover.json")
	require.NoError(t, err)
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					OneOf []struct {
						Type string   `json:"type"`
						Enum []string `json:"enum"`
					} `json:"oneOf"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(data, &spec))
	field, ok := spec.Components.Schemas["Epoch"].Properties["invalid_outputs_root"]
	require.True(t, ok)
	require.Len(t, field.OneOf, 2)
	branches := make(map[string][]string, 2)
	for _, branch := range field.OneOf {
		branches[branch.Type] = branch.Enum
	}
	require.Contains(t, branches, "null")
	require.Empty(t, branches["null"])
	require.ElementsMatch(t, []string{"length", "value"}, branches["string"])
}

func TestGetPRTEpochReturnsStageEvidenceAfterLoss(t *testing.T) {
	transaction := common.HexToHash("0xcafe")
	repo := &invalidOutputsRootAPIRepository{
		epoch: &model.Epoch{Index: 3, Status: model.EpochStatus_ClaimLost,
			StagedAtBlock: new(uint64(42)), StagedTransactionHash: &transaction},
	}
	s := &Service{repository: repo}
	s.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	result, err := handleGetEpoch(s, httptest.NewRequest(http.MethodPost, "/", nil), RPCRequest{
		Params: json.RawMessage(`{"application":"dave","epoch_index":"0x3"}`),
	})
	require.NoError(t, err)
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	var response struct {
		Data struct {
			Status      string      `json:"status"`
			Block       string      `json:"staged_at_block"`
			Transaction common.Hash `json:"staged_transaction_hash"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(encoded, &response))
	require.Equal(t, "CLAIM_LOST", response.Data.Status)
	require.Equal(t, "0x2a", response.Data.Block)
	require.Equal(t, transaction, response.Data.Transaction)
}
