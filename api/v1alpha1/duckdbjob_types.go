package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

type DuckDBJobPhase string

// RunRequestedAnnotation on a scheduled job asks for one run now. Use a new
// value for each request; the controller removes it once the run exists.
const RunRequestedAnnotation = "duckdb.openeverest.io/run-requested"

const (
	DuckDBJobPending   DuckDBJobPhase = "Pending"
	DuckDBJobRunning   DuckDBJobPhase = "Running"
	DuckDBJobSucceeded DuckDBJobPhase = "Succeeded"
	DuckDBJobFailed    DuckDBJobPhase = "Failed"
	DuckDBJobSuspended DuckDBJobPhase = "Suspended"
)

type DuckDBJobSpec struct {
	EndpointRef corev1.LocalObjectReference `json:"endpointRef"`

	// SQL is one transactional prepared statement. Required when Connector is
	// omitted.
	SQL string `json:"sql,omitempty"`
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +optional
	Parameters *runtime.RawExtension `json:"parameters,omitempty"`

	// Connector creates a supported parameterized source statement. SQL and
	// Parameters must be omitted when Connector is set.
	// +optional
	Connector *DuckDBJobConnector `json:"connector,omitempty"`

	// IdempotencyKey identifies the durable job operation. Scheduled runs append
	// the Kubernetes Job name so each run checkpoints independently.
	// +optional
	IdempotencyKey string `json:"idempotencyKey,omitempty"`

	// Schedule is a standard five-field cron expression. Omit it for one-shot.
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

type DuckDBJobConnectorType string

const (
	DuckDBJobConnectorPostgres DuckDBJobConnectorType = "Postgres"
	DuckDBJobConnectorParquet  DuckDBJobConnectorType = "Parquet"
	DuckDBJobConnectorCSV      DuckDBJobConnectorType = "CSV"
	DuckDBJobConnectorJSON     DuckDBJobConnectorType = "JSON"
	DuckDBJobConnectorExport   DuckDBJobConnectorType = "Export"
)

type DuckDBJobDestinationMode string

const (
	DuckDBJobDestinationCreate DuckDBJobDestinationMode = "Create"
	DuckDBJobDestinationAppend DuckDBJobDestinationMode = "Append"
	DuckDBJobDestinationMerge  DuckDBJobDestinationMode = "Merge"
)

type DuckDBJobConnector struct {
	// +kubebuilder:validation:Enum=Postgres;Parquet;CSV;JSON;Export
	Type DuckDBJobConnectorType `json:"type"`

	// SecretRef identifies a Secret containing a source or destination URI.
	// +optional
	SecretRef *corev1.LocalObjectReference `json:"secretRef,omitempty"`

	// +optional
	Postgres *PostgresConnector `json:"postgres,omitempty"`
	// +optional
	Parquet *ParquetConnector `json:"parquet,omitempty"`
	// +optional
	CSV *FileConnector `json:"csv,omitempty"`
	// +optional
	JSON *FileConnector `json:"json,omitempty"`
	// +optional
	Export *ExportConnector `json:"export,omitempty"`

	// Destination is the target table for imports and the source table for
	// Export.
	Destination DuckDBJobDestination `json:"destination"`
}

type PostgresConnector struct {
	// ConnectionKey names the Secret key containing a PostgreSQL URI.
	// +kubebuilder:default=uri
	// +optional
	ConnectionKey string `json:"connectionKey,omitempty"`
	Schema        string `json:"schema"`
	Table         string `json:"table"`
	// Incremental enables watermark-based Append imports. The watermark column
	// must be monotonically increasing.
	// +optional
	Incremental *PostgresIncremental `json:"incremental,omitempty"`
}

type DuckDBJobWatermarkType string

const (
	DuckDBJobWatermarkBigInt    DuckDBJobWatermarkType = "BigInt"
	DuckDBJobWatermarkTimestamp DuckDBJobWatermarkType = "Timestamp"
	DuckDBJobWatermarkString    DuckDBJobWatermarkType = "String"
)

type PostgresIncremental struct {
	WatermarkColumn string `json:"watermarkColumn"`
	// TieBreakerColumn provides a deterministic, unique order among rows that
	// share a watermark. The checkpoint commits both values.
	TieBreakerColumn string `json:"tieBreakerColumn"`
	// +kubebuilder:validation:Enum=BigInt;Timestamp;String
	// +kubebuilder:default=String
	// +optional
	TieBreakerType DuckDBJobWatermarkType `json:"tieBreakerType,omitempty"`
	CheckpointKey  string                 `json:"checkpointKey"`
	// +kubebuilder:validation:Enum=BigInt;Timestamp;String
	WatermarkType DuckDBJobWatermarkType `json:"watermarkType"`
	// InitialValue is the exclusive lower bound for the first run.
	InitialValue           string `json:"initialValue"`
	InitialTieBreakerValue string `json:"initialTieBreakerValue"`
	// MergeColumns identify the source and destination primary key for Merge
	// mode. Composite keys are applied in the declared order.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +optional
	MergeColumns []string `json:"mergeColumns,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100000
	// +kubebuilder:default=100000
	// +optional
	MaxRows int32 `json:"maxRows,omitempty"`
}

type ParquetConnector struct {
	// URI may be used for a non-secret source. URIKey reads a source URI from
	// the mounted Secret when SecretRef is configured.
	// +optional
	URI string `json:"uri,omitempty"`
	// +kubebuilder:default=uri
	// +optional
	URIKey string `json:"uriKey,omitempty"`
	// AllowedHosts is required for HTTP(S) sources. Exact DNS names and a
	// single leading wildcard are accepted.
	// +optional
	AllowedHosts []string `json:"allowedHosts,omitempty"`
	// MaxBytes bounds HTTP(S) downloads. Object-store sources remain bounded by
	// MaxRows.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=67108864
	// +kubebuilder:default=16777216
	// +optional
	MaxBytes int64 `json:"maxBytes,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000000
	// +kubebuilder:default=100000
	// +optional
	MaxRows int32 `json:"maxRows,omitempty"`
}

type FileConnector struct {
	// URI may be used for a public, non-sensitive source. URIKey reads it from
	// the mounted Secret when SecretRef is configured.
	// +optional
	URI string `json:"uri,omitempty"`
	// +kubebuilder:default=uri
	// +optional
	URIKey string `json:"uriKey,omitempty"`
	// AllowedHosts is required for HTTP(S) sources.
	// +optional
	AllowedHosts []string `json:"allowedHosts,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=67108864
	// +kubebuilder:default=16777216
	// +optional
	MaxBytes int64 `json:"maxBytes,omitempty"`
	// Delimiter is one character and applies to CSV.
	// +kubebuilder:default=","
	// +optional
	Delimiter string `json:"delimiter,omitempty"`
	// Header applies to CSV.
	// +kubebuilder:default=true
	// +optional
	Header *bool `json:"header,omitempty"`
	// JSONFormat selects read_json_auto format handling.
	// +kubebuilder:validation:Enum=auto;newline_delimited;array
	// +kubebuilder:default=auto
	// +optional
	JSONFormat string `json:"jsonFormat,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000000
	// +kubebuilder:default=100000
	// +optional
	MaxRows int32 `json:"maxRows,omitempty"`
}

type DuckDBExportFormat string

const (
	DuckDBExportParquet DuckDBExportFormat = "Parquet"
	DuckDBExportCSV     DuckDBExportFormat = "CSV"
)

type ExportConnector struct {
	// URI is the exact user-declared object destination. A destination Secret
	// is mutually exclusive with URI.
	// +optional
	URI string `json:"uri,omitempty"`
	// +kubebuilder:default=uri
	// +optional
	URIKey string `json:"uriKey,omitempty"`
	// +kubebuilder:validation:Enum=Parquet;CSV
	Format DuckDBExportFormat `json:"format"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000000
	// +kubebuilder:default=100000
	// +optional
	MaxRows int32 `json:"maxRows,omitempty"`
}

type DuckDBJobDestination struct {
	// +kubebuilder:default=main
	// +optional
	Schema string `json:"schema,omitempty"`
	Table  string `json:"table"`

	// +kubebuilder:validation:Enum=Create;Append;Merge
	// +kubebuilder:default=Create
	// +optional
	Mode DuckDBJobDestinationMode `json:"mode,omitempty"`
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
