package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMatchesDuckDBVersion(t *testing.T) {
	for _, test := range []struct {
		name     string
		output   string
		expected string
		match    bool
	}{
		{name: "release output", output: "v1.5.6 17abcdef", expected: "1.5.6", match: true},
		{name: "unprefixed", output: "1.5.6", expected: "v1.5.6", match: true},
		{name: "substring", output: "v11.5.6", expected: "1.5.6", match: false},
		{name: "empty", output: "", expected: "1.5.6", match: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if actual := matchesDuckDBVersion(test.output, test.expected); actual != test.match {
				t.Fatalf("matchesDuckDBVersion(%q, %q) = %v", test.output, test.expected, actual)
			}
		})
	}
}

func TestRuntimeMuxRoutesAllQueryLifecycleEndpoints(t *testing.T) {
	queryHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Method", r.Method)
		w.Header().Set("X-Path", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	})
	mux := newRuntimeMux(queryHandler, "1.5.6", "ReadOnly")

	for _, test := range []struct {
		method string
		path   string
	}{
		{method: http.MethodPost, path: "/api/v1/query"},
		{method: http.MethodGet, path: "/api/v1/queries/query-1"},
		{method: http.MethodDelete, path: "/api/v1/queries/query-1"},
	} {
		request := httptest.NewRequest(test.method, test.path, nil)
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent ||
			response.Header().Get("X-Method") != test.method {
			t.Fatalf("%s %s status = %d", test.method, test.path, response.Code)
		}
	}
}
