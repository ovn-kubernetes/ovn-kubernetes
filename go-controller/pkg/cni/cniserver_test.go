// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build linux
// +build linux

package cni

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	corev1listers "k8s.io/client-go/listers/core/v1"
	utiltesting "k8s.io/client-go/util/testing"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	ovntypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func clientDoCNI(t *testing.T, client *http.Client, req *Request) ([]byte, int) {
	t.Helper()
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("failed to marshal CNI request %v: %v", req, err)
	}

	url := "http://dummy/"
	resp, err := client.Post(url, "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("failed to send CNI request: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read CNI request response body: %v", err)
	}
	return body, resp.StatusCode
}

var expectedResult *current.Result

func makeCNIArgs(namespace, name string) string {
	return fmt.Sprintf("K8S_POD_NAMESPACE=%s;K8S_POD_NAME=%s", namespace, name)
}

type notifyingPodLister struct {
	corev1listers.PodLister
	onGet func()
}

func (l notifyingPodLister) Pods(namespace string) corev1listers.PodNamespaceLister {
	return notifyingPodNamespaceLister{
		PodNamespaceLister: l.PodLister.Pods(namespace),
		onGet:              l.onGet,
	}
}

type notifyingPodNamespaceLister struct {
	corev1listers.PodNamespaceLister
	onGet func()
}

func (l notifyingPodNamespaceLister) Get(name string) (*corev1.Pod, error) {
	l.onGet()
	return l.PodNamespaceLister.Get(name)
}

const (
	sandboxID    string = "adsfadsfasfdasdfasf"
	namespace    string = "awesome-namespace"
	name         string = "awesome-name"
	cniConfig    string = "{\"cniVersion\": \"1.0.0\",\"name\": \"ovnkube\",\"type\": \"ovn-k8s-cni-overlay\"}"
	cniConfig_40 string = "{\"cniVersion\": \"1.0.0\",\"name\": \"ovnkube\",\"type\": \"ovn-k8s-cni-overlay\"}"
	nodeName     string = "mynode"
)

func TestCNIServer(t *testing.T) {
	tmpDir, err := utiltesting.MkTmpdir("cniserver")
	if err != nil {
		t.Fatalf("failed to create temp directory: %v", err)
	}
	defer os.RemoveAll(tmpDir)
	socketPath := filepath.Join(tmpDir, serverSocketName)
	// Pre-create the pod with the OVN pod-networks annotation so
	// GetPodWithAnnotations resolves immediately during cmdAdd. The IP in the
	// annotation flows through getCNIResult into the response we'll verify.
	podObj := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       k8stypes.UID("test-pod-uid"),
			Annotations: map[string]string{
				"k8s.ovn.org/pod-networks": `{"default":{"ip_address":"10.0.0.2/24","mac_address":"0a:58:0a:00:00:02"}}`,
			},
		},
		Spec: corev1.PodSpec{NodeName: nodeName},
	}
	fakeClient := fake.NewSimpleClientset()
	err = config.PrepareTestConfig()
	if err != nil {
		t.Fatalf("failed to prepare test config: %v", err)
	}

	// Stub out the host-side interface ops so getCNIResult can run without
	// touching real netns/OVS. Restore at end.
	origInterfaceOps := podRequestInterfaceOps
	podRequestInterfaceOps = &podRequestInterfaceOpsStub{}
	defer func() { podRequestInterfaceOps = origInterfaceOps }()

	fakeClientset := &util.OVNNodeClientset{
		KubeClient: fakeClient,
	}
	wf, err := factory.NewNodeWatchFactory(fakeClientset, nodeName)
	if err != nil {
		t.Fatalf("failed to create watch factory: %v", err)
	}
	t.Cleanup(wf.Shutdown)
	if err := wf.Start(); err != nil {
		t.Fatalf("failed to start watch factory: %v", err)
	}

	ovsClient, ovsCleanup, err := newOVSClientWithExternalIDs(map[string]string{})
	if err != nil {
		t.Fatalf("failed to call newOVSClientWithExternalIDs: %v", err)
	}
	t.Cleanup(ovsCleanup.Cleanup)
	s, err := NewCNIServer(wf, fakeClient, networkmanager.Default().Interface(), ovsClient, nil)
	if err != nil {
		t.Fatalf("error creating CNI server: %v", err)
	}
	// override request handler
	if err := s.Start(tmpDir); err != nil {
		t.Fatalf("error starting CNI server: %v", err)
	}

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socketPath)
			},
		},
	}

	// A disconnected CNI shim must cancel server-side processing rather than
	// leave it running until the two-minute operation timeout.
	canceledAdd := &Request{
		Env: map[string]string{
			"CNI_COMMAND":     string(CNIAdd),
			"CNI_CONTAINERID": sandboxID,
			"CNI_NETNS":       "/path/to/something",
			"CNI_ARGS":        makeCNIArgs(namespace, name+"-canceled"),
		},
		Config: []byte(cniConfig),
	}
	canceledAddBody, err := json.Marshal(canceledAdd)
	if err != nil {
		t.Fatalf("failed to marshal canceled CNI ADD request: %v", err)
	}
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	httpRequest, err := http.NewRequestWithContext(
		requestCtx, http.MethodPost, "http://dummy/", bytes.NewReader(canceledAddBody))
	if err != nil {
		t.Fatalf("failed to create canceled CNI ADD request: %v", err)
	}
	cancelRequest()
	requestDone := make(chan error, 1)
	go func() {
		_, requestErr := s.handleCNIRequest(httpRequest)
		requestDone <- requestErr
	}()
	select {
	case requestErr := <-requestDone:
		if requestErr == nil || !strings.Contains(requestErr.Error(), "canceled while waiting for annotations") {
			t.Fatalf("expected request cancellation error, got %v", requestErr)
		}
	case <-time.After(time.Second):
		t.Fatal("CNI server did not stop after its request context was canceled")
	}

	// Build the expected Result that getCNIResult would return for the pod
	// annotation above + the podRequestInterfaceOps.
	expectedIP, expectedNet, _ := net.ParseCIDR("10.0.0.2/24")
	expectedResult = &current.Result{
		Interfaces: []*current.Interface{
			{Name: "host_eth0"},
			{Name: "eth0", Sandbox: "/var/run/netns/" + namespace + "_" + name},
		},
		IPs: []*current.IPConfig{{
			Interface: current.Int(1),
			Address:   net.IPNet{IP: expectedIP, Mask: expectedNet.Mask},
		}},
	}

	// Start ADD before the Pod is available. Once ADD has read the local cache,
	// create the annotated Pod and let the fake watch deliver it to the informer.
	// This exercises the cache-only polling path used when Pod creation and CNI
	// ADD race on a real node.
	fakeClient.ClearActions()
	podCacheRead := make(chan struct{})
	var podCacheReadOnce sync.Once
	s.clientSet.podLister = notifyingPodLister{
		PodLister: s.clientSet.podLister,
		onGet: func() {
			podCacheReadOnce.Do(func() { close(podCacheRead) })
		},
	}
	podCreated := make(chan error, 1)
	go func() {
		var cacheReadErr error
		select {
		case <-podCacheRead:
		case <-time.After(time.Second):
			cacheReadErr = fmt.Errorf("CNI ADD did not read the Pod informer cache")
		}
		_, createErr := fakeClient.CoreV1().Pods(namespace).Create(
			context.Background(), podObj, metav1.CreateOptions{})
		if cacheReadErr != nil {
			podCreated <- cacheReadErr
			return
		}
		podCreated <- createErr
	}()

	delayedAdd := &Request{
		Env: map[string]string{
			"CNI_COMMAND":     string(CNIAdd),
			"CNI_CONTAINERID": sandboxID,
			"CNI_NETNS":       "/path/to/something",
			"CNI_ARGS":        makeCNIArgs(namespace, name),
		},
		Config: []byte(cniConfig),
	}
	body, code := clientDoCNI(t, client, delayedAdd)
	if err := <-podCreated; err != nil {
		t.Fatalf("failed to make Pod visible to the informer: %v", err)
	}
	if code != http.StatusOK {
		t.Fatalf("expected delayed ADD status %v but got %v: %s",
			http.StatusOK, code, string(body))
	}
	response := &Response{}
	if err := json.Unmarshal(body, response); err != nil {
		t.Fatalf("failed to unmarshal delayed ADD response %q: %v", body, err)
	}
	if !reflect.DeepEqual(response.Result, expectedResult) {
		t.Fatalf("expected delayed ADD result %v but got %v",
			expectedResult, response.Result)
	}
	for _, action := range fakeClient.Actions() {
		if action.GetVerb() == "get" && action.GetResource().Resource == "pods" {
			t.Fatalf("CNI ADD unexpectedly issued a Pod GET: %#v", action)
		}
	}

	type testcase struct {
		name        string
		request     *Request
		result      *current.Result
		errorPrefix string
	}

	testcases := []testcase{
		// Normal ADD request
		{
			name: "ADD",
			request: &Request{
				Env: map[string]string{
					"CNI_COMMAND":     string(CNIAdd),
					"CNI_CONTAINERID": sandboxID,
					"CNI_NETNS":       "/path/to/something",
					"CNI_ARGS":        makeCNIArgs(namespace, name),
				},
				Config: []byte(cniConfig),
			},
			result: expectedResult,
		},
		// Normal ADD request with DeviceInfo
		{
			name: "ADD_WITH_DEVICEINFO",
			request: &Request{
				Env: map[string]string{
					"CNI_COMMAND":     string(CNIAdd),
					"CNI_CONTAINERID": sandboxID,
					"CNI_NETNS":       "/path/to/something",
					"CNI_ARGS":        makeCNIArgs(namespace, name),
				},
				Config: []byte(cniConfig),
				DeviceInfo: nadapi.DeviceInfo{
					Type:    "vdpa",
					Version: "1.1.0",
					Vdpa: &nadapi.VdpaDevice{
						ParentDevice: "vdpa:0000:65:00.3",
						Driver:       "vhost",
						Path:         "/dev/vhost-vdpa-1",
						PciAddress:   "0000:65:00.3"},
				},
			},
			result: expectedResult,
		},
		// Normal DEL request
		{
			name: "DEL",
			request: &Request{
				Env: map[string]string{
					"CNI_COMMAND":     string(CNIDel),
					"CNI_CONTAINERID": sandboxID,
					"CNI_NETNS":       "/path/to/something",
					"CNI_ARGS":        makeCNIArgs(namespace, name),
				},
				Config: []byte(cniConfig),
			},
			result: nil,
		},
		{
			name: "DEL_WITHOUT_NETNS",
			request: &Request{
				Env: map[string]string{
					"CNI_COMMAND":     string(CNIDel),
					"CNI_CONTAINERID": sandboxID,
					"CNI_ARGS":        makeCNIArgs(namespace, name),
				},
				Config: []byte(cniConfig),
			},
		},
		// Normal UPDATE request
		{
			name: "UPDATE",
			request: &Request{
				Env: map[string]string{
					"CNI_COMMAND":     string(CNIUpdate),
					"CNI_CONTAINERID": sandboxID,
					"CNI_NETNS":       "/path/to/something",
					"CNI_ARGS":        makeCNIArgs(namespace, name),
				},
				Config: []byte(cniConfig),
			},
			result: nil,
		},
		// Normal CHECK request
		{
			name: "CHECK",
			request: &Request{
				Env: map[string]string{
					"CNI_COMMAND":     string(CNICheck),
					"CNI_CONTAINERID": sandboxID,
					"CNI_NETNS":       "/path/to/something",
					"CNI_ARGS":        makeCNIArgs(namespace, name),
				},
				Config: []byte(cniConfig_40),
			},
			result: nil,
		},
		// STATUS request
		{
			name: "STATUS",
			request: &Request{
				Env: map[string]string{
					"CNI_COMMAND": string(CNIStatus),
				},
				Config: []byte(cniConfig),
			},
			result: nil,
		},
		// Missing CNI_ARGS
		{
			name: "ARGS1",
			request: &Request{
				Env: map[string]string{
					"CNI_COMMAND":     string(CNIAdd),
					"CNI_CONTAINERID": sandboxID,
					"CNI_NETNS":       "/path/to/something",
				},
				Config: []byte(cniConfig),
			},
			result:      nil,
			errorPrefix: "missing CNI_ARGS",
		},
		// Missing CNI_NETNS
		{
			name: "ARGS2",
			request: &Request{
				Env: map[string]string{
					"CNI_COMMAND":     string(CNIAdd),
					"CNI_CONTAINERID": sandboxID,
					"CNI_ARGS":        makeCNIArgs(namespace, name),
				},
				Config: []byte(cniConfig),
			},
			result:      nil,
			errorPrefix: "missing CNI_NETNS",
		},
		// Missing CNI_COMMAND
		{
			name: "ARGS3",
			request: &Request{
				Env: map[string]string{
					"CNI_CONTAINERID": sandboxID,
					"CNI_NETNS":       "/path/to/something",
					"CNI_ARGS":        makeCNIArgs(namespace, name),
				},
				Config: []byte(cniConfig),
			},
			result:      nil,
			errorPrefix: "unexpected or missing CNI_COMMAND",
		},
	}

	for _, tc := range testcases {
		body, code := clientDoCNI(t, client, tc.request)
		if tc.errorPrefix == "" {
			if code != http.StatusOK {
				t.Fatalf("[%s] expected status %v but got %v", tc.name, http.StatusOK, code)
			}
			if tc.result != nil {
				resp := &Response{}
				if err := json.Unmarshal(body, resp); err != nil {
					t.Fatalf("[%s] failed to unmarshal response '%s': %v", tc.name, string(body), err)
				}
				if !reflect.DeepEqual(resp.Result, tc.result) {
					t.Fatalf("[%s] expected result %v but got %v", tc.name, tc.result, resp.Result)
				}
			}
		} else {
			if code != http.StatusBadRequest {
				t.Fatalf("[%s] expected status %v but got %v", tc.name, http.StatusBadRequest, code)
			}
			if !strings.HasPrefix(string(body), tc.errorPrefix) {
				t.Fatalf("[%s] unexpected error message '%v'", tc.name, string(body))
			}
		}
	}
}

func TestCNIServerStatusNotReady(t *testing.T) {
	tmpDir, err := utiltesting.MkTmpdir("cniserver-status")
	if err != nil {
		t.Fatalf("failed to create temp directory: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	socketPath := filepath.Join(tmpDir, serverSocketName)
	fakeClient := fake.NewSimpleClientset()
	err = config.PrepareTestConfig()
	if err != nil {
		t.Fatalf("failed to prepare test config: %v", err)
	}
	fakeClientset := &util.OVNNodeClientset{
		KubeClient: fakeClient,
	}
	wf, err := factory.NewNodeWatchFactory(fakeClientset, nodeName)
	if err != nil {
		t.Fatalf("failed to create watch factory: %v", err)
	}
	t.Cleanup(wf.Shutdown)
	if err := wf.Start(); err != nil {
		t.Fatalf("failed to start watch factory: %v", err)
	}

	ovsClient, ovsCleanup, err := newOVSClientWithExternalIDs(map[string]string{})
	if err != nil {
		t.Fatalf("failed to call newOVSClientWithExternalIDs: %v", err)
	}
	t.Cleanup(ovsCleanup.Cleanup)
	dpuHealth := &fakeDPUHealth{ready: false, reason: "lease expired"}
	s, err := NewCNIServer(wf, fakeClient, networkmanager.Default().Interface(), ovsClient, dpuHealth)
	if err != nil {
		t.Fatalf("error creating CNI server: %v", err)
	}
	if err := s.Start(tmpDir); err != nil {
		t.Fatalf("error starting CNI server: %v", err)
	}

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socketPath)
			},
		},
	}

	testcases := []struct {
		name       string
		mode       string
		expectCode int
		expectErr  bool
	}{
		{
			name:       "DPUHostNotReady",
			mode:       ovntypes.NodeModeDPUHost,
			expectCode: http.StatusBadRequest,
			expectErr:  true,
		},
		{
			name:       "FullModeIgnoresHealth",
			mode:       ovntypes.NodeModeFull,
			expectCode: http.StatusOK,
			expectErr:  false,
		},
	}

	for _, tc := range testcases {
		config.OvnKubeNode.Mode = tc.mode
		body, code := clientDoCNI(t, client, &Request{
			Env: map[string]string{
				"CNI_COMMAND": string(CNIStatus),
			},
			Config: []byte(cniConfig),
		})
		if code != tc.expectCode {
			t.Fatalf("[%s] expected status %v but got %v", tc.name, tc.expectCode, code)
		}
		if tc.expectErr {
			var cniErr cnitypes.Error
			if err := json.Unmarshal(body, &cniErr); err != nil {
				t.Fatalf("[%s] failed to unmarshal error response: %v", tc.name, err)
			}
			if cniErr.Code != 50 {
				t.Fatalf("[%s] expected CNI error code 50 but got %d", tc.name, cniErr.Code)
			}
			if !strings.Contains(cniErr.Msg, dpuNotReadyMsg) {
				t.Fatalf("[%s] expected error to mention DPU not ready, got %q", tc.name, cniErr.Msg)
			}
			if !strings.Contains(cniErr.Msg, "lease expired") {
				t.Fatalf("[%s] expected error to include lease reason, got %q", tc.name, cniErr.Msg)
			}
		} else if len(body) != 0 {
			t.Fatalf("[%s] expected empty body for success, got %q", tc.name, string(body))
		}
	}
}

func TestNewCNIServerRequiresOVSClientInPrivilegedMode(t *testing.T) {
	if err := config.PrepareTestConfig(); err != nil {
		t.Fatalf("failed to prepare test config: %v", err)
	}
	fakeClient := fake.NewSimpleClientset()
	fakeClientset := &util.OVNNodeClientset{
		KubeClient: fakeClient,
	}
	wf, err := factory.NewNodeWatchFactory(fakeClientset, nodeName)
	if err != nil {
		t.Fatalf("failed to create watch factory: %v", err)
	}
	t.Cleanup(wf.Shutdown)

	tests := []struct {
		name             string
		mode             string
		unprivilegedMode bool
		wantErr          bool
	}{
		{
			name:    "full mode privileged requires ovs client",
			mode:    ovntypes.NodeModeFull,
			wantErr: true,
		},
		{
			name:             "full mode unprivileged allows nil ovs client",
			mode:             ovntypes.NodeModeFull,
			unprivilegedMode: true,
		},
		{
			name: "dpu host privileged allows nil ovs client",
			mode: ovntypes.NodeModeDPUHost,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config.OvnKubeNode.Mode = tt.mode
			config.UnprivilegedMode = tt.unprivilegedMode

			_, err := NewCNIServer(wf, fakeClient, networkmanager.Default().Interface(), nil, nil)
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "OVS client is required in privileged mode") {
					t.Fatalf("expected OVS client error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected NewCNIServer to succeed, got %v", err)
			}
		})
	}
}

type fakeDPUHealth struct {
	ready  bool
	reason string
}

func (f *fakeDPUHealth) Ready() (bool, string) {
	return f.ready, f.reason
}
