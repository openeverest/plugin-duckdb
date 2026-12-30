package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

func TestReconcileResolvesValidConnectionContract(t *testing.T) {
	endpoint, secret := testObjects()
	secret.Data["startupSQL"] = []byte("SET log_query_path = '';")
	secret.Data["catalogPassword"] = []byte("do-not-copy-provider-secret")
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
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != reasonWorkloadProgressing {
		t.Fatalf("ready condition = %#v", ready)
	}
	if updated.Status.ResolvedTarget == nil || updated.Status.ResolvedTarget.Type != "duckdb" {
		t.Fatalf("resolved target = %#v", updated.Status.ResolvedTarget)
	}
	if updated.Status.Endpoint != "analytics-duckdb.data.svc:8080" {
		t.Fatalf("endpoint = %q", updated.Status.Endpoint)
	}
	if updated.Status.QuerySecretRef == nil ||
		updated.Status.QuerySecretRef.Name != queryAuthSecretName(endpoint.Name) {
		t.Fatalf("query Secret ref = %#v", updated.Status.QuerySecretRef)
	}

	deployment := &appsv1.Deployment{}
	if err := kubeClient.Get(context.Background(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	if !metav1.IsControlledBy(deployment, updated) {
		t.Fatalf("deployment owner references = %#v", deployment.OwnerReferences)
	}
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 1 {
		t.Fatalf("deployment replicas = %v", deployment.Spec.Replicas)
	}
	container := deployment.Spec.Template.Spec.Containers[0]
	if container.Image != "ghcr.io/openeverest/plugin-duckdb:test" {
		t.Fatalf("runtime image = %q", container.Image)
	}
	podSecurity := deployment.Spec.Template.Spec.SecurityContext
	if podSecurity == nil ||
		podSecurity.RunAsNonRoot == nil ||
		!*podSecurity.RunAsNonRoot ||
		podSecurity.RunAsUser != nil ||
		podSecurity.RunAsGroup != nil ||
		podSecurity.FSGroup != nil ||
		podSecurity.SeccompProfile == nil ||
		podSecurity.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("runtime Pod security context = %#v", podSecurity)
	}
	if deployment.Spec.Template.Spec.Volumes[1].Secret.Items[0].Mode == nil ||
		*deployment.Spec.Template.Spec.Volumes[1].Secret.Items[0].Mode != 0o444 {
		t.Fatalf(
			"auth Secret item mode = %#v",
			deployment.Spec.Template.Spec.Volumes[1].Secret.Items,
		)
	}
	policy := &networkingv1.NetworkPolicy{}
	if err := kubeClient.Get(t.Context(), client.ObjectKey{
		Namespace: endpoint.Namespace,
		Name:      endpointNetworkPolicyName(endpoint.Name),
	}, policy); err != nil {
		t.Fatal(err)
	}
	if len(policy.Spec.PolicyTypes) != 1 ||
		policy.Spec.PolicyTypes[0] != networkingv1.PolicyTypeEgress ||
		len(policy.Spec.Egress) < 2 {
		t.Fatalf("endpoint network policy = %#v", policy.Spec)
	}
	if !metav1.IsControlledBy(policy, updated) {
		t.Fatalf("network policy owner references = %#v", policy.OwnerReferences)
	}
	queryLimits := map[string]string{
		"DUCKDB_MAX_RESULT_BYTES": "4194304",
		"DUCKDB_MAX_MEMORY_BYTES": "536870912",
		"DUCKDB_MAX_SPILL_BYTES":  "4294967296",
	}
	for _, env := range container.Env {
		if strings.Contains(env.Value, "do-not-copy-provider-secret") {
			t.Fatalf("provider credential leaked into runtime environment: %s=%s", env.Name, env.Value)
		}
		if want, ok := queryLimits[env.Name]; ok {
			if env.Value != want {
				t.Fatalf("%s = %q, want %q", env.Name, env.Value, want)
			}
			delete(queryLimits, env.Name)
		}
	}
	if len(queryLimits) != 0 {
		t.Fatalf("query limit environment variables are missing: %v", queryLimits)
	}
	if len(container.Command) != 1 || container.Command[0] != "/runtime" {
		t.Fatalf("runtime command = %#v", container.Command)
	}
	if len(container.VolumeMounts) != 3 ||
		container.VolumeMounts[0].MountPath != connectionMountPath ||
		!container.VolumeMounts[0].ReadOnly {
		t.Fatalf("runtime volume mounts = %#v", container.VolumeMounts)
	}
	if len(deployment.Spec.Template.Spec.Volumes) != 3 ||
		deployment.Spec.Template.Spec.Volumes[0].Secret == nil ||
		deployment.Spec.Template.Spec.Volumes[0].Secret.SecretName != endpoint.Spec.Target.ConnectionSecretRef.Name ||
		deployment.Spec.Template.Spec.Volumes[1].Secret == nil ||
		deployment.Spec.Template.Spec.Volumes[1].Secret.SecretName != queryAuthSecretName(endpoint.Name) ||
		deployment.Spec.Template.Spec.Volumes[2].EmptyDir == nil {
		t.Fatalf("runtime volumes = %#v", deployment.Spec.Template.Spec.Volumes)
	}
	spillLimit := deployment.Spec.Template.Spec.Volumes[2].EmptyDir.SizeLimit
	if spillLimit == nil || spillLimit.Value() != 4*1024*1024*1024 {
		t.Fatalf("spill size limit = %v", spillLimit)
	}
	authSecret := &corev1.Secret{}
	if err := kubeClient.Get(context.Background(), types.NamespacedName{
		Name: queryAuthSecretName(endpoint.Name), Namespace: endpoint.Namespace,
	}, authSecret); err != nil {
		t.Fatal(err)
	}
	if len(authSecret.Data[authTokenKey]) != 64 || !metav1.IsControlledBy(authSecret, updated) {
		t.Fatalf("query auth Secret = %#v", authSecret)
	}

	service := &corev1.Service{}
	if err := kubeClient.Get(context.Background(), deploymentKey(endpoint), service); err != nil {
		t.Fatal(err)
	}
	if !metav1.IsControlledBy(service, updated) {
		t.Fatalf("service owner references = %#v", service.OwnerReferences)
	}
	if len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Port != 8080 {
		t.Fatalf("service ports = %#v", service.Spec.Ports)
	}
	peers := &corev1.Service{}
	if err := kubeClient.Get(t.Context(), types.NamespacedName{
		Name: peerServiceName(endpoint.Name), Namespace: endpoint.Namespace,
	}, peers); err != nil {
		t.Fatal(err)
	}
	if peers.Spec.ClusterIP != corev1.ClusterIPNone ||
		!peers.Spec.PublishNotReadyAddresses ||
		peers.Spec.Selector[endpointLabel] != workloadName(endpoint.Name) {
		t.Fatalf("peer Service routing configuration = %#v", peers.Spec)
	}
	foundPodName, foundPeerService := false, false
	for _, env := range container.Env {
		switch env.Name {
		case "DUCKDB_POD_NAME":
			foundPodName = env.ValueFrom != nil &&
				env.ValueFrom.FieldRef != nil &&
				env.ValueFrom.FieldRef.FieldPath == "metadata.name"
		case "DUCKDB_PEER_SERVICE":
			foundPeerService = env.Value == peerServiceName(endpoint.Name)
		}
	}
	if !foundPodName || !foundPeerService ||
		deployment.Spec.Template.Spec.Subdomain != peerServiceName(endpoint.Name) {
		t.Fatal("runtime pod did not receive deterministic peer routing configuration")
	}
}

func TestReconcilePodMonitorScopesDuckDBMetricsToInstance(t *testing.T) {
	endpoint := &duckdbv1alpha1.DuckDBEndpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "lake-reader",
			Namespace: "analytics",
			UID:       "endpoint-uid",
			Labels: map[string]string{
				"plugin-duckdb.openeverest.io/lakehouse-instance": "lakehouse",
			},
		},
	}
	scheme := runtime.NewScheme()
	if err := duckdbv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	gvk := schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "PodMonitor"}
	monitorType := &unstructured.Unstructured{}
	monitorType.SetGroupVersionKind(gvk)
	monitorList := &unstructured.UnstructuredList{}
	monitorList.SetGroupVersionKind(gvk.GroupVersion().WithKind("PodMonitorList"))
	scheme.AddKnownTypeWithName(gvk, monitorType)
	scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind("PodMonitorList"), monitorList)
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(endpoint).Build()
	reconciler := &EndpointReconciler{Client: kube, Scheme: scheme}
	if err := reconciler.reconcilePodMonitor(context.Background(), endpoint); err != nil {
		t.Fatal(err)
	}
	monitor := &unstructured.Unstructured{}
	monitor.SetGroupVersionKind(gvk)
	if err := kube.Get(context.Background(), types.NamespacedName{
		Name: "lake-reader-duckdb-metrics", Namespace: endpoint.Namespace,
	}, monitor); err != nil {
		t.Fatal(err)
	}
	if monitor.GetLabels()["core.openeverest.io/instance"] != "lakehouse" {
		t.Fatalf("monitor labels = %#v", monitor.GetLabels())
	}
	selector, _, _ := unstructured.NestedStringMap(
		monitor.Object, "spec", "selector", "matchLabels",
	)
	if selector[endpointLabel] != "lake-reader-duckdb" {
		t.Fatalf("monitor selector = %#v", selector)
	}
}

func TestReconcileExposesPostgresEndpointWithTLS(t *testing.T) {
	endpoint, secret := testObjects()
	endpoint.Spec.Exposure.Postgres = duckdbv1alpha1.PostgresExposureSpec{
		Enabled: true,
		Port:    55432,
		TLSSecretRef: &corev1.LocalObjectReference{
			Name: "warehouse-tls",
		},
	}
	tlsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "warehouse-tls",
			Namespace: endpoint.Namespace,
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       []byte("certificate"),
			corev1.TLSPrivateKeyKey: []byte("private key"),
		},
	}
	reconciler, kubeClient := testReconciler(t, endpoint, secret, tlsSecret)

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: client.ObjectKeyFromObject(endpoint),
	})
	if err != nil {
		t.Fatal(err)
	}

	updated := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(t.Context(), client.ObjectKeyFromObject(endpoint), updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.PostgresEndpoint != "analytics-duckdb.data.svc:55432" ||
		updated.Status.PostgresUsername != postgresUsername {
		t.Fatalf("PostgreSQL status = endpoint %q username %q",
			updated.Status.PostgresEndpoint, updated.Status.PostgresUsername)
	}

	deployment := &appsv1.Deployment{}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	container := deployment.Spec.Template.Spec.Containers[0]
	foundListener, foundCertificate, foundKey := false, false, false
	for _, arg := range container.Args {
		switch {
		case strings.HasPrefix(arg, "--postgres-listen-address=:55432"):
			foundListener = true
		case strings.HasSuffix(arg, "/tls.crt"):
			foundCertificate = true
		case strings.HasSuffix(arg, "/tls.key"):
			foundKey = true
		}
	}
	if !foundListener || !foundCertificate || !foundKey {
		t.Fatalf("runtime PostgreSQL arguments = %#v", container.Args)
	}
	if len(container.Ports) != 2 || container.Ports[1].Name != "postgres" ||
		container.Ports[1].ContainerPort != 55432 {
		t.Fatalf("runtime container ports = %#v", container.Ports)
	}
	if len(deployment.Spec.Template.Spec.Volumes) != 4 ||
		deployment.Spec.Template.Spec.Volumes[3].Secret == nil ||
		deployment.Spec.Template.Spec.Volumes[3].Secret.SecretName != tlsSecret.Name {
		t.Fatalf("runtime volumes = %#v", deployment.Spec.Template.Spec.Volumes)
	}
	if deployment.Spec.Template.Annotations[postgresTLSRevisionAnnotation] == "" {
		t.Fatal("runtime Pod template did not record the PostgreSQL TLS revision")
	}
	beforeTLSRevision := deployment.Spec.Template.Annotations[postgresTLSRevisionAnnotation]
	storedTLS := &corev1.Secret{}
	if err := kubeClient.Get(t.Context(), client.ObjectKeyFromObject(tlsSecret), storedTLS); err != nil {
		t.Fatal(err)
	}
	storedTLS.Data[corev1.TLSCertKey] = []byte("rotated certificate")
	if err := kubeClient.Update(t.Context(), storedTLS); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: client.ObjectKeyFromObject(endpoint),
	}); err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Template.Annotations[postgresTLSRevisionAnnotation] == beforeTLSRevision {
		t.Fatal("PostgreSQL TLS Secret rotation did not change the runtime Pod template")
	}

	service := &corev1.Service{}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), service); err != nil {
		t.Fatal(err)
	}
	if len(service.Spec.Ports) != 2 ||
		service.Spec.Ports[1].Name != "postgres" ||
		service.Spec.Ports[1].Port != 55432 {
		t.Fatalf("service ports = %#v", service.Spec.Ports)
	}
	auth := &corev1.Secret{}
	if err := kubeClient.Get(t.Context(), types.NamespacedName{
		Name: queryAuthSecretName(endpoint.Name), Namespace: endpoint.Namespace,
	}, auth); err != nil {
		t.Fatal(err)
	}
	if string(auth.Data[postgresUsernameKey]) != postgresUsername {
		t.Fatalf("PostgreSQL username Secret value = %q", auth.Data[postgresUsernameKey])
	}
}

func TestReconcileScaleToZeroUsesActivationGatewayAndKEDA(t *testing.T) {
	endpoint, secret := testObjects()
	endpoint.Spec.Autoscaling = &duckdbv1alpha1.AutoscalingSpec{
		MinReplicas: 1,
		MaxReplicas: 5,
		ScaleToZero: &duckdbv1alpha1.ScaleToZeroSpec{
			TargetConcurrency: 3,
		},
	}
	endpoint.Spec.Exposure.Postgres.Enabled = true
	reconciler, kubeClient := testReconciler(t, endpoint, secret)

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: client.ObjectKeyFromObject(endpoint),
	})
	if err != nil {
		t.Fatal(err)
	}

	activation := &appsv1.Deployment{}
	if err := kubeClient.Get(t.Context(), types.NamespacedName{
		Name: activationDeploymentName(endpoint.Name), Namespace: endpoint.Namespace,
	}, activation); err != nil {
		t.Fatal(err)
	}
	if links := activation.Spec.Template.Spec.EnableServiceLinks; links == nil || *links {
		t.Fatalf("activation enableServiceLinks = %v, want false", links)
	}
	activationContainer := activation.Spec.Template.Spec.Containers[0]
	if activationContainer.Command[0] != "/activation-gateway" {
		t.Fatalf("activation command = %#v", activationContainer.Command)
	}
	foundPostgresListener := false
	for _, arg := range activationContainer.Args {
		if arg == "--postgres-listen-address=:5432" {
			foundPostgresListener = true
		}
	}
	if !foundPostgresListener || len(activationContainer.Ports) != 2 {
		t.Fatalf("activation arguments/ports = %#v / %#v",
			activationContainer.Args, activationContainer.Ports)
	}

	runtime := &appsv1.Deployment{}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), runtime); err != nil {
		t.Fatal(err)
	}
	if links := runtime.Spec.Template.Spec.EnableServiceLinks; links == nil || *links {
		t.Fatalf("runtime enableServiceLinks = %v, want false", links)
	}
	foundRuntimePostgres := false
	for _, arg := range runtime.Spec.Template.Spec.Containers[0].Args {
		foundRuntimePostgres = foundRuntimePostgres ||
			strings.HasPrefix(arg, "--postgres-listen-address")
	}
	if !foundRuntimePostgres {
		t.Fatal("worker runtime PostgreSQL listener removed before activation gateway was ready")
	}

	service := &corev1.Service{}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), service); err != nil {
		t.Fatal(err)
	}
	if service.Spec.Selector[endpointLabel] != workloadName(endpoint.Name) {
		t.Fatalf("stable Service selector = %#v", service.Spec.Selector)
	}
	workerService := &corev1.Service{}
	if err := kubeClient.Get(t.Context(), types.NamespacedName{
		Name: workerServiceName(endpoint.Name), Namespace: endpoint.Namespace,
	}, workerService); err != nil {
		t.Fatal(err)
	}
	if workerService.Spec.Selector[endpointLabel] != workloadName(endpoint.Name) {
		t.Fatalf("worker Service selector = %#v", workerService.Spec.Selector)
	}

	activation.Status.ObservedGeneration = activation.Generation
	activation.Status.Replicas = 1
	activation.Status.ReadyReplicas = 1
	activation.Status.UpdatedReplicas = 1
	if err := kubeClient.Status().Update(t.Context(), activation); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: client.ObjectKeyFromObject(endpoint),
	}); err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), runtime); err != nil {
		t.Fatal(err)
	}
	for _, arg := range runtime.Spec.Template.Spec.Containers[0].Args {
		if strings.HasPrefix(arg, "--postgres-listen-address") {
			t.Fatalf("worker runtime retained PostgreSQL listener: %q", arg)
		}
	}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), service); err != nil {
		t.Fatal(err)
	}
	if service.Spec.Selector[activationLabel] != activationDeploymentName(endpoint.Name) {
		t.Fatalf("stable Service selector did not move to gateway: %#v", service.Spec.Selector)
	}

	scaledObject := &unstructured.Unstructured{}
	scaledObject.SetGroupVersionKind(kedaScaledObjectGVK)
	if err := kubeClient.Get(t.Context(), types.NamespacedName{
		Name: autoscalerName(endpoint.Name), Namespace: endpoint.Namespace,
	}, scaledObject); err != nil {
		t.Fatal(err)
	}
	triggers, _, _ := unstructured.NestedSlice(scaledObject.Object, "spec", "triggers")
	if len(triggers) != 1 {
		t.Fatalf("ScaledObject triggers = %#v", triggers)
	}
	trigger := triggers[0].(map[string]any)
	metadata := trigger["metadata"].(map[string]any)
	if trigger["type"] != "metrics-api" ||
		metadata["targetValue"] != "3" ||
		metadata["valueLocation"] != "demand" {
		t.Fatalf("ScaledObject trigger = %#v", trigger)
	}
	legacyHPA := &autoscalingv2.HorizontalPodAutoscaler{}
	err = kubeClient.Get(t.Context(), types.NamespacedName{
		Name: autoscalerName(endpoint.Name), Namespace: endpoint.Namespace,
	}, legacyHPA)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("legacy HPA should not exist, got %v", err)
	}

	zero := int32(0)
	runtime.Spec.Replicas = &zero
	if err := kubeClient.Update(t.Context(), runtime); err != nil {
		t.Fatal(err)
	}
	runtime.Status.ObservedGeneration = runtime.Generation
	runtime.Status.Replicas = 0
	runtime.Status.ReadyReplicas = 0
	if err := kubeClient.Status().Update(t.Context(), runtime); err != nil {
		t.Fatal(err)
	}
	updatedEndpoint := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(t.Context(), client.ObjectKeyFromObject(endpoint), updatedEndpoint); err != nil {
		t.Fatal(err)
	}
	updatedEndpoint.Spec.Autoscaling = nil
	updatedEndpoint.Spec.Replicas = 1
	if err := kubeClient.Update(t.Context(), updatedEndpoint); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: client.ObjectKeyFromObject(endpoint),
	}); err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), runtime); err != nil {
		t.Fatal(err)
	}
	if runtime.Spec.Replicas == nil || *runtime.Spec.Replicas != 1 {
		t.Fatalf("worker capacity was not restored: %v", runtime.Spec.Replicas)
	}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), service); err != nil {
		t.Fatal(err)
	}
	if service.Spec.Selector[activationLabel] != activationDeploymentName(endpoint.Name) {
		t.Fatalf("service left gateway before worker readiness: %#v", service.Spec.Selector)
	}

	runtime.Status.ObservedGeneration = runtime.Generation
	runtime.Status.Replicas = 1
	runtime.Status.UpdatedReplicas = 1
	runtime.Status.ReadyReplicas = 1
	if err := kubeClient.Status().Update(t.Context(), runtime); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: client.ObjectKeyFromObject(endpoint),
	}); err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), service); err != nil {
		t.Fatal(err)
	}
	if service.Spec.Selector[endpointLabel] != workloadName(endpoint.Name) {
		t.Fatalf("service did not move to restored worker: %#v", service.Spec.Selector)
	}
	err = kubeClient.Get(t.Context(), types.NamespacedName{
		Name: activationDeploymentName(endpoint.Name), Namespace: endpoint.Namespace,
	}, activation)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("activation gateway should be removed after handoff, got %v", err)
	}
}

func TestReconcileRejectsConflictingPostgresPort(t *testing.T) {
	endpoint, secret := testObjects()
	endpoint.Spec.Exposure.Port = 5432
	endpoint.Spec.Exposure.Postgres.Enabled = true
	reconciler, _ := testReconciler(t, endpoint, secret)

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: client.ObjectKeyFromObject(endpoint),
	})
	if err == nil || !strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("expected PostgreSQL port conflict, got %v", err)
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

func TestReconcileReportsReadyWorkload(t *testing.T) {
	endpoint, secret := testObjects()
	reconciler, kubeClient := testReconciler(t, endpoint, secret)
	request := ctrl.Request{
		NamespacedName: types.NamespacedName{Name: endpoint.Name, Namespace: endpoint.Namespace},
	}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}

	deployment := &appsv1.Deployment{}
	if err := kubeClient.Get(context.Background(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	deployment.Status.ReadyReplicas = 1
	deployment.Status.UpdatedReplicas = 1
	deployment.Status.ObservedGeneration = deployment.Generation
	if err := kubeClient.Status().Update(context.Background(), deployment); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}

	updated := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(context.Background(), request.NamespacedName, updated); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(updated.Status.Conditions, conditionReady)
	if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != reasonWorkloadReady {
		t.Fatalf("ready condition = %#v", condition)
	}
	if updated.Status.ReadyReplicas != 1 {
		t.Fatalf("ready replicas = %d", updated.Status.ReadyReplicas)
	}
}

func TestReconcileUpdatesEndpointWorkload(t *testing.T) {
	endpoint, secret := testObjects()
	reconciler, kubeClient := testReconciler(t, endpoint, secret)
	request := ctrl.Request{
		NamespacedName: types.NamespacedName{Name: endpoint.Name, Namespace: endpoint.Namespace},
	}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}

	updatedEndpoint := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(context.Background(), request.NamespacedName, updatedEndpoint); err != nil {
		t.Fatal(err)
	}
	updatedEndpoint.Spec.Replicas = 2
	updatedEndpoint.Spec.Exposure.Port = 9090
	updatedEndpoint.Spec.Runtime.Image = "registry.example/runtime:compatible"
	if err := kubeClient.Update(context.Background(), updatedEndpoint); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}

	deployment := &appsv1.Deployment{}
	if err := kubeClient.Get(context.Background(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 2 {
		t.Fatalf("deployment replicas = %v", deployment.Spec.Replicas)
	}
	container := deployment.Spec.Template.Spec.Containers[0]
	if container.Image != updatedEndpoint.Spec.Runtime.Image {
		t.Fatalf("runtime image = %q", container.Image)
	}
	if len(container.Args) != 2 || container.Args[0] != "--listen-address=:9090" {
		t.Fatalf("runtime args = %#v", container.Args)
	}
	service := &corev1.Service{}
	if err := kubeClient.Get(context.Background(), deploymentKey(endpoint), service); err != nil {
		t.Fatal(err)
	}
	if len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Port != 9090 {
		t.Fatalf("service ports = %#v", service.Spec.Ports)
	}
}

func TestReconcileReadOnlyEndpointCreatesSafeCPUAutoscaler(t *testing.T) {
	endpoint, secret := testObjects()
	enableAutoscaling(endpoint, 2, 8)
	reconciler, kubeClient := testReconciler(t, endpoint, secret)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(endpoint)}

	if _, err := reconciler.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}

	deployment := &appsv1.Deployment{}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 2 {
		t.Fatalf("initial replicas = %v", deployment.Spec.Replicas)
	}
	rolling := deployment.Spec.Strategy.RollingUpdate
	if rolling == nil || rolling.MaxUnavailable == nil ||
		rolling.MaxUnavailable.IntValue() != 0 ||
		rolling.MaxSurge == nil || rolling.MaxSurge.IntValue() != 1 {
		t.Fatalf("rolling replacement policy = %#v", rolling)
	}
	if deployment.Spec.MinReadySeconds != 5 ||
		deployment.Spec.Template.Spec.TerminationGracePeriodSeconds == nil ||
		*deployment.Spec.Template.Spec.TerminationGracePeriodSeconds != 30 {
		t.Fatalf("disruption policy = minReady %d, grace %v",
			deployment.Spec.MinReadySeconds,
			deployment.Spec.Template.Spec.TerminationGracePeriodSeconds)
	}

	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	hpaKey := types.NamespacedName{
		Namespace: endpoint.Namespace,
		Name:      autoscalerName(endpoint.Name),
	}
	if err := kubeClient.Get(t.Context(), hpaKey, hpa); err != nil {
		t.Fatal(err)
	}
	if hpa.Spec.MinReplicas == nil || *hpa.Spec.MinReplicas != 2 || hpa.Spec.MaxReplicas != 8 {
		t.Fatalf("autoscaler bounds = %v..%d", hpa.Spec.MinReplicas, hpa.Spec.MaxReplicas)
	}
	if len(hpa.Spec.Metrics) != 1 || hpa.Spec.Metrics[0].Resource == nil ||
		hpa.Spec.Metrics[0].Resource.Target.AverageUtilization == nil ||
		*hpa.Spec.Metrics[0].Resource.Target.AverageUtilization != 70 {
		t.Fatalf("autoscaler metrics = %#v", hpa.Spec.Metrics)
	}
	if hpa.Spec.Behavior == nil || hpa.Spec.Behavior.ScaleDown == nil ||
		hpa.Spec.Behavior.ScaleDown.StabilizationWindowSeconds == nil ||
		*hpa.Spec.Behavior.ScaleDown.StabilizationWindowSeconds != 300 {
		t.Fatalf("scale-down behavior = %#v", hpa.Spec.Behavior)
	}
}

func TestAutoscalingDefaultsAreExplicitAndNonZero(t *testing.T) {
	endpoint, _ := testObjects()
	endpoint.Spec.Autoscaling = &duckdbv1alpha1.AutoscalingSpec{}
	endpoint.Spec.PodTemplate.Resources.Requests = corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("250m"),
	}
	policy, err := resolveScalingPolicy(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if policy.MinReplicas != 1 || policy.MaxReplicas != 10 ||
		policy.TargetCPUUtilizationPercentage != 70 ||
		policy.ScaleDownStabilizationSeconds != 300 {
		t.Fatalf("autoscaling defaults = %#v", policy)
	}
}

func TestScaleToZeroDefaultsDoNotRequirePodCPU(t *testing.T) {
	endpoint, _ := testObjects()
	endpoint.Spec.Autoscaling = &duckdbv1alpha1.AutoscalingSpec{
		ScaleToZero: &duckdbv1alpha1.ScaleToZeroSpec{},
	}
	policy, err := resolveScalingPolicy(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if policy.ScaleToZero == nil ||
		policy.ScaleToZero.StartupTimeout != 2*time.Minute ||
		policy.ScaleToZero.IdleTimeout != 5*time.Minute ||
		policy.ScaleToZero.PollingInterval != time.Second ||
		policy.ScaleToZero.TargetConcurrency != 4 {
		t.Fatalf("scale-to-zero defaults = %#v", policy.ScaleToZero)
	}
}

func TestReconcileReportsMissingMetricsWithoutDroppingReadCapacity(t *testing.T) {
	endpoint, secret := testObjects()
	enableAutoscaling(endpoint, 2, 8)
	reconciler, kubeClient := testReconciler(t, endpoint, secret)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(endpoint)}
	if _, err := reconciler.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}

	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	hpaKey := types.NamespacedName{
		Namespace: endpoint.Namespace,
		Name:      autoscalerName(endpoint.Name),
	}
	if err := kubeClient.Get(t.Context(), hpaKey, hpa); err != nil {
		t.Fatal(err)
	}
	hpa.Status.Conditions = []autoscalingv2.HorizontalPodAutoscalerCondition{{
		Type:    autoscalingv2.ScalingActive,
		Status:  corev1.ConditionFalse,
		Reason:  "FailedGetResourceMetric",
		Message: "unable to get CPU metrics",
	}}
	if err := kubeClient.Status().Update(t.Context(), hpa); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}

	updated := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(t.Context(), request.NamespacedName, updated); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(updated.Status.Conditions, conditionScalingActive)
	if condition == nil || condition.Status != metav1.ConditionFalse ||
		condition.Reason != reasonMetricsUnavailable {
		t.Fatalf("scaling condition = %#v", condition)
	}
	deployment := &appsv1.Deployment{}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas < 2 {
		t.Fatalf("missing metrics removed read capacity: %#v", deployment.Spec.Replicas)
	}
}

func TestReconcileReportsUnableToScaleAsFailedScaling(t *testing.T) {
	endpoint, secret := testObjects()
	enableAutoscaling(endpoint, 2, 8)
	reconciler, kubeClient := testReconciler(t, endpoint, secret)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(endpoint)}
	if _, err := reconciler.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}

	deployment := &appsv1.Deployment{}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	deployment.Status.Replicas = 2
	deployment.Status.ObservedGeneration = deployment.Generation
	if err := kubeClient.Status().Update(t.Context(), deployment); err != nil {
		t.Fatal(err)
	}
	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	if err := kubeClient.Get(t.Context(), types.NamespacedName{
		Namespace: endpoint.Namespace,
		Name:      autoscalerName(endpoint.Name),
	}, hpa); err != nil {
		t.Fatal(err)
	}
	hpa.Status.DesiredReplicas = 2
	hpa.Status.Conditions = []autoscalingv2.HorizontalPodAutoscalerCondition{
		{
			Type:    autoscalingv2.AbleToScale,
			Status:  corev1.ConditionFalse,
			Reason:  "FailedUpdateScale",
			Message: "scale subresource update failed",
		},
		{
			Type:   autoscalingv2.ScalingActive,
			Status: corev1.ConditionTrue,
		},
	}
	if err := kubeClient.Status().Update(t.Context(), hpa); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}

	updated := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(t.Context(), request.NamespacedName, updated); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(updated.Status.Conditions, conditionScalingActive)
	if condition == nil || condition.Status != metav1.ConditionFalse ||
		condition.Reason != reasonScalingBlocked {
		t.Fatalf("unable-to-scale condition = %#v", condition)
	}
}

func TestReconcileReportsDeploymentReplicaMismatch(t *testing.T) {
	endpoint, secret := testObjects()
	enableAutoscaling(endpoint, 2, 8)
	reconciler, kubeClient := testReconciler(t, endpoint, secret)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(endpoint)}
	if _, err := reconciler.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}

	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	if err := kubeClient.Get(t.Context(), types.NamespacedName{
		Namespace: endpoint.Namespace,
		Name:      autoscalerName(endpoint.Name),
	}, hpa); err != nil {
		t.Fatal(err)
	}
	hpa.Status.DesiredReplicas = 2
	hpa.Status.Conditions = []autoscalingv2.HorizontalPodAutoscalerCondition{{
		Type:   autoscalingv2.ScalingActive,
		Status: corev1.ConditionTrue,
	}}
	if err := kubeClient.Status().Update(t.Context(), hpa); err != nil {
		t.Fatal(err)
	}
	deployment := &appsv1.Deployment{}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	deployment.Spec.Replicas = int32Ptr(4)
	if err := kubeClient.Update(t.Context(), deployment); err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	deployment.Status.Replicas = 2
	deployment.Status.ReadyReplicas = 2
	deployment.Status.ObservedGeneration = deployment.Generation
	if err := kubeClient.Status().Update(t.Context(), deployment); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}

	updated := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(t.Context(), request.NamespacedName, updated); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(updated.Status.Conditions, conditionScalingActive)
	if condition == nil || condition.Status != metav1.ConditionFalse ||
		condition.Reason != reasonReplicaCountMismatch {
		t.Fatalf("replica mismatch condition = %#v", condition)
	}
}

func TestReconcileRejectsInvalidAutoscalingBounds(t *testing.T) {
	endpoint, secret := testObjects()
	enableAutoscaling(endpoint, 4, 3)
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
		!strings.Contains(condition.Message, "must not exceed") {
		t.Fatalf("scaling validation condition = %#v", condition)
	}
}

func TestReconcileContinuesAtMinimumWhenHPAAPIIsUnavailable(t *testing.T) {
	endpoint, secret := testObjects()
	enableAutoscaling(endpoint, 2, 8)
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme,
		appsv1.AddToScheme,
		coordinationv1.AddToScheme,
		networkingv1.AddToScheme,
		duckdbv1alpha1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	kubeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&duckdbv1alpha1.DuckDBEndpoint{}, &appsv1.Deployment{}).
		WithRuntimeObjects(endpoint, secret).
		Build()
	reconciler := &EndpointReconciler{
		Client:              kubeClient,
		Scheme:              scheme,
		DefaultRuntimeImage: "ghcr.io/openeverest/plugin-duckdb:test",
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(endpoint)}
	if _, err := reconciler.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}

	updated := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(t.Context(), request.NamespacedName, updated); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(updated.Status.Conditions, conditionScalingActive)
	if condition == nil || condition.Status != metav1.ConditionFalse ||
		condition.Reason != reasonAutoscalerUnavailable {
		t.Fatalf("HPA unavailable condition = %#v", condition)
	}
	deployment := &appsv1.Deployment{}
	if err := kubeClient.Get(t.Context(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 2 {
		t.Fatalf("fallback replicas = %v", deployment.Spec.Replicas)
	}
}

func TestReconcileRollsWorkloadForConnectionSecretRotation(t *testing.T) {
	endpoint, secret := testObjects()
	secret.ResourceVersion = "1"
	secret.Data["startupSQL"] = []byte("SELECT 1;")
	secret.Data["revision"] = []byte("r1")
	reconciler, kubeClient := testReconciler(t, endpoint, secret)
	request := ctrl.Request{
		NamespacedName: types.NamespacedName{Name: endpoint.Name, Namespace: endpoint.Namespace},
	}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}

	deployment := &appsv1.Deployment{}
	if err := kubeClient.Get(context.Background(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	originalRevision := deployment.Spec.Template.Annotations["duckdb.openeverest.io/connection-revision"]

	updatedSecret := &corev1.Secret{}
	if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(secret), updatedSecret); err != nil {
		t.Fatal(err)
	}
	updatedSecret.Data["startupSQL"] = []byte("SELECT 2;")
	updatedSecret.Data["revision"] = []byte("r2")
	if err := kubeClient.Update(context.Background(), updatedSecret); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	rotatedSecret := &corev1.Secret{}
	if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(secret), rotatedSecret); err != nil {
		t.Fatal(err)
	}

	if err := kubeClient.Get(context.Background(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	rotatedRevision := deployment.Spec.Template.Annotations["duckdb.openeverest.io/connection-revision"]
	if rotatedRevision == originalRevision || rotatedRevision != "r2" {
		t.Fatalf("connection rollout revision = %q, original %q", rotatedRevision, originalRevision)
	}
	// An observation refresh rewrites the Secret without a new revision.
	rotatedSecret.Data["inventoryObservedAt"] = []byte("2026-01-01T00:00:00Z")
	if err := kubeClient.Update(context.Background(), rotatedSecret); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Get(context.Background(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	if got := deployment.Spec.Template.Annotations["duckdb.openeverest.io/connection-revision"]; got != "r2" {
		t.Fatalf("observation refresh rolled the workload to %q", got)
	}
	foundStartup := false
	for _, env := range deployment.Spec.Template.Spec.Containers[0].Env {
		if env.Name == "DUCKDB_STARTUP_SQL" {
			foundStartup = true
			if env.Value != "SELECT 2;" {
				t.Fatalf("startup SQL = %q", env.Value)
			}
		}
	}
	if !foundStartup {
		t.Fatal("startup SQL environment variable is missing")
	}

	updatedEndpoint := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(context.Background(), request.NamespacedName, updatedEndpoint); err != nil {
		t.Fatal(err)
	}
	if updatedEndpoint.Status.ResolvedTarget == nil ||
		updatedEndpoint.Status.ResolvedTarget.Revision != "r2" ||
		updatedEndpoint.Status.ResolvedTarget.SecretResourceVersion != rotatedSecret.ResourceVersion {
		t.Fatalf("resolved target = %#v", updatedEndpoint.Status.ResolvedTarget)
	}
}

func TestReconcilePreservesLastKnownGoodWorkloadForInvalidRotation(t *testing.T) {
	endpoint, secret := testObjects()
	reconciler, kubeClient := testReconciler(t, endpoint, secret)
	request := ctrl.Request{
		NamespacedName: types.NamespacedName{Name: endpoint.Name, Namespace: endpoint.Namespace},
	}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	initialDeployment := &appsv1.Deployment{}
	if err := kubeClient.Get(context.Background(), deploymentKey(endpoint), initialDeployment); err != nil {
		t.Fatal(err)
	}
	initialRevision := initialDeployment.Spec.Template.Annotations["duckdb.openeverest.io/connection-revision"]

	updatedSecret := &corev1.Secret{}
	if err := kubeClient.Get(context.Background(), types.NamespacedName{
		Name: secret.Name, Namespace: secret.Namespace,
	}, updatedSecret); err != nil {
		t.Fatal(err)
	}
	delete(updatedSecret.Data, "capabilities")
	if err := kubeClient.Update(context.Background(), updatedSecret); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}

	deployment := &appsv1.Deployment{}
	if err := kubeClient.Get(context.Background(), deploymentKey(endpoint), deployment); err != nil {
		t.Fatal(err)
	}
	if got := deployment.Spec.Template.Annotations["duckdb.openeverest.io/connection-revision"]; got != initialRevision {
		t.Fatalf("deployment revision changed from %q to %q", initialRevision, got)
	}
	service := &corev1.Service{}
	if err := kubeClient.Get(context.Background(), deploymentKey(endpoint), service); err != nil {
		t.Fatal(err)
	}
	remainingSecret := &corev1.Secret{}
	if err := kubeClient.Get(context.Background(), types.NamespacedName{
		Name: secret.Name, Namespace: secret.Namespace,
	}, remainingSecret); err != nil {
		t.Fatalf("target Secret was removed: %v", err)
	}
	authSecret := &corev1.Secret{}
	if err := kubeClient.Get(context.Background(), types.NamespacedName{
		Name: queryAuthSecretName(endpoint.Name), Namespace: endpoint.Namespace,
	}, authSecret); err != nil {
		t.Fatal(err)
	}
	updatedEndpoint := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := kubeClient.Get(context.Background(), request.NamespacedName, updatedEndpoint); err != nil {
		t.Fatal(err)
	}
	if updatedEndpoint.Status.ResolvedTarget == nil || updatedEndpoint.Status.Endpoint == "" {
		t.Fatalf("last-known-good target was not retained: %#v", updatedEndpoint.Status)
	}
	resolved := meta.FindStatusCondition(updatedEndpoint.Status.Conditions, conditionTargetResolved)
	if resolved == nil || resolved.Status != metav1.ConditionFalse || resolved.Reason != reasonInvalidContract {
		t.Fatalf("target resolved condition = %#v", resolved)
	}
}

func TestReconcilePreservesOwnedAuthSecretToken(t *testing.T) {
	endpoint, secret := testObjects()
	reconciler, kubeClient := testReconciler(t, endpoint, secret)
	request := ctrl.Request{
		NamespacedName: types.NamespacedName{Name: endpoint.Name, Namespace: endpoint.Namespace},
	}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}

	authKey := types.NamespacedName{
		Name: queryAuthSecretName(endpoint.Name), Namespace: endpoint.Namespace,
	}
	authSecret := &corev1.Secret{}
	if err := kubeClient.Get(context.Background(), authKey, authSecret); err != nil {
		t.Fatal(err)
	}
	token := string(authSecret.Data[authTokenKey])

	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Get(context.Background(), authKey, authSecret); err != nil {
		t.Fatal(err)
	}
	if got := string(authSecret.Data[authTokenKey]); got != token {
		t.Fatalf("auth token changed from %q to %q", token, got)
	}
}

func TestReconcileRefusesUnownedAuthSecret(t *testing.T) {
	endpoint, secret := testObjects()
	conflict := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      queryAuthSecretName(endpoint.Name),
			Namespace: endpoint.Namespace,
		},
		Data: map[string][]byte{authTokenKey: []byte("keep-existing")},
	}
	reconciler, kubeClient := testReconciler(t, endpoint, secret, conflict)

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: endpoint.Name, Namespace: endpoint.Namespace},
	})
	if err == nil || !strings.Contains(err.Error(), "already exists and is not owned") {
		t.Fatalf("error = %v", err)
	}
	existing := &corev1.Secret{}
	if getErr := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(conflict), existing); getErr != nil {
		t.Fatal(getErr)
	}
	if string(existing.Data[authTokenKey]) != "keep-existing" || len(existing.OwnerReferences) != 0 {
		t.Fatalf("conflicting auth Secret was adopted or modified: %#v", existing)
	}
}

func TestReconcileRefusesUnownedWorkloadName(t *testing.T) {
	endpoint, secret := testObjects()
	conflict := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: workloadName(endpoint.Name), Namespace: endpoint.Namespace,
	}}
	reconciler, kubeClient := testReconciler(t, endpoint, secret, conflict)

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: endpoint.Name, Namespace: endpoint.Namespace},
	})
	if err == nil {
		t.Fatal("expected unowned workload conflict")
	}
	existing := &appsv1.Deployment{}
	if getErr := kubeClient.Get(context.Background(), deploymentKey(endpoint), existing); getErr != nil {
		t.Fatal(getErr)
	}
	if len(existing.OwnerReferences) != 0 {
		t.Fatalf("conflicting workload was adopted: %#v", existing.OwnerReferences)
	}
}

func TestOwnedAuthSecretEnqueuesEndpoint(t *testing.T) {
	endpoint, secret := testObjects()
	reconciler, _ := testReconciler(t, endpoint, secret)
	auth := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name:      queryAuthSecretName(endpoint.Name),
		Namespace: endpoint.Namespace,
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: duckdbv1alpha1.GroupVersion.String(),
			Kind:       "DuckDBEndpoint",
			Name:       endpoint.Name,
			Controller: boolPtr(true),
		}},
	}}
	requests := reconciler.endpointsForSecret(context.Background(), auth)
	if len(requests) != 1 || requests[0].NamespacedName != client.ObjectKeyFromObject(endpoint) {
		t.Fatalf("requests = %#v", requests)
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
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := autoscalingv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := networkingv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := duckdbv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kedaObject := &unstructured.Unstructured{}
	kedaObject.SetGroupVersionKind(kedaScaledObjectGVK)
	kedaList := &unstructured.UnstructuredList{}
	kedaList.SetGroupVersionKind(kedaScaledObjectGVK.GroupVersion().WithKind("ScaledObjectList"))
	scheme.AddKnownTypeWithName(kedaScaledObjectGVK, kedaObject)
	scheme.AddKnownTypeWithName(
		kedaScaledObjectGVK.GroupVersion().WithKind("ScaledObjectList"),
		kedaList,
	)
	builder := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&duckdbv1alpha1.DuckDBEndpoint{},
			&appsv1.Deployment{},
			&autoscalingv2.HorizontalPodAutoscaler{},
		).
		WithRuntimeObjects(objects...)
	kubeClient := builder.Build()
	return &EndpointReconciler{
		Client:              kubeClient,
		Scheme:              scheme,
		DefaultRuntimeImage: "ghcr.io/openeverest/plugin-duckdb:test",
	}, kubeClient
}

func enableAutoscaling(endpoint *duckdbv1alpha1.DuckDBEndpoint, minReplicas, maxReplicas int32) {
	endpoint.Spec.Autoscaling = &duckdbv1alpha1.AutoscalingSpec{
		MinReplicas: minReplicas,
		MaxReplicas: maxReplicas,
	}
	endpoint.Spec.PodTemplate.Resources.Requests = corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("250m"),
	}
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
