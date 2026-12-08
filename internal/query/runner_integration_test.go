package query

import (
	"os"
	"strings"
	"testing"
)

func TestRunnerCredentialAttachmentEndToEnd(t *testing.T) {
	duckDB := os.Getenv("PLUGIN_DUCKDB_TEST_BINARY")
	if duckDB == "" {
		t.Skip("set PLUGIN_DUCKDB_TEST_BINARY to run real DuckDB credential cleanup")
	}
	const catalogPassword = "catalog-integration-secret"
	const storageSecret = "storage-integration-secret"
	runner, err := NewRunner(RunnerConfig{
		DuckDBPath: duckDB,
		StartupSQL: `
SET VARIABLE catalog_password = '` + catalogPassword + `';
SET VARIABLE storage_secret_access = '` + storageSecret + `';
CREATE SECRET integration_storage (
  TYPE s3,
  KEY_ID 'integration-key',
  SECRET getvariable('storage_secret_access'),
  ENDPOINT 'localhost',
  URL_STYLE 'path',
  USE_SSL false
);`,
		TargetType:     "ducklake",
		ReadOnly:       true,
		MaxResultRows:  10,
		MaxMemoryBytes: 64 * 1024 * 1024,
		MaxSpillBytes:  64 * 1024 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()

	for _, sql := range []string{
		"SELECT getvariable('catalog_password')",
		"SELECT getvariable('storage_secret_access')",
		"SELECT * FROM duckdb_secrets()",
		"SELECT * FROM duckdb_variables()",
		"SELECT database_name FROM duckdb_databases()",
	} {
		_, err := runner.Execute(t.Context(), Request{SQL: sql})
		if err == nil {
			t.Fatalf("credential-bearing query succeeded: %s", sql)
		}
		if strings.Contains(err.Error(), catalogPassword) ||
			strings.Contains(err.Error(), storageSecret) {
			t.Fatalf("credential leaked in error for %q: %v", sql, err)
		}
	}

	lines, err := runner.run(t.Context(),
		"SELECT getvariable('catalog_password') AS catalog_password;")
	if err != nil {
		t.Fatal(err)
	}
	raw := strings.Join(lines, "\n")
	if !strings.Contains(raw, "Binder Error") &&
		!strings.Contains(raw, "Catalog Error") {
		t.Fatalf("unset catalog variable remained readable: %s", raw)
	}

	for _, sql := range []string{
		"SELECT * FROM duckdb_variables();",
		"SELECT * FROM duckdb_secrets();",
		"SELECT database_name FROM duckdb_databases();",
	} {
		lines, err := runner.run(t.Context(), sql)
		if err != nil {
			t.Fatal(err)
		}
		raw := strings.Join(lines, "\n")
		if strings.Contains(raw, catalogPassword) ||
			strings.Contains(raw, storageSecret) ||
			strings.Contains(raw, "integration-key") {
			t.Fatalf("credential-bearing value returned by %q: %s", sql, raw)
		}
	}
}
