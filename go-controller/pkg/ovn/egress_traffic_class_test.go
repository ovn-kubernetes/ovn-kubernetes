// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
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
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	eipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	trafficv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	addressset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/address_set"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/external_ids_syncer/logical_router_policy"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/retry"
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

	later := intermediate.DeepCopy()
	later.Labels = map[string]string{"traffic": "unmatched"}
	f.g.Expect(classes.Update(later)).To(gomega.Succeed(), "publish labels matching neither owner")
	oc.trafficClassHandler.OnUpdate(intermediate, later)
	failures.blockNew.Store(false)
	for _, owner := range []string{f.one.Name, f.two.Name} {
		f.g.Eventually(func() ([]*nbdb.LogicalRouterPolicy, error) { return findPolicies(owner) }, 5*time.Second).
			Should(gomega.BeEmpty(), "withdraw policies for owner %s after its class labels are gone", owner)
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

func TestSelectivePodReplayKeepsLocalHopWhenWithdrawnRemoteHopIsUnknown(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	nodes := f.watchFactory.NodeCoreInformer().Informer().GetStore()
	remote := f.node.DeepCopy()
	remote.Name = "remote-egress"
	remote.Annotations[util.OvnTransitSwitchPortAddr] = `{"ipv4":"100.88.0.3/16"}`
	f.g.Expect(nodes.Add(remote)).To(gomega.Succeed())
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed())
	owner := f.one.DeepCopy()
	owner.Status.Items = append(owner.Status.Items, eipv1.EgressIPStatusItem{Node: remote.Name, EgressIP: "198.51.100.19"})
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	f.g.Expect(owners.Update(owner)).To(gomega.Succeed())
	f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "install both local and remote hops")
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
	node := f.node.DeepCopy()
	node.Name = "remote-egress"
	node.Annotations[util.OvnTransitSwitchPortAddr] = `{"ipv4":"100.88.0.3/16"}`
	f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(node)).To(gomega.Succeed(), "cache the remote egress node")
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe the remote egress node")
	owner := f.one.DeepCopy()
	remote := eipv1.EgressIPStatusItem{Node: node.Name, EgressIP: "198.51.100.19"}
	local := owner.Status.Items[0]
	owner.Status.Items = append(owner.Status.Items, remote)
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(owner)).To(gomega.Succeed())
	f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed())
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
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(2), "install both reroutes")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ContainElement(rules[0]), "retain the first reroute through recovery")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.ContainElement(nats[0]), "retain the first SNAT through recovery")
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

func TestSelectiveOwnerLeavesCatchAllStandbyList(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	key := getPodKey(f.pod)
	state := &podAssignmentState{
		activeEgressIPs:      map[string]*podEgressIPAssignment{},
		standbyEgressIPNames: sets.New(f.one.Name),
	}
	f.controller.podAssignment.Store(key, state)
	promote := func() error {
		return f.controller.podAssignment.DoWithLock(key, func(key string) error {
			return f.controller.addStandByEgressIPAssignment(f.network, key, state)
		})
	}
	f.g.Expect(promote()).To(gomega.Succeed(), "skip a standby whose cached spec now selects traffic")
	f.g.Expect(state.activeEgressIPs).To(gomega.BeEmpty(), "leave selective programming to the owner reconciliation")
	f.g.Expect(state.standbyEgressIPNames).To(gomega.BeEmpty(), "discard the stale standby entry")

	state.standbyEgressIPNames.Insert(f.fallback.Name)
	f.g.Expect(promote()).To(gomega.Succeed(), "promote an ordinary catch-all standby")
	f.assertOwners(1)
}

func TestSelectivePeerIgnoresRemoteCachedMatch(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	classes := f.watchFactory.TrafficClassInformer().Informer().GetStore()
	wide, peer := f.class.DeepCopy(), f.peerClass.DeepCopy()
	wide.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.0/24"}}
	peer.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.128/25"}}
	for _, class := range []*trafficv1.TrafficClass{wide, peer} {
		f.g.Expect(classes.Update(class)).To(gomega.Succeed(), "cache the original class %s", class.Name)
	}
	remote := f.node.DeepCopy()
	remote.Name = "remote-node"
	f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the remote node")
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "load node locality")
	pod := f.pod.DeepCopy()
	pod.Spec.NodeName = remote.Name
	f.g.Expect(f.watchFactory.PodCoreInformer().Informer().GetStore().Update(pod)).To(gomega.Succeed(), "move the pod to the remote node")
	owner := f.one.DeepCopy()
	owner.Status.Items[0].Node = remote.Name
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(owner)).To(gomega.Succeed(), "assign the older owner outside this zone")
	f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "cache the remote match")
	state, found := f.controller.podAssignment.Load(getPodKey(pod))
	f.g.Expect(found).To(gomega.BeTrue(), "find cached state for the remote pod")
	f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(owner.Name), "the remote owner has cached traffic")
	f.g.Expect(state.activeEgressIPs[owner.Name].statusMap).To(gomega.BeEmpty(), "the remote owner has no local rules")
	narrow := wide.DeepCopy()
	narrow.Spec.Matches[0].DestinationCIDR = "203.0.113.0/25"
	f.g.Expect(classes.Update(narrow)).To(gomega.Succeed(), "make the peer eligible while the old remote match is cached")
	f.g.Expect(f.controller.reconcileTrafficClass(peer)).To(gomega.Succeed(), "admit the locally assigned peer without waiting for the remote cache")
	state, found = f.controller.podAssignment.Load(getPodKey(pod))
	f.g.Expect(found).To(gomega.BeTrue(), "retain cached state after the peer is admitted")
	f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(f.two.Name), "track the newly applied peer")
	f.g.Expect(state.activeEgressIPs[f.two.Name].statusMap).To(gomega.HaveKey(f.two.Status.Items[0]), "install the peer's local status")
}

func TestSelectiveRemotePodTracksOnlyLocalStatuses(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	pod := f.movePodToRemoteNode()
	owner := f.one.DeepCopy()
	owner.Status.Items = append(owner.Status.Items, eipv1.EgressIPStatusItem{Node: pod.Spec.NodeName, EgressIP: "198.51.100.19"})
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	f.g.Expect(owners.Update(owner)).To(gomega.Succeed(), "assign one local and one remote status")
	f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "program the egress zone for the remote pod")
	checkLocalStatus := func() {
		state, found := f.controller.podAssignment.Load(getPodKey(pod))
		f.g.Expect(found).To(gomega.BeTrue(), "cache the remote pod with a local assignment")
		f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(owner.Name), "retain the owner with a local gateway hop")
		f.g.Expect(state.activeEgressIPs[owner.Name].statusMap).To(gomega.HaveLen(1), "exclude the remote-only status from the local cache")
		f.g.Expect(state.activeEgressIPs[owner.Name].statusMap).To(gomega.HaveKey(owner.Status.Items[0]), "retain the local status")
		f.g.Expect(f.reroutes(owner.Name)).To(gomega.HaveLen(1), "retain the local reroute")
	}
	checkLocalStatus()
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	f.restartNetwork()
	checkLocalStatus()
	remoteOnly := owner.DeepCopy()
	remoteOnly.Status.Items = remoteOnly.Status.Items[1:]
	f.g.Expect(owners.Update(remoteOnly)).To(gomega.Succeed(), "withdraw the local status")
	f.g.Expect(f.controller.reconcileEgressIP(owner, remoteOnly)).To(gomega.Succeed(), "remove the only status this zone serves")
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.BeEmpty(), "remove the local reroute")
	if state, found := f.controller.podAssignment.Load(getPodKey(pod)); found {
		f.g.Expect(state.activeEgressIPs).NotTo(gomega.HaveKey(owner.Name), "retire the owner's local assignment")
	}
}

func TestSelectiveStatusRequiresPodIPInFamily(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	owner := f.one.DeepCopy()
	f.addIPv6Status(owner)
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(owner)).To(gomega.Succeed(), "cache both assigned families")
	f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "program the IPv4 pod")
	checkStatuses := func() {
		state, found := f.controller.podAssignment.Load(getPodKey(f.pod))
		f.g.Expect(found).To(gomega.BeTrue(), "cache the pod with its IPv4 assignment")
		f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(owner.Name), "retain the owner that programs IPv4")
		f.g.Expect(state.activeEgressIPs[owner.Name].statusMap).To(gomega.HaveLen(1), "omit the IPv6 status with no pod source")
		f.g.Expect(state.activeEgressIPs[owner.Name].statusMap).To(gomega.HaveKey(owner.Status.Items[0]), "keep the programmed IPv4 status")
		f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(
			gomega.HaveField("Match", gomega.HavePrefix("ip4.src == "+f.podIPs[0].IP.String()+" && ")),
		), "keep only IPv4 steering")
	}
	checkStatuses()
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	f.restartNetwork()
	checkStatuses()
}

func TestSelectivePeerWaitsForAppliedCIDRToShrink(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	classes := f.watchFactory.TrafficClassInformer().Informer().GetStore()
	wide := f.class.DeepCopy()
	wide.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.0/24"}}
	peer := f.peerClass.DeepCopy()
	peer.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.128/25"}}
	f.g.Expect(classes.Update(wide)).To(gomega.Succeed(), "cache the wide owner match")
	f.g.Expect(classes.Update(peer)).To(gomega.Succeed(), "cache the initially blocked peer match")
	f.g.Expect(f.controller.reconcileTrafficClass(wide)).To(gomega.Succeed(), "install the wide owner match")
	f.g.Expect(f.controller.reconcileTrafficClass(peer)).To(gomega.Succeed(), "resolve the blocked peer")
	f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "program the winner and catch-all")
	f.assertOwners(2)

	narrow := wide.DeepCopy()
	narrow.Spec.Matches[0].DestinationCIDR = "203.0.113.0/25"
	f.g.Expect(classes.Update(narrow)).To(gomega.Succeed(), "expose the narrower intent to pod reconciliation")
	reconcilePeer := func() error {
		return f.controller.addPodEgressIPAssignmentsWithLock(f.network, f.two, f.two.Status.Items, getEgressIPPktMark(f.two.Name, f.two.Annotations), f.pod, nil)
	}
	f.g.Expect(reconcilePeer()).To(gomega.MatchError(gomega.ContainSubstring("overlapping traffic")), "defer the peer while the wide policy is still installed")

	failure := &blockedTrafficWithdrawal{Client: f.nb, fail: true}
	f.controller.nbClient = failure
	f.g.Expect(f.controller.reconcileTrafficClass(narrow)).To(gomega.MatchError(gomega.ContainSubstring("injected owner withdrawal failure")), "fail the wide policy cleanup")
	f.g.Expect(reconcilePeer()).To(gomega.MatchError(gomega.ContainSubstring("overlapping traffic")), "keep the peer blocked after a failed cleanup")
	f.assertOwners(2)

	failure.fail = false
	f.g.Expect(f.controller.reconcileTrafficClass(narrow)).To(gomega.Succeed(), "finish replacing the wide policy")
	f.g.Expect(reconcilePeer()).To(gomega.Succeed(), "install the now disjoint peer")
	f.assertOwners(3)
}

func TestSelectivePeerIgnoresUnprogrammedFamily(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "dual-stack")
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	v6Owner, v4Owner := f.one.DeepCopy(), f.two.DeepCopy()
	v6Owner.Status.Items[0].EgressIP = "2001:db8:1::10"
	v4Owner.Status.Items[0].EgressIP = "198.51.100.11"
	f.g.Expect(owners.Update(v6Owner)).To(gomega.Succeed(), "assign the wide owner in IPv6 only")
	f.g.Expect(owners.Update(v4Owner)).To(gomega.Succeed(), "assign the conflicting peer in IPv4")
	classes := f.watchFactory.TrafficClassInformer().Informer().GetStore()
	peer := f.peerClass.DeepCopy()
	peer.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.128/25"}}
	f.g.Expect(classes.Update(peer)).To(gomega.Succeed(), "overlap the wide owner's IPv4 destination")
	f.g.Expect(f.controller.reconcileEgressIP(nil, v6Owner)).To(gomega.Succeed(), "apply only the wide owner's IPv6 assignment")
	f.g.Expect(f.controller.reconcileEgressIP(nil, v4Owner)).To(gomega.Succeed(), "consider the initially rejected peer")
	v6Rules := f.reroutes(v6Owner.Name)
	f.g.Expect(v6Rules).To(gomega.ConsistOf(gomega.HaveField("Match", gomega.HavePrefix("ip6.src"))))
	f.g.Expect(f.reroutes(v4Owner.Name)).To(gomega.BeEmpty(), "respect the desired conflict even before IPv4 is assigned to the winner")

	narrow := f.class.DeepCopy()
	narrow.Spec.Matches[0].DestinationCIDR = "203.0.113.0/25"
	f.g.Expect(classes.Update(narrow)).To(gomega.Succeed(), "narrow the intended IPv4 match before updating the applied snapshot")
	f.g.Expect(f.controller.reconcileTrafficClass(peer)).To(gomega.Succeed(), "apply the IPv4 peer immediately")
	f.g.Expect(f.reroutes(v4Owner.Name)).To(gomega.ConsistOf(gomega.HaveField("Match", gomega.HavePrefix("ip4.src"))))
	f.g.Expect(f.reroutes(v6Owner.Name)).To(gomega.ConsistOf(v6Rules), "preserve the wide owner's installed IPv6 steering")
}

func TestSelectiveWinnerWithdrawsOtherRejectedPeersAfterFailure(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	for _, owner := range []*eipv1.EgressIP{f.one, f.two} {
		f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "program disjoint owner %s", owner.Name)
		f.g.Expect(f.reroutes(owner.Name)).To(gomega.HaveLen(1), "install steering for %s", owner.Name)
	}
	winner := f.one.DeepCopy()
	winner.Name = "first"
	winner.Spec.TrafficSelector.MatchLabels["traffic"] = winner.Name
	winner.Status.Items[0].EgressIP = "198.51.100.14"
	class := f.class.DeepCopy()
	class.Name = winner.Name
	class.Labels["traffic"] = winner.Name
	class.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "0.0.0.0/0"}}
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Add(class)).To(gomega.Succeed(), "cache the overlapping class")
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Add(winner)).To(gomega.Succeed(), "cache the first owner in precedence order")

	f.controller.nbClient = &blockedTrafficWithdrawal{Client: f.nb, fail: true, once: true}
	f.g.Expect(f.controller.reconcileEgressIP(nil, winner)).To(gomega.MatchError(gomega.ContainSubstring("injected owner withdrawal failure")), "report the first rejected peer's failed withdrawal")
	f.g.Expect(len(f.reroutes(f.one.Name))+len(f.reroutes(f.two.Name))).To(gomega.Equal(1), "withdraw the other peer regardless of visitation order")
	f.g.Expect(f.reroutes(winner.Name)).To(gomega.BeEmpty(), "block the winner while one peer remains")
	f.g.Expect(f.controller.reconcileEgressIP(nil, winner)).To(gomega.Succeed(), "retry the failed withdrawal and program the winner")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "withdraw the first peer")
	f.g.Expect(f.reroutes(f.two.Name)).To(gomega.BeEmpty(), "withdraw the second peer")
	f.g.Expect(f.reroutes(winner.Name)).To(gomega.HaveLen(1), "program the winner after both withdrawals")
}

func TestSelectiveOwnerKeepsAppliedMatchWhilePeerBlocksReplacement(t *testing.T) {
	t.Run("class edit", func(t *testing.T) { testSelectiveOwnerWaitsForPeer(t, false) })
	t.Run("selector edit", func(t *testing.T) { testSelectiveOwnerWaitsForPeer(t, true) })
}

func testSelectiveOwnerWaitsForPeer(t *testing.T, editSelector bool) {
	t.Helper()
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	classes := f.watchFactory.TrafficClassInformer().Informer().GetStore()
	left, right := f.class.DeepCopy(), f.peerClass.DeepCopy()
	left.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.0/25"}}
	right.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.128/25"}}
	for _, class := range []*trafficv1.TrafficClass{left, right} {
		f.g.Expect(classes.Update(class)).To(gomega.Succeed(), "cache the disjoint original classes")
		f.g.Expect(f.controller.reconcileTrafficClass(class)).To(gomega.Succeed(), "program the disjoint match")
	}
	before := f.reroutes(f.one.Name)
	f.g.Expect(before).To(gomega.HaveLen(1), "install the left owner's original match")
	wider, moved := left.DeepCopy(), right.DeepCopy()
	wider.Spec.Matches[0].DestinationCIDR = "203.0.113.0/24"
	moved.Spec.Matches[0].DestinationCIDR = "192.0.2.0/24"
	f.g.Expect(classes.Update(moved)).To(gomega.Succeed(), "observe the peer's edit before reconciling either owner")
	reconcile := func() error { return f.controller.reconcileTrafficClass(wider) }
	if editSelector {
		wider.Name = "wider"
		wider.Labels["traffic"] = wider.Name
		f.g.Expect(classes.Add(wider)).To(gomega.Succeed(), "cache the replacement class")
		updated := f.one.DeepCopy()
		updated.Spec.TrafficSelector.MatchLabels["traffic"] = wider.Name
		f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(updated)).To(gomega.Succeed(), "select the wider class")
		reconcile = func() error { return f.controller.reconcileEgressIP(f.one, updated) }
	} else {
		f.g.Expect(classes.Update(wider)).To(gomega.Succeed(), "observe the wider class")
	}
	nats := f.ownerSNATs(f.one.Name)
	f.g.Expect(reconcile()).To(gomega.MatchError(gomega.ContainSubstring("overlapping traffic")))
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.Equal(before), "retain the old match while the peer's old range blocks the replacement")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.ConsistOf(nats), "retain the old SNAT while waiting")
	f.g.Expect(f.controller.reconcileTrafficClass(moved)).To(gomega.Succeed(), "move the peer away from the wider range")
	f.g.Expect(reconcile()).To(gomega.Succeed(), "replace the old match after the peer moves")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1))
	f.g.Expect(f.reroutes(f.one.Name)[0].Match).NotTo(gomega.Equal(before[0].Match), "apply the wider match")
}

func TestSelectiveOwnersCanSwapAppliedMatches(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "install both disjoint owners")
	f.assertOwners(3)
	type rerouteMatch struct {
		expression string
		cidrs      []string
	}
	readMatch := func(owner string) rerouteMatch {
		policies := f.reroutes(owner)
		f.g.Expect(policies).To(gomega.HaveLen(1), "read the reroute for %s", owner)
		destinations, err := f.addressSets.GetAddressSet(f.destinationSetIDs(owner))
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the destination set for %s", owner)
		hash, _ := destinations.GetASHashNames()
		f.g.Expect(hash).NotTo(gomega.BeEmpty(), "read the address set name for %s", owner)
		f.g.Expect(policies[0].Match).To(gomega.ContainSubstring("$"+hash), "verify the reroute references the destination set for %s", owner)
		cidrs, _ := destinations.GetAddresses()
		// Set names are owner-scoped, so compare the referenced contents after the swap.
		return rerouteMatch{strings.ReplaceAll(policies[0].Match, "$"+hash, "$destinations"), cidrs}
	}
	originalLeft, originalRight := readMatch(f.one.Name), readMatch(f.two.Name)
	left, right := f.class.DeepCopy(), f.peerClass.DeepCopy()
	left.Spec.Matches, right.Spec.Matches = right.Spec.Matches, left.Spec.Matches
	classes := f.watchFactory.TrafficClassInformer().Informer().GetStore()
	for _, class := range []*trafficv1.TrafficClass{left, right} {
		f.g.Expect(classes.Update(class)).To(gomega.Succeed(), "observe the new desired matches")
	}
	f.g.Expect(f.controller.reconcileTrafficClass(left)).To(gomega.MatchError(gomega.ContainSubstring("overlapping traffic")))
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "withdraw the applied match that blocks the other owner")
	f.g.Expect(f.controller.reconcileTrafficClass(right)).To(gomega.Succeed(), "apply the other owner's replacement")
	f.g.Expect(f.controller.reconcileTrafficClass(left)).To(gomega.Succeed(), "finish the swap on retry")
	f.assertOwners(3)
	f.g.Expect(readMatch(f.one.Name)).To(gomega.Equal(originalRight), "move the right destination match to the left owner")
	f.g.Expect(readMatch(f.two.Name)).To(gomega.Equal(originalLeft), "move the left destination match to the right owner")
}

type timeoutAfterSelectiveWrite struct {
	libovsdbclient.Client
}

func (c timeoutAfterSelectiveWrite) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	results, err := c.Client.Transact(ctx, ops...)
	if err == nil {
		for _, op := range ops {
			if op.Op == ovsdb.OperationInsert && op.Table == "Logical_Router_Policy" {
				return nil, context.DeadlineExceeded
			}
		}
	}
	return results, err
}

func TestSelectiveRejectionWithdrawsStatusAfterAmbiguousAdd(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.controller.nbClient = timeoutAfterSelectiveWrite{Client: f.nb}
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.two)).To(gomega.MatchError(gomega.ContainSubstring(context.DeadlineExceeded.Error())))
	f.controller.nbClient = f.nb
	f.g.Expect(f.reroutes(f.two.Name)).To(gomega.HaveLen(1), "OVN installed the reroute before the write timed out")
	f.g.Expect(f.ownerSNATs(f.two.Name)).To(gomega.HaveLen(1), "OVN also installed SNAT")
	state, found := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(found).To(gomega.BeTrue(), "retain the attempted assignment")
	assignment := state.activeEgressIPs[f.two.Name]
	f.g.Expect(assignment).NotTo(gomega.BeNil(), "retain the attempted owner %s", f.two.Name)
	f.g.Expect(assignment.statusMap).To(gomega.HaveKeyWithValue(f.two.Status.Items[0], egressStatusStatePending))
	overlap := f.class.DeepCopy()
	overlap.Spec.Matches = f.peerClass.Spec.Matches
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Update(overlap)).To(gomega.Succeed(), "make the older owner conflict with the pending owner")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "withdraw the rejected pending status and program the winner")
	f.g.Expect(f.reroutes(f.two.Name)).To(gomega.BeEmpty(), "remove the rejected owner's unconfirmed reroute")
	f.g.Expect(f.ownerSNATs(f.two.Name)).To(gomega.BeEmpty(), "remove the rejected owner's unconfirmed SNAT")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1), "program the eligible owner's reroute")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.HaveLen(1), "program the eligible owner's SNAT")
}

func TestSelectorRebuildPromotesCatchAllStandby(t *testing.T) {
	for _, outcome := range []string{"accepted", "rejected", "waiting for peer"} {
		t.Run(outcome, func(t *testing.T) {
			f := newSelectiveEgressFixture(t, "default", "IPv4")
			owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
			classes := f.watchFactory.TrafficClassInformer().Informer().GetStore()
			f.g.Expect(owners.Delete(f.two)).To(gomega.Succeed(), "leave one selective peer")
			active := f.fallback.DeepCopy()
			active.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
			f.g.Expect(owners.Update(active)).To(gomega.Succeed())
			standby := f.fallback.DeepCopy()
			standby.Name = "standby"
			standby.Spec.EgressIPs = []string{"198.51.100.25"}
			standby.Status.Items[0].EgressIP = "198.51.100.25"
			f.g.Expect(owners.Add(standby)).To(gomega.Succeed())
			for _, owner := range []*eipv1.EgressIP{f.one, active, standby} {
				f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "set up %s", owner.Name)
			}
			f.g.Expect(f.reroutes(active.Name)).To(gomega.ConsistOf(gomega.HaveField("Priority", types.EgressIPCatchAllReroutePriority)))
			f.g.Expect(f.reroutes(standby.Name)).To(gomega.BeEmpty(), "record a genuine standby")

			conversion := active.DeepCopy()
			conversion.Spec.TrafficSelector = f.one.Spec.TrafficSelector.DeepCopy()
			var movedPeerClass *trafficv1.TrafficClass
			switch outcome {
			case "accepted":
				conversion.Spec.TrafficSelector = f.two.Spec.TrafficSelector.DeepCopy()
			case "waiting for peer":
				class := f.class.DeepCopy()
				class.Name = "converted"
				class.Labels["traffic"] = class.Name
				f.g.Expect(classes.Add(class)).To(gomega.Succeed())
				conversion.Spec.TrafficSelector.MatchLabels["traffic"] = class.Name
				movedPeerClass = f.class.DeepCopy()
				movedPeerClass.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "198.18.0.0/24"}}
				f.g.Expect(classes.Update(movedPeerClass)).To(gomega.Succeed(), "change the peer's desired match before its applied match")
			}
			f.g.Expect(owners.Update(conversion)).To(gomega.Succeed())
			err := f.controller.reconcileEgressIP(active, conversion)
			if movedPeerClass != nil {
				f.g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("overlapping traffic")))
			} else {
				f.g.Expect(err).NotTo(gomega.HaveOccurred(), "reconcile the catch-all selector conversion")
			}
			standbyReroutes := f.reroutes(standby.Name)
			f.g.Expect(standbyReroutes).To(gomega.ConsistOf(gomega.HaveField("Priority", types.EgressIPCatchAllReroutePriority)),
				"promote the standby before pod replay or retry")
			f.g.Expect(f.ownerSNATs(standby.Name)).To(gomega.ConsistOf(gomega.HaveField("ExternalIP", standby.Status.Items[0].EgressIP)))
			f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1), "preserve the selective peer")
			if outcome != "accepted" {
				f.g.Expect(f.reroutes(conversion.Name)).To(gomega.BeEmpty(), "retire the old catch-all while the selective owner cannot program")
				f.g.Expect(f.ownerSNATs(conversion.Name)).To(gomega.BeEmpty())
			}
			if movedPeerClass != nil {
				f.g.Expect(f.controller.reconcileTrafficClass(movedPeerClass)).To(gomega.Succeed(), "withdraw the peer's overlapping match")
				f.g.Expect(f.controller.reconcileEgressIP(active, conversion)).To(gomega.Succeed(), "retry selective conversion")
			}
			if outcome != "rejected" {
				f.g.Expect(f.reroutes(conversion.Name)).To(gomega.ConsistOf(gomega.HaveField("Priority", types.EgressIPSelectiveReroutePriority)))
			}
			f.g.Expect(f.reroutes(standby.Name)).To(gomega.ConsistOf(standbyReroutes), "preserve the promoted catch-all")
		})
	}
}

func TestSelectorRebuildReleasesEmptyCatchAllAssignment(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	pod := f.movePodToRemoteNode()
	remoteCatchAll := f.fallback.DeepCopy()
	remoteCatchAll.Status.Items[0].Node = pod.Spec.NodeName
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	f.g.Expect(owners.Update(remoteCatchAll)).To(gomega.Succeed(), "assign the catch-all outside the local zone")
	f.g.Expect(f.controller.reconcileEgressIP(nil, remoteCatchAll)).To(gomega.Succeed(), "cache the remote catch-all")
	state, found := f.controller.podAssignment.Load(getPodKey(pod))
	f.g.Expect(found).To(gomega.BeTrue(), "find the remote pod's assignment")
	assignment := state.activeEgressIPs[remoteCatchAll.Name]
	f.g.Expect(assignment).NotTo(gomega.BeNil(), "retain the remote catch-all owner")
	f.g.Expect(assignment.statusMap).To(gomega.BeEmpty(), "the catch-all has no local statuses")
	updated := remoteCatchAll.DeepCopy()
	updated.Spec.TrafficSelector = f.one.Spec.TrafficSelector
	updated.Spec.NamespaceSelector.MatchLabels = map[string]string{corev1.LabelMetadataName: "elsewhere"}
	f.g.Expect(owners.Update(updated)).To(gomega.Succeed(), "add traffic filtering while excluding the old pod")
	f.g.Expect(f.controller.reconcileEgressIP(remoteCatchAll, updated)).To(gomega.Succeed(), "rebuild the owner without stale pod records")

	local := f.fallback.DeepCopy()
	local.Name = "local-catch-all"
	f.g.Expect(owners.Add(local)).To(gomega.Succeed(), "add a distinct local catch-all")
	f.g.Expect(f.controller.reconcileEgressIP(nil, local)).To(gomega.Succeed(), "activate the new catch-all instead of leaving it on standby")
	state, found = f.controller.podAssignment.Load(getPodKey(pod))
	f.g.Expect(found).To(gomega.BeTrue(), "find the new catch-all's assignment")
	f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(local.Name), "allow the local catch-all to serve the pod")
	f.g.Expect(state.activeEgressIPs).NotTo(gomega.HaveKey(remoteCatchAll.Name), "retire the old cache-only owner")
	f.g.Expect(f.ownerSNATs(local.Name)).To(gomega.HaveLen(1), "install catch-all translation in the egress zone")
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

func TestRestartNATOwnerBoundary(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	standby := f.fallback.DeepCopy()
	standby.Name = "egressip"
	standby.Spec.EgressIPs = []string{"198.51.100.20"}
	standby.Status.Items[0].EgressIP = standby.Spec.EgressIPs[0]
	active := standby.DeepCopy()
	active.Name = "egressip-2"
	active.Spec.EgressIPs = []string{"198.51.100.21"}
	active.Status.Items[0].EgressIP = active.Spec.EgressIPs[0]
	for _, owner := range []*eipv1.EgressIP{standby, active} {
		f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Add(owner)).To(gomega.Succeed(), "cache the test EgressIP")
	}
	f.g.Expect(f.controller.reconcileEgressIP(nil, active)).To(gomega.Succeed(), "reconcile EgressIP assignments")
	// In the egress zone, NAT alone can identify the active owner after restart.
	f.g.Expect(libovsdbops.DeleteLogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
		name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
		return name == active.Name
	})).To(gomega.Succeed(), "remove reroute policies to test NAT-only owner recovery")
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	cache, err := f.controller.generateCacheForEgressIP(egressIPAllNetworks)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "generate the restart assignment cache")
	cache.trafficMatches, err = f.controller.syncEgressTraffic(cache.trafficSnapshot)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage restart traffic matches")
	f.g.Expect(f.controller.syncPodAssignmentCache(cache, egressIPAllNetworks)).To(gomega.Succeed(), "restore owner assignments from the restart cache")
	state, ok := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(ok).To(gomega.BeTrue(), "restore the pod assignment state")
	f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(active.Name))
	f.g.Expect(state.activeEgressIPs).NotTo(gomega.HaveKey(standby.Name))
	f.g.Expect(state.standbyEgressIPNames.Has(standby.Name)).To(gomega.BeTrue(), "retain the standby catch-all owner")
}

func TestInvalidWorkloadSelectorWithdrawsSelectiveOwner(t *testing.T) {
	for _, field := range []string{"namespace", "pod"} {
		t.Run(field, func(t *testing.T) {
			f := newSelectiveEgressFixture(t, "default", "IPv4")
			for _, owner := range []*eipv1.EgressIP{f.one, f.two, f.fallback} {
				f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "reconcile EgressIP assignments")
			}
			invalid := f.one.DeepCopy()
			selector := metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: "Invalid"}}}
			if field == "namespace" {
				invalid.Spec.NamespaceSelector = selector
			} else {
				invalid.Spec.PodSelector = selector
			}
			f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(invalid)).To(gomega.Succeed(), "update the cached EgressIP")
			stop := make(chan struct{})
			defer close(stop)
			oc := &DefaultNetworkController{
				BaseNetworkController: BaseNetworkController{
					CommonNetworkControllerInfo: CommonNetworkControllerInfo{watchFactory: f.watchFactory},
					ReconcilableNetInfo:         &util.DefaultNetInfo{}, stopChan: stop, wg: &sync.WaitGroup{},
				},
				eIPC: f.controller,
			}
			f.controller.retryEgressIPPods = oc.newRetryFramework(factory.EgressIPPodType)
			f.g.Expect(f.controller.reconcileEgressIP(f.one, invalid)).To(gomega.HaveOccurred(), "report the invalid owner update")
			key, err := retry.GetResourceKey(f.pod)
			f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the pod retry key")
			f.g.Expect(retry.CheckRetryObj(key, f.controller.retryEgressIPPods)).To(gomega.BeTrue(), "enqueue pods matched before the invalid edit")
			f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.HaveOccurred(), "report the invalid selector while retiring its assignment")
			assertHealthyOwners := func() {
				f.assertOwners(2)
				state, ok := f.controller.podAssignment.Load(getPodKey(f.pod))
				f.g.Expect(ok).To(gomega.BeTrue(), "retain the pod's eligible assignments")
				f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(f.two.Name), "retain the selective peer")
				f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(f.fallback.Name), "retain the catch-all")
				policies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(f.nb, func(p *nbdb.LogicalRouterPolicy) bool {
					return p.Action == nbdb.LogicalRouterPolicyActionReroute
				})
				f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the applied reroute policies")
				var owners []string
				for _, policy := range policies {
					owner, _ := getEIPLRPObjK8MetaData(policy.ExternalIDs)
					owners = append(owners, owner)
				}
				f.g.Expect(owners).To(gomega.ConsistOf(f.two.Name, f.fallback.Name), "only the eligible owners retain reroute policies")
				nats, err := libovsdbops.GetRouterNATs(f.nb, &nbdb.LogicalRouter{Name: f.gateway})
				f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the applied SNAT rules")
				owners = nil
				for _, nat := range nats {
					owner, _ := getEIPLRPObjK8MetaData(nat.ExternalIDs)
					owners = append(owners, owner)
				}
				f.g.Expect(owners).To(gomega.ConsistOf(f.two.Name, f.fallback.Name), "only the eligible owners retain NAT rules")
			}
			assertHealthyOwners()
			f.restartNetwork()
			f.g.Expect(f.controller.addPodEgressIPAssignmentsWithLock(f.network, f.two, f.two.Status.Items,
				getEgressIPPktMark(f.two.Name, f.two.Annotations), f.pod, nil)).To(gomega.Succeed(), "restore the healthy peer after restart")
			assertHealthyOwners()
		})
	}
}

func TestStartupWithdrawsInvalidWorkloadSelector(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	for _, owner := range []*eipv1.EgressIP{f.one, f.two, f.fallback} {
		f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "install owner %s before restart", owner.Name)
	}
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1), "persist steering for the owner that will become invalid")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.HaveLen(1), "persist SNAT for that owner")
	invalid := f.one.DeepCopy()
	invalid.Spec.NamespaceSelector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "app", Operator: "Invalid"}}
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(invalid)).To(gomega.Succeed(), "observe an invalid selector with its programming still installed")

	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	f.restartNetwork()
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "withdraw the invalid owner's reroute before pod replay")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.BeEmpty(), "withdraw its stale SNAT before pod replay")
	for _, peer := range []*eipv1.EgressIP{f.two, f.fallback} {
		f.g.Expect(f.reroutes(peer.Name)).To(gomega.HaveLen(1), "retain steering for peer %s", peer.Name)
		f.g.Expect(f.ownerSNATs(peer.Name)).To(gomega.HaveLen(1), "retain SNAT for peer %s", peer.Name)
	}
}

func TestLegacyOwnerlessRerouteCleanup(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	_, subnet, err := net.ParseCIDR("10.128.0.0/14")
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "parse the cluster subnet")
	config.Default.ClusterSubnets = []config.CIDRNetworkEntry{{CIDR: subnet}}
	stale := &nbdb.LogicalRouterPolicy{
		Priority: types.EgressIPLegacyReroutePriority, Action: nbdb.LogicalRouterPolicyActionReroute,
		Match: "ip4.src == 10.128.0.99", Nexthops: []string{"100.64.0.2"}, ExternalIDs: map[string]string{"name": "deleted-owner"},
	}
	ops, err := libovsdbops.CreateOrUpdateLogicalRouterPolicyWithPredicateOps(f.nb, nil, f.router, stale, func(*nbdb.LogicalRouterPolicy) bool { return false })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage the legacy ownerless policy")
	_, err = libovsdbops.TransactAndCheck(f.nb, ops)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "create the legacy ownerless policy")
	f.g.Expect(logical_router_policy.NewLRPSyncer(f.nb, f.controller.controllerName).Sync()).To(gomega.Succeed(), "adopt legacy EgressIP policies")
	policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(policy *nbdb.LogicalRouterPolicy) bool { return policy.Match == stale.Match })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "find the adopted policy")
	f.g.Expect(policies).To(gomega.HaveLen(1))
	f.g.Expect(policies[0].ExternalIDs[libovsdbops.OwnerControllerKey.String()]).To(gomega.Equal(f.controller.controllerName))
	f.g.Expect(f.controller.migrateEgressIPReroutePriorities(nil, egressIPAllNetworks, egressIPMigration{matches: f.stageStartupTraffic()})).To(gomega.Succeed(), "migrate legacy EgressIP policies")
	policies, err = libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(policy *nbdb.LogicalRouterPolicy) bool { return policy.Match == stale.Match })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "find policies after legacy cleanup")
	f.g.Expect(policies).To(gomega.BeEmpty())
}

func TestSelectiveEgressReconciliation(t *testing.T) {
	for _, family := range []string{"IPv4", "IPv6", "dual-stack"} {
		for _, topology := range []string{"default", types.Layer2Topology, types.Layer3Topology} {
			t.Run(fmt.Sprintf("%s/%s", topology, family), func(t *testing.T) {
				f := newSelectiveEgressFixture(t, topology, family)
				f.testSelectionAndResolutionRetry()
				f.testProgramming()
				f.testSelectorRetry()
				f.testInvalidSelectors()
				if f.dualStack {
					f.testFamilyChange()
					return
				}
				if f.network.IsDefault() {
					f.testRemotePod()
				}
				f.testConflictRecovery()
				f.testClassUpdates()
				f.testPodIPReplacement()
				f.testStartupRepair()
				f.testGateDisableAndNetworkCleanup()
			})
		}
	}
}

// The phases share one fixture to exercise the lifecycle in the same order as the controller events.
type selectiveEgressFixture struct {
	t *testing.T
	g *gomega.WithT

	ipv6, dualStack bool
	topology        string
	family          string
	podPrefix       string
	podMask         string
	joinIP          string
	cidr            string
	l4CIDR          string
	nadKey          string

	network            util.NetInfo
	pod                *corev1.Pod
	node               *corev1.Node
	podIPs             []*net.IPNet
	mac                net.HardwareAddr
	one, two, fallback *eipv1.EgressIP
	class, peerClass   *trafficv1.TrafficClass

	router, gateway string

	nb             libovsdbclient.Client
	watchFactory   *factory.WatchFactory
	addressSets    addressset.AddressSetFactory
	portCache      *PortCache
	networkManager *networkmanager.FakeNetworkManager
	controller     *EgressIPController
}

func newSelectiveEgressFixture(t *testing.T, topologyCase, familyMode string) *selectiveEgressFixture {
	t.Helper()
	ipv6, dualStack := familyMode == "IPv6", familyMode == "dual-stack"
	topology := topologyCase
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "prepare test configuration")
	t.Cleanup(func() { _ = config.PrepareTestConfig() })
	config.IPv4Mode, config.IPv6Mode = !ipv6, ipv6 || dualStack
	config.OVNKubernetesFeature.EnableEgressIP = true
	config.OVNKubernetesFeature.EnableTrafficClass = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	podPrefix, podMask, primarySubnet := "10.128.0.", "/24", "20.128.0.0/16"
	externalPrefix, externalMask, joinIP, gatewayIP := "198.51.100.", "/24", "100.64.0.2/16", "198.51.100.254"
	cidr, l4CIDR, family := "203.0.113.0/24", "192.0.2.0/24", "ip4"
	if ipv6 {
		podPrefix, podMask, primarySubnet = "fd10::", "/64", "fd20::/48"
		externalPrefix, externalMask, joinIP, gatewayIP = "2001:db8:1::", "/64", "fd98::2/64", "2001:db8:1::fe"
		cidr, l4CIDR, family = "2001:db8:100::/64", "2001:db8:101::/64", "ip6"
	}
	if dualStack {
		primarySubnet += ",fd20::/48"
	}
	var ni util.NetInfo = &util.DefaultNetInfo{}
	nadKey := types.DefaultNetworkName
	if topology != "default" {
		nad := &nadapi.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Name: "blue", Namespace: "work"}, Spec: nadapi.NetworkAttachmentDefinitionSpec{Config: fmt.Sprintf(`{"cniVersion":"0.4.0","type":"ovn-k8s-cni-overlay","name":"blue","netAttachDefName":"work/blue","topology":%q,"role":"primary","subnets":%q}`, topology, primarySubnet)}}
		var err error
		ni, err = util.ParseNADInfo(nad)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "parse the primary network attachment")
		nadKey = "work/blue"
	}
	if ni.IsUserDefinedNetwork() {
		podPrefix = "20.128.0."
		if ipv6 {
			podPrefix = "fd20::"
		}
	}
	pod := ovntest.NewPodWithLabels("work", "pod", "node", podPrefix+"10", map[string]string{"app": "test"})
	ips := ovntest.MustParseIPNets(podPrefix + "10" + podMask)
	if dualStack {
		v6Pod := "fd10::10/64"
		if ni.IsUserDefinedNetwork() {
			v6Pod = "fd20::10/64"
		}
		ips = append(ips, ovntest.MustParseIPNets(v6Pod)...)
	}

	mac, _ := net.ParseMAC("0a:58:0a:80:00:0a")
	var err error
	pod.Annotations, err = util.MarshalPodAnnotation(nil, &util.PodAnnotation{IPs: ips, MAC: mac, Role: types.NetworkRolePrimary}, nadKey)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "annotate the test pod network")
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Annotations: map[string]string{
		"k8s.ovn.org/node-primary-ifaddr": fmt.Sprintf(`{%q:%q}`, map[bool]string{false: "ipv4", true: "ipv6"}[ipv6], externalPrefix+"2"+externalMask),
		util.OVNNodeHostCIDRs:             fmt.Sprintf(`[%q]`, externalPrefix+"2"+externalMask),
		"k8s.ovn.org/node-chassis-id":     "chassis",
		util.OvnNodeID:                    fmt.Sprint(types.MinNodeID),
		util.OvnNodeL3GatewayConfig:       fmt.Sprintf(`{"default":{"mode":"shared","interface-id":"node","mac-address":"0a:58:c6:33:64:02","ip-addresses":[%q],"next-hops":[%q],"node-port-enable":"true"}}`, externalPrefix+"2"+externalMask, gatewayIP),
	}}}
	if dualStack {
		node.Annotations["k8s.ovn.org/node-primary-ifaddr"] = `{"ipv4":"198.51.100.2/24","ipv6":"2001:db8:1::2/64"}`
		node.Annotations[util.OVNNodeHostCIDRs] = `["198.51.100.2/24","2001:db8:1::2/64"]`
		node.Annotations[util.OvnNodeL3GatewayConfig] = `{"default":{"mode":"shared","interface-id":"node","mac-address":"0a:58:c6:33:64:02","ip-addresses":["198.51.100.2/24","2001:db8:1::2/64"],"next-hops":["198.51.100.254","2001:db8:1::fe"],"node-port-enable":"true"}}`
	}
	one := &eipv1.EgressIP{ObjectMeta: metav1.ObjectMeta{Name: "one", Annotations: map[string]string{util.EgressIPMarkAnnotation: "50001"}}, Spec: eipv1.EgressIPSpec{TrafficSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"traffic": "one"}}}, Status: eipv1.EgressIPStatus{Items: []eipv1.EgressIPStatusItem{{Node: "node", EgressIP: externalPrefix + "10"}}}}
	two := one.DeepCopy()
	two.Name = "two"
	two.Annotations[util.EgressIPMarkAnnotation] = "50002"
	two.Spec.TrafficSelector.MatchLabels["traffic"] = "two"
	two.Status.Items[0].EgressIP = externalPrefix + "11"
	fallback := one.DeepCopy()
	fallback.Name = "fallback"
	fallback.Annotations[util.EgressIPMarkAnnotation] = "50003"
	fallback.Spec.TrafficSelector = nil
	fallback.Status.Items[0].EgressIP = externalPrefix + "12"
	class := &trafficv1.TrafficClass{ObjectMeta: metav1.ObjectMeta{Name: "one", Labels: map[string]string{"traffic": "one"}}, Spec: trafficv1.TrafficClassSpec{Matches: []trafficv1.TrafficMatch{
		{DestinationCIDR: cidr},
		{DestinationCIDR: l4CIDR, Protocols: []trafficv1.ProtocolMatch{{UDP: &trafficv1.PortProtocol{SourcePort: &trafficv1.Port{Range: &trafficv1.PortRange{Start: 16384, End: 32767}}}}}},
	}}}
	peerClass := class.DeepCopy()
	peerClass.Name = "two"
	peerClass.Labels["traffic"] = "two"
	peerClass.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: l4CIDR, Protocols: []trafficv1.ProtocolMatch{{TCP: &trafficv1.PortProtocol{DestinationPort: &trafficv1.Port{Number: ptr.To[int32](22)}}}}}}
	if dualStack {
		two.Status.Items[0].EgressIP = "2001:db8:1::11"
		peerClass.Spec.Matches[0].DestinationCIDR = "2001:db8:101::/64"
		class.Spec.Matches = append(class.Spec.Matches, trafficv1.TrafficMatch{DestinationCIDR: "2001:db8:100::/64"})
	}
	clients := util.GetOVNClientset().GetOVNKubeControllerClientset()
	wf, err := factory.NewOVNKubeControllerWatchFactory(clients, "node")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the controller watch factory")
	t.Cleanup(wf.Shutdown)
	for _, eip := range []*eipv1.EgressIP{one, two, fallback} {
		g.Expect(wf.EgressIPInformer().Informer().GetStore().Add(eip)).To(gomega.Succeed(), "cache the test EgressIP")
	}
	g.Expect(wf.TrafficClassInformer().Informer().GetStore().Add(class)).To(gomega.Succeed(), "cache the test TrafficClass")
	g.Expect(wf.TrafficClassInformer().Informer().GetStore().Add(peerClass)).To(gomega.Succeed(), "cache the test TrafficClass")
	g.Expect(wf.PodCoreInformer().Informer().GetStore().Add(pod)).To(gomega.Succeed(), "cache the test pod")
	g.Expect(wf.NamespaceCoreInformer().Informer().GetStore().Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "work", Labels: map[string]string{corev1.LabelMetadataName: "work"}}})).To(gomega.Succeed(), "cache the test namespace")
	g.Expect(wf.NodeCoreInformer().Informer().GetStore().Add(node)).To(gomega.Succeed(), "cache the test node")
	router := ni.GetNetworkScopedClusterRouterName()
	gateway := ni.GetNetworkScopedGWRouterName("node")
	joinNetworks := []string{joinIP}
	if dualStack {
		joinNetworks = append(joinNetworks, "fd98::2/64")
	}
	nbData := []libovsdbtest.TestData{&nbdb.LogicalRouter{Name: gateway, UUID: "gw", Ports: []string{"rtoj"}}, &nbdb.LogicalRouterPort{UUID: "rtoj", Name: types.GWRouterToJoinSwitchPrefix + gateway, Networks: joinNetworks}}
	if router != gateway {
		nbData = append(nbData, &nbdb.LogicalRouter{Name: router, UUID: "cr"})
	}
	nb, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: nbData}, nil)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the northbound test database")
	t.Cleanup(cleanup.Cleanup)
	asf := addressset.NewOvnAddressSetFactory(nb, !ipv6, ipv6 || dualStack)
	_, err = asf.EnsureAddressSet(getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, ni.GetNetworkName(), types.DefaultNetworkControllerName))
	g.Expect(err).NotTo(gomega.HaveOccurred(), "initialize the served-pod address set")
	stopPortCache := make(chan struct{})
	t.Cleanup(func() { close(stopPortCache) })
	pc := NewPortCache(stopPortCache)
	pc.add(pod, "", nadKey, ni.GetNetworkName(), "", mac, ips)
	nm := &networkmanager.FakeNetworkManager{PrimaryNetworks: map[string]util.NetInfo{"work": ni}, NADNetworks: map[string]util.NetInfo{nadKey: ni}}
	e := NewEIPController(nb, &kube.KubeOVN{EIPClient: clients.EgressIPClient}, wf, record.NewFakeRecorder(10), pc, nm, asf, nil, !ipv6, ipv6 || dualStack, "node", types.DefaultNetworkControllerName)
	g.Expect(e.SyncNodeCache()).To(gomega.Succeed(), "populate the controller node cache")
	f := &selectiveEgressFixture{
		t: t, g: g, ipv6: ipv6, dualStack: dualStack, topology: topology,
		podPrefix: podPrefix, podMask: podMask, joinIP: joinIP, cidr: cidr, l4CIDR: l4CIDR, family: family, nadKey: nadKey,
		network: ni, pod: pod, node: node, podIPs: ips, mac: mac, router: router, gateway: gateway,
		one: one, two: two, fallback: fallback, class: class, peerClass: peerClass,
		nb: nb, watchFactory: wf, addressSets: asf, portCache: pc, networkManager: nm, controller: e,
	}
	f.restartNetwork()
	return f
}

func (f *selectiveEgressFixture) destinationSetIDs(owner string) *libovsdbops.DbObjectIDs {
	traffic, ok := f.controller.trafficMatches.Load(owner)
	f.g.Expect(ok).To(gomega.BeTrue(), "resolve the staged destination set for %s", owner)
	return getEgressIPDestNetworksAddrSetDbIDs(traffic.(egressTrafficMatches).addressSetName, f.controller.controllerName)
}

func (f *selectiveEgressFixture) restartNetwork() {
	f.t.Helper()
	f.controller.UnregisterNetwork(f.network.GetNetworkName())
	f.controller.ensureNetworkPending(f.network.GetNetworkName())
	f.g.Expect(f.controller.SyncNetworkReady(f.network.GetNetworkName())).To(gomega.Succeed(), "repair resources for the active network")
}

func (f *selectiveEgressFixture) assertGatewayMarks(expected int) {
	f.t.Helper()
	marks, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.gateway, func(p *nbdb.LogicalRouterPolicy) bool { return isEgressIPMarkPriority(p.Priority) })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list gateway mark policies")
	if f.topology == "default" {
		f.g.Expect(marks).To(gomega.BeEmpty())
		return
	}
	f.g.Expect(marks).To(gomega.HaveLen(expected))
	for _, mark := range marks {
		f.g.Expect(mark.Match).To(gomega.ContainSubstring("pkt.mark == 0"))
		name, _ := getEIPLRPObjK8MetaData(mark.ExternalIDs)
		owner, err := f.watchFactory.GetEgressIP(name)
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the mark policy owner")
		traffic, err := f.controller.egressTrafficMatchesFor(owner)
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the mark policy owner traffic match")
		ipv6 := mark.ExternalIDs[libovsdbops.IPFamilyKey.String()] == string(getEIPIPFamily(true))
		match := traffic.match(ipv6)
		f.g.Expect(mark.Priority).To(gomega.Equal(egressIPMarkPriority(match)))
		if match == "" {
			index := slices.IndexFunc(f.podIPs, func(ip *net.IPNet) bool { return (ip.IP.To4() == nil) == ipv6 })
			f.g.Expect(index).To(gomega.BeNumerically(">=", 0), "find the pod IP for the catch-all mark family")
			f.g.Expect(mark.Match).To(gomega.Equal(fmt.Sprintf("%s.src == %s && pkt.mark == 0", ipFamilyName(ipv6), f.podIPs[index].IP)), "match only the pod source and unmarked traffic")
		} else {
			f.g.Expect(mark.Match).To(gomega.HaveSuffix(match), "keep the selective destination match")
		}
	}
}

func (f *selectiveEgressFixture) assertServedPodIPs(expected []*net.IPNet) {
	f.t.Helper()
	served, err := f.addressSets.GetAddressSet(getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, f.network.GetNetworkName(), f.controller.controllerName))
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the served-pod address set")
	v4, v6 := served.GetAddresses()
	var want []string
	for _, ip := range expected {
		want = append(want, ip.IP.String())
	}
	f.g.Expect(append(v4, v6...)).To(gomega.ConsistOf(want), "served pod addresses must outlive individual owners")
}

func (f *selectiveEgressFixture) assertOwners(expected int) {
	f.t.Helper()
	policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool { return isEgressIPReroutePriority(p.Priority) })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list owner reroute policies")
	f.g.Expect(policies).To(gomega.HaveLen(expected))
	for _, policy := range policies {
		name, _ := getEIPLRPObjK8MetaData(policy.ExternalIDs)
		if name == "fallback" {
			f.g.Expect(policy.Priority).To(gomega.Equal(types.EgressIPCatchAllReroutePriority))
			f.g.Expect(policy.Match).To(gomega.Equal(f.family + ".src == " + f.podIPs[0].IP.String()))
		} else {
			f.g.Expect(policy.Priority).To(gomega.Equal(types.EgressIPSelectiveReroutePriority))
			f.g.Expect(policy.Match).To(gomega.ContainSubstring(" && ("))
		}
		if f.network.IsUserDefinedNetwork() {
			f.g.Expect(policy.Options["pkt_mark"]).NotTo(gomega.BeEmpty())
		}
	}
	podKey := getPodKey(f.pod)
	state, found := f.controller.podAssignment.Load(podKey)
	f.g.Expect(found).To(gomega.BeTrue(), "find pod assignment for %s with %d owners", podKey, expected)
	f.g.Expect(state.activeEgressIPs).To(gomega.HaveLen(expected))
	f.assertGatewayMarks(expected)
	f.assertServedPodIPs(f.podIPs)
}

func (f *selectiveEgressFixture) testSelectionAndResolutionRetry() {
	// A new pod has no applied state; rejecting an owner must not create any.
	f.controller.podAssignment.Delete(getPodKey(f.pod))
	unselected := f.one.DeepCopy()
	unselected.Spec.PodSelector.MatchLabels = map[string]string{"unmatched": "pod"}
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(unselected)).To(gomega.Succeed(), "update the cached EgressIP")
	f.g.Expect(f.controller.addPodEgressIPAssignmentsWithLock(f.network, unselected, unselected.Status.Items,
		getEgressIPPktMark(unselected.Name, unselected.Annotations), f.pod, nil)).To(gomega.Succeed(), "evaluate the pod against the cached owner")
	_, hasPodState := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(hasPodState).To(gomega.BeFalse(), "leave an unselected pod without applied state")
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(f.one)).To(gomega.Succeed(), "update the cached EgressIP")
	// A status update must recover if traffic resolution failed on the add event.
	unassigned := f.one.DeepCopy()
	unassigned.Status.Items = nil
	f.controller.trafficMatches.Delete(f.one.Name)
	f.controller.addressSetFactory = &failingTrafficAddressSets{AddressSetFactory: f.addressSets, failNew: true}
	f.g.Expect(f.controller.reconcileEgressIP(nil, unassigned)).To(gomega.MatchError(gomega.ContainSubstring("injected traffic address-set failure")))
	f.g.Expect(f.controller.reconcileEgressIP(unassigned, f.one)).To(gomega.Succeed(), "reconcile EgressIP assignments")
	traffic, err := f.controller.egressTrafficMatchesFor(f.one)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage traffic on the status update")
	f.g.Expect(traffic.selective()).To(gomega.BeTrue(), "restore the selective match before the next add")
	state, found := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(found).To(gomega.BeTrue(), "restore the applied pod on the status update")
	f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(f.one.Name), "install the owner's assignment on the status update")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1), "install the owner's policy on the status update")
	f.controller.addressSetFactory = f.addressSets
	for _, owner := range []*eipv1.EgressIP{f.fallback, f.one, f.two} {
		f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "reconcile EgressIP assignments")
	}
	f.assertOwners(3)
}

func (f *selectiveEgressFixture) testProgramming() {
	// Empty namespace selectors also match namespaces with only the API-server name label.
	f.g.Expect(f.controller.deletePodEgressIPAssignmentsUsingCache(f.one.Name, f.pod, false)).To(gomega.Succeed(), "remove the cached owner pod assignments")
	f.assertOwners(2)
	f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "reconcile all owners for the pod")
	f.assertOwners(3)
	for _, owner := range []*eipv1.EgressIP{f.one, f.two} {
		as, err := f.addressSets.GetAddressSet(f.destinationSetIDs(owner.Name))
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the owner destination address set")
		v4Name, v6Name := as.GetASHashNames()
		var wantV4, wantV6 []string
		if owner.Name == f.one.Name {
			if !f.ipv6 {
				wantV4 = []string{f.cidr}
			}
			if f.ipv6 || f.dualStack {
				wantV6 = []string{"2001:db8:100::/64"}
			}
		}
		v4, v6 := as.GetAddresses()
		f.g.Expect(v4).To(gomega.ConsistOf(wantV4), "store only IPv4 CIDR-only destinations for %s", owner.Name)
		f.g.Expect(v6).To(gomega.ConsistOf(wantV6), "store only IPv6 CIDR-only destinations for %s", owner.Name)
		ownerFamily, ownerPodIP, ownerL4CIDR := f.family, f.podIPs[0].IP.String(), f.l4CIDR
		ownerIPv6 := f.ipv6 || f.dualStack && owner.Name == f.two.Name
		if f.dualStack && owner.Name == f.two.Name {
			ownerFamily, ownerPodIP, ownerL4CIDR = "ip6", f.podIPs[1].IP.String(), "2001:db8:101::/64"
		}
		asName := v4Name
		if ownerIPv6 {
			asName = v6Name
		}
		l4 := "udp && (udp.src >= 16384 && udp.src <= 32767)"
		if owner.Name == f.two.Name {
			l4 = "tcp && tcp.dst == 22"
		}
		want := fmt.Sprintf("(%s.dst == $%s || (%s.dst == %s && %s))", ownerFamily, asName, ownerFamily, ownerL4CIDR, l4)
		policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
			name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
			return name == owner.Name && isEgressIPReroutePriority(p.Priority)
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list owner reroute policies after reconciliation")
		f.g.Expect(policies).To(gomega.HaveLen(1))
		f.g.Expect(policies[0].Match).To(gomega.Equal(ownerFamily + ".src == " + ownerPodIP + " && " + want))
		if f.network.IsUserDefinedNetwork() && (f.topology == types.Layer3Topology || f.topology == types.Layer2Topology) {
			marks, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.gateway, func(p *nbdb.LogicalRouterPolicy) bool {
				name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
				return name == owner.Name && isEgressIPMarkPriority(p.Priority)
			})
			f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list owner gateway mark policies")
			f.g.Expect(marks).To(gomega.HaveLen(1))
			f.g.Expect(marks[0].Match).To(gomega.Equal(ownerFamily + ".src == " + ownerPodIP + " && pkt.mark == 0 && " + want))
			f.g.Expect(marks[0].Priority).To(gomega.Equal(types.EgressIPSelectiveSNATMarkPriority))
			f.g.Expect(marks[0].Options["pkt_mark"]).To(gomega.Equal(owner.Annotations[util.EgressIPMarkAnnotation]))
		}
		if f.network.IsDefault() {
			nats, err := libovsdbops.FindNATsWithPredicate(f.nb, func(n *nbdb.NAT) bool {
				name, _ := getEIPLRPObjK8MetaData(n.ExternalIDs)
				return name == owner.Name
			})
			f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list owner NAT rules")
			f.g.Expect(nats).To(gomega.HaveLen(1))
			f.g.Expect(nats[0].Match).To(gomega.Equal(want))
			f.g.Expect(nats[0].Priority).To(gomega.Equal(types.EgressIPSelectiveNATPriority))
		}
	}
	if f.network.IsDefault() {
		nats, err := libovsdbops.FindNATsWithPredicate(f.nb, func(n *nbdb.NAT) bool { return n.Type == nbdb.NATTypeSNAT })
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list cluster-default SNAT rules")
		f.g.Expect(nats).To(gomega.HaveLen(3), "find one SNAT rule per owner")
		fallback := slices.DeleteFunc(nats, func(n *nbdb.NAT) bool {
			owner, _ := getEIPLRPObjK8MetaData(n.ExternalIDs)
			return owner != f.fallback.Name
		})
		f.g.Expect(fallback).To(gomega.HaveLen(1), "find one catch-all SNAT rule")
		f.g.Expect(fallback[0].Match).To(gomega.BeEmpty(), "leave fallback SNAT unfiltered")
		f.g.Expect(fallback[0].Priority).To(gomega.BeZero(), "keep fallback below selective SNAT")
		f.g.Expect(fallback[0].ExternalIP).To(gomega.Equal(f.fallback.Status.Items[0].EgressIP), "use the assigned catch-all address")
	}
}

func (f *selectiveEgressFixture) testSelectorRetry() {
	// Pod retries can observe a selector edit before its EgressIP handler runs.
	pendingCatchAll := f.one.DeepCopy()
	pendingCatchAll.Spec.TrafficSelector = nil
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(pendingCatchAll)).To(gomega.Succeed(), "update the cached EgressIP")
	applied, _ := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(applied.activeEgressIPs[f.one.Name].traffic.selective()).To(gomega.BeTrue(), "retain the selective snapshot until reconciliation")
	// Retire stale applied traffic even while the pod's port cache entry is unavailable.
	f.portCache.remove(f.pod, f.nadKey)
	f.g.Expect(f.controller.addPodEgressIPAssignmentsWithLock(f.network, pendingCatchAll, pendingCatchAll.Status.Items,
		getEgressIPPktMark(pendingCatchAll.Name, pendingCatchAll.Annotations), f.pod, nil)).To(gomega.Succeed(), "reconcile the new catch-all against the pod")
	f.assertOwners(2)
	f.portCache.add(f.pod, "", f.nadKey, f.network.GetNetworkName(), "", f.mac, f.podIPs)
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(f.one)).To(gomega.Succeed(), "update the cached EgressIP")
	f.g.Expect(f.controller.addPodEgressIPAssignmentsWithLock(f.network, f.one, f.one.Status.Items, getEgressIPPktMark(f.one.Name, f.one.Annotations), f.pod, nil)).To(gomega.Succeed(), "apply the owner pod assignments")
	f.assertOwners(3)
}

func (f *selectiveEgressFixture) testInvalidSelectors() {
	// Invalid legacy selectors withdraw the owner, including at startup.
	for _, selector := range []*metav1.LabelSelector{
		{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "class", Operator: "Invalid"}}}, {},
	} {
		invalid := f.one.DeepCopy()
		invalid.Spec.TrafficSelector = selector
		f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(invalid)).To(gomega.Succeed(), "update the cached EgressIP")
		f.g.Expect(f.controller.reconcileEgressIP(f.one, invalid)).To(gomega.Succeed(), "reconcile EgressIP assignments")
		f.assertOwners(2)
		f.restartNetwork()
		f.g.Expect(f.controller.reconcileTrafficClass(f.class)).To(gomega.Succeed(), "apply TrafficClass selection changes")
		as, err := f.addressSets.GetAddressSet(f.destinationSetIDs(f.one.Name))
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the destination set after resolution retry")
		v4, v6 := as.GetAddresses()
		f.g.Expect(append(v4, v6...)).To(gomega.BeEmpty())
		v4Name, v6Name := as.GetASHashNames()
		asName := v4Name
		if f.ipv6 {
			asName = v6Name
		}
		traffic, err := f.controller.egressTrafficMatchesFor(invalid)
		match := traffic.match(f.ipv6)
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the resolved owner traffic match")
		f.g.Expect(match).To(gomega.Equal(fmt.Sprintf("(%s.dst == $%s)", f.family, asName)))
		f.assertOwners(2)
		state, _ := f.controller.podAssignment.Load(getPodKey(f.pod))
		f.g.Expect(state.activeEgressIPs).NotTo(gomega.HaveKey(f.one.Name))
		f.g.Expect(state.standbyEgressIPNames.Has(f.one.Name)).To(gomega.BeFalse(), "keep invalid selective owners out of the standby set")
		policies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(f.nb, func(p *nbdb.LogicalRouterPolicy) bool {
			name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
			return name == f.one.Name
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list policies after invalid selection")
		f.g.Expect(policies).To(gomega.BeEmpty())
		nats, err := libovsdbops.FindNATsWithPredicate(f.nb, func(n *nbdb.NAT) bool {
			name, _ := getEIPLRPObjK8MetaData(n.ExternalIDs)
			return name == f.one.Name
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list NATs after invalid selection")
		f.g.Expect(nats).To(gomega.BeEmpty())
		f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(f.one)).To(gomega.Succeed(), "update the cached EgressIP")
		f.g.Expect(f.controller.reconcileEgressIP(invalid, f.one)).To(gomega.Succeed(), "reconcile EgressIP assignments")
		f.assertOwners(3)
	}
}

func (f *selectiveEgressFixture) testFamilyChange() {
	f.restartNetwork()
	f.assertOwners(3)
	// Change the actual assignment family while both pod families are present.
	updated := f.one.DeepCopy()
	updated.Status.Items[0].EgressIP = "2001:db8:1::10"
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(updated)).To(gomega.Succeed(), "update the cached EgressIP")
	f.g.Expect(f.controller.reconcileEgressIP(f.one, updated)).To(gomega.Succeed(), "reconcile EgressIP assignments")
	policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
		name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
		return name == f.one.Name && isEgressIPReroutePriority(p.Priority)
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list policies after owner update")
	f.g.Expect(policies).To(gomega.HaveLen(1))
	f.g.Expect(policies[0].Match).To(gomega.HavePrefix("ip6.src == " + f.podIPs[1].IP.String() + " && "))
	f.assertOwners(3)
	if f.network.IsDefault() {
		// Reassign through the real EgressIP handler to a remote egress node.
		remote := f.node.DeepCopy()
		remote.Name = "remote"
		remote.Annotations["k8s.ovn.org/node-transit-switch-port-ifaddr"] = `{"ipv4":"100.88.0.3/16","ipv6":"fd97::3/64"}`
		f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the test node")
		f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "populate the controller node cache")
		moved := updated.DeepCopy()
		moved.Status.Items[0].Node = remote.Name
		f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(moved)).To(gomega.Succeed(), "update the cached EgressIP")
		f.g.Expect(f.controller.reconcileEgressIP(updated, moved)).To(gomega.Succeed(), "reconcile EgressIP assignments")
		policies, err = libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
			name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
			return name == f.one.Name && isEgressIPReroutePriority(p.Priority)
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list policies after owner reassignment")
		f.g.Expect(policies).To(gomega.HaveLen(1))
		f.g.Expect(policies[0].Nexthops).To(gomega.Equal([]string{"fd97::3"}))
		f.assertOwners(3)
	}
}

func (f *selectiveEgressFixture) testRemotePod() {
	// A remote pod needs filtered steering in the egress node's zone too.
	remote := f.node.DeepCopy()
	remote.Name = "remote-pod-node"
	remote.Annotations["k8s.ovn.org/node-transit-switch-port-ifaddr"] = `{"ipv4":"100.88.0.3/16","ipv6":"fd97::3/64"}`
	f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the test node")
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "populate the controller node cache")
	remotePod := f.pod.DeepCopy()
	remotePod.Spec.NodeName = remote.Name
	traffic, err := f.controller.egressTrafficMatchesFor(f.one)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get traffic matches before moving the pod")
	state, found := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(found).To(gomega.BeTrue(), "read the original pod assignment")
	assignment := state.activeEgressIPs[f.one.Name]
	f.g.Expect(assignment).NotTo(gomega.BeNil(), "read the original owner's assignment")
	f.g.Expect(f.controller.deletePodEgressIPAssignment(f.network, f.one.Name, f.one.Status.Items[0], f.pod, assignment, nil)).To(gomega.Succeed(), "remove the pod assignment status")
	applied := assignment.egressStatuses
	f.g.Expect(f.controller.addPodEgressIPAssignment(f.network, f.one.Name, f.one.Status.Items[0], getEgressIPPktMark(f.one.Name, f.one.Annotations), remotePod, f.podIPs, traffic, applied)).To(gomega.Succeed(), "apply the pod assignment status")
	filtered, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
		name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
		return name == f.one.Name && p.Priority == types.EgressIPSelectiveReroutePriority
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list policies after moving the pod")
	f.g.Expect(filtered).To(gomega.HaveLen(1))
	f.g.Expect(filtered[0].Match).To(gomega.Equal(fmt.Sprintf("%s.src == %s && %s", f.family, f.podIPs[0].IP, traffic.match(f.ipv6))), "retain the remote pod source and selective destination match")
	f.g.Expect(filtered[0].Nexthops).To(gomega.Equal([]string{strings.Split(f.joinIP, "/")[0]}))
	f.g.Expect(f.controller.deletePodEgressIPAssignment(f.network, f.one.Name, f.one.Status.Items[0], remotePod, assignment, nil)).To(gomega.Succeed(), "remove the pod assignment status")
	f.g.Expect(f.controller.addPodEgressIPAssignment(f.network, f.one.Name, f.one.Status.Items[0], getEgressIPPktMark(f.one.Name, f.one.Annotations), f.pod, f.podIPs, traffic, applied)).To(gomega.Succeed(), "apply the pod assignment status")
}

func (f *selectiveEgressFixture) testConflictRecovery() {
	// An overlap withdraws the losing owner's whole assignment and can recover.
	originalPeer := f.peerClass.DeepCopy()
	f.peerClass = f.peerClass.DeepCopy()
	f.peerClass.Spec.Matches = append(f.peerClass.Spec.Matches, trafficv1.TrafficMatch{DestinationCIDR: f.cidr})
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Update(f.peerClass)).To(gomega.Succeed(), "update the cached TrafficClass")
	f.g.Expect(f.controller.reconcileTrafficClass(f.peerClass)).To(gomega.Succeed(), "apply TrafficClass selection changes")
	assertWinner := func() {
		f.assertOwners(2)
		state, _ := f.controller.podAssignment.Load(getPodKey(f.pod))
		f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(f.one.Name), "keep the oldest selective owner")
		f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(f.fallback.Name), "keep the catch-all owner")
		policies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(f.nb, func(policy *nbdb.LogicalRouterPolicy) bool {
			owner, _ := getEIPLRPObjK8MetaData(policy.ExternalIDs)
			return owner == f.two.Name
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list policies for the losing owner")
		f.g.Expect(policies).To(gomega.BeEmpty(), "remove reroute and mark policies for the losing owner")
		nats, err := libovsdbops.FindNATsWithPredicate(f.nb, func(nat *nbdb.NAT) bool {
			owner, _ := getEIPLRPObjK8MetaData(nat.ExternalIDs)
			return owner == f.two.Name
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list NAT rows for the losing owner")
		f.g.Expect(nats).To(gomega.BeEmpty(), "remove SNAT for the losing owner")
	}
	assertWinner()
	f.restartNetwork()
	assertWinner()
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Update(originalPeer)).To(gomega.Succeed(), "update the cached TrafficClass")
	f.g.Expect(f.controller.reconcileTrafficClass(originalPeer)).To(gomega.Succeed(), "apply TrafficClass selection changes")
	f.assertOwners(3)
}

func (f *selectiveEgressFixture) testClassUpdates() {
	// L4 edits rebuild the owner; a peer's assignment survives.
	f.class = f.class.DeepCopy()
	f.class.Spec.Matches[1].Protocols[0].UDP.DestinationPort = &trafficv1.Port{Number: ptr.To[int32](5060)}
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Update(f.class)).To(gomega.Succeed(), "update the cached TrafficClass")
	f.controller.addressSetFactory = &failingTrafficAddressSets{AddressSetFactory: f.addressSets, failAdd: true}
	f.g.Expect(f.controller.reconcileTrafficClass(f.class)).To(gomega.MatchError(gomega.ContainSubstring("injected served-pod address-set failure")))
	f.g.Expect(f.controller.reconcileTrafficClass(f.class)).To(gomega.Succeed(), "apply TrafficClass selection changes")
	f.controller.addressSetFactory = f.addressSets
	f.assertOwners(3)
	policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
		return strings.HasPrefix(p.ExternalIDs[libovsdbops.ObjectNameKey.String()], "one_")
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list policies after class label change")
	f.g.Expect(policies).To(gomega.HaveLen(1))
	f.g.Expect(policies[0].Match).To(gomega.ContainSubstring("udp.dst == 5060"))
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Delete(f.class)).To(gomega.Succeed(), "remove the cached TrafficClass")
	f.g.Expect(f.controller.reconcileTrafficClass(f.class)).To(gomega.Succeed(), "apply TrafficClass selection changes")
	f.assertOwners(2)
	empty, err := f.addressSets.GetAddressSet(f.destinationSetIDs(f.one.Name))
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the empty destination set after class deletion")
	v4, v6 := empty.GetAddresses()
	f.g.Expect(append(v4, v6...)).To(gomega.BeEmpty())
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Add(f.class)).To(gomega.Succeed(), "cache the test TrafficClass")
	f.g.Expect(f.controller.reconcileTrafficClass(f.class)).To(gomega.Succeed(), "apply TrafficClass selection changes")
	catchAll := f.one.DeepCopy()
	catchAll.Spec.TrafficSelector = nil
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(catchAll)).To(gomega.Succeed(), "update the cached EgressIP")
	f.g.Expect(f.controller.reconcileEgressIP(f.one, catchAll)).To(gomega.Succeed(), "reconcile EgressIP assignments")
	f.assertOwners(2)
	_, staged := f.controller.trafficMatches.Load(f.one.Name)
	f.g.Expect(staged).To(gomega.BeFalse(), "retire the staged match on selector removal")
	f.g.Expect(f.controller.StartNetworkReconciler()).To(gomega.Succeed(), "process cleanup after switching to catch-all")
	defer f.controller.StopNetworkReconciler()
	f.g.Eventually(func() ([]*nbdb.AddressSet, error) {
		return libovsdbops.FindAddressSetsWithPredicate(f.nb, func(as *nbdb.AddressSet) bool {
			return strings.HasPrefix(as.ExternalIDs[libovsdbops.ObjectNameKey.String()], egressIPDestinationNetworksPrefix+f.one.Name+"/")
		})
	}, 5*time.Second).Should(gomega.BeEmpty(), "remove all of the catch-all owner's obsolete destination sets")
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(f.one)).To(gomega.Succeed(), "update the cached EgressIP")
	f.g.Expect(f.controller.reconcileEgressIP(catchAll, f.one)).To(gomega.Succeed(), "reconcile EgressIP assignments")
	f.assertOwners(3)
}

func (f *selectiveEgressFixture) testPodIPReplacement() {
	var err error
	// Rebuild all owners after an IP replacement.
	oldIPs := f.podIPs
	f.pod = f.pod.DeepCopy()
	f.podIPs = ovntest.MustParseIPNets(f.podPrefix + "20" + f.podMask)
	f.pod.Annotations, err = util.MarshalPodAnnotation(nil, &util.PodAnnotation{IPs: f.podIPs, MAC: f.mac, Role: types.NetworkRolePrimary}, f.nadKey)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "annotate changed pod IPs")
	f.pod.Status.PodIP = f.podIPs[0].IP.String()
	f.pod.Status.PodIPs = []corev1.PodIP{{IP: f.pod.Status.PodIP}}
	f.g.Expect(f.watchFactory.PodCoreInformer().Informer().GetStore().Update(f.pod)).To(gomega.Succeed(), "update the cached pod")
	f.portCache.add(f.pod, "", f.nadKey, f.network.GetNetworkName(), "", f.mac, f.podIPs)
	ownersToUpdate := []*eipv1.EgressIP{f.fallback, f.one, f.two}
	for i, owner := range ownersToUpdate {
		f.g.Expect(f.controller.addPodEgressIPAssignmentsWithLock(f.network, owner, owner.Status.Items, getEgressIPPktMark(owner.Name, owner.Annotations), f.pod, nil)).To(gomega.Succeed(), "apply the owner pod assignments")
		if i < len(ownersToUpdate)-1 {
			// Peers still use the old IP until their own assignments are replaced.
			f.assertServedPodIPs(append(oldIPs, f.podIPs...))
		} else {
			f.assertServedPodIPs(f.podIPs)
		}
	}
	f.assertOwners(3)
}

type rejectIPv4RerouteInsert struct {
	libovsdbclient.Client
}

func (c rejectIPv4RerouteInsert) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	for _, op := range ops {
		if op.Op == ovsdb.OperationInsert && op.Table == nbdb.LogicalRouterPolicyTable {
			match, _ := op.Row["match"].(string)
			if strings.HasPrefix(match, "ip4.src == ") {
				return nil, fmt.Errorf("injected IPv4 reroute insert failure")
			}
		}
	}
	return c.Client.Transact(ctx, ops...)
}

func TestPodIPReplacementKeepsUnchangedFamily(t *testing.T) {
	for _, test := range []struct {
		name      string
		selective bool
	}{
		{name: "catch-all keeps served IP"},
		{name: "selective keeps IPv6 reroute", selective: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			testPodIPReplacementKeepsUnchangedFamily(t, test.selective)
		})
	}
}

func (f *selectiveEgressFixture) addIPv6Status(owner *eipv1.EgressIP) {
	f.t.Helper()
	remote := f.node.DeepCopy()
	remote.Name = "second-egress-node"
	remote.Annotations[util.OvnTransitSwitchPortAddr] = `{"ipv6":"fd97::3/64"}`
	f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the IPv6 egress node")
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe both egress nodes")
	owner.Status.Items = append(owner.Status.Items, eipv1.EgressIPStatusItem{Node: remote.Name, EgressIP: "2001:db8:1::12"})
}

func testPodIPReplacementKeepsUnchangedFamily(t *testing.T, selective bool) {
	t.Helper()
	f := newSelectiveEgressFixture(t, "default", "dual-stack")
	owner := f.fallback
	if selective {
		owner = f.one
	}
	owner = owner.DeepCopy()
	f.addIPv6Status(owner)
	apply := func(pod *corev1.Pod) error {
		return f.controller.addPodEgressIPAssignmentsWithLock(f.network, owner, owner.Status.Items, getEgressIPPktMark(owner.Name, owner.Annotations), pod, nil)
	}
	f.g.Expect(apply(f.pod)).To(gomega.Succeed(), "serve the original pod IPs")
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.HaveLen(len(owner.Status.Items)), "program a reroute for each original egress assignment")
	f.assertServedPodIPs(f.podIPs)
	var oldIPv6Reroute *nbdb.LogicalRouterPolicy
	for _, policy := range f.reroutes(owner.Name) {
		if strings.HasPrefix(policy.Match, "ip6.src == ") {
			oldIPv6Reroute = policy
		}
	}

	pod := f.pod.DeepCopy()
	ips := append(ovntest.MustParseIPNets("10.128.0.20/24"), f.podIPs[1])
	var err error
	pod.Annotations, err = util.MarshalPodAnnotation(nil, &util.PodAnnotation{IPs: ips, MAC: f.mac, Role: types.NetworkRolePrimary}, f.nadKey)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "replace only the IPv4 pod IP")
	f.portCache.add(pod, "", f.nadKey, f.network.GetNetworkName(), "", f.mac, ips)
	f.controller.nbClient = rejectIPv4RerouteInsert{Client: f.nb}
	f.g.Expect(apply(pod)).To(gomega.MatchError(gomega.ContainSubstring("injected IPv4 reroute insert failure")), "fail programming after removing the old IPv4 membership")
	f.assertServedPodIPs(ips[1:])
	if selective {
		f.g.Expect(oldIPv6Reroute).NotTo(gomega.BeNil(), "capture the live IPv6 reroute")
		f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(oldIPv6Reroute), "retain the same IPv6 reroute through the IPv4 failure")
	}

	f.controller.nbClient = f.nb
	f.g.Expect(apply(pod)).To(gomega.Succeed(), "publish the new IPv4 membership on retry")
	f.assertServedPodIPs(ips)
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.HaveLen(2), "restore both reroutes after retry")
}

func TestSelectiveStatusAddContinuesAfterFailure(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "dual-stack")
	owner := f.one.DeepCopy()
	f.addIPv6Status(owner)
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(owner)).To(gomega.Succeed(), "cache both assigned statuses")
	served, err := f.addressSets.GetAddressSet(getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, f.network.GetNetworkName(), f.controller.controllerName))
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the served-pod address set")
	f.g.Expect(served.SetAddresses(nil)).To(gomega.Succeed(), "start with neither pod address published")
	f.assertServedPodIPs(nil)
	f.controller.nbClient = rejectIPv4RerouteInsert{Client: f.nb}
	f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(
		gomega.MatchError(gomega.ContainSubstring("injected IPv4 reroute insert failure")), "retry the failed IPv4 status")
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(gomega.HaveField("Match", gomega.HavePrefix("ip6.src == "+f.podIPs[1].IP.String()))),
		"install the next status despite the IPv4 failure")
	f.assertServedPodIPs(f.podIPs[1:])

	f.controller.nbClient = f.nb
	f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "apply both statuses after retry")
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.HaveLen(2), "install the missing IPv4 reroute")
	f.assertServedPodIPs(f.podIPs)
}

func TestSelectiveServedPodIPsFollowAssignedFamilies(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "dual-stack")
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	for _, peer := range []*eipv1.EgressIP{f.two, f.fallback} {
		f.g.Expect(owners.Delete(peer)).To(gomega.Succeed(), "isolate the selective owner")
	}
	served, err := f.addressSets.GetAddressSet(getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, f.network.GetNetworkName(), f.controller.controllerName))
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the served-pod address set")
	f.g.Expect(served.SetAddresses(nil)).To(gomega.Succeed(), "start before live membership publication")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "reconcile the IPv4-only assignment")
	f.assertServedPodIPs(f.podIPs[:1])
	f.restartNetwork()
	f.assertServedPodIPs(f.podIPs[:1])

	dual := f.one.DeepCopy()
	f.addIPv6Status(dual)
	v4Class := f.class.DeepCopy()
	v4Class.Spec.Matches = v4Class.Spec.Matches[:2]
	classes := f.watchFactory.TrafficClassInformer().Informer().GetStore()
	f.g.Expect(classes.Update(v4Class)).To(gomega.Succeed(), "observe destinations for IPv4 only")
	f.g.Expect(f.controller.reconcileTrafficClass(v4Class)).To(gomega.Succeed(), "apply the IPv4-only selection")
	f.g.Expect(owners.Update(dual)).To(gomega.Succeed(), "observe the second family assignment")
	f.g.Expect(f.controller.reconcileEgressIP(f.one, dual)).To(gomega.Succeed(), "apply both assigned statuses")
	f.assertServedPodIPs(f.podIPs[:1])
	f.restartNetwork()
	f.assertServedPodIPs(f.podIPs[:1])

	f.g.Expect(owners.Add(f.fallback)).To(gomega.Succeed(), "observe a catch-all peer")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.fallback)).To(gomega.Succeed(), "serve both families through the catch-all")
	f.assertServedPodIPs(f.podIPs)
	f.g.Expect(owners.Delete(f.fallback)).To(gomega.Succeed(), "remove the catch-all peer")
	f.g.Expect(f.controller.reconcileEgressIP(f.fallback, nil)).To(gomega.Succeed(), "retain only the selective owner's served family")
	f.assertServedPodIPs(f.podIPs[:1])

	f.g.Expect(classes.Update(f.class)).To(gomega.Succeed(), "restore destinations for both families")
	f.g.Expect(f.controller.reconcileTrafficClass(f.class)).To(gomega.Succeed(), "serve both pod IP families")
	f.assertServedPodIPs(f.podIPs)

	ipv6Only := dual.DeepCopy()
	ipv6Only.Status.Items = ipv6Only.Status.Items[1:]
	f.g.Expect(owners.Update(ipv6Only)).To(gomega.Succeed(), "observe withdrawal of the IPv4 assignment")
	f.g.Expect(f.controller.reconcileEgressIP(dual, ipv6Only)).To(gomega.Succeed(), "withdraw membership only for the retired family")
	f.assertServedPodIPs(f.podIPs[1:])
	f.restartNetwork()
	f.assertServedPodIPs(f.podIPs[1:])
}

func TestSelectiveStartupPublishesOnlyRecoveredSources(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "dual-stack")
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	for _, peer := range []*eipv1.EgressIP{f.two, f.fallback} {
		f.g.Expect(owners.Delete(peer)).To(gomega.Succeed(), "isolate the selective owner")
	}
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "program IPv4 before startup")
	dual := f.one.DeepCopy()
	f.addIPv6Status(dual)
	f.g.Expect(owners.Update(dual)).To(gomega.Succeed(), "assign IPv6 while offline")
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	f.restartNetwork()
	f.assertServedPodIPs(f.podIPs[:1])
	f.g.Expect(f.reroutes(dual.Name)).To(gomega.HaveLen(1), "start with only the recovered IPv4 steering")

	f.controller.nodeState.Delete(dual.Status.Items[1].Node)
	f.g.Expect(f.controller.reconcileEgressIP(nil, dual)).To(gomega.MatchError(gomega.ContainSubstring("before observing egress node")), "fail to replay the unrecovered family")
	f.assertServedPodIPs(f.podIPs[:1])
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe the IPv6 egress node")
	f.g.Expect(f.controller.reconcileEgressIP(nil, dual)).To(gomega.Succeed(), "program IPv6 on retry")
	f.assertServedPodIPs(f.podIPs)
}

func TestSelectiveStartupDoesNotCreditAnUninstalledNextHop(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	for _, peer := range []*eipv1.EgressIP{f.two, f.fallback} {
		f.g.Expect(owners.Delete(peer)).To(gomega.Succeed(), "isolate the selective owner")
	}
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "program the original IPv4 assignment")
	remote := f.node.DeepCopy()
	remote.Name = "second-egress-node"
	remote.Annotations[util.OvnTransitSwitchPortAddr] = `{"ipv4":"100.88.0.3/16"}`
	f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the new egress node")
	both := f.one.DeepCopy()
	both.Status.Items = append(both.Status.Items, eipv1.EgressIPStatusItem{Node: remote.Name, EgressIP: "198.51.100.19"})
	f.g.Expect(owners.Update(both)).To(gomega.Succeed(), "assign a second IPv4 address while offline")
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	f.restartNetwork()
	f.assertServedPodIPs(f.podIPs)
	f.g.Expect(f.controller.reconcileEgressIP(nil, both)).To(gomega.MatchError(gomega.ContainSubstring("before observing egress node")), "leave the new hop uninstalled when replay cannot program it")

	replacement := both.DeepCopy()
	replacement.Status.Items = replacement.Status.Items[1:]
	f.g.Expect(owners.Update(replacement)).To(gomega.Succeed(), "remove the only installed hop")
	f.g.Expect(f.controller.reconcileEgressIP(both, replacement)).To(gomega.Succeed(), "withdraw the original assignment")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "no installed hop remains")
	f.assertServedPodIPs(nil)

	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe the replacement egress node")
	f.g.Expect(f.controller.reconcileEgressIP(nil, replacement)).To(gomega.Succeed(), "publish membership after programming the new hop")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(gomega.HaveField("Nexthops", gomega.ConsistOf("100.88.0.3"))), "verify that the replacement's own hop was installed")
	f.assertServedPodIPs(f.podIPs)
}

type rejectSelectiveWithdrawal struct {
	libovsdbclient.Client
	policyUUID string
	addresses  bool
}

func (c *rejectSelectiveWithdrawal) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	for _, op := range ops {
		if c.addresses && op.Table == "Address_Set" && op.Op == ovsdb.OperationMutate {
			return nil, fmt.Errorf("injected served address removal failure")
		}
		if op.Table != "Logical_Router_Policy" || op.Op != ovsdb.OperationDelete {
			continue
		}
		for _, condition := range op.Where {
			if id, ok := condition.Value.(ovsdb.UUID); ok && condition.Column == "_uuid" && id.GoUUID == c.policyUUID {
				return nil, fmt.Errorf("injected IPv6 withdrawal failure")
			}
		}
	}
	return c.Client.Transact(ctx, ops...)
}

func TestSelectivePartialWithdrawalRetriesServedAddressCleanup(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "dual-stack")
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	for _, peer := range []*eipv1.EgressIP{f.two, f.fallback} {
		f.g.Expect(owners.Delete(peer)).To(gomega.Succeed(), "isolate the withdrawing owner")
	}
	dual := f.one.DeepCopy()
	dual.Spec.PodSelector.MatchLabels = map[string]string{"app": "test"}
	f.addIPv6Status(dual)
	f.g.Expect(owners.Update(dual)).To(gomega.Succeed(), "observe the dual-stack assignment")
	f.g.Expect(f.controller.reconcileEgressIP(nil, dual)).To(gomega.Succeed(), "program both families")
	f.assertServedPodIPs(f.podIPs)
	policies := f.reroutes(dual.Name)
	ipv6 := slices.IndexFunc(policies, func(p *nbdb.LogicalRouterPolicy) bool { return strings.HasPrefix(p.Match, "ip6.src == ") })
	f.g.Expect(ipv6).To(gomega.BeNumerically(">=", 0), "find the IPv6 policy to block")
	blocked := &rejectSelectiveWithdrawal{Client: f.nb, policyUUID: policies[ipv6].UUID, addresses: true}
	f.controller.nbClient = blocked
	f.controller.addressSetFactory = addressset.NewOvnAddressSetFactory(blocked, true, true)
	pod := f.pod.DeepCopy()
	pod.Labels["app"] = "unselected"
	withdraw := func() error { return f.controller.reconcileEgressIPPod(f.pod, pod) }
	f.g.Expect(withdraw()).To(gomega.MatchError(gomega.And(
		gomega.ContainSubstring("injected IPv6 withdrawal failure"),
		gomega.ContainSubstring("injected served address removal failure"),
	)), "attempt shared membership cleanup despite a failed status withdrawal")
	f.g.Expect(f.reroutes(dual.Name)).To(gomega.ConsistOf(policies[ipv6]), "withdraw IPv4 steering independently")
	f.assertServedPodIPs(f.podIPs)
	blocked.addresses = false
	f.g.Expect(withdraw()).To(gomega.MatchError(gomega.ContainSubstring("injected IPv6 withdrawal failure")), "retry IPv4 membership while IPv6 is still blocked")
	f.assertServedPodIPs(f.podIPs[1:])
	f.controller.nbClient = f.nb
	f.controller.addressSetFactory = f.addressSets
	f.g.Expect(withdraw()).To(gomega.Succeed(), "finish withdrawal when IPv6 cleanup can proceed")
	f.assertServedPodIPs(nil)
}

func TestSelectivePeerRetainsOnlyServedMembership(t *testing.T) {
	for _, recovered := range []bool{false, true} {
		t.Run(fmt.Sprintf("recovered=%t", recovered), func(t *testing.T) {
			f := newSelectiveEgressFixture(t, "default", "IPv4")
			owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
			f.g.Expect(owners.Delete(f.fallback)).To(gomega.Succeed(), "isolate the two selective owners")
			f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "serve the pod before adding its peer")
			if recovered {
				f.g.Expect(f.controller.reconcileEgressIP(nil, f.two)).To(gomega.Succeed(), "install the healthy peer")
				f.restartNetwork()
			} else {
				f.controller.nbClient = rejectIPv4RerouteInsert{Client: f.nb}
				f.g.Expect(f.controller.reconcileEgressIP(nil, f.two)).To(gomega.MatchError(gomega.ContainSubstring("injected IPv4 reroute insert failure")), "fail the peer's write before publication")
				f.controller.nbClient = f.nb
				f.g.Expect(f.reroutes(f.two.Name)).To(gomega.BeEmpty(), "confirm the failed peer installed no steering")
			}
			f.assertServedPodIPs(f.podIPs)
			f.g.Expect(owners.Delete(f.one)).To(gomega.Succeed(), "retire the first owner")
			f.g.Expect(f.controller.reconcileEgressIP(f.one, nil)).To(gomega.Succeed(), "release the first owner's membership")
			if recovered {
				f.assertServedPodIPs(f.podIPs)
			} else {
				f.assertServedPodIPs(nil)
				f.g.Expect(f.controller.reconcileEgressIP(nil, f.two)).To(gomega.Succeed(), "retry the pending peer")
				f.assertServedPodIPs(f.podIPs)
			}
		})
	}
}

func (f *selectiveEgressFixture) legacyFallbackPolicy() nbdb.LogicalRouterPolicy {
	f.t.Helper()
	policies := f.reroutes(f.fallback.Name)
	f.g.Expect(policies).To(gomega.HaveLen(1), "find the catch-all policy before migration")
	legacy := *policies[0]
	legacy.Priority = types.EgressIPLegacyReroutePriority
	legacyIDs, err := libovsdbops.NewDbObjectIDsFromExternalIDs(libovsdbops.LogicalRouterPolicyEgressIP, legacy.ExternalIDs)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "decode legacy policy ownership IDs")
	legacyIDs = legacyIDs.AddIDs(map[libovsdbops.ExternalIDKey]string{libovsdbops.PriorityKey: fmt.Sprint(types.EgressIPLegacyReroutePriority)})
	legacy.ExternalIDs = legacyIDs.GetExternalIDs()
	return legacy
}

func (f *selectiveEgressFixture) testStartupRepair() {
	// A cache restart must reconstruct each persisted owner, including legacy priority 100.
	legacy := f.legacyFallbackPolicy()
	ops, err := libovsdbops.UpdateLogicalRouterPoliciesOps(f.nb, nil, &legacy)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage the catch-all policy at its original priority")
	_, err = libovsdbops.TransactAndCheck(f.nb, ops)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "persist only the legacy-priority catch-all policy")
	f.g.Expect(f.reroutes(f.fallback.Name)).To(gomega.ConsistOf(gomega.HaveField("Priority", types.EgressIPLegacyReroutePriority)), "verify the startup fixture has no current catch-all row")
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()

	// Repair must recreate a missing mark even when all remaining marks are valid.
	f.g.Expect(libovsdbops.DeleteLogicalRouterPoliciesWithPredicate(f.nb, f.gateway, func(p *nbdb.LogicalRouterPolicy) bool {
		name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
		return isEgressIPMarkPriority(p.Priority) && name == f.one.Name
	})).To(gomega.Succeed(), "remove a gateway mark to test startup repair")
	f.restartNetwork()
	f.g.Expect(f.reroutes(f.fallback.Name)).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("Priority", types.EgressIPCatchAllReroutePriority),
		gomega.HaveField("ExternalIDs", gomega.HaveKeyWithValue(libovsdbops.PriorityKey.String(), fmt.Sprint(types.EgressIPCatchAllReroutePriority))),
		gomega.HaveField("Nexthops", gomega.ConsistOf(legacy.Nexthops)),
	)), "migrate the legacy catch-all during network startup, before replay")
	f.assertOwners(3)
	f.assertGatewayMarks(3)
	cache, err := f.controller.generateCacheForEgressIP(egressIPAllNetworks)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "generate the restart repair cache")
	cache.trafficMatches, err = f.controller.syncEgressTraffic(cache.trafficSnapshot)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage restart traffic matches")
	// A peer's local assignment must not keep another owner's gateway mark alive.
	cache.egressIPNameToAssignedNodes[f.one.Name] = []string{"other-node"}
	cache.egressIPToAssignedNodes[f.one.Name] = map[string]string{f.one.Status.Items[0].EgressIP: "other-node"}
	f.g.Expect(f.controller.syncStaleGWMarkRules(cache, egressIPAllNetworks)).To(gomega.Succeed(), "repair stale gateway mark policies")
	f.assertGatewayMarks(2)
	matches := cache.trafficMatches
	cache, err = f.controller.generateCacheForEgressIP(egressIPAllNetworks)
	cache.trafficMatches = matches
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "regenerate the cache after clearing assignments")
	f.g.Expect(f.controller.syncStaleGWMarkRules(cache, egressIPAllNetworks)).To(gomega.Succeed(), "repair stale gateway mark policies")
	f.assertGatewayMarks(3)
	otherFamily := "2001:db8::10"
	if f.ipv6 {
		otherFamily = "198.51.100.10"
	}
	cache.egressIPToAssignedNodes[f.one.Name] = map[string]string{otherFamily: "node"}
	f.g.Expect(f.controller.syncStaleGWMarkRules(cache, egressIPAllNetworks)).To(gomega.Succeed(), "repair stale gateway mark policies")
	f.assertGatewayMarks(2)
	cache, err = f.controller.generateCacheForEgressIP(egressIPAllNetworks)
	cache.trafficMatches = matches
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "regenerate the cache after removing an owner")
	f.g.Expect(f.controller.syncStaleGWMarkRules(cache, egressIPAllNetworks)).To(gomega.Succeed(), "repair stale gateway mark policies")
	f.assertGatewayMarks(3)
}

func (f *selectiveEgressFixture) testGateDisableAndNetworkCleanup() {
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Delete(f.one)).To(gomega.Succeed(), "remove the cached EgressIP")
	f.g.Expect(f.controller.reconcileEgressIP(f.one, nil)).To(gomega.Succeed(), "reconcile EgressIP assignments")
	f.assertOwners(2)
	fallbackReroutes := f.reroutes(f.fallback.Name)
	f.g.Expect(fallbackReroutes).To(gomega.HaveLen(1), "capture the live catch-all reroute")
	var fallbackSNATs []*nbdb.NAT
	var fallbackMark *nbdb.LogicalRouterPolicy
	readGatewayMarks := func() []*nbdb.LogicalRouterPolicy {
		marks, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.gateway, func(p *nbdb.LogicalRouterPolicy) bool {
			return isEgressIPMarkPriority(p.Priority)
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list the gateway marks before live replay")
		return marks
	}
	if f.network.IsDefault() {
		fallbackSNATs = f.ownerSNATs(f.fallback.Name)
		f.g.Expect(fallbackSNATs).To(gomega.HaveLen(1), "capture the live catch-all SNAT")
		f.g.Expect(f.ownerSNATs(f.two.Name)).To(gomega.HaveLen(1), "start with a live selective SNAT")
	} else {
		marks := readGatewayMarks()
		f.g.Expect(marks).To(gomega.HaveLen(2), "start with a catch-all and selective gateway mark")
		for _, mark := range marks {
			if mark.Priority == types.EgressIPCatchAllSNATMarkPriority {
				fallbackMark = mark
			}
		}
		f.g.Expect(fallbackMark).NotTo(gomega.BeNil(), "capture the live catch-all gateway mark")
	}
	// With the gate off, selective peers withdraw without becoming catch-alls.
	config.OVNKubernetesFeature.EnableTrafficClass = false
	f.restartNetwork()
	f.g.Expect(f.reroutes(f.two.Name)).To(gomega.BeEmpty(), "withdraw the selective reroute before live replay")
	f.g.Expect(f.reroutes(f.fallback.Name)).To(gomega.ConsistOf(fallbackReroutes), "preserve the catch-all reroute")
	if f.network.IsDefault() {
		f.g.Expect(f.ownerSNATs(f.two.Name)).To(gomega.BeEmpty(), "withdraw selective SNAT before live replay")
		f.g.Expect(f.ownerSNATs(f.fallback.Name)).To(gomega.ConsistOf(fallbackSNATs), "preserve catch-all SNAT")
	} else {
		f.g.Expect(readGatewayMarks()).To(gomega.ConsistOf(fallbackMark), "withdraw only the selective mark before live replay")
	}
	f.g.Expect(f.controller.addPodEgressIPAssignmentsWithLock(f.network, f.fallback, f.fallback.Status.Items, getEgressIPPktMark(f.fallback.Name, f.fallback.Annotations), f.pod, nil)).To(gomega.Succeed(), "apply the owner pod assignments")
	f.g.Expect(f.controller.addPodEgressIPAssignmentsWithLock(f.network, f.two, f.two.Status.Items, getEgressIPPktMark(f.two.Name, f.two.Annotations), f.pod, nil)).To(gomega.Succeed(), "apply the owner pod assignments")
	state, _ := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(state.activeEgressIPs).To(gomega.HaveLen(1))
	f.g.Expect(state.standbyEgressIPNames).To(gomega.BeEmpty())
	remaining, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool { return isEgressIPReroutePriority(p.Priority) })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list remaining catch-all policies with the gate disabled")
	f.g.Expect(remaining).To(gomega.HaveLen(1))
	f.g.Expect(remaining[0].Priority).To(gomega.Equal(types.EgressIPCatchAllReroutePriority))
	f.g.Expect(remaining[0].Match).To(gomega.Equal(f.family + ".src == " + f.podIPs[0].IP.String()))
	// Restart reconstruction must include every namespace sharing a network.
	peerPod := f.pod.DeepCopy()
	peerPod.Namespace = "peer"
	f.networkManager.PrimaryNetworks[peerPod.Namespace] = f.network
	f.g.Expect(f.watchFactory.NamespaceCoreInformer().Informer().GetStore().Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: peerPod.Namespace, Labels: map[string]string{corev1.LabelMetadataName: peerPod.Namespace}}})).To(gomega.Succeed(), "cache the test namespace")
	f.g.Expect(f.watchFactory.PodCoreInformer().Informer().GetStore().Add(peerPod)).To(gomega.Succeed(), "cache the test pod")
	f.portCache.add(peerPod, "", f.nadKey, f.network.GetNetworkName(), "", f.mac, f.podIPs)
	cache, err := f.controller.generateCacheForEgressIP(egressIPAllNetworks)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "generate the cache across namespaces sharing a network")
	f.g.Expect(cache.egressIPNameToPods[f.fallback.Name][f.network.GetNetworkName()].egressLocalPods).To(gomega.HaveLen(2))
	// Startup repair clears shared membership when owners select no pods.
	owners, err := f.watchFactory.GetEgressIPs()
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list owners before workload deselection")
	for _, owner := range owners {
		updated := owner.DeepCopy()
		updated.Spec.PodSelector = metav1.LabelSelector{MatchLabels: map[string]string{"missing": "pod"}}
		f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(updated)).To(gomega.Succeed(), "update the cached EgressIP")
	}
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	f.restartNetwork()
	stale, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool { return isEgressIPReroutePriority(p.Priority) })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "find stale policies after workload deselection")
	f.g.Expect(stale).To(gomega.BeEmpty())
	served, err := f.addressSets.GetAddressSet(getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, f.network.GetNetworkName(), f.controller.controllerName))
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the served-pod set after workload deselection")
	servedV4, servedV6 := served.GetAddresses()
	f.g.Expect(append(servedV4, servedV6...)).To(gomega.BeEmpty())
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

func TestEgressTrafficMigrationSkipsUnchangedRows(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "program the current EgressIP assignments")
	legacy := f.legacyFallbackPolicy()
	legacy.UUID = ""
	currentHops := f.reroutes(f.fallback.Name)[0].Nexthops
	legacy.Nexthops = []string{"100.64.0.3"}
	ops, err := libovsdbops.CreateOrUpdateLogicalRouterPolicyWithPredicateOps(f.nb, nil, f.router, &legacy, func(p *nbdb.LogicalRouterPolicy) bool {
		return p.ExternalIDs[libovsdbops.PrimaryIDKey.String()] == legacy.ExternalIDs[libovsdbops.PrimaryIDKey.String()]
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage a duplicate legacy catch-all policy")
	_, err = libovsdbops.TransactAndCheck(f.nb, ops)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "persist both legacy and current policies")
	f.g.Expect(f.reroutes(f.fallback.Name)).To(gomega.HaveLen(2), "exercise duplicate policy migration")
	matches := f.stageStartupTraffic()
	f.g.Expect(f.controller.migrateEgressIPReroutePriorities(nil, egressIPAllNetworks, egressIPMigration{matches: matches})).To(gomega.Succeed(), "migrate legacy EgressIP policies")
	f.g.Expect(f.reroutes(f.fallback.Name)).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("Priority", types.EgressIPCatchAllReroutePriority),
		gomega.HaveField("Nexthops", gomega.ConsistOf(append(slices.Clone(currentHops), legacy.Nexthops...))),
	)), "merge duplicate policies at the current priority")
	recording := libovsdbtest.NewRecordingClient(f.nb)
	f.controller.nbClient = recording
	f.g.Expect(f.controller.migrateEgressIPReroutePriorities(nil, egressIPAllNetworks, egressIPMigration{matches: matches})).To(gomega.Succeed(), "migrate legacy EgressIP policies")
	f.g.Expect(recording.Transactions).To(gomega.BeEmpty(), "unchanged migration must not rewrite policy or NAT rows")
	_, err = f.controller.migrateRouterEgressIPPoliciesOps(nil, "deleted-router", egressIPAllNetworks, egressIPMigration{matches: matches})
	f.g.Expect(err).To(gomega.Succeed(), "a router may disappear after the migration lists it")
}

func TestEgressTrafficMigrationRetainsMarkFromDuplicate(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.fallback)).To(gomega.Succeed(), "program the catch-all assignment")
	policies := f.reroutes(f.fallback.Name)
	f.g.Expect(policies).To(gomega.HaveLen(1), "find the catch-all reroute before adding a duplicate")
	catchAll := policies[0]
	const managementHop = "10.128.0.2"
	insert := f.legacyFallbackPolicy()
	insert.UUID = ""
	insert.Match += " && ip4.dst == 198.18.0.0/24"
	insert.Nexthops = []string{managementHop}
	insert.Options = map[string]string{"pkt_mark": types.EgressIPSecondaryInterfaceMark}
	ops, err := libovsdbops.CreateOrUpdateLogicalRouterPolicyWithPredicateOps(f.nb, nil, f.router, &insert, func(*nbdb.LogicalRouterPolicy) bool { return false })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage the filtered duplicate")
	_, err = libovsdbops.TransactAndCheck(f.nb, ops)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "persist the filtered duplicate")
	filteredRows := slices.DeleteFunc(f.reroutes(f.fallback.Name), func(policy *nbdb.LogicalRouterPolicy) bool {
		return policy.Priority != types.EgressIPSelectiveReroutePriority
	})
	f.g.Expect(filteredRows).To(gomega.HaveLen(1), "find exactly one persisted filtered duplicate")
	filtered := filteredRows[0]
	// The selector was removed offline. Keep the source-only row and merge in the filtered row's hop.
	ops, err = f.controller.migrateEgressIPPoliciesOps(nil, f.router, []*nbdb.LogicalRouterPolicy{catchAll, filtered}, egressIPMigration{
		matches: map[string]egressTrafficMatches{f.fallback.Name: {}},
		reroutes: map[string]egressRerouteRepair{filtered.UUID: {
			nextHops: filtered.Nexthops, updateManagementMark: true, managementHop: managementHop,
		}},
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "merge both reroute rows into the source-only policy")
	_, err = libovsdbops.TransactAndCheck(f.nb, ops)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "commit the merged policy")
	f.g.Expect(f.reroutes(f.fallback.Name)).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("UUID", catchAll.UUID),
		gomega.HaveField("Match", catchAll.Match),
		gomega.HaveField("Nexthops", gomega.ConsistOf(append(slices.Clone(catchAll.Nexthops), managementHop))),
		gomega.HaveField("Options", gomega.HaveKeyWithValue("pkt_mark", types.EgressIPSecondaryInterfaceMark)),
	)), "retain the mark required by the merged management hop")
}

func TestSelectiveLayer2GatewayMarksKeepEachSourceIP(t *testing.T) {
	f := newSelectiveEgressFixture(t, types.Layer2Topology, "IPv4")
	nad := &nadapi.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Name: "blue", Namespace: f.pod.Namespace},
		Spec: nadapi.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"0.4.0","type":"ovn-k8s-cni-overlay","name":"blue","netAttachDefName":"work/blue","topology":"layer2","role":"primary","subnets":"20.128.0.0/16,20.129.0.0/16","transitSubnet":"100.89.0.0/16"}`}}
	network, err := util.ParseNADInfo(nad)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "parse a primary Layer 2 NAD with two IPv4 subnets")
	f.networkManager.PrimaryNetworks[f.pod.Namespace] = network
	f.networkManager.NADNetworks[f.nadKey] = network
	f.pod = f.pod.DeepCopy()
	f.podIPs = append(f.podIPs, ovntest.MustParseIPNets("20.129.0.10/16")...)
	f.pod.Annotations, err = util.MarshalPodAnnotation(nil, &util.PodAnnotation{IPs: f.podIPs, MAC: f.mac, Role: types.NetworkRolePrimary}, f.nadKey)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "annotate one pod address per subnet")
	f.portCache.add(f.pod, "", f.nadKey, network.GetNetworkName(), "", f.mac, f.podIPs)
	f.g.Expect(f.watchFactory.PodCoreInformer().Informer().GetStore().Update(f.pod)).To(gomega.Succeed(), "observe both pod addresses")

	readMarks := func() []*nbdb.LogicalRouterPolicy {
		marks, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.gateway, func(p *nbdb.LogicalRouterPolicy) bool {
			owner, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
			return owner == f.one.Name && p.Priority == types.EgressIPSelectiveSNATMarkPriority
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read this owner's gateway marks")
		return marks
	}
	assertSources := func() {
		marks := readMarks()
		f.g.Expect(marks).To(gomega.HaveLen(2), "keep one mark for each IPv4 source")
		traffic, err := f.controller.egressTrafficMatchesFor(f.one)
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the staged selective match")
		expectedMark := f.one.Annotations[util.EgressIPMarkAnnotation]
		f.g.Expect(marks).To(gomega.ConsistOf(
			gomega.And(gomega.HaveField("Match", egressIPPolicyMatch(f.podIPs[0].IP, traffic.v4, true)),
				gomega.HaveField("Options", gomega.HaveKeyWithValue("pkt_mark", expectedMark))),
			gomega.And(gomega.HaveField("Match", egressIPPolicyMatch(f.podIPs[1].IP, traffic.v4, true)),
				gomega.HaveField("Options", gomega.HaveKeyWithValue("pkt_mark", expectedMark))),
		), "retain the current match and packet mark for both pod sources")
	}
	f.restartNetwork()
	assertSources()
	duplicate := *readMarks()[0]
	duplicate.UUID = ""
	duplicate.Match = egressIPPolicyMatch(egressPodIPFromMatch(duplicate.Match), "0 == 1", true)
	ops, err := libovsdbops.CreateOrUpdateLogicalRouterPolicyWithPredicateOps(f.nb, nil, f.gateway, &duplicate, func(*nbdb.LogicalRouterPolicy) bool { return false })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage a persisted copy of one gateway mark")
	_, err = libovsdbops.TransactAndCheck(f.nb, ops)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "persist the duplicate mark")
	f.g.Expect(readMarks()).To(gomega.HaveLen(3), "start repair with a duplicate for one source")
	f.restartNetwork()
	assertSources()
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "replay the live assignment for both pod IPs")
	assertSources()
	reroutes := f.reroutes(f.one.Name)
	f.g.Expect(reroutes).To(gomega.HaveLen(2), "record one reroute per source before restart")
	f.restartNetwork()
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(reroutes), "preserve both reroutes before live replay")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "reuse both the persisted marks and reroutes")
	assertSources()
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(reroutes), "preserve both reroutes on replay")
}

type rejectNATMigration struct {
	libovsdbclient.Client
}

func (c rejectNATMigration) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	for _, op := range ops {
		if op.Table == "NAT" && op.Op == ovsdb.OperationUpdate {
			return nil, fmt.Errorf("injected SNAT migration failure")
		}
	}
	return c.Client.Transact(ctx, ops...)
}

func assertTrafficMigrationTransaction(t *testing.T, transactions [][]ovsdb.Operation, rerouteMatch, snatTable, snatMatch string, losingRows ...string) {
	t.Helper()
	for _, transaction := range transactions {
		var reroute, snat bool
		remaining := sets.New(losingRows...)
		for _, op := range transaction {
			if op.Op == ovsdb.OperationDelete {
				for _, condition := range op.Where {
					if uuid, ok := condition.Value.(ovsdb.UUID); ok && condition.Column == "_uuid" && condition.Function == ovsdb.ConditionEqual {
						remaining.Delete(uuid.GoUUID)
					}
				}
			}
			if op.Op != ovsdb.OperationUpdate && op.Op != ovsdb.OperationInsert {
				continue
			}
			reroute = reroute || op.Table == "Logical_Router_Policy" && op.Row["match"] == rerouteMatch
			snat = snat || op.Table == snatTable && op.Row["match"] == snatMatch
		}
		if reroute && snat && len(remaining) == 0 {
			return
		}
	}
	t.Fatalf("no single transaction updated reroute %q and %s match %q and removed rows %v", rerouteMatch, snatTable, snatMatch, losingRows)
}

func TestEgressTrafficMigrationCommitsRerouteAndNATTogether(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.prepareStartupTrafficConflict()
	readRows := func(name string) ([]*nbdb.LogicalRouterPolicy, []*nbdb.NAT) {
		policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
			owner, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
			return owner == name && p.Action == nbdb.LogicalRouterPolicyActionReroute
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the reroutes for %s", name)
		nats, err := libovsdbops.FindNATsWithPredicate(f.nb, func(n *nbdb.NAT) bool {
			owner, _ := getEIPLRPObjK8MetaData(n.ExternalIDs)
			return owner == name
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read SNAT for %s", name)
		return policies, nats
	}
	winnerReroute, winnerSNAT := readRows(f.one.Name)
	f.g.Expect(winnerReroute).To(gomega.HaveLen(1), "install one reroute for the eventual winner")
	f.g.Expect(winnerSNAT).To(gomega.HaveLen(1), "install one SNAT for the eventual winner")
	peerReroute, peerSNAT := readRows(f.two.Name)
	f.g.Expect(peerReroute).To(gomega.HaveLen(1), "install one reroute for the initially disjoint peer")
	f.g.Expect(peerSNAT).To(gomega.HaveLen(1), "install one SNAT for the initially disjoint peer")
	f.controller.nbClient = rejectNATMigration{Client: f.nb}
	f.g.Expect(f.controller.SyncNetworkReady(f.network.GetNetworkName())).To(
		gomega.MatchError(gomega.ContainSubstring("injected SNAT migration failure")),
		"fail the startup transaction that would change the winner's SNAT")
	for _, expected := range []struct {
		name    string
		reroute []*nbdb.LogicalRouterPolicy
		snat    []*nbdb.NAT
	}{{f.one.Name, winnerReroute, winnerSNAT}, {f.two.Name, peerReroute, peerSNAT}} {
		reroute, snat := readRows(expected.name)
		f.g.Expect(reroute).To(gomega.Equal(expected.reroute), "retain the prior reroute for %s", expected.name)
		f.g.Expect(snat).To(gomega.Equal(expected.snat), "retain the prior SNAT for %s", expected.name)
	}
	recording := libovsdbtest.NewRecordingClient(f.nb)
	f.controller.nbClient = recording
	f.g.Expect(f.controller.SyncNetworkReady(f.network.GetNetworkName())).To(gomega.Succeed(), "retry startup migration")
	reroute, snat := readRows(f.one.Name)
	f.g.Expect(reroute).To(gomega.HaveLen(1), "retain one reroute for the winner")
	f.g.Expect(snat).To(gomega.HaveLen(1), "retain one SNAT for the winner")
	f.g.Expect(reroute[0].Match).NotTo(gomega.Equal(winnerReroute[0].Match), "switch the winner to the new address set")
	f.g.Expect(snat[0].Match).NotTo(gomega.Equal(winnerSNAT[0].Match), "switch the winner's SNAT to the new match")
	assertTrafficMigrationTransaction(t, recording.Transactions, reroute[0].Match, "NAT", snat[0].Match, peerReroute[0].UUID, peerSNAT[0].UUID)
	reroute, snat = readRows(f.two.Name)
	f.g.Expect(reroute).To(gomega.BeEmpty(), "withdraw the losing reroute on retry")
	f.g.Expect(snat).To(gomega.BeEmpty(), "withdraw the losing SNAT on retry")
}

func TestNamespaceRetriesRequireSelectiveOwners(t *testing.T) {
	for _, selective := range []bool{false, true} {
		t.Run(fmt.Sprintf("selective=%t", selective), func(t *testing.T) {
			f := newSelectiveEgressFixture(t, "default", "IPv4")
			f.g.Expect(f.watchFactory.PodInformer().GetStore().Add(f.pod)).To(gomega.Succeed(), "cache the test pod")
			if !selective {
				for _, owner := range []*eipv1.EgressIP{f.one, f.two} {
					f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Delete(owner)).To(gomega.Succeed(), "remove the cached EgressIP")
				}
			}
			stop := make(chan struct{})
			defer close(stop)
			var workers sync.WaitGroup
			oc := &DefaultNetworkController{
				BaseNetworkController: BaseNetworkController{
					CommonNetworkControllerInfo: CommonNetworkControllerInfo{watchFactory: f.watchFactory},
					ReconcilableNetInfo:         &util.DefaultNetInfo{}, stopChan: stop, wg: &workers,
				},
				eIPC: f.controller,
			}
			f.controller.retryEgressIPPods = oc.newRetryFramework(factory.EgressIPPodType)
			namespace, err := f.watchFactory.GetNamespace(f.pod.Namespace)
			f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the pod namespace")
			f.g.Expect(f.controller.reconcileEgressIPNamespace(nil, namespace)).To(gomega.Succeed(), "reconcile namespace ownership changes")
			key, err := retry.GetResourceKey(f.pod)
			f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the pod retry key")
			f.g.Expect(retry.CheckRetryObj(key, f.controller.retryEgressIPPods)).To(gomega.Equal(selective))
		})
	}
}

func TestExternalSNATRestorePreservesPeerFamily(t *testing.T) {
	for _, tc := range []struct {
		name, removedIP, peerIP string
		wantSources             []string
	}{
		{"IPv6 peer", "198.51.100.10", "2001:db8:1::12", []string{"198.51.100.2", "2001:db8:1::12"}},
		{"IPv4 peer", "2001:db8:1::10", "198.51.100.12", []string{"198.51.100.12", "2001:db8:1::2"}},
		{"no peer", "198.51.100.10", "", []string{"198.51.100.2", "2001:db8:1::2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSelectiveEgressFixture(t, "default", "dual-stack")
			f.pod = f.pod.DeepCopy()
			f.pod.Status.PodIPs = []corev1.PodIP{{IP: f.podIPs[0].IP.String()}, {IP: f.podIPs[1].IP.String()}}
			f.g.Expect(f.watchFactory.PodCoreInformer().Informer().GetStore().Update(f.pod)).To(gomega.Succeed(), "cache both pod IP families")
			config.Gateway.DisableSNATMultipleGWs = true
			f.one = f.one.DeepCopy()
			f.one.Status.Items[0].EgressIP = tc.removedIP
			f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(f.one)).To(gomega.Succeed(), "cache the selective owner's family")
			f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "program the selective owner")
			if tc.peerIP != "" {
				f.fallback = f.fallback.DeepCopy()
				f.fallback.Status.Items[0].EgressIP = tc.peerIP
				f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(f.fallback)).To(gomega.Succeed(), "cache the catch-all peer family")
				f.g.Expect(f.controller.reconcileEgressIP(nil, f.fallback)).To(gomega.Succeed(), "program the catch-all peer")
			}
			f.g.Expect(f.controller.deletePodEgressIPAssignmentsUsingCache(f.one.Name, f.pod, false)).To(gomega.Succeed(), "withdraw the selective owner")
			nats, err := libovsdbops.GetRouterNATs(f.nb, &nbdb.LogicalRouter{Name: f.gateway})
			f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read gateway SNAT rules after owner withdrawal")
			var sources []string
			for _, nat := range nats {
				f.g.Expect(nat.Type).To(gomega.Equal(nbdb.NATTypeSNAT), "retain only SNAT rules")
				sources = append(sources, nat.ExternalIP)
			}
			f.g.Expect(sources).To(gomega.ConsistOf(tc.wantSources), "restore node SNAT only for families without a catch-all peer")
		})
	}
}

type failingDestinationSetCleanup struct {
	addressset.AddressSetFactory
	attempts int
}

func (f *failingDestinationSetCleanup) DestroyAddressSet(ids *libovsdbops.DbObjectIDs) error {
	f.attempts++
	if f.attempts == 1 {
		return fmt.Errorf("injected destination-set deletion failure")
	}
	return f.AddressSetFactory.DestroyAddressSet(ids)
}

func TestPruneEgressTrafficContinuesAfterFailure(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	for _, name := range []string{"stale-one", "stale-two"} {
		_, err := f.addressSets.NewAddressSet(getEgressIPDestNetworksAddrSetDbIDs(name, f.controller.controllerName), []string{"203.0.113.0/24"})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "create stale destination set %s", name)
	}
	failing := &failingDestinationSetCleanup{AddressSetFactory: f.addressSets}
	f.controller.addressSetFactory = failing
	f.g.Expect(f.controller.pruneEgressTraffic("")).To(gomega.MatchError(gomega.ContainSubstring("injected destination-set deletion failure")), "report the failed cleanup")
	f.g.Expect(failing.attempts).To(gomega.Equal(2), "attempt both stale sets despite the first failure")
	f.g.Expect(f.controller.pruneEgressTraffic("")).To(gomega.Succeed(), "retry the failed destination set")
	f.g.Expect(failing.attempts).To(gomega.Equal(3), "retry only the set that failed")
	remaining, err := libovsdbops.FindAddressSetsWithPredicate(f.nb, func(as *nbdb.AddressSet) bool {
		return strings.HasPrefix(as.ExternalIDs[libovsdbops.ObjectNameKey.String()], egressIPDestinationNetworksPrefix+"stale-")
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list stale destination sets after retry")
	f.g.Expect(remaining).To(gomega.BeEmpty(), "remove every stale destination set after retry")
}

func TestSelectivePruneFailureAllowsAssignmentAndFailover(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	staleID := getEgressIPDestNetworksAddrSetDbIDs(f.one.Name+"/stale", f.controller.controllerName)
	_, err := f.addressSets.NewAddressSet(staleID, []string{"192.0.2.0/24"})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "seed an unreferenced destination set")
	failing := &failingDestinationSetCleanup{AddressSetFactory: f.addressSets}
	f.controller.addressSetFactory = failing
	pruneError := gomega.MatchError(gomega.ContainSubstring("injected destination-set deletion failure"))
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(pruneError, "report the cleanup failure after the initial add")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1), "install the initial reroute despite failed pruning")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.HaveLen(1), "install SNAT with the initial reroute")

	const transitIP = "100.88.0.3"
	remote := f.node.DeepCopy()
	remote.Name = "replacement-egress-node"
	remote.Annotations[util.OvnTransitSwitchPortAddr] = `{"ipv4":"100.88.0.3/16"}`
	f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the replacement egress node")
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe both egress nodes")
	moved := f.one.DeepCopy()
	moved.Status.Items[0].Node = remote.Name
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(moved)).To(gomega.Succeed(), "observe failover to the remote node")
	failing.attempts = 0
	f.g.Expect(f.controller.reconcileEgressIP(f.one, moved)).To(pruneError, "report persistent cleanup failure after failover")
	replacement := f.reroutes(f.one.Name)
	f.g.Expect(replacement).To(gomega.ConsistOf(gomega.HaveField("Nexthops", gomega.ConsistOf(transitIP))), "replace the original hop despite failed pruning")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.BeEmpty(), "withdraw the original local SNAT")
	isStaleSet := func(as *nbdb.AddressSet) bool {
		return as.ExternalIDs[libovsdbops.ObjectNameKey.String()] == staleID.GetObjectID(libovsdbops.ObjectNameKey)
	}
	remaining, err := libovsdbops.FindAddressSetsWithPredicate(f.nb, isStaleSet)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list the obsolete set before retry")
	f.g.Expect(remaining).To(gomega.HaveLen(1), "retain the obsolete set when pruning fails")
	f.g.Expect(f.controller.reconcileEgressIP(f.one, moved)).To(gomega.Succeed(), "retry pruning")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(replacement), "preserve the replacement during the cleanup retry")
	remaining, err = libovsdbops.FindAddressSetsWithPredicate(f.nb, isStaleSet)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list the obsolete set after retry")
	f.g.Expect(remaining).To(gomega.BeEmpty(), "remove the obsolete set on retry")
}

func TestSelectorRebuildQueuesDestinationSetCleanup(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "apply the original owner")
	originalRules := f.reroutes(f.one.Name)
	f.g.Expect(originalRules).To(gomega.HaveLen(1), "install the original reroute before changing selectors")
	staleID := f.destinationSetIDs(f.one.Name)
	findStale := func() ([]*nbdb.AddressSet, error) {
		return libovsdbops.FindAddressSetsWithPredicate(f.nb, libovsdbops.GetPredicate[*nbdb.AddressSet](staleID, nil))
	}
	f.g.Expect(findStale()).To(gomega.HaveLen(1), "record the original destination set")

	newClass := f.class.DeepCopy()
	newClass.Name = "replacement"
	newClass.Labels["traffic"] = newClass.Name
	newClass.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "192.0.2.0/25"}}
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Add(newClass)).To(gomega.Succeed(), "cache a class with a different destination")
	updated := f.one.DeepCopy()
	updated.Spec.TrafficSelector.MatchLabels["traffic"] = newClass.Name
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(updated)).To(gomega.Succeed(), "cache the new traffic selector")

	queued := &controller.FakeController{}
	f.controller.networkReconciler = queued
	f.controller.addressSetFactory = &failingDestinationSetCleanup{AddressSetFactory: f.addressSets}
	f.g.Expect(f.controller.reconcileEgressIP(f.one, updated)).To(gomega.Succeed(), "complete the selector rebuild independently of cleanup")
	f.g.Expect(queued.Reconciles).To(gomega.Equal([]string{"Reconcile:" + egressIPDestinationSetCleanupKey}), "enqueue the existing cleanup worker")
	traffic, err := f.controller.egressTrafficMatchesFor(updated)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the replacement match")
	rules, nats := f.reroutes(f.one.Name), f.ownerSNATs(f.one.Name)
	f.g.Expect(rules).To(gomega.ConsistOf(gomega.HaveField("Match", gomega.HaveSuffix(traffic.v4))), "install replacement steering")
	f.g.Expect(rules[0].Match).NotTo(gomega.Equal(originalRules[0].Match), "switch to the new destination match")
	f.g.Expect(nats).To(gomega.ConsistOf(gomega.HaveField("Match", gomega.HaveSuffix(traffic.v4))), "translate only the replacement match")
	f.g.Expect(f.controller.pruneEgressTraffic("")).To(gomega.MatchError(gomega.ContainSubstring("injected destination-set deletion failure")))
	f.g.Expect(findStale()).To(gomega.HaveLen(1), "retain the obsolete set after failed cleanup")
	f.g.Expect(f.controller.pruneEgressTraffic("")).To(gomega.Succeed(), "retry cleanup without replaying the owner event")
	f.g.Expect(findStale()).To(gomega.BeEmpty(), "remove the obsolete set")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(rules), "keep the installed replacement steering")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.ConsistOf(nats), "keep the installed replacement SNAT")
}

func TestStartupQueuesDestinationSetPruningSeparately(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	staleID := getEgressIPDestNetworksAddrSetDbIDs("unrelated/stale", f.controller.controllerName)
	_, err := f.addressSets.NewAddressSet(staleID, []string{"192.0.2.0/24"})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "seed an unreferenced destination set from another owner")
	failing := &failingDestinationSetCleanup{AddressSetFactory: f.addressSets}
	f.controller.addressSetFactory = failing

	f.restartNetwork()
	f.g.Expect(f.controller.IsNetworkRegistered(f.network.GetNetworkName())).To(gomega.BeTrue(), "register the repaired network before pruning")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "program live assignments while cleanup is queued")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1), "install steering before cleanup succeeds")
	f.g.Expect(failing.attempts).To(gomega.BeZero(), "leave the global sweep to the network worker")

	f.g.Expect(f.controller.StartNetworkReconciler()).To(gomega.Succeed(), "start processing queued cleanup")
	t.Cleanup(f.controller.StopNetworkReconciler)
	findStale := func() ([]*nbdb.AddressSet, error) {
		return libovsdbops.FindAddressSetsWithPredicate(f.nb, func(as *nbdb.AddressSet) bool {
			return as.ExternalIDs[libovsdbops.ObjectNameKey.String()] == staleID.GetObjectID(libovsdbops.ObjectNameKey)
		})
	}
	f.g.Eventually(findStale, 5*time.Second).Should(gomega.BeEmpty(), "retry the failed prune and remove the stale set")
	f.controller.lock.RLock()
	attempts := failing.attempts
	f.controller.lock.RUnlock()
	f.g.Expect(attempts).To(gomega.Equal(2), "the first deletion failed and was retried")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1), "preserve the live reroute after cleanup")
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

func TestEgressRestartAssignmentFamilyChange(t *testing.T) {
	for _, topology := range []string{"default", types.Layer2Topology, types.Layer3Topology} {
		t.Run(topology, func(t *testing.T) {
			f := newSelectiveEgressFixture(t, topology, "dual-stack")
			pod := f.pod.DeepCopy()
			pod.Status.PodIPs = []corev1.PodIP{{IP: f.podIPs[0].IP.String()}, {IP: f.podIPs[1].IP.String()}}
			f.g.Expect(f.watchFactory.PodCoreInformer().Informer().GetStore().Update(pod)).To(gomega.Succeed(), "publish both pod address families")
			f.g.Expect(f.controller.reconcileEgressIPPod(nil, pod)).To(gomega.Succeed(), "program the original owners")
			peers, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
				name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
				return name != f.one.Name && isEgressIPReroutePriority(p.Priority)
			})
			f.g.Expect(err).NotTo(gomega.HaveOccurred(), "snapshot unaffected peer policies")
			f.g.Expect(peers).To(gomega.HaveLen(2), "program both selective and catch-all peers")
			for _, assignment := range []struct {
				address string
				podIP   net.IP
			}{
				{address: "2001:db8:1::10", podIP: f.podIPs[1].IP},
				{address: "198.51.100.10", podIP: f.podIPs[0].IP},
			} {
				updated := f.one.DeepCopy()
				updated.Status.Items[0].EgressIP = assignment.address
				// No EgressIP event: startup sees only the latest assignment on the same node.
				f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(updated)).To(gomega.Succeed(), "change the assigned family while the controller is down")
				f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
				f.restartNetwork()
				f.g.Expect(f.controller.reconcileEgressIPPod(nil, pod)).To(gomega.Succeed(), "program the current assignment after startup repair")
				policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
					return isEgressIPReroutePriority(p.Priority)
				})
				f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list reroute policies after the family change")
				f.g.Expect(policies).To(gomega.HaveLen(3), "replace the stale family without adding a fourth policy")
				for _, peer := range peers {
					f.g.Expect(policies).To(gomega.ContainElement(peer), "preserve the peer policy, including its UUID")
				}
				ownerPolicies := slices.DeleteFunc(slices.Clone(policies), func(policy *nbdb.LogicalRouterPolicy) bool {
					name, _ := getEIPLRPObjK8MetaData(policy.ExternalIDs)
					return name != f.one.Name
				})
				f.g.Expect(ownerPolicies).To(gomega.HaveLen(1), "find exactly one policy for reassigned owner %s", f.one.Name)
				f.g.Expect(egressPodIPFromMatch(ownerPolicies[0].Match).String()).To(gomega.Equal(assignment.podIP.String()), "retain only the currently assigned family")
			}
		})
	}
}

func TestEgressRestartReassignedSNATAddress(t *testing.T) {
	for _, family := range []string{"IPv4", "IPv6"} {
		t.Run(family, func(t *testing.T) {
			f := newSelectiveEgressFixture(t, "default", family)
			f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "program all owners before restart")
			oldAddress := f.one.Status.Items[0].EgressIP
			updated := f.one.DeepCopy()
			updated.Status.Items[0].EgressIP = "198.51.100.99"
			if f.ipv6 {
				updated.Status.Items[0].EgressIP = "2001:db8:1::99"
			}
			peer := f.two.DeepCopy()
			peer.Status.Items[0].EgressIP = oldAddress
			for _, owner := range []*eipv1.EgressIP{updated, peer} {
				f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(owner)).To(gomega.Succeed(), "reassign addresses on the same node while down")
			}
			f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
			f.restartNetwork()
			f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "program current assignments after restart")
			nats, err := libovsdbops.FindNATsWithPredicate(f.nb, func(n *nbdb.NAT) bool { return n.Type == nbdb.NATTypeSNAT })
			f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read NATs after startup repair")
			f.g.Expect(nats).To(gomega.HaveLen(3), "retain exactly one NAT per owner")
			type ownerNAT struct{ owner, address string }
			var applied []ownerNAT
			for _, nat := range nats {
				owner, _ := getEIPLRPObjK8MetaData(nat.ExternalIDs)
				applied = append(applied, ownerNAT{owner, nat.ExternalIP})
			}
			f.g.Expect(applied).To(gomega.ConsistOf(
				ownerNAT{updated.Name, updated.Status.Items[0].EgressIP},
				ownerNAT{peer.Name, oldAddress},
				ownerNAT{f.fallback.Name, f.fallback.Status.Items[0].EgressIP},
			), "retain one NAT with the correct address for each owner")
		})
	}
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

func (e *EgressIPController) syncStaleGWMarkRules(cache egressIPCache, include egressIPNetworkFilter) error {
	ops, err := e.syncStaleGWMarkRulesOps(cache, include)
	if err != nil {
		return err
	}
	_, err = libovsdbops.TransactAndCheck(e.nbClient, ops)
	return err
}

type rejectGatewayMarkMigration struct {
	libovsdbclient.Client
}

func (c rejectGatewayMarkMigration) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	for _, op := range ops {
		match, _ := op.Row["match"].(string)
		if op.Table == "Logical_Router_Policy" && strings.Contains(match, "pkt.mark == 0") {
			return nil, fmt.Errorf("injected gateway mark migration failure")
		}
	}
	return c.Client.Transact(ctx, ops...)
}

func (f *selectiveEgressFixture) prepareStartupTrafficConflict() {
	f.t.Helper()
	left, right := f.class.DeepCopy(), f.peerClass.DeepCopy()
	left.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.0/25"}}
	right.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.128/25"}}
	classes := f.watchFactory.TrafficClassInformer().Informer().GetStore()
	for _, class := range []*trafficv1.TrafficClass{left, right} {
		f.g.Expect(classes.Update(class)).To(gomega.Succeed(), "cache the disjoint class %s", class.Name)
	}
	for _, owner := range []*eipv1.EgressIP{f.one, f.two} {
		f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "apply owner %s", owner.Name)
	}
	wider := left.DeepCopy()
	wider.Spec.Matches[0].DestinationCIDR = "203.0.113.0/24"
	f.g.Expect(classes.Update(wider)).To(gomega.Succeed(), "cache the offline edit that rejects the peer")
	f.controller.UnregisterNetwork(f.network.GetNetworkName())
	f.controller.ensureNetworkPending(f.network.GetNetworkName())
}

func TestStartupMigratesRerouteAndGatewayMarksTogether(t *testing.T) {
	f := newSelectiveEgressFixture(t, "layer3", "IPv4")
	f.prepareStartupTrafficConflict()
	marks := func() []*nbdb.LogicalRouterPolicy {
		rows, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.gateway, func(p *nbdb.LogicalRouterPolicy) bool {
			return isEgressIPMarkPriority(p.Priority)
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the installed gateway marks")
		return rows
	}
	before := marks()
	f.g.Expect(before).To(gomega.HaveLen(3), "both disjoint owners and the catch-all program marks")
	reroutes := func(name string) []*nbdb.LogicalRouterPolicy {
		rows, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
			owner, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
			return owner == name && p.Action == nbdb.LogicalRouterPolicyActionReroute
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read reroutes for EgressIP %s", name)
		return rows
	}
	winnerReroute := func() *nbdb.LogicalRouterPolicy {
		rows := reroutes(f.one.Name)
		f.g.Expect(rows).To(gomega.HaveLen(1), "retain one reroute for the winner")
		return rows[0]
	}
	beforePeer := reroutes(f.two.Name)
	f.g.Expect(beforePeer).To(gomega.HaveLen(1), "install one reroute for the disjoint peer")
	losingRows := []string{beforePeer[0].UUID}
	for _, mark := range before {
		owner, _ := getEIPLRPObjK8MetaData(mark.ExternalIDs)
		if owner == f.two.Name {
			losingRows = append(losingRows, mark.UUID)
		}
	}
	f.g.Expect(losingRows).To(gomega.HaveLen(2), "record the losing reroute and gateway mark")
	beforeReroute := winnerReroute().Match
	f.controller.nbClient = rejectGatewayMarkMigration{Client: f.nb}
	f.g.Expect(f.controller.SyncNetworkReady(f.network.GetNetworkName())).To(
		gomega.MatchError(gomega.ContainSubstring("injected gateway mark migration failure")),
		"fail the startup transaction that would change the winner's mark")
	f.g.Expect(winnerReroute().Match).To(gomega.Equal(beforeReroute), "keep the original reroute when gateway mark repair fails")
	f.g.Expect(marks()).To(gomega.ConsistOf(before), "keep the original disjoint marks")
	f.g.Expect(reroutes(f.two.Name)).To(gomega.Equal(beforePeer), "retain the losing reroute if the switch fails")

	recording := libovsdbtest.NewRecordingClient(f.nb)
	f.controller.nbClient = recording
	f.g.Expect(f.controller.SyncNetworkReady(f.network.GetNetworkName())).To(gomega.Succeed(), "retire the old peer and update the winner on retry")
	f.g.Expect(winnerReroute().Match).NotTo(gomega.Equal(beforeReroute), "switch the reroute together with its mark")
	f.g.Expect(reroutes(f.two.Name)).To(gomega.BeEmpty(), "withdraw the losing reroute on retry")
	f.assertGatewayMarks(2)
	var owners []string
	var winnerMark string
	for _, mark := range marks() {
		owner, _ := getEIPLRPObjK8MetaData(mark.ExternalIDs)
		owners = append(owners, owner)
		if owner == f.one.Name {
			winnerMark = mark.Match
		}
	}
	f.g.Expect(owners).To(gomega.ConsistOf(f.one.Name, f.fallback.Name), "retain the winner and catch-all marks")
	assertTrafficMigrationTransaction(t, recording.Transactions, winnerReroute().Match, "Logical_Router_Policy", winnerMark, losingRows...)
}

func (f *selectiveEgressFixture) movePodToRemoteNode() *corev1.Pod {
	f.t.Helper()
	remote := f.node.DeepCopy()
	remote.Name = "remote-pod-node"
	remote.Annotations["k8s.ovn.org/node-transit-switch-port-ifaddr"] = `{"ipv4":"100.88.0.3/16","ipv6":"fd97::3/64"}`
	f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the remote node")
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "populate the node cache")
	pod := f.pod.DeepCopy()
	pod.Spec.NodeName = remote.Name
	f.g.Expect(f.watchFactory.PodCoreInformer().Informer().GetStore().Update(pod)).To(gomega.Succeed(), "cache the remote workload")
	return pod
}

func (f *selectiveEgressFixture) reroutes(owner string) []*nbdb.LogicalRouterPolicy {
	f.t.Helper()
	rows, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
		name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
		return name == owner && isEgressIPReroutePriority(p.Priority)
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read reroute policies for %s", owner)
	return rows
}

func (f *selectiveEgressFixture) programRemoteAssignment(owner *eipv1.EgressIP, pod *corev1.Pod) {
	f.t.Helper()
	traffic, err := f.controller.egressTrafficMatchesFor(owner)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the selective traffic match")
	applied := egressStatuses{make(map[eipv1.EgressIPStatusItem]string)}
	f.g.Expect(f.controller.addPodEgressIPAssignment(f.network, owner.Name, owner.Status.Items[0],
		getEgressIPPktMark(owner.Name, owner.Annotations), pod, f.podIPs, traffic, applied)).To(gomega.Succeed(), "install selective egress-zone steering")
}

func (f *selectiveEgressFixture) ownerSNATs(name string) []*nbdb.NAT {
	f.t.Helper()
	rows, err := libovsdbops.FindNATsWithPredicate(f.nb, func(n *nbdb.NAT) bool {
		owner, _ := getEIPLRPObjK8MetaData(n.ExternalIDs)
		return owner == name
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read SNAT rows for %s", name)
	return rows
}

func TestSelectiveRemotePodWaitsForNode(t *testing.T) {
	for _, topology := range []string{"default", types.Layer2Topology} {
		t.Run(topology, func(t *testing.T) {
			f := newSelectiveEgressFixture(t, topology, "IPv4")
			pod := f.movePodToRemoteNode()
			readMarks := func() []*nbdb.LogicalRouterPolicy {
				marks, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.gateway, func(p *nbdb.LogicalRouterPolicy) bool {
					name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
					return name == f.one.Name && isEgressIPMarkPriority(p.Priority)
				})
				f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the owner's gateway marks")
				return marks
			}
			if !f.network.IsDefault() {
				// Startup seeds the mark. Remove it to exercise a fresh assignment.
				f.g.Expect(libovsdbops.DeleteLogicalRouterPolicies(f.nb, f.gateway, readMarks()...)).
					To(gomega.Succeed(), "clear the owner's startup mark")
			}
			// The node informer can see the pod's node before the EgressIP node handler runs.
			f.controller.nodeState.Delete(pod.Spec.NodeName)
			apply := func() error { return f.controller.reconcileEgressIP(nil, f.one) }
			f.g.Expect(apply()).To(gomega.MatchError(gomega.ContainSubstring("before observing node "+pod.Spec.NodeName)),
				"retry selective programming while the pod node is unknown")
			f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "do not program a partial assignment")
			if f.network.IsDefault() {
				f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.BeEmpty(), "wait for steering before installing SNAT")
			} else {
				f.g.Expect(readMarks()).To(gomega.BeEmpty(), "wait for steering before installing the gateway mark")
			}

			f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe the remote pod node")
			f.g.Expect(apply()).To(gomega.Succeed(), "retry the original pod and EgressIP assignment")
			f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1), "install the egress-zone reroute for the unchanged pod")
			if f.network.IsDefault() {
				f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.HaveLen(1), "install the selective SNAT with the reroute")
			} else {
				f.g.Expect(readMarks()).To(gomega.HaveLen(1), "install the gateway mark with the reroute")
			}
		})
	}
}

func TestSelectiveAssignmentWaitsForEgressNode(t *testing.T) {
	for _, localPod := range []bool{true, false} {
		t.Run(fmt.Sprintf("local pod=%t", localPod), func(t *testing.T) {
			f := newSelectiveEgressFixture(t, "default", "dual-stack")
			owner := f.one.DeepCopy()
			if localPod {
				// The pod's controller needs the remote egress node to install its transit hop.
				owner.Status.Items = nil
				f.addIPv6Status(owner)
				f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(owner)).
					To(gomega.Succeed(), "cache the remote egress assignment")
			} else {
				f.movePodToRemoteNode()
			}
			egressNode := owner.Status.Items[0].Node
			f.controller.nodeState.Delete(egressNode)
			apply := func() error { return f.controller.reconcileEgressIP(nil, owner) }
			f.g.Expect(apply()).To(gomega.MatchError(gomega.ContainSubstring("before observing egress node "+egressNode)),
				"retry while the egress node is unknown to the controller")
			f.g.Expect(f.reroutes(owner.Name)).To(gomega.BeEmpty(), "wait for the egress node before installing the reroute")
			f.g.Expect(f.ownerSNATs(owner.Name)).To(gomega.BeEmpty(), "wait for the egress node before installing SNAT")

			f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe the egress node")
			f.g.Expect(apply()).To(gomega.Succeed(), "retry the unchanged assignment")
			f.g.Expect(f.reroutes(owner.Name)).To(gomega.HaveLen(1), "install the required reroute")
			if !localPod {
				f.g.Expect(f.ownerSNATs(owner.Name)).To(gomega.HaveLen(1), "install SNAT on the local egress node")
			}
		})
	}
}

func TestStartupRetainsRemoteLayer2SelectiveReroute(t *testing.T) {
	f := newSelectiveEgressFixture(t, types.Layer2Topology, "IPv4")
	f.programRemoteAssignment(f.one, f.movePodToRemoteNode())
	before := f.reroutes(f.one.Name)
	f.g.Expect(before).To(gomega.HaveLen(1), "install the remote pod's selective reroute")
	f.restartNetwork()
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.Equal(before), "retain the live Layer 2 steering before pod replay")
	catchAll := f.one.DeepCopy()
	catchAll.Spec.TrafficSelector = nil
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	f.g.Expect(owners.Update(catchAll)).To(gomega.Succeed(), "remove the traffic selector while offline")
	config.OVNKubernetesFeature.EnableTrafficClass = false
	f.restartNetwork()
	migrated := f.reroutes(catchAll.Name)
	f.g.Expect(migrated).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("UUID", before[0].UUID),
		gomega.HaveField("Priority", types.EgressIPCatchAllReroutePriority),
		gomega.HaveField("Match", egressIPPolicyMatch(f.podIPs[0].IP, "", false)),
		gomega.HaveField("Nexthops", gomega.ConsistOf(before[0].Nexthops)),
	)), "migrate the existing remote gateway reroute before live replay")
	f.restartNetwork()
	f.g.Expect(f.reroutes(catchAll.Name)).To(gomega.ConsistOf(migrated), "retain the migrated policy on the next gate-off startup")
	unassigned := catchAll.DeepCopy()
	unassigned.Status.Items = nil
	f.g.Expect(owners.Update(unassigned)).To(gomega.Succeed(), "remove the local assignment while offline")
	f.restartNetwork()
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "remove steering with no assigned egress address")
}

func TestStartupRetainsLayer2RerouteToRemoteEgressNode(t *testing.T) {
	f := newSelectiveEgressFixture(t, types.Layer2Topology, "IPv4")
	remote := f.node.DeepCopy()
	remote.Name = "remote-egress"
	remote.Annotations[util.OvnNodeID] = fmt.Sprint(types.MinNodeID + 1)
	remote.Annotations[util.OvnTransitSwitchPortAddr] = `{"ipv4":"100.88.0.3/16"}`
	f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the remote egress node")
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe the local pod node and remote egress node")
	owner := f.one.DeepCopy()
	owner.Status.Items[0].Node = remote.Name
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(owner)).To(gomega.Succeed(), "assign the remote egress node")
	f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "program Layer 2 steering to the remote gateway")
	before := f.reroutes(owner.Name)
	gatewayHop, err := f.controller.getGatewayNextHop(f.network, remote, false)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "calculate the per-network remote gateway hop")
	f.g.Expect(before).To(gomega.ConsistOf(gomega.HaveField("Nexthops", gomega.ConsistOf(gatewayHop.String()))), "start with the gateway hop instead of the node-wide transit address")
	f.restartNetwork()
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(before), "retain the remote gateway hop before live replay")

	catchAll := owner.DeepCopy()
	catchAll.Spec.TrafficSelector = nil
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(catchAll)).To(gomega.Succeed(), "remove the selector while offline")
	config.OVNKubernetesFeature.EnableTrafficClass = false
	f.restartNetwork()
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("UUID", before[0].UUID),
		gomega.HaveField("Priority", types.EgressIPCatchAllReroutePriority),
		gomega.HaveField("Match", egressIPPolicyMatch(f.podIPs[0].IP, "", false)),
		gomega.HaveField("Nexthops", gomega.ConsistOf(gatewayHop.String())),
	)), "retain the gateway hop while migrating to catch-all with the gate disabled")
}

func TestSelectiveColdStartupBeforeNodeWatch(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "persist the selective assignment before restart")
	snats, reroutes := f.ownerSNATs(f.one.Name), f.reroutes(f.one.Name)
	f.g.Expect(snats).To(gomega.HaveLen(1), "persist an OVN SNAT to validate during startup")
	f.g.Expect(reroutes).To(gomega.HaveLen(1), "persist the corresponding gateway hop")
	f.controller.UnregisterNetwork(f.network.GetNetworkName())
	f.controller.nodeState.Delete(f.node.Name)
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	f.g.Expect(f.controller.syncEgressIPs(nil)).To(gomega.Succeed(), "repair from the node informer before the EgressIP node watcher starts")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.ConsistOf(snats), "retain the valid selective SNAT")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(reroutes), "retain the gateway hop associated with the healthy SNAT")

	catchAll := f.one.DeepCopy()
	catchAll.Spec.TrafficSelector = nil
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(catchAll)).To(gomega.Succeed(), "remove the traffic selector while offline")
	config.OVNKubernetesFeature.EnableTrafficClass = false
	f.controller.UnregisterNetwork(f.network.GetNetworkName())
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	nodes := f.watchFactory.NodeCoreInformer().Informer().GetStore()
	unknown := f.node.DeepCopy()
	delete(unknown.Annotations, util.OvnNodeIfAddr)
	f.g.Expect(nodes.Update(unknown)).To(gomega.Succeed(), "remove local interface configuration from the informer")
	f.g.Expect(f.controller.syncEgressIPs(nil)).To(
		gomega.MatchError(gomega.ContainSubstring("interface configuration for node "+f.node.Name)), "retry cold repair while the local interface configuration is missing")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(reroutes), "keep the selective row while classification is unknown")
	f.g.Expect(nodes.Update(f.node)).To(gomega.Succeed(), "restore the annotation before the EgressIP node watcher starts")
	f.g.Expect(f.controller.syncEgressIPs(nil)).To(gomega.Succeed(), "migrate the owner during gate-off cold startup")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("Priority", types.EgressIPCatchAllReroutePriority),
		gomega.HaveField("Match", egressIPPolicyMatch(f.podIPs[0].IP, "", false)),
		gomega.HaveField("Nexthops", gomega.ConsistOf(reroutes[0].Nexthops)),
	)), "retain gateway steering after conversion to catch-all")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("ExternalIP", snats[0].ExternalIP),
		gomega.HaveField("Match", ""),
		gomega.HaveField("Priority", 0),
	)), "migrate the healthy SNAT without live replay")
}

func TestStartupDropsReusedPodPolicyDuringCatchAllMigration(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "install the original selective assignment")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1))
	catchAll := f.one.DeepCopy()
	catchAll.Spec.TrafficSelector = nil
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(catchAll)).To(gomega.Succeed(), "remove the selector while offline")
	replacement := f.pod.DeepCopy()
	replacement.Name = "replacement"
	pods := f.watchFactory.PodCoreInformer().Informer().GetStore()
	f.g.Expect(pods.Delete(f.pod)).To(gomega.Succeed(), "delete the old pod")
	f.g.Expect(pods.Add(replacement)).To(gomega.Succeed(), "reuse the old pod IP")
	f.portCache.add(replacement, "", f.nadKey, f.network.GetNetworkName(), "", f.mac, f.podIPs)
	f.restartNetwork()
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "delete the old pod's policy instead of migrating it to catch-all")
	f.g.Expect(f.controller.reconcileEgressIP(nil, catchAll)).To(gomega.Succeed(), "replay the current catch-all owner")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("Priority", types.EgressIPCatchAllReroutePriority),
		gomega.HaveField("ExternalIDs", gomega.HaveKeyWithValue(libovsdbops.ObjectNameKey.String(), f.one.Name+"_work/replacement")),
	)), "only program a policy for the replacement pod")
}

func TestStartupKeepsIncumbentCatchAllAfterSelectorRemoval(t *testing.T) {
	for _, tc := range []struct {
		name, network, family string
		remote, gateOff       bool
	}{
		{name: "default IPv4", network: "default", family: "IPv4"},
		{name: "default dual-stack with different owner families", network: "default", family: "dual-stack"},
		{name: "Layer 2 UDN", network: types.Layer2Topology, family: "IPv4"},
		{name: "local Layer 3 UDN", network: types.Layer3Topology, family: "IPv4"},
		{name: "remote Layer 3 UDN", network: types.Layer3Topology, family: "IPv4", remote: true},
		{name: "gate-off Layer 2 UDN", network: types.Layer2Topology, family: "IPv4", gateOff: true},
		{name: "gate-off local Layer 3 UDN", network: types.Layer3Topology, family: "IPv4", gateOff: true},
		{name: "gate-off remote Layer 3 UDN", network: types.Layer3Topology, family: "IPv4", remote: true, gateOff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSelectiveEgressFixture(t, tc.network, tc.family)
			converted := f.one
			if tc.family == "dual-stack" {
				converted = f.two // An IPv6 owner must respect the existing IPv4 catch-all.
			}
			pod := f.pod
			if tc.remote {
				pod = f.movePodToRemoteNode()
			}
			for _, owner := range []*eipv1.EgressIP{f.fallback, converted} {
				f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "apply owner %s before restart", owner.Name)
			}
			readMarks := func(owner string) []*nbdb.LogicalRouterPolicy {
				rows, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.gateway, func(policy *nbdb.LogicalRouterPolicy) bool {
					name, _ := getEIPLRPObjK8MetaData(policy.ExternalIDs)
					return name == owner && isEgressIPMarkPriority(policy.Priority)
				})
				f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the gateway marks for %s", owner)
				return rows
			}
			reroutes := f.reroutes(f.fallback.Name)
			if !tc.remote {
				f.g.Expect(reroutes).To(gomega.HaveLen(1), "record the incumbent's reroute")
				f.g.Expect(f.reroutes(converted.Name)).To(gomega.HaveLen(1), "record the selective owner's original steering")
			}
			nats := f.ownerSNATs(f.fallback.Name)
			marks := readMarks(f.fallback.Name)
			if f.network.IsDefault() {
				f.g.Expect(nats).To(gomega.HaveLen(1), "record the incumbent's SNAT")
				f.g.Expect(f.ownerSNATs(converted.Name)).To(gomega.HaveLen(1), "record the selective owner's SNAT")
			} else {
				f.g.Expect(marks).To(gomega.HaveLen(1), "record the incumbent's mark")
				f.g.Expect(readMarks(converted.Name)).To(gomega.HaveLen(1), "record the selective owner's mark")
			}

			updated := converted.DeepCopy()
			updated.Spec.TrafficSelector = nil
			f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(updated)).To(gomega.Succeed(), "remove the selector while the controller is offline")
			config.OVNKubernetesFeature.EnableTrafficClass = !tc.gateOff
			for _, phase := range []string{"first startup", "second cold startup before replay"} {
				f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
				f.restartNetwork()
				f.g.Expect(f.reroutes(updated.Name)).To(gomega.BeEmpty(), "%s keeps the former selective reroute retired", phase)
				f.g.Expect(f.ownerSNATs(updated.Name)).To(gomega.BeEmpty(), "%s keeps the former selective SNAT retired", phase)
				f.g.Expect(readMarks(updated.Name)).To(gomega.BeEmpty(), "%s keeps the former selective mark retired", phase)
				f.g.Expect(f.reroutes(f.fallback.Name)).To(gomega.ConsistOf(reroutes), "%s retains the incumbent's steering", phase)
				f.g.Expect(f.ownerSNATs(f.fallback.Name)).To(gomega.ConsistOf(nats), "%s retains the incumbent's SNAT", phase)
				f.g.Expect(readMarks(f.fallback.Name)).To(gomega.ConsistOf(marks), "%s retains the incumbent's gateway mark", phase)
			}
			f.g.Expect(f.controller.reconcileEgressIP(nil, updated)).To(gomega.Succeed(), "replay the former selective owner first")
			f.g.Expect(f.controller.reconcileEgressIP(nil, f.fallback)).To(gomega.Succeed(), "replay the incumbent")
			state, found := f.controller.podAssignment.Load(getPodKey(pod))
			f.g.Expect(found).To(gomega.BeTrue(), "retain the recovered pod state")
			f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(f.fallback.Name), "keep the incumbent active after replay")
			f.g.Expect(state.standbyEgressIPNames.UnsortedList()).To(gomega.ContainElement(updated.Name), "keep the converted owner on standby")
		})
	}
}

func TestStartupRecoversRemoteLayer3GatewayMarkForWithdrawal(t *testing.T) {
	f := newSelectiveEgressFixture(t, types.Layer3Topology, "IPv4")
	pod := f.movePodToRemoteNode()
	f.programRemoteAssignment(f.two, pod)
	readMarks := func(owner string) []*nbdb.LogicalRouterPolicy {
		rows, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.gateway, func(policy *nbdb.LogicalRouterPolicy) bool {
			name, _ := getEIPLRPObjK8MetaData(policy.ExternalIDs)
			return name == owner && isEgressIPMarkPriority(policy.Priority)
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the gateway marks for %s", owner)
		return rows
	}
	f.g.Expect(readMarks(f.two.Name)).To(gomega.HaveLen(1), "install the remote pod's mark")
	f.g.Expect(f.reroutes(f.two.Name)).To(gomega.BeEmpty(), "exercise a mark without a reroute in this zone")
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	f.restartNetwork()
	f.g.Expect(readMarks(f.two.Name)).To(gomega.HaveLen(1), "retain the mark during startup")
	f.assertServedPodIPs(nil)
	winner := readMarks(f.one.Name)
	f.g.Expect(winner).To(gomega.HaveLen(1), "record the other owner's retained mark")

	overlap := f.peerClass.DeepCopy()
	overlap.Spec.Matches = f.class.Spec.Matches
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Update(overlap)).To(gomega.Succeed(), "introduce a conflict before pod replay")
	f.g.Expect(f.controller.reconcileTrafficClass(overlap)).To(gomega.Succeed(), "withdraw the rejected owner's mark")
	f.g.Expect(readMarks(f.two.Name)).To(gomega.BeEmpty(), "delete the recovered mark without waiting for pod replay")
	f.g.Expect(readMarks(f.one.Name)).To(gomega.ConsistOf(winner), "preserve the winning owner's mark")
}

func TestStartupWithdrawsConvertedRemoteLayer3GatewayMarkBeforeReplay(t *testing.T) {
	t.Run("gate enabled", func(t *testing.T) { testStartupWithdrawsConvertedRemoteLayer3GatewayMarkBeforeReplay(t, true) })
	t.Run("gate disabled", func(t *testing.T) { testStartupWithdrawsConvertedRemoteLayer3GatewayMarkBeforeReplay(t, false) })
}

func testStartupWithdrawsConvertedRemoteLayer3GatewayMarkBeforeReplay(t *testing.T, gateEnabled bool) {
	t.Helper()
	f := newSelectiveEgressFixture(t, types.Layer3Topology, "IPv4")
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	for _, peer := range []*eipv1.EgressIP{f.two, f.fallback} {
		f.g.Expect(owners.Delete(peer)).To(gomega.Succeed(), "isolate the converting owner")
	}
	pod := f.movePodToRemoteNode()
	f.programRemoteAssignment(f.one, pod)
	f.restartNetwork()
	f.assertGatewayMarks(1)
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "start with only the gateway mark in the egress zone")

	converted := f.one.DeepCopy()
	converted.Spec.TrafficSelector = nil
	f.g.Expect(owners.Update(converted)).To(gomega.Succeed(), "withdraw the selector while offline")
	config.OVNKubernetesFeature.EnableTrafficClass = gateEnabled
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	f.restartNetwork()
	marks, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.gateway, func(policy *nbdb.LogicalRouterPolicy) bool {
		return isEgressIPMarkPriority(policy.Priority)
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the converted owner's gateway mark")
	f.g.Expect(marks).To(gomega.ConsistOf(gomega.HaveField("Priority", types.EgressIPCatchAllSNATMarkPriority)), "convert the sole owner's mark")
	f.assertServedPodIPs(nil)

	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	f.restartNetwork()
	f.assertGatewayMarks(1)
	f.assertServedPodIPs(nil)
	f.g.Expect(owners.Delete(converted)).To(gomega.Succeed(), "withdraw the converted owner before replay")
	f.g.Expect(f.controller.reconcileEgressIP(converted, nil)).To(gomega.Succeed())
	f.assertGatewayMarks(0)
}

func TestStartupRemovesRemoteOVNRerouteAfterSelectorRemoval(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.programRemoteAssignment(f.one, f.movePodToRemoteNode())
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1), "selective traffic steers the remote pod in the egress zone")
	f.restartNetwork()
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1), "retain selective steering through startup repair")
	catchAll := f.one.DeepCopy()
	catchAll.Spec.TrafficSelector = nil
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(catchAll)).To(gomega.Succeed(), "remove the selector while the controller is offline")
	f.restartNetwork()
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "remove obsolete egress-zone steering for the catch-all OVN owner")
}

func TestStartupRemovesRemoteRerouteAndSNATAfterPodIPReuse(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	pod := f.movePodToRemoteNode()
	f.programRemoteAssignment(f.one, pod)
	readSNAT := func() []*nbdb.NAT {
		rows, err := libovsdbops.FindNATsWithPredicate(f.nb, func(n *nbdb.NAT) bool {
			owner, _ := getEIPLRPObjK8MetaData(n.ExternalIDs)
			return owner == f.one.Name
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read SNAT for the remote pod")
		return rows
	}
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1), "install one reroute for the old pod")
	f.g.Expect(readSNAT()).To(gomega.HaveLen(1), "install one SNAT rule for the old pod")
	replacement := pod.DeepCopy()
	replacement.Name = "replacement"
	pods := f.watchFactory.PodCoreInformer().Informer().GetStore()
	f.g.Expect(pods.Delete(pod)).To(gomega.Succeed(), "delete the old pod while the controller is offline")
	f.g.Expect(pods.Add(replacement)).To(gomega.Succeed(), "reuse its IP on a different remote pod")
	edited := f.class.DeepCopy()
	edited.Spec.Matches[0].DestinationCIDR = "203.0.113.0/25"
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Update(edited)).To(gomega.Succeed(), "edit the class while the controller is offline")
	f.restartNetwork()
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "withdraw the rule naming the old pod before replay")
	f.g.Expect(readSNAT()).To(gomega.BeEmpty(), "delete the old pod's SNAT instead of migrating it")
	f.programRemoteAssignment(f.one, replacement)
	ownedByReplacement := gomega.HaveField("ExternalIDs", gomega.HaveKeyWithValue(libovsdbops.ObjectNameKey.String(), f.one.Name+"_work/replacement"))
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(ownedByReplacement))
	f.g.Expect(readSNAT()).To(gomega.ConsistOf(ownedByReplacement))
}

func (f *selectiveEgressFixture) addManagementPort(managementIP string) {
	f.t.Helper()
	port := &nbdb.LogicalSwitchPort{Name: f.network.GetNetworkScopedK8sMgmtIntfName(f.node.Name), Addresses: []string{"0a:58:0a:80:00:02 " + managementIP}}
	ops, err := libovsdbops.CreateOrUpdateLogicalSwitchPortsAndSwitchOps(f.nb, nil, &nbdb.LogicalSwitch{Name: f.node.Name}, port)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage the local management port")
	_, err = libovsdbops.TransactAndCheck(f.nb, ops)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "install the local management port")
}

func TestSelectiveRerouteMarkFollowsManagementHop(t *testing.T) {
	for _, scenario := range []string{"startup", "live", "live with missing node", "migrated catch-all"} {
		t.Run(scenario, func(t *testing.T) {
			testSelectiveRerouteMarkFollowsManagementHop(t, scenario)
		})
	}
}

func testSelectiveRerouteMarkFollowsManagementHop(t *testing.T, scenario string) {
	t.Helper()
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	const managementIP, transitIP = "10.128.0.2", "100.88.0.3"
	f.addManagementPort(managementIP)
	remote := f.node.DeepCopy()
	remote.Name = "remote-egress-node"
	remote.Annotations[util.OvnTransitSwitchPortAddr] = `{"ipv4":"100.88.0.3/16"}`
	f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the remote egress node")
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe both nodes")

	owner := f.one.DeepCopy()
	owner.Status.Items[0].EgressIP = "198.18.0.10"
	owner.Status.Items = append(owner.Status.Items, eipv1.EgressIPStatusItem{Node: remote.Name, EgressIP: "198.51.100.13"})
	owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
	f.g.Expect(owners.Update(owner)).To(gomega.Succeed(), "observe both egress assignments")
	f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "program the selective assignment for the local pod")
	marked := gomega.And(
		gomega.HaveField("Nexthops", gomega.ConsistOf(managementIP, transitIP)),
		gomega.HaveField("Options", gomega.HaveKeyWithValue("pkt_mark", types.EgressIPSecondaryInterfaceMark)),
	)
	policies := f.reroutes(owner.Name)
	f.g.Expect(policies).To(gomega.ConsistOf(marked), "start with both hops and the secondary mark")
	policy := policies[0]
	policy.Options["ecmp_symmetric_reply"] = "true"
	ops, err := libovsdbops.UpdateLogicalRouterPoliciesOps(f.nb, nil, policy)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage an independent reroute option")
	_, err = libovsdbops.TransactAndCheck(f.nb, ops)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "persist the independent option")
	if scenario == "migrated catch-all" {
		owner = owner.DeepCopy()
		owner.Spec.TrafficSelector = nil
		f.g.Expect(owners.Update(owner)).To(gomega.Succeed(), "remove the selector while offline")
		f.restartNetwork()
		f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(gomega.And(marked,
			gomega.HaveField("Priority", types.EgressIPCatchAllReroutePriority))), "preserve the mark while migrating both hops to catch-all")
	}
	if scenario == "startup" {
		f.restartNetwork()
		f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(marked), "preserve the mark during startup with both hops")
	} else {
		localOnly := owner.DeepCopy()
		localOnly.Status.Items = localOnly.Status.Items[:1]
		f.g.Expect(owners.Update(localOnly)).To(gomega.Succeed(), "observe transit assignment withdrawal")
		f.g.Expect(f.controller.reconcileEgressIP(owner, localOnly)).To(gomega.Succeed(), "remove the transit hop")
		f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(gomega.And(
			gomega.HaveField("Nexthops", gomega.ConsistOf(managementIP)),
			gomega.HaveField("Options", gomega.HaveKeyWithValue("pkt_mark", types.EgressIPSecondaryInterfaceMark)),
		)), "preserve the mark while the management hop survives")
		f.g.Expect(owners.Update(owner)).To(gomega.Succeed(), "observe the restored transit assignment")
		f.g.Expect(f.controller.reconcileEgressIP(localOnly, owner)).To(gomega.Succeed(), "restore the transit hop")
		f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(marked), "restore both hops before removing the management hop")
	}

	remoteOnly := owner.DeepCopy()
	remoteOnly.Status.Items = remoteOnly.Status.Items[1:]
	f.g.Expect(owners.Update(remoteOnly)).To(gomega.Succeed(), "observe local assignment withdrawal")
	if scenario == "startup" {
		f.restartNetwork()
	} else {
		if scenario == "live with missing node" {
			f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Delete(f.node)).To(gomega.Succeed(), "remove the old node before status withdrawal")
		}
		f.g.Expect(f.controller.reconcileEgressIP(owner, remoteOnly)).To(gomega.Succeed(), "withdraw the local status")
	}
	unmarked := gomega.And(
		gomega.HaveField("Nexthops", gomega.ConsistOf(transitIP)),
		gomega.HaveField("Options", gomega.Equal(map[string]string{"ecmp_symmetric_reply": "true"})),
	)
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(unmarked), "clear only the secondary mark before replay")
	if scenario == "live with missing node" {
		f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(f.node)).To(gomega.Succeed(), "restore the pod's node before replay")
	}
	f.g.Expect(f.controller.reconcileEgressIPPod(f.pod, f.pod)).To(gomega.Succeed(), "reconcile the unchanged pod")
	f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(unmarked), "keep the transit-only policy unmarked")
}

func TestSelectiveStatusWithdrawalAfterInterfaceChange(t *testing.T) {
	for _, scope := range []string{"owner deletion", "status removal", "pod deselection", "pod replay"} {
		t.Run(scope, func(t *testing.T) {
			f := newSelectiveEgressFixture(t, "default", "IPv4")
			f.addManagementPort("10.128.0.2")
			owner := f.one.DeepCopy()
			pod := f.pod
			pods := f.watchFactory.PodCoreInformer().Informer().GetStore()
			nodes := f.watchFactory.NodeCoreInformer().Informer().GetStore()
			var retainedNode *corev1.Node
			if scope == "owner deletion" || scope == "pod deselection" {
				pod = f.movePodToRemoteNode()
			} else {
				retainedNode = f.node.DeepCopy()
				retainedNode.Name = "other-egress"
				retainedNode.Annotations[util.OvnTransitSwitchPortAddr] = `{"ipv4":"100.88.0.3/16"}`
				f.g.Expect(nodes.Add(retainedNode)).To(gomega.Succeed(), "cache the other egress node")
				f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe the other egress node")
				owner.Status.Items = append(owner.Status.Items, eipv1.EgressIPStatusItem{Node: retainedNode.Name, EgressIP: "198.51.100.19"})
			}
			if scope == "pod deselection" {
				owner.Spec.PodSelector.MatchLabels = map[string]string{"use-egress": "one"}
				pod = pod.DeepCopy()
				pod.Labels = map[string]string{"use-egress": "one"}
				f.g.Expect(pods.Update(pod)).To(gomega.Succeed(), "select the remote pod")
			}
			owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
			f.g.Expect(owners.Update(owner)).To(gomega.Succeed(), "cache the assigned owner")
			f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "install the original gateway hop and SNAT")
			before := f.reroutes(owner.Name)
			f.g.Expect(before).To(gomega.HaveLen(1), "install one reroute for the pod")
			f.g.Expect(before[0].Nexthops).To(gomega.ContainElement(strings.SplitN(f.joinIP, "/", 2)[0]), "steer via the local gateway before the interface edit")
			f.g.Expect(f.ownerSNATs(owner.Name)).To(gomega.HaveLen(1), "install the local OVN SNAT")

			moved := f.node.DeepCopy()
			moved.Annotations[util.OvnNodeIfAddr] = `{"ipv4":"198.18.0.2/24"}`
			moved.Annotations[util.OVNNodeHostCIDRs] = `["198.18.0.2/24","198.51.100.2/24"]`
			f.g.Expect(nodes.Update(moved)).To(gomega.Succeed(), "reclassify the unchanged local EgressIP address")
			switch scope {
			case "owner deletion":
				f.g.Expect(owners.Delete(owner)).To(gomega.Succeed(), "delete the owner from the informer")
				f.g.Expect(f.controller.reconcileEgressIP(owner, nil)).To(gomega.Succeed(), "withdraw the owner after the interface edit")
				f.g.Expect(f.reroutes(owner.Name)).To(gomega.BeEmpty(), "remove the remote pod's obsolete gateway reroute")
			case "pod deselection":
				unselected := pod.DeepCopy()
				delete(unselected.Labels, "use-egress")
				f.g.Expect(pods.Update(unselected)).To(gomega.Succeed(), "deselect the remote pod")
				f.g.Expect(f.controller.reconcileEgressIPPod(pod, unselected)).To(gomega.Succeed(), "withdraw only this pod's selective programming")
				f.g.Expect(f.reroutes(owner.Name)).To(gomega.BeEmpty(), "remove the deselected pod's obsolete gateway reroute")
			default:
				remaining := owner.DeepCopy()
				remaining.Status.Items = remaining.Status.Items[1:]
				wantHops := []string{"100.88.0.3"}
				if scope == "pod replay" {
					replacement := f.node.DeepCopy()
					replacement.Name = "replacement-egress"
					replacement.Annotations[util.OvnTransitSwitchPortAddr] = `{"ipv4":"100.88.0.4/16"}`
					f.g.Expect(nodes.Add(replacement)).To(gomega.Succeed(), "cache the replacement egress node")
					f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe the replacement egress node")
					movedStatus := owner.Status.Items[0]
					movedStatus.Node = replacement.Name
					remaining.Status.Items = append(remaining.Status.Items, movedStatus)
					wantHops = append(wantHops, "100.88.0.4")
				}
				f.g.Expect(owners.Update(remaining)).To(gomega.Succeed(), "withdraw only the local status")
				withdraw := func() error {
					if scope == "status removal" {
						return f.controller.reconcileEgressIP(owner, remaining)
					}
					return f.controller.reconcileEgressIPPod(pod, pod)
				}
				noTransit := retainedNode.DeepCopy()
				delete(noTransit.Annotations, util.OvnTransitSwitchPortAddr)
				f.g.Expect(nodes.Update(noTransit)).To(gomega.Succeed(), "lose sight of the retained node's transit address")
				f.g.Expect(withdraw()).To(gomega.MatchError(gomega.ContainSubstring("unable to fetch transit switch IP")), "retry withdrawal while the retained hop is unknown")
				f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(before), "keep both installed hops until withdrawal can safely proceed")
				f.g.Expect(f.ownerSNATs(owner.Name)).To(gomega.HaveLen(1), "keep local SNAT while its steering remains installed")

				unclassified := retainedNode.DeepCopy()
				delete(unclassified.Annotations, util.OvnNodeIfAddr)
				f.g.Expect(nodes.Update(unclassified)).To(gomega.Succeed(), "restore transit without the primary-interface annotation")
				f.g.Expect(withdraw()).To(gomega.Succeed(), "withdraw the local hop using the retained transit address")
				f.g.Expect(f.reroutes(owner.Name)).To(gomega.ConsistOf(gomega.And(
					gomega.HaveField("UUID", before[0].UUID),
					gomega.HaveField("Nexthops", gomega.ConsistOf(wantHops)),
				)), "update the local status's hop while keeping the other transit hop on the same policy")
			}
			f.g.Expect(f.ownerSNATs(owner.Name)).To(gomega.BeEmpty(), "remove the retired local SNAT")
		})
	}
}

func TestStartupRepairsRemoteRerouteAfterInterfaceChange(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	pod := f.movePodToRemoteNode()
	const managementIP = "10.128.0.2"
	f.addManagementPort(managementIP)
	secondary := f.one.DeepCopy()
	secondary.Status.Items[0].EgressIP = "198.18.0.10"
	store := f.watchFactory.EgressIPInformer().Informer().GetStore()
	nodes := f.watchFactory.NodeCoreInformer().Informer().GetStore()
	unknown := f.node.DeepCopy()
	delete(unknown.Annotations, util.OvnNodeIfAddr)
	assertRepairWaitsForInterface := func() {
		originalReroutes := f.reroutes(f.one.Name)
		originalNATs := f.ownerSNATs(f.one.Name)
		f.g.Expect(nodes.Update(unknown)).To(gomega.Succeed(), "observe the node without its primary interface annotation")
		f.controller.UnregisterNetwork(f.network.GetNetworkName())
		f.controller.ensureNetworkPending(f.network.GetNetworkName())
		f.g.Expect(f.controller.SyncNetworkReady(f.network.GetNetworkName())).To(
			gomega.MatchError(gomega.ContainSubstring("cannot validate EgressIP")), "retry repair until remote steering can be classified")
		f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(originalReroutes), "keep the original reroute while classification is unknown")
		f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.ConsistOf(originalNATs), "keep any original SNAT while classification is unknown")
	}
	f.g.Expect(store.Update(secondary)).To(gomega.Succeed(), "assign the address on the secondary interface")
	f.programRemoteAssignment(secondary, pod)
	f.restartNetwork()
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("Nexthops", gomega.ConsistOf(managementIP)),
		gomega.HaveField("Options", gomega.HaveKeyWithValue("pkt_mark", types.EgressIPSecondaryInterfaceMark)),
	)), "retain healthy management-port steering")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.BeEmpty(), "exercise startup with remote steering and no OVN SNAT")
	assertRepairWaitsForInterface()
	f.g.Expect(nodes.Update(f.node)).To(gomega.Succeed(), "restore the primary interface annotation")
	f.g.Expect(f.controller.SyncNetworkReady(f.network.GetNetworkName())).To(gomega.Succeed(), "retain the management-port reroute on retry")

	// The gateway hop is already present, as it can be after a partial move.
	f.programRemoteAssignment(f.one, pod)
	f.g.Expect(store.Update(f.one)).To(gomega.Succeed(), "move the assignment to the OVN interface on the same node")
	f.restartNetwork()
	gatewayIP := strings.SplitN(f.joinIP, "/", 2)[0]
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("Nexthops", gomega.ConsistOf(gatewayIP)),
		gomega.HaveField("Options", gomega.Not(gomega.HaveKey("pkt_mark"))),
	)), "retain the gateway hop and clear obsolete management-port steering")

	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.HaveLen(1), "retain the live OVN SNAT after repair")
	assertRepairWaitsForInterface()

	moved := f.node.DeepCopy()
	moved.Annotations[util.OvnNodeIfAddr] = `{"ipv4":"198.18.0.2/24"}`
	moved.Annotations[util.OVNNodeHostCIDRs] = `["198.18.0.2/24","198.51.100.2/24"]`
	f.g.Expect(nodes.Update(moved)).To(gomega.Succeed(), "move the original subnet to the secondary interface with the same EgressIP status")
	f.g.Expect(f.controller.SyncNetworkReady(f.network.GetNetworkName())).To(gomega.Succeed(), "repair the assignment after the interface is known")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "remove the old gateway reroute before replay")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.BeEmpty(), "remove OVN SNAT before replaying the secondary host assignment")
	f.programRemoteAssignment(f.one, pod)
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("Nexthops", gomega.ConsistOf(managementIP)),
		gomega.HaveField("Options", gomega.HaveKeyWithValue("pkt_mark", types.EgressIPSecondaryInterfaceMark)),
	)), "use only the marked management hop after replay")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.BeEmpty(), "leave translation to the host after replay")
}

func TestStartupRepairsLocalRerouteAfterInterfaceChange(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	const managementIP = "10.128.0.2"
	f.addManagementPort(managementIP)
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "program the local selective assignment")
	before := f.ownerSNATs(f.one.Name)
	f.g.Expect(before).To(gomega.HaveLen(1), "capture the local OVN SNAT")
	reroutes := f.reroutes(f.one.Name)
	f.g.Expect(reroutes).To(gomega.ConsistOf(gomega.HaveField("Nexthops", gomega.ConsistOf(strings.SplitN(f.joinIP, "/", 2)[0]))), "capture the original gateway hop")
	unknown := f.node.DeepCopy()
	delete(unknown.Annotations, util.OvnNodeIfAddr)
	nodes := f.watchFactory.NodeCoreInformer().Informer().GetStore()
	f.g.Expect(nodes.Update(unknown)).To(gomega.Succeed(), "remove the primary interface annotation")
	network := f.network.GetNetworkName()
	f.controller.UnregisterNetwork(network)
	f.controller.ensureNetworkPending(network)
	f.g.Expect(f.controller.SyncNetworkReady(network)).To(
		gomega.MatchError(gomega.ContainSubstring("cannot validate EgressIP")), "retry when local steering cannot be classified")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.ConsistOf(before), "preserve the local SNAT until retry")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(reroutes), "preserve the working gateway hop while classification is unknown")

	moved := f.node.DeepCopy()
	moved.Annotations[util.OvnNodeIfAddr] = `{"ipv4":"198.18.0.2/24"}`
	moved.Annotations[util.OVNNodeHostCIDRs] = `["198.18.0.2/24","198.51.100.2/24"]`
	f.g.Expect(nodes.Update(moved)).To(gomega.Succeed(), "move the assigned subnet to a secondary interface")
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	f.g.Expect(f.controller.SyncNetworkReady(network)).To(gomega.Succeed(), "retry startup with the new interface classification")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty(), "withdraw the old gateway hop before replay")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.BeEmpty(), "withdraw the matching OVN SNAT")
	f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed(), "replay the same address and node on the secondary interface")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("Nexthops", gomega.ConsistOf(managementIP)),
		gomega.HaveField("Options", gomega.HaveKeyWithValue("pkt_mark", types.EgressIPSecondaryInterfaceMark)),
	)), "use only the management-port hop after replay")
	f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.BeEmpty(), "leave translation to the host")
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
