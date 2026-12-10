// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1/apis/clientset/versioned/scheme"
	uplinkscheme "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/uplink/v1alpha1/apis/clientset/versioned/scheme"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/csrapprover"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovnwebhook"
	ovntls "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/tls"
	nadclientset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/thirdparty/crd/network-attachment-definition-client/v1/apis/clientset/versioned"
	nadscheme "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/thirdparty/crd/network-attachment-definition-client/v1/apis/clientset/versioned/scheme"
	nadinformers "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/thirdparty/crd/network-attachment-definition-client/v1/apis/informers/externalversions"
	nadlisters "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/thirdparty/crd/network-attachment-definition-client/v1/apis/listers/k8s.cni.cncf.io/v1"
)

var logger = klog.NewKlogr()

// Config contains configuration for the webhook server
type Config struct {
	EnableHybridOverlay     bool
	EnableMultiNetwork      bool
	ExtraAllowedUsers       []string
	CSRAcceptanceConditions []csrapprover.CSRAcceptanceCondition
	PodAdmissionConditions  []ovnwebhook.PodAdmissionConditionOption
	CertDir                 string
	Host                    string
	Port                    int
	ApplyTLSOptions         ovntls.ApplyConfigOptions

	// This field is a constructor used for creating clients and is intended for testing.
	NewKubernetesClient func(*rest.Config) (kubernetes.Interface, error)
}

// Run starts the webhook server
func Run(ctx context.Context, restCfg *rest.Config, config Config) error {
	// We cannot use the default implementation of the webhook server because we need to enable SO_REUSEPORT
	// on the socket to allow for two instances running at the same time (required during upgrades).
	// The webhook server is set up and started in a very similar way to the default one:
	// https://github.com/ovn-kubernetes/ovn-kubernetes/blob/7c0838bb46d6de202f509abe47609c8da09311b2/go-controller/vendor/sigs.k8s.io/controller-runtime/pkg/webhook/server.go#L212

	newKubernetesClient := config.NewKubernetesClient
	if newKubernetesClient == nil {
		newKubernetesClient = func(cfg *rest.Config) (kubernetes.Interface, error) {
			return kubernetes.NewForConfig(cfg)
		}
	}

	kubeClient, err := newKubernetesClient(restCfg)
	if err != nil {
		return fmt.Errorf("error creating clientset: %v", err)
	}

	stopCh := make(chan struct{})
	defer close(stopCh)

	webhookMux := http.NewServeMux()

	informerFactory := informers.NewSharedInformerFactory(kubeClient, 10*time.Minute)
	nodeInformer := informerFactory.Core().V1().Nodes().Informer()
	informerFactory.Start(stopCh)
	klog.Infof("Waiting for caches to sync")
	if !cache.WaitForCacheSync(ctx.Done(), nodeInformer.HasSynced) {
		return fmt.Errorf("failed to sync admission informer caches")
	}

	nodeLister := listers.NewNodeLister(nodeInformer.GetIndexer())

	nodeWebhook := admission.WithValidator(
		scheme.Scheme,
		ovnwebhook.NewNodeAdmissionWebhook(nodeLister, config.EnableHybridOverlay, config.ExtraAllowedUsers...),
	).WithRecoverPanic(true)

	nodeHandler, err := admission.StandaloneWebhook(
		nodeWebhook,
		admission.StandaloneOptions{
			Logger:      logger.WithName("node.network-identity"),
			MetricsPath: "node.network-identity",
		},
	)
	if err != nil {
		return fmt.Errorf("failed to setup the node admission webhook: %w", err)
	}
	webhookMux.Handle("/node", nodeHandler)

	// The NAD CRD is only installed with multi-network. Without it there are
	// no user defined networks, and the pod webhook does not validate them.
	var nadLister nadlisters.NetworkAttachmentDefinitionLister
	var nadSynced cache.InformerSynced
	if config.EnableMultiNetwork {
		nadClient, err := nadclientset.NewForConfig(restCfg)
		if err != nil {
			return fmt.Errorf("error creating NetworkAttachmentDefinition clientset: %v", err)
		}
		nadInformerFactory := nadinformers.NewSharedInformerFactory(nadClient, 10*time.Minute)
		nadInformer := nadInformerFactory.K8sCniCncfIo().V1().NetworkAttachmentDefinitions()
		nadLister = nadInformer.Lister()
		nadSynced = nadInformer.Informer().HasSynced
		nadInformerFactory.Start(stopCh)
		// Do not wait for this cache before serving. If the NAD CRD is
		// installed later, the server would not start, and the API server
		// would reject every node and pod update in the meantime. Until the
		// cache is synced the pod webhook only rejects ovnkube-node changes
		// to user defined network entries of the pod network annotation.
		go func() {
			klog.Infof("Waiting for the NetworkAttachmentDefinition cache to sync")
			if cache.WaitForCacheSync(ctx.Done(), nadSynced) {
				klog.Infof("NetworkAttachmentDefinition cache synced")
			}
		}()
	}

	podWebhook := admission.WithValidator(
		scheme.Scheme,
		ovnwebhook.NewPodAdmissionWebhook(nodeLister, nadLister, nadSynced, config.PodAdmissionConditions, config.ExtraAllowedUsers...),
	).WithRecoverPanic(true)
	podHandler, err := admission.StandaloneWebhook(
		podWebhook,
		admission.StandaloneOptions{
			Logger:      logger.WithName("pod.network-identity"),
			MetricsPath: "pod.network-identity",
		},
	)
	if err != nil {
		return fmt.Errorf("failed to setup the pod admission webhook: %w", err)
	}
	webhookMux.Handle("/pod", podHandler)

	uplinkStateWebhook := admission.WithValidator(
		uplinkscheme.Scheme,
		ovnwebhook.NewUplinkStateAdmissionWebhook(),
	).WithRecoverPanic(true)
	uplinkStateHandler, err := admission.StandaloneWebhook(uplinkStateWebhook, admission.StandaloneOptions{
		Logger:      logger.WithName("uplinkstate.network-identity"),
		MetricsPath: "uplinkstate.network-identity",
	})
	if err != nil {
		return fmt.Errorf("failed to setup the UplinkState admission webhook: %w", err)
	}
	webhookMux.Handle("/uplinkstate", uplinkStateHandler)

	nadWebhook := admission.WithValidator(
		nadscheme.Scheme,
		ovnwebhook.NewNADAdmissionWebhook(),
	).WithRecoverPanic(true)
	nadHandler, err := admission.StandaloneWebhook(nadWebhook, admission.StandaloneOptions{
		Logger:      logger.WithName("nad.network-identity"),
		MetricsPath: "nad.network-identity",
	})
	if err != nil {
		return fmt.Errorf("failed to setup the NetworkAttachmentDefinition admission webhook: %w", err)
	}
	webhookMux.Handle("/nad", nadHandler)

	certPath := filepath.Join(config.CertDir, "tls.crt")
	keyPath := filepath.Join(config.CertDir, "tls.key")
	certWatcher, err := certwatcher.New(certPath, keyPath)
	if err != nil {
		return fmt.Errorf("failed to setup certwatcher: %v", err)
	}

	cfg := &tls.Config{
		NextProtos:     []string{"h2"},
		GetCertificate: certWatcher.GetCertificate,
	}

	config.ApplyTLSOptions(cfg)

	go func() {
		if err := certWatcher.Start(ctx); err != nil {
			klog.Fatalf("Certificate watcher failed to start: %v", err)
		}
	}()
	srv := &http.Server{
		Handler:           webhookMux,
		IdleTimeout:       90 * time.Second,
		ReadHeaderTimeout: 32 * time.Second,
	}

	l := net.ListenConfig{
		Control: func(_, _ string, c syscall.RawConn) error {
			return c.Control(func(fd uintptr) {
				// Enable SO_REUSEPORT
				err := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, unix.SO_REUSEPORT, 1)
				if err != nil {
					klog.Fatalf("Failed to set SO_REUSEPORT: %v", err)
				}
			})
		},
	}

	innerListener, err := l.Listen(ctx, "tcp", net.JoinHostPort(config.Host, strconv.Itoa(config.Port)))
	if err != nil {
		return fmt.Errorf("failed to create the listener: %v", err)
	}
	listener := tls.NewListener(innerListener, cfg)

	idleWebhookConnectionsClosed := make(chan struct{})

	go func() {
		<-ctx.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Minute)
		defer cancel()
		defer close(idleWebhookConnectionsClosed)

		if err := srv.Shutdown(ctx); err != nil {
			klog.Errorf("Failed shutting down the HTTP server: %v", err)
		}
	}()

	klog.Infof("Starting the webhook server")

	err = srv.Serve(listener)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("webhook server failed: %w", err)
	}

	if ctx.Err() != nil {
		klog.Infof("Waiting for the webhook server to gracefully close")
		<-idleWebhookConnectionsClosed
	}

	return nil

}
