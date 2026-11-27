// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/urfave/cli/v2"

	certificatesv1 "k8s.io/api/certificates/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/probe"
	httpprober "k8s.io/kubernetes/pkg/probe/http"
	utilpointer "k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	identitywebhook "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/cmd/ovnkube-identity/webhook"
	ovnconfig "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/csrapprover"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovnwebhook"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/tls"
	utilerrors "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/errors"
)

type config struct {
	kubeconfig                 string
	apiServer                  string
	logLevel                   int
	port                       int
	host                       string
	certDir                    string
	metricsAddress             string
	leaseNamespace             string
	enableHybridOverlay        bool
	enableMultiNetwork         bool
	disableWebhook             bool
	disableApprover            bool
	waitForKAPIDuration        time.Duration
	localKAPIPort              int
	extraAllowedUsers          cli.StringSlice
	csrAcceptanceConditionFile string
	csrAcceptanceConditions    []csrapprover.CSRAcceptanceCondition
	podAdmissionConditionFile  string
	podAdmissionConditions     []ovnwebhook.PodAdmissionConditionOption
	minTLSVersion              string
	tlsCipherSuites            cli.StringSlice
	tlsCurvePreferences        cli.IntSlice
}

var cliCfg config
var logger = klog.NewKlogr()

// waitForKAPIToStop waits for the local kubernetes-api instance
// to terminate by probing the localhost readyz endpoint.
// If the probe is successful, it means that kubernetes-api is not terminating and the function exits.
// The function periodically (every 5s) probes the readiness endpoint until the request times out or there is an error.
func waitForKAPIToStop(duration time.Duration) error {
	klog.Infof("Waiting (%s) for kubernetes-api to stop...", duration)

	prober := httpprober.New(false)
	kapiURL, err := url.Parse(fmt.Sprintf("https://localhost:%d/readyz", cliCfg.localKAPIPort))
	if err != nil {
		return fmt.Errorf("failed to parse kubernetes-api url: %v", err)
	}
	req, err := httpprober.NewProbeRequest(kapiURL, http.Header{})
	if err != nil {
		return fmt.Errorf("failed to create probe request: %v", err)
	}

	timeoutCh := time.After(cliCfg.waitForKAPIDuration)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			res, failure, err := prober.Probe(req, time.Second)
			if err != nil {
				return fmt.Errorf("HTTP probe failed: %v", err)
			}

			// kube-apiserver will start returning probe failures as soon as it starts to terminate
			if res == probe.Success {
				klog.Infof("kube-apiserver is not terminating, exiting...")
				return nil
			}
			// failure contains the error string on connectivity errors,
			// if the api is down, the connection will get refused
			if res == probe.Failure && strings.Contains(failure, "connection refused") {
				klog.Infof("kube-apiserver terminated, exiting...")
				return nil
			}

			klog.Infof("kube-apiserver is terminating, probe result: %s, message: %s", res, failure)
		case <-timeoutCh:
			return fmt.Errorf("timed out waiting for kubernetes-api to stop")
		}
	}
}

func main() {
	c := cli.NewApp()
	c.Name = "ovnkube-identity"
	c.Usage = "run ovn-kubernetes identity manager, this includes the admission webhook and the CertificateSigningRequest approver"

	c.Action = func(c *cli.Context) error {
		ctrl.SetLogger(logger)
		var level klog.Level
		if err := level.Set(strconv.Itoa(cliCfg.logLevel)); err != nil {
			klog.Errorf("Failed to set klog log level %v", err)
			os.Exit(1)
		}

		klog.Infof("Config: %+v", cliCfg)
		restCfg, err := clientcmd.BuildConfigFromFlags("", cliCfg.kubeconfig)
		if err != nil {
			return err
		}
		if cliCfg.apiServer != "" {
			restCfg.Host = cliCfg.apiServer
		}

		cliCfg.csrAcceptanceConditions, err = csrapprover.InitCSRAcceptanceConditions(cliCfg.csrAcceptanceConditionFile)
		if err != nil {
			return err
		}

		cliCfg.podAdmissionConditions, err = ovnwebhook.InitPodAdmissionConditionOptions(cliCfg.podAdmissionConditionFile)
		if err != nil {
			return err
		}

		runWg := &sync.WaitGroup{}

		ctx, cancel := context.WithCancel(c.Context)
		var errWebhook, errApprover error
		if !cliCfg.disableWebhook {
			runWg.Add(1)
			go func() {
				defer runWg.Done()
				if err := runWebhook(ctx, restCfg); err != nil {
					errWebhook = fmt.Errorf("error running webhook: %v", err)
					cancel()
				}
			}()
		}

		if !cliCfg.disableApprover {
			runWg.Add(1)
			go func() {
				defer runWg.Done()
				if err := runCSRApproverManager(ctx, c.App.Name, restCfg); err != nil {
					errApprover = fmt.Errorf("error running approver: %v", err)
					cancel()
				}
			}()
		}

		runWg.Wait()
		cancel()
		return utilerrors.Join(errWebhook, errApprover)
	}

	c.Flags = []cli.Flag{
		&cli.StringFlag{
			Name:        "kubeconfig",
			Usage:       "kubeconfig path",
			Destination: &cliCfg.kubeconfig,
		},
		&cli.StringFlag{
			Name:        "k8s-apiserver",
			Usage:       "URL of the Kubernetes API server (not required if --kubeconfig is given)",
			Destination: &cliCfg.apiServer,
		},
		&cli.StringFlag{
			Name:        "lease-namespace",
			Usage:       "namespace in which the leader election lease object will be created (pod namespace by default)",
			Destination: &cliCfg.leaseNamespace,
		},
		&cli.IntFlag{
			Name:        "loglevel",
			Usage:       "log level. Note: info, warn, fatal, error are always printed no matter the log level. Use 5 for debug (default: 4)",
			Destination: &cliCfg.logLevel,
			Value:       4,
		},
		&cli.BoolFlag{
			Name:        "disable-webhook",
			Usage:       "If set webhook will not be started, cannot be used with disable-approver",
			Destination: &cliCfg.disableWebhook,
			Value:       false,
		},
		&cli.BoolFlag{
			Name:        "disable-approver",
			Usage:       "If set CSR approver will not be started, cannot be used with disable-webhook",
			Destination: &cliCfg.disableApprover,
			Value:       false,
		},
		&cli.StringFlag{
			Name:        "webhook-cert-dir",
			Usage:       "directory that contains the server key and certificate",
			Destination: &cliCfg.certDir,
		},
		&cli.StringFlag{
			Name:        "webhook-host",
			Usage:       "the address that the webhook server will listen on",
			Value:       "localhost",
			Destination: &cliCfg.host,
		},
		&cli.IntFlag{
			Name:        "webhook-port",
			Usage:       "port number that the webhook server will serve",
			Value:       webhook.DefaultPort,
			Destination: &cliCfg.port,
		},
		&cli.StringFlag{
			Name:        "metrics-address",
			Usage:       "address that the metrics server will serve. (Default: \"0\", which means disabled)",
			Value:       "0",
			Destination: &cliCfg.metricsAddress,
		},
		&cli.BoolFlag{
			Name:        "enable-hybrid-overlay",
			Usage:       "Configure to enable hybrid overlay checks",
			Destination: &cliCfg.enableHybridOverlay,
			Value:       false,
		},
		&cli.BoolFlag{
			Name: "disable-kubevirt-live-migration",
			Usage: "Disable KubeVirt live migration: pod network addresses written by a node " +
				"must belong to that node also for pods that allow live migration",
			Destination: &ovnconfig.OVNKubernetesFeature.DisableKubevirtLiveMigration,
			Value:       false,
		},
		&cli.BoolFlag{
			Name:        "enable-multi-network",
			Usage:       "Configure to validate pod network annotations of user defined networks, requires the NetworkAttachmentDefinition CRD",
			Destination: &cliCfg.enableMultiNetwork,
			Value:       false,
		},
		&cli.StringSliceFlag{
			Name:        "extra-allowed-user",
			Usage:       "Configure extra user that is allowed to modify annotations protected by the webhook, can be used multiple times",
			Destination: &cliCfg.extraAllowedUsers,
		},
		&cli.DurationFlag{
			Name:        "wait-for-kubernetes-api",
			Usage:       "Configure the duration to wait for the local kubernetes API to terminate before exiting. (Default: \"0\", which means no wait)",
			Destination: &cliCfg.waitForKAPIDuration,
			Value:       0,
		},
		&cli.IntFlag{
			Name:        "local-kubernetes-api-port",
			Usage:       "Configure the port number that will be used determine if the local kubernetes API terminated",
			Value:       6443,
			Destination: &cliCfg.localKAPIPort,
		},
		&cli.StringFlag{
			Name:        "csr-acceptance-conditions",
			Usage:       "Configure additional certificate acceptance conditions",
			Destination: &cliCfg.csrAcceptanceConditionFile,
		},
		&cli.StringFlag{
			Name:        "pod-admission-conditions",
			Usage:       "Configure additional pod validate admission conditions",
			Destination: &cliCfg.podAdmissionConditionFile,
		},
		&cli.StringFlag{
			Name:        "tls-min-version",
			Usage:       "Minimum TLS version supported by the webhook server",
			Destination: &cliCfg.minTLSVersion,
		},
		&cli.StringSliceFlag{
			Name:        "tls-cipher-suites",
			Usage:       "Comma-separated list of cipher suites for the webhook server",
			Destination: &cliCfg.tlsCipherSuites,
		},
		&cli.IntSliceFlag{
			Name: "tls-curve-preferences",
			Usage: "Comma-separated list of numeric Go crypto/tls CurveID values, as the allowed key exchange mechanisms " +
				"for the server. The supported values depend on the Go version used. " +
				"See https://pkg.go.dev/crypto/tls#CurveID for values supported for each Go version. " +
				"The order of the list is ignored, and key exchange mechanisms are chosen " +
				"by Go from this list using an internal preference order. " +
				"If omitted, the default Go key-exchange mechanisms will be used.",
			Destination: &cliCfg.tlsCurvePreferences,
		},
	}
	ctx := context.Background()

	// trap SIGHUP, SIGINT, SIGTERM, SIGQUIT and
	// cancel the context
	ctx, cancel := context.WithCancel(ctx)
	exitCh := make(chan os.Signal, 1)
	signal.Notify(exitCh,
		syscall.SIGHUP,
		syscall.SIGINT,
		syscall.SIGTERM,
		syscall.SIGQUIT)
	defer func() {
		signal.Stop(exitCh)
		cancel()
	}()
	go func() {
		select {
		case s := <-exitCh:
			klog.Infof("Received signal %s....", s)
			if cliCfg.waitForKAPIDuration != 0 {
				if err := waitForKAPIToStop(cliCfg.waitForKAPIDuration); err != nil {
					klog.Errorf("Failed waiting for kubernetes-apiserver to stop: %v", err)
				}
			}
			cancel()
		case <-ctx.Done():
		}
	}()
	if err := c.RunContext(ctx, os.Args); err != nil {
		klog.Exit(err)
	}
}

func runWebhook(ctx context.Context, restCfg *rest.Config) error {
	applyTLSOptions, err := tls.NewApplyConfigOptions(cliCfg.minTLSVersion, cliCfg.tlsCipherSuites.Value(),
		cliCfg.tlsCurvePreferences.Value())
	if err != nil {
		return err
	}

	return identitywebhook.Run(ctx, restCfg, identitywebhook.Config{
		EnableHybridOverlay:     cliCfg.enableHybridOverlay,
		EnableMultiNetwork:      cliCfg.enableMultiNetwork,
		ExtraAllowedUsers:       cliCfg.extraAllowedUsers.Value(),
		CSRAcceptanceConditions: cliCfg.csrAcceptanceConditions,
		PodAdmissionConditions:  cliCfg.podAdmissionConditions,
		CertDir:                 cliCfg.certDir,
		Host:                    cliCfg.host,
		Port:                    cliCfg.port,
		ApplyTLSOptions:         applyTLSOptions,
	})
}

func runCSRApproverManager(ctx context.Context, leaderID string, restCfg *rest.Config) error {
	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Metrics: server.Options{
			BindAddress: cliCfg.metricsAddress,
		},
		LeaderElectionNamespace:       cliCfg.leaseNamespace,
		LeaderElectionID:              leaderID,
		LeaderElection:                true,
		LeaseDuration:                 utilpointer.To(time.Minute),
		RenewDeadline:                 utilpointer.To(time.Second * 30),
		RetryPeriod:                   utilpointer.To(time.Second * 20),
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		return err
	}

	err = ctrl.
		NewControllerManagedBy(mgr).
		For(&certificatesv1.CertificateSigningRequest{}, builder.WithPredicates(csrapprover.Predicate)).
		WithOptions(controller.Options{
			// Explicitly enable leader election for CSR approver
			NeedLeaderElection: utilpointer.To(true),
			RecoverPanic:       utilpointer.To(true),
		}).
		Complete(csrapprover.NewController(
			mgr.GetClient(),
			cliCfg.csrAcceptanceConditions,
			csrapprover.Usages,
			csrapprover.MaxDuration,
			mgr.GetEventRecorder(csrapprover.ControllerName),
		))
	if err != nil {
		klog.Errorf("Failed to create %s: %v", csrapprover.ControllerName, err)
		os.Exit(1)
	}

	klog.Info("Starting certificate signing request approver")
	return mgr.Start(ctx)
}
