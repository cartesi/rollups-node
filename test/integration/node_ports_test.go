// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

// The CLI helpers run without endtoendtests, so this file has no build tag.

package integration

import "github.com/cartesi/rollups-node/test/tooling/nodeports"

// nodeBasePort is the base port of the test node (nodeports.BaseEnv). An
// invalid value stops the run.
func nodeBasePort() int {
	base, err := nodeports.Base()
	if err != nil {
		panic(err)
	}
	return base
}

// nodeListenAddress is the listen address of one listener of the test node.
func nodeListenAddress(offset int) string {
	return nodeports.Address(nodeBasePort(), offset)
}

// jsonrpcAPIURL is the JSON-RPC API of the test node. An explicit
// CARTESI_JSONRPC_API_URL keeps its meaning.
func jsonrpcAPIURL() string {
	return envOrDefault("CARTESI_JSONRPC_API_URL", nodeports.JSONRPCURL(nodeBasePort()))
}

// inspectURL is the inspect API of the test node. An explicit
// CARTESI_INSPECT_URL keeps its meaning.
func inspectURL() string {
	return envOrDefault("CARTESI_INSPECT_URL", nodeports.InspectURL(nodeBasePort()))
}

// nodeAPIURLEnv gives a CLI process the API URLs of the test node.
func nodeAPIURLEnv() []string {
	return []string{"CARTESI_JSONRPC_API_URL=" + jsonrpcAPIURL(), "CARTESI_INSPECT_URL=" + inspectURL()}
}

// standaloneNodeListenEnv gives the standalone node the listen addresses of
// the base port. An address that the environment names keeps its value.
func standaloneNodeListenEnv() []string {
	listen := func(key string, offset int) string {
		return key + "=" + envOrDefault(key, nodeListenAddress(offset))
	}
	return []string{
		listen("CARTESI_NODE_TELEMETRY_ADDRESS", nodeports.NodeTelemetry),
		listen("CARTESI_JSONRPC_API_ADDRESS", nodeports.JSONRPCAPI),
		listen("CARTESI_INSPECT_ADDRESS", nodeports.InspectAPI),
	}
}
