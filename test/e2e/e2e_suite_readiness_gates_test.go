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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	e2eutils "github.com/nordix/meridio-2/test/e2e/utils"
	"github.com/nordix/meridio-2/test/utils"
)

const (
	rgNamespace   = "e2e-dual-stack-simple"
	rgGateway     = "gw-ds"
	rgInterface   = "net-ds"
	rgGateIPv4    = "meridio-2.nordix.org/ipv4-connectivity"
	rgGateIPv6    = "meridio-2.nordix.org/ipv6-connectivity"
	rgBirdSocket  = "/var/run/bird/bird.ctl"
	rgProtocolV4  = "NBR-gw-ds-router-v4"
	rgProtocolV6  = "NBR-gw-ds-router-v6"
	rgTargetLabel = "app=target-ds"
	rgVIPv4       = "40.0.0.1"
	rgVIPv6       = "fd00:cafe:4::1"
)

var _ = Describe("Readiness Gates", Label(labelSuiteReadinessGates, labelDualStack), Serial, Ordered, func() {
	e2eutils.DumpDiagnosticsOnFailure(e2eutils.DataPlaneDiagnostics{
		Namespace:   rgNamespace,
		Gateways:    map[string][]string{"gw-ds": {"dg-ds"}},
		TargetLabel: "app=target-ds",
	})

	var lbPods []string

	BeforeAll(func() {
		cmd := exec.Command("kubectl", "get", "pods", "-n", rgNamespace,
			"-l", "gateway.networking.k8s.io/gateway-name="+rgGateway,
			"-o", "jsonpath={.items[*].metadata.name}")
		out, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		lbPods = strings.Fields(out)
		Expect(lbPods).To(HaveLen(2), "Expected 2 LB Pods")
	})

	AfterAll(func() {
		// Unconditionally re-enable BGP protocols on all Pods to leave a clean
		// state even if a mid-sequence failure left them disabled.
		for _, pod := range lbPods {
			rgBirdctl(pod, "enable", rgProtocolV4)
			rgBirdctl(pod, "enable", rgProtocolV6)
		}
	})

	Context("Deployment", func() {
		It("should declare both readiness gates on LB Pods with conditions True", func() {
			By("reading the readiness gates declared on each LB Pod")
			for _, pod := range lbPods {
				cmd := exec.Command("kubectl", "get", "pod", pod, "-n", rgNamespace, "-o", "json")
				out, err := utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())

				var p struct {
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
				}
				Expect(utils.ParseJSON(out, &p)).To(Succeed())

				gateTypes := make([]string, 0, len(p.Spec.ReadinessGates))
				for _, g := range p.Spec.ReadinessGates {
					gateTypes = append(gateTypes, g.ConditionType)
				}
				Expect(gateTypes).To(ContainElement(rgGateIPv4))
				Expect(gateTypes).To(ContainElement(rgGateIPv6))

				By("checking both gates are already True after a successful deployment")
				for _, c := range p.Status.Conditions {
					if c.Type == rgGateIPv4 || c.Type == rgGateIPv6 {
						Expect(c.Status).To(Equal("True"),
							"Pod %s gate %s should be True", pod, c.Type)
					}
				}
			}
		})

		It("should include all healthy LB Pod IPs in ENC next-hops for both IP families", func() {
			By("collecting the LB Pod IPs for both families")
			ipv4IPs := rgGetLBIPs(rgInterface, false)
			ipv6IPs := rgGetLBIPs(rgInterface, true)
			Expect(ipv4IPs).To(HaveLen(2), "Expected 2 LB IPv4 IPs")
			Expect(ipv6IPs).To(HaveLen(2), "Expected 2 LB IPv6 IPs")

			By("waiting for the ENC next-hops to include every LB Pod IP")
			targetPod := rgGetTargetPod()
			Eventually(func() []string {
				return rgGetENCNextHops(targetPod)
			}).WithTimeout(30 * time.Second).WithPolling(2 * time.Second).
				Should(ContainElements(ipv4IPs))
			Eventually(func() []string {
				return rgGetENCNextHops(targetPod)
			}).WithTimeout(30 * time.Second).WithPolling(2 * time.Second).
				Should(ContainElements(ipv6IPs))
		})

	})

	Context("Traffic", func() {
		It("should have end-to-end reachability for both IPv4 and IPv6 VIPs", func() {
			// Catches infrastructure issues (route sync, NDP, nftables) before the
			// disruptive phases below run.
			By("pinging both VIPs from the VPN gateway")
			Eventually(func() error {
				return e2eutils.Ping(rgVIPv4)
			}).WithTimeout(30*time.Second).WithPolling(2*time.Second).
				Should(Succeed(), "IPv4 VIP should be reachable from VPN gateway")
			Eventually(func() error {
				return e2eutils.Ping(rgVIPv6)
			}).WithTimeout(30*time.Second).WithPolling(2*time.Second).
				Should(Succeed(), "IPv6 VIP should be reachable from VPN gateway")
		})

	})

	Context("Disruption", func() {
		It("should set ipv4 gate False and exclude Pod from IPv4 next-hops when IPv4 BGP drops", func() {
			By("disabling IPv4 BGP on both LB Pods")
			for _, pod := range lbPods {
				rgBirdctl(pod, "disable", rgProtocolV4)
			}

			By("waiting for the ipv4 gate to go False on both Pods, ipv6 unaffected")
			for _, pod := range lbPods {
				Eventually(func() string {
					return rgGetGateCondition(pod, rgGateIPv4)
				}).WithTimeout(15 * time.Second).WithPolling(1 * time.Second).
					Should(Equal("False"))
				Expect(rgGetGateCondition(pod, rgGateIPv6)).To(Equal("True"))
			}

			By("verifying the IPv4 next-hops are withdrawn while the IPv6 ones remain")
			targetPod := rgGetTargetPod()
			for _, pod := range lbPods {
				podIPv4 := rgGetSinglePodIP(pod, rgInterface, false)
				podIPv6 := rgGetSinglePodIP(pod, rgInterface, true)
				Eventually(func() []string {
					return rgGetENCNextHops(targetPod)
				}).WithTimeout(30 * time.Second).WithPolling(2 * time.Second).
					ShouldNot(ContainElement(podIPv4))
				hops := rgGetENCNextHops(targetPod)
				Expect(hops).To(ContainElement(podIPv6))
			}

			By("verifying IPv4 traffic fails while IPv6 keeps flowing")
			Eventually(func() error { return e2eutils.Ping(rgVIPv4) }).
				WithTimeout(15*time.Second).WithPolling(2*time.Second).
				ShouldNot(Succeed(), "IPv4 ping should fail with all IPv4 gates False")

			// IPv6 traffic continues flowing
			Expect(e2eutils.Ping(rgVIPv6)).To(Succeed(), "IPv6 ping should still work")
		})

		It("should not change the ipv4 gate status on a link flap", func() {
			disruptedPod := lbPods[0]

			By("flapping IPv4 BGP on one LB Pod")
			rgBirdctl(disruptedPod, "enable", rgProtocolV4)
			time.Sleep(1 * time.Second)
			rgBirdctl(disruptedPod, "disable", rgProtocolV4)

			Consistently(func() string {
				return rgGetGateCondition(disruptedPod, rgGateIPv4)
			}).WithTimeout(5 * time.Second).WithPolling(1 * time.Second).
				Should(Equal("False"))

			By("verifying the flap did not restore the IPv4 path")
			Expect(e2eutils.Ping(rgVIPv4)).NotTo(Succeed(), "IPv4 ping should still fail after flap")
			// IPv6 unaffected
			Expect(e2eutils.Ping(rgVIPv6)).To(Succeed(), "IPv6 ping should still work")
		})

		It("should set ipv6 gate False when IPv6 BGP drops", func() {
			By("disabling IPv6 BGP on both LB Pods")
			for _, pod := range lbPods {
				rgBirdctl(pod, "disable", rgProtocolV6)
			}

			By("waiting for the ipv6 gate to go False on both Pods, ipv4 still False")
			for _, pod := range lbPods {
				Eventually(func() string {
					return rgGetGateCondition(pod, rgGateIPv6)
				}).WithTimeout(15 * time.Second).WithPolling(1 * time.Second).
					Should(Equal("False"))
				Expect(rgGetGateCondition(pod, rgGateIPv4)).To(Equal("False"))
			}

			By("verifying the IPv6 next-hops are withdrawn")
			targetPod := rgGetTargetPod()
			for _, pod := range lbPods {
				podIPv6 := rgGetSinglePodIP(pod, rgInterface, true)
				Eventually(func() []string {
					return rgGetENCNextHops(targetPod)
				}).WithTimeout(30 * time.Second).WithPolling(2 * time.Second).
					ShouldNot(ContainElement(podIPv6))
			}

			By("verifying both families are now unreachable")
			Eventually(func() error { return e2eutils.Ping(rgVIPv6) }).
				WithTimeout(15*time.Second).WithPolling(2*time.Second).
				ShouldNot(Succeed(), "IPv6 ping should fail with all IPv6 gates False")

			// IPv4 also still down (from TC3)
			Expect(e2eutils.Ping(rgVIPv4)).NotTo(Succeed(), "IPv4 ping should still fail")
		})

		It("should not change the ipv6 gate status on a link flap", func() {
			disruptedPod := lbPods[0]

			By("flapping IPv6 BGP on one LB Pod")
			rgBirdctl(disruptedPod, "enable", rgProtocolV6)
			time.Sleep(1 * time.Second)
			rgBirdctl(disruptedPod, "disable", rgProtocolV6)

			Consistently(func() string {
				return rgGetGateCondition(disruptedPod, rgGateIPv6)
			}).WithTimeout(5 * time.Second).WithPolling(1 * time.Second).
				Should(Equal("False"))

			By("verifying the flap did not restore either family")
			Expect(e2eutils.Ping(rgVIPv6)).NotTo(Succeed(), "IPv6 ping should still fail after flap")
			Expect(e2eutils.Ping(rgVIPv4)).NotTo(Succeed(), "IPv4 ping should still fail")
		})

	})

	Context("Recovery", func() {
		It("should restore ipv4 gate True and re-include Pod after IPv4 BGP recovery", func() {
			By("re-enabling IPv4 BGP on both LB Pods")
			for _, pod := range lbPods {
				rgBirdctl(pod, "enable", rgProtocolV4)
			}

			By("waiting for the ipv4 gate to return to True")
			for _, pod := range lbPods {
				Eventually(func() string {
					return rgGetGateCondition(pod, rgGateIPv4)
				}).WithTimeout(60 * time.Second).WithPolling(2 * time.Second).
					Should(Equal("True"))
				// IPv6 still False (disabled in TC5)
				Expect(rgGetGateCondition(pod, rgGateIPv6)).To(Equal("False"))
			}

			By("verifying the IPv4 next-hops are re-included")
			targetPod := rgGetTargetPod()
			for _, pod := range lbPods {
				podIPv4 := rgGetSinglePodIP(pod, rgInterface, false)
				Eventually(func() []string {
					return rgGetENCNextHops(targetPod)
				}).WithTimeout(30 * time.Second).WithPolling(2 * time.Second).
					Should(ContainElement(podIPv4))
			}

			By("verifying IPv4 traffic resumes")
			Eventually(func() error { return e2eutils.Ping(rgVIPv4) }).
				WithTimeout(30*time.Second).WithPolling(2*time.Second).
				Should(Succeed(), "IPv4 ping should resume after recovery")
		})

		It("should restore ipv6 gate True and re-include Pod after IPv6 BGP recovery", func() {
			By("re-enabling IPv6 BGP on both LB Pods")
			for _, pod := range lbPods {
				rgBirdctl(pod, "enable", rgProtocolV6)
			}

			By("waiting for the ipv6 gate to return to True")
			for _, pod := range lbPods {
				Eventually(func() string {
					return rgGetGateCondition(pod, rgGateIPv6)
				}).WithTimeout(60 * time.Second).WithPolling(2 * time.Second).
					Should(Equal("True"))
				Expect(rgGetGateCondition(pod, rgGateIPv4)).To(Equal("True"))
			}

			By("verifying the IPv6 next-hops are re-included")
			targetPod := rgGetTargetPod()
			for _, pod := range lbPods {
				podIPv6 := rgGetSinglePodIP(pod, rgInterface, true)
				Eventually(func() []string {
					return rgGetENCNextHops(targetPod)
				}).WithTimeout(30 * time.Second).WithPolling(2 * time.Second).
					Should(ContainElement(podIPv6))
			}

			By("verifying IPv6 traffic resumes")
			Eventually(func() error { return e2eutils.Ping(rgVIPv6) }).
				WithTimeout(30*time.Second).WithPolling(2*time.Second).
				Should(Succeed(), "IPv6 ping should resume after recovery")
		})
	})

})

// rgBirdctl runs a birdc command on the router container of an LB Pod.
func rgBirdctl(pod, action, protocol string) {
	cmd := exec.Command("kubectl", "exec", "-n", rgNamespace, pod,
		"-c", "router", "--", "birdc", "-s", rgBirdSocket,
		fmt.Sprintf("%s '%s'", action, protocol))
	out, err := utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "birdc %s %s failed: %s", action, protocol, out)
}

// rgGetGateCondition returns the status of a readiness gate condition on a Pod.
func rgGetGateCondition(pod, condType string) string {
	cmd := exec.Command("kubectl", "get", "pod", pod, "-n", rgNamespace,
		"-o", fmt.Sprintf("jsonpath={.status.conditions[?(@.type=='%s')].status}", condType))
	out, err := utils.Run(cmd)
	if err != nil {
		return fmt.Sprintf("ERROR: %v", err)
	}
	return out
}

// rgGetLBIPs returns LB Pod IPs on the given interface (IPv4 or IPv6).
func rgGetLBIPs(iface string, ipv6 bool) []string {
	cmd := exec.Command("kubectl", "get", "pods", "-n", rgNamespace,
		"-l", "gateway.networking.k8s.io/gateway-name="+rgGateway,
		"-o", "jsonpath={.items[*].metadata.name}")
	out, err := utils.Run(cmd)
	if err != nil {
		return nil
	}
	var ips []string
	for pod := range strings.FieldsSeq(out) {
		ip := rgGetSinglePodIP(pod, iface, ipv6)
		if ip != "" {
			ips = append(ips, ip)
		}
	}
	return ips
}

// rgGetSinglePodIP returns one IP from a Pod's network-status for the given interface.
func rgGetSinglePodIP(pod, iface string, ipv6 bool) string {
	cmd := exec.Command("kubectl", "get", "pod", pod, "-n", rgNamespace,
		"-o", `jsonpath={.metadata.annotations.k8s\.v1\.cni\.cncf\.io/network-status}`)
	out, err := utils.Run(cmd)
	if err != nil {
		return ""
	}
	var networks []struct {
		Interface string   `json:"interface"`
		IPs       []string `json:"ips"`
	}
	if err := utils.ParseJSON(out, &networks); err != nil {
		return ""
	}
	for _, net := range networks {
		if net.Interface == iface {
			for _, ip := range net.IPs {
				isV6 := strings.Contains(ip, ":")
				if isV6 == ipv6 {
					return ip
				}
			}
		}
	}
	return ""
}

// rgGetTargetPod returns the name of the first target Pod.
func rgGetTargetPod() string {
	cmd := exec.Command("kubectl", "get", "pods", "-n", rgNamespace,
		"-l", rgTargetLabel, "-o", "jsonpath={.items[0].metadata.name}")
	out, err := utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "failed to get target pod: %s", out)
	return strings.TrimSpace(out)
}

// rgGetENCNextHops returns all nextHops from a target Pod's ENC for gw-ds.
func rgGetENCNextHops(targetPod string) []string {
	cmd := exec.Command("kubectl", "get", "endpointnetworkconfigurations.meridio-2.nordix.org",
		targetPod, "-n", rgNamespace, "-o", "json")
	out, err := utils.Run(cmd)
	if err != nil {
		return nil
	}
	var enc struct {
		Spec struct {
			Gateways []struct {
				Name    string `json:"name"`
				Domains []struct {
					NextHops []string `json:"nextHops"`
				} `json:"domains"`
			} `json:"gateways"`
		} `json:"spec"`
	}
	if err := utils.ParseJSON(out, &enc); err != nil {
		return nil
	}
	var hops []string
	for _, gw := range enc.Spec.Gateways {
		if gw.Name == rgGateway {
			for _, domain := range gw.Domains {
				hops = append(hops, domain.NextHops...)
			}
		}
	}
	return hops
}
