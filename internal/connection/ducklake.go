package connection

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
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
	catalogPort, err := networkPort(string(secret.Data["catalogPort"]))
	if err != nil {
		return ResolvedConnection{}, fmt.Errorf(
			"connection Secret %q has invalid catalogPort: %w", secret.Name, err,
		)
	}
	catalogHost := strings.TrimSpace(string(secret.Data["catalogHost"]))
	if err := validateNetworkHost(catalogHost); err != nil {
		return ResolvedConnection{}, fmt.Errorf(
			"connection Secret %q has invalid catalogHost: %w", secret.Name, err,
		)
	}
	storageHost, storagePort, err := endpointHostPort(
		strings.TrimSpace(string(secret.Data["storageEndpoint"])),
		strings.TrimSpace(string(secret.Data["storageUseSSL"])) == "true",
	)
	if err != nil {
		return ResolvedConnection{}, fmt.Errorf(
			"connection Secret %q has invalid storageEndpoint: %w", secret.Name, err,
		)
	}
	resolved.EgressTargets = []NetworkTarget{
		{
			Host: catalogHost,
			Port: catalogPort,
		},
		{Host: storageHost, Port: storagePort},
	}
	return resolved, nil
}

func validateNetworkHost(host string) error {
	host = strings.TrimSpace(host)
	if host == "" || strings.Contains(host, "://") || strings.Contains(host, "/") {
		return fmt.Errorf("host is not a DNS name or IP address")
	}
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		host = parsed
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil &&
		(ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()) {
		return fmt.Errorf("IP %q is not an allowed remote target", host)
	}
	return nil
}

func networkPort(raw string) (int32, error) {
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 32)
	if err != nil || value < 1 || value > 65535 {
		return 0, fmt.Errorf("port must be between 1 and 65535")
	}
	return int32(value), nil
}

func endpointHostPort(raw string, useTLS bool) (string, int32, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", 0, fmt.Errorf("endpoint is empty")
	}
	defaultPort := int32(80)
	if useTLS {
		defaultPort = 443
	}
	hostPort := raw
	if !strings.Contains(raw, "://") {
		hostPort = "//" + raw
	}
	parsed, err := url.Parse(hostPort)
	if err != nil || parsed.Hostname() == "" {
		return "", 0, fmt.Errorf("endpoint host is missing")
	}
	port := defaultPort
	if parsed.Port() != "" {
		port, err = networkPort(parsed.Port())
		if err != nil {
			return "", 0, err
		}
	} else if parsed.Scheme != "" {
		switch strings.ToLower(parsed.Scheme) {
		case "https":
			port = 443
		case "http":
			port = 80
		}
	}
	host := parsed.Hostname()
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()) {
		return "", 0, fmt.Errorf("endpoint IP %q is not an allowed remote target", host)
	}
	return host, port, nil
}
