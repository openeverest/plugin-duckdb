package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

const (
	defaultK8sCluster    = "main"
	maxEverestErrorBody  = 64 * 1024
	maxBackendQueryBody  = 1024 * 1024
	maxProxiedQueryReply = 9 * 1024 * 1024
)

type backendServer struct {
	kube       client.Client
	everestURL string
	k8sCluster string
	httpClient *http.Client
}

type duckLakeInstance struct {
	K8sCluster       string
	Namespace        string
	Name             string
	Provider         string
	ConnectionSecret string
}

type endpointView struct {
	Name          string                         `json:"name"`
	Namespace     string                         `json:"namespace"`
	K8sCluster    string                         `json:"k8sCluster"`
	Instance      string                         `json:"instance"`
	Provider      string                         `json:"provider"`
	Adapter       string                         `json:"adapter"`
	AccessMode    duckdbv1alpha1.AccessMode      `json:"accessMode"`
	Capabilities  []string                       `json:"capabilities,omitempty"`
	GrantedRoles  []string                       `json:"grantedRoles,omitempty"`
	ReadyReplicas int32                          `json:"readyReplicas"`
	Endpoint      string                         `json:"endpoint,omitempty"`
	Conditions    []metav1.Condition             `json:"conditions,omitempty"`
	Target        *duckdbv1alpha1.ResolvedTarget `json:"target,omitempty"`
}

type createEndpointRequest struct {
	K8sCluster string `json:"k8sCluster,omitempty"`
	Namespace  string `json:"namespace"`
	Instance   string `json:"instance"`
	Name       string `json:"name,omitempty"`
	AccessMode string `json:"accessMode,omitempty"`
}

type proxyQueryRequest struct {
	Namespace  string `json:"namespace"`
	Endpoint   string `json:"endpoint"`
	ID         string `json:"id,omitempty"`
	SQL        string `json:"sql"`
	Parameters []any  `json:"parameters,omitempty"`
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
		kube:       kube,
		everestURL: strings.TrimRight(everestURL, "/"),
		k8sCluster: k8sCluster,
		httpClient: &http.Client{Timeout: 60 * time.Second},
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
	mux.HandleFunc("GET /api/v1/info", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]string{
			"name":       "plugin-duckdb",
			"phase":      "2",
			"k8sCluster": server.k8sCluster,
		})
	})
	mux.HandleFunc("GET /api/endpoints", server.handleListEndpoints)
	mux.HandleFunc("GET /api/instances", server.handleListInstances)
	mux.HandleFunc("POST /api/endpoints", server.handleCreateEndpoint)
	mux.HandleFunc("DELETE /api/endpoints/{namespace}/{endpoint}", server.handleDeleteEndpoint)
	mux.HandleFunc("POST /api/query", server.handleProxyQuery)
	mux.HandleFunc("GET /api/queries/{namespace}/{endpoint}/{id}", server.handleQueryStatus)
	mux.HandleFunc("DELETE /api/queries/{namespace}/{endpoint}/{id}", server.handleCancelQuery)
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
			allowed = append(allowed, instance)
		}
	}
	writeJSON(w, map[string]any{"instances": instancesToView(allowed)})
}

func instancesToView(instances []duckLakeInstance) []map[string]string {
	result := make([]map[string]string, 0, len(instances))
	for _, instance := range instances {
		result = append(result, map[string]string{
			"k8sCluster": instance.K8sCluster,
			"namespace":  instance.Namespace,
			"name":       instance.Name,
			"provider":   instance.Provider,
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
			AccessMode: accessMode,
			Replicas:   1,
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
				existing.Spec.AccessMode == accessMode {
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
	_, endpoint, _, err := s.authorizeEndpoint(
		r.Context(), callerRequestJWT(r), req.Namespace, req.Endpoint, roleRead,
	)
	if err != nil {
		writeEverestError(w, err)
		return
	}
	payload, err := json.Marshal(map[string]any{
		"id":         req.ID,
		"sql":        req.SQL,
		"parameters": req.Parameters,
	})
	if err != nil {
		apiError(w, http.StatusInternalServerError, "encode query failed")
		return
	}
	s.proxyEndpointRequest(w, r, endpoint, http.MethodPost, "/api/v1/query", payload)
}

func (s *backendServer) handleQueryStatus(w http.ResponseWriter, r *http.Request) {
	_, endpoint, _, err := s.authorizeEndpoint(
		r.Context(), callerRequestJWT(r), r.PathValue("namespace"), r.PathValue("endpoint"), roleRead,
	)
	if err != nil {
		writeEverestError(w, err)
		return
	}
	path := "/api/v1/queries/" + url.PathEscape(r.PathValue("id"))
	s.proxyEndpointRequest(w, r, endpoint, http.MethodGet, path, nil)
}

func (s *backendServer) handleCancelQuery(w http.ResponseWriter, r *http.Request) {
	_, endpoint, _, err := s.authorizeEndpoint(
		r.Context(), callerRequestJWT(r), r.PathValue("namespace"), r.PathValue("endpoint"), roleRead,
	)
	if err != nil {
		writeEverestError(w, err)
		return
	}
	path := "/api/v1/queries/" + url.PathEscape(r.PathValue("id"))
	s.proxyEndpointRequest(w, r, endpoint, http.MethodDelete, path, nil)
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
	if endpoint.Status.QuerySecretRef == nil || endpoint.Status.QuerySecretRef.Name == "" {
		apiError(w, http.StatusConflict, "DuckDB endpoint query credential is not ready")
		return
	}
	if endpoint.Status.Endpoint == "" {
		apiError(w, http.StatusConflict, "DuckDB endpoint is not ready")
		return
	}
	secret := &corev1.Secret{}
	if err := s.kube.Get(r.Context(), client.ObjectKey{
		Namespace: endpoint.Namespace,
		Name:      endpoint.Status.QuerySecretRef.Name,
	}, secret); err != nil {
		apiError(w, http.StatusInternalServerError, "read endpoint query credential failed")
		return
	}
	token := strings.TrimSpace(string(secret.Data["token"]))
	if token == "" {
		apiError(w, http.StatusInternalServerError, "endpoint query credential is empty")
		return
	}

	request, err := http.NewRequestWithContext(
		r.Context(),
		method,
		"http://"+endpoint.Status.Endpoint+path,
		strings.NewReader(string(body)),
	)
	if err != nil {
		apiError(w, http.StatusInternalServerError, "build endpoint request failed")
		return
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if len(body) != 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := s.httpClient.Do(request)
	if err != nil {
		apiError(w, http.StatusBadGateway, "DuckDB endpoint request failed")
		return
	}
	defer response.Body.Close()
	w.Header().Set("Content-Type", response.Header.Get("Content-Type"))
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(response.Body, maxProxiedQueryReply))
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
		return fmt.Errorf("OpenEverest request failed: %w", err)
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
		Name:          endpoint.Name,
		Namespace:     endpoint.Namespace,
		K8sCluster:    instance.K8sCluster,
		Instance:      instance.Name,
		Provider:      instance.Provider,
		Adapter:       endpoint.Spec.Target.Adapter,
		AccessMode:    endpoint.Spec.AccessMode,
		Capabilities:  capabilities,
		GrantedRoles:  grantedRoles,
		ReadyReplicas: endpoint.Status.ReadyReplicas,
		Endpoint:      endpoint.Status.Endpoint,
		Conditions:    conditions,
		Target:        endpoint.Status.ResolvedTarget,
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

func callerRequestJWT(r *http.Request) string {
	const prefix = "Bearer "
	authorization := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authorization) > len(prefix) &&
		strings.EqualFold(authorization[:len(prefix)], prefix) {
		return strings.TrimSpace(authorization[len(prefix):])
	}
	return strings.TrimSpace(r.Header.Get("X-Everest-User"))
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
