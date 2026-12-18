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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	testLineChangeOldLine = "0.5.14"
	testLineChangeNewLine = "0.5.12-h3-patch"
)

// lineChangeProfile is a PD profile whose three roles are Deployments, so the
// spine test can drive readiness through Deployment status without an LWS
// controller. The router is the CPU endpoint; prefill and decode request GPUs
// and take their images from the catalog build of engine.version.
func lineChangeProfile(name, line string) *aiv1alpha1.InferenceRuntimeProfile {
	perPod := intstr.FromInt(8)
	role := func(name string, gpu bool) aiv1alpha1.Role {
		r := aiv1alpha1.Role{
			Name: name,
			Workload: aiv1alpha1.Workload{
				Kind:     aiv1alpha1.WorkloadKindDeployment,
				Replicas: ptrTo(intstr.FromInt(1)),
			},
		}
		if gpu {
			r.PodTemplate.Resources = &aiv1alpha1.PodResources{GPUPerPod: &perPod}
		}
		return r
	}
	router := role(runtimeRouterRole, false)
	router.DependsOn = []string{runtimePrefillRole, runtimeDecodeRole}
	router.Service = &aiv1alpha1.RoleService{
		Ports: []aiv1alpha1.ServicePort{{Name: "http", Port: 8001}},
	}
	return &aiv1alpha1.InferenceRuntimeProfile{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: aiv1alpha1.InferenceRuntimeProfileSpec{
			Engine: aiv1alpha1.Engine{Name: runtimeEngine, Version: line},
			ModelRequirements: aiv1alpha1.ModelRequirements{
				Architectures: []string{gpuResolveArchitecture},
				Quantization:  []string{gpuResolveQuantization},
			},
			Roles:    []aiv1alpha1.Role{role(runtimePrefillRole, true), role(runtimeDecodeRole, true), router},
			Endpoint: aiv1alpha1.EndpointSpec{Role: runtimeRouterRole},
		},
	}
}

func setDeploymentStatus(name string, replicas, ready, updated int32) {
	GinkgoHelper()
	Eventually(func() error {
		dep := &appsv1.Deployment{}
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, dep); err != nil {
			return err
		}
		dep.Status.Replicas = replicas
		dep.Status.ReadyReplicas = ready
		dep.Status.UpdatedReplicas = updated
		dep.Status.AvailableReplicas = ready
		dep.Status.ObservedGeneration = dep.Generation
		return k8sClient.Status().Update(ctx, dep)
	}, "15s", "200ms").Should(Succeed())
}

func deploymentImage(name string) string {
	GinkgoHelper()
	dep := &appsv1.Deployment{}
	Eventually(func() error {
		return k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, dep)
	}, "15s", "200ms").Should(Succeed())
	return dep.Spec.Template.Spec.Containers[0].Image
}

func deploymentReplicas(name string) int32 {
	GinkgoHelper()
	dep := &appsv1.Deployment{}
	Eventually(func() error {
		return k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, dep)
	}, "15s", "200ms").Should(Succeed())
	return *dep.Spec.Replicas
}

var _ = Describe("PD line-change orchestration", func() {
	BeforeEach(func() {
		ensureSystemNamespace()
		createGPUCatalog()
	})

	It("drains the router, upgrades the backends and restores the router", func() {
		name := "linechange-spine"
		profileA := lineChangeProfile("linechange-spine-a", testLineChangeOldLine)
		profileB := lineChangeProfile("linechange-spine-b", testLineChangeNewLine)
		mv := validModelVersion(name + "-mv")
		isvc := validInferenceService(name, mv.Name)
		isvc.Spec.ProfileRef = profileA.Name
		isvc.Spec.GpuTypes = map[string]string{
			runtimePrefillRole: runtimeGPUTypeMetax,
			runtimeDecodeRole:  runtimeGPUTypeMetax,
		}
		createGPUResolveFixture(mv, profileA, isvc)

		// The router is created only after its backends are ready; then the
		// first fully applied pass seeds the baseline.
		setDeploymentStatus(name+"-"+runtimePrefillRole, 1, 1, 1)
		setDeploymentStatus(name+"-"+runtimeDecodeRole, 1, 1, 1)
		setDeploymentStatus(name+"-"+runtimeRouterRole, 1, 1, 1)
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(got.Status.AppliedEngineVersion).To(Equal(testLineChangeOldLine))
			g.Expect(got.Status.Rollout).To(BeNil())
		}, "15s", "200ms").Should(Succeed())
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionReady)).To(BeTrue())
		}, "15s", "200ms").Should(Succeed())

		// Switch to the other line: the controller must drain first.
		createGPUResolveResource(profileB)
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
			got.Spec.ProfileRef = profileB.Name
			g.Expect(k8sClient.Update(ctx, got)).To(Succeed())
		}, "15s", "200ms").Should(Succeed())

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(got.Status.Rollout).NotTo(BeNil())
			g.Expect(got.Status.Rollout.Phase).To(Equal(aiv1alpha1.RolloutPhaseDraining))
			g.Expect(got.Status.Rollout.TargetLine).To(Equal(testLineChangeNewLine))
			g.Expect(deploymentReplicas(name + "-" + runtimeRouterRole)).To(BeZero())
			// The backends were not touched during the drain.
			g.Expect(deploymentImage(name + "-" + runtimePrefillRole)).To(ContainSubstring("0.5.14"))
			// The service is intentionally down: Ready must not read True.
			cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal("PDLineChange"))
			// The new profile revision is not adopted until every role has
			// actually been written.
			applied := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionWorkloadsApplied)
			g.Expect(applied).NotTo(BeNil())
			g.Expect(applied.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(applied.Reason).To(Equal(reasonWaitingForLineChange))
		}, "15s", "200ms").Should(Succeed())

		// The router reports zero replicas: Upgrading starts and the backends roll.
		setDeploymentStatus(name+"-"+runtimeRouterRole, 0, 0, 0)
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(got.Status.Rollout).NotTo(BeNil())
			g.Expect(got.Status.Rollout.Phase).To(Equal(aiv1alpha1.RolloutPhaseUpgrading))
			g.Expect(deploymentImage(name + "-" + runtimePrefillRole)).To(ContainSubstring("0.5.12"))
			g.Expect(deploymentReplicas(name + "-" + runtimeRouterRole)).To(BeZero())
		}, "15s", "200ms").Should(Succeed())

		// The backends finish rolling out.
		setDeploymentStatus(name+"-"+runtimePrefillRole, 1, 1, 1)
		setDeploymentStatus(name+"-"+runtimeDecodeRole, 1, 1, 1)
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(got.Status.Rollout).NotTo(BeNil())
			g.Expect(got.Status.Rollout.Phase).To(Equal(aiv1alpha1.RolloutPhaseRestoring))
			g.Expect(deploymentReplicas(name + "-" + runtimeRouterRole)).To(Equal(int32(1)))
		}, "15s", "200ms").Should(Succeed())

		setDeploymentStatus(name+"-"+runtimeRouterRole, 1, 1, 1)
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(got.Status.Rollout).To(BeNil())
			g.Expect(got.Status.AppliedEngineVersion).To(Equal(testLineChangeNewLine))
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionReady)).To(BeTrue())
		}, "15s", "200ms").Should(Succeed())
	})

	It("recovers the live line from existing GPU workloads and Pods", func() {
		name := "linechange-live"
		profile := lineChangeProfile("linechange-live-prof", testLineChangeNewLine)
		isvc := &aiv1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		}
		catalog := mustGPUCatalog(runtimeCatalogYAML)
		imageFor := func(line string) string {
			GinkgoHelper()
			for _, build := range catalog.Builds {
				if build.Version == line {
					return build.Image
				}
			}
			Fail("catalog has no build for line " + line)
			return ""
		}

		r := &InferenceServiceReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: testScheme}
		live, err := r.inspectLiveLine(ctx, isvc, profile, catalog)
		Expect(err).NotTo(HaveOccurred())
		Expect(live.present).To(BeFalse())

		workload := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-" + runtimePrefillRole, Namespace: testNamespace},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{testForeignLabelKey: "x"}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{testForeignLabelKey: "x"}},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{
						Name: mainContainerName, Image: imageFor(testLineChangeOldLine),
					}}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, workload)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, workload) })

		live, err = r.inspectLiveLine(ctx, isvc, profile, catalog)
		Expect(err).NotTo(HaveOccurred())
		Expect(live.present).To(BeTrue())
		Expect(live.line).To(Equal(testLineChangeOldLine))

		// A serving Pod of another line makes the live baseline mixed.
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name + "-" + runtimeDecodeRole + "-pod",
				Namespace: testNamespace,
				Labels: map[string]string{
					inferenceServiceLabelKey: name,
					roleLabelKey:             runtimeDecodeRole,
				},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: mainContainerName, Image: imageFor(testLineChangeNewLine),
			}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pod) })

		live, err = r.inspectLiveLine(ctx, isvc, profile, catalog)
		Expect(err).NotTo(HaveOccurred())
		Expect(live.present).To(BeTrue())
		Expect(live.line).To(BeEmpty())
	})

	It("treats an unresolvable image as an uncertain baseline even with a matching Service label", func() {
		name := "linechange-live-label"
		profile := lineChangeProfile("linechange-live-label-prof", testLineChangeNewLine)
		profile.Spec.Roles[0].Service = &aiv1alpha1.RoleService{
			Ports: []aiv1alpha1.ServicePort{{Name: "http", Port: 8001}},
		}
		isvc := &aiv1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		}
		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name + "-" + runtimePrefillRole,
				Namespace: testNamespace,
				Labels:    map[string]string{engineVersionLabelKey: testLineChangeNewLine},
			},
			Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 8001}}},
		}
		Expect(k8sClient.Create(ctx, svc)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, svc) })
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name + "-" + runtimePrefillRole + "-pod",
				Namespace: testNamespace,
				Labels: map[string]string{
					inferenceServiceLabelKey: name,
					roleLabelKey:             runtimePrefillRole,
				},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: mainContainerName, Image: "registry.example/unknown:1",
			}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pod) })

		r := &InferenceServiceReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: testScheme}
		live, err := r.inspectLiveLine(ctx, isvc, profile, mustGPUCatalog(runtimeCatalogYAML))
		Expect(err).NotTo(HaveOccurred())
		Expect(live.present).To(BeTrue())
		Expect(live.line).To(BeEmpty())
	})

	It("keeps a non-PD service out of the sequence", func() {
		name := "linechange-nonpd"
		profile := gpuCatalogProfile("linechange-nonpd-prof")
		mv := validModelVersion(name + "-mv")
		isvc := gpuCatalogService(name, profile.Name, mv.Name)
		createEntrypointSource()
		createGPUResolveFixture(mv, profile, isvc)

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionWorkloadsApplied)).To(BeTrue())
			g.Expect(got.Status.AppliedEngineVersion).To(BeEmpty())
			g.Expect(got.Status.Rollout).To(BeNil())
		}, "15s", "200ms").Should(Succeed())
	})
})
