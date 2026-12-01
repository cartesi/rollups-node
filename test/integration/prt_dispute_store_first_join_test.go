// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/jackc/pgx/v5"
)

const collectionChildWhere = "application_id=$1 AND epoch_index=$2 AND base_cycle=$3::text::uint256"

const (
	rpcCall               = "eth_call"
	rpcEstimateGas        = "eth_estimateGas"
	rpcSendRawTransaction = "eth_sendRawTransaction"
)

type firstStoredChildJoin struct {
	*collectionFixture
	conn    *pgx.Conn
	args    []any
	attempt int32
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
