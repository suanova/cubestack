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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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
