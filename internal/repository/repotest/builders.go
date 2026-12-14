// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repotest

import (
	"context"
	"fmt"
	"math/big"
	"sync/atomic"
	"testing"

	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

// defaultWithdrawalConfig returns a deterministic, non-zero WithdrawalConfig
// so tests detect missing-column bugs as "wrong values" rather than silently
// passing on all-zero defaults.
func defaultWithdrawalConfig() WithdrawalConfig {
	return WithdrawalConfig{
		Guardian:                common.HexToAddress("0x1111111111111111111111111111111111111111"),
		Log2LeavesPerAccount:    0,
		Log2MaxNumOfAccounts:    20,
		AccountsDriveStartIndex: 33554432,
		WithdrawalOutputBuilder: common.HexToAddress("0x2222222222222222222222222222222222222222"),
	}
}

// counter provides unique values across all builders to avoid collisions.
var counter atomic.Uint64

func nextID() uint64 {
	return counter.Add(1)
}

// UniqueAddress returns a unique Ethereum address for test isolation.
func UniqueAddress() common.Address {
	return common.BigToAddress(new(big.Int).SetUint64(nextID()))
}

// UniqueHash returns a unique hash for test isolation.
func UniqueHash() common.Hash {
	return common.BigToHash(new(big.Int).SetUint64(nextID()))
}

// ---------------------------------------------------------------------------
// ApplicationBuilder
// ---------------------------------------------------------------------------

type ApplicationBuilder struct {
	app                     *Application
	withExecutionParameters bool
}

func NewApplicationBuilder() *ApplicationBuilder {
	id := nextID()
	return &ApplicationBuilder{
		app: &Application{
			Name:                fmt.Sprintf("test-app-%d", id),
			IApplicationAddress: UniqueAddress(),
			IConsensusAddress:   UniqueAddress(),
			IInputBoxAddress:    UniqueAddress(),
			TemplateHash:        UniqueHash(),
			TemplateURI:         fmt.Sprintf("/template/%d", id),
			EpochLength:         10,
			ClaimStagingPeriod:  7,
			WithdrawalConfig:    defaultWithdrawalConfig(),
			ConsensusType:       Consensus_Authority,
			Enabled:             true,
			Status:              ApplicationStatus_OK,
		},
	}
}

func (b *ApplicationBuilder) WithName(name string) *ApplicationBuilder {
	b.app.Name = name
	return b
}

func (b *ApplicationBuilder) WithAddress(addr common.Address) *ApplicationBuilder {
	b.app.IApplicationAddress = addr
	return b
}

// The canonical release fixture has a 54-level root tree and entries of 64 samples.
const (
	CanonicalPRTRootLog2Step uint64 = 38
	CanonicalPRTRootHeight   uint64 = 54
	CanonicalPRTBundleHeight uint64 = 6
)

func (b *ApplicationBuilder) WithConsensus(c Consensus) *ApplicationBuilder {
	b.app.ConsensusType = c
	if c == Consensus_PRT {
		b.app.PRTRootLog2Step = new(CanonicalPRTRootLog2Step)
	} else {
		b.app.PRTRootLog2Step = nil
	}
	return b
}

func (b *ApplicationBuilder) WithPRTRootLog2Step(s uint64) *ApplicationBuilder {
	b.app.PRTRootLog2Step = new(s)
	return b
}

func (b *ApplicationBuilder) WithStatus(s ApplicationStatus) *ApplicationBuilder {
	b.app.Status = s
	return b
}

func (b *ApplicationBuilder) WithEnabled(enabled bool) *ApplicationBuilder {
	b.app.Enabled = enabled
	return b
}

func (b *ApplicationBuilder) WithEpochLength(l uint64) *ApplicationBuilder {
	b.app.EpochLength = l
	return b
}

func (b *ApplicationBuilder) WithClaimStagingPeriod(p uint64) *ApplicationBuilder {
	b.app.ClaimStagingPeriod = p
	return b
}

func (b *ApplicationBuilder) WithWithdrawalConfig(wc WithdrawalConfig) *ApplicationBuilder {
	b.app.WithdrawalConfig = wc
	return b
}

func (b *ApplicationBuilder) WithExecutionParameters(ep ExecutionParameters) *ApplicationBuilder {
	b.app.ExecutionParameters = ep
	b.withExecutionParameters = true
	return b
}

// Build returns a copy of the Application model without persisting it.
func (b *ApplicationBuilder) Build() *Application {
	a := *b.app
	return &a
}

// Create persists the Application via the repository and returns a copy with the generated ID.
func (b *ApplicationBuilder) Create(
	ctx context.Context, t *testing.T, repo repository.Repository,
) *Application {
	t.Helper()
	a := *b.app
	id, err := repo.CreateApplication(ctx, &a, repository.ApplicationCreateOptions{WithExecutionParameters: b.withExecutionParameters})
	require.NoError(t, err)
	a.ID = id
	return &a
}

// ---------------------------------------------------------------------------
// EpochBuilder
// ---------------------------------------------------------------------------

type EpochBuilder struct {
	epoch *Epoch
}

func NewEpochBuilder(appID int64) *EpochBuilder {
	return &EpochBuilder{
		epoch: &Epoch{
			ApplicationID: appID,
			Index:         0,
			VirtualIndex:  0,
			FirstBlock:    0,
			LastBlock:     9,
			Status:        EpochStatus_Open,
		},
	}
}

// WithIndex sets the epoch's physical Index.
// Note: VirtualIndex is auto-assigned by CreateEpochsAndInputs.
func (b *EpochBuilder) WithIndex(i uint64) *EpochBuilder {
	b.epoch.Index = i
	return b
}

func (b *EpochBuilder) WithStatus(s EpochStatus) *EpochBuilder {
	b.epoch.Status = s
	return b
}

func (b *EpochBuilder) WithBlocks(first, last uint64) *EpochBuilder {
	b.epoch.FirstBlock = first
	b.epoch.LastBlock = last
	return b
}

func (b *EpochBuilder) WithInputBounds(lower, upper uint64) *EpochBuilder {
	b.epoch.InputIndexLowerBound = lower
	b.epoch.InputIndexUpperBound = upper
	return b
}

func (b *EpochBuilder) WithTxBufferDataBlock(h common.Hash) *EpochBuilder {
	b.epoch.TxBufferDataBlock = &h
	return b
}

func (b *EpochBuilder) WithMachineHash(h common.Hash) *EpochBuilder {
	b.epoch.MachineHash = &h
	return b
}

// WithStagedAtBlock sets the block number at which the chain staged our
// claim. Required when Status is EpochStatus_ClaimStaged (enforced by the
// staged_requires_block CHECK constraint at the DB). May also be set on
// ACCEPTED/REJECTED epochs to retain the staging block historically; the
// relaxed CHECK does not require clearing on transitions out of STAGED.
func (b *EpochBuilder) WithStagedAtBlock(block uint64) *EpochBuilder {
	b.epoch.StagedAtBlock = &block
	return b
}

// Build returns a copy of the Epoch model without persisting it.
func (b *EpochBuilder) Build() *Epoch {
	e := *b.epoch
	return &e
}

// ---------------------------------------------------------------------------
// InputBuilder
// ---------------------------------------------------------------------------

type InputBuilder struct {
	input *Input
}

func NewInputBuilder() *InputBuilder {
	return &InputBuilder{
		input: &Input{
			Index:           0,
			BlockNumber:     1,
			RawData:         []byte("input-data"),
			Status:          InputCompletionStatus_None,
			TransactionHash: UniqueHash(),
			LogIndex:        0,
		},
	}
}

func (b *InputBuilder) WithIndex(i uint64) *InputBuilder {
	b.input.Index = i
	return b
}

func (b *InputBuilder) WithEpochApplicationID(id int64) *InputBuilder {
	b.input.EpochApplicationID = id
	return b
}

func (b *InputBuilder) WithEpochIndex(i uint64) *InputBuilder {
	b.input.EpochIndex = i
	return b
}

func (b *InputBuilder) WithBlockNumber(n uint64) *InputBuilder {
	b.input.BlockNumber = n
	return b
}

func (b *InputBuilder) WithStatus(s InputCompletionStatus) *InputBuilder {
	b.input.Status = s
	return b
}

func (b *InputBuilder) WithRawData(data []byte) *InputBuilder {
	b.input.RawData = data
	return b
}

func (b *InputBuilder) WithTransactionHash(h common.Hash) *InputBuilder {
	b.input.TransactionHash = h
	return b
}

func (b *InputBuilder) WithLogIndex(i uint64) *InputBuilder {
	b.input.LogIndex = i
	return b
}

// Build returns a copy of the Input model without persisting it.
func (b *InputBuilder) Build() *Input {
	i := *b.input
	return &i
}

// ---------------------------------------------------------------------------
// TournamentBuilder
// ---------------------------------------------------------------------------

type TournamentBuilder struct {
	tournament *Tournament
}

const observedRootSealBlock = 9

func NewTournamentBuilder(appID int64) *TournamentBuilder {
	return &TournamentBuilder{
		tournament: &Tournament{
			ApplicationID: appID,
			EpochIndex:    0,
			Address:       UniqueAddress(),
			MaxLevel:      3,
			Level:         0,
			Log2Step:      20,
			Height:        2,
			Kind:          TournamentKindNonLeaf,
			InitialHash:   UniqueHash(),
			StartInstant:  observedRootSealBlock,
			Allowance:     100,
			BondValue:     Uint256{1},
			Snapshot: TournamentSnapshot{
				AsOfBlock:    100,
				Standing:     TournamentStandingAwaitingClosure,
				AcceptsJoins: true,
				BondRecovery: TournamentBondRecovery{Disposition: BondDispositionTournamentRunning},
			},
		},
	}
}

func (b *TournamentBuilder) WithEpochIndex(i uint64) *TournamentBuilder {
	b.tournament.EpochIndex = i
	return b
}

func (b *TournamentBuilder) WithAddress(addr common.Address) *TournamentBuilder {
	b.tournament.Address = addr
	return b
}

func (b *TournamentBuilder) WithLevel(l uint64) *TournamentBuilder {
	b.tournament.Level = l
	if l == b.tournament.MaxLevel-1 {
		b.tournament.Kind = TournamentKindLeaf
	} else {
		b.tournament.Kind = TournamentKindNonLeaf
	}
	return b
}

func (b *TournamentBuilder) WithParent(addr common.Address, matchIDHash common.Hash) *TournamentBuilder {
	b.tournament.ParentTournamentAddress = &addr
	b.tournament.ParentMatchIDHash = &matchIDHash
	b.tournament.CreationEvent = &TournamentCreationEvent{BlockNumber: 100, TxHash: UniqueHash()}
	b.tournament.StartInstant = 100
	b.tournament.ContestedFinalStateOne = new(UniqueHash())
	b.tournament.ContestedFinalStateTwo = new(UniqueHash())
	b.tournament.Snapshot.InnerResult = &TournamentInnerResult{Disposition: InnerTournamentUnsettled}
	return b
}

// Build returns a copy of the Tournament model without persisting it.
func (b *TournamentBuilder) Build() *Tournament {
	t := *b.tournament
	return &t
}

// ---------------------------------------------------------------------------
// CommitmentBuilder
// ---------------------------------------------------------------------------

type CommitmentBuilder struct {
	commitment *Commitment
}

func NewCommitmentBuilder(appID int64) *CommitmentBuilder {
	submitter := UniqueAddress()
	return &CommitmentBuilder{
		commitment: &Commitment{
			ApplicationID:     appID,
			EpochIndex:        0,
			TournamentAddress: UniqueAddress(),
			Commitment:        UniqueHash(),
			FinalStateHash:    UniqueHash(),
			SubmitterAddress:  submitter,
			BlockNumber:       100,
			TxHash:            UniqueHash(),
			Snapshot: CommitmentSnapshot{
				AsOfBlock:      100,
				Claimer:        submitter,
				ClockAllowance: 100,
			},
		},
	}
}

func (b *CommitmentBuilder) WithEpochIndex(i uint64) *CommitmentBuilder {
	b.commitment.EpochIndex = i
	return b
}

func (b *CommitmentBuilder) WithTournamentAddress(addr common.Address) *CommitmentBuilder {
	b.commitment.TournamentAddress = addr
	return b
}

func (b *CommitmentBuilder) WithCommitmentHash(h common.Hash) *CommitmentBuilder {
	b.commitment.Commitment = h
	return b
}

// Build returns a copy of the Commitment model without persisting it.
func (b *CommitmentBuilder) Build() *Commitment {
	c := *b.commitment
	return &c
}

// ---------------------------------------------------------------------------
// MatchBuilder
// ---------------------------------------------------------------------------

type MatchBuilder struct {
	match *Match
}

func NewMatchBuilder(appID int64) *MatchBuilder {
	return &MatchBuilder{
		match: &Match{
			ApplicationID:     appID,
			EpochIndex:        0,
			TournamentAddress: UniqueAddress(),
			IDHash:            UniqueHash(),
			CommitmentOne:     UniqueHash(),
			CommitmentTwo:     UniqueHash(),
			LeftOfTwo:         UniqueHash(),
			BlockNumber:       100,
			TxHash:            UniqueHash(),
			Winner:            WinnerCommitment_NONE,
			DeletionReason:    MatchDeletionReason_NOT_DELETED,
			Snapshot: MatchSnapshot{
				AsOfBlock:      100,
				Phase:          MatchPhaseBisecting,
				TimeoutOutcome: MatchTimeoutNone,
				Bisection: &MatchBisectionSnapshot{
					RevealingParent: UniqueHash(),
					WaitingLeft:     UniqueHash(),
					WaitingRight:    UniqueHash(),
					CurrentHeight:   new(uint64(2)),
					Responder:       CommitmentSideOne,
				},
			},
		},
	}
}

func (b *MatchBuilder) WithEpochIndex(i uint64) *MatchBuilder {
	b.match.EpochIndex = i
	return b
}

func (b *MatchBuilder) WithTournamentAddress(addr common.Address) *MatchBuilder {
	b.match.TournamentAddress = addr
	return b
}

func (b *MatchBuilder) WithIDHash(h common.Hash) *MatchBuilder {
	b.match.IDHash = h
	return b
}

func (b *MatchBuilder) WithWinner(w WinnerCommitment) *MatchBuilder {
	b.match.Winner = w
	return b
}

func (b *MatchBuilder) WithCommitmentOne(h common.Hash) *MatchBuilder {
	b.match.CommitmentOne = h
	return b
}

func (b *MatchBuilder) WithCommitmentTwo(h common.Hash) *MatchBuilder {
	b.match.CommitmentTwo = h
	return b
}

func (b *MatchBuilder) WithDeletion(r MatchDeletionReason, block uint64, txHash common.Hash) *MatchBuilder {
	b.match.DeletionReason = r
	b.match.DeletionBlockNumber = block
	b.match.DeletionTxHash = new(txHash)
	b.match.DeletionLogIndex = new(uint64(0))
	b.match.Snapshot = MatchSnapshot{
		AsOfBlock: max(b.match.Snapshot.AsOfBlock, block), Phase: MatchPhaseUninitialized, TimeoutOutcome: MatchTimeoutNone,
	}
	return b
}

// Build returns a copy of the Match model without persisting it.
func (b *MatchBuilder) Build() *Match {
	m := *b.match
	return &m
}

// ---------------------------------------------------------------------------
// MatchAdvancedBuilder
// ---------------------------------------------------------------------------

type MatchAdvancedBuilder struct {
	ma *MatchAdvanced
}

func NewMatchAdvancedBuilder(appID int64) *MatchAdvancedBuilder {
	return &MatchAdvancedBuilder{
		ma: &MatchAdvanced{
			CurrentHeight:     1,
			ApplicationID:     appID,
			EpochIndex:        0,
			TournamentAddress: UniqueAddress(),
			IDHash:            UniqueHash(),
			OtherParent:       UniqueHash(),
			LeftNode:          UniqueHash(),
			BlockNumber:       100,
			TxHash:            UniqueHash(),
		},
	}
}

func (b *MatchAdvancedBuilder) WithEpochIndex(i uint64) *MatchAdvancedBuilder {
	b.ma.EpochIndex = i
	return b
}

func (b *MatchAdvancedBuilder) WithTournamentAddress(addr common.Address) *MatchAdvancedBuilder {
	b.ma.TournamentAddress = addr
	return b
}

func (b *MatchAdvancedBuilder) WithIDHash(h common.Hash) *MatchAdvancedBuilder {
	b.ma.IDHash = h
	return b
}

func (b *MatchAdvancedBuilder) WithOtherParent(h common.Hash) *MatchAdvancedBuilder {
	b.ma.OtherParent = h
	return b
}

// Build returns a copy of the MatchAdvanced model without persisting it.
func (b *MatchAdvancedBuilder) Build() *MatchAdvanced {
	m := *b.ma
	return &m
}

// ---------------------------------------------------------------------------
// Seed — convenience for creating a minimum viable Application + Epoch + Input
// ---------------------------------------------------------------------------

// SeedResult holds the entities created by Seed.
type SeedResult struct {
	App   *Application
	Epoch *Epoch
	Input *Input
}

// AdvanceEpochStatus persists the proof and chain evidence required by the
// target status. It uses the same repository entry points as the services.
func AdvanceEpochStatus(
	ctx context.Context, t *testing.T, repo repository.Repository,
	nameOrAddress string, epoch *Epoch, target EpochStatus,
) {
	t.Helper()
	if epoch.Status == target {
		return
	}
	if epoch.Status == EpochStatus_Open {
		epoch.Status = EpochStatus_Closed
		require.NoError(t, repo.UpdateEpochStatus(ctx, nameOrAddress, epoch))
	}
	if target == EpochStatus_Closed {
		require.Equal(t, target, epoch.Status)
		return
	}
	if epoch.Status == EpochStatus_Closed {
		position := epoch.InputIndexUpperBound
		proof := SnapshotStateProof(ctx, t, repo, nameOrAddress, position)
		require.NoError(t, repo.UpdateEpochInputsProcessed(
			ctx, epoch.ApplicationID, nameOrAddress, epoch.Index, proof, SnapshotBoundary(position)))
		epoch.Status = EpochStatus_InputsProcessed
		applyStateProofToEpoch(epoch, proof)
	}
	if target == EpochStatus_InputsProcessed {
		require.Equal(t, target, epoch.Status)
		return
	}
	if epoch.Status == EpochStatus_InputsProcessed {
		setDummyClaimFields(ctx, t, repo, nameOrAddress, epoch)
	}
	if target == EpochStatus_ClaimComputed {
		require.Equal(t, target, epoch.Status)
		return
	}
	app, err := repo.GetApplication(ctx, nameOrAddress)
	require.NoError(t, err)
	require.NotNil(t, app)
	if app.ConsensusType == Consensus_PRT {
		require.Equal(t, EpochStatus_ClaimAccepted, target)
		storePRTAcceptedFixture(ctx, t, repo, app, epoch)
		return
	}
	observeAQClaimFixture(ctx, t, repo, app, epoch, target)
}

func observeAQClaimFixture(
	ctx context.Context, t *testing.T, repo repository.Repository,
	app *Application, epoch *Epoch, target EpochStatus,
) {
	t.Helper()
	require.NotNil(t, epoch.MachineHash)
	require.NotNil(t, epoch.TxBufferDataBlock)
	cursor, err := repo.GetEventLastCheckBlock(ctx, app.ID, MonitoredEvent_ClaimFacts)
	require.NoError(t, err)
	block := max(cursor, epoch.LastBlock) + 1
	fact := repository.ClaimFact{WindowEnd: epoch.LastBlock, Machine: *epoch.MachineHash, Outputs: *epoch.TxBufferDataBlock}
	if target == EpochStatus_ClaimLost {
		fact.Machine = UniqueHash()
	}
	if target == EpochStatus_ClaimStaged || target == EpochStatus_ClaimAccepted || target == EpochStatus_ClaimLost {
		if epoch.StagedAtBlock == nil {
			fact.Stage = &repository.EpochEvent{Block: block, TransactionHash: UniqueHash()}
		}
		if target == EpochStatus_ClaimAccepted {
			block++
			fact.Acceptance = &repository.EpochEvent{Block: block, TransactionHash: UniqueHash()}
		}
		require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, nil, block))
		require.NoError(t, repo.StoreClaimFacts(ctx, app.ID, cursor, block, []repository.ClaimFact{fact}))
	}
	if target != EpochStatus_ClaimLost && epoch.SubmittedAtBlock == nil {
		submission := repository.EpochEvent{Block: block, TransactionHash: UniqueHash()}
		if app.ConsensusType == Consensus_Authority {
			require.NotNil(t, fact.Stage, "an Authority fixture submits when it stages")
			submission = *fact.Stage
		} else if fact.Stage != nil {
			submission.Block = fact.Stage.Block
		}
		require.NoError(t, repo.StoreEpochSubmission(ctx, app.ID, epoch.Index, submission, nil))
	}
	result, err := repo.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{
		ApplicationID: app.ID, Index: epoch.Index, ObservedBlock: block,
	})
	require.NoError(t, err)
	require.Equal(t, target, result.Status)
	stored, err := repo.GetEpoch(ctx, app.Name, epoch.Index)
	require.NoError(t, err)
	require.NotNil(t, stored)
	*epoch = *stored
}

func storePRTAcceptedFixture(ctx context.Context, t *testing.T, repo repository.Repository, app *Application, epoch *Epoch) {
	t.Helper()
	cursor, err := repo.GetEventLastCheckBlock(ctx, app.ID, MonitoredEvent_EpochSealed)
	require.NoError(t, err)
	next, err := repo.GetEpoch(ctx, app.Name, epoch.Index+1)
	require.NoError(t, err)
	if next == nil {
		next = &Epoch{
			Index: epoch.Index + 1, FirstBlock: epoch.LastBlock, LastBlock: max(cursor, epoch.LastBlock) + 1, Status: EpochStatus_Closed,
			InputIndexLowerBound: epoch.InputIndexUpperBound, InputIndexUpperBound: epoch.InputIndexUpperBound,
			TournamentAddress: new(UniqueAddress()),
		}
	}
	block := next.LastBlock
	acceptance := repository.EpochEvent{Block: block, TransactionHash: UniqueHash()}
	require.NoError(t, repo.StoreDaveSealedEpochs(ctx, repository.NewDaveInputSource(app), cursor, block, []repository.SealedEpoch{
		{Epoch: next, Acceptance: &acceptance},
	}))
	admission := VerifyDeploymentFixture(ctx, t, repo, app, block)
	require.NoError(t, repo.StorePRTChosenResult(ctx, *admission, epoch.Index, acceptance, *epoch.MachineHash, *epoch.TxBufferDataBlock))
	result, err := repo.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{
		ApplicationID: app.ID, Index: epoch.Index, ObservedBlock: block, Deployment: admission, PRTAcceptance: &acceptance,
	})
	require.NoError(t, err)
	require.Equal(t, EpochStatus_ClaimAccepted, result.Status)
	stored, err := repo.GetEpoch(ctx, app.Name, epoch.Index)
	require.NoError(t, err)
	require.NotNil(t, stored)
	*epoch = *stored
}

// MarkForeclosedFixture supplies observation provenance and runs the single
// foreclosure writer. The test must persist the application foreclosure first.
func MarkForeclosedFixture(
	ctx context.Context, t *testing.T, repo repository.Repository, app *Application, block uint64,
) repository.ForeclosureResult {
	t.Helper()
	request := repository.ForeclosureRequest{ApplicationID: app.ID, ObservedBlock: block}
	role := "claimer"
	if app.ConsensusType == Consensus_PRT {
		role = "prt"
		request.Deployment = VerifyDeploymentFixture(ctx, t, repo, app, block)
	}
	for _, key := range []string{"evm-reader", role} {
		require.NoError(t, repo.(NodeConfigWriter).SaveNodeConfigRaw(ctx, key, []byte("{\"DefaultBlock\":\"FINALIZED\"}")))
	}
	result, err := repo.MarkForeclosedEpochs(ctx, request)
	require.NoError(t, err)
	return result
}

func proofSiblingsToHashes(siblings [][32]byte) []common.Hash {
	hashes := make([]common.Hash, len(siblings))
	for i := range siblings {
		hashes[i] = common.Hash(siblings[i])
	}
	return hashes
}

func applyStateProofToEpoch(epoch *Epoch, proof *StateProof) {
	epoch.MachineHash = Pointer(proof.MachineHash)
	epoch.TxBufferDataBlock = Pointer(proof.TxBufferDataBlock)
	epoch.TxBufferProof = proofSiblingsToHashes(proof.TxBufferProof)
	epoch.IflagsYDataBlock = Pointer(proof.IflagsYDataBlock)
	epoch.IflagsYProof = proofSiblingsToHashes(proof.IflagsYProof)
	epoch.HtifTohostDataBlock = Pointer(proof.HtifTohostDataBlock)
	epoch.HtifTohostProof = proofSiblingsToHashes(proof.HtifTohostProof)
}

// SnapshotBoundary supplies the catalog URI for a repository-only fixture.
func SnapshotBoundary(position uint64) repository.SnapshotBoundary {
	boundary := repository.SnapshotBoundary{Position: position}
	if position > 0 {
		boundary.URI = fmt.Sprintf("fixtures/snapshots/%d", position)
	}
	return boundary
}

// SnapshotStateProof makes a structural proof for repository tests that do not
// exercise proof cryptography. It uses the stored template or input machine root.
func SnapshotStateProof(
	ctx context.Context, t *testing.T, repo repository.Repository, nameOrAddress string, position uint64,
) *StateProof {
	t.Helper()
	proof := DummyStateProof()
	if position == 0 {
		app, err := repo.GetApplication(ctx, nameOrAddress)
		require.NoError(t, err)
		require.NotNil(t, app)
		proof.MachineHash = app.TemplateHash
		return proof
	}
	input, err := repo.GetInput(ctx, nameOrAddress, position-1)
	require.NoError(t, err)
	require.NotNil(t, input)
	require.NotNil(t, input.MachineHash)
	proof.MachineHash = *input.MachineHash
	return proof
}

// DummyStateProof returns a structurally complete proof of an accepted
// boundary for repository tests. Its sibling hashes are placeholder values.
func DummyStateProof() *StateProof {
	const htifYieldDevice = 2
	proof := &StateProof{
		TxBufferDataBlock:   UniqueHash(),
		MachineHash:         UniqueHash(),
		IflagsYDataBlock:    common.Hash{8: 1},
		HtifTohostDataBlock: common.Hash{16: common.HashLength, 20: 1, 22: 1, 23: htifYieldDevice},
	}
	for range StateProofSiblingCount {
		proof.TxBufferProof = append(proof.TxBufferProof, UniqueHash())
		proof.IflagsYProof = append(proof.IflagsYProof, UniqueHash())
		proof.HtifTohostProof = append(proof.HtifTohostProof, UniqueHash())
	}
	return proof
}

// DummyTerminalStateProof returns a complete fixture with no pending manual yield.
func DummyTerminalStateProof() *StateProof {
	proof := DummyStateProof()
	proof.IflagsYDataBlock = common.Hash{}
	return proof
}

// setDummyClaimFields supplies local result fields for the
// INPUTS_PROCESSED → CLAIM_COMPUTED transition.
func setDummyClaimFields(
	ctx context.Context, t *testing.T,
	repo repository.Repository,
	nameOrAddress string,
	epoch *Epoch,
) {
	t.Helper()

	app, err := repo.GetApplication(ctx, nameOrAddress)
	require.NoError(t, err)
	if app.IsDaveConsensus() {
		commitHash := UniqueHash()
		epoch.Commitment = &commitHash
		epoch.CommitmentProof = []common.Hash{UniqueHash()}
	}
	if epoch.CalculatedOutputsRoot == nil {
		epoch.CalculatedOutputsRoot = epoch.TxBufferDataBlock
	}
	epoch.Status = EpochStatus_ClaimComputed
	err = repo.StoreClaimAndProofs(ctx, epoch, nil)
	require.NoError(t, err)
}

// Seed creates and persists a minimal Application with one Epoch and one Input.
func Seed(ctx context.Context, t *testing.T, repo repository.Repository) *SeedResult {
	t.Helper()
	return SeedWithConsensus(ctx, t, repo, Consensus_Authority)
}

// SeedWithConsensus creates and persists a minimal Application with the given consensus.
func SeedWithConsensus(ctx context.Context, t *testing.T, repo repository.Repository, consensus Consensus) *SeedResult {
	t.Helper()

	app := NewApplicationBuilder().WithConsensus(consensus).Create(ctx, t, repo)

	epoch := NewEpochBuilder(app.ID).
		WithIndex(0).
		WithStatus(EpochStatus_Closed).
		WithBlocks(0, 9).
		WithInputBounds(0, 0).
		Build()

	input := NewInputBuilder().
		WithIndex(0).
		WithBlockNumber(5).
		Build()

	epochInputMap := map[*Epoch][]*Input{epoch: {input}}
	err := repo.CreateEpochsAndInputs(ctx, app, epochInputMap, 10)
	require.NoError(t, err)

	return &SeedResult{
		App:   app,
		Epoch: epoch,
		Input: input,
	}
}

// VerifyDeploymentFixture supplies an observed runtime and a verified policy row.
func VerifyDeploymentFixture(ctx context.Context, t *testing.T, repo repository.Repository, app *Application,
	block uint64,
) *repository.DeploymentAssessment {
	t.Helper()
	const fixtureEmulatorVersion = 22000
	identity := AdvancerMachineIdentity{
		MarchID: CartesiMachineMarchID, PristineHash: UarchPristineStateHash(), Version: fixtureEmulatorVersion,
	}
	_, err := repo.StoreAdvancerMachineIdentity(ctx, identity)
	require.NoError(t, err)
	_, raw, err := repository.LoadAdvancerMachineIdentity(ctx, repo)
	require.NoError(t, err)
	admission := repository.DeploymentAssessment{Identity: repository.NewDeploymentIdentity(app), MachineIdentity: raw}
	require.NoError(t, repo.StoreDisputeDeploymentVerification(ctx, repository.DisputeDeploymentVerification{
		DeploymentAssessment: admission, Block: block, Result: VerificationVerified,
	}))
	return &admission
}
