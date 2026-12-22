package main

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/query"
)

// handleUpload streams a file to a write endpoint, which loads it into a new
// lakehouse table.
func (s *backendServer) handleUpload(w http.ResponseWriter, r *http.Request) {
	table, format := r.URL.Query().Get("table"), r.URL.Query().Get("format")
	if !query.ValidUpload(table, format) {
		apiError(w, http.StatusBadRequest, "table must be a plain identifier and format one of csv, json or parquet")
		return
	}
	if r.ContentLength > query.MaxUploadBytes {
		apiError(w, http.StatusRequestEntityTooLarge, "files can be at most 100 MiB")
		return
	}
	jwt, endpoint, instance, err := s.authorizeEndpoint(
		r.Context(), callerRequestJWT(r), r.PathValue("namespace"), r.PathValue("endpoint"), roleReadWrite,
	)
	if err != nil {
		writeEverestError(w, err)
		return
	}
	if endpoint.Spec.AccessMode != duckdbv1alpha1.AccessModeReadWrite {
		apiError(w, http.StatusBadRequest, "uploads need a write endpoint")
		return
	}
	if endpoint.Status.Endpoint == "" || endpoint.Status.QuerySecretRef == nil {
		apiError(w, http.StatusConflict, "DuckDB endpoint is not ready")
		return
	}
	identity, err := identityFromToken(jwt)
	if err != nil {
		apiError(w, http.StatusUnauthorized, err.Error())
		return
	}
	lease, _, err := s.acquireQueryQuota(r, endpoint, instance, identity)
	if err != nil {
		quotaErrorResponse(w, err)
		return
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = lease.Release(ctx)
	}()

	secret := &corev1.Secret{}
	if err := s.kube.Get(r.Context(), client.ObjectKey{
		Namespace: endpoint.Namespace, Name: endpoint.Status.QuerySecretRef.Name,
	}, secret); err != nil {
		apiError(w, http.StatusInternalServerError, "could not read the endpoint credential")
		return
	}
	request, err := http.NewRequestWithContext(r.Context(), http.MethodPost,
		"http://"+endpoint.Status.Endpoint+"/api/v1/upload?"+
			url.Values{"table": {table}, "format": {format}}.Encode(),
		http.MaxBytesReader(w, r.Body, query.MaxUploadBytes))
	if err != nil {
		apiError(w, http.StatusInternalServerError, "could not build the upload request")
		return
	}
	request.ContentLength = r.ContentLength
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(secret.Data["token"])))
	response, err := s.httpClient.Do(request)
	if err != nil {
		apiError(w, http.StatusBadGateway, "DuckDB endpoint did not accept the upload")
		return
	}
	defer response.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(response.Body, maxEverestErrorBody))
}
