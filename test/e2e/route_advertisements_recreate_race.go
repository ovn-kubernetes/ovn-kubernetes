// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"maps"
	"net"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/feature"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/kubevirt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = ginkgo.Describe("Kubevirt Virtual Machines: advertised Layer2 CUDN startup", feature.RouteAdvertisements, ginkgo.Serial, func() {
	f := wrappedTestFramework("bgp-layer2-vm")
	f.SkipNamespaceCreation = true

	ginkgo.It("preserves external connectivity while VMs start", ginkgo.SpecTimeout(12*time.Minute), func(ctx ginkgo.SpecContext) {
		crClient, err := newControllerRuntimeClient()
		framework.ExpectNoError(err, "create the KubeVirt API client")
		virtClient, err := kubevirt.NewClient("/tmp")
		framework.ExpectNoError(err, "initialize virtctl")

		ns, err := f.CreateNamespace(ctx, f.BaseName, map[string]string{RequiredUDNNamespaceLabel: ""})
		framework.ExpectNoError(err, "create the primary UDN namespace")
		f.Namespace = ns
		subnets := reserveAdvertisedLayer2Subnets(ctx, f)

		ginkgo.By("creating the CUDN and its RouteAdvertisements without waiting between them")
		createStartupLayer2CUDN(ctx, f, ns.Name, subnets)
		raClient := createStartupRouteAdvertisements(ctx, f, ns.Name)

		labels := map[string]string{"app": "vm-churn"}
		_, err = f.ClientSet.CoreV1().Services(ns.Name).Create(ctx, &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "vm-churn"},
			Spec: corev1.ServiceSpec{
				ClusterIP: corev1.ClusterIPNone,
				Selector:  labels,
				Ports:     []corev1.ServicePort{{Name: "http", Port: 8080}},
			},
		}, metav1.CreateOptions{})
		framework.ExpectNoError(err, "create the headless VM Service")

		ginkgo.DeferCleanup(func(ctx context.Context) {
			selector := crclient.MatchingLabels(labels)
			err := crClient.DeleteAllOf(ctx, &kubevirtv1.VirtualMachine{}, crclient.InNamespace(ns.Name), selector)
			framework.ExpectNoError(err, "delete test VMs in %s", ns.Name)
			gomega.Eventually(ctx, func(ctx context.Context) (int, error) {
				pods, err := f.ClientSet.CoreV1().Pods(ns.Name).List(ctx,
					metav1.ListOptions{LabelSelector: "kubevirt.io=virt-launcher"})
				if err != nil {
					return 0, err
				}
				return len(pods.Items), nil
			}, 2*time.Minute, time.Second).Should(gomega.BeZero(), "wait for launcher pods to release the CUDN")
		}, ginkgo.NodeTimeout(3*time.Minute))

		ginkgo.By("starting VMs while network setup is in progress")
		var vmNames []string
		for i := range 8 {
			vm := composeFedoraWithTestToolingVM(ns.Name, labels, nil, nil,
				kubevirtv1.NetworkSource{Pod: &kubevirtv1.PodNetwork{}},
				"#cloud-config\npassword: fedora\nchpasswd: { expire: False }\n",
				"version: 2\nethernets:\n  eth0:\n    dhcp4: true\n    dhcp6: true\n")
			vm.Name = fmt.Sprintf("vm-churn-%d", i)
			// The helper labels the instance template. DeleteAllOf selects the VM itself.
			vm.Labels = maps.Clone(labels)
			vm.Spec.Template.Spec.TerminationGracePeriodSeconds = ptr.To[int64](5)
			vm.Spec.Template.Spec.Affinity = &corev1.Affinity{
				PodAntiAffinity: &corev1.PodAntiAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
						Weight: 1,
						PodAffinityTerm: corev1.PodAffinityTerm{
							LabelSelector: &metav1.LabelSelector{MatchLabels: labels},
							TopologyKey:   corev1.LabelHostname,
						},
					}},
				},
			}
			gomega.Eventually(ctx, func(ctx context.Context) error {
				err := crClient.Create(ctx, vm)
				if apierrors.IsAlreadyExists(err) {
					return nil
				}
				return err
			}, time.Minute, time.Second).Should(gomega.Succeed(), "create VM %s", vm.Name)
			vmNames = append(vmNames, vm.Name)
		}

		gomega.Eventually(ctx, routeAdvertisementsReadyFunc(ctx, *raClient, ns.Name), 2*time.Minute, time.Second).
			Should(gomega.Succeed(), "wait for RouteAdvertisements %s to be accepted", ns.Name)
		serverIPs := getBGPServerContainerIPs(f)

		ginkgo.By("identifying the nodes hosting the running VMs")
		hosts := sets.New[string]()
		instances := make([]*kubevirtv1.VirtualMachineInstance, 0, len(vmNames))
		for _, vmName := range vmNames {
			vmi := &kubevirtv1.VirtualMachineInstance{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: vmName}}
			gomega.Eventually(ctx, func(ctx context.Context) (kubevirtv1.VirtualMachineInstancePhase, error) {
				err := crClient.Get(ctx, crclient.ObjectKeyFromObject(vmi), vmi)
				if apierrors.IsNotFound(err) {
					return "", nil
				}
				return vmi.Status.Phase, err
			}, 6*time.Minute, 2*time.Second).Should(gomega.Equal(kubevirtv1.Running), "wait for VM %s to start", vmName)
			gomega.Expect(vmi.Status.NodeName).NotTo(gomega.BeEmpty(), "running VM %s has no host node", vmName)
			hosts.Insert(vmi.Status.NodeName)
			instances = append(instances, vmi)
		}
		hostNames := sets.List(hosts)
		registerAdvertisedLayer2Diagnostics(f, hostNames, subnets)

		ginkgo.By("checking that the external server sees a source IP in the VM's advertised subnet")
		for _, vmi := range instances {
			framework.ExpectNoError(virtClient.LoginToFedora(vmi, "fedora", "fedora"), "log in to VM %s", vmi.Name)
			for family, subnet := range subnets {
				serverIP := getFirstIPStringOfFamily(family, serverIPs)
				gomega.Expect(serverIP).NotTo(gomega.BeEmpty(), "the external BGP fixture needs a %s address", family)
				_, podSubnet, err := net.ParseCIDR(subnet)
				framework.ExpectNoError(err, "parse the VM subnet")
				gomega.Eventually(ctx, func() error {
					// RunCommand strips the final prompt line. Keep the client IP on its own line.
					out, err := virtClient.RunCommand(vmi, fmt.Sprintf("curl -fsS --max-time 4 -w '\\n' http://%s/clientip",
						net.JoinHostPort(serverIP, "8080")), 12*time.Second)
					if err != nil {
						return err
					}
					sourceIP, _, err := net.SplitHostPort(strings.TrimSpace(out))
					if err != nil || !podSubnet.Contains(net.ParseIP(sourceIP)) {
						return fmt.Errorf("expected a client IP in %s, got %q", subnet, out)
					}
					return nil
				}, time.Minute, 2*time.Second).Should(gomega.Succeed(), "VM %s on %s should reach the external BGP server over %s",
					vmi.Name, vmi.Status.NodeName, family)
			}
		}

		// A reply can enter through another advertising node, leaving the
		// ingress rule on the VM's own host untested by the HTTP request.
		ginkgo.By("checking ingress and egress OpenFlow rules on every VM host")
		waitForAdvertisedLayer2Forwarding(ctx, f, hostNames, subnets, false)
	})
})
