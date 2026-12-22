package query

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxRequestBody    = 1024 * 1024
	maxQueryID        = 512
	maxIdempotencyKey = 256
)

var errExplicitCancel = errors.New("query explicitly canceled")

type ServerConfig struct {
	Executor          Executor
	Token             string
	Timeout           time.Duration
	MaxRows           int64
	MaxResultBytes    int64
	MaxConcurrent     int
	MaxConcurrentJobs int
	Metrics           *Metrics
	Routing           *RoutingConfig
}

type apiError struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type queryServer struct {
	config    ServerConfig
	permit    chan struct{}
	jobPermit chan struct{}
	queries   *queryRegistry
	draining  atomic.Bool
	router    *queryRouter
}

type Lifecycle interface {
	Drain()
	Ready() bool
}

type managedHandler struct {
	http.Handler
	server *queryServer
}

func (h *managedHandler) Drain() {
	h.server.Drain()
}

func (h *managedHandler) Ready() bool {
	return h.server.Ready()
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
	if config.MaxConcurrentJobs < 0 {
		return nil, fmt.Errorf("max concurrent jobs must be positive")
	}
	if config.MaxConcurrentJobs == 0 {
		config.MaxConcurrentJobs = 2
	}
	server := &queryServer{
		config:    config,
		permit:    make(chan struct{}, config.MaxConcurrent),
		jobPermit: make(chan struct{}, config.MaxConcurrentJobs),
		queries:   newQueryRegistry(),
	}
	if config.Routing != nil {
		router, err := newQueryRouter(*config.Routing)
		if err != nil {
			return nil, err
		}
		server.router = router
	}
	mux := http.NewServeMux()
	mux.Handle("POST /api/v1/query", http.HandlerFunc(server.query))
	mux.Handle("POST /api/v1/upload", http.HandlerFunc(server.upload))
	mux.Handle("GET /api/v1/queries/{id}", http.HandlerFunc(server.queryStatus))
	mux.Handle("DELETE /api/v1/queries/{id}", http.HandlerFunc(server.cancelQuery))
	return &managedHandler{
		Handler: server.authenticate(mux),
		server:  server,
	}, nil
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

func (s *queryServer) Drain() {
	s.draining.Store(true)
}

func (s *queryServer) Ready() bool {
	return !s.draining.Load()
}

func (s *queryServer) query(w http.ResponseWriter, r *http.Request) {
	if !s.Ready() {
		w.Header().Set("Retry-After", "1")
		s.config.Metrics.rejected()
		writeError(
			w,
			http.StatusServiceUnavailable,
			"endpoint_draining",
			"query endpoint is draining; retry on the endpoint Service",
		)
		return
	}
	limits, err := s.requestLimits(r)
	if err != nil {
		s.config.Metrics.rejectedQuota("invalid")
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "quota_exceeded", "query quota is invalid")
		return
	}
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
	logicalID, err := normalizeQueryID(request.ID)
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
	publicID := logicalID
	if s.router != nil {
		publicID, err = s.router.encode(logicalID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "routing_failed", "query ownership could not be encoded")
			return
		}
	}
	if !acquire(s.permit) {
		s.config.Metrics.rejectedQuota("endpoint")
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "quota_exceeded", "endpoint query concurrency limit reached")
		return
	}
	defer release(s.permit)
	isJob := r.Header.Get("X-DuckDB-Workload") == "job"
	request.TrustedJob = isJob
	if isJob {
		if !acquire(s.jobPermit) {
			s.config.Metrics.rejectedQuota("job")
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusTooManyRequests, "job_quota_exceeded",
				"endpoint job concurrency limit reached")
			return
		}
		defer release(s.jobPermit)
	}

	cancelContext, cancelCause := context.WithCancelCause(r.Context())
	ctx, cancelTimeout := context.WithTimeout(cancelContext, limits.timeout)
	defer cancelTimeout()
	defer cancelCause(nil)
	if !s.queries.start(logicalID, cancelCause) {
		s.config.Metrics.rejected()
		writeError(w, http.StatusConflict, "query_id_conflict", "query id is already in use")
		return
	}
	startedAt := time.Now()
	s.config.Metrics.started()
	outcome := "failed"
	resultRows, resultBytes := 0, 0
	defer func() {
		s.config.Metrics.finished(outcome, time.Since(startedAt), resultRows, resultBytes)
	}()
	result, err := s.config.Executor.Execute(ctx, request)
	if err != nil {
		switch {
		case errors.Is(err, ErrCanceled):
			if r.Context().Err() != nil {
				outcome = "canceled"
				s.queries.finish(logicalID, QueryStateCanceled, nil,
					&errorBody{Code: "query_canceled", Message: "query client disconnected"})
				return
			}
			if errors.Is(context.Cause(ctx), errExplicitCancel) {
				outcome = "canceled"
				queryErr := &errorBody{Code: "query_canceled", Message: "query was canceled"}
				s.queries.finish(logicalID, QueryStateCanceled, nil, queryErr)
				writeQueryError(w, http.StatusConflict, publicID, queryErr)
				return
			}
			outcome = "timed_out"
			queryErr := &errorBody{Code: "query_timeout", Message: "query exceeded the configured timeout"}
			s.queries.finish(logicalID, QueryStateTimedOut, nil, queryErr)
			writeQueryError(w, http.StatusGatewayTimeout, publicID, queryErr)
		case errors.Is(err, ErrUnavailable):
			queryErr := &errorBody{Code: "runtime_unavailable", Message: "query runtime is unavailable"}
			s.queries.finish(logicalID, QueryStateFailed, nil, queryErr)
			writeQueryError(w, http.StatusServiceUnavailable, publicID, queryErr)
		default:
			var executionError *ExecutionError
			if errors.As(err, &executionError) {
				queryErr := &errorBody{Code: "query_failed", Message: executionError.Message}
				s.queries.finish(logicalID, QueryStateFailed, nil, queryErr)
				writeQueryError(w, http.StatusUnprocessableEntity, publicID, queryErr)
				return
			}
			queryErr := &errorBody{Code: "query_failed", Message: "query execution failed"}
			s.queries.finish(logicalID, QueryStateFailed, nil, queryErr)
			writeQueryError(w, http.StatusInternalServerError, publicID, queryErr)
		}
		return
	}
	if int64(len(result.Rows)) > limits.maxRows {
		result.Rows = result.Rows[:limits.maxRows]
		result.RowCount = len(result.Rows)
		result.Truncated = true
	}
	result.QueryID = publicID
	encoded, err := json.Marshal(result)
	if err != nil {
		queryErr := &errorBody{Code: "query_failed", Message: "query result could not be encoded"}
		s.queries.finish(logicalID, QueryStateFailed, nil, queryErr)
		writeQueryError(w, http.StatusInternalServerError, publicID, queryErr)
		return
	}
	if int64(len(encoded)) > limits.maxResultBytes {
		resultBytes = len(encoded)
		w.Header().Set("X-DuckDB-Usage-Bytes", strconv.Itoa(len(encoded)))
		queryErr := &errorBody{Code: "result_too_large", Message: "query result exceeds the configured byte limit"}
		s.queries.finish(logicalID, QueryStateFailed, nil, queryErr)
		writeQueryError(w, http.StatusUnprocessableEntity, publicID, queryErr)
		return
	}
	s.queries.finish(logicalID, QueryStateSucceeded, &result, nil)
	outcome = "succeeded"
	resultRows = result.RowCount
	resultBytes = len(encoded)
	w.Header().Set("X-DuckDB-Usage-Rows", strconv.FormatInt(int64(result.RowCount), 10))
	w.Header().Set("X-DuckDB-Usage-Bytes", strconv.Itoa(len(encoded)))
	writeJSON(w, http.StatusOK, result)
}

type requestLimits struct {
	timeout        time.Duration
	maxRows        int64
	maxResultBytes int64
}

func (s *queryServer) requestLimits(r *http.Request) (requestLimits, error) {
	limits := requestLimits{
		timeout:        s.config.Timeout,
		maxRows:        s.config.MaxRows,
		maxResultBytes: s.config.MaxResultBytes,
	}
	if raw := r.Header.Get("X-DuckDB-Quota-Timeout"); raw != "" {
		value, err := time.ParseDuration(raw)
		if err != nil || value <= 0 || value > limits.timeout {
			return requestLimits{}, fmt.Errorf("invalid query timeout quota")
		}
		limits.timeout = value
	}
	for raw, setter := range map[string]func(int64) error{
		"X-DuckDB-Quota-Max-Rows": func(value int64) error {
			if value <= 0 || value > limits.maxRows {
				return fmt.Errorf("invalid result row quota")
			}
			limits.maxRows = value
			return nil
		},
		"X-DuckDB-Quota-Max-Bytes": func(value int64) error {
			if value <= 0 || value > limits.maxResultBytes {
				return fmt.Errorf("invalid result byte quota")
			}
			limits.maxResultBytes = value
			return nil
		},
	} {
		if value := r.Header.Get(raw); value != "" {
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return requestLimits{}, err
			}
			if err := setter(parsed); err != nil {
				return requestLimits{}, err
			}
		}
	}
	return limits, nil
}

func (s *queryServer) queryStatus(w http.ResponseWriter, r *http.Request) {
	publicID := r.PathValue("id")
	localID := publicID
	if s.router != nil {
		route, ok := s.router.decode(publicID)
		if ok {
			forwarded, err := s.router.forwardOwned(w, r, route.Owner)
			if forwarded {
				if err == nil {
					return
				}
				relayed, relayErr := s.router.forwardToPeers(w, r)
				if relayed {
					return
				}
				if relayErr != nil && !errors.Is(relayErr, errQueryNotOwned) {
					w.Header().Set("Retry-After", "1")
					writeError(w, http.StatusServiceUnavailable, "query_owner_unavailable",
						"the query owner is unavailable; retry the request")
					return
				}
				writeError(w, http.StatusNotFound, "query_not_found",
					"query does not exist or has expired")
				return
			}
			localID = route.ID
		}
	}
	status, ok := s.queries.get(localID)
	if !ok {
		if s.router != nil {
			forwarded, err := s.router.forwardToPeers(w, r)
			if forwarded {
				return
			}
			if err != nil && !errors.Is(err, errQueryNotOwned) {
				w.Header().Set("Retry-After", "1")
				writeError(w, http.StatusServiceUnavailable, "query_owner_unavailable",
					"the query owner could not be reached; retry the request")
				return
			}
		}
		writeError(w, http.StatusNotFound, "query_not_found", "query does not exist or has expired")
		return
	}
	status.ID = publicID
	writeJSON(w, http.StatusOK, status)
}

func (s *queryServer) cancelQuery(w http.ResponseWriter, r *http.Request) {
	publicID := r.PathValue("id")
	localID := publicID
	if s.router != nil {
		route, ok := s.router.decode(publicID)
		if ok {
			forwarded, err := s.router.forwardOwned(w, r, route.Owner)
			if forwarded {
				if err == nil {
					return
				}
				relayed, relayErr := s.router.forwardToPeers(w, r)
				if relayed {
					return
				}
				if relayErr != nil && !errors.Is(relayErr, errQueryNotOwned) {
					w.Header().Set("Retry-After", "1")
					writeError(w, http.StatusServiceUnavailable, "query_owner_unavailable",
						"the query owner is unavailable; retry the request")
					return
				}
				writeError(w, http.StatusNotFound, "query_not_found",
					"query does not exist or has expired")
				return
			}
			localID = route.ID
		}
	}
	status, ok := s.queries.cancel(localID, errExplicitCancel)
	if !ok {
		if s.router != nil {
			forwarded, err := s.router.forwardToPeers(w, r)
			if forwarded {
				return
			}
			if err != nil && !errors.Is(err, errQueryNotOwned) {
				w.Header().Set("Retry-After", "1")
				writeError(w, http.StatusServiceUnavailable, "query_owner_unavailable",
					"the query owner could not be reached; retry the request")
				return
			}
		}
		writeError(w, http.StatusNotFound, "query_not_found", "query does not exist or has expired")
		return
	}
	if queryStateTerminal(status.State) {
		writeError(w, http.StatusConflict, "query_not_active", "query is already complete")
		return
	}
	status.ID = publicID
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
