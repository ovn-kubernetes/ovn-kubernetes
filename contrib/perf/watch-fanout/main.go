// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// watch-fanout measures established worker watches during an external workload.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const leasePath = "/apis/coordination.k8s.io/v1/namespaces/ovn-kubernetes/leases/ovnkube-ic-peer-publisher"
const protobuf = "application/vnd.kubernetes.protobuf"

type resource struct {
	path, selector, accept, revision string
	bytes                            atomic.Int64
}

func request(ctx context.Context, client *http.Client, endpoint, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "ovn-watch-fanout")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", req.URL.Path, resp.Status)
	}
	return resp, nil
}

// Each synthetic worker has its own TLS connection and multiplexes its watches.
func clientFor(cfg *rest.Config) (*http.Client, error) {
	tlsConfig, err := rest.TLSConfigFor(cfg)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{TLSClientConfig: tlsConfig, ForceAttemptHTTP2: true, ResponseHeaderTimeout: 60 * time.Second}
	if cfg.Proxy != nil {
		tr.Proxy = cfg.Proxy
	}
	transport, err := rest.HTTPWrappersForConfig(cfg, tr)
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: transport}, nil
}

type counter struct{ total *atomic.Int64 }

func (c counter) Write(p []byte) (int, error) { c.total.Add(int64(len(p))); return len(p), nil }

// Reject a closed stream. Continuing after a lost reader would measure a smaller fan-out.
func openWatch(ctx context.Context, client *http.Client, host, node string, r *resource, group *errgroup.Group) error {
	opts := url.Values{"watch": {"true"}, "allowWatchBookmarks": {"true"}, "resourceVersion": {r.revision}, "timeoutSeconds": {"7200"}}
	if r.selector != "" {
		opts.Set("fieldSelector", r.selector+"="+node)
	}
	resp, err := request(ctx, client, host+r.path+"?"+opts.Encode(), r.accept)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), strings.Split(r.accept, ",")[0]) {
		resp.Body.Close()
		return fmt.Errorf("%s: unexpected watch encoding %q", r.path, resp.Header.Get("Content-Type"))
	}
	group.Go(func() error {
		defer resp.Body.Close()
		_, err := io.Copy(counter{&r.bytes}, resp.Body)
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("%s watch on %s closed: %v", node, r.path, err)
	})
	return nil
}

func checkLease(ctx context.Context, client *http.Client, host string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	resp, err := request(ctx, client, host+leasePath, "application/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var lease struct {
		Spec struct {
			HolderIdentity string
			RenewTime      time.Time
		}
	}
	if err = json.NewDecoder(resp.Body).Decode(&lease); err != nil {
		return err
	}
	if lease.Spec.HolderIdentity != "icpeer-v1alpha1" || time.Since(lease.Spec.RenewTime) > 90*time.Second {
		return errors.New("publisher lease is inactive")
	}
	return nil
}

func sample(ctx context.Context, client *http.Client, host string, resources []*resource, target, real int, mode bool, phase string, enc *json.Encoder) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	resp, err := request(ctx, client, host+"/metrics", "text/plain")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	values := map[string]float64{}
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "process_cpu_seconds_total ") && !strings.HasPrefix(line, "process_start_time_seconds ") && !strings.HasPrefix(line, "apiserver_watch_events_sizes_sum{") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 {
			return fmt.Errorf("unexpected counter: %s", line)
		}
		val, err := strconv.ParseFloat(f[1], 64)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(line, "apiserver_") {
			values[f[0]] = val
			continue
		}
		for _, kind := range []string{"pods", "nodes", "icpodpeers", "icnodepeers"} {
			if strings.Contains(f[0], `resource="`+kind+`"`) {
				values[kind] += val
			}
		}
	}
	if err = scanner.Err(); err != nil {
		return err
	}
	if _, ok := values["pods"]; !ok || values["process_start_time_seconds"] == 0 {
		return errors.New("missing API server metrics")
	}
	read := map[string]int64{}
	for _, r := range resources {
		read[r.path] = r.bytes.Load()
	}
	return enc.Encode(map[string]any{"time": time.Now().UTC(), "phase": phase, "target": target, "real": real, "optimized": mode, "server": values, "syntheticResponseBytes": read})
}

func run() error {
	target := flag.Int("target", 0, "total real and simulated OVN workers")
	real := flag.Int("real", 0, "number of real OVN workers")
	mode := flag.Bool("peers", false, "use the optimized Node and Pod watch layout")
	tokenFile := flag.String("worker-token-file", "", "service account token for simulated workers")
	out := flag.String("out", "fanout.jsonl", "counter samples")
	flag.Parse()
	if *target < *real || *target < 1 || *target > 600 || *real < 0 || flag.NArg() == 0 {
		return errors.New("expected 1..600 total workers, a valid real-worker count and a workload command")
	}
	config, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
	if err != nil {
		return err
	}
	metricsClient, err := clientFor(config)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	group, ctx := errgroup.WithContext(ctx)
	base := strings.TrimRight(config.Host, "/")
	resources := []*resource{{path: "/api/v1/pods", accept: protobuf + ",application/json"}, {path: "/api/v1/nodes", accept: protobuf + ",application/json"}}
	if *mode {
		resources[0].selector = "spec.nodeName"
		resources[1].selector = "metadata.name"
		for _, r := range []string{"icpodpeers", "icnodepeers"} {
			resources = append(resources, &resource{path: "/apis/k8s.ovn.org/v1alpha1/" + r, accept: "application/json"})
		}
	}
	for _, r := range resources {
		resp, err := request(ctx, metricsClient, base+r.path+"?limit=1", "application/json")
		if err != nil {
			return err
		}
		var list struct {
			Metadata struct{ ResourceVersion string }
		}
		err = json.NewDecoder(resp.Body).Decode(&list)
		resp.Body.Close()
		if err != nil || list.Metadata.ResourceVersion == "" {
			return fmt.Errorf("%s: missing snapshot revision: %v", r.path, err)
		}
		r.revision = list.Metadata.ResourceVersion
	}
	workerConfig := config
	if *tokenFile != "" {
		workerConfig = rest.AnonymousClientConfig(config)
		workerConfig.BearerTokenFile = *tokenFile
	}
	var setup errgroup.Group
	setup.SetLimit(8)
	for i := 0; i < *target-*real; i++ {
		setup.Go(func() error {
			client, err := clientFor(workerConfig)
			if err != nil {
				return err
			}
			for _, r := range resources {
				if err = openWatch(ctx, client, base, fmt.Sprintf("fanout-empty-%d", i), r, group); err != nil {
					return err
				}
			}
			if *mode {
				// Both the Node and Pod informers independently check publisher availability.
				for range 2 {
					group.Go(func() error {
						ticker := time.NewTicker(30*time.Second + time.Duration(rand.Int64N(int64(12*time.Second))))
						defer ticker.Stop()
						for {
							select {
							case <-ctx.Done():
								return nil
							case <-ticker.C:
								if err := checkLease(ctx, client, base); err != nil {
									return err
								}
							}
						}
					})
				}
			}
			return nil
		})
	}
	if err = setup.Wait(); err != nil {
		return err
	}
	file, err := os.Create(*out)
	if err != nil {
		return err
	}
	defer file.Close()
	enc := json.NewEncoder(file)
	snapshot := func(phase string) error {
		return sample(ctx, metricsClient, base, resources, *target, *real, *mode, phase, enc)
	}
	if err = snapshot("start"); err != nil {
		return err
	}
	log.Printf("All %d simulated workers connected alongside %d real workers", *target-*real, *real)
	command := exec.CommandContext(ctx, flag.Arg(0), flag.Args()[1:]...)
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	finished := make(chan error, 1)
	go func() { finished <- command.Run() }()
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			if err := group.Wait(); err != nil {
				return err
			}
			return ctx.Err()
		case <-ticker.C:
			if err = snapshot("running"); err != nil {
				return err
			}
		case err = <-finished:
			if err != nil {
				if ctx.Err() != nil {
					if watchErr := group.Wait(); watchErr != nil {
						return watchErr
					}
				}
				return err
			}
			if err = snapshot("end"); err != nil {
				return err
			}
			cancel()
			return group.Wait()
		}
	}
}
func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
