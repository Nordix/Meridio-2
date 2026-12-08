//go:build e2e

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

package e2e

import (
	"fmt"
	"os/exec"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	e2eutils "github.com/nordix/meridio-2/test/e2e/utils"
	"github.com/nordix/meridio-2/test/utils"
)

// Shared description of a deployable topology and the Deployment phase that
// asserts it converged. Ten suites describe themselves with suiteTestCase, and
// five build their Deployment phase from defineDeploymentPhase, so none of it
// belongs in a file named after one suite.
//
// The spec tree is built here rather than in test/e2e/utils on purpose: this is
// the report structure -- phase name and leaf wording -- which CONVENTIONS.md
// makes a property of the suites, and it belongs next to the label registry and
// the conventions check. utils stays plumbing that specs call into.

type gwTestCase struct {
	name    string
	vip     string
	targets int
	dgName  string
}

type suiteTestCase struct {
	name           string
	namespace      string
	targetApp      string
	targetReplicas int
	gateways       []gwTestCase
	// lbReplicas is the number of LB Pods each gateway runs, from
	// GatewayConfiguration.spec.horizontalScaling.replicas in the suite's
	// gateway.yaml. Zero means one, matching the operator's default when that
	// field is unset, so only the suites that scale out have to say so.
	//
	// It exists because the Deployment phase has to assert an exact count: a
	// "there is at least one LB Pod" check passes with half the data plane
	// missing, which is how nine two-replica suites were asserting less than
	// they appeared to.
	lbReplicas int
	// suiteLabel is the suite:<name> selector for this test case; see
	// e2e_conventions_test.go. Table-driven files put it on the per-case
	// container so each deployable topology stays independently selectable.
	suiteLabel string
	// familyLabel is the IP-family label for this test case, which selects the
	// CI runner it belongs to.
	familyLabel string
	// dir is the suite directory under test/e2e/suites holding this topology's
	// manifests. Named explicitly rather than derived from name or suiteLabel,
	// since the suites reusing another topology (low-mtu, bgp, ...) break any
	// such mapping.
	dir string
	// ipv6 marks a suite whose app network is IPv6, which selects `ip -6 rule`
	// over `ip rule` when inspecting the sidecar's routing policy.
	ipv6 bool
}

// diagnostics describes this suite's data plane for the failure dump: each
// gateway mapped to the DistributionGroup backing it, plus the target selector.
// Derived from the table so a new suite gets the dump for free.
func (s suiteTestCase) diagnostics() e2eutils.DataPlaneDiagnostics {
	gateways := make(map[string][]string, len(s.gateways))
	for _, gw := range s.gateways {
		gateways[gw.name] = []string{gw.dgName}
	}
	return e2eutils.DataPlaneDiagnostics{
		Namespace:   s.namespace,
		Gateways:    gateways,
		TargetLabel: "app=" + s.targetApp,
	}
}

// lbPodCount returns the number of LB Pods each gateway in this suite runs,
// mapping the zero value to the operator's default of one.
func (s suiteTestCase) lbPodCount() int {
	if s.lbReplicas == 0 {
		return 1
	}
	return s.lbReplicas
}

// defineDeploymentPhase adds the Deployment phase: the preliminary checks that
// assert a topology converged, in dependency order. Shared so that the suites
// which own a topology and the shared topologies that have no suite of their own
// (e2e_suite_ipv4simple_test.go, e2e_suite_shared_appnetwork_ds_test.go) assert
// exactly the same things.
func defineDeploymentPhase(suite suiteTestCase) {
	Context("Deployment", func() {
		for _, gw := range suite.gateways {
			It(fmt.Sprintf("[%s] should be Accepted", gw.name), func() {
				e2eutils.ExpectGatewayCondition(suite.namespace, gw.name, "Accepted")
			})

			It(fmt.Sprintf("[%s] should be Programmed", gw.name), func() {
				e2eutils.ExpectGatewayCondition(suite.namespace, gw.name, "Programmed")
			})

			It(fmt.Sprintf("[%s] should deploy %s", gw.name, countOf(suite.lbPodCount(), "LB Pod")), func() {
				e2eutils.ExpectLBPodsRunning(suite.namespace, gw.name, suite.lbPodCount())
			})

			It(fmt.Sprintf("[%s] should have all LB Pod containers ready", gw.name), func() {
				e2eutils.ExpectLBPodContainersReady(suite.namespace, gw.name)
			})
		}

		It("should populate Gateway status.addresses with the VIPs", func() {
			for _, gw := range suite.gateways {
				e2eutils.ExpectGatewayAddresses(suite.namespace, gw.name, gw.vip)
			}
		})

		It("should have DistributionGroups Available", func() {
			for _, gw := range suite.gateways {
				e2eutils.ExpectDistributionGroupsAvailable(suite.namespace, gw.dgName)
			}
		})

		It(fmt.Sprintf("should create %s, one per target Pod", countOf(suite.targetReplicas, "ENC")), func() {
			e2eutils.ExpectENCCount(suite.namespace, suite.targetReplicas)
		})

		It("should create LoadBalancerEndpointSlices with Maglev IDs for each DistributionGroup", func() {
			By("reading the LoadBalancerEndpointSlices for each DistributionGroup")
			for _, gw := range suite.gateways {
				Eventually(func(g Gomega) {
					// Get LoadBalancerEndpointSlices for this DistributionGroup
					cmd := exec.Command("kubectl", "get", "lbeslice", "-n", suite.namespace,
						"-l", fmt.Sprintf("meridio-2.nordix.org/distribution-group=%s", gw.dgName),
						"-o", "json")
					out, err := utils.Run(cmd)
					g.Expect(err).NotTo(HaveOccurred())

					// Parse JSON to verify Maglev IDs
					var result struct {
						Items []struct {
							Spec struct {
								Endpoints []struct {
									Target struct {
										Name string `json:"name"`
									} `json:"target"`
									Identifier *int32 `json:"identifier"`
								} `json:"endpoints"`
							} `json:"spec"`
						} `json:"items"`
					}
					err = utils.ParseJSON(out, &result)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(result.Items).NotTo(BeEmpty(), "no LoadBalancerEndpointSlices found for %s", gw.dgName)

					// Verify Maglev ID assigned for all endpoints
					for _, slice := range result.Items {
						for _, ep := range slice.Spec.Endpoints {
							g.Expect(ep.Identifier).NotTo(BeNil(), "endpoint %s missing identifier", ep.Target.Name)
						}
					}
				}).Should(Succeed())
			}
		})

		It(fmt.Sprintf("should have %s running with a sidecar", countOf(suite.targetReplicas, "target Pod")), func() {
			e2eutils.ExpectRunningPods(suite.namespace, "app="+suite.targetApp, suite.targetReplicas)
		})

		It("should have all ENCs Ready", func() {
			e2eutils.ExpectENCsReady(suite.namespace, suite.targetReplicas)
		})
	})
}
