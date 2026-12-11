// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"net"
	"testing"

	"github.com/cartesi/rollups-node/test/tooling/nodeports"
	"github.com/stretchr/testify/require"
)

// The listeners of the multiprocess preflight after the node telemetry, at
// the default base port and at base port 20000.
var (
	defaultServicePorts = []string{"localhost:10001", "localhost:10002", "localhost:10003", "localhost:10004",
		"localhost:10005", "localhost:10006", "localhost:10011", "localhost:10012"}
	movedServicePorts = []string{"localhost:20001", "localhost:20002", "localhost:20003", "localhost:20004",
		"localhost:20005", "localhost:20006", "localhost:20011", "localhost:20012"}
)

func TestNodeTelemetryAddresses(t *testing.T) {
	for _, test := range []struct {
		name       string
		base       string
		configured string
		want       string
		services   []string
	}{
		{name: "default", want: "localhost:10000", services: defaultServicePorts},
		{name: "configured port", configured: ":19000", want: "localhost:19000", services: defaultServicePorts},
		{name: "configured host", configured: "127.0.0.1:19000", want: "127.0.0.1:19000", services: defaultServicePorts},
		{name: "configured IPv6", configured: "[::1]:19000", want: "[::1]:19000", services: defaultServicePorts},
		{name: "base port", base: "20000", want: "localhost:20000", services: movedServicePorts},
		{name: "base port and configured port", base: "20000", configured: ":19000", want: "localhost:19000",
			services: movedServicePorts},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(nodeports.BaseEnv, test.base)
			t.Setenv("CARTESI_NODE_TELEMETRY_ADDRESS", test.configured)
			require.Equal(t, test.want, nodeTelemetryAddress())
			require.Equal(t, append([]string{test.want}, test.services...), multiNodeListenAddresses(),
				"only the stale standalone endpoint follows the node configuration")
		})
	}
	t.Run("listen addresses and URLs follow the base port", testNodeAPIAddresses)
}

// The API URLs and the listen addresses of both topologies follow the base
// port. An explicit URL keeps its meaning, and so does an explicit listen
// address of the standalone node.
func testNodeAPIAddresses(t *testing.T) {
	for _, key := range []string{"CARTESI_JSONRPC_API_URL", "CARTESI_INSPECT_URL", "CARTESI_NODE_TELEMETRY_ADDRESS",
		"CARTESI_JSONRPC_API_ADDRESS", "CARTESI_INSPECT_ADDRESS"} {
		t.Setenv(key, "")
	}
	t.Setenv(nodeports.BaseEnv, "")
	require.Equal(t, "http://localhost:10011/rpc", jsonrpcAPIURL())
	require.Equal(t, "http://localhost:10012", inspectURL())
	require.Equal(t, []string{"CARTESI_NODE_TELEMETRY_ADDRESS=:10000", "CARTESI_JSONRPC_API_ADDRESS=:10011",
		"CARTESI_INSPECT_ADDRESS=:10012"}, standaloneNodeListenEnv())

	t.Setenv(nodeports.BaseEnv, "20000")
	require.Equal(t, []string{"CARTESI_JSONRPC_API_URL=http://localhost:20011/rpc",
		"CARTESI_INSPECT_URL=http://localhost:20012"}, nodeAPIURLEnv())
	require.Equal(t, []string{"CARTESI_NODE_TELEMETRY_ADDRESS=:20000", "CARTESI_JSONRPC_API_ADDRESS=:20011",
		"CARTESI_INSPECT_ADDRESS=:20012"}, standaloneNodeListenEnv())
	services := map[string]multiService{}
	for _, service := range multiNodeServices() {
		services[service.name] = service
	}
	for name, telemetry := range map[string]string{
		"cartesi-rollups-evm-reader": ":20001", "cartesi-rollups-advancer": ":20002",
		"cartesi-rollups-validator": ":20003", "cartesi-rollups-claimer": ":20004",
		"cartesi-rollups-jsonrpc-api": ":20005", "cartesi-rollups-prt": ":20006",
	} {
		require.Equal(t, telemetry, services[name].telemetryAddr, name)
		require.Contains(t, services[name].extraEnv[0], "_TELEMETRY_ADDRESS="+telemetry, name)
	}
	require.Len(t, services, 6)
	require.Contains(t, services["cartesi-rollups-advancer"].extraEnv, "CARTESI_INSPECT_ADDRESS=:20012")
	require.Contains(t, services["cartesi-rollups-jsonrpc-api"].extraEnv, "CARTESI_JSONRPC_API_ADDRESS=:20011")

	t.Setenv("CARTESI_JSONRPC_API_URL", "http://127.0.0.1:19011/rpc")
	t.Setenv("CARTESI_INSPECT_ADDRESS", ":19012")
	require.Equal(t, "http://127.0.0.1:19011/rpc", jsonrpcAPIURL())
	require.Equal(t, []string{"CARTESI_NODE_TELEMETRY_ADDRESS=:20000", "CARTESI_JSONRPC_API_ADDRESS=:20011",
		"CARTESI_INSPECT_ADDRESS=:19012"}, standaloneNodeListenEnv())
}

func TestMultiNodePreflightConfiguredAddress(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	address := listener.Addr().String()
	t.Setenv("CARTESI_NODE_TELEMETRY_ADDRESS", address)

	require.False(t, nodePortAvailable(), "standalone detection must check the configured listener")
	require.EqualError(t, preflightMultiNodePorts(),
		"cannot start multiprocess node: "+address+" is already in use")
}
