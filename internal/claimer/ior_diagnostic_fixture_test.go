// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
)

type iorDiagnosticRepository struct {
	*observationTestRepo
	covering *repository.CoveringClaimAcceptance
	readErr  error
	page     repository.ClaimPage
	refresh  func(repository.ClaimFact) error
}

func (r *iorDiagnosticRepository) ReadCoveringClaimAcceptance(
	_ context.Context, _ int64, from, head uint64,
) (*repository.CoveringClaimAcceptance, error) {
	if r.readErr != nil {
		return nil, r.readErr
	}
	if r.covering != nil && r.covering.WindowEnd >= from && r.covering.Block <= head {
		return r.covering, nil
	}
	return nil, nil
}

func (r *iorDiagnosticRepository) SelectClaimDiagnosticsPage(
	context.Context, repository.ClaimCursor, uint64, bool,
) (repository.ClaimPage, error) {
	return r.page, r.readErr
}

func (r *iorDiagnosticRepository) RefreshEpochStage(_ context.Context, _ int64, _ uint64, fact repository.ClaimFact) error {
	return r.refresh(fact)
}

type iorDiagnosticChain struct {
	*observationTestChain
	stage        *repository.EpochEvent
	stageErr     error
	readCovering func(uint64, txsender.BlockRef) (*repository.CoveringClaimAcceptance, error)
}

func (r *iorDiagnosticChain) findReplacementStage(
	context.Context, *model.Application, *model.Epoch, txsender.BlockRef,
) (*repository.EpochEvent, error) {
	return r.stage, r.stageErr
}

func (r *iorDiagnosticChain) findCoveringAcceptance(_ context.Context, _ *model.Application, _ *model.Epoch,
	from uint64, at txsender.BlockRef,
) (*repository.CoveringClaimAcceptance, error) {
	if r.readCovering != nil {
		return r.readCovering(from, at)
	}
	return nil, nil
}

func newIORDiagnosticFixture(t *testing.T) (*Service, *iorDiagnosticRepository, *iorDiagnosticChain, *model.Application, *bytes.Buffer) {
	t.Helper()
	observer, repo, chain, app := observerFixture(t)
	r := &iorDiagnosticRepository{observationTestRepo: repo}
	c := &iorDiagnosticChain{observationTestChain: chain}
	observer.repository, observer.blockchain = r, c
	var logs bytes.Buffer
	service := &Service{defaultBlock: observer.policy, claimObserver: observer}
	service.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	return service, r, c, app, &logs
}

func setMatchingIORAcceptance(epoch *model.Epoch, event repository.EpochEvent) {
	epoch.AcceptedAtBlock, epoch.AcceptedTransactionHash = &event.Block, &event.TransactionHash
	epoch.ChainMachineHash, epoch.ChainOutputsRoot = epoch.MachineHash, epoch.TxBufferDataBlock
}
