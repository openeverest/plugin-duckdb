package controller

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

const (
	defaultMinReplicas                    int32 = 1
	defaultMaxReplicas                    int32 = 10
	defaultTargetCPUUtilizationPercentage int32 = 70
	defaultScaleDownStabilizationSeconds  int32 = 300
)

type scalingPolicy struct {
	MinReplicas                    int32
	MaxReplicas                    int32
	TargetCPUUtilizationPercentage int32
	ScaleDownStabilizationSeconds  int32
	ScaleToZero                    *scaleToZeroPolicy
}

type scaleToZeroPolicy struct {
	StartupTimeout    time.Duration
	IdleTimeout       time.Duration
	PollingInterval   time.Duration
	TargetConcurrency int32
}

func resolveScalingPolicy(endpoint *duckdbv1alpha1.DuckDBEndpoint) (*scalingPolicy, error) {
	spec := endpoint.Spec.Autoscaling
	if spec == nil {
		return nil, nil
	}
	if endpoint.Spec.AccessMode == duckdbv1alpha1.AccessModeReadWrite {
		return nil, fmt.Errorf("ReadWrite endpoints cannot autoscale and require exactly one replica")
	}
	policy := scalingPolicy{
		MinReplicas:                    spec.MinReplicas,
		MaxReplicas:                    spec.MaxReplicas,
		TargetCPUUtilizationPercentage: spec.TargetCPUUtilizationPercentage,
		ScaleDownStabilizationSeconds:  defaultScaleDownStabilizationSeconds,
	}
	if policy.MinReplicas == 0 {
		policy.MinReplicas = defaultMinReplicas
	}
	if policy.MaxReplicas == 0 {
		policy.MaxReplicas = defaultMaxReplicas
	}
	if policy.TargetCPUUtilizationPercentage == 0 {
		policy.TargetCPUUtilizationPercentage = defaultTargetCPUUtilizationPercentage
	}
	if spec.ScaleDownStabilizationSeconds != nil {
		policy.ScaleDownStabilizationSeconds = *spec.ScaleDownStabilizationSeconds
	}
	if policy.MinReplicas < 1 || policy.MinReplicas > 100 {
		return nil, fmt.Errorf("autoscaling minReplicas must be between 1 and 100")
	}
	if policy.MaxReplicas < 1 || policy.MaxReplicas > 100 {
		return nil, fmt.Errorf("autoscaling maxReplicas must be between 1 and 100")
	}
	if policy.MinReplicas > policy.MaxReplicas {
		return nil, fmt.Errorf(
			"autoscaling minReplicas %d must not exceed maxReplicas %d",
			policy.MinReplicas,
			policy.MaxReplicas,
		)
	}
	if policy.TargetCPUUtilizationPercentage < 1 ||
		policy.TargetCPUUtilizationPercentage > 100 {
		return nil, fmt.Errorf("autoscaling targetCPUUtilizationPercentage must be between 1 and 100")
	}
	if policy.ScaleDownStabilizationSeconds < 0 ||
		policy.ScaleDownStabilizationSeconds > 3600 {
		return nil, fmt.Errorf("autoscaling scaleDownStabilizationSeconds must be between 0 and 3600")
	}
	if spec.ScaleToZero != nil {
		policy.ScaleToZero = &scaleToZeroPolicy{
			StartupTimeout:    spec.ScaleToZero.StartupTimeout.Duration,
			IdleTimeout:       spec.ScaleToZero.IdleTimeout.Duration,
			PollingInterval:   spec.ScaleToZero.PollingInterval.Duration,
			TargetConcurrency: spec.ScaleToZero.TargetConcurrency,
		}
		if policy.ScaleToZero.StartupTimeout <= 0 {
			policy.ScaleToZero.StartupTimeout = 2 * time.Minute
		}
		if policy.ScaleToZero.IdleTimeout <= 0 {
			policy.ScaleToZero.IdleTimeout = 5 * time.Minute
		}
		if policy.ScaleToZero.PollingInterval <= 0 {
			policy.ScaleToZero.PollingInterval = time.Second
		}
		if policy.ScaleToZero.TargetConcurrency == 0 {
			policy.ScaleToZero.TargetConcurrency = 4
		}
		if policy.ScaleToZero.StartupTimeout > 15*time.Minute {
			return nil, fmt.Errorf("scale-to-zero startupTimeout must not exceed 15m")
		}
		if policy.ScaleToZero.IdleTimeout > 24*time.Hour {
			return nil, fmt.Errorf("scale-to-zero idleTimeout must not exceed 24h")
		}
		if policy.ScaleToZero.PollingInterval < 500*time.Millisecond ||
			policy.ScaleToZero.PollingInterval > 5*time.Minute {
			return nil, fmt.Errorf("scale-to-zero pollingInterval must be between 500ms and 5m")
		}
	} else {
		cpuRequest := endpoint.Spec.PodTemplate.Resources.Requests[corev1.ResourceCPU]
		if cpuRequest.Sign() <= 0 {
			return nil, fmt.Errorf("autoscaling requires a positive PodTemplate CPU request")
		}
	}
	return &policy, nil
}

func autoscalerName(endpointName string) string {
	return workloadName(endpointName)
}

func (r *EndpointReconciler) removeAutoscaler(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) error {
	hpa := &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{
			Name:      autoscalerName(endpoint.Name),
			Namespace: endpoint.Namespace,
		},
	}
	err := r.Get(ctx, client.ObjectKeyFromObject(hpa), hpa)
	switch {
	case apierrors.IsNotFound(err), isAutoscalerUnavailable(err):
		return nil
	case err != nil:
		return fmt.Errorf("get endpoint autoscaler %q: %w", hpa.Name, err)
	case !metav1.IsControlledBy(hpa, endpoint):
		return fmt.Errorf("refusing to delete autoscaler %q not owned by endpoint %q",
			hpa.Name, endpoint.Name)
	}
	if err := r.Delete(ctx, hpa); err != nil && !apierrors.IsNotFound(err) {
		if isAutoscalerUnavailable(err) {
			return nil
		}
		return fmt.Errorf("delete endpoint autoscaler %q: %w", hpa.Name, err)
	}
	return nil
}

func (r *EndpointReconciler) reconcileAutoscaler(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	deployment *appsv1.Deployment,
	policy *scalingPolicy,
) (*autoscalingv2.HorizontalPodAutoscaler, error) {
	hpa := &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{
			Name:      autoscalerName(endpoint.Name),
			Namespace: endpoint.Namespace,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, hpa, func() error {
		if err := r.claimOwnedObject(endpoint, hpa); err != nil {
			return err
		}
		hpa.Labels = mergeStringMap(hpa.Labels, map[string]string{
			endpointLabel:  workloadName(endpoint.Name),
			managedByLabel: managedByValue,
		})
		hpa.Spec.ScaleTargetRef = autoscalingv2.CrossVersionObjectReference{
			APIVersion: appsv1.SchemeGroupVersion.String(),
			Kind:       "Deployment",
			Name:       deployment.Name,
		}
		hpa.Spec.MinReplicas = int32Ptr(policy.MinReplicas)
		hpa.Spec.MaxReplicas = policy.MaxReplicas
		averageUtilization := policy.TargetCPUUtilizationPercentage
		hpa.Spec.Metrics = []autoscalingv2.MetricSpec{{
			Type: autoscalingv2.ResourceMetricSourceType,
			Resource: &autoscalingv2.ResourceMetricSource{
				Name: corev1.ResourceCPU,
				Target: autoscalingv2.MetricTarget{
					Type:               autoscalingv2.UtilizationMetricType,
					AverageUtilization: &averageUtilization,
				},
			},
		}}
		selectMax := autoscalingv2.MaxChangePolicySelect
		selectMin := autoscalingv2.MinChangePolicySelect
		stabilization := policy.ScaleDownStabilizationSeconds
		hpa.Spec.Behavior = &autoscalingv2.HorizontalPodAutoscalerBehavior{
			ScaleUp: &autoscalingv2.HPAScalingRules{
				SelectPolicy: &selectMax,
				Policies: []autoscalingv2.HPAScalingPolicy{
					{Type: autoscalingv2.PercentScalingPolicy, Value: 100, PeriodSeconds: 60},
					{Type: autoscalingv2.PodsScalingPolicy, Value: 4, PeriodSeconds: 60},
				},
			},
			ScaleDown: &autoscalingv2.HPAScalingRules{
				StabilizationWindowSeconds: &stabilization,
				SelectPolicy:               &selectMin,
				Policies: []autoscalingv2.HPAScalingPolicy{
					{Type: autoscalingv2.PodsScalingPolicy, Value: 1, PeriodSeconds: 60},
				},
			},
		}
		return nil
	})
	if err != nil {
		if isAutoscalerUnavailable(err) {
			return nil, err
		}
		return nil, fmt.Errorf("reconcile endpoint autoscaler %q: %w", hpa.Name, err)
	}
	return hpa, nil
}

func isAutoscalerUnavailable(err error) bool {
	return meta.IsNoMatchError(err) ||
		apiruntime.IsNotRegisteredError(err) ||
		apierrors.IsMethodNotSupported(err)
}

func setAutoscalingStatus(
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	deployment *appsv1.Deployment,
	hpa *autoscalingv2.HorizontalPodAutoscaler,
	available bool,
) (metav1.Condition, int32) {
	desired := desiredReplicas(endpoint)
	if deployment != nil && deployment.Spec.Replicas != nil {
		desired = *deployment.Spec.Replicas
	}
	condition := metav1.Condition{
		Type:               conditionScalingActive,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: endpoint.Generation,
		Reason:             reasonFixedReplicas,
		Message:            fmt.Sprintf("fixed read capacity is %d replica(s)", desired),
	}
	if endpoint.Spec.Autoscaling == nil {
		endpoint.Status.Autoscaling = nil
		endpoint.Status.Activation = nil
		return condition, desired
	}
	endpoint.Status.Activation = nil
	if !available || hpa == nil {
		endpoint.Status.Autoscaling = &duckdbv1alpha1.AutoscalingStatus{
			CurrentReplicas: deployment.Status.Replicas,
			DesiredReplicas: desired,
		}
		condition.Status = metav1.ConditionFalse
		condition.Reason = reasonAutoscalerUnavailable
		condition.Message = "autoscaling API is unavailable; retaining the deployment at its last replica target"
		return condition, desired
	}
	desired = hpa.Status.DesiredReplicas
	if desired == 0 {
		desired = deployment.Status.Replicas
	}
	if desired == 0 && deployment.Spec.Replicas != nil {
		desired = *deployment.Spec.Replicas
	}
	endpoint.Status.Autoscaling = &duckdbv1alpha1.AutoscalingStatus{
		CurrentReplicas: hpa.Status.CurrentReplicas,
		DesiredReplicas: desired,
		LastScaleTime:   hpa.Status.LastScaleTime,
	}
	condition.Status = metav1.ConditionUnknown
	condition.Reason = reasonAutoscalingPending
	condition.Message = "autoscaler is waiting for an initial metric observation"
	for i := range hpa.Status.Conditions {
		hpaCondition := hpa.Status.Conditions[i]
		switch hpaCondition.Type {
		case autoscalingv2.ScalingActive:
			if condition.Reason == reasonScalingBlocked {
				continue
			}
			if hpaCondition.Status == corev1.ConditionTrue {
				condition.Status = metav1.ConditionTrue
				condition.Reason = reasonAutoscalingActive
				condition.Message = fmt.Sprintf(
					"CPU autoscaling is active at %d desired replica(s)",
					desired,
				)
			} else {
				condition.Status = metav1.ConditionFalse
				condition.Reason = reasonMetricsUnavailable
				condition.Message = hpaCondition.Message
				if condition.Message == "" {
					condition.Message = "autoscaler cannot evaluate CPU metrics"
				}
			}
		case autoscalingv2.AbleToScale:
			if hpaCondition.Status == corev1.ConditionFalse {
				condition.Status = metav1.ConditionFalse
				condition.Reason = reasonScalingBlocked
				condition.Message = hpaCondition.Message
				if condition.Message == "" {
					condition.Message = "autoscaler cannot change the endpoint Deployment scale"
				}
			}
		case autoscalingv2.ScalingLimited:
			// A successful autoscaler can still be at a bound; leave ScalingActive
			// as the primary condition and include the bound in status.
		}
	}
	if condition.Status != metav1.ConditionFalse &&
		deployment.Spec.Replicas != nil &&
		deployment.Status.Replicas != *deployment.Spec.Replicas {
		condition.Status = metav1.ConditionFalse
		condition.Reason = reasonReplicaCountMismatch
		condition.Message = fmt.Sprintf(
			"Deployment has %d actual replicas for a desired target of %d",
			deployment.Status.Replicas,
			*deployment.Spec.Replicas,
		)
	} else if condition.Status != metav1.ConditionFalse &&
		deployment.Spec.Replicas != nil &&
		hpa.Status.DesiredReplicas != 0 &&
		hpa.Status.DesiredReplicas != *deployment.Spec.Replicas {
		condition.Status = metav1.ConditionFalse
		condition.Reason = reasonReplicaCountMismatch
		condition.Message = fmt.Sprintf(
			"HPA desires %d replicas but the Deployment scale target is %d",
			hpa.Status.DesiredReplicas,
			*deployment.Spec.Replicas,
		)
	}
	return condition, desired
}
