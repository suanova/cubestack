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

package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

// deleteOrphan removes a resource the envtest cluster has no garbage collector
// for; the specs delete their services, but the PVC/Secret copies they leave
// behind must be cleaned explicitly.
func deleteOrphan(ctx context.Context, obj client.Object) {
	_ = k8sClient.Delete(ctx, obj)
}

// modelClaimOf returns the claim name of the role's model-main volume, or ""
// when the workload or the volume is not there yet.
func modelClaimOf(g Gomega, name, role string) string {
	dep := &appsv1.Deployment{}
	g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + role, Namespace: testNamespace}, dep)).To(Succeed())
	for _, v := range dep.Spec.Template.Spec.Volumes {
		if v.Name == "model-main" && v.PersistentVolumeClaim != nil {
			return v.PersistentVolumeClaim.ClaimName
		}
	}
	return ""
}

var _ = Describe("model storage provisioning", func() {
	BeforeEach(func() { ensureSystemNamespace() })

	It("keeps the legacy claim name when the service resolves one distinct model", func() {
		name := "pvc-single"
		irp := perRoleModelProfile(name, "w8a8")
		Expect(k8sClient.Create(ctx, irp)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, irp) }()

		mv := validDynamicModelVersion(name+"-mv", "sc-single")
		Expect(k8sClient.Create(ctx, mv)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, mv) }()

		isvc := validInferenceService(name, mv.Name)
		isvc.Spec.ProfileRef = irp.Name
		isvc.Spec.ModelRefs = map[string]string{testApplyPrefillRole: mv.Name, testApplyDecodeRole: mv.Name}
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, isvc) }()
		defer deleteOrphan(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name + "-model-main", Namespace: testNamespace}})

		Eventually(func(g Gomega) {
			pvc := &corev1.PersistentVolumeClaim{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main", Namespace: testNamespace}, pvc)).To(Succeed())
			g.Expect(pvc.Spec.StorageClassName).NotTo(BeNil())
			g.Expect(*pvc.Spec.StorageClassName).To(Equal("sc-single"))
		}, "15s", "200ms").Should(Succeed())

		// The per-model form is reserved for heterogeneous services: two roles
		// sharing one model share the legacy claim.
		perModel := &corev1.PersistentVolumeClaim{}
		err := k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main-" + mv.Name, Namespace: testNamespace}, perModel)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		// Both roles' pods bind the shared claim.
		Eventually(func(g Gomega) {
			g.Expect(modelClaimOf(g, name, testApplyPrefillRole)).To(Equal(name + "-model-main"))
			g.Expect(modelClaimOf(g, name, testApplyDecodeRole)).To(Equal(name + "-model-main"))
		}, "15s", "200ms").Should(Succeed())
	})

	It("provisions one PVC per distinct model", func() {
		name := "pvc-multi"
		irp := perRoleModelProfile(name, testQuantizationW4A8, "w8a8")
		Expect(k8sClient.Create(ctx, irp)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, irp) }()

		mvA := validDynamicModelVersion(name+"-w4a8", "sc-a")
		mvA.Spec.Quantization = testQuantizationW4A8
		mvB := validDynamicModelVersion(name+"-w8a8", "sc-b")
		for _, mv := range []*aiv1alpha1.ModelVersion{mvA, mvB} {
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()
			defer deleteOrphan(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name + "-model-main-" + mv.Name, Namespace: testNamespace}})
		}

		isvc := validInferenceService(name, mvA.Name)
		isvc.Spec.ProfileRef = irp.Name
		isvc.Spec.ModelRefs = map[string]string{testApplyPrefillRole: mvA.Name, testApplyDecodeRole: mvB.Name}
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, isvc) }()

		Eventually(func(g Gomega) {
			for mv, wantSC := range map[*aiv1alpha1.ModelVersion]string{mvA: "sc-a", mvB: "sc-b"} {
				pvc := &corev1.PersistentVolumeClaim{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main-" + mv.Name, Namespace: testNamespace}, pvc)).To(Succeed())
				g.Expect(pvc.Spec.StorageClassName).NotTo(BeNil())
				g.Expect(*pvc.Spec.StorageClassName).To(Equal(wantSC))
			}
		}, "15s", "200ms").Should(Succeed())

		// Each role's pod binds the claim of its own entry.
		Eventually(func(g Gomega) {
			g.Expect(modelClaimOf(g, name, testApplyPrefillRole)).To(Equal(name + "-model-main-" + mvA.Name))
			g.Expect(modelClaimOf(g, name, testApplyDecodeRole)).To(Equal(name + "-model-main-" + mvB.Name))
		}, "15s", "200ms").Should(Succeed())
	})

	It("names each credentials secret after its model", func() {
		name := "creds-multi"
		source := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-src", Namespace: systemNamespace},
			Data:       map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("creds")},
		}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, source))).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, source) }()

		// S3 models are consumed by URI: the profile must not declare mounts.
		irp := perRoleModelProfile(name, testQuantizationW4A8, "w8a8")
		for i := range irp.Spec.Roles {
			irp.Spec.Roles[i].PodTemplate.Mounts = nil
		}
		Expect(k8sClient.Create(ctx, irp)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, irp) }()

		mvA := validModelVersion(name + "-w4a8")
		mvA.Spec.Quantization = testQuantizationW4A8
		mvA.Spec.Storage = aiv1alpha1.ModelStorage{
			Strategy: aiv1alpha1.StorageStrategyS3,
			S3:       &aiv1alpha1.S3Storage{URI: "s3://bucket/w4a8", CredentialsRef: &aiv1alpha1.S3CredentialsRef{Name: source.Name}},
		}
		mvB := validModelVersion(name + "-w8a8")
		mvB.Spec.Storage = aiv1alpha1.ModelStorage{
			Strategy: aiv1alpha1.StorageStrategyS3,
			S3:       &aiv1alpha1.S3Storage{URI: "s3://bucket/w8a8", CredentialsRef: &aiv1alpha1.S3CredentialsRef{Name: source.Name}},
		}
		for _, mv := range []*aiv1alpha1.ModelVersion{mvA, mvB} {
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()
			defer deleteOrphan(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + "-model-main-" + mv.Name + "-credentials", Namespace: testNamespace}})
		}

		isvc := validInferenceService(name, mvA.Name)
		isvc.Spec.ProfileRef = irp.Name
		isvc.Spec.ModelRefs = map[string]string{testApplyPrefillRole: mvA.Name, testApplyDecodeRole: mvB.Name}
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, isvc) }()

		Eventually(func(g Gomega) {
			for _, mv := range []*aiv1alpha1.ModelVersion{mvA, mvB} {
				secret := &corev1.Secret{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main-" + mv.Name + "-credentials", Namespace: testNamespace}, secret)).To(Succeed())
			}
		}, "15s", "200ms").Should(Succeed())

		legacy := &corev1.Secret{}
		err := k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main-credentials", Namespace: testNamespace}, legacy)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})
})
