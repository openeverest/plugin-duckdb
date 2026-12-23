package main

import (
	"net/http"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

type endpointSize struct{ cpu, memory string }

var endpointSizes = map[string]endpointSize{
	"small":  {cpu: "500m", memory: "2Gi"},
	"medium": {cpu: "1", memory: "4Gi"},
	"large":  {cpu: "2", memory: "8Gi"},
}

// authorizeJob loads a job and requires write access to the endpoint it runs on.
func (s *backendServer) authorizeJob(w http.ResponseWriter, r *http.Request) (*duckdbv1alpha1.DuckDBJob, bool) {
	job := &duckdbv1alpha1.DuckDBJob{}
	key := client.ObjectKey{Namespace: r.PathValue("namespace"), Name: r.PathValue("job")}
	jwt := callerRequestJWT(r)
	if jwt == "" {
		apiError(w, http.StatusUnauthorized, "missing caller bearer token")
		return nil, false
	}
	if err := s.kube.Get(r.Context(), key, job); err != nil {
		apiError(w, http.StatusNotFound, "DuckDB job was not found")
		return nil, false
	}
	if _, _, _, err := s.authorizeEndpoint(
		r.Context(), jwt, job.Namespace, job.Spec.EndpointRef.Name, roleReadWrite,
	); err != nil {
		writeEverestError(w, err)
		return nil, false
	}
	return job, true
}

func (s *backendServer) handleUpdateJob(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Suspend bool `json:"suspend"`
	}
	if err := decodeJSONBody(r, maxBackendQueryBody, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	job, ok := s.authorizeJob(w, r)
	if !ok {
		return
	}
	if job.Spec.Schedule == "" {
		apiError(w, http.StatusBadRequest, "only scheduled jobs can be paused")
		return
	}
	job.Spec.Suspend = req.Suspend
	if err := s.kube.Update(r.Context(), job); err != nil {
		apiError(w, http.StatusInternalServerError, "update DuckDB job failed")
		return
	}
	writeJSON(w, viewJob(job))
}

func (s *backendServer) handleDeleteJob(w http.ResponseWriter, r *http.Request) {
	job, ok := s.authorizeJob(w, r)
	if !ok {
		return
	}
	if err := s.kube.Delete(r.Context(), job); err != nil {
		apiError(w, http.StatusInternalServerError, "delete DuckDB job failed")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *backendServer) handleRunJob(w http.ResponseWriter, r *http.Request) {
	job, ok := s.authorizeJob(w, r)
	if !ok {
		return
	}
	if job.Spec.Schedule == "" {
		apiError(w, http.StatusBadRequest, "only scheduled jobs can be run now")
		return
	}
	if job.Status.ActiveRun != "" {
		apiError(w, http.StatusConflict, "this job is already running")
		return
	}
	if job.Annotations == nil {
		job.Annotations = map[string]string{}
	}
	job.Annotations[duckdbv1alpha1.RunRequestedAnnotation] = strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := s.kube.Update(r.Context(), job); err != nil {
		apiError(w, http.StatusInternalServerError, "start DuckDB job run failed")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *backendServer) handleResizeEndpoint(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Size string `json:"size"`
	}
	if err := decodeJSONBody(r, maxBackendQueryBody, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	size, known := endpointSizes[req.Size]
	if !known {
		apiError(w, http.StatusBadRequest, "size must be small, medium or large")
		return
	}
	_, endpoint, _, err := s.authorizeEndpoint(
		r.Context(), callerRequestJWT(r),
		r.PathValue("namespace"), r.PathValue("endpoint"), roleAdmin,
	)
	if err != nil {
		writeEverestError(w, err)
		return
	}
	memory := resource.MustParse(size.memory)
	endpoint.Spec.PodTemplate.Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(size.cpu),
			corev1.ResourceMemory: memory,
		},
		Limits: corev1.ResourceList{corev1.ResourceMemory: memory},
	}
	// DuckDB has its own cap (512Mi by default); leave a quarter for the process.
	endpoint.Spec.Query.MaxMemoryBytes = memory.Value() / 4 * 3
	if err := s.kube.Update(r.Context(), endpoint); err != nil {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
