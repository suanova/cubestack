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
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

// applyGate constrains one apply pass during a line-change sequence.
type applyGate struct {
	// onlyRole, when set, restricts workload applies to that role.
	onlyRole string
	// replicas overrides a role's desired replicas (the endpoint during
	// Draining/Upgrading).
	replicas map[string]int64
}

// nextLineChange decides whether this reconcile enters or continues a PD
// line-change sequence (design §7.1). It triggers only once the service has a
// recorded applied line and the resolved line differs from it; an empty
// applied line means the service has never been applied and a first apply must
// not drain. While a sequence is active, TargetLine follows the current
// resolution, so a profileRef rollback retargets the same sequence.
func nextLineChange(isvc *aiv1alpha1.InferenceService, pd bool, line string) *aiv1alpha1.RolloutStatus {
	if !pd || line == "" {
		return nil
	}
	if current := isvc.Status.Rollout; current != nil {
		next := *current
		// A line change arriving while the router is being restored must drain
		// again: applying the new backends with the router up would serve both
		// lines. Draining/Upgrading already hold the router at zero, so there a
		// retarget simply updates the target.
		if current.Phase == aiv1alpha1.RolloutPhaseRestoring && line != current.TargetLine {
			next.Phase = aiv1alpha1.RolloutPhaseDraining
			next.StartedAt = metav1.Now()
		}
		next.TargetLine = line
		return &next
	}
	applied := isvc.Status.AppliedEngineVersion
	if applied == "" || applied == line {
		return nil
	}
	return &aiv1alpha1.RolloutStatus{
		Phase:      aiv1alpha1.RolloutPhaseDraining,
		TargetLine: line,
		StartedAt:  metav1.Now(),
	}
}

// advanceLineChange moves a sequence to its next phase from the observed role
// statuses and what the apply pass changed. The transitions are the gates of
// design §7.1: Draining waits until the endpoint has no replicas left,
// Upgrading until every backend role is ready and was not updated this pass
// (so its old generation has exited), and Restoring until every role is ready
// and the endpoint was not just scaled. It returns nil when the sequence is
// complete.
func advanceLineChange(current *aiv1alpha1.RolloutStatus, roles []aiv1alpha1.RoleStatus, updated map[string]bool, endpointRole string) *aiv1alpha1.RolloutStatus {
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
			if role.Replicas == 0 && role.ReadyReplicas == 0 {
				next.Phase = aiv1alpha1.RolloutPhaseUpgrading
				return &next
			}
		}
		return &next
	case aiv1alpha1.RolloutPhaseUpgrading:
		for _, role := range roles {
			if role.Name == endpointRole {
				continue
			}
			if !role.Ready || updated[role.Name] {
				return &next
			}
		}
		next.Phase = aiv1alpha1.RolloutPhaseRestoring
		return &next
	case aiv1alpha1.RolloutPhaseRestoring:
		if updated[endpointRole] {
			return &next
		}
		for _, role := range roles {
			if !role.Ready {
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
func prepareLineChange(isvc, desired *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, line string) *applyGate {
	desired.Status.Rollout = nextLineChange(isvc, profileHasPDRoles(profile), line)
	return lineChangeGate(desired.Status.Rollout, profile.Spec.Endpoint.Role)
}

// finishLineChange advances the sequence from the observed role statuses and
// records the applied line once the sequence completes or a PD service has
// fully applied outside a sequence. It returns a transient read error.
func (r *InferenceServiceReconciler) finishLineChange(ctx context.Context, isvc, desired *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, roles []aiv1alpha1.RoleStatus, updated map[string]bool, applied bool, line string) error {
	endpointRole := profile.Spec.Endpoint.Role
	if desired.Status.Rollout != nil {
		// Both phases must see backends that actually adopted the current
		// generation: Upgrading before the router may be restored, and
		// Restoring so a stale ready count cannot complete the sequence.
		switch desired.Status.Rollout.Phase {
		case aiv1alpha1.RolloutPhaseUpgrading, aiv1alpha1.RolloutPhaseRestoring:
			marked, err := r.markUnconvergedBackends(ctx, isvc, profile, roles, endpointRole)
			if err != nil {
				return err
			}
			roles = marked
		}
	}
	if desired.Status.Rollout != nil {
		advanced := advanceLineChange(desired.Status.Rollout, roles, updated, endpointRole)
		if advanced == nil {
			desired.Status.AppliedEngineVersion = desired.Status.Rollout.TargetLine
		}
		desired.Status.Rollout = advanced
		return nil
	}
	if applied && line != "" && profileHasPDRoles(profile) {
		desired.Status.AppliedEngineVersion = line
	}
	return nil
}

// markUnconvergedBackends clears Ready on every backend role whose workload
// has not fully adopted the desired generation. The Upgrading gate must wait
// for the old generation to exit (design §7.1), and readyReplicas alone cannot
// prove that: a rolling Deployment keeps its ready count satisfied while it
// replaces pods one by one.
func (r *InferenceServiceReconciler) markUnconvergedBackends(ctx context.Context, isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, roles []aiv1alpha1.RoleStatus, endpointRole string) ([]aiv1alpha1.RoleStatus, error) {
	rolesByName := make(map[string]*aiv1alpha1.Role, len(profile.Spec.Roles))
	for i := range profile.Spec.Roles {
		rolesByName[profile.Spec.Roles[i].Name] = &profile.Spec.Roles[i]
	}
	for i := range roles {
		if roles[i].Name == endpointRole {
			continue
		}
		existing, err := r.getWorkload(ctx, isvc, rolesByName[roles[i].Name])
		if apierrors.IsNotFound(err) {
			roles[i].Ready = false
			continue
		}
		if err != nil {
			return nil, err
		}
		roles[i].Ready = roles[i].Ready && workloadAdopted(existing, roles[i].Replicas)
	}
	return roles, nil
}

// workloadAdopted reports whether the workload has fully rolled to its current
// generation: the status observed it, every desired replica is updated and
// ready, and no surplus pod remains. The surplus check is what proves the old
// generation exited: with maxSurge > 0 the new pod is counted as updated and
// ready while the old one is still running, so UpdatedReplicas/ReadyReplicas
// alone can be satisfied by a mixed set.
func workloadAdopted(obj client.Object, replicas int64) bool {
	switch w := obj.(type) {
	case *appsv1.Deployment:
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
		for _, problem := range problems {
			message += "; " + problem.String()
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
