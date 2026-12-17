// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package podrelay

import (
	"context"
	"errors"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	typed "k8s.io/client-go/kubernetes/typed/discovery/v1"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/podrelay/peers"
)

// One reflector owns this selection. A relay revision is private to the
// process that issued it. A change of replica must start with a fresh LIST.
type relaySet struct {
	slices  typed.EndpointSliceInterface
	node    string
	connect func(string) (podReader, error)

	selected podReader
	endpoint string
	watching bool
	failed   map[string]bool
}

func (r *relaySet) ranked(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	addrs, err := peers.Discover(ctx, r.slices)
	return peers.Ranked(r.node, addrs), err
}

func (r *relaySet) List(ctx context.Context, opts metav1.ListOptions) (*corev1.PodList, error) {
	r.selected, r.endpoint, r.watching = nil, "", false
	addrs, err := r.ranked(ctx)
	if err != nil {
		return nil, err
	}
	err = errors.New("no remaining Pod relay after watch failures")
	for _, addr := range addrs {
		if r.failed[addr] {
			continue
		}
		var client podReader
		client, err = r.connect(addr)
		if err != nil {
			continue
		}
		attempt, cancel := context.WithTimeout(ctx, connectTimeout)
		var list *corev1.PodList
		list, err = client.List(attempt, opts)
		cancel()
		if err == nil {
			r.selected, r.endpoint = client, addr
			return list, nil
		}
	}
	clear(r.failed)
	return nil, err
}

func (r *relaySet) Watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	if r.selected == nil {
		return nil, apierrors.NewResourceExpired("no Pod relay selected")
	}
	if r.watching {
		// Rebalance at the next watch renewal when a replica returns. A
		// discovery outage alone should not interrupt a healthy connection.
		if addrs, err := r.ranked(ctx); err == nil && addrs[0] != r.endpoint {
			return nil, apierrors.NewResourceExpired("preferred Pod relay changed")
		}
	}
	w, err := r.selected.Watch(ctx, opts)
	if err != nil {
		// A LIST can succeed just before its relay exits. Give the other
		// replicas a chance before falling back to a full Kubernetes watch.
		if !apierrors.IsResourceExpired(err) && !apierrors.IsGone(err) {
			if r.failed == nil {
				r.failed = make(map[string]bool)
			}
			r.failed[r.endpoint] = true
		}
		return nil, apierrors.NewResourceExpired("refresh Pod relay after watch failure: " + err.Error())
	}
	clear(r.failed)
	r.watching = true
	return w, nil
}
