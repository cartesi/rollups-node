// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prt"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestPrtDisputeStoreOperatorRemovesWrongEntry(t *testing.T) {
	path := buildActiveCollectionTemplate(t)
	endpoint := os.Getenv("CARTESI_BLOCKCHAIN_HTTP_ENDPOINT")
	require.NotEmpty(t, endpoint)
	rpc := newPublisherRPCProxy(t, endpoint)
	f, root := prepareCollectionRoot(t, 0, collectionProxyOptions{}, path, true, "CARTESI_BLOCKCHAIN_HTTP_ENDPOINT="+rpc.URL)
	expected := f.referenceRootSamples()
	other, _ := f.joinEqual(f.root, f.actors[0], f.badState, f.badState)
	id := itournament.MatchId{CommitmentOne: root, CommitmentTwo: other}
	waiting := f.rootRivalTurn(id, 5, 0)
	f.r.Zero(waiting.SegmentStartPosition.Sign())
	conn, err := pgx.Connect(f.ctx, f.dsn)
	f.r.NoError(err)
	defer conn.Close(f.ctx)
	const key = "application_id=$1 AND epoch_index=$2 AND input_index=0 AND bundle_index=0"
	query := "SELECT payload FROM prt_root_entry_samples WHERE " + key
	read := func() []byte {
		var payload []byte
		f.r.NoError(conn.QueryRow(f.ctx, query, f.app.ID, collectionEpoch).Scan(&payload))
		return payload
	}
	f.r.Equal(expected, read())

	stopCollectionNode(t)
	before := f.rootBundleSessions()
	moved := f.advanceEqual(f.root, id, waiting, f.badState)
	standing, err := f.root.contract.CommitmentStanding(&bind.CallOpts{Context: f.ctx, BlockNumber: moved.BlockNumber}, root)
	f.r.NoError(err)
	f.r.True(standing.ClockRunning)
	abi, err := itournament.ITournamentMetaData.GetAbi()
	f.r.NoError(err)
	selector := abi.Methods["advanceMatch"].ID
	first := rpc.hold(func(request publisherRPCRequest) bool {
		return bytes.HasPrefix(signedTournamentCall(request, f.signer, f.root.address), selector)
	})
	t.Cleanup(first.release)
	startSharedNodeWithEnv(t, "CARTESI_JSONRPC_MACHINE="+f.proxy.path, "CARTESI_BLOCKCHAIN_HTTP_ENDPOINT="+rpc.URL)
	f.measurePendingStoredAction(rpc, first, f.root.address, standing.ClockDeadline)
	_, reused := f.waitNodeTx(f.root, "advanceMatch", &id, moved.BlockNumber.Uint64(), time.Minute)
	f.r.Equal(before, f.rootBundleSessions(), "height 4 must use the saved height-6 entry after restart")
	waiting = f.rootRivalTurn(id, 3, reused.BlockNumber.Uint64())
	f.r.Zero(waiting.SegmentStartPosition.Sign())

	wrong := append([]byte(nil), expected...)
	wrong[common.HashLength+3] ^= 1
	tx, err := conn.Begin(f.ctx)
	f.r.NoError(err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(f.ctx, "DELETE FROM prt_root_entry_samples WHERE "+key, f.app.ID, collectionEpoch)
	f.r.NoError(err)
	_, err = tx.Exec(f.ctx, `INSERT INTO prt_root_entry_samples
		(application_id,epoch_index,input_index,bundle_index,payload) VALUES($1,$2,0,0,$3)`, f.app.ID, collectionEpoch, wrong)
	f.r.NoError(err)
	f.r.NoError(tx.Commit(f.ctx))

	digest := sha256.Sum256(wrong)
	offset := f.logOffset()
	f.addError("prt_dispute_artifact_invalid", f.app.IApplicationAddress, "", false)
	moved = f.advanceEqual(f.root, id, waiting, f.badState)
	f.poll("height 2 waits for operator action", 45*time.Second, func() (bool, error) {
		lines := f.scanTournamentLog(offset, f.app.IApplicationAddress, "prt_dispute_artifact_invalid",
			"input_index=0", "bundle_index=0", fmt.Sprintf("observed_sha256=%x", digest))
		return len(lines) != 0, nil
	})
	refused, _, err := f.nodeTx(f.root, "advanceMatch", &id, moved.BlockNumber.Uint64(), f.head())
	f.r.NoError(err)
	f.r.Nil(refused)
	f.r.Equal(before, f.rootBundleSessions(), "an invalid row must not cause replay")
	f.r.Equal(wrong, read(), "an invalid row must be preserved")

	operate := func(digest [sha256.Size]byte) ([]byte, string, error) {
		return f.executeDisputeStoreOperator(conn, "## Wrong root entry sample",
			fmt.Sprintf("app_id=%d", f.app.ID),
			"app_address="+f.app.IApplicationAddress.Hex(),
			fmt.Sprintf("epoch_index=%d", collectionEpoch),
			"input_index=0", "bundle_index=0", fmt.Sprintf("observed_sha256=%x", digest))
	}
	_, _, err = operate(sha256.Sum256(expected))
	f.r.Error(err, "the old valid digest must not delete the bad row")
	f.r.Equal(wrong, read())
	release := f.rejectRootSampleInsert(conn)
	copied, log, err := operate(digest)
	f.r.NoError(err, "%s", log)
	rows, err := csv.NewReader(strings.NewReader(string(copied))).ReadAll()
	f.r.NoError(err)
	f.r.Len(rows, 2)
	f.r.Contains(rows[1], "\\x"+hex.EncodeToString(wrong))

	rpcStart := rpc.recordCount()
	thisMove := func(call publisherRPCCall) bool {
		return call.To == f.root.address && call.From == f.signer && len(call.Input) >= 68 &&
			bytes.HasPrefix(call.Input, selector) && bytes.Equal(call.Input[4:36], id.CommitmentOne[:]) &&
			bytes.Equal(call.Input[36:68], id.CommitmentTwo[:])
	}
	f.addError("prt_dispute_artifact_store_failed", f.app.IApplicationAddress, "", false)
	f.poll("both attempts failed with the same candidate", time.Minute, func() (bool, error) {
		lines := f.scanTournamentLog(offset, f.app.IApplicationAddress,
			"prt_dispute_artifact_store_failed", "input_index=0", "bundle_index=0")
		return len(lines) != 0, nil
	})
	var failures int64
	f.r.NoError(conn.QueryRow(f.ctx, "SELECT last_value FROM prt_test_root_write_failures").Scan(&failures))
	f.r.GreaterOrEqual(failures, int64(2))
	for _, request := range rpc.recordsSince(rpcStart) {
		if request.Method == rpcEstimateGas {
			f.r.False(thisMove(request.call()), "a pending write cannot produce calldata")
		}
	}
	f.r.Equal(before+1, f.rootBundleSessions())
	gate := rpc.hold(func(request publisherRPCRequest) bool {
		return request.Method == rpcEstimateGas && thisMove(request.call())
	})
	t.Cleanup(gate.release)
	release()
	hit := gate.next(f.ctx, t)
	f.r.Equal(expected, read(), "the first estimate follows the durable read")
	hit.allow()
	gate.release()
	_, repaired := f.waitNodeTx(f.root, "advanceMatch", &id, moved.BlockNumber.Uint64(), 2*time.Minute)
	f.r.Greater(repaired.BlockNumber.Uint64(), reused.BlockNumber.Uint64())
	f.r.Equal(before+1, f.rootBundleSessions(), "the missing entry needs one replay in this process")
	f.r.Equal(expected, read())
	_, _, err = operate(digest)
	f.r.Error(err, "the bad digest must not delete the new good row")
	f.r.Equal(expected, read())
}

func (f *collectionFixture) rejectRootSampleInsert(conn *pgx.Conn) func() {
	f.t.Helper()
	_, err := conn.Exec(f.ctx, fmt.Sprintf(`
		CREATE SEQUENCE prt_test_root_write_failures;
		CREATE FUNCTION prt_test_reject_sample() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF (NEW.application_id,NEW.epoch_index,NEW.input_index,NEW.bundle_index)=(%d,%d,0,0) THEN
				PERFORM nextval('prt_test_root_write_failures');
				RAISE EXCEPTION 'fixture refuses root sample write' USING ERRCODE='23514';
			END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER prt_test_reject_sample BEFORE INSERT ON prt_root_entry_samples
			FOR EACH ROW EXECUTE FUNCTION prt_test_reject_sample()
	`, f.app.ID, collectionEpoch))
	f.r.NoError(err)
	released := false
	release := func() {
		if released {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, err := conn.Exec(ctx, `
			DROP TRIGGER prt_test_reject_sample ON prt_root_entry_samples;
			DROP FUNCTION prt_test_reject_sample();
			DROP SEQUENCE prt_test_root_write_failures`)
		f.r.NoError(err)
		released = true
	}
	f.t.Cleanup(release)
	return release
}

func (f *collectionFixture) rootRivalTurn(id itournament.MatchId, height, after uint64) *prt.BisectingMatch {
	f.t.Helper()
	var waiting *prt.BisectingMatch
	f.poll(fmt.Sprintf("rival's root turn at height %d", height), 3*time.Minute, func() (bool, error) {
		if f.head() <= after {
			return false, nil
		}
		view, err := f.snapshot(f.root, id)
		if err != nil {
			return false, err
		}
		b := view.Bisecting
		if b == nil || b.Responder != model.CommitmentSideTwo {
			return false, nil
		}
		if b.CurrentHeight > height {
			after = f.advanceEqual(f.root, id, b, f.badState).BlockNumber.Uint64() + 1
			return false, nil
		}
		f.r.Equal(height, b.CurrentHeight)
		waiting = b
		return true, nil
	})
	return waiting
}

func (f *collectionFixture) rootBundleSessions() int {
	f.t.Helper()
	sessions := make(map[int]struct{})
	for _, event := range f.proxy.events(f.t) {
		if event.Method == childBundleName && event.Kind == "started" {
			sessions[event.PID] = struct{}{}
		}
	}
	return len(sessions)
}

// Sample by running the release emulator to each native cycle boundary.
// An automatic yield continues execution and a manual yield fixes the tail.
func (f *collectionFixture) referenceRootSamples() []byte {
	f.t.Helper()
	vm, err := emulator.CreateMachine(`{"ram":{"length":4096}}`, "", "")
	f.r.NoError(err)
	defer vm.Delete()
	f.r.NoError(vm.Destroy())
	f.r.NoError(vm.Load(f.app.TemplateURI, ""))
	defer func() { f.r.NoError(vm.Destroy()) }()
	before, err := vm.GetRootHash()
	f.r.NoError(err)
	f.r.Equal(f.begin, common.Hash(before))
	f.r.NoError(vm.SendCmioResponse(uint16(machine.AdvanceStateRequest), f.referenceInputBytes(), &before))
	start, err := vm.ReadReg(emulator.REG_MCYCLE)
	f.r.NoError(err)
	const count = 64
	const period = 1 << model.Log2MCycleComputationHashPeriod
	samples := make([]byte, 0, count*common.HashLength)
	var fixed bool
	for i := 1; i <= count; i++ {
		for !fixed {
			f.r.NoError(f.ctx.Err())
			reason, err := vm.Run(start + uint64(i)*period)
			f.r.NoError(err)
			switch reason { //nolint:exhaustive // The fixture admits only these three reasons.
			case emulator.BreakReasonYieldedAutomatically:
				continue
			case emulator.BreakReasonYieldedManually:
				fixed = true
			default:
				f.r.Equal(emulator.BreakReasonReachedTargetMcycle, reason)
			}
			break
		}
		hash, err := vm.GetRootHash()
		f.r.NoError(err)
		samples = append(samples, hash[:]...)
	}
	f.r.NotEqual(samples[:common.HashLength], samples[len(samples)-common.HashLength:])
	return samples
}
