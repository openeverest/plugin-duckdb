package main

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/quota"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestGatewayQuotaEnforcesIdentityAndGroupConcurrency(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	server := &backendServer{
		quotas: gatewayQuotas{
			namespace: quota.Limits{MaxConcurrent: 10},
			instance:  quota.Limits{MaxConcurrent: 10},
			identity:  quota.Limits{MaxConcurrent: 1},
			group:     quota.Limits{MaxConcurrent: 1},
		},
		quotaManager: quota.NewKubernetesManager(
			fake.NewClientBuilder().WithScheme(scheme).Build(), "plugin",
		),
	}

	endpoint := &duckdbv1alpha1.DuckDBEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: "analytics"},
		Spec: duckdbv1alpha1.DuckDBEndpointSpec{
			Query: duckdbv1alpha1.QueryLimits{
				Timeout:       metav1.Duration{Duration: 30 * time.Second},
				MaxResultRows: 100, MaxResultBytes: 4096, MaxConcurrent: 4,
			},
		},
	}
	instance := duckLakeInstance{Name: "lakehouse"}
	request := httptest.NewRequest("POST", "/api/query", nil)
	alice := callerIdentity{Subject: "alice:login", Groups: []string{"analysts"}}
	lease, _, err := server.acquireQueryQuota(request, endpoint, instance, alice)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := server.acquireQueryQuota(request, endpoint, instance,
		callerIdentity{Subject: "bob:login", Groups: []string{"analysts"}}); err == nil {
		t.Fatal("group overload was accepted")
	}
	_ = lease.Release(t.Context())
	if other, _, err := server.acquireQueryQuota(request, endpoint, instance,
		callerIdentity{Subject: "bob:login", Groups: []string{"operators"}}); err != nil {
		t.Fatal(err)
	} else {
		_ = other.Release(t.Context())
	}
}

func TestQueryOwnershipRejectsCrossIdentityAccess(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	server := &backendServer{quotaManager: quota.NewTestKubernetesManager(
		fake.NewClientBuilder().WithScheme(scheme).Build(), "plugin", 16,
	)}
	if claimed, err := server.quotaManager.ClaimOwner(
		t.Context(), "analytics/reader/query-1", "sha256:alice", time.Minute,
	); err != nil || !claimed {
		t.Fatalf("first owner = %v, %v", claimed, err)
	}
	if claimed, err := server.quotaManager.ClaimOwner(
		t.Context(), "analytics/reader/query-1", "sha256:bob", time.Minute,
	); err != nil || claimed {
		t.Fatal("a second identity claimed the same query id")
	}
	if owned, known, err := server.quotaManager.OwnerMatches(
		t.Context(), "analytics/reader/query-1", "sha256:alice",
	); err != nil || !known || !owned {
		t.Fatalf("owner lookup = %v, %v, %v", owned, known, err)
	}
}

func TestTwoBackendPodsShareAtomicAdmissionAfterRollout(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).Build()
	limits := gatewayQuotas{
		namespace: quota.Limits{MaxConcurrent: 2},
		instance:  quota.Limits{MaxConcurrent: 2},
		identity:  quota.Limits{MaxConcurrent: 1},
		group:     quota.Limits{MaxConcurrent: 2},
	}
	servers := []*backendServer{
		{quotas: limits, quotaManager: quota.NewKubernetesManager(kube, "plugin")},
		{quotas: limits, quotaManager: quota.NewKubernetesManager(kube, "plugin")},
	}
	endpoint := &duckdbv1alpha1.DuckDBEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: "analytics"},
		Spec: duckdbv1alpha1.DuckDBEndpointSpec{
			Query: duckdbv1alpha1.QueryLimits{
				Timeout:       metav1.Duration{Duration: 30 * time.Second},
				MaxResultRows: 100, MaxResultBytes: 4096, MaxConcurrent: 2,
			},
		},
	}
	request := httptest.NewRequest("POST", "/api/query", nil)
	instance := duckLakeInstance{Name: "lakehouse"}
	identity := callerIdentity{Subject: "alice:login", Groups: []string{"analysts"}}
	start := make(chan struct{})
	result := make(chan error, 2)
	leases := make(chan *quota.Lease, 2)
	var wg sync.WaitGroup
	for _, server := range servers {
		wg.Add(1)
		go func(server *backendServer) {
			defer wg.Done()
			<-start
			lease, _, err := server.acquireQueryQuota(
				request.WithContext(context.Background()), endpoint, instance, identity,
			)
			result <- err
			if err == nil {
				leases <- lease
			}
		}(server)
	}
	close(start)
	wg.Wait()
	close(result)
	close(leases)
	successes := 0
	for err := range result {
		if err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("admissions = %d", successes)
	}
	for lease := range leases {
		_ = lease.Release(context.Background())
	}
}
