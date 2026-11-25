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

package cmd

import (
	"crypto/tls"
	"fmt"

	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	ctrlzap "sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	meridio2v1alpha1 "github.com/nordix/meridio-2/api/v1alpha1"
	"github.com/nordix/meridio-2/internal/common/config"
	"github.com/nordix/meridio-2/internal/common/httpsec"
	"github.com/nordix/meridio-2/internal/common/log"
	commonmetrics "github.com/nordix/meridio-2/internal/common/metrics"
	"github.com/nordix/meridio-2/internal/controller/sidecar"
	sidecarmetrics "github.com/nordix/meridio-2/internal/metrics/networksidecar"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(meridio2v1alpha1.AddToScheme(scheme))
}

func NewRunCmd() *cobra.Command {
	cfg := &config.SidecarConfig{}

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the network sidecar controller",
		Long:  `Run the network sidecar controller to configure VIPs and source-based routing`,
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
			return runSidecar(cfg)
		},
	}

	cfg.AddFlags(cmd.Flags())

	return cmd
}

func runSidecar(cfg *config.SidecarConfig) error {
	setupLog.Info("Starting sidecar controller", "config", cfg)

	if cfg.PodName == "" || cfg.PodNamespace == "" || cfg.PodUID == "" {
		return fmt.Errorf("pod-name, pod-namespace and pod-uid are required")
	}

	if commonmetrics.Enabled(cfg.MetricsAddr) {
		if err := commonmetrics.ValidatePrefix(cfg.MetricsPrefix); err != nil {
			return fmt.Errorf("metrics-prefix: %w", err)
		}
	}

	var tlsOpts []func(*tls.Config)
	if !cfg.EnableHTTP2 {
		tlsOpts = append(tlsOpts, func(c *tls.Config) {
			c.NextProtos = []string{"http/1.1"}
		})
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

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:         scheme,
		LeaderElection: false,
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{
				cfg.PodNamespace: {},
			},
			ByObject: map[client.Object]cache.ByObject{
				&meridio2v1alpha1.EndpointNetworkConfiguration{}: {
					Field: fields.OneTermEqualSelector("metadata.name", cfg.PodName),
				},
			},
		},
		Metrics:                metricsServerOptions,
		HealthProbeBindAddress: cfg.ProbeAddr,
		PprofBindAddress:       httpsec.ResolvePprofBindAddress(cfg.PprofBindAddress, setupLog),
	})
	if err != nil {
		return fmt.Errorf("failed to create manager: %w", err)
	}

	// Construct the push-style config-error counter early (before controller setup) when metrics
	// are enabled, so it can be injected into the controller. When disabled it stays a nil
	// *ConfigErrors and the controller's increments are no-ops via its nil-safe Inc. Registered
	// alongside the collector below.
	var configErrors *sidecarmetrics.ConfigErrors
	if commonmetrics.Enabled(cfg.MetricsAddr) {
		configErrors = sidecarmetrics.NewConfigErrors(cfg.MetricsPrefix)
	}

	if err := (&sidecar.Controller{
		Client:       mgr.GetClient(),
		Scheme:       mgr.GetScheme(),
		PodName:      cfg.PodName,
		PodUID:       cfg.PodUID,
		MinTableID:   cfg.MinTableID,
		MaxTableID:   cfg.MaxTableID,
		ConfigErrors: configErrors, // nil when metrics disabled; Inc is nil-safe
	}).SetupWithManager(mgr, cfg); err != nil {
		return fmt.Errorf("failed to setup controller: %w", err)
	}

	// Register all custom metrics collectors together when metrics are enabled. Must run before
	// mgr.Start: controller-runtime brings the metrics HTTP server up early (before caches), so
	// registering after Start could let a scrape hit /metrics before the collector exists. The
	// collector's own sync-gate handles the cache-not-yet-synced window on the scrape side.
	if commonmetrics.Enabled(cfg.MetricsAddr) {
		if err := ctrlmetrics.Registry.Register(configErrors.Collector()); err != nil {
			return fmt.Errorf("register sidecar ConfigErrors: %w", err)
		}
		collector := sidecarmetrics.NewSidecarCollector(
			mgr.GetClient(), mgr.GetCache(), cfg.MetricsCollectTimeout, cfg.PodName, cfg.PodNamespace, cfg.MetricsPrefix,
		)
		if err := ctrlmetrics.Registry.Register(collector); err != nil {
			return fmt.Errorf("register SidecarCollector: %w", err)
		}
		setupLog.Info("Registered custom metrics collector",
			"collector", "SidecarCollector", "metricsPrefix", cfg.MetricsPrefix, "collectTimeout", cfg.MetricsCollectTimeout)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("unable to set up health check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("unable to set up ready check: %w", err)
	}

	setupLog.Info("starting manager", "podName", cfg.PodName, "podNamespace", cfg.PodNamespace)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		return fmt.Errorf("problem running manager: %w", err)
	}

	return nil
}
