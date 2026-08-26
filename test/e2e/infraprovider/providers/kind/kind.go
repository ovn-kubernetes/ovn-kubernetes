// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package kind

import (
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	deploymentconfigapi "github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig/api"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/api"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/engine/container"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/engine/runner"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/engine/testcontext"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/providers/base"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/kubernetes/test/e2e/framework"
)

// Options configures the provider. The zero value drives the local container
// runtime, which is the plain KinD setup.
type Options struct {
	// Runtime is the container runtime holding the cluster's node containers,
	// "docker" or "podman". Empty falls back to CONTAINER_RUNTIME, then docker.
	Runtime string
	// Runner executes the runtime's commands. A nil Runner runs them on this
	// machine; a remote Runner (see runner.NewSSHRunnerFromConfig) drives a
	// cluster whose node containers live on another host. Either way the
	// kubeconfig is local, because the test binary talks to the API server
	// directly.
	Runner api.Runner
}

type kind struct {
	base.Provider
	engine  *container.Engine
	runtime containerRuntime
	runner  api.Runner
}

// Kind CI runs the node shutdown/startup spec only while kind implements this.
var _ api.NodeInfrastructure = &kind{}

// New returns a provider driving opts.Runtime through opts.Runner. Everything
// that reaches the node containers goes through that runner, so the same
// provider serves a local KinD cluster and one whose runtime is reached over
// SSH.
func New(opts Options) (api.Provider, error) {
	if !infraprovider.IsKind() {
		return nil, fmt.Errorf("cluster provider must be KinD type")
	}
	ce, err := parseContainerRuntime(opts.Runtime)
	if err != nil {
		return nil, err
	}
	cmdRunner := opts.Runner
	if cmdRunner == nil {
		cmdRunner = runner.NewDirectRunner()
	}
	engine := container.NewEngine(ce.String(), cmdRunner)
	return &kind{
		Provider: base.Provider{ExternalContainerProvider: engine},
		engine:   engine,
		runtime:  ce,
		runner:   cmdRunner,
	}, nil
}

func (k *kind) Name() string {
	return "kind"
}

// Close releases whatever the runner holds open between commands. It is
// deliberately not a method on api.Provider: that interface has out-of-tree
// implementations, and a method added to it breaks every one of them. TestMain
// discovers this one by type assertion instead, so a provider -- or a runner --
// without a Close is simply left alone.
func (k *kind) Close() error {
	if closer, ok := k.runner.(interface{ Close() error }); ok {
		return closer.Close()
	}
	return nil
}

func (k *kind) PrimaryNetwork() (api.Network, error) {
	return k.GetNetwork("kind")
}

func (k *kind) GetK8NodeNetworkInterface(container string, network api.Network) (api.NetworkInterface, error) {
	return k.engine.GetNetworkInterface(container, network.Name())
}

func (k *kind) ExecK8NodeCommand(nodeName string, cmd []string) (string, error) {
	return k.engine.ExecContainerCommand(nodeName, cmd)
}

// imageArchivePath is where podman image archives are staged before `kind load`
// picks them up. It lives on the runtime host, so the runner both writes and
// reads it.
const imageArchivePath = "/tmp/image.tar"

// kindProviderEnv pins `kind load` to the runtime the rest of the preload used.
// Left to itself kind picks docker when it finds both, so on a host running
// docker and podman it would otherwise look for the cluster in the wrong
// runtime, or find a same-named one there. Passing it explicitly also covers
// the remote case: the SSH runner does not carry this process's environment to
// the other host.
func kindProviderEnv(runtime containerRuntime) string {
	return "KIND_EXPERIMENTAL_PROVIDER=" + runtime.String()
}

// PreloadImages pulls imgs with the container runtime and loads them into the
// cluster's node image stores. Every step runs through the runner, so with a
// remote runner the runtime, the image archive and the `kind` binary are all on
// the runtime host. The cluster name comes from the local kubeconfig, which
// names the same cluster either way.
func (k *kind) PreloadImages(imgs []deploymentconfigapi.ImageConfig) {
	clusterName := kindClusterName()
	if clusterName == "" {
		framework.Logf("Warning: could not determine KIND cluster name, skipping image preload")
		return
	}
	k.preloadImages(clusterName, imgs)
}

// preloadImages carries out the preload for an already resolved cluster name.
func (k *kind) preloadImages(clusterName string, imgs []deploymentconfigapi.ImageConfig) {
	pullBackoff := wait.Backoff{Duration: 5 * time.Second, Factor: 2, Steps: 5}
	for _, img := range imgs {
		framework.Logf("Preloading image %s into KIND cluster %s", img.PullSpec, clusterName)
		var out string
		err := wait.ExponentialBackoff(pullBackoff, func() (bool, error) {
			var pullErr error
			out, pullErr = k.runner.Run(k.runtime.String(), "pull", img.PullSpec)
			if pullErr != nil {
				framework.Logf("Retrying pull for image %s: %v (%s)", img.PullSpec, pullErr, out)
				return false, nil
			}
			return true, nil
		})
		if err != nil {
			framework.Logf("Warning: failed to pull image %s after retries: %v (%s)", img.PullSpec, err, out)
			continue
		}
		if k.runtime == podman {
			if rmOut, rmErr := k.runner.Run("rm", "-f", imageArchivePath); rmErr != nil {
				framework.Logf("Warning: failed to remove stale %s: %v (%s)", imageArchivePath, rmErr, rmOut)
			}
			out, err = k.runner.Run(k.runtime.String(), "save", "-o", imageArchivePath, img.PullSpec)
			if err != nil {
				framework.Logf("Warning: failed to save image %s: %v (%s)", img.PullSpec, err, out)
				continue
			}
			out, err = k.runner.Run("env", kindProviderEnv(k.runtime), "kind", "load", "image-archive", imageArchivePath, "--name", clusterName)
		} else {
			out, err = k.runner.Run("env", kindProviderEnv(k.runtime), "kind", "load", "docker-image", img.PullSpec, "--name", clusterName)
		}
		if err != nil {
			framework.Logf("Warning: failed to load image %s into KIND cluster %s: %v (%s)", img.PullSpec, clusterName, err, out)
			continue
		}
		framework.Logf("Preloaded image %s into KIND cluster %s", img.PullSpec, clusterName)
	}
}

func kindClusterName() string {
	currentCtx, err := exec.Command("kubectl", "config", "current-context").CombinedOutput()
	if err != nil {
		return ""
	}
	ctx := strings.TrimSpace(string(currentCtx))
	// KIND contexts are named "kind-<cluster-name>"
	if strings.HasPrefix(ctx, "kind-") {
		return strings.TrimPrefix(ctx, "kind-")
	}
	return ""
}

func (k *kind) ShutdownNode(nodeName string) error {
	return k.engine.StopContainer(nodeName)
}

func (k *kind) StartNode(nodeName string) error {
	return k.engine.StartContainer(nodeName)
}

func (k *kind) NewTestContext() api.Context {
	context := &testcontext.TestContext{}
	ginkgo.DeferCleanup(context.CleanUp)
	return &base.Context{
		TestContext:                      context,
		ExternalContainerContextProvider: k.engine.WithTestContext(context),
		Provider:                         k,
	}
}
