// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
)

var ErrInvalidAdvancerMachineIdentity = errors.New("invalid Advancer machine identity")

func LoadAdvancerMachineIdentity(ctx context.Context, repo NodeConfigReader) (model.AdvancerMachineIdentity, json.RawMessage, error) {
	raw, _, _, err := repo.LoadNodeConfigRaw(ctx, model.AdvancerMachineIdentityKey)
	if err != nil {
		return model.AdvancerMachineIdentity{}, nil, err
	}
	identity, err := DecodeAdvancerMachineIdentity(raw)
	return identity, raw, err
}

func DecodeAdvancerMachineIdentity(raw json.RawMessage) (model.AdvancerMachineIdentity, error) {
	var identity model.AdvancerMachineIdentity
	if len(raw) == 0 {
		return identity, ErrNotFound
	}
	if err := json.Unmarshal(raw, &identity); err != nil {
		return model.AdvancerMachineIdentity{}, fmt.Errorf("%w: %w", ErrInvalidAdvancerMachineIdentity, err)
	}
	if err := identity.Validate(); err != nil {
		return model.AdvancerMachineIdentity{}, fmt.Errorf("%w: %w", ErrInvalidAdvancerMachineIdentity, err)
	}
	return identity, nil
}

func LoadAdvancerEmulatorVersion(ctx context.Context, repo NodeConfigReader) (model.EmulatorVersion, error) {
	cfg, err := LoadNodeConfig[model.EmulatorVersion](ctx, repo, model.AdvancerEmulatorVersionKey)
	if err != nil {
		return 0, err
	}
	if cfg.Value == 0 {
		return 0, fmt.Errorf("missing Advancer emulator version in node configuration")
	}
	return cfg.Value, nil
}
