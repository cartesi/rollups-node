// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func watchVote(api *watchRPCHistory, block uint64, index uint, sender common.Address, machine, outputs common.Hash) types.Log {
	record := watchLog(api, watchSubmitTopic, big.NewInt(29), block, index)
	record.Topics = []common.Hash{watchSubmitTopic, common.BytesToHash(sender.Bytes()), common.BytesToHash(api.app.Bytes())}
	copy(record.Data[32:64], outputs[:])
	copy(record.Data[64:96], machine[:])
	record.TxIndex = index
	record.TxHash = common.HexToHash("0x4")
	record.TxHash[31] = byte(index + 1) //nolint:gosec // Fixtures use small log indices.
	return record
}

func watchAcceptedAfterStage(api *watchRPCHistory, at uint64) types.Log {
	event := watchLog(api, watchAcceptTopic, big.NewInt(29), at, 1)
	api.logs = append(api.logs, event)
	api.counterAt = func(block uint64) (*big.Int, *big.Int, error) {
		staged, accepted := new(big.Int), new(big.Int)
		if block >= 40 {
			staged.SetUint64(1)
		}
		if block >= at {
			accepted.SetUint64(1)
		}
		return staged, accepted, nil
	}
	api.claimAt = func(*big.Int) (uint8, *big.Int) { return claimStatusAccepted, big.NewInt(40) }
	return event
}

func certifiedStagePrefix(api *watchRPCHistory) *claimRead {
	return &claimRead{
		At:     txsender.BlockRef{Number: 40, Hash: api.header(40).Hash()},
		Staged: big.NewInt(1), Accepted: new(big.Int),
	}
}

func requireAtomicIORFacts(t *testing.T, errForWrite error) {
	t.Helper()
	o, r, chain, app := observerFixture(t)
	r.storeFactErr = errForWrite
	fact := observerFact(29, 40, common.HexToHash("0xab"), common.HexToHash("0xcd"))
	fact.Acceptance = &types.Log{BlockNumber: 41, TxHash: common.HexToHash("0x41")}
	chain.scan = func(_ context.Context, _ *model.Application, cursor uint64, _ *claimRead) (*claimScan, error) {
		require.Zero(t, cursor, "retry starts at the previous cursor")
		return observerBatch(100, fact), nil
	}
	_, err := o.observe(t.Context(), 100)
	require.NoError(t, err)
	if errForWrite != nil {
		require.Zero(t, r.factCoverage[app.ID])
		require.Empty(t, r.facts[app.ID])
		require.Zero(t, r.safe[app.ID])
		require.Empty(t, o.apps[app.ID].pending)
		r.storeFactErr = nil
		_, err = o.observe(t.Context(), 100)
		require.NoError(t, err)
	}
	require.EqualValues(t, 100, r.factCoverage[app.ID])
	require.EqualValues(t, 39, r.safe[app.ID], "facts commit while comparison waits for local proof")
	require.Len(t, r.facts[app.ID], 1)
	require.Equal(t, fact.Acceptance.TxHash, r.facts[app.ID][0].Acceptance.TransactionHash)
}

func requireMissingIOREventDoesNotAdvance(t *testing.T, acceptance bool, failure error) {
	t.Helper()
	chain, api, app := newClaimScanHistory(t)
	var previous *claimRead
	if acceptance {
		watchAcceptedAfterStage(api, 41)
		previous = certifiedStagePrefix(api)
	}
	api.getLogs = func(uint64, uint64) ([]types.Log, error) { return nil, failure }
	var from uint64
	if previous != nil {
		from = previous.At.Number
	}
	batch, err := chain.scanClaims(t.Context(), app, from, previous, 0)
	require.Nil(t, batch)
	if failure == nil {
		require.ErrorIs(t, err, txsender.ErrInconclusive)
	} else {
		require.ErrorContains(t, err, failure.Error())
	}
}

func requireFirstQuorumVote(t *testing.T, firstEqualAt uint64, omit bool) {
	t.Helper()
	chain, api, app := newClaimScanHistory(t)
	app.ConsensusType = model.Consensus_Quorum
	epoch := makeComputedEpoch(app, 2)
	machine, outputs := *epoch.MachineHash, *epoch.TxBufferDataBlock
	earlier := watchVote(api, firstEqualAt-1, 0, common.HexToAddress("0x100"), machine, common.HexToHash("0xa"))
	first := watchVote(api, firstEqualAt, 1, common.HexToAddress("0x200"), machine, outputs)
	later := watchVote(api, firstEqualAt, 2, common.HexToAddress("0x300"), machine, outputs)
	api.logs = []types.Log{earlier, first, later}
	if omit {
		api.logs = []types.Log{earlier, later}
	}
	api.votesThrough = func(block uint64) uint64 {
		switch {
		case block >= firstEqualAt:
			return 3
		case block == firstEqualAt-1:
			return 1
		default:
			return 0
		}
	}
	event, err := chain.firstEqualVote(t.Context(), app, epoch, epoch.LastBlock+1, chain.observed)
	if omit {
		require.ErrorIs(t, err, txsender.ErrInconclusive)
		require.Nil(t, event)
		return
	}
	require.NoError(t, err)
	require.Equal(t, &repository.EpochEvent{Block: firstEqualAt, TransactionHash: first.TxHash}, event)
}

func requireIOREvidenceErrorRetry(t *testing.T, fail error) {
	t.Helper()
	s, repo, _, app, logs := newIORDiagnosticFixture(t)
	epoch := iorEpoch(app)
	repo.readErr = fail
	require.ErrorIs(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100), fail)
	require.Empty(t, claimerIORRecords(t, logs, claimerIORStage))
	require.Empty(t, claimerIORRecords(t, logs, claimerIORInputsFinalized))
	repo.readErr = nil
	require.NoError(t, s.observeClaimDiagnostic(t.Context(), app, epoch, 100))
	require.Len(t, claimerIORRecords(t, logs, claimerIORStage), 1)
}

var errIORLoggedRange = errors.New("claim log range unavailable")
