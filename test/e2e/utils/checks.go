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

package utils

import (
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive,staticcheck // Ginkgo DSL is idiomatic in test helpers
	. "github.com/onsi/gomega"    //nolint:revive,staticcheck // Gomega DSL is idiomatic in Ginkgo test helpers

	"github.com/nordix/meridio-2/test/utils"
)

// Assertion helpers for the checks almost every suite repeats: the
// Deployment-phase preliminaries and the standard traffic distribution
// assertion.
//
// Each suite used to hand-roll these. The logic was identical apart from the
// resource names, but the failure messages were not: some reported which
// gateway failed, some printed a bare `Expected "" to equal "True"`, and the
// ENC checks differed in whether they also asserted the expected count. These
// helpers give every suite the same check and the same failure output.
//
// They all call GinkgoHelper, so a failure is reported at the calling spec
// rather than inside this file, and they rely on the suite-wide Eventually
// budget set in TestE2E unless a caller needs something different.

// ExpectGatewayCondition asserts that the given Gateway status condition
// becomes True, e.g. "Accepted" or "Programmed".
func ExpectGatewayCondition(namespace, gateway, condition string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		ok, err := gatewayConditionTrue(namespace, gateway, condition)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(ok).To(BeTrue(), "gateway %s should be %s", gateway, condition)
	}).Should(Succeed())
}

// ExpectGatewayAddresses asserts that the Gateway publishes every given VIP in
// status.addresses.
func ExpectGatewayAddresses(namespace, gateway string, vips ...string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		out, err := utils.Run(exec.Command("kubectl", "get", "gateway", gateway, "-n", namespace,
			"-o", "jsonpath={.status.addresses[*].value}"))
		g.Expect(err).NotTo(HaveOccurred())
		for _, vip := range vips {
			g.Expect(out).To(ContainSubstring(vip),
				"gateway %s should publish VIP %s in status.addresses", gateway, vip)
		}
	}).Should(Succeed())
}

// ExpectLBPodsRunning asserts that the gateway is backed by exactly replicas LB
// Pods and that all of them reach phase Running.
//
// The count is required rather than optional. It used to be variadic, and every
// caller but one omitted it, so the check degraded to "at least one Pod" for
// nine suites that run two LB replicas -- a Deployment phase that passed with
// half the data plane missing. Taking the count makes that impossible to
// express: a suite whose manifests disagree with the number here fails loudly
// instead of asserting less than it looks like it does.
func ExpectLBPodsRunning(namespace, gateway string, replicas int) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		out, err := utils.Run(exec.Command("kubectl", "get", "pods", "-n", namespace,
			"-l", fmt.Sprintf("gateway.networking.k8s.io/gateway-name=%s", gateway),
			"-o", "jsonpath={.items[*].status.phase}"))
		g.Expect(err).NotTo(HaveOccurred())
		phases := strings.Fields(strings.TrimSpace(out))
		g.Expect(phases).To(HaveLen(replicas),
			"gateway %s should have %d LB Pods, got phases %v", gateway, replicas, phases)
		for _, phase := range phases {
			g.Expect(phase).To(Equal("Running"),
				"all LB Pods for gateway %s should be Running, got %v", gateway, phases)
		}
	}).Should(Succeed())
}

// ExpectLBPodContainersReady asserts that every container of every LB Pod
// backing the gateway is Ready.
func ExpectLBPodContainersReady(namespace, gateway string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		out, err := utils.Run(exec.Command("kubectl", "get", "pods", "-n", namespace,
			"-l", fmt.Sprintf("gateway.networking.k8s.io/gateway-name=%s", gateway),
			"-o", "jsonpath={.items[*].status.containerStatuses[*].ready}"))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out).NotTo(BeEmpty(), "gateway %s should have LB Pod containers", gateway)
		g.Expect(out).NotTo(ContainSubstring("false"),
			"all LB Pod containers for gateway %s should be ready", gateway)
	}).Should(Succeed())
}

// ExpectDistributionGroupsAvailable asserts that each named DistributionGroup
// reports condition Available.
func ExpectDistributionGroupsAvailable(namespace string, groups ...string) {
	GinkgoHelper()
	for _, dg := range groups {
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "distg", dg, "-n", namespace,
				"-o", "jsonpath={.status.conditions[?(@.type=='Available')].status}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal(conditionTrue),
				"DistributionGroup %s should be Available", dg)
		}).Should(Succeed())
	}
}

// ExpectLBEndpointSlicesHaveIdentifiers asserts that the DistributionGroup has
// at least one LoadBalancerEndpointSlice and that every endpoint in them has been
// assigned a Maglev identifier. An endpoint without one cannot be programmed
// into the data plane, so this is the point where "the controller saw the
// target" becomes "the load balancer can address it".
func ExpectLBEndpointSlicesHaveIdentifiers(namespace, distributionGroup string) {
	GinkgoHelper()
	By(fmt.Sprintf("reading the LoadBalancerEndpointSlices for DistributionGroup %s", distributionGroup))
	Eventually(func(g Gomega) {
		out, err := utils.Run(exec.Command("kubectl", "get", "lbeslice", "-n", namespace,
			"-l", fmt.Sprintf("meridio-2.nordix.org/distribution-group=%s", distributionGroup),
			"-o", "json"))
		g.Expect(err).NotTo(HaveOccurred())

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
		g.Expect(utils.ParseJSON(out, &result)).To(Succeed())
		g.Expect(result.Items).NotTo(BeEmpty(),
			"no LoadBalancerEndpointSlices found for %s", distributionGroup)

		for _, slice := range result.Items {
			for _, ep := range slice.Spec.Endpoints {
				g.Expect(ep.Identifier).NotTo(BeNil(),
					"endpoint %s of %s is missing its Maglev identifier", ep.Target.Name, distributionGroup)
			}
		}
	}).Should(Succeed())
}

// ExpectENCCount asserts that exactly count EndpointNetworkConfiguration
// resources exist in the namespace -- one per target Pod.
func ExpectENCCount(namespace string, count int) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		names, err := encNames(namespace)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(names).To(HaveLen(count), "expected %d ENCs, got %v", count, names)
	}).Should(Succeed())
}

// ExpectENCsReady asserts that exactly count ENCs exist in the namespace and
// that all of them report condition Ready.
func ExpectENCsReady(namespace string, count int) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		out, err := utils.Run(exec.Command("kubectl", "get", "enc", "-n", namespace,
			"-o", "jsonpath={range .items[*]}{.status.conditions[?(@.type=='Ready')].status}{\"\\n\"}{end}"))
		g.Expect(err).NotTo(HaveOccurred())
		statuses := utils.GetNonEmptyLines(out)
		g.Expect(statuses).To(HaveLen(count), "expected %d ENCs, got %d", count, len(statuses))
		for _, status := range statuses {
			g.Expect(status).To(Equal(conditionTrue), "all ENCs should be Ready, got %v", statuses)
		}
	}).Should(Succeed())
}

// ExpectRunningPods asserts that exactly count Pods matching the label
// selector are in phase Running.
func ExpectRunningPods(namespace, label string, count int) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		names, err := runningPodNames(namespace, label)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(names).To(HaveLen(count),
			"expected %d Running Pods matching %q, got %v", count, label, names)
	}).Should(Succeed())
}

// vipReachableTimeout bounds the ICMP reachability check. The Deployment phase
// has already asserted the control plane is converged by the time a Traffic
// spec runs, so a VIP that is going to answer answers quickly.
const vipReachableTimeout = 30 * time.Second

// ExpectVIPReachable asserts that the VIP answers ICMP echo from the VPN
// gateway.
//
// Suites previously spelled this three different ways: most retried for 30s,
// two inherited the suite-wide 5 minute budget, and one asserted a single ping
// with no retry at all -- so the same check was anywhere from strict to
// flaky depending on which file it lived in.
//
// The timeout is the only override; polling stays on the suite-wide 2s default,
// which still gives fifteen attempts inside the window. This is the one helper
// here that narrows the default budget, because it is also the only one whose
// subject is expected to respond in well under a second.
func ExpectVIPReachable(vip string) {
	GinkgoHelper()
	Eventually(func() error { return Ping(vip) }).
		WithTimeout(vipReachableTimeout).
		Should(Succeed(), "VIP %s should answer ICMP ping", vip)
}

// ExpectTrafficDistributed sends nconn connections to vip:port and asserts
// that none are lost and that exactly targets distinct backends serve them.
//
// This is the standard data-path assertion. Suites that need something else --
// a specific backend included or excluded, or merely "served by someone" --
// assert on SendTraffic directly.
func ExpectTrafficDistributed(vip string, port int, protocol string, nconn, targets int) {
	GinkgoHelper()
	hosts, lost, err := SendTraffic(vip, port, protocol, nconn)
	Expect(err).NotTo(HaveOccurred(), "%s traffic to %s:%d", protocol, vip, port)
	Expect(lost).To(BeZero(), "no %s connections to %s:%d should be lost", protocol, vip, port)
	Expect(hosts).To(HaveLen(targets),
		"%s traffic to %s:%d should reach %d targets, got: %v", protocol, vip, port, targets, hosts)
}

// runningPodNames returns the names of Pods matching the label selector that
// are in phase Running.
//
// Deliberately not utils.GetPodNames: that one reports a failed kubectl as an
// empty slice, which inside an Eventually is indistinguishable from "the Pods
// are not up yet" and would report a broken cluster as a convergence timeout.
// The assertion helpers here need the error itself.
func runningPodNames(namespace, label string) ([]string, error) {
	out, err := utils.Run(exec.Command("kubectl", "get", "pods", "-n", namespace,
		"-l", label, "--field-selector=status.phase=Running",
		"-o", "jsonpath={range .items[*]}{.metadata.name}{\"\\n\"}{end}"))
	if err != nil {
		return nil, err
	}
	return utils.GetNonEmptyLines(out), nil
}

// encNames returns the names of all ENC resources in the namespace.
func encNames(namespace string) ([]string, error) {
	out, err := utils.Run(exec.Command("kubectl", "get", "enc", "-n", namespace,
		"-o", "jsonpath={range .items[*]}{.metadata.name}{\"\\n\"}{end}"))
	if err != nil {
		return nil, err
	}
	return utils.GetNonEmptyLines(out), nil
}
