package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/openeverest/plugin-duckdb/internal/activation"
	warehousepostgres "github.com/openeverest/plugin-duckdb/internal/postgres"
)

func main() {
	var listenAddress string
	var postgresListenAddress string
	var postgresUsername string
	var postgresTLSCertFile string
	var postgresTLSKeyFile string
	var targetURL string
	var startupTimeout time.Duration
	var pollInterval time.Duration
	flag.StringVar(&listenAddress, "listen-address", ":8080", "HTTP gateway listen address.")
	flag.StringVar(&postgresListenAddress, "postgres-listen-address", "", "Optional PostgreSQL listen address.")
	flag.StringVar(&postgresUsername, "postgres-username", "openeverest", "PostgreSQL warehouse username.")
	flag.StringVar(&postgresTLSCertFile, "postgres-tls-cert-file", "", "Optional PostgreSQL TLS certificate.")
	flag.StringVar(&postgresTLSKeyFile, "postgres-tls-key-file", "", "Optional PostgreSQL TLS private key.")
	flag.StringVar(&targetURL, "target-url", "", "DuckDB worker Service URL.")
	flag.DurationVar(&startupTimeout, "startup-timeout", 2*time.Minute, "Maximum cold-start wait.")
	flag.DurationVar(&pollInterval, "poll-interval", 250*time.Millisecond, "Worker readiness polling interval.")
	flag.Parse()

	tokenBytes, err := os.ReadFile(requiredEnv("DUCKDB_AUTH_TOKEN_FILE"))
	if err != nil {
		log.Fatalf("read activation authentication token: %v", err)
	}
	token := strings.TrimSpace(string(tokenBytes))
	if token == "" {
		log.Fatal("activation authentication token is empty")
	}
	gateway, err := activation.NewGateway(activation.Config{
		TargetURL:      targetURL,
		Token:          token,
		StartupTimeout: startupTimeout,
		PollInterval:   pollInterval,
	})
	if err != nil {
		log.Fatalf("configure activation gateway: %v", err)
	}
	handler := gateway.Handler()

	var postgresServer *warehousepostgres.Server
	if postgresListenAddress != "" {
		postgresTLSConfig, err := loadTLSConfig(postgresTLSCertFile, postgresTLSKeyFile)
		if err != nil {
			log.Fatal(err)
		}
		postgresServer, err = warehousepostgres.NewServer(warehousepostgres.ServerConfig{
			Handler:   handler,
			Token:     token,
			Username:  postgresUsername,
			TLSConfig: postgresTLSConfig,
		})
		if err != nil {
			log.Fatalf("configure PostgreSQL activation listener: %v", err)
		}
	}

	server := &http.Server{
		Addr:              listenAddress,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serveErr := make(chan error, 2)
	go func() {
		serveErr <- server.ListenAndServe()
	}()
	if postgresServer != nil {
		go func() {
			serveErr <- postgresServer.ListenAndServe(postgresListenAddress)
		}()
	}
	log.Printf("activation gateway started http=%s postgres=%s target=%s",
		listenAddress, postgresListenAddress, targetURL)

	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	case <-ctx.Done():
		shutdownContext, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if postgresServer != nil {
			if err := postgresServer.Shutdown(shutdownContext); err != nil &&
				!errors.Is(err, context.Canceled) &&
				!errors.Is(err, context.DeadlineExceeded) {
				log.Printf("PostgreSQL shutdown: %v", err)
			}
		}
		if err := server.Shutdown(shutdownContext); err != nil {
			log.Printf("HTTP shutdown: %v", err)
		}
	}
}

func loadTLSConfig(certFile, keyFile string) (*tls.Config, error) {
	if (certFile == "") != (keyFile == "") {
		return nil, errors.New("PostgreSQL TLS certificate and key must be set together")
	}
	if certFile == "" {
		return nil, nil
	}
	certificate, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{certificate},
	}, nil
}

func requiredEnv(name string) string {
	value := os.Getenv(name)
	if value == "" {
		log.Fatalf("%s is required", name)
	}
	return value
}
