package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/duckruntime"
)

const (
	runtimeContainerName = "runtime"
	connectionMountPath  = "/var/run/plugin-duckdb/connection"
	endpointLabel        = "duckdb.openeverest.io/endpoint"
	managedByLabel       = "app.kubernetes.io/managed-by"
	managedByValue       = "plugin-duckdb"
)

func (r *EndpointReconciler) reconcileWorkloads(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	runtime duckruntime.Config,
) (*appsv1.Deployment, error) {
	name := workloadName(endpoint.Name)
	labels := map[string]string{
		endpointLabel:  name,
		managedByLabel: managedByValue,
	}
	replicas := endpoint.Spec.Replicas
	if replicas == 0 {
		replicas = 1
	}
	port := endpoint.Spec.Exposure.Port
	if port == 0 {
		port = 8080
	}

	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: endpoint.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, deployment, func() error {
		if err := r.claimOwnedObject(endpoint, deployment); err != nil {
			return err
		}
		deployment.Labels = labels
		deployment.Spec.Replicas = &replicas
		deployment.Spec.Strategy.Type = appsv1.RollingUpdateDeploymentStrategyType
		deployment.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}
		deployment.Spec.Template.ObjectMeta.Labels = labels
		deployment.Spec.Template.Spec.ServiceAccountName = endpoint.Spec.PodTemplate.ServiceAccountName
		deployment.Spec.Template.Spec.NodeSelector = endpoint.Spec.PodTemplate.NodeSelector
		deployment.Spec.Template.Spec.Tolerations = endpoint.Spec.PodTemplate.Tolerations
		deployment.Spec.Template.Spec.SecurityContext = &corev1.PodSecurityContext{
			RunAsNonRoot:   boolPtr(true),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		}
		deployment.Spec.Template.Spec.Containers = []corev1.Container{{
			Name:            runtimeContainerName,
			Image:           runtime.Image,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Command:         []string{"/runtime"},
			Args: []string{
				"--listen-address=:" + strconv.FormatInt(int64(port), 10),
				"--duckdb-path=/duckdb",
			},
			Env: []corev1.EnvVar{
				{Name: "DUCKDB_VERSION", Value: runtime.Version},
				{Name: "DUCKDB_ENDPOINT_NAME", Value: endpoint.Name},
				{Name: "DUCKDB_ACCESS_MODE", Value: string(runtime.Access)},
				{Name: "DUCKDB_QUERY_TIMEOUT", Value: runtime.Timeout},
				{Name: "DUCKDB_MAX_RESULT_ROWS", Value: strconv.FormatInt(runtime.MaxRows, 10)},
				{Name: "DUCKDB_MAX_CONCURRENT", Value: strconv.FormatInt(int64(runtime.MaxQueries), 10)},
			},
			Ports: []corev1.ContainerPort{{
				Name:          "http",
				ContainerPort: port,
			}},
			ReadinessProbe: probe(corev1.URISchemeHTTP, "/readyz", "http"),
			LivenessProbe:  probe(corev1.URISchemeHTTP, "/healthz", "http"),
			Resources:      endpoint.Spec.PodTemplate.Resources,
			SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: boolPtr(false),
				Capabilities: &corev1.Capabilities{
					Drop: []corev1.Capability{"ALL"},
				},
				ReadOnlyRootFilesystem: boolPtr(true),
			},
			VolumeMounts: []corev1.VolumeMount{{
				Name:      "connection",
				MountPath: connectionMountPath,
				ReadOnly:  true,
			}},
		}}
		deployment.Spec.Template.Spec.Volumes = []corev1.Volume{{
			Name: "connection",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: endpoint.Spec.Target.ConnectionSecretRef.Name,
				},
			},
		}}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reconcile endpoint Deployment %q: %w", name, err)
	}

	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: endpoint.Namespace}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, service, func() error {
		if err := r.claimOwnedObject(endpoint, service); err != nil {
			return err
		}
		service.Labels = labels
		service.Spec.Selector = labels
		service.Spec.Type = corev1.ServiceTypeClusterIP
		service.Spec.Ports = []corev1.ServicePort{{
			Name:       "http",
			Port:       port,
			TargetPort: intstr.FromString("http"),
		}}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reconcile endpoint Service %q: %w", name, err)
	}

	return deployment, nil
}

func (r *EndpointReconciler) deleteManagedWorkloads(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) error {
	name := workloadName(endpoint.Name)
	objects := []client.Object{
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: endpoint.Namespace}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: endpoint.Namespace}},
	}
	for _, object := range objects {
		err := r.Get(ctx, client.ObjectKeyFromObject(object), object)
		switch {
		case apierrors.IsNotFound(err):
			continue
		case err != nil:
			return fmt.Errorf("get managed workload %T %q: %w", object, name, err)
		case !metav1.IsControlledBy(object, endpoint):
			return fmt.Errorf("refusing to delete %T %q not owned by endpoint %q", object, name, endpoint.Name)
		}
		if err := r.Delete(ctx, object); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete managed workload %T %q: %w", object, name, err)
		}
	}
	return nil
}

func (r *EndpointReconciler) claimOwnedObject(
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	object client.Object,
) error {
	if object.GetResourceVersion() != "" && !metav1.IsControlledBy(object, endpoint) {
		return fmt.Errorf(
			"%T %q already exists and is not owned by endpoint %q",
			object,
			object.GetName(),
			endpoint.Name,
		)
	}
	return controllerutil.SetControllerReference(endpoint, object, r.Scheme)
}

func workloadName(endpointName string) string {
	const suffix = "-duckdb"
	if len(endpointName)+len(suffix) <= 63 {
		return endpointName + suffix
	}
	sum := sha256.Sum256([]byte(endpointName))
	hash := hex.EncodeToString(sum[:])[:8]
	return endpointName[:63-len(suffix)-1-len(hash)] + "-" + hash + suffix
}

func endpointAddress(endpoint *duckdbv1alpha1.DuckDBEndpoint) string {
	return fmt.Sprintf("%s.%s.svc:%d",
		workloadName(endpoint.Name),
		endpoint.Namespace,
		exposurePort(endpoint),
	)
}

func exposurePort(endpoint *duckdbv1alpha1.DuckDBEndpoint) int32 {
	if endpoint.Spec.Exposure.Port == 0 {
		return 8080
	}
	return endpoint.Spec.Exposure.Port
}

func desiredReplicas(endpoint *duckdbv1alpha1.DuckDBEndpoint) int32 {
	if endpoint.Spec.Replicas == 0 {
		return 1
	}
	return endpoint.Spec.Replicas
}

func probe(scheme corev1.URIScheme, path, port string) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path:   path,
				Port:   intstr.FromString(port),
				Scheme: scheme,
			},
		},
		InitialDelaySeconds: 2,
		PeriodSeconds:       10,
		TimeoutSeconds:      2,
		FailureThreshold:    3,
	}
}

func boolPtr(value bool) *bool {
	return &value
}

func deploymentKey(endpoint *duckdbv1alpha1.DuckDBEndpoint) types.NamespacedName {
	return types.NamespacedName{Namespace: endpoint.Namespace, Name: workloadName(endpoint.Name)}
}
