package query

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDecodeResultBoundsRows(t *testing.T) {
	result, err := decodeResult([]string{`[{"n":1},`, `{"n":2},`, `{"n":3}]`}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rows) != 2 || result.RowCount != 2 || !result.Truncated {
		t.Fatalf("result = %#v", result)
	}
	if len(result.Columns) != 1 || result.Columns[0] != "n" {
		t.Fatalf("columns = %#v", result.Columns)
	}
}

func TestDecodeResultReturnsBoundedDuckDBError(t *testing.T) {
	_, err := decodeResult([]string{
		"Parser Error: bad SQL",
		strings.Repeat("detail", 1000),
	}, 10)
	executionError, ok := err.(*ExecutionError)
	if !ok {
		t.Fatalf("error = %T %v", err, err)
	}
	if len(executionError.Message) > maxErrorLength+3 {
		t.Fatalf("error length = %d", len(executionError.Message))
	}
}

func TestParameterLiterals(t *testing.T) {
	values, err := parameterLiterals([]any{nil, "O'Reilly", true, []any{1.0, 2.0}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"NULL", "'O''Reilly'", "true", "[1, 2]"}
	for i := range want {
		if values[i] != want[i] {
			t.Fatalf("literal %d = %q, want %q", i, values[i], want[i])
		}
	}
}

func TestResourceLimitSQL(t *testing.T) {
	got := resourceLimitSQL(512*1024*1024, 4*1024*1024*1024)
	want := "SET extension_directory = '/home/nonroot/.duckdb/extensions';\n" +
		"SET temp_directory = '/tmp/duckdb-temp';\n" +
		"SET memory_limit = '536870912B';\n" +
		"SET max_temp_directory_size = '4294967296B';"
	if got != want {
		t.Fatalf("resource SQL = %q, want %q", got, want)
	}
}

func TestSanitizeDuckDBError(t *testing.T) {
	input := `Invalid Input Error: secret 'hunter2' and path "/tmp/private" failed`
	want := `Invalid Input Error: secret <redacted> and path <redacted> failed`
	if got := sanitizeDuckDBError(input); got != want {
		t.Fatalf("sanitized error = %q, want %q", got, want)
	}
}

func TestStartupSQLLocksSecretsBeforeAdapterAndFilesystemAfter(t *testing.T) {
	sql, err := startupSQL(RunnerConfig{
		MaxMemoryBytes: 512 * 1024 * 1024,
		MaxSpillBytes:  4 * 1024 * 1024 * 1024,
		StartupSQL:     "CREATE SECRET target (TYPE s3, KEY_ID 'redacted');",
	})
	if err != nil {
		t.Fatal(err)
	}
	secretLock := strings.Index(sql, runtimeSecretLockdownSQL)
	extensions := strings.Index(sql, runtimeConnectorExtensionsSQL)
	adapter := strings.Index(sql, "CREATE SECRET target")
	filesystemLock := strings.Index(sql, runtimeFilesystemLockdownSQL)
	if secretLock < 0 || adapter < 0 || filesystemLock < 0 || extensions < 0 ||
		secretLock >= adapter || adapter >= filesystemLock || extensions >= secretLock {
		t.Fatalf("startup ordering is unsafe: %q", sql)
	}
}

func TestResolveStartupFilesEmbedsOnlyConnectionSecretContent(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "password")
	if err := os.WriteFile(path, []byte("sensitive'value"), 0o600); err != nil {
		t.Fatal(err)
	}
	sql, err := resolveStartupFiles(
		"SET VARIABLE password = (SELECT trim(content) FROM read_text('"+path+"'));",
		directory,
	)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sql, path) ||
		!strings.Contains(sql, `sensitive''value`) {
		t.Fatalf("resolved startup SQL = %q", sql)
	}
	if _, err := resolveStartupFiles(
		"SELECT * FROM read_text('/var/run/secrets/token')",
		directory,
	); err == nil {
		t.Fatal("startup file outside connection Secret was accepted")
	}
}

func TestQueryScriptCommitsOnlyWriteEndpoints(t *testing.T) {
	readOnly := queryScript(
		"SELECT * FROM lake.events", "EXECUTE plugin_query;", true, 100, "", "ducklake",
	)
	if !strings.Contains(readOnly, "READ ONLY") ||
		!strings.Contains(readOnly, "LIMIT 101") ||
		!strings.Contains(readOnly, "ROLLBACK") ||
		strings.Contains(readOnly, "COMMIT") {
		t.Fatalf("read-only script = %q", readOnly)
	}

	writer := queryScript(
		"INSERT INTO lake.events VALUES ($1) RETURNING *",
		"EXECUTE plugin_query(1);",
		false,
		100,
		"",
		"ducklake",
	)
	if strings.Contains(writer, "READ ONLY") ||
		strings.Contains(writer, "LIMIT 101") ||
		!strings.Contains(writer, "COMMIT;") ||
		strings.Contains(writer, "ROLLBACK") {
		t.Fatalf("writer script = %q", writer)
	}
}

func TestQueryScriptUsesDurableCheckpointForIdempotentWrite(t *testing.T) {
	sql := queryScript(
		"INSERT INTO lake.events VALUES ($1)",
		"EXECUTE plugin_query(1);",
		false,
		100,
		"job-123",
		"ducklake",
	)
	if strings.Contains(sql, "BEGIN TRANSACTION") {
		t.Fatalf("idempotent write opened a nested transaction: %q", sql)
	}
	if !strings.Contains(sql, "UPDATE lake.__plugin_duckdb_job_checkpoints") ||
		!strings.Contains(sql, "job-123") ||
		!strings.Contains(sql, "COMMIT;") {
		t.Fatalf("idempotent write script = %q", sql)
	}
}

func TestStatementScriptBindsAndCommitsOneStatement(t *testing.T) {
	sql, err := bindStatement(
		`CREATE TABLE events AS SELECT * FROM read_parquet($1)`,
		[]string{`'s3://bucket/file.parquet'`},
	)
	if err != nil {
		t.Fatal(err)
	}
	script := statementScript(sql, "job-123", "ducklake")
	if strings.Contains(script, "BEGIN TRANSACTION") ||
		!strings.Contains(script, "CREATE TABLE events AS") ||
		!strings.Contains(script, "UPDATE lake.__plugin_duckdb_job_checkpoints") ||
		!strings.Contains(script, "COMMIT;") {
		t.Fatalf("statement script = %q", script)
	}
}

func TestBindStatementRejectsAdditionalStatements(t *testing.T) {
	for _, sql := range []string{
		"CREATE TABLE events AS SELECT 1; DROP TABLE events",
		"CREATE TABLE events AS SELECT ';'; SELECT 2",
	} {
		if _, err := bindStatement(sql, nil); err == nil {
			t.Fatalf("statement accepted: %q", sql)
		}
	}
}

func TestIdempotencyTableMatchesTarget(t *testing.T) {
	if got := idempotencyTable("ducklake"); got != "lake.__plugin_duckdb_job_checkpoints" {
		t.Fatalf("DuckLake checkpoint table = %q", got)
	}
	if got := idempotencyTable("duckdb"); got != "main.__plugin_duckdb_job_checkpoints" {
		t.Fatalf("generic checkpoint table = %q", got)
	}
}
