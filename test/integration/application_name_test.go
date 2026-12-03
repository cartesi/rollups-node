// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"testing"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The CLI reads an argument that starts with 0x or 0X as an application
// address, so "app register" and "deploy application" must refuse such a
// name. Register refuses it before any chain call; deploy refuses it before
// any transaction. No row is stored. Every CLI command of the test reaches
// Anvil through a recorder of the JSON-RPC methods.
func TestApplicationNameAddressPrefix(t *testing.T) {
	ctx := t.Context()
	recorder := startRPCMethodRecorder(t, envOrDefault(config.BLOCKCHAIN_HTTP_ENDPOINT, "http://localhost:8545"))
	t.Setenv(config.BLOCKCHAIN_HTTP_ENDPOINT, recorder.url)
	dsn, err := config.GetDatabaseConnection()
	require.NoError(t, err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	require.NoError(t, err)
	t.Cleanup(repo.Close)
	noApplication := func(t *testing.T, nameOrAddress string) {
		t.Helper()
		app, err := repo.GetApplication(ctx, nameOrAddress)
		assert.NoError(t, err)
		assert.Nil(t, app, "application %s", nameOrAddress)
	}

	// An application contract with no registration. The recorder sees the
	// transaction of its deployment.
	dappPath := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	address, err := deployApplication(ctx, uniqueAppName("address-prefix"), dappPath, "--salt", uniqueSalt(), "--register=false")
	require.NoError(t, err)
	require.Contains(t, recorder.take(), "eth_sendRawTransaction")

	const reason = "must not start with 0x or 0X"
	for _, name := range []string{"0xabc", "0Xabc"} {
		t.Run("register "+name, func(t *testing.T) {
			_, err := runCLI(ctx, "app", "register", "-n", name, "-a", address, "-t", dappPath)
			require.True(t, isCLIExitError(err), "register must fail: %v", err)
			assert.ErrorContains(t, err, reason)
			assert.Empty(t, recorder.take(), "register must not call the chain")
			noApplication(t, name)
			noApplication(t, address)
		})
		t.Run("deploy "+name, func(t *testing.T) {
			_, err := deployApplication(ctx, name, dappPath, "--salt", uniqueSalt())
			require.True(t, isCLIExitError(err), "deploy must fail: %v", err)
			assert.ErrorContains(t, err, reason)
			assert.NotContains(t, recorder.take(), "eth_sendRawTransaction", "deploy must not send a transaction")
			noApplication(t, name)
		})
	}
}

// rpcMethodRecorder sends each JSON-RPC request to the upstream endpoint
// unchanged and records its method, or the method of each request in a batch.
type rpcMethodRecorder struct {
	url string

	mu      sync.Mutex
	methods []string
}

func startRPCMethodRecorder(t *testing.T, upstream string) *rpcMethodRecorder {
	t.Helper()
	target, err := url.Parse(upstream)
	require.NoError(t, err)
	forward := httputil.NewSingleHostReverseProxy(target)
	recorder := &rpcMethodRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		recorder.record(body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	recorder.url = server.URL
	return recorder
}

// record keeps the methods of one request body. A body that is not JSON-RPC
// is kept as "unparsed", so that it also counts as a chain call.
func (r *rpcMethodRecorder) record(body []byte) {
	type call struct{ Method string }
	var calls []call
	if json.Unmarshal(body, &calls) != nil {
		var single call
		if json.Unmarshal(body, &single) != nil || single.Method == "" {
			single.Method = "unparsed"
		}
		calls = []call{single}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range calls {
		r.methods = append(r.methods, c.Method)
	}
}

// take returns the recorded methods and clears the record.
func (r *rpcMethodRecorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	methods := r.methods
	r.methods = nil
	return methods
}
