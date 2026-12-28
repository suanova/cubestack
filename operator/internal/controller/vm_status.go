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
	"net"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

// Reason and message strings the status writers share. They are named once
// because a condition, a phase and a disk state can carry the same token, and
// the same text also appears in the VMImage controller.
const (
	reasonPlatformNotReady     = "PlatformNotReady"
	reasonReady                = "Ready"
	reasonNotSupported         = "NotSupported"
	reasonRdmaTypeNotSupported = "RdmaTypeNotSupported"
	vmRDMAInfiniBandMessage    = "InfiniBand VF passthrough is not supported in P2; delivered in P3"
	// reasonImageNotAllowed is both a spec finding's reason and the system disk
	// state reported while it stands.
	reasonImageNotAllowed = "ImageNotAllowed"
	// vmiConditionReady is KubeVirt's own condition type on a VMI, not a
	// reason this operator writes.
	vmiConditionReady = "Ready"
	// vmiPhaseRunning is the phase KubeVirt reports for a guest that is up. It
	// is KubeVirt's token, not this operator's.
	vmiPhaseRunning = "Running"
	// The VMI status's phase-transition list and the field that stamps one
	// entry. KubeVirt records no separate start time on a VMI.
	vmiPhaseTransitionsField         = "phaseTransitionTimestamps"
	vmiPhaseTransitionTimestampField = "phaseTransitionTimestamp"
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
	// The GuestReady reasons other than a boot timeout. SshdNotRunning is
	// observed on the guest's SSH channel; both keep the phase at Running.
	reasonWaitingForAgent = "WaitingForAgent"
	reasonSshdNotRunning  = "SshdNotRunning"
	// reasonGuestBootTimeout turns the phase Failed: a guest whose agent never
	// connects will not heal by waiting.
	reasonGuestBootTimeout = "GuestBootTimeout"
	// reasonImportFailed is the phase's reason when the system disk could not be
	// populated; the importer's own message is carried alongside it.
	reasonImportFailed = "ImportFailed"
	// The event reasons §12.1 names for the transitions this story owns.
	reasonImported     = "Imported"
	reasonGuestReady   = "GuestReady"
	reasonRestarted    = "Restarted"
	reasonForceStopped = "ForceStopped"
	// The virt-launcher fault reasons. They are checked before the VMI's own
	// phase, so a broken launcher is reported as such instead of as a generic
	// Scheduling.
	reasonVMCrashLoop              = "VMCrashLoop"
	reasonLauncherImageUnavailable = "LauncherImageUnavailable"
	// The labels KubeVirt puts on the pod that runs a guest.
	virtLauncherLabel      = "kubevirt.io"
	virtLauncherLabelValue = "virt-launcher"
	// KubeVirt's own virt-launcher container states, read as classification
	// input and never copied into a reason verbatim.
	launcherCrashLoopBackOff = "CrashLoopBackOff"
	// consoleSessionClockSkew is how far ahead of the controller's clock a
	// console-session-at annotation may be before it is rejected as forged.
	consoleSessionClockSkew = time.Minute
)

// vmAssetBlocker is an asset the spec references that a pass could not use. Its
// reason and message are the AssetsReady condition's, and the phase's while the
// environment is meant to be running.
type vmAssetBlocker struct {
	reason  string
	message string
}

// vmLauncherFault is a fault of the virt-launcher pod, the container that runs
// the guest. It is reported before the VMI's own phase because a launcher that
// cannot start explains why there is nothing to schedule.
type vmLauncherFault struct {
	// reason is VMCrashLoop (Failed) or LauncherImageUnavailable (Pending).
	reason  string
	pending bool
	message string
}

// vmSSHProbeState is the observed state of the guest's SSH channel. The zero
// value means the channel was not probed this pass — it is disabled, or there
// is no running VMI to ask.
type vmSSHProbeState struct {
	probed    bool
	reachable bool
	message   string
}

// vmRuntimeState is everything the phase derivation needs to know about the
// objects below the environment, gathered in one pass.
type vmRuntimeState struct {
	// vm is the VirtualMachine record, nil when KubeVirt has none.
	vm *unstructured.Unstructured
	// vmi is the running instance, nil when KubeVirt has none.
	vmi *unstructured.Unstructured
	// nodes is the cluster's node snapshot for this pass, used by the
	// live-migration target check.
	nodes []corev1.Node
	// launcher is a fault of the instance's virt-launcher pod, nil when it has
	// none worth reporting.
	launcher *vmLauncherFault
	// ssh is the state of the guest's SSH channel, probed once the instance is
	// running.
	ssh vmSSHProbeState
	// storagePhase is Importing, Pending, Resizing, Ready or Failed, and
	// storageMessage carries the importer's own detail or the blocking disk.
	storagePhase   string
	storageMessage string
	// resizing is true while a disk is usable but its capacity has not caught
	// up with the spec; the pass must come back and check.
	resizing bool
	// liveMigratable is the guest's migration verdict and its reasons, derived
	// from the system disk, data disks, passthrough devices and CPU compatibility.
	liveMigratable        bool
	liveMigratableReason  string
	liveMigratableMessage string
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
		return aiv1alpha1.VMPhaseFailed, reasonImportFailed, message
	}
	if st.storagePhase != diskPhaseReady && st.storagePhase != diskPhaseResizing {
		message := st.storageMessage
		if message == "" {
			message = "The environment's disks are being prepared"
		}
		// A claim waiting to bind is a different cause from a clone still
		// importing; the phase speaks the same vocabulary as StorageReady.
		reason := diskPhaseImporting
		if st.storagePhase == diskPhasePending {
			reason = reasonDiskNotBound
		}
		return aiv1alpha1.VMPhasePending, reason, message
	}
	if st.assetsBlocked != nil {
		return aiv1alpha1.VMPhasePending, st.assetsBlocked.reason, st.assetsBlocked.message
	}
	if st.launcher != nil {
		phase := aiv1alpha1.VMPhaseFailed
		if st.launcher.pending {
			phase = aiv1alpha1.VMPhasePending
		}
		return phase, st.launcher.reason, st.launcher.message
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
			return aiv1alpha1.VMPhaseFailed, reasonGuestBootTimeout,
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
// Ready=True: the phase is Running and every prerequisite is satisfied.
// RouteReady covers the console wiring as well as the SSH route, so a console
// proxy that is down keeps the environment out of Ready without stopping it.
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

// setGuestReadyCondition reports whether the guest finished booting. With a
// guest agent, its connection is the signal; without one, the VMI's own Ready
// condition is all there is to go on. An enabled SSH channel must also accept
// connections: a guest whose sshd never started is not ready even though the
// agent says the machine booted.
func setGuestReadyCondition(status *aiv1alpha1.VMEnvironmentStatus, env *aiv1alpha1.VMEnvironment,
	vmi *unstructured.Unstructured, agentExpected bool, ssh vmSSHProbeState, phase aiv1alpha1.VMPhaseName,
) {
	switch {
	case phase == aiv1alpha1.VMPhaseFailed && status.Phase != nil && status.Phase.Reason == reasonGuestBootTimeout:
		// The guest never finished booting; that is the condition's own reason,
		// not a generic "not running".
		setVMCondition(&status.Conditions, aiv1alpha1.ConditionGuestReady, false,
			reasonGuestBootTimeout, status.Phase.Message)
	case vmi == nil || phase != aiv1alpha1.VMPhaseRunning:
		setVMCondition(&status.Conditions, aiv1alpha1.ConditionGuestReady, false, "NotRunning", "The guest is not running")
	case agentExpected && !vmiAgentConnected(vmi):
		setVMCondition(&status.Conditions, aiv1alpha1.ConditionGuestReady, false, reasonWaitingForAgent, "The guest agent has not connected")
	case vmSSHEnabled(env) && ssh.probed && !ssh.reachable:
		message := ssh.message
		if message == "" {
			message = "The guest's SSH service is not accepting connections"
		}
		setVMCondition(&status.Conditions, aiv1alpha1.ConditionGuestReady, false, reasonSshdNotRunning, message)
	case agentExpected:
		setVMCondition(&status.Conditions, aiv1alpha1.ConditionGuestReady, true, "GuestAgentConnected", "The guest agent is connected")
	default:
		ready := vmiConditionTrue(vmi, vmiConditionReady)
		setVMCondition(&status.Conditions, aiv1alpha1.ConditionGuestReady, ready, "GuestRunning", "The guest is running")
	}
}

// launcherContainerName is the container KubeVirt runs the guest's process in.
// The virt-launcher pod also carries KubeVirt's own helpers and whatever a
// cluster injects beside it; their states are not the guest's.
const launcherContainerName = "compute"

// launcherFault classifies the instance's virt-launcher pods. Only the two
// states the design names are faults: a crash loop, which will not clear by
// waiting, and an image that cannot be pulled, which may. The container's own
// message is carried through; its reason is not, because it is KubeVirt's
// vocabulary rather than this CRD's.
//
// More than one launcher can exist while a migration runs: the source keeps
// serving the guest until the target takes over. A pod whose guest container
// is running means the instance has a working launcher, so no other pod's
// waiting state is its fault; among real faults the newest pod decides, so
// the order the API returns pods in never changes the answer.
func launcherFault(pods []*corev1.Pod) *vmLauncherFault {
	var newest *corev1.Pod
	var fault *vmLauncherFault
	for _, pod := range pods {
		if pod == nil || pod.DeletionTimestamp != nil {
			// A pod on its way out cannot explain the instance's state.
			continue
		}
		status := launcherContainerStatus(pod, launcherContainerName)
		if status == nil {
			continue
		}
		if status.State.Running != nil {
			return nil
		}
		next := launcherStatusFault(status)
		if next == nil {
			continue
		}
		if newest == nil || newerPod(pod, newest) {
			newest, fault = pod, next
		}
	}
	return fault
}

// launcherContainerStatus is the named container's status; nil when the pod
// does not report one yet.
func launcherContainerStatus(pod *corev1.Pod, name string) *corev1.ContainerStatus {
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == name {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	return nil
}

// launcherStatusFault classifies one launcher container status.
func launcherStatusFault(status *corev1.ContainerStatus) *vmLauncherFault {
	if status.State.Waiting == nil {
		return nil
	}
	message := status.State.Waiting.Message
	switch status.State.Waiting.Reason {
	case launcherCrashLoopBackOff:
		return &vmLauncherFault{reason: reasonVMCrashLoop,
			message: nonEmpty(message, "The virtual machine process keeps exiting")}
	case "ImagePullBackOff", "ErrImagePull", "InvalidImageName", "RegistryUnavailable":
		return &vmLauncherFault{reason: reasonLauncherImageUnavailable, pending: true,
			message: nonEmpty(message, "The platform's virtual machine runtime image is not available")}
	}
	return nil
}

// newerPod orders two pods by creation time, then by name, so a choice between
// them is deterministic.
func newerPod(a, b *corev1.Pod) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.After(b.CreationTimestamp.Time)
	}
	return a.Name > b.Name
}

// vmEndpoints publishes the environment's access addresses. A stopped
// environment publishes none: an address is a promise that something answers.
// The SSH and console entries are independent: a console proxy that is down
// withholds vnc and serial while SSH keeps its address.
func vmEndpoints(env *aiv1alpha1.VMEnvironment, phase aiv1alpha1.VMPhaseName, route vmRouteState) []aiv1alpha1.Endpoint {
	if phase != aiv1alpha1.VMPhaseRunning {
		return nil
	}
	var endpoints []aiv1alpha1.Endpoint
	if vmSSHEnabled(env) && route.address != "" {
		endpoints = append(endpoints, aiv1alpha1.Endpoint{
			Name:         sshPortName,
			Address:      route.address,
			ListenerPort: route.listenerPort,
		})
	}
	if route.consoleHost != "" {
		base := route.consoleHost + vmConsolePath(env)
		endpoints = append(endpoints,
			aiv1alpha1.Endpoint{Name: consoleVNCEndpointName, Address: "vnc://" + base + "/vnc"},
			aiv1alpha1.Endpoint{Name: consoleSerialEndpointName, Address: "serial://" + base + "/serial"},
		)
	}
	for _, p := range env.Spec.Ports {
		switch vmPortType(p) {
		case aiv1alpha1.PortTypeHTTP:
			if route.httpHost == "" {
				continue
			}
			endpoints = append(endpoints, aiv1alpha1.Endpoint{
				Name:         p.Name,
				Address:      "http://" + route.httpHost + vmAppPortPath(env, p.Name),
				ListenerPort: route.httpPort,
			})
		case aiv1alpha1.PortTypeTCP, aiv1alpha1.PortTypeUDP:
			port, ok := route.ports[p.Name]
			if !ok {
				continue
			}
			external, ok := route.external[port]
			if !ok {
				continue
			}
			endpoints = append(endpoints, aiv1alpha1.Endpoint{
				Name:         p.Name,
				Address:      net.JoinHostPort(route.gatewayIP, strconv.Itoa(int(external))),
				ListenerPort: port,
			})
		}
	}
	if len(endpoints) == 0 {
		return nil
	}
	return endpoints
}

// mirrorConsoleSessionAt copies the console session annotation the proxy writes
// into status.lastActivityTime. It only ever moves forward: an invalid stamp or
// one older than the recorded activity is ignored, so a stale annotation cannot
// rewind the status and a malformed one cannot fail the pass.
func mirrorConsoleSessionAt(env, desired *aiv1alpha1.VMEnvironment) {
	raw := env.Annotations[vmConsoleSessionAtAnnotationKey]
	if raw == "" {
		return
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil || at.After(time.Now().Add(consoleSessionClockSkew)) {
		return
	}
	stamp := metav1.NewTime(at.UTC())
	if desired.Status.LastActivityTime != nil && !stamp.After(desired.Status.LastActivityTime.Time) {
		return
	}
	desired.Status.LastActivityTime = &stamp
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
// without its agent connecting. KubeVirt stamps an entry in
// status.phaseTransitionTimestamps each time the instance enters a phase; the
// latest Running entry is when the current boot began. A VMI that has never
// reported one has not begun booting as far as this deadline is concerned.
func vmBootTimedOut(vmi *unstructured.Unstructured, now time.Time, timeout time.Duration) bool {
	transitions, _, _ := unstructured.NestedSlice(vmi.Object, statusField, vmiPhaseTransitionsField)
	var bootedAt time.Time
	for _, raw := range transitions {
		transition, ok := raw.(map[string]any)
		if !ok || transition[phaseField] != vmiPhaseRunning {
			continue
		}
		stamp, _ := transition[vmiPhaseTransitionTimestampField].(string)
		at, err := time.Parse(time.RFC3339, stamp)
		if err != nil {
			continue
		}
		if at.After(bootedAt) {
			bootedAt = at
		}
	}
	if bootedAt.IsZero() {
		return false
	}
	return now.Sub(bootedAt) > timeout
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
