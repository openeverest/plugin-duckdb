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

const maxRequestBody = 1024 * 1024

type ServerConfig struct {
	Executor      Executor
	Token         string
	Timeout       time.Duration
	MaxRows       int64
	MaxConcurrent int
}

type apiError struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type queryServer struct {
	config ServerConfig
	permit chan struct{}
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
	if config.MaxConcurrent <= 0 {
		return nil, fmt.Errorf("max concurrent queries must be positive")
	}
	server := &queryServer{
		config: config,
		permit: make(chan struct{}, config.MaxConcurrent),
	}
	return server.authenticate(http.HandlerFunc(server.query)), nil
}

func (s *queryServer) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "Bearer "
		header := r.Header.Get("Authorization")
		if !strings.HasPrefix(header, prefix) ||
			subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(header, prefix)), []byte(s.config.Token)) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized", "a valid bearer token is required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *queryServer) query(w http.ResponseWriter, r *http.Request) {
	if !acquire(s.permit) {
		writeError(w, http.StatusTooManyRequests, "too_many_requests", "query concurrency limit reached")
		return
	}
	defer release(s.permit)

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	var request Request
	if err := decoder.Decode(&request); err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds the limit")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must be a JSON object with SQL and parameters")
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must contain one JSON object")
		return
	}
	if strings.TrimSpace(request.SQL) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "sql is required")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.config.Timeout)
	defer cancel()
	result, err := s.config.Executor.Execute(ctx, request)
	if err != nil {
		switch {
		case errors.Is(err, ErrCanceled):
			if r.Context().Err() != nil {
				return
			}
			writeError(w, http.StatusGatewayTimeout, "query_timeout", "query exceeded the configured timeout")
		case errors.Is(err, ErrUnavailable):
			writeError(w, http.StatusServiceUnavailable, "runtime_unavailable", "query runtime is unavailable")
		default:
			var executionError *ExecutionError
			if errors.As(err, &executionError) {
				writeError(w, http.StatusUnprocessableEntity, "query_failed", executionError.Message)
				return
			}
			var readOnlyError *ReadOnlyError
			if errors.As(err, &readOnlyError) {
				writeError(
					w,
					http.StatusForbidden,
					"read_only",
					fmt.Sprintf("read-only endpoints reject %s statements", readOnlyError.Statement),
				)
				return
			}
			writeError(w, http.StatusInternalServerError, "query_failed", "query execution failed")
		}
		return
	}
	if int64(len(result.Rows)) > s.config.MaxRows {
		result.Rows = result.Rows[:s.config.MaxRows]
		result.RowCount = len(result.Rows)
		result.Truncated = true
	}
	writeJSON(w, http.StatusOK, result)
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

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
