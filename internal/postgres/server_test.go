package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/openeverest/plugin-duckdb/internal/query"
)

const testToken = "test-query-token"

func TestServerSupportsSimpleAndExtendedQueries(t *testing.T) {
	t.Parallel()

	server, address := newTestServer(t)
	connect := func(t *testing.T, simple bool) *pgx.Conn {
		t.Helper()
		config, err := pgx.ParseConfig(fmt.Sprintf(
			"postgres://%s:%s@%s/ducklake?sslmode=disable",
			defaultUsername,
			url.QueryEscape(testToken),
			address,
		))
		if err != nil {
			t.Fatal(err)
		}
		if simple {
			config.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		conn, err := pgx.ConnectConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = conn.Close(context.Background())
		})
		return conn
	}

	t.Run("simple", func(t *testing.T) {
		conn := connect(t, true)
		var got int64
		if err := conn.QueryRow(t.Context(), "select 42 as value").Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != 42 {
			t.Fatalf("value = %d, want 42", got)
		}
	})
	t.Run("extended prepared", func(t *testing.T) {
		conn := connect(t, false)
		var got int64
		if err := conn.QueryRow(t.Context(),
			"select $1::bigint as value", int64(9007199254740993)).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != 9007199254740993 {
			t.Fatalf("value = %d, want 9007199254740993", got)
		}
	})

	shutdownServer(t, server)
}

func TestServerRejectsInvalidCredential(t *testing.T) {
	t.Parallel()

	_, address := newTestServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := pgx.Connect(ctx, fmt.Sprintf(
		"postgres://%s:wrong@%s/ducklake?sslmode=disable",
		defaultUsername,
		address,
	))
	if err == nil {
		t.Fatal("expected invalid credential to fail")
	}
}

func newTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+testToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		var request query.Request
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		result := query.Result{
			Columns:  []string{"value"},
			Rows:     []map[string]any{{"value": int64(42)}},
			RowCount: 1,
		}
		if len(request.Parameters) > 0 {
			parameter := fmt.Sprint(request.Parameters[0])
			if number, err := strconv.ParseInt(parameter, 10, 64); err == nil {
				result.Rows[0]["value"] = number
			} else {
				result.Rows[0]["value"] = parameter
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
	server, err := NewServer(ServerConfig{
		Handler: handler,
		Token:   testToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(listener)
	}()
	t.Cleanup(func() {
		shutdownServer(t, server)
		select {
		case <-serveDone:
		case <-time.After(2 * time.Second):
		}
	})
	return server, listener.Addr().String()
}

func shutdownServer(t *testing.T, server *Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		t.Errorf("shutdown: %v", err)
	}
}
