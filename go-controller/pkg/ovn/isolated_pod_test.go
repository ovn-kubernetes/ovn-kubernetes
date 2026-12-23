// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"net"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func TestNetworkIsolatedPodSkipped(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "isolated",
			Namespace: "default",
		},
		Spec: corev1.PodSpec{
			NodeName:   "node1",
			PodNetwork: ptr.To(corev1.PodNetworkIsolated),
		},
	}

	oc := &DefaultNetworkController{
		BaseNetworkController: BaseNetworkController{
			ReconcilableNetInfo: &util.DefaultNetInfo{},
		},
	}

	if got := oc.getPortInfo(pod); got != nil {
		t.Fatalf("getPortInfo() = %#v, want nil", got)
	}
	if oc.podExpectedInLogicalCache(pod) {
		t.Fatalf("podExpectedInLogicalCache() = true, want false")
	}
	lspName, err := oc.allocatePodIPsOnSwitch(pod, []*net.IPNet{}, "default", "node1")
	if err != nil || lspName != "" {
		t.Fatalf("allocatePodIPsOnSwitch() = (%q, %v), want (\"\", nil)", lspName, err)
	}
	if _, err := oc.ensureLocalZonePod(context.Background(), pod, true); err != nil {
		t.Fatalf("ensureLocalZonePod() error = %v, want nil", err)
	}
	if err := oc.removeLocalZonePod(context.Background(), pod, nil); err != nil {
		t.Fatalf("removeLocalZonePod() error = %v, want nil", err)
	}
	if err := oc.deleteLogicalPort(pod, nil); err != nil {
		t.Fatalf("deleteLogicalPort() error = %v, want nil", err)
	}

	bsnc := &BaseUserDefinedNetworkController{
		BaseNetworkController: BaseNetworkController{
			ReconcilableNetInfo: &util.DefaultNetInfo{},
		},
	}
	if got := bsnc.getPortInfoForUserDefinedNetwork(pod); got != nil {
		t.Fatalf("getPortInfoForUserDefinedNetwork() = %#v, want nil", got)
	}
	on, activeNet, err := bsnc.podActiveNetworkForUserDefinedNetwork(pod)
	if on || activeNet != nil || err != nil {
		t.Fatalf("podActiveNetworkForUserDefinedNetwork() = (%v, %v, %v), want (false, nil, nil)", on, activeNet, err)
	}
	if _, err := bsnc.ensurePodForUserDefinedNetwork(context.Background(), pod, true); err != nil {
		t.Fatalf("ensurePodForUserDefinedNetwork() error = %v, want nil", err)
	}
}
