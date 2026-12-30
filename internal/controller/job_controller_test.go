package controller

import (
	"context"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	if runEnv(container.Env, "DUCKDB_JOB_RUN").ValueFrom != nil {
		t.Fatal("one-shot job idempotency was suffixed with the Kubernetes Job name")
	}
	if run.Spec.Template.Spec.Volumes[0].Secret == nil ||
		run.Spec.Template.Spec.Volumes[0].Secret.SecretName != endpoint.Status.QuerySecretRef.Name {
		t.Fatalf("job auth volume = %#v", run.Spec.Template.Spec.Volumes)
	}
	policy := &networkingv1.NetworkPolicy{}
	if err := kube.Get(context.Background(), types.NamespacedName{
		Namespace: job.Namespace,
		Name:      workloadLikeName(job.Name, "-runner-egress"),
	}, policy); err != nil {
		t.Fatal(err)
	}
	if len(policy.Spec.Egress) != 2 ||
		len(policy.Spec.Egress[1].To) != 1 ||
		policy.Spec.Egress[1].To[0].PodSelector.MatchLabels[endpointLabel] !=
			workloadName(endpoint.Name) {
		t.Fatalf("runner egress policy = %#v", policy.Spec)
	}
	events := &eventsv1.EventList{}
	if err := kube.List(context.Background(), events, client.InNamespace(job.Namespace)); err != nil {
		t.Fatal(err)
	}
	if len(events.Items) == 0 ||
		events.Items[0].Reason != "PhaseChanged" ||
		strings.Contains(events.Items[0].Note, job.Spec.SQL) {
		t.Fatalf("job audit events = %#v", events.Items)
	}
}

func TestJobReconcilerDoesNotMutateTerminalRunAndReleasesQuota(t *testing.T) {
	job, endpoint := testJobObjects()
	reconciler, kube := testJobReconciler(t, job, endpoint)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}
	reconcileJobTwice(t, reconciler, request)

	run := &batchv1.Job{}
	key := types.NamespacedName{Namespace: job.Namespace, Name: oneShotJobName(job)}
	if err := kube.Get(t.Context(), key, run); err != nil {
		t.Fatal(err)
	}
	originalImage := run.Spec.Template.Spec.Containers[0].Image
	run.Status.Conditions = []batchv1.JobCondition{{
		Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
	}}
	if err := kube.Status().Update(t.Context(), run); err != nil {
		t.Fatal(err)
	}

	reconciler.DefaultJobImage = "ghcr.io/openeverest/plugin-duckdb:new"
	for range 2 {
		if _, err := reconciler.Reconcile(t.Context(), request); err != nil {
			t.Fatal(err)
		}
	}
	if err := kube.Get(t.Context(), key, run); err != nil {
		t.Fatal(err)
	}
	if got := run.Spec.Template.Spec.Containers[0].Image; got != originalImage {
		t.Fatalf("terminal Job image changed from %q to %q", originalImage, got)
	}
	leases := &coordinationv1.LeaseList{}
	if err := kube.List(t.Context(), leases, client.InNamespace(job.Namespace)); err != nil {
		t.Fatal(err)
	}
	if len(leases.Items) != 0 {
		t.Fatalf("terminal Job retained %d quota leases", len(leases.Items))
	}
}

func TestJobReconcilerReleasesStaleQuotaBeforeOneShotReservation(t *testing.T) {
	job, endpoint := testJobObjects()
	job.Generation = 2
	endpoint.Spec.Quotas.MaxConcurrentJobs = 1
	reconciler, kube := testJobReconciler(t, job, endpoint)

	oldRun := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name:      workloadLikeName(job.Name, "-run-1"),
		Namespace: job.Namespace,
		Labels: map[string]string{
			jobLabel: job.Name,
		},
	}}
	oldRun.Status.Conditions = []batchv1.JobCondition{{
		Type: batchv1.JobComplete, Status: corev1.ConditionTrue,
	}}
	currentRun := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name:      oneShotJobName(job),
		Namespace: job.Namespace,
		Labels: map[string]string{
			jobLabel: job.Name,
		},
	}}
	currentRun.Status.Conditions = oldRun.Status.Conditions
	if err := kube.Create(t.Context(), oldRun); err != nil {
		t.Fatal(err)
	}
	if err := kube.Create(t.Context(), currentRun); err != nil {
		t.Fatal(err)
	}
	if err := kube.Status().Update(t.Context(), oldRun); err != nil {
		t.Fatal(err)
	}
	if err := kube.Status().Update(t.Context(), currentRun); err != nil {
		t.Fatal(err)
	}

	if _, held, err := reconciler.reserveJobRun(
		t.Context(), job, endpoint, oldRun.Name,
	); err != nil {
		t.Fatal(err)
	} else if !held {
		t.Fatal("old completed run did not occupy the quota slot")
	}

	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}
	for range 2 {
		if _, err := reconciler.Reconcile(t.Context(), request); err != nil {
			t.Fatal(err)
		}
	}
	updated := &duckdbv1alpha1.DuckDBJob{}
	if err := kube.Get(t.Context(), request.NamespacedName, updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Phase != duckdbv1alpha1.DuckDBJobSucceeded {
		t.Fatalf("terminal job phase = %q, message = %q",
			updated.Status.Phase, updated.Status.Message)
	}
	leases := &coordinationv1.LeaseList{}
	if err := kube.List(t.Context(), leases, client.InNamespace(job.Namespace)); err != nil {
		t.Fatal(err)
	}
	if len(leases.Items) != 0 {
		t.Fatalf("completed runs retained %d quota leases", len(leases.Items))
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
	if cronJob.Spec.JobTemplate.Spec.Suspend == nil ||
		!*cronJob.Spec.JobTemplate.Spec.Suspend {
		t.Fatal("scheduled run is not suspended until a quota slot is reserved")
	}
	if cronJob.Spec.JobTemplate.Labels[jobLabel] != job.Name {
		t.Fatalf("cron job labels = %#v", cronJob.Spec.JobTemplate.Labels)
	}
	if runEnv(cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Env,
		"DUCKDB_JOB_RUN").ValueFrom == nil {
		t.Fatal("scheduled job run identity is not available to the runner")
	}
}

func TestJobReconcilerRunsOnRequestAndReportsSQLError(t *testing.T) {
	job, endpoint := testJobObjects()
	job.Name = "a-scheduled-job-name-longer-than-a-cronjob-allows"
	job.Spec.Schedule = "0 2 * * *"
	job.Annotations = map[string]string{duckdbv1alpha1.RunRequestedAnnotation: "1"}
	reconciler, kube := testJobReconciler(t, job, endpoint)
	reconciler.PodReader = kube
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}
	reconcileJobTwice(t, reconciler, request)

	if len(scheduledJobName(job)) > 52 {
		t.Fatalf("cron job name %q is too long", scheduledJobName(job))
	}
	runs := &batchv1.JobList{}
	if err := kube.List(context.Background(), runs, client.InNamespace(job.Namespace)); err != nil ||
		len(runs.Items) != 1 {
		t.Fatalf("runs = %d, err = %v", len(runs.Items), err)
	}
	run := &runs.Items[0]
	if owner := metav1.GetControllerOf(run); owner == nil || owner.Kind != "CronJob" {
		t.Fatalf("owner = %#v", owner)
	}
	updated := &duckdbv1alpha1.DuckDBJob{}
	if err := kube.Get(context.Background(), request.NamespacedName, updated); err != nil ||
		updated.Annotations[duckdbv1alpha1.RunRequestedAnnotation] != "" {
		t.Fatalf("request not cleared: %v", err)
	}

	run.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	if err := kube.Status().Update(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "run-pod", Namespace: job.Namespace,
			Labels: map[string]string{"batch.kubernetes.io/job-name": run.Name},
		},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 1, Message: "Catalog Error: missing table",
			}},
		}}},
	}
	if err := kube.Create(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if err := kube.Get(context.Background(), request.NamespacedName, updated); err != nil ||
		updated.Status.Message != "Catalog Error: missing table" {
		t.Fatalf("message = %q, err = %v", updated.Status.Message, err)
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

func TestJobReconcilerWaitsForReadyEndpoint(t *testing.T) {
	job, endpoint := testJobObjects()
	endpoint.Status.Conditions = nil
	reconciler, kube := testJobReconciler(t, job, endpoint)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}
	for range 2 {
		if _, err := reconciler.Reconcile(t.Context(), request); err != nil {
			t.Fatal(err)
		}
	}

	updated := &duckdbv1alpha1.DuckDBJob{}
	if err := kube.Get(t.Context(), request.NamespacedName, updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.Phase != duckdbv1alpha1.DuckDBJobPending ||
		updated.Status.Message != "waiting for endpoint to become ready" {
		t.Fatalf("job status = %#v", updated.Status)
	}
	run := &batchv1.Job{}
	if err := kube.Get(t.Context(), types.NamespacedName{
		Namespace: job.Namespace, Name: oneShotJobName(job),
	}, run); !apierrors.IsNotFound(err) {
		t.Fatalf("run was created before endpoint readiness: %v", err)
	}
}

func TestJobQuotaAvailableBlocksEndpointOverload(t *testing.T) {
	job, endpoint := testJobObjects()
	endpoint.Spec.Quotas.MaxConcurrentJobs = 1
	reconciler, _ := testJobReconciler(t, job, endpoint)
	_, first, err := reconciler.reserveJobRun(context.Background(), job, endpoint, "other-run")
	if err != nil {
		t.Fatal(err)
	}
	if !first {
		t.Fatal("first reservation failed")
	}
	_, available, err := reconciler.reserveJobRun(
		context.Background(), job, endpoint, "second-run",
	)
	if err != nil {
		t.Fatal(err)
	}
	if available {
		t.Fatal("endpoint overload was accepted")
	}
}

func TestConcurrentScheduledReconcilesReserveOneRun(t *testing.T) {
	jobA, endpoint := testJobObjects()
	jobA.Spec.Schedule = "*/5 * * * *"
	jobA.Finalizers = []string{jobFinalizer}
	jobA.Spec.Connector = nil
	jobB := jobA.DeepCopy()
	jobB.Name = "import-b"
	jobB.ResourceVersion = ""
	runA := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "schedule-a-1", Namespace: jobA.Namespace,
		Labels: map[string]string{jobLabel: jobA.Name, endpointLabel: endpoint.Name},
	}, Spec: batchv1.JobSpec{Suspend: boolPtr(true)}}
	runB := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "schedule-b-1", Namespace: jobB.Namespace,
		Labels: map[string]string{jobLabel: jobB.Name, endpointLabel: endpoint.Name},
	}, Spec: batchv1.JobSpec{Suspend: boolPtr(true)}}
	endpoint.Spec.Quotas.MaxConcurrentJobs = 1
	reconciler, kube := testJobReconciler(t, jobA, jobB, endpoint, runA, runB)
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, job := range []*duckdbv1alpha1.DuckDBJob{jobA, jobB} {
		go func(job *duckdbv1alpha1.DuckDBJob) {
			<-start
			_, err := reconciler.Reconcile(t.Context(), ctrl.Request{
				NamespacedName: client.ObjectKeyFromObject(job),
			})
			errs <- err
		}(job)
	}
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	active := 0
	for _, name := range []string{runA.Name, runB.Name} {
		updated := &batchv1.Job{}
		if err := kube.Get(t.Context(), types.NamespacedName{
			Namespace: jobA.Namespace, Name: name,
		}, updated); err != nil {
			t.Fatal(err)
		}
		if updated.Spec.Suspend == nil || !*updated.Spec.Suspend {
			active++
		}
	}
	if active != 1 {
		t.Fatalf("running scheduled jobs = %d", active)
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

func TestConfigureRunJobMountsOnlyConnectorSecretKey(t *testing.T) {
	job, endpoint := testJobObjects()
	job.Spec.SQL = ""
	job.Spec.Parameters = nil
	job.Spec.Connector = &duckdbv1alpha1.DuckDBJobConnector{
		Type:      duckdbv1alpha1.DuckDBJobConnectorPostgres,
		SecretRef: &corev1.LocalObjectReference{Name: "source-db"},
		Postgres: &duckdbv1alpha1.PostgresConnector{
			ConnectionKey: "connection-uri",
			Schema:        "public",
			Table:         "events",
		},
		Destination: duckdbv1alpha1.DuckDBJobDestination{Table: "events"},
	}
	run := &batchv1.Job{}
	if err := configureRunJob(job, endpoint, run, "runtime:test"); err != nil {
		t.Fatal(err)
	}
	source := run.Spec.Template.Spec.Volumes[1].Secret
	if source.SecretName != "source-db" ||
		len(source.Items) != 1 ||
		source.Items[0].Key != "connection-uri" ||
		source.Items[0].Path != "connection-uri" ||
		source.Items[0].Mode == nil ||
		*source.Items[0].Mode != 0o444 {
		t.Fatalf("source Secret volume = %#v", source)
	}
	if links := run.Spec.Template.Spec.EnableServiceLinks; links == nil || *links {
		t.Fatalf("job enableServiceLinks = %v, want false", links)
	}
	security := run.Spec.Template.Spec.SecurityContext
	if security == nil ||
		security.RunAsNonRoot == nil ||
		!*security.RunAsNonRoot ||
		security.FSGroup != nil ||
		security.SeccompProfile == nil ||
		security.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("job security context = %#v", run.Spec.Template.Spec.SecurityContext)
	}
	if run.Spec.Template.Spec.Volumes[0].Secret.Items[0].Mode == nil ||
		*run.Spec.Template.Spec.Volumes[0].Secret.Items[0].Mode != 0o444 {
		t.Fatalf("auth Secret item mode = %#v", run.Spec.Template.Spec.Volumes[0].Secret.Items)
	}
	env := envMap(run.Spec.Template.Spec.Containers[0].Env)
	if env["DUCKDB_JOB_SQL"] != "" ||
		strings.Contains(env["DUCKDB_JOB_CONNECTOR"], "postgresql://") {
		t.Fatalf("connector env leaked source data: %#v", env)
	}
}

func TestValidateJobSpecConnectorShapes(t *testing.T) {
	base := duckdbv1alpha1.DuckDBJobSpec{
		Connector: &duckdbv1alpha1.DuckDBJobConnector{
			Destination: duckdbv1alpha1.DuckDBJobDestination{Table: "events"},
		},
	}
	for _, connector := range []duckdbv1alpha1.DuckDBJobConnector{
		{
			Type:      duckdbv1alpha1.DuckDBJobConnectorPostgres,
			SecretRef: &corev1.LocalObjectReference{Name: "source"},
			Postgres: &duckdbv1alpha1.PostgresConnector{
				Schema: "public;drop",
				Table:  "events",
			},
			Destination: base.Connector.Destination,
		},
		{
			Type:        duckdbv1alpha1.DuckDBJobConnectorParquet,
			Parquet:     &duckdbv1alpha1.ParquetConnector{},
			Destination: base.Connector.Destination,
		},
	} {
		spec := base
		spec.Connector = &connector
		if err := validateJobSpec(spec); err == nil {
			t.Fatalf("invalid connector accepted: %#v", connector)
		}
	}
}

func TestValidateJobSpecDataMovementSafety(t *testing.T) {
	validCSV := duckdbv1alpha1.DuckDBJobSpec{
		Connector: &duckdbv1alpha1.DuckDBJobConnector{
			Type: duckdbv1alpha1.DuckDBJobConnectorCSV,
			CSV: &duckdbv1alpha1.FileConnector{
				URI:          "https://data.example/events.csv",
				AllowedHosts: []string{"data.example"},
				MaxRows:      1000,
				Delimiter:    ",",
				JSONFormat:   "",
			},
			Destination: duckdbv1alpha1.DuckDBJobDestination{
				Table: "events",
				Mode:  duckdbv1alpha1.DuckDBJobDestinationCreate,
			},
		},
	}
	if err := validateJobSpec(validCSV); err != nil {
		t.Fatal(err)
	}

	invalid := []duckdbv1alpha1.DuckDBJobConnector{
		{
			Type: duckdbv1alpha1.DuckDBJobConnectorCSV,
			CSV: &duckdbv1alpha1.FileConnector{
				URI:       "https://data.example/../secret.csv",
				Delimiter: ",",
			},
			Destination: validCSV.Connector.Destination,
		},
		{
			Type: duckdbv1alpha1.DuckDBJobConnectorExport,
			Export: &duckdbv1alpha1.ExportConnector{
				URI:    "https://example.com/events.csv",
				Format: duckdbv1alpha1.DuckDBExportCSV,
			},
			Destination: validCSV.Connector.Destination,
		},
		{
			Type: duckdbv1alpha1.DuckDBJobConnectorPostgres,
			SecretRef: &corev1.LocalObjectReference{
				Name: "source",
			},
			Postgres: &duckdbv1alpha1.PostgresConnector{
				Schema: "public",
				Table:  "events",
				Incremental: &duckdbv1alpha1.PostgresIncremental{
					WatermarkColumn:        "id",
					TieBreakerColumn:       "event_uuid",
					CheckpointKey:          "events",
					WatermarkType:          duckdbv1alpha1.DuckDBJobWatermarkBigInt,
					InitialValue:           "0",
					InitialTieBreakerValue: "0",
				},
			},
			Destination: duckdbv1alpha1.DuckDBJobDestination{Table: "events"},
		},
	}
	for _, connector := range invalid {
		spec := duckdbv1alpha1.DuckDBJobSpec{Connector: &connector}
		if err := validateJobSpec(spec); err == nil {
			t.Fatalf("unsafe connector accepted: %#v", connector)
		}
	}
}

func TestValidateJobSpecAllowsIncrementalMerge(t *testing.T) {
	spec := duckdbv1alpha1.DuckDBJobSpec{
		Connector: &duckdbv1alpha1.DuckDBJobConnector{
			Type: duckdbv1alpha1.DuckDBJobConnectorPostgres,
			SecretRef: &corev1.LocalObjectReference{
				Name: "source",
			},
			Postgres: &duckdbv1alpha1.PostgresConnector{
				Schema: "public",
				Table:  "accounts",
				Incremental: &duckdbv1alpha1.PostgresIncremental{
					WatermarkColumn:        "updated_at",
					TieBreakerColumn:       "id",
					TieBreakerType:         duckdbv1alpha1.DuckDBJobWatermarkBigInt,
					CheckpointKey:          "accounts",
					WatermarkType:          duckdbv1alpha1.DuckDBJobWatermarkTimestamp,
					InitialValue:           "1970-01-01T00:00:00Z",
					InitialTieBreakerValue: "0",
					MergeColumns:           []string{"tenant_id", "id"},
				},
			},
			Destination: duckdbv1alpha1.DuckDBJobDestination{
				Schema: "lake",
				Table:  "accounts",
				Mode:   duckdbv1alpha1.DuckDBJobDestinationMerge,
			},
		},
	}
	if err := validateJobSpec(spec); err != nil {
		t.Fatal(err)
	}
	spec.Connector.Postgres.Incremental.MergeColumns = []string{"tenant_id;drop"}
	if err := validateJobSpec(spec); err == nil {
		t.Fatal("unsafe incremental merge columns were accepted")
	}
}

func TestConfigureRunJobProjectsOnlyCSVSecretURIKey(t *testing.T) {
	job, endpoint := testJobObjects()
	job.Spec.SQL = ""
	job.Spec.Parameters = nil
	job.Spec.Connector = &duckdbv1alpha1.DuckDBJobConnector{
		Type:      duckdbv1alpha1.DuckDBJobConnectorCSV,
		SecretRef: &corev1.LocalObjectReference{Name: "source-csv"},
		CSV: &duckdbv1alpha1.FileConnector{
			URIKey:  "signed-url",
			MaxRows: 50,
		},
		Destination: duckdbv1alpha1.DuckDBJobDestination{
			Table: "events",
			Mode:  duckdbv1alpha1.DuckDBJobDestinationAppend,
		},
	}
	run := &batchv1.Job{}
	if err := configureRunJob(job, endpoint, run, "runtime:test"); err != nil {
		t.Fatal(err)
	}
	items := run.Spec.Template.Spec.Volumes[1].Secret.Items
	if len(items) != 1 || items[0].Key != "signed-url" {
		t.Fatalf("projected Secret keys = %#v", items)
	}
	env := envMap(run.Spec.Template.Spec.Containers[0].Env)
	if strings.Contains(env["DUCKDB_JOB_CONNECTOR"], "https://") ||
		strings.Contains(env["DUCKDB_JOB_CONNECTOR"], "signature") {
		t.Fatalf("connector environment leaked a URI: %q", env["DUCKDB_JOB_CONNECTOR"])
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
		ObjectMeta: metav1.ObjectMeta{Name: "lake-writer", Namespace: "data", Generation: 1},
		Spec: duckdbv1alpha1.DuckDBEndpointSpec{
			AccessMode: duckdbv1alpha1.AccessModeReadWrite,
		},
		Status: duckdbv1alpha1.DuckDBEndpointStatus{
			Endpoint:        "lake-writer-duckdb.data.svc:8080",
			QuerySecretRef:  &corev1.LocalObjectReference{Name: "lake-writer-auth"},
			ReadyReplicas:   1,
			DesiredReplicas: 1,
			Conditions: []metav1.Condition{{
				Type: conditionReady, Status: metav1.ConditionTrue, ObservedGeneration: 1,
			}},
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
		eventsv1.AddToScheme,
		coordinationv1.AddToScheme,
		networkingv1.AddToScheme,
		duckdbv1alpha1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	kube := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&duckdbv1alpha1.DuckDBJob{}, &batchv1.Job{}).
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

func runEnv(values []corev1.EnvVar, name string) corev1.EnvVar {
	for _, value := range values {
		if value.Name == name {
			return value
		}
	}
	return corev1.EnvVar{}
}
