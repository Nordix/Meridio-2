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
	. "github.com/onsi/ginkgo/v2"

	e2eutils "github.com/nordix/meridio-2/test/e2e/utils"
)

var ipv4SimpleTestCase = suiteTestCase{
	name:           "IPv4 Simple",
	namespace:      "e2e-ipv4-simple",
	targetApp:      "target-m",
	targetReplicas: 2,
	suiteLabel:     labelSuiteIPv4Simple,
	familyLabel:    labelIPv4,
	dir:            "ipv4-simple",
	gateways: []gwTestCase{
		{name: "gw-m1", vip: "40.0.0.1", targets: 2, dgName: "dg-m1"},
	},
}

// The ipv4-simple topology is deployed on its own but reused by six suites:
// any-port, bgp, low-mtu, non-default-bgp, resiliency and traffic-exclusion.
// Each of those asserts only the preconditions its own scenario needs, and the
// union across all six covered four of the nine preliminary checks -- ENC count
// and readiness, LB container readiness and Gateway status.addresses were never
// asserted for this namespace. Deployment health rested on the Makefile's
// pod-readiness gate, which does not inspect Meridio's own resources, so a
// missing ENC first surfaced as a traffic spec reporting the wrong number of
// targets.
//
// This suite asserts the Deployment phase only; the traffic behaviour of the
// topology is what the consuming suites exist to test.
//
// Deliberately not Serial. Ginkgo runs Serial specs on a single process after
// every parallel spec has finished, and the disruptive consumers are all Serial
// (bgp scales the target to 0, traffic-exclusion flips readiness, resiliency
// kills the LB process). Staying parallel means this asserts the freshly
// deployed state before anything disturbs it.
var _ = Describe("IPv4 Simple", Label(labelSuiteIPv4Simple, labelIPv4), Ordered, func() {
	e2eutils.DumpDiagnosticsOnFailure(ipv4SimpleTestCase.diagnostics())

	defineDeploymentPhase(ipv4SimpleTestCase)
})
