package query

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// DuckDB keeps running a script after a failed statement, so the fake does the same.
func TestFailedStatementIsNeverCommitted(t *testing.T) {
	directory := t.TempDir()
	received := filepath.Join(directory, "received.sql")
	fake := filepath.Join(directory, "duckdb")
	script := `#!/bin/sh
while IFS= read -r line; do
  printf '%s\n' "$line" >>'` + received + `'
  case "$line" in
    *missing_table*) echo 'Catalog Error: Table does not exist!' ;;
    ".print "*__plugin_duckdb_marker__*) printf '%s\n' "${line#.print }" ;;
  esac
done
`
	if err := os.WriteFile(fake, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(RunnerConfig{
		DuckDBPath: fake, TargetType: "ducklake", MaxResultRows: 10,
		MaxMemoryBytes: 1 << 26, MaxSpillBytes: 1 << 26,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()

	_, err = runner.Execute(t.Context(), Request{SQL: "DELETE FROM missing_table"})
	if err == nil {
		t.Fatal("failed statement reported success")
	}
	sent, err := os.ReadFile(received)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sent), "COMMIT;") || !strings.Contains(string(sent), "ROLLBACK;") {
		t.Fatalf("failed transaction was not rolled back:\n%s", sent)
	}
}

func TestDecodeResultBoundsRows(t *testing.T) {
	ordered, err := decodeResult([]string{`[{"zone":"a","trips":1,"avg":2}]`}, 2)
	if err != nil || !slices.Equal(ordered.Columns, []string{"zone", "trips", "avg"}) {
		t.Fatalf("columns must keep query order: %#v, %v", ordered.Columns, err)
	}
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

func TestResultMarshalJSONPreservesExactNumbers(t *testing.T) {
	result := Result{
		Columns: []string{"bigint", "hugeint", "decimal_min", "decimal_max"},
		Rows: []map[string]any{{
			"bigint":      json.Number("9007199254740993"),
			"hugeint":     json.Number("170141183460469231731687303715884105727"),
			"decimal_min": json.Number("-99999999999999999999999999999999999999"),
			"decimal_max": json.Number("99999999999999999999999999.999999999999999999999999"),
		}},
		RowCount: 1,
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, exact := range []string{
		"9007199254740993",
		"170141183460469231731687303715884105727",
		"-99999999999999999999999999999999999999",
		"99999999999999999999999999.999999999999999999999999",
	} {
		if !strings.Contains(text, `"value":"`+exact+`"`) {
			t.Fatalf("exact value %s missing from %s", exact, text)
		}
	}
	if strings.Count(text, `"$duckdbType":"number"`) != 4 {
		t.Fatalf("numeric tags = %s", text)
	}
}

func TestExecuteCancelsWhileWaitingForRunner(t *testing.T) {
	runner := &Runner{execution: make(chan struct{}, 1)}
	if err := runner.lockExecution(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runner.unlockExecution)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := runner.Execute(ctx, Request{SQL: "SELECT 1"})
		done <- err
	}()

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrCanceled) {
			t.Fatalf("Execute error = %v, want %v", err, ErrCanceled)
		}
	case <-time.After(time.Second):
		t.Fatal("Execute did not stop after its queued request was canceled")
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
	input := `Invalid Input Error: secret 'hunter2' and path "/tmp/private" failed: ` +
		`password=hunter2 uri=postgres://alice:hunter2@db/internal`
	want := `Invalid Input Error: secret <redacted> and path <redacted> failed: ` +
		`password=<redacted> uri=<redacted>`
	if got := SanitizeError(input); got != want {
		t.Fatalf("sanitized error = %q, want %q", got, want)
	}
}

func TestStartupSQLMakesLakeTheDefaultDatabase(t *testing.T) {
	for targetType, want := range map[string]bool{"ducklake": true, "duckdb": false} {
		sql, err := startupSQL(RunnerConfig{
			TargetType: targetType,
			StartupSQL: "ATTACH 'ducklake:catalog' AS lake",
		})
		if err != nil {
			t.Fatal(err)
		}
		use := strings.Index(sql, "USE lake;")
		if (use >= 0) != want || want && use < strings.Index(sql, "ATTACH ") {
			t.Fatalf("%s startup SQL = %q", targetType, sql)
		}
	}
}

func TestStartupSQLLocksSecretsBeforeAdapterAndCleansCredentials(t *testing.T) {
	sql, err := startupSQL(RunnerConfig{
		MaxMemoryBytes: 512 * 1024 * 1024,
		MaxSpillBytes:  4 * 1024 * 1024 * 1024,
		StartupSQL: "CREATE SECRET target (TYPE s3, KEY_ID 'redacted');\n" +
			"SET VARIABLE catalog_password = 'redacted';\n" +
			"SET VARIABLE storage_secret_access = 'redacted';\n" +
			"SET VARIABLE future_token = 'x';",
	})
	if err != nil {
		t.Fatal(err)
	}
	secretLock := strings.Index(sql, runtimeSecretLockdownSQL)
	extensions := strings.Index(sql, runtimeConnectorExtensionsSQL)
	adapter := strings.Index(sql, "CREATE SECRET target")
	if secretLock < 0 || adapter < 0 || extensions < 0 ||
		secretLock >= adapter || extensions >= secretLock {
		t.Fatalf("startup ordering is unsafe: %q", sql)
	}
	cleanupSQL := credentialVariableCleanupSQL(
		"CREATE SECRET target (TYPE s3, KEY_ID 'redacted');\n" +
			"SET VARIABLE catalog_password = 'redacted';\n" +
			"SET VARIABLE storage_secret_access = 'redacted';\n" +
			"SET VARIABLE future_token = 'x';",
	)
	cleanup := strings.Index(sql, cleanupSQL)
	if cleanup <= adapter {
		t.Fatalf("credential variables remain available after attachment: %q", sql)
	}
	if strings.Contains(sql, "SET disabled_filesystems") {
		t.Fatalf("startup installed an irreversible filesystem policy: %q", sql)
	}
	if !strings.Contains(cleanupSQL, "RESET VARIABLE future_token;") {
		t.Fatalf("dynamic credential variable cleanup is incomplete: %q", cleanupSQL)
	}
	for _, name := range []string{
		"catalog_password", "storage_secret_access", "future_token",
	} {
		if !strings.Contains(sql[cleanup:], "RESET VARIABLE "+name+";") {
			t.Fatalf("startup cleanup omitted %s", name)
		}
	}
}

func TestClientSQLCannotReadAttachedCredentialsOrRemoteURLs(t *testing.T) {
	queries := []string{
		"SELECT getvariable('catalog_password')",
		"SELECT * FROM duckdb_variables()",
		"SELECT * FROM duckdb_secrets()",
		"SELECT * FROM duckdb_databases()",
		"SELECT content FROM read_text('/var/run/plugin-duckdb/auth/token')",
		"SELECT * FROM read_csv('/var/run/secrets/kubernetes.io/serviceaccount/token')",
		"LOAD unapproved_extension",
		"SELECT * FROM read_parquet('http://169.254.169.254/latest/meta-data')",
		"SELECT * FROM read_parquet('https://' || 'example.test/data.parquet')",
		"SELECT * FROM postgres_scan('postgresql://db:5432/internal', 'public', 'users')",
		"SELECT * FROM 'https://10.0.0.1/private.parquet'",
		"SELECT * FROM query('SELECT * FROM read_parquet(''http'' || ''://169.254.169.254/x'')')",
	}
	for _, sql := range queries {
		if err := validateRemoteAccess(t.Context(), Request{SQL: sql}, nil); err == nil {
			t.Fatalf("client query allowed: %s", sql)
		}
	}
}

func TestRemoteConnectorCapabilityRequiresFixedPublicShape(t *testing.T) {
	originalLookup := lookupHost
	lookupHost = func(_ context.Context, _, host string) ([]net.IP, error) {
		if host == "public.example" {
			return []net.IP{net.ParseIP("203.0.113.10")}, nil
		}
		return []net.IP{net.ParseIP("10.0.0.10")}, nil
	}
	t.Cleanup(func() { lookupHost = originalLookup })
	valid := Request{
		SQL:              `CREATE TABLE "main"."events" AS SELECT * FROM read_parquet($1)`,
		Parameters:       []any{"s3://approved-bucket/path/events.parquet"},
		Statement:        true,
		RemoteFilesystem: true,
	}
	literals, err := parameterLiterals(valid.Parameters)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateRemoteAccess(t.Context(), valid, literals); err != nil {
		t.Fatal(err)
	}
	for _, request := range []Request{
		{
			SQL:              `CREATE TABLE "main"."events" AS SELECT * FROM read_parquet('https://169.254.169.254/data')`,
			Parameters:       []any{"https://169.254.169.254/data"},
			Statement:        true,
			RemoteFilesystem: true,
		},
		{
			SQL:              `CREATE TABLE "main"."events" AS SELECT * FROM read_parquet($1)`,
			Parameters:       []any{"https://internal.example/data.parquet"},
			Statement:        true,
			RemoteFilesystem: true,
		},
		{
			SQL:              `CREATE TABLE "main"."events" AS SELECT * FROM read_parquet($1)`,
			Parameters:       []any{"https://public.example@169.254.169.254/data.parquet"},
			Statement:        true,
			RemoteFilesystem: true,
		},
		{
			SQL:              `CREATE TABLE "main"."events" AS SELECT * FROM read_parquet('https://' || 'internal/data')`,
			Parameters:       []any{"https://internal/data"},
			Statement:        true,
			RemoteFilesystem: true,
		},
		{
			SQL:              `CREATE TABLE "main"."events" AS SELECT * FROM read_parquet($1); SELECT 2`,
			Parameters:       []any{"s3://approved-bucket/path/events.parquet"},
			Statement:        true,
			RemoteFilesystem: true,
		},
	} {
		parameters, _ := parameterLiterals(request.Parameters)
		if err := validateRemoteAccess(t.Context(), request, parameters); err == nil {
			t.Fatalf("remote request allowed: %#v", request)
		}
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

func TestQueryScriptRunsDDLWithoutPrepare(t *testing.T) {
	ddl := queryScript("-- new\nCREATE TABLE lake.t (a INT) -- end", "EXECUTE plugin_query;",
		false, 100, "", "ducklake")
	if strings.Contains(ddl, "PREPARE") || !strings.Contains(ddl, "-- end\n;") {
		t.Fatalf("DDL script = %q", ddl)
	}
	readOnly := queryScript("DROP TABLE lake.t", "EXECUTE plugin_query;", true, 100, "", "ducklake")
	if !strings.Contains(readOnly, "PREPARE plugin_query AS SELECT * FROM (DROP") {
		t.Fatalf("read-only DDL escaped the SELECT wrapper: %q", readOnly)
	}
}

func TestHasDotCommand(t *testing.T) {
	for sql, want := range map[string]bool{
		".shell id":                 true,
		"SELECT 1;\r\n.read /etc/x": true,
		"SELECT .5":                 false,
		"SELECT 'a.b'\n  .lower()":  false,
	} {
		if got := hasDotCommand(sql); got != want {
			t.Errorf("hasDotCommand(%q) = %v, want %v", sql, got, want)
		}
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
		strings.Contains(writer, "COMMIT") ||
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
		!strings.Contains(sql, "job-123") {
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
	script := statementScript(sql, "job-123", "ducklake", false, nil, nil)
	if strings.Contains(script, "BEGIN TRANSACTION") ||
		!strings.Contains(script, "CREATE TABLE events AS") ||
		!strings.Contains(script, "UPDATE lake.__plugin_duckdb_job_checkpoints") {
		t.Fatalf("statement script = %q", script)
	}
}

func TestStatementScriptKeepsRemoteConnectorFilesystemAvailable(t *testing.T) {
	script := statementScript(
		`SELECT * FROM read_parquet($1)`,
		"",
		"duckdb",
		true,
		nil,
		nil,
	)
	if strings.Contains(script, "SET disabled_filesystems") ||
		strings.Contains(script, "COMMIT") {
		t.Fatalf("remote statement script = %q", script)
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

func TestIdempotencyBeginSQLSupportsConstraintFreeDuckLake(t *testing.T) {
	sql := idempotencyBeginSQL(idempotencyTable("ducklake"), "job-123")
	for _, forbidden := range []string{"PRIMARY KEY", "ON CONFLICT", "RETURNING"} {
		if strings.Contains(sql, forbidden) {
			t.Fatalf("DuckLake idempotency SQL contains unsupported %q: %q", forbidden, sql)
		}
	}
	if !strings.Contains(sql, "completed") ||
		!strings.Contains(sql, "AS acquired") {
		t.Fatalf("DuckLake idempotency SQL = %q", sql)
	}
}

func TestIncrementalStatementUsesAtomicWatermarkCheckpoint(t *testing.T) {
	script := statementScript(
		`SELECT * FROM source ORDER BY updated_at, id LIMIT 100`,
		"run-123",
		"ducklake",
		false,
		&StatementProgress{Schema: "lake", Table: "events", Delta: true},
		&IncrementalProgress{
			CheckpointKey:    "events-watermark",
			WatermarkColumn:  "updated_at",
			TieBreakerColumn: "id",
			Schema:           "lake",
			Table:            "events",
		},
	)
	for _, required := range []string{
		"CREATE TABLE IF NOT EXISTS lake.__plugin_duckdb_import_checkpoints",
		"__plugin_duckdb_import_watermark",
		"CREATE OR REPLACE TEMP TABLE __plugin_duckdb_import_batch AS SELECT",
		`INSERT INTO "lake"."events" SELECT * FROM __plugin_duckdb_import_batch`,
		"FROM __plugin_duckdb_import_batch ORDER BY \"updated_at\" DESC, \"id\" DESC",
		"DELETE FROM lake.__plugin_duckdb_import_checkpoints",
		"UPDATE lake.__plugin_duckdb_job_checkpoints",
		"rowsAffected",
	} {
		if !strings.Contains(script, required) {
			t.Fatalf("incremental script missing %q: %q", required, script)
		}
	}
	if strings.Contains(script, "PRIMARY KEY") || strings.Contains(script, "ON CONFLICT") {
		t.Fatalf("incremental checkpoint uses DuckLake-unsupported constraints: %q", script)
	}
}

func TestIncrementalBatchCheckpointDoesNotReadDestinationGlobalState(t *testing.T) {
	script := statementScript(
		`SELECT * FROM postgres_scan('redacted', 'public', 'events') ORDER BY updated_at, id LIMIT 3`,
		"run-2", "ducklake", false,
		&StatementProgress{Schema: "lake", Table: "events", Delta: true},
		&IncrementalProgress{
			CheckpointKey: "events-v1", WatermarkColumn: "updated_at",
			TieBreakerColumn: "id", Schema: "lake", Table: "events",
		},
	)
	checkpointIndex := strings.Index(script, "INSERT INTO lake.__plugin_duckdb_import_checkpoints")
	destinationIndex := strings.Index(script, `INSERT INTO "lake"."events"`)
	batchIndex := strings.Index(script, "CREATE OR REPLACE TEMP TABLE __plugin_duckdb_import_batch")
	if checkpointIndex < 0 || destinationIndex < batchIndex ||
		!strings.Contains(script[checkpointIndex:], "FROM __plugin_duckdb_import_batch") {
		t.Fatalf("batch checkpoint script = %q", script)
	}

	if strings.Contains(script[checkpointIndex:], `MAX("updated_at")`) ||
		strings.Contains(script[checkpointIndex:], `FROM "lake"."events"`) {
		t.Fatalf("checkpoint derives from destination global state: %q", script)
	}
}

func TestIncrementalMergeReplacesMatchingRowsInOneTransaction(t *testing.T) {
	script := statementScript(
		`SELECT * FROM source ORDER BY updated_at, id LIMIT 100`,
		"merge-123",
		"ducklake",
		false,
		&StatementProgress{Schema: "lake", Table: "accounts", Delta: true},
		&IncrementalProgress{
			CheckpointKey:    "accounts-watermark",
			WatermarkColumn:  "updated_at",
			TieBreakerColumn: "id",
			Schema:           "lake",
			Table:            "accounts",
			MergeColumns:     []string{"tenant_id", "id"},
		},
	)
	for _, required := range []string{
		"CREATE TABLE IF NOT EXISTS \"lake\".\"accounts\" AS " +
			"SELECT * FROM __plugin_duckdb_import_batch LIMIT 0",
		"DELETE FROM \"lake\".\"accounts\" AS target USING " +
			"__plugin_duckdb_import_batch AS source",
		`target."tenant_id" = source."tenant_id"`,
		`target."id" = source."id"`,
		`INSERT INTO "lake"."accounts" SELECT * FROM __plugin_duckdb_import_batch`,
		"INSERT INTO lake.__plugin_duckdb_import_checkpoints",
		"UPDATE lake.__plugin_duckdb_job_checkpoints",
	} {
		if !strings.Contains(script, required) {
			t.Fatalf("incremental merge script missing %q: %q", required, script)
		}
	}
	if strings.Index(script, `DELETE FROM "lake"."accounts"`) >
		strings.Index(script, "INSERT INTO lake.__plugin_duckdb_import_checkpoints") {
		t.Fatalf("merge is not applied before checkpoint: %q", script)
	}
}

func TestIncrementalSeededBoundaryTieAdvancesOnlyExactTuple(t *testing.T) {
	seed := []struct {
		watermark string
		id        int
	}{
		{"2026-01-01", 1},
		{"2026-01-02", 1},
		{"2026-01-02", 2},
		{"2026-01-02", 3},
		{"2026-01-02", 4},
	}
	limit := 3
	first := seed[:limit]
	checkpoint := first[len(first)-1]
	next := make([]string, 0)
	for _, row := range seed[limit:] {
		if row.watermark > checkpoint.watermark ||
			(row.watermark == checkpoint.watermark && row.id > checkpoint.id) {
			next = append(next, strconv.Itoa(row.id))
		}
	}
	if checkpoint.watermark != "2026-01-02" || checkpoint.id != 2 ||
		len(next) != 2 || next[0] != "3" || next[1] != "4" {
		t.Fatalf("checkpoint = %#v, next = %v", checkpoint, next)
	}

	script := statementScript(
		`SELECT * FROM source ORDER BY updated_at, id LIMIT 3`,
		"tie-boundary", "ducklake", false,
		&StatementProgress{Schema: "lake", Table: "events", Delta: true},
		&IncrementalProgress{
			CheckpointKey: "events-v1", WatermarkColumn: "updated_at",
			TieBreakerColumn: "id", Schema: "lake", Table: "events",
		},
	)
	if !strings.Contains(script, `ORDER BY "updated_at" DESC, "id" DESC LIMIT 1`) {
		t.Fatalf("tie-breaker checkpoint is not tuple ordered: %q", script)
	}
}

func TestExportScriptUsesBoundedProgressAndDefersCheckpoint(t *testing.T) {
	script := statementScript(
		`COPY (SELECT * FROM "lake"."events" LIMIT 25) TO 's3://bucket/events.staging' (FORMAT PARQUET)`,
		"export-1", "ducklake", true,
		&StatementProgress{Schema: "lake", Table: "events"},
		&ExportProgress{OperationKey: "export-1", RowLimit: 25},
	)
	if !strings.Contains(script, `LEAST((SELECT count(*)::BIGINT FROM "lake"."events"), 25::BIGINT)`) ||
		strings.Contains(script, "UPDATE lake.__plugin_duckdb_job_checkpoints") ||
		strings.Contains(script, "COMMIT;") {
		t.Fatalf("export staging script = %q", script)
	}
}

func TestDecodeResultUsesFinalProgressDocument(t *testing.T) {
	result, err := decodeResult([]string{
		`[{"Count":10}]`,
		`[{"rowsAffected":10,"bytesAffected":0,"bytesKnown":false}]`,
	}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if result.RowsAffected != 10 || result.BytesKnown {
		t.Fatalf("progress result = %#v", result)
	}
}
