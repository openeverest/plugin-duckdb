package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/duckruntime"
	warehousepostgres "github.com/openeverest/plugin-duckdb/internal/postgres"
	"github.com/openeverest/plugin-duckdb/internal/query"
	"github.com/openeverest/plugin-duckdb/internal/s3publish"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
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
	var postgresListenAddress string
	var postgresUsername string
	var postgresTLSCertFile string
	var postgresTLSKeyFile string
	var duckdbPath string
	flag.StringVar(&listenAddress, "listen-address", ":8080", "HTTP listen address.")
	flag.StringVar(
		&postgresListenAddress,
		"postgres-listen-address",
		"",
		"Optional PostgreSQL wire protocol listen address.",
	)
	flag.StringVar(&postgresUsername, "postgres-username", "openeverest", "PostgreSQL wire username.")
	flag.StringVar(&postgresTLSCertFile, "postgres-tls-cert-file", "", "Optional PostgreSQL TLS certificate.")
	flag.StringVar(&postgresTLSKeyFile, "postgres-tls-key-file", "", "Optional PostgreSQL TLS private key.")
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
	access := requiredEnv("DUCKDB_ACCESS_MODE")
	if access != string(duckdbv1alpha1.AccessModeReadOnly) &&
		access != string(duckdbv1alpha1.AccessModeReadWrite) {
		log.Fatalf("DUCKDB_ACCESS_MODE %q is unsupported", access)
	}
	timeout, err := time.ParseDuration(requiredEnv("DUCKDB_QUERY_TIMEOUT"))
	if err != nil {
		log.Fatalf("parse DUCKDB_QUERY_TIMEOUT: %v", err)
	}
	maxRows, err := parsePositiveInt64("DUCKDB_MAX_RESULT_ROWS")
	if err != nil {
		log.Fatal(err)
	}
	maxResultBytes, err := parsePositiveInt64("DUCKDB_MAX_RESULT_BYTES")
	if err != nil {
		log.Fatal(err)
	}
	maxMemoryBytes, err := parsePositiveInt64("DUCKDB_MAX_MEMORY_BYTES")
	if err != nil {
		log.Fatal(err)
	}
	maxSpillBytes, err := parsePositiveInt64("DUCKDB_MAX_SPILL_BYTES")
	if err != nil {
		log.Fatal(err)
	}
	maxConcurrent, err := parsePositiveInt("DUCKDB_MAX_CONCURRENT")
	if err != nil {
		log.Fatal(err)
	}
	maxConcurrentJobs, err := parsePositiveInt("DUCKDB_MAX_CONCURRENT_JOBS")
	if err != nil {
		log.Fatal(err)
	}
	authToken, err := os.ReadFile(requiredEnv("DUCKDB_AUTH_TOKEN_FILE"))
	if err != nil {
		log.Fatalf("read query authentication token: %v", err)
	}
	token := strings.TrimSpace(string(authToken))
	if token == "" {
		log.Fatal("query authentication token is empty")
	}
	podName := requiredEnv("DUCKDB_POD_NAME")
	peerService := requiredEnv("DUCKDB_PEER_SERVICE")
	_, portText, err := net.SplitHostPort(listenAddress)
	if err != nil {
		log.Fatalf("parse query listen address %q: %v", listenAddress, err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port <= 0 {
		// Runtime listens on address forms used by this controller (":8080").
		log.Fatalf("derive query peer port from listen address %q: %v", listenAddress, err)
	}

	s3Config, s3Err := s3publish.Load(requiredEnv("DUCKDB_CONNECTION_PATH"))
	if s3Err != nil && !errors.Is(s3Err, os.ErrNotExist) {
		log.Fatalf("configure S3 export client: %v", s3Err)
	}
	runner, err := query.NewRunner(query.RunnerConfig{
		DuckDBPath:     duckdbPath,
		LauncherPath:   os.Getenv("DUCKDB_LAUNCHER_PATH"),
		ConnectionPath: os.Getenv("DUCKDB_CONNECTION_PATH"),
		StartupSQL:     os.Getenv("DUCKDB_STARTUP_SQL"),
		TargetType:     requiredEnv("DUCKDB_TARGET_TYPE"),
		ReadOnly:       access == string(duckdbv1alpha1.AccessModeReadOnly),
		MaxResultRows:  maxRows,
		MaxMemoryBytes: maxMemoryBytes,
		MaxSpillBytes:  maxSpillBytes,
		S3:             s3Config,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := runner.Close(); err != nil {
			log.Printf("close DuckDB session: %v", err)
		}
	}()
	queryMetrics := query.NewMetrics(prometheus.DefaultRegisterer)
	queryHandler, err := query.NewHandler(query.ServerConfig{
		Executor:          runner,
		Token:             token,
		Timeout:           timeout,
		MaxRows:           maxRows,
		MaxResultBytes:    maxResultBytes,
		MaxConcurrent:     maxConcurrent,
		MaxConcurrentJobs: maxConcurrentJobs,
		Metrics:           queryMetrics,
		Routing: &query.RoutingConfig{
			Owner:       podName,
			PeerService: peerService,
			Port:        port,
			Token:       token,
		},
	})
	if err != nil {
		log.Fatalf("configure query handler: %v", err)
	}

	mux := newRuntimeMux(queryHandler, expectedVersion, access)
	var postgresServer *warehousepostgres.Server
	if postgresListenAddress != "" {
		var postgresTLSConfig *tls.Config
		if (postgresTLSCertFile == "") != (postgresTLSKeyFile == "") {
			log.Fatal("--postgres-tls-cert-file and --postgres-tls-key-file must be set together")
		}
		if postgresTLSCertFile != "" {
			certificate, err := tls.LoadX509KeyPair(postgresTLSCertFile, postgresTLSKeyFile)
			if err != nil {
				log.Fatalf("load PostgreSQL TLS key pair: %v", err)
			}
			postgresTLSConfig = &tls.Config{
				MinVersion:   tls.VersionTLS12,
				Certificates: []tls.Certificate{certificate},
			}
		}
		postgresServer, err = warehousepostgres.NewServer(warehousepostgres.ServerConfig{
			Handler:   queryHandler,
			Token:     token,
			Username:  postgresUsername,
			TLSConfig: postgresTLSConfig,
		})
		if err != nil {
			log.Fatalf("configure PostgreSQL endpoint: %v", err)
		}
	}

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
	if postgresServer != nil {
		log.Printf("starting PostgreSQL wire endpoint=%s user=%s",
			postgresListenAddress, postgresUsername)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.ListenAndServe()
	}()
	if postgresServer != nil {
		go func() {
			serveErr <- postgresServer.ListenAndServe(postgresListenAddress)
		}()
	}
	select {
	case err := <-serveErr:
		if err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	case <-ctx.Done():
		if lifecycle, ok := queryHandler.(query.Lifecycle); ok {
			lifecycle.Drain()
		}
		time.Sleep(2 * time.Second)
		shutdownContext, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if postgresServer != nil {
			if err := postgresServer.Shutdown(shutdownContext); err != nil &&
				!errors.Is(err, context.Canceled) &&
				!errors.Is(err, context.DeadlineExceeded) {
				log.Printf("PostgreSQL graceful shutdown: %v", err)
			}
		}
		if err := server.Shutdown(shutdownContext); err != nil {
			log.Printf("graceful shutdown: %v", err)
		}
	}
}

func newRuntimeMux(queryHandler http.Handler, expectedVersion, access string) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthz)
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if lifecycle, ok := queryHandler.(query.Lifecycle); ok && !lifecycle.Ready() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "draining"})
			return
		}
		healthz(w, nil)
	})
	mux.Handle("GET /metrics", promhttp.Handler())
	mux.Handle("/api/v1/", queryHandler)
	mux.HandleFunc("GET /api/v1/info", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, infoResponse{
			Name:          "plugin-duckdb-runtime",
			Phase:         1,
			Endpoint:      os.Getenv("DUCKDB_ENDPOINT_NAME"),
			DuckDBVersion: expectedVersion,
			AccessMode:    access,
		})
	})
	return mux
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

func requiredEnv(name string) string {
	value := os.Getenv(name)
	if value == "" {
		log.Fatalf("%s is required", name)
	}
	return value
}

func parsePositiveInt(name string) (int, error) {
	value, err := strconv.Atoi(requiredEnv(name))
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return value, nil
}

func parsePositiveInt64(name string) (int64, error) {
	value, err := strconv.ParseInt(requiredEnv(name), 10, 64)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return value, nil
}
