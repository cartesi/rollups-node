// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

// Package nodeports gives the ports of the node that the integration tests
// start on the host. CARTESI_TEST_NODE_BASE_PORT moves all of them together,
// so that several test runs can use one host at the same time. Without the
// variable the base is 10000, and the ports are the defaults of the node
// configuration.
package nodeports

import (
	"fmt"
	"os"
	"slices"
	"strconv"
)

// BaseEnv names the base port of the test node.
const BaseEnv = "CARTESI_TEST_NODE_BASE_PORT"

// DefaultBase gives the default ports of the node configuration.
const DefaultBase = 10000

// The offset of each listener of the test node from the base port.
const (
	NodeTelemetry      = 0 // the standalone node
	EvmReaderTelemetry = 1
	AdvancerTelemetry  = 2
	ValidatorTelemetry = 3
	ClaimerTelemetry   = 4
	JSONRPCTelemetry   = 5
	PrtTelemetry       = 6
	JSONRPCAPI         = 11
	InspectAPI         = 12
)

// Offsets lists every listener of a test node in the two topologies.
var Offsets = []int{NodeTelemetry, EvmReaderTelemetry, AdvancerTelemetry, ValidatorTelemetry, ClaimerTelemetry,
	JSONRPCTelemetry, PrtTelemetry, JSONRPCAPI, InspectAPI}

// Address is the listen address of offset from base, in the form of the node
// configuration.
func Address(base, offset int) string {
	return fmt.Sprintf(":%d", base+offset)
}

// JSONRPCURL is the URL of the JSON-RPC API of the test node at base.
func JSONRPCURL(base int) string {
	return fmt.Sprintf("http://localhost:%d/rpc", base+JSONRPCAPI)
}

// InspectURL is the URL of the inspect API of the test node at base.
func InspectURL(base int) string {
	return fmt.Sprintf("http://localhost:%d", base+InspectAPI)
}

// Base reads the base port from BaseEnv. The base must leave room for the
// highest offset below port 65535.
func Base() (int, error) {
	value := os.Getenv(BaseEnv)
	if value == "" {
		return DefaultBase, nil
	}
	highest := (1<<16 - 1) - slices.Max(Offsets)
	base, err := strconv.Atoi(value)
	if err != nil || base < 1 || base > highest {
		return 0, fmt.Errorf("%s=%q must be a port from 1 to %d", BaseEnv, value, highest)
	}
	return base, nil
}
