// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/onsi/gomega"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/syncmap"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

type fakeNodeHandler struct {
	netName      string
	syncErr      error
	reconcileErr error
	gatewaySyncs []string

	mu             sync.Mutex
	syncCalls      int
	reconcileCalls int
	deleteCalls    int
	lastOldNode    *corev1.Node
}

func (f *fakeNodeHandler) GetNetworkName() string {
	return f.netName
}

func (f *fakeNodeHandler) ReconcileNode(_ context.Context, oldNode *corev1.Node, newNode *corev1.Node, _, _ *NodeAnnotationState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if oldNode != nil {
		f.lastOldNode = oldNode.DeepCopy()
	} else {
		f.lastOldNode = nil
	}
	if newNode == nil {
		f.deleteCalls++
		return nil
	}
	f.reconcileCalls++
	return f.reconcileErr
}

func (f *fakeNodeHandler) getReconcileCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reconcileCalls
}

func (f *fakeNodeHandler) SyncNodes(_ []*corev1.Node) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncCalls++
	return f.syncErr
}

func (f *fakeNodeHandler) MarkGatewaySyncNeeded(nodeName string) {
	f.gatewaySyncs = append(f.gatewaySyncs, nodeName)
}

type fakeNodeActivityNetworkManager struct {
	networkmanager.FakeNetworkManager
	active bool
}

func (f *fakeNodeActivityNetworkManager) NodeHasNetwork(_, _ string) bool {
	return f.active
}

func newNodeLister(t *testing.T, nodes ...*corev1.Node) corelisters.NodeLister {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, node := range nodes {
		if err := indexer.Add(node); err != nil {
			t.Fatalf("failed to add node to indexer: %v", err)
		}
	}
	return corelisters.NewNodeLister(indexer)
}

func newNodeControllerForTest(threadiness int, reconcileAllCounter *int) controller.Controller {
	return controller.NewController("topology-test-node-controller", &controller.ControllerConfig[corev1.Node]{
		RateLimiter: workqueue.DefaultTypedControllerRateLimiter[string](),
		Reconcile:   func(_ context.Context, _ string) error { return nil },
		Threadiness: threadiness,
		Lister: func(labels.Selector) ([]*corev1.Node, error) {
			if reconcileAllCounter != nil {
				*reconcileAllCounter++
			}
			return nil, nil
		},
		ObjNeedsUpdate: func(_, _ *corev1.Node) bool { return true },
	})
}

func TestNodeControllerStartFailure(t *testing.T) {
	c := &NodeController{
		name:               "topology-test",
		networkManager:     networkmanager.Default().Interface(),
		nodeController:     newNodeControllerForTest(0, nil),
		handlers:           syncmap.NewSyncMap[NodeHandler](),
		nodeReconciliation: map[string]map[string]bool{},
		nodeActive:         map[string]map[string]struct{}{},
		nodeCache:          map[string]map[string]*corev1.Node{},
		annotationCache:    NewNodeAnnotationCache(),
	}

	err := c.Start()
	if err == nil {
		t.Fatal("expected Start to fail")
	}
	if c.started {
		t.Fatal("expected controller to remain not-started on Start failure")
	}
}

func TestRegisterNetworkControllerBootstrapFailure(t *testing.T) {
	handler := &fakeNodeHandler{
		netName: "net-a",
		syncErr: errors.New("sync failed"),
	}
	c := &NodeController{
		name:               "topology-test",
		networkManager:     networkmanager.Default().Interface(),
		nodeController:     newNodeControllerForTest(1, nil),
		nodeLister:         newNodeLister(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}),
		handlers:           syncmap.NewSyncMap[NodeHandler](),
		nodeReconciliation: map[string]map[string]bool{},
		nodeActive:         map[string]map[string]struct{}{},
		nodeCache:          map[string]map[string]*corev1.Node{},
		annotationCache:    NewNodeAnnotationCache(),
	}
	// Simulate a concurrent unscoped pass writing a last-seen baseline for the
	// network while bootstrap was still in flight (Store happens before
	// SyncNodes, so the handler was already visible to that check).
	c.lastSeenLiveNode = map[string]map[string]*corev1.Node{
		handler.netName: {"node-b": {ObjectMeta: metav1.ObjectMeta{Name: "node-b"}}},
	}

	err := c.RegisterNetworkController(handler)
	if err == nil {
		t.Fatal("expected bootstrap failure to be returned")
	}
	if handler.syncCalls != 1 {
		t.Fatalf("expected first bootstrap attempt, got %d SyncNodes calls", handler.syncCalls)
	}
	if got, ok := c.handlers.Load(handler.netName); ok || got != nil {
		t.Fatalf("expected failed bootstrap to roll back handler registration for %q", handler.netName)
	}
	if got := c.getLastSeenLiveNode(handler.netName, "node-b"); got != nil {
		t.Fatalf("expected failed bootstrap to clear the network's last-seen baseline, got %v", got)
	}
}

func TestRegisterNetworkControllerPanicsOnDuplicateNetworkHandler(t *testing.T) {
	c := &NodeController{
		name:               "topology-test",
		networkManager:     networkmanager.Default().Interface(),
		nodeController:     newNodeControllerForTest(1, nil),
		nodeLister:         newNodeLister(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}),
		handlers:           syncmap.NewSyncMap[NodeHandler](),
		nodeReconciliation: map[string]map[string]bool{},
		nodeActive:         map[string]map[string]struct{}{},
		nodeCache:          map[string]map[string]*corev1.Node{},
		annotationCache:    NewNodeAnnotationCache(),
	}
	h1 := &fakeNodeHandler{netName: "net-a"}
	h2 := &fakeNodeHandler{netName: "net-a"}

	if err := c.RegisterNetworkController(h1); err != nil {
		t.Fatalf("unexpected register error: %v", err)
	}

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected duplicate handler registration to panic")
		}
	}()
	_ = c.RegisterNetworkController(h2)
}

func TestDeregisterNetworkControllerClearsNetworkState(t *testing.T) {
	handler := &fakeNodeHandler{netName: "net-a"}
	handlers := syncmap.NewSyncMap[NodeHandler]()
	handlers.Store(handler.netName, handler)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}
	c := &NodeController{
		networkManager: networkmanager.Default().Interface(),
		handlers:       handlers,
		nodeReconciliation: map[string]map[string]bool{
			handler.netName: {"node-a": false},
		},
		nodeActive: map[string]map[string]struct{}{
			handler.netName: {"node-a": {}},
		},
		nodeCache: map[string]map[string]*corev1.Node{
			handler.netName: {"node-a": node},
		},
		latestInformerNodeCache: map[string]map[string]*corev1.Node{
			handler.netName: {"node-a": node},
		},
		// lastSeenLiveNode must be cleared alongside the other per-network
		// caches, otherwise a re-registered network under the same name could
		// inherit a stale dispatch-filter baseline from before deregistration.
		lastSeenLiveNode: map[string]map[string]*corev1.Node{
			handler.netName: {"node-a": node},
		},
	}

	c.DeregisterNetworkController(handler.netName)

	if got, ok := c.handlers.Load(handler.netName); ok || got != nil {
		t.Fatalf("expected handler for %q to be removed", handler.netName)
	}
	if _, ok := c.nodeReconciliation[handler.netName]; ok {
		t.Fatalf("expected bootstrap nodes for %q to be removed", handler.netName)
	}
	if _, ok := c.nodeActive[handler.netName]; ok {
		t.Fatalf("expected configured state for %q to be removed", handler.netName)
	}
	if _, ok := c.nodeCache[handler.netName]; ok {
		t.Fatalf("expected applied node cache for %q to be removed", handler.netName)
	}
	if _, ok := c.latestInformerNodeCache[handler.netName]; ok {
		t.Fatalf("expected latest informer node cache for %q to be removed", handler.netName)
	}
	if _, ok := c.lastSeenLiveNode[handler.netName]; ok {
		t.Fatalf("expected last-seen-live node cache for %q to be removed", handler.netName)
	}
}

func TestScopedNodeQueueKeyRoundTrip(t *testing.T) {
	key := scopedNodeQueueKey("node-a", "net-a")
	nodeName, netName := parseScopedNodeQueueKey(key)
	if nodeName != "node-a" || netName != "net-a" {
		t.Fatalf("unexpected parse result: node=%q net=%q", nodeName, netName)
	}
}

func TestReconcileUpdateScopedNetworkOnly(t *testing.T) {
	handlerA := &fakeNodeHandler{netName: "net-a"}
	handlerB := &fakeNodeHandler{netName: "net-b"}
	handlers := syncmap.NewSyncMap[NodeHandler]()
	handlers.Store(handlerA.netName, handlerA)
	handlers.Store(handlerB.netName, handlerB)

	c := &NodeController{
		networkManager:     networkmanager.Default().Interface(),
		handlers:           handlers,
		nodeReconciliation: map[string]map[string]bool{},
		nodeActive:         map[string]map[string]struct{}{},
		nodeCache:          map[string]map[string]*corev1.Node{},
		annotationCache:    NewNodeAnnotationCache(),
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}
	newState := c.annotationCache.UpdateNodeAnnotationState(node, true)

	if err := c.reconcileUpdate(context.Background(), handlerA, nil, node, "net-a", nil, newState); err != nil {
		t.Fatalf("reconcileUpdate returned error: %v", err)
	}
	if handlerA.reconcileCalls != 1 {
		t.Fatalf("expected net-a handler to be called once, got %d", handlerA.reconcileCalls)
	}
	if handlerB.reconcileCalls != 0 {
		t.Fatalf("expected net-b handler to not be called, got %d", handlerB.reconcileCalls)
	}
}

func TestReconcileNetworkWithPreflightScopesHandler(t *testing.T) {
	handlerA := &fakeNodeHandler{netName: "net-a"}
	handlerB := &fakeNodeHandler{netName: "net-b"}
	handlers := syncmap.NewSyncMap[NodeHandler]()
	handlers.Store(handlerA.netName, handlerA)
	handlers.Store(handlerB.netName, handlerB)

	c := &NodeController{
		nodeController: newNodeControllerForTest(1, nil),
		handlers:       handlers,
	}

	c.ReconcileNetworkWithPreflight("node-a", "net-a", func(handler NodeHandler) {
		handler.(*fakeNodeHandler).MarkGatewaySyncNeeded("node-a")
	})

	if len(handlerA.gatewaySyncs) != 1 || handlerA.gatewaySyncs[0] != "node-a" {
		t.Fatalf("expected net-a preflight for node-a, got %v", handlerA.gatewaySyncs)
	}
	if len(handlerB.gatewaySyncs) != 0 {
		t.Fatalf("expected net-b preflight to not run, got %v", handlerB.gatewaySyncs)
	}
}

// TestReconcileNetworkWithPreflightSerializesWithInFlightSync verifies that a
// preflight can't be interleaved with an in-flight node sync for the same
// network, so a sync that clears handler state at its end can't wipe a mark
// set by the preflight while the sync was running.
func TestReconcileNetworkWithPreflightSerializesWithInFlightSync(t *testing.T) {
	handler := &fakeNodeHandler{netName: "net-a"}
	handlers := syncmap.NewSyncMap[NodeHandler]()
	handlers.Store(handler.netName, handler)

	c := &NodeController{
		nodeController: newNodeControllerForTest(1, nil),
		handlers:       handlers,
	}

	var marked atomic.Bool
	syncStarted := make(chan struct{})
	finishSync := make(chan struct{})
	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		_ = c.handlers.DoWithLock(handler.netName, func(string) error {
			close(syncStarted)
			<-finishSync
			// a successful sync clears the "needs sync" mark
			marked.Store(false)
			return nil
		})
	}()
	<-syncStarted

	preflightDone := make(chan struct{})
	go func() {
		defer close(preflightDone)
		c.ReconcileNetworkWithPreflight("node-a", handler.netName, func(NodeHandler) {
			marked.Store(true)
		})
	}()

	select {
	case <-preflightDone:
		t.Fatal("expected preflight to wait for the in-flight sync")
	case <-time.After(100 * time.Millisecond):
	}

	close(finishSync)
	<-syncDone
	<-preflightDone

	if !marked.Load() {
		t.Fatal("expected mark set by preflight to survive the in-flight sync")
	}
}

func TestNodeControllerFiltersRemoteNetworkActivityByNodeName(t *testing.T) {
	if err := config.PrepareTestConfig(); err != nil {
		t.Fatalf("failed to prepare test config: %v", err)
	}
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	controller := &NodeController{networkManager: networkmanager.Default().Interface(), nodeName: "local-node"}
	remoteNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "remote-node",
			Annotations: map[string]string{
				util.OvnNodeZoneName: "local-node",
			},
		},
	}
	localNode := remoteNode.DeepCopy()
	localNode.Name = "local-node"
	localNode.Annotations[util.OvnNodeZoneName] = "some-other-zone"

	if controller.shouldFilterByRemoteNetworkActivity(remoteNode, "default") {
		t.Fatal("expected default network to skip dynamic UDN remote activity filtering")
	}
	if !controller.shouldFilterByRemoteNetworkActivity(remoteNode, "net-a") {
		t.Fatal("expected non-default network to apply dynamic UDN remote activity filtering")
	}
	if controller.shouldFilterByRemoteNetworkActivity(localNode, "net-a") {
		t.Fatal("expected the controller node to skip remote activity filtering regardless of its zone annotation")
	}
}

func TestReconcileUpdateFailureKeepsConfiguredCacheAndStoresLatestInformerNode(t *testing.T) {
	handler := &fakeNodeHandler{
		netName:      "net-a",
		reconcileErr: errors.New("reconcile failed"),
	}
	oldNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Annotations: map[string]string{"v": "old"}}}
	newNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Annotations: map[string]string{"v": "new"}}}

	c := &NodeController{
		networkManager:     networkmanager.Default().Interface(),
		handlers:           syncmap.NewSyncMap[NodeHandler](),
		nodeReconciliation: map[string]map[string]bool{},
		nodeActive:         map[string]map[string]struct{}{},
		nodeCache: map[string]map[string]*corev1.Node{
			handler.netName: {oldNode.Name: oldNode.DeepCopy()},
		},
		annotationCache: NewNodeAnnotationCache(),
	}

	newState := c.annotationCache.UpdateNodeAnnotationState(newNode, true)
	err := c.reconcileUpdate(context.Background(), handler, oldNode, newNode, handler.netName, nil, newState)
	if err == nil {
		t.Fatal("expected reconcileUpdate to fail")
	}

	cachedNode := c.getCachedNode(handler.netName, oldNode.Name)
	if cachedNode == nil || cachedNode.Annotations["v"] != "old" {
		t.Fatalf("expected configured cache to retain old node, got %#v", cachedNode)
	}

	latestInformerNode := c.getLatestInformerNode(handler.netName, oldNode.Name)
	if latestInformerNode == nil || latestInformerNode.Annotations["v"] != "new" {
		t.Fatalf("expected latest informer cache to store new node, got %#v", latestInformerNode)
	}
}

func TestReconcileDeleteFallsBackToLatestInformerNode(t *testing.T) {
	handler := &fakeNodeHandler{netName: "net-a"}
	newNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "node-a",
			Annotations: map[string]string{"cleanup": "needed"},
		},
	}

	c := &NodeController{
		networkManager:     networkmanager.Default().Interface(),
		handlers:           syncmap.NewSyncMap[NodeHandler](),
		nodeReconciliation: map[string]map[string]bool{},
		nodeActive:         map[string]map[string]struct{}{},
		nodeCache:          map[string]map[string]*corev1.Node{},
		annotationCache:    NewNodeAnnotationCache(),
	}
	c.setLatestInformerNode(handler.netName, newNode)

	if err := c.reconcileDelete(context.Background(), handler, newNode.Name, handler.netName, c.getCachedNode(handler.netName, newNode.Name), nil); err != nil {
		t.Fatalf("reconcileDelete returned error: %v", err)
	}
	if handler.deleteCalls != 1 {
		t.Fatalf("expected delete to be called once, got %d", handler.deleteCalls)
	}
	if handler.lastOldNode == nil || handler.lastOldNode.Annotations["cleanup"] != "needed" {
		t.Fatalf("expected delete to use latest informer node, got %#v", handler.lastOldNode)
	}
	if c.getLatestInformerNode(handler.netName, newNode.Name) != nil {
		t.Fatal("expected latest informer cache to be cleared after delete")
	}
}

func TestReconcileNodeRemoteNodeBecomesActiveTreatsAsAdd(t *testing.T) {
	if err := config.PrepareTestConfig(); err != nil {
		t.Fatalf("failed to prepare test config: %v", err)
	}
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	handler := &fakeNodeHandler{netName: "net-a"}
	handlers := syncmap.NewSyncMap[NodeHandler]()
	handlers.Store(handler.netName, handler)

	fakeNM := &fakeNodeActivityNetworkManager{active: true}
	c := &NodeController{
		nodeName:           "local-node",
		networkManager:     fakeNM,
		handlers:           handlers,
		nodeReconciliation: map[string]map[string]bool{},
		nodeActive:         map[string]map[string]struct{}{},
		nodeCache:          map[string]map[string]*corev1.Node{},
		annotationCache:    NewNodeAnnotationCache(),
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-a",
		},
	}
	c.nodeLister = newNodeLister(t, node)

	if err := c.reconcileNode(context.Background(), scopedNodeQueueKey(node.Name, handler.netName)); err != nil {
		t.Fatalf("reconcileNode returned error: %v", err)
	}
	if handler.reconcileCalls != 1 {
		t.Fatalf("expected remote active node to reconcile once, got %d calls", handler.reconcileCalls)
	}
	if handler.deleteCalls != 0 {
		t.Fatalf("expected no delete calls, got %d", handler.deleteCalls)
	}
	if !c.nodeHasNetwork(handler.netName, node.Name) {
		t.Fatal("expected node to be marked active")
	}
	if c.nodeNeedsReconciliation(handler.netName, node.Name) {
		t.Fatal("expected reconciliation marker to be cleared")
	}
}

func TestReconcileNodeRemoteNodeBecomesInactiveDeletes(t *testing.T) {
	if err := config.PrepareTestConfig(); err != nil {
		t.Fatalf("failed to prepare test config: %v", err)
	}
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	handler := &fakeNodeHandler{netName: "net-a"}
	handlers := syncmap.NewSyncMap[NodeHandler]()
	handlers.Store(handler.netName, handler)

	oldNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-a",
		},
	}

	c := &NodeController{
		nodeName:           "local-node",
		networkManager:     &fakeNodeActivityNetworkManager{active: false},
		handlers:           handlers,
		nodeReconciliation: map[string]map[string]bool{},
		nodeActive: map[string]map[string]struct{}{
			handler.netName: {"node-a": {}},
		},
		nodeCache: map[string]map[string]*corev1.Node{
			handler.netName: {"node-a": oldNode.DeepCopy()},
		},
		annotationCache: NewNodeAnnotationCache(),
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-a",
		},
	}
	c.nodeLister = newNodeLister(t, node)

	if err := c.reconcileNode(context.Background(), scopedNodeQueueKey(node.Name, handler.netName)); err != nil {
		t.Fatalf("reconcileNode returned error: %v", err)
	}
	if handler.reconcileCalls != 0 {
		t.Fatalf("expected inactive node to skip add/update, got %d reconcile calls", handler.reconcileCalls)
	}
	if handler.deleteCalls != 1 {
		t.Fatalf("expected inactive node to invoke delete once, got %d", handler.deleteCalls)
	}
	if c.nodeHasNetwork(handler.netName, node.Name) {
		t.Fatal("expected node configured state to remain inactive")
	}
	if c.nodeNeedsDeleteReconciliation(handler.netName, node.Name) {
		t.Fatal("expected delete reconciliation marker to be cleared")
	}
}

func TestReconcileNodeUnscopedKeyOnlyReconcilesChangedNetwork(t *testing.T) {
	handlerA := &fakeNodeHandler{netName: "net-a"}
	handlerB := &fakeNodeHandler{netName: "net-b"}
	handlers := syncmap.NewSyncMap[NodeHandler]()
	handlers.Store(handlerA.netName, handlerA)
	handlers.Store(handlerB.netName, handlerB)

	oldNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-a",
			Annotations: map[string]string{
				"k8s.ovn.org/node-subnets": `{"net-a":"10.1.0.0/24","net-b":"10.2.0.0/24"}`,
			},
		},
	}
	// Only net-a's subnet entry changes.
	newNode := oldNode.DeepCopy()
	newNode.Annotations["k8s.ovn.org/node-subnets"] = `{"net-a":"10.1.1.0/24","net-b":"10.2.0.0/24"}`

	c := &NodeController{
		networkManager:     networkmanager.Default().Interface(),
		handlers:           handlers,
		nodeReconciliation: map[string]map[string]bool{},
		nodeActive: map[string]map[string]struct{}{
			handlerA.netName: {"node-a": {}},
			handlerB.netName: {"node-a": {}},
		},
		nodeCache: map[string]map[string]*corev1.Node{
			handlerA.netName: {"node-a": oldNode.DeepCopy()},
			handlerB.netName: {"node-a": oldNode.DeepCopy()},
		},
		// The unscoped dispatch filter compares against lastSeenLiveNode, not
		// nodeCache (see networkNeedsReconcile); seed it to the same steady
		// state baseline the test's nodeCache represents.
		lastSeenLiveNode: map[string]map[string]*corev1.Node{
			handlerA.netName: {"node-a": oldNode.DeepCopy()},
			handlerB.netName: {"node-a": oldNode.DeepCopy()},
		},
		annotationCache: NewNodeAnnotationCache(),
	}
	c.nodeLister = newNodeLister(t, newNode)
	c.nodeController = controller.NewController("topology-test-node-controller", &controller.ControllerConfig[corev1.Node]{
		Reconcile:   c.reconcileNode,
		Threadiness: 1,
		MaxAttempts: 1,
	})
	if err := controller.Start(c.nodeController); err != nil {
		t.Fatalf("failed to start node controller: %v", err)
	}
	defer controller.Stop(c.nodeController)

	g := gomega.NewWithT(t)

	// Feed an unscoped node key, the same key shape delivered for a remote
	// node event through the shared queue.
	c.nodeController.Reconcile(scopedNodeQueueKey(newNode.Name, ""))

	g.Eventually(handlerA.getReconcileCalls, 5*time.Second, 5*time.Millisecond).Should(gomega.Equal(1),
		"expected net-a handler to run once")
	// Give the (already satisfied) condition above time to settle, then make
	// sure net-b stays untouched instead of racing a one-shot read.
	g.Consistently(handlerB.getReconcileCalls, 200*time.Millisecond, 20*time.Millisecond).Should(gomega.Equal(0),
		"expected net-b handler to not run")
}

func TestReconcileNodeDeleteCacheMissStillClearsState(t *testing.T) {
	handler := &fakeNodeHandler{netName: "net-a"}
	handlers := syncmap.NewSyncMap[NodeHandler]()
	handlers.Store(handler.netName, handler)

	c := &NodeController{
		name:               "topology-test",
		networkManager:     &fakeNodeActivityNetworkManager{active: false},
		nodeLister:         newNodeLister(t),
		handlers:           handlers,
		nodeReconciliation: map[string]map[string]bool{handler.netName: {"node-a": true}},
		nodeActive:         map[string]map[string]struct{}{handler.netName: {"node-a": {}}},
		nodeCache:          map[string]map[string]*corev1.Node{},
		annotationCache:    NewNodeAnnotationCache(),
	}

	if err := c.reconcileNode(context.Background(), scopedNodeQueueKey("node-a", handler.netName)); err != nil {
		t.Fatalf("reconcileNode returned error: %v", err)
	}
	if handler.deleteCalls != 1 {
		t.Fatalf("expected cache-miss delete to invoke handler once, got %d delete calls", handler.deleteCalls)
	}
	if c.nodeHasNetwork(handler.netName, "node-a") {
		t.Fatal("expected node active state to be cleared")
	}
	if c.nodeNeedsDeleteReconciliation(handler.netName, "node-a") {
		t.Fatal("expected delete reconciliation marker to be cleared")
	}
}

func TestReconcileNetworkRoutesLocalNodeToDedicatedQueue(t *testing.T) {
	const netName = "net-a"
	shared := make(chan string, 10)
	local := make(chan string, 10)
	newQueue := func(name string, keys chan<- string) controller.Reconciler {
		return controller.NewReconciler(name, &controller.ReconcilerConfig{
			Reconcile:   func(_ context.Context, key string) error { keys <- key; return nil },
			Threadiness: 1,
		})
	}
	c := &NodeController{
		name:                "topology-test",
		nodeName:            "local-node",
		nodeController:      newQueue("topology-test-shared", shared).(controller.Controller),
		localNodeController: newQueue("topology-test-local", local),
	}
	if err := controller.Start(c.nodeController, c.localNodeController); err != nil {
		t.Fatalf("failed to start queues: %v", err)
	}
	defer controller.Stop(c.nodeController, c.localNodeController)

	c.ReconcileNetwork("remote-node", netName)
	c.ReconcileNetwork("local-node", netName)

	expect := func(queue string, keys <-chan string, want string) {
		t.Helper()
		select {
		case got := <-keys:
			if got != want {
				t.Fatalf("%s queue got %q, want %q", queue, got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s queue did not get %q", queue, want)
		}
	}
	expect("shared", shared, scopedNodeQueueKey("remote-node", netName))
	expect("local", local, scopedNodeQueueKey("local-node", netName))
	select {
	case key := <-shared:
		t.Fatalf("the local node must not be queued on the shared queue, got %q", key)
	case key := <-local:
		t.Fatalf("the remote node must not be queued on the local queue, got %q", key)
	case <-time.After(300 * time.Millisecond):
	}
}

// countingHandler fails the first failures reconciles of a node.
type countingHandler struct {
	fakeNodeHandler
	failures int32
	calls    atomic.Int32
}

func (h *countingHandler) ReconcileNode(_ context.Context, _, newNode *corev1.Node, _, _ *NodeAnnotationState) error {
	if newNode == nil {
		return nil
	}
	if h.calls.Add(1) <= h.failures {
		return util.NewAnnotationNotSetError("annotation not found for node %q", newNode.Name)
	}
	return nil
}

func TestLocalNodeQueueRetriesUntilReconcileSucceeds(t *testing.T) {
	const netName = "net-a"
	if err := config.PrepareTestConfig(); err != nil {
		t.Fatalf("failed to prepare test config: %v", err)
	}
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = false
	localNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "local-node"}}
	c := &NodeController{
		name:               "topology-test",
		nodeName:           localNode.Name,
		networkManager:     networkmanager.Default().Interface(),
		nodeController:     newNodeControllerForTest(1, nil),
		nodeLister:         newNodeLister(t, localNode),
		handlers:           syncmap.NewSyncMap[NodeHandler](),
		nodeReconciliation: map[string]map[string]bool{},
		nodeActive:         map[string]map[string]struct{}{},
		nodeCache:          map[string]map[string]*corev1.Node{},
		annotationCache:    NewNodeAnnotationCache(),
	}
	c.localNodeController = controller.NewReconciler("topology-test-local", &controller.ReconcilerConfig{
		Reconcile:   c.reconcileNode,
		Threadiness: 1,
		MaxAttempts: controller.InfiniteAttempts,
	})
	handler := &countingHandler{fakeNodeHandler: fakeNodeHandler{netName: netName}, failures: 2}

	if err := c.RegisterNetworkController(handler); err != nil {
		t.Fatalf("unexpected register error: %v", err)
	}
	if err := controller.Start(c.nodeController, c.localNodeController); err != nil {
		t.Fatalf("failed to start queues: %v", err)
	}
	defer controller.Stop(c.nodeController, c.localNodeController)

	deadline := time.Now().Add(10 * time.Second)
	for handler.calls.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("expected the local node to be retried until it succeeded, calls=%d", handler.calls.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	if got := handler.calls.Load(); got != 3 {
		t.Fatalf("expected no reconcile after success, calls=%d", got)
	}
}

// newLocalQueueControllerForTest builds a controller whose shared and local queues only record the
// keys they receive, so tests can see which queue a node was routed to.
func newLocalQueueControllerForTest(t *testing.T, nodeName string, shared, local chan<- string, nodes ...*corev1.Node) *NodeController {
	t.Helper()
	if err := config.PrepareTestConfig(); err != nil {
		t.Fatalf("failed to prepare test config: %v", err)
	}
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = false
	newQueue := func(name string, keys chan<- string) controller.Reconciler {
		return controller.NewReconciler(name, &controller.ReconcilerConfig{
			Reconcile:   func(_ context.Context, key string) error { keys <- key; return nil },
			Threadiness: 1,
		})
	}
	return &NodeController{
		name:                "topology-test",
		nodeName:            nodeName,
		networkManager:      networkmanager.Default().Interface(),
		nodeController:      newQueue("topology-test-shared", shared).(controller.Controller),
		localNodeController: newQueue("topology-test-local", local),
		nodeLister:          newNodeLister(t, nodes...),
		handlers:            syncmap.NewSyncMap[NodeHandler](),
		nodeReconciliation:  map[string]map[string]bool{},
		nodeActive:          map[string]map[string]struct{}{},
		nodeCache:           map[string]map[string]*corev1.Node{},
		annotationCache:     NewNodeAnnotationCache(),
	}
}

// expectKeys fails unless exactly the wanted keys arrive on the channel.
func expectKeys(t *testing.T, queue string, keys <-chan string, want ...string) {
	t.Helper()
	remaining := map[string]bool{}
	for _, key := range want {
		remaining[key] = true
	}
	for len(remaining) > 0 {
		select {
		case key := <-keys:
			if !remaining[key] {
				t.Fatalf("%s queue got unexpected key %q", queue, key)
			}
			delete(remaining, key)
		case <-time.After(10 * time.Second):
			t.Fatalf("%s queue did not get %v", queue, remaining)
		}
	}
	select {
	case key := <-keys:
		t.Fatalf("%s queue got unexpected extra key %q", queue, key)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestBootstrapReconcilesLocalNodeSynchronously(t *testing.T) {
	const netName = "net-a"
	localNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "local-node"}}
	remoteNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "remote-node"}}
	shared, local := make(chan string, 10), make(chan string, 10)
	c := newLocalQueueControllerForTest(t, localNode.Name, shared, local, localNode, remoteNode)
	handler := &fakeNodeHandler{netName: netName}

	if err := c.RegisterNetworkController(handler); err != nil {
		t.Fatalf("unexpected register error: %v", err)
	}
	// No queue is running yet, so only the synchronous reconcile can have happened.
	if handler.reconcileCalls != 1 || handler.lastOldNode != nil {
		t.Fatalf("expected the local node reconciled once as an add before register returned, calls=%d old=%v",
			handler.reconcileCalls, handler.lastOldNode)
	}

	if err := controller.Start(c.nodeController, c.localNodeController); err != nil {
		t.Fatalf("failed to start queues: %v", err)
	}
	defer controller.Stop(c.nodeController, c.localNodeController)
	expectKeys(t, "shared", shared, scopedNodeQueueKey(remoteNode.Name, netName))
	expectKeys(t, "local", local)
}

func TestBootstrapRetriesFailedLocalNodeOnLocalQueue(t *testing.T) {
	const netName = "net-a"
	localNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "local-node"}}
	remoteNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "remote-node"}}
	shared, local := make(chan string, 10), make(chan string, 10)
	c := newLocalQueueControllerForTest(t, localNode.Name, shared, local, localNode, remoteNode)
	handler := &fakeNodeHandler{netName: netName, reconcileErr: errors.New("annotations not set")}

	if err := c.RegisterNetworkController(handler); err != nil {
		t.Fatalf("a failed local node reconcile must not fail the bootstrap: %v", err)
	}
	if _, ok := c.handlers.Load(netName); !ok {
		t.Fatal("expected the handler to stay registered")
	}
	if !c.nodeNeedsReconciliation(netName, localNode.Name) {
		t.Fatal("expected the failed local node to still be treated as a new node")
	}

	if err := controller.Start(c.nodeController, c.localNodeController); err != nil {
		t.Fatalf("failed to start queues: %v", err)
	}
	defer controller.Stop(c.nodeController, c.localNodeController)
	expectKeys(t, "local", local, scopedNodeQueueKey(localNode.Name, netName))
	expectKeys(t, "shared", shared, scopedNodeQueueKey(remoteNode.Name, netName))
}

func TestLocalNodeEventsSkipSharedQueue(t *testing.T) {
	const netName = "net-a"
	localNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "local-node"}}
	remoteNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "remote-node"}}
	shared, local := make(chan string, 10), make(chan string, 10)
	c := newLocalQueueControllerForTest(t, localNode.Name, shared, local, localNode, remoteNode)
	c.handlers.Store(netName, &fakeNodeHandler{netName: netName})
	if err := controller.Start(c.nodeController, c.localNodeController); err != nil {
		t.Fatalf("failed to start queues: %v", err)
	}
	defer controller.Stop(c.nodeController, c.localNodeController)

	if c.nodeNeedsReconcile(localNode, localNode) {
		t.Fatal("expected local node events not to be queued on the shared queue")
	}
	if !c.nodeNeedsReconcile(remoteNode, remoteNode) {
		t.Fatal("expected remote node events to be queued on the shared queue")
	}
	expectKeys(t, "local", local, scopedNodeQueueKey(localNode.Name, netName))
	expectKeys(t, "shared", shared)
}

// TestNetworkNeedsReconcileChassisOnlyChangeDispatches confirms a change to a
// node-wide annotation (chassis ID) that is not part of any per-network
// composite blob is not filtered out by the per-network dispatch optimization.
// nodeActive marks the network active for the node so the active-status check
// in networkNeedsReconcile matches the fake network manager's always-active
// response; otherwise that check alone would short-circuit the function
// before it ever reaches the chassis-annotation comparison being tested.
func TestNetworkNeedsReconcileChassisOnlyChangeDispatches(t *testing.T) {
	const netName = "net-a"
	c := &NodeController{
		networkManager:  networkmanager.Default().Interface(),
		nodeActive:      map[string]map[string]struct{}{netName: {"node-a": {}}},
		annotationCache: NewNodeAnnotationCache(),
	}

	oldNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "node-a",
			Annotations: map[string]string{util.OvnNodeChassisID: "chassis-1"},
		},
	}
	unchangedNode := oldNode.DeepCopy()
	unchangedState := c.annotationCache.updateNodeAnnotationState(unchangedNode, false)
	if c.networkNeedsReconcile(netName, oldNode, unchangedNode, unchangedState) {
		t.Fatal("expected an unchanged node to not require reconciliation")
	}

	newNode := oldNode.DeepCopy()
	newNode.Annotations[util.OvnNodeChassisID] = "chassis-2"
	newState := c.annotationCache.updateNodeAnnotationState(newNode, false)
	if !c.networkNeedsReconcile(netName, oldNode, newNode, newState) {
		t.Fatal("expected a chassis-ID-only change to require reconciliation")
	}
}

// TestNodeSubnetAnnotationChangedForNetworkWithStateMissingAnnotationIsChanged
// confirms that a node-subnets annotation going from allocated to missing is
// treated as a change, so the network is queued for re-allocation or
// annotation repair instead of being silently skipped.
func TestNodeSubnetAnnotationChangedForNetworkWithStateMissingAnnotationIsChanged(t *testing.T) {
	const netName = "net-a"
	cache := NewNodeAnnotationCache()

	oldNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "node-a",
			Annotations: map[string]string{types.NodeSubnetsAnnotation: `{"net-a":"10.1.0.0/24"}`},
		},
	}
	newNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-a",
		},
	}

	oldState := cache.updateNodeAnnotationState(oldNode, false)
	newState := cache.updateNodeAnnotationState(newNode, false)

	if !NodeSubnetAnnotationChangedForNetworkWithState(oldState, newState, netName) {
		t.Fatal("expected a valid-to-missing node-subnets annotation to be treated as changed")
	}
}

// TestNetworkNeedsReconcileNoHostSubnetLabelTransitionDispatches confirms a
// label-only change that flips util.NoHostSubnet's verdict for a node is not
// filtered out, even though no annotation or network activity changed. A
// registered handler (for example the cluster-manager network controller) can
// key cleanup decisions off this transition alone.
func TestNetworkNeedsReconcileNoHostSubnetLabelTransitionDispatches(t *testing.T) {
	if err := config.PrepareTestConfig(); err != nil {
		t.Fatalf("failed to prepare test config: %v", err)
	}
	originalNoHostSubnetNodes := config.Kubernetes.NoHostSubnetNodes
	t.Cleanup(func() {
		config.Kubernetes.NoHostSubnetNodes = originalNoHostSubnetNodes
	})
	config.Kubernetes.NoHostSubnetNodes = labels.SelectorFromSet(labels.Set{"no-hostsubnet": "true"})

	const netName = "net-a"
	c := &NodeController{
		networkManager:  networkmanager.Default().Interface(),
		nodeActive:      map[string]map[string]struct{}{netName: {"node-a": {}}},
		annotationCache: NewNodeAnnotationCache(),
	}

	oldNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-a",
		},
	}
	unchangedNode := oldNode.DeepCopy()
	unchangedState := c.annotationCache.updateNodeAnnotationState(unchangedNode, false)
	if c.networkNeedsReconcile(netName, oldNode, unchangedNode, unchangedState) {
		t.Fatal("expected an unchanged node to not require reconciliation")
	}

	newNode := oldNode.DeepCopy()
	newNode.Labels = map[string]string{"no-hostsubnet": "true"}
	newState := c.annotationCache.updateNodeAnnotationState(newNode, false)
	if !c.networkNeedsReconcile(netName, oldNode, newNode, newState) {
		t.Fatal("expected a NoHostSubnet label transition to require reconciliation")
	}
}

// TestNetworkNeedsReconcileRevertDuringInFlightReconcileStillDispatches confirms
// the unscoped dispatch filter does not miss a node reverting to its last
// *applied* value while a reconcile for a newer value is still in flight for
// that network. Comparing only against nodeCache (the last applied baseline,
// which is updated after a reconcile succeeds) would see the revert as "no
// change" and silently skip dispatch, leaving the handler's applied state
// permanently diverged from the live node. Comparing against lastSeenLiveNode
// (updated at filter-decision time, regardless of outcome) catches it.
func TestNetworkNeedsReconcileRevertDuringInFlightReconcileStillDispatches(t *testing.T) {
	const netName = "net-a"
	const nodeName = "node-a"

	handler := &fakeNodeHandler{netName: netName}
	handlers := syncmap.NewSyncMap[NodeHandler]()
	handlers.Store(netName, handler)

	v0 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        nodeName,
			Annotations: map[string]string{util.OvnNodeChassisID: "chassis-1"},
		},
	}
	v1 := v0.DeepCopy()
	v1.Annotations[util.OvnNodeChassisID] = "chassis-2"
	revertToV0 := v0.DeepCopy()

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(v0); err != nil {
		t.Fatalf("failed to seed node indexer: %v", err)
	}

	dispatched := make(chan string, 10)
	recordingController := controller.NewController("topology-test-recording", &controller.ControllerConfig[corev1.Node]{
		Reconcile: func(_ context.Context, key string) error {
			dispatched <- key
			return nil
		},
		Threadiness: 1,
	})
	if err := controller.Start(recordingController); err != nil {
		t.Fatalf("failed to start recording controller: %v", err)
	}
	defer controller.Stop(recordingController)

	c := &NodeController{
		networkManager:  networkmanager.Default().Interface(),
		nodeLister:      corelisters.NewNodeLister(indexer),
		nodeController:  recordingController,
		handlers:        handlers,
		nodeActive:      map[string]map[string]struct{}{netName: {nodeName: {}}},
		annotationCache: NewNodeAnnotationCache(),
		// nodeCache and lastSeenLiveNode both start at the steady-state
		// baseline (v0), matching a network with no in-flight work.
		nodeCache: map[string]map[string]*corev1.Node{
			netName: {nodeName: v0.DeepCopy()},
		},
		lastSeenLiveNode: map[string]map[string]*corev1.Node{
			netName: {nodeName: v0.DeepCopy()},
		},
	}

	expectDispatch := func(t *testing.T) {
		t.Helper()
		select {
		case key := <-dispatched:
			if key != scopedNodeQueueKey(nodeName, netName) {
				t.Fatalf("expected dispatch for %q, got %q", scopedNodeQueueKey(nodeName, netName), key)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for dispatch")
		}
	}
	expectNoDispatch := func(t *testing.T) {
		t.Helper()
		select {
		case key := <-dispatched:
			t.Fatalf("expected no dispatch, got %q", key)
		case <-time.After(200 * time.Millisecond):
		}
	}

	// Node changes v0 -> v1. nodeCache (applied baseline) stays at v0, as it
	// would while the resulting scoped reconcile for net-a is still running.
	if err := indexer.Update(v1); err != nil {
		t.Fatalf("failed to update node indexer: %v", err)
	}
	if err := c.reconcileNode(context.Background(), scopedNodeQueueKey(nodeName, "")); err != nil {
		t.Fatalf("reconcileNode returned error: %v", err)
	}
	expectDispatch(t)
	if got := c.getLastSeenLiveNode(netName, nodeName); got.Annotations[util.OvnNodeChassisID] != "chassis-2" {
		t.Fatalf("expected lastSeenLiveNode to be updated to v1, got %v", got.Annotations)
	}

	// Node reverts v1 -> v0, matching nodeCache's still-stale applied baseline
	// exactly. A filter comparing against nodeCache alone would see "no
	// change" here and skip dispatch.
	if err := indexer.Update(revertToV0); err != nil {
		t.Fatalf("failed to update node indexer: %v", err)
	}
	if err := c.reconcileNode(context.Background(), scopedNodeQueueKey(nodeName, "")); err != nil {
		t.Fatalf("reconcileNode returned error: %v", err)
	}
	expectDispatch(t)

	// A third, truly no-op event (same value again) should not dispatch.
	if err := c.reconcileNode(context.Background(), scopedNodeQueueKey(nodeName, "")); err != nil {
		t.Fatalf("reconcileNode returned error: %v", err)
	}
	expectNoDispatch(t)
}

// TestNetworkNeedsReconcileStaleScopedApplyStillDispatches confirms the
// unscoped dispatch filter also catches divergence introduced by a scoped
// reconcile applying a newer live value than the filter itself has seen.
//
// Sequence: node goes A -> B. The unscoped pass dispatches scoped reconcile
// S1 and records lastSeenLiveNode = B. Before S1 runs, the node moves on to
// C. S1 reads the node at its own execution time (not the B the unscoped
// pass saw) and applies C, so nodeCache becomes C. The node then reverts to
// B before the next unscoped pass runs. That pass's live value (B) now
// matches lastSeenLiveNode exactly, even though the applied state (C) has
// diverged from it. Only comparing against nodeCache too catches this.
func TestNetworkNeedsReconcileStaleScopedApplyStillDispatches(t *testing.T) {
	const netName = "net-a"
	const nodeName = "node-a"

	handler := &fakeNodeHandler{netName: netName}
	handlers := syncmap.NewSyncMap[NodeHandler]()
	handlers.Store(netName, handler)

	nodeWithChassis := func(chassis string) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        nodeName,
				Annotations: map[string]string{util.OvnNodeChassisID: chassis},
			},
		}
	}
	a := nodeWithChassis("chassis-a")
	b := nodeWithChassis("chassis-b")
	cNode := nodeWithChassis("chassis-c")

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(a); err != nil {
		t.Fatalf("failed to seed node indexer: %v", err)
	}

	dispatched := make(chan string, 10)
	recordingController := controller.NewController("topology-test-recording", &controller.ControllerConfig[corev1.Node]{
		Reconcile: func(_ context.Context, key string) error {
			dispatched <- key
			return nil
		},
		Threadiness: 1,
	})
	if err := controller.Start(recordingController); err != nil {
		t.Fatalf("failed to start recording controller: %v", err)
	}
	defer controller.Stop(recordingController)

	c := &NodeController{
		networkManager:  networkmanager.Default().Interface(),
		nodeLister:      corelisters.NewNodeLister(indexer),
		nodeController:  recordingController,
		handlers:        handlers,
		nodeActive:      map[string]map[string]struct{}{netName: {nodeName: {}}},
		annotationCache: NewNodeAnnotationCache(),
		nodeCache: map[string]map[string]*corev1.Node{
			netName: {nodeName: a.DeepCopy()},
		},
		lastSeenLiveNode: map[string]map[string]*corev1.Node{
			netName: {nodeName: a.DeepCopy()},
		},
	}

	drainDispatch := func(t *testing.T) {
		t.Helper()
		select {
		case key := <-dispatched:
			if key != scopedNodeQueueKey(nodeName, netName) {
				t.Fatalf("expected dispatch for %q, got %q", scopedNodeQueueKey(nodeName, netName), key)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for dispatch")
		}
	}
	expectNoDispatch := func(t *testing.T) {
		t.Helper()
		select {
		case key := <-dispatched:
			t.Fatalf("expected no dispatch, got %q", key)
		case <-time.After(200 * time.Millisecond):
		}
	}

	// A -> B: the unscoped pass dispatches S1 and records lastSeenLiveNode = B.
	if err := indexer.Update(b); err != nil {
		t.Fatalf("failed to update node indexer: %v", err)
	}
	if err := c.reconcileNode(context.Background(), scopedNodeQueueKey(nodeName, "")); err != nil {
		t.Fatalf("reconcileNode returned error: %v", err)
	}
	drainDispatch(t)

	// The node moves on to C before S1 runs.
	if err := indexer.Update(cNode); err != nil {
		t.Fatalf("failed to update node indexer: %v", err)
	}

	// Simulate S1 executing now: it reads the node at its own execution time
	// (C, not the B the unscoped pass saw) and applies it, caching C.
	if err := c.reconcileNode(context.Background(), scopedNodeQueueKey(nodeName, netName)); err != nil {
		t.Fatalf("scoped reconcileNode returned error: %v", err)
	}
	if got := c.getCachedNode(netName, nodeName); got.Annotations[util.OvnNodeChassisID] != "chassis-c" {
		t.Fatalf("expected nodeCache to be applied to c, got %v", got.Annotations)
	}

	// The node reverts to B before the next unscoped pass runs. B exactly
	// matches lastSeenLiveNode, but the applied state (C) has diverged from
	// it, so a follow-up reconcile is still required.
	if err := indexer.Update(b.DeepCopy()); err != nil {
		t.Fatalf("failed to update node indexer: %v", err)
	}
	if err := c.reconcileNode(context.Background(), scopedNodeQueueKey(nodeName, "")); err != nil {
		t.Fatalf("reconcileNode returned error: %v", err)
	}
	drainDispatch(t)

	// Simulate that follow-up reconcile (S2) actually running and converging
	// nodeCache back to b, matching the live and last-seen values.
	if err := c.reconcileNode(context.Background(), scopedNodeQueueKey(nodeName, netName)); err != nil {
		t.Fatalf("scoped reconcileNode returned error: %v", err)
	}
	if got := c.getCachedNode(netName, nodeName); got.Annotations[util.OvnNodeChassisID] != "chassis-b" {
		t.Fatalf("expected nodeCache to converge back to b, got %v", got.Annotations)
	}

	// A true no-op (same value again) should not dispatch.
	if err := c.reconcileNode(context.Background(), scopedNodeQueueKey(nodeName, "")); err != nil {
		t.Fatalf("reconcileNode returned error: %v", err)
	}
	expectNoDispatch(t)
}

// TestNetworkNeedsReconcileNetworkIDOnlyChangeDispatches confirms a change to
// netName's own entry in the network-ids annotation dispatches the handler
// even when no subnet, gateway, or other node-wide state changed. A handler's
// cleanup path (for example removing a stale network ID left on an inactive
// node) can depend on this annotation alone.
func TestNetworkNeedsReconcileNetworkIDOnlyChangeDispatches(t *testing.T) {
	c := &NodeController{
		networkManager: networkmanager.Default().Interface(),
		nodeActive: map[string]map[string]struct{}{
			"net-a": {"node-a": {}},
			"net-b": {"node-a": {}},
		},
		annotationCache: NewNodeAnnotationCache(),
	}

	oldNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "node-a",
			Annotations: map[string]string{util.OvnNetworkIDs: `{"net-a":"5","net-b":"6"}`},
		},
	}

	// Only net-a's own entry changes: net-a's handler must dispatch, net-b's
	// must not.
	newNode := oldNode.DeepCopy()
	newNode.Annotations[util.OvnNetworkIDs] = `{"net-a":"7","net-b":"6"}`
	newState := c.annotationCache.updateNodeAnnotationState(newNode, false)
	if !c.networkNeedsReconcile("net-a", oldNode, newNode, newState) {
		t.Fatal("expected a network-ID-only change for net-a to require reconciliation")
	}
	if c.networkNeedsReconcile("net-b", oldNode, newNode, newState) {
		t.Fatal("expected a network-ID change for a different network to not require reconciliation")
	}
}

// TestSetLastSeenLiveNodeIfRegisteredSkipsDeregisteredNetwork confirms the
// combined presence-check-and-write used by the unscoped dispatch filter does
// not recreate lastSeenLiveNode for a network that has no registered handler,
// closing the race where a deregistration's cleanup could otherwise be
// followed by a stale write for the same network name.
func TestSetLastSeenLiveNodeIfRegisteredSkipsDeregisteredNetwork(t *testing.T) {
	const netName = "net-a"
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}

	c := &NodeController{
		handlers: syncmap.NewSyncMap[NodeHandler](),
	}

	// No handler registered for netName: the write must be skipped.
	c.setLastSeenLiveNodeIfRegistered(netName, node)
	if got := c.getLastSeenLiveNode(netName, node.Name); got != nil {
		t.Fatalf("expected no write for an unregistered network, got %v", got)
	}

	// Once registered, the write must land.
	c.handlers.Store(netName, &fakeNodeHandler{netName: netName})
	c.setLastSeenLiveNodeIfRegistered(netName, node)
	if got := c.getLastSeenLiveNode(netName, node.Name); got != node {
		t.Fatalf("expected the write to land for a registered network, got %v", got)
	}

	// After deregistration-style removal, a late write must be skipped again,
	// even though the map entry already exists from the previous write.
	c.handlers.Delete(netName)
	other := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"x": "y"}}}
	c.setLastSeenLiveNodeIfRegistered(netName, other)
	if got := c.getLastSeenLiveNode(netName, node.Name); got != node {
		t.Fatalf("expected the stale entry to be left untouched after deregistration, got %v", got)
	}
}

// blockingHandler reports each ReconcileNode call on calls and waits for a
// signal on proceed before returning, letting a test pause a scoped reconcile
// mid-flight to control interleaving with the unscoped dispatch filter.
type blockingHandler struct {
	netName string
	calls   chan *corev1.Node
	proceed chan struct{}
}

func (h *blockingHandler) GetNetworkName() string { return h.netName }

func (h *blockingHandler) ReconcileNode(_ context.Context, _, newNode *corev1.Node, _, _ *NodeAnnotationState) error {
	h.calls <- newNode
	<-h.proceed
	return nil
}

func (h *blockingHandler) SyncNodes(_ []*corev1.Node) error { return nil }

// TestUnscopedFilterConvergesWithRealQueueDuringInFlightReconcile is an
// end-to-end check, using the real workqueue instead of direct method calls,
// that a scoped reconcile left in flight while the live node changes further
// does not leave applied state permanently diverged. It relies on the
// standard workqueue guarantee that a key marked dirty while already being
// processed is redelivered once that processing finishes, which is what lets
// the unscoped filter's dispatch calls (rather than a dedicated "in flight"
// marker) be sufficient.
func TestUnscopedFilterConvergesWithRealQueueDuringInFlightReconcile(t *testing.T) {
	const netName = "net-a"
	const nodeName = "node-a"

	nodeWithChassis := func(chassis string) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        nodeName,
				Annotations: map[string]string{util.OvnNodeChassisID: chassis},
			},
		}
	}
	a := nodeWithChassis("chassis-a")
	b := nodeWithChassis("chassis-b")

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(a); err != nil {
		t.Fatalf("failed to seed node indexer: %v", err)
	}

	handler := &blockingHandler{netName: netName, calls: make(chan *corev1.Node, 10), proceed: make(chan struct{})}
	handlers := syncmap.NewSyncMap[NodeHandler]()
	handlers.Store(netName, handler)

	c := &NodeController{
		networkManager:  networkmanager.Default().Interface(),
		nodeLister:      corelisters.NewNodeLister(indexer),
		handlers:        handlers,
		nodeActive:      map[string]map[string]struct{}{netName: {nodeName: {}}},
		annotationCache: NewNodeAnnotationCache(),
		nodeCache: map[string]map[string]*corev1.Node{
			netName: {nodeName: a.DeepCopy()},
		},
		lastSeenLiveNode: map[string]map[string]*corev1.Node{
			netName: {nodeName: a.DeepCopy()},
		},
	}
	// Threadiness > 1 so the second unscoped pass (step below) can run on a
	// different worker while the first scoped reconcile is blocked.
	c.nodeController = controller.NewController("topology-test-converge", &controller.ControllerConfig[corev1.Node]{
		Reconcile:   c.reconcileNode,
		Threadiness: 2,
		MaxAttempts: 1,
	})
	if err := controller.Start(c.nodeController); err != nil {
		t.Fatalf("failed to start node controller: %v", err)
	}
	defer controller.Stop(c.nodeController)

	recvCall := func(t *testing.T) *corev1.Node {
		t.Helper()
		select {
		case n := <-handler.calls:
			return n
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for ReconcileNode call")
			return nil
		}
	}
	noCall := func(t *testing.T) {
		t.Helper()
		select {
		case n := <-handler.calls:
			t.Fatalf("expected no ReconcileNode call, got %v", n.Annotations)
		case <-time.After(200 * time.Millisecond):
		}
	}

	// a -> b: queue the unscoped key. The resulting scoped reconcile reads b
	// and blocks inside ReconcileNode, holding netName's handler lock.
	if err := indexer.Update(b); err != nil {
		t.Fatalf("failed to update node indexer: %v", err)
	}
	c.nodeController.Reconcile(scopedNodeQueueKey(nodeName, ""))
	inFlight := recvCall(t)
	if inFlight.Annotations[util.OvnNodeChassisID] != "chassis-b" {
		t.Fatalf("expected in-flight reconcile for b, got %v", inFlight.Annotations)
	}

	// While that reconcile is still blocked, the node reverts to a. Queue
	// another unscoped pass for it; it must not call the still-blocked
	// handler again (same key, already processing), but must mark it dirty.
	if err := indexer.Update(a.DeepCopy()); err != nil {
		t.Fatalf("failed to update node indexer: %v", err)
	}
	c.nodeController.Reconcile(scopedNodeQueueKey(nodeName, ""))
	noCall(t)

	// Let the in-flight reconcile for b finish and commit it to nodeCache.
	handler.proceed <- struct{}{}
	gomega.NewWithT(t).Eventually(func() string {
		got := c.getCachedNode(netName, nodeName)
		if got == nil {
			return ""
		}
		return got.Annotations[util.OvnNodeChassisID]
	}, 2*time.Second, 10*time.Millisecond).Should(gomega.Equal("chassis-b"),
		"expected b to be committed before the follow-up runs")

	// The follow-up reconcile the revert queued must now run and read the
	// live value (a), converging applied state back to it.
	followUp := recvCall(t)
	if followUp.Annotations[util.OvnNodeChassisID] != "chassis-a" {
		t.Fatalf("expected the follow-up reconcile to read a, got %v", followUp.Annotations)
	}
	handler.proceed <- struct{}{}

	gomega.NewWithT(t).Eventually(func() string {
		got := c.getCachedNode(netName, nodeName)
		if got == nil {
			return ""
		}
		return got.Annotations[util.OvnNodeChassisID]
	}, 2*time.Second, 10*time.Millisecond).Should(gomega.Equal("chassis-a"))
}
