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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChainNames(t *testing.T) {
	assert.Equal(t, "dg-5002", dgChainName(5002))
	assert.Equal(t, "fw-5002", targetChainName(5002))
	// A DG range starts at the fwmark of identifier 0, so the two kinds must never share a name.
	assert.NotEqual(t, dgChainName(5002), targetChainName(5002))
}

func TestDiffMarks(t *testing.T) {
	tests := []struct {
		name                string
		installed, desired  []int
		wantAdd, wantRemove []int
	}{
		{name: "both empty"},
		{name: "all new", desired: []int{5004, 5002}, wantAdd: []int{5002, 5004}},
		{name: "all gone", installed: []int{5004, 5002}, wantRemove: []int{5002, 5004}},
		{name: "unchanged", installed: []int{5002, 5003}, desired: []int{5003, 5002}},
		{name: "mixed", installed: []int{5002, 5003}, desired: []int{5003, 5010}, wantAdd: []int{5010}, wantRemove: []int{5002}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			add, remove := diffMarks(tt.installed, tt.desired)
			assert.Equal(t, tt.wantAdd, add)
			assert.Equal(t, tt.wantRemove, remove)
		})
	}
}

// With metrics disabled every accounting method does nothing and needs no kernel connection: the
// Manager here has no conn at all.
func TestAccountingNoOpWhenDisabled(t *testing.T) {
	m := &Manager{metricsEnabled: false}

	require.NoError(t, m.SetupAccounting())
	require.NoError(t, m.InstallDGCounters(5002, 32))
	require.NoError(t, m.ReconcileTargetCounters(5002, 32, map[int]struct{}{0: {}}))
	perDG, perTarget, err := m.PacketByteCounts(map[string]DGRange{"dg": {Base: 5002, Count: 32}})
	require.NoError(t, err)
	assert.Empty(t, perDG)
	assert.Empty(t, perTarget)
	require.NoError(t, m.RemoveDGCounters(5002, 32))
}

// With metrics enabled but accounting not set up, a read reports an error so the scrape counts a
// failed read, and removal has nothing to do.
func TestAccountingNotReady(t *testing.T) {
	m := &Manager{metricsEnabled: true}

	_, _, err := m.PacketByteCounts(map[string]DGRange{"dg": {Base: 5002, Count: 32}})
	require.ErrorIs(t, err, ErrAccountingNotReady)
	require.NoError(t, m.RemoveDGCounters(5002, 32))
}

// Invalid input is refused before any kernel call, so a Manager without a connection is enough.
func TestAccountingRejectsInvalidInput(t *testing.T) {
	m := &Manager{metricsEnabled: true}

	require.Error(t, m.InstallDGCounters(0, 32))
	require.Error(t, m.InstallDGCounters(5002, 0))
	require.Error(t, m.ReconcileTargetCounters(5002, 32, map[int]struct{}{32: {}}))
	require.Error(t, m.ReconcileTargetCounters(5002, 32, map[int]struct{}{-1: {}}))
}
