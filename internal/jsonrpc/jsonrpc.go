// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package jsonrpc

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"reflect"
	"runtime/debug"
	"unicode/utf8"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/evmreader"
	"github.com/cartesi/rollups-node/internal/jsonrpc/api"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/version"
	"github.com/cartesi/rollups-node/pkg/service"
)

//go:embed jsonrpc-discover.json
var discoverSpec embed.FS

const (
	// Maximum allowed body size (1 MB).
	MAX_BODY_SIZE = 1 << 20 //nolint: revive
	// Serialization budget for a single response or all batch entries (10 MiB).
	MAX_RESPONSE_SIZE = 10 << 20 //nolint: revive
	// Budget for estimated Go row size (5 MiB). A list can exceed this budget
	// even when its encoded response would fit in MAX_RESPONSE_SIZE.
	MAX_LIST_RESP_SIZE = MAX_RESPONSE_SIZE / 2
	// Maximum amount of request in a batch (100)
	MAX_BATCH_SIZE = 100 //nolint: revive
	// Maximum amount of items to list (10,000).
	LIST_ITEM_LIMIT = 2000 //nolint: revive
	// Default amount f item on a list (50)
	LIST_ITEM_DEFAULT = 50 //nolint: revive
	// Maximum number of bytes from an RPC method included in a log record.
	MAX_LOGGED_METHOD_LEN = 64 //nolint: revive
)

const (
	// JSON-RPC  Standard Error Codes (https://json-rpc.dev/docs/reference/error-codes)
	JSONRPC_PARSE_ERROR      int = -32700 //nolint: revive
	JSONRPC_INVALID_REQUEST  int = -32600 //nolint: revive
	JSONRPC_METHOD_NOT_FOUND int = -32601 //nolint: revive
	JSONRPC_INVALID_PARAMS   int = -32602 //nolint: revive
	JSONRPC_INTERNAL_ERROR   int = -32603 //nolint: revive
	JSONRPC_INVALID_BATCH    int = -32040 //nolint: revive
	JSONRPC_TIMEOUT_ERROR    int = -32070 //nolint: revive

	// Resource not found: the requested resource does not exist in the method's
	// scope. For application-scoped methods, this means the application exists
	// but the requested entity does not; unknown applications use
	// JSONRPC_APPLICATION_NOT_FOUND. For forward-looking keys, this can be the
	// "not created yet" signal and may be safe to poll depending on the method.
	JSONRPC_RESOURCE_NOT_FOUND int = -31001 //nolint: revive
	// Application not found: the application identifier itself is unknown to
	// this node. A configuration error that will not resolve by retrying.
	JSONRPC_APPLICATION_NOT_FOUND int = -31002 //nolint: revive
	// Response size limit exceeded: the buffered-response budget was not enough
	// for a single response or all responses in a batch.
	JSONRPC_RESPONSE_SIZE_LIMIT_EXCEEDED int = -31003 //nolint: revive
	// Batch list item limit exceeded: the cumulative effective list limits in a
	// batch exceed the work budget allowed to one HTTP request.
	JSONRPC_BATCH_LIST_ITEM_LIMIT_EXCEEDED int = -31004 //nolint: revive
)

type rpcHandler = func(*Service, *http.Request, RPCRequest) (any, error)
type dispatchTable = map[string]rpcHandler

func cloneDispatchTable(source dispatchTable) dispatchTable {
	clone := make(dispatchTable, len(source))
	for method, handler := range source {
		clone[method] = handler
	}
	return clone
}

var jsonrpcHandlers = dispatchTable{
	"rpc.discover":                            handleDiscover,
	"cartesi_listApplications":                handleListApplications,
	"cartesi_getApplication":                  handleGetApplication,
	"cartesi_listEpochs":                      handleListEpochs,
	"cartesi_getEpoch":                        handleGetEpoch,
	"cartesi_getEpochByVirtualIndex":          handleGetEpochByVirtualIndex,
	"cartesi_getLastAcceptedEpochIndex":       handleGetLastAcceptedEpochIndex,
	"cartesi_listInputs":                      handleListInputs,
	"cartesi_getInput":                        handleGetInput,
	"cartesi_getProcessedInputCount":          handleGetProcessedInputCount,
	"cartesi_getExecutedOutputCount":          handleGetExecutedOutputCount,
	"cartesi_getPendingExecutableOutputCount": handleGetPendingExecutableOutputCount,
	"cartesi_listOutputs":                     handleListOutputs,
	"cartesi_getOutput":                       handleGetOutput,
	"cartesi_listReports":                     handleListReports,
	"cartesi_getReport":                       handleGetReport,
	"cartesi_listWithdrawals":                 handleListWithdrawals,
	"cartesi_getWithdrawal":                   handleGetWithdrawal,
	"cartesi_listTournaments":                 handleListTournaments,
	"cartesi_getTournament":                   handleGetTournament,
	"cartesi_listCommitments":                 handleListCommitments,
	"cartesi_getCommitment":                   handleGetCommitment,
	"cartesi_listMatches":                     handleListMatches,
	"cartesi_getMatch":                        handleGetMatch,
	"cartesi_listMatchAdvances":               handleListMatchAdvances,
	"cartesi_getMatchAdvance":                 handleGetMatchAdvance,
	"cartesi_listBondEvents":                  handleListBondEvents,
	"cartesi_getBondEvent":                    handleGetBondEvent,
	"cartesi_listStandingChanges":             handleListStandingChanges,
	"cartesi_getStandingChange":               handleGetStandingChange,
	"cartesi_getNodeInfo":                     handleGetNodeInfo,
	"cartesi_getChainId":                      handleGetChainID,
	"cartesi_getNodeVersion":                  handleGetNodeVersion,
}

var listParamsTypes = map[string]reflect.Type{
	"cartesi_listApplications":    reflect.TypeOf(api.ListApplicationsParams{}),
	"cartesi_listEpochs":          reflect.TypeOf(api.ListEpochsParams{}),
	"cartesi_listInputs":          reflect.TypeOf(api.ListInputsParams{}),
	"cartesi_listOutputs":         reflect.TypeOf(api.ListOutputsParams{}),
	"cartesi_listReports":         reflect.TypeOf(api.ListReportsParams{}),
	"cartesi_listWithdrawals":     reflect.TypeOf(api.ListWithdrawalsParams{}),
	"cartesi_listTournaments":     reflect.TypeOf(api.ListTournamentsParams{}),
	"cartesi_listCommitments":     reflect.TypeOf(api.ListCommitmentsParams{}),
	"cartesi_listMatches":         reflect.TypeOf(api.ListMatchesParams{}),
	"cartesi_listMatchAdvances":   reflect.TypeOf(api.ListMatchAdvancesParams{}),
	"cartesi_listBondEvents":      reflect.TypeOf(api.ListBondEventsParams{}),
	"cartesi_listStandingChanges": reflect.TypeOf(api.ListStandingChangesParams{}),
}

func truncatedMethod(method string) string {
	if len(method) <= MAX_LOGGED_METHOD_LEN {
		return method
	}
	method = method[:MAX_LOGGED_METHOD_LEN]
	for !utf8.ValidString(method) {
		method = method[:len(method)-1]
	}
	return method + "…(truncated)"
}

// batchExceedsListItemLimit reports whether the sum of the effective limits of
// valid list entries exceeds the amount of row-fetch work allowed to one HTTP
// request. It performs no handler or repository work.
//
// Entries that cannot be decoded are left for normal dispatch, which returns
// their appropriate JSON-RPC error without accessing the repository. Each
// decodable limit is normalized exactly as it is by the list handlers: zero
// selects the default and values above the per-list maximum are capped.
func batchExceedsListItemLimit(requests []json.RawMessage) bool {
	var total uint64
	for _, rawRequest := range requests {
		var request RPCRequest
		if err := json.Unmarshal(rawRequest, &request); err != nil || request.JSONRPC != "2.0" {
			continue
		}

		paramsType, ok := listParamsTypes[request.Method]
		if !ok {
			continue
		}
		params := reflect.New(paramsType)
		if err := api.UnmarshalParams(request.Params, params.Interface()); err != nil {
			continue
		}

		limitField := params.Elem().FieldByName("Limit")
		if !limitField.IsValid() || limitField.Kind() != reflect.Uint64 {
			return true
		}
		limit := limitField.Uint()
		switch {
		case limit == 0:
			limit = LIST_ITEM_DEFAULT
		case limit > LIST_ITEM_LIMIT:
			limit = LIST_ITEM_LIMIT
		}
		total += limit
		if total > LIST_ITEM_LIMIT {
			return true
		}
	}
	return false
}

// -----------------------------------------------------------------------------
// Dispatching JSON‑RPC methods
// -----------------------------------------------------------------------------

// requestLogger keeps request attributes local to this log call.
func (s *Service) requestLogger(ctx context.Context) *slog.Logger {
	return s.Logger.With("request_id", service.RequestIDFromContext(ctx))
}

func (s *Service) handleWriteResponse(ctx context.Context, err error) bool {
	if err == nil {
		return true
	}
	s.requestLogger(ctx).Warn("failed writing response", "error", err)
	return false
}

func (s *Service) writeByte(ctx context.Context, w http.ResponseWriter, c byte) bool {
	_, err := w.Write([]byte{c})
	return s.handleWriteResponse(ctx, err)
}

// writeRPCError sends a generic error response for internal errors.
func (s *Service) writeRPCError(
	ctx context.Context, w http.ResponseWriter, id json.RawMessage, code int, message string,
) bool {
	err := writeRPCError(w, id, code, message)
	return s.handleWriteResponse(ctx, err)
}

func (s *Service) repositoryError(ctx context.Context, message string, err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, repository.ErrPageTooLarge) {
		return err
	}
	s.requestLogger(ctx).Error(message, "err", err)
	return newRPCError(JSONRPC_INTERNAL_ERROR, "Internal server error")
}

func (s *Service) handleRequest(w io.Writer, r *http.Request, req RPCRequest) error {
	if !validRPCID(req.ID) {
		return writeRPCError(w, nil, JSONRPC_INVALID_REQUEST, "Invalid request ID")
	}
	if req.JSONRPC != "2.0" {
		return writeRPCError(w, req.ID, JSONRPC_INVALID_REQUEST, "Unsupported JSON-RPC version")
	}
	if req.Method == "" {
		return writeRPCError(w, req.ID, JSONRPC_INVALID_REQUEST, "Invalid Request")
	}
	fn, ok := s.handlers[req.Method]
	if !ok {
		s.requestLogger(r.Context()).Debug("RPC method not found", "method", truncatedMethod(req.Method))
		return writeRPCError(w, req.ID, JSONRPC_METHOD_NOT_FOUND, "Method not found")
	}
	result, err := fn(s, r, req)
	if err == nil {
		return writeRPCResult(w, req.ID, result)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, repository.ErrPageTooLarge) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) && errors.Is(r.Context().Err(), context.DeadlineExceeded) {
		s.requestLogger(r.Context()).Warn("RPC method dispatch timeout", "method", truncatedMethod(req.Method))
		return writeRPCError(w, req.ID, JSONRPC_TIMEOUT_ERROR, "Request timed out")
	}

	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		// RPC errors describe expected client-facing failures. Do not log them at
		// error level; unexpected failures are logged below before being hidden.
		return writeRPCError(w, req.ID, rpcErr.Code, rpcErr.Message)
	}

	s.requestLogger(r.Context()).Error("RPC method failed", "method", truncatedMethod(req.Method), "error", err)
	return writeRPCError(w, req.ID, JSONRPC_INTERNAL_ERROR, "Internal server error")
}

func validRPCID(id json.RawMessage) bool {
	id = bytes.TrimSpace(id)
	if len(id) == 0 || bytes.Equal(id, []byte("null")) {
		return true
	}
	if id[0] == '"' {
		var value string
		return json.Unmarshal(id, &value) == nil
	}
	if (id[0] >= '0' && id[0] <= '9') || id[0] == '-' {
		var number json.Number
		return json.Unmarshal(id, &number) == nil
	}
	return false
}

func (s *Service) dispatchOneRequest(
	w http.ResponseWriter,
	r *http.Request,
	req RPCRequest,
	budgetResp *budgetWriter,
) (responded bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if recovered == http.ErrAbortHandler {
				panic(recovered)
			}
			s.requestLogger(r.Context()).Error("RPC method panic",
				"method", truncatedMethod(req.Method),
				"panic", recovered,
				"stack", string(debug.Stack()),
			)
			responded = s.writeRPCError(r.Context(), w, req.ID, JSONRPC_INTERNAL_ERROR, "Internal server error")
		}
	}()

	buffer := budgetResp.NewLimitedWriter()
	if buffer == nil {
		return s.writeRPCError(r.Context(), w, req.ID, JSONRPC_RESPONSE_SIZE_LIMIT_EXCEEDED, "Response size limit exceeded")
	}
	err := s.handleRequest(buffer, r, req)
	switch {
	case err == nil:
		return s.handleWriteResponse(r.Context(), buffer.Flush())
	case errors.Is(err, context.Canceled):
		return false
	case errors.Is(err, repository.ErrPageTooLarge):
		budgetResp.closed = true // avoid further writes to the response
		fallthrough
	case errors.Is(err, io.ErrShortBuffer):
		return s.writeRPCError(r.Context(), w, req.ID, JSONRPC_RESPONSE_SIZE_LIMIT_EXCEEDED, "Response size limit exceeded")
	default:
		s.requestLogger(r.Context()).Error("RPC method response encode failed", "method", truncatedMethod(req.Method), "error", err)
		return s.writeRPCError(r.Context(), w, req.ID, JSONRPC_INTERNAL_ERROR, "Internal server error")
	}
}

func (s *Service) handleRPC(w http.ResponseWriter, r *http.Request) {
	if s.dispatchTimeout > 0 {
		ctx, cancel := context.WithTimeout(r.Context(), s.dispatchTimeout)
		defer cancel()
		r = r.WithContext(ctx)
	}

	// Limit request body size and ensure it is closed.
	r.Body = http.MaxBytesReader(w, r.Body, MAX_BODY_SIZE)
	defer r.Body.Close()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "Payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}

	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		http.Error(w, "Empty request body", http.StatusBadRequest)
		return
	}

	budgetResp := newBudgetWriter(w, MAX_RESPONSE_SIZE)
	w.Header().Set("Content-Type", "application/json")

	switch body[0] {
	case '{':
		var req RPCRequest
		if err := json.Unmarshal(body, &req); err != nil {
			s.writeRPCError(r.Context(), w, nil, JSONRPC_PARSE_ERROR, "Parse error")
			return
		}
		s.requestLogger(r.Context()).Info("Dispatching RPC request", "method", truncatedMethod(req.Method))
		s.dispatchOneRequest(w, r, req, budgetResp)

	case '[':
		// Keep each batch element raw so malformed requests fail independently and
		// the list-item limit can be checked before dispatching any request.
		var reqSeq []json.RawMessage
		if err := json.Unmarshal(body, &reqSeq); err != nil {
			s.writeRPCError(r.Context(), w, nil, JSONRPC_PARSE_ERROR, "Parse error")
			return
		}
		if len(reqSeq) == 0 || len(reqSeq) > MAX_BATCH_SIZE {
			s.writeRPCError(r.Context(), w, nil, JSONRPC_INVALID_BATCH,
				fmt.Sprintf("invalid request batch size (expected [1..%v])", MAX_BATCH_SIZE))
			return
		}
		if batchExceedsListItemLimit(reqSeq) {
			s.writeRPCError(r.Context(), w, nil, JSONRPC_BATCH_LIST_ITEM_LIMIT_EXCEEDED, "Batch list item limit exceeded")
			return
		}

		s.requestLogger(r.Context()).Info("Received RPC request batch", "items", len(reqSeq))
		if !s.writeByte(r.Context(), w, '[') {
			return
		}

		for i, rawReq := range reqSeq {

			if i > 0 && !s.writeByte(r.Context(), w, ',') {
				return
			}

			var responded bool
			var req RPCRequest

			switch r.Context().Err() {
			case context.Canceled:
				return
			case context.DeadlineExceeded:
				s.requestLogger(r.Context()).Warn("RPC method dispatch timeout")
				if err := json.Unmarshal(rawReq, &req); err != nil {
					responded = s.writeRPCError(r.Context(), w, nil, JSONRPC_INVALID_REQUEST, "Invalid Request")
				} else if !validRPCID(req.ID) {
					responded = s.writeRPCError(r.Context(), w, nil, JSONRPC_INVALID_REQUEST, "Invalid request ID")
				} else {
					responded = s.writeRPCError(r.Context(), w, req.ID, JSONRPC_TIMEOUT_ERROR, "Request timed out")
				}
			default:
				if err := json.Unmarshal(rawReq, &req); err != nil {
					responded = s.writeRPCError(r.Context(), w, nil, JSONRPC_INVALID_REQUEST, "Invalid Request")
				} else {
					s.requestLogger(r.Context()).Debug("Dispatching RPC request", "method", truncatedMethod(req.Method))
					responded = s.dispatchOneRequest(w, r, req, budgetResp)
				}
			}

			if !responded {
				return
			}
		}
		s.writeByte(r.Context(), w, ']')

	default:
		if json.Valid(body) {
			s.writeRPCError(r.Context(), w, nil, JSONRPC_INVALID_REQUEST, "Invalid Request")
		} else {
			s.writeRPCError(r.Context(), w, nil, JSONRPC_PARSE_ERROR, "Parse error")
		}

	}
}

// -----------------------------------------------------------------------------
// Individual Method Handlers
// -----------------------------------------------------------------------------

// Discovery: return the embedded specification.
func handleDiscover(s *Service, _ *http.Request, _ RPCRequest) (any, error) {
	return s.discoverSpec, nil
}

func handleListApplications(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.ListApplicationsParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}
	if params.Offset > math.MaxInt64 {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid offset")
	}
	// Use default values if not provided
	if params.Limit <= 0 {
		params.Limit = LIST_ITEM_DEFAULT
	}
	// Cap limit to 10,000.
	if params.Limit > LIST_ITEM_LIMIT {
		params.Limit = LIST_ITEM_LIMIT
	}

	apps, total, err := s.repository.ListApplications(r.Context(), repository.ApplicationFilter{}, repository.Pagination{
		Limit:    params.Limit,
		Offset:   params.Offset,
		MaxBytes: MAX_LIST_RESP_SIZE,
	}, params.Descending)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve applications from repository", err)
	}
	if apps == nil {
		apps = []*model.Application{}
	}

	return api.ListResponse[*model.Application]{
		Data: apps,
		Pagination: api.Pagination{
			TotalCount: total,
			Limit:      params.Limit,
			Offset:     params.Offset,
		},
	}, nil
}

func handleGetApplication(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetApplicationParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	app, err := s.repository.GetApplication(r.Context(), params.Application)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve application from repository", err)
	}
	if app == nil {
		return nil, newRPCError(JSONRPC_APPLICATION_NOT_FOUND, "Application not found")
	}

	return api.SingleResponse[*model.Application]{Data: app}, nil
}

func handleListEpochs(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.ListEpochsParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}
	if params.Offset > math.MaxInt64 {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid offset")
	}

	// Use default values if not provided
	if params.Limit <= 0 {
		params.Limit = LIST_ITEM_DEFAULT
	}

	if params.Limit > LIST_ITEM_LIMIT {
		params.Limit = LIST_ITEM_LIMIT
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	var epochFilter repository.EpochFilter
	indexRange, err := parseIndexRange(params.From, params.To)
	if err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, err.Error())
	}
	epochFilter.IndexRange = indexRange
	if params.Status != nil {
		if len(*params.Status) == 0 {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid epoch status: expected at least one status")
		}
		statuses := make([]model.EpochStatus, 0, len(*params.Status))
		for _, value := range *params.Status {
			var status model.EpochStatus
			if err := status.Scan(value); err != nil {
				return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid epoch status: %v", err))
			}
			statuses = append(statuses, status)
		}
		epochFilter.Status = statuses
	}

	epochs, total, err := s.repository.ListEpochs(r.Context(), params.Application, epochFilter, repository.Pagination{
		Limit:    params.Limit,
		Offset:   params.Offset,
		MaxBytes: MAX_LIST_RESP_SIZE,
	}, params.Descending)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve epochs from repository", err)
	}

	if len(epochs) == 0 {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
	}
	if epochs == nil {
		epochs = []*model.Epoch{}
	}

	return api.ListResponse[*model.Epoch]{
		Data: epochs,
		Pagination: api.Pagination{
			TotalCount: total,
			Limit:      params.Limit,
			Offset:     params.Offset,
		},
	}, nil
}

func handleGetEpoch(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetEpochParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	index, err := config.ToIndexFromString(params.EpochIndex)
	if err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid epoch index: %v", err))
	}

	epoch, err := s.repository.GetEpoch(r.Context(), params.Application, index)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve epoch from repository", err)
	}
	if epoch == nil {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
		return nil, newRPCError(JSONRPC_RESOURCE_NOT_FOUND, "Epoch not found")
	}

	return api.SingleResponse[*model.Epoch]{Data: epoch}, nil
}

func handleGetEpochByVirtualIndex(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetEpochByVirtualIndexParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	index, err := config.ToIndexFromString(params.VirtualIndex)
	if err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid virtual index: %v", err))
	}

	epoch, err := s.repository.GetEpochByVirtualIndex(r.Context(), params.Application, index)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve epoch from repository", err)
	}
	if epoch == nil {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
		return nil, newRPCError(JSONRPC_RESOURCE_NOT_FOUND, "Epoch not found")
	}

	return api.SingleResponse[*model.Epoch]{Data: epoch}, nil
}

func handleGetLastAcceptedEpochIndex(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetLastAcceptedEpochIndexParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	index, err := s.repository.GetLastAcceptedEpochIndex(r.Context(), params.Application)
	if errors.Is(err, repository.ErrNotFound) {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
		return nil, newRPCError(JSONRPC_RESOURCE_NOT_FOUND, "Epoch not found")
	}
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve epoch from repository", err)
	}

	return api.SingleResponse[string]{Data: fmt.Sprintf("0x%x", index)}, nil
}

func (s *Service) decodeInputs(ctx context.Context, application string, inputs []*model.Input) []*api.DecodedInput {
	result := make([]*api.DecodedInput, 0, len(inputs))
	failureCount := 0
	var firstFailingIndex uint64
	for _, input := range inputs {
		decoded, err := api.DecodeInput(input, s.inputABI)
		if err != nil {
			if failureCount == 0 {
				firstFailingIndex = input.Index
			}
			failureCount++
			s.requestLogger(ctx).Debug("Unable to decode Input", "app", application, "index", input.Index, "err", err)
		}
		result = append(result, decoded)
	}
	if failureCount > 0 {
		s.requestLogger(ctx).Warn("Unable to decode Inputs",
			"app", application,
			"count", failureCount,
			"first_index", firstFailingIndex,
		)
	}
	return result
}

func handleListInputs(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.ListInputsParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}
	if params.Offset > math.MaxInt64 {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid offset")
	}

	// Use default values if not provided
	if params.Limit <= 0 {
		params.Limit = LIST_ITEM_DEFAULT
	}

	if params.Limit > LIST_ITEM_LIMIT {
		params.Limit = LIST_ITEM_LIMIT
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	// Create input filter based on params
	inputFilter := repository.InputFilter{}
	indexRange, err := parseIndexRange(params.From, params.To)
	if err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, err.Error())
	}
	inputFilter.IndexRange = indexRange
	if params.EpochIndex != nil {
		epochIndex, err := config.ToIndexFromString(*params.EpochIndex)
		if err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid epoch index: %v", err))
		}
		inputFilter.EpochIndex = &epochIndex
	}

	// Add sender filter if provided
	if params.Sender != nil {
		sender, err := config.ToAddressFromString(*params.Sender)
		if err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid input sender address: %v", err))
		}
		inputFilter.Sender = &sender
	}
	if params.TransactionHash != nil {
		transactionHash, err := config.ToHashFromString(*params.TransactionHash)
		if err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid transaction hash: %v", err))
		}
		inputFilter.TransactionHash = &transactionHash
	}

	inputs, total, err := s.repository.ListInputs(r.Context(), params.Application, inputFilter, repository.Pagination{
		Limit:    params.Limit,
		Offset:   params.Offset,
		MaxBytes: MAX_LIST_RESP_SIZE,
	}, params.Descending)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve inputs from repository", err)
	}
	if len(inputs) == 0 {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
	}

	resultInputs := s.decodeInputs(r.Context(), params.Application, inputs)

	return api.ListResponse[*api.DecodedInput]{
		Data: resultInputs,
		Pagination: api.Pagination{
			TotalCount: total,
			Limit:      params.Limit,
			Offset:     params.Offset,
		},
	}, nil
}

func handleGetInput(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetInputParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	index, err := config.ToIndexFromString(params.InputIndex)
	if err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid input index: %v", err))
	}

	input, err := s.repository.GetInput(r.Context(), params.Application, index)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve input from repository", err)
	}
	if input == nil {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
		return nil, newRPCError(JSONRPC_RESOURCE_NOT_FOUND, "Input not found")
	}

	decoded := s.decodeInputs(r.Context(), params.Application, []*model.Input{input})[0]

	return api.SingleResponse[*api.DecodedInput]{Data: decoded}, nil
}

func handleGetProcessedInputCount(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetApplicationParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	processedInputs, err := s.repository.GetProcessedInputCount(r.Context(), params.Application)
	if errors.Is(err, repository.ErrNotFound) {
		return nil, newRPCError(JSONRPC_APPLICATION_NOT_FOUND, "Application not found")
	}
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve application from repository", err)
	}

	return api.SingleResponse[string]{Data: fmt.Sprintf("0x%x", processedInputs)}, nil
}

func handleGetExecutedOutputCount(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetApplicationParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	count, err := s.repository.GetNumberOfExecutedOutputs(r.Context(), params.Application)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve executed output count from repository", err)
	}
	if count == 0 {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
	}

	return api.SingleResponse[string]{Data: fmt.Sprintf("0x%x", count)}, nil
}

func handleGetPendingExecutableOutputCount(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetApplicationParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	count, err := s.repository.GetNumberOfPendingExecutableOutputs(r.Context(), params.Application)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve pending executable output count from repository", err)
	}
	if count == 0 {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
	}

	return api.SingleResponse[string]{Data: fmt.Sprintf("0x%x", count)}, nil
}

func (s *Service) decodeOutputs(ctx context.Context, application string, outputs []*model.Output) []*api.DecodedOutput {
	result := make([]*api.DecodedOutput, 0, len(outputs))
	failureCount := 0
	var firstFailingIndex uint64
	for _, output := range outputs {
		decoded, err := api.DecodeOutput(output, s.outputABI)
		if err != nil {
			if failureCount == 0 {
				firstFailingIndex = output.Index
			}
			failureCount++
			s.requestLogger(ctx).Debug("Unable to decode Output", "app", application, "index", output.Index, "err", err)
		}
		result = append(result, decoded)
	}
	if failureCount > 0 {
		s.requestLogger(ctx).Warn("Unable to decode Outputs",
			"app", application,
			"count", failureCount,
			"first_index", firstFailingIndex,
		)
	}
	return result
}

func handleListOutputs(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.ListOutputsParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}
	if params.Offset > math.MaxInt64 {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid offset")
	}

	// Use default values if not provided
	if params.Limit <= 0 {
		params.Limit = LIST_ITEM_DEFAULT
	}

	if params.Limit > LIST_ITEM_LIMIT {
		params.Limit = LIST_ITEM_LIMIT
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	// Create output filter based on params
	outputFilter := repository.OutputFilter{}
	indexRange, err := parseIndexRange(params.From, params.To)
	if err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, err.Error())
	}
	outputFilter.IndexRange = indexRange
	if params.EpochIndex != nil {
		epochIndex, err := config.ToIndexFromString(*params.EpochIndex)
		if err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid epoch index: %v", err))
		}
		outputFilter.EpochIndex = &epochIndex
	}

	if params.InputIndex != nil {
		inputIndex, err := config.ToIndexFromString(*params.InputIndex)
		if err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid input index: %v", err))
		}
		outputFilter.InputIndex = &inputIndex
	}

	// Add output type filter if provided
	if params.OutputType != nil {
		if len(*params.OutputType) == 0 {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid output type: expected at least one selector")
		}
		outputTypes := make([][]byte, 0, len(*params.OutputType))
		for _, selector := range *params.OutputType {
			outputType, err := api.ParseOutputType(selector)
			if err != nil {
				return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid output type: %v", err))
			}
			outputTypes = append(outputTypes, outputType)
		}
		outputFilter.OutputType = &outputTypes
	}
	outputFilter.Executed = params.Executed

	// Add sender filter if provided
	if params.VoucherAddress != nil {
		voucherAddress, err := config.ToAddressFromString(*params.VoucherAddress)
		if err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid voucher address: %v", err))
		}
		outputFilter.VoucherAddress = &voucherAddress
	}

	outputs, total, err := s.repository.ListOutputs(r.Context(), params.Application, outputFilter, repository.Pagination{
		Limit:    params.Limit,
		Offset:   params.Offset,
		MaxBytes: MAX_LIST_RESP_SIZE,
	}, params.Descending)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve outputs from repository", err)
	}

	resultOutputs := s.decodeOutputs(r.Context(), params.Application, outputs)

	if len(resultOutputs) == 0 {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
	}

	return api.ListResponse[*api.DecodedOutput]{
		Data: resultOutputs,
		Pagination: api.Pagination{
			TotalCount: total,
			Limit:      params.Limit,
			Offset:     params.Offset,
		},
	}, nil
}

func handleGetOutput(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetOutputParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	index, err := config.ToIndexFromString(params.OutputIndex)
	if err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid output index: %v", err))
	}

	output, err := s.repository.GetOutput(r.Context(), params.Application, index)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve output from repository", err)
	}
	if output == nil {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
		return nil, newRPCError(JSONRPC_RESOURCE_NOT_FOUND, "Output not found")
	}

	decoded := s.decodeOutputs(r.Context(), params.Application, []*model.Output{output})[0]

	return api.SingleResponse[*api.DecodedOutput]{Data: decoded}, nil
}

func handleListReports(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.ListReportsParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}
	if params.Offset > math.MaxInt64 {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid offset")
	}

	// Use default values if not provided
	if params.Limit <= 0 {
		params.Limit = LIST_ITEM_DEFAULT
	}

	if params.Limit > LIST_ITEM_LIMIT {
		params.Limit = LIST_ITEM_LIMIT
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	// Create report filter based on params
	reportFilter := repository.ReportFilter{}
	indexRange, err := parseIndexRange(params.From, params.To)
	if err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, err.Error())
	}
	reportFilter.IndexRange = indexRange
	if params.EpochIndex != nil {
		epochIndex, err := config.ToIndexFromString(*params.EpochIndex)
		if err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid epoch index: %v", err))
		}
		reportFilter.EpochIndex = &epochIndex
	}

	if params.InputIndex != nil {
		inputIndex, err := config.ToIndexFromString(*params.InputIndex)
		if err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid input index: %v", err))
		}
		reportFilter.InputIndex = &inputIndex
	}

	reports, total, err := s.repository.ListReports(r.Context(), params.Application, reportFilter, repository.Pagination{
		Limit:    params.Limit,
		Offset:   params.Offset,
		MaxBytes: MAX_LIST_RESP_SIZE,
	}, params.Descending)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve reports from repository", err)
	}

	if len(reports) == 0 {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
	}
	if reports == nil {
		reports = []*model.Report{}
	}

	return api.ListResponse[*model.Report]{
		Data: reports,
		Pagination: api.Pagination{
			TotalCount: total,
			Limit:      params.Limit,
			Offset:     params.Offset,
		},
	}, nil
}

func handleGetReport(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetReportParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	index, err := config.ToIndexFromString(params.ReportIndex)
	if err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid report index: %v", err))
	}

	report, err := s.repository.GetReport(r.Context(), params.Application, index)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve report from repository", err)
	}
	if report == nil {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
		return nil, newRPCError(JSONRPC_RESOURCE_NOT_FOUND, "Report not found")
	}

	return api.SingleResponse[*model.Report]{Data: report}, nil
}

func handleListWithdrawals(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.ListWithdrawalsParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}
	if params.Offset > math.MaxInt64 {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid offset")
	}

	if params.Limit <= 0 {
		params.Limit = LIST_ITEM_DEFAULT
	}
	if params.Limit > LIST_ITEM_LIMIT {
		params.Limit = LIST_ITEM_LIMIT
	}

	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	withdrawalFilter := repository.WithdrawalFilter{}
	if params.AccountIndex != nil {
		accountIndex, err := config.ToIndexFromString(*params.AccountIndex)
		if err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid account index: %v", err))
		}
		withdrawalFilter.AccountIndex = &accountIndex
	}

	withdrawals, total, err := s.repository.ListWithdrawals(
		r.Context(), params.Application, withdrawalFilter,
		repository.Pagination{Limit: params.Limit, Offset: params.Offset, MaxBytes: MAX_LIST_RESP_SIZE},
		params.Descending,
	)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve withdrawals from repository", err)
	}

	if len(withdrawals) == 0 {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
	}
	if withdrawals == nil {
		withdrawals = []*model.Withdrawal{}
	}

	return api.ListResponse[*model.Withdrawal]{
		Data: withdrawals,
		Pagination: api.Pagination{
			TotalCount: total,
			Limit:      params.Limit,
			Offset:     params.Offset,
		},
	}, nil
}

func handleGetWithdrawal(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetWithdrawalParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	accountIndex, err := config.ToIndexFromString(params.AccountIndex)
	if err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid account index: %v", err))
	}

	withdrawal, err := s.repository.GetWithdrawal(r.Context(), params.Application, accountIndex)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve withdrawal from repository", err)
	}
	if withdrawal == nil {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
		return nil, newRPCError(JSONRPC_RESOURCE_NOT_FOUND, "Withdrawal not found")
	}

	return api.SingleResponse[*model.Withdrawal]{Data: withdrawal}, nil
}

func handleListTournaments(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.ListTournamentsParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}
	if params.Offset > math.MaxInt64 {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid offset")
	}

	// Use default values if not provided
	if params.Limit <= 0 {
		params.Limit = LIST_ITEM_DEFAULT
	}

	if params.Limit > LIST_ITEM_LIMIT {
		params.Limit = LIST_ITEM_LIMIT
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	// Create tournament filter based on params
	tournamentFilter := repository.TournamentFilter{}
	if params.EpochIndex != nil {
		epochIndex, err := config.ToIndexFromString(*params.EpochIndex)
		if err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid epoch index: %v", err))
		}
		tournamentFilter.EpochIndex = &epochIndex
	}

	if params.Level != nil {
		level, err := config.ToIndexFromString(*params.Level)
		if err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid level: %v", err))
		}
		tournamentFilter.Level = &level
	}

	if params.ParentTournamentAddress != nil {
		parentAddress, err := config.ToAddressFromString(*params.ParentTournamentAddress)
		if err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid parent tournament address: %v", err))
		}
		tournamentFilter.ParentTournamentAddress = &parentAddress
	}

	if params.ParentMatchIDHash != nil {
		parentMatchIDHash, err := config.ToHashFromString(*params.ParentMatchIDHash)
		if err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid parent match ID hash: %v", err))
		}
		tournamentFilter.ParentMatchIDHash = &parentMatchIDHash
	}

	tournaments, total, err := s.repository.ListTournaments(r.Context(), params.Application, tournamentFilter, repository.Pagination{
		Limit:    params.Limit,
		Offset:   params.Offset,
		MaxBytes: MAX_LIST_RESP_SIZE,
	}, params.Descending)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve tournaments from repository", err)
	}
	if len(tournaments) == 0 {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
	}
	if tournaments == nil {
		tournaments = []*model.Tournament{}
	}

	return api.ListResponse[*model.Tournament]{
		Data: tournaments,
		Pagination: api.Pagination{
			TotalCount: total,
			Limit:      params.Limit,
			Offset:     params.Offset,
		},
	}, nil
}

func handleGetTournament(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetTournamentParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	// Validate tournament address
	if _, err := config.ToAddressFromString(params.Address); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid tournament address: %v", err))
	}

	tournament, err := s.repository.GetTournament(r.Context(), params.Application, params.Address)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve tournament from repository", err)
	}
	if tournament == nil {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
		return nil, newRPCError(JSONRPC_RESOURCE_NOT_FOUND, "Tournament not found")
	}

	return api.SingleResponse[*model.Tournament]{Data: tournament}, nil
}

func handleListCommitments(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.ListCommitmentsParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}
	if params.Offset > math.MaxInt64 {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid offset")
	}

	// Use default values if not provided
	if params.Limit <= 0 {
		params.Limit = LIST_ITEM_DEFAULT
	}

	if params.Limit > LIST_ITEM_LIMIT {
		params.Limit = LIST_ITEM_LIMIT
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	// Create commitment filter based on params
	commitmentFilter := repository.CommitmentFilter{}
	if params.EpochIndex != nil {
		epochIndex, err := config.ToIndexFromString(*params.EpochIndex)
		if err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid epoch index: %v", err))
		}
		commitmentFilter.EpochIndex = &epochIndex
	}

	if params.TournamentAddress != nil {
		if _, err := config.ToAddressFromString(*params.TournamentAddress); err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid tournament address: %v", err))
		}
		commitmentFilter.TournamentAddress = params.TournamentAddress
	}

	commitments, total, err := s.repository.ListCommitments(r.Context(), params.Application, commitmentFilter, repository.Pagination{
		Limit:    params.Limit,
		Offset:   params.Offset,
		MaxBytes: MAX_LIST_RESP_SIZE,
	}, params.Descending)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve commitments from repository", err)
	}
	if len(commitments) == 0 {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
	}
	if commitments == nil {
		commitments = []*model.Commitment{}
	}

	return api.ListResponse[*model.Commitment]{
		Data: commitments,
		Pagination: api.Pagination{
			TotalCount: total,
			Limit:      params.Limit,
			Offset:     params.Offset,
		},
	}, nil
}

func handleGetCommitment(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetCommitmentParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	epochIndex, err := config.ToIndexFromString(params.EpochIndex)
	if err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid epoch index: %v", err))
	}

	if _, err := config.ToAddressFromString(params.TournamentAddress); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid tournament address: %v", err))
	}

	if len(params.Commitment) == 0 {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid commitment hex: Empty string")
	}
	if _, err := config.ToHashFromString(params.Commitment); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid commitment hex: %v", err))
	}

	commitment, err := s.repository.GetCommitment(r.Context(), params.Application, epochIndex, params.TournamentAddress, params.Commitment)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve commitment from repository", err)
	}
	if commitment == nil {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
		return nil, newRPCError(JSONRPC_RESOURCE_NOT_FOUND, "Commitment not found")
	}

	return api.SingleResponse[*model.Commitment]{Data: commitment}, nil
}

func handleListMatches(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.ListMatchesParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}
	if params.Offset > math.MaxInt64 {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid offset")
	}

	// Use default values if not provided
	if params.Limit <= 0 {
		params.Limit = LIST_ITEM_DEFAULT
	}

	if params.Limit > LIST_ITEM_LIMIT {
		params.Limit = LIST_ITEM_LIMIT
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	// Create match filter based on params
	matchFilter := repository.MatchFilter{}
	if params.EpochIndex != nil {
		epochIndex, err := config.ToIndexFromString(*params.EpochIndex)
		if err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid epoch index: %v", err))
		}
		matchFilter.EpochIndex = &epochIndex
	}

	if params.TournamentAddress != nil {
		if _, err := config.ToAddressFromString(*params.TournamentAddress); err != nil {
			return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid tournament address: %v", err))
		}
		matchFilter.TournamentAddress = params.TournamentAddress
	}

	matches, total, err := s.repository.ListMatches(r.Context(), params.Application, matchFilter, repository.Pagination{
		Limit:    params.Limit,
		Offset:   params.Offset,
		MaxBytes: MAX_LIST_RESP_SIZE,
	}, params.Descending)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve matches from repository", err)
	}
	if len(matches) == 0 {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
	}
	if matches == nil {
		matches = []*model.Match{}
	}

	return api.ListResponse[*model.Match]{
		Data: matches,
		Pagination: api.Pagination{
			TotalCount: total,
			Limit:      params.Limit,
			Offset:     params.Offset,
		},
	}, nil
}

func handleGetMatch(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetMatchParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	epochIndex, err := config.ToIndexFromString(params.EpochIndex)
	if err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid epoch index: %v", err))
	}

	if _, err := config.ToAddressFromString(params.TournamentAddress); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid tournament address: %v", err))
	}

	if _, err := config.ToHashFromString(params.IDHash); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid ID hash: %v", err))
	}

	match, err := s.repository.GetMatch(r.Context(), params.Application, epochIndex, params.TournamentAddress, params.IDHash)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve match from repository", err)
	}
	if match == nil {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
		return nil, newRPCError(JSONRPC_RESOURCE_NOT_FOUND, "Match not found")
	}

	return api.SingleResponse[*model.Match]{Data: match}, nil
}

func handleListMatchAdvances(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.ListMatchAdvancesParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}
	if params.Offset > math.MaxInt64 {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid offset")
	}

	// Use default values if not provided
	if params.Limit <= 0 {
		params.Limit = LIST_ITEM_DEFAULT
	}

	if params.Limit > LIST_ITEM_LIMIT {
		params.Limit = LIST_ITEM_LIMIT
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	epochIndex, err := parseMatchScope(params.EpochIndex, params.TournamentAddress, params.IDHash)
	if err != nil {
		return nil, err
	}

	pagination := repository.Pagination{
		Limit:    params.Limit,
		Offset:   params.Offset,
		MaxBytes: MAX_LIST_RESP_SIZE,
	}
	matchAdvances, total, err := s.repository.ListMatchAdvances(r.Context(), params.Application,
		epochIndex, params.TournamentAddress, params.IDHash, pagination, params.Descending)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve match advances from repository", err)
	}
	if len(matchAdvances) == 0 {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
	}
	if matchAdvances == nil {
		matchAdvances = []*model.MatchAdvanced{}
	}

	return api.ListResponse[*model.MatchAdvanced]{
		Data: matchAdvances,
		Pagination: api.Pagination{
			TotalCount: total,
			Limit:      params.Limit,
			Offset:     params.Offset,
		},
	}, nil
}

func handleGetMatchAdvance(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetMatchAdvanceParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	txHash, logIndex, err := parseTournamentEventIdentity(params.Application, params.TxHash, params.LogIndex)
	if err != nil {
		return nil, err
	}
	epochIndex, err := parseMatchScope(params.EpochIndex, params.TournamentAddress, params.IDHash)
	if err != nil {
		return nil, err
	}
	matchAdvanced, err := s.repository.GetMatchAdvanced(r.Context(), params.Application,
		epochIndex, params.TournamentAddress, params.IDHash, txHash, logIndex)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve match advanced from repository", err)
	}
	if matchAdvanced == nil {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
		return nil, newRPCError(JSONRPC_RESOURCE_NOT_FOUND, "Match advanced not found")
	}

	return api.SingleResponse[*model.MatchAdvanced]{Data: matchAdvanced}, nil
}

func parseTournamentScope(epoch, tournament string) (uint64, error) {
	epochIndex, err := config.ToIndexFromString(epoch)
	if err != nil {
		return 0, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid epoch index: %v", err))
	}
	if _, err := config.ToAddressFromString(tournament); err != nil {
		return 0, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid tournament address: %v", err))
	}
	return epochIndex, nil
}

func parseMatchScope(epoch, tournament, id string) (uint64, error) {
	epochIndex, err := parseTournamentScope(epoch, tournament)
	if err != nil {
		return 0, err
	}
	if _, err := config.ToHashFromString(id); err != nil {
		return 0, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid ID hash: %v", err))
	}
	return epochIndex, nil
}

func parseTournamentEventIdentity(application, hash, index string) (common.Hash, uint64, error) {
	if err := validateNameOrAddress(application); err != nil {
		return common.Hash{}, 0, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}
	txHash, err := config.ToHashFromString(hash)
	if err != nil {
		return common.Hash{}, 0, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid transaction hash: %v", err))
	}
	logIndex, err := config.ToIndexFromString(index)
	if err != nil {
		return common.Hash{}, 0, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid log index: %v", err))
	}
	return txHash, logIndex, nil
}

func parseTournamentEventFilter(epoch, tournament *string) (*uint64, *common.Address, error) {
	var epochIndex *uint64
	if epoch != nil {
		value, err := config.ToIndexFromString(*epoch)
		if err != nil {
			return nil, nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid epoch index: %v", err))
		}
		epochIndex = &value
	}
	var tournamentAddress *common.Address
	if tournament != nil {
		value, err := config.ToAddressFromString(*tournament)
		if err != nil {
			return nil, nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid tournament address: %v", err))
		}
		tournamentAddress = &value
	}
	return epochIndex, tournamentAddress, nil
}

func handleListBondEvents(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.ListBondEventsParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}
	if params.Offset > math.MaxInt64 {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid offset")
	}
	if params.Limit == 0 {
		params.Limit = LIST_ITEM_DEFAULT
	}
	if params.Limit > LIST_ITEM_LIMIT {
		params.Limit = LIST_ITEM_LIMIT
	}
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}
	epochIndex, tournamentAddress, err := parseTournamentEventFilter(params.EpochIndex, params.TournamentAddress)
	if err != nil {
		return nil, err
	}
	filter := repository.BondEventFilter{EpochIndex: epochIndex, TournamentAddress: tournamentAddress}
	pagination := repository.Pagination{Limit: params.Limit, Offset: params.Offset, MaxBytes: MAX_LIST_RESP_SIZE}
	events, total, err := s.repository.ListBondEvents(r.Context(), params.Application, filter, pagination, params.Descending)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve bond events from repository", err)
	}
	if len(events) == 0 {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
	}
	if events == nil {
		events = []*model.BondEvent{}
	}
	return api.ListResponse[*model.BondEvent]{
		Data:       events,
		Pagination: api.Pagination{TotalCount: total, Limit: params.Limit, Offset: params.Offset},
	}, nil
}

func handleGetBondEvent(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetBondEventParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}
	txHash, logIndex, err := parseTournamentEventIdentity(params.Application, params.TxHash, params.LogIndex)
	if err != nil {
		return nil, err
	}
	event, err := s.repository.GetBondEvent(r.Context(), params.Application, txHash, logIndex)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve bond event from repository", err)
	}
	if event == nil {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
		return nil, newRPCError(JSONRPC_RESOURCE_NOT_FOUND, "Bond event not found")
	}
	return api.SingleResponse[*model.BondEvent]{Data: event}, nil
}

func handleListStandingChanges(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.ListStandingChangesParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}
	if params.Offset > math.MaxInt64 {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid offset")
	}

	// Use default values if not provided
	if params.Limit <= 0 {
		params.Limit = LIST_ITEM_DEFAULT
	}

	if params.Limit > LIST_ITEM_LIMIT {
		params.Limit = LIST_ITEM_LIMIT
	}

	// Validate application parameter
	if err := validateNameOrAddress(params.Application); err != nil {
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, fmt.Sprintf("Invalid application identifier: %v", err))
	}

	epochIndex, err := parseTournamentScope(params.EpochIndex, params.TournamentAddress)
	if err != nil {
		return nil, err
	}

	pagination := repository.Pagination{
		Limit:    params.Limit,
		Offset:   params.Offset,
		MaxBytes: MAX_LIST_RESP_SIZE,
	}
	standingChanges, total, err := s.repository.ListStandingChanges(r.Context(), params.Application,
		epochIndex, params.TournamentAddress, pagination, params.Descending)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve standing changes from repository", err)
	}
	if len(standingChanges) == 0 {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
	}
	if standingChanges == nil {
		standingChanges = []*model.StandingChanged{}
	}

	return api.ListResponse[*model.StandingChanged]{
		Data: standingChanges,
		Pagination: api.Pagination{
			TotalCount: total,
			Limit:      params.Limit,
			Offset:     params.Offset,
		},
	}, nil
}

func handleGetStandingChange(s *Service, r *http.Request, req RPCRequest) (any, error) {
	var params api.GetStandingChangeParams
	if err := api.UnmarshalParams(req.Params, &params); err != nil {
		s.requestLogger(r.Context()).Debug("Invalid parameters", "err", err)
		return nil, newRPCError(JSONRPC_INVALID_PARAMS, "Invalid parameters")
	}

	txHash, logIndex, err := parseTournamentEventIdentity(params.Application, params.TxHash, params.LogIndex)
	if err != nil {
		return nil, err
	}
	epochIndex, err := parseTournamentScope(params.EpochIndex, params.TournamentAddress)
	if err != nil {
		return nil, err
	}
	standingChange, err := s.repository.GetStandingChange(r.Context(), params.Application,
		epochIndex, params.TournamentAddress, txHash, logIndex)
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve standing change from repository", err)
	}
	if standingChange == nil {
		if err := s.applicationAbsentOrError(r, params.Application); err != nil {
			return nil, err
		}
		return nil, newRPCError(JSONRPC_RESOURCE_NOT_FOUND, "Standing change not found")
	}

	return api.SingleResponse[*model.StandingChanged]{Data: standingChange}, nil
}

func handleGetNodeInfo(s *Service, r *http.Request, _ RPCRequest) (any, error) {
	cfg, err := repository.LoadNodeConfig[config.PersistentChainConfig](r.Context(), s.repository, evmreader.EvmReaderConfigKey)
	if errors.Is(err, repository.ErrNotFound) {
		return nil, newRPCError(JSONRPC_RESOURCE_NOT_FOUND, "EVM Reader config not found")
	}
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve evmreader config from repository", err)
	}

	data := api.NodeInfo{
		ChainID:      fmt.Sprintf("0x%x", cfg.Value.ChainID),
		Version:      version.BuildVersion,
		DefaultBlock: string(cfg.Value.DefaultBlock),
	}
	identity, _, err := repository.LoadAdvancerMachineIdentity(r.Context(), s.repository)
	switch {
	case err == nil:
		data.AdvancerMachineIdentity = &api.AdvancerMachineIdentity{MarchID: hexutil.Uint64(identity.MarchID),
			PristineHash: identity.PristineHash, EmulatorVersion: identity.Version.String()}
	case !errors.Is(err, repository.ErrNotFound):
		return nil, s.repositoryError(r.Context(), "Unable to retrieve Advancer machine identity", err)
	}
	runtimeVersion, err := repository.LoadAdvancerEmulatorVersion(r.Context(), s.repository)
	switch {
	case err == nil:
		data.EmulatorVersion = new(runtimeVersion.String())
	case !errors.Is(err, repository.ErrNotFound):
		return nil, s.repositoryError(r.Context(), "Unable to retrieve Advancer emulator version", err)
	}
	return api.SingleResponse[api.NodeInfo]{Data: data}, nil
}

func handleGetChainID(s *Service, r *http.Request, _ RPCRequest) (any, error) {
	cfg, err := repository.LoadNodeConfig[config.PersistentChainConfig](r.Context(), s.repository, evmreader.EvmReaderConfigKey)
	if errors.Is(err, repository.ErrNotFound) {
		return nil, newRPCError(JSONRPC_RESOURCE_NOT_FOUND, "EVM Reader config not found")
	}
	if err != nil {
		return nil, s.repositoryError(r.Context(), "Unable to retrieve evmreader config from repository", err)
	}

	return api.SingleResponse[string]{Data: fmt.Sprintf("0x%x", cfg.Value.ChainID)}, nil
}

func handleGetNodeVersion(_ *Service, _ *http.Request, _ RPCRequest) (any, error) {
	return api.SingleResponse[string]{Data: version.BuildVersion}, nil
}

func parseIndexRange(from, to *string) (*repository.Range, error) {
	if from == nil && to == nil {
		return nil, nil
	}

	indexRange := repository.Range{End: math.MaxUint64}
	if from != nil {
		value, err := config.ToIndexFromString(*from)
		if err != nil {
			return nil, fmt.Errorf("invalid from index: %w", err)
		}
		indexRange.Start = value
	}
	if to != nil {
		value, err := config.ToIndexFromString(*to)
		if err != nil {
			return nil, fmt.Errorf("invalid to index: %w", err)
		}
		indexRange.End = value
	}
	if indexRange.Start > indexRange.End {
		return nil, fmt.Errorf("invalid index range: from must be less than or equal to to")
	}
	return &indexRange, nil
}

func (s *Service) applicationAbsentOrError(
	r *http.Request,
	validatedNameOrAddress string,
) error {
	app, err := s.repository.GetApplication(r.Context(), validatedNameOrAddress)
	if err != nil {
		return s.repositoryError(r.Context(), "Unable to retrieve application from repository", err)
	} else if app == nil {
		return newRPCError(JSONRPC_APPLICATION_NOT_FOUND, "Application not found")
	}
	return nil
}
