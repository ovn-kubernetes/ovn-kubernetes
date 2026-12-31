// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	v1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/syncmap"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// localNodeQueueWorkers is the number of workers of the local node queue, the same as the shared
// queue. Reconciles of different networks take independent per-network locks, so several can
// progress at once, which keeps a slow network from holding up the local node of the others. The
// queue dedups a node/network key.
const localNodeQueueWorkers = 15

// NodeHandler handles node reconciliation for a single network.
type NodeHandler interface {
	// GetNetworkName returns the network this handler reconciles.
	GetNetworkName() string
	// ReconcileNode reconciles the network-specific state for a node. oldNode and
	// oldState may be nil when the node is first seen for the network or becomes
	// active again. For delete reconciliation, oldNode is the best available
	// prior object: a real cached node when available, otherwise a name-only
	// stub node; oldState is nil when no cached prior annotations exist. newNode
	// and newState describe the latest desired state; they are nil when
	// network-specific state for the node should be deleted.
	ReconcileNode(ctx context.Context, oldNode, newNode *corev1.Node, oldState, newState *NodeAnnotationState) error
	// SyncNodes performs the initial full-network sync before per-node
	// reconciliation is queued for the handler.
	SyncNodes(nodes []*corev1.Node) error
}

// NodeController reconciles node topology for all registered networks.
type NodeController struct {
	name     string
	nodeName string

	nodeController controller.Controller
	// localNodeController reconciles this process's own node. It is a separate queue so that node
	// is not stuck behind remote nodes queued for the same or other networks: network controllers
	// wait for it during startup. Failures, such as annotations that are not set yet, are retried
	// on this queue. Nil when nodeName is empty (cluster manager).
	localNodeController controller.Reconciler
	networkManager      networkmanager.Interface
	nodeLister          v1.NodeLister

	// handlers maps network name to node handler.
	handlers *syncmap.SyncMap[NodeHandler]

	// stateMu protects nodeReconciliation, nodeActive, nodeNetworks, nodeCache,
	// latestInformerNodeCache, and lastSeenLiveNode.
	stateMu sync.RWMutex
	// nodeReconciliation tracks nodes that should be treated as "new" per network.
	// keyed by network -> nodes
	// bool is true when there was a previous reconciliation attempt with a delete event
	nodeReconciliation map[string]map[string]bool
	// nodeActive tracks whether a node/network is active
	// keyed by network -> nodes
	// presence indicates active
	// absence indicates inactive/does not exist
	nodeActive map[string]map[string]struct{}
	// nodeNetworks is a reverse index of active networks per node.
	// keyed by node -> networks
	nodeNetworks map[string]map[string]struct{}
	// nodeCache contains configured node state
	// keyed by network -> nodeName
	nodeCache map[string]map[string]*corev1.Node
	// latestInformerNodeCache contains the latest informer object seen for a node
	// even if reconciliation failed. It is only used as a delete fallback when
	// no configured node state exists in nodeCache.
	// keyed by network -> nodeName
	latestInformerNodeCache map[string]map[string]*corev1.Node
	// lastSeenLiveNode records, per network, the live informer node value the
	// unscoped dispatch filter last compared against for that network. It is
	// updated at filter-decision time regardless of whether dispatch happened
	// or whether the resulting reconcile succeeds, unlike nodeCache which only
	// updates after a successful apply. The unscoped filter dispatches on a
	// mismatch against *either* this value or nodeCache (see reconcileNode):
	// lastSeenLiveNode alone would miss a scoped reconcile applying a newer
	// live value than this filter has seen (it reads the node at its own
	// execution time), and nodeCache alone would miss a revert landing while a
	// reconcile for a newer value is still in flight (nodeCache only updates
	// after that reconcile applies). Checking both closes each gap.
	// keyed by network -> nodeName
	lastSeenLiveNode map[string]map[string]*corev1.Node
	// annotationCache stores parsed annotation maps keyed by node.
	annotationCache *NodeAnnotationCache

	startMu sync.Mutex
	started bool
}

const scopedNodeQueueKeySeparator = "|"

// NewController builds a shared node controller.
func NewController(wf *factory.WatchFactory, name string, networkManager networkmanager.Interface) *NodeController {
	if networkManager == nil {
		panic("node controller network manager must not be nil")
	}
	nodeInformer := wf.NodeCoreInformer()
	c := &NodeController{
		name:                    name,
		networkManager:          networkManager,
		nodeLister:              nodeInformer.Lister(),
		handlers:                syncmap.NewSyncMap[NodeHandler](),
		nodeReconciliation:      map[string]map[string]bool{},
		nodeActive:              map[string]map[string]struct{}{},
		nodeNetworks:            map[string]map[string]struct{}{},
		nodeCache:               map[string]map[string]*corev1.Node{},
		latestInformerNodeCache: map[string]map[string]*corev1.Node{},
		lastSeenLiveNode:        map[string]map[string]*corev1.Node{},
		annotationCache:         NewNodeAnnotationCache(),
	}

	nodeControllerConfig := &controller.ControllerConfig[corev1.Node]{
		Informer:       nodeInformer.Informer(),
		Lister:         nodeInformer.Lister().List,
		MaxAttempts:    controller.InfiniteAttempts,
		ObjNeedsUpdate: c.nodeNeedsReconcile,
		Reconcile:      c.reconcileNode,
		Threadiness:    15,
	}
	c.nodeController = controller.NewController(c.name+"-node", nodeControllerConfig)

	return c
}

// NewNodeController builds a controller that handles node events for all UDNs.
func NewNodeController(wf *factory.WatchFactory, networkManager networkmanager.Interface, nodeName string) *NodeController {
	if nodeName == "" {
		panic("node controller node name must not be empty")
	}
	c := NewController(wf, "node-topology", networkManager)
	c.nodeName = nodeName
	// Retries stay on this queue because it runs reconcileNode itself, rather than
	// handing the key back to the shared remote-node queue.
	c.localNodeController = controller.NewReconciler(c.name+"-local-node", &controller.ReconcilerConfig{
		Reconcile:   c.reconcileNode,
		Threadiness: localNodeQueueWorkers,
		MaxAttempts: controller.InfiniteAttempts,
	})
	return c
}

// nodeNeedsReconcile decides whether a node event is queued on the shared queue. Events of this
// process's own node skip it: they are queued for every registered network directly on the local
// queue, so they do not wait behind the remote nodes queued on the shared queue first.
func (c *NodeController) nodeNeedsReconcile(_, newNode *corev1.Node) bool {
	if c.localNodeController == nil || newNode.Name != c.nodeName {
		return true
	}
	for _, netName := range c.handlers.GetKeys() {
		c.ReconcileNetwork(newNode.Name, netName)
	}
	return false
}

// Start starts the node worker.
func (c *NodeController) Start() error {
	c.startMu.Lock()
	defer c.startMu.Unlock()
	if c.started {
		return nil
	}

	// One Start call so a failure stops every queue this call started.
	reconcilers := []controller.Reconciler{c.nodeController}
	if c.localNodeController != nil {
		reconcilers = append(reconcilers, c.localNodeController)
	}
	if err := controller.Start(reconcilers...); err != nil {
		return err
	}

	c.started = true
	return nil
}

// Stop stops the node worker.
func (c *NodeController) Stop() {
	c.startMu.Lock()
	c.started = false
	c.startMu.Unlock()
	controller.Stop(c.nodeController)
	if c.localNodeController != nil {
		controller.Stop(c.localNodeController)
	}
}

// ReconcileNetwork queues reconciliation for a single node/network pair.
// The controller's own node goes to the dedicated local queue so startup waits
// are not blocked by remote nodes already queued.
func (c *NodeController) ReconcileNetwork(nodeName, netName string) {
	var reconciler controller.Reconciler = c.nodeController
	if c.localNodeController != nil && nodeName == c.nodeName {
		reconciler = c.localNodeController
	}
	reconciler.Reconcile(scopedNodeQueueKey(nodeName, netName))
}

// ReconcileNetworkWithPreflight runs preflight against the network handler and
// queues reconciliation for a single node/network pair. Callers use this for
// external state that must update handler-local state before reconciliation.
func (c *NodeController) ReconcileNetworkWithPreflight(
	nodeName string,
	netName string,
	preflight func(NodeHandler),
) {
	_ = c.handlers.DoWithLock(netName, func(handlerKey string) error {
		if handler, ok := c.handlers.Load(handlerKey); ok {
			preflight(handler)
		}
		return nil
	})
	c.ReconcileNetwork(nodeName, netName)
}

// AnnotationCache returns the cache used for parsed node annotations.
func (c *NodeController) AnnotationCache() *NodeAnnotationCache {
	return c.annotationCache
}

// RegisterNetworkController registers or replaces a per-network node handler.
// Registration is the activation signal for node handling.
func (c *NodeController) RegisterNetworkController(handler NodeHandler) error {
	if handler == nil {
		return fmt.Errorf("%s: nil node handler registration", c.name)
	}
	netName := handler.GetNetworkName()
	return c.handlers.DoWithLock(netName, func(key string) error {
		if existing, ok := c.handlers.Load(key); ok && existing != nil {
			panic(fmt.Sprintf("%s: duplicate node handler registration for network %q", c.name, key))
		}
		c.handlers.Store(key, handler)
		if err := c.bootstrapNetwork(key, handler); err != nil {
			c.handlers.Delete(key)
			// The handler was visible to c.handlers (and so to the
			// handler-presence check in the unscoped dispatch filter) for the
			// whole bootstrap attempt, since Store happens before SyncNodes.
			// A concurrent unscoped pass for some other node could have
			// already written a lastSeenLiveNode entry for this network before
			// bootstrap failed. Clear it now, the same as
			// DeregisterNetworkController does, so a later successful
			// registration of the same network name doesn't inherit it.
			c.stateMu.Lock()
			delete(c.lastSeenLiveNode, key)
			c.stateMu.Unlock()
			return fmt.Errorf("%s: failed to bootstrap network %s: %w", c.name, netName, err)
		}
		return nil
	})
}

// DeregisterNetworkController removes a per-network node handler and clears
// associated network state. Note, OVN cleanup for nodes will be executed by the handler.
func (c *NodeController) DeregisterNetworkController(netName string) {
	_ = c.handlers.DoWithLock(netName, func(key string) error {
		c.handlers.Delete(key)
		c.stateMu.Lock()
		delete(c.nodeReconciliation, key)
		if nodes, ok := c.nodeActive[key]; ok {
			for nodeName := range nodes {
				if networks, ok := c.nodeNetworks[nodeName]; ok {
					delete(networks, key)
					if len(networks) == 0 {
						delete(c.nodeNetworks, nodeName)
					}
				}
			}
		}
		delete(c.nodeActive, key)
		delete(c.nodeCache, key)
		delete(c.latestInformerNodeCache, key)
		delete(c.lastSeenLiveNode, key)
		c.stateMu.Unlock()
		return nil
	})
}

// reconcileNode handles node add/update/delete by comparing cached state.
func (c *NodeController) reconcileNode(ctx context.Context, key string) error {
	nodeName, netName := parseScopedNodeQueueKey(key)
	// if netName is empty, then we always requeue keys based on network.
	// This trick allows us to always process each network individually, allowing us to retry only
	// specific networks, rather than retrying all later.
	if netName == "" {
		handlerKeys := c.handlers.GetKeys()
		// Look up the current node once. Each handler can then scope its
		// dispatch decision to networks that actually changed. This avoids a
		// fan out to every registered network on every node event.
		newNode, err := c.nodeLister.Get(nodeName)
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		// Parse the current node's annotations once and reuse the result for
		// every network below, instead of reparsing per network.
		newState := c.annotationCache.updateNodeAnnotationState(newNode, false)
		for _, networkName := range handlerKeys {
			// A node delete has no new node to diff against. Fall back to
			// dispatching every network. Each handler filters out networks
			// it was never active on.
			if newNode == nil {
				c.deleteLastSeenLiveNode(networkName, nodeName)
				c.ReconcileNetwork(nodeName, networkName)
				continue
			}
			// Dispatch is needed if the live node differs from either baseline:
			//
			//   - lastSeenLiveNode: the live value this filter last compared
			//     against for the network, updated here regardless of outcome.
			//     Without it, a revert landing while the scoped reconcile for a
			//     newer value is still in flight would match the (stale) applied
			//     cache below and be mistaken for "no change".
			//   - nodeCache: the last applied baseline. A scoped reconcile reads
			//     the node at its own execution time, not the value this filter
			//     saw when it queued the work, so it can apply a newer live value
			//     than lastSeenLiveNode knows about. If the node then reverts
			//     before the next unscoped pass, that pass's live value can match
			//     lastSeenLiveNode exactly while still diverging from what was
			//     actually applied; comparing against nodeCache too catches that.
			//
			// Checking only one of the two leaves a gap: lastSeenLiveNode alone
			// misses the second case, and nodeCache alone (the pre-lastSeenLiveNode
			// behavior) misses the first.
			lastSeen := c.getLastSeenLiveNode(networkName, nodeName)
			applied := c.getCachedNode(networkName, nodeName)
			needsReconcile := c.networkNeedsReconcile(networkName, lastSeen, newNode, newState) ||
				c.networkNeedsReconcile(networkName, applied, newNode, newState)
			// setLastSeenLiveNodeIfRegistered re-checks that networkName still has a
			// handler under the same lock it writes under, so a deregistration
			// racing this exact window can't have its cleanup followed by a stale
			// write recreating lastSeenLiveNode[networkName]. See its doc comment
			// for why this uses stateMu instead of the heavier per-network handler
			// lock.
			c.setLastSeenLiveNodeIfRegistered(networkName, newNode)
			if !needsReconcile {
				continue
			}
			c.ReconcileNetwork(nodeName, networkName)
		}
		return nil
	}

	return c.handlers.DoWithLock(netName, func(handlerKey string) error {
		handler, ok := c.handlers.Load(handlerKey)
		if !ok || handler == nil {
			return nil
		}
		return c.reconcileNodeLocked(ctx, handler, nodeName, netName)
	})
}

// reconcileNodeLocked reconciles a node for a network. The caller must hold the per-network lock.
func (c *NodeController) reconcileNodeLocked(ctx context.Context, handler NodeHandler, nodeName, netName string) error {
	// Special case where we know we need to reconcile a node delete.
	// We handle delete of old object first, before we try to reconcile update.
	// This is the same behavior as the old retry framework for nodes.
	needsDelete := c.nodeNeedsDeleteReconciliation(netName, nodeName)
	needsAddUpdate := true

	// Check for node existence
	newNode, err := c.nodeLister.Get(nodeName)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	// We don't normally update the anno cache on delete.
	// Only exception is on a true node delete, where it makes sense to update
	// cache for all network deletes
	updateAnnoCacheOnDelete := false
	if newNode == nil {
		needsDelete = true
		needsAddUpdate = false
		updateAnnoCacheOnDelete = true
	}

	oldNode := c.getCachedNode(netName, nodeName)
	nodeHadNetwork := c.nodeHasNetwork(netName, nodeName)
	nodeHasNetwork := c.networkManager.NodeHasNetwork(nodeName, netName)

	if c.shouldFilterByRemoteNetworkActivity(newNode, netName) || c.shouldFilterByRemoteNetworkActivity(oldNode, netName) {
		// If the node is going inactive we need to delete it and not update
		if nodeHadNetwork && !nodeHasNetwork {
			needsAddUpdate = false
			needsDelete = true
			c.markNodeNeedsDeleteReconciliation(netName, nodeName)
			c.deleteNodeActive(netName, nodeName)
			// If we have no configured node in cache, retain the latest informer object
			// so delete reconciliation has the metadata needed for cleanup.
			if newNode != nil && oldNode == nil {
				oldNode = newNode
				c.setLatestInformerNode(netName, oldNode)
			}
		} else if !nodeHadNetwork && nodeHasNetwork {
			// node going active, but do not purge delete state (may need to retry previous failed delete)
			needsAddUpdate = true
			c.setNodeActive(netName, nodeName)
			// set node for reconciliation in case we fail this add/update so we force a retry later
			c.markNodeNeedsReconciliation(netName, nodeName)
		}
	} else if nodeHasNetwork {
		c.setNodeActive(netName, nodeName)
	} else {
		c.deleteNodeActive(netName, nodeName)
	}

	oldState := c.annotationCache.updateNodeAnnotationState(oldNode, updateAnnoCacheOnDelete)
	if needsDelete {
		if delErr := c.reconcileDelete(ctx, handler, nodeName, netName, oldNode, oldState); delErr != nil {
			return fmt.Errorf("%s: failed to delete node %s for network %s: %w", c.name, nodeName, netName, delErr)
		}
	}

	if !needsAddUpdate || newNode == nil {
		// remove any previous mark for needing an add reconciliation
		c.deleteNodeReconciliation(netName, nodeName)
		return nil
	}

	newState := c.annotationCache.updateNodeAnnotationState(newNode, true)

	// if we are marked for reconciliation (first time going active/bootstrapping) treat as an add
	if c.nodeNeedsReconciliation(netName, nodeName) {
		oldNode = nil
		oldState = nil
	}

	return c.reconcileUpdate(ctx, handler, oldNode, newNode, netName, oldState, newState)
}

// perNetworkScopedAnnotations lists the annotations that carry per-network
// values in a single composite blob keyed by network name. networkNeedsReconcile
// diffs these at the per-network-key level instead of treating any change to
// the raw annotation as relevant to every network. The legacy layer2 gateway
// tunnel ID annotation is included here only to keep a change to one
// network's entry from forcing every other network to reconcile; it has no
// dedicated per-network diff because no handler reconciles on it anymore.
var perNetworkScopedAnnotations = map[string]bool{
	util.OvnNetworkIDs:                         true,
	types.UDNLayer2NodeGRLRPTunnelIDAnnotation: true,
	util.OvnNodeL3GatewayConfig:                true,
	types.NodeSubnetsAnnotation:                true,
}

// otherAnnotationsChanged returns true if any node annotation other than the
// known per-network composite blobs differs between oldNode and newNode. A
// handler's ReconcileNode can act on node-wide annotations (for example
// chassis ID, node ID, transit switch port address, or host CIDRs) that are
// not scoped to a single network. Treating any such change as relevant to
// every network keeps the per-network dispatch filter conservative instead of
// requiring it to enumerate every annotation every handler consumes.
func otherAnnotationsChanged(oldNode, newNode *corev1.Node) bool {
	oldAnnotations := oldNode.Annotations
	newAnnotations := newNode.Annotations
	for key, oldValue := range oldAnnotations {
		if perNetworkScopedAnnotations[key] {
			continue
		}
		if newValue, ok := newAnnotations[key]; !ok || newValue != oldValue {
			return true
		}
	}
	for key, newValue := range newAnnotations {
		if perNetworkScopedAnnotations[key] {
			continue
		}
		if oldValue, ok := oldAnnotations[key]; !ok || oldValue != newValue {
			return true
		}
	}
	return false
}

// otherNodeStateChanged returns true if non-annotation node state that
// handlers act on changed between oldNode and newNode: the no-hostsubnet-nodes
// label match (util.NoHostSubnet), the node's ProviderID, or a current
// NodeNetworkUnavailable=true status condition. Handlers re-check
// NodeNetworkUnavailable on every event until it clears, rather than only on
// a transition, so its current value is treated as relevant here too.
func otherNodeStateChanged(oldNode, newNode *corev1.Node) bool {
	if util.NoHostSubnet(oldNode) != util.NoHostSubnet(newNode) {
		return true
	}
	if oldNode.Spec.ProviderID != newNode.Spec.ProviderID {
		return true
	}
	for _, cond := range newNode.Status.Conditions {
		if cond.Type == corev1.NodeNetworkUnavailable && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// networkNeedsReconcile returns true when a network's dispatch should run for
// a node update. oldNode is the baseline the caller is diffing against for
// the network (for example the last live node value seen by the unscoped
// dispatch filter); it is nil when the network has no baseline yet. newState
// is the annotation state for the current node, parsed once by the caller and
// reused across every network to avoid reparsing per network.
// A network with no cached state always needs reconciliation. The check
// covers the active status for the network, any node-wide annotation change
// (see otherAnnotationsChanged), other node-wide state a handler may act on
// (see otherNodeStateChanged), and the per-network subnet, gateway, network
// ID, and legacy tunnel ID annotations, since those are the values a
// handler's ReconcileNode acts on. The network ID and tunnel ID checks matter
// even for an otherwise-inactive network: a handler's cleanup path can still
// need to run to remove a stale entry left behind for netName.
func (c *NodeController) networkNeedsReconcile(netName string, oldNode, newNode *corev1.Node, newState *NodeAnnotationState) bool {
	if oldNode == nil {
		return true
	}
	if c.nodeHasNetwork(netName, newNode.Name) != c.networkManager.NodeHasNetwork(newNode.Name, netName) {
		return true
	}
	if otherAnnotationsChanged(oldNode, newNode) {
		return true
	}
	if otherNodeStateChanged(oldNode, newNode) {
		return true
	}
	if util.NodeNetworkIDAnnotationChanged(oldNode, newNode, netName) {
		return true
	}
	if util.NodeUDNLayer2NodeGRLRPTunnelIDAnnotationChanged(oldNode, newNode, netName) {
		return true
	}
	oldState := c.annotationCache.updateNodeAnnotationState(oldNode, false)
	return NodeSubnetAnnotationChangedForNetworkWithState(oldState, newState, netName) ||
		GatewayAnnotationChangedForNetworkWithState(oldState, newState, netName)
}

// reconcileUpdate reconciles per-network node changes.
// oldNode is derived from this controller's internal cache.
// newNode is the latest state of the node from informer cache.
// Reconciliation is level-driven.
func (c *NodeController) reconcileUpdate(ctx context.Context, handler NodeHandler, oldNode, newNode *corev1.Node, netName string, oldState, newState *NodeAnnotationState) error {
	err := handler.ReconcileNode(ctx, oldNode, newNode, oldState, newState)
	// Preserve the latest informer object for delete cleanup without
	// overwriting the last successfully applied node state.
	c.setLatestInformerNode(netName, newNode)
	if err != nil {
		return err
	}

	// successful update, now update caches
	c.setCachedNode(netName, newNode)
	c.deleteNodeReconciliation(netName, newNode.Name)

	return nil
}

// reconcileDelete handles deletion using cached state.
func (c *NodeController) reconcileDelete(ctx context.Context, handler NodeHandler, nodeName, netName string, oldNode *corev1.Node, oldState *NodeAnnotationState) error {
	if oldNode == nil {
		oldNode = c.getLatestInformerNode(netName, nodeName)
		oldState = c.annotationCache.updateNodeAnnotationState(oldNode, false)
	}
	// if there is no cached node (previously configured) or no informer cached node
	// then we create a dummy node to at least attempt some best-effort cleanup
	if oldNode == nil {
		oldNode = &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: nodeName,
			},
		}
	}
	if err := handler.ReconcileNode(ctx, oldNode, nil, oldState, nil); err != nil {
		return err
	}

	// Update per network maps
	c.deleteNodeActive(netName, nodeName)
	c.clearNodeDeleteReconciliation(netName, nodeName)
	c.deleteCachedNode(netName, nodeName)
	c.deleteLatestInformerNode(netName, nodeName)
	c.deleteLastSeenLiveNode(netName, nodeName)

	// We delete nodes per network, so we need to clear global caches when no networks reference it anymore.
	// A cheap trick to do this is to leverage a map that is referenced by network.
	if c.nodeHasAnyNetwork(nodeName) {
		return nil
	}

	// node is no longer being used by any network cleanup
	c.annotationCache.deleteNode(nodeName)
	return nil
}

// bootstrapNetwork handles syncing, initializing bootstrap node cache, and queuing up nodes for reconciliation
func (c *NodeController) bootstrapNetwork(netName string, handler NodeHandler) error {
	nodes, err := c.nodeLister.List(labels.Everything())
	if err != nil {
		return err
	}
	if err := handler.SyncNodes(nodes); err != nil {
		return err
	}

	c.setBootstrapNodes(netName, nodes)
	// Network controllers wait for the local node's resources right after registering, so reconcile
	// the local node here instead of queueing it. Registration holds the per-network lock, so this
	// does not wait behind remote reconciles for it, and queued remote nodes cannot start before it
	// is done. A failure, for example annotations that are not set yet, does not fail the
	// bootstrap: the node is retried on the local queue like any other reconcile.
	for _, node := range nodes {
		if node.Name == c.nodeName {
			err := c.reconcileNodeLocked(context.Background(), handler, node.Name, netName)
			if err == nil {
				continue
			}
			klog.Warningf("%s: failed to reconcile local node %s for network %s, retrying: %v", c.name, node.Name, netName, err)
		}
		c.ReconcileNetwork(node.Name, netName)
	}
	return nil
}

// setBootstrapNodes stores bootstrap node tracking for a network.
func (c *NodeController) setBootstrapNodes(netName string, nodes []*corev1.Node) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if len(nodes) != 0 {
		nodeSet := make(map[string]bool, len(nodes))
		// setup reconciliation to emulate adds
		for _, node := range nodes {
			nodeSet[node.Name] = false
		}
		c.nodeReconciliation[netName] = nodeSet
	}
}

// nodeNeedsReconciliation returns true if a node should be treated as new for a network.
func (c *NodeController) nodeNeedsReconciliation(netName, nodeName string) bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	nodes := c.nodeReconciliation[netName]
	if len(nodes) == 0 {
		return false
	}
	_, ok := nodes[nodeName]
	return ok
}

// nodeNeedsDeleteReconciliation returns true if a node should be treated as new for a network.
func (c *NodeController) nodeNeedsDeleteReconciliation(netName, nodeName string) bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	nodes := c.nodeReconciliation[netName]
	if len(nodes) == 0 {
		return false
	}
	if needsDelete, ok := nodes[nodeName]; ok && needsDelete {
		return true
	}

	return false
}

// clearNodeDeleteReconciliation resets node reconciliation needs delete flag
func (c *NodeController) clearNodeDeleteReconciliation(netName, nodeName string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	nodes := c.nodeReconciliation[netName]
	if len(nodes) == 0 {
		return
	}
	if _, ok := nodes[nodeName]; ok {
		nodes[nodeName] = false
	}

}

// deleteNodeReconciliation removes the node from needing reconciliation for a network
func (c *NodeController) deleteNodeReconciliation(netName, nodeName string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	nodes := c.nodeReconciliation[netName]
	if len(nodes) == 0 {
		return
	}
	delete(nodes, nodeName)

	if len(nodes) == 0 {
		delete(c.nodeReconciliation, netName)
	}
}

// markNodeNeedsReconciliation marks the node as needing reconciliation
func (c *NodeController) markNodeNeedsReconciliation(netName, nodeName string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	nodes := c.nodeReconciliation[netName]
	if nodes == nil {
		nodes = map[string]bool{}
		c.nodeReconciliation[netName] = nodes
	}
	// if it already exists, do nothing
	if _, ok := nodes[nodeName]; ok {
		return
	}
	// doesn't exist, set it with false indicating there is no pending delete
	nodes[nodeName] = false
}

// markNodeNeedsDeleteReconciliation marks the node as needing reconciliation with delete
func (c *NodeController) markNodeNeedsDeleteReconciliation(netName, nodeName string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	nodes := c.nodeReconciliation[netName]
	if nodes == nil {
		nodes = map[string]bool{}
		c.nodeReconciliation[netName] = nodes
	}
	nodes[nodeName] = true
}

// nodeHasAnyNetwork returns whether there is any cached state for this node on any network.
func (c *NodeController) nodeHasAnyNetwork(nodeName string) bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return len(c.nodeNetworks[nodeName]) > 0
}

// nodeHasNetwork returns whether the last cached state of the nodeName/netName was active/configured.
func (c *NodeController) nodeHasNetwork(netName, nodeName string) bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	nodes := c.nodeActive[netName]
	if len(nodes) == 0 {
		return false
	}
	_, ok := nodes[nodeName]
	return ok
}

// setNodeActive records whether the last successfully applied state
// for a node/network was active/configured.
func (c *NodeController) setNodeActive(netName, nodeName string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.nodeActive == nil {
		c.nodeActive = map[string]map[string]struct{}{}
	}
	if c.nodeNetworks == nil {
		c.nodeNetworks = map[string]map[string]struct{}{}
	}
	nodes := c.nodeActive[netName]
	if nodes == nil {
		nodes = map[string]struct{}{}
		c.nodeActive[netName] = nodes
	}
	nodes[nodeName] = struct{}{}
	networks := c.nodeNetworks[nodeName]
	if networks == nil {
		networks = map[string]struct{}{}
		c.nodeNetworks[nodeName] = networks
	}
	networks[netName] = struct{}{}
}

// deleteNodeNetworkState removes configured-state tracking across all networks.
func (c *NodeController) deleteNodeActive(netName, nodeName string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if nodes, ok := c.nodeActive[netName]; ok {
		delete(nodes, nodeName)
		if len(nodes) == 0 {
			delete(c.nodeActive, netName)
		}
	}
	if networks, ok := c.nodeNetworks[nodeName]; ok {
		delete(networks, netName)
		if len(networks) == 0 {
			delete(c.nodeNetworks, nodeName)
		}
	}
}

// shouldFilterByRemoteNetworkActivity returns true when dynamic UDN activity
// filtering should be applied for the node. This is limited to remote nodes;
// the controller's own node always runs unfiltered reconciliation.
func (c *NodeController) shouldFilterByRemoteNetworkActivity(node *corev1.Node, netName string) bool {
	if node == nil || netName == types.DefaultNetworkName || !config.OVNKubernetesFeature.EnableDynamicUDNAllocation {
		return false
	}
	return node.Name != c.nodeName
}

// scopedNodeQueueKey allows us to queue keys with network references.
// This allows us to queue node updates for only specific networks.
// Useful for when networks first start up and register.
func scopedNodeQueueKey(nodeName, netName string) string {
	if netName == "" {
		return nodeName
	}
	return nodeName + scopedNodeQueueKeySeparator + netName
}

func parseScopedNodeQueueKey(key string) (nodeName, netName string) {
	parts := strings.SplitN(key, scopedNodeQueueKeySeparator, 2)
	if len(parts) != 2 {
		return key, ""
	}
	if parts[0] == "" || parts[1] == "" {
		return key, ""
	}
	return parts[0], parts[1]
}

// getCachedNode returns a cached node by name for read-only access.
// WARNING: The returned node MUST NOT be modified. It is a shared reference
// from the controller cache. All verified usages are read-only.
func (c *NodeController) getCachedNode(netName, nodeName string) *corev1.Node {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.nodeCache[netName][nodeName]
}

// setCachedNode stores a reference to the node in cache.
// The node is from the k8s informer cache (immutable), safe to cache by reference.
func (c *NodeController) setCachedNode(netName string, node *corev1.Node) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()

	if c.nodeCache == nil {
		c.nodeCache = make(map[string]map[string]*corev1.Node)
	}
	if c.nodeCache[netName] == nil {
		c.nodeCache[netName] = make(map[string]*corev1.Node)
	}

	c.nodeCache[netName][node.Name] = node
}

// getLatestInformerNode returns the latest informer node for read-only access.
// WARNING: The returned node MUST NOT be modified. It is a shared reference.
func (c *NodeController) getLatestInformerNode(netName, nodeName string) *corev1.Node {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.latestInformerNodeCache[netName][nodeName]
}

// setLatestInformerNode stores a reference to the latest informer node in cache.
// The node is from the k8s informer cache (immutable), safe to cache by reference.
func (c *NodeController) setLatestInformerNode(netName string, node *corev1.Node) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()

	if c.latestInformerNodeCache == nil {
		c.latestInformerNodeCache = make(map[string]map[string]*corev1.Node)
	}
	if c.latestInformerNodeCache[netName] == nil {
		c.latestInformerNodeCache[netName] = make(map[string]*corev1.Node)
	}

	c.latestInformerNodeCache[netName][node.Name] = node
}

// Delete removes a node from the cache.
func (c *NodeController) deleteCachedNode(netName, nodeName string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()

	nodes := c.nodeCache[netName]
	if nodes == nil {
		return
	}

	delete(nodes, nodeName)

	if len(nodes) == 0 {
		delete(c.nodeCache, netName)
	}
}

func (c *NodeController) deleteLatestInformerNode(netName, nodeName string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()

	nodes := c.latestInformerNodeCache[netName]
	if nodes == nil {
		return
	}

	delete(nodes, nodeName)

	if len(nodes) == 0 {
		delete(c.latestInformerNodeCache, netName)
	}
}

// getLastSeenLiveNode returns the live node value the unscoped dispatch filter
// last compared against for this network, for read-only access.
// WARNING: The returned node MUST NOT be modified. It is a shared reference.
func (c *NodeController) getLastSeenLiveNode(netName, nodeName string) *corev1.Node {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.lastSeenLiveNode[netName][nodeName]
}

// setLastSeenLiveNode records the live node value the unscoped dispatch filter
// compared against for this network. The node is from the k8s informer cache
// (immutable), safe to cache by reference.
func (c *NodeController) setLastSeenLiveNode(netName string, node *corev1.Node) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	c.setLastSeenLiveNodeLocked(netName, node)
}

// setLastSeenLiveNodeLocked is setLastSeenLiveNode for a caller that already
// holds stateMu.
func (c *NodeController) setLastSeenLiveNodeLocked(netName string, node *corev1.Node) {
	if c.lastSeenLiveNode == nil {
		c.lastSeenLiveNode = make(map[string]map[string]*corev1.Node)
	}
	if c.lastSeenLiveNode[netName] == nil {
		c.lastSeenLiveNode[netName] = make(map[string]*corev1.Node)
	}

	c.lastSeenLiveNode[netName][node.Name] = node
}

// setLastSeenLiveNodeIfRegistered records the live node value for netName the
// same as setLastSeenLiveNode, but only if netName still has a registered
// handler. The presence check and the write happen under the same stateMu
// critical section as DeregisterNetworkController's own cleanup of
// lastSeenLiveNode, so the two can't interleave: either this write lands
// before deregistration's cleanup runs (and gets cleaned up by it), or
// deregistration's handler removal is already visible here (and this becomes
// a no-op). stateMu is cheap and held only for this map access, unlike the
// per-network handler lock DoWithLock uses for the whole ReconcileNode call;
// taking that heavier lock here would block this filter, on every node
// event, behind unrelated, possibly slow, in-flight reconciles for the
// network.
func (c *NodeController) setLastSeenLiveNodeIfRegistered(netName string, node *corev1.Node) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if _, ok := c.handlers.Load(netName); !ok {
		return
	}
	c.setLastSeenLiveNodeLocked(netName, node)
}

// deleteLastSeenLiveNode removes a node's last-seen-live marker for a network.
func (c *NodeController) deleteLastSeenLiveNode(netName, nodeName string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()

	nodes := c.lastSeenLiveNode[netName]
	if nodes == nil {
		return
	}

	delete(nodes, nodeName)

	if len(nodes) == 0 {
		delete(c.lastSeenLiveNode, netName)
	}
}
