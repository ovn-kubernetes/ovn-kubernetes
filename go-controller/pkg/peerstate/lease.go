// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package peerstate

import (
	"context"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	peerclient "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1/apis/clientset/versioned"
)

const leaseName = "ovnkube-ic-peer-publisher"
const leaseDuration = 90 * time.Second

// The holder identifies the projection protocol supported by this publisher.
const protocol = "icnodepeer-v1alpha1"

func publisherActive(k kubernetes.Interface, namespace string) func(context.Context) bool {
	return func(ctx context.Context) bool {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		l, err := k.CoordinationV1().Leases(namespace).Get(ctx, leaseName, metav1.GetOptions{})
		if err != nil || l.Spec.RenewTime == nil {
			return false
		}
		return ptr.Deref(l.Spec.HolderIdentity, "") == protocol && time.Since(l.Spec.RenewTime.Time).Abs() < leaseDuration
	}
}

type publisherHealth struct {
	seeded chan struct{}
	failed atomic.Bool
}

// Publish reconciles ICNodePeers on the elected cluster manager. Workers
// can switch to peer watches once the initial inventory is ready. If the
// publisher stops renewing its Lease, workers resume full Node watches.
func Publish(ctx context.Context, nodes cache.SharedIndexInformer, c peerclient.Interface, k kubernetes.Interface, namespace string) error {
	return publish(ctx, nodes, c, k, namespace, 20*time.Second)
}

func publish(ctx context.Context, nodes cache.SharedIndexInformer, c peerclient.Interface, k kubernetes.Interface, namespace string, interval time.Duration) error {
	g, ctx := errgroup.WithContext(ctx)
	health := &publisherHealth{seeded: make(chan struct{})}
	g.Go(func() error { return publishNodes(ctx, nodes, c, health) })
	g.Go(func() error {
		select {
		case <-ctx.Done():
			return nil
		case <-health.seeded:
		}
		leases := k.CoordinationV1().Leases(namespace)
		wait.UntilWithContext(ctx, func(ctx context.Context) {
			// Wait for all failed keys to recover before renewing.
			if health.failed.Load() {
				return
			}
			now := metav1.NowMicro()
			spec := coordinationv1.LeaseSpec{HolderIdentity: ptr.To(protocol), LeaseDurationSeconds: ptr.To(int32(leaseDuration / time.Second)), RenewTime: &now}
			l, err := leases.Get(ctx, leaseName, metav1.GetOptions{})
			switch {
			case apierrors.IsNotFound(err):
				_, err = leases.Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: leaseName}, Spec: spec}, metav1.CreateOptions{})
			case err == nil:
				l.Spec = spec
				_, err = leases.Update(ctx, l, metav1.UpdateOptions{})
			}
			if err != nil && ctx.Err() == nil {
				klog.Errorf("Renewing IC peer publisher lease: %v", err)
			}
		}, interval)
		return nil
	})
	return g.Wait()
}
