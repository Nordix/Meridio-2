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

// Each gateway also advertises an IPv6 VIP (fd00:cafe:2::1 and ::2). The
// dual-stack-simple suite asserts both families for its own gateway; here the
// IPv4 VIP is enough to catch "status.addresses was never populated".
var sharedAppnetworkDSTestCase = suiteTestCase{
	name:           "Shared App Network Dual Stack",
	namespace:      "e2e-shared-appnetwork-ds",
	targetApp:      "target-bds",
	targetReplicas: 2,
	lbReplicas:     2,
	suiteLabel:     labelSuiteSharedAppnetworkDS,
	familyLabel:    labelDualStack,
	dir:            "shared-appnetwork-ds",
	gateways: []gwTestCase{
		{name: "gw-bds1", vip: "20.0.0.1", targets: 2, dgName: "dg-bds1"},
		{name: "gw-bds2", vip: "20.0.0.2", targets: 2, dgName: "dg-bds2"},
	},
}

// The shared-appnetwork-ds topology is deployed on its own but reused by the
// scaling and node-drain suites, which rewrite the endpoint set rather than
// assert the deployed baseline. Nothing asserted the topology had converged in
// the first place.
//
// This suite asserts the Deployment phase only; the traffic and disruption
// behaviour is what the consuming suites exist to test.
//
// Deliberately not Serial. Ginkgo runs Serial specs on a single process after
// every parallel spec has finished, and both consumers are Serial, so staying
// parallel means this asserts the freshly deployed state before either of them
// scales the targets or drains a node.
var _ = Describe("Shared App Network Dual Stack", Label(labelSuiteSharedAppnetworkDS, labelDualStack), Ordered, func() {
	e2eutils.DumpDiagnosticsOnFailure(sharedAppnetworkDSTestCase.diagnostics())

	defineDeploymentPhase(sharedAppnetworkDSTestCase)
})
