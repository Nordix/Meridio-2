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

package config

import (
	"strconv"
	"time"

	"github.com/nordix/meridio-2/internal/common/metrics"
	"github.com/nordix/meridio-2/internal/common/readiness"
	"github.com/nordix/meridio-2/internal/nfqlb"
	"github.com/spf13/pflag"
)

// LoadBalancerConfig holds configuration for the stateless-load-balancer
type LoadBalancerConfig struct {
	GatewayName           string
	GatewayNamespace      string
	PodIPs                []string
	NFQueue               string
	FwmarkBase            int
	ReadinessDir          string
	ProbeAddr             string
	LogLevel              string
	LogLevelAPI           string
	PprofBindAddress      string
	MetricsAddr           string
	MetricsPrefix         string
	MetricsCollectTimeout time.Duration
	PerTargetMetrics      bool
	SecureMetrics         bool
	MetricsCertPath       string
	MetricsCertName       string
	MetricsCertKey        string
	EnableHTTP2           bool

	// Kubernetes API client / informer cache tuning
	KubeAPIConfig
}

// AddFlags adds configuration flags to the provided FlagSet
func (c *LoadBalancerConfig) AddFlags(fs *pflag.FlagSet) {
	fs.StringVar(&c.GatewayName, "gateway-name", "",
		"Name of the Gateway this LB belongs to")
	fs.StringVar(&c.GatewayNamespace, "gateway-namespace", "",
		"Namespace of the Gateway")
	fs.StringSliceVar(&c.PodIPs, "pod-ips", nil,
		"Pod IPs (from Downward API status.podIPs), comma-separated. Required: the first entry "+
			"identifies the primary network interface, on which forwarded traffic is dropped as a safety net.")
	fs.StringVar(&c.NFQueue, "nfqueue", nfqlb.DefaultQueue,
		"Netfilter queue(s) to be used by NFQLB. Single queue: \"2\", range: \"0:3\" (4 queues starting at 0)")
	fs.IntVar(&c.FwmarkBase, "fwmark-base", nfqlb.DefaultFwmarkBase,
		"Base fwmark value for packet marking and policy routing.\n"+
			"Layout: +0=no-flow drop mark, +1=no-targets drop mark, +2..=per-target policy routing marks.\n"+
			"Must be >= 1 (fwmark 0 is reserved by the kernel to mean 'no mark')\n"+
			"Currently there's a hard upper limit of "+strconv.Itoa(nfqlb.MaxOffset)+" for all fwmarks")
	fs.StringVar(&c.ReadinessDir, "readiness-dir", readiness.DefaultReadinessDir,
		"Directory where LB readiness files are written. Empty string disables readiness signaling.")
	fs.StringVar(&c.ProbeAddr, "health-probe-bind-address", ":8081",
		"The address the probe endpoint binds to")
	fs.StringVar(&c.LogLevel, "log-level", "info",
		"Log level (debug, info, warn, error)")
	fs.StringVar(&c.LogLevelAPI, "log-level-api", "",
		"Address for dynamic log level HTTP endpoint (e.g., 127.0.0.1:9901). Empty disables the feature.")
	fs.StringVar(&c.PprofBindAddress, "pprof-bind-address", "",
		"Loopback address for the Go pprof HTTP endpoint (e.g., 127.0.0.1:6060). "+
			"Empty disables the feature. Must be a loopback address (127.0.0.1 or [::1]); "+
			"access it via kubectl port-forward.")
	fs.StringVar(&c.MetricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	fs.StringVar(&c.MetricsPrefix, "metrics-prefix", metrics.DefaultPrefix,
		"Prefix for custom Meridio-2 metric names. Must start with a lowercase letter and contain only "+
			"lowercase letters, digits, and underscores. Maximum 10 characters.")
	fs.DurationVar(&c.MetricsCollectTimeout, "metrics-collect-timeout", 5*time.Second,
		"Time limit for the nfqlb reads (flow-list/show) during one metrics scrape. Only the nfqlb "+
			"collector uses it; the nftables and route collectors do single local reads and are not "+
			"timed. Keep it below Prometheus's scrape_timeout (default 10s).")
	fs.BoolVar(&c.PerTargetMetrics, "enable-per-target-metrics", false,
		"Enable per-target packet counters (opt-in). Emits "+
			"<prefix>_lb_target_packets_total{gateway,dg,target}. Off by default due to high "+
			"Prometheus cardinality (~1 series per target x DG x gateway).")
	fs.BoolVar(&c.SecureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	fs.StringVar(&c.MetricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	fs.StringVar(&c.MetricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	fs.StringVar(&c.MetricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	fs.BoolVar(&c.EnableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	c.AddKubeAPIFlags(fs)
}

// BindEnv binds environment variables to configuration fields
// Only applies env vars if the corresponding flag was not explicitly set
func (c *LoadBalancerConfig) BindEnv(fs *pflag.FlagSet) {
	bindString(fs, "gateway-name", "MERIDIO_GATEWAY_NAME", &c.GatewayName)
	bindString(fs, "gateway-namespace", "MERIDIO_GATEWAY_NAMESPACE", &c.GatewayNamespace)
	bindStringSlice(fs, "pod-ips", "POD_IPS", &c.PodIPs)
	bindString(fs, "nfqueue", "MERIDIO_NFQUEUE", &c.NFQueue)
	bindInt(fs, "fwmark-base", "MERIDIO_FWMARK_BASE", &c.FwmarkBase)
	bindString(fs, "readiness-dir", "MERIDIO_READINESS_DIR", &c.ReadinessDir)
	bindString(fs, "health-probe-bind-address", "MERIDIO_PROBE_ADDR", &c.ProbeAddr)
	bindString(fs, "log-level", "MERIDIO_LOG_LEVEL", &c.LogLevel)
	bindString(fs, "log-level-api", "MERIDIO_LOG_LEVEL_API", &c.LogLevelAPI)
	bindString(fs, "pprof-bind-address", "MERIDIO_PPROF_ADDR", &c.PprofBindAddress)
	bindString(fs, "metrics-bind-address", "MERIDIO_METRICS_ADDR", &c.MetricsAddr)
	bindString(fs, "metrics-prefix", "MERIDIO_METRICS_PREFIX", &c.MetricsPrefix)
	bindDuration(fs, "metrics-collect-timeout", "MERIDIO_METRICS_COLLECT_TIMEOUT", &c.MetricsCollectTimeout)
	bindBool(fs, "enable-per-target-metrics", "MERIDIO_ENABLE_PER_TARGET_METRICS", &c.PerTargetMetrics)
	bindBool(fs, "metrics-secure", "MERIDIO_METRICS_SECURE", &c.SecureMetrics)
	bindString(fs, "metrics-cert-path", "MERIDIO_METRICS_CERT_PATH", &c.MetricsCertPath)
	bindString(fs, "metrics-cert-name", "MERIDIO_METRICS_CERT_NAME", &c.MetricsCertName)
	bindString(fs, "metrics-cert-key", "MERIDIO_METRICS_CERT_KEY", &c.MetricsCertKey)
	bindBool(fs, "enable-http2", "MERIDIO_ENABLE_HTTP2", &c.EnableHTTP2)
	c.BindKubeAPIEnv(fs)
}
