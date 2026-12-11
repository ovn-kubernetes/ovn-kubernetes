// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package peerstate

import (
	"context"
	"fmt"
	"strings"

	virt "kubevirt.io/api/core/v1"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"

	api "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1"
	clientset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1/apis/clientset/versioned"
	typed "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1/apis/clientset/versioned/typed/icpeer/v1alpha1"
	informers "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1/apis/informers/externalversions/icpeer/v1alpha1"
)

// Core Pod scalars use their zero value for missing data. Omit them from the
// published peer so existing projections keep the same wire representation.
func optionalPodField[T comparable](value T) *T {
	var zero T
	if value == zero {
		return nil
	}
	return &value
}

func desiredPodPeer(p *corev1.Pod) *api.ICPodPeer {
	s := api.ICPodPeerSpec{
		NodeName:         p.Spec.NodeName,
		Created:          p.CreationTimestamp,
		Deleting:         p.DeletionTimestamp,
		Labels:           p.Labels,
		HostNetwork:      optionalPodField(p.Spec.HostNetwork),
		RuntimeClassName: p.Spec.RuntimeClassName,
		Phase:            optionalPodField(p.Status.Phase),
		HostIP:           optionalPodField(p.Status.HostIP),
		PodIP:            optionalPodField(p.Status.PodIP),
	}
	for _, ip := range p.Status.PodIPs {
		s.PodIPs = append(s.PodIPs, ip.IP)
	}
	for k, v := range p.Annotations {
		if strings.HasPrefix(k, "k8s.ovn.org/") || strings.HasPrefix(k, "k8s.v1.cni.cncf.io/") ||
			k == "tracing.k8s.io/traceparent" || k == "v1.multus-cni.io/default-network" ||
			k == virt.AllowPodBridgeNetworkLiveMigrationAnnotation || k == virt.DomainAnnotation || k == virt.MigrationTargetReadyTimestamp {
			if s.Annotations == nil {
				s.Annotations = map[string]string{}
			}
			s.Annotations[k] = v
		}
	}
	for _, c := range p.Spec.Containers {
		for _, port := range c.Ports {
			if port.Name != "" {
				s.Ports = append(s.Ports, api.NamedPort{Name: port.Name, Protocol: port.Protocol, Port: port.ContainerPort})
			}
		}
	}
	for _, c := range p.Status.Conditions {
		switch c.Type {
		case corev1.PodReady, corev1.PodInitialized, corev1.PodScheduled:
			s.Conditions = append(s.Conditions, api.PeerPodCondition{Type: c.Type, Status: c.Status, LastTransitionTime: c.LastTransitionTime})
		}
	}
	return &api.ICPodPeer{
		ObjectMeta: metav1.ObjectMeta{
			Name: p.Name, Namespace: p.Namespace,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: p.Name, UID: p.UID}},
		},
		Spec: s,
	}
}

func asPod(peer *api.ICPodPeer) (*corev1.Pod, error) {
	s := &peer.Spec
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: peer.Name, Namespace: peer.Namespace,
			ResourceVersion: api.ProjectedPodRevisionPrefix + peer.ResourceVersion,
			Labels:          s.Labels, Annotations: s.Annotations,
			CreationTimestamp: s.Created, DeletionTimestamp: s.Deleting,
		},
		Spec:   corev1.PodSpec{NodeName: s.NodeName, HostNetwork: ptr.Deref(s.HostNetwork, false), RuntimeClassName: s.RuntimeClassName},
		Status: corev1.PodStatus{Phase: ptr.Deref(s.Phase, ""), HostIP: ptr.Deref(s.HostIP, ""), PodIP: ptr.Deref(s.PodIP, "")},
	}
	for _, ip := range s.PodIPs {
		p.Status.PodIPs = append(p.Status.PodIPs, corev1.PodIP{IP: ip})
	}
	for _, owner := range peer.OwnerReferences {
		if owner.APIVersion == "v1" && owner.Kind == "Pod" && owner.Name == peer.Name {
			p.UID = owner.UID
			break
		}
	}
	if p.UID == "" {
		return nil, fmt.Errorf("ICPodPeer %s/%s is missing its Pod owner", peer.Namespace, peer.Name)
	}
	// Policy resolves named ports across containers. Container identity is immaterial.
	if len(s.Ports) > 0 {
		ports := make([]corev1.ContainerPort, 0, len(s.Ports))
		for _, port := range s.Ports {
			ports = append(ports, corev1.ContainerPort{Name: port.Name, Protocol: port.Protocol, ContainerPort: port.Port})
		}
		p.Spec.Containers = []corev1.Container{{Ports: ports}}
	}
	for _, c := range s.Conditions {
		p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{Type: c.Type, Status: c.Status, LastTransitionTime: c.LastTransitionTime})
	}
	return p, nil
}

func publishPods(ctx context.Context, pods cache.SharedIndexInformer, client clientset.Interface, health *publisherHealth) error {
	peers := informers.NewICPodPeerInformer(client, metav1.NamespaceAll, 0, cache.Indexers{})
	return runPublisher(ctx, pods, peers, health, func(ctx context.Context, key string) error {
		ns, _, err := cache.SplitMetaNamespaceKey(key)
		if err != nil {
			return err
		}
		return syncPodPeer(ctx, key, pods.GetStore(), peers.GetStore(), client.K8sV1alpha1().ICPodPeers(ns))
	})
}

func syncPodPeer(ctx context.Context, key string, pods, peers cache.Store, client typed.ICPodPeerInterface) error {
	pod, exists, err := pods.GetByKey(key)
	if err != nil {
		return err
	}
	obj, published, err := peers.GetByKey(key)
	if err != nil {
		return err
	}
	if !exists {
		if !published {
			return nil
		}
		old := obj.(*api.ICPodPeer)
		err = client.Delete(ctx, old.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &old.UID, ResourceVersion: &old.ResourceVersion}})
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	want := desiredPodPeer(pod.(*corev1.Pod))
	if !published {
		_, err = client.Create(ctx, want, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}
	old := obj.(*api.ICPodPeer)
	if apiequality.Semantic.DeepEqual(old.Spec, want.Spec) && apiequality.Semantic.DeepEqual(old.OwnerReferences, want.OwnerReferences) {
		return nil
	}
	next := old.DeepCopy()
	next.OwnerReferences = want.OwnerReferences
	next.Spec = want.Spec
	_, err = client.Update(ctx, next, metav1.UpdateOptions{})
	return err
}
