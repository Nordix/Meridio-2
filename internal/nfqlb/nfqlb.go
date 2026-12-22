/*
Copyright (c) 2024-2026 OpenInfra Foundation Europe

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

package nfqlb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"
)

// NFQueueLoadBalancer represents an nfqlb process with its related configuration and instances.
type NFQueueLoadBalancer struct {
	*nfqlbConfig
	instances map[string]*Instance // key: name
	mu        sync.Mutex
	logger    logr.Logger
	running   atomic.Bool
}

// New creates a new NFQueueLoadBalancer.
// Nftables rules for VIP matching and nfqueue are managed externally
// (via internal/nftables.Manager). This package only manages the nfqlb
// process, shared memory instances, flows, targets, and policy routing.
func New(options ...Option) (*NFQueueLoadBalancer, error) {
	config := newNFQLBConfig()
	for _, opt := range options {
		opt(config)
	}

	// fwmarkBase must be >= 1: fwmark 0 is reserved (means "no mark").
	// Layout: fwmarkBase+0=nolb, fwmarkBase+1=notargets, fwmarkBase+2..=instance offsets.
	if config.fwmarkBase < 1 {
		return nil, fmt.Errorf("fwmarkBase must be >= 1 (got %d): fwmark 0 is reserved", config.fwmarkBase)
	}
	if config.fwmarkBase > MaxOffset-1 {
		return nil, fmt.Errorf("fwmarkBase must be <= %d (got %d): fwmarkBase+0 (nolb) and fwmarkBase+1 (notargets) must fit within the upper limit of %d", MaxOffset-1, config.fwmarkBase, MaxOffset)
	}

	// Validate queue format to prevent command injection
	if _, _, err := getQueue(config.queue); err != nil {
		return nil, fmt.Errorf("invalid queue %q: %w", config.queue, err)
	}

	return &NFQueueLoadBalancer{
		nfqlbConfig: config,
		instances:   map[string]*Instance{},
		logger:      ctrl.Log.WithName("nfqlb"),
	}, nil
}

// NoLBFwmark returns the fwmark value used when no flow matches.
func (nfqlb *NFQueueLoadBalancer) NoLBFwmark() int {
	return nfqlb.fwmarkBase
}

// NoTargetsFwmark returns the fwmark value used when no targets are active.
func (nfqlb *NFQueueLoadBalancer) NoTargetsFwmark() int {
	return nfqlb.fwmarkBase + 1
}

// QueueRange returns the inclusive netfilter queue-number range this LB is bound to (start, end),
// parsed from the configured --nfqueue value. A single queue "N" yields (N, N); a range "N:M"
// yields (N, M). The value was already validated when the LB was created, so this never errors in
// practice; on an unexpected parse failure it returns a range that matches nothing (start > end)
// so the nfqueue metrics report zero rather than a plausible-but-wrong count for queue 0. Used by
// the nfqueue metrics reader to count only this LB's queues in /proc/net/netfilter/nfnetlink_queue.
func (nfqlb *NFQueueLoadBalancer) QueueRange() (start, end int) {
	start, end, err := getQueue(nfqlb.queue)
	if err != nil {
		return 0, -1 // matches no queue number
	}
	return start, end
}

// PolicyRouteCounts returns the number of this LB's installed policy routing rules per IP family
// (keys "IPv4"/"IPv6"), read fresh from the kernel. It uses the instance's own fwmark starting
// offset as the ownership predicate, so callers do not need access to the (unexported) offset.
// Used by the LB metrics route collector to expose <prefix>_lb_policy_routes.
func (nfqlb *NFQueueLoadBalancer) PolicyRouteCounts() (map[string]int, error) {
	return PolicyRouteCounts(nfqlb.startingOffset())
}

// startingOffset returns the offset where NFQLB instances begin allocating fwmarks.
func (nfqlb *NFQueueLoadBalancer) startingOffset() int {
	return nfqlb.fwmarkBase + 2
}

// Start nfqlb process in 'flowlb' mode supporting multiple shared mem lbs at once
// https://github.com/Nordix/nfqueue-loadbalancer/blob/1.1.4/src/nfqlb/cmdFlowLb.c#L238
// (Returned context gets cancelled when nfqlb process stops for whatever reason)
//
// Note:
// nfqlb process is supposed to run while the load-balancer container
// is alive and vice versa, thus there's no need for a Stop() function.
func (nfqlb *NFQueueLoadBalancer) Start(ctx context.Context) error {
	// Clean up stale policy rules/routes from a previous instance (container restart)
	if err := CleanupStaleRules(nfqlb.startingOffset()); err != nil {
		nfqlb.logger.Error(err, "failed to cleanup stale rules at startup")
	}

	// Remove instance shm segments from a previous instance (container restart).
	// Must stay before running is set: see removeStaleShm.
	removed, err := nfqlb.removeStaleShm()
	if len(removed) > 0 {
		nfqlb.logger.Info("removed stale shm segments at startup", "segments", removed)
	}
	if err != nil {
		nfqlb.logger.Error(err, "failed to remove stale shm segments at startup")
	}

	nfqlb.running.Store(true)
	defer nfqlb.running.Store(false)

	//nolint:gosec
	cmd := exec.CommandContext(
		ctx,
		nfqlb.nfqlbPath,
		"flowlb",
		"--promiscuous_ping",                   // accept ICMP Echo (ping) by default
		fmt.Sprintf("--queue=%s", nfqlb.queue), // gosec: queue is secured with the getQueue function.
		fmt.Sprintf("--qlength=%d", nfqlb.qlength), // gosec: qlength is secured since it is an int.
		fmt.Sprintf("--nolb_fwmark=%d", nfqlb.NoLBFwmark()),
		fmt.Sprintf("--notargets_fwmark=%d", nfqlb.NoTargetsFwmark()),
	)

	stdoutStderr, err := cmd.CombinedOutput()
	if err != nil && !errors.Is(err, context.Cause(ctx)) {
		return fmt.Errorf("failed starting nfqlb with flowlb ; %w; %s", err, stdoutStderr)
	}

	return nil
}

// flowList runs the nfqlb flow-list commands and returns the output.
func (nfqlb *NFQueueLoadBalancer) flowList(ctx context.Context) ([]*nfqlbFlow, error) {
	args := []string{
		"flow-list",
	}

	//nolint:gosec
	cmd := exec.CommandContext(
		ctx,
		nfqlb.nfqlbPath,
		args...,
	)

	var stdout bytes.Buffer

	var stderr bytes.Buffer

	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		return nil, fmt.Errorf("failed listing nfqlb flows ; %w; %s", err, stderr.String())
	}

	return parseFlows(stdout.String())
}

// nfqlbFlow represents the nfqlb format returned with
// nfqlb flow-list.
//
//nolint:tagliatelle
type nfqlbFlow struct {
	Name                  string   `json:"Name"`
	ServerName            string   `json:"user_ref"`
	MatchesCount          int      `json:"matches_count"`
	SourceCIDRs           []string `json:"srcs"`
	DestinationCIDRs      []string `json:"dests"`
	SourcePortRange       []string `json:"sports"`
	DestinationPortRanges []string `json:"dports"`
	Protocols             []string `json:"protocols"`
	Priority              int32    `json:"priority"`
	ByteMatches           []string `json:"match"`
}

func (nfqlbf *nfqlbFlow) GetName() string {
	return nfqlbf.Name
}

func (nfqlbf *nfqlbFlow) GetSourceCIDRs() []string {
	return nfqlbf.SourceCIDRs
}

func (nfqlbf *nfqlbFlow) GetDestinationCIDRs() []string {
	return nfqlbf.DestinationCIDRs
}

func (nfqlbf *nfqlbFlow) GetSourcePortRanges() []string {
	return nfqlbf.SourcePortRange
}

func (nfqlbf *nfqlbFlow) GetDestinationPortRanges() []string {
	return nfqlbf.DestinationPortRanges
}

func (nfqlbf *nfqlbFlow) GetProtocols() []string {
	return nfqlbf.Protocols
}

func (nfqlbf *nfqlbFlow) GetPriority() int32 {
	return nfqlbf.Priority
}

func (nfqlbf *nfqlbFlow) GetByteMatches() []string {
	return nfqlbf.ByteMatches
}

// MarshalLog implements logr.Marshaler (see Flow). It logs every field of the
// flow. Keys match the other Flow implementations rather than nfqlb's
// flow-list JSON names; serverName and matchesCount exist only on flows read
// back from nfqlb.
func (nfqlbf *nfqlbFlow) MarshalLog() any {
	return map[string]any{
		"name":         nfqlbf.Name,
		"serverName":   nfqlbf.ServerName,
		"matchesCount": nfqlbf.MatchesCount,
		"priority":     nfqlbf.Priority,
		"protocols":    nfqlbf.Protocols,
		"srcs":         nfqlbf.SourceCIDRs,
		"dsts":         nfqlbf.DestinationCIDRs,
		"sports":       nfqlbf.SourcePortRange,
		"dports":       nfqlbf.DestinationPortRanges,
		"byteMatches":  nfqlbf.ByteMatches,
	}
}

func parseFlows(flowList string) ([]*nfqlbFlow, error) {
	nfqlbFlows := []*nfqlbFlow{}

	err := json.Unmarshal([]byte(flowList), &nfqlbFlows)
	if err != nil {
		return nil, fmt.Errorf("failed json.Unmarshal to flow-list ; %w", err)
	}

	return nfqlbFlows, nil
}

// Flow is the interface that wraps the basic Flow method.
type Flow interface {
	// Name of the flow
	GetName() string
	// Source CIDRs allowed in the flow
	// e.g.: ["124.0.0.0/24", "2001::/32"
	GetSourceCIDRs() []string
	// Destination CIDRs allowed in the flow
	// e.g.: ["124.0.0.0/24", "2001::/32"
	GetDestinationCIDRs() []string
	// Source port ranges allowed in the flow
	// e.g.: ["35000-35500", "40000"]
	GetSourcePortRanges() []string
	// Destination port ranges allowed in the flow
	// e.g.: ["35000-35500", "40000"]
	GetDestinationPortRanges() []string
	// Protocols allowed
	// e.g.: ["tcp", "udp"]
	GetProtocols() []string
	// Priority of the flow
	GetPriority() int32
	// Bytes in L4 header
	GetByteMatches() []string
	// MarshalLog returns the value logged for this flow. Flows are logged as
	// "flow", <Flow> by AddFlow/DeleteFlow; without this, zap's reflection
	// encoder would render an implementation with only unexported fields
	// (such as an adapter around an API object) as {}.
	logr.Marshaler
}

// Instance represents a nfqlb instance instantiated with nfqlb init.
type Instance struct {
	*nfqlbInstanceConfig
	name      string
	targets   map[int][]string // Key: identifier ; Value: IPs
	broken    map[int]struct{} // identifiers in inconsistent state (partial route or activate failure)
	offset    int
	mu        sync.Mutex
	nfqlbPath string
	// routeCreate and routeDelete are injectable for testing.
	// When nil, the package-level createPolicyRoute/deletePolicyRoute are used.
	routeCreate func(fwmark int, ip string) error
	routeDelete func(fwmark int, ip string) error
	// execCmd is injectable for testing. When nil, exec.CommandContext is used.
	execCmd func(ctx context.Context, args ...string) ([]byte, error)
}

// AddInstance adds a nfqlb instance.
func (nfqlb *NFQueueLoadBalancer) AddInstance(ctx context.Context,
	name string,
	options ...InstanceOption,
) (*Instance, error) {
	if !nfqlb.running.Load() {
		return nil, fmt.Errorf("NFQLB process not running")
	}

	nfqlb.mu.Lock()
	defer nfqlb.mu.Unlock()

	nfqlbInstance, exists := nfqlb.instances[name]
	if exists {
		return nfqlbInstance, nil
	}

	if err := validateName(name); err != nil {
		return nil, fmt.Errorf("invalid instance name: %w", err)
	}
	if len(shmName(name)) > maxShmNameLen {
		return nil, fmt.Errorf("invalid instance name: %q is too long: its shm segment name %q exceeds %d characters",
			name, shmName(name), maxShmNameLen)
	}

	ctrl.LoggerFrom(ctx).Info("nfqlb: add instance", "instance", name)

	config := newNFQLBInstanceConfig()
	for _, opt := range options {
		opt(config)
	}

	if err := validateMaxTargets(config.maxTargets, MaxOffset-nfqlb.startingOffset()); err != nil {
		return nil, fmt.Errorf("invalid instance config for %q: %w", name, err)
	}

	offset, err := getOffset(nfqlb.startingOffset(), nfqlb.instances, config.maxTargets)
	if err != nil {
		return nil, err
	}

	nfqlbInstance = &Instance{
		name:                name,
		nfqlbInstanceConfig: config,
		targets:             map[int][]string{},
		broken:              map[int]struct{}{},
		offset:              offset,
		nfqlbPath:           nfqlb.nfqlbPath,
	}

	//nolint:gosec
	cmd := exec.CommandContext(
		ctx,
		nfqlb.nfqlbPath,
		"init",
		fmt.Sprintf("--ownfw=%d", ownfw),
		fmt.Sprintf("--shm=%s", nfqlbInstance.shmName()),
		fmt.Sprintf("--M=%d", nfqlbInstance.getM()),
		fmt.Sprintf("--N=%d", nfqlbInstance.maxTargets),
	)

	stdoutStderr, err := cmd.CombinedOutput()
	if err != nil {
		initErr := fmt.Errorf("failed init nfqlb ; %w; %s", err, stdoutStderr)
		// A failed init can leave a partial segment behind (on ENOSPC, the part
		// written before tmpfs filled up). The instance is not tracked, so
		// nothing else would remove it before the next container restart.
		if rmErr := nfqlb.removeShm(nfqlbInstance.shmName()); rmErr != nil {
			return nil, errors.Join(initErr, rmErr)
		}
		return nil, initErr
	}

	nfqlb.instances[name] = nfqlbInstance

	ctrl.LoggerFrom(ctx).Info("nfqlb: instance added", "instance", name)

	return nfqlbInstance, nil
}

// DeleteInstance deletes a nfqlb instance and all related configuration (targets and flows).
// Cleanup order is: targets/routes, then flows, then the shm segment unlink last.
// The instance is removed from nfqlb.instances (releasing its fwmark offset for reuse)
// only after every step succeeds. If any step fails, the instance remains tracked (so
// its offset cannot be handed to a different DG while stale routes for it may still
// exist) and the caller is expected to retry DeleteInstance on the next reconcile.
//
// The ordering is load-bearing, not cosmetic: `nfqlb deactivate` has to mmap the shm
// segment, so unlinking it first makes every deactivate call fail with
// "FAILED mapSharedData". deleteTargetNoLock returns early on that error, before its
// policy-route cleanup, which leaked an ip rule and routing table per target on every
// deletion of a DistributionGroup that had active targets.
func (nfqlb *NFQueueLoadBalancer) DeleteInstance(ctx context.Context, name string) error {
	nfqlb.mu.Lock()
	defer nfqlb.mu.Unlock()

	nfqlbInstance, exists := nfqlb.instances[name]
	if !exists {
		return nil
	}

	ctrl.LoggerFrom(ctx).Info("nfqlb: delete instance", "instance", name)

	nfqlbInstance.mu.Lock()
	defer nfqlbInstance.mu.Unlock()

	var errs []error

	for targetIdentifier := range nfqlbInstance.targets {
		if err := nfqlbInstance.deleteTargetNoLock(ctx, targetIdentifier); err != nil {
			errs = append(errs, fmt.Errorf("delete target %d: %w", targetIdentifier, err))
		}
	}

	flows, err := nfqlb.flowList(ctx)
	if err != nil {
		errs = append(errs, fmt.Errorf("list flows: %w", err))
	} else {
		for _, flow := range flows {
			// flow-list reports the flow's target shm segment as user_ref.
			if flow.ServerName == nfqlbInstance.shmName() {
				if err := nfqlbInstance.DeleteFlow(ctx, flow); err != nil {
					errs = append(errs, fmt.Errorf("delete flow %s: %w", flow.GetName(), err))
				}
			}
		}
	}

	if len(errs) > 0 {
		// Targets/flows are not fully cleaned up: keep the instance (and its
		// offset) reserved rather than unlinking shm and losing track of it.
		return fmt.Errorf("failed cleaning up nfqlb instance %q, shm not deleted: %w", name, errors.Join(errs...))
	}

	// unlink the shared mem file
	//nolint:gosec
	cmd := exec.CommandContext(
		ctx,
		nfqlb.nfqlbPath,
		"delete",
		fmt.Sprintf("--shm=%s", nfqlbInstance.shmName()),
	)

	stdoutStderr, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed deleting nfqlb instance ; %w; %s", err, stdoutStderr)
	}

	// Only release the offset for reuse once targets, flows, and the shm
	// segment are all confirmed gone.
	delete(nfqlb.instances, name)

	ctrl.LoggerFrom(ctx).Info("nfqlb: instance deleted", "instance", name)

	return nil
}

// AddFlow adds/updates a Flow selecting the associated nfqlb instance.
func (s *Instance) AddFlow(ctx context.Context, flowToAdd Flow) error {
	if err := validateFlow(flowToAdd); err != nil {
		return fmt.Errorf("invalid flow: %w", err)
	}

	ctrl.LoggerFrom(ctx).Info("nfqlb: add flow", "instance", s.name, "flow", flowToAdd)

	args := []string{
		"flow-set",
		fmt.Sprintf("--name=%s", flowToAdd.GetName()),
		fmt.Sprintf("--target=%s", s.shmName()),
		fmt.Sprintf("--prio=%d", flowToAdd.GetPriority()),
		fmt.Sprintf("--protocols=%s", strings.Join(flowToAdd.GetProtocols(), ",")),
	}

	if dsts := flowToAdd.GetDestinationCIDRs(); dsts != nil {
		args = append(args, fmt.Sprintf("--dsts=%s", strings.Join(dsts, ",")))
	}

	if srcs := flowToAdd.GetSourceCIDRs(); srcs != nil && !anyIPRange(srcs) {
		args = append(args, fmt.Sprintf("--srcs=%s", strings.Join(srcs, ",")))
	}

	if dports := flowToAdd.GetDestinationPortRanges(); dports != nil && !anyPortRange(dports) {
		args = append(args, fmt.Sprintf("--dports=%s", strings.Join(dports, ",")))
	}

	if sports := flowToAdd.GetSourcePortRanges(); sports != nil && !anyPortRange(sports) {
		args = append(args, fmt.Sprintf("--sports=%s", strings.Join(sports, ",")))
	}

	if byteMatches := flowToAdd.GetByteMatches(); byteMatches != nil {
		args = append(args, fmt.Sprintf("--match=%s", strings.Join(byteMatches, ",")))
	}

	//nolint:gosec
	cmd := exec.CommandContext(
		ctx,
		s.nfqlbPath,
		args...,
	)

	stdoutStderr, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed setting nfqlb flow ; %w; %s", err, stdoutStderr)
	}

	ctrl.LoggerFrom(ctx).Info("nfqlb: flow added", "instance", s.name, "flow", flowToAdd)

	return nil
}

// DeleteFlow deletes a Flow from the associated nfqlb instance.
func (s *Instance) DeleteFlow(ctx context.Context, flowToDelete Flow) error {
	ctrl.LoggerFrom(ctx).Info("nfqlb: delete flow", "instance", s.name, "flow", flowToDelete)

	args := []string{
		"flow-delete",
		fmt.Sprintf("--name=%s", flowToDelete.GetName()),
	}

	//nolint:gosec
	cmd := exec.CommandContext(
		ctx,
		s.nfqlbPath,
		args...,
	)

	stdoutStderr, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed deleting nfqlb flow ; %w; %s", err, stdoutStderr)
	}

	ctrl.LoggerFrom(ctx).Info("nfqlb: flow deleted", "instance", s.name, "flow", flowToDelete)

	return nil
}

// AddTarget creates policy routes and activates the nfqlb slot for the given identifier.
// If the target already exists with the same IPs and is not broken, only routes are re-applied
// (drift recovery) without re-activating in nfqlb (the fwmark is unchanged).
func (s *Instance) AddTarget(ctx context.Context, ips []string, identifier int) (err error) {
	if len(ips) == 0 {
		return fmt.Errorf("target IPs must not be empty")
	}
	if identifier < 0 || identifier >= s.maxTargets {
		return fmt.Errorf("identifier %d out of range [0, %d)", identifier, s.maxTargets)
	}
	for _, ip := range ips {
		if net.ParseIP(ip) == nil {
			return fmt.Errorf("invalid target IP: %q", ip)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	defer func() {
		if err != nil {
			s.broken[identifier] = struct{}{}
		} else {
			delete(s.broken, identifier)
		}
	}()

	existingIPs, exists := s.targets[identifier]
	_, broken := s.broken[identifier]
	skipActivate := exists && !broken

	// Handle existing target: clean up stale state for changed IPs
	if exists && !slicesEqual(existingIPs, ips) {
		ctrl.LoggerFrom(ctx).Info("nfqlb: target IPs changed, updating routes",
			"instance", s.name, "identifier", identifier, "oldIPs", existingIPs, "newIPs", ips)
		fwmark := identifier + s.offset
		for _, ip := range existingIPs {
			// IP change may imply Pod replacement (new MAC for all IPs)
			_ = cleanNeighbor(net.ParseIP(ip))
			if !slices.Contains(ips, ip) {
				_ = s.doDeletePolicyRoute(fwmark, ip)
			}
		}
	} else if !exists {
		ctrl.LoggerFrom(ctx).Info("nfqlb: add target", "instance", s.name, "ips", ips, "identifier", identifier)
	}

	// Update stored IPs and create routes
	s.targets[identifier] = ips
	fwmark := identifier + s.offset

	for _, ip := range ips {
		if e := s.doCreatePolicyRoute(fwmark, ip); e != nil {
			err = errors.Join(err, e)
		}
	}
	if err != nil {
		return err
	}

	// Activate only for new targets or recovery from broken state
	if skipActivate {
		return err
	}

	var output []byte
	output, err = s.doExec(ctx, "activate",
		fmt.Sprintf("--index=%d", identifier),
		fmt.Sprintf("--shm=%s", s.shmName()),
		strconv.Itoa(identifier+s.offset),
	)
	if err != nil {
		err = fmt.Errorf("failed activating nfqlb target ; %w; %s", err, output)
	}

	return err
}

// doCreatePolicyRoute uses the injected function or falls back to the package-level one.
func (s *Instance) doCreatePolicyRoute(fwmark int, ip string) error {
	if s.routeCreate != nil {
		return s.routeCreate(fwmark, ip)
	}
	return createPolicyRoute(fwmark, ip)
}

// doDeletePolicyRoute uses the injected function or falls back to the package-level one.
func (s *Instance) doDeletePolicyRoute(fwmark int, ip string) error {
	if s.routeDelete != nil {
		return s.routeDelete(fwmark, ip)
	}
	return deletePolicyRoute(fwmark, ip)
}

// doExec uses the injected function or falls back to exec.CommandContext.
func (s *Instance) doExec(ctx context.Context, args ...string) ([]byte, error) {
	if s.execCmd != nil {
		return s.execCmd(ctx, args...)
	}
	//nolint:gosec
	return exec.CommandContext(ctx, s.nfqlbPath, args...).CombinedOutput()
}

// slicesEqual reports whether two string slices have the same elements (order-sensitive).
func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// DeleteTarget deactivates a target identifier in the nfqlb instance
// and deletes the associated policy routes.
func (s *Instance) DeleteTarget(ctx context.Context, identifier int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.deleteTargetNoLock(ctx, identifier)
}

func (s *Instance) deleteTargetNoLock(ctx context.Context, identifier int) (err error) {
	storedIPs, exists := s.targets[identifier]
	if !exists {
		return nil
	}

	ctrl.LoggerFrom(ctx).Info("nfqlb: delete target", "instance", s.name, "ips", storedIPs, "identifier", identifier)

	defer func() {
		if err != nil {
			s.broken[identifier] = struct{}{}
		} else {
			delete(s.targets, identifier)
			delete(s.broken, identifier)
		}
	}()

	var output []byte
	output, err = s.doExec(ctx, "deactivate",
		fmt.Sprintf("--index=%d", identifier),
		fmt.Sprintf("--shm=%s", s.shmName()),
	)
	if err != nil {
		err = fmt.Errorf("failed deactivating nfqlb target ; %w; %s", err, output)
		return err
	}

	for _, ip := range storedIPs {
		if e := s.doDeletePolicyRoute(identifier+s.offset, ip); e != nil {
			err = errors.Join(err, e)
		}
	}

	return err
}
