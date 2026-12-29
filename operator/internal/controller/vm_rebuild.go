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
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	// vmRebuildStartedAnnotation records when this controller first observed a
	// provisioned guest's instance missing or moved off its node. It is the
	// rebuild clock design §4.7 bounds by --vm-rebuild-timeout. An annotation
	// keeps the record with the environment without adding a status field §12.2
	// does not define.
	vmRebuildStartedAnnotation = "ai.cubestack.io/rebuild-started-at"

	// vmRebuildFromNodeAnnotation holds the node the guest was on when the
	// rebuild clock started, for the Rebuilt event.
	vmRebuildFromNodeAnnotation = "ai.cubestack.io/rebuild-from-node"

	// vmRebuildFromHostnameAnnotation holds the lost node's hostname label
	// captured when the rebuild clock started, so system-disk node affinity can
	// still be matched after the Node object is deleted.
	vmRebuildFromHostnameAnnotation = "ai.cubestack.io/rebuild-from-hostname"

	// vmNodeHostnameAnnotation records the hostname label observed for the node
	// the guest last ran on, paired with that node's name in
	// vmNodeHostnameNodeAnnotation. It preserves the label when the Node object
	// is deleted before the rebuild clock starts.
	vmNodeHostnameAnnotation     = "ai.cubestack.io/node-hostname"
	vmNodeHostnameNodeAnnotation = "ai.cubestack.io/node-hostname-node"

	// reasonVMRebuilt is the Warning event §12.1 raises after a node-failure
	// rebuild completes. The guest's memory state was lost.
	reasonVMRebuilt = "Rebuilt"

	// reasonVMRebuildTimeout is the reason a rebuild is escalated to Failed
	// once the instance cannot be placed within --vm-rebuild-timeout.
	reasonVMRebuildTimeout = "RebuildTimeout"

	// reasonVMStorageUnavailable is the failure reason for a system disk that
	// cannot follow its guest to a new node.
	reasonVMStorageUnavailable = "StorageUnavailable"

	// vmMigrationSucceeded is the terminal successful VMMigrationStatus state.
	vmMigrationSucceeded = "Succeeded"
)

// vmRebuildState is the in-progress rebuild record read from annotations.
type vmRebuildState struct {
	active       bool
	startedAt    time.Time
	fromNode     string
	fromHostname string
}

// vmRebuildOutcome carries the events a pass earned. They are emitted after the
// status write, so a failed write leaves the old status in place and the retry
// announces them once.
type vmRebuildOutcome struct {
	rebuiltFrom    string
	rebuiltTo      string
	timeoutMessage string
	// clearRebuildState asks Reconcile, after the status write succeeds, to
	// clear the rebuild annotations. Clearing them here instead would let a
	// failed status write drop the only record that the rebuild completed, so
	// the retry could not reproduce the Rebuilt outcome.
	clearRebuildState bool
}

// reconcileVMRebuild checks a provisioned guest whose instance disappeared or
// moved from its node. It starts and completes the rebuild clock, rejects a
// system disk that cannot mount on a new node, and escalates to Failed after
// the timeout. It never writes status.migration: live migration has its own
// record (design §8.5), and a migrated guest is not a rebuild.
func (r *VMEnvironmentReconciler) reconcileVMRebuild(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	result ctrl.Result, now time.Time,
) (ctrl.Result, vmRebuildOutcome, error) {
	cfg := r.Config.defaulted()
	vm, vmi, err := r.readGuest(ctx, env)
	if err != nil {
		// A transient read error must not persist the node the ordinary
		// observation cleared: an empty stored node with no rebuild marker
		// would hide the node failure from the retry.
		desired.Status.Node = env.Status.Node
		return result, vmRebuildOutcome{}, err
	}
	state := vmRebuildStateFrom(env)
	lostNode := env.Status.Node
	if state.active && state.fromNode != "" {
		lostNode = state.fromNode
	}
	if r.vmRebuildSuppressed(env, desired, vm, vmi, lostNode, state.startedAt) {
		if state.active {
			if err := r.writeVMRebuildState(ctx, env, "", "", ""); err != nil {
				return result, vmRebuildOutcome{}, err
			}
		}
		return result, vmRebuildOutcome{}, nil
	}
	node := ""
	if vmi != nil {
		node = vmiNode(vmi)
	}
	if !state.active {
		return r.startVMRebuild(ctx, env, desired, vmi, result, node, cfg, now)
	}
	return r.continueVMRebuild(ctx, env, desired, state, result, node, cfg, now)
}

// startVMRebuild opens the rebuild clock when a provisioned instance is
// missing or unscheduled, or completes an immediate rebuild KubeVirt already
// performed between passes.
func (r *VMEnvironmentReconciler) startVMRebuild(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	vmi *unstructured.Unstructured, result ctrl.Result, node string, cfg VMEnvironmentControllerConfig, now time.Time,
) (ctrl.Result, vmRebuildOutcome, error) {
	if !vmRebuildCandidate(env, node) || vmRebuildMigrationSupersedes(env, vmi, env.Status.Node, time.Time{}) {
		return result, vmRebuildOutcome{}, nil
	}
	if node != "" {
		// KubeVirt recreated the instance on another node before this pass saw
		// the gap: the rebuild is already complete.
		desired.Status.Node = node
		return result, vmRebuildOutcome{rebuiltFrom: env.Status.Node, rebuiltTo: node}, nil
	}
	started := now.UTC().Truncate(time.Second)
	hostname, err := r.vmNodeHostname(ctx, env.Status.Node)
	if err != nil {
		// A failed step must not persist the node ordinary observation cleared:
		// an empty stored node with no rebuild marker would hide the node failure
		// from the retry.
		desired.Status.Node = env.Status.Node
		return result, vmRebuildOutcome{}, err
	}
	if hostname == "" && env.Annotations[vmNodeHostnameNodeAnnotation] == env.Status.Node {
		hostname = env.Annotations[vmNodeHostnameAnnotation]
	}
	if err := r.writeVMRebuildState(ctx, env, started.Format(time.RFC3339), env.Status.Node, hostname); err != nil {
		desired.Status.Node = env.Status.Node
		return result, vmRebuildOutcome{}, err
	}
	desired.Status.Node = ""
	state := vmRebuildState{active: true, startedAt: started, fromNode: env.Status.Node, fromHostname: hostname}
	return r.continueVMRebuild(ctx, env, desired, state, result, node, cfg, now)
}

// continueVMRebuild advances an open rebuild: it completes when KubeVirt
// places the instance, checks whether the system disk can follow it, and
// enforces the rebuild deadline while the instance is still unscheduled.
func (r *VMEnvironmentReconciler) continueVMRebuild(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	state vmRebuildState, result ctrl.Result, node string, cfg VMEnvironmentControllerConfig, now time.Time,
) (ctrl.Result, vmRebuildOutcome, error) {
	if node != "" {
		desired.Status.Node = node
		from := state.fromNode
		if from == "" {
			from = env.Status.Node
		}
		if node == from {
			// The instance came back on the node it was on: an ordinary
			// recreation, not a node-failure rebuild, so no Rebuilt event.
			return result, vmRebuildOutcome{clearRebuildState: true}, nil
		}
		return result, vmRebuildOutcome{rebuiltFrom: from, rebuiltTo: node, clearRebuildState: true}, nil
	}
	desired.Status.Node = ""
	lostNode := state.fromNode
	if lostNode == "" {
		lostNode = env.Status.Node
	}
	problem, err := r.vmRebuildSystemDiskProblem(ctx, env, lostNode, state.fromHostname)
	if err != nil {
		return result, vmRebuildOutcome{}, err
	}
	if problem != "" {
		setVMRebuildStorageUnavailable(desired, &env.Status, problem)
	}
	var outcome vmRebuildOutcome
	if problem == "" && desired.Status.Phase != nil &&
		(desired.Status.Phase.Name != aiv1alpha1.VMPhaseFailed ||
			desired.Status.Phase.Reason == reasonVMRebuildTimeout) &&
		desired.Status.Phase.Name != aiv1alpha1.VMPhaseStopped &&
		desired.Status.Phase.Name != aiv1alpha1.VMPhaseTerminating &&
		now.Sub(state.startedAt) >= cfg.RebuildTimeout {
		message := vmRebuildTimeoutMessage(cfg.RebuildTimeout, desired.Status.Phase)
		alreadyTimedOut := env.Status.Phase != nil && env.Status.Phase.Name == aiv1alpha1.VMPhaseFailed &&
			env.Status.Phase.Reason == reasonVMRebuildTimeout
		setVMRebuildTimeout(&desired.Status, env.Status.Phase, message)
		desired.Status.Endpoints = nil
		setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhaseFailed)
		preserveVMRebuildConditionTimes(&desired.Status, &env.Status)
		if !alreadyTimedOut {
			outcome.timeoutMessage = message
		}
	}
	if result.RequeueAfter == 0 {
		result.RequeueAfter = vmPollInterval
	}
	return result, outcome, nil
}

// vmRebuildSuppressed reports whether this pass must not treat a missing or
// moved instance as a node-failure rebuild: the guest is meant to stop, a
// restart or stop is in flight, the spec is refused, a recovery stop is under
// way, or a live migration explains the instance.
func (r *VMEnvironmentReconciler) vmRebuildSuppressed(env, desired *aiv1alpha1.VMEnvironment,
	vm, vmi *unstructured.Unstructured, lostNode string, rebuildStarted time.Time,
) bool {
	if !env.Spec.Running || env.DeletionTimestamp != nil {
		return true
	}
	if desired.Status.Stopping || env.Status.Stopping {
		return true
	}
	if accepted := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionAccepted); accepted != nil &&
		accepted.Status == metav1.ConditionFalse {
		return true
	}
	if vmRestartOrStopInFlight(env, vm) {
		return true
	}
	if vm != nil && !vmStoredRunning(vm) {
		return true
	}
	return vmRebuildMigrationSupersedes(env, vmi, lostNode, rebuildStarted)
}

// vmRestartOrStopInFlight reports whether the stored VM record still carries a
// restart or stop this pass has not finished.
func vmRestartOrStopInFlight(env *aiv1alpha1.VMEnvironment, vm *unstructured.Unstructured) bool {
	var processed, stopRequested string
	if vm != nil {
		processed = vm.GetAnnotations()[vmRestartProcessedAnnotation]
		stopRequested = vm.GetAnnotations()[vmStopRequestedAnnotation]
	}
	if requested := env.Annotations[vmRestartRequestedAnnotation]; requested != "" && requested != processed {
		return true
	}
	return stopRequested != ""
}

// vmRebuildCandidate reports whether the stored state and the instance's
// current node describe a guest that was provisioned on a node and is now
// unscheduled or on a different node.
func vmRebuildCandidate(env *aiv1alpha1.VMEnvironment, node string) bool {
	if env.Status.Node == "" || node == env.Status.Node || env.Status.Phase == nil {
		return false
	}
	switch env.Status.Phase.Name {
	case aiv1alpha1.VMPhaseStopped, aiv1alpha1.VMPhaseTerminating:
		return false
	}
	return true
}

// vmRebuildMigrationSupersedes reports whether a live migration explains the
// instance. A migration's own status record and the VMI's migrationState are
// evidence; a node-failure rebuild leaves both absent. A successful migration
// counts only when it moved this instance from the node the guest is being
// rebuilt from and did not complete before the rebuild clock opened: an older
// record, even between the same nodes or after the instance was replaced, must
// not hide a later rebuild.
func vmRebuildMigrationSupersedes(env *aiv1alpha1.VMEnvironment, vmi *unstructured.Unstructured,
	lostNode string, rebuildStarted time.Time,
) bool {
	if migration := env.Status.Migration; migration != nil {
		switch migration.State {
		case reasonPending, reasonRunning:
			return true
		case vmMigrationSucceeded:
			if vmi != nil && migration.TargetNode != "" && vmiNode(vmi) == migration.TargetNode &&
				migration.SourceNode == lostNode &&
				!vmRecreatedAfterMigration(vmi, migration) &&
				(rebuildStarted.IsZero() || migration.LastTransitionTime.IsZero() ||
					!migration.LastTransitionTime.Time.Before(rebuildStarted)) {
				return true
			}
		}
	}
	if vmi == nil {
		return false
	}
	// KubeVirt keeps the last migration's state on the VMI after it ends. A
	// migration still running explains a missing or moved instance; a completed
	// one explains the observed move only when it names the lost node as its
	// source and the instance's current node as its target and is not stale.
	state, found, _ := unstructured.NestedMap(vmi.Object, statusField, vmMigrationStateField)
	if !found || len(state) == 0 {
		return false
	}
	completed, _, _ := unstructured.NestedBool(state, vmMigrationCompletedField)
	failed, _, _ := unstructured.NestedBool(state, vmMigrationFailedField)
	if failed {
		return false
	}
	if !completed {
		return true
	}
	source, _, _ := unstructured.NestedString(state, vmMigrationSourceNodeField)
	target, _, _ := unstructured.NestedString(state, vmMigrationTargetNodeField)
	if source == "" || target == "" || source != lostNode || target != vmiNode(vmi) {
		return false
	}
	if end, ok := vmMigrationStateEndTime(state); ok {
		if !rebuildStarted.IsZero() && end.Before(rebuildStarted) {
			return false
		}
		created := vmi.GetCreationTimestamp()
		if !created.IsZero() && created.After(end) {
			return false
		}
	}
	return true
}

// vmMigrationStateEndTime reads the VMI migrationState's completion timestamp,
// when KubeVirt recorded one.
func vmMigrationStateEndTime(state map[string]any) (time.Time, bool) {
	raw, _, _ := unstructured.NestedString(state, vmMigrationEndTimestampField)
	if raw == "" {
		return time.Time{}, false
	}
	end, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false
	}
	return end, true
}

// vmRecreatedAfterMigration reports whether the VMI was created after the
// migration completed. A fresh replacement instance cannot be the guest that
// migration moved, so an old successful migration then does not explain it.
func vmRecreatedAfterMigration(vmi *unstructured.Unstructured, migration *aiv1alpha1.VMMigrationStatus) bool {
	created := vmi.GetCreationTimestamp()
	return !created.IsZero() && !migration.LastTransitionTime.IsZero() &&
		created.After(migration.LastTransitionTime.Time)
}

// vmRebuildSystemDiskProblem reports why the system disk cannot be mounted on
// a new node, or "" when it can. A volume bound to one node (local-path,
// hostPath, or node-affinity PV) cannot follow the guest; a claim with no
// VolumeName yet is left to the ordinary storage gate.
func (r *VMEnvironmentReconciler) vmRebuildSystemDiskProblem(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	lostNode, lostHostname string,
) (string, error) {
	claim, err := r.currentVMClaim(ctx, env.Namespace, vmRootDiskName(env))
	if err != nil || claim == nil {
		return "", err
	}
	volumeName := claim.Spec.VolumeName
	if volumeName == "" {
		return "", nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	pv := &corev1.PersistentVolume{}
	err = reader.Get(ctx, types.NamespacedName{Name: volumeName}, pv)
	if apierrors.IsNotFound(err) {
		return fmt.Sprintf("The system disk's PersistentVolume %q does not exist, so the disk cannot be mounted on a new node", volumeName), nil
	}
	if err != nil {
		return "", err
	}
	hostname := lostHostname
	if hostname == "" {
		label, err := r.vmNodeHostname(ctx, lostNode)
		if err != nil {
			return "", err
		}
		hostname = label
		if hostname == "" && env.Annotations[vmNodeHostnameNodeAnnotation] == lostNode {
			hostname = env.Annotations[vmNodeHostnameAnnotation]
		}
		if hostname == "" {
			hostname = lostNode
		}
	}
	if vmPersistentVolumeNodeBound(pv, lostNode, hostname) {
		return fmt.Sprintf("The system disk's PersistentVolume %q is bound to a node and cannot be mounted on another node after a node failure", pv.Name), nil
	}
	return "", nil
}

// vmNodeHostname reads a node's hostname label, returning "" when the node no
// longer exists.
func (r *VMEnvironmentReconciler) vmNodeHostname(ctx context.Context, name string) (string, error) {
	if name == "" {
		return "", nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	if reader == nil {
		return "", nil
	}
	node := &corev1.Node{}
	err := reader.Get(ctx, types.NamespacedName{Name: name}, node)
	switch {
	case apierrors.IsNotFound(err):
		return "", nil
	case err != nil:
		return "", err
	}
	return node.Labels[corev1.LabelHostname], nil
}

// recordVMNodeHostname remembers the hostname label of the node the guest runs
// on, paired with the node's name, so vmRebuildSystemDiskProblem can still
// classify system-disk node affinity after the Node object is deleted before
// the rebuild clock starts. It writes only when the observed pair changed.
func (r *VMEnvironmentReconciler) recordVMNodeHostname(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	nodeName string, nodes []corev1.Node,
) error {
	if nodeName == "" {
		return nil
	}
	hostname := ""
	for i := range nodes {
		if nodes[i].Name == nodeName {
			hostname = nodes[i].Labels[corev1.LabelHostname]
			break
		}
	}
	if hostname == "" {
		return nil
	}
	if env.Annotations[vmNodeHostnameNodeAnnotation] == nodeName &&
		env.Annotations[vmNodeHostnameAnnotation] == hostname {
		return nil
	}
	body, err := json.Marshal(map[string]any{metadataField: map[string]any{
		annotationsField: map[string]any{
			vmNodeHostnameNodeAnnotation: nodeName,
			vmNodeHostnameAnnotation:     hostname,
		},
	}})
	if err != nil {
		return fmt.Errorf("building the node hostname patch: %w", err)
	}
	obj := &aiv1alpha1.VMEnvironment{ObjectMeta: metav1.ObjectMeta{Namespace: env.Namespace, Name: env.Name}}
	if err := r.Patch(ctx, obj, client.RawPatch(types.MergePatchType, body)); err != nil {
		return fmt.Errorf("recording the node hostname on %s/%s: %w", env.Namespace, env.Name, err)
	}
	env.ResourceVersion = obj.ResourceVersion
	if env.Annotations == nil {
		env.Annotations = map[string]string{}
	}
	env.Annotations[vmNodeHostnameNodeAnnotation] = nodeName
	env.Annotations[vmNodeHostnameAnnotation] = hostname
	return nil
}

// vmPersistentVolumeNodeBound reports whether the volume is tied to the lost
// node, so it cannot mount elsewhere. Local and hostPath volumes live on one
// node. A required node affinity is a binding only when the selector names the
// lost node itself via metadata.name or kubernetes.io/hostname: any other
// selector may match a node that is temporarily absent or joins later, so the
// rebuild stays pending rather than failing on an empty current match set.
func vmPersistentVolumeNodeBound(pv *corev1.PersistentVolume, lostNode, lostHostname string) bool {
	if pv.Spec.Local != nil || pv.Spec.HostPath != nil {
		return true
	}
	if pv.Spec.NodeAffinity == nil || pv.Spec.NodeAffinity.Required == nil {
		return false
	}
	terms := pv.Spec.NodeAffinity.Required.NodeSelectorTerms
	if len(terms) == 0 {
		return false
	}
	for i := range terms {
		if !vmNodeSelectorTermPinsNode(terms[i], lostNode, lostHostname) {
			return false
		}
	}
	return true
}

// vmNodeSelectorTermPinsNode reports whether a required node-affinity term can
// only match the lost node: it requires metadata.name to be the node's name or
// kubernetes.io/hostname to be that node's hostname label, which need not equal
// its name.
func vmNodeSelectorTermPinsNode(term corev1.NodeSelectorTerm, nodeName, hostname string) bool {
	for i := range term.MatchFields {
		if vmNodeRequirementPinsNode(term.MatchFields[i], "metadata.name", nodeName) {
			return true
		}
	}
	for i := range term.MatchExpressions {
		if vmNodeRequirementPinsNode(term.MatchExpressions[i], corev1.LabelHostname, hostname) {
			return true
		}
	}
	return false
}

func vmNodeRequirementPinsNode(requirement corev1.NodeSelectorRequirement, key, nodeName string) bool {
	return requirement.Key == key && requirement.Operator == corev1.NodeSelectorOpIn &&
		len(requirement.Values) == 1 && requirement.Values[0] == nodeName
}

// setVMRebuildStorageUnavailable records a system disk that cannot follow its
// guest to another node. The stored failure is reused when unchanged, so a
// repeated pass does not renew its transition time.
func setVMRebuildStorageUnavailable(desired *aiv1alpha1.VMEnvironment, stored *aiv1alpha1.VMEnvironmentStatus, message string) {
	if stored.Phase != nil && stored.Phase.Name == aiv1alpha1.VMPhaseFailed &&
		stored.Phase.Reason == reasonVMStorageUnavailable && stored.Phase.Message == message {
		phase := *stored.Phase
		desired.Status.Phase = &phase
	} else {
		setVMPhase(&desired.Status, aiv1alpha1.VMPhaseFailed, reasonVMStorageUnavailable, message)
	}
	setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionStorageReady, false, reasonVMStorageUnavailable, message)
	setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRouteReady, false, "StorageNotReady", "No route can be published")
	desired.Status.Endpoints = nil
	setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhaseFailed)
	preserveVMRebuildConditionTimes(&desired.Status, stored)
}

// preserveVMRebuildConditionTimes copies stored transition times onto the
// conditions whose final status, reason and message are unchanged. Ordinary
// reconciliation sets them to the healthy state first and the rebuild outcome
// then replaces that with the failure; without restoring the stored time every
// pass would renew LastTransitionTime and write status again.
func preserveVMRebuildConditionTimes(desired, stored *aiv1alpha1.VMEnvironmentStatus) {
	for _, sc := range stored.Conditions {
		dc := meta.FindStatusCondition(desired.Conditions, sc.Type)
		if dc != nil && dc.Status == sc.Status && dc.Reason == sc.Reason && dc.Message == sc.Message &&
			!sc.LastTransitionTime.IsZero() {
			dc.LastTransitionTime = sc.LastTransitionTime
		}
	}
}

// vmRebuildTimeoutMessage keeps the underlying reason readable in the timeout
// failure.
func vmRebuildTimeoutMessage(timeout time.Duration, phase *aiv1alpha1.VMPhase) string {
	label := vmRebuildDurationLabel(timeout)
	detail := phase.Message
	if detail == "" {
		detail = phase.Reason
	}
	if phase.Reason != "" && detail != phase.Reason {
		return fmt.Sprintf("The guest was not rebuilt on another node within %s (%s): %s", label, phase.Reason, detail)
	}
	return fmt.Sprintf("The guest was not rebuilt on another node within %s: %s", label, detail)
}

// vmRebuildDurationLabel formats a rebuild timeout the way the flag was set
// (15m rather than 15m0s).
func vmRebuildDurationLabel(timeout time.Duration) string {
	if timeout%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(timeout/time.Minute))
	}
	return timeout.String()
}

// setVMRebuildTimeout escalates a pending rebuild to Failed. The stored phase
// is reused whenever it is already this timeout, so repeated passes do not
// renew LastTransitionTime even when the underlying wait message changes.
func setVMRebuildTimeout(status *aiv1alpha1.VMEnvironmentStatus, stored *aiv1alpha1.VMPhase, message string) {
	if stored != nil && stored.Name == aiv1alpha1.VMPhaseFailed && stored.Reason == reasonVMRebuildTimeout {
		phase := *stored
		phase.Message = message
		status.Phase = &phase
		return
	}
	setVMPhase(status, aiv1alpha1.VMPhaseFailed, reasonVMRebuildTimeout, message)
}

// vmRebuildStateFrom reads the rebuild clock, inactive when it is absent or
// unreadable.
func vmRebuildStateFrom(env *aiv1alpha1.VMEnvironment) vmRebuildState {
	raw := env.Annotations[vmRebuildStartedAnnotation]
	if raw == "" {
		return vmRebuildState{}
	}
	startedAt, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return vmRebuildState{}
	}
	return vmRebuildState{
		active:       true,
		startedAt:    startedAt,
		fromNode:     env.Annotations[vmRebuildFromNodeAnnotation],
		fromHostname: env.Annotations[vmRebuildFromHostnameAnnotation],
	}
}

// writeVMRebuildState writes or clears the rebuild annotations with a merge
// patch that touches nothing else on the object. A null value deletes the key.
func (r *VMEnvironmentReconciler) writeVMRebuildState(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	startedAt, fromNode, fromHostname string,
) error {
	var startedValue, fromValue, hostnameValue any
	if startedAt != "" {
		startedValue = startedAt
		fromValue = fromNode
		if fromHostname != "" {
			hostnameValue = fromHostname
		}
	}
	body, err := json.Marshal(map[string]any{metadataField: map[string]any{
		annotationsField: map[string]any{
			vmRebuildStartedAnnotation:      startedValue,
			vmRebuildFromNodeAnnotation:     fromValue,
			vmRebuildFromHostnameAnnotation: hostnameValue,
		},
	}})
	if err != nil {
		return fmt.Errorf("building the rebuild state patch: %w", err)
	}
	obj := &aiv1alpha1.VMEnvironment{ObjectMeta: metav1.ObjectMeta{Namespace: env.Namespace, Name: env.Name}}
	if err := r.Patch(ctx, obj, client.RawPatch(types.MergePatchType, body)); err != nil {
		return fmt.Errorf("recording the rebuild state on %s/%s: %w", env.Namespace, env.Name, err)
	}
	env.ResourceVersion = obj.ResourceVersion
	if env.Annotations == nil {
		env.Annotations = map[string]string{}
	}
	delete(env.Annotations, vmRebuildStartedAnnotation)
	delete(env.Annotations, vmRebuildFromNodeAnnotation)
	delete(env.Annotations, vmRebuildFromHostnameAnnotation)
	if startedAt != "" {
		env.Annotations[vmRebuildStartedAnnotation] = startedAt
		env.Annotations[vmRebuildFromNodeAnnotation] = fromNode
		if fromHostname != "" {
			env.Annotations[vmRebuildFromHostnameAnnotation] = fromHostname
		}
	}
	return nil
}

// emitVMRebuildOutcome raises the Warning events for a completed rebuild or a
// timed-out one, once the status write has stored the transition.
func (r *VMEnvironmentReconciler) emitVMRebuildOutcome(env *aiv1alpha1.VMEnvironment, outcome vmRebuildOutcome) {
	if r.Recorder == nil {
		return
	}
	if outcome.rebuiltFrom != "" && outcome.rebuiltTo != "" {
		r.Recorder.Eventf(env, nil, corev1.EventTypeWarning, reasonVMRebuilt, reasonVMRebuilt,
			"VMEnvironment %s/%s rebuilt its guest on node %s after it was lost on node %s; guest memory was not preserved",
			env.Namespace, env.Name, outcome.rebuiltTo, outcome.rebuiltFrom)
	}
	if outcome.timeoutMessage != "" {
		r.Recorder.Eventf(env, nil, corev1.EventTypeWarning, reasonVMRebuildTimeout, reasonVMRebuildTimeout,
			"VMEnvironment %s/%s: %s", env.Namespace, env.Name, outcome.timeoutMessage)
	}
}
