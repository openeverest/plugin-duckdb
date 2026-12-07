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
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	maxQueryResponse = 9 * 1024 * 1024
	connectorSecret  = "/var/run/plugin-duckdb/source"
)

type queryRequest struct {
	ID               string `json:"id"`
	SQL              string `json:"sql"`
	Parameters       []any  `json:"parameters,omitempty"`
	IdempotencyKey   string `json:"idempotencyKey,omitempty"`
	Statement        bool   `json:"statement,omitempty"`
	RemoteFilesystem bool   `json:"remoteFilesystem,omitempty"`
}

type queryResult struct {
	QueryID   string           `json:"queryId"`
	Rows      []map[string]any `json:"rows"`
	RowCount  int              `json:"rowCount"`
	Truncated bool             `json:"truncated"`
	Error     *struct {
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
	result, err := run(config)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("DuckDB job completed query=%s rows=%d truncated=%v",
		result.QueryID, result.RowCount, result.Truncated)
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
	} `json:"postgres,omitempty"`
	Parquet *struct {
		URI    string `json:"uri,omitempty"`
		URIKey string `json:"uriKey,omitempty"`
	} `json:"parquet,omitempty"`
	Destination struct {
		Schema string `json:"schema,omitempty"`
		Table  string `json:"table"`
		Mode   string `json:"mode,omitempty"`
	} `json:"destination"`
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
	if encoded := os.Getenv("DUCKDB_JOB_CONNECTOR"); encoded != "" {
		var connector jobConnector
		if err := json.Unmarshal([]byte(encoded), &connector); err != nil {
			return config{}, fmt.Errorf("parse job connector: %w", err)
		}
		sql, parameters, err = connectorQuery(connector, connectorSecret)
		if err != nil {
			return config{}, err
		}
		statement = true
		remoteFilesystem = connector.Type == "Parquet" || connector.Type == "Postgres"
	} else if strings.TrimSpace(sql) == "" {
		return config{}, fmt.Errorf("DUCKDB_JOB_SQL is required when no connector is configured")
	}
	run := os.Getenv("DUCKDB_JOB_RUN")
	key := required("DUCKDB_JOB_IDEMPOTENCY_KEY")
	queryID := key
	if run != "" {
		queryID += "-" + run
		key += "-" + run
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
	}, nil
}

func run(config config) (queryResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), config.timeout)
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
			return resultFromStatus(status)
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
	})
	if err != nil {
		return queryResult{}, err
	}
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
			return queryResult{}, fmt.Errorf("submit DuckDB job: %w", err)
		}
		var result queryResult
		data, readErr := io.ReadAll(io.LimitReader(response.Body, maxQueryResponse))
		_ = response.Body.Close()
		if readErr != nil {
			return queryResult{}, readErr
		}
		if err := json.Unmarshal(data, &result); err != nil {
			return queryResult{}, fmt.Errorf("decode DuckDB job response: %w", err)
		}
		if response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
			return result, nil
		}
		if response.StatusCode == http.StatusTooManyRequests {
			timer := time.NewTimer(retryAfter(response.Header.Get("Retry-After")))
			select {
			case <-ctx.Done():
				timer.Stop()
				return queryResult{}, fmt.Errorf("DuckDB job quota remained exhausted: %w", ctx.Err())
			case <-timer.C:
				continue
			}
		}
		if result.Error != nil {
			return queryResult{}, fmt.Errorf("DuckDB job failed (%s): %s",
				result.Error.Code, result.Error.Message)
		}
		return queryResult{}, fmt.Errorf("DuckDB job returned %d: %s", response.StatusCode, data)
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

func connectorQuery(connector jobConnector, secretDirectory string) (string, []any, error) {
	if !connectorIdentifier.MatchString(connector.Destination.Table) {
		return "", nil, fmt.Errorf("connector destination table is invalid")
	}
	schema := connector.Destination.Schema
	if schema == "" {
		schema = "main"
	}
	if !connectorIdentifier.MatchString(schema) {
		return "", nil, fmt.Errorf("connector destination schema is invalid")
	}
	qualifier := quoteIdentifier(schema) + "." + quoteIdentifier(connector.Destination.Table)

	var source string
	var parameters []any
	switch connector.Type {
	case "Postgres":
		if connector.Postgres == nil || connector.SecretRef == nil {
			return "", nil, fmt.Errorf("Postgres connector requires postgres settings and secretRef")
		}
		if !connectorIdentifier.MatchString(connector.Postgres.Schema) ||
			!connectorIdentifier.MatchString(connector.Postgres.Table) {
			return "", nil, fmt.Errorf("Postgres connector source identifier is invalid")
		}
		key := connector.Postgres.ConnectionKey
		if key == "" {
			key = "uri"
		}
		uri, err := readConnectorSecret(secretDirectory, key)
		if err != nil {
			return "", nil, fmt.Errorf("read Postgres connection URI: %w", err)
		}
		source = "SELECT * FROM postgres_scan($1, $2, $3)"
		parameters = []any{uri, connector.Postgres.Schema, connector.Postgres.Table}
	case "Parquet":
		if connector.Parquet == nil {
			return "", nil, fmt.Errorf("Parquet connector settings are required")
		}
		uri := connector.Parquet.URI
		if connector.SecretRef != nil {
			key := connector.Parquet.URIKey
			if key == "" {
				key = "uri"
			}
			var err error
			uri, err = readConnectorSecret(secretDirectory, key)
			if err != nil {
				return "", nil, fmt.Errorf("read Parquet URI: %w", err)
			}
		}
		if strings.TrimSpace(uri) == "" {
			return "", nil, fmt.Errorf("Parquet connector URI is required")
		}
		parsed, err := url.Parse(uri)
		if err != nil || !allowedRemoteScheme(parsed.Scheme) {
			return "", nil, fmt.Errorf("Parquet connector URI must use an approved remote scheme")
		}
		source = "SELECT * FROM read_parquet($1)"
		parameters = []any{uri}
	default:
		return "", nil, fmt.Errorf("unsupported connector type %q", connector.Type)
	}

	switch connector.Destination.Mode {
	case "", "Create":
		return "CREATE TABLE " + qualifier + " AS " + source, parameters, nil
	case "Append":
		return "INSERT INTO " + qualifier + " " + source, parameters, nil
	default:
		return "", nil, fmt.Errorf("unsupported connector destination mode %q",
			connector.Destination.Mode)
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
