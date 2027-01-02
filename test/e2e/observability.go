// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	v1 "k8s.io/api/core/v1"
	knet "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig"
	deploymentconfigapi "github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig/api"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/feature"
)

var _ = Describe("OVN Observability psample e2e", feature.Observability, func() {
	fr := wrappedTestFramework("observability")

	BeforeEach(func() {
		if !deploymentconfig.Get().IsConfigurationEnabled(deploymentconfigapi.ObservabilityConfig) {
			Skip("OVN Observability is not enabled")
		}
	})

	Context("psample end-to-end", func() {
		BeforeEach(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()

			has611, err := isKernel611OrNewer(ctx, fr, fr.ClientSet)
			Expect(err).NotTo(HaveOccurred(), "checking kernel version for psample support")
			if !has611 {
				Skip("psample requires kernel 6.11+")
			}

			// Sampling is opt-in with the ObservabilityConfig CRD: without a config no
			// ACL is ever sampled. Enable every feature these specs generate traffic for,
			// on collector set 1, which is what ovnkube-observ's --ovs-collector-id
			// default expects.
			DeferCleanup(createObservabilityConfig(
				"NetworkPolicy", "AdminNetworkPolicy", "EgressFirewall", "MulticastIsolation", "UDNIsolation"))
		})
		It("should receive samples for NetworkPolicy deny traffic", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()

			nsName := fr.Namespace.Name

			By("creating two pods")
			cmd := []string{"/bin/bash", "-c", "/agnhost netexec --http-port 8000"}
			srcPod := newAgnhostPod(nsName, "observ-psample-src", cmd...)
			srcPod = e2epod.NewPodClient(fr).CreateSync(ctx, srcPod)
			Expect(waitForACLLoggingPod(fr, nsName, srcPod.GetName())).To(Succeed())

			dstPod := newAgnhostPod(nsName, "observ-psample-dst", cmd...)
			dstPod = e2epod.NewPodClient(fr).CreateSync(ctx, dstPod)
			Expect(waitForACLLoggingPod(fr, nsName, dstPod.GetName())).To(Succeed())

			dstIP := dstPod.Status.PodIP

			By("creating a deny-all NetworkPolicy")
			policy := &knet.NetworkPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "observ-psample-deny"},
				Spec: knet.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{},
					PolicyTypes: []knet.PolicyType{knet.PolicyTypeIngress},
					Ingress:     []knet.NetworkPolicyIngressRule{},
				},
			}
			_, err := fr.ClientSet.NetworkingV1().NetworkPolicies(nsName).Create(ctx, policy, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred(), "creating deny-all NetworkPolicy for psample test")

			By("starting ovnkube-observ, generating traffic, and collecting samples")
			// Listen on both nodes: psample events may appear on src or dst node depending
			// on OVN logical flow evaluation location.
			nodeNames := []string{srcPod.Spec.NodeName}
			if srcPod.Spec.NodeName != dstPod.Spec.NodeName {
				nodeNames = append(nodeNames, dstPod.Spec.NodeName)
			}
			output := collectObservSamplesOnNodes(ctx, fr, fr.ClientSet, nodeNames, srcPod.Status.PodIP, dstIP, func() {
				_ = generateTraffic(fr, nsName, srcPod.Name, dstIP, 5)
			})

			By("verifying samples contain deny action for namespace isolation")
			// Deny-all NetworkPolicy creates NetpolNamespace owner ACLs which produce
			// "network policies isolation in namespace <ns>" messages
			Expect(output).To(ContainSubstring("Dropped by network policies isolation in namespace "+nsName),
				"expected deny sample for namespace isolation policy, got: %s", output)
			Expect(output).To(ContainSubstring(fmt.Sprintf("src=%s", srcPod.Status.PodIP)),
				"expected src IP in deny sample output")
			Expect(output).To(ContainSubstring(fmt.Sprintf("dst=%s", dstIP)),
				"expected dst IP in deny sample output")
		})

		It("should receive samples for NetworkPolicy allow traffic", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()

			nsName := fr.Namespace.Name

			By("creating two pods")
			cmd := []string{"/bin/bash", "-c", "/agnhost netexec --http-port 8000"}
			srcPod := newAgnhostPod(nsName, "observ-psample-allow-src", cmd...)
			srcPod.Labels = map[string]string{"role": "client"}
			srcPod = e2epod.NewPodClient(fr).CreateSync(ctx, srcPod)
			Expect(waitForACLLoggingPod(fr, nsName, srcPod.GetName())).To(Succeed())

			dstPod := newAgnhostPod(nsName, "observ-psample-allow-dst", cmd...)
			dstPod.Labels = map[string]string{"role": "server"}
			dstPod = e2epod.NewPodClient(fr).CreateSync(ctx, dstPod)
			Expect(waitForACLLoggingPod(fr, nsName, dstPod.GetName())).To(Succeed())

			dstIP := dstPod.Status.PodIP

			By("creating an allow NetworkPolicy")
			policy := &knet.NetworkPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "observ-psample-allow"},
				Spec: knet.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"role": "server"},
					},
					PolicyTypes: []knet.PolicyType{knet.PolicyTypeIngress},
					Ingress: []knet.NetworkPolicyIngressRule{{
						From: []knet.NetworkPolicyPeer{{
							PodSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{"role": "client"},
							},
						}},
					}},
				},
			}
			_, err := fr.ClientSet.NetworkingV1().NetworkPolicies(nsName).Create(ctx, policy, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred(), "creating allow NetworkPolicy for psample test")

			By("starting ovnkube-observ, generating traffic, and collecting samples")
			// allow-related ACL samples fire on the dst node (ingress ACL evaluated there).
			// Listen on both nodes to handle any scheduling outcome.
			allowNodeNames := []string{dstPod.Spec.NodeName}
			if srcPod.Spec.NodeName != dstPod.Spec.NodeName {
				allowNodeNames = append(allowNodeNames, srcPod.Spec.NodeName)
			}
			output := collectObservSamplesOnNodes(ctx, fr, fr.ClientSet, allowNodeNames, srcPod.Status.PodIP, dstIP, func() {
				_ = generateTraffic(fr, nsName, srcPod.Name, dstIP, 5)
			})

			By("verifying samples contain allow action for NetworkPolicy")
			Expect(output).To(ContainSubstring("Allowed by network policy observ-psample-allow in namespace "+nsName),
				"expected allow sample for NetworkPolicy, got: %s", output)
			Expect(output).To(ContainSubstring(fmt.Sprintf("src=%s", srcPod.Status.PodIP)),
				"expected src IP in allow sample output")
			Expect(output).To(ContainSubstring(fmt.Sprintf("dst=%s", dstIP)),
				"expected dst IP in allow sample output")
		})

		It("should receive samples for EgressFirewall deny traffic", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()

			nsName := fr.Namespace.Name

			denyRules, err := egressFirewallRules(fr.ClientSet)
			Expect(err).NotTo(HaveOccurred(), "fetching egress firewall deny rules")
			// Collect deny-target IPs from the rules (one per address family).
			var denyTargetIPs []string
			for _, r := range denyRules {
				denyTargetIPs = append(denyTargetIPs,
					func() string {
						if strings.Contains(r.denyCIDR, ":") {
							return "2001:db8::1"
						}
						return "1.2.3.4"
					}())
			}

			By("creating a pod")
			cmd := []string{"/bin/bash", "-c", "/agnhost netexec --http-port 8000"}
			srcPod := newAgnhostPod(nsName, "observ-psample-efw", cmd...)
			srcPod = e2epod.NewPodClient(fr).CreateSync(ctx, srcPod)
			Expect(waitForACLLoggingPod(fr, nsName, srcPod.GetName())).To(Succeed())

			By("creating an EgressFirewall")
			Expect(createEgressFirewall(nsName, denyRules)).To(Succeed())

			By("starting ovnkube-observ, generating traffic, and collecting samples")
			// ovnkube-observ filters on a single source IP, so a dual stack cluster
			// needs one capture per address family: samples for the IPv6 target carry
			// the pod's IPv6 address and would be filtered out by an IPv4 filter.
			action := "Dropped by egress firewall in namespace " + nsName
			for _, ip := range denyTargetIPs {
				srcIP := podIPOfSameFamily(srcPod, ip)
				Expect(srcIP).NotTo(BeEmpty(), "pod %s has no address in the same family as %s", srcPod.Name, ip)
				output := collectObservSamplesOnNodes(ctx, fr, fr.ClientSet, []string{srcPod.Spec.NodeName}, srcIP, "", func() {
					_ = generateTraffic(fr, nsName, srcPod.Name, ip, 5)
				}, fmt.Sprintf("dst=%s", ip))

				By("verifying samples contain deny action for EgressFirewall for " + ip)
				Expect(sampleRecordContains(output, action, ip)).To(BeTrue(),
					"expected sample record with action %q and dst=%s, got: %s", action, ip, output)
			}
		})

		It("should receive samples for AdminNetworkPolicy deny traffic", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()

			const anpName = "observ-psample-anp"
			nsName := fr.Namespace.Name

			defer func() {
				_, err := e2ekubectl.RunKubectl("default", "delete", "anp", anpName, "--ignore-not-found=true")
				Expect(err).NotTo(HaveOccurred(), "deleting AdminNetworkPolicy in defer")
			}()

			By("creating two pods")
			cmd := []string{"/bin/bash", "-c", "/agnhost netexec --http-port 8000"}
			srcPod := newAgnhostPod(nsName, "observ-psample-anp-src", cmd...)
			srcPod = e2epod.NewPodClient(fr).CreateSync(ctx, srcPod)
			Expect(waitForACLLoggingPod(fr, nsName, srcPod.GetName())).To(Succeed())

			dstPod := newAgnhostPod(nsName, "observ-psample-anp-dst", cmd...)
			dstPod = e2epod.NewPodClient(fr).CreateSync(ctx, dstPod)
			Expect(waitForACLLoggingPod(fr, nsName, dstPod.GetName())).To(Succeed())

			dstIP := dstPod.Status.PodIP
			dstCIDR := dstIP + "/32"
			if IsIPv6Cluster(fr.ClientSet) {
				dstCIDR = dstIP + "/128"
			}

			By("creating an AdminNetworkPolicy that denies egress")
			anpYaml := fmt.Sprintf(`apiVersion: policy.networking.k8s.io/v1alpha1
kind: AdminNetworkPolicy
metadata:
  name: %s
spec:
  priority: 50
  subject:
    namespaces:
      matchLabels:
        kubernetes.io/metadata.name: %s
  egress:
  - name: "deny-egress"
    action: "Deny"
    to:
    - networks:
      - %s
`, anpName, nsName, dstCIDR)

			_, err := e2ekubectl.RunKubectlInput(nsName, anpYaml, "create", "-f", "-")
			Expect(err).NotTo(HaveOccurred(), "creating deny AdminNetworkPolicy")

			By("starting ovnkube-observ, generating traffic, and collecting samples")
			// ANP egress deny: listen on both nodes as sample node depends on OVN flow placement.
			anpNodeNames := []string{srcPod.Spec.NodeName}
			if srcPod.Spec.NodeName != dstPod.Spec.NodeName {
				anpNodeNames = append(anpNodeNames, dstPod.Spec.NodeName)
			}
			output := collectObservSamplesOnNodes(ctx, fr, fr.ClientSet, anpNodeNames, srcPod.Status.PodIP, dstIP, func() {
				_ = generateTraffic(fr, nsName, srcPod.Name, dstIP, 5)
			})

			By("verifying samples contain deny action for AdminNetworkPolicy")
			Expect(output).To(ContainSubstring(fmt.Sprintf("Dropped by admin network policy %s", anpName)),
				"expected deny sample for AdminNetworkPolicy, got: %s", output)
			Expect(output).To(ContainSubstring(fmt.Sprintf("src=%s", srcPod.Status.PodIP)),
				"expected src IP in ANP deny sample output")
		})

		It("should receive samples for EgressFirewall allow traffic", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()

			nsName := fr.Namespace.Name
			rules, err := egressFirewallRules(fr.ClientSet)
			Expect(err).NotTo(HaveOccurred(), "fetching egress firewall allow rules")

			By("creating a pod")
			cmd := []string{"/bin/bash", "-c", "/agnhost netexec --http-port 8000"}
			srcPod := newAgnhostPod(nsName, "observ-psample-efw-allow", cmd...)
			srcPod = e2epod.NewPodClient(fr).CreateSync(ctx, srcPod)
			Expect(waitForACLLoggingPod(fr, nsName, srcPod.GetName())).To(Succeed())

			By("creating an EgressFirewall with allow rule")
			Expect(createEgressFirewall(nsName, rules)).To(Succeed())

			By("starting ovnkube-observ, generating traffic, and collecting samples")
			// Don't Expect inside trafficFn — it's called in an Eventually loop
			// and early iterations may fail before EgressFirewall is fully enforced.
			// One capture per address family, see the deny test for why.
			allowAction := "Allowed by egress firewall in namespace " + nsName
			for _, r := range rules {
				srcIP := podIPOfSameFamily(srcPod, r.allowIP)
				Expect(srcIP).NotTo(BeEmpty(), "pod %s has no address in the same family as %s", srcPod.Name, r.allowIP)
				output := collectObservSamplesOnNodes(ctx, fr, fr.ClientSet, []string{srcPod.Spec.NodeName}, srcIP, "", func() {
					_ = generateTraffic(fr, nsName, srcPod.Name, r.allowIP, 5)
				}, fmt.Sprintf("dst=%s", r.allowIP))

				By("verifying samples contain allow action for EgressFirewall for " + r.allowIP)
				Expect(sampleRecordContains(output, allowAction, r.allowIP)).To(BeTrue(),
					"expected sample record with action %q and dst=%s, got: %s", allowAction, r.allowIP, output)
			}
		})

		It("should receive samples for AdminNetworkPolicy pass action", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()

			const anpName = "observ-psample-anp-pass"
			nsName := fr.Namespace.Name

			defer func() {
				_, err := e2ekubectl.RunKubectl("default", "delete", "anp", anpName, "--ignore-not-found=true")
				Expect(err).NotTo(HaveOccurred(), "deleting pass AdminNetworkPolicy in defer")
			}()

			By("creating two pods")
			cmd := []string{"/bin/bash", "-c", "/agnhost netexec --http-port 8000"}
			srcPod := newAgnhostPod(nsName, "observ-psample-pass-src", cmd...)
			srcPod = e2epod.NewPodClient(fr).CreateSync(ctx, srcPod)
			Expect(waitForACLLoggingPod(fr, nsName, srcPod.GetName())).To(Succeed())

			dstPod := newAgnhostPod(nsName, "observ-psample-pass-dst", cmd...)
			dstPod = e2epod.NewPodClient(fr).CreateSync(ctx, dstPod)
			Expect(waitForACLLoggingPod(fr, nsName, dstPod.GetName())).To(Succeed())

			dstIP := dstPod.Status.PodIP
			dstCIDR := dstIP + "/32"
			if IsIPv6Cluster(fr.ClientSet) {
				dstCIDR = dstIP + "/128"
			}

			By("creating an AdminNetworkPolicy with Pass action")
			anpYaml := fmt.Sprintf(`apiVersion: policy.networking.k8s.io/v1alpha1
kind: AdminNetworkPolicy
metadata:
  name: %s
spec:
  priority: 50
  subject:
    namespaces:
      matchLabels:
        kubernetes.io/metadata.name: %s
  egress:
  - name: "pass-egress"
    action: "Pass"
    to:
    - networks:
      - %s
`, anpName, nsName, dstCIDR)

			_, err := e2ekubectl.RunKubectlInput(nsName, anpYaml, "create", "-f", "-")
			Expect(err).NotTo(HaveOccurred(), "creating pass AdminNetworkPolicy")

			By("starting ovnkube-observ, generating traffic, and collecting samples")
			passNodeNames := []string{srcPod.Spec.NodeName}
			if srcPod.Spec.NodeName != dstPod.Spec.NodeName {
				passNodeNames = append(passNodeNames, dstPod.Spec.NodeName)
			}
			output := collectObservSamplesOnNodes(ctx, fr, fr.ClientSet, passNodeNames, srcPod.Status.PodIP, dstIP, func() {
				_ = generateTraffic(fr, nsName, srcPod.Name, dstIP, 5)
			})

			By("verifying samples contain pass (delegated) action for AdminNetworkPolicy")
			Expect(output).To(ContainSubstring(fmt.Sprintf("Delegated to network policy by admin network policy %s", anpName)),
				"expected pass/delegated sample for AdminNetworkPolicy, got: %s", output)
		})

		It("should receive samples for multicast traffic", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()

			nsName := fr.Namespace.Name

			By("enabling multicast for the namespace")
			enableMulticastForNamespace(fr)

			By("creating a pod")
			cmd := []string{"/bin/bash", "-c", "/agnhost netexec --http-port 8000"}
			srcPod := newAgnhostPod(nsName, "observ-psample-mcast", cmd...)
			srcPod = e2epod.NewPodClient(fr).CreateSync(ctx, srcPod)
			Expect(waitForACLLoggingPod(fr, nsName, srcPod.GetName())).To(Succeed())

			By("starting ovnkube-observ, generating multicast traffic, and collecting samples")
			// One capture per address family, ovnkube-observ filters on a single
			// source IP. The IPv6 group has to be a transient one: the multicast
			// ACLs match ipv6DynamicMulticastMatch
			// "(ip6.dst[120..127] == 0xff && ip6.dst[116] == 1)", where bit 116 is
			// the transient flag, so a well known group such as ff05::1 matches no
			// multicast ACL at all and would never be sampled.
			for _, podIP := range srcPod.Status.PodIPs {
				srcIP := podIP.IP
				multicastIP, iface := "239.1.1.1", ""
				if strings.Contains(srcIP, ":") {
					// Pin IPv6 multicast to the pod interface so that the packet does
					// not depend on a multicast route being present.
					multicastIP, iface = "ff1e::1", "eth0"
				}

				output := collectObservSamplesOnNodes(ctx, fr, fr.ClientSet, []string{srcPod.Spec.NodeName}, srcIP, "", func() {
					// Use ping to multicast address to trigger multicast ACL evaluation.
					// Pings to a multicast group get no reply, so a non-zero exit is
					// expected; log it so a genuine send failure is visible.
					if err := generateTrafficOnInterface(fr, nsName, srcPod.Name, multicastIP, iface, 3); err != nil {
						framework.Logf("multicast traffic generation to %s: %v", multicastIP, err)
					}
				})

				By("verifying samples contain multicast message for " + multicastIP)
				Expect(output).To(ContainSubstring("cluster multicast policy"),
					"expected multicast sample for %s, got: %s", multicastIP, output)
			}
		})

		It("should receive samples for UDN isolation traffic", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()

			// The UDN CRDs are installed on every cluster, so only the deployment
			// configuration tells whether ovnkube actually reconciles them.
			if !deploymentconfig.Get().IsConfigurationEnabled(deploymentconfigapi.NetworkSegmentationConfig) {
				Skip("network segmentation is not enabled")
			}

			By("creating a namespace with UDN label")
			udnNs, err := fr.ClientSet.CoreV1().Namespaces().Create(ctx, &v1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: "observ-udn-psample-",
					Labels: map[string]string{
						RequiredUDNNamespaceLabel: "",
					},
				},
			}, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred(), "creating UDN psample namespace")
			defer func() {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				err := fr.ClientSet.CoreV1().Namespaces().Delete(cleanupCtx, udnNs.Name, metav1.DeleteOptions{})
				Expect(err).NotTo(HaveOccurred(), "deleting UDN psample namespace in cleanup")
			}()

			By("creating a primary UserDefinedNetwork")
			udnManifest := generateUserDefinedNetworkManifest(&networkAttachmentConfigParams{
				name:      "observ-udn-psample",
				namespace: udnNs.Name,
				topology:  "layer2",
				cidr:      filterCIDRsAndJoin(fr.ClientSet, "172.16.0.0/16,2014:100:200::0/60"),
				role:      "primary",
			}, fr.ClientSet)
			cleanup, err := createManifest(udnNs.Name, udnManifest)
			Expect(err).NotTo(HaveOccurred(), "creating UDN psample manifest")
			DeferCleanup(cleanup)

			By("waiting for UDN to be ready")
			Eventually(userDefinedNetworkReadyFunc(ctx, fr.DynamicClient, udnNs.Name, "observ-udn-psample"),
				10*time.Second, time.Second).Should(Succeed())

			By("creating a UDN pod to trigger isolation ACLs")
			pc := *podConfig("observ-udn-psample-pod")
			pc.namespace = udnNs.Name
			udnPod := runUDNPod(fr.ClientSet, udnNs.Name, pc, nil)

			By("getting UDN pod's default cluster network IP via network-status annotation")
			// With primary UDN, the non-default network-status entry is the cluster network.
			clusterNetStatus, err := podNetworkStatus(udnPod, func(status nadapi.NetworkStatus) bool {
				return !status.Default
			})
			Expect(err).NotTo(HaveOccurred(), "getting UDN pod network status annotation")
			Expect(clusterNetStatus).NotTo(BeEmpty(), "expected cluster network status for UDN pod")
			Expect(clusterNetStatus[0].IPs).NotTo(BeEmpty(), "expected cluster network IP for UDN pod")
			clusterNetIP := clusterNetStatus[0].IPs[0]

			By("creating a default-network pod to send traffic to the UDN pod's cluster network IP")
			// Traffic from a default-network pod to the UDN pod's cluster network IP
			// triggers the UDN isolation ingress deny ACL on the UDN pod's default network port.
			defaultNs := fr.Namespace.Name
			cmd := []string{"/bin/bash", "-c", "/agnhost netexec --http-port 8000"}
			defaultPod := newAgnhostPod(defaultNs, "observ-udn-default-sender", cmd...)
			defaultPod = e2epod.NewPodClient(fr).CreateSync(ctx, defaultPod)
			Expect(waitForACLLoggingPod(fr, defaultNs, defaultPod.GetName())).To(Succeed())

			By("starting ovnkube-observ, generating traffic, and collecting samples")
			// Collect on UDN pod's node since isolation ACL is evaluated there
			output := collectObservSamplesOnNodes(ctx, fr, fr.ClientSet, []string{udnPod.Spec.NodeName}, "", clusterNetIP, func() {
				_ = generateTraffic(fr, defaultNs, defaultPod.Name, clusterNetIP, 5)
			})

			By("verifying samples contain UDN isolation message")
			Expect(output).To(ContainSubstring("UDN isolation"),
				"expected UDN isolation sample, got: %s", output)
		})

	})

	// Unlike the psample specs, these only assert OVN NBDB state, so they do not
	// need kernel psample support nor ovnkube-observ.
	Context("ObservabilityConfig lifecycle", func() {
		It("should sample the namespace default-deny ACLs only while an ObservabilityConfig exists", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()

			nsName := fr.Namespace.Name

			By("creating a deny-all NetworkPolicy")
			policy := &knet.NetworkPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "observ-lifecycle-deny"},
				Spec: knet.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{},
					PolicyTypes: []knet.PolicyType{knet.PolicyTypeIngress},
					Ingress:     []knet.NetworkPolicyIngressRule{},
				},
			}
			_, err := fr.ClientSet.NetworkingV1().NetworkPolicies(nsName).Create(ctx, policy, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred(), "creating deny-all NetworkPolicy")

			// The namespace's default-deny ACLs are what the NetworkPolicy feature samples.
			findNetpolACLs := func(columns string) (string, error) {
				// --format=table keeps each row's columns on one line for per-ACL assertions.
				return runOVNNBCTL(fr, fr.ClientSet,
					"--data=bare", "--no-heading", "--format=table", "--columns="+columns,
					"find", "ACL",
					"external_ids:k8s.ovn.org/owner-type=NetpolNamespace",
					fmt.Sprintf("external_ids:k8s.ovn.org/name=%s", nsName),
				)
			}
			findCollectors := func() (string, error) {
				return runOVNNBCTL(fr, fr.ClientSet,
					"--data=bare", "--no-heading", "--columns=_uuid",
					"find", "Sample_Collector", "set_id=1",
				)
			}

			By("waiting for the namespace default-deny ACLs")
			// Keep one ACL's identity across the lifecycle: later assertions must see
			// this same ACL gain and lose its samples.
			var aclUUID string
			Eventually(func(g Gomega) {
				acls, err := findNetpolACLs("_uuid")
				g.Expect(err).NotTo(HaveOccurred())
				fields := strings.Fields(acls)
				g.Expect(fields).NotTo(BeEmpty(), "expected namespace default-deny ACLs to exist")
				aclUUID = fields[0]
			}, 60*time.Second, 2*time.Second).Should(Succeed())

			By("checking no ACL is sampled before an ObservabilityConfig exists")
			// A preceding psample spec deletes its ObservabilityConfig at the API
			// level only; the reconciler clears it asynchronously, so these ACLs
			// may briefly still be sampled. Establish the baseline first.
			expectUnsampled := func(g Gomega) {
				aclRows, err := findNetpolACLs("_uuid,sample_new,sample_est")
				g.Expect(err).NotTo(HaveOccurred())
				for _, row := range strings.Split(aclRows, "\n") {
					g.Expect(strings.Fields(row)).To(HaveLen(1),
						"sampling is opt-in: no ACL must be sampled without an ObservabilityConfig")
				}
			}
			Eventually(expectUnsampled, 30*time.Second, 2*time.Second).Should(Succeed())
			Consistently(expectUnsampled, 10*time.Second, 2*time.Second).Should(Succeed())

			By("creating an ObservabilityConfig")
			cleanup := createObservabilityConfig("NetworkPolicy")
			defer cleanup()

			By("waiting for the ACLs to be sampled and the collector to be created")
			Eventually(func(g Gomega) {
				collectors, err := findCollectors()
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(collectors).NotTo(BeEmpty(),
					"expected a Sample_Collector with set_id 1 to be created")

				// Every ACL must reference a Sample in both sample columns, and that Sample
				// must reference the configured collector. _uuid keeps every row non-empty,
				// so a partially sampled ACL set cannot pass.
				aclRows, err := findNetpolACLs("_uuid,sample_new,sample_est")
				g.Expect(err).NotTo(HaveOccurred())
				sampleUUIDs := map[string]struct{}{}
				aclUUIDs := []string{}
				for _, row := range strings.Split(aclRows, "\n") {
					fields := strings.Fields(row)
					g.Expect(fields).To(HaveLen(3),
						"each default-deny ACL must reference a Sample in sample_new and sample_est")
					aclUUIDs = append(aclUUIDs, fields[0])
					sampleUUIDs[fields[1]] = struct{}{}
					sampleUUIDs[fields[2]] = struct{}{}
				}
				g.Expect(aclUUIDs).To(ContainElement(aclUUID),
					"the ACL captured before must still exist and be sampled")
				collectorUUIDs := map[string]struct{}{}
				for _, uuid := range strings.Fields(collectors) {
					collectorUUIDs[uuid] = struct{}{}
				}
				sampleRows, err := runOVNNBCTL(fr, fr.ClientSet, "--data=bare", "--no-heading",
					"--format=table", "--columns=_uuid,collectors", "find", "Sample")
				g.Expect(err).NotTo(HaveOccurred())
				sampleCollectors := map[string][]string{}
				for _, row := range strings.Split(sampleRows, "\n") {
					if fields := strings.Fields(row); len(fields) > 0 {
						sampleCollectors[fields[0]] = fields[1:]
					}
				}
				for sampleUUID := range sampleUUIDs {
					found := false
					for _, uuid := range sampleCollectors[sampleUUID] {
						if _, ok := collectorUUIDs[uuid]; ok {
							found = true
							break
						}
					}
					g.Expect(found).To(BeTrue(),
						"the ACLs' Sample must reference the collector of the ObservabilityConfig")
				}
			}, 60*time.Second, 2*time.Second).Should(Succeed())

			By("deleting the ObservabilityConfig")
			cleanup()

			By("waiting for the samples to be detached and the collector removed")
			Eventually(func(g Gomega) {
				aclRows, err := findNetpolACLs("_uuid,sample_new,sample_est")
				g.Expect(err).NotTo(HaveOccurred())
				aclUUIDs := []string{}
				for _, row := range strings.Split(aclRows, "\n") {
					fields := strings.Fields(row)
					g.Expect(fields).To(HaveLen(1),
						"expected the ACLs to keep existing without Sample references")
					aclUUIDs = append(aclUUIDs, fields[0])
				}
				g.Expect(aclUUIDs).To(ContainElement(aclUUID),
					"the ACL captured before must still exist after the samples are detached")
				collectors, err := findCollectors()
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(collectors).To(BeEmpty(),
					"expected the Sample_Collector to be removed once unreferenced")
			}, 60*time.Second, 2*time.Second).Should(Succeed())
		})
	})
})

// createObservabilityConfig creates a cluster-wide ObservabilityConfig enabling the given
// features at 100% probability, using collector set 1 (the ID ovnkube-observ's
// --ovs-collector-id default expects). The returned function deletes the config.
func createObservabilityConfig(features ...string) func() {
	featureLines := make([]string, 0, len(features))
	for _, feature := range features {
		featureLines = append(featureLines, fmt.Sprintf("  - feature: %s\n    probability: 100", feature))
	}
	manifest := fmt.Sprintf(`apiVersion: k8s.ovn.org/v1alpha1
kind: ObservabilityConfig
metadata:
  name: e2e-observability
spec:
  collectorID: 1
  features:
%s
`, strings.Join(featureLines, "\n"))

	// apply is idempotent, so a config left behind by an aborted run cannot fail the setup.
	_, err := e2ekubectl.NewKubectlCommand("default", "apply", "-f", "-").
		WithStdinData(manifest).
		WithTimeout(time.After(time.Minute)).
		Exec()
	Expect(err).NotTo(HaveOccurred(), "creating ObservabilityConfig")

	return func() {
		// Fresh deadline: the cleanup runs after the spec body, so a deadline
		// captured at creation time may already have elapsed.
		_, err := e2ekubectl.NewKubectlCommand("default", "delete", "observabilityconfig",
			"e2e-observability", "--ignore-not-found=true").
			WithTimeout(time.After(time.Minute)).
			Exec()
		Expect(err).NotTo(HaveOccurred(), "deleting ObservabilityConfig")
	}
}

// isKernel611OrNewer checks if the kernel version is 6.11 or newer (required for psample).
// Runs uname -r inside an ovnkube-node pod to check the host kernel version.
func isKernel611OrNewer(ctx context.Context, f *framework.Framework, cs clientset.Interface) (bool, error) {
	ovnNamespace := deploymentconfig.Get().OVNKubernetesNamespace()

	pods, err := cs.CoreV1().Pods(ovnNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=ovnkube-node",
	})
	if err != nil {
		return false, fmt.Errorf("failed to list ovnkube-node pods: %w", err)
	}
	if len(pods.Items) == 0 {
		return false, fmt.Errorf("no ovnkube-node pod found in namespace %s", ovnNamespace)
	}

	nodePod := &pods.Items[0]
	output, _, err := ExecCommandInContainerWithFullOutput(f, ovnNamespace, nodePod.Name, "nb-ovsdb", "uname", "-r")
	if err != nil {
		return false, fmt.Errorf("failed to get kernel version: %w", err)
	}

	kernelVersion := strings.TrimSpace(output)
	// Parse version like "6.11.0-linuxkit" -> major=6, minor=11
	parts := strings.Split(kernelVersion, ".")
	if len(parts) < 2 {
		return false, fmt.Errorf("unexpected kernel version format: %s", kernelVersion)
	}
	var major, minor int
	_, err = fmt.Sscanf(parts[0]+"."+parts[1], "%d.%d", &major, &minor)
	if err != nil {
		return false, fmt.Errorf("failed to parse kernel version %s: %w", kernelVersion, err)
	}
	return major > 6 || (major == 6 && minor >= 11), nil
}

// findOVNKubeNodePod finds a running ovnkube-node pod on the same node as the given pod.
func findOVNKubeNodePod(ctx context.Context, cs clientset.Interface, ovnNamespace, nodeName string) (*v1.Pod, error) {
	pods, err := cs.CoreV1().Pods(ovnNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=ovnkube-node",
		FieldSelector: "spec.nodeName=" + nodeName,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list ovnkube-node pods: %w", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase == v1.PodRunning {
			return pod, nil
		}
	}
	return nil, fmt.Errorf("no running ovnkube-node pod found on node %s", nodeName)
}

// collectObservSamplesOnNodes runs ovnkube-observ on multiple nodes, starting all
// instances simultaneously, then polls all output files until combined output contains
// "OVN-K message" and all mustContain strings. Pass dst= strings to wait for all
// address families on dual-stack clusters.
func collectObservSamplesOnNodes(ctx context.Context, f *framework.Framework, cs clientset.Interface, nodeNames []string, srcIP, dstIP string, trafficFn func(), mustContain ...string) string {
	ovnNamespace := deploymentconfig.Get().OVNKubernetesNamespace()

	type nodeState struct {
		pod        *v1.Pod
		outputFile string
		pid        string
	}
	states := make([]nodeState, 0, len(nodeNames))

	observCmd := "/usr/bin/ovnkube-observ --enable-enrichment=true --add-ovs-collector"
	if srcIP != "" {
		observCmd += " --filter-src-ip=" + srcIP
	}
	if dstIP != "" {
		observCmd += " --filter-dst-ip=" + dstIP
	}

	// Start ovnkube-observ on all nodes, capturing the PID for precise cleanup.
	for _, nodeName := range nodeNames {
		nodePod, err := findOVNKubeNodePod(ctx, cs, ovnNamespace, nodeName)
		Expect(err).NotTo(HaveOccurred(), "finding ovnkube-node pod on node %s", nodeName)
		outputFile := fmt.Sprintf("/tmp/observ-samples-%d-%s.log", time.Now().UnixNano(), nodeName)
		// Start the process and echo its PID to stdout so we can capture it.
		startCmd := []string{"/bin/sh", "-c",
			fmt.Sprintf("nohup timeout 60 %s > %s 2>&1 & echo $!", observCmd, outputFile),
		}
		pidOut, _, err := ExecCommandInContainerWithFullOutput(f, ovnNamespace, nodePod.Name, "nb-ovsdb", startCmd...)
		Expect(err).NotTo(HaveOccurred(), "starting ovnkube-observ on node")
		pid := strings.TrimSpace(pidOut)
		states = append(states, nodeState{pod: nodePod, outputFile: outputFile, pid: pid})
		defer func(pod *v1.Pod, file, pid string) {
			// Kill only this specific process by PID to avoid affecting parallel tests.
			cleanupCmd := []string{"/bin/sh", "-c",
				fmt.Sprintf("kill %s 2>/dev/null; rm -f %s", pid, file)}
			_, _, _ = ExecCommandInContainerWithFullOutput(f, ovnNamespace, pod.Name, "nb-ovsdb", cleanupCmd...)
		}(nodePod, outputFile, pid)
	}

	// Wait for all instances to start, checking by PID.
	for _, st := range states {
		st := st
		Eventually(func() bool {
			out, _, err := ExecCommandInContainerWithFullOutput(f, ovnNamespace, st.pod.Name, "nb-ovsdb",
				"/bin/sh", "-c", fmt.Sprintf("kill -0 %s 2>/dev/null && echo running", st.pid))
			return err == nil && strings.Contains(out, "running")
		}, 10*time.Second, 1*time.Second).Should(BeTrue(), "ovnkube-observ did not start on node %s", st.pod.Spec.NodeName)
	}

	// Poll all output files until combined output contains "OVN-K message" for
	// every required destination string. This ensures dual-stack tests wait for
	// both IPv4 and IPv6 samples rather than stopping after the first family.
	var combinedOutput string
	Eventually(func() bool {
		trafficFn()
		var allOutput strings.Builder
		for _, st := range states {
			out, _, err := ExecCommandInContainerWithFullOutput(f, ovnNamespace, st.pod.Name, "nb-ovsdb",
				"cat", st.outputFile)
			if err == nil {
				allOutput.WriteString(out)
			}
		}
		combinedOutput = allOutput.String()
		if !strings.Contains(combinedOutput, "OVN-K message") {
			return false
		}
		for _, required := range mustContain {
			if !strings.Contains(combinedOutput, required) {
				return false
			}
		}
		return true
	}, 60*time.Second, 3*time.Second).Should(BeTrue(),
		"ovnkube-observ did not produce required enriched sample output on any node")

	framework.Logf("ovnkube-observ combined output:\n%s", combinedOutput)
	return combinedOutput
}

// egressFirewallRule holds a single allow+deny pair for one address family.
type egressFirewallRule struct {
	allowIP  string
	mask     string
	denyCIDR string
}

// createEgressFirewall creates an EgressFirewall using RunKubectlInput to avoid
// writing a shared file on disk, which would cause races in parallel test specs.
// rules must contain at least one entry; pass two entries for dual-stack clusters.
func createEgressFirewall(ns string, rules []egressFirewallRule) error {
	// All Allow rules must precede Deny rules — EgressFirewall uses first-match
	// semantics. Interleaving would cause IPv6 traffic to hit an IPv4 Deny rule first.
	var egress strings.Builder
	for _, r := range rules {
		egress.WriteString(fmt.Sprintf(`  - type: Allow
    to:
      cidrSelector: %s/%s
`, r.allowIP, r.mask))
	}
	for _, r := range rules {
		egress.WriteString(fmt.Sprintf(`  - type: Deny
    to:
      cidrSelector: %s
`, r.denyCIDR))
	}
	yaml := fmt.Sprintf(`apiVersion: k8s.ovn.org/v1
kind: EgressFirewall
metadata:
  name: default
  namespace: %s
spec:
  egress:
%s`, ns, egress.String())
	_, err := e2ekubectl.RunKubectlInput(ns, yaml, "create", "-f", "-")
	if err != nil {
		return fmt.Errorf("creating EgressFirewall in namespace %s: %w", ns, err)
	}
	return nil
}

// egressFirewallRules returns the appropriate rules for the cluster's IP families.
// Allow IPs are derived from node gateway next-hops via the l3-gateway-config
// annotation — provider-neutral, works on any cluster topology.
// Returns an error if node list fails so callers can propagate it rather than
// silently testing only one address family.
// podIPOfSameFamily returns the pod address belonging to the same address family
// as dstIP, or an empty string when the pod has none. ovnkube-observ filters on a
// single source IP, so each address family needs the matching pod address.
func podIPOfSameFamily(pod *v1.Pod, dstIP string) string {
	wantIPv6 := strings.Contains(dstIP, ":")
	for _, podIP := range pod.Status.PodIPs {
		if strings.Contains(podIP.IP, ":") == wantIPv6 {
			return podIP.IP
		}
	}
	return ""
}

func egressFirewallRules(cs clientset.Interface) ([]egressFirewallRule, error) {
	nodes, err := cs.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing nodes to get gateway IPs: %w", err)
	}
	if len(nodes.Items) == 0 {
		return nil, fmt.Errorf("no nodes found in cluster")
	}
	gwCfg, err := util.ParseNodeL3GatewayAnnotation(&nodes.Items[0])
	if err != nil {
		return nil, fmt.Errorf("parsing l3-gateway-config annotation: %w", err)
	}
	if len(gwCfg.NextHops) == 0 {
		return nil, fmt.Errorf("no next-hops in l3-gateway-config annotation")
	}

	var rules []egressFirewallRule
	for _, nh := range gwCfg.NextHops {
		ip := nh.String()
		if strings.Contains(ip, ":") {
			rules = append(rules, egressFirewallRule{allowIP: ip, mask: "128", denyCIDR: "::/0"})
		} else {
			rules = append(rules, egressFirewallRule{allowIP: ip, mask: "32", denyCIDR: "0.0.0.0/0"})
		}
	}
	return rules, nil
}

// sampleRecordContains returns true if the combined ovnkube-observ output contains
// a single sample record where both the action substring and dst=ip appear together.
// Records are separated by blank lines; action and dst appear on consecutive lines
// within the same record. This prevents a passing IPv4 action masking a broken IPv6
// path when assertions are run against concatenated multi-record output.
func sampleRecordContains(output, action, dstIP string) bool {
	// Split on blank lines to get individual sample records.
	records := strings.Split(output, "\n\n")
	target := fmt.Sprintf("dst=%s", dstIP)
	for _, record := range records {
		if strings.Contains(record, action) && strings.Contains(record, target) {
			return true
		}
	}
	return false
}

// generateTraffic sends ping packets from srcPod to dstIP to trigger ACL sampling.
// Returns error if ping fails unexpectedly (use for allow rules).
// For deny rules, expect ping to fail.
func generateTraffic(f *framework.Framework, namespace, srcPodName, dstIP string, count int) error {
	return generateTrafficOnInterface(f, namespace, srcPodName, dstIP, "", count)
}

// generateTrafficOnInterface pings dstIP, optionally pinned to an interface with
// ping -I, which makes the egress interface explicit for multicast destinations
// instead of relying on the pod routing table. The ping output is part of the
// error: a destination that gets no reply makes ping exit non-zero, so callers
// log it to tell "nothing was sent" from "sent, no reply".
func generateTrafficOnInterface(f *framework.Framework, namespace, srcPodName, dstIP, iface string, count int) error {
	cmd := []string{"ping", "-c", fmt.Sprintf("%d", count), "-W", "1"}
	if iface != "" {
		cmd = append(cmd, "-I", iface)
	}
	cmd = append(cmd, dstIP)
	stdout, stderr, err := ExecCommandInContainerWithFullOutput(f, namespace, srcPodName, "", cmd...)
	if err != nil {
		return fmt.Errorf("ping from %s/%s to %s: %w (stdout: %s, stderr: %s)",
			namespace, srcPodName, dstIP, err, stdout, stderr)
	}
	return nil
}
