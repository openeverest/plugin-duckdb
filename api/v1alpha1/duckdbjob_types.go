package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

type DuckDBJobPhase string

const (
	DuckDBJobPending   DuckDBJobPhase = "Pending"
	DuckDBJobRunning   DuckDBJobPhase = "Running"
	DuckDBJobSucceeded DuckDBJobPhase = "Succeeded"
	DuckDBJobFailed    DuckDBJobPhase = "Failed"
	DuckDBJobSuspended DuckDBJobPhase = "Suspended"
)

type DuckDBJobSpec struct {
	EndpointRef corev1.LocalObjectReference `json:"endpointRef"`

	// SQL is one transactional prepared statement. Parameters may contain
	// scalar JSON values and arrays supported by the endpoint query contract.
	SQL string `json:"sql"`
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	Parameters *runtime.RawExtension `json:"parameters,omitempty"`

	// IdempotencyKey changes the durable job identity. Scheduled jobs append
	// the Kubernetes Job name so each run is independently checkpointed.
	// +optional
	IdempotencyKey string `json:"idempotencyKey,omitempty"`

	// Schedule is an optional standard five-field cron expression. Omit it for
	// a one-shot job.
	// +optional
	Schedule string `json:"schedule,omitempty"`

	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10
	// +kubebuilder:default=2
	Retries int32 `json:"retries,omitempty"`

	// +kubebuilder:default="30m"
	// +optional
	Timeout metav1.Duration `json:"timeout,omitempty"`

	// +optional
	Suspend bool `json:"suspend,omitempty"`

	// +optional
	Image string `json:"image,omitempty"`

	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`
}

type DuckDBJobStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Phase DuckDBJobPhase `json:"phase,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// +optional
	ActiveRun string `json:"activeRun,omitempty"`
	// +optional
	LastRun string `json:"lastRun,omitempty"`
	// +optional
	RunCount int32 `json:"runCount,omitempty"`
	// +optional
	SucceededRuns int32 `json:"succeededRuns,omitempty"`
	// +optional
	FailedRuns int32 `json:"failedRuns,omitempty"`
	// +optional
	LastScheduleTime *metav1.Time `json:"lastScheduleTime,omitempty"`
	// +optional
	LastStartTime *metav1.Time `json:"lastStartTime,omitempty"`
	// +optional
	LastCompletionTime *metav1.Time `json:"lastCompletionTime,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Endpoint",type=string,JSONPath=`.spec.endpointRef.name`
// +kubebuilder:printcolumn:name="Schedule",type=string,JSONPath=`.spec.schedule`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Runs",type=integer,JSONPath=`.status.runCount`
// +kubebuilder:resource:shortName=duckjob;duckjobs,categories=openeverest;duckdb
type DuckDBJob struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DuckDBJobSpec   `json:"spec,omitempty"`
	Status            DuckDBJobStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type DuckDBJobList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DuckDBJob `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DuckDBJob{}, &DuckDBJobList{})
}
