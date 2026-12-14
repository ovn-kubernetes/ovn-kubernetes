// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"net"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestPortCacheSnapshotsAreIndependent(t *testing.T) {
	stopChan := make(chan struct{})
	t.Cleanup(func() { close(stopChan) })

	cache := NewPortCache(stopChan)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "namespace", Name: "pod"}}
	const (
		nadKey      = "namespace/nad"
		networkName = "network"
	)
	mac := net.HardwareAddr{0x0a, 0x58, 0x0a, 0x80, 0x01, 0x03}
	ipNet := &net.IPNet{
		IP:   net.ParseIP("10.128.1.3"),
		Mask: net.CIDRMask(24, 32),
	}
	expectedMAC := append(net.HardwareAddr(nil), mac...)
	expectedIP := append(net.IP(nil), ipNet.IP...)
	expectedMask := append(net.IPMask(nil), ipNet.Mask...)
	ips := []*net.IPNet{ipNet, nil}
	addedInfo := cache.add(pod, "switch", nadKey, networkName, "port-uuid", mac, ips)

	// Changing the input or returned values must not change the cached port.
	mac[0] = 0xaa
	ipNet.IP[len(ipNet.IP)-1] = 0xaa
	ipNet.Mask[0] = 0
	ips[0] = &net.IPNet{IP: net.ParseIP("192.0.2.1")}
	ips[1] = &net.IPNet{IP: net.ParseIP("192.0.2.2")}
	addedInfo.name = "mutated-add-result"
	addedInfo.mac[0] = 0xbb
	addedInfo.ips[0].IP[len(addedInfo.ips[0].IP)-1] = 0xbb
	addedInfo.ips[0].Mask[0] = 0
	addedInfo.ips[1] = &net.IPNet{IP: net.ParseIP("192.0.2.3")}

	allSnapshot, err := cache.getAll(pod)
	if err != nil {
		t.Fatalf("failed to get all cached port state: %v", err)
	}
	allInfo := allSnapshot[nadKey]
	if allInfo == nil {
		t.Fatalf("missing port state for NAD %q", nadKey)
	}
	if allInfo.name == "mutated-add-result" {
		t.Fatal("mutating add result changed the cache")
	}
	if allInfo.mac[0] != expectedMAC[0] {
		t.Fatalf("mutating add input or result MAC changed the cache: got %s, want %s", allInfo.mac, expectedMAC)
	}
	if !allInfo.ips[0].IP.Equal(expectedIP) {
		t.Fatalf("mutating add input or result IP changed the cache: got %s, want %s", allInfo.ips[0].IP, expectedIP)
	}
	if allInfo.ips[0].Mask.String() != expectedMask.String() {
		t.Fatalf("mutating add input or result mask changed the cache: got %s, want %s", allInfo.ips[0].Mask, expectedMask)
	}
	if allInfo.ips[1] != nil {
		t.Fatalf("mutating add input or result nil IPNet changed the cache: %#v", allInfo.ips[1])
	}

	// Scheduling asynchronous cache expiration mutates the cached lpInfo. A
	// previously captured applied-state snapshot must remain stable for retries.
	cache.remove(pod, nadKey, networkName)
	if !allInfo.expires.IsZero() {
		t.Fatalf("cache expiration mutated the applied-state snapshot: %v", allInfo.expires)
	}

	// Mutating a getAll caller's snapshot, including nested byte slices, must
	// not mutate the cache.
	allInfo.name = "mutated-name"
	allInfo.mac[0] = 0xff
	allInfo.ips[0].IP[len(allInfo.ips[0].IP)-1] = 0xff
	allInfo.ips[0].Mask[0] = 0
	allInfo.ips[1] = &net.IPNet{IP: net.ParseIP("192.0.2.1")}
	delete(allSnapshot, nadKey)

	cachedInfo, err := cache.get(pod, nadKey)
	if err != nil {
		t.Fatalf("failed to get cached port state: %v", err)
	}
	if cachedInfo.name == "mutated-name" {
		t.Fatal("mutating snapshot fields changed the cache")
	}
	if cachedInfo.mac[0] != expectedMAC[0] {
		t.Fatalf("mutating snapshot MAC changed the cache: got %s, want %s", cachedInfo.mac, expectedMAC)
	}
	if !cachedInfo.ips[0].IP.Equal(expectedIP) {
		t.Fatalf("mutating snapshot IP changed the cache: got %s, want %s", cachedInfo.ips[0].IP, expectedIP)
	}
	if cachedInfo.ips[0].Mask.String() != expectedMask.String() {
		t.Fatalf("mutating snapshot mask changed the cache: got %s, want %s", cachedInfo.ips[0].Mask, expectedMask)
	}
	if cachedInfo.ips[1] != nil {
		t.Fatalf("mutating a nil snapshot IPNet changed the cache: %#v", cachedInfo.ips[1])
	}

	// get is also used as applied state for default-network pod retries. Its
	// nested values must be independent as well.
	cachedInfo.mac[0] = 0xee
	cachedInfo.ips[0].IP[len(cachedInfo.ips[0].IP)-1] = 0xee
	freshInfo, err := cache.get(pod, nadKey)
	if err != nil {
		t.Fatalf("failed to get fresh cached port state: %v", err)
	}
	if freshInfo.mac[0] != expectedMAC[0] || !freshInfo.ips[0].IP.Equal(expectedIP) {
		t.Fatal("mutating get result changed the cache")
	}
}

func TestPortCacheDeletePreservesReplacement(t *testing.T) {
	for _, tc := range []struct {
		name    string
		uid     types.UID
		network string
	}{
		{name: "recreated pod", uid: "replacement", network: "network"},
		{name: "NAD reassigned to another network", uid: "old", network: "new-network"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stopChan := make(chan struct{})
			t.Cleanup(func() { close(stopChan) })
			cache := NewPortCache(stopChan)
			oldPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "namespace", Name: "pod", UID: "old"}}
			replacement := oldPod.DeepCopy()
			replacement.UID = tc.uid
			const nadKey = "namespace/nad"
			cache.add(replacement, "switch", nadKey, tc.network, "replacement-port", nil, nil)
			ports := map[string]*lpInfo{}
			cache.copyActivePorts(oldPod, "network", ports)
			if len(ports) != 0 {
				t.Fatal("old pod teardown picked up the replacement's cached port")
			}
			cache.remove(oldPod, nadKey, "network")
			port, err := cache.get(replacement, nadKey)
			if err != nil {
				t.Fatalf("get replacement port after old pod teardown: %v", err)
			}
			if !port.expires.IsZero() {
				t.Fatal("old pod teardown scheduled the replacement's port for expiration")
			}
			cache.copyActivePorts(replacement, tc.network, ports)
			if ports[nadKey] == nil || ports[nadKey].uuid != "replacement-port" {
				t.Fatal("missing active replacement port")
			}
			delete(ports, nadKey)
			cache.remove(replacement, nadKey, tc.network)
			port, err = cache.get(replacement, nadKey)
			if err != nil {
				t.Fatalf("get replacement port after its own teardown: %v", err)
			}
			cache.copyActivePorts(replacement, tc.network, ports)
			if len(ports) != 0 {
				t.Fatal("an expiring port must not reappear in the active snapshot")
			}
			if port.expires.IsZero() {
				t.Fatal("replacement teardown did not schedule its own port for expiration")
			}
		})
	}
}

func TestMarkPodForReconcilePreservesScopedPortState(t *testing.T) {
	stopChan := make(chan struct{})
	t.Cleanup(func() { close(stopChan) })
	cache := NewPortCache(stopChan)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "namespace", Name: "pod", UID: "current"}}
	otherPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "namespace", Name: "other-pod"}}
	entries := []struct {
		pod     *corev1.Pod
		nad     string
		network string
		pending bool
	}{
		{pod, "namespace/target-nad", "target-network", true},
		{pod, "namespace/second-target-nad", "target-network", true},
		{pod, "namespace/other-nad", "other-network", false},
		{otherPod, "namespace/target-nad", "target-network", false},
	}
	for _, entry := range entries {
		cache.add(entry.pod, "switch", entry.nad, entry.network, "port-uuid", nil, nil)
	}
	snapshot, err := cache.getAll(pod)
	if err != nil {
		t.Fatalf("snapshot pod ports before invalidation: %v", err)
	}
	previous := pod.DeepCopy()
	previous.UID = "previous"
	cache.markPodForReconcile(previous, "target-network")
	for _, entry := range entries {
		port, err := cache.get(entry.pod, entry.nad)
		if err != nil || port.needsReconcile {
			t.Fatalf("stale replay changed pod %s NAD %s: port=%v err=%v", entry.pod.Name, entry.nad, port, err)
		}
	}
	cache.markPodForReconcile(pod, "target-network")
	for _, entry := range entries {
		info, err := cache.get(entry.pod, entry.nad)
		if err != nil {
			t.Fatalf("read pod %s NAD %s after marking for retry: %v", entry.pod.Name, entry.nad, err)
		}
		if info.needsReconcile != entry.pending || info.uuid != "port-uuid" {
			t.Fatalf("unexpected retry state for pod %s NAD %s: %+v", entry.pod.Name, entry.nad, info)
		}
		if entry.pod == pod && snapshot[entry.nad].needsReconcile {
			t.Fatal("marking a port changed the previously captured applied-state snapshot")
		}
		cache.add(entry.pod, "switch", entry.nad, entry.network, "port-uuid", nil, nil)
		info, err = cache.get(entry.pod, entry.nad)
		if err != nil {
			t.Fatalf("read pod %s NAD %s after setup: %v", entry.pod.Name, entry.nad, err)
		}
		if info.needsReconcile {
			t.Fatal("successful port setup did not clear pending retry state")
		}
	}
}

func TestRemoveAllForNetworkPreservesOtherNetworks(t *testing.T) {
	stopChan := make(chan struct{})
	t.Cleanup(func() { close(stopChan) })
	cache := NewPortCache(stopChan)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "namespace", Name: "pod"}}
	targetOnlyPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "namespace", Name: "target-only-pod"}}
	otherOnlyPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "namespace", Name: "other-only-pod"}}
	const targetNetwork = "target-network"
	entries := []struct {
		pod     *corev1.Pod
		nad     string
		network string
	}{
		{pod, "namespace/target-nad", targetNetwork},
		{pod, "namespace/second-target-nad", targetNetwork},
		{pod, "namespace/other-nad", "other-network"},
		{targetOnlyPod, "namespace/target-nad", targetNetwork},
		{otherOnlyPod, "namespace/other-nad", "other-network"},
	}
	for _, entry := range entries {
		cache.add(entry.pod, "switch", entry.nad, entry.network, entry.nad, nil, nil)
	}

	cache.removeAllForNetwork(targetNetwork)

	for _, entry := range entries {
		info, err := cache.get(entry.pod, entry.nad)
		if entry.network == targetNetwork {
			if err == nil {
				t.Errorf("cleanup retained target-network port for pod %s NAD %s", entry.pod.Name, entry.nad)
			}
			continue
		}
		if err != nil {
			t.Fatalf("cleanup removed another network's port for pod %s NAD %s: %v", entry.pod.Name, entry.nad, err)
		}
		if info.uuid != entry.nad || info.appliedNetworkName != entry.network {
			t.Errorf("cleanup changed another network's port: %+v", info)
		}
	}
	if _, err := cache.getAll(targetOnlyPod); err == nil {
		t.Error("cleanup retained an empty pod cache entry")
	}
}
