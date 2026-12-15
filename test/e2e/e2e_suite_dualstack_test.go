//go:build e2e

package e2e

import (
	"fmt"
	"os/exec"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	e2eutils "github.com/nordix/meridio-2/test/e2e/utils"
	"github.com/nordix/meridio-2/test/utils"
)

var dualStackTestCase = suiteTestCase{
	name:           "Dual Stack",
	namespace:      "e2e-dual-stack-simple",
	targetApp:      "target-ds",
	targetReplicas: 2,
	lbReplicas:     2,
	gateways: []gwTestCase{
		{name: "gw-ds", vip: "40.0.0.1", targets: 2, dgName: "dg-ds"},
	},
}

var _ = Describe("Dual Stack", Label(labelSuiteDualStackSimple, labelDualStack), Ordered, func() {
	e2eutils.DumpDiagnosticsOnFailure(dualStackTestCase.diagnostics())

	suite := dualStackTestCase

	Context("Deployment", func() {
		It("should have the Gateway Accepted", func() {
			e2eutils.ExpectGatewayCondition(suite.namespace, "gw-ds", "Accepted")
		})

		It("should have the Gateway Programmed", func() {
			e2eutils.ExpectGatewayCondition(suite.namespace, "gw-ds", "Programmed")
		})

		It(fmt.Sprintf("should deploy %s", countOf(suite.lbPodCount(), "LB Pod")), func() {
			e2eutils.ExpectLBPodsRunning(suite.namespace, "gw-ds", suite.lbPodCount())
		})

		It("should have all LB Pod containers ready", func() {
			e2eutils.ExpectLBPodContainersReady(suite.namespace, "gw-ds")
		})

		It("should populate Gateway status.addresses with both IPv4 and IPv6 VIPs", func() {
			e2eutils.ExpectGatewayAddresses(suite.namespace, "gw-ds", "40.0.0.1", "fd00:cafe:4::1")
		})

		It("should have the DistributionGroup Available", func() {
			e2eutils.ExpectDistributionGroupsAvailable(suite.namespace, "dg-ds")
		})

		It(fmt.Sprintf("should create %s, one per target Pod", countOf(suite.targetReplicas, "ENC")), func() {
			e2eutils.ExpectENCCount(suite.namespace, suite.targetReplicas)
		})

		It("should have all ENCs Ready", func() {
			e2eutils.ExpectENCsReady(suite.namespace, suite.targetReplicas)
		})

		It("should create dual-stack LoadBalancerEndpointSlices with shared Maglev IDs", func() {
			By("reading the LoadBalancerEndpointSlices for the DistributionGroup")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "lbeslice", "-n", suite.namespace,
					"-l", "meridio-2.nordix.org/distribution-group=dg-ds",
					"-o", "json")
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())

				var result struct {
					Items []struct {
						Spec struct {
							Endpoints []struct {
								Target struct {
									Name string `json:"name"`
								} `json:"target"`
								Addresses []struct {
									IP     string `json:"ip"`
									Family string `json:"family"`
								} `json:"addresses"`
								Identifier *int32 `json:"identifier"`
							} `json:"endpoints"`
						} `json:"spec"`
					} `json:"items"`
				}
				err = utils.ParseJSON(out, &result)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(result.Items).NotTo(BeEmpty(), "no LoadBalancerEndpointSlices found for dg-ds")

				// Verify each endpoint has both IPv4 and IPv6 addresses (dual-stack in one entry)
				for _, slice := range result.Items {
					for _, ep := range slice.Spec.Endpoints {
						g.Expect(ep.Identifier).NotTo(BeNil(), "endpoint %s missing identifier", ep.Target.Name)
						g.Expect(ep.Addresses).To(HaveLen(2),
							"dual-stack endpoint %s should have 2 addresses (IPv4 + IPv6)", ep.Target.Name)
						families := map[string]bool{}
						for _, addr := range ep.Addresses {
							families[addr.Family] = true
						}
						g.Expect(families).To(HaveKey("IPv4"), "endpoint %s missing IPv4 address", ep.Target.Name)
						g.Expect(families).To(HaveKey("IPv6"), "endpoint %s missing IPv6 address", ep.Target.Name)
					}
				}
			}).Should(Succeed())
		})

		It("should have target Pods with dual-stack secondary IPs", func() {
			By("reading the Multus network-status of each target Pod")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pods", "-n", suite.namespace,
					"-l", "app=target-ds", "-o", "json")
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())

				var result struct {
					Items []struct {
						Metadata struct {
							Name        string            `json:"name"`
							Annotations map[string]string `json:"annotations"`
						} `json:"metadata"`
					} `json:"items"`
				}
				err = utils.ParseJSON(out, &result)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(result.Items).To(HaveLen(suite.targetReplicas))

				for _, pod := range result.Items {
					netStatus := pod.Metadata.Annotations["k8s.v1.cni.cncf.io/network-status"]
					g.Expect(netStatus).To(ContainSubstring("169.111.40."), "should have IPv4 on net1")
					g.Expect(netStatus).To(ContainSubstring("fd00:cafe:140::"), "should have IPv6 on net1")
				}
			}).Should(Succeed())
		})

		It("should have VIPs assigned on target Pods for both IP families", func() {
			By("reading the addresses configured by the sidecar on each target Pod")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pods", "-n", suite.namespace,
					"-l", "app=target-ds", "--field-selector=status.phase=Running",
					"-o", "jsonpath={.items[*].metadata.name}")
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				pods := strings.Fields(strings.TrimSpace(out))
				g.Expect(pods).To(HaveLen(suite.targetReplicas))

				for _, pod := range pods {
					cmd = exec.Command("kubectl", "exec", "-n", suite.namespace, pod,
						"-c", "example-target", "--", "ip", "addr", "show", "net1")
					out, err = utils.Run(cmd)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(out).To(ContainSubstring("40.0.0.1/32"), "pod %s should have IPv4 VIP", pod)
					g.Expect(out).To(ContainSubstring("fd00:cafe:4::1/128"), "pod %s should have IPv6 VIP", pod)
				}
			}).Should(Succeed())
		})

		It("should have source-based routing rules for both VIPs", func() {
			By("reading the source-based routing rules from a target Pod's sidecar")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pods", "-n", suite.namespace,
					"-l", "app=target-ds", "--field-selector=status.phase=Running",
					"-o", "jsonpath={.items[0].metadata.name}")
				targetPod, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				targetPod = strings.TrimSpace(targetPod)

				By("checking the IPv4 rule")
				cmd = exec.Command("kubectl", "exec", "-n", suite.namespace, targetPod,
					"-c", "example-target", "--", "ip", "rule", "show")
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(ContainSubstring("from 40.0.0.1 lookup"), "should have IPv4 source routing rule")

				By("checking the IPv6 rule")
				cmd = exec.Command("kubectl", "exec", "-n", suite.namespace, targetPod,
					"-c", "example-target", "--", "ip", "-6", "rule", "show")
				out, err = utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(ContainSubstring("from fd00:cafe:4::1 lookup"), "should have IPv6 source routing rule")
			}).Should(Succeed())
		})

		It("should have ECMP routes to LB Pods in both IP families", func() {
			By("reading the breakout routing tables from a target Pod's sidecar")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pods", "-n", suite.namespace,
					"-l", "app=target-ds", "--field-selector=status.phase=Running",
					"-o", "jsonpath={.items[0].metadata.name}")
				targetPod, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				targetPod = strings.TrimSpace(targetPod)

				By("resolving the IPv4 breakout table ID")
				cmd = exec.Command("kubectl", "exec", "-n", suite.namespace, targetPod,
					"-c", "example-target", "--", "ip", "rule", "show")
				ruleOut, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())

				var tableID string
				for line := range strings.SplitSeq(ruleOut, "\n") {
					if strings.Contains(line, "40.0.0.1") && strings.Contains(line, "lookup") {
						fields := strings.Fields(line)
						for i, f := range fields {
							if f == "lookup" && i+1 < len(fields) {
								tableID = fields[i+1]
								break
							}
						}
					}
				}
				g.Expect(tableID).NotTo(BeEmpty(), "should find routing table ID")

				// Check IPv4 ECMP routes
				cmd = exec.Command("kubectl", "exec", "-n", suite.namespace, targetPod,
					"-c", "example-target", "--", "ip", "route", "show", "table", tableID)
				out, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(ContainSubstring("nexthop"), "should have ECMP route")
				// Count nexthops (should be 2 for 2 LB pods)
				nexthopCount := strings.Count(out, "nexthop")
				g.Expect(nexthopCount).To(Equal(2), "should have 2 IPv4 next-hops")

				// Check IPv6 ECMP routes
				cmd = exec.Command("kubectl", "exec", "-n", suite.namespace, targetPod,
					"-c", "example-target", "--", "ip", "-6", "route", "show", "table", tableID)
				out, err = utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(out).To(ContainSubstring("nexthop"), "should have IPv6 ECMP route")
				nexthopCount = strings.Count(out, "nexthop")
				g.Expect(nexthopCount).To(Equal(2), "should have 2 IPv6 next-hops")
			}).Should(Succeed())
		})

		It("should have LB Pods with connectivity readiness gates", func() {
			By("reading the readiness gates and conditions of each LB Pod")
			Eventually(func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pods", "-n", suite.namespace,
					"-l", "gateway.networking.k8s.io/gateway-name=gw-ds",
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
				g.Expect(result.Items).NotTo(BeEmpty())

				for _, pod := range result.Items {
					// Check readiness gates are declared
					gateTypes := []string{}
					for _, gate := range pod.Spec.ReadinessGates {
						gateTypes = append(gateTypes, gate.ConditionType)
					}
					g.Expect(gateTypes).To(ContainElement("meridio-2.nordix.org/ipv4-connectivity"),
						"should have IPv4 connectivity readiness gate")
					g.Expect(gateTypes).To(ContainElement("meridio-2.nordix.org/ipv6-connectivity"),
						"should have IPv6 connectivity readiness gate")

					// Check conditions are True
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
			Eventually(func() error { return e2eutils.Ping("40.0.0.1") }).Should(Succeed())
			Eventually(func() error { return e2eutils.Ping("fd00:cafe:4::1") }).Should(Succeed())
		})

		It("[IPv4] should answer ICMP ping on the VIP", func() {
			e2eutils.ExpectVIPReachable("40.0.0.1")
		})

		It("[IPv6] should answer ICMP ping on the VIP", func() {
			e2eutils.ExpectVIPReachable("fd00:cafe:4::1")
		})

		It("[IPv4] should distribute TCP traffic across targets", func() {
			e2eutils.ExpectTrafficDistributed("40.0.0.1", 5000, "tcp", 100, suite.targetReplicas)
		})

		It("[IPv4] should distribute UDP traffic across targets", func() {
			e2eutils.ExpectTrafficDistributed("40.0.0.1", 5001, "udp", 100, suite.targetReplicas)
		})

		It("[IPv6] should distribute TCP traffic across targets", func() {
			e2eutils.ExpectTrafficDistributed("fd00:cafe:4::1", 5000, "tcp", 100, suite.targetReplicas)
		})

		It("[IPv6] should distribute UDP traffic across targets", func() {
			e2eutils.ExpectTrafficDistributed("fd00:cafe:4::1", 5001, "udp", 100, suite.targetReplicas)
		})
	})
})
