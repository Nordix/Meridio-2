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
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	meridio2v1alpha1 "github.com/nordix/meridio-2/api/v1alpha1"
	"github.com/nordix/meridio-2/internal/common/readiness"
	lbmetrics "github.com/nordix/meridio-2/internal/metrics/loadbalancer"
	"github.com/nordix/meridio-2/internal/nfqlb"
)

func TestLoadBalancerController(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "LoadBalancer Controller Suite")
}

// newFakeClient creates a fake client with the field indexer for LoadBalancerEndpointSlice
// registered. All tests that call reconcileTargets need this.
func newFakeClient(scheme *runtime.Scheme, objects ...client.Object) client.Client {
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objects...).
		WithIndex(&meridio2v1alpha1.LoadBalancerEndpointSlice{}, "spec.distributionGroupName", func(obj client.Object) []string {
			return []string{obj.(*meridio2v1alpha1.LoadBalancerEndpointSlice).Spec.DistributionGroupName}
		}).
		WithIndex(&meridio2v1alpha1.LoadBalancerEndpointSlice{}, "spec.gatewayRef.name", func(obj client.Object) []string {
			return []string{obj.(*meridio2v1alpha1.LoadBalancerEndpointSlice).Spec.GatewayRef.Name}
		}).
		Build()
}

// newTestLBEPS creates a LoadBalancerEndpointSlice with sensible defaults for testing.
// Defaults: namespace "default", gatewayRef pointing to "test-gateway"/"default",
// ownerRef to the given DG, and distributionGroupName matching the DG.
// Functional options override specific fields to isolate what each test checks.
func newTestLBEPS(dg *meridio2v1alpha1.DistributionGroup, endpoints []meridio2v1alpha1.LoadBalancerEndpoint, opts ...func(*meridio2v1alpha1.LoadBalancerEndpointSlice)) *meridio2v1alpha1.LoadBalancerEndpointSlice {
	lbeps := &meridio2v1alpha1.LoadBalancerEndpointSlice{
		Name:      "test-eps",
		Namespace: "default",
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "meridio-2.nordix.org/v1alpha1",
			Kind:       "DistributionGroup",
			Name:       dg.Name,
			UID:        dg.UID,
			Controller: new(true),
		}},
		Spec: meridio2v1alpha1.LoadBalancerEndpointSliceSpec{
			DistributionGroupName: dg.Name,
			GatewayRef: meridio2v1alpha1.SliceGatewayRef{
				Name:      "test-gateway",
				Namespace: "default",
			},
			Endpoints: endpoints,
		},
	}
	for _, opt := range opts {
		opt(lbeps)
	}
	return lbeps
}

// mockNFQLB mocks the NFQueueLoadBalancer for testing.
type mockNFQLB struct {
	instances  map[string]*mockNFQLBInstance
	fwmarkBase int
	nextOffset int // fwmark base handed to the next instance (first one: fwmarkBase+2)
	// deleteInstanceErr, when set, is returned by DeleteInstance instead of
	// succeeding, without removing the instance from m.instances — mirroring
	// the real NFQueueLoadBalancer, which keeps a failed deletion's instance
	// (and its fwmark offset) reserved so the next reconcile retries it.
	deleteInstanceErr error
}

// mockFwmarkCount is the size of the fwmark range the mock gives each instance.
const mockFwmarkCount = 32

func newMockNFQLB() *mockNFQLB {
	return &mockNFQLB{
		instances:  make(map[string]*mockNFQLBInstance),
		fwmarkBase: nfqlb.DefaultFwmarkBase,
		nextOffset: nfqlb.DefaultFwmarkBase + 2,
	}
}

func (m *mockNFQLB) AddInstance(_ context.Context, name string, _ ...nfqlb.InstanceOption) (nfqlbInstance, error) {
	inst := &mockNFQLBInstance{
		name:        name,
		flows:       make(map[string]nfqlb.Flow),
		targets:     make(map[int][]string),
		fwmarkBase:  m.nextOffset,
		fwmarkCount: mockFwmarkCount,
	}
	m.nextOffset += mockFwmarkCount
	m.instances[name] = inst
	return inst, nil
}

func (m *mockNFQLB) DeleteInstance(_ context.Context, name string) error {
	if m.deleteInstanceErr != nil {
		return m.deleteInstanceErr
	}
	delete(m.instances, name)
	return nil
}

func (m *mockNFQLB) DropFwmarks() (nolb, notargets int) {
	return m.fwmarkBase, m.fwmarkBase + 1
}

// mockNFQLBInstance mocks a single NFQLB instance (per DistributionGroup).
type mockNFQLBInstance struct {
	name         string
	flows        map[string]nfqlb.Flow
	targets      map[int][]string
	addTargetErr error // when set, AddTarget returns this error
	fwmarkBase   int   // FwmarkRange base (0 unless set)
	fwmarkCount  int   // FwmarkRange count (0 unless set)
}

func (m *mockNFQLBInstance) FwmarkRange() (int, int) { return m.fwmarkBase, m.fwmarkCount }

func (m *mockNFQLBInstance) AddFlow(_ context.Context, flow nfqlb.Flow) error {
	if m.flows == nil {
		m.flows = make(map[string]nfqlb.Flow)
	}
	m.flows[flow.GetName()] = flow
	return nil
}

func (m *mockNFQLBInstance) DeleteFlow(_ context.Context, flow nfqlb.Flow) error {
	delete(m.flows, flow.GetName())
	return nil
}

func (m *mockNFQLBInstance) AddTarget(_ context.Context, ips []string, identifier int) error {
	if m.addTargetErr != nil {
		return m.addTargetErr
	}
	if m.targets == nil {
		m.targets = make(map[int][]string)
	}
	m.targets[identifier] = ips
	return nil
}

// fakeConfigErrors is a configErrorRecorder test double that records Inc calls per reason.
type fakeConfigErrors struct {
	counts map[string]int
}

func newFakeConfigErrors() *fakeConfigErrors {
	return &fakeConfigErrors{counts: make(map[string]int)}
}

func (f *fakeConfigErrors) Inc(reason string) { f.counts[reason]++ }

func (m *mockNFQLBInstance) DeleteTarget(_ context.Context, identifier int) error {
	delete(m.targets, identifier)
	return nil
}

var _ = Describe("LoadBalancer Controller", func() {
	var (
		scheme      *runtime.Scheme
		fakeClient  client.Client
		controller  *Controller
		mockNfqlb   *mockNFQLB
		ctx         context.Context
		gatewayName = "test-gateway"
		namespace   = "default"
	)

	BeforeEach(func() {
		ctx = context.Background()
		scheme = runtime.NewScheme()
		Expect(meridio2v1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(gatewayv1.Install(scheme)).To(Succeed())

		mockNfqlb = newMockNFQLB()

		controller = &Controller{
			Scheme:           scheme,
			GatewayName:      gatewayName,
			GatewayNamespace: namespace,
			NFQLB:            mockNfqlb,
			Readiness:        readiness.NewManager(""),
			NftManagerFactory: func(queueNum, queueTotal uint16, nolbFwmark, notargetsFwmark, primaryIfindex uint32, metricsEnabled bool) (nftablesManager, error) {
				return newMockNftablesManager(), nil
			},
		}

		// Initialize shared nftManager
		var err error
		controller.nftManager, err = controller.NftManagerFactory(0, 4, uint32(nfqlb.DefaultFwmarkBase), uint32(nfqlb.DefaultFwmarkBase+1), 0, true)
		Expect(err).ToNot(HaveOccurred())
	})

	Describe("belongsToGateway", func() {
		It("should return true when L34Route references both Gateway and DistributionGroup", func() {
			distGroup := &meridio2v1alpha1.DistributionGroup{
				Name:      "test-distgroup",
				Namespace: namespace,
			}

			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup
			l34route := &meridio2v1alpha1.L34Route{
				Name:      "test-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{
							Name: gatewayv1.ObjectName(gatewayName),
						},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  gatewayv1.ObjectName(distGroup.Name),
						},
					},
				},
			}

			fakeClient = newFakeClient(scheme, l34route)
			controller.Client = fakeClient

			result, err := controller.belongsToGateway(ctx, distGroup)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeTrue())
		})

		It("should return false when no L34Route references the DistributionGroup", func() {
			distGroup := &meridio2v1alpha1.DistributionGroup{
				Name:      "test-distgroup",
				Namespace: namespace,
			}

			fakeClient = newFakeClient(scheme)
			controller.Client = fakeClient

			result, err := controller.belongsToGateway(ctx, distGroup)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse())
		})

		It("should return false when L34Route references different Gateway", func() {
			distGroup := &meridio2v1alpha1.DistributionGroup{
				Name:      "test-distgroup",
				Namespace: namespace,
			}

			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup
			l34route := &meridio2v1alpha1.L34Route{
				Name:      "test-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{
							Name: gatewayv1.ObjectName("other-gateway"),
						},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  gatewayv1.ObjectName(distGroup.Name),
						},
					},
				},
			}

			fakeClient = newFakeClient(scheme, l34route)
			controller.Client = fakeClient

			result, err := controller.belongsToGateway(ctx, distGroup)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse())
		})

		It("should return true when DistributionGroup has direct parentRef to this Gateway", func() {
			distGroup := &meridio2v1alpha1.DistributionGroup{
				Name:      "test-distgroup",
				Namespace: namespace,
				Spec: meridio2v1alpha1.DistributionGroupSpec{
					ParentRefs: []meridio2v1alpha1.ParentReference{
						{Name: gatewayName},
					},
				},
			}

			fakeClient = newFakeClient(scheme)
			controller.Client = fakeClient

			result, err := controller.belongsToGateway(ctx, distGroup)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeTrue())
		})

		It("should return false when DistributionGroup has parentRef to different Gateway", func() {
			distGroup := &meridio2v1alpha1.DistributionGroup{
				Name:      "test-distgroup",
				Namespace: namespace,
				Spec: meridio2v1alpha1.DistributionGroupSpec{
					ParentRefs: []meridio2v1alpha1.ParentReference{
						{Name: "other-gateway"},
					},
				},
			}

			fakeClient = newFakeClient(scheme)
			controller.Client = fakeClient

			result, err := controller.belongsToGateway(ctx, distGroup)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeFalse())
		})

		It("should return true via direct parentRef even without L34Routes", func() {
			distGroup := &meridio2v1alpha1.DistributionGroup{
				Name:      "test-distgroup",
				Namespace: namespace,
				Spec: meridio2v1alpha1.DistributionGroupSpec{
					ParentRefs: []meridio2v1alpha1.ParentReference{
						{Name: gatewayName},
					},
				},
			}

			// No L34Routes exist — direct parentRef should still match
			fakeClient = newFakeClient(scheme)
			controller.Client = fakeClient

			result, err := controller.belongsToGateway(ctx, distGroup)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeTrue())
		})
	})

	Describe("reconcileNFQLBInstance", func() {
		BeforeEach(func() {
			fakeClient = newFakeClient(scheme)
			controller.Client = fakeClient
		})

		It("should create NFQLB instance with M=N×100", func() {
			maxEndpoints := int32(32)
			distGroup := &meridio2v1alpha1.DistributionGroup{
				Name:      "test-distgroup",
				Namespace: namespace,
				Spec: meridio2v1alpha1.DistributionGroupSpec{
					Maglev: &meridio2v1alpha1.MaglevConfig{
						MaxEndpoints: maxEndpoints,
					},
				},
			}

			err := controller.reconcileNFQLBInstance(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// Verify instance was created
			Expect(controller.instances).To(HaveKey(distGroup.Name))
			Expect(mockNfqlb.instances).To(HaveKey(distGroup.Name))
		})

		It("should use default N=32 when Maglev config is nil", func() {
			distGroup := &meridio2v1alpha1.DistributionGroup{
				Name:      "test-distgroup",
				Namespace: namespace,
				Spec: meridio2v1alpha1.DistributionGroupSpec{
					Maglev: nil,
				},
			}

			err := controller.reconcileNFQLBInstance(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			Expect(controller.instances).To(HaveKey(distGroup.Name))
		})

		It("should not recreate existing instance", func() {
			distGroup := &meridio2v1alpha1.DistributionGroup{
				Name:      "test-distgroup",
				Namespace: namespace,
			}

			// Create instance first time
			err := controller.reconcileNFQLBInstance(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())
			firstInstance := controller.instances[distGroup.Name]

			// Reconcile again
			err = controller.reconcileNFQLBInstance(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())
			secondInstance := controller.instances[distGroup.Name]

			// Should be same instance
			Expect(firstInstance).To(BeIdenticalTo(secondInstance))
		})

		It("should assign sequential IDs without collisions", func() {
			dg1 := &meridio2v1alpha1.DistributionGroup{
				Name: "dg-1", Namespace: namespace,
			}
			dg2 := &meridio2v1alpha1.DistributionGroup{
				Name: "dg-2", Namespace: namespace,
			}
			dg3 := &meridio2v1alpha1.DistributionGroup{
				Name: "dg-3", Namespace: namespace,
			}

			// Create instances
			Expect(controller.reconcileNFQLBInstance(ctx, dg1)).To(Succeed())
			Expect(controller.reconcileNFQLBInstance(ctx, dg2)).To(Succeed())
			Expect(controller.reconcileNFQLBInstance(ctx, dg3)).To(Succeed())

			// Verify sequential instance creation
			Expect(controller.instances).To(HaveKey("dg-1"))
			Expect(controller.instances).To(HaveKey("dg-2"))
			Expect(controller.instances).To(HaveKey("dg-3"))
		})

		It("should reuse freed IDs", func() {
			dg1 := &meridio2v1alpha1.DistributionGroup{
				Name: "dg-1", Namespace: namespace,
			}
			dg2 := &meridio2v1alpha1.DistributionGroup{
				Name: "dg-2", Namespace: namespace,
			}
			dg3 := &meridio2v1alpha1.DistributionGroup{
				Name: "dg-3", Namespace: namespace,
			}

			// Create three instances
			Expect(controller.reconcileNFQLBInstance(ctx, dg1)).To(Succeed())
			Expect(controller.reconcileNFQLBInstance(ctx, dg2)).To(Succeed())
			Expect(controller.reconcileNFQLBInstance(ctx, dg3)).To(Succeed())

			// Delete dg-2
			_, err := controller.cleanupDistributionGroup(ctx, "dg-2")
			Expect(err).ToNot(HaveOccurred())
			Expect(controller.instances).ToNot(HaveKey("dg-2"))

			// Create new DG - should succeed (offset reuse is internal to nfqlb)
			dg4 := &meridio2v1alpha1.DistributionGroup{
				Name: "dg-4", Namespace: namespace,
			}
			Expect(controller.reconcileNFQLBInstance(ctx, dg4)).To(Succeed())
			Expect(controller.instances).To(HaveKey("dg-4"))
		})

		It("keeps the instance tracked for retry when DeleteInstance fails, "+
			"but still removes the readiness file independently", func() {
			controller.Readiness = readiness.NewManager(GinkgoT().TempDir())

			dg := &meridio2v1alpha1.DistributionGroup{
				Name: "dg-1", Namespace: namespace,
			}
			Expect(controller.reconcileNFQLBInstance(ctx, dg)).To(Succeed())
			Expect(controller.Readiness.Set("dg-1")).To(Succeed())
			Expect(controller.Readiness.IsReady()).To(BeTrue())

			mockNfqlb.deleteInstanceErr = errors.New("shm busy")

			_, err := controller.cleanupDistributionGroup(ctx, "dg-1")
			Expect(err).To(HaveOccurred(),
				"a failed NFQLB cleanup must be returned so the reconcile is requeued, "+
					"not logged and dropped")

			Expect(controller.instances).To(HaveKey("dg-1"),
				"a failed DeleteInstance must keep the DG tracked so the next "+
					"reconcile retries cleanup instead of forgetting it — nothing else "+
					"would ever call DeleteInstance for a DG that is already deleted")

			Expect(controller.Readiness.IsReady()).To(BeFalse(),
				"the readiness file must be removed even though NFQLB cleanup is "+
					"still stuck retrying — otherwise this DG's VIP keeps being "+
					"advertised via BGP for a DG that no longer exists")

			// Once the underlying delete succeeds, retrying cleanup must finish
			// the job and drop tracking.
			mockNfqlb.deleteInstanceErr = nil
			_, err = controller.cleanupDistributionGroup(ctx, "dg-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(controller.instances).ToNot(HaveKey("dg-1"))
		})
	})

	Describe("reconcileTargets", func() {
		var distGroup *meridio2v1alpha1.DistributionGroup

		BeforeEach(func() {
			distGroup = &meridio2v1alpha1.DistributionGroup{
				Name:      "test-distgroup",
				Namespace: namespace,
			}

			// Create NFQLB instance first
			err := controller.reconcileNFQLBInstance(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())
		})

		It("should activate new targets with correct index and fwmark", func() {
			lbeps := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{
				{
					Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-1", UID: "uid-1"},
					Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.1", Family: meridio2v1alpha1.IPv4}},
					Identifier: new(int32(0)),
					Conditions: meridio2v1alpha1.EndpointConditions{Serving: true, Terminating: false},
				},
				{
					Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-2", UID: "uid-2"},
					Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.2", Family: meridio2v1alpha1.IPv4}},
					Identifier: new(int32(1)),
					Conditions: meridio2v1alpha1.EndpointConditions{Serving: true, Terminating: false},
				},
			})

			fakeClient = newFakeClient(scheme, lbeps)
			controller.Client = fakeClient

			err := controller.reconcileTargets(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// Calculate expected fwmark offset for this DistributionGroup
			// Targets are now tracked by identifier (offset is internal to nfqlb)

			// Verify targets were activated with correct fwmark
			// identifier=0 -> fwmark=offset+0
			// identifier=1 -> fwmark=offset+1
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.targets).To(HaveKey(0)) // fwmark = 0 + offset (internal to nfqlb)
			Expect(mockInstance.targets[0]).To(Equal([]string{"10.0.0.1"}))
			Expect(mockInstance.targets).To(HaveKey(1)) // fwmark = 1 + offset (internal to nfqlb)
			Expect(mockInstance.targets[1]).To(Equal([]string{"10.0.0.2"}))
		})

		It("should increment route_config on AddTarget failure", func() {
			ce := newFakeConfigErrors()
			controller.ConfigErrors = ce

			// Force the (mock) nfqlb AddTarget to fail for this DG's instance.
			mockInstance := mockNfqlb.instances[distGroup.Name]
			mockInstance.addTargetErr = errors.New("activate failed")

			lbeps := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{
				{
					Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-1", UID: "uid-1"},
					Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.1", Family: meridio2v1alpha1.IPv4}},
					Identifier: new(int32(0)),
					Conditions: meridio2v1alpha1.EndpointConditions{Serving: true, Terminating: false},
				},
			})
			fakeClient = newFakeClient(scheme, lbeps)
			controller.Client = fakeClient

			err := controller.reconcileTargets(ctx, distGroup)
			Expect(err).To(HaveOccurred())

			// route_config counted (and not vip_config).
			Expect(ce.counts[lbmetrics.ReasonRouteConfig]).To(Equal(1))
			Expect(ce.counts[lbmetrics.ReasonVIPConfig]).To(Equal(0))
		})

		It("does not panic when ConfigErrors is a typed-nil (metrics disabled)", func() {
			// Mirror production's metrics-disabled wiring: a typed-nil *lbmetrics.ConfigErrors in
			// the interface field. Inc must no-op (not panic) on the nil receiver.
			controller.ConfigErrors = (*lbmetrics.ConfigErrors)(nil)

			mockInstance := mockNfqlb.instances[distGroup.Name]
			mockInstance.addTargetErr = errors.New("activate failed")

			lbeps := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{
				{
					Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-1", UID: "uid-1"},
					Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.1", Family: meridio2v1alpha1.IPv4}},
					Identifier: new(int32(0)),
					Conditions: meridio2v1alpha1.EndpointConditions{Serving: true, Terminating: false},
				},
			})
			fakeClient = newFakeClient(scheme, lbeps)
			controller.Client = fakeClient

			Expect(func() { _ = controller.reconcileTargets(ctx, distGroup) }).NotTo(Panic())
		})

		It("should skip endpoints without Identifier field", func() {
			lbeps := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{
				{
					Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-1", UID: "uid-1"},
					Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.1", Family: meridio2v1alpha1.IPv4}},
					Identifier: nil, // no identifier
					Conditions: meridio2v1alpha1.EndpointConditions{Serving: true, Terminating: false},
				},
			})

			fakeClient = newFakeClient(scheme, lbeps)
			controller.Client = fakeClient

			err := controller.reconcileTargets(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// No targets should be activated
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.targets).To(BeEmpty())
		})

		It("should skip non-ready endpoints", func() {
			lbeps := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{
				{
					Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-1", UID: "uid-1"},
					Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.1", Family: meridio2v1alpha1.IPv4}},
					Identifier: new(int32(0)),
					Conditions: meridio2v1alpha1.EndpointConditions{Serving: false, Terminating: false},
				},
			})

			fakeClient = newFakeClient(scheme, lbeps)
			controller.Client = fakeClient

			err := controller.reconcileTargets(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// No targets should be activated
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.targets).To(BeEmpty())
		})

		It("should skip terminating endpoints even when still serving", func() {
			// The discriminating case the conditions split exists to express:
			// Serving=true with Terminating=true must NOT activate a target under
			// the default rule (serving && !terminating). trafficEligibility can
			// opt into keeping such endpoints (see the trafficEligibility specs),
			// so this pins the second clause of the default rule.
			lbeps := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{
				{
					Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-1", UID: "uid-1"},
					Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.1", Family: meridio2v1alpha1.IPv4}},
					Identifier: new(int32(0)),
					Conditions: meridio2v1alpha1.EndpointConditions{Serving: true, Terminating: true},
				},
			})

			fakeClient = newFakeClient(scheme, lbeps)
			controller.Client = fakeClient

			err := controller.reconcileTargets(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// No target should be activated for a terminating endpoint.
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.targets).To(BeEmpty())
		})

		It("should activate a terminating but serving endpoint when trafficEligibility keeps it", func() {
			distGroup.Spec.TrafficEligibility = &meridio2v1alpha1.TrafficEligibility{
				Matches: []meridio2v1alpha1.EndpointMatch{
					{Conditions: &meridio2v1alpha1.EndpointConditionMatch{Serving: new(true)}},
				},
			}
			lbeps := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{
				{
					Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-1", UID: "uid-1"},
					Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.1", Family: meridio2v1alpha1.IPv4}},
					Identifier: new(int32(0)),
					Conditions: meridio2v1alpha1.EndpointConditions{Serving: true, Terminating: true},
				},
			})

			fakeClient = newFakeClient(scheme, lbeps)
			controller.Client = fakeClient

			err := controller.reconcileTargets(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.targets).To(HaveKeyWithValue(0, []string{"10.0.0.1"}))
		})

		It("should deactivate a target and clear readiness when trafficEligibility no longer admits it", func() {
			controller.Readiness = readiness.NewManager(GinkgoT().TempDir())
			distGroup.Spec.TrafficEligibility = &meridio2v1alpha1.TrafficEligibility{
				Matches: []meridio2v1alpha1.EndpointMatch{
					{Conditions: &meridio2v1alpha1.EndpointConditionMatch{Serving: new(true)}},
				},
			}
			lbeps := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{
				{
					Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-1", UID: "uid-1"},
					Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.1", Family: meridio2v1alpha1.IPv4}},
					Identifier: new(int32(0)),
					Conditions: meridio2v1alpha1.EndpointConditions{Serving: true, Terminating: true},
				},
			})
			fakeClient = newFakeClient(scheme, lbeps)
			controller.Client = fakeClient

			Expect(controller.reconcileTargets(ctx, distGroup)).To(Succeed())
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.targets).To(HaveKey(0))
			Expect(controller.Readiness.IsReady()).To(BeTrue())

			// Removing trafficEligibility falls back to the default rule, which
			// excludes the terminating endpoint, so its target is deactivated
			// and the readiness file is removed.
			distGroup.Spec.TrafficEligibility = nil
			Expect(controller.reconcileTargets(ctx, distGroup)).To(Succeed())
			Expect(mockInstance.targets).To(BeEmpty())
			Expect(controller.Readiness.IsReady()).To(BeFalse())
		})

		It("should activate a non-serving endpoint and create the readiness file when trafficEligibility admits every endpoint", func() {
			// Pins the documented VIP effect: criteria that ignore serving keep
			// the readiness file (and so the VIP advertisement) even when no Pod
			// passes its readiness probe.
			controller.Readiness = readiness.NewManager(GinkgoT().TempDir())
			distGroup.Spec.TrafficEligibility = &meridio2v1alpha1.TrafficEligibility{
				Matches: []meridio2v1alpha1.EndpointMatch{{}},
			}
			lbeps := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{
				{
					Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-1", UID: "uid-1"},
					Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.1", Family: meridio2v1alpha1.IPv4}},
					Identifier: new(int32(0)),
					Conditions: meridio2v1alpha1.EndpointConditions{Serving: false, Terminating: false},
				},
			})
			fakeClient = newFakeClient(scheme, lbeps)
			controller.Client = fakeClient

			Expect(controller.reconcileTargets(ctx, distGroup)).To(Succeed())
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.targets).To(HaveKey(0))
			Expect(controller.Readiness.IsReady()).To(BeTrue())
		})

		It("should deactivate removed targets with correct index", func() {
			// Setup: activate a target first (identifier=0)
			controller.targets = map[string]map[int]struct{}{
				distGroup.Name: {
					0: {},
				},
			}

			// No LoadBalancerEndpointSlices (target removed)
			fakeClient = newFakeClient(scheme)
			controller.Client = fakeClient

			err := controller.reconcileTargets(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// Verify target was deactivated with index=1 (identifier 0 + 1)
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.targets).ToNot(HaveKey(0))
		})

		It("should activate dual-stack endpoint with both IPs", func() {
			lbeps := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{
				{
					Target: meridio2v1alpha1.EndpointTarget{Name: "pod-1", UID: "uid-1"},
					Addresses: []meridio2v1alpha1.EndpointAddress{
						{IP: "192.168.100.10", Family: meridio2v1alpha1.IPv4},
						{IP: "2001:db8:100::10", Family: meridio2v1alpha1.IPv6},
					},
					Identifier: new(int32(0)),
					Conditions: meridio2v1alpha1.EndpointConditions{Serving: true, Terminating: false},
				},
			})

			fakeClient = newFakeClient(scheme, lbeps)
			controller.Client = fakeClient

			err := controller.reconcileTargets(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// Both IPv4 and IPv6 addresses activated under the same identifier
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.targets).To(HaveKey(0))
			Expect(mockInstance.targets[0]).To(ConsistOf("192.168.100.10", "2001:db8:100::10"))
		})

		It("should ignore slices scoped to a different Gateway", func() {
			// Slice for this Gateway — should be processed
			lbepsOurs := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{
				{
					Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-1", UID: "uid-1"},
					Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.1", Family: meridio2v1alpha1.IPv4}},
					Identifier: new(int32(0)),
					Conditions: meridio2v1alpha1.EndpointConditions{Serving: true, Terminating: false},
				},
			})

			// Slice for a different Gateway — should be excluded by field index
			lbepsOther := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{
				{
					Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-2", UID: "uid-2"},
					Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.2", Family: meridio2v1alpha1.IPv4}},
					Identifier: new(int32(1)),
					Conditions: meridio2v1alpha1.EndpointConditions{Serving: true, Terminating: false},
				},
			}, func(s *meridio2v1alpha1.LoadBalancerEndpointSlice) {
				s.Name = "other-gw-eps"
				s.Spec.GatewayRef.Name = "other-gateway"
			})

			fakeClient = newFakeClient(scheme, lbepsOurs, lbepsOther)
			controller.Client = fakeClient

			err := controller.reconcileTargets(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// Only the slice for our Gateway should produce a target
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.targets).To(HaveKey(0))
			Expect(mockInstance.targets[0]).To(Equal([]string{"10.0.0.1"}))
			Expect(mockInstance.targets).ToNot(HaveKey(1), "slice for other Gateway should be excluded")
		})

		It("should use first-occurrence-wins for duplicate identifiers across slices", func() {
			// Two slices with the same identifier=0 but different IPs.
			// Sorted by name: "slice-a" < "slice-b", so slice-a's endpoint wins.
			sliceA := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{
				{
					Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-1", UID: "uid-1"},
					Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.1", Family: meridio2v1alpha1.IPv4}},
					Identifier: new(int32(0)),
					Conditions: meridio2v1alpha1.EndpointConditions{Serving: true, Terminating: false},
				},
			}, func(s *meridio2v1alpha1.LoadBalancerEndpointSlice) {
				s.Name = "slice-a"
			})

			sliceB := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{
				{
					Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-2", UID: "uid-2"},
					Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.99", Family: meridio2v1alpha1.IPv4}},
					Identifier: new(int32(0)),
					Conditions: meridio2v1alpha1.EndpointConditions{Serving: true, Terminating: false},
				},
			}, func(s *meridio2v1alpha1.LoadBalancerEndpointSlice) {
				s.Name = "slice-b"
			})

			fakeClient = newFakeClient(scheme, sliceA, sliceB)
			controller.Client = fakeClient

			err := controller.reconcileTargets(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// First occurrence (slice-a, sorted by name) wins
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.targets).To(HaveKey(0))
			Expect(mockInstance.targets[0]).To(Equal([]string{"10.0.0.1"}),
				"first-occurrence-wins: slice-a should take priority over slice-b for identifier=0")
		})
	})

	Describe("endpointEligible", func() {
		endpoint := func(serving, terminating bool) meridio2v1alpha1.LoadBalancerEndpoint {
			return meridio2v1alpha1.LoadBalancerEndpoint{
				Conditions: meridio2v1alpha1.EndpointConditions{Serving: serving, Terminating: terminating},
			}
		}
		conditions := func(serving, terminating *bool) meridio2v1alpha1.EndpointMatch {
			return meridio2v1alpha1.EndpointMatch{
				Conditions: &meridio2v1alpha1.EndpointConditionMatch{Serving: serving, Terminating: terminating},
			}
		}
		matches := func(entries ...meridio2v1alpha1.EndpointMatch) *meridio2v1alpha1.TrafficEligibility {
			return &meridio2v1alpha1.TrafficEligibility{Matches: entries}
		}

		DescribeTable("evaluates the endpoint against the eligibility criteria",
			func(ep meridio2v1alpha1.LoadBalancerEndpoint, eligibility *meridio2v1alpha1.TrafficEligibility, want bool) {
				Expect(endpointEligible(ep, eligibility)).To(Equal(want))
			},
			// Omitted trafficEligibility: the default rule, serving && !terminating.
			Entry("default: serving, not terminating", endpoint(true, false), nil, true),
			Entry("default: not serving", endpoint(false, false), nil, false),
			Entry("default: serving and terminating", endpoint(true, true), nil, false),

			// No criteria: every endpoint is eligible.
			Entry("absent matches imposes no constraint", endpoint(false, true), &meridio2v1alpha1.TrafficEligibility{}, true),
			Entry("entry with no criteria", endpoint(false, true), matches(meridio2v1alpha1.EndpointMatch{}), true),
			Entry("entry with empty conditions", endpoint(false, true), matches(conditions(nil, nil)), true),

			// A set condition must equal the endpoint's condition; unset is not considered.
			Entry("serving=true keeps a terminating endpoint", endpoint(true, true), matches(conditions(new(true), nil)), true),
			Entry("serving=true rejects a non-serving endpoint", endpoint(false, false), matches(conditions(new(true), nil)), false),
			Entry("serving=false matches a non-serving endpoint", endpoint(false, false), matches(conditions(new(false), nil)), true),
			Entry("terminating=false rejects a terminating endpoint", endpoint(true, true), matches(conditions(nil, new(false))), false),

			// AND within an entry.
			Entry("AND: both conditions met", endpoint(true, false), matches(conditions(new(true), new(false))), true),
			Entry("AND: one condition not met", endpoint(true, true), matches(conditions(new(true), new(false))), false),

			// OR across entries.
			Entry("OR: second entry matches", endpoint(false, true),
				matches(conditions(new(true), nil), conditions(nil, new(true))), true),
			Entry("OR: no entry matches", endpoint(false, false),
				matches(conditions(new(true), nil), conditions(nil, new(true))), false),
		)
	})

	Describe("reconcileFlows", func() {
		var distGroup *meridio2v1alpha1.DistributionGroup

		BeforeEach(func() {
			distGroup = &meridio2v1alpha1.DistributionGroup{
				Name:      "test-distgroup",
				Namespace: namespace,
			}

			// Create NFQLB instance first
			err := controller.reconcileNFQLBInstance(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())
		})

		It("should configure flow from L34Route", func() {
			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup

			// Create LoadBalancerEndpointSlice with ready endpoints
			lbeps := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{{
				Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-1", UID: "uid-1"},
				Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.1", Family: meridio2v1alpha1.IPv4}},
				Identifier: new(int32(0)),
				Conditions: meridio2v1alpha1.EndpointConditions{Serving: true, Terminating: false},
			}})

			l34route := &meridio2v1alpha1.L34Route{
				Name:      "test-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{
							Name: gatewayv1.ObjectName(gatewayName),
						},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  gatewayv1.ObjectName(distGroup.Name),
						},
					},
					DestinationCIDRs: []string{"20.0.0.1/32"},
					Protocols:        []meridio2v1alpha1.TransportProtocol{meridio2v1alpha1.TCP},
					DestinationPorts: []string{"80"},
					Priority:         100,
				},
			}

			// Create Gateway with VIPs in status
			ipAddrType := gatewayv1.IPAddressType
			gateway := &gatewayv1.Gateway{
				Name:      gatewayName,
				Namespace: namespace,
				Status: gatewayv1.GatewayStatus{
					Addresses: []gatewayv1.GatewayStatusAddress{
						{Type: &ipAddrType, Value: "20.0.0.1"},
					},
				},
			}

			fakeClient = newFakeClient(scheme, distGroup, lbeps, l34route, gateway)
			controller.Client = fakeClient

			err := controller.reconcileFlows(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// Verify flow was configured
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.flows).To(HaveLen(1))

			// Check flow details
			var flow nfqlb.Flow
			for _, f := range mockInstance.flows {
				flow = f
				break
			}
			Expect(flow).ToNot(BeNil())
			Expect(flow.GetName()).To(Equal("test-route"))
			Expect(flow.GetPriority()).To(Equal(int32(100)))
			Expect(flow.GetProtocols()).To(ConsistOf("TCP"))
			Expect(flow.GetDestinationCIDRs()).To(ConsistOf("20.0.0.1/32"))
			Expect(flow.GetDestinationPortRanges()).To(ConsistOf("80"))
		})

		It("should handle multiple L34Routes for same DistributionGroup", func() {
			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup

			// Create LoadBalancerEndpointSlice with ready endpoints
			lbeps := newTestLBEPS(distGroup, []meridio2v1alpha1.LoadBalancerEndpoint{{
				Target:     meridio2v1alpha1.EndpointTarget{Name: "pod-1", UID: "uid-1"},
				Addresses:  []meridio2v1alpha1.EndpointAddress{{IP: "10.0.0.1", Family: meridio2v1alpha1.IPv4}},
				Identifier: new(int32(0)),
				Conditions: meridio2v1alpha1.EndpointConditions{Serving: true, Terminating: false},
			}})

			l34route1 := &meridio2v1alpha1.L34Route{
				Name:      "route-1",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: gatewayv1.ObjectName(gatewayName)},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  gatewayv1.ObjectName(distGroup.Name),
						},
					},
					DestinationCIDRs: []string{"20.0.0.1/32"},
					Protocols:        []meridio2v1alpha1.TransportProtocol{meridio2v1alpha1.TCP},
					DestinationPorts: []string{"80"},
					Priority:         100,
				},
			}

			l34route2 := &meridio2v1alpha1.L34Route{
				Name:      "route-2",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: gatewayv1.ObjectName(gatewayName)},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  gatewayv1.ObjectName(distGroup.Name),
						},
					},
					DestinationCIDRs: []string{"20.0.0.2/32"},
					Protocols:        []meridio2v1alpha1.TransportProtocol{meridio2v1alpha1.UDP},
					DestinationPorts: []string{"53"},
					Priority:         200,
				},
			}

			// Create Gateway with VIPs in status
			ipAddrType := gatewayv1.IPAddressType
			gateway := &gatewayv1.Gateway{
				Name:      gatewayName,
				Namespace: namespace,
				Status: gatewayv1.GatewayStatus{
					Addresses: []gatewayv1.GatewayStatusAddress{
						{Type: &ipAddrType, Value: "20.0.0.1"},
						{Type: &ipAddrType, Value: "20.0.0.2"},
					},
				},
			}

			fakeClient = newFakeClient(scheme, distGroup, lbeps, l34route1, l34route2, gateway)
			controller.Client = fakeClient

			err := controller.reconcileFlows(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// Verify both flows configured
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.flows).To(HaveLen(2))
			Expect(mockInstance.flows).To(HaveKey("route-1"))
			Expect(mockInstance.flows).To(HaveKey("route-2"))
		})

		It("should skip L34Routes for different Gateway", func() {
			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup

			l34route := &meridio2v1alpha1.L34Route{
				Name:      "other-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: gatewayv1.ObjectName("other-gateway")},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  gatewayv1.ObjectName(distGroup.Name),
						},
					},
					DestinationCIDRs: []string{"20.0.0.1/32"},
					Protocols:        []meridio2v1alpha1.TransportProtocol{meridio2v1alpha1.TCP},
					Priority:         100,
				},
			}

			fakeClient = newFakeClient(scheme, l34route)
			controller.Client = fakeClient

			err := controller.reconcileFlows(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// No flows should be configured
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.flows).To(BeEmpty())
		})

		It("should skip L34Routes for different DistributionGroup", func() {
			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup

			l34route := &meridio2v1alpha1.L34Route{
				Name:      "other-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: gatewayv1.ObjectName(gatewayName)},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  "other-distgroup",
						},
					},
					DestinationCIDRs: []string{"20.0.0.1/32"},
					Protocols:        []meridio2v1alpha1.TransportProtocol{meridio2v1alpha1.TCP},
					Priority:         100,
				},
			}

			fakeClient = newFakeClient(scheme, l34route)
			controller.Client = fakeClient

			err := controller.reconcileFlows(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// No flows should be configured
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.flows).To(BeEmpty())
		})

		It("should preserve flows when DistributionGroup has no ready endpoints", func() {
			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup

			// Setup: configure a flow first
			controller.flows = map[string]map[string]*meridio2v1alpha1.L34Route{
				distGroup.Name: {
					"test-route": &meridio2v1alpha1.L34Route{
						Name: "test-route",
					},
				},
			}

			l34route := &meridio2v1alpha1.L34Route{
				Name:      "test-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: gatewayv1.ObjectName(gatewayName)},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  gatewayv1.ObjectName(distGroup.Name),
						},
					},
					DestinationCIDRs: []string{"20.0.0.1/32"},
					Protocols:        []meridio2v1alpha1.TransportProtocol{meridio2v1alpha1.TCP},
					Priority:         100,
				},
			}

			// No LoadBalancerEndpointSlice (no endpoints) but L34Route and Gateway exist
			ipAddrType := gatewayv1.IPAddressType
			gateway := &gatewayv1.Gateway{
				Name:      gatewayName,
				Namespace: namespace,
				Status: gatewayv1.GatewayStatus{
					Addresses: []gatewayv1.GatewayStatusAddress{
						{Type: &ipAddrType, Value: "20.0.0.1"},
					},
				},
			}

			fakeClient = newFakeClient(scheme, distGroup, l34route, gateway)
			controller.Client = fakeClient

			err := controller.reconcileFlows(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// Flows should be preserved (L34Route still exists)
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.flows).To(HaveKey("test-route"))
		})

		It("should delete flows when L34Route is removed", func() {
			// Setup: configure a flow first
			controller.flows = map[string]map[string]*meridio2v1alpha1.L34Route{
				distGroup.Name: {
					"old-route": &meridio2v1alpha1.L34Route{
						Name: "old-route",
					},
				},
			}

			// No L34Routes in cluster (removed)
			fakeClient = newFakeClient(scheme)
			controller.Client = fakeClient

			err := controller.reconcileFlows(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// Verify flow was deleted
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.flows).ToNot(HaveKey("old-route"))
		})

		It("should keep the shared Gateway VIP set when a DG has no L34Routes", func() {
			// The nftables VIP set is shared across all DGs on this Gateway and
			// tracks Gateway.status.addresses, not any single DG's L34Routes.
			// A DG losing its last L34Route must not flush the shared VIP set,
			// otherwise it black-holes traffic for every other DG on the Gateway.
			mockNft, ok := controller.nftManager.(*mockNftablesManager)
			Expect(ok).To(BeTrue())

			// Pre-populate the shared set as if another (routed) DG had set it.
			controller.currentVIPs = []string{"20.0.0.1/32"}
			mockNft.vips = []string{"20.0.0.1/32"}

			// This DG has no L34Routes, but the Gateway still advertises its VIP.
			ipAddrType := gatewayv1.IPAddressType
			gateway := &gatewayv1.Gateway{
				Name: gatewayName, Namespace: namespace,
				Status: gatewayv1.GatewayStatus{
					Addresses: []gatewayv1.GatewayStatusAddress{
						{Type: &ipAddrType, Value: "20.0.0.1"},
					},
				},
			}
			fakeClient = newFakeClient(scheme, distGroup, gateway)
			controller.Client = fakeClient

			err := controller.reconcileFlows(ctx, distGroup)
			Expect(err).ToNot(HaveOccurred())

			// The shared VIP set must still reflect the Gateway's addresses.
			Expect(mockNft.vips).To(ConsistOf("20.0.0.1/32"))
			Expect(controller.currentVIPs).To(ConsistOf("20.0.0.1/32"))
		})

		It("should return the error but still track successful flows when SetVIPs fails", func() {
			// A VIP-configuration failure must not lose flow tracking: the error is
			// returned (for requeue), but c.flows is still updated with the flows that
			// were successfully programmed into NFQLB. Flow config and VIP config are
			// independent, so a nftables failure should not discard good flow state.
			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup

			l34route := &meridio2v1alpha1.L34Route{
				Name: "test-route", Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{{Name: gatewayv1.ObjectName(gatewayName)}},
					BackendRefs: []gatewayv1.BackendRef{{
						Group: (*gatewayv1.Group)(&group),
						Kind:  (*gatewayv1.Kind)(&kind),
						Name:  gatewayv1.ObjectName(distGroup.Name),
					}},
					DestinationCIDRs: []string{"20.0.0.1/32"},
					Protocols:        []meridio2v1alpha1.TransportProtocol{meridio2v1alpha1.TCP},
					Priority:         100,
				},
			}

			ipAddrType := gatewayv1.IPAddressType
			gateway := &gatewayv1.Gateway{
				Name: gatewayName, Namespace: namespace,
				Status: gatewayv1.GatewayStatus{
					Addresses: []gatewayv1.GatewayStatusAddress{
						{Type: &ipAddrType, Value: "20.0.0.1"},
					},
				},
			}

			// Force the nftables VIP programming to fail.
			mockNft, ok := controller.nftManager.(*mockNftablesManager)
			Expect(ok).To(BeTrue())
			mockNft.setVIPsErr = errors.New("nftables SetVIPs failed")

			ce := newFakeConfigErrors()
			controller.ConfigErrors = ce

			fakeClient = newFakeClient(scheme, distGroup, l34route, gateway)
			controller.Client = fakeClient

			err := controller.reconcileFlows(ctx, distGroup)

			// The SetVIPs failure is surfaced (joined) for requeue.
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("nftables SetVIPs failed"))

			// The vip_config error counter was incremented (and not route_config).
			Expect(ce.counts[lbmetrics.ReasonVIPConfig]).To(Equal(1))
			Expect(ce.counts[lbmetrics.ReasonRouteConfig]).To(Equal(0))

			// Flow tracking is NOT lost: the successfully programmed flow is retained.
			Expect(controller.flows[distGroup.Name]).To(HaveKey("test-route"))
			mockInstance := mockNfqlb.instances[distGroup.Name]
			Expect(mockInstance.flows).To(HaveKey("test-route"))
		})
	})

	Describe("applyGatewayVIPs", func() {
		It("should not error when the Gateway does not exist", func() {
			// A missing Gateway must not push the reconcile into error backoff:
			// the Gateway is watched, and its creation re-enqueues affected DGs.
			// applyGatewayVIPs should skip VIP configuration and return nil.
			mockNft, ok := controller.nftManager.(*mockNftablesManager)
			Expect(ok).To(BeTrue())

			// Fake client with no Gateway object.
			fakeClient = newFakeClient(scheme)
			controller.Client = fakeClient

			err := controller.applyGatewayVIPs(ctx, "test-distgroup")
			Expect(err).ToNot(HaveOccurred())

			// VIP set must be left untouched (no SetVIPs call on not-found).
			Expect(mockNft.setVIPsCalled).To(BeFalse())
		})
	})

	Describe("endpointSliceEnqueue", func() {
		var distGroup *meridio2v1alpha1.DistributionGroup

		BeforeEach(func() {
			distGroup = &meridio2v1alpha1.DistributionGroup{
				Name:      "test-distgroup",
				Namespace: namespace,
			}
		})

		It("should map LoadBalancerEndpointSlice to DistributionGroup", func() {
			lbeps := newTestLBEPS(distGroup, nil)

			requests := controller.endpointSliceEnqueue(ctx, lbeps)
			Expect(requests).To(HaveLen(1))
			Expect(requests[0].Name).To(Equal("test-distgroup"))
			Expect(requests[0].Namespace).To(Equal(namespace))
		})

		It("should return nil when ownerReference is missing", func() {
			lbeps := newTestLBEPS(distGroup, nil, func(s *meridio2v1alpha1.LoadBalancerEndpointSlice) {
				s.OwnerReferences = nil
			})

			requests := controller.endpointSliceEnqueue(ctx, lbeps)
			Expect(requests).To(BeNil())
		})

		It("should filter by namespace", func() {
			lbeps := newTestLBEPS(distGroup, nil, func(s *meridio2v1alpha1.LoadBalancerEndpointSlice) {
				s.Namespace = "other-namespace"
			})

			requests := controller.endpointSliceEnqueue(ctx, lbeps)
			Expect(requests).To(BeNil())
		})

		It("should skip slices scoped to a different Gateway", func() {
			lbeps := newTestLBEPS(distGroup, nil, func(s *meridio2v1alpha1.LoadBalancerEndpointSlice) {
				s.Spec.GatewayRef.Name = "other-gateway"
			})

			requests := controller.endpointSliceEnqueue(ctx, lbeps)
			Expect(requests).To(BeNil())
		})
	})

	Describe("l34RouteEnqueue", func() {
		It("should map L34Route to DistributionGroup", func() {
			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup

			l34route := &meridio2v1alpha1.L34Route{
				Name:      "test-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: gatewayv1.ObjectName(gatewayName)},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  "test-distgroup",
						},
					},
				},
			}

			requests := controller.l34RouteEnqueue(ctx, l34route)
			Expect(requests).To(HaveLen(1))
			Expect(requests[0].Name).To(Equal("test-distgroup"))
			Expect(requests[0].Namespace).To(Equal(namespace))
		})

		It("should return nil when Gateway doesn't match", func() {
			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup

			l34route := &meridio2v1alpha1.L34Route{
				Name:      "test-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: "other-gateway"},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  "test-distgroup",
						},
					},
				},
			}

			requests := controller.l34RouteEnqueue(ctx, l34route)
			Expect(requests).To(BeNil())
		})

		It("should return nil when BackendRef is not DistributionGroup", func() {
			otherKind := gatewayv1.Kind("Service")

			l34route := &meridio2v1alpha1.L34Route{
				Name:      "test-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: gatewayv1.ObjectName(gatewayName)},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Kind: &otherKind,
							Name: "test-service",
						},
					},
				},
			}

			requests := controller.l34RouteEnqueue(ctx, l34route)
			Expect(requests).To(BeEmpty())
		})

		It("should handle multiple BackendRefs", func() {
			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup

			l34route := &meridio2v1alpha1.L34Route{
				Name:      "test-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: gatewayv1.ObjectName(gatewayName)},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  "distgroup-1",
						},
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  "distgroup-2",
						},
					},
				},
			}

			requests := controller.l34RouteEnqueue(ctx, l34route)
			Expect(requests).To(HaveLen(2))
			Expect(requests[0].Name).To(Equal("distgroup-1"))
			Expect(requests[1].Name).To(Equal("distgroup-2"))
		})

		It("should not enqueue a DG backendRef whose explicit namespace differs from GatewayNamespace", func() {
			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup
			otherNs := gatewayv1.Namespace("other-ns")

			l34route := &meridio2v1alpha1.L34Route{
				Name:      "test-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: gatewayv1.ObjectName(gatewayName)},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group:     (*gatewayv1.Group)(&group),
							Kind:      (*gatewayv1.Kind)(&kind),
							Name:      "same-name-dg",
							Namespace: &otherNs,
						},
					},
				},
			}

			requests := controller.l34RouteEnqueue(ctx, l34route)
			Expect(requests).To(BeEmpty())
		})
	})

	Describe("Instance cleanup on deletion", func() {
		It("should call Delete() and cleanup all state when DistributionGroup is deleted", func() {
			distGroup := &meridio2v1alpha1.DistributionGroup{
				Name:      "test-distgroup",
				Namespace: namespace,
			}

			// Create a mock instance
			mockInstance := &mockNFQLBInstance{
				name:  distGroup.Name,
				flows: make(map[string]nfqlb.Flow),
			}

			// Initialize mockFactory instances map
			if mockNfqlb.instances == nil {
				mockNfqlb.instances = make(map[string]*mockNFQLBInstance)
			}
			mockNfqlb.instances[distGroup.Name] = mockInstance

			// Create mock nftables manager
			mockNftMgr := newMockNftablesManager()

			// Initialize controller maps
			if controller.instances == nil {
				controller.instances = make(map[string]nfqlbInstance)
			}
			if controller.flows == nil {
				controller.flows = make(map[string]map[string]*meridio2v1alpha1.L34Route)
			}
			if controller.targets == nil {
				controller.targets = make(map[string]map[int]struct{})
			}

			controller.instances[distGroup.Name] = mockInstance
			controller.nftManager = mockNftMgr // Use shared manager
			controller.flows[distGroup.Name] = make(map[string]*meridio2v1alpha1.L34Route)
			controller.targets[distGroup.Name] = make(map[int]struct{})

			// Simulate DistributionGroup deletion by returning NotFound
			fakeClient = newFakeClient(scheme)
			controller.Client = fakeClient

			// Reconcile with non-existent DistributionGroup
			result, err := controller.Reconcile(ctx, reconcile.Request{
				Name: distGroup.Name, Namespace: namespace,
			})

			Expect(err).ToNot(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))

			// Verify all state cleaned up
			Expect(controller.instances).ToNot(HaveKey(distGroup.Name))
			// Note: nftManager is shared, not cleaned up per-DG
			Expect(controller.flows).ToNot(HaveKey(distGroup.Name))
			Expect(controller.targets).ToNot(HaveKey(distGroup.Name))
		})
	})

	Describe("gatewayEnqueue", func() {
		It("should enqueue DG with direct parentRef to this Gateway", func() {
			dg := &meridio2v1alpha1.DistributionGroup{
				Name:      "direct-dg",
				Namespace: namespace,
				Spec: meridio2v1alpha1.DistributionGroupSpec{
					ParentRefs: []meridio2v1alpha1.ParentReference{
						{Name: gatewayName},
					},
				},
			}

			fakeClient = newFakeClient(scheme, dg)
			controller.Client = fakeClient

			gateway := &gatewayv1.Gateway{
				Name:      gatewayName,
				Namespace: namespace,
			}

			requests := controller.gatewayEnqueue(ctx, gateway)
			Expect(requests).To(HaveLen(1))
			Expect(requests[0].Name).To(Equal("direct-dg"))
		})

		It("should not enqueue a DG with direct parentRef when the DG resides in a different namespace", func() {
			// Note: the manager's real cache is already namespace-scoped
			// (cache.Options.DefaultNamespaces), so this can't happen against a real
			// cluster. The fake client used here isn't scoped, so this test verifies
			// the explicit client.InNamespace(c.GatewayNamespace) guard directly,
			// independent of that cache-level protection.
			//
			// The DG lives in "other-ns" but its parentRef explicitly targets
			// c.GatewayNamespace ("default"), so the parentRef-namespace check alone
			// would not exclude it — only scoping the List call does.
			dgOtherNs := &meridio2v1alpha1.DistributionGroup{
				Name:      "direct-dg",
				Namespace: "other-ns",
				Spec: meridio2v1alpha1.DistributionGroupSpec{
					ParentRefs: []meridio2v1alpha1.ParentReference{
						{Name: gatewayName, Namespace: new(namespace)},
					},
				},
			}

			fakeClient = newFakeClient(scheme, dgOtherNs)
			controller.Client = fakeClient

			gateway := &gatewayv1.Gateway{
				Name:      gatewayName,
				Namespace: namespace,
			}

			requests := controller.gatewayEnqueue(ctx, gateway)
			Expect(requests).To(BeEmpty())
		})

		It("should enqueue DG referenced indirectly via L34Route", func() {
			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup

			// DG with no parentRefs (indirect only)
			dg := &meridio2v1alpha1.DistributionGroup{
				Name:      "indirect-dg",
				Namespace: namespace,
			}

			// L34Route connecting Gateway → DG
			l34route := &meridio2v1alpha1.L34Route{
				Name:      "test-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: gatewayv1.ObjectName(gatewayName)},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  "indirect-dg",
						},
					},
					DestinationCIDRs: []string{"20.0.0.1/32"},
					Protocols:        []meridio2v1alpha1.TransportProtocol{meridio2v1alpha1.TCP},
					Priority:         1,
				},
			}

			fakeClient = newFakeClient(scheme, dg, l34route)
			controller.Client = fakeClient

			gateway := &gatewayv1.Gateway{
				Name:      gatewayName,
				Namespace: namespace,
			}

			requests := controller.gatewayEnqueue(ctx, gateway)
			Expect(requests).To(HaveLen(1))
			Expect(requests[0].Name).To(Equal("indirect-dg"))
		})

		It("should deduplicate DG referenced both directly and via L34Route", func() {
			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup

			// DG with direct parentRef AND referenced by L34Route
			dg := &meridio2v1alpha1.DistributionGroup{
				Name:      "both-dg",
				Namespace: namespace,
				Spec: meridio2v1alpha1.DistributionGroupSpec{
					ParentRefs: []meridio2v1alpha1.ParentReference{
						{Name: gatewayName},
					},
				},
			}

			l34route := &meridio2v1alpha1.L34Route{
				Name:      "test-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: gatewayv1.ObjectName(gatewayName)},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  "both-dg",
						},
					},
					DestinationCIDRs: []string{"20.0.0.1/32"},
					Protocols:        []meridio2v1alpha1.TransportProtocol{meridio2v1alpha1.TCP},
					Priority:         1,
				},
			}

			fakeClient = newFakeClient(scheme, dg, l34route)
			controller.Client = fakeClient

			gateway := &gatewayv1.Gateway{
				Name:      gatewayName,
				Namespace: namespace,
			}

			requests := controller.gatewayEnqueue(ctx, gateway)
			Expect(requests).To(HaveLen(1))
			Expect(requests[0].Name).To(Equal("both-dg"))
		})

		It("should not enqueue DGs for a different Gateway", func() {
			dg := &meridio2v1alpha1.DistributionGroup{
				Name:      "other-dg",
				Namespace: namespace,
				Spec: meridio2v1alpha1.DistributionGroupSpec{
					ParentRefs: []meridio2v1alpha1.ParentReference{
						{Name: "other-gateway"},
					},
				},
			}

			fakeClient = newFakeClient(scheme, dg)
			controller.Client = fakeClient

			gateway := &gatewayv1.Gateway{
				Name:      gatewayName,
				Namespace: namespace,
			}

			requests := controller.gatewayEnqueue(ctx, gateway)
			Expect(requests).To(BeEmpty())
		})

		It("should return nil for a different Gateway name", func() {
			gateway := &gatewayv1.Gateway{
				Name:      "other-gateway",
				Namespace: namespace,
			}

			requests := controller.gatewayEnqueue(ctx, gateway)
			Expect(requests).To(BeNil())
		})

		It("should not enqueue non-DistributionGroup backendRefs from L34Routes", func() {
			// L34Route points to this Gateway but backendRef is a Service, not a DG
			l34route := &meridio2v1alpha1.L34Route{
				Name:      "service-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: gatewayv1.ObjectName(gatewayName)},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							// Group and Kind default to "" and "Service" respectively
							Name: "my-service",
						},
					},
					DestinationCIDRs: []string{"20.0.0.1/32"},
					Protocols:        []meridio2v1alpha1.TransportProtocol{meridio2v1alpha1.TCP},
					Priority:         1,
				},
			}

			fakeClient = newFakeClient(scheme, l34route)
			controller.Client = fakeClient

			gateway := &gatewayv1.Gateway{
				Name:      gatewayName,
				Namespace: namespace,
			}

			requests := controller.gatewayEnqueue(ctx, gateway)
			Expect(requests).To(BeEmpty())
		})

		It("should not enqueue DGs from L34Routes referencing a different Gateway", func() {
			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup

			l34route := &meridio2v1alpha1.L34Route{
				Name:      "other-gw-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: "other-gateway"},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  "some-dg",
						},
					},
					DestinationCIDRs: []string{"20.0.0.1/32"},
					Protocols:        []meridio2v1alpha1.TransportProtocol{meridio2v1alpha1.TCP},
					Priority:         1,
				},
			}

			fakeClient = newFakeClient(scheme, l34route)
			controller.Client = fakeClient

			gateway := &gatewayv1.Gateway{
				Name:      gatewayName,
				Namespace: namespace,
			}

			requests := controller.gatewayEnqueue(ctx, gateway)
			Expect(requests).To(BeEmpty())
		})

		It("should enqueue multiple DGs from multiple L34Routes", func() {
			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup

			route1 := &meridio2v1alpha1.L34Route{
				Name:      "route-1",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: gatewayv1.ObjectName(gatewayName)},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  "dg-alpha",
						},
					},
					DestinationCIDRs: []string{"20.0.0.1/32"},
					Protocols:        []meridio2v1alpha1.TransportProtocol{meridio2v1alpha1.TCP},
					Priority:         1,
				},
			}

			route2 := &meridio2v1alpha1.L34Route{
				Name:      "route-2",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: gatewayv1.ObjectName(gatewayName)},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group: (*gatewayv1.Group)(&group),
							Kind:  (*gatewayv1.Kind)(&kind),
							Name:  "dg-beta",
						},
					},
					DestinationCIDRs: []string{"30.0.0.1/32"},
					Protocols:        []meridio2v1alpha1.TransportProtocol{meridio2v1alpha1.TCP},
					Priority:         2,
				},
			}

			fakeClient = newFakeClient(scheme, route1, route2)
			controller.Client = fakeClient

			gateway := &gatewayv1.Gateway{
				Name:      gatewayName,
				Namespace: namespace,
			}

			requests := controller.gatewayEnqueue(ctx, gateway)
			Expect(requests).To(HaveLen(2))
			names := []string{requests[0].Name, requests[1].Name}
			Expect(names).To(ContainElements("dg-alpha", "dg-beta"))
		})

		It("should return empty when no DGs and no L34Routes exist", func() {
			fakeClient = newFakeClient(scheme)
			controller.Client = fakeClient

			gateway := &gatewayv1.Gateway{
				Name:      gatewayName,
				Namespace: namespace,
			}

			requests := controller.gatewayEnqueue(ctx, gateway)
			Expect(requests).To(BeEmpty())
		})

		It("should not enqueue a DG backendRef whose explicit namespace differs from GatewayNamespace", func() {
			group := meridio2v1alpha1.GroupVersion.Group
			kind := kindDistributionGroup
			otherNs := gatewayv1.Namespace("other-ns")

			// Same name as a DG that could legitimately exist in GatewayNamespace,
			// to mirror the destructive-cleanup scenario this guard prevents.
			l34route := &meridio2v1alpha1.L34Route{
				Name:      "cross-ns-route",
				Namespace: namespace,
				Spec: meridio2v1alpha1.L34RouteSpec{
					ParentRefs: []gatewayv1.ParentReference{
						{Name: gatewayv1.ObjectName(gatewayName)},
					},
					BackendRefs: []gatewayv1.BackendRef{
						{
							Group:     (*gatewayv1.Group)(&group),
							Kind:      (*gatewayv1.Kind)(&kind),
							Name:      "test-distgroup",
							Namespace: &otherNs,
						},
					},
					DestinationCIDRs: []string{"20.0.0.1/32"},
					Protocols:        []meridio2v1alpha1.TransportProtocol{meridio2v1alpha1.TCP},
					Priority:         1,
				},
			}

			fakeClient = newFakeClient(scheme, l34route)
			controller.Client = fakeClient

			gateway := &gatewayv1.Gateway{
				Name:      gatewayName,
				Namespace: namespace,
			}

			requests := controller.gatewayEnqueue(ctx, gateway)
			Expect(requests).To(BeEmpty())
		})
	})

	Describe("Reconcile namespace guard", func() {
		It("should ignore requests outside GatewayNamespace without touching internal state", func() {
			// A DG with the same name is actively managed in GatewayNamespace.
			// A request for the same name in a different namespace must be
			// rejected before it can trigger NotFound-driven cleanup.
			mockInstance := &mockNFQLBInstance{
				name:  "test-distgroup",
				flows: make(map[string]nfqlb.Flow),
			}
			controller.instances = map[string]nfqlbInstance{"test-distgroup": mockInstance}
			controller.flows = map[string]map[string]*meridio2v1alpha1.L34Route{"test-distgroup": {}}
			controller.targets = map[string]map[int]struct{}{"test-distgroup": {}}

			fakeClient = newFakeClient(scheme)
			controller.Client = fakeClient

			result, err := controller.Reconcile(ctx, reconcile.Request{
				Name: "test-distgroup", Namespace: "other-ns",
			})

			Expect(err).ToNot(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))

			// State for the same-named DG in GatewayNamespace must remain intact.
			Expect(controller.instances).To(HaveKey("test-distgroup"))
			Expect(controller.flows).To(HaveKey("test-distgroup"))
			Expect(controller.targets).To(HaveKey("test-distgroup"))
		})
	})
})
