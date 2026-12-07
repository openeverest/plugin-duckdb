package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

const maxQueryResponse = 9 * 1024 * 1024

type queryRequest struct {
	ID             string `json:"id"`
	SQL            string `json:"sql"`
	Parameters     []any  `json:"parameters,omitempty"`
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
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
	endpointURL    string
	token          string
	queryID        string
	idempotencyKey string
	sql            string
	parameters     []any
	timeout        time.Duration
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
	run := os.Getenv("DUCKDB_JOB_RUN")
	key := required("DUCKDB_JOB_IDEMPOTENCY_KEY")
	queryID := key
	if run != "" {
		queryID += "-" + run
		key += "-" + run
	}
	return config{
		endpointURL:    strings.TrimRight(required("DUCKDB_ENDPOINT_URL"), "/"),
		token:          strings.TrimSpace(string(tokenBytes)),
		queryID:        queryID,
		idempotencyKey: key,
		sql:            required("DUCKDB_JOB_SQL"),
		parameters:     parameters,
		timeout:        timeout,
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
		ID:             config.queryID,
		SQL:            config.sql,
		Parameters:     config.parameters,
		IdempotencyKey: config.idempotencyKey,
	})
	if err != nil {
		return queryResult{}, err
	}
	request, err := http.NewRequestWithContext(
		ctx, http.MethodPost, config.endpointURL+"/api/v1/query", bytes.NewReader(body),
	)
	if err != nil {
		return queryResult{}, err
	}
	request.Header.Set("Authorization", "Bearer "+config.token)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return queryResult{}, fmt.Errorf("submit DuckDB job: %w", err)
	}
	defer response.Body.Close()
	var result queryResult
	data, err := io.ReadAll(io.LimitReader(response.Body, maxQueryResponse))
	if err != nil {
		return queryResult{}, err
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return queryResult{}, fmt.Errorf("decode DuckDB job response: %w", err)
	}
	if response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
		return result, nil
	}
	if result.Error != nil {
		return queryResult{}, fmt.Errorf("DuckDB job failed (%s): %s",
			result.Error.Code, result.Error.Message)
	}
	return queryResult{}, fmt.Errorf("DuckDB job returned %d: %s", response.StatusCode, data)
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
