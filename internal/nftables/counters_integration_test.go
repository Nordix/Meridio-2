//go:build integration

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
	"fmt"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// These tests check how the google/nftables library must encode an INTERVAL verdict map (fwmark
// range -> jump to a per-range counter chain), and that the kernel then dispatches real packets to
// the right counter. The library documents plain vmaps and plain interval sets, but not the two
// combined, so the element encoding has to be proven against a real kernel.
//
// One range is written as a start element carrying the verdict, plus a separate end element
// flagged NFT_SET_ELEM_INTERVAL_END whose key is the exclusive upper bound (how `nft` writes a
// range for a plain interval set). The other candidate, a single element with
// NFTA_SET_ELEM_KEY_END set, was tried and the kernel rejects it with EINVAL for a verdict map.
//
// Traffic is real: loopback packets get a fwmark from a rule in an earlier hook, then the counter
// chain they reach is read back. Only the nftables objects and the packet path are exercised, not
// nfqlb.

// settleTime is how long a test waits before asserting that no extra packet was counted.
const settleTime = 200 * time.Millisecond

const (
	vmapTableName   = "vmap-acct"
	vmapMarkChain   = "setmark"
	vmapAcctChain   = "target-accounting"
	vmapVerdictMap  = "dg-verdict"
	vmapPayloadSize = 10
	// ip(20) + udp(8) + payload: the length nftables counts for a locally delivered packet at
	// prerouting.
	vmapPacketBytes = 20 + 8 + vmapPayloadSize
)

// vmapRange is one DistributionGroup's fwmark range [base, base+count).
type vmapRange struct {
	base, count int
}

func (r vmapRange) chain() string { return fmt.Sprintf("fw-%d", r.base) }

func vmapMark(m int) []byte { return binaryutil.NativeEndian.PutUint32(uint32(m)) }

// vmapRanges are two ADJACENT ranges: A=[5002,5034) and B=[5034,5050). Adjacency is deliberate:
// the end element of A and the start element of B share the key 5034.
var vmapRanges = []vmapRange{{base: 5002, count: 32}, {base: 5034, count: 16}}

// vmapElements builds the start and end map elements for the given ranges.
func vmapElements(ranges []vmapRange) []nftables.SetElement {
	var elems []nftables.SetElement
	for _, r := range ranges {
		jump := &expr.Verdict{Kind: expr.VerdictJump, Chain: r.chain()}
		elems = append(elems,
			nftables.SetElement{Key: vmapMark(r.base), VerdictData: jump},
			nftables.SetElement{Key: vmapMark(r.base + r.count), IntervalEnd: true},
		)
	}
	return elems
}

// vmapBuild creates the table, the interval verdict map one counter
// chain per range, the dispatch rule, and (for traffic) a hook that sets a fwmark from the UDP
// destination port. It returns the connection error from the single atomic flush, if any.
func vmapBuild(conn *nftables.Conn, ranges []vmapRange, portToMark map[uint16]int) (*nftables.Table, *nftables.Set, error) {
	table := conn.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: vmapTableName})

	// Counter chains, one per range. A regular chain (no hook) holding a single counter rule.
	chains := map[string]*nftables.Chain{}
	for _, r := range ranges {
		c := conn.AddChain(&nftables.Chain{Name: r.chain(), Table: table})
		conn.AddRule(&nftables.Rule{Table: table, Chain: c, Exprs: []expr.Any{&expr.Counter{}}})
		chains[r.chain()] = c
	}

	set := &nftables.Set{
		Table:    table,
		Name:     vmapVerdictMap,
		IsMap:    true,
		Interval: true,
		KeyType:  nftables.TypeMark,
		DataType: nftables.TypeVerdict,
	}
	if err := conn.AddSet(set, vmapElements(ranges)); err != nil {
		return table, set, fmt.Errorf("AddSet: %w", err)
	}

	// Accounting chain: same hook and priority as production (prerouting, filter+2).
	acct := conn.AddChain(&nftables.Chain{
		Name:     vmapAcctChain,
		Table:    table,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookPrerouting,
		Priority: new(*nftables.ChainPriorityFilter + 2),
	})
	conn.AddRule(&nftables.Rule{
		Table: table,
		Chain: acct,
		Exprs: []expr.Any{
			&expr.Meta{Key: expr.MetaKeyMARK, Register: 1},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: vmapMark(0)},
			&expr.Lookup{
				SourceRegister: 1,
				IsDestRegSet:   true,
				DestRegister:   unix.NFT_REG_VERDICT,
				SetName:        set.Name,
				SetID:          set.ID,
			},
		},
	})

	// Mark-setting hook before the accounting chain (raw priority), standing in for nfqlb which
	// sets the fwmark in production.
	if len(portToMark) > 0 {
		setmark := conn.AddChain(&nftables.Chain{
			Name:     vmapMarkChain,
			Table:    table,
			Type:     nftables.ChainTypeFilter,
			Hooknum:  nftables.ChainHookPrerouting,
			Priority: nftables.ChainPriorityRaw,
		})
		for port, mark := range portToMark {
			conn.AddRule(&nftables.Rule{
				Table: table,
				Chain: setmark,
				Exprs: []expr.Any{
					&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
					&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_UDP}},
					&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
					&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(port)},
					&expr.Immediate{Register: 1, Data: vmapMark(mark)},
					&expr.Meta{Key: expr.MetaKeyMARK, SourceRegister: true, Register: 1},
				},
			})
		}
	}

	return table, set, conn.Flush()
}

// vmapCounter returns the packet/byte totals of the counter rule in the named chain.
func vmapCounter(t *testing.T, conn *nftables.Conn, table *nftables.Table, chain string) (packets, bytes uint64) {
	t.Helper()
	rules, err := conn.GetRules(table, &nftables.Chain{Name: chain, Table: table})
	require.NoError(t, err, "read counter chain %s", chain)
	require.NotEmpty(t, rules, "chain %s has no rule", chain)
	for _, e := range rules[0].Exprs {
		if c, ok := e.(*expr.Counter); ok {
			return c.Packets, c.Bytes
		}
	}
	t.Fatalf("chain %s: first rule has no counter expression", chain)
	return 0, 0
}

// vmapSendUDP sends one UDP datagram to 127.0.0.1:port from the current (locked) thread, so it
// goes through the test network namespace.
func vmapSendUDP(t *testing.T, port uint16) {
	t.Helper()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	require.NoError(t, err)
	defer func() { _ = unix.Close(fd) }()
	err = unix.Sendto(fd, make([]byte, vmapPayloadSize), 0,
		&unix.SockaddrInet4{Port: int(port), Addr: [4]byte{127, 0, 0, 1}})
	require.NoError(t, err)
}

func vmapLoopbackUp(t *testing.T) {
	t.Helper()
	lo, err := netlink.LinkByName("lo")
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetUp(lo))
}

// TestIntegration_IntervalVerdictMap_Encoding proves with real packets that each fwmark reaches
// exactly the counter chain of the range containing it, including both edges of adjacent ranges.
func TestIntegration_IntervalVerdictMap_Encoding(t *testing.T) {
	// UDP destination port -> fwmark. The marks probe the range edges:
	//   5002 first of A, 5033 last of A, 5034 first of B (adjacent), 5049 last of B,
	//   5050 just past B, 5001 just below A, and a port with no mark rule (mark 0).
	portToMark := map[uint16]int{
		9001: 5002, 9002: 5033, 9003: 5034, 9004: 5049, 9005: 5050, 9006: 5001,
	}
	sendPorts := []uint16{9001, 9002, 9003, 9004, 9005, 9006, 9007}
	// Expected packets per counter chain.
	want := map[string]uint64{"fw-5002": 2, "fw-5034": 2}

	conn := newTestConn(t)
	table, _, err := vmapBuild(conn, vmapRanges, portToMark)
	require.NoError(t, err)

	vmapLoopbackUp(t)
	for _, port := range sendPorts {
		vmapSendUDP(t, port)
	}

	// Packets on loopback are processed in softirq; wait until the expected counts show up.
	require.Eventually(t, func() bool {
		for chain, n := range want {
			p, _ := vmapCounter(t, conn, table, chain)
			if p < n {
				return false
			}
		}
		return true
	}, 3*time.Second, 50*time.Millisecond, "counters did not reach the expected packet counts")
	// A count that must NOT happen has no event to wait for, so give a stray extra packet time to
	// arrive before asserting the exact totals.
	time.Sleep(settleTime)

	for chain, n := range want {
		p, b := vmapCounter(t, conn, table, chain)
		assert.Equal(t, n, p, "%s packets", chain)
		assert.Equal(t, n*vmapPacketBytes, b, "%s bytes (ip+udp+payload per packet)", chain)
	}
}

// TestIntegration_IntervalVerdictMap_AddRemoveAdjacent proves that removing one range and adding
// another next to a surviving range, in one atomic batch, leaves the surviving range's counter
// intact and still dispatching. A's end element and B's start element share the key 5034, so
// deleting A's end element must not take B's start with it.
func TestIntegration_IntervalVerdictMap_AddRemoveAdjacent(t *testing.T) {
	portToMark := map[uint16]int{
		9001: 5002, // first of A
		9003: 5034, // first of B (adjacent to A)
		9004: 5049, // last of B
		9005: 5050, // first of C (adjacent to B), added later
	}
	a, b := vmapRanges[0], vmapRanges[1]
	c := vmapRange{base: 5050, count: 10}

	conn := newTestConn(t)
	table, set, err := vmapBuild(conn, []vmapRange{a, b}, portToMark)
	require.NoError(t, err)
	vmapLoopbackUp(t)

	// Step 1: one packet to A, one to B. 9005 maps to 5050, which no chain owns yet.
	for _, port := range []uint16{9001, 9003, 9005} {
		vmapSendUDP(t, port)
	}
	require.Eventually(t, func() bool {
		pa, _ := vmapCounter(t, conn, table, a.chain())
		pb, _ := vmapCounter(t, conn, table, b.chain())
		return pa == 1 && pb == 1
	}, 3*time.Second, 50*time.Millisecond)

	// Step 2, one batch: add C, drop A. Elements are removed before the chain they jump to.
	cChain := conn.AddChain(&nftables.Chain{Name: c.chain(), Table: table})
	conn.AddRule(&nftables.Rule{Table: table, Chain: cChain, Exprs: []expr.Any{&expr.Counter{}}})
	require.NoError(t, conn.SetAddElements(set, vmapElements([]vmapRange{c})))
	require.NoError(t, conn.SetDeleteElements(set, []nftables.SetElement{
		{Key: vmapMark(a.base)},
		{Key: vmapMark(a.base + a.count), IntervalEnd: true},
	}))
	aChain := &nftables.Chain{Name: a.chain(), Table: table}
	conn.FlushChain(aChain)
	conn.DelChain(aChain)
	require.NoError(t, conn.Flush(), "atomic add C / remove A")

	// Step 3: A's mark no longer reaches any chain; B keeps counting from where it was; C counts.
	for _, port := range []uint16{9001, 9003, 9004, 9005} {
		vmapSendUDP(t, port)
	}
	require.Eventually(t, func() bool {
		pb, _ := vmapCounter(t, conn, table, b.chain())
		pc, _ := vmapCounter(t, conn, table, c.chain())
		return pb == 3 && pc == 1
	}, 3*time.Second, 50*time.Millisecond, "B should be 1 (kept) + 2 new, C should be 1")
	time.Sleep(settleTime) // see the Encoding test: a count that must not happen has no event

	pb, bb := vmapCounter(t, conn, table, b.chain())
	assert.Equal(t, uint64(3), pb, "B packets")
	assert.Equal(t, 3*uint64(vmapPacketBytes), bb, "B bytes")
	pc, _ := vmapCounter(t, conn, table, c.chain())
	assert.Equal(t, uint64(1), pc, "C packets")

	chains, err := conn.ListChainsOfTableFamily(nftables.TableFamilyINet)
	require.NoError(t, err)
	for _, ch := range chains {
		assert.NotEqual(t, a.chain(), ch.Name, "A's chain should be gone")
	}
}

// newAccountingManager returns a Manager with metrics enabled, set up in the test namespace.
func newAccountingManager(t *testing.T, conn *nftables.Conn, enabled bool) *Manager {
	t.Helper()
	m := &Manager{
		tableName:       sharedTableName,
		queueNum:        0,
		queueTotal:      1,
		nolbFwmark:      5000,
		notargetsFwmark: 5001,
		conn:            conn,
		metricsEnabled:  enabled,
	}
	require.NoError(t, m.Setup())
	require.NoError(t, m.SetupAccounting())
	return m
}

// markByPort adds a hook before the accounting chain that sets a fwmark from the UDP destination
// port, standing in for nfqlb. It uses its own table so it survives Manager.Setup.
func markByPort(t *testing.T, conn *nftables.Conn, portToMark map[uint16]int) {
	t.Helper()
	table := conn.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: "test-marks"})
	chain := conn.AddChain(&nftables.Chain{
		Name:     "setmark",
		Table:    table,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookPrerouting,
		Priority: nftables.ChainPriorityRaw,
	})
	for port, mark := range portToMark {
		conn.AddRule(&nftables.Rule{
			Table: table,
			Chain: chain,
			Exprs: []expr.Any{
				&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_UDP}},
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(port)},
				&expr.Immediate{Register: 1, Data: vmapMark(mark)},
				&expr.Meta{Key: expr.MetaKeyMARK, SourceRegister: true, Register: 1},
			},
		})
	}
	require.NoError(t, conn.Flush())
	vmapLoopbackUp(t)
}

// sendN sends n UDP packets to the port.
func sendN(t *testing.T, port uint16, n int) {
	t.Helper()
	for range n {
		vmapSendUDP(t, port)
	}
}

// eventuallyPackets waits until the per-DG packet count of name reaches want, then waits a little
// longer and requires it is still exactly want (a stray extra count would show).
func eventuallyDGPackets(t *testing.T, m *Manager, ranges map[string]DGRange, name string, want uint64) Counts {
	t.Helper()
	require.Eventually(t, func() bool {
		perDG, _, err := m.PacketByteCounts(ranges)
		require.NoError(t, err)
		return perDG[name].Packets >= want
	}, 3*time.Second, 50*time.Millisecond, "DG %s did not reach %d packets", name, want)
	time.Sleep(settleTime) // a count that must not happen has no event to wait for
	perDG, _, err := m.PacketByteCounts(ranges)
	require.NoError(t, err)
	require.Equal(t, want, perDG[name].Packets, "DG %s packets", name)
	return perDG[name]
}

func chainNames(t *testing.T, conn *nftables.Conn) map[string]bool {
	t.Helper()
	chains, err := conn.ListChainsOfTableFamily(nftables.TableFamilyINet)
	require.NoError(t, err)
	names := map[string]bool{}
	for _, c := range chains {
		if c.Table.Name == sharedTableName {
			names[c.Name] = true
		}
	}
	return names
}

// TestIntegration_DGCounters_InstallRemoveKeepsOthers installs two adjacent DG ranges one after
// the other, removes the first, and checks the second keeps its count and keeps dispatching.
func TestIntegration_DGCounters_InstallRemoveKeepsOthers(t *testing.T) {
	conn := newTestConn(t)
	m := newAccountingManager(t, conn, true)
	// A=[5002,5034) and B=[5034,5050) are adjacent.
	markByPort(t, conn, map[uint16]int{9001: 5002, 9002: 5033, 9003: 5034, 9004: 5049, 9005: 5050})
	a, b := DGRange{Base: 5002, Count: 32}, DGRange{Base: 5034, Count: 16}
	ranges := map[string]DGRange{"dg-a": a, "dg-b": b}

	require.NoError(t, m.InstallDGCounters(a.Base, a.Count))
	require.NoError(t, m.InstallDGCounters(b.Base, b.Count))
	require.NoError(t, m.InstallDGCounters(a.Base, a.Count), "installing again must be a no-op")
	assert.Error(t, m.InstallDGCounters(a.Base, 8), "same base, different size must be refused")

	// Edges: first/last of A, first/last of B, and one past B (not counted).
	sendN(t, 9001, 1)
	sendN(t, 9002, 1)
	sendN(t, 9003, 2)
	sendN(t, 9004, 1)
	sendN(t, 9005, 4)
	ca := eventuallyDGPackets(t, m, ranges, "dg-a", 2)
	cb := eventuallyDGPackets(t, m, ranges, "dg-b", 3)
	assert.Equal(t, 2*uint64(vmapPacketBytes), ca.Bytes)
	assert.Equal(t, 3*uint64(vmapPacketBytes), cb.Bytes)

	// Remove A. B keeps its count; A's chain is gone; A's marks reach nothing.
	require.NoError(t, m.RemoveDGCounters(a.Base, a.Count))
	require.NoError(t, m.RemoveDGCounters(a.Base, a.Count), "removing again must be a no-op")
	assert.False(t, chainNames(t, conn)[dgChainName(a.Base)], "A's counter chain should be gone")
	sendN(t, 9001, 3)
	sendN(t, 9003, 1)
	delete(ranges, "dg-a")
	eventuallyDGPackets(t, m, ranges, "dg-b", 4)

	// Install A again: its counter starts from zero and B is still unaffected.
	require.NoError(t, m.InstallDGCounters(a.Base, a.Count))
	ranges["dg-a"] = a
	sendN(t, 9001, 1)
	eventuallyDGPackets(t, m, ranges, "dg-a", 1)
	eventuallyDGPackets(t, m, ranges, "dg-b", 4)
}

// TestIntegration_TargetCounters_ReconcileKeepsUnchanged checks that adding and removing target
// identifiers leaves the counters of the other identifiers and the DG counter alone.
func TestIntegration_TargetCounters_ReconcileKeepsUnchanged(t *testing.T) {
	conn := newTestConn(t)
	m := newAccountingManager(t, conn, true)
	r := DGRange{Base: 5002, Count: 32}
	ranges := map[string]DGRange{"dg-a": r}
	// Identifiers 0, 3, 5 of the DG.
	markByPort(t, conn, map[uint16]int{9000: 5002, 9003: 5005, 9005: 5007, 9006: 5008})

	require.NoError(t, m.InstallDGCounters(r.Base, r.Count))
	require.NoError(t, m.ReconcileTargetCounters(r.Base, r.Count, map[int]struct{}{0: {}, 3: {}}))
	sendN(t, 9000, 1)
	sendN(t, 9003, 2)
	sendN(t, 9005, 4) // identifier 5, no target counter yet: counted by the DG only
	eventuallyDGPackets(t, m, ranges, "dg-a", 7)
	_, perTarget, err := m.PacketByteCounts(ranges)
	require.NoError(t, err)
	assert.Equal(t, map[DGTarget]Counts{
		{DG: "dg-a", Target: "0"}: {Packets: 1, Bytes: vmapPacketBytes},
		{DG: "dg-a", Target: "3"}: {Packets: 2, Bytes: 2 * vmapPacketBytes},
	}, perTarget)

	// 0 leaves, 5 joins, 3 stays. One batch.
	require.NoError(t, m.ReconcileTargetCounters(r.Base, r.Count, map[int]struct{}{3: {}, 5: {}}))
	require.NoError(t, m.ReconcileTargetCounters(r.Base, r.Count, map[int]struct{}{3: {}, 5: {}}), "no change must be a no-op")
	sendN(t, 9000, 1) // identifier 0, no target counter any more
	sendN(t, 9003, 1)
	sendN(t, 9005, 1)
	eventuallyDGPackets(t, m, ranges, "dg-a", 10)
	_, perTarget, err = m.PacketByteCounts(ranges)
	require.NoError(t, err)
	assert.Equal(t, map[DGTarget]Counts{
		{DG: "dg-a", Target: "3"}: {Packets: 3, Bytes: 3 * vmapPacketBytes}, // kept its count
		{DG: "dg-a", Target: "5"}: {Packets: 1, Bytes: vmapPacketBytes},
	}, perTarget)
	assert.False(t, chainNames(t, conn)[targetChainName(5002)], "removed target's chain should be gone")

	// An identifier outside the range is refused and changes nothing.
	assert.Error(t, m.ReconcileTargetCounters(r.Base, r.Count, map[int]struct{}{32: {}}))

	// Removing the DG removes its target counters too.
	require.NoError(t, m.RemoveDGCounters(r.Base, r.Count))
	for name := range chainNames(t, conn) {
		assert.NotContains(t, name, dgChainPrefix)
		assert.NotContains(t, name, targetChainPrefix)
	}
}

// TestIntegration_Accounting_SetupResetsLeftovers checks that a second Manager in the same
// namespace (a restarted container) starts from clean accounting state.
func TestIntegration_Accounting_SetupResetsLeftovers(t *testing.T) {
	conn := newTestConn(t)
	first := newAccountingManager(t, conn, true)
	require.NoError(t, first.InstallDGCounters(5002, 32))
	require.NoError(t, first.ReconcileTargetCounters(5002, 32, map[int]struct{}{0: {}, 1: {}}))
	require.True(t, chainNames(t, conn)[targetChainName(5003)])

	second := newAccountingManager(t, conn, true)
	names := chainNames(t, conn)
	for name := range names {
		assert.NotContains(t, name, dgChainPrefix, "leftover DG chain")
		assert.NotContains(t, name, targetChainPrefix, "leftover target chain")
	}
	assert.True(t, names[targetAccountingChainName])

	// The new manager works over the same range without a name clash.
	require.NoError(t, second.InstallDGCounters(5002, 32))
	require.NoError(t, second.ReconcileTargetCounters(5002, 32, map[int]struct{}{0: {}}))
	perDG, _, err := second.PacketByteCounts(map[string]DGRange{"dg-a": {Base: 5002, Count: 32}})
	require.NoError(t, err)
	assert.Equal(t, Counts{}, perDG["dg-a"])
}

// TestIntegration_Accounting_DisabledInstallsNothing checks the no-op guarantee: with metrics
// disabled no accounting object exists and no call changes the kernel.
func TestIntegration_Accounting_DisabledInstallsNothing(t *testing.T) {
	conn := newTestConn(t)
	m := newAccountingManager(t, conn, false)

	require.NoError(t, m.InstallDGCounters(5002, 32))
	require.NoError(t, m.ReconcileTargetCounters(5002, 32, map[int]struct{}{0: {}}))
	perDG, perTarget, err := m.PacketByteCounts(map[string]DGRange{"dg-a": {Base: 5002, Count: 32}})
	require.NoError(t, err)
	assert.Empty(t, perDG)
	assert.Empty(t, perTarget)
	require.NoError(t, m.RemoveDGCounters(5002, 32))

	names := chainNames(t, conn)
	assert.False(t, names[targetAccountingChainName], "no accounting chain when metrics are disabled")
	for name := range names {
		assert.NotContains(t, name, dgChainPrefix)
		assert.NotContains(t, name, targetChainPrefix)
	}
	sets, err := conn.GetSets(&nftables.Table{Name: sharedTableName, Family: nftables.TableFamilyINet})
	require.NoError(t, err)
	for _, s := range sets {
		assert.NotEqual(t, dgVerdictMapName, s.Name)
		assert.NotEqual(t, targetVerdictMapName, s.Name)
	}
}

// TestIntegration_Accounting_SetupIsRepeatable checks that SetupAccounting can be called again
// without resetting counters, and that InstallDGCounters sets the accounting up by itself when
// SetupAccounting was never called or failed (the retry path).
func TestIntegration_Accounting_SetupIsRepeatable(t *testing.T) {
	conn := newTestConn(t)
	m := newAccountingManager(t, conn, true)
	r := DGRange{Base: 5002, Count: 32}
	ranges := map[string]DGRange{"dg-a": r}
	markByPort(t, conn, map[uint16]int{9001: 5002})

	require.NoError(t, m.InstallDGCounters(r.Base, r.Count))
	sendN(t, 9001, 2)
	eventuallyDGPackets(t, m, ranges, "dg-a", 2)

	require.NoError(t, m.SetupAccounting(), "second call must not reset anything")
	eventuallyDGPackets(t, m, ranges, "dg-a", 2)

	// A Manager whose SetupAccounting never ran: reads report not-ready, and Install repairs it.
	conn2 := newTestConn(t)
	late := &Manager{
		tableName: sharedTableName, queueNum: 0, queueTotal: 1, nolbFwmark: 5000, notargetsFwmark: 5001,
		conn: conn2, metricsEnabled: true,
	}
	require.NoError(t, late.Setup())
	_, _, err := late.PacketByteCounts(ranges)
	require.ErrorIs(t, err, ErrAccountingNotReady)

	require.NoError(t, late.InstallDGCounters(r.Base, r.Count))
	perDG, _, err := late.PacketByteCounts(ranges)
	require.NoError(t, err)
	assert.Equal(t, Counts{}, perDG["dg-a"])
}

// TestIntegration_Accounting_RemoveWithoutDGCounter checks that target counters in a range are
// removed even when the DG counter was never installed (for example its install failed).
func TestIntegration_Accounting_RemoveWithoutDGCounter(t *testing.T) {
	conn := newTestConn(t)
	m := newAccountingManager(t, conn, true)
	require.NoError(t, m.ReconcileTargetCounters(5002, 32, map[int]struct{}{0: {}, 1: {}}))
	require.True(t, chainNames(t, conn)[targetChainName(5002)])

	require.NoError(t, m.RemoveDGCounters(5002, 32))

	for name := range chainNames(t, conn) {
		assert.NotContains(t, name, targetChainPrefix)
	}
	_, perTarget, err := m.PacketByteCounts(map[string]DGRange{"dg-a": {Base: 5002, Count: 32}})
	require.NoError(t, err)
	assert.Empty(t, perTarget)
}

// TestIntegration_ReadCounter_MissingChainIsSkipped pins what the scrape relies on to skip a chain
// that was removed between listing and reading: a dump of a missing chain is "not found", not an
// error.
func TestIntegration_ReadCounter_MissingChainIsSkipped(t *testing.T) {
	conn := newTestConn(t)
	m := newAccountingManager(t, conn, true)
	require.NoError(t, m.InstallDGCounters(5002, 32))

	_, found, err := m.readCounter("fw-4242")
	require.NoError(t, err)
	assert.False(t, found)

	c, found, err := m.readCounter(dgChainName(5002))
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, Counts{}, c)
}
