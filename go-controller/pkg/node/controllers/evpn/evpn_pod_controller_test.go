// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package evpn

import (
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"

	nadfake "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/clientset/versioned/fake"
	frrfake "github.com/metallb/frr-k8s/pkg/client/clientset/versioned/fake"
	"github.com/stretchr/testify/mock"
	"github.com/vishvananda/netlink"
	kubevirtv1 "kubevirt.io/api/core/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	corelistersfake "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	adminpolicybasedroutefake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/adminpolicybasedroute/v1/apis/clientset/versioned/fake"
	egressipfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1/apis/clientset/versioned/fake"
	egressservicefake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressservice/v1/apis/clientset/versioned/fake"
	routeadvertisementsfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/routeadvertisements/v1/apis/clientset/versioned/fake"
	uplinkfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/uplink/v1alpha1/apis/clientset/versioned/fake"
	udnfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/userdefinednetwork/v1/apis/clientset/versioned/fake"
	vtepfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/vtep/v1/apis/clientset/versioned/fake"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	netlinkMocks "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/mocks"
	multinetworkmocks "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/mocks/multinetwork"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// newFakePodLister creates a fake pod lister from the given pods.
func newFakePodLister(pods ...*corev1.Pod) corelistersfake.PodLister {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, pod := range pods {
		_ = indexer.Add(pod)
	}
	return corelistersfake.NewPodLister(indexer)
}

// lockedNetworkManager reproduces the real NAD controller's locking: callbacks run with
// the manager lock held.
type lockedNetworkManager struct {
	*networkmanager.FakeNetworkManager
}

// DoWithLock is overridden because FakeNetworkManager drops its lock before invoking
// callbacks. Holding it across the loop makes a callback that re-enters the manager
// block, which is the deadlock this spec guards against.
func (m *lockedNetworkManager) DoWithLock(f func(network util.NetInfo) error) error {
	m.Lock()
	defer m.Unlock()
	var errs []error
	for _, network := range m.PrimaryNetworks {
		if err := f(network); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

var _ = Describe("EVPN pod controller", func() {
	const nodeName = "node1"

	var (
		ctrl   *Controller
		nlMock *netlinkMocks.NetLinkOps
		fakeNM *networkmanager.FakeNetworkManager
	)

	Describe("reconcilePod", func() {
		BeforeEach(func() {
			fakeNM = &networkmanager.FakeNetworkManager{}
			ctrl = &Controller{
				nodeName:     nodeName,
				networkMgr:   fakeNM,
				podNeighbors: make(map[string]*neighEntries),
				stopChan:     make(chan struct{}),
			}

			nlMock = &netlinkMocks.NetLinkOps{}
			util.SetNetLinkOpMockInst(nlMock)
		})

		AfterEach(func() {
			util.ResetNetLinkOpMockInst()
		})

		It("programs FDB and neighbor entries for a pod on an EVPN network", func() {
			netInfo := &multinetworkmocks.NetInfo{}
			netInfo.On("EVPNVTEPName").Return("vtep1")
			netInfo.On("EVPNMACVRFVID").Return(100)
			netInfo.On("EVPNMACVRFVNI").Return(int32(10100))
			netInfo.On("GetNetworkName").Return("mynet")
			netInfo.On("GetNetworkID").Return(5)
			netInfo.On("IsPrimaryNetwork").Return(true)
			const nadKey = "test-ns/test-nad"
			fakeNM.NADNetworks = map[string]util.NetInfo{nadKey: netInfo}
			fakeNM.PrimaryNetworks = map[string]util.NetInfo{"test-ns": netInfo}

			sviName := GetEVPNL2SVIName(netInfo)
			ovsPortName := GetEVPNOVSPortName(netInfo)
			sviLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: sviName, Index: 10}}
			ovsPortLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: ovsPortName, Index: 20}}

			nlMock.On("LinkByName", sviName).Return(nil, netlink.LinkNotFoundError{}).Once()
			nlMock.On("LinkByName", sviName).Return(sviLink, nil)
			nlMock.On("LinkByName", ovsPortName).Return(ovsPortLink, nil)
			nlMock.On("NeighSet", mock.Anything).Return(nil)

			mac, _ := net.ParseMAC("0a:58:0a:00:00:05")
			podAnnotation := `{"test-ns/test-nad":{"ip_addresses":["10.0.0.5/24"],"mac_address":"0a:58:0a:00:00:05","ip_address":"10.0.0.5/24"}}`
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod", Namespace: "test-ns",
					UID:         "pod-uid-1",
					Annotations: map[string]string{types.OvnPodAnnotationName: podAnnotation},
				},
				Spec: corev1.PodSpec{NodeName: nodeName},
			}
			ctrl.podLister = newFakePodLister(pod)

			const key = "test-ns/test-pod"
			Expect(ctrl.reconcilePod(key)).To(MatchError(netlink.LinkNotFoundError{}), "return the missing link error to the worker")
			Expect(ctrl.reconcilePod(key)).To(Succeed(), "program the unchanged pod after the SVI appears")

			By("verifying FDB entry was added on OVS port")
			nlMock.AssertCalled(GinkgoT(), "NeighSet", mock.MatchedBy(func(n *netlink.Neigh) bool {
				return n.LinkIndex == 20 && n.HardwareAddr.String() == mac.String() && n.Vlan == 100
			}))

			By("verifying neighbor entry was added on SVI")
			nlMock.AssertCalled(GinkgoT(), "NeighSet", mock.MatchedBy(func(n *netlink.Neigh) bool {
				return n.LinkIndex == 10 && n.IP.Equal(net.ParseIP("10.0.0.5"))
			}))

			By("verifying cache entry was created")
			ctrl.podNeighLock.Lock()
			entry, exists := ctrl.podNeighbors["test-ns/test-pod"]
			ctrl.podNeighLock.Unlock()
			Expect(exists).To(BeTrue())
			Expect(entry.uid).To(Equal(k8stypes.UID("pod-uid-1")))
		})

		It("cleans up entries when pod is deleted", func() {
			mac, _ := net.ParseMAC("0a:58:0a:00:00:05")
			key := "test-ns/test-pod"

			ctrl.podNeighbors[key] = &neighEntries{
				uid:         "pod-uid-1",
				sviName:     "svl2-test",
				ovsPortName: "evovs-test",
				macvrfVID:   100,
				ips:         []net.IP{net.ParseIP("10.0.0.5")},
				mac:         mac,
			}

			ovsLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "evovs-test", Index: 20}}
			sviLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "svl2-test", Index: 10}}

			nlMock.On("LinkByName", "evovs-test").Return(ovsLink, nil)
			nlMock.On("LinkByName", "svl2-test").Return(sviLink, nil)
			nlMock.On("NeighDel", mock.Anything).Return(nil)

			// Pod not in lister = deleted
			ctrl.podLister = newFakePodLister()

			Expect(ctrl.reconcilePod(key)).To(Succeed())

			By("verifying FDB entry was deleted")
			nlMock.AssertCalled(GinkgoT(), "NeighDel", mock.MatchedBy(func(n *netlink.Neigh) bool {
				return n.LinkIndex == 20 && n.HardwareAddr.String() == mac.String()
			}))

			By("verifying neighbor entry was deleted")
			nlMock.AssertCalled(GinkgoT(), "NeighDel", mock.MatchedBy(func(n *netlink.Neigh) bool {
				return n.LinkIndex == 10 && n.IP.Equal(net.ParseIP("10.0.0.5"))
			}))

			By("verifying cache was cleared")
			_, exists := ctrl.podNeighbors[key]
			Expect(exists).To(BeFalse())
		})

		It("handles cleanup gracefully when OVS port and SVI are already gone", func() {
			mac, _ := net.ParseMAC("0a:58:0a:00:00:05")
			key := "test-ns/stale-pod"

			ctrl.podNeighbors[key] = &neighEntries{
				uid:         "stale-uid",
				sviName:     "svl2-gone",
				ovsPortName: "evovs-gone",
				macvrfVID:   100,
				ips:         []net.IP{net.ParseIP("10.0.0.5")},
				mac:         mac,
			}

			nlMock.On("LinkByName", "evovs-gone").Return(nil, netlink.LinkNotFoundError{})
			nlMock.On("LinkByName", "svl2-gone").Return(nil, netlink.LinkNotFoundError{})

			ctrl.podLister = newFakePodLister()

			Expect(ctrl.reconcilePod(key)).To(Succeed())

			By("verifying cache is cleaned up even though OVS port and SVI were gone")
			_, exists := ctrl.podNeighbors[key]
			Expect(exists).To(BeFalse())
		})

		It("cleans up neighbor entries when OVS port is gone but SVI still exists", func() {
			mac, _ := net.ParseMAC("0a:58:0a:00:00:05")
			key := "test-ns/stale-pod"

			ctrl.podNeighbors[key] = &neighEntries{
				uid:         "stale-uid",
				sviName:     "svl2-test",
				ovsPortName: "evovs-gone",
				macvrfVID:   100,
				ips:         []net.IP{net.ParseIP("10.0.0.5")},
				mac:         mac,
			}

			sviLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "svl2-test", Index: 10}}

			nlMock.On("LinkByName", "evovs-gone").Return(nil, netlink.LinkNotFoundError{})
			nlMock.On("LinkByName", "svl2-test").Return(sviLink, nil)
			nlMock.On("NeighDel", mock.Anything).Return(nil)

			ctrl.podLister = newFakePodLister()

			Expect(ctrl.reconcilePod(key)).To(Succeed())

			By("verifying FDB was NOT attempted on the gone OVS port")
			nlMock.AssertNotCalled(GinkgoT(), "NeighDel", mock.MatchedBy(func(n *netlink.Neigh) bool {
				return n.LinkIndex == 20 // OVS port index from other tests
			}))

			By("verifying neighbor entry was deleted from SVI")
			nlMock.AssertCalled(GinkgoT(), "NeighDel", mock.MatchedBy(func(n *netlink.Neigh) bool {
				return n.LinkIndex == 10 && n.IP.Equal(net.ParseIP("10.0.0.5"))
			}))

			By("verifying cache was cleared")
			_, exists := ctrl.podNeighbors[key]
			Expect(exists).To(BeFalse())
		})

		It("skips pods whose EVPN network annotation is not yet set", func() {
			netInfo := &multinetworkmocks.NetInfo{}
			netInfo.On("EVPNMACVRFVNI").Return(int32(10100))
			netInfo.On("IsPrimaryNetwork").Return(true)
			netInfo.On("GetNetworkName").Return("mynet")
			const nadKey = "test-ns/test-nad"
			fakeNM.NADNetworks = map[string]util.NetInfo{nadKey: netInfo}
			fakeNM.PrimaryNetworks = map[string]util.NetInfo{"test-ns": netInfo}

			// Pod has default network annotation but not the CUDN annotation yet.
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod", Namespace: "test-ns",
					UID:         "pod-uid-1",
					Annotations: map[string]string{types.OvnPodAnnotationName: `{"default":{"ip_addresses":["10.244.0.5/24"],"mac_address":"0a:58:0a:f4:00:05"}}`},
				},
				Spec: corev1.PodSpec{NodeName: nodeName},
			}
			ctrl.podLister = newFakePodLister(pod)

			Expect(ctrl.reconcilePod("test-ns/test-pod")).To(Succeed())
			nlMock.AssertNotCalled(GinkgoT(), "NeighSet", mock.Anything)

			By("verifying no cache entry was created")
			_, exists := ctrl.podNeighbors["test-ns/test-pod"]
			Expect(exists).To(BeFalse())
		})

		It("skips pods on non-EVPN networks", func() {
			netInfo := &multinetworkmocks.NetInfo{}
			netInfo.On("EVPNMACVRFVNI").Return(int32(0))
			netInfo.On("IsPrimaryNetwork").Return(true)
			netInfo.On("GetNetworkName").Return("mynet")
			const nadKey = "test-ns/test-nad"
			fakeNM.NADNetworks = map[string]util.NetInfo{nadKey: netInfo}
			fakeNM.PrimaryNetworks = map[string]util.NetInfo{"test-ns": netInfo}

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "test-ns"},
				Spec:       corev1.PodSpec{NodeName: nodeName},
			}
			ctrl.podLister = newFakePodLister(pod)

			Expect(ctrl.reconcilePod("test-ns/test-pod")).To(Succeed())
			nlMock.AssertNotCalled(GinkgoT(), "NeighSet", mock.Anything)
		})

		It("cleans up entries when pod completes", func() {
			mac, _ := net.ParseMAC("0a:58:0a:00:00:05")
			key := "test-ns/completed-pod"

			ctrl.podNeighbors[key] = &neighEntries{
				uid:         "pod-uid-1",
				sviName:     "svl2-test",
				ovsPortName: "evovs-test",
				macvrfVID:   100,
				ips:         []net.IP{net.ParseIP("10.0.0.5")},
				mac:         mac,
			}

			completedPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "completed-pod", Namespace: "test-ns"},
				Spec:       corev1.PodSpec{NodeName: nodeName},
				Status:     corev1.PodStatus{Phase: corev1.PodSucceeded},
			}
			ctrl.podLister = newFakePodLister(completedPod)

			ovsLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "evovs-test", Index: 20}}
			sviLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "svl2-test", Index: 10}}
			nlMock.On("LinkByName", "evovs-test").Return(ovsLink, nil)
			nlMock.On("LinkByName", "svl2-test").Return(sviLink, nil)
			nlMock.On("NeighDel", mock.Anything).Return(nil)

			Expect(ctrl.reconcilePod(key)).To(Succeed())

			_, exists := ctrl.podNeighbors[key]
			Expect(exists).To(BeFalse(), "cache should be cleared for completed pod")
		})

		It("tolerates already-deleted FDB and neighbor entries during pod cleanup", func() {
			mac, _ := net.ParseMAC("0a:58:0a:00:00:05")
			key := "test-ns/test-pod"

			ctrl.podNeighbors[key] = &neighEntries{
				uid:         "pod-uid-1",
				sviName:     "svl2-test",
				ovsPortName: "evovs-test",
				macvrfVID:   100,
				ips:         []net.IP{net.ParseIP("10.0.0.5"), net.ParseIP("fd00::5")},
				mac:         mac,
			}

			ovsLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "evovs-test", Index: 20}}
			sviLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "svl2-test", Index: 10}}

			nlMock.On("LinkByName", "evovs-test").Return(ovsLink, nil)
			nlMock.On("LinkByName", "svl2-test").Return(sviLink, nil)
			// FDB already gone
			nlMock.On("NeighDel", mock.MatchedBy(func(n *netlink.Neigh) bool {
				return n.LinkIndex == 20
			})).Return(fmt.Errorf("failed: %w", syscall.ENOENT))
			// Neighbor entries already gone
			nlMock.On("NeighDel", mock.MatchedBy(func(n *netlink.Neigh) bool {
				return n.LinkIndex == 10
			})).Return(fmt.Errorf("failed: %w", syscall.ENOENT))

			ctrl.podLister = newFakePodLister()

			Expect(ctrl.reconcilePod(key)).To(Succeed())

			By("verifying cache is cleaned up despite ENOENT errors")
			_, exists := ctrl.podNeighbors[key]
			Expect(exists).To(BeFalse())
		})

		It("skips pods on a different node", func() {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "remote-pod", Namespace: "test-ns"},
				Spec:       corev1.PodSpec{NodeName: "other-node"},
			}
			ctrl.podLister = newFakePodLister(pod)

			Expect(ctrl.reconcilePod("test-ns/remote-pod")).To(Succeed())
			nlMock.AssertNotCalled(GinkgoT(), "NeighSet", mock.Anything)
		})

		Context("during live migration", func() {
			const (
				vmName        = "test-vm"
				sourceNode    = "source-node"
				podAnnotation = `{"test-ns/test-nad":{"ip_addresses":["10.0.0.5/24"],"mac_address":"0a:58:0a:00:00:05","ip_address":"10.0.0.5/24"}}`
			)

			var (
				netInfo     *multinetworkmocks.NetInfo
				sviLink     netlink.Link
				ovsPortLink netlink.Link
			)

			// newVirtLauncherPod builds a kubevirt virt-launcher pod with the
			// labels and annotations needed to be recognized by
			// DiscoverLiveMigrationStatus and the EVPN pod controller.
			newVirtLauncherPod := func(name, nodeName string, creationOffset time.Duration, targetReady bool) *corev1.Pod {
				annotations := map[string]string{
					kubevirtv1.DomainAnnotation: vmName,
					types.OvnPodAnnotationName:  podAnnotation,
				}
				if targetReady {
					annotations[kubevirtv1.MigrationTargetReadyTimestamp] = "2024-01-01T00:00:00Z"
				}
				return &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:              name,
						Namespace:         "test-ns",
						UID:               k8stypes.UID(name + "-uid"),
						Annotations:       annotations,
						Labels:            map[string]string{kubevirtv1.AppLabel: "virt-launcher", kubevirtv1.VirtualMachineNameLabel: vmName},
						CreationTimestamp: metav1.Time{Time: time.Now().Add(creationOffset)},
					},
					Spec:   corev1.PodSpec{NodeName: nodeName},
					Status: corev1.PodStatus{Phase: corev1.PodRunning},
				}
			}

			BeforeEach(func() {
				netInfo = &multinetworkmocks.NetInfo{}
				netInfo.On("EVPNVTEPName").Return("vtep1")
				netInfo.On("EVPNMACVRFVID").Return(100)
				netInfo.On("EVPNMACVRFVNI").Return(int32(10100))
				netInfo.On("GetNetworkName").Return("mynet")
				netInfo.On("GetNetworkID").Return(5)
				netInfo.On("IsPrimaryNetwork").Return(true)
				const nadKey = "test-ns/test-nad"
				fakeNM.NADNetworks = map[string]util.NetInfo{nadKey: netInfo}
				fakeNM.PrimaryNetworks = map[string]util.NetInfo{"test-ns": netInfo}

				sviName := GetEVPNL2SVIName(netInfo)
				ovsPortName := GetEVPNOVSPortName(netInfo)
				sviLink = &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: sviName, Index: 10}}
				ovsPortLink = &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: ovsPortName, Index: 20}}

				nlMock.On("LinkByName", sviName).Return(sviLink, nil)
				nlMock.On("LinkByName", ovsPortName).Return(ovsPortLink, nil)
			})

			It("does NOT program neighbors on target node before domain is ready", func() {
				sourcePod := newVirtLauncherPod("virt-launcher-source", sourceNode, -time.Minute, false)
				targetPod := newVirtLauncherPod("virt-launcher-target", nodeName, 0, false)
				ctrl.podLister = newFakePodLister(sourcePod, targetPod)

				Expect(ctrl.reconcilePod("test-ns/virt-launcher-target")).To(Succeed())

				nlMock.AssertNotCalled(GinkgoT(), "NeighSet", mock.Anything)

				By("verifying cache entry was created but neighbors were not programmed")
				ctrl.podNeighLock.Lock()
				_, exists := ctrl.podNeighbors["test-ns/virt-launcher-target"]
				ctrl.podNeighLock.Unlock()
				Expect(exists).To(BeTrue(), "cache entry should exist even though neighbors were deferred")
			})

			It("programs neighbors on target node after domain is ready", func() {
				sourcePod := newVirtLauncherPod("virt-launcher-source", sourceNode, -time.Minute, false)
				targetPod := newVirtLauncherPod("virt-launcher-target", nodeName, 0, true)
				ctrl.podLister = newFakePodLister(sourcePod, targetPod)

				nlMock.On("NeighSet", mock.Anything).Return(nil)

				Expect(ctrl.reconcilePod("test-ns/virt-launcher-target")).To(Succeed())

				mac, _ := net.ParseMAC("0a:58:0a:00:00:05")

				By("verifying FDB entry was added on OVS port")
				nlMock.AssertCalled(GinkgoT(), "NeighSet", mock.MatchedBy(func(n *netlink.Neigh) bool {
					return n.LinkIndex == ovsPortLink.Attrs().Index &&
						n.HardwareAddr.String() == mac.String() &&
						n.Vlan == 100
				}))

				By("verifying neighbor entry was added on SVI")
				nlMock.AssertCalled(GinkgoT(), "NeighSet", mock.MatchedBy(func(n *netlink.Neigh) bool {
					return n.LinkIndex == sviLink.Attrs().Index &&
						n.IP.Equal(net.ParseIP("10.0.0.5"))
				}))
			})

			It("does not panic when source pod is gone after completed migration", func() {
				// Post-migration: only target pod remains with migration-target-ready-timestamp.
				// DiscoverLiveMigrationStatus returns {SourcePod: nil, TargetPod: pod, State: TargetDomainReady}.
				// shouldDeleteNeighbors must handle nil SourcePod without panic.
				targetPod := newVirtLauncherPod("virt-launcher-target", nodeName, 0, true)
				ctrl.podLister = newFakePodLister(targetPod)

				nlMock.On("NeighSet", mock.Anything).Return(nil)

				Expect(ctrl.reconcilePod("test-ns/virt-launcher-target")).To(
					Succeed(), "target-only post-migration reconciliation should succeed",
				)
			})

			It("does not panic when source pod is gone and controller runs on different node", func() {
				// Same post-migration scenario but controller is on a different node.
				ctrl.nodeName = sourceNode

				targetPod := newVirtLauncherPod("virt-launcher-target", nodeName, 0, true)
				ctrl.podLister = newFakePodLister(targetPod)

				Expect(ctrl.reconcilePod("test-ns/virt-launcher-target")).To(
					Succeed(), "remote target-only post-migration reconciliation should succeed",
				)

				By("verifying remote controller does not program neighbors")
				nlMock.AssertNotCalled(GinkgoT(), "NeighSet", mock.Anything)
			})

			It("removes partial source entries if the pod disappears before retry", func() {
				ctrl.nodeName = sourceNode
				source := newVirtLauncherPod("virt-launcher-source", sourceNode, -time.Minute, false)
				source.Annotations[types.OvnPodAnnotationName] = `{"test-ns/test-nad":{"ip_addresses":["10.0.0.5/24","fd00::5/64"],"mac_address":"0a:58:0a:00:00:05"}}`
				target := newVirtLauncherPod("virt-launcher-target", nodeName, 0, false)
				ctrl.podLister = newFakePodLister(source, target)
				const key = "test-ns/virt-launcher-source"
				nlMock.On("NeighSet", mock.Anything).Return(func(n *netlink.Neigh) error {
					if n.IP.Equal(net.ParseIP("fd00::5")) {
						return syscall.ENOBUFS
					}
					return nil
				})
				Expect(ctrl.reconcilePod(key)).To(MatchError(syscall.ENOBUFS), "fail after writing the FDB and IPv4 neighbor")

				ctrl.podLister = newFakePodLister(target)
				nlMock.On("NeighDel", mock.Anything).Return(nil)
				Expect(ctrl.reconcilePod(key)).To(Succeed(), "clean up without a successful retry")
				nlMock.AssertCalled(GinkgoT(), "NeighDel", mock.MatchedBy(func(n *netlink.Neigh) bool {
					return n.LinkIndex == ovsPortLink.Attrs().Index && n.HardwareAddr.String() == "0a:58:0a:00:00:05"
				}))
				nlMock.AssertCalled(GinkgoT(), "NeighDel", mock.MatchedBy(func(n *netlink.Neigh) bool {
					return n.LinkIndex == sviLink.Attrs().Index && n.IP.Equal(net.ParseIP("10.0.0.5"))
				}))
			})

			It("deletes neighbors on source node after target domain is ready", func() {
				mac, _ := net.ParseMAC("0a:58:0a:00:00:05")
				sourceKey := "test-ns/virt-launcher-source"

				// Controller runs on source node for this test.
				ctrl.nodeName = sourceNode

				// Pre-seed cache as if source pod was previously reconciled.
				ctrl.podNeighbors[sourceKey] = &neighEntries{
					uid:         "virt-launcher-source-uid",
					sviName:     GetEVPNL2SVIName(netInfo),
					ovsPortName: GetEVPNOVSPortName(netInfo),
					macvrfVID:   100,
					ips:         []net.IP{net.ParseIP("10.0.0.5")},
					mac:         mac,
				}

				sourcePod := newVirtLauncherPod("virt-launcher-source", sourceNode, -time.Minute, false)
				targetPod := newVirtLauncherPod("virt-launcher-target", nodeName, 0, true)
				ctrl.podLister = newFakePodLister(sourcePod, targetPod)

				nlMock.On("NeighDel", mock.Anything).Return(nil)

				Expect(ctrl.reconcilePod(sourceKey)).To(Succeed())

				By("verifying FDB entry was deleted from OVS port")
				nlMock.AssertCalled(GinkgoT(), "NeighDel", mock.MatchedBy(func(n *netlink.Neigh) bool {
					return n.LinkIndex == ovsPortLink.Attrs().Index &&
						n.HardwareAddr.String() == mac.String()
				}))

				By("verifying neighbor entry was deleted from SVI")
				nlMock.AssertCalled(GinkgoT(), "NeighDel", mock.MatchedBy(func(n *netlink.Neigh) bool {
					return n.LinkIndex == sviLink.Attrs().Index &&
						n.IP.Equal(net.ParseIP("10.0.0.5"))
				}))

				By("verifying cache was cleared")
				_, exists := ctrl.podNeighbors[sourceKey]
				Expect(exists).To(BeFalse())
			})

			It("restores the cached source entries until the target domain is ready", func() {
				mac, _ := net.ParseMAC("0a:58:0a:00:00:05")
				sourceKey := "test-ns/virt-launcher-source"

				// Controller runs on the source node, which still holds the
				// programmed entries until the target domain becomes ready.
				ctrl.nodeName = sourceNode

				// Seed the cache with an IP that differs from the one in the
				// pod annotation, so a rebuild from the annotation is visible.
				programmedIP := net.ParseIP("10.0.0.99")
				ctrl.podNeighbors[sourceKey] = &neighEntries{
					uid:         "virt-launcher-source-uid",
					sviName:     GetEVPNL2SVIName(netInfo),
					ovsPortName: GetEVPNOVSPortName(netInfo),
					macvrfVID:   100,
					ips:         []net.IP{programmedIP},
					mac:         mac,
					programmed:  true,
				}

				sourcePod := newVirtLauncherPod("virt-launcher-source", sourceNode, -time.Minute, false)
				targetPod := newVirtLauncherPod("virt-launcher-target", nodeName, 0, false)
				ctrl.podLister = newFakePodLister(sourcePod, targetPod)

				nlMock.On("NeighSet", mock.Anything).Return(nil)
				Expect(ctrl.reconcilePod(sourceKey)).To(Succeed(), "keep the source active until the target is ready")

				By("restoring the source MAC and its previously programmed IP")
				nlMock.AssertCalled(GinkgoT(), "NeighSet", mock.MatchedBy(func(n *netlink.Neigh) bool {
					return n.LinkIndex == ovsPortLink.Attrs().Index && n.HardwareAddr.String() == mac.String()
				}))
				nlMock.AssertCalled(GinkgoT(), "NeighSet", mock.MatchedBy(func(n *netlink.Neigh) bool {
					return n.LinkIndex == sviLink.Attrs().Index && n.IP.Equal(programmedIP)
				}))
				nlMock.AssertNotCalled(GinkgoT(), "NeighDel", mock.Anything)

				By("verifying the cached entry was not rebuilt from the annotation")
				ctrl.podNeighLock.Lock()
				entry, exists := ctrl.podNeighbors[sourceKey]
				ctrl.podNeighLock.Unlock()
				Expect(exists).To(BeTrue())
				Expect(entry.programmed).To(BeTrue(), "entries are still installed in the kernel")
				Expect(entry.ips).To(HaveLen(1))
				Expect(entry.ips[0].String()).To(Equal(programmedIP.String()),
					"the cached IP list must keep describing what was installed")

				By("verifying the entry is still counted")
				pods, neighbors := countProgrammedEntries(ctrl.podNeighbors)
				Expect(pods).To(Equal(1))
				Expect(neighbors).To(Equal(1))
			})
		})

		It("resolves NAD keys after the network manager lock is released", func() {
			// The network manager holds its lock for the duration of DoWithLock callbacks, and
			// that lock is not reentrant. cleanStalePodEntries used to call GetNADKeysForNetwork
			// from inside the callback, which deadlocked ovnkube-node against concurrent NAD
			// updates. The stub below reproduces the real lock semantics; resolving NAD keys
			// outside the callback must let cleanup finish.
			Expect(config.PrepareTestConfig()).To(Succeed(),
				"the test config must be initialized before enabling the EVPN feature flags")
			DeferCleanup(func() {
				Expect(config.PrepareTestConfig()).To(Succeed(),
					"the test config must be reset so later specs start from the defaults")
			})
			config.OVNKubernetesFeature.EnableMultiNetwork = true
			config.OVNKubernetesFeature.EnableNetworkSegmentation = true
			config.OVNKubernetesFeature.EnableRouteAdvertisements = true
			config.OVNKubernetesFeature.EnableEVPN = true
			config.Gateway.Mode = config.GatewayModeLocal

			nlMock.On("LinkByName", mock.Anything).Return(nil, fmt.Errorf("link not found"))

			kubeClient := fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}})
			ovnClientset := &util.OVNClientset{
				KubeClient:                kubeClient,
				EgressServiceClient:       egressservicefake.NewClientset(),
				EgressIPClient:            egressipfake.NewClientset(),
				AdminPolicyRouteClient:    adminpolicybasedroutefake.NewClientset(),
				NetworkAttchDefClient:     nadfake.NewSimpleClientset(),
				UserDefinedNetworkClient:  udnfake.NewClientset(),
				RouteAdvertisementsClient: routeadvertisementsfake.NewClientset(),
				FRRClient:                 frrfake.NewSimpleClientset(),
				UplinkClient:              uplinkfake.NewSimpleClientset(),
				VTEPClient:                vtepfake.NewSimpleClientset(),
			}
			wf, err := factory.NewNodeWatchFactory(ovnClientset.GetNodeClientset(), nodeName)
			Expect(err).NotTo(HaveOccurred(), "the node watch factory must be created")
			Expect(wf.Start()).To(Succeed(), "the node watch factory must start")
			DeferCleanup(wf.Shutdown)

			ctrl, err = NewController(nodeName, wf, &kube.Kube{KClient: kubeClient}, nil, &networkmanager.FakeNetworkManager{}, nil, &fakeAddressManager{})
			Expect(err).NotTo(HaveOccurred(), "the EVPN pod controller must be created")
			DeferCleanup(ctrl.Stop)

			netInfo := &multinetworkmocks.NetInfo{}
			netInfo.On("EVPNVTEPName").Return("vtep1")
			netInfo.On("GetNetworkName").Return("mynet")
			netInfo.On("GetNetworkID").Return(5)

			ctrl.networkMgr = &lockedNetworkManager{
				FakeNetworkManager: &networkmanager.FakeNetworkManager{
					PrimaryNetworks: map[string]util.NetInfo{"test-ns": netInfo},
					NADNetworks:     map[string]util.NetInfo{"test-ns/test-nad": netInfo},
				},
			}

			done := make(chan error, 1)
			go func() { done <- ctrl.cleanStalePodEntries() }()

			Eventually(done, 5*time.Second).Should(Receive(BeNil()),
				"cleanStalePodEntries must return instead of deadlocking on the network manager lock")
		})
	})
})
