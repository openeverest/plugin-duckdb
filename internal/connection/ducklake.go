package connection

import (
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

const (
	duckLakeAdapterName = "ducklake"
	duckLakeTargetType  = "ducklake"
)

var requiredDuckLakeKeys = []string{
	"type",
	"attachSpec",
	"catalogHost",
	"catalogPort",
	"catalogDatabase",
	"catalogUsername",
	"catalogPassword",
	"metadataSchema",
	"dataPath",
	"storageEndpoint",
	"storageBucket",
	"storagePrefix",
	"storageAccessKeyId",
	"storageSecretAccess",
	"storageUseSSL",
	"storagePathStyle",
	keyStartupSQL,
	"catalogReachable",
	"storageReachable",
	"healthObservedAt",
}

type DuckLakeAdapter struct{}

func (DuckLakeAdapter) Name() string {
	return duckLakeAdapterName
}

func (DuckLakeAdapter) Resolve(
	secret *corev1.Secret,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) (ResolvedConnection, error) {
	resolved, err := resolveCommon(secret, endpoint)
	if err != nil {
		return ResolvedConnection{}, err
	}
	if resolved.TargetType != duckLakeTargetType {
		return ResolvedConnection{}, fmt.Errorf(
			"connection Secret %q target type %q is not %q",
			secret.Name,
			resolved.TargetType,
			duckLakeTargetType,
		)
	}
	for _, key := range requiredDuckLakeKeys {
		if strings.TrimSpace(string(secret.Data[key])) == "" {
			return ResolvedConnection{}, fmt.Errorf(
				"connection Secret %q is missing DuckLake key %q",
				secret.Name,
				key,
			)
		}
	}

	connectionType := strings.TrimSpace(string(secret.Data["type"]))
	if connectionType != duckLakeTargetType {
		return ResolvedConnection{}, fmt.Errorf(
			"connection Secret %q has connection type %q, expected %q",
			secret.Name,
			connectionType,
			duckLakeTargetType,
		)
	}
	for _, key := range []string{"catalogReachable", "storageReachable"} {
		if value := strings.TrimSpace(string(secret.Data[key])); value != "verified" {
			return ResolvedConnection{}, fmt.Errorf(
				"connection Secret %q reports %s=%q",
				secret.Name,
				key,
				value,
			)
		}
	}
	observedAt := strings.TrimSpace(string(secret.Data["healthObservedAt"]))
	if _, err := time.Parse(time.RFC3339, observedAt); err != nil {
		return ResolvedConnection{}, fmt.Errorf(
			"connection Secret %q has invalid healthObservedAt",
			secret.Name,
		)
	}

	startupSQL, err := validateStartupSQL(secret)
	if err != nil {
		return ResolvedConnection{}, err
	}
	resolved.Startup.SQL = startupSQL
	resolved.SecretMount.Name = secret.Name
	return resolved, nil
}
