package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	grantLabel          = "plugin-duckdb.openeverest.io/access-grant"
	instanceLabel       = "plugin-duckdb.openeverest.io/instance"
	grantManagedByLabel = "app.kubernetes.io/managed-by"
	grantManagedBy      = "plugin-user-management"
	grantSubjectKey     = "subject"
	grantRolesKey       = "roles"
	grantCredentialsKey = "credentialsSecret"
	grantCredentialRef  = "credentialsKey"

	roleRead      = "read"
	roleReadWrite = "readWrite"
	roleAdmin     = "admin"
)

type callerIdentity struct {
	Candidates []string
	Subject    string
	Groups     []string
}

func identityFromToken(raw string) (callerIdentity, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return callerIdentity{}, fmt.Errorf("X-Everest-User is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return callerIdentity{}, fmt.Errorf("decode X-Everest-User claims: %w", err)
	}
	var claims struct {
		Subject           string   `json:"sub"`
		PreferredUsername string   `json:"preferred_username"`
		Email             string   `json:"email"`
		Groups            []string `json:"groups"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return callerIdentity{}, fmt.Errorf("decode X-Everest-User claims: %w", err)
	}
	candidates := make([]string, 0, len(claims.Groups)+4)
	if claims.Subject != "" {
		candidates = append(candidates, claims.Subject)
		if username, capability, ok := strings.Cut(claims.Subject, ":"); ok &&
			capability == "login" && username != "" {
			candidates = append(candidates, username)
		}
	}
	for _, value := range []string{claims.PreferredUsername, claims.Email} {
		if value != "" {
			candidates = append(candidates, value)
		}
	}
	candidates = append(candidates, claims.Groups...)
	unique := make([]string, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || seen[candidate] {
			continue
		}
		seen[candidate] = true
		unique = append(unique, candidate)
	}
	if len(unique) == 0 {
		return callerIdentity{}, fmt.Errorf("X-Everest-User has no subject or groups")
	}
	subject := claims.Subject
	if subject == "" {
		subject = claims.PreferredUsername
	}
	if subject == "" {
		subject = claims.Email
	}
	if subject == "" && len(claims.Groups) > 0 {
		subject = claims.Groups[0]
	}
	return callerIdentity{
		Candidates: unique,
		Subject:    subject,
		Groups:     append([]string(nil), claims.Groups...),
	}, nil
}

func (s *backendServer) instanceGrantRoles(
	ctx context.Context,
	jwt string,
	instance duckLakeInstance,
) ([]string, error) {
	identity, err := identityFromToken(jwt)
	if err != nil {
		return nil, &everestError{status: http.StatusUnauthorized, body: err.Error()}
	}
	roles := make(map[string]bool)
	for _, candidate := range identity.Candidates {
		secret := &corev1.Secret{}
		key := client.ObjectKey{
			Namespace: instance.Namespace,
			Name:      accessGrantName(instance.Name, candidate),
		}
		if err := s.kube.Get(ctx, key, secret); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("get DuckDB access grant %q: %w", key.Name, err)
		}
		if secret.Labels[grantLabel] != "true" ||
			secret.Labels[grantManagedByLabel] != grantManagedBy ||
			secret.Labels[instanceLabel] != instance.Name ||
			string(secret.Data[grantSubjectKey]) != candidate {
			continue
		}
		if err := s.validateGrantCredential(ctx, instance.Namespace, secret); err != nil {
			return nil, err
		}
		var granted []string
		if err := json.Unmarshal(secret.Data[grantRolesKey], &granted); err != nil {
			return nil, fmt.Errorf("decode DuckDB access grant %q: %w", key.Name, err)
		}
		for _, role := range granted {
			switch role {
			case roleRead, roleReadWrite, roleAdmin:
				roles[role] = true
			default:
				return nil, fmt.Errorf("DuckDB access grant %q contains role %q", key.Name, role)
			}
		}
	}
	result := make([]string, 0, len(roles))
	for _, role := range []string{roleRead, roleReadWrite, roleAdmin} {
		if roles[role] {
			result = append(result, role)
		}
	}
	return result, nil
}

func (s *backendServer) validateGrantCredential(
	ctx context.Context,
	namespace string,
	grant *corev1.Secret,
) error {
	name := string(grant.Data[grantCredentialsKey])
	key := string(grant.Data[grantCredentialRef])
	if name == "" || key == "" {
		return fmt.Errorf("DuckDB access grant %q has no credential reference", grant.Name)
	}
	credential := &corev1.Secret{}
	if err := s.kube.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, credential); err != nil {
		if apierrors.IsNotFound(err) {
			return &everestError{
				status: http.StatusForbidden,
				body:   "DuckDB endpoint grant credentials were revoked",
			}
		}
		return fmt.Errorf("get DuckDB grant credential %q: %w", name, err)
	}
	value := strings.TrimSpace(string(credential.Data[key]))
	if !strings.HasPrefix(value, "oe_duckdb_") || len(value) < 50 {
		return fmt.Errorf("DuckDB access grant %q has invalid credentials", grant.Name)
	}
	return nil
}

func accessGrantName(instance, subject string) string {
	sum := sha256.Sum256([]byte(instance + "\x00" + subject))
	return "duckdb-access-" + hex.EncodeToString(sum[:])[:16]
}

func roleAllows(roles []string, required string) bool {
	for _, role := range roles {
		switch required {
		case roleRead:
			if role == roleRead || role == roleReadWrite || role == roleAdmin {
				return true
			}
		case roleReadWrite:
			if role == roleReadWrite || role == roleAdmin {
				return true
			}
		case roleAdmin:
			if role == roleAdmin {
				return true
			}
		}
	}
	return false
}

func writeEntitlementError(w http.ResponseWriter, err error) {
	var requestErr *everestError
	if errors.As(err, &requestErr) {
		switch requestErr.status {
		case http.StatusUnauthorized:
			apiError(w, http.StatusUnauthorized, "OpenEverest authentication required")
			return
		case http.StatusForbidden:
			apiError(w, http.StatusForbidden, requestErr.body)
			return
		}
	}
	apiError(w, http.StatusInternalServerError, "resolve DuckDB endpoint entitlement failed")
}
