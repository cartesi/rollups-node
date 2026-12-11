// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
)

// applicationValidatorSlot is the storage slot of _outputsMerkleRootValidator
// in Application of Rollups Contracts 3.0.0-beta.1. The address is in the low
// 20 bytes. Bytes 20 and 21 of the same slot are _isForeclosed and
// _wasAccountsDriveMerkleRootProved, so a write of the address keeps the
// upper bytes of the slot.
const applicationValidatorSlot = 4

const (
	// consensusMismatchAlert is the EVM Reader ERROR for an application that
	// points to a consensus other than the registered one.
	consensusMismatchAlert = "PRT registration mismatch. Keep the application registered and enabled until each " +
		"obligation in the obligations field closes and each bond is recovered"
	// consensusFieldWait is the PRT line of a stage or an accept that waits
	// while the application points to another consensus.
	consensusFieldWait = "PRT action waits until the application outputs validator is the registered Dave consensus"
	// consensusCheckResumed is the reader line that ends the mismatch record.
	consensusCheckResumed = "Dave input source check resumed"
	// consensusFieldHold is five PRT passes of the test-managed node, which
	// runs with CARTESI_PRT_POLLING_INTERVAL=1. A stage or an accept that is
	// eligible and does not wait goes out in this time.
	consensusFieldHold = 5 * time.Second
	// consensusMismatchTimeout covers the fixture, the dispute and the two
	// periods with a different validator.
	consensusMismatchTimeout = 20 * time.Minute
)

// TestPrtDefenseAfterConsensusAddressMismatch changes the outputs Merkle root
// validator of an application in the Anvil state, as a delegate call voucher
// can, while the node defends a stored epoch. The node joined the root of
// epoch 1, and a rival joined it with a different final state. Then:
//   - the EVM Reader records a registration MISMATCH with cause
//     consensus_address, logs its ERROR with the obligation of epoch 1, and
//     stops reading the inputs of the application;
//   - the defense continues: the node answers a rival move, wins by timeout,
//     stores the root result and recovers its bond;
//   - the stage waits while the field differs and goes out when the field
//     comes back; the reader then deletes the record and reads the input that
//     it did not read;
//   - the accept waits during a second change of the field and goes out when
//     the field comes back, and the chain and the node agree on epoch 1.
func TestPrtDefenseAfterConsensusAddressMismatch(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("the dispute needs a test-managed node that plays the game")
	}
	ctx, cancel := context.WithTimeout(t.Context(), consensusMismatchTimeout)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	var logs LogChecker
	logs.StartLogCapture()
	logs.SetExpectedLogs(t, prtBlockOutOfRangeAllowlist)
	t.Cleanup(func() { logs.CheckLogs(t) })

	// 1. Epoch 0 is accepted, epoch 1 is stored with one input, and the node
	// joins the root of epoch 1. A rival joins with a different final state.
	d := newActiveDispute(ctx, t, client, envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp"))
	app, err := readRuntimeValidationApplication(ctx, d.rpc, d.appName)
	d.r.NoError(err)
	registered := app.ConsensusAddress
	validator, err := iapplication.NewIApplication(d.appAddress, client)
	d.r.NoError(err)
	current, err := validator.GetOutputsMerkleRootValidator(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.Equal(registered, current, "the application must point to the registered consensus")
	other := inputBoxAddress(t) // A contract with code that is not a consensus of the application.
	d.r.NotEqual(registered, other)
	rootAddress := *d.epoch.TournamentAddress
	root, err := itournament.NewITournament(rootAddress, client)
	d.r.NoError(err)
	d.waitNodeJoined(root, *d.epoch.Commitment)
	descriptor, err := root.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	rivalTree := newEqualRivalTree(d.r, d.state, common.Hash(descriptor.InitialHash), model.Log2EpochComputationHashLeafCount)
	rivalRoot := rivalJoin(d.passiveDisputeFixture, root, d.rival, rivalTree)
	id := d.matchWithNodeFirst(rootAddress, *d.epoch.Commitment, rivalRoot)
	alert := consensusMismatchLog(d, registered, other, rootAddress)
	stageWait := consensusFieldWaitLog(d, "stage tournament result", registered, other)
	acceptWait := consensusFieldWaitLog(d, "accept tournament result", registered, other)
	resumed := consensusCheckResumedLog(d)
	logs.SetExpectedLogs(t,
		append(d.leafDisputeExpectedLogs(rootAddress, rivalRoot), alert, stageWait, acceptWait, resumed)...)
	t.Cleanup(func() {
		// A failed test must not leave the reader in its mismatch for the next tests.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
		defer cleanupCancel()
		d.r.NoError(writeApplicationValidator(cleanupCtx, client, d.appAddress, registered))
	})

	// 2. The application points to another validator. The reader records the
	// mismatch, logs its ERROR, and does not read an input sent after it.
	changed := d.setApplicationValidator(other)
	d.waitConsensusMismatch(changed + 1)
	d.waitNodeLog(logs.logStart, alert, "the EVM Reader must log the consensus_address mismatch with the obligation of epoch 1")
	unreadIndex, unreadBlock, err := sendInput(ctx, d.appName, "input after the validator change")
	d.r.NoError(err)
	// The reader writes the record at the start of a pass. A reader that read
	// the inputs in that pass would store them later, so wait for the record
	// of a later pass: the pass that saw the input block has then ended.
	seen := d.waitConsensusMismatch(unreadBlock)
	d.r.NoError(anvilMine(ctx, 1))
	d.waitConsensusMismatch(seen + 1)
	_, err = readInput(ctx, d.appName, unreadIndex)
	d.r.True(isCLIExitError(err), "the reader must not store an input of an application with another validator: %v", err)
	d.r.ErrorContains(err, "not found")

	// 3. The defense continues. The rival moves once and the node answers.
	// The rival then stops, and the node wins the match by timeout.
	setAnvilIntervalMining(ctx, t, 1)
	moveStart := len(d.receipts)
	// rivalPlay polls on the context of the test. The limit makes a missing
	// turn of the rival fail here, as the other waits of this test do.
	moveBy := time.Now().Add(inputProcessingTimeout)
	d.rivalPlay(root, rootAddress, id, true, rivalTree, func(moves int) bool {
		d.r.True(moves > 0 || time.Now().Before(moveBy), "the rival must get its turn within %s", inputProcessingTimeout)
		return moves > 0
	})
	d.r.Greater(len(d.receipts), moveStart, "the rival must move after the validator change")
	rivalMove := d.receipts[len(d.receipts)-1].BlockNumber.Uint64()
	rivalClock := d.waitRivalClock(root, rivalRoot)
	// Interval mining replaces automine in Anvil, and an interval of zero
	// stops all mining. Turn automine on again, as the fixture does.
	setAnvilIntervalMining(ctx, t, 0)
	setAnvilAutomine(ctx, t, true)
	answered, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	d.r.NotEmpty(d.nodeCallBlocks(rootAddress, "advanceMatch", rivalMove+1, answered),
		"the node must answer the rival move after the validator change")
	d.mineTo(rivalClock.ClockDeadline + 1)
	descriptor, err = root.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.mineTo(descriptor.StartInstant + descriptor.Allowance)
	d.waitRootCandidate(root)
	won, err := client.BlockNumber(ctx)
	d.r.NoError(err)
	// The node can send its timeout win as soon as the rival clock runs out,
	// before the test reads a head. So the search starts after the rival move.
	d.r.NotEmpty(d.nodeCallBlocks(rootAddress, "winMatchByTimeout", rivalMove+1, won),
		"the node must win the match by timeout from its PRT signer")

	// 4. The PRT stores the root result of epoch 1 while the record of the
	// mismatch exists, and the node recovers its bond.
	resultCtx, resultCancel := context.WithTimeout(ctx, inputProcessingTimeout)
	defer resultCancel()
	d.r.NoError(pollUntil(resultCtx, time.Second, func() (bool, error) {
		record, err := registrationRecord(resultCtx, d, d.appName)
		if err != nil {
			return false, err
		}
		if !isConsensusMismatch(record) {
			return false, fmt.Errorf("the mismatch record must stay while the field differs, got %+v", record)
		}
		view := d.epochOutputs(1)
		return view.ChainMachineHash != nil && *view.ChainMachineHash == *d.epoch.MachineHash, nil
	}), "the PRT must store the root result of epoch 1 while the validator differs")
	d.requireRootBondRecovered(rootAddress, changed)

	// 5. The stage waits while the field differs. The node saw the finished
	// root when it recovered its bond, so a stage that does not wait goes out
	// in the hold.
	time.Sleep(consensusFieldHold)
	sealed, err := d.consensus.GetCurrentSealedEpoch(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.Zero(sealed.EpochNumber.Cmp(big.NewInt(1)))
	d.r.False(sealed.IsTournamentResultStaged, "the node must not stage epoch 1 while the application points elsewhere")
	d.waitNodeLog(logs.logStart, stageWait, "the PRT must log the wait of the stage of epoch 1")

	// 6. The field comes back. The node stages epoch 1, and the reader deletes
	// the record and reads the input of step 2.
	restored := d.setApplicationValidator(registered)
	stageCtx, stageCancel := context.WithTimeout(ctx, claimAcceptedTimeout)
	defer stageCancel()
	stagedEpoch, stageBlock, err := waitForPRTStage(stageCtx, d.appName, 1, d.consensus)
	d.r.NoError(err, "the node must stage epoch 1 when the field comes back")
	d.r.Greater(stageBlock, restored, "the stage must come after the field came back")
	d.requireSentByNode(*stagedEpoch.StagedTransactionHash)
	d.waitNoRegistrationRecord()
	var unread *model.Input
	readCtx, readCancel := context.WithTimeout(ctx, inputProcessingTimeout)
	defer readCancel()
	d.r.NoError(pollUntil(readCtx, time.Second, func() (bool, error) {
		var err error
		unread, err = readInput(readCtx, d.appName, unreadIndex)
		if isCLIExitError(err) {
			return false, nil
		}
		return err == nil, err
	}), "the reader must read the input of the application again")
	d.r.Equal(unreadBlock, unread.BlockNumber)

	// 7. The field changes again in the staging period. The accept waits.
	changedAgain := d.setApplicationValidator(other)
	d.waitConsensusMismatch(changedAgain + 1)
	period, err := d.consensus.GetClaimStagingPeriod(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.True(period.IsUint64())
	d.mineTo(stageBlock + period.Uint64())
	time.Sleep(consensusFieldHold)
	sealed, err = d.consensus.GetCurrentSealedEpoch(&bind.CallOpts{Context: ctx})
	d.r.NoError(err)
	d.r.Zero(sealed.EpochNumber.Cmp(big.NewInt(1)), "the node must not accept epoch 1 while the application points elsewhere")
	d.r.True(sealed.IsTournamentResultStaged)
	d.waitNodeLog(logs.logStart, acceptWait, "the PRT must log the wait of the accept of epoch 1")

	// 8. The field comes back. The node accepts epoch 1, the reader deletes the
	// record again, and the node and the chain agree on the accepted epoch.
	restoredAgain := d.setApplicationValidator(registered)
	acceptCtx, acceptCancel := context.WithTimeout(ctx, claimAcceptedTimeout)
	defer acceptCancel()
	accepted, err := waitForEpochStatus(acceptCtx, t, d.appName, 1, model.EpochStatus_ClaimAccepted)
	d.r.NoError(err, "the node must accept epoch 1 when the field comes back")
	d.r.NotNil(accepted.AcceptedTransactionHash)
	d.r.Greater(d.requireSentByNode(*accepted.AcceptedTransactionHash), restoredAgain,
		"the accept must come after the field came back")
	d.waitNoRegistrationRecord()
	// The reader logs the end of a record after the delete, so wait for the line.
	var ends []int
	endCtx, endCancel := context.WithTimeout(ctx, inputProcessingTimeout)
	defer endCancel()
	d.r.NoError(pollUntil(endCtx, time.Second, func() (bool, error) {
		var err error
		_, ends, err = readNodeLogMatches(logs.logStart, time.Now(), []ExpectedLog{resumed})
		return err == nil && ends[0] >= 2, err
	}), "the reader must log the end of each mismatch record")
	d.r.Equal(2, ends[0], "the reader must end each of the two mismatch records once")
	d.requireAcceptedEpochRoots()
}

// consensusMismatchLog is the reader ERROR for the validator change. It names
// the registered and the read consensus, and the obligation of the root.
func consensusMismatchLog(d *activeDispute, registered, other, root common.Address) ExpectedLog {
	return ExpectedLog{
		Pattern: regexp.MustCompile(regexp.QuoteMeta(consensusMismatchAlert) +
			` .*service=evm-reader application=` + regexp.QuoteMeta(d.appName) +
			` address=(?i:` + regexp.QuoteMeta(d.appAddress.Hex()) + `) kind=REGISTRATION result=MISMATCH` +
			` cause=consensus_address expected=(?i:` + regexp.QuoteMeta(registered.Hex()) + `) actual=(?i:` +
			regexp.QuoteMeta(other.Hex()) + `) block=[0-9]+ block_hash=0x[[:xdigit:]]{64} obligations=.*(?i:` +
			regexp.QuoteMeta(root.Hex()) + `)`),
		Level: LevelError, Required: true,
		Reason: "the EVM Reader names the changed validator and the obligation that the operator must keep",
	}
}

// consensusFieldWaitLog is the PRT line of one action of epoch 1 that waits for
// the registered consensus. The read of the field succeeded, so the error is nil.
func consensusFieldWaitLog(d *activeDispute, action string, registered, other common.Address) ExpectedLog {
	return ExpectedLog{
		Pattern: regexp.MustCompile(regexp.QuoteMeta(consensusFieldWait) +
			` .*condition=prt_outputs_validator_wait application=` + regexp.QuoteMeta(d.appName) +
			` address=(?i:` + regexp.QuoteMeta(d.appAddress.Hex()) + `) action="` + regexp.QuoteMeta(action) +
			`" epoch=1 registered_consensus=(?i:` + regexp.QuoteMeta(registered.Hex()) + `) outputs_validator=(?i:` +
			regexp.QuoteMeta(other.Hex()) + `) block=[0-9]+ block_hash=0x[[:xdigit:]]{64} error=<nil>$`),
		Level: LevelWarn, Required: true,
		Reason: "the " + action + " of epoch 1 waits while the application points to another consensus",
	}
}

// consensusCheckResumedLog is the reader line that deletes the mismatch record
// when the application points to the registered consensus again.
func consensusCheckResumedLog(d *activeDispute) ExpectedLog {
	return ExpectedLog{
		Pattern: regexp.MustCompile(regexp.QuoteMeta(consensusCheckResumed) +
			` .*service=evm-reader application=` + regexp.QuoteMeta(d.appName) +
			` address=(?i:` + regexp.QuoteMeta(d.appAddress.Hex()) + `) block=[0-9]+ block_hash=0x[[:xdigit:]]{64}$`),
		Level: LevelInfo, Required: true,
		Reason: "the EVM Reader ends the mismatch record when it reads the registered links again",
	}
}

// setApplicationValidator writes validator into the outputs Merkle root
// validator field of the application and mines one block. It returns the head
// that it reads after the write: Anvil mined each later block after the write,
// so each transaction in a later block saw the new value.
func (d *activeDispute) setApplicationValidator(validator common.Address) uint64 {
	d.t.Helper()
	app, err := iapplication.NewIApplication(d.appAddress, d.client)
	d.r.NoError(err)
	opts := &bind.CallOpts{Context: d.ctx}
	foreclosed, err := app.IsForeclosed(opts)
	d.r.NoError(err)
	d.r.NoError(writeApplicationValidator(d.ctx, d.client, d.appAddress, validator))
	// After a head read before the write, Anvil can mine a node transaction
	// before the write. That block must not count as after the change.
	written, err := d.client.BlockNumber(d.ctx)
	d.r.NoError(err)
	// The block gives the change a block number that later reads can compare.
	d.r.NoError(anvilMine(d.ctx, 1))
	actual, err := app.GetOutputsMerkleRootValidator(opts)
	d.r.NoError(err)
	d.r.Equal(validator, actual, "the application must read the written validator")
	after, err := app.IsForeclosed(opts)
	d.r.NoError(err)
	d.r.Equal(foreclosed, after, "the write must keep the foreclosure flag of the same slot")
	return written
}

// writeApplicationValidator replaces the low 20 bytes of the validator slot
// and keeps its upper bytes. It first checks that the slot holds the address
// that the application returns.
func writeApplicationValidator(ctx context.Context, client *ethclient.Client, address, validator common.Address) error {
	app, err := iapplication.NewIApplication(address, client)
	if err != nil {
		return err
	}
	slot := common.BigToHash(big.NewInt(applicationValidatorSlot))
	word, err := client.StorageAt(ctx, address, slot, nil)
	if err != nil {
		return err
	}
	current, err := app.GetOutputsMerkleRootValidator(&bind.CallOpts{Context: ctx})
	if err != nil {
		return err
	}
	if len(word) != common.HashLength || common.BytesToAddress(word[12:]) != current {
		return fmt.Errorf("slot %d (%x) does not hold the validator %s", applicationValidatorSlot, word, current)
	}
	copy(word[12:], validator.Bytes())
	return anvilRPC(ctx, "anvil_setStorageAt", address, slot, common.BytesToHash(word))
}

// registrationRecord returns the registration record that the node shows for
// the application by JSON-RPC, or nil when it has none.
func registrationRecord(ctx context.Context, d *activeDispute, name string) (*model.ApplicationVerification, error) {
	app, err := readRuntimeValidationApplication(ctx, d.rpc, name)
	if err != nil {
		return nil, err
	}
	var record *model.ApplicationVerification
	if err := json.Unmarshal(app.Verification.Registration, &record); err != nil {
		return nil, fmt.Errorf("read registration verification for %s: %w", name, err)
	}
	return record, nil
}

func isConsensusMismatch(record *model.ApplicationVerification) bool {
	return record != nil && record.Result == model.VerificationMismatch && record.Cause != nil &&
		*record.Cause == "consensus_address"
}

// waitConsensusMismatch waits for the consensus_address record of a reader
// pass at block from or later, and returns the block of that pass. Each pass
// of the reader writes its block into the record.
func (d *activeDispute) waitConsensusMismatch(from uint64) uint64 {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(d.ctx, inputProcessingTimeout)
	defer cancel()
	var block uint64
	d.r.NoError(pollUntil(ctx, time.Second, func() (bool, error) {
		record, err := registrationRecord(ctx, d, d.appName)
		if err != nil || !isConsensusMismatch(record) {
			return false, err
		}
		block = uint64(record.Block)
		return block >= from, nil
	}), "the EVM Reader must record a consensus_address mismatch at block %d or later", from)
	return block
}

// waitNoRegistrationRecord waits until the reader deletes the registration
// record of the application.
func (d *activeDispute) waitNoRegistrationRecord() {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(d.ctx, inputProcessingTimeout)
	defer cancel()
	d.r.NoError(pollUntil(ctx, time.Second, func() (bool, error) {
		record, err := registrationRecord(ctx, d, d.appName)
		return record == nil, err
	}), "the EVM Reader must delete the mismatch record when the field comes back")
}

// waitNodeLog waits for a line of the node log after since that matches expected.
func (d *activeDispute) waitNodeLog(since time.Time, expected ExpectedLog, message string) {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(d.ctx, inputProcessingTimeout)
	defer cancel()
	d.r.NoError(pollUntil(ctx, time.Second, func() (bool, error) {
		_, matches, err := readNodeLogMatches(since, time.Now(), []ExpectedLog{expected})
		return err == nil && matches[0] > 0, err
	}), message)
}

// waitRivalClock waits until the clock of the rival runs, which is after the
// node answered the last rival move, and returns the rival standing.
func (d *activeDispute) waitRivalClock(
	root *itournament.ITournament, rival common.Hash,
) itournament.ITournamentCommitmentStandingView {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(d.ctx, 3*time.Minute)
	defer cancel()
	var standing itournament.ITournamentCommitmentStandingView
	d.r.NoError(pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
		var err error
		standing, err = root.CommitmentStanding(&bind.CallOpts{Context: ctx}, rival)
		return err == nil && standing.Joined && standing.ClockRunning, err
	}), "the node must answer the rival move")
	return standing
}

// waitRootCandidate waits until the root has the node's commitment and final
// state as its candidate.
func (d *activeDispute) waitRootCandidate(root *itournament.ITournament) {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(d.ctx, claimAcceptedTimeout)
	defer cancel()
	d.r.NoError(pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
		standing, err := root.TournamentStanding(&bind.CallOpts{Context: ctx})
		return err == nil && standing.HasCandidate, err
	}), "the node must win the root")
	standing, err := root.TournamentStanding(&bind.CallOpts{Context: d.ctx})
	d.r.NoError(err)
	d.r.Equal(*d.epoch.Commitment, common.Hash(standing.Candidate))
	d.r.Equal(*d.epoch.MachineHash, common.Hash(standing.FinalState))
}

// requireRootBondRecovered waits for the recovery of the node's root bond and
// requires its BondRecovered event after block after.
func (d *activeDispute) requireRootBondRecovered(rootAddress common.Address, after uint64) {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(d.ctx, claimAcceptedTimeout)
	defer cancel()
	waitForRootBondRecovered(ctx, d.t, d.r, d.client, rootAddress)
	root, err := itournament.NewITournament(rootAddress, d.client)
	d.r.NoError(err)
	head, err := d.client.BlockNumber(d.ctx)
	d.r.NoError(err)
	events, err := root.FilterBondRecovered(&bind.FilterOpts{Context: d.ctx, Start: after + 1, End: &head},
		[][32]byte{[32]byte(*d.epoch.Commitment)}, []common.Address{d.nodeSigner})
	d.r.NoError(err)
	defer func() { d.r.NoError(events.Close()) }()
	d.r.True(events.Next(), "the node must recover its root bond after block %d", after)
	d.r.Positive(events.Event.Payment.Sign(), "the winner must receive its bond")
	d.r.False(events.Next(), "a root bond must be paid only once")
	d.r.NoError(events.Error())
}

// nodeCallBlocks returns the blocks, in order, of the successful transactions
// that the node's PRT signer sent to target with the tournament method, from
// block from to block to.
func (d *activeDispute) nodeCallBlocks(target common.Address, method string, from, to uint64) []uint64 {
	d.t.Helper()
	abi, err := itournament.ITournamentMetaData.GetAbi()
	d.r.NoError(err)
	selector := abi.Methods[method].ID
	d.r.NotEmpty(selector, "unknown tournament method %s", method)
	var blocks []uint64
	for height := from; height <= to; height++ {
		block, err := d.client.BlockByNumber(d.ctx, new(big.Int).SetUint64(height))
		d.r.NoError(err)
		for _, tx := range block.Transactions() {
			if tx.To() == nil || *tx.To() != target || !bytes.HasPrefix(tx.Data(), selector) {
				continue
			}
			sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
			d.r.NoError(err)
			if sender != d.nodeSigner {
				continue
			}
			receipt, err := d.client.TransactionReceipt(d.ctx, tx.Hash())
			d.r.NoError(err)
			if receipt.Status == types.ReceiptStatusSuccessful {
				blocks = append(blocks, height)
			}
		}
	}
	return blocks
}

// requireSentByNode checks that the node's PRT signer sent the successful
// transaction hash, and returns its block.
func (d *activeDispute) requireSentByNode(hash common.Hash) uint64 {
	d.t.Helper()
	tx, _, err := d.client.TransactionByHash(d.ctx, hash)
	d.r.NoError(err)
	sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
	d.r.NoError(err)
	d.r.Equal(d.nodeSigner, sender, "the node's PRT signer must send %s", hash)
	receipt, err := d.client.TransactionReceipt(d.ctx, hash)
	d.r.NoError(err)
	d.r.Equal(types.ReceiptStatusSuccessful, receipt.Status)
	return receipt.BlockNumber.Uint64()
}
