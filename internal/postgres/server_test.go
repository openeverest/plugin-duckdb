package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"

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

func TestPortalHonorsExecuteMaxRows(t *testing.T) {
	portal := preparedPortal{
		result: &query.Result{
			Columns: []string{"value"},
			Rows: []map[string]any{
				{"value": int64(1)},
				{"value": int64(2)},
			},
		},
	}
	first := &bytes.Buffer{}
	backend := pgproto3.NewBackend(bytes.NewReader(nil), first)
	sendRowBatch(backend, &portal, 1)
	if err := backend.Flush(); err != nil {
		t.Fatal(err)
	}
	frontend := pgproto3.NewFrontend(bytes.NewReader(first.Bytes()), bytes.NewBuffer(nil))
	messages := make([]pgproto3.BackendMessage, 0, 3)
	for i := 0; i < 3; i++ {
		message, err := frontend.Receive()
		if err != nil {
			t.Fatal(err)
		}
		messages = append(messages, message)
	}
	if _, ok := messages[0].(*pgproto3.RowDescription); !ok {
		t.Fatalf("first message = %T, want RowDescription", messages[0])
	}
	if _, ok := messages[1].(*pgproto3.DataRow); !ok {
		t.Fatalf("second message = %T, want DataRow", messages[1])
	}
	if _, ok := messages[2].(*pgproto3.PortalSuspended); !ok {
		t.Fatalf("third message = %T, want PortalSuspended", messages[2])
	}
	if portal.rowOffset != 1 || portal.result == nil {
		t.Fatalf("portal state after suspension = %+v", portal)
	}

	second := &bytes.Buffer{}
	backend = pgproto3.NewBackend(bytes.NewReader(nil), second)
	sendRowBatch(backend, &portal, 0)
	if err := backend.Flush(); err != nil {
		t.Fatal(err)
	}
	frontend = pgproto3.NewFrontend(bytes.NewReader(second.Bytes()), bytes.NewBuffer(nil))
	row, err := frontend.Receive()
	if err != nil {
		t.Fatal(err)
	}
	complete, err := frontend.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := row.(*pgproto3.DataRow); !ok {
		t.Fatalf("completion row = %T, want DataRow", row)
	}
	command, ok := complete.(*pgproto3.CommandComplete)
	if !ok || string(command.CommandTag) != "SELECT 2" {
		t.Fatalf("completion = %#v, want SELECT 2", complete)
	}
	if portal.result != nil || portal.rowOffset != 0 {
		t.Fatalf("portal was not completed: %+v", portal)
	}
}

func TestServerRequiresTLSWhenConfigured(t *testing.T) {
	t.Parallel()

	tlsConfig := testTLSConfig(t)
	server, address := newTestServerWithTLS(t, tlsConfig)
	config, err := pgx.ParseConfig(fmt.Sprintf(
		"postgres://%s:%s@%s/ducklake?sslmode=require",
		defaultUsername,
		url.QueryEscape(testToken),
		address,
	))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	var got int64
	if err := conn.QueryRow(ctx, "select 42 as value").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != 42 {
		t.Fatalf("value = %d, want 42", got)
	}
	_ = conn.Close(context.Background())

	plainConfig, err := pgx.ParseConfig(fmt.Sprintf(
		"postgres://%s:%s@%s/ducklake?sslmode=disable",
		defaultUsername,
		url.QueryEscape(testToken),
		address,
	))
	if err != nil {
		t.Fatal(err)
	}
	plainCtx, plainCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer plainCancel()
	plain, err := pgx.ConnectConfig(plainCtx, plainConfig)
	if err == nil {
		_ = plain.Close(context.Background())
		t.Fatal("expected plaintext connection to fail")
	}
	shutdownServer(t, server)
}

func TestServerAcceptsCancellationBeforeTLSNegotiation(t *testing.T) {
	t.Parallel()

	server, address := newTestServerWithTLS(t, testTLSConfig(t))
	cancelled := make(chan struct{}, 1)
	const processID = 42
	const secret = 8675309
	active := &session{
		server: server,
		secret: secret,
		cancel: func() { cancelled <- struct{}{} },
	}
	server.mu.Lock()
	server.active[processID] = active
	server.mu.Unlock()
	t.Cleanup(func() {
		server.mu.Lock()
		delete(server.active, processID)
		server.mu.Unlock()
	})

	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	request, err := (&pgproto3.CancelRequest{
		ProcessID: processID,
		SecretKey: secret,
	}).Encode(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(request); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("TLS-enabled server did not forward the cancellation request")
	}
}

func newTestServer(t *testing.T) (*Server, string) {
	return newTestServerWithTLS(t, nil)
}

func newTestServerWithTLS(t *testing.T, tlsConfig *tls.Config) (*Server, string) {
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
		Handler:   handler,
		Token:     testToken,
		TLSConfig: tlsConfig,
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

func testTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{
			Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(privateKey),
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}}
}

func shutdownServer(t *testing.T, server *Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		t.Errorf("shutdown: %v", err)
	}
}
