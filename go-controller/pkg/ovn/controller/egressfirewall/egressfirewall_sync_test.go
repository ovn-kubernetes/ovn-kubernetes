// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package egressfirewall

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"testing"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	corelisters "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	ovncnitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	egressfirewallapi "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressfirewall/v1"
	egressfirewallfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressfirewall/v1/apis/clientset/versioned/fake"
	egressfirewalllisters "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressfirewall/v1/apis/listers/egressfirewall/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	libovsdbutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	fakenetworkmanager "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	addressset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/address_set"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/syncmap"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

type noopDNSNameResolver struct{}

func (noopDNSNameResolver) Add(string, string) (addressset.AddressSet, error) { return nil, nil }
func (noopDNSNameResolver) Delete(string) error                               { return nil }
func (noopDNSNameResolver) Run() error                                        { return nil }
func (noopDNSNameResolver) Shutdown()                                         {}
func (noopDNSNameResolver) DeleteStaleAddrSets(libovsdbclient.Client) error   { return nil }

type panicTransactClient struct {
	libovsdbclient.Client
}

func (p *panicTransactClient) Transact(context.Context, ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	panic("unexpected Transact call")
}

func mustNetInfo(t *testing.T, name, subnets string) util.NetInfo {
	t.Helper()
	ni, err := util.NewNetInfo(&ovncnitypes.NetConf{
		NetConf:  cnitypes.NetConf{Name: name},
		Topology: types.Layer3Topology,
		Subnets:  subnets,
		Role:     types.NetworkRolePrimary,
		MTU:      1400,
	})
	require.NoError(t, err)
	return ni
}

const (
	syncTestNamespace = "namespace1"
	syncTestUDNName   = "udn-test"
	syncTestZone      = "node1"
	syncTestKey       = syncTestNamespace + "/" + egressFirewallName
)

// newSyncTestEF returns the EgressFirewall of syncTestNamespace with the given rules.
// Its status already reports the rules as applied in syncTestZone, so a successful
// sync has no status to write.
func newSyncTestEF(rules ...egressfirewallapi.EgressFirewallRule) *egressfirewallapi.EgressFirewall {
	return &egressfirewallapi.EgressFirewall{
		ObjectMeta: metav1.ObjectMeta{
			Name:            egressFirewallName,
			Namespace:       syncTestNamespace,
			ResourceVersion: "1",
		},
		Spec: egressfirewallapi.EgressFirewallSpec{Egress: rules},
		Status: egressfirewallapi.EgressFirewallStatus{
			Messages: []string{types.GetZoneStatus(syncTestZone, EgressFirewallAppliedCorrectly)},
		},
	}
}

// syncTestHarness holds an EFController built to call sync() directly, along with
// the fixtures that a test changes between two syncs.
type syncTestHarness struct {
	oc             *EFController
	nbClient       libovsdbclient.Client
	networkManager *fakenetworkmanager.FakeNetworkManager
	efIndexer      cache.Indexer
	efLister       egressfirewalllisters.EgressFirewallLister
	// pgName is the port group of syncTestNamespace, which is present in NB.
	pgName string
}

// newSyncTestHarness builds an EFController whose listers hold syncTestNamespace and ef.
// The namespace has a primary network named syncTestUDNName with the given subnets.
// The controller has a DNS name resolver that does nothing and an EgressFirewall
// client that fails the test on any call, since the status of ef needs no update;
// a test that needs more replaces them on the controller.
func newSyncTestHarness(t *testing.T, subnets string, ef *egressfirewallapi.EgressFirewall) *syncTestHarness {
	t.Helper()
	require.NoError(t, config.PrepareTestConfig(), "failed to prepare test config")
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true

	networkManager := &fakenetworkmanager.FakeNetworkManager{
		PrimaryNetworks: map[string]util.NetInfo{
			syncTestNamespace: mustNetInfo(t, syncTestUDNName, subnets),
		},
		NotFoundNamespaces: sets.New[string](),
	}

	ownerController := syncTestUDNName + "-network-controller"
	pgName := libovsdbutil.GetPortGroupName(getNamespacePortGroupDbIDs(syncTestNamespace, ownerController))
	initialDB := libovsdbtest.TestSetup{
		NBData: []libovsdbtest.TestData{
			&nbdb.PortGroup{
				Name: pgName,
				ExternalIDs: map[string]string{
					libovsdbops.OwnerTypeKey.String():       libovsdbops.NamespaceOwnerType,
					libovsdbops.OwnerControllerKey.String(): ownerController,
					libovsdbops.ObjectNameKey.String():      syncTestNamespace,
				},
			},
		},
	}
	nbClient, _, cleanup, err := libovsdbtest.NewNBSBTestHarness(initialDB)
	require.NoError(t, err, "failed to create NB test harness")
	t.Cleanup(cleanup.Cleanup)

	nsIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, nsIndexer.Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: syncTestNamespace}}),
		"failed to add namespace to the lister")

	efIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, efIndexer.Add(ef), "failed to add egress firewall to the lister")
	efLister := egressfirewalllisters.NewEgressFirewallLister(efIndexer)

	efClient := &egressfirewallfake.Clientset{}
	efClient.AddReactor("*", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		t.Errorf("unexpected EgressFirewall client call: %s %s", action.GetVerb(), action.GetResource().Resource)
		return true, nil, fmt.Errorf("unexpected EgressFirewall client call")
	})

	oc := &EFController{
		name:            "test",
		zone:            syncTestZone,
		cache:           syncmap.NewSyncMap[*cacheEntry](),
		nbClient:        nbClient,
		kube:            &kube.KubeOVN{EgressFirewallClient: efClient},
		namespaceLister: corelisters.NewNamespaceLister(nsIndexer),
		efLister:        efLister,
		networkManager:  networkManager,
		ruleCounter:     sync.Map{},
		dnsNameResolver: noopDNSNameResolver{},
	}
	// The rule counter holds what an earlier sync of ef would have stored, so that
	// the first sync does not count the EgressFirewall as new in the global metrics.
	oc.ruleCounter.Store(syncTestKey, uint32(len(ef.Spec.Egress)))

	return &syncTestHarness{
		oc:             oc,
		nbClient:       nbClient,
		networkManager: networkManager,
		efIndexer:      efIndexer,
		efLister:       efLister,
		pgName:         pgName,
	}
}

// aclsByRuleIndex returns the egress firewall ACLs of syncTestNamespace found in NB,
// keyed by rule index, after checking that the namespace port group references
// exactly those ACLs.
func (h *syncTestHarness) aclsByRuleIndex(t *testing.T, msg string) map[string]*nbdb.ACL {
	t.Helper()
	p := libovsdbops.GetPredicate[*nbdb.ACL](h.oc.GetEgressFirewallACLDbIDsNoRule(syncTestNamespace), nil)
	acls, err := libovsdbops.FindACLsWithPredicate(h.nbClient, p)
	require.NoError(t, err, "failed to list egress firewall ACLs %s", msg)
	byIndex := make(map[string]*nbdb.ACL, len(acls))
	uuids := make([]string, 0, len(acls))
	for _, acl := range acls {
		byIndex[acl.ExternalIDs[libovsdbops.RuleIndex.String()]] = acl
		uuids = append(uuids, acl.UUID)
	}
	pg, err := libovsdbops.GetPortGroup(h.nbClient, &nbdb.PortGroup{Name: h.pgName})
	require.NoError(t, err, "failed to get port group %s", msg)
	require.ElementsMatch(t, uuids, pg.ACLs, "expected the port group to reference the egress firewall ACLs %s", msg)
	return byIndex
}

func TestEFControllerSync_UpdatesOnSubnetChangeAndSkipsWhenUnchanged(t *testing.T) {
	ef := newSyncTestEF(egressfirewallapi.EgressFirewallRule{
		Type: egressfirewallapi.EgressFirewallRuleAllow,
		To:   egressfirewallapi.EgressFirewallDestination{CIDRSelector: "10.128.1.0/24"},
	})
	h := newSyncTestHarness(t, "10.128.0.0/14", ef)
	oc, nbClient, networkManager, pgName := h.oc, h.nbClient, h.networkManager, h.pgName
	const namespace = syncTestNamespace

	// Keep the subnet intersecting the destination CIDR, but change it so we can verify the ACL match
	// is updated (rather than just removing the exclusion entirely).
	netInfo2 := mustNetInfo(t, syncTestUDNName, "10.128.0.0/15")

	// First sync creates ACLs and stores cache entry.
	err := oc.sync(namespace + "/" + egressFirewallName)
	require.NoError(t, err)

	p := libovsdbops.GetPredicate[*nbdb.ACL](oc.GetEgressFirewallACLDbIDs(namespace, 0), nil)
	acls, err := libovsdbops.FindACLsWithPredicate(oc.nbClient, p)
	require.NoError(t, err)
	require.Len(t, acls, 1)
	require.Contains(t, acls[0].Match, "ip4.dst != 10.128.0.0/14")

	// Update netInfo subnets (same network name => same PG name), then sync again.
	networkManager.Lock()
	networkManager.PrimaryNetworks[namespace] = netInfo2
	networkManager.Unlock()

	err = oc.sync(namespace + "/" + egressFirewallName)
	require.NoError(t, err)

	acls, err = libovsdbops.FindACLsWithPredicate(oc.nbClient, p)
	require.NoError(t, err)
	require.Len(t, acls, 1)
	require.NotContains(t, acls[0].Match, "ip4.dst != 10.128.0.0/14")
	require.Contains(t, acls[0].Match, "ip4.dst != 10.128.0.0/15")

	// Deleting a primary NAD transiently leaves its namespace with the required
	// UDN label but no active primary network. This must clean up EF state without
	// returning an error to the infinite-retry EF controller. Once the primary
	// network is active again, the NAD reconciler requeues and restores the EF.
	networkManager.Lock()
	networkManager.PrimaryNetworks[namespace] = nil
	networkManager.Unlock()
	require.NoError(t, oc.sync(namespace+"/"+egressFirewallName))

	acls, err = libovsdbops.FindACLsWithPredicate(oc.nbClient, p)
	require.NoError(t, err)
	require.Empty(t, acls)
	_, ok := oc.cache.Load(namespace)
	require.False(t, ok)

	networkManager.Lock()
	networkManager.PrimaryNetworks[namespace] = netInfo2
	networkManager.Unlock()
	require.NoError(t, oc.sync(namespace+"/"+egressFirewallName))

	acls, err = libovsdbops.FindACLsWithPredicate(oc.nbClient, p)
	require.NoError(t, err)
	require.Len(t, acls, 1)
	require.Contains(t, acls[0].Match, "ip4.dst != 10.128.0.0/15")

	// Now that netInfo, EF, and PG are stable, ensure we skip OVN updates.
	oc.nbClient = &panicTransactClient{Client: nbClient}
	require.NotPanics(t, func() {
		err = oc.sync(namespace + "/" + egressFirewallName)
	})
	require.NoError(t, err)

	// No further changes; ensure match is still the updated one.
	acls, err = libovsdbops.FindACLsWithPredicate(nbClient, p)
	require.NoError(t, err)
	require.Len(t, acls, 1)
	require.NotContains(t, acls[0].Match, "ip4.dst != 10.128.0.0/14")
	require.Contains(t, acls[0].Match, "ip4.dst != 10.128.0.0/15")

	// Sanity: the controller cache is present and matches current pg/subnets.
	entry, ok := oc.cache.Load(namespace)
	require.True(t, ok)
	require.Equal(t, pgName, entry.pgName)
	require.True(t, util.IsIPNetsEqual(subnetsForNetInfo(netInfo2), entry.subnets))
}

func TestEFControllerSync_AddsCIDRExclusionWhenPrimaryNetworkAddsOverlappingSubnet(t *testing.T) {
	ef := newSyncTestEF(egressfirewallapi.EgressFirewallRule{
		Type: egressfirewallapi.EgressFirewallRuleAllow,
		To:   egressfirewallapi.EgressFirewallDestination{CIDRSelector: "10.129.1.0/24"},
	})
	h := newSyncTestHarness(t, "10.128.0.0/16", ef)
	oc, networkManager, pgName := h.oc, h.networkManager, h.pgName
	const namespace = syncTestNamespace

	netInfoAfter := mustNetInfo(t, syncTestUDNName, "10.128.0.0/16,10.129.0.0/16")

	err := oc.sync(namespace + "/" + egressFirewallName)
	require.NoError(t, err)

	p := libovsdbops.GetPredicate[*nbdb.ACL](oc.GetEgressFirewallACLDbIDs(namespace, 0), nil)
	acls, err := libovsdbops.FindACLsWithPredicate(oc.nbClient, p)
	require.NoError(t, err)
	require.Len(t, acls, 1)
	require.Contains(t, acls[0].Match, "ip4.dst == 10.129.1.0/24")
	require.NotContains(t, acls[0].Match, "ip4.dst != 10.129.0.0/16")

	networkManager.Lock()
	networkManager.PrimaryNetworks[namespace] = netInfoAfter
	networkManager.Unlock()

	err = oc.sync(namespace + "/" + egressFirewallName)
	require.NoError(t, err)

	acls, err = libovsdbops.FindACLsWithPredicate(oc.nbClient, p)
	require.NoError(t, err)
	require.Len(t, acls, 1)
	require.Contains(t, acls[0].Match, "ip4.dst == 10.129.1.0/24")
	require.Contains(t, acls[0].Match, "ip4.dst != 10.129.0.0/16")

	entry, ok := oc.cache.Load(namespace)
	require.True(t, ok)
	require.Equal(t, pgName, entry.pgName)
	require.True(t, util.IsIPNetsEqual(subnetsForNetInfo(netInfoAfter), entry.subnets))
}

func TestEFControllerSync_KeepsACLsWhenActiveNetworkLookupFails(t *testing.T) {
	ef := newSyncTestEF(egressfirewallapi.EgressFirewallRule{
		Type: egressfirewallapi.EgressFirewallRuleDeny,
		To:   egressfirewallapi.EgressFirewallDestination{CIDRSelector: "1.2.3.0/24"},
	})
	h := newSyncTestHarness(t, "10.128.0.0/14", ef)

	// Store each status patch in the lister with a new resource version, as the
	// informer would, so the next sync sees the status that was written.
	var statusMessages []string
	efClient := &egressfirewallfake.Clientset{}
	efClient.AddReactor("patch", "egressfirewalls", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patch := &egressfirewallapi.EgressFirewall{}
		if err := json.Unmarshal(action.(k8stesting.PatchAction).GetPatch(), patch); err != nil {
			return true, nil, err
		}
		statusMessages = append(statusMessages, patch.Status.Messages...)
		current, _, err := h.efIndexer.GetByKey(syncTestKey)
		if err != nil {
			return true, nil, err
		}
		updated := current.(*egressfirewallapi.EgressFirewall).DeepCopy()
		updated.Status = patch.Status
		updated.ResourceVersion = strconv.Itoa(len(statusMessages) + 1)
		return true, updated, h.efIndexer.Update(updated)
	})
	h.oc.kube = &kube.KubeOVN{EgressFirewallClient: efClient}

	require.NoError(t, h.oc.sync(syncTestKey), "failed to program the egress firewall")
	require.Len(t, h.aclsByRuleIndex(t, "after the first sync"), 1, "expected one ACL after the first sync")
	programmedEntry, ok := h.oc.cache.Load(syncTestNamespace)
	require.True(t, ok, "expected a cache entry after the first sync")

	// The lookup now fails with an error that is not InvalidPrimaryNetworkError.
	h.networkManager.Lock()
	h.networkManager.NotFoundNamespaces.Insert(syncTestNamespace)
	h.networkManager.Unlock()

	err := h.oc.sync(syncTestKey)
	require.True(t, apierrors.IsNotFound(err), "expected the lookup error to be returned for retry, got: %v", err)
	require.Len(t, h.aclsByRuleIndex(t, "while the lookup fails"), 1, "expected the ACL to be kept while the lookup fails")
	entry, ok := h.oc.cache.Load(syncTestNamespace)
	require.True(t, ok, "expected the cache entry to be kept while the lookup fails")
	require.Same(t, programmedEntry, entry, "expected the cache entry to be unchanged while the lookup fails")
	require.Len(t, statusMessages, 1, "expected the lookup error to be reported in the egress firewall status")
	require.Contains(t, statusMessages[0], types.EgressFirewallErrorMsg, "expected an error status message")

	// The lookup works again: the retry keeps the rule and clears the error status.
	h.networkManager.Lock()
	h.networkManager.NotFoundNamespaces.Delete(syncTestNamespace)
	h.networkManager.Unlock()

	require.NoError(t, h.oc.sync(syncTestKey), "failed to sync once the lookup succeeds again")
	require.Len(t, h.aclsByRuleIndex(t, "after the lookup recovered"), 1, "expected the ACL to be kept after recovery")
	require.Len(t, statusMessages, 2, "expected the status to be updated after recovery")
	require.Contains(t, statusMessages[1], EgressFirewallAppliedCorrectly, "expected the error status to be cleared")
}
