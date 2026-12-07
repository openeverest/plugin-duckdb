package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

var (
	duckDBJobs = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "duckdb_jobs",
		Help: "Current DuckDB jobs by phase.",
	}, []string{"phase"})
	duckDBJobRuns = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "duckdb_job_runs_total",
		Help: "DuckDB job runs reaching a terminal state.",
	}, []string{"outcome"})
	duckDBJobQuotaRejections = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "duckdb_job_quota_rejections_total",
		Help: "DuckDB jobs delayed by the endpoint concurrency quota.",
	})
)

func init() {
	metrics.Registry.MustRegister(duckDBJobs, duckDBJobRuns, duckDBJobQuotaRejections)
}

func recordJobMetrics(job, previous *duckdbv1alpha1.DuckDBJob) {
	if previous != nil && previous.Status.Phase != "" {
		duckDBJobs.WithLabelValues(string(previous.Status.Phase)).Dec()
	}
	if job.Status.Phase != "" {
		duckDBJobs.WithLabelValues(string(job.Status.Phase)).Inc()
	}
	if previous == nil || job.Status.SucceededRuns > previous.Status.SucceededRuns {
		duckDBJobRuns.WithLabelValues("succeeded").Add(float64(job.Status.SucceededRuns - metricSucceeded(previous)))
	}
	if previous == nil || job.Status.FailedRuns > previous.Status.FailedRuns {
		duckDBJobRuns.WithLabelValues("failed").Add(float64(job.Status.FailedRuns - metricFailed(previous)))
	}
}

func metricSucceeded(job *duckdbv1alpha1.DuckDBJob) int32 {
	if job == nil {
		return 0
	}
	return job.Status.SucceededRuns
}

func metricFailed(job *duckdbv1alpha1.DuckDBJob) int32 {
	if job == nil {
		return 0
	}
	return job.Status.FailedRuns
}
