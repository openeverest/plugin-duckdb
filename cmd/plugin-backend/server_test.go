package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

func TestViewEndpointIncludesActivationState(t *testing.T) {
	endpoint := &duckdbv1alpha1.DuckDBEndpoint{
		Status: duckdbv1alpha1.DuckDBEndpointStatus{
			Activation: &duckdbv1alpha1.ActivationStatus{
				State:                "Sleeping",
				GatewayReadyReplicas: 1,
				WorkerReplicas:       0,
			},
		},
	}
	view := viewEndpoint(endpoint, duckLakeInstance{}, nil)
	encoded, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(encoded, []byte(`"activation":{"state":"Sleeping"`)) {
		t.Fatalf("activation state missing from endpoint view: %s", encoded)
	}
}

const testUserJWT = "e30.eyJzdWIiOiJhbGljZTpsb2dpbiIsInByZWZlcnJlZF91c2VybmFtZSI6ImFsaWNlIiwiZ3JvdXBzIjpbImFuYWx5c3RzIl19.sig"

func TestListEndpointsUsesCallerVisibleDuckLakeInstances(t *testing.T) {
	everest := newEverestServer(t, true)
	defer everest.Close()

	visible := testEndpoint("analytics-duckdb", "analytics-conn")
	visible.Status.Conditions = []metav1.Condition{{
		Type:    "TargetResolved",
		Status:  metav1.ConditionTrue,
		Message: `connection Secret "analytics-conn" resolved`,
	}}
	hidden := testEndpoint("hidden-duckdb", "hidden-conn")
	handler, _ := testBackend(t, everest.URL, visible, hidden)

	request := httptest.NewRequest(http.MethodGet, "/api/endpoints", nil)
	request.Header.Set(delegatedTokenHeader, testUserJWT)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"name":"analytics-duckdb"`) ||
		strings.Contains(response.Body.String(), `"name":"hidden-duckdb"`) ||
		strings.Contains(response.Body.String(), "query-token") ||
		strings.Contains(response.Body.String(), "analytics-conn") {
		t.Fatalf("response = %s", response.Body.String())
	}
}

func TestListInstancesDoesNotExposeConnectionSecretNames(t *testing.T) {
	everest := newEverestServer(t, true)
	defer everest.Close()
	handler, _ := testBackend(t, everest.URL)

	request := httptest.NewRequest(http.MethodGet, "/api/instances", nil)
	request.Header.Set(delegatedTokenHeader, testUserJWT)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `"name":"analytics"`) ||
		strings.Contains(response.Body.String(), "analytics-conn") {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestSetupDiscoveryAndCreateAreRBACBackedAndIdempotent(t *testing.T) {
	t.Helper()
	var created map[string]any
	createCalls := 0
	everest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testUserJWT {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/clusters/main/namespaces":
			_, _ = w.Write([]byte(`["team"]`))
		case r.URL.Path == "/v1/clusters/main/providers/ducklake":
			_, _ = w.Write([]byte(`{
				"spec":{
					"defaultVersion":"7.2.0",
					"components":{"lakehouse":{"type":"ducklake-v2"}},
					"versions":[{"name":"7.2.0","components":{"lakehouse":"9.4.1"}}]
				}
			}`))
		case r.URL.Path == "/v1/clusters/main/namespaces/team/instances" && r.Method == http.MethodGet:
			items := []any{map[string]any{
				"metadata": map[string]any{"name": "catalog"},
				"spec": map[string]any{
					"providerRef": map[string]any{"name": "provider-cloudnative-pg"},
				},
				"status": map[string]any{
					"phase": "Provisioned",
					"conditions": []any{
						map[string]any{"type": "Ready", "status": "True"},
					},
				},
			}}
			if created != nil {
				items = append(items, created)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case r.URL.Path == "/v1/clusters/main/namespaces/team/backup-storages":
			_, _ = w.Write([]byte(`{"items":[
				{"metadata":{"name":"lake-data","generation":2},"spec":{"type":"s3"}},
				{"metadata":{"name":"legacy-s3","generation":3},"spec":{"backupStorageClassRef":{"name":"s3"}},"status":{"conditions":[{"type":"Accepted","status":"True","observedGeneration":3}]}},
				{"metadata":{"name":"stale-s3","generation":3},"spec":{"type":"s3"},"status":{"conditions":[{"type":"Accepted","status":"True","observedGeneration":2}]}},
				{"metadata":{"name":"rejected-s3","generation":1},"spec":{"type":"s3"},"status":{"conditions":[{"type":"Accepted","status":"False","observedGeneration":1}]}},
				{"metadata":{"name":"deleting-s3","deletionTimestamp":"2026-12-22T09:00:00Z"},"spec":{"type":"s3"}},
				{"metadata":{"name":"azure-data"},"spec":{"type":"azure"}}
			]}`))
		case strings.HasPrefix(r.URL.Path, "/v1/clusters/main/namespaces/team/instances/") &&
			r.Method == http.MethodGet:
			if created == nil {
				http.Error(w, `not found`, http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(created)
		case r.URL.Path == "/v1/clusters/main/namespaces/team/instances" &&
			r.Method == http.MethodPost:
			createCalls++
			if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
				t.Fatal(err)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(created)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer everest.Close()
	handler, _ := testBackend(t, everest.URL)

	discovery := httptest.NewRequest(http.MethodGet, "/api/setup/discovery", nil)
	discovery.Header.Set("Authorization", "Bearer "+testUserJWT)
	discoveryResponse := httptest.NewRecorder()
	handler.ServeHTTP(discoveryResponse, discovery)
	if discoveryResponse.Code != http.StatusOK ||
		!strings.Contains(discoveryResponse.Body.String(), `"name":"catalog"`) ||
		!strings.Contains(discoveryResponse.Body.String(), `"name":"lake-data"`) ||
		!strings.Contains(discoveryResponse.Body.String(), `"name":"legacy-s3"`) ||
		strings.Contains(discoveryResponse.Body.String(), `"name":"stale-s3"`) ||
		strings.Contains(discoveryResponse.Body.String(), `"name":"rejected-s3"`) ||
		strings.Contains(discoveryResponse.Body.String(), `"name":"deleting-s3"`) ||
		strings.Contains(discoveryResponse.Body.String(), `"name":"azure-data"`) {
		t.Fatalf("discovery = %d %s", discoveryResponse.Code, discoveryResponse.Body.String())
	}

	rejected := httptest.NewRequest(
		http.MethodPost,
		"/api/setup",
		strings.NewReader(`{"namespace":"team","catalog":"catalog","storage":"azure-data"}`),
	)
	rejected.Header.Set("Authorization", "Bearer "+testUserJWT)
	rejectedResponse := httptest.NewRecorder()
	handler.ServeHTTP(rejectedResponse, rejected)
	if rejectedResponse.Code != http.StatusBadRequest {
		t.Fatalf("non-s3 setup = %d %s", rejectedResponse.Code, rejectedResponse.Body.String())
	}

	body := `{"namespace":"team","catalog":"catalog","storage":"lake-data"}`
	for index := 0; index < 2; index++ {
		request := httptest.NewRequest(http.MethodPost, "/api/setup", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+testUserJWT)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusCreated && response.Code != http.StatusOK {
			t.Fatalf("setup %d = %d %s", index, response.Code, response.Body.String())
		}
	}
	if createCalls != 1 {
		t.Fatalf("OpenEverest create calls = %d, want 1", createCalls)
	}
	spec, _ := created["spec"].(map[string]any)
	parameters, _ := spec["parameters"].(map[string]any)
	catalog, _ := parameters["catalog"].(map[string]any)
	storage, _ := parameters["storage"].(map[string]any)
	components, _ := spec["components"].(map[string]any)
	lakehouse, _ := components["lakehouse"].(map[string]any)
	if catalog["instanceRef"] != "catalog" || storage["name"] != "lake-data" ||
		spec["version"] != "7.2.0" ||
		lakehouse["type"] != "ducklake-v2" ||
		lakehouse["version"] != "9.4.1" {
		t.Fatalf("created Instance = %#v", created)
	}

	for name, want := range map[string]int{
		"Sales":                 http.StatusBadRequest,
		"1lake":                 http.StatusBadRequest,
		strings.Repeat("a", 23): http.StatusBadRequest,
		"sales":                 http.StatusCreated,
	} {
		created = nil
		request := httptest.NewRequest(http.MethodPost, "/api/setup", strings.NewReader(
			`{"namespace":"team","catalog":"catalog","storage":"lake-data","name":"`+name+`"}`,
		))
		request.Header.Set("Authorization", "Bearer "+testUserJWT)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("setup name %q = %d %s", name, response.Code, response.Body.String())
		}
		if want != http.StatusCreated {
			continue
		}
		metadata, _ := created["metadata"].(map[string]any)
		if metadata["name"] != name {
			t.Fatalf("created name = %v, want %q", metadata["name"], name)
		}
	}
}

func TestResolveDuckLakeDefaultsFailsExplicitly(t *testing.T) {
	tests := []struct {
		name     string
		provider string
		message  string
	}{
		{
			name:     "missing default",
			provider: `{"spec":{"components":{"lakehouse":{"type":"ducklake"}}}}`,
			message:  "DuckLake Provider has no default version",
		},
		{
			name:     "missing component",
			provider: `{"spec":{"defaultVersion":"1","components":{},"versions":[{"name":"1"}]}}`,
			message:  "DuckLake Provider has no lakehouse component",
		},
		{
			name:     "default bundle absent",
			provider: `{"spec":{"defaultVersion":"1","components":{"lakehouse":{"type":"ducklake"}}}}`,
			message:  `DuckLake Provider default version "1" is not available`,
		},
		{
			name:     "bundle lacks lakehouse",
			provider: `{"spec":{"defaultVersion":"1","components":{"lakehouse":{"type":"ducklake"}},"versions":[{"name":"1"}]}}`,
			message:  `DuckLake Provider default version "1" has no lakehouse component`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			everest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tt.provider))
			}))
			defer everest.Close()
			backend := &backendServer{
				everestURL: everest.URL,
				httpClient: everest.Client(),
			}
			_, _, err := backend.resolveDuckLakeDefaults(t.Context(), testUserJWT, "main")
			var requestErr *everestError
			if !errors.As(err, &requestErr) || requestErr.status != http.StatusBadGateway ||
				requestErr.body != tt.message {
				t.Fatalf("error = %#v", err)
			}
		})
	}
}

func TestSetupDiscoveryReturnsEmptyArrays(t *testing.T) {
	everest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/clusters/main/namespaces":
			_, _ = w.Write([]byte(`["catalog-only","storage-only"]`))
		case "/v1/clusters/main/namespaces/catalog-only/instances":
			_, _ = w.Write([]byte(`{"items":[{
				"metadata":{"name":"catalog"},
				"spec":{"providerRef":{"name":"provider-cloudnative-pg"}},
				"status":{"phase":"Provisioned","conditions":[{"type":"Ready","status":"True"}]}
			}]}`))
		case "/v1/clusters/main/namespaces/catalog-only/backup-storages",
			"/v1/clusters/main/namespaces/storage-only/instances":
			_, _ = w.Write([]byte(`{"items":[]}`))
		case "/v1/clusters/main/namespaces/storage-only/backup-storages":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"storage"},"spec":{"type":"s3"}}]}`))
		default:
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer everest.Close()
	handler, _ := testBackend(t, everest.URL)

	request := httptest.NewRequest(http.MethodGet, "/api/setup/discovery", nil)
	request.Header.Set("Authorization", "Bearer "+testUserJWT)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	var discovery map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &discovery); err != nil {
		t.Fatal(err)
	}
	namespaces, ok := discovery["namespaces"].([]any)
	if !ok || len(namespaces) != 2 {
		t.Fatalf("namespaces = %#v", discovery["namespaces"])
	}
	byName := make(map[string]map[string]any)
	for _, value := range namespaces {
		namespace, ok := value.(map[string]any)
		if !ok {
			t.Fatalf("namespace = %#v", value)
		}
		byName[namespace["namespace"].(string)] = namespace
	}
	if storages, ok := byName["catalog-only"]["storages"].([]any); !ok || len(storages) != 0 {
		t.Fatalf("catalog-only storages = %#v", byName["catalog-only"]["storages"])
	}
	if catalogs, ok := byName["storage-only"]["catalogs"].([]any); !ok || len(catalogs) != 0 {
		t.Fatalf("storage-only catalogs = %#v", byName["storage-only"]["catalogs"])
	}
	lakes, ok := discovery["lakes"].([]any)
	if !ok || len(lakes) != 0 {
		t.Fatalf("lakes = %#v", discovery["lakes"])
	}
}

func TestPluginChartDelegatesSetupPermissions(t *testing.T) {
	template, err := os.ReadFile("../../charts/plugin-duckdb/templates/plugin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	manifest := string(template)
	for _, permission := range []string{
		"- verb: create\n          resource: instances",
		"- verb: read\n          resource: backup-storages",
		"- verb: read\n          resource: providers",
	} {
		if !strings.Contains(manifest, permission) {
			t.Fatalf("Plugin chart is missing delegated permission %q", permission)
		}
	}
}

func TestPluginChartDeclaresDuckLakeClusterAction(t *testing.T) {
	template, err := os.ReadFile("../../charts/plugin-duckdb/templates/plugin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	manifest := string(template)
	for _, value := range []string{
		"- type: clusterAction",
		"label: Open DuckDB Explorer",
	} {
		if !strings.Contains(manifest, value) {
			t.Fatalf("Plugin chart is missing clusterAction metadata %q", value)
		}
	}
}

func TestCallerJWTSupportsProxyBearerToken(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/api/instances", nil)
	request.Header.Set("Authorization", "Bearer user-token")

	jwt, err := callerJWT(request)
	if err != nil {
		t.Fatal(err)
	}
	if jwt != "user-token" {
		t.Fatalf("jwt = %q", jwt)
	}
}

func TestListJobsReturnsOnlyAuthorizedEndpointHistory(t *testing.T) {
	everest := newEverestServer(t, true)
	defer everest.Close()
	endpoint := testEndpoint("analytics-duckdb", "analytics-conn")
	matching := &duckdbv1alpha1.DuckDBJob{
		ObjectMeta: metav1.ObjectMeta{Name: "load-events", Namespace: "team"},
		Spec: duckdbv1alpha1.DuckDBJobSpec{
			EndpointRef: corev1.LocalObjectReference{Name: endpoint.Name},
			SQL:         "SELECT 'do not expose this SQL'",
		},
		Status: duckdbv1alpha1.DuckDBJobStatus{
			Phase:         duckdbv1alpha1.DuckDBJobSucceeded,
			RunCount:      2,
			SucceededRuns: 2,
		},
	}
	other := &duckdbv1alpha1.DuckDBJob{
		ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "team"},
		Spec: duckdbv1alpha1.DuckDBJobSpec{
			EndpointRef: corev1.LocalObjectReference{Name: "other-endpoint"},
		},
	}
	handler, _ := testBackend(t, everest.URL, endpoint, matching, other)
	request := httptest.NewRequest(
		http.MethodGet,
		"/api/jobs?namespace=team&endpoint=analytics-duckdb",
		nil,
	)
	request.Header.Set(delegatedTokenHeader, testUserJWT)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `"name":"load-events"`) ||
		strings.Contains(response.Body.String(), `"name":"other"`) ||
		strings.Contains(response.Body.String(), "do not expose") {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestListJobsReturnsSafeDataMovementProgress(t *testing.T) {
	runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/queries/import-events" {
			t.Errorf("runtime path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{
			"id":"import-events","state":"succeeded",
			"result":{"rowsAffected":42,"bytesAffected":0,"bytesKnown":false,"progressKnown":true}
		}`))
	}))
	defer runtime.Close()
	everest := newEverestServer(t, true)
	defer everest.Close()
	endpoint := testEndpoint("analytics-writer", "analytics-conn")
	endpoint.Spec.AccessMode = duckdbv1alpha1.AccessModeReadWrite
	endpoint.Status.Endpoint = strings.TrimPrefix(runtime.URL, "http://")
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: endpoint.Status.QuerySecretRef.Name, Namespace: "team"},
		Data:       map[string][]byte{"token": []byte("safe-token")},
	}
	job := &duckdbv1alpha1.DuckDBJob{
		ObjectMeta: metav1.ObjectMeta{Name: "load-events", Namespace: "team"},
		Spec: duckdbv1alpha1.DuckDBJobSpec{
			EndpointRef: corev1.LocalObjectReference{Name: endpoint.Name},
			Connector: &duckdbv1alpha1.DuckDBJobConnector{
				Type: duckdbv1alpha1.DuckDBJobConnectorCSV,
				CSV: &duckdbv1alpha1.FileConnector{
					URI: "https://data.example/private.csv?signature=do-not-expose",
				},
				Destination: duckdbv1alpha1.DuckDBJobDestination{Table: "events"},
			},
			IdempotencyKey: "import-events",
		},
		Status: duckdbv1alpha1.DuckDBJobStatus{
			LastRun: "load-events-run-1",
			Phase:   duckdbv1alpha1.DuckDBJobSucceeded,
		},
	}
	handler, _ := testBackend(t, everest.URL, endpoint, secret, job)
	request := httptest.NewRequest(
		http.MethodGet, "/api/jobs?namespace=team&endpoint=analytics-writer", nil,
	)
	request.Header.Set(delegatedTokenHeader, testUserJWT)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `"rowsProcessed":42`) ||
		!strings.Contains(response.Body.String(), `"progressKnown":true`) ||
		strings.Contains(response.Body.String(), "do-not-expose") {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestManageJobsAndResizeEndpoint(t *testing.T) {
	everest := newEverestServer(t, true)
	defer everest.Close()
	endpoint := testEndpoint("analytics-writer", "analytics-conn")
	endpoint.Spec.AccessMode = duckdbv1alpha1.AccessModeReadWrite
	scheduled := &duckdbv1alpha1.DuckDBJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "team"},
		Spec: duckdbv1alpha1.DuckDBJobSpec{
			EndpointRef: corev1.LocalObjectReference{Name: endpoint.Name},
			Schedule:    "0 1 * * *",
		},
	}
	handler, kube := testBackend(t, everest.URL, endpoint, scheduled)
	call := func(method, path, body string) int {
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set(delegatedTokenHeader, testUserJWT)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Code
	}
	key := client.ObjectKey{Namespace: "team", Name: "nightly"}

	if code := call(http.MethodPost, "/api/jobs/team/nightly/run", ""); code != http.StatusAccepted {
		t.Fatalf("run status = %d", code)
	}
	requested := &duckdbv1alpha1.DuckDBJob{}
	if err := kube.Get(t.Context(), key, requested); err != nil ||
		requested.Annotations[duckdbv1alpha1.RunRequestedAnnotation] == "" {
		t.Fatalf("run not requested: %v", err)
	}
	create := func(sql string) int {
		return call(http.MethodPost, "/api/jobs", `{"namespace":"team","endpoint":"analytics-writer",`+
			`"name":"daily","schedule":"0 2 * * *","sql":"`+sql+`"}`)
	}
	if code := create("DELETE FROM lake.a; DELETE FROM lake.b"); code != http.StatusBadRequest {
		t.Fatalf("multi-statement status = %d", code)
	}
	if code := create("CREATE OR REPLACE TABLE lake.daily AS SELECT 1;"); code != http.StatusCreated {
		t.Fatalf("create SQL job status = %d", code)
	}
	if code := call(http.MethodPatch, "/api/jobs/team/nightly", `{"suspend":true}`); code != http.StatusOK {
		t.Fatalf("pause status = %d", code)
	}
	job := &duckdbv1alpha1.DuckDBJob{}
	if err := kube.Get(t.Context(), key, job); err != nil || !job.Spec.Suspend {
		t.Fatalf("job not paused: %v", err)
	}
	if code := call(http.MethodPatch, "/api/endpoints/team/analytics-writer", `{"size":"medium"}`); code != http.StatusNoContent {
		t.Fatalf("resize status = %d", code)
	}
	resized := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(endpoint), resized); err != nil {
		t.Fatal(err)
	}
	if resized.Spec.PodTemplate.Resources.Limits.Memory().String() != "4Gi" ||
		resized.Spec.Query.MaxMemoryBytes != 3<<30 {
		t.Fatalf("resized spec = %#v", resized.Spec)
	}
	if code := call(http.MethodDelete, "/api/jobs/team/nightly", ""); code != http.StatusNoContent {
		t.Fatalf("delete status = %d", code)
	}
	if err := kube.Get(t.Context(), key, job); err == nil {
		t.Fatal("job was not deleted")
	}
}

func TestCreateImportJobUsesAuthorizedWriterEndpoint(t *testing.T) {
	everest := newEverestServer(t, true)
	defer everest.Close()
	endpoint := testEndpoint("analytics-writer", "analytics-conn")
	endpoint.Spec.AccessMode = duckdbv1alpha1.AccessModeReadWrite
	handler, kube := testBackend(t, everest.URL, endpoint)

	request := httptest.NewRequest(
		http.MethodPost,
		"/api/jobs",
		strings.NewReader(`{
			"namespace":"team",
			"endpoint":"analytics-writer",
			"name":"import-events",
			"connector":{
				"type":"Postgres",
				"secretRef":{"name":"source-postgres"},
				"postgres":{
					"connectionKey":"uri",
					"schema":"public",
					"table":"events"
				},
				"destination":{"schema":"main","table":"events","mode":"Create"}
			}
		}`),
	)
	request.Header.Set(delegatedTokenHeader, testUserJWT)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}

	created := &duckdbv1alpha1.DuckDBJob{}
	key := client.ObjectKey{Namespace: "team", Name: "import-events"}
	if err := kube.Get(t.Context(), key, created); err != nil {
		t.Fatal(err)
	}
	if created.Spec.EndpointRef.Name != endpoint.Name ||
		created.Spec.Connector == nil ||
		created.Spec.Connector.Type != duckdbv1alpha1.DuckDBJobConnectorPostgres ||
		created.Spec.SQL != "" ||
		created.Spec.IdempotencyKey != created.Name ||
		created.Spec.Retries != 2 ||
		created.Spec.Timeout.Duration != 30*time.Minute {
		t.Fatalf("created job = %#v", created.Spec)
	}
	if strings.Contains(response.Body.String(), "source-postgres") ||
		strings.Contains(response.Body.String(), "postgresql://") {
		t.Fatalf("response leaked connector source details: %s", response.Body.String())
	}
}

func TestCreateImportJobRejectsReadOnlyEndpointAndInvalidConnector(t *testing.T) {
	everest := newEverestServer(t, true)
	defer everest.Close()
	endpoint := testEndpoint("analytics-duckdb", "analytics-conn")
	writer := testEndpoint("analytics-writer", "analytics-conn")
	writer.Spec.AccessMode = duckdbv1alpha1.AccessModeReadWrite
	handler, kube := testBackend(t, everest.URL, endpoint, writer)

	for _, test := range []struct {
		name     string
		endpoint string
		body     string
		status   int
	}{
		{
			name:     "read only",
			endpoint: "analytics-duckdb",
			body: `{"namespace":"team","endpoint":"analytics-duckdb","connector":{
				"type":"Parquet","parquet":{"uri":"s3://bucket/events.parquet"},
				"destination":{"schema":"main","table":"events","mode":"Create"}}}`,
			status: http.StatusBadRequest,
		},
		{
			name:     "invalid destination",
			endpoint: "analytics-writer",
			body: `{"namespace":"team","endpoint":"analytics-writer","connector":{
				"type":"Parquet","parquet":{"uri":"s3://bucket/events.parquet"},
				"destination":{"schema":"main","table":"events; DROP TABLE users","mode":"Create"}}}`,
			status: http.StatusBadRequest,
		},
		{
			name:     "invalid schedule",
			endpoint: "analytics-writer",
			body: `{"namespace":"team","endpoint":"analytics-writer","schedule":"every night","connector":{
				"type":"Parquet","parquet":{"uri":"s3://bucket/events.parquet"},
				"destination":{"schema":"main","table":"events","mode":"Create"}}}`,
			status: http.StatusBadRequest,
		},
		{
			name:     "unsafe export URI",
			endpoint: "analytics-writer",
			body: `{"namespace":"team","endpoint":"analytics-writer","connector":{
				"type":"Export","export":{"uri":"s3://bucket/../secret.csv","format":"CSV"},
				"destination":{"schema":"main","table":"events","mode":"Create"}}}`,
			status: http.StatusBadRequest,
		},
		{
			name:     "HTTP host allowlist",
			endpoint: "analytics-writer",
			body: `{"namespace":"team","endpoint":"analytics-writer","connector":{
				"type":"CSV","csv":{"uri":"https://data.example/events.csv"},
				"destination":{"schema":"main","table":"events","mode":"Create"}}}`,
			status: http.StatusBadRequest,
		},
		{
			name:     "incremental create",
			endpoint: "analytics-writer",
			body: `{"namespace":"team","endpoint":"analytics-writer","connector":{
				"type":"Postgres","secretRef":{"name":"source"},
				"postgres":{"schema":"public","table":"events","incremental":{
					"watermarkColumn":"id","tieBreakerColumn":"uuid","checkpointKey":"events","watermarkType":"BigInt","initialValue":"0","initialTieBreakerValue":""}},
				"destination":{"schema":"main","table":"events","mode":"Create"}}}`,
			status: http.StatusBadRequest,
		},
		{
			name:     "merge without primary key",
			endpoint: "analytics-writer",
			body: `{"namespace":"team","endpoint":"analytics-writer","connector":{
				"type":"Postgres","secretRef":{"name":"source"},
				"postgres":{"schema":"public","table":"events","incremental":{
					"watermarkColumn":"updated_at","tieBreakerColumn":"id","checkpointKey":"events","watermarkType":"Timestamp","initialValue":"1970-01-01","initialTieBreakerValue":"0"}},
				"destination":{"schema":"main","table":"events","mode":"Merge"}}}`,
			status: http.StatusBadRequest,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(test.body))
			request.Header.Set(delegatedTokenHeader, testUserJWT)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.status {
				t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
			}
		})
	}

	var jobs duckdbv1alpha1.DuckDBJobList
	if err := kube.List(t.Context(), &jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 0 {
		t.Fatalf("created invalid jobs: %d", len(jobs.Items))
	}
}

func TestCreateIncrementalMergeJob(t *testing.T) {
	everest := newEverestServer(t, true)
	defer everest.Close()
	writer := testEndpoint("analytics-writer", "analytics-conn")
	writer.Spec.AccessMode = duckdbv1alpha1.AccessModeReadWrite
	handler, kube := testBackend(t, everest.URL, writer)

	request := httptest.NewRequest(
		http.MethodPost,
		"/api/jobs",
		strings.NewReader(`{
			"namespace":"team",
			"endpoint":"analytics-writer",
			"name":"sync-accounts",
			"schedule":"*/5 * * * *",
			"connector":{
				"type":"Postgres",
				"secretRef":{"name":"source-postgres"},
				"postgres":{
					"schema":"public",
					"table":"accounts",
					"incremental":{
						"watermarkColumn":"updated_at",
						"tieBreakerColumn":"id",
						"tieBreakerType":"BigInt",
						"checkpointKey":"team-accounts",
						"watermarkType":"Timestamp",
						"initialValue":"1970-01-01T00:00:00Z",
						"initialTieBreakerValue":"0",
						"mergeColumns":["tenant_id","id"]
					}
				},
				"destination":{"schema":"lake","table":"accounts","mode":"Merge"}
			}
		}`),
	)
	request.Header.Set(delegatedTokenHeader, testUserJWT)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}

	created := &duckdbv1alpha1.DuckDBJob{}
	key := client.ObjectKey{Namespace: "team", Name: "sync-accounts"}
	if err := kube.Get(t.Context(), key, created); err != nil {
		t.Fatal(err)
	}
	if created.Spec.Connector.Destination.Mode != duckdbv1alpha1.DuckDBJobDestinationMerge ||
		len(created.Spec.Connector.Postgres.Incremental.MergeColumns) != 2 {
		t.Fatalf("created merge job = %#v", created.Spec)
	}
}

func TestListEndpointsRequiresOpenEverestIdentity(t *testing.T) {
	everest := newEverestServer(t, true)
	defer everest.Close()
	handler, _ := testBackend(t, everest.URL)

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/endpoints", nil))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestServesDuckDBIcon(t *testing.T) {
	handler, _ := testBackend(t, "http://everest.invalid")
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/icon.svg", nil))

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if contentType := response.Header().Get("Content-Type"); contentType != "image/svg+xml" {
		t.Fatalf("content type = %q", contentType)
	}
	if !strings.Contains(response.Body.String(), "<svg") {
		t.Fatal("response does not contain an SVG")
	}
}

func TestCreateAndDeleteEndpointUseInstanceConnectionAuthorization(t *testing.T) {
	everest := newEverestServer(t, true)
	defer everest.Close()
	handler, kube := testBackend(t, everest.URL)

	body := `{"namespace":"team","instance":"analytics"}`
	createRequest := httptest.NewRequest(http.MethodPost, "/api/endpoints", strings.NewReader(body))
	createRequest.Header.Set(delegatedTokenHeader, testUserJWT)
	createResponse := httptest.NewRecorder()
	handler.ServeHTTP(createResponse, createRequest)
	if createResponse.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", createResponse.Code, createResponse.Body.String())
	}

	created := &duckdbv1alpha1.DuckDBEndpoint{}
	key := client.ObjectKey{Namespace: "team", Name: "analytics-duckdb"}
	if err := kube.Get(t.Context(), key, created); err != nil {
		t.Fatal(err)
	}
	if created.Spec.Target.Adapter != "ducklake" ||
		created.Spec.Target.ConnectionSecretRef.Name != "analytics-conn" ||
		created.Spec.AccessMode != duckdbv1alpha1.AccessModeReadOnly {
		t.Fatalf("created endpoint = %#v", created.Spec)
	}

	deleteRequest := httptest.NewRequest(
		http.MethodDelete,
		"/api/endpoints/team/analytics-duckdb",
		nil,
	)
	deleteRequest.Header.Set(delegatedTokenHeader, testUserJWT)
	deleteResponse := httptest.NewRecorder()
	handler.ServeHTTP(deleteResponse, deleteRequest)
	if deleteResponse.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, body = %s", deleteResponse.Code, deleteResponse.Body.String())
	}
	err := kube.Get(t.Context(), key, &duckdbv1alpha1.DuckDBEndpoint{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("endpoint get after delete = %v", err)
	}
}

func TestCreateEndpointAllowsEntitledWriteAndRejectsUnknownProvider(t *testing.T) {
	everest := newEverestServer(t, true)
	defer everest.Close()
	handler, kube := testBackend(t, everest.URL)

	writeRequest := httptest.NewRequest(
		http.MethodPost,
		"/api/endpoints",
		strings.NewReader(`{"namespace":"team","instance":"analytics","accessMode":"ReadWrite"}`),
	)
	writeRequest.Header.Set(delegatedTokenHeader, testUserJWT)
	writeResponse := httptest.NewRecorder()
	handler.ServeHTTP(writeResponse, writeRequest)
	if writeResponse.Code != http.StatusCreated {
		t.Fatalf("write status = %d, body = %s", writeResponse.Code, writeResponse.Body.String())
	}

	unknownRequest := httptest.NewRequest(
		http.MethodPost,
		"/api/endpoints",
		strings.NewReader(`{"namespace":"team","instance":"unknown"}`),
	)
	unknownRequest.Header.Set(delegatedTokenHeader, testUserJWT)
	unknownResponse := httptest.NewRecorder()
	handler.ServeHTTP(unknownResponse, unknownRequest)
	if unknownResponse.Code != http.StatusNotFound {
		t.Fatalf("unknown status = %d, body = %s", unknownResponse.Code, unknownResponse.Body.String())
	}
	if len(testEndpointList(t, kube)) != 1 {
		t.Fatal("expected only the entitled writer endpoint to be persisted")
	}
}

func TestCreateAutoscaledEndpointKeepsReadAuthorization(t *testing.T) {
	everest := newEverestServer(t, true)
	defer everest.Close()
	handler, kube := testBackend(t, everest.URL)

	request := httptest.NewRequest(
		http.MethodPost,
		"/api/endpoints",
		strings.NewReader(`{"namespace":"team","instance":"analytics","autoscaling":{"minReplicas":2,"maxReplicas":6},"cpuRequest":"300m"}`),
	)
	request.Header.Set(delegatedTokenHeader, testUserJWT)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", response.Code, response.Body.String())
	}
	created := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kube.Get(t.Context(), client.ObjectKey{
		Namespace: "team",
		Name:      "analytics-duckdb",
	}, created); err != nil {
		t.Fatal(err)
	}
	if created.Spec.AccessMode != duckdbv1alpha1.AccessModeReadOnly ||
		created.Spec.Autoscaling == nil ||
		created.Spec.Autoscaling.MinReplicas != 2 ||
		created.Spec.Autoscaling.MaxReplicas != 6 {
		t.Fatalf("autoscaled endpoint = %#v", created.Spec)
	}
	cpu := created.Spec.PodTemplate.Resources.Requests.Cpu()
	if cpu == nil || cpu.MilliValue() != 300 {
		t.Fatalf("CPU request = %v", cpu)
	}

	writer := httptest.NewRequest(
		http.MethodPost,
		"/api/endpoints",
		strings.NewReader(`{"namespace":"team","instance":"analytics","name":"writer","accessMode":"ReadWrite","autoscaling":{"minReplicas":1,"maxReplicas":2}}`),
	)
	writer.Header.Set(delegatedTokenHeader, testUserJWT)
	writerResponse := httptest.NewRecorder()
	handler.ServeHTTP(writerResponse, writer)
	if writerResponse.Code != http.StatusBadRequest {
		t.Fatalf("writer scale status = %d, body = %s",
			writerResponse.Code, writerResponse.Body.String())
	}
}

func TestCreateScaleToZeroEndpointFromUIRequest(t *testing.T) {
	everest := newEverestServer(t, true)
	defer everest.Close()
	handler, kube := testBackend(t, everest.URL)

	request := httptest.NewRequest(
		http.MethodPost,
		"/api/endpoints",
		strings.NewReader(
			`{"namespace":"team","instance":"analytics","autoscaling":`+
				`{"minReplicas":1,"maxReplicas":8,"scaleToZero":`+
				`{"startupTimeout":"2m","idleTimeout":"7m","pollingInterval":"1s","targetConcurrency":6}}}`,
		),
	)
	request.Header.Set(delegatedTokenHeader, testUserJWT)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", response.Code, response.Body.String())
	}
	created := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kube.Get(t.Context(), client.ObjectKey{
		Namespace: "team",
		Name:      "analytics-duckdb",
	}, created); err != nil {
		t.Fatal(err)
	}
	if created.Spec.Autoscaling == nil {
		t.Fatal("autoscaling was not persisted")
	}
	activation := created.Spec.Autoscaling.ScaleToZero
	if activation == nil ||
		activation.IdleTimeout.Duration != 7*time.Minute ||
		activation.StartupTimeout.Duration != 2*time.Minute ||
		activation.TargetConcurrency != 6 {
		t.Fatalf("scale-to-zero endpoint = %#v", created.Spec.Autoscaling)
	}
}

func TestQueryProxyAuthorizesAutoscaledEndpointAndUsesEndpointToken(t *testing.T) {
	runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer endpoint-token" {
			t.Errorf("runtime authorization = %q", r.Header.Get("Authorization"))
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		var request struct {
			ID  string `json:"id"`
			SQL string `json:"sql"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Fatal(err)
		}
		if request.ID != "query-1" || request.SQL != "SELECT 1" {
			t.Errorf("runtime body = %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"queryId":"query-1","columns":["n"],"rows":[{"n":1}],"rowCount":1,"truncated":false}`))
	}))
	defer runtime.Close()
	everest := newEverestServer(t, true)
	defer everest.Close()

	endpoint := testEndpoint("analytics-duckdb", "analytics-conn")
	endpoint.Spec.Autoscaling = &duckdbv1alpha1.AutoscalingSpec{
		MinReplicas: 2,
		MaxReplicas: 4,
	}
	endpoint.Status.Endpoint = strings.TrimPrefix(runtime.URL, "http://")
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "analytics-duckdb-auth",
			Namespace: "team",
		},
		Data: map[string][]byte{"token": []byte("endpoint-token")},
	}
	handler, kube := testBackend(t, everest.URL, endpoint, secret)

	request := httptest.NewRequest(
		http.MethodPost,
		"/api/query",
		strings.NewReader(`{"namespace":"team","endpoint":"analytics-duckdb","id":"query-1","sql":"SELECT 1"}`),
	)
	request.Header.Set(delegatedTokenHeader, testUserJWT)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `"queryId":"query-1"`) {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "endpoint-token") {
		t.Fatal("endpoint token leaked to browser")
	}
	events := &eventsv1.EventList{}
	if err := kube.List(t.Context(), events, client.InNamespace("team")); err != nil {
		t.Fatal(err)
	}
	if len(events.Items) != 2 {
		t.Fatalf("audit events = %d", len(events.Items))
	}
	for _, event := range events.Items {
		if event.Annotations["openeverest.io/actor-id"] != "sha256:e89b3ae6494d2eef" {
			t.Fatalf("audit actor = %q", event.Annotations["openeverest.io/actor-id"])
		}
		if strings.Contains(event.Note, "SELECT 1") {
			t.Fatalf("audit event leaked SQL: %q", event.Note)
		}
		if !strings.Contains(event.Note, "fingerprint=") {
			t.Fatalf("audit event lacks fingerprint: %q", event.Note)
		}
	}
}

func TestQueryProxyReportsConnectionLossAsRetryable(t *testing.T) {
	everest := newEverestServer(t, true)
	defer everest.Close()
	endpoint := testEndpoint("analytics-duckdb", "analytics-conn")
	endpoint.Status.Endpoint = "127.0.0.1:1"
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "analytics-duckdb-auth",
			Namespace: "team",
		},
		Data: map[string][]byte{"token": []byte("endpoint-token")},
	}
	handler, _ := testBackend(t, everest.URL, endpoint, secret)

	request := httptest.NewRequest(
		http.MethodPost,
		"/api/query",
		strings.NewReader(`{"namespace":"team","endpoint":"analytics-duckdb","sql":"SELECT 1"}`),
	)
	request.Header.Set(delegatedTokenHeader, testUserJWT)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable ||
		response.Header().Get("Retry-After") != "1" ||
		!strings.Contains(response.Body.String(), `"code":"endpoint_unavailable"`) ||
		!strings.Contains(response.Body.String(), `"retryable":true`) {
		t.Fatalf("connection loss status = %d, headers = %v, body = %s",
			response.Code, response.Header(), response.Body.String())
	}
}

func TestDuckLakeExplorerUsesOnlyReviewedBoundedSQL(t *testing.T) {
	var runtimeSQL string
	runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request proxyQueryRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		runtimeSQL = request.SQL
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"queryId":"history-1","columns":["snapshot_id"],"rows":[{"snapshot_id":1}],"rowCount":1,"truncated":false}`))
	}))
	defer runtime.Close()
	everest := newEverestServer(t, true)
	defer everest.Close()

	endpoint := testEndpoint("analytics-duckdb", "analytics-conn")
	endpoint.Status.Endpoint = strings.TrimPrefix(runtime.URL, "http://")
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "analytics-duckdb-auth",
			Namespace: "team",
		},
		Data: map[string][]byte{"token": []byte("endpoint-token")},
	}
	handler, _ := testBackend(t, everest.URL, endpoint, secret)
	request := httptest.NewRequest(
		http.MethodPost,
		"/api/ducklake/explorer",
		strings.NewReader(`{
			"namespace":"team",
			"endpoint":"analytics-duckdb",
			"id":"history-1",
			"view":"snapshots"
		}`),
	)
	request.Header.Set(delegatedTokenHeader, testUserJWT)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	expected, ok := reviewedDuckLakeExplorerSQL("snapshots")
	if !ok || response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if runtimeSQL != expected || strings.Contains(runtimeSQL, "DROP TABLE") || !strings.Contains(runtimeSQL, "LIMIT 100") {
		t.Fatalf("runtime SQL = %q", runtimeSQL)
	}
}

func TestDuckLakeExplorerRequiresCapabilitiesAndKnownView(t *testing.T) {
	everest := newEverestServer(t, true)
	defer everest.Close()
	endpoint := testEndpoint("analytics-duckdb", "analytics-conn")
	endpoint.Status.ResolvedTarget.Capabilities = []string{"write"}
	handler, _ := testBackend(t, everest.URL, endpoint)

	for _, test := range []struct {
		name string
		body string
	}{
		{
			name: "missing read capability",
			body: `{"namespace":"team","endpoint":"analytics-duckdb","view":"tables"}`,
		},
		{
			name: "unknown view",
			body: `{"namespace":"team","endpoint":"analytics-duckdb","view":"mutations"}`,
		},
		{
			name: "caller supplied sql",
			body: `{"namespace":"team","endpoint":"analytics-duckdb","view":"tables","sql":"DROP TABLE events"}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/api/ducklake/explorer", strings.NewReader(test.body))
			request.Header.Set(delegatedTokenHeader, testUserJWT)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			expected := http.StatusForbidden
			if test.name != "missing read capability" {
				expected = http.StatusBadRequest
			}
			if response.Code != expected {
				t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestQueryLifecycleProxyPreservesStatusAndCancellation(t *testing.T) {
	runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"query-1","method":"` + r.Method + `","path":"` + r.URL.Path + `"}`))
	}))
	defer runtime.Close()
	everest := newEverestServer(t, true)
	defer everest.Close()
	endpoint := testEndpoint("analytics-duckdb", "analytics-conn")
	endpoint.Status.Endpoint = strings.TrimPrefix(runtime.URL, "http://")
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "analytics-duckdb-auth",
			Namespace: "team",
		},
		Data: map[string][]byte{"token": []byte("endpoint-token")},
	}
	handler, _ := testBackend(t, everest.URL, endpoint, secret)

	for _, test := range []struct {
		method string
		path   string
	}{
		{method: http.MethodGet, path: "/api/queries/team/analytics-duckdb/query-1"},
		{method: http.MethodDelete, path: "/api/queries/team/analytics-duckdb/query-1"},
	} {
		request := httptest.NewRequest(test.method, test.path, nil)
		request.Header.Set(delegatedTokenHeader, testUserJWT)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK ||
			!strings.Contains(response.Body.String(), test.method) {
			t.Fatalf("%s status = %d, body = %s", test.method, response.Code, response.Body.String())
		}
	}
}

func TestQueryProxyRejectsCallerWithoutConnectionAccess(t *testing.T) {
	everest := newEverestServer(t, false)
	defer everest.Close()
	endpoint := testEndpoint("analytics-duckdb", "analytics-conn")
	handler, _ := testBackend(t, everest.URL, endpoint)

	request := httptest.NewRequest(
		http.MethodPost,
		"/api/query",
		strings.NewReader(`{"namespace":"team","endpoint":"analytics-duckdb","sql":"SELECT 1"}`),
	)
	request.Header.Set(delegatedTokenHeader, testUserJWT)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
}

func TestQueryProxyRejectsCallerWithoutDuckDBGrant(t *testing.T) {
	everest := newEverestServer(t, true)
	defer everest.Close()
	endpoint := testEndpoint("analytics-duckdb", "analytics-conn")
	handler, _ := testBackend(t, everest.URL, endpoint)

	request := httptest.NewRequest(
		http.MethodPost,
		"/api/query",
		strings.NewReader(`{"namespace":"team","endpoint":"analytics-duckdb","sql":"SELECT 1"}`),
	)
	request.Header.Set(delegatedTokenHeader, "e30.eyJzdWIiOiJib2I6bG9naW4ifQ.sig")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
}

func testBackend(
	t *testing.T,
	everestURL string,
	objects ...client.Object,
) (http.Handler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := duckdbv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := eventsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	runtimeObjects := make([]client.Object, 0, len(objects)+1)
	for _, object := range objects {
		if object != nil {
			runtimeObjects = append(runtimeObjects, object)
		}
	}
	runtimeObjects = append(runtimeObjects, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      accessGrantName("analytics", "alice"),
			Namespace: "team",
			Labels: map[string]string{
				grantLabel:          "true",
				grantManagedByLabel: grantManagedBy,
				instanceLabel:       "analytics",
			},
		},
		Data: map[string][]byte{
			grantSubjectKey:     []byte("alice"),
			grantRolesKey:       []byte(`["admin"]`),
			grantCredentialsKey: []byte("alice-credentials"),
			grantCredentialRef:  []byte("password"),
		},
	})
	hasConnection := false
	for _, object := range runtimeObjects {
		if object.GetName() == "analytics-conn" && object.GetNamespace() == "team" {
			hasConnection = true
		}
	}
	if !hasConnection {
		runtimeObjects = append(runtimeObjects, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "analytics-conn",
				Namespace: "team",
				Labels: map[string]string{
					"app.kubernetes.io/managed-by": "everest",
					"app.kubernetes.io/instance":   "analytics",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "core.openeverest.io/v1",
					Kind:       "Instance",
					Name:       "analytics",
					Controller: ptr.To(true),
				}},
			},
			Data: map[string][]byte{
				"targetType": []byte("ducklake"),
				"provider":   []byte("ducklake"),
			},
		})
	}
	runtimeObjects = append(runtimeObjects, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "alice-credentials",
			Namespace: "team",
		},
		Data: map[string][]byte{
			"password": []byte("oe_duckdb_0123456789012345678901234567890123456789"),
		},
	})
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(runtimeObjects...).Build()
	return requestLog(newBackendMux(kube, everestURL, "main")), kube
}

func testEndpoint(name, connectionSecret string) *duckdbv1alpha1.DuckDBEndpoint {
	return &duckdbv1alpha1.DuckDBEndpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "team",
			Labels: map[string]string{
				"plugin-duckdb.openeverest.io/lakehouse-instance": "analytics",
			},
		},
		Spec: duckdbv1alpha1.DuckDBEndpointSpec{
			Target: duckdbv1alpha1.TargetReference{
				Adapter: "ducklake",
				ConnectionSecretRef: corev1.LocalObjectReference{
					Name: connectionSecret,
				},
			},
			AccessMode: duckdbv1alpha1.AccessModeReadOnly,
		},
		Status: duckdbv1alpha1.DuckDBEndpointStatus{
			QuerySecretRef: &corev1.LocalObjectReference{Name: name + "-auth"},
			ReadyReplicas:  1,
			ResolvedTarget: &duckdbv1alpha1.ResolvedTarget{
				Type:         "ducklake",
				Capabilities: []string{"read"},
			},
		},
	}
}

func testEndpointList(t *testing.T, kube client.Client) []duckdbv1alpha1.DuckDBEndpoint {
	t.Helper()
	var listed duckdbv1alpha1.DuckDBEndpointList
	if err := kube.List(t.Context(), &listed); err != nil {
		t.Fatal(err)
	}
	return listed.Items
}

func newEverestServer(t *testing.T, allowConnection bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Errorf("OpenEverest authorization = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/clusters/main/namespaces":
			_, _ = w.Write([]byte(`["team"]`))
		case "/v1/clusters/main/namespaces/team/instances":
			_, _ = w.Write([]byte(`{"items":[` + everestInstanceJSON() + `]}`))
		case "/v1/clusters/main/namespaces/team/instances/analytics":
			_, _ = w.Write([]byte(everestInstanceJSON()))
		case "/v1/clusters/main/namespaces/team/instances/analytics/connection":
			if !allowConnection {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"message":"forbidden"}`))
				return
			}
			_, _ = w.Write([]byte(`{"type":"ducklake","provider":"ducklake"}`))
		case "/v1/clusters/main/namespaces/team/instances/unknown":
			http.Error(w, "not found", http.StatusNotFound)
		default:
			http.Error(w, `unexpected path: `+r.URL.Path, http.StatusNotFound)
		}
	}))
}

func everestInstanceJSON() string {
	value, _ := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"name":   "analytics",
			"labels": map[string]string{"core.openeverest.io/provider": "ducklake"},
		},
		"spec": map[string]any{
			"providerRef": map[string]string{"name": "ducklake"},
		},
		"status": map[string]any{
			"connectionSecretRef": map[string]string{"name": "analytics-conn"},
		},
	})
	return string(value)
}
