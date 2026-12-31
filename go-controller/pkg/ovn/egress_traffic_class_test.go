// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	eipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	trafficv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	addressset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/address_set"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/syncmap"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func TestSelectiveEgressIPSelectionChanged(t *testing.T) {
	catchAll := &eipv1.EgressIP{}
	selective := catchAll.DeepCopy()
	selective.Spec.TrafficSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"traffic": "one"}}
	statusUpdate := selective.DeepCopy()
	statusUpdate.Status.Items = []eipv1.EgressIPStatusItem{{Node: "node", EgressIP: "192.0.2.10"}}
	terminating := selective.DeepCopy()
	terminating.DeletionTimestamp = ptr.To(metav1.Now())
	labelUpdate := selective.DeepCopy()
	labelUpdate.Labels = map[string]string{"label": "new"}
	podSelectorUpdate := selective.DeepCopy()
	podSelectorUpdate.Spec.PodSelector.MatchLabels = map[string]string{"app": "new"}
	trafficSelectorUpdate := selective.DeepCopy()
	trafficSelectorUpdate.Spec.TrafficSelector.MatchLabels["traffic"] = "two"
	namespaceSelectorUpdate := selective.DeepCopy()
	namespaceSelectorUpdate.Spec.NamespaceSelector.MatchLabels = map[string]string{"team": "new"}
	addressUpdate := selective.DeepCopy()
	addressUpdate.Spec.EgressIPs = []string{"192.0.2.10"}
	nodeSelectorUpdate := selective.DeepCopy()
	nodeSelectorUpdate.Spec.EgressNodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"node": "new"}}
	addressAndPodSelectorUpdate := podSelectorUpdate.DeepCopy()
	addressAndPodSelectorUpdate.Spec.EgressIPs = addressUpdate.Spec.EgressIPs
	emptyCollections := selective.DeepCopy()
	emptyCollections.Spec.TrafficSelector.MatchExpressions = []metav1.LabelSelectorRequirement{}
	emptyCollections.Spec.PodSelector.MatchLabels = map[string]string{}
	emptyCollections.Spec.NamespaceSelector.MatchExpressions = []metav1.LabelSelectorRequirement{}
	emptySelector := catchAll.DeepCopy()
	emptySelector.Spec.TrafficSelector = &metav1.LabelSelector{}
	existsSelector := selective.DeepCopy()
	existsSelector.Spec.TrafficSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "traffic", Operator: metav1.LabelSelectorOpExists}}}
	emptyValues := existsSelector.DeepCopy()
	emptyValues.Spec.TrafficSelector.MatchExpressions[0].Values = []string{}

	for _, tc := range []struct {
		name     string
		old, new *eipv1.EgressIP
		changed  bool
	}{
		{"catch-all added", nil, catchAll, false},
		{"catch-all deleted", catchAll, nil, false},
		{"selective added", nil, selective, true},
		{"selective deleted", selective, nil, true},
		{"selective deletion starts", selective, terminating, true},
		{"unchanged", selective, selective.DeepCopy(), false},
		{"nil and empty collections", selective, emptyCollections, false},
		{"nil and empty requirement values", existsSelector, emptyValues, false},
		{"absent to empty selector", catchAll, emptySelector, true},
		{"empty to absent selector", emptySelector, catchAll, true},
		{"status update", selective, statusUpdate, false},
		{"label update", selective, labelUpdate, false},
		{"selector added", catchAll, selective, true},
		{"selector removed", selective, catchAll, true},
		{"traffic selector changed", selective, trafficSelectorUpdate, true},
		{"pod selector changed", selective, podSelectorUpdate, true},
		{"namespace selector changed", selective, namespaceSelectorUpdate, true},
		{"addresses changed", selective, addressUpdate, false},
		{"node selector changed", selective, nodeSelectorUpdate, false},
		{"addresses and pod selector changed", selective, addressAndPodSelectorUpdate, true},
		{"catch-all spec changed", catchAll, &eipv1.EgressIP{Spec: eipv1.EgressIPSpec{PodSelector: podSelectorUpdate.Spec.PodSelector}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			g.Expect(selectiveEgressIPSelectionChanged(tc.old, tc.new)).To(gomega.Equal(tc.changed))
		})
	}
}

// Reconcile affected owners synchronously for tests focused on their OVN state.
func (e *EgressIPController) reconcileTrafficClass(class *trafficv1.TrafficClass) error {
	names, err := e.trafficClassOwnerNames(labels.Set(class.Labels))
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range names {
		errs = append(errs, e.reconcileTrafficClassOwner(name))
	}
	return errors.Join(errs...)
}

func TestTrafficClassWatchRefreshesIntermediateOwners(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	classes := f.watchFactory.TrafficClassInformer().Informer().GetStore()
	f.g.Expect(classes.Delete(f.peerClass)).To(gomega.Succeed(), "leave the intermediate owner without an initial class")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "apply the original selective owner")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.HaveLen(1))
	f.g.Expect(classes.Delete(f.class)).To(gomega.Succeed(), "start the watch without queued initial owners")

	failures := &failingTrafficAddressSets{AddressSetFactory: f.addressSets, blockedOwner: f.one.Name, failedStage: make(chan struct{}, 1)}
	failures.blockNew.Store(true)
	f.controller.addressSetFactory = failures
	oc := &DefaultNetworkController{
		BaseNetworkController: BaseNetworkController{
			CommonNetworkControllerInfo: CommonNetworkControllerInfo{watchFactory: f.watchFactory},
		},
		eIPC: f.controller,
	}
	f.g.Expect(oc.WatchTrafficClass()).To(gomega.Succeed(), "start the TrafficClass watch")
	t.Cleanup(oc.stopTrafficClassWatch)
	f.g.Expect(classes.Add(f.class)).To(gomega.Succeed(), "seed the original class without an add event")

	intermediate := f.class.DeepCopy()
	intermediate.Labels = f.peerClass.Labels
	intermediate.Spec = f.peerClass.Spec
	f.g.Expect(classes.Update(intermediate)).To(gomega.Succeed(), "publish class labels for the intermediate owner")
	oc.trafficClassHandler.OnUpdate(f.class, intermediate)
	f.g.Eventually(failures.failedStage, 5*time.Second).Should(gomega.Receive(), "the original owner must fail its refresh before the next edit")
	findPolicies := func(owner string) ([]*nbdb.LogicalRouterPolicy, error) {
		return libovsdbops.FindLogicalRouterPoliciesWithPredicate(f.nb, func(policy *nbdb.LogicalRouterPolicy) bool {
			name, _ := getEIPLRPObjK8MetaData(policy.ExternalIDs)
			return name == owner
		})
	}
	f.g.Eventually(func() ([]*nbdb.LogicalRouterPolicy, error) { return findPolicies(f.two.Name) }, 5*time.Second).
		ShouldNot(gomega.BeEmpty(), "the intermediate owner must have live policies before its labels are superseded")
	f.g.Eventually(func() []*nbdb.NAT { return f.ownerSNATs(f.two.Name) }, 5*time.Second).Should(gomega.HaveLen(1))

	later := intermediate.DeepCopy()
	later.Labels = map[string]string{"traffic": "unmatched"}
	f.g.Expect(classes.Update(later)).To(gomega.Succeed(), "publish labels matching neither owner")
	oc.trafficClassHandler.OnUpdate(intermediate, later)
	failures.blockNew.Store(false)
	for _, owner := range []string{f.one.Name, f.two.Name} {
		f.g.Eventually(func() ([]*nbdb.LogicalRouterPolicy, error) { return findPolicies(owner) }, 5*time.Second).
			Should(gomega.BeEmpty(), "withdraw policies for owner %s after its class labels are gone", owner)
		f.g.Eventually(func() []*nbdb.NAT { return f.ownerSNATs(owner) }, 5*time.Second).
			Should(gomega.BeEmpty(), "withdraw SNAT for owner %s", owner)
	}
}

func TestStatusWithdrawalPreservesUnprogrammedOwner(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	key := getPodKey(f.pod)
	assignment := &podEgressIPAssignment{
		egressStatuses: egressStatuses{make(statusMap)},
		network:        f.network,
		podIPs:         []net.IP{f.podIPs[0].IP},
	}
	f.controller.podAssignment.Store(key, &podAssignmentState{
		activeEgressIPs:      map[string]*podEgressIPAssignment{f.fallback.Name: assignment},
		standbyEgressIPNames: sets.New[string]("standby"),
	})
	f.g.Expect(f.controller.deleteEgressIPAssignments(f.fallback, f.fallback.Status.Items)).To(gomega.Succeed(), "withdraw a status never applied in this zone")
	state, found := f.controller.podAssignment.Load(key)
	f.g.Expect(found).To(gomega.BeTrue(), "retain the pod assignment at %s", key)
	f.g.Expect(state.activeEgressIPs).To(gomega.HaveKeyWithValue(f.fallback.Name, assignment), "keep the active owner for other zones")
	f.g.Expect(state.standbyEgressIPNames.Has("standby")).To(gomega.BeTrue(), "do not promote a standby for an unrelated withdrawal")
}

func (f *selectiveEgressFixture) stageStartupTraffic() map[string]egressTrafficMatches {
	f.t.Helper()
	snapshot, err := f.controller.captureEgressIPTraffic()
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "capture startup EgressIP traffic")
	matches, err := f.controller.syncEgressTraffic(snapshot)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage startup EgressIP traffic")
	return matches
}

type startupEditNetworkManager struct {
	networkmanager.Interface
	edit func()
	at   int
}

func (m *startupEditNetworkManager) GetActiveNetworkForNamespace(namespace string) (util.NetInfo, error) {
	m.at--
	if m.at == 0 {
		m.edit()
	}
	return m.Interface.GetActiveNetworkForNamespace(namespace)
}

func TestSelectiveStartupStagesCapturedTraffic(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	classes := f.watchFactory.TrafficClassInformer().Informer().GetStore()
	left, right := f.class.DeepCopy(), f.peerClass.DeepCopy()
	left.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.0/25"}}
	right.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.128/25"}}
	for _, class := range []*trafficv1.TrafficClass{left, right} {
		f.g.Expect(classes.Update(class)).To(gomega.Succeed(), "cache the disjoint class %s", class.Name)
	}
	for _, owner := range []*eipv1.EgressIP{f.one, f.two} {
		f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "apply the disjoint owner %s", owner.Name)
	}
	leftReroutes, rightReroutes := f.reroutes(f.one.Name), f.reroutes(f.two.Name)
	leftNATs, rightNATs := f.ownerSNATs(f.one.Name), f.ownerSNATs(f.two.Name)
	for _, count := range []int{len(leftReroutes), len(rightReroutes), len(leftNATs), len(rightNATs)} {
		f.g.Expect(count).To(gomega.Equal(1), "start with a reroute and NAT for each disjoint owner")
	}
	wider := left.DeepCopy()
	wider.Spec.Matches[0].DestinationCIDR = "203.0.113.0/24"
	changed := f.two.DeepCopy()
	changed.Spec.TrafficSelector = nil
	edited := false
	f.controller.networkManager = &startupEditNetworkManager{Interface: f.networkManager, at: 2, edit: func() {
		// The first lookup discovers network routers. Owner enumeration runs after capture.
		f.g.Expect(classes.Update(wider)).To(gomega.Succeed(), "introduce the class edit after capturing traffic")
		f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(changed)).To(gomega.Succeed(), "change the peer selector after capture")
		edited = true
	}}
	networkName := f.network.GetNetworkName()
	f.controller.UnregisterNetwork(networkName)
	f.controller.ensureNetworkPending(networkName)
	f.g.Expect(f.controller.ensureNetworkRegistered(networkName)).To(gomega.Succeed(), "repair resources before the pod enqueue phase")
	f.g.Expect(edited).To(gomega.BeTrue(), "exercise the informer edit inside production startup")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(leftReroutes), "preserve the left reroute from the captured class")
	f.g.Expect(f.reroutes(f.two.Name)).To(gomega.ConsistOf(rightReroutes), "preserve the right reroute from the captured selector")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.ConsistOf(leftNATs), "preserve the left NAT before pod replay")
	f.g.Expect(f.ownerSNATs(f.two.Name)).To(gomega.ConsistOf(rightNATs), "preserve the right NAT before pod replay")
}

func TestSelectiveStartupUsesCapturedNamespaceLabels(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	ns, err := f.watchFactory.GetNamespace(f.pod.Namespace)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the selected namespace")
	original := ns.DeepCopy()
	original.Labels["team"] = "old"
	namespaces := f.watchFactory.NamespaceCoreInformer().Informer().GetStore()
	f.g.Expect(namespaces.Update(original)).To(gomega.Succeed(), "observe the winning namespace labels")
	older, newer := f.one.DeepCopy(), f.two.DeepCopy()
	older.Spec.NamespaceSelector.MatchLabels = map[string]string{"team": "old"}
	older.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
	newer.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	f.g.Expect(owners.Update(older)).To(gomega.Succeed(), "select the old label with the first owner")
	f.g.Expect(owners.Update(newer)).To(gomega.Succeed(), "keep the second owner eligible for all namespaces")
	overlap := f.peerClass.DeepCopy()
	overlap.Spec.Matches = f.class.Spec.Matches
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Update(overlap)).To(gomega.Succeed(), "make both owners select the same traffic")
	f.g.Expect(f.controller.reconcileEgressIP(nil, older)).To(gomega.Succeed(), "program the current winner")
	reroutes, nats := f.reroutes(older.Name), f.ownerSNATs(older.Name)
	f.g.Expect(reroutes).To(gomega.HaveLen(1), "capture the working reroute")
	f.g.Expect(nats).To(gomega.HaveLen(1), "capture the working NAT")
	edited := original.DeepCopy()
	edited.Labels["team"] = "new"
	editObserved := false
	f.controller.networkManager = &startupEditNetworkManager{Interface: f.networkManager, at: 1, edit: func() {
		f.g.Expect(namespaces.Update(edited)).To(gomega.Succeed(), "change the namespace after startup lists it")
		editObserved = true
	}}
	f.controller.UnregisterNetwork(f.network.GetNetworkName())
	f.controller.ensureNetworkPending(f.network.GetNetworkName())
	f.g.Expect(f.controller.ensureNetworkRegistered(f.network.GetNetworkName())).To(gomega.Succeed(), "repair before enqueueing pods")
	f.g.Expect(editObserved).To(gomega.BeTrue(), "apply the namespace edit during repair")
	f.g.Expect(f.reroutes(older.Name)).To(gomega.ConsistOf(reroutes), "use the same captured namespace for candidate discovery and conflict selection")
	f.g.Expect(f.ownerSNATs(older.Name)).To(gomega.ConsistOf(nats), "keep the winner's NAT until live replay handles the new labels")
}

func TestSelectiveNewPodWaitsForCurrentTrafficMatch(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	classes := f.watchFactory.TrafficClassInformer().Informer().GetStore()
	wide, peer := f.class.DeepCopy(), f.peerClass.DeepCopy()
	wide.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.0/24"}}
	peer.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.128/25"}}
	for _, class := range []*trafficv1.TrafficClass{wide, peer} {
		f.g.Expect(classes.Update(class)).To(gomega.Succeed(), "cache the original class %s", class.Name)
	}
	f.stageStartupTraffic()
	// The fixture's startup scan can seed an empty record for its cached pod.
	f.assertOwners(0)
	f.controller.podAssignment.Delete(getPodKey(f.pod))
	narrow := wide.DeepCopy()
	narrow.Spec.Matches[0].DestinationCIDR = "203.0.113.0/25"
	f.g.Expect(classes.Update(narrow)).To(gomega.Succeed(), "observe the class edit before the class handler")
	f.g.Expect(f.controller.addPodEgressIPAssignmentsWithLock(f.network, f.one, f.one.Status.Items,
		getEgressIPPktMark(f.one.Name, f.one.Annotations), f.pod, nil)).To(
		gomega.MatchError(gomega.ContainSubstring("waiting for the current TrafficClasses")),
		"prevent admission with the old staged /24")
	_, found := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(found).To(gomega.BeFalse(), "leave the new pod unprogrammed until the match is current")
	f.g.Expect(f.controller.reconcileTrafficClass(narrow)).To(gomega.Succeed(), "stage and install the current narrower match")
	f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "admit both disjoint matches")
	f.assertOwners(3)
}

func TestSelectivePodRechecksNamespaceBetweenOwners(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	f.g.Expect(owners.Delete(f.fallback)).To(gomega.Succeed(), "leave two disjoint selective owners")
	for _, owner := range []*eipv1.EgressIP{f.one, f.two} {
		update := owner.DeepCopy()
		update.Spec.NamespaceSelector.MatchLabels = map[string]string{"team": "selected"}
		f.g.Expect(owners.Update(update)).To(gomega.Succeed(), "select the original namespace labels")
	}
	namespaces := f.watchFactory.NamespaceCoreInformer().Informer().GetStore()
	ns, err := f.watchFactory.GetNamespace(f.pod.Namespace)
	f.g.Expect(err).NotTo(gomega.HaveOccurred())
	selected := ns.DeepCopy()
	selected.Labels["team"] = "selected"
	f.g.Expect(namespaces.Update(selected)).To(gomega.Succeed())

	edited := selected.DeepCopy()
	edited.Labels["team"] = "other"
	f.controller.networkManager = &startupEditNetworkManager{Interface: f.networkManager, at: 2, edit: func() {
		// The second owner has already matched the old namespace labels.
		f.g.Expect(namespaces.Update(edited)).To(gomega.Succeed(), "edit the namespace before evaluating its second owner")
	}}
	f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed())
	f.assertOwners(1)
}

func TestSelectiveAddRetriesWhenOwnerSnapshotChanges(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	current := f.one.DeepCopy()
	current.Spec.TrafficSelector = nil
	current.Spec.PodSelector.MatchLabels = map[string]string{"app": "other"}
	f.g.Expect(owners.Update(current)).To(gomega.Succeed(), "observe the edit before handling the original selective add")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(
		gomega.MatchError(gomega.ContainSubstring("changed during pod assignment")), "retry the superseded event")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "avoid unfiltered steering for the formerly selected pod")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.BeEmpty(), "avoid unfiltered SNAT for the formerly selected pod")
	f.g.Expect(f.controller.reconcileEgressIP(f.one, current)).To(gomega.Succeed(), "apply the current selectors")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "keep the excluded pod unassigned")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.BeEmpty(), "keep the excluded pod's original source")

	matching := current.DeepCopy()
	matching.Spec.PodSelector.MatchLabels["app"] = "test"
	f.g.Expect(owners.Update(matching)).To(gomega.Succeed(), "observe a catch-all that selects the pod")
	f.g.Expect(f.controller.reconcileEgressIP(current, matching)).To(gomega.Succeed(), "apply the matching catch-all")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(
		gomega.HaveField("Priority", types.EgressIPCatchAllReroutePriority)), "install catch-all steering once the owner selects the pod")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.HaveLen(1), "install the catch-all SNAT")
}

func TestSelectiveOwnerKeepsAppliedMatchWhileStagingIsStale(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	classes := f.watchFactory.TrafficClassInformer().Informer().GetStore()
	narrow := f.class.DeepCopy()
	narrow.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.0/25"}}
	f.g.Expect(classes.Update(narrow)).To(gomega.Succeed(), "cache the narrow class")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "apply the narrow match")
	policies := func() []*nbdb.LogicalRouterPolicy {
		rows, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(policy *nbdb.LogicalRouterPolicy) bool {
			owner, _ := getEIPLRPObjK8MetaData(policy.ExternalIDs)
			return owner == f.one.Name
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list reroutes for the owner")
		return rows
	}
	original := policies()
	f.g.Expect(original).To(gomega.HaveLen(1), "record the live narrow match")
	wide := narrow.DeepCopy()
	wide.Spec.Matches[0].DestinationCIDR = "203.0.113.0/24"
	f.g.Expect(classes.Update(wide)).To(gomega.Succeed(), "publish the wider class")
	f.g.Expect(f.controller.stageEgressTraffic(f.one)).To(gomega.Succeed(), "stage the wider match")
	f.g.Expect(classes.Update(narrow)).To(gomega.Succeed(), "revert the class before applying the wider match")

	f.g.Expect(f.controller.addPodEgressIPAssignmentsWithLock(f.network, f.one, f.one.Status.Items,
		getEgressIPPktMark(f.one.Name, f.one.Annotations), f.pod, nil)).To(
		gomega.MatchError(gomega.ContainSubstring("waiting for the current TrafficClasses")),
		"retry when the staged match disagrees with the live class")
	f.g.Expect(policies()).To(gomega.Equal(original), "keep the installed narrow policy while the owner waits")
	f.g.Expect(f.controller.reconcileTrafficClass(narrow)).To(gomega.Succeed(), "apply the current class")
	f.g.Expect(policies()).To(gomega.Equal(original), "the already-correct policy needs no replacement")
}

func TestSelectiveStatusWithdrawalSurvivesStagingFailure(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "program all three owners")
	f.assertOwners(3)
	replacement := f.one.DeepCopy()
	replacement.Status.Items[0].EgressIP = "198.51.100.13"
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(replacement)).To(gomega.Succeed(), "replace the assigned address")
	f.controller.addressSetFactory = &failingTrafficAddressSets{AddressSetFactory: f.addressSets, failNew: true}
	f.g.Expect(f.controller.reconcileEgressIP(f.one, replacement)).To(
		gomega.MatchError(gomega.ContainSubstring("injected traffic address-set failure")))
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "withdraw the previous address even when staging fails")
	f.assertOwners(2)
	f.g.Expect(f.controller.reconcileEgressIP(f.one, replacement)).To(gomega.Succeed(), "stage and program the replacement on retry")
	f.assertOwners(3)
	f.g.Expect(libovsdbops.FindNATsWithPredicate(f.nb, func(n *nbdb.NAT) bool {
		owner, _ := getEIPLRPObjK8MetaData(n.ExternalIDs)
		return owner == f.one.Name
	})).To(gomega.ConsistOf(gomega.HaveField("ExternalIP", replacement.Status.Items[0].EgressIP)))
}

func TestSelectiveStatusWithdrawalKeepsAppliedSameNodeReplacement(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "install the original address")
	original := f.reroutes(f.one.Name)
	f.g.Expect(original).To(gomega.HaveLen(1), "record the original shared steering")

	updated := f.one.DeepCopy()
	updated.Status.Items[0].EgressIP = "198.51.100.13"
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(updated)).To(gomega.Succeed(), "assign a new address on the same node")
	f.controller.nbClient = &blockedTrafficWithdrawal{Client: f.nb, fail: true, once: true}
	f.g.Expect(f.controller.reconcileEgressIP(f.one, updated)).To(
		gomega.MatchError(gomega.ContainSubstring("injected owner withdrawal failure")))
	f.g.Expect(f.controller.reconcileEgressIPPod(f.pod, f.pod)).To(gomega.Succeed(), "apply the new address before the owner retry")
	newAddress := updated.Status.Items[0].EgressIP
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.ContainElement(gomega.HaveField("ExternalIP", newAddress)))
	f.g.Expect(f.controller.reconcileEgressIP(f.one, updated)).To(gomega.Succeed(), "retry withdrawal of the old address")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(original), "retain the hop shared by the new address")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.ConsistOf(gomega.HaveField("ExternalIP", newAddress)), "retire only the old NAT")
}

func (f *selectiveEgressFixture) addRemoteAssignment(local *eipv1.EgressIP) (*eipv1.EgressIP, *corev1.Node) {
	f.t.Helper()
	nodes := f.watchFactory.NodeCoreInformer().Informer().GetStore()
	remote := f.node.DeepCopy()
	remote.Name = "remote-egress"
	remote.Annotations[util.OvnTransitSwitchPortAddr] = `{"ipv4":"100.88.0.3/16"}`
	f.g.Expect(nodes.Add(remote)).To(gomega.Succeed())
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed())
	owner := local.DeepCopy()
	owner.Status.Items = append(owner.Status.Items, eipv1.EgressIPStatusItem{Node: remote.Name, EgressIP: "198.51.100.19"})
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	f.g.Expect(owners.Update(owner)).To(gomega.Succeed())
	return owner, remote
}

func (f *selectiveEgressFixture) installLocalAndRemoteHops() (*eipv1.EgressIP, *corev1.Node) {
	f.t.Helper()
	owner, remote := f.addRemoteAssignment(f.one)
	f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "install both local and remote hops")
	return owner, remote
}

func TestSelectiveRestartKeepsTransitHopWithoutLocalSNAT(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	owner, _ := f.installLocalAndRemoteHops()
	before := f.reroutes(owner.Name)
	f.g.Expect(before).To(gomega.HaveLen(1))
	f.g.Expect(before[0].Nexthops).To(gomega.HaveLen(2))
	updated := owner.DeepCopy()
	updated.Status.Items[0].EgressIP = "198.51.100.99"
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(updated)).To(gomega.Succeed())
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	f.restartNetwork()
	f.g.Expect(f.ownerSNATs(owner.Name)).To(gomega.BeEmpty())
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("UUID", before[0].UUID),
		gomega.HaveField("Nexthops", gomega.ConsistOf("100.88.0.3")),
	)))
	f.g.Expect(f.controller.reconcileEgressIP(nil, updated)).To(gomega.Succeed())
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(gomega.HaveField("Nexthops", gomega.ConsistOf(before[0].Nexthops))))
	f.g.Expect(f.ownerSNATs(owner.Name)).To(gomega.ConsistOf(gomega.HaveField("ExternalIP", "198.51.100.99")))
}

func TestSelectivePodReplayKeepsLocalHopWhenWithdrawnRemoteHopIsUnknown(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	owner, remote := f.installLocalAndRemoteHops()
	nodes := f.watchFactory.NodeCoreInformer().Informer().GetStore()
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	policy := f.reroutes(owner.Name)
	f.g.Expect(policy).To(gomega.HaveLen(1))
	localHop := strings.SplitN(f.joinIP, "/", 2)[0]
	f.g.Expect(policy[0].Nexthops).To(gomega.ConsistOf(localHop, "100.88.0.3"))
	f.g.Expect(nodes.Delete(remote)).To(gomega.Succeed(), "lose the remote hop before withdrawing it")

	replacement := f.node.DeepCopy()
	replacement.Name = "replacement-egress"
	replacement.Annotations[util.OvnTransitSwitchPortAddr] = `{"ipv4":"100.88.0.4/16"}`
	f.g.Expect(nodes.Add(replacement)).To(gomega.Succeed(), "cache the third egress node")
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe the replacement egress node")
	updated := owner.DeepCopy()
	updated.Status.Items[1].Node = replacement.Name
	f.g.Expect(owners.Update(updated)).To(gomega.Succeed(), "move the withdrawn address to the third node")
	f.g.Expect(f.controller.reconcileEgressIPPod(f.pod, f.pod)).To(gomega.Succeed(), "replay the changed assignment")
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("UUID", policy[0].UUID),
		gomega.HaveField("Nexthops", gomega.ConsistOf(localHop, "100.88.0.4")),
	)), "remove the obsolete hop without recreating the retained policy")
	f.g.Expect(f.ownerSNATs(owner.Name)).To(gomega.ConsistOf(gomega.HaveField("ExternalIP", owner.Status.Items[0].EgressIP)),
		"preserve only the local address's SNAT")
}

type failFirstStatusWithdrawal struct {
	libovsdbclient.Client
	failed bool
}

func (c *failFirstStatusWithdrawal) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	if !c.failed && len(ops) > 0 {
		c.failed = true
		return nil, fmt.Errorf("injected remote status withdrawal failure")
	}
	return c.Client.Transact(ctx, ops...)
}

func TestSelectiveWithdrawalDoesNotCreditPrunedHop(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	owner, _ := f.installLocalAndRemoteHops()
	local, remote := owner.Status.Items[0], owner.Status.Items[1]
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(gomega.HaveField("Nexthops", gomega.HaveLen(2))))
	f.assertServedPodIPs(f.podIPs)

	f.controller.nbClient = &failFirstStatusWithdrawal{Client: f.nb}
	podKey := getPodKey(f.pod)
	withdraw := func() error {
		return f.controller.podAssignment.DoWithLock(podKey, func(_ string) error {
			return f.controller.deletePodEgressIPAssignments(f.network, owner.Name, []eipv1.EgressIPStatusItem{remote, local}, f.pod, false)
		})
	}
	f.g.Expect(withdraw()).To(gomega.MatchError(gomega.ContainSubstring("injected remote status withdrawal failure")))
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.BeEmpty(), "the local withdrawal pruned both hops")
	f.assertServedPodIPs(nil)
	state, found := f.controller.podAssignment.Load(podKey)
	f.g.Expect(found).To(gomega.BeTrue(), "retain the failed withdrawal for retry")
	f.g.Expect(state.activeEgressIPs[owner.Name].statusMap).To(gomega.HaveKeyWithValue(remote, egressStatusStatePending))
	f.g.Expect(withdraw()).To(gomega.Succeed(), "finish retrying the withdrawn status")
	f.g.Expect(state.activeEgressIPs).NotTo(gomega.HaveKey(owner.Name), "retire the owner after cleanup")
}

func TestSelectiveStatusWithdrawalRemovesBothUnknownRemoteHops(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	owner := f.one.DeepCopy()
	owner.Status.Items = nil
	nodes := f.watchFactory.NodeCoreInformer().Informer().GetStore()
	for i := 3; i <= 4; i++ {
		remote := f.node.DeepCopy()
		remote.Name = fmt.Sprintf("remote-%d", i)
		remote.Annotations[util.OvnTransitSwitchPortAddr] = fmt.Sprintf(`{"ipv4":"100.88.0.%d/16"}`, i)
		f.g.Expect(nodes.Add(remote)).To(gomega.Succeed())
		owner.Status.Items = append(owner.Status.Items, eipv1.EgressIPStatusItem{Node: remote.Name, EgressIP: fmt.Sprintf("198.51.100.2%d", i)})
	}
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed())
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	f.g.Expect(owners.Update(owner)).To(gomega.Succeed())
	f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed())
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(gomega.HaveField("Nexthops", gomega.ConsistOf("100.88.0.3", "100.88.0.4"))))
	for _, status := range owner.Status.Items {
		node, err := f.watchFactory.GetNode(status.Node)
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the egress node before removing its transit address")
		missingTransit := node.DeepCopy()
		delete(missingTransit.Annotations, util.OvnTransitSwitchPortAddr)
		f.g.Expect(nodes.Update(missingTransit)).To(gomega.Succeed(), "lose both transit next hops before cleanup")
	}
	updated := owner.DeepCopy()
	updated.Status.Items = nil
	f.g.Expect(owners.Update(updated)).To(gomega.Succeed())
	f.g.Expect(f.controller.reconcileEgressIP(owner, updated)).To(gomega.Succeed(), "withdraw the entire batch without resolving retired hops")
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.BeEmpty())
}

func TestSelectorRebuildCleansMembershipAfterPartialWithdrawal(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "dual-stack")
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	dual := f.one.DeepCopy()
	f.addIPv6Status(dual)
	f.g.Expect(owners.Update(dual)).To(gomega.Succeed(), "observe a dual-stack assignment")
	f.g.Expect(f.controller.reconcileEgressIP(nil, dual)).To(gomega.Succeed(), "apply both status families")
	f.assertServedPodIPs(f.podIPs)

	updated := dual.DeepCopy()
	updated.Spec.TrafficSelector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "traffic", Operator: metav1.LabelSelectorOpExists}}
	updated.Status.Items = updated.Status.Items[:1]
	f.g.Expect(owners.Update(updated)).To(gomega.Succeed(), "withdraw IPv6 while editing the selector")
	f.controller.addressSetFactory = &failingTrafficAddressSets{AddressSetFactory: f.addressSets, failNew: true}
	f.g.Expect(f.controller.reconcileEgressIP(dual, updated)).To(
		gomega.MatchError(gomega.ContainSubstring("injected traffic address-set failure")), "withdraw the obsolete status while replacement waits")
	f.g.Expect(f.reroutes(dual.Name)).To(gomega.ConsistOf(gomega.HaveField("Match", gomega.HavePrefix("ip4.src"))), "retain IPv4 steering only")
	f.assertServedPodIPs(f.podIPs[:1])
}

func TestSelectiveWorkloadWithdrawalSurvivesStagingFailure(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	excluded := f.pod.DeepCopy()
	excluded.Namespace = "excluded"
	f.networkManager.PrimaryNetworks[excluded.Namespace] = f.network
	f.g.Expect(f.watchFactory.NamespaceCoreInformer().Informer().GetStore().Add(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: excluded.Namespace}},
	)).To(gomega.Succeed(), "cache the second namespace")
	f.g.Expect(f.watchFactory.PodCoreInformer().Informer().GetStore().Add(excluded)).To(gomega.Succeed(), "cache the second workload")
	f.portCache.add(excluded, "", f.nadKey, f.network.GetNetworkName(), "", f.mac, ovntest.MustParseIPNets("10.128.0.11/24"))
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "program the owner in both namespaces")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(2), "install reroutes for both pods")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.HaveLen(2), "install SNAT for both pods")

	updated := f.one.DeepCopy()
	updated.Spec.NamespaceSelector.MatchLabels = map[string]string{corev1.LabelMetadataName: f.pod.Namespace}
	updated.Spec.TrafficSelector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "traffic", Operator: metav1.LabelSelectorOpExists}}
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(updated)).To(gomega.Succeed(), "exclude the second namespace during a traffic selector edit")
	f.controller.addressSetFactory = &failingTrafficAddressSets{AddressSetFactory: f.addressSets, failNew: true}
	f.g.Expect(f.controller.reconcileEgressIP(f.one, updated)).To(
		gomega.MatchError(gomega.ContainSubstring("injected traffic address-set failure")), "surface the staging error")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(
		gomega.HaveField("Match", gomega.HavePrefix("ip4.src == 10.128.0.10 &&"))), "withdraw the excluded pod's reroute")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.ConsistOf(
		gomega.HaveField("LogicalIP", "10.128.0.10")), "withdraw only the excluded pod's SNAT")
	f.g.Expect(f.controller.reconcileEgressIP(f.one, updated)).To(gomega.Succeed(), "finish updating the remaining pod")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1), "leave the excluded pod unassigned after retry")
}

func TestSelectorRebuildRetainsCompletedPodOnRetry(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "program the original selector")
	original := f.reroutes(f.one.Name)
	f.g.Expect(original).To(gomega.HaveLen(1), "record the originally applied policy")

	pending := f.pod.DeepCopy()
	pending.Name = "pending-port"
	f.g.Expect(f.watchFactory.PodCoreInformer().Informer().GetStore().Add(pending)).To(gomega.Succeed(), "cache a scheduled pod before its logical port is ready")
	updated := f.one.DeepCopy()
	updated.Spec.TrafficSelector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "traffic", Operator: metav1.LabelSelectorOpExists}}
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(updated)).To(gomega.Succeed(), "cache the changed selector")
	notReady := gomega.MatchError(gomega.ContainSubstring("failed to get pod ips"))
	f.g.Expect(f.controller.reconcileEgressIP(f.one, updated)).To(notReady, "retry the pending pod after rebuilding the healthy pod")
	rules, nats := f.reroutes(f.one.Name), f.ownerSNATs(f.one.Name)
	f.g.Expect(rules).To(gomega.HaveLen(1), "keep the healthy pod's reroute")
	f.g.Expect(rules[0].UUID).NotTo(gomega.Equal(original[0].UUID), "rebuild once for the edited selector")
	f.g.Expect(nats).To(gomega.HaveLen(1), "keep the healthy pod's SNAT")

	f.g.Expect(f.controller.reconcileEgressIP(f.one, updated)).To(notReady, "retry the still-pending pod")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(rules), "retain the successful replacement reroute")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.ConsistOf(nats), "retain the successful replacement SNAT")
	f.portCache.add(pending, "", f.nadKey, f.network.GetNetworkName(), "", f.mac, ovntest.MustParseIPNets("10.128.0.11/24"))
	f.g.Expect(f.controller.reconcileEgressIP(f.one, updated)).To(gomega.Succeed(), "program the second pod once its port is ready")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(rules[0],
		gomega.HaveField("Match", gomega.HavePrefix("ip4.src == 10.128.0.11 &&"))), "add steering for the newly ready pod")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.ConsistOf(nats[0],
		gomega.HaveField("LogicalIP", "10.128.0.11")), "add SNAT for the newly ready pod")
}

func TestSelectiveDeletionWithdrawsCachedStatus(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "program the owner and its peers")
	f.assertOwners(3)
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.HaveLen(1), "install the owner's original SNAT")
	destinations := f.destinationSetIDs(f.one.Name)

	unassigned := f.one.DeepCopy()
	unassigned.Status.Items = nil
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	f.g.Expect(owners.Update(unassigned)).To(gomega.Succeed(), "remove the last assignment from the API object")
	failure := &blockedTrafficWithdrawal{Client: f.nb, fail: true}
	f.controller.nbClient = failure
	f.g.Expect(f.controller.reconcileEgressIP(f.one, unassigned)).To(
		gomega.MatchError(gomega.ContainSubstring("injected owner withdrawal failure")), "fail the status withdrawal")
	f.assertOwners(3)

	f.g.Expect(owners.Delete(unassigned)).To(gomega.Succeed(), "delete the owner before the failed update can retry")
	f.g.Expect(f.controller.reconcileEgressIP(unassigned, nil)).To(
		gomega.MatchError(gomega.ContainSubstring("injected owner withdrawal failure")), "retry terminal deletion while the cached status remains")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.HaveLen(1), "retain the cached assignment for retry")

	failure.fail = false
	f.g.Expect(f.controller.reconcileEgressIP(unassigned, nil)).To(gomega.Succeed(), "withdraw the cached status without API assignments")
	f.assertOwners(2)
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "remove the deleted owner's reroute")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.BeEmpty(), "remove the deleted owner's SNAT")
	f.assertServedPodIPs(f.podIPs)
	f.g.Expect(libovsdbops.FindAddressSetsWithPredicate(f.nb, libovsdbops.GetPredicate[*nbdb.AddressSet](destinations, nil))).
		To(gomega.BeEmpty(), "prune the deleted owner's destination set after withdrawal")
}

func TestSelectiveStatusAdditionReconcilesRetainedStatuses(t *testing.T) {
	for _, change := range []string{"class edit", "pod IP change"} {
		t.Run(change, func(t *testing.T) {
			f := newSelectiveEgressFixture(t, "default", "dual-stack")
			remote := f.node.DeepCopy()
			remote.Name = "second-egress-node"
			remote.Annotations[util.OvnTransitSwitchPortAddr] = `{"ipv6":"fd97::3/64"}`
			f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the second egress node")
			f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe node locality")
			f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "install the original IPv4 status")
			f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1))

			wantIPv4, wantIPv6 := f.podIPs[0].IP.String(), f.podIPs[1].IP.String()
			switch change {
			case "class edit":
				edited := f.class.DeepCopy()
				edited.Spec.Matches[0].DestinationCIDR = "203.0.113.0/25"
				f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Update(edited)).To(gomega.Succeed(), "observe the class edit before its worker runs")
			case "pod IP change":
				wantIPv4, wantIPv6 = "10.128.0.19", "fd10::19"
				ips := ovntest.MustParseIPNets(wantIPv4+"/24", wantIPv6+"/64")
				pod := f.pod.DeepCopy()
				annotations, err := util.MarshalPodAnnotation(nil, &util.PodAnnotation{IPs: ips, MAC: f.mac, Role: types.NetworkRolePrimary}, f.nadKey)
				f.g.Expect(err).NotTo(gomega.HaveOccurred(), "annotate the replacement pod IPs")
				pod.Annotations = annotations
				f.g.Expect(f.watchFactory.PodCoreInformer().Informer().GetStore().Update(pod)).To(gomega.Succeed(), "observe the replacement pod before its worker runs")
				f.portCache.add(pod, "", f.nadKey, f.network.GetNetworkName(), "", f.mac, ips)
			}
			updated := f.one.DeepCopy()
			updated.Status.Items = append(updated.Status.Items, eipv1.EgressIPStatusItem{Node: remote.Name, EgressIP: "2001:db8:1::19"})
			f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(updated)).To(gomega.Succeed(), "observe the IPv6 status addition")
			f.g.Expect(f.controller.reconcileEgressIP(f.one, updated)).To(gomega.Succeed(), "reconcile both statuses before any other worker runs")
			traffic, err := f.controller.egressTrafficMatchesFor(updated)
			f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the staged owner match")
			if change == "class edit" {
				f.g.Expect(traffic.destinations).To(gomega.ContainElement(gomega.HaveField("CIDR", netip.MustParsePrefix("203.0.113.0/25"))), "stage the edited IPv4 destination")
				f.g.Expect(traffic.destinations).NotTo(gomega.ContainElement(gomega.HaveField("CIDR", netip.MustParsePrefix("203.0.113.0/24"))), "retire the original IPv4 destination")
			}
			f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(
				gomega.HaveField("Match", egressIPPolicyMatch(net.ParseIP(wantIPv4), traffic.v4, false)),
				gomega.And(
					gomega.HaveField("Match", egressIPPolicyMatch(net.ParseIP(wantIPv6), traffic.v6, false)),
					gomega.HaveField("Nexthops", gomega.ConsistOf("fd97::3")),
				),
			), "reconcile both pod sources and steer IPv6 to the remote node")
			f.g.Expect(libovsdbops.FindNATsWithPredicate(f.nb, func(n *nbdb.NAT) bool {
				owner, _ := getEIPLRPObjK8MetaData(n.ExternalIDs)
				return owner == f.one.Name
			})).To(gomega.ConsistOf(gomega.And(
				gomega.HaveField("LogicalIP", wantIPv4),
				gomega.HaveField("Match", traffic.v4),
			)), "reconcile the retained IPv4 translation with current inputs")
			state, found := f.controller.podAssignment.Load(getPodKey(f.pod))
			f.g.Expect(found).To(gomega.BeTrue())
			f.g.Expect(state.activeEgressIPs[f.one.Name]).NotTo(gomega.BeNil(), "retain the applied assignment for %s", f.one.Name)
			f.g.Expect(state.activeEgressIPs[f.one.Name].statusMap).To(gomega.Equal(statusMap{
				updated.Status.Items[0]: "",
				updated.Status.Items[1]: "",
			}), "retain the applied IPv4 and IPv6 statuses")
		})
	}
}

func TestSelectiveStaleStatusCleanupContinuesAfterFailure(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "dual-stack")
	remote := f.node.DeepCopy()
	remote.Name = "second-egress-node"
	remote.Annotations[util.OvnTransitSwitchPortAddr] = `{"ipv4":"100.88.0.3/16","ipv6":"fd97::3/64"}`
	f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the second egress node")
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe node locality")
	original := f.one.DeepCopy()
	original.Status.Items = append(original.Status.Items, eipv1.EgressIPStatusItem{Node: remote.Name, EgressIP: "2001:db8:1::19"})
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	f.g.Expect(owners.Update(original)).To(gomega.Succeed(), "cache the two original statuses")
	f.g.Expect(f.controller.reconcileEgressIP(nil, original)).To(gomega.Succeed(), "program both families")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(2), "install one policy per family")
	f.assertServedPodIPs(f.podIPs)
	moved := original.DeepCopy()
	moved.Status.Items[0].Node, moved.Status.Items[1].Node = moved.Status.Items[1].Node, moved.Status.Items[0].Node
	f.g.Expect(owners.Update(moved)).To(gomega.Succeed(), "observe both moves from the pod event")
	reconcile := func() error {
		return f.controller.addPodEgressIPAssignmentsWithLock(f.network, moved, moved.Status.Items,
			getEgressIPPktMark(moved.Name, moved.Annotations), f.pod, nil)
	}
	f.controller.nbClient = &blockedTrafficWithdrawal{Client: f.nb, fail: true, once: true}
	f.g.Expect(reconcile()).To(gomega.MatchError(gomega.ContainSubstring("injected owner withdrawal failure")))
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(gomega.HaveField("Match", gomega.HavePrefix("ip4.src == "))), "remove the IPv6 rule without installing either replacement")
	f.assertServedPodIPs(f.podIPs[:1])
	f.controller.addressSetFactory = &failingTrafficAddressSets{AddressSetFactory: f.addressSets, failDelete: true}
	f.g.Expect(reconcile()).To(gomega.MatchError(gomega.ContainSubstring("injected served-pod deletion failure")), "fail address cleanup after the last status is withdrawn")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "withdraw the last stale reroute before restoring either status")
	f.assertServedPodIPs(f.podIPs[:1])
	f.controller.nbClient = rejectIPv4RerouteInsert{Client: f.nb}
	f.g.Expect(reconcile()).To(gomega.MatchError(gomega.ContainSubstring("injected IPv4 reroute insert failure")), "retry membership cleanup even though the old status is gone")
	f.assertServedPodIPs(f.podIPs[1:])
	f.controller.nbClient = f.nb
	f.g.Expect(reconcile()).To(gomega.Succeed(), "program the last replacement status")
	f.assertServedPodIPs(f.podIPs)
	state, found := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(found).To(gomega.BeTrue(), "retain the moved owner's pod assignment")
	assignment := state.activeEgressIPs[moved.Name]
	f.g.Expect(assignment).NotTo(gomega.BeNil(), "retain the applied state for %s", moved.Name)
	f.g.Expect(assignment.statusMap).To(gomega.Equal(statusMap{moved.Status.Items[0]: "", moved.Status.Items[1]: ""}))
}

func TestSelectiveFirstAssignmentSkipsAddressWithdrawal(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.restartNetwork()
	state, exists := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(exists).To(gomega.BeTrue(), "startup cached the pod's catch-all standby")
	f.g.Expect(state.activeEgressIPs).To(gomega.BeEmpty(), "the pod has no applied assignments")

	failure := &failingTrafficAddressSets{AddressSetFactory: f.addressSets, failDelete: true}
	f.controller.addressSetFactory = failure
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "program the first selective assignment without withdrawing membership")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1), "install selective steering")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.HaveLen(1), "install selective SNAT")
	f.g.Expect(failure.failDelete).To(gomega.BeTrue(), "leave the unused deletion failure armed")
	f.assertServedPodIPs(f.podIPs)
}

func TestSelectiveWithdrawnPodIPCleanupWithNoAssignment(t *testing.T) {
	for _, event := range []string{"owner update", "pod replay"} {
		t.Run(event, func(t *testing.T) {
			f := newSelectiveEgressFixture(t, "default", "IPv4")
			owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
			for _, peer := range []*eipv1.EgressIP{f.two, f.fallback} {
				f.g.Expect(owners.Delete(peer)).To(gomega.Succeed(), "isolate the owner under test")
			}
			f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "program the original status")
			f.assertServedPodIPs(f.podIPs)
			moved := f.one.DeepCopy()
			moved.Status.Items[0].Node = "replacement-egress-node"
			f.g.Expect(owners.Update(moved)).To(gomega.Succeed(), "observe the replacement status")
			f.controller.addressSetFactory = &failingTrafficAddressSets{AddressSetFactory: f.addressSets, failDelete: true}
			f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(
				gomega.MatchError(gomega.ContainSubstring("injected served-pod deletion failure")), "fail cleanup after withdrawing the original status")
			f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "leave neither status installed")
			f.assertServedPodIPs(f.podIPs)

			unassigned := moved.DeepCopy()
			unassigned.Status.Items = nil
			f.g.Expect(owners.Update(unassigned)).To(gomega.Succeed(), "withdraw the replacement before it is installed")
			var err error
			if event == "owner update" {
				err = f.controller.reconcileEgressIP(moved, unassigned)
			} else {
				err = f.controller.reconcileEgressIPPod(nil, f.pod)
			}
			f.g.Expect(err).NotTo(gomega.HaveOccurred(), "complete the pending cleanup on %s", event)
			f.assertServedPodIPs(nil)
		})
	}
}

func TestSelectivePodIPReplacementCleansUpAfterPartialWithdrawal(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "dual-stack")
	owner := f.one.DeepCopy()
	f.addIPv6Status(owner)
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(owner)).To(gomega.Succeed(), "cache both assigned statuses")
	f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "install both original families")
	f.assertServedPodIPs(f.podIPs)

	pod := f.pod.DeepCopy()
	newIPs := ovntest.MustParseIPNets("10.128.0.19/24", "fd10::19/64")
	var err error
	pod.Annotations, err = util.MarshalPodAnnotation(nil, &util.PodAnnotation{IPs: newIPs, MAC: f.mac, Role: types.NetworkRolePrimary}, f.nadKey)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "replace both pod source addresses")
	f.portCache.add(pod, "", f.nadKey, f.network.GetNetworkName(), "", f.mac, newIPs)
	apply := func() error {
		return f.controller.addPodEgressIPAssignmentsWithLock(f.network, owner, owner.Status.Items, getEgressIPPktMark(owner.Name, owner.Annotations), pod, nil)
	}
	f.controller.nbClient = &blockedTrafficWithdrawal{Client: f.nb, fail: true, once: true}
	f.g.Expect(apply()).To(gomega.MatchError(gomega.ContainSubstring("injected owner withdrawal failure")), "block only the IPv4 withdrawal")
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(gomega.HaveField("Match", gomega.HavePrefix("ip4.src == "+f.podIPs[0].IP.String()))),
		"keep only the failed IPv4 withdrawal installed")
	f.assertServedPodIPs(f.podIPs[:1])
	f.g.Expect(apply()).To(gomega.Succeed(), "install the replacement sources after cleanup")
	f.assertServedPodIPs(newIPs)
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(
		gomega.HaveField("Match", gomega.HavePrefix("ip4.src == "+newIPs[0].IP.String()+" && ")),
		gomega.HaveField("Match", gomega.HavePrefix("ip6.src == "+newIPs[1].IP.String()+" && ")),
	), "replace both installed reroute sources")
}

func TestStartupSelectiveOwnerWithoutRowsIsNotStandby(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	unassigned := f.one.DeepCopy()
	unassigned.Status.Items = nil
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(unassigned)).To(gomega.Succeed(), "cache a selective owner without an assigned address")
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	f.restartNetwork()
	state, found := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(found).To(gomega.BeTrue(), "reconstruct the catch-all standby")
	f.g.Expect(state.standbyEgressIPNames).To(gomega.Equal(sets.New(f.fallback.Name)), "only catch-alls can be in standby")
	f.g.Expect(state.activeEgressIPs).To(gomega.BeEmpty(), "no owner has installed rows yet")
}

func TestSelectiveInvalidPodSelectorWithNamespaceChangeWithdrawsOwner(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "program all three owners")
	f.assertOwners(3)
	invalid := f.one.DeepCopy()
	invalid.Spec.NamespaceSelector.MatchLabels = map[string]string{corev1.LabelMetadataName: "elsewhere"}
	invalid.Spec.PodSelector.MatchLabels = map[string]string{"app": "invalid value"}
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(invalid)).To(gomega.Succeed(), "cache the combined selector edit")
	f.g.Expect(f.controller.reconcileEgressIP(f.one, invalid)).To(
		gomega.MatchError(gomega.ContainSubstring("invalid new podSelector")))
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "withdraw the invalid owner's old policy before returning the error")
	f.g.Expect(libovsdbops.FindNATsWithPredicate(f.nb, func(n *nbdb.NAT) bool {
		owner, _ := getEIPLRPObjK8MetaData(n.ExternalIDs)
		return owner == f.one.Name
	})).To(gomega.BeEmpty(), "withdraw the invalid owner's old SNAT")
	f.assertOwners(2)
}

func TestSelectiveWithdrawalContinuesAfterNetworkFailure(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	nad := &nadapi.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: "blue", Name: "blue"}, Spec: nadapi.NetworkAttachmentDefinitionSpec{
		Config: `{"cniVersion":"0.4.0","type":"ovn-k8s-cni-overlay","name":"blue","netAttachDefName":"blue/blue","topology":"layer3","role":"primary","subnets":"20.128.0.0/16"}`,
	}}
	network, err := util.ParseNADInfo(nad)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "parse the second network")
	f.networkManager.PrimaryNetworks[nad.Namespace] = network
	f.networkManager.NADNetworks["blue/blue"] = network
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nad.Namespace, Labels: map[string]string{corev1.LabelMetadataName: nad.Namespace}}}
	f.g.Expect(f.watchFactory.NamespaceCoreInformer().Informer().GetStore().Add(namespace)).To(gomega.Succeed(), "cache the second namespace")
	pod := ovntest.NewPodWithLabels(nad.Namespace, "pod", f.node.Name, "20.128.0.10", f.pod.Labels)
	ips := ovntest.MustParseIPNets("20.128.0.10/24")
	pod.Annotations, err = util.MarshalPodAnnotation(nil, &util.PodAnnotation{IPs: ips, MAC: f.mac, Role: types.NetworkRolePrimary}, "blue/blue")
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "annotate the second network pod")
	f.g.Expect(f.watchFactory.PodCoreInformer().Informer().GetStore().Add(pod)).To(gomega.Succeed(), "cache the second pod")
	f.portCache.add(pod, "", "blue/blue", network.GetNetworkName(), "", f.mac, ips)
	router := &nbdb.LogicalRouter{Name: network.GetNetworkScopedClusterRouterName()}
	gateway := &nbdb.LogicalRouter{Name: network.GetNetworkScopedGWRouterName(f.node.Name)}
	f.g.Expect(libovsdbops.CreateOrUpdateLogicalRouter(f.nb, router)).To(gomega.Succeed(), "create the second cluster router")
	f.g.Expect(libovsdbops.CreateOrUpdateLogicalRouter(f.nb, gateway)).To(gomega.Succeed(), "create the second gateway")
	f.g.Expect(libovsdbops.CreateOrUpdateLogicalRouterPort(f.nb, gateway,
		&nbdb.LogicalRouterPort{Name: types.GWRouterToJoinSwitchPrefix + gateway.Name, Networks: []string{f.joinIP}}, nil)).
		To(gomega.Succeed(), "install the second gateway's join port")
	f.controller.ensureNetworkPending(network.GetNetworkName())
	f.g.Expect(f.controller.SyncNetworkReady(network.GetNetworkName())).To(gomega.Succeed(), "register the second network")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "apply the owner across both networks")
	reroutes := func() []*nbdb.LogicalRouterPolicy {
		rows, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(f.nb, func(p *nbdb.LogicalRouterPolicy) bool {
			name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
			return name == f.one.Name && isEgressIPReroutePriority(p.Priority)
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read this owner's reroutes across networks")
		return rows
	}
	f.g.Expect(reroutes()).To(gomega.HaveLen(2), "program one reroute per network")
	invalid := f.one.DeepCopy()
	invalid.Spec.NamespaceSelector.MatchLabels = map[string]string{corev1.LabelMetadataName: "elsewhere"}
	invalid.Spec.PodSelector.MatchLabels = map[string]string{"app": "invalid value"}
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(invalid)).To(gomega.Succeed(), "cache the invalid edit")
	f.controller.nbClient = &blockedTrafficWithdrawal{Client: f.nb, fail: true, once: true}
	f.g.Expect(f.controller.reconcileEgressIP(f.one, invalid)).To(gomega.MatchError(gomega.ContainSubstring("injected owner withdrawal failure")))
	f.g.Expect(reroutes()).To(gomega.HaveLen(1), "withdraw the healthy network despite the first failure")
	f.g.Expect(f.controller.reconcileEgressIP(f.one, invalid)).To(gomega.MatchError(gomega.ContainSubstring("invalid new podSelector")))
	f.g.Expect(reroutes()).To(gomega.BeEmpty(), "withdraw the failed network on retry")
}

func TestTrafficClassUnchangedAssignments(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "reconcile all owners for the pod")
	f.assertOwners(3)
	f.restartNetwork()
	policies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(f.nb, func(*nbdb.LogicalRouterPolicy) bool { return true })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list policies before repeated class events")
	nats, err := libovsdbops.FindNATsWithPredicate(f.nb, func(*nbdb.NAT) bool { return true })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list NATs before repeated class events")
	// Initial class notifications and repeated events must preserve applied rows, including UUIDs.
	for _, class := range []*trafficv1.TrafficClass{f.class, f.peerClass, f.class} {
		f.g.Expect(f.controller.reconcileTrafficClass(class)).To(gomega.Succeed(), "apply TrafficClass selection changes")
	}
	afterPolicies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(f.nb, func(*nbdb.LogicalRouterPolicy) bool { return true })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list policies after repeated class events")
	f.g.Expect(afterPolicies).To(gomega.ConsistOf(policies))
	afterNATs, err := libovsdbops.FindNATsWithPredicate(f.nb, func(*nbdb.NAT) bool { return true })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list NATs after repeated class events")
	f.g.Expect(afterNATs).To(gomega.ConsistOf(nats))
}

func TestTrafficClassRelevantUpdates(t *testing.T) {
	old := &trafficv1.TrafficClass{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"traffic": "one"}},
		Spec:       trafficv1.TrafficClassSpec{Matches: []trafficv1.TrafficMatch{{DestinationCIDR: "192.0.2.0/24"}}},
	}
	for _, tc := range []struct {
		name   string
		update func(*trafficv1.TrafficClass)
		equal  bool
	}{
		{"unchanged", func(*trafficv1.TrafficClass) {}, true},
		{"annotations", func(c *trafficv1.TrafficClass) { c.Annotations = map[string]string{"note": "new"} }, true},
		{"labels", func(c *trafficv1.TrafficClass) { c.Labels["traffic"] = "two" }, false},
		{"matches", func(c *trafficv1.TrafficClass) { c.Spec.Matches[0].DestinationCIDR = "203.0.113.0/24" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated := old.DeepCopy()
			tc.update(updated)
			if changed := trafficClassChanged(old, updated); changed == tc.equal {
				t.Fatalf("TrafficClass changed = %v, want %v", changed, !tc.equal)
			}
		})
	}
}

// Block an address-set operation after the class handler has listed all EgressIPs.
type blockingTrafficAddressSets struct {
	addressset.AddressSetFactory
	first   atomic.Bool
	entered chan string
	release chan struct{}
}

func (f *blockingTrafficAddressSets) NewAddressSet(ids *libovsdbops.DbObjectIDs, addresses []string) (addressset.AddressSet, error) {
	if f.first.CompareAndSwap(false, true) {
		owner, _, _ := strings.Cut(strings.TrimPrefix(ids.GetObjectID(libovsdbops.ObjectNameKey), egressIPDestinationNetworksPrefix), "/")
		f.entered <- owner
		<-f.release
	}
	return f.AddressSetFactory.NewAddressSet(ids, addresses)
}

func TestSelectiveTrafficClassConcurrentEgressIPUpdate(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleted=%t", deleted), func(t *testing.T) {
			g := gomega.NewWithT(t)
			g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "prepare test configuration")
			t.Cleanup(func() { _ = config.PrepareTestConfig() })
			config.OVNKubernetesFeature.EnableEgressIP = true
			config.OVNKubernetesFeature.EnableTrafficClass = true
			clients := util.GetOVNClientset().GetOVNKubeControllerClientset()
			wf, err := factory.NewOVNKubeControllerWatchFactory(clients, "node")
			g.Expect(err).NotTo(gomega.HaveOccurred(), "create the controller watch factory")
			t.Cleanup(wf.Shutdown)
			owners := map[string]*eipv1.EgressIP{}
			for _, name := range []string{"one", "two"} {
				owner := &eipv1.EgressIP{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: eipv1.EgressIPSpec{TrafficSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"traffic": "old"}}}}
				owners[name] = owner
				g.Expect(wf.EgressIPInformer().Informer().GetStore().Add(owner)).To(gomega.Succeed(), "cache the test EgressIP")
			}
			class := &trafficv1.TrafficClass{ObjectMeta: metav1.ObjectMeta{Name: "old", Labels: map[string]string{"traffic": "old"}}, Spec: trafficv1.TrafficClassSpec{Matches: []trafficv1.TrafficMatch{{DestinationCIDR: "192.0.2.0/24"}}}}
			newClass := class.DeepCopy()
			newClass.Name, newClass.Labels = "new", map[string]string{"traffic": "new"}
			newClass.Spec.Matches[0].DestinationCIDR = "203.0.113.0/24"
			for _, class := range []*trafficv1.TrafficClass{class, newClass} {
				g.Expect(wf.TrafficClassInformer().Informer().GetStore().Add(class)).To(gomega.Succeed(), "cache the test TrafficClass")
			}
			nb, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{}, nil)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "create the northbound test database")
			t.Cleanup(cleanup.Cleanup)
			asf := &blockingTrafficAddressSets{AddressSetFactory: addressset.NewOvnAddressSetFactory(nb, true, false), entered: make(chan string, 1), release: make(chan struct{})}
			e := NewEIPController(nb, &kube.KubeOVN{EIPClient: clients.EgressIPClient}, wf, record.NewFakeRecorder(10), nil, &networkmanager.FakeNetworkManager{}, asf, nil, true, false, "node", types.DefaultNetworkControllerName)
			t.Cleanup(e.StopNADReconciler)
			var release sync.Once
			var handlers sync.WaitGroup
			t.Cleanup(func() {
				release.Do(func() { close(asf.release) })
				stopped := make(chan struct{})
				go func() { handlers.Wait(); close(stopped) }()
				g.Eventually(stopped, 5*time.Second).Should(gomega.BeClosed(), "TrafficClass handlers did not stop")
			})
			done := make(chan error, 1)
			handlers.Add(1)
			go func() {
				defer handlers.Done()
				done <- e.reconcileTrafficClass(class)
			}()
			var blocked string
			g.Eventually(asf.entered, 5*time.Second).Should(gomega.Receive(&blocked))
			name := "one"
			if blocked == name {
				name = "two"
			}
			old := owners[name]
			var updated *eipv1.EgressIP
			if deleted {
				g.Expect(wf.EgressIPInformer().Informer().GetStore().Delete(old)).To(gomega.Succeed(), "remove the cached EgressIP")
			} else {
				updated = old.DeepCopy()
				updated.Spec.TrafficSelector = &metav1.LabelSelector{MatchLabels: newClass.Labels}
				g.Expect(wf.EgressIPInformer().Informer().GetStore().Update(updated)).To(gomega.Succeed(), "update the cached EgressIP")
			}
			competing := make(chan error, 1)
			handlers.Go(func() { competing <- e.reconcileEgressIP(old, updated) })
			g.Eventually(competing, 5*time.Second).Should(gomega.Receive(gomega.Succeed()), "reconcile the competing EgressIP while the class handler is blocked")
			release.Do(func() { close(asf.release) })
			g.Eventually(done, 5*time.Second).Should(gomega.Receive(gomega.Succeed()))
			if deleted {
				rows, err := libovsdbops.FindAddressSetsWithPredicate(nb, func(as *nbdb.AddressSet) bool {
					setName := as.ExternalIDs[libovsdbops.ObjectNameKey.String()]
					return as.ExternalIDs[libovsdbops.OwnerControllerKey.String()] == e.controllerName &&
						(setName == egressIPDestinationNetworksPrefix+name || strings.HasPrefix(setName, egressIPDestinationNetworksPrefix+name+"/"))
				})
				g.Expect(err).NotTo(gomega.HaveOccurred(), "find the deleted owner destination sets after the race")
				g.Expect(rows).To(gomega.BeEmpty(), "deleted owner was recreated by stale class work")
				_, cached := e.trafficMatches.Load(name)
				g.Expect(cached).To(gomega.BeFalse(), "discard the retired owner traffic snapshot")
			} else {
				traffic, ok := e.trafficMatches.Load(name)
				g.Expect(ok).To(gomega.BeTrue(), "retain the current owner's staged set")
				ids := getEgressIPDestNetworksAddrSetDbIDs(traffic.(egressTrafficMatches).addressSetName, e.controllerName)
				as, err := asf.GetAddressSet(ids)
				g.Expect(err).NotTo(gomega.HaveOccurred(), "get the updated owner destination set after the race")
				v4, _ := as.GetAddresses()
				g.Expect(v4).To(gomega.Equal([]string{"203.0.113.0/24"}))
			}
		})
	}
}

type failingTrafficAddressSets struct {
	addressset.AddressSetFactory
	failAdd      bool
	failDelete   bool
	failNew      bool
	blockNew     atomic.Bool
	blockedOwner string
	failedStage  chan struct{}
}

func (f *failingTrafficAddressSets) NewAddressSet(ids *libovsdbops.DbObjectIDs, addresses []string) (addressset.AddressSet, error) {
	if f.blockNew.Load() && len(addresses) == 0 &&
		strings.HasPrefix(ids.GetObjectID(libovsdbops.ObjectNameKey), egressIPDestinationNetworksPrefix+f.blockedOwner+"/") {
		select {
		case f.failedStage <- struct{}{}:
		default:
		}
		return nil, fmt.Errorf("injected traffic address-set failure")
	}
	if f.failNew {
		f.failNew = false
		return nil, fmt.Errorf("injected traffic address-set failure")
	}
	return f.AddressSetFactory.NewAddressSet(ids, addresses)
}

func (f *failingTrafficAddressSets) GetAddressSet(ids *libovsdbops.DbObjectIDs) (addressset.AddressSet, error) {
	as, err := f.AddressSetFactory.GetAddressSet(ids)
	if err != nil {
		return nil, err
	}
	return &failingTrafficAddressSet{AddressSet: as, factory: f}, nil
}

type failingTrafficAddressSet struct {
	addressset.AddressSet
	factory *failingTrafficAddressSets
}

func (as *failingTrafficAddressSet) AddAddresses(addresses []string) error {
	if as.factory.failAdd {
		as.factory.failAdd = false
		return fmt.Errorf("injected served-pod address-set failure")
	}
	return as.AddressSet.AddAddresses(addresses)
}

func (as *failingTrafficAddressSet) DeleteAddresses(addresses []string) error {
	if as.factory.failDelete {
		as.factory.failDelete = false
		return fmt.Errorf("injected served-pod deletion failure")
	}
	return as.AddressSet.DeleteAddresses(addresses)
}

// Per-network startup must not prune destination sets still used by a pending network.
func TestPruneEgressTrafficPreservesReferencedSets(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "prepare test configuration")
	t.Cleanup(func() { _ = config.PrepareTestConfig() })
	config.OVNKubernetesFeature.EnableEgressIP = true
	config.OVNKubernetesFeature.EnableTrafficClass = true
	clients := util.GetOVNClientset().GetOVNKubeControllerClientset()
	wf, err := factory.NewOVNKubeControllerWatchFactory(clients, "node")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the controller watch factory")
	t.Cleanup(wf.Shutdown)
	nb, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{
		NBData: []libovsdbtest.TestData{&nbdb.LogicalRouter{Name: "pending-network"}},
	}, nil)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the northbound test database")
	t.Cleanup(cleanup.Cleanup)
	asf := addressset.NewOvnAddressSetFactory(nb, true, false)
	ids := getEgressIPDestNetworksAddrSetDbIDs("deleted-owner", types.DefaultNetworkControllerName)
	as, err := asf.NewAddressSet(ids, []string{"203.0.113.0/24"})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the destination address set")
	v4, _ := as.GetASHashNames()
	policy := &nbdb.LogicalRouterPolicy{Priority: types.EgressIPSelectiveReroutePriority, Match: "ip4.dst == $" + v4, Action: nbdb.LogicalRouterPolicyActionAllow}
	ops, err := libovsdbops.CreateOrUpdateLogicalRouterPolicyWithPredicateOps(nb, nil, "pending-network", policy, func(p *nbdb.LogicalRouterPolicy) bool {
		return p.Match == policy.Match
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "stage the pending network policy")
	_, err = libovsdbops.TransactAndCheck(nb, ops)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "publish the pending network policy")
	e := NewEIPController(nb, &kube.KubeOVN{EIPClient: clients.EgressIPClient}, wf, record.NewFakeRecorder(10), nil, &networkmanager.FakeNetworkManager{}, asf, nil, true, false, "node", types.DefaultNetworkControllerName)
	t.Cleanup(e.StopNADReconciler)
	e.trafficMatches.Store("deleted-owner", egressTrafficMatches{v4: "ip4.dst == $" + v4})
	g.Expect(e.deleteEgressTraffic("deleted-owner")).To(gomega.Succeed(), "retire the deleted owner traffic matches")
	_, cached := e.trafficMatches.Load("deleted-owner")
	g.Expect(cached).To(gomega.BeFalse(), "discard the deleted owner traffic snapshot")
	g.Expect(e.pruneEgressTraffic("")).To(gomega.Succeed(), "prune unreferenced destination sets")
	sets, err := libovsdbops.FindAddressSetsWithPredicate(nb, func(a *nbdb.AddressSet) bool { return a.Name == v4 })
	g.Expect(err).NotTo(gomega.HaveOccurred(), "find the destination set while still referenced")
	g.Expect(sets).To(gomega.HaveLen(1))
	g.Expect(libovsdbops.DeleteLogicalRouterPoliciesWithPredicate(nb, "pending-network", func(p *nbdb.LogicalRouterPolicy) bool {
		return p.Match == policy.Match
	})).To(gomega.Succeed(), "remove the pending network policy reference")
	g.Expect(e.pruneEgressTraffic("")).To(gomega.Succeed(), "prune unreferenced destination sets")
	sets, err = libovsdbops.FindAddressSetsWithPredicate(nb, func(a *nbdb.AddressSet) bool { return a.Name == v4 })
	g.Expect(err).NotTo(gomega.HaveOccurred(), "find the destination set after removing references")
	g.Expect(sets).To(gomega.BeEmpty())
}

func TestEgressRerouteInsertionPreservesConcurrentRemoval(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "program the starting reroute policies")
	g := f.g
	policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
		return p.ExternalIDs[libovsdbops.ObjectNameKey.String()] == f.one.Name+"_"+f.pod.Namespace+"/"+f.pod.Name
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "find the owner policy before staging a nexthop")
	g.Expect(policies).To(gomega.HaveLen(1))
	policy := policies[0]
	// Keep one other hop so status cleanup mutates the existing row rather than deletes it.
	policy.Nexthops = []string{"100.64.0.2", "100.64.0.3"}
	ops, err := libovsdbops.UpdateLogicalRouterPoliciesOps(f.nb, nil, policy)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "stage the initial nexthops")
	_, err = libovsdbops.TransactAndCheck(f.nb, ops)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "publish the initial nexthops")
	traffic, err := f.controller.egressTrafficMatchesFor(f.one)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "get owner traffic for nexthop insertion")
	ops, err = f.controller.createReroutePolicyOps(f.network, nil, f.podIPs, f.one.Status.Items[0], "", f.one.Name,
		"100.64.0.4", f.router, f.pod.Namespace, f.pod.Name, traffic.v4)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "stage insertion of a new nexthop")
	removeOps, err := libovsdbops.DeleteNextHopsFromLogicalRouterPolicyOps(f.nb, nil, f.router, policies, "100.64.0.2")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "stage concurrent nexthop removal")
	_, err = libovsdbops.TransactAndCheck(f.nb, removeOps)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "publish concurrent nexthop removal")
	_, err = libovsdbops.TransactAndCheck(f.nb, ops)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "publish the staged nexthop insertion")
	g.Eventually(func() []string {
		current, lookupErr := libovsdbops.GetLogicalRouterPolicy(f.nb, &nbdb.LogicalRouterPolicy{UUID: policy.UUID})
		g.Expect(lookupErr).NotTo(gomega.HaveOccurred(), "read the policy after concurrent mutations")
		return current.Nexthops
	}, "5s").Should(gomega.ConsistOf("100.64.0.3", "100.64.0.4"))
}

func TestEgressRerouteInsertionPreservesManagementPortMark(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	owner := f.fallback
	addNextHop := func(hop, mark string) *nbdb.LogicalRouterPolicy {
		ops, err := f.controller.createReroutePolicyOps(f.network, nil, f.podIPs, owner.Status.Items[0], mark, owner.Name,
			hop, f.router, f.pod.Namespace, f.pod.Name, "")
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage reroute via %s", hop)
		_, err = libovsdbops.TransactAndCheck(f.nb, ops)
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "install reroute via %s", hop)
		policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
			name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
			return name == owner.Name
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the installed owner policy")
		f.g.Expect(policies).To(gomega.HaveLen(1))
		return policies[0]
	}
	policy := addNextHop("100.88.0.2", "")
	f.g.Expect(policy.Options).NotTo(gomega.HaveKey("pkt_mark"), "a remote-only policy has no management-port mark")
	addNextHop("10.128.0.2", types.EgressIPSecondaryInterfaceMark)
	policy = addNextHop("100.88.0.3", "")
	f.g.Expect(policy.Nexthops).To(gomega.ConsistOf("100.88.0.2", "10.128.0.2", "100.88.0.3"))
	f.g.Expect(policy.Options["pkt_mark"]).To(gomega.Equal(types.EgressIPSecondaryInterfaceMark), "another remote hop preserves the local management-port mark")
}

type failingEgressStatusClient struct {
	libovsdbclient.Client
	fail         bool
	transactions int
}

func (c *failingEgressStatusClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	c.transactions++
	if c.fail {
		c.fail = false
		return nil, fmt.Errorf("injected status deletion failure")
	}
	return c.Client.Transact(ctx, ops...)
}

func TestEgressStatusDeletionContinuesAfterFailure(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	remote := f.node.DeepCopy()
	remote.Name = "remote"
	remote.Annotations["k8s.ovn.org/node-transit-switch-port-ifaddr"] = `{"ipv4":"100.88.0.3/16"}`
	f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the remote egress node")
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe the remote egress node")
	updated := f.one.DeepCopy()
	updated.Status.Items = append(updated.Status.Items, eipv1.EgressIPStatusItem{Node: remote.Name, EgressIP: "198.51.100.13"})
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(updated)).To(gomega.Succeed(), "assign a second egress node")
	f.g.Expect(f.controller.reconcileEgressIP(nil, updated)).To(gomega.Succeed(), "program both egress statuses")
	state, found := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(found).To(gomega.BeTrue(), "find the pod with both applied statuses")
	assignment := state.activeEgressIPs[f.one.Name]
	f.g.Expect(assignment).NotTo(gomega.BeNil(), "find the applied owner %s", f.one.Name)
	f.g.Expect(assignment.egressStatuses.statusMap).To(gomega.HaveLen(2), "apply both statuses before deletion")
	client := &failingEgressStatusClient{Client: f.nb, fail: true}
	f.controller.nbClient = client
	remove := func() error {
		return f.controller.podAssignment.DoWithLock(getPodKey(f.pod), func(string) error {
			return f.controller.deletePodEgressIPAssignmentStatuses(f.network, updated.Name, updated.Status.Items, f.pod, assignment)
		})
	}
	f.g.Expect(remove()).To(gomega.MatchError(gomega.ContainSubstring("injected status deletion failure")), "report the failed status while cleaning the independent one")
	f.g.Expect(client.transactions).To(gomega.Equal(2), "attempt both statuses despite the first failure")
	f.g.Expect(assignment.egressStatuses.statusMap).To(gomega.Equal(statusMap{updated.Status.Items[0]: ""}), "retain only the failed status for retry")
	policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
		name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
		return name == updated.Name && isEgressIPReroutePriority(p.Priority)
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list the owner policies after partial cleanup")
	f.g.Expect(policies).To(gomega.HaveLen(1), "retain the failed status policy")
	f.g.Expect(policies[0].Nexthops).To(gomega.ConsistOf("100.64.0.2"), "remove the successful remote status nexthop")
	f.g.Expect(remove()).To(gomega.Succeed(), "retry the failed status")
	f.g.Expect(client.transactions).To(gomega.Equal(3), "retry only the status that failed")
	f.g.Expect(assignment.egressStatuses.statusMap).To(gomega.BeEmpty(), "clear statuses after successful retry")
	f.g.Expect(f.reroutes(updated.Name)).To(gomega.BeEmpty(), "remove the last reroute after successful retry")
}

// Reject cleanup transactions while allowing a replacement destination set to be staged.
type blockedTrafficWithdrawal struct {
	libovsdbclient.Client
	fail bool
	once bool
}

func (c *blockedTrafficWithdrawal) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	for _, op := range ops {
		if c.fail && op.Op == ovsdb.OperationDelete && (op.Table == "NAT" || op.Table == "Logical_Router_Policy") {
			if c.once {
				c.fail = false
			}
			return nil, fmt.Errorf("injected owner withdrawal failure")
		}
	}
	return c.Client.Transact(ctx, ops...)
}

func TestSelectiveCIDREditPreservesLiveMatchesUntilWithdrawal(t *testing.T) {
	for _, family := range []string{"IPv4", "IPv6"} {
		for _, startup := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/startup=%t", family, startup), func(t *testing.T) {
				f := newSelectiveEgressFixture(t, "default", family)
				// Start with disjoint CIDR-only sets referenced by both owners' live rules.
				oldCIDR := "198.18.0.0/24"
				if f.ipv6 {
					oldCIDR = "2001:db8:ffff::/64"
				}
				original := f.peerClass.DeepCopy()
				original.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: oldCIDR}}
				f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Update(original)).To(gomega.Succeed(), "cache disjoint destination CIDRs")
				f.g.Expect(f.controller.reconcileTrafficClass(original)).To(gomega.Succeed(), "prepare the disjoint peer")
				f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "program all three owners")
				oldTraffic, err := f.controller.egressTrafficMatchesFor(f.two)
				f.g.Expect(err).NotTo(gomega.HaveOccurred(), "capture the live peer match")
				oldIDs := f.destinationSetIDs(f.two.Name)
				oldSet, err := f.addressSets.GetAddressSet(oldIDs)
				f.g.Expect(err).NotTo(gomega.HaveOccurred(), "capture the live peer destinations")
				peerPolicy := func(p *nbdb.LogicalRouterPolicy) bool {
					owner, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
					return owner == f.two.Name
				}
				peerNAT := func(n *nbdb.NAT) bool {
					owner, _ := getEIPLRPObjK8MetaData(n.ExternalIDs)
					return owner == f.two.Name
				}
				policies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(f.nb, peerPolicy)
				f.g.Expect(err).NotTo(gomega.HaveOccurred(), "capture live peer policies")
				nats, err := libovsdbops.FindNATsWithPredicate(f.nb, peerNAT)
				f.g.Expect(err).NotTo(gomega.HaveOccurred(), "capture live peer NATs")
				f.g.Expect(policies).NotTo(gomega.BeEmpty(), "exercise a live peer policy")
				f.g.Expect(nats).NotTo(gomega.BeEmpty(), "exercise live peer SNAT")
				overlapping := original.DeepCopy()
				overlapping.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: f.cidr}}
				f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Update(overlapping)).To(gomega.Succeed(), "make the peer overlap the older owner")
				failure := &blockedTrafficWithdrawal{Client: f.nb, fail: true}
				f.controller.nbClient = failure
				networkName := f.network.GetNetworkName()
				if startup {
					f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
					f.controller.UnregisterNetwork(networkName)
					f.controller.ensureNetworkPending(networkName)
				}
				reconcile := func() error {
					if startup {
						return f.controller.SyncNetworkReady(networkName)
					}
					return f.controller.reconcileTrafficClass(overlapping)
				}
				f.g.Expect(reconcile()).To(gomega.MatchError(gomega.ContainSubstring("injected owner withdrawal failure")), "hold the losing owner's live rules through a failed withdrawal")
				v4, v6 := oldSet.GetAddresses()
				f.g.Expect(append(v4, v6...)).To(gomega.Equal([]string{oldCIDR}), "live rules must retain the disjoint CIDR throughout the failed update")
				f.g.Expect(libovsdbops.FindLogicalRouterPoliciesWithPredicate(f.nb, peerPolicy)).
					To(gomega.ConsistOf(policies), "keep exactly the original peer policies after failed withdrawal")
				f.g.Expect(libovsdbops.FindNATsWithPredicate(f.nb, peerNAT)).
					To(gomega.ConsistOf(nats), "keep exactly the original peer NATs after failed withdrawal")
				staged, err := f.controller.egressTrafficMatchesFor(f.two)
				f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read staged peer matches")
				f.g.Expect(staged).NotTo(gomega.Equal(oldTraffic), "stage a distinct destination-set identity")
				failure.fail = false
				f.g.Expect(reconcile()).To(gomega.Succeed(), "complete conflict cleanup on retry")
				f.assertOwners(2)
				findRetired := func() ([]*nbdb.AddressSet, error) {
					return libovsdbops.FindAddressSetsWithPredicate(f.nb, libovsdbops.GetPredicate[*nbdb.AddressSet](oldIDs, nil))
				}
				if startup {
					f.g.Expect(f.controller.StartNetworkReconciler()).To(gomega.Succeed(), "process the queued destination-set cleanup")
					t.Cleanup(f.controller.StopNetworkReconciler)
					f.g.Eventually(findRetired, 5*time.Second).Should(gomega.BeEmpty(), "prune the old version after startup withdraws its live references")
				} else {
					f.g.Expect(findRetired()).To(gomega.BeEmpty(), "prune the old version after live withdrawal")
				}
			})
		}
	}
}
