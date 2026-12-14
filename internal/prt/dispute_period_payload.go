// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"encoding/binary"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
)

const (
	periodPayloadHeader  = 16
	periodPayloadVersion = 1
	periodRaw            = 0
	periodRuns           = 1
	periodRunBytes       = 4 + common.HashLength
	periodSamples        = 1 << disputePeriodHeight
)

// The header stores version, encoding, height and item count as uint32s.
// A run contains its length and hash. All integers are big-endian.
func encodeDisputePeriod(runs disputeHashRuns) ([]byte, error) {
	var end uint64
	for _, run := range runs {
		if run.end <= end || run.end > periodSamples {
			return nil, fmt.Errorf("invalid dispute period run ending at %d", run.end)
		}
		end = run.end
	}
	if end != periodSamples {
		return nil, fmt.Errorf("dispute period covers %d positions, want %d", end, periodSamples)
	}
	raw := len(runs)*periodRunBytes >= periodSamples*common.HashLength
	count, encoding, width := len(runs), uint32(periodRuns), periodRunBytes
	if raw {
		count, encoding, width = periodSamples, periodRaw, common.HashLength
	}
	payload := make([]byte, periodPayloadHeader, periodPayloadHeader+count*width)
	binary.BigEndian.PutUint32(payload[:4], periodPayloadVersion)
	binary.BigEndian.PutUint32(payload[4:8], encoding)
	binary.BigEndian.PutUint32(payload[8:12], uint32(disputePeriodHeight))
	binary.BigEndian.PutUint32(payload[12:16], uint32(count))
	var start uint64
	for _, run := range runs {
		if raw {
			for range run.end - start {
				payload = append(payload, run.hash[:]...)
			}
		} else {
			payload = binary.BigEndian.AppendUint32(payload, uint32(run.end-start)) //nolint:gosec // Bounded by periodSamples.
			payload = append(payload, run.hash[:]...)
		}
		start = run.end
	}
	return payload, nil
}

func decodeDisputePeriod(ctx context.Context, payload []byte, expected common.Hash) (disputeHashRuns, error) {
	if len(payload) < periodPayloadHeader ||
		binary.BigEndian.Uint32(payload[:4]) != periodPayloadVersion ||
		uint64(binary.BigEndian.Uint32(payload[8:12])) != disputePeriodHeight {
		return nil, fmt.Errorf("invalid opened dispute period header")
	}
	encoding := binary.BigEndian.Uint32(payload[4:8])
	count := int(binary.BigEndian.Uint32(payload[12:16]))
	data := payload[periodPayloadHeader:]
	width := common.HashLength
	switch encoding {
	case periodRaw:
		if count != periodSamples {
			return nil, fmt.Errorf("raw dispute period has %d hashes, want %d", count, periodSamples)
		}
	case periodRuns:
		width = periodRunBytes
	default:
		return nil, fmt.Errorf("invalid dispute period encoding %d", encoding)
	}
	if count < 1 || count > periodSamples || len(data) != count*width {
		return nil, fmt.Errorf("invalid opened dispute period length")
	}
	var runs disputeHashRuns
	var end uint64
	const cancelCheckStride = 4096
	for i := 0; i < len(data); i += width {
		if i%(cancelCheckStride*width) == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		hash, length := data[i:i+width], uint64(1)
		if encoding == periodRuns {
			length = uint64(binary.BigEndian.Uint32(hash[:4]))
			hash = hash[4:]
		}
		if length == 0 || length > periodSamples-end {
			return nil, fmt.Errorf("invalid opened dispute period run at %d", end)
		}
		end += length
		runs = runs.appendRoot(common.Hash(hash), end)
	}
	if end != periodSamples {
		return nil, fmt.Errorf("opened dispute period covers %d positions, want %d", end, periodSamples)
	}
	actual, err := runs.rangeRoot(ctx, 0, end, 0)
	if err != nil {
		return nil, err
	}
	if actual != expected {
		return nil, fmt.Errorf("opened dispute period folds to %s, want %s", actual, expected)
	}
	return runs, nil
}

func (runs disputeHashRuns) appendRoot(hash common.Hash, end uint64) disputeHashRuns {
	if last := len(runs) - 1; last >= 0 && runs[last].hash == hash {
		runs[last].end = end
		return runs
	}
	return append(runs, disputeHashRun{hash: hash, end: end})
}
