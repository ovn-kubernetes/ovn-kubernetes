// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package pod

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/onsi/gomega"
	kubevirtv1 "kubevirt.io/api/core/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/metrics"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/syncmap"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	ovntypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

type fakePodHandler struct {
	netName string
	expect  map[string]bool
	state   map[string]interface{}

	syncCalls      int
	reconcileCalls int
	deleteCalls    int
	events         []string
	lastOldPod     *corev1.Pod
	lastDeletePod  *corev1.Pod
	lastState      interface{}
	reconcileErr   error
	recordedErrors []string

	syncOnce          sync.Once
	syncStarted       chan struct{}
	syncContinue      chan struct{}
	syncErr           error
	syncErrors        []error
	emptyPods         sets.Set[types.UID]
	reconcileStarted  chan struct{}
	reconcileContinue chan struct{}
	reconcileOnce     sync.Once
	expectedStarted   chan struct{}
	expectedContinue  chan struct{}
	expectedOnce      sync.Once
	expectedErr       error
	relatedStarted    chan struct{}
	relatedContinue   chan struct{}
	relatedOnce       sync.Once
	relatedErr        error
	relatedCalls      atomic.Int64
	relatedKeys       []string
}

func (f *fakePodHandler) GetNetworkName() string {
	return f.netName
}

func (f *fakePodHandler) SyncPods(ctx context.Context, _ []*corev1.Pod) (sets.Set[types.UID], error) {
	f.syncCalls++
	if f.syncStarted != nil {
		f.syncOnce.Do(func() { close(f.syncStarted) })
	}
	if f.syncContinue != nil {
		select {
		case <-f.syncContinue:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.syncCalls <= len(f.syncErrors) {
		return nil, f.syncErrors[f.syncCalls-1]
	}
	return f.emptyPods, f.syncErr
}

func (f *fakePodHandler) PodExpectedOnNetwork(pod *corev1.Pod) (bool, error) {
	if f.expectedStarted != nil {
		f.expectedOnce.Do(func() { close(f.expectedStarted) })
		if f.expectedContinue != nil {
			<-f.expectedContinue
		}
	}
	if f.expectedErr != nil {
		return false, f.expectedErr
	}
	key := pod.Namespace + "/" + pod.Name
	return f.expect[key], nil
}

func (f *fakePodHandler) ReconcilePod(_ context.Context, oldPod, newPod *corev1.Pod, lastState interface{}) (interface{}, error) {
	if newPod != nil && f.reconcileStarted != nil {
		f.reconcileOnce.Do(func() { close(f.reconcileStarted) })
		if f.reconcileContinue != nil {
			<-f.reconcileContinue
		}
	}
	if f.reconcileErr != nil {
		return nil, f.reconcileErr
	}
	if newPod == nil {
		f.deleteCalls++
		f.events = append(f.events, "delete:"+string(oldPod.UID))
		f.lastDeletePod = oldPod
		f.lastState = lastState
		return nil, nil
	}
	f.reconcileCalls++
	f.events = append(f.events, "reconcile:"+string(newPod.UID))
	f.lastOldPod = oldPod
	key := newPod.Namespace + "/" + newPod.Name
	if f.state != nil {
		return f.state[key], nil
	}
	return string(newPod.UID), nil
}

func (f *fakePodHandler) RelatedPodKeys(_ *corev1.Pod) ([]string, error) {
	f.relatedCalls.Add(1)
	if f.relatedStarted != nil {
		f.relatedOnce.Do(func() { close(f.relatedStarted) })
		if f.relatedContinue != nil {
			<-f.relatedContinue
		}
	}
	if f.relatedErr != nil {
		return nil, f.relatedErr
	}
	return f.relatedKeys, nil
}

func (f *fakePodHandler) RecordPodError(pod *corev1.Pod, reason string, err error) {
	f.recordedErrors = append(f.recordedErrors, reason+":"+string(pod.UID)+":"+err.Error())
}

func newPod(namespace, name, uid string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
			UID:       types.UID(uid),
		},
	}
}

func newPodLister(t *testing.T, pods ...*corev1.Pod) corelisters.PodLister {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, pod := range pods {
		if err := indexer.Add(pod); err != nil {
			t.Fatalf("failed to add pod to indexer: %v", err)
		}
	}
	return corelisters.NewPodLister(indexer)
}

type blockingPodLister struct {
	corelisters.PodLister
	listStarted  chan struct{}
	listContinue chan struct{}
	listOnce     sync.Once
}

func (l *blockingPodLister) List(selector labels.Selector) ([]*corev1.Pod, error) {
	l.listOnce.Do(func() { close(l.listStarted) })
	<-l.listContinue
	return l.PodLister.List(selector)
}

func newPodControllerForTest(t *testing.T, pods ...*corev1.Pod) *Controller {
	t.Helper()
	podRecorder := metrics.NewPodRecorder()
	return &Controller{
		name:            "pod-test",
		podLister:       newPodLister(t, pods...),
		networkManager:  networkmanager.Default().Interface(),
		podRecorder:     &podRecorder,
		durationPods:    map[string]podDuration{},
		podController:   &controller.FakeController{},
		podLocks:        syncmap.NewSyncMap[struct{}](),
		deferredPodWork: map[string]sets.Set[string]{},
		networkLocks:    syncmap.NewSyncMap[struct{}](),
		networks:        map[string]*activeNetwork{},
		entries:         map[string]map[string]*podEntry{},
		terminalPodUID:  map[string]map[string]types.UID{},
	}
}

func (c *Controller) reconcileForTest(handler NetworkHandler, key string) error {
	return c.reconcilePodForNetwork(&activeNetwork{ctx: context.Background(), handler: handler}, key)
}

func (c *Controller) entryForTest(netName, podKey string) *podEntry {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.entries[podKey][netName]
}

func waitForPodHandler(t *testing.T, started <-chan struct{}, result chan error, operation string) {
	t.Helper()
	select {
	case <-started:
	case err := <-result:
		// Cleanup may still need to join the operation through this buffered channel.
		result <- err
		t.Fatalf("%s returned before entering the handler: %v", operation, err)
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s to enter the handler", operation)
	}
}

// Release and join a blocked handler even if the test fails before the
// operation would normally resume.
func finishPodOperation(t *testing.T, resume chan struct{}, result <-chan error, operation string) func() {
	t.Helper()
	return sync.OnceFunc(func() {
		t.Helper()
		close(resume)
		if err := waitForPodResult(t, result, operation); err != nil {
			t.Fatalf("finish %s: %v", operation, err)
		}
	})
}

func waitForPodResult(t *testing.T, result <-chan error, operation string) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", operation)
		return nil
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestDeleteDurationTracksReplacement(t *testing.T) {
	c := newPodControllerForTest(t)
	old, replacement := newPod("ns", "pod", "old"), newPod("ns", "pod", "new")
	c.podDeleted(old)
	started := c.pendingPodDuration("ns/pod")
	c.podNeedsUpdate(nil, replacement)
	c.podDeleted(replacement)
	c.finishPodDuration("ns", "pod", nil, started)
	g := gomega.NewWithT(t)
	g.Expect(c.durationPods).To(gomega.HaveKey("ns/pod"), "old cleanup must not finish the replacement's delete")
	g.Expect(c.reconcileForTest(&fakePodHandler{netName: ovntypes.DefaultNetworkName}, "ns/pod")).To(gomega.Succeed())
	g.Expect(c.durationPods).NotTo(gomega.HaveKey("ns/pod"), "the replacement's deletion was observed")
}

func TestDeletedPodDurationWithoutDefaultWorker(t *testing.T) {
	for _, registered := range []bool{false, true} {
		t.Run(fmt.Sprintf("default registered=%t", registered), func(t *testing.T) {
			c := newPodControllerForTest(t)
			if registered {
				handler := &fakePodHandler{netName: ovntypes.DefaultNetworkName,
					syncStarted: make(chan struct{}), syncContinue: make(chan struct{})}
				release := sync.OnceFunc(func() { close(handler.syncContinue) })
				finished := make(chan error, 1)
				go func() {
					_, err := c.RegisterNetworkController(context.Background(), handler)
					finished <- err
				}()
				t.Cleanup(func() {
					release()
					if err := waitForPodResult(t, finished, "default registration"); err != nil {
						t.Errorf("register default handler: %v", err)
					}
				})
				waitForPodHandler(t, handler.syncStarted, finished, "network registration")
			}
			pod := newPod("ns", "pod", "uid")
			c.podNeedsUpdate(nil, pod)
			c.podDeleted(pod)
			if err := c.reconcilePod(context.Background(), "ns/pod"); err != nil {
				t.Fatalf("reconcile the unscoped ns/pod key: %v", err)
			}
			_, pending := c.durationPods["ns/pod"]
			if pending != registered {
				t.Fatalf("pending duration=%t, want %t while default bootstrap is blocked", pending, registered)
			}
		})
	}
}

func TestRegisterNetworkControllerQueuesAndSignalsInitialReconcile(t *testing.T) {
	podA := newPod("ns", "a", "uid-a")
	podB := newPod("ns", "b", "uid-b")
	c := newPodControllerForTest(t, podA, podB)
	queueRecorder := &controller.FakeController{}
	c.podController = queueRecorder
	handler := &fakePodHandler{
		netName: "net-a",
		expect: map[string]bool{
			"ns/a": true,
			"ns/b": false,
		},
	}

	done, err := c.RegisterNetworkController(context.Background(), handler)
	if err != nil {
		t.Fatalf("unexpected register error: %v", err)
	}
	if handler.syncCalls != 1 {
		t.Fatalf("expected one sync call, got %d", handler.syncCalls)
	}
	// Registration only queues work; nothing is reconciled inline.
	if handler.reconcileCalls != 0 {
		t.Fatalf("expected no inline reconcile during registration, got %d", handler.reconcileCalls)
	}
	if isClosed(done.Done()) {
		t.Fatal("expected initial reconcile barrier to be open")
	}
	queueRecorder.Lock()
	queuedReconciles := append([]string(nil), queueRecorder.Reconciles...)
	queueRecorder.Unlock()
	queuedCounts := map[string]int{}
	for _, queuedReconcile := range queuedReconciles {
		queuedCounts[queuedReconcile]++
	}
	if len(queuedReconciles) != 2 ||
		queuedCounts["Reconcile:ns/a|net-a"] != 1 ||
		queuedCounts["Reconcile:ns/b|net-a"] != 1 {
		t.Fatalf("expected registration to enqueue both scoped pod keys once, got %#v", queuedReconciles)
	}

	// Exercise the reconciles directly so the initial-attempt barrier can be
	// inspected after each key; enqueueing itself is asserted above.
	if err := c.reconcilePod(context.Background(), "ns/a|net-a"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if isClosed(done.Done()) {
		t.Fatal("expected barrier to stay open until every pod is attempted")
	}
	if err := c.reconcilePod(context.Background(), "ns/b|net-a"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if !isClosed(done.Done()) {
		t.Fatal("expected barrier to close after every pod was attempted")
	}

	if handler.reconcileCalls != 1 {
		t.Fatalf("expected only the expected pod to be reconciled, got %d", handler.reconcileCalls)
	}
	if entry := c.entryForTest("net-a", "ns/a"); entry == nil || entry.applied == nil || entry.state != "uid-a" {
		t.Fatalf("expected applied entry with state for ns/a, got %#v", entry)
	}
	if entry := c.entryForTest("net-a", "ns/b"); entry != nil {
		t.Fatalf("expected no entry for unexpected pod, got %#v", entry)
	}
}

func TestRegisterNetworkControllerBarrierClosesOnFailedAttempts(t *testing.T) {
	pod := newPod("ns", "pod", "uid")
	c := newPodControllerForTest(t, pod)
	handler := &fakePodHandler{
		netName:      "net-a",
		expect:       map[string]bool{"ns/pod": true},
		reconcileErr: errors.New("boom"),
	}

	done, err := c.RegisterNetworkController(context.Background(), handler)
	if err != nil {
		t.Fatalf("unexpected register error: %v", err)
	}
	if err := c.reconcilePod(context.Background(), "ns/pod|net-a"); err == nil {
		t.Fatal("expected reconcile error")
	}
	// A failed first attempt still counts: a wedged pod must not block
	// dependent controllers forever; it stays on the retry queue.
	if !isClosed(done.Done()) {
		t.Fatal("expected barrier to close after failed attempt")
	}
}

// newPodControllerWithWatchFactory uses the production constructor and queue.
func newPodControllerWithWatchFactory(t *testing.T, pods ...*corev1.Pod) (*Controller, *factory.WatchFactory, *fake.Clientset) {
	t.Helper()
	objects := make([]runtime.Object, 0, len(pods))
	for _, pod := range pods {
		objects = append(objects, pod)
	}
	clients := util.GetOVNClientset(objects...).GetOVNKubeControllerClientset()
	wf, err := factory.NewOVNKubeControllerWatchFactory(clients, "node")
	if err != nil {
		t.Fatalf("create watch factory: %v", err)
	}
	t.Cleanup(wf.Shutdown)
	podRecorder := metrics.NewPodRecorder()
	c := NewController(wf, "pod-test", &podRecorder, networkmanager.Default().Interface())
	t.Cleanup(c.Stop)
	return c, wf, clients.KubeClient.(*fake.Clientset)
}

type recoveringPodHandler struct {
	fakePodHandler
	attempts  int
	recovered chan struct{}
}

func (h *recoveringPodHandler) ReconcilePod(ctx context.Context, oldPod, newPod *corev1.Pod, state interface{}) (interface{}, error) {
	h.attempts++
	if h.attempts <= controller.DefaultMaxAttempts+1 {
		return nil, errors.New("dependency unavailable")
	}
	result, err := h.fakePodHandler.ReconcilePod(ctx, oldPod, newPod, state)
	close(h.recovered)
	return result, err
}

func TestPodWorkerRetriesBeyondDefaultLimit(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		name := "add"
		if deleting {
			name = "delete"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pod := newPod("ns", "pod", "uid")
				var listedPods []*corev1.Pod
				if !deleting {
					listedPods = append(listedPods, pod)
				}
				c, wf, _ := newPodControllerWithWatchFactory(t, listedPods...)
				if err := wf.Start(); err != nil {
					t.Fatalf("start watch factory: %v", err)
				}
				if err := c.Start(); err != nil {
					t.Fatalf("start controller: %v", err)
				}
				// Drain initial informer delivery before registering the network so
				// a late add event cannot supply an extra retry after the limit.
				synctest.Wait()
				handler := &recoveringPodHandler{
					fakePodHandler: fakePodHandler{netName: "net-a", expect: map[string]bool{"ns/pod": true}},
					recovered:      make(chan struct{}),
				}
				if _, err := c.RegisterNetworkController(context.Background(), handler); err != nil {
					t.Fatalf("register network: %v", err)
				}
				if deleting {
					c.markApplied(handler.netName, "ns/pod", pod, "applied")
					c.ReconcileNetwork("ns/pod", handler.netName)
				}
				// Bootstrap supplies the add key; the delete key is queued once
				// above. Recovery must then use the production retry configuration.
				select {
				case <-handler.recovered:
				case <-time.After(10 * time.Minute):
					t.Fatal("worker stopped retrying before recovery")
				}
				c.Stop()
				if handler.attempts != controller.DefaultMaxAttempts+2 {
					t.Fatalf("expected recovery beyond the default retry limit, got %d attempts", handler.attempts)
				}
				if deleting {
					if handler.deleteCalls != 1 || handler.lastState != "applied" {
						t.Fatalf("expected successful teardown with retained state, deletes=%d state=%v", handler.deleteCalls, handler.lastState)
					}
				} else if handler.reconcileCalls != 1 {
					t.Fatalf("expected successful add after recovery, got %d", handler.reconcileCalls)
				}
			})
		})
	}
}

func TestRegisterNetworkControllerBuffersWorkDuringSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pod := newPod("ns", "pod", "uid")
		c := newPodControllerForTest(t, pod)
		healthy := &fakePodHandler{netName: "healthy", expect: map[string]bool{"ns/pod": true}}
		if _, err := c.RegisterNetworkController(context.Background(), healthy); err != nil {
			t.Fatalf("register healthy network: %v", err)
		}
		handler := &fakePodHandler{
			netName: "initializing", expect: map[string]bool{"ns/pod": true},
			syncStarted: make(chan struct{}), syncContinue: make(chan struct{}),
		}
		releaseSync := sync.OnceFunc(func() { close(handler.syncContinue) })
		defer releaseSync()
		registerErr := make(chan error, 1)
		go func() {
			_, err := c.RegisterNetworkController(context.Background(), handler)
			registerErr <- err
		}()
		waitForPodHandler(t, handler.syncStarted, registerErr, "network registration")
		for i := 0; i <= podControllerThreadiness; i++ {
			key := fmt.Sprintf("ns/event-%d|initializing", i)
			if err := c.reconcilePod(context.Background(), key); err != nil {
				t.Fatalf("buffer incoming key %s: %v", key, err)
			}
		}
		if err := c.reconcilePod(context.Background(), relatedPodQueuePrefix+"ns/pod"); err != nil {
			t.Fatalf("buffer related-pod lookup: %v", err)
		}
		if err := c.reconcilePod(context.Background(), "ns/pod|healthy"); err != nil {
			t.Fatalf("reconcile healthy network during bootstrap: %v", err)
		}
		if healthy.reconcileCalls != 1 || handler.reconcileCalls != 0 || handler.relatedCalls.Load() != 0 {
			t.Fatalf("bootstrap blocked healthy work or ran early: healthy=%d initializing=%d related=%d",
				healthy.reconcileCalls, handler.reconcileCalls, handler.relatedCalls.Load())
		}
		queue := c.podController.(*controller.FakeController)
		queue.Lock()
		queue.Reconciles = nil
		queue.Unlock()
		releaseSync()
		if err := waitForPodResult(t, registerErr, "registration"); err != nil {
			t.Fatalf("finish bootstrap: %v", err)
		}
		queue.Lock()
		defer queue.Unlock()
		want := sets.New("Reconcile:"+relatedPodQueuePrefix+"ns/pod", "Reconcile:ns/pod|initializing")
		for i := 0; i <= podControllerThreadiness; i++ {
			want.Insert(fmt.Sprintf("Reconcile:ns/event-%d|initializing", i))
		}
		if got := sets.New(queue.Reconciles...); !got.Equal(want) {
			t.Fatalf("bootstrap queued %v, want initial and buffered keys %v", got, want)
		}
	})
}

func TestRegisterNetworkControllerRetriesSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pod := newPod("ns", "pod", "uid")
		c := newPodControllerForTest(t, pod)
		handler := &fakePodHandler{netName: "network", syncErrors: []error{errors.New("temporary sync failure")}}
		registration, err := c.RegisterNetworkController(context.Background(), handler)
		if err != nil {
			t.Fatalf("retry initial sync: %v", err)
		}
		if handler.syncCalls != 2 || isClosed(registration.Done()) {
			t.Fatalf("expected a successful second sync with first pod attempt pending: calls=%d", handler.syncCalls)
		}
		if err := c.reconcilePod(context.Background(), "ns/pod|network"); err != nil {
			t.Fatalf("attempt the initial pod after sync: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := registration.Wait(ctx); err != nil {
			t.Fatalf("wait for initial attempt: %v", err)
		}
	})
}

func TestRegisterNetworkControllerBoundsSyncRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newPodControllerForTest(t, newPod("ns", "pod", "uid"))
		syncErr := errors.New("sync unavailable")
		handler := &fakePodHandler{netName: "network", syncErr: syncErr}
		start := time.Now()
		_, err := c.RegisterNetworkController(context.Background(), handler)
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, syncErr) {
			t.Fatalf("expected bounded retries retaining the sync error, got %v", err)
		}
		if time.Since(start) != podSyncTimeout || handler.syncCalls < 2 {
			t.Fatalf("sync retried %d times for %v, want %v", handler.syncCalls, time.Since(start), podSyncTimeout)
		}
		if c.getNetwork(handler.netName) != nil || c.entryForTest(handler.netName, "ns/pod") != nil {
			t.Fatal("failed registration retained its network or pod state")
		}
	})
}

// Mutex waits do not count as durably blocked in synctest. Observe the
// contested lock so a delayed goroutine cannot make a negative assertion pass.
func waitForPodControllerMutex(t *testing.T, method string) {
	t.Helper()
	gomega.NewWithT(t).Eventually(func() bool {
		return ovntest.GoroutineHasFrames("pod.(*Controller)."+method, "sync.(*Mutex).Lock")
	}, time.Second, time.Millisecond).Should(gomega.BeTrue(), "%s must reach the contested lock", method)
}

func TestNodeReplayDefersInvalidationUntilTheNextAttempt(t *testing.T) {
	g := gomega.NewWithT(t)
	c := newPodControllerForTest(t, newPod("ns", "pod", "a"))
	handler := &fakePodHandler{
		netName: "blue", expect: map[string]bool{"ns/pod": true},
		reconcileStarted: make(chan struct{}), reconcileContinue: make(chan struct{}),
	}
	_, err := c.RegisterNetworkController(context.Background(), handler)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "register blue")
	defer c.Stop()
	result := make(chan error, 1)
	go func() { result <- c.reconcilePod(context.Background(), "ns/pod|blue") }()
	finish := finishPodOperation(t, handler.reconcileContinue, result, "initial setup")
	defer finish()
	waitForPodHandler(t, handler.reconcileStarted, result, "initial setup")
	queue := c.podController.(*controller.FakeController)
	queue.Reconciles = nil
	replayed := make(chan struct{})
	invalidated := make(chan struct{})
	go func() {
		c.ReconcileNetworkWithInvalidation("ns/pod", "blue", "a", func() { close(invalidated) })
		c.ReconcileNetworkWithInvalidation("ns/pod", "blue", "previous", func() {})
		close(replayed)
	}()
	g.Eventually(replayed, 5*time.Second).Should(gomega.BeClosed(), "node replay must not wait for pod setup")
	g.Expect(queue.Reconciles).To(gomega.Equal([]string{"Reconcile:ns/pod|blue", "Reconcile:ns/pod|blue"}))
	finish()
	g.Expect(invalidated).NotTo(gomega.BeClosed(), "older setup could overwrite an early invalidation")
	g.Expect(c.reconcilePod(context.Background(), "ns/pod|blue")).To(gomega.Succeed())
	g.Expect(invalidated).To(gomega.BeClosed(), "a delayed replay for the old UID must preserve the current repair")
	g.Expect(c.reconcilePod(context.Background(), "ns/pod|blue")).To(gomega.Succeed(), "consume each invalidation once")
}

func TestContendedPodNetworksDoNotBlockOtherPodsOrDeregistration(t *testing.T) {
	c := newPodControllerForTest(t, newPod("ns", "slow", "slow"), newPod("ns", "ready", "ready"))
	defer c.Stop()
	slow := &fakePodHandler{
		netName: "slow", expect: map[string]bool{"ns/slow": true},
		reconcileStarted: make(chan struct{}), reconcileContinue: make(chan struct{}),
	}
	if _, err := c.RegisterNetworkController(context.Background(), slow); err != nil {
		t.Fatalf("register slow network: %v", err)
	}
	finished := make(chan error, 1)
	go func() { finished <- c.reconcilePod(context.Background(), "ns/slow|slow") }()
	finish := finishPodOperation(t, slow.reconcileContinue, finished, "slow network reconciliation")
	defer finish()
	waitForPodHandler(t, slow.reconcileStarted, finished, "slow network reconciliation")

	handlers := make([]*fakePodHandler, podControllerThreadiness)
	for i := range handlers {
		h := &fakePodHandler{
			netName: fmt.Sprintf("network-%d", i), expect: map[string]bool{"ns/slow": true, "ns/ready": true},
		}
		handlers[i] = h
		if _, err := c.RegisterNetworkController(context.Background(), h); err != nil {
			t.Fatalf("register contending network %s: %v", h.netName, err)
		}
		parked := make(chan error, 1)
		go func() { parked <- c.reconcilePod(context.Background(), "ns/slow|"+h.netName) }()
		select {
		case err := <-parked:
			if !errors.Is(err, controller.ErrReconcileDeferred) {
				t.Fatalf("park ns/slow on network %s: %v", h.netName, err)
			}
		case <-time.After(time.Second):
			t.Fatal("a contended pair kept its worker waiting for the pod lock")
		}
		if h.reconcileCalls != 0 {
			t.Fatal("contended pair entered its handler")
		}
	}
	if err := c.reconcilePod(context.Background(), "ns/ready|"+handlers[0].netName); err != nil {
		t.Fatalf("reconcile ns/ready on network %s: %v", handlers[0].netName, err)
	}
	if handlers[0].reconcileCalls != 1 {
		t.Fatal("a ready pod was blocked by another pod's slow network")
	}
	c.DeregisterNetworkController(handlers[1].netName)
	queue := c.podController.(*controller.FakeController)
	queue.Reconciles = nil
	finish()
	for _, h := range handlers {
		gomega.NewWithT(t).Expect(queue.Reconciles).To(gomega.ContainElement("Reconcile:ns/slow|" + h.netName))
	}
	for _, queued := range append([]string(nil), queue.Reconciles...) {
		if err := c.reconcilePod(context.Background(), strings.TrimPrefix(queued, "Reconcile:")); err != nil {
			t.Fatalf("replay deferred work %s: %v", queued, err)
		}
	}
	if handlers[1].reconcileCalls != 0 || handlers[2].reconcileCalls != 1 {
		t.Fatal("deferred work did not respect deregistration and resume healthy handlers")
	}
	if len(c.deferredPodWork) != 0 {
		t.Fatal("completed work left parked pairs behind")
	}
}

type podNetworkManager struct {
	networkmanager.Interface
	primary  string
	networks map[string]string
}

func (m podNetworkManager) GetPrimaryNADForNamespace(string) (string, error) { return m.primary, nil }
func (m podNetworkManager) GetNetworkNameForNADKey(nad string) string        { return m.networks[nad] }

func TestDispatchCurrentAndRetainedPodNetworks(t *testing.T) {
	g := gomega.NewWithT(t)
	pod := newPod("ns", "pod", "new")
	pod.Annotations = map[string]string{nadapi.NetworkAttachmentAnnot: "shared/red, green, green"}
	c := newPodControllerForTest(t, pod)
	c.networkManager = podNetworkManager{primary: "ns/primary", networks: map[string]string{
		"ns/primary": "blue", "shared/red": "red", "ns/green": "green",
	}}
	for _, network := range []string{"default", "blue", "red", "green", "old", "unrelated"} {
		c.networks[network] = &activeNetwork{}
	}
	c.markApplied("old", "ns/pod", newPod("ns", "pod", "old"), "port")
	queue := c.podController.(*controller.FakeController)
	dispatch := func() []string {
		queue.Reconciles = nil
		g.Expect(c.reconcilePod(context.Background(), "ns/pod")).To(gomega.Succeed())
		return queue.Reconciles
	}
	g.Expect(dispatch()).To(gomega.ConsistOf(
		"Reconcile:ns/pod|default", "Reconcile:ns/pod|blue", "Reconcile:ns/pod|green",
		"Reconcile:ns/pod|red", "Reconcile:ns/pod|old",
	), "dispatch each attachment once and retain old-UID cleanup")
	c.podLister = newPodLister(t)
	g.Expect(dispatch()).To(gomega.ConsistOf("Reconcile:ns/pod|default", "Reconcile:ns/pod|old"), "a delete can have no current attachments")
	c.finishTeardown("old", "ns/pod", newPod("ns", "pod", "old"))
	g.Expect(dispatch()).To(gomega.ConsistOf("Reconcile:ns/pod|default"), "retire the previous network")
}

func TestDispatchUnresolvedPodNetworks(t *testing.T) {
	for _, tc := range []struct {
		name, primary, selection string
	}{
		{name: "primary NAD lost its mapping", primary: "ns/primary"},
		{name: "malformed secondary selection", primary: ovntypes.DefaultNetworkName, selection: "[invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := newPod("ns", "pod", "uid")
			pod.Annotations = map[string]string{nadapi.NetworkAttachmentAnnot: tc.selection}
			c := newPodControllerForTest(t, pod)
			c.networkManager = podNetworkManager{primary: tc.primary}
			c.networks["default"] = &activeNetwork{}
			c.networks["blue"] = &activeNetwork{}
			gomega.NewWithT(t).Expect(c.podNetworks("ns/pod", pod)).To(gomega.ConsistOf("default", "blue"),
				"let the handlers classify unresolved attachments")
		})
	}
}

func TestReconcilePodsAfterNetworkChange(t *testing.T) {
	g := gomega.NewWithT(t)
	var pods []*corev1.Pod
	for _, phase := range []corev1.PodPhase{corev1.PodPending, corev1.PodRunning, corev1.PodFailed, corev1.PodSucceeded} {
		pod := newPod("ns", strings.ToLower(string(phase)), string(phase))
		pod.Spec.NodeName = "node"
		pod.Status.Phase = phase
		pods = append(pods, pod)
	}
	pods = append(pods, newPod("ns", "unscheduled", "unscheduled"))
	pods[0].Annotations = map[string]string{nadapi.NetworkAttachmentAnnot: "other/net"}
	pods[1].Annotations = map[string]string{nadapi.NetworkAttachmentAnnot: "alias"}
	unrelated := newPod("ns", "unrelated", "unrelated")
	retained := newPod("ns", "retained", "retained")
	unresolved := newPod("ns", "unresolved", "unresolved")
	unresolved.Annotations = map[string]string{nadapi.NetworkAttachmentAnnot: "pending"}
	for _, pod := range []*corev1.Pod{unrelated, retained, unresolved} {
		pod.Spec.NodeName = "node"
		pods = append(pods, pod)
	}
	c := newPodControllerForTest(t, pods...)
	c.networkManager = podNetworkManager{primary: ovntypes.DefaultNetworkName, networks: map[string]string{
		"other/net": "net-a", "ns/alias": "net-a",
	}}
	c.markApplied("net-a", "ns/retained", retained, "port")
	g.Expect(c.ReconcilePods("net-a")).To(gomega.Succeed())
	g.Expect(c.podController.(*controller.FakeController).Reconciles).To(gomega.ConsistOf(
		"Reconcile:ns/pending|net-a", "Reconcile:ns/running|net-a",
		"Reconcile:ns/retained|net-a", "Reconcile:ns/unresolved|net-a",
	))
}

func TestBootstrapSkipsOnlyConfirmedEmptyPods(t *testing.T) {
	selected := newPod("ns", "selected", "selected")
	unrelated := newPod("ns", "unrelated", "unrelated")
	retained := newPod("ns", "retained", "retained")
	selected.Annotations = map[string]string{nadapi.NetworkAttachmentAnnot: "other/net"}
	c := newPodControllerForTest(t, selected, unrelated, retained)
	c.networkManager = podNetworkManager{primary: ovntypes.DefaultNetworkName, networks: map[string]string{"other/net": "net-a"}}
	handler := &fakePodHandler{
		netName:   "net-a",
		expect:    map[string]bool{"ns/selected": true},
		emptyPods: sets.New(selected.UID, unrelated.UID),
	}
	done, err := c.RegisterNetworkController(context.Background(), handler)
	if err != nil {
		t.Fatalf("register network with empty bootstrap pods: %v", err)
	}
	gomega.NewWithT(t).Expect(c.podController.(*controller.FakeController).Reconciles).To(gomega.ConsistOf(
		"Reconcile:ns/selected|net-a", "Reconcile:ns/retained|net-a",
	))
	for _, pod := range []*corev1.Pod{selected, retained} {
		if err := c.reconcilePod(context.Background(), pod.Namespace+"/"+pod.Name+"|net-a"); err != nil {
			t.Fatalf("reconcile initial pod %s/%s: %v", pod.Namespace, pod.Name, err)
		}
	}
	if !isClosed(done.Done()) || handler.reconcileCalls != 1 || handler.deleteCalls != 1 || handler.lastDeletePod.UID != retained.UID {
		t.Fatalf("expected selected pod setup, retained pod cleanup, and a completed barrier; events: %v", handler.events)
	}
	// The empty-state result is startup-only. Once a pod is reconciled, its
	// subsequently detached attachment must still be cleaned up.
	handler.expect["ns/selected"] = false
	if err := c.reconcilePod(context.Background(), "ns/selected|net-a"); err != nil {
		t.Fatalf("reconcile detached pod ns/selected: %v", err)
	}
	if handler.deleteCalls != 2 || handler.lastDeletePod.UID != selected.UID {
		t.Fatalf("expected cleanup of the newly applied attachment; events: %v", handler.events)
	}
}

func TestBootstrapPreservesObservationsDuringSync(t *testing.T) {
	for _, observation := range []string{"update", "delete", "old-uid-delete"} {
		t.Run(observation, func(t *testing.T) {
			pod := newPod("ns", "pod", "listed")
			c := newPodControllerForTest(t, pod)
			handler := &fakePodHandler{
				netName:      "net-a",
				emptyPods:    sets.New(pod.UID),
				syncStarted:  make(chan struct{}),
				syncContinue: make(chan struct{}),
			}
			release := sync.OnceFunc(func() { close(handler.syncContinue) })
			defer release()
			registerErr := make(chan error, 1)
			go func() {
				_, err := c.RegisterNetworkController(context.Background(), handler)
				registerErr <- err
			}()
			waitForPodHandler(t, handler.syncStarted, registerErr, "network registration")
			observed := pod.DeepCopy()
			switch observation {
			case "update":
				observed.Annotations = map[string]string{"new-attachment": "present"}
				c.podLister = newPodLister(t, observed)
				c.refreshLastSeen(observed)
			case "delete":
				c.rememberDeletedPod(observed)
				c.podLister = newPodLister(t)
			case "old-uid-delete":
				observed.UID = "old"
				c.rememberDeletedPod(observed)
			}
			release()
			if err := waitForPodResult(t, registerErr, "registration"); err != nil {
				t.Fatalf("finish registration after concurrent observation: %v", err)
			}
			if err := c.reconcilePod(context.Background(), "ns/pod|net-a"); err != nil {
				t.Fatalf("reconcile retained bootstrap pod ns/pod: %v", err)
			}
			if len(handler.events) == 0 || handler.events[0] != "delete:"+string(observed.UID) {
				t.Fatalf("startup must preserve the concurrently observed UID; events: %v", handler.events)
			}
			if observation == "update" {
				gomega.NewWithT(t).Expect(handler.lastDeletePod.Annotations).To(gomega.HaveKeyWithValue("new-attachment", "present"))
			}
		})
	}
}

func TestBootstrapDeleteBeforeFirstAttemptUsesLatestDeleteObject(t *testing.T) {
	for _, tc := range []struct {
		name       string
		olderUID   bool
		beforeSeed bool
	}{
		{name: "listed pod deleted during sync"},
		{name: "older tombstone precedes listed pod deletion", olderUID: true},
		{name: "both tombstones arrive before seeding", olderUID: true, beforeSeed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := newPod("ns", "pod", "uid")
			deletedPod := pod.DeepCopy()
			deletedPod.Status.Phase = corev1.PodSucceeded
			deletedPod.Annotations = map[string]string{"final-attachment": "present"}
			c := newPodControllerForTest(t, pod)
			started, proceed := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(proceed) })
			defer release()
			handler := &fakePodHandler{netName: ovntypes.DefaultNetworkName}
			if tc.beforeSeed {
				c.podLister = &blockingPodLister{PodLister: c.podLister, listStarted: started, listContinue: proceed}
			} else {
				handler.syncStarted, handler.syncContinue = started, proceed
			}
			registered := make(chan error, 1)
			go func() {
				_, err := c.RegisterNetworkController(context.Background(), handler)
				registered <- err
			}()
			g := gomega.NewWithT(t)
			g.Eventually(started).Should(gomega.BeClosed())
			if tc.olderUID {
				c.podDeleted(newPod("ns", "pod", "old"))
			}
			c.podDeleted(deletedPod)
			// The blocked lister retains its original listing, but subsequent
			// reconciles must observe that the listed pod has also disappeared.
			c.podLister = newPodLister(t)
			release()
			g.Eventually(registered).Should(gomega.Receive(gomega.Succeed()))
			done := c.getNetwork(handler.netName).done
			wantEvents := []string{"delete:uid"}
			if tc.olderUID {
				wantEvents = append([]string{"delete:old"}, wantEvents...)
			}
			for i := range wantEvents {
				if i != 0 {
					g.Expect(done).NotTo(gomega.BeClosed(), "older UID cleanup must not release the startup barrier")
					handler.reconcileErr = errors.New("retry final UID cleanup")
					g.Expect(c.reconcilePod(context.Background(), "ns/pod|"+ovntypes.DefaultNetworkName)).To(gomega.MatchError(handler.reconcileErr))
					g.Expect(done).To(gomega.BeClosed(), "a failed attempt for the listed UID counts")
					g.Expect(c.durationPods).To(gomega.HaveKey("ns/pod"), "a failed final cleanup keeps the delete sample pending")
					handler.reconcileErr = nil
				}
				g.Expect(c.reconcilePod(context.Background(), "ns/pod|"+ovntypes.DefaultNetworkName)).To(gomega.Succeed())
				if i < len(wantEvents)-1 {
					g.Expect(c.durationPods).To(gomega.HaveKey("ns/pod"), "another UID still needs cleanup")
				} else {
					g.Expect(c.durationPods).NotTo(gomega.HaveKey("ns/pod"), "all UIDs have been cleaned up")
				}
			}
			g.Expect(handler.events).To(gomega.Equal(wantEvents))
			g.Expect(handler.lastDeletePod.Status.Phase).To(gomega.Equal(corev1.PodSucceeded))
			g.Expect(handler.lastDeletePod.Annotations).To(gomega.HaveKeyWithValue("final-attachment", "present"))
		})
	}
}

func TestBootstrapKeepsListedUIDAcrossRapidSameNameDeletes(t *testing.T) {
	listedPod := newPod("ns", "pod", "listed-with-durable-state")
	replacementPod := newPod("ns", "pod", "replacement-without-state")
	c := newPodControllerForTest(t, listedPod)
	handler := &fakePodHandler{
		netName:      "net-a",
		syncStarted:  make(chan struct{}),
		syncContinue: make(chan struct{}),
	}

	release := sync.OnceFunc(func() { close(handler.syncContinue) })
	defer release()
	registerErr := make(chan error, 1)
	go func() {
		_, err := c.RegisterNetworkController(context.Background(), handler)
		registerErr <- err
	}()
	waitForPodHandler(t, handler.syncStarted, registerErr, "network registration")
	// SyncPods may have retained durable state for listedPod. Preserve that
	// generation even if a same-name replacement is also deleted before the
	// initial per-pod reconcile gets to run.
	c.rememberDeletedPod(listedPod)
	c.podLister = newPodLister(t, replacementPod)
	c.refreshLastSeen(replacementPod)
	c.rememberDeletedPod(replacementPod)
	c.podLister = newPodLister(t)
	release()
	if err := waitForPodResult(t, registerErr, "registration"); err != nil {
		t.Fatalf("unexpected register error: %v", err)
	}

	if err := c.reconcilePod(context.Background(), "ns/pod|net-a"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if got := handler.events; len(got) == 0 || got[0] != "delete:"+string(listedPod.UID) {
		t.Fatalf("expected the listed UID to be cleaned up, got %#v", got)
	}
}

func TestBootstrapReplacementDeletesListedUIDBeforeReconcilingCurrentUID(t *testing.T) {
	oldPod := newPod("ns", "pod", "old")
	newPod := newPod("ns", "pod", "new")
	c := newPodControllerForTest(t, oldPod)
	handler := &fakePodHandler{
		netName: "net-a",
		expect:  map[string]bool{"ns/pod": true},
	}

	if _, err := c.RegisterNetworkController(context.Background(), handler); err != nil {
		t.Fatalf("unexpected register error: %v", err)
	}
	c.podLister = newPodLister(t, newPod)
	if err := c.reconcilePod(context.Background(), "ns/pod|net-a"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	if got := handler.events; len(got) != 2 || got[0] != "delete:old" || got[1] != "reconcile:new" {
		t.Fatalf("unexpected bootstrap replacement order: %#v", got)
	}
}

func TestBootstrapDeleteTombstoneWinsOverListedReplacement(t *testing.T) {
	oldPod := newPod("ns", "pod", "old")
	newPod := newPod("ns", "pod", "new")
	c := newPodControllerForTest(t, newPod)
	listStarted := make(chan struct{})
	listContinue := make(chan struct{})
	c.podLister = &blockingPodLister{
		PodLister:    c.podLister,
		listStarted:  listStarted,
		listContinue: listContinue,
	}
	handler := &fakePodHandler{
		netName: "net-a",
		expect:  map[string]bool{"ns/pod": true},
	}

	release := sync.OnceFunc(func() { close(listContinue) })
	defer release()
	registerErr := make(chan error, 1)
	go func() {
		_, err := c.RegisterNetworkController(context.Background(), handler)
		registerErr <- err
	}()
	waitForPodHandler(t, listStarted, registerErr, "network registration")
	// The old pod's delete can arrive after publication but before the
	// bootstrap list is seeded. It must not be overwritten by the listed
	// replacement, otherwise old durable state is never torn down.
	c.rememberDeletedPod(oldPod)
	release()
	if err := waitForPodResult(t, registerErr, "registration"); err != nil {
		t.Fatalf("unexpected register error: %v", err)
	}

	if err := c.reconcilePod(context.Background(), "ns/pod|net-a"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if got := handler.events; len(got) != 2 || got[0] != "delete:old" || got[1] != "reconcile:new" {
		t.Fatalf("unexpected tombstone/replacement order: %#v", got)
	}
}

func TestUIDReplacementTeardownPrecedesExpectedError(t *testing.T) {
	oldPod := newPod("ns", "pod", "old")
	newPod := newPod("ns", "pod", "new")
	c := newPodControllerForTest(t, oldPod)
	handler := &fakePodHandler{
		netName:     "net-a",
		expectedErr: errors.New("cannot resolve replacement eligibility"),
	}
	if _, err := c.RegisterNetworkController(context.Background(), handler); err != nil {
		t.Fatalf("unexpected register error: %v", err)
	}

	c.podLister = newPodLister(t, newPod)
	err := c.reconcilePod(context.Background(), "ns/pod|net-a")
	if err == nil {
		t.Fatal("expected replacement eligibility error")
	}
	if got := handler.events; len(got) != 1 || got[0] != "delete:old" {
		t.Fatalf("expected old UID teardown before eligibility error, got %#v", got)
	}
	entry := c.entryForTest(handler.netName, "ns/pod")
	if entry == nil || entry.lastSeen == nil || entry.lastSeen.UID != newPod.UID {
		t.Fatalf("expected replacement to be retained for retry after old teardown, got %#v", entry)
	}
}

func TestLateBootstrapDeleteTombstoneReplacesListedReplacementSeed(t *testing.T) {
	oldPod := newPod("ns", "pod", "old")
	newPod := newPod("ns", "pod", "new")
	c := newPodControllerForTest(t, newPod)
	handler := &fakePodHandler{
		netName:      "net-a",
		expect:       map[string]bool{"ns/pod": true},
		syncStarted:  make(chan struct{}),
		syncContinue: make(chan struct{}),
	}

	release := sync.OnceFunc(func() { close(handler.syncContinue) })
	defer release()
	registerErr := make(chan error, 1)
	go func() {
		_, err := c.RegisterNetworkController(context.Background(), handler)
		registerErr <- err
	}()
	waitForPodHandler(t, handler.syncStarted, registerErr, "network registration")
	c.rememberDeletedPod(oldPod)
	release()
	if err := waitForPodResult(t, registerErr, "registration"); err != nil {
		t.Fatalf("unexpected register error: %v", err)
	}

	g := gomega.NewWithT(t)
	handler.reconcileErr = errors.New("old UID cleanup failed")
	g.Expect(c.reconcilePod(context.Background(), "ns/pod|net-a")).To(gomega.MatchError(handler.reconcileErr))
	g.Expect(c.getNetwork(handler.netName).done).To(gomega.BeClosed(), "a failed prerequisite counts as an attempt")
	g.Expect(handler.reconcileCalls).To(gomega.BeZero(), "setup waits for cleanup to succeed")
	handler.reconcileErr = nil
	g.Expect(c.reconcilePod(context.Background(), "ns/pod|net-a")).To(gomega.Succeed())
	if got := handler.events; len(got) != 2 || got[0] != "delete:old" || got[1] != "reconcile:new" {
		t.Fatalf("unexpected late-tombstone replacement order: %#v", got)
	}
}

func TestReconcileRetryAfterFailedAddStillLooksLikeAdd(t *testing.T) {
	pod := newPod("ns", "pod", "uid")
	c := newPodControllerForTest(t, pod)
	handler := &fakePodHandler{
		netName:      "net-a",
		expect:       map[string]bool{"ns/pod": true},
		reconcileErr: errors.New("boom"),
	}

	if _, err := c.RegisterNetworkController(context.Background(), handler); err != nil {
		t.Fatalf("unexpected register error: %v", err)
	}
	if err := c.reconcilePod(context.Background(), "ns/pod|net-a"); err == nil {
		t.Fatal("expected reconcile error")
	}

	handler.reconcileErr = nil
	if err := c.reconcilePod(context.Background(), "ns/pod|net-a"); err != nil {
		t.Fatalf("unexpected retry error: %v", err)
	}
	if handler.lastOldPod != nil {
		t.Fatalf("expected retry before first success to pass nil oldPod, got %#v", handler.lastOldPod)
	}
	if entry := c.entryForTest("net-a", "ns/pod"); entry == nil || entry.applied == nil {
		t.Fatalf("expected retry to apply pod, got %#v", entry)
	}
}

func TestDeregisterNetworkControllerClearsState(t *testing.T) {
	pod := newPod("ns", "pod", "uid")
	c := newPodControllerForTest(t, pod)
	handler := &fakePodHandler{netName: "net-a", expect: map[string]bool{"ns/pod": true}}

	if _, err := c.RegisterNetworkController(context.Background(), handler); err != nil {
		t.Fatalf("unexpected register error: %v", err)
	}
	if err := c.reconcilePod(context.Background(), "ns/pod|net-a"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	c.DeregisterNetworkController("net-a")
	if c.getNetwork("net-a") != nil {
		t.Fatal("expected network to be deregistered")
	}
	if entry := c.entryForTest("net-a", "ns/pod"); entry != nil {
		t.Fatalf("expected entries to be cleared, got %#v", entry)
	}
	// Reconciles for a deregistered network are silent no-ops.
	if err := c.reconcilePod(context.Background(), "ns/pod|net-a"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if handler.reconcileCalls != 1 {
		t.Fatalf("expected no reconcile after deregistration, got %d", handler.reconcileCalls)
	}
}

func TestDeregisterCleanupFinishesBeforeSameNameRegistration(t *testing.T) {
	oldPod := newPod("ns", "pod", "old")
	newPod := newPod("ns", "pod", "new")
	c := newPodControllerForTest(t, oldPod)
	oldHandler := &fakePodHandler{
		netName: "net-a",
		expect:  map[string]bool{"ns/pod": true},
	}
	if _, err := c.RegisterNetworkController(context.Background(), oldHandler); err != nil {
		t.Fatalf("unexpected old-generation register error: %v", err)
	}
	if err := c.reconcilePod(context.Background(), "ns/pod|net-a"); err != nil {
		t.Fatalf("unexpected old-generation reconcile error: %v", err)
	}

	oldNetwork := c.getNetwork(oldHandler.netName)
	if oldNetwork == nil || !oldNetwork.enter("ns/pod|net-a") {
		t.Fatal("failed to reserve an old-generation in-flight operation")
	}
	releaseOldNetwork := sync.OnceFunc(oldNetwork.leave)
	defer releaseOldNetwork()
	deregisterDone := make(chan struct{})
	go func() {
		c.DeregisterNetworkController(oldHandler.netName)
		close(deregisterDone)
	}()
	gomega.NewWithT(t).Eventually(func() *activeNetwork {
		return c.getNetwork(oldHandler.netName)
	}, time.Second, time.Millisecond).Should(gomega.BeNil(), "deregistration did not remove the old network")

	c.podLister = newPodLister(t, newPod)
	newHandler := &fakePodHandler{
		netName:     oldHandler.netName,
		syncStarted: make(chan struct{}),
	}
	registerAttempted := make(chan struct{})
	registerErr := make(chan error, 1)
	go func() {
		close(registerAttempted)
		_, err := c.RegisterNetworkController(context.Background(), newHandler)
		registerErr <- err
	}()
	waitForPodHandler(t, registerAttempted, nil, "network registration")
	waitForPodControllerMutex(t, "RegisterNetworkController")
	select {
	case <-newHandler.syncStarted:
		t.Fatal("same-name registration started before old-generation cleanup")
	default:
	}

	releaseOldNetwork()
	select {
	case <-deregisterDone:
	case <-time.After(time.Second):
		t.Fatal("old-generation deregistration did not finish")
	}
	select {
	case <-newHandler.syncStarted:
	case <-time.After(time.Second):
		t.Fatal("new generation did not start after deregistration cleanup")
	}
	if err := waitForPodResult(t, registerErr, "registration"); err != nil {
		t.Fatalf("unexpected new-generation register error: %v", err)
	}
	if c.getNetwork(newHandler.netName) == nil {
		t.Fatal("old-generation cleanup removed the new network")
	}
	entry := c.entryForTest(newHandler.netName, "ns/pod")
	if entry == nil || entry.lastSeen == nil || entry.lastSeen.UID != newPod.UID {
		t.Fatalf("old-generation cleanup erased new state: %#v", entry)
	}
}

func TestFailedRegistrationCleanupFinishesBeforeSameNameRegistration(t *testing.T) {
	oldPod := newPod("ns", "pod", "old")
	newPod := newPod("ns", "pod", "new")
	c := newPodControllerForTest(t, oldPod)
	oldHandler := &fakePodHandler{
		netName:      "net-a",
		syncStarted:  make(chan struct{}),
		syncContinue: make(chan struct{}),
		syncErr:      errors.New("bootstrap failed"),
	}
	releaseSync := sync.OnceFunc(func() { close(oldHandler.syncContinue) })
	defer releaseSync()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	oldRegisterErr := make(chan error, 1)
	go func() {
		_, err := c.RegisterNetworkController(ctx, oldHandler)
		oldRegisterErr <- err
	}()
	waitForPodHandler(t, oldHandler.syncStarted, oldRegisterErr, "network registration")

	c.podLister = newPodLister(t, newPod)
	newHandler := &fakePodHandler{
		netName:     oldHandler.netName,
		syncStarted: make(chan struct{}),
	}
	registerAttempted := make(chan struct{})
	newRegisterErr := make(chan error, 1)
	go func() {
		close(registerAttempted)
		_, err := c.RegisterNetworkController(context.Background(), newHandler)
		newRegisterErr <- err
	}()
	waitForPodHandler(t, registerAttempted, nil, "network registration")
	waitForPodControllerMutex(t, "RegisterNetworkController")
	select {
	case <-newHandler.syncStarted:
		t.Fatal("same-name registration started before failed-generation cleanup")
	default:
	}

	cancel()
	releaseSync()
	if err := waitForPodResult(t, oldRegisterErr, "canceled registration"); err == nil {
		t.Fatal("expected old-generation bootstrap failure")
	}
	select {
	case <-newHandler.syncStarted:
	case <-time.After(time.Second):
		t.Fatal("new generation did not start after failed registration cleanup")
	}
	if err := waitForPodResult(t, newRegisterErr, "replacement registration"); err != nil {
		t.Fatalf("unexpected new-generation register error: %v", err)
	}
	if c.getNetwork(newHandler.netName) == nil {
		t.Fatal("failed-generation cleanup removed the new network")
	}
	entry := c.entryForTest(newHandler.netName, "ns/pod")
	if entry == nil || entry.lastSeen == nil || entry.lastSeen.UID != newPod.UID {
		t.Fatalf("failed-generation cleanup erased new state: %#v", entry)
	}
}

func TestReconcilePodUIDChangeDeletesBeforeReconcile(t *testing.T) {
	oldPod := newPod("ns", "pod", "old")
	newerPod := newPod("ns", "pod", "new")
	c := newPodControllerForTest(t, newerPod)
	handler := &fakePodHandler{
		netName: "net-a",
		expect:  map[string]bool{"ns/pod": true},
	}
	c.markApplied(handler.netName, "ns/pod", oldPod, "old-state")

	if err := c.reconcileForTest(handler, "ns/pod"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	if handler.deleteCalls != 1 || handler.reconcileCalls != 1 {
		t.Fatalf("expected one delete and one reconcile, got deletes=%d reconciles=%d", handler.deleteCalls, handler.reconcileCalls)
	}
	if got := handler.events; len(got) != 2 || got[0] != "delete:old" || got[1] != "reconcile:new" {
		t.Fatalf("unexpected event order: %#v", got)
	}
	if handler.lastState != "old-state" {
		t.Fatalf("expected old cached state, got %#v", handler.lastState)
	}
	entry := c.entryForTest(handler.netName, "ns/pod")
	if entry == nil || entry.applied == nil || entry.applied.UID != newerPod.UID {
		t.Fatalf("expected applied entry updated to new UID, got %#v", entry)
	}
}

func TestReconcilePodDeleteClearsEntry(t *testing.T) {
	oldPod := newPod("ns", "pod", "old")
	c := newPodControllerForTest(t)
	handler := &fakePodHandler{netName: "net-a"}
	c.markApplied(handler.netName, "ns/pod", oldPod, "old-state")

	if err := c.reconcileForTest(handler, "ns/pod"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	if handler.deleteCalls != 1 {
		t.Fatalf("expected one delete, got %d", handler.deleteCalls)
	}
	if handler.lastDeletePod.UID != oldPod.UID || handler.lastState != "old-state" {
		t.Fatalf("unexpected delete input pod=%#v state=%#v", handler.lastDeletePod, handler.lastState)
	}
	if entry := c.entryForTest(handler.netName, "ns/pod"); entry != nil {
		t.Fatal("expected entry to be cleared")
	}
}

func TestReconcilePodRecordsUpdateError(t *testing.T) {
	oldPod := newPod("ns", "pod", "uid")
	currentPod := newPod("ns", "pod", "uid")
	c := newPodControllerForTest(t, currentPod)
	handler := &fakePodHandler{
		netName:      "net-a",
		expect:       map[string]bool{"ns/pod": true},
		reconcileErr: errors.New("boom"),
	}
	c.markApplied(handler.netName, "ns/pod", oldPod, "old-state")

	if err := c.reconcileForTest(handler, "ns/pod"); err == nil {
		t.Fatal("expected reconcile error")
	}

	expected := "ErrorUpdatingResource:uid:boom"
	if len(handler.recordedErrors) != 1 || handler.recordedErrors[0] != expected {
		t.Fatalf("expected recorded error %q, got %#v", expected, handler.recordedErrors)
	}
}

func TestPendingPodAnnotationWaitsForUpdate(t *testing.T) {
	g := gomega.NewWithT(t)
	pod := newPod("ns", "pod", "uid")
	c := newPodControllerForTest(t, pod)
	handler := &fakePodHandler{
		netName: "net-a", expect: map[string]bool{"ns/pod": true},
		reconcileErr: fmt.Errorf("ensure port: %w", ErrPodAnnotationPending),
	}
	g.Expect(c.reconcileForTest(handler, "ns/pod")).To(gomega.Succeed(), "wait without a rate-limited retry")
	g.Expect(handler.recordedErrors).To(gomega.BeEmpty())
	entry := c.entryForTest(handler.netName, "ns/pod")
	g.Expect(entry).NotTo(gomega.BeNil(), "retain the pod for deletion while waiting")
	g.Expect(entry.applied).To(gomega.BeNil())

	updated := pod.DeepCopy()
	updated.Annotations = map[string]string{ovntypes.OvnPodAnnotationName: `{"ns/nad":{"mac_address":"0a:58:64:80:00:03"}}`}
	c.podLister = newPodLister(t, updated)
	g.Expect(c.podNeedsUpdate(pod, updated)).To(gomega.BeTrue())
	handler.reconcileErr = nil
	g.Expect(c.reconcileForTest(handler, "ns/pod")).To(gomega.Succeed())
	g.Expect(handler.lastOldPod).To(gomega.BeNil(), "the first successful attempt still needs to set up the port")
	g.Expect(entry.applied).To(gomega.Equal(updated))
}

func TestRejectedPodConfigurationPreservesAppliedState(t *testing.T) {
	for _, hadAppliedState := range []bool{false, true} {
		t.Run(fmt.Sprintf("previously-applied=%t", hadAppliedState), func(t *testing.T) {
			g := gomega.NewWithT(t)
			pod := newPod("ns", "pod", "uid")
			pod.ResourceVersion = "2"
			c := newPodControllerForTest(t, pod)
			handler := &fakePodHandler{
				netName: "net-a", expect: map[string]bool{"ns/pod": true},
				reconcileErr: fmt.Errorf("resolve attachments: %w", &PodConfigurationError{Err: errors.New("invalid selection")}),
			}
			var applied *corev1.Pod
			var state interface{}
			reason := "ErrorAddingResource"
			if hadAppliedState {
				applied = pod.DeepCopy()
				applied.ResourceVersion = "1"
				state, reason = "previous-ports", "ErrorUpdatingResource"
				c.markApplied(handler.netName, "ns/pod", applied, state)
			}
			for i := 0; i < 2; i++ {
				g.Expect(c.reconcileForTest(handler, "ns/pod")).To(gomega.Succeed(),
					"invalid input must not schedule retries")
				entry := c.entryForTest(handler.netName, "ns/pod")
				g.Expect(entry).NotTo(gomega.BeNil(), "retain the rejected observation")
				g.Expect(entry.applied).To(gomega.Equal(applied), "rejecting input must preserve the successful snapshot")
				if hadAppliedState {
					g.Expect(entry.state).To(gomega.Equal(state), "rejecting input must preserve teardown state")
				} else {
					g.Expect(entry.state).To(gomega.BeNil(), "rejected initial setup must not create teardown state")
				}
			}
			g.Expect(handler.recordedErrors).To(gomega.Equal([]string{reason + ":uid:resolve attachments: invalid selection"}),
				"report the configuration error once")

			// Fixing the input must still use the last successful snapshot. A
			// first setup failure remains an add failure after rejected input.
			corrected := pod.DeepCopy()
			corrected.ResourceVersion = "3"
			c.podLister = newPodLister(t, corrected)
			handler.reconcileErr = errors.New("database unavailable")
			g.Expect(c.reconcileForTest(handler, "ns/pod")).To(gomega.MatchError(handler.reconcileErr))
			g.Expect(handler.recordedErrors).To(gomega.Equal([]string{reason + ":uid:resolve attachments: invalid selection", reason + ":uid:database unavailable"}), "record the transient failure separately")
			handler.reconcileErr = nil
			g.Expect(c.reconcileForTest(handler, "ns/pod")).To(gomega.Succeed())
			g.Expect(handler.lastOldPod).To(gomega.Equal(applied))
			entry := c.entryForTest(handler.netName, "ns/pod")
			g.Expect(entry).NotTo(gomega.BeNil(), "retain the corrected pod")
			g.Expect(entry.applied).To(gomega.Equal(corrected))
		})
	}
}

func TestReconcilePodRecordsErrorOncePerFailureStreak(t *testing.T) {
	pod := newPod("ns", "pod", "uid")
	c := newPodControllerForTest(t, pod)
	handler := &fakePodHandler{
		netName:      "net-a",
		expect:       map[string]bool{"ns/pod": true},
		reconcileErr: errors.New("boom"),
	}

	// Reconciles retry indefinitely; repeated identical failures must not
	// flood the recorder with duplicate events.
	for i := 0; i < 3; i++ {
		if err := c.reconcileForTest(handler, "ns/pod"); err == nil {
			t.Fatal("expected reconcile error")
		}
	}
	if len(handler.recordedErrors) != 1 {
		t.Fatalf("expected one recorded error for repeated failure, got %#v", handler.recordedErrors)
	}

	// A different error is recorded again.
	handler.reconcileErr = errors.New("bang")
	if err := c.reconcileForTest(handler, "ns/pod"); err == nil {
		t.Fatal("expected reconcile error")
	}
	if len(handler.recordedErrors) != 2 {
		t.Fatalf("expected second recorded error after error change, got %#v", handler.recordedErrors)
	}

	// After a successful reconcile the next failure starts a new streak.
	handler.reconcileErr = nil
	if err := c.reconcileForTest(handler, "ns/pod"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	handler.reconcileErr = errors.New("bang")
	if err := c.reconcileForTest(handler, "ns/pod"); err == nil {
		t.Fatal("expected reconcile error")
	}
	if len(handler.recordedErrors) != 3 {
		t.Fatalf("expected recorded error after new failure streak, got %#v", handler.recordedErrors)
	}
}

func TestReconcilePodRecordsDeleteError(t *testing.T) {
	oldPod := newPod("ns", "pod", "old")
	c := newPodControllerForTest(t)
	handler := &fakePodHandler{
		netName:      "net-a",
		expect:       map[string]bool{},
		reconcileErr: errors.New("boom"),
	}
	c.markApplied(handler.netName, "ns/pod", oldPod, "old-state")

	if err := c.reconcileForTest(handler, "ns/pod"); err == nil {
		t.Fatal("expected reconcile error")
	}

	expected := "ErrorDeletingResource:old:boom"
	if len(handler.recordedErrors) != 1 || handler.recordedErrors[0] != expected {
		t.Fatalf("expected recorded error %q, got %#v", expected, handler.recordedErrors)
	}
}

func TestReconcilePodAbsentWithoutEntryDoesNotLeak(t *testing.T) {
	c := newPodControllerForTest(t)
	handler := &fakePodHandler{netName: "net-a"}

	if err := c.reconcileForTest(handler, "ns/pod"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if handler.deleteCalls != 0 || len(c.entries) != 0 {
		t.Fatalf("expected no delete and no entries, got deletes=%d entries=%#v", handler.deleteCalls, c.entries)
	}
}

func TestReconcilePodDeleteAfterFailedAddRunsTeardown(t *testing.T) {
	pod := newPod("ns", "pod", "uid")
	c := newPodControllerForTest(t, pod)
	handler := &fakePodHandler{
		netName:      "net-a",
		expect:       map[string]bool{"ns/pod": true},
		reconcileErr: errors.New("boom"),
	}

	if err := c.reconcileForTest(handler, "ns/pod"); err == nil {
		t.Fatal("expected reconcile error")
	}

	// The pod is deleted before a retry succeeds. Partially applied state
	// from the failed add must still be torn down.
	c.podLister = newPodLister(t)
	handler.reconcileErr = nil

	if err := c.reconcileForTest(handler, "ns/pod"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if handler.deleteCalls != 1 {
		t.Fatalf("expected teardown after failed add, got %d deletes", handler.deleteCalls)
	}
	if handler.lastDeletePod.UID != pod.UID || handler.lastState != nil {
		t.Fatalf("unexpected delete input pod=%#v state=%#v", handler.lastDeletePod, handler.lastState)
	}
	if entry := c.entryForTest(handler.netName, "ns/pod"); entry != nil {
		t.Fatal("expected entry to be cleared")
	}
}

func TestReconcileCompletedUnexpectedPodWithoutEntryRunsDelete(t *testing.T) {
	pod := newPod("ns", "pod", "uid")
	pod.Status.Phase = corev1.PodFailed
	c := newPodControllerForTest(t, pod)
	handler := &fakePodHandler{netName: "net-a", expect: map[string]bool{"ns/pod": false}}

	if err := c.reconcileForTest(handler, "ns/pod"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	if handler.deleteCalls != 1 {
		t.Fatalf("expected one delete, got %d", handler.deleteCalls)
	}
	if handler.lastDeletePod.UID != pod.UID || handler.lastState != nil {
		t.Fatalf("unexpected delete input pod=%#v state=%#v", handler.lastDeletePod, handler.lastState)
	}
	if entry := c.entryForTest(handler.netName, "ns/pod"); entry != nil {
		t.Fatal("expected no entry after fallback delete")
	}
}

func TestFallbackDeleteFailureRetainsPodAfterInformerDeletion(t *testing.T) {
	pod := newPod("ns", "pod", "uid")
	pod.Status.Phase = corev1.PodFailed
	c := newPodControllerForTest(t, pod)
	handler := &fakePodHandler{
		netName:      "net-a",
		expect:       map[string]bool{"ns/pod": false},
		reconcileErr: errors.New("delete failed"),
	}

	if err := c.reconcileForTest(handler, "ns/pod"); err == nil {
		t.Fatal("expected first fallback delete to fail")
	}
	entry := c.entryForTest(handler.netName, "ns/pod")
	if entry == nil || entry.lastSeen == nil || entry.lastSeen.UID != pod.UID {
		t.Fatalf("expected failed fallback delete to retain pod, got %#v", entry)
	}

	c.podLister = newPodLister(t)
	handler.reconcileErr = nil
	if err := c.reconcileForTest(handler, "ns/pod"); err != nil {
		t.Fatalf("unexpected retry error: %v", err)
	}
	if handler.deleteCalls != 1 || handler.lastDeletePod == nil || handler.lastDeletePod.UID != pod.UID {
		t.Fatalf("expected retry to delete retained pod, calls=%d pod=%#v", handler.deleteCalls, handler.lastDeletePod)
	}
	if entry := c.entryForTest(handler.netName, "ns/pod"); entry != nil {
		t.Fatalf("expected successful retry to clear entry, got %#v", entry)
	}
}

func TestReconcileCompletedUnexpectedPodDeleteDedupedByUID(t *testing.T) {
	pod := newPod("ns", "pod", "uid")
	pod.Status.Phase = corev1.PodSucceeded
	c := newPodControllerForTest(t, pod)
	handler := &fakePodHandler{netName: "net-a", expect: map[string]bool{"ns/pod": false}}

	if err := c.reconcileForTest(handler, "ns/pod"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if handler.deleteCalls != 1 {
		t.Fatalf("expected first completed reconcile to delete, got %d", handler.deleteCalls)
	}

	if err := c.reconcileForTest(handler, "ns/pod"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if handler.deleteCalls != 1 {
		t.Fatalf("expected repeated completed reconcile to be ignored, got %d deletes", handler.deleteCalls)
	}
	if uid := c.terminalPodUID["ns/pod"][handler.netName]; uid != pod.UID {
		t.Fatalf("expected completed pod UID to remain while the pod exists, got %q", uid)
	}

	c.podLister = newPodLister(t)
	c.rememberDeletedPod(pod)
	if err := c.reconcileForTest(handler, "ns/pod"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if handler.deleteCalls != 1 {
		t.Fatalf("expected delete event for completed pod to be ignored, got %d deletes", handler.deleteCalls)
	}
	if len(c.terminalPodUID) != 0 {
		t.Fatalf("expected deleted pod's terminal record to be removed, got %v", c.terminalPodUID)
	}

	recreatedPod := newPod("ns", "pod", "new")
	c.podLister = newPodLister(t, recreatedPod)
	handler.expect["ns/pod"] = true
	if err := c.reconcileForTest(handler, "ns/pod"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if handler.reconcileCalls != 1 {
		t.Fatalf("expected same-name recreate to reconcile, got %d", handler.reconcileCalls)
	}
}

func TestPodNeedsUpdateRefreshesLastSeenForSameUID(t *testing.T) {
	oldPod := newPod("ns", "pod", "uid")
	oldPod.Status.Phase = corev1.PodRunning
	latestPod := oldPod.DeepCopy()
	latestPod.Status.Phase = corev1.PodSucceeded
	c := newPodControllerForTest(t, latestPod)
	handler := &fakePodHandler{netName: "net-a"}
	c.markApplied(handler.netName, "ns/pod", oldPod, "old-state")

	if !c.podNeedsUpdate(oldPod, latestPod) {
		t.Fatal("expected podNeedsUpdate to be true")
	}

	deletePod, state := c.teardownPod(handler.netName, "ns/pod")
	if deletePod == nil || deletePod.Status.Phase != corev1.PodSucceeded {
		t.Fatalf("expected teardown to use latest informer pod, got %#v", deletePod)
	}
	if state != "old-state" {
		t.Fatalf("expected applied state to survive refresh, got %#v", state)
	}
}

func TestPodNeedsUpdateDoesNotRefreshLastSeenForDifferentUID(t *testing.T) {
	oldPod := newPod("ns", "pod", "old")
	replacementPod := newPod("ns", "pod", "new")
	c := newPodControllerForTest(t, replacementPod)
	handler := &fakePodHandler{netName: "net-a"}
	c.markApplied(handler.netName, "ns/pod", oldPod, "old-state")

	if !c.podNeedsUpdate(oldPod, replacementPod) {
		t.Fatal("expected podNeedsUpdate to be true")
	}

	deletePod, _ := c.teardownPod(handler.netName, "ns/pod")
	if deletePod == nil || deletePod.UID != oldPod.UID {
		t.Fatalf("expected teardown to keep the applied pod for a different UID, got %#v", deletePod)
	}
}

func TestPodDeletedRefreshesLastSeenForSameUID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		appliedPod := newPod("ns", "pod", "uid")
		appliedPod.Status.Phase = corev1.PodRunning
		deletedPod := appliedPod.DeepCopy()
		deletedPod.Status.Phase = corev1.PodSucceeded
		c, wf, client := newPodControllerWithWatchFactory(t, appliedPod)
		podWatch := watch.NewRaceFreeFake()
		client.PrependWatchReactor("pods", func(k8stesting.Action) (bool, watch.Interface, error) {
			return true, podWatch, nil
		})
		if err := wf.Start(); err != nil {
			t.Fatalf("start watch factory: %v", err)
		}
		if err := c.Start(); err != nil {
			t.Fatalf("start controller: %v", err)
		}
		synctest.Wait()
		handler := &fakePodHandler{
			netName: "net-a", expect: map[string]bool{"ns/pod": true},
			state: map[string]interface{}{"ns/pod": "old-state"},
		}
		registration, err := c.RegisterNetworkController(context.Background(), handler)
		if err != nil {
			t.Fatalf("register network: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := registration.Wait(ctx); err != nil {
			t.Fatalf("wait for initial pod reconciliation: %v", err)
		}
		// Only the delete carries the terminal phase. An update callback must
		// not mask a missing OnDelete binding in the production constructor.
		podWatch.Delete(deletedPod)
		synctest.Wait()
		if handler.lastDeletePod == nil || handler.lastDeletePod.Status.Phase != corev1.PodSucceeded {
			t.Fatalf("expected teardown to use deleted pod object, got %#v", handler.lastDeletePod)
		}
		if handler.lastState != "old-state" {
			t.Fatalf("expected applied state to survive delete refresh, got %#v", handler.lastState)
		}
	})
}

func TestDelayedPodUpdateUsesCurrentListerSnapshot(t *testing.T) {
	oldPod := newPod("ns", "pod", "uid")
	oldPod.ResourceVersion = "older"
	newerPod := oldPod.DeepCopy()
	newerPod.ResourceVersion = "newer"
	replacement := newPod("ns", "pod", "replacement")
	for _, tc := range []struct {
		name     string
		observed *corev1.Pod
		listed   []*corev1.Pod
	}{
		{name: "newer version already observed", observed: newerPod, listed: []*corev1.Pod{newerPod}},
		{name: "newer version not yet observed", observed: oldPod, listed: []*corev1.Pod{newerPod}},
		{name: "pod disappeared", observed: newerPod},
		{name: "same-name replacement", observed: newerPod, listed: []*corev1.Pod{replacement}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newPodControllerForTest(t, tc.listed...)
			c.markApplied("net-a", "ns/pod", oldPod, "applied-state")
			c.markSeen("net-a", "ns/pod", tc.observed, c.nextObservationSequence())
			c.podNeedsUpdate(nil, oldPod)
			deletePod, state := c.teardownPod("net-a", "ns/pod")
			if deletePod == nil || deletePod.UID != newerPod.UID || deletePod.ResourceVersion != newerPod.ResourceVersion {
				t.Fatalf("delayed callback lost the newest observed pod: %#v", deletePod)
			}
			if state != "applied-state" {
				t.Fatalf("delayed callback changed applied state: %#v", state)
			}
		})
	}
}

func TestSuccessfulReconcileDoesNotOverwriteNewerTerminalLastSeen(t *testing.T) {
	runningPod := newPod("ns", "pod", "uid")
	runningPod.Status.Phase = corev1.PodRunning
	terminalPod := runningPod.DeepCopy()
	terminalPod.Status.Phase = corev1.PodSucceeded
	c := newPodControllerForTest(t, runningPod)
	handler := &fakePodHandler{
		netName:           "net-a",
		expect:            map[string]bool{"ns/pod": true},
		reconcileStarted:  make(chan struct{}),
		reconcileContinue: make(chan struct{}),
		state:             map[string]interface{}{"ns/pod": "applied-state"},
	}

	release := sync.OnceFunc(func() { close(handler.reconcileContinue) })
	defer release()
	reconcileErr := make(chan error, 1)
	go func() {
		reconcileErr <- c.reconcileForTest(handler, "ns/pod")
	}()
	waitForPodHandler(t, handler.reconcileStarted, reconcileErr, "pod reconciliation")
	c.podLister = newPodLister(t, terminalPod)
	c.refreshLastSeen(terminalPod)
	release()
	if err := waitForPodResult(t, reconcileErr, "pod reconciliation"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	entry := c.entryForTest(handler.netName, "ns/pod")
	if entry == nil || entry.lastSeen == nil || entry.lastSeen.Status.Phase != corev1.PodSucceeded {
		t.Fatalf("successful reconcile overwrote newer terminal state: %#v", entry)
	}

	c.podLister = newPodLister(t)
	if err := c.reconcileForTest(handler, "ns/pod"); err != nil {
		t.Fatalf("unexpected teardown error: %v", err)
	}
	if handler.lastDeletePod == nil || handler.lastDeletePod.Status.Phase != corev1.PodSucceeded {
		t.Fatalf("expected teardown to use terminal object, got %#v", handler.lastDeletePod)
	}
	if handler.lastState != "applied-state" {
		t.Fatalf("expected teardown to retain applied state, got %#v", handler.lastState)
	}
}

func TestListerSnapshotCannotOverwriteLaterSameUIDObservationAtMarkSeen(t *testing.T) {
	appliedPod := newPod("ns", "pod", "uid")
	listedPod := appliedPod.DeepCopy()
	listedPod.Annotations = map[string]string{"observation": "listed"}
	newerPod := appliedPod.DeepCopy()
	newerPod.Annotations = map[string]string{"observation": "callback"}
	c := newPodControllerForTest(t, listedPod)
	handler := &fakePodHandler{
		netName:          "net-a",
		expect:           map[string]bool{"ns/pod": true},
		expectedStarted:  make(chan struct{}),
		expectedContinue: make(chan struct{}),
	}
	c.markApplied(handler.netName, "ns/pod", appliedPod, "old-state")

	release := sync.OnceFunc(func() { close(handler.expectedContinue) })
	defer release()
	reconcileErr := make(chan error, 1)
	go func() {
		reconcileErr <- c.reconcileForTest(handler, "ns/pod")
	}()
	waitForPodHandler(t, handler.expectedStarted, reconcileErr, "pod reconciliation")
	c.podLister = newPodLister(t, newerPod)
	c.refreshLastSeen(newerPod)
	release()
	if err := waitForPodResult(t, reconcileErr, "pod reconciliation"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	entry := c.entryForTest(handler.netName, "ns/pod")
	if entry == nil || entry.lastSeen == nil || entry.lastSeen.Annotations["observation"] != "callback" {
		t.Fatalf("markSeen overwrote the later informer observation: %#v", entry)
	}
}

func TestObservedReplacementDeleteSurvivesOldTeardown(t *testing.T) {
	for _, failCleanup := range []bool{false, true} {
		t.Run(fmt.Sprintf("old cleanup fails %t", failCleanup), func(t *testing.T) {
			g := gomega.NewWithT(t)
			old := newPod("ns", "pod", "old")
			replacement := newPod("ns", "pod", "replacement")
			c := newPodControllerForTest(t, replacement)
			c.markApplied("net-a", "ns/pod", old, "old-state")
			handler := &fakePodHandler{
				netName: "net-a", expect: map[string]bool{"ns/pod": true},
				relatedStarted: make(chan struct{}), relatedContinue: make(chan struct{}),
			}
			if failCleanup {
				handler.reconcileErr = errors.New("old cleanup failed")
			}
			release := sync.OnceFunc(func() { close(handler.relatedContinue) })
			result := make(chan error, 1)
			done := make(chan struct{})
			defer func() {
				release()
				g.Eventually(done, time.Second).Should(gomega.BeClosed(), "join replacement reconciliation")
			}()
			go func() {
				defer close(done)
				result <- c.reconcileForTest(handler, "ns/pod")
			}()
			g.Eventually(handler.relatedStarted, time.Second).Should(gomega.BeClosed(), "pause before retiring the old UID")
			deleted := replacement.DeepCopy()
			deleted.Status.Phase = corev1.PodFailed
			deleted.Annotations = map[string]string{"observation": "replacement-delete"}
			c.podLister = newPodLister(t)
			c.rememberDeletedPod(deleted)
			oldForCleanup, state := c.teardownPod(handler.netName, "ns/pod")
			g.Expect(oldForCleanup).To(gomega.Equal(old), "replacement deletion must preserve the old cleanup object")
			g.Expect(state).To(gomega.Equal("old-state"))
			release()
			g.Eventually(done, time.Second).Should(gomega.BeClosed())
			if failCleanup {
				g.Expect(waitForPodResult(t, result, "old UID cleanup")).To(gomega.MatchError("old cleanup failed"))
			} else {
				g.Expect(waitForPodResult(t, result, "old UID cleanup")).To(gomega.Succeed())
			}
			g.Expect(handler.reconcileCalls).To(gomega.BeZero(), "a replacement deleted during old-UID cleanup must not be set up")
			handler.reconcileErr = nil
			if failCleanup {
				g.Expect(c.reconcileForTest(handler, "ns/pod")).To(gomega.Succeed(), "retry old cleanup")
			}
			g.Expect(c.reconcileForTest(handler, "ns/pod")).To(gomega.Succeed(), "clean up the deleted replacement")
			g.Expect(handler.lastDeletePod).To(gomega.Equal(deleted), "use the replacement's final phase and annotations")
			g.Expect(c.entryForTest(handler.netName, "ns/pod")).To(gomega.BeNil(), "release both generations after cleanup")
		})
	}
}

func TestMissingPodWithoutAppliedStateCompletesScopedReconcile(t *testing.T) {
	g := gomega.NewWithT(t)
	c := newPodControllerForTest(t)
	handler := &fakePodHandler{netName: "net-a"}
	_, err := c.RegisterNetworkController(context.Background(), handler)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "register the network for the missing-pod check")
	defer c.Stop()
	g.Expect(c.reconcilePod(context.Background(), "ns/missing|net-a")).To(gomega.Succeed(), "NotFound must complete without retrying")
	g.Expect(handler.events).To(gomega.BeEmpty(), "no pod setup or cleanup is needed without retained state")
	g.Expect(c.entryForTest(handler.netName, "ns/missing")).To(gomega.BeNil())
}

func TestFirstPodObservationPreservesOnlyMatchingDelete(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		matchingUID, replacing bool
	}{
		{name: "first observation with matching delete", matchingUID: true},
		{name: "first observation with stale delete"},
		{name: "replacement observed after old cleanup", matchingUID: true, replacing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := newPod("ns", "pod", "uid")
			c := newPodControllerForTest(t, pod)
			if tc.replacing {
				c.markApplied("net-a", "ns/pod", newPod("ns", "pod", "old"), "old-state")
			}
			handler := &fakePodHandler{
				netName: "net-a", expect: map[string]bool{"ns/pod": true},
				expectedStarted: make(chan struct{}), expectedContinue: make(chan struct{}),
			}
			release := sync.OnceFunc(func() { close(handler.expectedContinue) })
			defer release()
			result := make(chan error, 1)
			go func() {
				result <- c.reconcileForTest(handler, "ns/pod")
			}()
			waitForPodHandler(t, handler.expectedStarted, result, "pod reconciliation")
			deleted := pod.DeepCopy()
			deleted.Status.Phase = corev1.PodFailed
			deleted.Annotations = map[string]string{"observation": "delete"}
			if !tc.matchingUID {
				deleted.UID = "stale-uid"
			}
			c.rememberDeletedPod(deleted)
			release()
			select {
			case err := <-result:
				if err != nil {
					t.Fatalf("complete initial observation for ns/pod: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("initial reconcile did not finish")
			}
			c.podLister = newPodLister(t)
			if err := c.reconcileForTest(handler, "ns/pod"); err != nil {
				t.Fatalf("clean up absent ns/pod: %v", err)
			}
			g := gomega.NewWithT(t)
			g.Expect(handler.lastDeletePod).NotTo(gomega.BeNil())
			g.Expect(handler.lastDeletePod.UID).To(gomega.Equal(pod.UID))
			if tc.matchingUID {
				g.Expect(handler.lastDeletePod.Status.Phase).To(gomega.Equal(corev1.PodFailed))
				g.Expect(handler.lastDeletePod.Annotations).To(gomega.HaveKeyWithValue("observation", "delete"))
			} else {
				g.Expect(handler.lastDeletePod.Annotations).NotTo(gomega.HaveKey("observation"))
			}
		})
	}
}

func TestFallbackSnapshotCannotOverwriteLaterSameUIDDeleteObservation(t *testing.T) {
	appliedPod := newPod("ns", "pod", "uid")
	listedPod := appliedPod.DeepCopy()
	listedPod.Status.Phase = corev1.PodFailed
	listedPod.Annotations = map[string]string{"observation": "listed"}
	newerDeletePod := appliedPod.DeepCopy()
	newerDeletePod.Status.Phase = corev1.PodSucceeded
	newerDeletePod.Annotations = map[string]string{"observation": "callback"}
	c := newPodControllerForTest(t, listedPod)
	handler := &fakePodHandler{
		netName:          "net-a",
		expect:           map[string]bool{"ns/pod": false},
		expectedStarted:  make(chan struct{}),
		expectedContinue: make(chan struct{}),
	}
	c.markApplied(handler.netName, "ns/pod", appliedPod, "old-state")

	release := sync.OnceFunc(func() { close(handler.expectedContinue) })
	defer release()
	reconcileErr := make(chan error, 1)
	go func() {
		reconcileErr <- c.reconcileForTest(handler, "ns/pod")
	}()
	waitForPodHandler(t, handler.expectedStarted, reconcileErr, "pod reconciliation")
	c.rememberDeletedPod(newerDeletePod)
	release()
	if err := waitForPodResult(t, reconcileErr, "pod reconciliation"); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	if handler.lastDeletePod == nil || handler.lastDeletePod.Annotations["observation"] != "callback" {
		t.Fatalf("fallback snapshot overwrote later delete observation: %#v", handler.lastDeletePod)
	}
	if handler.lastState != "old-state" {
		t.Fatalf("expected applied state during delete, got %#v", handler.lastState)
	}
}

// TestRelatedPodLookupFailureDoesNotBlockOtherNetworks covers independent fan-out.
func TestRelatedPodLookupFailureDoesNotBlockOtherNetworks(t *testing.T) {
	pod := newPod("ns", "pod", "uid")
	pod.Annotations = map[string]string{kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation: ""}
	c := newPodControllerForTest(t, pod)
	queueRecorder := &controller.FakeController{}
	c.podController = queueRecorder
	firstErr, secondErr := errors.New("first lookup failed"), errors.New("second lookup failed")
	handlers := []*fakePodHandler{
		{netName: "failed-a", relatedErr: firstErr},
		{netName: "healthy", relatedKeys: []string{"ns/related"}},
		{netName: "failed-b", relatedErr: secondErr},
	}
	for _, handler := range handlers {
		if _, err := c.RegisterNetworkController(context.Background(), handler); err != nil {
			t.Fatalf("register network: %v", err)
		}
	}
	g := gomega.NewWithT(t)
	queueRecorder.Reconciles = nil
	g.Expect(c.reconcilePod(context.Background(), "ns/pod")).To(gomega.Succeed())
	g.Expect(queueRecorder.Reconciles).To(gomega.ConsistOf("Reconcile:ns/pod|failed-a", "Reconcile:ns/pod|failed-b",
		"Reconcile:ns/pod|healthy", "Reconcile:"+relatedPodQueuePrefix+"ns/pod"))
	queueRecorder.Reconciles = nil
	err := c.reconcilePod(context.Background(), relatedPodQueuePrefix+"ns/pod")
	g.Expect(queueRecorder.Reconciles).To(gomega.ConsistOf("Reconcile:ns/related|healthy"), "lookup retries must not replay ordinary fan-out")
	if !errors.Is(err, firstErr) || !errors.Is(err, secondErr) {
		t.Fatalf("expected both lookup errors, got %v", err)
	}
	for _, handler := range handlers {
		if handler.relatedCalls.Load() != 1 {
			t.Errorf("network %s: expected one lookup, got %d", handler.netName, handler.relatedCalls.Load())
		}
		// A failed lookup must also release its in-flight slot.
		c.DeregisterNetworkController(handler.netName)
	}
}

func TestDeregisterWaitsForInFlightRelatedPodLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pod := newPod("ns", "pod", "uid")
		c := newPodControllerForTest(t, pod)
		handler := &fakePodHandler{
			netName:         "net-a",
			relatedStarted:  make(chan struct{}),
			relatedContinue: make(chan struct{}),
		}
		if _, err := c.RegisterNetworkController(context.Background(), handler); err != nil {
			t.Fatalf("unexpected register error: %v", err)
		}

		releaseRelated := sync.OnceFunc(func() { close(handler.relatedContinue) })
		defer releaseRelated()
		relatedDone := make(chan error, 1)
		go func() {
			relatedDone <- c.reconcileRelatedPods("ns/pod")
		}()
		waitForPodHandler(t, handler.relatedStarted, relatedDone, "related-pod lookup")

		deregisterDone := make(chan struct{})
		go func() {
			c.DeregisterNetworkController(handler.netName)
			close(deregisterDone)
		}()
		// Wait until the lookup and deregistration are both blocked, rather than
		// assuming that the deregistration goroutine ran within a fixed interval.
		synctest.Wait()
		if isClosed(deregisterDone) {
			t.Fatal("deregistration returned while RelatedPodKeys was in flight")
		}

		releaseRelated()
		if err := waitForPodResult(t, relatedDone, "related pod lookup"); err != nil {
			t.Fatalf("unexpected related-pod reconcile error: %v", err)
		}
		synctest.Wait()
		if !isClosed(deregisterDone) {
			t.Fatal("deregistration did not finish after RelatedPodKeys returned")
		}
	})
}

func TestDeleteRelatedPodLookupFailureRetainsEntryAndRetries(t *testing.T) {
	pod := newPod("ns", "pod", "uid")
	c := newPodControllerForTest(t)
	handler := &fakePodHandler{
		netName:    ovntypes.DefaultNetworkName,
		relatedErr: errors.New("related lookup failed"),
	}
	c.markApplied(handler.netName, "ns/pod", pod, "old-state")
	c.podDeleted(pod)
	g := gomega.NewWithT(t)

	if err := c.reconcileForTest(handler, "ns/pod"); err == nil {
		t.Fatal("expected related-pod lookup failure")
	}
	if entry := c.entryForTest(handler.netName, "ns/pod"); entry == nil {
		t.Fatal("expected failed related-pod lookup to retain delete state")
	}
	if handler.deleteCalls != 1 {
		t.Fatalf("expected first idempotent delete, got %d", handler.deleteCalls)
	}

	g.Expect(c.durationPods).To(gomega.HaveKey("ns/pod"), "related cleanup still needs retry")
	handler.relatedErr = nil
	handler.relatedKeys = []string{"ns/related"}
	if err := c.reconcileForTest(handler, "ns/pod"); err != nil {
		t.Fatalf("unexpected retry error: %v", err)
	}
	if handler.deleteCalls != 1 {
		t.Fatalf("successful teardown must not be replayed after related lookup failure, got %d calls", handler.deleteCalls)
	}
	g.Expect(c.durationPods).NotTo(gomega.HaveKey("ns/pod"), "successful retry finishes delete timing")
	if handler.relatedCalls.Load() != 2 {
		t.Fatalf("expected related lookup to be retried, got %d calls", handler.relatedCalls.Load())
	}
	if entry := c.entryForTest(handler.netName, "ns/pod"); entry != nil {
		t.Fatalf("expected successful related lookup to clear entry, got %#v", entry)
	}
}

func TestRelatedLookupFailureDoesNotBlockSameNameReplacement(t *testing.T) {
	oldPod := newPod("ns", "pod", "old")
	replacement := newPod("ns", "pod", "new")
	c := newPodControllerForTest(t, replacement)
	lookupErr := errors.New("related lookup failed")
	handler := &fakePodHandler{
		netName: "net-a", expect: map[string]bool{"ns/pod": true}, relatedErr: lookupErr,
	}
	c.markApplied(handler.netName, "ns/pod", oldPod, "old-state")
	if err := c.reconcileForTest(handler, "ns/pod"); !errors.Is(err, lookupErr) {
		t.Fatalf("expected the related lookup to remain retryable, got %v", err)
	}
	entry := c.entryForTest(handler.netName, "ns/pod")
	if entry == nil || entry.applied == nil || entry.applied.UID != replacement.UID {
		t.Fatalf("successful old-UID cleanup did not allow replacement setup: %#v", entry)
	}
	if handler.deleteCalls != 1 || handler.reconcileCalls != 1 || len(entry.pendingRelated) != 1 {
		t.Fatalf("unexpected replacement progress: deletes=%d adds=%d entry=%#v", handler.deleteCalls, handler.reconcileCalls, entry)
	}
	handler.relatedErr = nil
	handler.relatedKeys = []string{"ns/source"}
	if err := c.reconcileForTest(handler, "ns/pod"); err != nil {
		t.Fatalf("retry related-pod lookup for ns/pod: %v", err)
	}
	if handler.deleteCalls != 1 || len(c.entryForTest(handler.netName, "ns/pod").pendingRelated) != 0 {
		t.Fatal("related lookup retry repeated cleanup or retained completed work")
	}
	queue := c.podController.(*controller.FakeController)
	gomega.NewWithT(t).Expect(queue.Reconciles).To(gomega.ContainElement("Reconcile:ns/source|net-a"))
}

func TestStopClosesInitialBarrierAndPreventsRestart(t *testing.T) {
	pod := newPod("ns", "pod", "uid")
	c := newPodControllerForTest(t, pod)
	handler := &fakePodHandler{netName: "net-a"}
	done, err := c.RegisterNetworkController(context.Background(), handler)
	if err != nil {
		t.Fatalf("unexpected register error: %v", err)
	}
	if isClosed(done.Done()) {
		t.Fatal("expected initial barrier to remain open before first attempt")
	}

	c.Stop()
	if !isClosed(done.Done()) {
		t.Fatal("expected Stop to close initial-attempt barrier")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := done.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted bootstrap reported success: %v", err)
	}
	if c.getNetwork(handler.netName) != nil {
		t.Fatal("expected Stop to remove registered network")
	}
	if err := c.Start(); err == nil {
		t.Fatal("expected Start after Stop to fail for one-shot controller")
	}
	if _, err := c.RegisterNetworkController(context.Background(), &fakePodHandler{netName: "net-b"}); err == nil {
		t.Fatal("expected registration after Stop to fail")
	}

	// Stop remains idempotent.
	c.Stop()
}

func TestCancelNetworkBootstrap(t *testing.T) {
	for _, action := range []string{"startup context", "deregister", "stop"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newPodControllerForTest(t, newPod("ns", "pod", "uid"))
				handler := &fakePodHandler{
					netName: "network", syncStarted: make(chan struct{}), syncContinue: make(chan struct{}),
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				registerErr := make(chan error, 1)
				go func() {
					_, err := c.RegisterNetworkController(ctx, handler)
					registerErr <- err
				}()
				waitForPodHandler(t, handler.syncStarted, registerErr, "network registration")
				stopped := make(chan error, 1)
				go func() {
					switch action {
					case "startup context":
						cancel()
					case "deregister":
						c.DeregisterNetworkController(handler.netName)
					case "stop":
						c.Stop()
					}
					stopped <- nil
				}()
				if err := waitForPodResult(t, stopped, action); err != nil {
					t.Fatalf("controller shutdown during %s: %v", action, err)
				}
				if err := waitForPodResult(t, registerErr, "registration"); !errors.Is(err, context.Canceled) {
					t.Fatalf("expected canceled bootstrap, got %v", err)
				}
				if c.getNetwork(handler.netName) != nil || c.entryForTest(handler.netName, "ns/pod") != nil {
					t.Fatal("canceled bootstrap retained network or pod state")
				}
			})
		})
	}
}

type waitingPodHandler struct {
	fakePodHandler
	started chan struct{}
}

func (f *waitingPodHandler) ReconcilePod(ctx context.Context, _, _ *corev1.Pod, _ interface{}) (interface{}, error) {
	close(f.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestCancelInitialAttemptsCancelsInFlightWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pod := newPod("ns", "pod", "uid")
		c := newPodControllerForTest(t, pod)
		handler := &waitingPodHandler{
			fakePodHandler: fakePodHandler{netName: "network", expect: map[string]bool{"ns/pod": true}},
			started:        make(chan struct{}),
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		registration, err := c.RegisterNetworkController(ctx, handler)
		if err != nil {
			t.Fatalf("register network: %v", err)
		}
		defer c.DeregisterNetworkController(handler.netName)
		reconcileErr := make(chan error, 1)
		go func() { reconcileErr <- c.reconcilePod(context.Background(), "ns/pod|network") }()
		waitForPodHandler(t, handler.started, reconcileErr, "pod reconciliation")
		cancel()
		if err := registration.Wait(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("initial attempt wait did not report cancellation: %v", err)
		}
		select {
		case err := <-reconcileErr:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("in-flight reconcile was not canceled: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Wait did not cancel in-flight reconciliation before deregistration")
		}
	})
}

func TestFailedTeardownStillRequeuesRelatedPods(t *testing.T) {
	pod := newPod("ns", "deleted-target", "deleted")
	c := newPodControllerForTest(t)
	cleanupErr := errors.New("route ownership unavailable")
	handler := &fakePodHandler{netName: "net-a", reconcileErr: cleanupErr, relatedKeys: []string{"ns/source"}}
	c.markApplied(handler.netName, "ns/deleted-target", pod, "applied-state")
	if err := c.reconcileForTest(handler, "ns/deleted-target"); !errors.Is(err, cleanupErr) {
		t.Fatalf("expected cleanup failure to remain retryable, got %v", err)
	}
	queue := c.podController.(*controller.FakeController)
	queue.Lock()
	queued := append([]string(nil), queue.Reconciles...)
	queue.Unlock()
	gomega.NewWithT(t).Expect(queued).To(gomega.ContainElement("Reconcile:ns/source|net-a"), "a surviving launcher must be able to repair routing before target cleanup succeeds")
	entry := c.entryForTest(handler.netName, "ns/deleted-target")
	if entry == nil || entry.state != "applied-state" {
		t.Fatalf("failed cleanup lost its retained state: %#v", entry)
	}
	handler.reconcileErr = nil
	if err := c.reconcileForTest(handler, "ns/deleted-target"); err != nil {
		t.Fatalf("retry cleanup after source recovery: %v", err)
	}
	if handler.deleteCalls != 1 || c.entryForTest(handler.netName, "ns/deleted-target") != nil {
		t.Fatal("successful cleanup did not retire the retained target")
	}
}

func TestReplacementGetsItsOwnPodWarning(t *testing.T) {
	g := gomega.NewWithT(t)
	old := newPod("ns", "pod", "old")
	replacement := newPod("ns", "pod", "new")
	c := newPodControllerForTest(t, old)
	handler := &fakePodHandler{netName: "blue", expectedErr: errors.New("invalid attachment")}
	for _, pod := range []*corev1.Pod{old, old, replacement, replacement} {
		c.podLister = newPodLister(t, pod)
		g.Expect(c.reconcileForTest(handler, "ns/pod")).To(gomega.MatchError(handler.expectedErr))
	}
	g.Expect(handler.recordedErrors).To(gomega.Equal([]string{"ErrorUpdatingResource:old:invalid attachment", "ErrorUpdatingResource:new:invalid attachment"}), "record one warning per UID")
}
