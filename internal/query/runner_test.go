package query

import (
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
	want := "SET extension_directory = '/tmp/duckdb-extensions';\n" +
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
	sql := startupSQL(RunnerConfig{
		MaxMemoryBytes: 512 * 1024 * 1024,
		MaxSpillBytes:  4 * 1024 * 1024 * 1024,
		StartupSQL:     "CREATE SECRET target (TYPE s3, KEY_ID 'redacted');",
	})
	secretLock := strings.Index(sql, runtimeSecretLockdownSQL)
	adapter := strings.Index(sql, "CREATE SECRET target")
	filesystemLock := strings.Index(sql, runtimeFilesystemLockdownSQL)
	if secretLock < 0 || adapter < 0 || filesystemLock < 0 ||
		secretLock >= adapter || adapter >= filesystemLock {
		t.Fatalf("startup ordering is unsafe: %q", sql)
	}
}

func TestQueryScriptCommitsOnlyWriteEndpoints(t *testing.T) {
	readOnly := queryScript("SELECT * FROM lake.events", "EXECUTE plugin_query;", true, 100)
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
	)
	if strings.Contains(writer, "READ ONLY") ||
		strings.Contains(writer, "LIMIT 101") ||
		!strings.Contains(writer, "COMMIT;") ||
		strings.Contains(writer, "ROLLBACK") {
		t.Fatalf("writer script = %q", writer)
	}
}
