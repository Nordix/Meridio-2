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

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	meridio2v1alpha1 "github.com/nordix/meridio-2/api/v1alpha1"
	"github.com/nordix/meridio-2/internal/common/readiness"
	"github.com/nordix/meridio-2/internal/nfqlb"
	nftablesmanager "github.com/nordix/meridio-2/internal/nftables"
)

var _ = Describe("packet/byte counters wiring", func() {
	const namespace = "default"

	var (
		ctx        context.Context
		controller *Controller
		mockNft    *mockNftablesManager
		distGroup  *meridio2v1alpha1.DistributionGroup
		wantRange  nftablesmanager.DGRange
	)

	endpoint := func(name string, id int32) meridio2v1alpha1.LoadBalancerEndpoint {
		return meridio2v1alpha1.LoadBalancerEndpoint{
			Target:     meridio2v1alpha1.EndpointTarget{Name: name, UID: "uid-" + name},
			Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0." + strconv.Itoa(int(id)+1), Family: meridio2v1alpha1.IPv4}},
			Identifier: new(id),
			Conditions: meridio2v1alpha1.EndpointConditions{Serving: true},
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		scheme := runtime.NewScheme()
		Expect(meridio2v1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(gatewayv1.Install(scheme)).To(Succeed())

		mockNft = newMockNftablesManager()
		controller = &Controller{
			Scheme:           scheme,
			GatewayName:      "test-gateway",
			GatewayNamespace: namespace,
			NFQLB:            newMockNFQLB(),
			Readiness:        readiness.NewManager(""),
			nftManager:       mockNft,
		}
		distGroup = &meridio2v1alpha1.DistributionGroup{Name: "test-distgroup", Namespace: namespace}
		wantRange = nftablesmanager.DGRange{Base: nfqlb.DefaultFwmarkBase + 2, Count: mockFwmarkCount}

		controller.Client = newFakeClient(scheme, newTestLBEPS(distGroup,
			[]meridio2v1alpha1.LoadBalancerEndpoint{endpoint("pod-1", 0), endpoint("pod-2", 3)}))
	})

	Context("metrics disabled", func() {
		It("installs nothing and records no range, even with per-target requested", func() {
			controller.MetricsEnabled = false
			controller.PerTargetMetrics = true

			Expect(controller.reconcileNFQLBInstance(ctx, distGroup)).To(Succeed())
			Expect(controller.reconcileTargets(ctx, distGroup)).To(Succeed())
			_, err := controller.cleanupDistributionGroup(ctx, distGroup.Name)
			Expect(err).ToNot(HaveOccurred())

			Expect(mockNft.installedDGs).To(BeEmpty())
			Expect(mockNft.removedDGs).To(BeEmpty())
			Expect(mockNft.targetsByRange).To(BeEmpty())
			Expect(controller.dgRanges).To(BeEmpty())
		})
	})

	Context("metrics enabled", func() {
		BeforeEach(func() { controller.MetricsEnabled = true })

		It("installs the per-DG counter with the instance and records its range", func() {
			Expect(controller.reconcileNFQLBInstance(ctx, distGroup)).To(Succeed())

			Expect(mockNft.installedDGs).To(Equal([]nftablesmanager.DGRange{wantRange}))
			Expect(controller.dgRanges).To(HaveKeyWithValue(distGroup.Name, wantRange))
		})

		It("retries the install on the next reconcile after a failure, without failing the reconcile", func() {
			mockNft.installErr = errors.New("nftables busy")
			Expect(controller.reconcileNFQLBInstance(ctx, distGroup)).To(Succeed())
			Expect(controller.dgRanges).ToNot(HaveKey(distGroup.Name), "range must not be recorded before the install worked")

			mockNft.installErr = nil
			Expect(controller.reconcileNFQLBInstance(ctx, distGroup)).To(Succeed())
			Expect(controller.dgRanges).To(HaveKeyWithValue(distGroup.Name, wantRange))
			Expect(mockNft.installedDGs).To(HaveLen(2), "one failed attempt, one retry")
		})

		It("does not reconcile per-target counters unless per-target is on", func() {
			Expect(controller.reconcileNFQLBInstance(ctx, distGroup)).To(Succeed())
			Expect(controller.reconcileTargets(ctx, distGroup)).To(Succeed())

			Expect(mockNft.targetsByRange).To(BeEmpty())
		})

		It("reconciles per-target counters with the live identifiers when per-target is on", func() {
			controller.PerTargetMetrics = true
			Expect(controller.reconcileNFQLBInstance(ctx, distGroup)).To(Succeed())
			Expect(controller.reconcileTargets(ctx, distGroup)).To(Succeed())

			Expect(mockNft.targetsByRange).To(HaveKey(wantRange.Base))
			ids := mockNft.targetsByRange[wantRange.Base]
			Expect(ids).To(HaveLen(2))
			Expect(ids).To(HaveKey(0))
			Expect(ids).To(HaveKey(3))
		})

		It("swallows a per-target counter failure so the DG is not requeued", func() {
			controller.PerTargetMetrics = true
			mockNft.targetErr = errors.New("nftables busy")
			Expect(controller.reconcileNFQLBInstance(ctx, distGroup)).To(Succeed())

			Expect(controller.reconcileTargets(ctx, distGroup)).To(Succeed())
			Expect(mockNft.targetsByRange).To(HaveKey(wantRange.Base), "the reconcile must have been attempted")
		})

		It("keeps the instance and its range when removing the counters fails, then finishes on retry", func() {
			Expect(controller.reconcileNFQLBInstance(ctx, distGroup)).To(Succeed())
			mockNft.removeErr = errors.New("nftables busy")

			_, err := controller.cleanupDistributionGroup(ctx, distGroup.Name)

			// The DG is requeued, and the fwmark range stays reserved: a new instance must not
			// be able to get a range whose old counters still exist.
			Expect(err).To(HaveOccurred())
			Expect(controller.instances).To(HaveKey(distGroup.Name))
			Expect(controller.NFQLB.(*mockNFQLB).instances).To(HaveKey(distGroup.Name), "DeleteInstance must not run")
			Expect(controller.dgRanges).To(HaveKey(distGroup.Name))

			mockNft.removeErr = nil
			_, err = controller.cleanupDistributionGroup(ctx, distGroup.Name)

			Expect(err).ToNot(HaveOccurred())
			Expect(controller.instances).ToNot(HaveKey(distGroup.Name))
			Expect(controller.NFQLB.(*mockNFQLB).instances).ToNot(HaveKey(distGroup.Name))
			Expect(controller.dgRanges).ToNot(HaveKey(distGroup.Name))
			Expect(mockNft.removedDGs).To(Equal([]nftablesmanager.DGRange{wantRange, wantRange}), "one failed attempt, one retry")
		})

		It("removes the counters again on retry when DeleteInstance fails", func() {
			Expect(controller.reconcileNFQLBInstance(ctx, distGroup)).To(Succeed())
			controller.NFQLB.(*mockNFQLB).deleteInstanceErr = errors.New("nfqlb busy")

			_, err := controller.cleanupDistributionGroup(ctx, distGroup.Name)
			Expect(err).To(HaveOccurred())
			Expect(controller.instances).To(HaveKey(distGroup.Name))

			controller.NFQLB.(*mockNFQLB).deleteInstanceErr = nil
			_, err = controller.cleanupDistributionGroup(ctx, distGroup.Name)

			Expect(err).ToNot(HaveOccurred())
			Expect(controller.instances).ToNot(HaveKey(distGroup.Name))
			Expect(mockNft.removedDGs).To(HaveLen(2), "removal is idempotent, so the retry repeats it")
		})

		It("removes the DG counter and its range on cleanup", func() {
			Expect(controller.reconcileNFQLBInstance(ctx, distGroup)).To(Succeed())

			_, err := controller.cleanupDistributionGroup(ctx, distGroup.Name)
			Expect(err).ToNot(HaveOccurred())

			Expect(mockNft.removedDGs).To(Equal([]nftablesmanager.DGRange{wantRange}))
			Expect(controller.dgRanges).ToNot(HaveKey(distGroup.Name))
		})
	})
})

// TestPacketByteReaderConcurrentWithReconcile pins the data-race fix: the scrape path reads the
// DG<->fwmark-range mapping through the PacketByteReader adapter (which snapshots c.dgRanges under
// c.mu) while the reconcile path concurrently writes and deletes entries in c.dgRanges under the
// same lock. Without the lock a concurrent map read and write crashes the process. Run with -race
// to detect a regression.
//
// The writers use the real ensureDGCounters, and the readers check that every counter they get
// belongs to a range that was really written (the mock reports the range base as the count).
func TestPacketByteReaderConcurrentWithReconcile(t *testing.T) {
	c := &Controller{
		MetricsEnabled: true,
		nftManager:     newMockNftablesManager(),
		dgRanges:       map[string]nftablesmanager.DGRange{},
	}

	reader := c.PacketByteReader()
	if reader == nil {
		t.Fatal("PacketByteReader returned nil; the mock manager must satisfy the parameterized read")
	}

	const (
		writers         = 4
		readers         = 4
		opsPerGoroutine = 500
	)

	var wg sync.WaitGroup

	// Writers mimic reconcileNFQLBInstance / cleanupDistributionGroup: write and delete c.dgRanges
	// under c.mu.
	for w := range writers {
		wg.Go(func() {
			name := "dg-" + strconv.Itoa(w)
			inst := &mockNFQLBInstance{fwmarkBase: nfqlb.DefaultFwmarkBase + 2 + w*32, fwmarkCount: 32}
			for range opsPerGoroutine {
				c.mu.Lock()
				c.ensureDGCounters(context.Background(), name, inst)
				c.mu.Unlock()

				c.mu.Lock()
				delete(c.dgRanges, name) // churn the same key the readers are snapshotting
				c.mu.Unlock()
			}
		})
	}

	// Readers mimic the metrics scrape: read through the adapter, which snapshots c.dgRanges
	// under c.mu before calling the (mock) manager read.
	for range readers {
		wg.Go(func() {
			for range opsPerGoroutine {
				perDG, _, err := reader.PacketByteCounts()
				if err != nil {
					t.Errorf("unexpected read error: %v", err)
					return
				}
				for name, counts := range perDG {
					w, convErr := strconv.Atoi(strings.TrimPrefix(name, "dg-"))
					want := uint64(nfqlb.DefaultFwmarkBase + 2 + w*32)
					if convErr != nil || counts.Packets != want {
						t.Errorf("snapshot for %s has range base %d, want %d", name, counts.Packets, want)
						return
					}
				}
			}
		})
	}

	wg.Wait()
}
