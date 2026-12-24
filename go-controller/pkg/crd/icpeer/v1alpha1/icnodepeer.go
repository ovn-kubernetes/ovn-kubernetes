// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.spec.ready`
// +genclient
// +genclient:nonNamespaced
// +genclient:noStatus
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:object:root=true
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// ICNodePeer carries the Node fields consumed by remote interconnect zones.
type ICNodePeer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +required
	Spec *ICNodePeerSpec `json:"spec"`
}

type ICNodePeerSpec struct {
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
	// Annotations retain their Node wire format, including network-keyed JSON values.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
	// +listType=atomic
	// +optional
	Addresses []NodeAddress `json:"addresses,omitempty"`
	// +kubebuilder:validation:Enum=True;False;Unknown
	// +optional
	Ready *corev1.ConditionStatus `json:"ready,omitempty"`
	// Created and Deleting are timestamps of the source Node.
	Created metav1.Time `json:"created"`
	// +optional
	Deleting *metav1.Time `json:"deleting,omitempty"`
}

// NodeAddress retains the address type used for host network policy and routing.
type NodeAddress struct {
	Type    corev1.NodeAddressType `json:"type"`
	Address string                 `json:"address"`
}

// +kubebuilder:object:root=true
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

type ICNodePeerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ICNodePeer `json:"items"`
}
