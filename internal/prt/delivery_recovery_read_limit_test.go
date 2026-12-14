// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

type recoveryReadLimitPort struct {
	prtRepository
	root  func(context.Context) error
	child func(context.Context) error
}

func (p *recoveryReadLimitPort) GetLastNonOpenEpochIndex(ctx context.Context, _ string) (*uint64, error) {
	return nil, p.root(ctx)
}

func (p *recoveryReadLimitPort) ListRecoverableChildBonds(
	ctx context.Context, _ int64, _ common.Address, _ *common.Address, _ uint64,
) ([]repository.ChildBondRecoveryCandidate, error) {
	return nil, p.child(ctx)
}

func TestOrdinaryBondRecoveryWarnsOnlyOnItsOwnReadLimit(t *testing.T) {
	providerFailure := errors.New("provider transport failed")
	for _, test := range []struct {
		name       string
		wait       bool
		parent     bool
		postSign   bool
		wantCutoff bool
		wantWarn   bool
		reply      error
	}{
		{name: "own cutoff", wait: true, wantCutoff: true, wantWarn: true, reply: context.Canceled},
		{name: "caller cancellation", wait: true, parent: true, reply: context.Canceled},
		{name: "upstream deadline", reply: context.DeadlineExceeded},
		{name: "upstream cancellation", reply: context.Canceled},
		{name: "upstream wait", reply: txsender.ErrInconclusive},
		{name: "independent failure on cutoff", wait: true, wantCutoff: true, reply: errors.Join(context.Canceled, providerFailure)},
		{name: "wait on cutoff", wait: true, wantCutoff: true, reply: txsender.ErrInconclusive},
		{name: "empty on cutoff", wait: true, wantCutoff: true},
		{name: "post sign inventory", wait: true, postSign: true, wantCutoff: true, reply: context.Canceled},
	} {
		for _, read := range []struct {
			name  string
			child bool
		}{{name: "root recovery"}, {name: "child recovery", child: true}} {
			t.Run(read.name+"/"+test.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := newDeliveryFixture(t)
					f.d.pollInterval = time.Hour
					f.d.disputeReadTimeout = time.Second
					var logs bytes.Buffer
					f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
					facts := f.chainRef(100)
					var reads int
					readFromRepository := func(ctx context.Context) error {
						reads++
						if test.wait {
							<-ctx.Done()
							cause := errDisputeReadLimit
							if test.parent {
								cause = context.Canceled
							}
							require.ErrorIs(t, context.Cause(ctx), cause)
						} else {
							require.NoError(t, ctx.Err())
						}
						return test.reply
					}
					port := &recoveryReadLimitPort{prtRepository: f.repo, root: readFromRepository}
					f.d.repository = port
					if read.child {
						port.root = func(context.Context) error { return nil }
						port.child = readFromRepository
						f.d.disputeBonds = port
					}

					plan := func() {
						ctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						if test.parent {
							timer := time.AfterFunc(100*time.Millisecond, cancel)
							defer timer.Stop()
						}
						if test.postSign {
							ctx = context.WithValue(ctx, sentryInventoryKey{}, newSentryInventory(f.block, facts, true))
						}
						started := time.Now()
						result := f.d.planOrdinaryApplication(ctx, f.app, recoverBond, f.block, facts)
						require.Nil(t, result.call)
						require.Nil(t, result.child)
						require.Equal(t, test.wantCutoff, result.cutoff)
						err := result.err
						if read.child {
							err = result.childErr
						}
						require.Equal(t, test.reply, err, "the warning cannot change the planner's return")
						if test.wantCutoff {
							require.Equal(t, time.Second, time.Since(started))
						}
					}

					if test.wantWarn {
						// A recent operational error cannot suppress the read-limit warning.
						f.d.warnPlanningPause(f.app, recoverBond, f.block, providerFailure)
						require.Contains(t, logs.String(), "PRT application action could not be planned")
					}
					plan()
					const warning = "PRT could not verify a live dispute path"
					if !test.wantWarn {
						require.Equal(t, 1, reads)
						require.NotContains(t, logs.String(), warning)
						return
					}
					require.Equal(t, 1, strings.Count(logs.String(), warning))
					// The planning WARN above also has an action field. Check the fields of the cutoff record.
					all := logs.String()
					at := strings.Index(all, warning)
					line, _, _ := strings.Cut(all[strings.LastIndex(all[:at], "\n")+1:], "\n")
					require.Contains(t, line, "level=WARN")
					require.Contains(t, line, "condition=prt_tournament_evidence_incomplete")
					require.Contains(t, line, "cause=path_timeout")
					require.Contains(t, line, "action=\"recover bond\"")
					require.Contains(t, line, "clock_available=false")
					plan()
					require.Equal(t, 1, strings.Count(logs.String(), warning), "the next cutoff is within the same warning interval")
					// The first WARN came at 1 s. This cutoff ends 1 ms before 30 s after it.
					time.Sleep(28*time.Second - time.Millisecond)
					plan()
					require.Equal(t, 1, strings.Count(logs.String(), warning), "the warning interval is 30 seconds")
					plan()
					require.Equal(t, 4, reads)
					require.Equal(t, 2, strings.Count(logs.String(), warning), "the warning is due again after 30 seconds")
				})
			})
		}
	}
}
