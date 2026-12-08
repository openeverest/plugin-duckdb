package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

var endpointReplicaGauge = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "duckdb_endpoint_replicas",
		Help: "Desired and ready DuckDB endpoint read replicas.",
	},
	[]string{"namespace", "endpoint", "state"},
)

func init() {
	metrics.Registry.MustRegister(endpointReplicaGauge)
}

func observeEndpointReplicas(endpoint *duckdbv1alpha1.DuckDBEndpoint) {
	endpointReplicaGauge.WithLabelValues(
		endpoint.Namespace, endpoint.Name, "desired",
	).Set(float64(endpoint.Status.DesiredReplicas))
	endpointReplicaGauge.WithLabelValues(
		endpoint.Namespace, endpoint.Name, "ready",
	).Set(float64(endpoint.Status.ReadyReplicas))
}

func clearEndpointReplicaMetrics(namespace, name string) {
	for _, state := range []string{"desired", "ready"} {
		endpointReplicaGauge.DeleteLabelValues(namespace, name, state)
	}
}
