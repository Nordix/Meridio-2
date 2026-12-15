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
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	meridio2v1alpha1 "github.com/nordix/meridio-2/api/v1alpha1"
	e2eutils "github.com/nordix/meridio-2/test/e2e/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Pod Cache Label", Label(labelSuitePodCacheLabel, labelIPv4), Ordered, func() {
	const (
		namespace         = "e2e-pod-cache-label"
		gatewayName       = "gw-pcl"
		distributionGroup = "dg-pcl"
		vip               = "50.0.0.1"
		targetApp         = "target-pcl"
		cacheLabel        = "meridio-2.nordix.org/managed"
		cacheLabelV       = "true"

		// From suites/pod-cache-label: gateway.yaml runs one LB replica, and
		// targets.yaml runs two target Pods, a labeled and an unlabeled one,
		// of which only the labeled one gets an ENC.
		lbReplicas     = 1
		targetReplicas = 2
		encCount       = 1
	)

	var (
		k8sClient      client.Client
		clientset      *kubernetes.Clientset
		labeledPodName string
	)

	e2eutils.DumpDiagnosticsOnFailure(e2eutils.DataPlaneDiagnostics{
		Namespace:   namespace,
		Gateways:    map[string][]string{gatewayName: {distributionGroup}},
		TargetLabel: "app=" + targetApp,
	})

	BeforeEach(func() {
		config, err := clientcmd.BuildConfigFromFlags("", clientcmd.RecommendedHomeFile)
		Expect(err).NotTo(HaveOccurred())

		scheme := runtime.NewScheme()
		Expect(meridio2v1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(appsv1.AddToScheme(scheme)).To(Succeed())

		k8sClient, err = client.New(config, client.Options{Scheme: scheme})
		Expect(err).NotTo(HaveOccurred())

		clientset, err = kubernetes.NewForConfig(config)
		Expect(err).NotTo(HaveOccurred())
	})

	Context("Deployment", func() {
		It("should have the Gateway Accepted", func() {
			e2eutils.ExpectGatewayCondition(namespace, gatewayName, "Accepted")
		})

		It("should have the Gateway Programmed", func() {
			e2eutils.ExpectGatewayCondition(namespace, gatewayName, "Programmed")
		})

		It(fmt.Sprintf("should deploy %s", countOf(lbReplicas, "LB Pod")), func() {
			e2eutils.ExpectLBPodsRunning(namespace, gatewayName, lbReplicas)
		})

		It("should have all LB Pod containers ready", func() {
			e2eutils.ExpectLBPodContainersReady(namespace, gatewayName)
		})

		// Label only: whether the LB Pods are up is asserted by the two specs
		// above, so a failure here means the label is missing, not that the
		// Pods are.
		It("should have the cache label on the LB Deployment Pods", func() {
			ctx := context.Background()

			By("reading the labels of every LB Pod for the gateway")
			Eventually(func(g Gomega) {
				pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
					LabelSelector: fmt.Sprintf("gateway.networking.k8s.io/gateway-name=%s", gatewayName),
				})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(pods.Items).NotTo(BeEmpty(), "no LB Pods found for %s", gatewayName)
				for _, pod := range pods.Items {
					g.Expect(pod.Labels).To(HaveKeyWithValue(cacheLabel, cacheLabelV),
						"LB Pod %s should carry the cache label", pod.Name)
				}
			}).Should(Succeed())
		})

		It("should populate Gateway status.addresses with the VIP", func() {
			e2eutils.ExpectGatewayAddresses(namespace, gatewayName, vip)
		})

		It("should have the DistributionGroup Available", func() {
			e2eutils.ExpectDistributionGroupsAvailable(namespace, distributionGroup)
		})

		// One ENC for two target Pods: only the labeled one is in the
		// controller's Pod cache. The per-Pod presence/absence specs below say
		// which Pod; this one says there is nothing else, e.g. no ENC leaking
		// through for the unlabeled Pod under another name.
		It(fmt.Sprintf("should create %s, for the labeled target Pod only", countOf(encCount, "ENC")), func() {
			e2eutils.ExpectENCCount(namespace, encCount)
		})

		It("should create LoadBalancerEndpointSlices with Maglev IDs for the DistributionGroup", func() {
			e2eutils.ExpectLBEndpointSlicesHaveIdentifiers(namespace, distributionGroup)
		})

		It(fmt.Sprintf("should have %s running with a sidecar", countOf(targetReplicas, "target Pod")), func() {
			e2eutils.ExpectRunningPods(namespace, "app="+targetApp, targetReplicas)
		})

		It("should have all ENCs Ready", func() {
			e2eutils.ExpectENCsReady(namespace, encCount)
		})

		It("should create an ENC with non-empty next-hops for a labeled app Pod", func() {
			ctx := context.Background()

			By("waiting for the labeled app Pod to be Running")
			Eventually(func() bool {
				pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
					LabelSelector: "variant=labeled",
				})
				if err != nil || len(pods.Items) == 0 {
					return false
				}
				labeledPodName = pods.Items[0].Name
				return pods.Items[0].Status.Phase == corev1.PodRunning
			}).Should(BeTrue(),
				"Labeled app Pod should be Running")

			By("verifying its ENC exists with non-empty next-hops")
			Eventually(func() bool {
				enc := &meridio2v1alpha1.EndpointNetworkConfiguration{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Name: labeledPodName, Namespace: namespace,
				}, enc); err != nil {
					return false
				}
				for _, gw := range enc.Spec.Gateways {
					for _, domain := range gw.Domains {
						if len(domain.NextHops) > 0 {
							return true
						}
					}
				}
				return false
			}).Should(BeTrue(),
				"ENC should exist for labeled Pod with non-empty next-hops")
		})

		It("should not create an ENC for an unlabeled app Pod", func() {
			ctx := context.Background()

			By("waiting for the unlabeled app Pod to be Running")
			var unlabeledPodName string
			Eventually(func() bool {
				pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
					LabelSelector: "variant=unlabeled",
				})
				if err != nil || len(pods.Items) == 0 {
					return false
				}
				unlabeledPodName = pods.Items[0].Name
				return pods.Items[0].Status.Phase == corev1.PodRunning
			}).Should(BeTrue(),
				"Unlabeled app Pod should be Running")

			By("verifying no ENC is created for it")
			Consistently(func() error {
				enc := &meridio2v1alpha1.EndpointNetworkConfiguration{}
				return k8sClient.Get(ctx, types.NamespacedName{
					Name: unlabeledPodName, Namespace: namespace,
				}, enc)
			}).WithTimeout(10*time.Second).WithPolling(2*time.Second).ShouldNot(Succeed(),
				"ENC should NOT be created for unlabeled Pod")
		})

	})

	Context("Traffic", func() {
		It("should answer ICMP ping on the VIP", func() {
			e2eutils.ExpectVIPReachable(vip)
		})

		It("should distribute TCP traffic only to the labeled target", func() {
			Expect(e2eutils.VerifyTraffic(e2eutils.TrafficExpectation{
				VIP:           vip,
				Protocol:      "tcp",
				Port:          5000,
				Connections:   50,
				ExpectedHosts: []string{labeledPodName},
			})).To(Succeed())
		})

	})
})
