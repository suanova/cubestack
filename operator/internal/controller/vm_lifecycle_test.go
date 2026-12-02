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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	ipamv1alpha1 "github.com/suanova/cubestack/api/ipam/v1alpha1"
	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	vmTestKind        = "VMEnvironment"
	vmTestForeignName = "someone-else"
)

// deletingEnvironment returns the minimal-loop environment with a deletion
// request already recorded. The finalizer is what keeps the fake client from
// dropping the object before cleanup has run.
func deletingEnvironment(name string) *aiv1alpha1.VMEnvironment {
	env := vmTestEnvironment()
	env.Name = name
	env.Spec.Image = vmLoopImageName
	env.Spec.Running = false
	env.Finalizers = []string{vmFinalizer}
	now := metav1.Now()
	env.DeletionTimestamp = &now
	return env
}

// ownedBy gives obj an owner reference that vmOwnedBy reads as the
// environment's controller reference.
func ownedBy(obj client.Object, env *aiv1alpha1.VMEnvironment) {
	obj.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: aiv1alpha1.GroupVersion.String(),
		Kind:       vmTestKind,
		Name:       env.Name,
		UID:        env.UID,
		Controller: ptrTo(true),
	}})
}

// newLifecycleReconciler wires a reconciler over an in-memory client. The fake
// client answers Kind-missing lists with their empty list rather than the CRD's
// absence, which is what the cleanup's unconditional kinds rely on.
func newLifecycleReconciler(objs ...client.Object) (*VMEnvironmentReconciler, client.Client, chan string) {
	c := fake.NewClientBuilder().WithScheme(testScheme).
		WithStatusSubresource(&aiv1alpha1.VMEnvironment{}).
		WithObjects(objs...).Build()
	recorder := events.NewFakeRecorder(50)
	return &VMEnvironmentReconciler{
		Client:    c,
		APIReader: c,
		Scheme:    testScheme,
		Recorder:  recorder,
		Config: VMEnvironmentControllerConfig{
			DiskStorageClass: testVMDiskStorageClass,
			StopGrace:        time.Second,
		},
	}, c, recorder.Events
}

// finalizerRemoved reports whether the environment is gone or has lost its
// cleanup finalizer.
func finalizerRemoved(c client.Client, env *aiv1alpha1.VMEnvironment) bool {
	stored := &aiv1alpha1.VMEnvironment{}
	err := c.Get(context.Background(), client.ObjectKeyFromObject(env), stored)
	if apierrors.IsNotFound(err) {
		return true
	}
	Expect(err).NotTo(HaveOccurred())
	return !controllerutil.ContainsFinalizer(stored, vmFinalizer)
}

var _ = Describe("VMEnvironment deletion", func() {
	It("waits for the launcher pod before deleting the IPClaim", func() {
		env := deletingEnvironment(vmLoopEnvName + "-order")

		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: env.Name + "-virt-launcher", Namespace: testNamespace, Labels: vmLabels(env.Name),
		}}
		claim := &ipamv1alpha1.IPClaim{ObjectMeta: metav1.ObjectMeta{
			Name: env.Name + "-claim", Namespace: testNamespace, Labels: vmLabels(env.Name),
		}}
		ownedBy(claim, env)

		r, c, _ := newLifecycleReconciler(env, pod, claim)
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)}

		// The pod is still there, so the address must not return to its pool.
		result, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(vmStopPollInterval))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())

		// The pod goes; the claim is deleted only now.
		Expect(c.Delete(ctx, pod)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(claim), claim))).To(BeTrue())

		// One more pass finds nothing left and releases the finalizer.
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(finalizerRemoved(c, env)).To(BeTrue())
	})

	It("deletes the system disk when it is not retained", func() {
		env := deletingEnvironment(vmLoopEnvName + "-disk-delete")
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(vmLoopImageName), testVMDiskStorageClass)
		ownedBy(disk, env)
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: vmRootDiskName(env), Namespace: env.Namespace,
		}}

		r, c, _ := newLifecycleReconciler(env, disk, claim)

		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(vmStopPollInterval))
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(disk), disk))).To(BeTrue())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(claim), claim))).To(BeTrue())
	})

	It("detaches a retained disk instead of deleting it", func() {
		env := deletingEnvironment(vmLoopEnvName + "-disk-retain")
		env.Spec.SystemDisk.Retain = true
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(vmLoopImageName), testVMDiskStorageClass)
		ownedBy(disk, env)

		r, c, _ := newLifecycleReconciler(env, disk)

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())

		stored := newDataVolumeObject()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(disk), stored)).To(Succeed())
		Expect(metav1.GetControllerOf(stored)).To(BeNil(), "a retained disk outlives the owner that would collect it")
		Expect(stored.GetLabels()).To(HaveKeyWithValue(vmEnvironmentLabelKey, env.Name))
		Expect(stored.GetLabels()).To(HaveKeyWithValue(vmDiskRoleLabelKey, vmSystemDiskRoleValue))
		Expect(finalizerRemoved(c, env)).To(BeTrue())
	})

	It("leaves a disk another workload owns alone", func() {
		env := deletingEnvironment(vmLoopEnvName + "-disk-foreign")
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(vmLoopImageName), testVMDiskStorageClass)
		disk.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: "example.io/v1", Kind: "Other", Name: "other", UID: types.UID("other"),
			Controller: ptrTo(true),
		}})

		r, c, _ := newLifecycleReconciler(env, disk)

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(disk), newDataVolumeObject())).To(Succeed())
		Expect(finalizerRemoved(c, env)).To(BeTrue())
	})

	It("deletes the generated objects and records the Deleted event", func() {
		env := deletingEnvironment(vmLoopEnvName + "-objects")
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: vmCloudInitSecretName(env), Namespace: testNamespace, Labels: vmLabels(env.Name),
		}}
		ownedBy(secret, env)
		foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: "someone-elses", Namespace: testNamespace, Labels: vmLabels(env.Name),
		}}

		r, c, emitted := newLifecycleReconciler(env, secret, foreign)

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(secret), secret))).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(foreign), foreign)).To(Succeed(),
			"a same-label object the environment does not own is left alone")
		Eventually(emitted).Should(Receive(ContainSubstring(eventReasonDeleted)))
	})
})

var _ = Describe("VMEnvironment convergence", func() {
	It("re-clones a disk whose claim was deleted and records the loss", func() {
		env := vmTestEnvironment()
		env.Status.SystemDisk = &aiv1alpha1.VMDiskStatus{
			Name: vmSystemDiskName, PVCName: vmRootDiskName(env), Phase: diskPhaseReady,
		}
		image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
		meta.SetStatusCondition(&image.Status.Conditions, metav1.Condition{
			Type: aiv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: "Ready",
		})
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(image.Name), testVMDiskStorageClass)
		Expect(unstructured.SetNestedField(disk.Object, dvPhaseSucceeded, statusField, phaseField)).To(Succeed())

		r, c, emitted := newLifecycleReconciler(disk)
		state := r.reconcileSystemDisk(ctx, env, env.DeepCopy(), image, disk, r.Config)

		Expect(state.phase).To(Equal(diskPhaseImporting))
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(disk), disk))).To(BeTrue(),
			"the finished DataVolume is removed so CDI clones the golden disk again")
		Eventually(emitted).Should(Receive(ContainSubstring(reasonDataLost)))
	})

	It("does not claim data loss on a first pass that never had a disk", func() {
		env := vmTestEnvironment()
		image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
		meta.SetStatusCondition(&image.Status.Conditions, metav1.Condition{
			Type: aiv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: "Ready",
		})
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(image.Name), testVMDiskStorageClass)
		Expect(unstructured.SetNestedField(disk.Object, dvPhaseSucceeded, statusField, phaseField)).To(Succeed())

		r, _, emitted := newLifecycleReconciler(disk)
		state := r.reconcileSystemDisk(ctx, env, env.DeepCopy(), image, disk, r.Config)

		Expect(state.phase).To(Equal(diskPhaseImporting))
		Consistently(emitted).ShouldNot(Receive())
	})

	It("refuses a same-name object that won the create race", func() {
		env := vmTestEnvironment()
		foreign := newVirtualMachineObject()
		foreign.SetName(env.Name)
		foreign.SetNamespace(env.Namespace)
		foreign.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: aiv1alpha1.GroupVersion.String(), Kind: vmTestKind, Name: vmTestForeignName,
			UID: types.UID(vmTestForeignName), Controller: ptrTo(true),
		}})

		r, _, _ := newLifecycleReconciler(foreign)
		created, err := r.createVMObject(ctx, env, "VirtualMachine", newVirtualMachine(env, false),
			func() client.Object { return newVirtualMachineObject() })
		Expect(created).To(BeFalse())
		var conflict vmNameConflict
		Expect(nameConflictOf(err, &conflict)).To(BeTrue())
		Expect(conflict.kind).To(Equal("VirtualMachine"))

		// The same race against this environment's own earlier object is not a
		// conflict; the next pass reconciles it.
		owned := newVirtualMachineObject()
		owned.SetName(env.Name)
		owned.SetNamespace(env.Namespace)
		ownedBy(owned, env)
		r, _, _ = newLifecycleReconciler(owned)
		created, err = r.createVMObject(ctx, env, "VirtualMachine", newVirtualMachine(env, false),
			func() client.Object { return newVirtualMachineObject() })
		Expect(err).NotTo(HaveOccurred())
		Expect(created).To(BeFalse())
	})

	It("collects a minted secret the spec no longer asks for", func() {
		env := vmTestEnvironment()
		env.Spec.SSH = &aiv1alpha1.VMSSHSpec{}
		minted := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: vmSSHClientKeySecretName(env), Namespace: env.Namespace, Labels: vmLabels(env.Name),
		}}
		ownedBy(minted, env)
		stale := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: vmSSHPasswordSecretName(env), Namespace: env.Namespace, Labels: vmLabels(env.Name),
		}}
		ownedBy(stale, env)
		foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: "someone-elses", Namespace: env.Namespace, Labels: vmLabels(env.Name),
		}}

		r, c, _ := newLifecycleReconciler(minted, stale, foreign)
		Expect(r.collectVMOrphans(ctx, env)).To(Succeed())

		Expect(c.Get(ctx, client.ObjectKeyFromObject(minted), minted)).To(Succeed(),
			"the minted keypair is still how the user's keys are distributed")
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(stale), stale))).To(BeTrue(),
			"password auth is off, so the minted password is an orphan")
		Expect(c.Get(ctx, client.ObjectKeyFromObject(foreign), foreign)).To(Succeed())
	})

	It("deletes the SSH Service once SSH is turned off", func() {
		env := vmTestEnvironment()
		disabled := false
		env.Spec.SSH = &aiv1alpha1.VMSSHSpec{Enabled: &disabled}
		service := newVMSSHService(env)
		ownedBy(service, env)

		r, c, _ := newLifecycleReconciler(service)
		Expect(r.collectVMOrphans(ctx, env)).To(Succeed())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(service), service))).To(BeTrue())
	})
})
