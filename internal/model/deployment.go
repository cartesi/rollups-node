// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package model

import "github.com/ethereum/go-ethereum/common/hexutil"

type VerificationResult string

const (
	VerificationVerified VerificationResult = "VERIFIED"
	VerificationMismatch VerificationResult = "MISMATCH"
)

// ApplicationVerification is a committed observation for one kind. The
// dispute deployment record is the last check. The EVM Reader stores a
// registration record only for a mismatch, and it deletes the record when it
// reads the registered links again.
type ApplicationVerification struct {
	Result VerificationResult `json:"result"`
	Cause  *string            `json:"cause"`
	Block  hexutil.Uint64     `json:"block"`
}

type ApplicationVerifications struct {
	Registration      *ApplicationVerification `json:"registration"`
	DisputeDeployment *ApplicationVerification `json:"dispute_deployment"`
}

// DeploymentRefusal describes why a useful PRT publication must wait.
type DeploymentRefusal struct {
	Conclusive bool
	Cause      string
}

func (r *DeploymentRefusal) Error() string { return r.Cause }
