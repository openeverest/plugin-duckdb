package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/connection"
)

func TestEndpointNetworkPolicyNameIsDNSLabel(t *testing.T) {
	name := endpointNetworkPolicyName(strings.Repeat("endpoint-", 8))
	if len(name) > 63 {
		t.Fatalf("network policy name length = %d: %q", len(name), name)
	}
}

func TestEndpointEgressRulesDefaultDenyExternalTraffic(t *testing.T) {
	original := lookupNetworkHosts
	lookupNetworkHosts = func(_ context.Context, host string) ([]string, error) {
		return map[string][]string{
			"catalog.data.svc": {"10.128.0.20"},
			"s3.example.test":  {"203.0.113.8"},
		}[host], nil
	}
	t.Cleanup(func() { lookupNetworkHosts = original })

	rules, err := endpointEgressRules(t.Context(), []connection.NetworkTarget{
		{Host: "catalog.data.svc", Port: 5432},
		{Host: "s3.example.test", Port: 443},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 4 {
		t.Fatalf("egress rules = %d, want DNS, same namespace, and two targets", len(rules))
	}
	if len(rules[0].Ports) != 2 || rules[0].Ports[0].Port.IntVal != 53 {
		t.Fatalf("DNS rule = %#v", rules[0])
	}
	if len(rules[1].To) != 1 || rules[1].To[0].PodSelector == nil {
		t.Fatalf("same-namespace tenant rule = %#v", rules[1])
	}
	assertCIDR := func(rule networkingv1.NetworkPolicyEgressRule, cidr string, port int32) {
		t.Helper()
		if len(rule.To) != 1 || rule.To[0].IPBlock == nil ||
			rule.To[0].IPBlock.CIDR != cidr ||
			len(rule.Ports) != 1 || rule.Ports[0].Port.IntVal != port {
			t.Fatalf("target rule = %#v, want %s:%d", rule, cidr, port)
		}
	}
	assertCIDR(rules[2], "10.128.0.20/32", 5432)
	assertCIDR(rules[3], "203.0.113.8/32", 443)
}

func TestEndpointEgressRulesRejectUnresolvableTarget(t *testing.T) {
	original := lookupNetworkHosts
	lookupNetworkHosts = func(_ context.Context, _ string) ([]string, error) {
		return nil, context.DeadlineExceeded
	}
	t.Cleanup(func() { lookupNetworkHosts = original })

	_, err := endpointEgressRules(t.Context(), []connection.NetworkTarget{
		{Host: "missing.example.test", Port: 443},
	})
	if err == nil {
		t.Fatal("unresolvable egress target was accepted")
	}
}

func TestExternalEgressTargetsSkipSameNamespaceService(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "minio", Namespace: "data",
	}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(service).Build()
	reconciler := &EndpointReconciler{Client: kube, Scheme: scheme}
	endpoint := &duckdbv1alpha1.DuckDBEndpoint{ObjectMeta: metav1.ObjectMeta{
		Name: "analytics", Namespace: "data",
	}}
	targets, err := reconciler.externalEgressTargets(t.Context(), endpoint, []connection.NetworkTarget{
		{Host: "minio", Port: 9000},
		{Host: "s3.example.test", Port: 443},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].Host != "s3.example.test" {
		t.Fatalf("external targets = %#v", targets)
	}
}
