# Prerequisites

The software Meridio-2 needs to run, and the features it needs from that
software. For a working setup without installing any of this by hand, see
[INSTALL.md](INSTALL.md).

How to read the version columns:

- **Minimum** is a version below which Meridio-2 is known not to work. "None
  determined" means nobody has established one, not that every version works.
- **Tested with** is the version the project's CI and e2e harness uses. Anything
  else is untested.

## Cluster components

| Component | Minimum | Tested with | What Meridio-2 needs from it |
|-----------|---------|-------------|------------------------------|
| Kubernetes | 1.31 | 1.31.6 and 1.32.2 (CI e2e, every suite on both) | CEL `isCIDR()`, `cidr().prefixLength()` and `ip().family()` in the CRD validation rules. Kubernetes 1.30.0 rejects the `GatewayConfiguration`, `GatewayRouter`, `L34Route` and `EndpointNetworkConfiguration` CRDs because it lacks these functions. |
| [Gateway API](https://gateway-api.sigs.k8s.io/) CRDs | None determined | v1.5.0 (standard channel) | `GatewayClass`, `Gateway` and the other standard-channel kinds. The Go API module is v1.4.1 (`go.mod`). |
| [cert-manager](https://cert-manager.io/) | None determined | v1.16.2 | Serving certificates for the controller-manager webhooks. |
| [Multus CNI](https://github.com/k8snetworkplumbingwg/multus-cni) | None determined | v4.1.2 | Secondary interfaces on LB and application Pods, and the `k8s.v1.cni.cncf.io/network-status` Pod annotation, from which the controllers read each Pod's secondary IPs. |
| [CNI plugins](https://github.com/containernetworking/plugins) | None determined | the set installed by the e2e harness | `macvlan` (the interface type the example attachments use) and `tuning`, which sets the sysctls the LB needs (see [Gateway controller](controllers/gateway.md)). The examples also use `vlan`, `bridge` and `dummy` in specific scenarios. |
| IPAM CNI plugin | None determined | [Whereabouts](https://github.com/k8snetworkplumbingwg/whereabouts) v0.8.0 | IP allocation on the secondary network. Whereabouts is what the examples use; other IPAM plugins are untested. |

The `make deploy` target and the e2e harness install cert-manager and the
Gateway API CRDs at the versions above if they are missing; the harness also
installs Multus, the CNI plugins and Whereabouts.

## Node requirements

The LB Pods and the application Pods' network sidecar program the kernel of the
node they run on, so the node kernel and the container runtime matter.

### Linux kernel

There is no general minimum kernel version; none has been determined. The
data plane uses the following kernel features, derived from reading the code
(`internal/nftables`, `internal/nfqlb`, `internal/bird`,
`internal/controller/sidecar`), not from a tested kernel matrix:

| Feature | Used for | Typical kernel option |
|---------|----------|-----------------------|
| nf_tables, `inet` family tables, `route` chains, interval sets, counters and the `queue` statement | VIP matching, queueing VIP traffic to userspace, drop accounting | `CONFIG_NF_TABLES`, `CONFIG_NF_TABLES_INET`, `CONFIG_NFT_QUEUE`, `CONFIG_NFT_COUNTER` |
| Netfilter queue | The load balancer (nfqlb) receives packets over `nfnetlink_queue` and the LB reads `/proc/net/netfilter/nfnetlink_queue` for metrics | `CONFIG_NETFILTER_NETLINK_QUEUE` |
| Policy routing for IPv4 and IPv6 (fwmark and source rules, per-rule tables) | Steering packets to the selected target; source-based routing in application Pods | `CONFIG_IP_MULTIPLE_TABLES`, `CONFIG_IPV6_MULTIPLE_TABLES` |
| Multipath (ECMP) routes | Spreading return traffic over several LBs | `CONFIG_IP_ROUTE_MULTIPATH` |
| The `fwmark_reflect` sysctls | PMTU discovery for traffic to VIPs | none (part of the IPv4/IPv6 stack) |
| IPv6 | Only if IPv6 or dual-stack Gateways are used | `CONFIG_IPV6` |
| **TCP-AO** | Only if a GatewayRouter uses `type: TCPAO` | `CONFIG_TCP_AO`, Linux **6.7** or newer |
| TCP MD5 signatures | Only if a GatewayRouter uses the deprecated `type: MD5` | `CONFIG_TCP_MD5SIG` |

The TCP-AO requirement comes from upstream Linux, not from this project's
tests: `CONFIG_TCP_AO` first appears in v6.7 (not in v6.6) and depends on a
64-bit kernel with IPv6 not built as a module. See the
[kernel documentation](https://docs.kernel.org/networking/tcp_ao.html).

The required sysctls are listed in
[Gateway controller](controllers/gateway.md); they are not set by Meridio-2.

### Container runtime and Pod security

- **Capabilities.** The Pods need capabilities beyond the container runtime's
  default set:

  | Container | Capabilities |
  |-----------|--------------|
  | `loadbalancer` (LB Pod) | `NET_ADMIN`, `IPC_LOCK` and `IPC_OWNER` (nfqlb locks its shared memory and manages its lifecycle) |
  | `router` (LB Pod) | `NET_ADMIN`, `NET_BIND_SERVICE`, `NET_RAW` |
  | `network-sidecar` (application Pod) | `NET_ADMIN` |

  All containers run as non-root; the capabilities are added on the container
  (`config/templates/lb-deployment.yaml`) and as file capabilities in the
  images. Kubernetes Pod Security Admission only allows `NET_ADMIN`, `NET_RAW`,
  `IPC_LOCK` and `IPC_OWNER` at the `privileged` level, so the namespaces of LB Pods and
  of application Pods with the sidecar must permit that level.
- **CPU architecture.** The router image builds BIRD with explicit baselines
  for `amd64` and `arm64`; other architectures are untested.

## Components bundled in the images

You do not install these; they are pinned in the Dockerfiles under `build/`.
They matter when you build or replace an image.

| Component | Version | Where | Notes |
|-----------|---------|-------|-------|
| [BIRD](https://bird.network.cz/) | 3.3.2 | `build/router/Dockerfile` (`BIRD_VERSION`) | Built from source because no Alpine release packages it. 3.3.1 or newer is needed for the full set of TCP-AO MAC algorithms in the GatewayRouter API, such as `cmac aes128`. Per the BIRD release notes, TCP-AO support reached the 3.x series in 3.1.0. BIRD 3.3.2 fixes null-byte handling in authentication keys. |
| [nfqlb](https://github.com/Nordix/nfqueue-loadbalancer) | 1.2.0 | `build/stateless-load-balancer/Dockerfile` | Built with libmnl 1.0.4. It limits an L34Route to 32 CIDRs per field and about 85 ports; see [Constraints and limitations](operations/constraints-and-limitations.md). |
| nftables (`nft`), iproute2 | Alpine 3.22 packages | `build/stateless-load-balancer/Dockerfile` | The Meridio-2 binaries program nftables and routing over netlink and do not invoke these tools; they are in the image for debugging. |
| Alpine Linux | 3.22 (the router image tracks the latest `alpine`) | `build/*/Dockerfile` | Base image. |
