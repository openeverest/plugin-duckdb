package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/quota"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	gatewayQueryUsage = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "duckdb_gateway_usage_total",
		Help: "Redacted DuckDB query accounting by bounded usage scope and outcome.",
	}, []string{"scope", "outcome"})
	gatewayQueryDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "duckdb_gateway_query_duration_seconds",
		Help: "DuckDB gateway query durations by bounded usage scope.",
	}, []string{"scope"})
	gatewayQueryRows = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "duckdb_gateway_result_rows_total",
		Help: "DuckDB gateway result rows by bounded usage scope.",
	}, []string{"scope"})
	gatewayQueryBytes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "duckdb_gateway_result_bytes_total",
		Help: "DuckDB gateway result bytes by bounded usage scope.",
	}, []string{"scope"})
	gatewayQueriesActive = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "duckdb_gateway_queries_active",
		Help: "Active DuckDB queries by bounded usage scope.",
	}, []string{"scope"})
)

func init() {
	prometheus.MustRegister(
		gatewayQueryUsage, gatewayQueryDuration, gatewayQueryRows, gatewayQueryBytes,
		gatewayQueriesActive,
	)
}

const (
	defaultNamespaceConcurrent = 32
	defaultInstanceConcurrent  = 16
	defaultIdentityConcurrent  = 2
	defaultGroupConcurrent     = 8
)

type gatewayQuotas struct {
	namespace quota.Limits
	instance  quota.Limits
	identity  quota.Limits
	group     quota.Limits
}

func quotasFromEnvironment() gatewayQuotas {
	return gatewayQuotas{
		namespace: quota.Limits{
			MaxConcurrent:  envInt32("DUCKDB_QUOTA_NAMESPACE_MAX_CONCURRENT", defaultNamespaceConcurrent),
			Timeout:        envDuration("DUCKDB_QUOTA_NAMESPACE_MAX_DURATION", 2*time.Minute),
			MaxResultRows:  envInt64("DUCKDB_QUOTA_NAMESPACE_MAX_ROWS", 1_000_000),
			MaxResultBytes: envInt64("DUCKDB_QUOTA_NAMESPACE_MAX_BYTES", 8*1024*1024),
		},
		instance: quota.Limits{
			MaxConcurrent:  envInt32("DUCKDB_QUOTA_INSTANCE_MAX_CONCURRENT", defaultInstanceConcurrent),
			Timeout:        envDuration("DUCKDB_QUOTA_INSTANCE_MAX_DURATION", time.Minute),
			MaxResultRows:  envInt64("DUCKDB_QUOTA_INSTANCE_MAX_ROWS", 100_000),
			MaxResultBytes: envInt64("DUCKDB_QUOTA_INSTANCE_MAX_BYTES", 8*1024*1024),
		},
		identity: quota.Limits{
			MaxConcurrent:  envInt32("DUCKDB_QUOTA_IDENTITY_MAX_CONCURRENT", defaultIdentityConcurrent),
			Timeout:        envDuration("DUCKDB_QUOTA_IDENTITY_MAX_DURATION", 30*time.Second),
			MaxResultRows:  envInt64("DUCKDB_QUOTA_IDENTITY_MAX_ROWS", 1000),
			MaxResultBytes: envInt64("DUCKDB_QUOTA_IDENTITY_MAX_BYTES", 4*1024*1024),
		},
		group: quota.Limits{
			MaxConcurrent:  envInt32("DUCKDB_QUOTA_GROUP_MAX_CONCURRENT", defaultGroupConcurrent),
			Timeout:        envDuration("DUCKDB_QUOTA_GROUP_MAX_DURATION", time.Minute),
			MaxResultRows:  envInt64("DUCKDB_QUOTA_GROUP_MAX_ROWS", 10_000),
			MaxResultBytes: envInt64("DUCKDB_QUOTA_GROUP_MAX_BYTES", 8*1024*1024),
		},
	}
}

func envInt32(name string, fallback int32) int32 {
	raw := os.Getenv(name)
	value, err := strconv.ParseInt(raw, 10, 32)
	if raw == "" || err != nil || value <= 0 {
		return fallback
	}
	return int32(value)
}

func envInt64(name string, fallback int64) int64 {
	raw := os.Getenv(name)
	value, err := strconv.ParseInt(raw, 10, 64)
	if raw == "" || err != nil || value <= 0 {
		return fallback
	}
	return value
}

func envDuration(name string, fallback time.Duration) time.Duration {
	raw := os.Getenv(name)
	value, err := time.ParseDuration(raw)
	if raw == "" || err != nil || value <= 0 {
		return fallback
	}
	return value
}

func endpointQuota(endpoint *duckdbv1alpha1.DuckDBEndpoint) quota.Limits {
	timeout := endpoint.Spec.Query.Timeout.Duration
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	rows := endpoint.Spec.Query.MaxResultRows
	if rows == 0 {
		rows = 1000
	}
	bytes := endpoint.Spec.Query.MaxResultBytes
	if bytes == 0 {
		bytes = 4 * 1024 * 1024
	}
	concurrent := endpoint.Spec.Query.MaxConcurrent
	if concurrent == 0 {
		concurrent = 4
	}
	return quota.Limits{
		MaxConcurrent: concurrent, Timeout: timeout,
		MaxResultRows: rows, MaxResultBytes: bytes,
	}
}

func configuredQuota(value duckdbv1alpha1.QueryQuota, fallback quota.Limits) quota.Limits {
	return quota.Tightest(fallback, quota.Limits{
		MaxConcurrent:  value.MaxConcurrent,
		Timeout:        value.Timeout.Duration,
		MaxResultRows:  value.MaxResultRows,
		MaxResultBytes: value.MaxResultBytes,
	})
}

func (s *backendServer) acquireQueryQuota(
	r *http.Request,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	instance duckLakeInstance,
	identity callerIdentity,
) (*quota.Lease, quota.Limits, error) {
	identityLimits := configuredQuota(endpoint.Spec.Quotas.Identity, s.quotas.identity)
	groupLimits := configuredQuota(endpoint.Spec.Quotas.Group, s.quotas.group)
	identityLimits = quota.Tightest(identityLimits, endpointQuota(endpoint))
	groupLimits = quota.Tightest(groupLimits, endpointQuota(endpoint))
	dimensions := []quota.Dimension{
		{Scope: quota.ScopeEndpoint, Key: endpoint.Namespace + "/" + endpoint.Name, Limits: endpointQuota(endpoint)},
		{Scope: quota.ScopeNamespace, Key: endpoint.Namespace, Limits: s.quotas.namespace},
		{Scope: quota.ScopeInstance, Key: endpoint.Namespace + "/" + instance.Name, Limits: s.quotas.instance},
		{Scope: quota.ScopeIdentity, Key: identity.Subject, Limits: identityLimits},
	}
	for _, group := range identity.Groups {
		dimensions = append(dimensions, quota.Dimension{
			Scope: quota.ScopeGroup, Key: group, Limits: groupLimits,
		})
	}
	lease, err := s.quotaManager.Acquire(r.Context(), dimensions)
	if err != nil {
		return nil, quota.Limits{}, err
	}
	return lease, quota.Tightest(identityLimits, groupLimits, endpointQuota(endpoint),
		s.quotas.namespace, s.quotas.instance), nil
}

type requestQuotaContextKey struct{}

func withRequestQuota(r *http.Request, limits quota.Limits) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), requestQuotaContextKey{}, limits))
}

func redactedSubject(identity callerIdentity) string {
	sum := sha256.Sum256([]byte(identity.Subject))
	return "sha256:" + hex.EncodeToString(sum[:])[:16]
}

func quotaErrorResponse(w http.ResponseWriter, err error) {
	w.Header().Set("Retry-After", "1")
	if limit, ok := err.(*quota.Error); ok {
		apiError(w, http.StatusTooManyRequests,
			fmt.Sprintf("%s query quota is exhausted; retry later", limit.Scope))
		return
	}
	apiError(w, http.StatusTooManyRequests, "query quota is exhausted; retry later")
}

func gatewayAccounting(outcome string, duration time.Duration, rows, bytes int) {
	for _, scope := range []string{"endpoint", "namespace", "instance", "identity", "group"} {
		gatewayQueryUsage.WithLabelValues(scope, outcome).Inc()
		if duration > 0 {
			gatewayQueryDuration.WithLabelValues(scope).Observe(duration.Seconds())
		}

		if rows > 0 {
			gatewayQueryRows.WithLabelValues(scope).Add(float64(rows))
		}
		if bytes > 0 {
			gatewayQueryBytes.WithLabelValues(scope).Add(float64(bytes))
		}
	}
}

func gatewayQueryActive(delta float64) {
	for _, scope := range []string{"endpoint", "namespace", "instance", "identity", "group"} {
		gatewayQueriesActive.WithLabelValues(scope).Add(delta)
	}
}
