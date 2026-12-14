// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
)

type disputeSampleBackend interface {
	disputeCycleBackend
	CollectMCycleBundle(offset, log2Period uint64, log2Count int32) ([]byte, error)
}

// ReadDisputeSamples consumes a private machine at the start of an input.
// It uses the emulator's periodic sampling and rejected-input padding rules.
func ReadDisputeSamples(
	ctx context.Context, runtime Machine, input []byte, before Hash, offset, log2Period uint64, log2Count int32,
) ([]Hash, error) {
	m, ok := runtime.(*machineImpl)
	if !ok {
		return nil, fmt.Errorf("machine does not support dispute samples")
	}
	backend, ok := m.backend.(*LibCartesiBackend)
	if !ok {
		return nil, fmt.Errorf("machine backend does not support dispute samples")
	}
	source, ok := backend.inner.(disputeSampleBackend)
	if !ok {
		return nil, fmt.Errorf("machine server does not support dispute samples")
	}
	if log2Count < 0 || uint64(log2Count) > model.MaxPRTBundleHeight || log2Period >= 64 || uint64(log2Count)+log2Period >= 64 {
		return nil, fmt.Errorf("invalid dispute sample dimensions: period %d, count %d", log2Period, log2Count)
	}
	if err := sendDisputeInput(ctx, m, source, input, before); err != nil {
		return nil, fmt.Errorf("deliver dispute sample input: %w", err)
	}
	// The SDK advances to the bundle and collects samples in one call.
	// It ignores console I/O errors during arrival and pads a rejection
	// with the revert root recorded by input delivery.
	raw, err := disputeWork(ctx, m, source, func() ([]byte, error) {
		return source.CollectMCycleBundle(offset, log2Period, log2Count)
	})
	if err != nil {
		return nil, fmt.Errorf("collect dispute sample bundle %d: %w", offset, err)
	}
	var encoded []string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return nil, fmt.Errorf("decode dispute sample bundle: %w", err)
	}
	if uint64(len(encoded)) != 1<<log2Count {
		return nil, fmt.Errorf("unexpected dispute bundle size %d for height %d", len(encoded), log2Count)
	}
	hashes := make([]Hash, len(encoded))
	for i, value := range encoded {
		if err := decodeB64To32(&hashes[i], value); err != nil {
			return nil, fmt.Errorf("invalid dispute sample %d: %w", i, err)
		}
	}
	return hashes, nil
}
