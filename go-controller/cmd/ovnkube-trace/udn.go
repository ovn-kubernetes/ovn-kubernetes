// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	nadclientset "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/clientset/versioned"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"

	types "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	util "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func findUserDefinedNetworkVRFTableIDs(coreclient *corev1client.CoreV1Client, restconfig *rest.Config, ovnNamespace string) (string, error) {
	ctx := context.Background()
	networks, err := udnManagementPorts(ctx, restconfig)
	if err != nil {
		return "", err
	}
	nodeList, err := coreclient.Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	nodesTableIDs := map[string]map[string]uint{}
	for _, node := range nodeList.Items {
		nodesTableIDs[node.Name] = map[string]uint{}
	}

	if len(networks) > 0 {
		pods, err := coreclient.Pods(ovnNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=ovnkube-node"})
		if err != nil {
			return "", err
		}
		for _, pod := range pods.Items {
			if _, ok := nodesTableIDs[pod.Spec.NodeName]; !ok {
				continue
			}
			tableIDs, err := nodeVRFTableIDs(coreclient, restconfig, ovnNamespace, pod.Name, networks)
			if err != nil {
				return "", fmt.Errorf("finding VRF tables on node %s: %w", pod.Spec.NodeName, err)
			}
			nodesTableIDs[pod.Spec.NodeName] = tableIDs
		}
	}
	data, err := json.Marshal(nodesTableIDs)
	return string(data), err
}

// Multiple NADs for the same network share one management port on each node.
func udnManagementPorts(ctx context.Context, restconfig *rest.Config) (map[string]string, error) {
	client, err := nadclientset.NewForConfig(restconfig)
	if err != nil {
		return nil, err
	}
	nads, err := client.K8sCniCncfIoV1().NetworkAttachmentDefinitions(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing network attachment definitions: %w", err)
	}
	networks := map[string]string{}
	for i := range nads.Items {
		nad := &nads.Items[i]
		name := util.GetAnnotatedNetworkName(nad)
		id := nad.Annotations[types.OvnNetworkIDAnnotation]
		if name == "" || name == types.DefaultNetworkName || id == "" {
			continue
		}
		networkID, err := strconv.ParseUint(id, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid network ID on NAD %s/%s: %w", nad.Namespace, nad.Name, err)
		}
		networks[util.GetNetworkScopedK8sMgmtHostIntfName(uint(networkID))] = name
	}
	return networks, nil
}

func nodeVRFTableIDs(coreclient *corev1client.CoreV1Client, restconfig *rest.Config, ovnNamespace, ovnKubePodName string, networks map[string]string) (map[string]uint, error) {
	ipLinksCmd := "ip -j link"
	stdout, stderr, err := execInPod(coreclient, restconfig, ovnNamespace, ovnKubePodName, ovnKubeNodePodContainers[1], ipLinksCmd, "")
	if err != nil {
		return nil, fmt.Errorf("%s: %s: %w", stdout, stderr, err)
	}
	links := []struct {
		Name  string `json:"ifname"`
		Index uint   `json:"ifindex"`
	}{}
	if err := json.Unmarshal([]byte(stdout), &links); err != nil {
		return nil, err
	}
	tableIDs := map[string]uint{}
	for _, link := range links {
		if name, ok := networks[link.Name]; ok {
			tableIDs[name] = uint(util.CalculateRouteTableID(int(link.Index)))
		}
	}
	return tableIDs, nil
}
