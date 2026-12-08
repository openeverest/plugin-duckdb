package query

import (
	"context"
	"encoding/json"
	"io"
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
	var result Result
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.QueryID == "" {
		t.Fatal("query id is empty")
	}
	status := performMethod(handler, http.MethodGet, "/api/v1/queries/"+result.QueryID, "secret", "")
	if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), `"state":"succeeded"`) {
		t.Fatalf("status = %d, body = %s", status.Code, status.Body.String())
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

func TestQueryHandlerAllowsRetryOfTerminalQueryID(t *testing.T) {
	attempts := 0
	handler := testHandler(t, executorFunc(func(context.Context, Request) (Result, error) {
		attempts++
		if attempts == 1 {
			return Result{}, &ExecutionError{Message: "transient failure"}
		}
		return Result{RowsAffected: 1, ProgressKnown: true}, nil
	}))
	body := `{"id":"retryable-run","sql":"INSERT INTO events VALUES (1)","statement":true}`
	first := performRequest(handler, "secret", body)
	if first.Code != http.StatusUnprocessableEntity {
		t.Fatalf("first status = %d, body = %s", first.Code, first.Body.String())
	}
	second := performRequest(handler, "secret", body)
	if second.Code != http.StatusOK || attempts != 2 ||
		!strings.Contains(second.Body.String(), `"progressKnown":true`) {
		t.Fatalf("second status = %d, attempts = %d, body = %s",
			second.Code, attempts, second.Body.String())
	}
}

func TestQueryHandlerEnforcesTimeoutAndCancellation(t *testing.T) {
	handler, err := NewHandler(ServerConfig{
		Executor: executorFunc(func(ctx context.Context, _ Request) (Result, error) {
			<-ctx.Done()
			return Result{}, ErrCanceled
		}),
		Token:             "secret",
		Timeout:           10 * time.Millisecond,
		MaxRows:           10,
		MaxResultBytes:    1024,
		MaxConcurrent:     1,
		MaxConcurrentJobs: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	response := performRequest(handler, "secret", `{"sql":"SELECT 1"}`)
	if response.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestQueryHandlerReturnsDeterministicRetrySignalWhileDraining(t *testing.T) {
	handler := testHandler(t, executorFunc(func(context.Context, Request) (Result, error) {
		t.Fatal("draining endpoint admitted a query")
		return Result{}, nil
	}))
	lifecycle, ok := handler.(Lifecycle)
	if !ok {
		t.Fatal("query handler does not expose lifecycle controls")
	}
	lifecycle.Drain()

	response := performRequest(handler, "secret", `{"sql":"SELECT 1"}`)
	if response.Code != http.StatusServiceUnavailable ||
		response.Header().Get("Retry-After") != "1" ||
		!strings.Contains(response.Body.String(), `"code":"endpoint_draining"`) {
		t.Fatalf("drain status = %d, headers = %v, body = %s",
			response.Code, response.Header(), response.Body.String())
	}
	if lifecycle.Ready() {
		t.Fatal("drained endpoint reported ready")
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
		Token:             "secret",
		Timeout:           time.Second,
		MaxRows:           1,
		MaxResultBytes:    1024,
		MaxConcurrent:     1,
		MaxConcurrentJobs: 1,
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

func TestQueryHandlerReportsAndCancelsActiveQuery(t *testing.T) {
	started := make(chan struct{})
	handler, err := NewHandler(ServerConfig{
		Executor: executorFunc(func(ctx context.Context, _ Request) (Result, error) {
			close(started)
			<-ctx.Done()
			return Result{}, ErrCanceled
		}),
		Token:             "secret",
		Timeout:           time.Second,
		MaxRows:           10,
		MaxResultBytes:    1024,
		MaxConcurrent:     1,
		MaxConcurrentJobs: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	queryDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		queryDone <- performRequest(handler, "secret", `{"id":"cancel-me","sql":"SELECT sleep(1)"}`)
	}()
	<-started

	running := performMethod(
		handler, http.MethodGet, "/api/v1/queries/cancel-me", "secret", "")
	if running.Code != http.StatusOK || !strings.Contains(running.Body.String(), `"state":"running"`) {
		t.Fatalf("running status = %d, body = %s", running.Code, running.Body.String())
	}
	canceled := performMethod(
		handler, http.MethodDelete, "/api/v1/queries/cancel-me", "secret", "")
	if canceled.Code != http.StatusAccepted {
		t.Fatalf("cancel status = %d, body = %s", canceled.Code, canceled.Body.String())
	}
	response := <-queryDone
	if response.Code != http.StatusConflict ||
		!strings.Contains(response.Body.String(), `"code":"query_canceled"`) {
		t.Fatalf("query status = %d, body = %s", response.Code, response.Body.String())
	}
	finished := performMethod(
		handler, http.MethodGet, "/api/v1/queries/cancel-me", "secret", "")
	if finished.Code != http.StatusOK || !strings.Contains(finished.Body.String(), `"state":"canceled"`) {
		t.Fatalf("finished status = %d, body = %s", finished.Code, finished.Body.String())
	}
}

func TestMultiReplicaCancellationSurvivesOwnerDrainAndRoutesOpaqueQueryID(t *testing.T) {
	started := make(chan struct{})
	var serverAURL, serverBURL string
	newRoutedHandler := func(owner string) http.Handler {
		t.Helper()
		handler, err := NewHandler(ServerConfig{
			Executor: executorFunc(func(ctx context.Context, _ Request) (Result, error) {
				if owner != "pod-a" {
					t.Fatalf("query executed on non-owner %q", owner)
				}
				close(started)
				<-ctx.Done()
				return Result{}, ErrCanceled
			}),
			Token:          "secret",
			Timeout:        5 * time.Second,
			MaxRows:        10,
			MaxResultBytes: 1024,
			MaxConcurrent:  1,
			Routing: &RoutingConfig{
				Owner:       owner,
				PeerService: "endpoint-peers",
				Port:        8080,
				Token:       "secret",
				OwnerURL: func(owner string) string {
					if owner == "pod-a" {
						return serverAURL
					}
					return serverBURL
				},
				PeerURLs: func(context.Context) ([]string, error) {
					if owner == "pod-a" {
						return []string{serverBURL}, nil
					}
					return []string{serverAURL}, nil
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return handler
	}

	handlerA := newRoutedHandler("pod-a")
	handlerB := newRoutedHandler("pod-b")
	serverA := httptest.NewServer(handlerA)
	defer serverA.Close()
	serverB := httptest.NewServer(handlerB)
	defer serverB.Close()
	serverAURL, serverBURL = serverA.URL, serverB.URL

	queryDone := make(chan *http.Response, 1)
	go func() {
		request, _ := http.NewRequest(
			http.MethodPost,
			serverAURL+"/api/v1/query",
			strings.NewReader(`{"id":"rollout-query","sql":"SELECT sleep(5)"}`),
		)
		request.Header.Set("Authorization", "Bearer secret")
		response, err := serverA.Client().Do(request)
		if err != nil {
			t.Errorf("submit query: %v", err)
			return
		}
		queryDone <- response
	}()
	<-started

	lifecycle := handlerA.(Lifecycle)
	lifecycle.Drain()
	cancelRequest, _ := http.NewRequest(
		http.MethodDelete,
		serverBURL+"/api/v1/queries/rollout-query",
		nil,
	)
	cancelRequest.Header.Set("Authorization", "Bearer secret")
	cancelResponse, err := serverB.Client().Do(cancelRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer cancelResponse.Body.Close()
	if cancelResponse.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(cancelResponse.Body)
		t.Fatalf("relay cancel status = %d, body = %s", cancelResponse.StatusCode, body)
	}

	response := <-queryDone
	responseBody, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusConflict ||
		!strings.Contains(string(responseBody), `"code":"query_canceled"`) {
		t.Fatalf("owner query status = %d, body = %s", response.StatusCode, responseBody)
	}
	var failure struct {
		QueryID string `json:"queryId"`
	}
	if err := json.Unmarshal(responseBody, &failure); err != nil {
		t.Fatal(err)
	}
	if failure.QueryID == "rollout-query" || !strings.HasPrefix(failure.QueryID, "q1_") {
		t.Fatalf("query ID did not encode opaque ownership: %q", failure.QueryID)
	}
	if strings.Contains(failure.QueryID, "pod-a") {
		t.Fatalf("query ID exposed replica identity: %q", failure.QueryID)
	}

	statusRequest, _ := http.NewRequest(
		http.MethodGet,
		serverBURL+"/api/v1/queries/"+failure.QueryID,
		nil,
	)
	statusRequest.Header.Set("Authorization", "Bearer secret")
	statusResponse, err := serverB.Client().Do(statusRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer statusResponse.Body.Close()
	statusBody, _ := io.ReadAll(statusResponse.Body)
	if statusResponse.StatusCode != http.StatusOK ||
		!strings.Contains(string(statusBody), `"state":"canceled"`) {
		t.Fatalf("relay status = %d, body = %s", statusResponse.StatusCode, statusBody)
	}
}

func TestQueryHandlerRejectsDuplicateAndInvalidQueryIDs(t *testing.T) {
	started := make(chan struct{})
	releaseQuery := make(chan struct{})
	handler, err := NewHandler(ServerConfig{
		Executor: executorFunc(func(context.Context, Request) (Result, error) {
			close(started)
			<-releaseQuery
			return Result{}, nil
		}),
		Token:             "secret",
		Timeout:           time.Second,
		MaxRows:           10,
		MaxResultBytes:    1024,
		MaxConcurrent:     2,
		MaxConcurrentJobs: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		firstDone <- performRequest(handler, "secret", `{"id":"same","sql":"SELECT 1"}`)
	}()
	<-started
	duplicate := performRequest(handler, "secret", `{"id":"same","sql":"SELECT 2"}`)
	if duplicate.Code != http.StatusConflict {
		t.Fatalf("duplicate status = %d, body = %s", duplicate.Code, duplicate.Body.String())
	}
	invalid := performRequest(handler, "secret", `{"id":"bad id","sql":"SELECT 1"}`)
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid id status = %d, body = %s", invalid.Code, invalid.Body.String())
	}
	close(releaseQuery)
	<-firstDone
}

func TestQueryHandlerEnforcesResultByteLimit(t *testing.T) {
	handler, err := NewHandler(ServerConfig{
		Executor: executorFunc(func(context.Context, Request) (Result, error) {
			return Result{
				Columns: []string{"value"},
				Rows:    []map[string]any{{"value": strings.Repeat("x", 256)}},
			}, nil
		}),
		Token:             "secret",
		Timeout:           time.Second,
		MaxRows:           10,
		MaxResultBytes:    128,
		MaxConcurrent:     1,
		MaxConcurrentJobs: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	response := performRequest(handler, "secret", `{"id":"large","sql":"SELECT 1"}`)
	if response.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(response.Body.String(), `"code":"result_too_large"`) {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	status := performMethod(handler, http.MethodGet, "/api/v1/queries/large", "secret", "")
	if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), `"state":"failed"`) {
		t.Fatalf("status = %d, body = %s", status.Code, status.Body.String())
	}
}

func TestQueryHandlerEnforcesJobAndPrincipalLimits(t *testing.T) {
	started := make(chan struct{})
	releaseQuery := make(chan struct{})
	handler, err := NewHandler(ServerConfig{
		Executor: executorFunc(func(ctx context.Context, _ Request) (Result, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			select {
			case <-releaseQuery:
				return Result{Rows: []map[string]any{{"n": 1}, {"n": 2}}}, nil
			case <-ctx.Done():
				return Result{}, ErrCanceled
			}
		}),
		Token: "secret", Timeout: time.Second, MaxRows: 10,
		MaxResultBytes: 1024, MaxConcurrent: 2, MaxConcurrentJobs: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/query", strings.NewReader(`{"sql":"SELECT 1"}`))
		request.Header.Set("Authorization", "Bearer secret")
		request.Header.Set("X-DuckDB-Workload", "job")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		firstDone <- response
	}()
	<-started
	secondRequest := httptest.NewRequest(http.MethodPost, "/api/v1/query", strings.NewReader(`{"sql":"SELECT 2"}`))
	secondRequest.Header.Set("Authorization", "Bearer secret")
	secondRequest.Header.Set("X-DuckDB-Workload", "job")
	second := httptest.NewRecorder()
	handler.ServeHTTP(second, secondRequest)
	if second.Code != http.StatusTooManyRequests ||
		second.Header().Get("Retry-After") != "1" ||
		!strings.Contains(second.Body.String(), `"job_quota_exceeded"`) {
		t.Fatalf("job quota response = %d %q", second.Code, second.Body.String())
	}
	close(releaseQuery)
	<-firstDone

	request := httptest.NewRequest(http.MethodPost, "/api/v1/query", strings.NewReader(`{"sql":"SELECT 1"}`))
	request.Header.Set("Authorization", "Bearer secret")
	request.Header.Set("X-DuckDB-Quota-Max-Rows", "1")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"truncated":true`) {
		t.Fatalf("principal row quota response = %d %q", response.Code, response.Body.String())
	}
}

func testHandler(t *testing.T, executor Executor) http.Handler {
	t.Helper()
	handler, err := NewHandler(ServerConfig{
		Executor:          executor,
		Token:             "secret",
		Timeout:           time.Second,
		MaxRows:           100,
		MaxResultBytes:    1024 * 1024,
		MaxConcurrent:     2,
		MaxConcurrentJobs: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

func performRequest(handler http.Handler, token, body string) *httptest.ResponseRecorder {
	return performMethod(handler, http.MethodPost, "/api/v1/query", token, body)
}

func performMethod(
	handler http.Handler,
	method, path, token, body string,
) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
