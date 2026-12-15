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

**`--namespace`**: Limit to single namespace (empty = all namespaces)

**`--cache-sync-timeout`**:
- Time limit for the initial informer cache sync of each controller registered with
  the manager
- Default: `2m`; `0` falls back to the controller-runtime default (also 2m)
- Raise for large deployments where listing and deserializing all watched objects
  does not finish within the deadline; see
  [Scale Tuning](../operations/scale-tuning.md)
- Applies to the controller-manager's own cache only -- the LB Pods are tuned
  separately, via `MERIDIO_CACHE_SYNC_TIMEOUT` in the LB deployment template

**`--kube-api-qps`**:
- Sustained client-side request rate towards the API server
- Passed through to client-go's
  [`rest.Config.QPS`](https://pkg.go.dev/k8s.io/client-go/rest#Config), which defines
  its exact meaning
- Default: `-1` -- client-side rate limiting disabled, relying on server-side
  [API Priority and Fairness](https://kubernetes.io/docs/concepts/cluster-administration/flow-control/)
- Values `<= 0` disable rate limiting; `0` is normalized to `-1` so it cannot
  silently become client-go's `DefaultQPS` of 5
- Set a positive value only to deliberately throttle this client. Raising it does
  not speed up a slow cache sync, since there is no client-side throttle to lift

**`--kube-api-burst`**:
- Client-side burst allowance towards the API server
- Passed through to client-go's
  [`rest.Config.Burst`](https://pkg.go.dev/k8s.io/client-go/rest#Config)
- Default: `30`
- Only effective when `--kube-api-qps > 0`

**`--cert-wait-timeout`**:
- Duration to wait for certificate files before starting
- Default: `10s`
- Set to `0` to disable waiting (fail immediately if certs are missing)
- Maximum: `1m` (values above are rejected at startup)
- Only waits for certs that are actually needed based on other flags

**`--health-probe-bind-address`**:
- Address the health/readiness probe endpoint binds to
- Default: `:8081`

**`--log-level`**:
- Log level: `debug`, `info`, `warn`, `error`
- Default: `info`

**`--log-level-api`**:
- Address for the dynamic log level HTTP endpoint (e.g., `127.0.0.1:9901`)
- Default: empty (feature disabled)

**`--pprof-bind-address`**:
- Loopback address for the Go pprof HTTP endpoint (e.g., `127.0.0.1:6060`)
- Default: empty (feature disabled); must be a loopback address
- See [Runtime profiling with pprof](../operations/profiling.md)

**`--enable-http2`**:
- Enable HTTP/2 for the metrics and webhook servers
- Default: `false`

### Leader Election

The controller-manager supports leader election so that only one instance is active
at a time. The tuning flags map directly onto controller-runtime's leader-election
options.

**`--leader-elect`**:
- Enable leader election for the controller manager
- Default: `false`

**`--leader-elect-lease-duration`**:
- Duration non-leader candidates wait to force-acquire leadership
- Default: `15s`

**`--leader-elect-renew-deadline`**:
- Duration the acting leader retries refreshing leadership before giving up
- Default: `10s`

**`--leader-elect-retry-period`**:
- Duration between each leader election retry
- Default: `2s`

**`--leader-elect-release-on-cancel`**:
- Release the leader lease on graceful shutdown for faster failover
- Default: `true`

### Webhook Server

**`--enable-webhooks`**:
- Enable the validating/defaulting webhook server
- Default: `true`
- Set to `false` for local testing without webhook certificates

**`--webhook-port`**:
- Port the webhook server binds to
- Default: `9443`

**`--webhook-cert-path`**:
- Directory that contains the webhook server certificate
- Default: empty (controller-runtime's default location)

**`--webhook-cert-name`**:
- Filename of the webhook server certificate
- Default: `tls.crt`

**`--webhook-cert-key`**:
- Filename of the webhook server private key
- Default: `tls.key`

### Metrics Certificate Filenames

The metrics endpoint flags (`--metrics-bind-address`, `--metrics-secure`,
`--metrics-cert-path`, `--metrics-prefix`, `--metrics-collect-timeout`) are documented
under [controller-manager metrics](../development/metrics/controller-manager.md). The
certificate filename flags are:

**`--metrics-cert-name`**:
- Filename of the metrics server certificate
- Default: `tls.crt`

**`--metrics-cert-key`**:
- Filename of the metrics server private key
- Default: `tls.key`

## Environment Variables
All flags can be set via `MERIDIO_*` environment variables (e.g., `MERIDIO_NAMESPACE`).
