package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

func TestAccessGrantNameMatchesBackendContract(t *testing.T) {
	if got, want := accessGrantName("analytics", "analyst@example.test"), "duckdb-access-5e871fd6d9b99db0"; got != want {
		t.Fatalf("accessGrantName() = %q, want %q", got, want)
	}
}

func TestEndpointReadyRequiresCurrentConditionAndGeneration(t *testing.T) {
	endpoint := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"generation": int64(4)},
		"spec":     map[string]any{"replicas": int64(2)},
		"status": map[string]any{
			"observedGeneration": int64(4), "readyReplicas": int64(2),
			"conditions": []any{map[string]any{
				"type": "Ready", "status": "True", "observedGeneration": int64(4),
			}},
		},
	}}
	if !endpointReady(endpoint) {
		t.Fatal("current ready endpoint should pass")
	}
	_ = unstructured.SetNestedField(endpoint.Object, int64(3), "status", "observedGeneration")
	if endpointReady(endpoint) {
		t.Fatal("stale status observed generation must fail")
	}
	_ = unstructured.SetNestedField(endpoint.Object, int64(4), "status", "observedGeneration")
	conditions := []any{map[string]any{"type": "Ready", "status": "False", "observedGeneration": int64(4)}}
	_ = unstructured.SetNestedSlice(endpoint.Object, conditions, "status", "conditions")
	if endpointReady(endpoint) {
		t.Fatal("false Ready condition must fail")
	}
}

func TestEndpointReadyAcceptsSleepingActivationAtZeroWorkers(t *testing.T) {
	endpoint := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"generation": int64(5)},
		"spec":     map[string]any{"replicas": int64(3)},
		"status": map[string]any{
			"observedGeneration": int64(5),
			"readyReplicas":      int64(0),
			"activation":         map[string]any{"state": "Sleeping"},
			"conditions": []any{map[string]any{
				"type": "Ready", "status": "True", "observedGeneration": int64(5),
			}},
		},
	}}
	if !endpointReady(endpoint) {
		t.Fatal("stable sleeping activation endpoint should be ready")
	}
}

func TestEndpointServicePreservesNamespaceAndPort(t *testing.T) {
	name, port := endpointService("lakehouse-read.analytics.svc:8080")
	if name != "lakehouse-read" || port != "8080" {
		t.Fatalf("endpointService() = %q:%q", name, port)
	}
}

func TestEndpointWorkloadNameUsesPublishedService(t *testing.T) {
	endpoint := &unstructured.Unstructured{Object: map[string]any{
		"status": map[string]any{
			"endpoint": "lakehouse-read-duckdb.analytics.svc:8080",
		},
	}}
	if got := endpointWorkloadName(endpoint, "lakehouse-read"); got != "lakehouse-read-duckdb" {
		t.Fatalf("endpointWorkloadName() = %q, want generated workload name", got)
	}
	if got := endpointWorkloadName(&unstructured.Unstructured{}, "lakehouse-read"); got != "lakehouse-read" {
		t.Fatalf("endpointWorkloadName() fallback = %q", got)
	}
}

func TestFreshPodsRejectReusedUIDs(t *testing.T) {
	old := map[string]struct{}{"old-a": {}, "old-b": {}}
	if freshPodSet(old, map[string]struct{}{"old-a": {}, "new-b": {}}) {
		t.Fatal("a retained Pod UID cannot prove rollout freshness")
	}
	if !freshPodSet(old, map[string]struct{}{"new-a": {}, "new-b": {}}) {
		t.Fatal("all-new Pod UIDs should prove rollout freshness")
	}
}

func TestRuntimeImagesEqualRequiresEveryRuntimeImage(t *testing.T) {
	if !runtimeImagesEqual([]string{"runtime:previous", "runtime:previous"}, "runtime:previous") {
		t.Fatal("matching runtime images should pass")
	}
	for _, images := range [][]string{
		nil,
		{"runtime:previous", "runtime:candidate"},
		{"runtime:candidate"},
	} {
		if runtimeImagesEqual(images, "runtime:previous") {
			t.Fatalf("runtime images %v must not pass", images)
		}
	}
}

func TestPluginRuntimeUpgradeRollbackConfigurationIsExplicit(t *testing.T) {
	base := config{
		EverestURL: "http://everest", PluginURL: "http://plugin",
		Cluster: "cluster", Namespace: "namespace", Instance: "instance",
		Subject: "subject", InstanceManifest: "instance.json",
		EndpointName: "endpoint", EndpointReplicas: 1,
		UpgradeImage: "runtime:candidate", RollbackImage: "runtime:previous",
		Journeys: []string{"plugin-runtime-upgrade-rollback"},
	}
	if err := base.validate(); err != nil {
		t.Fatalf("explicit runtime-upgrade configuration failed: %v", err)
	}

	for name, mutate := range map[string]func(*config){
		"missing candidate": func(c *config) { c.UpgradeImage = "" },
		"missing rollback": func(c *config) {
			c.RollbackImage = ""
			c.PreviousRuntimeImage = ""
		},
		"same image": func(c *config) { c.RollbackImage = c.UpgradeImage },
		"conflicting aliases": func(c *config) {
			c.PreviousRuntimeImage = "runtime:another"
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := base
			mutate(&cfg)
			if err := cfg.validate(); err == nil {
				t.Fatal("invalid runtime-upgrade configuration passed")
			}
		})
	}
}

func TestPreviousRuntimeImageAliasIsAccepted(t *testing.T) {
	cfg := config{
		EverestURL: "http://everest", PluginURL: "http://plugin",
		Cluster: "cluster", Namespace: "namespace", Instance: "instance",
		Subject: "subject", InstanceManifest: "instance.json",
		EndpointName: "endpoint", EndpointReplicas: 1,
		UpgradeImage: "runtime:candidate", PreviousRuntimeImage: "runtime:previous",
		Journeys: []string{"plugin-runtime-upgrade-rollback"},
	}
	if err := cfg.validate(); err != nil {
		t.Fatalf("previousRuntimeImage alias failed: %v", err)
	}
}

func TestReleaseEvidenceRequiresEveryJourney(t *testing.T) {
	original := []string{
		"create-and-grant",
		"external-python-client",
		"postgres-wire-client",
		"scale-to-zero-activation",
		"legacy-object-upgrade",
		"read-scaling",
		"quota-rejection-retry",
		"imports-and-export",
		"query-cancellation",
		"job-restart-idempotency",
		"writer-crash-recovery",
		"credential-rotation",
		"endpoint-upgrade-controller-restart",
		"backup-pitr-restore",
		"inventory-freshness",
		"maintenance-safety",
	}
	for _, journey := range original {
		found := false
		for _, releaseJourney := range releaseJourneys {
			found = found || releaseJourney == journey
		}
		if !found {
			t.Fatalf("release evidence dropped original journey %q", journey)
		}
	}
	if len(releaseJourneys) != 17 {
		t.Fatalf("release journey count = %d, want 17", len(releaseJourneys))
	}
	complete := report{Passed: true}
	for _, journey := range releaseJourneys {
		complete.Checks = append(complete.Checks, checkEvidence{Journey: journey})
	}
	if err := validateEvidence(complete); err != nil {
		t.Fatalf("complete evidence failed: %v", err)
	}
	complete.Checks = complete.Checks[:len(complete.Checks)-1]
	err := validateEvidence(complete)
	if err == nil || !strings.Contains(err.Error(), "maintenance-safety") {
		t.Fatalf("incomplete evidence error = %v", err)
	}
}

func TestSafeEvidenceRedactsIdentifiersAndPayloads(t *testing.T) {
	got := safeEvidence(map[string]any{
		"token": "credential-value", "responseBody": "secret-data",
		"instance": "private-name", "readyReplicas": int64(3),
	})
	for _, key := range []string{"token", "responseBody", "instance"} {
		value, ok := got[key].(string)
		if !ok || len(value) < len("sha256:") || value[:7] != "sha256:" {
			t.Fatalf("%s was not redacted: %#v", key, got[key])
		}
		if got["readyReplicas"] != int64(3) {
			t.Fatalf("safe count changed: %#v", got)
		}
	}
}

func TestJSONAssertionsInspectBehavioralPayload(t *testing.T) {
	payload := []byte(`{"items":[{"metadata":{"name":"lake"},"status":{"phase":"Provisioned"}}]}`)
	if !jsonContainsValue(payload, "name", "lake") {
		t.Fatal("expected nested instance name")
	}
	if jsonContainsValue(payload, "phase", "Failed") {
		t.Fatal("unexpected terminal state match")
	}
	single := []byte(`{"status":{"phase":"Provisioned"}}`)
	if !jsonHasFields(single, map[string]any{"status": map[string]any{"phase": "Provisioned"}}) {
		t.Fatal("expected nested behavioral state to match")
	}
	if jsonHasFields(single, map[string]any{"status": map[string]any{"phase": "Failed"}}) {
		t.Fatal("different behavioral state must fail")
	}
}

func TestSameRowsDetectsDataDrift(t *testing.T) {
	expected := []map[string]any{{"answer": float64(42)}}
	matching, _ := json.Marshal(expected)
	var got []map[string]any
	_ = json.Unmarshal(matching, &got)
	if !sameRows(got, expected) {
		t.Fatal("equivalent query rows should match")
	}
	got[0]["answer"] = "42"
	if !sameRows(got, expected) {
		t.Fatal("safe serialized DuckDB numbers should match numeric expectations")
	}
	expected[0]["answer"] = float64(41)
	if sameRows(got, expected) {
		t.Fatal("changed query result must fail conformance")
	}
}

func TestPollReturnsTerminalError(t *testing.T) {
	want := errors.New("terminal failure")
	err := poll(context.Background(), time.Millisecond, func() (bool, error) {
		return true, want
	})
	if !errors.Is(err, want) {
		t.Fatalf("poll() = %v, want terminal error", err)
	}
}

func TestRowCountValueAcceptsSafeNumericEncoding(t *testing.T) {
	for _, value := range []any{float64(2), json.Number("2"), "2"} {
		got, err := rowCountValue([]map[string]any{{"n": value}})
		if err != nil || got != 2 {
			t.Fatalf("rowCountValue(%T) = %d, %v", value, got, err)
		}
	}

	if _, err := rowCountValue(nil); err == nil {
		t.Fatal("missing row count must fail")
	}
}

func TestControlledJobPodIgnoresPreservedPods(t *testing.T) {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "client", UID: types.UID("current"),
	}}
	controller := true
	pods := []corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: "old", OwnerReferences: []metav1.OwnerReference{{
			UID: types.UID("old"), Controller: &controller,
		}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "current", OwnerReferences: []metav1.OwnerReference{{
			UID: job.UID, Controller: &controller,
		}}}},
	}
	got := controlledJobPod(pods, job)
	if got == nil || got.Name != "current" {
		t.Fatalf("controlledJobPod() = %#v", got)
	}
}

func TestSameInstanceWriteStateIgnoresStatusReconcile(t *testing.T) {
	before := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"generation": int64(1), "resourceVersion": "10"},
		"spec":     map[string]any{"parameters": map[string]any{"retainData": true}},
		"status":   map[string]any{"phase": "Pending"},
	}}
	after := before.DeepCopy()
	after.SetResourceVersion("11")
	after.Object["status"] = map[string]any{"phase": "Provisioned"}
	if !sameInstanceWriteState(before, after) {
		t.Fatal("status-only reconcile must not make a dry-run look mutating")
	}
	_ = unstructured.SetNestedField(after.Object, false, "spec", "parameters", "retainData")
	if sameInstanceWriteState(before, after) {
		t.Fatal("spec change must fail dry-run")
	}
}

func TestRequestOperationRetriesPatchConflict(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts < 2 {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	r := &runner{
		cfg:  config{EverestURL: server.URL},
		http: server.Client(),
	}
	status, _, err := r.requestOperation(t.Context(), &apiOperation{
		Target: "everest", Method: http.MethodPatch, Path: "/instance",
		WantStatus: []int{http.StatusOK},
	}, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK || attempts != 2 {
		t.Fatalf("status = %d, attempts = %d", status, attempts)
	}
}
