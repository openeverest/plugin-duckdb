package main

import (
	"encoding/json"
	"testing"
)

func TestAccessGrantNameMatchesBackendContract(t *testing.T) {
	if got, want := accessGrantName("analytics", "analyst@example.test"), "duckdb-access-5e871fd6d9b99db0"; got != want {
		t.Fatalf("accessGrantName() = %q, want %q", got, want)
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
	expected[0]["answer"] = float64(41)
	if sameRows(got, expected) {
		t.Fatal("changed query result must fail conformance")
	}
}
