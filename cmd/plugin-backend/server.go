package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openeverest/plugin-duckdb/internal/quota"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/robfig/cron/v3"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/jobkey"
	"github.com/openeverest/plugin-duckdb/internal/query"
)

const (
	defaultK8sCluster    = "main"
	maxEverestErrorBody  = 64 * 1024
	maxBackendQueryBody  = 1024 * 1024
	maxProxiedQueryReply = 9 * 1024 * 1024
)

type backendServer struct {
	kube                 client.Client
	everestURL           string
	k8sCluster           string
	httpClient           *http.Client
	clientSessions       *clientSessionStore
	clientTrustedProxies []*net.IPNet
	quotas               gatewayQuotas
	quotaManager         quota.Admission
	listTables           func(context.Context, string) ([]sourceTable, error)
}

type duckLakeInstance struct {
	K8sCluster       string
	Namespace        string
	Name             string
	Provider         string
	ConnectionSecret string
	GrantedRoles     []string
}

type endpointView struct {
	Name              string                            `json:"name"`
	Namespace         string                            `json:"namespace"`
	K8sCluster        string                            `json:"k8sCluster"`
	Instance          string                            `json:"instance"`
	Provider          string                            `json:"provider"`
	Adapter           string                            `json:"adapter"`
	AccessMode        duckdbv1alpha1.AccessMode         `json:"accessMode"`
	Capabilities      []string                          `json:"capabilities,omitempty"`
	GrantedRoles      []string                          `json:"grantedRoles,omitempty"`
	Replicas          int32                             `json:"replicas"`
	DesiredReplicas   int32                             `json:"desiredReplicas"`
	ReadyReplicas     int32                             `json:"readyReplicas"`
	Autoscaling       *duckdbv1alpha1.AutoscalingSpec   `json:"autoscaling,omitempty"`
	AutoscalingStatus *duckdbv1alpha1.AutoscalingStatus `json:"autoscalingStatus,omitempty"`
	Activation        *duckdbv1alpha1.ActivationStatus  `json:"activation,omitempty"`
	Endpoint          string                            `json:"endpoint,omitempty"`
	Conditions        []metav1.Condition                `json:"conditions,omitempty"`
	Target            *duckdbv1alpha1.ResolvedTarget    `json:"target,omitempty"`
}

type jobView struct {
	Name               string                               `json:"name"`
	Namespace          string                               `json:"namespace"`
	Endpoint           string                               `json:"endpoint"`
	Schedule           string                               `json:"schedule,omitempty"`
	Connector          string                               `json:"connector,omitempty"`
	Destination        *duckdbv1alpha1.DuckDBJobDestination `json:"destination,omitempty"`
	Phase              duckdbv1alpha1.DuckDBJobPhase        `json:"phase,omitempty"`
	Message            string                               `json:"message,omitempty"`
	ActiveRun          string                               `json:"activeRun,omitempty"`
	LastRun            string                               `json:"lastRun,omitempty"`
	RunCount           int32                                `json:"runCount"`
	SucceededRuns      int32                                `json:"succeededRuns"`
	FailedRuns         int32                                `json:"failedRuns"`
	LastScheduleTime   *metav1.Time                         `json:"lastScheduleTime,omitempty"`
	LastStartTime      *metav1.Time                         `json:"lastStartTime,omitempty"`
	LastCompletionTime *metav1.Time                         `json:"lastCompletionTime,omitempty"`
	Conditions         []metav1.Condition                   `json:"conditions,omitempty"`
	RowsProcessed      int64                                `json:"rowsProcessed,omitempty"`
	BytesProcessed     int64                                `json:"bytesProcessed,omitempty"`
	BytesKnown         bool                                 `json:"bytesKnown,omitempty"`
	ProgressKnown      bool                                 `json:"progressKnown,omitempty"`
}

type createEndpointRequest struct {
	K8sCluster  string                          `json:"k8sCluster,omitempty"`
	Namespace   string                          `json:"namespace"`
	Instance    string                          `json:"instance"`
	Name        string                          `json:"name,omitempty"`
	AccessMode  string                          `json:"accessMode,omitempty"`
	Autoscaling *duckdbv1alpha1.AutoscalingSpec `json:"autoscaling,omitempty"`
	CPURequest  string                          `json:"cpuRequest,omitempty"`
}

type createJobRequest struct {
	Namespace      string                             `json:"namespace"`
	Endpoint       string                             `json:"endpoint"`
	Name           string                             `json:"name,omitempty"`
	Connector      *duckdbv1alpha1.DuckDBJobConnector `json:"connector"`
	SQL            string                             `json:"sql,omitempty"`
	Schedule       string                             `json:"schedule,omitempty"`
	IdempotencyKey string                             `json:"idempotencyKey,omitempty"`
}

type proxyQueryRequest struct {
	Namespace  string `json:"namespace"`
	Endpoint   string `json:"endpoint"`
	ID         string `json:"id,omitempty"`
	SQL        string `json:"sql"`
	Parameters []any  `json:"parameters,omitempty"`
}

type duckLakeExplorerRequest struct {
	Namespace string `json:"namespace"`
	Endpoint  string `json:"endpoint"`
	ID        string `json:"id,omitempty"`
	View      string `json:"view"`
}

type everestError struct {
	status int
	body   string
}

func (e *everestError) Error() string {
	return fmt.Sprintf("OpenEverest returned %d", e.status)
}

func newBackendMux(kube client.Client, everestURL, k8sCluster string) http.Handler {
	if k8sCluster == "" {
		k8sCluster = defaultK8sCluster
	}
	server := &backendServer{
		kube:                 kube,
		everestURL:           strings.TrimRight(everestURL, "/"),
		k8sCluster:           k8sCluster,
		httpClient:           &http.Client{Timeout: 60 * time.Second},
		clientSessions:       newClientSessionStore(),
		clientTrustedProxies: clientTrustedProxyNetworks(),
		quotas:               quotasFromEnvironment(),
		quotaManager:         quota.NewKubernetesManager(kube, os.Getenv("POD_NAMESPACE")),
		listTables:           listPostgresTables,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /main.js", func(w http.ResponseWriter, _ *http.Request) {
		data, err := frontend.ReadFile("dist/main.js")
		if err != nil {
			http.Error(w, "frontend bundle is unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/javascript")
		_, _ = w.Write(data)
	})
	mux.HandleFunc("GET /icon.svg", func(w http.ResponseWriter, _ *http.Request) {
		data, err := frontend.ReadFile("assets/DuckDB_icon-lightmode.svg")
		if err != nil {
			http.Error(w, "plugin icon is unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "image/svg+xml")
		_, _ = w.Write(data)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]string{"status": "ok"})
	})
	mux.Handle("GET /metrics", promhttp.Handler())
	mux.HandleFunc("GET /api/v1/info", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]string{
			"name":       "plugin-duckdb",
			"phase":      "2",
			"k8sCluster": server.k8sCluster,
			"clientURL":  os.Getenv("EXTERNAL_CLIENT_URL"),
		})
	})
	mux.HandleFunc("GET /api/endpoints", server.handleListEndpoints)
	mux.HandleFunc("GET /api/instances", server.handleListInstances)
	mux.HandleFunc("GET /api/setup/discovery", server.handleSetupDiscovery)
	mux.HandleFunc("POST /api/setup", server.handleCreateSetup)
	mux.HandleFunc("GET /api/sources/postgres", server.handleListPostgresSources)
	mux.HandleFunc("GET /api/sources/postgres/{namespace}/{instance}/tables", server.handleListPostgresTables)
	mux.HandleFunc("POST /api/endpoints", server.handleCreateEndpoint)
	mux.HandleFunc("DELETE /api/endpoints/{namespace}/{endpoint}", server.handleDeleteEndpoint)
	mux.HandleFunc("POST /api/query", server.handleProxyQuery)
	mux.HandleFunc("POST /api/endpoints/{namespace}/{endpoint}/upload", server.handleUpload)
	mux.HandleFunc("POST /api/ducklake/explorer", server.handleDuckLakeExplorer)
	mux.HandleFunc("GET /api/queries/{namespace}/{endpoint}/{id}", server.handleQueryStatus)
	mux.HandleFunc("DELETE /api/queries/{namespace}/{endpoint}/{id}", server.handleCancelQuery)
	mux.HandleFunc("GET /api/jobs", server.handleListJobs)
	mux.HandleFunc("POST /api/jobs", server.handleCreateJob)
	mux.HandleFunc("PATCH /api/jobs/{namespace}/{job}", server.handleUpdateJob)
	mux.HandleFunc("DELETE /api/jobs/{namespace}/{job}", server.handleDeleteJob)
	mux.HandleFunc("POST /api/jobs/{namespace}/{job}/run", server.handleRunJob)
	mux.HandleFunc("PATCH /api/endpoints/{namespace}/{endpoint}", server.handleResizeEndpoint)
	mux.Handle("GET /client/v1/openapi.yaml", server.requireClientTLS(http.HandlerFunc(serveOpenAPI)))
	mux.Handle("POST /client/v1/sessions", server.requireClientTLS(http.HandlerFunc(server.handleCreateClientSession)))
	mux.Handle(
		"POST /client/v1/endpoints/{namespace}/{endpoint}/queries",
		server.requireClientTLS(http.HandlerFunc(server.handleClientQuery)),
	)
	mux.Handle(
		"GET /client/v1/endpoints/{namespace}/{endpoint}/queries/{id}",
		server.requireClientTLS(http.HandlerFunc(server.handleClientQueryStatus)),
	)
	mux.Handle(
		"DELETE /client/v1/endpoints/{namespace}/{endpoint}/queries/{id}",
		server.requireClientTLS(http.HandlerFunc(server.handleClientCancelQuery)),
	)
	return mux
}

func (s *backendServer) handleListInstances(w http.ResponseWriter, r *http.Request) {
	jwt, err := callerJWT(r)
	if err != nil {
		apiError(w, http.StatusUnauthorized, err.Error())
		return
	}
	instances, err := s.discoverDuckLakeInstances(r.Context(), jwt, r.URL.Query().Get("k8sCluster"))
	if err != nil {
		writeEverestError(w, err)
		return
	}
	allowed := make([]duckLakeInstance, 0, len(instances))
	for _, instance := range instances {
		roles, err := s.instanceGrantRoles(r.Context(), jwt, instance)
		if err != nil {
			writeEntitlementError(w, err)
			return
		}
		if roleAllows(roles, roleRead) {
			instance.GrantedRoles = roles
			allowed = append(allowed, instance)
		}
	}
	writeJSON(w, map[string]any{"instances": instancesToView(allowed)})
}

func instancesToView(instances []duckLakeInstance) []map[string]any {
	result := make([]map[string]any, 0, len(instances))
	for _, instance := range instances {
		result = append(result, map[string]any{
			"k8sCluster":   instance.K8sCluster,
			"namespace":    instance.Namespace,
			"name":         instance.Name,
			"provider":     instance.Provider,
			"grantedRoles": instance.GrantedRoles,
		})
	}
	return result
}

func (s *backendServer) handleListEndpoints(w http.ResponseWriter, r *http.Request) {
	jwt, err := callerJWT(r)
	if err != nil {
		apiError(w, http.StatusUnauthorized, err.Error())
		return
	}
	instances, err := s.discoverDuckLakeInstances(r.Context(), jwt, r.URL.Query().Get("k8sCluster"))
	if err != nil {
		writeEverestError(w, err)
		return
	}
	var listed duckdbv1alpha1.DuckDBEndpointList
	if err := s.kube.List(r.Context(), &listed); err != nil {
		apiError(w, http.StatusInternalServerError, "list DuckDB endpoints failed")
		return
	}
	byNamespaceAndSecret := make(map[string]duckLakeInstance, len(instances))
	for _, instance := range instances {
		key := instance.Namespace + "/" + instance.ConnectionSecret
		byNamespaceAndSecret[key] = instance
	}
	endpoints := make([]endpointView, 0, len(listed.Items))
	for i := range listed.Items {
		endpoint := &listed.Items[i]
		instance, ok := byNamespaceAndSecret[endpoint.Namespace+"/"+endpoint.Spec.Target.ConnectionSecretRef.Name]
		if !ok {
			continue
		}
		roles, err := s.instanceGrantRoles(r.Context(), jwt, instance)
		if err != nil {
			writeEntitlementError(w, err)
			return
		}
		required := roleRead
		if endpoint.Spec.AccessMode == duckdbv1alpha1.AccessModeReadWrite {
			required = roleReadWrite
		}
		if !roleAllows(roles, required) {
			continue
		}
		endpoints = append(endpoints, viewEndpoint(endpoint, instance, roles))
	}
	sort.Slice(endpoints, func(i, j int) bool {
		left := endpoints[i].Namespace + "/" + endpoints[i].Name
		right := endpoints[j].Namespace + "/" + endpoints[j].Name
		return left < right
	})
	writeJSON(w, map[string]any{"endpoints": endpoints})
}

func (s *backendServer) handleCreateEndpoint(w http.ResponseWriter, r *http.Request) {
	jwt, err := callerJWT(r)
	if err != nil {
		apiError(w, http.StatusUnauthorized, err.Error())
		return
	}
	var req createEndpointRequest
	if err := decodeJSONBody(r, maxBackendQueryBody, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Namespace == "" || req.Instance == "" {
		apiError(w, http.StatusBadRequest, "namespace and instance are required")
		return
	}
	accessMode := duckdbv1alpha1.AccessMode(req.AccessMode)
	if accessMode == "" {
		accessMode = duckdbv1alpha1.AccessModeReadOnly
	}
	if accessMode != duckdbv1alpha1.AccessModeReadOnly &&
		accessMode != duckdbv1alpha1.AccessModeReadWrite {
		apiError(w, http.StatusBadRequest, "accessMode must be ReadOnly or ReadWrite")
		return
	}
	if req.Autoscaling != nil && accessMode == duckdbv1alpha1.AccessModeReadWrite {
		apiError(w, http.StatusBadRequest, "ReadWrite endpoints cannot autoscale")
		return
	}
	resources := corev1.ResourceRequirements{}
	if req.Autoscaling != nil {
		value := req.CPURequest
		if value == "" {
			value = "250m"
		}
		cpu, err := resource.ParseQuantity(value)
		if err != nil || cpu.Sign() <= 0 {
			apiError(w, http.StatusBadRequest, "cpuRequest must be a positive Kubernetes quantity")
			return
		}
		resources.Requests = corev1.ResourceList{corev1.ResourceCPU: cpu}
	}
	instance, err := s.resolveDuckLakeInstance(r.Context(), jwt, req.K8sCluster, req.Namespace, req.Instance)
	if err != nil {
		writeEverestError(w, err)
		return
	}
	if _, err := s.getInstanceConnection(r.Context(), jwt, instance); err != nil {
		writeEverestError(w, err)
		return
	}
	requiredRole := roleRead
	if accessMode == duckdbv1alpha1.AccessModeReadWrite {
		requiredRole = roleReadWrite
	}
	roles, err := s.instanceGrantRoles(r.Context(), jwt, instance)
	if err != nil {
		writeEntitlementError(w, err)
		return
	}
	if !roleAllows(roles, requiredRole) {
		apiError(w, http.StatusForbidden, "DuckDB endpoint grant does not allow this access mode")
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = endpointName(req.Instance)
	}
	endpoint := &duckdbv1alpha1.DuckDBEndpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: req.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by":                    "plugin-duckdb",
				"plugin-duckdb.openeverest.io/k8s-cluster":        instance.K8sCluster,
				"plugin-duckdb.openeverest.io/lakehouse-instance": instance.Name,
			},
		},
		Spec: duckdbv1alpha1.DuckDBEndpointSpec{
			Target: duckdbv1alpha1.TargetReference{
				Adapter: "ducklake",
				ConnectionSecretRef: corev1.LocalObjectReference{
					Name: instance.ConnectionSecret,
				},
			},
			AccessMode:  accessMode,
			Replicas:    1,
			Autoscaling: req.Autoscaling,
			PodTemplate: duckdbv1alpha1.PodTemplateSpec{
				Resources: resources,
			},
		},
	}
	if err := s.kube.Create(r.Context(), endpoint); err != nil {
		if apierrors.IsAlreadyExists(err) {
			existing := &duckdbv1alpha1.DuckDBEndpoint{}
			key := client.ObjectKeyFromObject(endpoint)
			if getErr := s.kube.Get(r.Context(), key, existing); getErr != nil {
				apiError(w, http.StatusInternalServerError, "read existing DuckDB endpoint failed")
				return
			}
			if existing.Spec.Target.ConnectionSecretRef.Name == instance.ConnectionSecret &&
				existing.Spec.AccessMode == accessMode &&
				equality.Semantic.DeepEqual(existing.Spec.Autoscaling, req.Autoscaling) &&
				equality.Semantic.DeepEqual(existing.Spec.PodTemplate.Resources, resources) {
				writeJSON(w, viewEndpoint(existing, instance, roles))
				return
			}
			apiError(w, http.StatusConflict, "DuckDB endpoint name is already in use")
			return
		}
		apiError(w, http.StatusInternalServerError, "create DuckDB endpoint failed")
		return
	}
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, viewEndpoint(endpoint, instance, roles))
}

func (s *backendServer) handleDeleteEndpoint(w http.ResponseWriter, r *http.Request) {
	_, endpoint, _, err := s.authorizeEndpoint(
		r.Context(),
		callerRequestJWT(r),
		r.PathValue("namespace"),
		r.PathValue("endpoint"),
		roleAdmin,
	)
	if err != nil {
		writeEverestError(w, err)
		return
	}
	if err := s.kube.Delete(r.Context(), endpoint); err != nil {
		apiError(w, http.StatusInternalServerError, "delete DuckDB endpoint failed")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *backendServer) handleListJobs(w http.ResponseWriter, r *http.Request) {
	namespace := strings.TrimSpace(r.URL.Query().Get("namespace"))
	endpointName := strings.TrimSpace(r.URL.Query().Get("endpoint"))
	if namespace == "" || endpointName == "" {
		apiError(w, http.StatusBadRequest, "namespace and endpoint are required")
		return
	}
	_, endpoint, _, err := s.authorizeEndpoint(
		r.Context(), callerRequestJWT(r), namespace, endpointName, roleRead,
	)
	if err != nil {
		writeEverestError(w, err)
		return
	}
	list := &duckdbv1alpha1.DuckDBJobList{}
	if err := s.kube.List(r.Context(), list, client.InNamespace(namespace)); err != nil {
		apiError(w, http.StatusInternalServerError, "list DuckDB jobs failed")
		return
	}
	jobs := make([]jobView, 0, len(list.Items))
	for i := range list.Items {
		job := &list.Items[i]
		if job.Spec.EndpointRef.Name != endpoint.Name {
			continue
		}
		view := viewJob(job)
		s.addJobProgress(r.Context(), endpoint, job, &view)
		jobs = append(jobs, view)
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].Name < jobs[j].Name })
	writeJSON(w, map[string]any{"jobs": jobs})
}

func (s *backendServer) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	var req createJobRequest
	if err := decodeJSONBody(r, maxBackendQueryBody, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Namespace == "" || req.Endpoint == "" {
		apiError(w, http.StatusBadRequest, "namespace and endpoint are required")
		return
	}
	jwt, endpoint, _, err := s.authorizeEndpoint(
		r.Context(), callerRequestJWT(r), req.Namespace, req.Endpoint, roleReadWrite,
	)
	if err != nil {
		writeEverestError(w, err)
		return
	}
	if endpoint.Spec.AccessMode != duckdbv1alpha1.AccessModeReadWrite {
		apiError(w, http.StatusBadRequest, "jobs require a ReadWrite endpoint")
		return
	}
	sql := strings.TrimSpace(req.SQL)
	if sql != "" {
		switch {
		case req.Connector != nil:
			err = errors.New("set either sql or connector")
		case !query.SingleStatement(sql):
			err = errors.New("a scheduled job runs exactly one SQL statement")
		case strings.TrimSpace(req.Schedule) == "":
			err = errors.New("a SQL job requires a schedule")
		case strings.TrimSpace(req.Name) == "":
			err = errors.New("a SQL job requires a name")
		}
	} else {
		err = validateImportConnector(req.Connector)
	}
	if err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if schedule := strings.TrimSpace(req.Schedule); schedule != "" {
		parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
		if _, err := parser.Parse(schedule); err != nil {
			apiError(w, http.StatusBadRequest, "invalid cron schedule: "+err.Error())
			return
		}
	}
	identity, err := identityFromToken(jwt)
	if err != nil {
		writeEntitlementError(w, &everestError{status: http.StatusUnauthorized, body: err.Error()})
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = importJobName(req.Endpoint, req.Connector.Destination.Table)
	}
	if errors := validation.IsDNS1123Subdomain(name); len(errors) != 0 {
		apiError(w, http.StatusBadRequest, "job name is invalid: "+strings.Join(errors, "; "))
		return
	}
	idempotencyKey := strings.TrimSpace(req.IdempotencyKey)
	if idempotencyKey == "" {
		idempotencyKey = name
	}
	job := &duckdbv1alpha1.DuckDBJob{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: req.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "plugin-duckdb",
			},
			Annotations: map[string]string{
				"plugin-duckdb.openeverest.io/actor-id": redactedSubject(identity),
			},
		},
		Spec: duckdbv1alpha1.DuckDBJobSpec{
			EndpointRef:    corev1.LocalObjectReference{Name: req.Endpoint},
			Connector:      req.Connector.DeepCopy(),
			SQL:            sql,
			IdempotencyKey: idempotencyKey,
			Schedule:       strings.TrimSpace(req.Schedule),
			Retries:        2,
			Timeout:        metav1.Duration{Duration: 30 * time.Minute},
		},
	}
	if err := s.kube.Create(r.Context(), job); err != nil {
		if apierrors.IsAlreadyExists(err) {
			apiError(w, http.StatusConflict, "a DuckDB job with this name already exists")
			return
		}
		apiError(w, http.StatusInternalServerError, "create DuckDB job failed")
		return
	}
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, viewJob(job))
}

func viewJob(job *duckdbv1alpha1.DuckDBJob) jobView {
	connector := ""
	var destination *duckdbv1alpha1.DuckDBJobDestination
	if job.Spec.Connector != nil {
		connector = string(job.Spec.Connector.Type)
		value := job.Spec.Connector.Destination
		destination = &value
	}
	return jobView{
		Name:               job.Name,
		Namespace:          job.Namespace,
		Endpoint:           job.Spec.EndpointRef.Name,
		Schedule:           job.Spec.Schedule,
		Connector:          connector,
		Destination:        destination,
		Phase:              job.Status.Phase,
		Message:            job.Status.Message,
		ActiveRun:          job.Status.ActiveRun,
		LastRun:            job.Status.LastRun,
		RunCount:           job.Status.RunCount,
		SucceededRuns:      job.Status.SucceededRuns,
		FailedRuns:         job.Status.FailedRuns,
		LastScheduleTime:   job.Status.LastScheduleTime,
		LastStartTime:      job.Status.LastStartTime,
		LastCompletionTime: job.Status.LastCompletionTime,
		Conditions:         job.Status.Conditions,
	}
}

func (s *backendServer) addJobProgress(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	job *duckdbv1alpha1.DuckDBJob,
	view *jobView,
) {
	if job.Status.LastRun == "" || endpoint.Status.Endpoint == "" ||
		endpoint.Status.QuerySecretRef == nil {
		return
	}
	secret := &corev1.Secret{}
	if err := s.kube.Get(ctx, client.ObjectKey{
		Namespace: endpoint.Namespace,
		Name:      endpoint.Status.QuerySecretRef.Name,
	}, secret); err != nil {
		return
	}
	token := strings.TrimSpace(string(secret.Data["token"]))
	if token == "" {
		return
	}
	base := strings.TrimSpace(job.Spec.IdempotencyKey)
	run := ""
	if job.Spec.Schedule != "" {
		run = job.Status.LastRun
	} else if base == "" {
		base = job.Status.LastRun
	}
	_, queryID := jobkey.Operation(base, run)
	request, err := http.NewRequestWithContext(
		ctx, http.MethodGet, "http://"+endpoint.Status.Endpoint+
			"/api/v1/queries/"+url.PathEscape(queryID), nil,
	)
	if err != nil {
		return
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := s.httpClient.Do(request)
	if err != nil {
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return
	}
	var status struct {
		Result *struct {
			RowsAffected  int64 `json:"rowsAffected"`
			BytesAffected int64 `json:"bytesAffected"`
			BytesKnown    bool  `json:"bytesKnown"`
			ProgressKnown bool  `json:"progressKnown"`
		} `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, maxBackendQueryBody)).
		Decode(&status); err != nil || status.Result == nil {
		return
	}
	view.RowsProcessed = status.Result.RowsAffected
	view.BytesProcessed = status.Result.BytesAffected
	view.BytesKnown = status.Result.BytesKnown
	view.ProgressKnown = status.Result.ProgressKnown
}

var importIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var importSecretKey = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func validateImportConnector(connector *duckdbv1alpha1.DuckDBJobConnector) error {
	if connector == nil {
		return fmt.Errorf("connector is required")
	}
	destination := connector.Destination
	if !importIdentifier.MatchString(destination.Table) ||
		(destination.Schema != "" && !importIdentifier.MatchString(destination.Schema)) {
		return fmt.Errorf("connector destination uses an invalid SQL identifier")
	}
	if destination.Mode != duckdbv1alpha1.DuckDBJobDestinationCreate &&
		destination.Mode != duckdbv1alpha1.DuckDBJobDestinationAppend &&
		destination.Mode != duckdbv1alpha1.DuckDBJobDestinationMerge {
		return fmt.Errorf("unsupported connector destination mode %q", destination.Mode)
	}
	switch connector.Type {
	case duckdbv1alpha1.DuckDBJobConnectorPostgres:
		if connector.Postgres == nil || connector.Parquet != nil || connector.CSV != nil ||
			connector.JSON != nil || connector.Export != nil || connector.SecretRef == nil {
			return fmt.Errorf("Postgres connector requires postgres settings and secretRef")
		}
		if errs := validation.IsDNS1123Subdomain(connector.SecretRef.Name); len(errs) != 0 {
			return fmt.Errorf("connector secretRef name is invalid")
		}
		key := connector.Postgres.ConnectionKey
		if key == "" {
			key = "uri"
		}
		if !importSecretKey.MatchString(key) {
			return fmt.Errorf("connector Secret key is invalid")
		}
		if !importIdentifier.MatchString(connector.Postgres.Schema) ||
			!importIdentifier.MatchString(connector.Postgres.Table) {
			return fmt.Errorf("Postgres connector uses an invalid SQL identifier")
		}
		if destination.Mode == duckdbv1alpha1.DuckDBJobDestinationMerge &&
			connector.Postgres.Incremental == nil {
			return fmt.Errorf("Postgres Merge requires incremental settings")
		}
		if incremental := connector.Postgres.Incremental; incremental != nil {
			if (destination.Mode != duckdbv1alpha1.DuckDBJobDestinationAppend &&
				destination.Mode != duckdbv1alpha1.DuckDBJobDestinationMerge) ||
				!importIdentifier.MatchString(incremental.WatermarkColumn) ||
				!importIdentifier.MatchString(incremental.TieBreakerColumn) ||
				strings.TrimSpace(incremental.CheckpointKey) == "" ||
				strings.TrimSpace(incremental.InitialValue) == "" ||
				strings.TrimSpace(incremental.InitialTieBreakerValue) == "" ||
				(incremental.WatermarkType != duckdbv1alpha1.DuckDBJobWatermarkBigInt &&
					incremental.WatermarkType != duckdbv1alpha1.DuckDBJobWatermarkTimestamp &&
					incremental.WatermarkType != duckdbv1alpha1.DuckDBJobWatermarkString) {
				return fmt.Errorf("Postgres incremental settings are invalid")
			}
			seenMergeColumns := make(map[string]bool, len(incremental.MergeColumns))
			for _, column := range incremental.MergeColumns {
				if !importIdentifier.MatchString(column) || seenMergeColumns[column] {
					return fmt.Errorf("Postgres incremental merge columns are invalid")
				}
				seenMergeColumns[column] = true
			}
			if destination.Mode == duckdbv1alpha1.DuckDBJobDestinationMerge {
				if len(incremental.MergeColumns) == 0 ||
					len(incremental.MergeColumns) > 16 {
					return fmt.Errorf("Postgres incremental Merge requires one to sixteen mergeColumns")
				}
			} else if len(incremental.MergeColumns) != 0 {
				return fmt.Errorf("Postgres incremental mergeColumns require Merge mode")
			}
			if incremental.TieBreakerType != "" &&
				incremental.TieBreakerType != duckdbv1alpha1.DuckDBJobWatermarkBigInt &&
				incremental.TieBreakerType != duckdbv1alpha1.DuckDBJobWatermarkTimestamp &&
				incremental.TieBreakerType != duckdbv1alpha1.DuckDBJobWatermarkString {
				return fmt.Errorf("Postgres incremental tie-breaker type is invalid")
			}
			if incremental.MaxRows < 0 || incremental.MaxRows > 100000 {
				return fmt.Errorf("Postgres incremental maxRows is invalid")
			}
		}
	case duckdbv1alpha1.DuckDBJobConnectorParquet:
		if destination.Mode == duckdbv1alpha1.DuckDBJobDestinationMerge {
			return fmt.Errorf("Parquet connector does not support Merge")
		}
		if connector.Parquet == nil || connector.Postgres != nil || connector.CSV != nil ||
			connector.JSON != nil || connector.Export != nil ||
			(connector.SecretRef == nil && strings.TrimSpace(connector.Parquet.URI) == "") ||
			(connector.SecretRef != nil && strings.TrimSpace(connector.Parquet.URI) != "") {
			return fmt.Errorf("Parquet connector requires either a non-empty uri or secretRef")
		}
		if connector.SecretRef != nil {
			if errs := validation.IsDNS1123Subdomain(connector.SecretRef.Name); len(errs) != 0 {
				return fmt.Errorf("connector secretRef name is invalid")
			}
			key := connector.Parquet.URIKey
			if key == "" {
				key = "uri"
			}
			if !importSecretKey.MatchString(key) {
				return fmt.Errorf("connector Secret key is invalid")
			}
		} else if err := validateImportURI(connector.Parquet.URI, false); err != nil {
			return fmt.Errorf("Parquet connector URI is invalid: %v", err)
		}
		if err := validateImportAllowedHosts(connector.Parquet.URI, connector.Parquet.AllowedHosts); err != nil {
			return err
		}
		if connector.Parquet.MaxRows < 0 || connector.Parquet.MaxRows > 1000000 {
			return fmt.Errorf("Parquet maxRows is invalid")
		}
	case duckdbv1alpha1.DuckDBJobConnectorCSV:
		if destination.Mode == duckdbv1alpha1.DuckDBJobDestinationMerge {
			return fmt.Errorf("CSV connector does not support Merge")
		}
		if connector.CSV == nil || connector.Postgres != nil || connector.Parquet != nil ||
			connector.JSON != nil || connector.Export != nil {
			return fmt.Errorf("CSV connector settings are required")
		}
		if err := validateImportFileConnector(connector.CSV, connector.SecretRef); err != nil {
			return err
		}
		if err := validateImportAllowedHosts(connector.CSV.URI, connector.CSV.AllowedHosts); err != nil {
			return err
		}
		if connector.CSV.Delimiter != "" && len([]rune(connector.CSV.Delimiter)) != 1 {
			return fmt.Errorf("CSV delimiter must be one character")
		}
		if connector.CSV.MaxRows < 0 || connector.CSV.MaxRows > 1000000 {
			return fmt.Errorf("CSV maxRows is invalid")
		}
	case duckdbv1alpha1.DuckDBJobConnectorJSON:
		if destination.Mode == duckdbv1alpha1.DuckDBJobDestinationMerge {
			return fmt.Errorf("JSON connector does not support Merge")
		}
		if connector.JSON == nil || connector.Postgres != nil || connector.Parquet != nil ||
			connector.CSV != nil || connector.Export != nil {
			return fmt.Errorf("JSON connector settings are required")
		}
		if err := validateImportFileConnector(connector.JSON, connector.SecretRef); err != nil {
			return err
		}
		if err := validateImportAllowedHosts(connector.JSON.URI, connector.JSON.AllowedHosts); err != nil {
			return err
		}
		switch connector.JSON.JSONFormat {
		case "", "auto", "newline_delimited", "array":
		default:
			return fmt.Errorf("JSON format is invalid")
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
			return fmt.Errorf("export format is invalid")
		}
		if connector.SecretRef != nil {
			if errs := validation.IsDNS1123Subdomain(connector.SecretRef.Name); len(errs) != 0 {
				return fmt.Errorf("connector secretRef name is invalid")
			}
			key := connector.Export.URIKey
			if key == "" {
				key = "uri"
			}
			if !importSecretKey.MatchString(key) {
				return fmt.Errorf("connector Secret key is invalid")
			}
		} else if err := validateImportURI(connector.Export.URI, true); err != nil {
			return fmt.Errorf("export URI is invalid: %v", err)
		}
		if connector.Export.MaxRows < 0 || connector.Export.MaxRows > 1000000 {
			return fmt.Errorf("Export maxRows is invalid")
		}
	default:
		return fmt.Errorf("unsupported connector type %q", connector.Type)
	}
	return nil
}

func validateImportFileConnector(
	file *duckdbv1alpha1.FileConnector,
	secretRef *corev1.LocalObjectReference,
) error {
	if (secretRef == nil && strings.TrimSpace(file.URI) == "") ||
		(secretRef != nil && strings.TrimSpace(file.URI) != "") {
		return fmt.Errorf("connector requires either a non-empty uri or secretRef")
	}

	if secretRef != nil {
		key := file.URIKey
		if key == "" {
			key = "uri"
		}
		if errs := validation.IsDNS1123Subdomain(secretRef.Name); len(errs) != 0 ||
			!importSecretKey.MatchString(key) {
			return fmt.Errorf("connector Secret reference is invalid")
		}
		return nil
	}

	if err := validateImportURI(file.URI, false); err != nil {
		return fmt.Errorf("connector URI is invalid: %v", err)
	}
	return nil
}

func validateImportAllowedHosts(rawURI string, allowed []string) error {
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
			return fmt.Errorf("allowed host is invalid")
		}
	}
	return nil
}

func validateImportURI(value string, destination bool) error {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil ||
		parsed.Fragment != "" {
		return fmt.Errorf("URI must use an approved scheme without credentials")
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

func importJobName(endpoint, table string) string {
	hashInput := fmt.Sprintf("%s/%s/%d", endpoint, table, time.Now().UnixNano())
	sum := sha256.Sum256([]byte(hashInput))
	prefix := "import-" + strings.ToLower(table)
	prefix = regexp.MustCompile(`[^a-z0-9-]`).ReplaceAllString(prefix, "-")
	maxPrefix := 63 - 1 - 8
	prefix = strings.Trim(prefix, "-")
	if prefix == "" {
		prefix = "import-data"
	}
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
	}
	return prefix + "-" + hex.EncodeToString(sum[:])[:8]
}

func (s *backendServer) handleProxyQuery(w http.ResponseWriter, r *http.Request) {
	var req proxyQueryRequest
	if err := decodeJSONBody(r, maxBackendQueryBody, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Namespace == "" || req.Endpoint == "" || strings.TrimSpace(req.SQL) == "" {
		apiError(w, http.StatusBadRequest, "namespace, endpoint, and sql are required")
		return
	}
	s.proxyAuthorizedQuery(w, r, req, false)
}

func (s *backendServer) handleDuckLakeExplorer(w http.ResponseWriter, r *http.Request) {
	var req duckLakeExplorerRequest
	if err := decodeJSONBody(r, maxBackendQueryBody, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Namespace == "" || req.Endpoint == "" {
		apiError(w, http.StatusBadRequest, "namespace and endpoint are required")
		return
	}
	sql, ok := reviewedDuckLakeExplorerSQL(req.View)
	if !ok {
		apiError(w, http.StatusBadRequest, "view must be snapshots or tables")
		return
	}
	s.proxyAuthorizedQuery(w, r, proxyQueryRequest{
		Namespace: req.Namespace,
		Endpoint:  req.Endpoint,
		ID:        req.ID,
		SQL:       sql,
	}, true)
}

func reviewedDuckLakeExplorerSQL(view string) (string, bool) {
	switch view {
	case "snapshots":
		return `SELECT snapshot_id, schema_version, changes
FROM ducklake_snapshots('lake')
ORDER BY snapshot_id DESC
LIMIT 100`, true
	case "tables":
		return `SELECT table_name, file_count, file_size_bytes
FROM ducklake_table_info('lake')
ORDER BY table_name
LIMIT 100`, true
	default:
		return "", false
	}
}

func duckLakeHistoryCapable(endpoint *duckdbv1alpha1.DuckDBEndpoint) bool {
	if endpoint == nil ||
		endpoint.Spec.Target.Adapter != "ducklake" ||
		endpoint.Status.ResolvedTarget == nil ||
		endpoint.Status.ResolvedTarget.Type != "ducklake" {
		return false
	}
	for _, capability := range endpoint.Status.ResolvedTarget.Capabilities {
		if capability == "read" {
			return true
		}
	}
	return false
}

func (s *backendServer) proxyAuthorizedQuery(
	w http.ResponseWriter,
	r *http.Request,
	req proxyQueryRequest,
	duckLakeHistory bool,
) {
	if strings.TrimSpace(req.ID) == "" {
		random := make([]byte, 16)
		if _, err := rand.Read(random); err != nil {
			apiError(w, http.StatusInternalServerError, "generate query id failed")
			return
		}
		req.ID = hex.EncodeToString(random)
	}
	if !auditQueryID.MatchString(req.ID) {
		apiError(w, http.StatusBadRequest, "query id is invalid")
		return
	}
	jwt, endpoint, instance, err := s.authorizeEndpoint(
		r.Context(), callerRequestJWT(r), req.Namespace, req.Endpoint, roleRead,
	)
	if err != nil {
		deniedEndpoint := &duckdbv1alpha1.DuckDBEndpoint{}
		if getErr := s.kube.Get(r.Context(), client.ObjectKey{
			Namespace: req.Namespace, Name: req.Endpoint,
		}, deniedEndpoint); getErr == nil {
			deniedInstance := duckLakeInstance{
				Name:     deniedEndpoint.Labels["plugin-duckdb.openeverest.io/lakehouse-instance"],
				Provider: "ducklake",
			}
			s.recordQueryEvent(
				r.Context(), deniedEndpoint, deniedInstance, callerSubject(callerRequestJWT(r)),
				safeAuditQueryID(req.ID), queryFingerprint(req.SQL), "QueryRejected", "Warning",
				0, 0, "authorization_denied",
			)
		}
		writeEverestError(w, err)
		return
	}
	if duckLakeHistory && !duckLakeHistoryCapable(endpoint) {
		apiError(w, http.StatusForbidden, "DuckLake history is not available for this endpoint")
		return
	}
	identity, err := identityFromToken(jwt)
	if err != nil {
		writeEntitlementError(w, &everestError{status: http.StatusUnauthorized, body: err.Error()})
		return
	}
	lease, limits, err := s.acquireQueryQuota(r, endpoint, instance, identity)
	if err != nil {
		quotaErrorResponse(w, err)
		s.recordQueryEvent(
			r.Context(), endpoint, instance, redactedSubject(identity),
			safeAuditQueryID(req.ID), queryFingerprint(req.SQL), "QueryRejected", "Warning",
			0, 0, "quota_exceeded",
		)
		gatewayAccounting("rejected", 0, 0, 0)
		return
	}
	defer func() {
		releaseContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = lease.Release(releaseContext)
	}()
	gatewayQueryActive(1)
	defer gatewayQueryActive(-1)
	payload, err := json.Marshal(map[string]any{
		"id":         req.ID,
		"sql":        req.SQL,
		"parameters": req.Parameters,
	})
	if err != nil {
		apiError(w, http.StatusInternalServerError, "encode query failed")
		return
	}
	started := time.Now()
	fingerprint := queryFingerprint(req.SQL)
	subject := redactedSubject(identity)
	auditID := safeAuditQueryID(req.ID)
	ownerKey := req.Namespace + "/" + req.Endpoint + "/" + auditID
	if auditID != "generated" {
		claimed, claimErr := s.quotaManager.ClaimOwner(
			r.Context(), ownerKey, subject, defaultQueryOwnershipRetention,
		)
		if claimErr != nil {
			quotaErrorResponse(w, claimErr)
			return
		}
		if !claimed {
			apiError(w, http.StatusConflict, "query id is owned by another caller")
			return
		}
	}
	s.recordQueryEvent(r.Context(), endpoint, instance, subject, auditID, fingerprint,
		"QuerySubmitted", "Normal", 0, 0, "")
	capture := &captureResponseWriter{ResponseWriter: w, status: http.StatusOK}
	s.proxyEndpointRequest(capture, withRequestQuota(r, limits), endpoint,
		http.MethodPost, "/api/v1/query", payload)
	reason, severity := "QueryCompleted", "Normal"
	if capture.status >= http.StatusBadRequest {
		reason, severity = "QueryFailed", "Warning"
	}
	rows := responseRowCount(capture.body.Bytes())
	if value := capture.Header().Get("X-DuckDB-Usage-Rows"); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil && parsed >= 0 {
			rows = parsed
		}
	}
	usageBytes := capture.bytes
	if value := capture.Header().Get("X-DuckDB-Usage-Bytes"); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil && parsed >= 0 {
			usageBytes = parsed
		}
	}
	gatewayAccounting(reason, time.Since(started), rows, usageBytes)
	s.recordQueryEvent(r.Context(), endpoint, instance, subject, auditID, fingerprint,
		reason, severity, time.Since(started), rows, responseErrorCode(capture.body.Bytes()))
}

type captureResponseWriter struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
	bytes  int
}

func (w *captureResponseWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *captureResponseWriter) Write(data []byte) (int, error) {
	w.bytes += len(data)
	if w.body.Len() < 64*1024 {
		remaining := 64*1024 - w.body.Len()
		w.body.Write(data[:min(len(data), remaining)])
	}
	return w.ResponseWriter.Write(data)
}

func queryFingerprint(sql string) string {
	sum := sha256.Sum256([]byte(sql))
	return hex.EncodeToString(sum[:])[:16]
}

var auditQueryID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func safeAuditQueryID(value string) string {
	if auditQueryID.MatchString(value) {
		return value
	}
	return "generated"
}

func callerSubject(jwt string) string {
	identity, err := identityFromToken(jwt)
	if err != nil || len(identity.Candidates) == 0 {
		return ""
	}
	return redactedSubject(identity)
}

func responseRowCount(body []byte) int {
	var result struct {
		RowCount int `json:"rowCount"`
	}
	_ = json.Unmarshal(body, &result)
	return result.RowCount
}

func responseErrorCode(body []byte) string {
	var result struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &result)
	return result.Error.Code
}

func (s *backendServer) recordQueryEvent(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	instance duckLakeInstance,
	actor, queryID, fingerprint, reason, severity string,
	duration time.Duration,
	rows int,
	errorCode string,
) {
	reporter, err := os.Hostname()
	if err != nil {
		reporter = "plugin-duckdb-backend"
	}
	annotations := map[string]string{
		"openeverest.io/actor-type": "user",
		"openeverest.io/actor-id":   actor,
		"openeverest.io/instance":   instance.Name,
		"openeverest.io/provider":   instance.Provider,
	}
	message := fmt.Sprintf("DuckDB query %s", queryID)
	if fingerprint != "" {
		message += " fingerprint=" + fingerprint
	}
	message += " " + strings.TrimPrefix(reason, "Query")
	if duration > 0 {
		message += fmt.Sprintf(" durationMs=%d rows=%d", duration.Milliseconds(), rows)
	}
	if errorCode != "" {
		message += " errorCode=" + errorCode
	}
	eventType := corev1.EventTypeNormal
	if severity == "Warning" {
		eventType = corev1.EventTypeWarning
	}
	event := &eventsv1.Event{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: endpoint.Name + "-query-",
			Namespace:    endpoint.Namespace,
			Labels: map[string]string{
				"openeverest.io/lifecycle-event": "true",
			},
			Annotations: annotations,
		},
		EventTime:           metav1.NewMicroTime(time.Now().UTC()),
		ReportingController: "openeverest.io/everest",
		ReportingInstance:   reporter,
		Action:              reason,
		Reason:              reason,
		Regarding: corev1.ObjectReference{
			APIVersion:      duckdbv1alpha1.GroupVersion.String(),
			Kind:            "DuckDBEndpoint",
			Namespace:       endpoint.Namespace,
			Name:            endpoint.Name,
			UID:             endpoint.UID,
			ResourceVersion: endpoint.ResourceVersion,
		},
		Note: message,
		Type: eventType,
	}
	if err := s.kube.Create(ctx, event); err != nil {
		// Audit must not turn a successfully executed query into a client failure.
		log.Printf("record DuckDB query event: %v", err)
	}
}

func (s *backendServer) handleQueryStatus(w http.ResponseWriter, r *http.Request) {
	jwt, endpoint, instance, err := s.authorizeEndpoint(
		r.Context(), callerRequestJWT(r), r.PathValue("namespace"), r.PathValue("endpoint"), roleRead,
	)
	if err != nil {
		writeEverestError(w, err)
		return
	}
	if !s.authorizeQueryOwner(r.Context(), jwt, instance, endpoint, r.PathValue("id")) {
		apiError(w, http.StatusForbidden, "query is owned by another caller")
		return
	}
	path := "/api/v1/queries/" + url.PathEscape(r.PathValue("id"))
	s.proxyEndpointRequest(w, r, endpoint, http.MethodGet, path, nil)
}

func (s *backendServer) handleCancelQuery(w http.ResponseWriter, r *http.Request) {
	jwt, endpoint, instance, err := s.authorizeEndpoint(
		r.Context(), callerRequestJWT(r), r.PathValue("namespace"), r.PathValue("endpoint"), roleRead,
	)
	if err != nil {
		writeEverestError(w, err)
		return
	}
	if !s.authorizeQueryOwner(r.Context(), jwt, instance, endpoint, r.PathValue("id")) {
		apiError(w, http.StatusForbidden, "query is owned by another caller")
		return
	}
	path := "/api/v1/queries/" + url.PathEscape(r.PathValue("id"))
	capture := &captureResponseWriter{ResponseWriter: w, status: http.StatusOK}
	s.proxyEndpointRequest(capture, r, endpoint, http.MethodDelete, path, nil)
	reason, severity := "QueryCanceled", "Normal"
	errorCode := ""
	if capture.status >= http.StatusBadRequest {
		reason, severity = "QueryCancelFailed", "Warning"
		errorCode = responseErrorCode(capture.body.Bytes())
	}
	s.recordQueryEvent(
		r.Context(), endpoint, instance, callerSubject(jwt), safeAuditQueryID(r.PathValue("id")),
		"", reason, severity, 0, 0, errorCode,
	)
}

const defaultQueryOwnershipRetention = 10 * time.Minute

func (s *backendServer) authorizeQueryOwner(
	ctx context.Context,
	jwt string,
	instance duckLakeInstance,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	queryID string,
) bool {
	identity, err := identityFromToken(jwt)
	if err != nil {
		return false
	}
	key := endpoint.Namespace + "/" + endpoint.Name + "/" + safeAuditQueryID(queryID)
	owned, known, err := s.quotaManager.OwnerMatches(ctx, key, redactedSubject(identity))
	if err != nil {
		return false
	}
	if known {
		return owned
	}
	roles, err := s.instanceGrantRoles(ctx, jwt, instance)
	return err == nil && roleAllows(roles, roleAdmin)
}

func (s *backendServer) authorizeEndpoint(
	ctx context.Context,
	jwt, namespace, endpointName, requiredRole string,
) (string, *duckdbv1alpha1.DuckDBEndpoint, duckLakeInstance, error) {
	if jwt == "" {
		return "", nil, duckLakeInstance{}, &everestError{
			status: http.StatusUnauthorized,
			body:   "missing caller bearer token",
		}
	}
	endpoint := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := s.kube.Get(ctx, client.ObjectKey{Namespace: namespace, Name: endpointName}, endpoint); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil, duckLakeInstance{}, &everestError{
				status: http.StatusNotFound,
				body:   "DuckDB endpoint was not found",
			}
		}
		return "", nil, duckLakeInstance{}, fmt.Errorf("get DuckDB endpoint: %w", err)
	}
	instances, err := s.discoverDuckLakeInstances(ctx, jwt, s.k8sCluster)
	if err != nil {
		return "", nil, duckLakeInstance{}, err
	}
	for _, instance := range instances {
		if instance.Namespace != endpoint.Namespace ||
			instance.ConnectionSecret != endpoint.Spec.Target.ConnectionSecretRef.Name {
			continue
		}
		canonical, err := s.canonicalEndpointInstance(ctx, endpoint)
		if err != nil || canonical.Name != instance.Name ||
			canonical.ConnectionSecret != instance.ConnectionSecret {
			return "", nil, duckLakeInstance{}, &everestError{
				status: http.StatusForbidden,
				body:   "DuckDB endpoint Instance mapping is invalid",
			}
		}
		if _, err := s.getInstanceConnection(ctx, jwt, instance); err != nil {
			return "", nil, duckLakeInstance{}, err
		}
		if requiredRole == roleRead && endpoint.Spec.AccessMode == duckdbv1alpha1.AccessModeReadWrite {
			requiredRole = roleReadWrite
		}
		roles, err := s.instanceGrantRoles(ctx, jwt, instance)
		if err != nil {
			return "", nil, duckLakeInstance{}, err
		}
		if !roleAllows(roles, requiredRole) {
			return "", nil, duckLakeInstance{}, &everestError{
				status: http.StatusForbidden,
				body:   "DuckDB endpoint grant does not allow this action",
			}
		}
		return jwt, endpoint, instance, nil
	}
	return "", nil, duckLakeInstance{}, &everestError{
		status: http.StatusForbidden,
		body:   "endpoint is not backed by an accessible DuckLake Instance",
	}
}

func (s *backendServer) proxyEndpointRequest(
	w http.ResponseWriter,
	r *http.Request,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	method, path string,
	body []byte,
) {
	status, responseHeaders, responseBody, err := s.endpointRequest(r, endpoint, method, path, body)
	if err != nil {
		writeEndpointTransportError(w, err)
		return
	}
	copyEndpointHeaders(w, responseHeaders)
	w.WriteHeader(status)
	_, _ = w.Write(responseBody)
}

func (s *backendServer) endpointRequest(
	r *http.Request,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	method, path string,
	body []byte,
) (int, http.Header, []byte, error) {
	if endpoint.Status.QuerySecretRef == nil || endpoint.Status.QuerySecretRef.Name == "" {
		return 0, nil, nil, &endpointTransportError{
			status:  http.StatusConflict,
			code:    "endpoint_not_ready",
			message: "DuckDB endpoint query credential is not ready",
		}
	}
	if endpoint.Status.Endpoint == "" {
		return 0, nil, nil, &endpointTransportError{
			status:  http.StatusConflict,
			code:    "endpoint_not_ready",
			message: "DuckDB endpoint is not ready",
		}
	}
	secret := &corev1.Secret{}
	if err := s.kube.Get(r.Context(), client.ObjectKey{
		Namespace: endpoint.Namespace,
		Name:      endpoint.Status.QuerySecretRef.Name,
	}, secret); err != nil {
		return 0, nil, nil, fmt.Errorf("read endpoint query credential: %w", err)
	}
	token := strings.TrimSpace(string(secret.Data["token"]))
	if token == "" {
		return 0, nil, nil, errors.New("endpoint query credential is empty")
	}

	request, err := http.NewRequestWithContext(
		r.Context(),
		method,
		"http://"+endpoint.Status.Endpoint+path,
		strings.NewReader(string(body)),
	)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("build endpoint request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if limits, ok := r.Context().Value(requestQuotaContextKey{}).(quota.Limits); ok {
		if limits.Timeout > 0 {
			request.Header.Set("X-DuckDB-Quota-Timeout", limits.Timeout.String())
		}
		if limits.MaxResultRows > 0 {
			request.Header.Set("X-DuckDB-Quota-Max-Rows", strconv.FormatInt(limits.MaxResultRows, 10))
		}
		if limits.MaxResultBytes > 0 {
			request.Header.Set("X-DuckDB-Quota-Max-Bytes", strconv.FormatInt(limits.MaxResultBytes, 10))
		}
	}
	if len(body) != 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := s.httpClient.Do(request)
	if err != nil {
		return 0, nil, nil, &endpointTransportError{
			status:  http.StatusServiceUnavailable,
			code:    "endpoint_unavailable",
			message: "DuckDB endpoint connection was lost; retry the request",
			retry:   true,
		}
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, maxProxiedQueryReply+1))
	if err != nil {
		return 0, nil, nil, &endpointTransportError{
			status:  http.StatusBadGateway,
			code:    "runtime_stream_failed",
			message: "DuckDB endpoint response could not be read",
		}
	}
	if int64(len(responseBody)) > maxProxiedQueryReply {
		return 0, nil, nil, &endpointTransportError{
			status:  http.StatusBadGateway,
			code:    "runtime_response_too_large",
			message: "DuckDB endpoint response exceeds the bounded proxy limit",
		}
	}
	return response.StatusCode, response.Header.Clone(), responseBody, nil
}

type endpointTransportError struct {
	status  int
	code    string
	message string
	retry   bool
}

func (e *endpointTransportError) Error() string { return e.message }

func writeEndpointTransportError(w http.ResponseWriter, err error) {
	var transport *endpointTransportError
	if errors.As(err, &transport) {
		if transport.retry {
			w.Header().Set("Retry-After", "1")
			writeJSONStatus(w, transport.status, struct {
				Error clientAPIErrorBody `json:"error"`
			}{Error: clientAPIErrorBody{
				Code:      transport.code,
				Message:   transport.message,
				Retryable: true,
			}})
			return
		}
		writeClientError(w, transport.status, transport.code, transport.message)
		return
	}
	writeClientError(
		w,
		http.StatusInternalServerError,
		"runtime_request_failed",
		"DuckDB endpoint request failed",
	)
}

func copyEndpointHeaders(w http.ResponseWriter, headers http.Header) {
	w.Header().Set("Content-Type", headers.Get("Content-Type"))
	if retryAfter := headers.Get("Retry-After"); retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
}

func (s *backendServer) resolveDuckLakeInstance(
	ctx context.Context,
	jwt, requestedCluster, namespace, name string,
) (duckLakeInstance, error) {
	cluster, err := s.validateCluster(requestedCluster)
	if err != nil {
		return duckLakeInstance{}, err
	}
	var listed struct {
		Metadata struct {
			Name   string            `json:"name"`
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
		Spec struct {
			Provider    string `json:"provider"`
			ProviderRef struct {
				Name string `json:"name"`
			} `json:"providerRef"`
		} `json:"spec"`
		Status struct {
			ConnectionSecretRef struct {
				Name string `json:"name"`
			} `json:"connectionSecretRef"`
		} `json:"status"`
	}
	path := fmt.Sprintf(
		"/v1/clusters/%s/namespaces/%s/instances/%s",
		url.PathEscape(cluster),
		url.PathEscape(namespace),
		url.PathEscape(name),
	)
	if err := s.doEverestJSON(ctx, jwt, http.MethodGet, path, &listed); err != nil {
		return duckLakeInstance{}, err
	}
	provider := listed.Spec.Provider
	if provider == "" {
		provider = listed.Spec.ProviderRef.Name
	}
	if provider == "" {
		provider = listed.Metadata.Labels["core.openeverest.io/provider"]
	}
	if provider != "ducklake" && provider != "provider-ducklake" {
		return duckLakeInstance{}, &everestError{
			status: http.StatusBadRequest,
			body:   "instance is not a DuckLake provider Instance",
		}
	}
	if listed.Status.ConnectionSecretRef.Name == "" {
		return duckLakeInstance{}, &everestError{
			status: http.StatusConflict,
			body:   "DuckLake connection Secret is not ready",
		}
	}
	return duckLakeInstance{
		K8sCluster:       cluster,
		Namespace:        namespace,
		Name:             name,
		Provider:         provider,
		ConnectionSecret: listed.Status.ConnectionSecretRef.Name,
	}, nil
}

func (s *backendServer) discoverDuckLakeInstances(
	ctx context.Context,
	jwt, requestedCluster string,
) ([]duckLakeInstance, error) {
	cluster, err := s.validateCluster(requestedCluster)
	if err != nil {
		return nil, err
	}
	var namespaces []string
	if err := s.doEverestJSON(
		ctx,
		jwt,
		http.MethodGet,
		"/v1/clusters/"+url.PathEscape(cluster)+"/namespaces",
		&namespaces,
	); err != nil {
		return nil, err
	}
	instances := make([]duckLakeInstance, 0)
	for _, namespace := range namespaces {
		var listed struct {
			Items []struct {
				Metadata struct {
					Name   string            `json:"name"`
					Labels map[string]string `json:"labels"`
				} `json:"metadata"`
				Spec struct {
					Provider    string `json:"provider"`
					ProviderRef struct {
						Name string `json:"name"`
					} `json:"providerRef"`
				} `json:"spec"`
				Status struct {
					ConnectionSecretRef struct {
						Name string `json:"name"`
					} `json:"connectionSecretRef"`
				} `json:"status"`
			} `json:"items"`
		}
		path := fmt.Sprintf(
			"/v1/clusters/%s/namespaces/%s/instances",
			url.PathEscape(cluster),
			url.PathEscape(namespace),
		)
		if err := s.doEverestJSON(ctx, jwt, http.MethodGet, path, &listed); err != nil {
			return nil, err
		}
		for _, item := range listed.Items {
			provider := item.Spec.Provider
			if provider == "" {
				provider = item.Spec.ProviderRef.Name
			}
			if provider == "" {
				provider = item.Metadata.Labels["core.openeverest.io/provider"]
			}
			if provider != "ducklake" && provider != "provider-ducklake" {
				continue
			}
			if item.Metadata.Name == "" || item.Status.ConnectionSecretRef.Name == "" {
				continue
			}
			instances = append(instances, duckLakeInstance{
				K8sCluster:       cluster,
				Namespace:        namespace,
				Name:             item.Metadata.Name,
				Provider:         provider,
				ConnectionSecret: item.Status.ConnectionSecretRef.Name,
			})
		}
	}
	return instances, nil
}

func (s *backendServer) getInstanceConnection(
	ctx context.Context,
	jwt string,
	instance duckLakeInstance,
) (map[string]any, error) {
	path := fmt.Sprintf(
		"/v1/clusters/%s/namespaces/%s/instances/%s/connection",
		url.PathEscape(instance.K8sCluster),
		url.PathEscape(instance.Namespace),
		url.PathEscape(instance.Name),
	)
	var connection map[string]any
	if err := s.doEverestJSON(ctx, jwt, http.MethodGet, path, &connection); err != nil {
		return nil, err
	}
	return connection, nil
}

func (s *backendServer) doEverestJSON(
	ctx context.Context,
	jwt, method, path string,
	destination any,
) error {
	request, err := http.NewRequestWithContext(ctx, method, s.everestURL+path, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+jwt)
	request.Header.Set("Accept", "application/json")
	response, err := s.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("OpenEverest request failed: %w%s", err, coreURLHintSuffix())
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(response.Body, maxEverestErrorBody))
		return &everestError{
			status: response.StatusCode,
			body:   strings.TrimSpace(string(body)),
		}
	}
	if err := json.NewDecoder(response.Body).Decode(destination); err != nil {
		return fmt.Errorf("decode OpenEverest response: %w", err)
	}
	return nil
}

func (s *backendServer) validateCluster(requested string) (string, error) {
	if requested == "" {
		return s.k8sCluster, nil
	}
	if requested != s.k8sCluster {
		return "", &everestError{
			status: http.StatusBadRequest,
			body:   "the requested Kubernetes cluster is not served by this plugin instance",
		}
	}
	return requested, nil
}

func viewEndpoint(
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	instance duckLakeInstance,
	grantedRoles []string,
) endpointView {
	var capabilities []string
	if endpoint.Status.ResolvedTarget != nil {
		capabilities = endpoint.Status.ResolvedTarget.Capabilities
	}
	conditions := make([]metav1.Condition, 0, len(endpoint.Status.Conditions))
	for _, condition := range endpoint.Status.Conditions {
		condition.Message = ""
		conditions = append(conditions, condition)
	}
	return endpointView{
		Name:              endpoint.Name,
		Namespace:         endpoint.Namespace,
		K8sCluster:        instance.K8sCluster,
		Instance:          instance.Name,
		Provider:          instance.Provider,
		Adapter:           endpoint.Spec.Target.Adapter,
		AccessMode:        endpoint.Spec.AccessMode,
		Capabilities:      capabilities,
		GrantedRoles:      grantedRoles,
		Replicas:          endpoint.Spec.Replicas,
		DesiredReplicas:   endpoint.Status.DesiredReplicas,
		ReadyReplicas:     endpoint.Status.ReadyReplicas,
		Autoscaling:       endpoint.Spec.Autoscaling,
		AutoscalingStatus: endpoint.Status.Autoscaling,
		Activation:        endpoint.Status.Activation,
		Endpoint:          endpoint.Status.Endpoint,
		Conditions:        conditions,
		Target:            endpoint.Status.ResolvedTarget,
	}
}

func endpointName(instance string) string {
	const suffix = "-duckdb"
	if len(instance)+len(suffix) <= 63 {
		return instance + suffix
	}
	sum := sha256.Sum256([]byte(instance))
	hash := hex.EncodeToString(sum[:])[:8]
	return instance[:63-len(suffix)-1-len(hash)] + "-" + hash + suffix
}

// callerRequestJWT returns the caller's OpenEverest token: the bearer token
// of a direct API client (the external client endpoints), else the delegated
// user token core's plugin proxy forwards in OpenEverest-Delegated-Token. The
// proxy never forwards the browser's Authorization header, so a request from
// the UI carries only the delegated token.
func callerRequestJWT(r *http.Request) string {
	const prefix = "Bearer "
	authorization := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authorization) > len(prefix) &&
		strings.EqualFold(authorization[:len(prefix)], prefix) {
		return strings.TrimSpace(authorization[len(prefix):])
	}
	return strings.TrimSpace(r.Header.Get(delegatedTokenHeader))
}

func callerJWT(r *http.Request) (string, error) {
	jwt := callerRequestJWT(r)
	if jwt == "" {
		return "", errors.New("missing caller bearer token")
	}
	return jwt, nil
}

func decodeJSONBody(r *http.Request, limit int64, destination any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return fmt.Errorf("read request body: %w", err)
	}
	if int64(len(body)) > limit {
		return errors.New("request body is too large")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return fmt.Errorf("invalid request body: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("request body must contain one JSON object")
	}
	return nil
}

func writeEverestError(w http.ResponseWriter, err error) {
	var requestErr *everestError
	if errors.As(err, &requestErr) {
		switch requestErr.status {
		case http.StatusUnauthorized:
			apiError(w, http.StatusUnauthorized, "OpenEverest authentication required")
		case http.StatusForbidden:
			apiError(w, http.StatusForbidden, "OpenEverest access denied")
		case http.StatusNotFound:
			apiError(w, http.StatusNotFound, requestErr.body)
		default:
			apiError(w, requestErr.status, requestErr.body)
		}
		return
	}
	apiError(w, http.StatusBadGateway, "OpenEverest discovery failed")
}

func apiError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func writeRetryableAPIError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"code":      code,
			"message":   message,
			"retryable": true,
		},
	})
}
