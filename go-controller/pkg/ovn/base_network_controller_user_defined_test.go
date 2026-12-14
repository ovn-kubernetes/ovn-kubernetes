// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	gotesting "testing"
	"time"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	nettypes "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	kubevirtv1 "kubevirt.io/api/core/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	fakecore "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	utilnet "k8s.io/utils/net"
	"k8s.io/utils/ptr"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	libovsdbmodel "github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	ipallocator "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/allocator/ip"
	ovncnitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	podcontroller "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controllers/pod"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	libovsdbutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	addressset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/address_set"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/addresssetmanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/controller/udnenabledsvc"
	logicalswitchmanager "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/logical_switch_manager"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// libovsdb can return a cached row even when registration was canceled during the read.
type cancelStartupPortReadClient struct {
	libovsdbclient.Client
	cancel           context.CancelFunc
	readsUntilCancel int
}

func (c *cancelStartupPortReadClient) onRead() {
	c.readsUntilCancel--
	if c.readsUntilCancel == 0 {
		c.cancel()
	}
}

func (c *cancelStartupPortReadClient) Get(ctx context.Context, object libovsdbmodel.Model) error {
	err := c.Client.Get(ctx, object)
	c.onRead()
	return err
}

func (c *cancelStartupPortReadClient) Where(models ...libovsdbmodel.Model) libovsdbclient.ConditionalAPI {
	c.onRead()
	return c.Client.Where(models...)
}

type replacePodPortAfterReadClient struct {
	libovsdbclient.Client
	replacement *nbdb.LogicalSwitchPort
	switchName  string
	once        sync.Once
}

func (c *replacePodPortAfterReadClient) Get(ctx context.Context, object libovsdbmodel.Model) error {
	if err := c.Client.Get(ctx, object); err != nil {
		return err
	}
	port, ok := object.(*nbdb.LogicalSwitchPort)
	if !ok || port.Name != c.replacement.Name {
		return nil
	}
	var err error
	c.once.Do(func() {
		sw := &nbdb.LogicalSwitch{Name: c.switchName}
		err = libovsdbops.DeleteLogicalSwitchPorts(c.Client, sw, port.DeepCopy())
		if err == nil {
			err = libovsdbops.CreateOrUpdateLogicalSwitchPortsOnSwitch(c.Client, sw, c.replacement)
		}
	})
	return err
}

type failSecondPodPortDeleteClient struct {
	libovsdbclient.Client
	portDeletes int
	cancel      context.CancelFunc
}

type observedUserDefinedPodHandler struct {
	*BaseUserDefinedNetworkController
	reconciled chan error
}

func (h *observedUserDefinedPodHandler) ReconcilePod(ctx context.Context, oldPod, newPod *corev1.Pod, lastState interface{}) (interface{}, error) {
	state, err := h.BaseUserDefinedNetworkController.ReconcilePod(ctx, oldPod, newPod, lastState)
	if newPod != nil {
		select {
		case h.reconciled <- err:
		default:
		}
	}
	return state, err
}

type failSecondPodPortCreateClient struct {
	libovsdbclient.Client
	portCreates int
}

func (c *failSecondPodPortCreateClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	createsPort := false
	for _, op := range ops {
		if op.Op == ovsdb.OperationInsert && op.Table == nbdb.LogicalSwitchPortTable {
			createsPort = true
			if c.portCreates > 0 {
				return nil, fmt.Errorf("injected second NAD setup failure")
			}
		}
	}
	results, err := c.Client.Transact(ctx, ops...)
	if err == nil && createsPort {
		c.portCreates++
	}
	return results, err
}

// Transact fails the second port deletion, regardless of NAD iteration order.
func (c *failSecondPodPortDeleteClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	deletesPort := false
	for _, op := range ops {
		if op.Op == ovsdb.OperationDelete && op.Table == nbdb.LogicalSwitchPortTable {
			deletesPort = true
			if c.portDeletes > 0 {
				return nil, fmt.Errorf("injected second NAD cleanup failure")
			}
		}
	}
	results, err := c.Client.Transact(ctx, ops...)
	if err == nil && deletesPort {
		c.portDeletes++
		if c.cancel != nil {
			c.cancel()
		}
	}
	return results, err
}

var _ = Describe("BaseUserDefinedNetworkController", func() {
	var (
		nad = ovntest.GenerateNAD("bluenet", "rednad", "greenamespace",
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRolePrimary)
	)
	BeforeEach(func() {
		// Restore global default values before each testcase
		Expect(config.PrepareTestConfig()).To(Succeed())
	})

	const (
		deleteTestNetworkName  = "bluenet"
		deleteTestNADNamespace = "greenamespace"
		deleteTestNADName      = "rednad"
		deleteTestPodName      = "pod-a"
		deleteTestNodeName     = "node-a"
		deleteTestNADKey       = deleteTestNADNamespace + "/" + deleteTestNADName
	)

	addSecondaryPodNetworkAnnotationForNADWithIP := func(pod *corev1.Pod, nadKey, podIP string) {
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		mac, err := net.ParseMAC("0a:58:64:80:00:03")
		Expect(err).NotTo(HaveOccurred(), "parse the secondary pod MAC address")
		ip, ipNet, err := net.ParseCIDR(podIP)
		Expect(err).NotTo(HaveOccurred(), "parse the secondary pod CIDR")
		ipNet.IP = ip
		pod.Annotations, err = util.MarshalPodAnnotation(pod.Annotations, &util.PodAnnotation{
			MAC:      mac,
			IPs:      []*net.IPNet{ipNet},
			Role:     types.NetworkRoleSecondary,
			TunnelID: int(ip[len(ip)-1]),
		}, nadKey)
		Expect(err).NotTo(HaveOccurred())
	}
	setSecondaryPodNetworkForNADWithIP := func(pod *corev1.Pod, nadKey, podIP string) {
		pod.Annotations = map[string]string{nettypes.NetworkAttachmentAnnot: nadKey}
		addSecondaryPodNetworkAnnotationForNADWithIP(pod, nadKey, podIP)
	}
	setSecondaryPodNetworkWithIP := func(pod *corev1.Pod, podIP string) {
		setSecondaryPodNetworkForNADWithIP(pod, deleteTestNADKey, podIP)
	}
	setSecondaryPodNetwork := func(pod *corev1.Pod) {
		setSecondaryPodNetworkWithIP(pod, "100.128.0.3/16")
	}
	newDeleteTestNode := func() *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: deleteTestNodeName,
			Annotations: map[string]string{
				util.OvnNodeChassisID: chassisIDForNode(deleteTestNodeName),
			},
		}}
	}

	newDeleteTestPodLSP := func(pod *corev1.Pod, nadKey, topology, address string) *nbdb.LogicalSwitchPort {
		name := util.GetUserDefinedNetworkLogicalPortName(pod.Namespace, pod.Name, nadKey)
		lsp := &nbdb.LogicalSwitchPort{
			UUID:      name + "-UUID",
			Name:      name,
			Addresses: []string{address},
			ExternalIDs: map[string]string{
				"pod":                   "true",
				"namespace":             pod.Namespace,
				types.NetworkExternalID: deleteTestNetworkName,
				types.NADExternalID:     nadKey,
			},
		}
		if topology != "" {
			lsp.ExternalIDs[types.TopologyExternalID] = topology
		}
		return lsp
	}
	newDeleteTestSwitch := func(name string, ports ...*nbdb.LogicalSwitchPort) *nbdb.LogicalSwitch {
		logicalSwitch := &nbdb.LogicalSwitch{UUID: name + "-UUID", Name: name}
		for _, port := range ports {
			logicalSwitch.Ports = append(logicalSwitch.Ports, port.UUID)
		}
		return logicalSwitch
	}
	startDeleteTestController := func(nad *nettypes.NetworkAttachmentDefinition, dbSetup libovsdbtest.TestSetup,
		objects ...runtime.Object) (*FakeOVN, userDefinedNetworkControllerInfo) {
		GinkgoHelper()
		fakeOVN := NewFakeOVN(false, deleteTestNodeName)
		fakeOVN.startWithDBSetup(dbSetup, objects...)
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nad)).To(Succeed(), "initialize the user-defined network controller")
		return fakeOVN, fakeOVN.userDefinedNetworkControllers[deleteTestNetworkName]
	}

	seedPodPolicy := func(bnc *BaseUserDefinedNetworkController, pod *corev1.Pod, ports map[string]string) *networkPolicy {
		GinkgoHelper()
		policy := getPortNetworkPolicy("cleanup-policy", pod.Namespace, "role", "selected", 80)
		np := NewNetworkPolicy(policy)
		selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
		Expect(err).NotTo(HaveOccurred(), "parse the pod selector")
		np.localPodSelector = selector
		np.portGroupName = bnc.getNetworkPolicyPGName(np.namespace, np.name)
		Expect(bnc.addPolicyToDefaultPortGroups(np, &libovsdbutil.ACLLoggingLevels{})).To(Succeed(), "prepare default-deny groups")
		Expect(libovsdbops.CreateOrUpdatePortGroups(bnc.nbClient, &nbdb.PortGroup{Name: np.portGroupName, Ports: portGroupPortUUIDs(ports)})).To(Succeed(), "seed policy membership")
		Expect(bnc.denyPGAddPorts(np, ports, nil)).To(Succeed(), "seed default-deny membership")
		np.setLocalPortsForPod(pod, ports)
		bnc.networkPolicies.Store(np.getKey(), np)
		bnc.addNetworkPolicyToNamespaceIndex(np)
		return np
	}

	It("reconciles a remote Layer3 pod before its zone publishes the network annotation", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		config.OVNKubernetesFeature.EnableNetworkSegmentation = true
		primary := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRolePrimary)
		ovntest.AnnotateNADWithNetworkID("3", primary)
		pod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, "node-remote", "")
		pod.Labels["role"] = "selected"
		stale := newDeleteTestPodLSP(pod, deleteTestNADKey, types.Layer3Topology, "0a:58:64:80:00:03 100.128.0.3")
		stale.Options = map[string]string{"iface-id-ver": "old-uid"}
		sw := newDeleteTestSwitch(util.GetUserDefinedNetworkPrefix(deleteTestNetworkName)+deleteTestNodeName, stale)
		_, controller := startDeleteTestController(primary, libovsdbtest.TestSetup{
			NBData: []libovsdbtest.TestData{sw, stale},
		}, pod, newDeleteTestNode(),
			newUDNNamespace(pod.Namespace), &nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*primary}})
		bnc := controller.bnc
		port, err := libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{Name: stale.Name})
		Expect(err).NotTo(HaveOccurred(), "read the previous pod's local port")
		np := seedPodPolicy(bnc, pod, map[string]string{port.Name: port.UUID})
		expected, err := bnc.PodExpectedOnNetwork(pod)
		Expect(err).NotTo(HaveOccurred(), "resolve the primary network")
		Expect(expected).To(BeTrue(), "the remote pod belongs to this network")
		state, err := bnc.ReconcilePod(context.Background(), nil, pod, nil)
		Expect(err).NotTo(HaveOccurred(), "remote Layer3 policy work does not need a local port")
		Expect(state).To(BeNil(), "the remote zone owns the port")
		Expect(np.getLocalPortsForPod(pod)).To(BeEmpty(), "retire the old local policy entry")
		pg, err := libovsdbops.GetPortGroup(bnc.nbClient, &nbdb.PortGroup{Name: np.portGroupName})
		Expect(err).NotTo(HaveOccurred(), "read the reconciled policy port group")
		Expect(pg.Ports).To(BeEmpty(), "the remote pod must not inherit local membership")
	})

	startLayer2Controller := func(pod *corev1.Pod) (*FakeOVN, *BaseUserDefinedNetworkController) {
		GinkgoHelper()
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + types.OVNLayer2Switch
		fakeOVN, controller := startDeleteTestController(nad,
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{newDeleteTestSwitch(switchName)}},
			pod, newDeleteTestNode(), &nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}})
		bnc := controller.bnc
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName, ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())
		return fakeOVN, bnc
	}

	It("retries a malformed annotation while waiting for another attachment", func() {
		pod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "")
		pod.Annotations = map[string]string{
			nettypes.NetworkAttachmentAnnot: deleteTestNADKey + "," + deleteTestNADKey,
			types.OvnPodAnnotationName:      fmt.Sprintf(`{"%s":{"mac_address":"invalid"}}`, deleteTestNADKey),
		}
		_, bnc := startLayer2Controller(pod)
		_, err := bnc.ReconcilePod(context.Background(), nil, pod, nil)
		Expect(err).To(MatchError(ContainSubstring("failed to parse pod MAC")))
		Expect(errors.Is(err, podcontroller.ErrPodAnnotationPending)).To(BeFalse(), "the second attachment must not mask the failure")
	})

	It("sets up a Layer2 port when the cluster manager publishes the pod annotation", func() {
		pod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "")
		pod.Annotations = map[string]string{nettypes.NetworkAttachmentAnnot: deleteTestNADKey}
		fakeOVN, bnc := startLayer2Controller(pod)
		Expect(bnc.WatchPods(context.Background())).To(Succeed(), "registration waits for the first attempt")
		port := &nbdb.LogicalSwitchPort{Name: bnc.GetLogicalPortName(pod, deleteTestNADKey)}
		_, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, port)
		Expect(err).To(MatchError(libovsdbclient.ErrNotFound))

		updated := pod.DeepCopy()
		updated.ResourceVersion = "2"
		setSecondaryPodNetwork(updated)
		_, err = fakeOVN.fakeClient.KubeClient.CoreV1().Pods(pod.Namespace).Update(context.Background(), updated, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() error {
			_, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, port)
			return err
		}).Should(Succeed(), "the pod update must wake the waiting network")
	})

	It("only reports bootstrap pods without retained network state as empty", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		otherNAD := ovntest.GenerateNAD("othernet", "othernad", deleteTestNADNamespace,
			types.Layer3Topology, "10.50.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		ovntest.AnnotateNADWithNetworkID("4", otherNAD)
		unrelated := ovntest.NewPod("unrelated-ns", "unrelated", deleteTestNodeName, "")
		otherNetwork := ovntest.NewPod(deleteTestNADNamespace, "other-network", deleteTestNodeName, "")
		setSecondaryPodNetworkForNADWithIP(otherNetwork, deleteTestNADNamespace+"/othernad", "10.50.0.3/16")
		reserved := ovntest.NewPod(deleteTestNADNamespace, "reserved", deleteTestNodeName, "")
		setSecondaryPodNetwork(reserved)
		detached := ovntest.NewPod(deleteTestNADNamespace, "detached", deleteTestNodeName, "")
		addSecondaryPodNetworkAnnotationForNADWithIP(detached, deleteTestNADKey, "100.128.0.4/16")
		malformed := ovntest.NewPod(deleteTestNADNamespace, "malformed", deleteTestNodeName, "")
		malformed.Annotations = map[string]string{types.OvnPodAnnotationName: "invalid"}
		unknownNAD := ovntest.NewPod(deleteTestNADNamespace, "unknown-nad", deleteTestNodeName, "")
		addSecondaryPodNetworkAnnotationForNADWithIP(unknownNAD, "ns/gone", "100.128.0.5/16")
		partial := ovntest.NewPod(deleteTestNADNamespace, "partial", deleteTestNodeName, "")
		portOnly := ovntest.NewPod("orphan-ns", "port-only", deleteTestNodeName, "")
		named := ovntest.NewPod(deleteTestNADNamespace, "named", deleteTestNodeName, "")
		unattached := ovntest.NewPod(deleteTestNADNamespace, "unattached", deleteTestNodeName, "")
		pods := []*corev1.Pod{unrelated, otherNetwork, reserved, detached, malformed, unknownNAD, partial, portOnly, named, unattached}
		objects := []runtime.Object{newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad, *otherNAD}}}
		for _, pod := range pods {
			pod.UID = k8stypes.UID(pod.Name)
			objects = append(objects, pod)
		}
		// The startup sweep skips other switches. Cleanup still needs to
		// find a previous pod's port when its replacement has no annotation.
		oldPort := newDeleteTestPodLSP(portOnly, deleteTestNADKey, types.Layer3Topology, "0a:58:64:80:00:06 100.128.0.6")
		oldPort.Options = map[string]string{"iface-id-ver": "previous-uid"}
		namedPort := newDeleteTestPodLSP(named, deleteTestNADKey, types.Layer3Topology, "0a:58:64:80:00:07 100.128.0.7")
		namedPort.Options = map[string]string{"iface-id-ver": string(named.UID)}
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + deleteTestNodeName
		fakeOVN := NewFakeOVN(false, deleteTestNodeName)
		fakeOVN.startWithDBSetup(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{
			&nbdb.LogicalSwitch{Name: switchName},
			&nbdb.LogicalSwitch{Name: "other-switch", Ports: []string{oldPort.UUID, namedPort.UUID}}, oldPort, namedPort,
		}}, objects...)
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nad)).To(Succeed())
		bnc := fakeOVN.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		Eventually(func() string {
			return bnc.networkManager.GetNetworkNameForNADKey(deleteTestNADNamespace + "/othernad")
		}).Should(Equal("othernet"))
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName, ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())
		bnc.rememberIncompletePodPorts(partial, map[string]*lpInfo{
			deleteTestNADKey: {podUID: partial.UID, appliedNetworkName: deleteTestNetworkName},
		})

		originalPort, err := libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{Name: oldPort.Name})
		Expect(err).NotTo(HaveOccurred())
		emptyPods, err := bnc.SyncPods(context.Background(), pods)
		Expect(err).NotTo(HaveOccurred())
		Expect(emptyPods.UnsortedList()).To(ConsistOf(unrelated.UID, otherNetwork.UID, unattached.UID))
		preservedPort, err := libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{Name: oldPort.Name})
		Expect(err).NotTo(HaveOccurred(), "bootstrap must preserve the port on another switch")
		Expect(preservedPort.UUID).To(Equal(originalPort.UUID))
		otherSwitch, err := libovsdbops.GetLogicalSwitch(bnc.nbClient, &nbdb.LogicalSwitch{Name: "other-switch"})
		Expect(err).NotTo(HaveOccurred())
		Expect(otherSwitch.Ports).To(ContainElement(originalPort.UUID))
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(reserved, deleteTestNADKey),
			ovntest.MustParseIPNets("100.128.0.3/16"))).To(BeTrue(), "an annotation can restore IPAM without an LSP")
	})

	testDesiredNADPortReconcile := func(preserveDesiredPort bool) {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		alternateNADName := "blue-nad"
		alternateNADKey := deleteTestNADNamespace + "/" + alternateNADName
		nadA := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		nadB := ovntest.GenerateNAD(deleteTestNetworkName, alternateNADName, deleteTestNADNamespace,
			types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nadA)
		ovntest.AnnotateNADWithNetworkID("3", nadB)

		oldPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
		oldPod.UID = "stable-pod-uid"
		setSecondaryPodNetworkForNADWithIP(oldPod, deleteTestNADKey, "100.128.0.3/16")
		if preserveDesiredPort {
			oldPod.Annotations[nettypes.NetworkAttachmentAnnot] = deleteTestNADKey + "," + alternateNADKey
			addSecondaryPodNetworkAnnotationForNADWithIP(oldPod, alternateNADKey, "100.128.0.4/16")
		}
		newPod := oldPod.DeepCopy()
		setSecondaryPodNetworkForNADWithIP(newPod, alternateNADKey, "100.128.0.4/16")

		oldPortName := util.GetUserDefinedNetworkLogicalPortName(oldPod.Namespace, oldPod.Name, deleteTestNADKey)
		newPortName := util.GetUserDefinedNetworkLogicalPortName(newPod.Namespace, newPod.Name, alternateNADKey)
		oldLSP := &nbdb.LogicalSwitchPort{
			UUID:      oldPortName + "-UUID",
			Name:      oldPortName,
			Addresses: []string{"0a:58:64:80:00:03 100.128.0.3"},
			Options:   map[string]string{"iface-id-ver": string(oldPod.UID)},
			ExternalIDs: map[string]string{
				"pod":                    "true",
				"namespace":              oldPod.Namespace,
				types.NetworkExternalID:  deleteTestNetworkName,
				types.NADExternalID:      deleteTestNADKey,
				types.TopologyExternalID: types.Layer2Topology,
			},
		}
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + types.OVNLayer2Switch
		logicalSwitch := &nbdb.LogicalSwitch{
			UUID: switchName + "-UUID", Name: switchName, Ports: []string{oldLSP.UUID},
		}
		nbData := []libovsdbtest.TestData{logicalSwitch, oldLSP}
		if preserveDesiredPort {
			desiredLSP := &nbdb.LogicalSwitchPort{
				UUID:      newPortName + "-preserved-UUID",
				Name:      newPortName,
				Addresses: []string{"0a:58:64:80:00:03 100.128.0.4"},
				Options:   map[string]string{"iface-id-ver": string(oldPod.UID)},
				ExternalIDs: map[string]string{
					"pod":                    "true",
					"namespace":              oldPod.Namespace,
					types.NetworkExternalID:  deleteTestNetworkName,
					types.NADExternalID:      alternateNADKey,
					types.TopologyExternalID: types.Layer2Topology,
				},
			}
			logicalSwitch.Ports = append(logicalSwitch.Ports, desiredLSP.UUID)
			nbData = append(nbData, desiredLSP)
		}

		fakeOVN := NewFakeOVN(false, deleteTestNodeName)
		fakeOVN.startWithDBSetup(
			libovsdbtest.TestSetup{NBData: nbData},
			newPod,
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nadA, *nadB}},
		)
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nadA)).To(Succeed())
		controller := fakeOVN.userDefinedNetworkControllers[deleteTestNetworkName]
		Expect(controller.bnc.lsManager.AddOrUpdateSwitch(switchName,
			ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())

		persistedOldLSP, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: oldPortName})
		Expect(err).NotTo(HaveOccurred())
		appliedPortInfo := controller.bnc.logicalPortCache.add(oldPod, switchName, deleteTestNADKey,
			deleteTestNetworkName, persistedOldLSP.UUID, ovntest.MustParseMAC("0a:58:64:80:00:03"),
			ovntest.MustParseIPNets("100.128.0.3/16"))
		appliedState := map[string]*lpInfo{deleteTestNADKey: appliedPortInfo}
		var preservedDesiredUUID string
		if preserveDesiredPort {
			persistedDesiredLSP, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient,
				&nbdb.LogicalSwitchPort{Name: newPortName})
			Expect(err).NotTo(HaveOccurred())
			appliedState[alternateNADKey] = controller.bnc.logicalPortCache.add(oldPod, switchName, alternateNADKey,
				deleteTestNetworkName, persistedDesiredLSP.UUID, ovntest.MustParseMAC("0a:58:64:80:00:03"),
				ovntest.MustParseIPNets("100.128.0.4/16"))
			preservedDesiredUUID = persistedDesiredLSP.UUID
		}

		// Both malformed and valid selection edits must preserve an applied
		// attachment while its logical port still exists.
		rejectedPod := newPod.DeepCopy()
		rejectedPod.Annotations[nettypes.NetworkAttachmentAnnot] = "["
		expected, err := controller.bnc.PodExpectedOnNetwork(rejectedPod)
		Expect(err).NotTo(HaveOccurred())
		Expect(expected).To(BeTrue(), "invalid selection must reach reconciliation instead of triggering teardown")
		_, err = controller.bnc.ReconcilePod(context.Background(), oldPod, rejectedPod, appliedState)
		var configErr *podcontroller.PodConfigurationError
		Expect(errors.As(err, &configErr)).To(BeTrue(), "report rejection without claiming the observation was applied")
		preservedLSP, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: oldPortName})
		Expect(err).NotTo(HaveOccurred(), "rejected selection must preserve the old attachment")
		Expect(preservedLSP.UUID).To(Equal(appliedState[deleteTestNADKey].uuid))

		expected, err = controller.bnc.PodExpectedOnNetwork(newPod)
		Expect(err).NotTo(HaveOccurred())
		Expect(expected).To(BeTrue())
		state, err := controller.bnc.ReconcilePod(context.Background(), oldPod, newPod, appliedState)
		Expect(err).NotTo(HaveOccurred())

		preservedLSP, err = libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: oldPortName})
		Expect(err).NotTo(HaveOccurred(), "selection changes must preserve an applied port")
		Expect(preservedLSP.UUID).To(Equal(persistedOldLSP.UUID))
		persistedDesiredLSP, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: newPortName})
		Expect(err).NotTo(HaveOccurred())
		stateMap, ok := state.(map[string]*lpInfo)
		Expect(ok).To(BeTrue())
		Expect(stateMap).To(HaveKey(alternateNADKey))
		Expect(stateMap).To(HaveKey(deleteTestNADKey), "keep teardown state for the live attachment")
		if preserveDesiredPort {
			Expect(persistedDesiredLSP.UUID).To(Equal(preservedDesiredUUID))
			Expect(stateMap[alternateNADKey].uuid).To(Equal(persistedDesiredLSP.UUID))
		}

		Expect(libovsdbops.DeleteLogicalSwitchPorts(fakeOVN.nbClient, &nbdb.LogicalSwitch{Name: switchName}, preservedLSP)).To(Succeed())
		Eventually(func() error {
			_, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{UUID: preservedLSP.UUID})
			return err
		}).Should(MatchError(libovsdbclient.ErrNotFound), "observe port removal before retiring its state")
		state, err = controller.bnc.ReconcilePod(context.Background(), newPod, newPod, state)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.(map[string]*lpInfo)).To(HaveLen(1))
		Expect(state.(map[string]*lpInfo)).To(HaveKey(alternateNADKey))
	}

	It("preserves an applied NAD port while adding a newly selected port", func() {
		testDesiredNADPortReconcile(false)
	})

	It("preserves both applied NAD ports after one is deselected", func() {
		testDesiredNADPortReconcile(true)
	})

	DescribeTable("retains ports from an unsuccessful reconcile until deletion", func(hadAppliedState, invalidateCache, deletePod bool) {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nadBKey := deleteTestNADNamespace + "/blue-nad"
		nadCKey := deleteTestNADNamespace + "/pending-nad"
		var nads []nettypes.NetworkAttachmentDefinition
		for _, name := range []string{deleteTestNADName, "blue-nad", "pending-nad"} {
			nad := ovntest.GenerateNAD(deleteTestNetworkName, name, deleteTestNADNamespace,
				types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
			ovntest.AnnotateNADWithNetworkID("3", nad)
			nads = append(nads, *nad)
		}
		pod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.4")
		pod.UID = "stable-pod-uid"
		setSecondaryPodNetworkForNADWithIP(pod, nadBKey, "100.128.0.4/16")
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + types.OVNLayer2Switch
		fakeOVN := NewFakeOVN(false, deleteTestNodeName)
		fakeOVN.startWithDBSetup(
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{&nbdb.LogicalSwitch{Name: switchName}}},
			pod, newDeleteTestNode(), &nettypes.NetworkAttachmentDefinitionList{Items: nads},
		)
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(&nads[0])).To(Succeed())
		controller := fakeOVN.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		Expect(controller.lsManager.AddOrUpdateSwitch(switchName,
			ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())

		var appliedPod *corev1.Pod
		var state interface{}
		var err error
		if hadAppliedState {
			state, err = controller.ReconcilePod(context.Background(), nil, pod, nil)
			Expect(err).NotTo(HaveOccurred())
			appliedPod = pod
		}
		failedPod := pod.DeepCopy()
		failedPod.Annotations[nettypes.NetworkAttachmentAnnot] = deleteTestNADKey + "," + nadBKey + "," + nadCKey
		addSecondaryPodNetworkAnnotationForNADWithIP(failedPod, deleteTestNADKey, "100.128.0.3/16")
		// A and B commit, but C has no cluster-manager IP annotation yet.
		_, err = controller.ReconcilePod(context.Background(), appliedPod, failedPod, state)
		Expect(err).To(MatchError(podcontroller.ErrPodAnnotationPending))
		portA := util.GetUserDefinedNetworkLogicalPortName(pod.Namespace, pod.Name, deleteTestNADKey)
		portB := util.GetUserDefinedNetworkLogicalPortName(pod.Namespace, pod.Name, nadBKey)
		previousA, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: portA})
		Expect(err).NotTo(HaveOccurred(), "the failed reconcile actually committed A")
		previousB, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: portB})
		Expect(err).NotTo(HaveOccurred())
		if invalidateCache {
			controller.logicalPortCache.removeAllForNetwork(deleteTestNetworkName)
			Expect(controller.logicalPortCache.activePortUUIDs(pod, deleteTestNetworkName)).To(BeEmpty())
		}

		if deletePod {
			// Neither this annotation nor the successful snapshot includes A.
			_, err = controller.ReconcilePod(context.Background(), pod, nil, state)
		} else {
			state, err = controller.ReconcilePod(context.Background(), appliedPod, pod, state)
		}
		Expect(err).NotTo(HaveOccurred())
		if !deletePod {
			currentA, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: portA})
			Expect(err).NotTo(HaveOccurred(), "a selection edit must preserve the partially applied port")
			Expect(currentA.UUID).To(Equal(previousA.UUID))
			currentB, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: portB})
			Expect(err).NotTo(HaveOccurred())
			Expect(currentB.UUID).To(Equal(previousB.UUID), "a still-desired port must be preserved")
			Expect(state.(map[string]*lpInfo)).To(HaveLen(2), "successful state must retain both committed ports")
			_, pending := controller.incompletePodPorts.Load(podReconcileKey(pod))
			Expect(pending).To(BeFalse(), "successful reconciliation moves partial state into the applied snapshot")
			_, err = controller.ReconcilePod(context.Background(), pod, nil, state)
			Expect(err).NotTo(HaveOccurred(), "delete ports omitted from the latest annotation too")
		}
		for _, portName := range []string{portA, portB} {
			Eventually(func() error {
				_, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: portName})
				return err
			}).Should(MatchError(libovsdbclient.ErrNotFound), "delete committed attachment %s", portName)
		}
		_, pending := controller.incompletePodPorts.Load(podReconcileKey(pod))
		Expect(pending).To(BeFalse(), "successful reconciliation retires partial-state tracking")
	},
		Entry("after a failed first add", false, false, false),
		Entry("after a failed update", true, false, false),
		Entry("after cache invalidation", false, true, false),
		Entry("after a failed update and cache invalidation", true, true, false),
		Entry("on deletion after a failed first add", false, false, true),
		Entry("on deletion after a failed update", true, false, true),
		Entry("on deletion after cache invalidation", false, true, true),
		Entry("on deletion after a failed update and cache invalidation", true, true, true),
	)

	It("does not merge another UID or network's cached ports into partial reconciliation", func() {
		fakeOVN := NewFakeOVN(false, deleteTestNodeName)
		fakeOVN.startWithDBSetup(libovsdbtest.TestSetup{})
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nad)).To(Succeed())
		controller := fakeOVN.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		pod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "")
		pod.UID = "old-uid"
		replacement := pod.DeepCopy()
		replacement.UID = "replacement-uid"
		controller.logicalPortCache.add(pod, "switch", "old-nad", deleteTestNetworkName, "old-port", nil, nil)
		controller.logicalPortCache.add(replacement, "switch", "new-nad", deleteTestNetworkName, "new-port", nil, nil)
		controller.logicalPortCache.add(pod, "switch", "other-nad", "other-network", "other-port", nil, nil)
		oldPorts := controller.podPortsForReconcile(pod, nil)
		Expect(oldPorts).To(HaveLen(1))
		Expect(oldPorts).To(HaveKey("old-nad"))
		controller.incompletePodPorts.Store(podReconcileKey(pod), oldPorts)
		newPorts := controller.podPortsForReconcile(replacement, nil)
		Expect(newPorts).To(HaveLen(1))
		Expect(newPorts).To(HaveKey("new-nad"))
	})

	It("uses a valid pod annotation directly when the applied cache is empty", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		pod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
		setSecondaryPodNetwork(pod)

		lspName := util.GetUserDefinedNetworkLogicalPortName(pod.Namespace, pod.Name, deleteTestNADKey)
		// Omit the NAD external ID so both indexed discovery and a switch scan
		// reject this port. Direct deletion only needs the valid pod annotation.
		lsp := &nbdb.LogicalSwitchPort{
			UUID:      lspName + "-UUID",
			Name:      lspName,
			Addresses: []string{"0a:58:64:80:00:03 100.128.0.3"},
			ExternalIDs: map[string]string{
				"pod":                   "true",
				"namespace":             pod.Namespace,
				types.NetworkExternalID: deleteTestNetworkName,
			},
		}
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + types.OVNLayer2Switch
		logicalSwitch := newDeleteTestSwitch(switchName, lsp)

		fakeOVN, controller := startDeleteTestController(nad,
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{logicalSwitch, lsp}},
			pod,
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
		)
		Eventually(func() string {
			return controller.bnc.networkManager.GetNetworkNameForNADKey(deleteTestNADKey)
		}, 2*time.Second).Should(Equal(deleteTestNetworkName), "wait for the annotated NAD to map to this network")
		Expect(controller.bnc.getPortInfoForUserDefinedNetwork(pod)).To(BeNil(), "start cleanup without cached state so deletion must use the valid pod annotation")

		Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(), pod, nil)).To(Succeed(), "delete the port using its valid pod annotation without discovery")
		_, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: lspName})
		Expect(errors.Is(err, libovsdbclient.ErrNotFound)).To(BeTrue(), "the deleted pod port %s must be absent: %v", lspName, err)
	})

	It("uses indexed discovery for a valid annotation without this network", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		pod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "10.244.0.3")
		var err error
		pod.Annotations, err = util.MarshalPodAnnotation(pod.Annotations, &util.PodAnnotation{
			MAC:  ovntest.MustParseMAC("0a:58:0a:f4:00:03"),
			IPs:  ovntest.MustParseIPNets("10.244.0.3/24"),
			Role: types.NetworkRolePrimary,
		}, types.DefaultNetworkName)
		Expect(err).NotTo(HaveOccurred(), "marshal the default-network annotation")

		staleLSP := newDeleteTestPodLSP(pod, deleteTestNADKey, "", "0a:58:64:80:00:03 100.128.0.3")
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + types.OVNLayer2Switch
		// A full predicate scan would inspect this matching malformed row and
		// return an error because it has no NAD external ID. Indexed discovery
		// finds the detached port by its current NAD mapping without touching it.
		poisonDiscoveryLSP := &nbdb.LogicalSwitchPort{
			UUID: "poison-unrelated-discovery-UUID",
			Name: "poison-unrelated-discovery_" + util.GetLogicalPortName(pod.Namespace, pod.Name),
			ExternalIDs: map[string]string{
				"pod":                   "true",
				"namespace":             pod.Namespace,
				types.NetworkExternalID: deleteTestNetworkName,
			},
		}
		logicalSwitch := newDeleteTestSwitch(switchName, staleLSP, poisonDiscoveryLSP)

		fakeOVN, controller := startDeleteTestController(nad,
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{logicalSwitch, staleLSP, poisonDiscoveryLSP}},
			pod,
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
		)

		Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(), pod, nil)).To(Succeed(), "delete the stale secondary port using indexed discovery")
		_, err = libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: staleLSP.Name})
		Expect(errors.Is(err, libovsdbclient.ErrNotFound)).To(BeTrue(), "indexed cleanup must remove stale port %s: %v", staleLSP.Name, err)
		_, err = libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient,
			&nbdb.LogicalSwitchPort{Name: poisonDiscoveryLSP.Name})
		Expect(err).NotTo(HaveOccurred(), "preserve the unrelated malformed port")
	})

	DescribeTable("retries cleanup of an IPAM-less localnet static-IP port with malformed annotation and no cache", func(annotation string) {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.LocalnetTopology, "", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		deletedPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
		deletedPod.UID = "deleted-pod-uid"
		deletedPod.Annotations = map[string]string{types.OvnPodAnnotationName: annotation}

		lsp := newDeleteTestPodLSP(deletedPod, deleteTestNADKey, types.LocalnetTopology, "0a:58:64:80:00:03 192.0.2.25")
		lsp.Options = map[string]string{"iface-id-ver": "some-other-uid"}
		lspName := lsp.Name
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + types.OVNLocalnetSwitch
		logicalSwitch := newDeleteTestSwitch(switchName, lsp)

		// The deleted pod is intentionally absent from the informer. Stale state
		// is safe to remove regardless of the port's iface-id-ver.
		fakeOVN, controller := startDeleteTestController(nad,
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{logicalSwitch, lsp}},
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
		)

		Eventually(func() string {
			return controller.bnc.networkManager.GetNetworkNameForNADKey(deleteTestNADKey)
		}).Should(Equal(deleteTestNetworkName), "wait for the annotated NAD to map to this network")
		persistedLSP, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: lspName})
		Expect(err).NotTo(HaveOccurred(), "read the port before setting up policy membership")
		np := NewNetworkPolicy(getPortNetworkPolicy("delete-policy", deletedPod.Namespace, "role", "selected", 80))
		np.portGroupName = "delete-policy"
		Expect(controller.bnc.addPolicyToDefaultPortGroups(np, &libovsdbutil.ACLLoggingLevels{})).To(Succeed())
		Expect(libovsdbops.CreateOrUpdatePortGroups(fakeOVN.nbClient, &nbdb.PortGroup{Name: np.portGroupName})).To(Succeed())
		policyOps, err := libovsdbops.AddPortsToPortGroupOps(fakeOVN.nbClient, nil, np.portGroupName, persistedLSP.UUID)
		Expect(err).NotTo(HaveOccurred(), "build initial policy membership")
		membership := map[string]string{lspName: persistedLSP.UUID}
		Expect(controller.bnc.denyPGAddPorts(np, membership, policyOps)).To(Succeed())
		np.setLocalPortsForPod(deletedPod, membership)
		controller.bnc.networkPolicies.Store(np.getKey(), np)
		controller.bnc.addNetworkPolicyToNamespaceIndex(np)

		By("deleting the port before policy cleanup fails")
		controller.bnc.nbClient = &failPodPolicyCleanupClient{Client: fakeOVN.nbClient}
		Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(), deletedPod, nil)).To(MatchError(ContainSubstring("injected policy cleanup failure")))
		_, err = libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: lspName})
		Expect(errors.Is(err, libovsdbclient.ErrNotFound)).To(BeTrue(), "cleanup must remove orphaned port %s when no replacement exists: %v", lspName, err)
		Expect(np.getLocalPortsForPod(deletedPod)).To(Equal(membership), "failed policy cleanup must retain its recorded state")

		By("retrying with the original empty snapshot after the port is gone")
		Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(), deletedPod, nil)).To(MatchError(ContainSubstring("injected policy cleanup failure")), "the retry must reach policy cleanup, not fail parsing the annotation")
		controller.bnc.nbClient = fakeOVN.nbClient
		Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(), deletedPod, nil)).To(Succeed(), "finish policy cleanup after NBDB recovers")
		Expect(np.getLocalPortsForPod(deletedPod)).To(BeEmpty(), "successful cleanup must forget policy membership")
		Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(), deletedPod, nil)).To(Succeed(), "completed cleanup must remain idempotent")
	},
		Entry("with invalid JSON", "not-json"),
		Entry("with an invalid MAC", `{"greenamespace/rednad":{"mac_address":"bad"}}`),
		Entry("with an invalid IP", `{"greenamespace/rednad":{"mac_address":"0a:58:64:80:00:03","ip_addresses":["bad"]}}`),
	)

	It("deletes a discovered Layer3 port after its switch IPAM state is gone", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		deletedPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
		deletedPod.UID = "deleted-pod-uid"
		deletedPod.Annotations = map[string]string{}

		lsp := newDeleteTestPodLSP(deletedPod, deleteTestNADKey, types.Layer3Topology, "0a:58:64:80:00:03 100.128.0.3")
		lsp.Options = map[string]string{"iface-id-ver": string(deletedPod.UID)}
		lspName := lsp.Name
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + deleteTestNodeName
		logicalSwitch := &nbdb.LogicalSwitch{UUID: switchName + "-UUID", Name: switchName, Ports: []string{lsp.UUID}}
		// The indexed bucket can also contain other pods and non-pod ports.
		// Neither those nor rows in another namespace/network belong to this delete.
		var unrelatedPorts []*nbdb.LogicalSwitchPort
		for _, kind := range []string{"other-pod", "non-pod", "other-namespace", "other-network"} {
			unrelated := lsp.DeepCopy()
			unrelated.UUID = kind + "-UUID"
			unrelated.Name = kind + "_" + util.GetLogicalPortName(deletedPod.Namespace, deletedPod.Name)
			delete(unrelated.ExternalIDs, types.NADExternalID)
			switch kind {
			case "other-pod":
				unrelated.Name += "-other"
			case "non-pod":
				unrelated.ExternalIDs["pod"] = "false"
			case "other-namespace":
				unrelated.ExternalIDs["namespace"] = "other-namespace"
			case "other-network":
				unrelated.ExternalIDs[types.NetworkExternalID] = "other-network"
			}
			unrelatedPorts = append(unrelatedPorts, unrelated)
			logicalSwitch.Ports = append(logicalSwitch.Ports, unrelated.UUID)
		}
		data := []libovsdbtest.TestData{logicalSwitch, lsp}
		for _, port := range unrelatedPorts {
			data = append(data, port)
		}

		fakeOVN, controller := startDeleteTestController(nad,
			libovsdbtest.TestSetup{NBData: data},
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
		)
		Expect(controller.bnc.lsManager.GetSwitchSubnets(switchName)).To(BeNil(), "simulate cleanup after the logical-switch allocator has disappeared")

		Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(), deletedPod, nil)).To(Succeed(), "delete the discovered Layer3 port after its switch allocator disappears")
		_, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: lspName})
		Expect(errors.Is(err, libovsdbclient.ErrNotFound)).To(BeTrue())
		for _, port := range unrelatedPorts {
			_, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: port.Name})
			Expect(err).NotTo(HaveOccurred(), port.Name)
		}
	})

	It("deletes a valid discovered port while retaining a retry for a malformed LSP", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		deletedPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
		deletedPod.UID = "deleted-pod-uid"
		deletedPod.Annotations = map[string]string{}

		validLSP := newDeleteTestPodLSP(deletedPod, deleteTestNADKey, types.Layer2Topology, "0a:58:64:80:00:03 100.128.0.3")
		validLSP.Options = map[string]string{"iface-id-ver": string(deletedPod.UID)}
		malformedLSP := &nbdb.LogicalSwitchPort{
			UUID: "malformed-port-UUID",
			Name: "malformed_" + util.GetLogicalPortName(deletedPod.Namespace, deletedPod.Name),
			ExternalIDs: map[string]string{
				"pod":                   "true",
				"namespace":             deletedPod.Namespace,
				types.NetworkExternalID: deleteTestNetworkName,
			},
		}
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + types.OVNLayer2Switch
		logicalSwitch := newDeleteTestSwitch(switchName, validLSP, malformedLSP)

		fakeOVN, controller := startDeleteTestController(nad,
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{logicalSwitch, validLSP, malformedLSP}},
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
		)
		Expect(controller.bnc.lsManager.AddOrUpdateSwitch(switchName,
			ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed(), "initialize the logical switch IP allocator")
		persistedMalformedLSPBeforeDelete, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient,
			&nbdb.LogicalSwitchPort{Name: malformedLSP.Name})
		Expect(err).NotTo(HaveOccurred(), "read the malformed port before cleanup")

		err = controller.bnc.removePodForUserDefinedNetwork(context.Background(), deletedPod, nil)
		Expect(err).To(MatchError(ContainSubstring("has no NAD external ID")), "cleanup must report the port with no NAD ownership metadata")
		_, err = libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: validLSP.Name})
		Expect(errors.Is(err, libovsdbclient.ErrNotFound)).To(BeTrue(), "partial cleanup must still remove valid stale port %s: %v", validLSP.Name, err)
		persistedMalformedLSP, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient,
			&nbdb.LogicalSwitchPort{Name: malformedLSP.Name})
		Expect(err).NotTo(HaveOccurred(), "preserve the unclassifiable port after partial cleanup")
		Expect(persistedMalformedLSP.UUID).To(Equal(persistedMalformedLSPBeforeDelete.UUID), "partial cleanup must preserve the unclassifiable port identity")
	})

	It("preserves replacement and unclassified cache state after partial discovery", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		currentPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
		currentPod.UID = "current-pod-uid"
		setSecondaryPodNetwork(currentPod)
		deletedPod := currentPod.DeepCopy()
		deletedPod.UID = "deleted-pod-uid"
		deletedPod.Annotations = map[string]string{}

		currentLSP := newDeleteTestPodLSP(currentPod, deleteTestNADKey, types.Layer2Topology, "0a:58:64:80:00:03 100.128.0.3")
		currentLSP.Options = map[string]string{"iface-id-ver": string(currentPod.UID)}
		malformedLSP := &nbdb.LogicalSwitchPort{
			UUID: "malformed-replacement-port-UUID",
			Name: "malformed_" + util.GetLogicalPortName(currentPod.Namespace, currentPod.Name),
			ExternalIDs: map[string]string{
				"pod":                   "true",
				"namespace":             currentPod.Namespace,
				types.NetworkExternalID: deleteTestNetworkName,
			},
		}
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + types.OVNLayer2Switch
		logicalSwitch := newDeleteTestSwitch(switchName, currentLSP, malformedLSP)

		fakeOVN, controller := startDeleteTestController(nad,
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{logicalSwitch, currentLSP, malformedLSP}},
			currentPod,
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
		)
		Expect(controller.bnc.lsManager.AddOrUpdateSwitch(switchName,
			ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed(), "initialize the logical switch IP allocator")

		persistedCurrentLSP, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient,
			&nbdb.LogicalSwitchPort{Name: currentLSP.Name})
		Expect(err).NotTo(HaveOccurred(), "read the replacement pod port before cleanup")
		currentPortInfo := controller.bnc.logicalPortCache.add(currentPod, switchName, deleteTestNADKey,
			deleteTestNetworkName, persistedCurrentLSP.UUID, ovntest.MustParseMAC("0a:58:64:80:00:03"),
			ovntest.MustParseIPNets("100.128.0.3/16"))
		unclassifiedNADKey := deleteTestNADNamespace + "/unclassified-nad"
		unclassifiedPortInfo := controller.bnc.logicalPortCache.add(currentPod, switchName, unclassifiedNADKey,
			deleteTestNetworkName, "unclassified-cache-UUID", ovntest.MustParseMAC("0a:58:64:80:00:05"),
			ovntest.MustParseIPNets("100.128.0.5/16"))

		err = controller.bnc.removePodForUserDefinedNetwork(context.Background(), deletedPod, map[string]*lpInfo{
			deleteTestNADKey:   currentPortInfo,
			unclassifiedNADKey: unclassifiedPortInfo,
		})
		Expect(err).To(MatchError(ContainSubstring("has no NAD external ID")), "replacement cleanup must report the unclassifiable port")
		actualCurrentLSP, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient,
			&nbdb.LogicalSwitchPort{Name: currentLSP.Name})
		Expect(err).NotTo(HaveOccurred(), "preserve the replacement pod port after cleanup")
		Expect(actualCurrentLSP.UUID).To(Equal(persistedCurrentLSP.UUID), "partial discovery must preserve the replacement port in NBDB")

		cachedCurrentPortInfo, err := controller.bnc.logicalPortCache.get(currentPod, deleteTestNADKey)
		Expect(err).NotTo(HaveOccurred(), "retain the replacement pod port in the cache")
		Expect(cachedCurrentPortInfo.uuid).To(Equal(currentPortInfo.uuid), "partial discovery must preserve the replacement cache entry")
		Expect(cachedCurrentPortInfo.expires.IsZero()).To(BeTrue(), "partial discovery must not expire the replacement cache entry")
		cachedUnclassifiedPortInfo, err := controller.bnc.logicalPortCache.get(currentPod, unclassifiedNADKey)
		Expect(err).NotTo(HaveOccurred(), "retain the unclassified attachment in the cache")
		Expect(cachedUnclassifiedPortInfo.uuid).To(Equal(unclassifiedPortInfo.uuid), "partial discovery must preserve the unclassified cache entry")
		Expect(cachedUnclassifiedPortInfo.expires.IsZero()).To(BeTrue(), "partial discovery must not expire the unclassified cache entry")
	})

	DescribeTable("classifies same-name replacement ports by pod UID",
		func(ifaceIDVer, replacementNetworkSelection string, expectDeleted bool) {
			config.OVNKubernetesFeature.EnableMultiNetwork = true
			nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
				types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
			ovntest.AnnotateNADWithNetworkID("3", nad)
			currentPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
			currentPod.UID = "new-pod-uid"
			setSecondaryPodNetwork(currentPod)
			currentPod.Annotations[nettypes.NetworkAttachmentAnnot] = replacementNetworkSelection
			deletedPod := currentPod.DeepCopy()
			deletedPod.UID = "deleted-pod-uid"
			deletedPod.Annotations = map[string]string{types.OvnPodAnnotationName: "not-json"}

			lsp := newDeleteTestPodLSP(deletedPod, deleteTestNADKey, types.Layer2Topology, "0a:58:64:80:00:03 100.128.0.3")
			lspName := lsp.Name
			lsp.Options = map[string]string{"iface-id-ver": ifaceIDVer}
			switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + types.OVNLayer2Switch
			logicalSwitch := newDeleteTestSwitch(switchName, lsp)

			fakeOVN, controller := startDeleteTestController(nad,
				libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{logicalSwitch, lsp}},
				currentPod,
				newDeleteTestNode(),
				&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
			)
			Expect(controller.bnc.lsManager.AddOrUpdateSwitch(switchName, ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed(), "initialize the logical switch IP allocator")

			Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(), deletedPod, map[string]*lpInfo{
				deleteTestNADKey: {podUID: deletedPod.UID, uuid: "stale-cache-UUID", logicalSwitch: switchName, appliedNetworkName: deleteTestNetworkName},
			})).To(Succeed(), "finish cleanup using port ownership without resolving replacement attachments")

			_, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: lspName})
			if expectDeleted {
				Expect(errors.Is(err, libovsdbclient.ErrNotFound)).To(BeTrue(), "cleanup must remove the deleted UID's port %s: %v", lspName, err)
			} else {
				Expect(err).NotTo(HaveOccurred(), "preserve the replacement-owned port")
			}
		},
		Entry("deletes a port owned by the deleted UID", "deleted-pod-uid", deleteTestNADKey, true),
		Entry("preserves a port owned by the current UID", "new-pod-uid", "", false),
		Entry("deletes the old UID's port despite malformed replacement network selection", "deleted-pod-uid", "[", true),
		Entry("preserves the current UID's port despite malformed replacement network selection", "new-pod-uid", "[", false),
	)

	It("recovers old and replacement ports from their respective Layer3 switches", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		deletedPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
		deletedPod.UID = "deleted-pod-uid"
		replacement := deletedPod.DeepCopy()
		replacement.UID = "replacement-pod-uid"
		replacement.Spec.NodeName = "node-b"
		oldPort := newDeleteTestPodLSP(deletedPod, deleteTestNADKey, types.Layer3Topology, "0a:58:64:80:00:03 100.128.0.3")
		oldPort.Options = map[string]string{"iface-id-ver": string(deletedPod.UID)}
		const replacementNAD = deleteTestNADNamespace + "/replacement-nad"
		newPort := newDeleteTestPodLSP(replacement, replacementNAD, types.Layer3Topology, "0a:58:64:80:01:03 100.128.1.3")
		newPort.Options = map[string]string{"iface-id-ver": string(replacement.UID)}
		oldSwitch := newDeleteTestSwitch(util.GetUserDefinedNetworkPrefix(deleteTestNetworkName)+deletedPod.Spec.NodeName, oldPort)
		newSwitch := newDeleteTestSwitch(util.GetUserDefinedNetworkPrefix(deleteTestNetworkName)+replacement.Spec.NodeName, newPort)
		_, controller := startDeleteTestController(nad, libovsdbtest.TestSetup{
			NBData: []libovsdbtest.TestData{oldSwitch, newSwitch, oldPort, newPort},
		}, replacement, newDeleteTestNode(), &nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}})
		Expect(controller.bnc.lsManager.AddOrUpdateSwitch(oldSwitch.Name, ovntest.MustParseIPNets("100.128.0.0/24"), nil, nil)).To(Succeed())
		stale, protected, err := controller.bnc.getPodPortInfoFromNBDB(context.Background(), deletedPod, replacement, nil)
		Expect(err).NotTo(HaveOccurred(), "discover ports on both the original and replacement switches")
		Expect(stale).To(HaveLen(1))
		Expect(stale[deleteTestNADKey].logicalSwitch).To(Equal(oldSwitch.Name))
		Expect(protected).To(HaveLen(1))
		Expect(protected[replacementNAD].Name).To(Equal(newPort.Name))
	})

	It("retains policy protection after partial multi-NAD setup and retry", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		const networkName, namespace, nodeName = "bluenet", "greenamespace", "node-a"
		nadKeys := []string{namespace + "/rednad", namespace + "/orangenad"}
		nads := &nettypes.NetworkAttachmentDefinitionList{}
		for _, name := range []string{"rednad", "orangenad"} {
			nad := ovntest.GenerateNAD(networkName, name, namespace,
				types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
			ovntest.AnnotateNADWithNetworkID("3", nad)
			nads.Items = append(nads.Items, *nad)
		}
		pod := ovntest.NewPod(namespace, "pod-a", nodeName, "10.128.0.3")
		pod.UID = "pod-a-uid"
		pod.Labels = map[string]string{"role": "selected"}
		pod.Annotations = map[string]string{nettypes.NetworkAttachmentAnnot: nadKeys[0] + "," + nadKeys[1]}
		for i, nadKey := range nadKeys {
			ips := ovntest.MustParseIPNets(fmt.Sprintf("100.128.0.%d/24", i+3))
			var err error
			pod.Annotations, err = util.MarshalPodAnnotation(pod.Annotations, &util.PodAnnotation{
				MAC: util.IPAddrToHWAddr(ips[0].IP), IPs: ips, Role: types.NetworkRoleSecondary,
			}, nadKey)
			Expect(err).NotTo(HaveOccurred())
		}
		switchName := util.GetUserDefinedNetworkPrefix(networkName) + nodeName
		fakeOVN := NewFakeOVN(false, nodeName)
		fakeOVN.startWithDBSetup(
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{&nbdb.LogicalSwitch{Name: switchName}}},
			pod, ovntest.NewNamespace(namespace), newNode(nodeName, "192.0.2.10/24"), nads,
		)
		DeferCleanup(fakeOVN.shutdown)
		bnc := fakeOVN.userDefinedNetworkControllers[networkName].bnc
		for _, nadKey := range nadKeys {
			Eventually(func() string { return bnc.networkManager.GetNetworkNameForNADKey(nadKey) }).Should(Equal(networkName))
		}
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName, ovntest.MustParseIPNets("100.128.0.0/24"), nil, nil)).To(Succeed())
		policy := getPortNetworkPolicy("setup-policy", namespace, "role", "selected", 80)
		np := NewNetworkPolicy(policy)
		var err error
		np.localPodSelector, err = metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
		Expect(err).NotTo(HaveOccurred())
		np.portGroupName = bnc.getNetworkPolicyPGName(namespace, policy.Name)
		Expect(bnc.addPolicyToDefaultPortGroups(np, &libovsdbutil.ACLLoggingLevels{})).To(Succeed())
		Expect(libovsdbops.CreateOrUpdatePortGroups(fakeOVN.nbClient, &nbdb.PortGroup{Name: np.portGroupName})).To(Succeed())
		bnc.networkPolicies.Store(np.getKey(), np)
		bnc.addNetworkPolicyToNamespaceIndex(np)
		groups := []string{np.portGroupName,
			bnc.defaultDenyPortGroupName(namespace, libovsdbutil.ACLIngress),
			bnc.defaultDenyPortGroupName(namespace, libovsdbutil.ACLEgress)}
		bnc.onLogicalPortCacheAdd = func(pod *corev1.Pod, nadKey string) {
			port, err := bnc.logicalPortCache.get(pod, nadKey)
			Expect(err).NotTo(HaveOccurred())
			for _, group := range groups {
				Expect(PortGroupHasPorts(fakeOVN.nbClient, group, []string{port.uuid})).To(BeTrue(),
					"protect each attachment before publishing it in the port cache")
			}
		}
		bnc.nbClient = &failSecondPodPortCreateClient{Client: fakeOVN.nbClient}
		_, err = bnc.ReconcilePod(context.Background(), nil, pod, nil)
		Expect(err).To(MatchError(ContainSubstring("injected second NAD setup failure")))
		ports, err := bnc.logicalPortCache.getAll(pod)
		Expect(err).NotTo(HaveOccurred())
		Expect(ports).To(HaveLen(1))
		Expect(np.getLocalPortsForPod(pod)).To(HaveLen(1))

		bnc.nbClient = fakeOVN.nbClient
		policyReconciled, err := bnc.ensurePodForUserDefinedNetwork(context.Background(), pod, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(policyReconciled).To(BeTrue(), "setup reconciles both attachments without a separate membership pass")
		ports, err = bnc.logicalPortCache.getAll(pod)
		Expect(err).NotTo(HaveOccurred())
		Expect(ports).To(HaveLen(2))
		uuids := portGroupPortUUIDs(np.getLocalPortsForPod(pod))
		Expect(uuids).To(HaveLen(2))
		for _, group := range groups {
			pg, err := libovsdbops.GetPortGroup(fakeOVN.nbClient, &nbdb.PortGroup{Name: group})
			Expect(err).NotTo(HaveOccurred())
			Expect(pg.Ports).To(ConsistOf(uuids))
		}
		sharedPGs, found := bnc.sharedNetpolPortGroups.Load(namespace)
		Expect(found).To(BeTrue())
		for _, port := range ports {
			Expect(sharedPGs.ingressPortToAssertedUUID[port.name]).To(Equal(port.uuid))
			Expect(sharedPGs.egressPortToAssertedUUID[port.name]).To(Equal(port.uuid))
		}
	})

	DescribeTable("retains policy protection after partial multi-NAD teardown", func(cancelAfterFirst bool) {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		pod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
		setSecondaryPodNetwork(pod)
		const secondNAD = deleteTestNADNamespace + "/second-nad"
		first := newDeleteTestPodLSP(pod, deleteTestNADKey, types.Layer2Topology, "0a:58:64:80:00:03 100.128.0.3")
		second := newDeleteTestPodLSP(pod, secondNAD, types.Layer2Topology, "0a:58:64:80:00:04 100.128.0.4")
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + types.OVNLayer2Switch
		fakeOVN, controller := startDeleteTestController(nad, libovsdbtest.TestSetup{
			NBData: []libovsdbtest.TestData{newDeleteTestSwitch(switchName, first, second), first, second},
		}, pod, newDeleteTestNode(), &nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}})
		bnc := controller.bnc
		ports := map[string]string{}
		for _, lsp := range []*nbdb.LogicalSwitchPort{first, second} {
			stored, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: lsp.Name})
			Expect(err).NotTo(HaveOccurred())
			mac, ips, err := libovsdbutil.ExtractPortAddresses(stored)
			Expect(err).NotTo(HaveOccurred())
			bnc.logicalPortCache.add(pod, switchName, lsp.ExternalIDs[types.NADExternalID], deleteTestNetworkName,
				stored.UUID, mac, ovntest.MustParseIPNets(ips[0].String()+"/16"))
			ports[stored.Name] = stored.UUID
		}
		np := seedPodPolicy(bnc, pod, ports)
		state := bnc.GetPodState(pod)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client := &failSecondPodPortDeleteClient{Client: fakeOVN.nbClient}
		if cancelAfterFirst {
			client.cancel = cancel
		}
		bnc.nbClient = client
		_, err := bnc.ReconcilePod(ctx, pod, nil, state)
		if cancelAfterFirst {
			Expect(err).To(MatchError(context.Canceled), "stop before attempting the second NAD")
		} else {
			Expect(err).To(MatchError(ContainSubstring("injected second NAD cleanup failure")))
		}
		remaining, err := libovsdbops.FindLogicalSwitchPortWithPredicate(fakeOVN.nbClient, func(lsp *nbdb.LogicalSwitchPort) bool { return lsp.ExternalIDs["pod"] == "true" })
		Expect(err).NotTo(HaveOccurred())
		Expect(remaining).To(HaveLen(1))
		groups := []string{np.portGroupName,
			bnc.defaultDenyPortGroupName(pod.Namespace, libovsdbutil.ACLIngress),
			bnc.defaultDenyPortGroupName(pod.Namespace, libovsdbutil.ACLEgress)}
		for _, group := range groups {
			Expect(PortGroupHasPorts(fakeOVN.nbClient, group, []string{remaining[0].UUID})).To(BeTrue(), "retain protection in %s", group)
		}
		Expect(np.getLocalPortsForPod(pod)).To(Equal(ports))
		bnc.nbClient = fakeOVN.nbClient
		_, err = bnc.ReconcilePod(context.Background(), pod, nil, state)
		Expect(err).To(Succeed())
		Expect(np.getLocalPortsForPod(pod)).To(BeEmpty())
		for _, group := range groups {
			pg, err := libovsdbops.GetPortGroup(fakeOVN.nbClient, &nbdb.PortGroup{Name: group})
			Expect(err).NotTo(HaveOccurred())
			Expect(pg.Ports).To(BeEmpty())
		}
	},
		Entry("when the second delete fails", false),
		Entry("when the worker is canceled after the first delete", true),
	)

	DescribeTable("expires cache-only applied state when a same-name replacement has no LSP", func(withPolicy bool) {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		currentPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
		currentPod.UID = "new-pod-uid"
		setSecondaryPodNetwork(currentPod)
		deletedPod := currentPod.DeepCopy()
		deletedPod.UID = "deleted-pod-uid"
		deletedPod.Annotations = map[string]string{types.OvnPodAnnotationName: "not-json"}

		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + types.OVNLayer2Switch
		logicalSwitch := newDeleteTestSwitch(switchName)
		_, controller := startDeleteTestController(nad,
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{logicalSwitch}},
			currentPod,
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
		)

		stalePortInfo := controller.bnc.logicalPortCache.add(deletedPod, switchName, deleteTestNADKey,
			deleteTestNetworkName, "deleted-port-UUID", ovntest.MustParseMAC("0a:58:64:80:00:03"),
			ovntest.MustParseIPNets("100.128.0.3/16"))
		Expect(controller.bnc.shouldEnsurePodForUserDefinedNetwork(currentPod)).To(BeFalse(), "the stale cache entry must initially suppress replacement port setup")
		if withPolicy {
			policy := getPortNetworkPolicy("replacement-policy", currentPod.Namespace, "role", "selected", 80)
			policy.Spec.PodSelector = metav1.LabelSelector{}
			np := NewNetworkPolicy(policy)
			selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
			Expect(err).NotTo(HaveOccurred(), "parse the policy pod selector")
			np.localPodSelector = selector
			controller.bnc.networkPolicies.Store(np.getKey(), np)
			controller.bnc.addNetworkPolicyToNamespaceIndex(np)
		}

		Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(), deletedPod, map[string]*lpInfo{
			deleteTestNADKey: stalePortInfo,
		})).To(Succeed(), "expire the stale cache entry so replacement port setup can proceed")

		cachedPortInfo, err := controller.bnc.logicalPortCache.get(currentPod, deleteTestNADKey)
		Expect(err).NotTo(HaveOccurred(), "retain the old cache entry until its scheduled expiration")
		Expect(cachedPortInfo.uuid).To(Equal(stalePortInfo.uuid), "cleanup must retain the old port identity until cache expiration")
		Expect(cachedPortInfo.expires.IsZero()).To(BeFalse(), "cleanup must schedule the stale cache entry for expiration")
		Expect(controller.bnc.shouldEnsurePodForUserDefinedNetwork(currentPod)).To(BeTrue(), "expiring the stale cache entry must allow replacement port setup")
		if withPolicy {
			// Normal replacement setup must still retry until its port is available.
			Expect(controller.bnc.reconcileNetworkPolicyPortGroups(context.Background(), currentPod)).NotTo(Succeed(), "reject policy reconciliation until the pending port is restored")
		}
	},
		Entry("without a selecting policy", false),
		Entry("with a selecting policy", true),
	)

	DescribeTable("preserves a newer cache entry when a stale delete snapshot has no LSP", func(stalePortUUID string) {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		currentPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
		currentPod.UID = "new-pod-uid"
		setSecondaryPodNetwork(currentPod)
		deletedPod := currentPod.DeepCopy()
		deletedPod.UID = "deleted-pod-uid"
		deletedPod.Annotations = map[string]string{types.OvnPodAnnotationName: "not-json"}

		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + types.OVNLayer2Switch
		logicalSwitch := newDeleteTestSwitch(switchName)
		_, controller := startDeleteTestController(nad,
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{logicalSwitch}},
			currentPod,
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
		)

		currentPortInfo := controller.bnc.logicalPortCache.add(currentPod, switchName, deleteTestNADKey,
			deleteTestNetworkName, "current-port-UUID", ovntest.MustParseMAC("0a:58:64:80:00:03"),
			ovntest.MustParseIPNets("100.128.0.3/16"))
		stalePortInfo := &lpInfo{
			podUID:             deletedPod.UID,
			uuid:               stalePortUUID,
			logicalSwitch:      switchName,
			appliedNetworkName: deleteTestNetworkName,
			mac:                ovntest.MustParseMAC("0a:58:64:80:00:03"),
			ips:                ovntest.MustParseIPNets("100.128.0.3/16"),
		}

		Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(), deletedPod, map[string]*lpInfo{
			deleteTestNADKey: stalePortInfo,
		})).To(Succeed(), "process the stale delete snapshot without expiring the newer cache entry")

		cachedPortInfo, err := controller.bnc.logicalPortCache.get(currentPod, deleteTestNADKey)
		Expect(err).NotTo(HaveOccurred(), "retain the newer replacement cache entry after stale-snapshot cleanup")
		Expect(cachedPortInfo.uuid).To(Equal(currentPortInfo.uuid), "a stale delete snapshot must preserve the newer cached port UUID")
		Expect(cachedPortInfo.expires.IsZero()).To(BeTrue(), "a stale delete snapshot must not expire the newer cache entry")
		Expect(controller.bnc.shouldEnsurePodForUserDefinedNetwork(currentPod)).To(BeFalse(), "a preserved replacement cache entry must not trigger redundant port setup")
	},
		Entry("with a different port UUID", "deleted-port-UUID"),
		Entry("with a reused port UUID", "current-port-UUID"),
	)

	DescribeTable("releases cache-only Layer3 IPAM state only when a replacement does not use the IP",
		func(replacementIP string, expectReleased bool) {
			config.OVNKubernetesFeature.EnableMultiNetwork = true
			nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
				types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
			ovntest.AnnotateNADWithNetworkID("3", nad)
			currentPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, replacementIP)
			currentPod.UID = "new-pod-uid"
			setSecondaryPodNetworkWithIP(currentPod, replacementIP+"/16")
			deletedPod := currentPod.DeepCopy()
			deletedPod.UID = "deleted-pod-uid"
			deletedPod.Annotations = map[string]string{types.OvnPodAnnotationName: "not-json"}

			_, controller := startDeleteTestController(nad,
				libovsdbtest.TestSetup{},
				currentPod,
				newDeleteTestNode(),
				&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
			)
			switchName := controller.bnc.GetNetworkScopedSwitchName(deleteTestNodeName)
			Expect(controller.bnc.lsManager.AddOrUpdateSwitch(switchName,
				ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed(), "initialize the logical switch IP allocator")

			staleIPs := ovntest.MustParseIPNets("100.128.0.3/16")
			owner := deletedPod
			if !expectReleased {
				owner = currentPod
			}
			Expect(controller.bnc.lsManager.AllocateIPs(switchName, controller.bnc.podIPOwner(owner, deleteTestNADKey), staleIPs)).To(Succeed(), "reserve the cached IP for its expected owner before cleanup")
			stalePortInfo := controller.bnc.logicalPortCache.add(deletedPod, switchName, deleteTestNADKey,
				deleteTestNetworkName, "deleted-port-UUID", ovntest.MustParseMAC("0a:58:64:80:00:03"), staleIPs)

			Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(), deletedPod, map[string]*lpInfo{
				deleteTestNADKey: stalePortInfo,
			})).To(Succeed(), "clean up cache-only Layer3 state while preserving IPs used by the replacement")

			err := controller.bnc.lsManager.AllocateIPs(switchName, "test-owner", staleIPs)
			if expectReleased {
				Expect(err).NotTo(HaveOccurred(), "reuse the IP released by stale sandbox cleanup")
			} else {
				Expect(ipallocator.IsErrAllocated(err)).To(BeTrue(), "stale cleanup must preserve the replacement IP reservation: %v", err)
			}
		},
		Entry("when the replacement uses a different IP", "100.128.0.4", true),
		Entry("but preserves it when the replacement uses the same IP", "100.128.0.3", false),
	)

	DescribeTable("preserves reused IPs after partial multi-NAD pod cleanup", func(reattach bool) {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		config.IPv4Mode, config.IPv6Mode = true, true
		const networkName, namespace, nodeName = "bluenet", "greenamespace", "node-a"
		nadKeys := []string{namespace + "/rednad", namespace + "/orangenad"}
		nads := &nettypes.NetworkAttachmentDefinitionList{}
		for _, name := range []string{"rednad", "orangenad"} {
			nad := ovntest.GenerateNAD(networkName, name, namespace,
				types.Layer3Topology, "100.128.0.0/16,fd00::/48", types.NetworkRoleSecondary)
			ovntest.AnnotateNADWithNetworkID("3", nad)
			nads.Items = append(nads.Items, *nad)
		}
		podA := ovntest.NewPod(namespace, "pod-a", nodeName, "10.128.0.3")
		podA.UID = "pod-a-uid"
		podA.Status.Phase = corev1.PodRunning
		podA.Annotations = map[string]string{nettypes.NetworkAttachmentAnnot: nadKeys[0] + "," + nadKeys[1]}
		var err error
		for i, nadKey := range nadKeys {
			ips := ovntest.MustParseIPNets(fmt.Sprintf("100.128.0.%d/24", i+3), fmt.Sprintf("fd00::%d/64", i+3))
			podA.Annotations, err = util.MarshalPodAnnotation(podA.Annotations, &util.PodAnnotation{
				MAC: util.IPAddrToHWAddr(ips[0].IP), IPs: ips, Role: types.NetworkRoleSecondary,
			}, nadKey)
			Expect(err).NotTo(HaveOccurred())
		}

		switchName := util.GetUserDefinedNetworkPrefix(networkName) + nodeName
		fakeOVN := NewFakeOVN(false, nodeName)
		fakeOVN.startWithDBSetup(
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{&nbdb.LogicalSwitch{Name: switchName}}},
			podA, ovntest.NewNamespace(namespace), newNode(nodeName, "192.0.2.10/24"), nads,
		)
		DeferCleanup(fakeOVN.shutdown)
		bnc := fakeOVN.userDefinedNetworkControllers[networkName].bnc
		for _, nadKey := range nadKeys {
			Eventually(func() string {
				return bnc.networkManager.GetNetworkNameForNADKey(nadKey)
			}).Should(Equal(networkName))
		}
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName,
			ovntest.MustParseIPNets("100.128.0.0/24", "fd00::/64"), nil, nil)).To(Succeed())
		podPorts := func(pod *corev1.Pod) ([]*nbdb.LogicalSwitchPort, error) {
			return libovsdbops.FindLogicalSwitchPortWithPredicate(fakeOVN.nbClient, func(lsp *nbdb.LogicalSwitchPort) bool {
				return lsp.Options["iface-id-ver"] == string(pod.UID)
			})
		}
		deletePod := func(pod *corev1.Pod, state map[string]*lpInfo) error {
			Expect(fakeOVN.fakeClient.KubeClient.CoreV1().Pods(namespace).Delete(context.Background(), pod.Name, metav1.DeleteOptions{})).To(Succeed())
			Eventually(func() error {
				_, err := fakeOVN.watcher.GetPod(namespace, pod.Name)
				return err
			}).Should(MatchError(apierrors.IsNotFound, "IsNotFound"))
			_, err := bnc.ReconcilePod(context.Background(), pod, nil, state)
			return err
		}

		By("programming both of pod A's attachments through the controller")
		_, err = bnc.ensurePodForUserDefinedNetwork(context.Background(), podA, true)
		Expect(err).NotTo(HaveOccurred())
		podA, err = fakeOVN.fakeClient.KubeClient.CoreV1().Pods(namespace).Get(context.Background(), podA.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		portInfoMap, err := bnc.logicalPortCache.getAll(podA)
		Expect(err).NotTo(HaveOccurred())
		Expect(portInfoMap).To(HaveLen(2))
		Eventually(func() ([]*nbdb.LogicalSwitchPort, error) { return podPorts(podA) }).Should(HaveLen(2))

		By("releasing one attachment before cleanup of the second attachment fails")
		bnc.nbClient = &failSecondPodPortDeleteClient{Client: fakeOVN.nbClient}
		err = bnc.removePodForUserDefinedNetwork(context.Background(), podA, portInfoMap)
		Expect(err).To(MatchError(ContainSubstring("injected second NAD cleanup failure")))
		bnc.nbClient = fakeOVN.nbClient
		Eventually(func() ([]*nbdb.LogicalSwitchPort, error) { return podPorts(podA) }).Should(HaveLen(1))
		remainingPorts, err := podPorts(podA)
		Expect(err).NotTo(HaveOccurred())
		var releasedNAD string
		for nadKey, info := range portInfoMap {
			if info.uuid != remainingPorts[0].UUID {
				releasedNAD = nadKey
			}
		}
		Expect(releasedNAD).NotTo(BeEmpty())
		annotationA, err := util.UnmarshalPodAnnotation(podA.Annotations, releasedNAD)
		Expect(err).NotTo(HaveOccurred())

		By("allocating the freed IPs and programming a logical port for pod B")
		podB := ovntest.NewPod(namespace, "pod-b", nodeName, "10.128.0.4")
		podB.UID = "pod-b-uid"
		podB.Status.Phase = corev1.PodRunning
		podB.Annotations = map[string]string{nettypes.NetworkAttachmentAnnot: releasedNAD}
		podB, err = fakeOVN.fakeClient.KubeClient.CoreV1().Pods(namespace).Create(context.Background(), podB, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() (*corev1.Pod, error) { return fakeOVN.watcher.GetPod(namespace, podB.Name) }).ShouldNot(BeNil())
		_, err = bnc.ensurePodForUserDefinedNetwork(context.Background(), podB, true)
		Expect(err).NotTo(HaveOccurred())
		podB, err = fakeOVN.fakeClient.KubeClient.CoreV1().Pods(namespace).Get(context.Background(), podB.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		annotationB, err := util.UnmarshalPodAnnotation(podB.Annotations, releasedNAD)
		Expect(err).NotTo(HaveOccurred())
		Expect(annotationB.IPs).To(Equal(annotationA.IPs))
		Eventually(func() ([]*nbdb.LogicalSwitchPort, error) { return podPorts(podB) }).Should(HaveLen(1))
		ownerPorts, err := podPorts(podB)
		Expect(err).NotTo(HaveOccurred())
		Expect(ownerPorts[0].Addresses).To(ConsistOf(annotationB.MAC.String() + " " + util.JoinIPNetIPs(annotationB.IPs, " ")))

		By("rejecting pod A's stale reattachment without creating a duplicate-IP logical port")
		_, err = bnc.ensurePodForUserDefinedNetwork(context.Background(), podA, true)
		Expect(err).To(HaveOccurred())
		Expect(ipallocator.IsErrAllocated(err)).To(BeTrue())
		Expect(podPorts(podA)).To(HaveLen(1))

		if reattach {
			By("keeping pod B's reservation until its cleanup completes")
			Expect(deletePod(podB, nil)).To(Succeed())
			By("reattaching pod A only after it can reacquire the IPs")
			_, err = bnc.ensurePodForUserDefinedNetwork(context.Background(), podA, true)
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() ([]*nbdb.LogicalSwitchPort, error) { return podPorts(podA) }).Should(HaveLen(2))
			portInfoMap, err = bnc.logicalPortCache.getAll(podA)
			Expect(err).NotTo(HaveOccurred())
			Expect(deletePod(podA, portInfoMap)).To(Succeed())
		} else {
			By("retrying pod A's cleanup without releasing pod B's reservation")
			Expect(deletePod(podA, portInfoMap)).To(Succeed())
			for _, ip := range annotationB.IPs {
				Expect(ipallocator.IsErrAllocated(bnc.lsManager.AllocateIPs(switchName, "test-owner", []*net.IPNet{ip}))).To(
					BeTrue(), "pod A's cleanup retry must preserve pod B's reservation for %s", ip)
			}
			Expect(podPorts(podB)).To(Equal(ownerPorts))
			Expect(deletePod(podB, nil)).To(Succeed())
		}

		Eventually(func() ([]*nbdb.LogicalSwitchPort, error) { return podPorts(podA) }).Should(BeEmpty())
		Eventually(func() ([]*nbdb.LogicalSwitchPort, error) { return podPorts(podB) }).Should(BeEmpty())
		for _, info := range portInfoMap {
			Expect(bnc.lsManager.AllocateIPs(switchName, "test-owner", info.ips)).To(Succeed(), "final cleanup must release every attachment's IPs")
		}
	},
		Entry("cleanup retries preserve the new owner's IPs", false),
		Entry("reattachment requires successful IP reacquisition", true),
	)

	DescribeTable("restores ownership after a completed pod's IPs are reused", func(defaultNetwork, completedOwner, ownerFirst bool) {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		config.IPv4Mode, config.IPv6Mode = true, true
		const namespace, nodeName, networkName = "greenamespace", "node-a", "bluenet"
		nadKey, switchName := namespace+"/rednad", util.GetUserDefinedNetworkPrefix(networkName)+nodeName
		role := types.NetworkRoleSecondary
		ips := ovntest.MustParseIPNets("100.128.0.3/24", "fd00::3/64")
		subnets := ovntest.MustParseIPNets("100.128.0.0/24", "fd00::/64")
		if defaultNetwork {
			nadKey, switchName, role = types.DefaultNetworkName, nodeName, types.NetworkRolePrimary
			ips = ovntest.MustParseIPNets("10.128.1.3/24", "fd00::3/64")
			subnets = ovntest.MustParseIPNets("10.128.1.0/24", "fd00::/64")
		}
		annotation := &util.PodAnnotation{IPs: ips, MAC: util.IPAddrToHWAddr(ips[0].IP), Role: role}
		stale := ovntest.NewPod(namespace, "old-pod", nodeName, ips[0].IP.String())
		stale.Status.Phase = corev1.PodRunning
		stale.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodInitialized, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Unix(100, 0))}}
		stale.Annotations = map[string]string{}
		if !defaultNetwork {
			stale.Annotations[nettypes.NetworkAttachmentAnnot] = nadKey
		}
		var err error
		stale.Annotations, err = util.MarshalPodAnnotation(stale.Annotations, annotation, nadKey)
		Expect(err).NotTo(HaveOccurred())
		nad := ovntest.GenerateNAD(networkName, "rednad", namespace, types.Layer3Topology,
			"100.128.0.0/16,fd00::/48", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		fakeOVN := NewFakeOVN(true, nodeName)
		fakeOVN.startWithDBSetup(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{
			&nbdb.LogicalSwitch{Name: switchName},
		}}, stale, ovntest.NewNamespace(namespace), newNode(nodeName, "192.0.2.10/24"),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}})
		DeferCleanup(fakeOVN.shutdown)
		var bnc *BaseNetworkController
		var syncPods func([]interface{}) error
		var removePod func(*corev1.Pod) error
		var addPod func(*corev1.Pod) error
		if defaultNetwork {
			bnc = &fakeOVN.controller.BaseNetworkController
			syncPods = func(pods []interface{}) error { return fakeOVN.controller.syncPods(context.Background(), pods) }
			removePod = func(p *corev1.Pod) error { return fakeOVN.controller.removePod(context.Background(), p, nil) }
			addPod = func(p *corev1.Pod) error {
				_, err := fakeOVN.controller.addLogicalPort(context.Background(), p)
				return err
			}
			Expect(fakeOVN.controller.WatchNamespaces()).To(Succeed())
		} else {
			controller := fakeOVN.userDefinedNetworkControllers[networkName].bnc
			bnc = &controller.BaseNetworkController
			syncPods = func(pods []interface{}) error {
				return controller.syncPodsForUserDefinedNetwork(context.Background(), pods)
			}
			removePod = func(p *corev1.Pod) error {
				return controller.removePodForUserDefinedNetwork(context.Background(), p, nil)
			}
			addPod = func(p *corev1.Pod) error {
				_, err := controller.ensurePodForUserDefinedNetwork(context.Background(), p, true)
				return err
			}
			Eventually(func() string { return bnc.networkManager.GetNetworkNameForNADKey(nadKey) }).Should(Equal(networkName))
		}
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName, subnets, nil, nil)).To(Succeed())
		By("completing the first pod and releasing its allocation without removing its annotation")
		Expect(addPod(stale)).To(Succeed())
		stale.Status.Phase = corev1.PodSucceeded
		stale, err = fakeOVN.fakeClient.KubeClient.CoreV1().Pods(namespace).UpdateStatus(context.Background(), stale, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(removePod(stale)).To(Succeed())
		By("allocating the freed addresses to a different pod")
		owner := ovntest.NewPod(namespace, "owner", nodeName, "")
		owner.Status.Phase = corev1.PodRunning
		owner.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodInitialized, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Unix(200, 0))}}
		if !defaultNetwork {
			owner.Annotations = map[string]string{nettypes.NetworkAttachmentAnnot: nadKey}
		}
		owner, err = fakeOVN.fakeClient.KubeClient.CoreV1().Pods(namespace).Create(context.Background(), owner, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() (*corev1.Pod, error) { return bnc.watchFactory.GetPod(namespace, owner.Name) }).ShouldNot(BeNil())
		Expect(addPod(owner)).To(Succeed())
		owner, err = fakeOVN.fakeClient.KubeClient.CoreV1().Pods(namespace).Get(context.Background(), owner.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		ownerAnnotation, err := util.UnmarshalPodAnnotation(owner.Annotations, nadKey)
		Expect(err).NotTo(HaveOccurred())
		Expect(ownerAnnotation.IPs).To(Equal(ips))
		if completedOwner {
			owner.Status.Phase = corev1.PodSucceeded
			owner, err = fakeOVN.fakeClient.KubeClient.CoreV1().Pods(namespace).UpdateStatus(context.Background(), owner, metav1.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		By("restarting IPAM before the second pod is cleaned up")
		// No pod handlers are running in this test. Keep the API and OVN
		// state from the lifecycle above, but rebuild the in-memory allocator.
		bnc.lsManager = logicalswitchmanager.NewLogicalSwitchManager()
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName, subnets, nil, nil)).To(Succeed())
		Expect(syncPods([]interface{}{stale, owner})).To(Succeed())
		Expect(syncPods([]interface{}{owner, stale})).To(Succeed(), "startup retries must preserve the selected owner")
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(owner, nadKey), ips)).To(BeTrue())
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(stale, nadKey), ips)).To(BeFalse())
		first, last := stale, owner
		if ownerFirst {
			first, last = owner, stale
		}
		By("cleaning up both pods without releasing the current owner early or leaking its allocation")
		Expect(fakeOVN.fakeClient.KubeClient.CoreV1().Pods(namespace).Delete(context.Background(), owner.Name, metav1.DeleteOptions{})).To(Succeed())
		Expect(removePod(first)).To(Succeed())
		if !ownerFirst {
			Expect(ipallocator.IsErrAllocated(bnc.lsManager.AllocateIPs(switchName, "test-owner", ips))).To(BeTrue())
		}
		Expect(removePod(last)).To(Succeed())
		Expect(bnc.lsManager.AllocateIPs(switchName, "test-owner", ips)).To(Succeed(), "final cleanup must not leak the reservation")
	},
		Entry("default, running owner, stale first", true, false, false),
		Entry("default, running owner, owner first", true, false, true),
		Entry("default, completed owner, stale first", true, true, false),
		Entry("default, completed owner, owner first", true, true, true),
		Entry("UDN, running owner, stale first", false, false, false),
		Entry("UDN, running owner, owner first", false, false, true),
		Entry("UDN, completed owner, stale first", false, true, false),
		Entry("UDN, completed owner, owner first", false, true, true),
	)

	DescribeTable("protects reused IPs after an attachment port is removed", func(deletePod bool) {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		alternateNADName := "blue-nad"
		alternateNADKey := deleteTestNADNamespace + "/" + alternateNADName
		nadA := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		nadB := ovntest.GenerateNAD(deleteTestNetworkName, alternateNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nadA)
		ovntest.AnnotateNADWithNetworkID("3", nadB)

		pod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
		pod.UID = "pod-uid"
		setSecondaryPodNetworkForNADWithIP(pod, deleteTestNADKey, "100.128.0.3/16")
		pod.Annotations[nettypes.NetworkAttachmentAnnot] = deleteTestNADKey + "," + alternateNADKey
		addSecondaryPodNetworkAnnotationForNADWithIP(pod, alternateNADKey, "100.128.0.4/16")

		detachedPod := pod.DeepCopy()
		detachedPod.Annotations[nettypes.NetworkAttachmentAnnot] = alternateNADKey

		otherPod := ovntest.NewPod(deleteTestNADNamespace, "pod-b", deleteTestNodeName, "100.128.0.3")
		otherPod.UID = "other-pod-uid"
		setSecondaryPodNetworkForNADWithIP(otherPod, deleteTestNADKey, "100.128.0.3/16")

		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + deleteTestNodeName
		fakeOVN := NewFakeOVN(false, deleteTestNodeName)
		fakeOVN.startWithDBSetup(
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{&nbdb.LogicalSwitch{Name: switchName}}},
			pod,
			otherPod,
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nadA, *nadB}},
		)
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nadA)).To(Succeed())
		bnc := fakeOVN.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName,
			ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())

		state, err := bnc.ReconcilePod(context.Background(), nil, pod, nil)
		Expect(err).NotTo(HaveOccurred())
		By("retaining the live port after a selection-only update")
		state, err = bnc.ReconcilePod(context.Background(), pod, detachedPod, state)
		Expect(err).NotTo(HaveOccurred(), "selection changes must retain applied attachments")
		port, err := libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{Name: bnc.GetLogicalPortName(pod, deleteTestNADKey)})
		Expect(err).NotTo(HaveOccurred(), "the omitted attachment must remain connected")
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(pod, deleteTestNADKey), ovntest.MustParseIPNets("100.128.0.3/16"))).To(BeTrue(), "retain its reservation while the port exists")
		By("observing actual port removal before releasing its reservation")
		Expect(libovsdbops.DeleteLogicalSwitchPorts(bnc.nbClient, &nbdb.LogicalSwitch{Name: switchName}, port)).To(Succeed(), "remove the attachment port")
		Eventually(func() error {
			_, err := libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{UUID: port.UUID})
			return err
		}).Should(MatchError(libovsdbclient.ErrNotFound), "observe attachment removal")
		state, err = bnc.ReconcilePod(context.Background(), pod, detachedPod, state)
		Expect(err).NotTo(HaveOccurred())
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(pod, deleteTestNADKey),
			ovntest.MustParseIPNets("100.128.0.3/16"))).To(BeFalse())

		_, err = bnc.ReconcilePod(context.Background(), nil, otherPod, nil)
		Expect(err).NotTo(HaveOccurred(), "another pod should be able to reserve the released IP")

		if deletePod {
			_, err = bnc.ReconcilePod(context.Background(), detachedPod, nil, state)
			Expect(err).NotTo(HaveOccurred())
			Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(otherPod, deleteTestNADKey),
				ovntest.MustParseIPNets("100.128.0.3/16"))).To(BeTrue(),
				"deleting the original pod must not release the other pod's allocation")
			return
		}

		_, err = bnc.ReconcilePod(context.Background(), detachedPod, pod, state)
		Expect(err).To(HaveOccurred())
		Expect(ipallocator.IsErrAllocated(err)).To(BeTrue())
		_, err = libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{
			Name: bnc.GetLogicalPortName(pod, deleteTestNADKey),
		})
		Expect(errors.Is(err, libovsdbclient.ErrNotFound)).To(BeTrue(),
			"reattachment must not create a second LSP with the other pod's IP")
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(otherPod, deleteTestNADKey),
			ovntest.MustParseIPNets("100.128.0.3/16"))).To(BeTrue())
	},
		Entry("when the detached NAD is selected again", false),
		Entry("when the original pod is deleted", true),
	)

	DescribeTable("validates detached NAD ownership after controller restart", func(deletePod, reselectBeforeRestart bool) {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		alternateNADName := "blue-nad"
		alternateNADKey := deleteTestNADNamespace + "/" + alternateNADName
		nadA := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		nadB := ovntest.GenerateNAD(deleteTestNetworkName, alternateNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nadA)
		ovntest.AnnotateNADWithNetworkID("3", nadB)
		nads := []nettypes.NetworkAttachmentDefinition{*nadA, *nadB}

		pod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
		pod.UID = "pod-uid"
		setSecondaryPodNetworkForNADWithIP(pod, deleteTestNADKey, "100.128.0.3/16")
		pod.Annotations[nettypes.NetworkAttachmentAnnot] = deleteTestNADKey + "," + alternateNADKey
		addSecondaryPodNetworkAnnotationForNADWithIP(pod, alternateNADKey, "100.128.0.4/16")

		detachedPod := pod.DeepCopy()
		detachedPod.Annotations[nettypes.NetworkAttachmentAnnot] = alternateNADKey

		otherPod := ovntest.NewPod(deleteTestNADNamespace, "pod-b", deleteTestNodeName, "100.128.0.3")
		otherPod.UID = "other-pod-uid"
		setSecondaryPodNetworkForNADWithIP(otherPod, deleteTestNADKey, "100.128.0.3/16")

		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + deleteTestNodeName
		fakeOVN := NewFakeOVN(false, deleteTestNodeName)
		fakeOVN.startWithDBSetup(
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{&nbdb.LogicalSwitch{Name: switchName}}},
			pod,
			otherPod,
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: nads},
		)
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nadA)).To(Succeed())
		bnc := fakeOVN.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName,
			ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())

		state, err := bnc.ReconcilePod(context.Background(), nil, pod, nil)
		Expect(err).NotTo(HaveOccurred())
		By("retaining the live port after a selection-only update")
		state, err = bnc.ReconcilePod(context.Background(), pod, detachedPod, state)
		Expect(err).NotTo(HaveOccurred(), "selection changes must retain applied attachments")
		port, err := libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{Name: bnc.GetLogicalPortName(pod, deleteTestNADKey)})
		Expect(err).NotTo(HaveOccurred(), "the omitted attachment must remain connected")
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(pod, deleteTestNADKey), ovntest.MustParseIPNets("100.128.0.3/16"))).To(BeTrue(), "retain its reservation while the port exists")
		By("observing actual port removal before releasing its reservation")
		Expect(libovsdbops.DeleteLogicalSwitchPorts(bnc.nbClient, &nbdb.LogicalSwitch{Name: switchName}, port)).To(Succeed(), "remove the attachment port")
		Eventually(func() error {
			_, err := libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{UUID: port.UUID})
			return err
		}).Should(MatchError(libovsdbclient.ErrNotFound), "observe attachment removal")
		state, err = bnc.ReconcilePod(context.Background(), pod, detachedPod, state)
		Expect(err).NotTo(HaveOccurred())
		_, err = bnc.ReconcilePod(context.Background(), nil, otherPod, nil)
		Expect(err).NotTo(HaveOccurred(), "another pod should be able to reserve the released IP")

		bootstrapPod := detachedPod
		if reselectBeforeRestart {
			bootstrapPod = pod
			_, err = bnc.ReconcilePod(context.Background(), detachedPod, pod, state)
			Expect(err).To(HaveOccurred(), "ownership should reject the conflicting reattachment")
			Expect(ipallocator.IsErrAllocated(err)).To(BeTrue())
		}

		// Recreate all controller-local state while preserving the API and NBDB
		// state. Ownership must be reconstructed from durable state.
		logicalSwitch, err := libovsdbops.GetLogicalSwitch(fakeOVN.nbClient, &nbdb.LogicalSwitch{Name: switchName})
		Expect(err).NotTo(HaveOccurred())
		ports, err := libovsdbops.FindLogicalSwitchPortWithPredicate(fakeOVN.nbClient, func(*nbdb.LogicalSwitchPort) bool { return true })
		Expect(err).NotTo(HaveOccurred())
		dbData := []libovsdbtest.TestData{logicalSwitch}
		for _, port := range ports {
			dbData = append(dbData, port)
		}

		restartedOVN := NewFakeOVN(false, deleteTestNodeName)
		restartedOVN.startWithDBSetup(
			libovsdbtest.TestSetup{NBData: dbData},
			bootstrapPod,
			otherPod,
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: nads},
		)
		DeferCleanup(restartedOVN.shutdown)
		Expect(restartedOVN.NewUserDefinedNetworkController(nadA)).To(Succeed())
		bnc = restartedOVN.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName,
			ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())
		_, syncErr := bnc.SyncPods(context.Background(), []*corev1.Pod{bootstrapPod, otherPod})
		Expect(syncErr).NotTo(HaveOccurred())

		state, err = bnc.ReconcilePod(context.Background(), nil, bootstrapPod, nil)
		if reselectBeforeRestart {
			Expect(err).To(HaveOccurred(), "a selected NAD must re-establish ownership after restart")
			Expect(ipallocator.IsErrAllocated(err)).To(BeTrue())
			_, lspErr := libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{
				Name: bnc.GetLogicalPortName(pod, deleteTestNADKey),
			})
			Expect(errors.Is(lspErr, libovsdbclient.ErrNotFound)).To(BeTrue(),
				"the stale annotation must not be programmed on a second LSP")
			return
		}
		Expect(err).NotTo(HaveOccurred())

		if deletePod {
			_, err = bnc.ReconcilePod(context.Background(), detachedPod, nil, state)
			Expect(err).NotTo(HaveOccurred())
			Expect(bnc.lsManager.AllocateIPs(switchName, "test-owner",
				ovntest.MustParseIPNets("100.128.0.3/16"))).To(MatchError(ipallocator.ErrAllocatedByOther),
				"deleting the stale pod must preserve the current owner's allocation")
			return
		}

		_, err = bnc.ReconcilePod(context.Background(), detachedPod, pod, state)
		Expect(err).To(HaveOccurred(), "reattachment must reject the current owner's allocation")
		Expect(ipallocator.IsErrAllocated(err)).To(BeTrue())
		_, lspErr := libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{
			Name: bnc.GetLogicalPortName(pod, deleteTestNADKey),
		})
		Expect(errors.Is(lspErr, libovsdbclient.ErrNotFound)).To(BeTrue(),
			"reattachment must not create a second LSP with the current owner's IP")
	},
		Entry("before reattaching a detached NAD", false, false),
		Entry("before deleting a pod with a stale detached-NAD annotation", true, false),
		Entry("after the detached NAD was selected again", false, true),
	)

	setupBootstrapReservation := func(oldUID, replacementIP string) (*FakeOVN, *corev1.Pod, *nbdb.LogicalSwitchPort, string) {
		GinkgoHelper()
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		pod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "")
		pod.UID = "replacement"
		setSecondaryPodNetworkForNADWithIP(pod, deleteTestNADKey, replacementIP)
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + deleteTestNodeName
		oldPort := &nbdb.LogicalSwitchPort{
			UUID: "old-port", Name: util.GetUserDefinedNetworkLogicalPortName(pod.Namespace, pod.Name, deleteTestNADKey),
			Addresses: []string{"0a:58:64:80:00:03 100.128.0.3"}, Options: map[string]string{"iface-id-ver": oldUID},
			ExternalIDs: map[string]string{"pod": "true", "namespace": pod.Namespace,
				types.NetworkExternalID: deleteTestNetworkName, types.NADExternalID: deleteTestNADKey,
				types.TopologyExternalID: types.Layer3Topology},
		}
		f := NewFakeOVN(false, deleteTestNodeName)
		f.startWithDBSetup(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{
			&nbdb.LogicalSwitch{Name: switchName, Ports: []string{oldPort.UUID}}, oldPort,
		}}, pod, newDeleteTestNode(), &nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}})
		DeferCleanup(f.shutdown)
		Expect(f.NewUserDefinedNetworkController(nad)).To(Succeed(), "initialize the replacement's network")
		bnc := f.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName, ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())
		return f, pod, oldPort, switchName
	}

	removeNADMapping := func(bnc *BaseUserDefinedNetworkController) {
		bnc.networkManager = (&networkmanager.FakeNetworkManager{
			NADNetworks: map[string]util.NetInfo{deleteTestNADNamespace + "/other": bnc.GetNetInfo()},
		}).Interface()
	}

	It("keeps a live port after its NAD is deleted while another NAD still references the network", func() {
		f, pod, port, switchName := setupBootstrapReservation("replacement", "100.128.0.3/16")
		bnc := f.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		original, err := libovsdbops.GetLogicalSwitchPort(f.nbClient, &nbdb.LogicalSwitchPort{Name: port.Name})
		Expect(err).NotTo(HaveOccurred(), "read the attached port before restart")
		removeNADMapping(bnc)
		ctx := context.Background()
		_, err = bnc.SyncPods(ctx, []*corev1.Pod{pod})
		Expect(err).NotTo(HaveOccurred(), "restart after the NAD disappeared")
		ips := ovntest.MustParseIPNets("100.128.0.3/16")
		owner := bnc.podIPOwner(pod, deleteTestNADKey)
		Expect(bnc.lsManager.OwnsIPs(switchName, owner, ips)).To(BeTrue(), "restore the live port's IP")
		expected, err := bnc.PodExpectedOnNetwork(pod)
		Expect(err).NotTo(HaveOccurred(), "check pod membership without the NAD")
		Expect(expected).To(BeTrue(), "keep the live attachment eligible")
		state, err := bnc.ReconcilePod(ctx, nil, pod, nil)
		Expect(err).NotTo(HaveOccurred(), "reconcile the live pod")
		current, err := libovsdbops.GetLogicalSwitchPort(f.nbClient, &nbdb.LogicalSwitchPort{Name: port.Name})
		Expect(err).NotTo(HaveOccurred(), "a missing mapping cannot unplug the interface")
		Expect(current.UUID).To(Equal(original.UUID), "preserve the attached port across restart and reconciliation")
		Expect(bnc.lsManager.OwnsIPs(switchName, owner, ips)).To(BeTrue(), "keep the attachment's IP reserved")
		_, err = bnc.ReconcilePod(ctx, pod, nil, state)
		Expect(err).NotTo(HaveOccurred(), "tear down the pod without its NAD")
		_, err = libovsdbops.GetLogicalSwitchPort(f.nbClient, &nbdb.LogicalSwitchPort{Name: port.Name})
		Expect(err).To(MatchError(libovsdbclient.ErrNotFound), "delete the retained port on pod teardown")
		Expect(bnc.lsManager.OwnsIPs(switchName, owner, ips)).To(BeFalse(), "release the IP after the pod is deleted")
	})

	setupUnreadablePort := func(uid string) (*BaseUserDefinedNetworkController, *corev1.Pod, *nbdb.LogicalSwitchPort, string) {
		GinkgoHelper()
		f, pod, port, switchName := setupBootstrapReservation(uid, "100.128.0.3/16")
		port.Addresses = []string{"invalid"}
		Expect(libovsdbops.CreateOrUpdateLogicalSwitchPortsOnSwitch(f.nbClient, &nbdb.LogicalSwitch{Name: switchName}, port)).To(Succeed(), "write an unreadable port address")
		return f.userDefinedNetworkControllers[deleteTestNetworkName].bnc, pod, port, switchName
	}

	It("leaves an unreadable port with another UID for the replacement pod to repair", func() {
		bnc, pod, port, _ := setupUnreadablePort("old")
		ctx := context.Background()
		_, err := bnc.SyncPods(ctx, []*corev1.Pod{pod})
		Expect(err).NotTo(HaveOccurred(), "finish startup despite the stale address")
		current, err := libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{Name: port.Name})
		Expect(err).NotTo(HaveOccurred(), "keep the unreadable port out of the stale sweep")
		Expect(current.Options).To(HaveKeyWithValue("iface-id-ver", "old"), "startup must not adopt another pod's port")
		Expect(bnc.GetPodState(pod)).To(BeNil(), "do not publish the stale port under the replacement UID")
		_, err = bnc.ReconcilePod(ctx, nil, pod, nil)
		Expect(err).NotTo(HaveOccurred(), "repair the selected port during pod setup")
		Eventually(func(g Gomega) {
			repaired, err := libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{Name: port.Name})
			g.Expect(err).NotTo(HaveOccurred(), "read the repaired port")
			g.Expect(repaired.Options).To(HaveKeyWithValue("iface-id-ver", string(pod.UID)), "publish the current UID")
			g.Expect(repaired.Addresses).To(ContainElement(ContainSubstring("100.128.0.3")), "restore the pod address")
		}, 5*time.Second).Should(Succeed())
	})

	DescribeTable("removes an unreadable port after deselection and restart", func(uid string, removeNAD bool) {
		bnc, pod, port, switchName := setupUnreadablePort(uid)
		delete(pod.Annotations, nettypes.NetworkAttachmentAnnot)
		if removeNAD {
			removeNADMapping(bnc)
		}
		ctx := context.Background()
		_, err := bnc.SyncPods(ctx, []*corev1.Pod{pod})
		Expect(err).NotTo(HaveOccurred(), "continue startup despite the unreadable address")
		current, err := libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{Name: port.Name})
		Expect(err).NotTo(HaveOccurred(), "keep uncertain ownership out of the stale sweep")
		_, err = bnc.ReconcilePod(ctx, pod, nil, bnc.GetPodState(pod))
		Expect(err).NotTo(HaveOccurred(), "delete the port without running setup first")
		_, err = libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{UUID: current.UUID})
		Expect(err).To(MatchError(libovsdbclient.ErrNotFound), "remove the stale UUID on pod deletion")
		Expect(bnc.lsManager.AllocateIPs(switchName, "next-pod", ovntest.MustParseIPNets("100.128.0.3/16"))).To(Succeed(),
			"leave the IP available after teardown")
	},
		Entry("with a previous UID", "old", false),
		Entry("with a previous UID and a deleted NAD", "old", true),
		Entry("with the current UID and a deleted NAD", "replacement", true),
	)

	It("restores an unreadable port from its owner's annotation without blocking other pods", func() {
		bnc, pod, _, switchName := setupUnreadablePort("replacement")
		other := ovntest.NewPod(deleteTestNADNamespace, "other", deleteTestNodeName, "")
		setSecondaryPodNetworkForNADWithIP(other, deleteTestNADKey, "100.128.0.4/16")
		_, err := bnc.SyncPods(context.Background(), []*corev1.Pod{pod, other})
		Expect(err).NotTo(HaveOccurred(), "continue startup for the remaining pods")
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(pod, deleteTestNADKey), ovntest.MustParseIPNets("100.128.0.3/16"))).To(BeTrue(), "protect the verified owner's IP")
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(other, deleteTestNADKey), ovntest.MustParseIPNets("100.128.0.4/16"))).To(BeTrue(), "reserve the healthy pod's IP")
	})

	DescribeTable("cancels startup while restoring a pod port", func(read int, operation string) {
		f, pod, _, switchName := setupBootstrapReservation("replacement", "100.128.0.3/16")
		bnc := f.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		bnc.nbClient = &cancelStartupPortReadClient{Client: f.nbClient, cancel: cancel, readsUntilCancel: read}
		_, err := bnc.restoreAppliedPodPorts(ctx, []*corev1.Pod{pod})
		Expect(err).To(MatchError(context.Canceled), "stop restoring the port on cancellation")
		Expect(err).To(MatchError(ContainSubstring(operation)), "report the interrupted cache read")
		Expect(bnc.podPortsForReconcile(pod, nil)).To(BeEmpty(), "do not publish an unverified port")
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(pod, deleteTestNADKey),
			ovntest.MustParseIPNets("100.128.0.3/16"))).To(BeFalse(), "do not reserve an unverified address")
	},
		Entry("during the initial lookup", 1, "failed to look up pod port"),
		Entry("during the switch lookup", 2, "failed to look up switch"),
		Entry("during the ownership recheck", 3, "failed to recheck pod port"),
	)

	DescribeTable("cancels an in-flight startup port deletion", func(replacement bool) {
		f, pod, oldPort, _ := setupBootstrapReservation("old", "100.128.0.4/16")
		bnc := f.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		var pods []*corev1.Pod
		if replacement {
			pods = append(pods, pod)
		}
		paused := &pausePodTransactionClient{Client: f.nbClient, table: nbdb.LogicalSwitchPortTable, started: make(chan struct{}), release: make(chan struct{})}
		defer close(paused.release)
		bnc.nbClient = paused
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := bnc.SyncPods(ctx, pods)
			done <- err
		}()
		Eventually(paused.started, 5*time.Second).Should(BeClosed(), "wait for the port delete transaction")
		cancel()
		Eventually(done, time.Second).Should(Receive(MatchError(context.Canceled)), "cancel the transaction before it commits")
		_, err := libovsdbops.GetLogicalSwitchPort(f.nbClient, &nbdb.LogicalSwitchPort{Name: oldPort.Name})
		Expect(err).NotTo(HaveOccurred(), "the uncommitted port deletion must be retried")
	},
		Entry("when restoring a same-name replacement", true),
		Entry("when removing orphaned ports", false),
	)

	It("retires a previous pod's port with a different IP before allowing allocations", func() {
		f, pod, oldPort, switchName := setupBootstrapReservation("old", "100.128.0.4/16")
		bnc := f.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		bnc.nbClient = &podCleanupFailureClient{Client: f.nbClient, failDeleteTable: nbdb.LogicalSwitchPortTable}
		_, err := bnc.SyncPods(context.Background(), []*corev1.Pod{pod})
		Expect(err).To(MatchError(ContainSubstring("injected Logical_Switch_Port cleanup failure")),
			"bootstrap must not release workers while the stale address is still in use")
		_, err = libovsdbops.GetLogicalSwitchPort(f.nbClient, &nbdb.LogicalSwitchPort{Name: oldPort.Name})
		Expect(err).NotTo(HaveOccurred(), "the old port survives the failed transaction")

		bnc.nbClient = f.nbClient
		_, err = bnc.SyncPods(context.Background(), []*corev1.Pod{pod})
		Expect(err).NotTo(HaveOccurred(), "retry bootstrap")
		_, err = libovsdbops.GetLogicalSwitchPort(f.nbClient, &nbdb.LogicalSwitchPort{Name: oldPort.Name})
		Expect(err).To(MatchError(libovsdbclient.ErrNotFound), "remove the stale port before reusing its address")
		Expect(bnc.lsManager.AllocateIPs(switchName, "other-pod", ovntest.MustParseIPNets("100.128.0.3/16"))).To(Succeed())
		owner := bnc.podIPOwner(pod, deleteTestNADKey)
		ips := ovntest.MustParseIPNets("100.128.0.4/16")
		Expect(bnc.lsManager.OwnsIPs(switchName, owner, ips)).To(BeTrue(), "reserve the replacement's annotated IP")
		Expect(bnc.watchFactory.PodCoreInformer().Informer().GetStore().Delete(pod)).To(Succeed())
		_, err = bnc.ReconcilePod(context.Background(), pod, nil, nil)
		Expect(err).NotTo(HaveOccurred(), "delete the replacement before its first setup")
		Expect(bnc.lsManager.OwnsIPs(switchName, owner, ips)).To(BeFalse(), "release the replacement reservation")
	})

	DescribeTable("removes an older same-name LSP before releasing a bootstrap reservation", func(replacementIP string, deselect bool) {
		f, pod, oldPort, switchName := setupBootstrapReservation("old", replacementIP)
		bnc := f.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		_, err := bnc.SyncPods(context.Background(), []*corev1.Pod{pod})
		Expect(err).NotTo(HaveOccurred(), "restore the replacement's annotation-only reservation")
		ips := ovntest.MustParseIPNets(replacementIP)
		owner := bnc.podIPOwner(pod, deleteTestNADKey)
		Expect(bnc.podPortsForReconcile(pod, nil)[deleteTestNADKey].ipamOnly).To(BeTrue())
		Expect(bnc.lsManager.OwnsIPs(switchName, owner, ips)).To(BeTrue())
		if replacementIP != "100.128.0.3/16" {
			// Bootstrap removes mismatched ports. Exercise cleanup when the
			// old row only becomes visible after the initial sync.
			oldPort.UUID = ""
			Expect(libovsdbops.CreateOrUpdateLogicalSwitchPortsOnSwitch(f.nbClient, &nbdb.LogicalSwitch{Name: switchName}, oldPort)).
				To(Succeed(), "publish the old port after bootstrap")
		}
		var current *corev1.Pod
		if deselect {
			current = pod.DeepCopy()
			delete(current.Annotations, nettypes.NetworkAttachmentAnnot)
			Expect(bnc.watchFactory.PodCoreInformer().Informer().GetStore().Update(current)).To(Succeed())
		} else {
			Expect(bnc.watchFactory.PodCoreInformer().Informer().GetStore().Delete(pod)).To(Succeed(), "delete the replacement before its first successful setup")
		}
		bnc.nbClient = &podCleanupFailureClient{Client: f.nbClient, failDeleteTable: nbdb.LogicalSwitchPortTable}
		_, err = bnc.ReconcilePod(context.Background(), pod, current, nil)
		Expect(err).To(MatchError(ContainSubstring("injected Logical_Switch_Port cleanup failure")))
		Expect(bnc.lsManager.OwnsIPs(switchName, owner, ips)).To(BeTrue(), "failed stale-port deletion must retain the replacement's reservation")
		_, err = libovsdbops.GetLogicalSwitchPort(f.nbClient, &nbdb.LogicalSwitchPort{Name: oldPort.Name})
		Expect(err).NotTo(HaveOccurred(), "the failed transaction must leave the old LSP intact")
		bnc.nbClient = f.nbClient
		_, err = bnc.ReconcilePod(context.Background(), pod, current, nil)
		Expect(err).NotTo(HaveOccurred(), "retry stale-port deletion before releasing both address sets")
		Eventually(func() error {
			_, err := libovsdbops.GetLogicalSwitchPort(f.nbClient, &nbdb.LogicalSwitchPort{Name: oldPort.Name})
			return err
		}).Should(MatchError(libovsdbclient.ErrNotFound))
		Expect(bnc.lsManager.OwnsIPs(switchName, owner, ips)).To(BeFalse(), "release the replacement's reservation after the old row is gone")
	},
		Entry("when both generations use the same IP", "100.128.0.3/16", false),
		Entry("when the replacement reserves a different IP", "100.128.0.4/16", false),
		Entry("when the NAD is deselected before first setup", "100.128.0.3/16", true),
		Entry("when a deselected NAD reserved different IPs", "100.128.0.4/16", true),
	)

	It("releases a bootstrap reservation detached before its port is created", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		config.IPv4Mode, config.IPv6Mode = true, true
		alternateNADKey := deleteTestNADNamespace + "/blue-nad"
		nadA := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16,fd00::/48", types.NetworkRoleSecondary)
		nadB := ovntest.GenerateNAD(deleteTestNetworkName, "blue-nad", deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16,fd00::/48", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nadA)
		ovntest.AnnotateNADWithNetworkID("3", nadB)
		pod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "")
		pod.Annotations = map[string]string{nettypes.NetworkAttachmentAnnot: deleteTestNADKey + "," + alternateNADKey}
		ipsA := ovntest.MustParseIPNets("100.128.0.3/16", "fd00::3/64")
		ipsB := ovntest.MustParseIPNets("100.128.0.4/16", "fd00::4/64")
		for key, ips := range map[string][]*net.IPNet{deleteTestNADKey: ipsA, alternateNADKey: ipsB} {
			var err error
			pod.Annotations, err = util.MarshalPodAnnotation(pod.Annotations, &util.PodAnnotation{
				IPs: ips, MAC: util.IPAddrToHWAddr(ips[0].IP), Role: types.NetworkRoleSecondary,
			}, key)
			Expect(err).NotTo(HaveOccurred())
		}
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + deleteTestNodeName
		f := NewFakeOVN(false, deleteTestNodeName)
		f.startWithDBSetup(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{&nbdb.LogicalSwitch{Name: switchName}}},
			pod, newDeleteTestNode(), &nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nadA, *nadB}})
		DeferCleanup(f.shutdown)
		Expect(f.NewUserDefinedNetworkController(nadA)).To(Succeed())
		bnc := f.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName, ovntest.MustParseIPNets("100.128.0.0/16", "fd00::/64"), nil, nil)).To(Succeed())
		_, err := bnc.SyncPods(context.Background(), []*corev1.Pod{pod})
		Expect(err).NotTo(HaveOccurred())
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(pod, deleteTestNADKey), ipsA)).To(BeTrue())
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(pod, alternateNADKey), ipsB)).To(BeTrue())

		current := pod.DeepCopy()
		current.Annotations[nettypes.NetworkAttachmentAnnot] = alternateNADKey
		Expect(bnc.watchFactory.PodCoreInformer().Informer().GetStore().Update(current)).To(Succeed())
		state, err := bnc.ReconcilePod(context.Background(), nil, current, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(pod, deleteTestNADKey), ipsA)).To(BeFalse())
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(pod, alternateNADKey), ipsB)).To(BeTrue())
		_, err = libovsdbops.GetLogicalSwitchPort(f.nbClient, &nbdb.LogicalSwitchPort{Name: bnc.GetLogicalPortName(pod, deleteTestNADKey)})
		Expect(errors.Is(err, libovsdbclient.ErrNotFound)).To(BeTrue())

		// Reattach A and verify that each healthy port compares only its own
		// addresses, rather than repeatedly repairing against A+B's combined IPs.
		Expect(bnc.watchFactory.PodCoreInformer().Informer().GetStore().Update(pod)).To(Succeed())
		_, err = bnc.ReconcilePod(context.Background(), current, pod, state)
		Expect(err).NotTo(HaveOccurred())
		Expect(bnc.shouldEnsurePodLogicalPort(pod, deleteTestNADKey)).To(BeFalse())
		Expect(bnc.shouldEnsurePodLogicalPort(pod, alternateNADKey)).To(BeFalse())
	})

	DescribeTable("preserves live attachments across a selection change and restart", func(fullyDetached bool, topology, podNode string) {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		alternateNADKey := deleteTestNADNamespace + "/blue-nad"
		nadA := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		nadB := ovntest.GenerateNAD(deleteTestNetworkName, "blue-nad", deleteTestNADNamespace,
			topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nadA)
		ovntest.AnnotateNADWithNetworkID("3", nadB)
		pod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, podNode, "")
		setSecondaryPodNetworkForNADWithIP(pod, deleteTestNADKey, "100.128.0.3/16")
		pod.Annotations[nettypes.NetworkAttachmentAnnot] = alternateNADKey
		addSecondaryPodNetworkAnnotationForNADWithIP(pod, alternateNADKey, "100.128.0.4/16")
		if fullyDetached {
			delete(pod.Annotations, nettypes.NetworkAttachmentAnnot)
		}
		switchSuffix := deleteTestNodeName
		if topology == types.Layer2Topology {
			switchSuffix = types.OVNLayer2Switch
		}
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + switchSuffix
		oldPort := &nbdb.LogicalSwitchPort{
			UUID: "old-port-UUID", Name: util.GetUserDefinedNetworkLogicalPortName(pod.Namespace, pod.Name, deleteTestNADKey),
			Addresses: []string{"0a:58:64:80:00:03 100.128.0.3"},
			Options:   map[string]string{"iface-id-ver": string(pod.UID)},
			ExternalIDs: map[string]string{
				"pod": "true", "namespace": pod.Namespace,
				types.NetworkExternalID: deleteTestNetworkName, types.NADExternalID: deleteTestNADKey,
				types.TopologyExternalID: topology,
			},
		}
		fakeOVN := NewFakeOVN(false, deleteTestNodeName)
		fakeOVN.startWithDBSetup(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{
			&nbdb.LogicalSwitch{Name: switchName, Ports: []string{oldPort.UUID}}, oldPort,
		}}, pod, newDeleteTestNode(), &nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nadA, *nadB}})
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nadA)).To(Succeed())
		bnc := fakeOVN.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName, ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())
		_, syncErr := bnc.SyncPods(context.Background(), []*corev1.Pod{pod})
		Expect(syncErr).NotTo(HaveOccurred())
		oldIPs := ovntest.MustParseIPNets("100.128.0.3/16")
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(pod, deleteTestNADKey), oldIPs)).To(Equal(topology == types.Layer3Topology))
		expected, err := bnc.PodExpectedOnNetwork(pod)
		Expect(err).NotTo(HaveOccurred())
		Expect(expected).To(BeTrue(), "a live applied attachment keeps the pod relevant after all selections are removed")
		Expect(bnc.WatchPods(context.Background())).To(Succeed(), "reconcile the bootstrap attachment")
		expected, err = bnc.PodExpectedOnNetwork(pod)
		Expect(err).NotTo(HaveOccurred())
		Expect(expected).To(BeTrue(), "a second observation must still see the bootstrapped attachment")
		restored, err := libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{Name: oldPort.Name})
		Expect(err).NotTo(HaveOccurred(), "a selection edit must preserve the live bootstrap port")
		if podNode == deleteTestNodeName {
			changes := bnc.getLocalPolicyPortChanges(&networkPolicy{}, pod, true, nil, nil)
			Expect(changes.portsToAdd).To(HaveKeyWithValue(restored.Name, restored.UUID), "new policies must protect the live port after restart")

			invalid := pod.DeepCopy()
			invalid.Annotations[nettypes.NetworkAttachmentAnnot] = "["
			_, err = bnc.getPodNADKeys(invalid)
			Expect(err).To(HaveOccurred(), "the invalid selection must fail NAD resolution")
			changes = bnc.getLocalPolicyPortChanges(&networkPolicy{}, invalid, true, map[string]string{"other": "existing"}, nil)
			Expect(changes.portsToAdd).To(HaveKeyWithValue(restored.Name, restored.UUID), "protect retained ports despite invalid selection")
			Expect(changes.portsToDelete).To(BeEmpty(), "keep existing protection while selection is unknown")
		}
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(pod, deleteTestNADKey), oldIPs)).To(Equal(topology == types.Layer3Topology), "preserve the live port's reservation")

		Expect(fakeOVN.fakeClient.KubeClient.CoreV1().Pods(pod.Namespace).Delete(context.Background(), pod.Name, metav1.DeleteOptions{})).To(Succeed(), "delete the pod through its informer")
		Eventually(func() error {
			_, err := libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{Name: oldPort.Name})
			return err
		}).Should(MatchError(libovsdbclient.ErrNotFound), "actual pod deletion must remove the retained attachment")
		Eventually(func() bool {
			return bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(pod, deleteTestNADKey), oldIPs)
		}).Should(BeFalse(), "release the reservation only after deletion")
	},
		Entry("while another NAD remains selected", false, types.Layer3Topology, deleteTestNodeName),
		Entry("when the last NAD was deselected", true, types.Layer3Topology, deleteTestNodeName),
		Entry("on Layer2 with cluster-managed IPAM", true, types.Layer2Topology, deleteTestNodeName),
		Entry("on Layer2 for a remote pod", true, types.Layer2Topology, "remote-node"),
	)

	DescribeTable("protects post-restart allocations before their pod annotations are published", func(deletePod bool) {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		alternateNADName := "blue-nad"
		alternateNADKey := deleteTestNADNamespace + "/" + alternateNADName
		nadA := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		nadB := ovntest.GenerateNAD(deleteTestNetworkName, alternateNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nadA)
		ovntest.AnnotateNADWithNetworkID("3", nadB)
		nads := []nettypes.NetworkAttachmentDefinition{*nadA, *nadB}

		// This is the API state after a controller restart: the old pod is no
		// longer attached to NAD A, but its immutable network annotation still
		// contains A's released address.
		oldPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "")
		oldPod.UID = "old-pod-uid"
		oldPod.Annotations = map[string]string{nettypes.NetworkAttachmentAnnot: alternateNADKey}
		addSecondaryPodNetworkAnnotationForNADWithIP(oldPod, deleteTestNADKey, "100.128.0.3/16")
		addSecondaryPodNetworkAnnotationForNADWithIP(oldPod, alternateNADKey, "100.128.0.4/16")

		newOwner := ovntest.NewPod(deleteTestNADNamespace, "new-owner", deleteTestNodeName, "")
		newOwner.UID = "new-owner-uid"
		newOwner.Annotations = map[string]string{nettypes.NetworkAttachmentAnnot: deleteTestNADKey}

		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + deleteTestNodeName
		fakeOVN := NewFakeOVN(false, deleteTestNodeName)
		fakeOVN.startWithDBSetup(
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{&nbdb.LogicalSwitch{Name: switchName}}},
			oldPod,
			newOwner,
			newNode(deleteTestNodeName, "192.0.2.10/24"),
			&nettypes.NetworkAttachmentDefinitionList{Items: nads},
		)
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nadA)).To(Succeed())
		bnc := fakeOVN.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName,
			ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())
		_, syncErr := bnc.SyncPods(context.Background(), []*corev1.Pod{oldPod, newOwner})
		Expect(syncErr).NotTo(HaveOccurred())

		state, err := bnc.ReconcilePod(context.Background(), nil, oldPod, nil)
		Expect(err).NotTo(HaveOccurred())

		reattachedPod := oldPod.DeepCopy()
		reattachedPod.Annotations[nettypes.NetworkAttachmentAnnot] = deleteTestNADKey + "," + alternateNADKey
		if !deletePod {
			_, err = fakeOVN.fakeClient.KubeClient.CoreV1().Pods(oldPod.Namespace).Update(
				context.Background(), reattachedPod, metav1.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() string {
				pod, getErr := bnc.watchFactory.GetPod(oldPod.Namespace, oldPod.Name)
				if getErr != nil {
					return ""
				}
				return pod.Annotations[nettypes.NetworkAttachmentAnnot]
			}).Should(Equal(deleteTestNADKey + "," + alternateNADKey))
		}

		// Different pod keys reconcile concurrently. Pause the new owner's real
		// reconcile after IPAM reserves the old address but before the API patch
		// makes that ownership observable through the informer.
		patchStarted := make(chan struct{})
		patchContinue := make(chan struct{})
		var patchStartedOnce, patchContinueOnce sync.Once
		fakeOVN.fakeClient.KubeClient.(*fakecore.Clientset).PrependReactor("patch", "pods",
			func(action ktesting.Action) (bool, runtime.Object, error) {
				patch := action.(ktesting.PatchAction)
				if patch.GetName() != newOwner.Name {
					return false, nil, nil
				}
				patchStartedOnce.Do(func() { close(patchStarted) })
				<-patchContinue
				return false, nil, nil
			})

		ownerFinished := make(chan struct{})
		var ownerErr error
		go func() {
			defer close(ownerFinished)
			_, ownerErr = bnc.ReconcilePod(context.Background(), nil, newOwner, nil)
		}()
		finishOwner := func() {
			patchContinueOnce.Do(func() { close(patchContinue) })
			select {
			case <-ownerFinished:
			case <-time.After(5 * time.Second):
				Fail("new owner reconcile did not finish")
			}
			Expect(ownerErr).NotTo(HaveOccurred())
		}
		DeferCleanup(finishOwner)

		select {
		case <-patchStarted:
		case <-ownerFinished:
			Fail(fmt.Sprintf("new owner returned before its annotation patch: %v", ownerErr))
		case <-time.After(5 * time.Second):
			Fail("new owner did not reach its annotation patch")
		}
		ownerIPs := ovntest.MustParseIPNets("100.128.0.3/16")
		Expect(bnc.lsManager.AllocateIPs(switchName, "test-owner", ownerIPs)).To(MatchError(ipallocator.ErrAllocatedByOther),
			"the new owner's reservation must already exist")
		cachedOwner, err := bnc.watchFactory.GetPod(newOwner.Namespace, newOwner.Name)
		Expect(err).NotTo(HaveOccurred())
		_, err = util.UnmarshalPodAnnotation(cachedOwner.Annotations, deleteTestNADKey)
		Expect(util.IsAnnotationNotSetError(err)).To(BeTrue(), "the new owner's annotation is still unpublished")

		if deletePod {
			_, err = bnc.ReconcilePod(context.Background(), oldPod, nil, state)
			Expect(err).NotTo(HaveOccurred())
			Expect(bnc.lsManager.AllocateIPs(switchName, "test-owner", ownerIPs)).To(MatchError(ipallocator.ErrAllocatedByOther),
				"stale deletion must preserve the unpublished allocation")
			finishOwner()
			return
		}

		_, err = bnc.ReconcilePod(context.Background(), oldPod, reattachedPod, state)
		Expect(errors.Is(err, ipallocator.ErrAllocatedByOther)).To(BeTrue(),
			"stale reattachment must not use the unpublished allocation")
		_, err = libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{
			Name: bnc.GetLogicalPortName(oldPod, deleteTestNADKey),
		})
		Expect(errors.Is(err, libovsdbclient.ErrNotFound)).To(BeTrue(),
			"stale reattachment must not create a duplicate LSP")
		finishOwner()
	},
		Entry("during stale-pod reattachment", false),
		Entry("during stale-pod deletion", true),
	)

	DescribeTable("protects bootstrap-restored allocations until owner teardown", func(deletePod, ownerCompleted bool) {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		alternateNADName := "blue-nad"
		alternateNADKey := deleteTestNADNamespace + "/" + alternateNADName
		nadA := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		nadB := ovntest.GenerateNAD(deleteTestNetworkName, alternateNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nadA)
		ovntest.AnnotateNADWithNetworkID("3", nadB)

		oldPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "")
		oldPod.UID = "old-pod-uid"
		setSecondaryPodNetworkForNADWithIP(oldPod, deleteTestNADKey, "100.128.0.3/16")
		addSecondaryPodNetworkAnnotationForNADWithIP(oldPod, alternateNADKey, "100.128.0.4/16")
		oldPod.Annotations[nettypes.NetworkAttachmentAnnot] = alternateNADKey

		ownerPod := ovntest.NewPod(deleteTestNADNamespace, "owner-pod", deleteTestNodeName, "")
		ownerPod.UID = "owner-pod-uid"
		ownerPod.Annotations = map[string]string{nettypes.NetworkAttachmentAnnot: deleteTestNADKey}
		setSecondaryPodNetworkForNADWithIP(ownerPod, deleteTestNADKey, "100.128.0.3/16")

		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + deleteTestNodeName
		fakeOVN := NewFakeOVN(false, deleteTestNodeName)
		fakeOVN.startWithDBSetup(
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{&nbdb.LogicalSwitch{Name: switchName}}},
			oldPod,
			ownerPod,
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nadA, *nadB}},
		)
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nadA)).To(Succeed())
		bnc := fakeOVN.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName,
			ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())

		// Bootstrap restores the selected owner's reservation before ordinary
		// reconciliation. Keep that ownership while the owner's desired state
		// has changed but its actual teardown is still queued.
		_, syncErr := bnc.SyncPods(context.Background(), []*corev1.Pod{oldPod, ownerPod})
		Expect(syncErr).NotTo(HaveOccurred())
		state, err := bnc.ReconcilePod(context.Background(), nil, oldPod, nil)
		Expect(err).NotTo(HaveOccurred())
		_, err = bnc.ReconcilePod(context.Background(), nil, ownerPod, nil)
		Expect(err).NotTo(HaveOccurred())

		retiringOwner := ownerPod.DeepCopy()
		if ownerCompleted {
			retiringOwner.Status.Phase = corev1.PodSucceeded
			_, err = fakeOVN.fakeClient.KubeClient.CoreV1().Pods(ownerPod.Namespace).UpdateStatus(
				context.Background(), retiringOwner, metav1.UpdateOptions{})
		} else {
			delete(retiringOwner.Annotations, nettypes.NetworkAttachmentAnnot)
			_, err = fakeOVN.fakeClient.KubeClient.CoreV1().Pods(ownerPod.Namespace).Update(
				context.Background(), retiringOwner, metav1.UpdateOptions{})
		}
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool {
			pod, err := bnc.watchFactory.GetPod(ownerPod.Namespace, ownerPod.Name)
			if err != nil {
				return false
			}
			if ownerCompleted {
				return util.PodCompleted(pod)
			}
			return pod.Annotations[nettypes.NetworkAttachmentAnnot] == ""
		}).Should(BeTrue())

		ownerIPs := ovntest.MustParseIPNets("100.128.0.3/16")
		if deletePod {
			_, err = bnc.ReconcilePod(context.Background(), oldPod, nil, state)
			Expect(err).NotTo(HaveOccurred())
			Expect(bnc.lsManager.AllocateIPs(switchName, "test-owner", ownerIPs)).To(MatchError(ipallocator.ErrAllocatedByOther),
				"stale deletion must preserve a bootstrap-restored owner until its teardown")
			return
		}

		reattachedPod := oldPod.DeepCopy()
		reattachedPod.Annotations[nettypes.NetworkAttachmentAnnot] = deleteTestNADKey + "," + alternateNADKey
		_, err = fakeOVN.fakeClient.KubeClient.CoreV1().Pods(oldPod.Namespace).Update(
			context.Background(), reattachedPod, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() string {
			pod, err := bnc.watchFactory.GetPod(oldPod.Namespace, oldPod.Name)
			if err != nil {
				return ""
			}
			return pod.Annotations[nettypes.NetworkAttachmentAnnot]
		}).Should(Equal(deleteTestNADKey + "," + alternateNADKey))

		_, err = bnc.ReconcilePod(context.Background(), oldPod, reattachedPod, state)
		Expect(errors.Is(err, ipallocator.ErrAllocatedByOther)).To(BeTrue(),
			"stale reattachment must wait for the bootstrap-restored owner's teardown")
		_, err = libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{
			Name: bnc.GetLogicalPortName(oldPod, deleteTestNADKey),
		})
		Expect(errors.Is(err, libovsdbclient.ErrNotFound)).To(BeTrue(),
			"stale reattachment must not create a duplicate LSP")
	},
		Entry("during stale-pod reattachment while owner is detaching", false, false),
		Entry("during stale-pod deletion while owner is detaching", true, false),
		Entry("during stale-pod reattachment while owner is completed", false, true),
		Entry("during stale-pod deletion while owner is completed", true, true),
	)

	It("retires a stale bootstrap claimant after successful teardown", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)

		stalePod := ovntest.NewPod(deleteTestNADNamespace, "stale-pod", deleteTestNodeName, "")
		stalePod.UID = "stale-pod-uid"
		setSecondaryPodNetworkWithIP(stalePod, "100.128.0.3/16")
		stalePod.Status.Phase = corev1.PodSucceeded
		ownerPod := ovntest.NewPod(deleteTestNADNamespace, "owner-pod", deleteTestNodeName, "")
		ownerPod.UID = "owner-pod-uid"
		setSecondaryPodNetworkWithIP(ownerPod, "100.128.0.3/16")

		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + deleteTestNodeName
		ownerPort := &nbdb.LogicalSwitchPort{
			UUID:      "owner-port-UUID",
			Name:      util.GetUserDefinedNetworkLogicalPortName(ownerPod.Namespace, ownerPod.Name, deleteTestNADKey),
			Addresses: []string{"0a:58:64:80:00:03 100.128.0.3"},
			Options: map[string]string{
				"iface-id-ver":      string(ownerPod.UID),
				"requested-chassis": deleteTestNodeName,
			},
			ExternalIDs: map[string]string{
				"pod":                    "true",
				"namespace":              ownerPod.Namespace,
				types.NetworkExternalID:  deleteTestNetworkName,
				types.NADExternalID:      deleteTestNADKey,
				types.TopologyExternalID: types.Layer3Topology,
			},
		}
		fakeOVN := NewFakeOVN(false, deleteTestNodeName)
		fakeOVN.startWithDBSetup(
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{
				&nbdb.LogicalSwitch{Name: switchName, Ports: []string{ownerPort.UUID}},
				ownerPort,
			}},
			stalePod,
			ownerPod,
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
		)
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nad)).To(Succeed())
		bnc := fakeOVN.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName,
			ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())

		// Startup restores the applied owner. Cleaning up the stale annotation
		// must not disturb that reservation or prevent its eventual release.
		_, syncErr := bnc.SyncPods(context.Background(), []*corev1.Pod{stalePod, ownerPod})
		Expect(syncErr).NotTo(HaveOccurred())
		_, err := bnc.ReconcilePod(context.Background(), stalePod, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(ownerPod, deleteTestNADKey),
			ovntest.MustParseIPNets("100.128.0.3/16"))).To(BeTrue(), "stale teardown must preserve the owner before it reconciles again")

		ownerState, err := bnc.ReconcilePod(context.Background(), nil, ownerPod, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(fakeOVN.fakeClient.KubeClient.CoreV1().Pods(ownerPod.Namespace).Delete(
			context.Background(), ownerPod.Name, metav1.DeleteOptions{})).To(Succeed())
		Eventually(func() error {
			_, err := bnc.watchFactory.GetPod(ownerPod.Namespace, ownerPod.Name)
			return err
		}).Should(HaveOccurred())
		_, err = bnc.ReconcilePod(context.Background(), ownerPod, nil, ownerState)
		Expect(err).NotTo(HaveOccurred())
		Expect(bnc.lsManager.AllocateIPs(switchName, "test-owner",
			ovntest.MustParseIPNets("100.128.0.3/16"))).To(Succeed())
	})

	It("ignores a bootstrap port still attached to the previous network", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		pod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "")
		setSecondaryPodNetworkWithIP(pod, "100.128.0.3/16")
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + deleteTestNodeName
		port := &nbdb.LogicalSwitchPort{
			UUID: "old-network-port", Name: util.GetUserDefinedNetworkLogicalPortName(pod.Namespace, pod.Name, deleteTestNADKey),
			Addresses: []string{"0a:58:64:80:00:03 100.128.0.3"},
			Options:   map[string]string{"iface-id-ver": string(pod.UID)},
		}
		f := NewFakeOVN(false, deleteTestNodeName)
		f.startWithDBSetup(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{
			&nbdb.LogicalSwitch{Name: "old-network_" + deleteTestNodeName, Ports: []string{port.UUID}},
			&nbdb.LogicalSwitch{Name: switchName}, port,
		}}, pod, newDeleteTestNode(), &nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}})
		DeferCleanup(f.shutdown)
		Expect(f.NewUserDefinedNetworkController(nad)).To(Succeed())
		bnc := f.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName, ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())
		ports, err := bnc.restoreAppliedPodPorts(context.Background(), []*corev1.Pod{pod})
		Expect(err).NotTo(HaveOccurred())
		Expect(ports).To(BeEmpty())
		Expect(bnc.podPortsForReconcile(pod, nil)).To(BeEmpty())
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(pod, deleteTestNADKey),
			ovntest.MustParseIPNets("100.128.0.3/16"))).To(BeFalse())
		_, err = libovsdbops.GetLogicalSwitchPort(f.nbClient, &nbdb.LogicalSwitchPort{Name: port.Name})
		Expect(err).NotTo(HaveOccurred(), "the previous controller owns removal of this port")
	})

	It("retries bootstrap ownership restoration if the port changes between reads", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		pod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "")
		setSecondaryPodNetworkWithIP(pod, "100.128.0.3/16")
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + deleteTestNodeName
		port := &nbdb.LogicalSwitchPort{
			UUID: "old-port", Name: util.GetUserDefinedNetworkLogicalPortName(pod.Namespace, pod.Name, deleteTestNADKey),
			Addresses: []string{"0a:58:64:80:00:03 100.128.0.3"},
			Options:   map[string]string{"iface-id-ver": string(pod.UID)},
		}
		f := NewFakeOVN(false, deleteTestNodeName)
		f.startWithDBSetup(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{
			&nbdb.LogicalSwitch{Name: switchName, Ports: []string{port.UUID}}, port,
		}}, pod, newDeleteTestNode(), &nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}})
		DeferCleanup(f.shutdown)
		Expect(f.NewUserDefinedNetworkController(nad)).To(Succeed())
		bnc := f.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName, ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())
		replacement := port.DeepCopy()
		replacement.UUID = ""
		replacement.Options["iface-id-ver"] = "replacement"
		replacement.Addresses = []string{"0a:58:64:80:00:04 100.128.0.4"}
		bnc.nbClient = &replacePodPortAfterReadClient{Client: f.nbClient, replacement: replacement, switchName: switchName}
		_, err := bnc.restoreAppliedPodPorts(context.Background(), []*corev1.Pod{pod})
		Expect(err).To(MatchError(ContainSubstring("changed UUID while restoring IP ownership")))
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(pod, deleteTestNADKey),
			ovntest.MustParseIPNets("100.128.0.3/16"))).To(BeFalse(), "a mixed snapshot must not reserve the old row's addresses")

		current := pod.DeepCopy()
		current.UID = "replacement"
		setSecondaryPodNetworkWithIP(current, "100.128.0.4/16")
		_, err = bnc.restoreAppliedPodPorts(context.Background(), []*corev1.Pod{current})
		Expect(err).NotTo(HaveOccurred(), "a fresh bootstrap snapshot should restore the replacement")
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(current, deleteTestNADKey),
			ovntest.MustParseIPNets("100.128.0.4/16"))).To(BeTrue())
	})

	DescribeTable("preserves a completed pod's applied startup allocation", func(deleteStalePod, repeatedNAD bool) {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		attachmentKey := deleteTestNADKey
		networkSubnets := "100.128.0.0/16"
		nodeSubnets := ovntest.MustParseIPNets("100.128.0.0/16")
		appliedIPs := ovntest.MustParseIPNets("100.128.0.3/16")
		if repeatedNAD {
			config.IPv4Mode, config.IPv6Mode = true, true
			attachmentKey = util.GetIndexedNADKey(deleteTestNADKey, 1)
			networkSubnets += ",fd00::/48"
			nodeSubnets = append(nodeSubnets, ovntest.MustParseIPNet("fd00::/64"))
			appliedIPs = append(appliedIPs, ovntest.MustParseIPNet("fd00::3/64"))
		}
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer3Topology, networkSubnets, types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)

		stalePod := ovntest.NewPod(deleteTestNADNamespace, "stale-pod", deleteTestNodeName, "")
		stalePod.UID = "stale-pod-uid"
		setSecondaryPodNetworkWithIP(stalePod, "100.128.0.3/16")
		ownerPod := ovntest.NewPod(deleteTestNADNamespace, "owner-pod", deleteTestNodeName, "")
		ownerPod.UID = "owner-pod-uid"
		setSecondaryPodNetworkWithIP(ownerPod, "100.128.0.3/16")
		ownerPod.Status.Phase = corev1.PodSucceeded
		if repeatedNAD {
			for i, pod := range []*corev1.Pod{stalePod, ownerPod} {
				pod.Annotations[nettypes.NetworkAttachmentAnnot] = deleteTestNADKey + "," + deleteTestNADKey
				annotation, err := util.UnmarshalPodAnnotation(pod.Annotations, deleteTestNADKey)
				Expect(err).NotTo(HaveOccurred())
				delete(pod.Annotations, types.OvnPodAnnotationName)
				annotation.IPs = ovntest.MustParseIPNets(fmt.Sprintf("100.128.0.%d/16", i+4), fmt.Sprintf("fd00::%d/64", i+4))
				annotation.MAC = util.IPAddrToHWAddr(annotation.IPs[0].IP)
				annotation.Gateways = append(annotation.Gateways, net.ParseIP("fd00::1"))
				pod.Annotations, err = util.MarshalPodAnnotation(pod.Annotations, annotation, deleteTestNADKey)
				Expect(err).NotTo(HaveOccurred())
				annotation.IPs = appliedIPs
				annotation.MAC = util.IPAddrToHWAddr(appliedIPs[0].IP)
				pod.Annotations, err = util.MarshalPodAnnotation(pod.Annotations, annotation, attachmentKey)
				Expect(err).NotTo(HaveOccurred())
			}
		}

		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + deleteTestNodeName
		ownerPort := &nbdb.LogicalSwitchPort{
			UUID:      "owner-port-UUID",
			Name:      util.GetUserDefinedNetworkLogicalPortName(ownerPod.Namespace, ownerPod.Name, attachmentKey),
			Addresses: []string{"0a:58:64:80:00:03 " + util.JoinIPNetIPs(appliedIPs, " ")},
			Options: map[string]string{
				"iface-id-ver":      string(ownerPod.UID),
				"requested-chassis": deleteTestNodeName,
			},
			ExternalIDs: map[string]string{
				"pod":                    "true",
				"namespace":              ownerPod.Namespace,
				types.NetworkExternalID:  deleteTestNetworkName,
				types.NADExternalID:      attachmentKey,
				types.TopologyExternalID: types.Layer3Topology,
			},
		}
		fakeOVN := NewFakeOVN(false, deleteTestNodeName)
		fakeOVN.startWithDBSetup(
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{
				&nbdb.LogicalSwitch{Name: switchName, Ports: []string{ownerPort.UUID}},
				ownerPort,
			}},
			stalePod,
			ownerPod,
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
		)
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nad)).To(Succeed())
		bnc := fakeOVN.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName,
			nodeSubnets, nil, nil)).To(Succeed())

		// A running pod's stale reselected annotation must not outrank the
		// completed pod's UID-tagged LSP while that owner's teardown is pending.
		_, syncErr := bnc.SyncPods(context.Background(), []*corev1.Pod{stalePod, ownerPod})
		Expect(syncErr).NotTo(HaveOccurred())
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(ownerPod, attachmentKey),
			appliedIPs)).To(BeTrue())

		if deleteStalePod {
			_, err := bnc.ReconcilePod(context.Background(), stalePod, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			_, err = libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: ownerPort.Name})
			Expect(err).NotTo(HaveOccurred())
			Expect(bnc.lsManager.AllocateIPs(switchName, "test-owner",
				appliedIPs)).To(MatchError(ipallocator.ErrAllocatedByOther))
			return
		}

		_, err := bnc.ReconcilePod(context.Background(), nil, stalePod, nil)
		Expect(errors.Is(err, ipallocator.ErrAllocatedByOther)).To(BeTrue())
		_, err = libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{
			Name: bnc.GetLogicalPortName(stalePod, attachmentKey),
		})
		Expect(errors.Is(err, libovsdbclient.ErrNotFound)).To(BeTrue())
	},
		Entry("while rejecting stale reattachment", false, false),
		Entry("while deleting the stale pod", true, false),
		Entry("dual-stack repeated NAD while rejecting stale reattachment", false, true),
		Entry("dual-stack repeated NAD while deleting the stale pod", true, true),
	)

	It("does not allocate or annotate across a same-name pod replacement", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)

		oldPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "")
		oldPod.UID = "old-pod-uid"
		oldPod.Annotations = map[string]string{nettypes.NetworkAttachmentAnnot: deleteTestNADKey}
		replacementPod := oldPod.DeepCopy()
		replacementPod.UID = "replacement-pod-uid"

		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + deleteTestNodeName
		fakeOVN := NewFakeOVN(false, deleteTestNodeName)
		fakeOVN.startWithDBSetup(
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{&nbdb.LogicalSwitch{Name: switchName}}},
			replacementPod,
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
		)
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nad)).To(Succeed())
		bnc := fakeOVN.userDefinedNetworkControllers[deleteTestNetworkName].bnc
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName,
			ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())

		// The pod can be replaced after a worker captured the old object but
		// before the annotation allocator reads the lister. That stale attempt
		// must abort instead of allocating for, and patching, the new UID.
		_, err := bnc.ReconcilePod(context.Background(), nil, oldPod, nil)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		currentPod, err := fakeOVN.fakeClient.KubeClient.CoreV1().Pods(replacementPod.Namespace).Get(
			context.Background(), replacementPod.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(currentPod.Annotations).NotTo(HaveKey(types.OvnPodAnnotationName))
		for _, pod := range []*corev1.Pod{oldPod, replacementPod} {
			Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(pod, deleteTestNADKey),
				ovntest.MustParseIPNets("100.128.0.3/16"))).To(BeFalse(), "stale setup must not reserve IPs for either UID")
		}

		_, err = bnc.ReconcilePod(context.Background(), nil, replacementPod, nil)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool {
			pod, err := bnc.watchFactory.GetPod(replacementPod.Namespace, replacementPod.Name)
			if err != nil || pod.UID != replacementPod.UID {
				return false
			}
			_, err = util.UnmarshalPodAnnotation(pod.Annotations, deleteTestNADKey)
			return err == nil
		}).Should(BeTrue())

		allocatedIPs := ovntest.MustParseIPNets("100.128.0.3/16")
		Expect(bnc.lsManager.OwnsIPs(switchName, bnc.podIPOwner(replacementPod, deleteTestNADKey), allocatedIPs)).To(BeTrue())
	})

	DescribeTable("releases stale Layer3 IPAM state without deleting a replacement-owned LSP",
		func(replacementIP string, expectReleased bool) {
			config.OVNKubernetesFeature.EnableMultiNetwork = true
			nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
				types.Layer3Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
			ovntest.AnnotateNADWithNetworkID("3", nad)
			currentPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, replacementIP)
			currentPod.UID = "new-pod-uid"
			setSecondaryPodNetworkWithIP(currentPod, replacementIP+"/16")
			deletedPod := currentPod.DeepCopy()
			deletedPod.UID = "deleted-pod-uid"
			deletedPod.Annotations = map[string]string{types.OvnPodAnnotationName: "not-json"}

			currentLSP := newDeleteTestPodLSP(currentPod, deleteTestNADKey, types.Layer3Topology, "0a:58:64:80:00:04 "+replacementIP)
			currentLSP.UUID = currentLSP.Name + "-current-UUID"
			currentLSP.Options = map[string]string{"iface-id-ver": string(currentPod.UID)}
			lspName := currentLSP.Name
			switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + deleteTestNodeName
			logicalSwitch := newDeleteTestSwitch(switchName, currentLSP)

			fakeOVN, controller := startDeleteTestController(nad,
				libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{logicalSwitch, currentLSP}},
				currentPod,
				newDeleteTestNode(),
				&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
			)
			Expect(controller.bnc.lsManager.AddOrUpdateSwitch(switchName,
				ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed(), "initialize the logical switch IP allocator")

			staleIPs := ovntest.MustParseIPNets("100.128.0.3/16")
			owner := deletedPod
			if !expectReleased {
				owner = currentPod
			}
			Expect(controller.bnc.lsManager.AllocateIPs(switchName, controller.bnc.podIPOwner(owner, deleteTestNADKey), staleIPs)).To(Succeed(), "reserve the cached IP for its expected owner before cleanup")
			currentIPs := ovntest.MustParseIPNets(replacementIP + "/16")
			if replacementIP != "100.128.0.3" {
				Expect(controller.bnc.lsManager.AllocateIPs(switchName, controller.bnc.podIPOwner(currentPod, deleteTestNADKey), currentIPs)).To(Succeed(), "reserve the replacement pod IP before cleanup")
			}
			persistedCurrentLSP, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: lspName})
			Expect(err).NotTo(HaveOccurred(), "read the replacement-owned port before stale cleanup")
			currentPortInfo := controller.bnc.logicalPortCache.add(currentPod, switchName, deleteTestNADKey,
				deleteTestNetworkName, persistedCurrentLSP.UUID, ovntest.MustParseMAC("0a:58:64:80:00:04"), currentIPs)
			stalePortInfo := &lpInfo{
				podUID:             deletedPod.UID,
				name:               lspName,
				uuid:               "deleted-port-UUID",
				logicalSwitch:      switchName,
				appliedNetworkName: deleteTestNetworkName,
				mac:                ovntest.MustParseMAC("0a:58:64:80:00:03"),
				ips:                staleIPs,
			}

			Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(), deletedPod, map[string]*lpInfo{
				deleteTestNADKey: stalePortInfo,
			})).To(Succeed(), "clean up stale Layer3 allocations while preserving the replacement port and its IP")

			actualLSP, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: lspName})
			Expect(err).NotTo(HaveOccurred(), "preserve the replacement-owned port after stale cleanup")
			Expect(actualLSP.UUID).To(Equal(persistedCurrentLSP.UUID), "deleting the old pod must preserve the replacement port UUID in NBDB")
			cachedPortInfo, err := controller.bnc.logicalPortCache.get(currentPod, deleteTestNADKey)
			Expect(err).NotTo(HaveOccurred(), "retain the replacement-owned port in the cache")
			Expect(cachedPortInfo.uuid).To(Equal(currentPortInfo.uuid), "deleting the old pod must preserve the replacement port UUID in the cache")
			Expect(cachedPortInfo.expires.IsZero()).To(BeTrue(), "deleting the old pod must not expire the replacement cache entry")

			err = controller.bnc.lsManager.AllocateIPs(switchName, "test-owner", staleIPs)
			if expectReleased {
				Expect(err).NotTo(HaveOccurred(), "reuse the stale allocation after cleanup")
			} else {
				Expect(ipallocator.IsErrAllocated(err)).To(BeTrue(), "stale cache cleanup must preserve the replacement IP reservation: %v", err)
			}
			Expect(controller.bnc.lsManager.AllocateIPs(switchName, "another-owner", currentIPs)).To(MatchError(ipallocator.ErrAllocatedByOther),
				"stale cleanup must preserve the replacement pod's reservation")
		},
		Entry("when the replacement uses a different IP", "100.128.0.4", true),
		Entry("but preserves the allocation when the replacement uses the same IP", "100.128.0.3", false),
	)

	DescribeTable("discovers all durable pod ports when the applied cache is partial",
		func(annotationState string, staleCachedUUID bool) {
			config.OVNKubernetesFeature.EnableMultiNetwork = true
			alternateNADName := "blue-nad"
			alternateNADKey := deleteTestNADNamespace + "/" + alternateNADName
			primaryNAD := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
				types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
			alternateNAD := ovntest.GenerateNAD(deleteTestNetworkName, alternateNADName, deleteTestNADNamespace,
				types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
			ovntest.AnnotateNADWithNetworkID("3", primaryNAD)
			ovntest.AnnotateNADWithNetworkID("3", alternateNAD)

			deletedPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
			deletedPod.UID = "deleted-pod-uid"
			deletedPod.Annotations = map[string]string{}
			if annotationState == "malformed" {
				deletedPod.Annotations[types.OvnPodAnnotationName] = "not-json"
			} else if annotationState == "valid" {
				setSecondaryPodNetwork(deletedPod)
				var err error
				deletedPod.Annotations, err = util.MarshalPodAnnotation(deletedPod.Annotations, &util.PodAnnotation{
					MAC:  ovntest.MustParseMAC("0a:58:64:80:00:03"),
					IPs:  ovntest.MustParseIPNets("100.128.0.4/16"),
					Role: types.NetworkRoleSecondary,
				}, alternateNADKey)
				Expect(err).NotTo(HaveOccurred(), "annotate both applied attachments before removing one NAD mapping")
			}

			newLSP := func(nadKey, ip string) *nbdb.LogicalSwitchPort {
				lsp := newDeleteTestPodLSP(deletedPod, nadKey, types.Layer2Topology, "0a:58:64:80:00:03 "+ip)
				lsp.Options = map[string]string{"iface-id-ver": string(deletedPod.UID)}
				return lsp
			}
			primaryLSP := newLSP(deleteTestNADKey, "100.128.0.3")
			alternateLSP := newLSP(alternateNADKey, "100.128.0.4")
			switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + types.OVNLayer2Switch
			logicalSwitch := newDeleteTestSwitch(switchName, primaryLSP, alternateLSP)

			fakeOVN, controller := startDeleteTestController(primaryNAD,
				libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{logicalSwitch, primaryLSP, alternateLSP}},
				newDeleteTestNode(),
				&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*primaryNAD, *alternateNAD}},
			)
			if annotationState == "valid" {
				controller.bnc.networkManager = (&networkmanager.FakeNetworkManager{
					NADNetworks: map[string]util.NetInfo{deleteTestNADKey: controller.bnc.GetNetInfo()},
				}).Interface()
			}
			persistedPrimaryLSP, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: primaryLSP.Name})
			Expect(err).NotTo(HaveOccurred(), "read the cached port before annotation-independent cleanup")
			cachedUUID := persistedPrimaryLSP.UUID
			if staleCachedUUID {
				cachedUUID = "stale-cache-UUID"
			}
			partialPortInfo := controller.bnc.logicalPortCache.add(deletedPod, switchName, deleteTestNADKey,
				deleteTestNetworkName, cachedUUID, ovntest.MustParseMAC("0a:58:64:80:00:03"),
				ovntest.MustParseIPNets("100.128.0.3/16"))

			Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(), deletedPod, map[string]*lpInfo{
				deleteTestNADKey: partialPortInfo,
			})).To(Succeed(), "delete all cached and discovered ports despite incomplete cached state")
			for _, portName := range []string{primaryLSP.Name, alternateLSP.Name} {
				_, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: portName})
				Expect(errors.Is(err, libovsdbclient.ErrNotFound)).To(BeTrue(), "cleanup must remove each cached or discovered port %s: %v", portName, err)
			}
		},
		Entry("when the OVN pod annotation is missing and the cached UUID is current", "missing", false),
		Entry("when the OVN pod annotation is malformed and the cached UUID is current", "malformed", false),
		Entry("when the OVN pod annotation is missing and the cached UUID is stale", "missing", true),
		Entry("when the OVN pod annotation is malformed and the cached UUID is stale", "malformed", true),
		Entry("when one annotated NAD mapping was removed and its port was never cached", "valid", false),
	)

	It("does not clear replacement cache or policy membership from a stale delete snapshot", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
			types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		ovntest.AnnotateNADWithNetworkID("3", nad)
		currentPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
		currentPod.UID = "new-pod-uid"
		currentPod.Labels = map[string]string{"role": "selected"}
		setSecondaryPodNetwork(currentPod)
		deletedPod := currentPod.DeepCopy()
		deletedPod.UID = "deleted-pod-uid"
		deletedPod.Annotations = map[string]string{types.OvnPodAnnotationName: "not-json"}

		lsp := newDeleteTestPodLSP(deletedPod, deleteTestNADKey, types.Layer2Topology, "0a:58:64:80:00:03 100.128.0.3")
		lsp.UUID = lsp.Name + "-current-UUID"
		lsp.Options = map[string]string{"iface-id-ver": string(currentPod.UID)}
		lspName := lsp.Name
		switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + types.OVNLayer2Switch
		logicalSwitch := newDeleteTestSwitch(switchName, lsp)
		policyPortGroup := &nbdb.PortGroup{UUID: "policy-a-UUID", Name: "policy-a", Ports: []string{lsp.UUID}}

		fakeOVN, controller := startDeleteTestController(nad,
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{logicalSwitch, lsp, policyPortGroup}},
			currentPod,
			newDeleteTestNode(),
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
		)
		currentLSP, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: lspName})
		Expect(err).NotTo(HaveOccurred(), "read the replacement port before policy cleanup")
		controller.bnc.logicalPortCache.add(currentPod, switchName, deleteTestNADKey, deleteTestNetworkName,
			currentLSP.UUID, ovntest.MustParseMAC("0a:58:64:80:00:03"), ovntest.MustParseIPNets("100.128.0.3/16"))

		policyObject := getPortNetworkPolicy("policy-a", currentPod.Namespace, "role", "selected", 80)
		np := NewNetworkPolicy(policyObject)
		np.portGroupName = policyPortGroup.Name
		np.localPodSelector, err = metav1.LabelSelectorAsSelector(&policyObject.Spec.PodSelector)
		Expect(err).NotTo(HaveOccurred(), "parse the replacement pod policy selector")
		np.localPods.Store(lspName, currentLSP.UUID)
		np.localPodPorts.Store(localPolicyPodKey(currentPod), map[string]string{lspName: currentLSP.UUID})
		controller.bnc.networkPolicies.Store(np.getKey(), np)
		controller.bnc.addNetworkPolicyToNamespaceIndex(np)

		Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(), deletedPod, map[string]*lpInfo{
			deleteTestNADKey: {podUID: deletedPod.UID, uuid: "stale-cache-UUID", logicalSwitch: switchName, appliedNetworkName: deleteTestNetworkName},
		})).To(Succeed(), "process the stale delete snapshot without clearing replacement cache or policy membership")

		_, err = libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: lspName})
		Expect(err).NotTo(HaveOccurred(), "preserve the replacement port after deleting the old pod")
		actualPolicyPortGroup, err := libovsdbops.GetPortGroup(fakeOVN.nbClient, &nbdb.PortGroup{Name: policyPortGroup.Name})
		Expect(err).NotTo(HaveOccurred(), "read the replacement pod policy port group")
		Expect(actualPolicyPortGroup.Ports).To(ConsistOf(currentLSP.UUID), "the policy port group must retain only the replacement port")
		cachedPortInfo, err := controller.bnc.logicalPortCache.get(currentPod, deleteTestNADKey)
		Expect(err).NotTo(HaveOccurred(), "retain the replacement port cache entry after deleting the old pod")
		Expect(cachedPortInfo.uuid).To(Equal(currentLSP.UUID), "the port cache must retain the replacement UUID after old-pod cleanup")
		policyPorts, found := np.localPodPorts.Load(localPolicyPodKey(currentPod))
		Expect(found).To(BeTrue(), "old-pod cleanup must retain recorded replacement policy membership")
		Expect(policyPorts).To(Equal(map[string]string{lspName: currentLSP.UUID}), "recorded policy membership must reference the replacement port UUID")
		policyPortUUID, found := np.localPods.Load(lspName)
		Expect(found).To(BeTrue(), "old-pod cleanup must retain the replacement in the policy port index")
		Expect(policyPortUUID).To(Equal(currentLSP.UUID), "the policy port index must reference the replacement UUID")
	})

	DescribeTable("clears stale policy membership for an ineligible same-name replacement",
		func(hostNetwork, unscheduled bool) {
			config.OVNKubernetesFeature.EnableMultiNetwork = true
			nad := ovntest.GenerateNAD(deleteTestNetworkName, deleteTestNADName, deleteTestNADNamespace,
				types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
			ovntest.AnnotateNADWithNetworkID("3", nad)

			deletedPod := ovntest.NewPod(deleteTestNADNamespace, deleteTestPodName, deleteTestNodeName, "100.128.0.3")
			deletedPod.UID = "deleted-pod-uid"
			deletedPod.Labels = map[string]string{"role": "selected"}
			setSecondaryPodNetwork(deletedPod)
			currentPod := deletedPod.DeepCopy()
			currentPod.UID = "new-pod-uid"
			currentPod.Spec.HostNetwork = hostNetwork
			if unscheduled {
				currentPod.Spec.NodeName = ""
			}

			portName := util.GetUserDefinedNetworkLogicalPortName(deletedPod.Namespace, deletedPod.Name, deleteTestNADKey)
			lsp := &nbdb.LogicalSwitchPort{
				UUID:        portName + "-UUID",
				Name:        portName,
				Addresses:   []string{"0a:58:64:80:00:03 100.128.0.3"},
				ExternalIDs: map[string]string{"legacy-unowned-test-port": "true"},
			}
			switchName := util.GetUserDefinedNetworkPrefix(deleteTestNetworkName) + types.OVNLayer2Switch
			logicalSwitch := newDeleteTestSwitch(switchName, lsp)

			fakeOVN, controller := startDeleteTestController(nad,
				libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{logicalSwitch, lsp}},
				currentPod,
				newDeleteTestNode(),
				&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
			)
			persistedLSP, err := libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: portName})
			Expect(err).NotTo(HaveOccurred(), "read the ineligible replacement port before policy cleanup")

			policyObject := getPortNetworkPolicy("ineligible-replacement-policy", currentPod.Namespace, "role", "selected", 80)
			np := NewNetworkPolicy(policyObject)
			np.portGroupName = "ineligible-replacement-policy"
			np.localPodSelector, err = metav1.LabelSelectorAsSelector(&policyObject.Spec.PodSelector)
			Expect(err).NotTo(HaveOccurred(), "parse the ineligible replacement policy selector")
			Expect(controller.bnc.addPolicyToDefaultPortGroups(np, &libovsdbutil.ACLLoggingLevels{})).To(Succeed(), "create the initial default-deny port groups")
			Expect(libovsdbops.CreateOrUpdatePortGroups(fakeOVN.nbClient, &nbdb.PortGroup{Name: np.portGroupName})).To(Succeed(), "create the initial policy port group")
			policyOps, err := libovsdbops.AddPortsToPortGroupOps(fakeOVN.nbClient, nil, np.portGroupName, persistedLSP.UUID)
			Expect(err).NotTo(HaveOccurred(), "build the initial policy port membership operations")
			portMembership := map[string]string{portName: persistedLSP.UUID}
			Expect(controller.bnc.denyPGAddPorts(np, portMembership, policyOps)).To(Succeed(), "install the initial policy and default-deny membership")
			np.setLocalPortsForPod(deletedPod, portMembership)
			controller.bnc.networkPolicies.Store(np.getKey(), np)
			controller.bnc.addNetworkPolicyToNamespaceIndex(np)

			Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(), deletedPod, nil)).To(Succeed(), "remove stale policy membership when the replacement is ineligible for this network")

			Expect(np.getLocalPortsForPod(currentPod)).To(BeEmpty(), "an ineligible replacement must not retain recorded policy membership")
			_, found := np.localPods.Load(portName)
			Expect(found).To(BeFalse(), "an ineligible replacement must not remain in the policy port index")
			for _, pgName := range []string{
				np.portGroupName,
				controller.bnc.defaultDenyPortGroupName(currentPod.Namespace, libovsdbutil.ACLIngress),
				controller.bnc.defaultDenyPortGroupName(currentPod.Namespace, libovsdbutil.ACLEgress),
			} {
				pg, err := libovsdbops.GetPortGroup(fakeOVN.nbClient, &nbdb.PortGroup{Name: pgName})
				Expect(err).NotTo(HaveOccurred(), "read the policy or default-deny port group after cleanup")
				Expect(pg.Ports).To(BeEmpty(), "policy or default-deny port group %s must be empty after cleanup", pgName)
			}
			sharedPGs, found := controller.bnc.sharedNetpolPortGroups.Load(currentPod.Namespace)
			Expect(found).To(BeTrue(), "the shared default-deny groups must remain available after pod cleanup")
			Expect(sharedPGs.ingressPortToPolicies).NotTo(HaveKey(portName), "cleanup must remove stale ingress policy references for an ineligible replacement")
			Expect(sharedPGs.egressPortToPolicies).NotTo(HaveKey(portName), "cleanup must remove stale egress policy references for an ineligible replacement")
			Expect(sharedPGs.ingressPortToAssertedUUID).NotTo(HaveKey(portName), "cleanup must remove the stale ingress UUID for an ineligible replacement")
			Expect(sharedPGs.egressPortToAssertedUUID).NotTo(HaveKey(portName), "cleanup must remove the stale egress UUID for an ineligible replacement")
		},
		Entry("when the replacement uses HostNetwork", true, false),
		Entry("when the replacement is unscheduled", false, true),
	)

	type dhcpTest struct {
		vmName                string
		ips                   []string
		dns                   []string
		expectedDHCPv4Options *nbdb.DHCPOptions
		expectedDHCPv6Options *nbdb.DHCPOptions
	}
	DescribeTable("with layer2 primary UDN when configuring DHCP", func(t dhcpTest) {
		layer2NAD := ovntest.GenerateNAD("bluenet", "rednad", "greenamespace",
			types.Layer2Topology, "100.128.0.0/16", types.NetworkRolePrimary)
		fakeOVN := NewFakeOVN(true, "worker1")
		lsp := &nbdb.LogicalSwitchPort{
			Name: "vm-port",
			UUID: "vm-port-UUID",
		}
		logicalSwitch := &nbdb.LogicalSwitch{
			UUID:  "layer2-switch-UUID",
			Name:  "layer2-switch",
			Ports: []string{lsp.UUID},
		}

		initialDB := libovsdbtest.TestSetup{
			NBData: []libovsdbtest.TestData{
				logicalSwitch,
				lsp,
			},
		}
		fakeOVN.startWithDBSetup(
			initialDB,
			&corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "worker1",
					Annotations: map[string]string{
						"k8s.ovn.org/network-ids": `{"bluenet": "3"}`,
					},
				},
			},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "kube-system",
					Name:      "kube-dns",
				},
				Spec: corev1.ServiceSpec{
					ClusterIPs: t.dns,
				},
			},
		)
		defer fakeOVN.shutdown()

		Expect(fakeOVN.NewUserDefinedNetworkController(layer2NAD)).To(Succeed())
		controller, ok := fakeOVN.userDefinedNetworkControllers["bluenet"]
		Expect(ok).To(BeTrue())
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "foo",
				Name:      "dummy",
				Labels: map[string]string{
					kubevirtv1.AppLabel:                "virt-launcher",
					kubevirtv1.VirtualMachineNameLabel: t.vmName,
				},
				Annotations: map[string]string{
					kubevirtv1.DomainAnnotation: t.vmName,
				},
			},
		}
		ips, err := util.ParseIPNets(t.ips)
		Expect(err).ToNot(HaveOccurred())
		podAnnotation := &util.PodAnnotation{
			IPs: ips,
		}
		Expect(controller.bnc.ensureDHCP(context.Background(), pod, podAnnotation, lsp)).To(Succeed())
		expectedDB := []libovsdbtest.TestData{}

		By("asserting the OVN entities provisioned in the NBDB are the expected ones")
		expectedLSP := lsp.DeepCopy()
		if t.expectedDHCPv4Options != nil {
			t.expectedDHCPv4Options.UUID = "vm1-dhcpv4-UUID"
			expectedLSP.Dhcpv4Options = &t.expectedDHCPv4Options.UUID
			expectedDB = append(expectedDB, t.expectedDHCPv4Options)
		}
		if t.expectedDHCPv6Options != nil {
			t.expectedDHCPv6Options.UUID = "vm1-dhcpv6-UUID"
			expectedLSP.Dhcpv6Options = &t.expectedDHCPv6Options.UUID
			expectedDB = append(expectedDB, t.expectedDHCPv6Options)
		}
		// Refresh logical switch to have the propert ports uuid
		obtainedLogicalSwitches := []*nbdb.LogicalSwitch{}
		Expect(fakeOVN.nbClient.List(context.Background(), &obtainedLogicalSwitches)).To(Succeed())
		expectedDB = append(expectedDB,
			obtainedLogicalSwitches[0],
			expectedLSP,
		)
		Expect(fakeOVN.nbClient).To(libovsdbtest.HaveData(expectedDB))

	},
		Entry("for ipv4 singlestack", dhcpTest{
			vmName: "vm1",
			dns:    []string{"10.96.0.100"},
			ips:    []string{"192.168.100.4/24"},
			expectedDHCPv4Options: &nbdb.DHCPOptions{
				Cidr: "192.168.100.0/24",
				ExternalIDs: map[string]string{
					"k8s.ovn.org/cidr":             "192.168.100.0/24",
					"k8s.ovn.org/id":               "bluenet-network-controller:VirtualMachine:foo/vm1:192.168.100.0/24",
					"k8s.ovn.org/zone":             "local",
					"k8s.ovn.org/owner-controller": "bluenet-network-controller",
					"k8s.ovn.org/owner-type":       "VirtualMachine",
					"k8s.ovn.org/name":             "foo/vm1",
				},
				Options: map[string]string{
					"lease_time": "3500",
					"server_mac": "0a:58:a9:fe:01:01",
					"hostname":   "\"vm1\"",
					"mtu":        "1300",
					"dns_server": "10.96.0.100",
					"server_id":  "169.254.1.1",
				},
			},
		}),
		Entry("for ipv6 singlestack", dhcpTest{
			vmName: "vm1",
			dns:    []string{"2015:100:200::10"},
			ips:    []string{"2010:100:200::2/60"},
			expectedDHCPv6Options: &nbdb.DHCPOptions{
				Cidr: "2010:100:200::/60",
				ExternalIDs: map[string]string{
					"k8s.ovn.org/name":             "foo/vm1",
					"k8s.ovn.org/cidr":             "2010.100.200../60",
					"k8s.ovn.org/id":               "bluenet-network-controller:VirtualMachine:foo/vm1:2010.100.200../60",
					"k8s.ovn.org/zone":             "local",
					"k8s.ovn.org/owner-controller": "bluenet-network-controller",
					"k8s.ovn.org/owner-type":       "VirtualMachine",
				},
				Options: map[string]string{
					"server_id":  "0a:58:6d:6d:c1:50",
					"fqdn":       "\"vm1\"",
					"dns_server": "2015:100:200::10",
				},
			},
		}),
		Entry("for dualstack", dhcpTest{
			vmName: "vm1",
			dns:    []string{"10.96.0.100", "2015:100:200::10"},
			ips:    []string{"192.168.100.4/24", "2010:100:200::2/60"},
			expectedDHCPv4Options: &nbdb.DHCPOptions{
				Cidr: "192.168.100.0/24",
				ExternalIDs: map[string]string{
					"k8s.ovn.org/cidr":             "192.168.100.0/24",
					"k8s.ovn.org/id":               "bluenet-network-controller:VirtualMachine:foo/vm1:192.168.100.0/24",
					"k8s.ovn.org/zone":             "local",
					"k8s.ovn.org/owner-controller": "bluenet-network-controller",
					"k8s.ovn.org/owner-type":       "VirtualMachine",
					"k8s.ovn.org/name":             "foo/vm1",
				},
				Options: map[string]string{
					"lease_time": "3500",
					"server_mac": "0a:58:a9:fe:01:01",
					"hostname":   "\"vm1\"",
					"mtu":        "1300",
					"dns_server": "10.96.0.100",
					"server_id":  "169.254.1.1",
				},
			},
			expectedDHCPv6Options: &nbdb.DHCPOptions{
				Cidr: "2010:100:200::/60",
				ExternalIDs: map[string]string{
					"k8s.ovn.org/name":             "foo/vm1",
					"k8s.ovn.org/cidr":             "2010.100.200../60",
					"k8s.ovn.org/id":               "bluenet-network-controller:VirtualMachine:foo/vm1:2010.100.200../60",
					"k8s.ovn.org/zone":             "local",
					"k8s.ovn.org/owner-controller": "bluenet-network-controller",
					"k8s.ovn.org/owner-type":       "VirtualMachine",
				},
				Options: map[string]string{
					"server_id":  "0a:58:6d:6d:c1:50",
					"fqdn":       "\"vm1\"",
					"dns_server": "2015:100:200::10",
				},
			},
		}),
	)
	Context("enableSourceLSPFailedLiveMigration", func() {
		const (
			vmName        = "test-vm"
			nadKey        = "awips/mgmt"
			localNodeName = "node-local"
		)

		newVirtLauncherPod := func(name, nodeName string, phase corev1.PodPhase, annotations map[string]string) *corev1.Pod {
			if annotations == nil {
				annotations = map[string]string{}
			}
			annotations[kubevirtv1.DomainAnnotation] = vmName
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: "awips",
					Labels: map[string]string{
						kubevirtv1.AppLabel:                "virt-launcher",
						kubevirtv1.VirtualMachineNameLabel: vmName,
					},
					CreationTimestamp: metav1.Time{Time: time.Now()},
					Annotations:       annotations,
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: "kubevirt.io/v1",
						Kind:       "VirtualMachineInstance",
						Name:       vmName,
					}},
				},
				Spec: corev1.PodSpec{
					NodeName: nodeName,
				},
				Status: corev1.PodStatus{
					Phase: phase,
				},
			}
			return pod
		}

		setupControllerWithDBSetup := func(dbSetup *libovsdbtest.TestSetup, pods ...*corev1.Pod) (*BaseUserDefinedNetworkController, *FakeOVN) {
			localnetNAD := ovntest.GenerateNAD("mgmt", "mgmt", "awips",
				types.LocalnetTopology, "", types.NetworkRoleSecondary)

			fakeOVN := NewFakeOVN(false, localNodeName)
			objs := []runtime.Object{}
			for _, p := range pods {
				objs = append(objs, p)
			}
			if dbSetup != nil {
				fakeOVN.startWithDBSetup(*dbSetup, objs...)
			} else {
				fakeOVN.start(objs...)
			}
			DeferCleanup(fakeOVN.shutdown)

			Expect(fakeOVN.NewUserDefinedNetworkController(localnetNAD)).To(Succeed())
			controller, ok := fakeOVN.userDefinedNetworkControllers["mgmt"]
			Expect(ok).To(BeTrue())

			controller.bnc.nodeName = localNodeName

			return controller.bnc, fakeOVN
		}

		setupController := func(pods ...*corev1.Pod) *BaseUserDefinedNetworkController {
			bnc, _ := setupControllerWithDBSetup(nil, pods...)
			return bnc
		}

		It("should skip source LSP re-enable when source pod is on a remote node", func() {
			config.OVNKubernetesFeature.EnableNetworkSegmentation = true
			config.OVNKubernetesFeature.EnableMultiNetwork = true

			sourcePod := newVirtLauncherPod("virt-launcher-"+vmName+"-source", "node-remote", corev1.PodRunning, nil)
			// Target pod is local, failed (completed) — triggers LiveMigrationFailed detection
			targetPod := newVirtLauncherPod("virt-launcher-"+vmName+"-target", localNodeName, corev1.PodFailed, nil)
			// Make target created after source so DiscoverLiveMigrationStatus picks it as target
			targetPod.CreationTimestamp = metav1.Time{Time: sourcePod.CreationTimestamp.Add(time.Second)}

			bnc := setupController(sourcePod, targetPod)

			// Call with empty IPs (IPAM-less localnet) — this would fail without the locality guard
			err := bnc.enableSourceLSPFailedLiveMigration(context.Background(), targetPod, nadKey, "", nil)
			Expect(err).NotTo(HaveOccurred(), "should not error when source pod is on a remote node")
		})

		It("should skip source LSP re-enable when source pod LSP is not local", func() {
			config.OVNKubernetesFeature.EnableNetworkSegmentation = true
			config.OVNKubernetesFeature.EnableMultiNetwork = true

			sourcePod := newVirtLauncherPod("virt-launcher-"+vmName+"-source", "node-remote", corev1.PodRunning, nil)
			targetPod := newVirtLauncherPod("virt-launcher-"+vmName+"-target", localNodeName, corev1.PodSucceeded, nil)
			targetPod.CreationTimestamp = metav1.Time{Time: sourcePod.CreationTimestamp.Add(time.Second)}

			bnc := setupController(sourcePod, targetPod)

			err := bnc.enableSourceLSPFailedLiveMigration(context.Background(), targetPod, nadKey, "", nil)
			Expect(err).NotTo(HaveOccurred(), "should not error when source pod LSP is not local")
		})

		It("should re-enable source LSP when source pod is local and migration failed", func() {
			config.OVNKubernetesFeature.EnableNetworkSegmentation = true
			config.OVNKubernetesFeature.EnableMultiNetwork = true

			sourcePodName := "virt-launcher-" + vmName + "-source"
			sourcePod := newVirtLauncherPod(sourcePodName, localNodeName, corev1.PodRunning, nil)
			targetPod := newVirtLauncherPod("virt-launcher-"+vmName+"-target", localNodeName, corev1.PodFailed, nil)
			targetPod.CreationTimestamp = metav1.Time{Time: sourcePod.CreationTimestamp.Add(time.Second)}

			// Build LSP and switch names matching what the controller will compute:
			//   LSP name: GetUserDefinedNetworkLogicalPortName(namespace, podName, nadKey)
			//   Switch name: GetNetworkScopedSwitchName(OVNLocalnetSwitch)
			sourceLSPName := util.GetUserDefinedNetworkLogicalPortName(sourcePod.Namespace, sourcePodName, nadKey)
			sourceLSP := &nbdb.LogicalSwitchPort{
				UUID:    sourceLSPName + "-UUID",
				Name:    sourceLSPName,
				Enabled: ptr.To(false),
			}
			switchName := util.GetUserDefinedNetworkPrefix("mgmt") + types.OVNLocalnetSwitch
			logicalSwitch := &nbdb.LogicalSwitch{
				UUID:  switchName + "-UUID",
				Name:  switchName,
				Ports: []string{sourceLSP.UUID},
			}

			dbSetup := &libovsdbtest.TestSetup{
				NBData: []libovsdbtest.TestData{
					logicalSwitch,
					sourceLSP,
				},
			}

			bnc, fakeOVN := setupControllerWithDBSetup(dbSetup, sourcePod, targetPod)

			mac := "0a:58:0a:80:00:05"
			ips := []string{"10.128.0.5/24"}
			err := bnc.enableSourceLSPFailedLiveMigration(context.Background(), targetPod, nadKey, mac, ips)
			Expect(err).NotTo(HaveOccurred(), "should re-enable source LSP without error")

			// Verify the LSP was updated: Enabled=true and addresses set
			expectedLSP := &nbdb.LogicalSwitchPort{
				UUID:      sourceLSP.UUID,
				Name:      sourceLSPName,
				Enabled:   ptr.To(true),
				Addresses: []string{mac + " 10.128.0.5"},
			}
			expectedSwitch := logicalSwitch.DeepCopy()
			Expect(fakeOVN.nbClient).To(libovsdbtest.HaveData(expectedSwitch, expectedLSP))
		})
	})

	It("should not fail to sync pods if namespace is gone", func() {
		config.OVNKubernetesFeature.EnableNetworkSegmentation = true
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		fakeOVN := NewFakeOVN(false, "worker1")
		fakeOVN.start(
			&corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "worker1",
					Annotations: map[string]string{
						"k8s.ovn.org/network-ids": `{"other": "3"}`,
					},
				},
			},
		)
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nad)).To(Succeed())
		controller, ok := fakeOVN.userDefinedNetworkControllers["bluenet"]
		Expect(ok).To(BeTrue())
		// inject a real networkManager instead of a fake one, so getActiveNetworkForNamespace will get called
		nadController, err := networkmanager.NewForNode("worker1", nil, fakeOVN.watcher)
		Expect(err).NotTo(HaveOccurred())
		controller.bnc.networkManager = nadController.Interface()

		// simulate that we listed the pod, but namespace was deleted after
		podWithNoNamespace := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "doesnotexist",
				Name:      "dummy",
			},
		}

		var initialPodList []interface{}
		initialPodList = append(initialPodList, podWithNoNamespace)

		err = controller.bnc.syncPodsForUserDefinedNetwork(context.Background(), initialPodList)
		Expect(err).NotTo(HaveOccurred())
	})

	It("should not fail to sync pods if namespace has primary UDN label but NAD not ready", func() {
		config.OVNKubernetesFeature.EnableNetworkSegmentation = true
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		fakeOVN := NewFakeOVN(false, "worker1")
		// Create namespace with primary UDN label but no NAD
		namespace := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-namespace",
				Labels: map[string]string{
					types.RequiredUDNNamespaceLabel: "",
				},
			},
		}
		fakeOVN.start(
			&corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "worker1",
					Annotations: map[string]string{
						"k8s.ovn.org/network-ids": `{"other": "3"}`,
					},
				},
			},
			namespace,
		)
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nad)).To(Succeed())
		controller, ok := fakeOVN.userDefinedNetworkControllers["bluenet"]
		Expect(ok).To(BeTrue())
		// inject a real networkManager so GetActiveNetworkForNamespace will get called
		nadController, err := networkmanager.NewForNode("worker1", nil, fakeOVN.watcher)
		Expect(err).NotTo(HaveOccurred())
		controller.bnc.networkManager = nadController.Interface()

		// Pod in namespace with primary UDN label but no NAD causes InvalidPrimaryNetworkError
		podInLabeledNamespace := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "test-namespace",
				Name:      "test-pod",
			},
			Spec: corev1.PodSpec{NodeName: "worker1"},
		}

		var initialPodList []interface{}
		initialPodList = append(initialPodList, podInLabeledNamespace)

		// Should skip pod without error when GetActiveNetworkForNamespace returns InvalidPrimaryNetworkError
		err = controller.bnc.syncPodsForUserDefinedNetwork(context.Background(), initialPodList)
		Expect(err).NotTo(HaveOccurred())
		expected, err := controller.bnc.PodExpectedOnNetwork(podInLabeledNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(expected).To(BeTrue(), "an unresolved primary network must not tear down retained state")
		_, err = controller.bnc.ReconcilePod(context.Background(), nil, podInLabeledNamespace, nil)
		var configErr *podcontroller.PodConfigurationError
		Expect(errors.As(err, &configErr)).To(BeTrue(), "wait for NAD reconciliation instead of retrying on every network")
		Expect(err).To(MatchError(util.IsInvalidPrimaryNetworkError, "IsInvalidPrimaryNetworkError"))
	})

	It("replays a running local pod when its primary NAD becomes ready", func() {
		config.OVNKubernetesFeature.EnableNetworkSegmentation = true
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		const localNode = "node-local"
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: nad.Namespace, Name: "local-running", UID: "local-running"},
			Spec:       corev1.PodSpec{NodeName: localNode},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
		manager := &networkmanager.FakeNetworkManager{
			PrimaryNetworks: map[string]util.NetInfo{nad.Namespace: nil},
			NADNetworks:     map[string]util.NetInfo{},
		}
		fakeOVN := NewFakeOVN(false, localNode)
		fakeOVN.networkManager = manager
		switchName := util.GetUserDefinedNetworkPrefix("bluenet") + localNode
		fakeOVN.startWithDBSetup(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{
			&nbdb.LogicalSwitch{Name: switchName},
		}}, newNode(localNode, "192.168.126.202/24"), newUDNNamespace(nad.Namespace))
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nad)).To(Succeed())
		bnc := fakeOVN.userDefinedNetworkControllers["bluenet"].bnc
		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName, ovntest.MustParseIPNets("100.128.0.0/16"), nil, nil)).To(Succeed())
		nadKey := util.GetNADName(nad.Namespace, nad.Name)
		addSecondaryPodNetworkAnnotationForNADWithIP(pod, nadKey, "100.128.0.3/16")
		Expect(bnc.reconcile(context.Background(), bnc.GetNetInfo(), func(string) {})).To(Succeed())
		Expect(bnc.WatchPods(context.Background())).To(Succeed())
		_, err := fakeOVN.fakeClient.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Eventually(fakeOVN.fakeRecorder.Events).Should(Receive(ContainSubstring("invalid primary network state")),
			"wait until initial reconciliation rejects the unresolved NAD")

		// The namespace already belongs to NetInfo, so namespace-add replay
		// cannot recover this pod. The new canonical NAD mapping must do it.
		netInfo := util.NewMutableNetInfo(bnc.GetNetInfo())
		manager.Lock()
		manager.PrimaryNetworks[nad.Namespace] = netInfo
		manager.NADNetworks[util.GetNADName(nad.Namespace, nad.Name)] = netInfo
		manager.Unlock()
		Expect(bnc.reconcile(context.Background(), netInfo, func(string) {})).To(Succeed())
		Eventually(func() (string, error) {
			port, err := libovsdbops.GetLogicalSwitchPort(bnc.nbClient, &nbdb.LogicalSwitchPort{Name: bnc.GetLogicalPortName(pod, nadKey)})
			if err != nil {
				return "", err
			}
			return port.Options["iface-id-ver"], nil
		}, 5*time.Second).Should(Equal(string(pod.UID)), "NAD readiness must create the running pod's port")
	})

	It("picks up an already-running remote pod when its namespace newly joins a running primary UDN", func() {
		config.OVNKubernetesFeature.EnableNetworkSegmentation = true
		config.OVNKubernetesFeature.EnableMultiNetwork = true

		const (
			localNode    = "node-local"
			newNamespace = "greenamespace"
		)
		// bluenet is already running, serving a different namespace
		initialNad := ovntest.GenerateNAD("bluenet", "initialnad", "bluenamespace",
			types.Layer3Topology, "100.128.0.0/16", types.NetworkRolePrimary)

		remotePod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: newNamespace, Name: "remote-running", UID: "remote-running"},
			Spec:       corev1.PodSpec{NodeName: "node-remote"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
		namespaceObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: newNamespace}}

		fakeOVN := NewFakeOVN(false, localNode)
		fakeOVN.start(newNode(localNode, "192.168.126.202/24"), namespaceObj, remotePod)
		DeferCleanup(fakeOVN.shutdown)

		Expect(fakeOVN.NewUserDefinedNetworkController(initialNad)).To(Succeed())
		controller, ok := fakeOVN.userDefinedNetworkControllers["bluenet"]
		Expect(ok).To(BeTrue())
		bnc := controller.bnc
		newKey := util.GetNADName(newNamespace, "rednad")
		// Keep the NAD keys stable so only namespace replay can enqueue the pod.
		manager := &networkmanager.FakeNetworkManager{
			PrimaryNetworks: map[string]util.NetInfo{initialNad.Namespace: bnc.GetNetInfo()},
			NADNetworks: map[string]util.NetInfo{
				util.GetNADName(initialNad.Namespace, initialNad.Name): bnc.GetNetInfo(),
				newKey: bnc.GetNetInfo(),
			},
		}
		bnc.networkManager = manager.Interface()
		reconciled := make(chan error, 1)
		bnc.podHandler = &observedUserDefinedPodHandler{BaseUserDefinedNetworkController: bnc, reconciled: reconciled}
		Expect(bnc.reconcile(context.Background(), bnc.GetNetInfo(), func(string) {})).To(Succeed())
		Expect(bnc.WatchPods(context.Background())).To(Succeed())
		Expect(reconciled).NotTo(Receive(), "the pod is outside this network at bootstrap")

		afterInfo := util.NewMutableNetInfo(bnc.GetNetInfo())
		afterInfo.AddNADs(newKey)
		manager.Lock()
		manager.PrimaryNetworks[newNamespace] = afterInfo
		manager.NADNetworks[newKey] = afterInfo
		manager.Unlock()
		Expect(bnc.reconcile(context.Background(), afterInfo, func(string) {})).To(Succeed())
		Eventually(reconciled).Should(Receive(Succeed()), "namespace replay must apply the running remote pod")
	})

	Context("when shouldFilterNamespace does not filter a pod because the namespace is missing from the informer", func() {
		const (
			missingNamespace = "greenamespace"
			podName          = "dummy"
			localNode        = "worker1"
		)

		var (
			bnc     *BaseUserDefinedNetworkController
			fakeOVN *FakeOVN
			pod     *corev1.Pod
		)

		BeforeEach(func() {
			config.OVNKubernetesFeature.EnableNetworkSegmentation = true
			config.OVNKubernetesFeature.EnableMultiNetwork = true
			config.IPv4Mode = true
			pod = &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "dummy-pod-uid",
					Namespace: missingNamespace,
					Name:      podName,
				},
				Spec: corev1.PodSpec{
					NodeName: localNode,
				},
			}
			fakeOVN = NewFakeOVN(false, localNode)
			fakeOVN.start(
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: localNode,
						Annotations: map[string]string{
							"k8s.ovn.org/network-ids": `{"bluenet": "3"}`,
							util.OvnNodeChassisID:     chassisIDForNode(localNode),
						},
					},
				},
				pod,
			)
			DeferCleanup(fakeOVN.shutdown)
			Expect(fakeOVN.NewUserDefinedNetworkController(nad)).To(Succeed())
			controller, ok := fakeOVN.userDefinedNetworkControllers["bluenet"]
			Expect(ok).To(BeTrue())
			bnc = controller.bnc
			Expect(bnc.shouldFilterNamespace(missingNamespace)).To(BeFalse())
		})

		DescribeTable("initializes and cleans up a namespace when its UDN pod arrives first", func(namespaceReadyDuringRetry bool) {
			config.OVNKubernetesFeature.EnableEgressFirewall = true
			_, err := bnc.ensurePodForUserDefinedNetwork(context.Background(), pod, true)
			Expect(err).To(MatchError(ContainSubstring("failed to get primary network namespace NAD")))
			Expect(err).To(MatchError(apierrors.IsNotFound, "IsNotFound"))

			namespace, err := fakeOVN.fakeClient.KubeClient.CoreV1().Namespaces().Create(
				context.Background(),
				newUDNNamespace(missingNamespace),
				metav1.CreateOptions{},
			)
			Expect(err).NotTo(HaveOccurred())
			nadToCreate := nad.DeepCopy()
			ovntest.AnnotateNADWithNetworkID("3", nadToCreate)
			_, err = fakeOVN.fakeClient.NetworkAttchDefClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(nadToCreate.Namespace).Create(
				context.Background(), nadToCreate, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())

			nadKey := util.GetNADName(nad.Namespace, nad.Name)
			nodeSubnet := ovntest.MustParseIPNet("100.128.0.0/24")
			switchName := bnc.GetNetworkScopedSwitchName(localNode)
			Expect(bnc.lsManager.AddOrUpdateSwitch(switchName, []*net.IPNet{nodeSubnet}, nil, nil)).To(Succeed())
			Expect(libovsdbops.CreateOrUpdateLogicalSwitch(fakeOVN.nbClient, &nbdb.LogicalSwitch{Name: switchName})).To(Succeed())

			Eventually(func() (string, error) {
				return bnc.networkManager.GetPrimaryNADForNamespace(missingNamespace)
			}).WithTimeout(5 * time.Second).Should(Equal(nadKey))
			pgName := bnc.getNamespacePortGroupName(missingNamespace)
			Expect(bnc.namespaces).NotTo(HaveKey(missingNamespace), "pod setup must not initialize namespace state")
			lspName := util.GetUserDefinedNetworkLogicalPortName(pod.Namespace, pod.Name, nadKey)
			initializeNamespace := func() {
				Expect(bnc.AddNamespaceForUserDefinedNetwork(context.Background(), namespace)).To(Succeed())
				Eventually(func() error {
					_, err := libovsdbops.GetPortGroup(fakeOVN.nbClient, &nbdb.PortGroup{Name: pgName})
					return err
				}).WithTimeout(5 * time.Second).Should(Succeed())
			}
			if namespaceReadyDuringRetry {
				// Run the namespace handler only after the pod's first lookup has
				// observed the missing group. The same pod setup call must recover.
				bnc.nbClient = &namespacePortGroupLookupClient{
					Client: fakeOVN.nbClient, afterFirstLookup: initializeNamespace,
				}
			} else {
				_, err := bnc.ensurePodForUserDefinedNetwork(context.Background(), pod, true)
				Expect(err).To(MatchError(ContainSubstring("failed to add pod port")))
				_, err = libovsdbops.GetPortGroup(fakeOVN.nbClient, &nbdb.PortGroup{Name: pgName})
				Expect(err).To(MatchError(libovsdbclient.ErrNotFound))
				Expect(bnc.namespaces).NotTo(HaveKey(missingNamespace))
				_, err = libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: lspName})
				Expect(err).To(MatchError(libovsdbclient.ErrNotFound), "failed membership must not commit the pod port")
				Eventually(func() bool {
					currentPod, err := fakeOVN.watcher.GetPod(pod.Namespace, pod.Name)
					if err != nil {
						return false
					}
					annotation, err := util.UnmarshalPodAnnotation(currentPod.Annotations, nadKey)
					return err == nil && util.IsValidPodAnnotation(annotation)
				}).WithTimeout(5 * time.Second).Should(BeTrue())
				initializeNamespace()
			}

			_, err = bnc.ensurePodForUserDefinedNetwork(context.Background(), pod, true)
			Expect(err).NotTo(HaveOccurred())
			bnc.nbClient = fakeOVN.nbClient
			nsInfo, unlock := bnc.getNamespaceLocked(missingNamespace, true)
			Expect(nsInfo).NotTo(BeNil())
			initializedPGName := nsInfo.portGroupName
			unlock()
			Expect(initializedPGName).To(Equal(pgName))

			updatedPod, err := fakeOVN.fakeClient.KubeClient.CoreV1().Pods(pod.Namespace).Get(
				context.Background(), pod.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			podAnnotation, err := util.UnmarshalPodAnnotation(updatedPod.Annotations, nadKey)
			Expect(err).NotTo(HaveOccurred())
			Expect(podAnnotation.IPs).To(HaveLen(1))
			Expect(nodeSubnet.Contains(podAnnotation.IPs[0].IP)).To(BeTrue())
			Expect(podAnnotation.MAC).NotTo(BeEmpty())
			Expect(podAnnotation.Role).To(Equal(types.NetworkRolePrimary))

			lsps, err := libovsdbops.FindLogicalSwitchPortWithPredicate(fakeOVN.nbClient, func(p *nbdb.LogicalSwitchPort) bool {
				return p.Name == lspName
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(lsps).To(HaveLen(1))
			Expect(lsps[0].Addresses).To(ConsistOf(fmt.Sprintf("%s %s", podAnnotation.MAC, podAnnotation.IPs[0].IP)))
			Eventually(func() (*nbdb.PortGroup, error) {
				return libovsdbops.GetPortGroup(fakeOVN.nbClient, &nbdb.PortGroup{Name: pgName})
			}).WithTimeout(5 * time.Second).Should(HaveField("Ports", ConsistOf(lsps[0].UUID)))

			By("letting namespace teardown remove the group before pod cleanup")
			Expect(bnc.deleteNamespaceForUserDefinedNetwork(namespace)).To(Succeed())
			Expect(bnc.namespaces).NotTo(HaveKey(missingNamespace))
			Eventually(func() error {
				_, err := libovsdbops.GetPortGroup(fakeOVN.nbClient, &nbdb.PortGroup{Name: pgName})
				return err
			}).WithTimeout(5 * time.Second).Should(MatchError(libovsdbclient.ErrNotFound))
			Expect(bnc.removePodForUserDefinedNetwork(context.Background(), updatedPod, nil)).To(Succeed())
			Eventually(fakeOVN.nbClient).WithTimeout(5 * time.Second).Should(libovsdbtest.HaveDataIgnoringUUIDs(
				&nbdb.LogicalSwitch{Name: switchName},
			))
		},
			Entry("namespace becomes ready within the local retry", true),
			Entry("missing namespace handler falls back to a later pod retry", false),
		)

		It("removePod deletes this network's logical port while the namespace is missing", func() {
			nadKey := util.GetNADName(nad.Namespace, nad.Name)
			bnc.networkManager = &nadKeyNameOverlay{
				Interface:    bnc.networkManager,
				nadToNetwork: map[string]string{nadKey: bnc.GetNetworkName()},
			}

			annotations, err := util.MarshalPodAnnotation(nil, &util.PodAnnotation{
				MAC:  net.HardwareAddr{0x0a, 0x58, 0x0a, 0x80, 0x00, 0x05},
				IPs:  ovntest.MustParseIPNets("100.128.0.5/24"),
				Role: types.NetworkRolePrimary,
			}, nadKey)
			Expect(err).NotTo(HaveOccurred())
			pod.Annotations = annotations

			switchName := bnc.GetNetworkScopedSwitchName(localNode)
			lspName := util.GetUserDefinedNetworkLogicalPortName(pod.Namespace, pod.Name, nadKey)
			ls := &nbdb.LogicalSwitch{Name: switchName}
			lsp := &nbdb.LogicalSwitchPort{Name: lspName}
			Expect(libovsdbops.CreateOrUpdateLogicalSwitch(fakeOVN.nbClient, ls)).To(Succeed())
			Expect(libovsdbops.CreateOrUpdateLogicalSwitchPortsOnSwitch(fakeOVN.nbClient, ls, lsp)).To(Succeed())

			lsps, err := libovsdbops.FindLogicalSwitchPortWithPredicate(fakeOVN.nbClient, func(p *nbdb.LogicalSwitchPort) bool {
				return p.Name == lspName
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(lsps).To(HaveLen(1))
			Expect(lsps[0]).To(Equal(lsp))

			Expect(bnc.removePodForUserDefinedNetwork(context.Background(), pod, map[string]*lpInfo{
				nadKey: {
					name:          lspName,
					uuid:          lsp.UUID,
					logicalSwitch: switchName,
				},
			})).To(Succeed())
			lsps, err = libovsdbops.FindLogicalSwitchPortWithPredicate(fakeOVN.nbClient, func(p *nbdb.LogicalSwitchPort) bool {
				return p.Name == lspName
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(lsps).To(BeEmpty())
		})
	})

	It("removes a cached pod port after its NAD mapping is deleted", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		layer2NAD := ovntest.GenerateNAD("bluenet", "rednad", "greenamespace",
			types.Layer2Topology, "100.128.0.0/16", types.NetworkRoleSecondary)
		netInfo, err := util.ParseNADInfo(layer2NAD)
		Expect(err).NotTo(HaveOccurred())

		const (
			nodeName      = "worker1"
			podName       = "pod1"
			nadKey        = "greenamespace/rednad"
			foreignNADKey = "greenamespace/orangenad"
			foreignSwitch = "orangenet_ovn-layer2-switch"
		)
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "greenamespace",
				Name:      podName,
			},
			Spec: corev1.PodSpec{NodeName: nodeName},
		}
		podIPs, err := util.ParseIPNets([]string{"100.128.0.2/16"})
		Expect(err).NotTo(HaveOccurred())
		podMAC, err := net.ParseMAC("0a:58:64:80:00:02")
		Expect(err).NotTo(HaveOccurred())
		pod.Annotations, err = util.MarshalPodAnnotation(pod.Annotations,
			&util.PodAnnotation{IPs: podIPs, MAC: podMAC}, nadKey)
		Expect(err).NotTo(HaveOccurred())
		pod.Annotations, err = util.MarshalPodAnnotation(pod.Annotations,
			&util.PodAnnotation{IPs: podIPs, MAC: podMAC}, foreignNADKey)
		Expect(err).NotTo(HaveOccurred())

		switchName := netInfo.GetNetworkScopedSwitchName(types.OVNLayer2Switch)
		lspName := util.GetUserDefinedNetworkLogicalPortName(
			pod.Namespace, pod.Name, nadKey)
		foreignLSPName := util.GetUserDefinedNetworkLogicalPortName(
			pod.Namespace, pod.Name, foreignNADKey)
		lsp := &nbdb.LogicalSwitchPort{UUID: lspName + "-UUID", Name: lspName}
		foreignLSP := &nbdb.LogicalSwitchPort{
			UUID: foreignLSPName + "-UUID",
			Name: foreignLSPName,
		}
		logicalSwitch := &nbdb.LogicalSwitch{
			UUID:  switchName + "-UUID",
			Name:  switchName,
			Ports: []string{lsp.UUID},
		}
		foreignLogicalSwitch := &nbdb.LogicalSwitch{
			UUID:  foreignSwitch + "-UUID",
			Name:  foreignSwitch,
			Ports: []string{foreignLSP.UUID},
		}

		fakeOVN := NewFakeOVN(false, nodeName)
		fakeOVN.startWithDBSetup(libovsdbtest.TestSetup{
			NBData: []libovsdbtest.TestData{
				logicalSwitch,
				lsp,
				foreignLogicalSwitch,
				foreignLSP,
			},
		}, pod)
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(layer2NAD)).To(Succeed())
		controller, ok := fakeOVN.userDefinedNetworkControllers["bluenet"]
		Expect(ok).To(BeTrue())
		controller.bnc.networkManager = (&networkmanager.FakeNetworkManager{
			PrimaryNetworks: map[string]util.NetInfo{},
			NADNetworks:     map[string]util.NetInfo{},
		}).Interface()

		lsp, err = libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: lspName})
		Expect(err).NotTo(HaveOccurred())
		foreignLSP, err = libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: foreignLSPName})
		Expect(err).NotTo(HaveOccurred())
		foreignLogicalSwitch.Ports = []string{foreignLSP.UUID}
		fakeOVN.portCache.add(
			pod, switchName, nadKey, netInfo.GetNetworkName(), lsp.UUID, podMAC, podIPs)
		fakeOVN.portCache.add(
			pod, foreignSwitch, foreignNADKey, "orangenet", foreignLSP.UUID, podMAC, podIPs)
		portInfoMap := controller.bnc.getPortInfoForUserDefinedNetwork(pod)
		Expect(portInfoMap).To(HaveKey(nadKey), "cleanup discovery must include the attachment owned by this network")
		Expect(portInfoMap).NotTo(HaveKey(foreignNADKey), "cleanup discovery must exclude attachments owned by another network")
		Expect(controller.bnc.removePodForUserDefinedNetwork(context.Background(),
			pod, portInfoMap)).To(Succeed(), "delete the cached port after its NAD mapping is removed while preserving the other network port")

		expectedSwitch := logicalSwitch.DeepCopy()
		expectedSwitch.Ports = nil
		Expect(fakeOVN.nbClient).To(libovsdbtest.HaveData(
			expectedSwitch,
			foreignLogicalSwitch,
			foreignLSP,
		))
	})

	It("processes a primary UDN pod delete while its namespace exists after the NAD mapping is deleted", func() {
		config.OVNKubernetesFeature.EnableMultiNetwork = true
		config.OVNKubernetesFeature.EnableNetworkSegmentation = true
		layer2NAD := ovntest.GenerateNAD("bluenet", "rednad", "greenamespace",
			types.Layer2Topology, "100.128.0.0/16", types.NetworkRolePrimary)
		netInfo, err := util.ParseNADInfo(layer2NAD)
		Expect(err).NotTo(HaveOccurred())

		const (
			nodeName = "worker1"
			podName  = "pod1"
			nadKey   = "greenamespace/rednad"
		)
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "greenamespace",
				Name:      podName,
			},
			Spec: corev1.PodSpec{NodeName: nodeName},
		}
		podIPs, err := util.ParseIPNets([]string{"100.128.0.2/16"})
		Expect(err).NotTo(HaveOccurred())
		podMAC, err := net.ParseMAC("0a:58:64:80:00:02")
		Expect(err).NotTo(HaveOccurred())
		pod.Annotations, err = util.MarshalPodAnnotation(pod.Annotations,
			&util.PodAnnotation{IPs: podIPs, MAC: podMAC}, nadKey)
		Expect(err).NotTo(HaveOccurred())

		switchName := netInfo.GetNetworkScopedSwitchName(types.OVNLayer2Switch)
		logicalSwitch := &nbdb.LogicalSwitch{
			UUID: switchName + "-UUID",
			Name: switchName,
		}
		lspName := util.GetUserDefinedNetworkLogicalPortName(
			pod.Namespace, pod.Name, nadKey)
		lsp := &nbdb.LogicalSwitchPort{UUID: lspName + "-UUID", Name: lspName}

		fakeOVN := NewFakeOVN(false, nodeName)
		fakeOVN.startWithDBSetup(libovsdbtest.TestSetup{
			NBData: []libovsdbtest.TestData{logicalSwitch},
		})
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(layer2NAD)).To(Succeed())
		controller, ok := fakeOVN.userDefinedNetworkControllers["bluenet"]
		Expect(ok).To(BeTrue())
		fakeNetworkManager := &networkmanager.FakeNetworkManager{
			PrimaryNetworks: map[string]util.NetInfo{pod.Namespace: netInfo},
			NADNetworks:     map[string]util.NetInfo{},
		}
		controller.bnc.networkManager = fakeNetworkManager.Interface()
		Expect(controller.bnc.WatchPods(context.Background())).To(Succeed())

		_, err = fakeOVN.fakeClient.KubeClient.CoreV1().Pods(pod.Namespace).
			Create(context.Background(), pod, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() error {
			_, err := fakeOVN.watcher.GetPod(pod.Namespace, pod.Name)
			return err
		}).Should(Succeed())

		Expect(libovsdbops.CreateOrUpdateLogicalSwitchPortsOnSwitch(
			fakeOVN.nbClient, &nbdb.LogicalSwitch{Name: switchName}, lsp)).To(Succeed(), "create the old pod port before testing invalid replacement configuration")
		lsp, err = libovsdbops.GetLogicalSwitchPort(fakeOVN.nbClient, &nbdb.LogicalSwitchPort{Name: lspName})
		Expect(err).NotTo(HaveOccurred())
		fakeOVN.portCache.add(pod, switchName, nadKey, netInfo.GetNetworkName(), lsp.UUID, podMAC, podIPs)
		_, err = fakeNetworkManager.GetPrimaryNADForNamespace(pod.Namespace)
		Expect(err).To(MatchError(util.IsInvalidPrimaryNetworkError, "IsInvalidPrimaryNetworkError"))
		Expect(controller.bnc.FilterOutResource(factory.PodType, pod)).To(BeTrue())
		_, err = controller.bnc.ReconcilePod(context.Background(), pod, pod, controller.bnc.GetPodState(pod))
		var configErr *podcontroller.PodConfigurationError
		Expect(errors.As(err, &configErr)).To(BeTrue())
		_, err = fakeOVN.portCache.get(pod, nadKey)
		Expect(err).NotTo(HaveOccurred(), "missing NAD must retain the port for cleanup")
		expectedSwitch := logicalSwitch.DeepCopy()
		expectedSwitch.Ports = []string{lsp.UUID}
		Eventually(fakeOVN.nbClient).Should(libovsdbtest.HaveData(expectedSwitch, lsp))

		Expect(fakeOVN.fakeClient.KubeClient.CoreV1().Pods(pod.Namespace).
			Delete(context.Background(), pod.Name, metav1.DeleteOptions{})).To(Succeed())
		Eventually(fakeOVN.nbClient).Should(libovsdbtest.HaveData(logicalSwitch))
	})

})

func TestAdvertisedSharedGatewaySNATUsesLiveAllowedExtIPSets(t *gotesting.T) {
	for _, outboundSNAT := range []string{types.NoOverlaySNATDisabled, types.NoOverlaySNATEnabled} {
		t.Run(outboundSNAT, func(t *gotesting.T) {
			bsnc, asf, localPodSubnets := newAdvertisedSNATTestController(t, outboundSNAT, config.GatewayModeShared)
			seedAdvertisedSNATAddressSets(t, asf)

			expectAdvertisedSNATUsesLiveAllowedExtIPs(t, bsnc, asf, localPodSubnets)
		})
	}
}

func TestAdvertisedSharedGatewaySNATFailsWithoutAllowedExtIPsForFamily(t *gotesting.T) {
	bsnc, asf, localPodSubnets := newAdvertisedSNATTestController(t, types.NoOverlaySNATDisabled, config.GatewayModeShared)
	config.IPv6Mode = false
	seedAdvertisedSNATAddressSets(t, asf)

	g := NewWithT(t)
	_, err := bsnc.buildUDNEgressSNAT(localPodSubnets, "rtos-bluenet-worker1", true)
	g.Expect(err).To(MatchError(ContainSubstring(
		"failed to build allowed_ext_ips SNAT for advertised network bluenet, subnet ae70::/64: no address set UUID for IPv6",
	)))
}

func TestAdvertisedLocalGatewaySNATUsesDestinationMatch(t *gotesting.T) {
	bsnc, asf, localPodSubnets := newAdvertisedSNATTestController(t, types.NoOverlaySNATDisabled, config.GatewayModeLocal)
	seedAdvertisedSNATAddressSets(t, asf)

	expectAdvertisedSNATUsesDestinationMatch(t, bsnc, asf, localPodSubnets)
}

func newAdvertisedSNATTestController(
	t *gotesting.T,
	outboundSNAT string,
	gatewayMode config.GatewayMode,
) (*BaseUserDefinedNetworkController, *addressset.FakeAddressSetFactory, []*net.IPNet) {
	t.Helper()
	return newAdvertisedSNATTestControllerForTopology(
		t,
		types.Layer3Topology,
		"100.128.0.0/16/24,ae70::/60/64",
		outboundSNAT,
		gatewayMode,
		ovntest.MustParseIPNets("100.128.0.0/24", "ae70::/64"),
	)
}

func newAdvertisedSNATTestControllerForTopology(
	t *gotesting.T,
	topology string,
	cidrs string,
	outboundSNAT string,
	gatewayMode config.GatewayMode,
	localPodSubnets []*net.IPNet,
) (*BaseUserDefinedNetworkController, *addressset.FakeAddressSetFactory, []*net.IPNet) {
	t.Helper()
	RegisterTestingT(t)
	if err := config.PrepareTestConfig(); err != nil {
		t.Fatalf("failed to prepare test config: %v", err)
	}
	t.Cleanup(func() {
		_ = config.PrepareTestConfig()
	})
	config.IPv4Mode = true
	config.IPv6Mode = true
	config.Gateway.Mode = gatewayMode
	config.Gateway.V4MasqueradeSubnet = "169.254.0.0/16"
	config.Gateway.V6MasqueradeSubnet = "fd69::/112"

	const (
		networkName = "bluenet"
		nadName     = "rednad"
		namespace   = "greenamespace"
	)
	nad := ovntest.GenerateNADWithConfig(nadName, namespace, fmt.Sprintf(`
{
        "cniVersion": "1.1.0",
        "name": %q,
        "type": "ovn-k8s-cni-overlay",
        "topology": %q,
        "subnets": %q,
        "mtu": 1300,
        "netAttachDefName": %q,
        "role": %q,
        "transport": %q,
        "outboundSNAT": %q
}
`,
		networkName,
		topology,
		cidrs,
		fmt.Sprintf("%s/%s", namespace, nadName),
		types.NetworkRolePrimary,
		types.NetworkTransportNoOverlay,
		outboundSNAT,
	))
	ovntest.AnnotateNADWithNetworkID("3", nad)
	netInfo, err := util.ParseNADInfo(nad)
	if err != nil {
		t.Fatalf("failed to parse NAD: %v", err)
	}

	controllerName := getNetworkControllerName(netInfo.GetNetworkName())
	asf := addressset.NewFakeAddressSetFactory(controllerName)
	node := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "worker1",
			Annotations: map[string]string{
				util.OVNNodeHostCIDRs: `["192.168.126.11/24","fd00::11/64"]`,
			},
		},
	}
	clientSet := util.GetOVNClientset(&corev1.NodeList{Items: []corev1.Node{node}}).GetOVNKubeControllerClientset()
	watchFactory, err := factory.NewOVNKubeControllerWatchFactory(clientSet, "test-node")
	if err != nil {
		t.Fatalf("failed to create watch factory: %v", err)
	}
	if err := watchFactory.Start(); err != nil {
		t.Fatalf("failed to start watch factory: %v", err)
	}
	t.Cleanup(watchFactory.Shutdown)

	nbClient, _, libovsdbCleanup, err := libovsdbtest.NewNBSBTestHarness(libovsdbtest.TestSetup{})
	if err != nil {
		t.Fatalf("failed to create libovsdb test harness: %v", err)
	}
	t.Cleanup(libovsdbCleanup.Cleanup)
	addressSetManager := addresssetmanager.NewAddressSetManager(
		watchFactory.PodCoreInformer(),
		watchFactory.NamespaceInformer(),
		watchFactory.NodeCoreInformer(),
		nbClient,
		networkmanager.Default().Interface().GetNetworkNameForNADKey,
	)
	return &BaseUserDefinedNetworkController{
			BaseNetworkController: BaseNetworkController{
				controllerName:      controllerName,
				ReconcilableNetInfo: util.NewReconcilableNetInfo(netInfo),
				addressSetFactory:   asf,
				addressSetManager:   addressSetManager,
			},
		},
		asf,
		localPodSubnets
}

func seedAdvertisedSNATAddressSets(t *gotesting.T, asf addressset.AddressSetFactory) {
	t.Helper()
	nodeIPsASIDs := getClusterNodeIPsAddrSetDbIDsForTest()
	if _, err := asf.NewAddressSet(nodeIPsASIDs, []string{"192.168.126.11", "fd00::11"}); err != nil {
		t.Fatalf("failed to create node IP address set: %v", err)
	}

	svcIPsASIDs := udnenabledsvc.GetAddressSetDBIDs()
	if _, err := asf.NewAddressSet(svcIPsASIDs, []string{"10.96.0.10", "fd02::10"}); err != nil {
		t.Fatalf("failed to create UDN-enabled service address set: %v", err)
	}
}

func expectAdvertisedSNATUsesLiveAllowedExtIPs(
	t *gotesting.T,
	bsnc *BaseUserDefinedNetworkController,
	asf addressset.AddressSetFactory,
	localPodSubnets []*net.IPNet,
) {
	t.Helper()
	g := NewWithT(t)

	snats, err := bsnc.buildUDNEgressSNAT(localPodSubnets, "rtos-bluenet-worker1", true)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(snats).To(HaveLen(4))

	nodeIPsAS, err := asf.GetAddressSet(getClusterNodeIPsAddrSetDbIDsForTest())
	g.Expect(err).NotTo(HaveOccurred())
	nodeIPv4ASUUID, nodeIPv6ASUUID := nodeIPsAS.GetASUUID()
	svcIPsAS, err := asf.GetAddressSet(udnenabledsvc.GetAddressSetDBIDs())
	g.Expect(err).NotTo(HaveOccurred())
	svcIPv4ASUUID, svcIPv6ASUUID := svcIPsAS.GetASUUID()

	actualAllowedExtIPsByLogicalIP := map[string][]string{}
	for _, snat := range snats {
		g.Expect(snat.Match).To(Equal(""))
		g.Expect(snat.AllowedExtIPs).NotTo(BeNil())
		g.Expect(snat.ExemptedExtIPs).To(BeNil())
		actualAllowedExtIPsByLogicalIP[snat.LogicalIP] = append(
			actualAllowedExtIPsByLogicalIP[snat.LogicalIP],
			*snat.AllowedExtIPs,
		)
	}
	g.Expect(actualAllowedExtIPsByLogicalIP["100.128.0.0/24"]).To(ConsistOf(nodeIPv4ASUUID, svcIPv4ASUUID))
	g.Expect(actualAllowedExtIPsByLogicalIP["ae70::/64"]).To(ConsistOf(nodeIPv6ASUUID, svcIPv6ASUUID))
}

func expectAdvertisedSNATUsesDestinationMatch(
	t *gotesting.T,
	bsnc *BaseUserDefinedNetworkController,
	asf addressset.AddressSetFactory,
	localPodSubnets []*net.IPNet,
) {
	t.Helper()
	g := NewWithT(t)

	snats, err := bsnc.buildUDNEgressSNAT(localPodSubnets, "rtos-bluenet-worker1", true)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(snats).To(HaveLen(2))

	nodeIPsAS, err := asf.GetAddressSet(getClusterNodeIPsAddrSetDbIDsForTest())
	g.Expect(err).NotTo(HaveOccurred())
	svcIPsAS, err := asf.GetAddressSet(udnenabledsvc.GetAddressSetDBIDs())
	g.Expect(err).NotTo(HaveOccurred())

	dstMac := util.IPAddrToHWAddr(bsnc.GetNodeManagementIP(localPodSubnets[0]).IP)
	dstMacMatch := getMasqueradeManagementIPSNATMatch(dstMac.String())
	v4Match := getClusterNodesDestinationBasedSNATMatch(utilnet.IPv4, nodeIPsAS, svcIPsAS)
	v6Match := getClusterNodesDestinationBasedSNATMatch(utilnet.IPv6, nodeIPsAS, svcIPsAS)

	g.Expect(snats[0].Match).To(Equal(fmt.Sprintf("%s && %s", dstMacMatch, v4Match)))
	g.Expect(snats[0].AllowedExtIPs).To(BeNil())
	g.Expect(snats[0].ExemptedExtIPs).To(BeNil())

	g.Expect(snats[1].Match).To(Equal(fmt.Sprintf("%s && %s", dstMacMatch, v6Match)))
	g.Expect(snats[1].AllowedExtIPs).To(BeNil())
	g.Expect(snats[1].ExemptedExtIPs).To(BeNil())
}

var _ = Describe("dhcpPodNetworkOutOfSync", func() {
	newController := func(ipamType string) *BaseUserDefinedNetworkController {
		netconf := &ovncnitypes.NetConf{
			NetConf: cnitypes.NetConf{
				Name: "localnet-net",
				Type: "ovn-k8s-cni-overlay",
				IPAM: cnitypes.IPAM{Type: ipamType},
			},
			NADName:  "foo-ns/localnet-nad",
			Topology: types.LocalnetTopology,
		}
		netInfo, err := util.NewNetInfo(netconf)
		Expect(err).NotTo(HaveOccurred())
		return &BaseUserDefinedNetworkController{
			BaseNetworkController: BaseNetworkController{
				ReconcilableNetInfo: util.NewReconcilableNetInfo(netInfo),
			},
		}
	}

	type podNetworks map[string]*util.PodAnnotation

	podWithNetworks := func(networks podNetworks) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bar-pod",
				Namespace: "foo-ns",
			},
		}
		for nadKey, entry := range networks {
			var err error
			pod.Annotations, err = util.MarshalPodAnnotation(pod.Annotations, entry, nadKey)
			Expect(err).NotTo(HaveOccurred())
		}
		return pod
	}

	const nadKey = "foo-ns/localnet-nad"
	var (
		// this network's entry as the CNI first writes it, before the DHCP
		// exchange, and after patching the learned lease into it
		dhcpMACOnly = &util.PodAnnotation{
			MAC:      ovntest.MustParseMAC("0a:58:fd:98:00:01"),
			Role:     types.NetworkRoleSecondary,
			IPAMMode: types.IPAMTypeDHCP,
		}
		dhcpLeased = &util.PodAnnotation{
			IPs:      ovntest.MustParseIPNets("10.1.192.102/24"),
			MAC:      ovntest.MustParseMAC("0a:58:fd:98:00:01"),
			Gateways: ovntest.MustParseIPs("10.1.192.1"),
			Role:     types.NetworkRoleSecondary,
			IPAMMode: types.IPAMTypeDHCP,
		}
	)

	dhcpPodNetworkOutOfSync := func(ipamType string, desiredNetworks podNetworks, applied *util.PodAnnotation) bool {
		bsnc := newController(ipamType)
		portInfo := &lpInfo{}
		if applied != nil {
			portInfo.mac = applied.MAC
			portInfo.ips = applied.IPs
		}
		return bsnc.dhcpPodNetworkOutOfSync(podWithNetworks(desiredNetworks), nadKey, portInfo)
	}

	DescribeTable("re-triggers port processing when desired DHCP state differs from applied state",
		func(ipamType string, desiredNetworks podNetworks, applied *util.PodAnnotation) {
			Expect(dhcpPodNetworkOutOfSync(ipamType, desiredNetworks, applied)).To(BeTrue(), "changed DHCP addresses must trigger port reconciliation")
		},
		Entry("when the annotation gains the DHCP-learned IPs",
			types.IPAMTypeDHCP, podNetworks{nadKey: dhcpLeased}, dhcpMACOnly),
		// the CNI clears the stale lease at the start of a repeat ADD so the
		// port security is relaxed to MAC-only for the new DHCP exchange
		Entry("when the CNI clears the previous lease on a repeat ADD",
			types.IPAMTypeDHCP, podNetworks{nadKey: dhcpMACOnly}, dhcpLeased),
		Entry("when the applied cache has no addresses",
			types.IPAMTypeDHCP, podNetworks{nadKey: dhcpLeased}, nil),
	)

	DescribeTable("does not re-trigger port processing",
		func(ipamType string, desiredNetworks podNetworks, applied *util.PodAnnotation) {
			Expect(dhcpPodNetworkOutOfSync(ipamType, desiredNetworks, applied)).To(BeFalse(), "unchanged or inapplicable DHCP state must not trigger port reconciliation")
		},
		Entry("when desired and applied state match",
			types.IPAMTypeDHCP, podNetworks{nadKey: dhcpLeased}, dhcpLeased),
		Entry("on non-DHCP networks",
			"", podNetworks{nadKey: dhcpLeased}, dhcpMACOnly),
		// nothing legitimately removes a DHCP entry from a live pod, and
		// reprocessing the port without its annotation would only churn
		Entry("when this network's entry is removed",
			types.IPAMTypeDHCP, podNetworks{}, dhcpLeased),
	)
})

var _ = Describe("localnet DHCP IPAM pod lifecycle", func() {
	const (
		namespaceName = "foo-ns"
		nadName       = "localnet-nad"
		networkName   = "localnet-net"
		nodeName      = "node1"
		chassisID     = "chassis-node1"
		podName       = "bar-pod"
		nadKey        = namespaceName + "/" + nadName
		podMAC        = "0a:58:fd:98:00:01"
		podIP         = "10.1.192.102"

		macOnlyAnnotation = `{"foo-ns/localnet-nad":{"mac_address":"0a:58:fd:98:00:01","role":"secondary","ipam_mode":"dhcp"}}`
		leasedAnnotation  = `{"foo-ns/localnet-nad":{"ip_addresses":["10.1.192.102/24"],"mac_address":"0a:58:fd:98:00:01","gateway_ips":["10.1.192.1"],"role":"secondary","ipam_mode":"dhcp"}}`
	)

	BeforeEach(func() {
		Expect(config.PrepareTestConfig()).To(Succeed())
		config.OVNKubernetesFeature.EnableMultiNetwork = true
	})

	It("creates the LSP with the CNI-minted MAC and tightens it after the DHCP lease patch", func() {
		nad := ovntest.GenerateNADWithConfig(nadName, namespaceName, fmt.Sprintf(`
{
        "cniVersion": "1.0.0",
        "name": %q,
        "type": "ovn-k8s-cni-overlay",
        "topology": "localnet",
        "netAttachDefName": %q,
        "ipam": {"type": "dhcp"}
}
`, networkName, nadKey))
		ovntest.AnnotateNADWithNetworkID("3", nad)
		netInfo, err := util.ParseNADInfo(nad)
		Expect(err).NotTo(HaveOccurred())
		switchName := netInfo.GetNetworkScopedName(types.OVNLocalnetSwitch)

		logicalSwitch := &nbdb.LogicalSwitch{
			UUID: switchName + "-UUID",
			Name: switchName,
		}

		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespaceName,
				Name:      podName,
				UID:       podName,
				Annotations: map[string]string{
					nettypes.NetworkAttachmentAnnot: nadKey,
					types.OvnPodAnnotationName:      macOnlyAnnotation,
				},
			},
			Spec:   corev1.PodSpec{NodeName: nodeName},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}

		fakeOVN := NewFakeOVN(false, nodeName)
		fakeOVN.startWithDBSetup(
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{logicalSwitch}},
			&corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:        nodeName,
					Annotations: map[string]string{"k8s.ovn.org/node-chassis-id": chassisID},
				},
			},
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespaceName}},
			pod,
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
		)
		DeferCleanup(fakeOVN.shutdown)

		Expect(fakeOVN.NewUserDefinedNetworkController(nad)).To(Succeed())
		controller, ok := fakeOVN.userDefinedNetworkControllers[networkName]
		Expect(ok).To(BeTrue())
		bnc := controller.bnc

		Expect(bnc.lsManager.AddOrUpdateSwitch(switchName, nil, nil, nil)).To(Succeed())

		Expect(bnc.WatchPods(context.Background())).To(Succeed())

		portName := util.GetUserDefinedNetworkLogicalPortName(namespaceName, podName, nadKey)
		newExpectedLSP := func(addresses string) *nbdb.LogicalSwitchPort {
			return &nbdb.LogicalSwitchPort{
				UUID:         portName + "-UUID",
				Name:         portName,
				Addresses:    []string{addresses},
				PortSecurity: []string{addresses},
				ExternalIDs: map[string]string{
					"pod":                    "true",
					"namespace":              namespaceName,
					types.NetworkExternalID:  networkName,
					types.NADExternalID:      nadKey,
					types.TopologyExternalID: types.LocalnetTopology,
				},
				Options: map[string]string{
					"requested-chassis": chassisID,
					"iface-id-ver":      podName,
				},
			}
		}
		expectedSwitch := &nbdb.LogicalSwitch{
			UUID:  switchName + "-UUID",
			Name:  switchName,
			Ports: []string{portName + "-UUID"},
		}

		By("the pod add creates the LSP with just the MAC Address")
		Eventually(fakeOVN.nbClient).Should(libovsdbtest.HaveData(expectedSwitch, newExpectedLSP(podMAC)))

		By("the CNI patches the DHCP-learned IP into the pod-networks annotation and the pod-update event tightens the LSP to MAC+IP")
		updatedPod, err := fakeOVN.fakeClient.KubeClient.CoreV1().Pods(namespaceName).
			Get(context.Background(), podName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		updatedPod.Annotations[types.OvnPodAnnotationName] = leasedAnnotation
		// the fake clientset doesn't bump ResourceVersion; informers need it
		// to change to deliver the update event
		updatedPod.ResourceVersion = "42"
		_, err = fakeOVN.fakeClient.KubeClient.CoreV1().Pods(namespaceName).
			Update(context.Background(), updatedPod, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())

		Eventually(fakeOVN.nbClient).Should(libovsdbtest.HaveData(expectedSwitch, newExpectedLSP(podMAC+" "+podIP)))
	})
})

var _ = Describe("localnet pod sync at startup", func() {
	const (
		namespaceName = "foo-ns"
		nadName       = "localnet-nad"
		networkName   = "localnet-net"
		nodeName      = "node1"
		podName       = "bar-pod"
		nadKey        = namespaceName + "/" + nadName
		podMAC        = "0a:58:fd:98:00:01"

		noIPAM  = `"ipam": {}`
		subnets = `"subnets": "10.1.192.0/24"`
		dhcp    = `"ipam": {"type": "dhcp"}`

		podNetworks = `{"foo-ns/localnet-nad":{"ip_addresses":["10.1.192.102/24"],"mac_address":"0a:58:fd:98:00:01","role":"secondary"}}`
	)

	BeforeEach(func() {
		Expect(config.PrepareTestConfig()).To(Succeed())
		config.OVNKubernetesFeature.EnableMultiNetwork = true
	})

	// syncPorts runs the startup pod sync of a localnet network whose switch
	// holds one port of the test pod, listing pod unless it is nil. It returns
	// the port's UUID before the sync and the ports with its name after it.
	syncPorts := func(ipam string, pod *corev1.Pod) (string, []*nbdb.LogicalSwitchPort) {
		nad := ovntest.GenerateNADWithConfig(nadName, namespaceName, fmt.Sprintf(`
{
        "cniVersion": "1.0.0",
        "name": %q,
        "type": "ovn-k8s-cni-overlay",
        "topology": "localnet",
        "netAttachDefName": %q,
        %s
}
`, networkName, nadKey, ipam))
		ovntest.AnnotateNADWithNetworkID("3", nad)
		netInfo, err := util.ParseNADInfo(nad)
		Expect(err).NotTo(HaveOccurred())
		switchName := netInfo.GetNetworkScopedName(types.OVNLocalnetSwitch)
		portName := util.GetUserDefinedNetworkLogicalPortName(namespaceName, podName, nadKey)
		port := &nbdb.LogicalSwitchPort{
			UUID:      portName + "-UUID",
			Name:      portName,
			Addresses: []string{podMAC},
			Options:   map[string]string{"iface-id-ver": podName},
			ExternalIDs: map[string]string{
				"pod": "true", "namespace": namespaceName,
				types.NetworkExternalID: networkName, types.NADExternalID: nadKey,
				types.TopologyExternalID: types.LocalnetTopology,
			},
		}
		logicalSwitch := &nbdb.LogicalSwitch{
			UUID:  switchName + "-UUID",
			Name:  switchName,
			Ports: []string{port.UUID},
		}

		fakeOVN := NewFakeOVN(false, nodeName)
		fakeOVN.startWithDBSetup(
			libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{logicalSwitch, port}},
			&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}},
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespaceName}},
			&nettypes.NetworkAttachmentDefinitionList{Items: []nettypes.NetworkAttachmentDefinition{*nad}},
		)
		DeferCleanup(fakeOVN.shutdown)
		Expect(fakeOVN.NewUserDefinedNetworkController(nad)).To(Succeed())
		controller, ok := fakeOVN.userDefinedNetworkControllers[networkName]
		Expect(ok).To(BeTrue())
		Eventually(func() string {
			return controller.bnc.networkManager.GetNetworkNameForNADKey(nadKey)
		}).Should(Equal(networkName))

		findPort := func() []*nbdb.LogicalSwitchPort {
			lsps, err := libovsdbops.FindLogicalSwitchPortWithPredicate(fakeOVN.nbClient,
				func(p *nbdb.LogicalSwitchPort) bool { return p.Name == portName })
			Expect(err).NotTo(HaveOccurred())
			return lsps
		}
		before := findPort()
		Expect(before).To(HaveLen(1))

		var pods []interface{}
		if pod != nil {
			pods = append(pods, pod)
		}
		Expect(controller.bnc.syncPodsForUserDefinedNetwork(context.Background(), pods)).To(Succeed())

		return before[0].UUID, findPort()
	}

	newPod := func(selection string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespaceName,
				Name:      podName,
				UID:       podName,
				Annotations: map[string]string{
					nettypes.NetworkAttachmentAnnot: selection,
					types.OvnPodAnnotationName:      podNetworks,
				},
			},
			Spec:   corev1.PodSpec{NodeName: nodeName},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
	}

	DescribeTable("keeps the port of a running pod",
		func(ipam, selection string) {
			uuid, after := syncPorts(ipam, newPod(selection))
			Expect(after).To(HaveLen(1))
			Expect(after[0].UUID).To(Equal(uuid))
		},
		Entry("without IPAM", noIPAM, nadKey),
		Entry("without IPAM after deselection", noIPAM, ""),
		// the cluster manager writes the annotation of a subnets network
		Entry("with subnets", subnets, nadKey),
		Entry("with subnets after deselection", subnets, ""),
		// the CNI writes the annotation of a DHCP network
		Entry("with DHCP", dhcp, nadKey),
		Entry("with DHCP after deselection", dhcp, ""),
	)

	completed := newPod(nadKey)
	completed.Status.Phase = corev1.PodSucceeded
	remote := newPod(nadKey)
	remote.Spec.NodeName = "node-remote"
	remote.UID = "replacement-uid"

	DescribeTable("deletes the port",
		func(ipam string, pod *corev1.Pod) {
			_, after := syncPorts(ipam, pod)
			Expect(after).To(BeEmpty())
		},
		Entry("of a completed pod with subnets", subnets, completed),
		Entry("of a completed pod with DHCP", dhcp, completed),
		Entry("of a same-name replacement on a remote node without IPAM", noIPAM, remote),
		Entry("of a same-name replacement on a remote node with subnets", subnets, remote),
		Entry("of a same-name replacement on a remote node with DHCP", dhcp, remote),
	)
})

// nadKeyNameOverlay keeps GetPrimaryNADForNamespace (and thus namespace-informer
// NotFound) on the wrapped manager, while allowing tests to claim a NAD key.
type nadKeyNameOverlay struct {
	networkmanager.Interface
	nadToNetwork map[string]string
}

func (m *nadKeyNameOverlay) GetNetworkNameForNADKey(nadKey string) string {
	if name, ok := m.nadToNetwork[nadKey]; ok {
		return name
	}
	return m.Interface.GetNetworkNameForNADKey(nadKey)
}
