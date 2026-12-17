// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package udnenabledsvc

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/ovn-kubernetes/libovsdb/client"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	addressset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/address_set"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func TestUDNEnabledServices(t *testing.T) {

	const (
		service1Namespace  = "default"
		service1Name       = "kubernetes"
		service1NsName     = service1Namespace + "/" + service1Name
		service2Namespace  = "dns"
		service2Name       = "dns"
		service2NsName     = service2Namespace + "/" + service2Name
		service1ClusterIP1 = "10.96.0.1"
		service1ClusterIP2 = "10.96.0.20"
		service2ClusterIP1 = "10.96.1.5"
	)

	tests := []struct {
		name               string            // test description
		initialServices    []runtime.Object  // initial services populated within k8 api before controller is running
		initialClusterIPs  []string          // initial cluster IPs added to the address set before the controller is running
		afterRunServices   []*corev1.Service // services added after controller is running
		expectedClusterIPs sets.Set[string]  // expected set of clusterIPs that we expect to be consistently present shortly after run controller is invoked
		udnEnabledServices []string
	}{
		{
			name:               "no services are specified or selected",
			expectedClusterIPs: sets.New[string](),
		},
		{
			name: "add services before runtime",
			initialServices: []runtime.Object{
				getService(service1Namespace, service1Name, service1ClusterIP1, service1ClusterIP2),
				getService(service2Namespace, service2Name, service2ClusterIP1),
			},
			expectedClusterIPs: sets.New[string](service1ClusterIP1, service1ClusterIP2),
			udnEnabledServices: []string{service1NsName},
		},
		{
			name:               "add services before and after runtime",
			initialServices:    []runtime.Object{getService(service1Namespace, service1Name, service1ClusterIP1, service1ClusterIP2)},
			afterRunServices:   []*corev1.Service{getService(service2Namespace, service2Name, service2ClusterIP1)},
			expectedClusterIPs: sets.New[string](service1ClusterIP1, service1ClusterIP2, service2ClusterIP1),
			udnEnabledServices: []string{service1NsName, service2NsName},
		},
		{
			name:               "add services at runtime",
			initialServices:    []runtime.Object{},
			afterRunServices:   []*corev1.Service{getService(service2Namespace, service2Name, service2ClusterIP1)},
			expectedClusterIPs: sets.New[string](service2ClusterIP1),
			udnEnabledServices: []string{service1NsName, service2NsName},
		},
		{
			name:               "update service at runtime",
			initialServices:    []runtime.Object{getService(service1Namespace, service1Name, service1ClusterIP1)},
			afterRunServices:   []*corev1.Service{getService(service1Namespace, service1Name, service1ClusterIP1, service1ClusterIP2)},
			expectedClusterIPs: sets.New[string](service1ClusterIP1, service1ClusterIP2),
			udnEnabledServices: []string{service1NsName, service2NsName},
		},
		{
			name:               "cleans up stale entries",
			initialClusterIPs:  []string{service2ClusterIP1}, // service doesn't exist for this VIP
			initialServices:    []runtime.Object{getService(service1Namespace, service1Name, service1ClusterIP1, service1ClusterIP2)},
			expectedClusterIPs: sets.New[string](service1ClusterIP1, service1ClusterIP2),
			udnEnabledServices: []string{service1NsName, service2NsName},
		},
		{
			name:               "removes clusterIP",
			initialServices:    []runtime.Object{getService(service1Namespace, service1Name, service1ClusterIP1)},
			afterRunServices:   []*corev1.Service{getService(service1Namespace, service1Name)},
			expectedClusterIPs: sets.New[string](),
			udnEnabledServices: []string{service1NsName, service2NsName},
		},
	}

	for i, tt := range tests {
		t.Run(fmt.Sprintf("%d: %s", i, tt.name), func(t *testing.T) {
			g := gomega.NewGomegaWithT(t)
			// setup fake NB DB
			var initialDB []libovsdbtest.TestData
			if len(tt.initialClusterIPs) > 0 {
				v4AS, v6AS, err := getAddressSets(tt.initialClusterIPs)
				if err != nil {
					t.Fatalf("failed to create NB DB address sets: %v", err)
				}
				initialDB = []libovsdbtest.TestData{
					v4AS,
					v6AS,
				}
			}
			nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: initialDB}, nil)
			if err != nil {
				t.Fatalf("failed to create new NB test harness: %v", err)
			}
			defer cleanup.Cleanup()
			asf := addressset.NewOvnAddressSetFactory(nbClient, true, true)
			t.Logf("adding services to kapi before controller is executed")
			ovnClient := util.GetOVNClientset(tt.initialServices...).GetOVNKubeControllerClientset()
			factoryMock, err := factory.NewOVNKubeControllerWatchFactory(ovnClient, "test-node")
			if err != nil {
				t.Fatalf("failed to create new OVN kube controller watch factory: %v", err)
			}
			if err = factoryMock.Start(); err != nil {
				t.Fatalf("failed to start watch factory: %v", err)
			}
			c := NewController(nbClient, asf, factoryMock.ServiceCoreInformer(), tt.udnEnabledServices)
			stopCh := make(chan struct{})
			wg := &sync.WaitGroup{}
			// start running the controller
			t.Logf("starting the controller")
			wg.Add(1)
			go func() {
				if err := c.Run(stopCh); err != nil {
					t.Logf("Run() controller failed: %v", err)
				}
				wg.Done()
			}()
			defer func() {
				close(stopCh)
				wg.Wait()
			}()

			// block until address set is created
			g.Eventually(c.IsAddressSetAvailable).Should(gomega.BeTrue())
			// create the services post run. If service already exists, update it.
			t.Logf("add services to kapi at runtime")
			if err = createOrUpdateServices(ovnClient, tt.afterRunServices); err != nil {
				t.Fatalf("failed to create or update Kubernetes services: %v", err)
			}
			t.Logf("ensure address set has the correct set of clusterIPs")
			// ensure expected clusterIPs are present within the OVN address set
			asName1, asName2 := c.getAddressSetHashNames()
			g.Eventually(func() error {
				clusterIPs, err := getAllAddressesFromAddressSets(nbClient, asName1, asName2)
				if err != nil {
					t.Fatalf("failed to get all address set addresses: %v", err)
				}
				if !tt.expectedClusterIPs.Equal(clusterIPs) {
					return fmt.Errorf("expected: %v, actual: %v, diff: %v", tt.expectedClusterIPs.UnsortedList(),
						clusterIPs.UnsortedList(), tt.expectedClusterIPs.Difference(clusterIPs))
				}
				return nil
			}).WithTimeout(10 * time.Second).Should(gomega.Succeed())
			t.Logf("delete all services and ensure address map is empty")
			for ns, name := range map[string]string{service1Namespace: service1Name, service2Namespace: service2Name} {
				err = ovnClient.KubeClient.CoreV1().Services(ns).Delete(context.Background(), name, metav1.DeleteOptions{})
				if err != nil && !apierrors.IsNotFound(err) {
					t.Fatalf("failed to ensure service %s/%s is deleted: %v", ns, name, err)
				}
			}
			t.Logf("ensure address set is empty")
			g.Eventually(func() int {
				clusterIPs, err := getAllAddressesFromAddressSets(nbClient, asName1, asName2)
				if err != nil {
					t.Fatalf("failed to get all address set addresses: %v", err)
				}
				return clusterIPs.Len()
			}).WithTimeout(10 * time.Second).Should(gomega.BeZero())
		})
	}
}

// TestServiceChangeAfterFullResync covers a service that is picked up by the
// startup resync and changes before any add or update event for it is
// processed: the first sync must remove the cluster IPs that the resync
// recorded and the service no longer has.
func TestServiceChangeAfterFullResync(t *testing.T) {
	const (
		namespace = "default"
		name      = "kubernetes"
		key       = namespace + "/" + name
		v4IP      = "10.96.0.1"
		v6IP      = "fd00:96::1"
	)

	tests := []struct {
		name               string
		updatedService     *corev1.Service // nil deletes the service
		expectedClusterIPs []string
	}{
		{
			name: "service is deleted",
		},
		{
			name:               "service drops a cluster IP",
			updatedService:     getService(namespace, name, v4IP),
			expectedClusterIPs: []string{v4IP},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := gomega.NewWithT(t)

			// fullResync selects services from the configured allow list.
			allowedServices := config.Default.UDNAllowedDefaultServices
			config.Default.UDNAllowedDefaultServices = []string{key}
			t.Cleanup(func() { config.Default.UDNAllowedDefaultServices = allowedServices })

			nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{}, nil)
			if err != nil {
				t.Fatalf("failed to create new NB test harness: %v", err)
			}
			t.Cleanup(cleanup.Cleanup)
			ovnClient := util.GetOVNClientset(getService(namespace, name, v4IP, v6IP)).GetOVNKubeControllerClientset()
			watchFactory, err := factory.NewOVNKubeControllerWatchFactory(ovnClient, "test-node")
			if err != nil {
				t.Fatalf("failed to create new OVN kube controller watch factory: %v", err)
			}
			if err = watchFactory.Start(); err != nil {
				t.Fatalf("failed to start watch factory: %v", err)
			}
			t.Cleanup(watchFactory.Shutdown)

			// The worker is not started, so the test decides which sync runs when.
			c := NewController(nbClient, addressset.NewOvnAddressSetFactory(nbClient, true, true),
				watchFactory.ServiceCoreInformer(), []string{key})
			t.Cleanup(c.queue.ShutDown)
			g.Expect(c.ensureAddressSet()).To(gomega.Succeed(), "failed to ensure the address set")
			g.Expect(c.fullResync()).To(gomega.Succeed(), "failed to run the full resync")

			asName1, asName2 := c.getAddressSetHashNames()
			clusterIPs, err := getAllAddressesFromAddressSets(nbClient, asName1, asName2)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to read the address sets after the resync")
			g.Expect(clusterIPs.UnsortedList()).To(gomega.ConsistOf(v4IP, v6IP),
				"the resync should add the service cluster IPs to the address sets")

			services := ovnClient.KubeClient.CoreV1().Services(namespace)
			if tt.updatedService == nil {
				err = services.Delete(context.Background(), name, metav1.DeleteOptions{})
				g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to delete service %s", key)
			} else {
				_, err = services.Update(context.Background(), tt.updatedService, metav1.UpdateOptions{})
				g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to update service %s", key)
			}
			g.Eventually(func() []string {
				service, getErr := c.serviceInformer.Lister().Services(namespace).Get(name)
				if getErr != nil {
					return nil
				}
				return service.Spec.ClusterIPs
			}).WithTimeout(10*time.Second).Should(gomega.Equal(tt.expectedClusterIPs),
				"the change to service %s should reach the informer cache", key)

			g.Expect(c.syncService(key)).To(gomega.Succeed(), "failed to sync service %s", key)
			clusterIPs, err = getAllAddressesFromAddressSets(nbClient, asName1, asName2)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to read the address sets after the sync")
			g.Expect(clusterIPs.UnsortedList()).To(gomega.ConsistOf(tt.expectedClusterIPs),
				"only the current cluster IPs of the service should stay in the address sets")
			g.Expect(c.cache[key]).To(gomega.Equal(tt.expectedClusterIPs),
				"the cache should hold the current cluster IPs of the service")
		})
	}
}

func getAllAddressesFromAddressSets(nbClient client.Client, asNames ...string) (sets.Set[string], error) {
	addressSets, err := libovsdbops.FindAddressSetsWithPredicate(nbClient, func(set *nbdb.AddressSet) bool {
		for _, asName := range asNames {
			if asName == set.Name {
				return true
			}
		}
		return false
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get address sets from NB DB: %v", err)
	}
	// compare addresses found with expected address - success is when they are equal
	asClusterIPs := sets.New[string]()
	for _, addressSet := range addressSets {
		asClusterIPs.Insert(addressSet.Addresses...)
	}
	return asClusterIPs, nil
}

func createOrUpdateServices(client *util.OVNKubeControllerClientset, services []*corev1.Service) error {
	// create the services post run. If service already exists, update it.
	for _, service := range services {
		_, err := client.KubeClient.CoreV1().Services(service.Namespace).Get(context.Background(), service.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				_, err = client.KubeClient.CoreV1().Services(service.Namespace).Create(context.Background(), service, metav1.CreateOptions{})
				if err != nil {
					return fmt.Errorf("failed to create service %s/%s: %v", service.Namespace, service.Name, err)
				}
			} else {
				return fmt.Errorf("failed to check if service is already created: %v", err)
			}
		} else {
			_, err = client.KubeClient.CoreV1().Services(service.Namespace).Update(context.Background(), service, metav1.UpdateOptions{})
			if err != nil {
				return fmt.Errorf("failed to update service %s/%s: %v", service.Namespace, service.Name, err)
			}
		}
	}
	return nil
}

func getService(namespace, name string, clusterIPs ...string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: corev1.ServiceSpec{
			ClusterIPs: clusterIPs,
		},
	}
}

func getAddressSets(addresses []string) (*nbdb.AddressSet, *nbdb.AddressSet, error) {
	v4Addresses, err := util.MatchAllIPStringFamily(false, addresses)
	if err != nil {
		if err != util.ErrorNoIP {
			return nil, nil, err
		}
		v4Addresses = make([]string, 0)
	}
	v6Addresses, err := util.MatchAllIPStringFamily(true, addresses)
	if err != nil {
		if err != util.ErrorNoIP {
			return nil, nil, err
		}
		v6Addresses = make([]string, 0)
	}

	v4DBIDs := GetAddressSetDBIDs()
	v4DBIDs = v4DBIDs.AddIDs(map[libovsdbops.ExternalIDKey]string{libovsdbops.IPFamilyKey: "v4"})

	v4AS := &nbdb.AddressSet{
		UUID:        v4DBIDs.String(),
		Addresses:   v4Addresses,
		ExternalIDs: v4DBIDs.GetExternalIDs(),
		Name:        v4DBIDs.String(),
	}

	v6DBIDs := GetAddressSetDBIDs()
	v6DBIDs = v6DBIDs.AddIDs(map[libovsdbops.ExternalIDKey]string{libovsdbops.IPFamilyKey: "v6"})

	v6AS := &nbdb.AddressSet{
		UUID:        v6DBIDs.String(),
		Addresses:   v6Addresses,
		ExternalIDs: v6DBIDs.GetExternalIDs(),
		Name:        v6DBIDs.String(),
	}
	return v4AS, v6AS, nil
}

// TestSyncServiceMissingServiceDoesNotPanic verifies that syncService handles a
// work item whose Service is absent from both the informer cache and c.cache.
// That is the service delete case: the key is enqueued by a delete event, but
// by the time it is processed the Service is gone and no clusterIPs were ever
// cached for it.
//
// Steps:
//  1. Create and start a watch factory with no Services seeded.
//  2. Confirm the precondition: the Service lister returns (nil, NotFound) and
//     c.cache has no entry for the key.
//  3. Call syncService directly with the key and check that it returns no error.
//  4. Enqueue the key and call processNextWorkItem, checking that it processes
//     the item and returns no error through the production worker entry point.
func TestSyncServiceMissingServiceDoesNotPanic(t *testing.T) {
	const key = "default/absent-service"

	ovnClient := util.GetOVNClientset().GetOVNKubeControllerClientset()
	factoryMock, err := factory.NewOVNKubeControllerWatchFactory(ovnClient, "test-node")
	if err != nil {
		t.Fatalf("failed to create OVN kube controller watch factory: %v", err)
	}
	if err = factoryMock.Start(); err != nil {
		t.Fatalf("failed to start OVN kube controller watch factory: %v", err)
	}
	t.Cleanup(factoryMock.Shutdown)

	// nbClient and addressSetFactory are intentionally nil: the delete case with
	// no cached clusterIPs returns before touching either of them.
	c := NewController(nil, nil, factoryMock.ServiceCoreInformer(), []string{key})
	t.Cleanup(c.queue.ShutDown)

	service, err := c.serviceInformer.Lister().Services("default").Get("absent-service")
	if !apierrors.IsNotFound(err) || service != nil {
		t.Fatalf("precondition failed: expected (nil, NotFound) from the Service lister, got (%v, %v)", service, err)
	}
	if _, ok := c.cache[key]; ok {
		t.Fatalf("precondition failed: c.cache unexpectedly has an entry for %q", key)
	}

	t.Run("direct syncService call", func(t *testing.T) {
		if err := c.syncService(key); err != nil {
			t.Fatalf("syncService(%q) returned an unexpected error: %v", key, err)
		}
	})

	t.Run("through processNextWorkItem", func(t *testing.T) {
		c.queue.Add(key)
		if !c.processNextWorkItem() {
			t.Fatalf("processNextWorkItem() returned false, expected it to process the queued key %q", key)
		}
	})
}
