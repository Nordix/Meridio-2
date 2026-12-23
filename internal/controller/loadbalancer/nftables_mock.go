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

package loadbalancer

import nftablesmanager "github.com/nordix/meridio-2/internal/nftables"

// mockNftablesManager is a mock implementation for testing
type mockNftablesManager struct {
	setupCalled   bool
	setVIPsCalled bool
	cleanupCalled bool
	vips          []string
	setVIPsErr    error // when set, SetVIPs returns this error (and does not record vips)

	// packet/byte accounting tracking
	installedDGs         []nftablesmanager.DGRange // ranges passed to InstallDGCounters, in call order
	removedDGs           []nftablesmanager.DGRange // ranges passed to RemoveDGCounters, in call order
	targetsByRange       map[int]map[int]struct{}  // last ReconcileTargetCounters ids, keyed by range base
	setupAccountingCalls int
	setupAccountingErr   error
	removeErr            error
	installErr           error // when set, InstallDGCounters returns it
	targetErr            error // when set, ReconcileTargetCounters returns it
}

func newMockNftablesManager() *mockNftablesManager {
	return &mockNftablesManager{targetsByRange: map[int]map[int]struct{}{}}
}

func (m *mockNftablesManager) Setup() error {
	m.setupCalled = true
	return nil
}

func (m *mockNftablesManager) SetVIPs(cidrs []string) error {
	m.setVIPsCalled = true
	if m.setVIPsErr != nil {
		return m.setVIPsErr
	}
	m.vips = cidrs
	return nil
}

func (m *mockNftablesManager) Cleanup() error {
	m.cleanupCalled = true
	return nil
}

func (m *mockNftablesManager) SetupAccounting() error {
	m.setupAccountingCalls++
	return m.setupAccountingErr
}

func (m *mockNftablesManager) InstallDGCounters(base, count int) error {
	m.installedDGs = append(m.installedDGs, nftablesmanager.DGRange{Base: base, Count: count})
	return m.installErr
}

func (m *mockNftablesManager) RemoveDGCounters(base, count int) error {
	m.removedDGs = append(m.removedDGs, nftablesmanager.DGRange{Base: base, Count: count})
	return m.removeErr
}

func (m *mockNftablesManager) ReconcileTargetCounters(base, _ int, ids map[int]struct{}) error {
	if m.targetsByRange == nil {
		m.targetsByRange = map[int]map[int]struct{}{}
	}
	m.targetsByRange[base] = ids
	return m.targetErr
}

// PacketByteCounts has no kernel in unit tests. It reports one DG counter per range it was given,
// with the range base as the packet count, so a test can check which ranges the caller passed.
func (m *mockNftablesManager) PacketByteCounts(ranges map[string]nftablesmanager.DGRange) (map[string]nftablesmanager.Counts, map[nftablesmanager.DGTarget]nftablesmanager.Counts, error) {
	perDG := make(map[string]nftablesmanager.Counts, len(ranges))
	for name, r := range ranges {
		perDG[name] = nftablesmanager.Counts{Packets: uint64(r.Base)}
	}
	return perDG, map[nftablesmanager.DGTarget]nftablesmanager.Counts{}, nil
}
