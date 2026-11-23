// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
)

// The application selects this consensus through its outputs validator. A
// different value can come after the node stored epochs of the registered
// consensus, so the alert keeps the application registered until the
// obligations of those epochs close.
const consensusAddressCause = "consensus_address"

const (
	consensusMismatchAlert = "PRT registration mismatch. Keep the application registered and enabled " +
		"until each obligation in the obligations field closes and each bond is recovered"
	registrationMismatchAlert = "PRT registration mismatch. Re-register with the correct contract links"
)

type registrationNotice struct {
	cause    string
	expected common.Address
	actual   common.Address
	at       time.Time
}

func (r *Service) checkDaveInputSource(
	ctx context.Context, app appContracts, block uint64,
) (*repository.DaveInputSource, error) {
	if app.applicationContract == nil || app.daveConsensus == nil {
		return nil, errors.New("application or Dave consensus adapter is unavailable")
	}
	hash, err := r.observationBlockHash(ctx, block)
	if err != nil {
		return nil, err
	}
	opts := blockCallOpts(ctx, block, hash)
	source := repository.NewDaveInputSource(app.application)
	checks := []struct {
		cause    string
		expected common.Address
		read     func(*bind.CallOpts) (common.Address, error)
	}{
		{"dave_application_address", source.ApplicationAddress, app.daveConsensus.GetApplicationContract},
		{consensusAddressCause, source.ConsensusAddress, app.applicationContract.GetOutputsMerkleRootValidator},
		{"input_box", source.InputBox, app.daveConsensus.GetInputBox},
	}
	for _, check := range checks {
		actual, err := check.read(opts)
		if errors.Is(err, bind.ErrNoCode) {
			return nil, errContractNotDeployedAtBlock
		}
		if err != nil {
			return nil, fmt.Errorf("read registered Dave linkage %s: %w", check.cause, err)
		}
		if actual == (common.Address{}) {
			return nil, fmt.Errorf("%w: missing registered Dave linkage %s", errInconclusiveEpochView, check.cause)
		}
		if actual == check.expected {
			continue
		}
		if err := r.requireObservationBlock(ctx, block, hash); err != nil {
			return nil, err
		}
		if err := r.repository.RecordRegistrationMismatch(ctx, source, block, check.cause); err != nil {
			return nil, fmt.Errorf("record Dave registration mismatch: %w", err)
		}
		r.reportRegistrationMismatch(ctx, app, block, hash, check.cause, check.expected, actual)
		return nil, nil
	}
	if err := r.requireObservationBlock(ctx, block, hash); err != nil {
		return nil, err
	}
	// A view older than the stored record, as from a backend that is behind,
	// does not end the record or its alert. A pass at a newer block can.
	if record := app.application.Verification.Registration; record != nil && block < uint64(record.Block) {
		return &source, nil
	}
	r.deleteRegistrationMismatch(ctx, app, source, block, hash)
	delete(r.registrationNotices, source.ApplicationID)
	return &source, nil
}

// deleteRegistrationMismatch ends the stored REGISTRATION mismatch after the
// reader reads the registered links again. The application list carries the
// stored record: a healthy application needs no statement, and a new reader
// finds the record after a restart. A failed delete does not stop the scan of
// this pass; the next pass tries again.
func (r *Service) deleteRegistrationMismatch(
	ctx context.Context, app appContracts, source repository.DaveInputSource, block uint64, hash common.Hash,
) {
	if !registrationMismatchRecorded(app.application) {
		return
	}
	err := r.repository.DeleteRegistrationMismatch(ctx, source)
	if errors.Is(err, repository.ErrNoUpdate) {
		return
	}
	if err != nil {
		if ctx.Err() == nil {
			r.Logger.Warn("Cannot delete the Dave registration mismatch record; the next pass tries again",
				"application", app.application.Name, "address", source.ApplicationAddress, "block", block, "error", err)
		}
		return
	}
	r.Logger.Info("Dave input source check resumed", "application", app.application.Name,
		"address", source.ApplicationAddress, "block", block, "block_hash", hash)
}

// registrationMismatchRecorded reports whether the application list carries a
// stored REGISTRATION mismatch, which the reader deletes after it reads the
// registered links again.
func registrationMismatchRecorded(app *model.Application) bool {
	record := app.Verification.Registration
	return record != nil && record.Result == model.VerificationMismatch
}

func (r *Service) reportRegistrationMismatch(
	ctx context.Context, app appContracts, block uint64, hash common.Hash, cause string, expected, actual common.Address,
) {
	const noticeInterval = 30 * time.Second
	id := app.application.ID
	previous := r.registrationNotices[id]
	if previous.cause == cause && previous.expected == expected && previous.actual == actual &&
		time.Since(previous.at) < noticeInterval {
		return
	}
	if r.registrationNotices == nil {
		r.registrationNotices = make(map[int64]registrationNotice)
	}
	r.registrationNotices[id] = registrationNotice{cause: cause, expected: expected, actual: actual, at: time.Now()}
	fields := []any{"application", app.application.Name, "address", app.application.IApplicationAddress,
		"kind", "REGISTRATION", "result", "MISMATCH", "cause", cause, "expected", expected, "actual", actual,
		"block", block, "block_hash", hash}
	if repo, ok := r.repository.(prtprotection.Repository); ok {
		const lookupBudget = 250 * time.Millisecond
		lookup, cancel := context.WithTimeout(ctx, lookupBudget)
		clocks, err := prtprotection.StoredClocks(lookup, repo, app.application, 0)
		cancel()
		var obligations []map[string]any
		for _, clock := range clocks {
			obligation := map[string]any{"epoch": clock.EpochIndex, "root": clock.Root, "source": clock.Source,
				"commitment": clock.Commitment, "clock_available": clock.ClosingBlock != nil}
			if clock.ClosingBlock != nil {
				obligation["closing_block"] = *clock.ClosingBlock
			}
			if clock.Err != nil {
				obligation["clock_error"] = clock.Err.Error()
			}
			obligations = append(obligations, obligation)
		}
		fields = append(fields, "obligations", obligations, "clock_inventory_available", err == nil && len(clocks) != 0,
			"clock_discovery_error", err)
	}
	alert := registrationMismatchAlert
	if cause == consensusAddressCause {
		alert = consensusMismatchAlert
	}
	r.Logger.Error(alert, fields...)
}
