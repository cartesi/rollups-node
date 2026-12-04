// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

// Command listports prints the ports of the test node, one for each line, from
// CARTESI_TEST_NODE_BASE_PORT. The Makefile uses it to find listeners that an
// earlier run left on these ports.
package main

import (
	"fmt"
	"os"

	"github.com/cartesi/rollups-node/test/tooling/nodeports"
)

func main() {
	base, err := nodeports.Base()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for _, offset := range nodeports.Offsets {
		fmt.Println(base + offset)
	}
}
