package controller

import (
	"context"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

func TestJobReconcilerCreatesOneShotRunner(t *testing.T) {
	job, endpoint := testJobObjects()
	reconciler, kube := testJobReconciler(t, job, endpoint)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}
	reconcileJobTwice(t, reconciler, request)

	run := &batchv1.Job{}
	if err := kube.Get(context.Background(), types.NamespacedName{
		Namespace: job.Namespace,
		Name:      oneShotJobName(job),
	}, run); err != nil {
		t.Fatal(err)
	}
	container := run.Spec.Template.Spec.Containers[0]
	if len(container.Command) != 1 || container.Command[0] != "/job-runner" {
		t.Fatalf("job command = %v", container.Command)
	}
	env := envMap(container.Env)
	if env["DUCKDB_JOB_SQL"] != job.Spec.SQL ||
		env["DUCKDB_ENDPOINT_URL"] != "http://"+endpoint.Status.Endpoint ||
		env["DUCKDB_JOB_IDEMPOTENCY_KEY"] != oneShotJobName(job) {
		t.Fatalf("job env = %#v", env)
	}
	if run.Spec.Template.Spec.Volumes[0].Secret == nil ||
		run.Spec.Template.Spec.Volumes[0].Secret.SecretName != endpoint.Status.QuerySecretRef.Name {
		t.Fatalf("job auth volume = %#v", run.Spec.Template.Spec.Volumes)
	}
}

func TestJobReconcilerCreatesScheduledForbidConcurrentCronJob(t *testing.T) {
	job, endpoint := testJobObjects()
	job.Spec.Schedule = "*/15 * * * *"
	reconciler, kube := testJobReconciler(t, job, endpoint)
	reconcileJobTwice(t, reconciler, ctrl.Request{
		NamespacedName: client.ObjectKeyFromObject(job),
	})

	cronJob := &batchv1.CronJob{}
	if err := kube.Get(context.Background(), types.NamespacedName{
		Namespace: job.Namespace,
		Name:      scheduledJobName(job),
	}, cronJob); err != nil {
		t.Fatal(err)
	}
	if cronJob.Spec.Schedule != job.Spec.Schedule ||
		cronJob.Spec.ConcurrencyPolicy != batchv1.ForbidConcurrent {
		t.Fatalf("cron job spec = %#v", cronJob.Spec)
	}
	if cronJob.Spec.JobTemplate.Labels[jobLabel] != job.Name {
		t.Fatalf("cron job labels = %#v", cronJob.Spec.JobTemplate.Labels)
	}
}

func TestJobReconcilerRejectsReadOnlyEndpoint(t *testing.T) {
	job, endpoint := testJobObjects()
	endpoint.Spec.AccessMode = duckdbv1alpha1.AccessModeReadOnly
	reconciler, kube := testJobReconciler(t, job, endpoint)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}
	reconcileJobTwice(t, reconciler, request)

	updated := &duckdbv1alpha1.DuckDBJob{}
	if err := kube.Get(context.Background(), request.NamespacedName, updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Phase != duckdbv1alpha1.DuckDBJobFailed ||
		!strings.Contains(updated.Status.Message, "ReadWrite") {
		t.Fatalf("job status = %#v", updated.Status)
	}
}

func TestConfigureRunJobRejectsInvalidParameters(t *testing.T) {
	job, endpoint := testJobObjects()
	job.Spec.Parameters = &runtime.RawExtension{Raw: []byte(`{"not":"an array"}`)}
	run := &batchv1.Job{}
	if err := configureRunJob(job, endpoint, run, "runtime:test"); err == nil {
		t.Fatal("non-array parameters were accepted")
	}
}

func testJobObjects() (*duckdbv1alpha1.DuckDBJob, *duckdbv1alpha1.DuckDBEndpoint) {
	job := &duckdbv1alpha1.DuckDBJob{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "postgres-import",
			Namespace:  "data",
			Generation: 2,
			UID:        "job-uid",
		},
		Spec: duckdbv1alpha1.DuckDBJobSpec{
			EndpointRef: corev1.LocalObjectReference{Name: "lake-writer"},
			SQL:         "INSERT INTO lake.events VALUES ($1)",
			Parameters:  &runtime.RawExtension{Raw: []byte(`[1]`)},
			Retries:     3,
		},
	}
	endpoint := &duckdbv1alpha1.DuckDBEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: "lake-writer", Namespace: "data"},
		Spec: duckdbv1alpha1.DuckDBEndpointSpec{
			AccessMode: duckdbv1alpha1.AccessModeReadWrite,
		},
		Status: duckdbv1alpha1.DuckDBEndpointStatus{
			Endpoint:       "lake-writer-duckdb.data.svc:8080",
			QuerySecretRef: &corev1.LocalObjectReference{Name: "lake-writer-auth"},
		},
	}
	return job, endpoint
}

func testJobReconciler(
	t *testing.T,
	objects ...runtime.Object,
) (*JobReconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme,
		batchv1.AddToScheme,
		duckdbv1alpha1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	kube := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&duckdbv1alpha1.DuckDBJob{}).
		WithRuntimeObjects(objects...).
		Build()
	return &JobReconciler{
		Client:          kube,
		Scheme:          scheme,
		DefaultJobImage: "ghcr.io/openeverest/plugin-duckdb:test",
	}, kube
}

func reconcileJobTwice(t *testing.T, reconciler *JobReconciler, request ctrl.Request) {
	t.Helper()
	for range 2 {
		if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
			t.Fatal(err)
		}
	}
}

func envMap(values []corev1.EnvVar) map[string]string {
	result := make(map[string]string, len(values))
	for _, value := range values {
		result[value.Name] = value.Value
	}
	return result
}
