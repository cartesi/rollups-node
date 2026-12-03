// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestSnapshotStartupCancellationLogging(t *testing.T) {
	const (
		shutdown = "shutdown"
		deadline = "deadline"
	)
	for _, name := range []string{shutdown, deadline, "verification failure"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if name == deadline {
					var finish context.CancelFunc
					ctx, finish = context.WithTimeout(ctx, time.Second)
					defer finish()
				}
				app := &model.Application{ID: 1, Name: "startup", Status: model.ApplicationStatus_OK}
				repo := &MockMachineRepository{}
				repo.On("ListApplications", mock.Anything, mock.Anything, mock.Anything, false).
					Return([]*model.Application{app}, uint64(1), nil).Twice()

				var logs bytes.Buffer
				factory := &MockMachineInstanceFactory{}
				m := NewMachineManager(repo, captureLogger(&logs), true, 1, WithInstanceFactory(factory),
					WithBoundaryLoader(testBoundaryLoader(func() (machine.Machine, uint64, error) {
						switch name {
						case shutdown:
							cancel()
							return nil, 0, errors.New("could not load the machine: context canceled")
						case deadline:
							<-ctx.Done()
							return nil, 0, ctx.Err()
						default:
							return nil, 0, errors.New("could not verify the stored hash tree")
						}
					})))
				defer m.Close()

				err := m.UpdateMachines(ctx, nil)
				const message = "Snapshot load deferred application startup"
				if name == shutdown {
					require.NotContains(t, logs.String(), "level=ERROR")
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.Contains(t, logs.String(), "level=ERROR msg=\""+message+"\"")
				}
				require.Zero(t, factory.TemplateCalls)
				require.False(t, m.HasMachine(app.ID))
				repo.AssertExpectations(t)
			})
		})
	}
}
