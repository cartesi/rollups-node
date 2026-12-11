// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"

	"github.com/cartesi/rollups-node/pkg/emulator"
)

// DisputeTransition supplies the checked leaf endpoints and whether the
// transition opens an input window or closes a microarchitecture period.
type DisputeTransition struct {
	Before, After Hash
	Opening       bool
	Closing       bool
	Input         []byte
}

type disputeWitnessBackend interface {
	disputeRPCClient
	GetRootHash() (emulator.Hash, error)
	LogDisputeInput(reason uint16, input []byte, before emulator.Hash) ([]byte, emulator.Hash, error)
	LogDisputeUarch(before emulator.Hash, reset bool) ([]byte, emulator.Hash, error)
}

// BuildDisputeWitness consumes a private machine positioned at Before. A nil
// input at an opening means epoch padding. An input can be present without
// changing the state, as for a terminal machine.
func BuildDisputeWitness(ctx context.Context, runtime Machine, transition DisputeTransition) ([]byte, error) {
	if transition.Opening && transition.Closing || !transition.Opening && transition.Input != nil {
		return nil, fmt.Errorf("invalid dispute transition boundaries")
	}
	m, ok := runtime.(*machineImpl)
	if !ok {
		return nil, fmt.Errorf("machine does not support dispute witnesses")
	}
	backend, ok := m.backend.(*LibCartesiBackend)
	if !ok {
		return nil, fmt.Errorf("machine backend does not support dispute witnesses")
	}
	witness, ok := backend.inner.(disputeWitnessBackend)
	if !ok {
		return nil, fmt.Errorf("machine server does not support dispute witnesses")
	}
	return buildDisputeWitness(ctx, m, witness, transition)
}

// buildDisputeWitness logs and checks each step with no time limit. Its first
// root read pays the hash debt of the positioning before it, if any.
func buildDisputeWitness(
	ctx context.Context, m *machineImpl, backend disputeWitnessBackend, transition DisputeTransition,
) ([]byte, error) {
	root, err := disputeRoot(ctx, m, backend, backend.GetRootHash)
	if err != nil {
		return nil, fmt.Errorf("read root before dispute witness: %w", err)
	}
	if root != transition.Before {
		return nil, fmt.Errorf("witness starts at %x, expected %x", root, transition.Before)
	}
	var proof []byte
	if transition.Opening {
		proof = binary.BigEndian.AppendUint64(nil, uint64(len(transition.Input)))
		proof = append(proof, transition.Input...)
		if transition.Input != nil {
			var log []byte
			_, err := disputeWork(ctx, m, backend, func() (struct{}, error) {
				var err error
				log, root, err = backend.LogDisputeInput(uint16(AdvanceStateRequest), transition.Input, root)
				return struct{}{}, err
			})
			if err != nil {
				return nil, fmt.Errorf("verify input opening witness: %w", err)
			}
			proof, err = appendDisputeAccesses(proof, log)
			if err != nil {
				return nil, err
			}
		}
	}
	for _, reset := range []bool{false, true} {
		if reset && !transition.Closing {
			break
		}
		var log []byte
		_, err := disputeWork(ctx, m, backend, func() (struct{}, error) {
			var err error
			log, root, err = backend.LogDisputeUarch(root, reset)
			return struct{}{}, err
		})
		if err != nil {
			return nil, fmt.Errorf("verify microarchitecture witness (reset=%t): %w", reset, err)
		}
		proof, err = appendDisputeAccesses(proof, log)
		if err != nil {
			return nil, err
		}
	}
	if root != transition.After {
		return nil, fmt.Errorf("verified transition ends at %x, expected %x", root, transition.After)
	}
	return proof, nil
}

func appendDisputeAccesses(proof, raw []byte) ([]byte, error) {
	var log struct {
		Accesses []struct {
			Type     string   `json:"type"`
			Log2Size uint64   `json:"log2_size"`
			Read     []byte   `json:"read"`
			ReadHash []byte   `json:"read_hash"`
			Siblings [][]byte `json:"sibling_hashes"`
		} `json:"accesses"`
	}
	if err := json.Unmarshal(raw, &log); err != nil {
		return nil, fmt.Errorf("decode dispute access log: %w", err)
	}
	if log.Accesses == nil {
		return nil, fmt.Errorf("missing accesses in dispute log")
	}
	const log2WordSize = 3
	for _, access := range log.Accesses {
		if access.Log2Size < log2WordSize || access.Type != "read" && access.Type != "write" ||
			len(access.ReadHash) != emulator.HashSize || access.Siblings == nil {
			return nil, fmt.Errorf("invalid dispute access %s of size 2^%d", access.Type, access.Log2Size)
		}
		switch {
		case access.Log2Size == log2WordSize:
			// The VM word access includes the containing Merkle leaf.
			if len(access.Read) != emulator.HashSize {
				return nil, fmt.Errorf("dispute word access carries %d bytes", len(access.Read))
			}
			proof = append(proof, access.Read...)
		case access.Type == "read":
			if len(access.Read) != emulator.HashSize {
				return nil, fmt.Errorf("missing bytes32 value in dispute access")
			}
			proof = append(proof, access.Read...)
			proof = append(proof, access.ReadHash...)
		default:
			proof = append(proof, access.ReadHash...)
		}
		for _, sibling := range access.Siblings {
			if len(sibling) != emulator.HashSize {
				return nil, fmt.Errorf("invalid dispute sibling hash length %d", len(sibling))
			}
			proof = append(proof, sibling...)
		}
	}
	return proof, nil
}
