// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"io"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const largestRootSampleBytes = 1 << 20

type rootSampleUploadGate struct {
	io.Writer
	ctx     context.Context
	started chan<- struct{}
	resume  <-chan struct{}
}

func (w rootSampleUploadGate) Write(p []byte) (int, error) {
	if len(p) < largestRootSampleBytes {
		return w.Writer.Write(p)
	}

	// Forward part of the Bind and withhold the rest. PostgreSQL cannot
	// execute the statement until it receives the complete parameter.
	const prefix = 32 << 10
	sent, err := w.Writer.Write(p[:prefix])
	if err != nil {
		return sent, err
	}
	if sent != prefix {
		return sent, io.ErrShortWrite
	}
	close(w.started)
	select {
	case <-w.resume:
		n, err := w.Writer.Write(p[sent:])
		return sent + n, err
	case <-w.ctx.Done():
		return sent, w.ctx.Err()
	}
}

// The gate forwards 32 KiB of the 1 MiB Bind and holds the rest. While the
// payload is incomplete, an independent NOWAIT lock on the epoch must succeed.
// After release the writer inserts, returns the same digest and commits, and a
// reread gives the same bytes.
func TestStoreRootSampleDoesNotLockEpochDuringUpload(t *testing.T) {
	r, _, key := newRootSampleFixture(t, 29)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	payload := make([]byte, largestRootSampleBytes)
	_, err := rand.Read(payload)
	require.NoError(t, err)
	started, resume := make(chan struct{}), make(chan struct{})
	writer, _ := childProgressParticipant(ctx, t, r, func(config *pgxpool.Config) {
		buildFrontend := config.ConnConfig.BuildFrontend
		config.ConnConfig.BuildFrontend = func(reader io.Reader, writer io.Writer) *pgproto3.Frontend {
			return buildFrontend(reader, rootSampleUploadGate{Writer: writer, ctx: ctx, started: started, resume: resume})
		}
	})

	type putResult struct {
		receipt repository.DisputeArtifactReceipt
		err     error
	}
	done := make(chan putResult, 1)
	go func() {
		receipt, err := writer.StoreRootSample(ctx, key, payload)
		done <- putResult{receipt: receipt, err: err}
	}()
	select {
	case <-started:
	case put := <-done:
		t.Fatalf("the put finished before the payload reached the wire gate: %v", put.err)
	case <-ctx.Done():
		t.Fatal("the payload did not reach the wire gate")
	}

	const independentLock = "SELECT 1 FROM epoch WHERE application_id=$1 AND index=$2::text::uint64 FOR UPDATE NOWAIT"
	var exists int
	lockErr := r.db.QueryRow(ctx, independentLock, key.ApplicationID, unsignedText(key.EpochIndex)).Scan(&exists)
	close(resume)

	var put putResult
	select {
	case put = <-done:
	case <-ctx.Done():
		t.Fatal("the root sample put did not complete")
	}
	require.NoError(t, lockErr, "the independent writer must obtain the epoch lock while the source payload is still incomplete")
	require.Equal(t, 1, exists)
	require.NoError(t, put.err)
	require.Equal(t, repository.DisputeArtifactReceipt{Digest: sha256.Sum256(payload), Inserted: true}, put.receipt)
	stored, err := r.GetRootSample(ctx, key)
	require.NoError(t, err)
	require.True(t, bytes.Equal(payload, stored), "the committed payload must equal the transmitted bytes")
}
