package query

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type executorFunc func(context.Context, Request) (Result, error)

func (f executorFunc) Execute(ctx context.Context, request Request) (Result, error) {
	return f(ctx, request)
}

func TestQueryHandlerAuthenticationAndSuccess(t *testing.T) {
	handler := testHandler(t, executorFunc(func(_ context.Context, request Request) (Result, error) {
		if request.SQL != "SELECT $1 AS answer" {
			t.Fatalf("SQL = %q", request.SQL)
		}
		if len(request.Parameters) != 1 || request.Parameters[0].(json.Number).String() != "42" {
			t.Fatalf("parameters = %#v", request.Parameters)
		}
		return Result{
			Columns:  []string{"answer"},
			Rows:     []map[string]any{{"answer": json.Number("42")}},
			RowCount: 1,
		}, nil
	}))

	unauthorized := performRequest(handler, "", `{"sql":"SELECT 1"}`)
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", unauthorized.Code)
	}

	response := performRequest(handler, "secret", `{"sql":"SELECT $1 AS answer","parameters":[42]}`)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"answer":42`) {
		t.Fatalf("response = %s", response.Body.String())
	}
}

func TestQueryHandlerRejectsInvalidBodies(t *testing.T) {
	handler := testHandler(t, executorFunc(func(context.Context, Request) (Result, error) {
		t.Fatal("executor should not be called")
		return Result{}, nil
	}))
	for _, body := range []string{
		``,
		`{"sql":`,
		`{"sql":"SELECT 1","unknown":true}`,
		`{"sql":"SELECT 1"} {}`,
		`{"parameters":[1]}`,
		`{"sql":"SELECT 1"} trailing`,
	} {
		response := performRequest(handler, "secret", body)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("body %q status = %d, response = %s", body, response.Code, response.Body.String())
		}
	}

	tooLarge := `{"sql":"` + strings.Repeat("x", maxRequestBody) + `"}`
	response := performRequest(handler, "secret", tooLarge)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("large body status = %d", response.Code)
	}
}

func TestQueryHandlerEnforcesTimeoutAndCancellation(t *testing.T) {
	handler, err := NewHandler(ServerConfig{
		Executor: executorFunc(func(ctx context.Context, _ Request) (Result, error) {
			<-ctx.Done()
			return Result{}, ErrCanceled
		}),
		Token:         "secret",
		Timeout:       10 * time.Millisecond,
		MaxRows:       10,
		MaxConcurrent: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	response := performRequest(handler, "secret", `{"sql":"SELECT 1"}`)
	if response.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestQueryHandlerBoundsRowsAndConcurrency(t *testing.T) {
	started := make(chan struct{})
	releaseQuery := make(chan struct{})
	var once sync.Once
	handler, err := NewHandler(ServerConfig{
		Executor: executorFunc(func(context.Context, Request) (Result, error) {
			once.Do(func() { close(started) })
			<-releaseQuery
			return Result{Rows: []map[string]any{{"n": 1}, {"n": 2}}, RowCount: 2}, nil
		}),
		Token:         "secret",
		Timeout:       time.Second,
		MaxRows:       1,
		MaxConcurrent: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		firstDone <- performRequest(handler, "secret", `{"sql":"SELECT 1"}`)
	}()
	<-started
	second := performRequest(handler, "secret", `{"sql":"SELECT 2"}`)
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("concurrency status = %d", second.Code)
	}
	close(releaseQuery)
	first := <-firstDone
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d", first.Code)
	}
	var result Result
	if err := json.Unmarshal(first.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Rows) != 1 || result.RowCount != 1 || !result.Truncated {
		t.Fatalf("bounded result = %#v", result)
	}
}

func TestQueryHandlerRejectsReadOnlyViolation(t *testing.T) {
	handler := testHandler(t, executorFunc(func(context.Context, Request) (Result, error) {
		return Result{}, &ReadOnlyError{Statement: "DELETE"}
	}))
	response := performRequest(handler, "secret", `{"sql":"DELETE FROM records"}`)
	if response.Code != http.StatusForbidden {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"code":"read_only"`) {
		t.Fatalf("body = %s", response.Body.String())
	}
}

func testHandler(t *testing.T, executor Executor) http.Handler {
	t.Helper()
	handler, err := NewHandler(ServerConfig{
		Executor:      executor,
		Token:         "secret",
		Timeout:       time.Second,
		MaxRows:       100,
		MaxConcurrent: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

func performRequest(handler http.Handler, token, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/api/v1/query", strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
