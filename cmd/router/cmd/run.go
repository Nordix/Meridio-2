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
	"context"
	"crypto/tls"
	"fmt"
	"maps"
	"slices"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"golang.org/x/sync/errgroup"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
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
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	meridio2v1alpha1 "github.com/nordix/meridio-2/api/v1alpha1"
	"github.com/nordix/meridio-2/internal/bird"
	"github.com/nordix/meridio-2/internal/common/config"
	"github.com/nordix/meridio-2/internal/common/httpsec"
	"github.com/nordix/meridio-2/internal/common/log"
	commonmetrics "github.com/nordix/meridio-2/internal/common/metrics"
	"github.com/nordix/meridio-2/internal/common/readiness"
	"github.com/nordix/meridio-2/internal/controller/router"
	routermetrics "github.com/nordix/meridio-2/internal/metrics/router"
)

// NewRunCmd creates the run subcommand
func NewRunCmd() *cobra.Command {
	cfg := &config.RouterConfig{}

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the router",
		Long:  `Run the router controller`,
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
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Flags are parsed before RunE runs, so any error from here on is a
			// runtime failure: print only the error, not the usage text.
			cmd.SilenceUsage = true
			return runRouter(cfg)
		},
	}

	cfg.AddFlags(cmd.Flags())

	return cmd
}

func runRouter(cfg *config.RouterConfig) error {
	scheme := runtime.NewScheme()
	setupLog := ctrl.Log.WithName("setup")

	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(meridio2v1alpha1.AddToScheme(scheme))
	utilruntime.Must(gatewayapiv1.Install(scheme))

	// Validate required fields
	if cfg.GatewayName == "" || cfg.GatewayNamespace == "" {
		return fmt.Errorf("gateway-name and gateway-namespace are required")
	}

	setupLog.Info("Starting Router controller", "config", cfg)

	if commonmetrics.Enabled(cfg.MetricsAddr) {
		if err := commonmetrics.ValidatePrefix(cfg.MetricsPrefix); err != nil {
			return fmt.Errorf("metrics-prefix: %w", err)
		}
	}

	// Configure TLS options
	var tlsOpts []func(*tls.Config)
	if !cfg.EnableHTTP2 {
		disableHTTP2 := func(c *tls.Config) {
			setupLog.Info("disabling http/2")
			c.NextProtos = []string{"http/1.1"}
		}
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Metrics options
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
				cfg.GatewayNamespace: {},
			},
		},
		Metrics:                metricsServerOptions,
		HealthProbeBindAddress: cfg.ProbeAddr,
		PprofBindAddress:       httpsec.ResolvePprofBindAddress(cfg.PprofBindAddress, setupLog),
	})
	if err != nil {
		setupLog.Error(err, "failed to create manager")
		return err
	}

	// Construct the push-style config-error counter before the BIRD instance so it can be
	// injected. When metrics are disabled it stays a typed-nil *ConfigErrors and the routing
	// path's increments are no-ops via its nil-safe Inc. Registered alongside the collector below.
	var configErrors *routermetrics.ConfigErrors
	if commonmetrics.Enabled(cfg.MetricsAddr) {
		configErrors = routermetrics.NewConfigErrors(cfg.MetricsPrefix, cfg.GatewayName)
	}

	birdInstance, err := bird.New(bird.Config{
		LogParams:      cfg.BirdLogs,
		KernelScanTime: cfg.BirdKernelScanTime,
		SocketPath:     cfg.BirdSocket,
		ConfigFile:     cfg.BirdConfig,
		TableID:        cfg.TableID,
		RulePriority:   cfg.RulePriority,
		ConfigErrors:   configErrors, // nil when metrics disabled; Inc is nil-safe
	})
	if err != nil {
		setupLog.Error(err, "failed to create BIRD instance")
		return err
	}

	if err = (&router.RouterReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		GatewayName:      cfg.GatewayName,
		GatewayNamespace: cfg.GatewayNamespace,
		Bird:             birdInstance,
		Readiness:        readiness.NewManager(cfg.LBReadinessDir),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "failed to create controller", "controller", "GatewayRouter")
		return err
	}

	// Register custom metrics collectors when metrics are enabled. Must run before mgr.Start:
	// controller-runtime brings the metrics HTTP server up early, so registering afterwards could
	// let a scrape hit /metrics before the collector exists. The collector is lazy — it queries
	// BIRD only when a scrape calls Collect — so registering before BIRD is up is safe: early
	// scrapes simply report the collection as failed via its collect-success gauge.
	if commonmetrics.Enabled(cfg.MetricsAddr) {
		if err := ctrlmetrics.Registry.Register(configErrors.Collector()); err != nil {
			return fmt.Errorf("register router ConfigErrors: %w", err)
		}
		// Its own bird.Client rather than reaching into birdInstance: a Client is stateless (socket
		// path plus command runner, no lock or lifecycle state), so the collector is independent of
		// BIRD management by construction and a second one costs nothing. birdInstance need not
		// expose its client.
		collector := routermetrics.NewRouterCollector(
			bird.NewClient(cfg.BirdSocket), cfg.MetricsCollectTimeout, cfg.GatewayName, cfg.MetricsPrefix,
		)
		if err := ctrlmetrics.Registry.Register(collector); err != nil {
			return fmt.Errorf("register RouterCollector: %w", err)
		}
		setupLog.Info("Registered custom metrics collector",
			"collector", "RouterCollector", "metricsPrefix", cfg.MetricsPrefix,
			"collectTimeout", cfg.MetricsCollectTimeout)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		return err
	}

	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		return err
	}

	setupLog.Info("starting router", "gateway", cfg.GatewayName, "namespace", cfg.GatewayNamespace)

	// runRouter owns the process lifecycle context: ctrl.SetupSignalHandler installs the
	// SIGTERM/SIGINT handler and may only be called once per process, matching how
	// runLoadBalancer and runSidecar manage their own signal handling.
	ctx := ctrl.SetupSignalHandler()
	g, ctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		if err := birdInstance.Run(ctx); err != nil {
			return fmt.Errorf("BIRD stopped: %w", err)
		}
		if ctx.Err() == nil {
			return fmt.Errorf("BIRD exited unexpectedly")
		}
		return nil
	})

	g.Go(func() error {
		return monitorConnectivity(ctx, mgr, birdInstance, cfg)
	})

	g.Go(func() error {
		return mgr.Start(ctx)
	})

	if err := g.Wait(); err != nil {
		setupLog.Error(err, "router exited")
		return err
	}

	return nil
}

// monitorConnectivity monitors BGP connectivity and manages readiness gates
func monitorConnectivity(
	ctx context.Context, mgr ctrl.Manager, birdInstance *bird.Bird, cfg *config.RouterConfig,
) error {
	logger := ctrl.Log.WithName("monitor")

	// Wait for manager cache to sync
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		return fmt.Errorf("failed to wait for cache sync")
	}

	// Initialize connectivity gate manager (if Pod identity is configured)
	var gateMgr *router.ConnectivityGateManager
	if cfg.PodName != "" && cfg.PodNamespace != "" {
		gateMgr = router.NewConnectivityGateManager(
			mgr.GetClient(), cfg.PodName, cfg.PodNamespace,
			types.UID(cfg.PodUID), cfg.ConnectivityHoldTime,
		)
		if err := gateMgr.DiscoverGates(ctx); err != nil {
			logger.Error(err, "failed to discover readiness gates, continuing without gate management")
			gateMgr = nil
		} else if gateMgr.HasIPv4Gate() || gateMgr.HasIPv6Gate() {
			logger.Info("readiness gates discovered", "ipv4", gateMgr.HasIPv4Gate(), "ipv6", gateMgr.HasIPv6Gate())
			if err := gateMgr.SetAllGatesFalse(ctx); err != nil {
				logger.Error(err, "failed to set gates to False on startup")
			}
		} else {
			gateMgr = nil // No gates declared, skip gate management
		}
	}

	// Start monitoring with configured interval
	statusCh, err := birdInstance.Monitor(ctx, cfg.MonitorInterval)
	if err != nil {
		return fmt.Errorf("failed to start monitoring: %w", err)
	}

	// Track previous state to detect changes
	var lastProtocols []bird.ProtocolStatus
	var lastFamilyMap map[string]string
	firstUpdate := true

	for {
		select {
		case <-ctx.Done():
			return nil
		case status, ok := <-statusCh:
			if !ok {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("monitor channel closed unexpectedly")
			}

			// Fetch routers from informer cache (local memory read)
			routers, err := getGatewayRoutersFromCache(ctx, mgr.GetClient(), cfg.GatewayName, cfg.GatewayNamespace)
			if err != nil {
				logger.Error(err, "failed to get gateway routers from cache")
				continue
			}

			// Mutate static protocol states based on BFD session status.
			// After this, all protocols reflect true connectivity (Info != Established if BFD is down).
			applyBfdState(status.Protocols, status.BfdSessions, routers, logger)

			familyMap := router.BuildFamilyMap(routers)

			// Log when protocols or family map change
			if firstUpdate || !protocolsEqual(status.Protocols, lastProtocols) || !maps.Equal(familyMap, lastFamilyMap) {
				// Build set of protocols reported by BIRD
				birdProtocols := make(map[string]bool, len(status.Protocols))
				kvs := make([]any, 0, len(familyMap)*2)
				for _, p := range status.Protocols {
					if family, ok := familyMap[p.Name]; ok {
						kvs = append(kvs, p.Name, family+":"+protocolStateLabel(p))
						birdProtocols[p.Name] = true
					}
				}
				// Log routers configured but not yet in BIRD
				for _, name := range slices.Sorted(maps.Keys(familyMap)) {
					if !birdProtocols[name] {
						kvs = append(kvs, name, familyMap[name]+":not yet configured in bird")
					}
				}
				logger.Info("Gateway connectivity", kvs...)
				lastProtocols = append([]bird.ProtocolStatus(nil), status.Protocols...)
				lastFamilyMap = familyMap
				firstUpdate = false
			}

			// Update readiness gates
			if gateMgr != nil {
				var ipv4, ipv6 bool
				if len(routers) > 0 {
					ipv4, ipv6 = router.ClassifyConnectivityByFamily(status.Protocols, familyMap)
				}
				// When no routers exist, ipv4/ipv6 stay false — gates set to False
				if err := gateMgr.OnStatusUpdate(ctx, ipv4, ipv6); err != nil {
					logger.Error(err, "failed to update readiness gates")
				}
			}
		}
	}
}

func getGatewayRoutersFromCache(
	ctx context.Context, c client.Client, gatewayName, gatewayNamespace string,
) ([]*meridio2v1alpha1.GatewayRouter, error) {
	list := &meridio2v1alpha1.GatewayRouterList{}
	if err := c.List(ctx, list, client.InNamespace(gatewayNamespace)); err != nil {
		return nil, err
	}
	var result []*meridio2v1alpha1.GatewayRouter
	for i := range list.Items {
		ref := list.Items[i].Spec.GatewayRef
		ns := list.Items[i].Namespace
		if ref.Namespace != nil {
			ns = string(*ref.Namespace)
		}
		if string(ref.Name) == gatewayName && ns == gatewayNamespace {
			result = append(result, &list.Items[i])
		}
	}
	return result, nil
}

func protocolStateLabel(p bird.ProtocolStatus) string {
	if p.Info != "" {
		return string(p.State) + "/" + p.Info
	}
	return string(p.State)
}

// protocolsEqual returns true if both slices have the same protocols with the same state/info.
func protocolsEqual(a, b []bird.ProtocolStatus) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].State != b[i].State || a[i].Info != b[i].Info {
			return false
		}
	}
	return true
}

// applyBfdState mutates static protocol statuses based on BFD session state.
// Static protocols with state up get Info set to Established if BFD is not
// configured or BFD session is Up. If BFD is configured and not Up, Info is
// set to BfdInfoDown.
func applyBfdState(
	protocols []bird.ProtocolStatus,
	bfdSessions []bird.BfdSession,
	routers []*meridio2v1alpha1.GatewayRouter,
	logger logr.Logger,
) {
	if len(routers) == 0 {
		return
	}

	routerByName := make(map[string]*meridio2v1alpha1.GatewayRouter, len(routers))
	for _, gr := range routers {
		routerByName["NBR-"+gr.Name] = gr
	}

	type bfdKey struct {
		ip    string
		iface string
	}
	bfdByKey := make(map[bfdKey]bool, len(bfdSessions))
	for _, s := range bfdSessions {
		bfdByKey[bfdKey{s.IP, s.Interface}] = s.IsUp()
	}

	for i := range protocols {
		p := &protocols[i]
		if p.Proto != "Static" || !p.State.IsUp() {
			continue
		}

		gr := routerByName[p.Name]
		if gr == nil {
			continue
		}

		if gr.Spec.Static != nil && gr.Spec.Static.BFD != nil {
			if bfdByKey[bfdKey{gr.Spec.Address, gr.Spec.Interface}] {
				p.Info = bird.BgpInfoEstablished
			} else {
				p.Info = bird.BfdInfoDown
				logger.V(1).Info("BFD session down for static protocol", "protocol", p.Name, "address", gr.Spec.Address)
			}
		} else {
			p.Info = bird.BgpInfoEstablished
		}
	}
}
