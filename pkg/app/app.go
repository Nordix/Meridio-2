/*
Copyright (c) 2026 OpenInfra Foundation Europe. All rights reserved.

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

// Package app provides the entry point for running the Meridio-2 controller manager
// with optional additional controllers. Downstream consumers can embed Meridio-2's
// controllers in their own binary by calling NewCommand() with additional ControllerSetup
// functions.
//
// Usage:
//
//	cmd := app.NewCommand(mycontroller.Setup)
//	if err := cmd.Execute(); err != nil {
//	    os.Exit(1)
//	}
package app

import (
	"context"
	"crypto/tls"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	ctrlzap "sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	meridio2v1alpha1 "github.com/nordix/meridio-2/api/v1alpha1"
	"github.com/nordix/meridio-2/internal/common/config"
	"github.com/nordix/meridio-2/internal/common/httpsec"
	"github.com/nordix/meridio-2/internal/common/log"
	commonmetrics "github.com/nordix/meridio-2/internal/common/metrics"
	"github.com/nordix/meridio-2/internal/common/prerequisites"
	"github.com/nordix/meridio-2/internal/controller/distributiongroup"
	"github.com/nordix/meridio-2/internal/controller/endpointnetworkconfiguration"
	"github.com/nordix/meridio-2/internal/controller/gateway"
	cmmetrics "github.com/nordix/meridio-2/internal/metrics/controllermanager"
	webhookv1alpha1 "github.com/nordix/meridio-2/internal/webhook/v1alpha1"
)

// ControllerSetup registers an additional controller with the manager.
// It is called after built-in controllers are registered and before the
// manager is started. The manager's scheme can be extended via mgr.GetScheme().
type ControllerSetup func(mgr ctrl.Manager, cfg Config) error

// Config exposes resolved controller-manager configuration to additional controllers.
// Values reflect the final precedence: CLI flags > environment variables > defaults.
type Config struct {
	Namespace      string
	ControllerName string
}

// NewCommand creates a Cobra command that runs the Meridio-2 controller manager
// with the same flags and environment variable bindings as the default binary.
// Additional controllers are registered after built-in ones.
//
// Downstream consumers use this to embed Meridio-2's controllers in their own binary:
//
//	func main() {
//	    cmd := app.NewCommand(mycontroller.SetupWithManager)
//	    if err := cmd.Execute(); err != nil {
//	        os.Exit(1)
//	    }
//	}
func NewCommand(additional ...ControllerSetup) *cobra.Command {
	cfg := &config.ManagerConfig{}

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the controller manager",
		Long:  "Start the controller manager to reconcile Gateway API resources",
		PreRunE: func(cmd *cobra.Command, args []string) error {
			cfg.BindEnv(cmd.Flags())

			// Parse initial log level
			initialLevel, err := log.ParseLevel(cfg.LogLevel)
			if err != nil {
				return fmt.Errorf("invalid --log-level: %w", err)
			}

			// Create atomic level for dynamic changes
			atomicLevel := zap.NewAtomicLevelAt(initialLevel)

			// Setup logger with atomic level
			zapOpts := ctrlzap.Options{
				Development: initialLevel == zapcore.DebugLevel,
				Level:       atomicLevel,
			}
			ctrl.SetLogger(ctrlzap.New(ctrlzap.UseFlagOptions(&zapOpts)))

			// Start dynamic log level server (non-blocking, non-fatal)
			log.StartDynamicLevelServer(cmd.Context(), cfg.LogLevelAPI, atomicLevel, ctrl.Log)

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			// Flags are parsed before RunE runs, so any error from here on is a
			// runtime failure: print only the error, not the usage text.
			cmd.SilenceUsage = true
			return run(cfg, additional...)
		},
	}

	cfg.AddFlags(cmd.Flags())

	return cmd
}

// run creates the Meridio-2 controller manager, registers built-in controllers
// and webhooks, applies additional controller setups, and starts the manager.
func run(cfg *config.ManagerConfig, additional ...ControllerSetup) error {
	setupLog := ctrl.Log.WithName("setup")
	setupLog.Info("starting controller-manager", "config", cfg)

	// Validate everything that does not require talking to the API server first,
	// so a bad configuration is reported before any cluster contact.
	if err := validate(cfg); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	// Build the tuned REST config once: the prerequisite checks and the manager
	// must talk to the API server with the same client settings.
	restCfg, err := cfg.RESTConfig()
	if err != nil {
		return err
	}

	if err := checkClusterPrerequisites(restCfg); err != nil {
		return err
	}

	if err := waitForCerts(cfg); err != nil {
		return err
	}

	mgr, err := setupManager(cfg, restCfg)
	if err != nil {
		return fmt.Errorf("setup manager: %w", err)
	}

	if err := registerBuiltinControllers(mgr, cfg); err != nil {
		return fmt.Errorf("register controllers: %w", err)
	}

	if err := registerMetricsCollectors(mgr, cfg); err != nil {
		return fmt.Errorf("register metrics collectors: %w", err)
	}

	appCfg := Config{
		Namespace:      cfg.Namespace,
		ControllerName: cfg.ControllerName,
	}
	for i, setup := range additional {
		if err := setup(mgr, appCfg); err != nil {
			return fmt.Errorf("additional controller [%d]: %w", i, err)
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("healthz: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("readyz: %w", err)
	}

	setupLog.Info("starting manager", "namespace", cfg.Namespace, "controllerName", cfg.ControllerName)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		return fmt.Errorf("manager exited: %w", err)
	}

	return nil
}

// validate checks configuration preconditions that do not require API server
// access.
func validate(cfg *config.ManagerConfig) error {
	if err := validateConfig(cfg); err != nil {
		return err
	}

	if err := validatePodCacheLabel(cfg.PodCacheLabel); err != nil {
		return err
	}

	if err := prerequisites.CheckFile(cfg.TemplatePath, gateway.LBDeploymentTemplateFile); err != nil {
		return fmt.Errorf("LB deployment template not found: %w", err)
	}

	return nil
}

// checkClusterPrerequisites verifies preconditions that require API server
// access, using the same tuned client settings as the manager.
func checkClusterPrerequisites(restCfg *rest.Config) error {
	if err := prerequisites.CheckGatewayAPI(restCfg); err != nil {
		return fmt.Errorf("gateway API CRDs not found: %w\n\n"+
			"Install for example with:\n"+
			"  kubectl apply -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.5.0/standard-install.yaml",
			err)
	}

	return nil
}

// validateConfig checks configuration values that don't require infrastructure access.
func validateConfig(cfg *config.ManagerConfig) error {
	if cfg.CertWaitTimeout > time.Minute {
		return fmt.Errorf("cert-wait-timeout cannot exceed 1 minute (got %s)", cfg.CertWaitTimeout)
	}
	if err := commonmetrics.ValidatePrefix(cfg.MetricsPrefix); err != nil {
		return fmt.Errorf("metrics-prefix: %w", err)
	}
	if err := cfg.ValidateKubeAPI(); err != nil {
		return fmt.Errorf("kube API tuning: %w", err)
	}
	return nil
}

// validatePodCacheLabel checks the pod-cache-label format.
func validatePodCacheLabel(label string) error {
	if label == "" {
		return nil
	}
	k, v, ok := strings.Cut(label, "=")
	if !ok || k == "" || v == "" || strings.Contains(v, "=") {
		return fmt.Errorf("pod-cache-label must be in key=value format, got %q", label)
	}
	return nil
}

// waitForCerts waits for certificate files if configured.
func waitForCerts(cfg *config.ManagerConfig) error {
	if cfg.CertWaitTimeout <= 0 {
		return nil
	}

	certFiles := (&prerequisites.CertWaitConfig{
		EnableWebhooks:  cfg.EnableWebhooks,
		WebhookCertPath: cfg.WebhookCertPath,
		WebhookCertName: cfg.WebhookCertName,
		WebhookCertKey:  cfg.WebhookCertKey,
		MetricsAddr:     cfg.MetricsAddr,
		SecureMetrics:   cfg.SecureMetrics,
		MetricsCertPath: cfg.MetricsCertPath,
		MetricsCertName: cfg.MetricsCertName,
		MetricsCertKey:  cfg.MetricsCertKey,
	}).CertFiles()

	if len(certFiles) == 0 {
		return nil
	}

	setupLog := ctrl.Log.WithName("setup")
	setupLog.Info("waiting for certificate files", "files", certFiles, "timeout", cfg.CertWaitTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), cfg.CertWaitTimeout)
	defer cancel()
	if err := prerequisites.WaitForCerts(ctx, certFiles); err != nil {
		return fmt.Errorf("certificate wait failed: %w", err)
	}
	setupLog.Info("all certificate files are available")
	return nil
}

// setupManager creates a configured ctrl.Manager.
func setupManager(cfg *config.ManagerConfig, restCfg *rest.Config) (ctrl.Manager, error) {
	scheme := runtime.NewScheme()
	setupLog := ctrl.Log.WithName("setup")

	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(meridio2v1alpha1.AddToScheme(scheme))
	utilruntime.Must(gatewayapiv1.Install(scheme))

	var tlsOpts []func(*tls.Config)
	if !cfg.EnableHTTP2 {
		tlsOpts = append(tlsOpts, func(c *tls.Config) {
			c.NextProtos = []string{"http/1.1"}
		})
	}

	webhookServerOptions := webhook.Options{
		Port:    cfg.WebhookPort,
		TLSOpts: tlsOpts,
	}
	if cfg.WebhookCertPath != "" {
		webhookServerOptions.CertDir = cfg.WebhookCertPath
		webhookServerOptions.CertName = cfg.WebhookCertName
		webhookServerOptions.KeyName = cfg.WebhookCertKey
	}

	metricsServerOptions := metricsserver.Options{
		BindAddress:   cfg.MetricsAddr,
		SecureServing: cfg.SecureMetrics,
		TLSOpts:       tlsOpts,
	}
	if cfg.SecureMetrics {
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
		if cfg.MetricsCertPath != "" {
			metricsServerOptions.CertDir = cfg.MetricsCertPath
			metricsServerOptions.CertName = cfg.MetricsCertName
			metricsServerOptions.KeyName = cfg.MetricsCertKey
		}
	}

	// Configure cache
	cacheOptions := cache.Options{}
	if cfg.Namespace != "" {
		cacheOptions.DefaultNamespaces = map[string]cache.Config{
			cfg.Namespace: {},
		}
		cacheOptions.ByObject = map[client.Object]cache.ByObject{
			&gatewayapiv1.GatewayClass{}: {},
		}
	}

	// Apply pod cache label filter (already validated)
	if cfg.PodCacheLabel != "" {
		k, v, _ := strings.Cut(cfg.PodCacheLabel, "=")
		if cacheOptions.ByObject == nil {
			cacheOptions.ByObject = map[client.Object]cache.ByObject{}
		}
		cacheOptions.ByObject[&corev1.Pod{}] = cache.ByObject{
			Label: labels.SelectorFromSet(labels.Set{k: v}),
		}
	}

	setupLog.Info("Kubernetes API client tuning",
		"cacheSyncTimeout", cfg.CacheSyncTimeout,
		"clientRateLimiting", cfg.RateLimitingEnabled(),
		"qps", restCfg.QPS, "burst", restCfg.Burst)

	return ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                        scheme,
		Cache:                         cacheOptions,
		Metrics:                       metricsServerOptions,
		WebhookServer:                 webhook.NewServer(webhookServerOptions),
		HealthProbeBindAddress:        cfg.ProbeAddr,
		PprofBindAddress:              httpsec.ResolvePprofBindAddress(cfg.PprofBindAddress, setupLog),
		LeaderElection:                cfg.EnableLeaderElection,
		LeaderElectionID:              "e9d059a3.nordix.org",
		LeaseDuration:                 &cfg.LeaseDuration,
		RenewDeadline:                 &cfg.RenewDeadline,
		RetryPeriod:                   &cfg.RetryPeriod,
		LeaderElectionReleaseOnCancel: cfg.LeaderElectionReleaseOnCancel,
		// Manager-wide default for every controller registered below. Controllers
		// that do not set their own CacheSyncTimeout inherit this value.
		Controller: ctrlconfig.Controller{
			CacheSyncTimeout: cfg.CacheSyncTimeout,
		},
	})
}

// registerBuiltinControllers registers Gateway, DistributionGroup, ENC controllers and webhooks.
func registerBuiltinControllers(mgr ctrl.Manager, cfg *config.ManagerConfig) error {
	if cfg.EnableWebhooks {
		if err := webhookv1alpha1.SetupL34RouteWebhookWithManager(mgr); err != nil {
			return fmt.Errorf("webhook L34Route: %w", err)
		}
	}

	var podCacheLabelKey, podCacheLabelValue string
	if cfg.PodCacheLabel != "" {
		podCacheLabelKey, podCacheLabelValue, _ = strings.Cut(cfg.PodCacheLabel, "=")
	}

	if err := (&gateway.GatewayReconciler{
		Client:             mgr.GetClient(),
		Scheme:             mgr.GetScheme(),
		ControllerName:     cfg.ControllerName,
		Namespace:          cfg.Namespace,
		TemplatePath:       cfg.TemplatePath,
		LBServiceAccount:   cfg.LBServiceAccount,
		PodCacheLabelKey:   podCacheLabelKey,
		PodCacheLabelValue: podCacheLabelValue,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("controller Gateway: %w", err)
	}

	if err := (&distributiongroup.DistributionGroupReconciler{
		Client:               mgr.GetClient(),
		Scheme:               mgr.GetScheme(),
		ControllerName:       cfg.ControllerName,
		Namespace:            cfg.Namespace,
		MaxEndpointsPerSlice: cfg.MaxEndpointsPerSlice,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("controller DistributionGroup: %w", err)
	}

	if err := (&endpointnetworkconfiguration.Reconciler{
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		ControllerName: cfg.ControllerName,
		Namespace:      cfg.Namespace,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("controller EndpointNetworkConfiguration: %w", err)
	}

	return nil
}

// registerMetricsCollectors registers the controller-manager's custom Prometheus collectors
// (see internal/metrics/controllermanager) against controller-runtime's metrics.Registry,
// when metrics are enabled (--metrics-bind-address != "0").
//
// This MUST run synchronously before mgr.Start(cfg) — not in a goroutine, not after:
// controller-runtime brings the metrics HTTP server up very early (before caches, before leader
// election), so registration deferred past mgr.Start could let a scrape hit /metrics before the
// collectors exist, returning an incomplete set with no error. This is the registration half of
// the startup-timing story CacheSyncWaiter (internal/metrics/util) handles on the scrape side.
//
// It also establishes a cross-package invariant the collectors' sync-gate relies on: every type
// a collector reads — DistributionGroup, Gateway, L34Route, LoadBalancerEndpointSlice — is
// watched by a built-in reconciler registered above, whose .For/.Owns/.Watches calls put the
// informers into the cache tracker before mgr.Start() syncs them, so the collectors' up-front
// WaitForCacheSync (which waits only on already-tracked informers) covers them. A collector
// reading an un-watched type would not hang or read stale data (its first List/Get lazily
// registers and syncs that informer, bounded by collectTimeout), but that inline sync lands
// after the gate passed — reintroducing the partial snapshot the gate intends to prevent. Such
// a collector should weigh adding a watch so its types are covered by the gate too.
func registerMetricsCollectors(mgr ctrl.Manager, cfg *config.ManagerConfig) error {
	logger := ctrl.Log.WithName("metrics")

	if !commonmetrics.Enabled(cfg.MetricsAddr) {
		logger.Info("Custom metrics collectors not registered (metrics disabled)",
			"metricsBindAddress", cfg.MetricsAddr)
		return nil
	}

	gatewayCollector := cmmetrics.NewGatewayCollector(
		mgr.GetClient(), mgr.GetCache(), cfg.MetricsCollectTimeout, cfg.Namespace, cfg.ControllerName, cfg.MetricsPrefix,
	)
	dgCollector := cmmetrics.NewDistributionGroupCollector(
		mgr.GetClient(), mgr.GetCache(), cfg.MetricsCollectTimeout, cfg.Namespace, cfg.ControllerName, cfg.MetricsPrefix,
	)

	if err := ctrlmetrics.Registry.Register(gatewayCollector); err != nil {
		return fmt.Errorf("register GatewayCollector: %w", err)
	}
	if err := ctrlmetrics.Registry.Register(dgCollector); err != nil {
		return fmt.Errorf("register DistributionGroupCollector: %w", err)
	}

	logger.Info("Registered custom metrics collectors",
		"collectors", []string{"GatewayCollector", "DistributionGroupCollector"},
		"metricsPrefix", cfg.MetricsPrefix,
		"collectTimeout", cfg.MetricsCollectTimeout)

	return nil
}
