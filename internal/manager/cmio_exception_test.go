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

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/cartesi/rollups-node/pkg/service"
)

func (s *MachineInstanceSuite) TestTruncatedExceptionWarning() {
	const (
		bufferCapacity = 1 << 21
		declared       = bufferCapacity + 1
	)
	payload := make([]byte, bufferCapacity)
	payload[0], payload[bufferCapacity-1] = 0xff, 0x11
	wantPayload := bytes.Clone(payload)
	type warning struct {
		Level          string  `json:"level"`
		Condition      string  `json:"condition"`
		Application    string  `json:"application"`
		Request        string  `json:"request"`
		DeclaredLength uint64  `json:"declared_length"`
		Limit          int     `json:"limit"`
		EpochIndex     *uint64 `json:"epoch_index"`
		InputIndex     *uint64 `json:"input_index"`
		Processed      *uint64 `json:"processed_inputs"`
		RequestID      string  `json:"request_id"`
	}
	logger := func(output *bytes.Buffer) *slog.Logger {
		return slog.New(slog.NewJSONHandler(output, nil)).With("application", "exception-app")
	}
	assertWarning := func(output *bytes.Buffer, want warning) {
		decoder := json.NewDecoder(output)
		var found []warning
		for {
			var entry warning
			err := decoder.Decode(&entry)
			if errors.Is(err, io.EOF) {
				break
			}
			s.Require().NoError(err)
			if entry.Condition == truncatedExceptionCondition {
				found = append(found, entry)
			}
		}
		s.Require().Equal([]warning{want}, found)
	}
	s.Run("advance", func() {
		_, fork, instance := s.setupAdvance()
		fork.CloseError = nil
		fork.CompletionStatusReturn = machine.CompletionStatusException
		fork.ExceptionDataReturn = payload
		fork.ExceptionDataDeclaredLength = declared
		fork.setExceptionAdvanceProof()
		var output bytes.Buffer
		instance.logger = logger(&output)

		result, err := instance.Advance(s.T().Context(), []byte("input"), 12, 5, false)
		s.Require().NoError(err)
		s.Require().Equal(model.InputCompletionStatus_Exception, result.Status)
		s.Require().Equal(wantPayload, result.ExceptionData)
		assertWarning(&output, warning{
			Level: "WARN", Condition: "cmio_exception_truncated", Application: "exception-app",
			Request: "advance", DeclaredLength: declared, Limit: bufferCapacity, EpochIndex: new(uint64(12)),
			InputIndex: new(uint64(5)),
		})
	})
	s.Run("inspect", func() {
		_, fork, instance := s.setupInspect()
		fork.InspectResponseReturn.Status = machine.CompletionStatusException
		fork.InspectResponseReturn.ExceptionData = payload
		fork.InspectResponseReturn.ExceptionDataDeclaredLength = declared
		var output bytes.Buffer
		instance.logger = logger(&output)

		const requestID = "manual-exception"
		req := httptest.NewRequestWithContext(s.T().Context(), http.MethodPost, "/inspect", nil)
		req.Header.Set("X-Request-ID", requestID)
		service.RequestIDMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			result, err := instance.Inspect(r.Context(), []byte("query"))
			s.Require().NoError(err)
			s.Require().NoError(result.Error)
			s.Require().Equal(machine.CompletionStatusException, result.Status)
			s.Require().Equal(wantPayload, result.ExceptionData)
		})).ServeHTTP(httptest.NewRecorder(), req)

		assertWarning(&output, warning{
			Level: "WARN", Condition: "cmio_exception_truncated", Application: "exception-app",
			Request: "inspect", DeclaredLength: declared, Limit: bufferCapacity, Processed: new(uint64(55)), RequestID: requestID,
		})
	})
}
