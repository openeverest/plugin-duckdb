package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunSubmitsIdempotentQuery(t *testing.T) {
	var submitted queryRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/queries/query-1":
			http.Error(w, "not found", http.StatusNotFound)
		case "POST /api/v1/query":
			if err := json.NewDecoder(r.Body).Decode(&submitted); err != nil {
				t.Fatal(err)
			}
			_ = json.NewEncoder(w).Encode(queryResult{
				QueryID:  submitted.ID,
				RowCount: 3,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	result, err := run(config{
		endpointURL:    server.URL,
		token:          "token",
		queryID:        "query-1",
		idempotencyKey: "run-1",
		sql:            "INSERT INTO lake.events VALUES ($1)",
		parameters:     []any{json.Number("1")},
		timeout:        time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.RowCount != 3 || submitted.ID != "query-1" ||
		submitted.IdempotencyKey != "run-1" {
		t.Fatalf("result = %#v request = %#v", result, submitted)
	}
}

func TestRunRetriesTransientSubmission(t *testing.T) {
	submissions := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		submissions++
		var request queryRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request.ID != "query-1" {
			t.Fatalf("retry request = %#v", request)
		}
		if submissions == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(queryResult{QueryID: request.ID, RowsAffected: 2})
	}))
	defer server.Close()

	result, err := run(config{
		endpointURL: server.URL,
		token:       "token",
		queryID:     "query-1",
		sql:         "INSERT INTO events VALUES (1)",
		statement:   true,
		timeout:     time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if submissions != 2 || result.RowsAffected != 2 {
		t.Fatalf("submissions = %d, result = %#v", submissions, result)
	}
}

func TestRunSubmitsConnectorStatement(t *testing.T) {
	var submitted queryRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&submitted); err != nil {
			t.Fatal(err)
		}
		_ = json.NewEncoder(w).Encode(queryResult{QueryID: submitted.ID})
	}))
	defer server.Close()

	_, err := run(config{
		endpointURL:    server.URL,
		token:          "token",
		queryID:        "query-1",
		idempotencyKey: "run-1",
		sql:            "CREATE TABLE events AS SELECT 1",
		statement:      true,
		timeout:        time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !submitted.Statement {
		t.Fatalf("connector request = %#v", submitted)
	}
}

func TestLoadConfigMarksRawSQLAsStatement(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DUCKDB_AUTH_TOKEN_FILE", tokenPath)
	t.Setenv("DUCKDB_JOB_TIMEOUT", "1m")
	t.Setenv("DUCKDB_JOB_PARAMETERS", "[]")
	t.Setenv("DUCKDB_JOB_SQL", "CREATE TABLE events (id BIGINT)")
	t.Setenv("DUCKDB_JOB_IDEMPOTENCY_KEY", "create-events")
	t.Setenv("DUCKDB_JOB_RUN", "1")
	t.Setenv("DUCKDB_ENDPOINT_URL", "http://duckdb")
	t.Setenv("DUCKDB_JOB_CONNECTOR", "")

	got, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !got.statement {
		t.Fatal("raw DuckDBJob SQL must execute as a statement")
	}
}

func TestRunRetriesRetryableQuotaResponse(t *testing.T) {
	submissions := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		submissions++
		if r.Header.Get("X-DuckDB-Workload") != "job" {
			t.Fatal("job workload class was not propagated")
		}
		if submissions == 1 {
			w.Header().Set("Retry-After", "0")
			http.Error(w, `{"error":{"code":"job_quota_exceeded"}}`, http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode(queryResult{QueryID: "query-1"})
	}))
	defer server.Close()
	_, err := run(config{
		endpointURL: server.URL, token: "token", queryID: "query-1",
		sql: "INSERT INTO events VALUES (1)", timeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if submissions != 2 {
		t.Fatalf("submissions = %d", submissions)
	}
}

func TestRunReturnsExistingSuccessfulQuery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Fatal("query was submitted twice")
		}
		_ = json.NewEncoder(w).Encode(queryStatus{
			ID:    "query-1",
			State: "succeeded",
			Result: &queryResult{
				QueryID:  "query-1",
				RowCount: 7,
			},
		})
	}))
	defer server.Close()

	result, err := run(config{
		endpointURL: server.URL,
		token:       "token",
		queryID:     "query-1",
		timeout:     time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.RowCount != 7 {
		t.Fatalf("result = %#v", result)
	}
}

func TestRunRetriesFailedPriorAttemptWithSameCheckpointKey(t *testing.T) {
	posted := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(queryStatus{
				ID:    "query-1",
				State: "failed",
				Error: &struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				}{Code: "query_failed", Message: "retryable attempt failed"},
			})
			return
		}
		posted = true
		var request queryRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		_ = json.NewEncoder(w).Encode(queryResult{
			QueryID: request.ID, RowsAffected: 4, ProgressKnown: true,
		})
	}))
	defer server.Close()
	result, err := run(config{
		endpointURL: server.URL, token: "token", queryID: "query-1",
		idempotencyKey: "operation-1", sql: "INSERT INTO events VALUES (1)",
		statement: true, timeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !posted || result.RowsAffected != 4 {
		t.Fatalf("posted = %v result = %#v", posted, result)
	}
}

func TestConnectorQueryReadsPostgresSecret(t *testing.T) {
	directory := t.TempDir()
	secret := "postgresql://user:password@db.internal/app"
	if err := os.WriteFile(filepath.Join(directory, "database-uri"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	var connector jobConnector
	err := json.Unmarshal([]byte(`{
		"type":"Postgres",
		"secretRef":{"name":"source-db"},
		"postgres":{"connectionKey":"database-uri","schema":"public","table":"events"},
		"destination":{"schema":"lake","table":"events","mode":"Append"}
	}`), &connector)
	if err != nil {
		t.Fatal(err)
	}

	plan, err := buildConnectorQuery(connector, directory)
	if err != nil {
		t.Fatal(err)
	}
	sql, parameters := plan.sql, plan.parameters
	if sql != `INSERT INTO "lake"."events" SELECT * FROM postgres_scan($1, $2, $3)` {
		t.Fatalf("SQL = %q", sql)
	}
	if len(parameters) != 3 || parameters[0] != secret ||
		parameters[1] != "public" || parameters[2] != "events" {
		t.Fatalf("parameters = %#v", parameters)
	}
	if strings.Contains(sql, secret) {
		t.Fatal("source credential was embedded in SQL")
	}
}

func TestConnectorQuerySupportsParquetURIAndSecret(t *testing.T) {
	t.Run("URI", func(t *testing.T) {
		var connector jobConnector
		err := json.Unmarshal([]byte(`{
			"type":"Parquet",
			"parquet":{"uri":"s3://public/events.parquet"},
			"destination":{"table":"events"}
		}`), &connector)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := buildConnectorQuery(connector, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		sql, parameters := plan.sql, plan.parameters
		if sql != `CREATE TABLE "main"."events" AS SELECT * FROM read_parquet($1) LIMIT 100000` ||
			len(parameters) != 1 || parameters[0] != "s3://public/events.parquet" {
			t.Fatalf("SQL = %q parameters = %#v", sql, parameters)
		}
	})

	t.Run("Secret", func(t *testing.T) {
		directory := t.TempDir()
		uri := "https://storage.example/import.parquet?signature=secret"
		if err := os.WriteFile(filepath.Join(directory, "source-url"), []byte(uri), 0o600); err != nil {
			t.Fatal(err)
		}
		var connector jobConnector
		err := json.Unmarshal([]byte(`{
			"type":"Parquet",
			"secretRef":{"name":"source"},
			"parquet":{"uriKey":"source-url"},
			"destination":{"table":"events","mode":"Append"}
		}`), &connector)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := buildConnectorQuery(connector, directory)
		if err != nil {
			t.Fatal(err)
		}
		sql, parameters := plan.sql, plan.parameters
		if strings.Contains(sql, uri) ||
			len(parameters) != 1 || parameters[0] != uri {
			t.Fatalf("SQL = %q parameters = %#v", sql, parameters)
		}
	})
}

func TestConnectorQueryRejectsLocalParquetURI(t *testing.T) {
	var connector jobConnector
	err := json.Unmarshal([]byte(`{
		"type":"Parquet",
		"parquet":{"uri":"file:///var/run/secrets/token"},
		"destination":{"table":"events"}
	}`), &connector)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := connectorQuery(connector, t.TempDir()); err == nil {
		t.Fatal("local Parquet URI was accepted")
	}
}

func TestConnectorQuerySupportsBoundedCSVAndJSON(t *testing.T) {
	for _, test := range []struct {
		name, encoded, sqlPart string
	}{
		{
			name:    "CSV",
			encoded: `{"type":"CSV","csv":{"uri":"https://data.example/events.csv","delimiter":"|","header":true,"maxRows":25},"destination":{"table":"events"}}`,
			sqlPart: `read_csv($1, delim=$2, header=$3) LIMIT 25`,
		},
		{
			name:    "JSON",
			encoded: `{"type":"JSON","json":{"uri":"s3://public/events.json","jsonFormat":"newline_delimited","maxRows":30},"destination":{"table":"events","mode":"Append"}}`,
			sqlPart: `read_json_auto($1, format=$2) LIMIT 30`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var connector jobConnector
			if err := json.Unmarshal([]byte(test.encoded), &connector); err != nil {
				t.Fatal(err)
			}
			plan, err := buildConnectorQuery(connector, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(plan.sql, test.sqlPart) || !plan.remoteFilesystem ||
				plan.progress == nil || plan.progress.Table != "events" {
				t.Fatalf("plan = %#v", plan)
			}
		})
	}
}

func TestConnectorQueryBuildsIncrementalPostgresAndSafeExport(t *testing.T) {
	directory := t.TempDir()
	const secret = "postgresql://user:password@db.internal/app"
	if err := os.WriteFile(filepath.Join(directory, "uri"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	var incremental jobConnector
	if err := json.Unmarshal([]byte(`{
		"type":"Postgres","secretRef":{"name":"source"},
		"postgres":{"schema":"public","table":"events","incremental":{
			"watermarkColumn":"updated_at","tieBreakerColumn":"id","checkpointKey":"events-watermark",
			"watermarkType":"Timestamp","initialValue":"2026-01-01","initialTieBreakerValue":"0","maxRows":50}},
		"destination":{"schema":"lake","table":"events","mode":"Append"}
	}`), &incremental); err != nil {
		t.Fatal(err)
	}
	plan, err := buildConnectorQuery(incremental, directory)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.sql, `("updated_at", "id") > (CAST(COALESCE(`) ||
		!strings.Contains(plan.sql, "LIMIT 50") ||
		plan.incremental == nil || strings.Contains(plan.sql, secret) {
		t.Fatalf("incremental plan = %#v", plan)
	}

	var merge jobConnector
	if err := json.Unmarshal([]byte(`{
		"type":"Postgres","secretRef":{"name":"source"},
		"postgres":{"schema":"public","table":"accounts","incremental":{
			"watermarkColumn":"updated_at","tieBreakerColumn":"id","checkpointKey":"accounts-watermark",
			"watermarkType":"Timestamp","initialValue":"2026-01-01","initialTieBreakerValue":"0",
			"mergeColumns":["tenant_id","id"],"maxRows":25}},
		"destination":{"schema":"lake","table":"accounts","mode":"Merge"}
	}`), &merge); err != nil {
		t.Fatal(err)
	}
	plan, err = buildConnectorQuery(merge, directory)
	if err != nil {
		t.Fatal(err)
	}
	if plan.incremental == nil ||
		len(plan.incremental.MergeColumns) != 2 ||
		plan.incremental.MergeColumns[0] != "tenant_id" {
		t.Fatalf("merge plan = %#v", plan)
	}

	var export jobConnector
	if err := json.Unmarshal([]byte(`{
		"type":"Export","export":{"uri":"s3://exports/daily/events.csv","format":"CSV","maxRows":10},
		"destination":{"schema":"lake","table":"events","mode":"Create"}
	}`), &export); err != nil {
		t.Fatal(err)
	}
	plan, err = buildConnectorQuery(export, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if plan.sql != `COPY (SELECT * FROM "lake"."events" LIMIT 10) TO $1 (FORMAT CSV)` {
		t.Fatalf("export SQL = %q", plan.sql)
	}
}

func TestConnectorQueryRejectsInvalidMergeColumns(t *testing.T) {
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "uri"),
		[]byte("postgresql://user:password@db.internal/app"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, encoded := range []string{
		`{"type":"Postgres","secretRef":{"name":"source"},"postgres":{"schema":"public","table":"events","incremental":{"watermarkColumn":"updated_at","tieBreakerColumn":"id","checkpointKey":"events","watermarkType":"Timestamp","initialValue":"2026-01-01","initialTieBreakerValue":"0"}},"destination":{"table":"events","mode":"Merge"}}`,
		`{"type":"Postgres","secretRef":{"name":"source"},"postgres":{"schema":"public","table":"events","incremental":{"watermarkColumn":"updated_at","tieBreakerColumn":"id","checkpointKey":"events","watermarkType":"Timestamp","initialValue":"2026-01-01","initialTieBreakerValue":"0","mergeColumns":["id","id"]}},"destination":{"table":"events","mode":"Merge"}}`,
	} {
		var connector jobConnector
		if err := json.Unmarshal([]byte(encoded), &connector); err != nil {
			t.Fatal(err)
		}
		if _, err := buildConnectorQuery(connector, directory); err == nil {
			t.Fatalf("invalid merge connector accepted: %s", encoded)
		}
	}
}

func TestConnectorQueryRejectsUnsafeExportURI(t *testing.T) {
	var connector jobConnector
	_ = json.Unmarshal([]byte(`{
		"type":"Export","export":{"uri":"file:///etc/passwd","format":"Parquet"},
		"destination":{"table":"events","mode":"Create"}
	}`), &connector)
	if _, _, err := connectorQuery(connector, t.TempDir()); err == nil {
		t.Fatal("local export URI was accepted")
	}
}

var _ = context.Background
