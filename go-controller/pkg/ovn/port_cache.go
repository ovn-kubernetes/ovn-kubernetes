// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"fmt"
	"net"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

type PortCache struct {
	sync.RWMutex
	stopChan <-chan struct{}

	// cache of logical port info (lpInfo). The first key is podName, in the form of
	// podNamespace/podName; the second key is the NAD key associated with specific port info
	cache map[string]map[string]*lpInfo
}

type lpInfo struct {
	name   string
	uuid   string
	podUID ktypes.UID
	// Network controller that wrote this applied cache entry.
	appliedNetworkName string
	logicalSwitch      string
	ips                []*net.IPNet
	mac                net.HardwareAddr
	// Last open-port annotation whose ACL update or removal succeeded.
	udnOpenPorts string
	// needsReconcile keeps a partially programmed port eligible for setup
	// retries without losing the addresses and UUID needed for teardown.
	needsReconcile bool
	// ipamOnly records a bootstrap reservation without evidence of an LSP.
	// Teardown releases these addresses without deleting a port by name.
	ipamOnly bool
	// A nonzero expiration marks a port retained for delete handlers.
	expires time.Time
}

func cloneLPInfo(info *lpInfo) *lpInfo {
	if info == nil {
		return nil
	}

	cloned := *info
	if info.mac != nil {
		cloned.mac = append(net.HardwareAddr(nil), info.mac...)
	}
	if info.ips != nil {
		cloned.ips = make([]*net.IPNet, len(info.ips))
		for i, ipNet := range info.ips {
			if ipNet == nil {
				continue
			}
			clonedIPNet := *ipNet
			if ipNet.IP != nil {
				clonedIPNet.IP = append(net.IP(nil), ipNet.IP...)
			}
			if ipNet.Mask != nil {
				clonedIPNet.Mask = append(net.IPMask(nil), ipNet.Mask...)
			}
			cloned.ips[i] = &clonedIPNet
		}
	}
	return &cloned
}

func NewPortCache(stopChan <-chan struct{}) *PortCache {
	return &PortCache{
		stopChan: stopChan,
		cache:    make(map[string]map[string]*lpInfo),
	}
}

func (c *PortCache) get(pod *corev1.Pod, nadKey string) (*lpInfo, error) {
	var logicalPort string

	podName := fmt.Sprintf("%s/%s", pod.Namespace, pod.Name)
	if nadKey == types.DefaultNetworkName {
		logicalPort = util.GetLogicalPortName(pod.Namespace, pod.Name)
	} else {
		logicalPort = util.GetUserDefinedNetworkLogicalPortName(pod.Namespace, pod.Name, nadKey)
	}
	c.RLock()
	defer c.RUnlock()
	if infoMap, ok := c.cache[podName]; ok {
		if info, ok := infoMap[nadKey]; ok {
			return cloneLPInfo(info), nil
		}
	}
	return nil, fmt.Errorf("logical port %s (NAD key %s) for pod %s not found in cache",
		logicalPort, nadKey, podName)
}

func (c *PortCache) getAll(pod *corev1.Pod) (map[string]*lpInfo, error) {
	podName := fmt.Sprintf("%s/%s", pod.Namespace, pod.Name)
	c.RLock()
	defer c.RUnlock()
	if infoMap, ok := c.cache[podName]; ok {
		// Return an independent applied-state snapshot. In particular, cache
		// expiration must not mutate state retained by delete retries.
		lpInfoMap := make(map[string]*lpInfo, len(infoMap))
		for k, v := range infoMap {
			lpInfoMap[k] = cloneLPInfo(v)
		}
		return lpInfoMap, nil
	}
	return nil, fmt.Errorf("logical port cache for pod %s not found", podName)
}

func (info *lpInfo) activeFor(pod *corev1.Pod, network string) bool {
	return info.podUID == pod.UID && info.appliedNetworkName == network && info.expires.IsZero()
}

// copyActivePorts overlays live ports on the last applied and partial snapshots.
// The cache is shared by all networks and may already hold a replacement pod.
func (c *PortCache) copyActivePorts(pod *corev1.Pod, network string, ports map[string]*lpInfo) {
	c.RLock()
	defer c.RUnlock()
	for nadKey, info := range c.cache[pod.Namespace+"/"+pod.Name] {
		if info.activeFor(pod, network) {
			ports[nadKey] = cloneLPInfo(info)
		}
	}
}

// activePortUUIDs returns the unexpired attachments for this pod instance on one network.
func (c *PortCache) activePortUUIDs(pod *corev1.Pod, network string) map[string]string {
	c.RLock()
	defer c.RUnlock()
	var ports map[string]string
	for _, info := range c.cache[pod.Namespace+"/"+pod.Name] {
		if !info.activeFor(pod, network) {
			continue
		}
		if ports == nil {
			ports = map[string]string{}
		}
		ports[info.name] = info.uuid
	}
	return ports
}

// Add inserts a pod's logical port into the cache.
func (c *PortCache) Add(pod *corev1.Pod, logicalSwitch, nadKey, appliedNetworkName, uuid string, mac net.HardwareAddr, ips []*net.IPNet) {
	_ = c.add(pod, logicalSwitch, nadKey, appliedNetworkName, uuid, mac, ips)
}

// add stores applied port state for a pod NAD key.
func (c *PortCache) add(pod *corev1.Pod, logicalSwitch, nadKey, appliedNetworkName, uuid string, mac net.HardwareAddr, ips []*net.IPNet) *lpInfo {
	var logicalPort string

	podName := fmt.Sprintf("%s/%s", pod.Namespace, pod.Name)
	if nadKey == types.DefaultNetworkName {
		logicalPort = util.GetLogicalPortName(pod.Namespace, pod.Name)
	} else {
		logicalPort = util.GetUserDefinedNetworkLogicalPortName(pod.Namespace, pod.Name, nadKey)
	}
	portInfo := cloneLPInfo(&lpInfo{
		podUID:             pod.UID,
		logicalSwitch:      logicalSwitch,
		name:               logicalPort,
		uuid:               uuid,
		appliedNetworkName: appliedNetworkName,
		ips:                ips,
		mac:                mac,
		udnOpenPorts:       pod.Annotations[util.UDNOpenPortsAnnotationName],
	})
	klog.V(5).Infof("port-cache(%s): added port %+v with IP: %s and MAC: %s",
		logicalPort, portInfo, portInfo.ips, portInfo.mac)
	c.store(podName, nadKey, portInfo)
	return portInfo
}

func (c *PortCache) store(podName, nadKey string, info *lpInfo) {
	c.Lock()
	defer c.Unlock()
	if c.cache[podName] == nil {
		c.cache[podName] = map[string]*lpInfo{}
	}
	c.cache[podName][nadKey] = cloneLPInfo(info)
}

// updateUDNOpenPorts records a successful open-port ACL update.
func (c *PortCache) updateUDNOpenPorts(pod *corev1.Pod, annotation string) error {
	c.Lock()
	defer c.Unlock()
	podName := pod.Namespace + "/" + pod.Name
	info := c.cache[podName][types.DefaultNetworkName]
	if info == nil {
		return fmt.Errorf("default-network port for pod %s not found in cache", podName)
	}
	info.udnOpenPorts = annotation
	return nil
}

// markPodForReconcile retains partial port state while forcing setup to run
// again. A subsequent successful add replaces the entry and clears the flag.
func (c *PortCache) markPodForReconcile(pod *corev1.Pod, networkName string) {
	c.Lock()
	defer c.Unlock()
	for _, info := range c.cache[pod.Namespace+"/"+pod.Name] {
		if info.podUID == pod.UID && info.appliedNetworkName == networkName {
			info.needsReconcile = true
		}
	}
}

// removeAllForNetwork clears applied port state for a cleaned-up network.
func (c *PortCache) removeAllForNetwork(networkName string) {
	c.Lock()
	defer c.Unlock()
	for podName, infoMap := range c.cache {
		for nadKey, info := range infoMap {
			if info.appliedNetworkName != networkName {
				continue
			}
			klog.V(5).Infof("port-cache(%s): removing port for cleaned up network %s", info.name, networkName)
			delete(infoMap, nadKey)
		}
		if len(infoMap) == 0 {
			delete(c.cache, podName)
		}
	}
}

func (c *PortCache) remove(pod *corev1.Pod, nadKey, networkName string) {
	var logicalPort string

	podName := fmt.Sprintf("%s/%s", pod.Namespace, pod.Name)
	if nadKey == types.DefaultNetworkName {
		logicalPort = util.GetLogicalPortName(pod.Namespace, pod.Name)
	} else {
		logicalPort = util.GetUserDefinedNetworkLogicalPortName(pod.Namespace, pod.Name, nadKey)
	}

	c.Lock()
	defer c.Unlock()
	infoMap, ok := c.cache[podName]
	if !ok {
		klog.V(5).Infof("port-cache(%s): port not found in cache or already marked for removal", logicalPort)
		return
	}
	info, ok := infoMap[nadKey]
	if !ok || !info.activeFor(pod, networkName) {
		klog.V(5).Infof("port-cache(%s): port not found in cache or already marked for removal", logicalPort)
		return
	}
	info.expires = time.Now().Add(time.Minute)
	klog.V(5).Infof("port-cache(%s): scheduling port for removal at %v", logicalPort, info.expires)

	// Removal must be deferred, since some handlers
	// may run after the main pod handler and look for items in the cache
	// on delete events.
	go func() {
		select {
		case <-time.After(time.Minute):
			c.Lock()
			defer c.Unlock()
			// remove the port info if its expiration time has elapsed.
			// This makes sure that we don't prematurely remove a port
			// that was deleted and re-added before the timer expires.
			infoMap, ok := c.cache[podName]
			if ok {
				if info, ok := infoMap[nadKey]; ok && !info.expires.IsZero() {
					if time.Now().After(info.expires) {
						klog.V(5).Infof("port-cache(%s): removing port", logicalPort)
						delete(infoMap, nadKey)
						if len(infoMap) == 0 {
							delete(c.cache, podName)
						}
					}
				}
			}
		case <-c.stopChan:
			break
		}
	}()
}
