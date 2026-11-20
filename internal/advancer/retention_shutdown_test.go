// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package advancer

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func (s *AdvancerSuite) TestRetentionCancellationLogging() {
	const (
		shutdown = "shutdown"
		deadline = "deadline"
	)
	for _, name := range []string{shutdown, deadline, "retention failure"} {
		s.Run(name, func() {
			env := s.setupOneApp()
			synctest.Test(s.T(), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if name == deadline {
					var finish context.CancelFunc
					ctx, finish = context.WithTimeout(ctx, time.Second)
					defer finish()
				}

				var logs bytes.Buffer
				env.service.Logger = slog.New(slog.NewTextHandler(&logs, nil))
				writer := enableSnapshotTest(env, 1)
				writer.release = func(int64) error {
					switch name {
					case shutdown:
						cancel()
						return errors.New("verify replacement: context canceled")
					case deadline:
						<-ctx.Done()
						return ctx.Err()
					default:
						return errors.New("read replacement catalog: I/O error")
					}
				}

				_, err := env.service.Tick(ctx)
				if name == shutdown {
					require.NotContains(t, logs.String(), "level=ERROR")
					require.NoError(t, err, "shutdown must also be quiet at the service tick")
				} else {
					require.Contains(t, logs.String(), "level=ERROR msg=\"Snapshot retention deferred\"")
				}
			})
		})
	}
}
