package duckruntime

import (
	"strings"
	"testing"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/connection"
)

func TestResolveDefaults(t *testing.T) {
	endpoint := &duckdbv1alpha1.DuckDBEndpoint{}
	resolved := validResolvedConnection()

	config, err := Resolve(endpoint, resolved, "ghcr.io/openeverest/plugin-duckdb:test")
	if err != nil {
		t.Fatal(err)
	}
	if config.Image != "ghcr.io/openeverest/plugin-duckdb:test" {
		t.Fatalf("image = %q", config.Image)
	}
	if config.Access != duckdbv1alpha1.AccessModeReadOnly {
		t.Fatalf("access = %q", config.Access)
	}
	if config.Timeout != "30s" ||
		config.MaxRows != 1000 ||
		config.MaxResultBytes != 4*1024*1024 ||
		config.MaxMemoryBytes != 512*1024*1024 ||
		config.MaxSpillBytes != 4*1024*1024*1024 ||
		config.MaxQueries != 4 ||
		config.MaxJobs != 2 {
		t.Fatalf("query defaults = %#v", config)
	}
}

func TestResolveRejectsUnsupportedDuckDBVersion(t *testing.T) {
	_, err := Resolve(
		&duckdbv1alpha1.DuckDBEndpoint{},
		connection.ResolvedConnection{
			DuckDBVersion: "1.5.5",
			SecretMount:   connection.SecretMountReference{Name: "connection"},
		},
		"runtime:test",
	)
	if err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("error = %v", err)
	}
}

func TestResolveRejectsRuntimeExtensions(t *testing.T) {
	endpoint := &duckdbv1alpha1.DuckDBEndpoint{
		Spec: duckdbv1alpha1.DuckDBEndpointSpec{
			Runtime: duckdbv1alpha1.RuntimeSpec{Extensions: []string{"ducklake"}},
		},
	}

	_, err := Resolve(
		endpoint,
		validResolvedConnection(),
		"runtime:test",
	)
	if err == nil || !strings.Contains(err.Error(), "extension initialization") {
		t.Fatalf("error = %v", err)
	}
}

func TestResolveUsesExplicitCompatibleRuntime(t *testing.T) {
	endpoint := &duckdbv1alpha1.DuckDBEndpoint{
		Spec: duckdbv1alpha1.DuckDBEndpointSpec{
			AccessMode: duckdbv1alpha1.AccessModeReadWrite,
			Runtime: duckdbv1alpha1.RuntimeSpec{
				Image:   "registry.example/runtime@sha256:abc",
				Version: SupportedDuckDBVersion,
			},
		},
	}

	config, err := Resolve(
		endpoint,
		validResolvedConnection(),
		"default:test",
	)
	if err != nil {
		t.Fatal(err)
	}
	if config.Image != endpoint.Spec.Runtime.Image || config.Access != endpoint.Spec.AccessMode {
		t.Fatalf("config = %#v", config)
	}
}

func TestResolveRejectsMissingSecretMount(t *testing.T) {
	_, err := Resolve(
		&duckdbv1alpha1.DuckDBEndpoint{},
		connection.ResolvedConnection{DuckDBVersion: SupportedDuckDBVersion},
		"runtime:test",
	)
	if err == nil || !strings.Contains(err.Error(), "Secret mount") {
		t.Fatalf("error = %v", err)
	}
}

func validResolvedConnection() connection.ResolvedConnection {
	return connection.ResolvedConnection{
		DuckDBVersion: SupportedDuckDBVersion,
		SecretMount:   connection.SecretMountReference{Name: "connection"},
	}
}
