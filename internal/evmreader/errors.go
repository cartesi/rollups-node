// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import "github.com/cartesi/rollups-node/pkg/ethutil"

// errContractNotDeployedAtBlock means that the view at the observation block
// does not show a contract yet. The shared deployment reads of ethutil return it.
var errContractNotDeployedAtBlock = ethutil.ErrContractNotDeployedAtBlock
