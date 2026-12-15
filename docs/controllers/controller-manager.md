# Controller-manager

## Overview

The `controller-manager` binary (`cmd/controller-manager`) runs the
[Gateway](gateway.md), [DistributionGroup](distributiongroup.md) and
[EndpointNetworkConfiguration](endpointnetworkconfiguration.md) controllers and
the L34Route webhook server in one process. Its flags are defined in
`internal/common/config/manager.go`.

This page documents the process-wide flags, which apply to all of these.
Flags that only affect one controller are documented with that controller.

## Flags

Each flag can also be set via its environment variable; an explicitly set flag
takes precedence over the environment variable.

| Flag | Env Var | Default | Description |
|------|---------|---------|-------------|
| `--namespace` | `MERIDIO_NAMESPACE` | *(empty)* | Limit to a single namespace. Empty watches all namespaces. |
| `--cache-sync-timeout` | `MERIDIO_CACHE_SYNC_TIMEOUT` | `2m` | Time limit for the initial informer cache sync of each controller registered with the manager. `0` falls back to the controller-runtime default (also 2m). Raise for large deployments where listing and deserializing all watched objects does not finish within the deadline; see [Scale Tuning](../operations/scale-tuning.md). Applies to the controller-manager's own cache only; the LB Pods are tuned separately, via `MERIDIO_CACHE_SYNC_TIMEOUT` in the LB deployment template. |
| `--kube-api-qps` | `MERIDIO_KUBE_API_QPS` | `-1` (disabled) | Sustained client-side request rate towards the API server. Passed through to client-go's [`rest.Config.QPS`](https://pkg.go.dev/k8s.io/client-go/rest#Config), which defines its exact meaning. The default disables client-side rate limiting, relying on server-side [API Priority and Fairness](https://kubernetes.io/docs/concepts/cluster-administration/flow-control/). Values `<= 0` disable rate limiting; `0` is normalized to `-1` so it cannot silently become client-go's `DefaultQPS` of 5. Set a positive value only to deliberately throttle this client. Raising it does not speed up a slow cache sync, since there is no client-side throttle to lift. |
| `--kube-api-burst` | `MERIDIO_KUBE_API_BURST` | `30` | Client-side burst allowance towards the API server. Passed through to client-go's [`rest.Config.Burst`](https://pkg.go.dev/k8s.io/client-go/rest#Config). Only effective when `--kube-api-qps > 0`. |
| `--cert-wait-timeout` | `MERIDIO_CERT_WAIT_TIMEOUT` | `10s` | Duration to wait for certificate files before starting. Only waits for certs that are actually needed based on other flags. `0` disables waiting (fail immediately if certs are missing). Maximum `1m`; values above are rejected at startup. |
| `--health-probe-bind-address` | `MERIDIO_PROBE_ADDR` | `:8081` | Address the health/readiness probe endpoint binds to |
| `--log-level` | `MERIDIO_LOG_LEVEL` | `info` | Log level (`debug`, `info`, `warn`, `error`) |
| `--log-level-api` | `MERIDIO_LOG_LEVEL_API` | *(empty)* | Address for the dynamic log level HTTP endpoint (e.g., `127.0.0.1:9901`). Empty disables the feature. |
| `--pprof-bind-address` | `MERIDIO_PPROF_ADDR` | *(empty)* | Loopback address for the Go pprof HTTP endpoint (e.g., `127.0.0.1:6060`). Empty disables the feature; must be a loopback address. See [Runtime profiling with pprof](../operations/profiling.md). |
| `--enable-http2` | `MERIDIO_ENABLE_HTTP2` | `false` | Enable HTTP/2 for the metrics and webhook servers |
| `--pod-cache-label` | `MERIDIO_POD_CACHE_LABEL` | *(empty)* | Label `key=value` that limits the Pods held in the informer cache. Empty caches all Pods. See [Pod cache filtering](../operations/pod-cache-filtering.md). |

### Leader Election

The controller-manager supports leader election so that only one instance is active
at a time. The tuning flags map directly onto controller-runtime's leader-election
options.

| Flag | Env Var | Default | Description |
|------|---------|---------|-------------|
| `--leader-elect` | `MERIDIO_LEADER_ELECT` | `false` | Enable leader election for the controller manager |
| `--leader-elect-lease-duration` | `MERIDIO_LEADER_ELECT_LEASE_DURATION` | `15s` | Duration non-leader candidates wait to force-acquire leadership |
| `--leader-elect-renew-deadline` | `MERIDIO_LEADER_ELECT_RENEW_DEADLINE` | `10s` | Duration the acting leader retries refreshing leadership before giving up |
| `--leader-elect-retry-period` | `MERIDIO_LEADER_ELECT_RETRY_PERIOD` | `2s` | Duration between each leader election retry |
| `--leader-elect-release-on-cancel` | `MERIDIO_LEADER_ELECT_RELEASE_ON_CANCEL` | `true` | Release the leader lease on graceful shutdown for faster failover |

### Webhook Server

| Flag | Env Var | Default | Description |
|------|---------|---------|-------------|
| `--enable-webhooks` | `MERIDIO_ENABLE_WEBHOOKS` | `true` | Enable the validating/defaulting webhook server. Set to `false` for local testing without webhook certificates. |
| `--webhook-port` | `MERIDIO_WEBHOOK_PORT` | `9443` | Port the webhook server binds to |
| `--webhook-cert-path` | `MERIDIO_WEBHOOK_CERT_PATH` | *(empty)* | Directory that contains the webhook server certificate. Empty uses controller-runtime's default location. |
| `--webhook-cert-name` | `MERIDIO_WEBHOOK_CERT_NAME` | `tls.crt` | Filename of the webhook server certificate |
| `--webhook-cert-key` | `MERIDIO_WEBHOOK_CERT_KEY` | `tls.key` | Filename of the webhook server private key |

### Metrics

The metrics endpoint is off by default. For what is exported and how to scrape
it, see [controller-manager metrics](../development/metrics/controller-manager.md).

| Flag | Env Var | Default | Description |
|------|---------|---------|-------------|
| `--metrics-bind-address` | `MERIDIO_METRICS_ADDR` | `0` | Metrics endpoint bind address (`0` = disabled) |
| `--metrics-secure` | `MERIDIO_METRICS_SECURE` | `true` | Serve metrics over HTTPS |
| `--metrics-cert-path` | `MERIDIO_METRICS_CERT_PATH` | *(empty)* | Directory that contains the metrics server certificate |
| `--metrics-cert-name` | `MERIDIO_METRICS_CERT_NAME` | `tls.crt` | Filename of the metrics server certificate |
| `--metrics-cert-key` | `MERIDIO_METRICS_CERT_KEY` | `tls.key` | Filename of the metrics server private key |
| `--metrics-prefix` | `MERIDIO_METRICS_PREFIX` | `meridio_2` | Prefix for custom metric names. Lowercase letter first, then lowercase letters/digits/underscores; max 10 chars. |
| `--metrics-collect-timeout` | `MERIDIO_METRICS_COLLECT_TIMEOUT` | `5s` | Max time a single scrape waits for the informer cache initial sync before reporting a collection error. Keep below Prometheus's `scrape_timeout` (default 10s). |
