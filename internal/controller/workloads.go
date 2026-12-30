package controller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/duckruntime"
)

const (
	runtimeContainerName          = "runtime"
	connectionMountPath           = "/var/run/plugin-duckdb/connection"
	authMountPath                 = "/var/run/plugin-duckdb/auth"
	authTokenKey                  = "token"
	postgresUsernameKey           = "postgres-username"
	postgresUsername              = "openeverest"
	postgresTLSMountPath          = "/var/run/plugin-duckdb/postgres-tls"
	endpointLabel                 = "duckdb.openeverest.io/endpoint"
	managedByLabel                = "app.kubernetes.io/managed-by"
	managedByValue                = "plugin-duckdb"
	peerServiceSuffix             = "-peers"
	postgresTLSRevisionAnnotation = "duckdb.openeverest.io/postgres-tls-revision"
)

func (r *EndpointReconciler) reconcileWorkloads(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	runtime duckruntime.Config,
) (*appsv1.Deployment, error) {
	name := workloadName(endpoint.Name)
	authSecretName := queryAuthSecretName(endpoint.Name)
	authSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: authSecretName, Namespace: endpoint.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, authSecret, func() error {
		if err := r.claimOwnedObject(endpoint, authSecret); err != nil {
			return err
		}
		if authSecret.Data == nil {
			authSecret.Data = make(map[string][]byte)
		}
		if len(authSecret.Data[authTokenKey]) == 0 {
			token := make([]byte, 32)
			if _, err := rand.Read(token); err != nil {
				return fmt.Errorf("generate query authentication token: %w", err)
			}
			authSecret.Data[authTokenKey] = []byte(hex.EncodeToString(token))
		}
		authSecret.Type = corev1.SecretTypeOpaque
		authSecret.Data[postgresUsernameKey] = []byte(postgresUsername)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reconcile endpoint auth Secret %q: %w", authSecretName, err)
	}

	labels := map[string]string{
		endpointLabel:  name,
		managedByLabel: managedByValue,
	}
	replicas := endpoint.Spec.Replicas
	if replicas == 0 {
		replicas = 1
	}
	autoscalerControlsScale := false
	if endpoint.Spec.Autoscaling != nil {
		hpa := &autoscalingv2.HorizontalPodAutoscaler{}
		err := r.Get(ctx, types.NamespacedName{
			Namespace: endpoint.Namespace,
			Name:      autoscalerName(endpoint.Name),
		}, hpa)
		switch {
		case err == nil:
			if !metav1.IsControlledBy(hpa, endpoint) {
				return nil, fmt.Errorf(
					"autoscaler %q already exists and is not owned by endpoint %q",
					hpa.Name, endpoint.Name,
				)
			}
			autoscalerControlsScale = true
		case apierrors.IsNotFound(err), isAutoscalerUnavailable(err):
		default:
			return nil, fmt.Errorf("get endpoint autoscaler: %w", err)
		}
	}
	port := endpoint.Spec.Exposure.Port
	if port == 0 {
		port = 8080
	}
	postgresPort := endpoint.Spec.Exposure.Postgres.Port
	if postgresPort == 0 {
		postgresPort = 5432
	}
	if endpoint.Spec.Exposure.Postgres.Enabled && postgresPort == port {
		return nil, fmt.Errorf("PostgreSQL exposure port %d conflicts with the HTTP port", port)
	}
	activation := activationEnabled(endpoint)
	activationWasReady := false
	if activation {
		activationWasReady, _, err = r.activationGatewayReady(ctx, endpoint)
		if err != nil {
			return nil, err
		}
	}
	var scaling *scalingPolicy
	if activation {
		scaling, err = resolveScalingPolicy(endpoint)
		if err != nil {
			return nil, err
		}
	}
	postgresTLSRevision := ""
	if endpoint.Spec.Exposure.Postgres.Enabled &&
		endpoint.Spec.Exposure.Postgres.TLSSecretRef != nil {
		tlsSecret := &corev1.Secret{}
		name := endpoint.Spec.Exposure.Postgres.TLSSecretRef.Name
		if err := r.Get(ctx, types.NamespacedName{
			Namespace: endpoint.Namespace,
			Name:      name,
		}, tlsSecret); err != nil {
			return nil, fmt.Errorf("get PostgreSQL TLS Secret %q: %w", name, err)
		}
		if len(tlsSecret.Data[corev1.TLSCertKey]) == 0 ||
			len(tlsSecret.Data[corev1.TLSPrivateKeyKey]) == 0 {
			return nil, fmt.Errorf(
				"PostgreSQL TLS Secret %q must contain %q and %q",
				name,
				corev1.TLSCertKey,
				corev1.TLSPrivateKeyKey,
			)
		}
		postgresTLSRevision = tlsSecret.ResourceVersion
	}

	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: endpoint.Namespace}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, deployment, func() error {
		if err := r.claimOwnedObject(endpoint, deployment); err != nil {
			return err
		}
		deployment.Labels = labels
		if endpoint.Spec.Autoscaling == nil {
			deployment.Spec.Replicas = &replicas
		} else if deployment.Spec.Replicas == nil ||
			(!autoscalerControlsScale &&
				(endpoint.Status.Autoscaling == nil ||
					(!activation && endpoint.Status.Activation != nil))) {
			policy, err := resolveScalingPolicy(endpoint)
			if err != nil {
				return err
			}
			deployment.Spec.Replicas = int32Ptr(policy.MinReplicas)
		}
		if endpoint.Spec.AccessMode == duckdbv1alpha1.AccessModeReadWrite {
			deployment.Spec.Strategy.Type = appsv1.RecreateDeploymentStrategyType
			deployment.Spec.Strategy.RollingUpdate = nil
		} else {
			deployment.Spec.Strategy.Type = appsv1.RollingUpdateDeploymentStrategyType
			deployment.Spec.Strategy.RollingUpdate = &appsv1.RollingUpdateDeployment{
				MaxUnavailable: &intstr.IntOrString{Type: intstr.Int, IntVal: 0},
				MaxSurge:       &intstr.IntOrString{Type: intstr.Int, IntVal: 1},
			}
		}
		deployment.Spec.MinReadySeconds = 5
		deployment.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}
		deployment.Spec.Template.ObjectMeta.Labels = labels
		deployment.Spec.Template.Annotations = mergeStringMap(
			deployment.Spec.Template.Annotations,
			map[string]string{"duckdb.openeverest.io/connection-revision": runtime.SecretRevision},
		)
		if postgresTLSRevision == "" {
			delete(deployment.Spec.Template.Annotations, postgresTLSRevisionAnnotation)
		} else {
			deployment.Spec.Template.Annotations[postgresTLSRevisionAnnotation] = postgresTLSRevision
		}
		deployment.Spec.Template.Spec.ServiceAccountName = endpoint.Spec.PodTemplate.ServiceAccountName
		// Nothing here reads service-link variables; they would only leak
		// every Service of the namespace into the environment.
		deployment.Spec.Template.Spec.EnableServiceLinks = boolPtr(false)
		deployment.Spec.Template.Spec.Subdomain = peerServiceName(endpoint.Name)
		deployment.Spec.Template.Spec.TerminationGracePeriodSeconds = int64Ptr(30)
		deployment.Spec.Template.Spec.NodeSelector = endpoint.Spec.PodTemplate.NodeSelector
		deployment.Spec.Template.Spec.Tolerations = endpoint.Spec.PodTemplate.Tolerations
		deployment.Spec.Template.Spec.SecurityContext = &corev1.PodSecurityContext{
			RunAsNonRoot:   boolPtr(true),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		}
		args := []string{
			"--listen-address=:" + strconv.FormatInt(int64(port), 10),
			"--duckdb-path=/duckdb",
		}
		containerPorts := []corev1.ContainerPort{{
			Name:          "http",
			ContainerPort: port,
		}}
		volumeMounts := []corev1.VolumeMount{
			{Name: "connection", MountPath: connectionMountPath, ReadOnly: true},
			{Name: "auth", MountPath: authMountPath, ReadOnly: true},
			{Name: "tmp", MountPath: "/tmp"},
		}
		volumes := []corev1.Volume{
			{
				Name: "connection",
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: runtime.SecretMountName,
					},
				},
			},
			{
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
			},
			{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
				SizeLimit: resource.NewQuantity(runtime.MaxSpillBytes, resource.BinarySI),
			}}},
		}
		if endpoint.Spec.Exposure.Postgres.Enabled &&
			(!activation || !activationWasReady) {
			args = append(args,
				"--postgres-listen-address=:"+strconv.FormatInt(int64(postgresPort), 10),
				"--postgres-username="+postgresUsername,
			)
			containerPorts = append(containerPorts, corev1.ContainerPort{
				Name:          "postgres",
				ContainerPort: postgresPort,
			})
			if endpoint.Spec.Exposure.Postgres.TLSSecretRef != nil {
				args = append(args,
					"--postgres-tls-cert-file="+postgresTLSMountPath+"/tls.crt",
					"--postgres-tls-key-file="+postgresTLSMountPath+"/tls.key",
				)
				volumeMounts = append(volumeMounts, corev1.VolumeMount{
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
		deployment.Spec.Template.Spec.Containers = []corev1.Container{{
			Name:            runtimeContainerName,
			Image:           runtime.Image,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Command:         []string{"/runtime"},
			Args:            args,
			Env: []corev1.EnvVar{
				{
					Name: "DUCKDB_POD_NAME",
					ValueFrom: &corev1.EnvVarSource{
						FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
					},
				},
				{Name: "DUCKDB_PEER_SERVICE", Value: peerServiceName(endpoint.Name)},
				{Name: "DUCKDB_VERSION", Value: runtime.Version},
				{Name: "DUCKDB_TARGET_TYPE", Value: runtime.TargetType},
				{Name: "DUCKDB_ENDPOINT_NAME", Value: endpoint.Name},
				{Name: "DUCKDB_ACCESS_MODE", Value: string(runtime.Access)},
				{Name: "DUCKDB_QUERY_TIMEOUT", Value: runtime.Timeout},
				{Name: "DUCKDB_MAX_RESULT_ROWS", Value: strconv.FormatInt(runtime.MaxRows, 10)},
				{Name: "DUCKDB_MAX_RESULT_BYTES", Value: strconv.FormatInt(runtime.MaxResultBytes, 10)},
				{Name: "DUCKDB_MAX_MEMORY_BYTES", Value: strconv.FormatInt(runtime.MaxMemoryBytes, 10)},
				{Name: "DUCKDB_MAX_SPILL_BYTES", Value: strconv.FormatInt(runtime.MaxSpillBytes, 10)},
				{Name: "DUCKDB_MAX_CONCURRENT", Value: strconv.FormatInt(int64(runtime.MaxQueries), 10)},
				{Name: "DUCKDB_MAX_CONCURRENT_JOBS", Value: strconv.FormatInt(int64(runtime.MaxJobs), 10)},
				{Name: "DUCKDB_STARTUP_SQL", Value: runtime.StartupSQL},
				{Name: "DUCKDB_CONNECTION_PATH", Value: connectionMountPath},
				{Name: "DUCKDB_LAUNCHER_PATH", Value: "/duckdb-launcher"},
				{Name: "DUCKDB_AUTH_TOKEN_FILE", Value: authMountPath + "/" + authTokenKey},
				{Name: "TMPDIR", Value: "/tmp"},
			},
			Ports:          containerPorts,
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
			VolumeMounts: volumeMounts,
		}}
		deployment.Spec.Template.Spec.Volumes = volumes
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reconcile endpoint Deployment %q: %w", name, err)
	}
	gatewayReady := false
	if activation {
		workerService := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: workerServiceName(endpoint.Name), Namespace: endpoint.Namespace},
		}
		_, err = controllerutil.CreateOrUpdate(ctx, r.Client, workerService, func() error {
			if err := r.claimOwnedObject(endpoint, workerService); err != nil {
				return err
			}
			workerService.Labels = labels
			workerService.Spec.Selector = labels
			workerService.Spec.Type = corev1.ServiceTypeClusterIP
			workerService.Spec.Ports = []corev1.ServicePort{{
				Name: "http", Port: port, TargetPort: intstr.FromString("http"),
			}}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("reconcile endpoint worker Service %q: %w", workerService.Name, err)
		}
		if _, err := r.reconcileActivationGateway(
			ctx,
			endpoint,
			runtime,
			scaling,
			authSecretName,
			postgresTLSRevision,
			port,
			postgresPort,
		); err != nil {
			return nil, err
		}
		gatewayReady, _, err = r.activationGatewayReady(ctx, endpoint)
		if err != nil {
			return nil, err
		}
	}

	runtimeReady := deployment.Status.ObservedGeneration >= deployment.Generation &&
		deployment.Status.ReadyReplicas >= 1
	leavingActivation := !activation && endpoint.Status.Activation != nil
	routeToGateway := activation && gatewayReady || leavingActivation && !runtimeReady
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: endpoint.Namespace,
	}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, service, func() error {
		if err := r.claimOwnedObject(endpoint, service); err != nil {
			return err
		}
		service.Labels = labels
		service.Spec.Selector = labels
		if routeToGateway {
			service.Spec.Selector = map[string]string{
				activationLabel: activationDeploymentName(endpoint.Name),
			}
		}
		service.Spec.Type = corev1.ServiceTypeClusterIP
		service.Spec.Ports = []corev1.ServicePort{{
			Name:       "http",
			Port:       port,
			TargetPort: intstr.FromString("http"),
		}}
		if endpoint.Spec.Exposure.Postgres.Enabled {
			service.Spec.Ports = append(service.Spec.Ports, corev1.ServicePort{
				Name:       "postgres",
				Port:       postgresPort,
				TargetPort: intstr.FromString("postgres"),
			})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reconcile endpoint Service %q: %w", name, err)
	}
	if !activation && runtimeReady {
		staleWorkerService := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: workerServiceName(endpoint.Name), Namespace: endpoint.Namespace},
		}
		if err := r.deleteOwnedEndpointObject(ctx, endpoint, staleWorkerService); err != nil {
			return nil, err
		}
		if err := r.removeActivationGateway(ctx, endpoint); err != nil {
			return nil, err
		}
	}
	peerService := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: peerServiceName(endpoint.Name), Namespace: endpoint.Namespace,
	}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, peerService, func() error {
		if err := r.claimOwnedObject(endpoint, peerService); err != nil {
			return err
		}
		peerService.Labels = labels
		peerService.Spec.ClusterIP = corev1.ClusterIPNone
		peerService.Spec.PublishNotReadyAddresses = true
		peerService.Spec.Selector = labels
		peerService.Spec.Ports = []corev1.ServicePort{{
			Name:       "http",
			Port:       port,
			TargetPort: intstr.FromString("http"),
		}}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reconcile endpoint peer Service %q: %w", peerService.Name, err)
	}
	if err := r.reconcilePodMonitor(ctx, endpoint); err != nil {
		return nil, err
	}
	if err := r.reconcileEndpointNetworkPolicy(ctx, endpoint, runtime); err != nil {
		return nil, err
	}

	return deployment, nil
}

func (r *EndpointReconciler) reconcilePodMonitor(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) error {
	instance := endpoint.Labels["plugin-duckdb.openeverest.io/lakehouse-instance"]
	if instance == "" {
		return nil
	}
	monitor := &unstructured.Unstructured{}
	monitor.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "monitoring.coreos.com", Version: "v1", Kind: "PodMonitor",
	})
	monitor.SetName(workloadName(endpoint.Name) + "-metrics")
	monitor.SetNamespace(endpoint.Namespace)
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, monitor, func() error {
		if err := r.claimOwnedObject(endpoint, monitor); err != nil {
			return err
		}
		monitor.SetLabels(mergeStringMap(monitor.GetLabels(), map[string]string{
			"core.openeverest.io/instance": instance,
			"app.kubernetes.io/managed-by": "openeverest",
		}))
		return unstructured.SetNestedMap(monitor.Object, map[string]any{
			"selector": map[string]any{
				"matchLabels": map[string]any{
					endpointLabel: workloadName(endpoint.Name),
				},
			},
			"podMetricsEndpoints": []any{
				map[string]any{"path": "/metrics", "port": "http"},
			},
		}, "spec")
	})
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reconcile endpoint PodMonitor %q: %w", monitor.GetName(), err)
	}
	return nil
}

func (r *EndpointReconciler) deleteManagedWorkloads(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) error {
	name := workloadName(endpoint.Name)
	objects := []client.Object{
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: endpoint.Namespace}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name: activationDeploymentName(endpoint.Name), Namespace: endpoint.Namespace,
		}},
		&autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{
			Name: autoscalerName(endpoint.Name), Namespace: endpoint.Namespace,
		}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: endpoint.Namespace}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{
			Name: workerServiceName(endpoint.Name), Namespace: endpoint.Namespace,
		}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{
			Name: peerServiceName(endpoint.Name), Namespace: endpoint.Namespace,
		}},
		&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
			Name: endpointNetworkPolicyName(endpoint.Name), Namespace: endpoint.Namespace,
		}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name:      queryAuthSecretName(endpoint.Name),
			Namespace: endpoint.Namespace,
		}},
	}
	scaledObject := &unstructured.Unstructured{}
	scaledObject.SetGroupVersionKind(kedaScaledObjectGVK)
	scaledObject.SetName(autoscalerName(endpoint.Name))
	scaledObject.SetNamespace(endpoint.Namespace)
	objects = append(objects, scaledObject)
	for _, object := range objects {
		err := r.Get(ctx, client.ObjectKeyFromObject(object), object)
		switch {
		case apierrors.IsNotFound(err):
			continue
		case err != nil:
			if isAutoscalerUnavailable(err) {
				continue
			}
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

func postgresEndpointAddress(endpoint *duckdbv1alpha1.DuckDBEndpoint) string {
	if !endpoint.Spec.Exposure.Postgres.Enabled {
		return ""
	}
	port := endpoint.Spec.Exposure.Postgres.Port
	if port == 0 {
		port = 5432
	}
	return fmt.Sprintf("%s.%s.svc:%d",
		workloadName(endpoint.Name),
		endpoint.Namespace,
		port,
	)
}

func exposurePort(endpoint *duckdbv1alpha1.DuckDBEndpoint) int32 {
	if endpoint.Spec.Exposure.Port == 0 {
		return 8080
	}
	return endpoint.Spec.Exposure.Port
}

func peerServiceName(endpointName string) string {
	name := workloadName(endpointName)
	if len(name)+len(peerServiceSuffix) <= 63 {
		return name + peerServiceSuffix
	}
	sum := sha256.Sum256([]byte(name))
	hash := hex.EncodeToString(sum[:])[:8]
	return name[:63-len(peerServiceSuffix)-1-len(hash)] + "-" + hash + peerServiceSuffix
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

func int32Ptr(value int32) *int32 {
	return &value
}

func int64Ptr(value int64) *int64 {
	return &value
}

func queryAuthSecretName(endpointName string) string {
	const suffix = "-auth"
	name := workloadName(endpointName)
	if len(name)+len(suffix) <= 63 {
		return name + suffix
	}
	sum := sha256.Sum256([]byte(name))
	hash := hex.EncodeToString(sum[:])[:8]
	return name[:63-len(suffix)-1-len(hash)] + "-" + hash + suffix
}

func mergeStringMap(current, additions map[string]string) map[string]string {
	result := make(map[string]string, len(current)+len(additions))
	for key, value := range current {
		result[key] = value
	}
	for key, value := range additions {
		result[key] = value
	}
	return result
}

func deploymentKey(endpoint *duckdbv1alpha1.DuckDBEndpoint) types.NamespacedName {
	return types.NamespacedName{Namespace: endpoint.Namespace, Name: workloadName(endpoint.Name)}
}
