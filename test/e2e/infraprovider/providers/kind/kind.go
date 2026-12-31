// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package kind

import (
	"os"
	"os/exec"
	"strings"
	"time"

	deploymentconfigapi "github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig/api"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/api"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/engine/container"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/engine/runner"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/providers/base"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/kubernetes/test/e2e/framework"
)

// Option replaces one of the parts Kind builds by default.
type Option func(*base.Provider)

// WithNodeAccess replaces how the provider runs commands on Nodes and looks up
// their network interfaces.
func WithNodeAccess(nodeAccess base.NodeAccess) Option {
	return func(p *base.Provider) { p.NodeAccess = nodeAccess }
}

// WithNodeInfrastructure replaces how the provider loads images, stops and
// starts Nodes, and finds underlay networks.
func WithNodeInfrastructure(nodeInfrastructure base.NodeInfrastructure) Option {
	return func(p *base.Provider) { p.NodeInfrastructure = nodeInfrastructure }
}

// WithExternalWorkloads replaces where the provider runs external containers.
func WithExternalWorkloads(externalWorkloads base.ExternalWorkloads) Option {
	return func(p *base.Provider) { p.ExternalWorkloads = externalWorkloads }
}

func New(opts ...Option) api.Provider {
	if !infraprovider.IsKind() {
		panic("Cluster provider must be KinD type")
	}
	ce := getContainerRuntime()
	cmdRunner := runner.NewDirectRunner()
	// Kind Nodes and external containers share one engine, so they can be on
	// the same container networks.
	engine := container.NewEngine(ce.String(), cmdRunner)
	p := base.New("kind", nodeAccess{engine: engine}, nodeInfrastructure{engine: engine}, container.NewExternalWorkloads(engine, "kind"))
	for _, opt := range opts {
		opt(p)
	}
	return p
}

type nodeAccess struct {
	engine *container.Engine
}

func (n nodeAccess) GetK8NodeNetworkInterface(container string, network api.Network) (api.NetworkInterface, error) {
	return n.engine.GetNetworkInterface(container, network.Name())
}

func (n nodeAccess) ExecK8NodeCommand(nodeName string, cmd []string) (string, error) {
	return n.engine.ExecContainerCommand(nodeName, cmd)
}

type nodeInfrastructure struct {
	engine *container.Engine
}

func (n nodeInfrastructure) UnderlayNetwork(name string) (api.Network, error) {
	return n.engine.GetNetwork(name)
}

func (nodeInfrastructure) PreloadImages(imgs []deploymentconfigapi.ImageConfig) {
	clusterName := kindClusterName()
	if clusterName == "" {
		framework.Logf("Warning: could not determine KIND cluster name, skipping image preload")
		return
	}
	pullBackoff := wait.Backoff{Duration: 5 * time.Second, Factor: 2, Steps: 5}
	for _, img := range imgs {
		framework.Logf("Preloading image %s into KIND cluster %s", img.PullSpec, clusterName)
		var out []byte
		err := wait.ExponentialBackoff(pullBackoff, func() (bool, error) {
			var pullErr error
			out, pullErr = exec.Command(engine.String(), "pull", img.PullSpec).CombinedOutput()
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
		if engine == podman {
			os.Remove("/tmp/image.tar")
			out, err = exec.Command(engine.String(), "save", "-o", "/tmp/image.tar", img.PullSpec).CombinedOutput()
			if err != nil {
				framework.Logf("Warning: failed to save image %s: %v (%s)", img.PullSpec, err, out)
				continue
			}
			out, err = exec.Command("kind", "load", "image-archive", "/tmp/image.tar", "--name", clusterName).CombinedOutput()
		} else {
			out, err = exec.Command("kind", "load", "docker-image", img.PullSpec, "--name", clusterName).CombinedOutput()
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

func (n nodeInfrastructure) ShutdownNode(nodeName string) error {
	return n.engine.StopContainer(nodeName)
}

func (n nodeInfrastructure) StartNode(nodeName string) error {
	return n.engine.StartContainer(nodeName)
}
