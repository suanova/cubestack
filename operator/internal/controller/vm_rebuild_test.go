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
	"maps"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ipamv1alpha1 "github.com/suanova/cubestack/api/ipam/v1alpha1"
	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

func rebuildTestEnv() *aiv1alpha1.VMEnvironment {
	env := vmTestEnvironment()
	env.Status.Phase = &aiv1alpha1.VMPhase{
		Name:    aiv1alpha1.VMPhaseRunning,
		Reason:  reasonReady,
		Message: "The environment is ready",
	}
	env.Status.Node = vmTestNodeName
	env.Status.IP = vmTestUnderlayAddress
	return env
}

func rebuildTestVM(env *aiv1alpha1.VMEnvironment) *unstructured.Unstructured {
	vm := newVirtualMachineObject()
	vm.SetName(env.Name)
	vm.SetNamespace(env.Namespace)
	vm.SetUID(types.UID("vm-" + env.Name))
	Expect(unstructured.SetNestedField(vm.Object, true, specField, runningField)).To(Succeed())
	ownedBy(vm, env)
	return vm
}

const (
	rebuildNodeNameField     = "nodeName"
	rebuildNodeBName         = "node-b"
	rebuildSchedulingReason  = "Scheduling"
	rebuildSchedulingMessage = "The guest is being scheduled"
	rebuildRBDDriver         = "rbd.csi.ceph.com"
	rebuildZoneLabel         = "topology.kubernetes.io/zone"
	rebuildZoneValue         = "zone-a"
	rebuildHostnameA         = "host-a"
	rebuildMigrationMessage  = "migration completed"
)

func rebuildTestVMI(env *aiv1alpha1.VMEnvironment, node string, extraStatus map[string]any) *unstructured.Unstructured {
	vmi := newVMIObject()
	vmi.SetName(env.Name)
	vmi.SetNamespace(env.Namespace)
	vmi.SetLabels(vmLabels(env.Name))
	vmi.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: virtualMachineGVK.GroupVersion().String(),
		Kind:       virtualMachineGVK.Kind,
		Name:       env.Name,
		UID:        types.UID("vm-" + env.Name),
		Controller: ptrTo(true),
	}})
	status := map[string]any{phaseField: vmiPhaseRunning, rebuildNodeNameField: node}
	maps.Copy(status, extraStatus)
	vmi.Object[statusField] = status
	return vmi
}

func rebuildActiveAnnotations(startedAt time.Time) map[string]string {
	return map[string]string{
		vmRebuildStartedAnnotation:  startedAt.UTC().Format(time.RFC3339),
		vmRebuildFromNodeAnnotation: vmTestNodeName,
	}
}

func rebuildRootClaim(env *aiv1alpha1.VMEnvironment, volumeName string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: vmRootDiskName(env), Namespace: env.Namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: volumeName,
		},
	}
}

func rebuildTestNode(name string, nodeLabels map[string]string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: nodeLabels},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

var _ = Describe("VMEnvironment node-failure rebuild", func() {
	It("opens the rebuild clock when the instance is gone and requeues while it waits", func() {
		env := rebuildTestEnv()
		vm := rebuildTestVM(env)
		r, c, _ := newLifecycleReconciler(env, vm)

		now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		desired := env.DeepCopy()
		result, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, now)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(vmRebuildOutcome{}))
		Expect(result.RequeueAfter).To(Equal(vmPollInterval))
		Expect(desired.Status.Node).To(BeEmpty())

		stored := &aiv1alpha1.VMEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Annotations).To(HaveKeyWithValue(vmRebuildStartedAnnotation, now.Format(time.RFC3339)))
		Expect(stored.Annotations).To(HaveKeyWithValue(vmRebuildFromNodeAnnotation, vmTestNodeName))
	})

	It("completes an active rebuild once the instance is scheduled again and raises Rebuilt", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		env.Annotations = rebuildActiveAnnotations(started)
		vm := rebuildTestVM(env)
		vmi := rebuildTestVMI(env, rebuildNodeBName, nil)
		r, c, emitted := newLifecycleReconciler(env, vm, vmi)

		desired := env.DeepCopy()
		_, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.rebuiltFrom).To(Equal(vmTestNodeName))
		Expect(outcome.rebuiltTo).To(Equal(rebuildNodeBName))
		Expect(outcome.clearRebuildState).To(BeTrue())
		Expect(desired.Status.Node).To(Equal(rebuildNodeBName))

		stored := &aiv1alpha1.VMEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Annotations).To(HaveKey(vmRebuildStartedAnnotation),
			"the marker stays until Reconcile has stored the completion")

		Expect(r.writeVMRebuildState(ctx, stored, "", "", "")).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Annotations).NotTo(HaveKey(vmRebuildStartedAnnotation))
		Expect(stored.Annotations).NotTo(HaveKey(vmRebuildFromNodeAnnotation))

		r.emitVMRebuildOutcome(stored, outcome)
		Eventually(emitted).Should(Receive(And(
			ContainSubstring(corev1.EventTypeWarning),
			ContainSubstring(reasonVMRebuilt),
			ContainSubstring(rebuildNodeBName),
			ContainSubstring(vmTestNodeName),
		)))
	})

	It("keeps the stored node when the guest cannot be read", func() {
		env := rebuildTestEnv()
		vm := rebuildTestVM(env)
		c := fake.NewClientBuilder().WithScheme(testScheme).
			WithStatusSubresource(&aiv1alpha1.VMEnvironment{}, &ipamv1alpha1.IPClaim{}).
			WithObjects(env, vm).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object,
					opts ...client.GetOption,
				) error {
					if obj.GetObjectKind().GroupVersionKind() == virtualMachineInstanceGVK {
						return errors.New("apiserver unavailable")
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).Build()
		r, _, _ := newLifecycleReconciler(env)
		r.Client, r.APIReader = c, c

		desired := env.DeepCopy()
		desired.Status.Node = ""
		_, _, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, time.Now())
		Expect(err).To(HaveOccurred())
		Expect(desired.Status.Node).To(Equal(vmTestNodeName),
			"the stored node is restored so the retry still sees the node failure")
	})

	It("keeps the stored node when the lost node's hostname cannot be read", func() {
		env := rebuildTestEnv()
		vm := rebuildTestVM(env)
		c := fake.NewClientBuilder().WithScheme(testScheme).
			WithStatusSubresource(&aiv1alpha1.VMEnvironment{}, &ipamv1alpha1.IPClaim{}).
			WithObjects(env, vm).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object,
					opts ...client.GetOption,
				) error {
					if _, ok := obj.(*corev1.Node); ok {
						return errors.New("apiserver unavailable")
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).Build()
		r, _, _ := newLifecycleReconciler(env)
		r.Client, r.APIReader = c, c

		desired := env.DeepCopy()
		desired.Status.Node = ""
		_, _, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, time.Now())
		Expect(err).To(MatchError(ContainSubstring("apiserver unavailable")))
		Expect(desired.Status.Node).To(Equal(vmTestNodeName),
			"the stored node is restored so the retry still sees the node failure")
	})

	It("keeps the stored node when storing the rebuild clock fails", func() {
		env := rebuildTestEnv()
		vm := rebuildTestVM(env)
		c := fake.NewClientBuilder().WithScheme(testScheme).
			WithStatusSubresource(&aiv1alpha1.VMEnvironment{}, &ipamv1alpha1.IPClaim{}).
			WithObjects(env, vm).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch,
					opts ...client.PatchOption,
				) error {
					if _, ok := obj.(*aiv1alpha1.VMEnvironment); ok {
						return errors.New("apiserver unavailable")
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
		r, _, _ := newLifecycleReconciler(env)
		r.Client, r.APIReader = c, c

		desired := env.DeepCopy()
		desired.Status.Node = ""
		_, _, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, time.Now())
		Expect(err).To(MatchError(ContainSubstring("apiserver unavailable")))
		Expect(desired.Status.Node).To(Equal(vmTestNodeName),
			"the stored node is restored so the retry still sees the node failure")
	})

	It("keeps the stored node when a reconcile step fails after observation", func() {
		env := underlayEnvironment()
		env.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhaseRunning, Reason: reasonReady}
		env.Status.Node = vmTestNodeName
		env.Annotations = map[string]string{
			vmMigrateRequestedAnnotation: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC).Format(time.RFC3339),
		}
		claim := underlayClaim(env, vmTestUnderlayPool)
		setUnderlayClaimReady(claim, metav1.ConditionTrue, ipamv1alpha1.ReasonBound, "address bound")
		objs := append(underlayPlatform(), env, claim, underlayTestPool())
		c := fake.NewClientBuilder().WithScheme(testScheme).
			WithStatusSubresource(&aiv1alpha1.VMEnvironment{}, &ipamv1alpha1.IPClaim{}).
			WithObjects(objs...).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object,
					opts ...client.GetOption,
				) error {
					if obj.GetObjectKind().GroupVersionKind() == virtualMachineInstanceMigrationGVK {
						return errors.New("apiserver unavailable")
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).Build()
		r, _, _ := newLifecycleReconciler(objs...)
		r.Client, r.APIReader = c, c
		mapper := meta.NewDefaultRESTMapper(nil)
		mapper.Add(ipamv1alpha1.GroupVersion.WithKind("IPClaim"), meta.RESTScopeNamespace)
		mapper.Add(ipamv1alpha1.GroupVersion.WithKind("IPPool"), meta.RESTScopeRoot)
		mapper.Add(virtualMachineGVK, meta.RESTScopeNamespace)
		mapper.Add(dataVolumeGVK, meta.RESTScopeNamespace)
		r.RESTMapper = mapper
		r.Config.KubeVirtNamespace = testKubeVirtNamespace
		r.Config.KubeVirtName = testKubeVirtName

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).To(MatchError(ContainSubstring("apiserver unavailable")))

		stored := &aiv1alpha1.VMEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Status.Node).To(Equal(vmTestNodeName),
			"a failed pass leaves the stored node for the retry to detect")
	})

	It("clears the rebuild clock without a Rebuilt event when the instance returns on its old node", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		env.Annotations = rebuildActiveAnnotations(started)
		vm := rebuildTestVM(env)
		vmi := rebuildTestVMI(env, vmTestNodeName, nil)
		r, _, emitted := newLifecycleReconciler(env, vm, vmi)

		desired := env.DeepCopy()
		desired.Status.Node = ""
		_, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(vmRebuildOutcome{clearRebuildState: true}))
		Expect(desired.Status.Node).To(Equal(vmTestNodeName))
		r.emitVMRebuildOutcome(env, outcome)
		Consistently(emitted).ShouldNot(Receive())
	})

	It("records an immediate rebuild when KubeVirt already moved the instance between passes", func() {
		env := rebuildTestEnv()
		vm := rebuildTestVM(env)
		vmi := rebuildTestVMI(env, rebuildNodeBName, nil)
		r, c, emitted := newLifecycleReconciler(env, vm, vmi)

		desired := env.DeepCopy()
		_, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.rebuiltFrom).To(Equal(vmTestNodeName))
		Expect(outcome.rebuiltTo).To(Equal(rebuildNodeBName))
		Expect(desired.Status.Node).To(Equal(rebuildNodeBName))
		Expect(desired.Status.Phase.Reason).To(Equal(reasonReady))

		stored := &aiv1alpha1.VMEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Annotations).NotTo(HaveKey(vmRebuildStartedAnnotation))

		r.emitVMRebuildOutcome(stored, outcome)
		Eventually(emitted).Should(Receive(ContainSubstring(reasonVMRebuilt)))
	})

	It("fails a rebuild whose system disk is bound to a node", func() {
		now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		vm := rebuildTestVM(env)
		claim := rebuildRootClaim(env, "pv-local")
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-local"},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					Local: &corev1.LocalVolumeSource{Path: "/var/lib/local-path"},
				},
				NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{
						MatchExpressions: []corev1.NodeSelectorRequirement{{
							Key: gpuTestHostnameLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{vmTestNodeName},
						}},
					}},
				}},
			},
		}
		r, c, _ := newLifecycleReconciler(env, vm, claim, pv)

		desired := env.DeepCopy()
		desired.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: rebuildSchedulingReason,
			Message: rebuildSchedulingMessage}
		desired.Status.Endpoints = []aiv1alpha1.Endpoint{{Name: "console", Address: "https://example.test"}}
		_, _, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, now)
		Expect(err).NotTo(HaveOccurred())

		Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(desired.Status.Phase.Reason).To(Equal(reasonVMStorageUnavailable))
		Expect(desired.Status.Phase.Message).To(ContainSubstring("bound to a node"))
		Expect(desired.Status.Phase.Message).To(ContainSubstring("pv-local"))
		Expect(desired.Status.Migration).To(BeNil())
		Expect(desired.Status.IP).To(Equal(vmTestUnderlayAddress), "the preserved address is not withdrawn by a disk failure")
		Expect(desired.Status.Endpoints).To(BeEmpty())
		storage := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionStorageReady)
		Expect(storage).NotTo(BeNil())
		Expect(storage.Status).To(Equal(metav1.ConditionFalse))
		Expect(storage.Reason).To(Equal(reasonVMStorageUnavailable))
		ready := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(reasonVMStorageUnavailable))

		stored := &aiv1alpha1.VMEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Annotations).To(HaveKey(vmRebuildStartedAnnotation), "the clock stays open until the guest is placed")

		// The disk stays unavailable on the next pass: the stored failure is
		// reasserted without renewing its transition time, and an unchanged
		// StorageReady failure keeps its transition time even when ordinary
		// reconciliation set the condition healthy first.
		env.Status.Phase = desired.Status.Phase.DeepCopy()
		env.Status.Conditions = desired.Status.Conditions
		next := env.DeepCopy()
		next.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: rebuildSchedulingReason,
			Message: rebuildSchedulingMessage}
		setVMCondition(&next.Status.Conditions, aiv1alpha1.ConditionStorageReady, true, reasonReady, "The system disk is ready")
		_, _, err = r.reconcileVMRebuild(ctx, env, next, ctrl.Result{}, now.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(next.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(next.Status.Phase.Reason).To(Equal(reasonVMStorageUnavailable))
		Expect(next.Status.Phase.LastTransitionTime.Equal(desired.Status.Phase.LastTransitionTime)).To(BeTrue())
		storageBefore := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionStorageReady)
		storageNext := meta.FindStatusCondition(next.Status.Conditions, aiv1alpha1.ConditionStorageReady)
		Expect(storageNext).NotTo(BeNil())
		Expect(storageNext.LastTransitionTime.Equal(&storageBefore.LastTransitionTime)).To(BeTrue())

		// The disk failure still takes precedence once the rebuild deadline has
		// passed: it names the actionable cause.
		env.Status.Phase = next.Status.Phase.DeepCopy()
		late := env.DeepCopy()
		late.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: rebuildSchedulingReason,
			Message: rebuildSchedulingMessage}
		_, lateOutcome, err := r.reconcileVMRebuild(ctx, env, late, ctrl.Result{}, now.Add(30*time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(late.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(late.Status.Phase.Reason).To(Equal(reasonVMStorageUnavailable))
		Expect(lateOutcome.timeoutMessage).To(BeEmpty())
	})

	It("allows a rebuild when the system disk's node affinity matches another node", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		env.Annotations = rebuildActiveAnnotations(started)
		vm := rebuildTestVM(env)
		claim := rebuildRootClaim(env, "pv-zone")
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-zone"},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{Driver: rebuildRBDDriver},
				},
				NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{
						MatchExpressions: []corev1.NodeSelectorRequirement{{
							Key: rebuildZoneLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{rebuildZoneValue},
						}},
					}},
				}},
			},
		}
		nodeA := rebuildTestNode(vmTestNodeName, map[string]string{rebuildZoneLabel: rebuildZoneValue})
		nodeB := rebuildTestNode(rebuildNodeBName, map[string]string{rebuildZoneLabel: rebuildZoneValue})
		r, _, _ := newLifecycleReconciler(env, vm, claim, pv, nodeA, nodeB)

		desired := env.DeepCopy()
		desired.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: rebuildSchedulingReason,
			Message: rebuildSchedulingMessage}
		_, _, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhasePending))
		Expect(desired.Status.Phase.Reason).To(Equal(rebuildSchedulingReason))
	})

	It("fails a rebuild when the system disk's node affinity matches only the lost node", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		env.Annotations = rebuildActiveAnnotations(started)
		vm := rebuildTestVM(env)
		claim := rebuildRootClaim(env, "pv-node")
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-node"},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{Driver: rebuildRBDDriver},
				},
				NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{
						MatchExpressions: []corev1.NodeSelectorRequirement{{
							Key: gpuTestHostnameLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{vmTestNodeName},
						}},
					}},
				}},
			},
		}
		nodeA := rebuildTestNode(vmTestNodeName, map[string]string{gpuTestHostnameLabel: vmTestNodeName})
		nodeB := rebuildTestNode(rebuildNodeBName, map[string]string{gpuTestHostnameLabel: rebuildNodeBName})
		r, _, _ := newLifecycleReconciler(env, vm, claim, pv, nodeA, nodeB)

		desired := env.DeepCopy()
		desired.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: rebuildSchedulingReason,
			Message: rebuildSchedulingMessage}
		_, _, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(desired.Status.Phase.Reason).To(Equal(reasonVMStorageUnavailable))
	})

	It("resolves the lost node's hostname label when matching PV node affinity", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		env.Annotations = rebuildActiveAnnotations(started)
		vm := rebuildTestVM(env)
		claim := rebuildRootClaim(env, "pv-hostname")
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-hostname"},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{Driver: rebuildRBDDriver},
				},
				NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{
						MatchExpressions: []corev1.NodeSelectorRequirement{{
							Key: gpuTestHostnameLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{rebuildHostnameA},
						}},
					}},
				}},
			},
		}
		nodeA := rebuildTestNode(vmTestNodeName, map[string]string{gpuTestHostnameLabel: rebuildHostnameA})
		nodeB := rebuildTestNode(rebuildNodeBName, map[string]string{gpuTestHostnameLabel: "host-b"})
		r, _, _ := newLifecycleReconciler(env, vm, claim, pv, nodeA, nodeB)

		desired := env.DeepCopy()
		desired.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: rebuildSchedulingReason,
			Message: rebuildSchedulingMessage}
		_, _, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(desired.Status.Phase.Reason).To(Equal(reasonVMStorageUnavailable))
	})

	It("keeps the lost node's hostname after the Node is deleted to classify its disk", func() {
		now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		vm := rebuildTestVM(env)
		nodeA := rebuildTestNode(vmTestNodeName, map[string]string{gpuTestHostnameLabel: rebuildHostnameA})
		r, c, _ := newLifecycleReconciler(env, vm, nodeA)

		desired := env.DeepCopy()
		_, _, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, now)
		Expect(err).NotTo(HaveOccurred())
		stored := &aiv1alpha1.VMEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Annotations).To(HaveKeyWithValue(vmRebuildFromHostnameAnnotation, rebuildHostnameA))

		Expect(c.Delete(ctx, nodeA)).To(Succeed())
		claim := rebuildRootClaim(env, "pv-hostname-deleted")
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-hostname-deleted"},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{Driver: rebuildRBDDriver},
				},
				NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{
						MatchExpressions: []corev1.NodeSelectorRequirement{{
							Key: gpuTestHostnameLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{rebuildHostnameA},
						}},
					}},
				}},
			},
		}
		Expect(c.Create(ctx, claim)).To(Succeed())
		Expect(c.Create(ctx, pv)).To(Succeed())

		next := stored.DeepCopy()
		next.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: rebuildSchedulingReason,
			Message: rebuildSchedulingMessage}
		_, _, err = r.reconcileVMRebuild(ctx, stored, next, ctrl.Result{}, now.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(next.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(next.Status.Phase.Reason).To(Equal(reasonVMStorageUnavailable))
	})

	It("keeps the lost node's hostname when the Node is deleted before the rebuild clock starts", func() {
		now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		vm := rebuildTestVM(env)
		vmi := rebuildTestVMI(env, vmTestNodeName, nil)
		nodeA := rebuildTestNode(vmTestNodeName, map[string]string{gpuTestHostnameLabel: rebuildHostnameA})
		r, c, _ := newLifecycleReconciler(env, vm, vmi, nodeA)

		desired := env.DeepCopy()
		_, err := r.observeAndPublish(ctx, desired, env, vmRuntimeState{
			vm: vm, vmi: vmi, nodes: []corev1.Node{*nodeA},
			storagePhase: diskPhaseReady, guestAgentExpected: true,
			ssh: vmSSHProbeState{probed: true, reachable: true},
			now: now, bootTimeout: time.Hour,
		}, vmRouteState{ready: true}, true, false)
		Expect(err).NotTo(HaveOccurred())

		stored := &aiv1alpha1.VMEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Annotations).To(HaveKeyWithValue(vmNodeHostnameAnnotation, rebuildHostnameA))
		Expect(stored.Annotations).To(HaveKeyWithValue(vmNodeHostnameNodeAnnotation, vmTestNodeName))

		Expect(c.Delete(ctx, nodeA)).To(Succeed())
		Expect(c.Delete(ctx, vmi)).To(Succeed())
		claim := rebuildRootClaim(env, "pv-hostname-deleted-early")
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-hostname-deleted-early"},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{Driver: rebuildRBDDriver},
				},
				NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{
						MatchExpressions: []corev1.NodeSelectorRequirement{{
							Key: gpuTestHostnameLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{rebuildHostnameA},
						}},
					}},
				}},
			},
		}
		Expect(c.Create(ctx, claim)).To(Succeed())
		Expect(c.Create(ctx, pv)).To(Succeed())

		next := stored.DeepCopy()
		next.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: rebuildSchedulingReason,
			Message: rebuildSchedulingMessage}
		_, _, err = r.reconcileVMRebuild(ctx, stored, next, ctrl.Result{}, now.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(next.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(next.Status.Phase.Reason).To(Equal(reasonVMStorageUnavailable))
	})

	It("keeps a rebuild pending when the system disk's node affinity matches only the lost node", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		env.Annotations = rebuildActiveAnnotations(started)
		vm := rebuildTestVM(env)
		claim := rebuildRootClaim(env, "pv-zone-only")
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-zone-only"},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{Driver: rebuildRBDDriver},
				},
				NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{
						MatchExpressions: []corev1.NodeSelectorRequirement{{
							Key: rebuildZoneLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{rebuildZoneValue},
						}},
					}},
				}},
			},
		}
		nodeA := rebuildTestNode(vmTestNodeName, map[string]string{rebuildZoneLabel: rebuildZoneValue})
		r, _, _ := newLifecycleReconciler(env, vm, claim, pv, nodeA)

		desired := env.DeepCopy()
		desired.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: rebuildSchedulingReason,
			Message: rebuildSchedulingMessage}
		_, _, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhasePending))
		Expect(desired.Status.Phase.Reason).To(Equal(rebuildSchedulingReason))
	})

	It("allows a rebuild whose system disk is an RBD RWX volume", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		env.Annotations = rebuildActiveAnnotations(started)
		vm := rebuildTestVM(env)
		claim := rebuildRootClaim(env, "pv-rbd")
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-rbd"},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{Driver: rebuildRBDDriver},
				},
			},
		}
		r, _, _ := newLifecycleReconciler(env, vm, claim, pv)

		desired := env.DeepCopy()
		desired.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: rebuildSchedulingReason,
			Message: rebuildSchedulingMessage}
		_, _, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhasePending))
		Expect(desired.Status.Phase.Reason).To(Equal(rebuildSchedulingReason))
	})

	It("fails a rebuild past the timeout with the underlying cause and raises one Warning", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		env.Annotations = rebuildActiveAnnotations(started)
		vm := rebuildTestVM(env)
		r, _, emitted := newLifecycleReconciler(env, vm)

		desired := env.DeepCopy()
		desired.Status.Phase = &aiv1alpha1.VMPhase{
			Name:    aiv1alpha1.VMPhasePending,
			Reason:  vmReasonIPPoolExhausted,
			Message: "IPAM reported ReasonRangeExhausted: range exhausted",
		}
		desired.Status.Endpoints = []aiv1alpha1.Endpoint{{Name: "console", Address: "https://example.test"}}
		past := started.Add(15*time.Minute + time.Second)
		_, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, past)
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(desired.Status.Phase.Reason).To(Equal(reasonVMRebuildTimeout))
		Expect(desired.Status.Phase.Message).To(ContainSubstring("15m"))
		Expect(desired.Status.Phase.Message).To(ContainSubstring(vmReasonIPPoolExhausted))
		Expect(desired.Status.Phase.Message).To(ContainSubstring("range exhausted"))
		Expect(desired.Status.Migration).To(BeNil())
		Expect(desired.Status.Endpoints).To(BeEmpty())
		ready := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(reasonVMRebuildTimeout))
		Expect(outcome.timeoutMessage).NotTo(BeEmpty())

		r.emitVMRebuildOutcome(env, outcome)
		Eventually(emitted).Should(Receive(And(
			ContainSubstring(corev1.EventTypeWarning),
			ContainSubstring(reasonVMRebuildTimeout),
		)))

		// The next pass still computes Pending in the ordinary flow; the stored
		// timeout is reasserted without renewing its transition time or repeating
		// the event.
		env.Status.Phase = desired.Status.Phase.DeepCopy()
		next := env.DeepCopy()
		next.Status.Phase = &aiv1alpha1.VMPhase{
			Name:    aiv1alpha1.VMPhasePending,
			Reason:  vmReasonIPPoolExhausted,
			Message: "IPAM reported ReasonRangeExhausted: range exhausted",
		}
		_, nextOutcome, err := r.reconcileVMRebuild(ctx, env, next, ctrl.Result{}, past.Add(vmPollInterval))
		Expect(err).NotTo(HaveOccurred())
		Expect(next.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(next.Status.Phase.Reason).To(Equal(reasonVMRebuildTimeout))
		Expect(next.Status.Phase.LastTransitionTime.Equal(desired.Status.Phase.LastTransitionTime)).To(BeTrue())
		Expect(nextOutcome.timeoutMessage).To(BeEmpty())
		r.emitVMRebuildOutcome(env, nextOutcome)
		Consistently(emitted).ShouldNot(Receive())
	})

	It("preserves an unrelated Failed phase past the rebuild deadline", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		env.Annotations = rebuildActiveAnnotations(started)
		vm := rebuildTestVM(env)
		r, _, _ := newLifecycleReconciler(env, vm)

		desired := env.DeepCopy()
		desired.Status.Phase = &aiv1alpha1.VMPhase{
			Name:    aiv1alpha1.VMPhaseFailed,
			Reason:  "ImportFailed",
			Message: "the system disk could not be populated",
		}
		_, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(16*time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(desired.Status.Phase.Reason).To(Equal("ImportFailed"))
		Expect(desired.Status.Phase.Message).To(Equal("the system disk could not be populated"))
		Expect(outcome.timeoutMessage).To(BeEmpty())
	})

	It("preserves the timeout transition time when the waiting message changes", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		transition := metav1.NewTime(started.Add(15 * time.Minute))
		env := rebuildTestEnv()
		env.Annotations = rebuildActiveAnnotations(started)
		env.Status.Phase = &aiv1alpha1.VMPhase{
			Name:               aiv1alpha1.VMPhaseFailed,
			Reason:             reasonVMRebuildTimeout,
			Message:            "The guest was not rebuilt on another node within 15m: no GPU card was free",
			LastTransitionTime: &transition,
		}
		vm := rebuildTestVM(env)
		r, _, _ := newLifecycleReconciler(env, vm)

		desired := env.DeepCopy()
		desired.Status.Phase = &aiv1alpha1.VMPhase{
			Name:    aiv1alpha1.VMPhasePending,
			Reason:  vmReasonInsufficientGpu,
			Message: "2 GPU cards requested, 1 is free",
		}
		_, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(16*time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(desired.Status.Phase.Reason).To(Equal(reasonVMRebuildTimeout))
		Expect(desired.Status.Phase.Message).To(ContainSubstring("1 is free"))
		Expect(desired.Status.Phase.LastTransitionTime.Equal(&transition)).To(BeTrue())
		Expect(outcome.timeoutMessage).To(BeEmpty())
	})

	It("does not claim a live migration as a rebuild or touch status.migration", func() {
		migration := &aiv1alpha1.VMMigrationStatus{
			State:              vmMigrationSucceeded,
			SourceNode:         vmTestNodeName,
			TargetNode:         rebuildNodeBName,
			Message:            rebuildMigrationMessage,
			LastTransitionTime: metav1.NewTime(time.Date(2026, 12, 28, 9, 30, 0, 0, time.UTC)),
		}
		env := rebuildTestEnv()
		env.Status.Migration = migration
		vm := rebuildTestVM(env)
		vmi := rebuildTestVMI(env, rebuildNodeBName, map[string]any{
			"migrationState": map[string]any{"completed": true},
		})
		r, c, emitted := newLifecycleReconciler(env, vm, vmi)

		desired := env.DeepCopy()
		_, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(vmRebuildOutcome{}))
		Expect(desired.Status.Migration).To(Equal(migration))

		stored := &aiv1alpha1.VMEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Annotations).NotTo(HaveKey(vmRebuildStartedAnnotation))
		r.emitVMRebuildOutcome(stored, outcome)
		Consistently(emitted).ShouldNot(Receive())

		// A migration still running explains an unscheduled or moved instance even
		// before its target appears.
		env2 := rebuildTestEnv()
		env2.Status.Migration = migration
		env2.Status.Migration.State = reasonRunning
		env2.Status.Migration.TargetNode = ""
		r2, _, emitted2 := newLifecycleReconciler(env2, vm)
		desired2 := env2.DeepCopy()
		_, outcome2, err := r2.reconcileVMRebuild(ctx, env2, desired2, ctrl.Result{}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome2).To(Equal(vmRebuildOutcome{}))
		Expect(desired2.Status.Migration).To(Equal(env2.Status.Migration))
		Expect(desired2.Status.Node).To(Equal(vmTestNodeName))
		r2.emitVMRebuildOutcome(env2, outcome2)
		Consistently(emitted2).ShouldNot(Receive())
	})

	It("does not let a successful migration from another node suppress a later rebuild", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		env.Status.Node = "node-c"
		env.Status.Migration = &aiv1alpha1.VMMigrationStatus{
			State:              vmMigrationSucceeded,
			SourceNode:         "node-a",
			TargetNode:         rebuildNodeBName,
			Message:            rebuildMigrationMessage,
			LastTransitionTime: metav1.NewTime(started.Add(-time.Minute)),
		}
		env.Annotations = map[string]string{
			vmRebuildStartedAnnotation:  started.UTC().Format(time.RFC3339),
			vmRebuildFromNodeAnnotation: "node-c",
		}
		vm := rebuildTestVM(env)
		vmi := rebuildTestVMI(env, rebuildNodeBName, nil)
		r, _, emitted := newLifecycleReconciler(env, vm, vmi)

		desired := env.DeepCopy()
		_, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.rebuiltFrom).To(Equal("node-c"))
		Expect(outcome.rebuiltTo).To(Equal(rebuildNodeBName))
		Expect(outcome.clearRebuildState).To(BeTrue())
		Expect(desired.Status.Node).To(Equal(rebuildNodeBName))
		r.emitVMRebuildOutcome(env, outcome)
		Eventually(emitted).Should(Receive(ContainSubstring(reasonVMRebuilt)))
	})

	It("does not let a completed migrationState suppress a later rebuild", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		env.Annotations = rebuildActiveAnnotations(started)
		vm := rebuildTestVM(env)
		vmi := rebuildTestVMI(env, rebuildNodeBName, map[string]any{
			vmMigrationStateField: map[string]any{vmMigrationCompletedField: true},
		})
		r, _, _ := newLifecycleReconciler(env, vm, vmi)

		desired := env.DeepCopy()
		_, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.rebuiltFrom).To(Equal(vmTestNodeName))
		Expect(outcome.rebuiltTo).To(Equal(rebuildNodeBName))
	})

	It("does not claim an external live migration completed on the VMI as a rebuild", func() {
		env := rebuildTestEnv()
		vm := rebuildTestVM(env)
		vmi := rebuildTestVMI(env, rebuildNodeBName, map[string]any{
			vmMigrationStateField: map[string]any{
				vmMigrationCompletedField:  true,
				vmMigrationSourceNodeField: vmTestNodeName,
				vmMigrationTargetNodeField: rebuildNodeBName,
			},
		})
		r, c, emitted := newLifecycleReconciler(env, vm, vmi)

		desired := env.DeepCopy()
		desired.Status.Node = rebuildNodeBName
		_, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(vmRebuildOutcome{}))
		Expect(desired.Status.Node).To(Equal(rebuildNodeBName))

		stored := &aiv1alpha1.VMEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Annotations).NotTo(HaveKey(vmRebuildStartedAnnotation))
		r.emitVMRebuildOutcome(stored, outcome)
		Consistently(emitted).ShouldNot(Receive())
	})

	It("does not let a completed migrationState for another move suppress a rebuild", func() {
		env := rebuildTestEnv()
		vm := rebuildTestVM(env)
		vmi := rebuildTestVMI(env, rebuildNodeBName, map[string]any{
			vmMigrationStateField: map[string]any{
				vmMigrationCompletedField:  true,
				vmMigrationSourceNodeField: vmMigrationNodeC,
				vmMigrationTargetNodeField: rebuildNodeBName,
			},
		})
		r, _, _ := newLifecycleReconciler(env, vm, vmi)

		desired := env.DeepCopy()
		_, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.rebuiltFrom).To(Equal(vmTestNodeName))
		Expect(outcome.rebuiltTo).To(Equal(rebuildNodeBName))
	})

	It("does not let a stale completed migrationState suppress an active rebuild", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		env.Annotations = rebuildActiveAnnotations(started)
		vm := rebuildTestVM(env)
		vmi := rebuildTestVMI(env, rebuildNodeBName, map[string]any{
			vmMigrationStateField: map[string]any{
				vmMigrationCompletedField:    true,
				vmMigrationSourceNodeField:   vmTestNodeName,
				vmMigrationTargetNodeField:   rebuildNodeBName,
				vmMigrationEndTimestampField: started.Add(-time.Hour).Format(time.RFC3339),
			},
		})
		r, _, _ := newLifecycleReconciler(env, vm, vmi)

		desired := env.DeepCopy()
		_, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.rebuiltFrom).To(Equal(vmTestNodeName))
		Expect(outcome.rebuiltTo).To(Equal(rebuildNodeBName))
	})

	It("does not let an older successful migration suppress a later rebuild on the same nodes", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		env.Status.Migration = &aiv1alpha1.VMMigrationStatus{
			State:              vmMigrationSucceeded,
			SourceNode:         vmTestNodeName,
			TargetNode:         rebuildNodeBName,
			Message:            rebuildMigrationMessage,
			LastTransitionTime: metav1.NewTime(started.Add(-time.Hour)),
		}
		env.Annotations = rebuildActiveAnnotations(started)
		vm := rebuildTestVM(env)
		vmi := rebuildTestVMI(env, rebuildNodeBName, nil)
		r, _, emitted := newLifecycleReconciler(env, vm, vmi)

		desired := env.DeepCopy()
		_, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.rebuiltFrom).To(Equal(vmTestNodeName))
		Expect(outcome.rebuiltTo).To(Equal(rebuildNodeBName))
		Expect(outcome.clearRebuildState).To(BeTrue())
		r.emitVMRebuildOutcome(env, outcome)
		Eventually(emitted).Should(Receive(ContainSubstring(reasonVMRebuilt)))
	})

	It("does not let an older successful migration suppress an immediate rebuild", func() {
		migrated := time.Date(2026, 12, 28, 9, 30, 0, 0, time.UTC)
		env := rebuildTestEnv()
		env.Status.Migration = &aiv1alpha1.VMMigrationStatus{
			State:              vmMigrationSucceeded,
			SourceNode:         vmTestNodeName,
			TargetNode:         rebuildNodeBName,
			Message:            rebuildMigrationMessage,
			LastTransitionTime: metav1.NewTime(migrated),
		}
		vm := rebuildTestVM(env)
		vmi := rebuildTestVMI(env, rebuildNodeBName, nil)
		vmi.SetCreationTimestamp(metav1.NewTime(migrated.Add(time.Minute)))
		r, _, emitted := newLifecycleReconciler(env, vm, vmi)

		desired := env.DeepCopy()
		_, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, migrated.Add(2*time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome.rebuiltFrom).To(Equal(vmTestNodeName))
		Expect(outcome.rebuiltTo).To(Equal(rebuildNodeBName))
		r.emitVMRebuildOutcome(env, outcome)
		Eventually(emitted).Should(Receive(ContainSubstring(reasonVMRebuilt)))
	})

	It("lets a successful migration completed after the rebuild clock opened supersede the rebuild", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := rebuildTestEnv()
		env.Status.Migration = &aiv1alpha1.VMMigrationStatus{
			State:              vmMigrationSucceeded,
			SourceNode:         vmTestNodeName,
			TargetNode:         rebuildNodeBName,
			Message:            rebuildMigrationMessage,
			LastTransitionTime: metav1.NewTime(started.Add(10 * time.Second)),
		}
		env.Annotations = rebuildActiveAnnotations(started)
		vm := rebuildTestVM(env)
		vmi := rebuildTestVMI(env, rebuildNodeBName, nil)
		r, _, _ := newLifecycleReconciler(env, vm, vmi)

		desired := env.DeepCopy()
		_, outcome, err := r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(vmRebuildOutcome{}))
		Expect(desired.Status.Node).To(Equal(vmTestNodeName))
	})

	It("stores a timed-out rebuild and raises its Warning through a whole pass", func() {
		now := time.Now()
		env := underlayEnvironment()
		env.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhaseRunning, Reason: reasonReady}
		env.Status.Node = vmTestNodeName
		env.Annotations = rebuildActiveAnnotations(now.Add(-2 * time.Second))
		claim := underlayClaim(env, vmTestUnderlayPool)
		setUnderlayClaimReady(claim, metav1.ConditionTrue, ipamv1alpha1.ReasonBound, "address bound")
		r, c, emitted := underlayReconciler(append(underlayPlatform(), env, claim, underlayTestPool())...)
		mapper := meta.NewDefaultRESTMapper(nil)
		mapper.Add(ipamv1alpha1.GroupVersion.WithKind("IPClaim"), meta.RESTScopeNamespace)
		mapper.Add(ipamv1alpha1.GroupVersion.WithKind("IPPool"), meta.RESTScopeRoot)
		mapper.Add(virtualMachineGVK, meta.RESTScopeNamespace)
		mapper.Add(dataVolumeGVK, meta.RESTScopeNamespace)
		r.RESTMapper = mapper
		r.Config.KubeVirtNamespace = testKubeVirtNamespace
		r.Config.KubeVirtName = testKubeVirtName
		r.Config.RebuildTimeout = time.Second

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())

		stored := &aiv1alpha1.VMEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Status.Phase).NotTo(BeNil())
		Expect(stored.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(stored.Status.Phase.Reason).To(Equal(reasonVMRebuildTimeout))
		Expect(stored.Status.Migration).To(BeNil())
		Expect(stored.Status.IP).To(Equal(vmTestUnderlayAddress), "the address stays reported while the rebuild is failed")
		Expect(stored.Annotations).To(HaveKeyWithValue(vmRebuildStartedAnnotation, now.Add(-2*time.Second).UTC().Truncate(time.Second).Format(time.RFC3339)))
		Eventually(emitted).Should(Receive(And(
			ContainSubstring(corev1.EventTypeWarning),
			ContainSubstring(reasonVMRebuildTimeout),
		)))
	})

	It("still emits the Started event when clearing the rebuild marker fails", func() {
		started := time.Now().Add(-time.Second)
		env := underlayEnvironment()
		env.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: rebuildSchedulingReason,
			Message: rebuildSchedulingMessage}
		env.Status.Node = vmTestNodeName
		env.Annotations = rebuildActiveAnnotations(started)
		vm := rebuildTestVM(env)
		vmi := rebuildTestVMI(env, rebuildNodeBName, nil)
		clone := newSystemDiskDataVolume(env, goldenDataVolumeName(vmTestImageName), testVMDiskStorageClass)
		clone.SetUID(types.UID("dv-" + env.Name))
		ownedBy(clone, env)
		Expect(unstructured.SetNestedField(clone.Object, dvPhaseSucceeded, statusField, phaseField)).To(Succeed())
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: vmRootDiskName(env), Namespace: env.Namespace, Labels: vmLabels(env.Name),
		}}
		cdiOwnsClaim(claim, clone)
		ipClaim := underlayClaim(env, vmTestUnderlayPool)
		setUnderlayClaimReady(ipClaim, metav1.ConditionTrue, ipamv1alpha1.ReasonBound, "address bound")
		objs := append(underlayPlatform(), env, ipClaim, underlayTestPool(), vm, vmi, clone, claim)
		c := fake.NewClientBuilder().WithScheme(testScheme).
			WithStatusSubresource(&aiv1alpha1.VMEnvironment{}, &ipamv1alpha1.IPClaim{}).
			WithObjects(objs...).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object,
					patch client.Patch, opts ...client.PatchOption,
				) error {
					data, err := patch.Data(obj)
					if err == nil && strings.Contains(string(data), vmRebuildStartedAnnotation) {
						return errors.New("rebuild marker write failed")
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
		r, _, emitted := newLifecycleReconciler(objs...)
		r.Client, r.APIReader = c, c
		mapper := meta.NewDefaultRESTMapper(nil)
		mapper.Add(ipamv1alpha1.GroupVersion.WithKind("IPClaim"), meta.RESTScopeNamespace)
		mapper.Add(ipamv1alpha1.GroupVersion.WithKind("IPPool"), meta.RESTScopeRoot)
		mapper.Add(virtualMachineGVK, meta.RESTScopeNamespace)
		mapper.Add(dataVolumeGVK, meta.RESTScopeNamespace)
		r.RESTMapper = mapper
		r.Config.KubeVirtNamespace = testKubeVirtNamespace
		r.Config.KubeVirtName = testKubeVirtName

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).To(MatchError(ContainSubstring("rebuild marker write failed")))

		stored := &aiv1alpha1.VMEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Status.Phase).NotTo(BeNil())
		Expect(stored.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseRunning))
		Expect(stored.Annotations).To(HaveKey(vmRebuildStartedAnnotation))
		Eventually(emitted).Should(Receive(And(
			ContainSubstring(corev1.EventTypeNormal),
			ContainSubstring(eventReasonStarted),
		)))
	})

	It("keeps the existing claim, NAD reference and address across a rebuild", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := underlayEnvironment()
		env.Status.Node = vmTestNodeName
		env.Annotations = rebuildActiveAnnotations(started)
		claim := underlayClaim(env, vmTestUnderlayPool)
		setUnderlayClaimReady(claim, metav1.ConditionTrue, ipamv1alpha1.ReasonBound, "address bound")
		r, c, _ := underlayReconciler(env, claim, underlayTestPool())

		state, err := r.reconcileUnderlay(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.ready).To(BeTrue())
		Expect(state.address).To(Equal(vmTestUnderlayAddress))

		desired := env.DeepCopy()
		desired.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: rebuildSchedulingReason,
			Message: rebuildSchedulingMessage}
		desired.Status.IP = state.address
		_, _, err = r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.IP).To(Equal(vmTestUnderlayAddress))

		stored := &ipamv1alpha1.IPClaim{}
		Expect(c.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: vmIPClaimName(env)}, stored)).To(Succeed())
		Expect(stored.Status.AssignedIP).To(Equal(vmTestUnderlayAddress))
		Expect(stored.Spec.NAD).To(Equal(vmUnderlayNADName(env)))
	})

	It("keeps a rebuild Pending/RdmaUnavailable when the old node is the only one advertising VFs", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		registerRoCEKind()
		env := roceEnvironment()
		env.Status.Node = vmTestNodeName
		env.Annotations = rebuildActiveAnnotations(started)
		node := roceTestNode(1)
		node.Status.Conditions[0].Status = corev1.ConditionFalse
		r, _ := roceReconciler(env, roceTestPool(), roceTestNAD(), node)

		state, err := r.reconcileRoCE(ctx, env, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.ready).To(BeFalse())
		Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
		Expect(state.message).To(ContainSubstring("No schedulable node"))

		desired := env.DeepCopy()
		desired.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: state.reason, Message: state.message}
		_, _, err = r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhasePending))
		Expect(desired.Status.Phase.Reason).To(Equal(vmReasonRoCEUnavailable))
	})

	It("keeps a rebuild Pending/IpPoolExhausted when the pool is exhausted and keeps the address", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := underlayEnvironment()
		env.Status.Node = vmTestNodeName
		env.Annotations = rebuildActiveAnnotations(started)
		claim := underlayClaim(env, vmTestUnderlayPool)
		setUnderlayClaimReady(claim, metav1.ConditionFalse, ipamv1alpha1.ReasonRangeExhausted, "range exhausted")
		r, _, _ := underlayReconciler(env, claim, underlayTestPool())

		state, err := r.reconcileUnderlay(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.ready).To(BeFalse())
		Expect(state.reason).To(Equal(vmReasonIPPoolExhausted))
		Expect(state.address).To(Equal(vmTestUnderlayAddress))

		desired := env.DeepCopy()
		desired.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: state.reason, Message: state.message}
		desired.Status.IP = state.address
		_, _, err = r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhasePending))
		Expect(desired.Status.Phase.Reason).To(Equal(vmReasonIPPoolExhausted))
		Expect(desired.Status.IP).To(Equal(vmTestUnderlayAddress))
	})

	It("keeps a rebuild Pending/InsufficientGpu when no matching GPU is free", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := gpuEnvironment()
		env.Status.Node = vmTestNodeName
		env.Annotations = rebuildActiveAnnotations(started)
		node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
		holder := gpuTestPod("other-gpu-workload", testNamespace, nil)
		r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node, holder)

		state, err := r.reconcileVMGPU(ctx, env, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.ready).To(BeFalse())
		Expect(state.reason).To(Equal(vmReasonInsufficientGpu))

		desired := env.DeepCopy()
		desired.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: state.reason, Message: state.message}
		_, _, err = r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhasePending))
		Expect(desired.Status.Phase.Reason).To(Equal(vmReasonInsufficientGpu))
	})

	It("keeps a rebuild Pending/RdmaUnavailable when the only ready nodes hold no free VF", func() {
		started := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		env := roceEnvironment()
		env.Status.Node = vmTestNodeName
		env.Annotations = rebuildActiveAnnotations(started)
		holder := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "other-vm-pod", Namespace: testNamespace},
			Spec: corev1.PodSpec{
				NodeName: vmTestNodeName,
				Containers: []corev1.Container{{
					Name: launcherContainerName,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceName(defaultVMRoCEResource): resource.MustParse("1")},
					},
				}},
			},
		}
		registerRoCEKind()
		r, _ := roceReconciler(append(roceTestBaseObjects(env), holder)...)

		state, err := r.reconcileRoCE(ctx, env, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.ready).To(BeFalse())
		Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
		Expect(state.message).To(ContainSubstring("no RoCE VF is free"))

		desired := env.DeepCopy()
		desired.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhasePending, Reason: state.reason, Message: state.message}
		_, _, err = r.reconcileVMRebuild(ctx, env, desired, ctrl.Result{}, started.Add(time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhasePending))
		Expect(desired.Status.Phase.Reason).To(Equal(vmReasonRoCEUnavailable))
	})
})
