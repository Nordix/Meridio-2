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

package nftables

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// This file carries the per-DistributionGroup / per-target packet-byte accounting: the value types
// the metrics layer consumes, and the Manager methods that install the kernel counters and read
// them back.
//
// Kernel layout (all inside the shared table, only when metrics are enabled):
//
//	chain target-accounting (prerouting, filter+2)
//	  meta mark != 0  lookup dg-verdict     -> jump dg-<base>   (one interval entry per DG)
//	  meta mark != 0  lookup target-verdict -> jump fw-<mark>   (per-target mode only)
//	chain dg-<base>   counter                                   (one per DG)
//	chain fw-<mark>   counter                                   (one per target)
//
// A forwarded packet carries the fwmark that nfqlb set. dg-verdict is an interval verdict map, so
// the work per packet is one lookup and does not depend on the number of DGs. target-verdict is
// an exact verdict map with the same property. The counters live in their own chains, so a DG's
// counter does not change when its targets come and go.
//
// Chain names cannot use the same pattern for both kinds: the DG range starts at the same fwmark
// as target identifier 0, so "fw-<base>" would name two different counters.
//
// The accounting objects are optional. SetupAccounting creates them, and a failure there must not
// stop the LB: the caller logs it, and InstallDGCounters tries again on the next reconcile.

const (
	dgVerdictMapName     = "dg-verdict"
	targetVerdictMapName = "target-verdict"
	dgChainPrefix        = "dg-"
	targetChainPrefix    = "fw-"
)

// ErrAccountingNotReady is returned by PacketByteCounts when metrics are enabled but the
// accounting objects are not installed (SetupAccounting has not succeeded yet).
var ErrAccountingNotReady = errors.New("packet/byte accounting is not set up")

func dgChainName(base int) string     { return dgChainPrefix + strconv.Itoa(base) }
func targetChainName(mark int) string { return targetChainPrefix + strconv.Itoa(mark) }

func markBytes(mark int) []byte { return binaryutil.NativeEndian.PutUint32(uint32(mark)) }

// Counts holds a forwarded packet/byte total read from an nftables counter.
type Counts struct {
	Packets uint64
	Bytes   uint64
}

// DGTarget identifies a per-target counter series.
type DGTarget struct {
	DG     string
	Target string
}

// DGRange is a DistributionGroup's fwmark range [Base, Base+Count): the fwmark for target
// identifier i is Base+i. It is supplied to PacketByteCounts so the read can label counters by DG
// name. The caller (the controller) owns this mapping and its locking.
type DGRange struct {
	Base, Count int
}

// accounting is the in-memory record of what is installed in the kernel. SetupAccounting resets
// the kernel objects, so this record starts empty and always matches the kernel; each field is
// updated only after the batch that changed the kernel was accepted. All fields are guarded by mu.
type accounting struct {
	mu        sync.Mutex
	ready     bool // the accounting chain and the DG map exist
	chain     *nftables.Chain
	dgMap     *nftables.Set
	targetMap *nftables.Set    // nil until per-target mode is first used
	dgs       map[int]int      // installed DG ranges: base -> count
	targets   map[int]struct{} // installed per-target fwmarks
}

func (m *Manager) newDGMap() *nftables.Set {
	return &nftables.Set{
		Table:    m.table,
		Name:     dgVerdictMapName,
		IsMap:    true,
		Interval: true,
		KeyType:  nftables.TypeMark,
		DataType: nftables.TypeVerdict,
	}
}

func (m *Manager) newTargetMap() *nftables.Set {
	return &nftables.Set{
		Table:    m.table,
		Name:     targetVerdictMapName,
		IsMap:    true,
		KeyType:  nftables.TypeMark,
		DataType: nftables.TypeVerdict,
	}
}

// SetupAccounting creates the accounting chain and the per-DG verdict map. Call it once after
// Setup. It does nothing when metrics are disabled, and it is safe to call again: it does nothing
// when the objects exist, and it starts over cleanly after a failed attempt. Anything a previous
// instance left behind in the netns is removed first, so the objects always start empty and the
// in-memory record matches the kernel.
func (m *Manager) SetupAccounting() error {
	if !m.metricsEnabled {
		return nil
	}
	m.acct.mu.Lock()
	defer m.acct.mu.Unlock()
	return m.setupAccountingLocked()
}

// setupAccountingLocked does the work of SetupAccounting. The caller holds acct.mu. The record is
// updated only after the kernel accepted the batch, so a failure leaves the Manager "not ready"
// and every accounting method keeps doing nothing.
func (m *Manager) setupAccountingLocked() error {
	if m.acct.ready {
		return nil
	}
	if m.table == nil {
		return errors.New("accounting requires Setup to have created the table")
	}

	m.acct.dgs = map[int]int{}
	m.acct.targets = map[int]struct{}{}
	m.acct.targetMap = nil

	if err := m.removeStaleAccounting(); err != nil {
		return err
	}

	// The set is added first: AddSet is the one call here that can fail while queueing, and
	// nothing else is queued yet.
	dgMap := m.newDGMap()
	if err := m.conn.AddSet(dgMap, nil); err != nil {
		return fmt.Errorf("failed to add %s: %w", dgVerdictMapName, err)
	}
	chain := m.conn.AddChain(&nftables.Chain{
		Name:     targetAccountingChainName,
		Table:    m.table,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookPrerouting,
		Priority: new(*nftables.ChainPriorityFilter + 2),
	})
	m.conn.AddRule(m.dispatchRule(chain, dgMap))
	if err := m.conn.Flush(); err != nil {
		return fmt.Errorf("failed to create the accounting chain: %w", err)
	}

	m.acct.chain = chain
	m.acct.dgMap = dgMap
	m.acct.ready = true
	return nil
}

// dispatchRule returns the rule that sends a marked packet through a verdict map. A mark with no
// entry in the map leaves the lookup without a verdict, and the packet continues unchanged.
func (m *Manager) dispatchRule(chain *nftables.Chain, set *nftables.Set) *nftables.Rule {
	return &nftables.Rule{
		Table: m.table,
		Chain: chain,
		Exprs: []expr.Any{
			&expr.Meta{Key: expr.MetaKeyMARK, Register: 1},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: markBytes(0)},
			&expr.Lookup{
				SourceRegister: 1,
				IsDestRegSet:   true,
				DestRegister:   unix.NFT_REG_VERDICT,
				SetName:        set.Name,
				SetID:          set.ID,
			},
		},
	}
}

// removeStaleAccounting queues the removal of every accounting object in the table and flushes the
// batch. Order matters: the accounting chain is flushed first so no rule uses the maps, the maps
// go next so no element jumps to a counter chain, and only then are the counter chains deleted.
func (m *Manager) removeStaleAccounting() error {
	chains, err := m.conn.ListChainsOfTableFamily(nftables.TableFamilyINet)
	if err != nil {
		return fmt.Errorf("failed to list chains: %w", err)
	}
	sets, err := m.conn.GetSets(m.table)
	if err != nil {
		return fmt.Errorf("failed to list sets: %w", err)
	}

	var counterChains []*nftables.Chain
	hasAccountingChain := false
	for _, c := range chains {
		if c.Table == nil || c.Table.Name != m.tableName {
			continue
		}
		switch {
		case c.Name == targetAccountingChainName:
			hasAccountingChain = true
		case strings.HasPrefix(c.Name, dgChainPrefix), strings.HasPrefix(c.Name, targetChainPrefix):
			counterChains = append(counterChains, c)
		}
	}
	if hasAccountingChain {
		m.conn.FlushChain(&nftables.Chain{Name: targetAccountingChainName, Table: m.table})
	}
	for _, s := range sets {
		if s.Name == dgVerdictMapName || s.Name == targetVerdictMapName {
			m.conn.DelSet(s)
		}
	}
	for _, c := range counterChains {
		m.conn.FlushChain(c)
		m.conn.DelChain(c)
	}
	return m.conn.Flush()
}

// checkElements runs the element encoding without queueing anything on the real connection. The
// library keeps queued messages until the next Flush, so an encoding error found after other
// objects were queued would leave half a batch behind. Checking first avoids that.
func checkElements(remove bool, set *nftables.Set, elems []nftables.SetElement) error {
	scratch := &nftables.Conn{} // never flushed
	if remove {
		return scratch.SetDeleteElements(set, elems)
	}
	return scratch.SetAddElements(set, elems)
}

// queueCounterChain queues a counter chain holding a single counter rule.
func (m *Manager) queueCounterChain(name string) {
	chain := m.conn.AddChain(&nftables.Chain{Name: name, Table: m.table})
	m.conn.AddRule(&nftables.Rule{Table: m.table, Chain: chain, Exprs: []expr.Any{&expr.Counter{}}})
}

// queueDropChain queues the removal of a counter chain.
func (m *Manager) queueDropChain(name string) {
	chain := &nftables.Chain{Name: name, Table: m.table}
	m.conn.FlushChain(chain)
	m.conn.DelChain(chain)
}

func dgElements(base, count int) []nftables.SetElement {
	return []nftables.SetElement{
		{Key: markBytes(base), VerdictData: &expr.Verdict{Kind: expr.VerdictJump, Chain: dgChainName(base)}},
		{Key: markBytes(base + count), IntervalEnd: true}, // exclusive upper bound
	}
}

func dgRemoveElements(base, count int) []nftables.SetElement {
	return []nftables.SetElement{
		{Key: markBytes(base)},
		{Key: markBytes(base + count), IntervalEnd: true},
	}
}

// InstallDGCounters installs the per-DG counter for the fwmark range [base, base+count). It is
// idempotent: installing the same range again changes nothing and keeps the counter. Call it when
// the DG's nfqlb instance is created, and again on later reconciles: if SetupAccounting failed
// earlier, this retries it. No-op when metrics are disabled.
func (m *Manager) InstallDGCounters(base, count int) error {
	if !m.metricsEnabled {
		return nil
	}
	if base < 1 || count < 1 {
		return fmt.Errorf("invalid fwmark range base=%d count=%d", base, count)
	}

	m.acct.mu.Lock()
	defer m.acct.mu.Unlock()

	if err := m.setupAccountingLocked(); err != nil {
		return err
	}
	if installed, ok := m.acct.dgs[base]; ok {
		if installed != count {
			return fmt.Errorf("fwmark range at %d is already installed with count %d, not %d", base, installed, count)
		}
		return nil
	}

	elems := dgElements(base, count)
	if err := checkElements(false, m.acct.dgMap, elems); err != nil {
		return fmt.Errorf("invalid DG range %d+%d: %w", base, count, err)
	}
	m.queueCounterChain(dgChainName(base))
	if err := m.conn.SetAddElements(m.acct.dgMap, elems); err != nil {
		return fmt.Errorf("failed to queue DG range %d+%d: %w", base, count, err)
	}
	if err := m.conn.Flush(); err != nil {
		return fmt.Errorf("failed to install DG counter for range %d+%d: %w", base, count, err)
	}
	m.acct.dgs[base] = count
	return nil
}

// RemoveDGCounters removes the per-DG counter for [base, base+count) together with every
// per-target counter inside that range. Call it when the DG's nfqlb instance is deleted. Map
// elements are removed before the chains they jump to, all in one atomic batch. Safe to call when
// nothing is installed for the range, and a no-op when metrics are disabled.
func (m *Manager) RemoveDGCounters(base, count int) error {
	if !m.metricsEnabled {
		return nil
	}

	m.acct.mu.Lock()
	defer m.acct.mu.Unlock()

	if !m.acct.ready {
		return nil // nothing was installed
	}
	installed, hasDG := m.acct.dgs[base]
	if hasDG && installed != count {
		return fmt.Errorf("fwmark range at %d is installed with count %d, not %d", base, installed, count)
	}
	// Target counters in the range are removed even when the DG counter was never installed, so
	// a failed install cannot leave them behind.
	marks := m.targetMarksInRange(base, count)
	if !hasDG && len(marks) == 0 {
		return nil
	}

	var targetElems []nftables.SetElement
	if len(marks) > 0 {
		targetElems = targetRemoveElements(marks)
		if err := checkElements(true, m.acct.targetMap, targetElems); err != nil {
			return fmt.Errorf("invalid target counters in range %d+%d: %w", base, count, err)
		}
	}
	if hasDG {
		if err := checkElements(true, m.acct.dgMap, dgRemoveElements(base, count)); err != nil {
			return fmt.Errorf("invalid DG range %d+%d: %w", base, count, err)
		}
	}

	if len(marks) > 0 {
		m.queueRemoveTargets(m.acct.targetMap, targetElems, marks)
	}
	if hasDG {
		if err := m.conn.SetDeleteElements(m.acct.dgMap, dgRemoveElements(base, count)); err != nil {
			return fmt.Errorf("failed to queue removal of DG range %d+%d: %w", base, count, err)
		}
		m.queueDropChain(dgChainName(base))
	}
	if err := m.conn.Flush(); err != nil {
		return fmt.Errorf("failed to remove DG counter for range %d+%d: %w", base, count, err)
	}
	delete(m.acct.dgs, base)
	for _, mark := range marks {
		delete(m.acct.targets, mark)
	}
	return nil
}

// ReconcileTargetCounters converges the per-target counters of the DG owning [base, base+count)
// to the given set of target identifiers: a counter is added for a new identifier and removed for
// one that is gone. Counters of unchanged identifiers are untouched. Only for per-target mode;
// the per-target map and its dispatch rule are created on first use. No-op when metrics are
// disabled.
//
// An identifier is recycled by the Maglev allocator, so a counter continues across a Pod change
// when the identifier is reassigned before the next reconcile.
func (m *Manager) ReconcileTargetCounters(base, count int, ids map[int]struct{}) error {
	if !m.metricsEnabled {
		return nil
	}
	for id := range ids {
		if id < 0 || id >= count {
			return fmt.Errorf("target identifier %d is outside the fwmark range %d+%d", id, base, count)
		}
	}

	m.acct.mu.Lock()
	defer m.acct.mu.Unlock()

	if err := m.setupAccountingLocked(); err != nil {
		return err
	}

	desired := make([]int, 0, len(ids))
	for id := range ids {
		desired = append(desired, base+id)
	}
	toAdd, toRemove := diffMarks(m.targetMarksInRange(base, count), desired)
	if len(toAdd) == 0 && len(toRemove) == 0 {
		return nil
	}

	addElems := make([]nftables.SetElement, 0, len(toAdd))
	for _, mark := range toAdd {
		addElems = append(addElems, nftables.SetElement{
			Key:         markBytes(mark),
			VerdictData: &expr.Verdict{Kind: expr.VerdictJump, Chain: targetChainName(mark)},
		})
	}
	removeElems := targetRemoveElements(toRemove)
	check := m.acct.targetMap
	if check == nil {
		check = m.newTargetMap()
	}
	if err := checkElements(false, check, addElems); err != nil {
		return fmt.Errorf("invalid target counters in range %d+%d: %w", base, count, err)
	}
	if err := checkElements(true, check, removeElems); err != nil {
		return fmt.Errorf("invalid target counters in range %d+%d: %w", base, count, err)
	}

	targetMap := m.acct.targetMap
	if targetMap == nil {
		targetMap = m.newTargetMap()
		if err := m.conn.AddSet(targetMap, nil); err != nil {
			return fmt.Errorf("failed to add %s: %w", targetVerdictMapName, err)
		}
		m.conn.AddRule(m.dispatchRule(m.acct.chain, targetMap))
	}

	// Removals first, then additions.
	if len(toRemove) > 0 {
		m.queueRemoveTargets(targetMap, removeElems, toRemove)
	}
	if len(toAdd) > 0 {
		for _, mark := range toAdd {
			m.queueCounterChain(targetChainName(mark))
		}
		if err := m.conn.SetAddElements(targetMap, addElems); err != nil {
			return fmt.Errorf("failed to queue target counters: %w", err)
		}
	}
	if err := m.conn.Flush(); err != nil {
		return fmt.Errorf("failed to reconcile target counters for range %d+%d: %w", base, count, err)
	}
	m.acct.targetMap = targetMap
	for _, mark := range toRemove {
		delete(m.acct.targets, mark)
	}
	for _, mark := range toAdd {
		m.acct.targets[mark] = struct{}{}
	}
	return nil
}

func targetRemoveElements(marks []int) []nftables.SetElement {
	elems := make([]nftables.SetElement, 0, len(marks))
	for _, mark := range marks {
		elems = append(elems, nftables.SetElement{Key: markBytes(mark)})
	}
	return elems
}

// queueRemoveTargets queues removal of the per-target counters for the given fwmarks: the map
// elements first, then the chains. The elements must have passed checkElements, so queueing them
// cannot fail.
func (m *Manager) queueRemoveTargets(targetMap *nftables.Set, elems []nftables.SetElement, marks []int) {
	// Cannot fail: the same call succeeded in checkElements.
	_ = m.conn.SetDeleteElements(targetMap, elems)
	for _, mark := range marks {
		m.queueDropChain(targetChainName(mark))
	}
}

// targetMarksInRange returns the installed per-target fwmarks inside [base, base+count), sorted.
// The caller holds acct.mu.
func (m *Manager) targetMarksInRange(base, count int) []int {
	var marks []int
	for mark := range m.acct.targets {
		if mark >= base && mark < base+count {
			marks = append(marks, mark)
		}
	}
	slices.Sort(marks)
	return marks
}

// diffMarks returns the fwmarks to add (desired but not installed) and to remove (installed but
// not desired), both sorted.
func diffMarks(installed, desired []int) (toAdd, toRemove []int) {
	have := make(map[int]struct{}, len(installed))
	for _, mark := range installed {
		have[mark] = struct{}{}
	}
	want := make(map[int]struct{}, len(desired))
	for _, mark := range desired {
		want[mark] = struct{}{}
		if _, ok := have[mark]; !ok {
			toAdd = append(toAdd, mark)
		}
	}
	for _, mark := range installed {
		if _, ok := want[mark]; !ok {
			toRemove = append(toRemove, mark)
		}
	}
	slices.Sort(toAdd)
	slices.Sort(toRemove)
	return toAdd, toRemove
}

// counterRead is one counter chain to read, and the series it belongs to.
type counterRead struct {
	chain  string
	dg     string
	target string // empty for the DG counter
}

// PacketByteCounts reads the forwarded packet/byte totals, fresh from the kernel: one rule dump
// per counter chain. perDG is keyed by DG name; perTarget by {DG, target identifier} and is empty
// unless per-target counters are installed. The DG name for a fwmark range comes from the ranges
// argument, which the caller (the controller) owns, so this stays a read of kernel counters. A
// range that is not installed with the same size is skipped.
//
// Both maps are empty when metrics are disabled. When metrics are enabled but SetupAccounting has
// not succeeded, it returns ErrAccountingNotReady so the caller can count a failed read.
//
// The chain list is taken under the lock and the dumps run outside it, so a slow dump does not
// hold up reconcile. A chain removed in between is skipped for this read.
func (m *Manager) PacketByteCounts(ranges map[string]DGRange) (perDG map[string]Counts, perTarget map[DGTarget]Counts, err error) {
	perDG = map[string]Counts{}
	perTarget = map[DGTarget]Counts{}
	if !m.metricsEnabled {
		return perDG, perTarget, nil
	}

	m.acct.mu.Lock()
	if !m.acct.ready {
		m.acct.mu.Unlock()
		return nil, nil, ErrAccountingNotReady
	}
	var reads []counterRead
	for name, r := range ranges {
		if m.acct.dgs[r.Base] == r.Count {
			reads = append(reads, counterRead{chain: dgChainName(r.Base), dg: name})
		}
		for _, mark := range m.targetMarksInRange(r.Base, r.Count) {
			reads = append(reads, counterRead{chain: targetChainName(mark), dg: name, target: strconv.Itoa(mark - r.Base)})
		}
	}
	m.acct.mu.Unlock()

	for _, rd := range reads {
		c, found, err := m.readCounter(rd.chain)
		if err != nil {
			return nil, nil, err
		}
		if !found {
			continue // removed since the list was taken
		}
		if rd.target == "" {
			perDG[rd.dg] = c
		} else {
			perTarget[DGTarget{DG: rd.dg, Target: rd.target}] = c
		}
	}
	return perDG, perTarget, nil
}

// readCounter returns the totals of the counter rule in the named counter chain. found is false
// when the chain has no rules, which is also what a dump of a chain that does not exist returns:
// the kernel gives an empty list, not an error.
func (m *Manager) readCounter(chain string) (c Counts, found bool, err error) {
	rules, err := m.conn.GetRules(m.table, &nftables.Chain{Name: chain, Table: m.table})
	if err != nil {
		return Counts{}, false, fmt.Errorf("failed to read counter chain %s: %w", chain, err)
	}
	if len(rules) == 0 {
		return Counts{}, false, nil
	}
	for _, r := range rules {
		for _, e := range r.Exprs {
			if cnt, ok := e.(*expr.Counter); ok {
				return Counts{Packets: cnt.Packets, Bytes: cnt.Bytes}, true, nil
			}
		}
	}
	return Counts{}, false, fmt.Errorf("counter chain %s has no counter rule", chain)
}
