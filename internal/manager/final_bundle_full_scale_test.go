// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package manager

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/merkle/merkletest"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/internal/validator"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveappfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/cartesi/rollups-node/test/tooling/db"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const (
	// The epoch has 2^24 inputs, so it has no epoch padding.
	fullScaleInputs    = model.MaxAdvanceStatesPerEpoch
	fullScaleLastInput = fullScaleInputs - 1
	// Each input has 2^24 entries; each entry is the root of 64 samples.
	fullScaleEntries      = model.InputHashCollectionCapacity
	fullScaleBundleHeight = uint32(model.Log2StateHashesPerEntry)
	fullScaleBundleLeaves = 1 << fullScaleBundleHeight
	fullScaleEntryHeight  = uint32(model.Log2EpochComputationHashLeafCount - model.Log2StateHashesPerEntry)
	// One synthetic row stands for the entries of inputs 0 to 2^24 - 2.
	fullScalePrefixEntries = fullScaleLastInput * fullScaleEntries
	fullScaleLastLeaf      = uint64(1)<<model.Log2EpochComputationHashLeafCount - 1
)

var fullScalePrefixEntry = crypto.Keccak256Hash([]byte("full-scale synthetic prefix entry"))

// TestFinalBundleFullScale takes the last input of an epoch without padding
// through the node at the canonical size: 2^24 inputs and 2^24 entries for the
// last input. Its endings are the completion statuses OVERFLOW, ACCEPTED and
// REJECTED of the last input. Run it with make final-bundle-test. It needs an
// isolated PostgreSQL database in CARTESI_TEST_DATABASE_CONNECTION (each ending
// resets the schema and writes 2^24 input rows and 2^24 + 1 state hash rows),
// an isolated Anvil with the devnet contracts in
// CARTESI_BLOCKCHAIN_HTTP_ENDPOINT, and CARTESI_CONTRACTS_DAVE_APP_FACTORY_ADDRESS.
//
// Each ending runs the release emulator in the manager, writes the result with
// StoreAdvanceResult and reads the stored rows. It then publishes the epoch
// with the calls of the advancer, runs Validator.Tick, which reads the rows and
// the last input and opens the last bundle, and joins a release tournament with
// the stored proof. OVERFLOW stops the machine: its epoch is the stop epoch,
// which StoreStoppedInputs publishes and the Validator computes
// (EpochCompletionState.AllowsEpochComputation).
//
// Expected values do not come from the code under test. A fork of the machine
// at the start of the last entry runs it again with one root hash for each
// sampling period and no bundles. These dense samples give the last bundle;
// merkletest gives its siblings, the epoch root and the 54-sibling proof. A
// plain Keccak fold then checks merkletest itself: it runs after the node
// values are equal to the merkletest values, so it fails only when the
// merkletest proof does not fold to the merkletest root.
//
// The join shows that the Solidity fold of the release contract agrees with
// the node fold on these siblings. In OVERFLOW and ACCEPTED the six lower
// siblings come from different real samples. In REJECTED the upper two do,
// and the lower four are subtrees of copies of the final state. The join also
// shows that the contract accepts the call encoding: the stored proof from
// leaf to root and the root children from merkle.RootChildrenFromProof,
// packed by the generated ITournament binding, which uses the same ABI as
// joinData. The test does not call joinData. The join does not show that the
// siblings are the true ones: the contract folds the proof that it receives
// and accepts any final state with any 54 values. The comparison with the
// dense samples is the evidence for the siblings.
//
// Substitutes, which the results depend on:
//   - finalBundleJumpBackend writes mcycle forward by 2^48 - 2^24 before the
//     run and leaves zero roots for the 2^24 - 1 entries that it skips;
//   - COPY writes the 2^24 input rows: inputs 0 to 2^24 - 2 are complete with
//     one synthetic machine hash and outputs root, and have no outputs or
//     reports; the last input is pending;
//   - SQL writes one state hash row with 2^48 - 2^24 repetitions for the
//     entries of inputs 0 to 2^24 - 2;
//   - SQL moves the application cursor to the last input;
//   - the chain epoch has zero inputs, so the PRT service cannot make this
//     join; the test calls the tournament directly.
//
// Plumbing substitutes, which the compared values do not depend on:
//   - machine.Load opens the guest that storeFinalBundleGuest writes, and
//     MockMachineRuntimeFactory gives that runtime to the instance in place
//     of a template load;
//   - the application and epoch rows have synthetic contract addresses, a
//     synthetic template and a synthetic tournament address;
//   - the join uses a new application of the devnet DaveAppFactory and a new
//     signer that anvil_setBalance funds.
//
// Not shown: a real run of the skipped span or of the earlier inputs, the
// Advancer service loop around Advance, StoreAdvanceResult and the
// publication, the PRT service join of this epoch, and a dispute in the last
// bundle.
func TestFinalBundleFullScale(t *testing.T) {
	if os.Getenv("CARTESI_FINAL_BUNDLE_TEST") != "1" {
		t.Skip("set CARTESI_FINAL_BUNDLE_TEST=1 (make final-bundle-test) for the full-scale PostgreSQL and Anvil fixture")
	}
	dsn := requireFullScaleEnv(t, "CARTESI_TEST_DATABASE_CONNECTION")
	endpoint := requireFullScaleEnv(t, "CARTESI_BLOCKCHAIN_HTTP_ENDPOINT")
	daveAppFactory := common.HexToAddress(requireFullScaleEnv(t, "CARTESI_CONTRACTS_DAVE_APP_FACTORY_ADDRESS"))
	for _, ending := range []struct {
		cycles    uint64
		tohost    uint64
		status    model.InputCompletionStatus
		stop      machine.BreakReason
		appStatus model.ApplicationStatus
		settles   bool // The epoch state is an accepted manual yield.
	}{
		// The guests of TestAdvanceNativeFinalBundleWithoutPadding.
		{0, acceptedYieldWord, model.InputCompletionStatus_Overflow, machine.McycleOverflow,
			model.ApplicationStatus_McycleOverflow, false},
		{lastCycleBeforeLimit, acceptedYieldWord, model.InputCompletionStatus_Accepted, machine.YieldedManually,
			model.ApplicationStatus_OK, true},
		{midBundleCycles, rejectedYieldWord, model.InputCompletionStatus_Rejected, machine.YieldedManually,
			model.ApplicationStatus_OK, true},
	} {
		t.Run(string(ending.status), func(t *testing.T) {
			ctx := t.Context()
			store := openFullScaleDatabase(t, dsn)
			app := seedFullScaleHistory(t, store)

			started := time.Now()
			capture := captureLastInput(t, app, ending.cycles, ending.tohost, ending.stop)
			result := capture.result
			require.Equal(t, ending.status, result.Status)
			if ending.status == model.InputCompletionStatus_Rejected {
				// The emulator uses the state before the input as the final leaf.
				require.Equal(t, capture.before, result.MachineHash)
			} else {
				require.NotEqual(t, capture.before, result.MachineHash)
			}
			t.Logf("capture and dense samples: %s", time.Since(started))

			started = time.Now()
			storeLastInput(t, store, app, capture)
			t.Logf("write and read back: %s", time.Since(started))
			stored, err := store.repo.GetApplication(ctx, app.address.Hex())
			require.NoError(t, err)
			require.Equal(t, ending.appStatus, stored.Status)

			started = time.Now()
			if ending.status == model.InputCompletionStatus_Overflow {
				publishStoppedEpoch(t, store, app)
			} else {
				publishFullScaleEpoch(t, store, app, capture)
			}
			t.Logf("publication: %s", time.Since(started))

			started = time.Now()
			epoch := validateFullScaleEpoch(t, store, app, ending.appStatus, ending.settles)
			t.Logf("Validator tick: %s", time.Since(started))
			wantRoot, wantProof := referenceCommitment(capture.bundle)
			require.Equal(t, result.MachineHash, *epoch.MachineHash)
			require.NotNil(t, epoch.Commitment)
			require.Equal(t, wantRoot, *epoch.Commitment, "the commitment is the merkletest root")
			require.Equal(t, wantProof, epoch.CommitmentProof, "the proof is the merkletest proof")
			require.Equal(t, wantRoot, foldRightmost(*epoch.MachineHash, epoch.CommitmentProof), "plain Keccak fold")

			started = time.Now()
			joined := joinReleaseTournament(t, endpoint, daveAppFactory, epoch)
			require.Equal(t, [32]byte(wantRoot), joined.Commitment, "the joined root is the merkletest root")
			require.Equal(t, [32]byte(*epoch.MachineHash), joined.FinalStateHash)
			t.Logf("release tournament join: %s", time.Since(started))
		})
	}
}

func requireFullScaleEnv(t *testing.T, name string) string {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		t.Fatalf("%s is not set", name)
	}
	return value
}

// foldRightmost folds a proof of the last leaf of a tree. The leaf is the
// right child at each level and the proof goes from the leaf to the root.
func foldRightmost(leaf common.Hash, siblings []common.Hash) common.Hash {
	node := leaf
	for _, sibling := range siblings {
		node = crypto.Keccak256Hash(sibling[:], node[:])
	}
	return node
}

type fullScaleDatabase struct {
	repo repository.Repository
	conn *pgx.Conn // For the substitute writes and the direct reads.
}

// openFullScaleDatabase resets the schema of the test database. The reset at
// the end of the ending frees the state hash rows.
func openFullScaleDatabase(t *testing.T, dsn string) fullScaleDatabase {
	t.Helper()
	require.NoError(t, db.SetupTestPostgres(dsn))
	t.Cleanup(func() { require.NoError(t, db.SetupTestPostgres(dsn)) })
	repo, err := factory.NewRepositoryFromConnectionString(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(repo.Close)
	conn, err := pgx.Connect(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close(context.Background())) })
	return fullScaleDatabase{repo: repo, conn: conn}
}

type fullScaleApplication struct {
	id        int64
	address   common.Address
	lastInput []byte
}

// seedFullScaleHistory creates the application and its epoch of 2^24 inputs
// with production calls. Then one SQL transaction writes the history before
// the last input: COPY writes the 2^24 input rows, one state hash row stands
// for the 2^48 - 2^24 entries of inputs 0 to 2^24 - 2, and the application
// cursor moves to the last input.
func seedFullScaleHistory(t *testing.T, store fullScaleDatabase) fullScaleApplication {
	t.Helper()
	ctx := t.Context()
	app := &model.Application{
		Name:                "full-scale-final-bundle",
		IApplicationAddress: common.HexToAddress("0x00000000000000000000000000000000000f1a10"),
		IConsensusAddress:   common.HexToAddress("0x00000000000000000000000000000000000f1a11"),
		IInputBoxAddress:    common.HexToAddress("0x00000000000000000000000000000000000f1a12"),
		TemplateHash:        crypto.Keccak256Hash([]byte("full-scale template")),
		TemplateURI:         "/full-scale/template",
		EpochLength:         10,
		Enabled:             true,
		Status:              model.ApplicationStatus_OK,
		ConsensusType:       model.Consensus_PRT,
	}
	appID, err := store.repo.CreateApplication(ctx, app, repository.ApplicationCreateOptions{})
	require.NoError(t, err)
	tournament := common.HexToAddress("0x00000000000000000000000000000000000f1a13")
	epoch := &model.Epoch{
		ApplicationID: appID, Index: 0, VirtualIndex: 0, FirstBlock: 0, LastBlock: 9,
		InputIndexLowerBound: 0, InputIndexUpperBound: fullScaleInputs,
		Status: model.EpochStatus_Closed, TournamentAddress: &tournament,
	}
	app.ID = appID
	require.NoError(t, store.repo.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{epoch: nil}, 10))

	started := time.Now()
	wal := walSince(t, store.conn)
	lastInput := []byte("full-scale last input")
	tx, err := store.conn.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	copied, err := tx.CopyFrom(ctx, pgx.Identifier{"input"}, []string{"epoch_application_id", "epoch_index", "index",
		"block_number", "raw_data", "status", "machine_hash", "tx_buffer_data_block", "transaction_hash", "log_index"},
		fullScaleInputRows(appID, lastInput))
	require.NoError(t, err)
	require.EqualValues(t, fullScaleInputs, copied)
	for _, write := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO state_hashes (input_epoch_application_id, epoch_index, input_index, index, machine_hash, repetitions)
			VALUES ($1, 0, 0, 0, $2, $3)`,
			[]any{appID, fullScalePrefixEntry[:], int64(fullScalePrefixEntries)}},
		{`UPDATE application SET processed_inputs = $2::text::uint64 WHERE id = $1`,
			[]any{appID, fmt.Sprint(fullScaleLastInput)}},
	} {
		tag, err := tx.Exec(ctx, write.sql, write.args...)
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected(), write.sql)
	}
	require.NoError(t, tx.Commit(ctx))
	var inputSize int64
	require.NoError(t, store.conn.QueryRow(ctx, `SELECT pg_total_relation_size('input')`).Scan(&inputSize))
	t.Logf("input rows: %s; input table: %d bytes; WAL: %d bytes", time.Since(started), inputSize, wal())
	return fullScaleApplication{id: appID, address: app.IApplicationAddress, lastInput: lastInput}
}

// fullScaleInputRows gives the input rows in index order. Inputs 0 to
// 2^24 - 2 are complete with one synthetic machine hash and outputs root. The
// last input is pending. Each row has its own transaction hash.
func fullScaleInputRows(appID int64, lastInput []byte) pgx.CopyFromSource {
	machineHash := crypto.Keccak256Hash([]byte("full-scale earlier input machine hash"))
	outputsRoot := crypto.Keccak256Hash([]byte("full-scale earlier input outputs root"))
	var index uint64
	return pgx.CopyFromFunc(func() ([]any, error) {
		if index == fullScaleInputs {
			return nil, nil
		}
		var transaction common.Hash
		binary.BigEndian.PutUint64(transaction[common.HashLength-8:], index)
		row := []any{appID, uint64(0), index, uint64(1), transaction[common.HashLength-8:],
			model.InputCompletionStatus_Accepted, machineHash[:], outputsRoot[:], transaction[:], uint64(0)}
		if index == fullScaleLastInput {
			row[3], row[4], row[5], row[6], row[7] = uint64(9), lastInput, model.InputCompletionStatus_None, nil, nil
		}
		index++
		return row, nil
	})
}

// walSince returns a function that gives the WAL bytes that the server wrote
// after this call, for the logs of the bulk writes.
func walSince(t *testing.T, conn *pgx.Conn) func() int64 {
	t.Helper()
	var start string
	require.NoError(t, conn.QueryRow(t.Context(), `SELECT pg_current_wal_lsn()::text`).Scan(&start))
	return func() int64 {
		var written int64
		require.NoError(t, conn.QueryRow(t.Context(), `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::int8`,
			start).Scan(&written))
		return written
	}
}

type lastInputCapture struct {
	result   *model.AdvanceResult
	instance MachineInstance
	before   common.Hash      // The machine hash before the input.
	bundle   []merkletest.Run // The 64 leaves of the last bundle from the dense samples.
}

// captureLastInput runs the last input in the manager with the release
// emulator and the mcycle jump. At the jump, a fork of the machine gives the
// dense samples of the last entry. The capture must agree with them.
func captureLastInput(t *testing.T, app fullScaleApplication, cycles, tohost uint64,
	stop machine.BreakReason,
) lastInputCapture {
	t.Helper()
	ctx := t.Context()
	var dense machine.Backend
	forkDense := func(jumped machine.Backend, timeout time.Duration) error {
		fork, _, _, err := jumped.ForkServer(timeout)
		dense = fork
		return err
	}
	config := machine.DefaultConfig(storeFinalBundleGuest(t, cycles, tohost))
	config.BackendFactoryFn = func(address string, timeout time.Duration) (machine.Backend, string, uint32, error) {
		backend, bound, pid, err := machine.NewLibCartesiBackend(address, timeout)
		if err != nil {
			return backend, bound, pid, err
		}
		return &finalBundleJumpBackend{Backend: backend, address: bound, onJump: forkDense}, bound, pid, nil
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	runtime, err := machine.Load(ctx, logger, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, runtime.Close()) })
	before, err := runtime.Hash(ctx)
	require.NoError(t, err)
	parameters := config.ExecutionParameters
	parameters.MaxConcurrentInspects = 1
	instance, err := NewMachineInstanceWithFactory(ctx, &model.Application{ExecutionParameters: parameters},
		fullScaleLastInput, logger, &MockMachineRuntimeFactory{RuntimeToReturn: runtime})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, instance.Close()) })

	result, err := instance.Advance(ctx, app.lastInput, 0, fullScaleLastInput, true)
	if dense != nil {
		t.Cleanup(func() {
			require.NoError(t, dense.ShutdownServer(time.Minute))
			dense.Delete()
		})
	}
	require.NoError(t, err)
	require.NotNil(t, dense, "the jump forks the dense copy")
	require.Zero(t, result.PaddingRepetitions)
	require.Len(t, result.PeriodicStateHashes, int(fullScaleEntries))
	require.NotNil(t, result.FinalBundleSiblingHashes)
	nonZero := 0
	for _, entry := range result.PeriodicStateHashes[:fullScaleEntries-1] {
		if entry != [32]byte{} {
			nonZero++
		}
	}
	require.Zero(t, nonZero, "the jump leaves zero roots for the entries that it skips")

	bundle := denseLastBundle(t, dense, stop)
	lastEntry := common.Hash(result.PeriodicStateHashes[fullScaleEntries-1])
	finalLeaf, siblings := merkletest.LastProof(bundle, fullScaleBundleHeight)
	require.Equal(t, finalLeaf, result.MachineHash, "the last dense sample is the final machine state")
	require.Equal(t, merkletest.Root(bundle, fullScaleBundleHeight), lastEntry, "the last entry is the dense bundle root")
	require.Equal(t, siblings, result.FinalBundleSiblingHashes[:], "the emulator siblings are the dense subtree roots")
	require.Equal(t, lastEntry, foldRightmost(result.MachineHash, result.FinalBundleSiblingHashes[:]), "plain Keccak fold")
	return lastInputCapture{result: result, instance: instance, before: common.Hash(before), bundle: bundle}
}

// denseLastBundle runs the dense copy from the start of the last entry until
// the machine stops. Each sample is the root hash at the end of one sampling
// period. At a rejected manual yield the emulator gives the revert root, as in
// the bundled run. After the last sample, the final state repeats to the end
// of the bundle.
func denseLastBundle(t *testing.T, dense machine.Backend, stop machine.BreakReason) []merkletest.Run {
	t.Helper()
	state := &machine.HashCollectorState{MCycleSamplingPeriod: machine.MCycleComputationHashPeriod}
	reason, err := dense.RunAndCollectRootHashes(math.MaxUint64, state, time.Minute)
	require.NoError(t, err)
	require.Equal(t, stop, reason)
	require.NotEmpty(t, state.Hashes)
	bundle := make([]merkletest.Run, 0, len(state.Hashes))
	var samples uint64
	for _, sample := range state.Hashes {
		bundle = append(bundle, merkletest.Run{Hash: common.Hash(sample), Count: 1})
		samples++
	}
	require.LessOrEqual(t, samples, uint64(fullScaleBundleLeaves))
	bundle[len(bundle)-1].Count += fullScaleBundleLeaves - samples
	return bundle
}

// storeLastInput writes the result with StoreAdvanceResult, one COPY of 2^24
// rows, and reads back the last state hash row and the stored siblings.
func storeLastInput(t *testing.T, store fullScaleDatabase, app fullScaleApplication, capture lastInputCapture) {
	t.Helper()
	ctx := t.Context()
	wal := walSince(t, store.conn)
	require.NoError(t, store.repo.StoreAdvanceResult(ctx, app.id, capture.result))

	var lastIndex int64
	var lastRow, siblings []byte
	require.NoError(t, store.conn.QueryRow(ctx, `SELECT index::int8, machine_hash FROM state_hashes
		WHERE input_epoch_application_id = $1 AND epoch_index = 0 ORDER BY index DESC LIMIT 1`, app.id).Scan(&lastIndex, &lastRow))
	require.NoError(t, store.conn.QueryRow(ctx, `SELECT final_bundle_sibling_hashes FROM input
		WHERE epoch_application_id = $1 AND index = $2::text::uint64`, app.id, fmt.Sprint(fullScaleLastInput)).Scan(&siblings))
	_, wantSiblings := merkletest.LastProof(capture.bundle, fullScaleBundleHeight)
	want := make([]byte, 0, len(wantSiblings)*common.HashLength)
	for _, sibling := range wantSiblings {
		want = append(want, sibling[:]...)
	}
	require.EqualValues(t, fullScaleEntries, lastIndex, "the prefix row and 2^24 rows of the last input")
	require.Equal(t, merkletest.Root(capture.bundle, fullScaleBundleHeight).Bytes(), lastRow)
	require.True(t, bytes.Equal(want, siblings), "the stored siblings are the dense subtree roots")

	var tableSize, databaseSize int64
	require.NoError(t, store.conn.QueryRow(ctx, `SELECT pg_total_relation_size('state_hashes'),
		pg_database_size(current_database())`).Scan(&tableSize, &databaseSize))
	t.Logf("state_hashes: %d bytes; database: %d bytes; WAL of the write: %d bytes", tableSize, databaseSize, wal())
}

// publishFullScaleEpoch publishes the epoch with the calls of the advancer
// (finalizeEpoch): the state proof of the instance, a verified snapshot of the
// instance at the epoch boundary, and UpdateEpochInputsProcessed, which checks
// that the epoch has all its input rows and that none is pending. For REJECTED
// it writes the epoch state, which StoreAdvanceResult does not write for a
// rejected input.
func publishFullScaleEpoch(t *testing.T, store fullScaleDatabase, app fullScaleApplication, capture lastInputCapture) {
	t.Helper()
	ctx := t.Context()
	proof, err := capture.instance.StateProof(ctx)
	require.NoError(t, err)
	require.Equal(t, capture.result.MachineHash, proof.MachineHash)
	stored, err := store.repo.GetApplication(ctx, app.address.Hex())
	require.NoError(t, err)
	snapshots := snapshot.NewWriter(store.repo, t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, snapshots.Prepare(ctx, stored))
	uri, err := snapshots.Publish(ctx, stored, fullScaleInputs, proof.MachineHash, func(ctx context.Context, path string) error {
		return capture.instance.CreateSnapshot(ctx, fullScaleInputs, path)
	})
	require.NoError(t, err)
	boundary := repository.SnapshotBoundary{Position: fullScaleInputs, URI: uri}
	require.NoError(t, store.repo.UpdateEpochInputsProcessed(ctx, app.id, app.address.Hex(), 0, proof, boundary))
}

// publishStoppedEpoch publishes the stop epoch with the call of the advancer
// after a machine stop. StoreStoppedInputs checks that the stop input and the
// epoch state agree and that the epoch has all its input rows and that none is
// pending. No input follows the stop input.
func publishStoppedEpoch(t *testing.T, store fullScaleDatabase, app fullScaleApplication) {
	t.Helper()
	batch, err := store.repo.StoreStoppedInputs(t.Context(), app.id, 1)
	require.NoError(t, err)
	require.Zero(t, batch.InputCount)
	require.EqualValues(t, 1, batch.PublishedEpochs)
}

// validateFullScaleEpoch runs one Validator tick on the database and returns
// the epoch that it stored. The tick must keep the application status, and an
// epoch that settles must have a matching outputs root.
func validateFullScaleEpoch(t *testing.T, store fullScaleDatabase, app fullScaleApplication,
	appStatus model.ApplicationStatus, settles bool,
) *model.Epoch {
	t.Helper()
	ctx := t.Context()
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	service, err := validator.Create(ctx, &validator.CreateInfo{
		Config: config.ValidatorConfig{LogLevel: slog.LevelInfo}, Logger: logger, Repository: store.repo,
	})
	require.NoError(t, err)
	_, err = service.(*validator.Service).Tick(ctx)
	require.NoError(t, err)

	stored, err := store.repo.GetApplication(ctx, app.address.Hex())
	require.NoError(t, err)
	reason := ""
	if stored.Reason != nil {
		reason = *stored.Reason
	}
	require.Equal(t, appStatus, stored.Status, reason)
	epoch, err := store.repo.GetEpoch(ctx, app.address.Hex(), 0)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimComputed, epoch.Status)
	require.Equal(t, settles, epoch.Settles())
	if settles {
		require.True(t, epoch.HasMatchingOutputsRoot(), "the guest declares the outputs root of no outputs")
	}
	return epoch
}

// referenceCommitment builds the expected epoch root and the proof of its last
// leaf with merkletest. The epoch has 2^48 entries: the synthetic prefix
// entry, the zero roots that the jump leaves, and the root of the dense
// bundle. Each entry is the root of 64 samples, so the tree of height 48 over
// the entries has the epoch root. The proof is the six dense siblings and the
// 48 siblings of the last entry.
func referenceCommitment(bundle []merkletest.Run) (common.Hash, []common.Hash) {
	entries := []merkletest.Run{
		{Hash: fullScalePrefixEntry, Count: fullScalePrefixEntries},
		{Hash: common.Hash{}, Count: fullScaleEntries - 1},
		{Hash: merkletest.Root(bundle, fullScaleBundleHeight), Count: 1},
	}
	_, lower := merkletest.LastProof(bundle, fullScaleBundleHeight)
	_, upper := merkletest.LastProof(entries, fullScaleEntryHeight)
	return merkletest.Root(entries, fullScaleEntryHeight), append(lower, upper...)
}

// joinReleaseTournament deploys an application with the devnet DaveAppFactory
// and zero inputs, and joins the root tournament of its first epoch with the
// stored machine hash, the stored proof and the root children of that proof.
// It returns the CommitmentJoined event of the successful receipt.
func joinReleaseTournament(t *testing.T, endpoint string, daveAppFactory common.Address,
	epoch *model.Epoch,
) *itournament.ITournamentCommitmentJoined {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	client, err := ethutil.DialEthClient(ctx, endpoint)
	require.NoError(t, err)
	defer client.Close()
	chainID, err := client.ChainID(ctx)
	require.NoError(t, err)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	signer, err := bind.NewKeyedTransactorWithChainID(key, chainID)
	require.NoError(t, err)
	signer.Context = ctx
	var ignored any
	require.NoError(t, client.Client().CallContext(ctx, &ignored, "anvil_setBalance", signer.From, "0x56bc75e2d63100000"))
	mined := func(tx *types.Transaction) *types.Receipt {
		receipt, err := bind.WaitMined(ctx, client, tx)
		require.NoError(t, err)
		require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status)
		return receipt
	}

	appFactory, err := idaveappfactory.NewIDaveAppFactory(daveAppFactory, client)
	require.NoError(t, err)
	salt := crypto.Keccak256Hash(signer.From.Bytes())
	stagingPeriod := big.NewInt(1000)
	addresses, err := appFactory.CalculateDaveAppAddress(&bind.CallOpts{Context: ctx}, salt, stagingPeriod, signer.From,
		nil, idaveappfactory.WithdrawalConfig{}, salt)
	require.NoError(t, err)
	deployment, err := appFactory.NewDaveApp(signer, salt, stagingPeriod, signer.From, nil, idaveappfactory.WithdrawalConfig{}, salt)
	require.NoError(t, err)
	mined(deployment)
	consensus, err := idaveconsensus.NewIDaveConsensus(addresses.DaveConsensusAddress, client)
	require.NoError(t, err)
	sealed, err := consensus.GetCurrentSealedEpoch(&bind.CallOpts{Context: ctx})
	require.NoError(t, err)
	tournament, err := itournament.NewITournament(sealed.Tournament, client)
	require.NoError(t, err)
	bond, err := tournament.BondValue(&bind.CallOpts{Context: ctx})
	require.NoError(t, err)

	left, right, err := merkle.RootChildrenFromProof(*epoch.MachineHash, epoch.CommitmentProof, fullScaleLastLeaf)
	require.NoError(t, err)
	proof := make([][32]byte, len(epoch.CommitmentProof))
	for i, sibling := range epoch.CommitmentProof {
		proof[i] = sibling
	}
	signer.Value = bond
	join, err := tournament.JoinTournament(signer, *epoch.MachineHash, proof, left, right)
	require.NoError(t, err)
	for _, log := range mined(join).Logs {
		if log.Address != sealed.Tournament {
			continue
		}
		if event, err := tournament.ParseCommitmentJoined(*log); err == nil {
			require.Equal(t, signer.From, event.Submitter)
			return event
		}
	}
	require.FailNow(t, "the join receipt has no CommitmentJoined event")
	return nil
}
