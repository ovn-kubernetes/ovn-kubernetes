// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package podrelay

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typed "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/cert"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/podrelay/peers"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

const (
	certDir            = "/run/ovn-pod-relay/"
	connectTimeout     = 5 * time.Second
	relayGroupVersion  = "relay.k8s.ovn.org/v1alpha1"
	relayDiscoveryPath = "/apis/" + relayGroupVersion
	relayResourcePath  = relayDiscoveryPath + "/projectedpods"
)

// Start serves a snapshot only after the reflector has installed a complete
// Pod collection. Standbys retain only the projected fields.
func Start(ctx context.Context, address, mode string, clientCA []byte, client kubernetes.Interface) error {
	if address == "discover" {
		ip := net.ParseIP(os.Getenv("K8S_NODE_IP"))
		if !ip.IsGlobalUnicast() {
			return errors.New("pod relay requires a host IP in K8S_NODE_IP")
		}
		address = net.JoinHostPort(ip.String(), peers.Port)
	}
	pair, err := tls.LoadX509KeyPair(certDir+"tls.crt", certDir+"tls.key")
	if err != nil {
		return err
	}
	tlsConfig, err := serverTLSConfig(certDir, mode, pair, clientCA)
	if err != nil {
		return err
	}
	store := newPodStore()
	lw := cache.NewListWatchFromClient(client.CoreV1().RESTClient(), "pods", corev1.NamespaceAll, fields.Everything())
	reflector := cache.NewNamedReflector("pod-relay", lw, &corev1.Pod{}, store, 0)
	go reflector.RunWithContext(ctx)
	select {
	case <-ctx.Done():
		return fmt.Errorf("waiting for Pod relay initial sync: %w", ctx.Err())
	case <-store.ready:
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler:           podAPI(store, mode),
		ReadHeaderTimeout: connectTimeout,
		IdleTimeout:       time.Minute,
		TLSConfig:         tlsConfig,
		// Keep the server deadline beyond the two-hour synthetic watches.
		// Otherwise all 577 connections turn over together during the burst.
		WriteTimeout: 125 * time.Minute,
	}
	klog.Infof("Serving Pod watch relay on %s mode=%s", address, mode)
	context.AfterFunc(ctx, func() { _ = server.Close() })
	go func() {
		if err := server.ServeTLS(listener, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			klog.Errorf("Pod watch relay stopped: %v", err)
		}
	}()
	return nil
}

// Only the API server's front proxy may assert a caller's identity in headers.
// Keep its trust roots separate from the direct clients' node certificates.
func serverTLSConfig(dir, mode string, pair tls.Certificate, clientCA []byte) (*tls.Config, error) {
	verify := verifyNode
	if mode == "aggregate" {
		ca, err := os.ReadFile(filepath.Join(dir, "requestheader-client-ca-file"))
		if err != nil {
			return nil, err
		}
		clientCA = ca
		data, err := os.ReadFile(filepath.Join(dir, "requestheader-allowed-names"))
		if err != nil {
			return nil, err
		}
		var names []string
		if err := json.Unmarshal(data, &names); err != nil {
			return nil, fmt.Errorf("decoding requestheader-allowed-names: %w", err)
		}
		verify = func(conn tls.ConnectionState) error {
			if !slices.Contains(names, conn.VerifiedChains[0][0].Subject.CommonName) {
				return errors.New("expected a trusted Kubernetes front proxy")
			}
			return nil
		}
	}
	ca, err := cert.NewPoolFromBytes(clientCA)
	if err != nil {
		return nil, err
	}
	if mode == "direct" {
		// The benchmark uses a dedicated signer so simulated workers never
		// need access to a real node's private key.
		data, err := os.ReadFile(filepath.Join(dir, "benchmark-ca.crt"))
		if err == nil && !ca.AppendCertsFromPEM(data) {
			return nil, errors.New("invalid Pod relay benchmark CA")
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return &tls.Config{
		MinVersion:       tls.VersionTLS12,
		Certificates:     []tls.Certificate{pair},
		ClientCAs:        ca,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		VerifyConnection: verify,
	}, nil
}

// The KinD client CA also signs credentials for other components. Admit
// only the rotating OVN node identity after normal chain verification.
func verifyNode(conn tls.ConnectionState) error {
	subject := conn.VerifiedChains[0][0].Subject
	node, ok := strings.CutPrefix(subject.CommonName, types.OVNNodeCertCommonNamePrefix+":")
	if !ok || node == "" || !slices.Contains(subject.Organization, types.OVNNodeCertOrganization) {
		return errors.New("expected an OVN node identity")
	}
	return nil
}

// NewClient reuses the worker's Kubernetes transport for aggregation. Direct
// connections use the rotating OVN node identity and no API bearer token.
func NewClient(address, nodeCertDir, mode, nodeName, namespace string, kube kubernetes.Interface) (podReader, error) {
	if mode == "aggregate" {
		return aggregatedPods{kube.CoreV1().RESTClient()}, nil
	}
	if nodeCertDir == "" {
		return nil, errors.New("pod watch relay requires ovnkube-identity")
	}
	nodeCert := filepath.Join(nodeCertDir, types.OVNNodeCertNamePrefix+"-current.pem")
	cfg := &rest.Config{
		ContentConfig: rest.ContentConfig{AcceptContentTypes: runtime.ContentTypeProtobuf},
		TLSClientConfig: rest.TLSClientConfig{
			ServerName: "ovn-pod-relay",
			CAFile:     certDir + "tls.crt",
			CertFile:   nodeCert,
			KeyFile:    nodeCert,
		},
	}
	tlsConfig, err := rest.TLSConfigFor(cfg)
	if err != nil {
		return nil, err
	}
	httpClient := &http.Client{Transport: &http.Transport{
		TLSClientConfig:       tlsConfig,
		DialContext:           (&net.Dialer{Timeout: connectTimeout}).DialContext,
		TLSHandshakeTimeout:   connectTimeout,
		ResponseHeaderTimeout: connectTimeout,
		IdleConnTimeout:       time.Minute,
		ForceAttemptHTTP2:     true,
	}}
	connect := func(addr string) (podReader, error) {
		target := *cfg
		target.Host = "https://" + addr
		client, err := typed.NewForConfigAndClient(&target, httpClient)
		if err != nil {
			return nil, err
		}
		return client.Pods(corev1.NamespaceAll), nil
	}
	if address == "discover" {
		return &relaySet{
			slices:  kube.DiscoveryV1().EndpointSlices(namespace),
			node:    nodeName,
			connect: connect,
		}, nil
	}
	return connect(address)
}

// Aggregation changes the request path. Use the core client's decoder since
// both transports return the same protobuf PodList and watch frames.
type aggregatedPods struct{ core rest.Interface }

func (a aggregatedPods) request(opts metav1.ListOptions) *rest.Request {
	return a.core.Get().AbsPath(relayResourcePath).
		SetHeader("Accept", runtime.ContentTypeProtobuf).
		VersionedParams(&opts, scheme.ParameterCodec)
}

func (a aggregatedPods) List(ctx context.Context, opts metav1.ListOptions) (*corev1.PodList, error) {
	out := &corev1.PodList{}
	err := a.request(opts).Do(ctx).Into(out)
	return out, err
}

func (a aggregatedPods) Watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	opts.Watch = true
	return a.request(opts).Watch(ctx)
}
