package controller

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

func TestReconcileReadWriteEndpointOwnsTargetLeaseAndOneReplica(t *testing.T) {
	endpoint, secret := testObjects()
	endpoint.Spec.AccessMode = duckdbv1alpha1.AccessModeReadWrite
	secret.Data["capabilities"] = []byte("read,write")
	reconciler, kubeClient := testReconciler(t, endpoint, secret)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(endpoint)}

	reconcileTwice(t, reconciler, request)

	lease := &coordinationv1.Lease{}
	if err := kubeClient.Get(context.Background(), types.NamespacedName{
		Namespace: endpoint.Namespace,
		Name:      writerLeaseName(endpoint.Spec.Target.ConnectionSecretRef.Name),
	}, lease); err != nil {
		t.Fatal(err)
	}
	if lease.Spec.HolderIdentity == nil ||
		*lease.Spec.HolderIdentity != endpoint.Namespace+"/"+endpoint.Name {
		t.Fatalf("writer Lease holder = %#v", lease.Spec.HolderIdentity)
	}
	if !metav1.IsControlledBy(lease, endpoint) {
		t.Fatalf("writer Lease owner = %#v", lease.OwnerReferences)
	}

	deployment := &appsv1.Deployment{}
	if err := kubeClient.Get(context.Background(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 1 {
		t.Fatalf("writer replicas = %v", deployment.Spec.Replicas)
	}
	if deployment.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType ||
		deployment.Spec.Strategy.RollingUpdate != nil {
		t.Fatalf("writer rollout strategy = %#v", deployment.Spec.Strategy)
	}
	updated := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(context.Background(), request.NamespacedName, updated); err != nil {
		t.Fatal(err)
	}
	if !controllerutil.ContainsFinalizer(updated, writerFinalizer) {
		t.Fatalf("writer finalizers = %v", updated.Finalizers)
	}
}

func TestReconcileRejectsSecondWriterWithoutDisturbingFirst(t *testing.T) {
	first, secret := testObjects()
	first.Spec.AccessMode = duckdbv1alpha1.AccessModeReadWrite
	secret.Data["capabilities"] = []byte("read,write")
	second := first.DeepCopy()
	second.Name = "analytics-two"
	second.Generation = 1
	second.Finalizers = nil
	reconciler, kubeClient := testReconciler(t, first, second, secret)

	reconcileTwice(t, reconciler, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(first)})
	reconcileTwice(t, reconciler, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(second)})

	updated := &duckdbv1alpha1.DuckDBEndpoint{}
	secondKey := client.ObjectKeyFromObject(second)
	if err := kubeClient.Get(context.Background(), secondKey, updated); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(updated.Status.Conditions, conditionTargetResolved)
	if condition == nil ||
		condition.Status != metav1.ConditionFalse ||
		condition.Reason != reasonWriterLeaseHeld {
		t.Fatalf("second writer condition = %#v", condition)
	}
	if err := kubeClient.Get(context.Background(), deploymentKey(second), &appsv1.Deployment{}); err == nil {
		t.Fatal("second writer unexpectedly created a Deployment")
	}
	if err := kubeClient.Get(context.Background(), deploymentKey(first), &appsv1.Deployment{}); err != nil {
		t.Fatalf("first writer Deployment was disturbed: %v", err)
	}
}

func TestReconcileRejectsMultiReplicaWriter(t *testing.T) {
	endpoint, secret := testObjects()
	endpoint.Spec.AccessMode = duckdbv1alpha1.AccessModeReadWrite
	endpoint.Spec.Replicas = 2
	secret.Data["capabilities"] = []byte("read,write")
	reconciler, kubeClient := testReconciler(t, endpoint, secret)

	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKeyFromObject(endpoint),
	}); err != nil {
		t.Fatal(err)
	}
	updated := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(endpoint), updated); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(updated.Status.Conditions, conditionTargetResolved)
	if condition == nil ||
		condition.Reason != reasonInvalidWriterPolicy ||
		!strings.Contains(condition.Message, "exactly one replica") {
		t.Fatalf("writer policy condition = %#v", condition)
	}
	lease := &coordinationv1.Lease{}
	if err := kubeClient.Get(context.Background(), types.NamespacedName{
		Namespace: endpoint.Namespace,
		Name:      writerLeaseName(endpoint.Spec.Target.ConnectionSecretRef.Name),
	}, lease); err == nil {
		t.Fatal("multi-replica writer acquired a Lease")
	}
}

func TestReconcileRejectsAutoscaledWriter(t *testing.T) {
	endpoint, secret := testObjects()
	endpoint.Spec.AccessMode = duckdbv1alpha1.AccessModeReadWrite
	secret.Data["capabilities"] = []byte("read,write")
	enableAutoscaling(endpoint, 1, 4)
	reconciler, kubeClient := testReconciler(t, endpoint, secret)

	if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: client.ObjectKeyFromObject(endpoint),
	}); err != nil {
		t.Fatal(err)
	}
	updated := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(t.Context(), client.ObjectKeyFromObject(endpoint), updated); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(updated.Status.Conditions, conditionTargetResolved)
	if condition == nil || condition.Reason != reasonInvalidScalingPolicy ||
		!strings.Contains(condition.Message, "cannot autoscale") {
		t.Fatalf("writer scaling condition = %#v", condition)
	}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), &appsv1.Deployment{}); err == nil {
		t.Fatal("autoscaled writer unexpectedly created a Deployment")
	}
}

func TestReadOnlyEndpointDoesNotAcquireWriterLease(t *testing.T) {
	endpoint, secret := testObjects()
	reconciler, kubeClient := testReconciler(t, endpoint, secret)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(endpoint)}

	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	lease := &coordinationv1.Lease{}
	if err := kubeClient.Get(context.Background(), types.NamespacedName{
		Namespace: endpoint.Namespace,
		Name:      writerLeaseName(endpoint.Spec.Target.ConnectionSecretRef.Name),
	}, lease); err == nil {
		t.Fatal("read-only endpoint acquired a writer Lease")
	}
}

func TestWriterFailoverDrainsOldDeploymentBeforeReleasingLease(t *testing.T) {
	first, secret := testObjects()
	first.Spec.AccessMode = duckdbv1alpha1.AccessModeReadWrite
	secret.Data["capabilities"] = []byte("read,write")
	second := first.DeepCopy()
	second.Name = "analytics-two"
	second.Generation = 1
	second.Finalizers = nil
	reconciler, kubeClient := testReconciler(t, first, second, secret)

	firstKey := client.ObjectKeyFromObject(first)
	reconcileTwice(t, reconciler, ctrl.Request{NamespacedName: firstKey})
	secondRequest := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(second)}
	reconcileTwice(t, reconciler, secondRequest)

	if err := kubeClient.Delete(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: firstKey}); err != nil {
			t.Fatal(err)
		}
	}

	lease := &coordinationv1.Lease{}
	leaseKey := types.NamespacedName{
		Namespace: first.Namespace,
		Name:      writerLeaseName(first.Spec.Target.ConnectionSecretRef.Name),
	}
	if err := kubeClient.Get(context.Background(), leaseKey, lease); err == nil {
		t.Fatal("writer Lease was not released after drain")
	}
	if _, err := reconciler.Reconcile(context.Background(), secondRequest); err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Get(context.Background(), leaseKey, lease); err != nil {
		t.Fatal(err)
	}
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != "data/analytics-two" {
		t.Fatalf("failover Lease holder = %#v", lease.Spec.HolderIdentity)
	}
	if err := kubeClient.Get(context.Background(), deploymentKey(second), &appsv1.Deployment{}); err != nil {
		t.Fatal(err)
	}
}

func reconcileTwice(t *testing.T, reconciler *EndpointReconciler, request ctrl.Request) {
	t.Helper()
	for range 2 {
		if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
			t.Fatal(err)
		}
	}
}
