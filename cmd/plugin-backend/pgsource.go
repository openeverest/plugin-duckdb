package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	postgresURIKey       = "uri"
	maxSourceTables      = 1000
	sourceConnectTimeout = 10 * time.Second
)

// Import jobs only accept plain identifiers, so other names are not offered.
var sourceIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type sourceTable struct {
	Schema string `json:"schema"`
	Table  string `json:"table"`
}

type postgresSourceTables struct {
	SecretName    string        `json:"secretName"`
	ConnectionKey string        `json:"connectionKey"`
	Tables        []sourceTable `json:"tables"`
}

// isPostgresProvider reports whether Instances of the provider are PostgreSQL
// servers. provider-cloudnative-pg and provider-percona-postgresql are the
// names the providers registered before they dropped the "provider-" prefix
// (openeverest/openeverest#4189); they can be dropped after GA.
func isPostgresProvider(provider string) bool {
	switch provider {
	case "cloudnative-pg", "provider-cloudnative-pg",
		"percona-postgresql", "provider-percona-postgresql",
		"postgresql":
		return true
	}
	return false
}

func (s *backendServer) handleListPostgresSources(w http.ResponseWriter, r *http.Request) {
	jwt, err := callerJWT(r)
	if err != nil {
		apiError(w, http.StatusUnauthorized, err.Error())
		return
	}
	namespace := r.URL.Query().Get("namespace")
	if namespace == "" {
		apiError(w, http.StatusBadRequest, "namespace is required")
		return
	}
	items, err := s.listEverestItems(r.Context(), jwt, fmt.Sprintf(
		"/v1/clusters/%s/namespaces/%s/instances",
		url.PathEscape(s.k8sCluster),
		url.PathEscape(namespace),
	))
	if err != nil {
		writeEverestError(w, err)
		return
	}
	names := make([]string, 0)
	for _, item := range items {
		if isPostgresProvider(itemProvider(item)) && instanceIsReady(item) {
			names = append(names, item.Metadata.Name)
		}
	}
	sort.Strings(names)
	writeJSON(w, map[string][]string{"instances": names})
}

func (s *backendServer) handleListPostgresTables(w http.ResponseWriter, r *http.Request) {
	jwt, err := callerJWT(r)
	if err != nil {
		apiError(w, http.StatusUnauthorized, err.Error())
		return
	}
	namespace, name := r.PathValue("namespace"), r.PathValue("instance")
	path := fmt.Sprintf(
		"/v1/clusters/%s/namespaces/%s/instances/%s",
		url.PathEscape(s.k8sCluster),
		url.PathEscape(namespace),
		url.PathEscape(name),
	)
	var item everestListItem
	if err := s.doEverestJSON(r.Context(), jwt, http.MethodGet, path, &item); err != nil {
		writeEverestError(w, err)
		return
	}
	if !isPostgresProvider(itemProvider(item)) {
		apiError(w, http.StatusBadRequest, "instance is not a PostgreSQL Instance")
		return
	}
	secretName := item.Status.ConnectionSecretRef.Name
	if secretName == "" {
		apiError(w, http.StatusConflict, "PostgreSQL connection Secret is not ready")
		return
	}
	// Listing tables uses the instance credentials, so the caller must be
	// allowed to read the connection details themselves.
	var connection map[string]any
	if err := s.doEverestJSON(r.Context(), jwt, http.MethodGet, path+"/connection", &connection); err != nil {
		writeEverestError(w, err)
		return
	}
	secret := &corev1.Secret{}
	if err := s.kube.Get(r.Context(), client.ObjectKey{Namespace: namespace, Name: secretName}, secret); err != nil {
		apiError(w, http.StatusInternalServerError, "could not read the PostgreSQL connection Secret")
		return
	}
	uri := strings.TrimSpace(string(secret.Data[postgresURIKey]))
	if uri == "" {
		apiError(w, http.StatusConflict, "PostgreSQL connection Secret has no connection URI")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), sourceConnectTimeout)
	defer cancel()
	tables, err := s.listTables(ctx, uri)
	if err != nil {
		// Driver errors can quote the connection string, so keep it generic.
		apiError(w, http.StatusBadGateway, "could not list tables in the PostgreSQL database")
		return
	}
	writeJSON(w, postgresSourceTables{
		SecretName:    secretName,
		ConnectionKey: postgresURIKey,
		Tables:        tables,
	})
}

func listPostgresTables(ctx context.Context, uri string) (tables []sourceTable, err error) {
	connection, err := pgx.Connect(ctx, uri)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, connection.Close(ctx)) }()
	rows, err := connection.Query(ctx, `
		SELECT table_schema, table_name FROM information_schema.tables t
		WHERE table_schema NOT IN ('pg_catalog', 'information_schema')
		  AND NOT EXISTS (
			SELECT 1 FROM pg_depend d
			JOIN pg_class c ON c.oid = d.objid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE d.classid = 'pg_class'::regclass AND d.deptype = 'e'
			  AND n.nspname = t.table_schema AND c.relname = t.table_name)
		ORDER BY table_schema, table_name LIMIT $1`, maxSourceTables)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tables = make([]sourceTable, 0)
	for rows.Next() {
		var table sourceTable
		if err := rows.Scan(&table.Schema, &table.Table); err != nil {
			return nil, err
		}
		if sourceIdentifier.MatchString(table.Schema) && sourceIdentifier.MatchString(table.Table) {
			tables = append(tables, table)
		}
	}
	return tables, rows.Err()
}
