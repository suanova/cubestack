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
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

// Reason and message strings the status writers share. They are named once
// because a condition, a phase and a disk state can carry the same token, and
// the same text also appears in the VMImage controller.
const (
	reasonPlatformNotReady = "PlatformNotReady"
	reasonReady            = "Ready"
	reasonNotSupported     = "NotSupported"
	// reasonImageNotAllowed is both a spec finding's reason and the system disk
	// state reported while it stands.
	reasonImageNotAllowed = "ImageNotAllowed"
	// vmiConditionReady is KubeVirt's own condition type on a VMI, not a
	// reason this operator writes.
	vmiConditionReady = "Ready"
	// vmiPhaseRunning is the phase KubeVirt reports for a guest that is up. It
	// is KubeVirt's token, not this operator's.
	vmiPhaseRunning = "Running"
	// vmDiskCloningMessage is what status.systemDisk says while the clone is
	// importing.
	vmDiskCloningMessage = "Cloning the system disk"
	// secretKind names the Secret kind in name-conflict probes.
	secretKind = "Secret"
	// The AssetsReady reasons for the credentials the spec references. Each is
	// self-healing: creating or correcting the Secret is what clears it.
	reasonAuthorizedKeysMissing = "AuthorizedKeysMissing"
	reasonPasswordSecretMissing = "PasswordSecretMissing"
	reasonPasswordInvalid       = "PasswordInvalid"
)

// vmAssetBlocker is an asset the spec references that a pass could not use. Its
// reason and message are the AssetsReady condition's, and the phase's while the
// environment is meant to be running.
type vmAssetBlocker struct {
	reason  string
	message string
}

// vmRuntimeState is everything the phase derivation needs to know about the
// objects below the environment, gathered in one pass.
type vmRuntimeState struct {
	// vmi is the running instance, nil when KubeVirt has none.
	vmi *unstructured.Unstructured
	// storagePhase is Importing, Ready or Failed, and storageMessage carries
	// the importer's own detail on a failure.
	storagePhase   string
	storageMessage string
	// platformPending and platformFatal split a failed preflight into the
	// "wait for an install" and the "nothing will change by waiting" cases.
	platformPending bool
	platformFatal   bool
	// assetsBlocked is the Secret the spec references but the pass could not
	// use; the environment waits for the user to create or correct it.
	assetsBlocked *vmAssetBlocker
	// guestAgentExpected is the image's own declaration; it decides whether
	// GuestReady can rely on the agent's connection.
	guestAgentExpected bool
	bootTimeout        time.Duration
	now                time.Time
}

// deriveVMPhase computes the phase from the desired state and the objects
// below it, in priority order, taking the first rule that matches. It is a
// function of this pass alone: the previous phase never enters the decision.
func deriveVMPhase(env *aiv1alpha1.VMEnvironment, st vmRuntimeState) (aiv1alpha1.VMPhaseName, string, string) {
	if env.DeletionTimestamp != nil {
		return aiv1alpha1.VMPhaseTerminating, "Deleting", "The environment is being deleted"
	}
	if !env.Spec.Running {
		return aiv1alpha1.VMPhaseStopped, "Stopped", "The environment is stopped"
	}
	if st.platformFatal {
		return aiv1alpha1.VMPhaseFailed, "StorageUnavailable", "The platform's storage class is not available"
	}
	if st.platformPending {
		return aiv1alpha1.VMPhasePending, reasonPlatformNotReady, "The virtualization platform is not ready"
	}
	if st.storagePhase == diskPhaseFailed {
		message := st.storageMessage
		if message == "" {
			message = "the system disk could not be populated"
		}
		return aiv1alpha1.VMPhaseFailed, "ImportFailed", message
	}
	if st.storagePhase != diskPhaseReady {
		return aiv1alpha1.VMPhasePending, diskPhaseImporting, "The system disk is being prepared"
	}
	if st.assetsBlocked != nil {
		return aiv1alpha1.VMPhasePending, st.assetsBlocked.reason, st.assetsBlocked.message
	}

	if st.vmi == nil {
		return aiv1alpha1.VMPhasePending, "Starting", "The guest is being created"
	}
	if paused, reason, message := vmiCondition(st.vmi, "Paused"); paused {
		return aiv1alpha1.VMPhaseFailed, "VMPaused", nonEmpty(message, nonEmpty(reason, "The guest is paused"))
	}
	switch vmiPhase(st.vmi) {
	case vmiPhaseRunning:
		if st.guestAgentExpected && !vmiConditionTrue(st.vmi, "AgentConnected") && vmBootTimedOut(st.vmi, st.now, st.bootTimeout) {
			return aiv1alpha1.VMPhaseFailed, "GuestBootTimeout",
				fmt.Sprintf("The guest agent did not connect within %s", st.bootTimeout)
		}
		return aiv1alpha1.VMPhaseRunning, reasonRunning, "The guest is running"
	case "Failed":
		_, reason, message := vmiCondition(st.vmi, vmiConditionReady)
		return aiv1alpha1.VMPhaseFailed, nonEmpty(reason, "VMIError"), nonEmpty(message, "The guest failed")
	case "Succeeded":
		// The VMI is gone while the VM is still meant to run: KubeVirt is
		// about to recreate it.
		return aiv1alpha1.VMPhasePending, "Restarting", "The guest instance is being recreated"
	default:
		return aiv1alpha1.VMPhasePending, "Scheduling", "The guest is being scheduled"
	}
}

// setVMPhase records a phase, keeping the transition time when the phase has
// not changed.
func setVMPhase(status *aiv1alpha1.VMEnvironmentStatus, phase aiv1alpha1.VMPhaseName, reason, message string) {
	if status.Phase != nil && status.Phase.Name == phase {
		status.Phase.Reason = reason
		status.Phase.Message = message
		return
	}
	now := metav1.Now()
	status.Phase = &aiv1alpha1.VMPhase{
		Name:               phase,
		LastTransitionTime: &now,
		Reason:             reason,
		Message:            message,
	}
}

// setVMCondition sets one condition; a nil message means the condition carries
// no detail.
func setVMCondition(conditions *[]metav1.Condition, conditionType aiv1alpha1.ConditionType, ok bool, reason, message string) {
	status := metav1.ConditionTrue
	if !ok {
		status = metav1.ConditionFalse
	}
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type: conditionType, Status: status, Reason: reason, Message: message,
	})
}

// setVMReadyCondition aggregates the conditions the design requires for
// Ready=True: the phase is Running and every prerequisite is satisfied. The
// console condition is not part of this story; it joins the list with the
// console proxy.
func setVMReadyCondition(status *aiv1alpha1.VMEnvironmentStatus, phase aiv1alpha1.VMPhaseName) {
	if phase != aiv1alpha1.VMPhaseRunning {
		reason, message := "NotRunning", "The guest is not running"
		if status.Phase != nil && status.Phase.Reason != "" {
			reason = status.Phase.Reason
			message = status.Phase.Message
		}
		setVMCondition(&status.Conditions, aiv1alpha1.ConditionReady, false, reason, message)
		return
	}
	for _, conditionType := range []aiv1alpha1.ConditionType{
		aiv1alpha1.ConditionPlatformReady,
		aiv1alpha1.ConditionAssetsReady,
		aiv1alpha1.ConditionStorageReady,
		aiv1alpha1.ConditionGuestReady,
		aiv1alpha1.ConditionRouteReady,
	} {
		condition := meta.FindStatusCondition(status.Conditions, conditionType)
		if condition == nil {
			setVMCondition(&status.Conditions, aiv1alpha1.ConditionReady, false, conditionType+"Unknown",
				fmt.Sprintf("%s has not been determined yet", conditionType))
			return
		}
		if condition.Status != metav1.ConditionTrue {
			setVMCondition(&status.Conditions, aiv1alpha1.ConditionReady, false, condition.Reason, condition.Message)
			return
		}
	}
	setVMCondition(&status.Conditions, aiv1alpha1.ConditionReady, true, reasonReady, "The environment is ready")
}

// vmEndpoints publishes the environment's access addresses. A stopped
// environment publishes none: an address is a promise that something answers.
func vmEndpoints(env *aiv1alpha1.VMEnvironment, phase aiv1alpha1.VMPhaseName, address string, listenerPort int32) []aiv1alpha1.Endpoint {
	if phase != aiv1alpha1.VMPhaseRunning || address == "" || !vmSSHEnabled(env) {
		return nil
	}
	return []aiv1alpha1.Endpoint{{
		Name:         sshPortName,
		Address:      address,
		ListenerPort: listenerPort,
	}}
}

// vmiPhase is the VMI's status.phase, "" when it has not reported one yet.
func vmiPhase(vmi *unstructured.Unstructured) string {
	phase, _, _ := unstructured.NestedString(vmi.Object, "status", "phase")
	return phase
}

// vmiNode is the node the guest runs on.
func vmiNode(vmi *unstructured.Unstructured) string {
	node, _, _ := unstructured.NestedString(vmi.Object, "status", "nodeName")
	return node
}

// vmiCondition reads one condition from the VMI's status. The bool is whether
// the condition is True; reason and message are the condition's own.
func vmiCondition(vmi *unstructured.Unstructured, conditionType string) (bool, string, string) {
	conditions, _, _ := unstructured.NestedSlice(vmi.Object, "status", "conditions")
	for _, raw := range conditions {
		condition, ok := raw.(map[string]any)
		if !ok || condition["type"] != conditionType {
			continue
		}
		reason, _ := condition["reason"].(string)
		message, _ := condition["message"].(string)
		return condition["status"] == string(metav1.ConditionTrue), reason, message
	}
	return false, "", ""
}

func vmiConditionTrue(vmi *unstructured.Unstructured, conditionType string) bool {
	ok, _, _ := vmiCondition(vmi, conditionType)
	return ok
}

// vmBootTimedOut reports whether the guest has been up past the boot timeout
// without its agent connecting. KubeVirt stamps each phase change into
// status.phaseTransitionTimestamps; the latest Running entry is when this guest
// started.
func vmBootTimedOut(vmi *unstructured.Unstructured, now time.Time, timeout time.Duration) bool {
	transitions, _, _ := unstructured.NestedSlice(vmi.Object, statusField, "phaseTransitionTimestamps")
	var startedAt time.Time
	for _, raw := range transitions {
		transition, ok := raw.(map[string]any)
		if !ok || transition[phaseField] != vmiPhaseRunning {
			continue
		}
		stamp, _ := transition["phaseTransitionTimestamp"].(string)
		if started, err := time.Parse(time.RFC3339, stamp); err == nil {
			startedAt = started
		}
	}
	if startedAt.IsZero() {
		return false
	}
	return now.Sub(startedAt) > timeout
}

// vmiAgentConnected is the guest agent's condition, defaulting to false when the
// VMI has not reported it.
func vmiAgentConnected(vmi *unstructured.Unstructured) bool {
	return vmi != nil && vmiConditionTrue(vmi, "AgentConnected")
}

func nonEmpty(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}
