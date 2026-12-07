package query

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	maxRequestBody    = 1024 * 1024
	maxQueryID        = 64
	maxIdempotencyKey = 256
)

var errExplicitCancel = errors.New("query explicitly canceled")

type ServerConfig struct {
	Executor       Executor
	Token          string
	Timeout        time.Duration
	MaxRows        int64
	MaxResultBytes int64
	MaxConcurrent  int
	Metrics        *Metrics
}

type apiError struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type queryServer struct {
	config  ServerConfig
	permit  chan struct{}
	queries *queryRegistry
}

func NewHandler(config ServerConfig) (http.Handler, error) {
	if config.Executor == nil {
		return nil, fmt.Errorf("query executor is required")
	}
	if config.Token == "" {
		return nil, fmt.Errorf("query authentication token is required")
	}
	if config.Timeout <= 0 {
		return nil, fmt.Errorf("query timeout must be positive")
	}
	if config.MaxRows <= 0 {
		return nil, fmt.Errorf("max result rows must be positive")
	}
	if config.MaxResultBytes <= 0 {
		return nil, fmt.Errorf("max result bytes must be positive")
	}
	if config.MaxConcurrent <= 0 {
		return nil, fmt.Errorf("max concurrent queries must be positive")
	}
	server := &queryServer{
		config:  config,
		permit:  make(chan struct{}, config.MaxConcurrent),
		queries: newQueryRegistry(),
	}
	mux := http.NewServeMux()
	mux.Handle("POST /api/v1/query", http.HandlerFunc(server.query))
	mux.Handle("GET /api/v1/queries/{id}", http.HandlerFunc(server.queryStatus))
	mux.Handle("DELETE /api/v1/queries/{id}", http.HandlerFunc(server.cancelQuery))
	return server.authenticate(mux), nil
}

func (s *queryServer) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "Bearer "
		header := r.Header.Get("Authorization")
		if !strings.HasPrefix(header, prefix) ||
			subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(header, prefix)), []byte(s.config.Token)) != 1 {
			s.config.Metrics.rejected()
			writeError(w, http.StatusUnauthorized, "unauthorized", "a valid bearer token is required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *queryServer) query(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	var request Request
	if err := decoder.Decode(&request); err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			s.config.Metrics.rejected()
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds the limit")
			return
		}
		s.config.Metrics.rejected()
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must be a JSON object with SQL and parameters")
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must contain one JSON object")
		return
	}
	if strings.TrimSpace(request.SQL) == "" {
		s.config.Metrics.rejected()
		writeError(w, http.StatusBadRequest, "invalid_request", "sql is required")
		return
	}
	queryID, err := normalizeQueryID(request.ID)
	if err != nil {
		s.config.Metrics.rejected()
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if len(request.IdempotencyKey) > maxIdempotencyKey {
		s.config.Metrics.rejected()
		writeError(w, http.StatusBadRequest, "invalid_request",
			fmt.Sprintf("idempotency key exceeds %d characters", maxIdempotencyKey))
		return
	}
	if !acquire(s.permit) {
		s.config.Metrics.rejected()
		writeError(w, http.StatusTooManyRequests, "too_many_requests", "query concurrency limit reached")
		return
	}
	defer release(s.permit)

	cancelContext, cancelCause := context.WithCancelCause(r.Context())
	ctx, cancelTimeout := context.WithTimeout(cancelContext, s.config.Timeout)
	defer cancelTimeout()
	defer cancelCause(nil)
	if !s.queries.start(queryID, cancelCause) {
		s.config.Metrics.rejected()
		writeError(w, http.StatusConflict, "query_id_conflict", "query id is already in use")
		return
	}
	startedAt := time.Now()
	s.config.Metrics.started()
	result, err := s.config.Executor.Execute(ctx, request)
	if err != nil {
		outcome := "failed"
		switch {
		case errors.Is(err, ErrCanceled):
			if r.Context().Err() != nil {
				outcome = "canceled"
				s.queries.finish(queryID, QueryStateCanceled, nil,
					&errorBody{Code: "query_canceled", Message: "query client disconnected"})
				return
			}
			if errors.Is(context.Cause(ctx), errExplicitCancel) {
				outcome = "canceled"
				queryErr := &errorBody{Code: "query_canceled", Message: "query was canceled"}
				s.queries.finish(queryID, QueryStateCanceled, nil, queryErr)
				writeQueryError(w, http.StatusConflict, queryID, queryErr)
				return
			}
			outcome = "timed_out"
			queryErr := &errorBody{Code: "query_timeout", Message: "query exceeded the configured timeout"}
			s.queries.finish(queryID, QueryStateTimedOut, nil, queryErr)
			writeQueryError(w, http.StatusGatewayTimeout, queryID, queryErr)
		case errors.Is(err, ErrUnavailable):
			queryErr := &errorBody{Code: "runtime_unavailable", Message: "query runtime is unavailable"}
			s.queries.finish(queryID, QueryStateFailed, nil, queryErr)
			writeQueryError(w, http.StatusServiceUnavailable, queryID, queryErr)
		default:
			var executionError *ExecutionError
			if errors.As(err, &executionError) {
				queryErr := &errorBody{Code: "query_failed", Message: executionError.Message}
				s.queries.finish(queryID, QueryStateFailed, nil, queryErr)
				writeQueryError(w, http.StatusUnprocessableEntity, queryID, queryErr)
				return
			}
			queryErr := &errorBody{Code: "query_failed", Message: "query execution failed"}
			s.queries.finish(queryID, QueryStateFailed, nil, queryErr)
			writeQueryError(w, http.StatusInternalServerError, queryID, queryErr)
		}
		s.config.Metrics.finished(outcome, time.Since(startedAt), 0, 0)
		return
	}
	if int64(len(result.Rows)) > s.config.MaxRows {
		result.Rows = result.Rows[:s.config.MaxRows]
		result.RowCount = len(result.Rows)
		result.Truncated = true
	}
	result.QueryID = queryID
	encoded, err := json.Marshal(result)
	if err != nil {
		s.config.Metrics.finished("failed", time.Since(startedAt), 0, 0)
		queryErr := &errorBody{Code: "query_failed", Message: "query result could not be encoded"}
		s.queries.finish(queryID, QueryStateFailed, nil, queryErr)
		writeQueryError(w, http.StatusInternalServerError, queryID, queryErr)
		return
	}
	if int64(len(encoded)) > s.config.MaxResultBytes {
		s.config.Metrics.finished("failed", time.Since(startedAt), 0, len(encoded))
		queryErr := &errorBody{Code: "result_too_large", Message: "query result exceeds the configured byte limit"}
		s.queries.finish(queryID, QueryStateFailed, nil, queryErr)
		writeQueryError(w, http.StatusUnprocessableEntity, queryID, queryErr)
		return
	}
	s.queries.finish(queryID, QueryStateSucceeded, &result, nil)
	s.config.Metrics.finished("succeeded", time.Since(startedAt), result.RowCount, len(encoded))
	writeJSON(w, http.StatusOK, result)
}

func (s *queryServer) queryStatus(w http.ResponseWriter, r *http.Request) {
	status, ok := s.queries.get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "query_not_found", "query does not exist or has expired")
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *queryServer) cancelQuery(w http.ResponseWriter, r *http.Request) {
	status, ok := s.queries.cancel(r.PathValue("id"), errExplicitCancel)
	if !ok {
		writeError(w, http.StatusNotFound, "query_not_found", "query does not exist or has expired")
		return
	}
	if queryStateTerminal(status.State) {
		writeError(w, http.StatusConflict, "query_not_active", "query is already complete")
		return
	}
	writeJSON(w, http.StatusAccepted, status)
}

func acquire(permit chan struct{}) bool {
	select {
	case permit <- struct{}{}:
		return true
	default:
		return false
	}
}

func release(permit chan struct{}) {
	<-permit
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, apiError{Error: errorBody{Code: code, Message: message}})
}

func writeQueryError(w http.ResponseWriter, status int, queryID string, body *errorBody) {
	writeJSON(w, status, struct {
		QueryID string    `json:"queryId"`
		Error   errorBody `json:"error"`
	}{QueryID: queryID, Error: *body})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func normalizeQueryID(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		marker, err := randomMarker()
		if err != nil {
			return "", fmt.Errorf("generate query id: %w", err)
		}
		return marker, nil
	}
	if len(value) > maxQueryID {
		return "", fmt.Errorf("query id exceeds %d characters", maxQueryID)
	}
	for _, r := range value {
		if r >= 'a' && r <= 'z' ||
			r >= 'A' && r <= 'Z' ||
			r >= '0' && r <= '9' ||
			r == '-' || r == '_' {
			continue
		}
		return "", fmt.Errorf("query id may contain only letters, numbers, hyphens, and underscores")
	}
	return value, nil
}
