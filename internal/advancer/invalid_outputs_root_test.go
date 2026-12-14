// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package advancer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/cartesi/rollups-node/internal/model"
)

func (s *AdvancerSuite) TestWrongDeclaredLengthDoesNotStopAdvances() {
	env := s.setupOneApp()
	var logs bytes.Buffer
	env.service.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	malformed := randomAdvanceResult(0)
	malformed.HtifTohostDataBlock[16] = 31
	next := randomAdvanceResult(1)
	app := env.app.Application
	app.Status = model.ApplicationStatus_OK

	processed, _, err := env.service.processInputs(s.T().Context(), app, []*model.Input{
		newInput(app.ID, 0, 0, marshal(malformed)),
		newInput(app.ID, 0, 1, marshal(next)),
	})
	s.Require().NoError(err)
	s.Equal(uint64(2), processed)
	s.Require().Len(env.repo.StoredResults, 2)
	s.Equal(model.InputCompletionStatus_Accepted, env.repo.StoredResults[0].Status)
	s.Equal(malformed.StateProof, env.repo.StoredResults[0].StateProof)
	s.Equal(malformed.Outputs, env.repo.StoredResults[0].Outputs)
	s.Equal(malformed.Reports, env.repo.StoredResults[0].Reports)
	s.Equal(model.InputCompletionStatus_Accepted, env.repo.StoredResults[1].Status)
	s.Equal(model.ApplicationStatus_OK, app.Status)
	s.Zero(env.repo.ApplicationStatusUpdates)
	var warnings []map[string]any
	decoder := json.NewDecoder(&logs)
	for decoder.More() {
		var record map[string]any
		s.Require().NoError(decoder.Decode(&record))
		s.NotContains(record["msg"], "PRT protection stopped")
		if record["condition"] == "outputs_root_length" {
			warnings = append(warnings, record)
		}
	}
	s.Require().Len(warnings, 1)
	s.Equal("WARN", warnings[0]["level"])
	s.Equal(float64(0), warnings[0]["epoch_index"])
	s.Equal(float64(0), warnings[0]["input_index"])
	s.Equal(float64(31), warnings[0]["declared_length"])
	s.Equal(float64(32), warnings[0]["expected_length"])
}

func (s *AdvancerSuite) TestTerminalResultStoreFailureStopsService() {
	env := s.setupOneApp()
	terminal := randomAdvanceResult(0)
	terminal.Status = model.InputCompletionStatus_MachineHalted
	terminal.Outputs = nil
	terminal.Reports = [][]byte{[]byte("halt report")}
	pending := newInput(env.app.Application.ID, 0, 0, marshal(terminal))
	env.repo.StoreAdvanceError = errors.New("terminal result write failed")

	_, _, err := env.service.processInputs(context.Background(), env.app.Application, []*model.Input{
		pending,
		newInput(env.app.Application.ID, 0, 1, []byte("must not execute")),
	})
	s.Require().ErrorIs(err, env.repo.StoreAdvanceError)
	s.Require().NotNil(env.supervisor.FatalError.Load())
	s.ErrorIs(*env.supervisor.FatalError.Load(), env.repo.StoreAdvanceError)
	s.True(env.supervisor.StopCalled.Load())
	s.Empty(env.repo.StoredResults)
	s.Zero(env.repo.ApplicationStatusUpdates, "do not record a terminal status without its input evidence")
}
