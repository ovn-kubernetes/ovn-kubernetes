// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	libovsdbcache "github.com/ovn-kubernetes/libovsdb/cache"
	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	libovsdbmodel "github.com/ovn-kubernetes/libovsdb/model"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/generator/udn"
	ovsops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/bridgeconfig"
	nodetypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/vswitchd"
)

// OpenflowManager defines the methods of openflowManager
// which can be externally available.
type OpenflowManager interface {
	GetMacBindingSourceForUplinks() map[string]string
	RegisterUplinkCallback(func(string))
}

// FlowManagerOps is a function-based implementation of OpenFlowManager.
// Callers out of pkg/node/ construct it by binding the openflowManager methods.
// Used by GetOpenflowManager in DefaultNodeNetworkController.
type OpenflowManagerOps struct {
	GetMacBindingSourceForUplinksFn func() map[string]string
	RegisterUplinkCallbackFn        func(func(string))
}

func (f *OpenflowManagerOps) GetMacBindingSourceForUplinks() map[string]string {
	return f.GetMacBindingSourceForUplinksFn()
}

func (f *OpenflowManagerOps) RegisterUplinkCallback(fn func(string)) {
	f.RegisterUplinkCallbackFn(fn)
}

type openflowManager struct {
	patchRefreshRunning atomic.Bool

	defaultBridge         *openflowBridge
	externalGatewayBridge *openflowBridge
	uplinkBridgesMu       sync.Mutex
	uplinkBridges         map[string]*openflowBridge
	// reconcileUplinkSource, if set, is invoked with a network name whenever an
	// uplink group's designated source (defaultNetwork) changes. Must be non-blocking
	// and must not call back into the openflow manager.
	reconcileUplinkSource func(string)
	staticFlowsMu         sync.Mutex
	staticFlowsSet        bool
	staticFlowHostIPs     []net.IP
	staticFlowHostSubnets []*net.IPNet
	pmtudFlowIPs          map[string][]string // protected by staticFlowsMu
	resyncServices        func(*bridgeconfig.BridgeConfiguration) error
	// Only the Run loop queues and retries Service replays.
	pendingNetworks      sets.Set[string]
	pendingNamespaces    sets.Set[string]
	resyncSharedServices func(networks, namespaces []string) error
	// localnetPortChan coalesces OVSDB events that may change whether a managed
	// bridge has a localnet topology patch port.
	localnetPortChan chan struct{}
	// channel to indicate we need to update flows immediately
	flowChan  chan struct{}
	ovsClient libovsdbclient.Client
}

type openflowBridge struct {
	*bridgeconfig.BridgeConfiguration
	// flow cache, use map instead of array for readability when debugging
	flowCache       map[string][]string
	flowMutex       sync.Mutex
	groupCache      map[string][]string
	groupMutex      sync.Mutex
	installedGroups map[string]string // group definition or empty if uncertain, protected by syncMutex
	syncMutex       sync.Mutex
	// Gateway setup can sync an Uplink concurrently with the Run loop.
	portCheckFailed atomic.Bool
	// A Service can read OVS ports without holding a lock. Check this
	// generation under syncMutex before publishing the resulting flows.
	patchGeneration atomic.Uint64
	serviceFlows    map[string]serviceFlow // protected by syncMutex
	// The Run loop writes this under both staticFlowsMu and syncMutex.
	patchFlowsNeedRefresh bool
	// A rebuilt cache may still need to reach OVS. Protected by syncMutex.
	patchSyncPending bool
	// Only the Run loop replays Services.
	servicesNeedResync bool
}

// defaultOpenFlowBridgeSetName is an internal target name, not an OVS bridge.
// It means the default bridge and, when configured, the external gateway bridge.
// Its length prevents it from colliding with a Linux interface name.
const defaultOpenFlowBridgeSetName = "<default-bridge-set>"

func openflowBridgeTargetDisplayName(targetName string) string {
	if targetName == defaultOpenFlowBridgeSetName {
		return "default bridge set"
	}
	return targetName
}

func newOpenflowBridge(bridge *bridgeconfig.BridgeConfiguration) *openflowBridge {
	return &openflowBridge{
		BridgeConfiguration: bridge,
		flowCache:           make(map[string][]string),
		groupCache:          make(map[string][]string),
		installedGroups:     make(map[string]string),
	}
}

var openFlowGroupIDRegexp = regexp.MustCompile(`(?:^|,)group_id=([^,]+)`)

const localnetPortEventDebounce = 100 * time.Millisecond

// UTILs Needed for UDN (also leveraged for default netInfo) in openflowmanager

func (c *openflowManager) getDefaultBridgePortConfigurations() ([]*bridgeconfig.BridgeUDNConfiguration, string, string) {
	return c.defaultBridge.GetPortConfigurations()
}

func (c *openflowManager) forEachUplinkBridge(fn func(bridgeName string, bridge *openflowBridge) error) error {
	for bridgeName, bridge := range c.uplinkBridgeSnapshot() {
		if err := fn(bridgeName, bridge); err != nil {
			return err
		}
	}
	return nil
}

func (c *openflowManager) uplinkBridgeSnapshot() map[string]*openflowBridge {
	c.uplinkBridgesMu.Lock()
	defer c.uplinkBridgesMu.Unlock()

	bridges := make(map[string]*openflowBridge, len(c.uplinkBridges))
	for bridgeName, bridge := range c.uplinkBridges {
		bridges[bridgeName] = bridge
	}
	return bridges
}

func (c *openflowManager) addNetwork(bridgeName string, bridge *bridgeconfig.BridgeConfiguration, nInfo util.NetInfo,
	nodeSubnets, mgmtIPs []*net.IPNet, masqCTMark, pktMark uint, v6MasqIPs, v4MasqIPs *udn.MasqueradeIPs) error {
	if bridge != nil {
		defaultUplinkBridgeNetConfigName, err := c.addNetworkToUplinkBridge(bridgeName, bridge, nInfo, nodeSubnets, mgmtIPs, masqCTMark, pktMark,
			v6MasqIPs, v4MasqIPs)
		if err != nil {
			return err
		}
		c.notifyUplinkBridgeNetworksChange(defaultUplinkBridgeNetConfigName)
		return nil
	}
	return c.addNetworkToDefaultBridgeSet(nInfo, nodeSubnets, mgmtIPs, masqCTMark, pktMark, v6MasqIPs, v4MasqIPs)
}

func (c *openflowManager) addNetworkToDefaultBridgeSet(nInfo util.NetInfo, nodeSubnets, mgmtIPs []*net.IPNet, masqCTMark, pktMark uint, v6MasqIPs, v4MasqIPs *udn.MasqueradeIPs) error {
	if err := c.defaultBridge.AddNetworkConfig(nInfo, nodeSubnets, mgmtIPs, masqCTMark, pktMark, v6MasqIPs, v4MasqIPs); err != nil {
		return err
	}
	if c.externalGatewayBridge != nil {
		if err := c.externalGatewayBridge.AddNetworkConfig(nInfo, nodeSubnets, mgmtIPs, masqCTMark, pktMark, v6MasqIPs, v4MasqIPs); err != nil {
			return err
		}
	}
	return nil
}

// notifyUplinkBridgeNetworksChange calls the reconcileUplinkSource callback when set
// only when networkName is not empty.
func (c *openflowManager) notifyUplinkBridgeNetworksChange(networkName string) {
	if c.reconcileUplinkSource != nil {
		if networkName != "" {
			c.reconcileUplinkSource(networkName)
		}
	}
}

func (c *openflowManager) addNetworkToUplinkBridge(bridgeName string, bridge *bridgeconfig.BridgeConfiguration,
	nInfo util.NetInfo, nodeSubnets, mgmtIPs []*net.IPNet, masqCTMark, pktMark uint,
	v6MasqIPs, v4MasqIPs *udn.MasqueradeIPs) (string, error) {
	c.uplinkBridgesMu.Lock()
	defer c.uplinkBridgesMu.Unlock()
	uplinkBridge, found := c.uplinkBridges[bridgeName]
	if !found {
		uplinkBridge = newOpenflowBridge(bridge)
		c.uplinkBridges[bridgeName] = uplinkBridge
	}
	hasNetworkConfigs := uplinkBridge.HasNetworkConfigs()
	err := uplinkBridge.AddNetworkConfig(nInfo, nodeSubnets, mgmtIPs, masqCTMark, pktMark, v6MasqIPs, v4MasqIPs)
	if err != nil {
		return "", err
	}

	if !hasNetworkConfigs {
		return uplinkBridge.GetSourceNetworkConfigName(), nil
	}
	return "", nil
}

func (c *openflowManager) delNetwork(nInfo util.NetInfo, targetName string) error {
	if targetName != defaultOpenFlowBridgeSetName {
		defaultUplinkBridgeNetConfigName, err := c.delNetworkFromUplinkBridge(nInfo, targetName)
		if err != nil {
			return err
		}
		c.notifyUplinkBridgeNetworksChange(defaultUplinkBridgeNetConfigName)
		return nil
	}
	c.delNetworkFromDefaultBridgeSet(nInfo)
	return nil
}

func (c *openflowManager) delNetworkFromDefaultBridgeSet(nInfo util.NetInfo) {
	c.defaultBridge.DelNetworkConfig(nInfo)
	if c.externalGatewayBridge != nil {
		c.externalGatewayBridge.DelNetworkConfig(nInfo)
	}
}

func (c *openflowManager) delNetworkFromUplinkBridge(nInfo util.NetInfo, bridgeName string) (string, error) {
	c.uplinkBridgesMu.Lock()
	defer c.uplinkBridgesMu.Unlock()

	bridge, found := c.uplinkBridges[bridgeName]
	if !found {
		return "", nil
	}
	previousSource := bridge.GetSourceNetworkConfigName()
	bridge.DelNetworkConfig(nInfo)
	if bridge.HasNetworkConfigs() {
		if previousSource == nInfo.GetNetworkName() {
			return bridge.GetSourceNetworkConfigName(), nil
		}
		return "", nil
	}

	bridge.resetFlowCacheToNormal()
	if err := bridge.syncFlows(); err != nil {
		// An admin may delete the Uplink bridge before its last network is
		// torn down: nothing is left to clean up, stop tracking it.
		if _, lookupErr := ovsops.GetBridge(c.ovsClient, bridgeName); errors.Is(lookupErr, libovsdbclient.ErrNotFound) {
			klog.Infof("Uplink bridge %s no longer exists, treating its flows as cleaned up", bridgeName)
			delete(c.uplinkBridges, bridgeName)
			return "", nil
		}
		return "", fmt.Errorf("failed to clean up unused uplink bridge %s flows: %w", bridgeName, err)
	}
	delete(c.uplinkBridges, bridgeName)
	return "", nil
}

func (c *openflowManager) setNetworkOfPatchPort(targetName, networkName string) error {
	setPort := func(bridge *openflowBridge) error {
		err := bridge.SetNetworkOfPatchPort(networkName, c.patchRefreshRunning.Load())
		if errors.Is(err, bridgeconfig.ErrPatchRefreshPending) {
			// The OVS event may have arrived before the network was registered.
			c.notifyLocalnetPortChange()
		}
		return err
	}
	if targetName == defaultOpenFlowBridgeSetName {
		if err := setPort(c.defaultBridge); err != nil {
			return fmt.Errorf("failed to set default bridge patch port: %w", err)
		}
		if c.externalGatewayBridge != nil {
			if err := setPort(c.externalGatewayBridge); err != nil {
				return fmt.Errorf("failed to set external gateway bridge patch port: %w", err)
			}
		}
		return nil
	}

	bridge, found := c.getUplinkBridge(targetName)
	if !found {
		return fmt.Errorf("uplink bridge %s not found", targetName)
	}
	if err := setPort(bridge); err != nil {
		return fmt.Errorf("failed to set uplink bridge %s patch port: %w", targetName, err)
	}
	return nil
}

func (c *openflowManager) getUplinkBridge(bridgeName string) (*openflowBridge, bool) {
	c.uplinkBridgesMu.Lock()
	defer c.uplinkBridgesMu.Unlock()
	bridge, found := c.uplinkBridges[bridgeName]
	return bridge, found
}

func (c *openflowManager) syncUplinkBridgeFlows(bridgeName string) (bool, error) {
	c.uplinkBridgesMu.Lock()
	defer c.uplinkBridgesMu.Unlock()

	bridge, found := c.uplinkBridges[bridgeName]
	if !found {
		return false, nil
	}
	bridge.syncMutex.Lock()
	defer bridge.syncMutex.Unlock()
	if bridge.portCheckFailed.Load() || bridge.patchFlowsNeedRefresh {
		// Reported as not found: a gateway programming the bridge retries,
		// while a network leaving it only needs its configuration dropped.
		klog.Errorf("Skipping flow sync for bridge %s until its ports and flows are ready", bridgeName)
		return false, nil
	}
	if _, err := bridge.syncFlowsLocked(); err != nil {
		return true, fmt.Errorf("failed to sync flows for uplink bridge %s: %w", bridgeName, err)
	}
	return true, nil
}

func (c *openflowManager) doWithUplinkBridgeForNetwork(nInfo util.NetInfo, fn func(*openflowBridge) error) (bool, error) {
	foundBridge := false
	err := c.forEachUplinkBridge(func(_ string, bridge *openflowBridge) error {
		if foundBridge {
			return nil
		}
		if bridge.GetNetworkConfig(nInfo.GetNetworkName()) != nil {
			foundBridge = true
			return fn(bridge)
		}
		return nil
	})
	return foundBridge, err
}

func (c *openflowManager) getNetworkConfig(nInfo util.NetInfo) *bridgeconfig.BridgeUDNConfiguration {
	if netConfig := c.defaultBridge.GetNetworkConfig(nInfo.GetNetworkName()); netConfig != nil {
		return netConfig
	}
	var netConfig *bridgeconfig.BridgeUDNConfiguration
	_, _ = c.doWithUplinkBridgeForNetwork(nInfo, func(bridge *openflowBridge) error {
		netConfig = bridge.GetNetworkConfig(nInfo.GetNetworkName())
		return nil
	})
	return netConfig
}

func (c *openflowManager) getBridgeForNetwork(nInfo util.NetInfo) *openflowBridge {
	selected := c.defaultBridge
	_, _ = c.doWithUplinkBridgeForNetwork(nInfo, func(bridge *openflowBridge) error {
		selected = bridge
		return nil
	})
	return selected
}

func (c *openflowManager) getActiveNetwork(nInfo util.NetInfo) *bridgeconfig.BridgeUDNConfiguration {
	if netConfig := c.defaultBridge.GetActiveNetworkBridgeConfigCopy(nInfo.GetNetworkName()); netConfig != nil {
		return netConfig
	}
	var netConfig *bridgeconfig.BridgeUDNConfiguration
	_, _ = c.doWithUplinkBridgeForNetwork(nInfo, func(bridge *openflowBridge) error {
		netConfig = bridge.GetActiveNetworkBridgeConfigCopy(nInfo.GetNetworkName())
		return nil
	})
	return netConfig
}

// END UDN UTILs

func (c *openflowManager) getDefaultBridgeName() string {
	return c.defaultBridge.GetBridgeName()
}

func (c *openflowManager) getDefaultBridgeMAC() net.HardwareAddr {
	return c.defaultBridge.GetMAC()
}

func (c *openflowManager) setDefaultBridgeMAC(macAddr net.HardwareAddr) {
	c.defaultBridge.SetMAC(macAddr)
}

// setDefaultBridgeGARPDrop is used to enable or disable whether openflow manager generates ovs flows and adds them to
// the default ext bridge to drop GARP
func (c *openflowManager) setDefaultBridgeGARPDrop(isDropped bool) {
	c.defaultBridge.SetDropGARP(isDropped)
}

func (b *openflowBridge) updateFlowCacheEntry(key string, flows []string) {
	b.flowMutex.Lock()
	defer b.flowMutex.Unlock()
	if b.flowCache == nil {
		b.flowCache = make(map[string][]string)
	}
	b.flowCache[key] = flows
}

func (b *openflowBridge) deleteFlowsByKey(key string) {
	b.flowMutex.Lock()
	delete(b.flowCache, key)
	b.flowMutex.Unlock()
	b.deleteGroupsByKey(key)
}

func (b *openflowBridge) getFlowsByKey(key string) []string {
	b.flowMutex.Lock()
	defer b.flowMutex.Unlock()
	return b.flowCache[key]
}

func (b *openflowBridge) updateGroupCacheEntry(key string, groups []string) {
	b.groupMutex.Lock()
	defer b.groupMutex.Unlock()
	if len(groups) == 0 {
		delete(b.groupCache, key)
		return
	}
	if b.groupCache == nil {
		b.groupCache = make(map[string][]string)
	}
	b.groupCache[key] = groups
}

func (b *openflowBridge) deleteGroupsByKey(key string) {
	b.groupMutex.Lock()
	defer b.groupMutex.Unlock()
	delete(b.groupCache, key)
}

func (b *openflowBridge) getGroupsByKey(key string) []string {
	b.groupMutex.Lock()
	defer b.groupMutex.Unlock()
	return b.groupCache[key]
}

func (b *openflowBridge) resetFlowCacheToNormal() {
	b.syncMutex.Lock()
	defer b.syncMutex.Unlock()
	b.replaceFlowCacheLocked(map[string][]string{
		"NORMAL": {fmt.Sprintf("table=0,priority=0,actions=%s\n", util.NormalAction)},
	})
}

// Publish flows and discard stale service groups together, excluding any sync.
func (b *openflowBridge) replaceFlowCacheLocked(flows map[string][]string) {
	clear(b.serviceFlows)
	b.flowMutex.Lock()
	defer b.flowMutex.Unlock()
	b.groupMutex.Lock()
	defer b.groupMutex.Unlock()
	b.flowCache = flows
	b.groupCache = map[string][]string{}
}

func (b *openflowBridge) updateStaticFlowCache(flows []string) bool {
	b.flowMutex.Lock()
	defer b.flowMutex.Unlock()
	changed := !stringListsEqual(b.flowCache["DEFAULT"], flows)
	if b.flowCache == nil {
		b.flowCache = make(map[string][]string)
	}
	b.flowCache["NORMAL"] = []string{fmt.Sprintf("table=0,priority=0,actions=%s\n", util.NormalAction)}
	b.flowCache["DEFAULT"] = flows
	return changed
}

func (b *openflowBridge) flows() []string {
	b.flowMutex.Lock()
	defer b.flowMutex.Unlock()
	return flattenFlowCacheEntries(b.flowCache)
}

func (c *openflowManager) updateFlowCacheEntry(key string, flows []string) {
	c.defaultBridge.updateFlowCacheEntry(key, flows)
}

func (c *openflowManager) deleteFlowsByKey(key string) {
	c.defaultBridge.deleteFlowsByKey(key)
}

func (c *openflowManager) getFlowsByKey(key string) []string {
	return c.defaultBridge.getFlowsByKey(key)
}

func (c *openflowManager) updateGroupCacheEntry(key string, groups []string) {
	c.defaultBridge.updateGroupCacheEntry(key, groups)
}

func (c *openflowManager) getGroupsByKey(key string) []string {
	return c.defaultBridge.getGroupsByKey(key)
}

func (c *openflowManager) updateExBridgeFlowCacheEntry(key string, flows []string) {
	c.externalGatewayBridge.updateFlowCacheEntry(key, flows)
}

type serviceFlow struct {
	network   string
	namespace string
	bypass    *serviceBypass
}

// The caller holds syncMutex so patch recovery sees the rules, groups and
// their network together.
func (b *openflowBridge) updateServiceFlowsLocked(key string, svc serviceFlow, flows, groups []string) {
	if len(flows) == 0 {
		b.deleteServiceFlowsLocked(key)
		return
	}
	// Default network steering never depends on a UDN patch.
	if svc.network != types.DefaultNetworkName || svc.bypass != nil {
		if b.serviceFlows == nil {
			b.serviceFlows = make(map[string]serviceFlow)
		}
		b.serviceFlows[key] = svc
	} else {
		delete(b.serviceFlows, key)
	}
	b.updateFlowCacheEntry(key, flows)
	b.updateGroupCacheEntry(key, groups)
}

func (b *openflowBridge) deleteServiceFlowsLocked(key string) {
	delete(b.serviceFlows, key)
	b.deleteFlowsByKey(key)
}

func (c *openflowManager) deleteNetworkFlowsByKey(key string, op serviceFlowOperation) {
	remove := func(b *openflowBridge) {
		b.syncMutex.Lock()
		defer b.syncMutex.Unlock()
		if b == op.keepBridge && op.keepVIPs.Has(key) && b.serviceFlows[key].network == op.keepNetwork {
			return
		}
		b.deleteServiceFlowsLocked(key)
	}
	remove(c.defaultBridge)
	_ = c.forEachUplinkBridge(func(_ string, bridge *openflowBridge) error {
		remove(bridge)
		return nil
	})
}

// A Service on another network can still send ARP or ND to a retired
// patch port. Keep its other destinations and its steering rules until replay.
func (c *openflowManager) retireServiceFlowsLocked(bridge *openflowBridge, oldPorts map[string]string, retired sets.Set[string]) {
	for key, svc := range bridge.serviceFlows {
		if _, changed := oldPorts[svc.network]; changed {
			bridge.deleteServiceFlowsLocked(key)
		} else if svc.bypass == nil {
			continue
		} else if len(retired) > 0 {
			outputs := strings.Split(svc.bypass.outputs, ",")
			keep := slices.DeleteFunc(outputs, retired.Has)
			if len(keep) != len(outputs) {
				svc.bypass.outputs = strings.Join(keep, ",")
				// The bypass is always the first rule for an ExternalIP or LoadBalancer.
				flows := slices.Clone(bridge.getFlowsByKey(key))
				flows[0] = svc.bypass.flow()
				bridge.updateFlowCacheEntry(key, flows)
			}
		}
		// Replay bypasses even for newly assigned ports with no old output.
		// Dedicated Uplinks already replay all their networks.
		if bridge == c.defaultBridge {
			if c.pendingNamespaces == nil {
				c.pendingNamespaces = sets.New[string]()
			}
			c.pendingNamespaces.Insert(svc.namespace)
		}
	}
}

func (c *openflowManager) requestFlowSync() {
	select {
	case c.flowChan <- struct{}{}:
		klog.V(5).Infof("Gateway OpenFlow sync requested")
	default:
		klog.V(5).Infof("Gateway OpenFlow sync already requested")
	}
}

func (c *openflowManager) syncFlows() {
	_, _ = c.syncBridges(false)
}

// Install replacements on all healthy bridges before any Service enqueue
// can block on a retry key. Only successful installs are eligible for replay.
func (c *openflowManager) syncBridges(retryOnly bool) ([]*openflowBridge, error) {
	var errs []error
	var synced []*openflowBridge
	syncBridge := func(bridge *openflowBridge) {
		if bridge.portCheckFailed.Load() {
			return
		}
		bridge.syncMutex.Lock()
		defer bridge.syncMutex.Unlock()
		if retryOnly && !bridge.patchSyncPending {
			// A new interface can reuse its ofport and lose its flags.
			if (bridge == c.defaultBridge || bridge == c.externalGatewayBridge) && bridge.NeedsNoFloodSync() {
				errs = append(errs, bridge.SyncNoFlood())
			}
			return
		}
		applied, err := bridge.syncFlowsLocked()
		if err != nil {
			klog.Errorf("Failed to sync flows for bridge %s: %v", bridge.GetBridgeName(), err)
		}
		if applied {
			synced = append(synced, bridge)
		}
	}
	syncBridge(c.defaultBridge)
	if c.externalGatewayBridge != nil {
		syncBridge(c.externalGatewayBridge)
	}
	for _, bridge := range c.uplinkBridgeSnapshot() {
		syncBridge(bridge)
	}
	return synced, errors.Join(errs...)
}

func (c *openflowManager) RegisterUplinkCallback(fn func(string)) {
	c.uplinkBridgesMu.Lock()
	defer c.uplinkBridgesMu.Unlock()
	c.reconcileUplinkSource = fn
}

func (c *openflowManager) GetMacBindingSourceForUplinks() map[string]string {
	c.uplinkBridgesMu.Lock()
	defer c.uplinkBridgesMu.Unlock()
	uplinkBNs := make(map[string]string, len(c.uplinkBridges))
	for _, uplinkBridge := range c.uplinkBridges {
		sourceNetworkName := uplinkBridge.GetSourceNetworkConfigName()
		netConfig := uplinkBridge.GetNetworkConfig(sourceNetworkName)
		if netConfig == nil {
			// the bridge has no network configured, so it has no uplink source
			continue
		}
		uplinkBNs[netConfig.UplinkName] = sourceNetworkName
	}
	return uplinkBNs
}

func (b *openflowBridge) syncFlows() error {
	b.syncMutex.Lock()
	defer b.syncMutex.Unlock()

	_, err := b.syncFlowsLocked()
	return err
}

// Report whether the replacement reached OVS independently of group errors.
// A recovered network can replay its Services while another Service retries.
func (b *openflowBridge) syncFlowsLocked() (bool, error) {
	available, groupsReady := b.syncGroups()
	if !groupsReady && !b.patchSyncPending {
		return false, fmt.Errorf("openflow group sync failed")
	}
	flows := b.flows()
	if !groupsReady {
		// A missing group rejects the entire bundle. Drop just that match
		// in the replacement and keep its desired action for the retry.
		for i, flow := range flows {
			if match, id, ok := strings.Cut(flow, "actions=group:"); ok && !available.Has(id) {
				flows[i] = match + "actions=drop"
			}
		}
	}
	_, stderr, err := util.ReplaceOFFlows(b.GetBridgeName(), flows)
	if err != nil {
		return false, fmt.Errorf("failed to replace OpenFlow flows, stderr: %s, flow count: %d: %w",
			stderr, len(flows), err)
	}
	if groupsReady {
		b.deleteStaleGroups()
		b.patchSyncPending = false
	}
	if err := b.SyncNoFlood(); err != nil {
		// The bundle is live. Replay Services now even if a port flag
		// still needs repair on the next sync.
		return true, fmt.Errorf("failed to sync no-flood port config: %w", err)
	}
	if !groupsReady {
		return true, fmt.Errorf("installed patch recovery flows with pending group updates")
	}
	return true, nil
}

// A replacement bridge can reuse a group ID for different backends.
// Only keep the action if the complete OpenFlow 1.3 description matches.
func (b *openflowBridge) verifyInstalledGroups(unchanged, available sets.Set[string]) {
	groups, err := util.GetOpenFlowGroups(b.GetBridgeName())
	if err != nil {
		klog.Errorf("Failed to verify groups on bridge %s: %v", b.GetBridgeName(), err)
		return
	}
	for _, group := range groups {
		group = strings.TrimSpace(group)
		if id, ok := parseOpenFlowGroupID(group); ok && unchanged.Has(id) && b.installedGroups[id] == group {
			available.Insert(id)
		}
	}
}

// The caller holds syncMutex across group updates and flow replacement.
func (b *openflowBridge) syncGroups() (sets.Set[string], bool) {
	b.groupMutex.Lock()
	groups := flattenFlowCacheEntries(b.groupCache)
	b.groupMutex.Unlock()

	success := true
	available := sets.New[string]()
	unchanged := sets.New[string]()
	for _, group := range groups {
		id, valid := parseOpenFlowGroupID(group)
		_, stderr, err := util.AddOrModOFGroup(b.GetBridgeName(), group)
		if err != nil {
			klog.Errorf("Failed to add or modify OpenFlow group for bridge %s, error: %v, stderr: %s, group: %s",
				b.GetBridgeName(), err, stderr, group)
			success = false
			// The Service key (and hence ID) can outlive its backends.
			// Old buckets cannot be paired with new reply rules.
			if previous, installed := b.installedGroups[id]; valid && installed {
				if previous == group {
					unchanged.Insert(id)
				} else {
					// OVS may have applied the change before the error.
					// Keep the ID for cleanup, but trust neither definition.
					b.installedGroups[id] = ""
				}
			}
			continue
		}
		if valid {
			if b.installedGroups == nil {
				b.installedGroups = make(map[string]string)
			}
			b.installedGroups[id] = group
			available.Insert(id)
		}
	}
	if b.patchSyncPending && len(unchanged) > 0 {
		b.verifyInstalledGroups(unchanged, available)
	}
	return available, success
}

func (b *openflowBridge) deleteStaleGroups() {
	b.groupMutex.Lock()
	groups := flattenFlowCacheEntries(b.groupCache)
	b.groupMutex.Unlock()
	desired := sets.New[string]()
	for _, group := range groups {
		if id, ok := parseOpenFlowGroupID(group); ok {
			desired.Insert(id)
		}
	}
	for id := range b.installedGroups {
		if desired.Has(id) {
			continue
		}
		_, stderr, err := util.DeleteOFGroup(b.GetBridgeName(), id)
		if err != nil {
			klog.Errorf("Failed to delete stale OpenFlow group %s for bridge %s, error: %v, stderr: %s",
				id, b.GetBridgeName(), err, stderr)
			continue
		}
		delete(b.installedGroups, id)
	}
}

func parseOpenFlowGroupID(group string) (string, bool) {
	match := openFlowGroupIDRegexp.FindStringSubmatch(group)
	if len(match) != 2 {
		return "", false
	}
	return match[1], true
}

func flattenFlowCacheEntries(flowCache map[string][]string) []string {
	flowCount := 0
	for _, entry := range flowCache {
		flowCount += len(entry)
	}
	flows := make([]string, 0, flowCount)
	for _, entry := range flowCache {
		flows = append(flows, entry...)
	}
	return flows
}

// since we share the host's k8s node IP, add OpenFlow flows
// -- to steer the NodePort traffic arriving on the host to the OVN logical topology and
// -- to also connection track the outbound north-south traffic through l3 gateway so that
//
//	the return traffic can be steered back to OVN logical topology
//
// -- to handle host -> service access, via masquerading from the host to OVN GR
// -- to handle external -> service(ExternalTrafficPolicy: Local) -> host access without SNAT
func newGatewayOpenFlowManager(gwBridge, exGWBridge *bridgeconfig.BridgeConfiguration, ovsClient libovsdbclient.Client) (*openflowManager, error) {
	if ovsClient == nil {
		return nil, fmt.Errorf("newGatewayOpenFlowManager: ovsClient must not be nil")
	}
	// add health check function to check default OpenFlow flows are on the shared gateway bridge
	ofm := &openflowManager{
		defaultBridge:    newOpenflowBridge(gwBridge),
		uplinkBridges:    map[string]*openflowBridge{},
		localnetPortChan: make(chan struct{}, 1),
		flowChan:         make(chan struct{}, 1),
		ovsClient:        ovsClient,
	}
	if exGWBridge != nil {
		ofm.externalGatewayBridge = newOpenflowBridge(exGWBridge)
	}
	ofm.registerLocalnetPortEventHandler()

	// defer flowSync until syncService() to prevent the existing service OpenFlows being deleted
	return ofm, nil
}

// Port and Bridge events track localnet membership. Interface events also
// cover ofport assignments that arrive after the patch is attached.
func (c *openflowManager) registerLocalnetPortEventHandler() {
	c.ovsClient.Cache().AddEventHandler(&libovsdbcache.EventHandlerFuncs{
		AddFunc: func(table string, row libovsdbmodel.Model) {
			c.handleLocalnetPortEvent(table, nil, row)
		},
		UpdateFunc: func(table string, old, new libovsdbmodel.Model) {
			c.handleLocalnetPortEvent(table, old, new)
		},
		DeleteFunc: func(table string, row libovsdbmodel.Model) {
			c.handleLocalnetPortEvent(table, row, nil)
		},
	})
}

func (c *openflowManager) handleLocalnetPortEvent(table string, old, new libovsdbmodel.Model) {
	switch table {
	case vswitchd.InterfaceTable:
		// OVS may assign the ofport after the Bridge membership event.
		// Ignore changes to counters and other unrelated interface columns.
		before, _ := old.(*vswitchd.Interface)
		after, _ := new.(*vswitchd.Interface)
		if before != nil && after != nil && before.Name == after.Name && before.Type == after.Type && ptr.Equal(before.Ofport, after.Ofport) {
			return
		}
		if !c.isGatewayPatch(before) && !c.isGatewayPatch(after) {
			return
		}
	case vswitchd.PortTable:
		// Ignore statistics and other updates to existing localnet ports. Bridge
		// membership changes are handled through Bridge table events below.
		if isLocalnetTopologyPort(old) == isLocalnetTopologyPort(new) {
			return
		}
	case vswitchd.BridgeTable:
		oldBridge, _ := old.(*vswitchd.Bridge)
		newBridge, _ := new.(*vswitchd.Bridge)
		if !c.isManagedBridge(oldBridge) && !c.isManagedBridge(newBridge) {
			return
		}
		if oldBridge != nil && newBridge != nil && oldBridge.Name == newBridge.Name &&
			stringListsEqual(oldBridge.Ports, newBridge.Ports) {
			return
		}
	default:
		return
	}

	c.notifyLocalnetPortChange()
}

func (c *openflowManager) isGatewayPatch(iface *vswitchd.Interface) bool {
	if iface == nil || iface.Type != "patch" || !strings.HasSuffix(iface.Name, types.PatchPortSuffix) {
		return false
	}
	matches := func(bridge string) bool {
		return strings.HasPrefix(iface.Name, types.PatchPortPrefix+bridge+"_")
	}
	if matches(c.defaultBridge.GetBridgeName()) || (c.externalGatewayBridge != nil && matches(c.externalGatewayBridge.GetBridgeName())) {
		return true
	}
	c.uplinkBridgesMu.Lock()
	defer c.uplinkBridgesMu.Unlock()
	for name := range c.uplinkBridges {
		if matches(name) {
			return true
		}
	}
	return false
}

func isLocalnetTopologyPort(row libovsdbmodel.Model) bool {
	port, ok := row.(*vswitchd.Port)
	return ok && bridgeconfig.IsLocalnetTopologyPort(port)
}

func (c *openflowManager) isManagedBridge(bridge *vswitchd.Bridge) bool {
	if bridge == nil {
		return false
	}
	if bridge.Name == c.defaultBridge.GetBridgeName() ||
		(c.externalGatewayBridge != nil && bridge.Name == c.externalGatewayBridge.GetBridgeName()) {
		return true
	}
	c.uplinkBridgesMu.Lock()
	defer c.uplinkBridgesMu.Unlock()
	_, found := c.uplinkBridges[bridge.Name]
	return found
}

func (c *openflowManager) notifyLocalnetPortChange() {
	select {
	case c.localnetPortChan <- struct{}{}:
	default:
	}
}

type flowSyncTrigger int

const (
	periodicSync flowSyncTrigger = iota
	portEventSync
	requestedSync
)

// Run reconciles gateway bridges on independent periodic ticks, coalesced
// OVSDB events and explicit requests from flow producers.
func (c *openflowManager) Run(stopChan <-chan struct{}, doneWg *sync.WaitGroup) {
	c.patchRefreshRunning.Store(true)
	doneWg.Add(1)
	go func() {
		defer doneWg.Done()
		defer c.patchRefreshRunning.Store(false)
		timer := time.NewTicker(15 * time.Second)
		defer timer.Stop()
		var localnetDebounce <-chan time.Time
		for {
			var trigger flowSyncTrigger
			select {
			case <-timer.C:
				trigger = periodicSync
			case <-c.localnetPortChan:
				if localnetDebounce == nil {
					localnetDebounce = time.After(localnetPortEventDebounce)
				}
				continue
			case <-localnetDebounce:
				localnetDebounce = nil
				trigger = portEventSync
			case <-c.flowChan:
				trigger = requestedSync
			case <-stopChan:
				c.syncFlows()
				return
			}
			if err := c.reconcileFlows(trigger); err != nil {
				klog.Errorf("Failed to reconcile gateway bridge flows: %v", err)
			}
		}
	}()
}

func (c *openflowManager) reconcileFlows(trigger flowSyncTrigger) error {
	var errs []error
	for _, bridge := range []*openflowBridge{c.defaultBridge, c.externalGatewayBridge} {
		if bridge == nil || (trigger != periodicSync && !bridge.portCheckFailed.Load()) {
			continue
		}
		nets, phys, port := bridge.GetPortConfigurations()
		err := checkPorts(c.ovsClient, nets, phys, port)
		bridge.portCheckFailed.Store(err != nil)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to check ports on %s: %w", bridge.GetBridgeName(), err))
		}
	}
	changed, err := c.refreshBridgeFlowCache(trigger != requestedSync)
	errs = append(errs, err)
	// An unchanged cache can still have a failed replacement in OVS.
	retryOnly := trigger == portEventSync && !changed
	// Service handlers can also update the cache. Enqueue only after
	// releasing all flow locks and installing the replacement in OVS.
	synced, err := c.syncBridges(retryOnly)
	errs = append(errs, err)
	for _, bridge := range synced {
		if bridge.patchFlowsNeedRefresh {
			continue
		}
		if bridge == c.defaultBridge && (len(c.pendingNetworks) > 0 || len(c.pendingNamespaces) > 0) {
			if err := c.resyncSharedServices(sets.List(c.pendingNetworks), sets.List(c.pendingNamespaces)); err != nil {
				errs = append(errs, fmt.Errorf("failed to replay shared bridge Services: %w", err))
				continue
			}
			c.pendingNetworks, c.pendingNamespaces = nil, nil
		}
		if !bridge.servicesNeedResync {
			continue
		}
		if err := c.resyncServices(bridge.BridgeConfiguration); err != nil {
			errs = append(errs, fmt.Errorf("failed to replay Services on %s: %w", bridge.GetBridgeName(), err))
			continue
		}
		bridge.servicesNeedResync = false
	}
	return errors.Join(errs...)
}

func (c *openflowManager) updateBridgePMTUDFlowCache(key string, ipAddrs []string) {
	c.staticFlowsMu.Lock()
	defer c.staticFlowsMu.Unlock()
	if c.pmtudFlowIPs == nil {
		c.pmtudFlowIPs = make(map[string][]string)
	}
	c.pmtudFlowIPs[key] = append([]string(nil), ipAddrs...)
	dftFlows := c.defaultBridge.PMTUDDropFlows(ipAddrs)
	c.updateFlowCacheEntry(key, dftFlows)
	if c.externalGatewayBridge != nil {
		exGWBridgeDftFlows := c.externalGatewayBridge.PMTUDDropFlows(ipAddrs)
		c.updateExBridgeFlowCacheEntry(key, exGWBridgeDftFlows)
	}
	_ = c.forEachUplinkBridge(func(_ string, bridge *openflowBridge) error {
		bridge.updateFlowCacheEntry(key, bridge.PMTUDDropFlows(ipAddrs))
		return nil
	})
}

func (c *openflowManager) deleteBridgePMTUDFlowCache(key string) {
	c.staticFlowsMu.Lock()
	defer c.staticFlowsMu.Unlock()
	delete(c.pmtudFlowIPs, key)
	c.deleteFlowsByKey(key)
	if c.externalGatewayBridge != nil {
		c.externalGatewayBridge.deleteFlowsByKey(key)
	}
	_ = c.forEachUplinkBridge(func(_ string, bridge *openflowBridge) error {
		bridge.deleteFlowsByKey(key)
		return nil
	})
}

// updateBridgeFlowCache generates the "static" per-bridge flows
// note: this is shared between shared and local gateway modes
func (c *openflowManager) updateBridgeFlowCache(hostIPs []net.IP, hostSubnets []*net.IPNet) error {
	c.staticFlowsMu.Lock()
	defer c.staticFlowsMu.Unlock()

	c.staticFlowHostIPs = make([]net.IP, len(hostIPs))
	for i := range hostIPs {
		c.staticFlowHostIPs[i] = append(net.IP(nil), hostIPs[i]...)
	}
	c.staticFlowHostSubnets = util.CopyIPNets(hostSubnets)
	c.staticFlowsSet = true
	_, err := c.updateStaticFlowsLocked()
	return err
}

// Keep independent bridges current when one bridge cannot be rendered.
// A failed patch rebuild owns its fallback until patch recovery succeeds.
func (c *openflowManager) updateStaticFlowsLocked() (bool, error) {
	changed := false
	var errs []error
	update := func(bridge *openflowBridge) {
		if bridge.portCheckFailed.Load() || bridge.patchFlowsNeedRefresh {
			return
		}
		flows, err := c.staticFlowsForBridge(bridge)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to generate flows for bridge %s: %w", bridge.GetBridgeName(), err))
			return
		}
		changed = bridge.updateStaticFlowCache(flows) || changed
	}
	update(c.defaultBridge)
	if c.externalGatewayBridge != nil {
		update(c.externalGatewayBridge)
	}
	for _, bridge := range c.uplinkBridgeSnapshot() {
		update(bridge)
	}
	return changed, errors.Join(errs...)
}

func (c *openflowManager) staticFlowsForBridge(bridge *openflowBridge) ([]string, error) {
	switch bridge {
	case c.defaultBridge:
		return bridge.DefaultBridgeFlows(c.staticFlowHostSubnets, c.staticFlowHostIPs)
	case c.externalGatewayBridge:
		return bridge.ExternalBridgeFlows(c.staticFlowHostSubnets)
	default:
		return bridge.UplinkBridgeFlows(c.staticFlowHostSubnets)
	}
}

// Refresh cached patch identities before rendering. Flow requests need only
// rebuild changed bridges. Periodic and port events also track localnet ports.
func (c *openflowManager) refreshBridgeFlowCache(refreshStaticFlows bool) (bool, error) {
	c.staticFlowsMu.Lock()
	defer c.staticFlowsMu.Unlock()
	changed := false
	var errs []error
	for name, bridge := range c.uplinkBridgeSnapshot() {
		// An admin can remove an Uplink before its last network is gone.
		// Check the bridge before applying the physical-port restart check.
		if _, err := ovsops.GetBridge(c.ovsClient, name); err != nil {
			bridge.portCheckFailed.Store(true)
			if !errors.Is(err, libovsdbclient.ErrNotFound) {
				errs = append(errs, fmt.Errorf("failed to check uplink bridge %s: %w", name, err))
			}
			continue
		}
		_, phys, port := bridge.GetPortConfigurations()
		if err := checkPhysicalPort(c.ovsClient, phys, port); err != nil {
			bridge.portCheckFailed.Store(true)
			klog.Errorf("Failed to check physical port on %s: %v", name, err)
			continue
		}
		portsChanged, err := c.refreshPatchFlowsLocked(bridge)
		changed = changed || portsChanged
		errs = append(errs, err)
	}
	if c.staticFlowsSet {
		for _, bridge := range []*openflowBridge{c.defaultBridge, c.externalGatewayBridge} {
			if bridge == nil || bridge.portCheckFailed.Load() {
				continue
			}
			sharedChanged, err := c.refreshPatchFlowsLocked(bridge)
			changed = changed || sharedChanged
			errs = append(errs, err)
		}
	}
	if refreshStaticFlows && c.staticFlowsSet {
		staticChanged, err := c.updateStaticFlowsLocked()
		changed = changed || staticChanged
		errs = append(errs, err)
	}
	return changed, errors.Join(errs...)
}

// The caller holds staticFlowsMu. Exclude direct gateway syncs and Service
// publication from the port update through installation of the new cache.
func (c *openflowManager) refreshPatchFlowsLocked(bridge *openflowBridge) (bool, error) {
	bridge.syncMutex.Lock()
	defer bridge.syncMutex.Unlock()
	// A recovered physical port can still have stale patch rules. Keep
	// direct gateway syncs blocked until the new cache or fallback is ready.
	defer bridge.portCheckFailed.Store(false)
	if !c.staticFlowsSet {
		return false, nil
	}
	oldPorts, err := bridge.RefreshUDNPatchPorts()
	// Static updates skip a bridge while its physical port is missing.
	// Rebuild on recovery even if every patch kept its old number.
	if len(oldPorts) == 0 && !bridge.patchFlowsNeedRefresh && !bridge.portCheckFailed.Load() {
		return false, err
	}
	bridge.patchSyncPending = true
	bridge.patchGeneration.Add(1)
	flows, flowErr := c.staticFlowsForBridge(bridge)
	bridge.patchFlowsNeedRefresh = flowErr != nil
	uplink := bridge != c.defaultBridge && bridge != c.externalGatewayBridge
	retired := sets.New[string]()
	for _, port := range oldPorts {
		if port != "" {
			retired.Insert(port)
		}
	}
	if flowErr == nil {
		bridge.updateStaticFlowCache(flows)
	} else {
		if uplink {
			bridge.replaceFlowCacheLocked(map[string][]string{
				"DEFAULT": {"table=0,priority=0,actions=drop"},
			})
		} else {
			// The shared bridge must keep serving the default network.
			bridge.removeStalePatchOutputs(retired)
		}
		err = errors.Join(err, fmt.Errorf("failed to rebuild flows on bridge %s: %w", bridge.GetBridgeName(), flowErr))
	}
	for key, ips := range c.pmtudFlowIPs {
		bridge.updateFlowCacheEntry(key, bridge.PMTUDDropFlows(ips))
	}
	if uplink {
		bridge.servicesNeedResync = true
	}
	if len(oldPorts) == 0 || bridge == c.externalGatewayBridge {
		return true, err
	}
	c.retireServiceFlowsLocked(bridge, oldPorts, retired)
	if bridge == c.defaultBridge {
		// A Service created while the patch was absent may have exhausted
		// its retries without ever creating a flow cache entry.
		if c.pendingNetworks == nil {
			c.pendingNetworks = sets.New[string]()
		}
		for name := range oldPorts {
			if bridge.GetActiveNetworkBridgeConfigCopy(name) != nil {
				c.pendingNetworks.Insert(name)
			} else {
				c.pendingNetworks.Delete(name)
			}
		}
	}
	return true, err
}

var staticPatchPort = regexp.MustCompile(`\b(in_port=|output:)([0-9]+)\b`)

// If a rebuild fails, a recycled input port must never inherit the old
// network's rules. Keep the matches with explicit drops to prevent fallback
// to lower priority rules. Shared outputs can still serve other networks.
func (b *openflowBridge) removeStalePatchOutputs(retired sets.Set[string]) {
	if len(retired) == 0 {
		return
	}
	flows := append([]string(nil), b.getFlowsByKey("DEFAULT")...)
	for i, flow := range flows {
		for _, match := range staticPatchPort.FindAllStringSubmatch(flow, -1) {
			if !retired.Has(match[2]) {
				continue
			}
			prefix, actions, _ := strings.Cut(flow, "actions=")
			replacement := "drop"
			if match[1] == "output:" {
				replacement = remainingPatchActions(actions, retired)
			}
			flows[i] = prefix + "actions=" + replacement
			break
		}
	}
	b.updateFlowCacheEntry("DEFAULT", flows)
}

// Only the simple output lists used for shared MAC, ARP and IPv6 neighbor
// discovery have independent destinations. Drop a rule with a stale output
// if its other actions modify the packet or have nested arguments.
func remainingPatchActions(actions string, retired sets.Set[string]) string {
	var keep []string
	for action := range strings.SplitSeq(actions, ",") {
		action = strings.TrimSpace(action)
		if port, ok := strings.CutPrefix(action, "output:"); ok {
			if retired.Has(port) {
				continue
			}
		} else if action != "NORMAL" && action != "FLOOD" {
			return "drop"
		}
		keep = append(keep, action)
	}
	if len(keep) == 0 {
		return "drop"
	}
	return strings.Join(keep, ",")
}

func stringListsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, item := range a {
		counts[item]++
	}
	for _, item := range b {
		if counts[item] == 0 {
			return false
		}
		counts[item]--
	}
	return true
}

func checkPorts(ovsClient libovsdbclient.Client, netConfigs []*bridgeconfig.BridgeUDNConfiguration, physIntf, ofPortPhys string) error {
	// A missing UDN patch must reach RefreshUDNPatchPorts so it can
	// withdraw stale rules. The default network still requires a restart.
	for _, netConfig := range netConfigs {
		if !netConfig.IsDefaultNetwork() || netConfig.OfPortPatch == "" {
			continue
		}
		curOfportPatch, err := ovsops.GetOVSInterfaceOfPort(ovsClient, netConfig.PatchPort, true)
		if err != nil {
			return fmt.Errorf("failed to get ofport of %s: %w", netConfig.PatchPort, err)
		}
		if netConfig.OfPortPatch != curOfportPatch {
			klog.Errorf("Fatal error: patch port %s ofport changed from %s to %s",
				netConfig.PatchPort, netConfig.OfPortPatch, curOfportPatch)
			os.Exit(1)
		}
	}
	return checkPhysicalPort(ovsClient, physIntf, ofPortPhys)
}

func checkPhysicalPort(ovsClient libovsdbclient.Client, physIntf, ofPortPhys string) error {
	// With --allow-no-uplink, NewBridgeConfiguration may leave physIntf empty.
	// There is then no physical ofport to track.
	if config.Gateway.AllowNoUplink && physIntf == "" {
		return nil
	}

	// it could be that someone removed the physical interface and added it back on the OVS host
	// bridge, as a result the ofport number changed for that physical interface
	curOfportPhys, err := ovsops.GetOVSInterfaceOfPort(ovsClient, physIntf, true)
	if err != nil {
		return fmt.Errorf("failed to get ofport of %s: %w", physIntf, err)
	}
	if ofPortPhys != curOfportPhys {
		klog.Errorf("Fatal error: phys port %s ofport changed from %s to %s",
			physIntf, ofPortPhys, curOfportPhys)
		os.Exit(1)
	}
	return nil
}

// bootstrapOVSFlows handles ensuring basic, required flows are in place. This is done before OpenFlow manager has
// been created/started, and only done when there is just a NORMAL flow programmed and OVN/OVS is already setup
func bootstrapOVSFlows(ovsClient libovsdbclient.Client, nodeName string) error {
	bridge, patchPort, err := defaultNetworkPatchPort(ovsClient, nodeName)
	if err != nil {
		return err
	}

	if len(bridge) == 0 {
		// bridge exists but no patch port was found
		return nil
	}

	// get the current flows and if there is more than just default flow, we dont need to bootstrap as we already
	// have flows
	flows, err := util.GetOFFlows(bridge)
	if err != nil {
		return err
	}
	if len(flows) > 1 {
		// more than 1 flow, assume the OVS has retained previous flows from previous running OVNK instance
		return nil
	}

	// only have 1 flow, need to install required flows
	klog.Infof("Default NORMAL flow installed on OVS bridge: %s, will bootstrap with required port security flows", bridge)

	// Get ofport of patchPort
	ofportPatch, err := ovsops.GetOVSInterfaceOfPort(ovsClient, patchPort, false)
	if err != nil {
		return fmt.Errorf("failed while waiting on patch port %q to be created by ovn-controller and "+
			"while getting ofport: %v", patchPort, err)
	}

	var bridgeMACAddress net.HardwareAddr
	if config.IsModeDPU() {
		bridgeMACAddress, err = util.GetDPUOps().GetHostGatewayMACAddress(ovsClient, bridge, nodeName)
		if err != nil {
			return err
		}
	} else {
		bridgeMACAddress, err = waitForBridgeMAC(context.Background(), ovsClient, bridge)
		if err != nil {
			return err
		}
	}

	var dftFlows []string
	// table 0, check packets coming from OVN have the correct mac address. Low priority flows that are a catch all
	// for non-IP packets that would normally be forwarded with NORMAL action (table 0, priority 0 flow).
	dftFlows = append(dftFlows,
		fmt.Sprintf("cookie=%s, priority=10, table=0, in_port=%s, dl_src=%s, actions=output:NORMAL",
			nodetypes.DefaultOpenFlowCookie, ofportPatch, bridgeMACAddress))
	dftFlows = append(dftFlows,
		fmt.Sprintf("cookie=%s, priority=9, table=0, in_port=%s, actions=drop",
			nodetypes.DefaultOpenFlowCookie, ofportPatch))
	dftFlows = append(dftFlows, "priority=0, table=0, actions=output:NORMAL")

	_, stderr, err := util.ReplaceOFFlows(bridge, dftFlows)
	if err != nil {
		return fmt.Errorf("failed to add flows, error: %v, stderr, %s, flows: %s", err, stderr, dftFlows)
	}

	return nil
}

// This helper deliberately uses the active default-network mapping, not
// the first matching interface: old gateway bridges may still have ports.
func defaultNetworkPatchPort(ovsClient libovsdbclient.Client, nodeName string) (string, string, error) {
	ovs, err := ovsops.GetOpenvSwitch(ovsClient)
	if err != nil {
		return "", "", fmt.Errorf("failed to read default-network bridge mapping: %w", err)
	}
	for _, mapping := range strings.Split(ovs.ExternalIDs["ovn-bridge-mappings"], ",") {
		physicalNetwork, bridge, ok := strings.Cut(mapping, ":")
		if !ok || physicalNetwork != types.PhysicalNetworkName || bridge == "" {
			continue
		}
		patchPort := fmt.Sprintf("patch-%s_%s-to-br-int", bridge, nodeName)
		iface, err := ovsops.GetOVSInterface(ovsClient, patchPort)
		if errors.Is(err, libovsdbclient.ErrNotFound) {
			return "", "", nil
		}
		if err != nil {
			return "", "", fmt.Errorf("failed to get default-network patch interface %s: %w", patchPort, err)
		}
		owner, err := ovsops.GetPortBridge(ovsClient, patchPort)
		if errors.Is(err, libovsdbclient.ErrNotFound) {
			return "", "", nil
		}
		if err != nil {
			return "", "", fmt.Errorf("failed to get bridge for patch port %s: %w", patchPort, err)
		}
		if iface.Type == "patch" && owner.Name == bridge {
			return bridge, patchPort, nil
		}
		return "", "", nil
	}
	return "", "", nil
}

func waitForBridgeMAC(ctx context.Context, ovsClient libovsdbclient.Client, bridge string) (net.HardwareAddr, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("waiting for MAC in use on OVS bridge %s: %w", bridge, err)
	}
	var mac net.HardwareAddr
	err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, types.OVSDBTimeout, true,
		func(context.Context) (bool, error) {
			iface, err := ovsops.GetOVSInterface(ovsClient, bridge)
			if errors.Is(err, libovsdbclient.ErrNotFound) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			if iface.MACInUse == nil || *iface.MACInUse == "" {
				return false, nil
			}
			mac, err = net.ParseMAC(*iface.MACInUse)
			return err == nil, err
		})
	if err != nil {
		return nil, fmt.Errorf("waiting for MAC in use on OVS bridge %s: %w", bridge, err)
	}
	return mac, nil
}
