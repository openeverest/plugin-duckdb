package s3publish

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadTrustsTargetStorageCA(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	directory := t.TempDir()
	files := map[string]string{
		"storageAccessKeyId":  "key",
		"storageSecretAccess": "secret",
		"storageEndpoint":     server.Listener.Addr().String(),
		"storageUseSSL":       "true",
		"storagePathStyle":    "true",
		"storageBucket":       "exports",
		"storageCABundle":     string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})),
	}
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	config, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	if config.Client == nil {
		t.Fatal("custom CA did not configure an HTTP client")
	}
	response, err := config.Client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("TLS probe status = %d", response.StatusCode)
	}
}

func TestPublishUsesStableConditionalCopyAndCleansStaging(t *testing.T) {
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		switch r.Method {
		case http.MethodHead:
			http.NotFound(w, r)
		case http.MethodPut:
			if r.Header.Get("If-None-Match") != "*" {
				t.Error("publish was not conditional")
			}
			if r.Header.Get("X-Amz-Meta-Plugin-Duckdb-Operation") != "operation-1" {
				t.Error("stable operation metadata is missing")
			}
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			if !strings.Contains(r.URL.Path, ".staging-") {
				t.Errorf("cleanup path = %q", r.URL.Path)
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	publisher := Config{
		Endpoint: server.URL, AccessKeyID: "key", SecretAccessKey: "secret",
		Region: "us-east-1", PathStyle: true, Bucket: "exports",
	}
	err := publisher.Publish(
		t.Context(),
		"s3://exports/final.parquet",
		"s3://exports/final.parquet.staging-1234",
		"operation-1",
	)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(methods, ","); got != "HEAD,PUT,DELETE" {
		t.Fatalf("methods = %s", got)
	}
}

func TestPublishAcceptsOnlyMatchingCompletedRetry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("X-Amz-Meta-Plugin-Duckdb-Operation", "operation-1")
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		t.Errorf("retry unexpectedly called %s", r.Method)
	}))
	defer server.Close()
	publisher := Config{
		Endpoint: server.URL, AccessKeyID: "key", SecretAccessKey: "secret",
		Region: "us-east-1", PathStyle: true, Bucket: "exports",
	}
	if err := publisher.Publish(
		context.Background(),
		"s3://exports/final.parquet",
		"s3://exports/final.parquet.staging-1234",
		"operation-1",
	); err != nil {
		t.Fatal(err)
	}
}

func TestPublishRejectsExistingDifferentArtifact(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("X-Amz-Meta-Plugin-Duckdb-Operation", "operation-2")
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	publisher := Config{
		Endpoint: server.URL, AccessKeyID: "key", SecretAccessKey: "secret",
		Region: "us-east-1", PathStyle: true, Bucket: "exports",
	}
	if err := publisher.Publish(
		t.Context(), "s3://exports/final.parquet",
		"s3://exports/final.parquet.staging-1234", "operation-1",
	); err == nil {
		t.Fatal("existing different artifact was accepted")
	}
}

func TestPublishCleansStagingAfterFailure(t *testing.T) {
	deleted := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			http.NotFound(w, r)
		case http.MethodPut:
			http.Error(w, "copy failed", http.StatusInternalServerError)
		case http.MethodDelete:
			deleted = true
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	publisher := Config{
		Endpoint: server.URL, AccessKeyID: "key", SecretAccessKey: "secret",
		Region: "us-east-1", PathStyle: true, Bucket: "exports",
	}
	if err := publisher.Publish(
		t.Context(), "s3://exports/final.parquet",
		"s3://exports/final.parquet.staging-1234", "operation-1",
	); err == nil {
		t.Fatal("failed publication succeeded")
	}
	if !deleted {
		t.Fatal("failed publication left staging object")
	}
}
