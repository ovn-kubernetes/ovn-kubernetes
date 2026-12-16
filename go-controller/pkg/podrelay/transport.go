// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package podrelay

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	typed "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/cert"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

const (
	certDir        = "/run/ovn-pod-relay/"
	connectTimeout = 5 * time.Second
)

// Start publishes the cluster manager's existing Pod informer. A new handler
// on a running informer has its own initial delivery queue to drain before
// any worker may use the snapshot.
func Start(ctx context.Context, address string, clientCA []byte, informer cache.SharedIndexInformer) error {
	pair, err := tls.LoadX509KeyPair(certDir+"tls.crt", certDir+"tls.key")
	if err != nil {
		return err
	}
	ca, err := cert.NewPoolFromBytes(clientCA)
	if err != nil {
		return err
	}
	store := newPodStore()
	handler, err := informer.AddEventHandler(store.handlers())
	if err != nil {
		return err
	}
	if !cache.WaitForNamedCacheSyncWithContext(ctx, handler.HasSynced) {
		return fmt.Errorf("waiting for Pod relay initial sync: %w", ctx.Err())
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler:           podAPI(store),
		ReadHeaderTimeout: connectTimeout,
		IdleTimeout:       time.Minute,
		WriteTimeout:      12 * time.Minute,
		TLSConfig: &tls.Config{
			MinVersion:       tls.VersionTLS12,
			Certificates:     []tls.Certificate{pair},
			ClientCAs:        ca,
			ClientAuth:       tls.RequireAndVerifyClientCert,
			VerifyConnection: verifyNode,
		},
	}
	klog.Infof("Serving Pod watch relay on %s", address)
	context.AfterFunc(ctx, func() { _ = server.Close() })
	go func() {
		if err := server.ServeTLS(listener, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			klog.Errorf("Pod watch relay stopped: %v", err)
		}
	}()
	return nil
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

// NewClient uses the node's existing rotating certificate and pins the
// relay's public certificate. It never forwards the API bearer token.
func NewClient(address, nodeCertDir string) (typed.PodInterface, error) {
	if nodeCertDir == "" {
		return nil, errors.New("pod watch relay requires ovnkube-identity")
	}
	nodeCert := filepath.Join(nodeCertDir, types.OVNNodeCertNamePrefix+"-current.pem")
	cfg := &rest.Config{
		Host:          "https://" + address,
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
	client, err := typed.NewForConfigAndClient(cfg, &http.Client{Transport: &http.Transport{
		TLSClientConfig:       tlsConfig,
		DialContext:           (&net.Dialer{Timeout: connectTimeout}).DialContext,
		TLSHandshakeTimeout:   connectTimeout,
		ResponseHeaderTimeout: connectTimeout,
		IdleConnTimeout:       time.Minute,
		ForceAttemptHTTP2:     true,
	}})
	if err != nil {
		return nil, err
	}
	return client.Pods(corev1.NamespaceAll), nil
}
