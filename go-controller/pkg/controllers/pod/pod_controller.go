// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package pod

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kubevirt"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/metrics"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/metrics/recorders"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/syncmap"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// NetworkHandler reconciles pod state for a single network.
type NetworkHandler interface {
	GetNetworkName() string
	// SyncPods performs the initial full-network sync before per-pod
	// reconciliation is queued for the handler. The returned UIDs identify
	// listed pods confirmed to have no retained state requiring teardown.
	// Uncertain ownership must be omitted; nil preserves all bootstrap entries.
	SyncPods(ctx context.Context, pods []*corev1.Pod) (sets.Set[apitypes.UID], error)
	// PodExpectedOnNetwork returns whether the pod should exist on the network.
	PodExpectedOnNetwork(pod *corev1.Pod) (bool, error)
	// ReconcilePod is the single level-driven entry point. newPod == nil means
	// teardown, with lastState carrying the state returned by the last
	// successful reconcile of the pod, if any. On success it returns the state
	// to cache for the eventual teardown. PodConfigurationError and
	// ErrPodAnnotationPending leave applied state unchanged until the next event.
	ReconcilePod(ctx context.Context, oldPod, newPod *corev1.Pod, lastState interface{}) (interface{}, error)
}

// ErrPodAnnotationPending waits for the cluster manager or CNI to publish
// the pod annotation. The pod update will queue another attempt.
var ErrPodAnnotationPending = errors.New("waiting for pod network annotation")

// PodConfigurationError rejects invalid desired configuration until a later
// observation. The controller records the error and retains the last successful
// pod snapshot, so rejected input is never treated as applied networking.
type PodConfigurationError struct {
	Err error
}

func (e *PodConfigurationError) Error() string { return e.Err.Error() }
func (e *PodConfigurationError) Unwrap() error { return e.Err }

// ErrorRecorder records reconcile failures for handlers that expose
// user-visible Kubernetes events.
type ErrorRecorder interface {
	RecordPodError(pod *corev1.Pod, reason string, err error)
}

// RelatedPodHandler requeues pods that share external state with the current pod.
type RelatedPodHandler interface {
	RelatedPodKeys(pod *corev1.Pod) ([]string, error)
}

// podEntry is the level-driven record for a pod on a network. All fields are
// guarded by Controller.stateMu. Pod objects are shared informer references
// and MUST NOT be modified.
type podEntry struct {
	// observing is the lister snapshot currently being checked for eligibility.
	// It lets a delete retain the matching tombstone before the first markSeen,
	// without treating an unrelated pod as having applied network state.
	observing *corev1.Pod
	// A replacement can disappear while an older UID still owns applied state.
	// Keep its delete metadata until that older generation has been cleaned up.
	pendingDeletes map[apitypes.UID]podDeleteObservation
	// applied is the last successfully reconciled pod, nil while no reconcile
	// has succeeded yet.
	applied *corev1.Pod
	// lastSeen is the newest informer object observed for the pod, recorded on
	// every reconcile attempt and informer update so teardown always has a pod
	// object even when every reconcile failed.
	lastSeen *corev1.Pod
	// lastSeenSequence orders lister reads and delete observations without
	// relying on ResourceVersion formatting or comparison semantics.
	lastSeenSequence uint64
	// lastSeenDeleted distinguishes a bootstrap seed from an informer tombstone.
	// A late old-UID tombstone must replace a listed same-name replacement while
	// the network is still initializing.
	lastSeenDeleted bool
	// bootstrap is the pod passed to SyncPods. Keep it separate from informer
	// tombstones because SyncPods may retain durable state for this UID while
	// rapid same-name replacements are created and deleted.
	bootstrap *corev1.Pod
	// state is the handler state returned by the last successful reconcile.
	state interface{}
	// Related-pod lookups may fail after cleanup has released IPAM. Retain
	// those retries separately so they cannot block a replacement pod's setup.
	pendingRelated map[apitypes.UID]relatedPodRetry
	// lastErr dedups error events to one per failure streak.
	lastErr    string
	lastErrUID apitypes.UID
}

type relatedPodRetry struct {
	pod *corev1.Pod
	err error
}

type podDeleteObservation struct {
	pod      *corev1.Pod
	sequence uint64
}

// podEntryUID returns the next UID the entry must reconcile, preferring applied
// state, a delete tombstone, the bootstrap snapshot, lastSeen, then pending deletes.
func podEntryUID(entry *podEntry) apitypes.UID {
	if entry.applied != nil {
		return entry.applied.UID
	}
	if entry.lastSeenDeleted && entry.lastSeen != nil {
		return entry.lastSeen.UID
	}
	if entry.bootstrap != nil {
		return entry.bootstrap.UID
	}
	if entry.lastSeen != nil {
		return entry.lastSeen.UID
	}
	var uid apitypes.UID
	var sequence uint64
	for pendingUID, observation := range entry.pendingDeletes {
		if sequence == 0 || observation.sequence < sequence {
			uid, sequence = pendingUID, observation.sequence
		}
	}
	return uid
}

// NetworkRegistration reports completion of the initial pod attempts. Shutdown
// and cancellation return an error; an individual failed reconcile still counts
// as an attempt and remains queued for retry.
type NetworkRegistration struct {
	network *activeNetwork
}

// Done closes when the initial attempts finish or registration is interrupted.
func (r *NetworkRegistration) Done() <-chan struct{} {
	return r.network.done
}

// Wait waits for the initial attempts and cancels this network's work if startup
// is interrupted. The caller must deregister the network when Wait fails.
func (r *NetworkRegistration) Wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		r.network.cancel()
		return ctx.Err()
	case <-r.network.done:
		if err := ctx.Err(); err != nil {
			r.network.cancel()
			return err
		}
		r.network.mu.Lock()
		defer r.network.mu.Unlock()
		return r.network.startErr
	}
}

// activeNetwork tracks a registered handler and its lifecycle: in-flight
// reconciles for deregistration draining, and the initial-listing barrier.
type activeNetwork struct {
	handler NetworkHandler

	// mu protects lifecycle state. Workers buffer keys during bootstrap instead
	// of blocking the shared worker pool behind SyncPods.
	mu       sync.Mutex
	closed   bool
	ready    bool
	buffered sets.Set[string]
	// A node replay can arrive while setup is committing an older port.
	// Apply the invalidation under the pod lock before the next attempt.
	invalidations map[string]map[apitypes.UID]func()
	ctx           context.Context
	cancel        context.CancelFunc
	startErr      error
	wg            sync.WaitGroup
	doneOnce      sync.Once
	// initializing is guarded by Controller.networksMu. It lets delete callbacks
	// preserve tombstones during the small window before the bootstrap listing is
	// seeded into entries.
	initializing bool
	// pending tracks initial-listing pods not yet attempted; done is closed
	// once every one of them has been reconciled at least once, successfully
	// or not. Failed pods stay on the retry queue like any other.
	pending map[string]apitypes.UID
	done    chan struct{}
}

// enter reserves an in-flight reconcile slot; it fails once the network is
// being deregistered.
func (n *activeNetwork) enter(key string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed || n.ctx.Err() != nil {
		return false
	}
	if !n.ready {
		n.buffered.Insert(key)
		return false
	}
	n.wg.Add(1)
	return true
}

func (n *activeNetwork) leave() {
	n.wg.Done()
}

// A failed teardown blocks setup of the listed replacement. Count that
// failure as its first attempt and let the queue retry cleanup in order.
func (n *activeNetwork) markAttempted(podKey string, cleanupUID apitypes.UID, err error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	uid, pending := n.pending[podKey]
	if !pending || (err == nil && cleanupUID != "" && cleanupUID != uid) {
		return
	}
	delete(n.pending, podKey)
	if len(n.pending) == 0 {
		n.closeDoneLocked(n.ctx.Err())
	}
}

func (n *activeNetwork) closeDoneLocked(err error) {
	n.pending = nil
	n.doneOnce.Do(func() {
		n.startErr = err
		close(n.done)
	})
}

// close marks the network deregistered and releases any barrier waiters.
func (n *activeNetwork) close() {
	n.cancel()
	n.mu.Lock()
	defer n.mu.Unlock()
	n.closed = true
	n.closeDoneLocked(context.Canceled)
}

type podDuration struct {
	pod     *corev1.Pod
	deleted bool
}

// Controller reconciles pod state for all registered networks.
type Controller struct {
	name string

	podController  controller.Controller
	podLister      corev1listers.PodLister
	networkManager networkmanager.Interface
	podRecorder    *metrics.PodRecorder
	// durationMu serializes informer observations with sample completion. A
	// successful older attempt must not close a newer observation's sample.
	durationMu   sync.Mutex
	durationPods map[string]podDuration

	// podLocks serializes reconciles per pod across networks: a pod's network
	// controllers all patch the same pod-networks annotation.
	podLocks *syncmap.SyncMap[struct{}]
	// deferredMu makes parking a contended pair atomic with releasing its pod
	// lock. Parked work returns to the queue without tying up a worker.
	deferredMu      sync.Mutex
	deferredPodWork map[string]sets.Set[string]
	// networkLocks serializes one network name's full register/deregister
	// lifecycle. An old generation must finish clearing state before a new
	// handler with the same name can publish and seed its state.
	networkLocks *syncmap.SyncMap[struct{}]

	// networksMu guards networks.
	networksMu sync.RWMutex
	networks   map[string]*activeNetwork

	// stateMu guards entries and every podEntry.
	stateMu sync.RWMutex
	// Index by pod first so updates and deletes only visit networks that
	// observed this pod, even after it has left the informer.
	entries map[string]map[string]*podEntry
	// terminalPodUID dedups completed-pod teardown while the terminal pod
	// remains visible in the informer and later delete events arrive.
	terminalPodUID map[string]map[string]apitypes.UID
	// observationSequence provides a process-local total order for delete
	// observations and lister reads. It is independent of Kubernetes
	// ResourceVersion semantics.
	observationSequence atomic.Uint64

	startMu sync.Mutex
	started bool
	stopped bool
}

const (
	scopedPodQueueKeySeparator = "|"
	relatedPodQueuePrefix      = "|related|"
	podControllerThreadiness   = 15
	podSyncRetryInterval       = 500 * time.Millisecond
	podSyncTimeout             = 60 * time.Second
)

// NewController builds a shared pod controller.
func NewController(wf *factory.WatchFactory, name string, podRecorder *metrics.PodRecorder, nm networkmanager.Interface) *Controller {
	podInformer := wf.PodCoreInformer()
	c := &Controller{
		name:            name,
		podLister:       podInformer.Lister(),
		networkManager:  nm,
		podRecorder:     podRecorder,
		durationPods:    map[string]podDuration{},
		podLocks:        syncmap.NewSyncMap[struct{}](),
		deferredPodWork: map[string]sets.Set[string]{},
		networkLocks:    syncmap.NewSyncMap[struct{}](),
		networks:        map[string]*activeNetwork{},
		entries:         map[string]map[string]*podEntry{},
		terminalPodUID:  map[string]map[string]apitypes.UID{},
	}

	podControllerConfig := &controller.ControllerConfig[corev1.Pod]{
		Informer:       podInformer.Informer(),
		Lister:         podInformer.Lister().List,
		MaxAttempts:    controller.InfiniteAttempts,
		ObjNeedsUpdate: c.podNeedsUpdate,
		OnDelete:       c.podDeleted,
		Reconcile:      c.reconcilePod,
		Threadiness:    podControllerThreadiness,
	}
	c.podController = controller.NewController(c.name+"-pod", podControllerConfig)

	return c
}

// NewPodController builds a controller that handles pod events for all networks.
func NewPodController(wf *factory.WatchFactory, podRecorder *metrics.PodRecorder, nm networkmanager.Interface) *Controller {
	return NewController(wf, "pod-network", podRecorder, nm)
}

// Start starts the pod workers.
func (c *Controller) Start() error {
	c.startMu.Lock()
	defer c.startMu.Unlock()
	if c.stopped {
		return fmt.Errorf("%s: pod controller cannot be restarted after Stop", c.name)
	}
	if c.started {
		return nil
	}

	if err := controller.Start(c.podController); err != nil {
		return fmt.Errorf("%s: failed to start shared pod controller: %w", c.name, err)
	}

	c.started = true
	return nil
}

// Stop stops the pod workers.
func (c *Controller) Stop() {
	c.startMu.Lock()
	if c.stopped {
		c.startMu.Unlock()
		return
	}
	c.stopped = true
	c.started = false

	// Cancel each network before removing it. This releases bootstrap
	// waiters and prevents new work while the workers drain.
	c.networksMu.Lock()
	networks := make([]*activeNetwork, 0, len(c.networks))
	for netName, net := range c.networks {
		networks = append(networks, net)
		net.close()
		delete(c.networks, netName)
	}
	c.networksMu.Unlock()
	c.startMu.Unlock()

	controller.Stop(c.podController)
	for _, net := range networks {
		net.wg.Wait()
	}

	c.stateMu.Lock()
	c.entries = map[string]map[string]*podEntry{}
	c.terminalPodUID = map[string]map[string]apitypes.UID{}
	c.stateMu.Unlock()
	c.durationMu.Lock()
	clear(c.durationPods)
	c.durationMu.Unlock()
}

// ReconcileNetwork queues reconciliation for a single pod/network pair.
func (c *Controller) ReconcileNetwork(podKey, netName string) {
	c.podController.Reconcile(scopedPodQueueKey(podKey, netName))
}

// ReconcileNetworkWithInvalidation queues a port repair without making the
// node worker wait for an in-flight pod transaction. Before registration,
// SyncPods and the initial listing handle existing pods.
func (c *Controller) ReconcileNetworkWithInvalidation(podKey, netName string, uid apitypes.UID, invalidate func()) {
	net := c.getNetwork(netName)
	if net == nil {
		return
	}
	net.mu.Lock()
	// Replays from different nodes can arrive out of order after a
	// replacement. Coalesce repairs only within one pod generation.
	if net.invalidations[podKey] == nil {
		net.invalidations[podKey] = map[apitypes.UID]func(){}
	}
	net.invalidations[podKey][uid] = invalidate
	net.mu.Unlock()
	c.ReconcileNetwork(podKey, netName)
}

// ReconcilePods requeues scheduled, non-terminal pods when a network dependency changes.
// CNI can advance a pod to Running before controller reconciliation has finished.
func (c *Controller) ReconcilePods(netName string) error {
	pods, err := c.podLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list all pods: %w", err)
	}
	for _, pod := range pods {
		if !util.PodScheduled(pod) || util.PodCompleted(pod) {
			continue
		}
		key, err := cache.MetaNamespaceKeyFunc(pod)
		if err != nil {
			return fmt.Errorf("failed to get pod key for %s/%s: %w", pod.Namespace, pod.Name, err)
		}
		if !c.podMayUseNetwork(pod, netName) {
			c.stateMu.RLock()
			retained := c.entries[key][netName] != nil
			c.stateMu.RUnlock()
			if !retained {
				continue
			}
		}
		c.ReconcileNetwork(key, netName)
	}
	return nil
}

func (c *Controller) podNeedsUpdate(oldPod, newPod *corev1.Pod) bool {
	// A relist can report a same-name replacement as an update. Start creation
	// tracking for each new UID, without resetting it on updates or retries.
	if oldPod == nil || oldPod.UID != newPod.UID {
		if oldPod != nil {
			c.podRecorder.CleanPod(oldPod.UID)
		}
		c.podRecorder.AddPod(newPod.UID)
	}
	// Start is idempotent while a sample is pending, so coalesced events keep
	// the original queue wait and retry time in the configuration duration.
	c.durationMu.Lock()
	c.durationPods[newPod.Namespace+"/"+newPod.Name] = podDuration{pod: newPod}
	recorders.GetConfigDurationRecorder().Start("pod", newPod.Namespace, newPod.Name)
	c.durationMu.Unlock()
	// Keep same-UID teardown using the latest informer state while still
	// enqueueing every pod update.
	c.refreshLastSeen(newPod)
	return true
}

func (c *Controller) podDeleted(pod *corev1.Pod) {
	c.podRecorder.CleanPod(pod.UID)
	c.durationMu.Lock()
	key := pod.Namespace + "/" + pod.Name
	if observed := c.durationPods[key]; observed.pod == nil || observed.deleted || observed.pod.UID == pod.UID {
		c.durationPods[key] = podDuration{pod: pod, deleted: true}
		recorders.GetConfigDurationRecorder().Start("pod", pod.Namespace, pod.Name)
	}
	c.durationMu.Unlock()
	c.rememberDeletedPod(pod)
}

func (c *Controller) pendingPodDuration(key string) podDuration {
	c.durationMu.Lock()
	defer c.durationMu.Unlock()
	return c.durationPods[key]
}

func (c *Controller) finishPodDuration(namespace, name string, pod *corev1.Pod, started podDuration) {
	c.durationMu.Lock()
	defer c.durationMu.Unlock()
	key := namespace + "/" + name
	observed, pending := c.durationPods[key]
	// A second pod can be created and deleted under this name while the
	// first teardown is running. Only its own worker can finish that sample.
	if !pending || observed != started || (pod == nil) != observed.deleted {
		return
	}
	if pod != nil && (observed.pod.UID != pod.UID || observed.pod.ResourceVersion != pod.ResourceVersion) {
		return
	}
	recorders.GetConfigDurationRecorder().End("pod", namespace, name)
	delete(c.durationPods, key)
}

// RegisterNetworkController publishes a network, retries its full pod sync, and
// queues the initial pod attempts. Events received during sync are buffered so
// existing networks can keep using the shared workers. A failed registration
// removes its retained state before another handler can use the same name.
func (c *Controller) RegisterNetworkController(ctx context.Context, handler NetworkHandler) (*NetworkRegistration, error) {
	if handler == nil {
		return nil, fmt.Errorf("%s: nil pod handler registration", c.name)
	}
	netName := handler.GetNetworkName()
	c.networkLocks.LockKey(netName)
	defer c.networkLocks.UnlockKey(netName)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	workCtx, cancel := context.WithCancel(context.Background())
	net := &activeNetwork{
		handler: handler, initializing: true, invalidations: make(map[string]map[apitypes.UID]func()),
		buffered: sets.New[string](), done: make(chan struct{}),
		ctx: workCtx, cancel: cancel,
	}
	stopCancellation := context.AfterFunc(ctx, cancel)
	defer stopCancellation()
	// Include bootstrap in the drain before publishing the registration.
	net.wg.Add(1)
	defer net.wg.Done()

	c.startMu.Lock()
	if c.stopped {
		c.startMu.Unlock()
		cancel()
		return nil, fmt.Errorf("%s: cannot register network %s after pod controller Stop", c.name, netName)
	}
	c.networksMu.Lock()
	if _, ok := c.networks[netName]; ok {
		c.networksMu.Unlock()
		c.startMu.Unlock()
		cancel()
		panic(fmt.Sprintf("%s: duplicate pod handler registration for network %q", c.name, netName))
	}
	c.networks[netName] = net
	c.networksMu.Unlock()
	c.startMu.Unlock()

	abort := func(err error) (*NetworkRegistration, error) {
		net.close()
		c.networksMu.Lock()
		net.initializing = false
		if c.networks[netName] == net {
			delete(c.networks, netName)
		}
		c.networksMu.Unlock()
		c.clearNetworkState(netName)
		return nil, err
	}

	bootstrapSequence := c.nextObservationSequence()
	pods, err := c.podLister.List(labels.Everything())
	if err != nil {
		return abort(fmt.Errorf("%s: failed to list pods to bootstrap network %s: %w", c.name, netName, err))
	}
	pending := map[string]apitypes.UID{}
	for _, pod := range pods {
		key, err := cache.MetaNamespaceKeyFunc(pod)
		if err != nil {
			return abort(fmt.Errorf("%s: failed to get pod key for %s/%s: %w", c.name, pod.Namespace, pod.Name, err))
		}
		pending[key] = pod.UID
	}
	// Retain bootstrap ownership even if a pod disappears before its first
	// attempt or while a transient sync failure is being retried.
	c.seedBootstrapEntries(netName, pods, bootstrapSequence)
	var emptyPods sets.Set[apitypes.UID]
	var syncErr error
	if err := wait.PollUntilContextTimeout(workCtx, podSyncRetryInterval, podSyncTimeout, true, func(syncCtx context.Context) (bool, error) {
		emptyPods, syncErr = handler.SyncPods(syncCtx, pods)
		if err := syncCtx.Err(); err != nil {
			return false, err
		}
		return syncErr == nil, nil
	}); err != nil {
		return abort(fmt.Errorf("%s: failed to bootstrap network %s: %w", c.name, netName, errors.Join(err, syncErr)))
	}

	// A selected pod with no applied state still needs its first port.
	// Resolve selections outside the network and pod state locks.
	unrelated := sets.New[apitypes.UID]()
	for _, pod := range pods {
		if emptyPods.Has(pod.UID) && !c.podMayUseNetwork(pod, netName) {
			unrelated.Insert(pod.UID)
		}
	}

	c.networksMu.Lock()
	if c.networks[netName] != net {
		c.networksMu.Unlock()
		return abort(fmt.Errorf("%s: network %s was deregistered during pod bootstrap", c.name, netName))
	}
	c.discardEmptyBootstrapEntries(netName, emptyPods, unrelated, pending, bootstrapSequence)
	net.initializing = false
	// Keep Stop from removing the network between this check and publishing
	// readiness. An empty listing completes the barrier here.
	net.mu.Lock()
	stopCancellation()
	if err := errors.Join(ctx.Err(), workCtx.Err()); err != nil {
		net.mu.Unlock()
		c.networksMu.Unlock()
		return abort(fmt.Errorf("%s: network %s bootstrap interrupted: %w", c.name, netName, err))
	}
	net.pending = pending
	for key := range pending {
		net.buffered.Insert(scopedPodQueueKey(key, netName))
	}
	keys := net.buffered.UnsortedList()
	net.buffered = nil
	net.ready = true
	if len(pending) == 0 {
		net.closeDoneLocked(nil)
	}
	net.mu.Unlock()
	c.networksMu.Unlock()

	for _, key := range keys {
		c.podController.Reconcile(key)
	}
	return &NetworkRegistration{network: net}, nil
}

// DeregisterNetworkController removes a per-network pod handler, waits for its
// in-flight reconciles to drain and clears associated pod state tracking.
func (c *Controller) DeregisterNetworkController(netName string) {
	// Cancel bootstrap before waiting for its lifecycle lock.
	previous := c.getNetwork(netName)
	if previous != nil {
		previous.close()
	}
	c.networkLocks.LockKey(netName)
	defer c.networkLocks.UnlockKey(netName)

	c.networksMu.Lock()
	net := c.networks[netName]
	if previous != nil && net != previous {
		c.networksMu.Unlock()
		return
	}
	delete(c.networks, netName)
	c.networksMu.Unlock()
	if net == nil {
		return
	}
	net.close()
	net.wg.Wait()

	c.clearNetworkState(netName)
}

func (c *Controller) clearNetworkState(netName string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	for key := range c.entries {
		removeNetwork(c.entries, key, netName)
	}
	for key := range c.terminalPodUID {
		removeNetwork(c.terminalPodUID, key, netName)
	}
}

func removeNetwork[T any](index map[string]map[string]T, podKey, netName string) {
	networks := index[podKey]
	delete(networks, netName)
	if len(networks) == 0 {
		delete(index, podKey)
	}
}

func (c *Controller) getNetwork(netName string) *activeNetwork {
	c.networksMu.RLock()
	defer c.networksMu.RUnlock()
	return c.networks[netName]
}

func (c *Controller) networkNames() []string {
	c.networksMu.RLock()
	defer c.networksMu.RUnlock()
	names := make([]string, 0, len(c.networks))
	for name := range c.networks {
		names = append(names, name)
	}
	return names
}

// selectedPodNetworks returns nil when the handlers must resolve the selection.
func (c *Controller) selectedPodNetworks(pod *corev1.Pod) sets.Set[string] {
	names := sets.New(types.DefaultNetworkName)
	if pod != nil {
		primary, err := c.networkManager.GetPrimaryNADForNamespace(pod.Namespace)
		if err != nil {
			// Let the handlers classify an unresolved namespace and preserve
			// their applied state until the network manager requeues the pod.
			return nil
		}
		if primary != types.DefaultNetworkName {
			network := c.networkManager.GetNetworkNameForNADKey(primary)
			if network == "" {
				return nil
			}
			names.Insert(network)
		}
		if _, selected := pod.Annotations[nadapi.NetworkAttachmentAnnot]; selected {
			selections, err := util.GetK8sPodAllNetworkSelections(pod)
			if err != nil {
				// The network handlers report malformed selections as pod events.
				return nil
			}
			for _, selection := range selections {
				namespace := selection.Namespace
				if namespace == "" {
					namespace = pod.Namespace
				}
				names.Insert(c.networkManager.GetNetworkNameForNADKey(util.GetNADName(namespace, selection.Name)))
			}
		}
	}
	return names
}

// A NAD whose mapping is still pending may belong to this network.
func (c *Controller) podMayUseNetwork(pod *corev1.Pod, netName string) bool {
	names := c.selectedPodNetworks(pod)
	return names == nil || names.Has("") || names.Has(netName)
}

// podNetworks includes current attachments and networks with retained state.
// A NAD mapping can disappear before the pod does, so using only current
// selections would lose cleanup for the old network.
func (c *Controller) podNetworks(key string, pod *corev1.Pod) []string {
	names := c.selectedPodNetworks(pod)
	if names == nil {
		return c.networkNames()
	}
	c.stateMu.RLock()
	for network := range c.entries[key] {
		names.Insert(network)
	}
	for network := range c.terminalPodUID[key] {
		names.Insert(network)
	}
	c.stateMu.RUnlock()
	c.networksMu.RLock()
	for network := range names {
		if c.networks[network] == nil {
			names.Delete(network)
		}
	}
	c.networksMu.RUnlock()
	return names.UnsortedList()
}

func (c *Controller) reconcilePod(_ context.Context, key string) error {
	if podKey, related := strings.CutPrefix(key, relatedPodQueuePrefix); related {
		return c.reconcileRelatedPods(podKey)
	}
	podKey, netName := parseScopedPodQueueKey(key)
	if netName == "" {
		namespace, name, err := cache.SplitMetaNamespaceKey(podKey)
		if err != nil {
			return err
		}
		pod, err := c.podLister.Pods(namespace).Get(name)
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to dispatch pod %s: %w", podKey, err)
		}
		networks := c.podNetworks(podKey, pod)
		for _, network := range networks {
			c.ReconcileNetwork(podKey, network)
		}
		if !slices.Contains(networks, types.DefaultNetworkName) {
			// A delete before default registration has no worker to finish its sample.
			c.finishPodDuration(namespace, name, nil, c.pendingPodDuration(podKey))
		}
		// A failed sibling lookup must not replay successful network work.
		if pod != nil && kubevirt.IsPodLiveMigratable(pod) {
			c.podController.Reconcile(relatedPodQueuePrefix + podKey)
		}
		return nil
	}

	net := c.getNetwork(netName)
	if net == nil || !net.enter(key) {
		return nil
	}
	defer net.leave()

	// Park contended keys so one pod attached to many networks cannot
	// occupy every worker while an annotation update is in progress.
	if !c.tryLockPod(podKey, key) {
		return controller.ErrReconcileDeferred
	}
	defer c.unlockPod(podKey)
	net.mu.Lock()
	repairs := net.invalidations[podKey]
	delete(net.invalidations, podKey)
	net.mu.Unlock()
	for _, invalidate := range repairs {
		invalidate()
	}
	return c.reconcilePodForNetwork(net, podKey)
}

func (c *Controller) tryLockPod(podKey, key string) bool {
	c.deferredMu.Lock()
	defer c.deferredMu.Unlock()
	if c.podLocks.TryLockKey(podKey) {
		return true
	}
	if c.deferredPodWork[podKey] == nil {
		c.deferredPodWork[podKey] = sets.New[string]()
	}
	c.deferredPodWork[podKey].Insert(key)
	return false
}

func (c *Controller) unlockPod(podKey string) {
	c.deferredMu.Lock()
	c.podLocks.UnlockKey(podKey)
	deferred := c.deferredPodWork[podKey]
	delete(c.deferredPodWork, podKey)
	c.deferredMu.Unlock()
	for key := range deferred {
		c.podController.Reconcile(key)
	}
}

func (c *Controller) reconcileRelatedPods(podKey string) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(podKey)
	if err != nil {
		return fmt.Errorf("failed to split pod key %s: %w", podKey, err)
	}
	pod, err := c.podLister.Pods(namespace).Get(name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: failed to get pod %s for related-pod reconciliation: %w", c.name, podKey, err)
	}

	var errs []error
	for _, networkName := range c.networkNames() {
		net := c.getNetwork(networkName)
		if net == nil || !net.enter(relatedPodQueuePrefix+podKey) {
			continue
		}
		err := c.requeueRelatedPods(net.handler, networkName, podKey, pod)
		net.leave()
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *Controller) requeueRelatedPods(handler NetworkHandler, netName, podKey string, pod *corev1.Pod) error {
	relatedHandler, ok := handler.(RelatedPodHandler)
	if !ok {
		return nil
	}
	relatedPodKeys, err := relatedHandler.RelatedPodKeys(pod)
	if err != nil {
		return fmt.Errorf("%s: failed to get related pod keys for pod %s on network %s: %w", c.name, podKey, netName, err)
	}
	for _, relatedPodKey := range relatedPodKeys {
		if relatedPodKey == "" || relatedPodKey == podKey {
			continue
		}
		c.ReconcileNetwork(relatedPodKey, netName)
	}
	return nil
}

func (c *Controller) reconcilePodForNetwork(net *activeNetwork, podKey string) (err error) {
	ctx, handler := net.ctx, net.handler
	netName := handler.GetNetworkName()
	namespace, name, err := cache.SplitMetaNamespaceKey(podKey)
	if err != nil {
		return fmt.Errorf("failed to split pod key %s: %w", podKey, err)
	}
	var pod *corev1.Pod
	cleanupComplete := true
	var started podDuration
	if netName == types.DefaultNetworkName {
		started = c.pendingPodDuration(podKey)
	}
	c.retryPendingRelatedPods(handler, netName, podKey)
	defer func() {
		relatedErr := c.pendingRelatedError(netName, podKey)
		// A delete waits for related cleanup. A successful replacement need
		// not wait for a retired launcher's lookup to succeed.
		if started.pod != nil && err == nil && cleanupComplete && (pod != nil || relatedErr == nil) {
			c.finishPodDuration(namespace, name, pod, started)
		}
		err = errors.Join(err, relatedErr)
	}()
	var observedPod *corev1.Pod
	defer func() {
		if observedPod != nil {
			c.finishPodObservation(netName, podKey, observedPod)
		}
	}()
	var observationSequence uint64
	for {
		pod, observationSequence, err = c.observePod(netName, podKey, namespace, name)
		if apierrors.IsNotFound(err) {
			uid := c.entryUID(netName, podKey)
			cleanupComplete, err = c.teardown(ctx, handler, podKey, netName, nil, observationSequence)
			net.markAttempted(podKey, uid, err)
			return err
		}
		if err != nil {
			return fmt.Errorf("%s: failed to get pod %s while reconciling network %s: %w", c.name, podKey, netName, err)
		}
		observedPod = pod
		uid := c.entryUID(netName, podKey)
		if uid == "" || uid == pod.UID {
			break
		}
		// The pod was recreated under the same name; tear the old instance
		// down before evaluating the replacement. In particular, an error while
		// deciding replacement eligibility must never overwrite the only old-UID
		// tombstone before it is deleted. Read again after teardown because the
		// replacement may have changed or disappeared while cleanup was running.
		_, err = c.teardown(ctx, handler, podKey, netName, nil, observationSequence)
		net.markAttempted(podKey, uid, err)
		if err != nil {
			return err
		}
	}

	defer net.markAttempted(podKey, "", nil)
	expected, err := handler.PodExpectedOnNetwork(pod)
	if err != nil {
		c.markSeen(netName, podKey, pod, observationSequence)
		c.recordPodError(handler, netName, podKey, pod, "ErrorUpdatingResource", err)
		return err
	}

	if !expected {
		// Tear down whatever the entry knows about; completed pods without an
		// entry still get a best-effort teardown with the informer object.
		var fallbackPod *corev1.Pod
		if util.PodCompleted(pod) {
			if c.terminalPodProcessed(netName, podKey, pod.UID) {
				return nil
			}
			fallbackPod = pod
		}
		if _, err := c.teardown(ctx, handler, podKey, netName, fallbackPod, observationSequence); err != nil {
			return err
		}
		if fallbackPod != nil {
			c.markTerminalPodProcessed(netName, podKey, fallbackPod.UID)
		}
		return nil
	}

	applied, state := c.markSeen(netName, podKey, pod, observationSequence)
	newState, err := handler.ReconcilePod(ctx, applied, pod, state)
	if errors.Is(err, ErrPodAnnotationPending) {
		return nil
	}
	if err != nil {
		reason := "ErrorAddingResource"
		if applied != nil {
			reason = "ErrorUpdatingResource"
		}
		c.recordPodError(handler, netName, podKey, pod, reason, err)
		var configErr *PodConfigurationError
		if errors.As(err, &configErr) {
			return nil
		}
		return err
	}
	c.markApplied(netName, podKey, pod, newState)
	return nil
}

// teardown reconciles the pod as absent using the entry's best available pod
// object, or fallbackPod when no entry exists. It reports completion only after
// the last tracked UID is cleaned up, so delete metrics include every attempt.
func (c *Controller) teardown(ctx context.Context, handler NetworkHandler, podKey, netName string, fallbackPod *corev1.Pod, observationSequence uint64) (bool, error) {
	if fallbackPod != nil {
		c.rememberTeardownFallback(netName, podKey, fallbackPod, observationSequence)
	}
	deletePod, state := c.teardownPod(netName, podKey)
	if deletePod != nil {
		_, cleanupErr := handler.ReconcilePod(ctx, deletePod, nil, state)
		// A surviving VM launcher may need to restore shared routes even if
		// failed-target cleanup cannot finish yet. Requeue it on either result.
		relatedErr := c.requeueRelatedPods(handler, netName, podKey, deletePod)
		c.updateRelatedPodRetry(netName, podKey, deletePod, relatedErr)
		if err := errors.Join(cleanupErr, relatedErr); err != nil {
			c.recordPodError(handler, netName, podKey, deletePod, "ErrorDeletingResource", err)
		}
		if cleanupErr != nil {
			return false, cleanupErr
		}
		if c.finishTeardown(netName, podKey, deletePod) {
			c.ReconcileNetwork(podKey, netName)
			return false, nil
		}
		return true, nil
	}
	if c.finishTeardown(netName, podKey, nil) {
		c.ReconcileNetwork(podKey, netName)
		return false, nil
	}
	return true, nil
}

func (c *Controller) updateRelatedPodRetry(netName, podKey string, pod *corev1.Pod, err error) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	entry := c.ensureEntryLocked(netName, podKey)
	if err == nil {
		delete(entry.pendingRelated, pod.UID)
		return
	}
	if entry.pendingRelated == nil {
		entry.pendingRelated = map[apitypes.UID]relatedPodRetry{}
	}
	entry.pendingRelated[pod.UID] = relatedPodRetry{pod: pod, err: err}
}

func (c *Controller) retryPendingRelatedPods(handler NetworkHandler, netName, podKey string) {
	c.stateMu.RLock()
	var pending []relatedPodRetry
	if entry := c.entries[podKey][netName]; entry != nil {
		for _, retry := range entry.pendingRelated {
			pending = append(pending, retry)
		}
	}
	c.stateMu.RUnlock()
	for _, retry := range pending {
		err := c.requeueRelatedPods(handler, netName, podKey, retry.pod)
		c.updateRelatedPodRetry(netName, podKey, retry.pod, err)
	}
}

func (c *Controller) pendingRelatedError(netName, podKey string) error {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	var errs []error
	if entry := c.entries[podKey][netName]; entry != nil {
		for _, retry := range entry.pendingRelated {
			errs = append(errs, retry.err)
		}
	}
	return errors.Join(errs...)
}

// recordPodError records a reconcile failure once per failure streak:
// reconciles retry indefinitely and must not flood the recorder with
// duplicate events.
func (c *Controller) recordPodError(handler NetworkHandler, netName, podKey string, pod *corev1.Pod, reason string, err error) {
	if pod == nil || err == nil {
		return
	}
	recorder, ok := handler.(ErrorRecorder)
	if !ok {
		return
	}
	errMsg := reason + ": " + err.Error()
	c.stateMu.Lock()
	entry := c.ensureEntryLocked(netName, podKey)
	if entry.lastErrUID == pod.UID && entry.lastErr == errMsg {
		c.stateMu.Unlock()
		return
	}
	entry.lastErrUID, entry.lastErr = pod.UID, errMsg
	c.stateMu.Unlock()
	recorder.RecordPodError(pod, reason, err)
}

// ensureEntryLocked returns the entry for the pod on the network, creating it
// when needed. Callers must hold stateMu.
func (c *Controller) ensureEntryLocked(netName, podKey string) *podEntry {
	networks := c.entries[podKey]
	if networks == nil {
		networks = map[string]*podEntry{}
		c.entries[podKey] = networks
	}
	entry := networks[netName]
	if entry == nil {
		entry = &podEntry{}
		networks[netName] = entry
	}
	return entry
}

// seedBootstrapEntries records the pod objects whose durable state SyncPods is
// about to inspect. These are deliberately not marked applied: only a
// successful per-pod reconcile can advance applied state. A delete tombstone
// captured while registration was listing wins over the listed object.
func (c *Controller) seedBootstrapEntries(netName string, pods []*corev1.Pod, sequence uint64) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	for _, pod := range pods {
		podKey, err := cache.MetaNamespaceKeyFunc(pod)
		if err != nil {
			// Registration already validated every key before calling this helper.
			continue
		}
		entry := c.ensureEntryLocked(netName, podKey)
		entry.bootstrap = pod
		// Deletes received before the list completed may describe several
		// generations. Keep the listed pod and the older generation to retire.
		for uid := range entry.pendingDeletes {
			if uid != pod.UID && (entry.lastSeen == nil || uid != entry.lastSeen.UID) {
				delete(entry.pendingDeletes, uid)
			}
		}
		if entry.lastSeenDeleted {
			continue
		}
		c.observeLastSeenLocked(entry, pod, sequence, false)
	}
}

func (c *Controller) discardEmptyBootstrapEntries(netName string, emptyPods, unrelated sets.Set[apitypes.UID], pending map[string]apitypes.UID, sequence uint64) {
	if len(emptyPods) == 0 {
		return
	}
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	for key, networks := range c.entries {
		entry := networks[netName]
		if entry == nil {
			continue
		}
		// Only discard untouched seeds. Informer updates and tombstones may
		// describe state not covered by the startup snapshot, including another UID.
		if entry.bootstrap != nil && emptyPods.Has(entry.bootstrap.UID) &&
			entry.lastSeenSequence == sequence && !entry.lastSeenDeleted {
			removeNetwork(c.entries, key, netName)
			if unrelated.Has(entry.bootstrap.UID) {
				delete(pending, key)
			}
		}
	}
}

// rememberTeardownFallback persists an informer pod before best-effort
// teardown. If teardown fails and the pod subsequently leaves the informer,
// the retry must still have an object with which to clean up partial state.
func (c *Controller) rememberTeardownFallback(netName, podKey string, pod *corev1.Pod, sequence uint64) {
	if pod == nil {
		return
	}
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	entry := c.ensureEntryLocked(netName, podKey)
	uid := podEntryUID(entry)
	if uid == "" || uid == pod.UID {
		c.observeLastSeenLocked(entry, pod, sequence, false)
	}
}

func (c *Controller) nextObservationSequence() uint64 {
	return c.observationSequence.Add(1)
}

func (c *Controller) observePod(netName, podKey, namespace, name string) (*corev1.Pod, uint64, error) {
	// The lister reads only the local informer cache. Keep that read atomic with
	// publishing its UID to delete callbacks, including on the first attempt.
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	pod, err := c.podLister.Pods(namespace).Get(name)
	if err == nil {
		c.ensureEntryLocked(netName, podKey).observing = pod
	}
	return pod, c.nextObservationSequence(), err
}

func (c *Controller) finishPodObservation(netName, podKey string, pod *corev1.Pod) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if entry := c.entries[podKey][netName]; entry != nil && entry.observing == pod {
		entry.observing = nil
		if entry.applied == nil && entry.lastSeen == nil && entry.bootstrap == nil && len(entry.pendingRelated) == 0 && len(entry.pendingDeletes) == 0 {
			removeNetwork(c.entries, podKey, netName)
		}
	}
}

func entryTracksPod(entry *podEntry, uid apitypes.UID) bool {
	if entry == nil {
		return false
	}
	trackedUID := podEntryUID(entry)
	if trackedUID != "" {
		return trackedUID == uid
	}
	return entry.observing != nil && entry.observing.UID == uid
}

// observeLastSeenLocked advances lastSeen only when this observation began no
// earlier than the one already stored. Callers must hold stateMu.
func (c *Controller) observeLastSeenLocked(entry *podEntry, pod *corev1.Pod, sequence uint64, deleted bool) bool {
	if entry.lastSeen != nil && sequence < entry.lastSeenSequence {
		return false
	}
	entry.lastSeen = pod
	entry.lastSeenSequence = sequence
	entry.lastSeenDeleted = deleted
	return true
}

// entryUID returns the UID tracked for the pod on the network, empty when
// nothing is tracked.
func (c *Controller) entryUID(netName, podKey string) apitypes.UID {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	entry := c.entries[podKey][netName]
	if entry == nil {
		return ""
	}
	return podEntryUID(entry)
}

// markSeen records the pod as the latest observed object before a reconcile
// attempt, so a later teardown always has a pod object even when every
// reconcile failed. It returns the last applied pod and state for the attempt.
func (c *Controller) markSeen(netName, podKey string, pod *corev1.Pod, sequence uint64) (*corev1.Pod, interface{}) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	entry := c.ensureEntryLocked(netName, podKey)
	c.observeLastSeenLocked(entry, pod, sequence, false)
	c.clearTerminalPodProcessedLocked(netName, podKey)
	return entry.applied, entry.state
}

// markApplied records a successful reconcile and resets error-event dedup.
func (c *Controller) markApplied(netName, podKey string, pod *corev1.Pod, state interface{}) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	entry := c.ensureEntryLocked(netName, podKey)
	entry.applied = pod
	// An informer callback may have recorded a newer same-UID object while the
	// handler was running. Never downgrade it to the attempt's older object.
	if entry.lastSeen == nil {
		entry.lastSeen = pod
		entry.lastSeenDeleted = false
	}
	entry.state = state
	if entry.bootstrap != nil && entry.bootstrap.UID == pod.UID {
		entry.bootstrap = nil
	}
	entry.lastErrUID, entry.lastErr = "", ""
	c.clearTerminalPodProcessedLocked(netName, podKey)
}

// teardownPod returns the best pod object and state to tear down with: the
// latest observed object when it matches the applied pod's UID, otherwise the
// applied pod itself, otherwise the last attempted object with no state.
// A delete retained during older-UID cleanup supersedes that replacement's
// earlier lister snapshot.
func (c *Controller) teardownPod(netName, podKey string) (*corev1.Pod, interface{}) {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	entry := c.entries[podKey][netName]
	if entry == nil {
		return nil, nil
	}
	if pending, ok := entry.pendingDeletes[podEntryUID(entry)]; ok &&
		(entry.lastSeen == nil || entry.lastSeen.UID != pending.pod.UID || pending.sequence > entry.lastSeenSequence) {
		return pending.pod, entry.state
	}
	if entry.applied == nil {
		if entry.lastSeenDeleted && entry.lastSeen != nil {
			return entry.lastSeen, nil
		}
		if entry.bootstrap != nil {
			if entry.lastSeen != nil && entry.lastSeen.UID == entry.bootstrap.UID {
				return entry.lastSeen, nil
			}
			return entry.bootstrap, nil
		}
		return entry.lastSeen, nil
	}
	if entry.lastSeen != nil && entry.lastSeen.UID == entry.applied.UID {
		return entry.lastSeen, entry.state
	}
	return entry.applied, entry.state
}

// finishTeardown advances past one pod generation. It returns true when
// another tracked generation remains and needs another reconcile.
func (c *Controller) finishTeardown(netName, podKey string, pod *corev1.Pod) bool {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	// Completed pods may have only a deduplication record left when deleted.
	c.clearTerminalPodProcessedLocked(netName, podKey)
	entry := c.entries[podKey][netName]
	if entry == nil {
		return false
	}
	if pod == nil {
		if len(entry.pendingRelated) == 0 && len(entry.pendingDeletes) == 0 && entry.observing == nil {
			removeNetwork(c.entries, podKey, netName)
		}
		return false
	}

	if entry.applied != nil && entry.applied.UID == pod.UID {
		entry.applied = nil
		entry.state = nil
	}
	if entry.lastSeen != nil && entry.lastSeen.UID == pod.UID {
		entry.lastSeen = nil
		entry.lastSeenDeleted = false
	}
	if entry.bootstrap != nil && entry.bootstrap.UID == pod.UID {
		entry.bootstrap = nil
	}
	delete(entry.pendingDeletes, pod.UID)
	if podEntryUID(entry) != "" {
		return true
	}
	// A replacement's delete callback still needs to recognize its in-flight
	// lister observation before that worker reaches markSeen.
	if len(entry.pendingRelated) != 0 || entry.observing != nil {
		return false
	}
	removeNetwork(c.entries, podKey, netName)
	return false
}

func (c *Controller) terminalPodProcessed(netName, podKey string, uid apitypes.UID) bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.terminalPodUID[podKey][netName] == uid
}

func (c *Controller) markTerminalPodProcessed(netName, podKey string, uid apitypes.UID) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	networks := c.terminalPodUID[podKey]
	if networks == nil {
		networks = map[string]apitypes.UID{}
		c.terminalPodUID[podKey] = networks
	}
	networks[netName] = uid
}

func (c *Controller) clearTerminalPodProcessedLocked(netName, podKey string) {
	removeNetwork(c.terminalPodUID, podKey, netName)
}

// refreshLastSeen reads the current informer object: a delayed update callback
// may carry an older version than a worker has already observed.
func (c *Controller) refreshLastSeen(pod *corev1.Pod) {
	if pod == nil {
		return
	}
	podKey := pod.Namespace + "/" + pod.Name
	// Order informer reads with worker reads, even when the update callback
	// runs after a newer revision has reached the cache.
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	current, err := c.podLister.Pods(pod.Namespace).Get(pod.Name)
	if err != nil || current.UID != pod.UID {
		return
	}
	sequence := c.nextObservationSequence()
	for _, entry := range c.entries[podKey] {
		if !entryTracksPod(entry, pod.UID) {
			continue
		}
		c.observeLastSeenLocked(entry, current, sequence, false)
	}
}

// rememberDeletedPod preserves delete metadata for existing entries and for
// networks still bootstrapping. The latter closes the list-to-seed window: a
// pod retained by SyncPods can disappear before its bootstrap entry is seeded.
func (c *Controller) rememberDeletedPod(pod *corev1.Pod) {
	if pod == nil {
		return
	}
	podKey, err := cache.MetaNamespaceKeyFunc(pod)
	if err != nil {
		return
	}

	// Hold networksMu while creating initializing-network entries so Stop or
	// deregistration cannot remove the network and clear its state immediately
	// before this callback recreates it.
	c.networksMu.RLock()
	c.stateMu.Lock()
	sequence := c.nextObservationSequence()
	for _, entry := range c.entries[podKey] {
		if !entryTracksPod(entry, pod.UID) {
			if entry != nil && ((entry.observing != nil && entry.observing.UID == pod.UID) ||
				(entry.bootstrap != nil && entry.bootstrap.UID == pod.UID)) {
				if entry.pendingDeletes == nil {
					entry.pendingDeletes = map[apitypes.UID]podDeleteObservation{}
				}
				if previous := entry.pendingDeletes[pod.UID]; previous.sequence < sequence {
					entry.pendingDeletes[pod.UID] = podDeleteObservation{pod: pod, sequence: sequence}
				}
			}
			continue
		}
		c.observeLastSeenLocked(entry, pod, sequence, true)
	}
	for netName, net := range c.networks {
		if !net.initializing {
			continue
		}
		entry := c.ensureEntryLocked(netName, podKey)
		if entry.applied != nil {
			if entry.applied.UID == pod.UID {
				c.observeLastSeenLocked(entry, pod, sequence, true)
			}
			continue
		}
		uid := podEntryUID(entry)
		switch {
		case uid == "" || uid == pod.UID:
			c.observeLastSeenLocked(entry, pod, sequence, true)
		case !entry.lastSeenDeleted:
			// A listed replacement may already have been seeded. During
			// initialization, a different-UID tombstone is the old generation
			// whose durable state SyncPods may have retained; it must win even
			// when its callback began before the list snapshot was recorded.
			entry.lastSeen = pod
			entry.lastSeenSequence = sequence
			entry.lastSeenDeleted = true
		default:
			// Keep the first deleted generation: it is the one most likely to own
			// durable state. The independently recorded bootstrap pod is reconciled
			// after it when the generations differ.
			if entry.bootstrap == nil {
				// The list has not been seeded yet, so this may be its pod's final
				// object. Seeding discards observations for unlisted replacements.
				if entry.pendingDeletes == nil {
					entry.pendingDeletes = map[apitypes.UID]podDeleteObservation{}
				}
				if previous := entry.pendingDeletes[pod.UID]; previous.sequence < sequence {
					entry.pendingDeletes[pod.UID] = podDeleteObservation{pod: pod, sequence: sequence}
				}
			}
		}
	}
	c.stateMu.Unlock()
	c.networksMu.RUnlock()
}

func scopedPodQueueKey(podKey, netName string) string {
	if netName == "" {
		return podKey
	}
	return podKey + scopedPodQueueKeySeparator + netName
}

func parseScopedPodQueueKey(key string) (podKey, netName string) {
	podKey, netName, _ = strings.Cut(key, scopedPodQueueKeySeparator)
	if podKey == "" || netName == "" {
		return key, ""
	}
	return podKey, netName
}
