package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/duckruntime"
)

const (
	activationContainerName  = "activation-gateway"
	activationLabel          = "duckdb.openeverest.io/activation"
	activationTLSAnnotation  = "duckdb.openeverest.io/activation-tls-revision"
	activationAuthAnnotation = "duckdb.openeverest.io/activation-auth-revision"
)

// +kubebuilder:rbac:groups=keda.sh,resources=scaledobjects,verbs=get;list;watch;create;update;patch;delete

var kedaScaledObjectGVK = schema.GroupVersionKind{
	Group: "keda.sh", Version: "v1alpha1", Kind: "ScaledObject",
}

func activationEnabled(endpoint *duckdbv1alpha1.DuckDBEndpoint) bool {
	return endpoint.Spec.Autoscaling != nil &&
		endpoint.Spec.Autoscaling.ScaleToZero != nil
}

func activationDeploymentName(endpointName string) string {
	return suffixedWorkloadName(workloadName(endpointName), "-activation")
}

func workerServiceName(endpointName string) string {
	return suffixedWorkloadName(workloadName(endpointName), "-workers")
}

func suffixedWorkloadName(base, suffix string) string {
	if len(base)+len(suffix) <= 63 {
		return base + suffix
	}
	sum := sha256.Sum256([]byte(base))
	hash := hex.EncodeToString(sum[:])[:8]
	return strings.TrimRight(base[:63-len(suffix)-1-len(hash)], "-") +
		"-" + hash + suffix
}

func (r *EndpointReconciler) reconcileActivationGateway(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	runtime duckruntime.Config,
	policy *scalingPolicy,
	authSecretName string,
	postgresTLSRevision string,
	httpPort, postgresPort int32,
) (*appsv1.Deployment, error) {
	name := activationDeploymentName(endpoint.Name)
	labels := map[string]string{
		activationLabel: name,
		managedByLabel:  managedByValue,
	}
	authSecret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{
		Namespace: endpoint.Namespace,
		Name:      authSecretName,
	}, authSecret); err != nil {
		return nil, fmt.Errorf("get endpoint activation Secret %q: %w", authSecretName, err)
	}

	args := []string{
		"--target-url=http://" + workerServiceName(endpoint.Name) + "." + endpoint.Namespace +
			".svc:" + strconv.FormatInt(int64(httpPort), 10),
		"--listen-address=:" + strconv.FormatInt(int64(httpPort), 10),
		"--startup-timeout=" + policy.ScaleToZero.StartupTimeout.String(),
		"--poll-interval=250ms",
	}
	ports := []corev1.ContainerPort{{
		Name: "http", ContainerPort: httpPort,
	}}
	mounts := []corev1.VolumeMount{{
		Name: "auth", MountPath: authMountPath, ReadOnly: true,
	}}
	volumes := []corev1.Volume{{
		Name: "auth",
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: authSecretName,
				Items: []corev1.KeyToPath{{
					Key:  authTokenKey,
					Path: authTokenKey,
					Mode: int32Ptr(0o444),
				}},
			},
		},
	}}
	if endpoint.Spec.Exposure.Postgres.Enabled {
		args = append(args,
			"--postgres-listen-address=:"+strconv.FormatInt(int64(postgresPort), 10),
			"--postgres-username="+postgresUsername,
		)
		ports = append(ports, corev1.ContainerPort{
			Name: "postgres", ContainerPort: postgresPort,
		})
		if endpoint.Spec.Exposure.Postgres.TLSSecretRef != nil {
			args = append(args,
				"--postgres-tls-cert-file="+postgresTLSMountPath+"/tls.crt",
				"--postgres-tls-key-file="+postgresTLSMountPath+"/tls.key",
			)
			mounts = append(mounts, corev1.VolumeMount{
				Name: "postgres-tls", MountPath: postgresTLSMountPath, ReadOnly: true,
			})
			volumes = append(volumes, corev1.Volume{
				Name: "postgres-tls",
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: endpoint.Spec.Exposure.Postgres.TLSSecretRef.Name,
					},
				},
			})
		}
	}

	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: endpoint.Namespace,
	}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, deployment, func() error {
		if err := r.claimOwnedObject(endpoint, deployment); err != nil {
			return err
		}
		replicas := int32(1)
		deployment.Labels = labels
		deployment.Spec.Replicas = &replicas
		deployment.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}
		deployment.Spec.Template.ObjectMeta.Labels = labels
		deployment.Spec.Template.Annotations = mergeStringMap(
			deployment.Spec.Template.Annotations,
			map[string]string{
				activationAuthAnnotation: authSecret.ResourceVersion,
			},
		)
		if postgresTLSRevision == "" {
			delete(deployment.Spec.Template.Annotations, activationTLSAnnotation)
		} else {
			deployment.Spec.Template.Annotations[activationTLSAnnotation] = postgresTLSRevision
		}
		deployment.Spec.Template.Spec.ServiceAccountName = endpoint.Spec.PodTemplate.ServiceAccountName
		// Nothing here reads service-link variables; they would only leak
		// every Service of the namespace into the environment.
		deployment.Spec.Template.Spec.EnableServiceLinks = boolPtr(false)
		deployment.Spec.Template.Spec.NodeSelector = endpoint.Spec.PodTemplate.NodeSelector
		deployment.Spec.Template.Spec.Tolerations = endpoint.Spec.PodTemplate.Tolerations
		deployment.Spec.Template.Spec.SecurityContext = &corev1.PodSecurityContext{
			RunAsNonRoot:   boolPtr(true),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		}
		deployment.Spec.Template.Spec.Containers = []corev1.Container{{
			Name:            activationContainerName,
			Image:           runtime.Image,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Command:         []string{"/activation-gateway"},
			Args:            args,
			Env: []corev1.EnvVar{{
				Name:  "DUCKDB_AUTH_TOKEN_FILE",
				Value: authMountPath + "/" + authTokenKey,
			}},
			Ports:          ports,
			Resources:      activationResources(),
			ReadinessProbe: probe(corev1.URISchemeHTTP, "/readyz", "http"),
			LivenessProbe:  probe(corev1.URISchemeHTTP, "/healthz", "http"),
			VolumeMounts:   mounts,
			SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: boolPtr(false),
				Capabilities: &corev1.Capabilities{
					Drop: []corev1.Capability{"ALL"},
				},
				ReadOnlyRootFilesystem: boolPtr(true),
			},
		}}
		deployment.Spec.Template.Spec.Volumes = volumes
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reconcile activation gateway %q: %w", name, err)
	}
	return deployment, nil
}

func (r *EndpointReconciler) reconcileScaleToZero(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	workerDeployment *appsv1.Deployment,
	policy *scalingPolicy,
) (bool, error) {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(kedaScaledObjectGVK)
	object.SetName(autoscalerName(endpoint.Name))
	object.SetNamespace(endpoint.Namespace)
	created, err := controllerutil.CreateOrUpdate(ctx, r.Client, object, func() error {
		if err := r.claimOwnedObject(endpoint, object); err != nil {
			return err
		}
		spec := map[string]any{
			"scaleTargetRef": map[string]any{
				"apiVersion": appsv1.SchemeGroupVersion.String(),
				"kind":       "Deployment",
				"name":       workerDeployment.Name,
			},
			"pollingInterval": durationSeconds(policy.ScaleToZero.PollingInterval),
			"cooldownPeriod":  durationSeconds(policy.ScaleToZero.IdleTimeout),
			"minReplicaCount": int64(0),
			"maxReplicaCount": int64(policy.MaxReplicas),
			"triggers": []any{map[string]any{
				"type": "metrics-api",
				"metadata": map[string]any{
					"format":                "json",
					"url":                   activationMetricsURL(endpoint),
					"valueLocation":         "demand",
					"targetValue":           strconv.FormatInt(int64(policy.ScaleToZero.TargetConcurrency), 10),
					"activationTargetValue": "0",
				},
			}},
		}
		object.Object["spec"] = spec
		return nil
	})
	if err != nil {
		return false, err
	}
	_ = created
	return true, nil
}

func durationSeconds(value time.Duration) int64 {
	seconds := int64((value + time.Second - 1) / time.Second)
	if seconds < 1 {
		return 1
	}
	return seconds
}

func activationMetricsURL(endpoint *duckdbv1alpha1.DuckDBEndpoint) string {
	port := endpoint.Spec.Exposure.Port
	if port == 0 {
		port = 8080
	}
	return fmt.Sprintf(
		"http://%s.%s.svc:%d/activation/metrics",
		workloadName(endpoint.Name),
		endpoint.Namespace,
		port,
	)
}

func (r *EndpointReconciler) activationGatewayReady(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) (bool, int32, error) {
	deployment := &appsv1.Deployment{}
	err := r.Get(ctx, types.NamespacedName{
		Namespace: endpoint.Namespace,
		Name:      activationDeploymentName(endpoint.Name),
	}, deployment)
	if err != nil {
		return false, 0, client.IgnoreNotFound(err)
	}
	ready := deployment.Status.ObservedGeneration >= deployment.Generation &&
		deployment.Status.ReadyReplicas >= 1
	return ready, deployment.Status.ReadyReplicas, nil
}

func (r *EndpointReconciler) restoreWorkerCapacity(
	ctx context.Context,
	deployment *appsv1.Deployment,
	replicas int32,
) (bool, error) {
	if replicas < 1 {
		replicas = 1
	}
	if deployment.Spec.Replicas != nil && *deployment.Spec.Replicas >= replicas {
		return false, nil
	}
	base := deployment.DeepCopy()
	deployment.Spec.Replicas = int32Ptr(replicas)
	if err := r.Patch(ctx, deployment, client.MergeFrom(base)); err != nil {
		return false, fmt.Errorf("restore worker Deployment capacity: %w", err)
	}
	return true, nil
}

func setActivationStatus(
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	deployment *appsv1.Deployment,
	gatewayReady bool,
	gatewayReplicas int32,
	available bool,
) (metav1.Condition, int32) {
	desired := desiredReplicas(endpoint)
	if deployment != nil && deployment.Spec.Replicas != nil {
		desired = *deployment.Spec.Replicas
	}
	status := &duckdbv1alpha1.ActivationStatus{
		GatewayReadyReplicas: gatewayReplicas,
		WorkerReplicas:       deployment.Status.Replicas,
		State:                "Starting",
	}
	endpoint.Status.Activation = status
	endpoint.Status.Autoscaling = &duckdbv1alpha1.AutoscalingStatus{
		CurrentReplicas: deployment.Status.Replicas,
		DesiredReplicas: desired,
	}
	condition := metav1.Condition{
		Type:               conditionScalingActive,
		ObservedGeneration: endpoint.Generation,
		Status:             metav1.ConditionFalse,
		Reason:             reasonAutoscalingPending,
		Message:            "activation gateway is starting",
	}
	if !available {
		status.State = "Unavailable"
		condition.Reason = reasonAutoscalerUnavailable
		condition.Message = "KEDA activation scaling is unavailable; retaining worker capacity"
		return condition, desired
	}
	if !gatewayReady {
		return condition, desired
	}
	condition.Status = metav1.ConditionTrue
	condition.Reason = reasonAutoscalingActive
	switch {
	case deployment.Status.ReadyReplicas > 0:
		status.State = "Ready"
		condition.Message = fmt.Sprintf(
			"activation gateway is ready with %d active worker(s)",
			deployment.Status.ReadyReplicas,
		)
	default:
		status.State = "Sleeping"
		condition.Message = "activation gateway is ready and DuckDB workers are sleeping"
	}
	return condition, desired
}

func (r *EndpointReconciler) removeScaleToZero(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) error {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(kedaScaledObjectGVK)
	object.SetName(autoscalerName(endpoint.Name))
	object.SetNamespace(endpoint.Namespace)
	err := r.Get(ctx, client.ObjectKeyFromObject(object), object)
	switch {
	case apierrors.IsNotFound(err), isAutoscalerUnavailable(err):
		return nil
	case err != nil:
		return fmt.Errorf("get endpoint ScaledObject %q: %w", object.GetName(), err)
	case !metav1.IsControlledBy(object, endpoint):
		return fmt.Errorf(
			"refusing to delete ScaledObject %q not owned by endpoint %q",
			object.GetName(),
			endpoint.Name,
		)
	}
	if err := r.Delete(ctx, object); err != nil && !apierrors.IsNotFound(err) {
		if isAutoscalerUnavailable(err) {
			return nil
		}
		return fmt.Errorf("delete endpoint ScaledObject %q: %w", object.GetName(), err)
	}
	return nil
}

func (r *EndpointReconciler) removeActivationGateway(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) error {
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: activationDeploymentName(endpoint.Name), Namespace: endpoint.Namespace,
	}}
	if err := r.deleteOwnedEndpointObject(ctx, endpoint, deployment); err != nil {
		return err
	}
	return nil
}

func (r *EndpointReconciler) deleteOwnedEndpointObject(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	object client.Object,
) error {
	err := r.Get(ctx, client.ObjectKeyFromObject(object), object)
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("get owned object %T %q: %w", object, object.GetName(), err)
	case !metav1.IsControlledBy(object, endpoint):
		return fmt.Errorf(
			"refusing to delete %T %q not owned by endpoint %q",
			object,
			object.GetName(),
			endpoint.Name,
		)
	}
	if err := r.Delete(ctx, object); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete owned object %T %q: %w", object, object.GetName(), err)
	}
	return nil
}

func activationResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("25m"),
			corev1.ResourceMemory: resource.MustParse("32Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}
}
