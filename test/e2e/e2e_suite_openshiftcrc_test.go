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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	e2eutils "github.com/nordix/meridio-2/test/e2e/utils"
	"github.com/nordix/meridio-2/test/utils"
)

// openshiftCRCLBReplicas is the expected LB Pod replica count for the
// OpenShift CRC suite, set via GatewayConfiguration.spec.horizontalScaling.replicas
// in suites/openshift-crc/gateway.yaml.
const openshiftCRCLBReplicas = 2

// openshiftCRCTestCase describes the OpenShift CRC dual-stack suite topology.
// Traffic assertions run against the VPN gateway Pod (not a Docker container,
// unlike the Kind-based suites) via E2EVPNGatewayExecEnv, which the
// `openshift-crc`/`test-openshift-crc` Makefile targets set to
// "kubectl exec -n <namespace> vpn-gateway --".
var openshiftCRCTestCase = suiteTestCase{
	name:           "OpenShift CRC",
	namespace:      "meridio-2",
	targetApp:      "target-ocp",
	targetReplicas: 2,
	lbReplicas:     openshiftCRCLBReplicas,
	gateways: []gwTestCase{
		{name: "gw-ocp", vip: "100.0.0.1", targets: 2, dgName: "dg-ocp"},
	},
}

var _ = Describe("OpenShift CRC", Label(labelSuiteOpenShiftCRC), Ordered, func() {
	e2eutils.DumpDiagnosticsOnFailure(openshiftCRCTestCase.diagnostics())

	suite := openshiftCRCTestCase

	Context("Deployment", func() {
		It("should have the Gateway Accepted", func() {
			e2eutils.ExpectGatewayCondition(suite.namespace, "gw-ocp", "Accepted")
		})

		It("should have the Gateway Programmed", func() {
			e2eutils.ExpectGatewayCondition(suite.namespace, "gw-ocp", "Programmed")
		})

		It(fmt.Sprintf("should deploy %s", countOf(suite.lbPodCount(), "LB Pod")), func() {
			e2eutils.ExpectLBPodsRunning(suite.namespace, "gw-ocp", suite.lbPodCount())
		})

		It("should have all LB Pod containers ready", func() {
			e2eutils.ExpectLBPodContainersReady(suite.namespace, "gw-ocp")
		})

		It("should populate Gateway status.addresses with both IPv4 and IPv6 VIPs", func() {
			e2eutils.ExpectGatewayAddresses(suite.namespace, "gw-ocp", "100.0.0.1", "fd00:cafe:1::1")
		})

		It("should have the DistributionGroup Available", func() {
			e2eutils.ExpectDistributionGroupsAvailable(suite.namespace, "dg-ocp")
		})

		It(fmt.Sprintf("should create %s, one per target Pod", countOf(suite.targetReplicas, "ENC")), func() {
			e2eutils.ExpectENCCount(suite.namespace, suite.targetReplicas)
		})

		It(fmt.Sprintf("should have %s running with a sidecar", countOf(suite.targetReplicas, "target Pod")), func() {
			e2eutils.ExpectRunningPods(suite.namespace, "app="+suite.targetApp, suite.targetReplicas)
		})

		It("should have all ENCs Ready", func() {
			e2eutils.ExpectENCsReady(suite.namespace, suite.targetReplicas)
		})

		It("should have LB Pods with connectivity readiness gates", func() {
			By("reading the readiness gates and conditions of each LB Pod")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pods", "-n", suite.namespace,
					"-l", "gateway.networking.k8s.io/gateway-name=gw-ocp",
					"-o", "json")
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())

				var result struct {
					Items []struct {
						Spec struct {
							ReadinessGates []struct {
								ConditionType string `json:"conditionType"`
							} `json:"readinessGates"`
						} `json:"spec"`
						Status struct {
							Conditions []struct {
								Type   string `json:"type"`
								Status string `json:"status"`
							} `json:"conditions"`
						} `json:"status"`
					} `json:"items"`
				}
				err = utils.ParseJSON(out, &result)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(result.Items).To(HaveLen(openshiftCRCLBReplicas))

				for _, pod := range result.Items {
					gateTypes := []string{}
					for _, gate := range pod.Spec.ReadinessGates {
						gateTypes = append(gateTypes, gate.ConditionType)
					}
					g.Expect(gateTypes).To(ContainElement("meridio-2.nordix.org/ipv4-connectivity"),
						"should have IPv4 connectivity readiness gate")
					g.Expect(gateTypes).To(ContainElement("meridio-2.nordix.org/ipv6-connectivity"),
						"should have IPv6 connectivity readiness gate")

					for _, cond := range pod.Status.Conditions {
						if cond.Type == "meridio-2.nordix.org/ipv4-connectivity" ||
							cond.Type == "meridio-2.nordix.org/ipv6-connectivity" {
							g.Expect(cond.Status).To(Equal("True"),
								"readiness gate %s should be True", cond.Type)
						}
					}
				}
			}).Should(Succeed())
		})
	})

	Context("Traffic", func() {
		BeforeAll(func() {
			By("waiting for BGP routes to propagate to VPN gateway")
			Eventually(func() error { return e2eutils.Ping("100.0.0.1") }).Should(Succeed())
			Eventually(func() error { return e2eutils.Ping("fd00:cafe:1::1") }).Should(Succeed())

			By("waiting for IPv6 load balancing path to converge")
			Eventually(func() error {
				lasting, lost, err := e2eutils.SendTraffic("fd00:cafe:1::1", 5000, "tcp", 100)
				if err != nil {
					return err
				}
				if lost > 0 {
					return fmt.Errorf("%d connections lost", lost)
				}
				if len(lasting) < 2 {
					return fmt.Errorf("expected 2 targets, got %d", len(lasting))
				}
				return nil
			}).WithTimeout(60 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
		})

		It("[IPv4] should answer ICMP ping on the VIP", func() {
			e2eutils.ExpectVIPReachable("100.0.0.1")
		})

		It("[IPv6] should answer ICMP ping on the VIP", func() {
			e2eutils.ExpectVIPReachable("fd00:cafe:1::1")
		})

		It("[IPv4] should distribute TCP traffic across targets", func() {
			e2eutils.ExpectTrafficDistributed("100.0.0.1", 5000, "tcp", 100, suite.targetReplicas)
		})

		It("[IPv4] should distribute UDP traffic across targets", func() {
			e2eutils.ExpectTrafficDistributed("100.0.0.1", 5001, "udp", 100, suite.targetReplicas)
		})

		It("[IPv6] should distribute TCP traffic across targets", func() {
			e2eutils.ExpectTrafficDistributed("fd00:cafe:1::1", 5000, "tcp", 100, suite.targetReplicas)
		})

		It("[IPv6] should distribute UDP traffic across targets", func() {
			e2eutils.ExpectTrafficDistributed("fd00:cafe:1::1", 5001, "udp", 100, suite.targetReplicas)
		})
	})
})
