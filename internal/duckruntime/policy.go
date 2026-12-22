package duckruntime

import (
	"fmt"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/connection"
)

const (
	SupportedDuckDBVersion = "1.5.6"
	SourceImage            = "docker.io/duckdb/duckdb@sha256:6f42e04517e2445b525d105dcfd12ef774c30d29f7e124c72daaf655fcffc0bb"
)

type Config struct {
	Image           string
	Version         string
	TargetType      string
	Access          duckdbv1alpha1.AccessMode
	Timeout         string
	MaxRows         int64
	MaxResultBytes  int64
	MaxMemoryBytes  int64
	MaxSpillBytes   int64
	MaxQueries      int32
	MaxJobs         int32
	EgressTargets   []connection.NetworkTarget
	StartupSQL      string
	SecretMountName string
	SecretRevision  string
}

func Resolve(
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	resolved connection.ResolvedConnection,
	defaultRuntimeImage string,
) (Config, error) {
	if endpoint == nil {
		return Config{}, fmt.Errorf("DuckDBEndpoint is nil")
	}
	if resolved.DuckDBVersion != SupportedDuckDBVersion {
		return Config{}, fmt.Errorf(
			"DuckDB version %q is unsupported; supported version is %q",
			resolved.DuckDBVersion,
			SupportedDuckDBVersion,
		)
	}
	if resolved.SecretMount.Name == "" {
		return Config{}, fmt.Errorf("connection adapter did not provide a Secret mount reference")
	}
	if len(endpoint.Spec.Runtime.Extensions) != 0 {
		return Config{}, fmt.Errorf(
			"runtime extension initialization is not available yet: %v",
			endpoint.Spec.Runtime.Extensions,
		)
	}

	image := endpoint.Spec.Runtime.Image
	if image == "" {
		image = defaultRuntimeImage
	}
	if image == "" {
		return Config{}, fmt.Errorf("no runtime image is configured")
	}

	access := endpoint.Spec.AccessMode
	if access == "" {
		access = duckdbv1alpha1.AccessModeReadOnly
	}
	timeout := endpoint.Spec.Query.Timeout.Duration.String()
	if endpoint.Spec.Query.Timeout.Duration == 0 {
		timeout = "30s"
	}
	maxRows := endpoint.Spec.Query.MaxResultRows
	if maxRows == 0 {
		maxRows = 1000
	}
	maxResultBytes := endpoint.Spec.Query.MaxResultBytes
	if maxResultBytes == 0 {
		maxResultBytes = 4 * 1024 * 1024
	}
	maxMemoryBytes := endpoint.Spec.Query.MaxMemoryBytes
	if maxMemoryBytes == 0 {
		maxMemoryBytes = 512 * 1024 * 1024
	}
	maxSpillBytes := endpoint.Spec.Query.MaxSpillBytes
	if maxSpillBytes == 0 {
		maxSpillBytes = 4 * 1024 * 1024 * 1024
	}
	maxQueries := endpoint.Spec.Query.MaxConcurrent
	if maxQueries == 0 {
		maxQueries = 4
	}
	maxJobs := endpoint.Spec.Quotas.MaxConcurrentJobs
	if maxJobs == 0 {
		maxJobs = 2
	}
	// Publishers rewrite the Secret for health and inventory observations, so its
	// resource version only drives rollouts when no revision is published.
	secretRevision := resolved.Revision
	if secretRevision == "" {
		secretRevision = resolved.SecretResourceVersion
	}

	return Config{
		Image:           image,
		Version:         resolved.DuckDBVersion,
		TargetType:      resolved.TargetType,
		Access:          access,
		Timeout:         timeout,
		MaxRows:         maxRows,
		MaxResultBytes:  maxResultBytes,
		MaxMemoryBytes:  maxMemoryBytes,
		MaxSpillBytes:   maxSpillBytes,
		MaxQueries:      maxQueries,
		MaxJobs:         maxJobs,
		EgressTargets:   append([]connection.NetworkTarget(nil), resolved.EgressTargets...),
		StartupSQL:      resolved.Startup.SQL,
		SecretMountName: resolved.SecretMount.Name,
		SecretRevision:  secretRevision,
	}, nil
}
