/*
Copyright 2022-23 projectsveltos.io. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package app

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"net/http/pprof"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	_ "embed"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	"github.com/spf13/pflag"
	lua "github.com/yuin/gopher-lua"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/fields"
	apimachineryruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"
	cliflag "k8s.io/component-base/cli/flag"
	"k8s.io/klog/v2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/remote"
	"sigs.k8s.io/cluster-api/util/apiwarnings"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/api/v1beta1/index"
	"github.com/projectsveltos/addon-controller/controllers"
	"github.com/projectsveltos/addon-controller/controllers/dependencymanager"
	"github.com/projectsveltos/addon-controller/internal/telemetry"
	"github.com/projectsveltos/addon-controller/pkg/fastdeployer"
	sveltosotel "github.com/projectsveltos/addon-controller/pkg/otel"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clustercache"
	"github.com/projectsveltos/libsveltos/lib/clusterproxy"
	"github.com/projectsveltos/libsveltos/lib/crd"
	"github.com/projectsveltos/libsveltos/lib/deployer"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
	//+kubebuilder:scaffold:imports
)

var (
	setupLog                     = ctrl.Log.WithName("setup")
	diagnosticsAddress           string
	insecureDiagnostics          bool
	shardKey                     string
	workers                      int
	concurrentReconciles         int
	agentInMgmtCluster           bool
	disableSveltosAgent          bool
	agentClustersPerInstance     int
	reportMode                   controllers.ReportMode
	tmpReportMode                int
	restConfigQPS                float32
	restConfigBurst              int
	managedClusterQPS            float32
	managedClusterBurst          int
	webhookPort                  int
	syncPeriod                   time.Duration
	conflictRetryTime            time.Duration
	healthErrorRetryTime         time.Duration
	version                      string
	healthAddr                   string
	profilerAddress              string
	driftDetectionConfigMap      string
	luaConfigMap                 string
	capiOnboardAnnotation        string
	disableCaching               bool
	disableTelemetry             bool
	autoDeployDependencies       bool
	registry                     string
	luaCallStackSize             int
	luaRegistrySize              int
	helmChartUpdateCheckInterval time.Duration
	otelEndpoint                 string
	otelInsecure                 bool
	otelSampleRatio              float64
	otelServiceName              string
)

const (
	defaultReconcilers  = 20
	defaultWorkers      = 40
	defaulReportMode    = int(controllers.CollectFromManagementCluster)
	mebibytes_bytes     = 1 << 20
	gibibytes_per_bytes = 1 << 30
	otelShutdownTimeout = 5 * time.Second
)

// The init container never uses a lower rate towards the management cluster API server than this.
const (
	initContainerMinQPS   float32 = 100
	initContainerMinBurst int     = 200
)

// Add RBAC for the authorized diagnostics endpoint.
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

// Run starts the addon-controller manager. It blocks until the manager stops.
func Run() {
	scheme, err := controllers.InitScheme()
	if err != nil {
		os.Exit(1)
	}

	setupLogging()

	sveltosNamespace := os.Getenv("NAMESPACE")
	if sveltosNamespace == "" {
		setupLog.V(logs.LogInfo).Error(nil, "Missing required environment variables NAMESPACE")
		os.Exit(1)
	}

	reportMode = controllers.ReportMode(tmpReportMode)
	ctrl.SetLogger(klog.Background())
	ctrlOptions := getCtrlOptions(scheme)

	restConfig := getRestConfig()
	clusterproxy.SetRestConfigLimits(managedClusterQPS, managedClusterBurst)

	ctx := ctrl.SetupSignalHandler()

	setControllersConfiguration(sveltosNamespace)

	if isInitContainer() {
		runInitContainerWork(ctx, restConfig, scheme)
		os.Exit(0)
	}

	shutdownOtel := initOpenTelemetry(ctx)

	mgr, err := ctrl.NewManager(restConfig, ctrlOptions)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		shutdownOtel()
		os.Exit(1)
	}

	dc, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "unable to get discovery client")
		shutdownOtel()
		os.Exit(1)
	}
	// Setup the context that's going to be used in controllers and for the manager.
	controllers.SetManagementClusterAccess(mgr.GetClient(), mgr.GetConfig(), dc)
	// Not served from the cache: used to decide in which group of drift-detection-manager a cluster goes
	controllers.SetManagementClusterAPIReader(mgr.GetAPIReader())

	// Start dependency manager
	dependencymanager.InitializeManagerInstance(ctx, mgr.GetClient(), autoDeployDependencies, ctrl.Log.WithName("dependency_manager"))

	logs.RegisterForLogSettings(ctx,
		libsveltosv1beta1.ComponentAddonManager, ctrl.Log.WithName("log-setter"),
		ctrl.GetConfigOrDie())

	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(gibibytes_per_bytes)
	}
	go printMemUsage(ctx, ctrl.Log.WithName("memory-usage"))
	controllers.NewLicenseManager()

	if shardKey == "" && !disableTelemetry {
		err = telemetry.StartCollecting(ctx, mgr.GetConfig(), mgr.GetClient(), sveltosNamespace, version)
		if err != nil {
			setupLog.Error(err, "failed starting telemetry client")
		}
	}

	startControllersAndWatchers(ctx, mgr)

	setupChecks(mgr)

	setupIndexes(ctx, mgr)

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		shutdownOtel()
		os.Exit(1)
	}
	shutdownOtel()
}

func initOpenTelemetry(ctx context.Context) func() {
	shutdownOtel, err := sveltosotel.Init(ctx, sveltosotel.Config{
		ServiceName:    otelServiceName,
		ServiceVersion: version,
		OTLPEndpoint:   otelEndpoint,
		OTLPInsecure:   otelInsecure,
		SampleRatio:    otelSampleRatio,
	})
	if err != nil {
		setupLog.Error(err, "unable to initialize OpenTelemetry")
		os.Exit(1)
	}
	clustercache.SetTransportWrapper(func(rt http.RoundTripper) http.RoundTripper {
		return sveltosotel.WrapTransport("managed", rt)
	})
	return func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), otelShutdownTimeout)
		defer cancel()
		if err := shutdownOtel(shutdownCtx); err != nil {
			setupLog.Error(err, "failed shutting down OpenTelemetry")
		}
	}
}

// addClusterPromotionCopiesSweeper adds the runnable removing the ConfigMaps/Secrets ClusterPromotion
// creates per stage when the ClusterProfile consuming them is gone
func addClusterPromotionCopiesSweeper(mgr manager.Manager) {
	sweeper := controllers.NewClusterPromotionCopiesSweeper(mgr.GetClient(),
		ctrl.Log.WithName("clusterpromotion-copies-sweeper"))
	if err := mgr.Add(sweeper); err != nil {
		setupLog.Error(err, "unable to add runnable", "runnable", "ClusterPromotionCopiesSweeper")
		os.Exit(1)
	}
}

func getCacheConfig() (disableFor []client.Object, byObject map[client.Object]cache.ByObject) {
	disableFor = []client.Object{}
	byObject = map[client.Object]cache.ByObject{}

	// Cache every Secret except Helm's own release-history storage (type helm.sh/release.v1).
	fieldSelector := fields.OneTermNotEqualSelector("type", "helm.sh/release.v1")
	byObject[&corev1.Secret{}] = cache.ByObject{
		Field: fieldSelector,
	}

	if disableCaching {
		// ConfigMaps have no equivalent type field to scope by, so this only forces ConfigMap
		// reads to bypass the cache; it does not reduce the ConfigMap informer's memory
		// footprint (ClusterSummaryReconciler watches all ConfigMaps cluster-wide unscoped).
		disableFor = []client.Object{
			&corev1.ConfigMap{},
		}
	}
	return
}

// setControllersConfiguration hands the values of the flags to the controllers package
func setControllersConfiguration(sveltosNamespace string) {
	controllers.SetDriftdetectionConfigMap(driftDetectionConfigMap)
	controllers.SetLuaConfigMap(luaConfigMap)
	controllers.SetLuaCallStackSize(luaCallStackSize)
	controllers.SetLuaRegistrySize(luaRegistrySize)
	controllers.SetCAPIOnboardAnnotation(capiOnboardAnnotation)
	controllers.SetDriftDetectionRegistry(registry)
	controllers.SetAgentInMgmtCluster(agentInMgmtCluster)
	controllers.SetSveltosAgentDisabled(disableSveltosAgent)
	controllers.SetAgentClustersPerInstance(agentClustersPerInstance)
	controllers.SetSveltosNamespace(sveltosNamespace)
}

// initAgentFlags defines the flags about where drift-detection-manager runs
func initAgentFlags(fs *pflag.FlagSet) {
	fs.BoolVar(&agentInMgmtCluster, "agent-in-mgmt-cluster", false,
		"When set, indicates drift-detection-manager needs to be started in the management cluster")

	fs.BoolVar(&disableSveltosAgent, "disable-sveltos-agent", false,
		"Set when sveltos-agent is not deployed (classifier is started with --disable-sveltos-agent). "+
			"Features relying on sveltos-agent are disabled: ClusterProfile/Profile healthMonitoring and reloader "+
			"are ignored.")

	fs.IntVar(&agentClustersPerInstance, "agent-clusters-per-instance", 1,
		"Agentless mode only (requires --agent-in-mgmt-cluster). How many clusters one drift-detection-manager "+
			"serves. 1 (the default) starts one drift-detection-manager per cluster. A higher value groups clusters "+
			"of the same namespace and shard, and requires a Sveltos Enterprise license granting AgentGrouping "+
			"(enforced by drift-detection-manager).")
}

func initFlags(fs *pflag.FlagSet) {
	fs.IntVar(&tmpReportMode, "report-mode", defaulReportMode,
		"Indicates how ReportSummaries need to be collected")

	initAgentFlags(fs)

	fs.BoolVar(&disableCaching, "disable-secret-caching", false,
		"When set, disable caching secrets and configmaps")

	fs.BoolVar(&disableTelemetry, "disable-telemetry", false,
		"When set, disable telemetry reporting")

	fs.StringVar(&diagnosticsAddress, "diagnostics-address", ":8443",
		"The address the diagnostics endpoint binds to. Per default metrics are served via https and with"+
			"authentication/authorization. To serve via http and without authentication/authorization set --insecure-diagnostics."+
			"If --insecure-diagnostics is not set the diagnostics endpoint also serves pprof endpoints")

	fs.BoolVar(&insecureDiagnostics, "insecure-diagnostics", false,
		"Enable insecure diagnostics serving. For more details see the description of --diagnostics-address.")

	fs.StringVar(&shardKey, "shard-key", "",
		"If set, only clusters will annotation matching this shard key will be reconciled by this deployment.")

	fs.StringVar(&capiOnboardAnnotation, "capi-onboard-annotation", "",
		"If provided, Sveltos will only manage CAPI clusters that have this exact annotation.")

	fs.IntVar(&workers, "worker-number", defaultWorkers,
		"Number of worker. Workers are used to deploy features in CAPI clusters")

	fs.IntVar(&concurrentReconciles, "concurrent-reconciles", defaultReconcilers,
		fmt.Sprintf("concurrent reconciles is the maximum number of concurrent Reconciles which can be run. Defaults to %d", defaultReconcilers))

	fs.StringVar(&version, "version", "", "current sveltos version")

	fs.StringVar(&healthAddr, "health-addr", ":9440",
		"The address the health endpoint binds to.")

	fs.StringVar(&profilerAddress, "profiler-address", "",
		"Bind address to expose the pprof profiler (e.g. localhost:6060)")

	fs.StringVar(&driftDetectionConfigMap, "drift-detection-config", "",
		"The name of the ConfigMap in the namespace where projectsveltos is deployed containing the drift-detection-manager configuration")

	fs.StringVar(&luaConfigMap, "lua-methods", "",
		"The name of the ConfigMap in the namespace where projectsveltos is deployed containing lua utilities to be loaded."+
			"Changing the content of the ConfigMap does not cause Sveltos to redeploy.")

	fs.StringVar(&registry, "registry", "",
		"Container registry for drift-detection images. Defaults to docker.io/ if empty.")

	const defautlRestConfigQPS = 200
	fs.Float32Var(&restConfigQPS, "kube-api-qps", defautlRestConfigQPS,
		fmt.Sprintf("Maximum queries per second from the controller client to the management cluster Kubernetes API server. "+
			"Defaults to %d", defautlRestConfigQPS))

	const defaultRestConfigBurst = 400
	fs.IntVar(&restConfigBurst, "kube-api-burst", defaultRestConfigBurst,
		fmt.Sprintf("Maximum number of queries that should be allowed in one burst from the controller client to the "+
			"management cluster Kubernetes API server. Default %d", defaultRestConfigBurst))

	const defaultManagedClusterRestConfigQPS = 20
	fs.Float32Var(&managedClusterQPS, "managed-cluster-kube-api-qps", defaultManagedClusterRestConfigQPS,
		fmt.Sprintf("Maximum queries per second from the controller client to the Kubernetes API server of each managed cluster. "+
			"Defaults to %d", defaultManagedClusterRestConfigQPS))

	const defaultManagedClusterRestConfigBurst = 60
	fs.IntVar(&managedClusterBurst, "managed-cluster-kube-api-burst", defaultManagedClusterRestConfigBurst,
		fmt.Sprintf("Maximum number of queries that should be allowed in one burst from the controller client to the "+
			"Kubernetes API server of each managed cluster. Default %d", defaultManagedClusterRestConfigBurst))

	const defaultWebhookPort = 9443
	fs.IntVar(&webhookPort, "webhook-port", defaultWebhookPort,
		"Webhook Server port")

	const defaultSyncPeriod = 10
	fs.DurationVar(&syncPeriod, "sync-period", defaultSyncPeriod*time.Minute,
		fmt.Sprintf("The minimum interval at which watched resources are reconciled (e.g. 15m). Default: %d minutes",
			defaultSyncPeriod))

	const defaultConflictRetryTime = 60
	fs.DurationVar(&conflictRetryTime, "conflict-retry-time", defaultConflictRetryTime*time.Second,
		fmt.Sprintf("The minimum interval at which watched ClusterProfile with conflicts are retried. Defaul: %d seconds",
			defaultConflictRetryTime))

	const defaultHealthErrorRetryTime = 60
	fs.DurationVar(&healthErrorRetryTime, "health-error-retry-time", defaultHealthErrorRetryTime*time.Second,
		fmt.Sprintf("The minimum interval at which health check failures are retried. Default: %d seconds",
			defaultHealthErrorRetryTime))

	fs.DurationVar(&helmChartUpdateCheckInterval, "helm-chart-update-check-interval", time.Hour,
		"Interval at which Sveltos checks whether newer versions of deployed Helm charts have been "+
			"published upstream (HTTP repositories and OCI registries). Set to 0 to disable.")

	// AutoDeployDependencies enables automatic deployment of prerequisite profiles.
	//
	// Profile instances can specify dependencies on other profiles using the
	// DependsOn field, forming a directed acyclic graph (DAG) of dependencies.
	//
	// When AutoDeployDependencies is set to true, Sveltos automatically resolves and deploys
	// the prerequisite profiles listed in the DependsOn field. This automation
	// ensures that all required dependencies are deployed to the same managed clusters
	// as the dependent profile. Sveltos analyzes the dependency graph to identify
	// and deploy prerequisites in the correct order.
	//
	// By default, AutoDeployDependencies is enabled (true). When disabled, administrators
	// are responsible for ensuring that both the dependent and prerequisite profiles
	// target the same set of managed clusters through matching cluster selectors.
	//
	// Enabling AutoDeployDependencies simplifies multi-cluster management by automating
	// dependency resolution, reducing manual effort, and minimizing the risk of
	// configuration inconsistencies.
	fs.BoolVar(&autoDeployDependencies, "auto-deploy-dependencies", true,
		" When AutoDeployDependencies is set to true, Sveltos will automatically resolve and deploy the prerequisite profiles specified in the DependsOn field")

	fs.IntVar(&luaCallStackSize, "lua-call-stack-size", lua.CallStackSize, "Call stack size. This defaults to lua.CallStackSize")

	fs.IntVar(&luaRegistrySize, "lua-registry-size", lua.RegistrySize, "Call stack size. This defaults to lua.RegistrySize")

	initOtelFlags(fs)
}

func initOtelFlags(fs *pflag.FlagSet) {
	fs.StringVar(&otelEndpoint, "otel-endpoint", "",
		"OTLP gRPC endpoint for OpenTelemetry traces (e.g. localhost:4317). Disabled when empty. "+
			"A custom CA and authentication headers are set with the standard OTEL_EXPORTER_OTLP_* environment variables.")
	fs.BoolVar(&otelInsecure, "otel-insecure", false,
		"Use insecure (non-TLS) gRPC connection for OTLP trace export (defaults to false).")
	fs.Float64Var(&otelSampleRatio, "otel-sample-ratio", 1.0,
		"OpenTelemetry trace sampling ratio in (0, 1]. With 1.0 every Kubernetes API call becomes a span, "+
			"and spans are dropped when the exporter queue is full. Lower it on large fleets.")
	fs.StringVar(&otelServiceName, "otel-service-name", "sveltos-addon-controller",
		"OpenTelemetry service.name resource attribute.")
}

func setupIndexes(ctx context.Context, mgr ctrl.Manager) {
	if err := index.AddDefaultIndexes(ctx, mgr); err != nil {
		setupLog.Error(err, "unable to setup indexes")
		os.Exit(1)
	}
}

func setupChecks(mgr ctrl.Manager) {
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}
}

// capiCRDHandler restarts process if a CAPI CRD is updated
func capiCRDHandler(gvk *schema.GroupVersionKind, action crd.ChangeType) {
	if action == crd.Modify {
		return
	}
	if gvk.Group == clusterv1.GroupVersion.Group && gvk.Version == clusterv1.GroupVersion.Version {
		setupLog.V(logs.LogInfo).Info("Initiating graceful restart due to CAPI CRD update",
			"GVK", gvk.String(), "Action", string(action))

		if killErr := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); killErr != nil {
			panic("kill -TERM failed")
		}
	}
}

// isCAPIInstalled returns true if CAPI is installed with v1beta2 served, false otherwise
func isCAPIInstalled(ctx context.Context, c client.Client, logger logr.Logger) (bool, error) {
	clusterCRD := &apiextensionsv1.CustomResourceDefinition{}

	err := c.Get(ctx, types.NamespacedName{Name: "clusters.cluster.x-k8s.io"}, clusterCRD)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	for _, version := range clusterCRD.Spec.Versions {
		if version.Name == clusterv1.GroupVersion.Version && version.Served {
			return true, nil
		}
	}

	logger.V(logs.LogInfo).Info("clusterCRD CRD present but v1beta2 not served")
	return false, nil
}

// fluxCRDHandler restarts process if a Flux CRD is updated
func fluxCRDHandler(gvk *schema.GroupVersionKind, action crd.ChangeType) {
	if action == crd.Modify {
		return
	}

	if gvk.Group == sourcev1.GroupVersion.Group && gvk.Kind == sourcev1.GitRepositoryKind {
		setupLog.V(logs.LogInfo).Info("Initiating graceful restart due to Flux CRD update",
			"GVK", gvk.String(), "Action", string(action))

		if killErr := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); killErr != nil {
			panic("kill -TERM failed")
		}
	}
}

// isFluxInstalled returns true if Flux is installed, false otherwise
func isFluxInstalled(ctx context.Context, c client.Client) (bool, error) {
	gitRepositoryCRD := &apiextensionsv1.CustomResourceDefinition{}

	err := c.Get(ctx, types.NamespacedName{Name: "gitrepositories.source.toolkit.fluxcd.io"},
		gitRepositoryCRD)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	return true, nil
}

func capiWatchers(ctx context.Context, mgr ctrl.Manager, watchersForCAPI []watcherForCAPI, logger logr.Logger) {
	const (
		maxRetries   = 20
		retryBackoff = 30 * time.Second
	)
	retries := 0
	for {
		capiPresent, err := isCAPIInstalled(ctx, mgr.GetClient(), logger)
		if err != nil {
			backoff := time.Second
			if retries >= maxRetries {
				backoff = retryBackoff
			} else {
				logger.Info(fmt.Sprintf("failed to verify if CAPI is present: %v", err))
			}
			retries++
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
		} else {
			if !capiPresent {
				setupLog.V(logs.LogInfo).Info("CAPI currently not present. Starting CRD watcher")
				go crd.WatchCustomResourceDefinition(ctx, mgr.GetConfig(), capiCRDHandler, setupLog)
			} else {
				setupLog.V(logs.LogInfo).Info("CAPI present. Start CAPI watchers")
				for i := range watchersForCAPI {
					watcher := watchersForCAPI[i]
					err = watcher.WatchForCAPI(mgr, watcher.GetController())
					if err != nil {
						setupLog.V(logs.LogInfo).Info(
							fmt.Sprintf("failed to start CAPI watcher: %v", err))
						continue
					}
				}
			}
			return
		}
	}
}

func fluxWatchers(ctx context.Context, mgr ctrl.Manager, watchersForFlux []watcherForFlux, logger logr.Logger) {
	const (
		maxRetries   = 20
		retryBackoff = 30 * time.Second
	)
	retries := 0
	for {
		fluxPresent, err := isFluxInstalled(ctx, mgr.GetClient())
		if err != nil {
			backoff := time.Second
			if retries >= maxRetries {
				backoff = retryBackoff
			} else {
				logger.Info(fmt.Sprintf("failed to verify if Flux is present: %v", err))
			}
			retries++
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
		} else {
			if !fluxPresent {
				setupLog.V(logs.LogInfo).Info("Flux currently not present. Starting CRD watcher")
				go crd.WatchCustomResourceDefinition(ctx, mgr.GetConfig(), fluxCRDHandler, setupLog)
			} else {
				setupLog.V(logs.LogInfo).Info("Flux present. Start Flux watchers")
				for i := range watchersForFlux {
					watcher := watchersForFlux[i]
					err = watcher.WatchForFlux(mgr, watcher.GetController())
					if err != nil {
						continue
					}
				}
			}
			return
		}
	}
}

type watcherForCAPI interface {
	WatchForCAPI(mgr manager.Manager, c controller.Controller) error
	GetController() controller.Controller
}

type watcherForFlux interface {
	WatchForFlux(mgr manager.Manager, c controller.Controller) error
	GetController() controller.Controller
}

func startWatchers(ctx context.Context, mgr manager.Manager,
	watchersForCAPI []watcherForCAPI, watchersForFlux []watcherForFlux) {

	go capiWatchers(ctx, mgr, watchersForCAPI, setupLog)

	go fluxWatchers(ctx, mgr, watchersForFlux, setupLog)
}

func getProfileReconciler(mgr manager.Manager) *controllers.ProfileReconciler {
	return &controllers.ProfileReconciler{
		Client:               mgr.GetClient(),
		Scheme:               mgr.GetScheme(),
		SetMap:               make(map[corev1.ObjectReference]*libsveltosset.Set),
		ClusterMap:           make(map[corev1.ObjectReference]*libsveltosset.Set),
		Profiles:             make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
		ClusterLabels:        make(map[corev1.ObjectReference]map[string]string),
		Mux:                  sync.Mutex{},
		ConcurrentReconciles: concurrentReconciles,
		Logger:               ctrl.Log.WithName("profilereconciler"),
	}
}

func getClusterProfileReconciler(mgr manager.Manager) *controllers.ClusterProfileReconciler {
	return &controllers.ClusterProfileReconciler{
		Client:               mgr.GetClient(),
		Scheme:               mgr.GetScheme(),
		ClusterSetMap:        make(map[corev1.ObjectReference]*libsveltosset.Set),
		ClusterMap:           make(map[corev1.ObjectReference]*libsveltosset.Set),
		ClusterProfiles:      make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
		ClusterLabels:        make(map[corev1.ObjectReference]map[string]string),
		Mux:                  sync.Mutex{},
		ConcurrentReconciles: concurrentReconciles,
		Logger:               ctrl.Log.WithName("clusterprofilereconciler"),
	}
}

func getClusterSummaryReconciler(ctx context.Context, mgr manager.Manager) *controllers.ClusterSummaryReconciler {
	fd := fastdeployer.New(ctx, ctrl.Log.WithName("deployer"), mgr.GetClient(), workers)
	var d deployer.DeployerInterface = fd
	if sveltosotel.Enabled() {
		d = sveltosotel.WrapDeployer(d)
	}
	controllers.RegisterFeatures(d, setupLog)

	reconciler := &controllers.ClusterSummaryReconciler{
		Config:               mgr.GetConfig(),
		Client:               mgr.GetClient(),
		Scheme:               mgr.GetScheme(),
		ShardKey:             shardKey,
		Version:              version,
		ReportMode:           reportMode,
		Deployer:             d,
		ClusterMap:           make(map[corev1.ObjectReference]*libsveltosset.Set),
		ReferenceMap:         make(map[corev1.ObjectReference]*libsveltosset.Set),
		PolicyMux:            sync.Mutex{},
		ConcurrentReconciles: concurrentReconciles,
		ConflictRetryTime:    conflictRetryTime,
		HealthErrorRetryTime: healthErrorRetryTime,
		Logger:               ctrl.Log.WithName("clustersummaryreconciler"),
	}
	fd.SetOnComplete(reconciler.NotifyDeployerComplete)
	return reconciler
}

func getSetReconciler(mgr manager.Manager) *controllers.SetReconciler {
	return &controllers.SetReconciler{
		Client:               mgr.GetClient(),
		Scheme:               mgr.GetScheme(),
		ConcurrentReconciles: concurrentReconciles,
		Mux:                  sync.Mutex{},
		ClusterMap:           make(map[corev1.ObjectReference]*libsveltosset.Set),
		SetMap:               make(map[corev1.ObjectReference]*libsveltosset.Set),
		Sets:                 make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
		ClusterLabels:        make(map[corev1.ObjectReference]map[string]string),
		Logger:               ctrl.Log.WithName("setreconciler"),
	}
}

func getClusterSetReconciler(mgr manager.Manager) *controllers.ClusterSetReconciler {
	return &controllers.ClusterSetReconciler{
		Client:               mgr.GetClient(),
		Scheme:               mgr.GetScheme(),
		ConcurrentReconciles: concurrentReconciles,
		Mux:                  sync.Mutex{},
		ClusterMap:           make(map[corev1.ObjectReference]*libsveltosset.Set),
		ClusterSetMap:        make(map[corev1.ObjectReference]*libsveltosset.Set),
		ClusterSets:          make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
		ClusterLabels:        make(map[corev1.ObjectReference]map[string]string),
		Logger:               ctrl.Log.WithName("clustersetreconciler"),
	}
}

// getDiagnosticsOptions returns metrics options which can be used to configure a Manager.
func getDiagnosticsOptions() metricsserver.Options {
	// If "--insecure-diagnostics" is set, serve metrics via http
	// and without authentication/authorization.
	if insecureDiagnostics {
		return metricsserver.Options{
			BindAddress:   diagnosticsAddress,
			SecureServing: false,
		}
	}

	// If "--insecure-diagnostics" is not set, serve metrics via https
	// and with authentication/authorization. As the endpoint is protected,
	// we also serve pprof endpoints and an endpoint to change the log level.
	return metricsserver.Options{
		BindAddress:    diagnosticsAddress,
		SecureServing:  true,
		FilterProvider: filters.WithAuthenticationAndAuthorization,
		ExtraHandlers: map[string]http.Handler{
			// Add pprof handler.
			"/debug/pprof/":        http.HandlerFunc(pprof.Index),
			"/debug/pprof/cmdline": http.HandlerFunc(pprof.Cmdline),
			"/debug/pprof/profile": http.HandlerFunc(pprof.Profile),
			"/debug/pprof/symbol":  http.HandlerFunc(pprof.Symbol),
			"/debug/pprof/trace":   http.HandlerFunc(pprof.Trace),
			"/debug/pprof/heap":    pprof.Handler("heap"),
		},
	}
}

// startControllers starts all reconcilers:
// - ClusterProfile/Profile
// - clusterSummary
// - ClusterSet/Set
//
// It also starts needed watchers:
// - cluster API watchers for ClusterProfile/Profile, ClusterSet/Set
// - Flux watcher for ClusterSummary
func startControllersAndWatchers(ctx context.Context, mgr manager.Manager) {
	var clusterProfileReconciler *controllers.ClusterProfileReconciler
	var profileReconciler *controllers.ProfileReconciler
	var clusterSetReconciler *controllers.ClusterSetReconciler
	var setReconciler *controllers.SetReconciler

	var err error

	//+kubebuilder:scaffold:builder
	if err = (&controllers.SveltosClusterReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "SveltosCluster")
		os.Exit(1)
	}

	watchersForCAPI := make([]watcherForCAPI, 0)
	watchersForFlux := make([]watcherForFlux, 0)

	if shardKey == "" {
		// Only if shardKey is not set, start ClusterProfile/Profile and ClusterSet/Set reconcilers.
		// When shardKey is set, only ClusterSummary reconciler will be started and only
		// cluster matching the shardkey will be managed
		clusterProfileReconciler = getClusterProfileReconciler(mgr)
		err = clusterProfileReconciler.SetupWithManager(mgr)
		if err != nil {
			setupLog.Error(err, "unable to create controller", "controller", configv1beta1.ClusterProfileKind)
			os.Exit(1)
		}
		watchersForCAPI = append(watchersForCAPI, clusterProfileReconciler)

		profileReconciler = getProfileReconciler(mgr)
		err = profileReconciler.SetupWithManager(mgr)
		if err != nil {
			setupLog.Error(err, "unable to create controller", "controller", configv1beta1.ProfileKind)
			os.Exit(1)
		}
		watchersForCAPI = append(watchersForCAPI, profileReconciler)

		clusterSetReconciler = getClusterSetReconciler(mgr)
		err = clusterSetReconciler.SetupWithManager(mgr)
		if err != nil {
			setupLog.Error(err, "unable to create controller", "controller", libsveltosv1beta1.ClusterSetKind)
			os.Exit(1)
		}
		watchersForCAPI = append(watchersForCAPI, clusterSetReconciler)

		setReconciler = getSetReconciler(mgr)
		err = setReconciler.SetupWithManager(mgr)
		if err != nil {
			setupLog.Error(err, "unable to create controller", "controller", libsveltosv1beta1.SetKind)
			os.Exit(1)
		}
		watchersForCAPI = append(watchersForCAPI, setReconciler)

		if err := (&controllers.ClusterPromotionReconciler{
			Client:               mgr.GetClient(),
			Scheme:               mgr.GetScheme(),
			Config:               mgr.GetConfig(),
			ConcurrentReconciles: concurrentReconciles,
			ReferenceMap:         make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:            sync.Mutex{},
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "ClusterPromotion")
			os.Exit(1)
		}

		addClusterPromotionCopiesSweeper(mgr)

		// Needs a fleet-wide view of every ClusterSummary to dedup chart keys correctly, so
		// this only ever runs on the default (unsharded) deployment, same as the reconcilers
		// started above. Running it per-shard would give no benefit (chart-key dedup is
		// inherently fleet-wide) and would reintroduce cross-shard inconsistency.
		if helmChartUpdateCheckInterval > 0 {
			go controllers.RunHelmChartUpdateChecker(ctx, mgr.GetClient(), helmChartUpdateCheckInterval,
				ctrl.Log.WithName("helm-chart-update-checker"))
		}
	}

	clusterSummaryReconciler := getClusterSummaryReconciler(ctx, mgr)
	err = clusterSummaryReconciler.SetupWithManager(ctx, mgr)
	if err != nil {
		setupLog.Error(err, "unable to create controller", "controller", configv1beta1.ClusterSummaryKind)
		os.Exit(1)
	}
	watchersForCAPI = append(watchersForCAPI, clusterSummaryReconciler)
	watchersForFlux = append(watchersForFlux, clusterSummaryReconciler)

	// Pre-warm core informers once the cache starts so the first reconciliation does not
	// pay lazy informer startup latency.
	_ = mgr.Add(manager.RunnableFunc(func(runCtx context.Context) error {
		for _, obj := range []client.Object{
			&configv1beta1.ClusterConfiguration{},
			&configv1beta1.ClusterReport{},
			&corev1.ConfigMap{},
			&corev1.Secret{},
		} {
			if _, informErr := mgr.GetCache().GetInformer(runCtx, obj); informErr != nil {
				setupLog.V(logs.LogInfo).Info("failed to pre-warm informer", "error", informErr)
			}
		}
		return nil
	}))

	startWatchers(ctx, mgr, watchersForCAPI, watchersForFlux)
}

// printMemUsage memory stats. Call GC
func printMemUsage(ctx context.Context, logger logr.Logger) {
	const five = 5
	ticker := time.NewTicker(five * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			logger.Info("stopping memory usage printer")
			return
		case <-ticker.C:
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			// For info on each, see: /pkg/runtime/#MemStats
			l := logger.WithValues("Alloc (MiB)", bToMb(m.Alloc)).
				WithValues("TotalAlloc (MiB)", bToMb(m.TotalAlloc)).
				WithValues("Sys (MiB)", bToMb(m.Sys)).
				WithValues("NumGC", m.NumGC)
			l.V(1).Info("memory stats")
		}
	}
}

func bToMb(b uint64) uint64 {
	return b / mebibytes_bytes
}

// reduceMemoryFootprint removes large, rarely-used fields from all cached objects
func reduceMemoryFootprint(obj interface{}) (interface{}, error) {
	accessor, err := meta.Accessor(obj)
	if err != nil {
		return obj, nil
	}

	// Remove managedFields (typically the largest field)
	accessor.SetManagedFields(nil)

	// Clean up annotations
	annotations := accessor.GetAnnotations()
	if len(annotations) > 0 {
		// Remove large annotations
		delete(annotations, "kubectl.kubernetes.io/last-applied-configuration")
		delete(annotations, "deployment.kubernetes.io/revision")

		// If annotations is now empty, set to nil
		if len(annotations) == 0 {
			accessor.SetAnnotations(nil)
		} else {
			accessor.SetAnnotations(annotations)
		}
	}

	return obj, nil
}

func getCtrlOptions(scheme *apimachineryruntime.Scheme) ctrl.Options {
	disableFor, byObject := getCacheConfig()

	return ctrl.Options{
		Scheme:                 scheme,
		Metrics:                getDiagnosticsOptions(),
		HealthProbeBindAddress: healthAddr,
		WebhookServer: webhook.NewServer(
			webhook.Options{
				Port: webhookPort,
			}),
		Cache: cache.Options{
			SyncPeriod:       &syncPeriod,
			ByObject:         byObject,
			DefaultTransform: reduceMemoryFootprint,
		},
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: disableFor,
			},
		},
		PprofBindAddress: profilerAddress,
	}
}

func isInitContainer() bool {
	return os.Getenv("IS_INITIALIZATION") == "true"
}

// getInitContainerRestConfig returns the rest config used by the init container. The init container
// runs to completion before the manager starts and it only reads (and updates the status of)
// ClusterSummary instances, so unlike the manager it can afford a higher rate towards the management
// cluster API server: kube-api-qps and kube-api-burst are the rate limit it would otherwise be bound by.
// A value configured above the init container minimums is never lowered.
func getInitContainerRestConfig(config *rest.Config) *rest.Config {
	initConfig := rest.CopyConfig(config)
	initConfig.QPS = max(config.QPS, initContainerMinQPS)
	initConfig.Burst = max(config.Burst, initContainerMinBurst)
	return initConfig
}

func runInitContainerWork(ctx context.Context, config *rest.Config,
	scheme *apimachineryruntime.Scheme) {

	initConfig := getInitContainerRestConfig(config)

	directClient, err := client.New(initConfig, client.Options{Scheme: scheme})
	if err != nil {
		return
	}

	dc, err := discovery.NewDiscoveryClientForConfig(initConfig)
	if err != nil {
		setupLog.Error(err, "unable to get discovery client")
		os.Exit(1)
	}

	controllers.SetManagementClusterAccess(controllers.NewInitCachingClient(directClient), initConfig, dc)
	controllers.Initialization(ctx, initConfig, scheme, shardKey,
		ctrl.Log.WithName("initialization"))
}

func setupLogging() {
	klog.InitFlags(nil)

	initFlags(pflag.CommandLine)
	pflag.CommandLine.SetNormalizeFunc(cliflag.WordSepNormalizeFunc)
	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
	pflag.Parse()

	ctrl.SetLogger(klog.Background())
}

func getRestConfig() *rest.Config {
	restConfig := ctrl.GetConfigOrDie()
	restConfig.QPS = restConfigQPS
	restConfig.Burst = restConfigBurst
	restConfig.UserAgent = remote.DefaultClusterAPIUserAgent("addon-controller")
	restConfig.WarningHandler = apiwarnings.DefaultHandler(klog.Background().WithName("API Server Warning"))
	restConfig.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return sveltosotel.WrapTransport("management", rt)
	})
	return restConfig
}
