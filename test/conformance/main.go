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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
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

	InstanceManifest string `json:"instanceManifest"`
	EndpointName     string `json:"endpointName"`
	EndpointReplicas int32  `json:"endpointReplicas"`
	QueryTimeout     string `json:"queryTimeout"`
	PythonImage      string `json:"pythonImage"`

	PostgresSecret string `json:"postgresSecret,omitempty"`
	ParquetURI     string `json:"parquetURI,omitempty"`
	ExportURI      string `json:"exportURI,omitempty"`

	RotationSecret string `json:"rotationSecret,omitempty"`
	RotationKey    string `json:"rotationKey,omitempty"`
	RotationValue  string `json:"rotationValueEnv,omitempty"`
	UpgradeImage   string `json:"upgradeImage,omitempty"`

	ControllerNamespace string `json:"controllerNamespace,omitempty"`
	ControllerSelector  string `json:"controllerSelector,omitempty"`

	Backup  *apiOperation `json:"backup,omitempty"`
	Restore *apiOperation `json:"restore,omitempty"`

	InventoryPatch         string        `json:"inventoryPatch,omitempty"`
	InventoryWantField     string        `json:"inventoryWantField,omitempty"`
	InventoryWantValue     string        `json:"inventoryWantValue,omitempty"`
	InventoryMetricProbe   *apiOperation `json:"inventoryMetricProbe,omitempty"`
	MaintenanceDryRun      *apiOperation `json:"maintenanceDryRun,omitempty"`
	MaintenanceDestructive *apiOperation `json:"maintenanceDestructive,omitempty"`

	Journeys []string `json:"journeys,omitempty"`
}

type apiOperation struct {
	Target       string            `json:"target"`
	Method       string            `json:"method"`
	Path         string            `json:"path"`
	BodyFile     string            `json:"bodyFile,omitempty"`
	WantStatus   []int             `json:"wantStatus"`
	WantBody     map[string]any    `json:"wantBody,omitempty"`
	PollPath     string            `json:"pollPath,omitempty"`
	PollUntil    map[string]any    `json:"pollUntil,omitempty"`
	VerifyQuery  string            `json:"verifyQuery,omitempty"`
	ExpectedRows []map[string]any  `json:"expectedRows,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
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
	flag.Parse()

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
		r.report.Error = err.Error()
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
	if c.PythonImage == "" {
		c.PythonImage = "python:3.14-alpine"
	}
	return nil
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
		{"read-scaling", r.journeyReadScaling},
		{"quota-rejection-retry", r.journeyQuota},
		{"imports-and-export", r.journeyDataMovement},
		{"query-cancellation", r.journeyCancellation},
		{"job-restart-idempotency", r.journeyJobRestart},
		{"credential-rotation", r.journeyCredentialRotation},
		{"endpoint-upgrade-controller-restart", r.journeyUpgradeRestart},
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
	return len(r.cfg.Journeys) == 0 || slices.Contains(r.cfg.Journeys, name)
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
	grantName := accessGrantName(r.cfg.Instance, subject)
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
				grantPrefix + "instance":       r.cfg.Instance,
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
		"replicas": r.cfg.EndpointReplicas,
	}
	encoded, _ := json.Marshal(payload)
	// Replicas remains a forward-compatible hint; older plugin APIs intentionally default to one.
	_, _, err = r.request(ctx, "plugin", http.MethodPost, "/api/endpoints", encoded, nil, http.StatusCreated, http.StatusOK)
	if err != nil {
		return err
	}
	ep, err := r.waitUnstructured(ctx, endpointGVR, r.cfg.EndpointName, func(obj *unstructured.Unstructured) bool {
		ready, _, _ := unstructured.NestedInt64(obj.Object, "status", "readyReplicas")
		return ready >= int64(r.cfg.EndpointReplicas)
	})
	if err != nil {
		return err
	}
	ready, _, _ := unstructured.NestedInt64(ep.Object, "status", "readyReplicas")
	r.check("create-and-grant", "read-only endpoint became ready", map[string]any{"readyReplicas": ready})
	_ = body
	return nil
}

func (r *runner) journeyExternalClient(ctx context.Context) error {
	ep, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Get(ctx, r.cfg.EndpointName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	secretName, _, _ := unstructured.NestedString(ep.Object, "status", "querySecretRef", "name")
	endpoint, _, _ := unstructured.NestedString(ep.Object, "status", "endpoint")
	if secretName == "" || endpoint == "" {
		return errors.New("endpoint is missing query secret or service address")
	}
	host := strings.Split(endpoint, ".")[0]
	script := fmt.Sprintf(`import json, urllib.request, urllib.error
token=open("/var/run/query/token").read().strip()
req=urllib.request.Request("http://%s/api/v1/query", data=json.dumps({"id":"python-conformance","sql":"SELECT 42 AS answer"}).encode(), headers={"Authorization":"Bearer "+token,"Content-Type":"application/json"})
with urllib.request.urlopen(req, timeout=30) as response:
    value=json.load(response)
assert value["rows"][0]["answer"] == 42, value
print(json.dumps({"answer":value["rows"][0]["answer"],"queryId":value["queryId"]}, sort_keys=True))`, host)
	logs, err := r.runPythonJob(ctx, "external-python-client", script, secretName)
	if err != nil {
		return err
	}
	r.check("external-python-client", "stock Python client queried DuckDB through the endpoint",
		map[string]any{"stdout": strings.TrimSpace(logs)})
	return nil
}

func (r *runner) journeyReadScaling(ctx context.Context) error {
	replicas := r.cfg.EndpointReplicas
	if replicas < 3 {
		replicas = 3
	}
	patch := []byte(fmt.Sprintf(`{"spec":{"replicas":%d}}`, replicas))
	if _, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Patch(
		ctx, r.cfg.EndpointName, types.MergePatchType, patch, metav1.PatchOptions{},
	); err != nil {
		return fmt.Errorf("scale endpoint: %w", err)
	}
	ep, err := r.waitUnstructured(ctx, endpointGVR, r.cfg.EndpointName, func(obj *unstructured.Unstructured) bool {
		ready, _, _ := unstructured.NestedInt64(obj.Object, "status", "readyReplicas")
		return ready >= int64(replicas)
	})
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
	patch := []byte(`{"spec":{"query":{"timeout":"30s","maxConcurrent":1}}}`)
	if _, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Patch(
		ctx, r.cfg.EndpointName, types.MergePatchType, patch, metav1.PatchOptions{},
	); err != nil {
		return fmt.Errorf("set quota: %w", err)
	}
	if _, err := r.waitUnstructured(ctx, endpointGVR, r.cfg.EndpointName, endpointReady); err != nil {
		return err
	}

	ep, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Get(ctx, r.cfg.EndpointName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	secretName, _, _ := unstructured.NestedString(ep.Object, "status", "querySecretRef", "name")
	endpoint, _, _ := unstructured.NestedString(ep.Object, "status", "endpoint")
	host := strings.Split(endpoint, ".")[0]
	script := fmt.Sprintf(`import json, threading, time, urllib.request, urllib.error
token=open("/var/run/query/token").read().strip()
url="http://%s/api/v1/query"
barrier=threading.Barrier(2)
statuses=[]
def call(name, sql):
    barrier.wait()
    req=urllib.request.Request(url,data=json.dumps({"id":name,"sql":sql}).encode(),headers={"Authorization":"Bearer "+token,"Content-Type":"application/json"})
    try:
        with urllib.request.urlopen(req,timeout=25) as response: statuses.append((name,response.status))
    except urllib.error.HTTPError as error: statuses.append((name,error.code))
threads=[threading.Thread(target=call,args=("quota-slow","SELECT sum(i) FROM range(250000000) t(i)")),threading.Thread(target=call,args=("quota-fast","SELECT 1"))]
[thread.start() for thread in threads]
[thread.join() for thread in threads]
assert any(code == 429 for _,code in statuses), statuses
time.sleep(1)
req=urllib.request.Request(url,data=json.dumps({"id":"quota-retry","sql":"SELECT 7 AS ok"}).encode(),headers={"Authorization":"Bearer "+token,"Content-Type":"application/json"})
with urllib.request.urlopen(req,timeout=10) as response: retry=json.load(response)
assert retry["rows"][0]["ok"] == 7, retry
print(json.dumps({"statuses":statuses,"retry":retry["rows"][0]["ok"]},sort_keys=True))`, host)
	logs, err := r.runPythonJob(ctx, "quota-rejection", script, secretName)
	if err != nil {
		return err
	}
	r.check("quota-rejection-retry", "endpoint rejected concurrent work and accepted the retry", map[string]any{"stdout": strings.TrimSpace(logs)})
	return nil
}

func (r *runner) journeyDataMovement(ctx context.Context) error {
	if r.cfg.PostgresSecret == "" || r.cfg.ParquetURI == "" || r.cfg.ExportURI == "" {
		return errors.New("postgresSecret, parquetURI, and exportURI are required")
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
			"destination": map[string]any{"schema": "main", "table": "from_postgres", "mode": "Create"},
		}, "from_postgres"},
		{"import-parquet", map[string]any{
			"type": "Parquet", "parquet": map[string]any{"uri": r.cfg.ParquetURI},
			"destination": map[string]any{"schema": "main", "table": "from_parquet", "mode": "Create"},
		}, "from_parquet"},
	}
	for _, item := range imports {
		if err := r.createJobAndWait(ctx, writer, item.name, map[string]any{
			"endpointRef":    map[string]any{"name": writer},
			"connector":      item.connector,
			"idempotencyKey": "conformance-" + item.name,
		}); err != nil {
			return err
		}
		rows, err := r.pluginQuery(ctx, item.name+"-verify", "SELECT count(*) AS n FROM "+item.table, nil)
		if err != nil {
			return err
		}
		r.check("imports-and-export", item.name+" produced queryable rows", map[string]any{"result": rows})
	}
	exportSQL := "COPY (SELECT * FROM from_parquet) TO $1 (FORMAT PARQUET, OVERWRITE_OR_IGNORE)"
	if err := r.createJobAndWait(ctx, writer, "export-parquet", map[string]any{
		"endpointRef": map[string]any{"name": writer}, "sql": exportSQL,
		"parameters": []any{r.cfg.ExportURI}, "idempotencyKey": "conformance-export",
	}); err != nil {
		return err
	}
	rows, err := r.pluginQuery(ctx, "export-verify", "SELECT count(*) AS n FROM read_parquet($1)", []any{r.cfg.ExportURI})
	if err != nil {
		return err
	}
	r.check("imports-and-export", "exported Parquet was readable by an independent query", map[string]any{"result": rows})
	return nil
}

func (r *runner) journeyCancellation(ctx context.Context) error {
	id := "cancellation-" + time.Now().Format("150405.000")
	payload, _ := json.Marshal(map[string]any{
		"namespace": r.cfg.Namespace, "endpoint": r.cfg.EndpointName, "id": id,
		"sql": "SELECT sum(i) FROM range(10000000000) t(i)",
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
	time.Sleep(1500 * time.Millisecond)
	status, body, err := r.request(ctx, "plugin", http.MethodDelete,
		"/api/queries/"+url.PathEscape(r.cfg.Namespace)+"/"+url.PathEscape(r.cfg.EndpointName)+"/"+url.PathEscape(id),
		nil, nil, http.StatusAccepted)
	if err != nil {
		return err
	}
	res := <-done
	if res.err != nil || res.status != http.StatusConflict {
		return fmt.Errorf("canceled query did not terminate with conflict: status=%d err=%v", res.status, res.err)
	}
	r.check("query-cancellation", "active query was canceled and released",
		map[string]any{"cancelStatus": status, "queryStatus": res.status, "response": json.RawMessage(body)})
	return nil
}

func (r *runner) journeyJobRestart(ctx context.Context) error {
	writer, err := r.ensureReadWriteEndpoint(ctx)
	if err != nil {
		return err
	}
	if err := r.createJobAndWait(ctx, writer, "restart-idempotency-setup", map[string]any{
		"endpointRef":    map[string]any{"name": writer},
		"sql":            "CREATE TABLE IF NOT EXISTS conformance_idempotent(marker UBIGINT)",
		"idempotencyKey": "conformance-restart-idempotency-setup",
	}); err != nil {
		return err
	}
	spec := map[string]any{
		"endpointRef":    map[string]any{"name": writer},
		"sql":            "INSERT INTO conformance_idempotent SELECT sum(i) FROM range(1000000000) t(i)",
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
	rows, err := r.pluginQuery(ctx, "idempotency-verify", "SELECT count(*) AS n FROM conformance_idempotent", nil)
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
		return endpointReady(obj) && revision != "" && revision != oldRevision
	})
	if err != nil {
		return err
	}
	if _, err := r.pluginQuery(ctx, "rotation-probe", "SELECT 1 AS ok", nil); err != nil {
		return err
	}
	newRevision, _, _ := unstructured.NestedString(after.Object, "status", "resolvedTarget", "secretResourceVersion")
	r.check("credential-rotation", "rotated Secret caused a ready rollout and successful query",
		map[string]any{"secret": secret.Name, "oldRevision": oldRevision, "newRevision": newRevision})
	return nil
}

func (r *runner) journeyUpgradeRestart(ctx context.Context) error {
	if r.cfg.UpgradeImage == "" || r.cfg.ControllerNamespace == "" || r.cfg.ControllerSelector == "" {
		return errors.New("upgradeImage, controllerNamespace, and controllerSelector are required")
	}
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"runtime": map[string]any{"image": r.cfg.UpgradeImage}}})
	if _, err := r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Patch(
		ctx, r.cfg.EndpointName, types.MergePatchType, patch, metav1.PatchOptions{},
	); err != nil {
		return err
	}
	if _, err := r.waitUnstructured(ctx, endpointGVR, r.cfg.EndpointName, endpointReady); err != nil {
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
	for i := range pods.Items {
		if err := r.kube.CoreV1().Pods(r.cfg.ControllerNamespace).Delete(ctx, pods.Items[i].Name, metav1.DeleteOptions{}); err != nil {
			return err
		}
	}
	deadline := time.Now().Add(5 * time.Minute)
	for {
		current, err := r.kube.CoreV1().Pods(r.cfg.ControllerNamespace).List(ctx, metav1.ListOptions{LabelSelector: r.cfg.ControllerSelector})
		if err == nil && len(current.Items) > 0 {
			ready := true
			for i := range current.Items {
				ready = ready && podReady(&current.Items[i])
			}
			if ready {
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
		map[string]any{"controllerPods": len(pods.Items), "runtimeImage": r.cfg.UpgradeImage})
	return nil
}

func (r *runner) journeyRecovery(ctx context.Context) error {
	if r.cfg.Backup == nil || r.cfg.Restore == nil {
		return errors.New("backup and restore operations are required")
	}
	backup, err := r.runOperation(ctx, "backup-pitr-restore", "backup", r.cfg.Backup)
	if err != nil {
		return err
	}
	restore, err := r.runOperation(ctx, "backup-pitr-restore", "pitr restore", r.cfg.Restore)
	if err != nil {
		return err
	}
	if op := r.cfg.Restore; op.VerifyQuery != "" {
		rows, err := r.pluginQuery(ctx, "pitr-verify", op.VerifyQuery, nil)
		if err != nil {
			return err
		}
		if len(op.ExpectedRows) > 0 && !sameRows(rows, op.ExpectedRows) {
			return fmt.Errorf("restored data does not match expected rows: got %v", rows)
		}
		restore["queryResult"] = rows
	}
	backup["restore"] = restore
	r.check("backup-pitr-restore", "provider backup and point-in-time restore returned readable data", backup)
	return nil
}

func (r *runner) journeyInventory(ctx context.Context) error {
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
	err := poll(ctx, 2*time.Second, func() (bool, error) {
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
	if r.cfg.InventoryMetricProbe != nil {
		metric, err := r.runOperation(ctx, "inventory-freshness", "metric probe", r.cfg.InventoryMetricProbe)
		if err != nil {
			return err
		}
		observed["metricProbe"] = metric
	}
	_ = body
	r.check("inventory-freshness", "OpenEverest inventory reflected the current instance state", observed)
	return nil
}

func (r *runner) journeyMaintenance(ctx context.Context) error {
	if r.cfg.MaintenanceDryRun == nil || r.cfg.MaintenanceDestructive == nil {
		return errors.New("maintenanceDryRun and maintenanceDestructive operations are required")
	}
	before, err := r.dynamic.Resource(instanceGVR).Namespace(r.cfg.Namespace).Get(ctx, r.cfg.Instance, metav1.GetOptions{})
	if err != nil {
		return err
	}
	beforeVersion := before.GetResourceVersion()
	dryRun, err := r.runOperation(ctx, "maintenance-safety", "dry run", r.cfg.MaintenanceDryRun)
	if err != nil {
		return err
	}
	afterDryRun, err := r.dynamic.Resource(instanceGVR).Namespace(r.cfg.Namespace).Get(ctx, r.cfg.Instance, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if afterDryRun.GetResourceVersion() != beforeVersion {
		return errors.New("maintenance dry-run mutated the Instance")
	}
	destructive, err := r.runOperation(ctx, "maintenance-safety", "destructive safety", r.cfg.MaintenanceDestructive)
	if err != nil {
		return err
	}
	remaining, err := r.dynamic.Resource(instanceGVR).Namespace(r.cfg.Namespace).Get(ctx, r.cfg.Instance, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("instance missing after rejected destructive operation: %w", err)
	}
	if remaining.GetUID() != before.GetUID() {
		return errors.New("destructive operation replaced the protected instance")
	}
	r.check("maintenance-safety", "dry-run was side-effect-free and unsafe destructive work was rejected",
		map[string]any{"dryRun": dryRun, "destructive": destructive})
	return nil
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
	status, response, err := r.request(ctx, op.Target, op.Method, op.Path, body, op.Headers, op.WantStatus...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	observed := map[string]any{"httpStatus": status}
	if len(op.WantBody) > 0 && !jsonHasFields(response, op.WantBody) {
		return nil, fmt.Errorf("%s response did not contain %v", label, op.WantBody)
	}
	if op.PollPath != "" {
		err = poll(ctx, 3*time.Second, func() (bool, error) {
			_, got, requestErr := r.request(ctx, op.Target, http.MethodGet, op.PollPath, nil, op.Headers, http.StatusOK)
			if requestErr != nil {
				return false, nil
			}
			return jsonHasFields(got, op.PollUntil), nil
		})
		if err != nil {
			return nil, fmt.Errorf("%s did not reach terminal state: %w", label, err)
		}
		observed["terminal"] = true
	}
	r.check(journey, label+" operation matched its behavioral contract", observed)
	return observed, nil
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
	data, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return response.StatusCode, nil, err
	}
	if len(want) > 0 && !slices.Contains(want, response.StatusCode) {
		return response.StatusCode, data, fmt.Errorf("%s %s returned %d, wanted %v: %s",
			method, path, response.StatusCode, want, strings.TrimSpace(string(data)))
	}
	return response.StatusCode, data, nil
}

func (r *runner) pluginQuery(ctx context.Context, id, sql string, parameters []any) ([]map[string]any, error) {
	body, _ := json.Marshal(map[string]any{
		"namespace": r.cfg.Namespace, "endpoint": r.cfg.EndpointName, "id": id,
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
	connectionSecret, err := r.connectionSecret(ctx)
	if err != nil {
		return "", err
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "duckdb.openeverest.io/v1alpha1", "kind": "DuckDBEndpoint",
		"metadata": map[string]any{"name": name, "namespace": r.cfg.Namespace},
		"spec": map[string]any{
			"target":     map[string]any{"adapter": "ducklake", "connectionSecretRef": map[string]any{"name": connectionSecret}},
			"accessMode": "ReadWrite", "replicas": int64(1),
		},
	}}
	_, err = r.dynamic.Resource(endpointGVR).Namespace(r.cfg.Namespace).Create(ctx, obj, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return "", err
	}
	if _, err := r.waitUnstructured(ctx, endpointGVR, name, endpointReady); err != nil {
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

func endpointReady(obj *unstructured.Unstructured) bool {
	desired, _, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas")
	ready, _, _ := unstructured.NestedInt64(obj.Object, "status", "readyReplicas")
	return desired > 0 && ready >= desired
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
	_ = r.kube.BatchV1().Jobs(r.cfg.Namespace).Delete(ctx, job.Name, metav1.DeleteOptions{})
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
			return false, errors.New("Python client Job failed")
		}
		return current.Status.Succeeded == 1, nil
	})
	pods, listErr := r.kube.CoreV1().Pods(r.cfg.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + job.Name})
	if err != nil {
		return "", err
	}
	if listErr != nil || len(pods.Items) == 0 {
		return "", fmt.Errorf("list Python client pod: %w", listErr)
	}
	logs, logErr := r.kube.CoreV1().Pods(r.cfg.Namespace).GetLogs(pods.Items[0].Name, &corev1.PodLogOptions{}).DoRaw(ctx)
	if logErr != nil {
		return "", logErr
	}
	return string(logs), nil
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
		Journey: journey, PassedAt: time.Now().UTC(), Assertion: assertion, Observed: observed,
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
			return nil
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
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o600)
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
	left, _ := json.Marshal(got)
	right, _ := json.Marshal(expected)
	return bytes.Equal(left, right)
}
