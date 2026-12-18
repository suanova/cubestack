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
	"fmt"
	"maps"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	ipamv1alpha1 "github.com/suanova/cubestack/api/ipam/v1alpha1"
	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	// vmFinalizer keeps the environment alive until cleanupVM has taken its
	// derived objects down in the design's order. Owner references alone are
	// not enough: the garbage collector deletes the dependents concurrently,
	// which would release the address and the disk while the guest still runs.
	vmFinalizer = "ai.cubestack.io/vmenvironment-finalizer"

	// eventReasonDeleted announces the environment's removal. It is raised
	// while the object still exists — the finalizer removal is what deletes it.
	eventReasonDeleted = "Deleted"

	// reasonDataLost is the Warning recording that the system disk's claim was
	// deleted underneath its DataVolume: the guest's data is gone and the disk
	// is re-cloned from the image.
	reasonDataLost = "DataLost"

	// vmDiskLostMessage is what the disk status says while the lost claim is
	// re-cloned.
	vmDiskLostMessage = "The system disk's claim was deleted; the disk is being re-cloned and the data on it is lost"

	// vmReasonNameConflict is the reason a same-name object controlled by
	// something else is reported under, both on the Accepted condition and in
	// the warning event a cleanup records for a claim it leaves alone.
	vmReasonNameConflict = "NameConflict"
)

// ensureVMFinalizer adds the cleanup finalizer once. It is a merge patch, not
// an Update: a whole-object write would conflict with any change that lands
// between the read and this call, and the finalizer is the only field meant to
// change.
func (r *VMEnvironmentReconciler) ensureVMFinalizer(ctx context.Context, env *aiv1alpha1.VMEnvironment) error {
	if controllerutil.ContainsFinalizer(env, vmFinalizer) {
		return nil
	}
	patch := client.MergeFrom(env.DeepCopy())
	controllerutil.AddFinalizer(env, vmFinalizer)
	return r.Patch(ctx, env, patch)
}

// finalizeVMEnvironment drives deletion: the Terminating status, the ordered
// cleanup, then the finalizer. The status is written on every pass that has
// not finished, so the teardown is visible; once the finalizer is gone the API
// server deletes the object and there is nothing left to write to.
func (r *VMEnvironmentReconciler) finalizeVMEnvironment(ctx context.Context, env *aiv1alpha1.VMEnvironment) (ctrl.Result, error) {
	desired := env.DeepCopy()
	setVMPhase(&desired.Status, aiv1alpha1.VMPhaseTerminating, "Deleting", "The environment is being deleted")
	setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhaseTerminating)

	// Resolve the adopted object names after the Terminating status is prepared
	// so a lookup error still records the deletion and withdraws access; the
	// guest stop itself needs these names and waits for the next retry.
	if err := r.resolveDerivedNames(ctx, env); err != nil {
		_ = r.removeVMAccessRoutes(ctx, env)
		_ = r.writeVMStatus(ctx, env, desired)
		return ctrl.Result{}, err
	}

	done, result, err := r.cleanupVM(ctx, env)
	if err != nil {
		// The status write is the pass's record even on failure, but it must not
		// hide the cleanup error.
		_ = r.writeVMStatus(ctx, env, desired)
		return ctrl.Result{}, err
	}
	if !done {
		if err := r.writeVMStatus(ctx, env, desired); err != nil {
			return ctrl.Result{}, err
		}
		return result, nil
	}

	// The event is recorded before the finalizer goes: once it is removed the
	// object is gone and an event referring to it would point at nothing.
	if r.Recorder != nil {
		r.Recorder.Eventf(env, nil, corev1.EventTypeNormal, eventReasonDeleted, eventReasonDeleted,
			"VMEnvironment %s/%s deleted", env.Namespace, env.Name)
	}
	return ctrl.Result{}, r.releaseVMFinalizer(ctx, env)
}

// writeVMStatus stores the pass's status when it differs from the stored one.
func (r *VMEnvironmentReconciler) writeVMStatus(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment) error {
	if apiequality.Semantic.DeepEqual(env.Status, desired.Status) {
		return nil
	}
	return r.Status().Update(ctx, desired)
}

// releaseVMFinalizer removes the cleanup finalizer from a fresh read: the
// status writes above advance the resourceVersion, so a stale Update would
// conflict and force yet another pass.
func (r *VMEnvironmentReconciler) releaseVMFinalizer(ctx context.Context, env *aiv1alpha1.VMEnvironment) error {
	fresh := &aiv1alpha1.VMEnvironment{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: env.Name}, fresh); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !controllerutil.ContainsFinalizer(fresh, vmFinalizer) {
		return nil
	}
	controllerutil.RemoveFinalizer(fresh, vmFinalizer)
	return r.Update(ctx, fresh)
}

// removeVMAccessRoutes withdraws every published route: the L4 listeners and
// routes, the application HTTPRoute, and the console HTTPRoute (which lives in
// the proxy namespace and therefore has no owner reference to cascade from).
func (r *VMEnvironmentReconciler) removeVMAccessRoutes(ctx context.Context, env *aiv1alpha1.VMEnvironment) error {
	if err := r.removeVML4Routes(ctx, env); err != nil {
		return err
	}
	if err := r.removeVMAppHTTPRoute(ctx, env); err != nil {
		return err
	}
	return r.removeVMConsoleRoute(ctx, env)
}

// cleanupVM takes the environment's objects down in the design's order (§4.5)
// and reports done once none of them is left. Every step that has to wait
// returns a requeue instead of blocking the pass, so the same flow converges
// whether it runs in one pass or ten.
//
// Deletion must use the default background propagation. A foreground delete
// makes the garbage collector queue the owner's dependents — the IPClaim among
// them — while this flow is still stopping the guest; an orphan delete leaves
// the claim behind for good. The ordering below only means anything under the
// background default, and the rule is documented for hand-written kubectl
// (design §10.4, §12.4).
func (r *VMEnvironmentReconciler) cleanupVM(ctx context.Context, env *aiv1alpha1.VMEnvironment) (bool, ctrl.Result, error) {
	cfg := r.Config.defaulted()
	vm, vmi, err := r.readGuest(ctx, env)
	if err != nil {
		return false, ctrl.Result{}, err
	}
	// The disks are resolved once: the stop renders the VM's volumes from them,
	// and they must not change between the stop and the disk policy below.
	disks, err := r.vmDataDiskAttachments(ctx, env)
	if err != nil {
		return false, ctrl.Result{}, err
	}

	// The guest goes first. Stopping through the VM record lets KubeVirt shut
	// it down gracefully; the deletion timestamp is the clock for the kill
	// after the configured grace. A same-name instance that this environment's
	// VM did not start is left alone: deletion bypasses the spec gate, so
	// ownership is verified here too.
	if vmi != nil && vmInstanceOwnedByEnvironment(vmi, vm, env) {
		if err := r.stopVMForDeletion(ctx, env, vm, vmi, cfg, disks); err != nil {
			return false, ctrl.Result{}, err
		}
		return false, ctrl.Result{RequeueAfter: vmStopPollInterval}, nil
	}

	// The access surface next: the route and the ListenerSet are what hold the
	// L4 port, so withdrawing them releases it. The console route lives in the
	// proxy namespace and has no owner reference to cascade from, so it is
	// deleted here too.
	if err := r.removeVMAccessRoutes(ctx, env); err != nil {
		return false, ctrl.Result{}, err
	}

	// The VM record. It is deleted explicitly rather than left to the garbage
	// collector, so the guest cannot be restarted between the stop and the
	// finalizer.
	if vm != nil && vmOwnedBy(vm, env) {
		if err := r.Delete(ctx, vm); err != nil && !apierrors.IsNotFound(err) {
			return false, ctrl.Result{}, err
		}
		return false, ctrl.Result{RequeueAfter: vmStopPollInterval}, nil
	}

	// The launcher pod can hold the root disk as well as the address. It is
	// waited on before the disk policy, so the disk is never deleted while a
	// terminating pod may still be mounting its claim.
	pods, err := r.vmLauncherPodsForEnvironment(ctx, env)
	if err != nil {
		return false, ctrl.Result{}, err
	}
	if len(pods) > 0 {
		return false, ctrl.Result{RequeueAfter: vmStopPollInterval}, nil
	}

	// Disk policy. A retained disk is detached rather than deleted: without an
	// owner reference the garbage collector cannot take it once the finalizer
	// goes, and a same-name rebuild finds it by name and label. A disk another
	// workload controls is never touched.
	disk, err := r.currentSystemDisk(ctx, env)
	if err != nil {
		return false, ctrl.Result{}, err
	}
	if env.Spec.SystemDisk.Retain {
		if disk != nil && vmOwnedBy(disk, env) {
			if err := r.detachVMDisk(ctx, env, disk); err != nil {
				return false, ctrl.Result{}, err
			}
		}
	} else {
		if disk != nil && vmOwnedBy(disk, env) {
			if err := r.Delete(ctx, disk); err != nil && !apierrors.IsNotFound(err) {
				return false, ctrl.Result{}, err
			}
		}
		// The claim is only deleted while its DataVolume is there to prove it
		// was this environment's. CDI normally reclaims the pair together, so a
		// claim whose DataVolume is already gone cannot be shown to be this
		// environment's and is left in place (::deleteVMRootDiskClaim).
		pending, err := r.deleteVMRootDiskClaim(ctx, env, disk)
		if err != nil {
			return false, ctrl.Result{}, err
		}
		if pending {
			return false, ctrl.Result{RequeueAfter: vmStopPollInterval}, nil
		}
	}

	// Data disks follow the same policy per disk: a retained one is detached, a
	// shared or otherwise external one is the user's and is never touched, and
	// an owned one is deleted with the environment.
	if err := r.deleteVMDataDisks(ctx, env); err != nil {
		return false, ctrl.Result{}, err
	}

	// The address must not return to its pool while a launcher pod may still be
	// using it; the wait above is what enforces that. The claim's own finalizer
	// deletes the NAD it minted and waits for that to disappear before
	// releasing the address (design §10.4).
	claims, err := r.deleteVMOwnedIPClaims(ctx, env)
	if err != nil {
		return false, ctrl.Result{}, err
	}
	if claims {
		return false, ctrl.Result{RequeueAfter: vmStopPollInterval}, nil
	}

	if err := r.deleteVMGeneratedObjects(ctx, env); err != nil {
		return false, ctrl.Result{}, err
	}
	pending, err := r.vmCleanupPending(ctx, env)
	if err != nil {
		return false, ctrl.Result{}, err
	}
	if pending {
		return false, ctrl.Result{RequeueAfter: vmStopPollInterval}, nil
	}
	return true, ctrl.Result{}, nil
}

// stopVMForDeletion asks the guest to stop and, once the grace measured from
// the deletion request has passed, kills the instance. It never touches an
// instance the environment's VM did not start.
func (r *VMEnvironmentReconciler) stopVMForDeletion(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	vm, vmi *unstructured.Unstructured, cfg VMEnvironmentControllerConfig, disks []vmDataDiskAttachment,
) error {
	if vm != nil && vmOwnedBy(vm, env) {
		running, _, _ := unstructured.NestedBool(vm.Object, specField, "running")
		if running {
			// KubeVirt's own shutdown, and the record keeps running=false so the
			// instance is not restarted while the cleanup waits for it.
			return r.applyVirtualMachine(ctx, env, vm, newVirtualMachineWithRoCE(env, false, disks, cfg.DNSServers, cfg.ClusterCIDRs, vmRoCERequestAttachment(env, cfg)))
		}
	}
	if time.Since(env.DeletionTimestamp.Time) < cfg.StopGrace {
		return nil
	}
	deleted, err := r.forceStopVMI(ctx, vmi)
	if err != nil {
		return err
	}
	if deleted && r.Recorder != nil {
		r.Recorder.Eventf(env, nil, corev1.EventTypeWarning, reasonForceStopped, reasonForceStopped,
			"Guest %s/%s did not stop within %s; the instance was killed", env.Namespace, env.Name, cfg.StopGrace)
	}
	return nil
}

// detachVMDisk drops this environment's owner reference from a retained disk.
// The disk keeps the labels that identify it, so a same-name rebuild can adopt
// it (::vmRetainedDiskProbe).
func (r *VMEnvironmentReconciler) detachVMDisk(ctx context.Context, env *aiv1alpha1.VMEnvironment, disk *unstructured.Unstructured) error {
	owners := disk.GetOwnerReferences()
	kept := withoutVMOwnerRef(owners, env.UID)
	if len(kept) == len(owners) {
		return nil
	}
	disk.SetOwnerReferences(kept)
	return r.Update(ctx, disk)
}

// withoutVMOwnerRef drops this environment's owner reference from a list.
func withoutVMOwnerRef(owners []metav1.OwnerReference, uid types.UID) []metav1.OwnerReference {
	kept := make([]metav1.OwnerReference, 0, len(owners))
	for _, owner := range owners {
		if owner.UID != uid {
			kept = append(kept, owner)
		}
	}
	return kept
}

// deleteVMRootDiskClaim removes the claim the system disk's clone populated and
// reports whether the delete was just issued. The name is the derived one, but
// the name alone is not provenance: a claim another workload created under the
// same name is left in place, with a warning that says so. A claim already
// terminating does not hold the cleanup — its remaining finalizers are not this
// environment's to wait on.
//
// A claim is only ever this environment's while the DataVolume that made it is
// still readable: that reference is the only evidence, and the name in it is
// reproducible by any same-name incarnation. One whose DataVolume is already
// gone is therefore left in place too rather than risk deleting an earlier
// incarnation's data — which is also why the environment's own claim is
// expected to disappear with its DataVolume, as CDI reclaims the pair together.
func (r *VMEnvironmentReconciler) deleteVMRootDiskClaim(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	disk *unstructured.Unstructured,
) (bool, error) {
	if disk != nil && !vmOwnedBy(disk, env) {
		return false, nil
	}
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: vmRootDiskName(env), Namespace: env.Namespace,
	}}
	// Through the API server: the cache may not have observed the claim yet, and
	// a stale NotFound would release the finalizer with the claim still there.
	var reader client.Reader = r.Client
	if r.APIReader != nil {
		reader = r.APIReader
	}
	err := reader.Get(ctx, client.ObjectKeyFromObject(claim), claim)
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, err
	}
	if !vmRootDiskClaimOwnedBy(claim, env, disk) {
		if r.Recorder != nil {
			r.Recorder.Eventf(env, nil, corev1.EventTypeWarning, vmReasonNameConflict, vmReasonNameConflict,
				"PersistentVolumeClaim %s/%s is not this environment's system disk and is left in place",
				claim.Namespace, claim.Name)
		}
		return false, nil
	}
	if claim.DeletionTimestamp != nil {
		return false, nil
	}
	if err := r.Delete(ctx, claim); err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	return true, nil
}

// vmRootDiskClaimOwnedBy reports whether the claim is the one CDI created for
// this environment's system disk. CDI makes the DataVolume the claim's
// controller (verified against CDI v1.64.0); that reference is the provenance.
// The labels alone are not: CDI copies them onto the claim, and a same-name
// claim another workload labelled the same way would otherwise be deleted. The
// reference is only trusted while the DataVolume it names is still there and
// carries the recorded UID; without it the reference's name is all that is
// left, and any same-name incarnation produces the same name.
func vmRootDiskClaimOwnedBy(claim *corev1.PersistentVolumeClaim, env *aiv1alpha1.VMEnvironment,
	disk *unstructured.Unstructured,
) bool {
	owner := metav1.GetControllerOf(claim)
	if owner == nil || owner.Kind != dataVolumeGVK.Kind || owner.Name != vmRootDiskName(env) {
		return false
	}
	return disk != nil && owner.UID == disk.GetUID()
}

// vmDataDiskClaims lists the claims this environment's data disks were created
// under. External claims never carry these labels and are therefore never
// selected. The list goes through the API server: the finalizer path uses it,
// and a claim the cache has not observed yet would otherwise be left behind
// holding this environment's owner reference, for the garbage collector to take
// with it.
func (r *VMEnvironmentReconciler) vmDataDiskClaims(ctx context.Context, env *aiv1alpha1.VMEnvironment) ([]corev1.PersistentVolumeClaim, error) {
	var reader client.Reader = r.Client
	if r.APIReader != nil {
		reader = r.APIReader
	}
	var claims corev1.PersistentVolumeClaimList
	if err := reader.List(ctx, &claims, client.InNamespace(env.Namespace), client.MatchingLabels{
		vmEnvironmentLabelKey: env.Name,
		vmDiskRoleLabelKey:    vmDataDiskRoleValue,
	}); err != nil {
		return nil, err
	}
	return claims.Items, nil
}

// deleteVMDataDisks applies the disk policy to the claims this environment
// created: a retained one is detached so a same-name rebuild can adopt it, and
// so is one the spec now attaches as an external volume — switching an entry
// from `type: block` to `pvcName` hands the claim to the user. Any other is
// deleted with the environment. A claim without this environment's owner
// reference is left alone: a retained disk is already detached, and an external
// claim is the user's.
func (r *VMEnvironmentReconciler) deleteVMDataDisks(ctx context.Context, env *aiv1alpha1.VMEnvironment) error {
	claims, err := r.vmDataDiskClaims(ctx, env)
	if err != nil {
		return err
	}
	external := externalVMDataDiskClaims(env)
	for i := range claims {
		claim := &claims[i]
		if !vmOwnedBy(claim, env) {
			continue
		}
		if err := r.deleteOrDetachVMDataDisk(ctx, env, claim, external); err != nil {
			return err
		}
	}
	return nil
}

// externalVMDataDiskClaims is the set of claims the current spec attaches as
// external volumes: never created, grown or deleted by the platform. A name can
// appear here for a claim the environment owned earlier — the entry was
// switched from `type: block` to `pvcName` — so it is the name that counts, not
// which shape the entry had when the claim was made.
func externalVMDataDiskClaims(env *aiv1alpha1.VMEnvironment) map[string]bool {
	names := map[string]bool{}
	for _, disk := range env.Spec.DataDisks {
		if disk.Type == aiv1alpha1.VMDataDiskBlock && disk.Size != nil {
			continue
		}
		if disk.PVCName != "" {
			names[disk.PVCName] = true
		}
	}
	return names
}

// collectVMDataDiskOrphans deletes the claims a spec change stopped asking for.
// A disk removed while the spec said retain keeps its claim, detached so a
// later re-add finds it by name (the claim's own annotation is the only record
// left of the decision, since the spec no longer has the entry). That record
// was written when the claim was created, and retain is fixed from then on
// (spec.dataDisks[].retain), so it cannot be behind a removal. A claim the spec
// now references as an external volume is detached too: it is the user's.
func (r *VMEnvironmentReconciler) collectVMDataDiskOrphans(ctx context.Context, env *aiv1alpha1.VMEnvironment) error {
	desired := map[string]bool{}
	for _, disk := range env.Spec.DataDisks {
		if disk.Type == aiv1alpha1.VMDataDiskBlock && disk.Size != nil {
			desired[vmDataDiskPVCName(env, disk.Name)] = true
		}
	}
	claims, err := r.vmDataDiskClaims(ctx, env)
	if err != nil {
		return err
	}
	external := externalVMDataDiskClaims(env)
	for i := range claims {
		claim := &claims[i]
		if desired[claim.Name] {
			continue
		}
		if err := r.deleteOrDetachVMDataDisk(ctx, env, claim, external); err != nil {
			return err
		}
	}
	return nil
}

// deleteOrDetachVMDataDisk applies the disk policy to one claim from a fresh
// read. The cached list the caller iterated can predate the retention patch or
// the owner-reference removal ownVMDataDisk just wrote, and deleting on that
// state would take a disk the user asked to keep. A retained claim is detached;
// one the spec now references as an external volume is detached too; any other
// is deleted, conditioned on the object still being the one the fresh read saw.
func (r *VMEnvironmentReconciler) deleteOrDetachVMDataDisk(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	claim *corev1.PersistentVolumeClaim, external map[string]bool,
) error {
	fresh, err := r.currentVMClaim(ctx, claim.Namespace, claim.Name)
	if err != nil || fresh == nil || !vmOwnedBy(fresh, env) {
		return err
	}
	if external[fresh.Name] || r.dataDiskRetained(env, fresh) {
		return r.detachVMClaim(ctx, env, fresh)
	}
	err = r.Delete(ctx, fresh, client.Preconditions{UID: &fresh.UID, ResourceVersion: &fresh.ResourceVersion})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// dataDiskRetained reports whether this environment's claim is meant to
// outlive it. The claim's own annotation is the decision recorded when the
// claim was created, and it is authoritative: the spec cannot change it
// (spec.dataDisks[].retain), so a listed entry only supplies the answer for a
// claim that predates the record. A listed entry that disagrees is reported by
// the spec gate on the reconcile path; finalization must not depend on that
// gate having run, because a deletion can arrive before the mismatch is seen.
func (r *VMEnvironmentReconciler) dataDiskRetained(env *aiv1alpha1.VMEnvironment, claim *corev1.PersistentVolumeClaim) bool {
	if raw, ok := claim.Annotations[vmRetainAnnotation]; ok {
		if retained, err := strconv.ParseBool(raw); err == nil {
			return retained
		}
	}
	for _, disk := range env.Spec.DataDisks {
		if disk.Type == aiv1alpha1.VMDataDiskBlock && disk.Size != nil &&
			vmDataDiskPVCName(env, disk.Name) == claim.Name {
			return disk.Retain
		}
	}
	return false
}

// detachVMClaim drops this environment's owner reference from a claim it wants
// to keep, so the garbage collector cannot take it with the environment. The
// claim is read fresh through the API server — the caller holds a copy from a
// cached list — and a merge patch leaves every other field that a binding or
// resize wrote in the meantime alone. The patch carries the resourceVersion it
// was built from, so a concurrent metadata write fails it instead of being
// silently replaced, and the pass retries from a fresh read.
func (r *VMEnvironmentReconciler) detachVMClaim(ctx context.Context, env *aiv1alpha1.VMEnvironment, claim *corev1.PersistentVolumeClaim) error {
	fresh, err := r.currentVMClaim(ctx, claim.Namespace, claim.Name)
	if err != nil || fresh == nil || !vmOwnedBy(fresh, env) {
		return err
	}
	owners := fresh.GetOwnerReferences()
	kept := withoutVMOwnerRef(owners, env.UID)
	if len(kept) == len(owners) {
		return nil
	}
	patch := client.MergeFromWithOptions(fresh.DeepCopy(), client.MergeFromWithOptimisticLock{})
	fresh.SetOwnerReferences(kept)
	return r.Patch(ctx, fresh, patch)
}

// vmLauncherPodsForEnvironment lists the pods that may still hold the
// environment's address: KubeVirt launchers controlled by an instance of the
// environment's name. The labels only narrow the list; the controller
// reference is the provenance, as it is for the watch
// (::vmEnqueueForLauncherPod). A pod that carries the labels without a
// VirtualMachineInstance reference is not this environment's launcher and must
// not hold the cleanup. The reference's UID is not compared with the instance
// currently readable under the name: that instance can be a replacement after
// the original disappeared, and the original's terminating launcher is exactly
// the pod that may still hold the address. A terminating pod is counted: the
// address is in use until it is actually gone.
func (r *VMEnvironmentReconciler) vmLauncherPodsForEnvironment(ctx context.Context, env *aiv1alpha1.VMEnvironment) ([]corev1.Pod, error) {
	var pods corev1.PodList
	err := r.List(ctx, &pods, client.InNamespace(env.Namespace), client.MatchingLabels{
		vmEnvironmentLabelKey: env.Name,
		virtLauncherLabel:     virtLauncherLabelValue,
	})
	if err != nil {
		return nil, err
	}
	var owned []corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		owner := metav1.GetControllerOf(pod)
		if owner != nil && owner.Kind == virtualMachineInstanceGVK.Kind && owner.Name == env.Name {
			owned = append(owned, *pod)
		}
	}
	return owned, nil
}

// deleteVMOwnedIPClaims deletes the claims this environment controls. They are
// only reached after the launcher pod is gone (::cleanupVM); a claim carrying
// its own teardown finalizer lingers until its NAD has left the API server, and
// the caller requeues while any is still present.
func (r *VMEnvironmentReconciler) deleteVMOwnedIPClaims(ctx context.Context, env *aiv1alpha1.VMEnvironment) (bool, error) {
	var claims ipamv1alpha1.IPClaimList
	err := r.List(ctx, &claims, client.InNamespace(env.Namespace),
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name})
	if meta.IsNoMatchError(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	remaining := false
	for i := range claims.Items {
		claim := &claims.Items[i]
		if !vmOwnedBy(claim, env) {
			continue
		}
		remaining = true
		if err := r.Delete(ctx, claim); err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	return remaining, nil
}

// deleteVMGeneratedObjects issues the deletes for the Secrets and Service the
// environment generated. Objects the environment does not own — a credential
// the user supplied, or a same-name object another workload controls — are
// never deleted.
func (r *VMEnvironmentReconciler) deleteVMGeneratedObjects(ctx context.Context, env *aiv1alpha1.VMEnvironment) error {
	var secrets corev1.SecretList
	if err := r.List(ctx, &secrets, client.InNamespace(env.Namespace),
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name}); err != nil {
		return err
	}
	for i := range secrets.Items {
		secret := &secrets.Items[i]
		if !vmOwnedBy(secret, env) {
			continue
		}
		if err := r.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}

	var services corev1.ServiceList
	if err := r.List(ctx, &services, client.InNamespace(env.Namespace),
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name}); err != nil {
		return err
	}
	for i := range services.Items {
		service := &services.Items[i]
		if !vmOwnedBy(service, env) {
			continue
		}
		if err := r.Delete(ctx, service); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// vmCleanupPending reports whether an object this environment controls is
// still present. It is the final sweep: nothing is left to the garbage
// collector, and the finalizer is only released once the objects are gone.
func (r *VMEnvironmentReconciler) vmCleanupPending(ctx context.Context, env *aiv1alpha1.VMEnvironment) (bool, error) {
	var secrets corev1.SecretList
	if err := r.List(ctx, &secrets, client.InNamespace(env.Namespace),
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name}); err != nil {
		return false, err
	}
	for i := range secrets.Items {
		if vmOwnedBy(&secrets.Items[i], env) {
			return true, nil
		}
	}

	var services corev1.ServiceList
	if err := r.List(ctx, &services, client.InNamespace(env.Namespace),
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name}); err != nil {
		return false, err
	}
	for i := range services.Items {
		if vmOwnedBy(&services.Items[i], env) {
			return true, nil
		}
	}

	var sets gatewayv1.ListenerSetList
	if err := r.List(ctx, &sets, client.InNamespace(env.Namespace),
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name}); err != nil && !meta.IsNoMatchError(err) {
		return false, err
	}
	for i := range sets.Items {
		if vmOwnedBy(&sets.Items[i], env) {
			return true, nil
		}
	}

	var routes gatewayv1.TCPRouteList
	if err := r.List(ctx, &routes, client.InNamespace(env.Namespace),
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name}); err != nil && !meta.IsNoMatchError(err) {
		return false, err
	}
	for i := range routes.Items {
		if vmOwnedBy(&routes.Items[i], env) {
			return true, nil
		}
	}

	var udpRoutes gatewayv1.UDPRouteList
	if err := r.List(ctx, &udpRoutes, client.InNamespace(env.Namespace),
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name}); err != nil && !meta.IsNoMatchError(err) {
		return false, err
	}
	for i := range udpRoutes.Items {
		if vmOwnedBy(&udpRoutes.Items[i], env) {
			return true, nil
		}
	}

	var httpRoutes gatewayv1.HTTPRouteList
	if err := r.List(ctx, &httpRoutes, client.InNamespace(env.Namespace),
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name}); err != nil && !meta.IsNoMatchError(err) {
		return false, err
	}
	for i := range httpRoutes.Items {
		if vmOwnedBy(&httpRoutes.Items[i], env) {
			return true, nil
		}
	}
	return false, nil
}

// collectVMOrphans deletes the objects this environment owns but the current
// spec no longer asks for: the minted credential Secrets a spec change stopped
// using, and the SSH Service when SSH is turned off. It runs only on a pass the
// spec gate let through, so a name conflict deletes nothing. guestPresent is
// whether a VMI still exists: its claim must not be taken away while the guest
// that holds it is shutting down.
func (r *VMEnvironmentReconciler) collectVMOrphans(ctx context.Context, env *aiv1alpha1.VMEnvironment, guestPresent bool) error {
	desired := vmGeneratedSecretNames(env)
	var secrets corev1.SecretList
	if err := r.List(ctx, &secrets, client.InNamespace(env.Namespace),
		client.MatchingLabels{vmEnvironmentLabelKey: env.Name}); err != nil {
		return err
	}
	for i := range secrets.Items {
		secret := &secrets.Items[i]
		if !vmOwnedBy(secret, env) || desired[secret.Name] {
			continue
		}
		if err := r.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}

	// A data disk removed from the spec takes its owned claim with it, unless
	// the disk was retained. A VMI can outlive spec.running=false by the length
	// of a graceful stop, and its claim is still open: the delete waits for the
	// pass after the VMI is gone rather than racing the volume's protection
	// finalizer. The stop itself is not blocked — nothing below needs the disk.
	if !guestPresent {
		if err := r.collectVMDataDiskOrphans(ctx, env); err != nil {
			return err
		}
	}

	if vmServiceNeeded(env) {
		return nil
	}
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: vmSSHServiceName(env), Namespace: env.Namespace,
	}}
	err := r.Get(ctx, client.ObjectKeyFromObject(service), service)
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return err
	case vmOwnedBy(service, env):
		if err := r.Delete(ctx, service); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// vmGeneratedSecretNames is the set of Secrets the current spec asks the
// platform to keep. Everything else the environment owns is an orphan. A
// credential the spec references by name is kept even when it happens to be the
// name the platform mints: pointing `authorizedKeysSecret` at the minted keypair
// is a supported way to narrow the key, and dropping the Secret would leave the
// environment stuck on a missing credential.
func vmGeneratedSecretNames(env *aiv1alpha1.VMEnvironment) map[string]bool {
	names := map[string]bool{vmCloudInitSecretName(env): true}
	if !vmSSHEnabled(env) {
		return names
	}
	if env.Spec.SSH == nil {
		names[vmSSHClientKeySecretName(env)] = true
		return names
	}
	if env.Spec.SSH.AuthorizedKeysSecret != nil {
		names[env.Spec.SSH.AuthorizedKeysSecret.Name] = true
	} else {
		names[vmSSHClientKeySecretName(env)] = true
	}
	if env.Spec.SSH.PasswordAuth == nil {
		return names
	}
	if env.Spec.SSH.PasswordAuth.PasswordSecret != nil {
		names[env.Spec.SSH.PasswordAuth.PasswordSecret.Name] = true
	} else {
		names[vmSSHPasswordSecretName(env)] = true
	}
	return names
}

// createVMObject creates a derived object and never adopts a same-name object
// that lost the create race to another writer. The winner is re-read through
// the API server: the cached read that let the create through can be stale.
// An object this environment owns means the race was against an earlier pass or
// another instance of this controller, and the next pass converges.
func (r *VMEnvironmentReconciler) createVMObject(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	kind string, desired client.Object, probe func() client.Object,
) (bool, error) {
	if err := r.Create(ctx, desired); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return false, err
		}
		existing := probe()
		var reader client.Reader = r.Client
		if r.APIReader != nil {
			reader = r.APIReader
		}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(desired), existing); err != nil {
			return false, err
		}
		if !vmOwnedBy(existing, env) {
			return false, &vmNameConflictError{conflict: vmNameConflict{
				kind: kind, name: desired.GetName(),
				message: fmt.Sprintf("%s %s/%s already exists and is not controlled by this environment",
					kind, desired.GetNamespace(), desired.GetName()),
			}}
		}
		return false, nil
	}
	return true, nil
}

// vmMergeObjectMeta keeps the labels and annotations another writer added to a
// derived object when the controller updates its own fields. The controller's
// values win on a key it authors; everything else is left as the user wrote it.
func vmMergeObjectMeta(existing, desired client.Object) {
	if labels := existing.GetLabels(); len(labels) > 0 {
		merged := map[string]string{}
		maps.Copy(merged, labels)
		maps.Copy(merged, desired.GetLabels())
		desired.SetLabels(merged)
	}
	if annotations := existing.GetAnnotations(); len(annotations) > 0 {
		merged := map[string]string{}
		maps.Copy(merged, annotations)
		maps.Copy(merged, desired.GetAnnotations())
		desired.SetAnnotations(merged)
	}
}

// recordVMDataLost announces that the system disk's claim disappeared: the
// DataVolume is being re-cloned and the guest's data on it is gone.
func (r *VMEnvironmentReconciler) recordVMDataLost(env *aiv1alpha1.VMEnvironment) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(env, nil, corev1.EventTypeWarning, reasonDataLost, reasonDataLost,
		"The system disk's claim for %s/%s was deleted; the disk is being re-cloned and its data is lost",
		env.Namespace, env.Name)
}
