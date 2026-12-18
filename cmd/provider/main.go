package main

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/alecthomas/kingpin/v2"
	changelogsv1alpha1 "github.com/crossplane/crossplane-runtime/v2/apis/changelogs/proto/v1alpha1"
	xpcontroller "github.com/crossplane/crossplane-runtime/v2/pkg/controller"
	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/gate"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/ratelimiter"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/customresourcesgate"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/statemetrics"
	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
	tjcontroller "github.com/crossplane/upjet/v2/pkg/controller"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	apisCluster "github.com/GetBusbar/busbar-iac-crossplane/apis/cluster"
	apisNamespaced "github.com/GetBusbar/busbar-iac-crossplane/apis/namespaced"
	"github.com/GetBusbar/busbar-iac-crossplane/config"
	"github.com/GetBusbar/busbar-iac-crossplane/internal/clients"
	controllerCluster "github.com/GetBusbar/busbar-iac-crossplane/internal/controller/cluster"
	controllerNamespaced "github.com/GetBusbar/busbar-iac-crossplane/internal/controller/namespaced"
	"github.com/GetBusbar/busbar-iac-crossplane/internal/features"
	"github.com/GetBusbar/busbar-iac-crossplane/internal/version"
)

const (
	webhookTLSCertDirEnvVar = "WEBHOOK_TLS_CERT_DIR"
	tlsServerCertDirEnvVar  = "TLS_SERVER_CERTS_DIR"
	certsDirEnvVar          = "CERTS_DIR"
	tlsServerCertDir        = "/tls/server"
	gracefulShutdownTimeout = 90 * time.Second
)

func setGracefulShutdown(options *ctrl.Options) {
	// Leave time for connection Secret publication and unpublished key revocation.
	options.GracefulShutdownTimeout = ptr.To(gracefulShutdownTimeout)
}

func main() {
	kingpin.FatalIfError(run(ctrl.SetupSignalHandler(), os.Args[1:], ctrl.GetConfig, metrics.Registry), "")
}

// run starts the provider with the given command-line arguments and blocks
// until ctx is done. The API server configuration and the metrics registry are
// parameters so that the start-up path can be exercised without a cluster.
func run(ctx context.Context, args []string, getConfig func() (*rest.Config, error), registry prometheus.Registerer) error {
	return runWithGate(ctx, args, getConfig, registry, new(gate.Gate[schema.GroupVersionKind]))
}

func runWithGate(ctx context.Context, args []string, getConfig func() (*rest.Config, error), registry prometheus.Registerer, crdGate xpcontroller.Gate) error {
	var (
		app                     = kingpin.New(filepath.Base(os.Args[0]), "Terraform based Crossplane provider for busbar").DefaultEnvars()
		debug                   = app.Flag("debug", "Run with debug logging.").Short('d').Bool()
		syncPeriod              = app.Flag("sync", "Controller manager sync period such as 300ms, 1.5h, or 2h45m").Short('s').Default("1h").Duration()
		pollInterval            = app.Flag("poll", "Poll interval controls how often an individual resource should be checked for drift.").Default("10m").Duration()
		pollStateMetricInterval = app.Flag("poll-state-metric", "State metric recording interval").Default("5s").Duration()
		leaderElection          = app.Flag("leader-election", "Use leader election for the controller manager.").Short('l').Default("false").OverrideDefaultFromEnvar("LEADER_ELECTION").Bool()
		maxReconcileRate        = app.Flag("max-reconcile-rate", "The global maximum rate per second at which resources may be checked for drift from the desired state.").Default("10").Int()

		webhookPort          = app.Flag("webhook-port", "The port the webhook listens on").Default("9443").Envar("WEBHOOK_PORT").Int()
		metricsBindAddress   = app.Flag("metrics-bind-address", "The address the metrics server listens on").Default(":8080").Envar("METRICS_BIND_ADDRESS").String()
		changelogsSocketPath = app.Flag("changelogs-socket-path", "Path for changelogs socket (if enabled)").Default("/var/run/changelogs/changelogs.sock").Envar("CHANGELOGS_SOCKET_PATH").String()

		terraformVersion = app.Flag("terraform-version", "Terraform version.").Required().Envar("TERRAFORM_VERSION").String()
		providerSource   = app.Flag("terraform-provider-source", "Terraform provider source.").Required().Envar("TERRAFORM_PROVIDER_SOURCE").String()
		providerVersion  = app.Flag("terraform-provider-version", "Terraform provider version.").Required().Envar("TERRAFORM_PROVIDER_VERSION").String()

		enableManagementPolicies = app.Flag("enable-management-policies", "Enable support for Management Policies.").Default("true").Envar("ENABLE_MANAGEMENT_POLICIES").Bool()
		enableChangeLogs         = app.Flag("enable-changelogs", "Enable support for capturing change logs during reconciliation.").Default("false").Envar("ENABLE_CHANGE_LOGS").Bool()

		certsDirSet = false
		// we record whether the command-line option "--certs-dir" was supplied
		// in the registered PreAction for the flag.
		certsDir = app.Flag("certs-dir", "The directory that contains the server key and certificate.").Default(tlsServerCertDir).Envar(certsDirEnvVar).PreAction(func(_ *kingpin.ParseContext) error {
			certsDirSet = true
			return nil
		}).String()
	)

	if _, err := app.Parse(args); err != nil {
		return err
	}
	if err := validateMetricInterval(*pollStateMetricInterval); err != nil {
		return errors.Wrap(err, "Invalid command-line options")
	}
	if err := validateMaxReconcileRate(*maxReconcileRate); err != nil {
		return errors.Wrap(err, "Invalid command-line options")
	}

	zl := zap.New(zap.UseDevMode(*debug))
	log := logging.NewLogrLogger(zl.WithName("provider-busbar"))
	if *debug {
		// The controller-runtime runs with a no-op logger by default. It is
		// *very* verbose even at info level, so we only provide it a real
		// logger when we're running in debug mode.
		ctrl.SetLogger(zl)
	}

	log.Debug("Starting", "sync-period", syncPeriod.String(), "poll-interval", pollInterval.String(), "max-reconcile-rate", *maxReconcileRate)

	cfg, err := getConfig()
	if err != nil {
		return errors.Wrap(err, "Cannot get API server rest config")
	}

	// Get the TLS certs directory from the environment variables set by
	// Crossplane if they're available.
	// In older XP versions we used WEBHOOK_TLS_CERT_DIR, in newer versions
	// we use TLS_SERVER_CERTS_DIR. If an explicit certs dir is not supplied
	// via the command-line options, then these environment variables are used
	// instead.
	if !certsDirSet {
		*certsDir = crossplaneCertsDir(*certsDir, os.Getenv)
	}

	mgr, err := newProviderManager(cfg, &ctrl.Options{
		LeaderElection:   *leaderElection,
		LeaderElectionID: "crossplane-leader-election-provider-busbar",
		Cache: cache.Options{
			SyncPeriod: syncPeriod,
		},
		// Reservation and publishing both need current Secret ownership.
		Client: client.Options{
			Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}},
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
		LeaseDuration:              ptr.To(60 * time.Second),
		RenewDeadline:              ptr.To(50 * time.Second),
	})
	if err != nil {
		return err
	}
	return startProvider(ctx, mgr, registry, log, crdGate, &providerOptions{
		metricsBindAddress:       *metricsBindAddress,
		pollStateMetricInterval:  *pollStateMetricInterval,
		maxReconcileRate:         *maxReconcileRate,
		pollInterval:             *pollInterval,
		terraformVersion:         *terraformVersion,
		providerSource:           *providerSource,
		providerVersion:          *providerVersion,
		startWebhooks:            *certsDir != "",
		enableManagementPolicies: *enableManagementPolicies,
		enableChangeLogs:         *enableChangeLogs,
		changelogsSocketPath:     *changelogsSocketPath,
	})
}

func newProviderManager(cfg *rest.Config, options *ctrl.Options) (manager.Manager, error) {
	setGracefulShutdown(options)
	mgr, err := ctrl.NewManager(cfg, *options)
	if err != nil {
		return nil, errors.Wrap(err, "Cannot create controller manager")
	}
	if err := apisCluster.AddToScheme(mgr.GetScheme()); err != nil {
		return nil, errors.Wrap(err, "Cannot add cluster-scoped busbar APIs to scheme")
	}
	if err := apisNamespaced.AddToScheme(mgr.GetScheme()); err != nil {
		return nil, errors.Wrap(err, "Cannot add namespaced busbar APIs to scheme")
	}
	if err := apiextensionsv1.AddToScheme(mgr.GetScheme()); err != nil {
		return nil, errors.Wrap(err, "Cannot add api-extensions APIs to scheme")
	}

	return mgr, nil
}

type providerOptions struct {
	metricsBindAddress       string
	pollStateMetricInterval  time.Duration
	maxReconcileRate         int
	pollInterval             time.Duration
	terraformVersion         string
	providerSource           string
	providerVersion          string
	startWebhooks            bool
	enableManagementPolicies bool
	enableChangeLogs         bool
	changelogsSocketPath     string
}

func startProvider(ctx context.Context, mgr manager.Manager, registry prometheus.Registerer, log logging.Logger, crdGate xpcontroller.Gate, options *providerOptions) error {
	metricRecorder := managed.NewMRMetricRecorder()
	stateMetrics := statemetrics.NewMRStateMetrics()

	if err := registry.Register(metricRecorder); err != nil {
		return errors.Wrap(err, "Cannot register managed resource metrics")
	}
	if err := registry.Register(stateMetrics); err != nil {
		return errors.Wrap(err, "Cannot register managed resource state metrics")
	}

	metricOptions := recorderOptions(options.metricsBindAddress, options.pollStateMetricInterval, metricRecorder, stateMetrics)

	// --max-reconcile-rate is a process-wide cap, so both scopes share one limiter.
	globalRateLimiter := ratelimiter.NewGlobal(options.maxReconcileRate)

	proxyCtx, stopProxy := newProxyContext(ctx)
	defer stopProxy()
	proxy, waitProxy, err := clients.StartManagedEgressProxy(proxyCtx, os.Getenv(clients.AllowedEndpointHostsEnv), log.WithValues("component", "egress-proxy"))
	if err != nil {
		return errors.Wrap(err, "Cannot start namespaced egress proxy")
	}
	if err := mgr.Add(manager.RunnableFunc(waitProxy)); err != nil {
		return errors.Wrap(err, "Cannot supervise namespaced egress proxy")
	}
	setupFn := clients.TerraformSetupBuilder(options.terraformVersion, options.providerSource, options.providerVersion, mgr.GetAPIReader(), proxy, options.enableManagementPolicies)
	newOptions := func(provider *ujconfig.Provider) tjcontroller.Options {
		flags := &feature.Flags{}
		return tjcontroller.Options{
			Options: xpcontroller.Options{
				Logger:                  log,
				GlobalRateLimiter:       globalRateLimiter,
				PollInterval:            options.pollInterval,
				MaxConcurrentReconciles: options.maxReconcileRate,
				Features:                flags,
				MetricOptions:           metricOptions,
			},
			Provider:      provider,
			SetupFn:       setupFn,
			StartWebhooks: options.startWebhooks,
		}
	}
	clusterOpts := newOptions(config.GetProvider())
	namespacedOpts := newOptions(config.GetProviderNamespaced())

	if options.enableManagementPolicies {
		clusterOpts.Features.Enable(features.EnableBetaManagementPolicies)
		namespacedOpts.Features.Enable(features.EnableBetaManagementPolicies)
		log.Info("Beta feature enabled", "flag", features.EnableBetaManagementPolicies)
	}

	if options.enableChangeLogs {
		clusterOpts.Features.Enable(feature.EnableAlphaChangeLogs)
		namespacedOpts.Features.Enable(feature.EnableAlphaChangeLogs)
		log.Info("Alpha feature enabled", "flag", feature.EnableAlphaChangeLogs)

		conn, err := grpc.NewClient("unix://"+options.changelogsSocketPath, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return errors.Wrapf(err, "failed to create change logs client connection at %s", options.changelogsSocketPath)
		}
		defer conn.Close() //nolint:errcheck // nothing to report once the provider is stopping

		clo := xpcontroller.ChangeLogOptions{
			ChangeLogger: managed.NewGRPCChangeLogger(
				changelogsv1alpha1.NewChangeLogServiceClient(conn),
				managed.WithProviderVersion("provider-busbar:"+version.Version)),
		}
		clusterOpts.ChangeLogOptions = &clo
		namespacedOpts.ChangeLogOptions = &clo
	}

	if err := setupProviderControllers(ctx, mgr, log, crdGate, &clusterOpts, &namespacedOpts); err != nil {
		return err
	}
	return errors.Wrap(mgr.Start(ctx), "Cannot start controller manager")
}

func setupProviderControllers(ctx context.Context, mgr manager.Manager, log logging.Logger, crdGate xpcontroller.Gate, clusterOpts, namespacedOpts *tjcontroller.Options) error {
	canSafeStart, err := canWatchCRD(ctx, mgr)
	if err != nil {
		return errors.Wrap(err, "SafeStart precheck failed")
	}
	if canSafeStart {
		clusterOpts.Gate = crdGate
		namespacedOpts.Gate = crdGate
		if err := customresourcesgate.Setup(mgr, xpcontroller.Options{
			Logger:                  log,
			Gate:                    crdGate,
			MaxConcurrentReconciles: 1,
		}); err != nil {
			return errors.Wrap(err, "Cannot setup CRD gate")
		}
		if err := controllerCluster.SetupGated(mgr, *clusterOpts); err != nil {
			return errors.Wrap(err, "Cannot setup cluster-scoped busbar controllers")
		}
		if err := controllerNamespaced.SetupGated(mgr, *namespacedOpts); err != nil {
			return errors.Wrap(err, "Cannot setup namespaced busbar controllers")
		}
	} else {
		log.Info("Provider has missing RBAC permissions for watching CRDs, controller SafeStart capability will be disabled")
		if err := controllerCluster.Setup(mgr, *clusterOpts); err != nil {
			return errors.Wrap(err, "Cannot setup cluster-scoped busbar controllers")
		}
		if err := controllerNamespaced.Setup(mgr, *namespacedOpts); err != nil {
			return errors.Wrap(err, "Cannot setup namespaced busbar controllers")
		}
	}

	return nil
}

func canWatchCRD(ctx context.Context, mgr manager.Manager) (bool, error) {
	if err := authv1.AddToScheme(mgr.GetScheme()); err != nil {
		return false, err
	}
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
			return false, errors.Wrapf(err, "unable to perform RBAC check for verb %s on CustomResourceDefinitions", verb)
		}
		if !sar.Status.Allowed {
			return false, nil
		}
	}
	return true, nil
}

func newProxyContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(context.WithoutCancel(ctx))
}
