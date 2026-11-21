// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math/big"
	"slices"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
)

type ancestryHeaderSource interface {
	HeaderByNumber(context.Context, *big.Int) (*types.Header, error)
}

// tournamentEventWindow pins the counter samples and log blocks to identities
// and verifies those identities against the canonical branch before returning.
type tournamentEventWindow struct {
	client    ancestryHeaderSource
	hashes    map[uint64]common.Hash
	proven    func(uint64, common.Hash)
	shared    func(uint64, common.Hash) bool
	sharedTip uint64
}

func (w *tournamentEventWindow) canonicalHash(ctx context.Context, number uint64) (common.Hash, error) {
	header, err := w.client.HeaderByNumber(ctx, new(big.Int).SetUint64(number))
	if err != nil {
		return common.Hash{}, fmt.Errorf("read tournament window block %d: %w", number, err)
	}
	if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != number {
		return common.Hash{}, fmt.Errorf("%w: tournament window header at block %d has a different height",
			txsender.ErrInconclusive, number)
	}
	return header.Hash(), nil
}

func (w *tournamentEventWindow) hashAt(ctx context.Context, number uint64) (common.Hash, error) {
	if hash, found := w.hashes[number]; found {
		return hash, nil
	}
	hash, err := w.canonicalHash(ctx, number)
	if err == nil {
		w.hashes[number] = hash
	}
	return hash, err
}

func (w *tournamentEventWindow) recheck(ctx context.Context) error {
	numbers := slices.Sorted(maps.Keys(w.hashes))
	for _, number := range numbers {
		current, err := w.canonicalHash(ctx, number)
		if err != nil {
			return err
		}
		if expected := w.hashes[number]; current != expected {
			return fmt.Errorf("%w: tournament window block %d changed from %s to %s",
				txsender.ErrStale, number, expected, current)
		}
	}
	if len(numbers) > 1 {
		return w.verifyAncestry(ctx, numbers[0], numbers[len(numbers)-1])
	}
	return nil
}

const ancestryHeaderBatch = 64

func (w *tournamentEventWindow) verifyAncestry(ctx context.Context, earliest, newest uint64) error {
	expected := w.hashes[newest]
	for upper := newest; ; {
		if w.shared != nil && w.shared(upper, expected) {
			return nil
		}
		count := min(upper-earliest, ancestryHeaderBatch-1) + 1
		if w.shared != nil && upper > w.sharedTip {
			count = min(count, upper-w.sharedTip)
		}
		headers, err := ancestryHeaders(ctx, w.client, upper, count)
		if err != nil {
			return err
		}
		for i := range count {
			number := upper - i
			header := headers[i]
			if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != number ||
				header.Hash() != expected {
				return fmt.Errorf("%w: block %d is not an ancestor of tournament window block %d",
					txsender.ErrInconclusive, number, newest)
			}
			if w.proven != nil {
				w.proven(number, expected)
			}
			if sampled, ok := w.hashes[number]; ok && sampled != expected {
				return fmt.Errorf("%w: tournament window sample at block %d is from another branch",
					txsender.ErrInconclusive, number)
			}
			if w.shared != nil && w.shared(number, expected) {
				return nil
			}
			expected = header.ParentHash
		}
		if upper-(count-1) == earliest {
			return nil
		}
		upper -= count
	}
}

func ancestryHeaders(ctx context.Context, client ancestryHeaderSource, upper, count uint64) ([]*types.Header, error) {
	headers := make([]*types.Header, count)
	if transport, ok := client.(interface{ Client() *rpc.Client }); ok {
		batch := make([]rpc.BatchElem, count)
		for i := range count {
			batch[i] = rpc.BatchElem{Method: "eth_getBlockByNumber",
				Args: []any{hexutil.EncodeUint64(upper - i), false}, Result: &headers[i]}
		}
		if err := transport.Client().BatchCallContext(ctx, batch); err != nil {
			return nil, fmt.Errorf("read ancestry ending at block %d: %w", upper, err)
		}
		for i, response := range batch {
			if response.Error != nil {
				return nil, fmt.Errorf("read ancestor at block %d: %w", upper-uint64(i), response.Error)
			}
		}
		return headers, nil
	}
	for i := range count {
		var err error
		headers[i], err = client.HeaderByNumber(ctx, new(big.Int).SetUint64(upper-i))
		if err != nil {
			return nil, fmt.Errorf("read ancestor at block %d: %w", upper-i, err)
		}
	}
	return headers, nil
}

func (a *ITournamentAdapterImpl) findEventBlocks(
	ctx context.Context, interval TournamentEventQuery, window *tournamentEventWindow,
) ([]uint64, error) {
	hits := make(map[uint64]struct{})
	onHit := func(block uint64) error {
		hits[block] = struct{}{}
		return nil
	}
	for _, counter := range []struct {
		name           string
		previous, head *big.Int
		read           func(*bind.CallOpts) (*big.Int, error)
	}{
		{tournamentEventCommitmentJoined, interval.Previous.CommitmentJoined, interval.Current.CommitmentJoined,
			a.tournament.GetCommitmentJoinedCount},
		{tournamentEventMatchCreated, interval.Previous.MatchCreated, interval.Current.MatchCreated, a.tournament.GetMatchCreatedCount},
		{tournamentEventMatchAdvanced, interval.Previous.MatchAdvanced, interval.Current.MatchAdvanced, a.tournament.GetMatchAdvancedCount},
		{tournamentEventLeafMatchSealed, interval.Previous.LeafMatchSealed, interval.Current.LeafMatchSealed,
			a.tournament.GetLeafMatchSealedCount},
		{tournamentEventMatchDeleted, interval.Previous.MatchDeleted, interval.Current.MatchDeleted, a.tournament.GetMatchDeletedCount},
		{tournamentEventNewInnerTournament, interval.Previous.NewInnerTournament, interval.Current.NewInnerTournament,
			a.tournament.GetNewInnerTournamentCount},
	} {
		query := func(ctx context.Context, block uint64) (*big.Int, error) {
			hash, err := window.hashAt(ctx, block)
			if err != nil {
				return nil, err
			}
			return counter.read(&bind.CallOpts{Context: ctx, BlockHash: hash})
		}
		if err := findTournamentTransitions(ctx, interval, counter.previous, counter.head, query, onHit); err != nil {
			return nil, fmt.Errorf("discovering %s events: %w", counter.name, err)
		}
	}
	if interval.FindRecovery {
		query := func(ctx context.Context, block uint64) (*big.Int, error) {
			hash, err := window.hashAt(ctx, block)
			if err != nil {
				return nil, err
			}
			recovery, err := a.BondRecovery(&bind.CallOpts{Context: ctx, BlockHash: hash})
			if err != nil {
				return nil, err
			}
			if recovery.Disposition == model.BondDispositionRecovered {
				return big.NewInt(1), nil
			}
			return new(big.Int), nil
		}
		if err := findTournamentTransitions(ctx, interval, new(big.Int), big.NewInt(1), query, onHit); err != nil {
			return nil, fmt.Errorf("discovering BondRecovered events: %w", err)
		}
	}
	blocks := slices.Collect(maps.Keys(hits))
	slices.Sort(blocks)
	return blocks, nil
}

// findTournamentTransitions reuses the pinned head value and checks the samples
// actually returned by the provider. It does not establish branch coherence.
func findTournamentTransitions(
	ctx context.Context, interval TournamentEventQuery, previous, head *big.Int,
	query ethutil.TransitionQueryFn, onHit ethutil.OnHitFn,
) error {
	seed, err := tournamentUint256("previous count", previous)
	if err != nil {
		return err
	}
	current, err := tournamentUint256("head count", head)
	if err != nil {
		return err
	}
	if current.Cmp(seed) < 0 {
		return fmt.Errorf("%w: count decreased from %s to %s", ethutil.ErrMonotonicViolation, seed, current)
	}
	if current.Cmp(seed) == 0 {
		return nil
	}
	type sample struct {
		block uint64
		value *big.Int
	}
	var samples []sample
	read := func(ctx context.Context, block uint64) (*big.Int, error) {
		value := current
		if block != interval.End {
			var err error
			value, err = query(ctx, block)
			if err != nil {
				return nil, err
			}
		}
		value, err := tournamentUint256("sample count", value)
		if err != nil {
			return nil, err
		}
		samples = append(samples, sample{block, value})
		return value, nil
	}
	if _, err := ethutil.FindTransitions(ctx, interval.Start, interval.End, seed, read, onHit); err != nil {
		return err
	}
	slices.SortFunc(samples, func(one, two sample) int { return cmp.Compare(one.block, two.block) })
	for i := 1; i < len(samples); i++ {
		before, after := samples[i-1], samples[i]
		if before.value.Cmp(after.value) > 0 || before.block == after.block && before.value.Cmp(after.value) != 0 {
			return fmt.Errorf("%w: inconsistent counter samples at blocks %d and %d",
				ethutil.ErrMonotonicViolation, before.block, after.block)
		}
	}
	return nil
}
