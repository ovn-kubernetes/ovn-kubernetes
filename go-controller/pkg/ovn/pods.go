// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync/atomic"
	"time"

	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	corev1 "k8s.io/api/core/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	hotypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/hybrid-overlay/pkg/types"
	ipallocator "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/allocator/ip"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kubevirt"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	libovsdbutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/metrics"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	logicalswitchmanager "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/logical_switch_manager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	utilerrors "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/errors"
)

func (oc *DefaultNetworkController) syncPods(ctx context.Context, pods []interface{}) error {
	orderedPods, err := logicalswitchmanager.SortPodsForIPAM(pods)
	if err != nil {
		return err
	}

	// get the list of logical switch ports (equivalent to pods). Reserve all existing Pod IPs to
	// avoid subsequent new Pods getting the same duplicate Pod IP.
	//
	// TBD: Before this succeeds, add Pod handler should not continue to allocate IPs for the new Pods.
	expectedLogicalPorts := make(map[string]bool)
	vms := make(map[ktypes.NamespacedName]bool)
	switchesNotFound := make(map[string]bool)
	for _, pod := range orderedPods {
		if err := ctx.Err(); err != nil {
			return err
		}
		expectedLogicalPortName := ""
		var annotations *util.PodAnnotation
		if kubevirt.IsPodLiveMigratable(pod) {
			vms, expectedLogicalPortName, annotations, err = oc.allocateSyncMigratablePodIPsOnZone(ctx, vms, pod)
			if err != nil {
				return err
			}
		} else if oc.isPodScheduledOnLocalNode(pod) {
			if switchesNotFound[pod.Spec.NodeName] {
				klog.Warningf("Cannot allocate IPs for %s/%s, node was not found after 30 seconds", pod.Namespace, pod.Name)
				continue
			}
			expectedLogicalPortName, annotations, err = oc.allocateSyncPodsIPs(ctx, pod)

			if errors.Is(err, errNodeNotFound) {
				klog.Warningf("Cannot allocate IPs for %s/%s, node was not found after 30 seconds", pod.Namespace, pod.Name)
				switchesNotFound[pod.Spec.NodeName] = true
				continue
			}
			if err != nil {
				return err
			}
		} else {
			continue
		}

		if annotations == nil {
			continue
		}

		if expectedLogicalPortName != "" {
			expectedLogicalPorts[expectedLogicalPortName] = true
		}

		// only update annotations for pods belonging to my zone
		if oc.isPodScheduledOnLocalNode(pod) {
			// delete the outdated hybrid overlay subnet route if it exists
			newRoutes := []util.PodRoute{}
			// HO is IPv4 only
			ipv4Subnets := util.MatchAllIPNetFamily(false, oc.lsManager.GetSwitchSubnets(pod.Spec.NodeName))
			for _, route := range annotations.Routes {
				if !util.IsNodeHybridOverlayIfAddr(route.NextHop, ipv4Subnets) {
					newRoutes = append(newRoutes, route)
				}
			}

			syncPodAnnotations := false

			// checking the length because cannot compare the slices directly and if routes are removed
			// the length will be different
			if len(annotations.Routes) != len(newRoutes) {
				annotations.Routes = newRoutes
				syncPodAnnotations = true
			}
			// the ovn pod annotation role field is mandatory for default pod network, update old pods
			// it it's missing
			if util.IsNetworkSegmentationSupportEnabled() {
				if annotations.Role == "" {
					// Hardcode directly to primary since we don't support primary role networks at namespaces with
					// pods in it, do not make sense to call GetNetworkRole here.
					annotations.Role = types.NetworkRolePrimary
					syncPodAnnotations = true
				}
			}
			if syncPodAnnotations {
				err = oc.updatePodAnnotationWithRetry(ctx, pod, annotations, types.DefaultNetworkName)
				if err != nil {
					return fmt.Errorf("failed to set annotation on pod %s: %v", pod.Name, err)
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// all pods present before ovn-kube startup have been processed
	atomic.StoreUint32(&oc.allInitialPodsProcessed, 1)

	if config.HybridOverlay.Enabled {
		// allocate all previously annoted hybridOverlay Distributed Router IP addresses. Allocation needs to happen here
		// before a Pod Add event can be processed and be allocated a previously assigned hybridOverlay Distributed Router IP address.
		// we do not support manually setting the hybrid overlay DRIP address
		node, err := oc.GetLocalNode()
		if err != nil {
			return err
		}
		// Allocation also happens during Add/Update Node events. Allocate any address
		// retained from a previous run before pod events can claim it.
		if _, ok := node.Annotations[hotypes.HybridOverlayDRIP]; ok {
			if err := oc.allocateHybridOverlayDRIP(ctx, node); err != nil {
				return fmt.Errorf("cannot allocate hybridOverlay DRIP on node %s (%v)", node.Name, err)
			}
		}
	}
	if err := kubevirt.SyncVirtualMachines(ctx, oc.nbClient, vms, types.DefaultNetworkControllerName); err != nil {
		return fmt.Errorf("failed syncing running virtual machines: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	return oc.deleteStaleLogicalSwitchPorts(ctx, expectedLogicalPorts)
}

func (oc *DefaultNetworkController) deleteLogicalPort(ctx context.Context, pod *corev1.Pod, portInfo *lpInfo) error {
	podDesc := pod.Namespace + "/" + pod.Name
	klog.Infof("Deleting pod: %s", podDesc)

	if pod.Spec.HostNetwork {
		return nil
	}

	pInfo, err := oc.deletePodLogicalPort(ctx, pod, portInfo, types.DefaultNetworkName)
	if err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	// delete open port ACLs for UDN pods
	if util.IsNetworkSegmentationSupportEnabled() {
		// safe to call for non-UDN pods
		err = oc.setUDNPodOpenPorts(pod, "")
		if err != nil {
			return fmt.Errorf("failed to cleanup UDN pod %s/%s open ports: %w", pod.Namespace, pod.Name, err)
		}
	}

	if pInfo == nil {
		return nil
	}

	// A newer target on this node can reuse the same SNAT. Keep the ownership
	// check, networking deletion and IP release serialized with its setup.
	return kubevirt.WithLiveMigrationVMLock(ctx, pod, func() error {
		key := ktypes.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}
		if len(pInfo.ips) == 0 {
			return nil
		}
		if !kubevirt.IsPodLiveMigratable(pod) {
			canCleanup, err := oc.canCleanupPodIPResources(pod, pInfo.logicalSwitch, pInfo.ips)
			if err != nil || !canCleanup {
				return err
			}
			if err := oc.deletePodSNATAndRoutes(ctx, key, pInfo.logicalSwitch, pInfo.ips); err != nil {
				return err
			}
			return oc.releasePodIPs(pod, types.DefaultNetworkName, pInfo)
		}

		podLister := oc.watchFactory.PodCoreInformer().Lister()
		failedTarget, sharedSNAT, err := kubevirt.GetFailedLiveMigrationTargetCleanup(podLister, pod)
		if err != nil {
			return err
		}
		// A failed target skipped at startup may have no reservation. Keep
		// a separate owner across retries so cleanup cannot free a VM's IP.
		cleanupOwner := "cleanup/" + string(pod.UID)
		vmOwner := oc.podIPOwner(pod, types.DefaultNetworkName)
		var cleanupIPs []*net.IPNet
		for _, ip := range pInfo.ips {
			address := []*net.IPNet{ip}
			sw, local := oc.lsManager.GetSubnetName(address)
			if sharedSNAT.Has(ip.IP.String()) {
				if local {
					oc.lsManager.TransferIP(sw, cleanupOwner, vmOwner, ip.IP)
				}
				continue
			}
			if failedTarget && !local {
				// There is no local reservation to check. The source on another
				// node can still use this IP, but a different VM may have reused it.
				other, err := findPodWithIPAddresses(oc.watchFactory, oc.GetNetInfo(), []net.IP{ip.IP}, vmOwner,
					oc.getNetworkNameForNADKeyFunc())
				if err != nil {
					return err
				}
				if other == nil {
					cleanupIPs = append(cleanupIPs, ip)
				}
				continue
			}
			// The two address families can have different owners after subnet reuse.
			canCleanup, err := oc.canCleanupPodIPResources(pod, pInfo.logicalSwitch, address)
			if err != nil {
				return err
			}
			if !canCleanup {
				switch {
				case local && oc.lsManager.OwnsIPs(sw, cleanupOwner, address):
					// Finish a previous cleanup attempt even if the source is gone.
				case !failedTarget:
					continue
				case !oc.lsManager.OwnsIPs(sw, vmOwner, address):
					err := oc.lsManager.AllocateIPs(sw, cleanupOwner, address)
					if errors.Is(err, ipallocator.ErrAllocatedByOther) {
						continue
					}
					if err != nil {
						return fmt.Errorf("cannot reserve %s for cleanup of pod %s: %w", ip.IP, podDesc, err)
					}
				}
			}
			cleanupIPs = append(cleanupIPs, ip)
		}
		if len(cleanupIPs) == 0 {
			return ctx.Err()
		}
		if err := oc.deletePodSNATAndRoutes(ctx, key, pInfo.logicalSwitch, cleanupIPs); err != nil {
			return err
		}

		// SNAT is node-local, but a launcher on any node can inherit the IP.
		// Recheck after OVN cleanup since the VM lock does not block informer updates.
		unused, err := kubevirt.UnsharedVMIPs(podLister, pod, cleanupIPs)
		if err != nil {
			return err
		}
		var errs []error
		for _, ip := range cleanupIPs {
			address := []*net.IPNet{ip}
			sw, local := oc.lsManager.GetSubnetName(address)
			if !local {
				continue
			}
			if !slices.Contains(unused, ip) {
				oc.lsManager.TransferIP(sw, cleanupOwner, vmOwner, ip.IP)
				continue
			}
			owner := vmOwner
			if oc.lsManager.OwnsIPs(sw, cleanupOwner, address) {
				owner = cleanupOwner
			}
			if err := oc.lsManager.ReleaseIPs(sw, owner, address); err != nil {
				errs = append(errs, err)
			}
		}
		return utilerrors.Join(errs...)
	})
}

// SNAT and gateway routes are independent. Try both on failure, but leave
// unfinished work and the IP reservation for retry on cancellation.
func (oc *DefaultNetworkController) deletePodSNATAndRoutes(ctx context.Context, key ktypes.NamespacedName, switchName string, ips []*net.IPNet) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var errs []error
	if config.Gateway.DisableSNATMultipleGWs {
		if err := oc.deletePodSNAT(ctx, switchName, nil, ips); err != nil {
			errs = append(errs, fmt.Errorf("cannot delete GR SNAT for pod %s: %w", key, err))
		}
	}
	if ctx.Err() == nil {
		if err := oc.deleteGWRoutesForPod(ctx, key, ips); err != nil {
			errs = append(errs, fmt.Errorf("cannot delete gateway routes for pod %s: %w", key, err))
		}
	}
	err := utilerrors.Join(errs...)
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		return utilerrors.Join(err, ctxErr)
	}
	return err
}

// canCleanupPodIPResources protects IP-keyed SNAT and route teardown. Owner-aware
// IP release alone cannot prevent deletion of another pod's networking.
func (oc *DefaultNetworkController) canCleanupPodIPResources(pod *corev1.Pod, switchName string, ips []*net.IPNet) (bool, error) {
	if len(ips) == 0 {
		return true, nil
	}
	if kubevirt.IsPodLiveMigratable(pod) {
		unused, err := kubevirt.UnsharedVMIPs(oc.watchFactory.PodCoreInformer().Lister(), pod, ips)
		if err != nil || len(unused) != len(ips) {
			return false, err
		}
		var local bool
		switchName, local = oc.lsManager.GetSubnetName(ips)
		if !local {
			// A migrated VM can still need route cleanup after its source
			// subnet left this zone. There is no local allocator to consult.
			var addresses []net.IP
			for _, ip := range ips {
				addresses = append(addresses, ip.IP)
			}
			other, err := findPodWithIPAddresses(oc.watchFactory, oc.GetNetInfo(), addresses, "",
				oc.getNetworkNameForNADKeyFunc())
			return other == nil, err
		}
		ips = oc.lsManager.FilterIPsForSwitch(switchName, ips)
	}
	return oc.lsManager.OwnsIPs(switchName, oc.podIPOwner(pod, types.DefaultNetworkName), ips), nil
}

func (oc *DefaultNetworkController) addLogicalPort(ctx context.Context, pod *corev1.Pod) (bool, error) {
	_, policyReconciled, err := oc.addLogicalPortWithAnnotation(ctx, pod)
	return policyReconciled, err
}

func (oc *DefaultNetworkController) addLogicalPortWithAnnotation(ctx context.Context, pod *corev1.Pod) (podAnnotation *util.PodAnnotation, policyReconciled bool, err error) {
	// If a node does node have an assigned hostsubnet don't wait for the logical switch to appear
	switchName := pod.Spec.NodeName
	if oc.lsManager.IsNonHostSubnetSwitch(switchName) {
		return nil, false, nil
	}

	_, networkMap, err := util.GetDefaultPodNADToNetworkMapping(pod)
	if err != nil {
		// multus won't add this Pod if this fails, should never happen
		return nil, false, fmt.Errorf("error getting default-network's network-attachment for pod %s/%s: %v", pod.Namespace, pod.Name, err)
	}
	// for default network, networkMap either is empty or contains only one network selection element
	if len(networkMap) > 1 {
		return nil, false, fmt.Errorf("more than one NAD requested on default network for pod %s/%s", pod.Namespace, pod.Name)
	}

	var network *nadapi.NetworkSelectionElement
	for _, network = range networkMap {
		break
	}

	var libovsdbExecuteTime time.Duration
	var lsp *nbdb.LogicalSwitchPort
	var ops []ovsdb.Operation
	var openPortsErr error
	var newlyCreatedPort bool
	// Keep track of how long syncs take.
	start := time.Now()
	defer func() {
		klog.Infof("[%s/%s] addLogicalPort took %v, libovsdb time %v",
			pod.Namespace, pod.Name, time.Since(start), libovsdbExecuteTime)
	}()

	nadKey := types.DefaultNetworkName
	ops, lsp, podAnnotation, newlyCreatedPort, err = oc.addLogicalPortToNetwork(ctx, pod, nadKey, network, nil)
	if err != nil {
		return nil, false, err
	}

	// If default network is not primary, update secondaryPods port group to isolate default network
	networkRole, err := oc.GetNetworkRole(pod)
	if err != nil {
		return nil, false, err
	}
	if networkRole == types.NetworkRoleInfrastructure && util.IsNetworkSegmentationSupportEnabled() {
		pgName := libovsdbutil.GetPortGroupName(oc.getSecondaryPodsPortGroupDbIDs())
		if ops, err = libovsdbops.AddPortsToPortGroupOps(oc.nbClient, ops, pgName, lsp.UUID); err != nil {
			return nil, false, err
		}
		// set open ports for UDN pods, use function without transact, since lsp is not created yet.
		ops, openPortsErr, err = oc.setUDNPodOpenPortsOps(pod.Namespace+"/"+pod.Name, pod.Annotations, lsp.Name, ops)
		if err != nil {
			return nil, false, fmt.Errorf("failed to set UDN pod %s/%s open ports: %w", pod.Namespace, pod.Name, utilerrors.Join(openPortsErr, err))
		}
	}

	// Ensure namespace port group membership before pod setup succeeds.
	ops, err = oc.addPodToNamespacePortGroupOps(ops, pod.Namespace, lsp.UUID)
	if err != nil {
		return nil, false, err
	}

	// Build and commit VM SNATs under the same lock as failed-target cleanup.
	// Annotation allocation above takes this lock separately, before this step.
	err = kubevirt.WithLiveMigrationVMLock(ctx, pod, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if config.Gateway.DisableSNATMultipleGWs {
			// External gateway routes and their per-pod SNAT removal are managed
			// by the AdminPolicyBasedExternalRoute controller.
			snatOps, err := oc.AddPodSNATOps(pod.Spec.NodeName, podAnnotation.IPs)
			if err != nil {
				return err
			}
			ops = append(ops, snatOps...)
		}

		recordOps, txOkCallBack, _, err := oc.AddConfigDurationRecord("pod", pod.Namespace, pod.Name)
		if err != nil {
			klog.Errorf("Config duration recorder: %v", err)
		}
		ops = append(ops, recordOps...)

		transactStart := time.Now()
		policyReconciled, err = oc.transactPodLogicalPort(ctx, pod, nadKey, switchName, lsp, podAnnotation, ops)
		libovsdbExecuteTime = time.Since(transactStart)
		if err != nil {
			return err
		}
		txOkCallBack()
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if openPortsErr != nil {
		// Setup and retries commit fail-closed ACLs just like updates.
		oc.recordPodErrorEvent(pod, openPortsErr)
	}
	oc.podRecorder.AddLSP(pod.UID, oc.GetNetInfo())

	if oc.onLogicalPortCacheAdd != nil {
		oc.onLogicalPortCacheAdd(pod, types.DefaultNetworkName)
	}

	if kubevirt.IsPodLiveMigratable(pod) {
		if err := oc.ensureDHCP(ctx, pod, podAnnotation, lsp); err != nil {
			return nil, false, fmt.Errorf("failed configuring DHCP for default network at pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
	}

	// observe the pod creation latency metric for newly created pods only
	if newlyCreatedPort {
		metrics.RecordPodCreated(pod, oc.GetNetInfo())
	}
	return podAnnotation, policyReconciled, nil
}

func (oc *DefaultNetworkController) allocateSyncPodsIPs(ctx context.Context, pod *corev1.Pod) (string, *util.PodAnnotation, error) {
	annotations, err := util.UnmarshalPodAnnotation(pod.Annotations, types.DefaultNetworkName)
	if err != nil {
		return "", nil, nil
	}
	expectedLogicalPortName, err := oc.allocatePodIPsOnSwitch(ctx, pod, annotations.IPs, oc.GetNetworkName(), oc.GetNetworkScopedSwitchName(pod.Spec.NodeName))
	if err != nil {
		return "", nil, err
	}
	return expectedLogicalPortName, annotations, nil
}

func (oc *DefaultNetworkController) allocateSyncMigratablePodIPsOnZone(ctx context.Context, vms map[ktypes.NamespacedName]bool, pod *corev1.Pod) (map[ktypes.NamespacedName]bool, string, *util.PodAnnotation, error) {
	vmKey, expectedLogicalPortName, podAnnotation, err := kubevirt.AllocateSyncMigratablePodIPsOnZone(oc.watchFactory, oc.lsManager, oc.GetNetworkName(), pod,
		func(pod *corev1.Pod, ips []*net.IPNet, nadKey, switchName string) (string, error) {
			return oc.allocatePodIPsOnSwitch(ctx, pod, ips, nadKey, switchName)
		})
	if err != nil {
		return nil, "", nil, err
	}

	// If there is a vmKey this VM is not stale so it should be in sync
	isLocalPod := oc.isPodScheduledOnLocalNode(pod)
	if vmKey != nil {
		vms[*vmKey] = isLocalPod
	}

	// For remote pods we the logical switch port is not present so
	// empty expectedLogicalPortName is returned
	if !isLocalPod {
		expectedLogicalPortName = ""
	}

	return vms, expectedLogicalPortName, podAnnotation, nil
}
