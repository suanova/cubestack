/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// vmenvVAPPath is the L1 ValidatingAdmissionPolicy manifest for
// VMEnvironment, loaded from config/vap so the tests exercise the deployed
// artifact rather than a duplicate definition.
var vmenvVAPPath = filepath.Join("..", "..", "config", "vap", "vmenvironment_policy.yaml")

// vmenvVAPProbeName is a VMEnvironment deleted with the foreground cascade,
// used to detect whether the VMEnvironment VAP is currently enforcing.
const vmenvVAPProbeName = "vap-probe-vmenv"

// vmenvVAPDenial is the part of the VAP message every rejection carries.
const vmenvVAPDenial = "background cascade"

// probeVMEnvVAPRejects reports whether the VMEnvironment VAP is currently
// enforcing: a foreground delete must be rejected. Returns false (and cleans
// up) while the VAP is not yet active or already removed, since VAP
// enforcement is registered asynchronously by the apiserver.
func probeVMEnvVAPRejects() bool {
	probe := validVMEnvironment(vmenvVAPProbeName)
	if err := k8sClient.Create(ctx, probe); err != nil {
		// A probe left behind by an earlier poll that got the foreground delete
		// through: the apiserver added the foregroundDeletion finalizer, and
		// envtest runs no garbage collector to remove it. Drop the finalizers so
		// the next poll can create the probe again.
		stuck := &VMEnvironment{}
		if k8sClient.Get(ctx, client.ObjectKeyFromObject(probe), stuck) == nil && len(stuck.Finalizers) > 0 {
			stuck.Finalizers = nil
			_ = k8sClient.Update(ctx, stuck)
		}
		return false
	}
	err := k8sClient.Delete(ctx, probe, client.PropagationPolicy(metav1.DeletePropagationForeground))
	if err != nil {
		// The default cascade is always allowed; it removes the probe.
		_ = k8sClient.Delete(ctx, probe)
		return true
	}
	return false
}

// setupVMEnvVAP creates the VMEnvironment VAP and its binding from the
// manifest, deleting any leftover from a previous run first, and waits until
// the VAP is actually enforced.
func setupVMEnvVAP() {
	objs, err := loadVAPObjects(vmenvVAPPath)
	Expect(err).NotTo(HaveOccurred())
	Expect(objs).To(HaveLen(2), "expected VAP and binding in %s", vmenvVAPPath)

	for _, obj := range objs {
		_ = k8sClient.Delete(ctx, obj)
	}
	for _, obj := range objs {
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
	}

	Eventually(probeVMEnvVAPRejects, "15s", "200ms").Should(BeTrue(), "VMEnvironment VAP did not become enforcing")
}

// cleanupVMEnvVAP deletes the VMEnvironment VAP and its binding and waits
// until enforcement stops, so the L0 tests (which delete environments) are
// unaffected regardless of spec order.
func cleanupVMEnvVAP() {
	objs, err := loadVAPObjects(vmenvVAPPath)
	Expect(err).NotTo(HaveOccurred())
	for _, obj := range objs {
		_ = k8sClient.Delete(ctx, obj)
	}

	Eventually(probeVMEnvVAPRejects, "15s", "200ms").Should(BeFalse(), "VMEnvironment VAP is still enforcing after removal")
}

var _ = Describe("VMEnvironment L1 admission", func() {
	Context("deletion propagation", func() {
		It("rejects a foreground delete", func() {
			setupVMEnvVAP()
			defer cleanupVMEnvVAP()

			vme := validVMEnvironment("delete-foreground")
			Expect(k8sClient.Create(ctx, vme)).To(Succeed())

			err := k8sClient.Delete(ctx, vme, client.PropagationPolicy(metav1.DeletePropagationForeground))
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring(vmenvVAPDenial))

			Expect(k8sClient.Delete(ctx, vme)).To(Succeed())
		})

		It("rejects an orphan delete", func() {
			setupVMEnvVAP()
			defer cleanupVMEnvVAP()

			vme := validVMEnvironment("delete-orphan")
			Expect(k8sClient.Create(ctx, vme)).To(Succeed())

			err := k8sClient.Delete(ctx, vme, client.PropagationPolicy(metav1.DeletePropagationOrphan))
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring(vmenvVAPDenial))

			Expect(k8sClient.Delete(ctx, vme)).To(Succeed())
		})

		It("rejects the legacy orphanDependents option", func() {
			setupVMEnvVAP()
			defer cleanupVMEnvVAP()

			vme := validVMEnvironment("delete-orphan-dependents")
			Expect(k8sClient.Create(ctx, vme)).To(Succeed())

			err := k8sClient.Delete(ctx, vme, &client.DeleteOptions{
				//nolint:staticcheck // The legacy option is what this case exercises; the API server still accepts it.
				Raw: &metav1.DeleteOptions{OrphanDependents: ptrTo(true)},
			})
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring(vmenvVAPDenial))

			Expect(k8sClient.Delete(ctx, vme)).To(Succeed())
		})

		It("accepts the legacy orphanDependents=false option", func() {
			setupVMEnvVAP()
			defer cleanupVMEnvVAP()

			vme := validVMEnvironment("delete-not-orphaned")
			Expect(k8sClient.Create(ctx, vme)).To(Succeed())
			Expect(k8sClient.Delete(ctx, vme, &client.DeleteOptions{
				//nolint:staticcheck // The legacy option is what this case exercises; it is the background spelling.
				Raw: &metav1.DeleteOptions{OrphanDependents: ptrTo(false)},
			})).To(Succeed())
		})

		It("accepts a background delete", func() {
			setupVMEnvVAP()
			defer cleanupVMEnvVAP()

			vme := validVMEnvironment("delete-background")
			Expect(k8sClient.Create(ctx, vme)).To(Succeed())
			Expect(k8sClient.Delete(ctx, vme, client.PropagationPolicy(metav1.DeletePropagationBackground))).To(Succeed())
		})

		It("accepts a delete without an explicit propagation policy", func() {
			setupVMEnvVAP()
			defer cleanupVMEnvVAP()

			vme := validVMEnvironment("delete-default")
			Expect(k8sClient.Create(ctx, vme)).To(Succeed())
			Expect(k8sClient.Delete(ctx, vme)).To(Succeed())
		})
	})
})
