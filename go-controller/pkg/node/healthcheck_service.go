// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"sync"

	corev1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube/healthcheck"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	utilerrors "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/errors"
)

// initLoadBalancerHealthChecker initializes the health check server for
// ServiceTypeLoadBalancer services

type loadBalancerHealthChecker struct {
	sync.Mutex
	nodeName       string
	server         healthcheck.Server
	services       map[ktypes.NamespacedName]uint16
	endpoints      map[ktypes.NamespacedName]int
	watchFactory   factory.NodeWatchFactory
	networkManager networkmanager.Interface
}

func newLoadBalancerHealthChecker(nodeName string, watchFactory factory.NodeWatchFactory, networkManager networkmanager.Interface) *loadBalancerHealthChecker {
	l := &loadBalancerHealthChecker{
		nodeName:       nodeName,
		services:       make(map[ktypes.NamespacedName]uint16),
		endpoints:      make(map[ktypes.NamespacedName]int),
		watchFactory:   watchFactory,
		networkManager: networkManager,
	}
	l.server = healthcheck.NewServer(nodeName, nil, nil, nil, l.networkAvailable)
	return l
}

func (l *loadBalancerHealthChecker) networkAvailable(namespace string) bool {
	if !config.OVNKubernetesFeature.EnableDynamicUDNAllocation {
		return true
	}
	// Use the same local network lookup as service programming. This retains
	// networks during the deletion grace period and excludes dynamically removed
	// networks even if EndpointSlices still report local ready endpoints.
	network, err := l.networkManager.GetActiveNetworkForNamespace(namespace)
	if err != nil {
		klog.V(5).Infof("Service health check cannot resolve network for namespace %s: %v", namespace, err)
		return false
	}
	return network != nil
}

func (l *loadBalancerHealthChecker) AddService(_ context.Context, svc *corev1.Service) error {
	if svc.Spec.HealthCheckNodePort != 0 {
		l.Lock()
		defer l.Unlock()
		name := ktypes.NamespacedName{Namespace: svc.Namespace, Name: svc.Name}
		l.services[name] = uint16(svc.Spec.HealthCheckNodePort)
		if err := l.server.SyncServices(l.services); err != nil {
			return fmt.Errorf("unable to sync service %v; err: %v", name, err)
		}
		// we can use CDN here and do not care about UDN because we are just looking for a count
		// which will be the same between CDN and UDN
		epSlices, err := l.watchFactory.GetServiceEndpointSlices(svc.Namespace, svc.Name, types.DefaultNetworkName)
		if err != nil {
			return fmt.Errorf("could not fetch endpointslices "+
				"for service %s/%s during health check update service: %v",
				svc.Namespace, svc.Name, err)
		}
		namespacedName := ktypes.NamespacedName{Namespace: svc.Namespace, Name: svc.Name}
		l.endpoints[namespacedName] = l.CountLocalReadyEndpointAddresses(epSlices)
		if err = l.server.SyncEndpoints(l.endpoints); err != nil {
			return fmt.Errorf("unable to sync endpoint slice %v; err: %v", name, err)
		}
	}
	return nil
}

func (l *loadBalancerHealthChecker) UpdateService(ctx context.Context, old, new *corev1.Service) error {
	// if the ETP values have changed between local and cluster,
	// we need to update health checks accordingly
	// HealthCheckNodePort is used only in ETP=local mode
	var err error
	var errors []error
	if old.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyTypeCluster &&
		new.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyTypeLocal {
		if err = l.AddService(ctx, new); err != nil {
			errors = append(errors, err)
		}
	}
	if old.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyTypeLocal &&
		new.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyTypeCluster {
		if err = l.DeleteService(ctx, old); err != nil {
			errors = append(errors, err)
		}
	}
	return utilerrors.Join(errors...)
}

func (l *loadBalancerHealthChecker) DeleteService(_ context.Context, svc *corev1.Service) error {
	if svc.Spec.HealthCheckNodePort != 0 {
		l.Lock()
		defer l.Unlock()
		name := ktypes.NamespacedName{Namespace: svc.Namespace, Name: svc.Name}
		delete(l.services, name)
		delete(l.endpoints, name)
		return l.server.SyncServices(l.services)
	}
	return nil
}

func (l *loadBalancerHealthChecker) SyncServices(_ context.Context, _ []interface{}) error {
	return nil
}

func (l *loadBalancerHealthChecker) SyncEndPointSlices(epSlice *discovery.EndpointSlice) error {
	namespacedName, err := util.ServiceNamespacedNameFromEndpointSlice(epSlice)
	if err != nil {
		return fmt.Errorf("skipping %s/%s: %v", epSlice.Namespace, epSlice.Name, err)
	}
	epSlices, err := l.watchFactory.GetServiceEndpointSlices(epSlice.Namespace, epSlice.Labels[discovery.LabelServiceName], types.DefaultNetworkName)
	if err != nil {
		// should be a rare occurence
		return fmt.Errorf("could not fetch all endpointslices for service %s during health check", namespacedName.String())
	}

	localEndpointAddressCount := l.CountLocalReadyEndpointAddresses(epSlices)
	if len(epSlices) == 0 {
		// let's delete it from cache and wait for the next update;
		// this will show as 0 endpoints for health checks
		delete(l.endpoints, namespacedName)
	} else {
		l.endpoints[namespacedName] = localEndpointAddressCount
	}
	return l.server.SyncEndpoints(l.endpoints)
}

func (l *loadBalancerHealthChecker) AddEndpointSlice(_ context.Context, epSlice *discovery.EndpointSlice) error {
	namespacedName, err := util.ServiceNamespacedNameFromEndpointSlice(epSlice)
	if err != nil {
		return fmt.Errorf("cannot add %s/%s to loadBalancerHealthChecker: %v", epSlice.Namespace, epSlice.Name, err)
	}
	l.Lock()
	defer l.Unlock()
	if _, exists := l.services[namespacedName]; exists {
		return l.SyncEndPointSlices(epSlice)
	}
	return nil
}

func (l *loadBalancerHealthChecker) UpdateEndpointSlice(_ context.Context, _, newEpSlice *discovery.EndpointSlice) error {
	namespacedName, err := util.ServiceNamespacedNameFromEndpointSlice(newEpSlice)
	if err != nil {
		return fmt.Errorf("cannot update %s/%s in loadBalancerHealthChecker: %v",
			newEpSlice.Namespace, newEpSlice.Name, err)
	}
	l.Lock()
	defer l.Unlock()
	if _, exists := l.services[namespacedName]; exists {
		return l.SyncEndPointSlices(newEpSlice)
	}
	return nil
}

func (l *loadBalancerHealthChecker) DeleteEndpointSlice(_ context.Context, epSlice *discovery.EndpointSlice) error {
	l.Lock()
	defer l.Unlock()
	return l.SyncEndPointSlices(epSlice)
}

// CountLocalReadyEndpointAddresses returns the number of IP addresses from ready
// endpoints that are local to the node for a service. This is used to determine the
// response to LB health checks for services with externalTrafficPolicy=local. We consider
// the ready field for health checks and the serving field for setting up services and endpoints,
// so that we can steer traffic to a local terminating endpoint (ready=false, serving=true, terminating=true),
// while responding negatively to its service health checks, giving time to LBs to update their
// cache of available nodes.
func (l *loadBalancerHealthChecker) CountLocalReadyEndpointAddresses(endpointSlices []*discovery.EndpointSlice) int {
	localEndpointAddresses := sets.NewString()
	for _, endpointSlice := range endpointSlices {
		for _, endpoint := range endpointSlice.Endpoints {
			isLocal := endpoint.NodeName != nil && *endpoint.NodeName == l.nodeName
			if util.IsEndpointReady(endpoint) && isLocal {
				localEndpointAddresses.Insert(endpoint.Addresses...)
			}
		}
	}
	return len(localEndpointAddresses)
}
