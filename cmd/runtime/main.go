package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/duckruntime"
)

type infoResponse struct {
	Name          string `json:"name"`
	Phase         int    `json:"phase"`
	Endpoint      string `json:"endpoint"`
	DuckDBVersion string `json:"duckdbVersion"`
	AccessMode    string `json:"accessMode"`
}

func main() {
	var listenAddress string
	var duckdbPath string
	flag.StringVar(&listenAddress, "listen-address", ":8080", "HTTP listen address.")
	flag.StringVar(&duckdbPath, "duckdb-path", "/duckdb", "DuckDB executable path.")
	flag.Parse()

	output, err := exec.Command(duckdbPath, "--version").CombinedOutput()
	if err != nil {
		log.Fatalf("run DuckDB version check: %v: %s", err, output)
	}
	actualVersion := strings.TrimSpace(string(output))
	expectedVersion := os.Getenv("DUCKDB_VERSION")
	if expectedVersion == "" {
		log.Fatal("DUCKDB_VERSION is required")
	}
	if !matchesDuckDBVersion(actualVersion, expectedVersion) {
		log.Fatalf("runtime DuckDB version %q does not match configured version %q", actualVersion, expectedVersion)
	}
	access := os.Getenv("DUCKDB_ACCESS_MODE")
	if access != string(duckdbv1alpha1.AccessModeReadOnly) &&
		access != string(duckdbv1alpha1.AccessModeReadWrite) {
		access = string(duckdbv1alpha1.AccessModeReadOnly)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthz)
	mux.HandleFunc("GET /readyz", healthz)
	mux.HandleFunc("GET /api/v1/info", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, infoResponse{
			Name:          "plugin-duckdb-runtime",
			Phase:         1,
			Endpoint:      os.Getenv("DUCKDB_ENDPOINT_NAME"),
			DuckDBVersion: expectedVersion,
			AccessMode:    access,
		})
	})

	server := &http.Server{
		Addr:              listenAddress,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf(
		"starting DuckDB runtime endpoint=%s version=%s source=%s",
		os.Getenv("DUCKDB_ENDPOINT_NAME"),
		expectedVersion,
		duckruntime.SourceImage,
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.ListenAndServe()
	}()
	select {
	case err := <-serveErr:
		if err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	case <-ctx.Done():
		shutdownContext, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownContext); err != nil {
			log.Printf("graceful shutdown: %v", err)
		}
	}
}

func healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]string{"status": "ok"})
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("encode response: %v", err)
	}
}

func matchesDuckDBVersion(output, expected string) bool {
	fields := strings.Fields(output)
	return len(fields) > 0 &&
		strings.TrimPrefix(fields[0], "v") == strings.TrimPrefix(expected, "v")
}
