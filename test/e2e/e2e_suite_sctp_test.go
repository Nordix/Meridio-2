//go:build e2e

package e2e

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	e2eutils "github.com/nordix/meridio-2/test/e2e/utils"
)

var sctpTestCases = []suiteTestCase{
	{
		name:           "SCTP Multihoming",
		namespace:      "e2e-sctp-multihoming",
		targetApp:      "sctp-target",
		targetReplicas: 1,
		lbReplicas:     2,
		suiteLabel:     labelSuiteSCTPMultihoming,
		familyLabel:    labelIPv4,
		dir:            "sctp-multihoming",
		gateways: []gwTestCase{
			{name: "sctp-gw1", vip: "30.0.0.1", targets: 1, dgName: "sctp-dg1"},
			{name: "sctp-gw2", vip: "30.0.0.2", targets: 1, dgName: "sctp-dg2"},
		},
	},
}

func init() {
	for _, suite := range sctpTestCases {
		Describe(suite.name, Label(suite.suiteLabel, suite.familyLabel), Ordered, func() {
			e2eutils.DumpDiagnosticsOnFailure(suite.diagnostics())

			defineDeploymentPhase(suite)

			Context("Traffic", func() {
				BeforeAll(func() {
					By("waiting for BGP routes to propagate to VPN gateway")
					for _, gw := range suite.gateways {
						Eventually(func() error { return e2eutils.Ping(gw.vip) }).Should(Succeed())
					}
				})

				for _, gw := range suite.gateways {
					It(fmt.Sprintf("[%s] should answer ICMP ping on the VIP", gw.name), func() {
						e2eutils.ExpectVIPReachable(gw.vip)
					})
				}

				It("should maintain zero SCTP loss with saturated bidirectional traffic", func() {
					By("running NetPerfMeter SCTP test for 30 seconds")

					// Start NetPerfMeter in background
					done := make(chan *e2eutils.NetPerfMeterResult, 1)
					errCh := make(chan error, 1)

					go func() {
						result, err := e2eutils.RunNetPerfMeterClient(e2eutils.NetPerfMeterConfig{
							Target:     suite.gateways[0].vip + ":9000",
							LocalAddrs: []string{"200.100.0.100", "200.100.1.100"},
							Protocol:   "sctp",
							Duration:   30,
							FrameRate:  "const0",
							FrameSize:  "const1400",
						})
						done <- result
						if err != nil {
							errCh <- err
						}
					}()

					By("waiting for SCTP association to establish")
					var details string
					Eventually(func(g Gomega) {
						found, d, err := e2eutils.CheckSCTPAssociationWithVIPs(
							9000,
							[]string{"200.100.0.100", "200.100.1.100"},
							[]string{suite.gateways[0].vip, suite.gateways[1].vip},
						)
						g.Expect(err).NotTo(HaveOccurred())
						g.Expect(found).To(BeTrue(), "SCTP association not found with all local addresses and VIPs")
						details = d
					}).Should(Succeed())
					GinkgoWriter.Printf("SCTP association found:\n%s\n", details)

					By("waiting for NetPerfMeter to complete")
					var result *e2eutils.NetPerfMeterResult
					select {
					case result = <-done:
						GinkgoWriter.Printf("NetPerfMeter completed\n")
					case <-time.After(35 * time.Second):
						Fail("NetPerfMeter timed out")
					}

					By("validating zero packet and frame loss")
					GinkgoWriter.Printf("NetPerfMeter results:\n")
					GinkgoWriter.Printf("  Transmitted: %d bytes\n", result.TransmittedBytes)
					GinkgoWriter.Printf("  Received: %d bytes\n", result.ReceivedBytes)
					GinkgoWriter.Printf("  Packet Loss: %d\n", result.PacketLoss)
					GinkgoWriter.Printf("  Frame Loss: %d\n", result.FrameLoss)

					Expect(result.TransmittedBytes).To(BeNumerically(">", 0))
					Expect(result.ReceivedBytes).To(BeNumerically(">", 0))
					Expect(result.PacketLoss).To(Equal(0))
					Expect(result.FrameLoss).To(Equal(0))
				})
			})
		})
	}
}
