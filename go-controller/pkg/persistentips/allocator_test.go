// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package persistentips

import (
	"context"
	"testing"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	ipamclaimsapi "github.com/k8snetworkplumbingwg/ipamclaims/pkg/crd/ipamclaims/v1alpha1"
	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktypes "k8s.io/apimachinery/pkg/types"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/allocator/ip"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/allocator/ip/subnet"
	ovncnitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni/types"
	ovnkclient "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	ovnktypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	fakeipamclaimclient "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/thirdparty/crd/ipamclaims/v1alpha1/apis/clientset/versioned/fake"
	ipamclaimsfactory "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/thirdparty/crd/ipamclaims/v1alpha1/apis/informers/externalversions"
	ipamclaimslister "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/thirdparty/crd/ipamclaims/v1alpha1/apis/listers/ipamclaims/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestPersistenIPAllocator(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Persistent IP allocator Suite")
}

var _ = Describe("Persistent IP allocator operations", func() {
	const (
		claimName   = "claim1"
		namespace   = "ns1"
		networkName = "justanetwork"
		subnetName  = networkName
	)

	var (
		ipamClaimsReconciler *IPAMClaimReconciler
		ovnkapiclient        *ovnkclient.KubeOVN
	)

	Context("an existing, but empty IPAMClaim", func() {
		var (
			allocator subnet.IPAllocator
			netInfo   util.NetInfo
		)

		BeforeEach(func() {
			netConf := &ovncnitypes.NetConf{
				NetConf:  cnitypes.NetConf{Name: networkName},
				Topology: ovnktypes.Layer2Topology,
				Subnets:  "192.10.10.0/24",
			}
			var err error
			netInfo, err = util.NewNetInfo(netConf)
			Expect(err).NotTo(HaveOccurred())
			ovnkapiclient = &ovnkclient.KubeOVN{
				Kube: ovnkclient.Kube{},
				IPAMClaimsClient: fakeipamclaimclient.NewSimpleClientset(
					emptyDummyIPAMClaim(namespace, claimName, networkName),
				),
			}

			ipAllocator := subnet.NewAllocator()
			Expect(ipAllocator.AddOrUpdateSubnet(subnet.SubnetConfig{Name: subnetName, Subnets: ovntest.MustParseIPNets("192.168.200.0/24", "fd10::/64")})).To(Succeed())
			allocator = ipAllocator
			ipamClaimsReconciler = NewIPAMClaimReconciler(ovnkapiclient, netInfo, nil)
		})

		It("nothing to do when reconciling nil IPAMClaims", func() {
			Expect(ipamClaimsReconciler.Reconcile(context.Background(), nil, nil, allocator)).To(Succeed())
		})

		DescribeTable("reconciling IPAMClaims is successful when provided with", func(oldIPAMClaim, newIPAMClaim *ipamclaimsapi.IPAMClaim) {
			Expect(ipamClaimsReconciler.Reconcile(context.Background(), oldIPAMClaim, newIPAMClaim, allocator)).To(Succeed())
			updatedIPAMClaim, err := ovnkapiclient.IPAMClaimsClient.K8sV1alpha1().IPAMClaims(namespace).Get(context.Background(), claimName, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedIPAMClaim.Status.IPs).To(ConsistOf(newIPAMClaim.Status.IPs))
		},
			Entry(
				"no IP addresses to persist",
				nil,
				emptyDummyIPAMClaim(namespace, claimName, networkName),
			),
			Entry(
				"no IP addresses to persist, but it is nothing new",
				emptyDummyIPAMClaim(namespace, claimName, networkName),
				emptyDummyIPAMClaim(namespace, claimName, networkName),
			),
			Entry(
				"an IP addresses to persist",
				nil,
				ipamClaimWithIPs(namespace, claimName, networkName),
			),
			Entry(
				"an IP addresses to persist, but already present",
				ipamClaimWithIPs(namespace, claimName, networkName),
				ipamClaimWithIPs(namespace, claimName, networkName),
			),
		)

		DescribeTable("syncing the IP allocator from the IPAMClaims is successful when provided with", func(ipamClaims ...interface{}) {
			Expect(ipamClaimsReconciler.Sync(ipamClaims, allocator)).To(Succeed())
		},
			Entry("no objects to sync with"),
			Entry("an IPAMClaim without persisted IPs", emptyDummyIPAMClaim(namespace, claimName, networkName)),
			Entry("an IPAMClaim with persisted IPs",
				ipamClaimWithIPs(namespace, claimName, networkName, "192.168.200.2/24", "fd10::1/64"),
				ipamClaimWithIPs(namespace, claimName, networkName, "192.168.200.3/24", "fd10::2/64")),
		)
	})

	When("reconciling an IPAMClaim already featuring IPs", func() {
		const originalIPAMClaimIP = "192.168.200.2/24"

		var (
			allocator      subnet.IPAllocator
			netInfo        util.NetInfo
			originalClaims []*ipamclaimsapi.IPAMClaim
		)

		BeforeEach(func() {
			var err error
			netInfo, err = util.NewNetInfo(dummyNetconf(networkName))
			Expect(err).NotTo(HaveOccurred())

			originalClaims = []*ipamclaimsapi.IPAMClaim{
				ipamClaimWithIPs(namespace, claimName, networkName, originalIPAMClaimIP),
			}
			ipAllocator := subnet.NewAllocator()
			ovnkapiclient = &ovnkclient.KubeOVN{
				Kube: ovnkclient.Kube{},
				IPAMClaimsClient: fakeipamclaimclient.NewSimpleClientset(
					toRuntimeObj(originalClaims)...,
				),
			}
			Expect(ipAllocator.AddOrUpdateSubnet(subnet.SubnetConfig{Name: subnetName, Subnets: ovntest.MustParseIPNets("192.168.200.0/24", "fd10::/64")})).To(Succeed())
			allocator = ipAllocator
			ipamClaimsReconciler = NewIPAMClaimReconciler(ovnkapiclient, netInfo, nil)
		})

		It("the IPAMClaim is *not* updated", func() {
			originalNonEmptyClaim := originalClaims[0]
			Expect(ipamClaimsReconciler.Reconcile(
				context.Background(),
				originalNonEmptyClaim,
				ipamClaimWithIPs(namespace, claimName, networkName, originalIPAMClaimIP, "fd10::2/64"),
				allocator,
			)).To(
				MatchError(
					"failed to update IPAMClaim \"ns1/claim1\" - overwriting existing IPs [\"192.168.200.2/24\"] with newer IPs [\"192.168.200.2/24\" \"fd10::2/64\"]"))
		})
	})

	Context("an IPAllocator having already allocated some addresses", func() {
		var (
			allocator  subnet.IPAllocator
			initialIPs []string
		)

		BeforeEach(func() {
			initialIPs = []string{"192.168.200.2/24", "fd10::1/64"}
			ipAllocator := subnet.NewAllocator()
			Expect(ipAllocator.AddOrUpdateSubnet(subnet.SubnetConfig{Name: subnetName, Subnets: ovntest.MustParseIPNets("192.168.200.0/24", "fd10::/64")})).To(Succeed())
			Expect(ipAllocator.AllocateIPs(subnetName, IPAMClaimOwner(emptyDummyIPAMClaim(namespace, claimName, networkName)), ovntest.MustParseIPNets(initialIPs...))).To(Succeed())
			allocator = ipAllocator

			netInfo, err := util.NewNetInfo(dummyNetconf(networkName))
			Expect(err).NotTo(HaveOccurred())

			ipamClaimsReconciler = NewIPAMClaimReconciler(ovnkapiclient, netInfo, nil)
		})

		It("successfully handles being requested the same IPs again", func() {
			Expect(
				ipamClaimsReconciler.Sync(
					[]interface{}{
						ipamClaimWithIPs(namespace, claimName, networkName, initialIPs...),
					},
					allocator,
				),
			).To(Succeed())
		})

		It("does not sync the IPAllocator for claims on other networks", func() {
			Expect(
				ipamClaimsReconciler.Sync(
					[]interface{}{
						ipamClaimWithIPs(namespace, claimName, "some-other-network", initialIPs...),
					},
					allocator,
				),
			).To(Succeed())
			ips, err := util.ParseIPNets(initialIPs)
			Expect(err).NotTo(HaveOccurred())
			Expect(allocator.AllocateIPs(subnetName, "test-owner", ips)).To(MatchError(ip.ErrAllocatedByOther))
		})

		It("successfully de-allocates an IP address from the pool", func() {
			Expect(
				ipamClaimsReconciler.releaseIPs(
					ipamClaimWithIPs(namespace, claimName, networkName, initialIPs...),
					allocator,
				)).To(Succeed())

			// we allocate the same IPs again, to ensure they were release with the call above
			Expect(
				allocator.AllocateIPs(subnetName, "test-owner", ovntest.MustParseIPNets(initialIPs...)),
			).To(Succeed())
		})

		It("the reconcile function releases IP allocations when the IPAMClaim is removed", func() {
			// we allocate the same IPs again, to ensure they are currently allocated
			Expect(allocator.AllocateIPs(subnetName, "test-owner", ovntest.MustParseIPNets(initialIPs...))).To(MatchError(ip.ErrAllocatedByOther))

			Expect(
				ipamClaimsReconciler.Reconcile(
					context.Background(),
					ipamClaimWithIPs(namespace, claimName, networkName, initialIPs...),
					nil,
					allocator,
				)).To(Succeed())

			// we allocate the same IPs again, to ensure they were released with the call above
			Expect(allocator.AllocateIPs(subnetName, "test-owner", ovntest.MustParseIPNets(initialIPs...))).To(Succeed())
		})

	})

	Context("replacement IPAMClaims", func() {
		It("rejects a conflicting claim and preserves reservations through stale deletion", func() {
			allocator := subnet.NewAllocator()
			Expect(allocator.AddOrUpdateSubnet(subnet.SubnetConfig{Name: subnetName, Subnets: ovntest.MustParseIPNets("192.168.200.0/24", "fd10::/64")})).To(Succeed())
			netInfo, err := util.NewNetInfo(dummyNetconf(networkName))
			Expect(err).NotTo(HaveOccurred())
			reconciler := NewIPAMClaimReconciler(ovnkapiclient, netInfo, nil)
			original := ipamClaimWithIPs(namespace, claimName, networkName, "192.168.200.2/24", "fd10::1/64")
			replacement := original.DeepCopy()
			replacement.UID = "replacement"
			ips := ovntest.MustParseIPNets(original.Status.IPs...)
			Expect(reconciler.Sync([]interface{}{original}, allocator)).To(Succeed())
			Expect(reconciler.Sync([]interface{}{replacement}, allocator)).To(MatchError(ip.ErrAllocatedByOther))
			Expect(reconciler.Reconcile(context.Background(), replacement, nil, allocator)).To(Succeed())
			Expect(allocator.OwnsIPs(subnetName, IPAMClaimOwner(original), ips)).To(BeTrue())
			Expect(reconciler.Reconcile(context.Background(), original, nil, allocator)).To(Succeed())
			Expect(reconciler.Sync([]interface{}{replacement}, allocator)).To(Succeed())
			Expect(reconciler.Reconcile(context.Background(), original, nil, allocator)).To(Succeed())
			Expect(allocator.OwnsIPs(subnetName, IPAMClaimOwner(replacement), ips)).To(BeTrue())
		})
	})

	Context("retrieving IPAMClaims", func() {
		DescribeTable(
			"succeeds",
			func(
				netConf *ovncnitypes.NetConf,
				network *nadapi.NetworkSelectionElement,
				inputClaims *ipamclaimsapi.IPAMClaim,
				expectedClaim *ipamclaimsapi.IPAMClaim,
			) {
				ctx, cancel := context.WithCancel(context.Background())
				lister, listerTeardown := generateIPAMClaimsListerAndTeardownFunc(ctx.Done(), inputClaims)
				defer func() {
					cancel()
					listerTeardown()
				}()

				netInfo, err := util.NewNetInfo(netConf)
				Expect(err).NotTo(HaveOccurred())
				Expect(
					NewIPAMClaimReconciler(nil, netInfo, lister).FindIPAMClaim(
						network.IPAMClaimReference,
						network.Namespace,
					),
				).To(Equal(expectedClaim))
			},
			Entry(
				"when the claim we're looking for is actually passed in layer2 topology",
				&ovncnitypes.NetConf{NetConf: cnitypes.NetConf{Name: networkName}, Topology: ovnktypes.Layer2Topology, Subnets: "192.10.10.0/24"},
				&nadapi.NetworkSelectionElement{IPAMClaimReference: claimName, Namespace: namespace},
				ipamClaimWithIPs(namespace, claimName, networkName, "192.10.10.10/24"),
				ipamClaimWithIPs(namespace, claimName, networkName, "192.10.10.10/24"),
			),
			Entry(
				"when the claim we're looking for is actually passed in localnet topology",
				&ovncnitypes.NetConf{NetConf: cnitypes.NetConf{Name: networkName}, Topology: ovnktypes.LocalnetTopology, Subnets: "192.10.10.0/24"},
				&nadapi.NetworkSelectionElement{IPAMClaimReference: claimName, Namespace: namespace},
				ipamClaimWithIPs(namespace, claimName, networkName, "192.10.10.10/24"),
				ipamClaimWithIPs(namespace, claimName, networkName, "192.10.10.10/24"),
			),
		)

		DescribeTable(
			"fails",
			func(
				netConf *ovncnitypes.NetConf,
				network *nadapi.NetworkSelectionElement,
				inputClaims *ipamclaimsapi.IPAMClaim,
				expectedError error,
			) {
				ctx, cancel := context.WithCancel(context.Background())
				lister, listerTeardown := generateIPAMClaimsListerAndTeardownFunc(ctx.Done(), inputClaims)
				defer func() {
					cancel()
					listerTeardown()
				}()

				netInfo, err := util.NewNetInfo(netConf)
				Expect(err).NotTo(HaveOccurred())
				_, actualError := NewIPAMClaimReconciler(nil, netInfo, lister).FindIPAMClaim(
					network.IPAMClaimReference,
					network.Namespace,
				)
				Expect(actualError).To(MatchError(expectedError))
			},
			Entry(
				"when an empty claim is passed in layer2 topology",
				&ovncnitypes.NetConf{Topology: ovnktypes.Layer2Topology},
				&nadapi.NetworkSelectionElement{IPAMClaimReference: "", Namespace: namespace},
				nil,
				ErrPersistentIPsNotAvailableOnNetwork,
			),
			Entry(
				"when an empty claim is passed in localnet topology",
				&ovncnitypes.NetConf{Topology: ovnktypes.LocalnetTopology},
				&nadapi.NetworkSelectionElement{IPAMClaimReference: "", Namespace: namespace},
				nil,
				ErrPersistentIPsNotAvailableOnNetwork,
			),
			Entry(
				"when an empty claim is passed in layer3 topology",
				&ovncnitypes.NetConf{Topology: ovnktypes.Layer3Topology},
				&nadapi.NetworkSelectionElement{IPAMClaimReference: "", Namespace: namespace},
				nil,
				ErrPersistentIPsNotAvailableOnNetwork,
			),
			Entry(
				"when an empty datastore is passed in layer2 topology",
				&ovncnitypes.NetConf{Topology: ovnktypes.Layer2Topology},
				&nadapi.NetworkSelectionElement{IPAMClaimReference: claimName, Namespace: namespace},
				nil,
				ErrPersistentIPsNotAvailableOnNetwork,
			),
			Entry(
				"when an empty datastore is passed in localnet topology",
				&ovncnitypes.NetConf{Topology: ovnktypes.LocalnetTopology},
				&nadapi.NetworkSelectionElement{IPAMClaimReference: claimName, Namespace: namespace},
				nil,
				ErrPersistentIPsNotAvailableOnNetwork,
			),
			Entry(
				"when an empty datastore is passed in layer3 topology",
				&ovncnitypes.NetConf{Topology: ovnktypes.Layer3Topology},
				&nadapi.NetworkSelectionElement{IPAMClaimReference: claimName, Namespace: namespace},
				nil,
				ErrPersistentIPsNotAvailableOnNetwork,
			),
			Entry(
				"when the claim we're looking for is actually passed in layer2 topology for a network without subnets",
				&ovncnitypes.NetConf{Topology: ovnktypes.Layer2Topology},
				&nadapi.NetworkSelectionElement{IPAMClaimReference: claimName, Namespace: namespace},
				ipamClaimWithIPs(namespace, claimName, networkName, "192.10.10.10/24"),
				ErrPersistentIPsNotAvailableOnNetwork,
			),
			Entry(
				"when the claim we're looking for is actually passed in localnet topology for a network without subnets",
				&ovncnitypes.NetConf{Topology: ovnktypes.LocalnetTopology},
				&nadapi.NetworkSelectionElement{IPAMClaimReference: claimName, Namespace: namespace},
				ipamClaimWithIPs(namespace, claimName, networkName, "192.10.10.10/24"),
				ErrPersistentIPsNotAvailableOnNetwork,
			),
			Entry(
				"when the claim we're looking for is actually passed in layer3 topology",
				&ovncnitypes.NetConf{Topology: ovnktypes.Layer3Topology, Subnets: "192.10.10.0/16/24"},
				&nadapi.NetworkSelectionElement{IPAMClaimReference: claimName, Namespace: namespace},
				ipamClaimWithIPs(namespace, claimName, networkName, "192.10.10.10/24"),
				ErrPersistentIPsNotAvailableOnNetwork,
			),
			Entry(
				"when the claim belongs to another network in layer2 topology",
				&ovncnitypes.NetConf{NetConf: cnitypes.NetConf{Name: networkName}, Topology: ovnktypes.Layer2Topology, Subnets: "192.10.10.0/24"},
				&nadapi.NetworkSelectionElement{IPAMClaimReference: claimName, Namespace: namespace},
				ipamClaimWithIPs(namespace, claimName, "other-network", "192.10.10.10/24"),
				ErrIgnoredIPAMClaim,
			),
			Entry(
				"when the claim belongs to another network in localnet topology",
				&ovncnitypes.NetConf{NetConf: cnitypes.NetConf{Name: networkName}, Topology: ovnktypes.LocalnetTopology, Subnets: "192.10.10.0/24"},
				&nadapi.NetworkSelectionElement{IPAMClaimReference: claimName, Namespace: namespace},
				ipamClaimWithIPs(namespace, claimName, "other-network", "192.10.10.10/24"),
				ErrIgnoredIPAMClaim,
			),
		)

		It("does not leak network names in the error returned for a claim on another network", func() {
			ctx, cancel := context.WithCancel(context.Background())
			lister, listerTeardown := generateIPAMClaimsListerAndTeardownFunc(
				ctx.Done(),
				ipamClaimWithIPs(namespace, claimName, "other-network", "192.10.10.10/24"),
			)
			defer func() {
				cancel()
				listerTeardown()
			}()

			netInfo, err := util.NewNetInfo(dummyNetconf(networkName))
			Expect(err).NotTo(HaveOccurred())
			_, err = NewIPAMClaimReconciler(nil, netInfo, lister).FindIPAMClaim(claimName, namespace)
			Expect(err).To(MatchError(ErrIgnoredIPAMClaim))
			Expect(err.Error()).NotTo(ContainSubstring("other-network"))
			Expect(err.Error()).NotTo(ContainSubstring(networkName))
		})
	})
})

func emptyDummyIPAMClaim(namespace string, claimName string, networkName string) *ipamclaimsapi.IPAMClaim {
	return &ipamclaimsapi.IPAMClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      claimName,
			Namespace: namespace,
			UID:       ktypes.UID(namespace + "/" + claimName),
		},
		Spec: ipamclaimsapi.IPAMClaimSpec{
			Network: networkName,
		},
	}
}

func ipamClaimWithIPs(namespace string, claimName string, networkName string, ips ...string) *ipamclaimsapi.IPAMClaim {
	claim := emptyDummyIPAMClaim(namespace, claimName, networkName)
	claim.Status.IPs = ips
	return claim
}

func toRuntimeObj(ipamClaims []*ipamclaimsapi.IPAMClaim) []runtime.Object {
	var castIPAMClaims []runtime.Object
	for i := range ipamClaims {
		if ipamClaims[i] == nil {
			continue
		}
		castIPAMClaims = append(castIPAMClaims, ipamClaims[i])
	}
	return castIPAMClaims
}

func generateIPAMClaimsListerAndTeardownFunc(stopChannel <-chan struct{}, ipamClaims ...*ipamclaimsapi.IPAMClaim) (ipamclaimslister.IPAMClaimLister, func()) {
	ipamClaimClient := fakeipamclaimclient.NewSimpleClientset(toRuntimeObj(ipamClaims)...)
	informerFactory := ipamclaimsfactory.NewSharedInformerFactory(ipamClaimClient, 0)
	lister := informerFactory.K8s().V1alpha1().IPAMClaims().Lister()
	informerFactory.Start(stopChannel)
	informerFactory.WaitForCacheSync(stopChannel)
	return lister, func() {
		informerFactory.Shutdown()
	}
}

func dummyNetconf(networkName string) *ovncnitypes.NetConf {
	return &ovncnitypes.NetConf{
		NetConf:  cnitypes.NetConf{Name: networkName},
		Topology: ovnktypes.Layer2Topology,
		Subnets:  "192.10.10.0/24",
	}
}
