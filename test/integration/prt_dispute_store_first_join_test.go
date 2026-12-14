// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const collectionChildWhere = "application_id=$1 AND epoch_index=$2 AND base_cycle=$3::text::uint256"

const (
	rpcCall               = "eth_call"
	rpcEstimateGas        = "eth_estimateGas"
	rpcSendRawTransaction = "eth_sendRawTransaction"
)

type firstStoredChildJoin struct {
	*collectionFixture
	rpc     *publisherRPCProxy
	joinRPC func(publisherRPCRequest) bool
	conn    *pgx.Conn
	args    []any
	attempt int32
}

func prepareFirstStoredChildJoin(t *testing.T) *firstStoredChildJoin {
	t.Helper()
	endpoint := os.Getenv("CARTESI_BLOCKCHAIN_HTTP_ENDPOINT")
	require.NotEmpty(t, endpoint)
	rpc := newPublisherRPCProxy(t, endpoint)
	path := envOrDefault("CARTESI_TEST_REPORT_ECHO_DAPP_PATH", "applications/report-echo-dapp")
	f := newCollectionFixtureWithTemplate(t, 0, collectionProxyOptions{}, path, false, "CARTESI_BLOCKCHAIN_HTTP_ENDPOINT="+rpc.URL)
	joinRPC := f.childJoinRPC()
	gate := rpc.hold(func(request publisherRPCRequest) bool {
		return request.Method == rpcEstimateGas && joinRPC(request)
	})
	t.Cleanup(gate.release)
	hit := gate.next(f.ctx, t)
	f.r.True(joinRPC(hit.query))
	f.requireNoMove("joinTournament", nil, f.child.descriptor.StartInstant)
	conn, err := pgx.Connect(f.ctx, f.dsn)
	f.r.NoError(err)
	t.Cleanup(func() { _ = conn.Close(f.ctx) })
	first := &firstStoredChildJoin{collectionFixture: f, rpc: rpc, joinRPC: joinRPC, conn: conn,
		args: []any{f.app.ID, collectionEpoch, f.child.descriptor.BaseCycle.String()}}
	var proof []byte
	err = conn.QueryRow(f.ctx, `
		SELECT o.attempt,p.payload
		FROM prt_child_opening o JOIN prt_child_join_proof p USING(application_id,epoch_index,base_cycle)
		WHERE (o.application_id,o.epoch_index,o.base_cycle)=($1,$2,$3::text::uint256)`, first.args...).Scan(&first.attempt, &proof)
	f.r.NoError(err)
	f.r.Len(proof, 20*common.HashLength)
	stopCollectionNode(t)
	gate.release()
	return first
}

func (f *collectionFixture) childJoinRPC() func(publisherRPCRequest) bool {
	f.t.Helper()
	abi, err := itournament.ITournamentMetaData.GetAbi()
	f.r.NoError(err)
	selector := abi.Methods["joinTournament"].ID
	return func(request publisherRPCRequest) bool {
		if request.Method == rpcSendRawTransaction {
			return bytes.HasPrefix(signedTournamentCall(request, f.signer, f.child.address), selector)
		}
		call := request.call()
		return call.To == f.child.address && call.From == f.signer && bytes.HasPrefix(call.Input, selector)
	}
}

func (f *firstStoredChildJoin) restart() {
	f.t.Helper()
	startSharedNodeWithEnv(f.t, "CARTESI_JSONRPC_MACHINE="+f.proxy.path, "CARTESI_BLOCKCHAIN_HTTP_ENDPOINT="+f.rpc.URL)
}

func (f *firstStoredChildJoin) eventuallyNoJoin(from int, condition, field string) []string {
	f.t.Helper()
	var lines []string
	f.poll("durable artifact refusal", 70*time.Second, func() (bool, error) {
		lines = f.scanLog(0, condition, field, "base_cycle="+f.child.descriptor.BaseCycle.String())
		return len(lines) >= 2, nil
	})
	f.requireNoJoinRPC(from)
	return lines
}

func (f *firstStoredChildJoin) requireNoJoinRPC(from int) {
	f.t.Helper()
	for _, record := range f.rpc.recordsSince(from) {
		switch record.Method {
		case rpcEstimateGas, rpcCall, rpcSendRawTransaction:
			f.r.False(f.joinRPC(record.publisherRPCRequest), "publication reached %s before the artifact was verified", record.Method)
		}
	}
	f.requireNoMove("joinTournament", nil, f.child.descriptor.StartInstant)
}

func TestPrtChildCollectionFirstJoinFillsMissingChunksAfterRestart(t *testing.T) {
	f := prepareFirstStoredChildJoin(t)
	f.addError("prt_dispute_artifact_missing", f.child.address, "", false)
	const width = uint64(1024)
	missing := [...]int32{1, 255}
	oldHeader, oldProof, original := f.publicationRows()
	f.r.Len(original, 256)
	trace := f.proxy.events(t)
	initial := collectionCalls(trace, childRPCFinished)
	f.r.NotEmpty(initial)
	f.r.NotNil(initial[0].StartCycle)
	origin := *initial[0].StartCycle
	active := origin + width
	f.r.True(slices.ContainsFunc(initial, func(event collectionTraceEvent) bool {
		return event.StartCycle != nil && *event.StartCycle >= active && *event.StartCycle < active+width &&
			event.Target > *event.StartCycle
	}), "the first missing index must cover active native cycles")
	for _, index := range missing {
		deleted, err := f.conn.Exec(f.ctx, "DELETE FROM prt_child_period_chunk WHERE "+collectionChildWhere+
			" AND attempt=$4 AND chunk_index=$5", append(f.args, f.attempt, index)...)
		f.r.NoError(err)
		f.r.EqualValues(1, deleted.RowsAffected())
	}
	headers, chunks := f.countStored()
	f.r.Equal(1, headers)
	f.r.Equal(254, chunks)
	gate := f.rpc.hold(func(request publisherRPCRequest) bool {
		return request.Method == rpcEstimateGas && f.joinRPC(request)
	})
	t.Cleanup(gate.release)
	before := collectionProcessTraceCount(f.proxy, t)
	from := f.rpc.recordCount()
	releaseInsert := f.rejectLastChunkInsert()
	f.restart()
	f.poll("the writer reached the second INSERT of the missing pair", 4*time.Minute, func() (bool, error) {
		var reached bool
		err := f.conn.QueryRow(f.ctx, "SELECT is_called FROM prt_test_fill_last_chunk").Scan(&reached)
		return reached, err
	})
	headers, chunks = f.countStored()
	f.r.Equal(1, headers)
	f.r.Equal(254, chunks, "rollback must leave both positions absent")
	f.requireNoJoinRPC(from)
	releaseInsert()

	hit := gate.next(f.ctx, t)
	newHeader, newProof, filled := f.publicationRows()
	f.r.Equal(oldHeader, newHeader)
	f.r.Equal(oldProof, newProof)
	f.r.Len(filled, len(original))
	for index, row := range filled {
		f.r.Equal(original[index].digest, row.digest, "chunk %d bytes, span root and End", index)
		if slices.Contains(missing[:], index) {
			f.r.NotEqual(original[index].session, row.session, "chunk %d needs a new session", index)
		} else {
			f.r.Equal(original[index].session, row.session, "adjacent chunk %d was replaced", index)
		}
	}
	f.r.NotEqual(filled[missing[0]].session, filled[missing[1]].session, "separated ranges need separate sessions")
	f.r.NotEmpty(f.scanLog(0, "prt_dispute_artifact_missing", "missing child chunks", "count=2", `missing_indices="[1 255]"`,
		fmt.Sprintf("deadline_block=%d", f.child.closes())))
	refill := collectionCalls(f.proxy.events(t)[len(trace):], childRPCFinished)
	lastOriginal := initial[len(initial)-1]
	f.r.NotNil(lastOriginal.StartCycle)
	var activeCalls, fixedCalls int
	for _, event := range refill {
		f.r.NotNil(event.StartCycle)
		if *event.StartCycle >= active && event.Target <= active+width {
			activeCalls++
			continue
		}
		// Positioning for chunk 255 stops at the earlier fixed state.
		// Only one collection call then supplies the padded chunk.
		f.r.GreaterOrEqual(*event.StartCycle, *lastOriginal.StartCycle)
		f.r.LessOrEqual(*event.StartCycle, lastOriginal.Target)
		fixedCalls++
	}
	f.r.Positive(activeCalls)
	f.r.Equal(1, fixedCalls)
	f.r.Greater(collectionProcessTraceCount(f.proxy, t), before)
	first := f.rpc.hold(func(request publisherRPCRequest) bool {
		return request.Method == rpcSendRawTransaction && f.joinRPC(request)
	})
	t.Cleanup(first.release)
	hit.allow()
	gate.release()
	f.measurePendingStoredAction(f.rpc, first, f.child.address, f.child.closes())
	f.waitLocalChildJoin()
}

type firstJoinChunkRow struct {
	digest  string
	session string
}

func (f *firstStoredChildJoin) publicationRows() (string, []byte, map[int32]firstJoinChunkRow) {
	f.t.Helper()
	var header string
	var proof []byte
	err := f.conn.QueryRow(f.ctx, `
		SELECT to_jsonb(o)::text,p.payload
		FROM prt_child_opening o JOIN prt_child_join_proof p USING(application_id,epoch_index,base_cycle)
		WHERE (o.application_id,o.epoch_index,o.base_cycle)=($1,$2,$3::text::uint256)`, f.args...).Scan(&header, &proof)
	f.r.NoError(err)
	rows, err := f.conn.Query(f.ctx, `
		SELECT chunk_index,encode(sha256(periods || span_root::bytea || end_state_hash::bytea),'hex'),session::text
		FROM prt_child_period_chunk WHERE `+collectionChildWhere+" AND attempt=$4", append(f.args, f.attempt)...)
	f.r.NoError(err)
	defer rows.Close()
	chunks := make(map[int32]firstJoinChunkRow)
	for rows.Next() {
		var index int32
		var row firstJoinChunkRow
		f.r.NoError(rows.Scan(&index, &row.digest, &row.session))
		chunks[index] = row
	}
	f.r.NoError(rows.Err())
	return header, proof, chunks
}

// A sequence records the failed INSERT outside its transaction. The
// earlier chunk must be visible to this transaction and absent to the test.
func (f *firstStoredChildJoin) rejectLastChunkInsert() func() {
	f.t.Helper()
	_, err := f.conn.Exec(f.ctx, fmt.Sprintf(`
		CREATE SEQUENCE prt_test_fill_last_chunk;
		CREATE FUNCTION prt_test_reject_last_chunk() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.application_id = %d AND NEW.epoch_index = %d AND NEW.chunk_index = 255 THEN
				IF NOT EXISTS (
					SELECT FROM prt_child_period_chunk c
					WHERE (c.application_id,c.epoch_index,c.base_cycle,c.attempt,c.chunk_index) =
						(NEW.application_id,NEW.epoch_index,NEW.base_cycle,NEW.attempt,1)
				) THEN
					RAISE EXCEPTION 'fixture expected the earlier chunk in this transaction';
				END IF;
				PERFORM nextval('prt_test_fill_last_chunk');
				RAISE EXCEPTION 'fixture rejects the final fill INSERT' USING ERRCODE='55P03';
			END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER prt_test_reject_last_chunk BEFORE INSERT ON prt_child_period_chunk
			FOR EACH ROW EXECUTE FUNCTION prt_test_reject_last_chunk()
	`, f.app.ID, collectionEpoch))
	f.r.NoError(err)
	var released bool
	release := func() {
		if released {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, err := f.conn.Exec(ctx, `
			DROP TRIGGER prt_test_reject_last_chunk ON prt_child_period_chunk;
			DROP FUNCTION prt_test_reject_last_chunk();
			DROP SEQUENCE prt_test_fill_last_chunk`)
		f.r.NoError(err)
		released = true
	}
	f.t.Cleanup(release)
	return release
}

func TestPrtChildCollectionFirstJoinReportsWrongChunkAfterRestart(t *testing.T) {
	f := prepareFirstStoredChildJoin(t)
	wrong := f.corruptRow()
	readChunk := func() ([]byte, string) {
		var payload []byte
		var digest string
		f.r.NoError(f.conn.QueryRow(f.ctx, `
			SELECT periods,encode(sha256(periods || span_root::bytea || end_state_hash::bytea || uuid_send(session)),'hex')
			FROM prt_child_period_chunk WHERE `+collectionChildWhere+" AND attempt=$4 AND chunk_index=0",
			append(f.args, f.attempt)...).Scan(&payload, &digest))
		return payload, digest
	}
	payload, digest := readChunk()
	f.r.Equal(wrong, payload)
	trace := len(f.proxy.events(t))
	startedReplay := func(event collectionTraceEvent) bool { return event.Kind == childProxyStarted }
	requireDamagedRow := func() {
		current, currentDigest := readChunk()
		f.r.Equal(payload, current)
		f.r.Equal(digest, currentDigest)
		f.r.False(slices.ContainsFunc(f.proxy.events(t)[trace:], startedReplay), "withholding the join cannot start a replacement replay")
	}

	f.addError("prt_dispute_artifact_invalid", f.child.address, "", false)
	f.addError("prt_dispute_artifact_missing", f.child.address, "", false)
	start := f.rpc.recordCount()
	f.restart()
	f.eventuallyNoJoin(start, "prt_dispute_artifact_invalid", "observed_sha256="+digest)
	requireDamagedRow()

	pid := collectionProcess(t).Pid
	stopCollectionNode(t)
	f.proxy.requireProcessesExited(t)
	start, logStart := f.rpc.recordCount(), f.logOffset()
	f.restart()
	f.r.NotEqual(pid, collectionProcess(t).Pid)
	f.poll("a fresh PRT process refuses the unchanged chunk", 70*time.Second, func() (bool, error) {
		lines := f.scanLog(logStart, "prt_dispute_artifact_invalid", "observed_sha256="+digest,
			"base_cycle="+f.child.descriptor.BaseCycle.String())
		return len(lines) != 0, nil
	})
	f.requireNoJoinRPC(start)
	requireDamagedRow()

	gate := f.rpc.hold(func(request publisherRPCRequest) bool {
		return request.Method == rpcEstimateGas && f.joinRPC(request)
	})
	t.Cleanup(gate.release)
	f.runCollectionOperator("## Incorrect published chunk", digest, "", "chunk_index=0")
	hit := gate.next(f.ctx, t)
	replacement, _ := readChunk()
	expected := append([]byte(nil), wrong...)
	expected[common.HashLength] ^= 1
	f.r.Equal(expected, replacement)
	f.r.True(slices.ContainsFunc(f.proxy.events(t)[trace:], startedReplay),
		"the proxy detects the replay after the operator deletes the chunk")
	hit.allow()
	gate.release()
	f.waitLocalChildJoin()
}

func TestPrtDisputeStoreWrongJoinSiblingsBeforeJoin(t *testing.T) {
	f := prepareFirstStoredChildJoin(t)
	wrong := replaceJoinProofInFixture(f.t, f.conn, f.args)
	digest := fmt.Sprintf("%x", sha256.Sum256(wrong))
	f.addError("prt_dispute_artifact_invalid", f.child.address, "", false)
	f.addError("prt_dispute_artifact_missing", f.child.address, "", false)
	start := f.rpc.recordCount()
	f.restart()
	lines := f.eventuallyNoJoin(start, "prt_dispute_artifact_invalid", "observed_sha256="+digest)
	pattern := regexp.MustCompile("observed_collection_sha256=([0-9a-f]{64})")
	match := pattern.FindStringSubmatch(lines[len(lines)-1])
	f.r.Len(match, 2)
	stopCollectionNode(t)
	f.runCollectionOperator("## Incorrect siblings before join", digest, match[1])
	headers, chunks := f.countStored()
	f.r.Zero(headers)
	f.r.Zero(chunks)
	f.restart()
	f.waitLocalChildJoin()
}

func TestPrtDisputeStoreIgnoresWrongJoinSiblingsAfterJoin(t *testing.T) {
	endpoint := os.Getenv("CARTESI_BLOCKCHAIN_HTTP_ENDPOINT")
	require.NotEmpty(t, endpoint)
	rpc := newPublisherRPCProxy(t, endpoint)
	path := envOrDefault("CARTESI_TEST_REPORT_ECHO_DAPP_PATH", "applications/report-echo-dapp")
	f := newCollectionFixtureWithTemplate(t, 0, collectionProxyOptions{}, path, false, "CARTESI_BLOCKCHAIN_HTTP_ENDPOINT="+rpc.URL)
	f.joinLocal()
	conn, err := pgx.Connect(f.ctx, f.dsn)
	f.r.NoError(err)
	defer conn.Close(f.ctx)
	args := []any{f.app.ID, collectionEpoch, f.child.descriptor.BaseCycle.String()}
	wrong := replaceJoinProofInFixture(t, conn, args)
	mark := f.logOffset()
	peer, joined := f.joinEqual(f.child, f.actors[0], f.badState, f.badState)
	id := itournament.MatchId{CommitmentOne: f.local, CommitmentTwo: peer}
	f.waitNodeTx(f.child, "advanceMatch", &id, joined.BlockNumber.Uint64(), time.Minute)
	f.r.Empty(f.scanLog(mark, "prt_dispute_artifact_invalid", fmt.Sprintf("%x", sha256.Sum256(wrong))))

	// The owner has already joined. A later replay supplies another root
	// with the same final state, after the stored collection has gone.
	first := childCollectionOperator(f)
	original := f.local
	pid := collectionProcess(t).Pid
	const condition = "prt_child_second_join_refused"
	f.addError(condition, f.child.address, "", true)
	f.proxy.configure(t, collectionProxyOptions{AlterInterior: true})
	trace := len(f.proxy.events(t))
	from := f.head()
	rpcFrom, logFrom := rpc.recordCount(), f.logOffset()
	tag, err := conn.Exec(f.ctx, "DELETE FROM prt_child_attempt WHERE "+collectionChildWhere+" AND attempt=$4",
		append(args, first.attempt)...)
	f.r.NoError(err)
	f.r.EqualValues(1, tag.RowsAffected())
	var refusal string
	closeBlock := f.child.closes()
	closeField := fmt.Sprintf("join_close_block=%d", closeBlock)
	// The replay time depends on the runner. The child join window must
	// still be open when the node reports the refusal.
	err = pollUntil(f.ctx, collectionPoll, func() (bool, error) {
		head, err := f.client.BlockNumber(f.ctx)
		if err != nil {
			return false, err
		}
		if head >= closeBlock {
			return false, fmt.Errorf("child join window closed at block %d (head=%d)", closeBlock, head)
		}
		lines := f.scanLog(logFrom, condition, "prior_commitment="+original.Hex(), closeField)
		if len(lines) > 0 {
			refusal = lines[0]
		}
		return refusal != "", nil
	})
	f.r.NoError(err, "the signer refuses a second child join after an altered replay")
	root := regexp.MustCompile("computed_commitment=(0x[[:xdigit:]]{64})").FindStringSubmatch(refusal)
	f.r.Len(root, 2)
	f.r.NotEqual(original, common.HexToHash(root[1]))
	f.r.True(slices.ContainsFunc(collectionCalls(f.proxy.events(t)[trace:], childRPCFinished), func(attempt collectionTraceEvent) bool {
		return attempt.Altered
	}), "the chain check must examine a replay whose roots were altered")
	f.r.Equal(pid, collectionProcess(t).Pid)
	f.r.Less(f.head(), f.child.closes())
	headers, _ := f.countStored()
	f.r.Zero(headers, "a different local root does not authorize storing a new opening")
	childJoin := f.childJoinRPC()
	for _, record := range rpc.recordsSince(rpcFrom) {
		switch record.Method {
		case rpcEstimateGas, rpcCall, rpcSendRawTransaction:
			f.r.False(childJoin(record.publisherRPCRequest), "the other root cannot reach %s", record.Method)
		}
	}
	f.requireNoMove("joinTournament", nil, from)
}

func replaceJoinProofInFixture(t *testing.T, conn *pgx.Conn, args []any) []byte {
	t.Helper()
	tx, err := conn.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	var wrong []byte
	err = tx.QueryRow(t.Context(),
		"DELETE FROM prt_child_join_proof WHERE "+collectionChildWhere+" RETURNING payload", args...).Scan(&wrong)
	require.NoError(t, err)
	require.Len(t, wrong, 20*common.HashLength)
	wrong[0] ^= 1
	_, err = tx.Exec(t.Context(),
		"INSERT INTO prt_child_join_proof (application_id,epoch_index,base_cycle,payload) VALUES ($1,$2,$3::text::uint256,$4)",
		append(args, wrong)...)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
	return wrong
}

func collectionProcessTraceCount(proxy collectionProxy, t *testing.T) int {
	t.Helper()
	seen := make(map[int]bool)
	for _, event := range collectionCalls(proxy.events(t), "started") {
		seen[event.PID] = true
	}
	return len(seen)
}

func childCollectionOperator(f *collectionFixture) *firstStoredChildJoin {
	f.t.Helper()
	conn, err := pgx.Connect(f.ctx, f.dsn)
	f.r.NoError(err)
	f.t.Cleanup(func() { _ = conn.Close(f.ctx) })
	first := &firstStoredChildJoin{collectionFixture: f, conn: conn,
		args: []any{f.app.ID, collectionEpoch, f.child.descriptor.BaseCycle.String()}}
	f.r.NoError(conn.QueryRow(f.ctx,
		"SELECT attempt FROM prt_child_opening WHERE "+collectionChildWhere, first.args...).Scan(&first.attempt))
	return first
}

func (f *firstStoredChildJoin) childChunkDigest(index int) string {
	f.t.Helper()
	var digest string
	err := f.conn.QueryRow(f.ctx, `
		SELECT encode(sha256(periods || span_root::bytea || end_state_hash::bytea || uuid_send(session)),'hex')
		FROM prt_child_period_chunk WHERE `+collectionChildWhere+" AND attempt=$4 AND chunk_index=$5",
		append(f.args, f.attempt, index)...).Scan(&digest)
	f.r.NoError(err)
	return digest
}

func (f *firstStoredChildJoin) runCollectionOperator(heading, digest, collectionDigest string, vars ...string) {
	f.t.Helper()
	values := append([]string{
		fmt.Sprintf("app_id=%d", f.app.ID),
		"app_address=" + f.app.IApplicationAddress.Hex(),
		fmt.Sprintf("epoch_index=%d", collectionEpoch),
		"base_cycle=" + f.child.descriptor.BaseCycle.String(),
		fmt.Sprintf("attempt=%d", f.attempt),
		"observed_sha256=" + digest,
		"observed_collection_sha256=" + collectionDigest,
	}, vars...)
	saved, raw, err := f.executeDisputeStoreOperator(f.conn, heading, values...)
	f.r.NoError(err, "%s", raw)
	f.r.Contains(raw, "Committed exact guarded")
	f.r.Greater(len(bytes.Split(saved, []byte("\n"))), 2)
}

func (f *collectionFixture) executeDisputeStoreOperator(conn *pgx.Conn, heading string, values ...string) ([]byte, string, error) {
	f.t.Helper()
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "prt-dispute-store-operations.md"))
	f.r.NoError(err)
	_, section, found := strings.Cut("\n"+string(doc), "\n"+heading+"\n")
	f.r.True(found, "runbook section %q", heading)
	section, _, _ = strings.Cut(section, "\n## ")
	_, body, found := strings.Cut(section, "```sql\n")
	f.r.True(found, "runbook block %q", heading)
	statement, _, found := strings.Cut(body, "```")
	f.r.True(found)
	dir := f.t.TempDir()
	root, err := os.OpenRoot(dir)
	f.r.NoError(err)
	defer root.Close()
	const file, backup = "operator.sql", "backup.csv"
	f.r.NoError(root.WriteFile(file, []byte(statement), 0o600))
	var role string
	f.r.NoError(conn.QueryRow(f.ctx, "SELECT current_user").Scan(&role))
	const fixedArgs = 8
	args := make([]string, 0, fixedArgs+2*len(values))
	args = append(args, "-X", f.dsn, "-f", filepath.Join(dir, file),
		"-v", "operator_role="+role, "-v", "backup_file="+filepath.Join(dir, backup))
	for _, value := range values {
		args = append(args, "-v", value)
	}
	raw, err := exec.CommandContext(f.ctx, "psql", args...).CombinedOutput()
	if err != nil {
		return nil, string(raw), err
	}
	saved, err := root.ReadFile(backup)
	return saved, string(raw), err
}

func signedTournamentCall(request publisherRPCRequest, signer, to common.Address) []byte {
	var raw hexutil.Bytes
	var tx types.Transaction
	if request.Method != rpcSendRawTransaction || len(request.Params) == 0 || json.Unmarshal(request.Params[0], &raw) != nil ||
		tx.UnmarshalBinary(raw) != nil || tx.To() == nil || *tx.To() != to {
		return nil
	}
	sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), &tx)
	if err != nil || sender != signer {
		return nil
	}
	return tx.Data()
}
