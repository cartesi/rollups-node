// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"slices"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
)

// Only STEP witnesses can cross a publication pass. The checked match values
// identify them and the two leaf clocks bound their lifetime.
type leafWitness struct {
	data      []byte
	expiresAt uint64
}

// A provider may echo the request that contains the witness. Keep its
// classification available to the sender and render only a fixed message.
type stepPublicationError struct{ cause error }

func (e *stepPublicationError) Error() string { return "PRT STEP publication failed" }
func (e *stepPublicationError) Unwrap() error { return e.cause }

type leafWitnessScanContext struct{}

type leafWitnessScan struct {
	seen       map[disputeWorkKey]struct{}
	incomplete bool
}

func (scan *leafWitnessScan) record(key disputeWorkKey) {
	if scan == nil {
		return
	}
	if scan.seen == nil {
		scan.seen = make(map[disputeWorkKey]struct{})
	}
	scan.seen[key] = struct{}{}
}

func (w *disputeWorker) hasLeafWitness(appID int64, tournament common.Address) bool {
	if w == nil {
		return false
	}
	if w.active != nil && w.active.request.witness && w.active.request.key.application == appID &&
		w.active.request.key.tournament == tournament {
		return true
	}
	for key := range w.witnesses {
		if key.application == appID && key.tournament == tournament {
			return true
		}
	}
	return false
}

func (w *disputeWorker) finishLeafWitnessScan(appID int64, seen map[disputeWorkKey]struct{}) {
	if w == nil {
		return
	}
	w.discardLeafWitnesses(func(key disputeWorkKey) bool {
		_, live := seen[key]
		return key.application == appID && !live
	})
}

func (w *disputeWorker) discardLeafWitnesses(remove func(disputeWorkKey) bool) {
	for key := range w.witnesses {
		if remove(key) {
			delete(w.witnesses, key)
		}
	}
	if w.active != nil && w.active.request.witness && remove(w.active.request.key) {
		w.active.supersede()
	}
}

// The live scan uses a local commitment filter. Verify absence before using an
// omitted application to discard any witness, including an active one.
func (s *delivery) pruneUnlistedLeafWitnesses(ctx context.Context, checked map[int64]struct{}) {
	w := s.disputeWorker
	if w == nil {
		return
	}
	apps := make(map[int64]*model.Application)
	reads := make(map[int64]bool)
	w.discardLeafWitnesses(func(key disputeWorkKey) bool {
		if _, seen := checked[key.application]; seen {
			return false
		}
		if !reads[key.application] {
			reads[key.application] = true
			app, err := s.repository.GetApplication(ctx, key.address.Hex())
			if err == nil || errors.Is(err, repository.ErrNotFound) {
				apps[key.application] = app
			}
		}
		app, certain := apps[key.application]
		if !certain {
			return false
		}
		if !applicationAllowsDisputeWork(app) || app.ID != key.application {
			return true
		}
		epoch, err := s.repository.GetEpoch(ctx, app.IApplicationAddress.Hex(), key.epoch)
		if err != nil || epoch == nil || epoch.ApplicationID != key.application {
			return false
		}
		return epoch.AcceptedAtBlock != nil || !slices.Contains(model.NonTerminalEpochStatuses(), epoch.Status)
	})
}
