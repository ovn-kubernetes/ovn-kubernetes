// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ProjectedPodRevisionPrefix distinguishes a read-only peer revision from a
// core Pod revision when a controller prepares an annotation patch.
const ProjectedPodRevisionPrefix = "icpodpeer/"

// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.nodeName`
// +genclient
// +genclient:noStatus
// +kubebuilder:object:root=true
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// ICPodPeer describes a Pod to other interconnect zones.
type ICPodPeer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ICPodPeerSpec `json:"spec"`
}

type ICPodPeerSpec struct {
	// Empty until the Pod binds to a Node.
	// +kubebuilder:validation:MaxLength=253
	NodeName string      `json:"nodeName"`
	Created  metav1.Time `json:"created"`
	// +optional
	Deleting *metav1.Time `json:"deleting,omitempty"`
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
	// +optional
	HostNetwork *bool `json:"hostNetwork,omitempty"`
	// +optional
	RuntimeClassName *string `json:"runtimeClassName,omitempty"`
	// +listType=atomic
	// +optional
	Ports []NamedPort `json:"ports,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed;Unknown
	Phase *corev1.PodPhase `json:"phase,omitempty"`
	// +optional
	PodIP *string `json:"podIP,omitempty"`
	// +listType=atomic
	// +optional
	// +kubebuilder:validation:MaxItems=2
	PodIPs []string `json:"podIPs,omitempty"`
	// +optional
	HostIP *string `json:"hostIP,omitempty"`
	// +listType=atomic
	// +optional
	Conditions []PeerPodCondition `json:"conditions,omitempty"`
}

// NamedPort is a Pod port selectable by network policy.
type NamedPort struct {
	// +kubebuilder:validation:MaxLength=15
	Name string `json:"name"`
	// +kubebuilder:validation:Enum=TCP;UDP;SCTP
	Protocol corev1.Protocol `json:"protocol"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

type PeerPodCondition struct {
	Type corev1.PodConditionType `json:"type"`
	// +kubebuilder:validation:Enum=True;False;Unknown
	Status corev1.ConditionStatus `json:"status"`
	// +optional
	LastTransitionTime metav1.Time `json:"lastTransitionTime,omitempty"`
}

// +kubebuilder:object:root=true
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

type ICPodPeerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ICPodPeer `json:"items"`
}
