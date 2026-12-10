// +kubebuilder:object:generate=true
// +groupName=duckdb.openeverest.io
package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type AccessMode string

const (
	AccessModeReadOnly  AccessMode = "ReadOnly"
	AccessModeReadWrite AccessMode = "ReadWrite"
)

// DuckDBEndpointSpec defines desired query compute. It intentionally contains
// no credentials or durable target ownership controls.
type DuckDBEndpointSpec struct {
	// Target selects a connection adapter and its referenced contract.
	Target TargetReference `json:"target"`

	// AccessMode defaults to ReadOnly. ReadWrite is a single-writer mode:
	// plugin-managed endpoints acquire a target-wide Lease and run one replica.
	// +kubebuilder:default=ReadOnly
	// +kubebuilder:validation:Enum=ReadOnly;ReadWrite
	AccessMode AccessMode `json:"accessMode,omitempty"`

	// Replicas is the worker count used when Autoscaling is omitted.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	Replicas int32 `json:"replicas,omitempty"`

	// Autoscaling enables CPU-based scaling for ReadOnly endpoint workers.
	// When omitted, Replicas remains the fixed worker count. ReadWrite
	// endpoints never autoscale.
	// +optional
	Autoscaling *AutoscalingSpec `json:"autoscaling,omitempty"`

	// Runtime controls the DuckDB runtime expected by the endpoint.
	Runtime RuntimeSpec `json:"runtime,omitempty"`

	// Query defines transport-neutral server-side limits.
	Query QueryLimits `json:"query,omitempty"`

	// Quotas defines plugin-enforced usage scopes beyond per-query resource
	// bounds. These limits compose with the endpoint and Kubernetes quotas.
	Quotas QuotaSpec `json:"quotas,omitempty"`

	// Exposure defaults to a cluster-internal endpoint.
	Exposure ExposureSpec `json:"exposure,omitempty"`

	// PodTemplate permits narrow scheduling and security primitives without
	// exposing arbitrary controller-owned pod fields.
	PodTemplate PodTemplateSpec `json:"podTemplate,omitempty"`
}

// AutoscalingSpec defines the controller-owned scaling policy for read replicas.
// +kubebuilder:validation:XValidation:rule="self.minReplicas <= self.maxReplicas",message="minReplicas must not exceed maxReplicas"
type AutoscalingSpec struct {
	// MinReplicas is the minimum number of ready-capable endpoint workers.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	MinReplicas int32 `json:"minReplicas,omitempty"`

	// MaxReplicas is the maximum number of endpoint workers.
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	MaxReplicas int32 `json:"maxReplicas,omitempty"`

	// TargetCPUUtilizationPercentage is the average CPU utilization target
	// across endpoint workers. PodTemplate CPU requests are required.
	// +kubebuilder:default=70
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	TargetCPUUtilizationPercentage int32 `json:"targetCPUUtilizationPercentage,omitempty"`

	// ScaleDownStabilizationSeconds prevents short traffic dips from immediately
	// removing read capacity.
	// +kubebuilder:default=300
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=3600
	ScaleDownStabilizationSeconds *int32 `json:"scaleDownStabilizationSeconds,omitempty"`

	// ScaleToZero keeps an activation gateway at the stable endpoint while KEDA
	// scales DuckDB workers from zero. Only ReadOnly endpoints are supported.
	// +optional
	ScaleToZero *ScaleToZeroSpec `json:"scaleToZero,omitempty"`
}

type ScaleToZeroSpec struct {
	// StartupTimeout bounds how long the activation gateway waits for a DuckDB
	// worker after the first request.
	// +kubebuilder:default="2m"
	// +optional
	StartupTimeout metav1.Duration `json:"startupTimeout,omitempty"`

	// IdleTimeout is passed to KEDA as the cooldown period before the last
	// DuckDB worker is stopped.
	// +kubebuilder:default="5m"
	// +optional
	IdleTimeout metav1.Duration `json:"idleTimeout,omitempty"`

	// PollingInterval controls how often KEDA reads activation demand.
	// +kubebuilder:default="1s"
	// +optional
	PollingInterval metav1.Duration `json:"pollingInterval,omitempty"`

	// TargetConcurrency is the desired number of active requests per worker.
	// +kubebuilder:default=4
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +optional
	TargetConcurrency int32 `json:"targetConcurrency,omitempty"`
}

type TargetReference struct {
	// Adapter identifies how the connection Secret is interpreted. Supported
	// adapters are generic and ducklake.
	// +kubebuilder:default=generic
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Adapter string `json:"adapter,omitempty"`

	// ConnectionSecretRef must be in the endpoint namespace.
	ConnectionSecretRef corev1.LocalObjectReference `json:"connectionSecretRef"`
}

type RuntimeSpec struct {
	// Image is an optional plugin runtime image override. The image must
	// contain /runtime and the supported pinned /duckdb executable.
	// +optional
	Image string `json:"image,omitempty"`

	// Version pins the DuckDB version advertised by the target contract.
	// +optional
	Version string `json:"version,omitempty"`

	// Extensions is a list of adapter-approved extension identifiers.
	// +optional
	Extensions []string `json:"extensions,omitempty"`
}

type QueryLimits struct {
	// Timeout is the maximum wall-clock execution time.
	// +kubebuilder:default="30s"
	// +optional
	Timeout metav1.Duration `json:"timeout,omitempty"`

	// MaxResultRows bounds one query result.
	// +kubebuilder:default=1000
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000000
	MaxResultRows int64 `json:"maxResultRows,omitempty"`

	// MaxResultBytes bounds the encoded JSON result returned to a client.
	// +kubebuilder:default=4194304
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=8388608
	MaxResultBytes int64 `json:"maxResultBytes,omitempty"`

	// MaxMemoryBytes bounds the DuckDB process memory used by queries.
	// +kubebuilder:default=536870912
	// +kubebuilder:validation:Minimum=1048576
	// +kubebuilder:validation:Maximum=68719476736
	MaxMemoryBytes int64 `json:"maxMemoryBytes,omitempty"`

	// MaxSpillBytes bounds DuckDB temp/spill storage for one endpoint replica.
	// +kubebuilder:default=4294967296
	// +kubebuilder:validation:Minimum=1048576
	// +kubebuilder:validation:Maximum=107374182400
	MaxSpillBytes int64 `json:"maxSpillBytes,omitempty"`

	// MaxConcurrent is the per-replica in-flight query bound.
	// +kubebuilder:default=4
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	MaxConcurrent int32 `json:"maxConcurrent,omitempty"`
}

type QuotaSpec struct {
	// Identity applies independently to each authenticated subject.
	// +kubebuilder:default={maxConcurrent:2}
	Identity QueryQuota `json:"identity,omitempty"`

	// Group applies independently to every authenticated group membership.
	// +kubebuilder:default={maxConcurrent:8}
	Group QueryQuota `json:"group,omitempty"`

	// MaxConcurrentJobs bounds active jobs for this endpoint.
	// +kubebuilder:default=2
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	MaxConcurrentJobs int32 `json:"maxConcurrentJobs,omitempty"`
}

type QueryQuota struct {
	// MaxConcurrent bounds active queries in this usage scope.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +optional
	MaxConcurrent int32 `json:"maxConcurrent,omitempty"`

	// Timeout caps one query even when the endpoint timeout is larger.
	// +optional
	Timeout metav1.Duration `json:"timeout,omitempty"`

	// MaxResultRows caps one query result.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000000
	// +optional
	MaxResultRows int64 `json:"maxResultRows,omitempty"`

	// MaxResultBytes caps one encoded query result.
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=8388608
	// +optional
	MaxResultBytes int64 `json:"maxResultBytes,omitempty"`
}

type ExposureSpec struct {
	// Port is the internal query API port.
	// +kubebuilder:default=8080
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`

	// ServiceType is restricted to cluster-internal exposure in Phase 0.
	// +kubebuilder:default=ClusterIP
	// +kubebuilder:validation:Enum=ClusterIP
	ServiceType corev1.ServiceType `json:"serviceType,omitempty"`

	// Postgres exposes a PostgreSQL wire-compatible endpoint for the same
	// bounded query runtime. It is disabled by default.
	// +optional
	Postgres PostgresExposureSpec `json:"postgres,omitempty"`
}

// PostgresExposureSpec configures a cluster-internal PostgreSQL wire
// compatibility endpoint. TLS should be configured before exposing the port
// beyond a trusted cluster network.
// +kubebuilder:validation:XValidation:rule="!self.enabled || self.port != 0",message="postgres.port is required when postgres is enabled"
type PostgresExposureSpec struct {
	// Enabled starts the PostgreSQL wire listener.
	// +kubebuilder:default=false
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// Port is the PostgreSQL wire service and container port.
	// +kubebuilder:default=5432
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`

	// TLSSecretRef names a same-namespace TLS Secret. When configured, clients
	// must negotiate TLS before startup. The Secret is read-only and never
	// copied into endpoint status.
	// +optional
	TLSSecretRef *corev1.LocalObjectReference `json:"tlsSecretRef,omitempty"`
}

type PodTemplateSpec struct {
	// NodeSelector is copied to endpoint pods.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations are copied to endpoint pods.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// Resources apply to each DuckDB worker.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// ServiceAccountName identifies an existing service account.
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`
}

type ResolvedTarget struct {
	// Type is the non-secret stable target identity from the connection
	// contract.
	Type string `json:"type,omitempty"`

	// DuckDBVersion is the target's required runtime version.
	DuckDBVersion string `json:"duckdbVersion,omitempty"`

	// Capabilities are normalized from the contract.
	Capabilities []string `json:"capabilities,omitempty"`

	// Revision is an opaque non-secret target revision.
	Revision string `json:"revision,omitempty"`

	// SecretResourceVersion is used to observe target contract rotation.
	SecretResourceVersion string `json:"secretResourceVersion,omitempty"`
}

type DuckDBEndpointStatus struct {
	// ObservedGeneration is the generation most recently processed.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// ResolvedTarget contains non-secret target metadata.
	ResolvedTarget *ResolvedTarget `json:"resolvedTarget,omitempty"`

	// Endpoint is the internal address once a workload exists.
	Endpoint string `json:"endpoint,omitempty"`

	// PostgresEndpoint is the internal PostgreSQL wire address when enabled.
	PostgresEndpoint string `json:"postgresEndpoint,omitempty"`

	// PostgresUsername is the stable warehouse username. The password is stored
	// in QuerySecretRef.
	PostgresUsername string `json:"postgresUsername,omitempty"`

	// QuerySecretRef names the endpoint-owned Secret containing the query token.
	// The backend uses the reference instead of inferring controller naming.
	QuerySecretRef *corev1.LocalObjectReference `json:"querySecretRef,omitempty"`

	// ReadyReplicas mirrors the managed endpoint rollout.
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

	// EffectiveQuotas reports non-secret plugin policy after controller
	// defaulting. This is policy, not an external accounting balance.
	EffectiveQuotas EffectiveQuotas `json:"effectiveQuotas,omitempty"`

	// DesiredReplicas is the current fixed or autoscaled target.
	DesiredReplicas int32 `json:"desiredReplicas,omitempty"`

	// Autoscaling reports the observed HPA state when enabled.
	Autoscaling *AutoscalingStatus `json:"autoscaling,omitempty"`

	// Activation reports the stable gateway and worker state for scale-to-zero.
	Activation *ActivationStatus `json:"activation,omitempty"`

	// Conditions describe target resolution and rollout state.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

type EffectiveQuotas struct {
	Identity          QueryQuota `json:"identity,omitempty"`
	Group             QueryQuota `json:"group,omitempty"`
	MaxConcurrentJobs int32      `json:"maxConcurrentJobs,omitempty"`
}

type AutoscalingStatus struct {
	// CurrentReplicas is the HPA-observed replica count.
	CurrentReplicas int32 `json:"currentReplicas,omitempty"`

	// DesiredReplicas is the HPA-calculated target replica count.
	DesiredReplicas int32 `json:"desiredReplicas,omitempty"`

	// LastScaleTime is the last HPA scale transition, when available.
	LastScaleTime *metav1.Time `json:"lastScaleTime,omitempty"`
}

type ActivationStatus struct {
	// State is one of Unavailable, Sleeping, Starting, or Ready.
	State string `json:"state,omitempty"`

	// GatewayReadyReplicas is the number of ready always-on activation gateways.
	GatewayReadyReplicas int32 `json:"gatewayReadyReplicas,omitempty"`

	// WorkerReplicas is the current DuckDB worker replica count.
	WorkerReplicas int32 `json:"workerReplicas,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Adapter",type=string,JSONPath=`.spec.target.adapter`
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.accessMode`
// +kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=`.spec.replicas`
// +kubebuilder:printcolumn:name="Desired",type=integer,JSONPath=`.status.desiredReplicas`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyReplicas`
// +kubebuilder:resource:shortName=duckendpoint;duckendpoints,categories=openeverest;duckdb
type DuckDBEndpoint struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DuckDBEndpointSpec   `json:"spec,omitempty"`
	Status DuckDBEndpointStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type DuckDBEndpointList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DuckDBEndpoint `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DuckDBEndpoint{}, &DuckDBEndpointList{})
}
