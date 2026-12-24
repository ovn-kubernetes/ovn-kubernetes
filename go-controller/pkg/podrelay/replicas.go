// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package podrelay

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/apimachinery/pkg/watch"
	typed "k8s.io/client-go/kubernetes/typed/discovery/v1"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/podrelay/peers"
)

// One reflector owns this selection. Keep the last successful discovery so
// an EndpointSlice outage alone cannot force a cluster-wide Pod watch.
type relaySet struct {
	slices  typed.EndpointSliceInterface
	node    string
	connect func(string) (podReader, error)

	candidates []string
	endpoint   string
	minRV      string
}

func (r *relaySet) ranked(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	addrs, err := peers.Discover(ctx, r.slices)
	return peers.Ranked(r.node, addrs), err
}

func (r *relaySet) List(ctx context.Context, opts metav1.ListOptions) (*corev1.PodList, error) {
	addrs, err := r.ranked(ctx)
	if err != nil {
		return nil, err
	}
	for i, addr := range addrs {
		var client podReader
		client, err = r.connect(addr)
		if err != nil {
			continue
		}
		attempt, cancel := context.WithTimeout(ctx, connectTimeout)
		var list *corev1.PodList
		list, err = client.List(attempt, opts)
		cancel()
		if err == nil && r.minRV != "" {
			// After a failed resume another replica may still be behind.
			// Installing its snapshot would roll the worker's cache back.
			rv, _ := SourceVersion(list.ResourceVersion)
			if cmp, compareErr := resourceversion.CompareResourceVersion(rv, r.minRV); compareErr != nil || cmp < 0 {
				err = apierrors.NewResourceExpired("Pod relay snapshot predates the last watch event")
				continue
			}
		}
		if err == nil {
			r.minRV = ""
			// Start the first WATCH on the relay that supplied the LIST.
			addrs[0], addrs[i] = addr, addrs[0]
			r.candidates, r.endpoint = addrs, ""
			return list, nil
		}
	}
	return nil, err
}

func (r *relaySet) Watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	if r.endpoint != "" {
		// Rebalance at watch renewal if a preferred replica has returned.
		if addrs, err := r.ranked(ctx); err == nil {
			r.candidates = addrs
		}
	}
	var expired, err error
	for _, addr := range r.candidates {
		var client podReader
		client, err = r.connect(addr)
		if err != nil {
			continue
		}
		var stream watch.Interface
		stream, err = client.Watch(ctx, opts)
		if err == nil {
			r.endpoint = addr
			return stream, nil
		}
		if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) {
			// Another replica may retain more history. If none can replay,
			// this one can still supply a snapshot instead of using Kubernetes.
			expired = err
		}
	}
	r.minRV, _ = SourceVersion(opts.ResourceVersion)
	if expired != nil {
		return nil, expired
	}
	return nil, err
}
