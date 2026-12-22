# Troubleshooting Guide

This guide helps diagnose common issues with Meridio-2. To troubleshoot effectively, familiarize yourself with the system in a healthy state first — check logs, interfaces, and routing tables when everything works.

## Traffic Flow

Follow the traffic path when troubleshooting. At each hop, traffic can be traced with `tcpdump` and routing state inspected with standard Linux tools (`ip`, `nft`, `birdc`, `nfqlb`).

```
                        External Network
                              │
                              │ VIP traffic (dst: VIP)
                              ▼
                   ┌─────────────────────┐
                   │   Gateway Router    │  External BGP peer
                   │  (external router)  │  Learns VIPs via BGP
                   └─────────┬───────────┘
                             │
              ┌──────────────┼──────────────┐
              │              │              │  ext-net (e.g. vlan)
              ▼              ▼              ▼
     ┌────────────┐ ┌────────────┐ ┌────────────┐
     │  SLLB Pod  │ │  SLLB Pod  │ │  SLLB Pod  │  LB Deployment
     │            │ │            │ │            │  (per Gateway)
     │ ┌────────┐ │ │ ┌────────┐ │ │ ┌────────┐ │
     │ │ router │ │ │ │ router │ │ │ │ router │ │  BIRD3: BGP sessions,
     │ │ (BIRD) │ │ │ │ (BIRD) │ │ │ │ (BIRD) │ │  VIP advertisement
     │ └────────┘ │ │ └────────┘ │ │ └────────┘ │
     │ ┌────────┐ │ │ ┌────────┐ │ │ ┌────────┐ │
     │ │  LB    │ │ │ │  LB    │ │ │ │  LB    │ │  nftables → nfqueue
     │ │(nfqlb) │ │ │ │(nfqlb) │ │ │ │(nfqlb) │ │  → Maglev hash
     │ └────────┘ │ │ └────────┘ │ │ └────────┘ │  → fwmark → policy route
     └─────┬──────┘ └─────┬──────┘ └─────┬──────┘
           │              │              │  int-net (e.g. macvlan)
           │    fwmark routing to        │  target Pod IP
           │    selected target          │
           ▼              ▼              ▼
     ┌────────────┐ ┌────────────┐ ┌────────────┐
     │  App Pod   │ │  App Pod   │ │  App Pod   │  Application Pods
     │ ┌────────┐ │ │ ┌────────┐ │ │ ┌────────┐ │
     │ │sidecar │ │ │ │sidecar │ │ │ │sidecar │ │  VIPs on interface,
     │ └────────┘ │ │ └────────┘ │ │ └────────┘ │  source-based routing
     │ ┌────────┐ │ │ ┌────────┐ │ │ ┌────────┐ │  (return traffic via
     │ │  app   │ │ │ │  app   │ │ │ │  app   │ │   LB next-hops)
     │ └────────┘ │ │ └────────┘ │ │ └────────┘ │
     └────────────┘ └────────────┘ └────────────┘
```

**Inbound path:** Gateway Router → (BGP) → SLLB Pod router → nftables → nfqueue → NFQLB Maglev hash → fwmark → policy route → App Pod

**Return path:** App Pod → sidecar source-based routing (VIP → routing table → LB next-hop) → Gateway Router

## Pods

A good starting point is checking the health of all Pods.

```bash
kubectl get pods -n <namespace>
```

Expected Pods:
- **controller-manager** — 1 Pod, 1/1 Ready
- **sllbr-\<gateway-name\>** — LB Pods (2 containers each: `loadbalancer` + `router`), count matches `GatewayConfiguration.spec.horizontalScaling.replicas` (default: 2). If `enforceReplicas: false` is set, the controller only seeds the initial count and defers to an external scaler (HPA/KEDA).
- **Application Pods** — with network-sidecar container if using EndpointNetworkConfiguration

All Pods should be Running with all containers ready. Check for restarts.

### Controller-manager not starting

**Symptom:** `gateway API CRDs not found`
**Cause:** Gateway API CRDs are not installed in the cluster. The controller-manager checks for the `gateway.networking.k8s.io` API group at startup.
**Fix:** Install Gateway API CRDs:
```bash
kubectl apply -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.5.0/standard-install.yaml
```

**Symptom:** `LB deployment template not found`
**Cause:** The ConfigMap with the LB deployment template is not mounted at the expected path.
**Fix:** Verify `config/templates` is included in kustomization resources and the template patch is applied. Check the `--template-path` flag matches the mount path (default: `/templates`).

**Symptom:** CrashLoopBackOff with `open /tmp/k8s-webhook-server/serving-certs/tls.crt: no such file or directory`
**Cause:** cert-manager hasn't provisioned the webhook certificate yet.
**Fix:** Wait for cert-manager to be ready. The controller-manager will self-recover after a few restarts. Alternatively, ensure cert-manager is deployed and ready before the controller-manager.

### LB Pods not starting

**Symptom:** `operation not permitted` errors in loadbalancer or router container logs.
**Cause:** Missing required Linux capabilities or `setcap` not applied to the binary in the container image.
**Fix:** Verify capabilities are set in the deployment template's `securityContext.capabilities.add` and that the container image has matching file capabilities.

#### Check required capabilities

Both containers drop all capabilities and add only what's needed:

| Capability | loadbalancer | router | Purpose |
|-----------|:---:|:---:|---------|
| `NET_ADMIN` | ✓ | ✓ | nftables, netlink routing rules/routes, NFQLB nfqueue access |
| `IPC_LOCK` | ✓ | | NFQLB shared memory (`mmap MAP_LOCKED`) |
| `IPC_OWNER` | ✓ | | NFQLB shared memory lifecycle |
| `NET_BIND_SERVICE` | | ✓ | BIRD binding to BGP port 179 |
| `NET_RAW` | | ✓ | BIRD `SO_BINDTODEVICE` socket option |

Verify file capabilities on the binaries:
```bash
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- getcap /app/stateless-load-balancer
# Expected: /app/stateless-load-balancer cap_net_admin,cap_ipc_lock,cap_ipc_owner=ep

kubectl exec -n <ns> <sllbr-pod> -c router -- getcap /app/router
# Expected: /app/router cap_net_admin,cap_net_bind_service,cap_net_raw=ep
```

**Symptom:** `mkdir /var/run/meridio: read-only file system`
**Cause:** Missing `lb-run` emptyDir volume mount for the readiness directory.
**Fix:** Ensure the LB deployment template includes the `lb-run` volume and mount at `/var/run/meridio`.

#### Check required volume mounts

Both containers run with `readOnlyRootFilesystem: true` and require emptyDir volumes for writable paths:

| Volume | Mount path | Container | Purpose |
|--------|-----------|-----------|---------|
| `lb-run` | `/var/run/meridio` | loadbalancer | Readiness files for router |
| `bird-run` | `/var/run/bird` | router | BIRD control socket (`bird.ctl`) |
| `bird-etc` | `/etc/bird` | router | Generated `bird.conf` |
| `bird-log` | `/var/log/bird` | router | BIRD log file |

Verify mounts:
```bash
kubectl get pod -n <ns> <sllbr-pod> -o jsonpath='{.spec.containers[*].volumeMounts}' | jq .
```

## Logs

Check logs with:
```bash
# Controller-manager
kubectl logs -n <ns> <controller-manager-pod>

# LB Pod containers
kubectl logs -n <ns> <sllbr-pod> -c loadbalancer
kubectl logs -n <ns> <sllbr-pod> -c router
```

Meridio-2 uses structured JSON logging via controller-runtime's zap logger.

The LB deployment template sends BIRD logs to a file inside the router container (`/var/log/bird/bird.log`, rotated to `bird.log.1` at 100 MiB). To view them:
```bash
kubectl exec -n <ns> <sllbr-pod> -c router -- cat /var/log/bird/bird.log
```
Log destinations, including the file path, rotation size and backup file, are set with `MERIDIO_BIRD_LOG` (`--bird-log`, semicolon-separated), e.g. `file:/var/log/bird/bird.log:104857600:/var/log/bird/bird.log.1:all`; see [router.md](../controllers/router.md). Adding `stderr:all` also sends BIRD logs to the router container log (`kubectl logs ... -c router`, logger `bird`). Errors BIRD prints before its logging is set up, such as config parse errors at startup, always appear there.

## Enter Containers

```bash
# Interactive shell
kubectl exec -it -n <ns> <pod> -c <container> -- sh

# Single command
kubectl exec -n <ns> <pod> -c <container> -- ip rule
```

LB Pods run as non-root with `readOnlyRootFilesystem: true`. The Alpine-based images include tools like `iproute2` (`ip`), `tcpdump`, `nftables` (`nft`), and `nfqlb`. However, most tools requiring capabilities (e.g., `nft`, `tcpdump`, `nfqlb`) are not usable from an interactive shell by default.

The `ip` command works for read operations (`ip addr`, `ip rule`, `ip route show`) without special capabilities. `birdc` also works without capabilities in the router container.

For tools requiring capabilities, two restrictions apply:

1. **Container capabilities must include the required capability** — the default deployment template only adds the minimum capabilities needed for each container's main process. Additional capabilities (e.g., `NET_RAW` for `tcpdump`) must be added to `securityContext.capabilities.add`.

2. **`no_new_privs` blocks file capabilities in interactive shells** — when `allowPrivilegeEscalation: false` is set (recommended security default), the kernel sets `no_new_privs=1`. This prevents processes spawned from a shell from gaining capabilities via `setcap`, even if the binary has file capabilities and the capability is in the bounding set. The container's main entrypoint is not affected because the container runtime sets up capabilities before `no_new_privs` takes effect. To use privileged tools interactively, `allowPrivilegeEscalation` must be temporarily set to `true`.

| Tool | Capability needed | loadbalancer | router |
|------|------------------|:---:|:---:|
| `ip` (read: addr, rule, route show) | none | ✓ | ✓ |
| `birdc` | none | n/a | ✓ |
| `nft list ruleset` | `NET_ADMIN` | ✗ | ✗ |
| `tcpdump` | `NET_RAW` | ✗ | ✗ |
| `nfqlb show/flow-list` | `NET_ADMIN` + `IPC_LOCK` | ✗ | n/a |
| `ping` | `NET_RAW` | ✗ | ✗ |
| `ss -p` | `SYS_PTRACE` | ✗ | ✗ |

### Ephemeral containers

For Pods without a shell or when additional tools are needed. Since LB Pods have `runAsNonRoot: true` at the Pod level, a custom profile is required to set a non-root UID:

```bash
cat > /tmp/debug-profile.json << 'EOF'
{
  "securityContext": {
    "runAsUser": 65534,
    "runAsNonRoot": true
  }
}
EOF
kubectl debug -ti -n <ns> <pod> --image=alpine --target=<container> --custom=/tmp/debug-profile.json -- sh
```

Without the custom profile, the ephemeral container will fail with `CreateContainerConfigError: container has runAsNonRoot and image will run as root`.

Note: When using `--target`, the ephemeral container inherits the Pod's security constraints — no additional capabilities can be granted. This is useful for read-only inspection (`ip addr`, `ip rule`, `ip route show`, `cat /proc/...`) and running unprivileged tools not present in the LB images.

For tools requiring capabilities (`nft`, `tcpdump`, `nfqlb`), omit `--target` and use a custom profile with root and explicit capabilities. This gives the ephemeral container its own PID namespace (no process visibility into other containers) but shares the network namespace — which is what matters for network troubleshooting:
```bash
cat > /tmp/debug-privileged.json << 'EOF'
{
  "securityContext": {
    "runAsUser": 0,
    "runAsNonRoot": false,
    "capabilities": {
      "add": ["NET_ADMIN", "NET_RAW"]
    }
  }
}
EOF
kubectl debug -it -n <ns> <pod> --image=alpine --custom=/tmp/debug-privileged.json -- sh
# Inside: apk add --no-cache nftables tcpdump && nft list ruleset && tcpdump -ni any
```

Both `runAsUser: 0` and explicit `capabilities.add` are required — the container runtime drops all capabilities by default even for root.

### nsenter from the node

For full access to a Pod's network namespace with root privileges (bypassing capability and `no_new_privs` restrictions), use `nsenter` from the host node. 

```bash

# Enter the network namespace with full privileges
nsenter -t <pid> -n -u -- bash
nsenter -t <pid> -n -u -- ip rule
nsenter -t <pid> -n -u -- nft list ruleset
nsenter -t <pid> -n -u -- tcpdump -ni any
```

This is the most reliable way to run privileged networking tools (`nft`, `tcpdump`, `nfqlb`) against a container's network namespace without modifying the Pod's security context.

## Router (BIRD)

The router container runs BIRD 3.3.2 for BGP session management. It is built from
source (pinned in `build/router/Dockerfile` via `ARG BIRD_VERSION`) rather than from
the Alpine package, to pick the latest upstream release — which includes a memory-leak
fix not present in the older BIRD packaged by current Alpine releases (e.g. 3.2.3 on
alpine:3.24) — and to keep the version reproducible. The full set of TCP-AO MAC
algorithms exposed by the GatewayRouter API (notably `cmac aes128`) additionally
requires BIRD 3.3.1+.

### Check BIRD is running

```bash
kubectl exec -n <ns> <sllbr-pod> -c router -- birdc -s /var/run/bird/bird.ctl show status
```

If BIRD is not running, `birdc` will fail with `Cannot connect to BIRD control socket`. Check the router container logs for startup errors. See also limitation about BIRD error propagation missing — the router controller does not crash if BIRD fails.

### Check BGP session status

```bash
kubectl exec -n <ns> <sllbr-pod> -c router -- birdc -s /var/run/bird/bird.ctl show protocols
```

Expected output shows BGP sessions in `Established` state:
```
BIRD 3.3.2 ready.
Name       Proto      Table      State  Since         Info
VIP4       Static     master4    up     1743238800    
VIP6       Static     master6    up     1743238800    
NBR-gateway-router-v4 BGP        ---        up     1743238971  Established   
NBR-gateway-router-v6 BGP        ---        up     1743238960  Established   
device1    Device     ---        up     1743238800    
kernel1    Kernel     master4    up     1743238800    
kernel2    Kernel     master6    up     1743238800    
bfd1       BFD        ---        up     1743238800    
```

> The `Since` column is Unix epoch seconds, not a clock time, because the
> generated `bird.conf` sets `timeformat protocol "%s"` (needed for the
> `bgp_session_uptime_seconds` metric). See
> [router metrics](../development/metrics/router.md).

If sessions are `DOWN` or `Active`, check:
- GatewayRouter configuration (address, ASN, ports)
- External gateway router configuration
- Network connectivity on the external interface

### Check advertised VIP routes

```bash
kubectl exec -n <ns> <sllbr-pod> -c router -- birdc -s /var/run/bird/bird.ctl show route protocol VIP4
kubectl exec -n <ns> <sllbr-pod> -c router -- birdc -s /var/run/bird/bird.ctl show route protocol VIP6
```

VIPs should appear as static routes on `lo` exported to BGP peers.

### Check routes learned from BGP peers

```bash
kubectl exec -n <ns> <sllbr-pod> -c router -- birdc -s /var/run/bird/bird.ctl show protocols
```

Use the BGP protocol names from the output (e.g., `NBR-gateway-router-v4`) to check learned routes:
```bash
kubectl exec -n <ns> <sllbr-pod> -c router -- birdc -s /var/run/bird/bird.ctl 'show route where proto = "NBR-gateway-router-v4"'
```

### Check kernel routing table

BGP-learned routes (default routes from external gateways) should appear in kernel table 4096:
```bash
kubectl exec -n <ns> <sllbr-pod> -c router -- ip route show table 4096
# Expected: default via <gateway-ip> dev <ext-interface> proto bird
```

If routes are missing or delayed (up to 60 seconds), this may be the BIRD 3.x scan time issue — see limitations document.

### Check policy routing rules

```bash
kubectl exec -n <ns> <sllbr-pod> -c router -- ip rule
```

Expected rules for VIP source-based routing:
```
0:      from all lookup local
100:    from <vip> lookup 4096
101:    from <vip> lookup 4097
32766:  from all lookup main
32767:  from all lookup default
```

## Load Balancer (NFQLB)

### Check IP forwarding

IP forwarding must be enabled in the LB Pod's network namespace for traffic to be forwarded to/from targets:
```bash
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- sysctl net.ipv4.conf.all.forwarding net.ipv6.conf.all.forwarding
# Expected: net.ipv4.conf.all.forwarding = 1
#           net.ipv6.conf.all.forwarding = 1
```

### Check nftables

```bash
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- nft list ruleset
```

Example output:
```
table inet meridio-lb {
	set ipv4-vips {
		type ipv4_addr
		flags interval
		elements = { 20.0.0.1, 20.0.0.2,
			     40.0.0.1, 50.0.0.1 }
	}

	set ipv6-vips {
		type ipv6_addr
		flags interval
		elements = { 2000::1,
			     3000::1 }
	}

	chain prerouting {
		type filter hook prerouting priority filter; policy accept;
		ip daddr @ipv4-vips counter packets 4781 bytes 2062892 queue to 0-3
		ip6 daddr @ipv6-vips counter packets 0 bytes 0 queue to 0-3
	}

	chain drop-accounting {
		type filter hook prerouting priority filter + 1; policy accept;
		meta mark 0x00001388 counter packets 0 bytes 0 drop
		meta mark 0x00001389 counter packets 0 bytes 0 drop
	}

	chain output {
		type filter hook output priority filter; policy accept;
		meta l4proto icmp ip daddr @ipv4-vips counter packets 0 bytes 0 queue to 0-3
		ip6 daddr @ipv6-vips icmpv6 type { destination-unreachable, packet-too-big, time-exceeded, parameter-problem, echo-request, echo-reply } counter packets 0 bytes 0 queue to 0-3
	}

	chain snat-local {
		type route hook output priority raw; policy accept;
		meta mark != 0x00000000/8 ip daddr != @ipv4-vips ip saddr != @ipv4-vips icmp type destination-unreachable icmp code frag-needed @th,192,32 @ipv4-vips counter packets 0 bytes 0 ip saddr set @th,192,32 meta mark set 0x00000000
		meta mark != 0x00000000/8 ip6 daddr != @ipv6-vips ip6 saddr != @ipv6-vips icmpv6 type packet-too-big @th,256,128 @ipv6-vips counter packets 0 bytes 0 ip6 saddr set @th,256,128 meta mark set 0x00000000
	}

	chain primary-egress-guard-forward {
		type filter hook forward priority filter; policy accept;
		oif "eth0" counter packets 0 bytes 0 drop
	}
}
```

- `ipv4-vips` / `ipv6-vips` sets contain VIPs from L34Route `destinationCIDRs`
- `prerouting` chain queues VIP-destined traffic to nfqueue 0-3 for NFQLB processing
- `drop-accounting` chain counts and drops packets NFQLB returned with a drop-reason fwmark: `fwmarkBase+0` (no flow matched) and `fwmarkBase+1` (flow matched but no active targets), i.e. `0x1388`/`0x1389` with the default `--fwmark-base=5000`
- `output` chain queues locally-originated ICMP/ICMPv6 to VIPs — primarily needed for generating ICMP Fragmentation Needed / Packet Too Big replies back to endpoints when forwarded packets hit MTU limits on the external network. For IPv6 only error messages, Echo Request and Echo Reply are queued; Neighbor Discovery is left to the kernel (see [IPv6 target cannot resolve its LB next hop](#ipv6-target-cannot-resolve-its-lb-next-hop))
- `primary-egress-guard-forward` chain drops forwarded packets that would leak out the primary interface. See [Primary egress guard drops](#primary-egress-guard-drops)
- Packet/byte counters help verify traffic is reaching the LB

Note: `nft` gets `NET_ADMIN` from its file capabilities only when it is the command run by `kubectl exec` (as above). Started from a shell inside the container it fails with "Operation not permitted", because `allowPrivilegeEscalation: false` (no-new-privs) limits file capabilities to what the calling process already holds. For interactive use, use an ephemeral container or nsenter instead.

### Primary egress guard drops

The `primary-egress-guard-forward` chain counts forwarded packets that fell through to the main table's default route and would have left via the primary (default CNI) interface:

```bash
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- nft list chain inet meridio-lb primary-egress-guard-forward
```

- Occasional hits are expected during transients (LB startup, target or VIP churn), before policy routes and VIP sets have converged.
- A steadily growing counter points to a persistent fault. Check that each active target has its fwmark policy route (see [Check policy routing rules](#check-policy-routing-rules)), and that the VIP is in `ipv4-vips`/`ipv6-vips`.

If the `loadbalancer` container fails to start with a `primary egress guard:` error, the primary interface could not be identified: `POD_IPS` is unset, or its first entry is not found on any interface in the Pod. Compare the container's `POD_IPS` env var with the Pod's `status.podIPs`:

```bash
kubectl get pod -n <ns> <sllbr-pod> -o jsonpath='{.status.podIPs}'
```

### Check nfqueue status

Verify that NFQLB is listening on the expected queues:
```bash
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- cat /proc/net/netfilter/nfnetlink_queue
```

Example output:
```
    0     17     0 2  1500     0     0        0  1
    1 4026592312     0 2  1500     0     0      783  1
    2 3582758986     0 2  1500     0     0     3998  1
    3 2599662713     0 2  1500     0     0        0  1
```

The first column is the queue number (0-3 matching the nftables `queue to 0-3` rule). If no queues are listed, NFQLB is not running or failed to bind to the queues.

### nfqueue metrics missing (`_lb_nfqueue_*`)

If `_lb_nfqueue_items` / `_lb_nfqueue_dropped_total` are absent from the metrics endpoint while `_lb_collector_errors_total{collector="nfqueue"}` keeps rising, the collector cannot read `/proc/net/netfilter/nfnetlink_queue`. That file is mode `0440 root:root`, and the LB runs as non-root, so it is read via the pod's `supplementalGroups: [0]`. Check the group is present:

```bash
kubectl get pod -n <ns> <sllbr-pod> -o jsonpath='{.spec.securityContext.supplementalGroups}'
# Expected: [0]
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- id
# Expected: groups=...,0
```

If the group is missing (custom deployment template, or a hardened OpenShift SCC that strips it), re-add `supplementalGroups: [0]` to the pod securityContext or grant it in the SCC. A separate case: on a kernel where the `nfnetlink_queue` module is not loaded the file is absent and the collector reports zero (no error) — supported platforms always load it (Kind auto-loads; OpenShift persists it via `/etc/modules-load.d`).

### Check NFQLB shared memory instances

```bash
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- nfqlb show --shm=m-<dg-name>
```

Example output:
```
Shm: m-test-backend
  Fw: own=0
  Maglev: M=3191, N=32
   Lookup: 1 2 0 0 3 2 3 2 2 1 1 3 0 3 2 2 0 0 2 0 0 1 1 3 2...
   Active: 5000(0) 5001(1) 5002(2) 5003(3)
```

```
Shm: m-test-backend-indirect
  Fw: own=0
  Maglev: M=3191, N=32
   Lookup: 1 2 0 0 3 2 3 2 2 1 1 3 0 3 2 2 0 0 2 0 0 1 1 3 2...
   Active: 6024(0) 6025(1) 6026(2) 6027(3)
```

The shared-memory segment name is the DistributionGroup name with an `m-` prefix (passed as `--shm`). `ls /dev/shm` in the loadbalancer container also shows `ftshm` and `nfqlb-trace`, which `nfqlb flowlb` creates for itself. At container start the LB removes every `m-` segment left by the previous container; they are re-created as the DistributionGroups are reconciled.

- `M` is the Maglev hash table size (prime near `maxEndpoints × 100`), `N` is the max endpoints capacity
- `Lookup` shows the Maglev hash table entries (target indices)
- `Active` lists active targets as `fwmark(index)` — each fwmark maps to a policy routing rule that forwards traffic to the target Pod IP. Different DGs use different fwmark ranges (e.g., 5000+ vs 6024+) based on their DG ID offset

### Endpoint not programmed as an NFQLB target

If an endpoint is in the LoadBalancerEndpointSlice but its identifier is missing from `Active`, check whether it is eligible for traffic. The LB logs a summary at the end of each successful target reconcile:

```bash
kubectl logs -n <ns> <sllbr-pod> -c loadbalancer | grep 'Reconciled targets'
```

The line reports `count` (activated targets), `ineligible` (endpoints filtered out) and `eligibilityRule`: `default` when the DistributionGroup has no `trafficEligibility`, otherwise `trafficEligibility`, in which case the applied criteria are logged under the `trafficEligibility` key. Compare the endpoint's conditions with the DistributionGroup's criteria:

```bash
kubectl get lbeslice -n <ns> -l meridio-2.nordix.org/distribution-group=<dg-name> \
  -o jsonpath='{range .items[*].spec.endpoints[*]}{.target.name}{" id="}{.identifier}{" serving="}{.conditions.serving}{" terminating="}{.conditions.terminating}{"\n"}{end}'
kubectl get distributiongroup -n <ns> <dg-name> -o jsonpath='{.spec.trafficEligibility}'
```

An empty output for `trafficEligibility` means the default rule applies (`serving` true and `terminating` false). The semantics of `trafficEligibility` are described in [Traffic Eligibility](../controllers/distributiongroup.md#traffic-eligibility). An eligible endpoint without an `identifier` is not programmed either.

### Check NFQLB flows

```bash
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- nfqlb flow-list
```

Example output:
```json
[{
  "name": "test-route-indirect",
  "priority": 2,
  "protocols": [ "udp" ],
  "dests": [
    "::ffff:50.0.0.1/128"
  ],
  "matches_count": 289,
  "user_ref": "m-test-backend-indirect"
},
{
  "name": "test-route",
  "priority": 1,
  "protocols": [ "tcp" ],
  "dests": [
    "::ffff:20.0.0.1/128",
    "::ffff:20.0.0.2/128",
    "::ffff:40.0.0.1/128",
    "2000::1/128",
    "3000::1/128"
  ],
  "matches_count": 1923,
  "user_ref": "m-test-backend"
}]
```

Each flow corresponds to an L34Route. The `name` is the L34Route name, `user_ref` is the NFQLB shared memory segment the flow targets (`m-` + the DistributionGroup name), `dests` are the VIPs from `destinationCIDRs` (IPv4 shown as IPv4-mapped IPv6), and `matches_count` tracks how many packets matched this flow.

### Check fwmark routing to targets

```bash
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- ip rule
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- ip route show table <fwmark>
```

Each active target per DistributionGroup should have:
- An `ip rule` entry: `from all fwmark <fwmark> lookup <table>`
- A route in the corresponding table: `default via <target-ip> dev <interface>`

Verify target IPs are reachable:
```bash
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- ping -c1 -W1 <target-ip>
```
Note: `ping` requires `NET_RAW` and `allowPrivilegeEscalation: true` as explained. Alternatively, use nsenter instead.

## Network Sidecar

The sidecar runs in application Pods and configures VIPs and source-based routing based on the EndpointNetworkConfiguration (ENC) CR.

### Prerequisites

Application Pods must be attached to the same secondary network(s) as the LB Pods (e.g., via Multus NAD annotations). Meridio-2 does not provision or manage secondary network connectivity — it assumes the network is already in place. If a Pod is not attached to the expected network, the sidecar will fail to find a matching interface and the DistributionGroup controller will not include the Pod in LoadBalancerEndpointSlices.

The sidecar container requires `NET_ADMIN` capability for netlink operations (adding VIPs, configuring routing rules and tables). This must be set in the application Pod's sidecar container spec:
```yaml
securityContext:
  capabilities:
    add:
    - NET_ADMIN
```
Without this capability, the sidecar container will fail to start.

### Check ENC exists for the Pod

```bash
kubectl get enc -n <ns> <pod-name> -o yaml
```

The ENC should exist with the same name as the Pod and contain `gateways` with domains, VIPs, and next-hops.

If the ENC is missing:
- Check the Pod matches a DistributionGroup selector
- Check the DG references a Gateway (via parentRefs or L34Route)
- Check the Gateway has `Accepted=True` condition

### Check VIPs on the interface

```bash
kubectl exec -n <ns> <pod> -c <sidecar> -- ip addr show
```

VIPs should appear as /32 (IPv4) or /128 (IPv6) addresses on the secondary interface.

### Check source-based routing rules

```bash
kubectl exec -n <ns> <pod> -c <sidecar> -- ip rule
```

Expected: rules for each VIP pointing to a routing table in the 50000–55000 range.

### Check ECMP routes to LB Pods

```bash
kubectl exec -n <ns> <pod> -c <sidecar> -- ip route show table <table-id>
```

Expected: default route with next-hops pointing to SLLBR Pod IPs (ECMP if multiple LB Pods).

### IPv6 target cannot resolve its LB next hop

Symptom: over IPv6, VIP-sourced traffic from some application Pods behind an LB fails while it works from others. This covers connections the Pods initiate (client use cases) as well as their replies to inbound connections. IPv4 is not affected. The failing packets never leave the Pod. The failures can be transient (see the router reachability probe below), and with several LB replicas they can be limited to the flows that use an unresolved LB.

Check the neighbor entry for the LB next hop in a failing Pod:

```bash
kubectl exec -n <ns> <pod> -c <sidecar> -- ip -6 neigh show dev <interface>
```

A next hop stuck in `INCOMPLETE` or `FAILED` matches this problem. When a Pod resolves its next hop while sending from the VIP (including a reply to inbound traffic), the linux kernel sources the Neighbor Solicitation from the VIP, so the LB's Neighbor Advertisement is addressed to the VIP. Older LB versions (up to v0.0.10) queued all ICMPv6 to VIPs to NFQLB in the `output` chain, which load-balanced the Advertisement to one target instead of the soliciting Pod. A growing counter on the IPv6 `output` rule (see [Check nftables](#check-nftables)) without an `icmpv6 type { ... }` match confirms an affected LB.

On an affected LB the failure is intermittent: some application Pods resolve their LB next hop anyway, others stay stuck. This depends on a second kernel mechanism in the application Pod, the router reachability probe:

- When IPv6 forwarding is disabled in the application Pod (`net.ipv6.conf.all.forwarding=0`, the default) and the node kernel is built with `CONFIG_IPV6_ROUTER_PREF`, sending a packet through an unresolved LB next hop can trigger an extra Neighbor Solicitation. It is sourced from the application Pod's link-local address, not from the VIP, so the LB's Neighbor Advertisement goes straight back to that Pod and the next hop resolves.
- The probe is rate-limited per route by `net.ipv6.conf.<interface>.router_probe_interval` in the application Pod (default 60 s), and a newly created route counts as just probed. The sidecar creates the route via the LB when it configures the Pod, so an application that starts sending within that interval gets no probe.
- Once the application Pod has an `INCOMPLETE` or `FAILED` entry for the LB next hop, it probes only if the entry has not changed for `router_probe_interval`. Every new resolution attempt changes the entry, so an application Pod that keeps sending from the VIP through that next hop can stay stuck indefinitely. `FAILED` entries are only garbage-collected when the node-wide IPv6 neighbor table holds at least `net.ipv6.neigh.default.gc_thresh1` entries (default 128); after that, the next packet can probe.
- With several LB replicas, the application Pod's route has one next hop per LB. Route selection skips a next hop whose entry is `FAILED`, so return traffic moves to an LB the Pod did resolve. Since no traffic refreshes the skipped entry any more, the probe resolves it after `router_probe_interval`. With a single LB, or when the Pod resolved no LB, it has no next hop to fall back to.

Upgrading the LB is the fix. Until then, an application Pod recovers if it stops sending from the VIP for longer than `router_probe_interval`: the next packet then triggers a probe. Deleting the stuck entry in the application Pod's network namespace (for example with `nsenter` on the node) also lets the next packet probe, provided the route is older than `router_probe_interval` and no probe was sent on it during that interval.

### Sidecar in backoff

If the sidecar logs show repeated `InterfaceNotFoundError`, the ENC contains a domain for a subnet where the Pod has no matching interface. This triggers exponential backoff retries. Check:
- Pod's Multus network-status annotation matches the GatewayConfiguration internalSubnets
- The secondary interface exists and has an IP in the expected subnet

## Gateway and CRD Status

### Check Gateway status

```bash
kubectl get gateway -n <ns> <name> -o yaml
```

Inspect conditions:
```bash
kubectl get gateway -n <ns> <name> -o jsonpath='{.status.conditions}' | jq .
```

Two condition types are used (per Gateway API GEP-1364):

**`Accepted`** — indicates whether the Gateway configuration is valid:
- `Accepted=True`, reason `Accepted` — GatewayClass matches the controller and GatewayConfiguration is valid. Message: `"Gateway accepted by <controller-name>"`.
- `Accepted=False`, reason `InvalidParameters` — validation failed. The message describes the specific issue (e.g., missing GatewayConfiguration, invalid template, bad network attachment config).
- `Accepted=Unknown`, reason `Pending` — the Gateway is not managed by any controller. Message: `"Waiting for controller"`. Common causes:
  - No GatewayClass exists with `spec.controllerName` matching the controller-manager's `--controller-name` (default: `meridio-2.nordix.org/gateway-controller`). The Gateway's `spec.gatewayClassName` must reference a GatewayClass whose `controllerName` matches. Without a matching GatewayClass, no controller will claim the Gateway.
  - The controller released a previously managed Gateway (e.g., `gatewayClassName` was changed to a different GatewayClass).

**`Programmed`** — indicates whether the LB Deployment has been reconciled:
- `Programmed=True`, reason `Programmed` — LB Deployment has been created or updated successfully. Message: `"LB Deployment workload reconciled (Pods may still be initializing)"`.
- `Programmed=False`, reason `Invalid` — a permanent error prevented Deployment creation (e.g., name collision with an existing Deployment not owned by this Gateway). The message describes the error.

`status.addresses` should list VIPs from L34Routes. If empty, check that L34Routes exist with `parentRefs` pointing to this Gateway and that `destinationCIDRs` are set.

### Check DistributionGroup status

```bash
kubectl get distg -n <ns> -o wide
```

Inspect conditions:
```bash
kubectl get distg -n <ns> <dg-name> -o jsonpath='{.status.conditions}' | jq .
```

Two condition types are used:

**`Available`** — indicates whether the DG has active endpoints:
- `Available=True`, reason `EndpointsAvailable` — LoadBalancerEndpointSlices have been reconciled with at least one endpoint.
- `Available=False`, reason `NoEndpoints` — no endpoints are available. The `message` field explains why:
  - `"No Pods match selector"` — no Pods match the DG's label selector.
  - `"No Gateways reference this DistributionGroup"` — no L34Route links this DG to a Gateway (check `parentRefs` or L34Route `backendRefs`).
  - `"No accepted Gateways found"` — referenced Gateways don't have `Accepted=True` (Gateway may not exist or GatewayConfiguration is invalid).
  - `"No network context available"` — the GatewayConfiguration has no `internalSubnets` configured.
  - `"No endpoints available"` — Pods exist but none have an IP matching the network subnets.
- `Available=False`, reason `MultipleGateways` — the DG is referenced by more than one accepted Gateway. Reconciliation is skipped until the conflict is resolved.

**`CapacityExceeded`** (Maglev only) — present only when the number of matching Pods exceeds `maxEndpoints`:
- `CapacityExceeded=True`, reason `MaglevCapacityExceeded` — some Pods were excluded from LoadBalancerEndpointSlices because the Maglev table is full. The message lists affected networks with counts (e.g., `"10.0.0.0/24: 5/37 pods excluded (32 capacity)"`).
- Absent — capacity is sufficient; all matching Pods have Maglev IDs assigned.

### Check LoadBalancerEndpointSlices

List LoadBalancerEndpointSlices for a DistributionGroup:
```bash
kubectl get lbeslice -n <ns> -l meridio-2.nordix.org/distribution-group=<dg-name>
```

Inspect details (a DG may own multiple slices when exceeding the max endpoints per slice limit):
```bash
kubectl get lbeslice -n <ns> -l meridio-2.nordix.org/distribution-group=<dg-name> -o yaml
```

Each LoadBalancerEndpointSlice has:
- `spec.distributionGroupName` — the owning DistributionGroup name
- `spec.gatewayRef` — the Gateway this slice is scoped to (name + namespace)
- OwnerReference pointing to the DistributionGroup (ensures GC on DG deletion)
- Label `meridio-2.nordix.org/distribution-group` — convenience label for kubectl filtering

Dual-stack endpoints are co-located in a single entry (no per-family split). Each endpoint should have:
- `spec.endpoints[].target` — Pod name and UID
- `spec.endpoints[].addresses` — list of IPs with family annotation (e.g., `[{ip: "10.0.0.5", family: "IPv4"}, {ip: "fd00::5", family: "IPv6"}]`)
- `spec.endpoints[].conditions.serving` / `spec.endpoints[].conditions.terminating` — the endpoint's state (the Pod's readiness, and whether it is being deleted). Whether the LB programs the endpoint depends on the DistributionGroup's `trafficEligibility` (default: `serving` is `true` and `terminating` is `false`).
- `spec.endpoints[].identifier` — Maglev slot index (e.g., `5`). This is the identifier used by the LB controller to activate targets in the NFQLB shared memory instance

If LoadBalancerEndpointSlices are missing:
- Check the DistributionGroup status conditions for the specific reason (see "Check DistributionGroup status" above)
- Verify Pods have the expected secondary network IP via Multus annotation: `kubectl get pod <name> -o jsonpath='{.metadata.annotations.k8s\.v1\.cni\.cncf\.io/network-status}'`
- Verify the Pod IP falls within a `GatewayConfiguration.spec.internalSubnets` CIDR

### Verify GatewayConfiguration network setup

If traffic is not flowing, verify that both external and internal networks are correctly configured in the GatewayConfiguration:

```bash
kubectl get gatewayconfiguration -n <ns> <name> -o yaml
```

Check:
- `spec.networkAttachments` — lists the secondary network interfaces (NADs) attached to LB Pods. Must include both the external interface (towards the gateway router) and the internal interface(s) (towards application Pods). Network attachments may also be defined in the LB deployment template; the GatewayConfiguration entries are merged on top.
- `spec.internalSubnets` — lists the CIDRs of the internal network(s) where application Pod IPs reside. Used by the DistributionGroup controller to select the correct Pod IP when building LoadBalancerEndpointSlices. Must cover all application Pod secondary IPs.

Missing or misconfigured entries here are a common cause of traffic issues even when all resources show healthy status.
