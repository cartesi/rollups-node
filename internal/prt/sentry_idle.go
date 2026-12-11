// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"slices"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
)

var ordinaryEpochActions = [...]actionKind{joinTournament, recoverBond, acceptTournament, stageTournament}

type sentryBlocker struct {
	action actionID
	reason string
	err    error
	nonce  uint64
}

type sentryAppInventory struct {
	capture         deploymentCapture
	blocker         *sentryBlocker
	hasOrdinaryCall bool
}

// The publisher owns this inventory for one Next planning pass or one Recheck
// after signing. With an inventory, ordinary reads record page coverage,
// outcomes and pinned views in their original order. A nil inventory collects
// nothing. A post-sign inventory can reuse same-head reads and keeps epoch and
// bond cursors and ordinary warning timers out of the publisher's state.
type sentryInventory struct {
	head, facts txsender.BlockRef
	apps        []*model.Application
	pages       map[actionKind]bool
	byApp       map[repository.DeploymentIdentity]*sentryAppInventory
	global      *sentryBlocker
	firstPage   bool
	pageLimit   bool
	boundary    int64
	postSign    bool
	snapshots   map[sentrySnapshotKey]daveConsensusSnapshot
	seals       map[sentrySnapshotKey]CurrentSealedEpoch
}

type sentrySnapshotKey struct {
	dave common.Address
	head txsender.BlockRef
}

// The ordinary planning pass reads every view in its original order. The
// post-sign pass can reuse a validated view at the same hash.
func readEpochSnapshot(ctx context.Context, dave common.Address, reader DaveConsensusAdapter,
	head txsender.BlockRef,
) (daveConsensusSnapshot, error) {
	i := sentryInventoryOf(ctx)
	key := sentrySnapshotKey{dave: dave, head: head}
	if i != nil && i.postSign && ctx.Err() == nil {
		if view, found := i.snapshots[key]; found {
			return view, nil
		}
	}
	view, err := readDaveConsensusSnapshot(ctx, reader, head.Number)
	if i != nil && err == nil && head.Hash != (common.Hash{}) {
		i.snapshots[key] = view
		i.rememberSeal(dave, head, view.sealed)
	}
	return view, err
}

func sentrySnapshot(ctx context.Context, dave common.Address, reader DaveConsensusAdapter,
	head txsender.BlockRef,
) (daveConsensusSnapshot, error) {
	if i := sentryInventoryOf(ctx); i != nil && ctx.Err() == nil {
		if view, found := i.snapshots[sentrySnapshotKey{dave: dave, head: head}]; found {
			return view, nil
		}
	}
	return readEpochSnapshot(ctx, dave, reader, head)
}

type sentryInventoryKey struct{}

func newSentryInventory(head, facts txsender.BlockRef, postSign bool) *sentryInventory {
	return &sentryInventory{
		head: head, facts: facts, postSign: postSign,
		pages: make(map[actionKind]bool), byApp: make(map[repository.DeploymentIdentity]*sentryAppInventory),
		snapshots: make(map[sentrySnapshotKey]daveConsensusSnapshot),
		seals:     make(map[sentrySnapshotKey]CurrentSealedEpoch),
	}
}

func sentryInventoryOf(ctx context.Context) *sentryInventory {
	i, _ := ctx.Value(sentryInventoryKey{}).(*sentryInventory)
	return i
}

func sentryPostSign(ctx context.Context) bool {
	i := sentryInventoryOf(ctx)
	return i != nil && i.postSign
}

func (i *sentryInventory) rememberSeal(dave common.Address, head txsender.BlockRef, seal CurrentSealedEpoch) {
	if i != nil && head == i.head && head.Hash != (common.Hash{}) && seal.Tournament != (common.Address{}) {
		i.seals[sentrySnapshotKey{dave: dave, head: head}] = seal
	}
}

func (i *sentryInventory) start(s *delivery, app *model.Application) {
	if i == nil {
		return
	}
	key := deploymentIdentity(app)
	if _, known := i.byApp[key]; !known {
		i.byApp[key] = &sentryAppInventory{capture: s.deployments.capture(key)}
	}
}

func (i *sentryInventory) blockAll(reason string, err error) {
	if i != nil && i.global == nil {
		i.global = &sentryBlocker{reason: reason, err: err}
	}
}

func (i *sentryInventory) page(kind actionKind, after, through int64, apps []*model.Application) {
	if i == nil {
		return
	}
	complete := after == 0 && (through == 0 && len(apps) == 0 ||
		len(apps) > 0 && apps[len(apps)-1].ID == through)
	if after == 0 && uint64(len(apps)) == deliveryApplicationPageSize && apps[len(apps)-1].ID < through {
		i.pageLimit, i.boundary = true, through
	}
	if !complete {
		i.blockAll("incomplete_application_page", nil)
		return
	}
	if !i.firstPage {
		i.apps, i.firstPage = slices.Clone(apps), true
	} else if !slices.EqualFunc(i.apps, apps, func(a, b *model.Application) bool {
		return deploymentIdentity(a) == deploymentIdentity(b)
	}) {
		i.blockAll("application_inventory_changed", nil)
	}
	i.pages[kind] = true
}

// Every leaf of a joined error must be conclusive for this ordinary kind.
func sentryPlanConclusive(kind actionKind, err error) bool {
	switch cause := err.(type) {
	case *disputeSealUnobserved:
		return kind == defendDispute
	case *actionBlockForeclosure:
		// Only a new stage or accept gets this wait. The kinds are also named here, as in
		// each case of this switch, so that the switch gives the whole turn rule.
		return kind == stageTournament || kind == acceptTournament
	case *differentRootWinner:
		return kind == joinTournament || kind == stageTournament || kind == acceptTournament
	case *model.DeploymentRefusal:
		return cause.Conclusive
	case *joinRefusal:
		// An invalid clock supplies no closing proof.
		return (cause.cause != nil || cause.deadline != 0) && sentryPlanConclusive(kind, cause.Unwrap())
	case interface{ Unwrap() []error }:
		for _, child := range cause.Unwrap() {
			if !sentryPlanConclusive(kind, child) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		// A wrapper with no cause supplies no proof that the kind has no work.
		inner := cause.Unwrap()
		return inner != nil && sentryPlanConclusive(kind, inner)
	default:
		return err == nil || err == errDisputeInactive || err == txsender.ErrIneligible
	}
}

func (i *sentryInventory) result(app *model.Application, kind actionKind, call *plannedAction, err error) {
	if i == nil {
		return
	}
	if call != nil {
		if entry := i.byApp[deploymentIdentity(app)]; entry != nil {
			entry.hasOrdinaryCall = true
		}
		i.blockApp(app, call.Key, "ordinary_candidate", err)
	} else if !sentryPlanConclusive(kind, err) {
		i.blockApp(app, actionID{Kind: kind}, "ordinary_planning", err)
	}
}

func (i *sentryInventory) blockApp(app *model.Application, key actionID, reason string, err error) {
	if i == nil {
		return
	}
	entry := i.byApp[deploymentIdentity(app)]
	if entry == nil {
		i.blockAll("application_inventory_changed", err)
		return
	}
	key.ApplicationID, key.Application = app.ID, app.IApplicationAddress
	if entry.blocker == nil {
		entry.blocker = &sentryBlocker{action: key, reason: reason, err: err}
	}
}

func recordSentryRecovery(ctx context.Context, app *model.Application, reason string, err error) {
	if sentryPlanConclusive(recoverBond, err) && err != nil {
		return
	}
	sentryInventoryOf(ctx).blockApp(app, actionID{Kind: recoverBond}, reason, err)
}

func (i *sentryInventory) deploymentExclusion(app *model.Application) (*model.DeploymentRefusal, bool) {
	entry := i.byApp[deploymentIdentity(app)]
	if entry == nil {
		return nil, false
	}
	return sentryAllKindsWithheld(entry.capture.snapshot)
}

func sentryAllKindsWithheld(snapshot deploymentSnapshot) (*model.DeploymentRefusal, bool) {
	for _, kind := range ordinaryEpochActions {
		if snapshot.actionRefusal(kind) == nil {
			return nil, false
		}
	}
	refusal, ok := errors.AsType[*model.DeploymentRefusal](snapshot.actionRefusal(defendDispute))
	return refusal, ok
}

// deploymentRefusal refuses a defense exactly when it refuses a join, so the
// ordinary kinds also show when a gate admits the defense scan again.
func sentryGateAdmitsNewKind(captured, current deploymentSnapshot) bool {
	return slices.ContainsFunc(ordinaryEpochActions[:], func(kind actionKind) bool {
		return captured.actionRefusal(kind) != nil && current.actionRefusal(kind) == nil
	})
}

// Both admission and post-sign checks apply this predicate to ordinary results
// before selection can discard refused or temporarily reserved work.
func (i *sentryInventory) signerIdleAt(s *delivery, head txsender.BlockRef) *sentryBlocker {
	if i == nil || i.head != head {
		return &sentryBlocker{reason: "ordinary_inventory_stale"}
	}
	if i.global != nil {
		return i.global
	}
	for _, kind := range ordinaryEpochActions {
		if !i.pages[kind] {
			return &sentryBlocker{action: actionID{Kind: kind}, reason: "ordinary_inventory_incomplete"}
		}
	}
	if s.disputeWorker != nil && !i.pages[defendDispute] {
		return &sentryBlocker{action: actionID{Kind: defendDispute}, reason: "cleanup_inventory_incomplete"}
	}
	if len(i.byApp) != len(i.apps) {
		return &sentryBlocker{reason: "application_inventory_changed"}
	}
	for _, app := range i.apps {
		key := deploymentIdentity(app)
		entry := i.byApp[key]
		current := s.deployments.capture(key)
		// A republish cannot invalidate a complete scan with no call unless it
		// admits a kind the scan's gate withheld. Keep the scan's own blockers.
		if entry == nil || entry.capture.revision != current.revision &&
			(entry.hasOrdinaryCall || sentryGateAdmitsNewKind(entry.capture.snapshot, current.snapshot)) {
			return &sentryBlocker{action: actionID{ApplicationID: app.ID, Application: app.IApplicationAddress},
				reason: "deployment_gate_changed"}
		}
		if _, excluded := i.deploymentExclusion(app); excluded && !entry.hasOrdinaryCall {
			continue
		}
		if entry.blocker != nil {
			return entry.blocker
		}
	}
	for _, worker := range s.disputeWorkers() {
		if worker == nil {
			continue
		}
		for _, request := range []*disputeWorkRequest{worker.best, activeDisputeRequest(worker)} {
			if request != nil &&
				(request.expiresAt == 0 || canIncludeBefore(head.Number, 1, request.expiresAt)) {
				key := request.key
				return &sentryBlocker{action: actionID{ApplicationID: key.application, Application: key.address, Kind: defendDispute},
					reason: "dispute_preparation"}
			}
		}
	}
	return nil
}

func activeDisputeRequest(worker *disputeWorker) *disputeWorkRequest {
	if worker.active == nil {
		return nil
	}
	return &worker.active.request
}

// Recheck the one enabled page from its first row. The private epoch and bond
// planners use fresh cursor maps and leave the publisher's sweeps where they are.
func (s *delivery) sentryEpochInventory(ctx context.Context, i *sentryInventory) error {
	reads := &delivery{
		Service: s.Service, deliveryBackend: s.deliveryBackend, disputeBonds: s.disputeBonds,
		deliverySweeps: make(map[actionKind]*applicationSweep), rootBondRecoveryScans: make(map[int64]*rootBondRecoveryScan),
		childRecoveryAfter: make(map[int64]*common.Address),
	}
	// Reuse all normal per-kind checks, without starting in the middle of a scan.
	ctx = context.WithValue(ctx, sentryInventoryKey{}, i)
	apps, err := reads.nextDeliveryApplications(ctx, joinTournament)
	if err != nil {
		i.blockAll("application_inventory_read", err)
		return err
	}
	if i.global != nil {
		return nil
	}
	for _, kind := range ordinaryEpochActions {
		for _, app := range apps {
			result := reads.planOrdinaryApplication(ctx, app, kind, i.head, i.facts)
			if txsender.PassInvalid(result.err) || txsender.PassInvalid(result.childErr) || ctx.Err() != nil {
				return errors.Join(result.err, result.childErr, ctx.Err())
			}
		}
		i.pages[kind] = true
	}
	return nil
}

func (s *deliveryPass) refreshSentryInventory(ctx context.Context, head, facts txsender.BlockRef) (*sentryInventory, error) {
	// Refresh local outcomes and gate decisions. Only pinned chain data can
	// carry over from the previous pass, and only for the same hash.
	i := newSentryInventory(head, facts, true)
	if s.sentryInventory != nil && s.sentryInventory.head == head {
		i.snapshots = s.sentryInventory.snapshots
		i.seals = s.sentryInventory.seals
	}
	if err := s.verifyPublicationPair(ctx, facts, head); err != nil {
		i.blockAll("unverified_observation", err)
		return i, err
	}
	if err := s.sentryEpochInventory(ctx, i); err != nil && (txsender.PassInvalid(err) || ctx.Err() != nil) {
		return i, err
	}
	if i.global != nil || s.disputeWorker == nil {
		return i, nil
	}
	ctx = context.WithValue(ctx, sentryInventoryKey{}, i)
	// Use the publisher's real defense scan. It can update its workers, clocks
	// and reservations. The private cursor pass above only checks epoch and bond work.
	i.pages[defendDispute] = true
	_, err := s.scanDisputeCandidates(ctx, head, facts, i.apps)
	if txsender.PassInvalid(err) || ctx.Err() != nil {
		return i, err
	}
	return i, nil
}

func (s *deliveryPass) sentryBlocker(ctx context.Context, head txsender.BlockRef, i *sentryInventory) (*sentryBlocker, error) {
	if err := s.disputeInventoryError(head); err != nil {
		if txsender.PassInvalid(err) || ctx.Err() != nil {
			return nil, errors.Join(err, ctx.Err())
		}
		return &sentryBlocker{action: actionID{Kind: defendDispute}, reason: "live_dispute_inventory", err: err}, nil
	}
	if reserved, err := s.disputeReserves(ctx, head, actionID{}, 0, s.candidateUnavailable); reserved {
		if txsender.PassInvalid(err) || ctx.Err() != nil {
			return nil, errors.Join(err, ctx.Err())
		}
		blocker := &sentryBlocker{action: actionID{Kind: defendDispute}, reason: "dispute_reservation", err: err}
		for scope, reservation := range s.disputeReservations {
			if reservation.blocks(head.Number, 0, 0) {
				blocker.action = scope
				break
			}
		}
		return blocker, nil
	}
	return i.signerIdleAt(s.delivery, head), nil
}
