// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	eipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	trafficv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	addressset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/address_set"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/retry"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/syncmap"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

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
	for _, edit := range []string{"class edit", "selector edit", "drop unapplied IPv6"} {
		t.Run(edit, func(t *testing.T) { testSelectiveOwnerWaitsForPeer(t, edit) })
	}
}

func testSelectiveOwnerWaitsForPeer(t *testing.T, edit string) {
	t.Helper()
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	classes := f.watchFactory.TrafficClassInformer().Informer().GetStore()
	left, right := f.class.DeepCopy(), f.peerClass.DeepCopy()
	left.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.0/25"}}
	if edit == "drop unapplied IPv6" {
		left.Spec.Matches = append(left.Spec.Matches, trafficv1.TrafficMatch{DestinationCIDR: "2001:db8::/64"})
	}
	right.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.128/25"}}
	for _, class := range []*trafficv1.TrafficClass{left, right} {
		f.g.Expect(classes.Update(class)).To(gomega.Succeed(), "cache the disjoint original classes")
		f.g.Expect(f.controller.reconcileTrafficClass(class)).To(gomega.Succeed(), "program the disjoint match")
	}
	before := f.reroutes(f.one.Name)
	f.g.Expect(before).To(gomega.HaveLen(1), "install the left owner's original match")
	wider, moved := left.DeepCopy(), right.DeepCopy()
	wider.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.0/24"}}
	moved.Spec.Matches[0].DestinationCIDR = "192.0.2.0/24"
	f.g.Expect(classes.Update(moved)).To(gomega.Succeed(), "observe the peer's edit before reconciling either owner")
	reconcile := func() error { return f.controller.reconcileTrafficClass(wider) }
	if edit == "selector edit" {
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

// Delay the first reroute insert until the next round trip, as when the
// transaction times out before the monitor update reaches the client.
type delayedSelectiveWrite struct {
	libovsdbclient.Client
	pending  []ovsdb.Operation
	timedOut bool
	failRead bool
}

func (c *delayedSelectiveWrite) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	if !c.timedOut {
		for _, op := range ops {
			if op.Op == ovsdb.OperationInsert && op.Table == nbdb.LogicalRouterPolicyTable {
				c.timedOut = true
				c.pending = ops
				return nil, context.DeadlineExceeded
			}
		}
	}
	if c.failRead && len(ops) == 1 && ops[0].Op == ovsdb.OperationSelect {
		return nil, errors.New("injected read failure")
	}
	if c.pending != nil {
		if _, err := libovsdbops.TransactAndCheck(c.Client, c.pending); err != nil {
			return nil, err
		}
		c.pending = nil
	}
	return c.Client.Transact(ctx, ops...)
}

func TestSelectiveDelayedWrite(t *testing.T) {
	for _, scenario := range []string{"retry owner", "replace owner", "failed read before replacement"} {
		t.Run(scenario, func(t *testing.T) {
			f := newSelectiveEgressFixture(t, "default", "IPv4")
			owners := f.watchFactory.EgressIPInformer().Informer().GetStore()
			f.g.Expect(owners.Delete(f.fallback)).To(gomega.Succeed())
			older := f.one.DeepCopy()
			older.Spec.PodSelector.MatchLabels = map[string]string{"eligible": "yes"}
			f.g.Expect(owners.Update(older)).To(gomega.Succeed())
			overlap := f.class.DeepCopy()
			overlap.Spec.Matches = f.peerClass.Spec.Matches
			f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Update(overlap)).To(gomega.Succeed())
			f.g.Expect(f.controller.stageEgressTraffic(older)).To(gomega.Succeed())

			client := &delayedSelectiveWrite{Client: f.nb, failRead: true}
			f.controller.nbClient = client
			f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.MatchError(gomega.ContainSubstring(context.DeadlineExceeded.Error())), "the first add needs no preliminary read")
			f.g.Expect(client.pending).NotTo(gomega.BeEmpty(), "the timed-out insert is still in flight")
			pod := f.pod.DeepCopy()
			winner, loser := f.two.Name, f.one.Name
			if scenario != "retry owner" {
				pod.Labels["eligible"] = "yes"
				f.g.Expect(f.watchFactory.PodCoreInformer().Informer().GetStore().Update(pod)).To(gomega.Succeed())
				winner, loser = f.one.Name, f.two.Name
			}
			if scenario == "failed read before replacement" {
				f.g.Expect(f.controller.reconcileEgressIPPod(nil, pod)).To(gomega.MatchError(gomega.ContainSubstring("injected read failure")))
				state, found := f.controller.podAssignment.Load(getPodKey(pod))
				f.g.Expect(found).To(gomega.BeTrue())
				f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(loser))
				f.g.Expect(state.activeEgressIPs[loser].statusMap).To(gomega.HaveKeyWithValue(f.two.Status.Items[0], egressStatusStatePending))
				f.g.Expect(f.reroutes(winner)).To(gomega.BeEmpty())
				f.g.Expect(f.ownerSNATs(winner)).To(gomega.BeEmpty())
			}
			client.failRead = false
			f.g.Expect(f.controller.reconcileEgressIPPod(nil, pod)).To(gomega.Succeed())
			f.g.Expect(client.pending).To(gomega.BeEmpty())
			f.g.Expect(f.reroutes(winner)).To(gomega.HaveLen(1))
			f.g.Expect(f.ownerSNATs(winner)).To(gomega.HaveLen(1))
			f.g.Expect(f.reroutes(loser)).To(gomega.BeEmpty())
			f.g.Expect(f.ownerSNATs(loser)).To(gomega.BeEmpty())
			client.failRead = true
			f.g.Expect(f.controller.reconcileEgressIPPod(pod, nil)).To(gomega.Succeed(), "confirmed withdrawal needs no preliminary read")
			f.g.Expect(f.reroutes(winner)).To(gomega.BeEmpty(), "withdraw the confirmed owner's reroute")
			f.g.Expect(f.ownerSNATs(winner)).To(gomega.BeEmpty())
		})
	}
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
	f.g.Expect(f.ownerSNATs(dual.Name)).To(gomega.ConsistOf(gomega.HaveField("LogicalIP", f.podIPs[0].IP.String())), "only IPv4 uses the local gateway")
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
	f.g.Expect(f.ownerSNATs(dual.Name)).To(gomega.BeEmpty(), "remove local IPv4 SNAT while remote IPv6 steering remains")
	f.assertServedPodIPs(f.podIPs)
	blocked.addresses = false
	f.g.Expect(withdraw()).To(gomega.MatchError(gomega.ContainSubstring("injected IPv6 withdrawal failure")), "retry IPv4 membership while IPv6 is still blocked")
	f.assertServedPodIPs(f.podIPs[1:])
	f.controller.nbClient = f.nb
	f.controller.addressSetFactory = f.addressSets
	f.g.Expect(withdraw()).To(gomega.Succeed(), "finish withdrawal when IPv6 cleanup can proceed")
	f.g.Expect(f.reroutes(dual.Name)).To(gomega.BeEmpty())
	f.g.Expect(f.ownerSNATs(dual.Name)).To(gomega.BeEmpty())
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

func TestSelectiveWithdrawalPreservesExistingNodeSNAT(t *testing.T) {
	for _, family := range []string{"IPv4", "IPv6"} {
		t.Run(family, func(t *testing.T) {
			f := newSelectiveEgressFixture(t, "default", family)
			config.Gateway.DisableSNATMultipleGWs = true
			extIPs, err := getExternalIPsGR(f.watchFactory, f.node.Name)
			f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the gateway external IPs")
			f.g.Expect(addOrUpdatePodSNAT(f.nb, f.gateway, extIPs, f.podIPs)).To(gomega.Succeed(), "install node SNAT")
			router := &nbdb.LogicalRouter{Name: f.gateway}
			before, err := libovsdbops.GetRouterNATs(f.nb, router)
			f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read node NAT before adding the selective owner")
			f.g.Expect(before).To(gomega.HaveLen(1))
			f.g.Expect(f.controller.reconcileEgressIP(nil, f.one)).To(gomega.Succeed())
			f.g.Expect(f.ownerSNATs(f.one.Name)).To(gomega.HaveLen(1))
			f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
			f.restartNetwork()
			f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1), "recover selective steering")
			node := f.node.DeepCopy()
			delete(node.Annotations, util.OvnNodeL3GatewayConfig)
			f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Update(node)).To(gomega.Succeed())
			f.g.Expect(f.controller.deletePodEgressIPAssignmentsUsingCache(f.one.Name, f.pod, false)).To(gomega.Succeed(), "withdraw without the gateway annotation")
			f.g.Expect(f.reroutes(f.one.Name)).To(gomega.BeEmpty())
			after, err := libovsdbops.GetRouterNATs(f.nb, router)
			f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read node NAT after withdrawing the selective owner")
			f.g.Expect(after).To(gomega.ConsistOf(before), "keep the original node SNAT only")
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
	original := f.controller.networkReconciler
	t.Cleanup(func() { f.controller.networkReconciler = original })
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
