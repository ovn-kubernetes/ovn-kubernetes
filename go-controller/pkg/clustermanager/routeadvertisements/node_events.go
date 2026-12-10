// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"reflect"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// nodeNeedsUpdate decides what a node change reconciles. Returning true
// regenerates every RA through the node controller. Otherwise the RAs the
// change can affect, if any, are queued here.
//
// An RA's configuration for a node is generated from that node alone, with
// two exceptions that regenerate every RA: hostnames, since a hostname
// shared by two nodes withdraws both, and VTEPs, since VTEP claims are
// checked across nodes and RAs. Labels matter only through the RA and
// peering template selectors, so a label change that no selector sees is
// ignored. Adding or deleting a node, and any change while EVPN is enabled,
// regenerate every RA.
func (c *Controller) nodeNeedsUpdate(oldObj, newObj *corev1.Node) bool {
	if oldObj == nil || newObj == nil {
		return true
	}
	labelsChanged := !reflect.DeepEqual(oldObj.Labels, newObj.Labels)
	fieldsChanged := nodeFieldsChanged(oldObj, newObj)
	vtepsChanged := util.NodeVTEPsAnnotationChanged(oldObj, newObj)
	if !labelsChanged && !fieldsChanged && !vtepsChanged {
		return false
	}
	if vtepsChanged || config.OVNKubernetesFeature.EnableEVPN {
		return true
	}
	if oldObj.Labels[corev1.LabelHostname] != newObj.Labels[corev1.LabelHostname] {
		return true
	}
	if labelsChanged && c.templateSelectionChanged(oldObj, newObj) {
		return true
	}

	ras, err := c.raLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("Failed to list RouteAdvertisements for node %s, reconciling all: %v", newObj.Name, err)
		return true
	}
	oldLabels, newLabels := labels.Set(oldObj.Labels), labels.Set(newObj.Labels)
	for _, ra := range ras {
		selector, err := metav1.LabelSelectorAsSelector(&ra.Spec.NodeSelector)
		if err != nil {
			// The reconcile reports the invalid selector.
			c.raController.Reconcile(ra.Name)
			continue
		}
		selectedBefore, selectedAfter := selector.Matches(oldLabels), selector.Matches(newLabels)
		// A node's own fields matter to the RAs that select it; a label change
		// alone matters only to the RAs whose selection of the node changed.
		if (fieldsChanged && (selectedBefore || selectedAfter)) || selectedBefore != selectedAfter {
			c.raController.Reconcile(ra.Name)
		}
	}
	return false
}

// nodeFieldsChanged reports changes to the node fields that generation reads
// for that node only: its addresses, including the InternalIPs used to filter
// managed self-peers, and its subnet, gateway and DPU annotations.
func nodeFieldsChanged(oldObj, newObj *corev1.Node) bool {
	return !reflect.DeepEqual(oldObj.Status.Addresses, newObj.Status.Addresses) ||
		util.NodeSubnetAnnotationChanged(oldObj, newObj) ||
		util.NodePrimaryDPUHostAddrAnnotationChanged(oldObj, newObj) ||
		util.NodeL3GatewayAnnotationChanged(oldObj, newObj) ||
		util.NodeChassisIDAnnotationChanged(oldObj, newObj)
}

// templateSelectionChanged reports whether a label change moves the node into
// or out of a peering template, any FRRConfiguration other than the ones this
// controller generates. RAs choose templates by their own labels, so any
// template can be in use. An unreadable cache or selector counts as a change.
func (c *Controller) templateSelectionChanged(oldObj, newObj *corev1.Node) bool {
	configs, err := c.frrLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("Failed to list FRRConfigurations for node %s, reconciling all: %v", newObj.Name, err)
		return true
	}
	oldLabels, newLabels := labels.Set(oldObj.Labels), labels.Set(newObj.Labels)
	for _, cfg := range configs {
		if strings.HasPrefix(cfg.Name, generateName) {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(&cfg.Spec.NodeSelector)
		if err != nil || selector.Matches(oldLabels) != selector.Matches(newLabels) {
			return true
		}
	}
	return false
}
