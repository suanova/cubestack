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
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	// diskPhasePending and diskPhaseResizing are the data disk states beyond the
	// import vocabulary. Resizing is distinguishable from Pending because the
	// volume is usable: only its capacity has not caught up yet.
	diskPhasePending  = "Pending"
	diskPhaseResizing = "Resizing"

	// reasonShrinkNotSupported refuses a smaller size; the volume only grows.
	reasonShrinkNotSupported = "ShrinkNotSupported"
	// reasonRetainFixed refuses a spec whose retention differs from the one
	// recorded on the claim when it was created.
	reasonRetainFixed = "RetainFixedAtCreation"
	// reasonStopRequiredForResize and reasonStopRequiredForDiskChange are the
	// P2 rule that disk changes take effect only while the environment is
	// stopped (design §7.2 / §7.3).
	reasonStopRequiredForResize     = "StopRequiredForResize"
	reasonStopRequiredForDiskChange = "StopRequiredForDiskChange"
	reasonDiskNotBound              = "DiskNotBound"
	reasonSharedFilesystem          = "SharedFilesystem"
	reasonDiskNotShared             = "DiskNotShared"
	reasonPassthroughDevices        = "PassthroughDevices"
	reasonCPUModelUnpinned          = "CpuModelUnpinned"
	// reasonReadOnlyFilesystem refuses a combination KubeVirt cannot render:
	// virtiofs has no read-only setting.
	reasonReadOnlyFilesystem = "ReadOnlyFilesystemNotSupported"

	// vmDiskKindBlock and vmDiskKindFilesystem are the two ways a claim reaches
	// the guest, as they appear in a data disk's signature.
	vmDiskKindBlock      = "block"
	vmDiskKindFilesystem = "filesystem"

	// persistentVolumeClaimKind is the kind a claim conflict or probe reports.
	persistentVolumeClaimKind = "PersistentVolumeClaim"
)

// vmDataDiskAttachment is one spec.dataDisks entry resolved against its claim.
// The claim's volume mode, not the disk's type, decides how the guest sees it.
type vmDataDiskAttachment struct {
	Name string
	// PVCName is the attached claim: the spec's own for an external disk, the
	// derived name for one the platform creates.
	PVCName string
	// VolumeMode is the claim's volume mode. A claim that does not exist yet
	// reports the mode it will be created with.
	VolumeMode corev1.PersistentVolumeMode
	ReadOnly   bool
	MountPath  string
	// Size is the capacity of a platform-owned disk; nil for an external claim.
	Size *resource.Quantity
	// Owned is true when the platform creates, grows and deletes the claim.
	Owned  bool
	Retain bool
	// Retained and RetainKnown are the retention decision recorded on the
	// claim when the platform created it. A claim that predates the record has
	// RetainKnown false.
	Retained    bool
	RetainKnown bool
	Exists      bool
	Bound       bool
	// ClaimUID is the identity of the claim the attachment was resolved from.
	// Adoption compares it against a fresh read, so a claim replaced since this
	// pass resolved it is never given a reference built on the old one's record.
	ClaimUID types.UID
	// Requested and Capacity are the claim's requested and provisioned storage.
	Requested   *resource.Quantity
	Capacity    *resource.Quantity
	AccessModes []corev1.PersistentVolumeAccessMode
}

// vmDataDiskPVCName is the claim a platform-owned data disk is created under.
// The disk name may take 32 characters and the environment's own 63 (design
// §A.1), so the pair is bounded the way every derived name is
// (::derivedName): shortened with a digest of the environment name when the
// two do not fit as one label, so two environments sharing a prefix still get
// distinct claims. A pass resolves each owned disk's existing claim once, and
// an existing claim under the legacy pre-bound name is kept
// (::lookupDerivedName); the resolution rides on the in-memory annotation so
// every caller of this function — render, conflict probes, orphan sweep, the
// retention fallback — names the same claim.
func vmDataDiskPVCName(env *aiv1alpha1.VMEnvironment, disk string) string {
	if env != nil && env.Annotations != nil {
		if raw := env.Annotations[vmResolvedDataDiskClaimsAnnotation]; raw != "" {
			var names map[string]string
			if json.Unmarshal([]byte(raw), &names) == nil {
				if name := names[disk]; name != "" {
					return name
				}
			}
		}
	}
	return derivedName(env.Name, vmDataDiskInfix+disk)
}

// vmStorageState aggregates the system disk and the data disks into the
// StorageReady condition and the phase derivation's input.
type vmStorageState struct {
	phase   string
	message string
	// ready is false when a disk is unusable or still being prepared.
	ready bool
	// resizing is true when a disk is usable but its capacity has not caught up
	// with the spec yet; the pass has to come back and check.
	resizing bool
}

// vmDataDiskAttachments resolves the spec's data disks against the claims they
// name. It reads through the API server: a claim the spec references may have
// been created just before this pass, and the cache would not know it.
func (r *VMEnvironmentReconciler) vmDataDiskAttachments(ctx context.Context, env *aiv1alpha1.VMEnvironment) ([]vmDataDiskAttachment, error) {
	disks := make([]vmDataDiskAttachment, 0, len(env.Spec.DataDisks))
	for _, spec := range env.Spec.DataDisks {
		disk := vmDataDiskAttachment{
			Name:      spec.Name,
			ReadOnly:  spec.ReadOnly,
			MountPath: spec.MountPath,
			Retain:    spec.Retain,
			Owned:     spec.Type == aiv1alpha1.VMDataDiskBlock && spec.Size != nil,
		}
		if disk.Owned {
			disk.Size = spec.Size
			disk.PVCName = vmDataDiskPVCName(env, spec.Name)
			disk.VolumeMode = corev1.PersistentVolumeBlock
		} else {
			disk.PVCName = spec.PVCName
			// A claim the platform does not create is the usual Filesystem
			// volume; the claim's own mode replaces this guess when it exists.
			disk.VolumeMode = corev1.PersistentVolumeFilesystem
		}
		claim, err := r.currentVMClaim(ctx, env.Namespace, disk.PVCName)
		if err != nil {
			return nil, err
		}
		if claim != nil {
			applyVMClaim(&disk, claim)
		}
		disks = append(disks, disk)
	}
	return disks, nil
}

// applyVMClaim fills the attachment from the stored claim: its real volume mode
// (a Filesystem claim is attached as virtiofs), binding, access modes (the
// render's live-migration input), the retention decision recorded at creation,
// and the sizes.
func applyVMClaim(disk *vmDataDiskAttachment, claim *corev1.PersistentVolumeClaim) {
	disk.Exists = true
	disk.ClaimUID = claim.UID
	if claim.Spec.VolumeMode != nil {
		disk.VolumeMode = *claim.Spec.VolumeMode
	}
	disk.Bound = claim.Status.Phase == corev1.ClaimBound
	disk.AccessModes = claim.Spec.AccessModes
	if raw, ok := claim.Annotations[vmRetainAnnotation]; ok {
		if retained, parseErr := strconv.ParseBool(raw); parseErr == nil {
			disk.Retained, disk.RetainKnown = retained, true
		}
	}
	if size, ok := claim.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
		requested := size
		disk.Requested = &requested
	}
	if size, ok := claim.Status.Capacity[corev1.ResourceStorage]; ok {
		capacity := size
		disk.Capacity = &capacity
	}
}

// currentVMClaim reads one claim, nil when it does not exist. The read goes
// through the API server: the cached client can serve the pre-write object on
// a read right after this controller's own write (::api-reader-fresh-read-after-write).
func (r *VMEnvironmentReconciler) currentVMClaim(ctx context.Context, namespace, name string) (*corev1.PersistentVolumeClaim, error) {
	var reader client.Reader = r.Client
	if r.APIReader != nil {
		reader = r.APIReader
	}
	claim := &corev1.PersistentVolumeClaim{}
	err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, claim)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	}
	return claim, nil
}

// newVMDataDiskClaim renders the claim a platform-owned data disk runs on. It
// is ReadWriteMany Block like the system disk, so a disk does not pin the guest
// to one node.
func newVMDataDiskClaim(env *aiv1alpha1.VMEnvironment, disk vmDataDiskAttachment, storageClass string) *corev1.PersistentVolumeClaim {
	labels := vmLabels(env.Name)
	labels[vmDiskRoleLabelKey] = vmDataDiskRoleValue
	mode := corev1.PersistentVolumeBlock
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        disk.PVCName,
			Namespace:   env.Namespace,
			Labels:      labels,
			Annotations: map[string]string{vmRetainAnnotation: fmt.Sprintf("%t", disk.Retain)},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			VolumeMode:       &mode,
			StorageClassName: &storageClass,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: *disk.Size},
			},
		},
	}
}

// reconcileDataDisks creates the claims the spec asks for, grows them while the
// environment is stopped, and reports every disk on status.dataDisks. It
// returns the aggregated storage state and the resolved disks, which the
// renderer and cloud-init need. guestRunning defers a growth that would touch a
// claim the guest still has open.
func (r *VMEnvironmentReconciler) reconcileDataDisks(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	disks []vmDataDiskAttachment, cfg VMEnvironmentControllerConfig, guestRunning bool,
) (vmStorageState, []vmDataDiskAttachment, error) {
	state := vmStorageState{phase: diskPhaseReady, ready: true}
	statuses := make([]aiv1alpha1.VMDiskStatus, 0, len(disks))
	// A disk that was ready once keeps saying so: the fact outlives the pass
	// that reports it, and a claim that disappears later is data loss.
	priorStatus := map[string]aiv1alpha1.VMDiskStatus{}
	for _, prior := range env.Status.DataDisks {
		priorStatus[prior.Name] = prior
	}
	for i := range disks {
		disk := &disks[i]
		if !disk.Exists && disk.Owned {
			claim, err := r.createVMDataDisk(ctx, env, *disk, cfg.DiskStorageClass)
			if err != nil {
				phase := diskPhaseFailed
				if errors.Is(err, errVMDataDiskRace) {
					phase = diskPhasePending
				}
				return vmStorageState{phase: phase, message: err.Error()}, disks, err
			}
			// The claim exists now, unbound: the guest is rendered and the pod's
			// scheduling binds it (WaitForFirstConsumer). The attachment is filled
			// from the stored claim, so every field the render and the ownership
			// decision read is the claim's own.
			applyVMClaim(disk, claim)
		}
		if disk.Exists && disk.Owned {
			if err := r.ownVMDataDisk(ctx, env, disk); err != nil {
				phase := diskPhaseFailed
				if errors.Is(err, errVMDataDiskRace) {
					phase = diskPhasePending
				}
				return vmStorageState{phase: phase, message: err.Error()}, disks, err
			}
		}

		diskState := aiv1alpha1.VMDiskStatus{
			Name:    disk.Name,
			PVCName: disk.PVCName,
			Phase:   diskPhaseReady,
		}
		switch {
		case !disk.Exists:
			diskState.Phase = diskPhasePending
			diskState.Message = fmt.Sprintf("PersistentVolumeClaim %s/%s does not exist", env.Namespace, disk.PVCName)
			state = worseVMStorageState(state, vmStorageState{phase: diskPhasePending, message: diskState.Message})
		case !disk.Bound:
			diskState.Phase = diskPhasePending
			diskState.Message = fmt.Sprintf("Waiting for PersistentVolumeClaim %s/%s to bind", env.Namespace, disk.PVCName)
			state = worseVMStorageState(state, vmStorageState{phase: diskPhasePending, message: diskState.Message})
		default:
			resized, err := r.growVMDataDisk(ctx, env, disk, guestRunning)
			if errors.Is(err, errVMDataDiskRace) {
				return vmStorageState{phase: diskPhasePending, message: err.Error()}, disks, err
			}
			if err != nil {
				diskState.Phase = diskPhaseFailed
				diskState.Message = err.Error()
				state = worseVMStorageState(state, vmStorageState{phase: diskPhaseFailed, message: err.Error()})
				break
			}
			if resized {
				diskState.Phase = diskPhaseResizing
				diskState.Message = fmt.Sprintf("Growing %s to %s", disk.PVCName, disk.Size.String())
				state = worseVMStorageState(state, vmStorageState{phase: diskPhaseResizing, message: diskState.Message, ready: true, resizing: true})
			}
		}
		prior := priorStatus[disk.Name]
		diskState.Provisioned = prior.Provisioned || prior.Phase == diskPhaseReady || diskState.Phase == diskPhaseReady
		statuses = append(statuses, diskState)
	}
	desired.Status.DataDisks = statuses
	if len(disks) == 0 {
		desired.Status.DataDisks = nil
	}
	return state, disks, nil
}

// errVMDataDiskRace reports that the stored claim is not the one this pass
// resolved: it appeared between the read and the Create, or it was replaced
// between the resolution and the adoption. The spec gate that already ran never
// checked that object — its volume mode, access modes and retention record were
// never resolved — so this pass adopts nothing from it and makes no ownership
// decision. The caller retries, and the next pass resolves the stored claim and
// runs the gate over it.
var errVMDataDiskRace = errors.New("a data disk claim changed while the pass was resolving it")

// createVMDataDisk creates one owned claim. A retained disk carries no owner
// reference, which is what keeps it out of the environment's garbage
// collection; a same-name rebuild then adopts it by name and label.
func (r *VMEnvironmentReconciler) createVMDataDisk(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	disk vmDataDiskAttachment, storageClass string,
) (*corev1.PersistentVolumeClaim, error) {
	claim := newVMDataDiskClaim(env, disk, storageClass)
	if !disk.Retain {
		if err := controllerutil.SetControllerReference(env, claim, r.Scheme); err != nil {
			return nil, err
		}
	}
	if err := r.Create(ctx, claim); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("%w: PersistentVolumeClaim %s/%s", errVMDataDiskRace, env.Namespace, disk.PVCName)
		}
		return nil, err
	}
	return claim, nil
}

// ownVMDataDisk keeps a platform-owned claim in step with the spec: the
// controller reference that decides whether the claim is deleted with the
// environment. The retention annotation is the decision recorded when the claim
// was created and is never rewritten here: a disk removed and re-added with the
// other value would otherwise turn a retained disk deletable, or the reverse.
// The spec gate refuses a spec that disagrees with the record
// (spec.dataDisks[].retain). An ownerless claim whose record says it is not
// retained — one adopted by a same-name rebuild — gains this environment's
// reference if it was originally created as deletable, so a later deletion still
// deletes it. Only a claim carrying both provenance labels is re-used: a claim
// another object controls, or one this platform did not create, is never touched.
// The claim must also be the object the pass resolved, and the reference is
// written under an optimistic lock, so a replacement is never given a reference
// built on its predecessor's record.
func (r *VMEnvironmentReconciler) ownVMDataDisk(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	disk *vmDataDiskAttachment,
) error {
	claim, err := r.currentVMClaim(ctx, env.Namespace, disk.PVCName)
	if err != nil || claim == nil {
		return err
	}
	// The claim the pass resolved is the one the spec gate checked. A different
	// UID means it was deleted and recreated since, so the retention record this
	// attachment carries belongs to a claim that no longer exists: returning a
	// race makes the caller retry, and the retry resolves and checks the
	// replacement before touching it.
	if claim.UID != disk.ClaimUID {
		return fmt.Errorf("%w: PersistentVolumeClaim %s/%s was replaced", errVMDataDiskRace,
			claim.Namespace, claim.Name)
	}
	retain := disk.Retain
	if disk.RetainKnown {
		retain = disk.Retained
	}
	owner := metav1.GetControllerOf(claim)
	switch {
	case owner != nil && owner.UID != env.UID:
		return fmt.Errorf("PersistentVolumeClaim %s/%s is controlled by %s %q, not by this environment",
			claim.Namespace, claim.Name, owner.Kind, owner.Name)
	case owner == nil:
		// Only a claim this platform created is re-used: a claim that does not
		// carry both provenance labels is someone else's, whether it was retained
		// or is about to be adopted. A claim without a role label could be another
		// disk, so it must never be mounted as this data disk.
		if claim.Labels[vmEnvironmentLabelKey] != env.Name || claim.Labels[vmDiskRoleLabelKey] != vmDataDiskRoleValue {
			return &vmNameConflictError{conflict: vmNameConflict{
				kind: persistentVolumeClaimKind, name: claim.Name,
				message: fmt.Sprintf("PersistentVolumeClaim %s/%s already exists and is not controlled by this environment",
					claim.Namespace, claim.Name),
			}}
		}
		if !retain {
			patch := client.MergeFromWithOptions(claim.DeepCopy(), client.MergeFromWithOptimisticLock{})
			if err := controllerutil.SetControllerReference(env, claim, r.Scheme); err != nil {
				return err
			}
			return r.Patch(ctx, claim, patch)
		}
	}
	return nil
}

// growVMDataDisk grows an owned claim to the spec's size and reports whether
// the volume has not caught up yet. Shrinking was refused by the spec gate, and
// a change is only applied while stopped, so there is nothing else to check —
// but a guest that is still shutting down keeps its claim open, and the growth
// waits for the pass after it is gone.
func (r *VMEnvironmentReconciler) growVMDataDisk(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	disk *vmDataDiskAttachment, guestRunning bool,
) (bool, error) {
	if !disk.Owned || disk.Size == nil || disk.Requested == nil {
		return false, nil
	}
	if disk.Size.Cmp(*disk.Requested) <= 0 {
		return disk.Capacity != nil && disk.Capacity.Cmp(*disk.Size) < 0, nil
	}
	if guestRunning {
		return false, nil
	}
	claim, err := r.currentVMClaim(ctx, env.Namespace, disk.PVCName)
	if err != nil {
		return false, err
	}
	if claim == nil {
		return false, nil
	}
	if claim.UID != disk.ClaimUID {
		return false, fmt.Errorf("%w: PersistentVolumeClaim %s/%s was replaced", errVMDataDiskRace,
			claim.Namespace, claim.Name)
	}
	current, ok := claim.Spec.Resources.Requests[corev1.ResourceStorage]
	if !ok || current.Cmp(*disk.Requested) != 0 {
		return false, fmt.Errorf("%w: PersistentVolumeClaim %s/%s request changed", errVMDataDiskRace,
			claim.Namespace, claim.Name)
	}
	patch := client.MergeFromWithOptions(claim.DeepCopy(), client.MergeFromWithOptimisticLock{})
	claim.Spec.Resources.Requests[corev1.ResourceStorage] = *disk.Size
	if err := r.Patch(ctx, claim, patch); err != nil {
		if apierrors.IsConflict(err) {
			return false, fmt.Errorf("%w: PersistentVolumeClaim %s/%s changed during resize", errVMDataDiskRace,
				claim.Namespace, claim.Name)
		}
		return false, err
	}
	requested := *disk.Size
	disk.Requested = &requested
	return true, nil
}

// worseVMStorageState keeps the most serious state: a failure outranks waiting,
// waiting outranks resizing, and resizing outranks ready. Readiness is compared
// before the phase, because Resizing is usable (ready) while a system disk that
// is still importing is not: taking the Resizing state would erase the import
// and StorageReady would call the environment's disks ready.
func worseVMStorageState(current, next vmStorageState) vmStorageState {
	if next.ready != current.ready {
		if next.ready {
			return current
		}
		return next
	}
	rank := func(state vmStorageState) int {
		switch state.phase {
		case diskPhaseFailed:
			return 3
		case diskPhasePending:
			return 2
		case diskPhaseResizing:
			return 1
		}
		return 0
	}
	if rank(next) > rank(current) {
		return next
	}
	return current
}

// vmHasPassthroughDevices reports whether the guest carries a device that
// cannot be live-migrated: a MetaX GPU host device or a RoCE SR-IOV VF
// (design §8.5). Both are attached to the virt-launcher pod and pinned to the
// node, so a migration cannot move them.
func vmHasPassthroughDevices(env *aiv1alpha1.VMEnvironment, roce *vmRoCEAttachment) bool {
	return vmGPUActive(env) || roce != nil
}

// vmInstanceHasPassthroughDevices reports whether the running instance carries
// a device that cannot be live-migrated: a host device (GPU) or an SR-IOV
// interface (RoCE VF). Removing it from the spec changes the template only, so
// the running guest keeps the device until it restarts.
func vmInstanceHasPassthroughDevices(vmi *unstructured.Unstructured) bool {
	if vmi == nil {
		return false
	}
	hostDevices, _, _ := unstructured.NestedSlice(vmi.Object,
		specField, "domain", "devices", "hostDevices")
	if len(hostDevices) > 0 {
		return true
	}
	interfaces, _, _ := unstructured.NestedSlice(vmi.Object,
		specField, "domain", "devices", "interfaces")
	for _, raw := range interfaces {
		iface, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if _, ok := iface["sriov"]; ok {
			return true
		}
	}
	return false
}

// vmLiveMigratable reports whether the guest can be live-migrated. The four
// checks are the design §8.5 preconditions: no passthrough device, a compatible
// host-model CPU, a system disk that is a ReadWriteMany Block volume, and data
// disks that are neither virtiofs nor unshared Block claims. Each failure names
// its reason so the LiveMigratable condition and a rejected request say what is
// missing.
func vmLiveMigratable(systemDiskShared bool, disks []vmDataDiskAttachment, passthrough, cpuCompatible bool) (bool, string, string) {
	if passthrough {
		return false, reasonPassthroughDevices,
			"The guest has a passthrough device (GPU or RoCE VF), which cannot be live-migrated"
	}
	if !cpuCompatible {
		return false, reasonCPUModelUnpinned,
			"Target nodes have different host-model CPU models, so the guest cannot be live-migrated without a pinned CPU model"
	}
	if !systemDiskShared {
		return false, reasonDiskNotShared,
			"The system disk is not a ReadWriteMany Block claim and cannot be live-migrated"
	}
	for _, disk := range disks {
		if disk.VolumeMode == corev1.PersistentVolumeFilesystem {
			return false, reasonSharedFilesystem,
				fmt.Sprintf("Data disk %s is a shared filesystem, which cannot be live-migrated", disk.Name)
		}
	}
	for _, disk := range disks {
		if !disk.Exists {
			continue
		}
		shared := false
		for _, mode := range disk.AccessModes {
			if mode == corev1.ReadWriteMany {
				shared = true
			}
		}
		if !shared {
			return false, reasonDiskNotShared,
				fmt.Sprintf("Data disk %s is not ReadWriteMany and cannot be live-migrated", disk.Name)
		}
	}
	return true, "LiveMigratable", "The guest can be live-migrated"
}

// missingExternalVMDataDisk is the first claim the spec references by name that
// does not exist yet, "" when every one is present. An owned claim is created
// in the same pass, so it is never missing by the time the caller asks. Until a
// referenced claim exists, its volume mode is a guess: rendering with it would
// store a device shape the claim may contradict when it appears.
func missingExternalVMDataDisk(disks []vmDataDiskAttachment) string {
	for _, disk := range disks {
		if !disk.Owned && !disk.Exists {
			return disk.PVCName
		}
	}
	return ""
}

// vmDataDiskSignature is the part of a data disk that shapes the guest: its
// name, how it is presented, the claim it mounts, the path it mounts at and
// whether it is read-only. It is what a running guest's disk set is compared
// against. The VM template does not carry a mount path — cloud-init does — so
// the render also records the signature on the VM (::vmDataDiskSignatureAnnotation).
func vmDataDiskSignature(disks []vmDataDiskAttachment) string {
	parts := make([]string, 0, len(disks))
	for _, disk := range disks {
		kind := vmDiskKindBlock
		if disk.VolumeMode == corev1.PersistentVolumeFilesystem {
			kind = vmDiskKindFilesystem
		}
		// Only the virtio-blk device can be attached read-only; a read-only
		// Filesystem claim is refused by the spec gate.
		readOnly := ""
		if disk.ReadOnly && kind == vmDiskKindBlock {
			readOnly = "ro"
		}
		parts = append(parts, strings.Join([]string{disk.Name, kind, disk.PVCName, disk.MountPath, readOnly}, "|"))
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

// vmStoredRunning reports whether the stored VM asks for a running guest. It is
// what the disk signature is compared against: a VM written with running=false
// has no guest to change, whatever the spec says by the time the change lands.
func vmStoredRunning(vm *unstructured.Unstructured) bool {
	if vm == nil {
		return false
	}
	running, _, _ := unstructured.NestedBool(vm.Object, specField, "running")
	return running
}

// vmStoredDataDiskSignature reads the signature that records the disks the guest
// runs, and reports whether it carries the mount path. The annotation the render
// wrote is the record and holds every field. A record whose predecessor was
// deleted while an instance survived carries the disks that instance is running
// instead (::vmInstanceDataDiskSignatureAnnotation): the render could only write
// the spec's disks, which no guest has run. A VM that predates either annotation
// is read back from its template; that form, like the instance's, cannot carry a
// mount path, so those leave the field empty and a comparison must leave it out
// of the spec side too (::vmDataDiskSignatureMatches).
func vmStoredDataDiskSignature(vm *unstructured.Unstructured) (string, bool) {
	if vm == nil {
		return "", false
	}
	if signature, ok := vm.GetAnnotations()[vmInstanceDataDiskSignatureAnnotation]; ok {
		return signature, false
	}
	if signature, ok := vm.GetAnnotations()[vmDataDiskSignatureAnnotation]; ok {
		return signature, true
	}
	templateSpec, _, _ := unstructured.NestedMap(vm.Object, specField, "template", specField)
	return vmDataDiskSignature(vmTemplateDataDisks(templateSpec)), false
}

// vmInstanceRecorded reports whether the record holds the disks the surviving
// instance carries rather than the ones the pass rendered. An instance that ran
// no data disks at all records an empty set, so it is the annotation's presence
// that tells the two records apart, never its value: read as absence, an empty
// set would let a disk added to such an instance start with no stop by the user
// (::vmInstanceDataDiskSignatureAnnotation, ::vmDiskChangeFindingForGuest,
// ::vmRefusalLifted).
func vmInstanceRecorded(vm *unstructured.Unstructured) bool {
	if vm == nil {
		return false
	}
	_, recorded := vm.GetAnnotations()[vmInstanceDataDiskSignatureAnnotation]
	return recorded
}

// vmInstanceDataDiskSignature is what the instance KubeVirt started carries about
// itself. The disks in the spec it holds are the ones the guest runs, and they
// are read in the shape the template fallback writes: no mount path, which only
// cloud-init has (::vmTemplateDataDisks).
func vmInstanceDataDiskSignature(vmi *unstructured.Unstructured) string {
	if vmi == nil {
		return ""
	}
	vmiSpec, _, _ := unstructured.NestedMap(vmi.Object, specField)
	return vmDataDiskSignature(vmTemplateDataDisks(vmiSpec))
}

// vmTemplateDataDisks reads the data disks back from a KubeVirt pod template
// spec: the VirtualMachine's spec.template.spec, or the instance's own spec, which
// carries the same shape one level up. A template holds the device, the claim it
// mounts and how it is presented; the mount path reaches the guest through
// cloud-init, so the disks read back carry none.
func vmTemplateDataDisks(templateSpec map[string]any) []vmDataDiskAttachment {
	disks, _, _ := unstructured.NestedSlice(templateSpec, "domain", "devices", "disks")
	filesystems, _, _ := unstructured.NestedSlice(templateSpec, "domain", "devices", "filesystems")
	volumes, _, _ := unstructured.NestedSlice(templateSpec, "volumes")

	claims := map[string]string{}
	for _, raw := range volumes {
		volume, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name, _ := volume[nameField].(string)
		pvc, ok := volume["persistentVolumeClaim"].(map[string]any)
		if !ok {
			continue
		}
		claimName, _ := pvc[claimNameField].(string)
		claims[name] = claimName
	}
	kinds := map[string]string{}
	readOnly := map[string]bool{}
	for _, raw := range disks {
		disk, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name, _ := disk[nameField].(string)
		if name == vmRootDiskDeviceName || name == vmCloudInitDeviceName {
			continue
		}
		kinds[name] = vmDiskKindBlock
		// KubeVirt's DiskTarget carries the flag, nested under the device type;
		// a top-level field would be pruned by the API server.
		target, _ := disk[diskField].(map[string]any)
		readOnly[name], _ = target["readonly"].(bool)
	}
	for _, raw := range filesystems {
		filesystem, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name, _ := filesystem[nameField].(string)
		kinds[name] = vmDiskKindFilesystem
	}

	attachments := make([]vmDataDiskAttachment, 0, len(kinds))
	for name, kind := range kinds {
		mode := corev1.PersistentVolumeBlock
		if kind == vmDiskKindFilesystem {
			mode = corev1.PersistentVolumeFilesystem
		}
		attachments = append(attachments, vmDataDiskAttachment{
			Name: name, PVCName: claims[name], VolumeMode: mode, ReadOnly: readOnly[name],
		})
	}
	return attachments
}

// vmDataDiskSignatureMatches reports whether the spec's disks are the set the
// recorded signature describes. A record rebuilt from a template has no mount
// path, so the spec's is left out of that comparison: a field the record cannot
// reproduce must not make an unchanged disk look edited. Every field the record
// does carry is still compared, so a real change is still a change.
func vmDataDiskSignatureMatches(stored string, mountPathRecorded bool, disks []vmDataDiskAttachment) bool {
	if mountPathRecorded {
		return stored == vmDataDiskSignature(disks)
	}
	known := make([]vmDataDiskAttachment, len(disks))
	copy(known, disks)
	for i := range known {
		known[i].MountPath = ""
	}
	return stored == vmDataDiskSignature(known)
}

// vmDisksWithStoredModes fills in the volume mode of a disk whose referenced
// claim does not exist yet. Nothing has resolved that mode, so the provisional
// guess is not a change the user made; the recorded set holds the mode the disk
// was attached with, which is what the comparison must use
// (::vmDiskChangeFindingForGuest).
func vmDisksWithStoredModes(recorded string, disks []vmDataDiskAttachment) []vmDataDiskAttachment {
	known := make([]vmDataDiskAttachment, len(disks))
	copy(known, disks)
	for i := range known {
		disk := &known[i]
		if disk.Owned || disk.Exists {
			continue
		}
		if mode, ok := vmStoredDataDiskMode(recorded, disk.Name, disk.PVCName); ok {
			disk.VolumeMode = mode
		}
	}
	return known
}
