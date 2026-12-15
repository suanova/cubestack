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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

// testLauncher is the profile.vars.launcher value used by the render specs.
const testLauncher = "sglang"

// testOverridePrefillReplicas is the override name declared by validRenderProfile.
const testOverridePrefillReplicas = "prefillReplicas"

// testOverrideMode is the string-enum override name declared by validRenderProfile.
const testOverrideMode = "mode"

// testQuantizationW4A8 is the heterogeneous profile's prefill quantization:
// it differs from gpuResolveQuantization (w8a8) so the specs exercise two
// distinct models.
const testQuantizationW4A8 = "w4a8"

// testCredentialsFileEnv is the env var name the S3 profiles wire
// {{ model.credentialsPath }} to (their launcher's credential-file flag).
const testCredentialsFileEnv = "CREDS_FILE"

// testModelRef is the modelRef the owner-fixture services reference (the CRD
// requires a non-empty value).
const testModelRef = "model-ref"

// testWatchProfile is the profileRef the watch-mapping specs use for their
// owner-fixture services: a value distinct from the reconciled profile so the
// specs can assert the watch fires on a reference rather than on the object.
const testWatchProfile = "watch-prof"

// testOverrideGroupSize is the override name the group-size spec appends to
// validRenderProfile's declarations.
const testOverrideGroupSize = "groupSize"

// testForeignDataKey is the data key of the foreign-resource specs.
const testForeignDataKey = "foreign"

// testEnvModelPath is the env name the render specs wire {{ model.path }} to.
const testEnvModelPath = "MODEL_PATH"

// Storage-resolved patch constants of the manual-testing phase (design §3.1):
// admins patch StorageResolved=True on Static/S3 ModelVersions.
const (
	testStorageResolvedReason  = "ManuallyResolved"
	testStorageResolvedMessage = "patched by the platform admin"
)

// validResolveProfile returns a profile whose assets reference unique source
// ConfigMaps in cubestack-system, plus the matching immutable ConfigMaps.
func validResolveProfile(name string) *aiv1alpha1.InferenceRuntimeProfile {
	irp := validInferenceRuntimeProfile(name)
	irp.Spec.Assets = []aiv1alpha1.Asset{
		{Name: testAssetName, ConfigMapRef: &aiv1alpha1.AssetConfigMapRef{Name: name + "-cm-a"}, Mount: &aiv1alpha1.AssetMount{Path: testBootstrapMountPath, Mode: 0755}},
		{Name: testRuntimeConfig, ConfigMapRef: &aiv1alpha1.AssetConfigMapRef{Name: name + "-cm-b"}, EnvFrom: ptrTo(true)},
	}
	for _, cmName := range []string{name + "-cm-a", name + "-cm-b"} {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: cmName, Namespace: systemNamespace},
			Immutable:  ptrTo(true),
			Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
		}
		Expect(k8sClient.Create(ctx, cm)).To(Succeed())
	}
	return irp
}

// perRoleModelProfile returns a two-role profile whose roles both mount the
// model. The roles request no GPUs, so the per-role model rules are exercised
// without a GPU catalog or build resolution.
func perRoleModelProfile(name string, quantizations ...string) *aiv1alpha1.InferenceRuntimeProfile {
	role := func(roleName string) aiv1alpha1.Role {
		return aiv1alpha1.Role{
			Name: roleName,
			Workload: aiv1alpha1.Workload{
				Kind:     aiv1alpha1.WorkloadKindDeployment,
				Replicas: ptrTo(intstr.FromInt(1)),
			},
			PodTemplate: aiv1alpha1.PodTemplate{
				Image:  "registry.local/engine:v1",
				Mounts: []aiv1alpha1.ModelMount{{Model: "main", At: testModelPath, ReadOnly: true}},
			},
		}
	}
	return &aiv1alpha1.InferenceRuntimeProfile{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: aiv1alpha1.InferenceRuntimeProfileSpec{
			Engine: aiv1alpha1.Engine{Name: "sglang"},
			ModelRequirements: aiv1alpha1.ModelRequirements{
				Architectures: []string{"deepseek_v4"},
				Quantization:  quantizations,
			},
			Roles:    []aiv1alpha1.Role{role(testApplyPrefillRole), role(testApplyDecodeRole)},
			Endpoint: aiv1alpha1.EndpointSpec{Role: testApplyPrefillRole},
		},
	}
}

// modelVersionVariant returns the standard fixture with the given model name
// and quantization; the architecture stays deepseek_v4.
func modelVersionVariant(name, model, quantization string) *aiv1alpha1.ModelVersion {
	mv := validModelVersion(name)
	mv.Spec.Model = model
	mv.Spec.Quantization = quantization
	return mv
}

func ensureSystemNamespace() {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: systemNamespace}}
	if err := k8sClient.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
		Expect(err).NotTo(HaveOccurred())
	}
}

// validRenderProfile returns a profile with declared overrides, a vars map,
// one asset and one Deployment role whose env references many variables. The
// caller overrides fields per test.
func validRenderProfile(name string) *aiv1alpha1.InferenceRuntimeProfile {
	irp := validInferenceRuntimeProfile(name)
	irp.Spec.Vars = map[string]string{"launcher": testLauncher}
	irp.Spec.Assets = []aiv1alpha1.Asset{
		{Name: testAssetName, ConfigMapRef: &aiv1alpha1.AssetConfigMapRef{Name: name + "-cm"}, EnvFrom: ptrTo(true)},
	}
	irp.Spec.Overrides = []aiv1alpha1.Override{
		{Name: testOverridePrefillReplicas, Type: aiv1alpha1.OverrideTypeInteger, Min: ptrTo[int64](1), Max: ptrTo[int64](8), Default: &apiextensionsv1.JSON{Raw: []byte("1")}},
		{Name: testOverrideMode, Type: aiv1alpha1.OverrideTypeString, Enum: []apiextensionsv1.JSON{{Raw: []byte(`"pd"`)}, {Raw: []byte(`"normal"`)}}},
	}
	irp.Spec.Roles[0].Workload.Replicas = ptrTo(intstr.FromString("{{ overrides.prefillReplicas }}"))
	irp.Spec.Roles[0].PodTemplate.Env = append(irp.Spec.Roles[0].PodTemplate.Env,
		aiv1alpha1.EnvVar{Name: "LAUNCHER", Value: ptrTo("{{ profile.vars.launcher }}")})
	irp.Spec.Roles[0].PodTemplate.Env = append(irp.Spec.Roles[0].PodTemplate.Env,
		aiv1alpha1.EnvVar{Name: testEnvModelPath, Value: ptrTo("{{ model.path }}")})
	irp.Spec.Roles[0].PodTemplate.Mounts = []aiv1alpha1.ModelMount{{Model: "main", At: testModelPath, ReadOnly: true}}
	return irp
}

// s3RenderProfile returns a mounts-free profile (S3 engines consume the model
// by URI, design §4.5) with one Deployment role referencing {{ model.path }}
// and — when credsEnv is set — {{ model.credentialsPath }}. Whether the
// referenced ModelVersion sets a credentialsRef is the test's choice.
func s3RenderProfile(name string, credsEnv bool) *aiv1alpha1.InferenceRuntimeProfile {
	irp := validRenderProfile(name)
	irp.Spec.Roles[0].PodTemplate.Mounts = nil
	envs := []aiv1alpha1.EnvVar{
		{Name: "LAUNCHER", Value: ptrTo("{{ profile.vars.launcher }}")},
		{Name: testEnvModelPath, Value: ptrTo("{{ model.path }}")},
	}
	if credsEnv {
		envs = append(envs, aiv1alpha1.EnvVar{Name: testCredentialsFileEnv, Value: ptrTo("{{ model.credentialsPath }}")})
	}
	irp.Spec.Roles[0].PodTemplate.Env = envs
	return irp
}

// patchStorageResolved patches StorageResolved=True on the named ModelVersion,
// the manual-testing phase of the storage-side integration (design §3.1).
func patchStorageResolved(name string) {
	Eventually(func() error {
		mv := &aiv1alpha1.ModelVersion{}
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, mv); err != nil {
			return err
		}
		meta.SetStatusCondition(&mv.Status.Conditions, metav1.Condition{
			Type:    aiv1alpha1.ConditionStorageResolved,
			Status:  metav1.ConditionTrue,
			Reason:  testStorageResolvedReason,
			Message: testStorageResolvedMessage,
		})
		return k8sClient.Status().Update(ctx, mv)
	}, "15s", "200ms").Should(Succeed())
}

// switchModelRef points the service at the named ModelVersion, retrying on
// status-write conflicts with the concurrent reconciles.
func switchModelRef(isvcName, modelRef string) {
	Eventually(func() error {
		got := &aiv1alpha1.InferenceService{}
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: isvcName, Namespace: testNamespace}, got); err != nil {
			return err
		}
		for role := range got.Spec.ModelRefs {
			got.Spec.ModelRefs[role] = modelRef
		}
		return k8sClient.Update(ctx, got)
	}, "15s", "200ms").Should(Succeed())
}

var _ = Describe("InferenceService controller", func() {
	BeforeEach(func() { ensureSystemNamespace() })

	Context("Resolved", func() {
		It("marks Resolved true and echoes profile and model", func() {
			irp := validResolveProfile("isvc-resolve-ok")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mv := validModelVersion("isvc-resolve-mv")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()

			isvc := validInferenceService("isvc-resolve-ok", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionResolved)).To(BeTrue())
				g.Expect(got.Status.Profile).ToNot(BeNil())
				g.Expect(got.Status.Profile.Name).To(Equal(irp.Name))
				g.Expect(got.Status.Model).To(Equal(&aiv1alpha1.ModelStatus{Name: "deepseek-v4-flash", Version: "w8a8-v1"}))
				g.Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))
			}, "15s", "200ms").Should(Succeed())
		})

		It("marks Resolved false with ProfileNotFound when the profile is missing", func() {
			mv := validModelVersion("isvc-resolve-nomv-profile")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()

			isvc := validInferenceService("isvc-resolve-noprofile", mv.Name)
			isvc.Spec.ProfileRef = "missing-profile"
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ProfileNotFound"))
				g.Expect(cond.Message).To(ContainSubstring("missing-profile"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("marks Resolved false with ModelNotFound when the model is missing", func() {
			irp := validResolveProfile("isvc-resolve-nomodel")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			isvc := validInferenceService("isvc-resolve-nomodel", "missing-model")
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ModelNotFound"))
				// The message names the role(s) whose entry is missing.
				g.Expect(cond.Message).To(ContainSubstring("router"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("marks Resolved false with ModelNotFound for a modelRef that is not a valid object name", func() {
			irp := validResolveProfile("isvc-modelrefs-invalid-name")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			isvc := validInferenceService("isvc-modelrefs-invalid-name", "Not_Valid_Name")
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ModelNotFound"))
				g.Expect(cond.Message).To(ContainSubstring("Not_Valid_Name"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("prefers ModelIncompatible over a storage failure in an earlier role", func() {
			// Role order must not let an earlier role's storage failure mask a
			// later role's model incompatibility: the documented reason priority
			// puts ModelIncompatible first.
			irp := perRoleModelProfile("isvc-priority", "w8a8")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			// prefill: S3 model while the role mounts it (storage failure).
			s3 := validModelVersion("isvc-priority-s3")
			s3.Spec.Storage = aiv1alpha1.ModelStorage{
				Strategy: aiv1alpha1.StorageStrategyS3,
				S3:       &aiv1alpha1.S3Storage{URI: "s3://bucket/model"},
			}
			// decode: a quantization the profile does not accept.
			w4 := modelVersionVariant("isvc-priority-w4", "deepseek-v4-flash", testQuantizationW4A8)
			for _, mv := range []*aiv1alpha1.ModelVersion{s3, w4} {
				Expect(k8sClient.Create(ctx, mv)).To(Succeed())
				defer func() { _ = k8sClient.Delete(ctx, mv) }()
			}

			isvc := validInferenceService("isvc-priority", s3.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.ModelRefs = map[string]string{testApplyPrefillRole: s3.Name, testApplyDecodeRole: w4.Name}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ModelIncompatible"))
				g.Expect(cond.Message).To(ContainSubstring(testApplyDecodeRole))
				g.Expect(cond.Message).To(ContainSubstring(s3.Name))
			}, "15s", "200ms").Should(Succeed())
		})

		It("marks Resolved false with ModelIncompatible on architecture or quantization mismatch", func() {
			irp := validResolveProfile("isvc-resolve-incompat")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mv := validModelVersion("isvc-resolve-incompat-mv")
			mv.Spec.Architecture = "llama3"
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()

			isvc := validInferenceService("isvc-resolve-incompat", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ModelIncompatible"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("resolves one model per role", func() {
			irp := perRoleModelProfile("isvc-per-role", testQuantizationW4A8, "w8a8")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mvA := modelVersionVariant("isvc-per-role-a", "deepseek-v4-flash", testQuantizationW4A8)
			mvB := modelVersionVariant("isvc-per-role-b", "deepseek-v4-flash", "w8a8")
			for _, mv := range []*aiv1alpha1.ModelVersion{mvA, mvB} {
				Expect(k8sClient.Create(ctx, mv)).To(Succeed())
				defer func() { _ = k8sClient.Delete(ctx, mv) }()
			}

			isvc := validInferenceService("isvc-per-role", mvA.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.ModelRefs = map[string]string{testApplyPrefillRole: mvA.Name, testApplyDecodeRole: mvB.Name}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionResolved)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())
		})

		It("marks Resolved false with ModelRefMismatch when a modelRefs key is not a profile role", func() {
			irp := perRoleModelProfile("isvc-modelrefs-unknown-role", "w8a8")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mv := validModelVersion("isvc-modelrefs-unknown-role-mv")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()

			isvc := validInferenceService("isvc-modelrefs-unknown-role", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.ModelRefs = map[string]string{testApplyPrefillRole: mv.Name, testApplyDecodeRole: mv.Name, "worker": mv.Name}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ModelRefMismatch"))
				g.Expect(cond.Message).To(ContainSubstring("worker"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("marks Resolved false with ModelRefMismatch when entries span different model families", func() {
			irp := perRoleModelProfile("isvc-modelrefs-family", "w8a8")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mvA := modelVersionVariant("isvc-modelrefs-family-a", "deepseek-v4-flash", "w8a8")
			mvB := modelVersionVariant("isvc-modelrefs-family-b", "qwen3", "w8a8")
			for _, mv := range []*aiv1alpha1.ModelVersion{mvA, mvB} {
				Expect(k8sClient.Create(ctx, mv)).To(Succeed())
				defer func() { _ = k8sClient.Delete(ctx, mv) }()
			}

			isvc := validInferenceService("isvc-modelrefs-family", mvA.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.ModelRefs = map[string]string{testApplyPrefillRole: mvA.Name, testApplyDecodeRole: mvB.Name}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ModelRefMismatch"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("marks Resolved false with ModelRefMismatch when a mounting role has no entry", func() {
			irp := perRoleModelProfile("isvc-modelrefs-missing-role", "w8a8")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mv := validModelVersion("isvc-modelrefs-missing-role-mv")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()

			isvc := validInferenceService("isvc-modelrefs-missing-role", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.ModelRefs = map[string]string{testApplyDecodeRole: mv.Name}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ModelRefMismatch"))
				g.Expect(cond.Message).To(ContainSubstring(testApplyPrefillRole))
			}, "15s", "200ms").Should(Succeed())
		})

		It("marks Resolved false with ModelIncompatible naming the failing role's model", func() {
			irp := perRoleModelProfile("isvc-modelrefs-incompat", "w8a8")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mvA := modelVersionVariant("isvc-modelrefs-incompat-a", "deepseek-v4-flash", "w8a8")
			mvB := modelVersionVariant("isvc-modelrefs-incompat-b", "deepseek-v4-flash", testQuantizationW4A8)
			for _, mv := range []*aiv1alpha1.ModelVersion{mvA, mvB} {
				Expect(k8sClient.Create(ctx, mv)).To(Succeed())
				defer func() { _ = k8sClient.Delete(ctx, mv) }()
			}

			isvc := validInferenceService("isvc-modelrefs-incompat", mvA.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.ModelRefs = map[string]string{testApplyPrefillRole: mvA.Name, testApplyDecodeRole: mvB.Name}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ModelIncompatible"))
				g.Expect(cond.Message).To(ContainSubstring(testApplyDecodeRole))
				g.Expect(cond.Message).To(ContainSubstring(mvB.Name))
			}, "15s", "200ms").Should(Succeed())
		})

		It("echoes the role model and clears the service-level model for heterogeneous services", func() {
			irp := perRoleModelProfile("status-role-model", testQuantizationW4A8, "w8a8")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mvA := modelVersionVariant("status-role-model-a", "deepseek-v4-flash", testQuantizationW4A8)
			mvB := modelVersionVariant("status-role-model-b", "deepseek-v4-flash", "w8a8")
			for _, mv := range []*aiv1alpha1.ModelVersion{mvA, mvB} {
				Expect(k8sClient.Create(ctx, mv)).To(Succeed())
				defer func() { _ = k8sClient.Delete(ctx, mv) }()
			}

			isvc := validInferenceService("status-role-model", mvA.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.ModelRefs = map[string]string{testApplyPrefillRole: mvA.Name, testApplyDecodeRole: mvB.Name}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			_, reconcileErr := reconcileISVC(ctx, isvc.Name)
			Expect(reconcileErr).NotTo(HaveOccurred(), "direct reconcile")

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionResolved)).To(BeTrue())
				// A heterogeneous service has no service-level model: the
				// per-role echo is the authority.
				g.Expect(got.Status.Model).To(BeNil())
				roles := map[string]string{}
				for _, role := range got.Status.Roles {
					roles[role.Name] = role.Model
				}
				g.Expect(roles[testApplyPrefillRole]).To(Equal(mvA.Name))
				g.Expect(roles[testApplyDecodeRole]).To(Equal(mvB.Name))
			}, "15s", "200ms").Should(Succeed())
		})

		It("keeps status.model empty when a heterogeneous entry is missing", func() {
			irp := perRoleModelProfile("status-partial-model", testQuantizationW4A8, "w8a8")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mvA := modelVersionVariant("status-partial-model-a", "deepseek-v4-flash", testQuantizationW4A8)
			mvB := modelVersionVariant("status-partial-model-b", "deepseek-v4-flash", "w8a8")
			for _, mv := range []*aiv1alpha1.ModelVersion{mvA, mvB} {
				Expect(k8sClient.Create(ctx, mv)).To(Succeed())
				defer func() { _ = k8sClient.Delete(ctx, mv) }()
			}

			isvc := validInferenceService("status-partial-model", mvA.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.ModelRefs = map[string]string{testApplyPrefillRole: mvA.Name, testApplyDecodeRole: mvB.Name}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionResolved)).To(BeTrue())
				g.Expect(got.Status.Model).To(BeNil())
			}, "15s", "200ms").Should(Succeed())

			Expect(k8sClient.Delete(ctx, mvB)).To(Succeed())

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ModelNotFound"))
				// The spec still names two distinct models: the surviving entry
				// must not become the service-level echo.
				g.Expect(got.Status.Model).To(BeNil())
			}, "15s", "200ms").Should(Succeed())
		})

		It("echoes each role's synced credentials source for heterogeneous S3 services", func() {
			irp := perRoleModelProfile("status-role-creds", testQuantizationW4A8, "w8a8")
			irp.Spec.Roles[0].PodTemplate.Mounts = nil
			irp.Spec.Roles[1].PodTemplate.Mounts = nil
			irp.Spec.Roles[0].PodTemplate.Env = append(irp.Spec.Roles[0].PodTemplate.Env,
				aiv1alpha1.EnvVar{Name: testCredentialsFileEnv, Value: ptrTo("{{ model.credentialsPath }}")})
			irp.Spec.Roles[1].PodTemplate.Env = append(irp.Spec.Roles[1].PodTemplate.Env,
				aiv1alpha1.EnvVar{Name: testCredentialsFileEnv, Value: ptrTo("{{ model.credentialsPath }}")})
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			sourceA := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "status-role-creds-src-a", Namespace: systemNamespace},
				Data:       map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("a")},
			}
			sourceB := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "status-role-creds-src-b", Namespace: systemNamespace},
				Data:       map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("b")},
			}
			for _, src := range []*corev1.Secret{sourceA, sourceB} {
				Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, src))).To(Succeed())
				defer func() { _ = k8sClient.Delete(ctx, src) }()
			}

			mvA := validS3ModelVersion("status-role-creds-a", sourceA.Name)
			mvA.Spec.Quantization = testQuantizationW4A8
			mvB := validS3ModelVersion("status-role-creds-b", sourceB.Name)
			mvB.Spec.Quantization = "w8a8"
			for _, mv := range []*aiv1alpha1.ModelVersion{mvA, mvB} {
				Expect(k8sClient.Create(ctx, mv)).To(Succeed())
				defer func() { _ = k8sClient.Delete(ctx, mv) }()
				patchStorageResolved(mv.Name)
			}

			isvc := validInferenceService("status-role-creds", mvA.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.ModelRefs = map[string]string{testApplyPrefillRole: mvA.Name, testApplyDecodeRole: mvB.Name}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			_, reconcileErr := reconcileISVC(ctx, isvc.Name)
			Expect(reconcileErr).NotTo(HaveOccurred(), "direct reconcile")

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)).To(BeTrue())
				// Heterogeneous: no service-level echo, so each role carries
				// the sync audit of its own model's credentials copy.
				g.Expect(got.Status.Model).To(BeNil())
				sources := map[string]string{}
				for _, role := range got.Status.Roles {
					if role.Credentials != nil {
						sources[role.Name] = role.Credentials.Source
					}
				}
				g.Expect(sources).To(Equal(map[string]string{
					testApplyPrefillRole: sourceA.Name,
					testApplyDecodeRole:  sourceB.Name,
				}))
				g.Expect(got.Status.CredentialsCopies).To(ConsistOf(
					aiv1alpha1.ModelCredentialsCopyStatus{Name: modelCredentialsSecretName(isvc.Name, mvA.Name, true), Source: sourceA.Name},
					aiv1alpha1.ModelCredentialsCopyStatus{Name: modelCredentialsSecretName(isvc.Name, mvB.Name, true), Source: sourceB.Name},
				))
			}, "15s", "200ms").Should(Succeed())
		})

		It("rolls out only the role whose model changed", func() {
			irp := perRoleModelProfile("rollout-role-model", testQuantizationW4A8, "w8a8", "int4")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mvA := modelVersionVariant("rollout-role-model-a", "deepseek-v4-flash", testQuantizationW4A8)
			mvA.Spec.Storage.HostPath.Path = "/workspace/models/a"
			mvB := modelVersionVariant("rollout-role-model-b", "deepseek-v4-flash", "w8a8")
			mvB.Spec.Storage.HostPath.Path = "/workspace/models/b"
			mvC := modelVersionVariant("rollout-role-model-c", "deepseek-v4-flash", "int4")
			mvC.Spec.Storage.HostPath.Path = "/workspace/models/c"
			for _, mv := range []*aiv1alpha1.ModelVersion{mvA, mvB, mvC} {
				Expect(k8sClient.Create(ctx, mv)).To(Succeed())
				defer func() { _ = k8sClient.Delete(ctx, mv) }()
			}

			isvc := validInferenceService("rollout-role-model", mvA.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.ModelRefs = map[string]string{testApplyPrefillRole: mvA.Name, testApplyDecodeRole: mvB.Name}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			hashOf := func(g Gomega, role string) string {
				dep := &appsv1.Deployment{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name + "-" + role, Namespace: testNamespace}, dep)).To(Succeed())
				return dep.Spec.Template.Annotations[templateHashAnnotationKey]
			}

			var prefillHash, decodeHash string
			Eventually(func(g Gomega) {
				prefillHash = hashOf(g, testApplyPrefillRole)
				decodeHash = hashOf(g, testApplyDecodeRole)
				g.Expect(prefillHash).NotTo(BeEmpty())
				g.Expect(decodeHash).NotTo(BeEmpty())
			}, "15s", "200ms").Should(Succeed())

			// Switch the prefill role to another model: only its pod template
			// carries that model's storage hash, so only prefill rolls.
			Eventually(func() error {
				got := &aiv1alpha1.InferenceService{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got); err != nil {
					return err
				}
				got.Spec.ModelRefs = map[string]string{testApplyPrefillRole: mvC.Name, testApplyDecodeRole: mvB.Name}
				return k8sClient.Update(ctx, got)
			}, "15s", "200ms").Should(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(hashOf(g, testApplyPrefillRole)).NotTo(Equal(prefillHash))
			}, "15s", "200ms").Should(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(hashOf(g, testApplyDecodeRole)).To(Equal(decodeHash))
			}, "15s", "200ms").Should(Succeed())
		})

		It("marks Resolved false with ModelStorageUnresolved when the Static model storage is not resolved", func() {
			irp := validResolveProfile("isvc-resolve-unresolved")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mv := validStaticModelVersion("isvc-resolve-unresolved-mv")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()

			isvc := validInferenceService("isvc-resolve-unresolved", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ModelStorageUnresolved"))
			}, "15s", "200ms").Should(Succeed())

			// The storage-side integration is manual in this phase: patch
			// StorageResolved=True (as an admin would) and the gate opens.
			Eventually(func() error {
				got := &aiv1alpha1.ModelVersion{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Name: mv.Name}, got); err != nil {
					return err
				}
				meta.SetStatusCondition(&got.Status.Conditions, metav1.Condition{
					Type:    aiv1alpha1.ConditionStorageResolved,
					Status:  metav1.ConditionTrue,
					Reason:  testStorageResolvedReason,
					Message: testStorageResolvedMessage,
				})
				return k8sClient.Status().Update(ctx, got)
			}, "15s", "200ms").Should(Succeed())

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionResolved)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())
		})

		It("reports AssetNotFound before ModelStorageUnresolved when both fail", func() {
			// Reason priority is the documented check order (design §3.3):
			// the asset check precedes the Static storage gate.
			irp := validResolveProfile("isvc-resolve-order")
			irp.Spec.Assets = []aiv1alpha1.Asset{
				{Name: testAssetName, ConfigMapRef: &aiv1alpha1.AssetConfigMapRef{Name: "isvc-resolve-order-missing-cm"}, EnvFrom: ptrTo(true)},
			}
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mv := validStaticModelVersion("isvc-resolve-order-mv")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()

			isvc := validInferenceService("isvc-resolve-order", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("AssetNotFound"))
				g.Expect(cond.Message).To(ContainSubstring("storage is not resolved"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("marks Resolved false with ModelStorageUnresolved until the S3 storage is resolved", func() {
			irp := s3RenderProfile("isvc-s3-resolve", false)
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: irp.Spec.Assets[0].ConfigMapRef.Name, Namespace: systemNamespace},
				Immutable:  ptrTo(true),
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cm) }()

			mv := validS3ModelVersion("isvc-s3-resolve-mv", "")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()

			isvc := validInferenceService("isvc-s3-resolve", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ModelStorageUnresolved"))
			}, "15s", "200ms").Should(Succeed())

			// The S3 existence checks are storage-side; patch StorageResolved=True
			// as an admin would (design §3.1) and the gate opens.
			Eventually(func() error {
				got := &aiv1alpha1.ModelVersion{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Name: mv.Name}, got); err != nil {
					return err
				}
				meta.SetStatusCondition(&got.Status.Conditions, metav1.Condition{
					Type:    aiv1alpha1.ConditionStorageResolved,
					Status:  metav1.ConditionTrue,
					Reason:  testStorageResolvedReason,
					Message: testStorageResolvedMessage,
				})
				return k8sClient.Status().Update(ctx, got)
			}, "15s", "200ms").Should(Succeed())

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionResolved)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())
		})

		It("marks Resolved false with ModelStorageIncompatible when the profile declares mounts with S3 storage", func() {
			// validRenderProfile's role declares mounts[] — the volume-consumption
			// contract, incompatible with an S3 engine that pulls by URI.
			irp := validRenderProfile("isvc-s3-incompat")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mv := validS3ModelVersion("isvc-s3-incompat-mv", "")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()

			isvc := validInferenceService("isvc-s3-incompat", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			// Reason priority: ModelStorageIncompatible precedes AssetNotFound
			// (the profile's asset source ConfigMap does not exist here) and
			// ModelStorageUnresolved (the S3 ModelVersion is unresolved) —
			// design §3.3 Resolved.
			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ModelStorageIncompatible"))
				g.Expect(cond.Message).To(ContainSubstring("mounts"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("marks Resolved false with AssetNotFound when a source ConfigMap is missing", func() {
			irp := validResolveProfile("isvc-resolve-noasset")
			irp.Spec.Assets = []aiv1alpha1.Asset{
				{Name: testAssetName, ConfigMapRef: &aiv1alpha1.AssetConfigMapRef{Name: "isvc-resolve-noasset-cm"}, EnvFrom: ptrTo(true)},
			}
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mv := validModelVersion("isvc-resolve-noasset-mv")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()

			isvc := validInferenceService("isvc-resolve-noasset", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("AssetNotFound"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("aggregates all failures in the message", func() {
			isvc := validInferenceService("isvc-resolve-aggregate", "missing-model")
			isvc.Spec.ProfileRef = "missing-profile"
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Reason).To(Equal("ProfileNotFound"))
				g.Expect(cond.Message).To(ContainSubstring("missing-profile"))
				g.Expect(cond.Message).To(ContainSubstring("missing-model"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("flips to false when the model version is deleted", func() {
			irp := validResolveProfile("isvc-resolve-del-mv")
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mv := validModelVersion("isvc-resolve-del-mv")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())

			isvc := validInferenceService("isvc-resolve-del-mv", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionResolved)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())

			Expect(k8sClient.Delete(ctx, mv)).To(Succeed())

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ModelNotFound"))
				// The echo must not linger from the previously resolved state.
				g.Expect(got.Status.Model).To(BeNil())
			}, "15s", "200ms").Should(Succeed())
		})

		It("flips to true when a source ConfigMap is created", func() {
			irp := validResolveProfile("isvc-resolve-late-cm")
			irp.Spec.Assets = []aiv1alpha1.Asset{
				{Name: testAssetName, ConfigMapRef: &aiv1alpha1.AssetConfigMapRef{Name: "isvc-resolve-late-cm"}, EnvFrom: ptrTo(true)},
			}
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()

			mv := validModelVersion("isvc-resolve-late-cm-mv")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()

			isvc := validInferenceService("isvc-resolve-late-cm", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionResolved)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			}, "15s", "200ms").Should(Succeed())

			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "isvc-resolve-late-cm", Namespace: systemNamespace},
				Immutable:  ptrTo(true),
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionResolved)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())
		})
	})

	Context("Rendered, revision and warnings", func() {
		createRenderBase := func(name string) (*aiv1alpha1.InferenceRuntimeProfile, *aiv1alpha1.ModelVersion) {
			irp := validRenderProfile(name)
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			mv := validModelVersion(name + "-mv")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-cm", Namespace: systemNamespace},
				Immutable:  ptrTo(true),
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			// The IRP controller writes status on the profile and source
			// ConfigMap creates, bumping the resourceVersion. Wait for the
			// status to settle, then re-read, so the tests' later spec updates
			// are valid optimistic-concurrency updates.
			settled := &aiv1alpha1.InferenceRuntimeProfile{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, settled)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(settled.Status.Conditions, aiv1alpha1.ConditionAssetsResolved)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())
			return settled, mv
		}

		createRenderISVC := func(name string, irp *aiv1alpha1.InferenceRuntimeProfile, mv *aiv1alpha1.ModelVersion) {
			isvc := validInferenceService(name, mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.Overrides = map[string]apiextensionsv1.JSON{testOverridePrefillReplicas: {Raw: []byte("2")}}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		}

		It("marks Rendered true and stores the revision", func() {
			irp, mv := createRenderBase("isvc-render-ok")
			defer func() {
				_ = k8sClient.Delete(ctx, irp)
				_ = k8sClient.Delete(ctx, mv)
			}()
			createRenderISVC("isvc-render-ok", irp, mv)
			defer func() {
				_ = k8sClient.Delete(ctx, &aiv1alpha1.InferenceService{ObjectMeta: metav1.ObjectMeta{Name: "isvc-render-ok", Namespace: testNamespace}})
			}()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "isvc-render-ok", Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionRendered)).To(BeTrue())
				g.Expect(got.Status.Profile).ToNot(BeNil())
				g.Expect(got.Status.Profile.Revision).To(HavePrefix("sha256:"))
				drifted := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionProfileDrifted)
				g.Expect(drifted).ToNot(BeNil())
				g.Expect(drifted.Status).To(Equal(metav1.ConditionFalse))
				deprecated := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionProfileDeprecated)
				g.Expect(deprecated).ToNot(BeNil())
				g.Expect(deprecated.Status).To(Equal(metav1.ConditionFalse))
				customized := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionCustomized)
				g.Expect(customized).ToNot(BeNil())
				g.Expect(customized.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(customized.Reason).To(Equal("NoUserEnvironment"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("rejects an unknown override key", func() {
			irp, mv := createRenderBase("isvc-render-unknown-ov")
			defer func() {
				_ = k8sClient.Delete(ctx, irp)
				_ = k8sClient.Delete(ctx, mv)
			}()
			isvc := validInferenceService("isvc-render-unknown-ov", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.Overrides = map[string]apiextensionsv1.JSON{"bogus": {Raw: []byte("1")}}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionRendered)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("UnknownOverride"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("rejects an invalid override value (enum violation)", func() {
			irp, mv := createRenderBase("isvc-render-invalid-ov")
			defer func() {
				_ = k8sClient.Delete(ctx, irp)
				_ = k8sClient.Delete(ctx, mv)
			}()
			isvc := validInferenceService("isvc-render-invalid-ov", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.Overrides = map[string]apiextensionsv1.JSON{testOverrideMode: {Raw: []byte(`"fast"`)}}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionRendered)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("InvalidOverride"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("rejects unknown placeholders", func() {
			irp, mv := createRenderBase("isvc-render-unknown-ph")
			defer func() {
				_ = k8sClient.Delete(ctx, irp)
				_ = k8sClient.Delete(ctx, mv)
			}()
			isvc := validInferenceService("isvc-render-unknown-ph", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			irp.Spec.Roles[0].PodTemplate.Env = append(irp.Spec.Roles[0].PodTemplate.Env,
				aiv1alpha1.EnvVar{Name: "BAD", Value: ptrTo("{{ bogus.x }}")})
			Expect(k8sClient.Update(ctx, irp)).To(Succeed())
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionRendered)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("UnknownPlaceholder"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("rejects model.path in a role without a model mount", func() {
			irp, mv := createRenderBase("isvc-render-nomount")
			defer func() {
				_ = k8sClient.Delete(ctx, irp)
				_ = k8sClient.Delete(ctx, mv)
			}()
			irp.Spec.Roles[0].PodTemplate.Mounts = nil
			Expect(k8sClient.Update(ctx, irp)).To(Succeed())
			isvc := validInferenceService("isvc-render-nomount", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionRendered)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ModelNotMounted"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("marks Rendered false with ModelCredentialsUnresolved when credentials are referenced but not configured", func() {
			irp := s3RenderProfile("isvc-s3-creds-missing", true) // env references {{ model.credentialsPath }}
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: irp.Spec.Assets[0].ConfigMapRef.Name, Namespace: systemNamespace},
				Immutable:  ptrTo(true),
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cm) }()

			// The S3 ModelVersion resolves storage manually but sets no
			// credentialsRef; the render gate must reject the reference.
			mv := validS3ModelVersion("isvc-s3-creds-missing-mv", "")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()
			Eventually(func() error {
				got := &aiv1alpha1.ModelVersion{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Name: mv.Name}, got); err != nil {
					return err
				}
				meta.SetStatusCondition(&got.Status.Conditions, metav1.Condition{
					Type:    aiv1alpha1.ConditionStorageResolved,
					Status:  metav1.ConditionTrue,
					Reason:  testStorageResolvedReason,
					Message: testStorageResolvedMessage,
				})
				return k8sClient.Status().Update(ctx, got)
			}, "15s", "200ms").Should(Succeed())

			isvc := validInferenceService("isvc-s3-creds-missing", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionRendered)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("ModelCredentialsUnresolved"))
				g.Expect(cond.Message).To(ContainSubstring("storage.s3.credentialsRef"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("flags ProfileDeprecated for a deprecated profile", func() {
			irp, mv := createRenderBase("isvc-render-deprecated")
			defer func() {
				_ = k8sClient.Delete(ctx, irp)
				_ = k8sClient.Delete(ctx, mv)
			}()
			irp.Labels = map[string]string{deprecatedLabelKey: "true"}
			Expect(k8sClient.Update(ctx, irp)).To(Succeed())
			isvc := validInferenceService("isvc-render-deprecated", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionProfileDeprecated)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())
		})

		It("flags ProfileDrifted when the profile is recreated with breaking content, then clears", func() {
			irp, mv := createRenderBase("isvc-render-drift")
			defer func() {
				_ = k8sClient.Delete(ctx, irp)
				_ = k8sClient.Delete(ctx, mv)
			}()
			isvc := validInferenceService("isvc-render-drift", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionRendered)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())

			// Recreate the profile with a different vars map: the template
			// references {{ profile.vars.launcher }} which no longer exists.
			Expect(k8sClient.Delete(ctx, irp)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, client.ObjectKey{Name: irp.Name}, &aiv1alpha1.InferenceRuntimeProfile{})
				return apierrors.IsNotFound(err)
			}, "15s", "200ms").Should(BeTrue())
			irp2 := validRenderProfile("isvc-render-drift")
			irp2.Spec.Vars = map[string]string{"other": "x"}
			Expect(k8sClient.Create(ctx, irp2)).To(Succeed())

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionRendered)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionProfileDrifted)).To(BeTrue())
				// The last adopted revision is preserved while the render is
				// broken: ProfileDrifted compares the current hash against it.
				g.Expect(got.Status.Profile).ToNot(BeNil())
				g.Expect(got.Status.Profile.Revision).To(HavePrefix("sha256:"))
			}, "15s", "200ms").Should(Succeed())

			// Restore the launcher var: the render succeeds again, the revision
			// is updated and the drift clears. envtest runs no VAP, so the spec
			// update (rejected in production by immutability) is allowed here —
			// exactly what the recreation scenario needs.
			current := &aiv1alpha1.InferenceRuntimeProfile{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: irp.Name}, current)).To(Succeed())
			current.Spec.Vars = map[string]string{"launcher": testLauncher}
			Expect(k8sClient.Update(ctx, current)).To(Succeed())
			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionRendered)).To(BeTrue())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionProfileDrifted)).To(BeFalse())
			}, "15s", "200ms").Should(Succeed())
		})

		It("does not flag ProfileDrifted when the profileRef switches", func() {
			irpA, mvA := createRenderBase("isvc-render-switch-a")
			defer func() {
				_ = k8sClient.Delete(ctx, irpA)
				_ = k8sClient.Delete(ctx, mvA)
			}()
			irpB, mvB := createRenderBase("isvc-render-switch-b")
			defer func() {
				_ = k8sClient.Delete(ctx, irpB)
				_ = k8sClient.Delete(ctx, mvB)
			}()

			isvc := validInferenceService("isvc-render-switch", mvA.Name)
			isvc.Spec.ProfileRef = irpA.Name
			isvc.Spec.Overrides = map[string]apiextensionsv1.JSON{testOverridePrefillReplicas: {Raw: []byte("2")}}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionRendered)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())

			// Switch to a different profile: its hash must not be compared
			// against the previous profile's revision.
			current := &aiv1alpha1.InferenceService{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, current)).To(Succeed())
			current.Spec.ProfileRef = irpB.Name
			Expect(k8sClient.Update(ctx, current)).To(Succeed())

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionRendered)).To(BeTrue())
				drifted := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionProfileDrifted)
				g.Expect(drifted).ToNot(BeNil())
				g.Expect(drifted.Status).To(Equal(metav1.ConditionFalse))
			}, "15s", "200ms").Should(Succeed())
		})

		It("does not flag ProfileDrifted when an override changes", func() {
			name := "isvc-render-ov-change"
			irp, mv := createRenderBase(name)
			defer func() {
				_ = k8sClient.Delete(ctx, irp)
				_ = k8sClient.Delete(ctx, mv)
			}()
			createRenderISVC(name, irp, mv)
			defer func() {
				_ = k8sClient.Delete(ctx, &aiv1alpha1.InferenceService{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}})
			}()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionRendered)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())

			// The revision hashes profile and asset content only, so an
			// override change must neither alter it nor flag drift.
			current := &aiv1alpha1.InferenceService{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, current)).To(Succeed())
			current.Spec.Overrides = map[string]apiextensionsv1.JSON{testOverridePrefillReplicas: {Raw: []byte("5")}}
			Expect(k8sClient.Update(ctx, current)).To(Succeed())

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				drifted := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionProfileDrifted)
				g.Expect(drifted).ToNot(BeNil())
				g.Expect(drifted.Status).To(Equal(metav1.ConditionFalse))
			}, "15s", "200ms").Should(Succeed())
		})

		It("sets Customized true when spec.env is set", func() {
			irp, mv := createRenderBase("isvc-env-customized")
			defer func() { _ = k8sClient.Delete(ctx, irp); _ = k8sClient.Delete(ctx, mv) }()

			isvc := validInferenceService("isvc-env-customized", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.Env = []aiv1alpha1.UserEnvVar{{Name: "MC_GID_INDEX", Value: "3", Roles: []string{testApplyRouterRole}}}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionCustomized)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(cond.Reason).To(Equal("UserEnvironment"))
				g.Expect(cond.Message).To(ContainSubstring("MC_GID_INDEX (router)"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("rejects an env entry naming a role the profile does not declare", func() {
			irp, mv := createRenderBase("isvc-env-unknown-role")
			defer func() { _ = k8sClient.Delete(ctx, irp); _ = k8sClient.Delete(ctx, mv) }()

			isvc := validInferenceService("isvc-env-unknown-role", mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.Env = []aiv1alpha1.UserEnvVar{{Name: "A", Value: "1", Roles: []string{testApplyDecodeRole}}}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionRendered)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("UnknownEnvRole"))
				g.Expect(cond.Message).To(ContainSubstring(testApplyDecodeRole))
			}, "15s", "200ms").Should(Succeed())
		})

		It("applies spec.env to the role workload and rolls on change", func() {
			name := "isvc-env-apply"
			irp, mv := createRenderBase(name)
			defer func() { _ = k8sClient.Delete(ctx, irp); _ = k8sClient.Delete(ctx, mv) }()

			isvc := validInferenceService(name, mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.Env = []aiv1alpha1.UserEnvVar{{Name: "MC_GID_INDEX", Value: "3", Roles: []string{testApplyRouterRole}}}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			getDeployment := func(g Gomega) *appsv1.Deployment {
				d := &appsv1.Deployment{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-router", Namespace: testNamespace}, d)).To(Succeed())
				return d
			}
			containerEnv := func(d *appsv1.Deployment, envName string) (string, bool) {
				for _, e := range d.Spec.Template.Spec.Containers[0].Env {
					if e.Name == envName {
						return e.Value, true
					}
				}
				return "", false
			}

			var hash1, rev1 string
			Eventually(func(g Gomega) {
				d := getDeployment(g)
				value, ok := containerEnv(d, "MC_GID_INDEX")
				g.Expect(ok).To(BeTrue())
				g.Expect(value).To(Equal("3"))
				hash1 = d.Spec.Template.Annotations[templateHashAnnotationKey]
				g.Expect(hash1).ToNot(BeEmpty())

				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(got.Status.Profile).ToNot(BeNil())
				rev1 = got.Status.Profile.Revision
				g.Expect(rev1).ToNot(BeEmpty())
			}, "15s", "200ms").Should(Succeed())

			Eventually(func() error {
				current := &aiv1alpha1.InferenceService{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, current); err != nil {
					return err
				}
				current.Spec.Env[0].Value = "4"
				return k8sClient.Update(ctx, current)
			}, "15s", "200ms").Should(Succeed())

			var hash2 string
			Eventually(func(g Gomega) {
				d := getDeployment(g)
				value, ok := containerEnv(d, "MC_GID_INDEX")
				g.Expect(ok).To(BeTrue())
				g.Expect(value).To(Equal("4"))
				hash2 = d.Spec.Template.Annotations[templateHashAnnotationKey]
				g.Expect(hash2).ToNot(Equal(hash1))
			}, "15s", "200ms").Should(Succeed())

			Eventually(func() error {
				current := &aiv1alpha1.InferenceService{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, current); err != nil {
					return err
				}
				current.Spec.Env = nil
				return k8sClient.Update(ctx, current)
			}, "15s", "200ms").Should(Succeed())

			Eventually(func(g Gomega) {
				d := getDeployment(g)
				_, ok := containerEnv(d, "MC_GID_INDEX")
				g.Expect(ok).To(BeFalse())
				hash3 := d.Spec.Template.Annotations[templateHashAnnotationKey]
				g.Expect(hash3).ToNot(Equal(hash2))
			}, "15s", "200ms").Should(Succeed())

			got := &aiv1alpha1.InferenceService{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
			Expect(got.Status.Profile).ToNot(BeNil())
			Expect(got.Status.Profile.Revision).To(Equal(rev1))
		})
	})

	Context("Provisioned", func() {
		// provisionBase creates the render profile (one EnvFrom asset
		// "bootstrap"), the model version and the isvc; returns the isvc name.
		provisionBase := func(name string) string {
			irp := validRenderProfile(name)
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			mv := validModelVersion(name + "-mv")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			// The source CM is mutable in the fixture so the update spec can
			// change its data; production source CMs are immutable (enforced by
			// the apiserver), where a changed source is delete + recreate.
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-cm", Namespace: systemNamespace},
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			isvc := validInferenceService(name, mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			return isvc.Name
		}

		// dropProfileAssets clears the profile's assets, retrying when the
		// runtime-profile controller's concurrent status write 409s the update:
		// fetch-then-update is a race, since the controller bumps the
		// resourceVersion between the test's Get and Update.
		dropProfileAssets := func(name string) {
			Eventually(func(g Gomega) {
				irp := &aiv1alpha1.InferenceRuntimeProfile{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, irp)).To(Succeed())
				irp.Spec.Assets = nil
				g.Expect(k8sClient.Update(ctx, irp)).To(Succeed())
			}, "10s", "100ms").Should(Succeed())
		}

		It("creates the asset ConfigMap copy with labels, annotations and ownerRef", func() {
			name := provisionBase("isvc-provision-cm")
			defer func() {
				_ = k8sClient.Delete(ctx, &aiv1alpha1.InferenceService{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}})
			}()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)).To(BeTrue())
				g.Expect(got.Status.Assets).To(HaveLen(1))
				g.Expect(got.Status.Assets[0].Name).To(Equal(testAssetName))
				g.Expect(got.Status.Assets[0].Source).To(Equal(name + "-cm"))
				g.Expect(got.Status.Assets[0].Hash).To(HavePrefix("sha256:"))
			}, "15s", "200ms").Should(Succeed())

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testAssetName, Namespace: testNamespace}, cm)).To(Succeed())
			Expect(cm.Data).To(Equal(map[string]string{testConfigMapDataKey: testConfigMapDataValue}))
			Expect(cm.Labels[inferenceServiceLabelKey]).To(Equal(name))
			Expect(cm.Labels[assetLabelKey]).To(Equal(testAssetName))
			Expect(cm.Labels[managedByLabelKey]).To(Equal(managedByValue))
			Expect(cm.Annotations[assetSourceAnnotationKey]).To(Equal(name + "-cm"))
			Expect(cm.Annotations[assetHashAnnotationKey]).To(HavePrefix("sha256:"))
			Expect(cm.OwnerReferences).To(ContainElement(HaveField("Kind", "InferenceService")))
		})

		It("updates the asset ConfigMap when the rendered data changes", func() {
			name := provisionBase("isvc-provision-update")
			defer func() {
				_ = k8sClient.Delete(ctx, &aiv1alpha1.InferenceService{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}})
			}()

			// Wait until the copy exists, then change the source CM data.
			Eventually(func(g Gomega) {
				cm := &corev1.ConfigMap{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testAssetName, Namespace: testNamespace}, cm)).To(Succeed())
			}, "15s", "200ms").Should(Succeed())

			src := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-cm", Namespace: systemNamespace}, src)).To(Succeed())
			src.Data = map[string]string{testConfigMapDataKey: "changed"}
			Expect(k8sClient.Update(ctx, src)).To(Succeed())

			Eventually(func(g Gomega) {
				cm := &corev1.ConfigMap{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testAssetName, Namespace: testNamespace}, cm)).To(Succeed())
				g.Expect(cm.Data).To(Equal(map[string]string{testConfigMapDataKey: "changed"}))
			}, "15s", "200ms").Should(Succeed())
		})

		It("repairs an externally edited asset ConfigMap", func() {
			name := provisionBase("isvc-provision-repair")
			defer func() {
				_ = k8sClient.Delete(ctx, &aiv1alpha1.InferenceService{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}})
			}()

			Eventually(func(g Gomega) {
				cm := &corev1.ConfigMap{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testAssetName, Namespace: testNamespace}, cm)).To(Succeed())
			}, "15s", "200ms").Should(Succeed())

			// Edit the copy's data in place, leaving the hash annotation
			// untouched: the update decision must compare the actual data.
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testAssetName, Namespace: testNamespace}, cm)).To(Succeed())
			cm.Data = map[string]string{testConfigMapDataKey: "tampered"}
			Expect(k8sClient.Update(ctx, cm)).To(Succeed())

			Eventually(func(g Gomega) {
				got := &corev1.ConfigMap{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testAssetName, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(got.Data).To(Equal(map[string]string{testConfigMapDataKey: testConfigMapDataValue}))
				g.Expect(got.Annotations[assetHashAnnotationKey]).To(Equal(assetDataHash(got.Data)))
			}, "15s", "200ms").Should(Succeed())
		})

		It("deletes the orphaned asset ConfigMap when the profile drops the asset", func() {
			name := provisionBase("isvc-provision-cleanup")
			defer func() {
				_ = k8sClient.Delete(ctx, &aiv1alpha1.InferenceService{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}})
			}()

			Eventually(func(g Gomega) {
				cm := &corev1.ConfigMap{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testAssetName, Namespace: testNamespace}, cm)).To(Succeed())
			}, "15s", "200ms").Should(Succeed())

			// Recreate the profile with the same name but no assets (envtest
			// has no VAP, so the update is allowed; in production this is
			// delete + recreate, which is equivalent for the controller).
			dropProfileAssets(name)

			Eventually(func() bool {
				err := k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testAssetName, Namespace: testNamespace}, &corev1.ConfigMap{})
				return apierrors.IsNotFound(err)
			}, "15s", "200ms").Should(BeTrue())
		})

		It("does not delete a foreign ConfigMap with matching labels", func() {
			name := provisionBase("isvc-provision-foreign")
			defer func() {
				_ = k8sClient.Delete(ctx, &aiv1alpha1.InferenceService{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}})
			}()

			Eventually(func(g Gomega) {
				cm := &corev1.ConfigMap{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testAssetName, Namespace: testNamespace}, cm)).To(Succeed())
			}, "15s", "200ms").Should(Succeed())

			// A ConfigMap in the service namespace carrying the service and
			// managed-by labels but no ownerRef (chart, backup/restore tool)
			// must survive cleanup: the design-mandated predicate is ownerRef
			// pointing at this service AND the managed-by label.
			foreign := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name + "-foreign",
					Namespace: testNamespace,
					Labels: map[string]string{
						inferenceServiceLabelKey: name,
						managedByLabelKey:        managedByValue,
						assetLabelKey:            "foreign-asset",
					},
				},
				Data: map[string]string{testForeignDataKey: "data"},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, foreign) }()

			// Drop the asset so cleanup has an orphan to chase: the owned copy
			// must be deleted, the foreign ConfigMap must stay.
			dropProfileAssets(name)

			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testAssetName, Namespace: testNamespace}, &corev1.ConfigMap{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
				got := &corev1.ConfigMap{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-foreign", Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(got.Data).To(Equal(map[string]string{testForeignDataKey: "data"}))
			}, "15s", "200ms").Should(Succeed())
		})

		It("rebuilds a deleted asset ConfigMap", func() {
			name := provisionBase("isvc-provision-rebuild")
			defer func() {
				_ = k8sClient.Delete(ctx, &aiv1alpha1.InferenceService{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}})
			}()

			Eventually(func(g Gomega) {
				cm := &corev1.ConfigMap{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testAssetName, Namespace: testNamespace}, cm)).To(Succeed())
			}, "15s", "200ms").Should(Succeed())

			Expect(k8sClient.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name + "-" + testAssetName, Namespace: testNamespace}})).To(Succeed())

			Eventually(func(g Gomega) {
				cm := &corev1.ConfigMap{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testAssetName, Namespace: testNamespace}, cm)).To(Succeed())
				g.Expect(cm.Data).To(Equal(map[string]string{testConfigMapDataKey: testConfigMapDataValue}))
			}, "15s", "200ms").Should(Succeed())
		})

		It("does not provision assets when the render fails", func() {
			name := "isvc-provision-gate"
			irp := validRenderProfile(name)
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			mv := validModelVersion(name + "-mv")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-cm", Namespace: systemNamespace},
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			isvc := validInferenceService(name, mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			isvc.Spec.Overrides = map[string]apiextensionsv1.JSON{testOverrideMode: {Raw: []byte(`"fast"`)}}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, isvc)
			}()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionRendered)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("InvalidOverride"))
				// The render failed: Provisioned must not be claimed, and no
				// asset ConfigMap copy may exist.
				g.Expect(meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)).To(BeNil())
			}, "15s", "200ms").Should(Succeed())

			err := k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testAssetName, Namespace: testNamespace}, &corev1.ConfigMap{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("creates the model PVC for Dynamic storage", func() {
			name := "isvc-provision-pvc"
			irp := validRenderProfile(name)
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-cm", Namespace: systemNamespace},
				Immutable:  ptrTo(true),
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			mv := validDynamicModelVersion(name+"-mv", "standard")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			isvc := validInferenceService(name, mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, isvc)
				_ = k8sClient.Delete(ctx, mv)
				_ = k8sClient.Delete(ctx, irp)
			}()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())

			pvc := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main", Namespace: testNamespace}, pvc)).To(Succeed())
			Expect(pvc.Spec.AccessModes).To(Equal([]corev1.PersistentVolumeAccessMode{corev1.ReadOnlyMany}))
			Expect(pvc.Spec.StorageClassName).To(Equal(ptrTo("standard")))
			Expect(pvc.Spec.Resources.Requests.Storage().String()).To(Equal("320Gi"))
			Expect(pvc.Labels[modelLabelKey]).To(Equal("main"))
			Expect(pvc.Labels[managedByLabelKey]).To(Equal(managedByValue))
			Expect(pvc.OwnerReferences).To(ContainElement(HaveField("Kind", "InferenceService")))
		})

		It("fails with StorageIdentityChanged when a modelRef switch changes the Dynamic storage class", func() {
			name := "isvc-pvc-sc-switch"
			irp := validRenderProfile(name)
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-cm", Namespace: systemNamespace},
				Immutable:  ptrTo(true),
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			mvA := validDynamicModelVersion(name+"-mv-a", "standard")
			Expect(k8sClient.Create(ctx, mvA)).To(Succeed())
			mvB := validDynamicModelVersion(name+"-mv-b", "other-sc")
			Expect(k8sClient.Create(ctx, mvB)).To(Succeed())
			isvc := validInferenceService(name, mvA.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, isvc)
				_ = k8sClient.Delete(ctx, mvB)
				_ = k8sClient.Delete(ctx, mvA)
				_ = k8sClient.Delete(ctx, irp)
			}()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())

			// Switch to a ModelVersion of a different storage class: the owned
			// claim's identity no longer matches and must not be silently reused
			// — new pods would mount the previous model's volume.
			switchModelRef(name, mvB.Name)

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("StorageIdentityChanged"))
				g.Expect(cond.Message).To(ContainSubstring("other-sc"))
			}, "15s", "200ms").Should(Succeed())

			pvc := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main", Namespace: testNamespace}, pvc)).To(Succeed())
			Expect(pvc.Spec.StorageClassName).To(Equal(ptrTo("standard")))
			Expect(pvc.Spec.Selector).To(BeNil())
		})

		It("fails with StorageIdentityChanged when a modelRef switch changes the Static storage unit", func() {
			name := "isvc-pvc-static-switch"
			irp := validRenderProfile(name)
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-cm", Namespace: systemNamespace},
				Immutable:  ptrTo(true),
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			mvA := validStaticModelVersion(name + "-mv-a")
			Expect(k8sClient.Create(ctx, mvA)).To(Succeed())
			patchStorageResolved(mvA.Name)
			mvB := validStaticModelVersion(name + "-mv-b")
			Expect(k8sClient.Create(ctx, mvB)).To(Succeed())
			patchStorageResolved(mvB.Name)
			isvc := validInferenceService(name, mvA.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, isvc)
				_ = k8sClient.Delete(ctx, mvB)
				_ = k8sClient.Delete(ctx, mvA)
				_ = k8sClient.Delete(ctx, irp)
			}()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())

			// Switch to a ModelVersion of a different storage unit: the old
			// selector still points at the previous ModelVersion's PV, so the
			// claim must not be reused — it would mount the old model data.
			switchModelRef(name, mvB.Name)

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("StorageIdentityChanged"))
			}, "15s", "200ms").Should(Succeed())

			pvc := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main", Namespace: testNamespace}, pvc)).To(Succeed())
			Expect(pvc.Spec.Selector).ToNot(BeNil())
			Expect(pvc.Spec.Selector.MatchLabels).To(Equal(map[string]string{modelVersionLabelKey: mvA.Name}))
		})

		It("keeps the model PVC when a modelRef switch only changes the Dynamic subPath", func() {
			name := "isvc-pvc-subpath-switch"
			irp := validRenderProfile(name)
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-cm", Namespace: systemNamespace},
				Immutable:  ptrTo(true),
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			mvA := validDynamicModelVersion(name+"-mv-a", "standard")
			Expect(k8sClient.Create(ctx, mvA)).To(Succeed())
			mvB := validDynamicModelVersion(name+"-mv-b", "standard")
			mvB.Spec.Storage.Dynamic.SubPath = "models/deepseek-v4-flash/fp8-v2"
			Expect(k8sClient.Create(ctx, mvB)).To(Succeed())
			isvc := validInferenceService(name, mvA.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, isvc)
				_ = k8sClient.Delete(ctx, mvB)
				_ = k8sClient.Delete(ctx, mvA)
				_ = k8sClient.Delete(ctx, irp)
			}()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())

			pvc := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main", Namespace: testNamespace}, pvc)).To(Succeed())
			claimUID := pvc.UID

			// subPath lives in the volumeMount of the pod template, not in the
			// claim: a same-class switch only needs the template roll, the claim
			// identity is unchanged and is retained (design §5.1).
			switchModelRef(name, mvB.Name)

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			}, "15s", "200ms").Should(Succeed())

			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main", Namespace: testNamespace}, pvc)).To(Succeed())
			Expect(pvc.UID).To(Equal(claimUID))
			Expect(pvc.Spec.StorageClassName).To(Equal(ptrTo("standard")))
		})

		It("creates the model PVC with a selector for Static storage", func() {
			name := "isvc-provision-static"
			irp := validRenderProfile(name)
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-cm", Namespace: systemNamespace},
				Immutable:  ptrTo(true),
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			mv := validStaticModelVersion(name + "-mv")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			isvc := validInferenceService(name, mv.Name)
			isvc.Spec.ProfileRef = irp.Name

			// Static storage resolves via the storage-side integration; patch
			// it manually as an admin would (design §3.1).
			Eventually(func() error {
				got := &aiv1alpha1.ModelVersion{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Name: mv.Name}, got); err != nil {
					return err
				}
				meta.SetStatusCondition(&got.Status.Conditions, metav1.Condition{
					Type:    aiv1alpha1.ConditionStorageResolved,
					Status:  metav1.ConditionTrue,
					Reason:  testStorageResolvedReason,
					Message: testStorageResolvedMessage,
				})
				return k8sClient.Status().Update(ctx, got)
			}, "15s", "200ms").Should(Succeed())

			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, isvc)
				_ = k8sClient.Delete(ctx, mv)
				_ = k8sClient.Delete(ctx, irp)
			}()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())

			pvc := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main", Namespace: testNamespace}, pvc)).To(Succeed())
			Expect(pvc.Spec.AccessModes).To(Equal([]corev1.PersistentVolumeAccessMode{corev1.ReadOnlyMany}))
			Expect(pvc.Spec.StorageClassName).To(Equal(ptrTo("cephfs-model-static")))
			Expect(pvc.Spec.Selector).NotTo(BeNil())
			Expect(pvc.Spec.Selector.MatchLabels).To(Equal(map[string]string{modelVersionLabelKey: mv.Name}))
			Expect(pvc.OwnerReferences).To(ContainElement(HaveField("Kind", "InferenceService")))
		})

		It("provisions the S3 credentials copy and re-syncs it on rotation", func() {
			name := "isvc-s3-credentials"
			irp := s3RenderProfile(name, true)
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-cm", Namespace: systemNamespace},
				Immutable:  ptrTo(true),
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cm) }()
			source := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "s3-model-registry-ro", Namespace: systemNamespace},
				Type:       corev1.SecretTypeOpaque,
				Data: map[string][]byte{
					aiv1alpha1.ModelCredentialsKey: []byte("first-credentials"),
				},
			}
			Expect(k8sClient.Create(ctx, source)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, source) }()

			mv := validS3ModelVersion(name+"-mv", source.Name)
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()
			// Static/S3 resolve via the storage-side integration; patch it
			// manually as an admin would (design §3.1).
			Eventually(func() error {
				got := &aiv1alpha1.ModelVersion{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Name: mv.Name}, got); err != nil {
					return err
				}
				meta.SetStatusCondition(&got.Status.Conditions, metav1.Condition{
					Type:    aiv1alpha1.ConditionStorageResolved,
					Status:  metav1.ConditionTrue,
					Reason:  testStorageResolvedReason,
					Message: testStorageResolvedMessage,
				})
				return k8sClient.Status().Update(ctx, got)
			}, "15s", "200ms").Should(Succeed())

			isvc := validInferenceService(name, mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())

			// The credentials copy exists with the source content, labels,
			// ownerRef and the source-version annotations.
			copyName := name + "-model-main-credentials"
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: source.Name, Namespace: systemNamespace}, source)).To(Succeed())
			copy := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: copyName, Namespace: testNamespace}, copy)).To(Succeed())
			Expect(copy.Data).To(Equal(source.Data))
			Expect(copy.Type).To(Equal(corev1.SecretTypeOpaque))
			Expect(copy.Labels).To(HaveKeyWithValue(inferenceServiceLabelKey, name))
			Expect(copy.Labels).To(HaveKeyWithValue(modelLabelKey, modelKeyMain))
			Expect(copy.OwnerReferences).To(ContainElement(HaveField("Kind", "InferenceService")))
			Expect(copy.Annotations[credentialsSourceAnnotationKey]).To(Equal(source.Name))
			Expect(copy.Annotations[credentialsVersionAnnotationKey]).To(Equal(source.ResourceVersion))

			// The role that referenced {{ model.credentialsPath }} got the
			// single-file credentials volume; {{ model.path }} resolved to the uri.
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-router", Namespace: testNamespace}, dep)).To(Succeed())
			var vol *corev1.Volume
			for i := range dep.Spec.Template.Spec.Volumes {
				if dep.Spec.Template.Spec.Volumes[i].Name == aiv1alpha1.ModelCredentialsVolumeName {
					vol = &dep.Spec.Template.Spec.Volumes[i]
				}
			}
			Expect(vol).ToNot(BeNil())
			Expect(vol.Secret.SecretName).To(Equal(copyName))
			Expect(vol.Secret.Items).To(Equal([]corev1.KeyToPath{{Key: aiv1alpha1.ModelCredentialsKey, Path: aiv1alpha1.ModelCredentialsFile}}))
			Expect(vol.Secret.DefaultMode).To(Equal(ptrTo(int32(0444))))
			Expect(dep.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(
				corev1.VolumeMount{Name: aiv1alpha1.ModelCredentialsVolumeName, MountPath: aiv1alpha1.ModelCredentialsDir, ReadOnly: true}))
			envs := dep.Spec.Template.Spec.Containers[0].Env
			Expect(envs).To(ContainElement(corev1.EnvVar{Name: testEnvModelPath, Value: mv.Spec.Storage.S3.URI}))
			Expect(envs).To(ContainElement(corev1.EnvVar{Name: testCredentialsFileEnv, Value: aiv1alpha1.ModelCredentialsFilePath}))

			// The status echo records the synced source version.
			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(got.Status.Model.Credentials).ToNot(BeNil())
				g.Expect(got.Status.Model.Credentials.Source).To(Equal(source.Name))
				g.Expect(got.Status.Model.Credentials.ResourceVersion).To(Equal(source.ResourceVersion))
				g.Expect(got.Status.CredentialsCopies).To(ContainElement(aiv1alpha1.ModelCredentialsCopyStatus{Name: copyName, Source: source.Name}))
			}, "15s", "200ms").Should(Succeed())

			// Rotate the source Secret in place: the copy re-syncs and the echo
			// follows — without any rollout (rotation is not a template change).
			Eventually(func() error {
				got := &corev1.Secret{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Name: source.Name, Namespace: systemNamespace}, got); err != nil {
					return err
				}
				got.Data = map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("rotated-credentials")}
				return k8sClient.Update(ctx, got)
			}, "15s", "200ms").Should(Succeed())

			Eventually(func(g Gomega) {
				got := &corev1.Secret{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: source.Name, Namespace: systemNamespace}, got)).To(Succeed())
				copyGot := &corev1.Secret{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: copyName, Namespace: testNamespace}, copyGot)).To(Succeed())
				g.Expect(copyGot.Data).To(Equal(got.Data))
				g.Expect(copyGot.Annotations[credentialsVersionAnnotationKey]).To(Equal(got.ResourceVersion))
				svc := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, svc)).To(Succeed())
				g.Expect(svc.Status.Model.Credentials.ResourceVersion).To(Equal(got.ResourceVersion))
			}, "15s", "200ms").Should(Succeed())
		})

		It("mounts the mount-type asset ConfigMap into every role workload", func() {
			name := "isvc-mount-asset"
			irp := validRenderProfile(name)
			irp.Spec.Assets = []aiv1alpha1.Asset{
				{Name: testAssetName, ConfigMapRef: &aiv1alpha1.AssetConfigMapRef{Name: name + "-cm"}, Mount: &aiv1alpha1.AssetMount{Path: testBootstrapMountPath, Mode: 0755}},
			}
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			mv := validModelVersion(name + "-mv")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-cm", Namespace: systemNamespace},
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			isvc := validInferenceService(name, mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())

			// The ConfigMap copy exists (design §4.4) and the workload mounts it
			// at the declared path with the declared mode — the entrypoint-script
			// pattern must not hit /scripts/start.sh: No such file or directory.
			copyName := name + "-" + testAssetName
			copy := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: copyName, Namespace: testNamespace}, copy)).To(Succeed())

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-router", Namespace: testNamespace}, dep)).To(Succeed())
			Expect(dep.Spec.Template.Spec.Volumes).To(ContainElement(corev1.Volume{
				Name: "asset-" + testAssetName,
				VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: copyName},
					DefaultMode:          ptrTo(int32(0755)),
				}},
			}))
			Expect(dep.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(corev1.VolumeMount{
				Name:      "asset-" + testAssetName,
				MountPath: testBootstrapMountPath,
				ReadOnly:  true,
			}))
		})

		It("marks Provisioned false with SecretCopyFailed when the source credentials Secret is missing", func() {
			name := "isvc-s3-secret-missing"
			irp := s3RenderProfile(name, true)
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, irp) }()
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-cm", Namespace: systemNamespace},
				Immutable:  ptrTo(true),
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cm) }()

			mv := validS3ModelVersion(name+"-mv", "missing-source-secret")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, mv) }()
			Eventually(func() error {
				got := &aiv1alpha1.ModelVersion{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Name: mv.Name}, got); err != nil {
					return err
				}
				meta.SetStatusCondition(&got.Status.Conditions, metav1.Condition{
					Type:    aiv1alpha1.ConditionStorageResolved,
					Status:  metav1.ConditionTrue,
					Reason:  testStorageResolvedReason,
					Message: testStorageResolvedMessage,
				})
				return k8sClient.Status().Update(ctx, got)
			}, "15s", "200ms").Should(Succeed())

			isvc := validInferenceService(name, mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("SecretCopyFailed"))
			}, "15s", "200ms").Should(Succeed())
		})

		It("creates no PVC for HostPath storage", func() {
			name := provisionBase("isvc-provision-hostpath")
			defer func() {
				_ = k8sClient.Delete(ctx, &aiv1alpha1.InferenceService{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}})
			}()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)).To(BeTrue())
			}, "15s", "200ms").Should(Succeed())

			err := k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main", Namespace: testNamespace}, &corev1.PersistentVolumeClaim{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("rebuilds a deleted model PVC", func() {
			name := "isvc-provision-pvc-rebuild"
			irp := validRenderProfile(name)
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-cm", Namespace: systemNamespace},
				Immutable:  ptrTo(true),
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			mv := validDynamicModelVersion(name+"-mv", "standard")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			isvc := validInferenceService(name, mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, isvc)
				_ = k8sClient.Delete(ctx, mv)
				_ = k8sClient.Delete(ctx, irp)
			}()

			Eventually(func(g Gomega) {
				pvc := &corev1.PersistentVolumeClaim{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main", Namespace: testNamespace}, pvc)).To(Succeed())
			}, "15s", "200ms").Should(Succeed())

			Expect(k8sClient.Delete(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name + "-model-main", Namespace: testNamespace}})).To(Succeed())

			Eventually(func(g Gomega) {
				pvc := &corev1.PersistentVolumeClaim{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main", Namespace: testNamespace}, pvc)).To(Succeed())
			}, "15s", "200ms").Should(Succeed())
		})

		It("does not overwrite a foreign ConfigMap at the canonical name", func() {
			name := "isvc-provision-foreign-cm"
			// The foreign copy exists before the service does; it has no
			// ownerRef and different data.
			foreign := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name + "-" + testAssetName,
					Namespace: testNamespace,
					Labels:    map[string]string{inferenceServiceLabelKey: name, managedByLabelKey: managedByValue},
				},
				Data: map[string]string{testForeignDataKey: "keep-me"},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())

			provisionBase(name)
			defer func() {
				_ = k8sClient.Delete(ctx, &aiv1alpha1.InferenceService{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}})
			}()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("AssetConfigMapFailed"))
			}, "15s", "200ms").Should(Succeed())

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testAssetName, Namespace: testNamespace}, cm)).To(Succeed())
			Expect(cm.Data).To(Equal(map[string]string{testForeignDataKey: "keep-me"}))
			Expect(cm.OwnerReferences).To(BeEmpty())
		})

		It("does not accept a foreign PVC at the canonical name", func() {
			name := "isvc-provision-foreign-pvc"
			foreign := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-model-main", Namespace: testNamespace},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
				},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())

			irp := validRenderProfile(name)
			Expect(k8sClient.Create(ctx, irp)).To(Succeed())
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-cm", Namespace: systemNamespace},
				Immutable:  ptrTo(true),
				Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			mv := validDynamicModelVersion(name+"-mv", "standard")
			Expect(k8sClient.Create(ctx, mv)).To(Succeed())
			isvc := validInferenceService(name, mv.Name)
			isvc.Spec.ProfileRef = irp.Name
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, isvc)
				_ = k8sClient.Delete(ctx, mv)
				_ = k8sClient.Delete(ctx, irp)
			}()

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.InferenceService{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("PVCCreateFailed"))
			}, "15s", "200ms").Should(Succeed())

			pvc := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main", Namespace: testNamespace}, pvc)).To(Succeed())
			Expect(pvc.Spec.AccessModes).To(Equal([]corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}))
			Expect(pvc.OwnerReferences).To(BeEmpty())
		})

		It("hashes asset data without k=v collision", func() {
			Expect(assetDataHash(map[string]string{"a": "x\nb=y"})).NotTo(Equal(assetDataHash(map[string]string{"a": "x", "b": "y"})))
		})
	})
})

// sourceWatchReconciler returns a reconciler whose client is the manager's
// cache-backed client: the source-ConfigMap map function lists through the
// cache indexes, which the direct k8sClient does not serve.
func sourceWatchReconciler() *InferenceServiceReconciler {
	return &InferenceServiceReconciler{Client: testMgr.GetClient(), Scheme: testScheme}
}

// requestCounts tallies the map function's requests by namespace/name, so a
// spec can assert membership and absence of duplicates in one map.
func requestCounts(reqs []reconcile.Request) map[string]int {
	counts := make(map[string]int, len(reqs))
	for _, req := range reqs {
		counts[req.Namespace+"/"+req.Name]++
	}
	return counts
}

var _ = Describe("enqueueForSourceConfigMap", func() {
	// The GPU-catalog and entrypoint fixtures live in cubestack-system, which
	// envtest does not create: a focused run of this container must create it
	// itself instead of relying on another container having run first.
	BeforeEach(ensureSystemNamespace)

	It("enqueues every service when the GPU catalog changes", func() {
		first := validProfileRefService("src-watch-catalog-a", testWatchProfile)
		second := validProfileRefService("src-watch-catalog-b", testWatchProfile)
		Expect(k8sClient.Create(ctx, first)).To(Succeed())
		Expect(k8sClient.Create(ctx, second)).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(ctx, first)
			_ = k8sClient.Delete(ctx, second)
		}()

		r := sourceWatchReconciler()
		// The catalog feeds every service's runtime resolution, so its change
		// re-runs all of them; D12 keeps unaffected services from rolling
		// because their rendered hashes do not change. The cache lags the
		// direct client, hence Eventually.
		Eventually(func(g Gomega) {
			counts := requestCounts(r.enqueueForSourceConfigMap(ctx, gpuCatalogConfigMap()))
			g.Expect(counts).To(HaveKeyWithValue(testNamespace+"/"+first.Name, 1))
			g.Expect(counts).To(HaveKeyWithValue(testNamespace+"/"+second.Name, 1))
		}, "5s", "100ms").Should(Succeed())

		// A ConfigMap outside cubestack-system is never a source, whatever its
		// name.
		foreign := gpuCatalogConfigMap()
		foreign.Namespace = "another-namespace"
		Expect(r.enqueueForSourceConfigMap(ctx, foreign)).To(BeEmpty())
	})

	It("enqueues a service when an entrypoint ConfigMap recorded in status.assets[].source changes", func() {
		profile := gpuCatalogProfile("src-watch-slot-prof")
		mv := validModelVersion("src-watch-slot-mv")
		isvc := gpuCatalogService("src-watch-slot", profile.Name, mv.Name)
		createGPUCatalog()
		createEntrypointSource()
		createGPUResolveFixture(mv, profile, isvc)

		r := sourceWatchReconciler()
		// The catalog slot's source exists only in the service's status: no
		// profile names the entrypoint ConfigMap, so only the status index can
		// find the service.
		Eventually(func(g Gomega) {
			var list aiv1alpha1.InferenceServiceList
			g.Expect(r.List(ctx, &list, client.MatchingFields{assetSourceStatusIndexKey: runtimeEntrypointCM})).To(Succeed())
			g.Expect(hasISVC(list.Items, isvc.Name)).To(BeTrue())
		}, "15s", "200ms").Should(Succeed())

		entrypoint := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: runtimeEntrypointCM, Namespace: systemNamespace}}
		Expect(requestCounts(r.enqueueForSourceConfigMap(ctx, entrypoint))).To(HaveKeyWithValue(testNamespace+"/"+isvc.Name, 1))
	})

	It("merges the status and profile lookups without duplicate requests", func() {
		name := "src-watch-dedupe"
		irp := validRenderProfile(name)
		Expect(k8sClient.Create(ctx, irp)).To(Succeed())
		mv := validModelVersion(name + "-mv")
		Expect(k8sClient.Create(ctx, mv)).To(Succeed())
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-cm", Namespace: systemNamespace},
			Immutable:  ptrTo(true),
			Data:       map[string]string{testConfigMapDataKey: testConfigMapDataValue},
		}
		Expect(k8sClient.Create(ctx, cm)).To(Succeed())
		isvc := validInferenceService(name, mv.Name)
		isvc.Spec.ProfileRef = irp.Name
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(ctx, isvc)
			_ = k8sClient.Delete(ctx, mv)
			_ = k8sClient.Delete(ctx, irp)
			_ = k8sClient.Delete(ctx, cm)
		}()

		r := sourceWatchReconciler()
		// The explicit source reaches the service through both the status index
		// and its profile's asset reference; it must be requested once.
		Eventually(func(g Gomega) {
			var list aiv1alpha1.InferenceServiceList
			g.Expect(r.List(ctx, &list, client.MatchingFields{assetSourceStatusIndexKey: cm.Name})).To(Succeed())
			g.Expect(hasISVC(list.Items, isvc.Name)).To(BeTrue())
		}, "15s", "200ms").Should(Succeed())

		Expect(requestCounts(r.enqueueForSourceConfigMap(ctx, cm))).To(HaveKeyWithValue(testNamespace+"/"+isvc.Name, 1))
	})
})
