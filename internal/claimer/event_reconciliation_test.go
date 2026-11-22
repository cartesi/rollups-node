// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"context"
	"errors"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestEventOnlyReconciliationSurvivesPagingAndRestartAfterStageWriteFailure(t *testing.T) {
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		t.Run(consensus.String(), func(t *testing.T) {
			observer, repo, chain, _ := observerFixture(t)
			repo.apps = nil
			for id := int64(1); id <= 17; id++ {
				app, _ := deliveryApplication(id, consensus)
				repo.apps = append(repo.apps, app)
			}
			failStageOnce := true
			repo.storeFactHook = func(id int64, _, _ uint64, _ []repository.ClaimFact) error {
				if failStageOnce && id == 1 {
					failStageOnce = false
					return errors.New("stage commit unavailable")
				}
				return nil
			}
			fact := observerFact(39, 60, common.HexToHash("0xabc"), common.HexToHash("0x54"))
			repo.roots[39] = readyRoots(fact.Key.Machine, fact.Outputs)
			chain.scan = func(_ context.Context, _ *model.Application, cursor uint64, _ *claimRead) (*claimScan, error) {
				require.Zero(t, cursor)
				return observerBatch(100, fact), nil
			}
			_, err := observer.observe(t.Context(), 100)
			require.NoError(t, err)
			require.Zero(t, repo.factCoverage[1])
			require.Empty(t, repo.facts[1])
			require.EqualValues(t, 100, repo.factCoverage[2], "a failed stage transaction cannot block the sibling")
			restarted := &independentClaimObserver{
				repository: repo, blockchain: chain, logger: observer.logger, policy: observer.policy, budget: observer.budget,
			}
			acceptance := observedClaim{Key: fact.Key, Outputs: fact.Outputs,
				Acceptance: &types.Log{BlockNumber: 110, TxHash: common.HexToHash("0xdef")}}
			chain.scan = func(_ context.Context, _ *model.Application, cursor uint64, _ *claimRead) (*claimScan, error) {
				switch cursor {
				case 0:
					return observerBatch(110, fact, acceptance), nil
				case 100:
					return observerBatch(110, acceptance), nil
				default:
					return nil, nil
				}
			}
			for range 3 {
				_, err := restarted.observe(t.Context(), 110)
				require.NoError(t, err)
			}
			for _, app := range repo.apps {
				require.EqualValues(t, 110, repo.factCoverage[app.ID])
				require.EqualValues(t, 110, repo.safe[app.ID])
				last := repo.facts[app.ID][len(repo.facts[app.ID])-1]
				require.Equal(t, acceptance.Acceptance.TxHash, last.Acceptance.TransactionHash)
				require.Equal(t, model.ApplicationStatus_OK, app.Status)
			}
		})
	}
}
