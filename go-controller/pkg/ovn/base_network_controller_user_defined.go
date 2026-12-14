// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"time"

	mnpapi "github.com/k8snetworkplumbingwg/multi-networkpolicy/pkg/apis/k8s.cni.cncf.io/v1beta1"
	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	utilnet "k8s.io/utils/net"
	"k8s.io/utils/ptr"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	ipallocator "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/allocator/ip"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	nodecontroller "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controllers/node"
	podcontroller "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controllers/pod"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/generator/udn"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kubevirt"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	libovsdbutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/metrics"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	addressset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/address_set"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/addresssetmanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/controller/udnenabledsvc"
	logicalswitchmanager "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/logical_switch_manager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	utilerrors "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/errors"
)

func (bsnc *BaseUserDefinedNetworkController) getPortInfoForUserDefinedNetwork(pod *corev1.Pod) map[string]*lpInfo {
	if util.PodWantsHostNetwork(pod) {
		return nil
	}
	portInfoMap, _ := bsnc.logicalPortCache.getAll(pod)
	if len(portInfoMap) == 0 {
		return nil
	}

	networkPortInfoMap := map[string]*lpInfo{}
	for nadKey, portInfo := range portInfoMap {
		if portInfo != nil && portInfo.appliedNetworkName == bsnc.GetNetworkName() {
			networkPortInfoMap[nadKey] = portInfo
		}
	}
	if len(networkPortInfoMap) == 0 {
		return nil
	}
	return networkPortInfoMap
}

// getReplacementPod returns the pod that replaced the given pod, if any.
// A replacement has the same namespace/name but a different UID.
func (bsnc *BaseUserDefinedNetworkController) getReplacementPod(pod *corev1.Pod) (*corev1.Pod, error) {
	currentPod, err := bsnc.watchFactory.GetPod(pod.Namespace, pod.Name)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get current pod %s/%s while deleting UID %s: %w",
			pod.Namespace, pod.Name, pod.UID, err)
	}
	if currentPod.UID == pod.UID {
		return nil, nil
	}
	return currentPod, nil
}

// reconcileNetworkPolicyPortGroupsAfterDelete updates policy membership after
// pod deletion. If a replacement exists, reconcile its membership rather than
// deleting everything under the shared namespace/name. This preserves the
// replacement's protection while removing old membership it does not need.
func (bsnc *BaseUserDefinedNetworkController) reconcileNetworkPolicyPortGroupsAfterDelete(ctx context.Context, pod, replacementPod *corev1.Pod) error {
	if replacementPod != nil {
		return bsnc.reconcileNetworkPolicyPortGroupsWithPortCheck(ctx, replacementPod, false)
	}
	return bsnc.deletePodNetworkPolicyMembership(ctx, pod)
}

// getPodPortInfoFromNBDB discovers applied pod ports owned by this network. A
// replacement pod reuses the port names, so iface-id-ver identifies its ports
// and protects them from stale cleanup. All UDN pod ports have this UID option.
// The returned port map contains only ports that are safe to delete.
// A failure to query NBDB returns nil maps. Errors resolving individual rows
// are aggregated with the non-nil partial maps so callers can clean up safely
// classified ports while retaining a retry for the unresolved rows.
func (bsnc *BaseUserDefinedNetworkController) getPodPortInfoFromNBDB(
	ctx context.Context, pod, replacementPod *corev1.Pod,
	lookupNADKeys sets.Set[string],
) (map[string]*lpInfo, map[string]*nbdb.LogicalSwitchPort, error) {

	podNameSuffix := "_" + util.GetLogicalPortName(pod.Namespace, pod.Name)
	matchesPod := func(lsp *nbdb.LogicalSwitchPort) bool {
		return lsp.ExternalIDs["pod"] == "true" &&
			lsp.ExternalIDs["namespace"] == pod.Namespace &&
			lsp.ExternalIDs[types.NetworkExternalID] == bsnc.GetNetworkName() &&
			strings.HasSuffix(lsp.Name, podNameSuffix)
	}

	var lsps []*nbdb.LogicalSwitchPort
	portSwitches := map[string]string{}
	if lookupNADKeys == nil {
		switchName, err := bsnc.getExpectedSwitchName(pod)
		if err != nil {
			return nil, nil, err
		}
		switchNames := sets.New(switchName)
		if replacementPod != nil && util.PodScheduled(replacementPod) {
			// A same-name replacement can be scheduled on another node's L3 switch.
			replacementSwitch, err := bsnc.getExpectedSwitchName(replacementPod)
			if err != nil {
				return nil, nil, err
			}
			switchNames.Insert(replacementSwitch)
		}
		// Use the discovery index without recovering ports from unrelated switches.
		candidates, err := libovsdbops.FindLogicalSwitchPortsByNamespaceAndNetwork(ctx, bsnc.nbClient, pod.Namespace, bsnc.GetNetworkName())
		if err != nil {
			return nil, nil, fmt.Errorf("failed to find OVN pod ports for pod %s/%s on network %s: %w",
				pod.Namespace, pod.Name, bsnc.GetNetworkName(), err)
		}
		podPorts := make(map[string]*nbdb.LogicalSwitchPort)
		for _, lsp := range candidates {
			if matchesPod(lsp) {
				podPorts[lsp.UUID] = lsp
			}
		}
		if len(podPorts) == 0 {
			return map[string]*lpInfo{}, map[string]*nbdb.LogicalSwitchPort{}, nil
		}
		for switchName := range switchNames {
			ls, err := libovsdbops.GetLogicalSwitchWithContext(ctx, bsnc.nbClient, &nbdb.LogicalSwitch{Name: switchName})
			if errors.Is(err, libovsdbclient.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, nil, fmt.Errorf("failed to find switch %s while recovering pod ports: %w", switchName, err)
			}
			for _, uuid := range ls.Ports {
				if lsp, found := podPorts[uuid]; found {
					lsps = append(lsps, lsp)
					portSwitches[lsp.UUID] = switchName
				}
			}
		}
	} else {
		lsps = make([]*nbdb.LogicalSwitchPort, 0, lookupNADKeys.Len())
		for nadKey := range lookupNADKeys {
			lspName := bsnc.GetLogicalPortName(pod, nadKey)
			lsp, err := libovsdbops.GetLogicalSwitchPortWithContext(ctx, bsnc.nbClient, &nbdb.LogicalSwitchPort{Name: lspName})
			if errors.Is(err, libovsdbclient.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, nil, fmt.Errorf("failed to find OVN pod port %s for pod %s/%s on network %s: %w",
					lspName, pod.Namespace, pod.Name, bsnc.GetNetworkName(), err)
			}
			if matchesPod(lsp) {
				lsps = append(lsps, lsp)
			}
		}
	}

	portInfoMap := map[string]*lpInfo{}
	protectedLSPs := map[string]*nbdb.LogicalSwitchPort{}
	var rowErrors []error
	for _, lsp := range lsps {
		if lsp.ExternalIDs["pod"] != "true" || !strings.HasSuffix(lsp.Name, podNameSuffix) {
			continue
		}
		nadKey := lsp.ExternalIDs[types.NADExternalID]
		if nadKey == "" {
			rowErrors = append(rowErrors, fmt.Errorf("OVN pod port %s for pod %s/%s on network %s has no NAD external ID",
				lsp.Name, pod.Namespace, pod.Name, bsnc.GetNetworkName()))
			continue
		}
		expectedPortName := bsnc.GetLogicalPortName(pod, nadKey)
		if lsp.Name != expectedPortName {
			rowErrors = append(rowErrors, fmt.Errorf("OVN pod port %s for pod %s/%s on network %s does not match expected port name %s for NAD %s",
				lsp.Name, pod.Namespace, pod.Name, bsnc.GetNetworkName(), expectedPortName, nadKey))
			continue
		}

		ifaceIDVer := lsp.Options["iface-id-ver"]
		if replacementPod != nil {
			currentPodUID := string(replacementPod.UID)
			currentOwned := currentPodUID != "" && ifaceIDVer == currentPodUID
			if currentOwned {
				if staleLSP, found := portInfoMap[nadKey]; found {
					delete(portInfoMap, nadKey)
					rowErrors = append(rowErrors, fmt.Errorf("found both replacement-owned OVN pod port %s and stale OVN pod port %s for pod %s/%s on NAD %s",
						lsp.Name, staleLSP.name, pod.Namespace, pod.Name, nadKey))
				}
				if protectedLSP, found := protectedLSPs[nadKey]; found {
					rowErrors = append(rowErrors, fmt.Errorf("found multiple replacement-owned OVN pod ports %s and %s for pod %s/%s on NAD %s",
						protectedLSP.Name, lsp.Name, pod.Namespace, pod.Name, nadKey))
					continue
				}
				protectedLSPs[nadKey] = lsp
				continue
			}
		}

		switchName, found := portSwitches[lsp.UUID]
		if !found {
			portUUID, discoveredSwitch, err := bsnc.lookupPortUUIDAndSwitchName(lsp.Name)
			if err != nil {
				rowErrors = append(rowErrors, fmt.Errorf("failed to locate logical switch for OVN pod port %s: %w", lsp.Name, err))
				continue
			}
			if portUUID != lsp.UUID {
				rowErrors = append(rowErrors, fmt.Errorf("OVN pod port %s changed UUID while discovering applied state: found %s, expected %s", lsp.Name, portUUID, lsp.UUID))
				continue
			}
			switchName = discoveredSwitch
		}

		mac, ips, err := bsnc.getPortAddresses(switchName, lsp)
		if err != nil {
			// A stale UUID is enough to remove an older pod's port. Only
			// the owning pod's annotation can identify addresses to release.
			if ifaceIDVer == string(pod.UID) {
				annotation, annotationErr := util.UnmarshalPodAnnotation(pod.Annotations, nadKey)
				if annotationErr != nil {
					rowErrors = append(rowErrors, fmt.Errorf("failed to recover addresses for port %s: %w", lsp.Name, utilerrors.Join(err, annotationErr)))
					continue
				}
				mac, ips = annotation.MAC, annotation.IPs
			}
		} else if bsnc.allocatesPodAnnotation() && bsnc.doesNetworkRequireIPAM() {
			_, rawIPs, err := libovsdbutil.ExtractPortAddresses(lsp)
			if err != nil {
				rowErrors = append(rowErrors, fmt.Errorf("failed to extract addresses from OVN pod port %s: %w", lsp.Name, err))
				continue
			}
			if len(ips) != len(rawIPs) {
				// Node or zone cleanup can remove the logical-switch allocator before
				// this stale LSP is discovered. Keep every durable address for the
				// collision check and delete recovery; IPAM lookup/release is keyed by
				// the IP itself, so a host mask is a safe fallback when the original
				// subnet is no longer available.
				maskedIPs := make(map[string]*net.IPNet, len(ips))
				for _, ipNet := range ips {
					if ipNet != nil {
						maskedIPs[ipNet.IP.String()] = ipNet
					}
				}
				restoredIPs := make([]*net.IPNet, 0, len(rawIPs))
				for _, rawIP := range rawIPs {
					if ipNet, ok := maskedIPs[rawIP.String()]; ok {
						restoredIPs = append(restoredIPs, ipNet)
						continue
					}
					restoredIPs = append(restoredIPs, &net.IPNet{
						IP:   append(net.IP(nil), rawIP...),
						Mask: util.GetIPFullMask(rawIP),
					})
				}
				klog.Warningf("Restored %d of %d subnet masks for stale OVN pod port %s; using host masks for missing allocator state",
					len(ips), len(rawIPs), lsp.Name)
				ips = restoredIPs
			}
		}
		if protectedLSP, found := protectedLSPs[nadKey]; found {
			rowErrors = append(rowErrors, fmt.Errorf("found both stale OVN pod port %s and replacement-owned OVN pod port %s for pod %s/%s on NAD %s",
				lsp.Name, protectedLSP.Name, pod.Namespace, pod.Name, nadKey))
			continue
		}
		if _, found := portInfoMap[nadKey]; found {
			rowErrors = append(rowErrors, fmt.Errorf("found multiple OVN pod ports for pod %s/%s on NAD %s", pod.Namespace, pod.Name, nadKey))
			continue
		}
		portInfoMap[nadKey] = &lpInfo{
			name:               lsp.Name,
			uuid:               lsp.UUID,
			appliedNetworkName: bsnc.GetNetworkName(),
			logicalSwitch:      switchName,
			ips:                ips,
			mac:                mac,
		}
	}

	return portInfoMap, protectedLSPs, utilerrors.Join(rowErrors...)
}

// releaseStaleCachedPodIPsForReplacement releases IPAM state retained only by
// an old delete snapshot while preserving every address used by the protected
// replacement LSP. It never mutates or deletes replacement-owned OVN/cache
// state. LSM ownership checks also preserve addresses acquired by any other pod.
func (bsnc *BaseUserDefinedNetworkController) releaseStaleCachedPodIPsForReplacement(
	deletedPod *corev1.Pod,
	nadKey string,
	stalePortInfo *lpInfo,
	protectedLSP *nbdb.LogicalSwitchPort,
) error {
	if !bsnc.allocatesPodAnnotation() || !bsnc.doesNetworkRequireIPAM() || stalePortInfo == nil || len(stalePortInfo.ips) == 0 {
		return nil
	}

	_, protectedIPs, err := libovsdbutil.ExtractPortAddresses(protectedLSP)
	if err != nil {
		return fmt.Errorf("failed to extract addresses from replacement-owned OVN pod port %s: %w", protectedLSP.Name, err)
	}
	if len(protectedIPs) == 0 {
		return fmt.Errorf("replacement-owned OVN pod port %s has no addresses while stale IPAM state remains for NAD %s",
			protectedLSP.Name, nadKey)
	}

	protectedIPStrings := sets.New[string]()
	for _, protectedIP := range protectedIPs {
		protectedIPStrings.Insert(protectedIP.String())
	}
	staleIPs := make([]*net.IPNet, 0, len(stalePortInfo.ips))
	for _, staleIP := range stalePortInfo.ips {
		if staleIP == nil || protectedIPStrings.Has(staleIP.IP.String()) {
			continue
		}
		staleIPs = append(staleIPs, staleIP)
	}
	if len(staleIPs) == 0 {
		return nil
	}

	staleIPInfo := cloneLPInfo(stalePortInfo)
	staleIPInfo.ips = staleIPs
	if err := bsnc.releasePodIPs(deletedPod, nadKey, staleIPInfo); err != nil {
		return fmt.Errorf("failed to release stale replacement IPs for NAD %s: %w", nadKey, err)
	}
	return nil
}

// SyncPods restores live ports and reservations and identifies pods with no state to clean up.
func (bsnc *BaseUserDefinedNetworkController) SyncPods(ctx context.Context, pods []*corev1.Pod) (sets.Set[apitypes.UID], error) {
	if err := bsnc.syncPodsForUserDefinedNetwork(ctx, podsToInterfaces(pods)); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Skip teardown discovery for bootstrap pods with no port, reservation
	// or annotation on this network.
	ports, err := libovsdbops.FindLogicalSwitchPortsWithContext(ctx, bsnc.nbClient, func(lsp *nbdb.LogicalSwitchPort) bool {
		return lsp.ExternalIDs["pod"] == "true" && lsp.ExternalIDs[types.NetworkExternalID] == bsnc.GetNetworkName()
	})
	if err != nil {
		return nil, err
	}
	// A replacement reuses the port name. Keep the pod key even when
	// the port still belongs to the previous UID.
	portPods := sets.New[string]()
	for _, port := range ports {
		if _, suffix, ok := strings.Cut(port.Name, "_"); ok {
			portPods.Insert(suffix)
		}
	}
	emptyPods := sets.New[apitypes.UID]()
	for _, pod := range pods {
		if portPods.Has(util.GetLogicalPortName(pod.Namespace, pod.Name)) ||
			len(bsnc.podPortsForReconcile(pod, nil)) != 0 {
			continue
		}
		annotations, err := util.UnmarshalPodAnnotationAllNetworks(pod.Annotations)
		if err != nil {
			continue
		}
		hasAttachment := false
		for nadKey := range annotations {
			if nadKey == types.DefaultNetworkName {
				continue
			}
			networkName := bsnc.networkManager.GetNetworkNameForNADKey(nadKey)
			if networkName == "" || networkName == bsnc.GetNetworkName() {
				// An annotation can reserve IPAM during sync even without an LSP.
				hasAttachment = true
				break
			}
		}
		if !hasAttachment {
			emptyPods.Insert(pod.UID)
		}
	}
	return emptyPods, nil
}

// GetPodState returns the retained applied state used to reconcile pod on this network.
func (bsnc *BaseUserDefinedNetworkController) GetPodState(pod *corev1.Pod) interface{} {
	// Avoid returning a typed-nil map as applied state.
	if portInfoMap := bsnc.getPortInfoForUserDefinedNetwork(pod); portInfoMap != nil {
		return portInfoMap
	}
	return nil
}

// PodExpectedOnNetwork includes live secondary interfaces removed from the pod's selection.
func (bsnc *BaseUserDefinedNetworkController) PodExpectedOnNetwork(pod *corev1.Pod) (bool, error) {
	if util.PodCompleted(pod) {
		return false, nil
	}
	on, _, err := bsnc.podNetworkSelectionForUserDefinedNetwork(pod)
	if err != nil {
		var configErr *podcontroller.PodConfigurationError
		if errors.As(err, &configErr) {
			return true, nil
		}
		return false, err
	}
	if on || bsnc.IsPrimaryNetwork() {
		return on, nil
	}
	retained, err := bsnc.liveAppliedPodPortNADs(pod, bsnc.podPortsForReconcile(pod, nil), nil)
	return retained.Len() > 0, err
}

// liveAppliedPodPortNADs finds deselected attachments still present on this
// network. NAD reassignment must still retire the old network's state.
func (bsnc *BaseUserDefinedNetworkController) liveAppliedPodPortNADs(pod *corev1.Pod,
	applied map[string]*lpInfo, selected sets.Set[string],
) (sets.Set[string], error) {
	retained := sets.New[string]()
	if !util.PodScheduled(pod) || !bsnc.hasPodLogicalPort(pod) || !bsnc.podExpectedInLogicalCache(pod) {
		return retained, nil
	}
	for nadKey, info := range applied {
		if selected.Has(nadKey) {
			continue
		}
		nadName, _, err := util.GetNadFromIndexedNADKey(nadKey)
		if err != nil {
			return nil, fmt.Errorf("invalid applied NAD key %q for pod %s/%s: %w", nadKey, pod.Namespace, pod.Name, err)
		}
		// A deleted NAD can leave its interface attached. Only a mapping
		// to another network confirms reassignment.
		network := bsnc.networkManager.GetNetworkNameForNADKey(nadName)
		if network != "" && network != bsnc.GetNetworkName() {
			continue
		}
		// Removing a selection does not unplug its interface. Keep the
		// applied port and its reservation until the port is actually gone.
		port := &nbdb.LogicalSwitchPort{UUID: info.uuid}
		if info.ipamOnly {
			port.Name = bsnc.GetLogicalPortName(pod, nadKey)
		}
		lsp, err := libovsdbops.GetLogicalSwitchPort(bsnc.nbClient, port)
		if err != nil {
			if errors.Is(err, libovsdbclient.ErrNotFound) {
				continue
			}
			return nil, err
		}
		if info.ipamOnly || network == "" {
			if lsp.Options["iface-id-ver"] != string(pod.UID) {
				continue
			}
			sw, err := libovsdbops.GetLogicalSwitch(bsnc.nbClient, &nbdb.LogicalSwitch{Name: info.logicalSwitch})
			if err != nil {
				return nil, err
			}
			if !slices.Contains(sw.Ports, lsp.UUID) {
				continue
			}
		}
		retained.Insert(nadKey)
	}
	return retained, nil
}

// podPortsForReconcile includes side effects of failed attempts without
// advancing the shared controller's last successfully applied pod snapshot.
func (bsnc *BaseUserDefinedNetworkController) podPortsForReconcile(pod *corev1.Pod, applied map[string]*lpInfo) map[string]*lpInfo {
	ports := make(map[string]*lpInfo)
	network := bsnc.GetNetworkName()
	merge := func(entries map[string]*lpInfo) {
		for nadKey, info := range entries {
			if info == nil || info.appliedNetworkName != network || info.podUID != pod.UID {
				continue
			}
			ports[nadKey] = cloneLPInfo(info)
		}
	}
	merge(applied)
	if pending, ok := bsnc.incompletePodPorts.Load(podReconcileKey(pod)); ok {
		merge(pending.(map[string]*lpInfo))
	}
	bsnc.logicalPortCache.copyActivePorts(pod, network, ports)
	return ports
}

func (bsnc *BaseUserDefinedNetworkController) finishPodReconcile(pod *corev1.Pod) {
	bsnc.incompletePodPorts.Delete(podReconcileKey(pod))
}

func (bsnc *BaseUserDefinedNetworkController) rememberIncompletePodPorts(pod *corev1.Pod, applied map[string]*lpInfo) {
	ports := bsnc.podPortsForReconcile(pod, applied)
	if len(ports) != 0 {
		bsnc.incompletePodPorts.Store(podReconcileKey(pod), ports)
	}
}

// ReconcilePod makes the pod's state on this network match its current desired state.
func (bsnc *BaseUserDefinedNetworkController) ReconcilePod(ctx context.Context, oldPod, newPod *corev1.Pod, lastState interface{}) (state interface{}, reconcileErr error) {
	var appliedPortInfoMap map[string]*lpInfo
	if lastState != nil {
		var ok bool
		appliedPortInfoMap, ok = lastState.(map[string]*lpInfo)
		if !ok {
			return nil, fmt.Errorf("pod reconcile for network %s expected map[string]*lpInfo cache state but got %T", bsnc.GetNetworkName(), lastState)
		}
	}
	pod := newPod
	if pod == nil {
		pod = oldPod
	}
	appliedPortInfoMap = bsnc.podPortsForReconcile(pod, appliedPortInfoMap)
	defer func() {
		if reconcileErr != nil {
			bsnc.rememberIncompletePodPorts(pod, appliedPortInfoMap)
		}
	}()
	if newPod == nil {
		if err := bsnc.removePodForUserDefinedNetwork(ctx, oldPod, appliedPortInfoMap); err != nil {
			return nil, fmt.Errorf("failed to tear down pod %s/%s on network %s: %w",
				oldPod.Namespace, oldPod.Name, bsnc.GetNetworkName(), err)
		}
		bsnc.finishPodReconcile(oldPod)
		return nil, nil
	}

	desiredPortNADs, err := bsnc.desiredPodPortNADs(newPod)
	if err != nil {
		return nil, err
	}
	retainedPortNADs, err := bsnc.liveAppliedPodPortNADs(newPod, appliedPortInfoMap, desiredPortNADs)
	if err != nil {
		return nil, err
	}
	desiredPortNADs.Insert(retainedPortNADs.UnsortedList()...)

	appliedPod := oldPod
	if appliedPod == nil {
		appliedPod = newPod
	}
	if err := bsnc.removeStalePodPortsForUserDefinedNetwork(ctx, appliedPod, appliedPortInfoMap, desiredPortNADs); err != nil {
		return nil, err
	}

	// Until the first successful reconcile, keep retrying the add-style path
	// even if a failed attempt partially populated local caches.
	addPort := oldPod == nil || bsnc.shouldEnsurePodForUserDefinedNetwork(newPod)
	policyReconciled, err := bsnc.ensurePodForUserDefinedNetwork(ctx, newPod, addPort)
	if err != nil {
		err = fmt.Errorf("failed to ensure pod %s/%s on network %s: %w",
			newPod.Namespace, newPod.Name, bsnc.GetNetworkName(), err)
	} else if !policyReconciled {
		if err = bsnc.reconcileNetworkPolicyPortGroups(ctx, newPod); err != nil {
			err = fmt.Errorf("failed to reconcile policy membership for pod %s/%s on network %s: %w",
				newPod.Namespace, newPod.Name, bsnc.GetNetworkName(), err)
		}
	}
	if err != nil {
		if addPort {
			bsnc.logicalPortCache.markPodForReconcile(newPod, bsnc.GetNetworkName())
		}
		return nil, err
	}
	ports := bsnc.podPortsForReconcile(newPod, appliedPortInfoMap)
	for nadKey := range ports {
		if !desiredPortNADs.Has(nadKey) {
			delete(ports, nadKey)
		}
	}
	bsnc.finishPodReconcile(newPod)
	if len(ports) == 0 {
		return nil, nil
	}
	return ports, nil
}

// desiredPodPortNADs returns the desired LSP keys in this zone. Network
// relevance is intentionally resolved first: when attachment state is
// malformed, applied ports must be preserved rather than mistaken for stale
// state. A relevant remote or no-host-subnet pod has an empty desired LSP set
// but still proceeds through the ensure path for policy and KubeVirt state.
func (bsnc *BaseUserDefinedNetworkController) desiredPodPortNADs(pod *corev1.Pod) (sets.Set[string], error) {
	desiredPortNADs := sets.New[string]()
	on, networkMap, err := bsnc.podNetworkSelectionForUserDefinedNetwork(pod)
	if err != nil || !on {
		return desiredPortNADs, err
	}
	if !bsnc.hasPodLogicalPort(pod) || !bsnc.podExpectedInLogicalCache(pod) {
		return desiredPortNADs, nil
	}
	for nadKey := range networkMap {
		desiredPortNADs.Insert(nadKey)
	}
	return desiredPortNADs, nil
}

// removeStalePodPortsForUserDefinedNetwork retires only applied NADs that are
// absent from the current desired LSP set. Whole-pod policy and replacement
// cleanup remains in removePodForUserDefinedNetwork; updates reconcile policy
// membership once the desired ports have been ensured.
func (bsnc *BaseUserDefinedNetworkController) removeStalePodPortsForUserDefinedNetwork(
	ctx context.Context,
	pod *corev1.Pod,
	appliedPortInfoMap map[string]*lpInfo,
	desiredPortNADs sets.Set[string],
) error {
	if len(appliedPortInfoMap) == 0 {
		return nil
	}

	podNetworks, annotationErr := util.UnmarshalPodAnnotationAllNetworks(pod.Annotations)
	if annotationErr != nil {
		// Applied port state is sufficient for teardown. Keep malformed immutable
		// state from blocking convergence when a usable snapshot exists.
		klog.Errorf("Failed to unmarshal applied pod annotation for %s/%s on network %s while removing stale ports: %v",
			pod.Namespace, pod.Name, bsnc.GetNetworkName(), annotationErr)
	}

	var errs []error
	for _, nadKey := range sets.List(sets.KeySet(appliedPortInfoMap).Difference(desiredPortNADs)) {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		portInfo := appliedPortInfoMap[nadKey]
		if portInfo != nil && portInfo.appliedNetworkName != bsnc.GetNetworkName() {
			continue
		}

		if kubevirt.IsPodAllowedForMigration(pod, bsnc.GetNetInfo()) {
			var mac string
			var ips []string
			if podAnnotation, ok := podNetworks[nadKey]; ok {
				mac = podAnnotation.MAC
				ips = podAnnotation.IPs
			} else if portInfo != nil {
				if len(portInfo.mac) > 0 {
					mac = portInfo.mac.String()
				}
				ips = util.IPNetsToStringSlice(portInfo.ips)
			}
			if err := bsnc.enableSourceLSPFailedLiveMigration(ctx, pod, nadKey, mac, ips); err != nil {
				errs = append(errs, err)
				continue
			}
		}

		reserved := portInfo
		if portInfo.ipamOnly {
			replacement, err := bsnc.getReplacementPod(pod)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			discovered, protected, err := bsnc.getPodPortInfoFromNBDB(ctx, pod, replacement, sets.New(nadKey))
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if protected[nadKey] != nil {
				errs = append(errs, fmt.Errorf("pod %s/%s has a replacement-owned port on NAD %s", pod.Namespace, pod.Name, nadKey))
				continue
			}
			if durable := discovered[nadKey]; durable != nil {
				portInfo = durable
			}
		}
		bsnc.logicalPortCache.remove(pod, nadKey, bsnc.GetNetworkName())
		pInfo, err := bsnc.deletePodLogicalPort(ctx, pod, portInfo, nadKey)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to delete stale logical port of pod %s/%s for NAD key %s: %w",
				pod.Namespace, pod.Name, nadKey, err))
			continue
		}
		if !bsnc.allocatesPodAnnotation() {
			continue
		}
		if pInfo != nil && len(pInfo.ips) > 0 {
			if err := bsnc.releasePodIPs(pod, nadKey, pInfo); err != nil {
				errs = append(errs, fmt.Errorf("failed to release stale pod IPs for %s/%s NAD key %s: %w",
					pod.Namespace, pod.Name, nadKey, err))
			}
		}
		if reserved.ipamOnly && reserved != pInfo {
			if err := bsnc.releasePodIPs(pod, nadKey, reserved); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return utilerrors.Join(errs...)
}

// AddUserDefinedNetworkResourceCommon adds the specified object to the cluster according to its type and returns the error,
// if any, yielded during object creation. This function is called for User Defined Networks only.
func (bsnc *BaseUserDefinedNetworkController) AddUserDefinedNetworkResourceCommon(ctx context.Context, objType reflect.Type, obj interface{}) error {
	switch objType {
	case factory.NamespaceType:
		ns, ok := obj.(*corev1.Namespace)
		if !ok {
			return fmt.Errorf("could not cast %T object to *kapi.Namespace", obj)
		}
		return bsnc.AddNamespaceForUserDefinedNetwork(ctx, ns)

	case factory.MultiNetworkPolicyType:
		mp, ok := obj.(*mnpapi.MultiNetworkPolicy)
		if !ok {
			return fmt.Errorf("could not cast %T object to *multinetworkpolicyapi.MultiNetworkPolicy", obj)
		}

		if !bsnc.shouldApplyMultiPolicy(mp) {
			return nil
		}

		np, err := bsnc.convertMultiNetPolicyToNetPolicy(mp)
		if err != nil {
			return err
		}
		if err := bsnc.addNetworkPolicy(np); err != nil {
			klog.Infof("MultiNetworkPolicy add failed for %s/%s, will try again later: %v",
				mp.Namespace, mp.Name, err)
			return err
		}

	default:
		return bsnc.AddResourceCommon(objType, obj)
	}
	return nil
}

// UpdateUserDefinedNetworkResourceCommon handles namespace and multi-network policy updates.
func (bsnc *BaseUserDefinedNetworkController) UpdateUserDefinedNetworkResourceCommon(_ context.Context, objType reflect.Type, oldObj, newObj interface{}, _ bool) error {
	switch objType {
	case factory.NamespaceType:
		oldNs, newNs := oldObj.(*corev1.Namespace), newObj.(*corev1.Namespace)
		return bsnc.updateNamespaceForUserDefinedNetwork(oldNs, newNs)

	case factory.MultiNetworkPolicyType:
		oldMp, ok := oldObj.(*mnpapi.MultiNetworkPolicy)
		if !ok {
			return fmt.Errorf("could not cast %T object to *multinetworkpolicyapi.MultiNetworkPolicy", oldObj)
		}
		newMp, ok := newObj.(*mnpapi.MultiNetworkPolicy)
		if !ok {
			return fmt.Errorf("could not cast %T object to *multinetworkpolicyapi.MultiNetworkPolicy", newObj)
		}

		oldShouldApply := bsnc.shouldApplyMultiPolicy(oldMp)
		newShouldApply := bsnc.shouldApplyMultiPolicy(newMp)
		if oldShouldApply {
			// this multi-netpol no longer applies to this network controller, delete it
			np, err := bsnc.convertMultiNetPolicyToNetPolicy(oldMp)
			if err != nil {
				return err
			}
			if err := bsnc.deleteNetworkPolicy(np); err != nil {
				klog.Infof("MultiNetworkPolicy delete failed for %s/%s, will try again later: %v",
					oldMp.Namespace, oldMp.Name, err)
				return err
			}
		}
		if newShouldApply {
			// now this multi-netpol applies to this network controller
			np, err := bsnc.convertMultiNetPolicyToNetPolicy(newMp)
			if err != nil {
				return err
			}
			if err := bsnc.addNetworkPolicy(np); err != nil {
				klog.Infof("MultiNetworkPolicy add failed for %s/%s, will try again later: %v",
					newMp.Namespace, newMp.Name, err)
				return err
			}
		}

	default:
		return fmt.Errorf("object type %s not supported", objType)
	}
	return nil
}

// DeleteUserDefinedNetworkResourceCommon handles resource deletions for a user-defined network.
func (bsnc *BaseUserDefinedNetworkController) DeleteUserDefinedNetworkResourceCommon(_ context.Context, objType reflect.Type, obj, _ interface{}) error {
	switch objType {
	case factory.NamespaceType:
		ns := obj.(*corev1.Namespace)
		return bsnc.deleteNamespaceForUserDefinedNetwork(ns)

	case factory.MultiNetworkPolicyType:
		mp, ok := obj.(*mnpapi.MultiNetworkPolicy)
		if !ok {
			return fmt.Errorf("could not cast %T object to *multinetworkpolicyapi.MultiNetworkPolicy", obj)
		}
		np, err := bsnc.convertMultiNetPolicyToNetPolicy(mp)
		if err != nil {
			return err
		}
		// delete this policy regardless it applies to this network controller, in case of missing update event
		if err := bsnc.deleteNetworkPolicy(np); err != nil {
			klog.Infof("MultiNetworkPolicy delete failed for %s/%s, will try again later: %v",
				mp.Namespace, mp.Name, err)
			return err
		}

	default:
		return bsnc.DeleteResourceCommon(objType, obj)
	}
	return nil
}

func (bsnc *BaseUserDefinedNetworkController) shouldEnsurePodForUserDefinedNetwork(pod *corev1.Pod) bool {
	if !util.PodScheduled(pod) || !bsnc.podExpectedInLogicalCache(pod) {
		return false
	}

	// Remote-zone pods only need forced transition cleanup.
	if !bsnc.hasPodLogicalPort(pod) {
		return false
	}

	nadKeys, err := bsnc.getPodNADKeys(pod)
	if err != nil {
		// Surface malformed attachment state through the ensure path.
		return true
	}
	for _, nadKey := range nadKeys {
		portInfo, err := bsnc.logicalPortCache.get(pod, nadKey)
		// Ignore cache entries written by other network controllers.
		if err != nil || !portInfo.expires.IsZero() || portInfo.needsReconcile || portInfo.appliedNetworkName != bsnc.GetNetworkName() {
			return true
		}
		if bsnc.dhcpPodNetworkOutOfSync(pod, nadKey, portInfo) {
			return true
		}
	}

	if len(nadKeys) > 0 || !bsnc.IsPrimaryNetwork() {
		return false
	}

	activeNetwork, err := bsnc.networkManager.GetActiveNetworkForNamespace(pod.Namespace)
	if err != nil {
		return true
	}
	return activeNetwork != nil && activeNetwork.GetNetworkName() == bsnc.GetNetworkName()
}

// dhcpPodNetworkOutOfSync reports whether the current DHCP-owned pod
// annotation differs from the state recorded when the logical port was last
// programmed. This keeps DHCP updates level driven: retries make the same
// decision from current desired and applied state without relying on an old
// informer object.
func (bsnc *BaseUserDefinedNetworkController) dhcpPodNetworkOutOfSync(pod *corev1.Pod, nadKey string, portInfo *lpInfo) bool {
	if bsnc.IPAMType() != types.IPAMTypeDHCP {
		return false
	}
	podAnnotation, err := util.UnmarshalPodAnnotation(pod.Annotations, nadKey)
	if err != nil {
		// A removed entry should not churn a live port. Any malformed entry is
		// reprocessed so the ensure path surfaces the configuration error.
		return !util.IsAnnotationNotSetError(err)
	}
	return !reflect.DeepEqual(podAnnotation.MAC, portInfo.mac) ||
		!reflect.DeepEqual(podAnnotation.IPs, portInfo.ips)
}

// podActiveNetworkForUserDefinedNetwork checks pod eligibility and resolves its
// primary network before attachment selection. Secondary networks need no active network.
func (bsnc *BaseUserDefinedNetworkController) podActiveNetworkForUserDefinedNetwork(pod *corev1.Pod) (bool, util.NetInfo, error) {
	if pod == nil || util.PodWantsHostNetwork(pod) || !util.PodScheduled(pod) {
		return false, nil, nil
	}

	var activeNetwork util.NetInfo
	if bsnc.IsPrimaryNetwork() {
		// check to see if the primary NAD is even applicable to our controller
		foundNamespaceNAD, err := bsnc.networkManager.GetPrimaryNADForNamespace(pod.Namespace)
		if err != nil {
			return false, nil, fmt.Errorf("failed to get primary network namespace NAD: %w", err)
		}
		if foundNamespaceNAD == types.DefaultNetworkName {
			return false, nil, nil
		}
		networkName := bsnc.networkManager.GetNetworkNameForNADKey(foundNamespaceNAD)
		if networkName != "" && networkName != bsnc.GetNetworkName() {
			return false, nil, nil
		}
		activeNetwork, err = bsnc.networkManager.GetActiveNetworkForNamespace(pod.Namespace)
		if err != nil {
			return false, nil, fmt.Errorf("failed to find active network for pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
		if activeNetwork == nil {
			// no active network, pod doesn't belong to our controller
			return false, nil, nil
		}
	}

	return true, activeNetwork, nil
}

func (bsnc *BaseUserDefinedNetworkController) podNetworkSelectionForUserDefinedNetwork(pod *corev1.Pod) (bool, map[string]*nadapi.NetworkSelectionElement, error) {
	on, activeNetwork, err := bsnc.podActiveNetworkForUserDefinedNetwork(pod)
	if util.IsInvalidPrimaryNetworkError(err) {
		// NAD reconciliation requeues these pods when their primary network
		// becomes available. Retain existing ports without retrying this pod
		// on every primary network while its namespace waits for a NAD.
		err = &podcontroller.PodConfigurationError{Err: err}
	}
	if !on || err != nil {
		return on, nil, err
	}

	on, networkMap, err := util.GetPodNADToNetworkMappingWithActiveNetwork(
		pod,
		bsnc.GetNetInfo(),
		activeNetwork,
		bsnc.networkManager.GetNetworkNameForNADKey,
		bsnc.networkManager.GetPrimaryNADForNamespace,
	)
	if err != nil {
		return false, nil, &podcontroller.PodConfigurationError{Err: err}
	}

	return on, networkMap, nil
}

// ensurePodForUserDefinedNetwork sets up the pod's attachments and reports whether
// setup reconciled their policy membership. The shared controller retries
// transient failures and records configuration errors without retrying them.
func (bsnc *BaseUserDefinedNetworkController) ensurePodForUserDefinedNetwork(ctx context.Context, pod *corev1.Pod, addPort bool) (bool, error) {
	if !util.PodScheduled(pod) || util.PodWantsHostNetwork(pod) {
		return false, nil
	}

	var kubevirtLiveMigrationStatus *kubevirt.LiveMigrationStatus
	var err error

	if kubevirt.IsPodAllowedForMigration(pod, bsnc.GetNetInfo()) {
		kubevirtLiveMigrationStatus, err = kubevirt.DiscoverLiveMigrationStatus(bsnc.watchFactory.PodCoreInformer().Lister(), pod)
		if err != nil {
			return false, fmt.Errorf("failed to discover Live-migration status: %w", err)
		}
	}
	updatePort := kubevirtLiveMigrationStatus != nil && pod.Name == kubevirtLiveMigrationStatus.TargetPod.Name

	if !addPort && !updatePort {
		return false, nil
	}

	// If a node does not have an assigned hostsubnet don't wait for the logical switch to appear
	var switchName string
	switchName, err = bsnc.getExpectedSwitchName(pod)
	if err != nil {
		return false, fmt.Errorf("failed to resolve logical switch for pod %s/%s on network %s: %w",
			pod.Namespace, pod.Name, bsnc.GetNetworkName(), err)
	}

	on, networkMap, err := bsnc.podNetworkSelectionForUserDefinedNetwork(pod)
	if err != nil {
		return false, err
	}

	if !on {
		// the pod is not attached to this specific network
		klog.V(5).Infof("Pod %s/%s is not attached on this network controller %s",
			pod.Namespace, pod.Name, bsnc.GetNetworkName())
		return false, nil
	}

	if bsnc.isNonHostSubnetSwitch(switchName) {
		klog.V(5).Infof(
			"Pod %s/%s requires IPAM but does not have an assigned IP address", pod.Namespace, pod.Name)
		return false, nil
	}

	var errs []error
	var pending error
	var policyReconciled bool
	for nadKey, network := range networkMap {
		// The last pass also sees ports committed by earlier attachments.
		policyReconciled, err = bsnc.addLogicalPortToNetworkForNAD(ctx, pod, nadKey, switchName, network, kubevirtLiveMigrationStatus)
		// Waiting for one annotation must not suppress retries for other ports.
		if errors.Is(err, podcontroller.ErrPodAnnotationPending) {
			pending = err
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to add logical port of Pod %s/%s for NAD key %s: %w", pod.Namespace, pod.Name, nadKey, err))
		}
	}
	if len(errs) != 0 {
		return false, utilerrors.Join(errs...)
	}
	return policyReconciled, pending
}

func (bsnc *BaseUserDefinedNetworkController) addLogicalPortToNetworkForNAD(ctx context.Context, pod *corev1.Pod, nadKey, switchName string,
	network *nadapi.NetworkSelectionElement, kubevirtLiveMigrationStatus *kubevirt.LiveMigrationStatus,
) (policyReconciled bool, err error) {
	var libovsdbExecuteTime time.Duration

	start := time.Now()
	defer func() {
		klog.Infof("[%s/%s] addLogicalPort for NAD key %s took %v, libovsdb time %v",
			pod.Namespace, pod.Name, nadKey, time.Since(start), libovsdbExecuteTime)
	}()

	var podAnnotation *util.PodAnnotation
	var ops []ovsdb.Operation
	var lsp *nbdb.LogicalSwitchPort
	var newlyCreated bool

	var lspEnabled *bool
	// actions on the pods' LSP are only triggerred from the target pod
	shouldHandleLiveMigration := kubevirtLiveMigrationStatus != nil && pod.Name == kubevirtLiveMigrationStatus.TargetPod.Name
	if shouldHandleLiveMigration {
		// LSP should be altered inside addLogicalPortToNetwork() before ops are generated because one cannot append
		// multiple ops regarding the same object in the same transact, so passing enabled parameter.
		lspEnabled = ptr.To(kubevirtLiveMigrationStatus.IsTargetDomainReady())
	}

	// we need to create a logical port for all local pods
	// we also need to create a remote logical port for remote pods on layer2
	// topologies with interconnect
	isLocalPod := bsnc.isPodScheduledOnLocalNode(pod)
	requiresLogicalPort := isLocalPod || bsnc.isLayer2WithInterconnectTransport()

	if requiresLogicalPort {
		ops, lsp, podAnnotation, newlyCreated, err = bsnc.addLogicalPortToNetwork(ctx, pod, nadKey, network, lspEnabled)
		if err != nil {
			return false, err
		}
	} else if bsnc.TopologyType() == types.LocalnetTopology {
		// On localnet networks, we might be processing the pod as a result of a
		// node changing zone local -> remote so cleanup the logical port in
		// case it exists and is no longer needed.
		// This should be an idempotent operation.
		// Not needed for layer3 networks as in that case the whole node switch
		// is removed
		// No need to release IPs as those are allocated from cluster manager
		logicalPort := bsnc.GetLogicalPortName(pod, nadKey)
		expectedSwitchName, err := bsnc.getExpectedSwitchName(pod)
		if err != nil {
			return false, fmt.Errorf("failed to resolve logical switch while removing remote pod port %s: %w", logicalPort, err)
		}
		ops, err = bsnc.delLSPOps(logicalPort, expectedSwitchName, "")
		if err != nil {
			return false, err
		}
		bsnc.logicalPortCache.remove(pod, nadKey, bsnc.GetNetworkName())
	}

	if shouldHandleLiveMigration && kubevirtLiveMigrationStatus.IsTargetDomainReady() {
		// We have a source pod LSP at this zone if the source pod and:
		// - layer2 IC There is one at all the zones since we have the remote LSP to implement east/west
		// - localnet only if this is the zone where the source pod is running
		ops, err = bsnc.disableLiveMigrationSourceLSPOps(kubevirtLiveMigrationStatus, nadKey, ops)
		if err != nil {
			return false, fmt.Errorf("failed to create LSP ops for source pod during Live-migration status: %w", err)
		}
	}

	// A remote Layer3 pod has no port in this zone. Its policy updates
	// can proceed before the owning zone writes the pod annotation.
	if lsp != nil && bsnc.doesNetworkHaveDiscoverablePodIPs() &&
		(util.IsMultiNetworkPoliciesSupportEnabled() || (util.IsNetworkSegmentationSupportEnabled() && bsnc.IsPrimaryNetwork())) {
		ops, err = bsnc.addPodToNamespacePortGroupOps(ops, pod.Namespace, lsp.UUID)
		if err != nil {
			return false, err
		}
	}

	recordOps, txOkCallBack, _, err := bsnc.AddConfigDurationRecord("pod", pod.Namespace, pod.Name)
	if err != nil {
		klog.Errorf("Config duration recorder: %v", err)
	}
	ops = append(ops, recordOps...)

	transactStart := time.Now()
	policyReconciled, err = bsnc.transactPodLogicalPort(ctx, pod, nadKey, switchName, lsp, podAnnotation, ops)
	libovsdbExecuteTime = time.Since(transactStart)
	if err != nil {
		return false, err
	}
	txOkCallBack()

	if lsp != nil {
		if bsnc.onLogicalPortCacheAdd != nil {
			bsnc.onLogicalPortCacheAdd(pod, nadKey)
		}
		if bsnc.requireDHCP(pod) {
			if err := bsnc.ensureDHCP(ctx, pod, podAnnotation, lsp); err != nil {
				return false, fmt.Errorf("failed to configure DHCP for pod %s/%s on NAD %s: %w",
					pod.Namespace, pod.Name, nadKey, err)
			}
		}
	}

	if isLocalPod {
		bsnc.podRecorder.AddLSP(pod.UID, bsnc.GetNetInfo())
		if newlyCreated {
			metrics.RecordPodCreated(pod, bsnc.GetNetInfo())
		}
	}

	return policyReconciled, nil
}

// removePodForUserDefinedNetwork tried to tear down a pod. It returns nil on success and error on failure;
// failure indicates the pod tear down should be retried later.
func (bsnc *BaseUserDefinedNetworkController) removePodForUserDefinedNetwork(ctx context.Context, pod *corev1.Pod, portInfoMap map[string]*lpInfo) error {
	replacementPod, err := bsnc.getReplacementPod(pod)
	if err != nil {
		return err
	}
	// A successful snapshot may omit ports created by a later failed update.
	// Include partial state while excluding the replacement's live cache.
	portInfoMap = bsnc.podPortsForReconcile(pod, portInfoMap)
	if util.PodWantsHostNetwork(pod) || !util.PodScheduled(pod) {
		if err := bsnc.reconcileNetworkPolicyPortGroupsAfterDelete(ctx, pod, replacementPod); err != nil {
			return fmt.Errorf("failed to reconcile network policy membership while deleting ineligible pod %s/%s network %s: %w",
				pod.Namespace, pod.Name, bsnc.GetNetworkName(), err)
		}
		return nil
	}

	podDesc := pod.Namespace + "/" + pod.Name
	var errs []error

	// Delete uses annotation state plus applied cache state.
	podNetworks, annotationErr := util.UnmarshalPodAnnotationAllNetworks(pod.Annotations)
	if annotationErr != nil {
		klog.Errorf("Failed to unmarshal pod annotation for deleted pod %s on network %s: %v",
			podDesc, bsnc.GetNetworkName(), annotationErr)
	}

	// Keep a copy of the cached ports before using the NBDB results.
	// A port may already be gone from NBDB, but its IPs may still be reserved.
	// The cached details let us release those IPs and remove the cache entry.
	cachedPortInfoMap := make(map[string]*lpInfo, len(portInfoMap))
	for nadKey, portInfo := range portInfoMap {
		cachedPortInfoMap[nadKey] = portInfo
	}

	annotationNADKeys := sets.New[string]()
	hasUnmappedNAD := false
	for nadKey := range podNetworks {
		networkName := bsnc.networkManager.GetNetworkNameForNADKey(nadKey)
		if networkName == bsnc.GetNetworkName() {
			annotationNADKeys.Insert(nadKey)
		} else if networkName == "" && nadKey != types.DefaultNetworkName {
			hasUnmappedNAD = true
		}
	}

	nadKeys := sets.New[string]()
	if replacementPod != nil {
		// The annotation and applied cache are keyed by namespaced name and may
		// both describe the replacement. Only NBDB state with stale ownership is
		// safe to use for teardown in this case.
		discoveredPortInfo, protectedLSPs, discoveryErr := bsnc.getPodPortInfoFromNBDB(ctx, pod, replacementPod, nil)
		if discoveryErr != nil {
			if discoveredPortInfo == nil || protectedLSPs == nil {
				// The NBDB query itself failed, so there is no trustworthy partial
				// result from which cleanup can proceed.
				return discoveryErr
			}
			errs = append(errs, discoveryErr)
		}
		portInfoMap = discoveredPortInfo
		for nadKey, cachedPortInfo := range cachedPortInfoMap {
			if cachedPortInfo == nil || cachedPortInfo.appliedNetworkName != bsnc.GetNetworkName() {
				continue
			}
			if protectedLSP, protected := protectedLSPs[nadKey]; protected {
				if err := bsnc.releaseStaleCachedPodIPsForReplacement(pod, nadKey, cachedPortInfo, protectedLSP); err != nil {
					errs = append(errs, err)
				}
				continue
			}
			if _, foundInNBDB := portInfoMap[nadKey]; foundInNBDB {
				// Durable NBDB state wins over a potentially stale cache snapshot.
				continue
			}
			if discoveryErr != nil {
				// An error left the NBDB results incomplete. A cached port missing from
				// these results may still exist, so leave it alone and retry.
				continue
			}
			// No LSP remains for this cached applied state. Process it through the
			// normal idempotent delete path so the cache is expired and IPAM state
			// is released only after the replacement collision check.
			portInfoMap[nadKey] = cachedPortInfo
		}
		for nadKey := range portInfoMap {
			nadKeys.Insert(nadKey)
		}
		for nadKey := range protectedLSPs {
			klog.Infof("Preserving OVN pod port for replacement pod %s/%s UID %s on NAD %s",
				replacementPod.Namespace, replacementPod.Name, replacementPod.UID, nadKey)
		}
	} else {
		// Use the pod annotation and cached ports to find attachments to clean up.
		// Check NBDB when the annotation cannot identify every attachment's network:
		// the cache may be missing ports for NADs whose mappings were removed.
		nadKeys.Insert(annotationNADKeys.UnsortedList()...)
		for nadKey := range portInfoMap {
			nadKeys.Insert(nadKey)
		}
		needsPortDiscovery := annotationNADKeys.Len() == 0 || hasUnmappedNAD
		for _, info := range portInfoMap {
			// Bootstrap may reserve the replacement's annotation while an older
			// same-name LSP survives. Remove that row before releasing these IPs.
			needsPortDiscovery = needsPortDiscovery || info.ipamOnly
		}
		if !needsPortDiscovery {
			for nadKey := range annotationNADKeys {
				if portInfoMap[nadKey] != nil {
					continue
				}
				// Valid JSON can still contain unusable addresses. Recover those
				// from the LSP rather than retrying the same invalid annotation.
				if _, err := util.UnmarshalPodAnnotation(pod.Annotations, nadKey); err != nil {
					needsPortDiscovery = true
					break
				}
			}
		}
		// Recover port state from NBDB even if some ports are already cached.
		if needsPortDiscovery {
			// Look up ports by NAD names from the annotation, cache, and network mappings.
			// Include annotated NADs even if their mappings were removed.
			// If the annotation is missing, empty, or malformed, scan the relevant switches.
			var lookupNADKeys sets.Set[string]
			if annotationErr == nil && len(podNetworks) > 0 {
				lookupNADKeys = sets.New[string]()
				for nadKey := range podNetworks {
					lookupNADKeys.Insert(nadKey)
				}
				for nadKey := range portInfoMap {
					lookupNADKeys.Insert(nadKey)
				}
				lookupNADKeys.Insert(bsnc.networkManager.GetNADKeysForNetwork(bsnc.GetNetworkName())...)
			}
			discoveredPortInfo, _, discoveryErr := bsnc.getPodPortInfoFromNBDB(ctx, pod, nil, lookupNADKeys)
			if discoveryErr != nil && discoveredPortInfo == nil {
				if annotationErr != nil {
					return utilerrors.Join(
						fmt.Errorf("failed to parse pod network annotation for deleted pod %s on network %s: %w", podDesc, bsnc.GetNetworkName(), annotationErr),
						discoveryErr,
					)
				}
				return discoveryErr
			}
			if discoveryErr != nil {
				if annotationErr != nil {
					errs = append(errs, fmt.Errorf("failed to parse pod network annotation for deleted pod %s on network %s: %w",
						podDesc, bsnc.GetNetworkName(), annotationErr))
				}
				errs = append(errs, discoveryErr)
				for nadKey, info := range portInfoMap {
					if info.ipamOnly {
						nadKeys.Delete(nadKey)
					}
				}
			}
			for nadKey, portInfo := range discoveredPortInfo {
				if cachedPortInfo, found := portInfoMap[nadKey]; found && cachedPortInfo != nil && cachedPortInfo.uuid != portInfo.uuid {
					klog.Warningf("Cached OVN pod port UUID %s differs from durable NBDB UUID %s for pod %s NAD %s; using NBDB state",
						cachedPortInfo.uuid, portInfo.uuid, podDesc, nadKey)
				}
				portInfoMap[nadKey] = portInfo
				nadKeys.Insert(nadKey)
			}
			if discoveryErr == nil {
				// A previous attempt may have removed the port before policy cleanup
				// failed. If no port or retained state remains, the same malformed
				// annotation must not prevent policy cleanup from being retried.
				for nadKey := range annotationNADKeys {
					if portInfoMap[nadKey] != nil {
						continue
					}
					if _, err := util.UnmarshalPodAnnotation(pod.Annotations, nadKey); err != nil {
						nadKeys.Delete(nadKey)
					}
				}
			}
		}
	}

	cleanupNetworkPolicyMembership := func() error {
		if err := bsnc.reconcileNetworkPolicyPortGroupsAfterDelete(ctx, pod, replacementPod); err != nil {
			return fmt.Errorf("failed to delete network policy membership for pod %s/%s network %s: %w", pod.Namespace, pod.Name, bsnc.GetNetworkName(), err)
		}
		return nil
	}

	// Remote Layer3 pods have no port on this controller. Localnet retains its
	// idempotent delete path; Layer2 interconnect ports exist on every node.
	if !bsnc.hasPodLogicalPort(pod) && bsnc.TopologyType() != types.LocalnetTopology {
		for nadKey := range nadKeys {
			bsnc.logicalPortCache.remove(pod, nadKey, bsnc.GetNetworkName())
		}
		if len(errs) > 0 {
			return utilerrors.Join(errs...)
		}
		return cleanupNetworkPolicyMembership()
	}

	for _, nadKey := range sets.List(nadKeys) {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		klog.Infof("Deleting pod: %s for network %s, NAD key: %s", podDesc, bsnc.GetNetworkName(), nadKey)

		if kubevirt.IsPodAllowedForMigration(pod, bsnc.GetNetInfo()) {
			var mac string
			var ips []string
			if podAnnotation, ok := podNetworks[nadKey]; ok {
				mac = podAnnotation.MAC
				ips = podAnnotation.IPs
			} else if portInfo := portInfoMap[nadKey]; portInfo != nil {
				// Missing-annotation recovery must also retain the applied addresses
				// needed to re-enable the source port after a failed migration.
				if len(portInfo.mac) > 0 {
					mac = portInfo.mac.String()
				}
				ips = util.IPNetsToStringSlice(portInfo.ips)
			}
			if err = bsnc.enableSourceLSPFailedLiveMigration(ctx, pod, nadKey, mac, ips); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		bsnc.logicalPortCache.remove(pod, nadKey, bsnc.GetNetworkName())
		// LSM ownership checks protect replacement allocations when IPs are released.
		pInfo, err := bsnc.deletePodLogicalPort(ctx, pod, portInfoMap[nadKey], nadKey)
		if err != nil {
			errs = append(errs, err)
			continue
		}

		// do not release IP address if this controller does not handle IP allocation
		if !bsnc.allocatesPodAnnotation() {
			continue
		}

		// Release only after this attachment's port is gone. LSM preserves
		// any addresses that have since been allocated to a different owner.
		if pInfo != nil && len(pInfo.ips) > 0 {
			if err = bsnc.releasePodIPs(pod, nadKey, pInfo); err != nil {
				errs = append(errs, err)
			}
		}
		if reserved := cachedPortInfoMap[nadKey]; reserved != nil && reserved.ipamOnly && reserved != pInfo {
			// The replacement can reserve different addresses or a different
			// switch from the old row discovered above. Release its reservation too.
			if err = bsnc.releasePodIPs(pod, nadKey, reserved); err != nil {
				errs = append(errs, err)
			}
		}
	}
	// A failed attachment teardown can leave a live LSP. Keep its policy
	// protection until every attachment has been removed successfully.
	if len(errs) > 0 {
		return utilerrors.Join(errs...)
	}
	return cleanupNetworkPolicyMembership()
}

func (bsnc *BaseUserDefinedNetworkController) syncPodsForUserDefinedNetwork(ctx context.Context, pods []interface{}) error {
	orderedPods, err := logicalswitchmanager.SortPodsForIPAM(pods)
	if err != nil {
		return err
	}
	// get the list of logical switch ports (equivalent to pods). Reserve all existing Pod IPs to
	// avoid subsequent new Pods getting the same duplicate Pod IP.
	expectedLogicalPorts, err := bsnc.restoreAppliedPodPorts(ctx, orderedPods)
	if err != nil {
		return err
	}
	for _, pod := range orderedPods {
		if err := ctx.Err(); err != nil {
			return err
		}
		var activeNetwork util.NetInfo
		var err error
		if bsnc.IsPrimaryNetwork() {
			activeNetwork, err = bsnc.networkManager.GetActiveNetworkForNamespace(pod.Namespace)
			if err != nil {
				if apierrors.IsNotFound(err) {
					// namespace deleted after pod listing - safe to skip
					klog.Infof("%s network controller pod sync: pod %s/%s namespace deleted, skipping",
						bsnc.GetNetworkName(), pod.Namespace, pod.Name)
					continue
				}
				if util.IsInvalidPrimaryNetworkError(err) {
					// If network manager isn't aware of the primary network for this pod's namespace,
					// it can't possibly be already wired to our network unless someone is directly messing
					// with the NADs owned by a CUDN, as network manager syncs all NADs at startup.
					// Skip during initial sync to avoid blocking startup.
					klog.V(5).Infof("%s network controller pod sync: pod %s/%s namespace network not ready, skipping",
						bsnc.GetNetworkName(), pod.Namespace, pod.Name)
					continue
				}
				return fmt.Errorf("failed to find the active network for pod %s/%s: %w", pod.Namespace, pod.Name, err)
			}
			if activeNetwork == nil || activeNetwork.IsDefault() {
				// no active network for pod, or is a default network pod
				continue
			}
			if activeNetwork.GetNetworkName() != bsnc.GetNetworkName() {
				// network name found but doesn't apply to our controller
				continue
			}
		}

		on, networkMap, err := util.GetPodNADToNetworkMappingWithActiveNetwork(
			pod,
			bsnc.GetNetInfo(),
			activeNetwork,
			bsnc.networkManager.GetNetworkNameForNADKey,
			bsnc.networkManager.GetPrimaryNADForNamespace,
		)
		if err != nil || !on {
			if err != nil {
				bsnc.recordPodErrorEvent(pod, err)
				klog.Errorf("Failed to determine if pod %s/%s needs to be plumb interface on network %s: %v",
					pod.Namespace, pod.Name, bsnc.GetNetworkName(), err)
			}
			continue
		}

		isLocalPod := bsnc.isPodScheduledOnLocalNode(pod)
		if bsnc.TopologyType() == types.LocalnetTopology && !isLocalPod {
			// A same-name replacement on another node must not keep the old
			// localnet port on this node alive across a restart.
			continue
		}
		// Keep the ports whose annotation another component writes: remote
		// ports, layer2 interconnect ports, and localnet ports of pods that
		// are not completed, which the cluster manager (subnets) or the CNI
		// (DHCP) annotates.
		keepPort := !isLocalPod || bsnc.isLayer2WithInterconnectTransport() ||
			(bsnc.TopologyType() == types.LocalnetTopology && !util.PodCompleted(pod))

		for nadKey := range networkMap {
			annotations, err := util.UnmarshalPodAnnotation(pod.Annotations, nadKey)
			if err != nil {
				if !util.IsAnnotationNotSetError(err) {
					klog.Errorf("Failed to get pod annotation of pod %s/%s for NAD key %s", pod.Namespace, pod.Name, nadKey)
				}
				continue
			}

			if bsnc.allocatesPodAnnotation() && isLocalPod {
				// only keep track of IPs/ports that have been allocated by this
				// controller
				expectedLogicalPortName, err := bsnc.allocatePodIPs(ctx, pod, annotations, nadKey)
				if err != nil {
					return err
				}
				if expectedLogicalPortName != "" {
					expectedLogicalPorts[expectedLogicalPortName] = true
				}
				if bsnc.doesNetworkRequireIPAM() && bsnc.podPortsForReconcile(pod, nil)[nadKey] == nil {
					switchName, err := bsnc.getExpectedSwitchName(pod)
					if err != nil {
						return err
					}
					if bsnc.lsManager.OwnsIPs(switchName, bsnc.podIPOwner(pod, nadKey), annotations.IPs) {
						// Selection can change before the first live reconcile. Retain
						// this reservation so a detached NAD can release it even when
						// no port was created. Durable LSP snapshots take precedence.
						bsnc.rememberIncompletePodPorts(pod, map[string]*lpInfo{nadKey: {
							name: expectedLogicalPortName, podUID: pod.UID, ipamOnly: true,
							appliedNetworkName: bsnc.GetNetworkName(), logicalSwitch: switchName,
							ips: annotations.IPs, mac: annotations.MAC,
						}})
					}
				}
			} else if keepPort {
				expectedLogicalPorts[bsnc.GetLogicalPortName(pod, nadKey)] = true
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	return bsnc.deleteStaleLogicalSwitchPorts(ctx, expectedLogicalPorts)
}

// restoreAppliedPodPorts retains durable attachments even after their selection
// is removed. Reserve their IPs before desired annotations only when this
// controller manages IPAM; Layer2 and localnet still need their ports retained.
func (bsnc *BaseUserDefinedNetworkController) restoreAppliedPodPorts(ctx context.Context, pods []*corev1.Pod) (map[string]bool, error) {
	expectedPorts := make(map[string]bool)
	allocateIPs := bsnc.allocatesPodAnnotation() && bsnc.doesNetworkRequireIPAM()
	// Index each expected switch once instead of scanning every switch's
	// Ports list for every restored attachment.
	switchPorts := map[string]sets.Set[string]{}
	for _, pod := range pods {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !util.PodScheduled(pod) || !bsnc.hasPodLogicalPort(pod) || util.PodWantsHostNetwork(pod) ||
			(!allocateIPs && util.PodCompleted(pod)) {
			continue
		}
		annotations, err := util.UnmarshalPodAnnotationAllNetworks(pod.Annotations)
		if err != nil {
			continue
		}
		expectedSwitch, err := bsnc.getExpectedSwitchName(pod)
		if err != nil {
			return nil, err
		}
		for nadKey := range annotations {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			nadName, _, err := util.GetNadFromIndexedNADKey(nadKey)
			if err != nil {
				continue
			}
			if network := bsnc.networkManager.GetNetworkNameForNADKey(nadName); network != "" && network != bsnc.GetNetworkName() {
				continue
			}
			portName := bsnc.GetLogicalPortName(pod, nadKey)
			lsp, err := libovsdbops.GetLogicalSwitchPortWithContext(ctx, bsnc.nbClient, &nbdb.LogicalSwitchPort{Name: portName})
			if errors.Is(err, libovsdbclient.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("failed to look up pod port %s: %w", portName, err)
			}
			members, indexed := switchPorts[expectedSwitch]
			if !indexed {
				sw, switchErr := libovsdbops.GetLogicalSwitchWithContext(ctx, bsnc.nbClient, &nbdb.LogicalSwitch{Name: expectedSwitch})
				if switchErr != nil && !errors.Is(switchErr, libovsdbclient.ErrNotFound) {
					return nil, fmt.Errorf("failed to look up switch %s for pod port %s: %w", expectedSwitch, portName, switchErr)
				}
				members = sets.New[string]()
				if switchErr == nil {
					members.Insert(sw.Ports...)
				}
				switchPorts[expectedSwitch] = members
			}
			current, err := libovsdbops.GetLogicalSwitchPortWithContext(ctx, bsnc.nbClient, &nbdb.LogicalSwitchPort{Name: lsp.Name})
			if err != nil {
				return nil, fmt.Errorf("failed to recheck pod port %s: %w", portName, err)
			}
			if current.UUID != lsp.UUID {
				return nil, fmt.Errorf("OVN pod port %s changed UUID while restoring IP ownership: found %s, expected %s", lsp.Name, current.UUID, lsp.UUID)
			}
			// A NAD can move networks before its old port is removed. Its name
			// and pod UID still match, but that network owns the reservation.
			if !members.Has(lsp.UUID) {
				continue
			}
			lsp = current
			switchName := expectedSwitch
			owned := lsp.Options["iface-id-ver"] == string(pod.UID)
			if !owned && !allocateIPs {
				continue
			}
			mac, ips, err := bsnc.getPortAddresses(switchName, lsp)
			if err != nil {
				// Keep an unreadable port out of the stale sweep. Only the
				// matching UID can supply addresses for it. The pod worker
				// retries setup or teardown independently of network startup.
				expectedPorts[portName] = true
				klog.Warningf("Failed to read addresses of pod port %s: %v", portName, err)
				if !owned {
					continue
				}
				annotation, annotationErr := util.UnmarshalPodAnnotation(pod.Annotations, nadKey)
				if annotationErr != nil {
					continue
				}
				mac, ips = annotation.MAC, annotation.IPs
			}
			if allocateIPs && len(ips) == 0 {
				continue
			}
			if !owned {
				annotation, err := util.UnmarshalPodAnnotation(pod.Annotations, nadKey)
				if err == nil && len(annotation.IPs) > 0 && !util.IsIPsEqual(util.IPNetsToIPs(ips), util.IPNetsToIPs(annotation.IPs)) {
					// The name alone would keep the old port alive. Remove it
					// before workers can reuse its IP for another pod.
					ops, err := libovsdbops.DeleteLogicalSwitchPortsOpsWithContext(ctx, bsnc.nbClient, nil, &nbdb.LogicalSwitch{Name: switchName},
						&nbdb.LogicalSwitchPort{UUID: lsp.UUID})
					if err != nil {
						return nil, fmt.Errorf("failed to prepare deletion of stale pod port %s: %w", lsp.Name, err)
					}
					if _, err := libovsdbops.TransactAndCheckWithContext(ctx, bsnc.nbClient, ops); err != nil {
						return nil, fmt.Errorf("failed to delete stale pod port %s: %w", lsp.Name, err)
					}
				}
				continue
			}
			if allocateIPs {
				if err := bsnc.lsManager.AllocateIPs(switchName, bsnc.podIPOwner(pod, nadKey), ips); err != nil &&
					(!ipallocator.IsErrAllocated(err) || errors.Is(err, ipallocator.ErrAllocatedByOther)) {
					return nil, fmt.Errorf("failed to restore IP ownership for pod port %s: %w", lsp.Name, err)
				}
			}
			expectedPorts[lsp.Name] = true
			// A deselected interface never runs port setup. Publish its
			// restored state so later events and new policies still see it.
			bsnc.logicalPortCache.store(pod.Namespace+"/"+pod.Name, nadKey, &lpInfo{
				name: lsp.Name, uuid: lsp.UUID, podUID: pod.UID,
				appliedNetworkName: bsnc.GetNetworkName(), logicalSwitch: switchName,
				mac: mac, ips: ips, needsReconcile: true,
			})
		}
	}
	return expectedPorts, nil
}

// AddNamespaceForUserDefinedNetwork creates corresponding addressset in ovn db for User Defined Network
func (bsnc *BaseUserDefinedNetworkController) AddNamespaceForUserDefinedNetwork(ctx context.Context, ns *corev1.Namespace) error {
	klog.Infof("[%s] adding namespace for network %s", ns.Name, bsnc.GetNetworkName())
	// Keep track of how long syncs take.
	start := time.Now()
	defer func() {
		klog.Infof("[%s] adding namespace took %v for network %s", ns.Name, time.Since(start), bsnc.GetNetworkName())
	}()

	_, nsUnlock, err := bsnc.ensureNamespaceLockedForUserDefinedNetwork(ctx, ns.Name, false, ns)
	if err != nil {
		return fmt.Errorf("failed to ensure namespace locked: %v", err)
	}
	nsUnlock()
	return nil
}

// ensureNamespaceLockedForUserDefinedNetwork locks namespacesMutex, gets/creates an entry for ns, configures OVN nsInfo,
// and returns it with its mutex locked.
// ns is the name of the namespace, while namespace is the optional k8s namespace object
func (bsnc *BaseUserDefinedNetworkController) ensureNamespaceLockedForUserDefinedNetwork(ctx context.Context, ns string, readOnly bool, namespace *corev1.Namespace) (*namespaceInfo, func(), error) {
	return bsnc.ensureNamespaceLockedCommon(ctx, ns, readOnly, namespace, bsnc.configureNamespaceCommon)
}

func (bsnc *BaseUserDefinedNetworkController) updateNamespaceForUserDefinedNetwork(old, newer *corev1.Namespace) error {
	var errors []error
	klog.Infof("[%s] updating namespace for network %s", old.Name, bsnc.GetNetworkName())

	nsInfo, nsUnlock := bsnc.getNamespaceLocked(old.Name, false)
	if nsInfo == nil {
		klog.Warningf("Update event for unknown namespace %q", old.Name)
		return nil
	}
	defer nsUnlock()

	aclAnnotation := newer.Annotations[util.AclLoggingAnnotation]
	oldACLAnnotation := old.Annotations[util.AclLoggingAnnotation]
	// support for ACL logging update, if new annotation is empty, make sure we propagate new setting
	if aclAnnotation != oldACLAnnotation {
		if err := bsnc.updateNamespaceAclLogging(old.Name, aclAnnotation, nsInfo); err != nil {
			errors = append(errors, err)
		}
	}

	if err := bsnc.multicastUpdateNamespace(newer, nsInfo); err != nil {
		errors = append(errors, err)
	}
	return utilerrors.Join(errors...)
}

func (bsnc *BaseUserDefinedNetworkController) deleteNamespaceForUserDefinedNetwork(ns *corev1.Namespace) error {
	klog.Infof("[%s] deleting namespace for network %s", ns.Name, bsnc.GetNetworkName())

	nsInfo, err := bsnc.deleteNamespaceLocked(ns.Name)
	if err != nil {
		return err
	}
	if nsInfo == nil {
		return nil
	}
	defer nsInfo.Unlock()

	if err := bsnc.multicastDeleteNamespace(ns, nsInfo); err != nil {
		return fmt.Errorf("failed to delete multicast namespace error %v", err)
	}
	return nil
}

// WatchNetworkPolicy starts the watching of networkpolicy resource and calls
// back the appropriate handler logic
func (bsnc *BaseUserDefinedNetworkController) WatchNetworkPolicy() error {
	if bsnc.netPolicyHandler != nil {
		return nil
	}
	handler, err := bsnc.retryNetworkPolicies.WatchResource()
	if err != nil {
		return err
	}
	bsnc.netPolicyHandler = handler
	return nil
}

// WatchMultiNetworkPolicy starts the watching of multinetworkpolicy resource and calls
// back the appropriate handler logic
func (bsnc *BaseUserDefinedNetworkController) WatchMultiNetworkPolicy() error {
	if bsnc.multiNetPolicyHandler != nil {
		return nil
	}
	handler, err := bsnc.retryMultiNetworkPolicies.WatchResource()
	if err != nil {
		return err
	}
	bsnc.multiNetPolicyHandler = handler
	return nil
}

// cleanupGatewayRoutersForNetworkFromDB discovers all gateway routers for the given network from
// the NB DB (by ExternalIDs and GWRouterPrefix) and cleans each one via a dummy GatewayManager.
// Used when gateway managers are empty (e.g. dummy controller or stale cleanup) so cleanup works
// even when nodes are gone.
func cleanupGatewayRoutersForNetworkFromDB(nbClient libovsdbclient.Client,
	netInfo util.NetInfo,
	clusterRouterName, joinSwitchName string,
) error {
	var errs []error
	networkName := netInfo.GetNetworkName()
	pred := func(lr *nbdb.LogicalRouter) bool {
		return lr.ExternalIDs[types.NetworkExternalID] == networkName &&
			strings.HasPrefix(lr.Name, types.GWRouterPrefix)
	}
	routers, err := libovsdbops.FindLogicalRoutersWithPredicate(nbClient, pred)
	if err != nil {
		return fmt.Errorf("failed to find gateway routers for network %s: %w", networkName, err)
	}
	for _, lr := range routers {
		nodeName := netInfo.RemoveNetworkScopeFromName(util.GetWorkerFromGatewayRouter(lr.Name))
		gw := NewGatewayManagerForCleanup(nbClient, netInfo, clusterRouterName, joinSwitchName, lr.Name, nodeName)
		if err := gw.Cleanup(); err != nil {
			errs = append(errs, fmt.Errorf("failed to cleanup gateway router %s for network %q (node %s): %w", lr.Name, networkName, nodeName, err))
		}
	}
	return utilerrors.Join(errs...)
}

// cleanupLoadBalancerGroups removes load balancer groups for a user-defined network controller.
// When LB group UUIDs are known (normal controller), they are deleted directly by UUID.
// Otherwise (dummy/stale cleanup controller), the groups are looked up by network-scoped name.
func cleanupLoadBalancerGroups(nbClient libovsdbclient.Client,
	netInfo util.NetInfo,
	switchLBGroupUUID, clusterLBGroupUUID, routerLBGroupUUID string,
) {
	networkName := netInfo.GetNetworkName()
	if switchLBGroupUUID != "" || clusterLBGroupUUID != "" || routerLBGroupUUID != "" {
		lbGroups := make([]*nbdb.LoadBalancerGroup, 0, 3)
		for _, lbGroupUUID := range []string{switchLBGroupUUID, clusterLBGroupUUID, routerLBGroupUUID} {
			if lbGroupUUID != "" {
				lbGroups = append(lbGroups, &nbdb.LoadBalancerGroup{UUID: lbGroupUUID})
			}
		}
		if err := libovsdbops.DeleteLoadBalancerGroups(nbClient, lbGroups); err != nil {
			klog.Errorf("Failed to delete load balancer groups on network: %q, error: %v", networkName, err)
		}
		return
	}
	// Dummy controller (e.g. stale UDN cleanup): find LB groups by network-scoped name and delete them
	names := map[string]bool{
		netInfo.GetNetworkScopedLoadBalancerGroupName(types.ClusterLBGroupName):       true,
		netInfo.GetNetworkScopedLoadBalancerGroupName(types.ClusterSwitchLBGroupName): true,
		netInfo.GetNetworkScopedLoadBalancerGroupName(types.ClusterRouterLBGroupName): true,
	}
	staleLBGroups, err := libovsdbops.FindLoadBalancerGroupsWithPredicate(nbClient, func(g *nbdb.LoadBalancerGroup) bool {
		return names[g.Name]
	})
	if err != nil {
		klog.Errorf("Failed to find load balancer groups for stale network %q: %v", networkName, err)
	} else if len(staleLBGroups) > 0 {
		if err := libovsdbops.DeleteLoadBalancerGroups(nbClient, staleLBGroups); err != nil {
			klog.Errorf("Failed to delete load balancer groups on stale network: %q, error: %v", networkName, err)
		}
	}
}

// cleanupPolicyLogicalEntities cleans up all the port groups and address sets that belong to the given controller
func cleanupPolicyLogicalEntities(nbClient libovsdbclient.Client, ops []ovsdb.Operation, controllerName string) ([]ovsdb.Operation, error) {
	var err error
	portGroupPredicate := func(item *nbdb.PortGroup) bool {
		return item.ExternalIDs[libovsdbops.OwnerControllerKey.String()] == controllerName
	}
	ops, err = libovsdbops.DeletePortGroupsWithPredicateOps(nbClient, ops, portGroupPredicate)
	if err != nil {
		return ops, fmt.Errorf("failed to get ops to delete port groups owned by controller %s", controllerName)
	}

	// Skip PodSelector address sets - those are owned by the shared AddressSetManager
	// and cleaned up via AddressSetManager.CleanupForController in the controller's cleanup().
	asPredicate := func(item *nbdb.AddressSet) bool {
		return item.ExternalIDs[libovsdbops.OwnerControllerKey.String()] == controllerName &&
			item.ExternalIDs[libovsdbops.OwnerTypeKey.String()] != libovsdbops.PodSelectorOwnerType
	}
	ops, err = libovsdbops.DeleteAddressSetsWithPredicateOps(nbClient, ops, asPredicate)
	if err != nil {
		return ops, fmt.Errorf("failed to get ops to delete address sets owned by controller %s", controllerName)
	}
	return ops, nil
}

// buildUDNEgressSNAT is used to build the conditional SNAT required on L3 and L2 UDNs to
// steer traffic correctly via mp0 when leaving OVN to the host
func (bsnc *BaseUserDefinedNetworkController) buildUDNEgressSNAT(localPodSubnets []*net.IPNet, outputPort string, isUDNAdvertised bool) ([]*nbdb.NAT, error) {
	if len(localPodSubnets) == 0 {
		return nil, nil // nothing to do
	}
	var snats []*nbdb.NAT
	var masqIP *udn.MasqueradeIPs
	var err error
	networkID := bsnc.GetNetworkID()
	// calculate MAC
	dstMac := util.IPAddrToHWAddr(bsnc.GetNodeManagementIP(localPodSubnets[0]).IP)
	dstMacMatch := getMasqueradeManagementIPSNATMatch(dstMac.String())

	extIDs := map[string]string{
		types.NetworkExternalID:  bsnc.GetNetworkName(),
		types.TopologyExternalID: bsnc.TopologyType(),
	}

	var nodeIPsAS, svcIPsAS addressset.AddressSet
	if isUDNAdvertised {
		// For advertised networks, we need to SNAT any traffic leaving the
		// pods from these networks towards the node IPs in the cluster. In
		// order to do such a conditional SNAT, we need an address set that
		// contains the node IPs in the cluster. Re-use the shared cluster node
		// IP address set owned by the address set manager.
		nodeIPsASIDs, err := bsnc.addressSetManager.EnsureClusterNodeIPsAddressSet(addresssetmanager.ClusterNodeIPsRouteAdvertisementsBackRef)
		if err != nil {
			return nil, fmt.Errorf("failed to ensure cluster node IP address set for route advertisements: %w", err)
		}
		nodeIPsAS, err = bsnc.addressSetFactory.GetAddressSet(nodeIPsASIDs)
		if err != nil {
			return nil, fmt.Errorf("failed to get address set with IDs %v: %w", nodeIPsASIDs, err)
		}

		// We also need to SNAT any traffic leaving the pods from these
		// networks towards the default network service cluster IPs
		// accessible from UDNs: we want the reply traffic to hit the
		// masquerade IP rule rather than the UDN subnet ip rule to allow
		// for overlaps in VRF-Lite configurations
		svcIPsASIDs := udnenabledsvc.GetAddressSetDBIDs()
		svcIPsAS, err = bsnc.addressSetFactory.GetAddressSet(svcIPsASIDs)
		if err != nil {
			return nil, fmt.Errorf("failed to get address set with IDs %v: %w", svcIPsASIDs, err)
		}
	}

	for _, localPodSubnet := range localPodSubnets {
		snatMatch := dstMacMatch
		ipFamily := utilnet.IPv4
		masqIP, err = udn.AllocateV4MasqueradeIPs(networkID)
		if utilnet.IsIPv6CIDR(localPodSubnet) {
			masqIP, err = udn.AllocateV6MasqueradeIPs(networkID)
			ipFamily = utilnet.IPv6
		}
		if err != nil {
			return nil, err
		}
		if masqIP == nil {
			return nil, fmt.Errorf("masquerade IP cannot be empty network %s (%d): %v", bsnc.GetNetworkName(), networkID, err)
		}

		if isUDNAdvertised && config.Gateway.Mode == config.GatewayModeShared {
			addedAllowedExtIPsSNAT := false
			// OVN NAT.allowed_ext_ips accepts a single Address_Set, so create one
			// SNAT per allowed destination set.
			for _, allowedExtIPsAS := range []addressset.AddressSet{nodeIPsAS, svcIPsAS} {
				allowedExtIPs := getAddressSetUUIDForIPFamily(ipFamily, allowedExtIPsAS)
				if allowedExtIPs == "" {
					continue
				}
				snats = append(snats, libovsdbops.BuildSNATWithAllowedExtIPs(
					&masqIP.ManagementPort.IP,
					localPodSubnet,
					outputPort,
					extIDs,
					"",
					allowedExtIPs,
				))
				addedAllowedExtIPsSNAT = true
			}
			if !addedAllowedExtIPsSNAT {
				return nil, fmt.Errorf("failed to build allowed_ext_ips SNAT for advertised network %s, subnet %s: no address set UUID for IPv%s",
					bsnc.GetNetworkName(), localPodSubnet, ipFamily)
			}
			continue // move to the next pod subnet
		}

		if isUDNAdvertised {
			additionalSNATMatch := getClusterNodesDestinationBasedSNATMatch(ipFamily, nodeIPsAS, svcIPsAS)
			if additionalSNATMatch != "" {
				snatMatch = fmt.Sprintf("%s && %s", snatMatch, additionalSNATMatch)
			}
		}

		// For noOverlay mode with outboundSNAT enabled in local gateway mode, add exempted_ext_ips
		// to prevent SNATing pod-to-pod traffic within the same CUDN while still SNATing pod-to-external traffic.
		// This SNAT is on ovn_cluster_router, which is used in local gateway mode.
		var snat *nbdb.NAT
		if bsnc.GetNetInfo().Transport() == types.NetworkTransportNoOverlay &&
			bsnc.GetNetInfo().OutboundSNAT() == types.NoOverlaySNATEnabled &&
			config.Gateway.Mode == config.GatewayModeLocal {
			snatMatch = ""
			v4UUID, v6UUID, err := getNoOverlaySNATExemptionAsUUID(bsnc.addressSetFactory, bsnc.GetNetInfo(), bsnc.controllerName)
			if err != nil {
				return nil, fmt.Errorf("failed to get no-overlay SNAT exemption address set UUID: %w", err)
			}
			// Use the appropriate UUID based on IP family
			exemptedExtIPs := v4UUID
			if ipFamily == utilnet.IPv6 {
				exemptedExtIPs = v6UUID
			}
			snat = libovsdbops.BuildSNATWithExemptedExtIPs(
				&masqIP.ManagementPort.IP,
				localPodSubnet,
				outputPort,
				extIDs,
				snatMatch,
				exemptedExtIPs,
			)
		} else {
			snat = libovsdbops.BuildSNATWithMatch(
				&masqIP.ManagementPort.IP,
				localPodSubnet,
				outputPort,
				extIDs,
				snatMatch,
			)
		}
		snats = append(snats, snat)
	}

	return snats, nil
}

func getAddressSetUUIDForIPFamily(ipFamily utilnet.IPFamily, as addressset.AddressSet) string {
	if as == nil {
		return ""
	}
	v4UUID, v6UUID := as.GetASUUID()
	if ipFamily == utilnet.IPv6 {
		return v6UUID
	}
	return v4UUID
}

func getMasqueradeManagementIPSNATMatch(dstMac string) string {
	return fmt.Sprintf("eth.dst == %s", dstMac)
}

// getClusterNodesDestinationBasedSNATMatch creates destination-based SNAT match
// for the specified IP family. Returns an empty string if there is no address
// set for the provided IP family.
func getClusterNodesDestinationBasedSNATMatch(ipFamily utilnet.IPFamily, addressSets ...addressset.AddressSet) string {
	asMatches := make([]string, 0, len(addressSets))
	for _, as := range addressSets {
		asIPv4, asIPv6 := as.GetASHashNames()
		switch {
		case ipFamily == utilnet.IPv4 && asIPv4 != "":
			asMatches = append(asMatches, fmt.Sprintf("ip4.dst == $%s", asIPv4))
		case ipFamily == utilnet.IPv6 && asIPv6 != "":
			asMatches = append(asMatches, fmt.Sprintf("ip6.dst == $%s", asIPv6))
		}
	}
	switch len(asMatches) {
	case 0:
		return ""
	case 1:
		return asMatches[0]
	default:
		return fmt.Sprintf("(%s)", strings.Join(asMatches, " || "))
	}
}

func (bsnc *BaseUserDefinedNetworkController) requireDHCP(pod *corev1.Pod) bool {
	// Configure DHCP only for kubevirt VMs layer2 primary udn with subnets
	return kubevirt.IsPodOwnedByVirtualMachine(pod) &&
		util.IsNetworkSegmentationSupportEnabled() &&
		bsnc.IsPrimaryNetwork() &&
		bsnc.TopologyType() == types.Layer2Topology
}

func (bsnc *BaseUserDefinedNetworkController) setPodLogicalSwitchPortAddressesAndEnabledField(
	pod *corev1.Pod, nadKey string, mac string, ips []string, enabled bool, ops []ovsdb.Operation,
) ([]ovsdb.Operation, *nbdb.LogicalSwitchPort, error) {
	lsp := &nbdb.LogicalSwitchPort{Name: bsnc.GetLogicalPortName(pod, nadKey)}
	lsp.Enabled = ptr.To(enabled)
	customFields := []libovsdbops.ModelUpdateField{
		libovsdbops.LogicalSwitchPortEnabled,
		libovsdbops.LogicalSwitchPortAddresses,
	}
	if !enabled {
		lsp.Addresses = nil
	} else {
		if len(mac) == 0 || len(ips) == 0 {
			return nil, nil, fmt.Errorf("failed to configure addresses for lsp, missing mac and ips for pod %s", pod.Name)
		}

		// Remove length
		for i, ip := range ips {
			ips[i] = strings.Split(ip, "/")[0]
		}

		lsp.Addresses = []string{
			strings.Join(append([]string{mac}, ips...), " "),
		}

		if bsnc.MACSecurityMode() == types.MACSecurityModeDisabled {
			lsp.Addresses = append(lsp.Addresses, "unknown")
		}
	}
	switchName, err := bsnc.getExpectedSwitchName(pod)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to fetch switch name for pod %s: %w", pod.Name, err)
	}
	ops, err = libovsdbops.UpdateLogicalSwitchPortsOnSwitchWithCustomFieldsOps(bsnc.nbClient, ops, &nbdb.LogicalSwitch{Name: switchName}, customFields, lsp)
	if err != nil {
		return nil, nil, fmt.Errorf("failed updating logical switch port %+v on switch %s: %w", *lsp, switchName, err)
	}
	return ops, lsp, nil
}

func (bsnc *BaseUserDefinedNetworkController) disableLiveMigrationSourceLSPOps(
	kubevirtLiveMigrationStatus *kubevirt.LiveMigrationStatus,
	nadKey string, ops []ovsdb.Operation,
) ([]ovsdb.Operation, error) {

	// Only disable the source LSP if it exists at this zone
	if !bsnc.hasPodLogicalPort(kubevirtLiveMigrationStatus.SourcePod) {
		return ops, nil
	}

	ops, _, err := bsnc.setPodLogicalSwitchPortAddressesAndEnabledField(kubevirtLiveMigrationStatus.SourcePod, nadKey, "", nil, false, ops)
	return ops, err
}

func (bsnc *BaseUserDefinedNetworkController) enableSourceLSPFailedLiveMigration(ctx context.Context, pod *corev1.Pod, nadKey string, mac string, ips []string) error {
	kubevirtLiveMigrationStatus, err := kubevirt.DiscoverLiveMigrationStatus(bsnc.watchFactory.PodCoreInformer().Lister(), pod)
	if err != nil {
		return fmt.Errorf("failed to discover Live-migration status after pod termination: %w", err)
	}
	if kubevirtLiveMigrationStatus == nil ||
		pod.Name != kubevirtLiveMigrationStatus.TargetPod.Name ||
		kubevirtLiveMigrationStatus.State != kubevirt.LiveMigrationFailed {
		return nil
	}

	// Only re-enable the source LSP if it exists at this zone
	if !bsnc.hasPodLogicalPort(kubevirtLiveMigrationStatus.SourcePod) {
		return nil
	}

	// make sure sourcePod lsp is enabled if migration failed after DomainReady was set.
	ops, _, err := bsnc.setPodLogicalSwitchPortAddressesAndEnabledField(kubevirtLiveMigrationStatus.SourcePod, nadKey, mac, ips, true, nil)
	if err != nil {
		return fmt.Errorf("failed to set source Pod lsp to enabled after migration failed: %w", err)
	}
	_, err = libovsdbops.TransactAndCheckWithContext(ctx, bsnc.nbClient, ops)
	if err != nil {
		return fmt.Errorf("failed transacting operations %+v: %w", ops, err)
	}

	return nil
}

// hasPodLogicalPort On localnet topologies with interconnect the pod's LSP lives only on the
// node where the pod was scheduled
func (bsnc *BaseUserDefinedNetworkController) hasPodLogicalPort(pod *corev1.Pod) bool {
	return pod != nil && (bsnc.isPodScheduledOnLocalNode(pod) || bsnc.isLayer2WithInterconnectTransport())
}

func nodesToInterfaces(nodes []*corev1.Node) []interface{} {
	objs := make([]interface{}, 0, len(nodes))
	for _, node := range nodes {
		objs = append(objs, node)
	}
	return objs
}

func nodeSubnetChangedForUDN(oldNode, newNode *corev1.Node, netName string, oldState, newState *nodecontroller.NodeAnnotationState) bool {
	if !util.NodeSubnetAnnotationChanged(oldNode, newNode) {
		return false
	}
	return nodecontroller.NodeSubnetAnnotationChangedForNetworkWithState(oldState, newState, netName)
}
