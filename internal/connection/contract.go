package connection

import (
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

const (
	ContractVersionV1 = "v1"

	CapabilityRead  = "read"
	CapabilityWrite = "write"
)

const (
	keyContractVersion = "contractVersion"
	keyTargetType      = "targetType"
	keyDuckDBVersion   = "duckdbVersion"
	keyCapabilities    = "capabilities"
	keyRevision        = "revision"
)

var supportedCapabilities = map[string]struct{}{
	CapabilityRead:  {},
	CapabilityWrite: {},
}

type ResolvedConnection struct {
	ContractVersion       string
	TargetType            string
	DuckDBVersion         string
	Capabilities          []string
	Revision              string
	SecretResourceVersion string
	Startup               StartupConfig
	SecretMount           SecretMountReference
	EgressTargets         []NetworkTarget
}

type NetworkTarget struct {
	Host string
	Port int32
}

func resolveCommon(secret *corev1.Secret, endpoint *duckdbv1alpha1.DuckDBEndpoint) (ResolvedConnection, error) {
	if secret == nil {
		return ResolvedConnection{}, fmt.Errorf("connection Secret is nil")
	}
	if endpoint == nil {
		return ResolvedConnection{}, fmt.Errorf("DuckDBEndpoint is nil")
	}

	required := map[string]string{
		keyContractVersion: "",
		keyTargetType:      "",
		keyDuckDBVersion:   "",
		keyCapabilities:    "",
	}
	for key := range required {
		required[key] = strings.TrimSpace(string(secret.Data[key]))
		if required[key] == "" {
			return ResolvedConnection{}, fmt.Errorf("connection Secret %q is missing %q", secret.Name, key)
		}
	}
	if required[keyContractVersion] != ContractVersionV1 {
		return ResolvedConnection{}, fmt.Errorf(
			"connection Secret %q has unsupported contract version %q",
			secret.Name,
			required[keyContractVersion],
		)
	}

	capabilities, err := parseCapabilities(required[keyCapabilities])
	if err != nil {
		return ResolvedConnection{}, fmt.Errorf("connection Secret %q: %w", secret.Name, err)
	}
	if endpoint.Spec.Runtime.Version != "" && endpoint.Spec.Runtime.Version != required[keyDuckDBVersion] {
		return ResolvedConnection{}, fmt.Errorf(
			"endpoint requires DuckDB %q but connection Secret %q provides %q",
			endpoint.Spec.Runtime.Version,
			secret.Name,
			required[keyDuckDBVersion],
		)
	}
	switch endpoint.Spec.AccessMode {
	case "", duckdbv1alpha1.AccessModeReadOnly:
		if !contains(capabilities, CapabilityRead) {
			return ResolvedConnection{}, fmt.Errorf(
				"connection Secret %q does not advertise read capability",
				secret.Name,
			)
		}
	case duckdbv1alpha1.AccessModeReadWrite:
		if !contains(capabilities, CapabilityRead) || !contains(capabilities, CapabilityWrite) {
			return ResolvedConnection{}, fmt.Errorf(
				"connection Secret %q does not advertise read and write capabilities",
				secret.Name,
			)
		}
	default:
		return ResolvedConnection{}, fmt.Errorf("unsupported access mode %q", endpoint.Spec.AccessMode)
	}

	return ResolvedConnection{
		ContractVersion:       required[keyContractVersion],
		TargetType:            required[keyTargetType],
		DuckDBVersion:         required[keyDuckDBVersion],
		Capabilities:          capabilities,
		Revision:              strings.TrimSpace(string(secret.Data[keyRevision])),
		SecretResourceVersion: secret.ResourceVersion,
	}, nil
}

func parseCapabilities(value string) ([]string, error) {
	unique := make(map[string]struct{})
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, ok := supportedCapabilities[item]; !ok {
			return nil, fmt.Errorf("unsupported capability %q", item)
		}
		unique[item] = struct{}{}
	}
	if len(unique) == 0 {
		return nil, fmt.Errorf("capabilities are empty")
	}
	result := make([]string, 0, len(unique))
	for item := range unique {
		result = append(result, item)
	}
	sort.Strings(result)
	return result, nil
}

func contains(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
