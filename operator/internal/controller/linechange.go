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
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
	"github.com/suanova/cubestack/internal/renderer"
)

// applyGate constrains one apply pass during a line-change sequence.
type applyGate struct {
	// onlyRole, when set, restricts workload applies to that role.
	onlyRole string
	// replicas overrides a role's desired replicas (the endpoint during
	// Draining/Upgrading).
	replicas map[string]int64
}

// lineBaseline describes the GPU workloads already present for a PD service
// whose appliedEngineVersion baseline is empty (design §5.6, §7.1). present is
// true when any GPU role has a workload object or a non-terminal Pod; line is
// the engine build line they resolve to, or "" when they disagree or cannot be
// resolved.
type lineBaseline struct {
	present bool
	line    string
}

// nextLineChange decides whether this reconcile enters or continues a PD
// line-change sequence (design §7.1). A recorded applied line is compared with
// the resolved line; an empty applied line uses the live baseline so a
// pre-upgrade service with running workloads is not mistaken for a first
// apply. While a sequence is active it survives a lost PD classification or an
// unresolved line, and TargetLine follows the current resolution when there is
// one, so a profileRef rollback retargets the same sequence.
func nextLineChange(isvc *aiv1alpha1.InferenceService, pd bool, line string, live lineBaseline) *aiv1alpha1.RolloutStatus {
	if current := isvc.Status.Rollout; current != nil {
		next := *current
		// A line change arriving while the router is being restored must drain
		// again: applying the new backends with the router up would serve both
		// lines. Draining/Upgrading already hold the router at zero, so there a
		// retarget simply updates the target.
		if line != "" {
			if current.Phase == aiv1alpha1.RolloutPhaseRestoring && line != current.TargetLine {
				next.Phase = aiv1alpha1.RolloutPhaseDraining
				next.StartedAt = metav1.Now()
			}
			next.TargetLine = line
		}
		return &next
	}
	if !pd || line == "" {
		return nil
	}
	applied := isvc.Status.AppliedEngineVersion
	switch applied {
	case "":
		// No recorded baseline: a first create has no workloads to protect,
		// and an existing live set already on the target line can be applied
		// normally (the baseline is seeded on success). Anything else must
		// drain before backends move to the new line.
		if !live.present || live.line == line {
			return nil
		}
	case line:
		return nil
	}
	return &aiv1alpha1.RolloutStatus{
		Phase:      aiv1alpha1.RolloutPhaseDraining,
		TargetLine: line,
		StartedAt:  metav1.Now(),
	}
}

// advanceLineChange moves a sequence to its next phase from the observed role
// statuses, target-template readiness, what the apply pass changed, the
// endpoint Pod count, the endpoint workload's acknowledged zero scale, and
// retired-role Pod count. The transitions are the gates of design §7.1:
// Draining waits until the endpoint workload has observed its zero scale, has
// no ready replicas and no non-terminal Pods (including terminating Pods), and
// no retired-role Pod remains; Upgrading until the same endpoint proof holds
// and every backend role has adopted its target template and is ready and was
// not updated this pass; and Restoring until no retired-role Pod remains and
// every role (including the endpoint) has adopted its target template, is
// ready, and the endpoint was not just scaled. It returns nil when the sequence
// is complete.
func advanceLineChange(current *aiv1alpha1.RolloutStatus, roles []aiv1alpha1.RoleStatus, updated, targetReady map[string]bool, endpointPods int, endpointDrained bool, retiredPods int, endpointRole string) *aiv1alpha1.RolloutStatus {
	if current == nil {
		return nil
	}
	next := *current
	switch current.Phase {
	case aiv1alpha1.RolloutPhaseDraining:
		for _, role := range roles {
			if role.Name != endpointRole {
				continue
			}
			if role.Replicas == 0 && role.ReadyReplicas == 0 && endpointPods == 0 && endpointDrained && retiredPods == 0 {
				next.Phase = aiv1alpha1.RolloutPhaseUpgrading
				return &next
			}
		}
		return &next
	case aiv1alpha1.RolloutPhaseUpgrading:
		if endpointPods != 0 || !endpointDrained || retiredPods != 0 {
			return &next
		}
		for _, role := range roles {
			if role.Name == endpointRole {
				continue
			}
			if !targetReady[role.Name] || updated[role.Name] {
				return &next
			}
		}
		next.Phase = aiv1alpha1.RolloutPhaseRestoring
		return &next
	case aiv1alpha1.RolloutPhaseRestoring:
		if updated[endpointRole] || retiredPods != 0 {
			return &next
		}
		for _, role := range roles {
			if !targetReady[role.Name] {
				return &next
			}
		}
		return nil
	default:
		return &next
	}
}

// lineChangeGate derives the apply restriction of the current phase: Draining
// applies only the endpoint at zero replicas, Upgrading applies every role but
// holds the endpoint at zero, and Restoring (or no sequence) applies the
// rendered replicas unchanged.
func lineChangeGate(status *aiv1alpha1.RolloutStatus, endpointRole string) *applyGate {
	if status == nil {
		return nil
	}
	switch status.Phase {
	case aiv1alpha1.RolloutPhaseDraining:
		return &applyGate{onlyRole: endpointRole, replicas: map[string]int64{endpointRole: 0}}
	case aiv1alpha1.RolloutPhaseUpgrading:
		return &applyGate{replicas: map[string]int64{endpointRole: 0}}
	default:
		return nil
	}
}

// prepareLineChange starts or continues the service's line-change sequence
// from the current resolution and returns the apply gate of the resulting
// phase. It is the only writer of status.rollout before the apply pass.
func prepareLineChange(isvc, desired *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, line string, live lineBaseline) *applyGate {
	desired.Status.Rollout = nextLineChange(isvc, profileHasPDRoles(profile), line, live)
	return lineChangeGate(desired.Status.Rollout, profile.Spec.Endpoint.Role)
}

// prepareLineChangeForReconcile inspects the live baseline when an applied
// line must be recovered, then starts or continues the sequence and returns
// its apply gate. An active Restoring hold releases the endpoint only after
// the backends pass adoption and readiness on this pass; a successfully
// rendered replacement whose backend templates changed while the shared line
// is unknown re-enters Draining before any workload is written.
func (r *InferenceServiceReconciler) prepareLineChangeForReconcile(ctx context.Context, isvc, desired *aiv1alpha1.InferenceService, resolved *resolveResult, rendered *renderer.Result) (*applyGate, error) {
	var live lineBaseline
	if isvc.Status.Rollout == nil && isvc.Status.AppliedEngineVersion == "" &&
		profileHasPDRoles(resolved.profile) && resolved.line != "" {
		var err error
		live, err = r.inspectLiveLine(ctx, isvc, resolved.profile, resolved.catalog)
		if err != nil {
			return nil, err
		}
	}
	gate := prepareLineChange(isvc, desired, resolved.profile, resolved.line, live)
	rollout := desired.Status.Rollout
	if rollout == nil {
		return gate, nil
	}
	endpointRole := resolved.profile.Spec.Endpoint.Role
	switch rollout.Phase {
	case aiv1alpha1.RolloutPhaseRestoring:
		if resolved.line == "" {
			changed, err := r.backendTemplatesChanged(ctx, isvc, resolved, rendered)
			if err != nil {
				return nil, err
			}
			if changed {
				rollout.Phase = aiv1alpha1.RolloutPhaseDraining
				rollout.StartedAt = metav1.Now()
				return lineChangeGate(rollout, endpointRole), nil
			}
		}
		ready, err := r.backendsTargetReady(ctx, isvc, resolved, rendered, rollout.TargetLine)
		if err != nil {
			return nil, err
		}
		retired, err := r.retiredRolePodCount(ctx, isvc, resolved.profile)
		if err != nil {
			return nil, err
		}
		if !ready || retired > 0 {
			return &applyGate{replicas: map[string]int64{endpointRole: 0}}, nil
		}
	case aiv1alpha1.RolloutPhaseUpgrading:
		// A late endpoint Pod (or a retired endpoint role's Pod) means the
		// drain proof lapsed: scale the endpoint down and defer backend
		// updates until the Pods are gone.
		endpointPods, err := r.activeRolePodCount(ctx, isvc, endpointRole)
		if err != nil {
			return nil, err
		}
		retired, err := r.retiredRolePodCount(ctx, isvc, resolved.profile)
		if err != nil {
			return nil, err
		}
		if endpointPods > 0 || retired > 0 {
			return &applyGate{onlyRole: endpointRole, replicas: map[string]int64{endpointRole: 0}}, nil
		}
	}
	return gate, nil
}

// inspectLiveLine inspects existing GPU workloads and Pods to recover the
// line a pre-upgrade PD service is actually running (design §5.6): the
// role Service engine-version label wins when present, otherwise the workload
// template image and every non-terminal Pod image are resolved through the
// catalog. Mixed images, disagreements between roles, or an unresolvable image
// all yield line "".
func (r *InferenceServiceReconciler) inspectLiveLine(ctx context.Context, isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, catalog *gpuCatalog) (lineBaseline, error) {
	var live lineBaseline
	lines := map[string]bool{}
	unresolved := false
	for i := range profile.Spec.Roles {
		role := &profile.Spec.Roles[i]
		if !roleRequestsGPU(role) {
			continue
		}
		workload, found, err := r.liveWorkload(ctx, isvc, role)
		if err != nil {
			return lineBaseline{}, err
		}
		pods, err := r.activeRolePods(ctx, isvc, role.Name)
		if err != nil {
			return lineBaseline{}, err
		}
		if !found && len(pods) == 0 {
			continue
		}
		live.present = true
		line, ok, err := r.liveRoleLine(ctx, isvc, role, workload, found, pods, catalog)
		if err != nil {
			return lineBaseline{}, err
		}
		if !ok {
			unresolved = true
			continue
		}
		lines[line] = true
	}
	if !live.present || unresolved || len(lines) != 1 {
		return live, nil
	}
	for line := range lines {
		live.line = line
	}
	return live, nil
}

// liveRoleLine resolves one GPU role's live line from its Service label (when
// present) or its workload template and non-terminal Pod images.
func (r *InferenceServiceReconciler) liveRoleLine(ctx context.Context, isvc *aiv1alpha1.InferenceService, role *aiv1alpha1.Role, workload client.Object, workloadExists bool, pods []corev1.Pod, catalog *gpuCatalog) (string, bool, error) {
	labelLine := ""
	if role.Service != nil {
		svc := &corev1.Service{}
		err := r.reader().Get(ctx, client.ObjectKey{Name: fmt.Sprintf("%s-%s", isvc.Name, role.Name), Namespace: isvc.Namespace}, svc)
		if err != nil && !apierrors.IsNotFound(err) {
			return "", false, err
		}
		if err == nil {
			labelLine = svc.Labels[engineVersionLabelKey]
		}
	}
	images := make([]string, 0, 1+len(pods))
	if workloadExists {
		if pt, ok := workloadPodTemplate(workload); ok {
			images = append(images, containerImage(pt.Spec.Containers))
		} else {
			images = append(images, "")
		}
	}
	for i := range pods {
		images = append(images, containerImage(pods[i].Spec.Containers))
	}
	if labelLine != "" {
		// The Service label is authoritative only when every observed image is
		// also verified to belong to that line: an unresolved image is an
		// uncertain baseline, and any different resolved line is a mixed
		// live state.
		for _, image := range images {
			line, ok := catalog.buildLineForImage(image)
			if !ok || line != labelLine {
				return "", false, nil
			}
		}
		return labelLine, true, nil
	}
	if len(images) == 0 {
		return "", false, nil
	}
	line := ""
	for _, image := range images {
		resolved, ok := catalog.buildLineForImage(image)
		if !ok {
			return "", false, nil
		}
		if line == "" {
			line = resolved
			continue
		}
		if line != resolved {
			return "", false, nil
		}
	}
	if line == "" {
		return "", false, nil
	}
	return line, true, nil
}

// liveWorkload reads one role's workload straight from the API server.
func (r *InferenceServiceReconciler) liveWorkload(ctx context.Context, isvc *aiv1alpha1.InferenceService, role *aiv1alpha1.Role) (client.Object, bool, error) {
	var obj client.Object
	switch role.Workload.Kind {
	case aiv1alpha1.WorkloadKindLeaderWorkerSet:
		obj = &leaderworkersetv1.LeaderWorkerSet{}
	default:
		obj = &appsv1.Deployment{}
	}
	err := r.reader().Get(ctx, client.ObjectKey{Name: fmt.Sprintf("%s-%s", isvc.Name, role.Name), Namespace: isvc.Namespace}, obj)
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return obj, true, nil
}

// activeRolePods lists the role's Pods that have not reached a terminal phase,
// including Pods with a deletion timestamp.
func (r *InferenceServiceReconciler) activeRolePods(ctx context.Context, isvc *aiv1alpha1.InferenceService, roleName string) ([]corev1.Pod, error) {
	var pods corev1.PodList
	if err := r.reader().List(ctx, &pods, client.InNamespace(isvc.Namespace), client.MatchingLabels{
		inferenceServiceLabelKey: isvc.Name,
		roleLabelKey:             roleName,
	}); err != nil {
		return nil, err
	}
	active := make([]corev1.Pod, 0, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		active = append(active, *pod)
	}
	return active, nil
}

// containerImage returns the main container image from a pod spec.
func containerImage(containers []corev1.Container) string {
	for i := range containers {
		if containers[i].Name == mainContainerName {
			return containers[i].Image
		}
	}
	if len(containers) > 0 {
		return containers[0].Image
	}
	return ""
}

// finishLineChange advances the sequence from the observed role statuses and
// target-template readiness, and records the applied line once the sequence
// completes or a PD service has fully applied outside a sequence. It clears the
// applied line after a completed transition to a non-PD profile. It returns a
// transient read error.
func (r *InferenceServiceReconciler) finishLineChange(ctx context.Context, isvc, desired *aiv1alpha1.InferenceService, resolved *resolveResult, rendered *renderer.Result, roles []aiv1alpha1.RoleStatus, updated map[string]bool, applied bool) error {
	profile := resolved.profile
	endpointRole := profile.Spec.Endpoint.Role
	if desired.Status.Rollout != nil {
		endpointPods, err := r.activeRolePodCount(ctx, isvc, endpointRole)
		if err != nil {
			return err
		}
		endpointDrained, err := r.endpointWorkloadScaledToZero(ctx, isvc, profileRoleByName(profile, endpointRole))
		if err != nil {
			return err
		}
		retiredPods, err := r.retiredRolePodCount(ctx, isvc, profile)
		if err != nil {
			return err
		}
		targetReady, err := r.targetReadyMap(ctx, isvc, resolved, rendered, desired.Status.Rollout.TargetLine)
		if err != nil {
			return err
		}
		advanced := advanceLineChange(desired.Status.Rollout, roles, updated, targetReady, endpointPods, endpointDrained, retiredPods, endpointRole)
		if advanced == nil {
			if profileHasPDRoles(profile) {
				desired.Status.AppliedEngineVersion = desired.Status.Rollout.TargetLine
			} else {
				desired.Status.AppliedEngineVersion = ""
			}
		}
		desired.Status.Rollout = advanced
		return nil
	}
	if !applied {
		return nil
	}
	if profileHasPDRoles(profile) {
		if resolved.line != "" {
			desired.Status.AppliedEngineVersion = resolved.line
		}
		return nil
	}
	desired.Status.AppliedEngineVersion = ""
	return nil
}

// targetReadyMap computes target-template adoption for every profile role. A
// GPU role whose rendered line is unknown or differs from the sequence's
// recorded target line is never ready, so a non-PD replacement cannot release
// the endpoint with incompatible backends.
func (r *InferenceServiceReconciler) targetReadyMap(ctx context.Context, isvc *aiv1alpha1.InferenceService, resolved *resolveResult, rendered *renderer.Result, targetLine string) (map[string]bool, error) {
	profile := resolved.profile
	renderedByName := make(map[string]*renderer.RenderedRole, len(rendered.Roles))
	for i := range rendered.Roles {
		renderedByName[rendered.Roles[i].Name] = &rendered.Roles[i]
	}
	multiModel := len(distinctModels(resolved.models)) > 1
	targetReady := make(map[string]bool, len(profile.Spec.Roles))
	for i := range profile.Spec.Roles {
		role := &profile.Spec.Roles[i]
		rr := renderedByName[role.Name]
		if rr == nil {
			targetReady[role.Name] = false
			continue
		}
		ready, err := r.roleTargetReady(ctx, isvc, profile, role, rr, rendered, resolved.models, multiModel, resolved.runtimes)
		if err != nil {
			return nil, err
		}
		if ready && roleRequestsGPU(role) {
			line := resolved.runtimes[role.Name].Line
			if targetLine == "" || line != targetLine {
				ready = false
			}
		}
		targetReady[role.Name] = ready
	}
	return targetReady, nil
}

// backendsTargetReady reports whether every non-endpoint role is ready for the
// endpoint to be released.
func (r *InferenceServiceReconciler) backendsTargetReady(ctx context.Context, isvc *aiv1alpha1.InferenceService, resolved *resolveResult, rendered *renderer.Result, targetLine string) (bool, error) {
	targetReady, err := r.targetReadyMap(ctx, isvc, resolved, rendered, targetLine)
	if err != nil {
		return false, err
	}
	endpointRole := resolved.profile.Spec.Endpoint.Role
	for i := range resolved.profile.Spec.Roles {
		name := resolved.profile.Spec.Roles[i].Name
		if name == endpointRole {
			continue
		}
		if !targetReady[name] {
			return false, nil
		}
	}
	return true, nil
}

// backendTemplatesChanged reports whether any non-endpoint role's rendered
// workload differs from its live workload.
func (r *InferenceServiceReconciler) backendTemplatesChanged(ctx context.Context, isvc *aiv1alpha1.InferenceService, resolved *resolveResult, rendered *renderer.Result) (bool, error) {
	profile := resolved.profile
	endpointRole := profile.Spec.Endpoint.Role
	renderedByName := make(map[string]*renderer.RenderedRole, len(rendered.Roles))
	for i := range rendered.Roles {
		renderedByName[rendered.Roles[i].Name] = &rendered.Roles[i]
	}
	multiModel := len(distinctModels(resolved.models)) > 1
	for i := range profile.Spec.Roles {
		role := &profile.Spec.Roles[i]
		if role.Name == endpointRole {
			continue
		}
		rr := renderedByName[role.Name]
		if rr == nil {
			continue
		}
		existing, found, err := r.liveWorkload(ctx, isvc, role)
		if err != nil {
			return false, err
		}
		if !found {
			return true, nil
		}
		desired := r.desiredWorkload(isvc, profile, role, rr, rendered, resolved.models, multiModel, resolved.runtimes)
		if existingHash(existing) != existingHash(desired) {
			return true, nil
		}
	}
	return false, nil
}

// profileRoleByName returns the named profile role, or nil when it is absent.
func profileRoleByName(profile *aiv1alpha1.InferenceRuntimeProfile, name string) *aiv1alpha1.Role {
	for i := range profile.Spec.Roles {
		if profile.Spec.Roles[i].Name == name {
			return &profile.Spec.Roles[i]
		}
	}
	return nil
}

// endpointWorkloadScaledToZero reports whether the endpoint workload has
// acknowledged its zero replica spec in status: the observed generation covers
// the scale write and the workload reports no live or ready replicas.
func (r *InferenceServiceReconciler) endpointWorkloadScaledToZero(ctx context.Context, isvc *aiv1alpha1.InferenceService, role *aiv1alpha1.Role) (bool, error) {
	if role == nil {
		return false, nil
	}
	existing, found, err := r.liveWorkload(ctx, isvc, role)
	if err != nil || !found {
		return false, err
	}
	if existingReplicas(existing) != 0 {
		return false, nil
	}
	switch w := existing.(type) {
	case *appsv1.Deployment:
		if w.Status.ObservedGeneration < w.Generation {
			return false, nil
		}
		if w.Status.Replicas != 0 || w.Status.ReadyReplicas != 0 {
			return false, nil
		}
		if w.Status.TerminatingReplicas != nil && *w.Status.TerminatingReplicas > 0 {
			return false, nil
		}
		return true, nil
	case *leaderworkersetv1.LeaderWorkerSet:
		if w.Status.ObservedGeneration < w.Generation {
			return false, nil
		}
		if w.Status.Replicas != 0 || w.Status.ReadyReplicas != 0 {
			return false, nil
		}
		return true, nil
	}
	return false, nil
}

// roleTargetReady reports whether the role's workload has adopted the target
// template and generation, has no terminating Pods, and is ready (including
// its PVC gate). It is the arbiter of the Upgrading and Restoring gates.
func (r *InferenceServiceReconciler) roleTargetReady(ctx context.Context, isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, role *aiv1alpha1.Role, rr *renderer.RenderedRole, rendered *renderer.Result, models map[string]*aiv1alpha1.ModelVersion, multiModel bool, runtimes map[string]renderer.RoleRuntime) (bool, error) {
	existing, found, err := r.liveWorkload(ctx, isvc, role)
	if err != nil || !found {
		return false, err
	}
	desired := r.desiredWorkload(isvc, profile, role, rr, rendered, models, multiModel, runtimes)
	if hash := existingHash(existing); hash == "" || hash != existingHash(desired) {
		return false, nil
	}
	adopted, err := r.workloadAdoptedWithPods(ctx, isvc, existing, role.Name, rr.Replicas)
	if err != nil {
		return false, err
	}
	if !adopted {
		return false, nil
	}
	return r.roleReady(ctx, isvc, role, rr.Replicas, models[role.Name], multiModel)
}

// workloadAdoptedWithPods checks adoption against the workload status and
// rejects any non-terminal Pod of the role that still carries a deletion
// timestamp, covering both Deployment and LeaderWorkerSet.
func (r *InferenceServiceReconciler) workloadAdoptedWithPods(ctx context.Context, isvc *aiv1alpha1.InferenceService, obj client.Object, roleName string, replicas int64) (bool, error) {
	if !workloadAdopted(obj, replicas) {
		return false, nil
	}
	pods, err := r.activeRolePods(ctx, isvc, roleName)
	if err != nil {
		return false, err
	}
	for i := range pods {
		if pods[i].DeletionTimestamp != nil {
			return false, nil
		}
	}
	return true, nil
}

// activeRolePodCount counts a role's non-terminal Pods, including terminating
// ones.
func (r *InferenceServiceReconciler) activeRolePodCount(ctx context.Context, isvc *aiv1alpha1.InferenceService, roleName string) (int, error) {
	pods, err := r.activeRolePods(ctx, isvc, roleName)
	if err != nil {
		return 0, err
	}
	return len(pods), nil
}

// activeServicePods lists every non-terminal Pod carrying the service label.
func (r *InferenceServiceReconciler) activeServicePods(ctx context.Context, isvc *aiv1alpha1.InferenceService) ([]corev1.Pod, error) {
	var pods corev1.PodList
	if err := r.reader().List(ctx, &pods, client.InNamespace(isvc.Namespace), client.MatchingLabels{
		inferenceServiceLabelKey: isvc.Name,
	}); err != nil {
		return nil, err
	}
	active := make([]corev1.Pod, 0, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		active = append(active, *pod)
	}
	return active, nil
}

// retiredRolePodCount counts non-terminal Pods whose role is no longer part of
// the current profile — e.g. an endpoint role from before a profile switch.
func (r *InferenceServiceReconciler) retiredRolePodCount(ctx context.Context, isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile) (int, error) {
	pods, err := r.activeServicePods(ctx, isvc)
	if err != nil {
		return 0, err
	}
	current := make(map[string]bool, len(profile.Spec.Roles))
	for i := range profile.Spec.Roles {
		current[profile.Spec.Roles[i].Name] = true
	}
	retired := 0
	for i := range pods {
		if !current[pods[i].Labels[roleLabelKey]] {
			retired++
		}
	}
	return retired, nil
}

// workloadAdopted reports whether the workload has fully rolled to its current
// generation: the status observed it, every desired replica is updated and
// ready, no surplus pod remains, and no Pod is terminating. The surplus check
// is what proves the old generation exited: with maxSurge > 0 the new pod is
// counted as updated and ready while the old one is still running, so
// UpdatedReplicas/ReadyReplicas alone can be satisfied by a mixed set.
func workloadAdopted(obj client.Object, replicas int64) bool {
	switch w := obj.(type) {
	case *appsv1.Deployment:
		if w.Status.TerminatingReplicas != nil && *w.Status.TerminatingReplicas > 0 {
			return false
		}
		return w.Status.ObservedGeneration >= w.Generation &&
			int64(w.Status.Replicas) <= replicas &&
			int64(w.Status.UpdatedReplicas) >= replicas && int64(w.Status.ReadyReplicas) >= replicas
	case *leaderworkersetv1.LeaderWorkerSet:
		return w.Status.ObservedGeneration >= w.Generation &&
			int64(w.Status.Replicas) <= replicas &&
			int64(w.Status.UpdatedReplicas) >= replicas && int64(w.Status.ReadyReplicas) >= replicas
	}
	return false
}

// setReconcileConditions writes either the line-change conditions or the
// normal Ready/Progressing aggregates. Choosing before writing keeps an active
// rollout from flipping LastTransitionTime on every reconcile.
func setReconcileConditions(desired *aiv1alpha1.InferenceService, roles []aiv1alpha1.RoleStatus, progressing ProgressingReason, problems map[string]*workloadPodProblem) {
	if desired.Status.Rollout != nil {
		setLineChangeConditions(desired, problems)
		return
	}
	setReadyCondition(&desired.Status.Conditions, roles, problems)
	setProgressingCondition(&desired.Status.Conditions, roles, progressing)
}

// setLineChangeConditions reports an active sequence: the service is down by
// design until Restore, so Ready is False with PDLineChange (or
// PDLineChangeFailed once pods report problems) and Progressing carries
// LineChange. It is a no-op without a sequence.
func setLineChangeConditions(desired *aiv1alpha1.InferenceService, problems map[string]*workloadPodProblem) {
	rollout := desired.Status.Rollout
	if rollout == nil {
		return
	}
	reason, message := "PDLineChange", fmt.Sprintf("Engine line change to %s is %s", rollout.TargetLine, rollout.Phase)
	if len(problems) > 0 {
		reason = "PDLineChangeFailed"
		roles := make([]string, 0, len(problems))
		for role := range problems {
			roles = append(roles, role)
		}
		slices.Sort(roles)
		for _, role := range roles {
			message += "; " + problems[role].String()
		}
	}
	meta.SetStatusCondition(&desired.Status.Conditions, metav1.Condition{
		Type: aiv1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: reason, Message: message,
	})
	meta.SetStatusCondition(&desired.Status.Conditions, metav1.Condition{
		Type: aiv1alpha1.ConditionProgressing, Status: metav1.ConditionTrue,
		Reason: string(ProgressingLineChange), Message: message,
	})
}

// markLineChangeFailed reports an apply failure during an active sequence as
// Ready=False/PDLineChangeFailed; without a sequence it does nothing.
func markLineChangeFailed(desired *aiv1alpha1.InferenceService, applyErr error) {
	if desired.Status.Rollout == nil {
		return
	}
	meta.SetStatusCondition(&desired.Status.Conditions, metav1.Condition{
		Type: aiv1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: "PDLineChangeFailed",
		Message: fmt.Sprintf("Engine line change to %s failed to apply: %v", desired.Status.Rollout.TargetLine, applyErr),
	})
}

// lineChangeRequeueAfter keeps an active sequence polled: phases advance from
// readiness and generation observations, and no owned object necessarily
// changes between them (a scaled-to-zero Deployment emits no further events).
func lineChangeRequeueAfter(current time.Duration, rollout *aiv1alpha1.RolloutStatus) time.Duration {
	if rollout == nil {
		return current
	}
	if current == 0 || current > workloadNotReadyRequeueInterval {
		return workloadNotReadyRequeueInterval
	}
	return current
}
