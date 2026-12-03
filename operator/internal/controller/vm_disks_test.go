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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/yaml"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	// vmTestDataDiskName is the data disk the render and storage specs build.
	vmTestDataDiskName = "bulk"
	// vmTestDataDiskPath is its guest mount point.
	vmTestDataDiskPath = "/data/bulk"
	// vmTestSharedClaim is the external claim a shared disk attaches.
	vmTestSharedClaim = "team-dataset"
	// vmTestKeptDiskName and vmTestDroppedDiskName are the two owned disks the
	// deletion specs keep and drop.
	vmTestKeptDiskName    = "keep"
	vmTestDroppedDiskName = "drop"
	// vmTestMkfsCommand is what must never appear for a disk the platform does
	// not own or must not format.
	vmTestMkfsCommand = "mkfs.ext4"
	// vmTestDataDiskSize and vmTestDataDiskGrown are the two capacities the
	// resize specs move between.
	vmTestDataDiskSize  = "100Gi"
	vmTestDataDiskGrown = "200Gi"
)

// vmTestDataDisk is one spec entry the storage specs resolve.
func vmTestDataDisk(name string, size *resource.Quantity) aiv1alpha1.VMDataDisk {
	return aiv1alpha1.VMDataDisk{Name: name, Type: aiv1alpha1.VMDataDiskBlock, Size: size}
}

func vmTestQuantity(value string) *resource.Quantity {
	quantity := resource.MustParse(value)
	return &quantity
}

// vmTestBoundClaim is a claim the suite treats as bound and provisioned.
func vmTestBoundClaim(name, namespace string, requested, capacity string) *corev1.PersistentVolumeClaim {
	mode := corev1.PersistentVolumeBlock
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeMode:  &mode,
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(requested)},
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Phase:    corev1.ClaimBound,
			Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(capacity)},
		},
	}
}

var _ = Describe("VMEnvironment data disk rendering", func() {
	env := vmTestEnvironment()

	It("presents a Block claim as a virtio disk with the disk name as its serial", func() {
		disks := []vmDataDiskAttachment{{
			Name:       vmTestDataDiskName,
			PVCName:    vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock,
			ReadOnly:   true,
		}}
		vm := newVirtualMachine(env, true, disks)

		deviceDisks, _, _ := unstructured.NestedSlice(vm.Object, specField, "template", specField, "domain", "devices", "disks")
		Expect(deviceDisks).To(HaveLen(3))
		attached := deviceDisks[2].(map[string]any)
		Expect(attached).To(HaveKeyWithValue(nameField, vmTestDataDiskName))
		Expect(attached).To(HaveKeyWithValue("serial", vmTestDataDiskName))
		Expect(attached).To(HaveKeyWithValue("readOnly", true))

		filesystems, _, _ := unstructured.NestedSlice(vm.Object, specField, "template", specField, "domain", "devices", "filesystems")
		Expect(filesystems).To(BeEmpty())

		volumes, _, _ := unstructured.NestedSlice(vm.Object, specField, "template", specField, "volumes")
		Expect(volumes).To(HaveLen(3))
		claim, _, _ := unstructured.NestedStringMap(volumes[2].(map[string]any), "persistentVolumeClaim")
		Expect(claim).To(Equal(map[string]string{claimNameField: vmDataDiskPVCName(env, vmTestDataDiskName)}))
	})

	It("presents a Filesystem claim as a virtiofs filesystem", func() {
		disks := []vmDataDiskAttachment{{
			Name:       vmTestDataDiskName,
			PVCName:    vmTestSharedClaim,
			VolumeMode: corev1.PersistentVolumeFilesystem,
		}}
		vm := newVirtualMachine(env, true, disks)

		// Nothing is hot-plugged as a device: a virtiofs tag has no serial.
		deviceDisks, _, _ := unstructured.NestedSlice(vm.Object, specField, "template", specField, "domain", "devices", "disks")
		Expect(deviceDisks).To(HaveLen(2))

		filesystems, _, _ := unstructured.NestedSlice(vm.Object, specField, "template", specField, "domain", "devices", "filesystems")
		Expect(filesystems).To(HaveLen(1))
		Expect(filesystems[0]).To(HaveKeyWithValue(nameField, vmTestDataDiskName))
		Expect(filesystems[0]).To(HaveKey("virtiofs"))

		volumes, _, _ := unstructured.NestedSlice(vm.Object, specField, "template", specField, "volumes")
		claim, _, _ := unstructured.NestedStringMap(volumes[2].(map[string]any), "persistentVolumeClaim")
		Expect(claim).To(Equal(map[string]string{claimNameField: vmTestSharedClaim}))
	})

	It("creates an owned claim ReadWriteMany Block on the configured class", func() {
		disk := vmDataDiskAttachment{
			Name:    vmTestDataDiskName,
			PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			Size:    vmTestQuantity(vmTestDataDiskSize),
			Owned:   true,
			Retain:  true,
		}
		claim := newVMDataDiskClaim(env, disk, testVMDiskStorageClass)

		Expect(claim.Name).To(Equal(vmTestEnvName + "-data-" + vmTestDataDiskName))
		Expect(claim.Labels).To(HaveKeyWithValue(vmEnvironmentLabelKey, vmTestEnvName))
		Expect(claim.Labels).To(HaveKeyWithValue(vmDiskRoleLabelKey, vmDataDiskRoleValue))
		Expect(claim.Annotations).To(HaveKeyWithValue(vmRetainAnnotation, "true"))
		Expect(claim.Spec.AccessModes).To(Equal([]corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}))
		Expect(*claim.Spec.VolumeMode).To(Equal(corev1.PersistentVolumeBlock))
		Expect(*claim.Spec.StorageClassName).To(Equal(testVMDiskStorageClass))
		Expect(claim.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse(vmTestDataDiskSize)))
	})
})

var _ = Describe("VMEnvironment data disk cloud-init", func() {
	env := vmTestEnvironment()

	// vmDiskScripts parses the two command lists back out of userdata, which
	// also pins that the blocks are valid YAML.
	vmDiskScripts := func(disks []vmDataDiskAttachment) (boot, run []string) {
		secret := newCloudInitSecret(env, []string{testVMSSHKey}, "", []string{testVMDNSServer}, nil, disks)
		var parsed struct {
			Bootcmd []string `json:"bootcmd"`
			Runcmd  []string `json:"runcmd"`
		}
		Expect(yaml.Unmarshal(secret.Data[vmCloudInitUserDataKey], &parsed)).To(Succeed())
		return parsed.Bootcmd, parsed.Runcmd
	}

	It("formats an owned disk only when it carries no filesystem, and mounts it by UUID", func() {
		disks := []vmDataDiskAttachment{{
			Name:       vmTestDataDiskName,
			PVCName:    vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock,
			MountPath:  vmTestDataDiskPath,
			Owned:      true,
			Size:       vmTestQuantity(vmTestDataDiskSize),
		}}
		boot, run := vmDiskScripts(disks)

		Expect(run).To(HaveLen(1))
		Expect(run[0]).To(ContainSubstring("dev=" + vmDiskDevicePath(vmTestDataDiskName)))
		Expect(run[0]).To(ContainSubstring(`if [ -z "$(blkid -s TYPE -o value "$dev" 2>/dev/null)" ]; then mkfs.ext4 -F -L ` +
			vmTestDataDiskName))
		Expect(run[0]).To(ContainSubstring(`grep -q "UUID=$uuid ` + vmTestDataDiskPath + ` " /etc/fstab`))
		Expect(run[0]).To(ContainSubstring("mount -a || true"))

		// The capacity step runs on every boot: growing the volume while the
		// guest is stopped only enlarges it.
		Expect(boot).To(HaveLen(2))
		Expect(boot[0]).To(ContainSubstring(`growpart "$root" 1`))
		Expect(boot[1]).To(ContainSubstring(`resize2fs "$dev"`))
	})

	It("never formats a read-only or an external disk", func() {
		disks := []vmDataDiskAttachment{
			{
				Name:       vmTestDataDiskName,
				PVCName:    vmDataDiskPVCName(env, vmTestDataDiskName),
				VolumeMode: corev1.PersistentVolumeBlock,
				MountPath:  vmTestDataDiskPath,
				Owned:      true,
				ReadOnly:   true,
				Size:       vmTestQuantity(vmTestDataDiskSize),
			},
			{
				Name:       "external",
				PVCName:    vmTestSharedClaim,
				VolumeMode: corev1.PersistentVolumeBlock,
				MountPath:  "/data/external",
			},
		}
		boot, run := vmDiskScripts(disks)

		Expect(run).To(HaveLen(2))
		Expect(run[0]).NotTo(ContainSubstring(vmTestMkfsCommand))
		Expect(run[0]).To(ContainSubstring("ro,nofail"))
		Expect(run[1]).NotTo(ContainSubstring(vmTestMkfsCommand))
		Expect(run[1]).To(ContainSubstring("auto defaults,nofail"))

		// A read-only or external disk is not resized from the guest.
		Expect(boot).To(HaveLen(1))
	})

	It("mounts a Filesystem claim by its virtiofs tag", func() {
		disks := []vmDataDiskAttachment{{
			Name:       vmTestDataDiskName,
			PVCName:    vmTestSharedClaim,
			VolumeMode: corev1.PersistentVolumeFilesystem,
			MountPath:  vmTestDataDiskPath,
		}}
		boot, run := vmDiskScripts(disks)

		Expect(run).To(HaveLen(1))
		Expect(run[0]).To(ContainSubstring("mkdir -p " + vmTestDataDiskPath))
		Expect(run[0]).To(ContainSubstring("echo '" + vmTestDataDiskName + " " + vmTestDataDiskPath + " virtiofs defaults,nofail 0 0'"))
		Expect(run[0]).NotTo(ContainSubstring(vmTestMkfsCommand))
		Expect(boot).To(HaveLen(1))
	})

	It("leaves a disk without a mount path attached but unmounted", func() {
		disks := []vmDataDiskAttachment{{
			Name:       vmTestDataDiskName,
			PVCName:    vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock,
			Owned:      true,
			Size:       vmTestQuantity(vmTestDataDiskSize),
		}}
		boot, run := vmDiskScripts(disks)

		Expect(run).To(BeEmpty())
		Expect(boot).To(HaveLen(1))
	})
})

var _ = Describe("VMEnvironment data disk storage", func() {
	var ctx = context.Background()

	It("creates a missing owned claim and reports it pending until it binds", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			vmTestDataDisk(vmTestDataDiskName, vmTestQuantity(vmTestDataDiskSize)),
		}
		r, c, _ := newLifecycleReconciler()
		disks, err := r.vmDataDiskAttachments(ctx, env)
		Expect(err).NotTo(HaveOccurred())

		desired := env.DeepCopy()
		state, resolved, err := r.reconcileDataDisks(ctx, env, desired, disks, r.Config)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.phase).To(Equal(diskPhasePending))
		// An unbound disk holds the guest: StorageReady is false until it binds.
		Expect(state.ready).To(BeFalse())
		Expect(resolved[0].Exists).To(BeTrue())

		claim := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKey{Name: vmDataDiskPVCName(env, vmTestDataDiskName), Namespace: env.Namespace}, claim)).To(Succeed())
		Expect(claim.OwnerReferences).To(HaveLen(1))
		Expect(claim.Annotations).To(HaveKeyWithValue(vmRetainAnnotation, "false"))

		Expect(desired.Status.DataDisks).To(HaveLen(1))
		Expect(desired.Status.DataDisks[0].Phase).To(Equal(diskPhasePending))
		Expect(desired.Status.DataDisks[0].PVCName).To(Equal(claim.Name))
	})

	It("reports a bound disk whose volume matches the spec as ready", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			vmTestDataDisk(vmTestDataDiskName, vmTestQuantity(vmTestDataDiskSize)),
		}
		claim := vmTestBoundClaim(vmDataDiskPVCName(env, vmTestDataDiskName), env.Namespace, vmTestDataDiskSize, vmTestDataDiskSize)
		r, _, _ := newLifecycleReconciler(claim)
		disks, err := r.vmDataDiskAttachments(ctx, env)
		Expect(err).NotTo(HaveOccurred())

		desired := env.DeepCopy()
		state, _, err := r.reconcileDataDisks(ctx, env, desired, disks, r.Config)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.phase).To(Equal(diskPhaseReady))
		Expect(state.resizing).To(BeFalse())
		Expect(desired.Status.DataDisks[0].Phase).To(Equal(diskPhaseReady))
		Expect(desired.Status.DataDisks[0].Provisioned).To(BeTrue())
	})

	It("remembers that a disk was ready once its claim disappears", func() {
		env := vmTestEnvironment()
		env.Status.DataDisks = []aiv1alpha1.VMDiskStatus{{
			Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName), Phase: diskPhaseReady,
		}}
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			vmTestDataDisk(vmTestDataDiskName, vmTestQuantity(vmTestDataDiskSize)),
		}
		r, _, _ := newLifecycleReconciler()
		disks, err := r.vmDataDiskAttachments(ctx, env)
		Expect(err).NotTo(HaveOccurred())

		desired := env.DeepCopy()
		state, _, err := r.reconcileDataDisks(ctx, env, desired, disks, r.Config)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.phase).To(Equal(diskPhasePending))
		Expect(desired.Status.DataDisks[0].Provisioned).To(BeTrue())
	})

	It("grows a stopped disk's claim and reports resizing until the volume catches up", func() {
		env := vmTestEnvironment()
		env.Spec.Running = false
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			vmTestDataDisk(vmTestDataDiskName, vmTestQuantity(vmTestDataDiskGrown)),
		}
		claim := vmTestBoundClaim(vmDataDiskPVCName(env, vmTestDataDiskName), env.Namespace, vmTestDataDiskSize, vmTestDataDiskSize)
		r, c, _ := newLifecycleReconciler(claim)
		disks, err := r.vmDataDiskAttachments(ctx, env)
		Expect(err).NotTo(HaveOccurred())

		desired := env.DeepCopy()
		state, _, err := r.reconcileDataDisks(ctx, env, desired, disks, r.Config)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.phase).To(Equal(diskPhaseResizing))
		// The disk is usable; only its capacity has not caught up.
		Expect(state.ready).To(BeTrue())
		Expect(state.resizing).To(BeTrue())
		Expect(desired.Status.DataDisks[0].Phase).To(Equal(diskPhaseResizing))

		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), stored)).To(Succeed())
		Expect(stored.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse(vmTestDataDiskGrown)))
	})

	It("keeps reporting resizing after the request is raised but the capacity has not", func() {
		env := vmTestEnvironment()
		name := vmDataDiskPVCName(env, vmTestDataDiskName)
		claim := vmTestBoundClaim(name, env.Namespace, vmTestDataDiskGrown, vmTestDataDiskSize)
		r, _, _ := newLifecycleReconciler(claim)

		disk := vmDataDiskAttachment{
			Name: vmTestDataDiskName, PVCName: name, VolumeMode: corev1.PersistentVolumeBlock,
			Owned: true, Exists: true, Bound: true,
			Size: vmTestQuantity(vmTestDataDiskGrown), Requested: vmTestQuantity(vmTestDataDiskGrown),
			Capacity: vmTestQuantity(vmTestDataDiskSize),
		}
		resizing, err := r.growVMDataDisk(ctx, env, &disk)
		Expect(err).NotTo(HaveOccurred())
		Expect(resizing).To(BeTrue())

		disk.Capacity = vmTestQuantity(vmTestDataDiskGrown)
		resizing, err = r.growVMDataDisk(ctx, env, &disk)
		Expect(err).NotTo(HaveOccurred())
		Expect(resizing).To(BeFalse())
	})

	It("never creates or grows an external claim", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{{
			Name: "dataset", Type: aiv1alpha1.VMDataDiskShared, PVCName: vmTestSharedClaim,
		}}
		r, c, _ := newLifecycleReconciler()
		disks, err := r.vmDataDiskAttachments(ctx, env)
		Expect(err).NotTo(HaveOccurred())

		desired := env.DeepCopy()
		state, _, err := r.reconcileDataDisks(ctx, env, desired, disks, r.Config)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.phase).To(Equal(diskPhasePending))
		Expect(desired.Status.DataDisks[0].Provisioned).To(BeFalse())

		err = c.Get(ctx, client.ObjectKey{Name: vmTestSharedClaim, Namespace: env.Namespace}, &corev1.PersistentVolumeClaim{})
		Expect(err).To(HaveOccurred())
	})

	It("clears the reported disks when the spec has none", func() {
		env := vmTestEnvironment()
		r, _, _ := newLifecycleReconciler()
		disks, err := r.vmDataDiskAttachments(ctx, env)
		Expect(err).NotTo(HaveOccurred())

		desired := env.DeepCopy()
		desired.Status.DataDisks = []aiv1alpha1.VMDiskStatus{{Name: "stale", Phase: diskPhaseReady}}
		_, _, err = r.reconcileDataDisks(ctx, env, desired, disks, r.Config)
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.DataDisks).To(BeNil())
	})
})

var _ = Describe("VMEnvironment data disk migration", func() {
	It("refuses live migration for a virtiofs disk", func() {
		migratable, reason, _ := vmLiveMigratable([]vmDataDiskAttachment{{
			Name: vmTestDataDiskName, VolumeMode: corev1.PersistentVolumeFilesystem,
		}})
		Expect(migratable).To(BeFalse())
		Expect(reason).To(Equal(reasonSharedFilesystem))
	})

	It("refuses live migration for a Block claim that is not ReadWriteMany", func() {
		migratable, reason, _ := vmLiveMigratable([]vmDataDiskAttachment{{
			Name: vmTestDataDiskName, VolumeMode: corev1.PersistentVolumeBlock, Exists: true,
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		}})
		Expect(migratable).To(BeFalse())
		Expect(reason).To(Equal(reasonDiskNotShared))
	})

	It("allows live migration for a shared Block claim and for no disks", func() {
		migratable, reason, _ := vmLiveMigratable([]vmDataDiskAttachment{{
			Name: vmTestDataDiskName, VolumeMode: corev1.PersistentVolumeBlock, Exists: true,
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
		}})
		Expect(migratable).To(BeTrue())
		Expect(reason).To(Equal("LiveMigratable"))

		migratable, _, _ = vmLiveMigratable(nil)
		Expect(migratable).To(BeTrue())
	})
})

var _ = Describe("VMEnvironment stored disk signature", func() {
	env := vmTestEnvironment()

	It("reads back the disks the renderer wrote", func() {
		disks := []vmDataDiskAttachment{
			{
				Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
				VolumeMode: corev1.PersistentVolumeBlock, ReadOnly: true,
			},
			{
				Name: vmTestSharedClaim, PVCName: vmTestSharedClaim,
				VolumeMode: corev1.PersistentVolumeFilesystem,
			},
		}
		vm := newVirtualMachine(env, true, disks)
		Expect(vmStoredDataDiskSignature(vm)).To(Equal(vmDataDiskSignature(disks)))
	})

	It("changes when a disk is added", func() {
		one := []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock,
		}}
		two := []vmDataDiskAttachment{
			one[0],
			{Name: vmTestSharedClaim, PVCName: vmTestSharedClaim, VolumeMode: corev1.PersistentVolumeFilesystem},
		}
		Expect(vmDataDiskSignature(one)).NotTo(Equal(vmDataDiskSignature(two)))
	})

	It("treats an environment without a rendered VM as empty", func() {
		Expect(vmStoredDataDiskSignature(nil)).To(BeEmpty())
		Expect(vmDataDiskSignature(nil)).To(BeEmpty())
	})
})

var _ = Describe("VMEnvironment data disk deletion", func() {
	var ctx = context.Background()

	// vmOwnedDataDiskClaim builds one claim the environment controls.
	vmOwnedDataDiskClaim := func(env *aiv1alpha1.VMEnvironment, name string, retained bool) *corev1.PersistentVolumeClaim {
		disk := vmDataDiskAttachment{
			Name: name, PVCName: vmDataDiskPVCName(env, name),
			Size: vmTestQuantity(vmTestDataDiskSize), Owned: true, Retain: retained,
		}
		claim := newVMDataDiskClaim(env, disk, testVMDiskStorageClass)
		Expect(controllerutil.SetControllerReference(env, claim, testScheme)).To(Succeed())
		return claim
	}

	It("deletes an owned claim and detaches a retained one when the environment goes", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			{Name: vmTestKeptDiskName, Type: aiv1alpha1.VMDataDiskBlock, Size: vmTestQuantity(vmTestDataDiskSize), Retain: true},
			vmTestDataDisk(vmTestDroppedDiskName, vmTestQuantity(vmTestDataDiskSize)),
		}
		keep := vmOwnedDataDiskClaim(env, vmTestKeptDiskName, true)
		drop := vmOwnedDataDiskClaim(env, vmTestDroppedDiskName, false)
		r, c, _ := newLifecycleReconciler(keep, drop)

		Expect(r.deleteVMDataDisks(ctx, env)).To(Succeed())

		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(keep), stored)).To(Succeed())
		Expect(stored.OwnerReferences).To(BeEmpty())
		err := c.Get(ctx, client.ObjectKeyFromObject(drop), &corev1.PersistentVolumeClaim{})
		Expect(err).To(HaveOccurred())
	})

	It("leaves an external claim untouched", func() {
		env := vmTestEnvironment()
		external := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: vmTestSharedClaim, Namespace: env.Namespace,
			Labels: map[string]string{vmEnvironmentLabelKey: env.Name},
		}}
		r, c, _ := newLifecycleReconciler(external)

		Expect(r.deleteVMDataDisks(ctx, env)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(external), &corev1.PersistentVolumeClaim{})).To(Succeed())
	})

	It("collects the claim of a disk removed from the spec unless it was retained", func() {
		env := vmTestEnvironment()
		keep := vmOwnedDataDiskClaim(env, vmTestKeptDiskName, true)
		keep.Annotations[vmRetainAnnotation] = "true"
		drop := vmOwnedDataDiskClaim(env, vmTestDroppedDiskName, false)
		r, c, _ := newLifecycleReconciler(keep, drop)

		Expect(r.collectVMDataDiskOrphans(ctx, env)).To(Succeed())

		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(keep), stored)).To(Succeed())
		Expect(stored.OwnerReferences).To(BeEmpty())
		err := c.Get(ctx, client.ObjectKeyFromObject(drop), &corev1.PersistentVolumeClaim{})
		Expect(err).To(HaveOccurred())
	})

	It("keeps the claim of a disk the spec still names", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{vmTestDataDisk(vmTestDataDiskName, vmTestQuantity(vmTestDataDiskSize))}
		claim := vmOwnedDataDiskClaim(env, vmTestDataDiskName, false)
		r, c, _ := newLifecycleReconciler(claim)

		Expect(r.collectVMDataDiskOrphans(ctx, env)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), &corev1.PersistentVolumeClaim{})).To(Succeed())
	})
})
