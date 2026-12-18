package connection

import (
	"errors"
	"reflect"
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

func TestResolveAllowsCredentialsOutsideStartupSQLLiterals(t *testing.T) {
	secret := testSecret()
	secret.Data["catalogPassword"] = []byte("ducklake")
	secret.Data["storageAccessKeyId"] = []byte("lake")
	secret.Data["storageSecretAccess"] = []byte("secret")
	secret.Data["apiToken"] = []byte("catalog_password")
	secret.Data["privateKey"] = []byte("lakes")
	secret.Data["startupSQL"] = []byte(`LOAD ducklake;
SET VARIABLE catalog_password = (SELECT trim(content) FROM read_text('/var/run/plugin-duckdb/connection/catalogPassword'));
-- secret
/* lake
   ducklake */
CREATE SECRET storage_secret (KEY_ID getvariable('catalog_password'));
SELECT 'lake\s';
`)

	if _, err := Resolve(secret, testEndpoint()); err != nil {
		t.Fatal(err)
	}
}

func TestResolveRejectsCredentialsInStartupSQLLiterals(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
		sql   string
	}{
		{
			name:  "single quoted",
			key:   "storageAccessKeyId",
			value: "ducklake",
			sql:   "CREATE SECRET lake (TYPE s3, KEY_ID 'ducklake');",
		},
		{
			name:  "escaped single quote",
			key:   "catalogPassword",
			value: "lake's",
			sql:   "CREATE SECRET catalog (TYPE postgres, PASSWORD 'lake''s');",
		},
		{
			name:  "dollar quoted",
			key:   "storageSecretAccess",
			value: "secret",
			sql:   "SELECT $$secret$$;",
		},
		{
			name:  "escaped backslash literal",
			key:   "catalogPassword",
			value: "lake's",
			sql:   `SELECT E'lake\'s';`,
		},
		{
			name:  "numeric",
			key:   "apiToken",
			value: "12345",
			sql:   "SET variable token = 12345;",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			secret := testSecret()
			secret.Data[tt.key] = []byte(tt.value)
			secret.Data["startupSQL"] = []byte(tt.sql)

			_, err := Resolve(secret, testEndpoint())
			if err == nil || !strings.Contains(err.Error(), `startup SQL contains credential field "`+tt.key+`"`) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestRegistryValidatesStartupSQLBeforeCustomAdapter(t *testing.T) {
	registry, err := NewRegistry(testPassthroughAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	secret := testSecret()
	secret.Data["catalogPassword"] = []byte("ducklake")
	secret.Data["startupSQL"] = []byte("SELECT 'ducklake';")

	_, err = registry.Resolve("passthrough", secret, testEndpoint())
	if err == nil || !strings.Contains(err.Error(), `startup SQL contains credential field "catalogPassword"`) {
		t.Fatalf("error = %v", err)
	}
}

func TestRegistryValidatesCustomAdapterGeneratedStartupSQL(t *testing.T) {
	registry, err := NewRegistry(testGeneratedSQLAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	secret := testSecret()
	secret.Data["catalogPassword"] = []byte("ducklake")

	_, err = registry.Resolve("generated", secret, testEndpoint())
	if err == nil || !strings.Contains(err.Error(), `startup SQL contains credential field "catalogPassword"`) {
		t.Fatalf("error = %v", err)
	}
}

func TestResolveAllowsNonCredentialValuesInStartupSQLLiterals(t *testing.T) {
	secret := testSecret()
	secret.Data["dataPath"] = []byte("s3://analytics/lake")
	secret.Data["startupSQL"] = []byte("ATTACH 's3://analytics/lake';")

	if _, err := Resolve(secret, testEndpoint()); err != nil {
		t.Fatal(err)
	}
}

func TestResolveDuckLakeConnection(t *testing.T) {
	secret := testDuckLakeSecret()
	endpoint := testDuckLakeEndpoint()

	resolved, err := Resolve(secret, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.TargetType != "ducklake" {
		t.Fatalf("target type = %q", resolved.TargetType)
	}
	if resolved.Startup.SQL != string(secret.Data["startupSQL"]) {
		t.Fatalf("startup SQL = %q", resolved.Startup.SQL)
	}
	if resolved.SecretMount.Name != secret.Name {
		t.Fatalf("Secret mount = %q", resolved.SecretMount.Name)
	}
	wantTargets := []NetworkTarget{
		{Host: "catalog.data.svc", Port: 5432},
		{Host: "seaweedfs", Port: 8333},
	}
	if !reflect.DeepEqual(resolved.EgressTargets, wantTargets) {
		t.Fatalf("egress targets = %#v, want %#v", resolved.EgressTargets, wantTargets)
	}
}

func TestResolveDuckLakeRejectsIncompleteOrUnhealthyContract(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*corev1.Secret)
		want   string
	}{
		{
			name: "missing catalog credential",
			mutate: func(secret *corev1.Secret) {
				delete(secret.Data, "catalogPassword")
			},
			want: `missing DuckLake key "catalogPassword"`,
		},
		{
			name: "wrong target type",
			mutate: func(secret *corev1.Secret) {
				secret.Data["targetType"] = []byte("postgresql")
			},
			want: "is not",
		},
		{
			name: "unverified storage",
			mutate: func(secret *corev1.Secret) {
				secret.Data["storageReachable"] = []byte("unknown")
			},
			want: "storageReachable",
		},
		{
			name: "invalid health timestamp",
			mutate: func(secret *corev1.Secret) {
				secret.Data["healthObservedAt"] = []byte("yesterday")
			},
			want: "invalid healthObservedAt",
		},
		{
			name: "unsafe storage endpoint",
			mutate: func(secret *corev1.Secret) {
				secret.Data["storageEndpoint"] = []byte("169.254.169.254:80")
			},
			want: "not an allowed remote target",
		},
		{
			name: "embedded provider credential",
			mutate: func(secret *corev1.Secret) {
				secret.Data["catalogPassword"] = []byte("lake-password")
				secret.Data["startupSQL"] = []byte("CREATE SECRET catalog (PASSWORD 'lake-password');")
			},
			want: "startup SQL contains credential field",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			secret := testDuckLakeSecret()
			tt.mutate(secret)
			_, err := Resolve(secret, testDuckLakeEndpoint())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

type testPassthroughAdapter struct{}

func (testPassthroughAdapter) Name() string {
	return "passthrough"
}

func (testPassthroughAdapter) Resolve(
	_ *corev1.Secret,
	_ *duckdbv1alpha1.DuckDBEndpoint,
) (ResolvedConnection, error) {
	return ResolvedConnection{}, nil
}

type testGeneratedSQLAdapter struct{}

func (testGeneratedSQLAdapter) Name() string {
	return "generated"
}

func (testGeneratedSQLAdapter) Resolve(
	_ *corev1.Secret,
	_ *duckdbv1alpha1.DuckDBEndpoint,
) (ResolvedConnection, error) {
	return ResolvedConnection{
		Startup: StartupConfig{SQL: "SELECT 'ducklake';"},
	}, nil
}

func TestRegistryRejectsUnknownAdapter(t *testing.T) {
	_, err := DefaultRegistry().Resolve("unknown", testSecret(), testEndpoint())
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

func testDuckLakeSecret() *corev1.Secret {
	secret := testSecret()
	secret.Data = map[string][]byte{
		"type":                []byte("ducklake"),
		"contractVersion":     []byte("v1"),
		"targetType":          []byte("ducklake"),
		"duckdbVersion":       []byte("1.5.6"),
		"capabilities":        []byte("read"),
		"revision":            []byte("lake-r2"),
		"startupSQL":          []byte("LOAD ducklake;\nCREATE SECRET catalog_secret (TYPE postgres, HOST getvariable('catalog_host'));"),
		"attachSpec":          []byte("ATTACH 'ducklake:postgres:' AS lake"),
		"catalogHost":         []byte("catalog.data.svc"),
		"catalogPort":         []byte("5432"),
		"catalogDatabase":     []byte("analytics"),
		"catalogUsername":     []byte("ducklake_role"),
		"catalogPassword":     []byte("lake-password"),
		"metadataSchema":      []byte("ducklake_analytics"),
		"dataPath":            []byte("s3://backups/analytics/"),
		"storageEndpoint":     []byte("seaweedfs:8333"),
		"storageBucket":       []byte("backups"),
		"storagePrefix":       []byte("analytics"),
		"storageAccessKeyId":  []byte("lake-reader"),
		"storageSecretAccess": []byte("lake-secret"),
		"storageUseSSL":       []byte("false"),
		"storagePathStyle":    []byte("true"),
		"catalogReachable":    []byte("verified"),
		"storageReachable":    []byte("verified"),
		"healthObservedAt":    []byte("2026-12-06T12:00:00Z"),
	}
	return secret
}

func testDuckLakeEndpoint() *duckdbv1alpha1.DuckDBEndpoint {
	endpoint := testEndpoint()
	endpoint.Spec.Target.Adapter = "ducklake"
	return endpoint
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
