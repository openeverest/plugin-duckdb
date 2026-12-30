package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Until GA, the PostgreSQL providers may register either name
// (openeverest/openeverest#4189).
func TestIsPostgresProvider(t *testing.T) {
	for _, provider := range []string{
		"cloudnative-pg", "provider-cloudnative-pg",
		"percona-postgresql", "provider-percona-postgresql",
	} {
		if !isPostgresProvider(provider) {
			t.Errorf("isPostgresProvider(%q) = false", provider)
		}
	}
	for _, provider := range []string{"ducklake", "percona-server-mongodb"} {
		if isPostgresProvider(provider) {
			t.Errorf("isPostgresProvider(%q) = true", provider)
		}
	}
}

func TestListPostgresTablesRequiresConnectionAccess(t *testing.T) {
	for name, tt := range map[string]struct {
		provider        string
		allowConnection bool
		status          int
		listed          bool
	}{
		"allowed":        {"cloudnative-pg", true, http.StatusOK, true},
		"no access":      {"cloudnative-pg", false, http.StatusForbidden, false},
		"not PostgreSQL": {"ducklake", true, http.StatusBadRequest, false},
	} {
		t.Run(name, func(t *testing.T) {
			everest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/connection") {
					if !tt.allowConnection {
						w.WriteHeader(http.StatusForbidden)
					}
					_, _ = w.Write([]byte(`{}`))
					return
				}
				_, _ = w.Write([]byte(`{"spec":{"providerRef":{"name":"` + tt.provider + `"}},
					"status":{"connectionSecretRef":{"name":"shop-conn"}}}`))
			}))
			defer everest.Close()
			listed := false
			backend := &backendServer{
				everestURL: everest.URL,
				httpClient: everest.Client(),
				k8sCluster: "main",
				kube: fake.NewClientBuilder().WithObjects(&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "shop-conn", Namespace: "team"},
					Data:       map[string][]byte{"uri": []byte("postgresql://app:pw@shop-rw/app")},
				}).Build(),
				listTables: func(context.Context, string) ([]sourceTable, error) {
					listed = true
					return []sourceTable{{Schema: "public", Table: "orders"}}, nil
				},
			}
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			request.Header.Set("Authorization", "Bearer "+testUserJWT)
			request.SetPathValue("namespace", "team")
			request.SetPathValue("instance", "shop")
			response := httptest.NewRecorder()
			backend.handleListPostgresTables(response, request)
			if response.Code != tt.status || listed != tt.listed {
				t.Fatalf("status = %d, listed = %v, body = %s", response.Code, listed, response.Body)
			}
			if strings.Contains(response.Body.String(), "pw@") {
				t.Fatal("response leaks the connection URI")
			}
		})
	}
}
