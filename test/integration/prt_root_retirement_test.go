// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func (s *EchoPrtSuite) requireRecoveredStopRootRetired(proxy *publisherRPCProxy, repo repository.Repository,
	app *model.Application, epoch *model.Epoch, closeBlock uint64, policy model.DefaultBlock,
) {
	t, r := s.T(), s.Require()
	t.Helper()
	ctx, cancel := context.WithTimeout(s.ctx, 3*time.Minute)
	defer cancel()
	root := *epoch.TournamentAddress
	counter := publisherSelector(t, "getCommitmentJoinedCount")
	openCounter := proxy.waitRecord(ctx, t, 0, "the node reads the open root counters", func(q publisherRPCRecord) bool {
		return q.isCall(root, counter) && len(q.Params) == 2 && q.succeeded()
	})
	openBlock := openCounter.block()
	r.True(openBlock.Object, "the observed open-root counter read uses a block reference object")
	r.NotEqual(common.Hash{}, openBlock.Hash, "the observed open-root counter read is pinned by hash")

	guardian := ExpectedLog{
		Pattern: regexp.MustCompile(regexp.QuoteMeta("The guardian must foreclose.") + `.*` +
			stopEpochAlertIdentity("stop_epoch_won", app, epoch)),
		Level: LevelError, Required: true,
		Reason: "the guardian must still see that the winning stop epoch cannot settle",
	}
	s.SetExpectedLogs(t, append(s.expectedLogs, guardian)...)
	_, err := mineForTournamentTimeout(ctx, s.ethClient, root)
	r.NoError(err)

	// Advance the configured view until it can see the closure and the
	// recovery. The latter is a transaction, so advanceFixtureFinality can
	// bring it into the policy view after the node sends it.
	var retired *model.Tournament
	r.NoError(pollUntil(ctx, 250*time.Millisecond, func() (bool, error) {
		closed, err := confirmedBlockAtLeast(ctx, s.ethClient.HeaderByNumber, policy, closeBlock)
		if err != nil {
			return false, err
		}
		if !closed {
			return false, anvilMine(ctx, 1)
		}
		if _, err = advanceFixtureFinality(ctx, s.ethClient, policy); err != nil {
			return false, err
		}
		retired, err = repo.GetTournament(ctx, app.Name, root.Hex())
		return retired != nil && retired.Snapshot.BondRecovery.Disposition == model.BondDispositionRecovered, err
	}), "the node must recover the stop root bond and record it at the configured policy")
	r.Equal(model.TournamentStandingRootWinner, retired.Snapshot.Standing)
	r.Equal(epoch.Commitment, retired.Snapshot.WinnerCommitment)
	local, err := repo.GetCommitment(ctx, app.Name, epoch.Index, root.Hex(), epoch.Commitment.Hex())
	r.NoError(err)
	r.NotNil(local)
	recovery := s.waitForOwnedRootBondRecovery(retired, local)
	cursor := retired.Snapshot.AsOfBlock
	r.GreaterOrEqual(cursor, recovery.Raw.BlockNumber)

	daveABI, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	r.NoError(err)
	sealHeader, err := s.ethClient.HeaderByNumber(ctx, new(big.Int).SetUint64(epoch.LastBlock))
	r.NoError(err)
	sealHash := sealHeader.Hash()
	sealTopic := daveABI.Events["EpochSealed"].ID
	epochTopic := common.BigToHash(new(big.Int).SetUint64(epoch.Index))
	isSeal := func(q publisherRPCRecord) bool {
		return q.fetchedEpochSeal(app.IConsensusAddress, sealHash, sealTopic, epochTopic)
	}
	firstLaterHead := proxy.recordCount()
	var rounds [2]retiredRootRound
	for i := range rounds {
		start := proxy.recordCount()
		r.NoError(anvilMine(ctx, 1))
		head, err := s.ethClient.HeaderByNumber(ctx, nil)
		r.NoError(err)
		block := publisherRPCBlock{Object: true, Hash: head.Hash()}
		sender := func(q publisherRPCRecord) bool {
			return q.isNonce(local.SubmitterAddress) && q.block() == block && q.succeeded()
		}
		// The first nonce read starts the sender round. The next can occur
		// only after the publisher planned at this fixed action head.
		first := proxy.waitRecord(ctx, t, start, "publisher starts a pass at the new action head", sender)
		second := proxy.waitRecord(ctx, t, first.index+1, "publisher finishes a pass at this action head", sender)
		rounds[i] = retiredRootRound{first, second, head.Number.Uint64()}
	}
	r.Less(rounds[0].head, rounds[1].head, "exercise two distinct action heads")

	retiredIdentity := fmt.Sprintf("application=%s epoch=%d tournament=%s", app.Name, epoch.Index, root.Hex())
	retiredBlock := fmt.Sprintf("last_observed_block=%d", cursor)
	requirePrtProtectionLogs(ctx, t, &s.LogChecker, ExpectedLog{
		Pattern: regexp.MustCompile(`(?i)Stopped observing completed tournament .*` + regexp.QuoteMeta(retiredIdentity) +
			` .*` + regexp.QuoteMeta(retiredBlock) + ` .*\breason=bond_recovered\b`),
		Level: LevelInfo, ExactlyOnce: true,
		Reason: "the projected bond recovery ends observation of this tournament at its last stored block",
	})

	r.NoError(pollUntil(ctx, 250*time.Millisecond, func() (bool, error) {
		current, err := repo.GetApplication(ctx, app.Name)
		return current != nil && current.LastEpochCheckBlock > cursor, err
	}), "the epoch scan must advance beyond the retired tournament interval")
	stored, err := repo.GetTournament(ctx, app.Name, root.Hex())
	r.NoError(err)
	r.NotNil(stored)
	r.Equal(cursor, stored.Snapshot.AsOfBlock, "retirement preserves the last recorded tournament interval")
	storedEpoch, err := repo.GetEpoch(ctx, app.Name, epoch.Index)
	r.NoError(err)
	r.NotNil(storedEpoch)
	r.Equal(model.EpochStatus_ClaimWon, storedEpoch.Status)
	r.Nil(storedEpoch.AcceptedAtBlock)
	consensus, err := idaveconsensus.NewIDaveConsensus(app.IConsensusAddress, s.ethClient)
	r.NoError(err)
	sealed, err := consensus.GetCurrentSealedEpoch(&bind.CallOpts{Context: ctx})
	r.NoError(err)
	r.Equal(epoch.Index, sealed.EpochNumber.Uint64())
	r.Equal(root, sealed.Tournament)
	r.False(sealed.IsTournamentResultStaged)
	records := proxy.recordsSince(firstLaterHead)
	for _, round := range rounds {
		r.NoError(round.verify(records, root, counter, isSeal))
	}

	// Move the first round's seal replies across the second nonce boundary.
	// A later seal read cannot certify that round.
	firstRound := rounds[0]
	lateSeal := slices.Clone(records)
	for i, q := range lateSeal {
		if firstRound.contains(q.index) && isSeal(q) {
			lateSeal[i].index = firstRound.next.index + 1
		}
	}
	r.ErrorContains(firstRound.verify(lateSeal, root, counter, isSeal), "did not read the seal")

	// Append the actual open-root counter request without changing its block
	// parameter. Retirement must catch the read after either nonce window.
	lateCounter := openCounter
	lateCounter.index = records[len(records)-1].index + 1
	r.ErrorContains(firstRound.verify(append(slices.Clone(records), lateCounter), root, counter, isSeal), "reconstructed the retired root")
}

type retiredRootRound struct {
	first publisherRPCRecord
	next  publisherRPCRecord
	head  uint64
}

func (r retiredRootRound) contains(index int) bool {
	return r.first.index < index && index < r.next.index
}

func (r retiredRootRound) verify(
	records []publisherRPCRecord, root common.Address, counter []byte, isSeal func(publisherRPCRecord) bool,
) error {
	var sawSeal bool
	for _, q := range records {
		if q.isCall(root, counter) {
			return fmt.Errorf("publisher reconstructed the retired root in the later-head trace (request %d)", q.index)
		}
		sawSeal = sawSeal || r.contains(q.index) && isSeal(q)
	}
	if !sawSeal {
		return fmt.Errorf("publisher did not read the seal between nonces at head %d", r.head)
	}
	return nil
}

func (r publisherRPCRecord) fetchedEpochSeal(consensus common.Address, sealHash, sealTopic, epochTopic common.Hash) bool {
	const logReadMethod = "eth_getLogs"
	if r.Method != logReadMethod || len(r.Params) != 1 || !r.succeeded() {
		return false
	}
	var filter struct {
		BlockHash common.Hash      `json:"blockHash"`
		Addresses []common.Address `json:"address"`
		Topics    [][]common.Hash  `json:"topics"`
	}
	if json.Unmarshal(r.Params[0], &filter) != nil || filter.BlockHash != sealHash ||
		!slices.Equal(filter.Addresses, []common.Address{consensus}) ||
		len(filter.Topics) != 2 || !slices.Equal(filter.Topics[0], []common.Hash{sealTopic}) ||
		!slices.Equal(filter.Topics[1], []common.Hash{epochTopic}) {
		return false
	}
	var logs []types.Log
	return json.Unmarshal(r.response.Result, &logs) == nil && len(logs) == 1 &&
		!logs[0].Removed && logs[0].Address == consensus && logs[0].BlockHash == sealHash &&
		slices.Equal(logs[0].Topics, []common.Hash{sealTopic, epochTopic})
}
