// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// watch-fanout measures established worker watches during an external workload.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/encoding/protowire"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	discovery "k8s.io/client-go/kubernetes/typed/discovery/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/podrelay/peers"
)

const connectTimeout = 5 * time.Second
const nodePeerPath = "/apis/k8s.ovn.org/v1alpha1/icnodepeers"
const projectedPath = "/apis/relay.k8s.ovn.org/v1alpha1/projectedpods"
const protobuf = "application/vnd.kubernetes.protobuf"

type resource struct {
	path, selector, revision string
	relayBase, relayIP       string
	background               int
	workers, reconnecting    int // guarded by relayPool.mu
	active                   atomic.Int64
	relistBytes              atomic.Int64
	bytes                    atomic.Int64
	reopens                  atomic.Int64
	relists                  atomic.Int64
}

type recovery struct {
	Worker         string    `json:"worker"`
	From           string    `json:"from"`
	To             string    `json:"to"`
	DisconnectedAt time.Time `json:"disconnectedAt"`
	ConnectedAt    time.Time `json:"connectedAt,omitzero"`
	FirstFrameAt   time.Time `json:"firstFrameAt,omitzero"`
	LastRV         string    `json:"lastRV"`
	WatchRV        string    `json:"watchRV"`
	Relists        int       `json:"relists"`
	RelistBytes    int64     `json:"relistBytes"`
	FailedAttempts int       `json:"failedAttempts"`
	Error          string    `json:"error,omitempty"`
}

// The benchmark starts with three known hosts. Each worker rediscovers ready
// endpoints after a disconnect, while counters stay tied to the initial IPs.
type relayPool struct {
	byAddress  map[string]*resource
	mu         sync.Mutex
	recoveries []*recovery
	digests    map[string]string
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
	if cfg.ServerName == "ovn-pod-relay" {
		tr.DialContext = (&net.Dialer{Timeout: connectTimeout}).DialContext
		tr.TLSHandshakeTimeout = connectTimeout
		tr.ResponseHeaderTimeout = connectTimeout
	}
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

// Read just the length-delimited protobuf fields leading to Pod metadata.
// Decoding every Pod in all 577 simulated workers would load the CI host.
func fieldBytes(data []byte, field protowire.Number) []byte {
	for len(data) != 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 || typ != protowire.BytesType {
			return nil
		}
		value, size := protowire.ConsumeBytes(data[n:])
		if size < 0 {
			return nil
		}
		if num == field {
			return value
		}
		data = data[n+size:]
	}
	return nil
}

// Compare the same interval on every stream, regardless of initial snapshot
// time or shutdown races. Hash the ordered workload frames through the last
// launch. Bookmarks and unrelated Pods have no matching namespace.
func (pool *relayPool) burstDigest(node string) func([]byte) {
	h := sha256.New()
	adds := 0
	return func(frame []byte) {
		if adds == 3000 {
			return
		}
		// WatchEvent.object.raw contains the Kubernetes protobuf prefix, then
		// Unknown.raw with the serialized Pod.
		raw := fieldBytes(fieldBytes(frame, 2), 1)
		pod := fieldBytes(bytes.TrimPrefix(raw, []byte("k8s\x00")), 2)
		ns := fieldBytes(fieldBytes(pod, 1), 3)
		if !bytes.HasPrefix(ns, []byte("udn-density-l2-pods-netpol-")) {
			return
		}
		h.Write(frame)
		if string(fieldBytes(frame, 1)) == "ADDED" {
			adds++
			if adds == 3000 {
				pool.mu.Lock()
				pool.digests[node] = fmt.Sprintf("%x", h.Sum(nil))
				pool.mu.Unlock()
			}
		}
	}
}

// Keep the last complete frame for resumption. After a reconnect, verify
// the first frame too so a successful HTTP handshake alone cannot count as
// resumed delivery.
func lastFrame(input io.Reader, first func([]byte) error, observe func([]byte)) ([]byte, error) {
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
		if observe != nil {
			observe(next)
		}
		if first != nil && string(fieldBytes(next, 1)) != "BOOKMARK" {
			if err := first(next); err != nil {
				return nil, fmt.Errorf("%w: %v", errInvalidFrame, err)
			}
			first = nil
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

// Only the three initial snapshots are decoded in full. Verify each relay has
// projected the resident workload before launching any of the burst Pods.
func initialSnapshot(ctx context.Context, client *http.Client, endpoint string) (string, int, error) {
	resp, err := request(ctx, client, endpoint, protobuf)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", 0, err
	}
	obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(data, nil, nil)
	if err != nil {
		return "", 0, err
	}
	list, ok := obj.(*corev1.PodList)
	if !ok || !strings.HasPrefix(list.ResourceVersion, "relay.") {
		return "", 0, fmt.Errorf("%s did not return a relay PodList", endpoint)
	}
	count := 0
	for i := range list.Items {
		if list.Items[i].Namespace == "relay-resident" {
			count++
		}
	}
	return list.ResourceVersion, count, nil
}

// A simultaneous relist must transfer every byte, but simulated workers don't
// need to cache hundreds of copies of the resident Pods. The relay's Kubernetes
// protobuf encoder writes Unknown.typeMeta, Unknown.raw, then PodList.metadata
// at the start of the raw payload. Drain the remaining data before watching.
func streamedRevision(input io.Reader) (string, error) {
	r := bufio.NewReader(input)
	var prefix [4]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil || string(prefix[:]) != "k8s\x00" {
		return "", errors.New("invalid Kubernetes protobuf prefix")
	}
	field := func(in *bufio.Reader, tag byte, maxSize uint64) (int64, error) {
		wire, err := in.ReadByte()
		if err != nil || wire != tag {
			return 0, fmt.Errorf("expected protobuf tag %x, got %x", tag, wire)
		}
		n, err := binary.ReadUvarint(in)
		if err != nil || n > maxSize {
			return 0, fmt.Errorf("invalid length for tag %x", tag)
		}
		return int64(n), nil
	}
	n, err := field(r, 0x0a, 1<<16)
	if err != nil {
		return "", err
	}
	if _, err = io.CopyN(io.Discard, r, n); err != nil {
		return "", err
	}
	n, err = field(r, 0x12, 1<<31)
	if err != nil {
		return "", err
	}
	raw := &io.LimitedReader{R: r, N: n}
	pods := bufio.NewReader(raw)
	n, err = field(pods, 0x0a, 1<<16)
	if err != nil {
		return "", err
	}
	buf := make([]byte, n)
	if _, err = io.ReadFull(pods, buf); err != nil {
		return "", err
	}
	var meta metav1.ListMeta
	if err = meta.Unmarshal(buf); err != nil || !strings.HasPrefix(meta.ResourceVersion, "relay.") {
		return "", errors.New("invalid relay LIST revision")
	}
	if _, err = io.Copy(io.Discard, pods); err != nil {
		return "", err
	}
	if raw.N != 0 {
		return "", io.ErrUnexpectedEOF
	}
	_, err = io.Copy(io.Discard, r)
	return meta.ResourceVersion, err
}

func (r *resource) relist(ctx context.Context, client *http.Client, event *recovery) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	r.relists.Add(1)
	event.Relists++
	resp, err := request(ctx, client, r.relayBase+r.path, protobuf)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var size atomic.Int64
	rv, err := streamedRevision(io.TeeReader(resp.Body, counter{&size}))
	r.relistBytes.Add(size.Load())
	event.RelistBytes += size.Load()
	return rv, err
}

func watchResponse(ctx context.Context, client *http.Client, host string, r *resource, opts url.Values) (*http.Response, error) {
	encoding := protobuf
	if r.path == nodePeerPath {
		encoding = "application/json"
	}
	resp, err := request(ctx, client, host+r.path+"?"+opts.Encode(), encoding)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), encoding) {
		resp.Body.Close()
		return nil, fmt.Errorf("%s: unexpected watch encoding %q", r.path, resp.Header.Get("Content-Type"))
	}
	return resp, nil
}

// Offer the last complete frame's cursor to each relay before downloading
// a snapshot. A transport error alone does not expire the cursor.
func (pool *relayPool) recoverWatch(ctx context.Context, client *http.Client, endpoints discovery.EndpointSliceInterface, old *resource, opts url.Values, event *recovery) (*resource, *http.Response, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt != 0 {
			select {
			case <-time.After(time.Duration(attempt) * time.Second):
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		candidates := []*resource{old}
		if endpoints != nil {
			discoverCtx, cancel := context.WithTimeout(ctx, connectTimeout)
			addrs, err := peers.Discover(discoverCtx, endpoints)
			cancel()
			if err != nil {
				event.FailedAttempts++
				lastErr = err
				continue
			}
			candidates = nil
			for _, addr := range peers.Ranked(event.Worker, addrs) {
				if r := pool.byAddress[addr]; r != nil {
					candidates = append(candidates, r)
				}
			}
			if len(candidates) == 0 {
				event.FailedAttempts++
				lastErr = errors.New("no known relay in discovered endpoints")
			}
		}
		var expired []*resource
		for _, r := range candidates {
			resp, err := watchResponse(ctx, client, r.relayBase, r, opts)
			if err == nil {
				return r, resp, nil
			}
			lastErr = err
			event.FailedAttempts++
			if errors.Is(err, errExpired) {
				expired = append(expired, r)
			}
		}
		for _, r := range expired {
			rv, err := r.relist(ctx, client, event)
			if err == nil {
				opts.Set("resourceVersion", rv)
				var resp *http.Response
				resp, err = watchResponse(ctx, client, r.relayBase, r, opts)
				if err == nil {
					return r, resp, nil
				}
			}
			lastErr = err
			event.FailedAttempts++
		}
	}
	return nil, nil, lastErr
}

// A CRD streams JSON. Keep the last complete event's version if a
// disconnect splits the next event, just as for the protobuf watches.
func drainNodePeers(input io.Reader) (string, error) {
	dec := json.NewDecoder(input)
	var rv string
	for {
		var event struct {
			Type   string
			Object struct {
				Metadata struct{ ResourceVersion string }
			}
		}
		if err := dec.Decode(&event); err != nil {
			return rv, err
		}
		if event.Type == "ERROR" || event.Object.Metadata.ResourceVersion == "" {
			return "", fmt.Errorf("%w: unexpected Node peer event %q", errInvalidFrame, event.Type)
		}
		rv = event.Object.Metadata.ResourceVersion
	}
}

func openWatch(ctx context.Context, client *http.Client, host, node string, r *resource, group *errgroup.Group, pool *relayPool, endpoints discovery.EndpointSliceInterface) error {
	opts := url.Values{"watch": {"true"}, "allowWatchBookmarks": {"true"}, "resourceVersion": {r.revision}, "timeoutSeconds": {"7200"}}
	if r.selector != "" {
		opts.Set("fieldSelector", r.selector+"="+node)
	}
	resp, err := watchResponse(ctx, client, host, r, opts)
	if err != nil {
		return err
	}
	r.active.Add(1)
	if pool != nil {
		pool.mu.Lock()
		r.workers++
		pool.mu.Unlock()
	}
	group.Go(func() error {
		var first func([]byte) error
		var observe func([]byte)
		if pool != nil && pool.digests != nil {
			observe = pool.burstDigest(node)
		}
		for {
			input := io.TeeReader(resp.Body, counter{&r.bytes})
			var last []byte
			var readErr error
			if r.path == nodePeerPath {
				var rv string
				rv, readErr = drainNodePeers(input)
				if rv != "" {
					opts.Set("resourceVersion", rv)
				}
			} else {
				last, readErr = lastFrame(input, first, observe)
			}
			r.active.Add(-1)
			disconnected := time.Now().UTC()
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
			if pool == nil {
				resp, err = watchResponse(ctx, client, host, r, opts)
			} else {
				old := r
				pool.mu.Lock()
				old.workers--
				old.reconnecting++
				pool.mu.Unlock()
				event := &recovery{Worker: node, From: old.relayIP, DisconnectedAt: disconnected, LastRV: opts.Get("resourceVersion")}
				r, resp, err = pool.recoverWatch(ctx, client, endpoints, old, opts, event)
				pool.mu.Lock()
				pool.recoveries = append(pool.recoveries, event)
				if err != nil {
					event.Error = err.Error()
					r = old
				} else {
					old.reconnecting--
					r.workers++
					event.To = r.relayIP
					event.WatchRV = opts.Get("resourceVersion")
					event.ConnectedAt = time.Now().UTC()
					first = func(data []byte) error {
						rv, e := revisionOf(data)
						if e != nil || !strings.HasPrefix(rv, "relay.") {
							return fmt.Errorf("invalid first relay event revision %q: %v", rv, e)
						}
						pool.mu.Lock()
						event.FirstFrameAt = time.Now().UTC()
						pool.mu.Unlock()
						return nil
					}
				}
				pool.mu.Unlock()
			}
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("%s: reopen %s: %w", node, r.path, err)
			}
			r.active.Add(1)
			r.reopens.Add(1)
		}
	})
	return nil
}

func directConfig() *rest.Config {
	const dir = "/tmp/fanout-relay/"
	return &rest.Config{
		TLSClientConfig: rest.TLSClientConfig{
			CAFile: dir + "tls.crt", CertFile: dir + "client.crt", KeyFile: dir + "client.key",
			ServerName: "ovn-pod-relay",
		},
	}
}

// Share only the pre-workload snapshot cursor for each server.
func relayResources(ctx context.Context, client *http.Client, base string, addresses []string, background int) (map[string]*resource, error) {
	relays := make(map[string]*resource, len(addresses))
	for _, addr := range addresses {
		r := &resource{path: projectedPath, relayBase: base}
		if addr != "" {
			ip, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			r.relayBase, r.relayIP, r.path = "https://"+addr, ip, "/api/v1/pods"
		}
		rv, count, err := initialSnapshot(ctx, client, r.relayBase+r.path)
		if err != nil {
			return nil, fmt.Errorf("initial relay LIST at %s: %w", r.relayBase, err)
		}
		if count != background {
			return nil, fmt.Errorf("%s has %d relay-resident Pods, expected %d", r.relayBase, count, background)
		}
		r.background = count
		r.revision = rv
		relays[addr] = r
	}
	return relays, nil
}

func sample(ctx context.Context, client *http.Client, host string, resources []*resource, target, real int, mode, phase string, enc *json.Encoder, pool *relayPool) error {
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
		for _, kind := range []string{"pods", "nodes", "icnodepeers", "projectedpods"} {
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
	coreWatchers := map[string]int64{}
	read := map[string]int64{}
	reopens := map[string]int64{}
	relists := map[string]int64{}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	relayBackground := map[string]int{}
	relayReconnecting := map[string]int{}
	relistBytes := map[string]int64{}
	relayWorkers := map[string]int{}
	relayBytes := map[string]int64{}
	for _, r := range resources {
		key := r.path
		if r.relayBase != "" {
			// The direct endpoint has the same path as the local Pod watch.
			key = "projectedpods"
		} else {
			coreWatchers[key] = r.active.Load()
		}
		n := r.bytes.Load()
		if r.relayIP != "" {
			relayBackground[r.relayIP] = r.background
			relayReconnecting[r.relayIP] = r.reconnecting
			relistBytes[r.relayIP] = r.relistBytes.Load()
			relayWorkers[r.relayIP] = r.workers
			relayBytes[r.relayIP] = n
		}
		read[key] += n
		reopens[key] += r.reopens.Load()
		relists[key] += r.relists.Load()
	}
	var records []*recovery
	var digests map[string]string
	if phase == "end" || phase == "failed" {
		records = pool.recoveries
		digests = pool.digests
	}
	return enc.Encode(map[string]any{
		"time": time.Now().UTC(), "phase": phase, "target": target, "real": real, "optimized": mode != "control", "mode": mode,
		"coreWatchers": coreWatchers, "server": values, "syntheticResponseBytes": read, "watchReopens": reopens, "watchRelists": relists,
		"syntheticRelayWorkers": relayWorkers, "syntheticRelayBytes": relayBytes,
		"syntheticRelayBackground": relayBackground, "syntheticRelayReconnecting": relayReconnecting,
		"syntheticRelayRelistBytes": relistBytes, "syntheticRelayRecoveries": records,
		"syntheticBurstDigests": digests,
	})
}

func workerResources(mode string) []*resource {
	core := []*resource{{path: "/api/v1/pods"}, {path: "/api/v1/nodes"}}
	if mode != "control" {
		core[0].selector = "spec.nodeName"
	}
	if mode == "direct" {
		core[1].selector = "metadata.name"
		core = append(core, &resource{path: nodePeerPath})
	}
	return core
}

func run() (runErr error) {
	background := flag.Int("background-pods", 0, "required relay-resident Pod count per relay")
	target := flag.Int("target", 0, "total real and simulated OVN workers")
	real := flag.Int("real", 0, "number of real OVN workers")
	mode := flag.String("relay-mode", "", "control, direct or aggregate")
	tokenFile := flag.String("worker-token-file", "", "service account token for simulated workers")
	out := flag.String("out", "fanout.jsonl", "counter samples")
	flag.Parse()
	if *target < *real || *target < 1 || *target > 600 || *real < 0 || flag.NArg() == 0 {
		return errors.New("expected 1..600 total workers, a valid real-worker count and a workload command")
	}
	if *mode != "control" && *mode != "direct" && *mode != "aggregate" {
		return errors.New("-relay-mode must be control, direct or aggregate")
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
	core := workerResources(*mode)
	for _, r := range core {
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
	addresses := []string{""} // Aggregation uses the worker's API server.
	relayConfig := workerConfig
	if *mode == "control" {
		addresses = nil
	} else if *mode == "direct" {
		client, err := discovery.NewForConfig(config)
		if err != nil {
			return err
		}
		addresses, err = peers.Discover(ctx, client.EndpointSlices("ovn-kubernetes"))
		if err != nil {
			return err
		}
		if len(addresses) != 3 {
			return fmt.Errorf("expected three ready relays, found %v", addresses)
		}
		relayConfig = directConfig()
	}
	relayClient, err := clientFor(relayConfig)
	if err != nil {
		return err
	}
	relays, err := relayResources(ctx, relayClient, base, addresses, *background)
	relayClient.CloseIdleConnections()
	if err != nil {
		return err
	}
	pool := &relayPool{byAddress: relays, recoveries: []*recovery{}}
	if *background == 20000 && *mode == "direct" {
		pool.digests = make(map[string]string)
	}
	var setup errgroup.Group
	setup.SetLimit(8)
	for i := 0; i < *target-*real; i++ {
		node := fmt.Sprintf("fanout-empty-%d", i)
		projected := relays[""]
		if *mode == "direct" {
			projected = relays[peers.Ranked(node, addresses)[0]]
		}
		setup.Go(func() error {
			client, err := clientFor(workerConfig)
			if err != nil {
				return err
			}
			for _, r := range core {
				if err = openWatch(ctx, client, base, node, r, group, nil, nil); err != nil {
					return fmt.Errorf("worker %d %s: %w", i, r.path, err)
				}
			}
			if *mode == "control" {
				return nil
			}
			var endpoints discovery.EndpointSliceInterface
			if *mode == "direct" {
				d, err := discovery.NewForConfigAndClient(workerConfig, client)
				if err != nil {
					return err
				}
				endpoints = d.EndpointSlices("ovn-kubernetes")
				client, err = clientFor(relayConfig)
				if err != nil {
					return err
				}
			}
			return openWatch(ctx, client, projected.relayBase, node, projected, group, pool, endpoints)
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
	pool.mu.Lock()
	resources := core
	for _, r := range relays {
		log.Printf("%d simulated workers watching %s%s", r.workers, r.relayBase, r.path)
		resources = append(resources, r)
	}
	pool.mu.Unlock()
	defer func() {
		if runErr != nil {
			cancel()
			_ = group.Wait()
			if err := sample(context.Background(), metricsClient, base, resources, *target, *real, *mode, "failed", enc, pool); err != nil {
				log.Printf("failed to write final sample: %v", err)
			}
		}
	}()
	snapshot := func(phase string) error {
		return sample(ctx, metricsClient, base, resources, *target, *real, *mode, phase, enc, pool)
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
