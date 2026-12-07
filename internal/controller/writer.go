package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

const (
	writerLeaseLabelTarget = "duckdb.openeverest.io/target-secret"
	writerLeaseLabelHolder = "duckdb.openeverest.io/endpoint"
	writerFinalizer        = "duckdb.openeverest.io/writer-drain"
)

type writerLeaseConflict struct {
	Holder string
}

func (e *writerLeaseConflict) Error() string {
	return fmt.Sprintf("target writer Lease is already held by %q", e.Holder)
}

func (r *EndpointReconciler) reconcileWriterPolicy(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) (bool, error) {
	if endpoint.Spec.AccessMode != duckdbv1alpha1.AccessModeReadWrite {
		return false, nil
	}
	replicas := desiredReplicas(endpoint)
	if replicas != 1 {
		return false, fmt.Errorf("ReadWrite endpoints require exactly one replica, got %d", replicas)
	}
	if !controllerutil.ContainsFinalizer(endpoint, writerFinalizer) {
		controllerutil.AddFinalizer(endpoint, writerFinalizer)
		if err := r.Update(ctx, endpoint); err != nil {
			return false, fmt.Errorf("add writer drain finalizer: %w", err)
		}
		return true, nil
	}

	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      writerLeaseName(endpoint.Spec.Target.ConnectionSecretRef.Name),
			Namespace: endpoint.Namespace,
		},
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(lease), lease); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return false, fmt.Errorf("get target writer Lease: %w", err)
		}
		if err := r.claimOwnedObject(endpoint, lease); err != nil {
			return false, err
		}
		setWriterLease(endpoint, lease)
		if err := r.Create(ctx, lease); err != nil {
			return false, fmt.Errorf("create target writer Lease: %w", err)
		}
		return false, nil
	}
	holder := ""
	if lease.Spec.HolderIdentity != nil {
		holder = *lease.Spec.HolderIdentity
	}
	expected := endpoint.Namespace + "/" + endpoint.Name
	if holder != expected || !metav1.IsControlledBy(lease, endpoint) {
		return false, &writerLeaseConflict{Holder: holder}
	}
	return false, nil
}

func setWriterLease(
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	lease *coordinationv1.Lease,
) {
	holder := endpoint.Namespace + "/" + endpoint.Name
	now := metav1.NowMicro()
	lease.Labels = mergeStringMap(lease.Labels, map[string]string{
		managedByLabel:         managedByValue,
		writerLeaseLabelTarget: endpoint.Spec.Target.ConnectionSecretRef.Name,
		writerLeaseLabelHolder: endpoint.Name,
	})
	lease.Spec.HolderIdentity = &holder
	lease.Spec.AcquireTime = &now
	lease.Spec.RenewTime = &now
}

func writerLeaseName(connectionSecret string) string {
	const prefix = "duckdb-writer-"
	sum := sha256.Sum256([]byte(connectionSecret))
	return prefix + hex.EncodeToString(sum[:])[:16]
}

func endpointDeployment(endpoint *duckdbv1alpha1.DuckDBEndpoint) *appsv1.Deployment {
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      workloadName(endpoint.Name),
		Namespace: endpoint.Namespace,
	}}
}

func (r *EndpointReconciler) releaseObsoleteWriterLeases(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) (bool, error) {
	if !controllerutil.ContainsFinalizer(endpoint, writerFinalizer) {
		return false, nil
	}
	current := ""
	if endpoint.Spec.AccessMode == duckdbv1alpha1.AccessModeReadWrite {
		current = writerLeaseName(endpoint.Spec.Target.ConnectionSecretRef.Name)
	}
	leases := &coordinationv1.LeaseList{}
	if err := r.List(
		ctx,
		leases,
		client.InNamespace(endpoint.Namespace),
		client.MatchingLabels{writerLeaseLabelHolder: endpoint.Name},
	); err != nil {
		return false, fmt.Errorf("list endpoint writer Leases: %w", err)
	}
	for i := range leases.Items {
		lease := &leases.Items[i]
		if lease.Name == current || !metav1.IsControlledBy(lease, endpoint) {
			continue
		}
		if err := r.Delete(ctx, lease); client.IgnoreNotFound(err) != nil {
			return false, fmt.Errorf("delete obsolete writer Lease %q: %w", lease.Name, err)
		}
	}
	if current != "" {
		return false, nil
	}
	controllerutil.RemoveFinalizer(endpoint, writerFinalizer)
	if err := r.Update(ctx, endpoint); err != nil {
		return false, fmt.Errorf("remove writer drain finalizer: %w", err)
	}
	return true, nil
}

func (r *EndpointReconciler) drainWriterEndpoint(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) (bool, error) {
	deployment := endpointDeployment(endpoint)
	err := r.Get(ctx, client.ObjectKeyFromObject(deployment), deployment)
	if err == nil && (deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 0) {
		zero := int32(0)
		deployment.Spec.Replicas = &zero
		if err := r.Update(ctx, deployment); err != nil {
			return false, fmt.Errorf("scale writer Deployment to zero: %w", err)
		}
		return true, nil
	}
	if err != nil && client.IgnoreNotFound(err) != nil {
		return false, fmt.Errorf("get writer Deployment: %w", err)
	}
	if err == nil &&
		(deployment.Status.Replicas != 0 || deployment.Status.ReadyReplicas != 0) {
		return true, nil
	}
	if err := r.releaseAllWriterLeases(ctx, endpoint); err != nil {
		return false, err
	}
	controllerutil.RemoveFinalizer(endpoint, writerFinalizer)
	if err := r.Update(ctx, endpoint); err != nil {
		return false, fmt.Errorf("remove writer drain finalizer: %w", err)
	}
	return true, nil
}

func (r *EndpointReconciler) releaseAllWriterLeases(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) error {
	leases := &coordinationv1.LeaseList{}
	if err := r.List(
		ctx,
		leases,
		client.InNamespace(endpoint.Namespace),
		client.MatchingLabels{writerLeaseLabelHolder: endpoint.Name},
	); err != nil {
		return fmt.Errorf("list writer Leases: %w", err)
	}
	for i := range leases.Items {
		lease := &leases.Items[i]
		if !metav1.IsControlledBy(lease, endpoint) {
			continue
		}
		if err := r.Delete(ctx, lease); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete writer Lease %q: %w", lease.Name, err)
		}
	}
	return nil
}
