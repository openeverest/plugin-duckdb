package query

import (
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
	metrics.rejected()

	if got := testutil.ToFloat64(metrics.active); got != 0 {
		t.Fatalf("active queries = %v", got)
	}
	if got := testutil.ToFloat64(metrics.queries.WithLabelValues("succeeded")); got != 1 {
		t.Fatalf("successful queries = %v", got)
	}
	if got := testutil.ToFloat64(metrics.queries.WithLabelValues("rejected")); got != 1 {
		t.Fatalf("rejected queries = %v", got)
	}
	if count := testutil.CollectAndCount(metrics.duration); count != 1 {
		t.Fatalf("duration metric families = %d", count)
	}
}
