package main

import (
	"net/http/httptest"
	"testing"
	"time"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/quota"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestGatewayQuotaEnforcesIdentityAndGroupConcurrency(t *testing.T) {
	server := &backendServer{
		quotas: gatewayQuotas{
			namespace: quota.Limits{MaxConcurrent: 10},
			instance:  quota.Limits{MaxConcurrent: 10},
			identity:  quota.Limits{MaxConcurrent: 1},
			group:     quota.Limits{MaxConcurrent: 1},
		},
		quotaManager: quota.NewManager(),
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
	lease.Release()
	if other, _, err := server.acquireQueryQuota(request, endpoint, instance,
		callerIdentity{Subject: "bob:login", Groups: []string{"operators"}}); err != nil {
		t.Fatal(err)
	} else {
		other.Release()
	}
}

func TestQueryOwnershipRejectsCrossIdentityAccess(t *testing.T) {
	server := &backendServer{queryOwners: make(map[string]queryOwnership)}
	if !server.claimQuery("analytics/reader/query-1", "sha256:alice") {
		t.Fatal("first owner was rejected")
	}
	if server.claimQuery("analytics/reader/query-1", "sha256:bob") {
		t.Fatal("a second identity claimed the same query id")
	}
	if !server.claimQuery("analytics/reader/query-1", "sha256:alice") {
		t.Fatal("the owner could not reuse the query id")
	}
}
