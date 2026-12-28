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
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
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
	active    bool
	startedAt time.Time
	fromNode  string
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
		return result, vmRebuildOutcome{}, err
	}
	state := vmRebuildStateFrom(env)
	if r.vmRebuildSuppressed(env, desired, vm, vmi) {
		if state.active {
			if err := r.writeVMRebuildState(ctx, env, "", ""); err != nil {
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
	if !vmRebuildCandidate(env, node) || vmRebuildMigrationSupersedes(env, vmi) {
		return result, vmRebuildOutcome{}, nil
	}
	if node != "" {
		// KubeVirt recreated the instance on another node before this pass saw
		// the gap: the rebuild is already complete.
		desired.Status.Node = node
		return result, vmRebuildOutcome{rebuiltFrom: env.Status.Node, rebuiltTo: node}, nil
	}
	started := now.UTC().Truncate(time.Second)
	if err := r.writeVMRebuildState(ctx, env, started.Format(time.RFC3339), env.Status.Node); err != nil {
		return result, vmRebuildOutcome{}, err
	}
	desired.Status.Node = ""
	state := vmRebuildState{active: true, startedAt: started, fromNode: env.Status.Node}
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
		return result, vmRebuildOutcome{rebuiltFrom: from, rebuiltTo: node, clearRebuildState: true}, nil
	}
	desired.Status.Node = ""
	lostNode := state.fromNode
	if lostNode == "" {
		lostNode = env.Status.Node
	}
	problem, err := r.vmRebuildSystemDiskProblem(ctx, env, lostNode)
	if err != nil {
		return result, vmRebuildOutcome{}, err
	}
	if problem != "" {
		setVMRebuildStorageUnavailable(desired, env.Status.Phase, problem)
	}
	var outcome vmRebuildOutcome
	if problem == "" && desired.Status.Phase != nil &&
		desired.Status.Phase.Name != aiv1alpha1.VMPhaseStopped &&
		desired.Status.Phase.Name != aiv1alpha1.VMPhaseTerminating &&
		now.Sub(state.startedAt) >= cfg.RebuildTimeout {
		message := vmRebuildTimeoutMessage(cfg.RebuildTimeout, desired.Status.Phase)
		alreadyTimedOut := env.Status.Phase != nil && env.Status.Phase.Name == aiv1alpha1.VMPhaseFailed &&
			env.Status.Phase.Reason == reasonVMRebuildTimeout
		setVMRebuildTimeout(&desired.Status, env.Status.Phase, message)
		desired.Status.Endpoints = nil
		setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhaseFailed)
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
	vm, vmi *unstructured.Unstructured,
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
	return vmRebuildMigrationSupersedes(env, vmi)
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
// evidence; a node-failure rebuild leaves both absent.
func vmRebuildMigrationSupersedes(env *aiv1alpha1.VMEnvironment, vmi *unstructured.Unstructured) bool {
	if migration := env.Status.Migration; migration != nil {
		switch migration.State {
		case reasonPending, reasonRunning:
			return true
		case vmMigrationSucceeded:
			if vmi != nil && migration.TargetNode != "" && vmiNode(vmi) == migration.TargetNode {
				return true
			}
		}
	}
	if vmi == nil {
		return false
	}
	state, found, _ := unstructured.NestedMap(vmi.Object, statusField, "migrationState")
	return found && len(state) > 0
}

// vmRebuildSystemDiskProblem reports why the system disk cannot be mounted on
// a new node, or "" when it can. A volume bound to one node (local-path,
// hostPath, or node-affinity PV) cannot follow the guest; a claim with no
// VolumeName yet is left to the ordinary storage gate.
func (r *VMEnvironmentReconciler) vmRebuildSystemDiskProblem(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	lostNode string,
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
	var nodes corev1.NodeList
	if pv.Spec.Local == nil && pv.Spec.HostPath == nil && pv.Spec.NodeAffinity != nil && pv.Spec.NodeAffinity.Required != nil {
		if err := reader.List(ctx, &nodes); err != nil {
			return "", err
		}
	}
	if vmPersistentVolumeNodeBound(pv, nodes.Items, lostNode) {
		return fmt.Sprintf("The system disk's PersistentVolume %q is bound to a node and cannot be mounted on another node after a node failure", pv.Name), nil
	}
	return "", nil
}

// vmPersistentVolumeNodeBound reports whether the volume is tied to the lost
// node, so it cannot mount elsewhere. Local and hostPath volumes live on one
// node. A required node affinity is only a binding when no node other than the
// lost one matches it; a selector covering several nodes still permits a
// rebuild onto another matching node.
func vmPersistentVolumeNodeBound(pv *corev1.PersistentVolume, nodes []corev1.Node, lostNode string) bool {
	if pv.Spec.Local != nil || pv.Spec.HostPath != nil {
		return true
	}
	if pv.Spec.NodeAffinity == nil || pv.Spec.NodeAffinity.Required == nil {
		return false
	}
	for i := range nodes {
		node := &nodes[i]
		if node.Name == lostNode {
			continue
		}
		if vmNodeMatchesNodeSelector(node, pv.Spec.NodeAffinity.Required) {
			return false
		}
	}
	return true
}

// vmNodeMatchesNodeSelector reports whether a node satisfies a node selector,
// following the scheduler's semantics: terms are ORed, and each term's
// expressions and fields are ANDed.
func vmNodeMatchesNodeSelector(node *corev1.Node, selector *corev1.NodeSelector) bool {
	for i := range selector.NodeSelectorTerms {
		if vmNodeMatchesNodeSelectorTerm(node, selector.NodeSelectorTerms[i]) {
			return true
		}
	}
	return false
}

func vmNodeMatchesNodeSelectorTerm(node *corev1.Node, term corev1.NodeSelectorTerm) bool {
	if len(term.MatchExpressions) == 0 && len(term.MatchFields) == 0 {
		return false
	}
	for i := range term.MatchExpressions {
		if !vmNodeLabelsMatchRequirement(labels.Set(node.Labels), term.MatchExpressions[i]) {
			return false
		}
	}
	for i := range term.MatchFields {
		if !vmNodeLabelsMatchRequirement(labels.Set{"metadata.name": node.Name}, term.MatchFields[i]) {
			return false
		}
	}
	return true
}

func vmNodeLabelsMatchRequirement(values labels.Set, requirement corev1.NodeSelectorRequirement) bool {
	op, ok := vmNodeSelectorSelectionOperator(requirement.Operator)
	if !ok {
		return false
	}
	req, err := labels.NewRequirement(requirement.Key, op, requirement.Values)
	if err != nil {
		return false
	}
	return req.Matches(values)
}

func vmNodeSelectorSelectionOperator(op corev1.NodeSelectorOperator) (selection.Operator, bool) {
	switch op {
	case corev1.NodeSelectorOpIn:
		return selection.In, true
	case corev1.NodeSelectorOpNotIn:
		return selection.NotIn, true
	case corev1.NodeSelectorOpExists:
		return selection.Exists, true
	case corev1.NodeSelectorOpDoesNotExist:
		return selection.DoesNotExist, true
	case corev1.NodeSelectorOpGt:
		return selection.GreaterThan, true
	case corev1.NodeSelectorOpLt:
		return selection.LessThan, true
	default:
		return "", false
	}
}

// setVMRebuildStorageUnavailable records a system disk that cannot follow its
// guest to another node. The stored failure is reused when unchanged, so a
// repeated pass does not renew its transition time.
func setVMRebuildStorageUnavailable(desired *aiv1alpha1.VMEnvironment, stored *aiv1alpha1.VMPhase, message string) {
	if stored != nil && stored.Name == aiv1alpha1.VMPhaseFailed && stored.Reason == reasonVMStorageUnavailable &&
		stored.Message == message {
		phase := *stored
		desired.Status.Phase = &phase
	} else {
		setVMPhase(&desired.Status, aiv1alpha1.VMPhaseFailed, reasonVMStorageUnavailable, message)
	}
	setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionStorageReady, false, reasonVMStorageUnavailable, message)
	setVMCondition(&desired.Status.Conditions, aiv1alpha1.ConditionRouteReady, false, "StorageNotReady", "No route can be published")
	desired.Status.Endpoints = nil
	setVMReadyCondition(&desired.Status, aiv1alpha1.VMPhaseFailed)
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
// is reused when it is already this timeout, so repeated passes do not renew
// LastTransitionTime.
func setVMRebuildTimeout(status *aiv1alpha1.VMEnvironmentStatus, stored *aiv1alpha1.VMPhase, message string) {
	if stored != nil && stored.Name == aiv1alpha1.VMPhaseFailed && stored.Reason == reasonVMRebuildTimeout &&
		stored.Message == message {
		phase := *stored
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
		active:    true,
		startedAt: startedAt,
		fromNode:  env.Annotations[vmRebuildFromNodeAnnotation],
	}
}

// writeVMRebuildState writes or clears the rebuild annotations with a merge
// patch that touches nothing else on the object. A null value deletes the key.
func (r *VMEnvironmentReconciler) writeVMRebuildState(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	startedAt, fromNode string,
) error {
	var startedValue, fromValue any
	if startedAt != "" {
		startedValue = startedAt
		fromValue = fromNode
	}
	body, err := json.Marshal(map[string]any{metadataField: map[string]any{
		annotationsField: map[string]any{
			vmRebuildStartedAnnotation:  startedValue,
			vmRebuildFromNodeAnnotation: fromValue,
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
	if startedAt != "" {
		env.Annotations[vmRebuildStartedAnnotation] = startedAt
		env.Annotations[vmRebuildFromNodeAnnotation] = fromNode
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
