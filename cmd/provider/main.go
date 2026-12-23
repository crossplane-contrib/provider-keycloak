/*
Copyright 2021 Upbound Inc.
*/

package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/alecthomas/kingpin/v2"
	xpcontroller "github.com/crossplane/crossplane-runtime/v2/pkg/controller"
	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/gate"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/ratelimiter"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/customresourcesgate"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/statemetrics"
	tjcontroller "github.com/crossplane/upjet/v2/pkg/controller"
	"github.com/crossplane/upjet/v2/pkg/controller/conversion"
	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	apisCluster "github.com/crossplane-contrib/provider-keycloak/apis/cluster"
	apisNamespaced "github.com/crossplane-contrib/provider-keycloak/apis/namespaced"
	"github.com/crossplane-contrib/provider-keycloak/config"
	"github.com/crossplane-contrib/provider-keycloak/config/lookup"
	resolverapis "github.com/crossplane-contrib/provider-keycloak/internal/apis"
	"github.com/crossplane-contrib/provider-keycloak/internal/clients"
	"github.com/crossplane-contrib/provider-keycloak/internal/clients/externalname"
	"github.com/crossplane-contrib/provider-keycloak/internal/clients/refpatch"
	controllerCluster "github.com/crossplane-contrib/provider-keycloak/internal/controller/cluster"
	controllerNamespaced "github.com/crossplane-contrib/provider-keycloak/internal/controller/namespaced"
	"github.com/crossplane-contrib/provider-keycloak/internal/features"
	"github.com/crossplane-contrib/provider-keycloak/internal/resilience"
)

const (
	webhookTLSCertDirEnvVar = "WEBHOOK_TLS_CERT_DIR"
	tlsServerCertDirEnvVar  = "TLS_SERVER_CERTS_DIR"
	certsDirEnvVar          = "CERTS_DIR"
	tlsServerCertDir        = "/tls/server"
)

func deprecationAction(flagName string) kingpin.Action {
	return func(c *kingpin.ParseContext) error {
		_, err := fmt.Fprintf(os.Stderr, "warning: Command-line flag %q is deprecated and no longer used. It will be removed in a future release. Please remove it from all of your configurations (ControllerConfigs, etc.).\n", flagName)
		kingpin.FatalIfError(err, "Failed to print the deprecation notice.")
		return nil
	}
}

func main() {
	var (
		app                     = kingpin.New(filepath.Base(os.Args[0]), "Terraform based Crossplane provider for keycloak").DefaultEnvars()
		debug                   = app.Flag("debug", "Run with debug logging.").Short('d').Bool()
		syncPeriod              = app.Flag("sync", "Controller manager sync period such as 300ms, 1.5h, or 2h45m").Short('s').Default("1h").Duration()
		pollInterval            = app.Flag("poll", "Poll interval controls how often an individual resource should be checked for drift.").Default("10m").Duration()
		pollStateMetricInterval = app.Flag("poll-state-metric", "State metric recording interval").Default("5s").Duration()
		leaderElection          = app.Flag("leader-election", "Use leader election for the controller manager.").Short('l').Default("false").OverrideDefaultFromEnvar("LEADER_ELECTION").Bool()
		maxReconcileRate        = app.Flag("max-reconcile-rate", "The global maximum rate per second at which resources may checked for drift from the desired state.").Default("10").Int()
		maxConcurrentReconciles = app.Flag("max-concurrent-reconciles", "The maximum number of concurrent reconcile operations per controller.").Default("5").Int()
		cacheSyncTimeout        = app.Flag("cache-sync-timeout", "The per-controller timeout for waiting for the informer caches to sync, such as 2m or 10m.").Default("10m").Envar("CACHE_SYNC_TIMEOUT").Duration()
		keycloakClientPoolSize  = app.Flag("keycloak-client-pool-size", "The maximum number of Keycloak client connections created per provider configuration to serve concurrent operations safely.").Default("5").Int()
		webhookPort             = app.Flag("webhook-port", "The port the webhook listens on").Default("9443").Envar("WEBHOOK_PORT").Int()
		metricsBindAddress      = app.Flag("metrics-bind-address", "The address the metrics server listens on").Default(":8080").Envar("METRICS_BIND_ADDRESS").String()
		pprofBindAddress        = app.Flag("pprof-bind-address", "The address the pprof profiling server listens on, such as :8083. Empty disables profiling.").Default("").Envar("PPROF_BIND_ADDRESS").String()
		enableSecretCache       = app.Flag("enable-secret-cache", "Cache Secrets with a cluster-wide informer. Disabling it reads Secrets straight from the API server, trading memory for API server requests.").Default("true").Envar("ENABLE_SECRET_CACHE").Bool()

		enableManagementPolicies = app.Flag("enable-management-policies", "Enable support for Management Policies.").Default("true").Envar("ENABLE_MANAGEMENT_POLICIES").Bool()

		certsDirSet = false
		// we record whether the command-line option "--certs-dir" was supplied
		// in the registered PreAction for the flag.
		certsDir = app.Flag("certs-dir", "The directory that contains the server key and certificate.").Default(tlsServerCertDir).Envar(certsDirEnvVar).PreAction(func(_ *kingpin.ParseContext) error {
			certsDirSet = true
			return nil
		}).String()

		// deprecated command-line arguments with the ESS support removal
		_ = app.Flag("namespace", "Namespace used to set as default scope in default secret store config.").Default("upbound-system").Envar("POD_NAMESPACE").Hidden().Action(deprecationAction("namespace")).String()
		_ = app.Flag("enable-external-secret-stores", "Enable support for ExternalSecretStores.").Default("false").Envar("ENABLE_EXTERNAL_SECRET_STORES").Hidden().Action(deprecationAction("enable-external-secret-stores")).Bool()
		_ = app.Flag("ess-tls-cert-dir", "Path of ESS TLS certificates.").Envar("ESS_TLS_CERTS_DIR").Hidden().Action(deprecationAction("ess-tls-cert-dir")).String()
	)

	kingpin.MustParse(app.Parse(os.Args[1:]))

	zl := zap.New(zap.UseDevMode(*debug))
	log := logging.NewLogrLogger(zl.WithName("provider-keycloak"))

	// Setting the controller-runtime logger to a no-op logger by default,
	// unless debug mode is enabled. This is because the controller-runtime
	// logger is *very* verbose even at info level. This is not really needed,
	// but otherwise we get a warning from the controller-runtime.
	ctrl.SetLogger(zap.New(zap.WriteTo(io.Discard)))

	if *debug {
		// The controller-runtime runs with a no-op logger by default. It is
		// *very* verbose even at info level, so we only provide it a real
		// logger when we're running in debug mode.
		ctrl.SetLogger(zl)
	}

	log.Debug("Starting", "sync-period", syncPeriod.String(), "poll-interval", pollInterval.String(), "max-reconcile-rate", *maxReconcileRate, "max-concurrent-reconciles", *maxConcurrentReconciles)

	// currently, we configure the jitter to be the 5% of the poll interval
	pollJitter := time.Duration(float64(*pollInterval) * 0.05)
	log.Debug("Starting", "sync-interval", syncPeriod.String(),
		"poll-interval", pollInterval.String(), "poll-jitter", pollJitter, "max-reconcile-rate", *maxReconcileRate, "max-concurrent-reconciles", *maxConcurrentReconciles)

	cfg, err := ctrl.GetConfig()
	kingpin.FatalIfError(err, "Cannot get API server rest config")

	// Get the TLS certs directory from the environment variables set by
	// Crossplane if they're available.
	// In older XP versions we used WEBHOOK_TLS_CERT_DIR, in newer versions
	// we use TLS_SERVER_CERTS_DIR. If an explicit certs dir is not supplied
	// via the command-line options, then these environment variables are used
	// instead.
	if !certsDirSet {
		// backwards-compatibility concerns
		xpCertsDir := os.Getenv(certsDirEnvVar)
		if xpCertsDir == "" {
			xpCertsDir = os.Getenv(tlsServerCertDirEnvVar)
		}
		if xpCertsDir == "" {
			xpCertsDir = os.Getenv(webhookTLSCertDirEnvVar)
		}
		// we probably don't need this condition but just to be on the
		// safe side, if we are missing any kingpin machinery details...
		if xpCertsDir != "" {
			*certsDir = xpCertsDir
		}
	}

	// The scheme must be fully populated before ctrl.NewManager runs: the CRD
	// cache transform below resolves its ByObject key's GVK when the manager is
	// built. Only the core type the provider reads (Secret, for credentials) is
	// registered instead of the whole client-go scheme, so nothing starts
	// informers for core types the provider never needs.
	scheme := runtime.NewScheme()
	scheme.AddKnownTypes(corev1.SchemeGroupVersion, &corev1.Secret{}, &corev1.SecretList{})
	metav1.AddToGroupVersion(scheme, corev1.SchemeGroupVersion)
	kingpin.FatalIfError(apisCluster.AddToScheme(scheme), "Cannot add cluster scoped Keycloak APIs to scheme")
	kingpin.FatalIfError(apisNamespaced.AddToScheme(scheme), "Cannot add namespace scoped Keycloak APIs to scheme")
	kingpin.FatalIfError(resolverapis.BuildScheme(apisCluster.AddToSchemes), "Cannot register cluster scoped APIs with the API resolver's runtime scheme")
	kingpin.FatalIfError(resolverapis.BuildScheme(apisNamespaced.AddToSchemes), "Cannot register namespace scoped APIs with the API resolver's runtime scheme")
	kingpin.FatalIfError(apiextensionsv1.AddToScheme(scheme), "Cannot add api-extensions APIs to scheme")
	kingpin.FatalIfError(authv1.AddToScheme(scheme), "Cannot add authorization APIs to scheme")

	// Without the Secret cache, the first Secret read no longer starts an
	// informer holding every Secret of the cluster in memory.
	var clientOpts client.Options
	if !*enableSecretCache {
		clientOpts = client.Options{
			Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}},
		}
	}

	// LimitRESTConfig raises the client-go rate limits (QPS 5, burst 10 by
	// default), which cannot serve the initial list/watch storm of the
	// informers for all managed resource kinds within the cache sync timeout.
	mgr, err := ctrl.NewManager(ratelimiter.LimitRESTConfig(cfg, *maxReconcileRate), ctrl.Options{
		// Persist resolved references with JSON merge patches instead of
		// server-side apply, which prunes spec fields resolved in earlier
		// reconciles (see internal/clients/refpatch).
		Scheme:           scheme,
		NewClient:        refpatch.NewClientFunc(externalname.NewClient),
		Client:           clientOpts,
		LeaderElection:   *leaderElection,
		LeaderElectionID: "crossplane-leader-election-provider-keycloak",
		Cache: cache.Options{
			SyncPeriod:       syncPeriod,
			DefaultTransform: cache.TransformStripManagedFields(),
			// The SafeStart CRD gate only needs the GVK and the Established
			// condition of the cached CRDs, so their OpenAPI schemas are dropped.
			// Never Update() a CRD read from this cache: it would persist the
			// stripped object.
			ByObject: map[client.Object]cache.ByObject{
				&apiextensionsv1.CustomResourceDefinition{}: {
					Transform: customresourcesgate.TransformStripCRDSchema,
				},
			},
		},
		PprofBindAddress: *pprofBindAddress,
		Controller: ctrlconfig.Controller{
			CacheSyncTimeout: *cacheSyncTimeout,
		},
		Metrics: metricsserver.Options{
			BindAddress: *metricsBindAddress,
		},
		WebhookServer: webhook.NewServer(
			webhook.Options{
				CertDir: *certsDir,
				Port:    *webhookPort,
			}),
		LeaderElectionResourceLock: resourcelock.LeasesResourceLock,
		LeaseDuration:              func() *time.Duration { d := 60 * time.Second; return &d }(),
		RenewDeadline:              func() *time.Duration { d := 50 * time.Second; return &d }(),
	})
	kingpin.FatalIfError(err, "Cannot create controller manager")

	metricRecorder := managed.NewMRMetricRecorder()
	stateMetrics := statemetrics.NewMRStateMetrics()

	metrics.Registry.MustRegister(metricRecorder)
	metrics.Registry.MustRegister(stateMetrics)

	providerCluster, err := config.GetProvider(false)
	kingpin.FatalIfError(err, "Cannot initialize the cluster provider configuration")
	providerNamespaced, err := config.GetProviderNamespaced(false)
	kingpin.FatalIfError(err, "Cannot initialize the namespaced provider configuration")
	featureFlags := &feature.Flags{}
	// Both scopes share one limiter and one operation store:
	// --max-reconcile-rate is the rate of the whole provider.
	globalRateLimiter := ratelimiter.NewGlobal(*maxReconcileRate)
	setupFn := clients.TerraformSetupBuilder(*keycloakClientPoolSize)
	otStore := tjcontroller.NewOperationStore(log)
	optsCluster := tjcontroller.Options{
		Options: xpcontroller.Options{
			Logger:                  log,
			GlobalRateLimiter:       globalRateLimiter,
			PollInterval:            *pollInterval,
			MaxConcurrentReconciles: *maxConcurrentReconciles,
			Features:                featureFlags,
			MetricOptions: &xpcontroller.MetricOptions{
				PollStateMetricInterval: *pollStateMetricInterval,
				MRMetrics:               metricRecorder,
				MRStateMetrics:          stateMetrics,
			},
		},
		Provider:              providerCluster,
		SetupFn:               setupFn,
		PollJitter:            pollJitter,
		OperationTrackerStore: otStore,
	}
	optsNamespaced := tjcontroller.Options{
		Options: xpcontroller.Options{
			Logger:                  log,
			GlobalRateLimiter:       globalRateLimiter,
			PollInterval:            *pollInterval,
			MaxConcurrentReconciles: *maxConcurrentReconciles,
			Features:                featureFlags,
			MetricOptions: &xpcontroller.MetricOptions{
				PollStateMetricInterval: *pollStateMetricInterval,
				MRMetrics:               metricRecorder,
				MRStateMetrics:          stateMetrics,
			},
		},
		Provider:              providerNamespaced,
		SetupFn:               setupFn,
		PollJitter:            pollJitter,
		OperationTrackerStore: otStore,
	}

	if *enableManagementPolicies {
		optsCluster.Features.Enable(features.EnableBetaManagementPolicies)
		optsNamespaced.Features.Enable(features.EnableBetaManagementPolicies)
		log.Info("Beta feature enabled", "flag", features.EnableBetaManagementPolicies)
	}

	// The managed resource controllers are set up through a wrapper that keeps
	// a single failing controller (e.g. an informer that cannot list its kind)
	// from tearing down the manager and the conversion webhook it serves.
	cmgr := resilience.WrapManager(mgr, log)
	canSafeStart, err := canWatchCRD(mgr)
	kingpin.FatalIfError(err, "SafeStart precheck failed")
	if canSafeStart {
		crdGate := new(gate.Gate[schema.GroupVersionKind])
		optsCluster.Gate = crdGate
		optsNamespaced.Gate = crdGate
		// Groups only filters which CRDs the gate reconciles; the informer
		// still watches every CRD of the cluster.
		gateOpts := optsNamespaced.Options
		gateOpts.Groups = providerGroups(scheme, providerCluster.RootGroup, providerNamespaced.RootGroup)
		kingpin.FatalIfError(customresourcesgate.Setup(mgr, gateOpts), "Cannot setup CRD gate")
		kingpin.FatalIfError(controllerCluster.SetupGated(cmgr, optsCluster), "Cannot setup Keycloak controllers")
		kingpin.FatalIfError(controllerNamespaced.SetupGated(cmgr, optsNamespaced), "Cannot setup Keycloak controllers")
	} else {
		log.Info("Provider has missing RBAC permissions for watching CRDs, controller SafeStart capability will be disabled")
		kingpin.FatalIfError(controllerCluster.Setup(cmgr, optsCluster), "Cannot setup Keycloak controllers")
		kingpin.FatalIfError(controllerNamespaced.Setup(cmgr, optsNamespaced), "Cannot setup Keycloak controllers")
	}

	// The CRD conversion webhooks are served by every replica, not only by the
	// leader, so they are registered independently of the controllers. They are
	// only registered when Crossplane supplied the TLS server certificates.
	if *certsDir != "" {
		kingpin.FatalIfError(controllerCluster.SetupWebhookWithManager(mgr), "Cannot setup Keycloak cluster-scoped conversion webhooks")
		kingpin.FatalIfError(controllerNamespaced.SetupWebhookWithManager(mgr), "Cannot setup Keycloak namespaced conversion webhooks")
	} else {
		log.Info("No TLS certificates directory configured, CRD conversion webhooks are disabled")
	}

	kingpin.FatalIfError(conversion.RegisterConversions(optsCluster.Provider, optsNamespaced.Provider, mgr.GetScheme()), "Cannot initialize the webhook conversion registry")
	kingpin.FatalIfError(mgr.Add(sessionCleanupRunnable{}), "Cannot register session cleanup runnable")
	kingpin.FatalIfError(mgr.Start(ctrl.SetupSignalHandler()), "Cannot start controller manager")
}

// providerGroups returns the API groups registered in s that are a root group
// or one of its sub-groups, so the CRD gate ignores unrelated CRDs.
func providerGroups(s *runtime.Scheme, roots ...string) []string {
	set := map[string]struct{}{}
	for gvk := range s.AllKnownTypes() {
		for _, root := range roots {
			if gvk.Group == root || strings.HasSuffix(gvk.Group, "."+root) {
				set[gvk.Group] = struct{}{}
			}
		}
	}
	return slices.Sorted(maps.Keys(set))
}

func canWatchCRD(mgr manager.Manager) (bool, error) {
	ctx := context.Background()
	verbs := []string{"get", "list", "watch"}
	for _, verb := range verbs {
		sar := &authv1.SelfSubjectAccessReview{
			Spec: authv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authv1.ResourceAttributes{
					Group:    "apiextensions.k8s.io",
					Resource: "customresourcedefinitions",
					Verb:     verb,
				},
			},
		}
		if err := mgr.GetClient().Create(ctx, sar); err != nil {
			return false, errors.Wrapf(err, "unable to perform RBAC check for verb %s on CustomResourceDefinitions", verbs)
		}
		if !sar.Status.Allowed {
			return false, nil
		}
	}
	return true, nil
}

// sessionCleanupRunnable implements manager.Runnable. It waits for the
// manager context to be cancelled (i.e. graceful shutdown) and then
// logs out all cached Keycloak sessions so that password-grant sessions
// don't linger on the Keycloak server until they expire.
type sessionCleanupRunnable struct{}

func (sessionCleanupRunnable) Start(ctx context.Context) error {
	<-ctx.Done()
	// Use a fresh context because the manager context is already cancelled.
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clients.CleanupSessions(cleanupCtx)      //nolint:contextcheck // ctx is already cancelled; cleanupCtx is intentionally a fresh context
	lookup.CleanupLookupSessions(cleanupCtx) //nolint:contextcheck // ctx is already cancelled; cleanupCtx is intentionally a fresh context
	return nil
}
