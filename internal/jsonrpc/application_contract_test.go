// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package jsonrpc

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/stretchr/testify/require"
)

const testRPCVersion = "2.0"

func TestDiscoverySchemaApplicationInputBox(t *testing.T) {
	data, err := discoverSpec.ReadFile("jsonrpc-discover.json")
	require.NoError(t, err)

	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(data, &spec))

	properties := spec.Components.Schemas["Application"].Properties
	require.Contains(t, properties, "iinputbox_address")
	require.NotContains(t, properties, "data_availability")
}

type applicationVerificationRepository struct {
	repository.Repository
	app *model.Application
}

func (r *applicationVerificationRepository) GetApplication(_ context.Context, name string) (*model.Application, error) {
	if name != r.app.Name {
		return nil, nil
	}
	return r.app, nil
}

func (r *applicationVerificationRepository) ListApplications(
	context.Context, repository.ApplicationFilter, repository.Pagination, bool,
) ([]*model.Application, uint64, error) {
	return []*model.Application{r.app}, 1, nil
}

func TestApplicationVerificationJSON(t *testing.T) {
	const (
		getApplicationMethod   = "cartesi_getApplication"
		listApplicationsMethod = "cartesi_listApplications"
	)
	for _, test := range []struct {
		name         string
		verification model.ApplicationVerifications
		want         string
	}{
		{name: "absent", want: `{"registration":null,"dispute_deployment":null}`},
		{
			name: "mismatch",
			verification: model.ApplicationVerifications{
				Registration:      &model.ApplicationVerification{Result: model.VerificationMismatch, Cause: new("input_box"), Block: 42},
				DisputeDeployment: &model.ApplicationVerification{Result: model.VerificationMismatch, Cause: new("marchid"), Block: 51},
			},
			want: `{
				"registration":{"result":"MISMATCH","cause":"input_box","block":"0x2a"},
				"dispute_deployment":{"result":"MISMATCH","cause":"marchid","block":"0x33"}
			}`,
		},
	} {
		for _, method := range []string{getApplicationMethod, listApplicationsMethod} {
			t.Run(method+"/"+test.name, func(t *testing.T) {
				app := &model.Application{Name: "fixture-app", Enabled: true, Status: model.ApplicationStatus_OK,
					ConsensusType: model.Consensus_PRT, Verification: test.verification}
				s := &Service{repository: &applicationVerificationRepository{app: app}, handlers: cloneDispatchTable(jsonrpcHandlers)}
				params := json.RawMessage(`{}`)
				if method == getApplicationMethod {
					params = json.RawMessage(`{"application":"fixture-app"}`)
				}
				var output bytes.Buffer
				req := RPCRequest{JSONRPC: testRPCVersion, Method: method, ID: json.RawMessage(`1`), Params: params}
				request := httptest.NewRequestWithContext(t.Context(), "POST", "/rpc", nil)
				require.NoError(t, s.handleRequest(&output, request, req))
				var response struct {
					Result struct{ Data json.RawMessage }
					Error  *RPCError
				}
				require.NoError(t, json.Unmarshal(output.Bytes(), &response))
				require.Nil(t, response.Error)
				data := response.Result.Data
				if method == listApplicationsMethod {
					var apps []json.RawMessage
					require.NoError(t, json.Unmarshal(data, &apps))
					require.Len(t, apps, 1)
					data = apps[0]
				}
				var projection struct {
					Status       string
					Enabled      bool
					Verification json.RawMessage
				}
				require.NoError(t, json.Unmarshal(data, &projection))
				require.Equal(t, "OK", projection.Status)
				require.True(t, projection.Enabled)
				require.JSONEq(t, test.want, string(projection.Verification))
			})
		}
	}
}
