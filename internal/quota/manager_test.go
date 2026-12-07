package quota

import (
	"testing"
)

func TestManagerEnforcesEachScope(t *testing.T) {
	manager := NewManager()
	dimensions := []Dimension{
		{Scope: ScopeNamespace, Key: "analytics", Limits: Limits{MaxConcurrent: 2}},
		{Scope: ScopeIdentity, Key: "alice", Limits: Limits{MaxConcurrent: 1}},
	}
	first, err := manager.Acquire(dimensions)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Acquire(dimensions); err == nil {
		t.Fatal("identity overload was accepted")
	}
	first.Release()
	if second, err := manager.Acquire(dimensions); err != nil {
		t.Fatalf("quota was not released: %v", err)
	} else {
		second.Release()
	}
}

func TestManagerDoesNotLeakOrReleaseAnotherLease(t *testing.T) {
	manager := NewManager()
	dimensions := []Dimension{{
		Scope: ScopeEndpoint, Key: "one", Limits: Limits{MaxConcurrent: 1},
	}}
	lease, err := manager.Acquire(dimensions)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	lease.Release()
	second, err := manager.Acquire(dimensions)
	if err != nil {
		t.Fatal(err)
	}
	second.Release()
	if len(manager.active) != 0 {
		t.Fatalf("active buckets = %#v", manager.active)
	}
}
