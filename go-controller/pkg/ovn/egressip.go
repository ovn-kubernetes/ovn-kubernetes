// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	utilnet "k8s.io/utils/net"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	egressipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/generator/udn"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	libovsdbutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/metrics"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	networkmanager "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	addressset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/address_set"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/addresssetmanager"
	egresssvc "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/controller/egressservice"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/controller/udnenabledsvc"
	ovnretry "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/retry"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/syncmap"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	egressiputil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/egressip"
	utilerrors "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/errors"
)

type egressIPAddrSetName string
type egressIPFamilyValue string
type egressIPNoReroutePolicyName string
type egressIPQoSRuleName string

const (
	NodeIPAddrSetName             egressIPAddrSetName = addresssetmanager.ClusterNodeIPsAddrSetName
	EgressIPServedPodsAddrSetName egressIPAddrSetName = "egressip-served-pods"
	// the possible values for LRP DB objects for EIPs
	IPFamilyValueV4         egressIPFamilyValue         = "ip4"
	IPFamilyValueV6         egressIPFamilyValue         = "ip6"
	IPFamilyValue           egressIPFamilyValue         = "ip" // use it when its dualstack
	ReplyTrafficNoReroute   egressIPNoReroutePolicyName = "EIP-No-Reroute-reply-traffic"
	NoReRoutePodToPod       egressIPNoReroutePolicyName = "EIP-No-Reroute-Pod-To-Pod"
	NoReRoutePodToJoin      egressIPNoReroutePolicyName = "EIP-No-Reroute-Pod-To-Join"
	NoReRoutePodToNode      egressIPNoReroutePolicyName = "EIP-No-Reroute-Pod-To-Node"
	NoReRouteUDNPodToCDNSvc egressIPNoReroutePolicyName = "EIP-No-Reroute-Pod-To-CDN-Svc"
	ReplyTrafficMark        egressIPQoSRuleName         = "EgressIP-Mark-Reply-Traffic"
	dbIDEIPNamePodDivider                               = "_"
)

func getEgressIPAddrSetDbIDs(name egressIPAddrSetName, network, controller string) *libovsdbops.DbObjectIDs {
	return libovsdbops.NewDbObjectIDs(libovsdbops.AddressSetEgressIP, controller, map[libovsdbops.ExternalIDKey]string{
		// egress ip creates cluster-wide address sets with egressIpAddrSetName
		libovsdbops.ObjectNameKey: string(name),
		libovsdbops.NetworkKey:    network,
	})
}

func getEgressIPLRPReRouteDbIDs(egressIPName, podNamespace, podName string, ipFamily egressIPFamilyValue, network, controller string) *libovsdbops.DbObjectIDs {
	return libovsdbops.NewDbObjectIDs(libovsdbops.LogicalRouterPolicyEgressIP, controller, map[libovsdbops.ExternalIDKey]string{
		libovsdbops.ObjectNameKey: fmt.Sprintf("%s%s%s/%s", egressIPName, dbIDEIPNamePodDivider, podNamespace, podName),
		libovsdbops.PriorityKey:   fmt.Sprintf("%d", types.EgressIPCatchAllReroutePriority),
		libovsdbops.IPFamilyKey:   string(ipFamily),
		libovsdbops.NetworkKey:    network,
	})
}

func getEIPLRPObjK8MetaData(externalIDs map[string]string) (string, string) {
	objMetaDataRaw := externalIDs[libovsdbops.ObjectNameKey.String()]
	if objMetaDataRaw == "" || !strings.Contains(objMetaDataRaw, "_") || !strings.Contains(objMetaDataRaw, "/") {
		return "", ""
	}
	objMetaDataSplit := strings.Split(objMetaDataRaw, "_")
	if len(objMetaDataSplit) != 2 {
		return "", ""
	}
	return objMetaDataSplit[0], objMetaDataSplit[1] // EgressIP name and "podNamespace/podName"
}

func getEgressIPLRPNoReRoutePodToJoinDbIDs(ipFamily egressIPFamilyValue, network, controller string) *libovsdbops.DbObjectIDs {
	return libovsdbops.NewDbObjectIDs(libovsdbops.LogicalRouterPolicyEgressIP, controller, map[libovsdbops.ExternalIDKey]string{
		libovsdbops.ObjectNameKey: string(NoReRoutePodToJoin),
		libovsdbops.PriorityKey:   fmt.Sprintf("%d", types.DefaultNoRereoutePriority),
		libovsdbops.IPFamilyKey:   string(ipFamily),
		libovsdbops.NetworkKey:    network,
	})
}

func getEgressIPLRPNoReRoutePodToPodDbIDs(ipFamily egressIPFamilyValue, network, controller string) *libovsdbops.DbObjectIDs {
	return libovsdbops.NewDbObjectIDs(libovsdbops.LogicalRouterPolicyEgressIP, controller, map[libovsdbops.ExternalIDKey]string{
		libovsdbops.ObjectNameKey: string(NoReRoutePodToPod),
		libovsdbops.PriorityKey:   fmt.Sprintf("%d", types.DefaultNoRereoutePriority),
		libovsdbops.IPFamilyKey:   string(ipFamily),
		libovsdbops.NetworkKey:    network,
	})
}

func getEgressIPLRPNoReRoutePodToNodeDbIDs(ipFamily egressIPFamilyValue, network, controller string) *libovsdbops.DbObjectIDs {
	return libovsdbops.NewDbObjectIDs(libovsdbops.LogicalRouterPolicyEgressIP, controller, map[libovsdbops.ExternalIDKey]string{
		libovsdbops.ObjectNameKey: string(NoReRoutePodToNode),
		libovsdbops.PriorityKey:   fmt.Sprintf("%d", types.DefaultNoRereoutePriority),
		libovsdbops.IPFamilyKey:   string(ipFamily),
		libovsdbops.NetworkKey:    network,
	})
}

func getEgressIPLRPNoReRouteDbIDs(priority int, uniqueName egressIPNoReroutePolicyName, ipFamily egressIPFamilyValue, network, controller string) *libovsdbops.DbObjectIDs {
	return libovsdbops.NewDbObjectIDs(libovsdbops.LogicalRouterPolicyEgressIP, controller, map[libovsdbops.ExternalIDKey]string{
		// egress ip creates global no-reroute policies at 102 priority
		libovsdbops.ObjectNameKey: string(uniqueName),
		libovsdbops.PriorityKey:   fmt.Sprintf("%d", priority),
		libovsdbops.IPFamilyKey:   string(ipFamily),
		libovsdbops.NetworkKey:    network,
	})
}

func getEgressIPQoSRuleDbIDs(ipFamily egressIPFamilyValue, network, controller string) *libovsdbops.DbObjectIDs {
	return libovsdbops.NewDbObjectIDs(libovsdbops.LogicalRouterPolicyEgressIP, controller, map[libovsdbops.ExternalIDKey]string{
		// egress ip creates reply traffic marker rule at 103 priority
		libovsdbops.ObjectNameKey: string(ReplyTrafficMark),
		libovsdbops.PriorityKey:   fmt.Sprintf("%d", types.EgressIPRerouteQoSRulePriority),
		libovsdbops.IPFamilyKey:   string(ipFamily),
		libovsdbops.NetworkKey:    network,
	})
}

func getEgressIPLRPSNATMarkDbIDs(eIPName, podNamespace, podName string, ipFamily egressIPFamilyValue, network, controller string) *libovsdbops.DbObjectIDs {
	return libovsdbops.NewDbObjectIDs(libovsdbops.LogicalRouterPolicyEgressIP, controller, map[libovsdbops.ExternalIDKey]string{
		libovsdbops.ObjectNameKey: fmt.Sprintf("%s_%s/%s", eIPName, podNamespace, podName),
		libovsdbops.PriorityKey:   fmt.Sprintf("%d", types.EgressIPCatchAllSNATMarkPriority),
		libovsdbops.IPFamilyKey:   string(ipFamily),
		libovsdbops.NetworkKey:    network,
	})
}

func getEgressIPNATDbIDs(eIPName, podNamespace, podName string, ipFamily egressIPFamilyValue, controller string) *libovsdbops.DbObjectIDs {
	return libovsdbops.NewDbObjectIDs(libovsdbops.NATEgressIP, controller, map[libovsdbops.ExternalIDKey]string{
		libovsdbops.ObjectNameKey: fmt.Sprintf("%s_%s/%s", eIPName, podNamespace, podName),
		libovsdbops.IPFamilyKey:   string(ipFamily),
	})
}

func getDeprecatedEgressIPClusterNodeIPsAddrSetDbIDs() *libovsdbops.DbObjectIDs {
	return libovsdbops.NewDbObjectIDs(libovsdbops.AddressSetEgressIP, types.DefaultNetworkControllerName,
		map[libovsdbops.ExternalIDKey]string{
			libovsdbops.ObjectNameKey: addresssetmanager.ClusterNodeIPsAddrSetName,
		})
}

func cleanupDeprecatedClusterNodeIPsAddressSet(nbClient libovsdbclient.Client) error {
	return libovsdbutil.DeleteAddrSetsWithoutMatchRef(getDeprecatedEgressIPClusterNodeIPsAddrSetDbIDs(), nbClient)
}

// EgressIPController configures OVN to support EgressIP
type EgressIPController struct {
	// libovsdb northbound client interface
	nbClient     libovsdbclient.Client
	kube         *kube.KubeOVN
	watchFactory *factory.WatchFactory
	// event recorder used to post events to k8s
	recorder record.EventRecorder
	// lock serializes per-network EgressIP bring-up and teardown against live
	// EgressIP/pod/namespace handlers (handlers take RLock; bring-up/teardown take Lock).
	lock sync.RWMutex
	// used as a locking mechanism to serialize egress IP processing on a per egress IP basis
	// the order of locking should always be lock (RLock), then egressIPCache, then
	// podAssignment, then nodeState
	egressIPCache *syncmap.SyncMap[bool]
	// networkMutexes is used for three reasons:
	// (1) to ensure safe handling of node ip address updates. VIP addresses are
	// dynamic and might move across nodes.
	// (2) used in ensureDefaultNoRerouteQoSRules function to ensure
	// creating QoS rules is thread safe since otherwise when two nodes are added
	// at the same time by two different threads we end up creating duplicate
	// QoS rules in database due to libovsdb cache race
	// (3) to update nextHop during layer2 topology upgrade
	networkMutexes sync.Map
	// podAssignment is a cache used for keeping track of which egressIP status
	// has been set up for each pod. The key is defined by getPodKey
	podAssignment *syncmap.SyncMap[*podAssignmentState]
	// trafficMatches maps EgressIP names to IPv4/IPv6 OVN destination and L4 match expressions
	// built from selected TrafficClasses, plus the staged CIDR-set identity.
	// Catch-all owners have no entry; empty selections match no traffic.
	trafficMatches sync.Map
	// trafficSelection reuses resolved owners while their informer objects are unchanged.
	trafficSelection egressiputil.PodTrafficSelectionCache
	// trafficConditions reports cluster-wide selection independently of applied OVN state.
	trafficConditions        controller.Reconciler
	cancelTrafficConditions  context.CancelFunc
	trafficConditionHandlers []trafficConditionHandler
	// Only the traffic-condition worker accesses previously reported protocol warnings.
	trafficProtocolWarnings map[string]sets.Set[egressiputil.UnsupportedProtocol]
	// logicalPortCache allows access to pod IPs for all networks
	logicalPortCache *PortCache
	// nodeState tracks every observed node. Locality is derived from nodeName;
	// the keyed locks serialize node events with EgressIP programming.
	nodeState *syncmap.SyncMap[struct{}]
	// networkManager used for getting network information for UDNs
	networkManager          networkmanager.Interface
	nadReconciler           networkmanager.NADReconciler
	nadReconcilerID         uint64
	nadReconcilerRegistered bool
	// networkReconciler handles network bring-up and destination-set cleanup.
	networkReconciler controller.Reconciler
	// retryEgressIPPods allows requeuing egressIP pod processing on NAD changes
	retryEgressIPPods *ovnretry.RetryFramework
	// An address set factory that creates address sets
	addressSetFactory addressset.AddressSetFactory
	// Shared address set manager that owns cluster-wide node IP address sets.
	addressSetManager *addresssetmanager.AddressSetManager
	// nodeName is the node managed by this controller.
	nodeName string
	v4       bool
	v6       bool
	// controllerName is the name of the controller. For backward compatibility reasons, this is the default network controller name.
	controllerName string
	// registeredNetworks tracks per-network EgressIP bring-up state (pending or synced).
	// Live handlers may program a network only when it is synced. Missing means the
	// network was never enqueued or was unregistered (e.g. UDN deleted).
	registeredNetworks sync.Map
}

// networkSyncState is the EgressIP bring-up state for a network.
type networkSyncState string

const (
	// networkPending: enqueued for bring-up; stale sync not finished yet.
	networkPending networkSyncState = "pending"
	// networkSynced: stale sync finished; live handlers may program the network.
	networkSynced networkSyncState = "synced"
	// The global sweep has its own queue key so retries cannot block network readiness.
	egressIPDestinationSetCleanupKey = ""
)

func NewEIPController(
	nbClient libovsdbclient.Client,
	kube *kube.KubeOVN,
	watchFactory *factory.WatchFactory,
	recorder record.EventRecorder,
	portCache *PortCache,
	networkmanager networkmanager.Interface,
	addressSetFactor addressset.AddressSetFactory,
	addressSetManager *addresssetmanager.AddressSetManager,
	v4 bool,
	v6 bool,
	nodeName string,
	controllerName string,
) *EgressIPController {
	e := &EgressIPController{
		nbClient:          nbClient,
		kube:              kube,
		watchFactory:      watchFactory,
		recorder:          recorder,
		egressIPCache:     syncmap.NewSyncMap[bool](),
		podAssignment:     syncmap.NewSyncMap[*podAssignmentState](),
		logicalPortCache:  portCache,
		nodeState:         syncmap.NewSyncMap[struct{}](),
		controllerName:    controllerName,
		networkManager:    networkmanager,
		addressSetFactory: addressSetFactor,
		addressSetManager: addressSetManager,
		nodeName:          nodeName,
		v4:                v4,
		v6:                v6,
	}
	e.trafficProtocolWarnings = map[string]sets.Set[egressiputil.UnsupportedProtocol]{}
	nadReconcilerConfig := &controller.ReconcilerConfig{
		RateLimiter: workqueue.DefaultTypedControllerRateLimiter[string](),
		Reconcile: func(_ context.Context, key string) error {
			return e.syncNAD(key)
		},
		Threadiness: 1,
		MaxAttempts: controller.InfiniteAttempts,
	}
	e.nadReconciler = controller.NewReconciler(
		controllerName+"-egressip-nad",
		nadReconcilerConfig,
	)
	networkReconcilerConfig := &controller.ReconcilerConfig{
		RateLimiter: workqueue.DefaultTypedControllerRateLimiter[string](),
		Reconcile: func(_ context.Context, networkName string) error {
			if networkName == egressIPDestinationSetCleanupKey {
				e.lock.Lock()
				defer e.lock.Unlock()
				return e.pruneEgressTraffic("")
			}
			return e.SyncNetworkReady(networkName)
		},
		Threadiness: 1,
		MaxAttempts: controller.InfiniteAttempts,
	}
	e.networkReconciler = controller.NewReconciler(
		controllerName+"-egressip-network",
		networkReconcilerConfig,
	)
	return e
}

// getNetworkMutex returns the mutex for a specific network, creating it if necessary.
// This enables per-network locking for concurrent reconciliation of different networks.
func (e *EgressIPController) getNetworkMutex(networkName string) *sync.Mutex {
	// Try to load existing mutex
	if mu, ok := e.networkMutexes.Load(networkName); ok {
		return mu.(*sync.Mutex)
	}

	// Create new mutex
	newMu := &sync.Mutex{}
	actual, _ := e.networkMutexes.LoadOrStore(networkName, newMu)
	return actual.(*sync.Mutex)
}

// lockNetwork acquires the mutex for a specific network.
func (e *EgressIPController) lockNetwork(networkName string) {
	mu := e.getNetworkMutex(networkName)
	mu.Lock()
}

// unlockNetwork releases the mutex for a specific network.
func (e *EgressIPController) unlockNetwork(networkName string) {
	mu := e.getNetworkMutex(networkName)
	mu.Unlock()
}

// main reconcile functions begin here

// reconcileEgressIP applies owner changes and requeues pods to reconsider selective peers.
func (e *EgressIPController) reconcileEgressIP(old, new *egressipv1.EgressIP) error {
	err := e.reconcileEgressIPAssignments(old, new)
	// Reconcile the affected pods to reconsider competing selective owners:
	// their eligibility may have changed without an event for their EgressIP objects.
	if selectiveEgressIPSelectionChanged(old, new) {
		return utilerrors.Join(err, e.enqueueSelectiveEgressIPPods(old, new))
	}
	return err
}

// reconcileEgressIPAssignments reconciles the database configuration
// setup in nbdb based on the received egressIP objects
// CASE 1: if old != nil && new == nil {delete event, we do a full teardown for all statuses}
// CASE 2: if old == nil && new != nil {add event, we do a full setup for all statuses}
// CASE 3: if old != nil && new != nil {update event,
//
//	  CASE 3.0: Resolve traffic matches. If TrafficSelector changed, rebuild all assignments
//	            and return. Otherwise, continue with the incremental cases below.
//	  CASE 3.1: we calculate based on difference between old and new statuses
//	            which ones need teardown and which ones need setup
//	            this ensures there is no disruption for things that did not change
//	  CASE 3.2: Only Namespace selectors on Spec changed
//	  CASE 3.3: Only Pod Selectors on Spec changed
//	  CASE 3.4: Both Namespace && Pod Selectors on Spec changed
//	}
//
// NOTE: `Spec.EgressIPs" updates for EIP object are not processed here, that is the job of cluster manager
//
//	We only care about `Spec.NamespaceSelector`, `Spec.PodSelector`, `Spec.TrafficSelector` and `Status` fields
func (e *EgressIPController) reconcileEgressIPAssignments(old, new *egressipv1.EgressIP) error {
	e.lock.RLock()
	defer e.lock.RUnlock()

	var egressIPName string
	if old != nil {
		egressIPName = old.Name
	} else {
		egressIPName = new.Name
	}
	e.egressIPCache.LockKey(egressIPName)
	defer e.egressIPCache.UnlockKey(egressIPName)

	// CASE 1: EIP object deletion, we need to teardown database configuration for all the statuses
	if old != nil && new == nil {
		if isSelectiveEgressIP(old) {
			if err := e.withdrawEgressIPAssignments(old); err != nil {
				return err
			}
		} else if len(old.Status.Items) > 0 {
			if err := e.deleteEgressIPAssignments(old, old.Status.Items); err != nil {
				return err
			}
		}
		if err := e.deleteEgressTraffic(old.Name); err != nil {
			return err
		}
	}
	var mark util.EgressIPMark
	if new != nil {
		mark = getEgressIPPktMark(new.Name, new.Annotations)
	}

	// CASE 2: EIP object addition, we need to setup database configuration for all the statuses
	if old == nil && new != nil {
		if err := e.stageEgressTraffic(new); err != nil {
			return err
		}
		addStatus := new.Status.Items
		if len(addStatus) > 0 {
			if err := e.addEgressIPAssignments(new, addStatus, mark); err != nil {
				return err
			}
		}
	}
	// CASE 3: EIP object update
	var errs []error
	if old != nil && new != nil {
		// CASE 3.0: Check changed selective workload selectors and ensure traffic matches.
		if isSelectiveEgressIP(new) && !apiequality.Semantic.DeepEqual(old.Spec.PodSelector, new.Spec.PodSelector) {
			if _, err := metav1.LabelSelectorAsSelector(&new.Spec.PodSelector); err != nil {
				// An invalid selector can no longer select any of this owner's pods.
				return utilerrors.Join(fmt.Errorf("invalid new podSelector: %w", err), e.withdrawEgressIPAssignments(old))
			}
		}
		// Ensure matches on update retries too, in case initial resolution failed.
		if err := e.stageEgressTraffic(new); err != nil {
			return utilerrors.Join(err, e.withdrawObsoleteEgressIPAssignments(new))
		}
		// Rebuild also applies any concurrent status or workload-selector changes.
		if !apiequality.Semantic.DeepEqual(old.Spec.TrafficSelector, new.Spec.TrafficSelector) {
			return e.rebuildEgressIPAssignments(new)
		}
		oldEIP := old
		newEIP := new
		// CASE 3.1: we need to see which statuses
		//        1) need teardown
		//        2) need setup
		//        3) need no-op
		if !reflect.DeepEqual(oldEIP.Status.Items, newEIP.Status.Items) {
			statusToRemove := make(map[string]egressipv1.EgressIPStatusItem, 0)
			statusToKeep := make(map[string]egressipv1.EgressIPStatusItem, 0)
			for _, status := range oldEIP.Status.Items {
				statusToRemove[status.EgressIP] = status
			}
			for _, status := range newEIP.Status.Items {
				statusToKeep[status.EgressIP] = status
			}
			// only delete items that were in the oldSpec but cannot be found in the newSpec
			statusToDelete := make([]egressipv1.EgressIPStatusItem, 0)
			for eIP, oldStatus := range statusToRemove {
				if newStatus, ok := statusToKeep[eIP]; ok && newStatus.Node == oldStatus.Node {
					continue
				}
				statusToDelete = append(statusToDelete, oldStatus)
			}
			if len(statusToDelete) > 0 {
				if err := e.deleteEgressIPAssignments(old, statusToDelete); err != nil {
					return err
				}
			}
			// only add items that were NOT in the oldSpec but can be found in the newSpec
			statusToAdd := make([]egressipv1.EgressIPStatusItem, 0)
			for eIP, newStatus := range statusToKeep {
				if oldStatus, ok := statusToRemove[eIP]; ok && oldStatus.Node == newStatus.Node {
					continue
				}
				statusToAdd = append(statusToAdd, newStatus)
			}
			if len(statusToAdd) > 0 {
				if isSelectiveEgressIP(new) {
					// A concurrent class edit or pod IP change can require reprogramming retained statuses.
					statusToAdd = new.Status.Items
				}
				if err := e.addEgressIPAssignments(new, statusToAdd, mark); err != nil {
					return err
				}
			}
		}

		oldNamespaceSelector, err := metav1.LabelSelectorAsSelector(&oldEIP.Spec.NamespaceSelector)
		if err != nil {
			return fmt.Errorf("invalid old namespaceSelector, err: %v", err)
		}
		newNamespaceSelector, err := metav1.LabelSelectorAsSelector(&newEIP.Spec.NamespaceSelector)
		if err != nil {
			return fmt.Errorf("invalid new namespaceSelector, err: %v", err)
		}
		oldPodSelector, err := metav1.LabelSelectorAsSelector(&oldEIP.Spec.PodSelector)
		if err != nil {
			return fmt.Errorf("invalid old podSelector, err: %v", err)
		}
		newPodSelector, err := metav1.LabelSelectorAsSelector(&newEIP.Spec.PodSelector)
		if err != nil {
			return fmt.Errorf("invalid new podSelector, err: %v", err)
		}
		selectionMemo := egressiputil.NewPodTrafficSelectionScan()
		// CASE 3.2: Only Namespace selectors on Spec changed
		// Only the namespace selector changed: remove the setup for all pods
		// matching the old and not matching the new, and add setup for the pod
		// matching the new and which didn't match the old.
		if !reflect.DeepEqual(newNamespaceSelector, oldNamespaceSelector) && reflect.DeepEqual(newPodSelector, oldPodSelector) {
			namespaces, err := e.watchFactory.GetNamespaces()
			if err != nil {
				return err
			}
			for _, namespace := range namespaces {
				namespaceLabels := labels.Set(namespace.Labels)
				if !newNamespaceSelector.Matches(namespaceLabels) && oldNamespaceSelector.Matches(namespaceLabels) {
					if cleanupErr := e.deleteNamespaceEgressIPAssignment(oldEIP.Name, namespace, oldEIP.Spec.PodSelector, true); cleanupErr != nil {
						errs = append(errs, fmt.Errorf("failed to delete namespace %s egress IP config: %w", namespace.Name, cleanupErr))
					}
				}
				if newNamespaceSelector.Matches(namespaceLabels) && !oldNamespaceSelector.Matches(namespaceLabels) {
					ni, err := e.networkManager.GetActiveNetworkForNamespace(namespace.Name)
					if err != nil {
						if util.IsInvalidPrimaryNetworkError(err) || apierrors.IsNotFound(err) {
							// InvalidPrimaryNetworkError: NAD reconciler will replay.
							// NotFound: listed namespace concurrently removed, namespace/pod handlers will catch up.
							continue
						}
						return fmt.Errorf("failed to get active network for namespace %s: %w", namespace.Name, err)
					}
					if ni == nil {
						// our node does not have this network
						continue
					}
					if err := e.addNamespaceEgressIPAssignments(ni, newEIP, newEIP.Status.Items, mark, namespace, selectionMemo); err != nil {
						errs = append(errs, fmt.Errorf("network %s: failed to add namespace %s egress IP config: %v", ni.GetNetworkName(), namespace.Name, err))
					}
				}
			}
			// CASE 3.3: Only Pod Selectors on Spec changed
			// Only the pod selector changed: remove the setup for all pods
			// matching the old and not matching the new, and add setup for the pod
			// matching the new and which didn't match the old.
		} else if reflect.DeepEqual(newNamespaceSelector, oldNamespaceSelector) && !reflect.DeepEqual(newPodSelector, oldPodSelector) {
			namespaces, err := e.watchFactory.GetNamespacesBySelector(newEIP.Spec.NamespaceSelector)
			if err != nil {
				return err
			}
			for _, namespace := range namespaces {
				pods, err := e.watchFactory.GetPods(namespace.Name)
				if err != nil {
					return err
				}
				for _, pod := range pods {
					podLabels := labels.Set(pod.Labels)
					if !newPodSelector.Matches(podLabels) && oldPodSelector.Matches(podLabels) {
						if cleanupErr := e.deletePodEgressIPAssignmentsUsingCache(oldEIP.Name, pod, true); cleanupErr != nil {
							errs = append(errs, fmt.Errorf("failed to delete pod %s/%s egress IP config: %w", pod.Namespace, pod.Name, cleanupErr))
						}
					}
					if newPodSelector.Matches(podLabels) && !oldPodSelector.Matches(podLabels) {
						ni, err := e.networkManager.GetActiveNetworkForNamespace(namespace.Name)
						if err != nil {
							if util.IsInvalidPrimaryNetworkError(err) || apierrors.IsNotFound(err) {
								// InvalidPrimaryNetworkError: NAD reconciler will replay.
								// NotFound: listed namespace concurrently removed, namespace/pod handlers will catch up.
								continue
							}
							return fmt.Errorf("failed to get active network for namespace %s: %w", namespace.Name, err)
						}
						if ni == nil {
							// our node does not have this network
							continue
						}
						if err := e.addPodEgressIPAssignmentsWithLock(ni, newEIP, newEIP.Status.Items, mark, pod, selectionMemo); err != nil {
							errs = append(errs, fmt.Errorf("network %s: failed to add pod %s/%s egress IP config: %v", ni.GetNetworkName(), pod.Namespace, pod.Name, err))
						}
					}
				}
			}
			// CASE 3.4: Both Namespace && Pod Selectors on Spec changed
			// Both selectors changed: remove the setup for pods matching the
			// old ones and not matching the new ones, and add setup for all
			// matching the new ones but which didn't match the old ones.
		} else if !reflect.DeepEqual(newNamespaceSelector, oldNamespaceSelector) && !reflect.DeepEqual(newPodSelector, oldPodSelector) {
			namespaces, err := e.watchFactory.GetNamespaces()
			if err != nil {
				return err
			}
			for _, namespace := range namespaces {
				namespaceLabels := labels.Set(namespace.Labels)
				// If the namespace does not match anymore then there's no
				// reason to look at the pod selector.
				if !newNamespaceSelector.Matches(namespaceLabels) && oldNamespaceSelector.Matches(namespaceLabels) {
					if cleanupErr := e.deleteNamespaceEgressIPAssignment(oldEIP.Name, namespace, oldEIP.Spec.PodSelector, true); cleanupErr != nil {
						errs = append(errs, fmt.Errorf("failed to delete namespace %s egress IP config: %w", namespace.Name, cleanupErr))
					}
					continue
				}

				podsToAdd := []*corev1.Pod{}
				// If the namespace starts matching, look at the pods selector
				// and pods in that namespace and perform the setup for the pods
				// which match the new pod selector or if the podSelector is empty
				// then just perform the setup.
				if newNamespaceSelector.Matches(namespaceLabels) && !oldNamespaceSelector.Matches(namespaceLabels) {
					pods, err := e.watchFactory.GetPods(namespace.Name)
					if err != nil {
						return err
					}
					for _, pod := range pods {
						podLabels := labels.Set(pod.Labels)
						if newPodSelector.Matches(podLabels) {
							podsToAdd = append(podsToAdd, pod)
						}
					}
				}
				// If the namespace continues to match, look at the pods
				// selector and pods in that namespace.
				if newNamespaceSelector.Matches(namespaceLabels) && oldNamespaceSelector.Matches(namespaceLabels) {
					pods, err := e.watchFactory.GetPods(namespace.Name)
					if err != nil {
						return err
					}
					for _, pod := range pods {
						podLabels := labels.Set(pod.Labels)
						if !newPodSelector.Matches(podLabels) && oldPodSelector.Matches(podLabels) {
							if cleanupErr := e.deletePodEgressIPAssignmentsUsingCache(oldEIP.Name, pod, true); cleanupErr != nil {
								errs = append(errs, fmt.Errorf("failed to delete pod %s/%s egress IP config: %w", pod.Namespace, pod.Name, cleanupErr))
							}
						}
						if newPodSelector.Matches(podLabels) && !oldPodSelector.Matches(podLabels) {
							podsToAdd = append(podsToAdd, pod)
						}
					}
				}
				if len(podsToAdd) == 0 {
					continue
				}
				ni, err := e.networkManager.GetActiveNetworkForNamespace(namespace.Name)
				if err != nil {
					if util.IsInvalidPrimaryNetworkError(err) || apierrors.IsNotFound(err) {
						// InvalidPrimaryNetworkError: NAD reconciler will replay.
						// NotFound: listed namespace concurrently removed, namespace/pod handlers will catch up.
						continue
					}
					return fmt.Errorf("failed to get active network for namespace %s: %w", namespace.Name, err)
				}
				if ni == nil {
					// our node does not have this network
					continue
				}
				for _, pod := range podsToAdd {
					if err := e.addPodEgressIPAssignmentsWithLock(ni, newEIP, newEIP.Status.Items, mark, pod, selectionMemo); err != nil {
						errs = append(errs, fmt.Errorf("network %s: failed to add pod %s/%s egress IP config: %v", ni.GetNetworkName(), pod.Namespace, pod.Name, err))
					}
				}
			}
		}
	}
	if isSelectiveEgressIP(new) && config.OVNKubernetesFeature.EnableTrafficClass {
		// Old destination sets can be cleaned up after programming the assignment.
		errs = append(errs, e.pruneEgressTraffic(new.Name))
	}
	return utilerrors.Join(errs...)
}

// reconcileEgressIPNamespace reconciles the database configuration setup in nbdb
// based on received namespace objects.
// NOTE: we only care about namespace label updates
// Event handlers supply at least one non-nil namespace.
func (e *EgressIPController) reconcileEgressIPNamespace(old, new *corev1.Namespace) error {
	err := e.reconcileEgressIPNamespaceAssignments(old, new)
	// Namespace label changes can change which selective owners compete for each pod.
	// Requeue the pods to recompute selection across all owners.
	if config.OVNKubernetesFeature.EnableTrafficClass && (old == nil || new == nil || !labels.Equals(old.Labels, new.Labels)) {
		eips, listErr := e.watchFactory.GetEgressIPs()
		if listErr != nil {
			return utilerrors.Join(err, listErr)
		}
		if !slices.ContainsFunc(eips, isSelectiveEgressIP) {
			return err
		}
		namespace := old
		if new != nil {
			namespace = new
		}
		return utilerrors.Join(err, e.addEgressIPPodRetriesForNamespace(namespace.Name, "namespace selection change"))
	}
	return err
}

func (e *EgressIPController) reconcileEgressIPNamespaceAssignments(old, new *corev1.Namespace) error {
	e.lock.RLock()
	defer e.lock.RUnlock()

	// Same as for reconcileEgressIP: labels play nicely with empty object, not
	// nil ones.
	var namespaceName string
	oldNamespace, newNamespace := &corev1.Namespace{}, &corev1.Namespace{}
	if old != nil {
		oldNamespace = old
		namespaceName = old.Name
	}
	if new != nil {
		newNamespace = new
		namespaceName = new.Name
	}

	// If the labels have not changed, then there's no change that we care
	// about: return.
	oldLabels := labels.Set(oldNamespace.Labels)
	newLabels := labels.Set(newNamespace.Labels)
	if reflect.DeepEqual(newLabels.AsSelector(), oldLabels.AsSelector()) {
		return nil
	}

	// Iterate all EgressIPs and check if this namespace start/stops matching
	// any and add/remove the setup accordingly. Namespaces can match multiple
	// EgressIP objects (ex: users can chose to have one EgressIP object match
	// all "blue" pods in namespace A, and a second EgressIP object match all
	// "red" pods in namespace A), so continue iterating all EgressIP objects
	// before finishing.
	egressIPs, err := e.watchFactory.GetEgressIPs()
	if err != nil {
		return err
	}
	var errs []error
	selectionMemo := egressiputil.NewPodTrafficSelectionScan()
	for _, egressIP := range egressIPs {
		if err := e.egressIPCache.DoWithLock(egressIP.Name, func(key string) error {
			// get latest egressIP object after we get cache lock to serialize egress ip operations
			// between egressIP handler and EgressIPPod handler
			eIP, err := e.watchFactory.GetEgressIP(key)
			if err != nil {
				if apierrors.IsNotFound(err) {
					// we assume egress IP handler will remove egress IP from affected namespace
					return nil
				}
				return err
			}
			namespaceSelector, err := metav1.LabelSelectorAsSelector(&eIP.Spec.NamespaceSelector)
			if err != nil {
				return err
			}
			if namespaceSelector.Matches(oldLabels) && !namespaceSelector.Matches(newLabels) {
				if cleanupErr := e.deleteNamespaceEgressIPAssignment(eIP.Name, oldNamespace, eIP.Spec.PodSelector, new != nil); cleanupErr != nil {
					return fmt.Errorf("failed to delete namespace %q for egress IP %q: %w",
						namespaceName, eIP.Name, cleanupErr)
				}
			}
			if !namespaceSelector.Matches(oldLabels) && namespaceSelector.Matches(newLabels) {
				mark := getEgressIPPktMark(eIP.Name, eIP.Annotations)
				ni, err := e.networkManager.GetActiveNetworkForNamespace(namespaceName)
				if err != nil {
					if util.IsInvalidPrimaryNetworkError(err) || apierrors.IsNotFound(err) {
						// InvalidPrimaryNetworkError: NAD reconciler will replay.
						// NotFound: listed namespace concurrently removed, namespace/pod handlers will catch up.
						return nil
					}
					return fmt.Errorf("failed to get active network for namespace %s: %w", namespaceName, err)
				}
				if ni == nil {
					// our node does not have this network
					return nil
				}
				if err := e.addNamespaceEgressIPAssignments(ni, eIP, eIP.Status.Items, mark, newNamespace, selectionMemo); err != nil {
					return fmt.Errorf("network %s: failed to add namespace %q for egress IP %q: %w",
						ni.GetNetworkName(), namespaceName, eIP.Name, err)
				}
			}

			return nil

		}); err != nil {
			errs = append(errs, err)
		}
	}
	return utilerrors.Join(errs...)
}

// reconcileEgressIPPod reconciles the database configuration setup in nbdb
// based on received pod objects.
// NOTE: we only care about pod label updates
func (e *EgressIPController) reconcileEgressIPPod(old, new *corev1.Pod) (err error) {
	e.lock.RLock()
	defer e.lock.RUnlock()

	oldPod, newPod := &corev1.Pod{}, &corev1.Pod{}
	if old != nil {
		oldPod = old
	}
	if new != nil {
		newPod = new
	}

	newPodLabels := labels.Set(newPod.Labels)
	oldPodLabels := labels.Set(oldPod.Labels)
	var selectionMemo egressiputil.PodTrafficSelectionMemo

	// Iterate all EgressIPs and check if this pod start/stops matching any and
	// add/remove the setup accordingly. Pods should not match multiple catch-all EgressIP
	// objects: that is considered a user error and is undefined. However, in
	// such events iterate all EgressIPs and clean up as much as possible. By
	// iterating all EgressIPs we also cover the case where a pod has its labels
	// changed from matching one EgressIP to another, ex: EgressIP1 matching
	// "blue pods" and EgressIP2 matching "red pods". If a pod with a red label
	// gets changed to a blue label: we need add and remove the set up for both
	// EgressIP obejcts - since we can't be sure of which EgressIP object we
	// process first, always iterate all.
	egressIPs, err := e.watchFactory.GetEgressIPs()
	if err != nil {
		return err
	}
	var errs []error
	for _, egressIP := range egressIPs {
		if err := e.egressIPCache.DoWithLock(egressIP.Name, func(key string) error {
			// get latest egressIP object after we get cache lock to serialize egress ip operations
			// between egressIP handler and EgressIPNamespace handler
			eIP, err := e.watchFactory.GetEgressIP(key)
			if err != nil {
				if apierrors.IsNotFound(err) {
					// we assume egress IP handler will remove egress IP from affected pod
					return nil
				}
				return err
			}
			if new == nil {
				if cleanupErr := e.deletePodEgressIPAssignmentsUsingCache(eIP.Name, oldPod, false); cleanupErr != nil {
					return fmt.Errorf("failed to delete pod %s/%s for egress IP %q using cached assignment: %w",
						oldPod.Namespace, oldPod.Name, eIP.Name, cleanupErr)
				}
				return nil
			}

			namespace := &corev1.Namespace{}
			if old != nil {
				namespace, err = e.watchFactory.GetNamespace(oldPod.Namespace)
				if err != nil {
					return err
				}
			}

			if new != nil {
				namespace, err = e.watchFactory.GetNamespace(newPod.Namespace)
				if err != nil {
					return err
				}
			}

			// If the namespace the pod belongs to does not have any labels, just return
			// it can't match any EgressIP object
			namespaceLabels := labels.Set(namespace.Labels)
			if namespaceLabels.AsSelector().Empty() {
				return nil
			}

			namespaceSelector, err := metav1.LabelSelectorAsSelector(&eIP.Spec.NamespaceSelector)
			if err != nil {
				if isSelectiveEgressIP(eIP) {
					return utilerrors.Join(err, e.deletePodEgressIPAssignmentsUsingCache(eIP.Name, newPod, true))
				}
				return err
			}
			if namespaceSelector.Matches(namespaceLabels) {
				// If the namespace the pod belongs to matches this object then
				// check if there's a podSelector defined on the EgressIP
				// object. If there is one: the user intends the EgressIP object to
				// match only a subset of pods in the namespace, and we'll have to
				// check that. If there is no podSelector: the user intends it to
				// match all pods in the namespace.
				podSelector, err := metav1.LabelSelectorAsSelector(&eIP.Spec.PodSelector)
				if err != nil {
					if isSelectiveEgressIP(eIP) {
						return utilerrors.Join(err, e.deletePodEgressIPAssignmentsUsingCache(eIP.Name, newPod, true))
					}
					return err
				}
				oldMatches, newMatches := false, false
				deletePath := false
				if !podSelector.Empty() {
					// Use "new" and "old" instead of "newPod" and "oldPod" to determine whether
					// pods was created or is being deleted.
					newMatches = new != nil && podSelector.Matches(newPodLabels)
					oldMatches = old != nil && podSelector.Matches(oldPodLabels)
					// If the podSelector doesn't match the pod, then continue
					// because this EgressIP intends to match other pods in that
					// namespace and not this one. Other EgressIP objects might
					// match the pod though so we need to check that.
					if !newMatches && !oldMatches {
						return nil
					}
					// Check if the pod stopped matching.
					deletePath = !newMatches && oldMatches
				}
				if deletePath {
					if cleanupErr := e.deletePodEgressIPAssignmentsUsingCache(eIP.Name, oldPod, true); cleanupErr != nil {
						return fmt.Errorf("failed to delete pod %s/%s for egress IP %q using cached assignment: %w",
							oldPod.Namespace, oldPod.Name, eIP.Name, cleanupErr)
					}
					return nil
				}

				ni, err := e.networkManager.GetActiveNetworkForNamespace(namespace.Name)
				if err != nil && !util.IsInvalidPrimaryNetworkError(err) {
					return fmt.Errorf("failed to get active network for namespace %s: %w", namespace.Name, err)
				}
				if ni == nil {
					return nil
				}
				mark := getEgressIPPktMark(eIP.Name, eIP.Annotations)
				if !podSelector.Empty() {
					// If the pod starts matching the podSelector or continues to
					// match: add the pod. The reason as to why we need to continue
					// adding it if it continues to match, as opposed to once when
					// it started matching, is because the pod might not have pod
					// IPs assigned at that point and we need to continue trying the
					// pod setup for every pod update as to make sure we process the
					// pod IP assignment.
					if err := e.addPodEgressIPAssignmentsWithLock(ni, eIP, eIP.Status.Items, mark, newPod, &selectionMemo); err != nil {
						return fmt.Errorf("network %s: failed to add pod %s/%s for egress IP %q: %w",
							ni.GetNetworkName(), newPod.Namespace, newPod.Name, eIP.Name, err)
					}
					return nil
				}
				// For all else, perform a setup for the pod
				if err := e.addPodEgressIPAssignmentsWithLock(ni, eIP, eIP.Status.Items, mark, newPod, &selectionMemo); err != nil {
					return fmt.Errorf("network %s: failed to add pod %s/%s for egress IP %q: %w",
						ni.GetNetworkName(), newPod.Namespace, newPod.Name, eIP.Name, err)
				}
			}

			return nil
		}); err != nil {
			errs = append(errs, err)
		}
	}
	return utilerrors.Join(errs...)
}

// main reconcile functions end here and local node controller functions begin

func (e *EgressIPController) addEgressIPAssignments(owner *egressipv1.EgressIP, statusAssignments []egressipv1.EgressIPStatusItem, mark util.EgressIPMark) error {
	namespaces, err := e.watchFactory.GetNamespacesBySelector(owner.Spec.NamespaceSelector)
	if err != nil {
		return err
	}
	var errs []error
	selectionMemo := egressiputil.NewPodTrafficSelectionScan()
	for _, namespace := range namespaces {
		ni, err := e.networkManager.GetActiveNetworkForNamespace(namespace.Name)
		if err != nil {
			if util.IsInvalidPrimaryNetworkError(err) || apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to get active network for namespace %s: %v", namespace.Name, err)
		}
		if ni == nil {
			continue
		}
		if err := e.addNamespaceEgressIPAssignments(ni, owner, statusAssignments, mark, namespace, selectionMemo); err != nil {
			errs = append(errs, err)
		}
	}
	return utilerrors.Join(errs...)
}

func (e *EgressIPController) addNamespaceEgressIPAssignments(ni util.NetInfo, owner *egressipv1.EgressIP, statusAssignments []egressipv1.EgressIPStatusItem, mark util.EgressIPMark,
	namespace *corev1.Namespace, selectionMemo *egressiputil.PodTrafficSelectionMemo) error {
	podSelector := owner.Spec.PodSelector
	var pods []*corev1.Pod
	var err error
	selector, err := metav1.LabelSelectorAsSelector(&podSelector)
	if err != nil {
		return err
	}
	if !selector.Empty() {
		pods, err = e.watchFactory.GetPodsBySelector(namespace.Name, podSelector)
		if err != nil {
			return err
		}
	} else {
		pods, err = e.watchFactory.GetPods(namespace.Name)
		if err != nil {
			return err
		}
	}
	var errs []error
	for _, pod := range pods {
		if err := e.addPodEgressIPAssignmentsWithLock(ni, owner, statusAssignments, mark, pod, selectionMemo); err != nil {
			errs = append(errs, err)
		}
	}
	return utilerrors.Join(errs...)
}

func (e *EgressIPController) addPodEgressIPAssignmentsWithLock(ni util.NetInfo, owner *egressipv1.EgressIP, statusAssignments []egressipv1.EgressIPStatusItem,
	mark util.EgressIPMark, pod *corev1.Pod, selectionMemo *egressiputil.PodTrafficSelectionMemo) error {
	// Gate live programming until SyncNetworkReady has finished stale sync for
	// this network (same sequencing as the former bulk syncEgressIPs barrier).
	// Return an error so the retry framework requeues until the network is registered.
	if !e.IsNetworkRegistered(ni.GetNetworkName()) {
		return fmt.Errorf("network %s is not ready for EgressIP programming", ni.GetNetworkName())
	}

	e.podAssignment.LockKey(getPodKey(pod))
	defer e.podAssignment.UnlockKey(getPodKey(pod))
	e.deletePreviousNetworkPodEgressIPAssignments(ni, owner.Name, statusAssignments, pod, false)
	return e.addPodEgressIPAssignments(ni, owner, statusAssignments, mark, pod, false, selectionMemo)
}

// addPodEgressIPAssignments tracks the setup made for each egress IP matching
// pod w.r.t to each status. This is mainly done to avoid a lot of duplicated
// work on ovnkube-controller restarts when all egress IP handlers will most likely
// match and perform the setup for the same pod and status multiple times over.
// requires holding the podAssignmentMutex lock
// Staged traffic also requires the owner's lock through the OVN transaction.
func (e *EgressIPController) addPodEgressIPAssignments(ni util.NetInfo, owner *egressipv1.EgressIP, statusAssignments []egressipv1.EgressIPStatusItem,
	mark util.EgressIPMark, pod *corev1.Pod, promotingStandby bool, selectionMemo *egressiputil.PodTrafficSelectionMemo) error {
	name := owner.Name
	podKey := getPodKey(pod)
	// Ignore completed pods, host networked pods, pods not scheduled
	if !util.PodNeedsSNAT(pod) {
		klog.Infof("Pod %s is not in desired state, skipping egress ip assignment", podKey)
		return nil
	}
	// If statusAssignments is empty just return, not doing this will delete the
	// external GW set up, even though there might be no egress IP set up to
	// perform.
	if len(statusAssignments) == 0 {
		if state, exists := e.podAssignment.Load(podKey); exists {
			return e.deleteWithdrawnSelectivePodIPs(state, name, state.activeEgressIPs[name])
		}
		return nil
	}
	var traffic egressTrafficMatches
	if !promotingStandby {
		var err error
		traffic, err = e.egressTrafficMatchesFor(owner)
		if err != nil {
			return err
		}
	}
	selected, err := e.updatePodEgressIPSelection(name, pod, traffic, selectionMemo)
	if err != nil {
		return err
	}
	if !selected {
		return nil
	}
	var remainingAssignments, staleAssignments, reprogramAssignments []egressipv1.EgressIPStatusItem
	nadKey, err := e.getPodNADKeyForNetwork(ni, pod)
	if err != nil {
		return err
	}
	podIPNets, err := e.getPodIPs(ni, pod, nadKey)
	if err != nil {
		return fmt.Errorf("failed to get pod %s/%s IPs: %v", pod.Namespace, pod.Name, err)
	}
	if len(podIPNets) == 0 {
		return fmt.Errorf("failed to get pod ips for pod %s on network %s with NAD key %s", podKey, ni.GetNetworkName(), nadKey)
	}
	podIPs := make([]net.IP, 0, len(podIPNets))
	for _, ipNet := range podIPNets {
		podIPs = append(podIPs, ipNet.IP)
	}
	podState, exists := e.podAssignment.Load(podKey)
	var podAssignment *podEgressIPAssignment
	if !exists {
		remainingAssignments = statusAssignments
		podAssignment = &podEgressIPAssignment{
			egressStatuses: egressStatuses{make(map[egressipv1.EgressIPStatusItem]string)},
			podIPs:         podIPs,
			network:        ni,
			traffic:        traffic,
		}
		podState = &podAssignmentState{
			activeEgressIPs:      map[string]*podEgressIPAssignment{name: podAssignment},
			standbyEgressIPNames: sets.New[string](),
		}
	} else {
		podAssignment = podState.activeEgressIPs[name]
		if podAssignment == nil {
			podAssignment = &podEgressIPAssignment{
				egressStatuses: egressStatuses{make(map[egressipv1.EgressIPStatusItem]string)},
				podIPs:         podIPs,
				network:        ni,
				traffic:        traffic,
			}
		}
		podIPsChanged := !util.IsIPsEqual(podAssignment.podIPs, podIPs)
		ipv4Changed, ipv6Changed := podIPsChanged, podIPsChanged
		if traffic.selective() && podIPsChanged {
			oldV4, oldV6 := util.SplitIPsByIPFamily(podAssignment.podIPs)
			newV4, newV6 := util.SplitIPsByIPFamily(podIPs)
			ipv4Changed = !util.IsIPsEqual(oldV4, newV4)
			ipv6Changed = !util.IsIPsEqual(oldV6, newV6)
		}
		// We do the setup only if this egressIP object was selected to serve this pod.
		// podState.activeEgressIPs can be empty if no re-routes were found in
		// syncPodAssignmentCache for the existing pod, we will treat this case as a new add
		for _, status := range statusAssignments {
			familyIPsChanged := ipv4Changed
			if utilnet.IsIPv6String(status.EgressIP) {
				familyIPsChanged = ipv6Changed
			}
			// Add the status if it's not already in the cache, or if it exists but is in pending state
			// (meaning it was populated during EIP sync and needs to be processed for the pod).
			if value, exists := podAssignment.egressStatuses.statusMap[status]; exists && familyIPsChanged &&
				(value == "" || traffic.selective()) {
				// A pod can be re-created with the same name but a different IP.
				// A pending selective transaction may also have installed rules for the old IP.
				reprogramAssignments = append(reprogramAssignments, status)
			} else if !exists || value != "" {
				remainingAssignments = append(remainingAssignments, status)
			}
			// Detect stale EIP status entries (same EgressIP reassigned to a different node)
			// and queue the outdated entry for cleanup.
			if staleStatus := podAssignment.egressStatuses.hasStaleEIPStatus(status); staleStatus != nil {
				staleAssignments = append(staleAssignments, *staleStatus)
			}
		}
		podState.activeEgressIPs[name] = podAssignment
		podState.standbyEgressIPNames.Delete(name)
	}
	if len(staleAssignments) > 0 {
		klog.V(2).Infof("Deleting stale pod egress IP statuses: %v for EgressIP: %s and pod: %s/%s/%v", staleAssignments, name, pod.Namespace, pod.Name, podIPNets)
		// When deleting stale status during assignment, remove only statuses so a standby
		// cannot be promoted while this EIP is still serving the pod.
		// Additionally, even if statusMap becomes temporarily empty, new statuses are added immediately after.
		if err := e.deletePodEgressIPAssignmentStatuses(ni, name, staleAssignments, pod, podAssignment); err != nil {
			klog.Warningf("Failed to delete stale EgressIP statuses %s/%v for pod %s: %v", staleAssignments, name, podKey, err)
			return utilerrors.Join(err, e.deleteWithdrawnSelectivePodIPs(podState, name, podAssignment))
		}
	}
	if len(reprogramAssignments) > 0 {
		klog.V(2).Infof("Pod %s IPs changed, forcing egress IP status reprogram for statuses: %+v", podKey, reprogramAssignments)
		if err := e.deletePodEgressIPAssignmentStatuses(ni, name, reprogramAssignments, pod, podAssignment); err != nil {
			return utilerrors.Join(
				fmt.Errorf("failed to force reprogram of pod %s statuses %v for egress IP %s: %w", podKey, reprogramAssignments, name, err),
				e.deleteWithdrawnSelectivePodIPs(podState, name, podAssignment))
		}
		remainingAssignments = append(remainingAssignments, reprogramAssignments...)
	}
	// Retry address-set cleanup even if status deletion already succeeded,
	// leaving reprogramAssignments empty while the cached pod IPs are still old.
	previousNetwork := podAssignment.network.GetNetworkName()
	stalePodIPs := podAssignment.withdrawnPodIPs
	if !util.IsIPsEqual(podAssignment.podIPs, podIPs) {
		for _, oldIP := range podAssignment.podIPs {
			obsolete := previousNetwork != ni.GetNetworkName() || !slices.ContainsFunc(podIPs, oldIP.Equal)
			if obsolete && !slices.ContainsFunc(stalePodIPs, oldIP.Equal) {
				stalePodIPs = append(stalePodIPs, oldIP)
			}
		}
	}
	if len(stalePodIPs) > 0 {
		if err := e.deleteUnservedPodIPs(podState, name, previousNetwork, stalePodIPs...); err != nil {
			return err
		}
		podAssignment.withdrawnPodIPs = nil
	}
	podAssignment.podIPs = podIPs
	podAssignment.network = ni
	podState.activeEgressIPs[name] = podAssignment
	// We store podState into podAssignment cache at this place for two reasons.
	// 1. When podAssignmentState is newly created.
	// 2. deletePodEgressIPAssignments might clean the podAssignment cache, make sure we add it back.
	e.podAssignment.Store(podKey, podState)
	// We need to proceed with add only under two conditions
	// 1) egressNode present in at least one status is managed by this controller
	// (NOTE: The relation between egressIPName and nodeName is 1:1 i.e in the same object the given node will be present only in one status)
	// 2) the pod being added is scheduled on this controller's node
	proceed := false
	for _, status := range statusAssignments {
		e.nodeState.LockKey(status.Node)
		isLocalEgressNode, loadedEgressNode := e.getNodeLocality(status.Node)
		if loadedEgressNode && isLocalEgressNode || traffic.selective() && status.Node == e.nodeName {
			proceed = true
			e.nodeState.UnlockKey(status.Node)
			break
		}
		e.nodeState.UnlockKey(status.Node)
	}
	if !proceed && !e.isPodScheduledOnLocalNode(pod) {
		return nil // nothing to do if none of the status nodes are local to this controller and the pod is also remote
	}
	if err := e.syncPendingEgressIPWrites(podAssignment, remainingAssignments); err != nil {
		return err
	}
	var addErrors []error
	for _, status := range remainingAssignments {
		klog.V(2).Infof("Adding pod egress IP status: %v for EgressIP: %s and pod: %s/%s/%v", status, name, pod.Namespace, pod.Name, podIPNets)
		nodesToLock := []string{status.Node, pod.Spec.NodeName}
		// Sort nodes lexicographically to ensure node locks are acquired in
		// same order, preventing deadlock situations.
		sort.Strings(nodesToLock)
		err = e.nodeState.DoWithLock(nodesToLock[0], func(_ string) error {
			if status.Node == pod.Spec.NodeName {
				// we are safe, no need to grab lock again
				if err := e.addPodEgressIPAssignment(ni, name, status, mark, pod, podIPNets, traffic, podAssignment.egressStatuses); err != nil {
					return fmt.Errorf("unable to create egressip configuration for pod %s/%s/%v, err: %w", pod.Namespace, pod.Name, podIPNets, err)
				}
				return nil
			}
			return e.nodeState.DoWithLock(nodesToLock[1], func(_ string) error {
				// we need to grab lock again for pod's node
				if err := e.addPodEgressIPAssignment(ni, name, status, mark, pod, podIPNets, traffic, podAssignment.egressStatuses); err != nil {
					return fmt.Errorf("unable to create egressip configuration for pod %s/%s/%v, err: %w", pod.Namespace, pod.Name, podIPNets, err)
				}
				return nil
			})
		})
		if err != nil {
			if !traffic.selective() {
				return err
			}
			addErrors = append(addErrors, err)
		}
	}
	if e.isPodScheduledOnLocalNode(pod) {
		servedIPs := podIPs
		if traffic.selective() {
			appliedFamilies := sets.New[bool]()
			for status, state := range podAssignment.egressStatuses.statusMap {
				ipv6 := utilnet.IsIPv6String(status.EgressIP)
				if state == "" && traffic.hasDestinations(ipv6) {
					appliedFamilies.Insert(ipv6)
				}
			}
			servedIPs = slices.DeleteFunc(slices.Clone(podIPs), func(ip net.IP) bool {
				return !appliedFamilies.Has(utilnet.IsIPv6(ip))
			})
		}
		if len(servedIPs) > 0 {
			if err := e.addPodIPsToAddressSet(ni.GetNetworkName(), e.controllerName, servedIPs...); err != nil {
				addErrors = append(addErrors, fmt.Errorf("cannot add egressPodIPs for the pod %s/%s to the address set: err: %v", pod.Namespace, pod.Name, err))
			}
		}
	}
	return utilerrors.Join(addErrors...)
}

// deleteEgressIPAssignments performs a full egress IP setup deletion on a per
// (egress IP name - status) basis. The idea is thus to list the full content of
// the NB DB for that egress IP object and delete everything which match the
// status. We also need to update the podAssignment cache and finally re-add the
// external GW setup in case the pod still exists.
func (e *EgressIPController) deleteEgressIPAssignments(owner *egressipv1.EgressIP, statusesToRemove []egressipv1.EgressIPStatusItem) error {

	name := owner.Name
	var errs []error
	podAssignments := e.podAssignment.GetKeys()
	processedSelectivePods := sets.New[string]()

	for _, statusToRemove := range statusesToRemove {
		processedNetworks := make(map[string]struct{})

		for _, podKey := range podAssignments {
			if err := e.podAssignment.DoWithLock(podKey, func(_ string) error {
				podStatus, exists := e.podAssignment.Load(podKey)
				if !exists {
					return nil
				}
				podAssignment := podStatus.activeEgressIPs[name]
				if podAssignment == nil {
					// we can continue here since this pod was not managed by this EIP object
					podStatus.standbyEgressIPNames.Delete(name)
					return nil
				}
				if !podAssignment.egressStatuses.contains(statusToRemove) &&
					(!podAssignment.traffic.selective() || len(podAssignment.statusMap) != 0) {
					// A replacement status can be withdrawn before it ever programs the pod.
					return e.deleteWithdrawnSelectivePodIPs(podStatus, name, podAssignment)
				}
				podNamespace, podName := getPodNamespaceAndNameFromKey(podKey)
				cachedNetwork := e.getNetworkFromPodAssignment(podKey, name)
				if cachedNetwork == nil {
					panic(fmt.Sprintf("cached network is missing for egress IP pod assignment: %q. This should never happen!", podKey))
				}

				if podAssignment.traffic.selective() {
					if processedSelectivePods.Has(podKey) {
						return nil
					}
					processedSelectivePods.Insert(podKey)
					// A pod event can already have applied a replacement that shares the old hop.
					pod, err := e.watchFactory.GetPod(podNamespace, podName)
					if apierrors.IsNotFound(err) {
						pod = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: podNamespace, Name: podName}}
					} else if err != nil {
						return err
					}
					return e.deletePodEgressIPAssignments(cachedNetwork, name, statusesToRemove, pod, true)
				}

				err := e.nodeState.DoWithLock(statusToRemove.Node, func(_ string) error {
					// this statusToRemove was managing at least one pod, hence let's tear down the setup for this status
					if _, ok := processedNetworks[cachedNetwork.GetNetworkName()]; !ok {
						klog.V(2).Infof("Deleting pod egress IP status: %v for EgressIP: %s", statusToRemove, name)
						if err := e.deleteEgressIPStatusSetup(cachedNetwork, name, statusToRemove); err != nil {
							return fmt.Errorf("failed to delete EgressIP %s status setup for network %s: %v", name, cachedNetwork.GetNetworkName(), err)
						}
					}
					processedNetworks[cachedNetwork.GetNetworkName()] = struct{}{}
					// this pod was managed by statusToRemove.EgressIP; we need to try and add its SNAT back towards nodeIP
					if err := e.addExternalGWPodSNAT(cachedNetwork, podNamespace, podName, name, statusToRemove); err != nil {
						return err
					}
					return nil
				})
				if err != nil {
					return err
				}
				if len(podAssignment.egressStatuses.statusMap) == 1 {
					// Keep the last status until shared address cleanup succeeds so
					// only its own withdrawal can retry this part of teardown.
					if err := e.deleteUnservedPodIPs(podStatus, name, podAssignment.network.GetNetworkName(), podAssignment.podIPs...); err != nil {
						return err
					}
					delete(podStatus.activeEgressIPs, name)
				}
				podAssignment.egressStatuses.delete(statusToRemove)
				if len(podAssignment.egressStatuses.statusMap) == 0 && len(podStatus.activeEgressIPs) == 0 && len(podStatus.standbyEgressIPNames) == 0 {
					// pod could be managed by more than one egressIP
					// so remove the podKey from cache only if we are sure
					// there are no more egressStatuses managing this pod
					klog.V(5).Infof("Deleting pod key %s from assignment cache", podKey)
					e.podAssignment.Delete(podKey)
				} else if len(podAssignment.egressStatuses.statusMap) == 0 && len(podStatus.standbyEgressIPNames) > 0 {
					klog.V(2).Infof("Pod %s has standby egress IP %+v", podKey, podStatus.standbyEgressIPNames.UnsortedList())
					if err := e.addStandByEgressIPAssignment(cachedNetwork, podKey, podStatus); err != nil {
						klog.Errorf("Adding standby egressIPs for pod %s with status %v failed: %v", podKey, podStatus, err)
						// We are not returning the error on purpose, this will be best effort without any retries because
						// retrying deleteEgressIPAssignments for original EIP because addStandByEgressIPAssignment failed is useless.
						// Since we delete statusToRemove from podstatus.egressStatuses the first time we call this function,
						// later when the operation is retried we will never continue down the loop
						// since we add SNAT to node only if this pod was managed by statusToRemove
						return nil
					}
				}
				return nil

			}); err != nil {
				if !isSelectiveEgressIP(owner) {
					return err
				}
				errs = append(errs, fmt.Errorf("withdraw EgressIP %s status %v for pod %s: %w", name, statusToRemove, podKey, err))
			}
		}
	}
	return utilerrors.Join(errs...)
}

// A removed status can leave membership cleanup pending after a failed write.
// Caller holds the pod lock.
func (e *EgressIPController) deleteWithdrawnSelectivePodIPs(state *podAssignmentState, name string, assignment *podEgressIPAssignment) error {
	if assignment == nil || len(assignment.withdrawnPodIPs) == 0 {
		return nil
	}
	if err := e.deleteUnservedPodIPs(state, name, assignment.network.GetNetworkName(), assignment.withdrawnPodIPs...); err != nil {
		return err
	}
	assignment.withdrawnPodIPs = nil
	return nil
}

// deleteUnservedPodIPs preserves addresses still needed by another owner on this network.
// Caller holds the pod lock.
func (e *EgressIPController) deleteUnservedPodIPs(state *podAssignmentState, name, network string, podIPs ...net.IP) error {
	retainedIPs := sets.New[string]()
	for peerName, peer := range state.activeEgressIPs {
		if peerName == name || peer.network.GetNetworkName() != network {
			continue
		}
		for _, ip := range peer.podIPs {
			if peer.traffic.selective() && !peer.servesIP(ip) {
				continue
			}
			retainedIPs.Insert(ip.String())
		}
	}
	var staleIPs []net.IP
	for _, ip := range podIPs {
		if !retainedIPs.Has(ip.String()) {
			staleIPs = append(staleIPs, ip)
		}
	}
	if len(staleIPs) == 0 {
		return nil
	}
	// delete the podIP from the global egressIP address set since its no longer managed by egressIPs
	// NOTE(tssurya): There is no way to infer if the pod was scheduled on this controller's node,
	// so we try to nuke the IP from address-set anyways - it will be a no-op for remote pods
	return e.deletePodIPsFromAddressSet(network, e.controllerName, staleIPs...)
}

func (e *EgressIPController) deleteNamespaceEgressIPAssignment(name string, namespace *corev1.Namespace, podSelector metav1.LabelSelector, assignStandby bool) error {
	var pods []*corev1.Pod
	var err error
	var errs []error
	selector, err := metav1.LabelSelectorAsSelector(&podSelector)
	if err != nil {
		return err
	}
	if !selector.Empty() {
		pods, err = e.watchFactory.GetPodsBySelector(namespace.Name, podSelector)
		if err != nil {
			return err
		}
	} else {
		pods, err = e.watchFactory.GetPods(namespace.Name)
		if err != nil {
			return err
		}
	}
	for _, pod := range pods {
		if cleanupErr := e.deletePodEgressIPAssignmentsUsingCache(name, pod, assignStandby); cleanupErr != nil {
			errs = append(errs, fmt.Errorf("failed to delete EgressIP %s assignment for pod %s/%s: %w",
				name, pod.Namespace, pod.Name, cleanupErr))
		}
	}
	return utilerrors.Join(errs...)
}

// deletePodEgressIPAssignmentsUsingCache removes a pod's EgressIP configuration using the network
// and statuses that were programmed for the pod. If assignStandby is true, a standby EgressIP may
// be promoted for a pod that still exists.
func (e *EgressIPController) deletePodEgressIPAssignmentsUsingCache(name string, pod *corev1.Pod, assignStandby bool) error {
	podKey := getPodKey(pod)
	e.podAssignment.LockKey(podKey)
	defer e.podAssignment.UnlockKey(podKey)

	podStatus, exists := e.podAssignment.Load(podKey)
	if !exists {
		return nil
	}
	podAssignment := podStatus.activeEgressIPs[name]
	if podAssignment == nil {
		podStatus.standbyEgressIPNames.Delete(name)
		if len(podStatus.activeEgressIPs) == 0 && len(podStatus.standbyEgressIPNames) == 0 {
			e.podAssignment.Delete(podKey)
		}
		return nil
	}
	if podAssignment.network == nil {
		return fmt.Errorf("pod %s has no cached network", podKey)
	}

	statusesToRemove := make([]egressipv1.EgressIPStatusItem, 0, len(podAssignment.egressStatuses.statusMap))
	for status := range podAssignment.egressStatuses.statusMap {
		statusesToRemove = append(statusesToRemove, status)
	}
	klog.V(4).Infof("Using cached network %q and statuses for egressIP delete reconciliation of pod %s",
		podAssignment.network.GetNetworkName(), podKey)
	return e.deletePodEgressIPAssignments(podAssignment.network, name, statusesToRemove, pod, assignStandby)
}

// deletePodEgressIPAssignments *must* be called with podAssignment lock on pod
// If assignStandby is true, any standby EgressIP for the pod will be promoted to active.
func (e *EgressIPController) deletePodEgressIPAssignments(ni util.NetInfo, name string, statusesToRemove []egressipv1.EgressIPStatusItem, pod *corev1.Pod,
	assignStandby bool) error {
	podKey := getPodKey(pod)
	podStatus, exists := e.podAssignment.Load(podKey)
	if !exists {
		return nil
	}
	podAssignment := podStatus.activeEgressIPs[name]
	if podAssignment == nil {
		// standby egressIP no longer matches this pod, update cache
		podStatus.standbyEgressIPNames.Delete(name)
		return nil
	}
	if err := e.deletePodEgressIPAssignmentStatuses(ni, name, statusesToRemove, pod, podAssignment); err != nil {
		if !podAssignment.traffic.selective() {
			return err
		}
		// Recheck the remaining statuses even on retries that removed no new rules.
		return utilerrors.Join(err, e.deleteWithdrawnSelectivePodIPs(podStatus, name, podAssignment))
	}
	if len(podAssignment.egressStatuses.statusMap) == 0 {
		if err := e.deleteUnservedPodIPs(podStatus, name, podAssignment.network.GetNetworkName(), podAssignment.podIPs...); err != nil {
			return err
		}
		// We have deleted the current egressIP (i.e. podAssignment.egressStatuses.statusMap is empty now) that was managing
		// the pod, so remove its owner entry. This allows the promotion of a standby EgressIP to active:
		// addStandByEgressIPAssignment (called below) invokes addPodEgressIPAssignments.
		// Selective peers remain active while the catch-all standby is selected.
		delete(podStatus.activeEgressIPs, name)
	} else if err := e.deleteWithdrawnSelectivePodIPs(podStatus, name, podAssignment); err != nil {
		return err
	}
	// Delete the key if there are no more status assignments to keep
	// for the pod and no other assigned standby EgressIPs.
	if len(podAssignment.egressStatuses.statusMap) == 0 && len(podStatus.activeEgressIPs) == 0 && len(podStatus.standbyEgressIPNames) == 0 {
		// pod could be managed by more than one egressIP
		// so remove the podKey from cache only if we are sure
		// there are no more egressStatuses managing this pod
		klog.V(5).Infof("Deleting pod key %s from assignment cache", podKey)
		e.podAssignment.Delete(podKey)
	} else if len(podAssignment.egressStatuses.statusMap) == 0 && len(podStatus.standbyEgressIPNames) > 0 && assignStandby {
		// If the pod is no longer assigned an active EgressIP, promote a standby EgressIP to active.
		// If the pod is already deleted, addStandByEgressIPAssignment is a no-op, so calling it is safe.
		// The pod's state is removed from the podAssignment cache when deletePodEgressIPAssignments is invoked
		// for the standby EgressIP.
		// This block is not executed in the following cases:
		// 1. During stale-assignment cleanup in addPodEgressIPAssignments, which removes only statuses.
		// 2. During stale-network cleanup (assignStandby=false).
		klog.V(2).Infof("Pod %s has standby egress IP %+v", podKey, podStatus.standbyEgressIPNames.UnsortedList())
		if err := e.addStandByEgressIPAssignment(ni, podKey, podStatus); err != nil {
			klog.Errorf("Adding standby egressIPs for pod %s with status %v failed: %v", podKey, podStatus, err)
			// We are not returning the error on purpose, this will be best effort without any retries because
			// retrying deletePodEgressIPAssignments for original EIP because addStandByEgressIPAssignment failed is
			// useless.
			return nil
		}
	}
	return nil
}

// A timed-out add can still be missing from the monitor cache. Before building
// retry or cleanup operations, make a round trip so libovsdb processes earlier
// updates. Otherwise an empty delete can retire the owner and leave its rows.
func (e *EgressIPController) syncPendingEgressIPWrites(assignment *podEgressIPAssignment, statuses []egressipv1.EgressIPStatusItem) error {
	if !assignment.traffic.selective() || !slices.ContainsFunc(statuses, func(status egressipv1.EgressIPStatusItem) bool {
		return assignment.statusMap[status] == egressStatusStatePending
	}) {
		return nil
	}
	_, err := libovsdbops.TransactAndCheck(e.nbClient, []ovsdb.Operation{{
		Op: ovsdb.OperationSelect, Table: nbdb.NBGlobalTable, Columns: []string{"_uuid"},
	}})
	if err != nil {
		return fmt.Errorf("sync pending selective EgressIP writes: %w", err)
	}
	return nil
}

// deletePodEgressIPAssignmentStatuses removes applied statuses without retiring the owner.
// Caller holds the pod lock; replacement must not promote a standby between delete and add.
func (e *EgressIPController) deletePodEgressIPAssignmentStatuses(ni util.NetInfo, name string, statusesToRemove []egressipv1.EgressIPStatusItem, pod *corev1.Pod, podAssignment *podEgressIPAssignment) error {
	if err := e.syncPendingEgressIPWrites(podAssignment, statusesToRemove); err != nil {
		return err
	}
	var servedBeforeWithdrawal []net.IP
	var retainedStatuses []egressipv1.EgressIPStatusItem
	if podAssignment.traffic.selective() && len(statusesToRemove) > 0 {
		servedBeforeWithdrawal = slices.DeleteFunc(slices.Clone(podAssignment.podIPs), func(ip net.IP) bool {
			return !podAssignment.servesIP(ip)
		})
		// Other withdrawals in this batch must not keep stale steering alive.
		retiring := sets.New(statusesToRemove...)
		for status := range podAssignment.statusMap {
			if !retiring.Has(status) {
				retainedStatuses = append(retainedStatuses, status)
			}
		}
	}
	var errs []error
	for _, statusToRemove := range statusesToRemove {
		if ok := podAssignment.egressStatuses.contains(statusToRemove); !ok {
			// we can continue here since this pod was not managed by this statusToRemove
			continue
		}
		klog.V(2).Infof("Deleting pod egress IP status: %v for EgressIP: %s and pod: %s/%s", statusToRemove, name, pod.Name, pod.Namespace)
		nodesToLock := []string{statusToRemove.Node, pod.Spec.NodeName}
		// Sort nodes lexicographically to ensure node locks are acquired in
		// same order, preventing deadlock situations.
		sort.Strings(nodesToLock)
		err := e.nodeState.DoWithLock(nodesToLock[0], func(_ string) error {
			if statusToRemove.Node == pod.Spec.NodeName {
				// we are safe, no need to grab lock again
				if err := e.deletePodEgressIPAssignment(ni, name, statusToRemove, pod, podAssignment, retainedStatuses); err != nil {
					return err
				}
				podAssignment.egressStatuses.delete(statusToRemove)
				return nil
			}
			return e.nodeState.DoWithLock(nodesToLock[1], func(_ string) error {
				if err := e.deletePodEgressIPAssignment(ni, name, statusToRemove, pod, podAssignment, retainedStatuses); err != nil {
					return err
				}
				podAssignment.egressStatuses.delete(statusToRemove)
				return nil
			})
		})
		if err != nil {
			errs = append(errs, err)
		}
	}
	podAssignment.withdrawnPodIPs = append(podAssignment.withdrawnPodIPs,
		slices.DeleteFunc(servedBeforeWithdrawal, podAssignment.servesIP)...)
	return utilerrors.Join(errs...)
}

// deletePreviousNetworkPodEgressIPAssignments checks if the network changed and remove any stale config on the previous network.
// must be called with podAssignment lock on pod
func (e *EgressIPController) deletePreviousNetworkPodEgressIPAssignments(ni util.NetInfo, name string, statusesToRemove []egressipv1.EgressIPStatusItem,
	pod *corev1.Pod, assignStandby bool) {
	cachedNetwork := e.getNetworkFromPodAssignment(getPodKey(pod), name)
	if cachedNetwork != nil {
		if !util.AreNetworksCompatible(cachedNetwork, ni) {
			if err := e.deletePodEgressIPAssignments(cachedNetwork, name, statusesToRemove, pod, assignStandby); err != nil {
				// no error is returned because high probability network is deleted
				klog.Errorf("Failed to delete EgressIP %s assignment for pod %s/%s attached to network %s: %v",
					name, pod.Namespace, pod.Name, cachedNetwork.GetNetworkName(), err)
			}
		}
	}
}

// isPodScheduledOnLocalNode returns true when the pod is scheduled on the node
// managed by this controller.
func (e *EgressIPController) isPodScheduledOnLocalNode(pod *corev1.Pod) bool {
	return util.PodScheduled(pod) && pod.Spec.NodeName == e.nodeName
}

// getNodeLocality reports whether nodeName is managed by this controller and
// whether the node has been observed. Callers use the second result to avoid
// programming OVN for nodes that have not been added or were already deleted.
func (e *EgressIPController) getNodeLocality(nodeName string) (isLocal, loaded bool) {
	_, loaded = e.nodeState.Load(nodeName)
	return loaded && nodeName == e.nodeName, loaded
}

type egressIPCache struct {
	startupCatchAll startupCatchAllSelection
	trafficSnapshot egressIPTrafficSnapshot
	trafficMatches  map[string]egressTrafficMatches
	// egressIP name -> network name -> cache
	egressIPNameToPods map[string]map[string]selectedPods
	// egressIP name -> to assigned Node names
	egressIPNameToAssignedNodes map[string][]string
	// egressLocalNode is set to this controller's node when at least one EgressIP is assigned to it.
	egressLocalNode     string
	localEgressIPConfig *util.ParsedNodeEgressIPConfiguration
	// egressIP IP -> assigned node name
	egressIPIPToNodeCache map[string]string
	// egressIP name -> egress IP -> assigned node name
	egressIPToAssignedNodes map[string]map[string]string
	// node name -> network name -> redirect IPs
	egressNodeRedirectsCache nodeNetworkRedirects
	// network name -> OVN cluster router name
	networkToRouter map[string]string
	// packet mark for primary UDNs
	// EgressIP name -> mark
	markCache map[string]string
}

type nodeNetworkRedirects struct {
	// network name -> node name -> redirect IPs
	cache map[string]map[string]redirectIPs
}

type selectedPods struct {
	// egressLocalPods contains pods scheduled on this controller's node that are served by this EgressIP
	// object. This will help sync LRP & LRSR.
	egressLocalPods map[string]sets.Set[string]
	// egressRemotePods will contain all the remote pods
	// that are being served by this egressIP object
	// This will help sync SNATs.
	egressRemotePods map[string]sets.Set[string] // will be used only when multizone IC is enabled
	// Selective local sources with surviving reroutes after startup repair.
	recoveredLocalIPs sets.Set[string]
}

// redirectIPs stores IPv4 or IPv6 next hops to support creation of OVN router logical router policies.
type redirectIPs struct {
	v4Gateway       string
	v6Gateway       string
	v4TransitSwitch string
	v6TransitSwitch string
	v4MgtPort       string
	v6MgtPort       string
}

func (r redirectIPs) containsIP(ip string) bool {
	switch ip {
	case r.v4MgtPort, r.v6MgtPort, r.v4TransitSwitch, r.v6TransitSwitch, r.v4Gateway, r.v6Gateway:
		return true
	}
	return false
}

// egressIPNetworkFilter selects which networks a stale-NB sync should process.
type egressIPNetworkFilter func(networkName string) bool

func egressIPAllNetworks(_ string) bool {
	return true
}

func (e *EgressIPController) syncEgressIPs(_ []interface{}) error {
	// Initial EgressIP informer sync for the default network.
	e.ensureNetworkPending(types.DefaultNetworkName)
	return e.SyncNetworkReady(types.DefaultNetworkName)
}

// EnqueueNetwork marks the network pending (if absent) and queues EgressIP bring-up.
func (e *EgressIPController) EnqueueNetwork(networkName string) {
	e.ensureNetworkPending(networkName)
	e.networkReconciler.Reconcile(networkName)
}

// ensureNetworkPending records that the network should be brought up. No-op if
// an entry already exists (pending or synced).
func (e *EgressIPController) ensureNetworkPending(networkName string) {
	e.registeredNetworks.LoadOrStore(networkName, networkPending)
}

func (e *EgressIPController) networkState(networkName string) (networkSyncState, bool) {
	val, ok := e.registeredNetworks.Load(networkName)
	if !ok {
		return "", false
	}
	state, ok := val.(networkSyncState)
	return state, ok
}

// IsNetworkRegistered reports whether the network finished EgressIP stale sync
// and live handlers may program it.
func (e *EgressIPController) IsNetworkRegistered(networkName string) bool {
	state, ok := e.networkState(networkName)
	return ok && state == networkSynced
}

// registerNetwork marks the network synced for live EgressIP programming.
// Caller must hold the exclusive lock after confirming the entry still exists.
func (e *EgressIPController) registerNetwork(networkName string) {
	e.registeredNetworks.Store(networkName, networkSynced)
}

// UnregisterNetwork removes the network's bring-up entry so a later enqueue can
// start fresh (e.g. after UDN stop/recreate). Takes the exclusive lock so an
// in-flight bring-up cannot mark the network synced after teardown.
func (e *EgressIPController) UnregisterNetwork(networkName string) {
	e.lock.Lock()
	defer e.lock.Unlock()
	e.registeredNetworks.Delete(networkName)
}

// SyncNetworkReady runs initial stale sync when the network is pending, then
// enqueues pods. Skips networks with no entry (never enqueued or unregistered).
// When already synced, only pod enqueue is retried.
func (e *EgressIPController) SyncNetworkReady(networkName string) error {
	if err := e.ensureNetworkRegistered(networkName); err != nil {
		return err
	}
	// Skip enqueue if never enqueued, or the entry was removed during sync.
	if _, exists := e.networkState(networkName); !exists {
		return nil
	}
	return e.enqueueEgressIPPodsForNetwork(networkName)
}

// ensureNetworkRegistered runs stale cleanup and registers the network if it is
// still pending. Serializes against live EgressIP/pod/namespace handlers and teardown.
func (e *EgressIPController) ensureNetworkRegistered(networkName string) error {
	e.lock.Lock()
	defer e.lock.Unlock()
	state, exists := e.networkState(networkName)
	if !exists {
		return nil
	}
	if state == networkSynced {
		return nil
	}
	if err := e.syncNetworkStaleEntries(networkName); err != nil {
		return fmt.Errorf("failed to sync stale EgressIP entries for network %s: %w", networkName, err)
	}
	e.registerNetwork(networkName)
	e.networkReconciler.Reconcile(egressIPDestinationSetCleanupKey)
	return nil
}

func (e *EgressIPController) enqueueEgressIPPodsForNetwork(networkName string) error {
	namespaces, err := e.watchFactory.GetNamespaces()
	if err != nil {
		return fmt.Errorf("failed to list namespaces while enqueueing EgressIP pods for network %s: %w", networkName, err)
	}
	for _, namespace := range namespaces {
		ni, err := e.networkManager.GetActiveNetworkForNamespace(namespace.Name)
		if err != nil {
			if apierrors.IsNotFound(err) || util.IsInvalidPrimaryNetworkError(err) {
				continue
			}
			return fmt.Errorf("failed to get active network for namespace %s while enqueueing EgressIP pods for network %s: %w",
				namespace.Name, networkName, err)
		}
		if ni == nil || ni.GetNetworkName() != networkName {
			continue
		}
		if err := e.addEgressIPPodRetriesForNamespace(namespace.Name, "network ready"); err != nil {
			return err
		}
	}
	return nil
}

// DestroyNetworkServedPodsAddressSet removes the EgressIP served-pods address set
// for a network. That set is owned by the default EgressIP controller, so
// per-network UDN address-set cleanup does not remove it.
func (e *EgressIPController) DestroyNetworkServedPodsAddressSet(networkName string) error {
	dbIDs := getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, networkName, e.controllerName)
	if err := e.addressSetFactory.DestroyAddressSet(dbIDs); err != nil {
		return fmt.Errorf("failed to destroy EgressIP served-pods address set for network %s: %w", networkName, err)
	}
	return nil
}

func (e *EgressIPController) syncNetworkStaleEntries(networkName string) error {
	include := func(name string) bool { return name == networkName }
	// Sync stale OVN state for this network (deleted EIPs, pods/namespaces that
	// stopped matching, address-set reset from the constructed kapi cache).
	// FIXME(martinkennelly): re-enable when EIP controller is fully extracted from DNC
	//if err := e.SyncNodeCache(); err != nil {
	//	return fmt.Errorf("SyncNodeCache unable to update the node cache: %v", err)
	//}
	egressIPCache, err := e.generateCacheForEgressIP(include)
	if err != nil {
		return fmt.Errorf("unable to generate cache for egressip: %v", err)
	}
	if egressIPCache.trafficMatches, err = e.syncEgressTraffic(egressIPCache.trafficSnapshot); err != nil {
		return err
	}

	migration := egressIPMigration{
		matches:  egressIPCache.trafficMatches,
		reroutes: map[string]egressRerouteRepair{},
	}
	ops, err := e.syncStaleEgressReroutePolicyOps(egressIPCache, include, migration.reroutes)
	if err != nil {
		return fmt.Errorf("unable to prepare stale reroute cleanup: %w", err)
	}
	ops, migration.staleNATs, err = e.syncStaleSNATRulesOps(ops, egressIPCache, include)
	if err != nil {
		return fmt.Errorf("unable to prepare stale NAT cleanup: %w", err)
	}
	migration.catchAll, err = e.selectStartupCatchAlls(egressIPCache, include, migration)
	if err != nil {
		return err
	}
	egressIPCache.startupCatchAll = migration.catchAll
	markOps, err := e.syncStaleGWMarkRulesOps(egressIPCache, include)
	if err != nil {
		return fmt.Errorf("unable to prepare GW packet mark rules: %w", err)
	}
	// Withdraw stale owners in the same transaction that switches the survivors.
	if err = e.migrateEgressIPReroutePriorities(append(ops, markOps...), include, migration); err != nil {
		return err
	}
	if err = e.syncPodAssignmentCache(egressIPCache, include); err != nil {
		return fmt.Errorf("unable to sync internal pod assignment cache: %v", err)
	}
	if err = e.syncStaleAddressSetIPs(egressIPCache, include); err != nil {
		return fmt.Errorf("unable to reset stale address IPs: %v", err)
	}
	return nil
}

// SyncNodeCache records all Nodes currently known to the informer cache.
func (e *EgressIPController) SyncNodeCache() error {
	nodes, err := e.watchFactory.GetNodes()
	if err != nil {
		return fmt.Errorf("unable to fetch nodes from watch factory: %w", err)
	}
	for _, node := range nodes {
		e.nodeState.LockKey(node.Name)
		e.nodeState.Store(node.Name, struct{}{})
		e.nodeState.UnlockKey(node.Name)
	}
	return nil
}

// getLocalNodeName returns the controller's node after it has been observed in
// the node state cache.
func (e *EgressIPController) getLocalNodeName() (string, error) {
	if _, ok := e.nodeState.Load(e.nodeName); ok {
		return e.nodeName, nil
	}
	return "", fmt.Errorf("failed to find local node %q in the node cache", e.nodeName)
}

func (e *EgressIPController) StartNADReconciler() (err error) {
	if err = e.StartNetworkReconciler(); err != nil {
		return err
	}
	if e.networkManager == nil || e.nadReconciler == nil {
		return nil
	}

	if !e.nadReconcilerRegistered {
		defer func() {
			if err != nil {
				e.networkManager.DeRegisterNADReconciler(e.nadReconcilerID)
				e.nadReconcilerRegistered = false
				e.nadReconcilerID = 0
			}
		}()
		id := e.networkManager.RegisterNADReconciler(e.nadReconciler)
		e.nadReconcilerID = id
		e.nadReconcilerRegistered = true
	}
	return controller.Start(e.nadReconciler)
}

// StartNetworkReconciler starts network bring-up and destination-set cleanup.
func (e *EgressIPController) StartNetworkReconciler() error {
	return controller.Start(e.networkReconciler)
}

func (e *EgressIPController) StopNADReconciler() {
	e.StopNetworkReconciler()
	if e.nadReconciler == nil {
		return
	}
	if e.nadReconcilerRegistered {
		e.networkManager.DeRegisterNADReconciler(e.nadReconcilerID)
		e.nadReconcilerRegistered = false
	}
	controller.Stop(e.nadReconciler)
	e.nadReconcilerID = 0
	e.nadReconciler = nil
}

func (e *EgressIPController) StopNetworkReconciler() {
	controller.Stop(e.networkReconciler)
}

func (e *EgressIPController) syncNAD(key string) error {
	startTime := time.Now()
	klog.V(5).Infof("Egress IP NAD reconcile %s", key)
	defer func() {
		klog.V(4).Infof("Finished syncing Egress IP for NAD %s, took %v", key, time.Since(startTime))
	}()

	namespace, _, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		klog.Errorf("Failed splitting NAD key %s: %v", key, err)
		return nil
	}

	ni := e.networkManager.GetNetInfoForNADKey(key)
	if ni == nil {
		return nil
	}
	// Only reconcile for primary network NADs. Secondary NADs are irrelevant for EgressIP.
	if !ni.IsPrimaryNetwork() {
		return nil
	}
	// Ensure egressIP pods for this namespace are retried after NAD processing so
	// we don't miss the UDN IPs if pod updates raced the NAD event.
	return e.addEgressIPPodRetriesForNamespace(namespace, "NAD change")
}

func (e *EgressIPController) addEgressIPPodRetriesForNamespace(namespace, reason string) error {
	if e.retryEgressIPPods == nil {
		return nil
	}
	pods, err := e.watchFactory.GetPods(namespace)
	if err != nil {
		return fmt.Errorf("failed to list pods for EgressIP retry in namespace %s: %w", namespace, err)
	}
	var errs []error
	for _, pod := range pods {
		pod := *pod
		if util.PodCompleted(&pod) {
			continue
		}
		if err := e.addEgressIPPodRetry(&pod, reason); err != nil {
			errs = append(errs, err)
		}
	}
	return utilerrors.Join(errs...)
}

func (e *EgressIPController) addEgressIPPodRetry(pod *corev1.Pod, reason string) error {
	if e.retryEgressIPPods == nil || pod == nil || util.PodCompleted(pod) || !util.PodNeedsSNAT(pod) {
		return nil
	}
	klog.V(5).Infof("Adding egress IP pod %s/%s for immediate retry due to %s", pod.Namespace, pod.Name, reason)
	if err := e.retryEgressIPPods.AddRetryObjWithAddNoBackoff(pod); err != nil {
		return fmt.Errorf("failed to add pod %s/%s to egressIP retry queue due to %s: %w",
			pod.Namespace, pod.Name, reason, err)
	}
	e.retryEgressIPPods.RequestRetryObjs()
	return nil
}

func (e *EgressIPController) syncStaleAddressSetIPs(egressIPCache egressIPCache, include egressIPNetworkFilter) error {
	// Each network shares one address set, so combine all owners before replacing it.
	networks := map[string]sets.Set[string]{}
	for owner, networkPodCache := range egressIPCache.egressIPNameToPods {
		traffic := egressIPCache.trafficMatches[owner]
		for networkName, podCache := range networkPodCache {
			if !include(networkName) {
				continue
			}
			if networks[networkName] == nil {
				networks[networkName] = sets.New[string]()
			}
			// we only care about pods on this controller's node for the address-set since
			// traffic from remote pods towards nodeIP won't reach this controller's node
			for _, ips := range podCache.egressLocalPods {
				for ip := range ips {
					if !traffic.selective() || podCache.recoveredLocalIPs.Has(ip) {
						networks[networkName].Insert(ip)
					}
				}
			}
		}
	}
	// Existing sets must also be cleared when their last owner disappeared.
	err := e.addressSetFactory.ProcessEachAddressSet(e.controllerName, libovsdbops.AddressSetEgressIP, func(ids *libovsdbops.DbObjectIDs) error {
		networkName := ids.GetObjectID(libovsdbops.NetworkKey)
		if ids.GetObjectID(libovsdbops.ObjectNameKey) != string(EgressIPServedPodsAddrSetName) {
			return nil
		}
		if !include(networkName) || networks[networkName] != nil {
			return nil
		}
		as, err := e.addressSetFactory.GetAddressSet(ids)
		if err != nil {
			return fmt.Errorf("network %s: cannot get served-pod address set: %v", networkName, err)
		}
		return as.SetAddresses(nil)
	})
	if err != nil {
		return fmt.Errorf("cannot clear unowned served-pod address sets: %v", err)
	}
	for networkName, ips := range networks {
		as, err := e.addressSetFactory.EnsureAddressSet(getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, networkName, e.controllerName))
		if err != nil {
			return fmt.Errorf("network %s: cannot ensure that addressSet for egressIP pods %s exists %v", networkName, EgressIPServedPodsAddrSetName, err)
		}
		// we replace all IPs in the address-set based on eIP cache constructed from kapi
		// note that setIPs is not thread-safe
		if err = as.SetAddresses(sets.List(ips)); err != nil {
			return fmt.Errorf("network %s: cannot reset egressPodIPs in address set %v: err: %v", networkName, EgressIPServedPodsAddrSetName, err)
		}
	}
	return nil
}

// syncStaleGWMarkRulesOps repairs packet-mark policies on egress-node gateway routers.
// It adds expected LRPs that packet mark. This is valid for networks with a separate transit router.
func (e *EgressIPController) syncStaleGWMarkRulesOps(egressIPCache egressIPCache, include egressIPNetworkFilter) ([]ovsdb.Operation, error) {
	// Delete stale and duplicate LRPs on the local gateway before adding missing LRPs.
	if !isEgressIPForUDNSupported() {
		return nil, nil
	}
	var ops []ovsdb.Operation
	// Pending deletions still appear in the cache and must not be reused.
	deletedMarks := sets.New[string]()
	for networkName := range egressIPCache.networkToRouter {
		if !include(networkName) {
			continue
		}
		ni := e.networkManager.GetNetwork(networkName)
		if ni == nil || ni.IsDefault() {
			continue
		}
		localNodeObserved, _ := e.getNodeLocality(e.nodeName)
		if !localNodeObserved && egressIPCache.egressLocalNode != e.nodeName {
			continue
		}

		invalidLRPPredicate := func(item *nbdb.LogicalRouterPolicy) bool {
			eIPName, podNamespaceName := getEIPLRPObjK8MetaData(item.ExternalIDs)
			if eIPName == "" || podNamespaceName == "" {
				klog.Errorf("Sync stale SNAT Mark rules for network %s unable to process logical router policy because invalid meta data", networkName)
				return true
			}
			_, exists := egressIPCache.egressIPNameToPods[eIPName]
			// if EgressIP doesn't exist, its stale
			if !exists {
				return true
			}
			podCache := egressIPCache.egressIPNameToPods[eIPName][networkName]
			podKey := strings.Replace(podNamespaceName, "/", "_", 1)
			if egressIPCache.startupCatchAll.blocksGatewayMark(networkName, podKey, eIPName, egressIPCache.trafficMatches[eIPName]) {
				return true
			}
			ipsLocal, okLocal := podCache.egressLocalPods[podKey]
			ipsRemote, okRemote := podCache.egressRemotePods[podKey]
			// if pod doesn't exist locally or remote, its stale
			if !okLocal && !okRemote {
				return true
			}
			var ips sets.Set[string]
			if okLocal {
				ips = ipsLocal
			}
			if okRemote {
				ips = ipsRemote
			}
			podIP := getPodIPFromEIPSNATMarkMatch(item.Match)
			if podIP == "" {
				// invalid match
				return true
			}
			if !ips.Has(podIP) {
				return true
			}
			localAssignment := false
			for eipIP, node := range egressIPCache.egressIPToAssignedNodes[eIPName] {
				if node == e.nodeName && utilnet.IsIPv6String(eipIP) == utilnet.IsIPv6String(podIP) {
					localAssignment = true
					break
				}
			}
			if !localAssignment {
				return true
			}
			pktMarkValue, ok := item.Options["pkt_mark"]
			if !ok || egressIPCache.markCache[eIPName] != "" && pktMarkValue != egressIPCache.markCache[eIPName] {
				return true
			}
			return false
		}
		routerName := ni.GetNetworkScopedGWRouterName(e.nodeName)
		marks, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(e.nbClient, routerName, func(item *nbdb.LogicalRouterPolicy) bool {
			return isEgressIPMarkPriority(item.Priority) && item.Action == nbdb.LogicalRouterPolicyActionAllow &&
				item.ExternalIDs[libovsdbops.OwnerControllerKey.String()] == e.controllerName &&
				item.ExternalIDs[libovsdbops.OwnerTypeKey.String()] == string(libovsdbops.EgressIPOwnerType) &&
				item.ExternalIDs[libovsdbops.NetworkKey.String()] == networkName
		})
		if errors.Is(err, libovsdbclient.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("network %s: failed to list gateway router %s SNAT marks: %w", networkName, routerName, err)
		}
		seen := sets.New[[3]string]()
		var stale []*nbdb.LogicalRouterPolicy
		for _, mark := range marks {
			if invalidLRPPredicate(mark) {
				stale = append(stale, mark)
				continue
			}
			// One policy per source IP, even when several IPs share the same family.
			key := [3]string{mark.ExternalIDs[libovsdbops.ObjectNameKey.String()],
				mark.ExternalIDs[libovsdbops.IPFamilyKey.String()], getPodIPFromEIPSNATMarkMatch(mark.Match)}
			if seen.Has(key) {
				stale = append(stale, mark)
			}
			seen.Insert(key)
		}
		if len(stale) == 0 {
			continue
		}
		nextOps, err := libovsdbops.DeleteLogicalRouterPoliciesOps(e.nbClient, ops, routerName, stale...)
		if errors.Is(err, libovsdbclient.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("network %s: failed to delete gateway routers (%s) invalid logical router policies: %v", networkName, routerName, err)
		}
		ops = nextOps
		for _, lrp := range stale {
			deletedMarks.Insert(lrp.UUID)
		}

	}

	// ensure all LRPs to mark pods are present
	isSupportedIP := func(podIP net.IP) bool {
		isIPv6 := utilnet.IsIPv6(podIP)
		if isIPv6 && e.v6 {
			return true
		}
		if !isIPv6 && e.v4 {
			return true
		}
		return false
	}

	processPodFn := func(ops []ovsdb.Operation, eIPName, podKey, mark, routerName, networkName string, podIPs sets.Set[string], isEIPIPv6 bool) ([]ovsdb.Operation, error) {
		traffic := egressIPCache.trafficMatches[eIPName]
		if egressIPCache.startupCatchAll.blocksGatewayMark(networkName, podKey, eIPName, traffic) {
			return ops, nil
		}
		podNamespace, podName := getPodNamespaceAndNameFromKey(podKey)
		dbIDs := getEgressIPLRPSNATMarkDbIDs(eIPName, podNamespace, podName, getEIPIPFamily(isEIPIPv6), networkName, e.controllerName)
		var err error
		for _, podIPStr := range podIPs.UnsortedList() {
			podIP := net.ParseIP(podIPStr)
			if podIP == nil || utilnet.IsIPv6(podIP) != isEIPIPv6 || !isSupportedIP(podIP) {
				continue
			}
			trafficMatch := traffic.match(isEIPIPv6)
			match := egressIPPolicyMatch(podIP, trafficMatch, true)
			lrp := nbdb.LogicalRouterPolicy{
				Match:       match,
				Priority:    egressIPMarkPriority(trafficMatch),
				Action:      nbdb.LogicalRouterPolicyActionAllow,
				ExternalIDs: dbIDs.AddIDs(map[libovsdbops.ExternalIDKey]string{libovsdbops.PriorityKey: fmt.Sprint(egressIPMarkPriority(trafficMatch))}).GetExternalIDs(),
				Options:     map[string]string{"pkt_mark": mark},
			}
			p := libovsdbops.GetPredicate[*nbdb.LogicalRouterPolicy](dbIDs.RemoveIDs(libovsdbops.PriorityKey), func(p *nbdb.LogicalRouterPolicy) bool {
				return isEgressIPMarkPriority(p.Priority) && !deletedMarks.Has(p.UUID) && getPodIPFromEIPSNATMarkMatch(p.Match) == podIPStr
			})
			ops, err = libovsdbops.CreateOrUpdateLogicalRouterPolicyWithPredicateOps(e.nbClient, ops, routerName, &lrp, p)
			if err != nil {
				return ops, fmt.Errorf("network %s: error creating logical router policy %+v create/update ops for packet marking on router %s: %v", networkName, lrp, routerName, err)
			}
		}
		return ops, nil
	}

	var err error
	for eIPName, networkPodCache := range egressIPCache.egressIPNameToPods {
		if egressIPCache.markCache[eIPName] == "" {
			continue
		}
		for networkName, podCache := range networkPodCache {
			ni := e.networkManager.GetNetwork(networkName)
			if !include(networkName) || ni == nil || ni.IsDefault() {
				continue
			}
			families := sets.New[bool]()
			for eIPIP, nodeName := range egressIPCache.egressIPToAssignedNodes[eIPName] {
				if egressIPCache.egressLocalNode != nodeName {
					continue
				}
				families.Insert(utilnet.IsIPv6String(eIPIP))
			}
			routerName := ni.GetNetworkScopedGWRouterName(egressIPCache.egressLocalNode)
			for isEIPIPv6 := range families {
				for podKey, podIPs := range podCache.egressLocalPods {
					ops, err = processPodFn(ops, eIPName, podKey, egressIPCache.markCache[eIPName], routerName, networkName, podIPs, isEIPIPv6)
					if err != nil {
						return nil, fmt.Errorf("network %s: failed to add process local pod pod %s gateway router SNAT mark: %v", networkName, podKey, err)
					}
				}
				for podKey, podIPs := range podCache.egressRemotePods {
					ops, err = processPodFn(ops, eIPName, podKey, egressIPCache.markCache[eIPName], routerName, networkName, podIPs, isEIPIPv6)
					if err != nil {
						return nil, fmt.Errorf("network %s: failed to add process remote pod %s gateway router SNAT mark: %v", networkName, podKey, err)
					}
				}
			}
		}
	}
	return ops, nil
}

// syncPodAssignmentCache rebuilds the internal pod cache used by the egressIP feature.
// We use the existing kapi and ovn-db information to populate oc.eIPC.podAssignment cache for
// all the pods that are managed by egressIPs.
// NOTE: This is done mostly to handle the corner case where one pod has more than one
// catch-all egressIP object matching it, in which case we do the ovn setup only for one of the objects.
// This corner case of same pod matching more than one catch-all object will not work for IC deployments
// since internal cache based logic will be different for different ovnkube-controllers.
// One controller can think objA is active while another thinks objB is active if both have multiple choices.
// Selective assignments are reconstructed per owner from persisted OVN policies.
func (e *EgressIPController) syncPodAssignmentCache(egressIPCache egressIPCache, include egressIPNetworkFilter) error {
	for egressIPName, networkPods := range egressIPCache.egressIPNameToPods {
		traffic := egressIPCache.trafficMatches[egressIPName]
		for networkName, podCache := range networkPods {
			if !include(networkName) {
				continue
			}
			p1 := func(item *nbdb.LogicalRouterPolicy) bool {
				return isEgressIPReroutePriority(item.Priority) &&
					item.ExternalIDs[libovsdbops.NetworkKey.String()] == networkName &&
					item.ExternalIDs[libovsdbops.OwnerControllerKey.String()] == e.controllerName &&
					strings.HasPrefix(item.ExternalIDs[libovsdbops.ObjectNameKey.String()], egressIPName+dbIDEIPNamePodDivider)
			}
			ni := e.networkManager.GetNetwork(networkName)
			if ni == nil {
				return fmt.Errorf("failed to get active network for network name %q", networkName)
			}
			routerName := ni.GetNetworkScopedClusterRouterName()
			reRoutePolicies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(e.nbClient, routerName, p1)
			if err != nil {
				return fmt.Errorf("failed to retrieve a logical router polices attached to router %s: %w", routerName, err)
			}
			markedRemotePods, err := e.recoverRemoteGatewayMarks(ni, egressIPName, traffic, podCache, egressIPCache.startupCatchAll)
			if err != nil {
				return err
			}
			// not scoped by network since all NATs selected by the follow predicate select only CDN NATs
			p2 := func(item *nbdb.NAT) bool {
				return strings.HasPrefix(item.ExternalIDs[libovsdbops.ObjectNameKey.String()], egressIPName+dbIDEIPNamePodDivider)
			}
			// NATs are only valid for CDN
			egressIPSNATs := make([]*nbdb.NAT, 0)
			if networkName == types.DefaultNetworkName {
				egressIPSNATs, err = libovsdbops.FindNATsWithPredicate(e.nbClient, p2)
				if err != nil {
					return fmt.Errorf("failed to find NATs with predicate for network %s: %v", networkName, err)
				}
			}
			// Because of how we do generateCacheForEgressIP, we will only have pods that are
			// either scheduled on this controller's node (in which case reRoutePolicies will work) OR pods
			// managed by this controller's egressIP node (in which case egressIPSNATs will work)
			egressPods := make(map[string]sets.Set[string])
			for podKey, podIPs := range podCache.egressLocalPods {
				egressPods[podKey] = podIPs
			}
			for podKey, podIPs := range podCache.egressRemotePods {
				egressPods[podKey] = podIPs
			}
			podCache.recoveredLocalIPs = sets.New[string]()
			for podKey, podIPsSet := range egressPods {
				podIPs := make([]net.IP, 0, podIPsSet.Len())
				for _, podIP := range podIPsSet.UnsortedList() {
					podIPs = append(podIPs, net.ParseIP(podIP))
				}
				if err := e.podAssignment.DoWithLock(podKey, func(podKey string) error {
					podState, ok := e.podAssignment.Load(podKey)
					if !ok {
						podState = &podAssignmentState{
							activeEgressIPs:      map[string]*podEgressIPAssignment{},
							standbyEgressIPNames: sets.New[string](),
						}
					}

					active := false
					var sourcesByHop map[string]sets.Set[string]
					if traffic.selective() {
						sourcesByHop = make(map[string]sets.Set[string])
					}
					if !traffic.selective() {
						podState.standbyEgressIPNames.Insert(egressIPName)
					} else {
						podState.standbyEgressIPNames.Delete(egressIPName)
					}
					for _, policy := range reRoutePolicies {
						parsedLogicalIP := egressPodIPFromMatch(policy.Match)
						if parsedLogicalIP == nil {
							continue
						}

						if podIPsSet.Has(parsedLogicalIP.String()) { // should match for only one catch-all egressIP object
							if traffic.selective() {
								_, policyPod := getEIPLRPObjK8MetaData(policy.ExternalIDs)
								if strings.Replace(policyPod, "/", "_", 1) != podKey || policy.Action != nbdb.LogicalRouterPolicyActionReroute {
									continue
								}
								for _, hop := range policy.Nexthops {
									if sourcesByHop[hop] == nil {
										sourcesByHop[hop] = sets.New[string]()
									}
									sourcesByHop[hop].Insert(parsedLogicalIP.String())
								}
							}
							active = true
							podState.standbyEgressIPNames.Delete(egressIPName)
							klog.Infof("EgressIP %s is managing pod %s for network %s", egressIPName, podKey, networkName)
						}
					}
					// process SNAT only for CDN
					if networkName == types.DefaultNetworkName {
						for _, snat := range egressIPSNATs {
							if podIPsSet.Has(snat.LogicalIP) { // should match for only one catch-all egressIP object
								active = true
								podState.standbyEgressIPNames.Delete(egressIPName)
								klog.Infof("EgressIP %s is managing pod %s for network %s", egressIPName, podKey, networkName)
							}
						}
					}

					markFamilies := markedRemotePods[podKey]
					markOnly := !active && len(markFamilies) > 0
					active = active || markOnly
					if markOnly {
						podState.standbyEgressIPNames.Delete(egressIPName)
					}

					// populate the owner's egressStatuses with assigned node for active egressIP IPs.
					if active {
						podAssignment := &podEgressIPAssignment{
							egressStatuses: egressStatuses{make(map[egressipv1.EgressIPStatusItem]string)},
							podIPs:         podIPs,
							network:        ni,
							traffic:        traffic,
						}
						podState.activeEgressIPs[egressIPName] = podAssignment
						if traffic.selective() {
							podAssignment.recoveredIPs = make(map[egressipv1.EgressIPStatusItem]sets.Set[string])
						}
						for egressIPIP, nodeName := range egressIPCache.egressIPToAssignedNodes[egressIPName] {
							ipv6 := utilnet.IsIPv6String(egressIPIP)
							if markOnly && (nodeName != e.nodeName || !markFamilies.Has(ipv6)) {
								continue
							}
							if traffic.selective() {
								remoteOnly := nodeName != e.nodeName && len(podCache.egressLocalPods[podKey]) == 0
								if remoteOnly || !slices.ContainsFunc(podIPs, func(ip net.IP) bool { return utilnet.IsIPv6(ip) == ipv6 }) {
									continue
								}
							}
							status := egressipv1.EgressIPStatusItem{EgressIP: egressIPIP, Node: nodeName}
							statusState := egressStatusStatePending
							if traffic.selective() && traffic.hasDestinations(ipv6) {
								hop := egressIPCache.selectiveStatusNextHop(ni, status)
								if sources := sourcesByHop[hop]; hop != "" && len(sources) > 0 {
									statusState = egressStatusStateRecovered
									podAssignment.recoveredIPs[status] = sources
								}
							}
							podAssignment.egressStatuses.statusMap[status] = statusState
						}
						for ip := range podCache.egressLocalPods[podKey] {
							if podAssignment.servesIP(net.ParseIP(ip)) {
								podCache.recoveredLocalIPs.Insert(ip)
							}
						}
					}

					e.podAssignment.Store(podKey, podState)
					return nil
				}); err != nil {
					return err
				}
			}
			networkPods[networkName] = podCache
		}
	}

	return nil
}

// Local OVN assignments use the gateway where this zone steers the pod.
// Secondary-host assignments use the management port.
func (c egressIPCache) localAssignmentRerouteHops(owner, network string, ipv6, includeGateway bool) (gateway, management string, err error) {
	redirects := c.egressNodeRedirectsCache.cache[network][c.egressLocalNode]
	gatewayHop, managementHop := redirects.v4Gateway, redirects.v4MgtPort
	if ipv6 {
		gatewayHop, managementHop = redirects.v6Gateway, redirects.v6MgtPort
	}
	for address, node := range c.egressIPToAssignedNodes[owner] {
		if node != c.egressLocalNode || utilnet.IsIPv6String(address) != ipv6 {
			continue
		}
		if c.localEgressIPConfig == nil {
			return "", "", fmt.Errorf("cannot validate EgressIP %s steering without interface configuration for node %s", owner, node)
		}
		if util.IsOVNNetwork(c.localEgressIPConfig, net.ParseIP(address)) {
			if includeGateway {
				gateway = gatewayHop
			}
		} else if network == types.DefaultNetworkName {
			management = managementHop
		}
	}
	return gateway, management, nil
}

// This function implements a portion of syncEgressIPs.
// It removes OVN logical router policies used by EgressIPs deleted while ovnkube-controller was down.
// It also removes stale nexthops from router policies used by EgressIPs.
// Upon failure, it may be invoked multiple times in order to avoid a pod restart.
func (e *EgressIPController) syncStaleEgressReroutePolicyOps(cache egressIPCache, include egressIPNetworkFilter, repairs map[string]egressRerouteRepair) ([]ovsdb.Operation, error) {
	var ops []ovsdb.Operation
	// limit Nodes only to egress node(s) for the EgressIP name and address family
	limitToValidEgressNodes := func(eipName string, isIPv6 bool, nodeRedirectCache map[string]redirectIPs) map[string]redirectIPs {
		filteredEgressNodesRedirectsCache := make(map[string]redirectIPs, 0)
		for egressIP, egressNode := range cache.egressIPToAssignedNodes[eipName] {
			if utilnet.IsIPv6String(egressIP) != isIPv6 {
				continue
			}
			if nodeRedirect, ok := nodeRedirectCache[egressNode]; ok {
				filteredEgressNodesRedirectsCache[egressNode] = nodeRedirect
			}
		}
		return filteredEgressNodesRedirectsCache
	}

	for networkName := range cache.networkToRouter {
		if !include(networkName) {
			continue
		}
		network := e.networkManager.GetNetwork(networkName)
		isLayer2 := network != nil && network.TopologyType() == types.Layer2Topology
		egressPodIPsByEgressIP := make(map[string]sets.Set[string], len(cache.egressIPNameToPods))
		for eipName, networks := range cache.egressIPNameToPods {
			data, exists := networks[networkName]
			if !exists {
				continue
			}
			egressPodIPs := sets.New[string]()
			for _, podIPs := range data.egressLocalPods {
				egressPodIPs.Insert(podIPs.UnsortedList()...)
			}
			egressPodIPsByEgressIP[eipName] = egressPodIPs
		}
		// select LRPs scoped to the correct LRP priority, network and EIP name
		var interfaceErr error
		p := func(item *nbdb.LogicalRouterPolicy) bool {
			if !isEgressIPReroutePriority(item.Priority) || item.ExternalIDs[libovsdbops.NetworkKey.String()] != networkName ||
				item.ExternalIDs[libovsdbops.OwnerControllerKey.String()] != e.controllerName ||
				item.ExternalIDs[libovsdbops.OwnerTypeKey.String()] != string(libovsdbops.EgressIPOwnerType) {
				return false
			}
			extractedEgressIPName, podName := getEIPLRPObjK8MetaData(item.ExternalIDs)
			if extractedEgressIPName == "" {
				klog.Errorf("syncStaleEgressReroutePolicy found logical router policy (UUID: %s) with invalid meta data associated with network %s", item.UUID, networkName)
				return true
			}
			eipName := extractedEgressIPName
			egressPodIPs, exists := egressPodIPsByEgressIP[eipName]
			if !exists {
				return true
			}
			podIP := egressPodIPFromMatch(item.Match)
			if podIP == nil {
				klog.Infof("syncStaleEgressReroutePolicy found invalid LRP with broken match with UID %q", item.UUID)
				return true
			}
			pods := cache.egressIPNameToPods[eipName][networkName]
			podKey := strings.Replace(podName, "/", "_", 1)
			local := egressPodIPs.Has(podIP.String())
			selective := cache.trafficMatches[eipName].selective()
			// Match the persisted pod identity before migrating a filtered row to catch-all.
			filtered := selective || strings.Contains(item.Match, " && ")
			if filtered {
				local = pods.egressLocalPods[podKey].Has(podIP.String())
			}
			if !local {
				// A replacement pod can reuse the source IP while the old policy
				// still names the deleted pod.
				if !(networkName == types.DefaultNetworkName || isLayer2) || !pods.egressRemotePods[podKey].Has(podIP.String()) {
					return true
				}
				gateway, management, err := cache.localAssignmentRerouteHops(eipName, networkName, utilnet.IsIPv6(podIP), selective || isLayer2)
				if (filtered || isLayer2) && err != nil {
					interfaceErr = err
					return false
				}
				repair := egressRerouteRepair{updateManagementMark: networkName == types.DefaultNetworkName, managementHop: management}
				if networkName == types.DefaultNetworkName {
					repair.gatewayHop = gateway
				}
				for _, hop := range item.Nexthops {
					if hop != "" && (hop == gateway || hop == management) {
						repair.nextHops = append(repair.nextHops, hop)
					}
				}
				if len(repair.nextHops) == 0 {
					return true
				}
				repairs[item.UUID] = repair
				return false
			}
			networkNodeRedirectCache := limitToValidEgressNodes(eipName, utilnet.IsIPv6(podIP), cache.egressNodeRedirectsCache.cache[networkName])
			if len(networkNodeRedirectCache) == 0 {
				klog.Infof("syncStaleEgressReroutePolicy deleting invalid logical router policy %q because no nodes have an assigned EgressIP of its address family for %s", item.UUID, eipName)
				return true
			}
			if networkName == types.DefaultNetworkName && filtered {
				ipv6 := utilnet.IsIPv6(podIP)
				gateway, management, err := cache.localAssignmentRerouteHops(eipName, networkName, ipv6, true)
				if err != nil {
					interfaceErr = err
					return false
				}
				validHops := sets.New(gateway, management)
				for node, redirects := range networkNodeRedirectCache {
					if node == cache.egressLocalNode {
						continue
					}
					if ipv6 {
						validHops.Insert(redirects.v6TransitSwitch)
					} else {
						validHops.Insert(redirects.v4TransitSwitch)
					}
				}
				validHops.Delete("")
				var nextHops []string
				for _, hop := range item.Nexthops {
					if validHops.Has(hop) {
						nextHops = append(nextHops, hop)
					}
				}
				if len(nextHops) == 0 {
					return true
				}
				repairs[item.UUID] = egressRerouteRepair{nextHops: nextHops, updateManagementMark: true, managementHop: management, gatewayHop: gateway}
				return false
			}
			// Existing next hops are only retained for nodes still assigned to this owner.
			// Missing next hops are added by live reconciliation.
			var validNextHops []string
			for _, nextHop := range item.Nexthops {
				for _, redirects := range networkNodeRedirectCache {
					// FIXME: verify the specific next hop instead of accepting any redirect IP.
					if redirects.containsIP(nextHop) {
						validNextHops = append(validNextHops, nextHop)
						break
					}
				}
			}
			if len(validNextHops) == 0 {
				return true
			}
			if len(validNextHops) != len(item.Nexthops) {
				repairs[item.UUID] = egressRerouteRepair{nextHops: validNextHops}
			}
			return false
		}

		router := cache.networkToRouter[networkName]
		stale, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(e.nbClient, router, p)
		if err != nil {
			return nil, fmt.Errorf("list stale logical router policies on %s for network %s: %w", router, networkName, err)
		}
		if interfaceErr != nil {
			return nil, interfaceErr
		}
		if len(stale) == 0 {
			continue
		}
		ops, err = libovsdbops.DeleteLogicalRouterPoliciesOps(e.nbClient, ops, router, stale...)
		if err != nil {
			return nil, fmt.Errorf("delete stale logical router policies from %s for network %s: %w", router, networkName, err)
		}
		for _, policy := range stale {
			repairs[policy.UUID] = egressRerouteRepair{}
		}
	}
	return ops, nil
}

// This function implements a portion of syncEgressIPs.
// It removes OVN NAT rules used by EgressIPs deleted while ovnkube-controller was down for the default cluster network only.
// Upon failure, it may be invoked multiple times in order to avoid a pod restart. For UDNs, we do not SNAT to the EgressIP
// using OVNs gateway router and in-fact we do not use OVN, but instead we add OVS flows in the external bridge to SNAT to the EgressIP. This is not managed here.
func (e *EgressIPController) syncStaleSNATRulesOps(ops []ovsdb.Operation, egressIPCache egressIPCache, include egressIPNetworkFilter) ([]ovsdb.Operation, sets.Set[string], error) {
	// OVN SNATs are only programmed for the default network.
	if !include(types.DefaultNetworkName) {
		return ops, nil, nil
	}
	var needsLocalEgressConfig bool
	predicate := func(item *nbdb.NAT) bool {
		if item.Type != nbdb.NATTypeSNAT {
			return false
		}
		egressIPMetaData, exists := item.ExternalIDs[libovsdbops.ObjectNameKey.String()]
		if !exists {
			return false
		}
		egressIPMeta := strings.Split(egressIPMetaData, dbIDEIPNamePodDivider)
		if len(egressIPMeta) != 2 {
			klog.Errorf("Found NAT %s with erroneous object name key %s", item.UUID, egressIPMetaData)
			return false
		}
		egressIPName := egressIPMeta[0]
		// check logical IP maps to a valid pod
		parsedPodIP := net.ParseIP(item.LogicalIP)
		if parsedPodIP == nil {
			klog.Errorf("syncStaleSNATRules found invalid logical IP for NAT with UID %q", item.UUID)
			return true
		}
		parsedPodIPStr := parsedPodIP.String()
		cacheEntry := egressIPCache.egressIPNameToPods[egressIPName][types.DefaultNetworkName]
		var matchesPod bool
		selective := item.Match != "" || egressIPCache.trafficMatches[egressIPName].selective()
		if selective {
			// A selective NAT is migrated in place. Its source IP and pod identity must both be current.
			podKey := strings.Replace(egressIPMeta[1], "/", "_", 1)
			matchesPod = cacheEntry.egressLocalPods[podKey].Has(parsedPodIPStr) || cacheEntry.egressRemotePods[podKey].Has(parsedPodIPStr)
		} else {
			egressPodIPs := sets.NewString()
			// since SNATs can be present either if status.Node is managed by this controller
			// or pods are scheduled on this controller's node, we need to check both
			for _, podIPs := range cacheEntry.egressLocalPods {
				egressPodIPs.Insert(podIPs.UnsortedList()...)
			}
			for _, podIPs := range cacheEntry.egressRemotePods {
				egressPodIPs.Insert(podIPs.UnsortedList()...)
			}
			matchesPod = egressPodIPs.Has(parsedPodIPStr)
		}
		if !matchesPod {
			klog.Infof("syncStaleSNATRules will delete %s due to stale pod or logical IP: %v", egressIPName, item)
			return true
		}
		ni := e.networkManager.GetNetwork(types.DefaultNetworkName)
		if ni == nil {
			klog.Errorf("syncStaleSNATRules failed to find default network in networks cache")
			return false
		}
		// The address must still belong to this owner, even if another owner now uses it on the same node.
		node, ok := egressIPCache.egressIPToAssignedNodes[egressIPName][item.ExternalIP]
		if !ok {
			klog.Infof("syncStaleSNATRules found NAT %q without EIP assigned to a Node", item.UUID)
			return true
		}
		// check logical port is set and correspondes to the correct egress node
		if item.LogicalPort == nil || *item.LogicalPort != ni.GetNetworkScopedK8sMgmtIntfName(node) {
			klog.Infof("syncStaleSNATRules found NAT %q with invalid logical port", item.UUID)
			return true
		}
		// The address and node can stay the same when translation moves to the host.
		if selective && node == e.nodeName {
			if egressIPCache.localEgressIPConfig == nil {
				needsLocalEgressConfig = true
				return false
			}
			return !util.IsOVNNetwork(egressIPCache.localEgressIPConfig, net.ParseIP(item.ExternalIP))
		}
		return false
	}

	nats, err := libovsdbops.FindNATsWithPredicate(e.nbClient, predicate)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to sync egress IPs err: %v", err)
	}
	if needsLocalEgressConfig {
		return nil, nil, fmt.Errorf("cannot validate selective SNAT without EgressIP interface configuration for node %s", e.nodeName)
	}

	return e.deleteStaleEgressIPNATsOps(ops, nats)
}

func (e *EgressIPController) deleteStaleEgressIPNATsOps(ops []ovsdb.Operation, nats []*nbdb.NAT) ([]ovsdb.Operation, sets.Set[string], error) {
	var err error
	if len(nats) == 0 {
		// No stale nat entries to deal with: noop.
		return ops, nil, nil
	}

	natIds := sets.Set[string]{}
	for _, nat := range nats {
		natIds.Insert(nat.UUID)
	}
	p := func(item *nbdb.LogicalRouter) bool {
		return natIds.HasAny(item.Nat...)
	}
	routers, err := libovsdbops.FindLogicalRoutersWithPredicate(e.nbClient, p)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to sync egress IPs, err: %v", err)
	}

	var errors []error
	for _, router := range routers {
		ops, err = libovsdbops.DeleteNATsOps(e.nbClient, ops, router, nats...)
		if err != nil {
			errors = append(errors, fmt.Errorf("error deleting stale NAT from router %s: %v", router.Name, err))
			continue
		}
	}
	if len(errors) > 0 {
		return nil, nil, utilerrors.Join(errors...)
	}
	// The routers length 0 check is needed because some of ovnkube-controller restart unit tests have
	// router object referring to SNAT's UUID string instead of actual UUID (though it may not
	// happen in real scenario). Hence this check is needed to delete those stale SNATs as well.
	if len(routers) == 0 {
		predicate := func(item *nbdb.NAT) bool {
			return natIds.Has(item.UUID)
		}
		ops, err = libovsdbops.DeleteNATsWithPredicateOps(e.nbClient, ops, predicate)
		if err != nil {
			return nil, nil, fmt.Errorf("unable to delete stale SNATs err: %v", err)
		}
	}

	return ops, natIds, nil
}

// generateCacheForEgressIP builds a cache of egressIP name -> podIPs for fast
// access when syncing egress IPs. The Egress IP setup will return a lot of
// atomic items with the same general information repeated across most (egressIP
// name, logical IP defined for that name), hence use a cache to avoid round
// trips to the API server per item. include limits which networks are walked so
// a per-network stale sync does not depend on other networks' state.
func (e *EgressIPController) generateCacheForEgressIP(include egressIPNetworkFilter) (egressIPCache, error) {
	if include == nil {
		include = egressIPAllNetworks
	}
	cache := egressIPCache{}
	namespaces, err := e.watchFactory.GetNamespaces()
	if err != nil {
		return cache, fmt.Errorf("failed to get all namespaces: %v", err)
	}
	nodes, err := e.watchFactory.GetNodes()
	if err != nil {
		return cache, fmt.Errorf("failed to get all nodes: %v", err)
	}
	_, localNodeObserved := e.nodeState.Load(e.nodeName)
	for _, node := range nodes {
		if node.Name == e.nodeName {
			// Cold repair needs the local interfaces to classify persisted filters even with the gate off.
			localNodeObserved = true
			cache.localEgressIPConfig, err = util.GetNodeEIPConfig(node)
			if err != nil {
				klog.V(5).Infof("Unable to classify local EgressIP interfaces on %s: %v", node.Name, err)
			}
			break
		}
	}
	// network name -> node name -> redirect IPs
	redirectCache := map[string]map[string]redirectIPs{}
	cache.egressNodeRedirectsCache = nodeNetworkRedirects{redirectCache}
	cache.networkToRouter = map[string]string{}
	// build a map of networks -> nodes -> redirect IP
	for _, namespace := range namespaces {
		ni, err := e.networkManager.GetActiveNetworkForNamespace(namespace.Name)
		if err != nil {
			klog.Errorf("Failed to get active network for namespace %s, stale objects may remain: %v", namespace.Name, err)
			continue
		}
		if ni == nil {
			klog.V(5).Infof("Skipping namespace %s while building egress IP cache: network not active for this controller", namespace.Name)
			continue
		}
		if !include(ni.GetNetworkName()) {
			continue
		}
		// skip if already processed
		if _, ok := redirectCache[ni.GetNetworkName()]; ok {
			continue
		}
		redirectCache[ni.GetNetworkName()] = map[string]redirectIPs{}
		routerName := ni.GetNetworkScopedClusterRouterName()
		cache.networkToRouter[ni.GetNetworkName()] = routerName
		for _, node := range nodes {
			r := redirectIPs{}
			mgmtPort := &nbdb.LogicalSwitchPort{Name: ni.GetNetworkScopedK8sMgmtIntfName(node.Name)}
			mgmtPort, err := libovsdbops.GetLogicalSwitchPort(e.nbClient, mgmtPort)
			// return if error is anything other than not found to allow retry
			if err != nil && !errors.Is(err, libovsdbclient.ErrNotFound) {
				return cache, fmt.Errorf("failed to find management port for node %s: %v", node.Name, err)
			}
			// if management port is available, gather the data. If it's not available, OVN constructs that depend on a deleted
			// management port IP will fail and be cleaned up in sync LRPs func.
			if mgmtPort != nil {
				mgmtPortAddresses := mgmtPort.GetAddresses()
				if len(mgmtPortAddresses) == 0 {
					return cache, fmt.Errorf("management switch port %s for node %s does not contain any addresses", ni.GetNetworkScopedK8sMgmtIntfName(node.Name), node.Name)
				}
				// Extract at most one IP per family; entries are "MAC IP [IP ...]"
				for _, macPlusIPs := range mgmtPortAddresses {
					parts := strings.Fields(macPlusIPs)
					if len(parts) < 2 {
						continue // no IPs
					}
					for _, ipStr := range parts[1:] {
						ip := net.ParseIP(ipStr)
						if ip == nil {
							continue
						}
						if utilnet.IsIPv6(ip) {
							if r.v6MgtPort == "" && ip.To16() != nil {
								r.v6MgtPort = ip.String()
							}
						} else {
							if r.v4MgtPort == "" && ip.To4() != nil {
								r.v4MgtPort = ip.String()
							}
						}
					}
				}
			}

			// Layer 2 uses the network's gateway hop even when the egress node is remote.
			if (localNodeObserved && node.Name == e.nodeName) || ni.TopologyType() == types.Layer2Topology {
				if e.v4 {
					if gatewayRouterIP, err := e.getGatewayNextHop(ni, node, false); err != nil {
						klog.V(5).Infof("Unable to retrieve gateway IP for node: %s, protocol is IPv4: err: %v", node.Name, err)
					} else {
						r.v4Gateway = gatewayRouterIP.String()
					}
				}
				if e.v6 {
					if gatewayRouterIP, err := e.getGatewayNextHop(ni, node, true); err != nil {
						klog.V(5).Infof("Unable to retrieve gateway IP for node: %s, protocol is IPv6: err: %v", node.Name, err)
					} else {
						r.v6Gateway = gatewayRouterIP.String()
					}
				}
			} else {
				if e.v4 {
					nextHopIP, err := e.getTransitIP(node.Name, false)
					if err != nil {
						klog.V(5).Infof("Unable to fetch transit switch IPv4 for node %s: %v", node.Name, err)
					} else {
						r.v4TransitSwitch = nextHopIP
					}
				}
				if e.v6 {
					nextHopIP, err := e.getTransitIP(node.Name, true)
					if err != nil {
						klog.V(5).Infof("Unable to fetch transit switch IPv6 for node %s: %v", node.Name, err)
					} else {
						r.v6TransitSwitch = nextHopIP
					}
				}
			}
			redirectCache[ni.GetNetworkName()][node.Name] = r
		}
	}

	// egressIP name -> network name -> cache
	egressIPsCache := make(map[string]map[string]selectedPods)
	cache.egressIPNameToPods = egressIPsCache
	// egressIP name -> nodes where the IPs are assigned
	egressIPNameNodesCache := make(map[string][]string, 0)
	cache.egressIPNameToAssignedNodes = egressIPNameNodesCache
	// egressIP IP -> node name. Assigned node for EIP.
	egressIPIPNodeCache := make(map[string]string, 0)
	cache.egressIPIPToNodeCache = egressIPIPNodeCache
	// egressIP name -> egressIP IP -> node name.
	egressIPToAssignedNodes := make(map[string]map[string]string, 0)
	cache.egressIPToAssignedNodes = egressIPToAssignedNodes
	cache.markCache = make(map[string]string)
	cache.trafficSnapshot, err = e.captureEgressIPTraffic()
	if err != nil {
		return cache, err
	}
	// All owners in this snapshot share the same per-pod selection result.
	selectedTraffic := map[string]map[string]*egressiputil.TrafficConflict{}
	conflicts := make(egressiputil.TrafficConflictCache)
	startupPods := map[string][]*corev1.Pod{}
	for _, egressIP := range cache.trafficSnapshot.owners {
		mark, err := util.ParseEgressIPMark(egressIP.Annotations)
		if err != nil {
			klog.Errorf("Failed to parse EgressIP %s mark: %v", egressIP.Name, err)
		}
		cache.markCache[egressIP.Name] = mark.String()
		egressIPsCache[egressIP.Name] = make(map[string]selectedPods, 0)
		egressIPNameNodesCache[egressIP.Name] = make([]string, 0, len(egressIP.Status.Items))
		egressIPToAssignedNodes[egressIP.Name] = make(map[string]string, 0)
		for _, status := range egressIP.Status.Items {
			eipIP := net.ParseIP(status.EgressIP)
			if eipIP == nil {
				klog.Errorf("Failed to parse EgressIP %s IP %q from status", egressIP.Name, status.EgressIP)
				continue
			}
			egressIPIPNodeCache[eipIP.String()] = status.Node
			egressIPToAssignedNodes[egressIP.Name][eipIP.String()] = status.Node
			if localNodeObserved && status.Node == e.nodeName {
				cache.egressLocalNode = status.Node
			}
			egressIPNameNodesCache[egressIP.Name] = append(egressIPNameNodesCache[egressIP.Name], status.Node)
		}
		selective := egressiputil.HasTrafficSelector(egressIP.Spec)
		ownerNamespaces := namespaces
		var namespaceSelector labels.Selector
		if selective {
			namespaceSelector, err = metav1.LabelSelectorAsSelector(&egressIP.Spec.NamespaceSelector)
		} else {
			ownerNamespaces, err = e.watchFactory.GetNamespacesBySelector(egressIP.Spec.NamespaceSelector)
		}
		if err != nil {
			klog.Errorf("Error building egress IP sync cache, cannot retrieve namespaces for EgressIP: %s, err: %v", egressIP.Name, err)
			continue
		}
		for _, namespace := range ownerNamespaces {
			var pods []*corev1.Pod
			var err error
			if selective {
				if !namespaceSelector.Matches(labels.Set(namespace.Labels)) {
					continue
				}
				// Reuse the pod inputs for enumeration and winner selection across owners.
				var exists bool
				pods, exists = startupPods[namespace.Name]
				if !exists {
					pods, err = e.watchFactory.GetPods(namespace.Name)
					if err == nil {
						startupPods[namespace.Name] = pods
					}
				}
			} else {
				pods, err = e.watchFactory.GetPodsBySelector(namespace.Name, egressIP.Spec.PodSelector)
			}
			if err != nil {
				klog.Errorf("Error building egress IP sync cache, cannot retrieve pods for namespace: %s and egress IP: %s, err: %v", namespace.Name, egressIP.Name, err)
				continue
			}
			ni, err := e.networkManager.GetActiveNetworkForNamespace(namespace.Name)
			if err != nil {
				klog.Errorf("Failed to get active network for namespace %s, skipping sync: %v", namespace.Name, err)
				continue
			}
			if ni == nil {
				klog.V(5).Infof("Skipping namespace %s while building egress IP sync cache: network not active for this controller", namespace.Name)
				continue
			}
			if !include(ni.GetNetworkName()) {
				continue
			}
			_, ok := egressIPsCache[egressIP.Name][ni.GetNetworkName()]
			if !ok {
				egressIPsCache[egressIP.Name][ni.GetNetworkName()] = selectedPods{
					egressLocalPods:  map[string]sets.Set[string]{},
					egressRemotePods: map[string]sets.Set[string]{},
				}
			}
			for _, pod := range pods {
				if selective {
					podKey := getPodKey(pod)
					selected, exists := selectedTraffic[podKey]
					if !exists {
						selected = cache.trafficSnapshot.selection.SelectPodWithCache(pod, namespace.Labels, conflicts)
						selectedTraffic[podKey] = selected
					}
					conflict, eligible := selected[egressIP.Name]
					if !eligible || conflict != nil {
						continue
					}
				}
				if !util.PodNeedsSNAT(pod) {
					continue
				}
				if cache.egressLocalNode == "" && !e.isPodScheduledOnLocalNode(pod) {
					continue // don't process anything on controllers that have nothing to do with the pod
				}
				nadKey, err := e.getPodNADKeyForNetwork(ni, pod)
				if err != nil {
					klog.Errorf("Network %s: failed to resolve NAD for pod %s/%s: %v", ni.GetNetworkName(), pod.Namespace, pod.Name, err)
					continue
				}
				podIPs, err := e.getPodIPs(ni, pod, nadKey)
				if err != nil {
					klog.Errorf("Network %s: error build egress IP sync cache, error while trying to get pod %s/%s IPs: %v", ni.GetNetworkName(), pod.Namespace, pod.Name, err)
					continue
				}
				if len(podIPs) == 0 {
					continue
				}
				podKey := getPodKey(pod)
				if e.isPodScheduledOnLocalNode(pod) {
					//
					_, ok := egressIPsCache[egressIP.Name][ni.GetNetworkName()].egressLocalPods[podKey]
					if !ok {
						egressIPsCache[egressIP.Name][ni.GetNetworkName()].egressLocalPods[podKey] = sets.New[string]()
					}
					for _, ipNet := range podIPs {
						egressIPsCache[egressIP.Name][ni.GetNetworkName()].egressLocalPods[podKey].Insert(ipNet.IP.String())
					}
				} else if cache.egressLocalNode != "" {
					// it means this controller owns at least one egress node, but the matched pod is remote
					_, ok := egressIPsCache[egressIP.Name][ni.GetNetworkName()].egressRemotePods[podKey]
					if !ok {
						egressIPsCache[egressIP.Name][ni.GetNetworkName()].egressRemotePods[podKey] = sets.New[string]()
					}
					for _, ipNet := range podIPs {
						egressIPsCache[egressIP.Name][ni.GetNetworkName()].egressRemotePods[podKey].Insert(ipNet.IP.String())
					}
				}
			}
		}
	}

	return cache, nil
}

type EgressIPPatchStatus struct {
	Op    string                    `json:"op"`
	Path  string                    `json:"path"`
	Value egressipv1.EgressIPStatus `json:"value"`
}

// patchReplaceEgressIPStatus performs a replace patch operation of the egress
// IP status by replacing the status with the provided value. This allows us to
// update only the status field, without overwriting any other. This is
// important because processing egress IPs can take a while (when running on a
// public cloud and in the worst case), hence we don't want to perform a full
// object update which risks resetting the EgressIP object's fields to the state
// they had when we started processing the change.
// used for UNIT TESTING only
func (e *EgressIPController) patchReplaceEgressIPStatus(name string, statusItems []egressipv1.EgressIPStatusItem) error {
	klog.Infof("Patching status on EgressIP %s: %v", name, statusItems)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		t := []EgressIPPatchStatus{
			{
				Op:   "replace",
				Path: "/status",
				Value: egressipv1.EgressIPStatus{
					Items: statusItems,
				},
			},
		}
		op, err := json.Marshal(&t)
		if err != nil {
			return fmt.Errorf("error serializing status patch operation: %+v, err: %v", statusItems, err)
		}
		return e.kube.PatchEgressIP(context.TODO(), name, op)
	})
}

func (e *EgressIPController) addEgressNode(node *corev1.Node) error {
	if node == nil {
		return nil
	}
	if node.Name == e.nodeName {
		klog.V(5).Infof("Egress node: %s about to be initialized", node.Name)
		// When the node gets deleted we do not remove this route intentionally because
		// if the node is gone, then the ovn_cluster_router is also gone along with all
		// the routes on it.
		ni := e.networkManager.GetNetwork(types.DefaultNetworkName)
		gatewayIPs, err := udn.GetGWRouterIPs(node, &util.DefaultNetInfo{})
		if err != nil {
			return fmt.Errorf("failed to get default network gateway router join IPs for node %q: %w", node.Name, err)
		}
		if err := libovsdbutil.CreateDefaultRouteToExternal(e.nbClient, ni.GetNetworkScopedClusterRouterName(),
			ni.GetNetworkScopedGWRouterName(node.Name), ni.Subnets(), gatewayIPs); err != nil {
			return fmt.Errorf("failed to create route to external for network %s: %v", ni.GetNetworkName(), err)
		}
	}
	return nil
}

// initClusterEgressPolicies will initialize the default allow policies for
// east<->west traffic. Egress IP is based on routing egress traffic to specific
// egress nodes, we don't want to route any other traffic however and these
// policies will take care of that. Also, we need to initialize the go-routine
// which verifies if egress nodes are ready and reachable, typically if an
// egress node experiences problems we want to move all egress IP assignment
// away from that node elsewhere so that the pods using the egress IP can
// continue to do so without any issues.
func (e *EgressIPController) initClusterEgressPolicies(_ []interface{}) error {
	// Init default network
	defaultNetInfo := e.networkManager.GetNetwork(types.DefaultNetworkName)
	subnets := util.GetAllClusterSubnetsFromEntries(defaultNetInfo.Subnets())
	clusterNodeIPsAddrSetDbIDs, err := e.addressSetManager.EnsureClusterNodeIPsAddressSet(addresssetmanager.ClusterNodeIPsEgressIPBackRef)
	if err != nil {
		return fmt.Errorf("failed to ensure cluster node IP address set for EgressIP: %w", err)
	}
	if err := InitClusterEgressPolicies(e.nbClient, e.addressSetFactory, defaultNetInfo, subnets, e.controllerName, defaultNetInfo.GetNetworkScopedClusterRouterName(), clusterNodeIPsAddrSetDbIDs); err != nil {
		return fmt.Errorf("failed to initialize networks cluster logical router egress policies for the default network: %v", err)
	}

	return e.networkManager.DoWithLock(func(network util.NetInfo) error {
		if network.GetNetworkName() == types.DefaultNetworkName {
			return nil
		}
		subnets = util.GetAllClusterSubnetsFromEntries(network.Subnets())
		if len(subnets) == 0 {
			return nil
		}
		routerName := network.GetNetworkScopedClusterRouterName()
		if err := InitClusterEgressPolicies(e.nbClient, e.addressSetFactory, network, subnets, e.controllerName, routerName, clusterNodeIPsAddrSetDbIDs); err != nil {
			return fmt.Errorf("failed to initialize networks cluster logical router egress policies for network %s: %v", network.GetNetworkName(), err)
		}
		return nil
	})
}

// InitClusterEgressPolicies creates the global no reroute policies and address-sets
// required by the egressIP and egressServices features.
func InitClusterEgressPolicies(nbClient libovsdbclient.Client, addressSetFactory addressset.AddressSetFactory, ni util.NetInfo,
	clusterSubnets []*net.IPNet, controllerName, routerName string, clusterNodeIPsAddrSetDbIDs *libovsdbops.DbObjectIDs) error {
	if len(clusterSubnets) == 0 {
		return nil
	}
	var v4ClusterSubnet, v6ClusterSubnet []*net.IPNet
	for _, subnet := range clusterSubnets {
		if utilnet.IsIPv6CIDR(subnet) {
			v6ClusterSubnet = append(v6ClusterSubnet, subnet)
		} else {
			v4ClusterSubnet = append(v4ClusterSubnet, subnet)
		}
	}
	var v4JoinSubnet, v6JoinSubnet *net.IPNet
	var err error
	if len(v4ClusterSubnet) > 0 {
		if config.Gateway.V4JoinSubnet == "" {
			return fmt.Errorf("network %s: cannot process IPv4 addresses because no IPv4 join subnet is available", ni.GetNetworkName())
		}
		_, v4JoinSubnet, err = net.ParseCIDR(config.Gateway.V4JoinSubnet)
		if err != nil {
			return fmt.Errorf("network %s: failed to parse IPv4 join subnet: %v", ni.GetNetworkName(), err)
		}
	}
	if len(v6ClusterSubnet) > 0 {
		if config.Gateway.V6JoinSubnet == "" {
			return fmt.Errorf("network %s: cannot process IPv6 addresses because no IPv6 join subnet is available", ni.GetNetworkName())
		}
		_, v6JoinSubnet, err = net.ParseCIDR(config.Gateway.V6JoinSubnet)
		if err != nil {
			return fmt.Errorf("network %s: failed to parse IPv6 join subnet: %v", ni.GetNetworkName(), err)
		}
	}
	if err = createDefaultNoReroutePodPolicies(nbClient, ni.GetNetworkName(), controllerName, routerName, v4ClusterSubnet, v6ClusterSubnet); err != nil {
		return fmt.Errorf("failed to create no reroute policies for pods on network %s: %v", ni.GetNetworkName(), err)
	}
	if err = createDefaultNoRerouteServicePolicies(nbClient, ni.GetNetworkName(), controllerName, routerName, v4ClusterSubnet, v6ClusterSubnet,
		v4JoinSubnet, v6JoinSubnet); err != nil {
		return fmt.Errorf("failed to create no reroute policies for services on network %s: %v", ni.GetNetworkName(), err)
	}
	if err = createDefaultNoRerouteReplyTrafficPolicy(nbClient, ni.GetNetworkName(), controllerName, routerName); err != nil {
		return fmt.Errorf("failed to create no reroute reply traffic policy for network %s: %v", ni.GetNetworkName(), err)
	}

	// ensure the address-set for storing nodeIPs exists
	// The address set with controller name 'default' is shared with all networks
	if clusterNodeIPsAddrSetDbIDs == nil {
		return fmt.Errorf("cluster node IP address set DB IDs are required")
	}
	if _, err = addressSetFactory.EnsureAddressSet(clusterNodeIPsAddrSetDbIDs); err != nil {
		return fmt.Errorf("cannot ensure that addressSet %s exists %v", NodeIPAddrSetName, err)
	}

	// ensure the address-set for storing egressIP pods exists
	dbIDs := getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, ni.GetNetworkName(), controllerName)
	_, err = addressSetFactory.EnsureAddressSet(dbIDs)
	if err != nil {
		return fmt.Errorf("cannot ensure that addressSet for egressIP pods %s exists for network %s: %v", EgressIPServedPodsAddrSetName, ni.GetNetworkName(), err)
	}

	// ensure the address-set for storing egressservice pod backends exists
	dbIDs = egresssvc.GetEgressServiceAddrSetDbIDs(controllerName)
	_, err = addressSetFactory.EnsureAddressSet(dbIDs)
	if err != nil {
		return fmt.Errorf("cannot ensure that addressSet for egressService pods %s exists %v", egresssvc.EgressServiceServedPodsAddrSetName, err)
	}

	if !ni.IsDefault() && isEgressIPForUDNSupported() {
		v4, v6 := len(v4ClusterSubnet) > 0, len(v6ClusterSubnet) > 0
		if err = ensureDefaultNoRerouteUDNEnabledSvcPolicies(nbClient, addressSetFactory, ni, controllerName, routerName, v4, v6); err != nil {
			return fmt.Errorf("failed to ensure no reroute for UDN enabled services for network %s: %v", ni.GetNetworkName(), err)
		}
	}
	return nil
}

const (
	egressStatusStatePending   = "pending"
	egressStatusStateRecovered = "recovered"
)

type statusMap map[egressipv1.EgressIPStatusItem]string

type egressStatuses struct {
	// statusMap tracks per EIP status assignment for a pod.
	// Key: egressipv1.EgressIPStatusItem {EgressIP, Node}
	// Values:
	//   ""                      -> applied/reconciled
	//   egressStatusStatePending -> legacy startup entry or unconfirmed write.
	//   egressStatusStateRecovered -> selective startup entry that already contributes to served-pod membership.
	statusMap
}

func (e egressStatuses) contains(potentialStatus egressipv1.EgressIPStatusItem) bool {
	// handle the case where the all of the status fields are populated
	if _, exists := e.statusMap[potentialStatus]; exists {
		return true
	}
	return false
}

// hasStaleEIPStatus checks for stale EIP status entries already in cache.
// This addresses the race condition where an EIP is reassigned to a different node
// but the cache still contains the old assignment, leading to stale SNAT/LRP entries.
func (e egressStatuses) hasStaleEIPStatus(potentialStatus egressipv1.EgressIPStatusItem) *egressipv1.EgressIPStatusItem {
	var staleStatus *egressipv1.EgressIPStatusItem
	for status := range e.statusMap {
		if status.EgressIP == potentialStatus.EgressIP &&
			status.Node != potentialStatus.Node {
			staleStatus = &egressipv1.EgressIPStatusItem{EgressIP: status.EgressIP, Node: status.Node}
			break
		}
	}
	return staleStatus
}

func (e egressStatuses) delete(deleteStatus egressipv1.EgressIPStatusItem) {
	delete(e.statusMap, deleteStatus)
}

// podAssignmentState keeps track of which egressIP object is serving
// the related pod.
// Selective owners coexist with each other and at most one catch-all owner.
// This is pod-wide bookkeeping; applied state belongs to each owner below.
type podAssignmentState struct {
	// the names of the egressIP objects that are currently serving this pod
	activeEgressIPs map[string]*podEgressIPAssignment

	// list of other egressIP object names that also match this pod but are on standby
	standbyEgressIPNames sets.Set[string]
}

// podEgressIPAssignment records the state applied for one EgressIP owner of a pod.
// Its IPs and network are retained for cleanup when the pod changes or disappears.
type podEgressIPAssignment struct {
	// the list of egressIPs within this egressIP object that are serving this pod

	egressStatuses

	podIPs []net.IP

	// network attached to the pod
	network util.NetInfo

	// traffic retains the configuration used by this owner until its assignment is retired.
	traffic egressTrafficMatches
	// Immutable startup sources by status, derived from surviving reroute hops.
	recoveredIPs map[egressipv1.EgressIPStatusItem]sets.Set[string]
	// Sources that still need membership removal after losing their serving status.
	withdrawnPodIPs []net.IP
}

func (a *podEgressIPAssignment) servesIP(ip net.IP) bool {
	ipv6 := utilnet.IsIPv6(ip)
	if !a.traffic.hasDestinations(ipv6) {
		return false
	}
	for status, state := range a.statusMap {
		if utilnet.IsIPv6String(status.EgressIP) == ipv6 &&
			(state == "" || state == egressStatusStateRecovered && a.recoveredIPs[status].Has(ip.String())) {
			return true
		}
	}
	return false
}

// Clone deep-copies and returns the copied podAssignmentState
func (pas *podAssignmentState) Clone() *podAssignmentState {
	clone := &podAssignmentState{
		activeEgressIPs:      make(map[string]*podEgressIPAssignment, len(pas.activeEgressIPs)),
		standbyEgressIPNames: pas.standbyEgressIPNames.Clone(),
	}
	for name, podAssignment := range pas.activeEgressIPs {
		assignmentClone := &podEgressIPAssignment{
			podIPs:          make([]net.IP, 0, len(podAssignment.podIPs)),
			network:         podAssignment.network,
			traffic:         podAssignment.traffic,
			recoveredIPs:    podAssignment.recoveredIPs,
			withdrawnPodIPs: slices.Clone(podAssignment.withdrawnPodIPs),
		}
		assignmentClone.egressStatuses = egressStatuses{make(map[egressipv1.EgressIPStatusItem]string, len(podAssignment.egressStatuses.statusMap))}
		for k, v := range podAssignment.statusMap {
			assignmentClone.statusMap[k] = v
		}
		assignmentClone.podIPs = append(assignmentClone.podIPs, podAssignment.podIPs...)
		clone.activeEgressIPs[name] = assignmentClone
	}
	return clone
}

// addStandByEgressIPAssignment does the same setup that is done by addPodEgressIPAssignments but for
// the standby egressIP. This must always be called with a lock on podAssignmentState mutex
// This is a special case function called during owner removal, don't use this for normal setup
// Any failure from here will not be retried, it's a corner case undefined behaviour
// must be called with podAssignment lock on podKey
func (e *EgressIPController) addStandByEgressIPAssignment(ni util.NetInfo, podKey string, podStatus *podAssignmentState) error {
	podNamespace, podName := getPodNamespaceAndNameFromKey(podKey)
	pod, err := e.watchFactory.GetPod(podNamespace, podName)
	if err != nil {
		return err
	}
	eipsToAssign := podStatus.standbyEgressIPNames.UnsortedList()
	var eipToAssign string
	var eip *egressipv1.EgressIP
	var mark util.EgressIPMark
	for _, eipName := range eipsToAssign {
		eip, err = e.watchFactory.GetEgressIP(eipName)
		if err != nil {
			klog.Warningf("There seems to be a stale standby egressIP %s for pod %s "+
				"which doesn't exist: %v; removing this standby egressIP from cache...", eipName, podKey, err)
			podStatus.standbyEgressIPNames.Delete(eipName)
			continue
		}
		if isSelectiveEgressIP(eip) {
			// A selector edit can reach the cache before the owner handler.
			// That handler applies selective owners under their own lock.
			podStatus.standbyEgressIPNames.Delete(eipName)
			continue
		}
		eipToAssign = eipName // use the first EIP we find successfully
		if ni.IsUserDefinedNetwork() {
			mark = getEgressIPPktMark(eip.Name, eip.Annotations)
		}
		break
	}
	if eipToAssign == "" {
		klog.Infof("No standby egressIP's found for pod %s", podKey)
		return nil
	}
	// get IPs
	nadKey, err := e.getPodNADKeyForNetwork(ni, pod)
	if err != nil {
		return err
	}
	podIPNets, err := e.getPodIPs(ni, pod, nadKey)
	if err != nil {
		return fmt.Errorf("failed to get pod %s/%s IPs using NAD key %q: %v", pod.Namespace, pod.Name, nadKey, err)
	}
	if len(podIPNets) == 0 {
		return fmt.Errorf("no IP(s) available for pod %s/%s on network %s", pod.Namespace, pod.Name, ni.GetNetworkName())
	}
	// NOTE: We let addPodEgressIPAssignments take care of setting the owner assignment and egressStatuses and removing it from standBy
	err = e.addPodEgressIPAssignments(ni, eip, eip.Status.Items, mark, pod, true, nil)
	if err != nil {
		return fmt.Errorf("failed to add standby pod %s/%s for network %s: %v", pod.Namespace, pod.Name, ni.GetNetworkName(), err)
	}
	return nil
}

// addPodEgressIPAssignment will program OVN with logical router policies
// (routing pod traffic to the egress node) and NAT objects on the egress node
// (SNAT-ing to the egress IP).
// This function should be called with lock on nodeState cache key status.Node and pod.Spec.NodeName
func (e *EgressIPController) addPodEgressIPAssignment(ni util.NetInfo, egressIPName string, status egressipv1.EgressIPStatusItem, mark util.EgressIPMark,
	pod *corev1.Pod, podIPs []*net.IPNet, traffic egressTrafficMatches, applied egressStatuses) (err error) {
	if config.Metrics.EnableScaleMetrics {
		start := time.Now()
		defer func() {
			if err != nil {
				return
			}
			duration := time.Since(start)
			metrics.RecordEgressIPAssign(duration)
		}()
	}
	eIPIP := net.ParseIP(status.EgressIP)
	isLocalEgressNode, loadedEgressNode := e.getNodeLocality(status.Node)
	isLocalPod, loadedPodNode := e.getNodeLocality(pod.Spec.NodeName)
	if traffic.selective() {
		localPod := pod.Spec.NodeName == e.nodeName
		if !localPod && status.Node != e.nodeName {
			return nil
		}
		ipv6 := utilnet.IsIPv6(eIPIP)
		if !slices.ContainsFunc(podIPs, func(ip *net.IPNet) bool { return utilnet.IsIPv6CIDR(ip) == ipv6 }) {
			return nil
		}
		if !loadedEgressNode {
			return fmt.Errorf("cannot program selective EgressIP %s for pod %s/%s before observing egress node %s",
				egressIPName, pod.Namespace, pod.Name, status.Node)
		}
		// Default-network and Layer 2 assignments also steer remote pods in the egress zone.
		if !loadedPodNode && (localPod || isLocalEgressNode && (ni.IsDefault() || ni.TopologyType() == types.Layer2Topology)) {
			return fmt.Errorf("cannot program selective EgressIP %s for pod %s/%s before observing node %s",
				egressIPName, pod.Namespace, pod.Name, pod.Spec.NodeName)
		}
	}
	eNode, err := e.watchFactory.GetNode(status.Node)
	if err != nil {
		return fmt.Errorf("failed to add pod %s/%s because failed to lookup node %s: %v", pod.Namespace, pod.Name,
			pod.Spec.NodeName, err)
	}
	parsedNodeEIPConfig, err := util.GetNodeEIPConfig(eNode)
	if err != nil {
		return fmt.Errorf("failed to get node %s egress IP config: %w", eNode.Name, err)
	}
	isOVNNetwork := util.IsOVNNetwork(parsedNodeEIPConfig, eIPIP)
	nextHopIP, err := e.getNextHop(ni, status.Node, status.EgressIP, egressIPName, isLocalEgressNode, isOVNNetwork)
	if err != nil {
		return fmt.Errorf("failed to determine next hop for pod %s/%s when configuring egress IP %s"+
			" IP %s: %v", pod.Namespace, pod.Name, egressIPName, status.EgressIP, err)
	}
	if nextHopIP == "" {
		return fmt.Errorf("could not calculate the next hop for pod %s/%s when configuring egress IP %s"+
			" IP %s", pod.Namespace, pod.Name, egressIPName, status.EgressIP)
	}
	policyOpsMark := ""
	if ni.IsUserDefinedNetwork() {
		if !mark.IsAvailable() {
			return fmt.Errorf("egressIP %s object must contain a mark for user defined networks", egressIPName)
		}
		policyOpsMark = mark.String()
	}
	// For default network with secondary host interface, set egress ip secondary interface mark in reroute policy
	if ni.IsDefault() && !isOVNNetwork && isLocalEgressNode {
		policyOpsMark = types.EgressIPSecondaryInterfaceMark
	}

	trafficMatch := traffic.match(utilnet.IsIPv6(eIPIP))
	var ops []ovsdb.Operation
	if loadedEgressNode && isLocalEgressNode {
		// create NATs for CDNs only
		// create LRPs with allow action (aka GW policy marks) for L3 and L2 UDNs.
		if isOVNNetwork {
			if ni.IsDefault() {
				ops, err = e.createNATRuleOps(ni, nil, podIPs, status, egressIPName, pod.Namespace, pod.Name, trafficMatch)
				if err != nil {
					return fmt.Errorf("unable to create NAT rule ops for status: %v, err: %v", status, err)
				}

			} else if ni.IsUserDefinedNetwork() && (ni.TopologyType() == types.Layer3Topology ||
				ni.TopologyType() == types.Layer2Topology) {
				ops, err = e.createGWMarkPolicyOps(ni, ops, podIPs, status, policyOpsMark, pod.Namespace, pod.Name, egressIPName, trafficMatch)
				if err != nil {
					return fmt.Errorf("unable to create GW router LRP ops to packet mark pod %s/%s: %v", pod.Namespace, pod.Name, err)
				}
			}
		}
		if ni.IsDefault() && loadedPodNode && !isLocalPod && (!isOVNNetwork || traffic.selective()) {
			// For CDNs, steer remote pods in the egress zone as well: filtered OVN
			// traffic must reach the GR before a secondary-interface catch-all.
			routerName := ni.GetNetworkScopedClusterRouterName()
			ops, err = e.createReroutePolicyOps(ni, ops, podIPs, status, policyOpsMark, egressIPName, nextHopIP, routerName, pod.Namespace, pod.Name, trafficMatch)
			if err != nil {
				return fmt.Errorf("unable to create logical router policy ops %v, err: %v", status, err)
			}
		}
	}

	routerName := ni.GetNetworkScopedClusterRouterName()

	// exec when node is local OR when pods are local or L2 UDN
	// don't add a reroute policy if the egress node towards which we are adding this doesn't exist
	if loadedEgressNode && loadedPodNode {
		if isLocalPod || (isLocalEgressNode && ni.IsUserDefinedNetwork() && ni.TopologyType() == types.Layer2Topology) {
			ops, err = e.createReroutePolicyOps(ni, ops, podIPs, status, policyOpsMark, egressIPName, nextHopIP, routerName, pod.Namespace, pod.Name, trafficMatch)
			if err != nil {
				return fmt.Errorf("unable to create logical router policy ops, err: %v", err)
			}
		}
		if isLocalPod && !traffic.selective() {
			ops, err = e.deleteExternalGWPodSNATOps(ni, ops, pod, podIPs, status, isOVNNetwork)
			if err != nil {
				return err
			}
		}
	}
	// A timed-out transaction may still have installed rules. Keep the status
	// available to conflict cleanup until the transaction is confirmed.
	if traffic.selective() && len(ops) > 0 && !applied.contains(status) {
		applied.statusMap[status] = egressStatusStatePending
	}
	_, err = libovsdbops.TransactAndCheck(e.nbClient, ops)
	if err == nil {
		applied.statusMap[status] = ""
	}
	return err
}

// deletePodEgressIPAssignment deletes the OVN programmed egress IP
// configuration mentioned for addPodEgressIPAssignment.
// This function should be called with lock on nodeState cache key status.Node and pod.Spec.NodeName
func (e *EgressIPController) deletePodEgressIPAssignment(ni util.NetInfo, egressIPName string, status egressipv1.EgressIPStatusItem,
	pod *corev1.Pod, assignment *podEgressIPAssignment, retainedStatuses []egressipv1.EgressIPStatusItem) (err error) {
	if config.Metrics.EnableScaleMetrics {
		start := time.Now()
		defer func() {
			if err != nil {
				return
			}
			duration := time.Since(start)
			metrics.RecordEgressIPUnassign(duration)
		}()
	}
	isLocalEgressNode, loadedEgressNode := e.getNodeLocality(status.Node)
	isLocalPod, loadedPodNode := e.getNodeLocality(pod.Spec.NodeName)
	pruneLocalHops := assignment.traffic.selective() && ni.IsDefault() && status.Node == e.nodeName
	ipv6 := utilnet.IsIPv6String(status.EgressIP)
	sharedNode := slices.ContainsFunc(retainedStatuses, func(other egressipv1.EgressIPStatusItem) bool {
		return other.Node == status.Node && utilnet.IsIPv6String(other.EgressIP) == ipv6
	})
	var nextHopIP string
	var isOVNNetwork bool
	// node may not exist - attempt to retrieve it
	eNode, err := e.watchFactory.GetNode(status.Node)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete pod %s/%s egress IP config because failed to lookup node %s obj: %v", pod.Namespace, pod.Name,
			pod.Spec.NodeName, err)
	}
	if err == nil && !pruneLocalHops {
		eIPIP := net.ParseIP(status.EgressIP)
		parsedEIPConfig, err := util.GetNodeEIPConfig(eNode)
		if err != nil {
			klog.Warningf("Unable to get node %s egress IP config: %v", eNode.Name, err)
		} else {
			isOVNNetwork = util.IsOVNNetwork(parsedEIPConfig, eIPIP)
			nextHopIP, err = e.getNextHop(ni, status.Node, status.EgressIP, egressIPName, isLocalEgressNode, isOVNNetwork)
			if err != nil {
				klog.Warningf("Unable to determine next hop for egress IP %s IP %s assigned to node %s: %v", egressIPName,
					status.EgressIP, status.Node, err)
			}
		}
	}
	routerName := ni.GetNetworkScopedClusterRouterName()
	var ops []ovsdb.Operation
	// For CDN only, add SNATs to support external GW feature
	if ni.IsDefault() && (!loadedPodNode || isLocalPod) {
		ops, err = e.addExternalGWPodSNATOps(ni, nil, pod.Namespace, pod.Name, egressIPName, status, assignment.traffic.selective())
		if err != nil {
			return err
		}
	}
	// Following cases will ensure removal of a pod LRP
	// Case 1 - node where pod is hosted is not known
	// Case 2 - pod is on the local node
	// Case 3 - the local node is the egress node and the pod is attached to layer 2.
	pruneHops := assignment.traffic.selective() && (pruneLocalHops || nextHopIP == "" || sharedNode)
	if pruneHops {
		dbIDs := getEgressIPLRPReRouteDbIDs(egressIPName, pod.Namespace, pod.Name, getEIPIPFamily(ipv6),
			ni.GetNetworkName(), e.controllerName).RemoveIDs(libovsdbops.PriorityKey)
		predicate := libovsdbops.GetPredicate[*nbdb.LogicalRouterPolicy](dbIDs, func(policy *nbdb.LogicalRouterPolicy) bool {
			return policy.Priority == types.EgressIPSelectiveReroutePriority
		})
		ops, err = e.pruneEgressIPNextHops(ni, egressIPName, ops, predicate, retainedStatuses, &status)
		if err != nil {
			return err
		}
	} else if !loadedPodNode || isLocalPod || (isLocalEgressNode && ni.IsUserDefinedNetwork() &&
		ni.TopologyType() == types.Layer2Topology) {
		ops, err = e.deleteReroutePolicyOps(ni, ops, status, egressIPName, nextHopIP, routerName, pod.Namespace, pod.Name)
		if errors.Is(err, libovsdbclient.ErrNotFound) {
			// if the gateway router join IP setup is already gone, then don't count it as error.
			klog.Warningf("Unable to delete logical router policy, err: %v", err)
		} else if err != nil {
			return fmt.Errorf("unable to delete logical router policy, err: %v", err)
		}
	}

	if loadedEgressNode && isLocalEgressNode {
		if ni.IsDefault() && !pruneHops && (!loadedPodNode || !isLocalPod) { // node is deleted (we can't determine locality so we always try and nuke OR pod is remote)
			// For CDNs, remove remote-pod steering for both OVN and secondary-interface owners.
			ops, err = e.deleteReroutePolicyOps(ni, ops, status, egressIPName, nextHopIP, routerName, pod.Namespace, pod.Name)
			if err != nil {
				return fmt.Errorf("unable to delete logical router static route ops %v, err: %v", status, err)
			}
		}
		if ni.IsDefault() {
			ops, err = e.deleteNATRuleOps(ni, ops, status, egressIPName, pod.Namespace, pod.Name)
			if err != nil {
				return fmt.Errorf("unable to delete NAT rule for status: %v, err: %v", status, err)
			}
		} else if !sharedNode && (ni.IsUserDefinedNetwork() && ni.TopologyType() == types.Layer3Topology ||
			ni.TopologyType() == types.Layer2Topology) {
			ops, err = e.deleteGWMarkPolicyOps(ni, ops, status, pod.Namespace, pod.Name, egressIPName)
			if err != nil {
				return fmt.Errorf("unable to create GW router packet mark LRPs delete ops for pod %s/%s: %v", pod.Namespace, pod.Name, err)
			}
		}
	}
	_, err = libovsdbops.TransactAndCheck(e.nbClient, ops)
	if err == nil && pruneHops {
		// Pruning removes the other retiring hops in this family too. Keep
		// their statuses retryable without counting them as serving the pod.
		for applied := range assignment.statusMap {
			if utilnet.IsIPv6String(applied.EgressIP) == ipv6 && !slices.Contains(retainedStatuses, applied) {
				assignment.statusMap[applied] = egressStatusStatePending
			}
		}
	}
	return err
}

// addExternalGWPodSNAT performs the required external GW setup in two particular
// cases:
// - An egress IP matching pod stops matching by means of EgressIP object
// deletion
// - An egress IP matching pod stops matching by means of changed EgressIP
// selector change.
// In both cases we should re-add the external GW setup. We however need to
// guard against a third case, which is: pod deletion, for that it's enough to
// check the informer cache since on pod deletion the event handlers are
// triggered after the update to the informer cache. We should not re-add the
// external GW setup in those cases.
func (e *EgressIPController) addExternalGWPodSNAT(ni util.NetInfo, podNamespace, podName, removedEgressIP string, status egressipv1.EgressIPStatusItem) error {
	ops, err := e.addExternalGWPodSNATOps(ni, nil, podNamespace, podName, removedEgressIP, status, false)
	if err != nil {
		return fmt.Errorf("error creating ops for adding external gw pod snat: %+v", err)
	}
	_, err = libovsdbops.TransactAndCheck(e.nbClient, ops)
	if err != nil {
		return fmt.Errorf("error trasnsacting ops %+v: %v", ops, err)
	}
	return nil
}

// Caller holds the pod lock. A peer catch-all can still own SNAT for this node and family.
func (e *EgressIPController) hasPeerCatchAllForFamily(podKey, removedEgressIP, nodeName string, ipv6 bool) bool {
	state, ok := e.podAssignment.Load(podKey)
	if !ok {
		return false
	}
	for name, assignment := range state.activeEgressIPs {
		if name == removedEgressIP {
			continue
		}
		if assignment.traffic.selective() {
			continue
		}
		for peerStatus := range assignment.statusMap {
			if peerStatus.Node == nodeName && utilnet.IsIPv6String(peerStatus.EgressIP) == ipv6 {
				return true
			}
		}
	}
	return false
}

// addExternalGWPodSNATOps returns ovsdb ops that perform the required external GW setup in two particular
// cases:
// - An egress IP matching pod stops matching by means of EgressIP object
// deletion
// - An egress IP matching pod stops matching by means of changed EgressIP
// selector change.
// In both cases we should re-add the external GW setup. We however need to
// guard against a third case, which is: pod deletion, for that it's enough to
// check the informer cache since on pod deletion the event handlers are
// triggered after the update to the informer cache. We should not re-add the
// external GW setup in those cases.
// This function should be called with the nodeState cache key pod.Spec.NodeName locked.
func (e *EgressIPController) addExternalGWPodSNATOps(ni util.NetInfo, ops []ovsdb.Operation, podNamespace, podName, removedEgressIP string, status egressipv1.EgressIPStatusItem, selective bool) ([]ovsdb.Operation, error) {
	if e.hasPeerCatchAllForFamily(podNamespace+"_"+podName, removedEgressIP, status.Node, utilnet.IsIPv6String(status.EgressIP)) {
		return ops, nil
	}
	if config.Gateway.DisableSNATMultipleGWs {
		pod, err := e.watchFactory.GetPod(podNamespace, podName)
		if err != nil {
			return nil, nil // nothing to do.
		}

		if util.IsPodNetworkAdvertisedAtNode(ni, pod.Spec.NodeName) {
			// network is advertised so don't setup the SNAT
			return ops, nil
		}

		isLocalPod, loadedPodNode := e.getNodeLocality(pod.Spec.NodeName)
		if pod.Spec.NodeName == status.Node && loadedPodNode && isLocalPod && util.PodNeedsSNAT(pod) {
			// if the pod still exists, add snats to->nodeIP (on the node where the pod exists) for these podIPs after deleting the snat to->egressIP
			// NOTE: This needs to be done only if the pod was on the same node as egressNode
			podIPs, err := util.GetPodCIDRsWithFullMask(pod, &util.DefaultNetInfo{}, nil)
			if err != nil {
				return nil, err
			}
			// The other pod family may still have a catch-all after this owner is removed.
			podIPs = slices.DeleteFunc(podIPs, func(ip *net.IPNet) bool {
				return e.hasPeerCatchAllForFamily(getPodKey(pod), removedEgressIP, status.Node, utilnet.IsIPv6CIDR(ip))
			})
			// Selective owners leave node SNAT in place. A former catch-all
			// converted during startup can still need it restored.
			if selective {
				nats, err := libovsdbops.GetRouterNATs(e.nbClient, &nbdb.LogicalRouter{Name: ni.GetNetworkScopedGWRouterName(status.Node)})
				if err != nil {
					return nil, err
				}
				podIPs = slices.DeleteFunc(podIPs, func(ip *net.IPNet) bool {
					return slices.ContainsFunc(nats, func(nat *nbdb.NAT) bool {
						return nat.Type == nbdb.NATTypeSNAT && nat.LogicalIP == ip.IP.String() && nat.LogicalPort == nil && len(nat.ExternalIDs) == 0
					})
				})
				if len(podIPs) == 0 {
					return ops, nil
				}
			}
			extIPs, err := getExternalIPsGR(e.watchFactory, pod.Spec.NodeName)
			if err != nil {
				return nil, err
			}

			isNetworkAdvertised := util.IsPodNetworkAdvertisedAtNode(ni, pod.Spec.NodeName)
			var clusterNodeIPsAddrSetDbIDs *libovsdbops.DbObjectIDs
			if isNetworkAdvertised && !util.IsNoOverlaySNATExemptionNeeded(ni) {
				clusterNodeIPsAddrSetDbIDs, err = e.addressSetManager.EnsureClusterNodeIPsAddressSet(addresssetmanager.ClusterNodeIPsEgressIPBackRef)
				if err != nil {
					return nil, fmt.Errorf("failed to ensure cluster node IP address set for EgressIP: %w", err)
				}
			}
			// Handle each pod IP individually since each IP family needs its own SNAT match
			for _, podIP := range podIPs {
				ipFamily := utilnet.IPv4
				if utilnet.IsIPv6CIDR(podIP) {
					ipFamily = utilnet.IPv6
				}
				snatMatch, err := GetNetworkScopedClusterSubnetSNATMatch(e.nbClient, ni, isNetworkAdvertised, ipFamily, clusterNodeIPsAddrSetDbIDs)
				if err != nil {
					return nil, fmt.Errorf("failed to get SNAT match for node %s for network %s: %w", pod.Spec.NodeName, ni.GetNetworkName(), err)
				}
				ops, err = addOrUpdatePodSNATOps(e.nbClient, ni.GetNetworkScopedGWRouterName(pod.Spec.NodeName), extIPs, []*net.IPNet{podIP}, snatMatch, "", ops)
				if err != nil {
					return nil, err
				}
			}
			klog.V(5).Infof("Adding SNAT on %s since egress node managing %s/%s was the same: %s", pod.Spec.NodeName, pod.Namespace, pod.Name, status.Node)
		}
	}
	return ops, nil
}

// deleteExternalGWPodSNATOps creates ops for the required external GW teardown for the given pod
func (e *EgressIPController) deleteExternalGWPodSNATOps(ni util.NetInfo, ops []ovsdb.Operation, pod *corev1.Pod, podIPs []*net.IPNet, status egressipv1.EgressIPStatusItem, isOVNNetwork bool) ([]ovsdb.Operation, error) {
	if config.Gateway.DisableSNATMultipleGWs && status.Node == pod.Spec.NodeName && isOVNNetwork {
		affectedIPs := util.MatchAllIPNetFamily(utilnet.IsIPv6String(status.EgressIP), podIPs)
		if len(affectedIPs) == 0 {
			return nil, nil // noting to do.
		}
		// remove snats to->nodeIP (from the node where pod exists if that node is also serving
		// as an egress node for this pod) for these podIPs before adding the snat to->egressIP
		extIPs, err := getExternalIPsGR(e.watchFactory, pod.Spec.NodeName)
		if err != nil {
			return nil, err
		}
		ops, err = deletePodSNATOps(e.nbClient, ops, ni.GetNetworkScopedGWRouterName(pod.Spec.NodeName), extIPs, affectedIPs)
		if err != nil {
			return nil, err
		}
	} else if config.Gateway.DisableSNATMultipleGWs {
		// it means the pod host is different from the egressNode that is managing the pod
		klog.V(5).Infof("Not deleting SNAT on %s since egress node managing %s/%s is %s or Egress IP is not SNAT'd by OVN", pod.Spec.NodeName, pod.Namespace, pod.Name, status.Node)
	}
	return ops, nil
}

// getGatewayNextHop determines the next hop for a given Node considering the network topology type
// For layer 3, next hop is gateway routers 'router to join' port IP
// For layer 2, next hop is the node's transit GR IP.
func (e *EgressIPController) getGatewayNextHop(ni util.NetInfo, node *corev1.Node, isIPv6 bool) (net.IP, error) {
	if ni.TopologyType() == types.Layer3Topology {
		return e.getRouterPortIP(types.GWRouterToJoinSwitchPrefix+ni.GetNetworkScopedGWRouterName(node.Name), isIPv6)
	} else if ni.TopologyType() == types.Layer2Topology {
		transitRouterInfo, err := getTransitRouterInfo(ni, node)
		if err != nil {
			return nil, err
		}
		nodeTransitIP, err := util.MatchFirstIPNetFamily(isIPv6, transitRouterInfo.gatewayRouterNets)
		if err != nil {
			return nil, fmt.Errorf("could not find transit router IP of node %v for this family %v: %v", node, isIPv6, err)
		}
		return nodeTransitIP.IP, nil
	}
	return nil, fmt.Errorf("unsupported network topology %s", ni.TopologyType())
}

// getLocalMgmtPortNextHop attempts the given networks local management port. If the information is not available because
// of management port deletion, no error will be returned.
func (e *EgressIPController) getLocalMgmtPortNextHop(ni util.NetInfo, egressNodeName, egressIPName, egressIPIP string, isIPv6 bool) (string, error) {
	mgmtPort := &nbdb.LogicalSwitchPort{Name: ni.GetNetworkScopedK8sMgmtIntfName(egressNodeName)}
	mgmtPort, err := libovsdbops.GetLogicalSwitchPort(e.nbClient, mgmtPort)
	if err != nil && !errors.Is(err, libovsdbclient.ErrNotFound) {
		return "", fmt.Errorf("failed to get next hop IP for secondary host network and egress IP %s for node %s "+
			"because unable to get management port: %v", egressIPName, egressNodeName, err)
	} else if err != nil {
		klog.Warningf("While attempting to get next hop for Egress IP %s (%s), unable to get management switch port: %v",
			egressIPName, egressIPIP, err)
		return "", nil
	}
	allMgmtPortAddresses := mgmtPort.GetAddresses()
	if len(allMgmtPortAddresses) == 0 {
		return "", fmt.Errorf("failed to get next hop IP for secondary host network and egress IP %s for node %s"+
			"because failed to retrieve a MAC and IP address entry from management switch port %s", egressIPName, egressNodeName, mgmtPort.Name)
	}
	// select first MAC & IP(s) entry
	mgmtPortAddresses := strings.Fields(allMgmtPortAddresses[0])
	if len(mgmtPortAddresses) < 2 {
		return "", fmt.Errorf("failed to get next hop IP for secondary host network and egress IP %s for node %s"+
			"because management switch port %s does not contain expected MAC address and one or more IP addresses", egressIPName, egressNodeName, mgmtPort.Name)
	}
	// filter out the MAC address which is always the first entry within the slice
	mgmtPortAddresses = mgmtPortAddresses[1:]
	nextHopIP, err := util.MatchIPStringFamily(isIPv6, mgmtPortAddresses)
	if err != nil {
		return "", fmt.Errorf("failed to find a management port %s IP matching the IP family of the EgressIP: %v", mgmtPort.Name, err)
	}
	return nextHopIP, nil
}

func (e *EgressIPController) getRouterPortIP(portName string, wantsIPv6 bool) (net.IP, error) {
	gatewayIPs, err := libovsdbutil.GetLRPAddrs(e.nbClient, portName)
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve port %s IP(s): %w", portName, err)
	}
	if gatewayIP, err := util.MatchFirstIPNetFamily(wantsIPv6, gatewayIPs); err != nil {
		return nil, fmt.Errorf("failed to find IP for port %s for IP family %v: %v", portName, wantsIPv6, err)
	} else {
		return gatewayIP.IP, nil
	}
}

// ipFamilyName returns IP family name based on the provided flag
func ipFamilyName(isIPv6 bool) string {
	if isIPv6 {
		return string(IPFamilyValueV6)
	}
	return string(IPFamilyValueV4)
}

func (e *EgressIPController) getTransitIP(nodeName string, wantsIPv6 bool) (string, error) {
	// fetch node annotation of the egress node
	node, err := e.watchFactory.GetNode(nodeName)
	if err != nil {
		return "", fmt.Errorf("failed to get node %s: %w", nodeName, err)
	}
	nodeTransitIPs, err := util.ParseNodeTransitSwitchPortAddrs(node)
	if err != nil {
		return "", fmt.Errorf("unable to fetch transit switch IP for node %s: %w", nodeName, err)
	}
	nodeTransitIP, err := util.MatchFirstIPNetFamily(wantsIPv6, nodeTransitIPs)
	if err != nil {
		return "", fmt.Errorf("could not find transit switch IP of node %v for this family %v: %v", node, wantsIPv6, err)
	}
	return nodeTransitIP.IP.String(), nil
}

// getNextHop attempts to determine whether an egress IP should be routed through the Nodes primary network interface (isOVNetwork = true)
// or through a secondary host network (isOVNNetwork = false). If we failed to look up the information required to determine this, an error will be returned
// however if the information to determine the next hop IP doesn't exist, caller must be able to tolerate a empty next hop
// and no error returned. This means we searched successfully but could not find the information required to generate the next hop IP.
func (e *EgressIPController) getNextHop(ni util.NetInfo, egressNodeName, egressIP, egressIPName string, isLocalEgressNode, isOVNNetwork bool) (string, error) {
	isEgressIPv6 := utilnet.IsIPv6String(egressIP)
	egressNode, err := e.watchFactory.GetNode(egressNodeName)
	if err != nil {
		return "", err
	}
	if isLocalEgressNode || ni.TopologyType() == types.Layer2Topology {
		// isOVNNetwork is true when an EgressIP is "assigned" to the Nodes primary interface (breth0). Ext traffic will egress breth0.
		// is OVNNetwork is false when the EgressIP is assigned to a host secondary interface (not breth0). Ext traffic will egress this interface.
		if isOVNNetwork {
			gatewayRouterIP, err := e.getGatewayNextHop(ni, egressNode, isEgressIPv6)
			// return error only when we failed to retrieve the gateway IP. Do not return error when we can never get this IP (gw deleted)
			if err != nil && !errors.Is(err, libovsdbclient.ErrNotFound) {
				return "", fmt.Errorf("unable to retrieve gateway IP for node: %s, protocol is IPv6: %v, err: %w",
					egressNodeName, isEgressIPv6, err)
			} else if err != nil {
				klog.Warningf("While attempting to get next hop for Egress IP %s (%s), unable to get Node %s gateway "+
					"router IP: %v", egressIPName, egressIP, egressNodeName, err)
				return "", nil
			}
			return gatewayRouterIP.String(), nil
		} else {
			// for an egress IP assigned to a host secondary interface, next hop IP is the networks management port IP
			if ni.IsUserDefinedNetwork() {
				return "", fmt.Errorf("egress IP assigned to a host secondary interface for a user defined network (network name %s) is unsupported", ni.GetNetworkName())
			}
			return e.getLocalMgmtPortNextHop(ni, egressNodeName, egressIPName, egressIP, isEgressIPv6)
		}
	}

	nextHopIP, err := e.getTransitIP(egressNodeName, isEgressIPv6)
	if err != nil && !errors.Is(err, libovsdbclient.ErrNotFound) {
		return "", fmt.Errorf("unable to fetch transit switch IP for node %s: %v", egressNodeName, err)
	} else if err != nil {
		klog.Warningf("While attempting to get next hop for Egress IP %s (%s), unable to get transit switch IP: %v",
			egressIPName, egressIP, err)
		return "", nil
	}
	return nextHopIP, nil
}

// createReroutePolicyOps creates an operation that does idempotent updates of the
// LogicalRouterPolicy corresponding to the egressIP status item, according to the
// following update procedure for when EIP is hosted by a OVN network:
// - if the LogicalRouterPolicy does not exist: it adds it by creating the
// reference to it from ovn_cluster_router and specifying the array of nexthops
// to equal [gatewayRouterIP]
// - if the LogicalRouterPolicy does exist: it adds the gatewayRouterIP to the
// array of nexthops
// Updates the filter and any mark supplied by the new nexthop.
// For EIP hosted on secondary host network, logical route policies redirect
// pods to the appropriate management port or transit switch port.
// This function should be called with lock on nodeState cache key status.Node
func (e *EgressIPController) createReroutePolicyOps(ni util.NetInfo, ops []ovsdb.Operation, podIPNets []*net.IPNet, status egressipv1.EgressIPStatusItem,
	mark, egressIPName, nextHopIP, routerName, podNamespace, podName, trafficMatch string) ([]ovsdb.Operation, error) {
	isEgressIPv6 := utilnet.IsIPv6String(status.EgressIP)
	ipFamily := getEIPIPFamily(isEgressIPv6)
	priority := egressIPReroutePriority(trafficMatch)
	options := make(map[string]string)

	if mark != "" {
		addPktMarkToLRPOptions(options, mark)
	}
	dbIDs := getEgressIPLRPReRouteDbIDs(egressIPName, podNamespace, podName, ipFamily, ni.GetNetworkName(), e.controllerName).AddIDs(map[libovsdbops.ExternalIDKey]string{libovsdbops.PriorityKey: fmt.Sprint(priority)})
	// Handle all pod IPs that match the egress IP address family
	var err error
	familyIPs := util.MatchAllIPNetFamily(isEgressIPv6, podIPNets)
	for _, podIPNet := range familyIPs {

		match := egressIPPolicyMatch(podIPNet.IP, trafficMatch, false)
		lrp := nbdb.LogicalRouterPolicy{
			Match:       match,
			Priority:    priority,
			Nexthops:    []string{nextHopIP},
			Action:      nbdb.LogicalRouterPolicyActionReroute,
			ExternalIDs: dbIDs.GetExternalIDs(),
			Options:     options,
		}
		// Insert only this nexthop so concurrent status cleanup cannot be undone.
		fields := []interface{}{&lrp.Match, &lrp.Priority, &lrp.ExternalIDs}
		// An unmarked nexthop must preserve the mark of a local management-port nexthop.
		if mark != "" {
			fields = append(fields, &lrp.Options)
		}
		p := libovsdbops.GetPredicate[*nbdb.LogicalRouterPolicy](dbIDs, func(policy *nbdb.LogicalRouterPolicy) bool {
			return len(familyIPs) == 1 || podIPNet.IP.Equal(egressPodIPFromMatch(policy.Match))
		})
		ops, err = libovsdbops.CreateOrAddNextHopsToLogicalRouterPolicyWithPredicateOps(e.nbClient, ops, routerName, &lrp, p, fields...)
		if err != nil {
			return nil, fmt.Errorf("error creating logical router policy %+v on router %s: %v", lrp, routerName, err)
		}
	}
	return ops, nil
}

// deleteReroutePolicyOps creates an operation that does idempotent updates of the
// LogicalRouterPolicy corresponding to the egressIP object, according to the
// following update procedure:
// - if the LogicalRouterPolicy exist and has the len(nexthops) > 1: it removes
// the specified gatewayRouterIP from nexthops
// - if the LogicalRouterPolicy exist and has the len(nexthops) == 1: it removes
// the LogicalRouterPolicy completely
// if caller fails to find a next hop, we clear the LRPs for that specific Egress IP
// which will break HA momentarily
// This function should be called with lock on nodeState cache key status.Node
func (e *EgressIPController) deleteReroutePolicyOps(ni util.NetInfo, ops []ovsdb.Operation, status egressipv1.EgressIPStatusItem,
	egressIPName, nextHopIP, routerName, podNamespace, podName string) ([]ovsdb.Operation, error) {
	isEgressIPv6 := utilnet.IsIPv6String(status.EgressIP)
	ipFamily := getEIPIPFamily(isEgressIPv6)
	var err error
	// Handle all pod IPs that match the egress IP address family
	dbIDs := getEgressIPLRPReRouteDbIDs(egressIPName, podNamespace, podName, ipFamily, ni.GetNetworkName(), e.controllerName).RemoveIDs(libovsdbops.PriorityKey)
	p := libovsdbops.GetPredicate[*nbdb.LogicalRouterPolicy](dbIDs, func(item *nbdb.LogicalRouterPolicy) bool { return isEgressIPReroutePriority(item.Priority) })
	if nextHopIP != "" {
		ops, err = e.deleteEgressIPNextHopOps(ni, ops, routerName, egressIPName, p, nextHopIP)
		if err != nil {
			return nil, fmt.Errorf("error removing nexthop IP %s from egress ip %s policies on router %s: %v",
				nextHopIP, egressIPName, routerName, err)
		}
	} else {
		klog.Errorf("Caller failed to pass next hop for EgressIP %s and IP %s. Deleting all LRPs. This will break HA momentarily",
			egressIPName, status.EgressIP)
		// since next hop was not found, delete everything to ensure no stale entries however this will break load
		// balancing between hops, but we offer no guarantees except one of the EIPs will work
		ops, err = libovsdbops.DeleteLogicalRouterPolicyWithPredicateOps(e.nbClient, ops, routerName, p)
		if err != nil {
			return nil, fmt.Errorf("failed to create logical router policy delete operations on %s: %v", routerName, err)
		}
	}
	return ops, nil
}

func (e *EgressIPController) createGWMarkPolicyOps(ni util.NetInfo, ops []ovsdb.Operation, podIPNets []*net.IPNet, status egressipv1.EgressIPStatusItem,
	mark, podNamespace, podName, egressIPName, trafficMatch string) ([]ovsdb.Operation, error) {
	isEgressIPv6 := utilnet.IsIPv6String(status.EgressIP)
	routerName := ni.GetNetworkScopedGWRouterName(status.Node)
	options := make(map[string]string)
	var err error
	if mark != "" {
		addPktMarkToLRPOptions(options, mark)
	}
	ipFamilyValue := getEIPIPFamily(isEgressIPv6)
	dbIDs := getEgressIPLRPSNATMarkDbIDs(egressIPName, podNamespace, podName, ipFamilyValue, ni.GetNetworkName(), e.controllerName)
	// Handle all pod IPs that match the egress IP address family
	familyIPs := util.MatchAllIPNetFamily(isEgressIPv6, podIPNets)
	for _, podIPNet := range familyIPs {
		match := egressIPPolicyMatch(podIPNet.IP, trafficMatch, true)
		lrp := nbdb.LogicalRouterPolicy{
			Match:       match,
			Priority:    egressIPMarkPriority(trafficMatch),
			Action:      nbdb.LogicalRouterPolicyActionAllow,
			ExternalIDs: dbIDs.AddIDs(map[libovsdbops.ExternalIDKey]string{libovsdbops.PriorityKey: fmt.Sprint(egressIPMarkPriority(trafficMatch))}).GetExternalIDs(),
			Options:     options,
		}
		p := libovsdbops.GetPredicate[*nbdb.LogicalRouterPolicy](dbIDs.RemoveIDs(libovsdbops.PriorityKey), func(p *nbdb.LogicalRouterPolicy) bool {
			return isEgressIPMarkPriority(p.Priority) && (len(familyIPs) == 1 || podIPNet.IP.Equal(egressPodIPFromMatch(p.Match)))
		})
		ops, err = libovsdbops.CreateOrUpdateLogicalRouterPolicyWithPredicateOps(e.nbClient, ops, routerName, &lrp, p)
		if err != nil {
			return nil, fmt.Errorf("error creating logical router policy %+v create/update ops for packet marking on router %s: %v", lrp, routerName, err)
		}
	}
	return ops, nil
}

func (e *EgressIPController) deleteGWMarkPolicyOps(ni util.NetInfo, ops []ovsdb.Operation, status egressipv1.EgressIPStatusItem,
	podNamespace, podName, egressIPName string) ([]ovsdb.Operation, error) {
	isEgressIPv6 := utilnet.IsIPv6String(status.EgressIP)
	routerName := ni.GetNetworkScopedGWRouterName(status.Node)
	ipFamilyValue := getEIPIPFamily(isEgressIPv6)
	dbIDs := getEgressIPLRPSNATMarkDbIDs(egressIPName, podNamespace, podName, ipFamilyValue, ni.GetNetworkName(), e.controllerName)
	p := libovsdbops.GetPredicate[*nbdb.LogicalRouterPolicy](dbIDs.RemoveIDs(libovsdbops.PriorityKey), func(p *nbdb.LogicalRouterPolicy) bool { return isEgressIPMarkPriority(p.Priority) })
	var err error
	ops, err = libovsdbops.DeleteLogicalRouterPolicyWithPredicateOps(e.nbClient, ops, routerName, p)
	if err != nil {
		return nil, fmt.Errorf("error creating logical router policy delete ops for packet marking on router %s: %v", routerName, err)
	}
	return ops, nil
}

func (e *EgressIPController) deleteGWMarkPolicyForStatusOps(ni util.NetInfo, ops []ovsdb.Operation, status egressipv1.EgressIPStatusItem,
	egressIPName string) ([]ovsdb.Operation, error) {
	isEgressIPv6 := utilnet.IsIPv6String(status.EgressIP)
	routerName := ni.GetNetworkScopedGWRouterName(status.Node)
	ipFamilyValue := getEIPIPFamily(isEgressIPv6)
	predicateIDs := libovsdbops.NewDbObjectIDs(libovsdbops.LogicalRouterPolicyEgressIP, e.controllerName,
		map[libovsdbops.ExternalIDKey]string{
			libovsdbops.IPFamilyKey: string(ipFamilyValue),
			libovsdbops.NetworkKey:  ni.GetNetworkName(),
		})
	lrpExtIDPredicate := libovsdbops.GetPredicate[*nbdb.LogicalRouterPolicy](predicateIDs, nil)
	p := func(item *nbdb.LogicalRouterPolicy) bool {
		return isEgressIPMarkPriority(item.Priority) && lrpExtIDPredicate(item) && strings.HasPrefix(item.ExternalIDs[libovsdbops.ObjectNameKey.String()], egressIPName+dbIDEIPNamePodDivider)
	}
	var err error
	ops, err = libovsdbops.DeleteLogicalRouterPolicyWithPredicateOps(e.nbClient, ops, routerName, p)
	if err != nil {
		return nil, fmt.Errorf("error creating logical router policy delete ops for packet marking on router %s: %v", routerName, err)
	}
	return ops, nil
}

// deleteEgressIPStatusSetup deletes the entire set up in the NB DB for an
// EgressIPStatusItem. The set up in the NB DB gets tagged with the name of the
// EgressIP, hence lookup the LRP and NAT objects which match that as well as
// the attributes of the EgressIPStatusItem. Keep in mind: the LRP should get
// completely deleted once the remaining and last nexthop equals the
// gatewayRouterIP corresponding to the node in the EgressIPStatusItem, else
// just remove the gatewayRouterIP from the list of nexthops
// This function should be called with a lock on e.nodeState status.Node key.
func (e *EgressIPController) deleteEgressIPStatusSetup(ni util.NetInfo, name string, status egressipv1.EgressIPStatusItem) error {
	var ops []ovsdb.Operation
	nextHopIP, err := e.attemptToGetNextHopIP(ni, name, status)
	if err != nil {
		return fmt.Errorf("failed to delete egress IP %s (%s) because unable to determine next hop: %v",
			name, status.EgressIP, err)
	}
	isIPv6 := utilnet.IsIPv6String(status.EgressIP)
	policyPredNextHop := func(item *nbdb.LogicalRouterPolicy) bool {
		hasIPNexthop := false
		for _, nexthop := range item.Nexthops {
			if nexthop == nextHopIP {
				hasIPNexthop = true
				break
			}
		}
		return isEgressIPReroutePriority(item.Priority) && hasIPNexthop &&
			item.ExternalIDs[libovsdbops.NetworkKey.String()] == ni.GetNetworkName() &&
			item.ExternalIDs[libovsdbops.OwnerControllerKey.String()] == e.controllerName &&
			item.ExternalIDs[libovsdbops.OwnerTypeKey.String()] == string(libovsdbops.EgressIPOwnerType) &&
			item.ExternalIDs[libovsdbops.IPFamilyKey.String()] == string(getEIPIPFamily(isIPv6)) &&
			strings.HasPrefix(item.ExternalIDs[libovsdbops.ObjectNameKey.String()], name+dbIDEIPNamePodDivider)
	}

	if nextHopIP != "" {
		router := ni.GetNetworkScopedClusterRouterName()
		ops, err = e.deleteEgressIPNextHopOps(ni, ops, router, name, policyPredNextHop, nextHopIP)
		if err != nil {
			return fmt.Errorf("error removing nexthop IP %s from egress ip %s policies on router %s: %v",
				nextHopIP, name, router, err)
		}
	} else if ops, err = e.ensureOnlyValidNextHops(ni, name, ops); err != nil {
		return err
	}

	isLocalEgressNode, loadedEgressNode := e.getNodeLocality(status.Node)
	if loadedEgressNode && isLocalEgressNode {
		if ni.IsDefault() {
			routerName := ni.GetNetworkScopedGWRouterName(status.Node)
			natPred := func(nat *nbdb.NAT) bool {
				// We should delete NATs only from the status.Node that was passed into this function
				return strings.HasPrefix(nat.ExternalIDs[libovsdbops.ObjectNameKey.String()], name+dbIDEIPNamePodDivider) &&
					nat.ExternalIP == status.EgressIP && nat.LogicalPort != nil &&
					*nat.LogicalPort == ni.GetNetworkScopedK8sMgmtIntfName(status.Node)
			}
			ops, err = libovsdbops.DeleteNATsWithPredicateOps(e.nbClient, ops, natPred)
			if err != nil {
				return fmt.Errorf("error removing egress ip %s nats on router %s: %v", name, routerName, err)
			}
		} else if ni.IsUserDefinedNetwork() {
			if ops, err = e.deleteGWMarkPolicyForStatusOps(ni, ops, status, name); err != nil {
				return fmt.Errorf("failed to delete gateway mark policy: %v", err)
			}
		}
	}

	_, err = libovsdbops.TransactAndCheck(e.nbClient, ops)
	if err != nil {
		return fmt.Errorf("error transacting ops %+v: %v", ops, err)
	}
	return nil
}

func (e *EgressIPController) ensureOnlyValidNextHops(ni util.NetInfo, name string, ops []ovsdb.Operation) ([]ovsdb.Operation, error) {
	// When no nextHopIP is found, This may happen when node object is already deleted.
	// So compare validNextHopIPs associated with current eIP.Status and Nexthops present
	// in the LogicalRouterPolicy, then delete nexthop(s) from LogicalRouterPolicy if
	// it doesn't match with nexthops derived from eIP.Status.
	policyPred := func(item *nbdb.LogicalRouterPolicy) bool {
		return isEgressIPReroutePriority(item.Priority) &&
			strings.HasPrefix(item.ExternalIDs[libovsdbops.ObjectNameKey.String()], name+dbIDEIPNamePodDivider) &&
			item.ExternalIDs[libovsdbops.NetworkKey.String()] == ni.GetNetworkName()
	}
	routerName := ni.GetNetworkScopedClusterRouterName()
	eIP, err := e.watchFactory.GetEgressIP(name)
	if err != nil && !apierrors.IsNotFound(err) {
		return ops, fmt.Errorf("error retrieving EgressIP %s object for updating logical router policy nexthops, err: %w", name, err)
	} else if err != nil && apierrors.IsNotFound(err) {
		// EgressIP object is not found, so delete LRP associated with it.
		ops, err = libovsdbops.DeleteLogicalRouterPolicyWithPredicateOps(e.nbClient, ops, routerName, policyPred)
		if err != nil {
			return ops, fmt.Errorf("error creating ops to remove logical router policy for EgressIP %s from router %s: %v",
				name, routerName, err)
		}
		return ops, nil
	}
	return e.pruneEgressIPNextHops(ni, name, ops, policyPred, eIP.Status.Items, nil)
}

// pruneEgressIPNextHops removes installed hops no longer claimed by the remaining statuses.
// The caller scopes the policies to the owner and, for selective teardown, to the family and pod as needed.
func (e *EgressIPController) pruneEgressIPNextHops(ni util.NetInfo, name string, ops []ovsdb.Operation,
	policyPred func(*nbdb.LogicalRouterPolicy) bool, statuses []egressipv1.EgressIPStatusItem, withdrawn *egressipv1.EgressIPStatusItem) ([]ovsdb.Operation, error) {
	routerName := ni.GetNetworkScopedClusterRouterName()
	reRoutePolicies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(e.nbClient, policyPred)
	if err != nil {
		return ops, fmt.Errorf("error finding logical router policy for EgressIP %s: %v", name, err)
	}
	if len(reRoutePolicies) == 0 {
		return ops, nil
	}
	validNextHopIPs := make(sets.Set[string])
	for _, validStatus := range statuses {
		var nextHopIP string
		var err error
		if withdrawn != nil {
			ipv6 := utilnet.IsIPv6String(validStatus.EgressIP)
			if validStatus == *withdrawn || ipv6 != utilnet.IsIPv6String(withdrawn.EgressIP) {
				continue
			}
			local, _ := e.getNodeLocality(validStatus.Node)
			if !local && ni.TopologyType() != types.Layer2Topology {
				// Remote hops use the transit IP regardless of the node's uplink.
				nextHopIP, err = e.getTransitIP(validStatus.Node, ipv6)
			} else {
				nextHopIP, err = e.attemptToGetNextHopIP(ni, name, validStatus)
			}
			if err == nil && nextHopIP == "" {
				err = fmt.Errorf("no next hop for retained node %s", validStatus.Node)
			}
		} else {
			nextHopIP, err = e.attemptToGetNextHopIP(ni, name, validStatus)
		}
		if err != nil {
			return ops, fmt.Errorf("failed to delete EgressIP %s (%s) because unable to determine next hop: %v",
				name, validStatus.EgressIP, err)
		}
		validNextHopIPs.Insert(nextHopIP)
	}

	if len(validNextHopIPs) == 0 {
		ops, err = libovsdbops.DeleteLogicalRouterPoliciesOps(e.nbClient, ops, routerName, reRoutePolicies...)
		if err != nil {
			return ops, fmt.Errorf("error creating ops to remove logical router policy for EgressIP %s from router %s: %v",
				name, routerName, err)
		}
		return ops, nil
	}
	for _, policy := range reRoutePolicies {
		var staleHops []string
		for _, nextHop := range policy.Nexthops {
			if !validNextHopIPs.Has(nextHop) {
				staleHops = append(staleHops, nextHop)
			}
		}
		if len(staleHops) == 0 {
			continue
		}
		ops, err = e.deleteEgressIPNextHopsOps(ni, ops, routerName, name, []*nbdb.LogicalRouterPolicy{policy}, staleHops...)
		if err != nil {
			return ops, fmt.Errorf("error creating ops to remove stale next hop IPs %v from logical router policy for EgressIP %s from router %s: %v",
				staleHops, name, routerName, err)
		}
	}
	return ops, nil
}

func (e *EgressIPController) deleteEgressIPNextHopOps(ni util.NetInfo, ops []ovsdb.Operation, routerName, owner string,
	predicate func(*nbdb.LogicalRouterPolicy) bool, nextHop string) ([]ovsdb.Operation, error) {
	if !ni.IsDefault() {
		return libovsdbops.DeleteNextHopFromLogicalRouterPoliciesWithPredicateOps(e.nbClient, ops, routerName, predicate, nextHop)
	}
	policies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(e.nbClient, predicate)
	if err != nil {
		return nil, err
	}
	return e.deleteEgressIPNextHopsOps(ni, ops, routerName, owner, policies, nextHop)
}

// Keep the secondary mark only while the policy still uses the management port.
// Mutate just that option in the same transaction as the nexthop removal.
func (e *EgressIPController) deleteEgressIPNextHopsOps(ni util.NetInfo, ops []ovsdb.Operation, routerName, owner string,
	policies []*nbdb.LogicalRouterPolicy, nextHops ...string) ([]ovsdb.Operation, error) {
	if ni.IsDefault() {
		removed := sets.New(nextHops...)
		managementHops := map[bool]string{}
		for _, policy := range policies {
			if policy.Options["pkt_mark"] != types.EgressIPSecondaryInterfaceMark ||
				!slices.ContainsFunc(policy.Nexthops, removed.Has) ||
				removed.HasAll(policy.Nexthops...) {
				continue
			}
			ipv6 := policy.ExternalIDs[libovsdbops.IPFamilyKey.String()] == string(IPFamilyValueV6)
			managementHop, ok := managementHops[ipv6]
			if !ok {
				var err error
				managementHop, err = e.getLocalMgmtPortNextHop(ni, e.nodeName, owner, "", ipv6)
				if err != nil {
					return nil, err
				}
				managementHops[ipv6] = managementHop
			}
			if slices.Contains(policy.Nexthops, managementHop) && !removed.Has(managementHop) {
				continue
			}
			mutations, err := e.nbClient.Where(policy).Mutate(policy, model.Mutation{
				Field:   &policy.Options,
				Mutator: ovsdb.MutateOperationDelete,
				Value:   map[string]string{"pkt_mark": types.EgressIPSecondaryInterfaceMark},
			})
			if err != nil {
				return nil, fmt.Errorf("clear secondary-interface mark on policy %s: %w", policy.UUID, err)
			}
			ops = append(ops, mutations...)
		}
	}
	return libovsdbops.DeleteNextHopsFromLogicalRouterPolicyOps(e.nbClient, ops, routerName, policies, nextHops...)
}

// attemptToGetNextHopIP this function attempts to retrieve nexthops associated with logical router policy for the given
// EgressIP's status. It ensures the following conditions are met.
// 1) When node is not found, then it must return empty nexthop without an error.
// 2) When EgressIP belongs to OVN network and node is local, then it must return node's gateway router IP address.
// 3) When EgressIP belongs to non OVN network and node is local, then it must return node's management port IP address.
// 4) When EgressIP belongs to remote node in interconnect zone, then it return node's transit switch IP address.
func (n *EgressIPController) attemptToGetNextHopIP(ni util.NetInfo, name string, status egressipv1.EgressIPStatusItem) (string, error) {
	isLocalEgressNode, _ := n.getNodeLocality(status.Node)
	eNode, err := n.watchFactory.GetNode(status.Node)
	if err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("unable to get node for Egress IP %s: %v", status.EgressIP, err)
	} else if err != nil {
		klog.Errorf("Node %s is not found for Egress IP %s", status.Node, status.EgressIP)
		return "", nil
	}
	var nextHopIP string
	eIPIP := net.ParseIP(status.EgressIP)
	if eIPConfig, err := util.GetNodeEIPConfig(eNode); err != nil {
		klog.Warningf("Failed to get Egress IP config from node annotation %s: %v", status.Node, err)
	} else {
		isOVNNetwork := util.IsOVNNetwork(eIPConfig, eIPIP)
		nextHopIP, err = n.getNextHop(ni, status.Node, status.EgressIP, name, isLocalEgressNode, isOVNNetwork)
		if err != nil {
			return "", err
		}
	}
	return nextHopIP, nil
}

func (e *EgressIPController) addPodIPsToAddressSet(network string, controller string, addrSetIPs ...net.IP) error {
	dbIDs := getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, network, controller)
	as, err := e.addressSetFactory.GetAddressSet(dbIDs)
	if err != nil {
		return fmt.Errorf("cannot ensure that addressSet %s exists %v", EgressIPServedPodsAddrSetName, err)
	}
	if err := as.AddAddresses(util.StringSlice(addrSetIPs)); err != nil {
		return fmt.Errorf("cannot add egressPodIPs %v from the address set %v: err: %v", addrSetIPs, EgressIPServedPodsAddrSetName, err)
	}
	return nil
}

func (e *EgressIPController) deletePodIPsFromAddressSet(network string, controller string, addrSetIPs ...net.IP) error {
	dbIDs := getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, network, controller)
	as, err := e.addressSetFactory.GetAddressSet(dbIDs)
	if err != nil {
		return fmt.Errorf("cannot ensure that addressSet %s exists %v", EgressIPServedPodsAddrSetName, err)
	}
	if err := as.DeleteAddresses(util.StringSlice(addrSetIPs)); err != nil {
		return fmt.Errorf("cannot delete egressPodIPs %v from the address set %v: err: %v", addrSetIPs, EgressIPServedPodsAddrSetName, err)
	}
	return nil
}

// createDefaultNoRerouteServicePolicies ensures service reachability from the
// host network to any service (except ETP=local) backed by egress IP matching pods
func createDefaultNoRerouteServicePolicies(nbClient libovsdbclient.Client, network, controller, clusterRouter string,
	v4ClusterSubnet, v6ClusterSubnet []*net.IPNet, v4JoinSubnet, v6JoinSubnet *net.IPNet) error {
	for _, v4Subnet := range v4ClusterSubnet {
		if v4JoinSubnet == nil {
			klog.Errorf("Creating no reroute services requires IPv4 join subnet but not found")
			continue
		}
		dbIDs := getEgressIPLRPNoReRoutePodToJoinDbIDs(IPFamilyValueV4, network, controller)
		match := fmt.Sprintf("ip4.src == %s && ip4.dst == %s", v4Subnet.String(), v4JoinSubnet.String())
		if err := createEgressIPLogicalRouterPolicy(nbClient, clusterRouter, match, types.DefaultNoRereoutePriority, nil, dbIDs); err != nil {
			return fmt.Errorf("unable to create IPv4 no-reroute service policies, err: %v", err)
		}
	}
	for _, v6Subnet := range v6ClusterSubnet {
		if v6JoinSubnet == nil {
			klog.Errorf("Creating no reroute services requires IPv6 join subnet but not found")
			continue
		}
		dbIDs := getEgressIPLRPNoReRoutePodToJoinDbIDs(IPFamilyValueV6, network, controller)
		match := fmt.Sprintf("ip6.src == %s && ip6.dst == %s", v6Subnet.String(), v6JoinSubnet.String())
		if err := createEgressIPLogicalRouterPolicy(nbClient, clusterRouter, match, types.DefaultNoRereoutePriority, nil, dbIDs); err != nil {
			return fmt.Errorf("unable to create IPv6 no-reroute service policies, err: %v", err)
		}
	}
	return nil
}

// ensureRouterPoliciesForNetwork is the optimized version of batched ops
// It batches all operations for a single network into one transaction.
// This method is called by l2 and l3 udn controllers on `addUpdateLocalNodeEvent`.
// addressSetManager has its own internal locking for EnsureClusterNodeIPsAddressSet.
// There are no overlapping resources among networks being handled by this method.
func (e *EgressIPController) ensureRouterPoliciesForNetwork(ni util.NetInfo, node *corev1.Node) error {
	e.lockNetwork(ni.GetNetworkName())
	defer e.unlockNetwork(ni.GetNetworkName())

	subnetEntries := ni.Subnets()
	subnets := util.GetAllClusterSubnetsFromEntries(subnetEntries)
	if len(subnets) == 0 {
		return nil
	}

	localNode, err := e.getLocalNodeName()
	if err != nil {
		return err
	}

	routerName := ni.GetNetworkScopedClusterRouterName()

	// Ensure cluster node address sets (shared cluster-wide resource)
	clusterNodeIPsAddrSetDbIDs, err := e.addressSetManager.EnsureClusterNodeIPsAddressSet(addresssetmanager.ClusterNodeIPsEgressIPBackRef)
	if err != nil {
		return fmt.Errorf("failed to ensure cluster node IP address set for EgressIP: %w", err)
	}

	// Build all operations without committing
	ops := []ovsdb.Operation{}

	// 1. Initialize cluster egress policies (batched)
	// These policies are network-scoped (shared by all nodes), not per-node
	ops, err = initClusterEgressPoliciesOps(e.nbClient, e.addressSetFactory, ni, subnets, e.controllerName, routerName, clusterNodeIPsAddrSetDbIDs, ops)
	if err != nil {
		return fmt.Errorf("failed to build cluster egress policies ops for network %s: %v", ni.GetNetworkName(), err)
	}

	clusterNodesAddressSets, err := e.addressSetFactory.GetAddressSet(clusterNodeIPsAddrSetDbIDs)
	if err != nil {
		return fmt.Errorf("cannot ensure that addressSet %s exists %v", NodeIPAddrSetName, err)
	}

	// 2. Ensure default no-reroute node policies (batched)
	ops, err = ensureDefaultNoRerouteNodePoliciesOps(e.nbClient, e.addressSetFactory, ni.GetNetworkName(), routerName,
		e.controllerName, e.v4, e.v6, clusterNodesAddressSets, ops)
	if err != nil {
		return fmt.Errorf("failed to build node policies ops for network %s: %v", ni.GetNetworkName(), err)
	}

	// Commit router and node policy operations under global per-network lock
	if _, err := libovsdbops.TransactAndCheck(e.nbClient, ops); err != nil {
		return fmt.Errorf("failed to commit batched policy operations for network %s: %v", ni.GetNetworkName(), err)
	}

	if ni.TopologyType() == types.Layer3Topology {
		gatewayIPs, err := udn.GetGWRouterIPs(node, ni)
		if err != nil {
			return fmt.Errorf("failed to get %q network gateway router join IPs for node %q, err: %w", ni.GetNetworkName(), node.Name, err)
		}
		if err := libovsdbutil.CreateDefaultRouteToExternal(e.nbClient, routerName,
			ni.GetNetworkScopedGWRouterName(localNode), subnetEntries, gatewayIPs); err != nil {
			return fmt.Errorf("failed to create route to external for network %s: %v", ni.GetNetworkName(), err)
		}
	}

	return nil
}

func (e *EgressIPController) ensureSwitchPoliciesForNode(ni util.NetInfo, nodeName string) error {
	e.lockNetwork(ni.GetNetworkName())
	defer e.unlockNetwork(ni.GetNetworkName())
	ops, err := e.ensureDefaultNoReRouteQosRulesForNode(ni, nodeName, nil)
	if err != nil {
		return fmt.Errorf("failed to ensure no reroute QoS rules for node %s and network %s: %v", nodeName, ni.GetNetworkName(), err)
	}
	if _, err = libovsdbops.TransactAndCheck(e.nbClient, ops); err != nil {
		return fmt.Errorf("unable to ensure default no reroute QoS rules for network %s, err: %v", ni.GetNetworkName(), err)
	}
	return nil
}

// createDefaultNoRerouteReplyTrafficPolicies ensures any traffic which is a response/reply from the egressIP pods
// will not be re-routed to egress-nodes. This ensures EIP can work well with ETP=local
// this policy is ipFamily neutral
func createDefaultNoRerouteReplyTrafficPolicy(nbClient libovsdbclient.Client, network, controller, routerName string) error {
	match := fmt.Sprintf("pkt.mark == %d", types.EgressIPReplyTrafficConnectionMark)
	dbIDs := getEgressIPLRPNoReRouteDbIDs(types.DefaultNoRereoutePriority, ReplyTrafficNoReroute, IPFamilyValue, network, controller)
	if err := createEgressIPLogicalRouterPolicy(nbClient, routerName, match, types.DefaultNoRereoutePriority, nil, dbIDs); err != nil {
		return fmt.Errorf("unable to create no-reroute reply traffic policies, err: %v", err)
	}
	return nil
}

// createDefaultNoReroutePodPolicies ensures egress pods east<->west traffic with regular pods,
// i.e: ensuring that an egress pod can still communicate with a regular pod / service backed by regular pods
func createDefaultNoReroutePodPolicies(nbClient libovsdbclient.Client, network, controller, routerName string, v4ClusterSubnet, v6ClusterSubnet []*net.IPNet) error {
	for _, v4Subnet1 := range v4ClusterSubnet {
		for _, v4Subnet2 := range v4ClusterSubnet {
			match := fmt.Sprintf("ip4.src == %s && ip4.dst == %s", v4Subnet1.String(), v4Subnet2.String())
			dbIDs := getEgressIPLRPNoReRoutePodToPodDbIDs(IPFamilyValueV4, network, controller)
			if err := createEgressIPLogicalRouterPolicy(nbClient, routerName, match, types.DefaultNoRereoutePriority, nil, dbIDs); err != nil {
				return fmt.Errorf("unable to create IPv4 no-reroute pod policies, err: %v", err)
			}
		}
	}
	for _, v6Subnet1 := range v6ClusterSubnet {
		for _, v6Subnet2 := range v6ClusterSubnet {
			match := fmt.Sprintf("ip6.src == %s && ip6.dst == %s", v6Subnet1.String(), v6Subnet2.String())
			dbIDs := getEgressIPLRPNoReRoutePodToPodDbIDs(IPFamilyValueV6, network, controller)
			if err := createEgressIPLogicalRouterPolicy(nbClient, routerName, match, types.DefaultNoRereoutePriority, nil, dbIDs); err != nil {
				return fmt.Errorf("unable to create IPv6 no-reroute pod policies, err: %v", err)
			}
		}
	}

	return nil
}

// createDefaultReRouteQoSRule builds QoS rule ops to be created on every node's switch that let's us
// mark packets that are tracked in conntrack and replies emerging from the pod.
// This mark is then matched on the reroute policies to determine if its a reply packet
// in which case we do not need to reRoute to other nodes and if its a service response it is
// not rerouted since mark will be present.
func createDefaultReRouteQoSRuleOps(nbClient libovsdbclient.Client, addressSetFactory addressset.AddressSetFactory, ops []ovsdb.Operation,
	network, controller string, isIPv4Mode, isIPv6Mode bool) ([]*nbdb.QoS, []ovsdb.Operation, error) {
	// fetch the egressIP pods address-set
	dbIDs := getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, network, controller)
	var as addressset.AddressSet
	var err error
	qoses := []*nbdb.QoS{}
	if as, err = addressSetFactory.GetAddressSet(dbIDs); err != nil {
		return nil, nil, fmt.Errorf("cannot ensure that addressSet %s exists %v", EgressIPServedPodsAddrSetName, err)
	}
	ipv4EgressIPServedPodsAS, ipv6EgressIPServedPodsAS := as.GetASHashNames()
	qosRule := nbdb.QoS{
		Priority:  types.EgressIPRerouteQoSRulePriority,
		Action:    map[string]int{"mark": types.EgressIPReplyTrafficConnectionMark},
		Direction: nbdb.QoSDirectionFromLport,
	}
	if isIPv4Mode {
		// if address set hash name is empty, the address set has yet to be created
		if ipv4EgressIPServedPodsAS == "" {
			return nil, nil, types.NewSuppressedError(fmt.Errorf("failed to fetch IPv4 address set %s hash names", EgressIPServedPodsAddrSetName))
		}
		qosV4Rule := qosRule
		qosV4Rule.Match = fmt.Sprintf(`ip4.src == $%s && ct.trk && ct.rpl`, ipv4EgressIPServedPodsAS)
		qosV4Rule.ExternalIDs = getEgressIPQoSRuleDbIDs(IPFamilyValueV4, network, controller).GetExternalIDs()
		ops, err = libovsdbops.CreateOrUpdateQoSesOps(nbClient, ops, &qosV4Rule)
		if err != nil {
			return nil, nil, fmt.Errorf("cannot create v4 QoS rule ops for egressIP feature on controller %s, %v", controller, err)
		}
		qoses = append(qoses, &qosV4Rule)
	}
	if isIPv6Mode {
		// if address set hash name is empty, the address set has yet to be created
		if ipv6EgressIPServedPodsAS == "" {
			return nil, nil, types.NewSuppressedError(fmt.Errorf("failed to fetch IPv6 address set %s hash names", EgressIPServedPodsAddrSetName))
		}
		qosV6Rule := qosRule
		qosV6Rule.Match = fmt.Sprintf(`ip6.src == $%s && ct.trk && ct.rpl`, ipv6EgressIPServedPodsAS)
		qosV6Rule.ExternalIDs = getEgressIPQoSRuleDbIDs(IPFamilyValueV6, network, controller).GetExternalIDs()
		ops, err = libovsdbops.CreateOrUpdateQoSesOps(nbClient, ops, &qosV6Rule)
		if err != nil {
			return nil, nil, fmt.Errorf("cannot create v6 QoS rule ops for egressIP feature on controller %s, %v", controller, err)
		}
		qoses = append(qoses, &qosV6Rule)
	}
	return qoses, ops, nil
}

func (e *EgressIPController) ensureDefaultNoRerouteQoSRules(nodeName string) error {
	e.lockNetwork(types.DefaultNetworkName)
	defer e.unlockNetwork(types.DefaultNetworkName)
	defaultNetInfo := e.networkManager.GetNetwork(types.DefaultNetworkName)
	var ops []ovsdb.Operation
	ops, err := e.ensureDefaultNoReRouteQosRulesForNode(defaultNetInfo, nodeName, ops)
	if err != nil {
		return fmt.Errorf("failed to process default network: %v", err)
	}
	if _, err := libovsdbops.TransactAndCheck(e.nbClient, ops); err != nil {
		return fmt.Errorf("failed to ensure default network no reroute QoS rules, err: %v", err)
	}

	if err = e.networkManager.DoWithLock(func(network util.NetInfo) error {
		if network.GetNetworkName() == types.DefaultNetworkName {
			return nil
		}
		e.lockNetwork(network.GetNetworkName())
		defer e.unlockNetwork(network.GetNetworkName())
		var networkOps []ovsdb.Operation
		networkOps, err = e.ensureDefaultNoReRouteQosRulesForNode(network, nodeName, networkOps)
		if err != nil {
			return fmt.Errorf("failed to process network %s: %v", network.GetNetworkName(), err)
		}
		if _, err := libovsdbops.TransactAndCheck(e.nbClient, networkOps); err != nil {
			return fmt.Errorf("failed to ensure network %s no reroute QoS rules, err: %v", network.GetNetworkName(), err)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("failed to ensure default no reroute QoS rules: %v", err)
	}
	return nil
}

func (e *EgressIPController) ensureDefaultNoReRouteQosRulesForNode(ni util.NetInfo, nodeName string, ops []ovsdb.Operation) ([]ovsdb.Operation, error) {
	// since this function is called from node update event, let us check
	// libovsdb cache before trying to create insert/update ops so that it
	// doesn't cause no-op construction spams at scale (kubelet sends node
	// update events every 10seconds so we don't want to cause unnecessary
	// no-op transacts that often and lookup is less expensive)
	getQOSForFamily := func(ipFamily egressIPFamilyValue, existingQOSes []*nbdb.QoS) ([]*nbdb.QoS, error) {
		dbIDs := getEgressIPQoSRuleDbIDs(ipFamily, ni.GetNetworkName(), e.controllerName)
		p := libovsdbops.GetPredicate[*nbdb.QoS](dbIDs, nil)
		existingQoSesForIPFamily, err := libovsdbops.FindQoSesWithPredicate(e.nbClient, p)
		if err != nil {
			return nil, fmt.Errorf("failed to find QOS with predicate: %v", err)
		}
		return append(existingQOSes, existingQoSesForIPFamily...), nil
	}
	existingQoSes := make([]*nbdb.QoS, 0, 2)
	var err error
	if e.v4 {
		existingQoSes, err = getQOSForFamily(IPFamilyValueV4, existingQoSes)
		if err != nil {
			return nil, fmt.Errorf("failed to get existing IPv4 QOS rules: %v", err)
		}
	}
	if e.v6 {
		existingQoSes, err = getQOSForFamily(IPFamilyValueV6, existingQoSes)
		if err != nil {
			return nil, fmt.Errorf("failed to get existing IPv6 QOS rules: %v", err)
		}
	}
	qosExists := false
	if e.v4 && e.v6 && len(existingQoSes) == 2 {
		// no need to create QoS Rule ops; already exists; dualstack
		qosExists = true
	}
	if len(existingQoSes) == 1 && ((e.v4 && !e.v6) || (e.v6 && !e.v4)) {
		// no need to create QoS Rule ops; already exists; single stack
		qosExists = true
	}
	if !qosExists {
		existingQoSes, ops, err = createDefaultReRouteQoSRuleOps(e.nbClient, e.addressSetFactory, ops, ni.GetNetworkName(), e.controllerName, e.v4, e.v6)
		if err != nil {
			return nil, fmt.Errorf("cannot create QoS rule ops: %v", err)
		}
	}
	if len(existingQoSes) > 0 {
		nodeSwitchName := ni.GetNetworkScopedSwitchName(nodeName)
		if qosExists {
			// check if these rules were already added to the existing switch or not
			addQoSToSwitch := false
			nodeSwitch, err := libovsdbops.GetLogicalSwitch(e.nbClient, &nbdb.LogicalSwitch{Name: nodeSwitchName})
			if err != nil {
				return nil, fmt.Errorf("cannot fetch switch for node %s: %v", nodeSwitchName, err)
			}
			for _, qos := range existingQoSes {
				if slices.Contains(nodeSwitch.QOSRules, qos.UUID) {
					continue
				} else { // rule doesn't exist on switch; we should update switch
					addQoSToSwitch = true
					break
				}
			}
			if !addQoSToSwitch {
				return ops, nil
			}
		}
		ops, err = libovsdbops.AddQoSesToLogicalSwitchOps(e.nbClient, ops, nodeSwitchName, existingQoSes...)
		if err != nil {
			return nil, fmt.Errorf("failed to add QoS to logical switch %s: %v", nodeSwitchName, err)
		}
	}
	return ops, nil
}

func (e *EgressIPController) ensureDefaultNoRerouteNodePolicies() error {
	clusterNodeIPsAddrSetDbIDs, err := e.addressSetManager.EnsureClusterNodeIPsAddressSet(addresssetmanager.ClusterNodeIPsEgressIPBackRef)
	if err != nil {
		return fmt.Errorf("failed to ensure cluster node IP address set for EgressIP: %w", err)
	}
	clusterNodesAddressSets, err := e.addressSetFactory.GetAddressSet(clusterNodeIPsAddrSetDbIDs)
	if err != nil {
		return fmt.Errorf("cannot ensure that addressSet %s exists %v", NodeIPAddrSetName, err)
	}

	// ensure default network is processed
	e.lockNetwork(types.DefaultNetworkName)
	defer e.unlockNetwork(types.DefaultNetworkName)

	defaultNetInfo := e.networkManager.GetNetwork(types.DefaultNetworkName)
	err = ensureDefaultNoRerouteNodePolicies(e.nbClient, e.addressSetFactory, defaultNetInfo.GetNetworkName(), defaultNetInfo.GetNetworkScopedClusterRouterName(), e.controllerName, clusterNodesAddressSets, e.v4, e.v6)
	if err != nil {
		return fmt.Errorf("failed to ensure default no reroute policies for nodes for default network: %v", err)
	}

	if !isEgressIPForUDNSupported() {
		return nil
	}
	if err = e.networkManager.DoWithLock(func(network util.NetInfo) error {
		if network.GetNetworkName() == types.DefaultNetworkName {
			return nil
		}
		e.lockNetwork(network.GetNetworkName())
		defer e.unlockNetwork(network.GetNetworkName())

		routerName := network.GetNetworkScopedClusterRouterName()

		err := ensureDefaultNoRerouteNodePolicies(e.nbClient, e.addressSetFactory, network.GetNetworkName(), routerName,
			e.controllerName, clusterNodesAddressSets, e.v4, e.v6)
		if err != nil {
			return fmt.Errorf("failed to ensure default no reroute policies for nodes for network %s: %v", network.GetNetworkName(), err)
		}
		return nil
	}); err != nil {
		return err
	}
	return nil
}

// ensureDefaultNoRerouteNodePolicies ensures egress pods east<->west traffic with hostNetwork pods,
// i.e: ensuring that an egress pod can still communicate with a hostNetwork pod / service backed by hostNetwork pods
// without using egressIPs.
// sample: 101 ip4.src == $a12749576804119081385 && ip4.dst == $a11079093880111560446 allow pkt_mark=1008
// All node addresses are listed here to decide which IP family policies are required.
func ensureDefaultNoRerouteNodePolicies(nbClient libovsdbclient.Client, addressSetFactory addressset.AddressSetFactory,
	network, router, controller string, clusterNodesAddressSets addressset.AddressSet, v4, v6 bool) error {
	ipv4ClusterNodeIPAS, ipv6ClusterNodeIPAS := clusterNodesAddressSets.GetASHashNames()

	var as addressset.AddressSet
	var err error
	// fetch the egressIP pods address-set
	dbIDs := getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, network, controller)
	if as, err = addressSetFactory.GetAddressSet(dbIDs); err != nil {
		return fmt.Errorf("cannot ensure that addressSet %s exists %v", EgressIPServedPodsAddrSetName, err)
	}
	ipv4EgressIPServedPodsAS, ipv6EgressIPServedPodsAS := as.GetASHashNames()

	// fetch the egressService pods address-set
	dbIDs = egresssvc.GetEgressServiceAddrSetDbIDs(controller)
	if as, err = addressSetFactory.GetAddressSet(dbIDs); err != nil {
		return fmt.Errorf("cannot ensure that addressSet %s exists %v", egresssvc.EgressServiceServedPodsAddrSetName, err)
	}
	ipv4EgressServiceServedPodsAS, ipv6EgressServiceServedPodsAS := as.GetASHashNames()

	var matchV4, matchV6 string
	// construct the policy match
	if v4 {
		// if address set hash name is empty, the address set has yet to be created
		if ipv4EgressIPServedPodsAS == "" || ipv4EgressServiceServedPodsAS == "" || ipv4ClusterNodeIPAS == "" {
			return types.NewSuppressedError(fmt.Errorf("address set name(s) %s not found %q %q %q", as.GetName(), ipv4EgressServiceServedPodsAS, ipv4EgressServiceServedPodsAS, ipv4ClusterNodeIPAS))
		}
		matchV4 = fmt.Sprintf(`(ip4.src == $%s || ip4.src == $%s) && ip4.dst == $%s`,
			ipv4EgressIPServedPodsAS, ipv4EgressServiceServedPodsAS, ipv4ClusterNodeIPAS)
	}
	if v6 {
		// if address set hash name is empty, the address set has yet to be created
		if ipv6EgressIPServedPodsAS == "" || ipv6EgressServiceServedPodsAS == "" || ipv6ClusterNodeIPAS == "" {
			return types.NewSuppressedError(fmt.Errorf("address set hash name(s) %s not found", as.GetName()))
		}
		matchV6 = fmt.Sprintf(`(ip6.src == $%s || ip6.src == $%s) && ip6.dst == $%s`,
			ipv6EgressIPServedPodsAS, ipv6EgressServiceServedPodsAS, ipv6ClusterNodeIPAS)
	}
	options := map[string]string{"pkt_mark": types.EgressIPNodeConnectionMark}
	// Create global allow policy for node traffic
	if matchV4 != "" {
		dbIDs = getEgressIPLRPNoReRoutePodToNodeDbIDs(IPFamilyValueV4, network, controller)
		if err := createEgressIPLogicalRouterPolicy(nbClient, router, matchV4, types.DefaultNoRereoutePriority, options, dbIDs); err != nil {
			return fmt.Errorf("unable to create IPv4 no-reroute node policies, err: %v", err)
		}
	}

	if matchV6 != "" {
		dbIDs = getEgressIPLRPNoReRoutePodToNodeDbIDs(IPFamilyValueV6, network, controller)
		if err := createEgressIPLogicalRouterPolicy(nbClient, router, matchV6, types.DefaultNoRereoutePriority, options, dbIDs); err != nil {
			return fmt.Errorf("unable to create IPv6 no-reroute node policies, err: %v", err)
		}
	}
	return nil
}

func (e *EgressIPController) getPodNADKeyForNetwork(ni util.NetInfo, pod *corev1.Pod) (string, error) {
	if !ni.IsUserDefinedNetwork() {
		return ni.GetNetworkName(), nil
	}
	nadKeys, err := util.PodNADKeys(pod, ni, e.networkManager.GetNetworkNameForNADKey)
	if err != nil {
		return "", err
	}
	if len(nadKeys) == 0 {
		return "", fmt.Errorf("expected at least one NAD key for pod %s/%s on network %s", pod.Namespace, pod.Name, ni.GetNetworkName())
	}
	if len(nadKeys) > 1 {
		return "", fmt.Errorf("expected one NAD key for pod %s/%s on network %s, got %d", pod.Namespace, pod.Name, ni.GetNetworkName(), len(nadKeys))
	}
	return nadKeys[0], nil
}

func (e *EgressIPController) getPodIPs(ni util.NetInfo, pod *corev1.Pod, nadKey string) ([]*net.IPNet, error) {
	podIPs := make([]*net.IPNet, 0)
	getIPFromIPNetFn := func(podIPNets []*net.IPNet) []*net.IPNet {
		ipNetsCopy := make([]*net.IPNet, 0, len(podIPNets))
		for _, ipNet := range podIPNets {
			ipNetCopy := *ipNet
			ipNetsCopy = append(ipNetsCopy, &ipNetCopy)
		}
		return ipNetsCopy
	}
	if e.isPodScheduledOnLocalNode(pod) {
		// Retrieve the pod's networking configuration from the
		// logicalPortCache. The reason for doing this: a) only normal network
		// pods are placed in this cache, b) once the pod is placed here we know
		// addLogicalPort has finished successfully setting up networking for
		// the pod, so we can proceed with retrieving its IP and deleting the
		// external GW configuration created in addLogicalPort for the pod.
		logicalPort, err := e.logicalPortCache.get(pod, nadKey)
		if err != nil {
			return nil, nil
		}
		// Since the logical switch port cache removes entries only 60 seconds
		// after deletion, its possible that when pod is recreated with the same name
		// within the 60seconds timer, stale info gets used to create SNATs and reroutes
		// for the eip pods. Checking if the expiry is set for the port or not can indicate
		// if the port is scheduled for deletion.
		if !logicalPort.expires.IsZero() {
			klog.Warningf("Stale LSP %s for pod %s/%s found in cache refetching",
				logicalPort.name, pod.Namespace, pod.Name)
			return nil, nil
		}
		podIPs = getIPFromIPNetFn(logicalPort.ips)
	} else { // means this is the egress node's local controller
		if ni.IsDefault() {
			podIPNets, err := util.GetPodCIDRsWithFullMask(pod, ni, nil)
			if err != nil {
				return nil, fmt.Errorf("failed to get pod %s/%s IP: %v", pod.Namespace, pod.Name, err)
			}
			if len(podIPNets) == 0 {
				return nil, fmt.Errorf("failed to get pod %s/%s IPs", pod.Namespace, pod.Name)
			}
			podIPs = getIPFromIPNetFn(podIPNets)
		} else if ni.IsUserDefinedNetwork() {
			podIPNets := util.GetPodCIDRsWithFullMaskOfNetwork(pod, nadKey)
			if len(podIPNets) == 0 {
				return nil, fmt.Errorf("failed to get pod %s/%s IPs", pod.Namespace, pod.Name)
			}
			podIPs = getIPFromIPNetFn(podIPNets)
		}
	}
	return podIPs, nil
}

func createEgressIPLogicalRouterPolicy(nbClient libovsdbclient.Client, clusterRouter, match string, priority int, options map[string]string, dbIDs *libovsdbops.DbObjectIDs) error {
	lrp := nbdb.LogicalRouterPolicy{
		Priority:    priority,
		Action:      nbdb.LogicalRouterPolicyActionAllow,
		Match:       match,
		ExternalIDs: dbIDs.GetExternalIDs(),
		Options:     options,
	}
	p := libovsdbops.GetPredicate[*nbdb.LogicalRouterPolicy](dbIDs, nil)
	externalIDs := dbIDs.GetExternalIDs()
	objectType, ok := externalIDs[libovsdbops.ObjectNameKey.String()]
	if !ok {
		return fmt.Errorf("failed to find Name key for DB ID (%q)", dbIDs.String())
	}
	// if multiple cluster subnets, we will retrieve multiple LRPs if using a predicate generated from DB IDs alone,
	// therefore filter by match and options also only for pod to pod and pod to join LRPs.
	if objectType == string(NoReRoutePodToJoin) || objectType == string(NoReRoutePodToPod) {
		p = libovsdbops.GetPredicate[*nbdb.LogicalRouterPolicy](dbIDs, func(item *nbdb.LogicalRouterPolicy) bool {
			return item.Match == match
		})
	}

	err := libovsdbops.CreateOrUpdateLogicalRouterPolicyWithPredicate(nbClient, clusterRouter, &lrp, p)
	if err != nil {
		return fmt.Errorf("error creating logical router policy %+v on router %s: %v", lrp, clusterRouter, err)
	}
	return nil
}

func (e *EgressIPController) buildSNATFromEgressIPStatus(ni util.NetInfo, podIP net.IP, status egressipv1.EgressIPStatusItem, egressIPName, podNamespace, podName, match string) (*nbdb.NAT, error) {
	logicalIP := &net.IPNet{
		IP:   podIP,
		Mask: util.GetIPFullMask(podIP),
	}
	ipFamily := IPFamilyValueV4
	if utilnet.IsIPv6CIDR(logicalIP) {
		ipFamily = IPFamilyValueV6
	}
	externalIP := net.ParseIP(status.EgressIP)
	logicalPort := ni.GetNetworkScopedK8sMgmtIntfName(status.Node)
	externalIds := getEgressIPNATDbIDs(egressIPName, podNamespace, podName, ipFamily, e.controllerName).GetExternalIDs()
	nat := libovsdbops.BuildSNATWithMatch(&externalIP, logicalIP, logicalPort, externalIds, match)
	if match != "" {
		nat.Priority = types.EgressIPSelectiveNATPriority
	}
	return nat, nil
}

func (e *EgressIPController) createNATRuleOps(ni util.NetInfo, ops []ovsdb.Operation, podIPs []*net.IPNet, status egressipv1.EgressIPStatusItem,
	egressIPName, podNamespace, podName, trafficMatch string) ([]ovsdb.Operation, error) {
	nats := make([]*nbdb.NAT, 0, len(podIPs))
	var nat *nbdb.NAT
	var err error
	for _, podIP := range podIPs {
		if (utilnet.IsIPv6String(status.EgressIP) && utilnet.IsIPv6(podIP.IP)) || (!utilnet.IsIPv6String(status.EgressIP) && !utilnet.IsIPv6(podIP.IP)) {
			nat, err = e.buildSNATFromEgressIPStatus(ni, podIP.IP, status, egressIPName, podNamespace, podName, trafficMatch)
			if err != nil {
				return nil, err
			}
			nats = append(nats, nat)
		}
	}
	gwRouter := &nbdb.LogicalRouter{
		Name: ni.GetNetworkScopedGWRouterName(status.Node),
	}
	ops, err = libovsdbops.CreateOrUpdateNATsOps(e.nbClient, ops, gwRouter, nats...)
	if err != nil {
		return nil, fmt.Errorf("unable to create snat rules, for router: %s, error: %v", gwRouter.Name, err)
	}
	return ops, nil
}

func (e *EgressIPController) deleteNATRuleOps(ni util.NetInfo, ops []ovsdb.Operation, status egressipv1.EgressIPStatusItem,
	egressIPName, podNamespace, podName string) ([]ovsdb.Operation, error) {
	var err error
	filterByIP := func(n *nbdb.NAT) bool {
		return n.ExternalIP == status.EgressIP
	}
	pV4 := libovsdbops.GetPredicate[*nbdb.NAT](getEgressIPNATDbIDs(egressIPName, podNamespace, podName, IPFamilyValueV4, e.controllerName), filterByIP)
	pV6 := libovsdbops.GetPredicate[*nbdb.NAT](getEgressIPNATDbIDs(egressIPName, podNamespace, podName, IPFamilyValueV6, e.controllerName), filterByIP)
	router := &nbdb.LogicalRouter{
		Name: ni.GetNetworkScopedGWRouterName(status.Node),
	}
	ops, err = libovsdbops.DeleteNATsWithPredicateOps(e.nbClient, ops, pV4)
	if err != nil {
		return nil, fmt.Errorf("unable to remove SNAT IPv4 rules for router: %s, error: %v", router.Name, err)
	}
	ops, err = libovsdbops.DeleteNATsWithPredicateOps(e.nbClient, ops, pV6)
	if err != nil {
		return nil, fmt.Errorf("unable to remove SNAT IPv6 rules for router: %s, error: %v", router.Name, err)
	}
	return ops, nil
}

// getNetworkFromPodAssignment attempts to find a pods network from the pod assignment cache. If pod is not found
// in cache or no network set, nil network is return.
// must be called with podAssignment lock on podKey
func (e *EgressIPController) getNetworkFromPodAssignment(podKey, name string) util.NetInfo {
	podState, ok := e.podAssignment.Load(podKey)
	if !ok {
		return nil
	}
	if podAssignment := podState.activeEgressIPs[name]; podAssignment != nil {
		return podAssignment.network
	}
	return nil
}

func ensureDefaultNoRerouteUDNEnabledSvcPolicies(nbClient libovsdbclient.Client, addressSetFactory addressset.AddressSetFactory,
	ni util.NetInfo, controllerName, routerName string, v4, v6 bool) error {
	var err error
	var as addressset.AddressSet
	// fetch the egressIP pods address-set
	dbIDs := getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, ni.GetNetworkName(), controllerName)
	if as, err = addressSetFactory.GetAddressSet(dbIDs); err != nil {
		return fmt.Errorf("cannot ensure that addressSet %s exists %v", EgressIPServedPodsAddrSetName, err)
	}
	ipv4EgressIPServedPodsAS, ipv6EgressIPServedPodsAS := as.GetASHashNames()

	// fetch the egressService pods address-set
	dbIDs = egresssvc.GetEgressServiceAddrSetDbIDs(controllerName)
	if as, err = addressSetFactory.GetAddressSet(dbIDs); err != nil {
		return fmt.Errorf("cannot ensure that addressSet %s exists %v", egresssvc.EgressServiceServedPodsAddrSetName, err)
	}
	ipv4EgressServiceServedPodsAS, ipv6EgressServiceServedPodsAS := as.GetASHashNames()

	dbIDs = udnenabledsvc.GetAddressSetDBIDs()
	var ipv4UDNEnabledSvcAS, ipv6UDNEnabledSvcAS string
	// address set maybe not created immediately
	err = wait.PollUntilContextTimeout(context.Background(), 100*time.Millisecond, 5*time.Second, true, func(_ context.Context) (done bool, err error) {

		as, err := addressSetFactory.GetAddressSet(dbIDs)
		if err != nil {
			klog.V(5).Infof("Failed to get UDN enabled service address set, retrying: %v", err)
			return false, nil
		}
		ipv4UDNEnabledSvcAS, ipv6UDNEnabledSvcAS = as.GetASHashNames()
		if ipv4UDNEnabledSvcAS == "" && ipv6UDNEnabledSvcAS == "" { // only one IP family is required
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("failed to retrieve UDN enabled service address set from NB DB: %v", err)
	}
	// if address set hash name is empty, the address set has yet to be created
	if (v4 && ipv4UDNEnabledSvcAS == "") || (v6 && ipv6UDNEnabledSvcAS == "") {
		return types.NewSuppressedError(fmt.Errorf("failed to retrieve UDN enabled service address set"))
	}
	var matchV4, matchV6 string
	// construct the policy match
	if v4 {
		matchV4 = fmt.Sprintf(`(ip4.src == $%s || ip4.src == $%s) && ip4.dst == $%s`,
			ipv4EgressIPServedPodsAS, ipv4EgressServiceServedPodsAS, ipv4UDNEnabledSvcAS)
	}
	if v6 {
		if ipv6EgressIPServedPodsAS == "" || ipv6EgressServiceServedPodsAS == "" || ipv6UDNEnabledSvcAS == "" {
			return fmt.Errorf("address set hash name(s) %s not found", as.GetName())
		}
		matchV6 = fmt.Sprintf(`(ip6.src == $%s || ip6.src == $%s) && ip6.dst == $%s`,
			ipv6EgressIPServedPodsAS, ipv6EgressServiceServedPodsAS, ipv6UDNEnabledSvcAS)
	}

	// Create global allow policy for UDN enabled service traffic
	if v4 && matchV4 != "" {
		dbIDs = getEgressIPLRPNoReRouteDbIDs(types.DefaultNoRereoutePriority, NoReRouteUDNPodToCDNSvc, IPFamilyValueV4, ni.GetNetworkName(), controllerName)
		if err := createEgressIPLogicalRouterPolicy(nbClient, routerName, matchV4, types.DefaultNoRereoutePriority, nil, dbIDs); err != nil {
			return fmt.Errorf("unable to create IPv4 no-rerouteUDN pod to CDN svc, err: %v", err)
		}
	}

	if v6 && matchV6 != "" {
		dbIDs = getEgressIPLRPNoReRouteDbIDs(types.DefaultNoRereoutePriority, NoReRouteUDNPodToCDNSvc, IPFamilyValueV6, ni.GetNetworkName(), controllerName)
		if err := createEgressIPLogicalRouterPolicy(nbClient, routerName, matchV6, types.DefaultNoRereoutePriority, nil, dbIDs); err != nil {
			return fmt.Errorf("unable to create IPv6 no-reroute UDN pod to CDN svc policies, err: %v", err)
		}
	}
	return nil
}

func getPodKey(pod *corev1.Pod) string {
	return fmt.Sprintf("%s_%s", pod.Namespace, pod.Name)
}

func getPodNamespaceAndNameFromKey(podKey string) (string, string) {
	parts := strings.Split(podKey, "_")
	return parts[0], parts[1]
}

func getEgressIPPktMark(eipName string, annotations map[string]string) util.EgressIPMark {
	var err error
	var mark util.EgressIPMark
	if isEgressIPForUDNSupported() && util.IsEgressIPMarkSet(annotations) {
		mark, err = util.ParseEgressIPMark(annotations)
		if err != nil {
			klog.Errorf("Failed to get EgressIP %s packet mark from annotations: %v", eipName, err)
		}
	}
	return mark
}

func getPodIPFromEIPSNATMarkMatch(match string) string {
	if ip := egressPodIPFromMatch(match); ip != nil {
		return ip.String()
	}
	return ""
}

func getEIPIPFamily(isIPv6 bool) egressIPFamilyValue {
	if isIPv6 {
		return IPFamilyValueV6
	}
	return IPFamilyValueV4
}

func addPktMarkToLRPOptions(options map[string]string, mark string) {
	options["pkt_mark"] = mark
}

func isEgressIPForUDNSupported() bool {
	return util.IsNetworkSegmentationSupportEnabled()
}

func egressPodIPFromMatch(match string) net.IP {
	fields := strings.Fields(match)
	if len(fields) < 3 || (fields[0] != "ip4.src" && fields[0] != "ip6.src") || fields[1] != "==" {
		return nil
	}
	return net.ParseIP(fields[2])
}
