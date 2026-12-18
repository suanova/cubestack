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
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

// The envtest fixtures of the GPU resolve wiring: the platform catalog (the
// same YAML the resolver's unit tests parse), the entrypoint ConfigMap the
// catalog's entrypoint slot points at, and a GPU profile whose only asset is
// that catalog slot.
const (
	gpuResolveEntrypointDataKey = "entrypoint.sh"
	gpuResolveEntrypointData    = "#!/bin/sh\nexec sglang \"$@\"\n"

	gpuResolveExtraSlot = "extra"

	// gpuResolveArchitecture and gpuResolveQuantization match validModelVersion,
	// so the GPU service resolves against a compatible model.
	gpuResolveArchitecture = "deepseek_v4"
	gpuResolveQuantization = "w8a8"
	// gpuResolveGlobType is a catalog pattern, never a concrete product type.
	gpuResolveGlobType = "MXC5*"
	// The multi-pool PD roles of the stage-label specs.
	testPrefillShortRole = "prefill-short"
	testPrefillLongRole  = "prefill-long"
	testDecodeWorkerRole = "decode-worker"
	// gpuResolveAcmeResource is the extended resource name of a site-defined
	// catalog entry: no hard-coded vendor list carries it, so only the catalog
	// can supply it.
	gpuResolveAcmeResource = "acme.example/gpu"
)

// gpuCatalogConfigMap is the platform GPU catalog ConfigMap.
func gpuCatalogConfigMap() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: gpuCatalogName, Namespace: systemNamespace},
		Data:       map[string]string{gpuCatalogKey: runtimeCatalogYAML},
	}
}

// gpuResolveAcmeEntry declares a GPU type whose extended resource name no
// hard-coded vendor list carries: only the catalog can name it, so specs
// exercising the catalog-derived resource set must install it.
const gpuResolveAcmeEntry = `- pattern: "ACME9000"
  vendor: acme
  resource: acme.example/gpu
  productLabel: acme.example/gpu.product
  engines:
    sglang:
      versions:
        "0.5.14": sglang-0.5.14-maca
`

// gpuCatalogProfile is a GPU profile: a prefill role requesting 8 GPUs and a
// CPU-only Deployment router. The prefill role declares no image: the runtime
// resolver takes it from the catalog build, which the renderer then injects.
func gpuCatalogProfile(name string) *aiv1alpha1.InferenceRuntimeProfile {
	perPod := intstr.FromInt(8)
	return &aiv1alpha1.InferenceRuntimeProfile{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: aiv1alpha1.InferenceRuntimeProfileSpec{
			Engine: aiv1alpha1.Engine{Name: runtimeEngine},
			ModelRequirements: aiv1alpha1.ModelRequirements{
				Architectures: []string{gpuResolveArchitecture},
				Quantization:  []string{gpuResolveQuantization},
			},
			Assets: []aiv1alpha1.Asset{{
				Name:  runtimeEntrypointSlot,
				Mount: &aiv1alpha1.AssetMount{Path: "/opt/entrypoint", Mode: 0755},
			}},
			Roles: []aiv1alpha1.Role{
				{
					Name: runtimePrefillRole,
					Workload: aiv1alpha1.Workload{
						Kind:     aiv1alpha1.WorkloadKindDeployment,
						Replicas: ptrTo(intstr.FromInt(1)),
					},
					PodTemplate: aiv1alpha1.PodTemplate{
						Resources: &aiv1alpha1.PodResources{GPUPerPod: &perPod},
					},
				},
				{
					Name: runtimeRouterRole,
					Workload: aiv1alpha1.Workload{
						Kind:     aiv1alpha1.WorkloadKindDeployment,
						Replicas: ptrTo(intstr.FromInt(1)),
					},
					PodTemplate: aiv1alpha1.PodTemplate{Image: runtimeRouterImage},
				},
			},
			Endpoint: aiv1alpha1.EndpointSpec{Role: runtimeRouterRole},
		},
	}
}

// gpuCatalogService returns a service referencing the GPU profile and model,
// with gpuTypes naming the profile's GPU role.
func gpuCatalogService(name, profileRef, modelRef string) *aiv1alpha1.InferenceService {
	isvc := validInferenceService(name, modelRef)
	isvc.Spec.ProfileRef = profileRef
	isvc.Spec.GpuTypes = map[string]string{runtimePrefillRole: runtimeGPUTypeMetax}
	return isvc
}

// createGPUCatalog creates the platform catalog ConfigMap for one spec.
func createGPUCatalog() {
	GinkgoHelper()
	createGPUResolveResource(gpuCatalogConfigMap())
}

// createEntrypointSource creates the ConfigMap the catalog entrypoint slot
// points at.
func createEntrypointSource() {
	GinkgoHelper()
	createGPUResolveResource(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: runtimeEntrypointCM, Namespace: systemNamespace},
		Immutable:  ptrTo(true),
		Data:       map[string]string{gpuResolveEntrypointDataKey: gpuResolveEntrypointData},
	})
}

func createGPUResolveResource(obj client.Object) {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, obj)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, obj) })
}

// createGPUResolveFixture creates the model, profile and service of one spec
// and removes them when the spec ends.
func createGPUResolveFixture(mv *aiv1alpha1.ModelVersion, profile *aiv1alpha1.InferenceRuntimeProfile, isvc *aiv1alpha1.InferenceService) {
	GinkgoHelper()
	for _, obj := range []client.Object{mv, profile, isvc} {
		createGPUResolveResource(obj)
	}
}

// expectResolvedFalse asserts the service reports Resolved=False with the given
// reason and a message containing every wanted substring.
func expectResolvedFalse(name, reason string, message ...string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		got := &aiv1alpha1.InferenceService{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
		cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(reason))
		for _, want := range message {
			g.Expect(cond.Message).To(ContainSubstring(want))
		}
	}, "15s", "200ms").Should(Succeed())
}

var _ = Describe("GPU resolve", func() {
	BeforeEach(func() {
		ensureSystemNamespace()
		// Every spec starts from a cluster without the catalog; the specs that
		// need one create it explicitly.
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, gpuCatalogConfigMap()))).To(Succeed())
	})

	It("fails with GPUTypeMismatch when gpuTypes is missing a GPU role", func() {
		profile := gpuCatalogProfile("gpu-resolve-mismatch-missing")
		mv := validModelVersion("gpu-resolve-mismatch-missing-mv")
		isvc := gpuCatalogService("gpu-resolve-mismatch-missing", profile.Name, mv.Name)
		isvc.Spec.GpuTypes = nil
		createGPUCatalog()
		createGPUResolveFixture(mv, profile, isvc)

		expectResolvedFalse(isvc.Name, reasonGPUTypeMismatch, "missing roles: "+runtimePrefillRole)
	})

	It("fails with GPUTypeMismatch on an extra CPU-role key", func() {
		profile := gpuCatalogProfile("gpu-resolve-mismatch-extra")
		mv := validModelVersion("gpu-resolve-mismatch-extra-mv")
		isvc := gpuCatalogService("gpu-resolve-mismatch-extra", profile.Name, mv.Name)
		isvc.Spec.GpuTypes[runtimeRouterRole] = runtimeGPUTypeMetax
		createGPUCatalog()
		createGPUResolveFixture(mv, profile, isvc)

		expectResolvedFalse(isvc.Name, reasonGPUTypeMismatch, "unexpected roles: "+runtimeRouterRole)
	})

	It("fails with GPUTypeInvalid on a glob value", func() {
		profile := gpuCatalogProfile("gpu-resolve-glob")
		mv := validModelVersion("gpu-resolve-glob-mv")
		isvc := gpuCatalogService("gpu-resolve-glob", profile.Name, mv.Name)
		isvc.Spec.GpuTypes[runtimePrefillRole] = gpuResolveGlobType
		createGPUCatalog()
		createGPUResolveFixture(mv, profile, isvc)

		expectResolvedFalse(isvc.Name, reasonGPUTypeInvalid, "wildcard characters are not allowed")
	})

	It("fails with GPUTypeNotFound on an unknown product type", func() {
		profile := gpuCatalogProfile("gpu-resolve-unknown")
		mv := validModelVersion("gpu-resolve-unknown-mv")
		isvc := gpuCatalogService("gpu-resolve-unknown", profile.Name, mv.Name)
		isvc.Spec.GpuTypes[runtimePrefillRole] = runtimeGPUTypeUnknown
		createGPUCatalog()
		createGPUResolveFixture(mv, profile, isvc)

		expectResolvedFalse(isvc.Name, reasonGPUTypeNotFound, runtimeGPUTypeUnknown)
	})

	It("fails with CatalogInvalid when the catalog is missing", func() {
		profile := gpuCatalogProfile("gpu-resolve-catalog-missing")
		mv := validModelVersion("gpu-resolve-catalog-missing-mv")
		isvc := gpuCatalogService("gpu-resolve-catalog-missing", profile.Name, mv.Name)
		createGPUResolveFixture(mv, profile, isvc)

		expectResolvedFalse(isvc.Name, reasonCatalogInvalid, gpuCatalogName)
	})

	It("fails with EngineUnavailable when the catalog lacks the engine", func() {
		profile := gpuCatalogProfile("gpu-resolve-engine")
		profile.Spec.Engine.Name = "vllm"
		mv := validModelVersion("gpu-resolve-engine-mv")
		isvc := gpuCatalogService("gpu-resolve-engine", profile.Name, mv.Name)
		createGPUCatalog()
		createGPUResolveFixture(mv, profile, isvc)

		expectResolvedFalse(isvc.Name, reasonEngineUnavailable, "vllm")
	})

	It("fails with EntrypointNotFound when the build lacks a slot", func() {
		profile := gpuCatalogProfile("gpu-resolve-slot-missing")
		profile.Spec.Assets = append(profile.Spec.Assets, aiv1alpha1.Asset{
			Name:  gpuResolveExtraSlot,
			Mount: &aiv1alpha1.AssetMount{Path: "/opt/extra"},
		})
		mv := validModelVersion("gpu-resolve-slot-missing-mv")
		isvc := gpuCatalogService("gpu-resolve-slot-missing", profile.Name, mv.Name)
		createGPUCatalog()
		createGPUResolveFixture(mv, profile, isvc)

		expectResolvedFalse(isvc.Name, reasonEntrypointNotFound, `asset slot "`+gpuResolveExtraSlot+`"`)
	})

	It("resolves a GPU profile and copies the catalog entrypoint CM", func() {
		profile := gpuCatalogProfile("gpu-resolve-ok")
		mv := validModelVersion("gpu-resolve-ok-mv")
		isvc := gpuCatalogService("gpu-resolve-ok", profile.Name, mv.Name)
		createGPUCatalog()
		createEntrypointSource()
		createGPUResolveFixture(mv, profile, isvc)

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionResolved)).To(BeTrue())
			g.Expect(got.Status.Assets).To(HaveLen(1))
			g.Expect(got.Status.Assets[0].Name).To(Equal(runtimeEntrypointSlot))
			g.Expect(got.Status.Assets[0].Source).To(Equal(runtimeEntrypointCM))
		}, "15s", "200ms").Should(Succeed())

		copied := &corev1.ConfigMap{}
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKey{
				Name:      isvc.Name + "-" + runtimeEntrypointSlot,
				Namespace: testNamespace,
			}, copied)
		}, "15s", "200ms").Should(Succeed())
		Expect(copied.Annotations[assetSourceAnnotationKey]).To(Equal(runtimeEntrypointCM))
		Expect(copied.Data).To(Equal(map[string]string{gpuResolveEntrypointDataKey: gpuResolveEntrypointData}))
	})

	It("recovers from a deleted and recreated catalog entrypoint source", func() {
		// A slot source is recorded only in status.assets; while the service is
		// unresolved that echo is cleared, so the recreated ConfigMap maps to no
		// service. Recovery therefore depends on the slot-source requeue alone:
		// the ISVC is not touched between the deletion and the assertion.
		profile := gpuCatalogProfile("gpu-resolve-slot-recovery")
		mv := validModelVersion("gpu-resolve-slot-recovery-mv")
		isvc := gpuCatalogService("gpu-resolve-slot-recovery", profile.Name, mv.Name)
		createGPUCatalog()
		createEntrypointSource()
		createGPUResolveFixture(mv, profile, isvc)

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionResolved)).To(BeTrue())
			g.Expect(got.Status.Assets).To(HaveLen(1))
			g.Expect(got.Status.Assets[0].Source).To(Equal(runtimeEntrypointCM))
		}, "15s", "200ms").Should(Succeed())

		source := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: runtimeEntrypointCM, Namespace: systemNamespace}}
		Expect(k8sClient.Delete(ctx, source)).To(Succeed())
		expectResolvedFalse(isvc.Name, "AssetNotFound", runtimeEntrypointCM)

		// Recreate the source; only the 30s slot-source requeue can find it.
		createEntrypointSource()
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionResolved)).To(BeTrue())
			g.Expect(got.Status.Assets).To(HaveLen(1))
			g.Expect(got.Status.Assets[0].Source).To(Equal(runtimeEntrypointCM))
		}, "2m", "250ms").Should(Succeed())
	})

	It("recovers when a catalog slot source stops rendering and is corrected", func() {
		// A slot source that resolves but fails to render clears status.assets on
		// the failed pass, so a corrected source maps to no service; recovery
		// depends on the slot-source requeue alone.
		profile := gpuCatalogProfile("gpu-resolve-render-recovery")
		mv := validModelVersion("gpu-resolve-render-recovery-mv")
		isvc := gpuCatalogService("gpu-resolve-render-recovery", profile.Name, mv.Name)
		createGPUCatalog()
		source := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: runtimeEntrypointCM, Namespace: systemNamespace},
			Data:       map[string]string{gpuResolveEntrypointDataKey: gpuResolveEntrypointData},
		}
		createGPUResolveResource(source)
		createGPUResolveFixture(mv, profile, isvc)

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionRendered)).To(BeTrue())
		}, "15s", "200ms").Should(Succeed())

		// Break the source: the renderer rejects an undeclared override.
		source.Data[gpuResolveEntrypointDataKey] = "#!/bin/sh\nexec {{ overrides.undefined }}\n"
		Expect(k8sClient.Update(ctx, source)).To(Succeed())
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionRendered)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		}, "15s", "200ms").Should(Succeed())

		// Correct it; status.assets was cleared, so only the 30s requeue recovers.
		source.Data[gpuResolveEntrypointDataKey] = gpuResolveEntrypointData
		Expect(k8sClient.Update(ctx, source)).To(Succeed())
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionRendered)).To(BeTrue())
		}, "2m", "250ms").Should(Succeed())
	})

	It("fails with ServiceAccountNotFound when a declared service account is missing", func() {
		profile := gpuCatalogProfile("gpu-resolve-sa")
		profile.Spec.Roles[1].PodTemplate.ServiceAccountName = "missing-router-sa"
		mv := validModelVersion("gpu-resolve-sa-mv")
		isvc := gpuCatalogService("gpu-resolve-sa", profile.Name, mv.Name)
		createGPUCatalog()
		createEntrypointSource()
		createGPUResolveFixture(mv, profile, isvc)

		expectResolvedFalse(isvc.Name, "ServiceAccountNotFound", "missing-router-sa", testNamespace)

		// Creating the account heals the service: the unresolved requeue polls
		// for it without a watch on ServiceAccounts.
		createGPUResolveResource(&corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: "missing-router-sa", Namespace: testNamespace},
		})
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionResolved)).To(BeTrue())
		}, "2m", "250ms").Should(Succeed())
	})

	It("treats a labeled multi-pool profile as PD and enforces one version line", func() {
		createGPUResolveResource(&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: gpuCatalogName, Namespace: systemNamespace},
			Data: map[string]string{gpuCatalogKey: `builds:
  build-a:
    engine: sglang
    version: "0.5.14"
    image: registry.example/sglang:a
    kvInteropGroup: metax-maca-3.8
  build-b:
    engine: sglang
    version: "0.5.12-h3-patch"
    image: registry.example/sglang:b
    kvInteropGroup: metax-maca-3.8
gpuTypes:
- pattern: MXC550
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
  engines:
    sglang:
      versions:
        "0.5.14": build-a
- pattern: MXC900
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
  engines:
    sglang:
      versions:
        "0.5.12-h3-patch": build-b
`},
		})
		profile := multiPoolEnvProfile(runtimeDecodeRole, true)
		mv := validModelVersion("gpu-resolve-multipool-mv")
		isvc := validInferenceService("gpu-resolve-multipool", mv.Name)
		isvc.Spec.ProfileRef = profile.Name
		isvc.Spec.ModelRefs = map[string]string{
			testPrefillShortRole: mv.Name,
			testPrefillLongRole:  mv.Name,
			runtimeDecodeRole:    mv.Name,
		}
		isvc.Spec.GpuTypes = map[string]string{
			testPrefillShortRole: runtimeGPUTypeMetax,
			testPrefillLongRole:  runtimeGPUTypeAlt,
			runtimeDecodeRole:    runtimeGPUTypeMetax,
		}
		createGPUResolveFixture(mv, profile, isvc)

		expectResolvedFalse(isvc.Name, reasonPDVersionMismatch, "0.5.12-h3-patch")
	})

	It("does not enforce a shared version line when no decode stage is declared", func() {
		createGPUResolveResource(&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: gpuCatalogName, Namespace: systemNamespace},
			Data: map[string]string{gpuCatalogKey: `builds:
  build-a:
    engine: sglang
    version: "0.5.14"
    image: registry.example/sglang:a
  build-b:
    engine: sglang
    version: "0.5.12-h3-patch"
    image: registry.example/sglang:b
gpuTypes:
- pattern: MXC550
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
  engines:
    sglang:
      versions:
        "0.5.14": build-a
- pattern: MXC900
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
  engines:
    sglang:
      versions:
        "0.5.12-h3-patch": build-b
`},
		})
		profile := multiPoolEnvProfile(testDecodeWorkerRole, false)
		mv := validModelVersion("gpu-resolve-multipool-plain-mv")
		isvc := validInferenceService("gpu-resolve-multipool-plain", mv.Name)
		isvc.Spec.ProfileRef = profile.Name
		isvc.Spec.ModelRefs = map[string]string{
			testPrefillShortRole: mv.Name,
			testPrefillLongRole:  mv.Name,
			testDecodeWorkerRole: mv.Name,
		}
		isvc.Spec.GpuTypes = map[string]string{
			testPrefillShortRole: runtimeGPUTypeMetax,
			testPrefillLongRole:  runtimeGPUTypeAlt,
			testDecodeWorkerRole: runtimeGPUTypeMetax,
		}
		createGPUResolveFixture(mv, profile, isvc)

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionResolved)).To(BeTrue())
		}, "15s", "200ms").Should(Succeed())
	})

	It("echoes status.runtime engine/build/image", func() {
		profile := gpuCatalogProfile("gpu-resolve-runtime")
		mv := validModelVersion("gpu-resolve-runtime-mv")
		isvc := gpuCatalogService("gpu-resolve-runtime", profile.Name, mv.Name)
		createGPUCatalog()
		createEntrypointSource()
		createGPUResolveFixture(mv, profile, isvc)

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(got.Status.Runtime).NotTo(BeNil())
			g.Expect(got.Status.Runtime.Engine).To(Equal(runtimeEngine))
			g.Expect(got.Status.Runtime.Build).To(Equal(runtimeMainBuildID))
			g.Expect(got.Status.Runtime.Image).To(Equal(runtimeMainImage))
		}, "15s", "200ms").Should(Succeed())
	})

	It("applies the catalog build image and echoes the per-role runtime", func() {
		profile := gpuCatalogProfile("gpu-resolve-image")
		mv := validModelVersion("gpu-resolve-image-mv")
		isvc := gpuCatalogService("gpu-resolve-image", profile.Name, mv.Name)
		createGPUCatalog()
		createEntrypointSource()
		createGPUResolveFixture(mv, profile, isvc)

		// The prefill role declares no image: the workload must carry the one
		// the catalog build resolved, with the vendor resource and the gpuType
		// node pin.
		dep := &appsv1.Deployment{}
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name + "-" + runtimePrefillRole, Namespace: testNamespace}, dep)
		}, "15s", "200ms").Should(Succeed())
		container := dep.Spec.Template.Spec.Containers[0]
		Expect(container.Image).To(Equal(runtimeMainImage))
		Expect(container.Resources.Requests).To(HaveKey(corev1.ResourceName("metax-tech.com/gpu")))
		Expect(dep.Spec.Template.Spec.NodeSelector).To(HaveKeyWithValue(testProductLabelMetax, runtimeGPUTypeMetax))

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
			roles := make(map[string]aiv1alpha1.RoleStatus, len(got.Status.Roles))
			for _, rs := range got.Status.Roles {
				roles[rs.Name] = rs
			}
			g.Expect(roles).To(HaveLen(2))
			g.Expect(roles[runtimePrefillRole].GPUType).To(Equal(runtimeGPUTypeMetax))
			g.Expect(roles[runtimePrefillRole].Image).To(Equal(runtimeMainImage))
			g.Expect(roles[runtimeRouterRole].GPUType).To(BeEmpty())
			g.Expect(roles[runtimeRouterRole].Image).To(Equal(runtimeRouterImage))
		}, "15s", "200ms").Should(Succeed())
	})

	It("keeps an all-CPU explicit service Resolved without a catalog", func() {
		profile := validResolveProfile("gpu-resolve-cpu-profile")
		mv := validModelVersion("gpu-resolve-cpu-mv")
		isvc := validInferenceService("gpu-resolve-cpu", mv.Name)
		isvc.Spec.ProfileRef = profile.Name
		createGPUResolveFixture(mv, profile, isvc)

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionResolved)).To(BeTrue())
			// The engine is echoed unconditionally; without a resolved build the
			// build and image stay empty.
			g.Expect(got.Status.Runtime).NotTo(BeNil())
			g.Expect(got.Status.Runtime.Engine).To(Equal(runtimeEngine))
			g.Expect(got.Status.Runtime.Build).To(BeEmpty())
			g.Expect(got.Status.Runtime.Image).To(BeEmpty())
		}, "15s", "200ms").Should(Succeed())
	})

	It("treats a role declaring extendedResources as a GPU role", func() {
		// Any extendedResources declaration makes the role a GPU role, so the
		// service must name it in gpuTypes; without the key resolution fails
		// before the renderer could reject the device request.
		profile := validResolveProfile("gpu-resolve-cpu-ext-res-profile")
		profile.Spec.Roles[0].PodTemplate.Resources = &aiv1alpha1.PodResources{
			ExtendedResources: gpuResolveAcmeResource + "=1",
		}
		mv := validModelVersion("gpu-resolve-cpu-ext-res-mv")
		isvc := validInferenceService("gpu-resolve-cpu-ext-res", mv.Name)
		isvc.Spec.ProfileRef = profile.Name
		catalog := gpuCatalogConfigMap()
		catalog.Data[gpuCatalogKey] = runtimeCatalogYAML + gpuResolveAcmeEntry
		createGPUResolveResource(catalog)
		createGPUResolveFixture(mv, profile, isvc)

		expectResolvedFalse(isvc.Name, reasonGPUTypeMismatch, "missing roles: "+profile.Spec.Roles[0].Name)
	})

	It("resolves an all-CPU profile when no catalog exists", func() {
		// The catalog is read for its resource set, but a missing ConfigMap
		// must not fail an all-CPU profile: it contributes no GPU names, and
		// an all-CPU profile with explicit images and sources needs nothing
		// else from it (design §4.2).
		profile := validResolveProfile("gpu-resolve-cpu-no-catalog-profile")
		mv := validModelVersion("gpu-resolve-cpu-no-catalog-mv")
		isvc := validInferenceService("gpu-resolve-cpu-no-catalog", mv.Name)
		isvc.Spec.ProfileRef = profile.Name
		createGPUResolveFixture(mv, profile, isvc)

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionResolved)).To(BeTrue())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionRendered)).To(BeTrue())
		}, "15s", "200ms").Should(Succeed())
	})

	It("does not read the catalog for a profile without GPU roles", func() {
		// A transient catalog read failure must not delay an all-CPU service
		// that never consults the catalog (design §4.2).
		profile := testCPUProfile("registry.example/cpu:1", []aiv1alpha1.Asset{
			testExplicitAsset(runtimeEntrypointSlot, runtimeCustomSource),
		})
		inner := fake.NewClientBuilder().WithScheme(testScheme).Build()
		r := &InferenceServiceReconciler{Client: failCatalogGet{Client: inner}, Scheme: testScheme}
		rr := &resolveResult{profile: profile}

		Expect(r.resolveRuntime(ctx, runtimeTestISVC(nil), rr)).To(Succeed())
		Expect(rr.failures).To(BeEmpty())
	})

	It("propagates a transient catalog read error for a profile with GPU roles", func() {
		profile := gpuCatalogProfile("gpu-resolve-transient-catalog")
		inner := fake.NewClientBuilder().WithScheme(testScheme).Build()
		r := &InferenceServiceReconciler{Client: failCatalogGet{Client: inner}, Scheme: testScheme}
		rr := &resolveResult{profile: profile}

		Expect(r.resolveRuntime(ctx, gpuCatalogService("gpu-resolve-transient", profile.Name, "mv"), rr)).NotTo(Succeed())
	})
})

// failCatalogGet simulates a transient API failure on the GPU catalog read.
type failCatalogGet struct{ client.Client }

func (c failCatalogGet) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key.Name == gpuCatalogName && key.Namespace == systemNamespace {
		return errors.New("transient read failure")
	}
	return c.Client.Get(ctx, key, obj, opts...)
}
