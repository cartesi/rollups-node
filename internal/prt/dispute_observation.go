// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type recentTournament struct {
	batch      *repository.TournamentEventBatch
	generation common.Hash
	children   []*itournament.ITournamentNewInnerTournament
}

const (
	disputeHeaderCacheLimit = 1 << 16
	disputeOriginCacheLimit = 1 << 12
)

type disputeBranch struct {
	head    txsender.BlockRef
	tail    txsender.BlockRef
	recent  map[uint64]txsender.BlockRef
	origins map[uint64]common.Hash
	pending *disputeBranch
}

func (b *disputeBranch) remember(number uint64, hash common.Hash) {
	if b.recent == nil {
		b.recent = make(map[uint64]txsender.BlockRef)
	}
	slot := number % disputeHeaderCacheLimit
	if previous, present := b.recent[slot]; !present || previous.Number < number {
		b.recent[slot] = txsender.BlockRef{Number: number, Hash: hash}
	}
	if number < b.tail.Number {
		b.tail = txsender.BlockRef{Number: number, Hash: hash}
	}
}

func (b *disputeBranch) known(number uint64) (common.Hash, bool) {
	if recent, exists := b.recent[number%disputeHeaderCacheLimit]; exists && recent.Number == number {
		return recent.Hash, true
	}
	hash, present := b.origins[number]
	return hash, present
}

func (b *disputeBranch) rememberOrigin(origin txsender.BlockRef) {
	if _, present := b.known(origin.Number); present {
		return
	}
	if b.origins == nil {
		b.origins = make(map[uint64]common.Hash)
	}
	if len(b.origins) >= disputeOriginCacheLimit {
		for old := range b.origins {
			delete(b.origins, old)
			break
		}
	}
	b.origins[origin.Number] = origin.Hash
}

// Keep the action and policy branches independently. Extend a branch only
// after checking its endpoint against the candidate head by exact hash.
func (s *Service) verifyDisputeOrigin(ctx context.Context, origin, head txsender.BlockRef) error {
	if origin.Hash == (common.Hash{}) || head.Hash == (common.Hash{}) {
		return fmt.Errorf("missing origin or head hash: origin block %d hash %s, head block %d hash %s: %w",
			origin.Number, origin.Hash, head.Number, head.Hash, txsender.ErrInconclusive)
	}
	if origin.Number > head.Number {
		return fmt.Errorf("origin block %d hash %s is ahead of head block %d hash %s: %w",
			origin.Number, origin.Hash, head.Number, head.Hash, txsender.ErrInconclusive)
	}
	if origin.Number == head.Number {
		if origin != head {
			return fmt.Errorf("origin block %d hash %s differs from head block %d hash %s: %w",
				origin.Number, origin.Hash, head.Number, head.Hash, txsender.ErrInconclusive)
		}
		return nil
	}
	branch := s.disputeBranchFor(head)
	if !branch.contains(head) {
		if err := s.extendDisputeBranch(ctx, branch, head); err != nil {
			return err
		}
	}
	if expected, known := branch.known(origin.Number); known {
		if origin.Hash != expected {
			return fmt.Errorf("origin block %d hash %s differs from hash %s on branch of head block %d hash %s: %w",
				origin.Number, origin.Hash, expected, head.Number, head.Hash, txsender.ErrInconclusive)
		}
		return nil
	}
	top := head
	if origin.Number <= branch.tail.Number {
		top = branch.tail
	}
	if err := s.walkDisputeBranch(ctx, branch, origin, top); err != nil {
		return err
	}
	branch.rememberOrigin(origin)
	return nil
}

func (b *disputeBranch) contains(block txsender.BlockRef) bool {
	if block.Hash == (common.Hash{}) {
		return false
	}
	if block == b.head || block == b.tail {
		return true
	}
	hash, ok := b.known(block.Number)
	return ok && hash == block.Hash
}

func (s *Service) extendDisputeBranch(ctx context.Context, branch *disputeBranch, head txsender.BlockRef) error {
	next := disputeBranch{head: head, tail: head}
	if branch.head.Hash == (common.Hash{}) || head.Number < branch.tail.Number {
		*branch = next
		return nil
	}
	if pending := branch.pending; pending != nil && pending.head.Number <= head.Number {
		err := s.walkDisputeBranch(ctx, &next, pending.head, head)
		switch {
		case err == nil:
			for _, header := range pending.recent {
				next.remember(header.Number, header.Hash)
			}
			next.tail = pending.tail
		case !errors.Is(err, txsender.ErrInconclusive):
			return err
		}
	}
	// A replacement can share an old ancestor without sharing the old tip.
	// The new suffix is tied to the requested hash before we reuse any prefix.
	var commonAncestor *uint64
	window := tournamentEventWindow{
		client: s.client, hashes: map[uint64]common.Hash{next.tail.Number: next.tail.Hash},
		proven: next.remember, sharedTip: branch.head.Number,
		shared: func(number uint64, hash common.Hash) bool {
			if !branch.contains(txsender.BlockRef{Number: number, Hash: hash}) {
				return false
			}
			commonAncestor = new(number)
			return true
		},
	}
	err := window.verifyAncestry(ctx, min(branch.tail.Number, next.tail.Number), next.tail.Number)
	if err != nil {
		// Keep the checked suffix but publish it only after the retry
		// verifies how it connects to the current head.
		branch.pending = &next
		return err
	}
	if commonAncestor == nil {
		*branch = next
		return nil
	}
	if *commonAncestor < branch.head.Number {
		for slot, block := range branch.recent {
			if block.Number > *commonAncestor {
				delete(branch.recent, slot)
			}
		}
		for number := range branch.origins {
			if number > *commonAncestor {
				delete(branch.origins, number)
			}
		}
	}
	for _, header := range next.recent {
		branch.remember(header.Number, header.Hash)
	}
	branch.head, branch.pending = head, nil
	return nil
}

func (s *Service) disputeBranchFor(head txsender.BlockRef) *disputeBranch {
	branches := &s.disputeBranches
	var closest *disputeBranch
	for i := range branches {
		branch := &branches[i]
		if branch.contains(head) {
			return branch
		}
		if branch.head.Hash != (common.Hash{}) && branch.head.Number <= head.Number &&
			(closest == nil || branch.head.Number > closest.head.Number) {
			closest = branch
		}
	}
	if closest != nil {
		return closest
	}
	// For a replacement or a lagging view, try the nearest proved head.
	// A matching cached header above still uses that branch directly.
	for i := range branches {
		branch := &branches[i]
		if branch.head.Number >= head.Number && branch.tail.Number <= head.Number &&
			branch.head.Hash != (common.Hash{}) {
			return branch
		}
	}
	if branches[0].head.Hash == (common.Hash{}) {
		return &branches[0]
	}
	if branches[1].head.Hash == (common.Hash{}) || branches[1].head.Number < branches[0].head.Number {
		return &branches[1]
	}
	return &branches[0]
}

func (s *Service) walkDisputeBranch(ctx context.Context, branch *disputeBranch, origin, top txsender.BlockRef) error {
	if origin.Number == top.Number {
		if origin.Hash != top.Hash {
			return txsender.ErrInconclusive
		}
		return nil
	}
	window := tournamentEventWindow{
		client: s.client,
		hashes: map[uint64]common.Hash{origin.Number: origin.Hash, top.Number: top.Hash},
		proven: branch.remember,
	}
	return window.verifyAncestry(ctx, origin.Number, top.Number)
}

// readRecentTournament reads a view from a committed prefix and the unread
// tail. The caller validates the root or parent path before using it.
func (s *Service) readRecentTournament(
	ctx context.Context, app *model.Application, epoch *model.Epoch, stored *model.Tournament, parent *model.Match,
	head txsender.BlockRef,
) (recentTournament, error) {
	if stored == nil || stored.ApplicationID != app.ID || stored.EpochIndex != epoch.Index ||
		stored.StartInstant > stored.Snapshot.AsOfBlock || stored.StartInstant > head.Number {
		return recentTournament{}, txsender.ErrInconclusive
	}
	if head.Hash == (common.Hash{}) {
		return recentTournament{}, txsender.ErrInconclusive
	}
	ctx = withLiveBlock(ctx, head.Number, head.Hash)
	adapter, err := s.adapterFactory.CreateTournamentAdapter(stored.Address)
	if err != nil {
		return recentTournament{}, err
	}
	projection := *stored
	projection.Snapshot = model.TournamentSnapshot{}
	if err := s.refreshTournamentProjection(ctx, app, epoch, TournamentLevel(stored.Level), adapter, &projection, head.Number); err != nil {
		return recentTournament{}, err
	}
	// An observer can publish another interval between reading the row and
	// querying its events. Keep all prefix reads bounded by the captured cursor.
	through := min(stored.Snapshot.AsOfBlock, head.Number)
	recovered, err := s.repository.HasTournamentBondRecovered(ctx, app.ID, epoch.Index, stored.Address, through)
	if err != nil {
		return recentTournament{}, err
	}
	return s.completeRecentTournament(ctx, app, epoch, &projection,
		&tournamentPrefix{through: through, bondRecovered: recovered}, adapter, parent, head)
}

func (s *Service) completeRecentTournament(
	ctx context.Context, app *model.Application, epoch *model.Epoch, tournament *model.Tournament,
	previous *tournamentPrefix, adapter TournamentAdapter, parent *model.Match, head txsender.BlockRef,
) (recentTournament, error) {
	events, err := s.readTournamentWindow(ctx, tournament, adapter, previous)
	if err != nil {
		return recentTournament{}, err
	}
	// With no prefix, the interval already supplies all facts from creation.
	var prefix uint64
	if previous != nil {
		prefix = previous.through
	}
	batch, err := s.projectTournamentWindow(ctx, app, epoch, tournament, adapter, events, head.Number, parent, &prefix)
	if err != nil {
		return recentTournament{}, err
	}
	if err := s.checkDisputeActionHead(ctx, head); err != nil {
		return recentTournament{}, fmt.Errorf("verify recent tournament %s: %w", tournament.Address, err)
	}
	return recentTournament{batch: batch, children: events.NewInnerTournament}, nil
}

func (s *Service) checkDisputeActionHead(ctx context.Context, head txsender.BlockRef) error {
	canonical, err := s.client.HeaderByNumber(ctx, new(big.Int).SetUint64(head.Number))
	if err != nil {
		return err
	}
	if canonical == nil || canonical.Number == nil || !canonical.Number.IsUint64() ||
		canonical.Number.Uint64() != head.Number {
		return txsender.ErrInconclusive
	}
	if canonical.Hash() != head.Hash {
		return fmt.Errorf("%w: dispute action block %d changed", txsender.ErrStale, head.Number)
	}
	return nil
}

// readRecentRoot obtains the root generation from the epoch seal independently
// of the observation cursor. A fresh root can supply its own counted prefix.
func (s *Service) readRecentRoot(
	ctx context.Context, app *model.Application, epoch *model.Epoch, consensus DaveConsensusAdapter,
	head, retirementPolicy txsender.BlockRef,
) (recentTournament, error) {
	if epoch.TournamentAddress == nil || epoch.LastBlock > head.Number || head.Hash == (common.Hash{}) {
		return recentTournament{}, txsender.ErrInconclusive
	}
	header, err := s.client.HeaderByNumber(ctx, new(big.Int).SetUint64(epoch.LastBlock))
	if err != nil {
		return recentTournament{}, err
	}
	if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != epoch.LastBlock {
		return recentTournament{}, txsender.ErrInconclusive
	}
	sealHash := header.Hash()
	seals, err := consensus.EpochSealedAt(ctx, sealHash, epoch.Index)
	if err != nil {
		return recentTournament{}, err
	}
	if len(seals) != 1 || seals[0] == nil {
		return recentTournament{}, fmt.Errorf("%w: expected a unique epoch %d seal", txsender.ErrInconclusive, epoch.Index)
	}
	seal := seals[0]
	target := *epoch.TournamentAddress
	if seal.Raw.BlockHash != sealHash || seal.Raw.BlockNumber != epoch.LastBlock || seal.Raw.Address != app.IConsensusAddress ||
		seal.Raw.Removed || seal.Raw.TxHash == (common.Hash{}) || seal.Tournament != target ||
		!matchesDisputeUint64(seal.EpochNumber, epoch.Index) ||
		!matchesDisputeUint64(seal.InputIndexLowerBound, epoch.InputIndexLowerBound) ||
		!matchesDisputeUint64(seal.InputIndexUpperBound, epoch.InputIndexUpperBound) {
		return recentTournament{}, fmt.Errorf("%w: epoch %d seal differs from the registered root", txsender.ErrInconclusive, epoch.Index)
	}
	stored, err := s.repository.GetTournament(ctx, app.IApplicationAddress.Hex(), target.Hex())
	if err != nil {
		return recentTournament{}, err
	}
	origin := txsender.BlockRef{Number: epoch.LastBlock, Hash: sealHash}
	if retirementPolicy.Hash != (common.Hash{}) && s.rootDefenseComplete(stored, app, epoch, retirementPolicy.Number) &&
		s.checkRecentRoot(ctx, epoch, stored, sealHash, seal.InitialMachineStateHash) == nil &&
		s.verifyDisputeOrigin(ctx, origin, retirementPolicy) == nil &&
		s.verifyDisputeOrigin(ctx, retirementPolicy, head) == nil &&
		s.checkDisputeActionHead(ctx, head) == nil {
		return recentTournament{}, errDisputeInactive
	}

	ctx = withLiveBlock(ctx, head.Number, head.Hash)
	levels, err := consensus.TournamentLevelCount(pinnedCallOpts(ctx, head.Number))
	if err != nil {
		return recentTournament{}, err
	}
	var recent recentTournament
	if stored != nil {
		if !isRootTournament(stored) || stored.MaxLevel != levels || stored.StartInstant != epoch.LastBlock {
			return recentTournament{}, fmt.Errorf("%w: stored epoch %d root has different creation evidence",
				txsender.ErrInconclusive, epoch.Index)
		}
		recent, err = s.readRecentTournament(ctx, app, epoch, stored, nil, head)
	} else {
		recent, err = s.readNewRecentRoot(ctx, app, epoch, target, levels, head)
	}
	if err != nil {
		return recentTournament{}, err
	}
	if err := s.verifyDisputeOrigin(ctx, origin, head); err != nil {
		return recentTournament{}, fmt.Errorf("verify epoch %d seal ancestry: %w", epoch.Index, err)
	}
	if err := s.checkRecentRoot(ctx, epoch, recent.batch.Tournament, sealHash, seal.InitialMachineStateHash); err != nil {
		return recentTournament{}, err
	}
	recent.generation = crypto.Keccak256Hash(sealHash[:], seal.Raw.TxHash[:])
	return recent, nil
}

// A terminal root can no longer take part in defense. Use the durable snapshot
// only up to the policy block captured by this pass, even if the observer commits
// a newer interval before this read. The caller checks the seal on chain.
func (s *Service) rootDefenseComplete(root *model.Tournament, app *model.Application, epoch *model.Epoch, policyBlock uint64) bool {
	if !s.submissionEnabled || root == nil || !isRootTournament(root) || root.ApplicationID != app.ID || root.EpochIndex != epoch.Index ||
		root.Address != *epoch.TournamentAddress || root.StartInstant != epoch.LastBlock ||
		root.MaxLevel != model.TournamentLevelCount || root.Allowance == 0 {
		return false
	}
	layout, err := app.PRTLayout()
	if err != nil || root.Kind != model.TournamentKindNonLeaf ||
		!layout.MatchesTournamentLevel(root.Level, root.Log2Step, root.Height) {
		return false
	}
	snapshot := root.Snapshot
	if snapshot.FinishedAtBlock < root.StartInstant || snapshot.FinishedAtBlock-root.StartInstant < root.Allowance ||
		(snapshot.Standing == model.TournamentStandingRootWinner && (snapshot.WinnerCommitment == nil || snapshot.FinalStateHash == nil)) {
		return false
	}
	// The observer can freeze a foreign recoverable bond in the stored
	// projection. Both readers use the same rule for remaining local bond work.
	return s.tournamentObservationComplete(root, policyBlock, policyBlock)
}

func (s *Service) readNewRecentRoot(
	ctx context.Context, app *model.Application, epoch *model.Epoch, target common.Address, levels uint64, head txsender.BlockRef,
) (recentTournament, error) {
	adapter, err := s.adapterFactory.CreateTournamentAdapter(target)
	if err != nil {
		return recentTournament{}, err
	}
	root, err := s.readTournamentProjection(ctx, app, epoch, RootLevel, nil, nil, target, adapter, levels, head.Number)
	if err != nil {
		return recentTournament{}, err
	}
	return s.completeRecentTournament(ctx, app, epoch, root, nil, adapter, nil, head)
}

func (s *Service) checkRecentRoot(
	ctx context.Context, epoch *model.Epoch, root *model.Tournament, sealHash, initial common.Hash,
) error {
	if root.StartInstant != epoch.LastBlock || root.InitialHash != initial ||
		root.BaseCycle != (model.Uint256{}) {
		return fmt.Errorf("%w: tournament configuration contradicts the epoch seal", txsender.ErrInconclusive)
	}
	current, err := s.client.HeaderByNumber(ctx, new(big.Int).SetUint64(epoch.LastBlock))
	if err != nil {
		return err
	}
	if current == nil || current.Hash() != sealHash {
		return fmt.Errorf("%w: epoch %d seal block changed", txsender.ErrInconclusive, epoch.Index)
	}
	return nil
}

func matchesDisputeUint64(field *big.Int, value uint64) bool {
	return field != nil && field.IsUint64() && field.Uint64() == value
}

func (s *Service) readRecentChild(
	ctx context.Context, app *model.Application, epoch *model.Epoch, root *model.Tournament,
	parent *model.Match, stored *model.Tournament, creation *TournamentCreation, head txsender.BlockRef,
) (recentTournament, error) {
	if parent == nil || parent.TournamentAddress != root.Address || parent.Snapshot.AsOfBlock != head.Number ||
		parent.Snapshot.Phase != model.MatchPhaseSealed || root.Kind != model.TournamentKindNonLeaf {
		return recentTournament{}, errProtocolWait
	}
	if creation == nil {
		var err error
		creation, err = s.readStoredChildCreation(ctx, root, parent, stored, head)
		if err != nil {
			return recentTournament{}, err
		}
	}
	if parent.Snapshot.Sealed == nil || creation.Descriptor.BaseCycle == nil ||
		creation.Descriptor.InitialHash != parent.Snapshot.Sealed.AgreeState ||
		creation.Descriptor.BaseCycle.Cmp(parent.Snapshot.Sealed.DivergenceCycle.ToBig()) != 0 {
		return recentTournament{}, fmt.Errorf("child creation does not start at the parent's sealed divergence")
	}
	origin := txsender.BlockRef{Number: creation.Event.BlockNumber, Hash: creation.BlockHash}
	if err := s.verifyDisputeOrigin(ctx, origin, head); err != nil {
		return recentTournament{}, fmt.Errorf("verify child %s creation ancestry: %w", creation.Address, err)
	}
	generation := crypto.Keccak256Hash(creation.BlockHash[:], creation.Event.TxHash[:])
	address := creation.Address
	if stored != nil {
		if stored.Address != address || stored.ParentMatchIDHash == nil || *stored.ParentMatchIDHash != parent.IDHash ||
			stored.ParentTournamentAddress == nil || *stored.ParentTournamentAddress != root.Address ||
			stored.MaxLevel != root.MaxLevel || stored.Level != root.Level+1 || stored.ContestedFinalStateOne == nil ||
			stored.ContestedFinalStateTwo == nil || creation.ContestedFinalStateOne == nil || creation.ContestedFinalStateTwo == nil ||
			*stored.ContestedFinalStateOne != *creation.ContestedFinalStateOne ||
			*stored.ContestedFinalStateTwo != *creation.ContestedFinalStateTwo {
			return recentTournament{}, fmt.Errorf("stored child has a different creation from the active path")
		}
		verified := *stored
		if err := applyTournamentCreationEvent(&verified, creation); err != nil {
			return recentTournament{}, err
		}
		if err := validateChildContestedStates(&verified, parent); err != nil {
			return recentTournament{}, err
		}
		recent, err := s.readRecentTournament(ctx, app, epoch, &verified, parent, head)
		recent.generation = generation
		return recent, err
	}
	ctx = withLiveBlock(ctx, head.Number, head.Hash)
	adapter, err := s.adapterFactory.CreateTournamentAdapter(address)
	if err != nil {
		return recentTournament{}, err
	}
	child, err := s.readTournamentProjection(ctx, app, epoch, TournamentLevel(root.Level+1), &parent.IDHash, &root.Address,
		address, adapter, root.MaxLevel, head.Number)
	if err != nil {
		return recentTournament{}, err
	}
	child.ContestedFinalStateOne, child.ContestedFinalStateTwo = creation.ContestedFinalStateOne, creation.ContestedFinalStateTwo
	if err := applyTournamentCreationEvent(child, creation); err != nil {
		return recentTournament{}, err
	}
	if err := validateChildContestedStates(child, parent); err != nil {
		return recentTournament{}, err
	}
	recent, err := s.completeRecentTournament(ctx, app, epoch, child, nil, adapter, parent, head)
	recent.generation = generation
	return recent, err
}

func (s *Service) readStoredChildCreation(
	ctx context.Context, root *model.Tournament, parent *model.Match, child *model.Tournament, head txsender.BlockRef,
) (*TournamentCreation, error) {
	if child == nil || child.CreationEvent == nil || child.CreationEvent.BlockNumber > head.Number ||
		child.CreationEvent.BlockNumber < root.StartInstant {
		return nil, txsender.ErrInconclusive
	}
	block := child.CreationEvent.BlockNumber
	header, err := s.client.HeaderByNumber(ctx, new(big.Int).SetUint64(block))
	if err != nil {
		return nil, err
	}
	if header == nil || header.Number == nil || !matchesDisputeUint64(header.Number, block) {
		return nil, txsender.ErrInconclusive
	}
	adapter, err := s.adapterFactory.CreateTournamentAdapter(root.Address)
	if err != nil {
		return nil, err
	}
	events, err := adapter.ChildCreatedAt(ctx, txsender.BlockRef{Number: block, Hash: header.Hash()}, parent.IDHash)
	if err != nil {
		return nil, err
	}
	if len(events) != 1 || events[0] == nil || events[0].ChildTournament != child.Address ||
		events[0].Raw.TxHash != child.CreationEvent.TxHash || uint64(events[0].Raw.Index) != child.CreationEvent.LogIndex ||
		events[0].Raw.BlockHash != header.Hash() || events[0].Raw.BlockNumber != block {
		return nil, fmt.Errorf("%w: child %s has no matching creation on the current branch", txsender.ErrInconclusive, child.Address)
	}
	return childTournamentCreation(root, parent, events[0])
}
