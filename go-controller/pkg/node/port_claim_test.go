// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"net"
	"sync"

	"github.com/urfave/cli/v2"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	utilnet "k8s.io/utils/net"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type fakePortManager struct {
	tPortOpen       []int32
	tPortClose      []int32
	tProtocolOpen   []corev1.Protocol
	tProtocolClose  []corev1.Protocol
	tIPOpen         []string
	tIPClose        []string
	tPortOpenCount  int
	tPortCloseCount int
	tPortsMap       map[utilnet.LocalPort]bool
	// tPortOpenErr maps a port number to the error that open returns for it.
	tPortOpenErr map[int32]error
}

type fakePortOpener struct{}

func (f *fakePortOpener) OpenLocalPort(*utilnet.LocalPort) (utilnet.Closeable, error) {
	return f, nil
}

func (f *fakePortOpener) Close() error {
	return nil
}

func (p *fakePortManager) open(desc string, ip string, port int32, protocol corev1.Protocol, _ *corev1.Service) error {
	if err := p.tPortOpenErr[port]; err != nil {
		return err
	}
	localPort, portError := newLocalPort(desc, ip, port, protocol)
	if portError != nil {
		return portError
	}
	p.tPortsMap[*localPort] = true
	// check that we set the values for assertion
	if len(p.tPortOpen) > 0 {
		Expect(port).To(Equal(p.tPortOpen[p.tPortOpenCount]))
	}
	if len(p.tProtocolOpen) > 0 {
		Expect(protocol).To(Equal(p.tProtocolOpen[p.tPortOpenCount]))
	}
	if len(p.tIPOpen) > 0 {
		Expect(ip).To(Equal(p.tIPOpen[p.tPortOpenCount]))
	}
	p.tPortOpenCount++
	return nil
}

func (p *fakePortManager) close(desc string, ip string, port int32, protocol corev1.Protocol, _ *corev1.Service) error {
	localPort, portError := newLocalPort(desc, ip, port, protocol)
	if portError != nil {
		return portError
	}
	_, exists := p.tPortsMap[*localPort]
	Expect(exists).To(BeTrue())
	delete(p.tPortsMap, *localPort)
	// check that we set the values for assertion
	if len(p.tPortClose) > 0 {
		Expect(port).To(Equal(p.tPortClose[p.tPortCloseCount]))
	}
	if len(p.tProtocolClose) > 0 {
		Expect(protocol).To(Equal(p.tProtocolClose[p.tPortCloseCount]))
	}
	if len(p.tIPClose) > 0 {
		Expect(ip).To(Equal(p.tIPClose[p.tPortCloseCount]))
	}
	p.tPortCloseCount++
	return nil
}

func newLocalPort(desc string, ip string, port int32, protocol corev1.Protocol) (*utilnet.LocalPort, error) {
	var localPort *utilnet.LocalPort
	var portError error
	switch protocol {
	case corev1.ProtocolTCP:
		localPort, portError = utilnet.NewLocalPort(desc, ip, "", int(port), utilnet.TCP)
	case corev1.ProtocolUDP:
		localPort, portError = utilnet.NewLocalPort(desc, ip, "", int(port), utilnet.UDP)
	default:
		portError = fmt.Errorf("wrong protocol %s", protocol)
	}
	return localPort, portError
}

// newSocketPortManager returns a port manager that opens real sockets and
// considers 127.0.0.1 an address of the node. The sockets that a spec leaves
// open are closed when the spec ends.
func newSocketPortManager() *localPortManager {
	lpm := &localPortManager{
		recorder:     record.NewFakeRecorder(10),
		localAddrSet: map[string]net.IPNet{"127.0.0.1": {}},
		portsMap:     make(map[utilnet.LocalPort]utilnet.Closeable),
		portOpener:   &utilnet.ListenPortOpener,
	}
	DeferCleanup(func() {
		lpm.activeSocketsLock.Lock()
		defer lpm.activeSocketsLock.Unlock()
		for localPort, socket := range lpm.portsMap {
			Expect(socket.Close()).To(Succeed(), "failed to close the socket of %s", localPort.String())
		}
	})
	return lpm
}

// newLoadBalancerService returns a LoadBalancer service with the given node
// port allocation, ExternalIPs and ports.
func newLoadBalancerService(allocatesNodePorts bool, externalIPs []string, ports ...corev1.ServicePort) *corev1.Service {
	service := newService("service1", "namespace1", "10.129.0.2", ports, corev1.ServiceTypeLoadBalancer,
		externalIPs, corev1.ServiceStatus{}, false, false)
	service.Spec.AllocateLoadBalancerNodePorts = &allocatesNodePorts
	return service
}

// freeTCPPort returns a TCP port that was free on all addresses when it was
// probed. Another process can still take it afterwards.
func freeTCPPort() int32 {
	listener, err := net.Listen("tcp", ":0")
	Expect(err).NotTo(HaveOccurred(), "failed to find a free TCP port")
	Expect(listener.Close()).To(Succeed(), "failed to release the free TCP port")
	return int32(listener.Addr().(*net.TCPAddr).Port)
}

// isTCPPortFree tells whether the TCP port can be bound on all addresses.
func isTCPPortFree(port int32) bool {
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return false
	}
	Expect(listener.Close()).To(Succeed(), "failed to close the probe listener")
	return true
}

var _ = Describe("Node Operations", func() {

	var (
		app *cli.App
	)

	BeforeEach(func() {
		// Restore global default values before each testcase
		Expect(config.PrepareTestConfig()).To(Succeed())

		app = cli.NewApp()
		app.Name = "test"
		app.Flags = config.Flags

	})
	Context("on add service", func() {

		It("should open a port for ExternalIP", func() {
			app.Action = func(*cli.Context) error {

				fakePort := &fakePortManager{
					tPortOpen:     []int32{8080, 9999},
					tProtocolOpen: []corev1.Protocol{corev1.ProtocolTCP, corev1.ProtocolTCP},
					tIPOpen:       []string{"8.8.8.8", "8.8.8.8"},
					tPortsMap:     make(map[utilnet.LocalPort]bool),
				}
				pcw := &portClaimWatcher{port: fakePort}

				service := newService("service1", "namespace1", "10.129.0.2",
					[]corev1.ServicePort{
						{
							Port:     8080,
							Protocol: corev1.ProtocolTCP,
						},
						{
							Port:     9999,
							Protocol: corev1.ProtocolTCP,
						},
					},
					corev1.ServiceTypeClusterIP,
					[]string{"8.8.8.8"},
					corev1.ServiceStatus{},
					false, false,
				)

				err := pcw.AddService(context.Background(), service)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakePort.tPortOpenCount).To(Equal(len(service.Spec.Ports)))

				return nil
			}
			err := app.Run([]string{app.Name})
			Expect(err).NotTo(HaveOccurred())
		})

		It("should open a NodePort", func() {
			app.Action = func(*cli.Context) error {

				fakePort := &fakePortManager{
					tPortOpen:     []int32{32222, 31111},
					tProtocolOpen: []corev1.Protocol{corev1.ProtocolTCP, corev1.ProtocolTCP},
					tIPOpen:       []string{"", ""},
					tPortsMap:     make(map[utilnet.LocalPort]bool),
				}
				pcw := &portClaimWatcher{port: fakePort}

				service := newService("service2", "namespace1", "10.129.0.2",
					[]corev1.ServicePort{
						{
							NodePort: 32222,
							Protocol: corev1.ProtocolTCP,
						},
						{
							NodePort: 31111,
							Protocol: corev1.ProtocolTCP,
						},
					},
					corev1.ServiceTypeNodePort,
					[]string{},
					corev1.ServiceStatus{},
					false, false,
				)

				err := pcw.AddService(context.Background(), service)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakePort.tPortOpenCount).To(Equal(len(service.Spec.Ports)))

				return nil
			}
			err := app.Run([]string{app.Name})
			Expect(err).NotTo(HaveOccurred())
		})

		It("should open a NodePort and port for ExternalIP", func() {
			app.Action = func(*cli.Context) error {

				fakePort := &fakePortManager{
					tPortOpen:     []int32{32222, 8081, 31111, 8080},
					tProtocolOpen: []corev1.Protocol{corev1.ProtocolTCP, corev1.ProtocolTCP, corev1.ProtocolTCP, corev1.ProtocolTCP},
					tIPOpen:       []string{"", "8.8.8.8", "", "8.8.8.8"},
					tPortsMap:     make(map[utilnet.LocalPort]bool),
				}
				pcw := &portClaimWatcher{port: fakePort}

				service := newService("service3", "namespace1", "10.129.0.2",
					[]corev1.ServicePort{
						{
							NodePort: 32222,
							Port:     8081,
							Protocol: corev1.ProtocolTCP,
						},
						{
							NodePort: 31111,
							Port:     8080,
							Protocol: corev1.ProtocolTCP,
						},
					},
					corev1.ServiceTypeNodePort,
					[]string{"8.8.8.8"},
					corev1.ServiceStatus{},
					false, false,
				)

				err := pcw.AddService(context.Background(), service)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakePort.tPortOpenCount).To(Equal(len(service.Spec.Ports) * 2))

				return nil
			}
			err := app.Run([]string{app.Name})
			Expect(err).NotTo(HaveOccurred())
		})

		It("should open per protocol NodePorts and ExternalIPs ports", func() {
			app.Action = func(*cli.Context) error {

				fakePort := &fakePortManager{
					tPortOpen:     []int32{32222, 8081, 32222, 8081},
					tProtocolOpen: []corev1.Protocol{corev1.ProtocolTCP, corev1.ProtocolTCP, corev1.ProtocolUDP, corev1.ProtocolUDP},
					tIPOpen:       []string{"", "8.8.8.8", "", "8.8.8.8"},
					tPortsMap:     make(map[utilnet.LocalPort]bool),
				}
				pcw := &portClaimWatcher{port: fakePort}

				service := newService("service4", "namespace1", "10.129.0.2",
					[]corev1.ServicePort{
						{
							NodePort: 32222,
							Port:     8081,
							Protocol: corev1.ProtocolTCP,
						},
						{
							NodePort: 32222,
							Port:     8081,
							Protocol: corev1.ProtocolUDP,
						},
					},
					corev1.ServiceTypeNodePort,
					[]string{"8.8.8.8"},
					corev1.ServiceStatus{},
					false, false,
				)

				err := pcw.AddService(context.Background(), service)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakePort.tPortOpenCount).To(Equal(len(service.Spec.Ports) * 2))

				return nil
			}
			err := app.Run([]string{app.Name})
			Expect(err).NotTo(HaveOccurred())
		})

		It("should not open a port for ClusterIP", func() {
			app.Action = func(*cli.Context) error {

				fakePort := &fakePortManager{}
				pcw := &portClaimWatcher{port: fakePort}

				service := newService("service5", "namespace1", "10.129.0.2",
					[]corev1.ServicePort{
						{
							Port:     8081,
							Protocol: corev1.ProtocolTCP,
						},
						{
							Port:     8080,
							Protocol: corev1.ProtocolTCP,
						},
					},
					corev1.ServiceTypeClusterIP,
					[]string{},
					corev1.ServiceStatus{},
					false, false,
				)

				err := pcw.AddService(context.Background(), service)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakePort.tPortOpenCount).To(Equal(0))

				return nil
			}
			err := app.Run([]string{app.Name})
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return an error when a port cannot be claimed", func() {
			app.Action = func(*cli.Context) error {

				// The first NodePort cannot be opened on the node, the second
				// one is claimed normally.
				fakePort := &fakePortManager{
					tPortOpen:    []int32{31112},
					tPortsMap:    make(map[utilnet.LocalPort]bool),
					tPortOpenErr: map[int32]error{31111: fmt.Errorf("address already in use")},
				}
				pcw := &portClaimWatcher{port: fakePort}

				service := newService("service1", "namespace1", "10.129.0.2",
					[]corev1.ServicePort{
						{
							NodePort: 31111,
							Port:     8080,
							Protocol: corev1.ProtocolTCP,
						},
						{
							NodePort: 31112,
							Port:     8081,
							Protocol: corev1.ProtocolTCP,
						},
					},
					corev1.ServiceTypeNodePort,
					nil,
					corev1.ServiceStatus{},
					false, false,
				)

				err := pcw.AddService(context.Background(), service)
				Expect(err).To(MatchError("error claiming port for service: namespace1/service1: address already in use"),
					"AddService should return the failed port claim")
				Expect(fakePort.tPortOpenCount).To(Equal(1), "the remaining port should still be claimed")

				return nil
			}
			err := app.Run([]string{app.Name})
			Expect(err).NotTo(HaveOccurred(), "failed to run the test app")
		})
	})

	Context("on update service", func() {

		It("should not do anything ports for ClusterIP updates", func() {
			app.Action = func(*cli.Context) error {

				fakePort := &fakePortManager{
					tPortClose: []int32{8080, 9999},
				}
				pcw := &portClaimWatcher{port: fakePort}

				oldService := newService("service6", "namespace1", "10.129.0.2",
					[]corev1.ServicePort{
						{
							Port:     8080,
							Protocol: corev1.ProtocolTCP,
						},
						{
							Port:     9999,
							Protocol: corev1.ProtocolTCP,
						},
					},
					corev1.ServiceTypeClusterIP,
					[]string{},
					corev1.ServiceStatus{},
					false, false,
				)
				newService := newService("service7", "namespace1", "10.129.0.2",
					[]corev1.ServicePort{
						{
							Port:     8080,
							Protocol: corev1.ProtocolTCP,
						},
						{
							Port:     9999,
							Protocol: corev1.ProtocolTCP,
						},
					},
					corev1.ServiceTypeClusterIP,
					[]string{},
					corev1.ServiceStatus{},
					false, false,
				)

				err := pcw.UpdateService(context.Background(), oldService, newService)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakePort.tPortOpenCount).To(Equal(0))
				Expect(fakePort.tPortCloseCount).To(Equal(0))

				return nil
			}
			err := app.Run([]string{app.Name})
			Expect(err).NotTo(HaveOccurred())
		})

		DescribeTable("should keep the NodePort claim of a LoadBalancer service when its node port allocation changes",
			func(oldAllocates bool) {
				fakePort := &fakePortManager{tPortsMap: make(map[utilnet.LocalPort]bool)}
				pcw := &portClaimWatcher{port: fakePort}

				// The NodePort stays in the ports of both services: only the
				// node port allocation differs.
				port := corev1.ServicePort{NodePort: 31000, Port: 80, Protocol: corev1.ProtocolTCP}
				oldService := newLoadBalancerService(oldAllocates, nil, port)
				newService := newLoadBalancerService(!oldAllocates, nil, port)

				err := pcw.AddService(context.Background(), oldService)
				Expect(err).NotTo(HaveOccurred(), "failed to add the service")
				Expect(fakePort.tPortOpenCount).To(Equal(1), "the NodePort should be claimed on add")

				err = pcw.UpdateService(context.Background(), oldService, newService)
				Expect(err).NotTo(HaveOccurred(), "failed to update the service")
				Expect(fakePort.tPortOpenCount).To(Equal(1), "the update should not open any port")
				Expect(fakePort.tPortCloseCount).To(Equal(0), "the update should not close any port")
				Expect(fakePort.tPortsMap).To(HaveLen(1), "the NodePort claim should be kept")

				err = pcw.DeleteService(context.Background(), newService)
				Expect(err).NotTo(HaveOccurred(), "failed to delete the service")
				Expect(fakePort.tPortCloseCount).To(Equal(1), "the NodePort should be released on delete")
				Expect(fakePort.tPortsMap).To(BeEmpty(), "no claim should be left")
			},
			Entry("when allocation is disabled", true),
			Entry("when allocation is enabled", false),
		)

		It("should only claim the ports of a LoadBalancer service that have a NodePort", func() {
			fakePort := &fakePortManager{
				tPortOpen:  []int32{31000},
				tPortClose: []int32{31000},
				tPortsMap:  make(map[utilnet.LocalPort]bool),
			}
			pcw := &portClaimWatcher{port: fakePort}

			// Without node port allocation only the first port was given a
			// NodePort.
			withoutNodePort := corev1.ServicePort{Name: "without-node-port", Port: 81, Protocol: corev1.ProtocolTCP}
			oldService := newLoadBalancerService(false, nil,
				corev1.ServicePort{Name: "with-node-port", NodePort: 31000, Port: 80, Protocol: corev1.ProtocolTCP},
				withoutNodePort)
			newService := newLoadBalancerService(false, nil,
				corev1.ServicePort{Name: "with-node-port", Port: 80, Protocol: corev1.ProtocolTCP},
				withoutNodePort)

			err := pcw.AddService(context.Background(), oldService)
			Expect(err).NotTo(HaveOccurred(), "failed to add the service")
			Expect(fakePort.tPortOpenCount).To(Equal(1), "only the NodePort should be claimed")

			err = pcw.UpdateService(context.Background(), oldService, newService)
			Expect(err).NotTo(HaveOccurred(), "failed to clear the NodePort")
			Expect(fakePort.tPortOpenCount).To(Equal(1), "the update should not open any port")
			Expect(fakePort.tPortCloseCount).To(Equal(1), "the cleared NodePort should be released")
			Expect(fakePort.tPortsMap).To(BeEmpty(), "no claim should be left")
		})

		It("should only claim the nodePort of an ExternalName service when it becomes a NodePort service", func() {
			fakePort := &fakePortManager{
				tPortOpen: []int32{31000},
				tPortsMap: make(map[utilnet.LocalPort]bool),
			}
			pcw := &portClaimWatcher{port: fakePort}

			// The API accepts a nodePort on an ExternalName service and
			// keeps it when the type changes.
			newServiceOfType := func(serviceType corev1.ServiceType) *corev1.Service {
				return newService("service1", "namespace1", "",
					[]corev1.ServicePort{{NodePort: 31000, Port: 80, Protocol: corev1.ProtocolTCP}},
					serviceType, nil, corev1.ServiceStatus{}, false, false)
			}
			externalName := newServiceOfType(corev1.ServiceTypeExternalName)
			nodePort := newServiceOfType(corev1.ServiceTypeNodePort)

			err := pcw.AddService(context.Background(), externalName)
			Expect(err).NotTo(HaveOccurred(), "failed to add the ExternalName service")
			Expect(fakePort.tPortOpenCount).To(Equal(0), "an ExternalName service should not claim its nodePort")

			err = pcw.UpdateService(context.Background(), externalName, nodePort)
			Expect(err).NotTo(HaveOccurred(), "failed to change the service type")
			Expect(fakePort.tPortOpenCount).To(Equal(1), "the NodePort should be claimed after the type change")
			Expect(fakePort.tPortCloseCount).To(Equal(0), "the type change should not close any port")
		})

		It("should keep the NodePort claim of a NodePort service when it becomes a LoadBalancer service", func() {
			fakePort := &fakePortManager{
				tPortOpen: []int32{31000},
				tPortsMap: make(map[utilnet.LocalPort]bool),
			}
			pcw := &portClaimWatcher{port: fakePort}

			newServiceOfType := func(serviceType corev1.ServiceType) *corev1.Service {
				return newService("service1", "namespace1", "",
					[]corev1.ServicePort{{NodePort: 31000, Port: 80, Protocol: corev1.ProtocolTCP}},
					serviceType, nil, corev1.ServiceStatus{}, false, false)
			}
			nodePort := newServiceOfType(corev1.ServiceTypeNodePort)
			loadBalancer := newServiceOfType(corev1.ServiceTypeLoadBalancer)

			err := pcw.AddService(context.Background(), nodePort)
			Expect(err).NotTo(HaveOccurred(), "failed to add the NodePort service")
			Expect(fakePort.tPortOpenCount).To(Equal(1), "the NodePort should be claimed after the add")

			err = pcw.UpdateService(context.Background(), nodePort, loadBalancer)
			Expect(err).NotTo(HaveOccurred(), "failed to change the service type")
			Expect(fakePort.tPortOpenCount).To(Equal(1), "the type change should not claim the NodePort again")
			Expect(fakePort.tPortCloseCount).To(Equal(0), "the type change should not release the NodePort")
		})

		It("should hold the NodePort socket of a LoadBalancer service until the NodePort is cleared", func() {
			pcw := &portClaimWatcher{port: newSocketPortManager()}
			nodePort := freeTCPPort()

			withNodePort := corev1.ServicePort{NodePort: nodePort, Port: 80, Protocol: corev1.ProtocolTCP}
			allocating := newLoadBalancerService(true, nil, withNodePort)
			notAllocating := newLoadBalancerService(false, nil, withNodePort)
			cleared := newLoadBalancerService(false, nil, corev1.ServicePort{Port: 80, Protocol: corev1.ProtocolTCP})

			Expect(pcw.AddService(context.Background(), allocating)).To(Succeed(), "failed to add the service")
			Expect(isTCPPortFree(nodePort)).To(BeFalse(), "the NodePort should be held after the add")

			Expect(pcw.UpdateService(context.Background(), allocating, notAllocating)).To(Succeed(), "failed to disable the allocation")
			Expect(isTCPPortFree(nodePort)).To(BeFalse(), "the NodePort should be held when allocation is disabled")

			Expect(pcw.UpdateService(context.Background(), notAllocating, cleared)).To(Succeed(), "failed to clear the NodePort")
			Expect(isTCPPortFree(nodePort)).To(BeTrue(), "the NodePort should be released when it is cleared")

			Expect(pcw.AddService(context.Background(), notAllocating)).To(Succeed(), "failed to add the service without allocation")
			Expect(isTCPPortFree(nodePort)).To(BeFalse(), "the NodePort should be held without allocation")

			Expect(pcw.DeleteService(context.Background(), notAllocating)).To(Succeed(), "failed to delete the service")
			Expect(isTCPPortFree(nodePort)).To(BeTrue(), "the NodePort should be released after the delete")
		})

		It("should only remove ports when ExternalIP -> no ExternalIP", func() {
			app.Action = func(*cli.Context) error {

				oldService := newService("service8", "namespace1", "10.129.0.2",
					[]corev1.ServicePort{
						{
							Port:     8080,
							Protocol: corev1.ProtocolTCP,
						},
						{
							Port:     9999,
							Protocol: corev1.ProtocolTCP,
						},
					},
					corev1.ServiceTypeClusterIP,
					[]string{"8.8.8.8"},
					corev1.ServiceStatus{},
					false, false,
				)
				newService := newService("service9", "namespace1", "10.129.0.2",
					[]corev1.ServicePort{
						{
							Port:     8080,
							Protocol: corev1.ProtocolTCP,
						},
						{
							Port:     9999,
							Protocol: corev1.ProtocolTCP,
						},
					},
					corev1.ServiceTypeClusterIP,
					[]string{},
					corev1.ServiceStatus{},
					false, false,
				)

				portMap := make(map[utilnet.LocalPort]bool)
				lp, _ := utilnet.NewLocalPort(getDescription("", oldService, false), "8.8.8.8", "", 8080, utilnet.TCP)
				portMap[*lp] = true
				lp, _ = utilnet.NewLocalPort(getDescription("", oldService, false), "8.8.8.8", "", 9999, utilnet.TCP)
				portMap[*lp] = true

				fakePort := &fakePortManager{
					tPortClose:     []int32{8080, 9999},
					tProtocolClose: []corev1.Protocol{corev1.ProtocolTCP, corev1.ProtocolTCP},
					tIPClose:       []string{"8.8.8.8", "8.8.8.8"},
					tPortsMap:      portMap,
				}
				pcw := &portClaimWatcher{port: fakePort}
				err := pcw.UpdateService(context.Background(), oldService, newService)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakePort.tPortOpenCount).To(Equal(0))
				Expect(fakePort.tPortCloseCount).To(Equal(len(oldService.Spec.Ports)))

				return nil
			}
			err := app.Run([]string{app.Name})
			Expect(err).NotTo(HaveOccurred())
		})

	})

	Context("on delete service", func() {

		It("should close ports for ExternalIP", func() {
			app.Action = func(*cli.Context) error {
				service := newService("service10", "namespace1", "10.129.0.2",
					[]corev1.ServicePort{
						{
							Port:     8088,
							Protocol: corev1.ProtocolTCP,
						},
						{
							Port:     9998,
							Protocol: corev1.ProtocolUDP,
						},
					},
					corev1.ServiceTypeClusterIP,
					[]string{"8.8.8.8", "10.10.10.10"},
					corev1.ServiceStatus{},
					false, false,
				)
				portMap := make(map[utilnet.LocalPort]bool)
				lp, _ := utilnet.NewLocalPort(getDescription("", service, false), "8.8.8.8", "", 8088, utilnet.TCP)
				portMap[*lp] = true
				lp, _ = utilnet.NewLocalPort(getDescription("", service, false), "10.10.10.10", "", 8088, utilnet.TCP)
				portMap[*lp] = true
				lp, _ = utilnet.NewLocalPort(getDescription("", service, false), "8.8.8.8", "", 9998, utilnet.UDP)
				portMap[*lp] = true
				lp, _ = utilnet.NewLocalPort(getDescription("", service, false), "10.10.10.10", "", 9998, utilnet.UDP)
				portMap[*lp] = true

				fakePort := &fakePortManager{
					tPortClose: []int32{8088, 8088, 9998, 9998},
					tIPClose:   []string{"8.8.8.8", "10.10.10.10", "8.8.8.8", "10.10.10.10"},
					tPortsMap:  portMap,
				}
				pcw := &portClaimWatcher{port: fakePort}
				err := pcw.DeleteService(context.Background(), service)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakePort.tPortCloseCount).To(Equal(len(service.Spec.Ports) * len(service.Spec.ExternalIPs)))

				return nil
			}
			err := app.Run([]string{app.Name})
			Expect(err).NotTo(HaveOccurred())
		})

		It("should close a NodePort and port for ExternalIP", func() {
			app.Action = func(*cli.Context) error {
				service := newService("service11", "namespace1", "10.129.0.2",
					[]corev1.ServicePort{
						{
							NodePort: 32222,
							Port:     8081,
							Protocol: corev1.ProtocolTCP,
						},
						{
							NodePort: 31111,
							Port:     8080,
							Protocol: corev1.ProtocolUDP,
						},
					},
					corev1.ServiceTypeNodePort,
					[]string{"8.8.8.8"},
					corev1.ServiceStatus{},
					false, false,
				)

				portMap := make(map[utilnet.LocalPort]bool)
				lp, _ := utilnet.NewLocalPort(getDescription("", service, true), "", "", 32222, utilnet.TCP)
				portMap[*lp] = true
				lp, _ = utilnet.NewLocalPort(getDescription("", service, false), "8.8.8.8", "", 8081, utilnet.TCP)
				portMap[*lp] = true
				lp, _ = utilnet.NewLocalPort(getDescription("", service, true), "", "", 31111, utilnet.UDP)
				portMap[*lp] = true
				lp, _ = utilnet.NewLocalPort(getDescription("", service, false), "8.8.8.8", "", 8080, utilnet.UDP)
				portMap[*lp] = true

				fakePort := &fakePortManager{
					tPortClose: []int32{32222, 8081, 31111, 8080},
					tIPClose:   []string{"", "8.8.8.8", "", "8.8.8.8"},
					tPortsMap:  portMap,
				}
				pcw := &portClaimWatcher{port: fakePort}
				err := pcw.DeleteService(context.Background(), service)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakePort.tPortCloseCount).To(Equal(len(service.Spec.Ports) * 2))

				return nil
			}
			err := app.Run([]string{app.Name})
			Expect(err).NotTo(HaveOccurred())
		})

		It("should close per protocol for NodePort and ExternalIP ports", func() {
			app.Action = func(*cli.Context) error {
				service := newService("service12", "namespace1", "10.129.0.2",
					[]corev1.ServicePort{
						{
							NodePort: 32222,
							Port:     8081,
							Protocol: corev1.ProtocolTCP,
						},
						{
							NodePort: 32222,
							Port:     8081,
							Protocol: corev1.ProtocolUDP,
						},
					},
					corev1.ServiceTypeNodePort,
					[]string{"8.8.8.8"},
					corev1.ServiceStatus{},
					false, false,
				)

				portMap := make(map[utilnet.LocalPort]bool)
				lp, _ := utilnet.NewLocalPort(getDescription("", service, true), "", "", 32222, utilnet.TCP)
				portMap[*lp] = true
				lp, _ = utilnet.NewLocalPort(getDescription("", service, false), "8.8.8.8", "", 8081, utilnet.TCP)
				portMap[*lp] = true
				lp, _ = utilnet.NewLocalPort(getDescription("", service, true), "", "", 32222, utilnet.UDP)
				portMap[*lp] = true
				lp, _ = utilnet.NewLocalPort(getDescription("", service, false), "8.8.8.8", "", 8081, utilnet.UDP)
				portMap[*lp] = true

				fakePort := &fakePortManager{
					tPortClose: []int32{32222, 8081, 32222, 8081},
					tPortsMap:  portMap,
				}
				pcw := &portClaimWatcher{port: fakePort}
				err := pcw.DeleteService(context.Background(), service)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakePort.tPortCloseCount).To(Equal(len(service.Spec.Ports) * 2))

				return nil
			}
			err := app.Run([]string{app.Name})
			Expect(err).NotTo(HaveOccurred())
		})

		It("should close ports for NodePort", func() {
			app.Action = func(*cli.Context) error {

				service := newService("service13", "namespace1", "10.129.0.2",
					[]corev1.ServicePort{
						{
							NodePort: 31100,
							Protocol: corev1.ProtocolTCP,
						},
						{
							NodePort: 32200,
							Protocol: corev1.ProtocolTCP,
						},
					},
					corev1.ServiceTypeNodePort,
					[]string{},
					corev1.ServiceStatus{},
					false, false,
				)

				portMap := make(map[utilnet.LocalPort]bool)
				lp, _ := utilnet.NewLocalPort(getDescription("", service, true), "", "", 31100, utilnet.TCP)
				portMap[*lp] = true
				lp, _ = utilnet.NewLocalPort(getDescription("", service, true), "", "", 32200, utilnet.TCP)
				portMap[*lp] = true

				fakePort := &fakePortManager{
					tPortClose: []int32{31100, 32200},
					tPortsMap:  portMap,
				}
				pcw := &portClaimWatcher{port: fakePort}
				err := pcw.DeleteService(context.Background(), service)
				Expect(err).NotTo(HaveOccurred())
				Expect(fakePort.tPortCloseCount).To(Equal(len(service.Spec.Ports)))

				return nil
			}
			err := app.Run([]string{app.Name})
			Expect(err).NotTo(HaveOccurred())
		})
	})
	Context("on a service with a NodePort and an ExternalIP on the same port", func() {
		It("should claim the port once", func() {
			// Port 30080 is an ExternalIP port and its own NodePort, port
			// 30082 is an ExternalIP port and the NodePort of another port:
			// both are claimed as NodePorts only. Port 9000 is claimed on
			// the ExternalIPs of both IP families.
			fakePort := &fakePortManager{
				tPortOpen:  []int32{30080, 30081, 30082, 9000, 9000},
				tIPOpen:    []string{"", "", "", "8.8.8.8", "fd00::1"},
				tPortClose: []int32{30080, 30081, 30082, 9000, 9000},
				tIPClose:   []string{"", "", "", "8.8.8.8", "fd00::1"},
				tPortsMap:  make(map[utilnet.LocalPort]bool),
			}
			pcw := &portClaimWatcher{port: fakePort}

			service := newService("service1", "namespace1", "10.129.0.2",
				[]corev1.ServicePort{
					{
						NodePort: 30080,
						Port:     30080,
						Protocol: corev1.ProtocolTCP,
					},
					{
						NodePort: 30081,
						Port:     30082,
						Protocol: corev1.ProtocolTCP,
					},
					{
						NodePort: 30082,
						Port:     9000,
						Protocol: corev1.ProtocolTCP,
					},
				},
				corev1.ServiceTypeNodePort,
				[]string{"8.8.8.8", "fd00::1"},
				corev1.ServiceStatus{},
				false, false,
			)

			err := pcw.AddService(context.Background(), service)
			Expect(err).NotTo(HaveOccurred(), "failed to add the service")
			Expect(fakePort.tPortOpenCount).To(Equal(5), "each port should be opened once")

			err = pcw.DeleteService(context.Background(), service)
			Expect(err).NotTo(HaveOccurred(), "failed to delete the service")
			Expect(fakePort.tPortCloseCount).To(Equal(5), "each port should be closed once")
			Expect(fakePort.tPortsMap).To(BeEmpty(), "no claim should be left")
		})

		It("should claim an ExternalIP port with the number of a NodePort of another protocol", func() {
			// TCP NodePort 30080 does not cover UDP port 30080 on the
			// ExternalIPs.
			fakePort := &fakePortManager{
				tPortOpen: []int32{30080, 8080, 8080, 30081, 30080, 30080},
				tProtocolOpen: []corev1.Protocol{corev1.ProtocolTCP, corev1.ProtocolTCP, corev1.ProtocolTCP,
					corev1.ProtocolUDP, corev1.ProtocolUDP, corev1.ProtocolUDP},
				tIPOpen:    []string{"", "8.8.8.8", "fd00::1", "", "8.8.8.8", "fd00::1"},
				tPortClose: []int32{30080, 8080, 8080, 30081, 30080, 30080},
				tProtocolClose: []corev1.Protocol{corev1.ProtocolTCP, corev1.ProtocolTCP, corev1.ProtocolTCP,
					corev1.ProtocolUDP, corev1.ProtocolUDP, corev1.ProtocolUDP},
				tIPClose:  []string{"", "8.8.8.8", "fd00::1", "", "8.8.8.8", "fd00::1"},
				tPortsMap: make(map[utilnet.LocalPort]bool),
			}
			pcw := &portClaimWatcher{port: fakePort}

			service := newService("service1", "namespace1", "10.129.0.2",
				[]corev1.ServicePort{
					{
						Name:     "tcp",
						NodePort: 30080,
						Port:     8080,
						Protocol: corev1.ProtocolTCP,
					},
					{
						Name:     "udp",
						NodePort: 30081,
						Port:     30080,
						Protocol: corev1.ProtocolUDP,
					},
				},
				corev1.ServiceTypeNodePort,
				[]string{"8.8.8.8", "fd00::1"},
				corev1.ServiceStatus{},
				false, false,
			)

			err := pcw.AddService(context.Background(), service)
			Expect(err).NotTo(HaveOccurred(), "failed to add the service")
			Expect(fakePort.tPortOpenCount).To(Equal(6), "the ports of both protocols should be opened")

			err = pcw.DeleteService(context.Background(), service)
			Expect(err).NotTo(HaveOccurred(), "failed to delete the service")
			Expect(fakePort.tPortCloseCount).To(Equal(6), "the ports of both protocols should be closed")
			Expect(fakePort.tPortsMap).To(BeEmpty(), "no claim should be left")
		})

		DescribeTable("should move the claim of a LoadBalancer service without node port allocation",
			func(oldNodePort, newNodePort int32, expectedIPs []string) {
				fakePort := &fakePortManager{
					tIPOpen:   expectedIPs,
					tIPClose:  expectedIPs,
					tPortsMap: make(map[utilnet.LocalPort]bool),
				}
				pcw := &portClaimWatcher{port: fakePort}

				// Without a NodePort the port is claimed on the ExternalIP,
				// with it the port is claimed as a NodePort.
				newLBService := func(nodePort int32) *corev1.Service {
					return newLoadBalancerService(false, []string{"8.8.8.8"},
						corev1.ServicePort{NodePort: nodePort, Port: 30080, Protocol: corev1.ProtocolTCP})
				}
				oldService := newLBService(oldNodePort)
				newService := newLBService(newNodePort)

				err := pcw.AddService(context.Background(), oldService)
				Expect(err).NotTo(HaveOccurred(), "failed to add the service")
				Expect(fakePort.tPortOpenCount).To(Equal(1), "the port should be claimed once")

				err = pcw.UpdateService(context.Background(), oldService, newService)
				Expect(err).NotTo(HaveOccurred(), "failed to update the service")
				Expect(fakePort.tPortOpenCount).To(Equal(2), "the new claim should be opened")
				Expect(fakePort.tPortCloseCount).To(Equal(1), "the old claim should be closed")

				err = pcw.DeleteService(context.Background(), newService)
				Expect(err).NotTo(HaveOccurred(), "failed to delete the service")
				Expect(fakePort.tPortCloseCount).To(Equal(2), "the new claim should be closed")
				Expect(fakePort.tPortsMap).To(BeEmpty(), "no claim should be left")
			},
			Entry("from the ExternalIP to the NodePort when the NodePort is set", int32(0), int32(30080), []string{"8.8.8.8", ""}),
			Entry("from the NodePort to the ExternalIP when the NodePort is cleared", int32(30080), int32(0), []string{"", "8.8.8.8"}),
		)

		It("should open a single socket for a NodePort that is also a local ExternalIP port", func() {
			lpm := newSocketPortManager()
			port := freeTCPPort()

			service := newService("service1", "namespace1", "10.129.0.2",
				[]corev1.ServicePort{
					{
						NodePort: port,
						Port:     port,
						Protocol: corev1.ProtocolTCP,
					},
				},
				corev1.ServiceTypeNodePort,
				[]string{"127.0.0.1"},
				corev1.ServiceStatus{},
				false, false,
			)

			Expect(handleService(service, lpm.open)).To(BeEmpty(), "failed to claim the ports of the service")
			Expect(lpm.portsMap).To(HaveLen(1), "only the NodePort should be claimed")
			Expect(isTCPPortFree(port)).To(BeFalse(), "the NodePort should be held")

			Expect(handleService(service, lpm.close)).To(BeEmpty(), "failed to release the ports of the service")
			Expect(lpm.portsMap).To(BeEmpty(), "no claim should be left")
			Expect(isTCPPortFree(port)).To(BeTrue(), "the NodePort should be released")
		})
	})

	Context("open/close check operations", func() {
		It("should open and close ports", func() {
			app.Action = func(*cli.Context) error {
				localAddrSet, err := getLocalAddrs()
				Expect(err).ShouldNot(HaveOccurred())
				lpm := localPortManager{
					recorder:          record.NewFakeRecorder(10),
					activeSocketsLock: sync.Mutex{},
					localAddrSet:      localAddrSet,
					portsMap:          make(map[utilnet.LocalPort]utilnet.Closeable),
					portOpener:        &fakePortOpener{},
				}
				Expect(err).NotTo(HaveOccurred())
				service := newService("service13", "namespace1", "10.129.0.2",
					[]corev1.ServicePort{
						{
							NodePort: 32221,
							Port:     8081,
							Protocol: corev1.ProtocolTCP,
						},
						{
							NodePort: 32222,
							Port:     8082,
							Protocol: corev1.ProtocolUDP,
						},
					},
					corev1.ServiceTypeNodePort,
					[]string{"127.0.0.1", "8.8.8.8"},
					corev1.ServiceStatus{},
					false, false,
				)

				errors := handleService(service, lpm.open)
				Expect(errors).To(BeEmpty())
				Expect(lpm.portsMap).To(HaveLen(4))
				lps := make([]*utilnet.LocalPort, 0)
				lp, err := utilnet.NewLocalPort(getDescription("", service, true), "", "", 32221, utilnet.TCP)
				Expect(err).ShouldNot(HaveOccurred())
				lps = append(lps, lp)
				lp, err = utilnet.NewLocalPort(getDescription("", service, false), "127.0.0.1", "", 8081, utilnet.TCP)
				Expect(err).ShouldNot(HaveOccurred())
				lps = append(lps, lp)
				lp, err = utilnet.NewLocalPort(getDescription("", service, true), "", "", 32222, utilnet.UDP)
				Expect(err).ShouldNot(HaveOccurred())
				lps = append(lps, lp)
				lp, err = utilnet.NewLocalPort(getDescription("", service, false), "127.0.0.1", "", 8082, utilnet.UDP)
				Expect(err).ShouldNot(HaveOccurred())
				lps = append(lps, lp)

				for _, lp = range lps {
					_, exists := lpm.portsMap[*lp]
					Expect(exists).To(BeTrue())
				}
				errors = handleService(service, lpm.close)
				Expect(errors).To(BeEmpty())
				Expect(lpm.portsMap).To(BeEmpty())

				return nil
			}
			err := app.Run([]string{app.Name})
			Expect(err).NotTo(HaveOccurred())
		})
	})
})
