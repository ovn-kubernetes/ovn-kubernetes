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
	"k8s.io/apimachinery/pkg/util/sets"
	v1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/syncmap"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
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
	// oldState describe the previous add/update attempt, even if it failed. They
	// are nil on the first attempt for the network or after reactivation. Handlers
	// must track unfinished work so it is retried even when the inputs do not
	// change. Cleanup must also work after the original inputs have changed.
	// For delete reconciliation, oldNode is the best available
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

	// stateMu protects pendingDeletes, nodeActive, nodeNetworks, and nodeCache.
	stateMu sync.RWMutex
	// pendingDeletes tracks failed cleanup by network and node. A replacement
	// with the same name must wait for that cleanup before its first add.
	pendingDeletes map[string]sets.Set[string]
	// nodeActive tracks whether a node/network is active
	// keyed by network -> nodes
	// presence indicates active
	// absence indicates inactive/does not exist
	nodeActive map[string]map[string]struct{}
	// nodeNetworks is a reverse index of active networks per node.
	// keyed by node -> networks
	nodeNetworks map[string]map[string]struct{}
	// nodeCache contains the inputs to the latest add/update attempt, even if
	// it failed. It drives update comparisons and supplies delete context.
	// keyed by network -> nodeName
	nodeCache map[string]map[string]*corev1.Node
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
		name:            name,
		networkManager:  networkManager,
		nodeLister:      nodeInformer.Lister(),
		handlers:        syncmap.NewSyncMap[NodeHandler](),
		nodeActive:      map[string]map[string]struct{}{},
		nodeNetworks:    map[string]map[string]struct{}{},
		nodeCache:       map[string]map[string]*corev1.Node{},
		annotationCache: NewNodeAnnotationCache(),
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
		delete(c.pendingDeletes, key)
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
		for _, networkName := range handlerKeys {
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
	newNode, err := c.nodeLister.Get(nodeName)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	oldNode := c.getCachedNode(netName, nodeName)
	pendingDelete := c.hasPendingDelete(netName, nodeName)
	wasActive := c.nodeHasNetwork(netName, nodeName)
	active := c.networkManager.NodeHasNetwork(nodeName, netName)
	filter := c.shouldFilterByRemoteNetworkActivity(newNode, netName)
	withdrawn := filter && !active && (wasActive || pendingDelete)
	if newNode == nil || withdrawn || pendingDelete {
		// Only a node deletion affects the annotation cache for all networks.
		oldState := c.annotationCache.updateNodeAnnotationState(oldNode, newNode == nil)
		if err := c.reconcileDelete(ctx, handler, nodeName, netName, oldNode, oldState); err != nil {
			c.markPendingDelete(netName, nodeName)
			return fmt.Errorf("%s: failed to delete node %s for network %s: %w", c.name, nodeName, netName, err)
		}
		if newNode == nil || withdrawn {
			return nil
		}
		// The old topology is gone. Start a fresh attempt for the replacement.
		oldNode = nil
		wasActive = false
	}

	if active && !wasActive {
		c.setNodeActive(netName, nodeName)
		if filter {
			// An inactive remote node can already have a cached snapshot.
			oldNode = nil
		}
	} else if !active && wasActive {
		c.deleteNodeActive(netName, nodeName)
	}

	oldState := c.annotationCache.updateNodeAnnotationState(oldNode, false)
	newState := c.annotationCache.updateNodeAnnotationState(newNode, true)

	err = handler.ReconcileNode(ctx, oldNode, newNode, oldState, newState)
	// A failed attempt may have applied some of these inputs. Compare the next
	// attempt against them so changes and reversions still resync successful pieces.
	c.setCachedNode(netName, newNode)
	return err
}

// reconcileDelete handles deletion using cached state.
func (c *NodeController) reconcileDelete(ctx context.Context, handler NodeHandler, nodeName, netName string, oldNode *corev1.Node, oldState *NodeAnnotationState) error {
	// Cleanup must also work when no add/update attempt was cached, such as
	// when a node disappears before its initial reconciliation.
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
	c.clearPendingDelete(netName, nodeName)
	c.deleteCachedNode(netName, nodeName)

	// Other networks may still need the shared annotation cache.
	if !c.nodeHasAnyNetwork(nodeName) {
		c.annotationCache.deleteNode(nodeName)
	}
	return nil
}

// bootstrapNetwork syncs the network before queuing per-node reconciliation.
func (c *NodeController) bootstrapNetwork(netName string, handler NodeHandler) error {
	nodes, err := c.nodeLister.List(labels.Everything())
	if err != nil {
		return err
	}
	if err := handler.SyncNodes(nodes); err != nil {
		return err
	}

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

func (c *NodeController) hasPendingDelete(netName, nodeName string) bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.pendingDeletes[netName].Has(nodeName)
}

func (c *NodeController) markPendingDelete(netName, nodeName string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.pendingDeletes == nil {
		c.pendingDeletes = make(map[string]sets.Set[string])
	}
	if c.pendingDeletes[netName] == nil {
		c.pendingDeletes[netName] = sets.New[string]()
	}
	c.pendingDeletes[netName].Insert(nodeName)
}

func (c *NodeController) clearPendingDelete(netName, nodeName string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	nodes := c.pendingDeletes[netName]
	nodes.Delete(nodeName)
	if len(nodes) == 0 {
		delete(c.pendingDeletes, netName)
	}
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

// setNodeActive records network membership even if the first add fails.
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

// deleteNodeActive removes membership in this network from both indexes.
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
