// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package model

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
)

const (
	AdvancerMachineIdentityKey   = "advancer-machine-identity"
	AdvancerEmulatorVersionKey   = "advancer-emulator-version"
	emulatorVersionComponentBase = 1000
)

type EmulatorVersion uint64

func (v EmulatorVersion) MajorMinor() uint64 {
	return uint64(v) / emulatorVersionComponentBase
}

func (v EmulatorVersion) String() string {
	return fmt.Sprintf("%d.%d.%d", v/(emulatorVersionComponentBase*emulatorVersionComponentBase),
		(v/emulatorVersionComponentBase)%emulatorVersionComponentBase, v%emulatorVersionComponentBase)
}

type AdvancerMachineIdentity struct {
	MarchID      uint64          `json:"marchid"`
	PristineHash common.Hash     `json:"uarch_pristine_state_hash"`
	Version      EmulatorVersion `json:"emulator_version"`
}

func (i AdvancerMachineIdentity) Validate() error {
	if i.MarchID == 0 || i.PristineHash == (common.Hash{}) || i.Version == 0 {
		return fmt.Errorf("incomplete Advancer machine identity")
	}
	return nil
}
