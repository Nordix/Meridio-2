# LoadBalancer Controller

## Overview

The LoadBalancer controller manages NFQLB (nfqueue-loadbalancer) instances for traffic distribution within a Gateway. It watches **DistributionGroup** as its primary resource — mirroring the Kubernetes Service/kube-proxy pattern — and creates corresponding NFQLB shared-memory instances, configures policy routing, nftables rules, and readiness signaling.

The controller runs inside the `stateless-load-balancer` container in each LB Pod (one Pod per Gateway).

## Architecture

### Deployment Model

**One SLLB Pod per Gateway**, containing 2 containers:
- `stateless-load-balancer` — runs the LoadBalancer controller
- `router` — runs Bird3 for BGP/routing protocol advertisement

### NFQLB Architecture

**One NFQLB process per container**, started in `flowlb` mode:

```bash
nfqlb flowlb --queue=0:3 --qlength=1024 --promiscuous_ping
```

This single process manages **multiple shared-memory LB instances** (one per DistributionGroup). Each instance is a shared memory region, not a separate process:

```bash
nfqlb init --shm=<name> --M=<m> --N=<n> --ownfw=0
```

### Detailed Flow

```
                          ┌──────────────────────────────────────────────────────────┐
                          │ SLLB Pod (per Gateway)                                   │
                          │                                                          │
                          │  ┌────────────────────────────────────────────────────┐  │
  Incoming VIP traffic    │  │ stateless-load-balancer container                  │  │
  ──────────────────────► │  │                                                     │  │
                          │  │  nftables (prerouting)                             │  │
                          │  │  ├─ Match VIP → queue to nfqueue 0-3              │  │
                          │  │  │                                                 │  │
                          │  │  ▼                                                 │  │
                          │  │  nfqlb flowlb (single process)                    │  │
                          │  │  ├─ Reads shared memory instances                  │  │
                          │  │  ├─ Maglev hash → selects target                  │  │
                          │  │  ├─ Sets fwmark on packet                         │  │
                          │  │  ├─ No flow match → fwmark 5000 (nolb)            │  │
                          │  │  └─ No targets    → fwmark 5001 (notargets)       │  │
                          │  │                                                     │  │
                          │  │  nftables drop-accounting (prerouting, prio+1)     │  │
                          │  │  ├─ fwmark 5000 → counter + drop                  │  │
                          │  │  └─ fwmark 5001 → counter + drop                  │  │
                          │  │                                                     │  │
                          │  │  Policy routing (ip rule / ip route)               │  │
                          │  │  ├─ fwmark 5002 → table 5002 → via target-1       │  │
                          │  │  ├─ fwmark 5003 → table 5003 → via target-2  ─────┼──┼──► net1 (macvlan)
                          │  │  └─ fwmark 5004 → table 5004 → via target-3       │  │    to targets
                          │  │                                                     │  │
                          │  │  LoadBalancer Controller                           │  │
                          │  │  ├─ Watches DistributionGroups, L34Routes,         │  │
                          │  │  │  LoadBalancerEndpointSlices, Gateways            │  │
                          │  │  ├─ Creates/deletes shared-memory instances        │  │
                          │  │  ├─ Configures nftables VIP rules                 │  │
                          │  │  ├─ Configures policy routing per target           │  │
                          │  │  └─ Writes readiness files                        │  │
                          │  └────────────────────────────────────────────────────┘  │
                          │                                                          │
                          │  ┌────────────────────────────────────────────────────┐  │
                          │  │ router container (Bird3)                           │  │
                          │  │  ├─ Reads readiness files from shared volume       │  │
                          │  │  └─ Advertises VIPs via BGP when ready             │  │
                          │  └────────────────────────────────────────────────────┘  │
                          └──────────────────────────────────────────────────────────┘
```

### Architectural Analogy

The controller mirrors the Kubernetes Service/kube-proxy architectural pattern:

```
┌─────────────────────────────────┬──────────────────────────────────────────────┐
│ Kubernetes                      │ Meridio-2                                    │
├─────────────────────────────────┼──────────────────────────────────────────────┤
│ Service (abstract LB)           │ DistributionGroup (abstract LB)              │
│ EndpointSlice (backends)        │ LoadBalancerEndpointSlice (backends)         │
│ kube-proxy (per-node agent)     │ LB controller (per-Gateway agent)            │
│ Watches: Service (primary)      │ Watches: DistributionGroup (primary)         │
│ Implements: iptables/ipvs       │ Implements: NFQLB (Maglev)                   │
└─────────────────────────────────┴──────────────────────────────────────────────┘
```

**Key insight**: kube-proxy watches **Service** (not Node), even though it runs per-node. Similarly, the LoadBalancer controller watches **DistributionGroup** (not Gateway), even though it runs per-Gateway.

## Design Principles

- **No finalizers**: In-memory state only (shared memory, policy routes, nftables). DistributionGroup deletion triggers cleanup via the NotFound path — no external resources require finalization.
- **Reconcile loop is authoritative**: Mappers enqueue broadly, reconcile decides via `belongsToGateway()`. Multiple Gateways coexist without interference.
- **Idempotent reconciliation**: Safe to run multiple times. `RouteReplace` and `ensureRule` are idempotent kernel operations.
- **DistributionGroup as primary resource**: Mirrors kube-proxy/Service pattern (see ADR-001). Each DG maps 1:1 with an NFQLB shared-memory instance.
- **Stateless on restart**: `CleanupStaleRules` at startup removes all policy routing fwmark rules >= `fwmarkBase+2` (per-target marks), then the first reconcile rebuilds state from LoadBalancerEndpointSlices. No persistent storage required. The drop-accounting marks (nolb/notargets at `fwmarkBase+0/+1`) are managed by nftables, not policy routing.

## Resource Relationships

```
DistributionGroup
├── spec.parentRefs → Gateway (direct reference, checked first by belongsToGateway)
├── spec.selector → Pods (label matching, managed by DG controller)
├── spec.maglev.maxEndpoints → NFQLB N parameter
└── (indirect) ← L34Route.backendRefs → DistributionGroup

L34Route
├── spec.parentRefs → Gateway (determines which LB controller handles it)
├── spec.backendRefs → DistributionGroup (links to NFQLB instance)
├── spec.destinationCIDRs → VIP addresses (for nftables and flows)
├── spec.sourceCIDRs → flow match criteria (source filtering)
├── spec.protocols → flow match criteria
├── spec.priority → flow priority
├── spec.destinationPorts → flow match criteria (port filtering)
├── spec.sourcePorts → flow match criteria (port filtering)
└── spec.byteMatches → flow match criteria (L4 header byte patterns)

Gateway
└── status.addresses → VIP addresses (aggregated from L34Routes)

LoadBalancerEndpointSlice (owned by DistributionGroup)
├── spec.distributionGroupName → DG name
├── spec.gatewayRef → Gateway (name + namespace)
├── spec.endpoints[].target → Pod (name + UID)
├── spec.endpoints[].addresses[] → IP + family
├── spec.endpoints[].identifier → Maglev slot index
└── spec.endpoints[].conditions → endpoint state (serving, terminating)

NFQLB Instance (in-memory, per DistributionGroup)
├── shared memory: /dev/shm/<instance-name>
├── targets → activated endpoints with fwmarks
└── flows → traffic classification rules from L34Routes

Policy Routes (kernel state, per target)
├── ip rule: fwmark <fwmark> → table <fwmark>
└── ip route: default via <target-ip> table <fwmark>

nftables (shared across all DGs in this LB Pod)
├── VIP sets (IPv4 + IPv6)
├── prerouting chain: VIP traffic → nfqueue
├── drop-accounting chain (prerouting, prio+1): count and drop no-flow / no-targets marks
├── output chain: local ICMP to VIPs (IPv6: errors and Echo only) → nfqueue
├── snat-local chain: PMTU ICMP source → VIP
└── primary-egress-guard-forward chain: count and drop forwarded packets leaving on the primary interface
```

## Reconciliation Flow

### 1. Fetch DistributionGroup

- Return early if not found → `cleanupDistributionGroup()`:
  - Delete NFQLB shared-memory instance
  - Remove readiness file
  - Clean targets/flows from in-memory tracking state

### 2. Check Gateway Ownership

- Call `belongsToGateway()`:
  1. **Direct parentRefs**: Check `DistributionGroup.Spec.ParentRefs` — if any entry references this controller's Gateway (by group, kind, name, namespace), return true immediately
  2. **Indirect via L34Routes**: List L34Routes in GatewayNamespace, check if any L34Route has both:
     - `parentRefs` referencing this controller's Gateway (by name)
     - `backendRefs` referencing this DistributionGroup (by name, group, kind)
- Skip reconciliation if DG doesn't belong to this Gateway
- If previously managed (instance exists in memory) but no longer belongs → `cleanupDistributionGroup()`

**Why two ownership paths:** A DistributionGroup can reference a Gateway directly via `parentRefs`, or be connected indirectly through L34Routes that bind DG to Gateway. Both are valid.

### 3. Reconcile NFQLB Instance

- Create if not exists: `nfqlb init --ownfw=0 --shm=<name> --M=<m> --N=<n>`
  - `--ownfw=0`: disabled (no fwmark reserved for LB's own traffic); hardcoded constant
  - **M** (Maglev table size): `maxEndpoints × 100`
  - **N** (max endpoints): from `DistributionGroup.Spec.Maglev.MaxEndpoints` (default: 102)
  - **Offset**: dynamically allocated contiguous range starting from `fwmarkBase+2` (default 5002 with `--fwmark-base=5000`)
- Skip if instance already exists (idempotent)
- Track in `controller.instances` map

**Why M = maxEndpoints × 100:** Maglev hashing requires a large lookup table relative to the endpoint count for uniform distribution. The 100× multiplier provides sufficient table slots for consistent hashing quality even with frequent endpoint changes.

### 4. Reconcile Targets

- List LoadBalancerEndpointSlices via field indexers (`spec.distributionGroupName` + `spec.gatewayRef.name`)
- Filter to slices owned by this DistributionGroup (ownerReference check — defends against manually-created slices and stale slices from a previous DG incarnation with the same name but different UID)
- Sort by name for deterministic processing
- Extract target identifiers from `endpoint.Identifier` (int pointer, Maglev slot index)
- Extract target IPs from `endpoint.Addresses[].IP`
- Filter to eligible endpoints (`endpointEligible`): the DG's `spec.trafficEligibility` when set, otherwise the default rule `conditions.serving && !conditions.terminating`. See [Traffic Eligibility](distributiongroup.md#traffic-eligibility)
- First occurrence of an identifier wins (duplicates across slices during transients are logged and skipped)

**Deactivate removed targets:**
- `Instance.DeleteTarget(identifier)` — deactivates in shared memory + deletes policy routes

**Activate/update desired targets:**
- `Instance.AddTarget(ips, identifier)` — creates policy routes (`RouteReplace` + `ensureRule`), then activates in shared memory
- For existing targets: re-applies routes idempotently (drift recovery)
- For IP changes (Pod reschedule): cleans old neighbor entries, removes old routes, creates new routes
- For broken targets: full retry — re-applies policy routes AND re-activates in nfqlb shared memory (see [Broken Target Semantics](#broken-target-semantics))

**Readiness signaling:**
- Create readiness file when at least one target successfully activated
- Remove readiness file when no targets remain
- Router controller reads these files to decide VIP advertisement via Bird3 (BGP)

**Track committed targets:** Stores desired ∪ failed-deletes for next reconcile retry.

### 5. Reconcile Flows

- List L34Routes matching this Gateway AND this DistributionGroup

**If no L34Routes found:** Delete all flows for this DG. The shared nftables VIP set is **not** cleared — it is synced from `Gateway.status.addresses` (shared across all DGs on the Gateway), so it must not be flushed just because one DG lost its routes. This only happens when L34Routes are explicitly removed — flows are never deleted based on endpoint availability.
- Delete removed flows from NFQLB instance
- Add/update flows: maps L34Route → `nfqlb.Flow` via `l34RouteFlow` adapter
- Configure the shared nftables VIP set from `Gateway.status.addresses` via `applyGatewayVIPs()`
  (which calls `getGatewayVIPs()` then `nftManager.SetVIPs()`). Flow configuration and VIP
  configuration are independent: flows are always attempted regardless of whether VIPs can be
  resolved. If the Gateway is not found, VIP configuration is skipped without error (the Gateway
  is watched and its creation re-enqueues affected DGs); other fetch/`SetVIPs` errors are returned.

**Flow naming:** The flow name is the L34Route's metadata name (e.g., `my-http-route`). The flow is bound to its NFQLB instance via the `--target` flag which receives the DistributionGroup name.

**CIDR count limit (data plane):** An L34Route's `destinationCIDRs`/`sourceCIDRs` are passed to nfqlb as `--dsts`/`--srcs`, and nfqlb accepts at most 32 CIDRs per field per flow (`MAX_CIDRS`). Exceeding it makes the flow-set command fail, so the flow is not programmed. The L34Route webhook rejects more than 32 CIDRs per field, so the effective limit is the data-plane cap rather than the CRD `MaxItems`. See [constraints-and-limitations.md](../operations/constraints-and-limitations.md) (LB Controller item on the CIDR count limit).

**Port count limit (data plane):** An L34Route's `sourcePorts`/`destinationPorts` are passed to nfqlb as a single comma-joined `--sports`/`--dports` value, which nfqlb copies with `strndupa(str, 1024)` and thus truncates at 1024 bytes (~85 port entries). The L34Route CRD allows `MaxItems=1000`, but the validating webhook rejects port sets whose joined form would exceed the nfqlb buffer, so the effective limit is the data-plane buffer, not the CRD. See [constraints-and-limitations.md](../operations/constraints-and-limitations.md) (LB Controller item on the port-string buffer). `byteMatches` has no such data-plane cap.

**Track flows:** Stored in `controller.flows` map for next reconcile comparison.

### 6. Return Result

- Return error for requeue on any failure (target activation, flow config, nftables)
- Return nil on success

## Watch Triggers

| Resource | Trigger | Mapper Function | Filtering Strategy |
|----------|---------|-----------------|-------------------|
| DistributionGroup | Create/Update/Delete | Direct (`.For()`) | None (all events) |
| LoadBalancerEndpointSlice | Create/Update/Delete | `endpointSliceEnqueue` | OwnerReference to DistributionGroup + `spec.gatewayRef` matches this Gateway |
| Gateway | Create/Update/Delete | `gatewayEnqueue` | Name matches controller's Gateway + discovers DGs via direct `parentRefs` and indirect L34Route `backendRefs` |
| L34Route | Create/Update/Delete | `l34RouteEnqueue` | Checks parentRefs for this Gateway AND backendRefs for DG kind |

### Filtering Strategy Rationale

- **LoadBalancerEndpointSlice mapper**: Checks namespace matches this Gateway's namespace, `spec.gatewayRef` matches this Gateway, and ownerReference points to a DistributionGroup. Enqueues the owning DG.
- **Gateway mapper**: Only triggers if Gateway name matches this controller's Gateway. Discovers DGs via both direct `spec.parentRefs` and indirectly via L34Route `backendRefs`. Deduplicates results.
- **L34Route mapper**: Checks both `parentRefs` (Gateway match) and `backendRefs` (DG kind). Enqueues each referenced DG.
- **All mappers enqueue broadly**: The reconcile loop makes the final decision via `belongsToGateway()`. This is simpler and more robust than pre-filtering in mappers.

## NFQLB Internals

The `internal/nfqlb` package manages the nfqlb process, shared memory instances, flow classification, target activation, and policy routing. Nftables VIP matching is managed externally via `internal/nftables.Manager`.

### Implementation Files

```
internal/nfqlb/
├── nfqlb.go       # NFQueueLoadBalancer struct, AddInstance, DeleteInstance, AddTarget, DeleteTarget, AddFlow, DeleteFlow
├── routing.go     # createPolicyRoute, deletePolicyRoute, ensureRule, CleanupStaleRules, cleanNeighbor
├── offset.go      # getOffset() dynamic allocation
├── validate.go    # Input validation for all CLI arguments
├── config.go      # nfqlbConfig, nfqlbInstanceConfig
├── option.go      # WithQueue, WithQLength, WithMaxTargets, WithNfqlbPath, WithFwmarkBase
└── const.go       # Constants and defaults
```

## NFQLB Instance Lifecycle

### Instance Creation

Called by `reconcileNFQLBInstance()` when a new DistributionGroup is first seen. The nfqlb shared memory instance provides the Maglev consistent hashing lookup table.

**Command:** `nfqlb init --ownfw=0 --shm=<name> --M=<m> --N=<n>`

**Parameters:**
- Instance name = DistributionGroup name
- `M` = `maxEndpoints × 100` (Maglev hash table size, via `maglevMMultiplier`)
- `N` = `maxEndpoints` from DG spec (default: 102)
- `--ownfw=0`: disabled (no fwmark reserved for LB's own traffic); hardcoded constant
- Offset dynamically allocated via `getOffset()` — finds first non-overlapping fwmark range

**Behavior:**
- Returns existing instance if already created (idempotent — checked in both the controller's `c.instances` map and `NFQueueLoadBalancer.instances`)
- Fails with error if the nfqlb process is not running (`running.Load() == false`)
- Validates name (alphanumeric, dash, underscore, dot; no leading dash; non-empty)
- Instance tracked in `NFQueueLoadBalancer.instances` map (protected by mutex)

### Instance Deletion

Called from `cleanupDistributionGroup()` when a DG no longer belongs to this Gateway or is deleted.

**Sequence:**
1. Remove instance from `nfqlb.instances` map (under `nfqlb.mu`)
2. `nfqlb delete --shm=<name>` — unlinks shared memory file
3. Deactivate all targets (with policy route cleanup via `deleteTargetNoLock`)
4. List all flows (`flow-list`) and delete those matching `user_ref == name`
5. Uses `errors.Join` for error accumulation — all cleanup attempted regardless of individual failures

## Offset Allocation

The offset determines the fwmark range for a DistributionGroup's targets.

### Formula

```
fwmark = identifier + instance.offset
```

Where:
- `identifier` = Maglev slot index from LoadBalancerEndpointSlice `endpoint.Identifier` field (`0` to `maxTargets-1`)
- `instance.offset` = dynamically allocated starting fwmark for this DG

**Key property:** `fwmark == routing table ID` — the same value is used for both the fwmark and the ip rule table, simplifying kernel configuration.

### Allocation Algorithm (`getOffset()`)

1. Start searching from `fwmarkBase+2` (default: 5002 with `--fwmark-base=5000`)
2. For each existing instance, check if candidate range `[offset, offset+maxTargets-1]` overlaps with `[instance.offset, instance.offset+instance.maxTargets-1]`
3. If overlap found, advance past that instance's range (`offset = instance.offset + instance.maxTargets`) and restart the search
4. First non-overlapping position wins
5. Capped at `maxOffset = 100000` — returns error if exceeded

Contiguous packing: ranges are sized by actual `maxTargets` per DG (not a fixed block size).

**Known limitation:** `maxOffset` is hardcoded and not configurable by users. Should be exposed via a CLI flag or `WithMaxOffset` option for clusters with many DistributionGroups.

**Fragmentation:** The allocation algorithm does not compact or defragment freed ranges. In deployments with aggressive DG churn and varied `maxEndpoints` values, fragmentation can exhaust the offset range earlier than the raw `maxOffset` ceiling would suggest — small gaps between allocations may be too small for new DGs with larger `maxEndpoints`.

### Example

```
DG-1 (maxTargets=32):  offset=5000, fwmarks 5000–5031
DG-2 (maxTargets=100): offset=5032, fwmarks 5032–5131
DG-3 (maxTargets=32):  offset=5132, fwmarks 5132–5163

If DG-2 is deleted: offset range 5032–5131 becomes available
New DG-4 (maxTargets=50): offset=5032, fwmarks 5032–5081 (reuses freed space)
```

## Target Management

### AddTarget (Activation)

Called on every reconcile for each desired target. The nfqlb layer handles idempotency — the controller calls `AddTarget` unconditionally for all desired targets.

**Sequence:**

1. **Validate inputs** (returns error immediately, does NOT mark target as broken):
   - IPs non-empty
   - Identifier in `[0, maxTargets)`
   - All IPs parseable via `net.ParseIP`

2. **Check existing state:**
   - Target exists with same IPs and is not broken → re-apply routes only (drift recovery), skip nfqlb activate
   - Target exists with different IPs → IP change path (Pod reschedule)
   - Target is new or in `broken` set → full activation path

3. **IP change handling** (only when target IPs differ from stored):
   - `cleanNeighbor` for all old IPs (flush stale ARP/NDP entries)
   - `deletePolicyRoute` for IPs no longer in the set

4. **Store new IPs** (`s.targets[identifier] = ips`) — committed regardless of whether subsequent steps succeed

5. **Create policy routes** (for all target IPs):
   - `ensureRule`: add ip rule only if not already present (prevents duplicate accumulation)
   - `netlink.RouteReplace`: atomically create or replace route in table (idempotent)
   - On `RouteReplace` failure: cleanup the rule to avoid orphaned rule pointing to empty table

6. **Activate in nfqlb shared memory** (only for new/broken targets):
   - `nfqlb activate --index=<id> --shm=<name> <fwmark>`
   - Writes fwmark into Maglev lookup table slot

7. **Broken target tracking** (applies to errors from steps 3–6, not validation):
   - On any error after lock: mark target as `broken` (will be retried with full activation on next reconcile)
   - On success: remove from `broken` set

### DeleteTarget (Deactivation)

1. `nfqlb deactivate --index=<id> --shm=<name>` — removes fwmark from Maglev table
2. Delete policy routes for all stored IPs
3. On error: keeps target in `broken` set; on success: removes from `targets` map

### Policy Routing Details

**Route creation (`createPolicyRoute`):**
```
ip rule add fwmark <fwmark> table <fwmark>      (ensureRule — skip if exists)
ip route replace default via <target-ip> table <fwmark>   (RouteReplace — idempotent)
```

**Route deletion (`deletePolicyRoute`):**
```
ip rule del fwmark <fwmark> table <fwmark>      (ignore ENOENT — already gone)
ip route del default via <target-ip> table <fwmark>   (ignore ESRCH — already gone)
```

**Why `RouteReplace` instead of `RouteAdd`:**
- Container restart: kernel state (rules/routes) survives but in-memory state is lost
- After `CleanupStaleRules` at startup removes everything, `RouteReplace` handles both fresh creation and stale route overwrite
- Single atomic operation — no need to check if route exists first

**Why `ensureRule` instead of `RuleAdd`:**
- Linux allows duplicate ip rules (same mark + table)
- Without ensureRule, every reconcile would accumulate another duplicate rule
- ensureRule scans existing rules and only adds if no match found (mark + table comparison)

**ARP/NDP cleanup (`cleanNeighbor`):**
- Only called when target IPs actually change (not on every reconcile)
- Scans all neighbors, deletes entries matching the old IP
- Prevents traffic going to stale MAC address after Pod reschedule

## Startup Recovery

**Problem:** On container restart, kernel state (ip rules, routing tables) survives but controller in-memory state (`instances`, `targets`, `flows`) is lost.

**Solution: Clean slate approach**

1. `CleanupStaleRules(fwmarkBase+2)` called in `NFQueueLoadBalancer.Start()`
2. Scans all ip rules in kernel (both IPv4 and IPv6 via `FAMILY_ALL`)
3. Removes any rule with `Mark >= fwmarkBase+2`
4. Deletes the routing table entry for each removed rule
5. After cleanup, in-memory state and kernel state are both empty
6. First reconcile cycle rebuilds everything from LoadBalancerEndpointSlices (source of truth)

**Why clean slate instead of state recovery:**
- LoadBalancerEndpointSlices are the authoritative source of truth (managed by DG controller)
- Rebuilding from scratch is simpler and more reliable than parsing kernel state to recover `instance → offset → target` mappings
- `RouteReplace` and `ensureRule` make rebuild safe (no duplicate rules, atomic route creation)
- Brief period after startup where targets are being re-added is acceptable (BGP reconvergence happens anyway during container restart)

**Caveat — nftables VIP set:** `CleanupStaleRules` clears only ip rules/routes, not the shared
nftables VIP set. That set lives in the kernel and can survive an ungraceful restart, while the
controller's in-memory `currentVIPs` starts empty. If the first reconcile's desired VIP set is
also empty, the change-detection skips the write and stale VIPs may linger in the set. This is
benign: NFQLB flows are also in-memory (gone after restart, so no flow matches a stale VIP) and
BGP stops advertising the VIP, so no traffic is drawn toward it until reconciliation rewrites the
set. See the note on `configureNftables`.

**nftables chains:** `Setup()` reuses an existing `meridio-lb` table and flushes each chain before
adding its rules, so a restart replaces the rules instead of duplicating them. Rule counters restart
from zero. A failed `Setup()` leaves the table as it is: on a restart, the previous instance's
rules (including the primary egress guard) stay in place, and the next start repairs a partially
applied setup.

## Error Handling

| Error Source | Example | Action | Requeue? |
|---|---|---|---|
| `belongsToGateway` | API server error listing L34Routes | Return error | Yes |
| `reconcileNFQLBInstance` | NFQLB process not running | Return error | Yes |
| `reconcileNFQLBInstance` | Offset range exhausted (>100000) | Return error | Yes (bug: should not requeue) |
| `reconcileTargets` | Missing identifier on endpoint | Log, skip endpoint | No (continues) |
| `reconcileTargets` | Netlink EPERM (missing NET_ADMIN) | Return accumulated errors | Yes |
| `reconcileTargets` | `nfqlb activate` fails | Mark target as broken, accumulate error | Yes |
| `AddTarget` | Route creation fails | Mark broken, cleanup rule, return error | Yes (via caller) |
| `reconcileFlows` | `nfqlb flow-set` fails | Log error, accumulate | Yes |
| `reconcileFlows` | `deleteAllFlows` fails (empty-routes path) | Log error, not propagated | No (retry would be in vain — see note) |
| `reconcileFlows` | Gateway not found (VIP config) | Log at V(1), skip VIP config | No (Gateway watch re-enqueues) |
| `reconcileFlows` | nftables SetVIPs fails / other Gateway fetch error | Return error | Yes |
| `cleanupDistributionGroup` | `nfqlb delete` fails | Log error, return error | Yes |
| `cleanupDistributionGroup` | Flow/target cleanup partial failure | `errors.Join`, return combined | Yes |

### Broken Target Semantics

- A target in the `broken` set means either route creation or nfqlb activation partially failed
- Next reconcile calls `AddTarget` again — the `broken` flag forces full activation (routes + nfqlb activate) instead of the route-only fast path
- Prevents targets stuck in inconsistent state (routes exist but not activated, or vice versa)
- On `DeleteTarget` failure, the target remains in `broken` — next reconcile retries deletion

### Error Accumulation Pattern

The controller uses `errors.Join` to accumulate errors during target/flow reconciliation rather than failing fast. This ensures:
- All targets are attempted even if some fail (partial progress)
- Failed deletions are tracked and retried
- The combined error is returned to trigger requeue

## Input Validation

All user-controlled inputs are validated before passing to `exec.Command`:

| Input | Validation Rule |
|---|---|
| Instance/flow names | Alphanumeric, dash, underscore, dot; no leading dash; non-empty |
| CIDRs | Must pass `net.ParseCIDR` |
| Port ranges | Numeric, 0–65535, start ≤ end |
| Protocols | Only `tcp`, `udp`, `sctp` |
| Target IPs | Must pass `net.ParseIP` |
| Target identifiers | Must be in `[0, maxTargets)` |
| Queue format | Validated via `getQueue` at construction |

While `exec.Command` passes args directly without a shell (no shell injection possible), validation prevents the nfqlb binary from receiving malformed input and provides clear error messages at the Go layer.

## nftables Rules

The nftables manager (`internal/nftables/manager.go`) creates and maintains packet filtering rules that steer VIP-destined traffic into the nfqueue for NFQLB processing, and guard forwarded traffic against leaking to the primary network.

### Table Structure

A single `inet` family table (`meridio-lb`) is shared across all DistributionGroups within one LB Pod:

```
table inet meridio-lb {
    set ipv4-vips { type ipv4_addr; flags interval; }
    set ipv6-vips { type ipv6_addr; flags interval; }

    chain prerouting { ... }
    chain drop-accounting { ... }
    chain output { ... }
    chain snat-local { ... }
    chain primary-egress-guard-forward { ... }
}
```

| Component | Name | Purpose |
|-----------|------|---------|
| Table | `meridio-lb` | Shared inet-family table for all rules |
| Set | `ipv4-vips` | Interval set of IPv4 VIP CIDRs |
| Set | `ipv6-vips` | Interval set of IPv6 VIP CIDRs |
| Chain | `prerouting` | Queues incoming VIP traffic to nfqueue |
| Chain | `drop-accounting` | Counts and drops packets NFQLB marked as no-flow or no-targets |
| Chain | `output` | Queues locally-originated ICMP/ICMPv6 to VIPs (IPv6: error messages, Echo Request and Echo Reply, not Neighbor Discovery) |
| Chain | `snat-local` | Rewrites PMTU ICMP source addresses |
| Chain | `primary-egress-guard-forward` | Counts and drops forwarded traffic egressing on the primary interface |

### Prerouting Chain

Hooks at `filter` priority in the prerouting path. Matches packets whose destination address is in the VIP set and queues them to nfqueue for NFQLB processing:

```
chain prerouting {
    type filter hook prerouting priority filter;

    # IPv4: queue VIP-destined traffic
    meta nfproto ipv4 ip daddr @ipv4-vips counter queue num 0-3

    # IPv6: queue VIP-destined traffic
    meta nfproto ipv6 ip6 daddr @ipv6-vips counter queue num 0-3
}
```

The queue number range (e.g., `0-3`) is configured at manager creation time via `NewManager(queueNum, queueTotal)`.

### Output Chain

Hooks at `filter` priority in the output path. Matches locally-originated ICMP/ICMPv6 packets destined to VIP addresses and queues them back through nfqueue, so that NFQLB steers them to a target instead of the LB routing them:

```
chain output {
    type filter hook output priority filter;

    # IPv4: ICMP to VIPs
    meta nfproto ipv4 meta l4proto icmp ip daddr @ipv4-vips counter queue num 0-3

    # IPv6: ICMPv6 error messages, Echo Request and Echo Reply to VIPs
    meta nfproto ipv6 ip6 daddr @ipv6-vips icmpv6 type { destination-unreachable, packet-too-big, time-exceeded, parameter-problem, echo-request, echo-reply } counter queue num 0-3
}
```

The queued messages are errors the LB generates for VIP-sourced packets it forwards on behalf of targets (for example Packet Too Big when the external MTU is smaller), Echo Reply to a VIP-sourced ping of an LB address, and Echo Request from the LB Pod to a VIP (for example an operator pinging the VIP), which a target answers as with IPv4. The latter only works when the LB Pod has a route covering the VIP, such as a default route on the primary network: the route lookup happens before the output chain, so without one the ping fails with "Network unreachable". NFQLB steers Destination Unreachable and Packet Too Big to the right target using the embedded original header. The other types are hashed on the outer addresses, so with several targets they can land on a different target than the one that sent the original packet.

IPv6 Neighbor Discovery is deliberately not queued. When an application Pod resolves its LB next hop for a packet it sends from a VIP (a connection it initiates, or a reply to inbound traffic), the kernel sources the Neighbor Solicitation from the VIP, so the LB's Neighbor Advertisement is addressed to the VIP. NFQLB runs with `--promiscuous_ping`, which matches any ICMPv6 other than Destination Unreachable and Packet Too Big to the highest priority flow covering the VIP, so a queued Advertisement would be load-balanced to some target rather than returned to the soliciting Pod. Left to the kernel, the Advertisement uses the neighbor entry created from the Solicitation and reaches the right Pod.

The LB keeps a single neighbor entry per VIP, shared by all application Pods behind it. If two application Pods' VIP-sourced Solicitations are processed at the same time on different CPUs, one of them can receive the other's Advertisement. The losing application Pod retransmits its Solicitation after RetransTimer (1 s). Solicitations an application Pod sends from its own address are not affected. IPv4 needs no exception because ARP does not traverse nftables.

### PMTU SNAT Chain (snat-local)

Hooks at `raw` priority in the output path with chain type `route` (allows the kernel to re-evaluate routing after source address rewrite). This chain rewrites the source address of locally generated ICMP "Fragmentation Needed" (type 3, code 4) and ICMPv6 "Packet Too Big" (type 2) messages so that external clients see the VIP as the source instead of the LB pod IP.

```
chain snat-local {
    type route hook output priority raw;

    # IPv4: Rewrite src of ICMP Frag Needed to VIP from encapsulated packet
    meta nfproto ipv4 meta l4proto icmp \
        meta mark != 0 \
        ip daddr != @ipv4-vips \
        ip saddr != @ipv4-vips \
        @th,0,8 == 3 @th,8,8 == 4 \
        @th,192,32 @ipv4-vips \
        counter \
        ip saddr set @th,192,32 \
        meta mark set 0

    # IPv6: Rewrite src of ICMPv6 Packet Too Big to VIP from encapsulated packet
    meta nfproto ipv6 meta l4proto icmpv6 \
        meta mark != 0 \
        ip6 daddr != @ipv6-vips \
        ip6 saddr != @ipv6-vips \
        @th,0,8 == 2 \
        @th,256,128 @ipv6-vips \
        counter \
        ip6 saddr set @th,256,128 \
        meta mark set 0
}
```

**Matching logic** (both IPv4 and IPv6):

1. Protocol must be ICMP/ICMPv6
2. Packet mark must be non-zero (confirms the original packet was processed by NFQLB — requires `net.ipv4.fwmark_reflect=1` and `net.ipv6.fwmark_reflect=1` sysctls)
3. Destination is NOT a VIP (avoids mangling ICMP destined to VIPs, which are handled by the output chain)
4. Source is NOT already a VIP (skip if already rewritten)
5. ICMP type/code matches Frag Needed (IPv4) or Packet Too Big (IPv6)
6. Encapsulated destination address (the original packet's destination) IS a VIP

**Action**: Overwrites the IP source address with the encapsulated destination (the VIP), then resets the packet mark to 0 to prevent policy-routing interference from target fwmark rules.

### Primary Egress Guard Chain (primary-egress-guard-forward)

Defense-in-depth safety net. Nothing in the LB legitimately forwards toward the primary (default CNI) network: VIP traffic goes to targets on secondary networks and return traffic leaves via the external secondary network. A forwarded packet that would egress on the primary interface fell through to the main table's default route, for example because a target's fwmark policy route is missing or stale, or because the VIP is not (yet) in the VIP sets. Instead of leaking silently, it is counted and dropped:

```
chain primary-egress-guard-forward {
    type filter hook forward priority filter; policy accept;
    meta oif <primary-ifindex> counter drop
}
```

The primary interface is the link holding the first Pod IP (`POD_IPS` from the downward API `status.podIPs`; its first entry equals `status.podIP`). It is resolved once at startup and is required: if `POD_IPS` is unset, or its first entry does not resolve to an interface, the LB fails to start. The gateway controller injects `POD_IPS` into the `loadbalancer` container if the template lacks it.

Design notes:
- The chain is on the data path of all load-balanced traffic, so the rule is a single ifindex compare (`meta oif`) with no ingress qualifier.
- Policy is `accept`; a `policy drop` chain in the shared table would break all other traffic.
- Locally generated traffic does not traverse the forward hook and is not covered (VIP-sourced local traffic is handled by the router's blackhole policy rules, see [Router Controller: Policy Routing](router.md#policy-routing)).

### VIP Set Management

VIPs are extracted from `Gateway.status.addresses` (only entries with `type: IPAddress`). The `SetVIPs()` method:

1. Deduplicates the input CIDRs
2. Splits into IPv4 and IPv6 lists
3. Flushes the existing set elements
4. Adds new elements atomically (flush + add in a single nftables transaction)

IPs without a prefix length are normalized to `/32` (IPv4) or `/128` (IPv6). The sets use interval encoding to support CIDR ranges.

### Lifecycle

| Operation | Effect |
|-----------|--------|
| `Setup()` | Creates table, sets, and all chains with rules; existing chains are flushed first (see [Startup Recovery](#startup-recovery)) |
| `SetVIPs(cidrs)` | Atomically replaces VIP set elements |
| `Cleanup()` | Deletes the entire table (removes all rules/sets). Not called by the LB: the table persists across container restarts, including after a failed `Setup()` |

## Flow Configuration

Flows map L34Route resources to `nfqlb flow-set` commands, defining traffic classification rules that determine which shared-memory LB instance handles each packet.

### Flow Naming

Flow names use the L34Route resource name directly:

```
flowName = <l34route-name>
```

The flow is associated to its target NFQLB instance (one per DistributionGroup) via the `--target` flag, which receives the DistributionGroup name.

### L34Route → nfqlb Flow Mapping

The `l34RouteFlow` adapter (`internal/controller/loadbalancer/flow_adapter.go`) maps L34Route spec fields to `nfqlb flow-set` CLI arguments:

| L34Route Spec Field | nfqlb Flag | Notes |
|---------------------|------------|-------|
| (route name) | `--name` | Flow identifier |
| (DistributionGroup name) | `--target` | Shared-memory instance to use |
| `spec.priority` | `--prio` | Flow matching priority |
| `spec.protocols` | `--protocols` | Comma-separated (e.g., `tcp,udp`) |
| `spec.destinationCIDRs` | `--dsts` | Omitted if nil |
| `spec.sourceCIDRs` | `--srcs` | Omitted if all CIDRs have `/0` mask (any-IP) |
| `spec.destinationPorts` | `--dports` | `"any"` is normalized to `0-65535`; omitted if the set covers all ports (`"any"`/`0-65535`) |
| `spec.sourcePorts` | `--sports` | `"any"` is normalized to `0-65535`; omitted if the set covers all ports (`"any"`/`0-65535`) |
| `spec.byteMatches` | `--match` | L4 header byte matching patterns |

**Example resulting command:**

```bash
nfqlb flow-set \
    --name=my-http-route \
    --target=my-distribution-group \
    --prio=1 \
    --protocols=tcp \
    --dsts=10.0.0.1/32,fd00::1/128 \
    --dports=80,443
```

### Port Conversion

The `"any"` port spelling (documented on the L34Route API as "all ports, 0-65535")
is converted to the explicit range `0-65535` in the `l34RouteFlow` adapter
(`anyPortToExplicitRange`) before it reaches nfqlb. This is required because
nfqlb's port parser only understands numeric ranges and would reject the literal
token `any`. Because any entry covering all ports means the whole set covers all
ports, a port set containing `"any"` (or an explicit `"0-65535"`) collapses to a
single `0-65535` element. That full-range port set then causes the
`--sports`/`--dports` flag to be omitted entirely (`anyPortRange`), so nfqlb
matches all ports. The common path — no full-range entry — returns the input
unchanged with no allocation. The `AnyPort` (`"any"`) and `MaxPortRange`
(`"0-65535"`) constants live in the `internal/nfqlb` package so the controller
(and other consumers) share a single definition of "all ports".

### VIP Aggregation

The `getGatewayVIPs()` function fetches VIP addresses to populate the nftables sets:

1. Reads the Gateway resource (`c.GatewayName` / `c.GatewayNamespace`)
2. Iterates `gateway.Status.Addresses`
3. Includes only entries where `type == IPAddressType`
4. Normalizes bare IPs to CIDR format:
   - IPv4 addresses → `/32` suffix
   - IPv6 addresses → `/128` suffix
5. Returns the list of CIDR strings for `SetVIPs()`

### configureNftables Optimization

The `configureNftables()` function avoids redundant nftables updates:

```go
func (c *Controller) configureNftables(ctx context.Context, distGroupName string, vips []string) error {
    // Skip if VIPs unchanged (order-independent comparison)
    if vipsEqual(c.currentVIPs, vips) {
        return nil
    }
    // Atomic update
    c.nftManager.SetVIPs(vips)
    c.currentVIPs = vips  // cache for next comparison
}
```

The `vipsEqual()` comparison is order-independent (uses map-based set comparison), so reordering of Gateway status addresses does not trigger unnecessary nftables flushes.

## Configuration

### Controller Flags

The `stateless-load-balancer` binary accepts the following flags:

| Flag | Env Var | Default | Description |
|------|---------|---------|-------------|
| `--gateway-name` | `MERIDIO_GATEWAY_NAME` | *(required)* | Name of the Gateway this load balancer belongs to |
| `--gateway-namespace` | `MERIDIO_GATEWAY_NAMESPACE` | *(required)* | Namespace of the Gateway |
| `--pod-ips` | `POD_IPS` | *(required)* | Pod IPs (downward API `status.podIPs`), comma-separated. The first entry identifies the primary interface for the primary egress guard. |
| `--nfqueue` | `MERIDIO_NFQUEUE` | `"0:3"` | Netfilter queue range used by NFQLB |
| `--readiness-dir` | `MERIDIO_READINESS_DIR` | `/var/run/meridio` | Directory where LB readiness files are written. Empty string disables readiness signaling. |
| `--health-probe-bind-address` | `MERIDIO_PROBE_ADDR` | `:8081` | Address the health/ready probe endpoint binds to |
| `--log-level` | `MERIDIO_LOG_LEVEL` | `info` | Log level (`debug`, `info`, `warn`, `error`) |
| `--log-level-api` | `MERIDIO_LOG_LEVEL_API` | *(empty)* | Address for dynamic log level HTTP endpoint (e.g., `127.0.0.1:9901`). Empty disables the feature. |
| `--pprof-bind-address` | `MERIDIO_PPROF_ADDR` | *(empty)* | Loopback address for the Go pprof HTTP endpoint (e.g., `127.0.0.1:6060`). Empty disables the feature; must be a loopback address. See [Runtime profiling with pprof](../operations/profiling.md). |
| `--metrics-bind-address` | `MERIDIO_METRICS_ADDR` | `0` (disabled) | Address the metrics endpoint binds to. Use `:8443` for HTTPS or `:8080` for HTTP. |
| `--metrics-secure` | `MERIDIO_METRICS_SECURE` | `true` | Serve metrics endpoint via HTTPS |
| `--metrics-cert-path` | `MERIDIO_METRICS_CERT_PATH` | `""` | Directory containing the metrics server TLS certificate |
| `--metrics-cert-name` | `MERIDIO_METRICS_CERT_NAME` | `tls.crt` | Filename of the metrics server certificate |
| `--metrics-cert-key` | `MERIDIO_METRICS_CERT_KEY` | `tls.key` | Filename of the metrics server private key |
| `--enable-per-target-metrics` | `MERIDIO_ENABLE_PER_TARGET_METRICS` | `false` | Also count packets per target (`_lb_target_packets_total`). Has no effect unless the metrics endpoint is enabled. See [Packet and byte counters](#packet-and-byte-counters). |
| `--enable-http2` | `MERIDIO_ENABLE_HTTP2` | `false` | Enable HTTP/2 for metrics and webhook servers |
| `--cache-sync-timeout` | `MERIDIO_CACHE_SYNC_TIMEOUT` | `2m` | Time limit for the initial informer cache sync. Raise for large deployments — see [Scale Tuning](../operations/scale-tuning.md). `0` falls back to the controller-runtime default (2m). |
| `--kube-api-qps` | `MERIDIO_KUBE_API_QPS` | `-1` (disabled) | Sustained client-side request rate towards the API server. Passed through to client-go's [`rest.Config.QPS`](https://pkg.go.dev/k8s.io/client-go/rest#Config). Values `<= 0` disable client-side rate limiting, relying on server-side API Priority and Fairness. Not a remedy for a slow cache sync — see [Scale Tuning](../operations/scale-tuning.md). |
| `--kube-api-burst` | `MERIDIO_KUBE_API_BURST` | `30` | Client-side burst allowance, passed through to client-go's [`rest.Config.Burst`](https://pkg.go.dev/k8s.io/client-go/rest#Config). Only effective when `--kube-api-qps > 0`. |

### NFQLB Internal Defaults

The following NFQLB parameters are compiled-in defaults (not currently exposed as CLI flags):

| Parameter | Default | Description |
|-----------|---------|-------------|
| Queue length | `1024` | Netfilter queue packet buffer length |
| Starting offset | `5000` | Starting fwmark offset to avoid collisions with existing routing tables |
| Max targets (nfqlb internal) | `100` | nfqlb package default; overridden by `DefaultMaglevMaxEndpoints` (102) from DG API |
| Maglev M multiplier | `100` | Maglev hash table size = maxTargets × 100 |
| Max offset | `100000` | Upper bound for fwmark allocation range |
| nfqlb binary | `nfqlb` | Path/name of the nfqlb binary (resolved via `$PATH`) |

### Environment Variables

All flags can be set via the environment variables shown in the table above (`MERIDIO_*`, except the downward API–sourced `POD_IPS`).

**Precedence:** CLI flags > Environment variables > Defaults

Environment variables are only applied when the corresponding flag is not explicitly set on the command line.

### Container Requirements

The stateless-load-balancer container requires:

- **`NET_ADMIN` capability** — required for netlink operations, nftables rule management, and NFQLB queue attachment
- **Access to `/dev/shm`** — NFQLB uses shared memory for the Maglev lookup tables
- **`nfqlb` binary in `$PATH`** — the NFQLB userspace load balancer binary must be available in the container image
- **Shared volume at `/var/run/meridio/`** — readiness files are written here to signal the router container that a DistributionGroup has ready targets (files prefixed with `lb-ready-`)
- **No leader election** — each Pod runs its own independent load-balancer instance (leader election is disabled)

## Readiness Signaling

The LoadBalancer controller signals target availability to the router container via the filesystem. This gates VIP advertisement — BIRD only announces VIPs over BGP when at least one DistributionGroup has ready targets.

### Mechanism

- **Package**: `internal/common/readiness`
- **Directory**: `/var/run/meridio` (configurable via `--readiness-dir`)
- **File format**: `lb-ready-<distgroup-name>`
- **Shared volume**: emptyDir mounted in both `stateless-load-balancer` and `router` containers

### Lifecycle

| Event | Action | Effect |
|-------|--------|--------|
| At least one target successfully activated for a DG | `Readiness.Set(dgName)` | Creates `lb-ready-<dgName>` |
| All targets removed or DG has no eligible endpoints | `Readiness.Remove(dgName)` | Removes the readiness file |
| DG deleted or no longer belongs to this Gateway | `cleanupDistributionGroup()` → `Readiness.Remove()` | Removes the readiness file |
| Container startup | `Readiness.Cleanup()` | Removes all `lb-ready-*` files (clean slate). Done right after config validation, so stale readiness state from a previous instance does not keep the router attracting external traffic before the LB is operational again |

### Router Side (Consumer)

The router controller calls `Readiness.Watch(ctx)` which uses `fsnotify` to detect Create/Remove events on the readiness directory. When readiness state transitions, a notification is sent on a channel. The router uses `Readiness.IsReady()` (glob for `lb-ready-*` files) to decide whether to include VIP static routes in the BIRD configuration.

## Testing

### Unit Tests

**File:** `internal/controller/loadbalancer/controller_test.go`

**Framework:** Ginkgo v2 + Gomega (BDD style), using `controller-runtime/pkg/client/fake` for Kubernetes API simulation.

**Mock Implementations:**

| Mock | Location | Purpose |
|------|----------|---------|
| `mockNFQLB` | `controller_test.go` (inline) | Implements `nfqlbManager` — tracks instances in a map |
| `mockNFQLBInstance` | `controller_test.go` (inline) | Implements `nfqlbInstance` — records AddFlow/DeleteFlow/AddTarget/DeleteTarget calls |
| `mockNftablesManager` | `nftables_mock.go` | Implements `nftablesManager` — tracks Setup/SetVIPs/Cleanup calls |
| `readiness.NewManager("")` | (disabled mode) | No-op readiness signaling for tests |

**Test Categories:**

- **`belongsToGateway`** — Direct parentRef matching, indirect L34Route matching, different-Gateway rejection
- **`reconcileNFQLBInstance`** — Instance creation, idempotency, sequential ID assignment, freed ID reuse
- **`reconcileTargets`** — Target activation/deactivation, endpoint eligibility filtering (default rule and trafficEligibility), missing identifier handling
- **`reconcileFlows`** — Flow creation from L34Route, route filtering by Gateway/DG, flow deletion
- **`endpointSliceEnqueue`** — GatewayRef filtering, ownerReference-based DG lookup
- **`l34RouteEnqueue`** — Gateway+DG matching, wrong Gateway rejection
- **Cleanup on deletion** — Full state cleanup when DG NotFound

**Running tests:**

```bash
make test
# Or directly:
cd internal/controller/loadbalancer && go test ./...
```

### Manual Testing in Cluster

Refer to the [Troubleshooting Guide](../operations/troubleshooting.md#load-balancer-nfqlb) for full command explanations.

#### 1. Check NFQLB shared memory instances

```bash
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- nfqlb show --shm=<dg-name>
```

Expected: `Active` line lists fwmarks for each ready target. `M` and `N` match the DG's Maglev config.

#### 2. Check flows

```bash
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- nfqlb flow-list
```

Expected: One flow per L34Route referencing this DG. Each flow shows `dests` (VIPs), `protocols`, `priority`, and `user_ref` (NFQLB instance name).

#### 3. Check policy routing

```bash
# List fwmark rules
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- ip rule

# Verify route for a specific fwmark
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- ip route show table <fwmark>
```

Expected: One `fwmark <N> lookup <N>` rule per active target. Each table contains `default via <target-ip> dev <interface>`.

#### 4. Check nftables rules

```bash
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- nft list ruleset
```

Expected: `ipv4-vips` and `ipv6-vips` sets contain VIPs from all L34Routes. Prerouting chain queues VIP traffic to nfqueue. The `primary-egress-guard-forward` chain matches the primary interface (shown by name, e.g. `oif "eth0"`).

#### 5. Check readiness files

```bash
kubectl exec -n <ns> <sllbr-pod> -c loadbalancer -- ls /var/run/meridio/
```

Expected: `lb-ready-<dg-name>` file present for each DG with active targets.

## Future Enhancements

### Expose `maxOffset` as Configurable (MEDIUM PRIORITY)

The fwmark offset ceiling is hardcoded at 100,000. Clusters with many DistributionGroups (each consuming `maxEndpoints` fwmark slots) could exhaust this range. Expose via CLI flag (`--max-offset`) or `WithMaxOffset` option.

### Fix Offset Exhaustion Error Handling (BUG)

**Current behavior:** When `getOffset()` exceeds `maxOffset`, it returns an error that propagates to the reconcile return, triggering infinite requeue.

**Problem:** Offset exhaustion is a persistent configuration issue. Infinite requeue wastes resources and floods logs.

**Fix:** Log a warning and return `ctrl.Result{}` (no requeue). Only retry when DG count changes.

### Add Observability Metrics (LOW PRIORITY)

No metrics are currently exposed. An ongoing study is determining which counters should be collected and exposed.

### DeletionTimestamp Guard in Reconcile (LOW PRIORITY)

The `Reconcile` method does not check `DeletionTimestamp` on the fetched DistributionGroup. Currently harmless because the controller uses no finalizers and DG deletion results in NotFound on the next reconcile. Adding the check would be defense-in-depth.

## Implementation Files

```
internal/controller/loadbalancer/
├── controller.go       # Reconcile loop, belongsToGateway, SetupWithManager, watch mappers
├── instance.go         # reconcileNFQLBInstance (NFQLB service creation)
├── targets.go          # reconcileTargets (endpoint activation/deactivation)
├── flows.go            # reconcileFlows, configureNftables, getGatewayVIPs
├── flow_adapter.go     # l34RouteFlow + nameOnlyFlow adapters (L34Route → nfqlb.Flow)
├── nfqlb_iface.go      # nfqlbManager/nfqlbInstance interfaces + NFQLBManagerAdapter
├── nftables_mock.go    # Mock nftablesManager for tests
├── controller_test.go  # Unit tests
└── README.md           # Quick reference (subset of this document)

internal/nfqlb/
├── nfqlb.go            # NFQueueLoadBalancer, Instance, AddInstance, DeleteInstance, AddTarget, DeleteTarget, AddFlow, DeleteFlow
├── routing.go          # createPolicyRoute, deletePolicyRoute, ensureRule, CleanupStaleRules, cleanNeighbor
├── offset.go           # getOffset() dynamic fwmark allocation
├── validate.go         # Input validation for CLI arguments
├── config.go           # nfqlbConfig, nfqlbInstanceConfig
├── option.go           # Functional options (WithQueue, WithQLength, etc.)
├── const.go            # Constants and defaults
├── utils.go            # Helper functions (getQueue, anyIPRange, anyPortRange, parseFlows)
├── doc.go              # Package documentation
├── nfqlb_test.go       # Core unit tests
├── target_test.go      # Target management tests
├── offset_test.go      # Offset allocation tests
├── utils_test.go       # Utility function tests
└── validate_test.go    # Validation tests

internal/nftables/
├── manager.go              # nftables table/chain/set management
├── manager_test.go         # Unit tests
└── manager_integration_test.go  # Integration tests (require nft binary)

internal/common/readiness/
└── readiness.go            # Readiness file manager (Set/Remove/IsReady/Watch/Cleanup)

cmd/stateless-load-balancer/
├── main.go                 # Binary entrypoint
└── cmd/
    ├── cmd.go              # Root command (run + version)
    ├── run.go              # Manager setup, NFQLB process start, controller registration
    └── version.go          # Version subcommand

internal/common/config/
└── loadbalancer.go         # LoadBalancerConfig with CLI flags + env binding
```

## Metrics

The LB Pod exposes custom Prometheus metrics for the single Gateway it serves. All
series carry a `gateway` label (the Gateway name) and names are prefixed with
`--metrics-prefix` (default `meridio_2`). The endpoint is off unless
`--metrics-bind-address` is set. For how to enable and scrape it in-cluster, see
[Scraping the stateless-load-balancer](../development/metrics/loadbalancer.md).

### Catalog

Names below omit the prefix. Counters reset when their underlying object is
re-created or the process restarts, so consume them with `rate()`/`increase()`.

| Metric | Type | Extra labels | Source |
| --- | --- | --- | --- |
| `_lb_flow_matches_total` | counter | `l34route` | nfqlb flow-list `matches_count` |
| `_lb_active_targets` | gauge | `dg` | Maglev `Active:` line from `nfqlb show` (targets currently serving, not controller intent) |
| `_lb_nftables_vip_set_size` | gauge | — | size of the nftables VIP sets (IPv4+IPv6) |
| `_lb_drops_total` | counter | `reason` (`no_flow`, `no_targets`) | nftables drop-accounting chain |
| `_lb_packets_total` | counter | `dg` | packets of a DistributionGroup, counted after load balancing (nftables counter, see [Packet and byte counters](#packet-and-byte-counters)) |
| `_lb_bytes_total` | counter | `dg` | bytes of those packets (IP packet length, including the IP header) |
| `_lb_target_packets_total` | counter | `dg`, `target` | packets forwarded to one target. Only with `--enable-per-target-metrics`; `target` is the Maglev identifier, which is reused (see below) |
| `_lb_policy_routes` | gauge | `ip_family` (`IPv4`, `IPv6`) | kernel policy routing rules owned by this LB |
| `_lb_nfqueue_items` | gauge | — | `/proc/net/netfilter/nfnetlink_queue` backlog, summed over the LB's queue range |
| `_lb_nfqueue_dropped_total` | counter | `reason` (`queue`, `user`) | same file: `queue` = queue-full drops (saturation), `user` = verdict-delivery drops (error) |
| `_lb_collector_errors_total` | counter | `collector` | incremented when a read-at-scrape collector fails |
| `_lb_route_config_errors_total` | counter | `reason` (`route_config`, `vip_config`) | incremented when a reconcile data-plane config op fails |

### How the metrics are produced

Two distinct patterns:

- **Read at scrape time (most metrics).** A collector reads its source (nfqlb, the
  nftables kernel state, policy routes, or the nfqueue proc file) each time Prometheus
  scrapes. There is no cached state to drift. If a read fails, the collector skips
  only its own series for that scrape and increments
  `_lb_collector_errors_total{collector="..."}` rather than failing the whole scrape.
  So a missing data series plus a rising `collector_errors` rate means "could not
  read", not "value is zero". The `collector` values are `nfqlb`, `nftables`, `route`,
  `nfqueue`, and `packet_byte`. A further value, `nfqlb_busy`, counts scrapes that skipped the nfqlb read
  because another scrape held the lock (normal with HA Prometheus or federation) — it is
  kept separate so an alert on `nfqlb` read failures is not polluted by benign overlap.
  If the `nfnetlink_queue` module is not loaded (so the proc file is absent) the nfqueue
  read reports zero rather than counting an error; on supported platforms the module is
  always loaded (Kind auto-loads it, OpenShift persists it), so this path is defensive.
- **Counted where the event happens (the two `*_errors_total`).** A failed reconcile
  config operation has no durable source to read later, so it is counted at the point
  of failure. `_lb_route_config_errors_total` covers policy rule/route and target
  activation failures (`route_config`) and nftables VIP set update failures
  (`vip_config`); both reasons are pre-initialized to 0.

### nftables drop-accounting chain

`_lb_drops_total` is read from a dedicated prerouting chain at priority `filter+1`,
kept separate from the forwarding path so counting never changes a verdict. It counts
packets dropped by the no-flow and no-targets fwmarks (`fwmarkBase+0` / `fwmarkBase+1`).

### Packet and byte counters

`_lb_packets_total` and `_lb_bytes_total` count what the LB forwards to each
DistributionGroup's targets. They are only created when the metrics endpoint is
enabled. With `--metrics-bind-address=0` no nftables object is installed and the
packet path is unchanged.

How it works: nfqlb sets a fwmark on each packet it forwards, and the mark identifies
the target (`base + identifier`). Each DistributionGroup owns a block of marks. The chain
`target-accounting` (prerouting, priority `filter+2`) looks the mark up in a verdict map
and jumps to a chain that holds one counter. The work per packet is one map lookup (two
in per-target mode). It does not depend on the number of targets, and it grows only
logarithmically with the number of DistributionGroups, because the per-DistributionGroup
map is an interval map.

The counters sit at prerouting, so they count a packet once nfqlb has marked it, even if
a later rule drops it.

- **Per DistributionGroup**: one interval map entry covers the whole block of marks and
  points to the chain `dg-<base>`. The entry is created with the DistributionGroup's
  nfqlb instance and removed with it, so the counter is not affected by targets coming
  and going.
- **Per target (opt-in)**: with `--enable-per-target-metrics`, an exact map has one entry
  per live target and points to the chain `fw-<mark>`. Adding or removing a target adds or
  removes only its own counter; the others keep their values. The chains are named
  differently from the DistributionGroup chain because the block starts at the mark of
  target 0.
- **Reading**: the collector reads one counter chain per series at scrape time.

Things to know:

- Counters start from zero when the LB container restarts, like all counters here.
  Use `rate()` / `increase()`.
- The `target` label is the Maglev identifier. When a backend Pod is removed its
  identifier goes back to a free pool and a later Pod can get it, so a series can change
  subject over time. Its counter keeps counting across that change if the new Pod gets the
  identifier before the next reconcile. It is not a stable Pod identity.
- A per-target counter follows the eligible targets. When a target stops being eligible, its
  counter is removed in the same reconcile, even if deactivating the target in nfqlb failed and
  is being retried. In that short window the target can still receive traffic that only the
  DistributionGroup counter counts.
- Per-target series add one series per eligible target and one nftables chain per target.
  Leave the flag off for large DistributionGroups unless you need the breakdown.
- Bytes are the IP packet length (IP header, transport header and payload). They do not
  include the link-layer header.
- A packet whose mark is outside every DistributionGroup block is not counted here. Drops
  are counted by `_lb_drops_total`.
- The accounting is optional. If its setup fails at startup, the LB keeps running, the
  error is logged, and the setup is tried again on the next reconcile. Until it works, the
  packet/byte series are absent and `_lb_collector_errors_total{collector="packet_byte"}`
  rises. A failure to install or remove a counter is logged and retried the same way, and
  it does not stop traffic handling. If removing a DistributionGroup's counters fails, its
  cleanup is retried and its fwmark range stays reserved until the removal works.

#### Using the counters to find problems

The counters show how much traffic the LB hands to each DistributionGroup (and target),
so they help to find where traffic stops. Read them together with the other LB metrics:

| What you see | Where to look |
| --- | --- |
| `_lb_packets_total` for a DistributionGroup stays at 0 while its `_lb_active_targets` is above 0 | No traffic reaches the DistributionGroup. Check that the VIPs are announced by the router and that an L34Route sends traffic to it (`_lb_flow_matches_total`, `_lb_drops_total{reason="no_flow"}`). |
| `_lb_flow_matches_total` rises but the sum of `_lb_packets_total` does not | Matched packets are not forwarded. Check `_lb_drops_total{reason="no_targets"}` (a flow matched but no target was active) and `_lb_nfqueue_dropped_total`. The two metrics have different labels (`l34route` and `dg`), so compare them as totals. |
| With per-target metrics on, a target's `_lb_target_packets_total` stays at 0 while other targets of the same DistributionGroup receive traffic | The target may not be in use. Check `_lb_policy_routes`, `_lb_route_config_errors_total` and the LB logs. With only a few distinct flows, a target can also receive nothing by chance. |
| The packet and byte series are absent and `_lb_collector_errors_total{collector="packet_byte"}` rises | The accounting is not set up. Check the LB logs. |

Limits to keep in mind:

- The counters measure what the LB hands off, not what the target receives. They cannot
  show drops on the target or in the network after the LB.
- They are placed after the LB's queue chain, so a packet dropped by a later rule is still
  counted.
- There is no latency or per-flow information.

### Minimum scrape interval

One scrape runs one `nfqlb flow-list` plus one `nfqlb show` per DistributionGroup
(subprocess calls); the nftables, route, and nfqueue collectors add only bounded local
reads. Subprocess cost grows with the number of DGs, so do not scrape faster than
`--metrics-collect-timeout`; the default Prometheus 15s–30s interval is safe.

### Why nfqueue drops are split by reason

`_lb_nfqueue_dropped_total` carries a `reason` label with two values, kept separate
rather than summed because they are different signals that call for different actions:

- `reason="queue"` (kernel Qdrop) — the queue was full when a packet arrived. A
  **saturation** signal; pair it with `_lb_nfqueue_items` to see how close the queue runs
  to full, and raise `--qlength` if it climbs.
- `reason="user"` (kernel Udrop) — the kernel could not hand a packet to userspace. A
  **delivery error**, independent of queue fullness; a rising rate points at the userspace
  reader, not the queue depth.

Summing them would merge a saturation metric with an error metric and lose the ratio
coverage an operator needs to tell the two situations apart.

### nfqueue read requires group 0

The nfqueue collector reads `/proc/net/netfilter/nfnetlink_queue`, which is mode
`0440 root:root` — not world-readable. The LB runs `runAsNonRoot`, so the pod
securityContext sets `supplementalGroups: [0]` to make the group-read bit apply. gid 0
grants no capabilities and no uid change; `runAsNonRoot`/`readOnlyRootFilesystem` stay
in force. Without it the read fails with EACCES and `_lb_nfqueue_*` is absent while
`_lb_collector_errors_total{collector="nfqueue"}` climbs. If you deploy from a custom
template or a hardened OpenShift SCC that strips the supplemental group, re-add it (or
grant it in the SCC).

## References

- [ADR-001: DistributionGroup as Primary Resource](../architecture/adr-001-distributiongroup-primary-resource.md)
- [NFQLB (nfqueue-loadbalancer)](https://github.com/Nordix/nfqueue-loadbalancer) — upstream documentation for the Maglev load balancer binary
- [Gateway Controller](gateway.md) — manages LB Deployment lifecycle and Gateway status
- [DistributionGroup Controller](distributiongroup.md) — manages LoadBalancerEndpointSlices consumed by this controller
- [Router Controller](router.md) — consumes readiness files to gate VIP advertisement
- [Troubleshooting Guide — Load Balancer](../operations/troubleshooting.md#load-balancer-nfqlb) — debugging commands for nfqlb, nftables, and policy routing
- [Constraints and Limitations](../operations/constraints-and-limitations.md) — known limitations affecting LB behavior
