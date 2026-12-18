// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package egressservice

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	controllerutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	egressserviceapi "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressservice/v1"
	egressservicelisters "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressservice/v1/apis/listers/egressservice/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/healthcheck"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	utilerrors "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/errors"
)

const (
	maxRetries           = 10
	egressSVCLabelPrefix = "egress-service.k8s.ovn.org"
)

// serviceHost represents "reserved" hosts, that is when set on an EgressService they have a special meaning.
type serviceHost string

const (
	// noHost is the key set on services with no allocated node
	noHost serviceHost = types.EgressServiceNoHost

	// noSNATHost is the key set on services with sourceIPBy=Network
	noSNATHost serviceHost = types.EgressServiceNoSNATHost
)

// Controller represents the global egressservice controller
type Controller struct {
	sync.Mutex
	kubeOVN  *kube.KubeOVN
	stopCh   chan struct{}
	wg       *sync.WaitGroup
	services map[string]*svcState  // svc key -> state
	nodes    map[string]*nodeState // node name -> state

	// A map of the services we attempted to allocate but could not.
	// When a node is updated we check this map to see if a service can
	// be allocated on it - if it does we queue the service again.
	// We also check this cache when an ep is added, as the service might
	// got to this cache by having no eps.
	unallocatedServices  map[string]labels.Selector // svc key -> its node selector
	watchFactory         *factory.WatchFactory
	egressServiceLister  egressservicelisters.EgressServiceLister
	egressServiceSynced  cache.InformerSynced
	egressServiceQueue   workqueue.TypedRateLimitingInterface[string]
	servicesSynced       cache.InformerSynced
	endpointSlicesSynced cache.InformerSynced
	nodesQueue           workqueue.TypedRateLimitingInterface[string]
	nodesSynced          cache.InformerSynced

	IsReachable func(nodeName string, mgmtIPs []net.IP, healthClient healthcheck.EgressIPHealthClient) bool // TODO: make a universal cache instead
}

type svcState struct {
	node     string
	selector labels.Selector
	stale    bool
}

type nodeState struct {
	name             string
	labels           map[string]string
	mgmtIPs          []net.IP
	v4MgmtIP         net.IP
	v6MgmtIP         net.IP
	v4InternalNodeIP net.IP
	v6InternalNodeIP net.IP
	healthClient     healthcheck.EgressIPHealthClient
	allocations      map[string]*svcState // svc key -> state
	reachable        bool
	draining         bool
}

func NewController(
	ovnClient *util.OVNClusterManagerClientset,
	wf *factory.WatchFactory,
	isReachable func(nodeName string, mgmtIPs []net.IP, healthClient healthcheck.EgressIPHealthClient) bool) (*Controller, error) {
	klog.Info("Setting up event handlers for Egress Services")

	wg := &sync.WaitGroup{}
	c := &Controller{
		kubeOVN: &kube.KubeOVN{
			Kube:                kube.Kube{KClient: ovnClient.KubeClient},
			EgressServiceClient: ovnClient.EgressServiceClient,
		},
		watchFactory:        wf,
		IsReachable:         isReachable,
		stopCh:              make(chan struct{}),
		wg:                  wg,
		services:            map[string]*svcState{},
		nodes:               map[string]*nodeState{},
		unallocatedServices: map[string]labels.Selector{},
	}

	esInformer := wf.EgressServiceInformer()
	c.egressServiceLister = esInformer.Lister()
	c.egressServiceSynced = esInformer.Informer().HasSynced
	c.egressServiceQueue = workqueue.NewTypedRateLimitingQueueWithConfig(
		controllerutil.DefaultRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "egressservices"},
	)
	_, err := esInformer.Informer().AddEventHandler(factory.WithUpdateHandlingForObjReplace(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.onEgressServiceAdd,
		UpdateFunc: c.onEgressServiceUpdate,
		DeleteFunc: c.onEgressServiceDelete,
	}))
	if err != nil {
		return nil, err
	}

	c.servicesSynced = wf.ServiceInformer().HasSynced
	_, err = wf.ServiceInformer().AddEventHandler(factory.WithUpdateHandlingForObjReplace(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.onServiceAdd,
		UpdateFunc: c.onServiceUpdate,
		DeleteFunc: c.onServiceDelete,
	}))
	if err != nil {
		return nil, err
	}

	c.endpointSlicesSynced = wf.EndpointSliceInformer().HasSynced

	_, err = wf.EndpointSliceInformer().AddEventHandler(factory.WithUpdateHandlingForObjReplace(
		// TODO: Stop ignoring mirrored EndpointSlices and add support for user-defined networks
		util.GetDefaultEndpointSlicesEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    c.onEndpointSliceAdd,
			UpdateFunc: c.onEndpointSliceUpdate,
			DeleteFunc: c.onEndpointSliceDelete,
		})))
	if err != nil {
		return nil, err
	}

	c.nodesSynced = wf.NodeInformer().HasSynced
	c.nodesQueue = workqueue.NewTypedRateLimitingQueueWithConfig(
		controllerutil.DefaultRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "egressservicenodes"},
	)
	_, err = wf.NodeInformer().AddEventHandler(factory.WithUpdateHandlingForObjReplace(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.onNodeAdd,
		UpdateFunc: c.onNodeUpdate,
		DeleteFunc: c.onNodeDelete,
	}))
	if err != nil {
		return nil, err
	}

	return c, nil
}

func (c *Controller) Start(threadiness int) error {
	defer utilruntime.HandleCrash()

	klog.Infof("Starting Egress Services Controller")
	if !util.WaitForInformerCacheSyncWithTimeout("egressservices", c.stopCh, c.egressServiceSynced) {
		return fmt.Errorf("timed out waiting for egress service caches to sync")
	}

	if !util.WaitForInformerCacheSyncWithTimeout("egressservices_services", c.stopCh, c.servicesSynced) {
		return fmt.Errorf("timed out waiting for service caches (for egress services) to sync")
	}

	if !util.WaitForInformerCacheSyncWithTimeout("egressservices_endpointslices", c.stopCh, c.endpointSlicesSynced) {
		return fmt.Errorf("timed out waiting for endpoint slice caches (for egress services) to sync")
	}

	if !util.WaitForInformerCacheSyncWithTimeout("egressservices_nodes", c.stopCh, c.nodesSynced) {
		return fmt.Errorf("timed out waiting for node caches (for egress services) to sync")
	}

	klog.Infof("Repairing Egress Services")
	ctx := context.Background()
	err := c.repair(ctx)
	if err != nil {
		klog.Errorf("Failed to repair Egress Services entries: %v", err)
	}

	for i := 0; i < threadiness; i++ {
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			wait.Until(func() {
				c.runEgressServiceWorker(c.wg)
			}, time.Second, c.stopCh)
		}()
	}

	for i := 0; i < threadiness; i++ {
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			wait.Until(func() {
				c.runNodeWorker(c.wg)
			}, time.Second, c.stopCh)
		}()
	}

	go c.checkNodesReachability()
	return nil
}

func (c *Controller) Stop() {
	klog.Infof("Shutting down Egress Services controller")

	close(c.stopCh)
	c.egressServiceQueue.ShutDown()
	c.nodesQueue.ShutDown()
	c.wg.Wait()
}

// This takes care of building the controller caches
// and syncing stale egress services by removing invalid statuses and node labels.
func (c *Controller) repair(ctx context.Context) error {
	c.Lock()
	defer c.Unlock()

	services, err := c.watchFactory.GetServices()
	if err != nil {
		return err
	}
	allServices := map[string]*corev1.Service{}
	for _, s := range services {
		key, err := cache.MetaNamespaceKeyFunc(s)
		if err != nil {
			klog.Errorf("Failed to read Service key: %v", err)
			continue
		}
		allServices[key] = s
	}

	egressServices, err := c.egressServiceLister.List(labels.Everything())
	if err != nil {
		return err
	}
	for _, es := range egressServices {
		key, err := cache.MetaNamespaceKeyFunc(es)
		if err != nil {
			klog.Errorf("Failed to read EgressService key: %v", err)
			continue
		}

		if es.Spec.SourceIPBy == egressserviceapi.SourceIPNetwork {
			continue
		}

		svc := allServices[key]
		if svc == nil {
			continue
		}

		if !util.ServiceTypeHasLoadBalancer(svc) || len(svc.Status.LoadBalancer.Ingress) == 0 {
			continue
		}

		svcHost := es.Status.Host

		if svcHost == "" {
			continue
		}

		node, err := c.watchFactory.GetNode(svcHost)
		if err != nil {
			klog.Errorf("Node %s could not be retrieved from lister, err: %v", svcHost, err)
			continue
		}
		if !nodeIsReady(node) {
			klog.Infof("Node %s is not ready, it can not be used for egress service %s", svcHost, key)
			continue
		}

		epsNodes, err := c.backendNodesFor(svc)
		if err != nil {
			klog.Errorf("Can't fetch all endpoints for egress service %s, err: %v", key, err)
			continue
		}

		if len(epsNodes) == 0 {
			klog.Infof("Egress service %s has no endpoints", key)
			continue
		}

		nodeSelector := &es.Spec.NodeSelector
		if len(epsNodes) != 0 && svc.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyTypeLocal {
			// If the service is ETP=Local only a node with local eps can be used.
			// We want to verify that the current selected node has a local ep.
			matchEpsNodes := metav1.LabelSelectorRequirement{
				Key:      "kubernetes.io/hostname",
				Operator: metav1.LabelSelectorOpIn,
				Values:   epsNodes,
			}
			nodeSelector = nodeSelector.DeepCopy()
			nodeSelector.MatchExpressions = append(nodeSelector.MatchExpressions, matchEpsNodes)
		}

		selector, err := metav1.LabelSelectorAsSelector(nodeSelector)
		if err != nil {
			klog.Errorf("Node selector %v is invalid for EgressService %s, err: %v", nodeSelector, key, err)
			continue
		}

		if !selector.Matches(labels.Set(node.Labels)) {
			klog.Infof("Node %s does no longer match service %s selectors %s", svcHost, key, selector.String())
			continue
		}

		nodeState, ok := c.nodes[svcHost]
		if !ok {
			nodeState, err = c.nodeStateFor(svcHost)
			if err != nil {
				klog.Errorf("Can't fetch egress service %s node %s state, err: %v", key, svcHost, err)
				continue
			}
		}

		svcState := &svcState{node: svcHost, selector: selector, stale: false}
		nodeState.allocations[key] = svcState
		c.nodes[svcHost] = nodeState
		c.services[key] = svcState
	}

	errorList := []error{}

	// Remove stale host entries from EgressServices without a valid service,
	// set host="ALL" for "SourceIPBy=Network" EgressServices.
	for _, es := range egressServices {
		key, err := cache.MetaNamespaceKeyFunc(es)
		if err != nil {
			klog.Errorf("Failed to read EgressService key: %v", err)
			continue
		}
		if es.Spec.SourceIPBy == egressserviceapi.SourceIPNetwork {
			if es.Status.Host == string(noSNATHost) {
				continue
			}
			err := c.setEgressServiceHost(ctx, es.Namespace, es.Name, string(noSNATHost))
			if err != nil {
				klog.Errorf("Failed to set %s host entry on EgressService %s, err: %v", noSNATHost, key, err)
			}
			continue
		}
		_, found := c.services[key]
		if !found {
			err := c.setEgressServiceHost(ctx, es.Namespace, es.Name, "")
			if err != nil {
				errorList = append(errorList,
					fmt.Errorf("failed to remove stale host entry from EgressService %s, err: %v", key, err))
			}
		}
	}

	// now remove any stale egress service labels on nodes
	nodes, _ := c.watchFactory.GetNodes()
	svcLabelToNode := map[string]string{}
	for key, state := range c.services {
		namespace, name, _ := cache.SplitMetaNamespaceKey(key)
		svcLabelToNode[c.nodeLabelForService(namespace, name)] = state.node
	}

	for _, node := range nodes {
		labelsToRemove := map[string]any{}
		for labelKey := range node.Labels {
			if strings.HasPrefix(labelKey, egressSVCLabelPrefix) && svcLabelToNode[labelKey] != node.Name {
				labelsToRemove[labelKey] = nil // Patching with a nil value results in the delete of the key
			}
		}

		err := c.kubeOVN.SetLabelsOnNode(ctx, node.Name, labelsToRemove)
		if err != nil {
			errorList = append(errorList,
				fmt.Errorf("failed to remove stale labels %v from node %s, err: %v", labelsToRemove, node.Name, err))
		}
	}

	return utilerrors.Join(errorList...)
}

// onEgressServiceAdd queues the EgressService for processing.
func (c *Controller) onEgressServiceAdd(obj interface{}) {
	key, err := cache.MetaNamespaceKeyFunc(obj)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("couldn't get key for object %+v: %v", obj, err))
		return
	}
	c.egressServiceQueue.Add(key)
}

// onEgressServiceUpdate queues the EgressService for processing.
func (c *Controller) onEgressServiceUpdate(oldObj, newObj interface{}) {
	oldEQ := oldObj.(*egressserviceapi.EgressService)
	newEQ := newObj.(*egressserviceapi.EgressService)

	if oldEQ.ResourceVersion == newEQ.ResourceVersion ||
		!newEQ.GetDeletionTimestamp().IsZero() {
		return
	}

	key, err := cache.MetaNamespaceKeyFunc(newObj)
	if err == nil {
		c.egressServiceQueue.Add(key)
	}
}

// onEgressServiceDelete queues the EgressService for processing.
func (c *Controller) onEgressServiceDelete(obj interface{}) {
	key, err := cache.MetaNamespaceKeyFunc(obj)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("couldn't get key for object %+v: %v", obj, err))
		return
	}
	c.egressServiceQueue.Add(key)
}

func (c *Controller) runEgressServiceWorker(wg *sync.WaitGroup) {
	for c.processNextEgressServiceWorkItem(wg) {
	}
}

func (c *Controller) processNextEgressServiceWorkItem(wg *sync.WaitGroup) bool {
	wg.Add(1)
	defer wg.Done()

	key, quit := c.egressServiceQueue.Get()
	if quit {
		return false
	}

	defer c.egressServiceQueue.Done(key)

	ctx := context.Background()
	err := c.syncEgressService(ctx, key)
	if err == nil {
		c.egressServiceQueue.Forget(key)
		return true
	}

	utilruntime.HandleError(fmt.Errorf("%v failed with : %v", key, err))

	if c.egressServiceQueue.NumRequeues(key) < maxRetries {
		c.egressServiceQueue.AddRateLimited(key)
		return true
	}

	c.egressServiceQueue.Forget(key)
	return true
}

func (c *Controller) syncEgressService(ctx context.Context, key string) error {
	c.Lock()
	defer c.Unlock()

	startTime := time.Now()
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return err
	}
	klog.Infof("Processing sync for Egress Service %s/%s", namespace, name)

	defer func() {
		klog.V(4).Infof("Finished syncing Egress Service %s/%s : %v", namespace, name, time.Since(startTime))
	}()

	es, err := c.egressServiceLister.EgressServices(namespace).Get(name)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	svc, err := c.watchFactory.GetService(namespace, name)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	state := c.services[key]
	if es == nil {
		if state == nil {
			// The EgressService was deleted and wasn't configured before.
			// We delete it from the unallocated service cache just in case.
			delete(c.unallocatedServices, key)
			return nil
		}
		// The service is configured but does no longer have the egress service resource,
		// meaning we should clear all of its resources.
		return c.clearServiceResourcesAndRequeue(ctx, key, state, noHost)
	}

	if svc == nil {
		if state == nil {
			// The service object was deleted and was not an allocated egress service.
			// We delete it from the unallocated service cache just in case.
			delete(c.unallocatedServices, key)
			return c.setEgressServiceHost(ctx, namespace, name, "")
		}
		// The service was deleted and was an egress service.
		// We delete all of its relevant resources to avoid leaving stale configuration.
		return c.clearServiceResourcesAndRequeue(ctx, key, state, noHost)
	}

	// At this point the Service has at least one ingress IP and its EgressService != nil.
	// We check if it its sourceIPBy != LoadBalancerIP to determine if we need to clean its resources,
	// set host=ALL and stop processing or not.
	if es.Spec.SourceIPBy == egressserviceapi.SourceIPNetwork {
		hostToSet := noSNATHost
		if config.Gateway.Mode == config.GatewayModeShared {
			klog.Errorf("Using SourceIPBy=Network is not supported on Shared gateway mode. EgressService: %s/%s", namespace, name)
			hostToSet = noHost
		}
		if state == nil {
			// The service does not need SNAT LRPs and was not an allocated egress service.
			// We delete it from the unallocated service cache just in case and set its host
			// to "ALL".
			delete(c.unallocatedServices, key)
			return c.setEgressServiceHost(ctx, namespace, name, string(hostToSet))
		}

		return c.clearServiceResourcesAndRequeue(ctx, key, state, hostToSet)
	}

	// At this point both the EgressService sourceIPBy=LBIP and the Service != nil

	if state != nil && state.stale {
		// The service is marked stale because something failed when trying to delete it.
		// We try to delete it again before doing anything else.
		return c.clearServiceResourcesAndRequeue(ctx, key, state, noHost)
	}

	if state == nil && len(svc.Status.LoadBalancer.Ingress) == 0 {
		// The service wasn't configured before and does not have an ingress ip.
		// we don't need to configure it and make sure it does not have a stale host value or unallocated entry.
		klog.V(4).Infof("EgressService %s/%s does not have an ingress ip, will not attempt configuring it", namespace, name)
		delete(c.unallocatedServices, key)
		return c.setEgressServiceHost(ctx, namespace, name, "")
	}

	if state != nil && len(svc.Status.LoadBalancer.Ingress) == 0 {
		// The service has no ingress ips so it is not considered valid anymore.
		klog.V(4).Infof("EgressService %s/%s does not have an ingress ip anymore, removing its existing configuration", namespace, name)
		return c.clearServiceResourcesAndRequeue(ctx, key, state, noHost)
	}

	epsNodes, err := c.backendNodesFor(svc)
	if err != nil {
		return err
	}

	nodeSelector := &es.Spec.NodeSelector
	// If the service is ETP=Local we'd like to add an additional constraint to the selector
	// that only a node with local eps can be selected. Otherwise new ingress traffic will break.
	if len(epsNodes) != 0 && svc.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyTypeLocal {
		matchEpsNodes := metav1.LabelSelectorRequirement{
			Key:      "kubernetes.io/hostname",
			Operator: metav1.LabelSelectorOpIn,
			Values:   epsNodes,
		}
		nodeSelector = nodeSelector.DeepCopy()
		nodeSelector.MatchExpressions = append(nodeSelector.MatchExpressions, matchEpsNodes)
	}
	selector, err := metav1.LabelSelectorAsSelector(nodeSelector)
	if err != nil {
		return err
	}

	// We don't want to select a node for a service without endpoints to not "waste" an
	// allocation on a node.
	if len(epsNodes) == 0 {
		if state == nil {
			klog.V(4).Infof("EgressService %s/%s does not have any endpoints, will not attempt configuring it", namespace, name)
			c.unallocatedServices[key] = selector
			return c.setEgressServiceHost(ctx, namespace, name, "")
		}
		klog.V(4).Infof("EgressService %s/%s does not have any endpoints, removing its existing configuration", namespace, name)
		c.unallocatedServices[key] = selector
		return c.clearServiceResourcesAndRequeue(ctx, key, state, noHost)
	}

	if state == nil {
		// The service has a valid EgressService and wasn't configured before.
		// This means we need to select a node for it that matches its selector.
		c.unallocatedServices[key] = selector

		node, err := c.selectNodeFor(selector)
		if err != nil {
			return err
		}

		// We found a node - update the caches with the new objects.
		delete(c.unallocatedServices, key)
		newState := &svcState{node: node.name, selector: selector, stale: false}
		c.services[key] = newState
		node.allocations[key] = newState
		c.nodes[node.name] = node
		state = newState
	}

	state.selector = selector
	node := c.nodes[state.node]

	if !state.selector.Matches(labels.Set(node.labels)) {
		// The node no longer matches the selector.
		// We clear its configured resources and requeue it to attempt
		// selecting a new node for it.
		return c.clearServiceResourcesAndRequeue(ctx, key, state, noHost)
	}

	// Node allocation is done - the last step is to label the node and set the status
	// to mark it as the node holding the service.

	err = c.setEgressServiceHost(ctx, namespace, name, state.node) // set the EgressService status, will also override manual changes
	if err != nil {
		return err
	}

	return c.labelNodeForService(ctx, namespace, name, node.name)
}

// Removes the status of an egress service.
// This includes updating the status according to the given host,
// removing the label from the node and updating the caches.
// This also requeues the service after cleaning up to be sure we are not
// missing an event after marking it as stale that should be handled.
// This should only be called with the controller locked.
func (c *Controller) clearServiceResourcesAndRequeue(ctx context.Context, key string, svcState *svcState, host serviceHost) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return err
	}

	svcState.stale = true

	if err := c.setEgressServiceHost(ctx, namespace, name, string(host)); err != nil {
		return err
	}

	nodeState, found := c.nodes[svcState.node]
	if found {
		if err := c.removeNodeServiceLabel(ctx, namespace, name, svcState.node); err != nil {
			return fmt.Errorf("failed to remove svc node label for %s, err: %v", svcState.node, err)
		}
		delete(nodeState.allocations, key)
	}

	delete(c.services, key)
	c.egressServiceQueue.Add(key)
	return nil
}

func (c *Controller) setEgressServiceHost(ctx context.Context, namespace, name, host string) error {
	err := c.kubeOVN.UpdateEgressServiceStatus(ctx, namespace, name, host)
	if err != nil {
		if host != "" {
			return err
		}

		if !apierrors.IsNotFound(err) {
			return err
		}
	}

	// We return nil if either we got no error or the host="" and we got a "resource missing err".
	// This makes stuff easier when cleaning the resources of the service as EgressService deleted
	// and EgressService having an empty host means the same in that context.
	return nil
}
