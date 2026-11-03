# Router Controller

## Overview

The Router controller runs inside the LB Pod's router container. It reconciles GatewayRouter CRs to configure BIRD BGP sessions and source-based policy routing for VIP traffic attraction.

## Architecture

### Deployment Model

- Runs as a sidecar container alongside the `stateless-load-balancer` container in each LB Pod
- Each instance is scoped to a single Gateway (receives `--gateway-name` and `--gateway-namespace` at startup)
- Multiple LB Pod replicas each run their own independent Router controller instance, all reconciling the same GatewayRouter CRs
- The container ships **BIRD 3.3.2**, built from source and pinned via `ARG BIRD_VERSION` in `build/router/Dockerfile`. It is built from source rather than installed from the Alpine package to pick the latest upstream release (which includes a memory-leak fix not present in the older BIRD packaged by current Alpine releases, e.g. 3.2.3 on alpine:3.24) and to guarantee a reproducible version. The full set of TCP-AO MAC algorithms exposed by the GatewayRouter API — notably `cmac aes128` — also requires a recent BIRD (3.3.1+); TCP-AO itself is available earlier in the BIRD 3 series. BIRD is built with a portable per-architecture CPU baseline (not `-march=native`) so it runs on any node of the target architecture.

### Resource Relationships

```
Gateway
├── status.addresses → VIPs (set by Gateway controller from L34Routes)
└── referenced by → GatewayRouter.spec.gatewayRef

GatewayRouter (cluster-scoped per Gateway namespace)
├── spec.gatewayRef → Gateway
├── spec.address → external router IP
├── spec.interface → network interface name
├── spec.protocol → BGP or Static
├── spec.bgp → BGP session parameters (ASN, ports, hold time, BFD)
├── spec.bgp.authentication → BGP authentication union (type discriminator)
├── spec.bgp.authentication.tcpAo → TCP-AO keychain (references Secrets)
└── spec.static → Static routing parameters (BFD supervision)

Secret (same namespace as GatewayRouter)
└── data[key] → TCP-AO master key value, referenced by keychain entries
```

### Reconcile Flow

```
1. Gateway, GatewayRouter, or Secret change triggers reconcile
2. Filter: skip if Gateway name/namespace doesn't match this instance
3. Skip if Gateway is being deleted (DeletionTimestamp check)
4. Fetch Gateway → extract VIPs from status.addresses (IPAddressType only)
5. List GatewayRouters → filter by gatewayRef matching this Gateway
6. Resolve TCP-AO passwords: for each GatewayRouter with authentication,
   fetch referenced Secrets and build passwords map (router name → sendId → password).
   If any Secret is missing/unreadable → retain current BIRD config unchanged, return.
7. Call Bird.Configure(vips, routers, passwords) which internally:
   a. Install policy routing rules first (VIP source → BIRD kernel table)
   b. Write config to file (atomic: write tmp + rename)
   c. If BIRD is running: birdc configure (hot reload)
```

Policy routes are applied before BIRD reconfiguration (the reload) to minimize the misrouting window, but only after BIRD has accepted the new config, so a rejected config leaves the policy rules and BIRD on the same, previous VIP set. The blackhole fallback table (4097) catches VIP-sourced traffic while BGP routes converge.

**Cross-controller race**: A race exists between the controller manager exposing VIPs to application Pods (via EndpointNetworkConfiguration) and router controllers processing the same VIP change. An app Pod could start sourcing traffic from a new VIP before any router has set up policy rules for it. This is noted in [EndpointNetworkConfiguration controller documentation](endpointnetworkconfiguration.md) as well. Forwarded VIP-sourced traffic hit by this race falls through to the main table's default route; the LB's [primary egress guard](loadbalancer.md#primary-egress-guard-chain-primary-egress-guard-forward) counts and drops it instead of letting it leak out the primary interface, regardless of reconcile timing across controllers.

**Route learning race**: Once the LB signals readiness, VIPs are advertised as soon as the BGP session is Established, but an LB Pod can only carry VIP traffic once the gateway's routes are installed in the BIRD kernel table (4096). The delay may be local (kernel sync) or on the gateway side (e.g. advertisement timers towards a new peer). Until the routes arrive, lookups sourced from a VIP resolve to the blackhole fallback, so VIP-sourced traffic from application targets is dropped, and so is inbound VIP traffic failing reverse-path validation (with `rp_filter` enabled). Neither VIP advertisement nor router readiness (which ENC next-hop selection relies on) consider the BIRD kernel table, so the LB Pod may attract traffic in either direction before it can carry it. This can cause traffic hiccups whenever an LB Pod (re)joins, for example during a rolling upgrade.

### Watch Strategy

- **Primary**: `Gateway` (For trigger)
- **Secondary**: `GatewayRouter` via `EnqueueRequestsFromMapFunc` → enqueues the owning Gateway
- **Secondary**: `Secret` via `EnqueueRequestsFromMapFunc` → enqueues the owning Gateway if the Secret is referenced by any GatewayRouter's TCP-AO keychain

The GatewayRouter mapper filters by `spec.gatewayRef` (not labels), ensuring only relevant changes trigger reconciliation. When `gatewayRef.Namespace` is nil, it defaults to the GatewayRouter's own namespace for comparison.

The Secret mapper lists all GatewayRouters in the Secret's namespace and checks if any keychain entry references the Secret by name. If a match is found and the GatewayRouter belongs to this controller's Gateway, it enqueues a reconcile.

## BIRD Integration

### Process Lifecycle

BIRD runs as a child process of the router binary, started via `exec.CommandContext`.

**Startup sequence**:
1. `Bird.Run()` starts in a goroutine before the manager
2. If no config file exists, writes the base config (no routers, no VIPs). If a config file exists (`/etc/bird` is an emptyDir, so it survives container restarts), it is checked with `bird -p`: a valid file is kept, so BIRD resumes with the last applied config; a file BIRD rejects is moved to `bird.conf.rejected` and replaced by the base config, and the first reconcile then applies the full config. Without this, an unloadable file would make BIRD exit on every container restart (CrashLoopBackOff) before the reconciler could replace it ([#326](https://github.com/Nordix/Meridio-2/issues/326))
3. Starts `bird -f` (foreground). BIRD's stdout/stderr are forwarded to the router log (logger `bird`, message `BIRD output`, one entry per line): this covers errors BIRD prints before its own logging is set up, and anything configured with `--bird-log stderr:...`
4. Sets `running = true` after `cmd.Start()` returns (fork succeeded)

**Graceful shutdown**:
- On context cancellation, `cmd.Cancel` sends SIGTERM to BIRD
- BIRD receives SIGTERM → sends BGP NOTIFICATION (Cease) to peers → cleans up → exits
- If BIRD doesn't exit within `WaitDelay` (3s) → Go sends SIGKILL
- This ensures peers immediately remove routes rather than waiting for hold timer expiry

**Config application**:
- `Bird.Configure()` generates the config and writes it to a candidate file next to `bird.conf`, which it checks with `bird -p` (parse only). Only an accepted candidate is renamed over `bird.conf` (atomic); then the policy routes are installed via `setPolicyRoutes()` and `birdc configure` is called if `running == true`. The file on disk is therefore always a config BIRD can parse
- If the generated config is unchanged, the file write and reload are skipped, but `setPolicyRoutes()` still runs, so rules removed outside the router are restored by the next reconcile
- A rejected candidate is kept as `bird.conf.rejected` for inspection (it contains the resolved keys, like `bird.conf`). `bird.conf`, the running BIRD and the policy routes keep the previous config, and `Configure` returns an error carrying BIRD's diagnostic (file:line:column and reason). The reconcile fails and is retried with backoff, so the error repeats in the router log until the input is fixed. `bird.conf.rejected` is removed after the next successful `Configure`, also when that reverts to the previously applied config
- `bird -p` only parses. A candidate it accepts can still fail in `birdc configure` (control socket error, or an error BIRD only detects when applying the config). `bird.conf` then already holds the new config while the running BIRD and `lastConfig` keep the previous one. The reconcile returns the error and the next reconcile retries the reload. If the container restarts in between, BIRD starts on the new file. `bird -p` also does not open log files, so an unusable `--bird-log` file path is only detected when BIRD starts. BIRD then exits and the error appears in the router log (startup step 3)
- If BIRD hasn't started yet (`running == false`), only writes the (checked) file — BIRD picks it up on startup
- Mutex protects concurrent access to config writes and the `running` flag

**Logging**:
- BIRD log destinations are set with the repeatable `--bird-log` flag (`MERIDIO_BIRD_LOG`); the LB deployment template logs to `/var/log/bird/bird.log`. Each destination becomes a `log ...;` statement in the generated config
- `--bird-log stderr:...` output appears in the router container log (see startup step 3)
- The `Bird` struct takes a `bird.Config` struct: `bird.New(bird.Config{...})`

**Interface**: `BirdInterface` allows mocking in tests (config generation, monitoring) without filesystem or process dependencies.

### Config Generation

BIRD config is generated using `text/template` and assembled from these parts:

1. **Base config**: Static filters, kernel protocol, BFD protocol, BGP template
2. **VIP statics**: `protocol static VIP4/VIP6` with routes via loopback
3. **BGP router protocols**: One `protocol bgp 'NBR-<name>'` per BGP GatewayRouter
4. **Static router protocols**: One `protocol static 'NBR-<name>'` per Static GatewayRouter, with a default route (`0.0.0.0/0` or `0::/0`) via the router's address/interface and optional BFD supervision

VIPs arrive as plain IPs from `Gateway.status.addresses` (filtered to `IPAddressType` only) and are converted to CIDRs (`/32` or `/128`) inside the BIRD package via `vipsToCidr()`.

**VIP scale / BGP max-prefix:** each VIP is advertised as an individual `/32` or `/128` static route (host routes cannot be aggregated), so the number of VIPs a Gateway can advertise is ultimately bounded by the **upstream BGP peer's max-prefix limit**. Exceeding it causes the peer to tear down the BGP session — a session-wide failure affecting all VIPs on that Gateway, not detectable at admission. See [constraints-and-limitations.md](../operations/constraints-and-limitations.md) (LB Controller item on CIDR limits and VIP scaling).

### Router ID

BIRD requires a router ID for its operation. The generated `bird.conf` ([`internal/bird/config.go`](../../internal/bird/config.go)) does not set one explicitly, so BIRD determines it itself at startup, based on the interfaces and IPv4 addresses available on the Pod.

Typically, this results in BIRD selecting the primary interface's IPv4 address. However, on a true IPv4-less (single-stack IPv6-only) cluster, this automatic selection fails and BIRD refuses to start:

```
<FATAL> Cannot determine router ID, please configure it manually
```

This only affects clusters with no IPv4 address anywhere on the Pod. It does **not** affect dual-stack clusters that merely carry IPv6-only application traffic over secondary Multus interfaces — the primary network still provides an IPv4 address for BIRD to use in that case.

#### Workaround for IPv4-less Clusters

Attach an additional NetworkAttachmentDefinition to the LB Deployment (via `GatewayConfiguration.spec.networkAttachments`) using the `dummy` CNI plugin with IPv4 IPAM (e.g. [whereabouts](https://github.com/k8snetworkplumbingwg/whereabouts)). This gives BIRD a throwaway IPv4 address purely for router ID derivation; it carries no real traffic. Alternatively, ensure the NAD provisioning the external (BGP) interface itself also assigns an IPv4 address.

Example NAD:

```yaml
apiVersion: "k8s.cni.cncf.io/v1"
kind: NetworkAttachmentDefinition
metadata:
  name: bird-router-id-v6
spec:
  config: |
    {
      "cniVersion": "1.0.0",
      "name": "bird-router-id-v6",
      "plugins": [
        {
          "type": "dummy",
          "ipam": {
            "type": "whereabouts",
            "range": "169.254.254.0/24"
          }
        }
      ]
    }
```

Referenced in `GatewayConfiguration.spec.networkAttachments`:

```yaml
networkAttachments:
- type: NAD
  nad:
    name: bird-router-id-v6
    namespace: <namespace>
    interface: bird-rid
```

A full worked example is in `test/e2e/suites/separate-appnetwork-v6/{nad,gateway}.yaml` (NAD `bird-router-id-v6`), used by the e2e `separate-appnetwork-v6` suite's IPv6-only kind cluster.

The following log line confirms BIRD picked up the dummy interface's address as its router ID:

```
<INFO> Chosen router ID 169.254.254.2 according to interface bird-rid
```

#### Static Routing

When `spec.protocol` is `Static`, the controller generates a BIRD static protocol block with a default route pointing to the GatewayRouter's address via its interface. If `spec.static.bfd` is set, the route is supervised with BFD (`route ... bfd;`).

#### BFD Interface Parameters (first-alphabetically-wins)

BIRD's BFD protocol block defines per-interface parameters (min rx/tx intervals, multiplier). Because BIRD allows only one set of BFD parameters per interface, the controller must select a single set of parameters when multiple GatewayRouters share the same interface.

The selection rule is **first alphabetically wins**: GatewayRouters are sorted by name, and the BFD parameters from the first GatewayRouter (alphabetically by `.metadata.name`) that has BFD enabled on a given interface are used for that interface's BFD configuration. Parameters from subsequent GatewayRouters on the same interface are ignored.

**Important:** Users should define the same BFD parameters (`minTx`, `minRx`, `multiplier`) for all static GatewayRouters on the same interface. While the controller deterministically selects parameters using the alphabetical rule, mismatched BFD parameters across routers on the same interface can lead to confusion and unexpected behavior. This matches the guidance from Meridio v1.

### Policy Routing

Source-based routing ensures return traffic from VIPs uses BIRD-learned routes:

| Table | Purpose | Priority |
|---|---|---|
| 4096 | BIRD-managed BGP routes (`merge paths on`) | 100 |
| 4097 | Blackhole fallback (safety net) | 101 |

For each VIP:
- `ip rule add from <VIP>/32 lookup 4096 priority 100`
- `ip rule add from <VIP>/32 lookup 4097 priority 101`

Blackhole routes (`0.0.0.0/0` and `::/0`) in table 4097 prevent traffic leaking via the default routing table when no BGP routes exist.

Rules are reconciled idempotently: stale rules removed, missing rules added. Errors are accumulated best-effort (partial progress over rollback); the next reconcile retries any failed operations.

### Non-Default BGP Routes

Accepting only default routes (`0.0.0.0/0`, `::/0`) from the external site router is considered a security concern: operators often want to attract external breakout traffic only via specific, non-default prefixes rather than a single catch-all default route (`0.0.0.0/0` / `::/0`). The router controller supports this — the external peer may announce specific, non-default prefixes (with or without a default route), and they are accepted and installed for breakout just like the default.

This is handled by the `gateway_routes` filter in the generated `bird.conf` ([`internal/bird/config.go`](../../internal/bird/config.go)), which is applied both as the BGP neighbor's import filter and as the kernel protocol's export filter:

```
filter gateway_routes {
    if ( net ~ [ 0.0.0.0/0 ] ) then accept;
    if ( net ~ [ 0::/0 ] ) then accept;
    if source = RTS_BGP then accept;   // accepts any BGP-learned prefix
    else reject;
}
```

The `if source = RTS_BGP then accept;` clause admits **any** BGP-learned prefix, not just the defaults. Because the same filter is the kernel export filter, accepted non-default prefixes are installed into the BIRD-managed kernel table (`--table-id`, default `4096`) and used for external breakout exactly like the default route. This filter is logically identical to Meridio v1's `cluster_breakout` filter (same four clauses, same order), so Meridio-2 has code parity with the fixed v1 behaviour.

No GatewayRouter configuration is required to enable this — acceptance of non-default prefixes is governed entirely by what the peer announces. There is no admission-time control over which specific prefixes a peer may announce; as with VIP scaling, the number of accepted prefixes is ultimately bounded by BIRD/kernel resources.

**End-to-end verification**: the e2e `non-default-bgp` suite (`test/e2e/e2e_suite_non_default_bgp_test.go`) confirms this on a running setup. It reuses the `ipv4-simple` topology; the simulated DCGW (`hack/vpn-gateway/bird-gw.conf`, which includes `bird-filler-net.conf`) announces specific blackhole prefixes alongside the default route, and the test asserts that a representative non-default prefix is both accepted into BIRD as a BGP-learned route and installed into kernel table `4096` on the LB router container. Run it with `make -C test/e2e non-default-bgp`.

### BGP Authentication (TCP-AO)

The router controller supports TCP Authentication Option ([RFC 5925](https://datatracker.ietf.org/doc/html/rfc5925)) for securing BGP sessions. TCP-AO replaces the deprecated TCP MD5 option with stronger cryptographic algorithms and key rotation support. For the operational procedure of rotating keys without dropping the session, see [TCP-AO key rotation](../operations/tcp-ao-key-rotation.md).

**Configuration**: Authentication is configured per GatewayRouter via `spec.bgp.authentication`, a discriminated union. The required `type` field selects the mechanism and names the matching per-mechanism field: `type: TCPAO` selects TCP-AO and requires the `tcpAo` field below it. This shape keeps the API open for adding further mechanisms as a new `type` enum value plus its own per-mechanism field, without breaking existing objects or requiring a new API version. The deprecated MD5 (RFC2385) mechanism, documented below, is the second defined member; prefer TCP-AO.

```yaml
apiVersion: meridio-2.nordix.org/v1alpha1
kind: GatewayRouter
metadata:
  name: router-a
spec:
  gatewayRef:
    name: sllb-a
  interface: "vlan-100"
  address: "169.254.100.150"
  protocol: "BGP"
  bgp:
    localASN: 64512
    remoteASN: 4200000000
    authentication:
      type: TCPAO
      tcpAo:
        keychain:
          - sendId: 1
            recvId: 1
            algorithm: hmac sha256
            secretName: bgp-tcp-ao-keys
            secretKey: key1
          - sendId: 2
            recvId: 2
            algorithm: hmac sha256
            secretName: bgp-tcp-ao-keys
            secretKey: key2
        currentKeyId: 1
        nextKeyId: 2
```

**Secret management**: Master keys are stored in Kubernetes Secrets. Each keychain entry references a Secret by name and key:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: bgp-tcp-ao-keys
type: Opaque
stringData:
  key1: "my-secret-password-1"
  key2: "my-secret-password-2"
```

**Supported algorithms**:
- `hmac md5`
- `hmac sha1`
- `hmac sha224`
- `hmac sha256`
- `hmac sha384`
- `hmac sha512`
- `cmac aes128`

**Key rotation**: Multiple keys can be configured in the keychain. The `currentKeyId` and `nextKeyId` fields control which key is active for sending and which is advertised for rotation. Both peers must share the same key material for the corresponding key IDs.

**BIRD config generation**: The controller generates BIRD `authentication ao` blocks for all key entries from keychains and their Secrets. If any key referenced by a GatewayRouter's keychain cannot be used, the reconciler **retains the previous BIRD configuration unchanged** and logs the reason at info level. This covers a Secret that was never created or has not propagated yet, a Secret that lacks the referenced key, and a key value that is rejected (empty or over-length). The configuration is shared by all GatewayRouters of the Gateway, so a single unusable key also holds back changes to every other GatewayRouter. The reconcile returns before `Bird.Configure`, which renders the whole `bird.conf` and installs VIP policy routes in one step, so the freeze is **gateway-wide and not limited to the `authentication` blocks**: VIP advertisement and VIP policy routes are held back too, not only BGP peers. On a freshly started Pod there is no previous config to retain — `/etc/bird` is an in-memory `emptyDir` and the baseline `bird.conf` written at startup has no `protocol bgp` instance and no routes — so if every reconcile aborts on an unusable key, the Gateway has **no BGP sessions and no VIPs at all**, not a stale-but-working config. The controller does not return an error or request an explicit requeue. Instead, it relies on its existing watches (on Secrets and GatewayRouters) to trigger re-reconciliation automatically once the missing data appears.

**Fail-closed rendering**: The config renderer never emits a BGP peer without the authentication its GatewayRouter requests. If a router asks for TCP-AO or MD5 and the renderer is handed no usable key material for it (a keychain entry with no resolved key, an empty keychain, an empty MD5 key, or a key that fails validation), rendering fails with an error instead of producing a `protocol bgp` block without authentication. This cannot be triggered by a user through the conditions described above, because the controller catches those first and retains the previous config; it guards against an internal bug. The two layers fail differently on purpose: a controller-side rejection logs at info level, retains the config and returns no error (re-reconciliation is driven by watches), whereas a render-side error fails the reconcile and is retried with exponential backoff. A check for a condition a user can cause therefore belongs in the controller, not in the renderer.

**Key encoding in the generated config**: Each resolved key is written to `bird.conf` as a BIRD `hex:` bytestring (for example `secret hex:6d7970617373776f7264;`), not as a quoted string. BIRD's configuration lexer performs **no escape processing** inside double-quoted strings: a double quote terminates the string, a backslash is taken literally, and an embedded newline is a parse error. A Kubernetes Secret value is an arbitrary byte sequence, so it cannot be represented losslessly or safely as a quoted string. The TCP-AO `secret` option accepts a bytestring (BIRD grammar `SECRET bytestring_or_text`), so the hex bytestring encodes any byte sequence unambiguously, and BIRD always sees exactly the intended key while the generated config can never trip the parser. A trailing comment with a human-readable rendering of the same key (Go `strconv.Quote` form, always single-line) is appended for operator convenience, for example `secret hex:...; # "my-secret-password-1"`.

**Key length limit**: Keys are limited to 80 **bytes**, the limit of the components involved (such as BIRD and the Linux kernel). The limit is on bytes, not characters, so a multi-byte UTF-8 key can exceed it with fewer than 80 characters. A key whose resolved value exceeds 80 bytes is treated exactly like an unresolved Secret: the whole Gateway's BIRD config is held back (see **BIRD config generation** above), and the rejection is logged at info level (the key value itself is never logged).

This means there can be a **delay** between modifying authentication configuration and the new config actually taking effect in BIRD. The controller provides **no status feedback** to the user about whether the requested authentication config has been applied or is still pending resolution. Operators must infer success from BIRD (birdc or logs) or BGP session state.

**Why no error and no status update?**

- Ambiguity of partial config: When `currentKeyId` or `nextKeyId` references a key whose Secret has not yet propagated, there is no safe "partial" authentication config to apply. Retaining the old working config avoids breaking an established BGP session.
- No GatewayRouter status condition: The router controller must not write authentication-related status conditions to the GatewayRouter. Multiple LB Pods each run independent router controller instances watching the same GatewayRouter. If one Pod has informer cache lag (Secret not yet visible) while another resolves fine, multiple writers would race on the status subresource — causing condition flapping, 409 Conflict errors, and meaningless conditions that do not reflect the true cluster-wide state.

**RBAC**: The router controller requires `get`/`list`/`watch` on Secrets in its namespace (configured in `config/rbac/lb-serviceaccount.yaml`). Because controller-runtime's informer-based cache requires `list`+`watch`, this grants read access to **all** Secrets in the namespace — not just those referenced by keychains. Scope the deployment namespace to limit exposure.

### BGP Authentication (MD5) — DEPRECATED

> **Deprecated.** MD5 ([RFC 2385](https://datatracker.ietf.org/doc/html/rfc2385)) is a weak, legacy mechanism with known cryptographic shortcomings and **no key rotation**. It is superseded by TCP-AO (RFC 5925). Use MD5 only when a remote BGP peer cannot support TCP-AO, and prefer TCP-AO for all new deployments. For the operational procedure, see [BGP MD5 authentication (deprecated)](../operations/bgp-md5-deprecated.md).

MD5 is the second member of the `spec.bgp.authentication` discriminated union. It is selected with `type: MD5` and configured with a single Secret reference (there is no keychain and no key ID):

```yaml
spec:
  bgp:
    authentication:
      type: MD5
      md5:
        secretName: bgp-md5-key
        secretKey: key
```

**Secret management**: The MD5 key is stored in a Kubernetes Secret, referenced by name and key. Unlike TCP-AO, MD5 supports only a single key and offers **no hitless rotation**: changing the key necessarily breaks and re-establishes the BGP session, and both peers must be updated together.

**BIRD config generation**: For a router using MD5, the controller renders a single `password "..."` line in the BGP protocol block. The 80-byte limit, the missing/over-length/rejected retain-previous-config behaviour and the fail-closed rendering are the same as for TCP-AO above. MD5 differs in three ways:

- **Quoted string, not hex.** The MD5 key is emitted verbatim between double quotes in a `password "...";` line (no escaping is applied), unlike a TCP-AO `secret`, which is hex-encoded. A key containing any of NUL, `"`, `\n`, or `\r` is **rejected** at resolution (treated like an unresolved Secret). NUL, `"` and `\n` are not allowed by the components involved (such as BIRD and the Linux kernel); we do not allow `\r` either. TCP-AO has no such restriction — it hex-encodes and accepts any byte.
- **No human-readable comment.** The TCP-AO line carries a trailing comment with a readable rendering of the key because the `hex:` bytestring is otherwise opaque. The MD5 quoted key is already readable, so no comment is added.
- **Length enforced by the controller.** The controller enforces the 80-byte limit itself, before the key reaches BIRD, rather than relying on the other components to reject an over-length MD5 key.

**Mutual exclusivity**: The union allows exactly one mechanism per GatewayRouter. CEL validation rejects objects that set `tcpAo` with `type: MD5`, or `md5` with `type: TCPAO`, or that omit the field matching the declared `type`.

### BGP and BFD Monitoring

A separate goroutine polls `birdc show protocols all "NBR-*"` and `birdc show bfd sessions` at 1-second intervals:

- Parses protocol state (up/down/start/idle) and BGP session info (Established)
- For static protocols with BFD configured, applies BFD session state: if the BFD session is Up, Info is set to `Established`; if BFD is down or not found, Info is set to `BFD Down`
- Tracks connectivity per IP version: at least one `NBR-*` protocol with Info containing `Established`
- Status changes logged when protocol up-count changes
- Failed birdc queries are logged at V(1) level for debugging

## LB Readiness Gating

The router controller gates VIP advertisement on LB readiness. The collocated LB controller writes `lb-ready-<distGroupName>` files to a shared directory when a DistributionGroup has ready targets. The router watches this directory and only advertises VIPs when at least one readiness file exists.

| Flag | Env Var | Default | Description |
|---|---|---|---|
| `--readiness-dir` | `MERIDIO_READINESS_DIR` | `/var/run/meridio` | Directory where LB writes readiness files. Empty string disables gating (VIPs always advertised). |

- **Enabled** (path non-empty): VIPs are suppressed until `lb-ready-*` files appear. Filesystem events trigger re-reconciliation on state transitions.
- **Disabled** (path empty): VIPs are always advertised regardless of LB state.

## Configuration

All flags support environment variable overrides following the precedence: flags > env vars > defaults.

| Flag | Env Var | Default | Description |
|---|---|---|---|
| `--gateway-name` | `MERIDIO_GATEWAY_NAME` | _(required)_ | Name of the Gateway resource to watch |
| `--gateway-namespace` | `MERIDIO_GATEWAY_NAMESPACE` | `default` | Namespace of the Gateway resource |
| `--pod-name` | `POD_NAME` | _(required for gates)_ | Pod name (Downward API) |
| `--pod-namespace` | `POD_NAMESPACE` | _(required for gates)_ | Pod namespace (Downward API) |
| `--pod-uid` | `POD_UID` | _(required for gates)_ | Pod UID (Downward API) |
| `--connectivity-hold-time` | `MERIDIO_CONNECTIVITY_HOLD_TIME` | `3s` | Hold time before setting connectivity gate to True after BGP session establishes |
| `--table-id` | `MERIDIO_TABLE_ID` | `4096` | Kernel routing table ID for BIRD-managed routes. Blackhole table is `table-id + 1`. |
| `--rule-priority` | `MERIDIO_RULE_PRIORITY` | `100` | Policy routing rule priority. Blackhole priority is `rule-priority + 1`. |
| `--bird-socket` | `MERIDIO_BIRD_SOCKET` | `/var/run/bird/bird.ctl` | Path to the BIRD control socket |
| `--bird-config` | `MERIDIO_BIRD_CONFIG` | `/etc/bird/bird.conf` | Path to the BIRD configuration file |
| `--bird-kernel-scan-time` | `MERIDIO_BIRD_KERNEL_SCAN_TIME` | `10` | Interval in seconds for BIRD kernel protocol route table scanning |
| `--monitor-interval` | `MERIDIO_MONITOR_INTERVAL` | `1s` | Interval for BGP connectivity monitoring |
| `--readiness-dir` | `MERIDIO_READINESS_DIR` | `/var/run/meridio` | LB readiness directory. Empty disables gating. |
| `--bird-log` | `MERIDIO_BIRD_LOG` | _(none)_ | BIRD log destination (repeatable; env var semicolon-separated) |
| `--log-level` | `MERIDIO_LOG_LEVEL` | `info` | Log level (debug, info, warn, error) |
| `--log-level-api` | `MERIDIO_LOG_LEVEL_API` | _(empty)_ | Address for dynamic log level HTTP endpoint (e.g., `127.0.0.1:9902`). Empty disables the feature. |
| `--pprof-bind-address` | `MERIDIO_PPROF_ADDR` | _(empty)_ | Loopback address for the Go pprof HTTP endpoint (e.g., `127.0.0.1:6060`). Empty disables the feature; must be a loopback address. See [Runtime profiling with pprof](../operations/profiling.md). |
| `--health-probe-bind-address` | `MERIDIO_PROBE_ADDR` | `:8082` | Health/readiness probe bind address |
| `--metrics-bind-address` | `MERIDIO_METRICS_ADDR` | `0` | Metrics endpoint bind address (0 = disabled) |
| `--metrics-secure` | `MERIDIO_METRICS_SECURE` | `true` | Serve metrics over HTTPS |
| `--metrics-cert-path` | `MERIDIO_METRICS_CERT_PATH` | _(empty)_ | Directory that contains the metrics server certificate |
| `--metrics-cert-name` | `MERIDIO_METRICS_CERT_NAME` | `tls.crt` | Filename of the metrics server certificate |
| `--metrics-cert-key` | `MERIDIO_METRICS_CERT_KEY` | `tls.key` | Filename of the metrics server private key |
| `--metrics-prefix` | `MERIDIO_METRICS_PREFIX` | `meridio_2` | Prefix for custom metric names. Lowercase letter first, then lowercase letters/digits/underscores; max 10 chars. |
| `--metrics-collect-timeout` | `MERIDIO_METRICS_COLLECT_TIMEOUT` | `5s` | Max time a single scrape spends querying BIRD before reporting the collection as failed. Keep below Prometheus's `scrape_timeout` (default 10s). |
| `--enable-http2` | `MERIDIO_ENABLE_HTTP2` | `false` | Enable HTTP/2 for metrics server |

## Known Limitations and Future Work

### BIRD Process Lifecycle (known gaps)

- **No error propagation**: ~~`Bird.Run()` goroutine logs errors but doesn't signal the main process.~~ Resolved: the router controller uses an errgroup to run BIRD and the monitor goroutine. If either fails, the errgroup cancels the context and the router process exits.

- **Startup readiness window**: `running` is set to `true` after `cmd.Start()` (fork), not after BIRD's control socket is ready. A reconcile during this window will attempt `birdc configure` and fail. Self-heals via controller-runtime requeue, but produces noisy error logs at startup.

### Connectivity Signaling via Readiness Gates

The monitoring goroutine sets per-IP-family Pod readiness gate conditions based on BGP session state:

- **Gate condition types**:
  - `meridio-2.nordix.org/ipv4-connectivity` — set if IPv4 subnets are configured
  - `meridio-2.nordix.org/ipv6-connectivity` — set if IPv6 subnets are configured
- **Gate lifecycle**:
  1. Router starts → sets all declared gates to `False` (defense-in-depth)
  2. BGP session established → after hold time (default 3s), sets gate to `True`
  3. BGP session drops → sets gate to `False` immediately (no damping)
- **Damping**: Up transitions are damped (configurable via `--connectivity-hold-time`) to avoid flapping. Down transitions are immediate for fast failure detection.
- **Gate discovery**: Router reads its own Pod's `spec.readinessGates` to determine which gates to manage. Only manages declared gates.
- **Per-IP-family independence**: IPv4 and IPv6 gates are managed independently with separate hold timers.
- **Configuration**: Requires `POD_NAME`, `POD_NAMESPACE`, `POD_UID` environment variables (Downward API, injected by Gateway controller in LB Deployment template).
- **RBAC**: Requires `pods/get` + `pods/status/update` (configured in `config/rbac/lb-serviceaccount.yaml`).
- **Downstream consumer**: The ENC controller uses these gate conditions to filter LB Pods from next-hop lists via two-level filtering:
  1. Container readiness — all containers must be Ready and Pod not being deleted
  2. Per-IP-family gate — `ipv4-connectivity=True` required for IPv4 next-hops, `ipv6-connectivity=True` for IPv6
  If a gate is not declared for a specific IP family (e.g., IPv4-only Gateway), the Pod is included for that family (gate not applicable).

### Metrics and Route Monitoring

The router container exposes Prometheus metrics via the controller-runtime metrics
server when `--metrics-bind-address` is set (off by default). They cover BGP and BFD
session state, per-peer imported and announced route counts, scrape success and
policy rule/route configuration failures. See
[router metrics](../development/metrics/router.md) for the full list and how to
enable and scrape them.

Some Meridio v1 observability remains unimplemented here:

- **Table-wide route count monitoring**: Periodic `birdc show route count` to track total routes in BIRD tables (the metrics above count routes per peer only). Meridio v1 logs route count changes and rate-limits the output (see `stats.go`).
- **Memory monitoring**: `birdc show memory` for BIRD memory usage tracking.

### Feature Parity with Meridio v1

| Feature | Meridio-1 | This Controller | Notes |
|---|---|---|---|
| BGP config generation | ✅ | ✅ | Dual-stack, BFD, custom ports |
| BGP authentication (TCP-MD5) | ✅ | ⚠️ | (RFC 2385) Supported but DEPRECATED; prefer TCP-AO |
| BGP authentication (TCP-AO) | ❌ | ✅ | RFC 5925, key rotation via Secrets |
| Static routing protocol | ✅ | ✅ | Default route with optional BFD supervision |
| BIRD process lifecycle | ✅ | ✅ | Graceful shutdown via SIGTERM, file-based logging |
| BIRD startup readiness | ✅ | ❌ | Meridio-1 polls `birdc show status`; this controller relies on retry |
| BGP monitoring | ✅ (rich) | ✅ (basic) | Meridio-1: per-gateway per-IP-family tracking; here: simple up-count |
| Policy routing (VIP→table) | ✅ | ✅ | With blackhole fallback |
| BIRD log monitoring | ✅ | ⚠️ | File-based logging added; no stderr parsing or structured re-emission |
| Connectivity → health signal | ✅ | ❌ | Meridio-1 signals NSP; this controller only logs |
| Error propagation | ✅ | ✅ | errgroup cancels context on BIRD/monitor failure |
| Metrics | ✅ | ⚠️ | BGP/BFD session, per-peer route count and route-config-error Prometheus metrics implemented; table-wide route count and memory monitoring still missing |
| Config generation method | `fmt.Sprintf` | `text/template` | Migrated for maintainability and auth template composition |

## Testing

### Unit Tests

- `internal/controller/router/controller_test.go`: Reconciler logic (gateway filtering, GatewayRouter matching, VIP extraction, address type filtering, enqueue mapper, configure error propagation, TCP-AO and (deprecated) MD5 secret resolution and resolved-auth map building, Secret-watch matching across both mechanisms)
- `internal/bird/bird_test.go`: Config generation (base, VIPs, routers, full reference config comparison, static routing with/without BFD, BFD interface params first-alphabetically-wins, TCP-AO authentication block generation with key rotation, (deprecated) MD5 password line generation)
- `internal/bird/configfile_test.go`: Config file safety: a rejected config never replaces `bird.conf` and is kept as `.rejected`, retry after rejection, removal of `.rejected` after a later accepted config (also when reverting to the applied config or after startup recovery), policy routes unchanged by a rejected config and repaired on an unchanged config, check failure vs rejection, startup with missing/valid/rejected/uncheckable existing file, BIRD output line forwarding. `TestValidateConfigWithBird` and `TestRun_StartsDespiteRejectedConfigFile` use the real `bird`/`birdc` binaries and skip when they are not on PATH
- `internal/bird/monitor_test.go`: Protocol output parsing, BFD session output parsing, connectivity detection, status formatting, monitor channel lifecycle
