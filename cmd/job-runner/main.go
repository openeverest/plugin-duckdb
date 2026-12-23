package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/openeverest/plugin-duckdb/internal/jobkey"
	"github.com/openeverest/plugin-duckdb/internal/query"
)

const (
	terminationMessagePath = "/dev/termination-log"
	maxQueryResponse       = 9 * 1024 * 1024
	connectorSecret        = "/var/run/plugin-duckdb/source"
)

type queryRequest struct {
	ID               string            `json:"id"`
	SQL              string            `json:"sql"`
	Parameters       []any             `json:"parameters,omitempty"`
	IdempotencyKey   string            `json:"idempotencyKey,omitempty"`
	Statement        bool              `json:"statement,omitempty"`
	RemoteFilesystem bool              `json:"remoteFilesystem,omitempty"`
	Progress         *queryProgress    `json:"progress,omitempty"`
	Incremental      *queryIncremental `json:"incremental,omitempty"`
	HTTP             *queryHTTP        `json:"http,omitempty"`
	Export           *queryExport      `json:"export,omitempty"`
	Connector        string            `json:"connector,omitempty"`
}

type queryProgress struct {
	Schema string `json:"schema"`
	Table  string `json:"table"`
	Delta  bool   `json:"delta,omitempty"`
}

type queryResult struct {
	QueryID       string           `json:"queryId"`
	Rows          []map[string]any `json:"rows"`
	RowCount      int              `json:"rowCount"`
	Truncated     bool             `json:"truncated"`
	RowsAffected  int64            `json:"rowsAffected,omitempty"`
	BytesAffected int64            `json:"bytesAffected,omitempty"`
	BytesKnown    bool             `json:"bytesKnown,omitempty"`
	ProgressKnown bool             `json:"progressKnown,omitempty"`
	Error         *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type queryStatus struct {
	ID     string       `json:"id"`
	State  string       `json:"state"`
	Result *queryResult `json:"result,omitempty"`
	Error  *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func main() {
	config, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	_, err = run(config)
	if err != nil {
		// The controller copies this onto the job's status. SQL errors are
		// redacted by the same rules the runtime applies to them.
		_ = os.WriteFile(terminationMessagePath, []byte(query.SanitizeError(err.Error())), 0o600)
		log.Fatal(err)
	}
	log.Printf("DuckDB job completed")
}

type config struct {
	endpointURL      string
	token            string
	queryID          string
	idempotencyKey   string
	sql              string
	parameters       []any
	timeout          time.Duration
	statement        bool
	remoteFilesystem bool
	progress         *queryProgress
	incremental      *queryIncremental
	httpSource       *queryHTTP
	export           *queryExport
	connector        string
}

type jobConnector struct {
	Type      string `json:"type"`
	SecretRef *struct {
		Name string `json:"name"`
	} `json:"secretRef,omitempty"`
	Postgres *struct {
		ConnectionKey string `json:"connectionKey,omitempty"`
		Schema        string `json:"schema"`
		Table         string `json:"table"`
		Incremental   *struct {
			WatermarkColumn        string   `json:"watermarkColumn"`
			TieBreakerColumn       string   `json:"tieBreakerColumn"`
			TieBreakerType         string   `json:"tieBreakerType,omitempty"`
			CheckpointKey          string   `json:"checkpointKey"`
			WatermarkType          string   `json:"watermarkType"`
			InitialValue           string   `json:"initialValue"`
			InitialTieBreakerValue string   `json:"initialTieBreakerValue"`
			MergeColumns           []string `json:"mergeColumns,omitempty"`
			MaxRows                int32    `json:"maxRows,omitempty"`
		} `json:"incremental,omitempty"`
	} `json:"postgres,omitempty"`
	Parquet *struct {
		URI          string   `json:"uri,omitempty"`
		URIKey       string   `json:"uriKey,omitempty"`
		AllowedHosts []string `json:"allowedHosts,omitempty"`
		MaxBytes     int64    `json:"maxBytes,omitempty"`
		MaxRows      int32    `json:"maxRows,omitempty"`
	} `json:"parquet,omitempty"`
	CSV *struct {
		URI          string   `json:"uri,omitempty"`
		URIKey       string   `json:"uriKey,omitempty"`
		AllowedHosts []string `json:"allowedHosts,omitempty"`
		MaxBytes     int64    `json:"maxBytes,omitempty"`
		Delimiter    string   `json:"delimiter,omitempty"`
		Header       *bool    `json:"header,omitempty"`
		JSONFormat   string   `json:"jsonFormat,omitempty"`
		MaxRows      int32    `json:"maxRows,omitempty"`
	} `json:"csv,omitempty"`
	JSON *struct {
		URI          string   `json:"uri,omitempty"`
		URIKey       string   `json:"uriKey,omitempty"`
		AllowedHosts []string `json:"allowedHosts,omitempty"`
		MaxBytes     int64    `json:"maxBytes,omitempty"`
		Delimiter    string   `json:"delimiter,omitempty"`
		Header       *bool    `json:"header,omitempty"`
		JSONFormat   string   `json:"jsonFormat,omitempty"`
		MaxRows      int32    `json:"maxRows,omitempty"`
	} `json:"json,omitempty"`
	Export *struct {
		URI     string `json:"uri,omitempty"`
		URIKey  string `json:"uriKey,omitempty"`
		Format  string `json:"format"`
		MaxRows int32  `json:"maxRows,omitempty"`
	} `json:"export,omitempty"`
	Destination struct {
		Schema string `json:"schema,omitempty"`
		Table  string `json:"table"`
		Mode   string `json:"mode,omitempty"`
	} `json:"destination"`
}

type queryIncremental struct {
	CheckpointKey    string   `json:"checkpointKey"`
	WatermarkColumn  string   `json:"watermarkColumn"`
	Schema           string   `json:"schema"`
	Table            string   `json:"table"`
	TieBreakerColumn string   `json:"tieBreakerColumn,omitempty"`
	MergeColumns     []string `json:"mergeColumns,omitempty"`
}

type queryHTTP struct {
	Parameter    int      `json:"parameter"`
	AllowedHosts []string `json:"allowedHosts"`
	MaxBytes     int64    `json:"maxBytes"`
}

type queryExport struct {
	Format       string `json:"format"`
	OperationKey string `json:"operationKey"`
	RowLimit     int64  `json:"rowLimit"`
}

func loadConfig() (config, error) {
	tokenBytes, err := os.ReadFile(required("DUCKDB_AUTH_TOKEN_FILE"))
	if err != nil {
		return config{}, fmt.Errorf("read DuckDB auth token: %w", err)
	}
	timeout, err := time.ParseDuration(required("DUCKDB_JOB_TIMEOUT"))
	if err != nil {
		return config{}, fmt.Errorf("parse job timeout: %w", err)
	}
	var parameters []any
	decoder := json.NewDecoder(strings.NewReader(required("DUCKDB_JOB_PARAMETERS")))
	decoder.UseNumber()
	if err := decoder.Decode(&parameters); err != nil {
		return config{}, fmt.Errorf("parse job parameters: %w", err)
	}
	sql := os.Getenv("DUCKDB_JOB_SQL")
	statement := false
	remoteFilesystem := false
	var progress *queryProgress
	var incremental *queryIncremental
	var httpSource *queryHTTP
	var export *queryExport
	connectorType := ""
	if encoded := os.Getenv("DUCKDB_JOB_CONNECTOR"); encoded != "" {
		var connector jobConnector
		if err := json.Unmarshal([]byte(encoded), &connector); err != nil {
			return config{}, fmt.Errorf("parse job connector: %w", err)
		}
		plan, err := buildConnectorQuery(connector, connectorSecret)
		if err != nil {
			return config{}, err
		}
		sql = plan.sql
		parameters = plan.parameters
		progress = plan.progress
		incremental = plan.incremental
		httpSource = plan.httpSource
		export = plan.export
		connectorType = connector.Type
		statement = true
		remoteFilesystem = plan.remoteFilesystem
	} else if strings.TrimSpace(sql) == "" {
		return config{}, fmt.Errorf("DUCKDB_JOB_SQL is required when no connector is configured")
	} else {
		// Raw job SQL is an executable statement. Preparing it as a query fails
		// for DDL and DML, which are valid DuckDBJob operations.
		statement = true
	}
	key, queryID := jobkey.Operation(required("DUCKDB_JOB_IDEMPOTENCY_KEY"), os.Getenv("DUCKDB_JOB_RUN"))
	if export != nil {
		export.OperationKey = key
	}
	return config{
		endpointURL:      strings.TrimRight(required("DUCKDB_ENDPOINT_URL"), "/"),
		token:            strings.TrimSpace(string(tokenBytes)),
		queryID:          queryID,
		idempotencyKey:   key,
		sql:              sql,
		parameters:       parameters,
		timeout:          timeout,
		statement:        statement,
		remoteFilesystem: remoteFilesystem,
		progress:         progress,
		incremental:      incremental,
		httpSource:       httpSource,
		export:           export,
		connector:        connectorType,
	}, nil
}

func run(config config) (queryResult, error) {
	interrupt, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(interrupt, config.timeout)
	defer cancel()
	client := &http.Client{Timeout: config.timeout + time.Minute}

	for {
		status, responseCode, err := getStatus(ctx, client, config)
		if err != nil {
			return queryResult{}, err
		}
		switch responseCode {
		case http.StatusNotFound:
		case http.StatusOK:
			switch status.State {
			case "succeeded":
				return resultFromStatus(status)
			case "running", "canceling":
				return resultFromStatus(status)
			}
		default:
			return queryResult{}, fmt.Errorf("query status returned %d", responseCode)
		}
		break
	}

	body, err := json.Marshal(queryRequest{
		ID:               config.queryID,
		SQL:              config.sql,
		Parameters:       config.parameters,
		IdempotencyKey:   config.idempotencyKey,
		Statement:        config.statement,
		RemoteFilesystem: config.remoteFilesystem,
		Progress:         config.progress,
		Incremental:      config.incremental,
		HTTP:             config.httpSource,
		Export:           config.export,
		Connector:        config.connector,
	})
	if err != nil {
		return queryResult{}, err
	}
	transportAttempts := 0
	for {
		request, err := http.NewRequestWithContext(
			ctx, http.MethodPost, config.endpointURL+"/api/v1/query", bytes.NewReader(body),
		)
		if err != nil {
			return queryResult{}, err
		}
		request.Header.Set("Authorization", "Bearer "+config.token)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-DuckDB-Workload", "job")
		response, err := client.Do(request)
		if err != nil {
			if ctx.Err() == nil && transportAttempts < 3 {
				transportAttempts++
				if retryErr := waitRetryWithError(ctx, transportAttempts-1); retryErr == nil {
					continue
				}
			}
			return queryResult{}, fmt.Errorf("submit DuckDB job: %w", err)
		}
		var result queryResult
		data, readErr := io.ReadAll(io.LimitReader(response.Body, maxQueryResponse))
		_ = response.Body.Close()
		if readErr != nil {
			return queryResult{}, readErr
		}
		if response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
			if err := json.Unmarshal(data, &result); err != nil {
				return queryResult{}, fmt.Errorf("decode DuckDB job response: %w", err)
			}
			return result, nil
		}
		if response.StatusCode == http.StatusTooManyRequests {
			timer := time.NewTimer(retryAfter(response.Header.Get("Retry-After")))
			select {
			case <-ctx.Done():
				timer.Stop()
				return queryResult{}, fmt.Errorf("DuckDB job quota remained exhausted: %w", ctx.Err())
			case <-timer.C:
				transportAttempts = 0
				continue
			}
		}
		if response.StatusCode >= http.StatusInternalServerError && transportAttempts < 3 {
			transportAttempts++
			if err := waitRetryWithError(ctx, transportAttempts-1); err != nil {
				return queryResult{}, err
			}
			continue
		}
		if err := json.Unmarshal(data, &result); err != nil {
			return queryResult{}, fmt.Errorf("decode DuckDB job response: %w", err)
		}
		if response.StatusCode == http.StatusConflict {
			status, code, statusErr := getStatus(ctx, client, config)
			if statusErr == nil && code == http.StatusOK {
				return resultFromStatus(status)
			}
		}
		if result.Error != nil {
			return queryResult{}, fmt.Errorf("DuckDB job failed (%s): %s",
				result.Error.Code, result.Error.Message)
		}
		return queryResult{}, fmt.Errorf("DuckDB job returned %d: %s", response.StatusCode, data)
	}
}

func waitRetryWithError(ctx context.Context, attempt int) error {
	timer := time.NewTimer(time.Duration(1<<attempt) * 250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func retryAfter(value string) time.Duration {
	delay := time.Second
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		delay = time.Duration(seconds) * time.Second
	}
	if delay > time.Minute {
		delay = time.Minute
	}
	return delay
}

var connectorIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type connectorPlan struct {
	sql              string
	parameters       []any
	remoteFilesystem bool
	progress         *queryProgress
	incremental      *queryIncremental
	httpSource       *queryHTTP
	export           *queryExport
}

func connectorQuery(connector jobConnector, secretDirectory string) (string, []any, error) {
	plan, err := buildConnectorQuery(connector, secretDirectory)
	return plan.sql, plan.parameters, err
}

func buildConnectorQuery(connector jobConnector, secretDirectory string) (connectorPlan, error) {
	if !connectorIdentifier.MatchString(connector.Destination.Table) {
		return connectorPlan{}, fmt.Errorf("connector destination table is invalid")
	}
	schema := connector.Destination.Schema
	if schema == "" {
		schema = "main"
	}
	if !connectorIdentifier.MatchString(schema) {
		return connectorPlan{}, fmt.Errorf("connector destination schema is invalid")
	}
	qualifier := quoteIdentifier(schema) + "." + quoteIdentifier(connector.Destination.Table)

	var source string
	var parameters []any
	plan := connectorPlan{
		remoteFilesystem: connector.Type != "Postgres",
		progress: &queryProgress{
			Schema: schema,
			Table:  connector.Destination.Table,
			Delta:  connector.Destination.Mode == "Append",
		},
	}
	switch connector.Type {
	case "Postgres":
		if connector.Postgres == nil || connector.SecretRef == nil {
			return connectorPlan{}, fmt.Errorf("Postgres connector requires postgres settings and secretRef")
		}
		if !connectorIdentifier.MatchString(connector.Postgres.Schema) ||
			!connectorIdentifier.MatchString(connector.Postgres.Table) {
			return connectorPlan{}, fmt.Errorf("Postgres connector source identifier is invalid")
		}
		key := connector.Postgres.ConnectionKey
		if key == "" {
			key = "uri"
		}
		uri, err := readConnectorSecret(secretDirectory, key)
		if err != nil {
			return connectorPlan{}, fmt.Errorf("read Postgres connection URI: %w", err)
		}
		source = "SELECT * FROM postgres_scan($1, $2, $3)"
		parameters = []any{uri, connector.Postgres.Schema, connector.Postgres.Table}
		if incremental := connector.Postgres.Incremental; incremental != nil {
			if (connector.Destination.Mode != "Append" &&
				connector.Destination.Mode != "Merge") ||
				!connectorIdentifier.MatchString(incremental.WatermarkColumn) ||
				!connectorIdentifier.MatchString(incremental.TieBreakerColumn) ||
				strings.TrimSpace(incremental.CheckpointKey) == "" ||
				!validWatermarkType(incremental.WatermarkType) ||
				!validMergeColumns(incremental.MergeColumns, connector.Destination.Mode) {
				return connectorPlan{}, fmt.Errorf("Postgres incremental settings are invalid")
			}
			maxRows := boundedRows(incremental.MaxRows, 100000)
			column := quoteIdentifier(incremental.WatermarkColumn)
			tie := quoteIdentifier(incremental.TieBreakerColumn)
			source = "SELECT * FROM postgres_scan($1, $2, $3) WHERE " + column +
				" IS NOT NULL AND (" + column + ", " + tie + ") > (" +
				"CAST(COALESCE((SELECT watermark FROM __plugin_duckdb_import_watermark), $4) AS " +
				watermarkCast(incremental.WatermarkType) + "), CAST(COALESCE(" +
				"(SELECT tie_breaker FROM __plugin_duckdb_import_watermark), $5) AS " +
				watermarkCast(defaultTieType(incremental.TieBreakerType)) + ")) " +
				"ORDER BY " + column + ", " + tie + " LIMIT " + strconv.FormatInt(maxRows, 10)
			parameters = append(parameters, incremental.InitialValue, incremental.InitialTieBreakerValue)
			plan.incremental = &queryIncremental{
				CheckpointKey:    incremental.CheckpointKey,
				WatermarkColumn:  incremental.WatermarkColumn,
				Schema:           schema,
				Table:            connector.Destination.Table,
				TieBreakerColumn: incremental.TieBreakerColumn,
				MergeColumns:     append([]string(nil), incremental.MergeColumns...),
			}
		}
	case "Parquet":
		if connector.Parquet == nil {
			return connectorPlan{}, fmt.Errorf("Parquet connector settings are required")
		}
		uri, err := connectorURI(connector.Parquet.URI, connector.Parquet.URIKey, connector.SecretRef != nil, secretDirectory)
		if err != nil {
			return connectorPlan{}, fmt.Errorf("read Parquet URI: %w", err)
		}
		if err := validateRemoteURI(uri, false, connector.SecretRef != nil); err != nil {
			return connectorPlan{}, fmt.Errorf("Parquet URI is invalid: %w", err)
		}
		plan.httpSource = httpSourceForURI(uri, 0, connector.Parquet.AllowedHosts, connector.Parquet.MaxBytes)
		source = "SELECT * FROM read_parquet($1) LIMIT " +
			strconv.FormatInt(boundedRows(connector.Parquet.MaxRows, 100000), 10)
		parameters = []any{uri}
	case "CSV", "JSON":
		file := connector.CSV
		kind := connector.Type
		if kind == "JSON" {
			file = connector.JSON
		}
		if file == nil {
			return connectorPlan{}, fmt.Errorf("%s connector settings are required", kind)
		}
		uri, err := connectorURI(file.URI, file.URIKey, connector.SecretRef != nil, secretDirectory)
		if err != nil {
			return connectorPlan{}, fmt.Errorf("read %s URI: %w", kind, err)
		}
		if err := validateRemoteURI(uri, false, connector.SecretRef != nil); err != nil {
			return connectorPlan{}, fmt.Errorf("%s URI is invalid: %w", kind, err)
		}
		plan.httpSource = httpSourceForURI(uri, 0, file.AllowedHosts, file.MaxBytes)
		limit := strconv.FormatInt(boundedRows(file.MaxRows, 100000), 10)
		if kind == "CSV" {
			delimiter := file.Delimiter
			if delimiter == "" {
				delimiter = ","
			}
			header := true
			if file.Header != nil {
				header = *file.Header
			}
			if len([]rune(delimiter)) != 1 {
				return connectorPlan{}, fmt.Errorf("CSV delimiter must be one character")
			}
			source = "SELECT * FROM read_csv($1, delim=$2, header=$3) LIMIT " + limit
			parameters = []any{uri, delimiter, header}
		} else {
			format := file.JSONFormat
			if format == "" {
				format = "auto"
			}
			if !validJSONFormat(format) {
				return connectorPlan{}, fmt.Errorf("JSON format is invalid")
			}
			source = "SELECT * FROM read_json_auto($1, format=$2) LIMIT " + limit
			parameters = []any{uri, format}
		}
	case "Export":
		if connector.Export == nil {
			return connectorPlan{}, fmt.Errorf("Export connector settings are required")
		}
		uri, err := connectorURI(connector.Export.URI, connector.Export.URIKey, connector.SecretRef != nil, secretDirectory)
		if err != nil {
			return connectorPlan{}, fmt.Errorf("read export URI: %w", err)
		}
		if err := validateRemoteURI(uri, true, connector.SecretRef != nil); err != nil {
			return connectorPlan{}, fmt.Errorf("export URI is invalid: %w", err)
		}
		format := connector.Export.Format
		if format != "Parquet" && format != "CSV" {
			return connectorPlan{}, fmt.Errorf("export format is invalid")
		}
		plan.progress.Delta = false
		plan.sql = "COPY (SELECT * FROM " + qualifier + " LIMIT " +
			strconv.FormatInt(boundedRows(connector.Export.MaxRows, 100000), 10) +
			") TO $1 (FORMAT " + strings.ToUpper(format) + ")"
		plan.parameters = []any{uri}
		plan.export = &queryExport{
			Format:   format,
			RowLimit: boundedRows(connector.Export.MaxRows, 100000),
		}
		return plan, nil
	default:
		return connectorPlan{}, fmt.Errorf("unsupported connector type %q", connector.Type)
	}

	switch connector.Destination.Mode {
	case "", "Create":
		plan.sql = "CREATE TABLE " + qualifier + " AS " + source
	case "Append":
		plan.sql = "INSERT INTO " + qualifier + " " + source
	case "Merge":
		if plan.incremental == nil {
			return connectorPlan{}, fmt.Errorf("Merge requires incremental Postgres settings")
		}
		plan.sql = source
	default:
		return connectorPlan{}, fmt.Errorf("unsupported connector destination mode %q",
			connector.Destination.Mode)
	}
	if plan.incremental != nil {
		plan.sql = source
		plan.parameters = parameters
		return plan, nil
	}
	plan.parameters = parameters
	return plan, nil
}

func connectorURI(publicURI, key string, secretBacked bool, directory string) (string, error) {
	if secretBacked {
		if publicURI != "" {
			return "", fmt.Errorf("URI and secretRef are mutually exclusive")
		}

		if key == "" {
			key = "uri"
		}
		return readConnectorSecret(directory, key)
	}
	if strings.TrimSpace(publicURI) == "" {
		return "", fmt.Errorf("URI is required")
	}
	return publicURI, nil
}

func httpSourceForURI(uri string, parameter int, hosts []string, maxBytes int64) *queryHTTP {
	parsed, err := url.Parse(uri)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil
	}
	return &queryHTTP{Parameter: parameter, AllowedHosts: append([]string(nil), hosts...), MaxBytes: maxBytes}
}

func validateRemoteURI(value string, destination bool, secretBacked ...bool) error {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("URI must include an approved scheme and authority")
	}
	if parsed.User != nil || parsed.Fragment != "" {
		return fmt.Errorf("URI credentials and fragments are not allowed")
	}
	if parsed.RawQuery != "" &&
		(len(secretBacked) == 0 || !secretBacked[0]) {
		return fmt.Errorf("URI query parameters require secretRef")
	}
	scheme := strings.ToLower(parsed.Scheme)
	allowed := allowedRemoteScheme(scheme)
	if destination && !allowedObjectScheme(scheme) {
		allowed = false
	}
	if !allowed {
		return fmt.Errorf("URI scheme is not allowed")
	}
	decodedPath, err := url.PathUnescape(parsed.EscapedPath())
	if err != nil || strings.Contains(decodedPath, "\\") {
		return fmt.Errorf("URI path is invalid")
	}
	for _, part := range strings.Split(decodedPath, "/") {
		if part == ".." || part == "." {
			return fmt.Errorf("URI path must not contain traversal segments")
		}
	}
	if destination {
		if decodedPath == "" || strings.HasSuffix(decodedPath, "/") ||
			strings.ContainsAny(decodedPath, "*?[") {
			return fmt.Errorf("export URI must identify one exact object path")
		}
	}
	return nil
}

func boundedRows(value int32, fallback int64) int64 {
	if value <= 0 {
		return fallback
	}
	return int64(value)
}

func validWatermarkType(value string) bool {
	return value == "BigInt" || value == "Timestamp" || value == "String"
}

func validMergeColumns(columns []string, mode string) bool {
	if mode != "Merge" {
		return len(columns) == 0
	}
	if len(columns) == 0 || len(columns) > 16 {
		return false
	}
	seen := make(map[string]bool, len(columns))
	for _, column := range columns {
		if !connectorIdentifier.MatchString(column) || seen[column] {
			return false
		}
		seen[column] = true
	}
	return true
}

func watermarkCast(value string) string {
	switch value {
	case "BigInt":
		return "BIGINT"
	case "Timestamp":
		return "TIMESTAMPTZ"
	default:
		return "VARCHAR"
	}
}

func defaultTieType(value string) string {
	if value == "" {
		return "String"
	}
	return value
}

func validJSONFormat(value string) bool {
	switch value {
	case "auto", "newline_delimited", "array":
		return true
	default:
		return false
	}
}

func allowedObjectScheme(scheme string) bool {
	switch strings.ToLower(scheme) {
	case "s3":
		return true
	default:
		return false
	}
}

func allowedRemoteScheme(scheme string) bool {
	switch strings.ToLower(scheme) {
	case "http", "https", "s3", "r2", "gs", "gcs", "azure", "az", "abfs", "abfss":
		return true
	default:
		return false
	}
}

func readConnectorSecret(directory, key string) (string, error) {
	if filepath.Base(key) != key || key == "." {
		return "", fmt.Errorf("invalid Secret key %q", key)
	}
	path := filepath.Join(directory, key)
	if filepath.Dir(path) != filepath.Clean(directory) {
		return "", fmt.Errorf("invalid Secret key %q", key)
	}
	value, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(string(value))
	if trimmed == "" {
		return "", fmt.Errorf("Secret key %q is empty", key)
	}
	return trimmed, nil
}

func quoteIdentifier(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

func getStatus(
	ctx context.Context,
	client *http.Client,
	config config,
) (queryStatus, int, error) {
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		config.endpointURL+"/api/v1/queries/"+config.queryID,
		nil,
	)
	if err != nil {
		return queryStatus{}, 0, err
	}
	request.Header.Set("Authorization", "Bearer "+config.token)
	response, err := client.Do(request)
	if err != nil {
		return queryStatus{}, 0, fmt.Errorf("read DuckDB job status: %w", err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxQueryResponse))
	if err != nil {
		return queryStatus{}, 0, err
	}
	if response.StatusCode == http.StatusNotFound {
		return queryStatus{}, response.StatusCode, nil
	}
	var status queryStatus
	if err := json.Unmarshal(data, &status); err != nil {
		return queryStatus{}, response.StatusCode, err
	}
	return status, response.StatusCode, nil
}

func resultFromStatus(status queryStatus) (queryResult, error) {
	switch status.State {
	case "succeeded":
		if status.Result == nil {
			return queryResult{QueryID: status.ID}, nil
		}
		return *status.Result, nil
	case "running", "canceling":
		return queryResult{}, fmt.Errorf("DuckDB job %q is already %s", status.ID, status.State)
	default:
		if status.Error != nil {
			return queryResult{}, fmt.Errorf("DuckDB job %q %s: %s",
				status.ID, status.State, status.Error.Message)
		}
		return queryResult{}, fmt.Errorf("DuckDB job %q ended as %s", status.ID, status.State)
	}
}

func required(name string) string {
	value := os.Getenv(name)
	if value == "" {
		log.Fatalf("%s is required", name)
	}
	return value
}
