// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

type SnapshotRootMismatch struct {
	Expected Hash
	Observed Hash
}

func (e *SnapshotRootMismatch) Error() string {
	return fmt.Sprintf("snapshot machine root mismatch: expected %x, got %x", e.Expected, e.Observed)
}

type snapshotBackend interface {
	rebuildSnapshot(context.Context, string, string) (Hash, error)
}

func loadVerifiedSnapshot(ctx context.Context, backend Backend, config *MachineConfig, runtime string) error {
	loader, ok := backend.(snapshotBackend)
	if !ok {
		return fmt.Errorf("machine backend does not verify stored snapshot bytes")
	}
	loadCtx, cancel := context.WithTimeout(ctx, config.ExecutionParameters.LoadDeadline)
	defer cancel()
	observed, err := loader.rebuildSnapshot(loadCtx, config.Path, runtime)
	if err != nil {
		return err
	}
	if observed != *config.ExpectedSnapshotRoot {
		return &SnapshotRootMismatch{Expected: *config.ExpectedSnapshotRoot, Observed: observed}
	}
	return loadCtx.Err()
}

// rebuildSnapshot reads the snapshot privately and calculates its root from
// the stored bytes. Clearing the hash tree on load leaves the reconstruction
// for the first hash request, which must use the remaining load budget.
func (e *LibCartesiBackend) rebuildSnapshot(ctx context.Context, path, runtime string) (Hash, error) {
	options := make(map[string]json.RawMessage)
	if runtime != "" {
		if err := json.Unmarshal([]byte(runtime), &options); err != nil {
			return Hash{}, fmt.Errorf("decode snapshot runtime configuration: %w", err)
		}
	}
	if options == nil {
		return Hash{}, fmt.Errorf("snapshot runtime configuration must be an object")
	}
	options["clear_hash_tree"] = json.RawMessage("true")
	config, err := json.Marshal(options)
	if err != nil {
		return Hash{}, fmt.Errorf("encode snapshot runtime configuration: %w", err)
	}

	deadline, _ := ctx.Deadline()
	remaining := func() (time.Duration, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		budget := time.Until(deadline)
		if budget <= 0 {
			return 0, context.DeadlineExceeded
		}
		// libcartesi accepts millisecond timeouts. Zero would remove the limit.
		return max(time.Millisecond, budget), nil
	}

	budget, err := remaining()
	if err != nil {
		return Hash{}, err
	}
	if err := e.Load(path, string(config), budget); err != nil {
		return Hash{}, fmt.Errorf("load private snapshot archive: %w", err)
	}
	budget, err = remaining()
	if err != nil {
		return Hash{}, err
	}
	root, err := e.GetRootHash(budget)
	if err != nil {
		return Hash{}, fmt.Errorf("recalculate snapshot root: %w", err)
	}
	return root, ctx.Err()
}
