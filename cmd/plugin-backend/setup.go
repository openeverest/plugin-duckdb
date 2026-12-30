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

	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	duckLakeProviderName  = "ducklake"
	duckLakeProviderAlias = "provider-ducklake"
)

type setupResource struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Provider  string `json:"provider,omitempty"`
	Ready     bool   `json:"ready"`
}

type setupNamespace struct {
	Namespace string          `json:"namespace"`
	Catalogs  []setupResource `json:"catalogs"`
	Storages  []setupResource `json:"storages"`
}

type setupDiscovery struct {
	K8sCluster string           `json:"k8sCluster"`
	Namespaces []setupNamespace `json:"namespaces"`
	Lakes      []setupResource  `json:"lakes"`
}

type setupRequest struct {
	K8sCluster string `json:"k8sCluster,omitempty"`
	Namespace  string `json:"namespace"`
	Catalog    string `json:"catalog"`
	Storage    string `json:"storage"`
	Name       string `json:"name,omitempty"`
}

// Leaves room for the suffixes of resources named after the Instance.
const maxLakeNameLength = 22

type duckLakeProviderContract struct {
	Spec struct {
		DefaultVersion string `json:"defaultVersion"`
		Components     map[string]struct {
			Type string `json:"type"`
		} `json:"components"`
		Versions []struct {
			Name       string            `json:"name"`
			Components map[string]string `json:"components"`
		} `json:"versions"`
	} `json:"spec"`
}

type everestListItem struct {
	Metadata struct {
		Name              string            `json:"name"`
		Labels            map[string]string `json:"labels"`
		Generation        int64             `json:"generation,omitempty"`
		DeletionTimestamp *string           `json:"deletionTimestamp,omitempty"`
	} `json:"metadata"`
	Spec struct {
		Provider    string `json:"provider"`
		Type        string `json:"type"`
		ProviderRef struct {
			Name string `json:"name"`
		} `json:"providerRef"`
		BackupStorageClassRef struct {
			Name string `json:"name"`
		} `json:"backupStorageClassRef"`
	} `json:"spec"`
	Status struct {
		Phase               string `json:"phase"`
		ConnectionSecretRef struct {
			Name string `json:"name"`
		} `json:"connectionSecretRef"`
		Conditions []struct {
			Type               string `json:"type"`
			Status             string `json:"status"`
			ObservedGeneration int64  `json:"observedGeneration,omitempty"`
		} `json:"conditions"`
	} `json:"status"`
}

func (s *backendServer) handleSetupDiscovery(w http.ResponseWriter, r *http.Request) {
	jwt, err := callerJWT(r)
	if err != nil {
		apiError(w, http.StatusUnauthorized, err.Error())
		return
	}
	discovery, err := s.discoverSetup(r.Context(), jwt, r.URL.Query().Get("k8sCluster"))
	if err != nil {
		writeEverestError(w, err)
		return
	}
	writeJSON(w, discovery)
}

func (s *backendServer) handleCreateSetup(w http.ResponseWriter, r *http.Request) {
	jwt, err := callerJWT(r)
	if err != nil {
		apiError(w, http.StatusUnauthorized, err.Error())
		return
	}
	var req setupRequest
	if err := decodeJSONBody(r, maxBackendQueryBody, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Namespace = strings.TrimSpace(req.Namespace)
	req.Catalog = strings.TrimSpace(req.Catalog)
	req.Storage = strings.TrimSpace(req.Storage)
	if req.Namespace == "" || req.Catalog == "" || req.Storage == "" {
		apiError(w, http.StatusBadRequest, "namespace, catalog, and storage are required")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = setupInstanceName(req.Catalog, req.Storage)
	} else if len(name) > maxLakeNameLength || len(validation.IsDNS1035Label(name)) > 0 {
		apiError(w, http.StatusBadRequest, fmt.Sprintf(
			"name must be at most %d characters of a-z, 0-9 and '-', starting with a letter",
			maxLakeNameLength,
		))
		return
	}
	discovery, err := s.discoverSetup(r.Context(), jwt, req.K8sCluster)
	if err != nil {
		writeEverestError(w, err)
		return
	}
	namespace := namespaceDiscovery(discovery.Namespaces, req.Namespace)
	if namespace == nil ||
		!containsSetupResource(namespace.Catalogs, req.Catalog) ||
		!containsSetupResource(namespace.Storages, req.Storage) {
		apiError(w, http.StatusBadRequest, "selected catalog or storage is not eligible")
		return
	}

	path := fmt.Sprintf(
		"/v1/clusters/%s/namespaces/%s/instances/%s",
		url.PathEscape(discovery.K8sCluster),
		url.PathEscape(req.Namespace),
		url.PathEscape(name),
	)
	existing, getErr := s.getEverestObject(r.Context(), jwt, path)
	if getErr == nil {
		if !setupInstanceMatches(existing, req.Catalog, req.Storage) {
			apiError(w, http.StatusConflict, "an Instance with this name already exists; choose another name")
			return
		}
		writeJSON(w, map[string]any{"created": false, "instance": setupResult(existing, req.Namespace, name)})
		return
	}
	var requestErr *everestError
	if !errors.As(getErr, &requestErr) || requestErr.status != http.StatusNotFound {
		writeEverestError(w, getErr)
		return
	}

	version, components, err := s.resolveDuckLakeDefaults(
		r.Context(),
		jwt,
		discovery.K8sCluster,
	)
	if err != nil {
		writeEverestError(w, err)
		return
	}
	instance := map[string]any{
		"apiVersion": "core.openeverest.io/v1",
		"kind":       "Instance",
		"metadata": map[string]any{
			"name": name,
		},
		"spec": map[string]any{
			"providerRef": map[string]any{"name": duckLakeProviderName},
			"version":     version,
			"topology":    map[string]any{"type": "default"},
			"parameters": map[string]any{
				"catalog": map[string]any{"instanceRef": req.Catalog},
				"storage": map[string]any{"name": req.Storage},
			},
			"components": components,
		},
	}
	created := map[string]any{}
	createPath := fmt.Sprintf(
		"/v1/clusters/%s/namespaces/%s/instances",
		url.PathEscape(discovery.K8sCluster),
		url.PathEscape(req.Namespace),
	)
	err = s.doEverestJSONBody(r.Context(), jwt, http.MethodPost, createPath, instance, &created)
	if err != nil {
		var conflict *everestError
		if errors.As(err, &conflict) && conflict.status == http.StatusConflict {
			existing, getErr = s.getEverestObject(r.Context(), jwt, path)
			if getErr == nil && setupInstanceMatches(existing, req.Catalog, req.Storage) {
				writeJSON(w, map[string]any{"created": false, "instance": setupResult(existing, req.Namespace, name)})
				return
			}
		}
		writeEverestError(w, err)
		return
	}
	writeJSONStatus(w, http.StatusCreated, map[string]any{
		"created":  true,
		"instance": setupResult(created, req.Namespace, name),
	})
}

func (s *backendServer) resolveDuckLakeDefaults(
	ctx context.Context,
	jwt, cluster string,
) (string, map[string]any, error) {
	path := fmt.Sprintf(
		"/v1/clusters/%s/providers/%s",
		url.PathEscape(cluster),
		url.PathEscape(duckLakeProviderName),
	)
	var provider duckLakeProviderContract
	if err := s.doEverestJSON(ctx, jwt, http.MethodGet, path, &provider); err != nil {
		return "", nil, err
	}
	defaultVersion := strings.TrimSpace(provider.Spec.DefaultVersion)
	if defaultVersion == "" {
		return "", nil, &everestError{
			status: http.StatusBadGateway,
			body:   "DuckLake Provider has no default version",
		}
	}
	componentType := strings.TrimSpace(provider.Spec.Components["lakehouse"].Type)
	if componentType == "" {
		return "", nil, &everestError{
			status: http.StatusBadGateway,
			body:   "DuckLake Provider has no lakehouse component",
		}
	}
	for _, bundle := range provider.Spec.Versions {
		if bundle.Name != defaultVersion {
			continue
		}
		componentVersion := strings.TrimSpace(bundle.Components["lakehouse"])
		if componentVersion == "" {
			return "", nil, &everestError{
				status: http.StatusBadGateway,
				body: fmt.Sprintf(
					"DuckLake Provider default version %q has no lakehouse component",
					defaultVersion,
				),
			}
		}
		return defaultVersion, map[string]any{
			"lakehouse": map[string]any{
				"type":    componentType,
				"version": componentVersion,
			},
		}, nil
	}
	return "", nil, &everestError{
		status: http.StatusBadGateway,
		body:   fmt.Sprintf("DuckLake Provider default version %q is not available", defaultVersion),
	}
}

func (s *backendServer) discoverSetup(
	ctx context.Context,
	jwt, requestedCluster string,
) (setupDiscovery, error) {
	cluster, err := s.validateCluster(requestedCluster)
	if err != nil {
		return setupDiscovery{}, err
	}
	var namespaces []string
	if err := s.doEverestJSON(
		ctx,
		jwt,
		http.MethodGet,
		"/v1/clusters/"+url.PathEscape(cluster)+"/namespaces",
		&namespaces,
	); err != nil {
		return setupDiscovery{}, err
	}
	result := setupDiscovery{
		K8sCluster: cluster,
		Namespaces: make([]setupNamespace, 0, len(namespaces)),
		Lakes:      make([]setupResource, 0),
	}
	for _, namespace := range namespaces {
		group := setupNamespace{
			Namespace: namespace,
			Catalogs:  make([]setupResource, 0),
			Storages:  make([]setupResource, 0),
		}
		instances, err := s.listEverestItems(
			ctx,
			jwt,
			fmt.Sprintf(
				"/v1/clusters/%s/namespaces/%s/instances",
				url.PathEscape(cluster),
				url.PathEscape(namespace),
			),
		)
		if err != nil {
			return setupDiscovery{}, err
		}
		for _, item := range instances {
			provider := itemProvider(item)
			resource := setupResource{
				Namespace: namespace,
				Name:      item.Metadata.Name,
				Provider:  provider,
				Ready:     instanceIsReady(item),
			}
			switch provider {
			case "provider-cloudnative-pg", "provider-percona-postgresql", "percona-postgresql", "postgresql":
				if resource.Ready {
					group.Catalogs = append(group.Catalogs, resource)
				}
			case duckLakeProviderName, duckLakeProviderAlias:
				result.Lakes = append(result.Lakes, resource)
			}
		}
		storages, err := s.listEverestItems(
			ctx,
			jwt,
			fmt.Sprintf(
				"/v1/clusters/%s/namespaces/%s/backup-storages",
				url.PathEscape(cluster),
				url.PathEscape(namespace),
			),
		)
		if err != nil {
			return setupDiscovery{}, err
		}
		for _, item := range storages {
			storageType := item.Spec.Type
			if storageType == "" {
				storageType = item.Spec.BackupStorageClassRef.Name
			}
			if storageType != "s3" ||
				item.Metadata.DeletionTimestamp != nil ||
				!acceptedStorageConditionAllows(item) {
				continue
			}
			group.Storages = append(group.Storages, setupResource{
				Namespace: namespace,
				Name:      item.Metadata.Name,
				Ready:     true,
			})
		}
		sort.Slice(group.Catalogs, func(i, j int) bool { return group.Catalogs[i].Name < group.Catalogs[j].Name })
		sort.Slice(group.Storages, func(i, j int) bool { return group.Storages[i].Name < group.Storages[j].Name })
		if len(group.Catalogs) > 0 || len(group.Storages) > 0 {
			result.Namespaces = append(result.Namespaces, group)
		}
	}
	sort.Slice(result.Namespaces, func(i, j int) bool {
		return result.Namespaces[i].Namespace < result.Namespaces[j].Namespace
	})
	sort.Slice(result.Lakes, func(i, j int) bool {
		left := result.Lakes[i].Namespace + "/" + result.Lakes[i].Name
		right := result.Lakes[j].Namespace + "/" + result.Lakes[j].Name
		return left < right
	})
	return result, nil
}

func (s *backendServer) listEverestItems(
	ctx context.Context,
	jwt, path string,
) ([]everestListItem, error) {
	var listed struct {
		Items []everestListItem `json:"items"`
	}
	if err := s.doEverestJSON(ctx, jwt, http.MethodGet, path, &listed); err != nil {
		return nil, err
	}
	return listed.Items, nil
}

func (s *backendServer) getEverestObject(
	ctx context.Context,
	jwt, path string,
) (map[string]any, error) {
	value := map[string]any{}
	if err := s.doEverestJSON(ctx, jwt, http.MethodGet, path, &value); err != nil {
		return nil, err
	}
	return value, nil
}

func (s *backendServer) doEverestJSONBody(
	ctx context.Context,
	jwt, method, path string,
	requestBody, destination any,
) error {
	body, err := json.Marshal(requestBody)
	if err != nil {
		return fmt.Errorf("encode OpenEverest request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, method, s.everestURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+jwt)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/json")
	response, err := s.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("OpenEverest request failed: %w%s", err, coreURLHintSuffix())
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(response.Body, maxEverestErrorBody))
		return &everestError{status: response.StatusCode, body: strings.TrimSpace(string(body))}
	}
	if destination == nil {
		return nil
	}
	if err := json.NewDecoder(response.Body).Decode(destination); err != nil {
		return fmt.Errorf("decode OpenEverest response: %w", err)
	}
	return nil
}

func itemProvider(item everestListItem) string {
	if item.Spec.Provider != "" {
		return item.Spec.Provider
	}
	if item.Spec.ProviderRef.Name != "" {
		return item.Spec.ProviderRef.Name
	}
	return item.Metadata.Labels["core.openeverest.io/provider"]
}

func instanceIsReady(item everestListItem) bool {
	return conditionTrue(item, "Ready") &&
		(item.Status.Phase == "" || item.Status.Phase == "Provisioned")
}

func conditionTrue(item everestListItem, name string) bool {
	for _, condition := range item.Status.Conditions {
		if condition.Type == name && condition.Status == "True" {
			return true
		}
	}
	return false
}

func acceptedStorageConditionAllows(item everestListItem) bool {
	for _, condition := range item.Status.Conditions {
		if condition.Type != "Accepted" {
			continue
		}
		return condition.Status == "True" &&
			condition.ObservedGeneration >= item.Metadata.Generation
	}
	return true
}

func namespaceDiscovery(values []setupNamespace, namespace string) *setupNamespace {
	for index := range values {
		if values[index].Namespace == namespace {
			return &values[index]
		}
	}
	return nil
}

func containsSetupResource(values []setupResource, name string) bool {
	for _, value := range values {
		if value.Name == name {
			return true
		}
	}
	return false
}

func setupInstanceName(catalog, storage string) string {
	sum := sha256.Sum256([]byte(catalog + "\x00" + storage))
	return "ducklake-" + hex.EncodeToString(sum[:])[:12]
}

func setupInstanceMatches(instance map[string]any, catalog, storage string) bool {
	spec, ok := instance["spec"].(map[string]any)
	if !ok {
		return false
	}
	providerRef, _ := spec["providerRef"].(map[string]any)
	if providerRef["name"] != duckLakeProviderName &&
		providerRef["name"] != duckLakeProviderAlias {
		return false
	}
	parameters, _ := spec["parameters"].(map[string]any)
	catalogValue, _ := parameters["catalog"].(map[string]any)
	storageValue, _ := parameters["storage"].(map[string]any)
	return catalogValue["instanceRef"] == catalog && storageValue["name"] == storage
}

func setupResult(instance map[string]any, namespace, name string) setupResource {
	ready := false
	if status, ok := instance["status"].(map[string]any); ok {
		conditions, _ := status["conditions"].([]any)
		for _, raw := range conditions {
			condition, _ := raw.(map[string]any)
			if condition["type"] == "Ready" && condition["status"] == "True" {
				ready = true
			}
		}
	}
	return setupResource{Namespace: namespace, Name: name, Provider: duckLakeProviderName, Ready: ready}
}
