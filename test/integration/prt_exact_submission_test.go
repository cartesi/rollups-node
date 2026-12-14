// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/jsonrpc/api"
	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/merkle/merkletest"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

func TestPrtExactSubmission(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("external joins require a test-managed node with claim submission disabled")
	}
	for _, test := range []struct {
		name      string
		joinLocal bool
		joinOther bool
		joinRival bool
	}{
		{name: "only_local_root", joinLocal: true},
		{name: "same_final_state_competitor_wins", joinLocal: true, joinOther: true},
		{name: "only_other_root", joinOther: true},
		{name: "same_final_state_winner_with_different_state_rival", joinOther: true, joinRival: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			runExactSubmission(t, test.joinLocal, test.joinOther, test.joinRival)
		})
	}
}

func runExactSubmission(t *testing.T, joinLocal, joinOther, joinRival bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), passiveObserverTimeout)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	startReaderNode(ctx, t)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		require.NoError(t, anvilRPC(cleanup, "evm_setAutomine", true))
		require.NoError(t, anvilRPC(cleanup, "evm_setIntervalMining", 1))
	})
	setAnvilIntervalMining(ctx, t, 0)
	setAnvilAutomine(ctx, t, true)
	var logs LogChecker
	logs.StartLogCapture()
	logs.SetExpectedLogs(t, prtBlockOutOfRangeAllowlist)
	t.Cleanup(func() { logs.CheckLogs(t) })

	f := newPassiveDisputeFixture(ctx, t, client, true)
	_, _, err := sendInput(ctx, f.appName, "Dave exact submission")
	f.r.NoError(err)
	initial := f.layers[0]
	f.joinCommitment(initial.contract, 0, *f.epoch.MachineHash, f.epoch.CommitmentProof)
	f.mineTo(initial.descriptor.StartInstant + initial.descriptor.Allowance)
	f.stageAndAccept()

	f.epoch, err = waitForEpochStatus(ctx, t, f.appName, 1, model.EpochStatus_ClaimComputed)
	f.r.NoError(err)
	f.r.Greater(f.epoch.InputIndexUpperBound, f.epoch.InputIndexLowerBound)
	f.r.NotNil(f.epoch.Commitment)
	f.r.NotNil(f.epoch.TournamentAddress)
	if joinLocal && joinOther {
		logs.SetExpectedLogs(t, prtBlockOutOfRangeAllowlist, ExpectedLog{
			Pattern: regexp.MustCompile("(?i)condition=prt_commitment_lost application=" + regexp.QuoteMeta(f.appName) +
				".*root_tournament=" + regexp.QuoteMeta(f.epoch.TournamentAddress.Hex()) + ".*equal_final_state_still_competes=true"),
			Level: LevelError, Required: true, Reason: "the exact local commitment loses to a rival with the same final state",
		})
	}
	root, err := itournament.NewITournament(*f.epoch.TournamentAddress, client)
	f.r.NoError(err)
	opts := &bind.CallOpts{Context: ctx}
	descriptor, err := root.TournamentDescriptor(opts)
	f.r.NoError(err)
	winner := *f.epoch.Commitment
	if joinRival {
		// The restarted observer must see both joins and the root winner
		// together, with no prior observation of the live dispute.
		stopSharedNode(t)
	}
	var otherLeft, otherRight, next common.Hash
	if joinOther {
		proof := append([]common.Hash(nil), f.epoch.CommitmentProof...)
		f.r.NotEmpty(proof)
		next = crypto.Keccak256Hash([]byte("different left subtree"), f.epoch.MachineHash[:])
		otherLeft = crypto.Keccak256Hash(next[:], next[:])
		proof[len(proof)-1] = otherLeft
		_, otherRight = f.joinCommitment(root, 0, *f.epoch.MachineHash, proof)
		winner = crypto.Keccak256Hash(otherLeft[:], otherRight[:])
		f.r.NotEqual(*f.epoch.Commitment, winner)
	}
	var localReceipt *types.Receipt
	loser := *f.epoch.Commitment
	if joinLocal {
		side := 0
		if joinOther {
			side = 1
		}
		localReceipt, _ = f.joinCommitment(root, side, *f.epoch.MachineHash, f.epoch.CommitmentProof)
	}
	if joinRival {
		initial := common.Hash(descriptor.InitialHash)
		final := crypto.Keccak256Hash(initial[:], []byte("rival with a different final state"))
		f.r.NotEqual(*f.epoch.MachineHash, final)
		tree, err := newSparseDisputeCommitment(descriptor.Height, initial, final)
		f.r.NoError(err)
		_, siblings, err := tree.proof(tree.leafCount() - 1)
		f.r.NoError(err)
		proof := make([]common.Hash, len(siblings))
		for i, sibling := range siblings {
			proof[i] = sibling
		}
		f.joinCommitment(root, 1, final, proof)
		loser = tree.root()
	}
	if joinOther && (joinLocal || joinRival) {
		// The first joiner reveals its different left subtree, then the
		// second commitment runs out of time on the next turn.
		match := itournament.MatchId{CommitmentOne: winner, CommitmentTwo: loser}
		tx, err := root.AdvanceMatch(f.actors[0], match, otherLeft, otherRight, next, next)
		f.record(tx, err)
		standing, err := root.CommitmentStanding(opts, loser)
		f.r.NoError(err)
		f.r.True(standing.ClockRunning)
		f.mineTo(standing.ClockDeadline)
		timeout, err := root.ClassifyMatchTimeout(opts, match)
		f.r.NoError(err)
		f.r.Equal(uint8(1), timeout.Outcome, "only the first actor must win")
		tx, err = root.WinMatchByTimeout(f.actors[0], match, otherLeft, otherRight)
		f.record(tx, err)
	}
	f.mineTo(descriptor.StartInstant + descriptor.Allowance)
	result, err := root.TournamentStanding(opts)
	f.r.NoError(err)
	f.r.False(result.AcceptsJoins)
	f.r.True(result.HasCandidate)
	f.r.Equal(winner, common.Hash(result.Candidate))
	f.r.Equal(*f.epoch.MachineHash, common.Hash(result.FinalState))

	if joinRival {
		standing, err := root.CommitmentStanding(opts, *f.epoch.Commitment)
		f.r.NoError(err)
		f.r.False(standing.Joined, "the node's exact commitment did not join")
		f.assertRivalNoticeAfterRestart(loser)
		return
	}
	accepted := f.stageAndAccept()
	if localReceipt != nil {
		f.assertSubmission(localReceipt)
	} else {
		f.assertExactJoinAbsent()
		accepted, err = readEpoch(ctx, f.appName, f.epoch.Index)
		f.r.NoError(err)
		f.r.Nil(accepted.SubmittedAtBlock)
		f.r.Nil(accepted.SubmittedTransactionHash)
	}
	f.r.True(accepted.OutputsExecutable())
	output, err := readOutput(ctx, f.appName, 0)
	f.r.NoError(err)
	f.r.Equal(f.epoch.Index, output.EpochIndex)
	f.r.NotNil(output.Hash)
	f.r.NotEmpty(output.OutputHashesSiblings)
	provedRoot := merkletest.ComputeRootHashFromProof(output.Index, *output.Hash, output.OutputHashesSiblings)
	f.r.Equal(*accepted.ChainOutputsRoot, provedRoot, "the output proof must match the accepted root")
}

func (f *passiveDisputeFixture) assertRivalNoticeAfterRestart(rival common.Hash) {
	f.t.Helper()
	start := time.Now()
	startSharedNodeWithEnv(f.t, "CARTESI_FEATURE_CLAIM_SUBMISSION_ENABLED=false", "CARTESI_BLOCKCHAIN_DEFAULT_BLOCK=latest")
	identity := fmt.Sprintf(" application=%s address=%s epoch_index=%d root_tournament=%s commitment=%s",
		f.appName, f.appAddress.Hex(), f.epoch.Index, f.epoch.TournamentAddress.Hex(), rival.Hex())
	info := ExpectedLog{Level: LevelInfo,
		Pattern: regexp.MustCompile("(?i)" + regexp.QuoteMeta("condition=prt_different_final_state_joined"+identity))}
	f.r.NoError(pollUntil(f.ctx, passiveObserverPoll, func() (bool, error) {
		_, matches, err := readNodeLogMatches(start, time.Now(), []ExpectedLog{info})
		return err == nil && matches[0] == 1, err
	}), "the restarted reader must report the losing rival even after the root closes")
	f.assertExactJoinAbsent()
	// Wait for the observer pass that emitted the INFO to finish before
	// checking that the same pass did not emit the WARN.
	stopSharedNode(f.t)
	warn := ExpectedLog{Level: LevelWarn,
		Pattern: regexp.MustCompile("(?i)" + regexp.QuoteMeta("condition=prt_rival_without_node_join"+identity))}
	_, matches, err := readNodeLogMatches(start, time.Now(), []ExpectedLog{warn})
	f.r.NoError(err)
	f.r.Equal([]int{0}, matches, "a winner with the local final state must suppress the rival WARN")
}

func (f *passiveDisputeFixture) joinCommitment(
	root *itournament.ITournament, actor int, machine common.Hash, proof []common.Hash,
) (*types.Receipt, common.Hash) {
	f.t.Helper()
	position := (uint64(1) << model.Log2EpochComputationHashLeafCount) - 1
	left, right, err := merkle.RootChildrenFromProof(machine, proof, position)
	f.r.NoError(err)
	bond, err := root.BondValue(&bind.CallOpts{Context: f.ctx})
	f.r.NoError(err)
	opts := *f.actors[actor]
	opts.Value = bond
	siblings := make([][32]byte, len(proof))
	for i, hash := range proof {
		siblings[i] = hash
	}
	tx, err := root.JoinTournament(&opts, machine, siblings, left, right)
	receipt := f.record(tx, err)
	for _, log := range receipt.Logs {
		if log.Address != *f.epoch.TournamentAddress {
			continue
		}
		if joined, err := root.ParseCommitmentJoined(*log); err == nil {
			f.r.Equal(crypto.Keccak256Hash(left[:], right[:]), common.Hash(joined.Commitment))
			f.r.Equal(machine, common.Hash(joined.FinalStateHash))
			return receipt, right
		}
	}
	f.r.FailNow("successful join must emit CommitmentJoined")
	return nil, common.Hash{}
}

func (f *passiveDisputeFixture) assertSubmission(receipt *types.Receipt) {
	f.t.Helper()
	epoch, err := waitForEpoch(f.ctx, f.t, f.appName, f.epoch.Index, func(epoch *model.Epoch) bool {
		return epoch.SubmittedAtBlock != nil && epoch.SubmittedTransactionHash != nil
	})
	f.r.NoError(err)
	f.r.Equal(receipt.BlockNumber.Uint64(), *epoch.SubmittedAtBlock)
	f.r.Equal(receipt.TxHash, *epoch.SubmittedTransactionHash)
}

func (f *passiveDisputeFixture) assertExactJoinAbsent() {
	f.t.Helper()
	address := f.epoch.TournamentAddress.Hex()
	f.r.NoError(pollUntil(f.ctx, passiveObserverPoll, func() (bool, error) {
		var result api.SingleResponse[*model.Tournament]
		err := f.rpc.Call(f.ctx, "cartesi_getTournament", api.GetTournamentParams{Application: f.appName, Address: address}, &result)
		if err != nil {
			return false, err
		}
		return result.Data != nil && !result.Data.Snapshot.AcceptsJoins, nil
	}), "the observer must cover the closed join window before checking absence")
	var result api.SingleResponse[*model.Commitment]
	err := f.rpc.Call(f.ctx, "cartesi_getCommitment", api.GetCommitmentParams{
		Application: f.appName, EpochIndex: fmt.Sprintf("0x%x", f.epoch.Index),
		TournamentAddress: address, Commitment: f.epoch.Commitment.Hex(),
	}, &result)
	f.r.ErrorContains(err, "Commitment not found")
}
