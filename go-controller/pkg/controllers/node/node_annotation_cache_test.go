// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"net"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func mustParseCIDR(t *testing.T, cidr string) *net.IPNet {
	t.Helper()
	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatalf("failed to parse CIDR %q: %v", cidr, err)
	}
	return ipNet
}

func TestNodeAnnotationCacheSubnetMapHitMissAndDeleteNode(t *testing.T) {
	cache := NewNodeAnnotationCache()
	nodeName := "node-a"
	annotationName := "k8s.ovn.org/node-subnets"
	raw := `{"default":["10.128.0.0/23"]}`
	parsed := map[string][]*net.IPNet{
		"default": {mustParseCIDR(t, "10.128.0.0/23")},
	}

	if _, ok := cache.getParsedSubnetMap(nodeName, annotationName, raw); ok {
		t.Fatal("expected cache miss before SetSubnetMap")
	}

	cache.setSubnetMap(nodeName, annotationName, raw, parsed)

	got, ok := cache.getParsedSubnetMap(nodeName, annotationName, raw)
	if !ok {
		t.Fatal("expected cache hit for matching node/annotation/raw")
	}
	if len(got["default"]) != 1 || got["default"][0].String() != "10.128.0.0/23" {
		t.Fatalf("unexpected subnet map: got=%v", got)
	}

	cache.deleteNode(nodeName)

	if _, ok := cache.getParsedSubnetMap(nodeName, annotationName, raw); ok {
		t.Fatal("expected subnet cache miss after DeleteNode")
	}
}

func TestBuildNodeAnnotationStateDoesNotOverwriteLatestCacheWithOldSnapshot(t *testing.T) {
	cache := NewNodeAnnotationCache()
	nodeName := "node-a"
	oldRaw := `{"default":["10.128.0.0/24"]}`
	newRaw := `{"default":["10.128.1.0/24"]}`

	newNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
			Annotations: map[string]string{
				types.NodeSubnetsAnnotation: newRaw,
			},
		},
	}
	oldNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
			Annotations: map[string]string{
				types.NodeSubnetsAnnotation: oldRaw,
			},
		},
	}

	if state := cache.updateNodeAnnotationState(newNode, true); state == nil {
		t.Fatal("expected new node state to be built")
	}
	if state := cache.updateNodeAnnotationState(oldNode, false); state == nil {
		t.Fatal("expected old node state to be built")
	}

	if _, ok := cache.getParsedSubnetMap(nodeName, types.NodeSubnetsAnnotation, oldRaw); ok {
		t.Fatal("expected old raw subnet annotation not to replace the latest cached value")
	}
	got, ok := cache.getParsedSubnetMap(nodeName, types.NodeSubnetsAnnotation, newRaw)
	if !ok {
		t.Fatal("expected new raw subnet annotation to remain cached")
	}
	if len(got["default"]) != 1 || got["default"][0].String() != "10.128.1.0/24" {
		t.Fatalf("expected latest cached value to be preserved, got=%v", got["default"])
	}
}

func TestParseSubnetMapValueRejectsEmptySubnetEntry(t *testing.T) {
	_, err := parseSubnetMapValue(types.NodeSubnetsAnnotation, `{"isolatednet":[]}`)
	if err == nil {
		t.Fatal("expected empty subnet entry to be rejected")
	}
}

func TestGatewayAnnotationChangedForNetworkWithState(t *testing.T) {
	cache := NewNodeAnnotationCache()

	oldNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-a",
			Annotations: map[string]string{
				util.OvnNodeL3GatewayConfig: `{"default":{"mode":"shared","mac-address":"0a:58:0a:01:01:01","ip-address":"192.168.1.2/24","next-hop":"192.168.1.1"},"blue":{"mode":"shared","mac-address":"0a:58:0a:01:01:02","ip-address":"10.0.0.2/24","next-hop":"10.0.0.1"}}`,
			},
		},
	}
	newNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-a",
			Annotations: map[string]string{
				util.OvnNodeL3GatewayConfig: `{"default":{"mode":"shared","mac-address":"0a:58:0a:01:01:01","ip-address":"192.168.1.2/24","next-hop":"192.168.1.1"},"blue":{"mode":"shared","mac-address":"0a:58:0a:01:01:02","ip-address":"10.0.1.2/24","next-hop":"10.0.1.1"}}`,
			},
		},
	}

	oldState := cache.UpdateNodeAnnotationState(oldNode, false)
	newState := cache.UpdateNodeAnnotationState(newNode, true)

	if GatewayAnnotationChangedForNetworkWithState(oldState, newState, types.DefaultNetworkName) {
		t.Fatal("expected default network gateway state to remain unchanged when only another network changed")
	}
	if !GatewayAnnotationChangedForNetworkWithState(oldState, newState, "blue") {
		t.Fatal("expected blue network gateway state change to be detected")
	}
}
