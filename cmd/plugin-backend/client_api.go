package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	"github.com/openeverest/plugin-duckdb/internal/query"
)

const (
	clientSessionTTL   = 15 * time.Minute
	maxClientSessions  = 1024
	defaultClientPage  = 100
	maxClientPage      = 1000
	clientTokenPrefix  = "oe_duckdb_session_"
	clientTokenEntropy = 32
)

type clientSession struct {
	tokenHash        [sha256.Size]byte
	subject          string
	namespace        string
	endpoint         string
	grantName        string
	instance         string
	connectionSecret string
	credentialSecret string
	credentialKey    string
	credentialHash   [sha256.Size]byte
	expiresAt        time.Time
}

type clientSessionStore struct {
	mu       sync.Mutex
	sessions map[string]clientSession
	now      func() time.Time
	ttl      time.Duration
	limit    int
}

func newClientSessionStore() *clientSessionStore {
	return &clientSessionStore{
		sessions: make(map[string]clientSession),
		now:      time.Now,
		ttl:      clientSessionTTL,
		limit:    maxClientSessions,
	}
}

func (s *clientSessionStore) create(session clientSession) (string, error) {
	raw := make([]byte, clientTokenEntropy)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate client session: %w", err)
	}
	token := clientTokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
	session.tokenHash = sha256.Sum256([]byte(token))
	now := s.now().UTC()
	session.expiresAt = now.Add(s.ttl)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	for len(s.sessions) >= s.limit {
		var oldestKey string
		var oldest time.Time
		for key, candidate := range s.sessions {
			if oldestKey == "" || candidate.expiresAt.Before(oldest) {
				oldestKey, oldest = key, candidate.expiresAt
			}
		}
		delete(s.sessions, oldestKey)
	}
	key := session.tokenHash
	s.sessions[string(key[:])] = session
	return token, nil
}

func (s *clientSessionStore) get(token string) (clientSession, bool) {
	sum := sha256.Sum256([]byte(token))
	key := string(sum[:])
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	session, ok := s.sessions[key]
	if !ok || subtle.ConstantTimeCompare(session.tokenHash[:], sum[:]) != 1 {
		return clientSession{}, false
	}
	return session, true
}

func (s *clientSessionStore) pruneLocked(now time.Time) {
	for key, session := range s.sessions {
		if !session.expiresAt.After(now) {
			delete(s.sessions, key)
		}
	}
}

type clientSessionRequest struct {
	Namespace string `json:"namespace"`
	Endpoint  string `json:"endpoint"`
}

type clientSessionResponse struct {
	AccessToken string    `json:"accessToken"`
	TokenType   string    `json:"tokenType"`
	ExpiresAt   time.Time `json:"expiresAt"`
	Scope       struct {
		Namespace string `json:"namespace"`
		Endpoint  string `json:"endpoint"`
		Role      string `json:"role"`
	} `json:"scope"`
}

type clientQueryRequest struct {
	ID         string `json:"id,omitempty"`
	SQL        string `json:"sql"`
	Parameters []any  `json:"parameters,omitempty"`
	PageSize   int    `json:"pageSize,omitempty"`
}

type clientResult struct {
	QueryID       string           `json:"queryId"`
	Columns       []string         `json:"columns"`
	Rows          []map[string]any `json:"rows"`
	RowCount      int              `json:"rowCount"`
	TotalRowCount int              `json:"totalRowCount"`
	Truncated     bool             `json:"truncated"`
	Offset        int              `json:"offset"`
	NextCursor    string           `json:"nextCursor,omitempty"`
}

type clientQueryStatus struct {
	ID          string        `json:"id"`
	State       string        `json:"state"`
	SubmittedAt time.Time     `json:"submittedAt"`
	StartedAt   time.Time     `json:"startedAt"`
	FinishedAt  *time.Time    `json:"finishedAt,omitempty"`
	DurationMS  int64         `json:"durationMs,omitempty"`
	Result      *clientResult `json:"result,omitempty"`
	Error       *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type runtimeQueryStatus struct {
	ID          string              `json:"id"`
	State       string              `json:"state"`
	SubmittedAt time.Time           `json:"submittedAt"`
	StartedAt   time.Time           `json:"startedAt"`
	FinishedAt  *time.Time          `json:"finishedAt,omitempty"`
	DurationMS  int64               `json:"durationMs,omitempty"`
	Result      *query.Result       `json:"result,omitempty"`
	Error       *clientAPIErrorBody `json:"error,omitempty"`
}

type clientAPIErrorBody struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable,omitempty"`
}

func (s *backendServer) handleCreateClientSession(w http.ResponseWriter, r *http.Request) {
	key, ok := bearerToken(r)
	if !ok || !strings.HasPrefix(key, "oe_duckdb_") || strings.HasPrefix(key, clientTokenPrefix) {
		writeClientError(w, http.StatusUnauthorized, "invalid_client_credential", "a valid DuckDB access key is required")
		return
	}
	var req clientSessionRequest
	if err := decodeJSONBody(r, 32*1024, &req); err != nil {
		writeClientError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	req.Namespace, req.Endpoint = strings.TrimSpace(req.Namespace), strings.TrimSpace(req.Endpoint)
	if req.Namespace == "" || req.Endpoint == "" {
		writeClientError(w, http.StatusBadRequest, "invalid_request", "namespace and endpoint are required")
		return
	}
	endpoint, instance, grant, role, credentialHash, err := s.authorizeClientKey(
		r.Context(), key, req.Namespace, req.Endpoint,
	)
	if err != nil {
		writeClientAuthError(w, err)
		return
	}
	session := clientSession{
		subject:          string(grant.Data[grantSubjectKey]),
		namespace:        endpoint.Namespace,
		endpoint:         endpoint.Name,
		grantName:        grant.Name,
		instance:         instance.Name,
		connectionSecret: endpoint.Spec.Target.ConnectionSecretRef.Name,
		credentialSecret: string(grant.Data[grantCredentialsKey]),
		credentialKey:    string(grant.Data[grantCredentialRef]),
		credentialHash:   credentialHash,
	}
	token, err := s.clientSessions.create(session)
	if err != nil {
		writeClientError(w, http.StatusInternalServerError, "session_error", "could not create client session")
		return
	}
	created, _ := s.clientSessions.get(token)
	response := clientSessionResponse{AccessToken: token, TokenType: "Bearer", ExpiresAt: created.expiresAt}
	response.Scope.Namespace = endpoint.Namespace
	response.Scope.Endpoint = endpoint.Name
	response.Scope.Role = role
	writeJSON(w, response)
}

func (s *backendServer) handleClientQuery(w http.ResponseWriter, r *http.Request) {
	_, endpoint, instance, err := s.authorizeClientSession(r)
	if err != nil {
		writeClientAuthError(w, err)
		return
	}
	var req clientQueryRequest
	if err := decodeJSONBody(r, maxBackendQueryBody, &req); err != nil {
		writeClientError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if strings.TrimSpace(req.SQL) == "" {
		writeClientError(w, http.StatusBadRequest, "invalid_request", "sql is required")
		return
	}
	if strings.TrimSpace(req.ID) == "" {
		value := make([]byte, 16)
		if _, err := rand.Read(value); err != nil {
			writeClientError(w, http.StatusInternalServerError, "request_error", "could not generate query id")
			return
		}
		req.ID = hex.EncodeToString(value)
	}
	if !auditQueryID.MatchString(req.ID) {
		writeClientError(w, http.StatusBadRequest, "invalid_request", "query id is invalid")
		return
	}
	pageSize, ok := normalizePageSize(req.PageSize)
	if !ok {
		writeClientError(w, http.StatusBadRequest, "invalid_request",
			fmt.Sprintf("pageSize must be between 1 and %d", maxClientPage))
		return
	}
	payload, err := json.Marshal(query.Request{
		ID: req.ID, SQL: req.SQL, Parameters: req.Parameters,
	})
	if err != nil {
		writeClientError(w, http.StatusInternalServerError, "request_error", "could not encode query")
		return
	}
	started := time.Now()
	fingerprint := queryFingerprint(req.SQL)
	session, _ := s.clientSessions.get(mustBearerToken(r))
	identity := callerIdentity{Subject: session.subject}
	lease, limits, err := s.acquireQueryQuota(r, endpoint, instance, identity)
	if err != nil {
		quotaErrorResponse(w, err)
		return
	}
	defer func() {
		releaseContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = lease.Release(releaseContext)
	}()
	actor := redactedSubject(identity)
	ownerKey := endpoint.Namespace + "/" + endpoint.Name + "/" + req.ID
	claimed, err := s.quotaManager.ClaimOwner(
		r.Context(), ownerKey, actor, defaultQueryOwnershipRetention,
	)
	if err != nil {
		quotaErrorResponse(w, err)
		return
	}
	if !claimed {
		writeClientError(w, http.StatusConflict, "query_id_conflict", "query id is owned by another caller")
		return
	}
	gatewayQueryActive(1)
	defer gatewayQueryActive(-1)
	s.recordQueryEvent(r.Context(), endpoint, instance, actor, safeAuditQueryID(req.ID),
		fingerprint, "QuerySubmitted", "Normal", 0, 0, "")
	status, _, body, err := s.endpointRequest(
		withRequestQuota(r, limits), endpoint, http.MethodPost, "/api/v1/query", payload,
	)
	if err != nil {
		writeEndpointTransportError(w, err)
		return
	}
	if status != http.StatusOK {
		rows, code := responseRowCount(body), responseErrorCode(body)
		s.recordQueryEvent(r.Context(), endpoint, instance, actor, safeAuditQueryID(req.ID),
			fingerprint, "QueryFailed", "Warning", time.Since(started), rows, code)
		copyEndpointResponse(w, status, body)
		return
	}
	var result query.Result
	if err := json.Unmarshal(body, &result); err != nil {
		writeClientError(w, http.StatusBadGateway, "invalid_runtime_response", "DuckDB runtime returned an invalid result")
		return
	}
	page, err := makeClientResult(result, 0, pageSize)
	if err != nil {
		writeClientError(w, http.StatusBadGateway, "invalid_runtime_response", err.Error())
		return
	}
	s.recordQueryEvent(r.Context(), endpoint, instance, actor, safeAuditQueryID(req.ID),
		fingerprint, "QueryCompleted", "Normal", time.Since(started), result.RowCount, "")
	writeJSON(w, page)
}

func (s *backendServer) handleClientQueryStatus(w http.ResponseWriter, r *http.Request) {
	session, endpoint, _, err := s.authorizeClientSession(r)
	if err != nil {
		writeClientAuthError(w, err)
		return
	}
	if !s.authorizeClientQueryOwner(r.Context(), session.subject, endpoint, r.PathValue("id")) {
		writeClientError(w, http.StatusForbidden, "query_forbidden", "query is owned by another caller")
		return
	}
	offset, pageSize, err := parsePageRequest(r)
	if err != nil {
		writeClientError(w, http.StatusBadRequest, "invalid_page", err.Error())
		return
	}
	path := "/api/v1/queries/" + url.PathEscape(r.PathValue("id"))
	status, _, body, err := s.endpointRequest(r, endpoint, http.MethodGet, path, nil)
	if err != nil {
		writeEndpointTransportError(w, err)
		return
	}
	if status != http.StatusOK {
		copyEndpointResponse(w, status, body)
		return
	}
	var runtimeStatus runtimeQueryStatus
	if err := json.Unmarshal(body, &runtimeStatus); err != nil {
		writeClientError(w, http.StatusBadGateway, "invalid_runtime_response", "DuckDB runtime returned an invalid status")
		return
	}
	response := clientQueryStatus{
		ID: runtimeStatus.ID, State: runtimeStatus.State, SubmittedAt: runtimeStatus.SubmittedAt,
		StartedAt: runtimeStatus.StartedAt, FinishedAt: runtimeStatus.FinishedAt,
		DurationMS: runtimeStatus.DurationMS,
	}
	if runtimeStatus.Error != nil {
		response.Error = &struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}{Code: runtimeStatus.Error.Code, Message: runtimeStatus.Error.Message}
	}
	if runtimeStatus.Result != nil {
		page, err := makeClientResult(*runtimeStatus.Result, offset, pageSize)
		if err != nil {
			writeClientError(w, http.StatusBadRequest, "invalid_page", err.Error())
			return
		}
		response.Result = &page
	}
	writeJSON(w, response)
}

func (s *backendServer) handleClientCancelQuery(w http.ResponseWriter, r *http.Request) {
	session, endpoint, instance, err := s.authorizeClientSession(r)
	if err != nil {
		writeClientAuthError(w, err)
		return
	}
	if !s.authorizeClientQueryOwner(r.Context(), session.subject, endpoint, r.PathValue("id")) {
		writeClientError(w, http.StatusForbidden, "query_forbidden", "query is owned by another caller")
		return
	}
	path := "/api/v1/queries/" + url.PathEscape(r.PathValue("id"))
	status, _, body, err := s.endpointRequest(r, endpoint, http.MethodDelete, path, nil)
	if err != nil {
		writeEndpointTransportError(w, err)
		return
	}
	reason, severity, code := "QueryCanceled", "Normal", ""
	if status >= http.StatusBadRequest {
		reason, severity, code = "QueryCancelFailed", "Warning", responseErrorCode(body)
	}
	s.recordQueryEvent(r.Context(), endpoint, instance,
		redactedSubject(callerIdentity{Subject: session.subject}),
		safeAuditQueryID(r.PathValue("id")), "", reason, severity, 0, 0, code)
	copyEndpointResponse(w, status, body)
}

func (s *backendServer) authorizeClientQueryOwner(
	ctx context.Context,
	subject string,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
	queryID string,
) bool {
	owned, known, err := s.quotaManager.OwnerMatches(
		ctx,
		endpoint.Namespace+"/"+endpoint.Name+"/"+safeAuditQueryID(queryID),
		redactedSubject(callerIdentity{Subject: subject}),
	)
	if err != nil {
		return false
	}
	return !known || owned
}

func (s *backendServer) authorizeClientSession(
	r *http.Request,
) (clientSession, *duckdbv1alpha1.DuckDBEndpoint, duckLakeInstance, error) {
	token, ok := bearerToken(r)
	if !ok || !strings.HasPrefix(token, clientTokenPrefix) {
		return clientSession{}, nil, duckLakeInstance{}, clientDenied("invalid_client_session", "a valid client session is required")
	}
	session, ok := s.clientSessions.get(token)
	if !ok {
		return clientSession{}, nil, duckLakeInstance{}, clientDenied("invalid_client_session", "client session is expired or unknown")
	}
	if session.namespace != r.PathValue("namespace") || session.endpoint != r.PathValue("endpoint") {
		return clientSession{}, nil, duckLakeInstance{}, clientDenied("session_scope", "client session is not valid for this endpoint")
	}
	endpoint := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := s.kube.Get(r.Context(), client.ObjectKey{Namespace: session.namespace, Name: session.endpoint}, endpoint); err != nil {
		if apierrors.IsNotFound(err) {
			return clientSession{}, nil, duckLakeInstance{}, clientDenied("endpoint_not_found", "DuckDB endpoint was not found")
		}
		return clientSession{}, nil, duckLakeInstance{}, err
	}
	instance, err := s.canonicalEndpointInstance(r.Context(), endpoint)
	if err != nil || instance.Name != session.instance ||
		instance.ConnectionSecret != session.connectionSecret {
		return clientSession{}, nil, duckLakeInstance{}, clientDenied(
			"endpoint_mapping_changed",
			"DuckDB endpoint is no longer bound to the authorized Instance",
		)
	}
	grant := &corev1.Secret{}
	if err := s.kube.Get(r.Context(), client.ObjectKey{Namespace: session.namespace, Name: session.grantName}, grant); err != nil {
		return clientSession{}, nil, duckLakeInstance{}, clientDenied("grant_revoked", "DuckDB endpoint grant was revoked")
	}
	credentialHash, roles, err := validateClientGrant(r.Context(), s.kube, grant, endpoint)
	if err != nil || credentialHash != session.credentialHash ||
		string(grant.Data[grantSubjectKey]) != session.subject ||
		string(grant.Data[grantCredentialsKey]) != session.credentialSecret ||
		string(grant.Data[grantCredentialRef]) != session.credentialKey {
		return clientSession{}, nil, duckLakeInstance{}, clientDenied("grant_revoked", "DuckDB endpoint grant was revoked")
	}
	required := requiredClientRole(endpoint)
	if !roleAllows(roles, required) {
		return clientSession{}, nil, duckLakeInstance{}, clientDenied("insufficient_grant", "DuckDB endpoint grant does not allow this action")
	}
	return session, endpoint, duckLakeInstance{
		Namespace:        endpoint.Namespace,
		Name:             instance.Name,
		Provider:         instance.Provider,
		ConnectionSecret: instance.ConnectionSecret,
	}, nil
}

func (s *backendServer) authorizeClientKey(
	ctx context.Context,
	key, namespace, endpointName string,
) (*duckdbv1alpha1.DuckDBEndpoint, duckLakeInstance, *corev1.Secret, string, [sha256.Size]byte, error) {
	endpoint := &duckdbv1alpha1.DuckDBEndpoint{}
	if err := s.kube.Get(ctx, client.ObjectKey{Namespace: namespace, Name: endpointName}, endpoint); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, duckLakeInstance{}, nil, "", [sha256.Size]byte{}, clientDenied("endpoint_not_found", "DuckDB endpoint was not found")
		}
		return nil, duckLakeInstance{}, nil, "", [sha256.Size]byte{}, err
	}
	instance, err := s.canonicalEndpointInstance(ctx, endpoint)
	if err != nil {
		return nil, duckLakeInstance{}, nil, "", [sha256.Size]byte{}, clientDenied(
			"endpoint_mapping_invalid",
			"DuckDB endpoint Instance mapping is invalid",
		)
	}
	var grants corev1.SecretList
	if err := s.kube.List(ctx, &grants,
		client.InNamespace(namespace),
		client.MatchingLabels{grantLabel: "true", instanceLabel: instance.Name},
	); err != nil {
		return nil, duckLakeInstance{}, nil, "", [sha256.Size]byte{}, err
	}
	keyHash := sha256.Sum256([]byte(key))
	required := requiredClientRole(endpoint)
	for i := range grants.Items {
		grant := &grants.Items[i]
		credentialHash, roles, err := validateClientGrant(ctx, s.kube, grant, endpoint)
		if err != nil || subtle.ConstantTimeCompare(credentialHash[:], keyHash[:]) != 1 {
			continue
		}
		if !roleAllows(roles, required) {
			return nil, duckLakeInstance{}, nil, "", [sha256.Size]byte{}, clientDenied("insufficient_grant", "DuckDB endpoint grant does not allow this action")
		}
		role := roleRead
		if roleAllows(roles, roleAdmin) {
			role = roleAdmin
		} else if roleAllows(roles, roleReadWrite) {
			role = roleReadWrite
		}
		return endpoint, instance, grant, role, credentialHash, nil
	}
	return nil, duckLakeInstance{}, nil, "", [sha256.Size]byte{}, clientDenied("invalid_client_credential", "DuckDB access key is invalid or revoked")
}

func (s *backendServer) canonicalEndpointInstance(
	ctx context.Context,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) (duckLakeInstance, error) {
	if endpoint.Spec.Target.Adapter != "ducklake" {
		return duckLakeInstance{}, errors.New("endpoint adapter is not DuckLake")
	}
	name := strings.TrimSpace(endpoint.Spec.Target.ConnectionSecretRef.Name)
	if name == "" {
		return duckLakeInstance{}, errors.New("endpoint has no connection Secret")
	}
	secret := &corev1.Secret{}
	if err := s.kube.Get(ctx, client.ObjectKey{
		Namespace: endpoint.Namespace,
		Name:      name,
	}, secret); err != nil {
		return duckLakeInstance{}, err
	}
	instanceName := strings.TrimSpace(secret.Labels["app.kubernetes.io/instance"])
	provider := strings.TrimSpace(string(secret.Data["provider"]))
	if provider == "" {
		provider = strings.TrimSpace(secret.Labels["core.openeverest.io/provider"])
	}
	ownedByInstance := false
	for _, owner := range secret.OwnerReferences {
		if owner.Controller != nil && *owner.Controller &&
			owner.APIVersion == "core.openeverest.io/v1alpha1" &&
			owner.Kind == "Instance" &&
			owner.Name == instanceName {
			ownedByInstance = true
			break
		}
	}
	if instanceName == "" || secret.Labels["app.kubernetes.io/managed-by"] != "everest" ||
		(provider != "ducklake" && provider != "provider-ducklake") ||
		strings.TrimSpace(string(secret.Data["targetType"])) != "ducklake" ||
		secret.Name != name || !ownedByInstance {
		return duckLakeInstance{}, errors.New("connection Secret is not canonical DuckLake state")
	}
	labeledInstance := strings.TrimSpace(
		endpoint.Labels["plugin-duckdb.openeverest.io/lakehouse-instance"],
	)
	if labeledInstance != instanceName {
		return duckLakeInstance{}, errors.New("endpoint lakehouse label does not match connection Secret")
	}
	return duckLakeInstance{
		K8sCluster:       s.k8sCluster,
		Namespace:        endpoint.Namespace,
		Name:             instanceName,
		Provider:         provider,
		ConnectionSecret: secret.Name,
	}, nil
}

func validateClientGrant(
	ctx context.Context,
	kube client.Client,
	grant *corev1.Secret,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) ([sha256.Size]byte, []string, error) {
	instance := endpoint.Labels["plugin-duckdb.openeverest.io/lakehouse-instance"]
	if grant.Labels[grantLabel] != "true" ||
		grant.Labels[grantManagedByLabel] != grantManagedBy ||
		grant.Labels[instanceLabel] != instance ||
		grant.Namespace != endpoint.Namespace ||
		string(grant.Data[grantSubjectKey]) == "" {
		return [sha256.Size]byte{}, nil, errors.New("invalid grant metadata")
	}
	var roles []string
	if err := json.Unmarshal(grant.Data[grantRolesKey], &roles); err != nil {
		return [sha256.Size]byte{}, nil, errors.New("invalid grant roles")
	}
	name, key := string(grant.Data[grantCredentialsKey]), string(grant.Data[grantCredentialRef])
	if name == "" || key == "" {
		return [sha256.Size]byte{}, nil, errors.New("grant has no credential")
	}
	credential := &corev1.Secret{}
	if err := kube.Get(ctx, client.ObjectKey{Namespace: grant.Namespace, Name: name}, credential); err != nil {
		return [sha256.Size]byte{}, nil, err
	}
	value := strings.TrimSpace(string(credential.Data[key]))
	if !strings.HasPrefix(value, "oe_duckdb_") || len(value) < 50 {
		return [sha256.Size]byte{}, nil, errors.New("invalid grant credential")
	}
	return sha256.Sum256([]byte(value)), roles, nil
}

func requiredClientRole(endpoint *duckdbv1alpha1.DuckDBEndpoint) string {
	if endpoint.Spec.AccessMode == duckdbv1alpha1.AccessModeReadWrite {
		return roleReadWrite
	}
	return roleRead
}

func makeClientResult(result query.Result, offset, pageSize int) (clientResult, error) {
	if offset < 0 || offset > len(result.Rows) {
		return clientResult{}, fmt.Errorf("cursor is outside the bounded result")
	}
	end := min(offset+pageSize, len(result.Rows))
	rows := result.Rows[offset:end]
	response := clientResult{
		QueryID: result.QueryID, Columns: result.Columns, Rows: rows, RowCount: len(rows),
		TotalRowCount: result.RowCount, Truncated: result.Truncated, Offset: offset,
	}
	if end < len(result.Rows) {
		response.NextCursor = strconv.Itoa(end)
	}
	return response, nil
}

func parsePageRequest(r *http.Request) (int, int, error) {
	offset := 0
	if cursor := strings.TrimSpace(r.URL.Query().Get("cursor")); cursor != "" {
		parsed, err := strconv.Atoi(cursor)
		if err != nil || parsed < 0 {
			return 0, 0, errors.New("cursor must be a non-negative integer")
		}
		offset = parsed
	}
	pageSize := defaultClientPage
	if raw := strings.TrimSpace(r.URL.Query().Get("pageSize")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			return 0, 0, errors.New("pageSize is invalid")
		}
		var ok bool
		pageSize, ok = normalizePageSize(parsed)
		if !ok {
			return 0, 0, fmt.Errorf("pageSize must be between 1 and %d", maxClientPage)
		}
	}
	return offset, pageSize, nil
}

func normalizePageSize(value int) (int, bool) {
	if value == 0 {
		return defaultClientPage, true
	}
	return value, value > 0 && value <= maxClientPage
}

func bearerToken(r *http.Request) (string, bool) {
	const prefix = "Bearer "
	value := r.Header.Get("Authorization")
	if len(value) <= len(prefix) || !strings.HasPrefix(value, prefix) {
		return "", false
	}
	value = strings.TrimSpace(strings.TrimPrefix(value, prefix))
	return value, value != ""
}

func mustBearerToken(r *http.Request) string {
	value, _ := bearerToken(r)
	return value
}

type clientDenial struct {
	code    string
	message string
}

func (e *clientDenial) Error() string { return e.message }

func clientDenied(code, message string) error {
	return &clientDenial{code: code, message: message}
}

func writeClientAuthError(w http.ResponseWriter, err error) {
	var denial *clientDenial
	if errors.As(err, &denial) {
		status := http.StatusUnauthorized
		switch denial.code {
		case "insufficient_grant":
			status = http.StatusForbidden
		case "endpoint_not_found":
			status = http.StatusNotFound
		case "session_scope":
			status = http.StatusForbidden
		case "grant_revoked":
			status = http.StatusForbidden
		case "unsupported_endpoint":
			status = http.StatusForbidden
		case "endpoint_mapping_invalid", "endpoint_mapping_changed":
			status = http.StatusForbidden
		}
		writeClientError(w, status, denial.code, denial.message)
		return
	}
	writeClientError(w, http.StatusInternalServerError, "authorization_error", "could not resolve DuckDB access grant")
}

func writeClientError(w http.ResponseWriter, status int, code, message string) {
	writeJSONStatus(w, status, struct {
		Error clientAPIErrorBody `json:"error"`
	}{Error: clientAPIErrorBody{Code: code, Message: message}})
}

func writeJSONStatus(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func copyEndpointResponse(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func serveOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = io.WriteString(w, clientOpenAPI)
}
