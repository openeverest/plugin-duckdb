package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const testClientKey = "oe_duckdb_0123456789012345678901234567890123456789"

func TestClientSessionAuthorizationAndRevocation(t *testing.T) {
	runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w,
			`{"queryId":"q-1","columns":["n"],"rows":[{"n":1}],"rowCount":1,"truncated":false}`)
	}))
	defer runtime.Close()
	handler, kube := externalClientBackend(t, runtime.URL)

	response := createClientSession(t, handler, testClientKey)
	if response.Code != http.StatusOK {
		t.Fatalf("session status = %d, body = %s", response.Code, response.Body.String())
	}
	var session clientSessionResponse
	if err := json.Unmarshal(response.Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(session.AccessToken, clientTokenPrefix) ||
		session.Scope.Namespace != "team" ||
		session.Scope.Endpoint != "analytics-duckdb" ||
		time.Until(session.ExpiresAt) <= 0 ||
		time.Until(session.ExpiresAt) > clientSessionTTL+time.Second {
		t.Fatalf("session = %#v", session)
	}
	if denied := performClientQuery(t, handler, "not-the-key", "/client/v1/sessions",
		`{"namespace":"team","endpoint":"analytics-duckdb"}`); denied.Code != http.StatusUnauthorized {
		t.Fatalf("invalid key status = %d, body = %s", denied.Code, denied.Body.String())
	}

	grant := &corev1.Secret{}
	if err := kube.Get(t.Context(), client.ObjectKey{
		Namespace: "team", Name: accessGrantName("analytics", "alice"),
	}, grant); err != nil {
		t.Fatal(err)
	}
	if err := kube.Delete(t.Context(), grant); err != nil {
		t.Fatal(err)
	}
	revoked := performClientQuery(t, handler, session.AccessToken,
		"/client/v1/endpoints/team/analytics-duckdb/queries",
		`{"id":"q-1","sql":"SELECT 1"}`)
	if revoked.Code != http.StatusForbidden ||
		!strings.Contains(revoked.Body.String(), "grant_revoked") {
		t.Fatalf("revoked status = %d, body = %s", revoked.Code, revoked.Body.String())
	}
}

func TestClientCredentialRotationRevokesExistingSession(t *testing.T) {
	runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"queryId":"q","columns":[],"rows":[],"rowCount":0,"truncated":false}`)
	}))
	defer runtime.Close()
	handler, kube := externalClientBackend(t, runtime.URL)
	token := decodeClientSession(t, handler)

	credential := &corev1.Secret{}
	key := client.ObjectKey{Namespace: "team", Name: "alice-credentials"}
	if err := kube.Get(t.Context(), key, credential); err != nil {
		t.Fatal(err)
	}
	credential.Data["password"] = []byte("oe_duckdb_abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMN123")
	if err := kube.Update(t.Context(), credential); err != nil {
		t.Fatal(err)
	}
	revoked := performClientQuery(t, handler, token,
		"/client/v1/endpoints/team/analytics-duckdb/queries",
		`{"id":"q","sql":"SELECT 1"}`)
	if revoked.Code != http.StatusForbidden {
		t.Fatalf("status = %d, body = %s", revoked.Code, revoked.Body.String())
	}
}

func TestClientRoleRemovalIsImmediate(t *testing.T) {
	runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"queryId":"q","columns":[],"rows":[],"rowCount":0,"truncated":false}`)
	}))
	defer runtime.Close()
	handler, kube := externalClientBackend(t, runtime.URL)
	token := decodeClientSession(t, handler)

	grant := &corev1.Secret{}
	key := client.ObjectKey{Namespace: "team", Name: accessGrantName("analytics", "alice")}
	if err := kube.Get(t.Context(), key, grant); err != nil {
		t.Fatal(err)
	}
	grant.Data[grantRolesKey] = []byte(`[]`)
	if err := kube.Update(t.Context(), grant); err != nil {
		t.Fatal(err)
	}
	response := performClientQuery(t, handler, token,
		"/client/v1/endpoints/team/analytics-duckdb/queries",
		`{"id":"q","sql":"SELECT 1"}`)
	if response.Code != http.StatusForbidden ||
		!strings.Contains(response.Body.String(), "insufficient_grant") {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestClientRejectsMalformedPayloads(t *testing.T) {
	handler, _ := externalClientBackend(t, "http://unused.invalid")
	for _, test := range []struct {
		name, token, body string
		path              string
	}{
		{
			name: "session unknown field", token: testClientKey,
			path: "/client/v1/sessions",
			body: `{"namespace":"team","endpoint":"analytics-duckdb","unexpected":true}`,
		},
		{
			name: "session trailing object", token: testClientKey,
			path: "/client/v1/sessions",
			body: `{"namespace":"team","endpoint":"analytics-duckdb"} {}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := performClientQuery(t, handler, test.token, test.path, test.body)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
			}
		})
	}

	token := decodeClientSession(t, handler)
	response := performClientQuery(t, handler, token,
		"/client/v1/endpoints/team/analytics-duckdb/queries",
		`{"sql":"SELECT 1","unknown":true}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("query status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestClientPagesBoundedTruncatedResult(t *testing.T) {
	runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			_, _ = io.WriteString(w, `{
				"queryId":"q-page",
				"columns":["n"],
				"rows":[{"n":1},{"n":2},{"n":3}],
				"rowCount":3,
				"truncated":true
			}`)
		case http.MethodGet:
			_, _ = io.WriteString(w, `{
				"id":"q-page","state":"succeeded",
				"submittedAt":"2026-01-01T00:00:00Z","startedAt":"2026-01-01T00:00:00Z",
				"result":{"queryId":"q-page","columns":["n"],"rows":[{"n":1},{"n":2},{"n":3}],
				"rowCount":3,"truncated":true}
			}`)
		}
	}))
	defer runtime.Close()
	handler, _ := externalClientBackend(t, runtime.URL)
	token := decodeClientSession(t, handler)

	first := performClientQuery(t, handler, token,
		"/client/v1/endpoints/team/analytics-duckdb/queries",
		`{"id":"q-page","sql":"SELECT n FROM source","pageSize":2}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, body = %s", first.Code, first.Body.String())
	}
	var result clientResult
	if err := json.Unmarshal(first.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.RowCount != 2 || result.TotalRowCount != 3 || result.NextCursor != "2" || !result.Truncated {
		t.Fatalf("first page = %#v", result)
	}

	request := httptest.NewRequest(http.MethodGet,
		"/client/v1/endpoints/team/analytics-duckdb/queries/q-page?cursor=2&pageSize=2", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	second := httptest.NewRecorder()
	handler.ServeHTTP(second, request)
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d, body = %s", second.Code, second.Body.String())
	}
	var status clientQueryStatus
	if err := json.Unmarshal(second.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Result == nil || status.Result.RowCount != 1 ||
		status.Result.Offset != 2 || status.Result.NextCursor != "" {
		t.Fatalf("second page = %#v", status.Result)
	}
}

func TestClientReportsRuntimeStreamFailure(t *testing.T) {
	runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{`)
	}))
	defer runtime.Close()
	handler, _ := externalClientBackend(t, runtime.URL)
	token := decodeClientSession(t, handler)

	response := performClientQuery(t, handler, token,
		"/client/v1/endpoints/team/analytics-duckdb/queries",
		`{"id":"q-broken","sql":"SELECT 1"}`)
	if response.Code != http.StatusBadGateway ||
		!strings.Contains(response.Body.String(), "runtime_stream_failed") {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestClientCancellationUsesScopedSession(t *testing.T) {
	var canceled atomic.Bool
	runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			canceled.Store(true)
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"id":"q-cancel","state":"canceling"}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"q-cancel","state":"running"}`)
	}))
	defer runtime.Close()
	handler, _ := externalClientBackend(t, runtime.URL)
	token := decodeClientSession(t, handler)

	request := httptest.NewRequest(http.MethodDelete,
		"/client/v1/endpoints/team/analytics-duckdb/queries/q-cancel", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted || !canceled.Load() {
		t.Fatalf("status = %d, canceled = %t, body = %s",
			response.Code, canceled.Load(), response.Body.String())
	}
}

func externalClientBackend(t *testing.T, runtimeURL string) (http.Handler, client.Client) {
	t.Helper()
	endpoint := testEndpoint("analytics-duckdb", "analytics-conn")
	endpoint.Labels = map[string]string{
		"plugin-duckdb.openeverest.io/lakehouse-instance": "analytics",
	}
	endpoint.Status.Endpoint = strings.TrimPrefix(runtimeURL, "http://")
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: endpoint.Status.QuerySecretRef.Name, Namespace: "team"},
		Data:       map[string][]byte{"token": []byte("runtime-token")},
	}
	return testBackend(t, "http://everest.invalid", endpoint, secret)
}

func decodeClientSession(t *testing.T, handler http.Handler) string {
	t.Helper()
	response := createClientSession(t, handler, testClientKey)
	if response.Code != http.StatusOK {
		t.Fatalf("session status = %d, body = %s", response.Code, response.Body.String())
	}
	var session clientSessionResponse
	if err := json.Unmarshal(response.Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	return session.AccessToken
}

func createClientSession(t *testing.T, handler http.Handler, key string) *httptest.ResponseRecorder {
	t.Helper()
	return performClientQuery(t, handler, key, "/client/v1/sessions",
		`{"namespace":"team","endpoint":"analytics-duckdb"}`)
}

func performClientQuery(
	t *testing.T,
	handler http.Handler,
	token, path, body string,
) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
