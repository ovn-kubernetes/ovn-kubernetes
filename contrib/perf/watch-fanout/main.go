// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// watch-fanout measures established worker watches during an external workload.
package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const projectedPath = "/apis/relay.k8s.ovn.org/v1alpha1/projectedpods"
const protobuf = "application/vnd.kubernetes.protobuf"

type resource struct {
	path, selector, revision string
	projected                bool
	bytes                    atomic.Int64
	reopens                  atomic.Int64
	relists                  atomic.Int64
}

var errExpired = errors.New("watch cursor expired")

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
		if resp.StatusCode == http.StatusGone {
			return nil, errExpired
		}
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

var errInvalidFrame = errors.New("invalid watch frame")

// Retain the most recent complete event so a closed watch can resume at its
// revision. Only the final event needs decoding, even during a Pod burst.
func lastFrame(input io.Reader) ([]byte, error) {
	reader := bufio.NewReaderSize(input, 8192)
	var latest, next []byte
	for {
		var header [4]byte
		if _, err := io.ReadFull(reader, header[:]); err != nil {
			return latest, err
		}
		size := int(binary.BigEndian.Uint32(header[:]))
		if size <= 0 || size > 16<<20 {
			return nil, fmt.Errorf("%w: protobuf size %d", errInvalidFrame, size)
		}
		if cap(next) < size {
			next = make([]byte, size)
		}
		next = next[:size]
		if _, err := io.ReadFull(reader, next); err != nil {
			return latest, err
		}
		latest, next = next, latest
	}
}

func revisionOf(frame []byte) (string, error) {
	var event metav1.WatchEvent
	if err := event.Unmarshal(frame); err != nil {
		return "", err
	}
	if event.Type == "ERROR" {
		return "", errors.New("API server returned an in-stream watch error")
	}
	obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(event.Object.Raw, nil, nil)
	if err != nil {
		return "", err
	}
	md, err := meta.Accessor(obj)
	if err != nil {
		return "", err
	}
	return md.GetResourceVersion(), nil
}

// A projected LIST is a protobuf PodList even when routed through the custom
// API group. Its revision belongs to the relay, independently of core Pods.
func relayRevision(ctx context.Context, client *http.Client, endpoint string) (string, error) {
	resp, err := request(ctx, client, endpoint, protobuf)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(data, nil, nil)
	if err != nil {
		return "", err
	}
	list, err := meta.ListAccessor(obj)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(list.GetResourceVersion(), "relay.") {
		return "", fmt.Errorf("%s returned a non-relay revision", endpoint)
	}
	return list.GetResourceVersion(), nil
}

func openWatch(ctx context.Context, client *http.Client, host, node string, r *resource, group *errgroup.Group) error {
	opts := url.Values{"watch": {"true"}, "allowWatchBookmarks": {"true"}, "resourceVersion": {r.revision}, "timeoutSeconds": {"7200"}}
	if r.selector != "" {
		opts.Set("fieldSelector", r.selector+"="+node)
	}
	open := func() (*http.Response, error) {
		resp, err := request(ctx, client, host+r.path+"?"+opts.Encode(), protobuf)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(resp.Header.Get("Content-Type"), protobuf) {
			resp.Body.Close()
			return nil, fmt.Errorf("%s: unexpected watch encoding %q", r.path, resp.Header.Get("Content-Type"))
		}
		return resp, nil
	}
	resp, err := open()
	if err != nil {
		return err
	}
	group.Go(func() error {
		for {
			last, readErr := lastFrame(io.TeeReader(resp.Body, counter{&r.bytes}))
			resp.Body.Close()
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(readErr, errInvalidFrame) {
				return fmt.Errorf("%s watch on %s: %w", node, r.path, readErr)
			}
			if len(last) > 0 {
				rv, err := revisionOf(last)
				if err != nil || rv == "" {
					return fmt.Errorf("%s: cannot resume %s: missing revision or invalid event: %v", node, r.path, err)
				}
				opts.Set("resourceVersion", rv)
			}
			resp, err = open()
			if errors.Is(err, errExpired) && r.projected {
				// A slow reader may have missed the relay's replay window.
				// Count its extra LIST separately from watch bytes.
				r.relists.Add(1)
				var rv string
				rv, err = relayRevision(ctx, client, host+r.path)
				if err == nil {
					opts.Set("resourceVersion", rv)
					resp, err = open()
				}
			}
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("%s: reopen %s: %w", node, r.path, err)
			}
			r.reopens.Add(1)
		}
	})
	return nil
}

func directConfig() (*rest.Config, error) {
	const dir = "/tmp/fanout-relay/"
	addr, err := os.ReadFile(dir + "address")
	if err != nil {
		return nil, err
	}
	return &rest.Config{
		Host: "https://" + strings.TrimSpace(string(addr)),
		TLSClientConfig: rest.TLSClientConfig{
			CAFile: dir + "tls.crt", CertFile: dir + "client.crt", KeyFile: dir + "client.key",
			ServerName: "ovn-pod-relay",
		},
	}, nil
}

func sample(ctx context.Context, client *http.Client, host string, resources []*resource, target, real int, mode, phase string, enc *json.Encoder) error {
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
		if !strings.HasPrefix(line, "process_cpu_seconds_total ") && !strings.HasPrefix(line, "process_start_time_seconds ") && !strings.HasPrefix(line, "apiserver_longrunning_requests{") && !strings.HasPrefix(line, "apiserver_watch_events_sizes_sum{") {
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
		for _, kind := range []string{"pods", "nodes", "projectedpods"} {
			if strings.Contains(f[0], `resource="`+kind+`"`) {
				if strings.HasPrefix(f[0], "apiserver_longrunning_requests{") {
					if strings.Contains(f[0], `verb="WATCH"`) {
						values[kind+"_open"] += val
					}
				} else {
					values[kind] += val
				}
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
	reopens := map[string]int64{}
	relists := map[string]int64{}
	for _, r := range resources {
		key := r.path
		if r.projected {
			// The direct endpoint has the same path as the local Pod watch.
			key = "projectedpods"
		}
		read[key] = r.bytes.Load()
		reopens[key] = r.reopens.Load()
		relists[key] = r.relists.Load()
	}
	return enc.Encode(map[string]any{
		"time": time.Now().UTC(), "phase": phase, "target": target, "real": real, "optimized": true, "mode": mode,
		"server": values, "syntheticResponseBytes": read, "watchReopens": reopens, "watchRelists": relists,
	})
}

func run() error {
	target := flag.Int("target", 0, "total real and simulated OVN workers")
	real := flag.Int("real", 0, "number of real OVN workers")
	mode := flag.String("relay-mode", "", "direct or aggregate")
	tokenFile := flag.String("worker-token-file", "", "service account token for simulated workers")
	out := flag.String("out", "fanout.jsonl", "counter samples")
	flag.Parse()
	if *target < *real || *target < 1 || *target > 600 || *real < 0 || flag.NArg() == 0 {
		return errors.New("expected 1..600 total workers, a valid real-worker count and a workload command")
	}
	if *mode != "direct" && *mode != "aggregate" {
		return errors.New("-relay-mode must be direct or aggregate")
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
	resources := []*resource{{path: "/api/v1/pods", selector: "spec.nodeName"}, {path: "/api/v1/nodes"}}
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
	projected := &resource{path: projectedPath, projected: true}
	relayConfig := workerConfig
	if *mode == "direct" {
		projected.path = "/api/v1/pods"
		relayConfig, err = directConfig()
		if err != nil {
			return err
		}
	}
	relayClient, err := clientFor(relayConfig)
	if err != nil {
		return err
	}
	relayBase := strings.TrimRight(relayConfig.Host, "/")
	projected.revision, err = relayRevision(ctx, relayClient, relayBase+projected.path)
	relayClient.CloseIdleConnections()
	if err != nil {
		return fmt.Errorf("initial %s relay LIST: %w", *mode, err)
	}
	resources = append(resources, projected)
	var setup errgroup.Group
	setup.SetLimit(8)
	for i := 0; i < *target-*real; i++ {
		setup.Go(func() error {
			client, err := clientFor(workerConfig)
			if err != nil {
				return err
			}
			for _, r := range resources {
				host := base
				if r.projected {
					host = relayBase
					if *mode == "direct" {
						client, err = clientFor(relayConfig)
						if err != nil {
							return err
						}
					}
				}
				if err = openWatch(ctx, client, host, fmt.Sprintf("fanout-empty-%d", i), r, group); err != nil {
					return fmt.Errorf("worker %d %s: %w", i, r.path, err)
				}
			}
			return nil
		})
	}
	if err = setup.Wait(); err != nil {
		cancel()
		if watchErr := group.Wait(); watchErr != nil {
			return watchErr
		}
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
	log.Printf("All %d simulated workers connected alongside %d real workers via %s", *target-*real, *real, *mode)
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
