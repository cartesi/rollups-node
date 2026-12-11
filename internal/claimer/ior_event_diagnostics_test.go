// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"errors"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestIORAcceptedEventDiagnosticsRequireCommittedIOR(t *testing.T) {
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		for _, computed := range []bool{false, true} {
			for _, cause := range []string{claimerHealthyRootState, "value", "length"} {
				invalid := cause != claimerHealthyRootState
				for _, writeFails := range []bool{false, true} {
					name := consensus.String() + "/staged"
					if computed {
						name = consensus.String() + "/computed"
					}
					name += "/" + cause
					if writeFails {
						name += "/write fails"
					}
					t.Run(name, func(t *testing.T) {
						s, repo, _, app, logs := newIORDiagnosticFixture(t)
						app.ConsensusType = consensus
						epoch := makeStagedEpoch(app, 3, 80)
						if computed {
							epoch = makeComputedEpoch(app, 3)
						}
						switch cause {
						case "value":
							epoch.CalculatedOutputsRoot = new(common.HexToHash("0xdecaf"))
						case "length":
							epoch.HtifTohostDataBlock[16] = 31
						}
						declared, calculated := *epoch.TxBufferDataBlock, *epoch.CalculatedOutputsRoot
						event := repository.EpochEvent{Block: claimerIORObservedBlock - 1, TransactionHash: common.HexToHash("0xacce9")}
						if writeFails {
							// An unavailable fact must not become an accepted IOR notice.
							repo.readErr = errors.New("acceptance projection unavailable")
						} else {
							epoch.Status = model.EpochStatus_ClaimAccepted
							epoch.AcceptedAtBlock, epoch.AcceptedTransactionHash = &event.Block, &event.TransactionHash
							repo.covering = &repository.CoveringClaimAcceptance{WindowEnd: epoch.LastBlock, EpochEvent: event}
						}
						err := s.observeClaimDiagnostic(t.Context(), app, epoch, claimerIORObservedBlock)
						if invalid {
							require.ErrorIs(t, err, repo.readErr)
						} else {
							require.NoError(t, err)
						}
						records := claimerIORRecords(t, logs, claimerIORAccepted)
						if writeFails || !invalid {
							require.Empty(t, records, "a failed write or healthy result must not report accepted IOR")
						} else {
							require.Len(t, records, 1)
							record := records[0]
							require.Equal(t, "ERROR", record["level"])
							require.Equal(t, "claim_facts", record["observation_source"])
							require.Equal(t, float64(claimerIORObservedBlock), record["observation_block"])
							require.Equal(t, float64(event.Block), record["accepted_at_block"])
							require.Equal(t, event.TransactionHash.Hex(), record["accepted_transaction"])
							require.Equal(t, float64(epoch.Index), record["epoch_index"])
							require.Equal(t, declared.Hex(), record["declared_outputs_root"])
							require.Equal(t, calculated.Hex(), record["calculated_outputs_root"])
						}
						require.Equal(t, declared, *epoch.TxBufferDataBlock)
						require.Equal(t, calculated, *epoch.CalculatedOutputsRoot)
						require.Equal(t, model.ApplicationStatus_OK, app.Status)
						require.Zero(t, repo.statusCalls)
					})
				}
			}
		}
	}
}
