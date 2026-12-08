package query

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestMetricsExposeBoundedQueryOutcomes(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)
	metrics.started()
	metrics.finished("succeeded", 25*time.Millisecond, 3, 128)
	metrics.rejectedQuota("identity")

	if got := testutil.ToFloat64(metrics.active); got != 0 {
		t.Fatalf("active queries = %v", got)
	}

	if got := testutil.ToFloat64(metrics.queries.WithLabelValues("succeeded")); got != 1 {
		t.Fatalf("successful queries = %v", got)
	}
	if got := testutil.ToFloat64(metrics.queries.WithLabelValues("rejected")); got != 1 {
		t.Fatalf("rejected queries = %v", got)
	}
	if got := testutil.ToFloat64(metrics.quotaRejected.WithLabelValues("identity")); got != 1 {
		t.Fatalf("quota rejections = %v", got)
	}
	if count := testutil.CollectAndCount(metrics.duration); count != 1 {
		t.Fatalf("duration metric families = %d", count)
	}
}

func TestQueryMetricsFinishOnEveryExecutionError(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)
	handler, err := NewHandler(ServerConfig{
		Executor: executorFunc(func(context.Context, Request) (Result, error) {
			return Result{}, &ExecutionError{Message: "failed"}
		}),
		Token: "secret", Timeout: time.Second, MaxRows: 10,
		MaxResultBytes: 1024, MaxConcurrent: 1, Metrics: metrics,
	})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(
		http.MethodPost, "/api/v1/query", strings.NewReader(`{"sql":"SELECT 1"}`),
	)
	request.Header.Set("Authorization", "Bearer secret")
	handler.ServeHTTP(httptest.NewRecorder(), request)
	if got := testutil.ToFloat64(metrics.active); got != 0 {
		t.Fatalf("active queries = %v", got)
	}
	if got := testutil.ToFloat64(metrics.queries.WithLabelValues("failed")); got != 1 {
		t.Fatalf("failed queries = %v", got)
	}
}
