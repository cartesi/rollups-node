// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/cartesi/rollups-node/pkg/service"
	"github.com/stretchr/testify/require"
)

type automaticYieldTruncationWarning struct {
	Level          string  `json:"level"`
	Condition      string  `json:"condition"`
	Application    string  `json:"application"`
	Request        string  `json:"request"`
	DeclaredLength uint64  `json:"declared_length"`
	Limit          uint64  `json:"limit"`
	OutputCount    *uint64 `json:"output_count"`
	ReportCount    *uint64 `json:"report_count"`
	EpochIndex     *uint64 `json:"epoch_index"`
	InputIndex     *uint64 `json:"input_index"`
	Processed      *uint64 `json:"processed_inputs"`
	RequestID      string  `json:"request_id"`
}

func readAutomaticYieldTruncationWarnings(t *testing.T, output *bytes.Buffer) []automaticYieldTruncationWarning {
	t.Helper()
	decoder := json.NewDecoder(output)
	var warnings []automaticYieldTruncationWarning
	for {
		var entry automaticYieldTruncationWarning
		err := decoder.Decode(&entry)
		if errors.Is(err, io.EOF) {
			return warnings
		}
		require.NoError(t, err)
		if entry.Condition == truncatedAutomaticYieldCondition {
			warnings = append(warnings, entry)
		}
	}
}

func (s *MachineInstanceSuite) TestAdvanceLogsTruncatedAutomaticYields() {
	const capacity = 1 << 21
	for _, test := range []struct {
		name     string
		status   machine.CompletionStatus
		truncate bool
	}{
		{name: "accepted with truncation", status: machine.CompletionStatusAccepted, truncate: true},
		{name: "rejected with truncation", status: machine.CompletionStatusRejected, truncate: true},
		{name: "accepted without truncation", status: machine.CompletionStatusAccepted},
	} {
		s.Run(test.name, func() {
			_, fork, instance := s.setupAdvance()
			fork.CloseError = nil
			fork.CompletionStatusReturn = test.status
			if test.truncate {
				fork.AdvanceTruncatedYieldsReturn = machine.AutomaticYieldTruncation{
					MaxDeclaredLength: capacity + 17,
					OutputCount:       2,
					ReportCount:       1,
				}
			}
			var output bytes.Buffer
			instance.logger = slog.New(slog.NewJSONHandler(&output, nil)).With("application", "truncation-app")

			result, err := instance.Advance(s.T().Context(), []byte("input"), 12, 5, false)
			check := s.Require()
			check.NoError(err)
			check.Equal(fork.AdvanceReportsReturn, result.Reports)
			if test.status == machine.CompletionStatusAccepted {
				check.Equal(model.InputCompletionStatus_Accepted, result.Status)
				check.Equal(fork.AdvanceOutputsReturn, result.Outputs)
			} else {
				check.Equal(model.InputCompletionStatus_Rejected, result.Status)
				check.Empty(result.Outputs)
			}
			warnings := readAutomaticYieldTruncationWarnings(s.T(), &output)
			if test.truncate {
				check.Equal([]automaticYieldTruncationWarning{{
					Level: slog.LevelWarn.String(), Condition: truncatedAutomaticYieldCondition, Application: "truncation-app",
					Request: "advance", DeclaredLength: capacity + 17, Limit: capacity,
					OutputCount: new(uint64(2)), ReportCount: new(uint64(1)), EpochIndex: new(uint64(12)), InputIndex: new(uint64(5)),
				}}, warnings)
			} else {
				check.Empty(warnings)
			}
		})
	}
}

func (s *MachineInstanceSuite) TestInspectLogsTruncatedAutomaticYields() {
	const capacity = 1 << 21
	const requestID = "automatic-yield"
	for _, test := range []struct {
		name       string
		truncated  bool
		inspectErr error
	}{
		{name: "completed with truncation", truncated: true},
		{name: "partial with truncation", truncated: true, inspectErr: errors.New("inspect stopped")},
		{name: "completed without truncation"},
	} {
		s.Run(test.name, func() {
			_, fork, instance := s.setupInspect()
			fork.InspectError = test.inspectErr
			if test.truncated {
				fork.InspectResponseReturn.TruncatedAutomaticYields = machine.AutomaticYieldTruncation{
					MaxDeclaredLength: capacity + 1,
					ReportCount:       1,
				}
			}
			var output bytes.Buffer
			instance.logger = slog.New(slog.NewJSONHandler(&output, nil)).With("application", "truncation-app")
			req := httptest.NewRequestWithContext(s.T().Context(), http.MethodPost, "/inspect", nil)
			req.Header.Set("X-Request-ID", requestID)
			service.RequestIDMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				check := s.Require()
				result, err := instance.Inspect(r.Context(), []byte("query"))
				check.NoError(err)
				check.ErrorIs(result.Error, test.inspectErr)
				check.Equal(fork.InspectResponseReturn.Reports, result.Reports)
				check.Equal(uint64(55), result.ProcessedInputs)
				if test.inspectErr != nil {
					check.Equal(machine.CompletionStatusUnknown, result.Status)
				} else {
					check.Equal(machine.CompletionStatusAccepted, result.Status)
				}
			})).ServeHTTP(httptest.NewRecorder(), req)

			warnings := readAutomaticYieldTruncationWarnings(s.T(), &output)
			if test.truncated {
				s.Require().Equal([]automaticYieldTruncationWarning{{
					Level: slog.LevelWarn.String(), Condition: truncatedAutomaticYieldCondition, Application: "truncation-app",
					Request: "inspect", DeclaredLength: capacity + 1, Limit: capacity,
					OutputCount: new(uint64(0)), ReportCount: new(uint64(1)), Processed: new(uint64(55)), RequestID: requestID,
				}}, warnings)
			} else {
				s.Require().Empty(warnings)
			}
		})
	}
}
