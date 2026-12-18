package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/connection"
	"github.com/openeverest/plugin-duckdb/internal/duckruntime"
)

const (
	conditionTargetResolved     = "TargetResolved"
	conditionReady              = "Ready"
	conditionScalingActive      = "ScalingActive"
	reasonResolved              = "Resolved"
	reasonInvalidContract       = "InvalidConnectionContract"
	reasonSecretNotFound        = "ConnectionSecretNotFound"
	reasonUnsupportedAdapter    = "UnsupportedAdapter"
	reasonUnsupportedRuntime    = "UnsupportedRuntime"
	reasonInvalidWriterPolicy   = "InvalidWriterPolicy"
	reasonInvalidScalingPolicy  = "InvalidScalingPolicy"
	reasonWriterLeaseHeld       = "WriterLeaseHeld"
	reasonWorkloadReady         = "WorkloadReady"
	reasonWorkloadProgressing   = "WorkloadProgressing"
	reasonFixedReplicas         = "FixedReplicas"
	reasonAutoscalingActive     = "AutoscalingActive"
	reasonAutoscalingPending    = "AutoscalingPending"
	reasonMetricsUnavailable    = "MetricsUnavailable"
	reasonAutoscalerUnavailable = "AutoscalerUnavailable"
	reasonScalingBlocked        = "ScalingBlocked"
	reasonReplicaCountMismatch  = "ReplicaCountMismatch"
	connectionSecretIndex       = ".spec.target.connectionSecretRef.name"
	postgresTLSSecretIndex      = ".spec.exposure.postgres.tlsSecretRef.name"
)

// EndpointReconciler reconciles endpoint-owned DuckDB compute workloads.
type EndpointReconciler struct {
	client.Client
	Scheme              *runtime.Scheme
	Recorder            record.EventRecorder
	DefaultRuntimeImage string
	Adapters            *connection.Registry
}

// +kubebuilder:rbac:groups=duckdb.openeverest.io,resources=duckdbendpoints,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=duckdb.openeverest.io,resources=duckdbendpoints/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=duckdb.openeverest.io,resources=duckdbendpoints/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=podmonitors,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete

func (r *EndpointReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	endpoint := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := r.Get(ctx, req.NamespacedName, endpoint); err != nil {
		if apierrors.IsNotFound(err) {
			clearEndpointReplicaMetrics(req.Namespace, req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	original := endpoint.DeepCopy()
	if !endpoint.DeletionTimestamp.IsZero() && controllerutil.ContainsFinalizer(endpoint, writerFinalizer) {
		waiting, err := r.drainWriterEndpoint(ctx, endpoint)
		if err != nil {
			return ctrl.Result{}, err
		}
		if waiting {
			return ctrl.Result{RequeueAfter: 3 * time.Second}, nil
		}
		return ctrl.Result{}, nil
	}

	adapters := r.Adapters
	if adapters == nil {
		adapters = connection.DefaultRegistry()
	}
	if !adapters.Has(endpoint.Spec.Target.Adapter) {
		adapter := endpoint.Spec.Target.Adapter
		if adapter == "" {
			adapter = connection.DefaultAdapter
		}
		message := fmt.Sprintf("adapter %q is not available", adapter)
		if err := r.rejectTargetChange(
			ctx, endpoint, original, reasonUnsupportedAdapter, message,
		); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.statusPatch(ctx, original, endpoint)
	}

	secretName := endpoint.Spec.Target.ConnectionSecretRef.Name
	secret := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Namespace: endpoint.Namespace, Name: secretName}, secret)
	if err != nil {
		if apierrors.IsNotFound(err) {
			message := fmt.Sprintf("connection Secret %q was not found", secretName)
			if err := r.rejectTargetChange(
				ctx, endpoint, original, reasonSecretNotFound, message,
			); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: 30 * time.Second}, r.statusPatch(ctx, original, endpoint)
		}
		return ctrl.Result{}, fmt.Errorf("get connection Secret %q: %w", secretName, err)
	}

	resolved, err := adapters.Resolve(endpoint.Spec.Target.Adapter, secret, endpoint)
	if err != nil {
		reason := reasonInvalidContract
		var unknownAdapter connection.UnknownAdapterError
		if errors.As(err, &unknownAdapter) {
			reason = reasonUnsupportedAdapter
		}
		if rejectErr := r.rejectTargetChange(
			ctx, endpoint, original, reason, err.Error(),
		); rejectErr != nil {
			return ctrl.Result{}, rejectErr
		}
		if r.Recorder != nil {
			r.Recorder.Event(endpoint, corev1.EventTypeWarning, reason, err.Error())
		}
		return ctrl.Result{}, r.statusPatch(ctx, original, endpoint)
	}

	scaling, err := resolveScalingPolicy(endpoint)
	if err != nil {
		if rejectErr := r.rejectTargetChange(
			ctx, endpoint, original, reasonInvalidScalingPolicy, err.Error(),
		); rejectErr != nil {
			return ctrl.Result{}, rejectErr
		}
		if r.Recorder != nil {
			r.Recorder.Event(endpoint, corev1.EventTypeWarning, reasonInvalidScalingPolicy, err.Error())
		}
		return ctrl.Result{}, r.statusPatch(ctx, original, endpoint)
	}

	writerFinalizerAdded, err := r.reconcileWriterPolicy(ctx, endpoint)
	if err != nil {
		reason := reasonInvalidWriterPolicy
		var conflict *writerLeaseConflict
		if errors.As(err, &conflict) {
			reason = reasonWriterLeaseHeld
		}
		if rejectErr := r.rejectTargetChange(
			ctx, endpoint, original, reason, err.Error(),
		); rejectErr != nil {
			return ctrl.Result{}, rejectErr
		}
		if r.Recorder != nil {
			r.Recorder.Event(endpoint, corev1.EventTypeWarning, reason, err.Error())
		}
		return ctrl.Result{}, r.statusPatch(ctx, original, endpoint)
	}
	if writerFinalizerAdded {
		return ctrl.Result{Requeue: true}, nil
	}

	runtimeConfig, err := duckruntime.Resolve(endpoint, resolved, r.DefaultRuntimeImage)
	if err != nil {
		if rejectErr := r.rejectTargetChange(
			ctx, endpoint, original, reasonUnsupportedRuntime, err.Error(),
		); rejectErr != nil {
			return ctrl.Result{}, rejectErr
		}
		if r.Recorder != nil {
			r.Recorder.Event(endpoint, corev1.EventTypeWarning, reasonUnsupportedRuntime, err.Error())
		}
		return ctrl.Result{}, r.statusPatch(ctx, original, endpoint)
	}

	if scaling == nil {
		if err := r.removeAutoscaler(ctx, endpoint); err != nil {
			return ctrl.Result{}, err
		}
	}
	if !activationEnabled(endpoint) {
		if err := r.removeScaleToZero(ctx, endpoint); err != nil {
			return ctrl.Result{}, err
		}
	} else if err := r.removeAutoscaler(ctx, endpoint); err != nil {
		return ctrl.Result{}, err
	}

	deployment, err := r.reconcileWorkloads(ctx, endpoint, runtimeConfig)
	if err != nil {
		return ctrl.Result{}, err
	}
	var hpa *autoscalingv2.HorizontalPodAutoscaler
	autoscalerAvailable := true
	activationAvailable := true
	gatewayReady, gatewayReplicas, err := r.activationGatewayReady(ctx, endpoint)
	if err != nil {
		return ctrl.Result{}, err
	}
	if activationEnabled(endpoint) {
		if gatewayReady {
			activationAvailable, err = r.reconcileScaleToZero(
				ctx, endpoint, deployment, scaling,
			)
			if err != nil {
				if !isAutoscalerUnavailable(err) {
					return ctrl.Result{}, err
				}
				activationAvailable = false
			}
			if !activationAvailable {
				if _, err := r.restoreWorkerCapacity(
					ctx, deployment, scaling.MinReplicas,
				); err != nil {
					return ctrl.Result{}, err
				}
			}
		}
	} else if scaling != nil {
		hpa, err = r.reconcileAutoscaler(ctx, endpoint, deployment, scaling)
		if err != nil {
			if !isAutoscalerUnavailable(err) {
				return ctrl.Result{}, err
			}
			autoscalerAvailable = false
		}
	}

	endpoint.Status.ObservedGeneration = endpoint.Generation
	endpoint.Status.ResolvedTarget = &duckdbv1alpha1.ResolvedTarget{
		Type:                  resolved.TargetType,
		DuckDBVersion:         resolved.DuckDBVersion,
		Capabilities:          resolved.Capabilities,
		Revision:              resolved.Revision,
		SecretResourceVersion: resolved.SecretResourceVersion,
	}
	meta.SetStatusCondition(&endpoint.Status.Conditions, metav1.Condition{
		Type:               conditionTargetResolved,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: endpoint.Generation,
		Reason:             reasonResolved,
		Message:            fmt.Sprintf("connection Secret %q satisfies the %s contract", secret.Name, resolved.ContractVersion),
	})
	endpoint.Status.Endpoint = endpointAddress(endpoint)
	endpoint.Status.PostgresEndpoint = postgresEndpointAddress(endpoint)
	if endpoint.Spec.Exposure.Postgres.Enabled {
		endpoint.Status.PostgresUsername = postgresUsername
	} else {
		endpoint.Status.PostgresUsername = ""
	}
	endpoint.Status.QuerySecretRef = &corev1.LocalObjectReference{
		Name: queryAuthSecretName(endpoint.Name),
	}
	endpoint.Status.ReadyReplicas = deployment.Status.ReadyReplicas
	maxJobs := endpoint.Spec.Quotas.MaxConcurrentJobs
	if maxJobs == 0 {
		maxJobs = 2
	}
	identity := endpoint.Spec.Quotas.Identity
	if identity.MaxConcurrent == 0 {
		identity.MaxConcurrent = 2
	}
	group := endpoint.Spec.Quotas.Group
	if group.MaxConcurrent == 0 {
		group.MaxConcurrent = 8
	}
	endpoint.Status.EffectiveQuotas = duckdbv1alpha1.EffectiveQuotas{
		Identity:          identity,
		Group:             group,
		MaxConcurrentJobs: maxJobs,
	}
	var scalingCondition metav1.Condition
	var autoscalingDesired int32
	if activationEnabled(endpoint) {
		scalingCondition, autoscalingDesired = setActivationStatus(
			endpoint,
			deployment,
			gatewayReady,
			gatewayReplicas,
			activationAvailable,
		)
	} else {
		scalingCondition, autoscalingDesired = setAutoscalingStatus(
			endpoint, deployment, hpa, autoscalerAvailable,
		)
	}
	endpoint.Status.DesiredReplicas = autoscalingDesired
	previousScaling := meta.FindStatusCondition(original.Status.Conditions, conditionScalingActive)
	meta.SetStatusCondition(&endpoint.Status.Conditions, scalingCondition)
	if r.Recorder != nil && conditionChanged(previousScaling, &scalingCondition) {
		eventType := corev1.EventTypeNormal
		if scalingCondition.Status == metav1.ConditionFalse {
			eventType = corev1.EventTypeWarning
		}
		r.Recorder.Event(endpoint, eventType, scalingCondition.Reason, scalingCondition.Message)
	}
	rolloutObserved := deployment.Status.ObservedGeneration >= deployment.Generation
	readyTarget := autoscalingDesired
	if scaling != nil {
		readyTarget = scaling.MinReplicas
	}
	ready := rolloutObserved &&
		deployment.Status.UpdatedReplicas >= readyTarget &&
		deployment.Status.ReadyReplicas >= readyTarget
	if activationEnabled(endpoint) {
		ready = rolloutObserved && gatewayReady && activationAvailable
		readyTarget = 0
	}
	conditionStatus := metav1.ConditionFalse
	reason := reasonWorkloadProgressing
	message := fmt.Sprintf("%d/%d endpoint replicas are ready",
		deployment.Status.ReadyReplicas, readyTarget)
	if !rolloutObserved {
		message = fmt.Sprintf(
			"waiting for rollout generation %d; observed %d",
			deployment.Generation,
			deployment.Status.ObservedGeneration,
		)
	}
	if ready {
		removed, err := r.releaseObsoleteWriterLeases(ctx, endpoint)
		if err != nil {
			return ctrl.Result{}, err
		}
		if removed {
			return ctrl.Result{Requeue: true}, nil
		}
		conditionStatus = metav1.ConditionTrue
		reason = reasonWorkloadReady
		message = "endpoint workers are ready"
	}
	meta.SetStatusCondition(&endpoint.Status.Conditions, metav1.Condition{
		Type:               conditionReady,
		Status:             conditionStatus,
		ObservedGeneration: endpoint.Generation,
		Reason:             reason,
		Message:            message,
	})
	logger.Info(
		"reconciled DuckDB endpoint workload",
		"endpoint", req.NamespacedName,
		"targetType", resolved.TargetType,
		"desiredReplicas", autoscalingDesired,
		"readyReplicas", deployment.Status.ReadyReplicas,
	)
	observeEndpointReplicas(endpoint)
	result := ctrl.Result{}
	if !ready {
		result.RequeueAfter = 5 * time.Second
	} else if scaling != nil {
		result.RequeueAfter = 15 * time.Second
	} else {
		// Refresh externally resolved egress CIDRs for stable endpoints without
		// coupling policy changes to a user mutation.
		result.RequeueAfter = 5 * time.Minute
	}
	return result, r.statusPatch(ctx, original, endpoint)
}

func (r *EndpointReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&duckdbv1alpha1.DuckDBEndpoint{},
		connectionSecretIndex,
		func(object client.Object) []string {
			endpoint, ok := object.(*duckdbv1alpha1.DuckDBEndpoint)
			if !ok || endpoint.Spec.Target.ConnectionSecretRef.Name == "" {
				return nil
			}
			return []string{endpoint.Spec.Target.ConnectionSecretRef.Name}
		},
	); err != nil {
		return fmt.Errorf("index connection Secret references: %w", err)
	}
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&duckdbv1alpha1.DuckDBEndpoint{},
		postgresTLSSecretIndex,
		func(object client.Object) []string {
			endpoint, ok := object.(*duckdbv1alpha1.DuckDBEndpoint)
			if !ok ||
				!endpoint.Spec.Exposure.Postgres.Enabled ||
				endpoint.Spec.Exposure.Postgres.TLSSecretRef == nil {
				return nil
			}
			return []string{endpoint.Spec.Exposure.Postgres.TLSSecretRef.Name}
		},
	); err != nil {
		return fmt.Errorf("index PostgreSQL TLS Secret references: %w", err)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&duckdbv1alpha1.DuckDBEndpoint{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Watches(
			&coordinationv1.Lease{},
			handler.EnqueueRequestsFromMapFunc(r.endpointsForWriterLease),
		).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.endpointsForSecret),
		).
		Complete(r)
}

func (r *EndpointReconciler) endpointsForSecret(ctx context.Context, object client.Object) []reconcile.Request {
	requests := make([]reconcile.Request, 0)
	if owner := metav1.GetControllerOf(object); owner != nil &&
		owner.APIVersion == duckdbv1alpha1.GroupVersion.String() &&
		owner.Kind == "DuckDBEndpoint" {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: object.GetNamespace(),
				Name:      owner.Name,
			},
		})
	}

	endpoints := &duckdbv1alpha1.DuckDBEndpointList{}
	if err := r.List(
		ctx,
		endpoints,
		client.InNamespace(object.GetNamespace()),
		client.MatchingFields{connectionSecretIndex: object.GetName()},
	); err != nil {
		log.FromContext(ctx).Error(err, "list endpoints for connection Secret")
		return requests
	}
	for i := range endpoints.Items {
		request := reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&endpoints.Items[i]),
		}
		found := false
		for _, existing := range requests {
			if existing == request {
				found = true
				break
			}
		}
		if !found {
			requests = append(requests, request)
		}
	}
	tlsEndpoints := &duckdbv1alpha1.DuckDBEndpointList{}
	if err := r.List(
		ctx,
		tlsEndpoints,
		client.InNamespace(object.GetNamespace()),
		client.MatchingFields{postgresTLSSecretIndex: object.GetName()},
	); err != nil {
		log.FromContext(ctx).Error(err, "list endpoints for PostgreSQL TLS Secret")
		return requests
	}
	for i := range tlsEndpoints.Items {
		request := reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&tlsEndpoints.Items[i]),
		}
		found := false
		for _, existing := range requests {
			if existing == request {
				found = true
				break
			}
		}
		if !found {
			requests = append(requests, request)
		}
	}
	return requests
}

func (r *EndpointReconciler) endpointsForWriterLease(
	ctx context.Context,
	object client.Object,
) []reconcile.Request {
	requests := make([]reconcile.Request, 0)
	owner := metav1.GetControllerOf(object)
	if owner != nil &&
		owner.APIVersion == duckdbv1alpha1.GroupVersion.String() &&
		owner.Kind == "DuckDBEndpoint" {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: object.GetNamespace(),
				Name:      owner.Name,
			},
		})
	}
	target := object.GetLabels()[writerLeaseLabelTarget]
	if target == "" {
		return requests
	}
	endpoints := &duckdbv1alpha1.DuckDBEndpointList{}
	if err := r.List(
		ctx,
		endpoints,
		client.InNamespace(object.GetNamespace()),
		client.MatchingFields{connectionSecretIndex: target},
	); err != nil {
		log.FromContext(ctx).Error(err, "list endpoints for writer Lease")
		return requests
	}
	for i := range endpoints.Items {
		request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&endpoints.Items[i])}
		found := false
		for _, existing := range requests {
			if existing == request {
				found = true
				break
			}
		}
		if !found {
			requests = append(requests, request)
		}
	}
	return requests
}

func (r *EndpointReconciler) recordFailure(endpoint *duckdbv1alpha1.DuckDBEndpoint, reason, message string) {
	endpoint.Status.ObservedGeneration = endpoint.Generation
	endpoint.Status.ResolvedTarget = nil
	endpoint.Status.Endpoint = ""
	endpoint.Status.PostgresEndpoint = ""
	endpoint.Status.PostgresUsername = ""
	endpoint.Status.QuerySecretRef = nil
	endpoint.Status.ReadyReplicas = 0
	endpoint.Status.DesiredReplicas = 0
	endpoint.Status.Autoscaling = nil
	endpoint.Status.Activation = nil
	observeEndpointReplicas(endpoint)
	meta.SetStatusCondition(&endpoint.Status.Conditions, metav1.Condition{
		Type:               conditionTargetResolved,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: endpoint.Generation,
		Reason:             reason,
		Message:            message,
	})
	meta.SetStatusCondition(&endpoint.Status.Conditions, metav1.Condition{
		Type:               conditionReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: endpoint.Generation,
		Reason:             reason,
		Message:            message,
	})
}

func (r *EndpointReconciler) rejectTargetChange(
	ctx context.Context,
	endpoint, original *duckdbv1alpha1.DuckDBEndpoint,
	reason, message string,
) error {
	if original.Status.ResolvedTarget == nil {
		r.recordFailure(endpoint, reason, message)
		return r.deleteManagedWorkloads(ctx, endpoint)
	}
	endpoint.Status.ObservedGeneration = endpoint.Generation
	endpoint.Status.ResolvedTarget = original.Status.ResolvedTarget.DeepCopy()
	endpoint.Status.Endpoint = original.Status.Endpoint
	endpoint.Status.PostgresEndpoint = original.Status.PostgresEndpoint
	endpoint.Status.PostgresUsername = original.Status.PostgresUsername
	if original.Status.Activation != nil {
		activation := *original.Status.Activation
		endpoint.Status.Activation = &activation
	}
	if original.Status.QuerySecretRef != nil {
		ref := *original.Status.QuerySecretRef
		endpoint.Status.QuerySecretRef = &ref
	}
	endpoint.Status.ReadyReplicas = original.Status.ReadyReplicas
	meta.SetStatusCondition(&endpoint.Status.Conditions, metav1.Condition{
		Type:               conditionTargetResolved,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: endpoint.Generation,
		Reason:             reason,
		Message:            message + "; retaining the last-known-good workload",
	})
	meta.SetStatusCondition(&endpoint.Status.Conditions, metav1.Condition{
		Type:               conditionReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: endpoint.Generation,
		Reason:             reason,
		Message:            "last-known-good endpoint retained; target update was rejected",
	})
	return nil
}

func (r *EndpointReconciler) statusPatch(
	ctx context.Context,
	original *duckdbv1alpha1.DuckDBEndpoint,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) error {
	patch := client.MergeFrom(original)
	return r.Status().Patch(ctx, endpoint, patch)
}

func conditionChanged(previous, current *metav1.Condition) bool {
	if previous == nil {
		return true
	}
	return previous.Status != current.Status ||
		previous.Reason != current.Reason ||
		previous.Message != current.Message
}
