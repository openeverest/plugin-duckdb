package connection

import (
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

func TestResolveGenericConnection(t *testing.T) {
	secret := testSecret()
	secret.ResourceVersion = "42"
	secret.Data["startupSQL"] = []byte("CREATE SECRET runtime_secret (TYPE duckdb);")
	endpoint := testEndpoint()

	resolved, err := Resolve(secret, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.TargetType != "duckdb" {
		t.Fatalf("target type = %q, want duckdb", resolved.TargetType)
	}
	if resolved.SecretResourceVersion != "42" {
		t.Fatalf("resource version = %q, want 42", resolved.SecretResourceVersion)
	}
	if len(resolved.Capabilities) != 2 || resolved.Capabilities[0] != "read" || resolved.Capabilities[1] != "write" {
		t.Fatalf("capabilities = %#v", resolved.Capabilities)
	}
	if resolved.Startup.SQL != "CREATE SECRET runtime_secret (TYPE duckdb);" {
		t.Fatalf("startup SQL = %q", resolved.Startup.SQL)
	}
	if resolved.SecretMount.Name != secret.Name {
		t.Fatalf("Secret mount = %q, want %q", resolved.SecretMount.Name, secret.Name)
	}
}

func TestRegistryRejectsUnknownAdapter(t *testing.T) {
	_, err := DefaultRegistry().Resolve("ducklake", testSecret(), testEndpoint())
	var unknown UnknownAdapterError
	if !errors.As(err, &unknown) {
		t.Fatalf("error = %v, want UnknownAdapterError", err)
	}
}

func TestResolveRejectsIncompleteSecret(t *testing.T) {
	secret := testSecret()
	delete(secret.Data, "capabilities")

	_, err := Resolve(secret, testEndpoint())
	if err == nil || !strings.Contains(err.Error(), `missing "capabilities"`) {
		t.Fatalf("error = %v", err)
	}
}

func TestResolveRejectsIncompatibleContractVersion(t *testing.T) {
	secret := testSecret()
	secret.Data["contractVersion"] = []byte("v2")

	_, err := Resolve(secret, testEndpoint())
	if err == nil || !strings.Contains(err.Error(), "unsupported contract version") {
		t.Fatalf("error = %v", err)
	}
}

func TestResolveRejectsIncompatibleDuckDBVersion(t *testing.T) {
	secret := testSecret()
	endpoint := testEndpoint()
	endpoint.Spec.Runtime.Version = "1.4.0"

	_, err := Resolve(secret, endpoint)
	if err == nil || !strings.Contains(err.Error(), "endpoint requires DuckDB") {
		t.Fatalf("error = %v", err)
	}
}

func TestResolveRejectsInsufficientCapabilities(t *testing.T) {
	secret := testSecret()
	secret.Data["capabilities"] = []byte("read")
	endpoint := testEndpoint()
	endpoint.Spec.AccessMode = duckdbv1alpha1.AccessModeReadWrite

	_, err := Resolve(secret, endpoint)
	if err == nil || !strings.Contains(err.Error(), "read and write capabilities") {
		t.Fatalf("error = %v", err)
	}
}

func TestResolveRejectsUnknownCapabilities(t *testing.T) {
	secret := testSecret()
	secret.Data["capabilities"] = []byte("admin")

	_, err := Resolve(secret, testEndpoint())
	if err == nil || !strings.Contains(err.Error(), `unsupported capability "admin"`) {
		t.Fatalf("error = %v", err)
	}
}

func testSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics-connection", Namespace: "data"},
		Data: map[string][]byte{
			"contractVersion": []byte("v1"),
			"targetType":      []byte("duckdb"),
			"duckdbVersion":   []byte("1.5.6"),
			"capabilities":    []byte("write,read,read"),
			"revision":        []byte("r1"),
		},
	}
}

func testEndpoint() *duckdbv1alpha1.DuckDBEndpoint {
	return &duckdbv1alpha1.DuckDBEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics", Namespace: "data"},
		Spec: duckdbv1alpha1.DuckDBEndpointSpec{
			Target: duckdbv1alpha1.TargetReference{
				Adapter: "generic",
				ConnectionSecretRef: corev1.LocalObjectReference{
					Name: "analytics-connection",
				},
			},
			AccessMode: duckdbv1alpha1.AccessModeReadOnly,
		},
	}
}
