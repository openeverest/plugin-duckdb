package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

func TestReconcileResolvesValidConnectionContract(t *testing.T) {
	endpoint, secret := testObjects()
	reconciler, kubeClient := testReconciler(t, endpoint, secret)

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: endpoint.Name, Namespace: endpoint.Namespace},
	})
	if err != nil {
		t.Fatal(err)
	}

	updated := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(context.Background(), types.NamespacedName{
		Name: endpoint.Name, Namespace: endpoint.Namespace,
	}, updated); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(updated.Status.Conditions, conditionTargetResolved)
	if condition == nil || condition.Status != metav1.ConditionTrue {
		t.Fatalf("target resolved condition = %#v", condition)
	}
	ready := meta.FindStatusCondition(updated.Status.Conditions, conditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "WorkloadReconciliationPending" {
		t.Fatalf("ready condition = %#v", ready)
	}
	if updated.Status.ResolvedTarget == nil || updated.Status.ResolvedTarget.Type != "duckdb" {
		t.Fatalf("resolved target = %#v", updated.Status.ResolvedTarget)
	}
}

func TestReconcileRejectsInvalidConnectionContract(t *testing.T) {
	endpoint, secret := testObjects()
	delete(secret.Data, "capabilities")
	reconciler, kubeClient := testReconciler(t, endpoint, secret)

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: endpoint.Name, Namespace: endpoint.Namespace},
	})
	if err != nil {
		t.Fatal(err)
	}

	updated := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(context.Background(), types.NamespacedName{
		Name: endpoint.Name, Namespace: endpoint.Namespace,
	}, updated); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(updated.Status.Conditions, conditionTargetResolved)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != reasonInvalidContract {
		t.Fatalf("target resolved condition = %#v", condition)
	}
	if updated.Status.ResolvedTarget != nil {
		t.Fatalf("resolved target should be nil, got %#v", updated.Status.ResolvedTarget)
	}
}

func TestReconcileRejectsUnsupportedAdapter(t *testing.T) {
	endpoint, secret := testObjects()
	endpoint.Spec.Target.Adapter = "unknown"
	reconciler, kubeClient := testReconciler(t, endpoint, secret)

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: endpoint.Name, Namespace: endpoint.Namespace},
	})
	if err != nil {
		t.Fatal(err)
	}

	updated := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(context.Background(), types.NamespacedName{
		Name: endpoint.Name, Namespace: endpoint.Namespace,
	}, updated); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(updated.Status.Conditions, conditionTargetResolved)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != reasonUnsupportedAdapter {
		t.Fatalf("target resolved condition = %#v", condition)
	}
}

func testReconciler(
	t *testing.T,
	objects ...runtime.Object,
) (*EndpointReconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := duckdbv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	builder := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&duckdbv1alpha1.DuckDBEndpoint{}).
		WithRuntimeObjects(objects...)
	kubeClient := builder.Build()
	return &EndpointReconciler{Client: kubeClient, Scheme: scheme}, kubeClient
}

func testObjects() (*duckdbv1alpha1.DuckDBEndpoint, *corev1.Secret) {
	endpoint := &duckdbv1alpha1.DuckDBEndpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "analytics",
			Namespace:  "data",
			Generation: 3,
		},
		Spec: duckdbv1alpha1.DuckDBEndpointSpec{
			Target: duckdbv1alpha1.TargetReference{
				Adapter: "generic",
				ConnectionSecretRef: corev1.LocalObjectReference{
					Name: "analytics-connection",
				},
			},
			AccessMode: duckdbv1alpha1.AccessModeReadOnly,
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "analytics-connection",
			Namespace: "data",
		},
		Data: map[string][]byte{
			"contractVersion": []byte("v1"),
			"targetType":      []byte("duckdb"),
			"duckdbVersion":   []byte("1.5.6"),
			"capabilities":    []byte("read"),
		},
	}
	return endpoint, secret
}
