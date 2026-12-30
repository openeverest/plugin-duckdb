package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/quota"
)

const (
	jobEndpointIndex       = ".spec.endpointRef.name"
	jobLabel               = "duckdb.openeverest.io/job"
	jobRunLabel            = "duckdb.openeverest.io/run"
	jobConditionReady      = "Ready"
	jobFinalizer           = "duckdb.openeverest.io/job-cleanup"
	defaultJobRetries      = int32(2)
	defaultJobTimeout      = 30 * time.Minute
	reasonJobQuotaExceeded = "JobQuotaExceeded"
)

type JobReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	DefaultJobImage string
	Recorder        record.EventRecorder
	// PodReader reads runner pods without caching every pod in the cluster.
	PodReader client.Reader
}

// +kubebuilder:rbac:groups="",resources=pods,verbs=list
// +kubebuilder:rbac:groups=duckdb.openeverest.io,resources=duckdbjobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=duckdb.openeverest.io,resources=duckdbjobs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=duckdb.openeverest.io,resources=duckdbjobs/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs;cronjobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create

func (r *JobReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	job := &duckdbv1alpha1.DuckDBJob{}
	if err := r.Get(ctx, req.NamespacedName, job); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	original := job.DeepCopy()
	if !job.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(job, jobFinalizer) {
			controllerutil.RemoveFinalizer(job, jobFinalizer)
			if err := r.Update(ctx, job); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}
	if !controllerutil.ContainsFinalizer(job, jobFinalizer) {
		controllerutil.AddFinalizer(job, jobFinalizer)
		if err := r.Update(ctx, job); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	if err := validateJobSpec(job.Spec); err != nil {
		return r.jobFailure(ctx, original, job, err.Error())
	}
	if job.Spec.Schedule != "" {
		parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
		if _, err := parser.Parse(job.Spec.Schedule); err != nil {
			return r.jobFailure(ctx, original, job, "invalid cron schedule: "+err.Error())
		}
	}

	endpoint := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := r.Get(ctx, types.NamespacedName{
		Namespace: job.Namespace,
		Name:      job.Spec.EndpointRef.Name,
	}, endpoint); err != nil {
		if apierrors.IsNotFound(err) {
			return r.jobFailure(ctx, original, job, fmt.Sprintf("endpoint %q was not found", job.Spec.EndpointRef.Name))
		}
		return ctrl.Result{}, err
	}
	if endpoint.Status.Endpoint == "" || endpoint.Status.QuerySecretRef == nil ||
		!endpointReadyForJobs(endpoint) {
		return r.jobEndpointPending(ctx, original, job)
	}
	if endpoint.Spec.AccessMode != duckdbv1alpha1.AccessModeReadWrite {
		return r.jobFailure(ctx, original, job, "jobs require a ReadWrite endpoint")
	}

	if job.Spec.Schedule == "" && !job.Spec.Suspend {
		terminal, err := r.oneShotRunTerminal(ctx, job)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !terminal {
			_, held, err := r.reserveJobRun(ctx, job, endpoint, oneShotJobName(job))
			if err != nil {
				return ctrl.Result{}, err
			}
			if !held {
				return r.jobQuotaBlocked(ctx, original, job)
			}
		}
	}

	if job.Spec.Schedule != "" {
		if err := r.reconcileCronJob(ctx, job, endpoint); err != nil {
			return ctrl.Result{}, err
		}
		if requested := job.Annotations[duckdbv1alpha1.RunRequestedAnnotation]; requested != "" {
			return ctrl.Result{Requeue: true}, r.startRequestedRun(ctx, job, endpoint, requested)
		}
	} else if err := r.reconcileOneShotJob(ctx, job, endpoint); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.reconcileRunnerNetworkPolicy(ctx, job, endpoint); err != nil {
		return ctrl.Result{}, err
	}

	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs,
		client.InNamespace(job.Namespace),
		client.MatchingLabels{jobLabel: job.Name},
	); err != nil {
		return ctrl.Result{}, err
	}
	sort.Slice(jobs.Items, func(i, j int) bool {
		return jobs.Items[i].CreationTimestamp.Before(&jobs.Items[j].CreationTimestamp)
	})
	job.Status.ObservedGeneration = job.Generation
	job.Status.RunCount = int32(len(jobs.Items))
	job.Status.SucceededRuns = 0
	job.Status.FailedRuns = 0
	job.Status.ActiveRun = ""
	quotaBlocked := false
	for i := range jobs.Items {
		run := &jobs.Items[i]
		terminal := jobComplete(run) || jobFailed(run)
		if terminal {
			_ = r.releaseJobRun(ctx, job, endpoint, run.Name)
		} else if job.Spec.Schedule != "" {
			_, held, err := r.reserveJobRun(ctx, job, endpoint, run.Name)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !held {
				quotaBlocked = true
				if run.Spec.Suspend == nil || !*run.Spec.Suspend {
					patch := client.MergeFrom(run.DeepCopy())
					run.Spec.Suspend = boolPtr(true)
					if err := r.Patch(ctx, run, patch); err != nil {
						return ctrl.Result{}, err
					}
				}
			} else if run.Spec.Suspend == nil || *run.Spec.Suspend {
				patch := client.MergeFrom(run.DeepCopy())
				run.Spec.Suspend = boolPtr(false)
				if err := r.Patch(ctx, run, patch); err != nil {
					return ctrl.Result{}, err
				}
			}
		}
		job.Status.LastRun = run.Name
		if run.Status.StartTime != nil {
			job.Status.LastStartTime = run.Status.StartTime
		}
		if run.Status.CompletionTime != nil {
			job.Status.LastCompletionTime = run.Status.CompletionTime
		}
		switch {
		case jobComplete(run):
			job.Status.SucceededRuns++
		case jobFailed(run):
			job.Status.FailedRuns++
		default:
			job.Status.ActiveRun = run.Name
		}
	}
	job.Status.Phase = duckdbv1alpha1.DuckDBJobPending
	job.Status.Message = "waiting for a run"
	if job.Spec.Suspend {
		job.Status.Phase = duckdbv1alpha1.DuckDBJobSuspended
		job.Status.Message = "job execution is suspended"
	} else if quotaBlocked {
		job.Status.Phase = duckdbv1alpha1.DuckDBJobPending
		job.Status.Message = "waiting for endpoint job concurrency quota"
	} else if job.Status.ActiveRun != "" {
		job.Status.Phase = duckdbv1alpha1.DuckDBJobRunning
		job.Status.Message = "job run is active"
	} else if len(jobs.Items) > 0 {
		last := &jobs.Items[len(jobs.Items)-1]
		switch {
		case jobComplete(last):
			job.Status.Phase = duckdbv1alpha1.DuckDBJobSucceeded
			job.Status.Message = "last job run completed"
		case jobFailed(last):
			job.Status.Phase = duckdbv1alpha1.DuckDBJobFailed
			job.Status.Message = r.runFailureMessage(ctx, job, last)
		}
	}
	meta.SetStatusCondition(&job.Status.Conditions, metav1.Condition{
		Type:               jobConditionReady,
		Status:             conditionStatusForJob(job.Status.Phase),
		ObservedGeneration: job.Generation,
		Reason:             string(job.Status.Phase),
		Message:            job.Status.Message,
	})
	if quotaBlocked {
		condition := meta.FindStatusCondition(job.Status.Conditions, jobConditionReady)
		condition.Reason = reasonJobQuotaExceeded
	}
	if err := r.Status().Patch(ctx, job, client.MergeFrom(original)); err != nil {
		return ctrl.Result{}, err
	}
	recordJobMetrics(job, original)
	if original.Status.Phase != job.Status.Phase {
		r.recordJobPhaseEvent(ctx, job, endpoint, original.Status.Phase)
	}
	if job.Status.ActiveRun != "" {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	if job.Spec.Schedule != "" {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	return ctrl.Result{}, nil
}

func endpointReadyForJobs(endpoint *duckdbv1alpha1.DuckDBEndpoint) bool {
	condition := meta.FindStatusCondition(endpoint.Status.Conditions, conditionReady)
	return condition != nil &&
		condition.Status == metav1.ConditionTrue &&
		condition.ObservedGeneration == endpoint.Generation &&
		endpoint.Status.ReadyReplicas >= endpoint.Status.DesiredReplicas &&
		endpoint.Status.ReadyReplicas > 0
}

func (r *JobReconciler) oneShotRunTerminal(
	ctx context.Context,
	job *duckdbv1alpha1.DuckDBJob,
) (bool, error) {
	run := &batchv1.Job{}
	err := r.Get(ctx, client.ObjectKey{
		Namespace: job.Namespace,
		Name:      oneShotJobName(job),
	}, run)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return jobComplete(run) || jobFailed(run), nil
}

func (r *JobReconciler) reserveJobRun(
	ctx context.Context,
	job *duckdbv1alpha1.DuckDBJob,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	holder string,
) (*quota.Lease, bool, error) {
	limit := endpoint.Spec.Quotas.MaxConcurrentJobs
	if limit == 0 {
		limit = 2
	}
	ttl := job.Spec.Timeout.Duration + 10*time.Minute
	if ttl < 15*time.Minute {
		ttl = 15 * time.Minute
	}
	return quota.NewKubernetesManager(r.Client, job.Namespace).Reserve(ctx, quota.Dimension{
		Scope: quota.ScopeJob,
		Key:   job.Namespace + "/" + endpoint.Name,
		Limits: quota.Limits{
			MaxConcurrent: limit,
			Timeout:       ttl,
		},
	}, holder, ttl)
}

func (r *JobReconciler) releaseJobRun(
	ctx context.Context,
	job *duckdbv1alpha1.DuckDBJob,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	holder string,
) error {
	limit := endpoint.Spec.Quotas.MaxConcurrentJobs
	if limit == 0 {
		limit = 2
	}
	return quota.NewKubernetesManager(r.Client, job.Namespace).ReleaseReservation(ctx, quota.Dimension{
		Scope: quota.ScopeJob,
		Key:   job.Namespace + "/" + endpoint.Name,
		Limits: quota.Limits{
			MaxConcurrent: limit,
		},
	}, holder)
}

func (r *JobReconciler) jobQuotaBlocked(
	ctx context.Context,
	original, job *duckdbv1alpha1.DuckDBJob,
) (ctrl.Result, error) {
	job.Status.ObservedGeneration = job.Generation
	job.Status.Phase = duckdbv1alpha1.DuckDBJobPending
	job.Status.Message = "waiting for endpoint job concurrency quota"
	meta.SetStatusCondition(&job.Status.Conditions, metav1.Condition{
		Type: jobConditionReady, Status: metav1.ConditionFalse,
		ObservedGeneration: job.Generation, Reason: reasonJobQuotaExceeded,
		Message: job.Status.Message,
	})
	if err := r.Status().Patch(ctx, job, client.MergeFrom(original)); err != nil {
		return ctrl.Result{}, err
	}

	if r.Recorder != nil && original.Status.Message != job.Status.Message {
		r.Recorder.Event(job, corev1.EventTypeWarning, reasonJobQuotaExceeded, job.Status.Message)
	}
	if original.Status.Message != job.Status.Message {
		duckDBJobQuotaRejections.Inc()
	}
	return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
}

func (r *JobReconciler) jobEndpointPending(
	ctx context.Context,
	original, job *duckdbv1alpha1.DuckDBJob,
) (ctrl.Result, error) {
	job.Status.ObservedGeneration = job.Generation
	job.Status.Phase = duckdbv1alpha1.DuckDBJobPending
	job.Status.Message = "waiting for endpoint to become ready"
	meta.SetStatusCondition(&job.Status.Conditions, metav1.Condition{
		Type: jobConditionReady, Status: metav1.ConditionFalse,
		ObservedGeneration: job.Generation, Reason: string(job.Status.Phase),
		Message: job.Status.Message,
	})
	if err := r.Status().Patch(ctx, job, client.MergeFrom(original)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
}

func (r *JobReconciler) recordJobPhaseEvent(
	ctx context.Context,
	job *duckdbv1alpha1.DuckDBJob,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	previous duckdbv1alpha1.DuckDBJobPhase,
) {
	gvk := duckdbv1alpha1.GroupVersion.WithKind("DuckDBJob")
	reporter, err := os.Hostname()
	if err != nil {
		reporter = "duckdb-controller"
	}
	annotations := map[string]string{
		"openeverest.io/actor-type": "system",
		"openeverest.io/actor-id":   "plugin-duckdb-controller",
		"openeverest.io/phase-from": string(previous),
		"openeverest.io/phase-to":   string(job.Status.Phase),
		"openeverest.io/provider":   "ducklake",
	}
	if actor := job.GetAnnotations()["plugin-duckdb.openeverest.io/actor-id"]; actor != "" {
		annotations["openeverest.io/actor-id"] = actor
	}
	if endpoint != nil {
		annotations["openeverest.io/instance"] =
			endpoint.Labels["plugin-duckdb.openeverest.io/lakehouse-instance"]
	}
	event := &eventsv1.Event{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: workloadLikeName(job.Name, "-phase-"),
			Namespace:    job.Namespace,
			Labels: map[string]string{
				"openeverest.io/lifecycle-event": "true",
			},
			Annotations: annotations,
		},
		EventTime:           metav1.NewMicroTime(time.Now().UTC()),
		ReportingController: "openeverest.io/everest",
		ReportingInstance:   reporter,
		Action:              "PhaseChanged",
		Reason:              "PhaseChanged",
		Regarding: corev1.ObjectReference{
			APIVersion:      gvk.GroupVersion().String(),
			Kind:            gvk.Kind,
			Namespace:       job.Namespace,
			Name:            job.Name,
			UID:             job.UID,
			ResourceVersion: job.ResourceVersion,
		},
		Note: fmt.Sprintf(
			"DuckDBJob %s/%s phase changed from %q to %q",
			job.Namespace, job.Name, previous, job.Status.Phase,
		),
		Type: corev1.EventTypeNormal,
	}
	if job.Status.Phase == duckdbv1alpha1.DuckDBJobFailed {
		event.Type = corev1.EventTypeWarning
	}
	if err := r.Create(ctx, event); err != nil {
		ctrl.Log.Error(err, "record DuckDB job lifecycle event", "job", client.ObjectKeyFromObject(job))
	}
}

func (r *JobReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&duckdbv1alpha1.DuckDBJob{},
		jobEndpointIndex,
		func(object client.Object) []string {
			job, ok := object.(*duckdbv1alpha1.DuckDBJob)
			if !ok || job.Spec.EndpointRef.Name == "" {
				return nil
			}
			return []string{job.Spec.EndpointRef.Name}
		},
	); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("duckdbjob").
		For(&duckdbv1alpha1.DuckDBJob{}).
		Owns(&batchv1.Job{}).
		Owns(&batchv1.CronJob{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Watches(&batchv1.Job{}, handler.EnqueueRequestsFromMapFunc(r.jobForRun)).
		Watches(&duckdbv1alpha1.DuckDBEndpoint{}, handler.EnqueueRequestsFromMapFunc(r.jobsForEndpoint)).
		Complete(r)
}

func (r *JobReconciler) reconcileRunnerNetworkPolicy(
	ctx context.Context,
	job *duckdbv1alpha1.DuckDBJob,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) error {
	policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
		Name:      workloadLikeName(job.Name, "-runner-egress"),
		Namespace: job.Namespace,
	}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, policy, func() error {
		if err := controllerutil.SetControllerReference(job, policy, r.Scheme); err != nil {
			return err
		}
		udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
		dns := intstr.FromInt32(53)
		port := endpoint.Spec.Exposure.Port
		if port == 0 {
			port = 8080
		}
		runtimePort := intstr.FromInt32(port)
		policy.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{jobLabel: job.Name}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{Ports: []networkingv1.NetworkPolicyPort{
					{Protocol: &udp, Port: &dns},
					{Protocol: &tcp, Port: &dns},
				}},
				{
					To: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{endpointLabel: workloadName(endpoint.Name)},
					}}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &runtimePort}},
				},
			},
		}
		return nil
	})
	return err
}

func (r *JobReconciler) jobForRun(_ context.Context, object client.Object) []reconcile.Request {
	name := object.GetLabels()[jobLabel]
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Namespace: object.GetNamespace(),
		Name:      name,
	}}}
}

func (r *JobReconciler) jobsForEndpoint(ctx context.Context, object client.Object) []reconcile.Request {
	jobs := &duckdbv1alpha1.DuckDBJobList{}
	if err := r.List(ctx, jobs,
		client.InNamespace(object.GetNamespace()),
		client.MatchingFields{jobEndpointIndex: object.GetName()},
	); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(jobs.Items))
	for i := range jobs.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&jobs.Items[i]),
		})
	}
	return requests
}

func (r *JobReconciler) reconcileOneShotJob(
	ctx context.Context,
	job *duckdbv1alpha1.DuckDBJob,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) error {
	if job.Spec.Suspend {
		return nil
	}
	run := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name:      oneShotJobName(job),
		Namespace: job.Namespace,
	}}
	if err := r.Get(ctx, client.ObjectKeyFromObject(run), run); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	if err := controllerutil.SetControllerReference(job, run, r.Scheme); err != nil {
		return err
	}
	if err := configureRunJob(job, endpoint, run, r.jobImage(job)); err != nil {
		return err
	}
	if err := r.Create(ctx, run); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

func (r *JobReconciler) reconcileCronJob(
	ctx context.Context,
	job *duckdbv1alpha1.DuckDBJob,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) error {
	cronJob := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{
		Name:      scheduledJobName(job),
		Namespace: job.Namespace,
	}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, cronJob, func() error {
		if err := controllerutil.SetControllerReference(job, cronJob, r.Scheme); err != nil {
			return err
		}
		cronJob.Spec.Schedule = job.Spec.Schedule
		cronJob.Spec.Suspend = &job.Spec.Suspend
		cronJob.Spec.ConcurrencyPolicy = batchv1.ForbidConcurrent
		deadline := int64(60)
		cronJob.Spec.StartingDeadlineSeconds = &deadline
		run := &batchv1.Job{}
		if err := configureRunJob(job, endpoint, run, r.jobImage(job)); err != nil {
			return err
		}
		cronJob.Spec.JobTemplate.Spec = run.Spec
		cronJob.Spec.JobTemplate.Labels = run.Labels
		return nil
	})
	return err
}

// startRequestedRun creates one run of a scheduled job outside its schedule. The
// run is owned by the CronJob so that its history limits apply.
func (r *JobReconciler) startRequestedRun(
	ctx context.Context,
	job *duckdbv1alpha1.DuckDBJob,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	requested string,
) error {
	cronJob := &batchv1.CronJob{}
	if err := r.Get(ctx, types.NamespacedName{
		Namespace: job.Namespace, Name: scheduledJobName(job),
	}, cronJob); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(requested))
	run := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name:        workloadLikeName(job.Name, "-now-"+hex.EncodeToString(sum[:])[:8]),
		Namespace:   job.Namespace,
		Annotations: map[string]string{"cronjob.kubernetes.io/instantiate": "manual"},
	}}
	if err := configureRunJob(job, endpoint, run, r.jobImage(job)); err != nil {
		return err
	}
	if err := controllerutil.SetControllerReference(cronJob, run, r.Scheme); err != nil {
		return err
	}
	if err := r.Create(ctx, run); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	delete(job.Annotations, duckdbv1alpha1.RunRequestedAnnotation)
	return r.Update(ctx, job)
}

// runFailureMessage prefers the SQL error the runner left on its pod over the
// generic Kubernetes reason. Connector errors are not copied: they may name sources.
func (r *JobReconciler) runFailureMessage(
	ctx context.Context,
	job *duckdbv1alpha1.DuckDBJob,
	run *batchv1.Job,
) string {
	fallback := jobFailureMessage(run)
	if job.Spec.Connector != nil || r.PodReader == nil {
		return fallback
	}
	pods := &corev1.PodList{}
	if err := r.PodReader.List(ctx, pods,
		client.InNamespace(run.Namespace),
		client.MatchingLabels{"batch.kubernetes.io/job-name": run.Name},
	); err != nil {
		return fallback
	}
	message, latest := fallback, time.Time{}
	for _, pod := range pods.Items {
		for _, status := range pod.Status.ContainerStatuses {
			state := status.State.Terminated
			if state != nil && state.ExitCode != 0 && state.Message != "" && !state.FinishedAt.Time.Before(latest) {
				message, latest = state.Message, state.FinishedAt.Time
			}
		}
	}
	return message
}

func (r *JobReconciler) jobImage(job *duckdbv1alpha1.DuckDBJob) string {
	if job.Spec.Image != "" {
		return job.Spec.Image
	}
	return r.DefaultJobImage
}

func configureRunJob(
	job *duckdbv1alpha1.DuckDBJob,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	run *batchv1.Job,
	image string,
) error {
	if image == "" {
		return fmt.Errorf("job runner image is not configured")
	}
	labels := map[string]string{
		jobLabel:      job.Name,
		jobRunLabel:   oneShotJobName(job),
		endpointLabel: endpoint.Name,
	}
	run.Labels = mergeStringMap(run.Labels, labels)
	backoff := job.Spec.Retries
	if backoff == 0 {
		backoff = defaultJobRetries
	}
	run.Spec.BackoffLimit = &backoff
	timeout := job.Spec.Timeout.Duration
	if timeout == 0 {
		timeout = defaultJobTimeout
	}
	seconds := int64(timeout.Seconds())
	run.Spec.ActiveDeadlineSeconds = &seconds
	parameters := "null"
	if job.Spec.Parameters != nil && len(job.Spec.Parameters.Raw) > 0 {
		parsed, err := normalizeParameters(job.Spec.Parameters.Raw)
		if err != nil {
			return fmt.Errorf("parameters must be a JSON array: %w", err)
		}
		encoded, err := json.Marshal(parsed)
		if err != nil {
			return err
		}
		parameters = string(encoded)
	}
	connector := ""
	if job.Spec.Connector != nil {
		encoded, err := json.Marshal(job.Spec.Connector)
		if err != nil {
			return err
		}
		connector = string(encoded)
	}
	idempotency := job.Spec.IdempotencyKey
	if idempotency == "" {
		idempotency = oneShotJobName(job)
	}
	run.Spec.Template.ObjectMeta.Labels = mergeStringMap(run.Spec.Template.ObjectMeta.Labels, labels)
	if job.Spec.Schedule != "" {
		run.Spec.Suspend = boolPtr(true)
	}
	run.Spec.Template.Spec.RestartPolicy = corev1.RestartPolicyNever
	run.Spec.Template.Spec.ServiceAccountName = job.Spec.ServiceAccountName
	// Nothing here reads service-link variables.
	run.Spec.Template.Spec.EnableServiceLinks = boolPtr(false)
	jobRun := corev1.EnvVar{Name: "DUCKDB_JOB_RUN"}
	if job.Spec.Schedule != "" {
		jobRun.ValueFrom = &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{
				FieldPath: "metadata.labels['batch.kubernetes.io/job-name']",
			},
		}
	}
	run.Spec.Template.Spec.Containers = []corev1.Container{{
		Name:            "job-runner",
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"/job-runner"},
		Env: []corev1.EnvVar{
			{Name: "DUCKDB_ENDPOINT_URL", Value: "http://" + endpoint.Status.Endpoint},
			{Name: "DUCKDB_AUTH_TOKEN_FILE", Value: "/var/run/plugin-duckdb/auth/token"},
			{Name: "DUCKDB_JOB_SQL", Value: job.Spec.SQL},
			{Name: "DUCKDB_JOB_PARAMETERS", Value: parameters},
			{Name: "DUCKDB_JOB_CONNECTOR", Value: connector},
			{Name: "DUCKDB_JOB_IDEMPOTENCY_KEY", Value: idempotency},
			{Name: "DUCKDB_JOB_TIMEOUT", Value: timeout.String()},
			jobRun,
		},
		Resources: job.Spec.Resources,
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: boolPtr(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			ReadOnlyRootFilesystem:   boolPtr(true),
		},
		VolumeMounts: []corev1.VolumeMount{{
			Name:      "auth",
			MountPath: "/var/run/plugin-duckdb/auth",
			ReadOnly:  true,
		}},
	}}
	run.Spec.Template.Spec.SecurityContext = &corev1.PodSecurityContext{
		RunAsNonRoot:   boolPtr(true),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	run.Spec.Template.Spec.Volumes = []corev1.Volume{{
		Name: "auth",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: endpoint.Status.QuerySecretRef.Name,
			Items: []corev1.KeyToPath{{
				Key:  authTokenKey,
				Path: "token",
				Mode: int32Ptr(0o444),
			}},
		}},
	}}
	if job.Spec.Connector != nil && job.Spec.Connector.SecretRef != nil {
		key, err := connectorSecretKey(job.Spec.Connector)
		if err != nil {
			return err
		}
		run.Spec.Template.Spec.Containers[0].VolumeMounts = append(
			run.Spec.Template.Spec.Containers[0].VolumeMounts,
			corev1.VolumeMount{
				Name:      "source",
				MountPath: "/var/run/plugin-duckdb/source",
				ReadOnly:  true,
			},
		)
		run.Spec.Template.Spec.Volumes = append(run.Spec.Template.Spec.Volumes, corev1.Volume{
			Name: "source",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: job.Spec.Connector.SecretRef.Name,
				Items: []corev1.KeyToPath{{
					Key:  key,
					Path: key,
					Mode: int32Ptr(0o444),
				}},
			}},
		})
	}
	return nil
}

func (r *JobReconciler) jobFailure(
	ctx context.Context,
	original, job *duckdbv1alpha1.DuckDBJob,
	message string,
) (ctrl.Result, error) {
	job.Status.ObservedGeneration = job.Generation
	job.Status.Phase = duckdbv1alpha1.DuckDBJobFailed
	job.Status.Message = message
	meta.SetStatusCondition(&job.Status.Conditions, metav1.Condition{
		Type:               jobConditionReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: job.Generation,
		Reason:             "Invalid",
		Message:            message,
	})
	if err := r.Status().Patch(ctx, job, client.MergeFrom(original)); err != nil {
		return ctrl.Result{}, err
	}
	recordJobMetrics(job, original)
	if original.Status.Phase != job.Status.Phase {
		r.recordJobPhaseEvent(ctx, job, nil, original.Status.Phase)
	}
	return ctrl.Result{}, nil
}

var (
	sqlIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	secretDataKey = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

func validateJobSpec(spec duckdbv1alpha1.DuckDBJobSpec) error {
	connector := spec.Connector
	if connector == nil {
		if strings.TrimSpace(spec.SQL) == "" {
			return fmt.Errorf("sql or connector is required")
		}
		return nil
	}
	if strings.TrimSpace(spec.SQL) != "" || spec.Parameters != nil {
		return fmt.Errorf("sql and parameters must be empty when connector is set")
	}
	if connector.SecretRef != nil {
		if strings.TrimSpace(connector.SecretRef.Name) == "" {
			return fmt.Errorf("connector secretRef name is required")
		}
		key, err := connectorSecretKey(connector)
		if err != nil {
			return err
		}
		if !secretDataKey.MatchString(key) {
			return fmt.Errorf("connector Secret key is invalid")
		}
	}
	if !sqlIdentifier.MatchString(connector.Destination.Table) ||
		(connector.Destination.Schema != "" && !sqlIdentifier.MatchString(connector.Destination.Schema)) {
		return fmt.Errorf("connector destination uses an invalid SQL identifier")
	}
	if connector.Destination.Mode != "" &&
		connector.Destination.Mode != duckdbv1alpha1.DuckDBJobDestinationCreate &&
		connector.Destination.Mode != duckdbv1alpha1.DuckDBJobDestinationAppend &&
		connector.Destination.Mode != duckdbv1alpha1.DuckDBJobDestinationMerge {
		return fmt.Errorf("unsupported connector destination mode %q", connector.Destination.Mode)
	}
	switch connector.Type {
	case duckdbv1alpha1.DuckDBJobConnectorPostgres:
		if connector.Postgres == nil || connector.Parquet != nil || connector.CSV != nil ||
			connector.JSON != nil || connector.Export != nil || connector.SecretRef == nil {
			return fmt.Errorf("Postgres connector requires postgres settings and secretRef")
		}
		if !sqlIdentifier.MatchString(connector.Postgres.Schema) ||
			!sqlIdentifier.MatchString(connector.Postgres.Table) {
			return fmt.Errorf("Postgres connector uses an invalid SQL identifier")
		}
		if connector.Destination.Mode == duckdbv1alpha1.DuckDBJobDestinationMerge &&
			connector.Postgres.Incremental == nil {
			return fmt.Errorf("Postgres Merge requires incremental settings")
		}
		if incremental := connector.Postgres.Incremental; incremental != nil {
			mode := connector.Destination.Mode
			if (mode != duckdbv1alpha1.DuckDBJobDestinationAppend &&
				mode != duckdbv1alpha1.DuckDBJobDestinationMerge) ||
				!sqlIdentifier.MatchString(incremental.WatermarkColumn) ||
				!sqlIdentifier.MatchString(incremental.TieBreakerColumn) ||
				strings.TrimSpace(incremental.CheckpointKey) == "" ||
				strings.TrimSpace(incremental.InitialValue) == "" ||
				strings.TrimSpace(incremental.InitialTieBreakerValue) == "" {
				return fmt.Errorf("Postgres incremental imports require Append or Merge, a watermark, checkpoint key, and initial value")
			}
			seenMergeColumns := make(map[string]bool, len(incremental.MergeColumns))
			for _, column := range incremental.MergeColumns {
				if !sqlIdentifier.MatchString(column) || seenMergeColumns[column] {
					return fmt.Errorf("Postgres incremental merge columns are invalid")
				}
				seenMergeColumns[column] = true
			}
			if mode == duckdbv1alpha1.DuckDBJobDestinationMerge {
				if len(incremental.MergeColumns) == 0 ||
					len(incremental.MergeColumns) > 16 {
					return fmt.Errorf("Postgres incremental Merge requires one to sixteen mergeColumns")
				}
			} else if len(incremental.MergeColumns) != 0 {
				return fmt.Errorf("Postgres incremental mergeColumns require Merge mode")
			}
			switch incremental.WatermarkType {
			case duckdbv1alpha1.DuckDBJobWatermarkBigInt,
				duckdbv1alpha1.DuckDBJobWatermarkTimestamp,
				duckdbv1alpha1.DuckDBJobWatermarkString:
			default:
				return fmt.Errorf("Postgres watermark type is invalid")
			}
			switch incremental.TieBreakerType {
			case "", duckdbv1alpha1.DuckDBJobWatermarkBigInt,
				duckdbv1alpha1.DuckDBJobWatermarkTimestamp,
				duckdbv1alpha1.DuckDBJobWatermarkString:
			default:
				return fmt.Errorf("Postgres tie-breaker type is invalid")
			}
			if incremental.MaxRows < 0 || incremental.MaxRows > 100000 {
				return fmt.Errorf("Postgres incremental maxRows is invalid")
			}
		}
	case duckdbv1alpha1.DuckDBJobConnectorParquet:
		if connector.Destination.Mode == duckdbv1alpha1.DuckDBJobDestinationMerge {
			return fmt.Errorf("Parquet connector does not support Merge")
		}
		if connector.Parquet == nil || connector.Postgres != nil || connector.CSV != nil ||
			connector.JSON != nil || connector.Export != nil ||
			(connector.SecretRef == nil && strings.TrimSpace(connector.Parquet.URI) == "") ||
			(connector.SecretRef != nil && strings.TrimSpace(connector.Parquet.URI) != "") {
			return fmt.Errorf("Parquet connector requires either a non-empty uri or secretRef")
		}
		if connector.SecretRef == nil {
			if err := validateControllerURI(connector.Parquet.URI, false); err != nil {
				return fmt.Errorf("Parquet connector URI: %w", err)
			}
		}
		if err := validateAllowedHosts(connector.Parquet.URI, connector.Parquet.AllowedHosts); err != nil {
			return fmt.Errorf("Parquet connector: %w", err)
		}
		if connector.Parquet.MaxRows < 0 || connector.Parquet.MaxRows > 1000000 {
			return fmt.Errorf("Parquet maxRows is invalid")
		}
	case duckdbv1alpha1.DuckDBJobConnectorCSV:
		if connector.Destination.Mode == duckdbv1alpha1.DuckDBJobDestinationMerge {
			return fmt.Errorf("CSV connector does not support Merge")
		}
		if connector.CSV == nil || connector.Postgres != nil || connector.Parquet != nil ||
			connector.JSON != nil || connector.Export != nil {
			return fmt.Errorf("CSV connector settings are required")
		}
		if err := validateFileConnector(connector.CSV, connector.SecretRef); err != nil {
			return fmt.Errorf("CSV connector: %w", err)
		}
		if err := validateAllowedHosts(connector.CSV.URI, connector.CSV.AllowedHosts); err != nil {
			return fmt.Errorf("CSV connector: %w", err)
		}
		if connector.CSV.Delimiter != "" && len([]rune(connector.CSV.Delimiter)) != 1 {
			return fmt.Errorf("CSV delimiter must be one character")
		}
		if connector.CSV.MaxRows < 0 || connector.CSV.MaxRows > 1000000 {
			return fmt.Errorf("CSV maxRows is invalid")
		}
	case duckdbv1alpha1.DuckDBJobConnectorJSON:
		if connector.Destination.Mode == duckdbv1alpha1.DuckDBJobDestinationMerge {
			return fmt.Errorf("JSON connector does not support Merge")
		}
		if connector.JSON == nil || connector.Postgres != nil || connector.Parquet != nil ||
			connector.CSV != nil || connector.Export != nil {
			return fmt.Errorf("JSON connector settings are required")
		}
		if err := validateFileConnector(connector.JSON, connector.SecretRef); err != nil {
			return fmt.Errorf("JSON connector: %w", err)
		}
		if err := validateAllowedHosts(connector.JSON.URI, connector.JSON.AllowedHosts); err != nil {
			return fmt.Errorf("JSON connector: %w", err)
		}
		switch connector.JSON.JSONFormat {
		case "", "auto", "newline_delimited", "array":
		default:
			return fmt.Errorf("JSON connector format is invalid")
		}
		if connector.JSON.MaxRows < 0 || connector.JSON.MaxRows > 1000000 {
			return fmt.Errorf("JSON maxRows is invalid")
		}
	case duckdbv1alpha1.DuckDBJobConnectorExport:
		if connector.Export == nil || connector.Postgres != nil || connector.Parquet != nil ||
			connector.CSV != nil || connector.JSON != nil ||
			(connector.SecretRef == nil && strings.TrimSpace(connector.Export.URI) == "") ||
			(connector.SecretRef != nil && strings.TrimSpace(connector.Export.URI) != "") {
			return fmt.Errorf("Export connector requires either a non-empty uri or secretRef")
		}
		if connector.Export.Format != duckdbv1alpha1.DuckDBExportParquet &&
			connector.Export.Format != duckdbv1alpha1.DuckDBExportCSV {
			return fmt.Errorf("Export connector format is invalid")
		}
		if connector.SecretRef == nil {
			if err := validateControllerURI(connector.Export.URI, true); err != nil {
				return fmt.Errorf("Export connector URI: %w", err)
			}
		}
		if connector.Export.MaxRows < 0 || connector.Export.MaxRows > 1000000 {
			return fmt.Errorf("Export maxRows is invalid")
		}
	default:
		return fmt.Errorf("unsupported connector type %q", connector.Type)
	}

	return nil
}

func validateFileConnector(
	connector *duckdbv1alpha1.FileConnector,
	secretRef *corev1.LocalObjectReference,
) error {
	if (secretRef == nil && strings.TrimSpace(connector.URI) == "") ||
		(secretRef != nil && strings.TrimSpace(connector.URI) != "") {
		return fmt.Errorf("either a non-empty uri or secretRef is required")
	}

	if secretRef == nil {
		return validateControllerURI(connector.URI, false)
	}
	return nil
}

func validateAllowedHosts(rawURI string, allowed []string) error {
	parsed, err := url.Parse(rawURI)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil
	}
	if len(allowed) == 0 {
		return fmt.Errorf("HTTP sources require allowedHosts")
	}
	for _, value := range allowed {
		host := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), "*.")
		if host == "" || strings.ContainsAny(host, "/:") {
			return fmt.Errorf("allowed host %q is invalid", value)
		}
	}
	return nil
}

func validateControllerURI(value string, destination bool) error {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil ||
		parsed.Fragment != "" {
		return fmt.Errorf("URI must use an approved object or HTTP scheme without credentials")
	}
	if parsed.RawQuery != "" {
		return fmt.Errorf("URI query parameters require secretRef")
	}
	allowed := false
	switch strings.ToLower(parsed.Scheme) {
	case "s3":
		allowed = true
	case "r2", "gs", "gcs", "azure", "az", "abfs", "abfss":
		allowed = !destination
	case "http", "https":
		allowed = !destination
	}
	if !allowed {
		return fmt.Errorf("URI scheme is not allowed")
	}
	decoded, err := url.PathUnescape(parsed.EscapedPath())
	if err != nil || strings.Contains(decoded, `\`) {
		return fmt.Errorf("URI path is invalid")
	}
	for _, part := range strings.Split(decoded, "/") {
		if part == "." || part == ".." {
			return fmt.Errorf("URI path must not contain traversal segments")
		}
	}
	if destination &&
		(decoded == "" || strings.HasSuffix(decoded, "/") || strings.ContainsAny(decoded, "*?[")) {
		return fmt.Errorf("export URI must identify one exact object path")
	}
	return nil
}

func connectorSecretKey(connector *duckdbv1alpha1.DuckDBJobConnector) (string, error) {
	switch connector.Type {
	case duckdbv1alpha1.DuckDBJobConnectorPostgres:
		if connector.Postgres == nil {
			return "", fmt.Errorf("Postgres connector settings are required")
		}
		key := connector.Postgres.ConnectionKey
		if key == "" {
			key = "uri"
		}
		return key, nil
	case duckdbv1alpha1.DuckDBJobConnectorParquet:
		if connector.Parquet == nil {
			return "", fmt.Errorf("Parquet connector settings are required")
		}
		key := connector.Parquet.URIKey
		if key == "" {
			key = "uri"
		}
		return key, nil
	case duckdbv1alpha1.DuckDBJobConnectorCSV:
		if connector.CSV == nil {
			return "", fmt.Errorf("CSV connector settings are required")
		}
		key := connector.CSV.URIKey
		if key == "" {
			key = "uri"
		}
		return key, nil
	case duckdbv1alpha1.DuckDBJobConnectorJSON:
		if connector.JSON == nil {
			return "", fmt.Errorf("JSON connector settings are required")
		}
		key := connector.JSON.URIKey
		if key == "" {
			key = "uri"
		}
		return key, nil
	case duckdbv1alpha1.DuckDBJobConnectorExport:
		if connector.Export == nil {
			return "", fmt.Errorf("Export connector settings are required")
		}
		key := connector.Export.URIKey
		if key == "" {
			key = "uri"
		}
		return key, nil
	default:
		return "", fmt.Errorf("unsupported connector type %q", connector.Type)
	}
}

func oneShotJobName(job *duckdbv1alpha1.DuckDBJob) string {
	return workloadLikeName(job.Name, "-run-"+strconv.FormatInt(job.Generation, 10))
}

func scheduledJobName(job *duckdbv1alpha1.DuckDBJob) string {
	// Kubernetes limits CronJob names to 52 characters.
	return boundedName(job.Name, "-schedule", 52)
}

func workloadLikeName(name, suffix string) string {
	return boundedName(name, suffix, 63)
}

func boundedName(name, suffix string, limit int) string {
	if len(name)+len(suffix) <= limit {
		return name + suffix
	}
	sum := sha256.Sum256([]byte(name))
	hash := hex.EncodeToString(sum[:])[:8]
	keep := limit - len(suffix) - len(hash) - 1
	return name[:keep] + "-" + hash + suffix
}

func conditionStatusForJob(phase duckdbv1alpha1.DuckDBJobPhase) metav1.ConditionStatus {
	if phase == duckdbv1alpha1.DuckDBJobSucceeded || phase == duckdbv1alpha1.DuckDBJobRunning {
		return metav1.ConditionTrue
	}
	return metav1.ConditionFalse
}

func jobComplete(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobComplete && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func jobFailed(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func jobFailureMessage(job *batchv1.Job) string {
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Message != "" {
			return condition.Message
		}
	}
	return "job run failed"
}

func normalizeParameters(raw json.RawMessage) ([]any, error) {
	var parameters []any
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if err := decoder.Decode(&parameters); err != nil {
		return nil, err
	}
	return parameters, nil
}
