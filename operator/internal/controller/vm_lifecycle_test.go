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
	"k8s.io/apimachinery/pkg/api/resource"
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
	// vmTestDiskGrownSize is the system disk size the resize specs ask for.
	vmTestDiskGrownSize = "80Gi"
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

// launcherOwnerRef is the controller reference KubeVirt puts on a virt-launcher
// pod: the environment's instance.
func launcherOwnerRef(env *aiv1alpha1.VMEnvironment) []metav1.OwnerReference {
	return []metav1.OwnerReference{{
		APIVersion: virtualMachineInstanceGVK.GroupVersion().String(),
		Kind:       virtualMachineInstanceGVK.Kind,
		Name:       env.Name,
		UID:        types.UID("vmi-" + env.Name),
		Controller: ptrTo(true),
	}}
}

// cdiOwnsClaim gives the claim the controller reference CDI writes: the
// DataVolume that made it. That reference is the claim's provenance.
func cdiOwnsClaim(claim *corev1.PersistentVolumeClaim, disk *unstructured.Unstructured) {
	claim.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: dataVolumeGVK.GroupVersion().String(), Kind: dataVolumeGVK.Kind,
		Name: disk.GetName(), UID: disk.GetUID(), Controller: ptrTo(true),
	}})
}

// newLifecycleReconciler wires a reconciler over an in-memory client. The fake
// client answers Kind-missing lists with their empty list rather than the CRD's
// absence, which is what the cleanup's unconditional kinds rely on.
//
// VMEnvironment and IPClaim both declare a status subresource, so they are
// registered as such here: a claim's verdict is then written the way the
// cluster requires it — through Status() — rather than by an update the API
// server would ignore.
func newLifecycleReconciler(objs ...client.Object) (*VMEnvironmentReconciler, client.Client, chan string) {
	c := fake.NewClientBuilder().WithScheme(testScheme).
		WithStatusSubresource(&aiv1alpha1.VMEnvironment{}, &ipamv1alpha1.IPClaim{}).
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

// virtualMachineInstanceFor builds the instance KubeVirt creates for a VM of the
// environment's name: controlled by that VM and carrying the labels copied from
// its template.
func virtualMachineInstanceFor(env *aiv1alpha1.VMEnvironment) *unstructured.Unstructured {
	vmi := &unstructured.Unstructured{Object: map[string]any{
		apiVersionField: virtualMachineInstanceGVK.GroupVersion().String(),
		kindField:       virtualMachineInstanceGVK.Kind,
		metadataField: map[string]any{
			nameField:      env.Name,
			namespaceField: env.Namespace,
			labelsField:    stringMap(vmLabels(env.Name)),
		},
	}}
	vmi.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: virtualMachineGVK.GroupVersion().String(),
		Kind:       virtualMachineGVK.Kind,
		Name:       env.Name,
		UID:        types.UID("vm-" + env.Name),
		Controller: ptrTo(true),
	}})
	return vmi
}

var _ = Describe("VMEnvironment deletion", func() {
	It("waits for the launcher pod before deleting the IPClaim", func() {
		env := deletingEnvironment(vmLoopEnvName + "-order")

		launcherLabels := vmLabels(env.Name)
		launcherLabels[virtLauncherLabel] = virtLauncherLabelValue
		// KubeVirt's launcher is controlled by the environment's instance; that
		// reference, not the labels, is what identifies it.
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: env.Name + "-virt-launcher", Namespace: testNamespace, Labels: launcherLabels,
			OwnerReferences: launcherOwnerRef(env),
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

	It("waits for the launcher pod before deleting the system disk", func() {
		env := deletingEnvironment(vmLoopEnvName + "-disk-order")
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(vmLoopImageName), testVMDiskStorageClass)
		disk.SetUID(types.UID("dv-" + env.Name))
		ownedBy(disk, env)
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: vmRootDiskName(env), Namespace: env.Namespace,
		}}
		cdiOwnsClaim(claim, disk)
		podLabels := vmLabels(env.Name)
		podLabels[virtLauncherLabel] = virtLauncherLabelValue
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: env.Name + "-virt-launcher", Namespace: testNamespace, Labels: podLabels,
			OwnerReferences: launcherOwnerRef(env),
		}}

		r, c, _ := newLifecycleReconciler(env, disk, claim, pod)
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)}

		// The pod may still be mounting the claim: the disk waits with the address.
		result, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(vmStopPollInterval))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(disk), newDataVolumeObject())).To(Succeed(),
			"the disk is not deleted while the launcher pod may still hold it")
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())

		// The pod goes; the disk and its claim go with it.
		Expect(c.Delete(ctx, pod)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(disk), newDataVolumeObject()))).To(BeTrue())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(claim), claim))).To(BeTrue())

		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(finalizerRemoved(c, env)).To(BeTrue())
	})

	It("does not wait for a labelled pod no VirtualMachineInstance controls", func() {
		env := deletingEnvironment(vmLoopEnvName + "-stray-pod")
		podLabels := vmLabels(env.Name)
		podLabels[virtLauncherLabel] = virtLauncherLabelValue
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: vmTestForeignName, Namespace: testNamespace, Labels: podLabels,
		}}
		claim := &ipamv1alpha1.IPClaim{ObjectMeta: metav1.ObjectMeta{
			Name: env.Name + "-claim", Namespace: testNamespace, Labels: vmLabels(env.Name),
		}}
		ownedBy(claim, env)

		r, c, _ := newLifecycleReconciler(env, pod, claim)
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})

		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(claim), claim))).To(BeTrue(),
			"without a controller reference to the environment's instance the pod is not the launcher and must not hold the address")
	})

	It("waits for the original launcher even when a same-name instance has replaced it", func() {
		env := deletingEnvironment(vmLoopEnvName + "-launcher-replaced")
		// A foreign VM holds the instance slot: the original VMI is gone and this
		// replacement exists under the same name with a different UID.
		vm := newVirtualMachineObject()
		vm.SetName(env.Name)
		vm.SetNamespace(env.Namespace)
		vm.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: aiv1alpha1.GroupVersion.String(), Kind: vmTestKind, Name: vmTestForeignName,
			UID: types.UID(vmTestForeignName), Controller: ptrTo(true),
		}})
		vmi := virtualMachineInstanceFor(env)
		vmi.SetUID(types.UID("vmi-new"))

		podLabels := vmLabels(env.Name)
		podLabels[virtLauncherLabel] = virtLauncherLabelValue
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: env.Name + "-virt-launcher", Namespace: testNamespace, Labels: podLabels,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: virtualMachineInstanceGVK.GroupVersion().String(),
				Kind:       virtualMachineInstanceGVK.Kind,
				Name:       env.Name, UID: types.UID("vmi-old"), Controller: ptrTo(true),
			}},
		}}
		claim := &ipamv1alpha1.IPClaim{ObjectMeta: metav1.ObjectMeta{
			Name: env.Name + "-claim", Namespace: testNamespace, Labels: vmLabels(env.Name),
		}}
		ownedBy(claim, env)

		r, c, _ := newLifecycleReconciler(env, vm, vmi, pod, claim)
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})

		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(vmStopPollInterval),
			"the original launcher still uses the address; the replacement's UID is not its identity")
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
	})

	It("deletes the system disk when it is not retained", func() {
		env := deletingEnvironment(vmLoopEnvName + "-disk-delete")
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(vmLoopImageName), testVMDiskStorageClass)
		disk.SetUID(types.UID("dv-" + env.Name))
		ownedBy(disk, env)
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: vmRootDiskName(env), Namespace: env.Namespace, Labels: vmLabels(env.Name),
		}}
		cdiOwnsClaim(claim, disk)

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

	It("leaves a claim whose DataVolume is already gone", func() {
		env := deletingEnvironment(vmLoopEnvName + "-claim-only")
		// The reference names the derived DataVolume, but without that DataVolume
		// there is nothing to prove the claim is this incarnation's: a same-name
		// predecessor produces the same name. Its data stays.
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: vmRootDiskName(env), Namespace: env.Namespace, Labels: vmLabels(env.Name),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: dataVolumeGVK.GroupVersion().String(), Kind: dataVolumeGVK.Kind,
				Name: vmRootDiskName(env), UID: types.UID("dv-" + env.Name), Controller: ptrTo(true),
			}},
		}}

		r, c, emitted := newLifecycleReconciler(env, claim)

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed(),
			"the claim cannot be shown to be this environment's without its DataVolume")
		Expect(finalizerRemoved(c, env)).To(BeTrue())
		Eventually(emitted).Should(Receive(ContainSubstring(vmReasonNameConflict)))
	})

	It("leaves a same-name claim another workload created", func() {
		env := deletingEnvironment(vmLoopEnvName + "-claim-foreign")
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: vmRootDiskName(env), Namespace: env.Namespace,
		}}

		r, c, emitted := newLifecycleReconciler(env, claim)

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed(),
			"the name alone is not provenance")
		Expect(finalizerRemoved(c, env)).To(BeTrue())
		Eventually(emitted).Should(Receive(ContainSubstring(vmReasonNameConflict)))
	})

	It("leaves a labelled claim whose DataVolume the environment never controlled", func() {
		env := deletingEnvironment(vmLoopEnvName + "-claim-labelled")
		// The environment label is copied by anything that wants it; it is not
		// what CDI writes to record which DataVolume made the claim.
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: vmRootDiskName(env), Namespace: env.Namespace, Labels: vmLabels(env.Name),
		}}

		r, c, emitted := newLifecycleReconciler(env, claim)

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed(),
			"the label alone is not provenance for a claim with no DataVolume left")
		Expect(finalizerRemoved(c, env)).To(BeTrue())
		Eventually(emitted).Should(Receive(ContainSubstring(vmReasonNameConflict)))
	})

	It("recognises the claim CDI made for its DataVolume", func() {
		env := deletingEnvironment(vmLoopEnvName + "-claim-provenance")
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(vmLoopImageName), testVMDiskStorageClass)
		ownedBy(disk, env)

		r, c, _ := newLifecycleReconciler(env, disk)
		stored := newDataVolumeObject()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(disk), stored)).To(Succeed())
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: vmRootDiskName(env), Namespace: env.Namespace,
			// The controller reference is what a claim that lost its copied
			// labels still carries (CDI makes the DataVolume its owner).
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: dataVolumeGVK.GroupVersion().String(), Kind: dataVolumeGVK.Kind,
				Name: vmRootDiskName(env), UID: stored.GetUID(), Controller: ptrTo(true),
			}},
		}}
		Expect(c.Create(ctx, claim)).To(Succeed())

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(claim), claim))).To(BeTrue())
	})

	It("does not stop an instance a same-name foreign VirtualMachine started", func() {
		env := deletingEnvironment(vmLoopEnvName + "-foreign-guest")
		vm := newVirtualMachineObject()
		vm.SetName(env.Name)
		vm.SetNamespace(env.Namespace)
		vm.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: aiv1alpha1.GroupVersion.String(), Kind: vmTestKind, Name: vmTestForeignName,
			UID: types.UID(vmTestForeignName), Controller: ptrTo(true),
		}})
		Expect(unstructured.SetNestedField(vm.Object, true, specField, "running")).To(Succeed())
		vmi := virtualMachineInstanceFor(env)

		r, c, _ := newLifecycleReconciler(env, vm, vmi)

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(vmi), vmi)).To(Succeed(),
			"the instance belongs to the foreign VM and must not be stopped")
		Expect(c.Get(ctx, client.ObjectKeyFromObject(vm), vm)).To(Succeed())
		Expect(finalizerRemoved(c, env)).To(BeTrue())
	})

	It("finishes an instance that outlived its VirtualMachine record", func() {
		env := deletingEnvironment(vmLoopEnvName + "-orphan-guest")
		env.DeletionTimestamp = &metav1.Time{Time: time.Now().Add(-time.Minute)}
		vmi := virtualMachineInstanceFor(env)

		r, c, emitted := newLifecycleReconciler(env, vmi)

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(vmi), vmi))).To(BeTrue())
		Eventually(emitted).Should(Receive(ContainSubstring(reasonForceStopped)))
	})

	It("preserves the claim of a retained disk a same-name environment did not create", func() {
		env := deletingEnvironment(vmLoopEnvName + "-retained-claim")
		// The disk outlived the environment that retained it: same name and
		// label, no owner reference — and this environment asks for retain=false,
		// so cleanup must not apply its disk policy to someone else's data.
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(vmLoopImageName), testVMDiskStorageClass)
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: vmRootDiskName(env), Namespace: env.Namespace, Labels: vmLabels(env.Name),
		}}

		r, c, _ := newLifecycleReconciler(env, disk, claim)

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(disk), newDataVolumeObject())).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed(),
			"the claim is the retained disk's data; the name label alone does not make it this environment's")
		Expect(finalizerRemoved(c, env)).To(BeTrue())
	})

	It("never deletes a DataVolume that is not its system disk", func() {
		env := deletingEnvironment(vmLoopEnvName + "-shared-dv")
		shared := newDataVolumeObject()
		shared.SetName(vmTestForeignName)
		shared.SetNamespace(env.Namespace)
		shared.SetLabels(vmLabels(env.Name))
		ownedBy(shared, env)

		r, c, _ := newLifecycleReconciler(env, shared)

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(shared), shared)).To(Succeed(),
			"the disk policy is per disk and covers only the derived system disk")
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
		state := r.reconcileSystemDisk(ctx, env, env.DeepCopy(), image, disk, r.Config, false)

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
		state := r.reconcileSystemDisk(ctx, env, env.DeepCopy(), image, disk, r.Config, false)

		Expect(state.phase).To(Equal(diskPhaseImporting))
		Consistently(emitted).ShouldNot(Receive())
	})

	It("records data loss when a ready disk vanished before the replacement pass", func() {
		env := vmTestEnvironment()
		env.Status.SystemDisk = &aiv1alpha1.VMDiskStatus{
			Name: vmSystemDiskName, PVCName: vmRootDiskName(env), Phase: diskPhaseReady,
		}
		image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
		meta.SetStatusCondition(&image.Status.Conditions, metav1.Condition{
			Type: aiv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonReady,
		})

		r, c, emitted := newLifecycleReconciler()
		state := r.reconcileSystemDisk(ctx, env, env.DeepCopy(), image, nil, r.Config, false)

		Expect(state.phase).To(Equal(diskPhaseImporting))
		Eventually(emitted).Should(Receive(ContainSubstring(reasonDataLost)))
		clone := newSystemDiskDataVolume(env, goldenDataVolumeName(image.Name), testVMDiskStorageClass)
		Expect(c.Get(ctx, client.ObjectKeyFromObject(clone), clone)).To(Succeed(),
			"the replacement clone is created in the same pass")
	})

	It("refuses to clone over a claim whose DataVolume is gone", func() {
		env := vmTestEnvironment()
		env.Status.SystemDisk = &aiv1alpha1.VMDiskStatus{
			Name: vmSystemDiskName, PVCName: vmRootDiskName(env), Phase: diskPhaseReady, Provisioned: true,
		}
		image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
		meta.SetStatusCondition(&image.Status.Conditions, metav1.Condition{
			Type: aiv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonReady,
		})
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: vmRootDiskName(env), Namespace: env.Namespace,
		}}

		r, c, emitted := newLifecycleReconciler(claim)
		state := r.reconcileSystemDisk(ctx, env, env.DeepCopy(), image, nil, r.Config, false)

		Expect(state.phase).To(Equal(diskPhaseFailed))
		Expect(state.message).To(ContainSubstring(vmRootDiskName(env)))
		Consistently(emitted).ShouldNot(Receive(),
			"the claim still holds the disk's data; nothing was lost and nothing is cloned over it")
		clone := newSystemDiskDataVolume(env, goldenDataVolumeName(image.Name), testVMDiskStorageClass)
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(clone), newDataVolumeObject()))).To(BeTrue(),
			"the claim is not overwritten by a clone")
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
	})

	It("records data loss when the claim is lost after a replacement pass", func() {
		env := vmTestEnvironment()
		// The replacement pass already stored Importing; the fact that the disk
		// held data must survive that write.
		env.Status.SystemDisk = &aiv1alpha1.VMDiskStatus{
			Name: vmSystemDiskName, PVCName: vmRootDiskName(env),
			Phase: diskPhaseImporting, Provisioned: true,
		}
		image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
		meta.SetStatusCondition(&image.Status.Conditions, metav1.Condition{
			Type: aiv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonReady,
		})
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(image.Name), testVMDiskStorageClass)
		Expect(unstructured.SetNestedField(disk.Object, dvPhaseSucceeded, statusField, phaseField)).To(Succeed())

		r, _, emitted := newLifecycleReconciler(disk)
		state := r.reconcileSystemDisk(ctx, env, env.DeepCopy(), image, disk, r.Config, false)

		Expect(state.phase).To(Equal(diskPhaseImporting))
		Eventually(emitted).Should(Receive(ContainSubstring(reasonDataLost)))
	})

	It("adopts a retained disk written before the role label existed", func() {
		env := vmTestEnvironment()
		env.Spec.SystemDisk.Retain = true
		image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
		meta.SetStatusCondition(&image.Status.Conditions, metav1.Condition{
			Type: aiv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonReady,
		})
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(image.Name), testVMDiskStorageClass)
		disk.SetLabels(vmLabels(env.Name))
		Expect(unstructured.SetNestedField(disk.Object, dvPhaseSucceeded, statusField, phaseField)).To(Succeed())
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: vmRootDiskName(env), Namespace: env.Namespace, Labels: vmLabels(env.Name),
		}}

		r, c, _ := newLifecycleReconciler(disk, claim)
		state := r.reconcileSystemDisk(ctx, env, env.DeepCopy(), image, disk, r.Config, false)

		Expect(state.ready).To(BeTrue())
		stored := newDataVolumeObject()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(disk), stored)).To(Succeed())
		Expect(stored.GetLabels()).To(HaveKeyWithValue(vmDiskRoleLabelKey, vmSystemDiskRoleValue))
	})

	It("grows the system disk while stopped and reports the expansion", func() {
		env := vmTestEnvironment()
		env.Spec.Running = false
		env.Spec.SystemDisk.Size = resource.MustParse(vmTestDiskGrownSize)
		image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
		meta.SetStatusCondition(&image.Status.Conditions, metav1.Condition{
			Type: aiv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonReady,
		})
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(image.Name), testVMDiskStorageClass)
		Expect(unstructured.SetNestedField(disk.Object, dvPhaseSucceeded, statusField, phaseField)).To(Succeed())
		claim := vmTestBoundClaim(vmRootDiskName(env), env.Namespace, vmTestDiskSize, vmTestDiskSize)

		r, c, _ := newLifecycleReconciler(disk, claim)
		desired := env.DeepCopy()
		state := r.reconcileSystemDisk(ctx, env, desired, image, disk, r.Config, false)

		Expect(state.phase).To(Equal(diskPhaseResizing))
		Expect(state.ready).To(BeTrue(), "the old capacity is still usable")
		Expect(state.resizing).To(BeTrue())
		Expect(desired.Status.SystemDisk.Phase).To(Equal(diskPhaseResizing))
		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), stored)).To(Succeed())
		Expect(stored.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse(vmTestDiskGrownSize)))
	})

	It("keeps reporting Resizing until the claim's capacity catches up", func() {
		env := vmTestEnvironment()
		env.Spec.Running = false
		env.Spec.SystemDisk.Size = resource.MustParse(vmTestDiskGrownSize)
		image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
		meta.SetStatusCondition(&image.Status.Conditions, metav1.Condition{
			Type: aiv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonReady,
		})
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(image.Name), testVMDiskStorageClass)
		Expect(unstructured.SetNestedField(disk.Object, dvPhaseSucceeded, statusField, phaseField)).To(Succeed())
		// The request was raised by an earlier pass; the CSI has not reported the
		// new capacity yet.
		claim := vmTestBoundClaim(vmRootDiskName(env), env.Namespace, vmTestDiskGrownSize, vmTestDiskSize)

		r, _, _ := newLifecycleReconciler(disk, claim)
		state := r.reconcileSystemDisk(ctx, env, env.DeepCopy(), image, disk, r.Config, false)

		Expect(state.phase).To(Equal(diskPhaseResizing))
		Expect(state.resizing).To(BeTrue())
	})

	It("defers growing the system disk while the guest is still shutting down", func() {
		env := vmTestEnvironment()
		env.Spec.Running = false
		env.Spec.SystemDisk.Size = resource.MustParse(vmTestDiskGrownSize)
		image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
		meta.SetStatusCondition(&image.Status.Conditions, metav1.Condition{
			Type: aiv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonReady,
		})
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(image.Name), testVMDiskStorageClass)
		Expect(unstructured.SetNestedField(disk.Object, dvPhaseSucceeded, statusField, phaseField)).To(Succeed())
		claim := vmTestBoundClaim(vmRootDiskName(env), env.Namespace, vmTestDiskSize, vmTestDiskSize)

		r, c, _ := newLifecycleReconciler(disk, claim)
		state := r.reconcileSystemDisk(ctx, env, env.DeepCopy(), image, disk, r.Config, true)

		Expect(state.phase).To(Equal(diskPhaseReady))
		Expect(state.resizing).To(BeFalse(),
			"a growth is deferred, not reported, until the instance that holds the claim is gone")
		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), stored)).To(Succeed())
		Expect(stored.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse(vmTestDiskSize)))
	})

	It("leaves a system disk larger than the spec alone", func() {
		env := vmTestEnvironment()
		env.Spec.Running = false
		image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
		meta.SetStatusCondition(&image.Status.Conditions, metav1.Condition{
			Type: aiv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonReady,
		})
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(image.Name), testVMDiskStorageClass)
		Expect(unstructured.SetNestedField(disk.Object, dvPhaseSucceeded, statusField, phaseField)).To(Succeed())
		// A retained disk may be bigger than the spec; it is never shrunk.
		claim := vmTestBoundClaim(vmRootDiskName(env), env.Namespace, vmTestDiskGrownSize, vmTestDiskGrownSize)

		r, c, _ := newLifecycleReconciler(disk, claim)
		state := r.reconcileSystemDisk(ctx, env, env.DeepCopy(), image, disk, r.Config, false)

		Expect(state.phase).To(Equal(diskPhaseReady))
		Expect(state.resizing).To(BeFalse())
		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), stored)).To(Succeed())
		Expect(stored.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse(vmTestDiskGrownSize)))
	})

	It("repairs a cloud-init Secret that lost the environment label", func() {
		env := vmTestEnvironment()
		r, c, _ := newLifecycleReconciler()
		Expect(r.applyCloudInit(ctx, env, nil, "", r.Config, nil, nil)).To(Succeed())

		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: vmCloudInitSecretName(env), Namespace: env.Namespace,
		}}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
		secret.SetLabels(nil)
		Expect(c.Update(ctx, secret)).To(Succeed())

		Expect(r.applyCloudInit(ctx, env, nil, "", r.Config, nil, nil)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
		Expect(secret.GetLabels()).To(HaveKeyWithValue(vmEnvironmentLabelKey, env.Name))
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
		created, err := r.createVMObject(ctx, env, "VirtualMachine", newVirtualMachineWithRoCE(env, false, nil, nil, nil, nil),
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
		created, err = r.createVMObject(ctx, env, "VirtualMachine", newVirtualMachineWithRoCE(env, false, nil, nil, nil, nil),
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
		Expect(r.collectVMOrphans(ctx, env, false)).To(Succeed())

		Expect(c.Get(ctx, client.ObjectKeyFromObject(minted), minted)).To(Succeed(),
			"the minted keypair is still how the user's keys are distributed")
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(stale), stale))).To(BeTrue(),
			"password auth is off, so the minted password is an orphan")
		Expect(c.Get(ctx, client.ObjectKeyFromObject(foreign), foreign)).To(Succeed())
	})

	It("keeps a minted secret the spec references by name", func() {
		env := vmTestEnvironment()
		env.Spec.SSH = &aiv1alpha1.VMSSHSpec{
			AuthorizedKeysSecret: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: vmSSHClientKeySecretName(env)},
			},
			PasswordAuth: &aiv1alpha1.VMSSHPasswordAuth{
				PasswordSecret: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: vmSSHPasswordSecretName(env)},
				},
			},
		}
		minted := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: vmSSHClientKeySecretName(env), Namespace: env.Namespace, Labels: vmLabels(env.Name),
		}}
		ownedBy(minted, env)
		password := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: vmSSHPasswordSecretName(env), Namespace: env.Namespace, Labels: vmLabels(env.Name),
		}}
		ownedBy(password, env)

		r, c, _ := newLifecycleReconciler(minted, password)
		Expect(r.collectVMOrphans(ctx, env, false)).To(Succeed())

		Expect(c.Get(ctx, client.ObjectKeyFromObject(minted), minted)).To(Succeed(),
			"the spec names the minted keypair, so reusing it is a supported narrowing")
		Expect(c.Get(ctx, client.ObjectKeyFromObject(password), password)).To(Succeed())
	})

	It("deletes the SSH Service once SSH is turned off", func() {
		env := vmTestEnvironment()
		disabled := false
		env.Spec.SSH = &aiv1alpha1.VMSSHSpec{Enabled: &disabled}
		service := newVMSSHService(env)
		ownedBy(service, env)

		r, c, _ := newLifecycleReconciler(service)
		Expect(r.collectVMOrphans(ctx, env, false)).To(Succeed())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(service), service))).To(BeTrue())
	})
})
