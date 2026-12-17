// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// resident populates the disposable KinD benchmark with unscheduled Pods.
// They occupy real caches and snapshots without consuming worker Pod slots.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/wait"
	typed "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
)

const (
	namespace     = "relay-resident"
	count         = 20000
	gate          = "benchmark.ovn.test/resident"
	projected     = "k8s.v1.cni.cncf.io/benchmark-payload"
	local         = "benchmark.ovn.test/local-payload"
	projectedSize = 600
	localSize     = 1024
)

// Opaque metadata exercises the relay's annotation filter without claiming
// a network attachment or setting protected OVN annotations.
func payload(size int) string {
	data := make([]byte, size*3/4)
	rand.Read(data)
	return base64.RawStdEncoding.EncodeToString(data)
}

func resident(i int) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("resident-%05d", i), Namespace: namespace,
			Labels: map[string]string{
				"workload": "resident", "pool": fmt.Sprintf("pool-%02d", i%20),
				"tenant": fmt.Sprintf("tenant-%04d", i%1000),
			},
			Annotations: map[string]string{projected: payload(projectedSize), local: payload(localSize)},
		},
		Spec: corev1.PodSpec{
			// No scheduler handles this name, keeping gated Pods out of the
			// default scheduler's queue throughout the burst.
			SchedulerName:                namespace,
			SchedulingGates:              []corev1.PodSchedulingGate{{Name: gate}},
			AutomountServiceAccountToken: ptr.To(false),
			Containers: []corev1.Container{{
				Name: "resident", Image: "registry.k8s.io/pause:3.10",
				Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
			}},
		},
	}
}

func retryTransient(fn func() error) error {
	return retry.OnError(wait.Backoff{Steps: 6, Duration: 500 * time.Millisecond, Factor: 2, Jitter: 0.2}, func(err error) bool {
		return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsTooManyRequests(err) ||
			apierrors.IsServiceUnavailable(err) || apierrors.IsInternalError(err) || os.IsTimeout(err) ||
			utilnet.IsConnectionReset(err) || utilnet.IsProbableEOF(err) || utilnet.IsHTTP2ConnectionLost(err)
	}, fn)
}

func seed(ctx context.Context, client typed.CoreV1Interface) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	if _, err := client.Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil {
		return err
	}
	// Admission resolves the default account even with token mounting disabled.
	if err := wait.PollUntilContextTimeout(ctx, time.Second, time.Minute, true, func(ctx context.Context) (bool, error) {
		_, err := client.ServiceAccounts(namespace).Get(ctx, "default", metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return err == nil, err
	}); err != nil {
		return fmt.Errorf("waiting for default service account: %w", err)
	}
	pods := client.Pods(namespace)
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(16)
	for i := range count {
		if ctx.Err() != nil {
			break
		}
		if i%2000 == 0 {
			log.Printf("Seeding resident Pods %d/%d", i, count)
		}
		group.Go(func() error {
			pod := resident(i)
			err := retryTransient(func() error {
				_, err := pods.Create(ctx, pod, metav1.CreateOptions{})
				return err
			})
			// A timed-out create may have persisted in our fresh namespace.
			if err != nil && !apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("creating %s: %w", pod.Name, err)
			}
			return nil
		})
	}
	return group.Wait()
}

func verify(ctx context.Context, pods typed.PodInterface) error {
	uids := make([]string, 0, count)
	var scheduled, gated, fullBytes int
	opts := metav1.ListOptions{Limit: 500}
	for {
		var page *corev1.PodList
		err := retryTransient(func() error {
			var err error
			page, err = pods.List(ctx, opts)
			return err
		})
		if err != nil {
			return err
		}
		for i := range page.Items {
			p := &page.Items[i]
			if p.Spec.NodeName != "" {
				scheduled++
			}
			if len(p.Spec.SchedulingGates) == 1 && p.Spec.SchedulingGates[0].Name == gate {
				gated++
			}
			if p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodPending || p.Spec.SchedulerName != namespace ||
				p.UID == "" || len(p.Annotations[projected]) != projectedSize || len(p.Annotations[local]) != localSize {
				return fmt.Errorf("unexpected resident Pod state or payload for %s", p.Name)
			}
			fullBytes += p.Size()
			uids = append(uids, string(p.UID))
		}
		opts.Continue = page.Continue
		if opts.Continue == "" {
			break
		}
	}
	if len(uids) != count || scheduled != 0 || gated != count {
		return fmt.Errorf("expected %d gated, unscheduled resident Pods, found %d total, %d gated, %d scheduled", count, len(uids), gated, scheduled)
	}
	slices.Sort(uids)
	hash := sha256.New()
	for _, uid := range uids {
		fmt.Fprintln(hash, uid)
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"namespace": namespace, "count": len(uids), "scheduled": scheduled, "gated": gated,
		"projected_annotation_bytes_per_pod": projectedSize, "unprojected_annotation_bytes_per_pod": localSize,
		"total_full_protobuf_bytes": fullBytes, "uid_sha256": fmt.Sprintf("%x", hash.Sum(nil)),
	})
}

func run() error {
	check := flag.Bool("verify", false, "verify the existing resident inventory without writing")
	flag.Parse()
	if flag.NArg() != 0 {
		return fmt.Errorf("expected no arguments other than -verify")
	}
	raw, err := clientcmd.LoadFromFile(os.Getenv("KUBECONFIG"))
	if err != nil {
		return err
	}
	current := raw.Contexts[raw.CurrentContext]
	if raw.CurrentContext != "kind-ovn" || current == nil || current.Cluster != "kind-ovn" {
		return fmt.Errorf("resident requires the kind-ovn context and cluster")
	}
	cfg, err := clientcmd.NewDefaultClientConfig(*raw, nil).ClientConfig()
	if err != nil {
		return err
	}
	cfg.QPS, cfg.Burst, cfg.Timeout = 80, 16, 30*time.Second
	client, err := typed.NewForConfig(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	if !*check {
		if err = seed(ctx, client); err != nil {
			return err
		}
	}
	return verify(ctx, client.Pods(namespace))
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
