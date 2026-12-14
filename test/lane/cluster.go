// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// clusterName is the only kind cluster the tool manages. The kind setup would
// otherwise act on, and may delete, whichever cluster KIND_CLUSTER_NAME names.
const clusterName = "ovn"

const deleteHint = "delete it with 'kind delete cluster --name " + clusterName + "' and run again"

// provisioning marks a cluster whose setup has not finished.
const provisioning = "provisioning:"

// ensureCluster creates the kind cluster of a lane, or reuses one that was
// created for the same lane. The jobs of a lane share its cluster settings.
func (r *runner) ensureCluster(ctx context.Context) error {
	if err := r.checkTools(); err != nil {
		return err
	}
	artifacts := filepath.Join(r.root, "test", "_artifacts")
	laneMarker := filepath.Join(artifacts, "kind-ovn-profile")
	imageMarker := filepath.Join(artifacts, "kind-ovn-image")
	kubeconfig := filepath.Join(artifacts, "kind-ovn.kubeconfig")
	if err := os.MkdirAll(artifacts, 0o755); err != nil {
		return err
	}
	clusters, err := exec.CommandContext(ctx, "kind", "get", "clusters").Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			err = fmt.Errorf("%w\n%s", err, exit.Stderr)
		}
		return fmt.Errorf("kind get clusters: %w", err)
	}

	env := r.env(r.lane, r.job)
	image := env["OVN_IMAGE"]
	// CI loads a prebuilt image. Without it, the kind setup builds one.
	runtime := cmp.Or(os.Getenv("OCI_BIN"), os.Getenv("KIND_EXPERIMENTAL_PROVIDER"), "docker")
	if exec.CommandContext(ctx, runtime, "image", "inspect", image).Run() != nil {
		image = "local"
	}
	if slices.Contains(strings.Fields(string(clusters)), clusterName) {
		marker, err := readMarker(laneMarker)
		if err != nil {
			return err
		}
		node, err := nodeID(ctx, runtime)
		if err != nil {
			return err
		}
		createdFor, createdNode, _ := strings.Cut(marker, " ")
		// A cluster that was deleted and created again some other way has the
		// same name, but not the same node.
		replaced := !strings.HasPrefix(marker, provisioning) && createdNode != node
		if replaced {
			createdFor = ""
		}
		if err := reusable(createdFor, r.lane.name); err != nil {
			return err
		}
		if createdFor == "" {
			fmt.Fprintf(r.out, "=== Using the existing cluster %s, which this tool did not create: its settings may not match %s ===\n", clusterName, r.lane.name)
		}
		// The cluster keeps the image it was created with, whatever images the
		// host has now.
		created, err := readMarker(imageMarker)
		if err != nil {
			return err
		}
		if replaced {
			created = ""
		}
		image = cmp.Or(created, deployedImage(image, env))
	} else {
		if image == "local" {
			fmt.Fprintf(r.out, "=== No image %s, building one from source ===\n", env["OVN_IMAGE"])
		}
		// Marked before the setup, so that one that fails is not reused.
		if err := os.WriteFile(laneMarker, []byte(provisioning+r.lane.name), 0o644); err != nil {
			return err
		}
		env["OVN_IMAGE"] = image
		// The setup deletes the file KUBECONFIG names, which may be the caller's.
		env["KUBECONFIG"] = kubeconfig
		if err := r.foreground(ctx, "make -C test install-kind", env); err != nil {
			return err
		}
		image = deployedImage(image, env)
		if err := os.WriteFile(imageMarker, []byte(image), 0o644); err != nil {
			return err
		}
		node, err := nodeID(ctx, runtime)
		if err != nil {
			return err
		}
		if err := os.WriteFile(laneMarker, []byte(r.lane.name+" "+node), 0o644); err != nil {
			return err
		}
	}

	// Test this cluster, whatever the context of KUBECONFIG is.
	if out, err := exec.CommandContext(ctx, "kind", "export", "kubeconfig", "--name", clusterName, "--kubeconfig", kubeconfig).CombinedOutput(); err != nil {
		return fmt.Errorf("kind export kubeconfig: %w\n%s", err, out)
	}
	r.extraEnv = map[string]string{"KUBECONFIG": kubeconfig, "OVN_IMAGE": image}
	return nil
}

// checkTools fails early when a tool is missing. The lane tool does not install
// any, since that replaces files in /usr/local/bin.
func (r *runner) checkTools() error {
	tools := []string{"helm", "kind", "kubectl"}
	for _, ref := range r.job.Suites {
		s, _, _ := r.suite(ref)
		tools = append(tools, s.Tools...)
	}
	slices.Sort(tools)
	var missing []string
	for _, tool := range slices.Compact(tools) {
		if _, err := exec.LookPath(tool); err != nil {
			missing = append(missing, tool)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing %s: install them with 'make -C test install-tools'", strings.Join(missing, ", "))
	}
	return nil
}

// reusable says whether a cluster created for one lane can run another.
func reusable(createdFor, lane string) error {
	if other, ok := strings.CutPrefix(createdFor, provisioning); ok {
		return fmt.Errorf("the setup of cluster %s for %s did not finish: %s", clusterName, other, deleteHint)
	}
	if createdFor != "" && createdFor != lane {
		return fmt.Errorf("cluster %s was created for lane %s, not %s: %s", clusterName, createdFor, lane, deleteHint)
	}
	return nil
}

// deployedImage is the name under which the kind setup deploys an image
// (build_ovn_image in contrib/kind-common.sh). Specs that create pods from the
// image need that name.
func deployedImage(image string, env map[string]string) string {
	registry := env["KIND_LOCAL_REGISTRY"] == "true"
	switch {
	case image == "local" && registry:
		return "localhost:5000/ovn-daemonset-" + env["OVN_IMAGE_FAMILY"] + ":latest"
	case image == "local":
		return "localhost/ovn-daemonset-" + env["OVN_IMAGE_FAMILY"] + ":dev"
	case registry && !strings.Contains(image, "/"):
		return "localhost:5000/" + image
	}
	return image
}

// nodeID identifies the cluster by the container of its control plane.
func nodeID(ctx context.Context, runtime string) (string, error) {
	id, err := exec.CommandContext(ctx, runtime, "inspect", "--format", "{{.Id}}", clusterName+"-control-plane").Output()
	if err != nil {
		return "", fmt.Errorf("finding the node of cluster %s: %w", clusterName, err)
	}
	return strings.TrimSpace(string(id)), nil
}

func readMarker(file string) (string, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(data)), err
}
