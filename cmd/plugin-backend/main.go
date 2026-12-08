package main

import (
	"embed"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

//go:embed dist/main.js assets/DuckDB_icon-lightmode.svg
var frontend embed.FS

func main() {
	kube, err := inClusterClient()
	if err != nil {
		log.Fatal(err)
	}
	mux := newBackendMux(
		kube,
		everestAPIURL(),
		os.Getenv("EVEREST_K8S_CLUSTER"),
	)

	address := ":8080"
	if value := os.Getenv("LISTEN_ADDRESS"); value != "" {
		address = value
	}
	server := &http.Server{
		Addr:              address,
		Handler:           requestLog(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("plugin backend listening on %s", address)
	if err := server.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}

func inClusterClient() (client.Client, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("read in-cluster Kubernetes config: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := duckdbv1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := eventsv1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	kube, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes client: %w", err)
	}
	return kube, nil
}

func everestAPIURL() string {
	if value := os.Getenv("EVEREST_API_URL"); value != "" {
		return strings.TrimRight(value, "/")
	}
	return "http://everest.everest-system.svc.cluster.local:8080"
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func requestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s", r.Method, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}
