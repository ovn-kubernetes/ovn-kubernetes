// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"github.com/onsi/gomega"

	. "github.com/onsi/ginkgo/v2"
)

var _ = Describe("DPU Annotations test", func() {
	Describe("DPUConnectionDetails", func() {
		var defaultCD, secondCD DPUConnectionDetails
		var annot map[string]string
		var legacyAnnot string
		var err error

		BeforeEach(func() {
			defaultCD = DPUConnectionDetails{PfId: "1", VfId: "4", SandboxId: "35b82dbe2c3976"}
			secondCD = DPUConnectionDetails{PfId: "0", VfId: "3", SandboxId: "35b82dbe2c3973"}
			legacyAnnot = `{"pfId": "1", "vfId": "4", "sandboxId": "35b82dbe2c3976"}`
			annot = make(map[string]string)
		})

		Context("Default network", func() {
			It("Get correct Pod annotation for the legacy default network pod annotation", func() {
				annot[DPUConnectionDetailsAnnot] = legacyAnnot
				allDetails, err := UnmarshalPodDPUConnDetailsAllNetworks(annot)
				gomega.Expect(err).ToNot(gomega.HaveOccurred(), "decode legacy DPU connection details")
				gomega.Expect(allDetails).To(gomega.Equal(map[string]DPUConnectionDetails{"default": defaultCD}),
					"legacy fields must not become spurious NAD entries")
				pcd, err := UnmarshalPodDPUConnDetails(annot, "default")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(pcd.PfId).To(gomega.Equal(defaultCD.PfId))
				gomega.Expect(pcd.VfId).To(gomega.Equal(defaultCD.VfId))
				gomega.Expect(pcd.SandboxId).To(gomega.Equal(defaultCD.SandboxId))
			})

			It("Get correct Pod annotation for default network", func() {
				annot, err = MarshalPodDPUConnDetails(annot, &defaultCD, "default")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				pcd, err := UnmarshalPodDPUConnDetails(annot, "default")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(pcd.PfId).To(gomega.Equal(defaultCD.PfId))
				gomega.Expect(pcd.VfId).To(gomega.Equal(defaultCD.VfId))
				gomega.Expect(pcd.SandboxId).To(gomega.Equal(defaultCD.SandboxId))
			})

			It("Fails to populate on missing annotations", func() {
				_, err := UnmarshalPodDPUConnDetails(annot, "default")
				gomega.Expect(err).To(gomega.HaveOccurred())
			})
		})

		Context("Second network", func() {
			It("Get correct Pod annotation for Second network with legacy default network annoation", func() {
				annot[DPUConnectionDetailsAnnot] = legacyAnnot
				annot, err = MarshalPodDPUConnDetails(annot, &secondCD, "second")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				pcd, err := UnmarshalPodDPUConnDetails(annot, "default")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(pcd.PfId).To(gomega.Equal(defaultCD.PfId))
				gomega.Expect(pcd.VfId).To(gomega.Equal(defaultCD.VfId))
				gomega.Expect(pcd.SandboxId).To(gomega.Equal(defaultCD.SandboxId))
				pcd, err = UnmarshalPodDPUConnDetails(annot, "second")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(pcd.PfId).To(gomega.Equal(secondCD.PfId))
				gomega.Expect(pcd.VfId).To(gomega.Equal(secondCD.VfId))
				gomega.Expect(pcd.SandboxId).To(gomega.Equal(secondCD.SandboxId))
			})

			It("Get correct Pod annotation for second network", func() {
				annot, err = MarshalPodDPUConnDetails(annot, &defaultCD, "default")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				annot, err = MarshalPodDPUConnDetails(annot, &secondCD, "second")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				pcd, err := UnmarshalPodDPUConnDetails(annot, "second")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(pcd.PfId).To(gomega.Equal(secondCD.PfId))
				gomega.Expect(pcd.VfId).To(gomega.Equal(secondCD.VfId))
				gomega.Expect(pcd.SandboxId).To(gomega.Equal(secondCD.SandboxId))
			})

			It("Fails to populate on missing annotations", func() {
				annot, err = MarshalPodDPUConnDetails(annot, &defaultCD, "default")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				_, err = UnmarshalPodDPUConnDetails(annot, "second")
				gomega.Expect(err).To(gomega.HaveOccurred())
			})
		})
	})

	Describe("DPUConnectionStatus", func() {
		var defaultCS, secondCS DPUConnectionStatus
		var annot map[string]string
		var legacyAnnot string
		var err error

		BeforeEach(func() {
			defaultCS = DPUConnectionStatus{Status: "Ready"}
			secondCS = DPUConnectionStatus{Status: "NotReady"}
			legacyAnnot = `{"Status": "Ready"}`
			annot = make(map[string]string)
		})

		Context("Default network", func() {
			It("Get correct Pod annotation for the legacy default network pod annotation", func() {
				annot[DPUConnectionStatusAnnot] = legacyAnnot
				pcs, err := UnmarshalPodDPUConnStatus(annot, "default")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(pcs.Status).To(gomega.Equal(defaultCS.Status))
			})

			It("Get correct Pod annotation for default network", func() {
				annot, err = MarshalPodDPUConnStatus(annot, map[string]*DPUConnectionStatus{"default": &defaultCS})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				pcs, err := UnmarshalPodDPUConnStatus(annot, "default")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(pcs.Status).To(gomega.Equal(defaultCS.Status))
			})

			It("Fails to populate on missing annotations", func() {
				_, err := UnmarshalPodDPUConnStatus(annot, "default")
				gomega.Expect(err).To(gomega.HaveOccurred())
			})
		})

		Context("Second network", func() {
			It("Get correct Pod annotation for Second network with legacy default network annoation", func() {
				annot[DPUConnectionStatusAnnot] = legacyAnnot
				annot, err = MarshalPodDPUConnStatus(annot, map[string]*DPUConnectionStatus{"second": &secondCS})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				pcd, err := UnmarshalPodDPUConnStatus(annot, "default")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(pcd.Status).To(gomega.Equal(defaultCS.Status))
				pcd, err = UnmarshalPodDPUConnStatus(annot, "second")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(pcd.Status).To(gomega.Equal(secondCS.Status))
			})

			It("Get correct Pod annotation for second network", func() {
				annot, err = MarshalPodDPUConnStatus(annot, map[string]*DPUConnectionStatus{"default": &defaultCS})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				annot, err = MarshalPodDPUConnStatus(annot, map[string]*DPUConnectionStatus{"second": &secondCS})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				pcd, err := UnmarshalPodDPUConnStatus(annot, "second")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(pcd.Status).To(gomega.Equal(secondCS.Status))
			})

			It("Fails to populate on missing annotations", func() {
				annot, err = MarshalPodDPUConnStatus(annot, map[string]*DPUConnectionStatus{"default": &defaultCS})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				_, err = UnmarshalPodDPUConnStatus(annot, "second")
				gomega.Expect(err).To(gomega.HaveOccurred())
			})
		})

		Context("MarshalPodDPUConnStatus merge", func() {
			It("Merges multiple NAD statuses in a single call", func() {
				annot, err := MarshalPodDPUConnStatus(annot, map[string]*DPUConnectionStatus{
					"default": &defaultCS,
					"second":  &secondCS,
				})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				pcs, err := UnmarshalPodDPUConnStatus(annot, "default")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(pcs.Status).To(gomega.Equal(defaultCS.Status))

				pcs, err = UnmarshalPodDPUConnStatus(annot, "second")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(pcs.Status).To(gomega.Equal(secondCS.Status))
			})

			It("Deletes one NAD entry without affecting unrelated entries", func() {
				var err error
				annot, err = MarshalPodDPUConnStatus(annot, map[string]*DPUConnectionStatus{
					"default": &defaultCS,
					"second":  &secondCS,
				})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				annot, err = MarshalPodDPUConnStatus(annot, map[string]*DPUConnectionStatus{
					"second": nil,
				})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				pcs, err := UnmarshalPodDPUConnStatus(annot, "default")
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(pcs.Status).To(gomega.Equal(defaultCS.Status))

				_, err = UnmarshalPodDPUConnStatus(annot, "second")
				gomega.Expect(err).To(gomega.HaveOccurred())
			})

			It("Returns annotation already set error when all updates are no-ops", func() {
				var err error
				annot, err = MarshalPodDPUConnStatus(annot, map[string]*DPUConnectionStatus{
					"default": &defaultCS,
					"second":  &secondCS,
				})
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				_, err = MarshalPodDPUConnStatus(annot, map[string]*DPUConnectionStatus{
					"default": &defaultCS,
					"second":  &secondCS,
					"missing": nil,
				})
				gomega.Expect(err).To(gomega.HaveOccurred())
				gomega.Expect(IsAnnotationAlreadySetError(err)).To(gomega.BeTrue())
			})
		})
	})
})
