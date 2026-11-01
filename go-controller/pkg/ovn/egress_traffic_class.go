// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	utilnet "k8s.io/utils/net"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	egressipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	trafficv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/egressip"
	utilerrors "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/errors"
)

const egressIPDestinationNetworksPrefix = "egressip-dest-nets-"

// egressTrafficMatches is a resolved owner configuration. Its zero value is catch-all.
// Selective owners have nonempty expressions, including false matches for empty selections.
type egressTrafficMatches struct {
	selector       *metav1.LabelSelector
	addressSetName string
	destinations   []egressip.Destination
	v4             string
	v6             string
}

func (m egressTrafficMatches) sameMatch(other egressTrafficMatches) bool {
	return m.v4 == other.v4 && m.v6 == other.v6 && apiequality.Semantic.DeepEqual(m.selector, other.selector)
}

func (m egressTrafficMatches) selective() bool { return m.v4 != "" || m.v6 != "" }

func (m egressTrafficMatches) hasDestinations(ipv6 bool) bool {
	return slices.ContainsFunc(m.destinations, func(destination egressip.Destination) bool {
		return destination.CIDR.Addr().Is6() == ipv6
	})
}

func (m egressTrafficMatches) match(ipv6 bool) string {
	if ipv6 {
		return m.v6
	}
	return m.v4
}

func getEgressIPDestNetworksAddrSetDbIDs(name, controller string) *libovsdbops.DbObjectIDs {
	return libovsdbops.NewDbObjectIDs(libovsdbops.AddressSetEgressIP, controller, map[libovsdbops.ExternalIDKey]string{
		libovsdbops.ObjectNameKey: egressIPDestinationNetworksPrefix + name,
		libovsdbops.NetworkKey:    "",
	})
}

// Stage immutable destination sets so live rules keep their previous contents until replaced.
func (e *EgressIPController) stageEgressTraffic(eip *egressipv1.EgressIP) error {
	if !egressip.HasTrafficSelector(eip.Spec) || !config.OVNKubernetesFeature.EnableTrafficClass {
		e.trafficMatches.Delete(eip.Name)
		return nil
	}
	classes, err := e.watchFactory.TrafficClassInformer().Lister().List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list TrafficClasses for EgressIP %s: %w", eip.Name, err)
	}
	resolution, err := egressip.ResolveTraffic(eip, classes)
	if err != nil {
		if _, selectorErr := egressip.ParseTrafficSelector(eip.Spec.TrafficSelector); selectorErr == nil {
			return fmt.Errorf("resolve traffic for EgressIP %s: %w", eip.Name, err)
		}
		klog.Errorf("EgressIP %s selects no traffic: %v", eip.Name, err)
	}
	for _, unsupported := range resolution.Unsupported {
		klog.Warningf("EgressIP %s: TrafficClass %s match %d protocol %d is unsupported", eip.Name, unsupported.Class, unsupported.Match, unsupported.Protocol)
	}
	_, err = e.stageEgressTrafficMatches(eip, resolution.Destinations)
	return err
}

func (e *EgressIPController) stageEgressTrafficMatches(owner *egressipv1.EgressIP, destinations []egressip.Destination) (egressTrafficMatches, error) {
	cidrOnly, l4 := egressip.SplitByL4(destinations)
	addresses := make([]string, 0, len(cidrOnly))
	for _, d := range cidrOnly {
		addresses = append(addresses, d.CIDR.String())
	}
	slices.Sort(addresses)
	setName := fmt.Sprintf("%s/%x", owner.Name, sha256.Sum256([]byte(strings.Join(addresses, ","))))
	as, err := e.addressSetFactory.NewAddressSet(getEgressIPDestNetworksAddrSetDbIDs(setName, e.controllerName), addresses)
	if err != nil {
		return egressTrafficMatches{}, fmt.Errorf("create destination address set for EgressIP %s: %w", owner.Name, err)
	}
	v4, v6 := as.GetASHashNames()
	matches := egressTrafficMatches{
		selector:       owner.Spec.TrafficSelector,
		addressSetName: setName,
		destinations:   destinations,
		v4:             buildEgressTrafficMatch(v4, l4, false),
		v6:             buildEgressTrafficMatch(v6, l4, true),
	}
	e.trafficMatches.Store(owner.Name, matches)
	return matches, nil
}

func buildEgressTrafficMatch(addressSet string, l4 []egressip.Destination, ipv6 bool) string {
	clauses := []string{}
	family := ipFamilyName(ipv6)
	if addressSet != "" {
		clauses = append(clauses, fmt.Sprintf("%s.dst == $%s", family, addressSet))
	}
	for _, d := range l4 {
		if d.CIDR.Addr().Is6() != ipv6 {
			continue
		}
		protocol := d.ProtocolName()
		clause := fmt.Sprintf("%s.dst == %s && %s", family, d.CIDR, protocol)
		if d.DestinationPort != (egressip.PortRange{}) {
			clause += " && " + buildPortMatch(protocol+".dst", d.DestinationPort)
		}
		if d.SourcePort != (egressip.PortRange{}) {
			clause += " && " + buildPortMatch(protocol+".src", d.SourcePort)
		}
		clauses = append(clauses, "("+clause+")")
	}
	if len(clauses) == 0 {
		return "0 == 1"
	}
	return "(" + strings.Join(clauses, " || ") + ")"
}

func buildPortMatch(field string, ports egressip.PortRange) string {
	if ports.Start == ports.End {
		return fmt.Sprintf("%s == %d", field, ports.Start)
	}
	return fmt.Sprintf("(%s >= %d && %s <= %d)", field, ports.Start, field, ports.End)
}

// Use the owner that selected this pod for traffic mode too. An informer edit
// can change both selectors before its owner handler acquires the lock.
func (e *EgressIPController) egressTrafficMatchesFor(owner *egressipv1.EgressIP) (egressTrafficMatches, error) {
	current, err := e.watchFactory.GetEgressIP(owner.Name)
	if err != nil {
		return egressTrafficMatches{}, fmt.Errorf("get EgressIP %s for traffic matching: %w", owner.Name, err)
	}
	if !isSelectiveEgressIP(owner) && !isSelectiveEgressIP(current) {
		return egressTrafficMatches{}, nil
	}
	if owner.UID != current.UID || selectiveEgressIPSelectionChanged(owner, current) {
		return egressTrafficMatches{}, fmt.Errorf("selectors for EgressIP %s changed during pod assignment", owner.Name)
	}
	return e.selectiveEgressTrafficMatchesFor(owner.Name)
}

func (e *EgressIPController) selectiveEgressTrafficMatchesFor(name string) (egressTrafficMatches, error) {
	// Disabled selective owners match no traffic while their applied configuration is withdrawn.
	if !config.OVNKubernetesFeature.EnableTrafficClass {
		return egressTrafficMatches{v4: "0 == 1", v6: "0 == 1"}, nil
	}
	value, ok := e.trafficMatches.Load(name)
	if !ok {
		return egressTrafficMatches{}, fmt.Errorf("traffic matches for EgressIP %s are not ready", name)
	}
	return value.(egressTrafficMatches), nil
}

// updatePodEgressIPSelection reports whether this owner may program the pod.
// It retires stale traffic before updating selective or catch-all ownership.
// Caller holds the pod lock; rejected owners must be withdrawn before programming.
// New pod state is initialized by the normal assignment path after IP lookup.
func (e *EgressIPController) updatePodEgressIPSelection(name string, pod *corev1.Pod, traffic egressTrafficMatches, selectionMemo *egressip.PodTrafficSelectionMemo) (bool, error) {
	var selected map[string]*egressip.TrafficConflict
	if traffic.selective() {
		// If the staged match is stale, keep an eligible owner's current assignment.
		var err error
		selected, err = e.selectiveOwnersForPod(pod, name, traffic, selectionMemo)
		if err != nil {
			return false, err
		}
	}
	podKey := getPodKey(pod)
	podState, exists := e.podAssignment.Load(podKey)
	if !exists {
		if !traffic.selective() {
			return true, nil
		}
		conflict, eligible := selected[name]
		return eligible && conflict == nil, nil
	}
	if traffic.selective() {
		// The catch-all slot must pass to a standby even if the new match loses or waits for a peer.
		if applied := podState.activeEgressIPs[name]; applied != nil && !applied.traffic.selective() {
			if err := e.removePodOwner(name, pod, podState, true); err != nil {
				return false, err
			}
		}
		// Keep the owner's live match while a peer still blocks its replacement.
		if eligible, err := e.updateSelectivePodEgressIPSelection(name, pod, podState, traffic, selected); !eligible || err != nil {
			return eligible, err
		}
	}
	// A pod retry may observe a selector edit before the owner's update handler.
	// Retire the old configuration before publishing the replacement snapshot.
	if applied := podState.activeEgressIPs[name]; applied != nil && !applied.traffic.sameMatch(traffic) {
		if err := e.removeRejectedPodOwner(name, pod, podState); err != nil {
			return false, err
		}
	}
	if traffic.selective() {
		return true, nil
	}
	return e.updateCatchAllPodEgressIPSelection(name, pod, podState)
}

// updateCatchAllPodEgressIPSelection keeps one active catch-all and records other
// catch-all owners as standbys. Selective owners do not compete with them.
func (e *EgressIPController) updateCatchAllPodEgressIPSelection(name string, pod *corev1.Pod, podState *podAssignmentState) (bool, error) {
	podKey := getPodKey(pod)
	for peer := range podState.activeEgressIPs {
		if peer == name {
			continue
		}
		if podState.activeEgressIPs[peer].traffic.selective() {
			continue
		}
		// A previously applied catch-all may become standby after restart.
		if err := e.removeRejectedPodOwner(name, pod, podState); err != nil {
			return false, err
		}
		podState.standbyEgressIPNames.Insert(name)
		e.podAssignment.Store(podKey, podState)
		klog.Warningf("EgressIP object %s will not be configured for pod %s "+
			"since another egressIP object %s is serving it", name, podKey, peer)
		e.recorder.Eventf(&corev1.ObjectReference{Kind: "EgressIP", Name: name}, corev1.EventTypeWarning, "UndefinedRequest", "EgressIP object %s will not be configured for pod %s since another egressIP object %s is serving it, this is undefined", name, podKey, peer)
		return false, nil
	}
	return true, nil
}

func (e *EgressIPController) deleteEgressTraffic(name string) error {
	e.trafficMatches.Delete(name)
	return e.pruneEgressTraffic(name)
}

// WatchTrafficClass queues EgressIPs affected by class changes.
func (oc *DefaultNetworkController) WatchTrafficClass() error {
	owners := controller.NewReconciler("egress-ip-traffic-class", &controller.ReconcilerConfig{
		Threadiness: 1,
		MaxAttempts: controller.InfiniteAttempts,
		Reconcile: func(_ context.Context, name string) error {
			return oc.eIPC.reconcileTrafficClassOwner(name)
		},
	})
	// Queue owner names from both versions before either set of labels can be
	// superseded. Retries then resolve against the current class and owner caches.
	enqueue := func(classLabels ...labels.Set) {
		names, err := oc.eIPC.trafficClassOwnerNames(classLabels...)
		if err != nil {
			klog.Error(err)
			return
		}
		for _, name := range names {
			owners.Reconcile(name)
		}
	}
	onAddOrDelete := func(obj interface{}) {
		enqueue(labels.Set(obj.(*trafficv1.TrafficClass).Labels))
	}
	handler, err := oc.watchFactory.AddTrafficClassHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    onAddOrDelete,
		DeleteFunc: onAddOrDelete,
		UpdateFunc: func(old, new interface{}) {
			before, after := old.(*trafficv1.TrafficClass), new.(*trafficv1.TrafficClass)
			if trafficClassChanged(before, after) {
				enqueue(labels.Set(before.Labels), labels.Set(after.Labels))
			}
		},
	}, nil)
	if err != nil {
		controller.Stop(owners)
		return fmt.Errorf("register EgressIP TrafficClass handler: %w", err)
	}
	if err := controller.Start(owners); err != nil {
		oc.watchFactory.RemoveTrafficClassHandler(handler)
		return fmt.Errorf("start EgressIP TrafficClass reconciler: %w", err)
	}
	oc.trafficClassHandler, oc.trafficClassOwners = handler, owners
	return nil
}

func (oc *DefaultNetworkController) stopTrafficClassWatch() {
	if oc.trafficClassHandler != nil {
		oc.watchFactory.RemoveTrafficClassHandler(oc.trafficClassHandler)
		controller.Stop(oc.trafficClassOwners)
	}
}

func trafficClassChanged(old, new *trafficv1.TrafficClass) bool {
	return !labels.Equals(old.Labels, new.Labels) || !apiequality.Semantic.DeepEqual(old.Spec, new.Spec)
}

func (e *EgressIPController) trafficClassOwnerNames(classLabels ...labels.Set) ([]string, error) {
	eips, err := e.watchFactory.GetEgressIPs()
	if err != nil {
		return nil, fmt.Errorf("list EgressIPs for TrafficClass change: %w", err)
	}
	var affected []string
	for _, eip := range eips {
		if !isSelectiveEgressIP(eip) {
			continue
		}
		selector, selectorErr := egressip.ParseTrafficSelector(eip.Spec.TrafficSelector)
		if selectorErr != nil {
			// The condition controller reports invalid selectors on the EgressIP.
			continue
		}
		for _, class := range classLabels {
			if selector.Matches(class) {
				affected = append(affected, eip.Name)
				break
			}
		}
	}
	return affected, nil
}

func (e *EgressIPController) reconcileTrafficClassOwner(name string) error {
	e.lock.RLock()
	var owner *egressipv1.EgressIP
	err := e.egressIPCache.DoWithLock(name, func(name string) error {
		eip, err := e.watchFactory.GetEgressIP(name)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get EgressIP %s for TrafficClass change: %w", name, err)
		}
		if !isSelectiveEgressIP(eip) {
			return nil
		}
		owner = eip
		if err := e.stageEgressTraffic(eip); err != nil {
			return err
		}
		// Reuse applied assignments; the pod path retires only changed or rejected owners.
		if err := e.addEgressIPAssignments(eip, eip.Status.Items, getEgressIPPktMark(eip.Name, eip.Annotations)); err != nil {
			return err
		}
		return e.pruneEgressTraffic(eip.Name)
	})
	e.lock.RUnlock()
	return utilerrors.Join(err, e.enqueueSelectiveEgressIPPods(owner))
}

// Caller holds the EgressIP cache lock.
func (e *EgressIPController) rebuildEgressIPAssignments(new *egressipv1.EgressIP) error {
	if _, err := e.egressTrafficMatchesFor(new); err != nil {
		return err
	}
	if err := e.withdrawObsoleteEgressIPAssignments(new); err != nil {
		return err
	}
	if err := e.addEgressIPAssignments(new, new.Status.Items, getEgressIPPktMark(new.Name, new.Annotations)); err != nil {
		return err
	}
	if new.Spec.TrafficSelector == nil {
		e.trafficMatches.Delete(new.Name)
	}
	// Retry obsolete set cleanup independently of the installed replacement.
	e.networkReconciler.Reconcile(egressIPDestinationSetCleanupKey)
	return nil
}

// Withdraw obsolete workloads and addresses before programming replacements.
// The pod path decides when a selected pod's previous match can be replaced.
func (e *EgressIPController) withdrawObsoleteEgressIPAssignments(owner *egressipv1.EgressIP) error {
	namespaceSelector, err := metav1.LabelSelectorAsSelector(&owner.Spec.NamespaceSelector)
	if err != nil {
		return utilerrors.Join(err, e.withdrawEgressIPAssignments(owner))
	}
	podSelector, err := metav1.LabelSelectorAsSelector(&owner.Spec.PodSelector)
	if err != nil {
		return utilerrors.Join(err, e.withdrawEgressIPAssignments(owner))
	}
	statuses := sets.New(owner.Status.Items...)
	var errs []error
	for _, key := range e.podAssignment.GetKeys() {
		if err := e.podAssignment.DoWithLock(key, func(key string) error {
			state, ok := e.podAssignment.Load(key)
			if !ok || (state.activeEgressIPs[owner.Name] == nil && !state.standbyEgressIPNames.Has(owner.Name)) {
				return nil
			}
			namespace, name := getPodNamespaceAndNameFromKey(key)
			pod, err := e.watchFactory.GetPod(namespace, name)
			if err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			ns, err := e.watchFactory.GetNamespace(namespace)
			if err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			selected := pod != nil && ns != nil && namespaceSelector.Matches(labels.Set(ns.Labels)) && podSelector.Matches(labels.Set(pod.Labels))
			assignment := state.activeEgressIPs[owner.Name]
			if assignment == nil {
				if !selected || isSelectiveEgressIP(owner) {
					state.standbyEgressIPNames.Delete(owner.Name)
				}
				return nil
			}
			retire := !selected || len(statuses) == 0
			var withdrawn []egressipv1.EgressIPStatusItem
			for status := range assignment.statusMap {
				if retire || !statuses.Has(status) {
					withdrawn = append(withdrawn, status)
				}
			}
			if pod == nil {
				pod = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
			}
			if !retire && len(withdrawn) == 0 {
				return e.deleteWithdrawnSelectivePodIPs(state, owner.Name, assignment)
			}
			return e.deletePodEgressIPAssignments(assignment.network, owner.Name, withdrawn, pod, true)
		}); err != nil {
			errs = append(errs, fmt.Errorf("withdraw obsolete EgressIP %s assignment for pod %s: %w", owner.Name, key, err))
		}
	}
	return utilerrors.Join(errs...)
}

// Caller holds the EgressIP cache lock; deleting one owner must preserve all peers.
func (e *EgressIPController) withdrawEgressIPAssignments(owner *egressipv1.EgressIP) error {
	// Include partially applied assignments whose status is no longer in the informer.
	statuses := sets.New(owner.Status.Items...)
	var errs []error
	for _, podKey := range e.podAssignment.GetKeys() {
		if err := e.podAssignment.DoWithLock(podKey, func(podKey string) error {
			state, ok := e.podAssignment.Load(podKey)
			if !ok {
				return nil
			}
			assignment := state.activeEgressIPs[owner.Name]
			if assignment == nil {
				state.standbyEgressIPNames.Delete(owner.Name)
				return nil
			}
			if len(assignment.statusMap) == 0 {
				// A remote match may own only a cache entry. Full withdrawal
				// must release it even though there is no status to delete.
				namespace, name := getPodNamespaceAndNameFromKey(podKey)
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
				return e.deletePodEgressIPAssignments(assignment.network, owner.Name, nil, pod, true)
			}
			for status := range assignment.statusMap {
				statuses.Insert(status)
			}
			return nil
		}); err != nil {
			errs = append(errs, fmt.Errorf("withdraw EgressIP %s for pod %s: %w", owner.Name, podKey, err))
		}
	}
	if err := e.deleteEgressIPAssignments(owner, statuses.UnsortedList()); err != nil {
		errs = append(errs, err)
	}
	return utilerrors.Join(errs...)
}

// egressIPTrafficSnapshot keeps startup selection and dataplane repair on the
// same EgressIP and TrafficClass inputs even if the informers advance.
type egressIPTrafficSnapshot struct {
	owners    []*egressipv1.EgressIP
	selection egressip.PodTrafficSelection
}

func (e *EgressIPController) captureEgressIPTraffic() (egressIPTrafficSnapshot, error) {
	owners, err := e.watchFactory.GetEgressIPs()
	if err != nil {
		return egressIPTrafficSnapshot{}, err
	}
	snapshot := egressIPTrafficSnapshot{owners: owners}
	if config.OVNKubernetesFeature.EnableTrafficClass {
		classes, err := e.watchFactory.TrafficClassInformer().Lister().List(labels.Everything())
		if err != nil {
			return snapshot, fmt.Errorf("list TrafficClasses for EgressIP startup cache: %w", err)
		}
		snapshot.selection, err = egressip.ResolvePodTraffic(owners, classes)
		if err != nil {
			return snapshot, err
		}
	}
	return snapshot, nil
}

func (e *EgressIPController) syncEgressTraffic(snapshot egressIPTrafficSnapshot) (map[string]egressTrafficMatches, error) {
	matches := make(map[string]egressTrafficMatches, len(snapshot.owners))
	for _, owner := range snapshot.owners {
		if !isSelectiveEgressIP(owner) {
			e.trafficMatches.Delete(owner.Name)
			matches[owner.Name] = egressTrafficMatches{}
			continue
		}
		if !config.OVNKubernetesFeature.EnableTrafficClass {
			e.trafficMatches.Delete(owner.Name)
			continue
		}
		traffic, err := e.stageEgressTrafficMatches(owner, snapshot.selection.DestinationsFor(owner.Name))
		if err != nil {
			return nil, err
		}
		matches[owner.Name] = traffic
	}
	return matches, nil
}

// Shared destination sets may still be referenced by networks awaiting stale sync.
// Caller holds the owner's lock, or the exclusive sync lock when sweeping all owners.
func (e *EgressIPController) pruneEgressTraffic(owner string) error {
	var stale []*libovsdbops.DbObjectIDs
	err := e.addressSetFactory.ProcessEachAddressSet(e.controllerName, libovsdbops.AddressSetEgressIP, func(ids *libovsdbops.DbObjectIDs) error {
		name := ids.GetObjectID(libovsdbops.ObjectNameKey)
		if !strings.HasPrefix(name, egressIPDestinationNetworksPrefix) {
			return nil
		}
		setName := strings.TrimPrefix(name, egressIPDestinationNetworksPrefix)
		setOwner, _, _ := strings.Cut(setName, "/")
		if owner != "" && setOwner != owner {
			return nil
		}
		if traffic, ok := e.trafficMatches.Load(setOwner); ok && traffic.(egressTrafficMatches).addressSetName == setName {
			return nil // Preserve the staged set even before any policy references it.
		}
		stale = append(stale, ids)
		return nil
	})
	if err != nil {
		return fmt.Errorf("list EgressIP destination sets for cleanup: %w", err)
	}
	var errs []error
	for _, ids := range stale {
		if err = e.destroyUnreferencedEgressTrafficSet(ids); err != nil {
			errs = append(errs, err)
		}
	}
	return utilerrors.Join(errs...)
}

// Pending networks may still reference a deleted owner's shared destination set.
// Their stale sync removes those references and retries pruning afterward.
func (e *EgressIPController) destroyUnreferencedEgressTrafficSet(ids *libovsdbops.DbObjectIDs) error {
	as, err := e.addressSetFactory.GetAddressSet(ids)
	if err != nil {
		return fmt.Errorf("get destination set %s for cleanup: %w", ids.String(), err)
	}
	v4, v6 := as.GetASHashNames()
	referencesSet := func(match string) bool {
		return v4 != "" && strings.Contains(match, "$"+v4) || v6 != "" && strings.Contains(match, "$"+v6)
	}
	policies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(e.nbClient, func(policy *nbdb.LogicalRouterPolicy) bool {
		return referencesSet(policy.Match)
	})
	if err != nil {
		return fmt.Errorf("find policies referencing destination set %s: %w", ids.String(), err)
	}
	nats, err := libovsdbops.FindNATsWithPredicate(e.nbClient, func(nat *nbdb.NAT) bool {
		return referencesSet(nat.Match)
	})
	if err != nil {
		return fmt.Errorf("find NATs referencing destination set %s: %w", ids.String(), err)
	}
	if len(policies) != 0 || len(nats) != 0 {
		return nil
	}
	return e.addressSetFactory.DestroyAddressSet(ids)
}

func isEgressIPReroutePriority(priority int) bool {
	return priority == types.EgressIPCatchAllReroutePriority || priority == types.EgressIPSelectiveReroutePriority
}

func isEgressIPMarkPriority(priority int) bool {
	return priority == types.EgressIPCatchAllSNATMarkPriority || priority == types.EgressIPSelectiveSNATMarkPriority
}

func egressIPMarkPriority(trafficMatch string) int {
	if trafficMatch != "" {
		return types.EgressIPSelectiveSNATMarkPriority
	}
	return types.EgressIPCatchAllSNATMarkPriority
}

func egressIPReroutePriority(trafficMatch string) int {
	if trafficMatch != "" {
		return types.EgressIPSelectiveReroutePriority
	}
	return types.EgressIPCatchAllReroutePriority
}

// egressIPPolicyMatch keeps live programming and restart repair identical.
// Mark policies apply only before any owner has marked the packet.
func egressIPPolicyMatch(podIP net.IP, trafficMatch string, markPolicy bool) string {
	match := fmt.Sprintf("%s.src == %s", ipFamilyName(podIP.To4() == nil), podIP)
	if markPolicy {
		match += " && pkt.mark == 0"
	}
	if trafficMatch != "" {
		match += " && " + trafficMatch
	}
	return match
}

func isSelectiveEgressIP(eip *egressipv1.EgressIP) bool {
	return eip != nil && egressip.HasTrafficSelector(eip.Spec)
}

func selectiveEgressIPSelectionChanged(old, new *egressipv1.EgressIP) bool {
	hasSelectiveOwner := isSelectiveEgressIP(old) || isSelectiveEgressIP(new)
	return hasSelectiveOwner && (egressIPSelectorsChanged(old, new) ||
		old.DeletionTimestamp.IsZero() != new.DeletionTimestamp.IsZero())
}

func egressIPSelectorsChanged(old, new *egressipv1.EgressIP) bool {
	if old == nil || new == nil {
		return true
	}
	return !apiequality.Semantic.DeepEqual(old.Spec.TrafficSelector, new.Spec.TrafficSelector) ||
		!apiequality.Semantic.DeepEqual(old.Spec.PodSelector, new.Spec.PodSelector) ||
		!apiequality.Semantic.DeepEqual(old.Spec.NamespaceSelector, new.Spec.NamespaceSelector)
}

// Queue peer work after releasing the event owner's lock. Rejected owners have
// no applied assignment to discover when a previous winner stops selecting traffic.
func (e *EgressIPController) enqueueSelectiveEgressIPPods(owners ...*egressipv1.EgressIP) error {
	pods := map[string]*corev1.Pod{}
	var errs []error
	for _, owner := range owners {
		if !isSelectiveEgressIP(owner) {
			continue
		}
		namespaces, err := e.watchFactory.GetNamespacesBySelector(owner.Spec.NamespaceSelector)
		if err != nil {
			errs = append(errs, fmt.Errorf("select namespaces for EgressIP %s pod retries: %w", owner.Name, err))
			continue
		}
		for _, namespace := range namespaces {
			selected, err := e.watchFactory.GetPodsBySelector(namespace.Name, owner.Spec.PodSelector)
			if err != nil {
				errs = append(errs, fmt.Errorf("select pods in namespace %s for EgressIP %s retries: %w", namespace.Name, owner.Name, err))
				continue
			}
			for _, pod := range selected {
				pods[getPodKey(pod)] = pod
			}
		}
	}
	for _, pod := range pods {
		if err := e.addEgressIPPodRetry(pod, "traffic owner change"); err != nil {
			errs = append(errs, err)
		}
	}
	return utilerrors.Join(errs...)
}

// Caller holds the pod lock. Compute from API state, never the applied-owner map.
func (e *EgressIPController) selectiveOwnersForPod(pod *corev1.Pod, name string, traffic egressTrafficMatches, selectionMemo *egressip.PodTrafficSelectionMemo) (map[string]*egressip.TrafficConflict, error) {
	if !config.OVNKubernetesFeature.EnableTrafficClass {
		return nil, nil
	}
	ns, err := e.watchFactory.GetNamespace(pod.Namespace)
	if err != nil {
		return nil, fmt.Errorf("get namespace for pod %s traffic selection: %w", getPodKey(pod), err)
	}
	eips, err := e.watchFactory.GetEgressIPs()
	if err != nil {
		return nil, fmt.Errorf("list EgressIPs for pod %s traffic selection: %w", getPodKey(pod), err)
	}
	classes, err := e.watchFactory.TrafficClassInformer().Lister().List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("list TrafficClasses for pod %s traffic selection: %w", getPodKey(pod), err)
	}
	selection, selected, err := e.trafficSelection.ResolveForPod(eips, classes, pod, ns, selectionMemo)
	if err != nil {
		return nil, err
	}
	// The informer can observe a class edit before the owner's handler stages
	// its match. Retry rather than program a match from a different snapshot.
	if conflict, eligible := selected[name]; eligible && conflict == nil && !slices.Equal(traffic.destinations, selection.DestinationsFor(name)) {
		return nil, fmt.Errorf("traffic matches for EgressIP %s are waiting for the current TrafficClasses", name)
	}
	return selected, nil
}

func (e *EgressIPController) removeRejectedPodOwner(name string, pod *corev1.Pod, state *podAssignmentState) error {
	return e.removePodOwner(name, pod, state, false)
}

func (e *EgressIPController) removePodOwner(name string, pod *corev1.Pod, state *podAssignmentState, assignStandby bool) error {
	owner := state.activeEgressIPs[name]
	if owner == nil {
		return nil
	}
	statuses := make([]egressipv1.EgressIPStatusItem, 0, len(owner.statusMap))
	for status := range owner.statusMap {
		statuses = append(statuses, status)
	}
	return e.deletePodEgressIPAssignments(owner.network, name, statuses, pod, assignStandby)
}

// updateSelectivePodEgressIPSelection withdraws rejected owners before a winner is programmed.
// Caller holds the pod lock; selective owners never enter the catch-all standby set.
func (e *EgressIPController) updateSelectivePodEgressIPSelection(name string, pod *corev1.Pod, podState *podAssignmentState,
	traffic egressTrafficMatches, selected map[string]*egressip.TrafficConflict) (bool, error) {
	conflict, eligible := selected[name]
	if !eligible || conflict != nil {
		podState.standbyEgressIPNames.Delete(name)
		return false, e.removeRejectedPodOwner(name, pod, podState)
	}
	// Withdraw every losing applied owner before installing a new winner.
	var errs []error
	waitingForPeer := false
	for peer, assignment := range podState.activeEgressIPs {
		if peer == name {
			continue
		}
		applied := assignment.traffic
		if !applied.selective() {
			continue
		}
		rejected, included := selected[peer]
		if included && rejected == nil {
			// A peer can still have steering for its old match in this family,
			// including a write whose outcome has not been confirmed.
			for _, destination := range traffic.destinations {
				if slices.ContainsFunc(applied.destinations, destination.Overlaps) &&
					assignment.hasStatusForFamily(destination.CIDR.Addr().Is6()) {
					waitingForPeer = true
					errs = append(errs, fmt.Errorf("EgressIP %s is waiting for %s to replace its overlapping traffic on pod %s", name, peer, getPodKey(pod)))
					break
				}
			}
			continue
		}
		if err := e.removeRejectedPodOwner(peer, pod, podState); err != nil {
			errs = append(errs, err)
		}
	}
	// Retain the old rules only if they still belong to this owner.
	// Otherwise two owners exchanging ranges could wait on each other.
	if current := podState.activeEgressIPs[name]; waitingForPeer && current != nil && !traffic.covers(current.traffic) {
		errs = append(errs, e.removeRejectedPodOwner(name, pod, podState))
	}
	if len(errs) > 0 {
		return false, utilerrors.Join(errs...)
	}
	podState.standbyEgressIPNames.Delete(name)
	return true, nil
}

func (a *podEgressIPAssignment) hasStatusForFamily(ipv6 bool) bool {
	for status := range a.statusMap {
		if utilnet.IsIPv6String(status.EgressIP) == ipv6 {
			return true
		}
	}
	return false
}

func (traffic egressTrafficMatches) covers(applied egressTrafficMatches) bool {
	if !applied.selective() {
		return false
	}
	for _, previous := range applied.destinations {
		if !slices.ContainsFunc(traffic.destinations, func(current egressip.Destination) bool {
			return current.Covers(previous)
		}) {
			return false
		}
	}
	return true
}
