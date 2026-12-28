// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package networkmanager

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	nettypes "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	nadclientfake "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/clientset/versioned/fake"
	nadlisters "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/listers/k8s.cni.cncf.io/v1"
	"github.com/onsi/gomega"
	"github.com/onsi/gomega/format"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/allocator/id"
	ovncnitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	networkconnectv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/clusternetworkconnect/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	ovntesting "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

type startupNADLister struct {
	nadlisters.NetworkAttachmentDefinitionLister
	lists      atomic.Int32
	secondList chan struct{}
	resume     chan struct{}
}

func (l *startupNADLister) List(selector labels.Selector) ([]*nettypes.NetworkAttachmentDefinition, error) {
	nads, err := l.NetworkAttachmentDefinitionLister.List(selector)
	// Hold the second snapshot while the test checks that the worker has not started.
	if l.lists.Add(1) == 2 {
		close(l.secondList)
		<-l.resume
	}
	return nads, err
}

func TestStartupPreservesActiveDynamicNetworks(t *testing.T) {
	for _, async := range []bool{false, true} {
		t.Run(fmt.Sprintf("async=%t", async), func(t *testing.T) {
			g := gomega.NewWithT(t)
			t.Setenv("KUBE_FEATURE_WatchListClient", "false")
			g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
			t.Cleanup(func() { g.Expect(config.PrepareTestConfig()).To(gomega.Succeed()) })
			config.OVNKubernetesFeature.EnableMultiNetwork = true
			config.OVNKubernetesFeature.EnableNetworkSegmentation = true
			config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true

			nad, err := ovntesting.BuildNAD("nad", "ns", &ovncnitypes.NetConf{
				NetConf:  cnitypes.NetConf{Name: "live-network", Type: "ovn-k8s-cni-overlay"},
				Topology: types.Layer3Topology, Role: types.NetworkRolePrimary,
				Subnets: "10.200.0.0/16/24", MTU: 1400, NADName: "ns/nad",
			})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			nad.Annotations = map[string]string{types.OvnNetworkIDAnnotation: "2"}
			owned := true
			nad.OwnerReferences = []metav1.OwnerReference{{Kind: "UserDefinedNetwork", Name: "network", Controller: &owned}}
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name: "ns", Labels: map[string]string{types.RequiredUDNNamespaceLabel: ""},
			}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "ns"}, Spec: corev1.PodSpec{NodeName: "node1"}}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
			clients := util.GetOVNClientset(ns, nad, pod, node).GetClusterManagerClientset()
			wf, err := factory.NewClusterManagerWatchFactory(clients)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(wf.Start()).To(gomega.Succeed())
			t.Cleanup(wf.Shutdown)
			cm := &testControllerManager{controllers: map[string]NetworkController{}}
			cm.defaultNetwork = &testNetworkController{ReconcilableNetInfo: &util.DefaultNetInfo{}, tcm: cm}
			c, err := newController("test", "node1", cm, wf, nil, nil, nil, "node1", async)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			lister := &startupNADLister{NetworkAttachmentDefinitionLister: c.nadLister, secondList: make(chan struct{}), resume: make(chan struct{})}
			c.nadLister = lister
			var resumeOnce sync.Once

			// Keep NAD refreshes queued until startup cleanup has taken its inventory.
			gate := make(chan struct{})
			workerStarted := make(chan struct{}, 1)
			c.controller = controller.NewController(c.name, &controller.ControllerConfig[nettypes.NetworkAttachmentDefinition]{
				Informer: wf.NADInformer().Informer(), Lister: c.nadLister.List,
				ObjNeedsUpdate: c.nadNeedsUpdate, Threadiness: 1,
				RateLimiter: workqueue.DefaultTypedControllerRateLimiter[string](),
				Reconcile: func(ctx context.Context, key string) error {
					select {
					case workerStarted <- struct{}{}:
					default:
					}
					<-gate
					return c.sync(ctx, key)
				},
			})
			started := make(chan error, 1)
			startDone := make(chan struct{})
			t.Cleanup(func() {
				resumeOnce.Do(func() { close(lister.resume) })
				close(gate)
				<-startDone
				c.Stop()
			})
			go func() {
				defer close(startDone)
				started <- c.Start()
			}()
			g.Eventually(lister.secondList).Should(gomega.BeClosed())
			g.Consistently(workerStarted, 200*time.Millisecond).ShouldNot(gomega.Receive(), "NAD worker must wait for the second sync")
			resumeOnce.Do(func() { close(lister.resume) })
			g.Eventually(started).Should(gomega.Receive(gomega.Succeed()))
			g.Expect(c.podTracker.NodeHasNAD("node1", "ns/nad")).To(gomega.BeTrue())
			names := sets.New[string]()
			for _, network := range cm.valid {
				names.Insert(network.GetNetworkName())
			}
			g.Expect(names.Has("live-network")).To(gomega.BeTrue(), "cleanup must preserve networks with active pods")
		})
	}
}

func TestStartupFailureStopsControllers(t *testing.T) {
	g := gomega.NewWithT(t)
	t.Setenv("KUBE_FEATURE_WatchListClient", "false")
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	t.Cleanup(func() { g.Expect(config.PrepareTestConfig()).To(gomega.Succeed()) })
	config.OVNKubernetesFeature.EnableMultiNetwork = true

	nad, err := ovntesting.BuildNAD("nad", "ns", &ovncnitypes.NetConf{
		NetConf:  cnitypes.NetConf{Name: "network", Type: "ovn-k8s-cni-overlay"},
		Topology: types.Layer3Topology, Subnets: "10.200.0.0/16/24", MTU: 1400, NADName: "ns/nad",
	})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	nad.Annotations = map[string]string{types.OvnNetworkIDAnnotation: "2"}
	clients := util.GetOVNClientset(nad).GetClusterManagerClientset()
	wf, err := factory.NewClusterManagerWatchFactory(clients)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	t.Cleanup(wf.Shutdown)
	g.Expect(wf.Start()).To(gomega.Succeed())
	startErr := fmt.Errorf("network startup failed")
	cm := &testControllerManager{
		controllers: map[string]NetworkController{}, raiseErrorWhenStartingController: startErr,
	}
	cm.defaultNetwork = &testNetworkController{ReconcilableNetInfo: &util.DefaultNetInfo{}, tcm: cm}
	c, err := newController("test", "node1", cm, wf, nil, nil, nil, "node1", false)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	t.Cleanup(c.Stop)

	g.Expect(c.Start()).To(gomega.MatchError(gomega.ContainSubstring(startErr.Error())))
	select {
	case <-c.stopChan:
	default:
		t.Fatal("startup failure did not stop the NAD controller")
	}
}

func TestNADNeedsUpdate_NotifiesReconcilersOnNoopUpdate(t *testing.T) {
	g := gomega.NewWithT(t)

	keyCh := make(chan string, 1)
	r := controller.NewReconciler("test-nad-reconciler", &controller.ReconcilerConfig{
		RateLimiter: workqueue.DefaultTypedControllerRateLimiter[string](),
		Reconcile: func(_ context.Context, key string) error {
			keyCh <- key
			return nil
		},
		Threadiness: 1,
		MaxAttempts: controller.InfiniteAttempts,
	})
	g.Expect(controller.Start(r)).To(gomega.Succeed())
	t.Cleanup(func() { controller.Stop(r) })

	c := &nadController{name: "test-nad-controller"}
	c.RegisterNADReconciler(r)

	oldNAD := &nettypes.NetworkAttachmentDefinition{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "nad", ResourceVersion: "1"},
		Spec:       nettypes.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"0.3.1"}`},
	}
	newNAD := oldNAD.DeepCopy()
	newNAD.ResourceVersion = "2"

	needsUpdate := c.nadNeedsUpdate(oldNAD, newNAD)
	g.Expect(needsUpdate).To(gomega.BeFalse())

	g.Eventually(keyCh, time.Second).Should(gomega.Receive(gomega.Equal("ns/nad")))
}

func TestNADNeedsUpdate_DoesNotNotifyReconcilersOnRelevantUpdate(t *testing.T) {
	g := gomega.NewWithT(t)

	keyCh := make(chan string, 1)
	r := controller.NewReconciler("test-nad-reconciler", &controller.ReconcilerConfig{
		RateLimiter: workqueue.DefaultTypedControllerRateLimiter[string](),
		Reconcile: func(_ context.Context, key string) error {
			keyCh <- key
			return nil
		},
		Threadiness: 1,
		MaxAttempts: controller.InfiniteAttempts,
	})
	g.Expect(controller.Start(r)).To(gomega.Succeed())
	t.Cleanup(func() { controller.Stop(r) })

	c := &nadController{name: "test-nad-controller"}
	c.RegisterNADReconciler(r)

	oldNAD := &nettypes.NetworkAttachmentDefinition{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "nad", ResourceVersion: "1"},
		Spec:       nettypes.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"0.3.1"}`},
	}
	newNAD := oldNAD.DeepCopy()
	newNAD.ResourceVersion = "2"
	newNAD.Spec.Config = `{"cniVersion":"0.3.1","name":"changed"}`

	needsUpdate := c.nadNeedsUpdate(oldNAD, newNAD)
	g.Expect(needsUpdate).To(gomega.BeTrue())

	g.Consistently(keyCh, 200*time.Millisecond).ShouldNot(gomega.Receive())
}

func TestNADNeedsUpdate_TunnelKeysAnnotation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		oldKeys    string
		newKeys    string
		ownUpdate  bool
		resync     bool
		wantUpdate bool
	}{
		{name: "added", newKeys: "[16711684,16715779]", wantUpdate: true},
		{name: "changed", oldKeys: "[16711684,16715779]", newKeys: "[16711684,16715780]", wantUpdate: true},
		{name: "removed", oldKeys: "[16711684,16715779]", wantUpdate: true},
		{name: "unchanged", oldKeys: "[16711684,16715779]", newKeys: "[16711684,16715779]"},
		{name: "own allocation", newKeys: "[16711684,16715779]", ownUpdate: true},
		{name: "resync", oldKeys: "[16711684,16715779]", newKeys: "[16711684,16715779]", resync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &nadController{name: "test-nad-controller"}
			oldNAD := &nettypes.NetworkAttachmentDefinition{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns", Name: "nad", ResourceVersion: "1",
					Annotations: map[string]string{},
				},
			}
			if tc.oldKeys != "" {
				oldNAD.Annotations[types.OvnNetworkTunnelKeysAnnotation] = tc.oldKeys
			}
			newNAD := oldNAD.DeepCopy()
			newNAD.ResourceVersion = "2"
			if tc.newKeys == "" {
				delete(newNAD.Annotations, types.OvnNetworkTunnelKeysAnnotation)
			} else {
				newNAD.Annotations[types.OvnNetworkTunnelKeysAnnotation] = tc.newKeys
			}
			if tc.ownUpdate {
				updatedAt := metav1.NewTime(time.Unix(1, 0))
				newNAD.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: c.name, Time: &updatedAt}}
			}
			if tc.resync {
				newNAD.ResourceVersion = oldNAD.ResourceVersion
			}
			if got := c.nadNeedsUpdate(oldNAD, newNAD); got != tc.wantUpdate {
				t.Fatalf("nadNeedsUpdate() = %t, want %t", got, tc.wantUpdate)
			}
		})
	}
}

func TestSyncNAD_NotifiesReconcilers(t *testing.T) {
	g := gomega.NewWithT(t)

	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	t.Cleanup(func() {
		g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	})

	keyCh := make(chan string, 1)
	r := controller.NewReconciler("test-nad-reconciler-sync", &controller.ReconcilerConfig{
		RateLimiter: workqueue.DefaultTypedControllerRateLimiter[string](),
		Reconcile: func(_ context.Context, key string) error {
			keyCh <- key
			return nil
		},
		Threadiness: 1,
		MaxAttempts: controller.InfiniteAttempts,
	})
	g.Expect(controller.Start(r)).To(gomega.Succeed())
	t.Cleanup(func() { controller.Stop(r) })

	nc := &networkController{
		networks:           map[string]util.MutableNetInfo{},
		networkControllers: map[string]*networkControllerState{},
	}
	netIDAlloc := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(netIDAlloc.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())

	c := &nadController{
		name:               "test-nad-controller",
		networkController:  nc,
		nads:               map[string]string{},
		primaryNADs:        map[string]string{},
		networkIDAllocator: netIDAlloc,
	}
	c.RegisterNADReconciler(r)

	nadNS := "ns"
	nadName := "nad"
	nadKey := nadNS + "/" + nadName
	networkAPrimary := &ovncnitypes.NetConf{
		Topology: types.Layer2Topology,
		NetConf: cnitypes.NetConf{
			Name: "networkAPrimary",
			Type: "ovn-k8s-cni-overlay",
		},
		Subnets: "10.1.130.0/24",
		Role:    types.NetworkRolePrimary,
		MTU:     1400,
		NADName: nadKey,
	}
	nad, err := ovntesting.BuildNAD(nadName, nadNS, networkAPrimary)
	g.Expect(err).ToNot(gomega.HaveOccurred())

	// The NAD has no network ID annotation so syncNAD will not ensure the network,
	// but it should still notify all reconcilers.
	g.Expect(c.syncNAD(context.Background(), nadKey, nad)).To(gomega.Succeed())
	g.Eventually(keyCh, time.Second).Should(gomega.Receive(gomega.Equal(nadKey)))
}

// TestGetActiveNetworkForNamespaceReturnsLiveDefaultNetwork ensures that for a
// default-network (non-UDN) namespace, GetActiveNetworkForNamespace returns a netInfo
// carrying the live default network's managed state (e.g. pod-network advertisement),
// rather than a blank DefaultNetInfo. Before the fix it returned &util.DefaultNetInfo{},
// so advertisement state was lost and callers (e.g. the EgressIP teardown path) wrongly
// treated the advertised default network as not advertised.
func TestGetActiveNetworkForNamespaceReturnsLiveDefaultNetwork(t *testing.T) {
	g := gomega.NewWithT(t)

	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	t.Cleanup(func() {
		g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	})
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true

	const nodeName = "node1"

	// The live/managed default network is advertised at nodeName.
	defaultNet := util.NewMutableNetInfo(&util.DefaultNetInfo{})
	defaultNet.SetPodNetworkAdvertisedVRFs(map[string][]string{nodeName: {types.DefaultNetworkName}})

	nc := &networkController{
		networks:           map[string]util.MutableNetInfo{types.DefaultNetworkName: defaultNet},
		networkControllers: map[string]*networkControllerState{},
	}
	c := &nadController{
		name:              "test-nad-controller",
		networkController: nc,
		nads:              map[string]string{},
		primaryNADs:       map[string]string{},
		namespaceLister:   &fakeNamespaceLister{noUDNLabel: true},
	}

	netInfo, err := c.GetActiveNetworkForNamespace("default-namespace")
	g.Expect(err).ToNot(gomega.HaveOccurred())
	g.Expect(netInfo.GetNetworkName()).To(gomega.Equal(types.DefaultNetworkName))
	g.Expect(util.IsPodNetworkAdvertisedAtNode(netInfo, nodeName)).To(gomega.BeTrue(),
		"GetActiveNetworkForNamespace must return the live default network's advertisement state, not a blank DefaultNetInfo")
}

type testNetworkController struct {
	util.ReconcilableNetInfo
	tcm             *testControllerManager
	handleRefChange func(node string, active bool)
}

type testNetworkRefReconciler struct {
	updates chan struct {
		node        string
		networkName string
	}
}

func (tr *testNetworkRefReconciler) Reconcile(node, networkName string) {
	if tr == nil || tr.updates == nil {
		return
	}
	tr.updates <- struct {
		node        string
		networkName string
	}{
		node:        node,
		networkName: networkName,
	}
}

func (tnc *testNetworkController) Start(context.Context) error {
	tnc.tcm.Lock()
	delay := tnc.tcm.startDelay
	beforeStart := tnc.tcm.beforeStart
	tnc.tcm.Unlock()
	if beforeStart != nil {
		beforeStart()
	}
	if delay > 0 {
		// Simulate a slow UDN Start so async syncAll can return before Start finishes.
		time.Sleep(delay)
	}
	tnc.tcm.Lock()
	defer tnc.tcm.Unlock()
	fmt.Printf("starting network: %s\n", testNetworkKey(tnc))
	tnc.tcm.started = append(tnc.tcm.started, testNetworkKey(tnc))
	if tnc.tcm.raiseErrorWhenStartingController != nil {
		return tnc.tcm.raiseErrorWhenStartingController
	}
	return nil
}

func (tnc *testNetworkController) Stop() {
	tnc.tcm.Lock()
	defer tnc.tcm.Unlock()
	fmt.Printf("stopping network: %s\n", testNetworkKey(tnc))
	tnc.tcm.stopped = append(tnc.tcm.stopped, testNetworkKey(tnc))
}

func (tnc *testNetworkController) Cleanup(context.Context) error {
	tnc.tcm.Lock()
	defer tnc.tcm.Unlock()
	fmt.Printf("cleaning up network: %s\n", testNetworkKey(tnc))
	tnc.tcm.cleaned = append(tnc.tcm.cleaned, testNetworkKey(tnc))
	return tnc.tcm.raiseErrorWhenCleaningController
}

func (tnc *testNetworkController) Reconcile(_ context.Context, netInfo util.NetInfo) error {
	return util.ReconcileNetInfo(tnc.ReconcilableNetInfo, netInfo)
}

func (tnc *testNetworkController) HandleNetworkRefChange(_ context.Context, node string, active bool) {
	if tnc.handleRefChange != nil {
		tnc.handleRefChange(node, active)
	}
}

// GomegaString is used to avoid printing embedded mutexes which can cause a
// race
func (tnc *testNetworkController) GomegaString() string {
	return format.Object(tnc.GetNetworkName(), 1)
}

func TestSyncNAD_ForceDeleteKeepsCacheForExistingNAD(t *testing.T) {
	g := gomega.NewWithT(t)

	key := "ns/nad"
	ns := "ns"
	nad := &nettypes.NetworkAttachmentDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nad",
			Namespace: ns,
		},
	}

	netIDAlloc := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(netIDAlloc.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())

	c := &nadController{
		name:               "test-nad-controller",
		nads:               map[string]string{key: "netA"},
		primaryNADs:        map[string]string{ns: key},
		markedForRemoval:   map[string]time.Time{key: time.Now().Add(-time.Minute)},
		networkIDAllocator: netIDAlloc,
		networkController: &networkController{
			networks:           map[string]util.MutableNetInfo{},
			networkControllers: map[string]*networkControllerState{},
		},
	}

	g.Expect(c.syncNAD(context.Background(), key, nad)).To(gomega.Succeed())
	g.Expect(c.nads).To(gomega.HaveKeyWithValue(key, "netA"))
	g.Expect(c.primaryNADs).To(gomega.HaveKeyWithValue(ns, key))
	g.Expect(c.markedForRemoval).ToNot(gomega.HaveKey(key))
}

func TestSyncNAD_ForceDeleteRemovesCacheOnActualDelete(t *testing.T) {
	g := gomega.NewWithT(t)

	key := "ns/nad"
	ns := "ns"

	netIDAlloc := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(netIDAlloc.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())

	c := &nadController{
		name:               "test-nad-controller",
		nads:               map[string]string{key: "netA"},
		primaryNADs:        map[string]string{ns: key},
		markedForRemoval:   map[string]time.Time{key: time.Now().Add(-time.Minute)},
		networkIDAllocator: netIDAlloc,
		networkController: &networkController{
			networks:           map[string]util.MutableNetInfo{},
			networkControllers: map[string]*networkControllerState{},
		},
	}

	g.Expect(c.syncNAD(context.Background(), key, nil)).To(gomega.Succeed())
	g.Expect(c.nads).ToNot(gomega.HaveKey(key))
	g.Expect(c.primaryNADs).ToNot(gomega.HaveKey(ns))
	g.Expect(c.markedForRemoval).ToNot(gomega.HaveKey(key))
}

func ptrTo[T any](v T) *T { return &v }

func testNetworkKey(nInfo util.NetInfo) string {
	return nInfo.GetNetworkName() + " " + nInfo.TopologyType()
}

func networkFromTestNetworkKey(key string) string {
	return key[:strings.LastIndex(key, " ")]
}

type fakeNADNamespaceLister struct {
	nads map[string]*nettypes.NetworkAttachmentDefinition
}

func (f *fakeNADNamespaceLister) List(_ labels.Selector) ([]*nettypes.NetworkAttachmentDefinition, error) {
	result := []*nettypes.NetworkAttachmentDefinition{}
	for _, nad := range f.nads {
		result = append(result, nad)
	}
	return result, nil
}

func (f *fakeNADNamespaceLister) Get(name string) (*nettypes.NetworkAttachmentDefinition, error) {
	if nad, ok := f.nads[name]; ok {
		return nad, nil
	}
	return nil, apierrors.NewNotFound(nettypes.Resource("networkattachmentdefinition"), name)
}

type fakeNADLister struct {
	nads    map[string]*nettypes.NetworkAttachmentDefinition
	nadList []*nettypes.NetworkAttachmentDefinition
}

func (f *fakeNADLister) List(_ labels.Selector) ([]*nettypes.NetworkAttachmentDefinition, error) {
	if f.nadList != nil {
		return f.nadList, nil
	}
	result := []*nettypes.NetworkAttachmentDefinition{}
	for _, nad := range f.nads {
		result = append(result, nad)
	}
	return result, nil
}

func (f *fakeNADLister) NetworkAttachmentDefinitions(_ string) nadlisters.NetworkAttachmentDefinitionNamespaceLister {
	return &fakeNADNamespaceLister{nads: f.nads}
}

type fakeCNCLister struct {
	cncs map[string]*networkconnectv1.ClusterNetworkConnect
}

func (f *fakeCNCLister) List(_ labels.Selector) ([]*networkconnectv1.ClusterNetworkConnect, error) {
	result := []*networkconnectv1.ClusterNetworkConnect{}
	for _, cnc := range f.cncs {
		result = append(result, cnc)
	}
	return result, nil
}

func (f *fakeCNCLister) Get(name string) (*networkconnectv1.ClusterNetworkConnect, error) {
	if cnc, ok := f.cncs[name]; ok {
		return cnc, nil
	}
	return nil, apierrors.NewNotFound(networkconnectv1.Resource("clusternetworkconnect"), name)
}

type testControllerManager struct {
	sync.Mutex

	defaultNetwork *testNetworkController
	controllers    map[string]NetworkController

	started []string
	stopped []string
	cleaned []string

	raiseErrorWhenCreatingController error
	raiseErrorWhenStartingController error
	raiseErrorWhenCleaningController error
	// startDelay is applied inside testNetworkController.Start for async start tests.
	startDelay  time.Duration
	beforeStart func()

	valid []util.NetInfo
}

func (tcm *testControllerManager) NewNetworkController(netInfo util.NetInfo) (NetworkController, error) {
	tcm.Lock()
	defer tcm.Unlock()
	if tcm.raiseErrorWhenCreatingController != nil {
		return nil, tcm.raiseErrorWhenCreatingController
	}
	t := &testNetworkController{
		ReconcilableNetInfo: util.NewReconcilableNetInfo(netInfo),
		tcm:                 tcm,
	}
	tcm.controllers[testNetworkKey(netInfo)] = t
	return t, nil
}

func (tcm *testControllerManager) CleanupStaleNetworks(validNetworks ...util.NetInfo) error {
	tcm.valid = validNetworks
	return nil
}

func (tcm *testControllerManager) GetDefaultNetworkController() ReconcilableNetworkController {
	return tcm.defaultNetwork
}

func (tcm *testControllerManager) Reconcile(string, util.NetInfo, util.NetInfo) error {
	return nil
}

func (tcm *testControllerManager) Filter(*nettypes.NetworkAttachmentDefinition) (bool, error) {
	return false, nil
}

type fakeNamespaceLister struct {
	// noUDNLabel, when true, returns namespaces WITHOUT the required UDN label,
	// i.e. default-network namespaces. The zero value returns UDN namespaces.
	noUDNLabel bool
}

func (f *fakeNamespaceLister) List(labels.Selector) (ret []*corev1.Namespace, err error) {
	return nil, nil
}

// Get retrieves the Namespace from the index for a given name.
// Objects returned here must be treated as read-only.
func (f *fakeNamespaceLister) Get(name string) (*corev1.Namespace, error) {
	nsLabels := map[string]string{types.RequiredUDNNamespaceLabel: ""}
	if f.noUDNLabel {
		nsLabels = nil
	}
	return &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: nsLabels,
		},
	}, nil
}

func TestNADController(t *testing.T) {
	t.Run("filter respects node trackers", func(t *testing.T) {
		if err := config.PrepareTestConfig(); err != nil {
			t.Fatalf("prepare test config: %v", err)
		}
		config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
		config.OVNKubernetesFeature.EnableNetworkSegmentation = true
		config.OVNKubernetesFeature.EnableMultiNetwork = true

		pt := &PodTrackerController{
			nodeNADToPodCache: map[string]map[string]map[string]struct{}{},
		}
		pt.nodeNADToPodCache["node1"] = map[string]map[string]struct{}{
			"ns1/nad1": {"pod": {}},
		}

		cm := &nadController{
			filterNADsOnNode: "node1",
			podTracker:       pt,
			nads: map[string]string{
				"ns1/nad1": "network1",
				"ns2/nad2": "network2",
			},
			nadsByNetwork: map[string]sets.Set[string]{
				"network1": sets.New[string]("ns1/nad1"),
				"network2": sets.New[string]("ns2/nad2"),
			},
			dynamicFilterNADs: map[string]bool{
				"ns1/nad1": true,
				"ns2/nad2": true,
			},
			cncConnectedNetworks: map[string]sets.Set[string]{},
		}

		tests := []struct {
			name     string
			nad      *nettypes.NetworkAttachmentDefinition
			expected bool
		}{
			{
				name: "no ownerRef",
				nad: &nettypes.NetworkAttachmentDefinition{
					ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "nad1"},
				},
				expected: false,
			},
			{
				name: "unrelated ownerRef",
				nad: &nettypes.NetworkAttachmentDefinition{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "ns1", Name: "nad1",
						OwnerReferences: []metav1.OwnerReference{{
							Kind:       "Deployment",
							Controller: ptrTo(true),
						}},
					},
				},
				expected: false,
			},
			{
				name: "UDN ownerRef but unused on node -> filtered",
				nad: &nettypes.NetworkAttachmentDefinition{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "ns2", Name: "nad2",
						OwnerReferences: []metav1.OwnerReference{{
							Kind:       "UserDefinedNetwork",
							Controller: ptrTo(true),
						}},
					},
				},
				expected: true,
			},
			{
				name: "UDN ownerRef and used on node -> not filtered",
				nad: &nettypes.NetworkAttachmentDefinition{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "ns1", Name: "nad1",
						OwnerReferences: []metav1.OwnerReference{{
							Kind:       "UserDefinedNetwork",
							Controller: ptrTo(true),
						}},
					},
				},
				expected: false,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := cm.filter(tt.nad)
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if got != tt.expected {
					t.Fatalf("expected filter=%v got %v", tt.expected, got)
				}
			})
		}
	})

	networkAPrimary := &ovncnitypes.NetConf{
		Topology: types.Layer2Topology,
		NetConf: cnitypes.NetConf{
			Name: "networkAPrimary",
			Type: "ovn-k8s-cni-overlay",
		},
		Subnets:       "10.1.130.0/24",
		TransitSubnet: config.ClusterManager.V4TransitSubnet,
		Role:          types.NetworkRolePrimary,
		MTU:           1400,
	}
	networkAIncompatible := &ovncnitypes.NetConf{
		Topology: types.LocalnetTopology,
		NetConf: cnitypes.NetConf{
			Name: "networkAPrimary",
			Type: "ovn-k8s-cni-overlay",
		},
		MTU: 1400,
	}
	networkASecondary := &ovncnitypes.NetConf{
		Topology: types.Layer2Topology,
		NetConf: cnitypes.NetConf{
			Name: "networkAPrimary",
			Type: "ovn-k8s-cni-overlay",
		},
		Subnets: "10.1.130.0/24",
		Role:    types.NetworkRoleSecondary,
		MTU:     1400,
	}

	networkBSecondary := &ovncnitypes.NetConf{
		Topology: types.LocalnetTopology,
		NetConf: cnitypes.NetConf{
			Name: "networkBSecondary",
			Type: "ovn-k8s-cni-overlay",
		},
		MTU: 1400,
	}

	networkDefault := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: types.DefaultNetworkName,
			Type: "ovn-k8s-cni-overlay",
		},
		MTU: 1400,
	}

	type args struct {
		nad     string
		network *ovncnitypes.NetConf
		wantErr bool
	}
	type expected struct {
		network *ovncnitypes.NetConf
		nads    []string
	}
	tests := []struct {
		name     string
		args     []args
		expected []expected
	}{
		{
			name: "NAD on default network is tracked with default controller",
			args: []args{
				{
					nad:     "test/nad_1",
					network: networkDefault,
				},
			},
			expected: []expected{
				{
					network: networkDefault,
					nads:    []string{"test/nad_1"},
				},
			},
		},
		{
			name: "NAD added",
			args: []args{
				{
					nad:     "test/nad_1",
					network: networkAPrimary,
				},
			},
			expected: []expected{
				{
					network: networkAPrimary,
					nads:    []string{"test/nad_1"},
				},
			},
		},
		{
			name: "NAD added then deleted",
			args: []args{
				{
					nad:     "test/nad_1",
					network: networkAPrimary,
				},
				{
					nad: "test/nad_1",
				},
			},
		},
		{
			name: "two NADs added",
			args: []args{
				{
					nad:     "test/nad_1",
					network: networkASecondary,
				},
				{
					nad:     "test/nad_2",
					network: networkASecondary,
				},
			},
			expected: []expected{
				{
					network: networkASecondary,
					nads:    []string{"test/nad_1", "test/nad_2"},
				},
			},
		},
		{
			name: "Two Primary NADs added for same namespace",
			args: []args{
				{
					nad:     "test/nad_1",
					network: networkAPrimary,
				},
				{
					nad:     "test/nad_2",
					network: networkAPrimary,
					wantErr: true,
				},
			},
			expected: []expected{
				{
					network: networkAPrimary,
					nads:    []string{"test/nad_1"},
				},
			},
		},
		{
			name: "two Primary NADs added then one deleted",
			args: []args{
				{
					nad:     "test/nad_1",
					network: networkAPrimary,
				},
				{
					nad:     "test2/nad_2",
					network: networkAPrimary,
				},
				{
					nad: "test/nad_1",
				},
			},
			expected: []expected{
				{
					network: networkAPrimary,
					nads:    []string{"test2/nad_2"},
				},
			},
		},
		{
			name: "two NADs added then one deleted",
			args: []args{
				{
					nad:     "test/nad_1",
					network: networkASecondary,
				},
				{
					nad:     "test/nad_2",
					network: networkASecondary,
				},
				{
					nad: "test/nad_1",
				},
			},
			expected: []expected{
				{
					network: networkASecondary,
					nads:    []string{"test/nad_2"},
				},
			},
		},
		{
			name: "two NADs added then deleted",
			args: []args{
				{
					nad:     "test/nad_1",
					network: networkASecondary,
				},
				{
					nad:     "test/nad_2",
					network: networkASecondary,
				},
				{
					nad: "test/nad_2",
				},
				{
					nad: "test/nad_1",
				},
			},
		},
		{
			name: "NAD added then updated to different network",
			args: []args{
				{
					nad:     "test/nad_1",
					network: networkAPrimary,
				},
				{
					nad:     "test/nad_1",
					network: networkBSecondary,
				},
			},
			expected: []expected{
				{
					network: networkBSecondary,
					nads:    []string{"test/nad_1"},
				},
			},
		},
		{
			name: "two NADs added then one updated to different network",
			args: []args{
				{
					nad:     "test/nad_1",
					network: networkASecondary,
				},
				{
					nad:     "test/nad_2",
					network: networkASecondary,
				},
				{
					nad:     "test/nad_1",
					network: networkBSecondary,
				},
			},
			expected: []expected{
				{
					network: networkASecondary,
					nads:    []string{"test/nad_2"},
				},
				{
					network: networkBSecondary,
					nads:    []string{"test/nad_1"},
				},
			},
		},
		{
			name: "two NADs added then one updated to same network",
			args: []args{
				{
					nad:     "test/nad_1",
					network: networkAPrimary,
				},
				{
					nad:     "test/nad_2",
					network: networkBSecondary,
				},
				{
					nad:     "test/nad_1",
					network: networkBSecondary,
				},
			},
			expected: []expected{
				{
					network: networkBSecondary,
					nads:    []string{"test/nad_1", "test/nad_2"},
				},
			},
		},
		{
			name: "NAD added then incompatible NAD added",
			args: []args{
				{
					nad:     "test/nad_1",
					network: networkAPrimary,
				},
				{
					nad:     "test/nad_2",
					network: networkAIncompatible,
					wantErr: true,
				},
			},
			expected: []expected{
				{
					network: networkAPrimary,
					nads:    []string{"test/nad_1"},
				},
			},
		},
		{
			name: "NAD added then updated to incompatible network",
			args: []args{
				{
					nad:     "test/nad_1",
					network: networkAPrimary,
				},
				{
					nad:     "test/nad_1",
					network: networkAIncompatible,
				},
			},
			expected: []expected{
				{
					network: networkAIncompatible,
					nads:    []string{"test/nad_1"},
				},
			},
		},
		{
			name: "two NADs added then one updated to incompatible network",
			args: []args{
				{
					nad:     "test/nad_1",
					network: networkASecondary,
				},
				{
					nad:     "test/nad_2",
					network: networkASecondary,
				},
				{
					nad:     "test/nad_1",
					network: networkAIncompatible,
					wantErr: true,
				},
			},
			expected: []expected{
				{
					network: networkASecondary,
					nads:    []string{"test/nad_2"},
				},
			},
		},
		{
			name: "non ovn-k NAD added",
			args: []args{
				{
					nad: "test/nad_1",
					network: &ovncnitypes.NetConf{
						NetConf: cnitypes.NetConf{
							Name: "test",
							Type: "sriov",
						},
					},
					wantErr: false,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			err := config.PrepareTestConfig()
			g.Expect(err).ToNot(gomega.HaveOccurred())
			config.OVNKubernetesFeature.EnableNetworkSegmentation = true
			config.OVNKubernetesFeature.EnableMultiNetwork = true
			tcm := &testControllerManager{
				controllers: map[string]NetworkController{},
				defaultNetwork: &testNetworkController{
					ReconcilableNetInfo: &util.DefaultNetInfo{},
				},
			}
			fakeClient := util.GetOVNClientset().GetClusterManagerClientset()
			wf, err := factory.NewClusterManagerWatchFactory(fakeClient)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			nadController := &nadController{
				nads:                map[string]string{},
				primaryNADs:         map[string]string{},
				networkController:   newNetworkController("", "", tcm, nil, false),
				networkIDAllocator:  id.NewIDAllocator("NetworkIDs", MaxNetworks),
				tunnelKeysAllocator: id.NewTunnelKeyAllocator("TunnelKeys"),
				nadClient:           fakeClient.NetworkAttchDefClient,
				nodeLister:          wf.NodeCoreInformer().Lister(),
				namespaceLister:     &fakeNamespaceLister{},
			}
			err = nadController.networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			netController := nadController.networkController

			// Drive reconciliation only for networks touched by the NAD operation
			// to avoid assertions against transient async queue states.
			syncTouchedNetworks := func(nadKey, prevNetwork string) {
				networkNames := sets.New[string]()
				if prevNetwork != "" {
					networkNames.Insert(prevNetwork)
				}
				if currNetwork := nadController.nads[nadKey]; currNetwork != "" {
					networkNames.Insert(currNetwork)
				}
				for _, network := range networkNames.UnsortedList() {
					g.Expect(netController.syncNetwork(context.Background(), network)).To(gomega.Succeed())
				}
			}

			for _, args := range tt.args {
				namespace, name, err := cache.SplitMetaNamespaceKey(args.nad)
				g.Expect(err).ToNot(gomega.HaveOccurred())

				var nad *nettypes.NetworkAttachmentDefinition
				if args.network != nil {
					args.network.NADName = args.nad
					nad, err = ovntesting.BuildNAD(name, namespace, args.network)
					g.Expect(err).ToNot(gomega.HaveOccurred())
					_, err = fakeClient.NetworkAttchDefClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(namespace).Create(context.Background(), nad, metav1.CreateOptions{})
					g.Expect(err).To(gomega.Or(gomega.Not(gomega.HaveOccurred()), gomega.MatchError(apierrors.IsAlreadyExists, "AlreadyExists")))
				}

				prevNetwork := nadController.nads[args.nad]
				err = nadController.syncNAD(context.Background(), args.nad, nad)
				if args.wantErr {
					g.Expect(err).To(gomega.HaveOccurred())
				} else {
					g.Expect(err).NotTo(gomega.HaveOccurred())
				}
				syncTouchedNetworks(args.nad, prevNetwork)
			}

			meetsExpectations := func(g gomega.Gomega) {
				// test that the manager has all the desired networks
				g.Expect(netController.getAllNetworks()).To(gomega.HaveLen(len(tt.expected)))

				var expectRunning []string
				for _, expected := range tt.expected {
					netInfo, err := util.NewNetInfo(expected.network)
					g.Expect(err).ToNot(gomega.HaveOccurred())

					name := netInfo.GetNetworkName()
					testNetworkKey := testNetworkKey(netInfo)
					func() {
						netController.Lock()
						defer netController.Unlock()
						tcm.Lock()
						defer tcm.Unlock()

						// test that the desired networks have the expected
						// config and NADs, including the default network which
						// could have had NAD/Advertisement changes as well
						g.Expect(netController.networks).To(gomega.HaveKey(name))
						g.Expect(util.AreNetworksCompatible(netController.networks[name], netInfo)).To(gomega.BeTrue(),
							fmt.Sprintf("matching network config for network %s", name))
						nadKeys := nadController.GetNADKeysForNetwork(name)
						g.Expect(nadKeys).To(gomega.ConsistOf(expected.nads),
							fmt.Sprintf("matching NADs for network %s", name))
						networkID := nadController.networkIDAllocator.GetID(name)
						g.Expect(networkID).NotTo(gomega.Equal(types.InvalidID))
						g.Expect(netController.networks[name].GetNetworkID()).To(gomega.Equal(networkID))
						if netInfo.TopologyType() == types.Layer2Topology && netInfo.IsPrimaryNetwork() {
							tunnelKeys := netController.networks[name].GetTunnelKeys()
							g.Expect(tunnelKeys).To(gomega.HaveLen(2))
							g.Expect(tunnelKeys[0]).To(gomega.Equal(16711683 + networkID))
							// Another owner cannot reserve the dynamic key, while the network
							// can reserve its existing keys again without changing them.
							g.Expect(nadController.tunnelKeysAllocator.ReserveKeys("test/"+name, tunnelKeys[1:])).NotTo(gomega.Succeed())
							g.Expect(nadController.tunnelKeysAllocator.ReserveKeys(id.NetworkTunnelKeyOwner(name), tunnelKeys)).To(gomega.Succeed())
						}
						// test that the actual controllers have the expected config and NADs
						if !netInfo.IsDefault() {
							g.Expect(tcm.controllers).To(gomega.HaveKey(testNetworkKey))
							g.Expect(util.AreNetworksCompatible(tcm.controllers[testNetworkKey], netInfo)).To(gomega.BeTrue(),
								fmt.Sprintf("matching network config for network %s", name))
							g.Expect(tcm.controllers[testNetworkKey].GetNetworkID()).To(gomega.Equal(networkID))
							expectRunning = append(expectRunning, testNetworkKey)
						}
					}()
					if netInfo.IsPrimaryNetwork() && !netInfo.IsDefault() {
						key := expected.nads[0]
						namespace, _, err := cache.SplitMetaNamespaceKey(key)
						g.Expect(err).ToNot(gomega.HaveOccurred())
						netInfoFound, err := nadController.GetActiveNetworkForNamespace(namespace)
						g.Expect(err).ToNot(gomega.HaveOccurred())
						g.Expect(util.AreNetworksCompatible(netInfoFound, netInfo)).To(gomega.BeTrue())
						nadKeys := nadController.GetNADKeysForNetwork(netInfoFound.GetNetworkName())
						g.Expect(nadKeys).To(gomega.ConsistOf(expected.nads))
					}
				}
				tcm.Lock()
				defer tcm.Unlock()
				expectStopped := sets.New(tcm.started...).Difference(sets.New(expectRunning...)).UnsortedList()
				// test that the controllers are started, stopped and cleaned up as expected
				g.Expect(tcm.started).To(gomega.ContainElements(expectRunning), "started network controllers")
				g.Expect(tcm.stopped).To(gomega.ConsistOf(expectStopped), "stopped network controllers")
				g.Expect(tcm.cleaned).To(gomega.ConsistOf(expectStopped), "cleaned up network controllers")

				// if we reallocate all stopped networks, they should get a higher id than base if the previous id was released
				base, err := nadController.networkIDAllocator.AllocateID("test")
				g.Expect(err).ToNot(gomega.HaveOccurred())
				for _, stopped := range expectStopped {
					network := networkFromTestNetworkKey(stopped)
					if nadController.GetNetwork(network) != nil {
						// this network is still running under different config
						continue
					}
					id, err := nadController.networkIDAllocator.AllocateID(network)
					g.Expect(err).ToNot(gomega.HaveOccurred())
					g.Expect(id).To(gomega.BeNumerically(">", base), "unexpected network ID for network %s", network)
				}
			}

			meetsExpectations(g)
		})
	}
}

func TestNetworkGracePeriodCleanup(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	// Enable segmentation and grace period
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	config.OVNKubernetesFeature.UDNDeletionGracePeriod = 2 * time.Second // short grace period for test
	tcm := &testControllerManager{
		controllers: map[string]NetworkController{},
		defaultNetwork: &testNetworkController{
			ReconcilableNetInfo: &util.DefaultNetInfo{},
		},
	}
	fakeClient := util.GetOVNClientset().GetClusterManagerClientset()
	fakeCtrl := &controller.FakeController{}
	nadKey := util.GetNADName("test", "nad1")
	stopCh := make(chan struct{})
	defer close(stopCh)
	nadController := &nadController{
		nads:                map[string]string{},
		primaryNADs:         map[string]string{},
		networkController:   newNetworkController("", "", tcm, nil, false),
		networkIDAllocator:  id.NewIDAllocator("NetworkIDs", MaxNetworks),
		tunnelKeysAllocator: id.NewTunnelKeyAllocator("TunnelKeys"),
		nadClient:           fakeClient.NetworkAttchDefClient,
		namespaceLister:     &fakeNamespaceLister{},
		markedForRemoval:    map[string]time.Time{},
		controller:          fakeCtrl,
		filterNADsOnNode:    "node1",
		stopChan:            stopCh,
		podTracker: &PodTrackerController{
			nodeNADToPodCache: map[string]map[string]map[string]struct{}{
				"node1": {
					nadKey: {"test/pod-a": {}},
				},
			},
		},
	}
	g.Expect(nadController.networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())
	g.Expect(nadController.networkController.Start()).To(gomega.Succeed())
	defer nadController.networkController.Stop()
	// --- Step 1: Add a NAD ---
	netConf := &ovncnitypes.NetConf{
		Topology: types.Layer2Topology,
		NetConf: cnitypes.NetConf{
			Name: "networkAPrimary",
			Type: "ovn-k8s-cni-overlay",
		},
		Subnets: "10.1.130.0/24",
		Role:    types.NetworkRolePrimary,
		MTU:     1400,
	}
	netConf.NADName = nadKey
	nad, err := buildNADWithAnnotations("nad1", "test", netConf, map[string]string{
		types.OvnNetworkIDAnnotation: "1",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nad.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn-a",
		Controller: ptrTo(true),
	}}
	// Create the NAD in the fake client so syncNAD can find it
	_, err = fakeClient.NetworkAttchDefClient.
		K8sCniCncfIoV1().
		NetworkAttachmentDefinitions(nad.Namespace).
		Create(context.Background(), nad, metav1.CreateOptions{})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	err = nadController.syncNAD(context.Background(), nadKey, nad)
	g.Expect(err).ToNot(gomega.HaveOccurred())
	netInfo, err := util.NewNetInfo(netConf)
	g.Expect(err).ToNot(gomega.HaveOccurred())
	// Should have been started
	g.Eventually(func() []string {
		tcm.Lock()
		defer tcm.Unlock()
		return append([]string(nil), tcm.started...)
	}).WithTimeout(1*time.Second).Should(gomega.ContainElement(testNetworkKey(netInfo)),
		"network should be started before we check grace period")
	fakeCtrl.Lock()
	numberOfReconciles := len(fakeCtrl.Reconciles)
	fakeCtrl.Unlock()
	// --- Step 2: Mark as inactive ---
	// This triggers the grace-period timer, not immediate deletion.
	nadController.podTracker.nodeNADToPodCache = map[string]map[string]map[string]struct{}{}
	err = nadController.syncNAD(context.Background(), nadKey, nad)
	g.Expect(err).ToNot(gomega.HaveOccurred())
	// --- Step 3: Verify that within the grace period, cleanup has NOT happened ---
	g.Consistently(func() []string {
		tcm.Lock()
		defer tcm.Unlock()
		return append([]string(nil), tcm.cleaned...)
	}).WithTimeout(1*time.Second).Should(gomega.BeEmpty(),
		"cleanup should not happen before grace period ends")
	// --- Step 4: Verify a *second* reconcile only AFTER grace period expires ---
	g.Eventually(func() int {
		fakeCtrl.Lock()
		defer fakeCtrl.Unlock()
		return len(fakeCtrl.Reconciles)
	}).WithTimeout(5 * time.Second).Should(gomega.Equal(numberOfReconciles + 1))
}

func TestFilteredNADDeleteReleasesNetworkID(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true

	tcm := &testControllerManager{
		controllers: map[string]NetworkController{},
		defaultNetwork: &testNetworkController{
			ReconcilableNetInfo: &util.DefaultNetInfo{},
		},
	}
	nadController := &nadController{
		nads:               map[string]string{},
		primaryNADs:        map[string]string{},
		networkController:  newNetworkController("", "", tcm, nil, false),
		networkIDAllocator: id.NewIDAllocator("NetworkIDs", MaxNetworks),
		filterNADsOnNode:   "node1",
	}
	g.Expect(nadController.networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())

	nadKey := util.GetNADName("ns1", "nad1")
	netConf := &ovncnitypes.NetConf{
		Topology: types.Layer2Topology,
		NetConf: cnitypes.NetConf{
			Name: "filtered-net",
			Type: "ovn-k8s-cni-overlay",
		},
		Subnets: "10.1.130.0/24",
		Role:    types.NetworkRolePrimary,
		MTU:     1400,
		NADName: nadKey,
	}
	nad, err := buildNADWithAnnotations("nad1", "ns1", netConf, map[string]string{
		types.OvnNetworkIDAnnotation: "2",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	controller := true
	nad.OwnerReferences = []metav1.OwnerReference{
		{
			Kind:       "UserDefinedNetwork",
			Name:       "udn1",
			Controller: &controller,
		},
	}

	netInfo, err := util.NewNetInfo(netConf)
	g.Expect(err).ToNot(gomega.HaveOccurred())

	// Dynamic UDN is on and node is filtered, expect ID to be reserved anyway
	g.Expect(nadController.syncNAD(context.Background(), nadKey, nad)).To(gomega.Succeed())
	g.Expect(nadController.networkIDAllocator.GetID(netInfo.GetNetworkName())).To(gomega.Equal(2))

	// Simulate a delete on filtered network and makes sure it still releases the ID
	g.Expect(nadController.syncNAD(context.Background(), nadKey, nil)).To(gomega.Succeed())
	g.Expect(nadController.networkIDAllocator.GetID(netInfo.GetNetworkName())).To(gomega.Equal(types.InvalidID))
}

func TestFilteredAndActiveNADDeleteRetainsIDUntilNoRefs(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true

	tcm := &testControllerManager{
		controllers: map[string]NetworkController{},
		defaultNetwork: &testNetworkController{
			ReconcilableNetInfo: &util.DefaultNetInfo{},
		},
	}
	pt := &PodTrackerController{
		nodeNADToPodCache: map[string]map[string]map[string]struct{}{},
	}
	pt.nodeNADToPodCache["node1"] = map[string]map[string]struct{}{
		"ns1/nad1": {"pod": {}},
	}

	nadController := &nadController{
		nads:               map[string]string{},
		primaryNADs:        map[string]string{},
		networkController:  newNetworkController("", "", tcm, nil, false),
		networkIDAllocator: id.NewIDAllocator("NetworkIDs", MaxNetworks),
		filterNADsOnNode:   "node1",
		podTracker:         pt,
	}
	g.Expect(nadController.networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())

	nadKey1 := util.GetNADName("ns1", "nad1")
	nadKey2 := util.GetNADName("ns2", "nad2")
	netConf := &ovncnitypes.NetConf{
		Topology: types.Layer2Topology,
		NetConf: cnitypes.NetConf{
			Name: "shared-net",
			Type: "ovn-k8s-cni-overlay",
		},
		Subnets: "10.1.130.0/24",
		Role:    types.NetworkRolePrimary,
		MTU:     1400,
		NADName: nadKey1,
	}
	netConf2 := *netConf
	netConf2.NADName = nadKey2

	nad1, err := buildNADWithAnnotations("nad1", "ns1", netConf, map[string]string{
		types.OvnNetworkIDAnnotation: "2",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nad2, err := buildNADWithAnnotations("nad2", "ns2", &netConf2, map[string]string{
		types.OvnNetworkIDAnnotation: "2",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nad1.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn1",
		Controller: ptrTo(true),
	}}
	nad2.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn2",
		Controller: ptrTo(true),
	}}

	// Active NAD should render, filtered NAD should not, but both should reserve ID.
	g.Expect(nadController.syncNAD(context.Background(), nadKey1, nad1)).To(gomega.Succeed())
	g.Expect(nadController.syncNAD(context.Background(), nadKey2, nad2)).To(gomega.Succeed())
	g.Expect(nadController.networkIDAllocator.GetID(netConf.Name)).To(gomega.Equal(2))

	// Delete active NAD; filtered NAD still references the network, so ID stays reserved.
	g.Expect(nadController.syncNAD(context.Background(), nadKey1, nil)).To(gomega.Succeed())
	g.Expect(nadController.networkIDAllocator.GetID(netConf.Name)).To(gomega.Equal(2))

	// Delete filtered NAD; now no refs remain, so ID is released.
	g.Expect(nadController.syncNAD(context.Background(), nadKey2, nil)).To(gomega.Succeed())
	g.Expect(nadController.networkIDAllocator.GetID(netConf.Name)).To(gomega.Equal(types.InvalidID))
}

func TestNodeHasNetworkIgnoresDynamicFilteringForBareNADs(t *testing.T) {
	tests := []struct {
		name             string
		ownerKind        string
		expectNodeHasNet bool
	}{
		{
			name:             "bare NAD is treated as present on all nodes",
			expectNodeHasNet: true,
		},
		{
			name:             "owner managed NAD stays activity gated",
			ownerKind:        "UserDefinedNetwork",
			expectNodeHasNet: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
			config.OVNKubernetesFeature.EnableNetworkSegmentation = true
			config.OVNKubernetesFeature.EnableMultiNetwork = true
			config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true

			tcm := &testControllerManager{
				controllers: map[string]NetworkController{},
				defaultNetwork: &testNetworkController{
					ReconcilableNetInfo: &util.DefaultNetInfo{},
				},
			}
			nadController := &nadController{
				nads:               map[string]string{},
				nadsByNetwork:      map[string]sets.Set[string]{},
				dynamicFilterNADs:  map[string]bool{},
				primaryNADs:        map[string]string{},
				networkController:  newNetworkController("", "", tcm, nil, false),
				networkIDAllocator: id.NewIDAllocator("NetworkIDs", MaxNetworks),
				filterNADsOnNode:   "node1",
			}
			g.Expect(nadController.networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())

			nadKey := util.GetNADName("ns1", "nad1")
			netConf := &ovncnitypes.NetConf{
				Topology: types.Layer2Topology,
				NetConf: cnitypes.NetConf{
					Name: "test-net",
					Type: "ovn-k8s-cni-overlay",
				},
				Subnets: "10.1.130.0/24",
				Role:    types.NetworkRolePrimary,
				MTU:     1400,
				NADName: nadKey,
			}
			nad, err := buildNADWithAnnotations("nad1", "ns1", netConf, map[string]string{
				types.OvnNetworkIDAnnotation: "2",
			})
			g.Expect(err).ToNot(gomega.HaveOccurred())
			if tt.ownerKind != "" {
				nad.OwnerReferences = []metav1.OwnerReference{{
					Kind:       tt.ownerKind,
					Name:       "owner1",
					Controller: ptrTo(true),
				}}
			}

			g.Expect(nadController.syncNAD(context.Background(), nadKey, nad)).To(gomega.Succeed())
			g.Expect(nadController.NodeHasNetwork("node1", netConf.Name)).To(gomega.Equal(tt.expectNodeHasNet))
			g.Expect(nadController.NodeHasNetwork("node2", netConf.Name)).To(gomega.Equal(tt.expectNodeHasNet))
		})
	}
}

func TestDynamicDeleteDoesNotReleaseNetworkID(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true

	tcm := &testControllerManager{
		controllers: map[string]NetworkController{},
		defaultNetwork: &testNetworkController{
			ReconcilableNetInfo: &util.DefaultNetInfo{},
		},
	}
	nadController := &nadController{
		nads:               map[string]string{},
		primaryNADs:        map[string]string{},
		networkController:  newNetworkController("", "", tcm, nil, false),
		networkIDAllocator: id.NewIDAllocator("NetworkIDs", MaxNetworks),
	}
	g.Expect(nadController.networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())

	nadKey := util.GetNADName("ns1", "nad1")
	netConf := &ovncnitypes.NetConf{
		Topology: types.Layer2Topology,
		NetConf: cnitypes.NetConf{
			Name: "dyn-net",
			Type: "ovn-k8s-cni-overlay",
		},
		Subnets: "10.1.130.0/24",
		Role:    types.NetworkRolePrimary,
		MTU:     1400,
		NADName: nadKey,
	}

	nad, err := buildNADWithAnnotations("nad1", "ns1", netConf, map[string]string{
		types.OvnNetworkIDAnnotation: "2",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())

	// Initial sync reserves the ID.
	g.Expect(nadController.syncNAD(context.Background(), nadKey, nad)).To(gomega.Succeed())
	g.Expect(nadController.networkIDAllocator.GetID(netConf.Name)).To(gomega.Equal(2))

	// Simulate inactive transition via expired grace period.
	nadController.markedForRemoval = map[string]time.Time{nadKey: time.Now().Add(-time.Minute)}
	g.Expect(nadController.syncNAD(context.Background(), nadKey, nad)).To(gomega.Succeed())
	g.Expect(nadController.networkIDAllocator.GetID(netConf.Name)).To(gomega.Equal(2))
}

func TestSyncAllReservesExistingAndLegacyIDsBeforeAllocation(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	fakeClient := util.GetOVNClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "node",
			Annotations: map[string]string{util.OvnNetworkIDs: `{"legacy":"2"}`},
		},
	}).GetClusterManagerClientset()
	wf, err := factory.NewClusterManagerWatchFactory(fakeClient)
	g.Expect(err).ToNot(gomega.HaveOccurred())
	tcm := &testControllerManager{controllers: map[string]NetworkController{}}
	controller, err := NewForCluster(tcm, wf, fakeClient, nil, id.NewTunnelKeyAllocator("TunnelKeys"))
	g.Expect(err).ToNot(gomega.HaveOccurred())
	defer controller.Stop()

	nads := []*nettypes.NetworkAttachmentDefinition{}
	for _, entry := range []struct {
		name      string
		networkID string
	}{
		{name: "new-network"},
		{name: "healthy", networkID: "1"},
		{name: "legacy"},
	} {
		annotations := map[string]string{types.OvnNetworkIDAnnotation: entry.networkID}
		nad, err := buildNADWithAnnotations(entry.name, "test", &ovncnitypes.NetConf{
			NetConf:  cnitypes.NetConf{Name: entry.name, Type: "ovn-k8s-cni-overlay"},
			Topology: types.LocalnetTopology,
			MTU:      1400,
			NADName:  "test/" + entry.name,
		}, annotations)
		g.Expect(err).ToNot(gomega.HaveOccurred())
		_, err = fakeClient.NetworkAttchDefClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("test").
			Create(context.Background(), nad, metav1.CreateOptions{})
		g.Expect(err).ToNot(gomega.HaveOccurred())
		nads = append(nads, nad)
	}
	g.Expect(wf.Start()).To(gomega.Succeed())
	defer wf.Shutdown()
	c := controller.(*nadController)
	// Allocate the new network only after existing and legacy IDs are reserved.
	c.nadLister = &fakeNADLister{nadList: nads}
	g.Expect(c.syncAll()).To(gomega.Succeed())
	for name, wantID := range map[string]string{"new-network": "3", "healthy": "1", "legacy": "2"} {
		nad, err := fakeClient.NetworkAttchDefClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("test").
			Get(context.Background(), name, metav1.GetOptions{})
		g.Expect(err).ToNot(gomega.HaveOccurred())
		g.Expect(nad.Annotations[types.OvnNetworkIDAnnotation]).To(gomega.Equal(wantID), "network %s changed ID", name)
	}
}

// A network rename can temporarily leave two NADs with the same valid allocation
// annotation. Resolving that conflict must not take another network's existing ID.
func TestSyncAllNetworkRenamePreservesOtherIDs(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	client := util.GetOVNClientset().GetClusterManagerClientset()
	wf, err := factory.NewClusterManagerWatchFactory(client)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	manager, err := NewForCluster(&testControllerManager{controllers: map[string]NetworkController{}}, wf, client, nil, id.NewTunnelKeyAllocator("TunnelKeys"))
	g.Expect(err).NotTo(gomega.HaveOccurred())
	t.Cleanup(manager.Stop)
	nads := []*nettypes.NetworkAttachmentDefinition{}
	for _, entry := range []struct{ name, network, networkID, previous string }{
		{"renamed", "renamed-network", "1", "original-network"},
		{"original", "original-network", "1", "original-network"},
		{"untouched", "untouched-network", "2", "untouched-network"},
	} {
		nad, buildErr := buildNADWithAnnotations(entry.name, "test", &ovncnitypes.NetConf{
			NetConf:  cnitypes.NetConf{Name: entry.network, Type: "ovn-k8s-cni-overlay"},
			Topology: types.LocalnetTopology, MTU: 1400, NADName: "test/" + entry.name,
		}, map[string]string{types.OvnNetworkIDAnnotation: entry.networkID, types.OvnNetworkNameAnnotation: entry.previous})
		g.Expect(buildErr).NotTo(gomega.HaveOccurred())
		_, err = client.NetworkAttchDefClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("test").Create(context.Background(), nad, metav1.CreateOptions{})
		g.Expect(err).NotTo(gomega.HaveOccurred())
		nads = append(nads, nad)
	}
	g.Expect(wf.Start()).To(gomega.Succeed())
	t.Cleanup(wf.Shutdown)
	c := manager.(*nadController)
	c.nadLister = &fakeNADLister{nadList: nads}
	g.Expect(c.syncAll()).To(gomega.Succeed())
	untouched, err := client.NetworkAttchDefClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("test").Get(context.Background(), "untouched", metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(untouched.Annotations[types.OvnNetworkIDAnnotation]).To(gomega.Equal("2"))
}

func TestSyncAllReplacesDeletedPrimaryNAD(t *testing.T) {
	g := gomega.NewWithT(t)
	t.Setenv("KUBE_FEATURE_WatchListClient", "false")
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	t.Cleanup(func() { g.Expect(config.PrepareTestConfig()).To(gomega.Succeed()) })
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true

	makeNAD := func(namespace, name, network, id string) *nettypes.NetworkAttachmentDefinition {
		key := util.GetNADName(namespace, name)
		nad, err := ovntesting.BuildNAD(name, namespace, &ovncnitypes.NetConf{
			NetConf:  cnitypes.NetConf{Name: network, Type: "ovn-k8s-cni-overlay"},
			Topology: types.Layer3Topology, Role: types.NetworkRolePrimary,
			Subnets: "10.200.0.0/16/24", MTU: 1400, NADName: key,
		})
		g.Expect(err).NotTo(gomega.HaveOccurred())
		nad.Annotations = map[string]string{types.OvnNetworkIDAnnotation: id}
		return nad
	}
	old := makeNAD("ns", "old", "old-network", "2")
	replacement := makeNAD("ns", "new", "new-network", "3")
	unchanged := makeNAD("other", "nad", "other-network", "4")
	clients := util.GetOVNClientset().GetClusterManagerClientset()
	wf, err := factory.NewClusterManagerWatchFactory(clients)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	t.Cleanup(wf.Shutdown)
	g.Expect(wf.Start()).To(gomega.Succeed())
	cm := &testControllerManager{controllers: map[string]NetworkController{}}
	cm.defaultNetwork = &testNetworkController{ReconcilableNetInfo: &util.DefaultNetInfo{}, tcm: cm}
	c, err := newController("test", "node1", cm, wf, nil, nil, nil, "node1", false)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	t.Cleanup(c.Stop)
	lister := &fakeNADLister{nadList: []*nettypes.NetworkAttachmentDefinition{old, unchanged}}
	c.nadLister = lister
	g.Expect(c.syncAll()).To(gomega.Succeed())
	g.Expect(c.primaryNADs).To(gomega.HaveKeyWithValue("ns", "ns/old"))
	g.Expect(c.networkController.getNetwork("old-network")).NotTo(gomega.BeNil())

	lister.nadList = []*nettypes.NetworkAttachmentDefinition{replacement, unchanged}
	g.Expect(c.syncAll()).To(gomega.Succeed())
	g.Expect(c.primaryNADs).To(gomega.HaveKeyWithValue("ns", "ns/new"))
	g.Expect(c.primaryNADs).To(gomega.HaveKeyWithValue("other", "other/nad"))
	g.Expect(c.nads).NotTo(gomega.HaveKey("ns/old"))
	g.Expect(c.nads).To(gomega.HaveKeyWithValue("ns/new", "new-network"))
	g.Expect(c.networkController.getNetwork("old-network")).To(gomega.BeNil())
}

func TestSyncAll(t *testing.T) {
	const nodeNetworkID = 1337
	type mode string

	const (
		modeClusterManager mode = "clusterManager"
		modeNode           mode = "node"
	)
	network_A := &ovncnitypes.NetConf{
		Topology: types.Layer3Topology,
		NetConf: cnitypes.NetConf{
			Name: "network_A",
			Type: "ovn-k8s-cni-overlay",
		},
		Role: types.NetworkRolePrimary,
		MTU:  1400,
	}
	network_A_Copy := *network_A
	network_B := &ovncnitypes.NetConf{
		Topology: types.LocalnetTopology,
		NetConf: cnitypes.NetConf{
			Name: "network_B",
			Type: "ovn-k8s-cni-overlay",
		},
		MTU: 1400,
	}
	type TestNAD struct {
		name      string
		netconf   *ovncnitypes.NetConf
		networkID string
	}
	tests := []struct {
		name                 string
		testNADs             []TestNAD
		syncAllInjectedError error
		expectNADIgnored     bool
		extraNADsIgnored     bool
		node                 *corev1.Node
		mode                 mode
		expectGeneratedID    bool
		expectInheritID      bool // for Node with conflicting ID
	}{
		{
			name: "multiple networks referenced by multiple nads",
			testNADs: []TestNAD{
				{
					name:    "test/nad1",
					netconf: network_A,
				},
				{
					name:    "test/nad2",
					netconf: network_B,
				},
				{
					name:    "test2/nad3",
					netconf: &network_A_Copy,
				},
			},
			syncAllInjectedError: ErrNetworkControllerTopologyNotManaged,
		},
		{
			name: "nad already annotated with network ID",
			testNADs: []TestNAD{
				{
					name:      "test/nad1",
					netconf:   network_A,
					networkID: "1",
				},
			},
		},
		{
			name: "nad and node with no network ID should not fail to sync in node mode and should be ignored",
			testNADs: []TestNAD{
				{
					name:    "test/nad1",
					netconf: network_A,
				},
			},
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-node",
					Annotations: map[string]string{
						// no "OVNNodeNetworkIds" annotation or it's empty
					},
				},
			},
			mode:             modeNode,
			expectNADIgnored: true,
		},
		{
			name: "nad and node with no network ID should not fail to sync in cluster-manager mode",
			testNADs: []TestNAD{
				{
					name:    "test/nad1",
					netconf: network_A,
				},
			},
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-node",
					Annotations: map[string]string{
						// no "OVNNodeNetworkIds" annotation or it's empty
					},
				},
			},
			mode:              modeClusterManager,
			expectGeneratedID: true,
		},
		{
			name: "nad without network ID + node with network ID should not fail to sync in cluster manager mode",
			testNADs: []TestNAD{
				{
					name:    "test/nad1",
					netconf: network_A,
				},
			},
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-node",
					Annotations: map[string]string{
						util.OvnNetworkIDs: fmt.Sprintf(`{"network_A": "%d"}`, nodeNetworkID),
					},
				},
			},
			mode: modeClusterManager,
		},
		{
			name: "nad with network ID + node with network ID should preserve NAD ID on sync in cluster manager mode",
			testNADs: []TestNAD{
				{
					name:      "test/nad1",
					netconf:   network_A,
					networkID: "1",
				},
			},
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-node",
					Annotations: map[string]string{
						util.OvnNetworkIDs: fmt.Sprintf(`{"network_A": "%d"}`, nodeNetworkID),
					},
				},
			},
			mode: modeClusterManager,
		},
		{
			name: "nad without network ID + node with network ID should sync in node mode",
			testNADs: []TestNAD{
				{
					name:    "test/nad1",
					netconf: network_A,
				},
			},
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-node",
					Annotations: map[string]string{
						util.OvnNetworkIDs: fmt.Sprintf(`{"%s": "%d"}`, network_A.NetConf.Name, nodeNetworkID),
					},
				},
			},
			mode: modeNode,
		},
		{
			name: "two NADs same network but conflicting IDs on node -> second should not sync in node mode",
			testNADs: []TestNAD{
				{
					name:      "test/nad1",
					netconf:   network_A,
					networkID: "1",
				},
				{
					name:    "test2/nad2",
					netconf: network_A,
					// no ID on this NAD, but node has conflicting ID
				},
			},
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-node",
					Annotations: map[string]string{
						util.OvnNetworkIDs: fmt.Sprintf(`{"network_A": "%d"}`, nodeNetworkID),
					},
				},
			},
			mode:             modeNode,
			extraNADsIgnored: true,
		},
		{
			name: "two NADs same network but conflicting IDs on node -> second should be inherit NAD ID in cm mode",
			testNADs: []TestNAD{
				{
					name:      "test/nad1",
					netconf:   network_A,
					networkID: "1",
				},
				{
					name:    "test2/nad2",
					netconf: network_A,
					// no ID on this NAD, but node has conflicting ID
				},
			},
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-node",
					Annotations: map[string]string{
						util.OvnNetworkIDs: fmt.Sprintf(`{"network_A": "%d"}`, nodeNetworkID),
					},
				},
			},
			mode:            modeClusterManager,
			expectInheritID: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := gomega.NewWithT(t)

			err := config.PrepareTestConfig()
			g.Expect(err).ToNot(gomega.HaveOccurred())
			config.OVNKubernetesFeature.EnableNetworkSegmentation = true
			config.OVNKubernetesFeature.EnableMultiNetwork = true
			fakeClient := util.GetOVNClientset().GetClusterManagerClientset()
			wf, err := factory.NewClusterManagerWatchFactory(fakeClient)
			g.Expect(err).ToNot(gomega.HaveOccurred())

			tcm := &testControllerManager{
				controllers: map[string]NetworkController{},
			}
			if tt.syncAllInjectedError != nil {
				tcm.raiseErrorWhenCreatingController = tt.syncAllInjectedError
			}

			// default to cluster manager
			if len(tt.mode) == 0 {
				tt.mode = modeClusterManager
			}

			var controller Controller
			if tt.mode == modeNode {
				controller, err = NewForNode("test", tcm, wf)
			} else {
				controller, err = NewForCluster(
					tcm,
					wf,
					fakeClient,
					nil,
					id.NewTunnelKeyAllocator("TunnelKeys"),
				)
			}
			g.Expect(err).ToNot(gomega.HaveOccurred())

			expectedNetworks := map[string]util.NetInfo{}
			expectedPrimaryNetworks := map[string]util.NetInfo{}
			for _, namespace := range []string{"test", "test2"} {
				_, err = fakeClient.KubeClient.CoreV1().Namespaces().Create(context.TODO(),
					&corev1.Namespace{
						ObjectMeta: metav1.ObjectMeta{
							Name:   namespace,
							Labels: map[string]string{types.RequiredUDNNamespaceLabel: ""},
						},
					}, metav1.CreateOptions{},
				)
			}
			g.Expect(err).ToNot(gomega.HaveOccurred())
			for i, testNAD := range tt.testNADs {
				if i > 0 && tt.extraNADsIgnored {
					break
				}
				namespace, name, err := cache.SplitMetaNamespaceKey(testNAD.name)
				g.Expect(err).ToNot(gomega.HaveOccurred())
				testNAD.netconf.NADName = testNAD.name
				nadAnnotations := map[string]string{
					types.OvnNetworkNameAnnotation: testNAD.netconf.Name,
				}
				if len(testNAD.networkID) > 0 {
					nadAnnotations[types.OvnNetworkIDAnnotation] = testNAD.networkID
				}
				nad, err := buildNADWithAnnotations(name, namespace, testNAD.netconf, nadAnnotations)
				g.Expect(err).ToNot(gomega.HaveOccurred())
				_, err = fakeClient.NetworkAttchDefClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(namespace).Create(
					context.Background(),
					nad,
					metav1.CreateOptions{},
				)
				g.Expect(err).ToNot(gomega.HaveOccurred())
				netInfo := expectedNetworks[testNAD.netconf.Name]
				if netInfo == nil && !tt.expectNADIgnored {
					netInfo, err = util.NewNetInfo(testNAD.netconf)
					mutableNetInfo := util.NewMutableNetInfo(netInfo)
					if tt.expectGeneratedID {
						mutableNetInfo.SetNetworkID(1)
						netInfo = mutableNetInfo
					} else if testNAD.networkID != "" {
						id, err := strconv.Atoi(testNAD.networkID)
						g.Expect(err).ToNot(gomega.HaveOccurred())
						mutableNetInfo.SetNetworkID(id)
						netInfo = mutableNetInfo
					} else if tt.node != nil {
						mutableNetInfo.SetNetworkID(nodeNetworkID)
						netInfo = mutableNetInfo
					}
					g.Expect(err).ToNot(gomega.HaveOccurred())
					expectedNetworks[testNAD.netconf.Name] = netInfo
					if netInfo.IsPrimaryNetwork() && !netInfo.IsDefault() {
						expectedPrimaryNetworks[netInfo.GetNetworkName()] = netInfo
					}
				}
			}

			if tt.node != nil {
				_, err := fakeClient.KubeClient.CoreV1().Nodes().Create(context.Background(), tt.node, metav1.CreateOptions{})
				g.Expect(err).ToNot(gomega.HaveOccurred())
			}

			err = wf.Start()
			g.Expect(err).ToNot(gomega.HaveOccurred())
			defer wf.Shutdown()

			// Exercise initial synchronization without starting workers: annotation
			// updates can otherwise reconcile NADs while the network controller
			// takes the cleanup snapshot asserted below.
			nadController := controller.(*nadController)
			defer controller.Stop()
			g.Expect(nadController.syncAll()).To(gomega.Succeed())
			g.Expect(nadController.networkController.syncAll()).To(gomega.Succeed())

			if tt.expectGeneratedID {
				for _, testNAD := range tt.testNADs {
					namespace, name, _ := strings.Cut(testNAD.name, "/")
					nad, err := fakeClient.NetworkAttchDefClient.K8sCniCncfIoV1().
						NetworkAttachmentDefinitions(namespace).Get(context.Background(), name, metav1.GetOptions{})
					g.Expect(err).ToNot(gomega.HaveOccurred())
					g.Expect(nad.Annotations[types.OvnNetworkIDAnnotation]).To(gomega.Equal("1"))
				}
			}

			actualNetworks := map[string]util.NetInfo{}
			for _, network := range tcm.valid {
				actualNetworks[network.GetNetworkName()] = network
			}

			g.Expect(actualNetworks).To(gomega.HaveLen(len(expectedNetworks)))
			for name, network := range expectedNetworks {
				g.Expect(actualNetworks).To(gomega.HaveKey(name))
				g.Expect(util.AreNetworksCompatible(actualNetworks[name], network)).To(
					gomega.BeTrue(),
					"network compatibility failed\nactual=%#v\nexpected=%#v",
					actualNetworks[name],
					network,
				)
				if network.GetNetworkID() != types.InvalidID {
					g.Expect(actualNetworks[name].GetNetworkID()).To(gomega.Equal(network.GetNetworkID()))
				}
			}
			if tt.expectInheritID {
				// Only one network should exist
				g.Expect(actualNetworks).To(gomega.HaveLen(1), "network should still be created")

				info := actualNetworks["network_A"]
				g.Expect(info).ToNot(gomega.BeNil())

				// Expect ID = 1 (from first NAD), not from node
				g.Expect(info.GetNetworkID()).To(gomega.Equal(1))

				// Both NADs should now be part of the same network
				nadKeys := controller.Interface().GetNADKeysForNetwork(info.GetNetworkName())
				g.Expect(nadKeys).To(gomega.HaveLen(2))

				// NAD2 should now have the inherited ID
				nad2, _ := fakeClient.NetworkAttchDefClient.K8sCniCncfIoV1().
					NetworkAttachmentDefinitions("test2").Get(context.Background(), "nad2", metav1.GetOptions{})
				g.Expect(nad2).ToNot(gomega.BeNil())
				g.Expect(nad2.Annotations[types.OvnNetworkIDAnnotation]).To(gomega.Equal("1"))

				// Skip further primary network checks for this scenario
				return
			}
			if !tt.expectNADIgnored {
				actualPrimaryNetwork, err := controller.Interface().GetActiveNetworkForNamespace("test")
				g.Expect(err).ToNot(gomega.HaveOccurred())
				g.Expect(expectedPrimaryNetworks).To(gomega.HaveKey(actualPrimaryNetwork.GetNetworkName()))
				expectedPrimaryNetwork := expectedPrimaryNetworks[actualPrimaryNetwork.GetNetworkName()]
				g.Expect(util.AreNetworksCompatible(expectedPrimaryNetwork, actualPrimaryNetwork)).To(gomega.BeTrue())
			}
		})
	}
}

func TestResourceCleanup(t *testing.T) {
	g := gomega.NewWithT(t)
	err := config.PrepareTestConfig()
	g.Expect(err).ToNot(gomega.HaveOccurred())
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	tcm := &testControllerManager{
		controllers: map[string]NetworkController{},
		defaultNetwork: &testNetworkController{
			ReconcilableNetInfo: &util.DefaultNetInfo{},
		},
	}
	fakeClient := util.GetOVNClientset().GetClusterManagerClientset()
	wf, err := factory.NewClusterManagerWatchFactory(fakeClient)
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nadController := &nadController{
		nads:                map[string]string{},
		primaryNADs:         map[string]string{},
		networkController:   newNetworkController("", "", tcm, nil, false),
		networkIDAllocator:  id.NewIDAllocator("NetworkIDs", MaxNetworks),
		tunnelKeysAllocator: id.NewTunnelKeyAllocator("TunnelKeys"),
		nadClient:           fakeClient.NetworkAttchDefClient,
		namespaceLister:     &fakeNamespaceLister{},
		nodeLister:          wf.NodeCoreInformer().Lister(),
	}
	err = nadController.networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)
	g.Expect(err).ToNot(gomega.HaveOccurred())
	g.Expect(nadController.networkController.Start()).To(gomega.Succeed())
	defer nadController.networkController.Stop()

	nadNs := "test"
	nadName := "nad_1"
	nadKey := nadNs + "/" + nadName
	networkAPrimary := &ovncnitypes.NetConf{
		Topology: types.Layer2Topology,
		NetConf: cnitypes.NetConf{
			Name: "networkAPrimary",
			Type: "ovn-k8s-cni-overlay",
		},
		Subnets: "10.1.130.0/24",
		Role:    types.NetworkRolePrimary,
		MTU:     1400,
		NADName: nadKey,
	}
	nad, err := ovntesting.BuildNAD(nadName, nadNs, networkAPrimary)
	g.Expect(err).ToNot(gomega.HaveOccurred())

	// make annotation update fail (nad doesn't exist), make sure networkID and tunnel keys are released
	err = nadController.syncNAD(context.Background(), nadKey, nad)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("failed to annotate network ID and/or tunnel keys"))
	// we know the allocated network ID was 1 and tunnelKeys were [16711684, 16715779] (first available IDs after Default network)
	// try to reserve these exact IDs for a different network to make sure they were released
	err = nadController.networkIDAllocator.ReserveID("networkB", 1)
	g.Expect(err).ToNot(gomega.HaveOccurred())
	err = nadController.tunnelKeysAllocator.ReserveKeys("networkB", []int{16711684, 16715779})
	g.Expect(err).ToNot(gomega.HaveOccurred())
}

func newClusterNADTestController(t *testing.T) (*nadController, *util.OVNClusterManagerClientset) {
	t.Helper()
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	tcm := &testControllerManager{
		controllers: map[string]NetworkController{},
		defaultNetwork: &testNetworkController{
			ReconcilableNetInfo: &util.DefaultNetInfo{},
		},
	}
	fakeClient := util.GetOVNClientset().GetClusterManagerClientset()
	wf, err := factory.NewClusterManagerWatchFactory(fakeClient)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	c := &nadController{
		nads:                map[string]string{},
		primaryNADs:         map[string]string{},
		networkController:   newNetworkController("", "", tcm, nil, false),
		networkIDAllocator:  id.NewIDAllocator("NetworkIDs", MaxNetworks),
		tunnelKeysAllocator: id.NewTunnelKeyAllocator("TunnelKeys"),
		nadClient:           fakeClient.NetworkAttchDefClient,
		namespaceLister:     &fakeNamespaceLister{},
		nodeLister:          wf.NodeCoreInformer().Lister(),
	}
	g.Expect(c.networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())
	g.Expect(c.networkController.Start()).To(gomega.Succeed())
	t.Cleanup(c.networkController.Stop)
	return c, fakeClient
}

func primaryLayer2NADConfig(nadKey string) *ovncnitypes.NetConf {
	return &ovncnitypes.NetConf{
		Topology: types.Layer2Topology,
		NetConf: cnitypes.NetConf{
			Name: "networkAPrimary",
			Type: "ovn-k8s-cni-overlay",
		},
		Subnets: "10.1.130.0/24",
		Role:    types.NetworkRolePrimary,
		MTU:     1400,
		NADName: nadKey,
	}
}

func TestSyncNADKeepsReservedTunnelKeys(t *testing.T) {
	g := gomega.NewWithT(t)
	nadController, fakeClient := newClusterNADTestController(t)

	nadNs := "test"
	nadName := "nad_1"
	nadKey := nadNs + "/" + nadName
	netConf := primaryLayer2NADConfig(nadKey)
	annotatedKeys := []int{16711684, 16715779}
	nad, err := buildNADWithAnnotations(nadName, nadNs, netConf, map[string]string{
		types.OvnNetworkIDAnnotation:         "1",
		types.OvnNetworkTunnelKeysAnnotation: "[16711684,16715779]",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	_, err = fakeClient.NetworkAttchDefClient.K8sCniCncfIoV1().
		NetworkAttachmentDefinitions(nadNs).Create(context.Background(), nad, metav1.CreateOptions{})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	// stand in for initTunnelKeysAllocator having seen this NAD at start up
	g.Expect(nadController.networkIDAllocator.ReserveID(netConf.Name, 1)).To(gomega.Succeed())
	g.Expect(nadController.tunnelKeysAllocator.ReserveKeys(id.NetworkTunnelKeyOwner(netConf.Name), annotatedKeys)).To(gomega.Succeed())

	g.Expect(nadController.syncNAD(context.Background(), nadKey, nad)).To(gomega.Succeed())

	updated, err := fakeClient.NetworkAttchDefClient.K8sCniCncfIoV1().
		NetworkAttachmentDefinitions(nadNs).Get(context.Background(), nadName, metav1.GetOptions{})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	g.Expect(updated.Annotations[types.OvnNetworkTunnelKeysAnnotation]).To(gomega.Equal("[16711684,16715779]"))
	g.Expect(updated.Annotations[types.OvnNetworkIDAnnotation]).To(gomega.Equal("1"))
}

func buildNADWithAnnotations(name, namespace string, network *ovncnitypes.NetConf, annotations map[string]string) (*nettypes.NetworkAttachmentDefinition, error) {
	nad, err := ovntesting.BuildNAD(name, namespace, network)
	if err != nil {
		return nil, err
	}
	nad.Annotations = annotations
	return nad, nil
}

func buildNAD(name, namespace string, network *ovncnitypes.NetConf) (*nettypes.NetworkAttachmentDefinition, error) {
	config, err := json.Marshal(network)
	if err != nil {
		return nil, err
	}
	nad := &nettypes.NetworkAttachmentDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: nettypes.NetworkAttachmentDefinitionSpec{
			Config: string(config),
		},
	}
	return nad, nil
}

func TestNodeHasNetworkIncludesCNCConnectivity(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true

	podTracker := &PodTrackerController{
		nodeNADToPodCache: map[string]map[string]map[string]struct{}{
			"node1": {
				"ns1/nad-a": {"pod-a": {}},
			},
		},
	}

	nc := &nadController{
		nadsByNetwork: map[string]sets.Set[string]{
			"net-a": sets.New[string]("ns1/nad-a"),
			"net-b": sets.New[string]("ns1/nad-b"),
		},
		dynamicFilterNADs: map[string]bool{
			"ns1/nad-a": true,
			"ns1/nad-b": true,
		},
		cncConnectedNetworks: map[string]sets.Set[string]{
			"net-b": sets.New[string]("net-a"),
		},
		podTracker: podTracker,
	}

	g.Expect(nc.NodeHasNetwork("node1", "net-a")).To(gomega.BeTrue())
	g.Expect(nc.NodeHasNetwork("node1", "net-b")).To(gomega.BeTrue())
	g.Expect(nc.NodeHasNetwork("node1", "net-c")).To(gomega.BeFalse())
}

func TestSyncCNCIncludesClusterIPServiceConnectivity(t *testing.T) {
	g := gomega.NewWithT(t)

	networkIDAllocator := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())
	g.Expect(networkIDAllocator.ReserveID("net-a", 1)).To(gomega.Succeed())
	g.Expect(networkIDAllocator.ReserveID("net-b", 2)).To(gomega.Succeed())

	cnc := &networkconnectv1.ClusterNetworkConnect{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cnc-services",
			Annotations: map[string]string{
				"k8s.ovn.org/network-connect-subnet": `{"layer3_1":{"ipv4":"192.168.0.0/24"},"layer3_2":{"ipv4":"192.168.1.0/24"}}`,
			},
		},
		Spec: networkconnectv1.ClusterNetworkConnectSpec{
			Connectivity: []networkconnectv1.ConnectivityType{
				networkconnectv1.ServiceNetwork,
			},
		},
	}

	nc := &nadController{
		networkIDAllocator: networkIDAllocator,
		nadsByNetwork: map[string]sets.Set[string]{
			"net-a": sets.New[string](),
			"net-b": sets.New[string](),
		},
		cncConnectedNetworks: map[string]sets.Set[string]{},
		cncLister: &fakeCNCLister{
			cncs: map[string]*networkconnectv1.ClusterNetworkConnect{
				cnc.Name: cnc,
			},
		},
	}

	g.Expect(nc.syncAllCNCs()).To(gomega.Succeed())
	g.Expect(nc.cncConnectedNetworks["net-a"].Has("net-b")).To(gomega.BeTrue())
	g.Expect(nc.cncConnectedNetworks["net-b"].Has("net-a")).To(gomega.BeTrue())
}

func TestSyncCNCSyncsOnlyRequestedCNC(t *testing.T) {
	g := gomega.NewWithT(t)

	networkIDAllocator := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())
	for networkName, networkID := range map[string]int{
		"net-a": 1,
		"net-b": 2,
		"net-c": 3,
		"net-d": 4,
	} {
		g.Expect(networkIDAllocator.ReserveID(networkName, networkID)).To(gomega.Succeed())
	}

	cncAB := &networkconnectv1.ClusterNetworkConnect{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cnc-ab",
			Annotations: map[string]string{
				"k8s.ovn.org/network-connect-subnet": `{"layer3_1":{"ipv4":"192.168.0.0/24"},"layer3_2":{"ipv4":"192.168.1.0/24"}}`,
			},
		},
	}
	cncCD := &networkconnectv1.ClusterNetworkConnect{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cnc-cd",
			Annotations: map[string]string{
				"k8s.ovn.org/network-connect-subnet": `{"layer3_3":{"ipv4":"192.168.2.0/24"},"layer3_4":{"ipv4":"192.168.3.0/24"}}`,
			},
		},
	}

	nc := &nadController{
		networkIDAllocator: networkIDAllocator,
		nadsByNetwork: map[string]sets.Set[string]{
			"net-a": sets.New[string](),
			"net-b": sets.New[string](),
			"net-c": sets.New[string](),
			"net-d": sets.New[string](),
		},
		cncSelectedNetworks:  map[string]sets.Set[string]{},
		cncConnectedNetworks: map[string]sets.Set[string]{},
		cncLister: &fakeCNCLister{
			cncs: map[string]*networkconnectv1.ClusterNetworkConnect{
				cncAB.Name: cncAB,
				cncCD.Name: cncCD,
			},
		},
	}

	g.Expect(nc.syncCNC(context.Background(), cncAB.Name)).To(gomega.Succeed())

	g.Expect(nc.cncConnectedNetworks["net-a"].Has("net-b")).To(gomega.BeTrue())
	g.Expect(nc.cncConnectedNetworks["net-b"].Has("net-a")).To(gomega.BeTrue())
	g.Expect(nc.cncConnectedNetworks).ToNot(gomega.HaveKey("net-c"))
	g.Expect(nc.cncConnectedNetworks).ToNot(gomega.HaveKey("net-d"))
}

func TestSyncCNCIndexesUnresolvedNetworkIDs(t *testing.T) {
	g := gomega.NewWithT(t)

	reconcileCh := make(chan string, 1)
	cncReconciler := controller.NewController(
		"test-unresolved-cnc-index-reconciler",
		&controller.ControllerConfig[networkconnectv1.ClusterNetworkConnect]{
			RateLimiter: workqueue.DefaultTypedControllerRateLimiter[string](),
			Reconcile: func(_ context.Context, key string) error {
				reconcileCh <- key
				return nil
			},
			Threadiness: 1,
		},
	)
	g.Expect(controller.Start(cncReconciler)).To(gomega.Succeed())
	defer controller.Stop(cncReconciler)

	networkIDAllocator := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())

	cnc := &networkconnectv1.ClusterNetworkConnect{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cnc-waiting",
			Annotations: map[string]string{
				"k8s.ovn.org/network-connect-subnet": `{"layer3_7":{"ipv4":"192.168.0.0/24"}}`,
			},
		},
	}
	nc := &nadController{
		cncController:      cncReconciler,
		networkIDAllocator: networkIDAllocator,
		nadsByNetwork:      map[string]sets.Set[string]{},
		cncLister: &fakeCNCLister{
			cncs: map[string]*networkconnectv1.ClusterNetworkConnect{
				cnc.Name: cnc,
			},
		},
	}

	g.Expect(nc.syncCNC(context.Background(), cnc.Name)).To(gomega.Succeed())
	g.Expect(nc.cncConnectedNetworks).To(gomega.BeEmpty())
	g.Expect(nc.cncsByNetworkID[7].Has(cnc.Name)).To(gomega.BeTrue())

	nc.reconcileCNCsForNetworkIDs(7)

	g.Eventually(reconcileCh, time.Second).Should(gomega.Receive(gomega.Equal(cnc.Name)))
}

func TestSyncCNCDeletePreservesOtherConnectivity(t *testing.T) {
	g := gomega.NewWithT(t)

	networkIDAllocator := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())
	for networkName, networkID := range map[string]int{
		"net-a": 1,
		"net-b": 2,
		"net-c": 3,
	} {
		g.Expect(networkIDAllocator.ReserveID(networkName, networkID)).To(gomega.Succeed())
	}

	cncAB := &networkconnectv1.ClusterNetworkConnect{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cnc-ab",
			Annotations: map[string]string{
				"k8s.ovn.org/network-connect-subnet": `{"layer3_1":{"ipv4":"192.168.0.0/24"},"layer3_2":{"ipv4":"192.168.1.0/24"}}`,
			},
		},
	}
	cncBC := &networkconnectv1.ClusterNetworkConnect{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cnc-bc",
			Annotations: map[string]string{
				"k8s.ovn.org/network-connect-subnet": `{"layer3_2":{"ipv4":"192.168.2.0/24"},"layer3_3":{"ipv4":"192.168.3.0/24"}}`,
			},
		},
	}
	cncLister := &fakeCNCLister{
		cncs: map[string]*networkconnectv1.ClusterNetworkConnect{
			cncAB.Name: cncAB,
			cncBC.Name: cncBC,
		},
	}

	nc := &nadController{
		networkIDAllocator: networkIDAllocator,
		nadsByNetwork: map[string]sets.Set[string]{
			"net-a": sets.New[string](),
			"net-b": sets.New[string](),
			"net-c": sets.New[string](),
		},
		cncConnectedNetworks: map[string]sets.Set[string]{},
		cncLister:            cncLister,
	}

	g.Expect(nc.syncAllCNCs()).To(gomega.Succeed())
	g.Expect(nc.cncConnectedNetworks["net-a"].Has("net-b")).To(gomega.BeTrue())
	g.Expect(nc.cncConnectedNetworks["net-b"].Has("net-c")).To(gomega.BeTrue())

	delete(cncLister.cncs, cncAB.Name)
	g.Expect(nc.syncCNC(context.Background(), cncAB.Name)).To(gomega.Succeed())

	g.Expect(nc.cncConnectedNetworks["net-b"].Has("net-c")).To(gomega.BeTrue())
	g.Expect(nc.cncConnectedNetworks["net-c"].Has("net-b")).To(gomega.BeTrue())
	g.Expect(nc.cncConnectedNetworks["net-a"].Has("net-b")).To(gomega.BeFalse())
	g.Expect(nc.cncsByNetworkID).ToNot(gomega.HaveKey(1))
	g.Expect(nc.cncsByNetworkID[2].Has(cncAB.Name)).To(gomega.BeFalse())
	g.Expect(nc.cncsByNetworkID[2].Has(cncBC.Name)).To(gomega.BeTrue())
}

func TestReconcileCNCsForNetworkIDsTargetsMatchingCNCs(t *testing.T) {
	g := gomega.NewWithT(t)

	reconcileCh := make(chan string, 4)
	cncReconciler := controller.NewController(
		"test-targeted-cnc-reconciler",
		&controller.ControllerConfig[networkconnectv1.ClusterNetworkConnect]{
			RateLimiter: workqueue.DefaultTypedControllerRateLimiter[string](),
			Reconcile: func(_ context.Context, key string) error {
				reconcileCh <- key
				return nil
			},
			Threadiness: 1,
		},
	)
	g.Expect(controller.Start(cncReconciler)).To(gomega.Succeed())
	defer controller.Stop(cncReconciler)

	nc := &nadController{
		cncController: cncReconciler,
		cncsByNetworkID: map[int]sets.Set[string]{
			7: sets.New[string]("cnc-match"),
			9: sets.New[string]("cnc-other"),
		},
	}

	nc.reconcileCNCsForNetworkIDs(7)

	g.Eventually(reconcileCh, time.Second).Should(gomega.Receive(gomega.Equal("cnc-match")))
	g.Consistently(reconcileCh, 200*time.Millisecond).ShouldNot(gomega.Receive())
}

func TestOnNetworkRefChangeReconcilesCNCConnectedNetworks(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true

	netConfA := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: "net-a",
			Type: "ovn-k8s-cni-overlay",
		},
		Topology: types.Layer3Topology,
		Role:     types.NetworkRolePrimary,
		NADName:  "ns1/nad-a",
	}
	nadA, err := buildNAD("nad-a", "ns1", netConfA)
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nadA.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn-a",
		Controller: ptrTo(true),
	}}

	reconcileCh := make(chan string, 8)
	nadSyncController := controller.NewController(
		"test-nad-sync-controller",
		&controller.ControllerConfig[string]{
			RateLimiter: workqueue.DefaultTypedControllerRateLimiter[string](),
			Reconcile: func(_ context.Context, key string) error {
				reconcileCh <- key
				return nil
			},
			Threadiness: 1,
		},
	)
	g.Expect(controller.Start(nadSyncController)).To(gomega.Succeed())
	defer controller.Stop(nadSyncController)

	networkIDAllocator := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())
	g.Expect(networkIDAllocator.ReserveID("net-a", 7)).To(gomega.Succeed())

	nc := &nadController{
		controller:         nadSyncController,
		filterNADsOnNode:   "node1",
		networkIDAllocator: networkIDAllocator,
		nadLister: &fakeNADLister{
			nads: map[string]*nettypes.NetworkAttachmentDefinition{
				nadA.Name: nadA,
			},
		},
		networkController: &networkController{
			networks:           map[string]util.MutableNetInfo{},
			networkControllers: map[string]*networkControllerState{},
		},
		nads: map[string]string{
			"ns1/nad-a": "net-a",
			"ns1/nad-b": "net-b",
		},
		nadsByNetwork: map[string]sets.Set[string]{
			"net-a": sets.New[string]("ns1/nad-a"),
			"net-b": sets.New[string]("ns1/nad-b"),
		},
		cncConnectedNetworks: map[string]sets.Set[string]{
			"net-a": sets.New[string]("net-b"),
		},
	}

	nc.OnNetworkRefChange("node1", "ns1/nad-a", true)

	received := sets.New[string]()
	g.Eventually(func() []string {
		for {
			select {
			case key := <-reconcileCh:
				received.Insert(key)
			default:
				return received.UnsortedList()
			}
		}
	}, time.Second).Should(gomega.ConsistOf("ns1/nad-a", "ns1/nad-b"))
}

func TestSyncNADNotFilteredWhenCNCConnectedNetworkActive(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true

	podTracker := &PodTrackerController{
		nodeNADToPodCache: map[string]map[string]map[string]struct{}{
			"node1": {
				"ns1/nad-a": {"pod-a": {}},
			},
		},
	}

	networkIDAllocator := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())
	g.Expect(networkIDAllocator.ReserveID("net-a", 1)).To(gomega.Succeed())

	nc := &nadController{
		networkController:  newNetworkController("test-nad", "", nil, nil, false),
		nads:               map[string]string{"ns1/nad-a": "net-a"},
		nadsByNetwork:      map[string]sets.Set[string]{"net-a": sets.New[string]("ns1/nad-a")},
		dynamicFilterNADs:  map[string]bool{"ns1/nad-a": true},
		primaryNADs:        map[string]string{},
		networkIDAllocator: networkIDAllocator,
		filterNADsOnNode:   "node1",
		podTracker:         podTracker,
		cncConnectedNetworks: map[string]sets.Set[string]{
			"net-b": sets.New[string]("net-a"),
		},
	}

	netConfB := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: "net-b",
			Type: "ovn-k8s-cni-overlay",
		},
		Topology: types.Layer3Topology,
		Role:     types.NetworkRoleSecondary,
		NADName:  "ns1/nad-b",
	}
	nadB, err := buildNADWithAnnotations("nad-b", "ns1", netConfB, map[string]string{
		types.OvnNetworkIDAnnotation: "2",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nadB.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn-b",
		Controller: ptrTo(true),
	}}

	nadKey := util.GetNADName(nadB.Namespace, nadB.Name)
	g.Expect(nc.syncNAD(context.Background(), nadKey, nadB)).To(gomega.Succeed())

	// net-b must be rendered (not filtered) because net-a is active on this
	// node and net-b is CNC-connected to net-a.
	g.Expect(nc.networkController.getNetwork("net-b")).ToNot(gomega.BeNil())
}

func TestSyncNADClearsStaleRemovalMarkWhenDynamicNetworkActive(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true

	key := "ns1/nad-a"
	podTracker := &PodTrackerController{
		nodeNADToPodCache: map[string]map[string]map[string]struct{}{
			"node1": {
				key: {"ns1/pod-a": {}},
			},
		},
	}

	networkIDAllocator := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())

	nc := &nadController{
		networkController:    newNetworkController("test-nad", "", nil, nil, false),
		nads:                 map[string]string{},
		nadsByNetwork:        map[string]sets.Set[string]{},
		dynamicFilterNADs:    map[string]bool{},
		primaryNADs:          map[string]string{},
		networkIDAllocator:   networkIDAllocator,
		filterNADsOnNode:     "node1",
		podTracker:           podTracker,
		markedForRemoval:     map[string]time.Time{key: time.Now().Add(time.Hour)},
		cncConnectedNetworks: map[string]sets.Set[string]{},
	}

	netConf := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: "net-a",
			Type: "ovn-k8s-cni-overlay",
		},
		Topology: types.Layer3Topology,
		Role:     types.NetworkRolePrimary,
		NADName:  key,
	}
	nad, err := buildNADWithAnnotations("nad-a", "ns1", netConf, map[string]string{
		types.OvnNetworkIDAnnotation: "1",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nad.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn-a",
		Controller: ptrTo(true),
	}}

	g.Expect(nc.syncNAD(context.Background(), key, nad)).To(gomega.Succeed())

	g.Expect(nc.networkController.getNetwork("net-a")).ToNot(gomega.BeNil())
	g.Expect(nc.markedForRemoval).ToNot(gomega.HaveKey(key))
}

func TestSyncNADClearsExpiredRemovalMarkWhenDynamicNetworkActive(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true

	key := "ns1/nad-a"
	networkIDAllocator := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())
	g.Expect(networkIDAllocator.ReserveID("net-a", 1)).To(gomega.Succeed())

	netConf := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: "net-a",
			Type: "ovn-k8s-cni-overlay",
		},
		Topology: types.Layer3Topology,
		Role:     types.NetworkRolePrimary,
		NADName:  key,
	}
	nad, err := buildNADWithAnnotations("nad-a", "ns1", netConf, map[string]string{
		types.OvnNetworkIDAnnotation: "1",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nad.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn-a",
		Controller: ptrTo(true),
	}}

	nc := &nadController{
		controller:         &controller.FakeController{},
		networkController:  newNetworkController("test-nad", "", nil, nil, false),
		nads:               map[string]string{key: "net-a"},
		nadsByNetwork:      map[string]sets.Set[string]{"net-a": sets.New[string](key)},
		dynamicFilterNADs:  map[string]bool{key: true},
		primaryNADs:        map[string]string{"ns1": key},
		networkIDAllocator: networkIDAllocator,
		filterNADsOnNode:   "node1",
		podTracker: &PodTrackerController{
			nodeNADToPodCache: map[string]map[string]map[string]struct{}{
				"node1": {
					key: {"ns1/pod-a": {}},
				},
			},
		},
		markedForRemoval:       map[string]time.Time{key: time.Now().Add(-time.Minute)},
		dynamicallyRemovedNADs: sets.New[string](),
		cncConnectedNetworks:   map[string]sets.Set[string]{},
	}

	g.Expect(nc.syncNAD(context.Background(), key, nad)).To(gomega.Succeed())

	g.Expect(nc.markedForRemoval).ToNot(gomega.HaveKey(key))
	g.Expect(nc.dynamicallyRemovedNADs.Has(key)).To(gomega.BeFalse())
	g.Expect(nc.networkController.getNetwork("net-a")).ToNot(gomega.BeNil())
}

func TestSyncNADDoesNotRescheduleAlreadyDynamicallyRemovedNAD(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.UDNDeletionGracePeriod = time.Hour

	key := "ns1/nad-a"
	networkIDAllocator := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())
	g.Expect(networkIDAllocator.ReserveID("net-a", 1)).To(gomega.Succeed())

	netConf := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: "net-a",
			Type: "ovn-k8s-cni-overlay",
		},
		Topology: types.Layer3Topology,
		Role:     types.NetworkRolePrimary,
		NADName:  key,
	}
	nad, err := buildNADWithAnnotations("nad-a", "ns1", netConf, map[string]string{
		types.OvnNetworkIDAnnotation: "1",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nad.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn-a",
		Controller: ptrTo(true),
	}}
	netInfo, err := util.NewNetInfo(netConf)
	g.Expect(err).ToNot(gomega.HaveOccurred())

	networkController := newNetworkController("test-nad", "", nil, nil, false)
	mutableNetInfo := util.NewMutableNetInfo(netInfo)
	mutableNetInfo.SetNADs(key)
	networkController.setNetwork("net-a", mutableNetInfo)

	nc := &nadController{
		controller:             &controller.FakeController{},
		networkController:      networkController,
		nads:                   map[string]string{key: "net-a"},
		nadsByNetwork:          map[string]sets.Set[string]{"net-a": sets.New[string](key)},
		dynamicFilterNADs:      map[string]bool{key: true},
		primaryNADs:            map[string]string{"ns1": key},
		networkIDAllocator:     networkIDAllocator,
		filterNADsOnNode:       "node1",
		podTracker:             &PodTrackerController{nodeNADToPodCache: map[string]map[string]map[string]struct{}{}},
		markedForRemoval:       map[string]time.Time{key: time.Now().Add(-time.Minute)},
		dynamicallyRemovedNADs: sets.New[string](),
		cncConnectedNetworks:   map[string]sets.Set[string]{},
	}

	g.Expect(nc.syncNAD(context.Background(), key, nad)).To(gomega.Succeed())
	g.Expect(nc.markedForRemoval).ToNot(gomega.HaveKey(key))
	g.Expect(nc.dynamicallyRemovedNADs.Has(key)).To(gomega.BeTrue())
	g.Expect(nc.networkController.getNetwork("net-a")).To(gomega.BeNil())

	g.Expect(nc.syncNAD(context.Background(), key, nad)).To(gomega.Succeed())
	g.Expect(nc.markedForRemoval).ToNot(gomega.HaveKey(key))
	g.Expect(nc.dynamicallyRemovedNADs.Has(key)).To(gomega.BeTrue())
}

// newDynamicRemovalTestController returns a node NAD controller rendering
// network net-a through two primary NADs in different namespaces, with nad-a
// past its inactivity grace period.
func newDynamicRemovalTestController(g *gomega.WithT) (*nadController, string, string, *nettypes.NetworkAttachmentDefinition) {
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.UDNDeletionGracePeriod = time.Hour

	keyA := "ns1/nad-a"
	keyB := "ns2/nad-a"
	networkIDAllocator := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())
	g.Expect(networkIDAllocator.ReserveID("net-a", 1)).To(gomega.Succeed())

	netConf := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: "net-a",
			Type: "ovn-k8s-cni-overlay",
		},
		Topology: types.Layer3Topology,
		Role:     types.NetworkRolePrimary,
		NADName:  keyA,
	}
	nadA, err := buildNADWithAnnotations("nad-a", "ns1", netConf, map[string]string{
		types.OvnNetworkIDAnnotation: "1",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nadA.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "ClusterUserDefinedNetwork",
		Name:       "cudn-a",
		Controller: ptrTo(true),
	}}
	netInfo, err := util.NewNetInfo(netConf)
	g.Expect(err).ToNot(gomega.HaveOccurred())

	networkController := newNetworkController("test-nad", "", nil, nil, false)
	mutableNetInfo := util.NewMutableNetInfo(netInfo)
	mutableNetInfo.SetNADs(keyA, keyB)
	networkController.setNetwork("net-a", mutableNetInfo)

	nc := &nadController{
		controller:             &controller.FakeController{},
		networkController:      networkController,
		nads:                   map[string]string{keyA: "net-a", keyB: "net-a"},
		nadsByNetwork:          map[string]sets.Set[string]{"net-a": sets.New[string](keyA, keyB)},
		dynamicFilterNADs:      map[string]bool{keyA: true, keyB: true},
		primaryNADs:            map[string]string{"ns1": keyA, "ns2": keyB},
		networkIDAllocator:     networkIDAllocator,
		filterNADsOnNode:       "node1",
		podTracker:             &PodTrackerController{nodeNADToPodCache: map[string]map[string]map[string]struct{}{}},
		markedForRemoval:       map[string]time.Time{keyA: time.Now().Add(-time.Minute)},
		dynamicallyRemovedNADs: sets.New[string](),
		cncConnectedNetworks:   map[string]sets.Set[string]{},
	}
	return nc, keyA, keyB, nadA
}

func TestSyncNADDynamicRemovalDeletesNetworkWhenOtherNADsAlreadyRemoved(t *testing.T) {
	g := gomega.NewWithT(t)
	nc, keyA, keyB, nadA := newDynamicRemovalTestController(g)
	nc.dynamicallyRemovedNADs.Insert(keyB)

	g.Expect(nc.syncNAD(context.Background(), keyA, nadA)).To(gomega.Succeed())
	g.Expect(nc.markedForRemoval).ToNot(gomega.HaveKey(keyA))
	g.Expect(nc.dynamicallyRemovedNADs.Has(keyA)).To(gomega.BeTrue())
	g.Expect(nc.dynamicallyRemovedNADs.Has(keyB)).To(gomega.BeTrue())
	// Both NADs remain cached to mirror the informer.
	g.Expect(nc.nads).To(gomega.HaveKey(keyA))
	g.Expect(nc.nads).To(gomega.HaveKey(keyB))
	g.Expect(nc.nadsByNetwork["net-a"].UnsortedList()).To(gomega.ConsistOf(keyA, keyB))
	g.Expect(nc.networkController.getNetwork("net-a")).To(gomega.BeNil())
}

func TestSyncNADDynamicRemovalKeepsNetworkWhileOtherNADInGracePeriod(t *testing.T) {
	g := gomega.NewWithT(t)
	nc, keyA, keyB, nadA := newDynamicRemovalTestController(g)
	nc.markedForRemoval[keyB] = time.Now().Add(time.Hour)

	g.Expect(nc.syncNAD(context.Background(), keyA, nadA)).To(gomega.Succeed())
	g.Expect(nc.markedForRemoval).ToNot(gomega.HaveKey(keyA))
	g.Expect(nc.markedForRemoval).To(gomega.HaveKey(keyB))
	g.Expect(nc.dynamicallyRemovedNADs.Has(keyA)).To(gomega.BeTrue())
	network := nc.networkController.getNetwork("net-a")
	g.Expect(network).ToNot(gomega.BeNil())
	g.Expect(network.GetNADNamespaces()).To(gomega.ConsistOf("ns2"))
}

func TestSyncNADDeleteKeepsNetworkIDWhileOtherNADDynamicallyRemoved(t *testing.T) {
	g := gomega.NewWithT(t)
	nc, keyA, keyB, _ := newDynamicRemovalTestController(g)
	delete(nc.markedForRemoval, keyA)
	nc.dynamicallyRemovedNADs.Insert(keyB)

	// nad-a is deleted from the API while nad-b, still in the informer, is
	// only removed locally: the network goes away but keeps its ID for nad-b.
	g.Expect(nc.syncNAD(context.Background(), keyA, nil)).To(gomega.Succeed())
	g.Expect(nc.nads).NotTo(gomega.HaveKey(keyA))
	g.Expect(nc.nadsByNetwork["net-a"].UnsortedList()).To(gomega.ConsistOf(keyB))
	g.Expect(nc.networkController.getNetwork("net-a")).To(gomega.BeNil())
	g.Expect(nc.networkIDAllocator.GetID("net-a")).To(gomega.Equal(1))
}

func TestOnNetworkRefChangeNotifiesNetworkRefReconcilers(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true

	netConf := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: "udn-net",
			Type: "ovn-k8s-cni-overlay",
		},
		Topology: types.Layer3Topology,
		Role:     types.NetworkRolePrimary,
		NADName:  "ns1/primary",
	}
	nad, err := buildNAD("primary", "ns1", netConf)
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nad.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn",
		Controller: ptrTo(true),
	}}

	nadSyncController := controller.NewController(
		"test-nad-sync-controller-for-network-ref",
		&controller.ControllerConfig[string]{
			RateLimiter: workqueue.DefaultTypedControllerRateLimiter[string](),
			Reconcile: func(_ context.Context, _ string) error {
				return nil
			},
			Threadiness: 1,
		},
	)
	g.Expect(controller.Start(nadSyncController)).To(gomega.Succeed())
	defer controller.Stop(nadSyncController)

	nc := &nadController{
		controller:            nadSyncController,
		filterNADsOnNode:      "node1",
		networkIDAllocator:    id.NewIDAllocator("NetworkIDs", MaxNetworks),
		nadLister:             &fakeNADLister{nads: map[string]*nettypes.NetworkAttachmentDefinition{nad.Name: nad}},
		networkRefReconcilers: map[uint64]networkRefReconcilerRegistration{},
	}
	g.Expect(nc.networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())

	refReconciler := &testNetworkRefReconciler{
		updates: make(chan struct {
			node        string
			networkName string
		}, 1),
	}
	id := nc.RegisterNetworkRefReconciler(refReconciler)
	g.Expect(id).ToNot(gomega.BeZero())

	nc.OnNetworkRefChange("node1", util.GetNADName(nad.Namespace, nad.Name), true)

	g.Eventually(refReconciler.updates, time.Second).Should(gomega.Receive(gomega.Equal(struct {
		node        string
		networkName string
	}{
		node:        "node1",
		networkName: "udn-net",
	})))
}

func TestOnNetworkRefChangeNotifiesConnectedNetworkRefReconcilers(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true

	netConfA := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: "net-a",
			Type: "ovn-k8s-cni-overlay",
		},
		Topology: types.Layer3Topology,
		Role:     types.NetworkRolePrimary,
		NADName:  "ns1/nad-a",
	}
	nadA, err := buildNAD("nad-a", "ns1", netConfA)
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nadA.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn-a",
		Controller: ptrTo(true),
	}}

	nadSyncController := controller.NewController(
		"test-nad-sync-controller-for-connected-network-ref",
		&controller.ControllerConfig[string]{
			RateLimiter: workqueue.DefaultTypedControllerRateLimiter[string](),
			Reconcile: func(_ context.Context, _ string) error {
				return nil
			},
			Threadiness: 1,
		},
	)
	g.Expect(controller.Start(nadSyncController)).To(gomega.Succeed())
	defer controller.Stop(nadSyncController)

	nc := &nadController{
		controller:            nadSyncController,
		filterNADsOnNode:      "local-node",
		networkController:     newNetworkController("", "", nil, nil, false),
		networkIDAllocator:    id.NewIDAllocator("NetworkIDs", MaxNetworks),
		nadLister:             &fakeNADLister{nads: map[string]*nettypes.NetworkAttachmentDefinition{nadA.Name: nadA}},
		networkRefReconcilers: map[uint64]networkRefReconcilerRegistration{},
		cncConnectedNetworks: map[string]sets.Set[string]{
			"net-a": sets.New[string]("net-b"),
			"net-b": sets.New[string]("net-a"),
		},
	}
	g.Expect(nc.networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())

	refReconciler := &testNetworkRefReconciler{
		updates: make(chan struct {
			node        string
			networkName string
		}, 2),
	}
	id := nc.RegisterNetworkRefReconciler(refReconciler)
	g.Expect(id).ToNot(gomega.BeZero())

	nc.OnNetworkRefChange("remote-node", util.GetNADName(nadA.Namespace, nadA.Name), true)

	received := sets.New[string]()
	g.Eventually(func() []string {
		for {
			select {
			case update := <-refReconciler.updates:
				g.Expect(update.node).To(gomega.Equal("remote-node"))
				received.Insert(update.networkName)
			default:
				return received.UnsortedList()
			}
		}
	}, time.Second).Should(gomega.ConsistOf("net-a", "net-b"))
}

func TestOnNetworkRefChangeRendersCNCConnectedNetworksWhenNodeBecomesActive(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true

	netConfA := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: "net-a",
			Type: "ovn-k8s-cni-overlay",
		},
		Topology: types.Layer3Topology,
		Role:     types.NetworkRolePrimary,
		NADName:  "ns1/nad-a",
	}
	nadA, err := buildNADWithAnnotations("nad-a", "ns1", netConfA, map[string]string{
		types.OvnNetworkIDAnnotation: "1",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nadA.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn-a",
		Controller: ptrTo(true),
	}}

	netConfB := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: "net-b",
			Type: "ovn-k8s-cni-overlay",
		},
		Topology: types.Layer3Topology,
		Role:     types.NetworkRoleSecondary,
		NADName:  "ns1/nad-b",
	}
	nadB, err := buildNADWithAnnotations("nad-b", "ns1", netConfB, map[string]string{
		types.OvnNetworkIDAnnotation: "2",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nadB.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn-b",
		Controller: ptrTo(true),
	}}

	podTracker := &PodTrackerController{
		nodeNADToPodCache: map[string]map[string]map[string]struct{}{},
	}

	networkIDAllocator := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())

	var nc *nadController
	nadSyncController := controller.NewController(
		"test-nad-sync-controller",
		&controller.ControllerConfig[string]{
			RateLimiter: workqueue.DefaultTypedControllerRateLimiter[string](),
			Reconcile: func(_ context.Context, key string) error {
				namespace, name, err := cache.SplitMetaNamespaceKey(key)
				if err != nil {
					return err
				}
				nad, err := nc.nadLister.NetworkAttachmentDefinitions(namespace).Get(name)
				if apierrors.IsNotFound(err) {
					nad = nil
					err = nil
				}
				if err != nil {
					return err
				}
				return nc.syncNAD(context.Background(), key, nad)
			},
			Threadiness: 1,
		},
	)
	g.Expect(controller.Start(nadSyncController)).To(gomega.Succeed())
	defer controller.Stop(nadSyncController)

	nc = &nadController{
		controller:         nadSyncController,
		filterNADsOnNode:   "node1",
		podTracker:         podTracker,
		networkController:  newNetworkController("test-nad", "", nil, nil, false),
		networkIDAllocator: networkIDAllocator,
		nads:               map[string]string{},
		nadsByNetwork:      map[string]sets.Set[string]{},
		primaryNADs:        map[string]string{},
		nadLister:          &fakeNADLister{nads: map[string]*nettypes.NetworkAttachmentDefinition{"nad-a": nadA, "nad-b": nadB}},
		cncConnectedNetworks: map[string]sets.Set[string]{
			"net-a": sets.New[string]("net-b"),
			"net-b": sets.New[string]("net-a"),
		},
	}

	keyA := util.GetNADName(nadA.Namespace, nadA.Name)
	keyB := util.GetNADName(nadB.Namespace, nadB.Name)

	// Initially no local refs: both networks stay filtered.
	g.Expect(nc.syncNAD(context.Background(), keyA, nadA)).To(gomega.Succeed())
	g.Expect(nc.syncNAD(context.Background(), keyB, nadB)).To(gomega.Succeed())
	g.Expect(nc.networkController.getNetwork("net-a")).To(gomega.BeNil())
	g.Expect(nc.networkController.getNetwork("net-b")).To(gomega.BeNil())

	// A local pod on net-a should trigger reconciliation of both A and
	// CNC-connected B, and both should render.
	podTracker.cacheMutex.Lock()
	podTracker.nodeNADToPodCache["node1"] = map[string]map[string]struct{}{
		keyA: {"ns1/pod-a": {}},
	}
	podTracker.cacheMutex.Unlock()

	nc.OnNetworkRefChange("node1", keyA, true)

	g.Eventually(func() bool { return nc.networkController.getNetwork("net-a") != nil }, time.Second).Should(gomega.BeTrue())
	g.Eventually(func() bool { return nc.networkController.getNetwork("net-b") != nil }, time.Second).Should(gomega.BeTrue())
}

func TestOnNetworkRefChangeClearsCNCConnectedRemovalMarks(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true

	netConfA := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: "net-a",
			Type: "ovn-k8s-cni-overlay",
		},
		Topology: types.Layer3Topology,
		Role:     types.NetworkRolePrimary,
		NADName:  "ns1/nad-a",
	}
	nadA, err := buildNADWithAnnotations("nad-a", "ns1", netConfA, map[string]string{
		types.OvnNetworkIDAnnotation: "1",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nadA.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn-a",
		Controller: ptrTo(true),
	}}

	netConfB := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: "net-b",
			Type: "ovn-k8s-cni-overlay",
		},
		Topology: types.Layer3Topology,
		Role:     types.NetworkRoleSecondary,
		NADName:  "ns1/nad-b",
	}
	nadB, err := buildNADWithAnnotations("nad-b", "ns1", netConfB, map[string]string{
		types.OvnNetworkIDAnnotation: "2",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nadB.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn-b",
		Controller: ptrTo(true),
	}}

	keyA := util.GetNADName(nadA.Namespace, nadA.Name)
	keyB := util.GetNADName(nadB.Namespace, nadB.Name)
	networkIDAllocator := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())
	podTracker := &PodTrackerController{
		nodeNADToPodCache: map[string]map[string]map[string]struct{}{
			"node1": {
				keyA: {"ns1/pod-a": {}},
			},
		},
	}
	nc := &nadController{
		controller:         &controller.FakeController{},
		filterNADsOnNode:   "node1",
		podTracker:         podTracker,
		networkController:  newNetworkController("test-nad", "", nil, nil, false),
		networkIDAllocator: networkIDAllocator,
		primaryNADs:        map[string]string{},
		nadLister: &fakeNADLister{nads: map[string]*nettypes.NetworkAttachmentDefinition{
			nadA.Name: nadA,
			nadB.Name: nadB,
		}},
		nads: map[string]string{
			keyA: "net-a",
			keyB: "net-b",
		},
		nadsByNetwork: map[string]sets.Set[string]{
			"net-a": sets.New[string](keyA),
			"net-b": sets.New[string](keyB),
		},
		dynamicFilterNADs: map[string]bool{
			keyA: true,
			keyB: true,
		},
		markedForRemoval: map[string]time.Time{
			keyB: time.Now().Add(time.Hour),
		},
		cncConnectedNetworks: map[string]sets.Set[string]{
			"net-a": sets.New[string]("net-b"),
			"net-b": sets.New[string]("net-a"),
		},
	}

	nc.OnNetworkRefChange("node1", keyA, true)
	g.Expect(nc.syncNAD(context.Background(), keyB, nadB)).To(gomega.Succeed())

	g.Expect(nc.markedForRemoval).ToNot(gomega.HaveKey(keyB))
}

func TestOnNetworkRefChangeMarksCNCConnectedNetworksInactive(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.UDNDeletionGracePeriod = time.Hour

	netConfA := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: "net-a",
			Type: "ovn-k8s-cni-overlay",
		},
		Topology: types.Layer3Topology,
		Role:     types.NetworkRolePrimary,
		NADName:  "ns1/nad-a",
	}
	nadA, err := buildNADWithAnnotations("nad-a", "ns1", netConfA, map[string]string{
		types.OvnNetworkIDAnnotation: "1",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nadA.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn-a",
		Controller: ptrTo(true),
	}}

	netConfB := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: "net-b",
			Type: "ovn-k8s-cni-overlay",
		},
		Topology: types.Layer3Topology,
		Role:     types.NetworkRoleSecondary,
		NADName:  "ns1/nad-b",
	}
	nadB, err := buildNADWithAnnotations("nad-b", "ns1", netConfB, map[string]string{
		types.OvnNetworkIDAnnotation: "2",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nadB.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn-b",
		Controller: ptrTo(true),
	}}

	keyA := util.GetNADName(nadA.Namespace, nadA.Name)
	keyB := util.GetNADName(nadB.Namespace, nadB.Name)
	networkIDAllocator := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())
	stopCh := make(chan struct{})
	defer close(stopCh)
	nc := &nadController{
		controller:       &controller.FakeController{},
		filterNADsOnNode: "node1",
		podTracker: &PodTrackerController{
			nodeNADToPodCache: map[string]map[string]map[string]struct{}{},
		},
		networkController:  newNetworkController("test-nad", "", nil, nil, false),
		networkIDAllocator: networkIDAllocator,
		primaryNADs:        map[string]string{},
		nadLister: &fakeNADLister{nads: map[string]*nettypes.NetworkAttachmentDefinition{
			nadA.Name: nadA,
			nadB.Name: nadB,
		}},
		nads: map[string]string{
			keyA: "net-a",
			keyB: "net-b",
		},
		nadsByNetwork: map[string]sets.Set[string]{
			"net-a": sets.New[string](keyA),
			"net-b": sets.New[string](keyB),
		},
		dynamicFilterNADs: map[string]bool{
			keyA: true,
			keyB: true,
		},
		markedForRemoval: map[string]time.Time{},
		stopChan:         stopCh,
		cncConnectedNetworks: map[string]sets.Set[string]{
			"net-a": sets.New[string]("net-b"),
			"net-b": sets.New[string]("net-a"),
		},
	}

	nc.OnNetworkRefChange("node1", keyA, false)
	g.Expect(nc.syncNAD(context.Background(), keyA, nadA)).To(gomega.Succeed())
	g.Expect(nc.syncNAD(context.Background(), keyB, nadB)).To(gomega.Succeed())

	g.Expect(nc.markedForRemoval).To(gomega.HaveKey(keyA))
	g.Expect(nc.markedForRemoval).To(gomega.HaveKey(keyB))
}

func TestOnNetworkRefChangeKeepsNADActiveWhenAnotherTrackerStillReferencesIt(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.UDNDeletionGracePeriod = time.Hour

	netConf := &ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{
			Name: "net-a",
			Type: "ovn-k8s-cni-overlay",
		},
		Topology: types.Layer3Topology,
		Role:     types.NetworkRolePrimary,
		NADName:  "ns1/nad-a",
	}
	nad, err := buildNADWithAnnotations("nad-a", "ns1", netConf, map[string]string{
		types.OvnNetworkIDAnnotation: "1",
	})
	g.Expect(err).ToNot(gomega.HaveOccurred())
	nad.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "UserDefinedNetwork",
		Name:       "udn-a",
		Controller: ptrTo(true),
	}}

	key := util.GetNADName(nad.Namespace, nad.Name)
	networkIDAllocator := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())
	stopCh := make(chan struct{})
	defer close(stopCh)
	nc := &nadController{
		controller:       &controller.FakeController{},
		filterNADsOnNode: "node1",
		podTracker: &PodTrackerController{
			nodeNADToPodCache: map[string]map[string]map[string]struct{}{
				"node1": {
					key: {"ns1/pod-a": {}},
				},
			},
		},
		// The egress tracker has already removed its local ref before calling
		// OnNetworkRefChange(active=false); the pod tracker still keeps this
		// NAD active on the node.
		egressIPTracker: &EgressIPTrackerController{
			cache: map[string]map[string]struct{}{},
		},
		networkController:  newNetworkController("test-nad", "", nil, nil, false),
		networkIDAllocator: networkIDAllocator,
		primaryNADs:        map[string]string{},
		nadLister: &fakeNADLister{nads: map[string]*nettypes.NetworkAttachmentDefinition{
			nad.Name: nad,
		}},
		nads: map[string]string{
			key: "net-a",
		},
		nadsByNetwork: map[string]sets.Set[string]{
			"net-a": sets.New[string](key),
		},
		dynamicFilterNADs: map[string]bool{
			key: true,
		},
		markedForRemoval: map[string]time.Time{
			key: time.Now().Add(time.Hour),
		},
		stopChan:             stopCh,
		cncConnectedNetworks: map[string]sets.Set[string]{},
	}

	nc.OnNetworkRefChange("node1", key, false)
	g.Expect(nc.syncNAD(context.Background(), key, nad)).To(gomega.Succeed())

	g.Expect(nc.markedForRemoval).ToNot(gomega.HaveKey(key))
}

func TestReconcileNetworkActivityRequeuesKnownNADs(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.UDNDeletionGracePeriod = time.Hour

	keyA := "ns1/nad-a"
	keyB := "ns1/nad-b"
	stopCh := make(chan struct{})
	defer close(stopCh)
	nc := &nadController{
		controller:       &controller.FakeController{},
		filterNADsOnNode: "node1",
		podTracker: &PodTrackerController{
			nodeNADToPodCache: map[string]map[string]map[string]struct{}{
				"node1": {
					keyA: {"ns1/pod-a": {}},
				},
			},
		},
		nads: map[string]string{
			keyA: "net-a",
			keyB: "net-b",
		},
		nadsByNetwork: map[string]sets.Set[string]{
			"net-a": sets.New[string](keyA),
			"net-b": sets.New[string](keyB),
		},
		dynamicFilterNADs: map[string]bool{
			keyA: true,
			keyB: true,
		},
		markedForRemoval:     map[string]time.Time{},
		stopChan:             stopCh,
		cncConnectedNetworks: map[string]sets.Set[string]{},
	}

	nc.reconcileNetworkActivity([]string{"net-a", "net-b"})

	fakeController := nc.controller.(*controller.FakeController)
	fakeController.Lock()
	reconciles := append([]string(nil), fakeController.Reconciles...)
	fakeController.Unlock()
	g.Expect(reconciles).To(gomega.ContainElements("Reconcile:"+keyA, "Reconcile:"+keyB))
	g.Expect(nc.markedForRemoval).To(gomega.BeEmpty())
}

func TestSyncCNCRequeuesAffectedNetworkNADs(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true

	keyA := "ns1/nad-a"
	keyB := "ns1/nad-b"
	networkIDAllocator := id.NewIDAllocator("NetworkIDs", MaxNetworks)
	g.Expect(networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())
	g.Expect(networkIDAllocator.ReserveID("net-a", 1)).To(gomega.Succeed())
	g.Expect(networkIDAllocator.ReserveID("net-b", 2)).To(gomega.Succeed())

	cnc := &networkconnectv1.ClusterNetworkConnect{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cnc-ab",
			Annotations: map[string]string{
				"k8s.ovn.org/network-connect-subnet": `{"layer3_1":{"ipv4":"192.168.0.0/24"},"layer3_2":{"ipv4":"192.168.1.0/24"}}`,
			},
		},
	}
	fakeController := &controller.FakeController{}
	nc := &nadController{
		controller:         fakeController,
		filterNADsOnNode:   "node1",
		networkIDAllocator: networkIDAllocator,
		podTracker: &PodTrackerController{
			nodeNADToPodCache: map[string]map[string]map[string]struct{}{
				"node1": {
					keyA: {"ns1/pod-a": {}},
				},
			},
		},
		nads: map[string]string{
			keyA: "net-a",
			keyB: "net-b",
		},
		nadsByNetwork: map[string]sets.Set[string]{
			"net-a": sets.New[string](keyA),
			"net-b": sets.New[string](keyB),
		},
		dynamicFilterNADs: map[string]bool{
			keyA: true,
			keyB: true,
		},
		markedForRemoval:     map[string]time.Time{keyB: time.Now().Add(time.Hour)},
		cncConnectedNetworks: map[string]sets.Set[string]{},
		cncLister: &fakeCNCLister{
			cncs: map[string]*networkconnectv1.ClusterNetworkConnect{
				cnc.Name: cnc,
			},
		},
	}

	g.Expect(nc.syncAllCNCs()).To(gomega.Succeed())

	fakeController.Lock()
	reconciles := append([]string(nil), fakeController.Reconciles...)
	fakeController.Unlock()
	g.Expect(reconciles).To(gomega.ContainElements("Reconcile:"+keyA, "Reconcile:"+keyB))
}

func TestOnNetworkRefChangeNotifiesNetworkController(t *testing.T) {
	tests := []struct {
		name                 string
		notifyActive         bool
		nodeHasNetworkActive bool
	}{
		{
			name:                 "active notification with no refs",
			notifyActive:         true,
			nodeHasNetworkActive: false,
		},
		{
			name:                 "inactive notification with refs",
			notifyActive:         false,
			nodeHasNetworkActive: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			err := config.PrepareTestConfig()
			g.Expect(err).ToNot(gomega.HaveOccurred())
			config.OVNKubernetesFeature.EnableNetworkSegmentation = true
			config.OVNKubernetesFeature.EnableMultiNetwork = true
			config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true

			// Build fake NAD with UDN owner reference and overlay topology.
			netConf := &ovncnitypes.NetConf{
				NetConf: cnitypes.NetConf{
					Name: "udn-net",
					Type: "ovn-k8s-cni-overlay",
				},
				Topology: types.Layer3Topology,
				Role:     types.NetworkRolePrimary,
				NADName:  "ns1/primary",
			}
			nad, err := ovntesting.BuildNAD("primary", "ns1", netConf)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			nad.OwnerReferences = []metav1.OwnerReference{{
				Kind:       "UserDefinedNetwork",
				Name:       "udn",
				Controller: ptrTo(true),
			}}

			nadLister := &fakeNADLister{
				nads: map[string]*nettypes.NetworkAttachmentDefinition{
					"primary": nad,
				},
			}
			nodeName := "node1"

			tcm := &testControllerManager{
				controllers: map[string]NetworkController{},
				defaultNetwork: &testNetworkController{
					ReconcilableNetInfo: &util.DefaultNetInfo{},
				},
			}

			nc := &nadController{
				nads:                map[string]string{},
				primaryNADs:         map[string]string{},
				networkController:   newNetworkController("", "", tcm, nil, false),
				networkIDAllocator:  id.NewIDAllocator("NetworkIDs", MaxNetworks),
				tunnelKeysAllocator: id.NewTunnelKeyAllocator("TunnelKeys"),
				nadLister:           nadLister,
			}
			err = nc.networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)
			g.Expect(err).ToNot(gomega.HaveOccurred())

			nadNetwork, err := util.ParseNADInfo(nad)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			networkName := nadNetwork.GetNetworkName()
			mutableNetInfo := util.NewMutableNetInfo(nadNetwork)
			mutableNetInfo.SetNADs(util.GetNADName(nad.Namespace, nad.Name))
			nc.networkController.setNetwork(networkName, mutableNetInfo)
			nc.networkController.nodeHasNetwork = func(_, _ string) bool { return tt.nodeHasNetworkActive }
			var gotNode string
			var gotActive bool
			var callCount int
			testController := &testNetworkController{
				ReconcilableNetInfo: util.NewReconcilableNetInfo(nadNetwork),
				tcm:                 tcm,
				handleRefChange: func(node string, active bool) {
					gotNode = node
					gotActive = active
					callCount++
				},
			}
			nc.networkController.networkControllers[networkName] = &networkControllerState{
				controller: testController,
			}

			// Trigger network ref change.
			nc.OnNetworkRefChange(nodeName, util.GetNADName(nad.Namespace, nad.Name), tt.notifyActive)
			err = nc.networkController.syncNetwork(context.Background(), networkName)
			g.Expect(err).ToNot(gomega.HaveOccurred())

			g.Expect(callCount).To(gomega.Equal(1))
			g.Expect(gotNode).To(gomega.Equal(nodeName))
			g.Expect(gotActive).To(gomega.Equal(tt.nodeHasNetworkActive))
		})
	}
}

func TestOnNetworkRefChangeNotifiesConnectedRemoteNetworkControllers(t *testing.T) {
	tests := []struct {
		name           string
		notifyActive   bool
		directRef      bool
		expectedActive bool
	}{
		{
			name:           "connected networks become active",
			notifyActive:   true,
			directRef:      true,
			expectedActive: true,
		},
		{
			name:           "connected networks become inactive",
			notifyActive:   false,
			directRef:      false,
			expectedActive: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			err := config.PrepareTestConfig()
			g.Expect(err).ToNot(gomega.HaveOccurred())
			config.OVNKubernetesFeature.EnableNetworkSegmentation = true
			config.OVNKubernetesFeature.EnableMultiNetwork = true
			config.OVNKubernetesFeature.EnableDynamicUDNAllocation = true

			keyA := "ns1/nad-a"
			keyB := "ns1/nad-b"
			netConfA := &ovncnitypes.NetConf{
				NetConf: cnitypes.NetConf{
					Name: "net-a",
					Type: "ovn-k8s-cni-overlay",
				},
				Topology: types.Layer3Topology,
				Role:     types.NetworkRolePrimary,
				NADName:  keyA,
			}
			nadA, err := buildNAD("nad-a", "ns1", netConfA)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			nadA.OwnerReferences = []metav1.OwnerReference{{
				Kind:       "UserDefinedNetwork",
				Name:       "udn-a",
				Controller: ptrTo(true),
			}}
			netConfB := &ovncnitypes.NetConf{
				NetConf: cnitypes.NetConf{
					Name: "net-b",
					Type: "ovn-k8s-cni-overlay",
				},
				Topology: types.Layer3Topology,
				Role:     types.NetworkRoleSecondary,
				NADName:  keyB,
			}
			nadB, err := buildNAD("nad-b", "ns1", netConfB)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			nadB.OwnerReferences = []metav1.OwnerReference{{
				Kind:       "UserDefinedNetwork",
				Name:       "udn-b",
				Controller: ptrTo(true),
			}}

			podTracker := &PodTrackerController{
				nodeNADToPodCache: map[string]map[string]map[string]struct{}{},
			}
			if tt.directRef {
				podTracker.nodeNADToPodCache["remote-node"] = map[string]map[string]struct{}{
					keyA: {"ns1/pod-a": {}},
				}
			}

			tcm := &testControllerManager{
				controllers: map[string]NetworkController{},
				defaultNetwork: &testNetworkController{
					ReconcilableNetInfo: &util.DefaultNetInfo{},
				},
			}
			networkController := newNetworkController("", "", tcm, nil, false)
			nc := &nadController{
				filterNADsOnNode:   "local-node",
				podTracker:         podTracker,
				nads:               map[string]string{keyA: "net-a", keyB: "net-b"},
				nadsByNetwork:      map[string]sets.Set[string]{"net-a": sets.New[string](keyA), "net-b": sets.New[string](keyB)},
				dynamicFilterNADs:  map[string]bool{keyA: true, keyB: true},
				primaryNADs:        map[string]string{},
				networkController:  networkController,
				networkIDAllocator: id.NewIDAllocator("NetworkIDs", MaxNetworks),
				nadLister:          &fakeNADLister{nads: map[string]*nettypes.NetworkAttachmentDefinition{nadA.Name: nadA, nadB.Name: nadB}},
				cncConnectedNetworks: map[string]sets.Set[string]{
					"net-a": sets.New[string]("net-b"),
					"net-b": sets.New[string]("net-a"),
				},
			}
			nc.networkController.nodeHasNetwork = nc.NodeHasNetwork
			g.Expect(nc.networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())

			nadNetworkA, err := util.ParseNADInfo(nadA)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			mutableNetInfoA := util.NewMutableNetInfo(nadNetworkA)
			mutableNetInfoA.SetNADs(keyA)
			nc.networkController.setNetwork("net-a", mutableNetInfoA)

			nadNetworkB, err := util.ParseNADInfo(nadB)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			mutableNetInfoB := util.NewMutableNetInfo(nadNetworkB)
			mutableNetInfoB.SetNADs(keyB)
			nc.networkController.setNetwork("net-b", mutableNetInfoB)

			callCount := map[string]int{}
			gotNode := map[string]string{}
			gotActive := map[string]bool{}
			for _, networkName := range []string{"net-a", "net-b"} {
				networkName := networkName
				nadNetwork := nadNetworkA
				if networkName == "net-b" {
					nadNetwork = nadNetworkB
				}
				nc.networkController.networkControllers[networkName] = &networkControllerState{
					controller: &testNetworkController{
						ReconcilableNetInfo: util.NewReconcilableNetInfo(nadNetwork),
						tcm:                 tcm,
						handleRefChange: func(node string, active bool) {
							callCount[networkName]++
							gotNode[networkName] = node
							gotActive[networkName] = active
						},
					},
				}
			}

			nc.OnNetworkRefChange("remote-node", keyA, tt.notifyActive)
			g.Expect(nc.networkController.syncNetwork(context.Background(), "net-a")).To(gomega.Succeed())
			g.Expect(nc.networkController.syncNetwork(context.Background(), "net-b")).To(gomega.Succeed())

			for _, networkName := range []string{"net-a", "net-b"} {
				g.Expect(callCount[networkName]).To(gomega.Equal(1), "network %s", networkName)
				g.Expect(gotNode[networkName]).To(gomega.Equal("remote-node"), "network %s", networkName)
				g.Expect(gotActive[networkName]).To(gomega.Equal(tt.expectedActive), "network %s", networkName)
			}
		})
	}
}

type notFoundNamespaceLister struct {
	notFound sets.Set[string]
}

func (l *notFoundNamespaceLister) List(labels.Selector) ([]*corev1.Namespace, error) {
	return nil, nil
}

func (l *notFoundNamespaceLister) Get(name string) (*corev1.Namespace, error) {
	if l.notFound != nil && l.notFound.Has(name) {
		return nil, apierrors.NewNotFound(corev1.Resource("namespaces"), name)
	}
	return &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{types.RequiredUDNNamespaceLabel: ""},
		},
	}, nil
}

func TestGetActiveNetworkForNamespace_ReturnsNotFoundWhenNamespaceAbsent(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true

	c := &nadController{
		namespaceLister: &notFoundNamespaceLister{
			notFound: sets.New("missing-ns"),
		},
	}

	_, err := c.GetActiveNetworkForNamespace("missing-ns")
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(apierrors.IsNotFound(err)).To(gomega.BeTrue())
}

func TestNetworkChangePatchFailurePreservesPreviousAllocation(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	fakeClient := util.GetOVNClientset().GetClusterManagerClientset()
	c := &nadController{
		nadsByNetwork: map[string]sets.Set[string]{"old-network": sets.New("test/nad")},
		networkController: newNetworkController("", "", &testControllerManager{
			controllers: map[string]NetworkController{},
		}, nil, false),
		networkIDAllocator:  id.NewIDAllocator("NetworkIDs", MaxNetworks),
		tunnelKeysAllocator: id.NewTunnelKeyAllocator("TunnelKeys"),
		nadClient:           fakeClient.NetworkAttchDefClient,
	}
	g.Expect(c.networkIDAllocator.ReserveID(types.DefaultNetworkName, types.DefaultNetworkID)).To(gomega.Succeed())
	g.Expect(c.networkIDAllocator.ReserveID("old-network", 1)).To(gomega.Succeed())
	oldKeys, err := c.tunnelKeysAllocator.AllocateKeys(id.NetworkTunnelKeyOwner("old-network"), 1, 2)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	oldAnnotation, err := util.FormatTunnelKeysAnnotation(oldKeys)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	conf := &ovncnitypes.NetConf{
		NetConf:  cnitypes.NetConf{Name: "new-network", Type: "ovn-k8s-cni-overlay"},
		Topology: types.Layer2Topology,
		Subnets:  "10.1.130.0/24",
		Role:     types.NetworkRolePrimary,
		NADName:  "test/nad",
	}
	nad, err := buildNADWithAnnotations("nad", "test", conf, map[string]string{
		types.OvnNetworkNameAnnotation:       "old-network",
		types.OvnNetworkIDAnnotation:         "1",
		types.OvnNetworkTunnelKeysAnnotation: oldAnnotation,
	})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	_, err = c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("test").Create(context.Background(), nad, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	netInfo, err := util.NewNetInfo(conf)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	newNetwork := util.NewMutableNetInfo(netInfo)
	failPatch := true
	fakeClient.NetworkAttchDefClient.(*nadclientfake.Clientset).PrependReactor("patch", "network-attachment-definitions", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		if failPatch {
			return true, nil, fmt.Errorf("temporary API failure")
		}
		return false, nil, nil
	})

	g.Expect(c.handleNetworkAnnotations(context.Background(), newNetwork, nad, "test/nad", "old-network")).To(gomega.MatchError(gomega.ContainSubstring("temporary API failure")))
	g.Expect(c.networkIDAllocator.GetID("old-network")).To(gomega.Equal(1))
	g.Expect(c.networkIDAllocator.GetID("new-network")).To(gomega.Equal(types.InvalidID))
	g.Expect(c.networkIDAllocator.ReserveID("other", 1)).NotTo(gomega.Succeed())
	g.Expect(c.tunnelKeysAllocator.ReserveKeys("other", oldKeys[1:])).NotTo(gomega.Succeed())
	// Only the newly allocated dynamic key is released after the failed patch.
	g.Expect(c.tunnelKeysAllocator.ReserveKeys("probe", []int{oldKeys[1] + 1})).To(gomega.Succeed())
	c.tunnelKeysAllocator.ReleaseKeys("probe")
	unchanged, err := c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("test").Get(context.Background(), "nad", metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(unchanged.Annotations).To(gomega.Equal(nad.Annotations))

	failPatch = false
	g.Expect(c.handleNetworkAnnotations(context.Background(), newNetwork, nad, "test/nad", "old-network")).To(gomega.Succeed())
	updated, err := c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("test").Get(context.Background(), "nad", metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(updated.Annotations[types.OvnNetworkNameAnnotation]).To(gomega.Equal("new-network"))
	g.Expect(updated.Annotations[types.OvnNetworkIDAnnotation]).To(gomega.Equal(strconv.Itoa(newNetwork.GetNetworkID())))
	g.Expect(c.networkIDAllocator.GetID("old-network")).To(gomega.Equal(types.InvalidID))
	g.Expect(c.networkIDAllocator.ReserveID("other", 1)).To(gomega.Succeed())
	g.Expect(c.tunnelKeysAllocator.ReserveKeys("other", oldKeys[1:])).To(gomega.Succeed())
	g.Expect(c.networkIDAllocator.ReserveID("probe", newNetwork.GetNetworkID())).NotTo(gomega.Succeed())
	g.Expect(c.tunnelKeysAllocator.ReserveKeys("probe", newNetwork.GetTunnelKeys()[1:])).NotTo(gomega.Succeed())
}

func TestSyncNADPatchFailureCleansAllocations(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", retry), func(t *testing.T) {
			g := gomega.NewWithT(t)
			nadController, fakeClient := newClusterNADTestController(t)

			nadNs := "test"
			nadName := "nad_1"
			nadKey := nadNs + "/" + nadName
			netConf := primaryLayer2NADConfig(nadKey)
			// A NAD can retain CM-written allocations while a non-OVN config is
			// skipped at startup, then return to OVN with a different network name.
			annotations := map[string]string{
				types.OvnNetworkNameAnnotation:       "previous-network",
				types.OvnNetworkIDAnnotation:         "1",
				types.OvnNetworkTunnelKeysAnnotation: "[16711684,16715790]",
			}
			nad, err := buildNADWithAnnotations(nadName, nadNs, netConf, annotations)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			_, err = nadController.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(nadNs).Create(context.Background(), nad, metav1.CreateOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			failPatch := true
			fakeClient.NetworkAttchDefClient.(*nadclientfake.Clientset).PrependReactor("patch", "network-attachment-definitions", func(_ k8stesting.Action) (bool, runtime.Object, error) {
				if failPatch {
					return true, nil, fmt.Errorf("temporary API failure")
				}
				return false, nil, nil
			})
			g.Expect(nadController.syncNAD(context.Background(), nadKey, nad)).To(gomega.MatchError(gomega.ContainSubstring("temporary API failure")))
			g.Expect(nadController.networkIDAllocator.GetID(netConf.Name)).To(gomega.Equal(types.InvalidID))
			g.Expect(nadController.nads).NotTo(gomega.HaveKey(nadKey))
			unchanged, err := nadController.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(nadNs).Get(context.Background(), nadName, metav1.GetOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(unchanged.Annotations).To(gomega.Equal(nad.Annotations))
			g.Expect(nadController.tunnelKeysAllocator.ReserveKeys("probe", []int{16715790})).To(gomega.Succeed())
			nadController.tunnelKeysAllocator.ReleaseKeys("probe")

			var repairedKeys []int
			if retry {
				failPatch = false
				g.Expect(nadController.syncNAD(context.Background(), nadKey, nad)).To(gomega.Succeed())
				updated, getErr := nadController.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(nadNs).Get(context.Background(), nadName, metav1.GetOptions{})
				g.Expect(getErr).NotTo(gomega.HaveOccurred())
				repairedKeys, err = util.ParseTunnelKeysAnnotation(updated.Annotations[types.OvnNetworkTunnelKeysAnnotation])
				g.Expect(err).NotTo(gomega.HaveOccurred())
				networkID := nadController.networkIDAllocator.GetID(netConf.Name)
				g.Expect(repairedKeys).To(gomega.HaveLen(2))
				g.Expect(repairedKeys[0]).To(gomega.Equal(16711683 + networkID))
				g.Expect(nadController.tunnelKeysAllocator.ReserveKeys("probe", repairedKeys[1:])).NotTo(gomega.Succeed())
				g.Expect(nadController.syncNAD(context.Background(), nadKey, updated)).To(gomega.Succeed())
			}

			// A delete before retry has no cached network; rollback must already have freed its reservations.
			g.Expect(nadController.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(nadNs).Delete(context.Background(), nadName, metav1.DeleteOptions{})).To(gomega.Succeed())
			g.Expect(nadController.syncNAD(context.Background(), nadKey, nil)).To(gomega.Succeed())
			g.Expect(nadController.networkIDAllocator.GetID(netConf.Name)).To(gomega.Equal(types.InvalidID))
			g.Expect(nadController.networkIDAllocator.ReserveID("other", 1)).To(gomega.Succeed())
			g.Expect(nadController.tunnelKeysAllocator.ReserveKeys("other", []int{16715790})).To(gomega.Succeed())
			if len(repairedKeys) > 0 && repairedKeys[1] != 16715790 {
				g.Expect(nadController.tunnelKeysAllocator.ReserveKeys("retry-probe", repairedKeys[1:])).To(gomega.Succeed())
			}
		})
	}
}

func TestSyncNADConfigChangeUpdatesTunnelKeyCount(t *testing.T) {
	g := gomega.NewWithT(t)
	c, client := newClusterNADTestController(t)
	conf := primaryLayer2NADConfig("test/nad")
	nad, err := buildNADWithAnnotations("nad", "test", conf, nil)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	_, err = client.NetworkAttchDefClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("test").Create(context.Background(), nad, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(c.syncNAD(context.Background(), "test/nad", nad)).To(gomega.Succeed())
	current, err := c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("test").Get(context.Background(), "nad", metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	oldKeys, err := util.ParseTunnelKeysAnnotation(current.Annotations[types.OvnNetworkTunnelKeysAnnotation])
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(oldKeys).To(gomega.HaveLen(2))
	failPatch := true
	client.NetworkAttchDefClient.(*nadclientfake.Clientset).PrependReactor("patch", "network-attachment-definitions", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		if failPatch {
			return true, nil, fmt.Errorf("temporary API failure")
		}
		return false, nil, nil
	})
	// Only the configuration changes; cluster-manager's annotations stay intact.
	conf.Role = types.NetworkRoleSecondary
	changed, err := buildNADWithAnnotations("nad", "test", conf, current.Annotations)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	_, err = c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("test").Update(context.Background(), changed, metav1.UpdateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(c.syncNAD(context.Background(), "test/nad", changed)).To(gomega.HaveOccurred())
	g.Expect(c.tunnelKeysAllocator.ReserveKeys("probe", oldKeys[1:])).NotTo(gomega.Succeed())
	failPatch = false
	g.Expect(c.syncNAD(context.Background(), "test/nad", changed)).To(gomega.Succeed())
	secondary, err := c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("test").Get(context.Background(), "nad", metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	secondaryKeys, parseErr := util.ParseTunnelKeysAnnotation(secondary.Annotations[types.OvnNetworkTunnelKeysAnnotation])
	g.Expect(parseErr).NotTo(gomega.HaveOccurred())
	g.Expect(secondaryKeys).To(gomega.BeEmpty())
	g.Expect(c.tunnelKeysAllocator.ReserveKeys("probe", oldKeys[1:])).To(gomega.Succeed())
	c.tunnelKeysAllocator.ReleaseKeys("probe")
	conf.Role = types.NetworkRolePrimary
	changed, err = buildNADWithAnnotations("nad", "test", conf, secondary.Annotations)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	_, err = c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("test").Update(context.Background(), changed, metav1.UpdateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(c.syncNAD(context.Background(), "test/nad", changed)).To(gomega.Succeed())
	primary, err := c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("test").Get(context.Background(), "nad", metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	keys, err := util.ParseTunnelKeysAnnotation(primary.Annotations[types.OvnNetworkTunnelKeysAnnotation])
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(keys).To(gomega.HaveLen(2))
	g.Expect(keys[0]).To(gomega.Equal(16711683 + c.networkIDAllocator.GetID(conf.Name)))
	g.Expect(c.tunnelKeysAllocator.ReserveKeys("probe", keys[1:])).NotTo(gomega.Succeed())
}

func TestSyncNADPatchFailurePreservesSharedNetworkTunnelKeys(t *testing.T) {
	g := gomega.NewWithT(t)
	c, client := newClusterNADTestController(t)
	conf := primaryLayer2NADConfig("first/nad")
	first, err := buildNADWithAnnotations("nad", "first", conf, nil)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	_, err = c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("first").Create(context.Background(), first, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(c.syncNAD(context.Background(), "first/nad", first)).To(gomega.Succeed())
	saved, err := c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("first").Get(context.Background(), "nad", metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	keys, err := util.ParseTunnelKeysAnnotation(saved.Annotations[types.OvnNetworkTunnelKeysAnnotation])
	g.Expect(err).NotTo(gomega.HaveOccurred())
	conf.NADName = "second/nad"
	second, err := buildNADWithAnnotations("nad", "second", conf, nil)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	_, err = c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions("second").Create(context.Background(), second, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	client.NetworkAttchDefClient.(*nadclientfake.Clientset).PrependReactor("patch", "network-attachment-definitions", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("temporary API failure")
	})
	g.Expect(c.syncNAD(context.Background(), "second/nad", second)).To(gomega.HaveOccurred())
	g.Expect(c.tunnelKeysAllocator.ReserveKeys("probe", keys[1:])).NotTo(gomega.Succeed())
	g.Expect(c.networkIDAllocator.GetID(conf.Name)).To(gomega.Equal(1))
}

func TestSyncNADPreservesTunnelKeysAfterSharedNetworkRename(t *testing.T) {
	g := gomega.NewWithT(t)
	c, _ := newClusterNADTestController(t)
	oldKeys := []int{16711684, 16715779}
	// A shared network's NAD was renamed in spec.config while CM was stopped.
	// Startup reservation order can retain its keys under the new name while
	// syncAll retains the original network's ID and assigns the renamed one ID 2.
	g.Expect(c.tunnelKeysAllocator.ReserveKeys(id.NetworkTunnelKeyOwner("renamed"), oldKeys)).To(gomega.Succeed())
	g.Expect(c.networkIDAllocator.ReserveID("original", 1)).To(gomega.Succeed())
	g.Expect(c.networkIDAllocator.ReserveID("renamed", 2)).To(gomega.Succeed())
	allocated := map[string][]int{}
	for _, name := range []string{"original", "renamed"} {
		conf := primaryLayer2NADConfig(name + "/nad")
		conf.Name = name
		nad, err := buildNADWithAnnotations("nad", name, conf, map[string]string{
			types.OvnNetworkIDAnnotation:         "1",
			types.OvnNetworkTunnelKeysAnnotation: "[16711684,16715779]",
		})
		g.Expect(err).NotTo(gomega.HaveOccurred())
		_, err = c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(name).Create(context.Background(), nad, metav1.CreateOptions{})
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(c.syncNAD(context.Background(), name+"/nad", nad)).To(gomega.Succeed())
		updated, err := c.nadClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(name).Get(context.Background(), "nad", metav1.GetOptions{})
		g.Expect(err).NotTo(gomega.HaveOccurred())
		allocated[name], err = util.ParseTunnelKeysAnnotation(updated.Annotations[types.OvnNetworkTunnelKeysAnnotation])
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(allocated[name]).To(gomega.HaveLen(2))
		g.Expect(allocated[name][0]).To(gomega.Equal(16711683 + c.networkIDAllocator.GetID(name)))
		g.Expect(c.tunnelKeysAllocator.ReserveKeys("probe", allocated[name][1:])).NotTo(gomega.Succeed())
	}
	g.Expect(allocated["renamed"][1:]).To(gomega.Equal(oldKeys[1:]))
	g.Expect(allocated["original"][1]).NotTo(gomega.Equal(allocated["renamed"][1]))
}
