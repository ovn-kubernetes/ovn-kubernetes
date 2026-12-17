// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"encoding/json"
	"fmt"
	"strconv"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

var benchSinkInt int
var benchSinkErr error

// Compare decoding a legacy tunnel ID map per network with decoding it once per node.
func makeNodeWithNetworkAnnotations(networkCount int) (*corev1.Node, []string) {
	netNames := make([]string, 0, networkCount)
	tunnelIDs := make(map[string]string, networkCount)
	for i := 0; i < networkCount; i++ {
		netName := fmt.Sprintf("net-%d", i)
		netNames = append(netNames, netName)
		tunnelIDs[netName] = strconv.Itoa(i + 1)
	}

	tunnelIDsJSON, _ := json.Marshal(tunnelIDs)

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-1",
			Annotations: map[string]string{
				types.UDNLayer2NodeGRLRPTunnelIDAnnotation: string(tunnelIDsJSON),
			},
		},
	}

	return node, netNames
}

func BenchmarkParseNetworkMapAnnotationOnce(b *testing.B) {
	for _, count := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("networks=%d", count), func(b *testing.B) {
			node, _ := makeNodeWithNetworkAnnotations(count)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, benchSinkErr = parseNetworkMapAnnotation(node.Annotations, types.UDNLayer2NodeGRLRPTunnelIDAnnotation)
			}
		})
	}
}

func BenchmarkParseNetworkAnnotationsPerNetwork(b *testing.B) {
	for _, count := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("networks=%d", count), func(b *testing.B) {
			node, netNames := makeNodeWithNetworkAnnotations(count)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for _, netName := range netNames {
					benchSinkInt, benchSinkErr = ParseUDNLayer2NodeGRLRPTunnelIDs(node, netName)
				}
			}
		})
	}
}

func BenchmarkParseNetworkAnnotationsParseOnce(b *testing.B) {
	for _, count := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("networks=%d", count), func(b *testing.B) {
			node, netNames := makeNodeWithNetworkAnnotations(count)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				tunnelIDsMap, err := parseNetworkMapAnnotation(node.Annotations, types.UDNLayer2NodeGRLRPTunnelIDAnnotation)
				if err != nil {
					b.Fatal(err)
				}
				for _, netName := range netNames {
					benchSinkInt, benchSinkErr = strconv.Atoi(tunnelIDsMap[netName])
				}
			}
		})
	}
}
