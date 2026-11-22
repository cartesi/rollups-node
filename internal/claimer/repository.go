// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"context"

	"github.com/cartesi/rollups-node/internal/repository"
)

type claimCandidateRepository interface {
	SelectClaimsToPublishPage(context.Context, repository.ClaimCursor, uint64) (repository.ClaimPage, error)
}
