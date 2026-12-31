// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	eipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	trafficv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/external_ids_syncer/logical_router_policy"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/retry"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/syncmap"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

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

func TestEgressTrafficMigrationSkipsUnchangedRows(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "program the current EgressIP assignments")
	legacy := f.legacyFallbackPolicy()
	legacy.UUID = ""
	currentHops := f.reroutes(f.fallback.Name)[0].Nexthops
	// The duplicate's transit hop must still be assigned to survive startup repair.
	f.addRemoteAssignment(f.fallback)
	legacy.Nexthops = []string{"100.88.0.3"}
	ops, err := libovsdbops.CreateOrUpdateLogicalRouterPolicyWithPredicateOps(f.nb, nil, f.router, &legacy, func(p *nbdb.LogicalRouterPolicy) bool {
		return p.ExternalIDs[libovsdbops.PrimaryIDKey.String()] == legacy.ExternalIDs[libovsdbops.PrimaryIDKey.String()]
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage a duplicate legacy catch-all policy")
	_, err = libovsdbops.TransactAndCheck(f.nb, ops)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "persist both legacy and current policies")
	f.g.Expect(f.reroutes(f.fallback.Name)).To(gomega.HaveLen(2), "exercise duplicate policy migration")
	selective := append(f.ownerSNATs(f.one.Name), f.ownerSNATs(f.two.Name)...)
	f.g.Expect(selective).To(gomega.HaveLen(2))
	cache, err := f.controller.generateCacheForEgressIP(egressIPAllNetworks)
	f.g.Expect(err).NotTo(gomega.HaveOccurred())
	cache.trafficMatches, err = f.controller.syncEgressTraffic(cache.trafficSnapshot)
	f.g.Expect(err).NotTo(gomega.HaveOccurred())
	migrate := func() {
		t.Helper()
		migration := egressIPMigration{matches: cache.trafficMatches, reroutes: map[string]egressRerouteRepair{}}
		ops, err := f.controller.syncStaleEgressReroutePolicyOps(cache, egressIPAllNetworks, migration.reroutes)
		f.g.Expect(err).NotTo(gomega.HaveOccurred())
		f.g.Expect(f.controller.migrateEgressIPReroutePriorities(ops, egressIPAllNetworks, migration)).To(gomega.Succeed())
		f.g.Expect(append(f.ownerSNATs(f.one.Name), f.ownerSNATs(f.two.Name)...)).To(gomega.ConsistOf(selective))
	}
	migrate()
	f.g.Expect(f.reroutes(f.fallback.Name)).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("Priority", types.EgressIPCatchAllReroutePriority),
		gomega.HaveField("Nexthops", gomega.ConsistOf(append(slices.Clone(currentHops), legacy.Nexthops...))),
	)), "merge duplicate policies at the current priority")
	recording := libovsdbtest.NewRecordingClient(f.nb)
	f.controller.nbClient = recording
	migrate()
	f.g.Expect(recording.Transactions).To(gomega.BeEmpty(), "unchanged migration must not rewrite policy or NAT rows")
	_, err = f.controller.migrateRouterEgressIPPoliciesOps(nil, "deleted-router", egressIPAllNetworks, egressIPMigration{matches: cache.trafficMatches})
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

func TestEgressRestartRemoteCatchAllBecomesSelective(t *testing.T) {
	f := newSelectiveEgressFixture(t, "default", "IPv4")
	pod := f.movePodToRemoteNode()
	f.programRemoteAssignment(f.fallback, pod)
	f.g.Expect(f.ownerSNATs(f.fallback.Name)).To(gomega.HaveLen(1))
	f.g.Expect(f.reroutes(f.fallback.Name)).To(gomega.BeEmpty())
	converted := f.fallback.DeepCopy()
	converted.Spec.TrafficSelector = f.one.Spec.TrafficSelector
	store := f.watchFactory.EgressIPInformer().Informer().GetStore()
	f.g.Expect(store.Delete(f.one)).To(gomega.Succeed())
	f.g.Expect(store.Update(converted)).To(gomega.Succeed())
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	f.restartNetwork()
	f.g.Expect(f.ownerSNATs(converted.Name)).To(gomega.BeEmpty(), "defer SNAT until the egress-zone reroute is ready")
	f.g.Expect(f.controller.reconcileEgressIP(nil, converted)).To(gomega.Succeed())
	f.g.Expect(f.reroutes(converted.Name)).To(gomega.HaveLen(1))
	nats := f.ownerSNATs(converted.Name)
	f.g.Expect(nats).To(gomega.HaveLen(1))
	f.g.Expect(nats[0].Match).NotTo(gomega.BeEmpty())
}

func TestEgressRestartReassignedSNATAddress(t *testing.T) {
	for _, family := range []string{"IPv4", "IPv6"} {
		t.Run(family, func(t *testing.T) {
			f := newSelectiveEgressFixture(t, "default", family)
			f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "program all owners before restart")
			oldAddress := f.one.Status.Items[0].EgressIP
			fallback := f.ownerSNATs(f.fallback.Name)
			f.g.Expect(fallback).To(gomega.HaveLen(1))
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
			f.g.Expect(f.ownerSNATs(f.fallback.Name)).To(gomega.ConsistOf(fallback), "keep the original catch-all before replay")
			for _, owner := range []*eipv1.EgressIP{updated, peer} {
				f.g.Expect(f.ownerSNATs(owner.Name)).To(gomega.BeEmpty(), "withdraw the reassigned address before replay")
				f.g.Expect(f.reroutes(owner.Name)).To(gomega.BeEmpty(), "withdraw the gateway hop until its SNAT is ready")
			}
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

func (f *selectiveEgressFixture) programRemoteAssignment(owner *eipv1.EgressIP, pod *corev1.Pod) {
	f.t.Helper()
	traffic, err := f.controller.egressTrafficMatchesFor(owner)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the selective traffic match")
	applied := egressStatuses{make(map[eipv1.EgressIPStatusItem]string)}
	f.g.Expect(f.controller.addPodEgressIPAssignment(f.network, owner.Name, owner.Status.Items[0],
		getEgressIPPktMark(owner.Name, owner.Annotations), pod, f.podIPs, traffic, applied)).To(gomega.Succeed(), "install selective egress-zone steering")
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
	for _, enabled := range []bool{true, false} {
		for _, repairs := range []int{1, 2} {
			t.Run(fmt.Sprintf("gate=%t/repairs=%d", enabled, repairs), func(t *testing.T) {
				testStartupWithdrawsConvertedRemoteLayer3GatewayMarkBeforeReplay(t, enabled, repairs)
			})
		}
	}
}

func testStartupWithdrawsConvertedRemoteLayer3GatewayMarkBeforeReplay(t *testing.T, gateEnabled bool, repairs int) {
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
	for range repairs {
		f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
		f.restartNetwork()
		marks, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.gateway, func(policy *nbdb.LogicalRouterPolicy) bool {
			return isEgressIPMarkPriority(policy.Priority)
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read the converted owner's gateway mark")
		f.g.Expect(marks).To(gomega.ConsistOf(gomega.HaveField("Priority", types.EgressIPCatchAllSNATMarkPriority)), "convert the sole owner's mark")
		f.assertServedPodIPs(nil)
	}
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
