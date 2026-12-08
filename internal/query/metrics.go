package query

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type Metrics struct {
	active        prometheus.Gauge
	queries       *prometheus.CounterVec
	duration      prometheus.Histogram
	rows          prometheus.Histogram
	resultBytes   prometheus.Histogram
	quotaRejected *prometheus.CounterVec
}

func NewMetrics(registerer prometheus.Registerer) *Metrics {
	active := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "duckdb_queries_active",
		Help: "Number of DuckDB queries currently executing.",
	})
	queries := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "duckdb_queries_total",
		Help: "DuckDB query outcomes.",
	}, []string{"outcome"})
	duration := prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "duckdb_query_duration_seconds",
		Help:    "DuckDB query execution duration.",
		Buckets: prometheus.DefBuckets,
	})
	rows := prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "duckdb_query_result_rows",
		Help:    "Rows returned by successful DuckDB queries.",
		Buckets: []float64{0, 1, 10, 100, 1000, 10000},
	})
	resultBytes := prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "duckdb_query_result_bytes",
		Help:    "Response bytes returned by successful DuckDB queries.",
		Buckets: prometheus.ExponentialBuckets(128, 4, 9),
	})
	quotaRejected := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "duckdb_quota_rejections_total",
		Help: "DuckDB admissions rejected by quota scope.",
	}, []string{"scope"})
	registerer.MustRegister(active, queries, duration, rows, resultBytes, quotaRejected)
	return &Metrics{
		active:        active,
		queries:       queries,
		duration:      duration,
		rows:          rows,
		resultBytes:   resultBytes,
		quotaRejected: quotaRejected,
	}
}

func (m *Metrics) rejectedQuota(scope string) {
	if m != nil {
		m.rejected()
		m.quotaRejected.WithLabelValues(scope).Inc()
	}
}

func (m *Metrics) started() {
	if m != nil {
		m.active.Inc()
	}
}

func (m *Metrics) finished(outcome string, duration time.Duration, rowCount, bytes int) {
	if m == nil {
		return
	}
	m.active.Dec()
	m.queries.WithLabelValues(outcome).Inc()
	m.duration.Observe(duration.Seconds())
	if outcome == "succeeded" {
		m.rows.Observe(float64(rowCount))
		m.resultBytes.Observe(float64(bytes))
	}
}

func (m *Metrics) rejected() {
	if m != nil {
		m.queries.WithLabelValues("rejected").Inc()
	}
}
