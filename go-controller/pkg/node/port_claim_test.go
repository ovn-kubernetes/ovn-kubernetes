// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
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

	Context("on delete service", func() {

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
