package quota

import (
	"context"
	"sync"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testManager(t *testing.T) *KubernetesManager {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return NewKubernetesManager(fake.NewClientBuilder().WithScheme(scheme).Build(), "plugin")
}

func TestManagerIsSharedAcrossPodsAndRollout(t *testing.T) {
	managerA := testManager(t)
	managerB := NewKubernetesManager(managerA.client, managerA.namespace)
	dimensions := []Dimension{{
		Scope: ScopeIdentity, Key: "alice", Limits: Limits{
			MaxConcurrent: 1, Timeout: time.Minute,
		},
	}}
	first, err := managerA.Acquire(t.Context(), dimensions)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := managerB.Acquire(t.Context(), dimensions); err == nil {
		t.Fatal("second backend admitted an identity over quota")
	}
	// Simulate the first backend disappearing during a rollout. Stale
	// reservations expire before the replacement may take over.
	now := time.Now().Add(2 * time.Minute)
	managerB.SetClock(func() time.Time { return now })
	second, err := managerB.Acquire(t.Context(), dimensions)
	if err != nil {
		t.Fatalf("replacement did not take expired reservation: %v", err)
	}
	_ = second.Release(t.Context())
	_ = first.Release(t.Context())
}

func TestConcurrentManagersHaveOneWinner(t *testing.T) {
	managerA := testManager(t)
	managerB := NewKubernetesManager(managerA.client, managerA.namespace)
	dimensions := []Dimension{{
		Scope: ScopeEndpoint, Key: "team/analytics", Limits: Limits{
			MaxConcurrent: 1, Timeout: 30 * time.Second,
		},
	}}
	start := make(chan struct{})
	results := make(chan error, 2)
	leases := make(chan *Lease, 2)
	var wg sync.WaitGroup
	for _, manager := range []*KubernetesManager{managerA, managerB} {
		wg.Add(1)
		go func(manager *KubernetesManager) {
			defer wg.Done()
			<-start
			lease, err := manager.Acquire(context.Background(), dimensions)
			if err == nil {
				leases <- lease
			}
			results <- err
		}(manager)
	}
	close(start)
	wg.Wait()
	close(results)
	close(leases)
	for lease := range leases {
		_ = lease.Release(context.Background())
	}
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("successful admissions = %d", successes)
	}
}

func TestOwnershipSurvivesRestartAndExpires(t *testing.T) {
	managerA := testManager(t)
	managerA = NewTestKubernetesManager(managerA.client, managerA.namespace, 16)
	claimed, err := managerA.ClaimOwner(t.Context(), "team/endpoint/query-1", "alice", time.Minute)
	if err != nil || !claimed {
		t.Fatalf("initial claim = %v, %v", claimed, err)
	}
	managerB := NewTestKubernetesManager(managerA.client, managerA.namespace, 16)
	if claimed, err := managerB.ClaimOwner(
		t.Context(), "team/endpoint/query-1", "bob", time.Minute,
	); err != nil || claimed {
		t.Fatalf("cross-owner claim = %v, %v", claimed, err)
	}
	now := time.Now().Add(2 * time.Minute)
	managerB.SetClock(func() time.Time { return now })
	claimed, err = managerB.ClaimOwner(t.Context(), "team/endpoint/query-1", "bob", time.Minute)
	if err != nil || !claimed {
		t.Fatalf("expired owner claim = %v, %v", claimed, err)
	}
	owned, known, err := managerB.OwnerMatches(t.Context(), "team/endpoint/query-1", "bob")
	if err != nil || !known || !owned {
		t.Fatalf("durable owner lookup = %v, %v, %v", owned, known, err)
	}
}

func TestOwnershipStorageIsBoundedAndFailsClosed(t *testing.T) {
	base := testManager(t)
	manager := NewTestKubernetesManager(base.client, base.namespace, 1)
	if claimed, err := manager.ClaimOwner(
		t.Context(), "query-one", "alice", time.Minute,
	); err != nil || !claimed {
		t.Fatalf("first claim = %v, %v", claimed, err)
	}
	if _, err := manager.ClaimOwner(t.Context(), "query-two", "bob", time.Minute); err == nil {
		t.Fatal("bounded ownership storage accepted another active key")
	}
	leases := &coordinationv1.LeaseList{}
	if err := manager.client.List(t.Context(), leases); err != nil {
		t.Fatal(err)
	}
	if len(leases.Items) != 1 {
		t.Fatalf("ownership Lease count = %d", len(leases.Items))
	}
}

func TestConcurrentOwnerClaimsHaveOneWinner(t *testing.T) {
	base := testManager(t)
	managers := []*KubernetesManager{
		NewTestKubernetesManager(base.client, base.namespace, 16),
		NewTestKubernetesManager(base.client, base.namespace, 16),
	}
	start := make(chan struct{})
	results := make(chan bool, 2)
	for index, manager := range managers {
		go func(index int, manager *KubernetesManager) {
			<-start
			claimed, err := manager.ClaimOwner(
				context.Background(), "query-race",
				[]string{"alice", "bob"}[index], time.Minute,
			)
			if err != nil {
				results <- false
				return
			}
			results <- claimed
		}(index, manager)
	}
	close(start)
	claimed := 0
	for range 2 {
		if <-results {
			claimed++
		}
	}
	if claimed != 1 {
		t.Fatalf("owners = %d", claimed)
	}
}
