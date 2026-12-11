// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	artifactInvalid           = "prt_dispute_artifact_invalid"
	artifactReadbackInvalid   = "prt_dispute_artifact_readback_invalid"
	restoreArtifactStorage    = "restore the storage or use a verified physical standby"
	inspectArtifactDecoder    = "investigate the node decoder and its checks"
	artifactWriteFailureLimit = 2
	inspectArtifactRead       = "inspect the database read of the confirmed key"
	artifactDigestUnavailable = "unavailable"
)

// The publisher owns this material. Only a writer can use its payload.
// After an acknowledged INSERT it keeps the receipt for readback instead.
type rootSampleWrite struct {
	root      common.Hash
	payload   []byte
	receipt   repository.DisputeArtifactReceipt
	confirmed bool
	expiresAt uint64
	failures  uint8
	warnedAt  time.Time
}

type rootSampleResult struct {
	key                         repository.RootSampleKey
	write                       rootSampleWrite
	retire                      bool
	condition, action, sqlstate string
	relation                    string
	digest                      *[sha256.Size]byte
	expected                    *[sha256.Size]byte
	err                         error
}

type rootSampleRead struct {
	repo         repository.RootSampleRepository
	inputs       disputeInputReader
	replay       sampleEntryOpener
	application  *model.Application
	epoch        *model.Epoch
	bundleHeight uint64
	expiresAt    uint64
	pending      map[repository.RootSampleKey]rootSampleWrite
	used         map[repository.RootSampleKey]rootSampleWrite
	results      []rootSampleResult
}

func (r *rootSampleRead) load(
	ctx context.Context, input, bundle uint64, expected common.Hash,
) (*merkle.Tree, error) {
	key := repository.RootSampleKey{
		ApplicationID: r.application.ID, EpochIndex: r.epoch.Index, InputIndex: input, BundleIndex: bundle,
	}
	pending := r.pending[key]
	if pending.root != expected {
		pending = rootSampleWrite{}
	}
	payload, err := r.repo.GetRootSample(ctx, key)
	if err != nil {
		r.readFailure(key, pending, err)
		return nil, err
	}
	if payload != nil {
		tree, checkErr := decodeRootSample(payload, expected, r.bundleHeight)
		if checkErr != nil {
			observed := sha256.Sum256(payload)
			result := rootSampleResult{key: key, condition: artifactInvalid, digest: &observed, err: checkErr,
				action: "save the sample and run the guarded sample deletion in the runbook"}
			if pending.confirmed {
				// SQL computes the digest from the bytes it can read now.
				digest, digestErr := r.repo.RootSampleDigest(ctx, key)
				result = r.readbackResult(key, pending, digest, errors.Join(checkErr, digestErr))
			}
			r.results = append(r.results, result)
			return nil, checkErr
		}
		if pending.confirmed || pending.payload != nil {
			r.results = append(r.results, rootSampleResult{key: key, retire: true})
		}
		return tree, nil
	}
	if pending.confirmed {
		err := fmt.Errorf("confirmed root sample is absent")
		r.results = append(r.results, r.readbackResult(key, pending, nil, err))
		return nil, err
	}
	if pending.payload != nil {
		tree, err := decodeRootSample(pending.payload, expected, r.bundleHeight)
		if err != nil {
			return nil, err
		}
		pending.expiresAt = r.expiresAt
		r.used[key] = pending
		return tree, nil
	}
	data, err := r.inputs.GetInput(ctx, r.application.IApplicationAddress.Hex(), input)
	if err != nil {
		return nil, err
	}
	if data == nil || data.Index != input || data.EpochApplicationID != key.ApplicationID ||
		data.EpochIndex != key.EpochIndex || data.MachineHash == nil {
		return nil, fmt.Errorf("cannot verify the input for root sample %+v", key)
	}
	if data.Status == model.InputCompletionStatus_NotExecuted {
		if input == 0 {
			return nil, fmt.Errorf("not executed input has no preceding boundary")
		}
		prior, err := r.inputs.GetInput(ctx, r.application.IApplicationAddress.Hex(), input-1)
		if err != nil {
			return nil, err
		}
		if prior == nil || prior.Index != input-1 || prior.EpochApplicationID != key.ApplicationID || prior.MachineHash == nil {
			return nil, fmt.Errorf("cannot verify the preceding input for root sample %+v", key)
		}
		if err := checkDisputeFixedInput(r.application, data, *prior.MachineHash); err != nil {
			return nil, err
		}
	}
	// After the input stops, each later bundle repeats its final state. The
	// stored row is then FinalStateEntry of that state, and a tree of copies
	// of that state is the only tree with this root, so no machine or stored
	// sample is needed.
	if model.FinalStateEntry(*data.MachineHash, r.bundleHeight) == expected {
		return merkle.TreeLeaf(*data.MachineHash).Iterated(r.bundleHeight), nil
	}
	if data.Status == model.InputCompletionStatus_NotExecuted {
		return nil, fmt.Errorf("unexecuted input %d has a different root sample", input)
	}
	if r.replay == nil {
		return nil, errDisputeReplayRequired
	}
	tree, err := r.replay(ctx, input, bundle)
	if err != nil {
		return nil, err
	}
	payload, err = encodeRootSample(tree, r.bundleHeight)
	if err != nil {
		return nil, err
	}
	tree, err = decodeRootSample(payload, expected, r.bundleHeight)
	if err != nil {
		r.results = append(r.results, rootSampleResult{key: key, condition: "prt_dispute_artifact_check_failed",
			action: "restore a runtime that reproduces the verified anchor", err: err})
		return nil, err
	}
	r.used[key] = rootSampleWrite{root: expected, payload: payload, expiresAt: r.expiresAt}
	return tree, nil
}

func (r *rootSampleRead) readFailure(key repository.RootSampleKey, write rootSampleWrite, err error) {
	cause := disputeReadDiagnosis(err)
	if cause.condition == "" {
		return
	}
	result := rootSampleResult{
		key: key, condition: cause.condition, action: cause.action, sqlstate: cause.sqlstate, relation: cause.relation, err: err,
	}
	if write.confirmed {
		result.condition = artifactReadbackInvalid
		result.expected = &write.receipt.Digest
	}
	r.results = append(r.results, result)
}

func (r *rootSampleRead) readbackResult(
	key repository.RootSampleKey, write rootSampleWrite, observed *[sha256.Size]byte, err error,
) rootSampleResult {
	action := inspectArtifactRead
	cause := disputeReadDiagnosis(err)
	if cause.action != "" {
		action = cause.action
	}
	if observed != nil {
		if *observed == write.receipt.Digest {
			action = inspectArtifactDecoder
		} else {
			action = restoreArtifactStorage
		}
	}
	return rootSampleResult{key: key, condition: artifactReadbackInvalid,
		digest: observed, expected: &write.receipt.Digest, err: err, action: action, sqlstate: cause.sqlstate, relation: cause.relation}
}

type disputeStorageDiagnosis struct {
	condition, action, sqlstate, relation string
}

func disputeReadDiagnosis(err error) (cause disputeStorageDiagnosis) {
	var server *pgconn.PgError
	if !errors.As(err, &server) {
		return cause
	}
	cause.sqlstate = server.Code
	cause.condition, cause.action = disputeStorageReadCause(server.Code)
	var relation *repository.DisputeRelationReadError
	if errors.As(err, &relation) {
		cause.relation = relation.Name
		if relation.Owner != "" {
			cause.relation += " (TOAST for " + relation.Owner + ")"
		}
		if relation.Kind == "i" {
			cause.action = "rebuild the identified index with REINDEX"
		}
	}
	return cause
}

func disputeStorageReadCause(sqlstate string) (condition, action string) {
	switch sqlstate {
	case "XX001":
		return "prt_dispute_storage_integrity_failed", restoreArtifactStorage
	case "XX002":
		return "prt_dispute_storage_integrity_failed", "identify the index in the server log and rebuild it"
	case "XX000":
		return "prt_dispute_storage_internal_error", "read the database server log"
	case "58030", "58P01":
		return "prt_dispute_storage_unavailable", "investigate the database I/O or missing file in the server log"
	default:
		return "", ""
	}
}

func (s *delivery) prepareStoredRootMove(
	request disputeWorkRequest, path disputePath, tree *rootDisputeTree, match *model.Match,
	tournament *model.Tournament, local common.Hash, move disputeMove,
) ([]byte, error) {
	ready, delivered := s.disputeHandoff(request.key)
	if delivered && len(ready.data) != 0 {
		return ready.data, nil
	}
	active := s.disputeWorker.active
	replay := delivered && ready.readMiss
	if active != nil && active.request.key == request.key {
		replay = true
	}
	pending := make(map[repository.RootSampleKey]rootSampleWrite)
	for key, write := range s.rootSampleWrites {
		if !canIncludeBefore(path.head.Number, 1, write.expiresAt) {
			delete(s.rootSampleWrites, key)
		} else if key.ApplicationID == path.app.ID && key.EpochIndex == path.epoch.Index {
			pending[key] = write
		}
	}
	worker := s.storedDisputeWorker
	if replay {
		worker = s.disputeWorker
	}
	request.prepare = func(ctx context.Context) (disputePreparation, error) {
		readCtx := ctx
		if !replay {
			bounded, cancel := s.disputeReadContext(ctx)
			defer cancel()
			readCtx = bounded
		}
		samples := rootSampleRead{repo: s.rootSamples, inputs: s.repository, application: path.app,
			epoch: tree.epoch, bundleHeight: tree.layout.BundleHeight(), expiresAt: request.expiresAt,
			pending: pending, used: make(map[repository.RootSampleKey]rootSampleWrite)}
		if replay {
			samples.replay = tree.open
		}
		checked := &rootDisputeTree{layout: tree.layout, epoch: tree.epoch, rows: tree.rows, load: samples.load}
		// Only the assembly without a machine uses the read budget as its
		// total preparation budget.
		data, err := prepareDisputeBisection(readCtx, checked, tournament, match, local, move)
		if errors.Is(err, errDisputeReplayRequired) {
			return disputePreparation{readMiss: true}, nil
		}
		if err != nil {
			if len(samples.results) != 0 {
				return disputePreparation{rootSamples: samples.results}, nil
			}
			return disputePreparation{}, disputeReadError(readCtx, err)
		}
		if err := readCtx.Err(); err != nil {
			return disputePreparation{}, disputeReadError(readCtx, err)
		}
		if len(samples.used) == 0 {
			return disputePreparation{data: data, rootSamples: samples.results}, nil
		}
		// The completed bisection or seal checks the candidate against the
		// revealed parent and, for seal, its predecessor against the root.
		// Discard these bytes. The next assembly needs a SELECT of the rows.
		for key, write := range samples.used {
			entry := rootSampleResult{key: key, write: write}
			if !replay {
				entry = s.writeRootSample(ctx, key, write)
			}
			samples.results = append(samples.results, entry)
		}
		return disputePreparation{rootSamples: samples.results}, nil
	}
	request.complete = func(result disputePreparation) {
		s.receiveRootSamples(path.app, request.expiresAt, result.rootSamples)
	}
	return nil, worker.offer(request)
}

func (s *delivery) writeRootSample(ctx context.Context, key repository.RootSampleKey, write rootSampleWrite) rootSampleResult {
	receipt, err := s.rootSamples.StoreRootSample(ctx, key, write.payload)
	result := rootSampleResult{key: key, write: write}
	switch {
	case errors.Is(err, repository.ErrDisputeArtifactEpochTerminal), errors.Is(err, repository.ErrDisputeArtifactOccupied):
		result.retire = true
	case err == nil:
		result.write.receipt = receipt
		result.write.confirmed = receipt.Inserted
		result.write.failures = 0
		if receipt.Inserted {
			result.write.payload = nil
		}
	case receipt.Inserted:
		result.write.receipt = receipt
		// The transport reached RETURNING. Only a SELECT after transaction
		// resolution can decide whether the COMMIT took effect.
	default:
		var server *pgconn.PgError
		if errors.As(err, &server) && server.Code == "55P03" || ctx.Err() != nil {
			break
		}
		result.write.failures = min(write.failures+1, artifactWriteFailureLimit)
		if result.write.failures == artifactWriteFailureLimit && warningDue(write.warnedAt) {
			result.condition, result.action, result.err = "prt_dispute_artifact_store_failed", "check the database write", err
			result.write.warnedAt = time.Now()
		}
	}
	return result
}

func (s *delivery) receiveRootSamples(app *model.Application, deadline uint64, results []rootSampleResult) {
	for _, result := range results {
		if result.retire {
			delete(s.rootSampleWrites, result.key)
			continue
		}
		if result.write.confirmed || result.write.payload != nil {
			if s.rootSampleWrites == nil {
				s.rootSampleWrites = make(map[repository.RootSampleKey]rootSampleWrite)
			}
			s.rootSampleWrites[result.key] = result.write
		}
		if result.condition == "" {
			continue
		}
		var observed, expected any = artifactDigestUnavailable, nil
		if result.digest != nil {
			observed = fmt.Sprintf("%x", *result.digest)
		}
		if result.expected != nil {
			expected = fmt.Sprintf("%x", *result.expected)
		}
		key := result.key
		s.reportDisputeArtifact(result.condition, key, result.action, deadline, result.err,
			"application", app.IApplicationAddress, "application_id", key.ApplicationID, "epoch", key.EpochIndex,
			"input_index", key.InputIndex, "bundle_index", key.BundleIndex, "observed_sha256", observed, "expected_sha256", expected,
			"sqlstate", result.sqlstate, "relation", result.relation)
	}
}

type disputeArtifactWarning struct {
	condition string
	key       any
}

func (s *delivery) reportDisputeArtifact(condition string, key any, action string, deadline uint64, cause error, attrs ...any) {
	if s.disputeArtifactWarnings == nil {
		s.disputeArtifactWarnings = make(map[disputeArtifactWarning]time.Time)
	}
	scope := disputeArtifactWarning{condition, key}
	now := time.Now()
	if !warningDue(s.disputeArtifactWarnings[scope]) {
		return
	}
	for k, last := range s.disputeArtifactWarnings {
		if now.Sub(last) >= 2*publicationWarningInterval {
			delete(s.disputeArtifactWarnings, k)
		}
	}
	s.disputeArtifactWarnings[scope] = now
	s.Logger.Error("PRT dispute artifact needs attention", append(attrs, "condition", condition, "deadline_block", deadline,
		"operator_action", action, "error", cause)...)
}

func checkDisputeFixedInput(app *model.Application, input *model.Input, root common.Hash) error {
	stop := app.MachineStop
	if stop == nil || !stop.Kind.IsExecutionTerminal() || stop.InputIndex == nil || *stop.InputIndex >= input.Index ||
		stop.EpochIndex > input.EpochIndex || *input.MachineHash != root {
		return fmt.Errorf("not executed input %d does not preserve a verified stop boundary", input.Index)
	}
	return nil
}
