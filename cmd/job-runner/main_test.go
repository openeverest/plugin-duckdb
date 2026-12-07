package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

var _ = context.Background
