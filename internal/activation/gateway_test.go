package activation

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	warehousepostgres "github.com/openeverest/plugin-duckdb/internal/postgres"
)

func TestGatewayBuffersUntilWorkerIsReady(t *testing.T) {
	t.Parallel()

	var ready atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/readyz":
			if !ready.Load() {
				http.Error(w, "sleeping", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/api/v1/query":
			_, _ = io.WriteString(w, `{"queryId":"q1"}`)
		default:
			http.NotFound(w, request)
		}
	}))
	defer target.Close()
	gateway, err := NewGateway(Config{
		TargetURL:      target.URL,
		Token:          "token",
		StartupTimeout: 2 * time.Second,
		PollInterval:   10 * time.Millisecond,
		ReadyCache:     5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/query", strings.NewReader(`{"sql":"SELECT 1"}`))
		request.Header.Set("Authorization", "Bearer token")
		recorder := httptest.NewRecorder()
		gateway.Handler().ServeHTTP(recorder, request)
		result <- recorder
	}()
	deadline := time.Now().Add(time.Second)
	for gateway.demand.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	metricsRequest := httptest.NewRequest(http.MethodGet, "/activation/metrics", nil)
	metricsResponse := httptest.NewRecorder()
	gateway.Handler().ServeHTTP(metricsResponse, metricsRequest)
	var metrics Metrics
	if err := json.Unmarshal(metricsResponse.Body.Bytes(), &metrics); err != nil {
		t.Fatal(err)
	}
	if metrics.Demand != 1 || metrics.Waiting != 1 || metrics.Activations != 1 {
		t.Fatalf("activation metrics = %+v", metrics)
	}
	ready.Store(true)
	select {
	case response := <-result:
		if response.Code != http.StatusOK || response.Body.String() != `{"queryId":"q1"}` {
			t.Fatalf("response = %d %s", response.Code, response.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("buffered request did not complete")
	}
}

func TestGatewayReturnsExplicitActivationTimeout(t *testing.T) {
	t.Parallel()

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "sleeping", http.StatusServiceUnavailable)
	}))
	defer target.Close()
	gateway, err := NewGateway(Config{
		TargetURL:      target.URL,
		Token:          "token",
		StartupTimeout: 50 * time.Millisecond,
		PollInterval:   5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/v1/query", nil)
	request.Header.Set("Authorization", "Bearer token")
	gateway.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusServiceUnavailable ||
		!strings.Contains(recorder.Body.String(), "worker_activation_timeout") ||
		recorder.Header().Get("Retry-After") != "1" {
		t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestGatewayHonorsCanceledRequest(t *testing.T) {
	t.Parallel()

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "sleeping", http.StatusServiceUnavailable)
	}))
	defer target.Close()
	gateway, err := NewGateway(Config{
		TargetURL:      target.URL,
		Token:          "token",
		StartupTimeout: time.Second,
		PollInterval:   5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	request := httptest.NewRequest(http.MethodPost, "/api/v1/query", nil).WithContext(ctx)
	request.Header.Set("Authorization", "Bearer token")
	cancel()
	recorder := httptest.NewRecorder()
	gateway.Handler().ServeHTTP(recorder, request)
	if gateway.demand.Load() != 0 || recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("demand=%d response=%d", gateway.demand.Load(), recorder.Code)
	}
}

func TestGatewayRejectsUnauthenticatedActivation(t *testing.T) {
	t.Parallel()

	targetCalls := atomic.Int64{}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	gateway, err := NewGateway(Config{
		TargetURL: target.URL,
		Token:     "token",
	})
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	gateway.Handler().ServeHTTP(
		recorder,
		httptest.NewRequest(http.MethodPost, "/api/v1/query", nil),
	)
	if recorder.Code != http.StatusUnauthorized || gateway.demand.Load() != 0 ||
		targetCalls.Load() != 0 {
		t.Fatalf("response=%d demand=%d targetCalls=%d",
			recorder.Code, gateway.demand.Load(), targetCalls.Load())
	}
}

func TestPostgresSessionSurvivesSleepingWorker(t *testing.T) {
	t.Parallel()

	const token = "warehouse-token"
	var ready atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/readyz":
			if !ready.Load() {
				http.Error(w, "sleeping", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/api/v1/query":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w,
				`{"queryId":"q1","columns":["value"],"rows":[{"value":42}],"rowCount":1}`)
		default:
			http.NotFound(w, request)
		}
	}))
	defer target.Close()
	gateway, err := NewGateway(Config{
		TargetURL:      target.URL,
		Token:          token,
		StartupTimeout: 2 * time.Second,
		PollInterval:   10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	postgresServer, err := warehousepostgres.NewServer(warehousepostgres.ServerConfig{
		Handler: gateway.Handler(),
		Token:   token,
	})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- postgresServer.Serve(listener)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = postgresServer.Shutdown(ctx)
		<-serveDone
	})

	connectionURL := fmt.Sprintf(
		"postgres://openeverest:%s@%s/ducklake?sslmode=disable",
		url.QueryEscape(token),
		listener.Addr().String(),
	)
	conn, err := pgx.Connect(t.Context(), connectionURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())

	result := make(chan error, 1)
	go func() {
		var value int64
		result <- conn.QueryRow(t.Context(), "SELECT 42 AS value").Scan(&value)
	}()
	deadline := time.Now().Add(time.Second)
	for gateway.demand.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if gateway.demand.Load() != 1 {
		t.Fatalf("demand = %d, want 1", gateway.demand.Load())
	}
	ready.Store(true)
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("PostgreSQL query did not resume after worker activation")
	}
}
