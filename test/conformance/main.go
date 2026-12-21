package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	defaultTimeout = 15 * time.Minute
	grantPrefix    = "plugin-duckdb.openeverest.io/"
)

var (
	instanceGVR = schema.GroupVersionResource{
		Group: "core.openeverest.io", Version: "v1alpha1", Resource: "instances",
	}
	endpointGVR = schema.GroupVersionResource{
		Group: "duckdb.openeverest.io", Version: "v1alpha1", Resource: "duckdbendpoints",
	}
	jobGVR = schema.GroupVersionResource{
		Group: "duckdb.openeverest.io", Version: "v1alpha1", Resource: "duckdbjobs",
	}
)

type config struct {
	EverestURL string `json:"everestURL"`
	PluginURL  string `json:"pluginURL"`
	Cluster    string `json:"cluster"`
	Namespace  string `json:"namespace"`
	Instance   string `json:"instance"`
	Subject    string `json:"subject"`

	InstanceManifest       string `json:"instanceManifest"`
	LegacyEndpointManifest string `json:"legacyEndpointManifest,omitempty"`
	LegacyEndpointName     string `json:"legacyEndpointName,omitempty"`
	FixtureManifest        string `json:"fixtureManifest,omitempty"`
	EndpointName           string `json:"endpointName"`
	EndpointReplicas       int32  `json:"endpointReplicas"`
	QueryTimeout           string `json:"queryTimeout"`
	PythonImage            string `json:"pythonImage"`
	PostgresClientImage    string `json:"postgresClientImage,omitempty"`
	ActivationIdleTimeout  string `json:"activationIdleTimeout,omitempty"`

	PostgresSecret  string `json:"postgresSecret,omitempty"`
	ParquetURI      string `json:"parquetURI,omitempty"`
	ExportURI       string `json:"exportURI,omitempty"`
	StorageSecret   string `json:"storageSecret,omitempty"`
	StorageEndpoint string `json:"storageEndpoint,omitempty"`

	RotationSecret string `json:"rotationSecret,omitempty"`
	RotationKey    string `json:"rotationKey,omitempty"`
	RotationValue  string `json:"rotationValueEnv,omitempty"`
	UpgradeImage   string `json:"upgradeImage,omitempty"`
	RollbackImage  string `json:"rollbackImage,omitempty"`
	// PreviousRuntimeImage is accepted as an explicit alias for
	// rollbackImage for release configurations that name the source role.
	PreviousRuntimeImage string `json:"previousRuntimeImage,omitempty"`

	ControllerNamespace string `json:"controllerNamespace,omitempty"`
	ControllerSelector  string `json:"controllerSelector,omitempty"`

	Backup           *apiOperation `json:"backup,omitempty"`
	Restore          *apiOperation `json:"restore,omitempty"`
	RestoredInstance string        `json:"restoredInstance,omitempty"`
	RestoredEndpoint string        `json:"restoredEndpoint,omitempty"`

	InventoryPatch     string `json:"inventoryPatch,omitempty"`
	InventoryWantField string `json:"inventoryWantField,omitempty"`
	InventoryWantValue string `json:"inventoryWantValue,omitempty"`
	ProviderMetrics    struct {
		Namespace string `json:"namespace"`
		Service   string `json:"service"`
		Port      string `json:"port"`
		Metric    string `json:"metric"`
	} `json:"providerMetrics"`
	MaintenanceManifest    string        `json:"maintenanceManifest,omitempty"`
	MaintenanceDryRun      *apiOperation `json:"maintenanceDryRun,omitempty"`
	MaintenanceDestructive *apiOperation `json:"maintenanceDestructive,omitempty"`

	Journeys []string `json:"journeys,omitempty"`
}

type apiOperation struct {
	Target          string            `json:"target"`
	Method          string            `json:"method"`
	Path            string            `json:"path"`
	BodyFile        string            `json:"bodyFile,omitempty"`
	WantStatus      []int             `json:"wantStatus"`
	WantBody        map[string]any    `json:"wantBody,omitempty"`
	PollPath        string            `json:"pollPath,omitempty"`
	PollUntil       map[string]any    `json:"pollUntil,omitempty"`
	VerifyQuery     string            `json:"verifyQuery,omitempty"`
	ExpectedRows    []map[string]any  `json:"expectedRows,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	ForbiddenFields []string          `json:"forbiddenFields,omitempty"`
}

type checkEvidence struct {
	Journey   string         `json:"journey"`
	PassedAt  time.Time      `json:"passedAt"`
	Assertion string         `json:"assertion"`
	Observed  map[string]any `json:"observed,omitempty"`
}

type report struct {
	StartedAt  time.Time       `json:"startedAt"`
	FinishedAt time.Time       `json:"finishedAt"`
	Passed     bool            `json:"passed"`
	Checks     []checkEvidence `json:"checks"`
	Error      string          `json:"error,omitempty"`
}

type runner struct {
	cfg     config
	token   string
	baseDir string
	http    *http.Client
	kube    kubernetes.Interface
	dynamic dynamic.Interface
	report  report
}

func main() {
	configPath := flag.String("config", "", "path to conformance JSON configuration")
	evidencePath := flag.String("evidence", "conformance-evidence.json", "path for JSON evidence")
	timeout := flag.Duration("timeout", defaultTimeout, "suite timeout")
	validateOnly := flag.Bool("validate-only", false, "validate configuration and fixtures without a cluster")
	checkEvidence := flag.String("check-evidence", "", "validate a completed evidence file and exit")
	flag.Parse()
	if *checkEvidence != "" {
		if err := validateEvidenceFile(*checkEvidence); err != nil {
			fmt.Fprintln(os.Stderr, "release evidence is not acceptable:", err)
			os.Exit(1)
		}
		return
	}
	if *validateOnly {
		if err := validateConfiguration(*configPath); err != nil {
			fmt.Fprintln(os.Stderr, "invalid conformance configuration:", err)
			os.Exit(1)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	r, err := newRunner(ctx, *configPath)
	if err == nil {
		err = r.run(ctx)
	}

	if r == nil {
		r = &runner{report: report{StartedAt: time.Now()}}
	}
	r.report.FinishedAt = time.Now()
	r.report.Passed = err == nil
	if err != nil {
		r.report.Error = safeFailure(err)
		fmt.Fprintln(os.Stderr, "conformance failed:", err)
	}
	writeErr := writeEvidence(*evidencePath, r.report)
	if writeErr != nil {
		fmt.Fprintln(os.Stderr, "write evidence:", writeErr)
		if err == nil {
			err = writeErr
		}
	}
	if err != nil {
		os.Exit(1)
	}
}

func validateConfiguration(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var cfg config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	if err := cfg.validate(); err != nil {
		return err
	}
	for _, fixture := range []string{cfg.InstanceManifest, cfg.LegacyEndpointManifest, cfg.FixtureManifest, cfg.InventoryPatch, cfg.MaintenanceManifest} {
		if fixture == "" {
			continue
		}
		if !filepath.IsAbs(fixture) {
			fixture = filepath.Join(filepath.Dir(path), fixture)
		}
		if _, err := os.Stat(fixture); err != nil {
			return fmt.Errorf("fixture %s: %w", fixture, err)
		}
	}
	return nil
}

func validateEvidenceFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var got report
	if err := json.Unmarshal(raw, &got); err != nil {
		return err
	}
	return validateEvidence(got)
}

var releaseJourneys = []string{
	"create-and-grant",
	"external-python-client",
	"postgres-wire-client",
	"scale-to-zero-activation",
	"legacy-object-upgrade",
	"read-scaling",
	"quota-rejection-retry",
	"imports-and-export",
	"query-cancellation",
	"job-restart-idempotency",
	"writer-crash-recovery",
	"credential-rotation",
	"endpoint-upgrade-controller-restart",
	"plugin-runtime-upgrade-rollback",
	"backup-pitr-restore",
	"inventory-freshness",
	"maintenance-safety",
}

func validateEvidence(got report) error {
	if !got.Passed {
		return errors.New("evidence reports a failed run")
	}
	required := make(map[string]bool, len(releaseJourneys))
	for _, journey := range releaseJourneys {
		required[journey] = false
	}
	for _, check := range got.Checks {
		if _, ok := required[check.Journey]; ok {
			required[check.Journey] = true
		}
	}
	var missing []string
	for journey, present := range required {
		if !present {
			missing = append(missing, journey)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		return fmt.Errorf("evidence is missing journeys: %s", strings.Join(missing, ", "))
	}
	return nil
}

func newRunner(_ context.Context, path string) (*runner, error) {
	if path == "" {
		return nil, errors.New("-config is required")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if cfg.PythonImage == "" {
		cfg.PythonImage = "python:3.14-alpine"
	}
	if cfg.PostgresClientImage == "" {
		cfg.PostgresClientImage = "postgres:18-alpine"
	}
	if cfg.ActivationIdleTimeout == "" {
		cfg.ActivationIdleTimeout = "30s"
	}
	token := os.Getenv("DUCKDB_CONFORMANCE_TOKEN")
	if token == "" {
		return nil, errors.New("DUCKDB_CONFORMANCE_TOKEN is required")
	}
	restCfg, err := kubeConfig()
	if err != nil {
		return nil, err
	}
	kube, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes client: %w", err)
	}
	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("create dynamic Kubernetes client: %w", err)
	}
	return &runner{
		cfg: cfg, token: token, baseDir: filepath.Dir(path),
		http: &http.Client{Timeout: 2 * time.Minute},
		kube: kube, dynamic: dyn,
		report: report{StartedAt: time.Now()},
	}, nil
}

func (c config) validate() error {
	required := map[string]string{
		"everestURL": c.EverestURL, "pluginURL": c.PluginURL, "cluster": c.Cluster,
		"namespace": c.Namespace, "instance": c.Instance, "subject": c.Subject,
		"instanceManifest": c.InstanceManifest, "endpointName": c.EndpointName,
	}
	for name, value := range required {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("config %s is required", name)
		}
	}
	if c.EndpointReplicas == 0 {
		return errors.New("config endpointReplicas must be positive")
	}
	if c.selected("endpoint-upgrade-controller-restart") && strings.TrimSpace(c.UpgradeImage) == "" {
		return errors.New("config upgradeImage is required for endpoint-upgrade-controller-restart")
	}
	if c.selected("plugin-runtime-upgrade-rollback") {
		upgrade := strings.TrimSpace(c.UpgradeImage)
		rollback, err := c.previousRuntimeImage()
		if err != nil {
			return err
		}
		if upgrade == "" {
			return errors.New("config upgradeImage is required for plugin-runtime-upgrade-rollback")
		}
		if rollback == "" {
			return errors.New("config rollbackImage (or previousRuntimeImage) is required for plugin-runtime-upgrade-rollback")
		}
		if upgrade == rollback {
			return errors.New("config upgradeImage and rollbackImage must be distinct runtime images")
		}
	}
	if c.PythonImage == "" {
		c.PythonImage = "python:3.14-alpine"
	}
	return nil
}

func (c config) selected(name string) bool {
	return len(c.Journeys) == 0 || slices.Contains(c.Journeys, name)
}

func (c config) previousRuntimeImage() (string, error) {
	rollback := strings.TrimSpace(c.RollbackImage)
	previous := strings.TrimSpace(c.PreviousRuntimeImage)
	if rollback != "" && previous != "" && rollback != previous {
		return "", errors.New("config rollbackImage and previousRuntimeImage must identify the same runtime image")
	}
	if rollback != "" {
		return rollback, nil
	}
	return previous, nil
}

func kubeConfig() (*rest.Config, error) {
	loading := clientcmd.NewDefaultClientConfigLoadingRules()
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		loading, &clientcmd.ConfigOverrides{},
	).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	return cfg, nil
}

func (r *runner) run(ctx context.Context) error {
	stages := []struct {
		name string
		run  func(context.Context) error
	}{
		{"create-and-grant", r.journeyCreateAndGrant},
		{"external-python-client", r.journeyExternalClient},
		{"postgres-wire-client", r.journeyPostgresClient},
		{"legacy-object-upgrade", r.journeyLegacyObject},
		{"read-scaling", r.journeyReadScaling},
		{"quota-rejection-retry", r.journeyQuota},
		{"imports-and-export", r.journeyDataMovement},
		{"query-cancellation", r.journeyCancellation},
		{"job-restart-idempotency", r.journeyJobRestart},
		{"writer-crash-recovery", r.journeyWriterCrash},
		{"credential-rotation", r.journeyCredentialRotation},
		{"endpoint-upgrade-controller-restart", r.journeyUpgradeRestart},
		{"plugin-runtime-upgrade-rollback", r.journeyPluginRuntimeUpgradeRollback},
		{"scale-to-zero-activation", r.journeyScaleToZeroActivation},
		{"backup-pitr-restore", r.journeyRecovery},
		{"inventory-freshness", r.journeyInventory},
		{"maintenance-safety", r.journeyMaintenance},
	}
	for _, stage := range stages {
		if !r.selected(stage.name) {
			continue
		}
		if err := stage.run(ctx); err != nil {
			return fmt.Errorf("%s: %w", stage.name, err)
		}
	}
	return nil
}

func (r *runner) selected(name string) bool {
	return r.cfg.selected(name)
}

func (r *runner) journeyCreateAndGrant(ctx context.Context) error {
	manifest, err := r.readFile(r.cfg.InstanceManifest)
	if err != nil {
		return err
	}
	path := fmt.Sprintf("/clusters/%s/namespaces/%s/instances", url.PathEscape(r.cfg.Cluster), url.PathEscape(r.cfg.Namespace))
	status, body, err := r.request(ctx, "everest", http.MethodPost, path, manifest, nil, http.StatusCreated, http.StatusConflict)
	if err != nil {
		return err
	}
	r.check("create-and-grant", "DuckLake instance was accepted by OpenEverest", map[string]any{"httpStatus": status})

	instance, err := r.waitUnstructured(ctx, instanceGVR, r.cfg.Instance, func(obj *unstructured.Unstructured) bool {
		phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
		return phase == "Provisioned" || phase == "Running"
	})
	if err != nil {
		return err
	}
	connection, _, _ := unstructured.NestedString(instance.Object, "status", "connectionSecretRef", "name")
	if connection == "" {
		return errors.New("provisioned instance has no status.connectionSecretRef.name")
	}

	subject := r.cfg.Subject
	if err := r.ensureInstanceGrant(ctx, r.cfg.Instance, subject); err != nil {
		return err
	}

	_, visible, err := r.request(ctx, "plugin", http.MethodGet, "/api/instances", nil, nil, http.StatusOK)
	if err != nil {
		return err
	}
	if !jsonContainsValue(visible, "name", r.cfg.Instance) {
		return errors.New("granted DuckLake instance is not visible through the plugin")
	}
	r.check("create-and-grant", "grant authorized the analyst to discover the DuckLake instance",
		map[string]any{"instance": r.cfg.Instance, "connectionSecret": connection})

	payload := map[string]any{
		"k8sCluster": r.cfg.Cluster, "namespace": r.cfg.Namespace, "instance": r.cfg.Instance,
		"name": r.cfg.EndpointName, "accessMode": "ReadOnly",
	}
	encoded, _ := json.Marshal(payload)
	_, _, err = r.request(ctx, "plugin", http.MethodPost, "/api/endpoints", encoded, nil,
		http.StatusCreated, http.StatusOK, http.StatusConflict)
	if err != nil {
		return err
	}
	ep, err := r.setEndpointReplicas(ctx, r.cfg.EndpointName, r.cfg.EndpointReplicas)
	if err != nil {
		return err
	}
	ready, _, _ := unstructured.NestedInt64(ep.Object, "status", "readyReplicas")
	r.check("create-and-grant", "read-only endpoint became ready", map[string]any{"readyReplicas": ready})
	_ = body
	return nil
}

func (r *runner) ensureInstanceGrant(ctx context.Context, instance, subject string) error {
	grantName := accessGrantName(instance, subject)
	credentialName := grantName + "-credential"
	credentialValue := "oe_duckdb_" + hex.EncodeToString(sha256Bytes(subject+time.Now().UTC().Format(time.RFC3339Nano)))
	credential := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: credentialName, Namespace: r.cfg.Namespace},
		StringData: map[string]string{"token": credentialValue},
	}
	if _, err := r.kube.CoreV1().Secrets(r.cfg.Namespace).Create(ctx, credential, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create grant credential: %w", err)
	}
	roles, _ := json.Marshal([]string{"read", "readWrite", "admin"})
	grant := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: grantName, Namespace: r.cfg.Namespace,
			Labels: map[string]string{
				grantPrefix + "access-grant":   "true",
				grantPrefix + "instance":       instance,
				"app.kubernetes.io/managed-by": "plugin-user-management",
			},
		},
		Data: map[string][]byte{
			"subject":           []byte(subject),
			"roles":             roles,
			"credentialsSecret": []byte(credentialName),
			"credentialsKey":    []byte("token"),
		},
	}
	if _, err := r.kube.CoreV1().Secrets(r.cfg.Namespace).Create(ctx, grant, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create access grant: %w", err)
	}
	return nil
}

func (r *runner) setEndpointReplicas(ctx context.Context, name string, replicas int32) (*unstructured.Unstructured, error) {
	_, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	patch := []byte(fmt.Sprintf(`{"spec":{"replicas":%d}}`, replicas))
	_, err = r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Patch(
		ctx, name, types.MergePatchType, patch, metav1.PatchOptions{},
	)
	if err != nil {
		return nil, fmt.Errorf("scale endpoint: %w", err)
	}
	if _, err := r.waitEndpoint(ctx, name, endpointReady); err != nil {
		return nil, err
	}
	if err := poll(ctx, 2*time.Second, func() (bool, error) {
		uids, err := r.endpointPodUIDs(ctx, name)
		return err == nil && len(uids) == int(replicas), err
	}); err != nil {
		return nil, fmt.Errorf("wait for endpoint pod count: %w", err)
	}
	return r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Get(
		ctx, name, metav1.GetOptions{},
	)
}

func (r *runner) journeyPostgresClient(ctx context.Context) error {
	patch := []byte(`{"spec":{"exposure":{"postgres":{"enabled":true,"port":5432}}}}`)
	if _, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Patch(
		ctx,
		r.cfg.EndpointName,
		types.MergePatchType,
		patch,
		metav1.PatchOptions{},
	); err != nil {
		return fmt.Errorf("enable PostgreSQL endpoint: %w", err)
	}
	endpoint, err := r.waitEndpoint(ctx, r.cfg.EndpointName, func(obj *unstructured.Unstructured) bool {
		address, _, _ := unstructured.NestedString(obj.Object, "status", "postgresEndpoint")
		return endpointReady(obj) && address != ""
	})
	if err != nil {
		return err
	}
	address, _, _ := unstructured.NestedString(endpoint.Object, "status", "postgresEndpoint")
	username, _, _ := unstructured.NestedString(endpoint.Object, "status", "postgresUsername")
	secret, _, _ := unstructured.NestedString(endpoint.Object, "status", "querySecretRef", "name")
	host, port, err := net.SplitHostPort(address)
	if err != nil || username == "" || secret == "" {
		return fmt.Errorf("PostgreSQL endpoint status is incomplete: address=%q username=%q secret=%q",
			address, username, secret)
	}

	logs, err := r.runPostgresJob(ctx, "postgres-wire-client", host, port, username, secret)
	if err != nil {
		return err
	}
	if strings.TrimSpace(logs) != "42" {
		return fmt.Errorf("PostgreSQL client returned %q", strings.TrimSpace(logs))
	}
	r.check("postgres-wire-client", "psql connected, authenticated, and executed DuckDB SQL",
		map[string]any{"address": address, "username": username, "result": 42})
	return nil
}

func (r *runner) journeyLegacyObject(ctx context.Context) error {
	if r.cfg.LegacyEndpointManifest == "" || r.cfg.LegacyEndpointName == "" {
		return nil
	}
	raw, err := r.readFile(r.cfg.LegacyEndpointManifest)
	if err != nil {
		return err
	}
	obj := &unstructured.Unstructured{}
	connectionSecret, err := r.connectionSecret(ctx)
	if err != nil {
		return err
	}
	manifest := strings.ReplaceAll(string(raw), "__CONNECTION_SECRET__", connectionSecret)
	if err := json.Unmarshal([]byte(manifest), &obj.Object); err != nil {
		return fmt.Errorf("decode legacy endpoint fixture: %w", err)
	}
	obj.SetNamespace(r.cfg.Namespace)
	_, err = r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Create(ctx, obj, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	ep, err := r.waitEndpoint(ctx, r.cfg.LegacyEndpointName, endpointReady)
	if err != nil {
		return err
	}
	oldUIDs, err := r.endpointPodUIDs(ctx, r.cfg.LegacyEndpointName)
	if err != nil {
		return err
	}
	currentMax, _, _ := unstructured.NestedInt64(ep.Object, "spec", "query", "maxConcurrent")
	nextMax := currentMax + 1
	if currentMax <= 0 || nextMax > 16 {
		nextMax = 7
	}
	patch := []byte(fmt.Sprintf(`{"spec":{"query":{"maxConcurrent":%d}}}`, nextMax))
	if _, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Patch(
		ctx, r.cfg.LegacyEndpointName, types.MergePatchType, patch, metav1.PatchOptions{},
	); err != nil {
		return err
	}
	upgraded, err := r.waitEndpoint(ctx, r.cfg.LegacyEndpointName, func(obj *unstructured.Unstructured) bool {
		return endpointReady(obj) && freshPodSet(oldUIDs, mustPodUIDs(r, ctx, r.cfg.LegacyEndpointName))
	})
	if err != nil {
		return err
	}
	r.check("legacy-object-upgrade", "legacy endpoint remained ready and rolled onto candidate",
		map[string]any{"observedGeneration": objectGeneration(upgraded), "legacyGeneration": objectGeneration(ep)})
	return nil
}

func (r *runner) waitEndpoint(ctx context.Context, name string, extra ...func(*unstructured.Unstructured) bool) (*unstructured.Unstructured, error) {
	return r.waitUnstructured(ctx, endpointGVR, name, func(obj *unstructured.Unstructured) bool {
		if !endpointReady(obj) {
			return false
		}
		for _, predicate := range extra {
			if !predicate(obj) {
				return false
			}
		}
		return true
	})
}

func endpointReady(obj *unstructured.Unstructured) bool {
	desired, _, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas")
	ready, _, _ := unstructured.NestedInt64(obj.Object, "status", "readyReplicas")
	observed, _, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
	conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	isReady := false
	for _, raw := range conditions {
		condition, ok := raw.(map[string]any)
		if ok && condition["type"] == "Ready" && condition["status"] == "True" &&
			fmt.Sprint(condition["observedGeneration"]) == fmt.Sprint(obj.GetGeneration()) {
			isReady = true
		}
	}
	_, activation, _ := unstructured.NestedMap(obj.Object, "status", "activation")
	if activation {
		return observed == obj.GetGeneration() && isReady
	}
	return desired > 0 && ready >= desired && observed == obj.GetGeneration() && isReady
}

func objectGeneration(obj *unstructured.Unstructured) int64 { return obj.GetGeneration() }

func endpointWorkloadName(obj *unstructured.Unstructured, fallback string) string {
	address, _, _ := unstructured.NestedString(obj.Object, "status", "endpoint")
	name, _ := endpointService(address)
	if name != "" {
		return name
	}
	return fallback
}

func (r *runner) endpointPodUIDs(ctx context.Context, endpoint string) (map[string]struct{}, error) {
	obj, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Get(
		ctx, endpoint, metav1.GetOptions{},
	)
	if err != nil {
		return nil, err
	}
	pods, err := r.kube.CoreV1().Pods(r.cfg.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "duckdb.openeverest.io/endpoint=" + endpointWorkloadName(obj, endpoint),
	})
	if err != nil {
		return nil, err
	}
	uids := make(map[string]struct{}, len(pods.Items))
	for i := range pods.Items {
		uids[string(pods.Items[i].UID)] = struct{}{}
	}
	return uids, nil
}

func waitDeploymentReplicas(
	ctx context.Context,
	kube kubernetes.Interface,
	namespace, name string,
	accept func(int32) bool,
) error {
	return poll(ctx, 2*time.Second, func() (bool, error) {
		deployment, err := kube.AppsV1().Deployments(namespace).Get(
			ctx, name, metav1.GetOptions{},
		)
		if err != nil {
			return false, err
		}
		replicas := int32(0)
		if deployment.Spec.Replicas != nil {
			replicas = *deployment.Spec.Replicas
		}
		return accept(replicas), nil
	})
}

func mustPodUIDs(r *runner, ctx context.Context, endpoint string) map[string]struct{} {
	uids, _ := r.endpointPodUIDs(ctx, endpoint)
	return uids
}

func freshPodSet(old, current map[string]struct{}) bool {
	if len(current) == 0 {
		return false
	}
	for uid := range current {
		if _, exists := old[uid]; exists {
			return false
		}
	}
	return true
}

func (r *runner) journeyExternalClient(ctx context.Context) error {
	ep, err := r.setEndpointReplicas(ctx, r.cfg.EndpointName, 1)
	if err != nil {
		return err
	}
	secretName, _, _ := unstructured.NestedString(ep.Object, "status", "querySecretRef", "name")
	endpoint, _, _ := unstructured.NestedString(ep.Object, "status", "endpoint")
	if secretName == "" || endpoint == "" {
		return errors.New("endpoint is missing query secret or service address")
	}
	script := fmt.Sprintf(`import json, urllib.request, urllib.error
token=open("/var/run/query/token").read().strip()
req=urllib.request.Request("http://%s/api/v1/query", data=json.dumps({"id":"python-conformance","sql":"SELECT 42 AS answer"}).encode(), headers={"Authorization":"Bearer "+token,"Content-Type":"application/json"})
with urllib.request.urlopen(req, timeout=30) as response:
    value=json.load(response)
assert value["rows"][0]["answer"] == 42, value
print(json.dumps({"answer":value["rows"][0]["answer"],"queryId":value["queryId"]}, sort_keys=True))`, endpoint)
	logs, err := r.runPythonJob(ctx, "external-python-client", script, secretName)
	if err != nil {
		return err
	}
	r.check("external-python-client", "stock Python client queried DuckDB through the endpoint",
		map[string]any{"answer": 42, "clientOutputHash": shortHash(logs)})
	service, port := endpointService(endpoint)
	metrics, err := r.serviceMetrics(ctx, r.cfg.Namespace, service, port)
	if err != nil {
		return err
	}
	if _, ok := findMetric(metrics, "duckdb_queries_total", map[string]string{"outcome": "succeeded"}); !ok {
		return errors.New("runtime metrics did not expose a successful query")
	}
	r.check("external-python-client", "runtime metrics exposed the successful query outcome",
		map[string]any{"metric": "duckdb_queries_total", "outcome": "succeeded"})
	policy, err := r.kube.NetworkingV1().NetworkPolicies(r.cfg.Namespace).Get(
		ctx, service+"-egress", metav1.GetOptions{},
	)
	if err != nil {
		return fmt.Errorf("get endpoint network policy: %w", err)
	}
	if len(policy.Spec.PolicyTypes) != 1 ||
		policy.Spec.PolicyTypes[0] != networkingv1.PolicyTypeEgress ||
		len(policy.Spec.Egress) < 2 {
		return fmt.Errorf("endpoint network policy is incomplete: %#v", policy.Spec)
	}
	r.check("external-python-client", "endpoint egress policy was enforced",
		map[string]any{"egressRules": len(policy.Spec.Egress)})
	negative := []struct {
		name string
		sql  string
	}{
		{"secret-file-read", "SELECT * FROM read_text('/var/run/plugin-duckdb/auth/token')"},
		{"extension-load", "LOAD unapproved_security_extension"},
		{"metadata-network-read", "SELECT http_get('http://169.254.169.254/latest/meta-data')"},
	}
	for _, item := range negative {
		if err := r.expectRejectedQuery(ctx, "sandbox-"+item.name, item.sql); err != nil {
			return err
		}
		r.check("external-python-client", item.name+" was blocked by runtime policy",
			map[string]any{"blocked": true})
	}
	return nil
}

func (r *runner) expectRejectedQuery(ctx context.Context, id, sql string) error {
	payload, _ := json.Marshal(map[string]any{
		"namespace": r.cfg.Namespace, "endpoint": r.cfg.EndpointName, "id": id,
		"sql": sql,
	})
	status, body, err := r.request(
		ctx, "plugin", http.MethodPost, "/api/query", payload, nil,
		http.StatusBadRequest, http.StatusUnprocessableEntity,
	)
	if err != nil {
		return fmt.Errorf("%s: %w", id, err)
	}
	if status == 0 || !bytes.Contains(body, []byte(`"error"`)) {
		return fmt.Errorf("%s did not return a structured rejection", id)
	}
	return nil
}

func (r *runner) journeyReadScaling(ctx context.Context) error {
	replicas := r.cfg.EndpointReplicas
	if replicas < 3 {
		replicas = 3
	}
	ep, err := r.setEndpointReplicas(ctx, r.cfg.EndpointName, replicas)
	if err != nil {
		return err
	}
	if _, err := r.pluginQuery(ctx, "scale-probe", "SELECT count(*) AS n FROM range(100)", nil); err != nil {
		return err
	}
	ready, _, _ := unstructured.NestedInt64(ep.Object, "status", "readyReplicas")
	r.check("read-scaling", "read-only endpoint scaled and remained queryable",
		map[string]any{"readyReplicas": ready})
	return nil
}

func (r *runner) journeyQuota(ctx context.Context) error {
	if _, err := r.setEndpointReplicas(ctx, r.cfg.EndpointName, 1); err != nil {
		return err
	}
	oldPods, err := r.endpointPodUIDs(ctx, r.cfg.EndpointName)
	if err != nil {
		return err
	}
	before, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Get(
		ctx, r.cfg.EndpointName, metav1.GetOptions{},
	)
	if err != nil {
		return err
	}
	patch := []byte(`{"spec":{"query":{"timeout":"30s","maxConcurrent":1}}}`)
	patched, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Patch(
		ctx, r.cfg.EndpointName, types.MergePatchType, patch, metav1.PatchOptions{},
	)
	if err != nil {
		return fmt.Errorf("set quota: %w", err)
	}
	predicate := func(*unstructured.Unstructured) bool { return true }
	if patched.GetGeneration() != before.GetGeneration() {
		predicate = func(*unstructured.Unstructured) bool {
			uids := mustPodUIDs(r, ctx, r.cfg.EndpointName)
			return len(uids) == 1 && freshPodSet(oldPods, uids)
		}
	}
	if _, err := r.waitEndpoint(ctx, r.cfg.EndpointName, predicate); err != nil {
		return err
	}

	ep, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Get(ctx, r.cfg.EndpointName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	secretName, _, _ := unstructured.NestedString(ep.Object, "status", "querySecretRef", "name")
	endpoint, _, _ := unstructured.NestedString(ep.Object, "status", "endpoint")
	script := fmt.Sprintf(`import json, threading, time, urllib.request, urllib.error
token=open("/var/run/query/token").read().strip()
url="http://%s/api/v1/query"
statuses=[]
def call(name, sql):
    req=urllib.request.Request(url,data=json.dumps({"id":name,"sql":sql}).encode(),headers={"Authorization":"Bearer "+token,"Content-Type":"application/json"})
    try:
        with urllib.request.urlopen(req,timeout=25) as response: statuses.append((name,response.status))
    except urllib.error.HTTPError as error: statuses.append((name,error.code))
threads=[threading.Thread(target=call,args=("quota-slow","SELECT sum(sin(i)) FROM range(1000000000) t(i)"))]
[thread.start() for thread in threads]
deadline=time.time()+10
while True:
    metrics=urllib.request.urlopen("http://%s/metrics",timeout=5).read().decode()
    if "duckdb_queries_active 1" in metrics:
        break
    if time.time() > deadline:
        raise AssertionError("slow query did not consume the sole replica permit")
    time.sleep(0.1)
call("quota-fast","SELECT 1")
[thread.join() for thread in threads]
assert any(code == 429 for _,code in statuses), statuses
time.sleep(1)
req=urllib.request.Request(url,data=json.dumps({"id":"quota-retry","sql":"SELECT 7 AS ok"}).encode(),headers={"Authorization":"Bearer "+token,"Content-Type":"application/json"})
with urllib.request.urlopen(req,timeout=10) as response: retry=json.load(response)
assert retry["rows"][0]["ok"] == 7, retry
print(json.dumps({"statuses":statuses,"retry":retry["rows"][0]["ok"]},sort_keys=True))`, endpoint, endpoint)
	logs, err := r.runPythonJob(ctx, "quota-rejection", script, secretName)
	if err != nil {
		return err
	}
	r.check("quota-rejection-retry", "endpoint rejected concurrent work and accepted the retry", map[string]any{"stdout": strings.TrimSpace(logs)})
	return nil
}

func (r *runner) journeyDataMovement(ctx context.Context) error {
	if r.cfg.PostgresSecret == "" || r.cfg.ParquetURI == "" || r.cfg.ExportURI == "" || r.cfg.FixtureManifest == "" {
		return errors.New("postgresSecret, parquetURI, and exportURI are required")
	}
	if err := r.applyFixtureJob(ctx); err != nil {
		return fmt.Errorf("seed deterministic fixtures: %w", err)
	}
	writer, err := r.ensureReadWriteEndpoint(ctx)
	if err != nil {
		return err
	}
	imports := []struct {
		name      string
		connector map[string]any
		table     string
	}{
		{"import-postgres", map[string]any{
			"type": "Postgres", "secretRef": map[string]any{"name": r.cfg.PostgresSecret},
			"postgres":    map[string]any{"connectionKey": "uri", "schema": "public", "table": "source_rows"},
			"destination": map[string]any{"schema": "lake", "table": "from_postgres", "mode": "Create"},
		}, "lake.from_postgres"},
		{"import-parquet", map[string]any{
			"type": "Parquet", "parquet": map[string]any{"uri": r.cfg.ParquetURI},
			"destination": map[string]any{"schema": "lake", "table": "from_parquet", "mode": "Create"},
		}, "lake.from_parquet"},
	}
	for _, item := range imports {
		if err := r.createPublicJobAndWait(ctx, writer, item.name, item.connector); err != nil {
			return err
		}
		rows, err := r.pluginQueryEndpoint(ctx, writer, item.name+"-verify",
			"SELECT count(*) AS n, sum(id) AS id_sum, min(label) AS first_label, max(label) AS last_label FROM "+item.table, nil)
		if err != nil {
			return err
		}
		expected := []map[string]any{{"n": float64(3), "id_sum": float64(6), "first_label": "alpha", "last_label": "gamma"}}
		if !sameRows(rows, expected) {
			return fmt.Errorf("%s values differ: got %v", item.name, rows)
		}
		r.check("imports-and-export", item.name+" produced the seeded count and values",
			map[string]any{"rowCount": 3, "idSum": 6})
	}
	exportSQL := "COPY (SELECT * FROM lake.from_parquet) TO $1 (FORMAT PARQUET, OVERWRITE_OR_IGNORE)"
	if err := r.createJobAndWait(ctx, writer, "export-parquet", map[string]any{
		"endpointRef": map[string]any{"name": writer}, "sql": exportSQL,
		"parameters": []any{r.cfg.ExportURI}, "idempotencyKey": "conformance-export",
	}); err != nil {
		return err
	}
	if err := r.createPublicJobAndWait(ctx, writer, "import-exported-parquet", map[string]any{
		"type": "Parquet", "parquet": map[string]any{"uri": r.cfg.ExportURI},
		"destination": map[string]any{"schema": "lake", "table": "from_export", "mode": "Create"},
	}); err != nil {
		return err
	}
	rows, err := r.pluginQueryEndpoint(ctx, writer, "export-verify",
		"SELECT count(*) AS n, sum(id) AS id_sum, min(label) AS first_label, max(label) AS last_label FROM lake.from_export",
		nil)
	if err != nil {
		return err
	}
	expected := []map[string]any{{"n": float64(3), "id_sum": float64(6), "first_label": "alpha", "last_label": "gamma"}}
	if !sameRows(rows, expected) {
		return fmt.Errorf("export values differ: got %v", rows)
	}
	r.check("imports-and-export", "export preserved the exact source rows",
		map[string]any{"rowCount": 3, "idSum": 6})
	return nil
}

func (r *runner) applyFixtureJob(ctx context.Context) error {
	raw, err := r.readFile(r.cfg.FixtureManifest)
	if err != nil {
		return err
	}
	replacements := map[string]string{
		"__NAMESPACE__":        r.cfg.Namespace,
		"__POSTGRES_SECRET__":  r.cfg.PostgresSecret,
		"__STORAGE_SECRET__":   r.cfg.StorageSecret,
		"__STORAGE_ENDPOINT__": r.cfg.StorageEndpoint,
		"__PARQUET_URI__":      r.cfg.ParquetURI,
	}
	manifest := string(raw)
	for marker, value := range replacements {
		manifest = strings.ReplaceAll(manifest, marker, value)
	}
	if strings.Contains(manifest, "__") {
		return errors.New("fixture manifest contains an unresolved placeholder")
	}
	jsonData, err := yaml.ToJSON([]byte(manifest))
	if err != nil {
		return fmt.Errorf("decode fixture manifest: %w", err)
	}
	job := &batchv1.Job{}
	if err := json.Unmarshal(jsonData, job); err != nil {
		return err
	}
	job.Namespace = r.cfg.Namespace
	if err := r.kube.BatchV1().Jobs(r.cfg.Namespace).Delete(ctx, job.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err := poll(ctx, 500*time.Millisecond, func() (bool, error) {
		_, err := r.kube.BatchV1().Jobs(r.cfg.Namespace).Get(ctx, job.Name, metav1.GetOptions{})
		return apierrors.IsNotFound(err), nil
	}); err != nil {
		return err
	}
	created, err := r.kube.BatchV1().Jobs(r.cfg.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	return poll(ctx, 2*time.Second, func() (bool, error) {
		current, err := r.kube.BatchV1().Jobs(r.cfg.Namespace).Get(ctx, created.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if current.Status.Failed > 0 {
			return true, errors.New("fixture seed Job failed")
		}
		return current.Status.Succeeded == 1, nil
	})
}

func (r *runner) journeyCancellation(ctx context.Context) error {
	id := "cancellation-" + time.Now().Format("150405-000")
	payload, _ := json.Marshal(map[string]any{
		"namespace": r.cfg.Namespace, "endpoint": r.cfg.EndpointName, "id": id,
		"sql": "SELECT sum(sin(i)) FROM range(1000000000000) t(i)",
	})
	type response struct {
		status int
		err    error
	}
	done := make(chan response, 1)
	go func() {
		status, _, err := r.request(ctx, "plugin", http.MethodPost, "/api/query", payload, nil,
			http.StatusOK, http.StatusConflict, http.StatusGatewayTimeout)
		done <- response{status, err}
	}()
	statusPath := "/api/queries/" + url.PathEscape(r.cfg.Namespace) + "/" +
		url.PathEscape(r.cfg.EndpointName) + "/" + url.PathEscape(id)
	if err := poll(ctx, 100*time.Millisecond, func() (bool, error) {
		status, _, probeErr := r.request(ctx, "plugin", http.MethodGet, statusPath,
			nil, nil, http.StatusOK, http.StatusNotFound)
		return probeErr == nil && status == http.StatusOK, nil
	}); err != nil {
		return fmt.Errorf("wait for active query registration: %w", err)
	}
	status, _, err := r.request(ctx, "plugin", http.MethodDelete,
		statusPath,
		nil, nil, http.StatusAccepted)
	if err != nil {
		return err
	}
	res := <-done
	if res.err != nil || res.status != http.StatusConflict {
		return fmt.Errorf("canceled query did not terminate with conflict: status=%d err=%v", res.status, res.err)
	}
	r.check("query-cancellation", "active query was canceled and released",
		map[string]any{"cancelStatus": status, "queryStatus": res.status})
	return nil
}

func (r *runner) journeyJobRestart(ctx context.Context) error {
	writer, err := r.ensureReadWriteEndpoint(ctx)
	if err != nil {
		return err
	}
	if err := r.createJobAndWait(ctx, writer, "restart-idempotency-setup", map[string]any{
		"endpointRef":    map[string]any{"name": writer},
		"sql":            "CREATE TABLE IF NOT EXISTS lake.conformance_idempotent(marker UBIGINT)",
		"idempotencyKey": "conformance-restart-idempotency-setup",
	}); err != nil {
		return err
	}
	spec := map[string]any{
		"endpointRef":    map[string]any{"name": writer},
		"sql":            "INSERT INTO lake.conformance_idempotent SELECT sum(i) FROM range(1000000000) t(i)",
		"idempotencyKey": "conformance-restart-idempotency",
		"retries":        5,
	}
	name := "restart-idempotency"
	if err := r.createJob(ctx, writer, name, spec); err != nil {
		return err
	}
	var interruptedPod string
	if err := poll(ctx, time.Second, func() (bool, error) {
		pods, err := r.kube.CoreV1().Pods(r.cfg.Namespace).List(ctx, metav1.ListOptions{
			LabelSelector: "duckdb.openeverest.io/job=" + name,
		})
		if err != nil || len(pods.Items) == 0 {
			return false, err
		}
		for i := range pods.Items {
			if pods.Items[i].Status.Phase == corev1.PodRunning {
				interruptedPod = pods.Items[i].Name
				return true, nil
			}
		}
		return false, nil
	}); err != nil {
		return fmt.Errorf("wait for active job runner: %w", err)
	}
	if err := r.kube.CoreV1().Pods(r.cfg.Namespace).Delete(ctx, interruptedPod, metav1.DeleteOptions{}); err != nil {
		return fmt.Errorf("interrupt job runner: %w", err)
	}
	if err := r.waitJob(ctx, name); err != nil {
		return err
	}
	// Re-create the controller-owned run with the same durable key. The runtime
	// must checkpoint, not append a second row.
	if err := r.deleteResource(ctx, jobGVR, name); err != nil {
		return err
	}
	if err := r.createJob(ctx, writer, name, spec); err != nil {
		return err
	}
	if err := r.waitJob(ctx, name); err != nil {
		return err
	}
	rows, err := r.pluginQueryEndpoint(ctx, writer, "idempotency-verify",
		"SELECT count(*) AS n FROM lake.conformance_idempotent", nil)
	if err != nil {
		return err
	}
	encoded, _ := json.Marshal(rows)
	if !bytes.Contains(encoded, []byte(`"n":1`)) && !bytes.Contains(encoded, []byte(`"n": 1`)) {
		return fmt.Errorf("idempotent job row count was not one: %s", encoded)
	}
	r.check("job-restart-idempotency", "restarted job preserved exactly-once effects",
		map[string]any{"interruptedPod": interruptedPod, "result": rows})
	return nil
}

func (r *runner) journeyWriterCrash(ctx context.Context) error {
	writer, err := r.ensureReadWriteEndpoint(ctx)
	if err != nil {
		return err
	}
	const table = "lake.writer_crash_probe"
	setup := map[string]any{
		"endpointRef":    map[string]any{"name": writer},
		"sql":            "CREATE TABLE IF NOT EXISTS " + table + " (marker UBIGINT)",
		"idempotencyKey": "conformance-writer-crash-setup",
	}
	if err := r.createJobAndWait(ctx, writer, "writer-crash-setup", setup); err != nil {
		return err
	}
	beforeRows, err := r.pluginQueryEndpoint(ctx, writer, "writer-crash-before",
		"SELECT count(*) AS n FROM "+table, nil)
	if err != nil {
		return err
	}
	before, err := rowCountValue(beforeRows)
	if err != nil {
		return err
	}

	id := "writer-crash-" + time.Now().Format("150405-000")
	payload, _ := json.Marshal(map[string]any{
		"namespace": r.cfg.Namespace, "endpoint": writer, "id": id,
		"sql": "INSERT INTO " + table +
			" SELECT CAST(sum(sin(i)) AS UBIGINT) FROM range(1000000000000) t(i)",
	})
	type response struct {
		status int
		err    error
	}
	done := make(chan response, 1)
	go func() {
		status, _, requestErr := r.request(ctx, "plugin", http.MethodPost, "/api/query",
			payload, nil, http.StatusOK, http.StatusConflict, http.StatusUnprocessableEntity,
			http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusGatewayTimeout)
		done <- response{status: status, err: requestErr}
	}()

	statusPath := "/api/queries/" + url.PathEscape(r.cfg.Namespace) + "/" +
		url.PathEscape(writer) + "/" + url.PathEscape(id)
	if err := poll(ctx, 50*time.Millisecond, func() (bool, error) {
		status, _, probeErr := r.request(ctx, "plugin", http.MethodGet, statusPath,
			nil, nil, http.StatusOK, http.StatusNotFound)
		return probeErr == nil && status == http.StatusOK, nil
	}); err != nil {
		return fmt.Errorf("wait for writer query registration: %w", err)
	}
	endpoint, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Get(
		ctx, writer, metav1.GetOptions{},
	)
	if err != nil {
		return err
	}
	pods, err := r.kube.CoreV1().Pods(r.cfg.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "duckdb.openeverest.io/endpoint=" + endpointWorkloadName(endpoint, writer),
	})
	if err != nil {
		return fmt.Errorf("list writer pods: %w", err)
	}
	if len(pods.Items) != 1 {
		return fmt.Errorf("writer crash requires one pod, got %d", len(pods.Items))
	}
	oldUID := string(pods.Items[0].UID)
	zero := int64(0)
	if err := r.kube.CoreV1().Pods(r.cfg.Namespace).Delete(
		ctx, pods.Items[0].Name, metav1.DeleteOptions{GracePeriodSeconds: &zero},
	); err != nil {
		return fmt.Errorf("crash writer pod: %w", err)
	}
	if _, err := r.waitEndpoint(ctx, writer, func(obj *unstructured.Unstructured) bool {
		uids := mustPodUIDs(r, ctx, writer)
		_, reused := uids[oldUID]
		return len(uids) == 1 && !reused
	}); err != nil {
		return err
	}
	result := <-done

	afterRows, err := r.pluginQueryEndpointEventually(ctx, writer, "writer-crash-after",
		"SELECT count(*) AS n FROM "+table, nil)
	if err != nil {
		return err
	}
	after, err := rowCountValue(afterRows)
	if err != nil {
		return err
	}
	if after < before || after > before+1 {
		return fmt.Errorf("writer crash produced non-atomic row count: before=%d after=%d",
			before, after)
	}
	if _, err := r.pluginQueryEndpoint(ctx, writer, "writer-crash-new-write",
		"INSERT INTO "+table+" VALUES (2)", nil); err != nil {
		return err
	}
	finalRows, err := r.pluginQueryEndpoint(ctx, writer, "writer-crash-final",
		"SELECT count(*) AS n FROM "+table, nil)
	if err != nil {
		return err
	}
	final, err := rowCountValue(finalRows)
	if err != nil {
		return err
	}
	if final != after+1 {
		return fmt.Errorf("recovered writer did not commit exactly one new row: after=%d final=%d",
			after, final)
	}
	r.check("writer-crash-recovery", "writer crash preserved atomicity and fresh writes resumed",
		map[string]any{"oldPod": oldUID, "requestStatus": result.status,
			"requestTerminated": result.err != nil,
			"rowsBefore":        before, "rowsAfterCrash": after, "rowsAfterRecovery": final})
	return nil
}

func (r *runner) pluginQueryEndpointEventually(
	ctx context.Context, endpoint, id, sql string, parameters []any,
) ([]map[string]any, error) {
	var rows []map[string]any
	attempt := 0
	err := poll(ctx, 250*time.Millisecond, func() (bool, error) {
		attempt++
		var err error
		rows, err = r.pluginQueryEndpoint(
			ctx, endpoint, id+"-"+strconv.Itoa(attempt), sql, parameters,
		)
		return err == nil, nil
	})
	if err != nil {
		return nil, fmt.Errorf("query did not recover: %w", err)
	}
	return rows, nil
}

func rowCountValue(rows []map[string]any) (int64, error) {
	if len(rows) != 1 {
		return 0, fmt.Errorf("count query returned %d rows", len(rows))
	}
	value, ok := rows[0]["n"]
	if !ok {
		return 0, errors.New("count query did not return n")
	}
	return strconv.ParseInt(fmt.Sprint(value), 10, 64)
}

func (r *runner) journeyCredentialRotation(ctx context.Context) error {
	secretName := r.cfg.RotationSecret
	if secretName == "" || r.cfg.RotationKey == "" || r.cfg.RotationValue == "" {
		return errors.New("rotationSecret, rotationKey, and rotationValueEnv are required")
	}
	value := os.Getenv(r.cfg.RotationValue)
	if value == "" {
		return fmt.Errorf("%s is required", r.cfg.RotationValue)
	}
	before, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Get(ctx, r.cfg.EndpointName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	oldRevision, _, _ := unstructured.NestedString(before.Object, "status", "resolvedTarget", "secretResourceVersion")
	oldPods, err := r.endpointPodUIDs(ctx, r.cfg.EndpointName)
	if err != nil {
		return err
	}
	patch, _ := json.Marshal(map[string]any{"data": map[string]string{
		r.cfg.RotationKey: base64.StdEncoding.EncodeToString([]byte(value)),
		"revision":        base64.StdEncoding.EncodeToString([]byte(time.Now().UTC().Format(time.RFC3339Nano))),
	}})
	secret, err := r.kube.CoreV1().Secrets(r.cfg.Namespace).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if _, err := r.kube.CoreV1().Secrets(r.cfg.Namespace).Patch(
		ctx, secretName, types.MergePatchType, patch, metav1.PatchOptions{},
	); err != nil {
		return fmt.Errorf("rotate credential: %w", err)
	}
	after, err := r.waitUnstructured(ctx, endpointGVR, r.cfg.EndpointName, func(obj *unstructured.Unstructured) bool {
		revision, _, _ := unstructured.NestedString(obj.Object, "status", "resolvedTarget", "secretResourceVersion")
		return endpointReady(obj) && revision != "" && revision != oldRevision &&
			freshPodSet(oldPods, mustPodUIDs(r, ctx, r.cfg.EndpointName))
	})
	if err != nil {
		return err
	}
	if _, err := r.pluginQuery(ctx, "rotation-probe", "SELECT 1 AS ok", nil); err != nil {
		return err
	}
	newRevision, _, _ := unstructured.NestedString(after.Object, "status", "resolvedTarget", "secretResourceVersion")
	r.check("credential-rotation", "rotated Secret caused a ready rollout and successful query",
		map[string]any{"secretChanged": secret.Name != "", "rolloutChanged": newRevision != oldRevision})
	return nil
}

func (r *runner) journeyUpgradeRestart(ctx context.Context) error {
	if r.cfg.UpgradeImage == "" || r.cfg.ControllerNamespace == "" || r.cfg.ControllerSelector == "" {
		return errors.New("upgradeImage, controllerNamespace, and controllerSelector are required")
	}
	oldEndpointPods, err := r.endpointPodUIDs(ctx, r.cfg.EndpointName)
	if err != nil {
		return err
	}
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"runtime": map[string]any{"image": r.cfg.UpgradeImage}}})
	if _, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Patch(
		ctx, r.cfg.EndpointName, types.MergePatchType, patch, metav1.PatchOptions{},
	); err != nil {
		return err
	}
	if _, err := r.waitEndpoint(ctx, r.cfg.EndpointName, func(*unstructured.Unstructured) bool {
		return freshPodSet(oldEndpointPods, mustPodUIDs(r, ctx, r.cfg.EndpointName))
	}); err != nil {
		return err
	}
	if _, err := r.pluginQuery(ctx, "upgrade-probe", "SELECT 2 AS ok", nil); err != nil {
		return err
	}

	pods, err := r.kube.CoreV1().Pods(r.cfg.ControllerNamespace).List(ctx, metav1.ListOptions{LabelSelector: r.cfg.ControllerSelector})
	if err != nil {
		return err
	}
	if len(pods.Items) == 0 {
		return errors.New("controller selector matched no pods")
	}
	oldControllerUIDs := make(map[string]struct{}, len(pods.Items))
	for i := range pods.Items {
		oldControllerUIDs[string(pods.Items[i].UID)] = struct{}{}
		if err := r.kube.CoreV1().Pods(r.cfg.ControllerNamespace).Delete(ctx, pods.Items[i].Name, metav1.DeleteOptions{}); err != nil {
			return err
		}
	}
	deadline := time.Now().Add(5 * time.Minute)
	for {
		current, err := r.kube.CoreV1().Pods(r.cfg.ControllerNamespace).List(ctx, metav1.ListOptions{LabelSelector: r.cfg.ControllerSelector})
		if err == nil && len(current.Items) > 0 {
			ready := true
			newUIDs := make(map[string]struct{}, len(current.Items))
			for i := range current.Items {
				ready = ready && podReady(&current.Items[i])
				newUIDs[string(current.Items[i].UID)] = struct{}{}
			}
			if ready && freshPodSet(oldControllerUIDs, newUIDs) {
				break
			}
		}
		if time.Now().After(deadline) {
			return errors.New("controller did not become ready after restart")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	if _, err := r.pluginQuery(ctx, "controller-restart-probe", "SELECT 3 AS ok", nil); err != nil {
		return err
	}
	r.check("endpoint-upgrade-controller-restart", "endpoint upgraded and controller restart preserved service",
		map[string]any{"controllerPods": len(pods.Items), "runtimeUpgraded": true})
	return nil
}

func (r *runner) journeyPluginRuntimeUpgradeRollback(ctx context.Context) error {
	candidateImage := strings.TrimSpace(r.cfg.UpgradeImage)
	rollbackImage, err := r.cfg.previousRuntimeImage()
	if err != nil {
		return err
	}
	if candidateImage == "" || rollbackImage == "" {
		return errors.New("upgradeImage and rollbackImage (or previousRuntimeImage) are required")
	}
	if candidateImage == rollbackImage {
		return errors.New("upgradeImage and rollbackImage must be distinct runtime images")
	}

	previousRows, err := r.rolloutRuntimeImageAndReadLake(ctx, rollbackImage, "runtime-upgrade-before")
	if err != nil {
		return fmt.Errorf("establish previous runtime: %w", err)
	}
	candidateRows, err := r.rolloutRuntimeImageAndReadLake(ctx, candidateImage, "runtime-upgrade-candidate")
	if err != nil {
		return fmt.Errorf("upgrade to candidate runtime: %w", err)
	}
	if !sameRows(candidateRows, previousRows) {
		return fmt.Errorf("lake read changed after candidate upgrade: before=%v candidate=%v", previousRows, candidateRows)
	}
	r.check("plugin-runtime-upgrade-rollback", "candidate runtime preserved reads from the existing lake",
		map[string]any{"rows": candidateRows, "runtimeImageHash": shortHash(candidateImage)})

	rolledBackRows, err := r.rolloutRuntimeImageAndReadLake(ctx, rollbackImage, "runtime-upgrade-rollback")
	if err != nil {
		return fmt.Errorf("roll back to previous runtime: %w", err)
	}
	if !sameRows(rolledBackRows, previousRows) {
		return fmt.Errorf("lake read changed after rollback: before=%v rollback=%v", previousRows, rolledBackRows)
	}
	r.check("plugin-runtime-upgrade-rollback", "rollback runtime preserved the same lake reads",
		map[string]any{"rows": rolledBackRows, "runtimeImageHash": shortHash(rollbackImage)})
	return nil
}

func (r *runner) rolloutRuntimeImageAndReadLake(
	ctx context.Context,
	image string,
	probe string,
) ([]map[string]any, error) {
	oldPods, err := r.endpointPodUIDs(ctx, r.cfg.EndpointName)
	if err != nil {
		return nil, err
	}
	patch, err := json.Marshal(map[string]any{
		"spec": map[string]any{"runtime": map[string]any{"image": image}},
	})
	if err != nil {
		return nil, err
	}
	if _, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Patch(
		ctx, r.cfg.EndpointName, types.MergePatchType, patch, metav1.PatchOptions{},
	); err != nil {
		return nil, fmt.Errorf("set runtime image: %w", err)
	}
	if _, err := r.waitEndpoint(ctx, r.cfg.EndpointName, func(*unstructured.Unstructured) bool {
		uids, uidErr := r.endpointPodUIDs(ctx, r.cfg.EndpointName)
		images, imageErr := r.endpointRuntimeImages(ctx, r.cfg.EndpointName)
		return uidErr == nil && imageErr == nil && freshPodSet(oldPods, uids) &&
			len(images) == len(uids) &&
			runtimeImagesEqual(images, image)
	}); err != nil {
		return nil, err
	}
	return r.pluginQuery(ctx, probe,
		"SELECT count(*) AS n, sum(id) AS id_sum FROM lake.from_parquet", nil)
}

func (r *runner) endpointRuntimeImages(ctx context.Context, endpoint string) ([]string, error) {
	obj, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Get(
		ctx, endpoint, metav1.GetOptions{},
	)
	if err != nil {
		return nil, err
	}
	pods, err := r.kube.CoreV1().Pods(r.cfg.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "duckdb.openeverest.io/endpoint=" + endpointWorkloadName(obj, endpoint),
	})
	if err != nil {
		return nil, err
	}
	images := make([]string, 0, len(pods.Items))
	for i := range pods.Items {
		for j := range pods.Items[i].Spec.Containers {
			if pods.Items[i].Spec.Containers[j].Name == "runtime" {
				images = append(images, pods.Items[i].Spec.Containers[j].Image)
				break
			}
		}
	}
	return images, nil
}

func runtimeImagesEqual(images []string, want string) bool {
	if len(images) == 0 {
		return false
	}
	for _, image := range images {
		if image != want {
			return false
		}
	}
	return true
}

func (r *runner) journeyScaleToZeroActivation(ctx context.Context) error {
	patch, err := json.Marshal(map[string]any{
		"spec": map[string]any{
			"autoscaling": map[string]any{
				"maxReplicas": r.cfg.EndpointReplicas,
				"scaleToZero": map[string]any{
					"startupTimeout":    "2m",
					"idleTimeout":       r.cfg.ActivationIdleTimeout,
					"pollingInterval":   "1s",
					"targetConcurrency": 1,
				},
			},
		},
	})
	if err != nil {
		return err
	}
	if _, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Patch(
		ctx,
		r.cfg.EndpointName,
		types.MergePatchType,
		patch,
		metav1.PatchOptions{},
	); err != nil {
		return fmt.Errorf("enable scale-to-zero: %w", err)
	}

	sleeping, err := r.waitEndpoint(ctx, r.cfg.EndpointName, func(obj *unstructured.Unstructured) bool {
		state, _, _ := unstructured.NestedString(obj.Object, "status", "activation", "state")
		return state == "Sleeping"
	})
	if err != nil {
		return err
	}
	address, _, _ := unstructured.NestedString(sleeping.Object, "status", "endpoint")
	workerName, _ := endpointService(address)
	if workerName == "" {
		return fmt.Errorf("endpoint address %q did not contain a Service name", address)
	}
	if err := waitDeploymentReplicas(ctx, r.kube, r.cfg.Namespace, workerName, func(replicas int32) bool {
		return replicas == 0
	}); err != nil {
		return err
	}
	r.check("scale-to-zero-activation", "idle endpoint reached zero DuckDB workers",
		map[string]any{"state": "Sleeping", "workerReplicas": 0})

	postgresAddress, _, _ := unstructured.NestedString(
		sleeping.Object, "status", "postgresEndpoint",
	)
	username, _, _ := unstructured.NestedString(
		sleeping.Object, "status", "postgresUsername",
	)
	secret, _, _ := unstructured.NestedString(
		sleeping.Object, "status", "querySecretRef", "name",
	)
	host, port, err := net.SplitHostPort(postgresAddress)
	if err != nil || username == "" || secret == "" {
		return fmt.Errorf("PostgreSQL endpoint status is incomplete: address=%q username=%q secret=%q",
			postgresAddress, username, secret)
	}
	logs, err := r.runPostgresJob(
		ctx,
		"scale-to-zero-client",
		host,
		port,
		username,
		secret,
	)
	if err != nil {
		return err
	}
	if strings.TrimSpace(logs) != "42" {
		return fmt.Errorf("activation client returned %q", strings.TrimSpace(logs))
	}
	if err := waitDeploymentReplicas(ctx, r.kube, r.cfg.Namespace, workerName, func(replicas int32) bool {
		return replicas > 0
	}); err != nil {
		return err
	}
	_, err = r.waitEndpoint(ctx, r.cfg.EndpointName, func(obj *unstructured.Unstructured) bool {
		state, _, _ := unstructured.NestedString(obj.Object, "status", "activation", "state")
		workerReplicas, _, _ := unstructured.NestedInt64(
			obj.Object, "status", "activation", "workerReplicas",
		)
		return state == "Ready" && workerReplicas > 0
	})
	if err != nil {
		return err
	}
	r.check("scale-to-zero-activation",
		"first PostgreSQL query woke a worker and completed through the stable endpoint",
		map[string]any{"state": "Ready", "result": 42})

	sleepingAgain, err := r.waitEndpoint(ctx, r.cfg.EndpointName, func(obj *unstructured.Unstructured) bool {
		state, _, _ := unstructured.NestedString(obj.Object, "status", "activation", "state")
		workerReplicas, _, _ := unstructured.NestedInt64(
			obj.Object, "status", "activation", "workerReplicas",
		)
		return state == "Sleeping" && workerReplicas == 0
	})
	if err != nil {
		return err
	}
	if err := waitDeploymentReplicas(ctx, r.kube, r.cfg.Namespace, workerName, func(replicas int32) bool {
		return replicas == 0
	}); err != nil {
		return err
	}
	finalAddress, _, _ := unstructured.NestedString(
		sleepingAgain.Object, "status", "postgresEndpoint",
	)
	r.check("scale-to-zero-activation",
		"idle warehouse returned to zero workers without changing its endpoint",
		map[string]any{
			"state":   "Sleeping",
			"address": finalAddress,
		})
	return nil
}

func (r *runner) journeyRecovery(ctx context.Context) error {
	if r.cfg.Backup == nil || r.cfg.Restore == nil || r.cfg.RestoredInstance == "" || r.cfg.RestoredEndpoint == "" {
		return errors.New("backup, restore, restoredInstance, and restoredEndpoint are required")
	}
	writer, err := r.ensureReadWriteEndpoint(ctx)
	if err != nil {
		return err
	}
	if err := r.createJobAndWait(ctx, writer, "restore-sentinel-setup", map[string]any{
		"endpointRef":    map[string]any{"name": writer},
		"sql":            "CREATE TABLE IF NOT EXISTS lake.restore_sentinel(marker VARCHAR)",
		"idempotencyKey": "conformance-restore-sentinel-setup",
	}); err != nil {
		return err
	}
	backup, err := r.runOperation(ctx, "backup-pitr-restore", "backup", r.cfg.Backup)
	if err != nil {
		return err
	}
	// State after the backup point must never appear in a valid restore.
	if err := r.createJobAndWait(ctx, writer, "post-backup-sentinel", map[string]any{
		"endpointRef":    map[string]any{"name": writer},
		"sql":            "INSERT INTO lake.restore_sentinel VALUES ('post-backup')",
		"idempotencyKey": "conformance-post-backup-sentinel",
	}); err != nil {
		return err
	}
	primarySentinel, err := r.pluginQueryEndpoint(ctx, writer, "primary-sentinel",
		"SELECT count(*) AS n FROM lake.restore_sentinel", nil)
	if err != nil || !sameRows(primarySentinel, []map[string]any{{"n": float64(1)}}) {
		return fmt.Errorf("primary did not contain post-backup sentinel: %v", primarySentinel)
	}
	restore, err := r.runOperation(ctx, "backup-pitr-restore", "pitr restore", r.cfg.Restore)
	if err != nil {
		return err
	}
	restoredEndpoint := r.cfg.RestoredEndpoint
	if err := r.ensureInstanceGrant(ctx, r.cfg.RestoredInstance, r.cfg.Subject); err != nil {
		return err
	}
	endpointPayload, _ := json.Marshal(map[string]any{
		"k8sCluster": r.cfg.Cluster, "namespace": r.cfg.Namespace, "instance": r.cfg.RestoredInstance,
		"name": restoredEndpoint, "accessMode": "ReadOnly",
	})
	if _, _, err := r.request(ctx, "plugin", http.MethodPost, "/api/endpoints", endpointPayload, nil,
		http.StatusCreated, http.StatusOK, http.StatusConflict); err != nil {
		return err
	}
	if _, err := r.waitEndpoint(ctx, restoredEndpoint, endpointReady); err != nil {
		return err
	}
	if op := r.cfg.Restore; op.VerifyQuery != "" {
		rows, err := r.pluginQueryEndpoint(ctx, restoredEndpoint, "pitr-verify", op.VerifyQuery, nil)
		if err != nil {
			return err
		}
		if len(op.ExpectedRows) > 0 && !sameRows(rows, op.ExpectedRows) {
			return fmt.Errorf("restored data does not match expected rows: got %v", rows)
		}
		restore["rowCount"] = len(rows)
	}
	sentinel, sentinelErr := r.pluginQueryEndpoint(ctx, restoredEndpoint, "pitr-sentinel", "SELECT count(*) AS n FROM lake.restore_sentinel", nil)
	if sentinelErr != nil || !sameRows(sentinel, []map[string]any{{"n": float64(0)}}) {
		return fmt.Errorf("restored target sentinel check failed")
	}
	backup["restoreCompleted"] = true
	r.check("backup-pitr-restore", "provider backup and point-in-time restore returned readable data", backup)
	return nil
}

func (r *runner) journeyInventory(ctx context.Context) error {
	metricBefore, err := r.providerMetricValue(ctx)
	if err != nil {
		return err
	}
	if r.cfg.InventoryPatch != "" {
		patch, err := r.readFile(r.cfg.InventoryPatch)
		if err != nil {
			return err
		}
		path := fmt.Sprintf("/clusters/%s/namespaces/%s/instances/%s",
			url.PathEscape(r.cfg.Cluster), url.PathEscape(r.cfg.Namespace), url.PathEscape(r.cfg.Instance))
		if _, _, err := r.request(ctx, "everest", http.MethodPatch, path, patch, map[string]string{"Content-Type": "application/merge-patch+json"}, http.StatusOK); err != nil {
			return err
		}
	}
	path := fmt.Sprintf("/clusters/%s/namespaces/%s/instances", url.PathEscape(r.cfg.Cluster), url.PathEscape(r.cfg.Namespace))
	var body []byte
	err = poll(ctx, 2*time.Second, func() (bool, error) {
		status, got, err := r.request(ctx, "everest", http.MethodGet, path, nil, nil, http.StatusOK)
		fresh := r.cfg.InventoryWantField == "" || jsonContainsValue(got, r.cfg.InventoryWantField, r.cfg.InventoryWantValue)
		if err == nil && status == http.StatusOK && jsonContainsValue(got, "name", r.cfg.Instance) && fresh {
			body = got
			return true, nil
		}
		return false, err
	})
	if err != nil {
		return fmt.Errorf("inventory did not become fresh: %w", err)
	}
	observed := map[string]any{"instancePresent": true}
	var metricAfter float64
	err = poll(ctx, 2*time.Second, func() (bool, error) {
		value, probeErr := r.providerMetricValue(ctx)
		metricAfter = value
		return probeErr == nil && value > 0, probeErr
	})
	if err != nil {
		return err
	}
	if metricAfter <= 0 || metricAfter < metricBefore {
		return fmt.Errorf("named provider inventory metric regressed: before=%f after=%f",
			metricBefore, metricAfter)
	}
	observed["metricPresent"] = true
	observed["metricValue"] = metricAfter
	observed["metric"] = r.cfg.ProviderMetrics.Metric
	_ = body
	r.check("inventory-freshness", "OpenEverest inventory reflected the current instance state", observed)
	return nil
}

func (r *runner) journeyMaintenance(ctx context.Context) error {
	if r.cfg.MaintenanceDryRun == nil || r.cfg.MaintenanceDestructive == nil {
		return errors.New("maintenanceDryRun and maintenanceDestructive operations are required")
	}
	manifest, err := r.readFile(r.cfg.MaintenanceManifest)
	if err != nil {
		return err
	}
	probeManifest := &unstructured.Unstructured{}
	if err := json.Unmarshal(manifest, &probeManifest.Object); err != nil {
		return fmt.Errorf("decode maintenance probe: %w", err)
	}
	maintenanceName := probeManifest.GetName()
	if maintenanceName == "" {
		return errors.New("maintenance manifest metadata.name is required")
	}
	probePath := fmt.Sprintf("/clusters/%s/namespaces/%s/instances",
		url.PathEscape(r.cfg.Cluster), url.PathEscape(r.cfg.Namespace))
	if _, _, err := r.request(ctx, "everest", http.MethodPost, probePath, manifest, nil,
		http.StatusCreated, http.StatusOK, http.StatusConflict); err != nil {
		return err
	}
	probe, err := r.waitUnstructured(ctx, instanceGVR, maintenanceName, func(obj *unstructured.Unstructured) bool {
		return obj.GetUID() != ""
	})
	if err != nil {
		return err
	}
	before, err := r.dynamic.Resource(instanceGVR).Namespace(r.cfg.Namespace).Get(ctx, maintenanceName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	dryRun, err := r.runOperation(ctx, "maintenance-safety", "dry run", r.cfg.MaintenanceDryRun)
	if err != nil {
		return err
	}
	afterDryRun, err := r.dynamic.Resource(instanceGVR).Namespace(r.cfg.Namespace).Get(ctx, maintenanceName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if !sameInstanceWriteState(before, afterDryRun) {
		return errors.New("maintenance dry-run mutated the Instance")
	}
	destructive, err := r.runOperation(ctx, "maintenance-safety", "destructive safety", r.cfg.MaintenanceDestructive)
	if err != nil {
		return err
	}
	remaining, err := r.waitUnstructured(ctx, instanceGVR, maintenanceName, func(obj *unstructured.Unstructured) bool {
		secret, _, _ := unstructured.NestedString(obj.Object, "status", "connectionSecretRef", "name")
		return secret != ""
	})
	if err != nil {
		return fmt.Errorf("isolated probe did not publish its connection contract: %w", err)
	}
	if remaining.GetUID() != probe.GetUID() {
		return errors.New("destructive operation replaced the protected instance")
	}
	secretName, _, _ := unstructured.NestedString(remaining.Object, "status", "connectionSecretRef", "name")
	contract, err := r.kube.CoreV1().Secrets(r.cfg.Namespace).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get maintenance connection contract: %w", err)
	}
	requested := string(contract.Data["maintenanceRequestedMode"])
	effective := string(contract.Data["maintenanceEffectiveMode"])
	state := string(contract.Data["maintenanceState"])
	if requested != "destructive" || effective != "report" || state != "blocked" {
		return fmt.Errorf("unsafe maintenance was not held at report-only: requested=%q effective=%q state=%q",
			requested, effective, state)
	}
	r.check("maintenance-safety", "dry-run was side-effect-free and unsafe destructive work stayed report-only",
		map[string]any{"dryRun": dryRun, "destructive": destructive,
			"requested": requested, "effective": effective, "state": state})
	return nil
}

func sameInstanceWriteState(before, after *unstructured.Unstructured) bool {
	beforeSpec, _, _ := unstructured.NestedMap(before.Object, "spec")
	afterSpec, _, _ := unstructured.NestedMap(after.Object, "spec")
	return before.GetGeneration() == after.GetGeneration() &&
		reflect.DeepEqual(beforeSpec, afterSpec)
}

func (r *runner) runOperation(ctx context.Context, journey, label string, op *apiOperation) (map[string]any, error) {
	if op == nil {
		return nil, fmt.Errorf("%s operation is nil", label)
	}
	var body []byte
	var err error
	if op.BodyFile != "" {
		body, err = r.readFile(op.BodyFile)
		if err != nil {
			return nil, err
		}
	}
	status, response, err := r.requestOperation(ctx, op, body)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	observed := map[string]any{"httpStatus": status}
	if op.PollPath != "" {
		var terminal []byte
		err = poll(ctx, 3*time.Second, func() (bool, error) {
			_, got, requestErr := r.request(ctx, op.Target, http.MethodGet, op.PollPath, nil, op.Headers, http.StatusOK)
			if requestErr != nil {
				return false, nil
			}
			if !jsonHasFields(got, op.PollUntil) {
				return false, nil
			}
			terminal = got
			return true, nil
		})
		if err != nil {
			return nil, fmt.Errorf("%s did not reach terminal state: %w", label, err)
		}
		response = terminal
		observed["terminal"] = true
	}
	if len(op.WantBody) > 0 && !jsonHasFields(response, op.WantBody) {
		return nil, fmt.Errorf("%s response did not contain %v", label, op.WantBody)
	}
	forbidden := append([]string{"password", "credentials", "connectionSecret", "connectionString"}, op.ForbiddenFields...)
	for _, field := range forbidden {
		if jsonContainsField(response, field) {
			return nil, fmt.Errorf("%s response exposed forbidden field %q", label, field)
		}
	}
	r.check(journey, label+" operation matched its behavioral contract", observed)
	return observed, nil
}

func (r *runner) requestOperation(
	ctx context.Context,
	op *apiOperation,
	body []byte,
) (int, []byte, error) {
	const attempts = 10
	for attempt := 1; attempt <= attempts; attempt++ {
		status, response, err := r.request(
			ctx, op.Target, op.Method, op.Path, body, op.Headers, op.WantStatus...,
		)
		if err == nil || op.Method != http.MethodPatch || status != http.StatusConflict ||
			attempt == attempts {
			return status, response, err
		}
		select {
		case <-ctx.Done():
			return status, response, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	panic("unreachable")
}

func (r *runner) request(ctx context.Context, target, method, path string, body []byte, headers map[string]string, want ...int) (int, []byte, error) {
	var base string
	switch target {
	case "everest":
		base = r.cfg.EverestURL
	case "plugin":
		base = r.cfg.PluginURL
	default:
		return 0, nil, fmt.Errorf("unknown target %q", target)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("X-Everest-User", r.token)
	if len(body) > 0 && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		if strings.EqualFold(key, "Authorization") {
			continue
		}
		req.Header.Set(key, value)
	}
	response, err := r.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	if err != nil {
		return response.StatusCode, nil, err
	}
	if len(want) > 0 && !slices.Contains(want, response.StatusCode) {
		return response.StatusCode, nil, fmt.Errorf("%s %s returned %d, wanted %v (response omitted)",
			method, path, response.StatusCode, want)
	}
	return response.StatusCode, data, nil
}

func (r *runner) pluginQuery(ctx context.Context, id, sql string, parameters []any) ([]map[string]any, error) {
	return r.pluginQueryEndpoint(ctx, r.cfg.EndpointName, id, sql, parameters)
}

func (r *runner) pluginQueryEndpoint(ctx context.Context, endpoint, id, sql string, parameters []any) ([]map[string]any, error) {
	body, _ := json.Marshal(map[string]any{
		"namespace": r.cfg.Namespace, "endpoint": endpoint, "id": id,
		"sql": sql, "parameters": parameters,
	})
	_, response, err := r.request(ctx, "plugin", http.MethodPost, "/api/query", body, nil, http.StatusOK)
	if err != nil {
		return nil, err
	}
	var result struct {
		Rows []map[string]any `json:"rows"`
	}
	if err := json.Unmarshal(response, &result); err != nil {
		return nil, fmt.Errorf("decode query result: %w", err)
	}
	return result.Rows, nil
}

func (r *runner) createPublicJobAndWait(ctx context.Context, endpoint, name string, connector map[string]any) error {
	if err := r.deleteResource(ctx, jobGVR, name); err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{
		"namespace": r.cfg.Namespace, "endpoint": endpoint, "name": name,
		"connector": connector, "idempotencyKey": "conformance-" + name,
	})
	if err != nil {
		return err
	}
	status, _, err := r.request(ctx, "plugin", http.MethodPost, "/api/jobs", payload, nil,
		http.StatusCreated, http.StatusOK, http.StatusConflict)
	if err != nil {
		return err
	}
	_ = status
	return r.waitPublicJob(ctx, endpoint, name)
}

func (r *runner) waitPublicJob(ctx context.Context, endpoint, name string) error {
	return poll(ctx, 2*time.Second, func() (bool, error) {
		_, body, err := r.request(ctx, "plugin", http.MethodGet,
			"/api/jobs?namespace="+url.QueryEscape(r.cfg.Namespace)+"&endpoint="+url.QueryEscape(endpoint),
			nil, nil, http.StatusOK)
		if err != nil {
			return false, nil
		}
		var response struct {
			Jobs []struct {
				Name    string `json:"name"`
				Phase   string `json:"phase"`
				Message string `json:"message"`
			} `json:"jobs"`
		}
		if err := json.Unmarshal(body, &response); err != nil {
			return false, err
		}
		for _, job := range response.Jobs {
			if job.Name != name {
				continue
			}
			switch job.Phase {
			case "Succeeded":
				return true, nil
			case "Failed":
				return false, fmt.Errorf("public job %s failed: %s", name, job.Message)
			}
		}
		return false, nil
	})
}

func (r *runner) createJobAndWait(ctx context.Context, endpoint, name string, spec map[string]any) error {
	if err := r.createJob(ctx, endpoint, name, spec); err != nil {
		return err
	}
	return r.waitJob(ctx, name)
}

func (r *runner) createJob(ctx context.Context, endpoint, name string, spec map[string]any) error {
	spec["endpointRef"] = map[string]any{"name": endpoint}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "duckdb.openeverest.io/v1alpha1", "kind": "DuckDBJob",
		"metadata": map[string]any{"name": name, "namespace": r.cfg.Namespace},
		"spec":     spec,
	}}
	created, err := r.dynamic.Resource(jobGVR).Namespace(r.cfg.Namespace).Create(ctx, obj, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		if err := r.deleteResource(ctx, jobGVR, name); err != nil {
			return err
		}
		created, err = r.dynamic.Resource(jobGVR).Namespace(r.cfg.Namespace).Create(ctx, obj, metav1.CreateOptions{})
	}
	if err != nil {
		return fmt.Errorf("create job %s: %w", name, err)
	}
	_ = created
	return nil
}

func (r *runner) waitJob(ctx context.Context, name string) error {
	if _, err := r.waitUnstructured(ctx, jobGVR, name, func(item *unstructured.Unstructured) bool {
		phase, _, _ := unstructured.NestedString(item.Object, "status", "phase")
		return phase == "Succeeded" || phase == "Failed"
	}); err != nil {
		return err
	}
	current, err := r.dynamic.Resource(jobGVR).Namespace(r.cfg.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	phase, _, _ := unstructured.NestedString(current.Object, "status", "phase")
	if phase != "Succeeded" {
		message, _, _ := unstructured.NestedString(current.Object, "status", "message")
		return fmt.Errorf("job %s ended %s: %s", name, phase, message)
	}
	return nil
}

func (r *runner) ensureReadWriteEndpoint(ctx context.Context) (string, error) {
	name := r.cfg.EndpointName + "-writer"
	payload, err := json.Marshal(map[string]any{
		"k8sCluster": r.cfg.Cluster, "namespace": r.cfg.Namespace, "instance": r.cfg.Instance,
		"name": name, "accessMode": "ReadWrite",
	})
	if err != nil {
		return "", err
	}
	if _, _, err := r.request(ctx, "plugin", http.MethodPost, "/api/endpoints", payload, nil,
		http.StatusCreated, http.StatusOK, http.StatusConflict); err != nil {
		return "", err
	}
	if _, err := r.waitEndpoint(ctx, name, endpointReady); err != nil {
		return "", err
	}
	return name, nil
}

func (r *runner) connectionSecret(ctx context.Context) (string, error) {
	obj, err := r.dynamic.Resource(instanceGVR).Namespace(r.cfg.Namespace).Get(ctx, r.cfg.Instance, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	name, _, _ := unstructured.NestedString(obj.Object, "status", "connectionSecretRef", "name")
	if name == "" {
		return "", errors.New("instance has no connection Secret reference")
	}
	return name, nil
}

func (r *runner) waitUnstructured(ctx context.Context, gvr schema.GroupVersionResource, name string, ready func(*unstructured.Unstructured) bool) (*unstructured.Unstructured, error) {
	var result *unstructured.Unstructured
	err := poll(ctx, 2*time.Second, func() (bool, error) {
		obj, err := r.dynamic.Resource(gvr).Namespace(r.cfg.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		result = obj
		return ready(obj), nil
	})
	if err != nil {
		return nil, fmt.Errorf("wait for %s/%s: %w", gvr.Resource, name, err)
	}
	return result, nil
}

func (r *runner) runPythonJob(ctx context.Context, name, script, querySecret string) (string, error) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: r.cfg.EndpointName + "-" + name, Namespace: r.cfg.Namespace},
		Spec: batchv1.JobSpec{
			BackoffLimit: ptr(int32(0)),
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers: []corev1.Container{{
					Name: "client", Image: r.cfg.PythonImage, Command: []string{"python", "-c", script},
					VolumeMounts: []corev1.VolumeMount{{Name: "query-token", MountPath: "/var/run/query", ReadOnly: true}},
				}},
				Volumes: []corev1.Volume{{Name: "query-token", VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{SecretName: querySecret},
				}}},
			}},
		},
	}
	if err := r.kube.BatchV1().Jobs(r.cfg.Namespace).Delete(ctx, job.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return "", err
	}
	if err := poll(ctx, 500*time.Millisecond, func() (bool, error) {
		_, err := r.kube.BatchV1().Jobs(r.cfg.Namespace).Get(ctx, job.Name, metav1.GetOptions{})
		return apierrors.IsNotFound(err), nil
	}); err != nil {
		return "", err
	}
	created, err := r.kube.BatchV1().Jobs(r.cfg.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	err = poll(ctx, 2*time.Second, func() (bool, error) {
		current, err := r.kube.BatchV1().Jobs(r.cfg.Namespace).Get(ctx, created.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if current.Status.Failed > 0 {
			return true, errors.New("Python client Job failed")
		}
		return current.Status.Succeeded == 1, nil
	})
	pods, listErr := r.kube.CoreV1().Pods(r.cfg.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + job.Name})
	if err != nil {
		return "", err
	}
	pod := controlledJobPod(pods.Items, created)
	if listErr != nil || pod == nil {
		return "", fmt.Errorf("list Python client pod: %w", listErr)
	}
	logs, logErr := r.kube.CoreV1().Pods(r.cfg.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
	if logErr != nil {
		return "", logErr
	}
	return string(logs), nil
}

func (r *runner) runPostgresJob(
	ctx context.Context,
	name, host, port, username, querySecret string,
) (string, error) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      r.cfg.EndpointName + "-" + name,
			Namespace: r.cfg.Namespace,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: ptr(int32(0)),
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers: []corev1.Container{{
					Name:    "client",
					Image:   r.cfg.PostgresClientImage,
					Command: []string{"sh", "-ec"},
					Args: []string{
						`for attempt in $(seq 1 30); do
                          if output=$(psql --no-psqlrc --set=ON_ERROR_STOP=1 \
                            --tuples-only --no-align \
                            --command 'SELECT 42::BIGINT AS value' 2>/dev/null); then
                            printf '%s\n' "$output"
                            exit 0
                          fi
                          sleep 2
                        done
                        psql --no-psqlrc --set=ON_ERROR_STOP=1 --tuples-only --no-align \
                          --command 'SELECT 42::BIGINT AS value'`,
					},
					Env: []corev1.EnvVar{
						{Name: "PGHOST", Value: host},
						{Name: "PGPORT", Value: port},
						{Name: "PGUSER", Value: username},
						{Name: "PGDATABASE", Value: "ducklake"},
						{Name: "PGSSLMODE", Value: "prefer"},
						{Name: "PGCONNECT_TIMEOUT", Value: "3"},
						{
							Name: "PGPASSWORD",
							ValueFrom: &corev1.EnvVarSource{
								SecretKeyRef: &corev1.SecretKeySelector{
									LocalObjectReference: corev1.LocalObjectReference{Name: querySecret},
									Key:                  "token",
								},
							},
						},
					},
				}},
			}},
		},
	}
	if err := r.kube.BatchV1().Jobs(r.cfg.Namespace).Delete(
		ctx, job.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return "", err
	}
	if err := poll(ctx, 500*time.Millisecond, func() (bool, error) {
		_, err := r.kube.BatchV1().Jobs(r.cfg.Namespace).Get(ctx, job.Name, metav1.GetOptions{})
		return apierrors.IsNotFound(err), nil
	}); err != nil {
		return "", err
	}
	created, err := r.kube.BatchV1().Jobs(r.cfg.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	err = poll(ctx, 2*time.Second, func() (bool, error) {
		current, err := r.kube.BatchV1().Jobs(r.cfg.Namespace).Get(ctx, created.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if current.Status.Failed > 0 {
			return true, errors.New("PostgreSQL client Job failed")
		}
		return current.Status.Succeeded == 1, nil
	})
	pods, listErr := r.kube.CoreV1().Pods(r.cfg.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "job-name=" + job.Name,
	})
	if err != nil {
		return "", err
	}
	pod := controlledJobPod(pods.Items, created)
	if listErr != nil || pod == nil {
		return "", fmt.Errorf("list PostgreSQL client pod: %w", listErr)
	}
	logs, logErr := r.kube.CoreV1().Pods(r.cfg.Namespace).GetLogs(
		pod.Name,
		&corev1.PodLogOptions{},
	).DoRaw(ctx)
	if logErr != nil {
		return "", logErr
	}
	return string(logs), nil
}

func controlledJobPod(pods []corev1.Pod, job *batchv1.Job) *corev1.Pod {
	for i := range pods {
		if metav1.IsControlledBy(&pods[i], job) {
			return &pods[i]
		}
	}
	return nil
}

func endpointService(address string) (name, port string) {
	host, port, found := strings.Cut(address, ":")
	if found && strings.Contains(host, ".") {
		return strings.Split(host, ".")[0], port
	}
	return "", port
}

func (r *runner) providerMetricValue(ctx context.Context) (float64, error) {
	cfg := r.cfg.ProviderMetrics
	if cfg.Namespace == "" || cfg.Service == "" || cfg.Port == "" || cfg.Metric == "" {
		return 0, errors.New("providerMetrics namespace, service, port, and metric are required")
	}
	body, err := r.serviceMetrics(ctx, cfg.Namespace, cfg.Service, cfg.Port)
	if err != nil {
		return 0, err
	}
	value, ok := findMetric(body, cfg.Metric, map[string]string{
		"namespace": r.cfg.Namespace,
		"instance":  r.cfg.Instance,
	})
	if !ok {
		return 0, fmt.Errorf("provider metrics did not contain %s for the instance", cfg.Metric)
	}
	return value, nil
}

func (r *runner) serviceMetrics(ctx context.Context, namespace, service, port string) (string, error) {
	name := service + ":" + port
	data, err := r.kube.CoreV1().RESTClient().Get().
		AbsPath("/api/v1/namespaces", namespace, "services", name, "proxy/metrics").
		DoRaw(ctx)
	if err != nil {
		return "", fmt.Errorf("probe metrics service: %w", err)
	}
	return string(data), nil
}

func findMetric(body, metric string, labels map[string]string) (float64, bool) {
	for _, line := range strings.Split(body, "\n") {
		if line == "" || strings.HasPrefix(line, "#") || !strings.HasPrefix(line, metric+"{") {
			continue
		}
		matched := true
		for key, value := range labels {
			if !strings.Contains(line, key+`="`+value+`"`) {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		value, err := strconv.ParseFloat(fields[len(fields)-1], 64)
		return value, err == nil
	}
	return 0, false
}

func (r *runner) deleteResource(ctx context.Context, gvr schema.GroupVersionResource, name string) error {
	if err := r.dynamic.Resource(gvr).Namespace(r.cfg.Namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return poll(ctx, 500*time.Millisecond, func() (bool, error) {
		_, err := r.dynamic.Resource(gvr).Namespace(r.cfg.Namespace).Get(ctx, name, metav1.GetOptions{})
		return apierrors.IsNotFound(err), nil
	})
}

func (r *runner) check(journey, assertion string, observed map[string]any) {
	r.report.Checks = append(r.report.Checks, checkEvidence{
		Journey: journey, PassedAt: time.Now().UTC(), Assertion: assertion,
		Observed: safeEvidence(observed),
	})
}

func (r *runner) readFile(name string) ([]byte, error) {
	if !filepath.IsAbs(name) {
		name = filepath.Join(r.baseDir, name)
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	return data, nil
}

func poll(ctx context.Context, interval time.Duration, check func() (bool, error)) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		ok, err := check()
		if ok {
			return err
		}
		// Most waits cross transient API and resource states. The last error is
		// surfaced only if the enclosing context expires.
		_ = err
		select {
		case <-ctx.Done():
			if err != nil {
				return fmt.Errorf("%w (last error: %v)", ctx.Err(), err)
			}
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func podReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func writeEvidence(path string, value report) error {
	for i := range value.Checks {
		value.Checks[i].Observed = safeEvidence(value.Checks[i].Observed)
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o600)
}

func safeEvidence(value map[string]any) map[string]any {
	result := make(map[string]any, len(value))
	for key, raw := range value {
		lower := strings.ToLower(key)
		if strings.Contains(lower, "secret") || strings.Contains(lower, "credential") ||
			strings.Contains(lower, "token") || strings.Contains(lower, "uid") ||
			strings.Contains(lower, "pod") ||
			strings.Contains(lower, "revision") || strings.Contains(lower, "response") ||
			strings.Contains(lower, "stdout") || strings.Contains(lower, "url") ||
			strings.Contains(lower, "address") || strings.Contains(lower, "instance") {
			result[key] = shortHash(fmt.Sprint(raw))
			continue
		}
		switch typed := raw.(type) {
		case bool, float64, float32, int, int32, int64, uint, uint32, uint64:
			result[key] = typed
		case string:
			if len(typed) > 64 {
				result[key] = shortHash(typed)
			} else {
				result[key] = typed
			}
		default:
			result[key] = shortHash(fmt.Sprint(raw))
		}
	}
	return result
}

func safeFailure(err error) string {
	message := err.Error()
	stage, _, _ := strings.Cut(message, ":")
	if len(stage) > 64 {
		stage = "conformance"
	}
	return stage + ": assertion failed (" + shortHash(message) + ")"
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(sum[:8])
}

func accessGrantName(instance, subject string) string {
	sum := sha256.Sum256([]byte(instance + "\x00" + subject))
	return "duckdb-access-" + hex.EncodeToString(sum[:])[:16]
}

func sha256Bytes(value string) []byte {
	sum := sha256.Sum256([]byte(value))
	return sum[:]
}

func ptr[T any](value T) *T { return &value }

func jsonContainsValue(data []byte, field, value string) bool {
	var node any
	return json.Unmarshal(data, &node) == nil && containsField(node, field, value)
}

func jsonContainsField(data []byte, field string) bool {
	var node any
	return json.Unmarshal(data, &node) == nil && containsAnyField(node, field)
}

func containsAnyField(node any, field string) bool {
	switch typed := node.(type) {
	case map[string]any:
		if _, ok := typed[field]; ok {
			return true
		}
		for _, child := range typed {
			if containsAnyField(child, field) {
				return true
			}
		}
	case []any:
		for _, child := range typed {
			if containsAnyField(child, field) {
				return true
			}
		}
	}
	return false
}

func containsField(node any, field string, value string) bool {
	switch typed := node.(type) {
	case map[string]any:
		if found, ok := typed[field]; ok && fmt.Sprint(found) == value {
			return true
		}
		for _, child := range typed {
			if containsField(child, field, value) {
				return true
			}
		}
	case []any:
		for _, child := range typed {
			if containsField(child, field, value) {
				return true
			}
		}
	}
	return false
}

func jsonHasFields(data []byte, expected map[string]any) bool {
	var actual any
	if err := json.Unmarshal(data, &actual); err != nil {
		return false
	}
	return hasFields(actual, expected)
}

func hasFields(actual any, expected map[string]any) bool {
	current, ok := actual.(map[string]any)
	if !ok {
		return false
	}
	for key, want := range expected {
		got, ok := current[key]
		if !ok {
			return false
		}
		if nested, ok := want.(map[string]any); ok {
			if !hasFields(got, nested) {
				return false
			}
		} else if fmt.Sprint(got) != fmt.Sprint(want) {
			return false
		}
	}
	return true
}

func sameRows(got, expected []map[string]any) bool {
	if len(got) != len(expected) {
		return false
	}
	for i := range got {
		if !hasFields(got[i], expected[i]) {
			return false
		}
	}
	return true
}
