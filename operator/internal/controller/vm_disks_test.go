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
	"strings"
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
	// vmTestMissingClaim is an external claim no spec creates: the attachment
	// resolving it stays unresolved, which is what defers a disk-change verdict.
	vmTestMissingClaim = "missing-shared-claim"
	// vmTestSharedDiskName is the name the Filesystem claim attaches under.
	vmTestSharedDiskName = "dataset"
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
	// vmTestRetainedValue is the retention annotation's recorded value.
	vmTestRetainedValue = "true"
)

// vmTestDataDisk is one spec entry the storage specs resolve.
func vmTestDataDisk(name string, size *resource.Quantity) aiv1alpha1.VMDataDisk {
	return aiv1alpha1.VMDataDisk{Name: name, Type: aiv1alpha1.VMDataDiskBlock, Size: size}
}

func vmTestQuantity(value string) *resource.Quantity {
	quantity := resource.MustParse(value)
	return &quantity
}

// vmTestOwnedClaim is a bound claim the platform created for env, at the size
// the suite's data disks use. It carries the labels that mark provenance, which
// is what lets the controller adopt it.
func vmTestOwnedClaim(env *aiv1alpha1.VMEnvironment, name string) *corev1.PersistentVolumeClaim {
	claim := vmTestBoundClaim(name, env.Namespace, vmTestDataDiskSize, vmTestDataDiskSize)
	claim.Labels = vmLabels(env.Name)
	claim.Labels[vmDiskRoleLabelKey] = vmDataDiskRoleValue
	return claim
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
		vm := newVirtualMachineWithRoCE(env, true, disks, nil, nil, nil)

		deviceDisks, _, _ := unstructured.NestedSlice(vm.Object, specField, "template", specField, "domain", "devices", "disks")
		Expect(deviceDisks).To(HaveLen(3))
		attached := deviceDisks[2].(map[string]any)
		Expect(attached).To(HaveKeyWithValue(nameField, vmTestDataDiskName))
		Expect(attached).To(HaveKeyWithValue("serial", vmTestDataDiskName))
		// KubeVirt's read-only flag is DiskTarget's, nested under the device
		// type; an entry-level field would be pruned by the API server.
		Expect(attached).To(HaveKeyWithValue(diskField, HaveKeyWithValue("readonly", true)))
		Expect(attached).NotTo(HaveKey("readOnly"))

		filesystems, _, _ := unstructured.NestedSlice(vm.Object, specField, "template", specField, "domain", "devices", "filesystems")
		Expect(filesystems).To(BeEmpty())

		volumes, _, _ := unstructured.NestedSlice(vm.Object, specField, "template", specField, "volumes")
		Expect(volumes).To(HaveLen(3))
		claim, _, _ := unstructured.NestedStringMap(volumes[2].(map[string]any), "persistentVolumeClaim")
		Expect(claim).To(Equal(map[string]string{claimNameField: vmDataDiskPVCName(env, vmTestDataDiskName)}))
	})

	It("reads the rendered disk signature back out of the VM", func() {
		disks := []vmDataDiskAttachment{
			{
				Name:       vmTestDataDiskName,
				PVCName:    vmDataDiskPVCName(env, vmTestDataDiskName),
				VolumeMode: corev1.PersistentVolumeBlock,
				ReadOnly:   true,
			},
			{Name: vmTestSharedDiskName, PVCName: vmTestSharedClaim, VolumeMode: corev1.PersistentVolumeFilesystem},
		}
		vm := newVirtualMachineWithRoCE(env, true, disks, nil, nil, nil)

		// The stored signature is what a later pass compares the spec against;
		// a field the renderer writes under the wrong name would surface here as
		// a spurious StopRequiredForDiskChange.
		stored, mountPathRecorded := vmStoredDataDiskSignature(vm)
		Expect(stored).To(Equal(vmDataDiskSignature(disks)))
		Expect(mountPathRecorded).To(BeTrue())
	})

	It("records the rendered disk signature on the VM", func() {
		disks := []vmDataDiskAttachment{{
			Name:       vmTestDataDiskName,
			PVCName:    vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock,
			MountPath:  vmTestDataDiskPath,
		}}
		vm := newVirtualMachineWithRoCE(env, true, disks, nil, nil, nil)

		// A mount path reaches the guest through cloud-init, not the VM template,
		// so the annotation is the only record a later pass can compare against.
		Expect(vm.GetAnnotations()).To(HaveKeyWithValue(vmDataDiskSignatureAnnotation, vmDataDiskSignature(disks)))
		Expect(vmDataDiskSignature(disks)).To(ContainSubstring(vmTestDataDiskPath))
	})

	It("bounds a long disk name's serial without colliding", func() {
		// Two accepted names that share their first 20 characters must still
		// reach the guest as two distinct devices.
		first := "aaaaaaaaaaaaaaaaaaaa-one"
		second := "aaaaaaaaaaaaaaaaaaaa-two"

		Expect(len(vmDiskSerial(first))).To(BeNumerically("<=", vmDiskSerialMaxLength))
		Expect(len(vmDiskSerial(second))).To(BeNumerically("<=", vmDiskSerialMaxLength))
		Expect(vmDiskSerial(first)).NotTo(Equal(vmDiskSerial(second)))
		// A name that fits is passed through unchanged.
		Expect(vmDiskSerial(vmTestDataDiskName)).To(Equal(vmTestDataDiskName))
	})

	It("changes the firmware UUID when the disk boot script changes", func() {
		plain := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)
		mounted := newVirtualMachineWithRoCE(env, true, []vmDataDiskAttachment{{
			Name:       vmTestDataDiskName,
			PVCName:    vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock,
			MountPath:  vmTestDataDiskPath,
		}}, nil, nil, nil)

		firmwareUUID := func(vm *unstructured.Unstructured) string {
			uuid, _, _ := unstructured.NestedString(vm.Object, specField, "template", specField, "domain", "firmware", "uuid")
			return uuid
		}
		// cloud-init's instance-id is this UUID: leaving it unchanged would keep
		// the first boot's user-data and the new disk block would never run.
		Expect(firmwareUUID(plain)).NotTo(Equal(firmwareUUID(mounted)))
		Expect(firmwareUUID(plain)).To(MatchRegexp(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`))
		// The same spec renders the same identity, so a stop and start alone
		// does not re-apply cloud-init.
		Expect(firmwareUUID(newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil))).To(Equal(firmwareUUID(plain)))
	})

	It("presents a Filesystem claim as a virtiofs filesystem", func() {
		disks := []vmDataDiskAttachment{{
			Name:       vmTestDataDiskName,
			PVCName:    vmTestSharedClaim,
			VolumeMode: corev1.PersistentVolumeFilesystem,
		}}
		vm := newVirtualMachineWithRoCE(env, true, disks, nil, nil, nil)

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
		Expect(claim.Annotations).To(HaveKeyWithValue(vmRetainAnnotation, vmTestRetainedValue))
		Expect(claim.Spec.AccessModes).To(Equal([]corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}))
		Expect(*claim.Spec.VolumeMode).To(Equal(corev1.PersistentVolumeBlock))
		Expect(*claim.Spec.StorageClassName).To(Equal(testVMDiskStorageClass))
		Expect(claim.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse(vmTestDataDiskSize)))
	})

	It("gives the root device a serial so the boot script can find it", func() {
		vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)

		deviceDisks, _, _ := unstructured.NestedSlice(vm.Object, specField, "template", specField, "domain", "devices", "disks")
		Expect(deviceDisks).To(HaveLen(2))
		Expect(deviceDisks[0]).To(HaveKeyWithValue(nameField, vmRootDiskDeviceName))
		Expect(deviceDisks[0]).To(HaveKeyWithValue("serial", vmRootDiskDeviceName))
		// The cloud-init drive has no filesystem to find, so it needs no serial.
		Expect(deviceDisks[1]).NotTo(HaveKey("serial"))
	})

	It("keeps LiveMigrate while every disk can move with the guest", func() {
		disks := []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, PVCName: vmTestSharedClaim,
			VolumeMode: corev1.PersistentVolumeBlock, Exists: true,
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
		}}
		vm := newVirtualMachineWithRoCE(env, true, disks, nil, nil, nil)

		strategy, _, _ := unstructured.NestedString(vm.Object, specField, "template", specField, "evictionStrategy")
		Expect(strategy).To(Equal("LiveMigrate"))
	})

	It("renders evictionStrategy None when a disk blocks live migration", func() {
		disks := []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, PVCName: vmTestSharedClaim,
			VolumeMode: corev1.PersistentVolumeFilesystem,
		}}
		vm := newVirtualMachineWithRoCE(env, true, disks, nil, nil, nil)

		strategy, _, _ := unstructured.NestedString(vm.Object, specField, "template", specField, "evictionStrategy")
		Expect(strategy).To(Equal("None"))
	})
})

var _ = Describe("VMEnvironment data disk cloud-init", func() {
	env := vmTestEnvironment()

	// vmDiskScripts parses the boot script back out of userdata, which also pins
	// that the block is valid YAML. The disk steps run on every boot through
	// bootcmd; the host-key step is the one runcmd entry, which scripts-user
	// runs after cloud-init's ssh module.
	vmDiskScripts := func(disks []vmDataDiskAttachment) []string {
		secret := newCloudInitSecretWithRoCE(env, []string{testVMSSHKey}, "", []string{testVMDNSServer}, nil, nil, disks, nil)
		var parsed struct {
			Bootcmd []string `json:"bootcmd"`
			Runcmd  []string `json:"runcmd"`
		}
		Expect(yaml.Unmarshal(secret.Data[vmCloudInitUserDataKey], &parsed)).To(Succeed())
		Expect(parsed.Runcmd).To(HaveLen(1))
		return parsed.Bootcmd
	}

	It("formats an owned disk only when it is positively blank, and mounts it by UUID", func() {
		disks := []vmDataDiskAttachment{{
			Name:       vmTestDataDiskName,
			PVCName:    vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock,
			MountPath:  vmTestDataDiskPath,
			Owned:      true,
			Size:       vmTestQuantity(vmTestDataDiskSize),
		}}
		boot := vmDiskScripts(disks)

		// The root filesystem is grown on every boot, behind a guard of its own.
		Expect(boot[0]).To(ContainSubstring("root=" + vmDiskDevicePath(vmRootDiskDeviceName)))
		Expect(boot[0]).To(ContainSubstring(`if [ -e "$root" ]; then`))
		Expect(boot[0]).To(ContainSubstring(`growpart "$root" 1`))
		Expect(boot[0]).To(ContainSubstring(`resize2fs "$part"`))
		Expect(boot[0]).To(ContainSubstring("xfs_growfs /"))

		// The disk's own block is guarded on its device, so a boot without it
		// skips only that block. Only a probe that finds nothing at all formats
		// the disk: a whole-device TYPE is empty for a partitioned disk too.
		Expect(boot[1]).To(ContainSubstring("dev=" + vmDiskDevicePath(vmTestDataDiskName)))
		Expect(boot[1]).To(ContainSubstring(`if [ -e "$dev" ]; then`))
		Expect(boot[1]).To(ContainSubstring(`blank=$(wipefs -n "$dev" 2>/dev/null)`))
		Expect(boot[1]).To(ContainSubstring(`if [ $? -eq 0 ] && [ -z "$blank" ]; then mkfs.ext4 -F "$dev"; fi`))
		Expect(boot[1]).NotTo(ContainSubstring("blkid -s TYPE"))
		// No label: ext4 allows 16 bytes and a disk name may be 32.
		Expect(boot[1]).NotTo(ContainSubstring("mkfs.ext4 -F -L"))
		Expect(boot[1]).To(ContainSubstring(`resize2fs "$dev"`))
		Expect(boot[1]).To(ContainSubstring("mkdir -p " + vmTestDataDiskPath))

		// cloud-init does not order bootcmd after udev, so each device is waited
		// for; one that is still missing is reported rather than skipped, and the
		// mount path is removed or locked so nothing can write to the root
		// filesystem in its place.
		Expect(boot[1]).To(ContainSubstring(`udevadm settle --timeout=30`))
		Expect(boot[1]).To(ContainSubstring("is absent; " + vmTestDataDiskPath + " is not a mount point"))
		Expect(boot[1]).To(ContainSubstring("rmdir " + vmTestDataDiskPath))
		Expect(boot[1]).To(ContainSubstring("chmod 000 " + vmTestDataDiskPath))

		// One fstab step rebuilds the platform section from the current disks,
		// so an entry the spec no longer asks for cannot linger.
		Expect(boot).To(HaveLen(3))
		Expect(boot[2]).To(ContainSubstring(`sed '/^# BEGIN cubestack-disks$/,/^# END cubestack-disks$/d' /etc/fstab`))
		Expect(boot[2]).To(ContainSubstring(`echo '# BEGIN cubestack-disks'`))
		Expect(boot[2]).To(ContainSubstring(`uuid=$(blkid -s UUID -o value ` + vmDiskDevicePath(vmTestDataDiskName)))
		Expect(boot[2]).To(ContainSubstring(`echo "UUID=$uuid ` + vmTestDataDiskPath + ` ext4 defaults,nofail 0 2"`))
		Expect(boot[2]).To(ContainSubstring(`echo '# END cubestack-disks'`))
		Expect(boot[2]).To(ContainSubstring("mount -a || true"))
		// Appending with a grep guard is what left a removed mount path behind.
		Expect(boot[2]).NotTo(ContainSubstring("grep -q"))

		// No block ends with an exit: a boot without one device must end that
		// entry cleanly rather than fail the bootcmd stage.
		for _, script := range boot {
			Expect(script).NotTo(MatchRegexp(`(?m)^\s*exit\b`))
		}
	})

	It("restores the guest's own host keys after cloud-init's ssh module has run", func() {
		secret := newCloudInitSecretWithRoCE(env, []string{testVMSSHKey}, "", []string{testVMDNSServer}, nil, nil, nil, nil)
		var parsed struct {
			Bootcmd []string `json:"bootcmd"`
			Runcmd  []string `json:"runcmd"`
		}
		Expect(yaml.Unmarshal(secret.Data[vmCloudInitUserDataKey], &parsed)).To(Succeed())

		// runcmd's script is executed by scripts-user in cloud_final_modules, and
		// the ssh module runs in cloud_init_modules, so this step is the first
		// that sees the keys the module just made for a new instance-id.
		Expect(parsed.Runcmd).To(HaveLen(1))
		Expect(parsed.Runcmd[0]).To(ContainSubstring(`cp -p /etc/ssh/ssh_host_* /var/lib/cubestack/`))
		Expect(parsed.Runcmd[0]).To(ContainSubstring(`cp -p /var/lib/cubestack/ssh_host_* /etc/ssh/`))
		Expect(parsed.Runcmd[0]).To(ContainSubstring("systemctl reload ssh"))
		for _, script := range parsed.Bootcmd {
			Expect(script).NotTo(ContainSubstring("ssh_host_"))
		}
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
		boot := vmDiskScripts(disks)

		Expect(boot).To(HaveLen(4))
		Expect(boot[1]).NotTo(ContainSubstring(vmTestMkfsCommand))
		Expect(boot[2]).NotTo(ContainSubstring(vmTestMkfsCommand))
		Expect(boot[3]).To(ContainSubstring("ro,nofail"))
		Expect(boot[3]).To(ContainSubstring("defaults,nofail"))
		Expect(boot[3]).To(ContainSubstring("mount -a || true"))

		// A read-only or external disk is not resized from the guest either.
		Expect(boot[1]).NotTo(ContainSubstring(`resize2fs "$dev"`))
		Expect(boot[2]).NotTo(ContainSubstring(`resize2fs "$dev"`))
	})

	It("mounts a Filesystem claim by its virtiofs tag", func() {
		disks := []vmDataDiskAttachment{{
			Name:       vmTestDataDiskName,
			PVCName:    vmTestSharedClaim,
			VolumeMode: corev1.PersistentVolumeFilesystem,
			MountPath:  vmTestDataDiskPath,
		}}
		boot := vmDiskScripts(disks)

		Expect(boot).To(HaveLen(3))
		Expect(boot[1]).To(ContainSubstring("mkdir -p " + vmTestDataDiskPath))
		Expect(boot[1]).NotTo(ContainSubstring(vmTestMkfsCommand))
		Expect(boot[2]).To(ContainSubstring(
			`echo '` + vmTestDataDiskName + " " + vmTestDataDiskPath + " virtiofs defaults,nofail 0 0'"))
	})

	It("leaves a disk without a mount path attached but unmounted", func() {
		disks := []vmDataDiskAttachment{{
			Name:       vmTestDataDiskName,
			PVCName:    vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock,
			Owned:      true,
			Size:       vmTestQuantity(vmTestDataDiskSize),
		}}
		boot := vmDiskScripts(disks)

		// Only the root block and the (empty) managed fstab section are left: the
		// disk has nothing to do at boot, and the platform never formats a disk
		// it was not asked to mount.
		Expect(boot).To(HaveLen(2))
		Expect(boot[1]).To(ContainSubstring(vmFstabBeginMarker))
		Expect(boot[1]).NotTo(ContainSubstring(vmTestDataDiskName))
		Expect(boot[1]).To(ContainSubstring("mount -a || true"))
	})
})

var _ = Describe("VMEnvironment data disk storage", func() {
	var ctx = context.Background()

	It("bounds a long environment name's claim name and keeps two apart", func() {
		// An environment name may use the full 63 characters its CRD allows and a
		// disk name 32 more, so the derived claim name has to be shortened — but
		// not in a way that collapses two environments sharing a prefix onto one
		// claim.
		long := strings.Repeat("a", derivedNameLimit)
		first := vmTestEnvironment()
		first.Name = long
		second := vmTestEnvironment()
		second.Name = long[:derivedNameLimit-1] + "b"
		disk := strings.Repeat("d", 32)

		name := vmDataDiskPVCName(first, disk)
		Expect(len(name)).To(BeNumerically("<=", derivedNameLimit))
		Expect(name).To(HaveSuffix(vmDataDiskInfix + disk))
		Expect(vmDataDiskPVCName(second, disk)).NotTo(Equal(name))

		// A name that fits is used as written.
		env := vmTestEnvironment()
		Expect(vmDataDiskPVCName(env, vmTestDataDiskName)).To(Equal(env.Name + vmDataDiskInfix + vmTestDataDiskName))
	})

	It("keeps an importing system disk ahead of a resizing data disk", func() {
		// Resizing is usable while an import is not: taking the Resizing state
		// would erase the import and StorageReady would call the disks ready.
		importing := vmStorageState{phase: diskPhaseImporting, message: "cloning"}
		resizing := vmStorageState{phase: diskPhaseResizing, message: "growing", ready: true, resizing: true}

		merged := worseVMStorageState(importing, resizing)
		Expect(merged.ready).To(BeFalse())
		Expect(merged.phase).To(Equal(diskPhaseImporting))
		Expect(worseVMStorageState(resizing, importing).phase).To(Equal(diskPhaseImporting))

		// Among ready states the more serious one still wins.
		ready := vmStorageState{phase: diskPhaseReady, ready: true}
		Expect(worseVMStorageState(ready, resizing).phase).To(Equal(diskPhaseResizing))
	})

	It("creates a missing owned claim and reports it pending until it binds", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			vmTestDataDisk(vmTestDataDiskName, vmTestQuantity(vmTestDataDiskSize)),
		}
		r, c, _ := newLifecycleReconciler()
		disks, err := r.vmDataDiskAttachments(ctx, env)
		Expect(err).NotTo(HaveOccurred())

		desired := env.DeepCopy()
		state, resolved, err := r.reconcileDataDisks(ctx, env, desired, disks, r.Config, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.phase).To(Equal(diskPhasePending))
		// An unbound disk holds the guest: StorageReady is false until it binds.
		Expect(state.ready).To(BeFalse())
		Expect(resolved[0].Exists).To(BeTrue())
		// The pass that creates the claim renders the guest from what it
		// resolved: an empty access-mode list would report the disk as blocking
		// live migration on this pass and migratable on the next one.
		Expect(resolved[0].AccessModes).To(Equal([]corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}))

		claim := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKey{Name: vmDataDiskPVCName(env, vmTestDataDiskName), Namespace: env.Namespace}, claim)).To(Succeed())
		Expect(claim.OwnerReferences).To(HaveLen(1))
		Expect(claim.Annotations).To(HaveKeyWithValue(vmRetainAnnotation, "false"))

		Expect(desired.Status.DataDisks).To(HaveLen(1))
		Expect(desired.Status.DataDisks[0].Phase).To(Equal(diskPhasePending))
		Expect(desired.Status.DataDisks[0].PVCName).To(Equal(claim.Name))
	})

	It("adopts an ownerless claim this environment created, and no other", func() {
		env := vmTestEnvironment()
		disk := vmDataDiskAttachment{Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			Owned: true, Exists: true}
		mine := newVMDataDiskClaim(env, vmDataDiskAttachment{
			Name: vmTestDataDiskName, PVCName: disk.PVCName, Size: vmTestQuantity(vmTestDataDiskSize),
		}, testVMDiskStorageClass)
		stray := vmTestBoundClaim(disk.PVCName+"-stray", env.Namespace, vmTestDataDiskSize, vmTestDataDiskSize)
		mine.UID = types.UID("mine-data-uid")
		r, c, _ := newLifecycleReconciler(mine, stray)
		disk.ClaimUID = mine.UID
		Expect(r.ownVMDataDisk(ctx, env, &disk)).To(Succeed())
		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(mine), stored)).To(Succeed())
		Expect(metav1.GetControllerOf(stored)).NotTo(BeNil())
		Expect(metav1.GetControllerOf(stored).UID).To(Equal(env.UID))

		// A claim this environment did not create is never adopted: a reference
		// here would hand it to the garbage collector when the environment is
		// deleted.
		strayDisk := disk
		strayDisk.PVCName = stray.Name
		strayDisk.ClaimUID = stray.UID
		err := r.ownVMDataDisk(ctx, env, &strayDisk)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not controlled by this environment"))
		storedStray := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(stray), storedStray)).To(Succeed())
		Expect(storedStray.OwnerReferences).To(BeEmpty())
	})

	It("refuses to adopt a claim replaced since the pass resolved it", func() {
		env := vmTestEnvironment()
		disk := vmDataDiskAttachment{
			Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			Owned: true, Exists: true,
		}
		// The replacement carries this environment's labels and a retained
		// record, while the attachment still holds the non-retained decision
		// resolved from its predecessor: an owner reference added here would make
		// the garbage collector delete a disk that is meant to outlive the
		// environment.
		replacement := vmTestOwnedClaim(env, disk.PVCName)
		replacement.UID = types.UID("replacement-uid")
		replacement.Annotations = map[string]string{vmRetainAnnotation: vmTestRetainedValue}
		r, c, _ := newLifecycleReconciler(replacement)

		err := r.ownVMDataDisk(ctx, env, &disk)
		Expect(errors.Is(err, errVMDataDiskRace)).To(BeTrue())

		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(replacement), stored)).To(Succeed())
		Expect(stored.OwnerReferences).To(BeEmpty())
	})

	It("refuses a retained ownerless claim without the data-disk role label", func() {
		env := vmTestEnvironment()
		name := vmDataDiskPVCName(env, vmTestDataDiskName)
		claim := vmTestOwnedClaim(env, name)
		delete(claim.Labels, vmDiskRoleLabelKey)
		claim.Annotations = map[string]string{vmRetainAnnotation: vmTestRetainedValue}
		r, _, _ := newLifecycleReconciler(claim)
		disks, err := r.vmDataDiskAttachments(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(disks).To(BeEmpty())

		disk := vmDataDiskAttachment{
			Name: vmTestDataDiskName, PVCName: name, Owned: true, Exists: true,
			ClaimUID: claim.UID, Retain: true, Retained: true, RetainKnown: true,
		}
		err = r.ownVMDataDisk(ctx, env, &disk)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not controlled by this environment"))
	})

	It("reuses a retained ownerless data claim only when both provenance labels match", func() {
		env := vmTestEnvironment()
		name := vmDataDiskPVCName(env, vmTestDataDiskName)
		claim := vmTestOwnedClaim(env, name)
		claim.UID = types.UID("retained-data-disk-uid")
		claim.Annotations = map[string]string{vmRetainAnnotation: vmTestRetainedValue}
		r, c, _ := newLifecycleReconciler(claim)
		disk := vmDataDiskAttachment{
			Name: vmTestDataDiskName, PVCName: name, Owned: true, Exists: true,
			ClaimUID: claim.UID, Retain: true, Retained: true, RetainKnown: true,
		}

		Expect(r.ownVMDataDisk(ctx, env, &disk)).To(Succeed())
		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), stored)).To(Succeed())
		Expect(stored.OwnerReferences).To(BeEmpty())
	})

	It("refuses to adopt a claim that won an AlreadyExists race", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			vmTestDataDisk(vmTestDataDiskName, vmTestQuantity(vmTestDataDiskSize)),
		}
		// The claim appears after the resolver read the namespace but before the
		// create runs, and it contradicts every guess the resolver made: ownerless
		// and retained, ReadWriteOnce, and a Filesystem volume where the spec
		// asked for a platform-owned block disk.
		claim := vmTestBoundClaim(vmDataDiskPVCName(env, vmTestDataDiskName), env.Namespace, vmTestDataDiskSize, vmTestDataDiskSize)
		claim.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
		mode := corev1.PersistentVolumeFilesystem
		claim.Spec.VolumeMode = &mode
		claim.Annotations = map[string]string{vmRetainAnnotation: vmTestRetainedValue}
		r, c, _ := newLifecycleReconciler(claim)
		resolvedBefore := []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, Owned: true,
			Size: vmTestQuantity(vmTestDataDiskSize),
		}}

		desired := env.DeepCopy()
		state, resolved, err := r.reconcileDataDisks(ctx, env, desired, resolvedBefore, r.Config, false)
		Expect(errors.Is(err, errVMDataDiskRace)).To(BeTrue())
		// Waiting on the stored claim, not failing: it is a race, not a fault.
		Expect(state.phase).To(Equal(diskPhasePending))
		// The pass fills nothing from a claim the spec gate never checked, so no
		// render or ownership decision is made on its shape.
		Expect(resolved[0].VolumeMode).To(Equal(corev1.PersistentVolumeBlock))
		Expect(resolved[0].AccessModes).To(BeEmpty())

		// The stored claim keeps its own record: no reference is added, so the
		// garbage collector never takes a disk this environment did not create.
		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), stored)).To(Succeed())
		Expect(stored.OwnerReferences).To(BeEmpty())
		Expect(stored.Annotations).To(HaveKeyWithValue(vmRetainAnnotation, vmTestRetainedValue))
	})

	It("latches a refused disk change on the VM it stops", func() {
		env := vmTestEnvironment()
		disks := []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, Owned: true, Exists: true,
			Size: vmTestQuantity(vmTestDataDiskSize), Requested: vmTestQuantity(vmTestDataDiskSize),
		}}
		vm := newVirtualMachineWithRoCE(env, true, disks, nil, nil, nil)
		Expect(controllerutil.SetControllerReference(env, vm, testScheme)).To(Succeed())
		r, c, _ := newLifecycleReconciler(vm)

		Expect(r.quarantineVM(ctx, env, vm, true, time.Now())).To(Succeed())

		stored := newVirtualMachineObject()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(vm), stored)).To(Succeed())
		Expect(vmStoredRunning(stored)).To(BeFalse())
		// The stop is the enforcement of the refusal, so the refusal must
		// outlive it: the stopped flag alone would let the next pass restart the
		// guest with the disks the user never stopped it for.
		Expect(stored.GetAnnotations()).To(HaveKeyWithValue(vmDiskChangeRefusedAnnotation, vmDiskChangeRefusedValue))
		Expect(stored.GetAnnotations()).NotTo(HaveKey(vmSpecHashAnnotation))
	})

	It("clears the refusal latch once the change no longer applies", func() {
		env := vmTestEnvironment()
		vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)
		Expect(controllerutil.SetControllerReference(env, vm, testScheme)).To(Succeed())
		annotations := vm.GetAnnotations()
		annotations[vmDiskChangeRefusedAnnotation] = vmDiskChangeRefusedValue
		vm.SetAnnotations(annotations)
		r, c, _ := newLifecycleReconciler(vm)
		image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})

		handled, err := r.vmSpecGate(ctx, env, env.DeepCopy(), image, vm, nil, nil, nil, nil, r.Config.defaulted(), time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(handled).To(BeFalse())

		stored := newVirtualMachineObject()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(vm), stored)).To(Succeed())
		Expect(stored.GetAnnotations()).NotTo(HaveKey(vmDiskChangeRefusedAnnotation))
	})

	It("keeps the refusal latch while a referenced claim is unresolved", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{{
			Name: vmTestSharedDiskName, Type: aiv1alpha1.VMDataDiskShared, PVCName: vmTestSharedClaim,
		}}
		vm := newVirtualMachineWithRoCE(env, false, []vmDataDiskAttachment{{
			Name: vmTestSharedDiskName, PVCName: vmTestSharedClaim, VolumeMode: corev1.PersistentVolumeBlock,
		}}, nil, nil, nil)
		Expect(controllerutil.SetControllerReference(env, vm, testScheme)).To(Succeed())
		annotations := vm.GetAnnotations()
		annotations[vmDiskChangeRefusedAnnotation] = vmDiskChangeRefusedValue
		vm.SetAnnotations(annotations)
		r, c, _ := newLifecycleReconciler(vm)
		image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
		// The referenced claim does not exist, so its volume mode is unknown
		// and the signatures cannot be compared: the claim's absence is not
		// evidence that the user reverted the change.
		disks, err := r.vmDataDiskAttachments(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(disks).To(HaveLen(1))
		Expect(disks[0].Exists).To(BeFalse())

		handled, err := r.vmSpecGate(ctx, env, env.DeepCopy(), image, vm, nil, nil, nil, disks, r.Config.defaulted(), time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(handled).To(BeTrue())

		stored := newVirtualMachineObject()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(vm), stored)).To(Succeed())
		Expect(stored.GetAnnotations()).To(HaveKeyWithValue(vmDiskChangeRefusedAnnotation, vmDiskChangeRefusedValue))

		// Restoring the claim does not lift the refusal by itself: its mode is
		// now known and the signature still differs from the one the stored VM
		// was rendered with, so the change — and the latch — stay refused.
		mode := corev1.PersistentVolumeFilesystem
		claim := vmTestBoundClaim(vmTestSharedClaim, env.Namespace, vmTestDataDiskSize, vmTestDataDiskSize)
		claim.Spec.VolumeMode = &mode
		Expect(c.Create(ctx, claim)).To(Succeed())
		disks, err = r.vmDataDiskAttachments(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(disks[0].Exists).To(BeTrue())

		desired := env.DeepCopy()
		handled, err = r.vmSpecGate(ctx, env, desired, image, vm, nil, nil, nil, disks, r.Config.defaulted(), time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(handled).To(BeTrue())
		accepted := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionAccepted)
		Expect(accepted).NotTo(BeNil())
		Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
		Expect(accepted.Reason).To(Equal(reasonStopRequiredForDiskChange))

		Expect(c.Get(ctx, client.ObjectKeyFromObject(vm), stored)).To(Succeed())
		Expect(stored.GetAnnotations()).To(HaveKeyWithValue(vmDiskChangeRefusedAnnotation, vmDiskChangeRefusedValue))
	})

	It("reports a bound disk whose volume matches the spec as ready", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			vmTestDataDisk(vmTestDataDiskName, vmTestQuantity(vmTestDataDiskSize)),
		}
		claim := vmTestOwnedClaim(env, vmDataDiskPVCName(env, vmTestDataDiskName))
		r, _, _ := newLifecycleReconciler(claim)
		disks, err := r.vmDataDiskAttachments(ctx, env)
		Expect(err).NotTo(HaveOccurred())

		desired := env.DeepCopy()
		state, _, err := r.reconcileDataDisks(ctx, env, desired, disks, r.Config, false)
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
		state, _, err := r.reconcileDataDisks(ctx, env, desired, disks, r.Config, false)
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
		claim := vmTestOwnedClaim(env, vmDataDiskPVCName(env, vmTestDataDiskName))
		claim.UID = types.UID("resolved-data-disk-uid")
		r, c, _ := newLifecycleReconciler(claim)
		disks, err := r.vmDataDiskAttachments(ctx, env)
		Expect(err).NotTo(HaveOccurred())

		desired := env.DeepCopy()
		state, _, err := r.reconcileDataDisks(ctx, env, desired, disks, r.Config, false)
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
		claim := vmTestBoundClaim(name, env.Namespace, vmTestDataDiskSize, vmTestDataDiskSize)
		claim.UID = types.UID("resolved-resize-uid")
		r, c, _ := newLifecycleReconciler(claim)

		disk := vmDataDiskAttachment{
			Name: vmTestDataDiskName, PVCName: name, VolumeMode: corev1.PersistentVolumeBlock,
			Owned: true, Exists: true, Bound: true, ClaimUID: claim.UID,
			Size: vmTestQuantity(vmTestDataDiskGrown), Requested: vmTestQuantity(vmTestDataDiskSize),
			Capacity: vmTestQuantity(vmTestDataDiskSize),
		}
		resizing, err := r.growVMDataDisk(ctx, env, &disk, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(resizing).To(BeTrue())

		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), stored)).To(Succeed())
		Expect(stored.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse(vmTestDataDiskGrown)))

		disk.Capacity = vmTestQuantity(vmTestDataDiskGrown)
		resizing, err = r.growVMDataDisk(ctx, env, &disk, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(resizing).To(BeFalse())
	})

	It("retries rather than resizing a same-name replacement claim", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			vmTestDataDisk(vmTestDataDiskName, vmTestQuantity(vmTestDataDiskGrown)),
		}
		name := vmDataDiskPVCName(env, vmTestDataDiskName)
		replacement := vmTestOwnedClaim(env, name)
		replacement.UID = types.UID("replacement-resize-uid")
		r, c, _ := newLifecycleReconciler(replacement)
		disk := vmDataDiskAttachment{
			Name: vmTestDataDiskName, PVCName: name, VolumeMode: corev1.PersistentVolumeBlock,
			Owned: true, Exists: true, Bound: true, ClaimUID: types.UID("resolved-resize-uid"),
			Size: vmTestQuantity(vmTestDataDiskGrown), Requested: vmTestQuantity(vmTestDataDiskSize),
			Capacity: vmTestQuantity(vmTestDataDiskSize),
		}

		resizing, err := r.growVMDataDisk(ctx, env, &disk, false)
		Expect(errors.Is(err, errVMDataDiskRace)).To(BeTrue())
		Expect(resizing).To(BeFalse())
		state, _, err := r.reconcileDataDisks(ctx, env, env.DeepCopy(), []vmDataDiskAttachment{disk}, r.Config, false)
		Expect(errors.Is(err, errVMDataDiskRace)).To(BeTrue())
		Expect(state.phase).To(Equal(diskPhasePending))

		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(replacement), stored)).To(Succeed())
		Expect(stored.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse(vmTestDataDiskSize)))
	})

	It("retries if the fresh PVC request no longer matches the resolved request", func() {
		env := vmTestEnvironment()
		name := vmDataDiskPVCName(env, vmTestDataDiskName)
		claim := vmTestBoundClaim(name, env.Namespace, vmTestDataDiskGrown, vmTestDataDiskSize)
		claim.UID = types.UID("stable-resize-uid")
		r, c, _ := newLifecycleReconciler(claim)
		disk := vmDataDiskAttachment{
			Name: vmTestDataDiskName, PVCName: name, VolumeMode: corev1.PersistentVolumeBlock,
			Owned: true, Exists: true, Bound: true, ClaimUID: claim.UID,
			Size: vmTestQuantity("300Gi"), Requested: vmTestQuantity(vmTestDataDiskSize),
			Capacity: vmTestQuantity(vmTestDataDiskSize),
		}

		resizing, err := r.growVMDataDisk(ctx, env, &disk, false)
		Expect(errors.Is(err, errVMDataDiskRace)).To(BeTrue())
		Expect(resizing).To(BeFalse())
		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), stored)).To(Succeed())
		Expect(stored.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse(vmTestDataDiskGrown)))
	})

	It("leaves a stopped guest's disk claim unchanged", func() {
		env := vmTestEnvironment()
		name := vmDataDiskPVCName(env, vmTestDataDiskName)
		claim := vmTestBoundClaim(name, env.Namespace, vmTestDataDiskSize, vmTestDataDiskSize)
		claim.UID = types.UID("resolved-open-disk-uid")
		r, c, _ := newLifecycleReconciler(claim)

		disk := vmDataDiskAttachment{
			Name: vmTestDataDiskName, PVCName: name, VolumeMode: corev1.PersistentVolumeBlock,
			Owned: true, Exists: true, Bound: true, ClaimUID: claim.UID,
			Size: vmTestQuantity(vmTestDataDiskGrown), Requested: vmTestQuantity(vmTestDataDiskSize),
			Capacity: vmTestQuantity(vmTestDataDiskSize),
		}
		resizing, err := r.growVMDataDisk(ctx, env, &disk, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(resizing).To(BeFalse())

		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), stored)).To(Succeed())
		Expect(stored.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse(vmTestDataDiskSize)))
	})

	It("never rewrites the retention decision recorded on a claim", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			vmTestDataDisk(vmTestDataDiskName, vmTestQuantity(vmTestDataDiskSize)),
		}
		claim := vmTestBoundClaim(vmDataDiskPVCName(env, vmTestDataDiskName), env.Namespace, vmTestDataDiskSize, vmTestDataDiskSize)
		claim.Labels = vmLabels(env.Name)
		claim.Labels[vmDiskRoleLabelKey] = vmDataDiskRoleValue
		claim.Annotations = map[string]string{vmRetainAnnotation: vmTestRetainedValue}
		r, c, _ := newLifecycleReconciler(claim)
		disks, err := r.vmDataDiskAttachments(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(disks[0].RetainKnown).To(BeTrue())
		Expect(disks[0].Retained).To(BeTrue())

		// The spec says the disk is not retained, but the claim was created
		// retained. Reconciling must not record the new decision: a disk removed
		// and re-added with the other value would otherwise be made deletable.
		// The gate refuses the mismatch instead.
		desired := env.DeepCopy()
		state, _, err := r.reconcileDataDisks(ctx, env, desired, disks, r.Config, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.phase).To(Equal(diskPhaseReady))

		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), stored)).To(Succeed())
		Expect(stored.Annotations).To(HaveKeyWithValue(vmRetainAnnotation, vmTestRetainedValue),
			"the creation-time record is authoritative")
		Expect(stored.OwnerReferences).To(BeEmpty(),
			"a retained claim stays detached so a same-name rebuild can adopt it")
	})

	It("refuses a claim another controller owns", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			vmTestDataDisk(vmTestDataDiskName, vmTestQuantity(vmTestDataDiskSize)),
		}
		claim := vmTestBoundClaim(vmDataDiskPVCName(env, vmTestDataDiskName), env.Namespace, vmTestDataDiskSize, vmTestDataDiskSize)
		foreign := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: "foreign-claim", Namespace: env.Namespace, UID: types.UID("foreign-uid"),
		}}
		Expect(controllerutil.SetControllerReference(foreign, claim, testScheme)).To(Succeed())
		r, _, _ := newLifecycleReconciler(claim)
		disks, err := r.vmDataDiskAttachments(ctx, env)
		Expect(err).NotTo(HaveOccurred())

		desired := env.DeepCopy()
		state, _, err := r.reconcileDataDisks(ctx, env, desired, disks, r.Config, false)
		Expect(err).To(HaveOccurred())
		Expect(state.phase).To(Equal(diskPhaseFailed))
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
		state, _, err := r.reconcileDataDisks(ctx, env, desired, disks, r.Config, false)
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
		_, _, err = r.reconcileDataDisks(ctx, env, desired, disks, r.Config, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(desired.Status.DataDisks).To(BeNil())
	})
})

var _ = Describe("VMEnvironment data disk migration", func() {
	It("refuses live migration for a virtiofs disk", func() {
		migratable, reason, _ := vmLiveMigratable(true, []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, VolumeMode: corev1.PersistentVolumeFilesystem,
		}}, false, true)
		Expect(migratable).To(BeFalse())
		Expect(reason).To(Equal(reasonSharedFilesystem))
	})

	It("refuses live migration for a Block claim that is not ReadWriteMany", func() {
		migratable, reason, _ := vmLiveMigratable(true, []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, VolumeMode: corev1.PersistentVolumeBlock, Exists: true,
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		}}, false, true)
		Expect(migratable).To(BeFalse())
		Expect(reason).To(Equal(reasonDiskNotShared))
	})

	It("refuses live migration for a passthrough device", func() {
		migratable, reason, _ := vmLiveMigratable(true, nil, true, true)
		Expect(migratable).To(BeFalse())
		Expect(reason).To(Equal(reasonPassthroughDevices))

		env := gpuEnvironment()
		Expect(vmHasPassthroughDevices(env, nil)).To(BeTrue())
		Expect(vmHasPassthroughDevices(vmTestEnvironment(), roceTestAttachment())).To(BeTrue())
		Expect(vmHasPassthroughDevices(vmTestEnvironment(), nil)).To(BeFalse())
	})

	It("treats a running guest's passthrough devices as still held", func() {
		Expect(vmInstanceHasPassthroughDevices(nil)).To(BeFalse())
		Expect(vmInstanceHasPassthroughDevices(instanceCarryingDisks(vmTestEnvironment(), nil))).To(BeFalse())
		Expect(vmInstanceHasPassthroughDevices(instanceCarryingDisks(gpuEnvironment(), nil))).To(BeTrue())

		roceVM := newVirtualMachineWithRoCE(vmTestEnvironment(), true, nil, nil, nil, roceTestAttachment())
		spec, _, err := unstructured.NestedMap(roceVM.Object, specField, "template", specField)
		Expect(err).NotTo(HaveOccurred())
		roceVMI := virtualMachineInstanceFor(vmTestEnvironment())
		Expect(unstructured.SetNestedMap(roceVMI.Object, spec, specField)).To(Succeed())
		Expect(vmInstanceHasPassthroughDevices(roceVMI)).To(BeTrue())
	})

	It("allows live migration for a shared Block claim and for no disks", func() {
		migratable, reason, _ := vmLiveMigratable(true, []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, VolumeMode: corev1.PersistentVolumeBlock, Exists: true,
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
		}}, false, true)
		Expect(migratable).To(BeTrue())
		Expect(reason).To(Equal("LiveMigratable"))

		migratable, _, _ = vmLiveMigratable(true, nil, false, true)
		Expect(migratable).To(BeTrue())
	})
})

// instanceCarryingDisks builds the instance KubeVirt starts for a VirtualMachine
// rendered with these disks. An instance's own spec is that template one level up,
// which is the shape vmInstanceDataDiskSignature reads (::vmTemplateDataDisks).
func instanceCarryingDisks(env *aiv1alpha1.VMEnvironment, disks []vmDataDiskAttachment) *unstructured.Unstructured {
	vmi := virtualMachineInstanceFor(env)
	templateSpec, _, _ := unstructured.NestedMap(newVirtualMachineWithRoCE(env, true, disks, nil, nil, nil).Object, specField, "template", specField)
	ExpectWithOffset(1, unstructured.SetNestedMap(vmi.Object, templateSpec, specField)).To(Succeed())
	return vmi
}

var _ = Describe("VMEnvironment stored disk signature", func() {
	env := vmTestEnvironment()

	It("reads the disks an instance that outlived its record carries", func() {
		disks := []vmDataDiskAttachment{
			{
				Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
				VolumeMode: corev1.PersistentVolumeBlock, MountPath: vmTestDataDiskPath, Owned: true, ReadOnly: true,
			},
			{
				Name: vmTestSharedClaim, PVCName: vmTestSharedClaim,
				VolumeMode: corev1.PersistentVolumeFilesystem,
			},
		}
		vmi := instanceCarryingDisks(env, disks)

		// Every field the template carries comes back; the mount path is not one of
		// them, since cloud-init is what puts a disk at a path.
		asRun := append([]vmDataDiskAttachment(nil), disks...)
		for i := range asRun {
			asRun[i].MountPath = ""
		}
		instance := vmInstanceDataDiskSignature(vmi)
		Expect(instance).NotTo(BeEmpty())
		Expect(instance).To(Equal(vmDataDiskSignature(asRun)))
		Expect(vmInstanceDataDiskSignature(nil)).To(BeEmpty())
	})

	It("ranks the disks an instance carries above the render's own record", func() {
		// The pass that recreates a lost record renders the spec's disks, which no
		// guest has run, and records them; the instance's set is what the guest is
		// on, so that is the record the comparison must read
		// (::vmInstanceDataDiskSignatureAnnotation).
		ran := []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, MountPath: vmTestDataDiskPath, Owned: true,
		}}
		instance := vmInstanceDataDiskSignature(instanceCarryingDisks(env, ran))

		wanted := append([]vmDataDiskAttachment(nil), ran...)
		wanted[0].PVCName = vmTestSharedClaim
		vm := newVirtualMachineWithRoCE(env, false, wanted, nil, nil, nil)
		annotations := vm.GetAnnotations()
		annotations[vmInstanceDataDiskSignatureAnnotation] = instance
		vm.SetAnnotations(annotations)

		stored, mountPathRecorded := vmStoredDataDiskSignature(vm)
		Expect(stored).To(Equal(instance))
		Expect(stored).NotTo(Equal(vmDataDiskSignature(wanted)),
			"the render's own record of the spec's disks is not what the guest runs")
		Expect(mountPathRecorded).To(BeFalse())

		// The edit is visible against the spec, and a spec that matches the
		// instance's disks is not one. Only the mount path is out of reach here:
		// the instance, like the template, never carries it.
		Expect(vmDataDiskSignatureMatches(stored, mountPathRecorded, wanted)).To(BeFalse())
		Expect(vmDataDiskSignatureMatches(stored, mountPathRecorded, ran)).To(BeTrue())
	})

	It("reads an empty record of an instance's disks as a record", func() {
		// An instance that ran no data disks records an empty set. The record is
		// the annotation's presence rather than its value, so the render's own
		// signature is not read back in its place and the set is not read as none
		// (::vmInstanceRecorded).
		disks := []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, Owned: true,
		}}
		vm := newVirtualMachineWithRoCE(env, true, disks, nil, nil, nil)
		Expect(vmInstanceRecorded(vm)).To(BeFalse(),
			"the render's own record is not the instance's")

		annotations := vm.GetAnnotations()
		annotations[vmInstanceDataDiskSignatureAnnotation] = ""
		vm.SetAnnotations(annotations)

		Expect(vmInstanceDataDiskSignature(instanceCarryingDisks(env, nil))).To(BeEmpty())
		Expect(vmInstanceRecorded(vm)).To(BeTrue())
		Expect(vmDataDiskSignature(disks)).NotTo(BeEmpty(),
			"which is the record an empty one must not fall through to")

		stored, mountPathRecorded := vmStoredDataDiskSignature(vm)
		Expect(stored).To(BeEmpty())
		Expect(mountPathRecorded).To(BeFalse())
		Expect(vmDataDiskSignatureMatches(stored, mountPathRecorded, disks)).To(BeFalse())
	})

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
		vm := newVirtualMachineWithRoCE(env, true, disks, nil, nil, nil)
		stored, mountPathRecorded := vmStoredDataDiskSignature(vm)
		Expect(stored).To(Equal(vmDataDiskSignature(disks)))
		Expect(mountPathRecorded).To(BeTrue())
	})

	It("rebuilds a record a VM predating the annotation never wrote", func() {
		// The template carries every field but the mount path, so a record read
		// back from it must be written in the same shape -- with that one field
		// empty -- or the comparison against the spec would see a format
		// difference as a disk edit (::vmDataDiskSignatureMatches).
		disks := []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, MountPath: vmTestDataDiskPath, Owned: true,
		}}
		vm := newVirtualMachineWithRoCE(env, true, disks, nil, nil, nil)
		annotations := vm.GetAnnotations()
		delete(annotations, vmDataDiskSignatureAnnotation)
		vm.SetAnnotations(annotations)

		stored, mountPathRecorded := vmStoredDataDiskSignature(vm)
		Expect(mountPathRecorded).To(BeFalse())

		templateOnly := disks[0]
		templateOnly.MountPath = ""
		Expect(stored).To(Equal(vmDataDiskSignature([]vmDataDiskAttachment{templateOnly})))

		// An unchanged disk is not an edit, and one the template does record still is.
		Expect(vmDataDiskSignatureMatches(stored, mountPathRecorded, disks)).To(BeTrue())
		edited := disks[0]
		edited.PVCName = vmTestSharedClaim
		Expect(vmDataDiskSignatureMatches(stored, mountPathRecorded, []vmDataDiskAttachment{edited})).To(BeFalse())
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
		stored, mountPathRecorded := vmStoredDataDiskSignature(nil)
		Expect(stored).To(BeEmpty())
		Expect(mountPathRecorded).To(BeFalse())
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

	It("deletes a listed disk whose claim recorded a deletable fate", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			{Name: vmTestDataDiskName, Type: aiv1alpha1.VMDataDiskBlock,
				Size: vmTestQuantity(vmTestDataDiskSize), Retain: true},
		}
		// The spec now says retained, but the disk was created deletable and
		// retain cannot change afterwards (spec.dataDisks[].retain). Finalization
		// must follow the record, not a spec value the gate would have refused:
		// the deletion can arrive before that gate runs.
		claim := vmOwnedDataDiskClaim(env, vmTestDataDiskName, false)
		Expect(claim.Annotations).To(HaveKeyWithValue(vmRetainAnnotation, "false"))
		r, c, _ := newLifecycleReconciler(claim)

		Expect(r.deleteVMDataDisks(ctx, env)).To(Succeed())

		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(claim),
			&corev1.PersistentVolumeClaim{}))).To(BeTrue())
	})

	It("collects the claim of a disk removed from the spec unless it was retained", func() {
		env := vmTestEnvironment()
		keep := vmOwnedDataDiskClaim(env, vmTestKeptDiskName, true)
		keep.Annotations[vmRetainAnnotation] = vmTestRetainedValue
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

	It("defers a removed disk's claim while a VMI is still shutting down", func() {
		env := vmTestEnvironment()
		drop := vmOwnedDataDiskClaim(env, vmTestDroppedDiskName, false)
		r, c, _ := newLifecycleReconciler(drop)

		// spec.running=false asks for a stop, but the VMI outlives the edit: the
		// guest still holds its claim, so the delete waits for the VMI to go
		// rather than racing the volume's protection finalizer.
		Expect(r.collectVMOrphans(ctx, env, true)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(drop), &corev1.PersistentVolumeClaim{})).To(Succeed())

		// The stop is not blocked, and once the VMI is gone the claim goes.
		Expect(r.collectVMOrphans(ctx, env, false)).To(Succeed())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(drop), &corev1.PersistentVolumeClaim{}))).To(BeTrue())
	})

	// vmExternalSwitchSpec names the platform's own former claim as an external
	// volume, which hands it to the user.
	vmExternalSwitchSpec := func(env *aiv1alpha1.VMEnvironment) []aiv1alpha1.VMDataDisk {
		return []aiv1alpha1.VMDataDisk{{
			Name: vmTestDataDiskName, Type: aiv1alpha1.VMDataDiskShared,
			PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
		}}
	}

	It("detaches a claim the spec switched from owned to external on deletion", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = vmExternalSwitchSpec(env)
		claim := vmOwnedDataDiskClaim(env, vmTestDataDiskName, false)
		r, c, _ := newLifecycleReconciler(claim)

		Expect(r.deleteVMDataDisks(ctx, env)).To(Succeed())

		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), stored)).To(Succeed())
		Expect(stored.OwnerReferences).To(BeEmpty())
	})

	It("detaches a claim the spec switched from owned to external", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = vmExternalSwitchSpec(env)
		claim := vmOwnedDataDiskClaim(env, vmTestDataDiskName, false)
		r, c, _ := newLifecycleReconciler(claim)

		Expect(r.collectVMDataDiskOrphans(ctx, env)).To(Succeed())

		stored := &corev1.PersistentVolumeClaim{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), stored)).To(Succeed())
		Expect(stored.OwnerReferences).To(BeEmpty())
	})
})

var _ = Describe("VMEnvironment data disk watch", func() {
	It("maps a data disk's claim to its environment and ignores other claims", func() {
		env := vmTestEnvironment()
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name:      vmDataDiskPVCName(env, vmTestDataDiskName),
			Namespace: env.Namespace,
			Labels:    vmLabels(env.Name),
		}}
		claim.Labels[vmDiskRoleLabelKey] = vmDataDiskRoleValue

		requests := vmEnqueueForDataDiskClaim(context.Background(), claim)
		Expect(requests).To(HaveLen(1))
		Expect(requests[0].NamespacedName).To(Equal(types.NamespacedName{Namespace: env.Namespace, Name: env.Name}))

		// A claim without the data-disk role is not this watch's; the system
		// disk's claim is watched through its DataVolume.
		other := claim.DeepCopy()
		delete(other.Labels, vmDiskRoleLabelKey)
		Expect(vmEnqueueForDataDiskClaim(context.Background(), other)).To(BeEmpty())
	})
})
