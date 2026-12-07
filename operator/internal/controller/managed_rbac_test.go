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
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

func managedRBACProfile(name string, discovery bool) *aiv1alpha1.InferenceRuntimeProfile {
	perPod := intstr.FromInt(8)
	router := aiv1alpha1.Role{
		Name: testApplyRouterRole,
		Workload: aiv1alpha1.Workload{
			Kind:     aiv1alpha1.WorkloadKindDeployment,
			Replicas: ptrTo(intstr.FromInt(1)),
		},
		PodTemplate: aiv1alpha1.PodTemplate{Image: "registry.local/router:v1"},
	}
	if discovery {
		router.PodTemplate.KubernetesAPI = &aiv1alpha1.KubernetesAPIAccess{ServiceDiscovery: true}
	}
	return &aiv1alpha1.InferenceRuntimeProfile{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: aiv1alpha1.InferenceRuntimeProfileSpec{
			Engine: aiv1alpha1.Engine{Name: testLauncher},
			ModelRequirements: aiv1alpha1.ModelRequirements{
				Architectures: []string{gpuResolveArchitecture},
				Quantization:  []string{gpuResolveQuantization},
			},
			Roles: []aiv1alpha1.Role{
				{
					Name: testApplyPrefillRole,
					Workload: aiv1alpha1.Workload{
						Kind:     aiv1alpha1.WorkloadKindDeployment,
						Replicas: ptrTo(intstr.FromInt(1)),
					},
					PodTemplate: aiv1alpha1.PodTemplate{
						Resources: &aiv1alpha1.PodResources{GPUPerPod: &perPod},
					},
				},
				router,
			},
			Endpoint: aiv1alpha1.EndpointSpec{Role: testApplyRouterRole},
		},
	}
}

func getEventually(obj client.Object, name string) {
	GinkgoHelper()
	Eventually(func() error {
		return k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, obj)
	}, "15s", "200ms").Should(Succeed())
}

func expectNotFound(kind client.Object, name string) {
	GinkgoHelper()
	Eventually(func() bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, kind))
	}, "15s", "200ms").Should(BeTrue())
}

func getDeployment(name string) *appsv1.Deployment {
	GinkgoHelper()
	dep := &appsv1.Deployment{}
	Eventually(func() error {
		return k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, dep)
	}, "15s", "200ms").Should(Succeed())
	return dep
}

var _ = Describe("managed discovery RBAC", func() {
	BeforeEach(func() {
		ensureSystemNamespace()
		createGPUCatalog()
		createEntrypointSource()
	})

	It("creates the ServiceAccount, Role and RoleBinding for a discovery role", func() {
		profile := managedRBACProfile("managed-rbac", true)
		mv := validModelVersion("managed-rbac-mv")
		isvc := gpuCatalogService("managed-rbac", profile.Name, mv.Name)
		createGPUResolveFixture(mv, profile, isvc)

		sa := &corev1.ServiceAccount{}
		getEventually(sa, "managed-rbac-router")
		Expect(metav1.GetControllerOf(sa).Name).To(Equal("managed-rbac"))
		Expect(sa.Labels[managedByLabelKey]).To(Equal(managedByValue))
		Expect(sa.Labels[inferenceServiceLabelKey]).To(Equal("managed-rbac"))

		role := &rbacv1.Role{}
		getEventually(role, "managed-rbac-router-endpointslices")
		Expect(role.Rules).To(Equal([]rbacv1.PolicyRule{{
			APIGroups: []string{endpointslicesGroup},
			Resources: []string{"endpointslices"},
			Verbs:     []string{"get", "list", "watch"},
		}}))
		Expect(metav1.GetControllerOf(role).Name).To(Equal("managed-rbac"))

		binding := &rbacv1.RoleBinding{}
		getEventually(binding, "managed-rbac-router-endpointslices")
		Expect(binding.Subjects).To(Equal([]rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Name:      "managed-rbac-router",
			Namespace: testNamespace,
		}}))

		// The router Pod runs as the managed account even though the profile
		// declares no serviceAccountName.
		Eventually(func(g Gomega) {
			d := getDeployment("managed-rbac-router")
			g.Expect(d.Spec.Template.Spec.ServiceAccountName).To(Equal("managed-rbac-router"))
		}, "15s", "200ms").Should(Succeed())
	})

	It("reports ManagedRBACConflict and leaves a foreign same-name SA untouched", func() {
		foreign := &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: "managed-conflict-router", Namespace: testNamespace},
		}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, foreign) })

		profile := managedRBACProfile("managed-conflict", true)
		mv := validModelVersion("managed-conflict-mv")
		isvc := gpuCatalogService("managed-conflict", profile.Name, mv.Name)
		createGPUResolveFixture(mv, profile, isvc)

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionProvisioned)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal("ManagedRBACConflict"))
		}, "15s", "200ms").Should(Succeed())

		// The foreign account is not adopted.
		got := &corev1.ServiceAccount{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "managed-conflict-router", Namespace: testNamespace}, got)).To(Succeed())
		Expect(metav1.GetControllerOf(got)).To(BeNil())
	})

	It("removes the managed objects when the role stops requesting discovery", func() {
		profile := managedRBACProfile("managed-cleanup", true)
		mv := validModelVersion("managed-cleanup-mv")
		isvc := gpuCatalogService("managed-cleanup", profile.Name, mv.Name)
		createGPUResolveFixture(mv, profile, isvc)

		getEventually(&rbacv1.Role{}, "managed-cleanup-router-endpointslices")

		// A user-created account with the same name as the managed one must
		// survive the cleanup: only objects this ISVC owns are deleted.
		plain := managedRBACProfile("managed-cleanup-plain", false)
		createGPUResolveResource(plain)
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: isvc.Name, Namespace: testNamespace}, got)).To(Succeed())
			got.Spec.ProfileRef = plain.Name
			g.Expect(k8sClient.Update(ctx, got)).To(Succeed())
		}, "15s", "200ms").Should(Succeed())

		expectNotFound(&corev1.ServiceAccount{}, "managed-cleanup-router")
		expectNotFound(&rbacv1.Role{}, "managed-cleanup-router-endpointslices")
		expectNotFound(&rbacv1.RoleBinding{}, "managed-cleanup-router-endpointslices")
	})
})
