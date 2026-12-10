// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// Package peerstate publishes the Node and Pod fields consumed by remote IC zones.
package peerstate

import (
	"fmt"
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	peerapi "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1"
)

// Project keeps the original network annotation values so existing
// parsers can read network maps and both generations of upgrade annotations.
func Project(n *corev1.Node) *peerapi.ICNodePeerSpec {
	s := &peerapi.ICNodePeerSpec{Labels: maps.Clone(n.Labels), Created: n.CreationTimestamp, Deleting: n.DeletionTimestamp.DeepCopy()}
	for _, a := range n.Status.Addresses {
		s.Addresses = append(s.Addresses, peerapi.NodeAddress(a))
	}
	for k, v := range n.Annotations {
		if strings.HasPrefix(k, "k8s.ovn.org/") || k == "cloud.network.openshift.io/egress-ipconfig" {
			if s.Annotations == nil {
				s.Annotations = map[string]string{}
			}
			s.Annotations[k] = v
		}
	}
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			s.Ready = ptr.To(c.Status)
			break
		}
	}
	return s
}

func desired(n *corev1.Node) *peerapi.ICNodePeer {
	return &peerapi.ICNodePeer{
		ObjectMeta: metav1.ObjectMeta{
			Name:            n.Name,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: n.Name, UID: n.UID}},
		},
		Spec: Project(n),
	}
}

func asNode(u *peerapi.ICNodePeer) (*corev1.Node, error) {
	s := u.Spec
	if s == nil {
		return nil, fmt.Errorf("missing spec for %s", u.Name)
	}
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: u.GetName(), ResourceVersion: u.GetResourceVersion(),
			CreationTimestamp: s.Created, DeletionTimestamp: s.Deleting,
			Labels: s.Labels, Annotations: s.Annotations,
		},
	}
	for _, a := range s.Addresses {
		n.Status.Addresses = append(n.Status.Addresses, corev1.NodeAddress(a))
	}
	for _, ref := range u.GetOwnerReferences() {
		if ref.APIVersion == "v1" && ref.Kind == "Node" && ref.Name == n.Name {
			n.UID = ref.UID
			break
		}
	}
	if n.UID == "" {
		return nil, fmt.Errorf("missing Node owner for %s", n.Name)
	}
	if s.Ready != nil {
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: *s.Ready}}
	}
	return n, nil
}
