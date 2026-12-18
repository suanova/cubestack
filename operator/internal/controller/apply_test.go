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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
	"github.com/suanova/cubestack/internal/renderer"
)

// Role names and resource-name suffixes shared by the apply specs.
const (
	testApplyRouterSuffix    = "-router"
	testApplyPrefillSuffix   = "-prefill"
	testApplyRouterRole      = "router"
	testApplyPrefillRole     = "prefill"
	testApplyDecodeRole      = "decode"
	testApplyModelPath       = "/models/m"
	testEngineImageV2        = "registry.local/engine:v2"
	testRouterImage          = "registry.local/router:v1"
	testOverrideRolloutSurge = "rolloutSurge"
	testForeignLabelKey      = "app"
)

func applyReconciler() *InferenceServiceReconciler {
	return &InferenceServiceReconciler{Client: k8sClient, Scheme: testScheme}
}

func isvcForApply(name string) *aiv1alpha1.InferenceService {
	return &aiv1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec:       aiv1alpha1.InferenceServiceSpec{ModelRefs: map[string]string{testApplyRouterRole: testModelRef}, ProfileRef: "prof"},
	}
}

// roleResult builds a RenderedRole from a profile role and rendered replicas.
func roleResult(role aiv1alpha1.Role, replicas int64) renderer.RenderedRole {
	return renderer.RenderedRole{Name: role.Name, Replicas: replicas, PodTemplate: role.PodTemplate}
}

func mustGetISVC(ctx context.Context, name string) *aiv1alpha1.InferenceService {
	isvc := &aiv1alpha1.InferenceService{}
	Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, isvc)).To(Succeed())
	return isvc
}

var _ = Describe("applyWorkloads", func() {
	model := func() *aiv1alpha1.ModelVersion {
		return &aiv1alpha1.ModelVersion{Spec: aiv1alpha1.ModelVersionSpec{
			Model: "m", Version: "v1",
			Storage: aiv1alpha1.ModelStorage{
				Strategy: aiv1alpha1.StorageStrategyHostPath,
				HostPath: &aiv1alpha1.HostPathStorage{Path: testApplyModelPath},
			},
		}}
	}

	// dynamicModel is the Dynamic-storage variant of model(): the readiness of
	// model-mounting roles is gated on the model PVC being bound (design §4.3).
	dynamicModel := func() *aiv1alpha1.ModelVersion {
		return &aiv1alpha1.ModelVersion{Spec: aiv1alpha1.ModelVersionSpec{
			Model: "m", Version: "v1",
			Storage: aiv1alpha1.ModelStorage{
				Strategy: aiv1alpha1.StorageStrategyDynamic,
				Dynamic: &aiv1alpha1.DynamicStorage{
					StorageClassName: "standard", SubPath: "m/v2",
					Capacity: resource.MustParse("1Gi"),
				},
			},
		}}
	}

	It("creates Services and workloads of all roles with ownerRef and labels", func() {
		name := "apply-create"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof := validRenderProfile("apply-create-prof") // Deployment role testApplyRouterRole
		prof.Spec.Roles[0].Service = &aiv1alpha1.RoleService{
			Ports: []aiv1alpha1.ServicePort{{Name: testPortName, Port: 8001, TargetPort: ptrTo(intstr.FromString(testPortName))}},
		}
		roles := []aiv1alpha1.Role{
			prof.Spec.Roles[0],
			{Name: testApplyPrefillRole, Workload: aiv1alpha1.Workload{Kind: aiv1alpha1.WorkloadKindLeaderWorkerSet}, PodTemplate: prof.Spec.Roles[0].PodTemplate},
		}
		prof.Spec.Roles = roles
		rr := []renderer.RenderedRole{
			roleResult(roles[0], 1),
			roleResult(roles[1], 2), // group size not needed for LWS? set GroupSize: 1
		}
		rr[1].GroupSize = 1
		r := applyReconciler()
		statuses, res, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(statuses).To(HaveLen(2))
		Expect(res.WaitingDependencies).To(BeEmpty())

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, dep)).To(Succeed())
		Expect(dep.Labels[managedByLabelKey]).To(Equal(managedByValue))
		Expect(metav1.GetControllerOf(dep).Name).To(Equal(name))
		Expect(dep.Spec.Template.Annotations[templateHashAnnotationKey]).NotTo(BeEmpty())

		lws := &leaderworkersetv1.LeaderWorkerSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyPrefillSuffix, Namespace: testNamespace}, lws)).To(Succeed())
		Expect(*lws.Spec.Replicas).To(Equal(int32(2)))

		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, svc)).To(Succeed())
		Expect(svc.Spec.Ports).To(Equal([]corev1.ServicePort{
			{Name: testPortName, Port: 8001, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromString(testPortName)},
		}))
	})

	It("scales replicas without changing the template when only replicas change", func() {
		name := "apply-scale"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof := validRenderProfile("apply-scale-prof")
		roles := prof.Spec.Roles
		r := applyReconciler()
		rr := []renderer.RenderedRole{roleResult(roles[0], 1)}
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		before := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, before)).To(Succeed())
		beforeRV := before.ResourceVersion
		hash := before.Spec.Template.Annotations[templateHashAnnotationKey]

		rr2 := []renderer.RenderedRole{roleResult(roles[0], 3)}
		_, _, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr2, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		after := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, after)).To(Succeed())
		Expect(*after.Spec.Replicas).To(Equal(int32(3)))
		Expect(after.Spec.Template.Annotations[templateHashAnnotationKey]).To(Equal(hash))
		Expect(after.ResourceVersion).NotTo(Equal(beforeRV))
	})

	It("rolls out when the template hash changes", func() {
		name := "apply-rollout"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof := validRenderProfile("apply-rollout-prof")
		roles := prof.Spec.Roles
		r := applyReconciler()
		rr := []renderer.RenderedRole{roleResult(roles[0], 1)}
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		before := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, before)).To(Succeed())
		beforeRV := before.ResourceVersion

		roles[0].PodTemplate.Image = testEngineImageV2 // template change
		rr2 := []renderer.RenderedRole{roleResult(roles[0], 1)}
		_, _, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr2, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		after := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, after)).To(Succeed())
		Expect(after.Spec.Template.Spec.Containers[0].Image).To(Equal(testEngineImageV2))
		Expect(after.ResourceVersion).NotTo(Equal(beforeRV))
	})

	It("applies a rollout strategy-only change without changing the template", func() {
		name := "apply-rollout-strategy"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof := validRenderProfile("apply-rollout-strategy-prof")
		roles := prof.Spec.Roles
		r := applyReconciler()
		rr := []renderer.RenderedRole{roleResult(roles[0], 1)}
		rr[0].Rollout = &aiv1alpha1.Rollout{
			MaxSurge:       ptrTo(intstr.FromInt(1)),
			MaxUnavailable: ptrTo(intstr.FromInt(0)),
		}
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{testOverrideRolloutSurge: "1"}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		before := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, before)).To(Succeed())
		beforeRV := before.ResourceVersion
		hash := before.Spec.Template.Annotations[templateHashAnnotationKey]
		beforeTemplate := before.Spec.Template.DeepCopy()
		Expect(before.Spec.Strategy.RollingUpdate).NotTo(BeNil())
		Expect(before.Spec.Strategy.RollingUpdate.MaxSurge).To(Equal(ptrTo(intstr.FromInt(1))))

		rr2 := []renderer.RenderedRole{roleResult(roles[0], 1)}
		rr2[0].Rollout = &aiv1alpha1.Rollout{
			MaxSurge:       ptrTo(intstr.FromInt(2)),
			MaxUnavailable: ptrTo(intstr.FromInt(0)),
		}
		_, res, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr2, Overrides: map[string]string{testOverrideRolloutSurge: "2"}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Progressing).To(BeEmpty())

		after := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, after)).To(Succeed())
		Expect(after.Spec.Strategy.RollingUpdate.MaxSurge).To(Equal(ptrTo(intstr.FromInt(2))))
		Expect(after.Spec.Template).To(Equal(*beforeTemplate))
		Expect(after.Spec.Template.Annotations[templateHashAnnotationKey]).To(Equal(hash))
		Expect(after.ResourceVersion).NotTo(Equal(beforeRV))
	})

	It("applies a rollout strategy together with a replicas change", func() {
		name := "apply-rollout-scale"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof := validRenderProfile("apply-rollout-scale-prof")
		roles := prof.Spec.Roles
		r := applyReconciler()
		rr := []renderer.RenderedRole{roleResult(roles[0], 1)}
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{testOverrideRolloutSurge: "1"}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		before := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, before)).To(Succeed())
		beforeTemplate := before.Spec.Template.DeepCopy()

		rr2 := []renderer.RenderedRole{roleResult(roles[0], 3)}
		rr2[0].Rollout = &aiv1alpha1.Rollout{
			MaxSurge:       ptrTo(intstr.FromInt(1)),
			MaxUnavailable: ptrTo(intstr.FromInt(0)),
		}
		_, _, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr2, Overrides: map[string]string{testOverrideRolloutSurge: "2"}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		after := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, after)).To(Succeed())
		Expect(*after.Spec.Replicas).To(Equal(int32(3)))
		Expect(after.Spec.Strategy.RollingUpdate.MaxSurge).To(Equal(ptrTo(intstr.FromInt(1))))
		Expect(after.Spec.Strategy.RollingUpdate.MaxUnavailable).To(Equal(ptrTo(intstr.FromInt(0))))
		Expect(after.Spec.Template).To(Equal(*beforeTemplate))
	})

	It("applies a rollout strategy-only change to a LeaderWorkerSet", func() {
		name := "apply-lws-rollout-strategy"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof := validRenderProfile("apply-lws-rollout-strategy-prof")
		prof.Spec.Roles[0].Workload.Kind = aiv1alpha1.WorkloadKindLeaderWorkerSet
		roles := prof.Spec.Roles
		r := applyReconciler()
		rr := []renderer.RenderedRole{roleResult(roles[0], 1)}
		rr[0].GroupSize = 1
		rr[0].Rollout = &aiv1alpha1.Rollout{
			MaxSurge:       ptrTo(intstr.FromInt(1)),
			MaxUnavailable: ptrTo(intstr.FromInt(0)),
		}
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{testOverrideRolloutSurge: "1"}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		before := &leaderworkersetv1.LeaderWorkerSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, before)).To(Succeed())
		beforeTemplate := before.Spec.LeaderWorkerTemplate.WorkerTemplate.DeepCopy()

		rr2 := []renderer.RenderedRole{roleResult(roles[0], 1)}
		rr2[0].GroupSize = 1
		rr2[0].Rollout = &aiv1alpha1.Rollout{
			MaxSurge:       ptrTo(intstr.FromInt(2)),
			MaxUnavailable: ptrTo(intstr.FromInt(0)),
		}
		_, _, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr2, Overrides: map[string]string{testOverrideRolloutSurge: "2"}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		after := &leaderworkersetv1.LeaderWorkerSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, after)).To(Succeed())
		Expect(after.Spec.RolloutStrategy.RollingUpdateConfiguration.MaxSurge).To(Equal(intstr.FromInt(2)))
		Expect(after.Spec.LeaderWorkerTemplate.WorkerTemplate).To(Equal(*beforeTemplate))
	})

	It("skips an unchanged workload (no update)", func() {
		name := "apply-skip"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof := validRenderProfile("apply-skip-prof")
		roles := prof.Spec.Roles
		r := applyReconciler()
		rr := []renderer.RenderedRole{roleResult(roles[0], 1)}
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		before := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, before)).To(Succeed())
		beforeRV := before.ResourceVersion

		_, _, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		after := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, after)).To(Succeed())
		Expect(after.ResourceVersion).To(Equal(beforeRV))
	})

	It("skips an unchanged Service (no update)", func() {
		name := "apply-svc-skip"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof := validRenderProfile("apply-svc-skip-prof")
		prof.Spec.Roles[0].Service = &aiv1alpha1.RoleService{
			Ports: []aiv1alpha1.ServicePort{{Name: testPortName, Port: 8001, TargetPort: ptrTo(intstr.FromString(testPortName))}},
		}
		r := applyReconciler()
		rr := []renderer.RenderedRole{roleResult(prof.Spec.Roles[0], 1)}
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		before := &corev1.Service{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, before)).To(Succeed())
		beforeRV := before.ResourceVersion

		// A second apply with identical content must not update the Service:
		// bumping its resourceVersion would re-enqueue this service through
		// the Owns(Service) watch into an unbounded reconcile loop.
		_, _, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		after := &corev1.Service{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, after)).To(Succeed())
		Expect(after.ResourceVersion).To(Equal(beforeRV))
	})

	It("gates creation on dependency readiness", func() {
		name := "apply-gate"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof := validRenderProfile("apply-gate-prof")
		roles := []aiv1alpha1.Role{
			{Name: testApplyPrefillRole, Workload: aiv1alpha1.Workload{Kind: aiv1alpha1.WorkloadKindLeaderWorkerSet}, PodTemplate: validRenderProfile("x").Spec.Roles[0].PodTemplate},
			{Name: testApplyRouterRole, DependsOn: []string{testApplyPrefillRole}, Workload: aiv1alpha1.Workload{Kind: aiv1alpha1.WorkloadKindDeployment}, PodTemplate: validRenderProfile("y").Spec.Roles[0].PodTemplate},
		}
		prof.Spec.Roles = roles
		prof.Spec.Endpoint.Role = testApplyRouterRole
		r := applyReconciler()
		rr := []renderer.RenderedRole{
			roleResult(roles[0], 1),
			roleResult(roles[1], 1),
		}
		_, res, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(Equal([]string{testApplyRouterRole}))

		// prefill created, router not
		lws := &leaderworkersetv1.LeaderWorkerSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyPrefillSuffix, Namespace: testNamespace}, lws)).To(Succeed())
		dep := &appsv1.Deployment{}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, dep))).To(BeTrue())

		// Mark prefill ready; the next apply creates router.
		lws.Status.ReadyReplicas = 1
		Expect(k8sClient.Status().Update(ctx, lws)).To(Succeed())
		_, res, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(BeEmpty())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, dep)).To(Succeed())
	})

	It("gates creation on the model PVC being bound", func() {
		name := "apply-pvc-gate"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof := validRenderProfile("apply-pvc-gate-prof")
		base := prof.Spec.Roles[0].PodTemplate // includes the model mounts
		roles := []aiv1alpha1.Role{
			{Name: testApplyPrefillRole, Workload: aiv1alpha1.Workload{Kind: aiv1alpha1.WorkloadKindLeaderWorkerSet}, PodTemplate: base},
			{Name: testApplyRouterRole, DependsOn: []string{testApplyPrefillRole}, Workload: aiv1alpha1.Workload{Kind: aiv1alpha1.WorkloadKindDeployment}, PodTemplate: base},
		}
		prof.Spec.Roles = roles
		prof.Spec.Endpoint.Role = testApplyRouterRole
		r := applyReconciler()
		rr := []renderer.RenderedRole{
			roleResult(roles[0], 1),
			roleResult(roles[1], 1),
		}
		mv := dynamicModel()

		// The model PVC exists (the Provisioned step creates it on the
		// reconcile path; here it is created by hand) but is not yet bound:
		// prefill's readiness — and with it router's creation — is gated on
		// the PVC being bound (design §4.3).
		sc := "standard"
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-model-main", Namespace: testNamespace},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadOnlyMany},
				StorageClassName: &sc,
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				},
			},
		}
		Expect(k8sClient.Create(ctx, pvc)).To(Succeed())

		_, res, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, mv), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(Equal([]string{testApplyRouterRole}))

		// prefill created, router not
		lws := &leaderworkersetv1.LeaderWorkerSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyPrefillSuffix, Namespace: testNamespace}, lws)).To(Succeed())
		dep := &appsv1.Deployment{}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, dep))).To(BeTrue())

		// Even with prefill's pods ready, the unbound PVC keeps the router
		// gated: this is the PVC readiness leg, not the replica readiness leg.
		lws.Status.ReadyReplicas = 1
		Expect(k8sClient.Status().Update(ctx, lws)).To(Succeed())
		_, res, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, mv), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(Equal([]string{testApplyRouterRole}))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, dep))).To(BeTrue())

		// Bind the PVC: the next apply creates router.
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-model-main", Namespace: testNamespace}, pvc)).To(Succeed())
		pvc.Status.Phase = corev1.ClaimBound
		Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())
		_, res, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, mv), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(BeEmpty())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyRouterSuffix, Namespace: testNamespace}, dep)).To(Succeed())
	})

	It("rejects a same-name foreign workload (ensureOwned)", func() {
		name := "apply-foreign"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof := validRenderProfile("apply-foreign-prof")
		foreign := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name + testApplyRouterSuffix, Namespace: testNamespace},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{testForeignLabelKey: testForeignDataKey}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{testForeignLabelKey: testForeignDataKey}},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: modelKeyMain, Image: "img"}}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		r := applyReconciler()
		rr := []renderer.RenderedRole{roleResult(prof.Spec.Roles[0], 1)}
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsConflict(err)).To(BeTrue())
	})

	It("deletes no-longer-desired resources on role removal", func() {
		name := "apply-cleanup"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof := validRenderProfile("apply-cleanup-prof")
		roles := []aiv1alpha1.Role{
			prof.Spec.Roles[0],
			{Name: testApplyPrefillRole, Workload: aiv1alpha1.Workload{Kind: aiv1alpha1.WorkloadKindLeaderWorkerSet}, PodTemplate: prof.Spec.Roles[0].PodTemplate},
		}
		prof.Spec.Roles = roles
		r := applyReconciler()
		rr := []renderer.RenderedRole{roleResult(roles[0], 1), roleResult(roles[1], 1)}
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		// Drop the prefill role; only router remains.
		prof.Spec.Roles = roles[:1]
		rr2 := []renderer.RenderedRole{roleResult(roles[0], 1)}
		_, _, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr2, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		lws := &leaderworkersetv1.LeaderWorkerSet{}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyPrefillSuffix, Namespace: testNamespace}, lws))).To(BeTrue())
	})

	It("rolls out when only the pod template labels change", func() {
		name := "apply-labels"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof := validRenderProfile("apply-labels-prof")
		roles := prof.Spec.Roles
		r := applyReconciler()
		rr := []renderer.RenderedRole{roleResult(roles[0], 1)}
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		before := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-router", Namespace: testNamespace}, before)).To(Succeed())
		beforeRV := before.ResourceVersion

		// Only podTemplate.labels change; the pod spec is untouched.
		roles[0].PodTemplate.Labels = map[string]string{testForeignLabelKey: "marked"}
		rr2 := []renderer.RenderedRole{roleResult(roles[0], 1)}
		_, _, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr2, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		after := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-router", Namespace: testNamespace}, after)).To(Succeed())
		Expect(after.Spec.Template.Labels["app"]).To(Equal("marked"))
		Expect(after.ResourceVersion).NotTo(Equal(beforeRV))
	})

	It("gates a rollout until the dependency adopted the new template and is ready", func() {
		name := "apply-gate-update"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof := validRenderProfile("apply-gate-update-prof")
		base := prof.Spec.Roles[0].PodTemplate
		base.Env = nil
		base.Mounts = nil
		roles := []aiv1alpha1.Role{
			{Name: testApplyPrefillRole, Workload: aiv1alpha1.Workload{Kind: aiv1alpha1.WorkloadKindLeaderWorkerSet, Group: &aiv1alpha1.WorkloadGroup{Size: intstr.FromInt(1), StartupPolicy: aiv1alpha1.StartupPolicyLeaderCreated}}, PodTemplate: base},
			{Name: testApplyRouterRole, DependsOn: []string{testApplyPrefillRole}, Workload: aiv1alpha1.Workload{Kind: aiv1alpha1.WorkloadKindDeployment}, PodTemplate: base},
		}
		prof.Spec.Roles = roles
		r := applyReconciler()
		rr := []renderer.RenderedRole{roleResult(roles[0], 1), roleResult(roles[1], 1)}
		rr[0].GroupSize = 1

		// The first apply creates prefill only: router's creation is gated on
		// its dependency being ready (the Phase 3 creation gate).
		_, res, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(Equal([]string{testApplyRouterRole}))

		lws := &leaderworkersetv1.LeaderWorkerSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-prefill", Namespace: testNamespace}, lws)).To(Succeed())
		// prefill converges; router is created.
		lws.Status.ReadyReplicas = 1
		Expect(k8sClient.Status().Update(ctx, lws)).To(Succeed())
		_, res, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(BeEmpty())
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-router", Namespace: testNamespace}, dep)).To(Succeed())

		// Both templates change. Simulate prefill starting its rollout (its
		// ready replicas drop as the old pods terminate) so router's rollout
		// must wait: prefill adopted the new template but is not ready yet.
		lws2 := &leaderworkersetv1.LeaderWorkerSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-prefill", Namespace: testNamespace}, lws2)).To(Succeed())
		lws2.Status.ReadyReplicas = 0
		Expect(k8sClient.Status().Update(ctx, lws2)).To(Succeed())
		prof.Spec.Roles[0].PodTemplate.Image = testEngineImageV2
		prof.Spec.Roles[1].PodTemplate.Image = testEngineImageV2
		rr2 := []renderer.RenderedRole{roleResult(roles[0], 1), roleResult(roles[1], 1)}
		rr2[0].GroupSize = 1
		_, res, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr2, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(Equal([]string{testApplyRouterRole}))

		// prefill rolled out (new template) and converged; router follows.
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-prefill", Namespace: testNamespace}, lws)).To(Succeed())
		Expect(lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Image).To(Equal(testEngineImageV2))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-router", Namespace: testNamespace}, dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal(testRouterImage))

		// Ready replicas alone are not enough: the new generation must also be
		// observed and updated before the dependency counts as adopted.
		lws.Status.ReadyReplicas = 1
		Expect(k8sClient.Status().Update(ctx, lws)).To(Succeed())
		_, res, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr2, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(Equal([]string{testApplyRouterRole}))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-router", Namespace: testNamespace}, dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal(testRouterImage))

		lws.Status.Replicas = 1
		lws.Status.UpdatedReplicas = 1
		lws.Status.ReadyReplicas = 1
		lws.Status.ObservedGeneration = lws.Generation
		Expect(k8sClient.Status().Update(ctx, lws)).To(Succeed())
		_, res, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr2, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(BeEmpty())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-router", Namespace: testNamespace}, dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal(testEngineImageV2))
	})

	It("deletes a workload whose kind changed for a still-desired role", func() {
		name := "apply-kind"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof := validRenderProfile("apply-kind-prof")
		roles := []aiv1alpha1.Role{
			prof.Spec.Roles[0],
			{Name: testApplyPrefillRole, Workload: aiv1alpha1.Workload{Kind: aiv1alpha1.WorkloadKindLeaderWorkerSet}, PodTemplate: prof.Spec.Roles[0].PodTemplate},
		}
		prof.Spec.Roles = roles
		r := applyReconciler()
		rr := []renderer.RenderedRole{roleResult(roles[0], 1), roleResult(roles[1], 1)}
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		lws := &leaderworkersetv1.LeaderWorkerSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyPrefillSuffix, Namespace: testNamespace}, lws)).To(Succeed())

		// The prefill role switches to a Deployment; the old LWS must go.
		roles[1].Workload.Kind = aiv1alpha1.WorkloadKindDeployment
		rr2 := []renderer.RenderedRole{roleResult(roles[0], 1), roleResult(roles[1], 1)}
		_, _, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr2, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyPrefillSuffix, Namespace: testNamespace}, lws))).To(BeTrue())
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + testApplyPrefillSuffix, Namespace: testNamespace}, dep)).To(Succeed())
	})
})

var _ = Describe("applyWorkloads gate", func() {
	model := func() *aiv1alpha1.ModelVersion {
		return &aiv1alpha1.ModelVersion{Spec: aiv1alpha1.ModelVersionSpec{
			Model: "m", Version: "v1",
			Storage: aiv1alpha1.ModelStorage{
				Strategy: aiv1alpha1.StorageStrategyHostPath,
				HostPath: &aiv1alpha1.HostPathStorage{Path: testApplyModelPath},
			},
		}}
	}
	build := func(name string) (*aiv1alpha1.InferenceRuntimeProfile, []renderer.RenderedRole) {
		prof := validRenderProfile(name + "-prof")
		prof.Spec.Roles[0].Service = &aiv1alpha1.RoleService{
			Ports: []aiv1alpha1.ServicePort{{Name: testPortName, Port: 8001, TargetPort: ptrTo(intstr.FromString(testPortName))}},
		}
		roles := []aiv1alpha1.Role{
			prof.Spec.Roles[0],
			{Name: testApplyPrefillRole, Workload: aiv1alpha1.Workload{Kind: aiv1alpha1.WorkloadKindDeployment}, PodTemplate: prof.Spec.Roles[0].PodTemplate},
		}
		prof.Spec.Roles = roles
		return prof, []renderer.RenderedRole{roleResult(roles[0], 1), roleResult(roles[1], 1)}
	}

	It("applies only the gated role during a drain", func() {
		name := "apply-drain-gate"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof, rr := build(name)
		r := applyReconciler()
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		// A template change on the backend must not be applied while draining.
		backend := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testApplyPrefillRole, Namespace: testNamespace}, backend)).To(Succeed())
		backendHash := backend.Spec.Template.Annotations[templateHashAnnotationKey]

		rr[1].PodTemplate.Image = testEngineImageV2
		statuses, res, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil,
			&applyGate{onlyRole: testApplyRouterRole, replicas: map[string]int64{testApplyRouterRole: 0}})
		Expect(err).NotTo(HaveOccurred())
		Expect(statuses).To(HaveLen(2))
		Expect(res.Updated).To(HaveKeyWithValue(testApplyRouterRole, true))
		Expect(res.Updated).NotTo(HaveKey(testApplyPrefillRole))

		router := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testApplyRouterRole, Namespace: testNamespace}, router)).To(Succeed())
		Expect(*router.Spec.Replicas).To(BeZero())

		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testApplyPrefillRole, Namespace: testNamespace}, backend)).To(Succeed())
		Expect(backend.Spec.Template.Annotations[templateHashAnnotationKey]).To(Equal(backendHash))
		Expect(backend.Spec.Template.Spec.Containers[0].Image).NotTo(Equal(testEngineImageV2))
	})

	It("scales the gated endpoint to zero without waiting for dependencies", func() {
		name := "apply-drain-deps"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof, rr := build(name)
		prof.Spec.Roles[0].DependsOn = []string{testApplyPrefillRole}
		r := applyReconciler()

		// The router is created only after its dependency is ready.
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		setDeploymentStatus(name+"-"+testApplyPrefillRole, 1, 1, 1)
		_, _, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		// A line change changes both templates; the drain must scale the router
		// down instead of waiting for its backends to converge.
		rr[0].PodTemplate.Image = testEngineImageV2
		rr[1].PodTemplate.Image = testEngineImageV2
		_, res, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil,
			&applyGate{onlyRole: testApplyRouterRole, replicas: map[string]int64{testApplyRouterRole: 0}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(BeEmpty())

		router := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testApplyRouterRole, Namespace: testNamespace}, router)).To(Succeed())
		Expect(*router.Spec.Replicas).To(BeZero())
	})

	It("applies a rollout-strategy-only change", func() {
		name := "apply-rollout-only"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof, rr := build(name)
		r := applyReconciler()
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		rr[0].Rollout = &aiv1alpha1.Rollout{
			MaxSurge:       ptrTo(intstr.FromInt(1)),
			MaxUnavailable: ptrTo(intstr.FromInt(0)),
		}
		_, res, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Updated).To(HaveKeyWithValue(testApplyRouterRole, true))

		router := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testApplyRouterRole, Namespace: testNamespace}, router)).To(Succeed())
		Expect(router.Spec.Strategy.RollingUpdate.MaxSurge).To(Equal(ptrTo(intstr.FromInt(1))))
		Expect(router.Spec.Strategy.RollingUpdate.MaxUnavailable).To(Equal(ptrTo(intstr.FromInt(0))))
	})

	It("applies the backends while holding the endpoint at zero", func() {
		name := "apply-upgrade-gate"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof, rr := build(name)
		r := applyReconciler()
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil,
			&applyGate{onlyRole: testApplyRouterRole, replicas: map[string]int64{testApplyRouterRole: 0}})
		Expect(err).NotTo(HaveOccurred())

		rr[1].PodTemplate.Image = testEngineImageV2
		_, res, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil,
			&applyGate{replicas: map[string]int64{testApplyRouterRole: 0}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Updated).To(HaveKeyWithValue(testApplyPrefillRole, true))

		backend := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testApplyPrefillRole, Namespace: testNamespace}, backend)).To(Succeed())
		Expect(backend.Spec.Template.Spec.Containers[0].Image).To(Equal(testEngineImageV2))

		router := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testApplyRouterRole, Namespace: testNamespace}, router)).To(Succeed())
		Expect(*router.Spec.Replicas).To(BeZero())
	})

	It("updates a backend whose dependency the gate holds at zero", func() {
		name := "apply-upgrade-dep"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof, rr := build(name)
		prof.Spec.Roles[1].DependsOn = []string{testApplyRouterRole}
		r := applyReconciler()
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		setDeploymentStatus(name+"-"+testApplyRouterRole, 1, 1, 1)
		_, _, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		rr[1].PodTemplate.Image = testEngineImageV2
		_, res, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil,
			&applyGate{replicas: map[string]int64{testApplyRouterRole: 0}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Updated).To(HaveKeyWithValue(testApplyPrefillRole, true))

		backend := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testApplyPrefillRole, Namespace: testNamespace}, backend)).To(Succeed())
		Expect(backend.Spec.Template.Spec.Containers[0].Image).To(Equal(testEngineImageV2))
	})

	It("keeps dependency gating for roles the gate does not hold at zero", func() {
		name := "apply-gate-dep"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof, rr := build(name)
		prof.Spec.Roles = append(prof.Spec.Roles, aiv1alpha1.Role{
			Name:        testApplyDecodeRole,
			Workload:    aiv1alpha1.Workload{Kind: aiv1alpha1.WorkloadKindDeployment},
			PodTemplate: prof.Spec.Roles[0].PodTemplate,
		})
		rr = append(rr, roleResult(prof.Spec.Roles[2], 1))
		prof.Spec.Roles[1].DependsOn = []string{testApplyDecodeRole}
		r := applyReconciler()
		gate := &applyGate{replicas: map[string]int64{testApplyRouterRole: 0}}

		// decode is not held at zero by the gate; prefill must wait for it.
		_, res, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, gate)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(Equal([]string{testApplyPrefillRole}))
		prefill := &appsv1.Deployment{}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testApplyPrefillRole, Namespace: testNamespace}, prefill))).To(BeTrue())

		setDeploymentStatus(name+"-"+testApplyDecodeRole, 1, 1, 1)
		_, res, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, gate)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(BeEmpty())

		// Rollout: decode's template changes, so prefill waits until decode's
		// new generation is observed and updated.
		rr[1].PodTemplate.Image = testEngineImageV2
		rr[2].PodTemplate.Image = testEngineImageV2
		_, res, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, gate)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(Equal([]string{testApplyPrefillRole}))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testApplyPrefillRole, Namespace: testNamespace}, prefill)).To(Succeed())
		Expect(prefill.Spec.Template.Spec.Containers[0].Image).NotTo(Equal(testEngineImageV2))

		setDeploymentStatus(name+"-"+testApplyDecodeRole, 1, 1, 1)
		_, res, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, gate)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(BeEmpty())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testApplyPrefillRole, Namespace: testNamespace}, prefill)).To(Succeed())
		Expect(prefill.Spec.Template.Spec.Containers[0].Image).To(Equal(testEngineImageV2))
	})

	It("waits for a dependency's target adoption when creating a dependent during a line change", func() {
		name := "apply-create-dep-target"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		prof, rr := build(name)
		prof.Spec.Roles = append(prof.Spec.Roles, aiv1alpha1.Role{
			Name:        testApplyDecodeRole,
			Workload:    aiv1alpha1.Workload{Kind: aiv1alpha1.WorkloadKindDeployment},
			PodTemplate: prof.Spec.Roles[0].PodTemplate,
		})
		rr = append(rr, roleResult(prof.Spec.Roles[2], 1))
		prof.Spec.Roles[1].DependsOn = []string{testApplyDecodeRole}
		r := applyReconciler()
		gate := &applyGate{replicas: map[string]int64{testApplyRouterRole: 0}}

		_, res, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, gate)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(Equal([]string{testApplyPrefillRole}))

		// The dependency's old generation reports ready, but its template is
		// being updated in this pass: the new dependent must still wait.
		setDeploymentStatus(name+"-"+testApplyDecodeRole, 1, 1, 1)
		rr[2].PodTemplate.Image = testEngineImageV2
		_, res, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, gate)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(Equal([]string{testApplyPrefillRole}))
		prefill := &appsv1.Deployment{}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testApplyPrefillRole, Namespace: testNamespace}, prefill))).To(BeTrue())

		setDeploymentStatus(name+"-"+testApplyDecodeRole, 1, 1, 1)
		_, res, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), nil, nil, gate)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.WaitingDependencies).To(BeEmpty())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testApplyPrefillRole, Namespace: testNamespace}, prefill)).To(Succeed())
	})

	It("preserves the Service engine-version label during a gated phase", func() {
		name := "apply-gate-label"
		Expect(k8sClient.Create(ctx, isvcForApply(name))).To(Succeed())
		Eventually(func() error {
			isvc := &aiv1alpha1.InferenceService{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: testNamespace}, isvc); err != nil {
				return err
			}
			isvc.Status.AppliedEngineVersion = testLineChangeOldLine
			return k8sClient.Status().Update(ctx, isvc)
		}, "15s", "200ms").Should(Succeed())

		prof, rr := build(name)
		prof.Spec.Roles[1].Service = &aiv1alpha1.RoleService{
			Ports: []aiv1alpha1.ServicePort{{Name: testPortName, Port: 8001, TargetPort: ptrTo(intstr.FromString(testPortName))}},
		}
		runtimes := map[string]renderer.RoleRuntime{
			testApplyPrefillRole: {Line: testLineChangeNewLine},
		}
		r := applyReconciler()
		gate := &applyGate{replicas: map[string]int64{testApplyRouterRole: 0}}
		_, _, err := r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), runtimes, nil, gate)
		Expect(err).NotTo(HaveOccurred())
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testApplyPrefillRole, Namespace: testNamespace}, svc)).To(Succeed())
		Expect(svc.Labels).To(HaveKeyWithValue(engineVersionLabelKey, testLineChangeOldLine))

		_, _, err = r.applyWorkloadsGated(ctx, mustGetISVC(ctx, name), prof, &renderer.Result{Roles: rr, Overrides: map[string]string{}}, roleModelsFor(prof, model()), runtimes, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name + "-" + testApplyPrefillRole, Namespace: testNamespace}, svc)).To(Succeed())
		Expect(svc.Labels).To(HaveKeyWithValue(engineVersionLabelKey, testLineChangeNewLine))
	})
})
