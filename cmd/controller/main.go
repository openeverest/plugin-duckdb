package main

import (
	"flag"
	"os"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
	endpointcontroller "github.com/openeverest/plugin-duckdb/internal/controller"
)

func main() {
	var metricsAddr string
	var healthAddr string
	var leaderElect bool
	var defaultRuntimeImage string
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metrics endpoint binds to.")
	flag.StringVar(&healthAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&leaderElect, "leader-elect", false, "Enable leader election.")
	flag.StringVar(
		&defaultRuntimeImage,
		"default-runtime-image",
		"ghcr.io/openeverest/plugin-duckdb:0.1.0",
		"The plugin image containing the DuckDB runtime binary.",
	)
	opts := zap.Options{Development: false}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(duckdbv1alpha1.AddToScheme(scheme))

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: healthAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       "duckdb-plugin.openeverest.io",
	})
	if err != nil {
		ctrl.Log.Error(err, "create controller manager")
		os.Exit(1)
	}
	if err := (&endpointcontroller.EndpointReconciler{
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		Recorder:            mgr.GetEventRecorderFor("duckdb-endpoint-controller"),
		DefaultRuntimeImage: defaultRuntimeImage,
	}).SetupWithManager(mgr); err != nil {
		ctrl.Log.Error(err, "set up endpoint controller")
		os.Exit(1)
	}
	if err := (&endpointcontroller.JobReconciler{
		Client:          mgr.GetClient(),
		Scheme:          mgr.GetScheme(),
		DefaultJobImage: defaultRuntimeImage,
		Recorder:        mgr.GetEventRecorderFor("plugin-duckdb-job-controller"),
		PodReader:       mgr.GetAPIReader(),
	}).SetupWithManager(mgr); err != nil {
		ctrl.Log.Error(err, "set up DuckDB job controller")
		os.Exit(1)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		ctrl.Log.Error(err, "add health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		ctrl.Log.Error(err, "add ready check")
		os.Exit(1)
	}

	ctrl.Log.Info("starting DuckDB endpoint controller")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		ctrl.Log.Error(err, "controller manager exited")
		os.Exit(1)
	}
}
