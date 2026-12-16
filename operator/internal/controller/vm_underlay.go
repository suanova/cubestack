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
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/suanova/cubestack/api/ipam/v1alpha1"
	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

// The two objects an underlay attachment is made of. The claim asks for the
// address and mints the NAD carrying it; the NAD is the network the
// VirtualMachine then names. Both are named after the environment, so the pair
// is one name away from the environment it belongs to.
const (
	vmIPClaimSuffix     = "-ip"
	vmUnderlayNADSuffix = "-static"

	// vmPodInterfaceName and vmUnderlayInterfaceName name the VMI's two
	// interfaces. They are also the roles the netplan entries are matched by,
	// and the seeds of their MAC addresses.
	vmPodInterfaceName      = "default"
	vmUnderlayInterfaceName = "underlay"
)

// Reasons this step writes on PlatformReady: an IP pool the environment cannot
// get an address from. The design's user-visible vocabulary (§12.2) — the pool
// is the administrator's to fix, so none of them is a Failed phase.
const (
	vmReasonUnderlayUnavailable = "UnderlayUnavailable"
	vmReasonIPPoolNotReady      = "IpPoolNotReady"
	vmReasonIPPoolExhausted     = "IpPoolExhausted"
)

// vmUnderlayState is one pass's verdict on the environment's underlay
// attachment.
type vmUnderlayState struct {
	// requested is whether the spec asks for a layer-2 address at all. False
	// leaves the platform's own PlatformReady verdict alone.
	requested bool
	// ready is whether the address is assigned and the network carrying it
	// exists. Reaching it is what lets the VirtualMachine be rendered.
	ready bool
	// address is the assigned address, which status.ip mirrors.
	address string
	// reason and message are written on PlatformReady.
	reason  string
	message string
}

// vmUnderlaySpec is the environment's underlay request, if it makes one.
func vmUnderlaySpec(env *aiv1alpha1.VMEnvironment) *aiv1alpha1.VMUnderlaySpec {
	if env.Spec.Network == nil {
		return nil
	}
	return env.Spec.Network.Underlay
}

// vmIPClaimName is the claim that holds the environment's address. One name per
// environment: a claim is not reusable, and a second one would ask a second
// time for an address the environment has only one interface for.
func vmIPClaimName(env *aiv1alpha1.VMEnvironment) string {
	return derivedName(env.Name, vmIPClaimSuffix)
}

// vmUnderlayNADName is the network the claim mints from its pool's template. It
// is the name the VirtualMachine's multus network resolves to.
func vmUnderlayNADName(env *aiv1alpha1.VMEnvironment) string {
	return derivedName(env.Name, vmUnderlayNADSuffix)
}

// vmUnderlayNetworkName is that NAD as the VMI names it: a multus network is
// namespace-qualified, and the environment's own namespace is where the claim
// mints it.
func vmUnderlayNetworkName(env *aiv1alpha1.VMEnvironment) string {
	return env.Namespace + "/" + vmUnderlayNADName(env)
}

// vmInterfaceMAC derives one of the guest's interface MAC addresses from the
// environment's identity and the interface's role.
//
// The addresses are derived rather than left to KubeVirt because cloud-init's
// networkdata replaces whatever netplan the image shipped: every interface the
// guest is to configure must be named in ours, and netplan matches an interface
// to a definition by what we can state about it. Driver alone cannot separate
// two virtio NICs, and the kernel's names for them (eth0, ens3) are the image's,
// not ours — so the MAC is the handle, and it has to be one we choose. It is a
// locally administered unicast address, so it can never collide with a
// vendor-assigned one.
//
// The identity is the namespace-qualified name: two namespaces can hold an
// environment of the same name, and their addresses can come from one pool,
// whose NADs put both guests on the same bridge and VLAN — an identical MAC
// there is two guests answering for one address on one layer-2 segment. Both
// halves are immutable, so the address holds across a stop and start.
func vmInterfaceMAC(env *aiv1alpha1.VMEnvironment, role string) string {
	sum := sha256.Sum256([]byte(env.Namespace + "/" + env.Name + ":" + role))
	mac := net.HardwareAddr{0x02, sum[0], sum[1], sum[2], sum[3], sum[4]}
	return mac.String()
}

// reconcileUnderlay converges the environment's fixed underlay address and the
// network it lives on. It runs before anything is rendered: the claim holds the
// address and mints the `<name>-static` NAD, and a VirtualMachine rendered
// before that NAD exists comes up without the interface (design §9.2, §10.4).
// The claim is watched, so IPAM's own progress wakes this environment rather
// than a poll discovering it.
//
// Every verdict here is Pending rather than Failed: a pool that does not exist,
// refuses this namespace or has run out of addresses is the administrator's to
// fix, and editing the environment cannot clear it (§12.2).
func (r *VMEnvironmentReconciler) reconcileUnderlay(ctx context.Context, env *aiv1alpha1.VMEnvironment) (vmUnderlayState, error) {
	underlay := vmUnderlaySpec(env)
	if underlay == nil {
		// The environment never asked for a layer-2 address — the attachment is
		// fixed at creation, so there is no earlier claim to consider.
		return vmUnderlayState{}, nil
	}
	if !ipClaimKindServed(r.RESTMapper) {
		return vmUnderlayState{requested: true, reason: vmReasonUnderlayUnavailable,
			message: "The cluster does not serve IPAM IPClaims; install the IPAM CRDs to attach environments to a layer-2 network"}, nil
	}

	name := vmIPClaimName(env)
	var claim ipamv1alpha1.IPClaim
	err := r.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: name}, &claim)
	switch {
	case apierrors.IsNotFound(err):
		made := ipamv1alpha1.IPClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace, Labels: vmLabels(env.Name)},
			Spec:       ipamv1alpha1.IPClaimSpec{PoolRef: underlay.Pool, NAD: vmUnderlayNADName(env)},
		}
		if err := ctrl.SetControllerReference(env, &made, r.Scheme); err != nil {
			return vmUnderlayState{}, err
		}
		if err := r.Create(ctx, &made); err != nil && !apierrors.IsAlreadyExists(err) {
			return vmUnderlayState{}, err
		}
		// The claim has no status on the pass that creates it. Reporting the wait
		// is not the same as guessing IPAM's answer: the next pass reads the
		// claim, which IPAM's own write wakes.
		return vmUnderlayState{requested: true, reason: reasonPlatformNotReady,
			message: fmt.Sprintf("Waiting for IPAM to assign an address from pool %q", underlay.Pool)}, nil

	case err != nil:
		return vmUnderlayState{}, err
	}

	if !vmOwnedBy(&claim, env) {
		// Another owner's claim holds the name this environment's address would
		// be claimed under. The address is not moved to a free name: the name is
		// what the VirtualMachine's network resolves to, and a renamed claim
		// would mint a NAD nothing points at.
		return vmUnderlayState{requested: true, reason: vmReasonUnderlayUnavailable,
			message: fmt.Sprintf("IPClaim %s/%s exists and belongs to another owner", env.Namespace, name)}, nil
	}
	if claim.Spec.PoolRef != underlay.Pool {
		return vmUnderlayState{requested: true, reason: vmReasonUnderlayUnavailable,
			message: fmt.Sprintf("The environment's address was claimed from pool %q, and a claim cannot be moved to pool %q; a pool change needs a new environment",
				claim.Spec.PoolRef, underlay.Pool)}, nil
	}
	if claim.Spec.NAD != vmUnderlayNADName(env) {
		// spec.nad is immutable only once an address is bound, so it can still be
		// changed or cleared before then — and a claim without one binds an address
		// and mints no network. Ready=True would then be the claim's promise that a
		// NAD exists, while the VirtualMachine names one that was never created.
		return vmUnderlayState{requested: true, reason: vmReasonUnderlayUnavailable,
			message: fmt.Sprintf("IPClaim %s/%s names NAD %q rather than %q, so the network the environment's interface names is not the one the claim mints; set spec.nad back, or delete the claim and let the environment make a new one",
				env.Namespace, name, claim.Spec.NAD, vmUnderlayNADName(env))}, nil
	}

	ready := meta.FindStatusCondition(claim.Status.Conditions, ipamv1alpha1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue {
		reason := reasonPlatformNotReady
		if ready != nil && ready.Status == metav1.ConditionFalse {
			// IPAM's reason is the authority on why the address is not there, so
			// the pool is not read a second time to ask again. Its reason is
			// mapped onto the environment's vocabulary, and the original stays
			// in the message.
			if mapped, ok := vmUnderlayFailureReason(ready.Reason); ok {
				reason = mapped
			}
		}
		// The address is reported even here: IPAM holds one across a NAD it has to
		// mint again, and status.ip mirrors what the claim holds. ready stays false,
		// which is what keeps the render gate closed.
		message := vmUnderlayMessage(&claim, ready)
		message, err = r.reportDuplicateAddress(ctx, env, &claim, message, vmDuplicateAddressAnnotation)
		if err != nil {
			return vmUnderlayState{requested: true}, err
		}
		return vmUnderlayState{requested: true, address: claim.Status.AssignedIP,
			reason: reason, message: message}, nil
	}

	// Bound: the address is assigned and the NAD carrying it exists. The pool is
	// read here and only here — for the one fact about it the user needs and the
	// claim does not carry (§9.3).
	message := "The virtualization platform is ready"
	if gateway := r.vmUnderlayGateway(ctx, underlay.Pool); gateway != "" {
		// With an underlay the guest has two interfaces and can have two default
		// routes; the pool's gateway is the one that is effective. The status
		// message is where the design puts that fact, because the environment
		// has no field for it and the claim has no place to keep it.
		message = fmt.Sprintf("The virtualization platform is ready; the underlay's default gateway is %s, from pool %q", gateway, underlay.Pool)
	}

	// The address is the environment's and works; what IPAM found is a second
	// holder of it outside the platform's allocation, which the message carries
	// and the event points at (§12.2).
	message, err = r.reportDuplicateAddress(ctx, env, &claim, message, vmDuplicateAddressAnnotation)
	if err != nil {
		return vmUnderlayState{requested: true}, err
	}

	return vmUnderlayState{requested: true, ready: true, address: claim.Status.AssignedIP,
		reason: reasonReady, message: message}, nil
}

// reportDuplicateAddress appends IPAM's duplicate-address finding to the message
// the environment reports, and raises the event announcing it once per finding.
// The finding is in the message every verdict that reports the claim carries; the
// record of having announced it is the annotation below, kept apart from the
// message because the message is not the environment's alone — a verdict that
// does not report the claim (the platform's, a storage gate's, a step failure)
// replaces it, and a finding read back out of the message would then look like a
// new one when the claim is next reported. It is cleared when IPAM clears its
// finding, so a finding that comes back is announced again. Each claim has its
// own annotation so one claim's clear cannot erase the other's record.
func (r *VMEnvironmentReconciler) reportDuplicateAddress(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	claim *ipamv1alpha1.IPClaim, message, annotation string,
) (string, error) {
	duplicate := meta.FindStatusCondition(claim.Status.Conditions, ipamv1alpha1.ConditionDuplicateAddress)
	recorded := env.Annotations[annotation]
	if duplicate == nil || duplicate.Status != metav1.ConditionTrue {
		if recorded == "" {
			return message, nil
		}
		return message, r.recordVMDuplicateAddress(ctx, env, annotation, "")
	}
	if recorded != duplicate.Message {
		// The record goes down before the warning is raised: an announcement whose
		// record failed would be raised again on the retry.
		if err := r.recordVMDuplicateAddress(ctx, env, annotation, duplicate.Message); err != nil {
			return "", err
		}
		r.announceVMDuplicateAddress(env, duplicate.Message)
	}
	return fmt.Sprintf("%s; IPAM reports a duplicate address: %s", message, duplicate.Message), nil
}

// vmDuplicateAddressAnnotation records the duplicate-address finding IPAM last
// reported for the environment's underlay claim, so one finding raises one
// warning. Its value is the finding's own message, and an absent key means no
// warning stands.
const vmDuplicateAddressAnnotation = "ai.cubestack.io/duplicate-address-warned"

// vmRoCEDuplicateAddressAnnotation records the duplicate-address finding IPAM
// last reported for the environment's RoCE claim, kept apart from the
// underlay's record so one claim's clear cannot make the other announce again.
const vmRoCEDuplicateAddressAnnotation = "ai.cubestack.io/roce-duplicate-address-warned"

// recordVMDuplicateAddress writes the finding the environment has been warned
// about under annotation, or clears it when message is empty. A null value
// deletes the key in a merge patch, so the same shape serves both directions,
// and the patch carries nothing but this annotation: the status write at the end
// of the pass is a separate one, and a merge patch on the whole object would
// race it.
func (r *VMEnvironmentReconciler) recordVMDuplicateAddress(ctx context.Context, env *aiv1alpha1.VMEnvironment, annotation, message string) error {
	var value any
	if message != "" {
		value = message
	}
	body, err := json.Marshal(map[string]any{metadataField: map[string]any{
		annotationsField: map[string]any{annotation: value},
	}})
	if err != nil {
		return fmt.Errorf("building the duplicate-address record patch: %w", err)
	}
	obj := &aiv1alpha1.VMEnvironment{ObjectMeta: metav1.ObjectMeta{Namespace: env.Namespace, Name: env.Name}}
	if err := r.Patch(ctx, obj, client.RawPatch(types.MergePatchType, body)); err != nil {
		return fmt.Errorf("recording the duplicate address on %s/%s: %w", env.Namespace, env.Name, err)
	}
	// The in-memory copy follows the accepted write, so the rest of this pass
	// reads the state the cluster is actually in — the version the write landed
	// at included, since the status write at the end of the pass is built from a
	// copy of this object and would otherwise be refused as a conflict.
	env.ResourceVersion = obj.ResourceVersion
	if env.Annotations == nil {
		env.Annotations = map[string]string{}
	}
	if message == "" {
		delete(env.Annotations, annotation)
	} else {
		env.Annotations[annotation] = message
	}
	return nil
}

// announceVMDuplicateAddress raises the warning for an address conflict IPAM
// found between this environment's address and something outside the platform's
// allocation.
func (r *VMEnvironmentReconciler) announceVMDuplicateAddress(env *aiv1alpha1.VMEnvironment, message string) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(env, nil, corev1.EventTypeWarning, ipamv1alpha1.ReasonDuplicateAddress, ipamv1alpha1.ReasonDuplicateAddress,
		"VMEnvironment %s/%s: IPAM reports a duplicate address: %s", env.Namespace, env.Name, message)
}

// vmUnderlayFailureReason maps the reason IPAM wrote on the claim onto the reason
// the environment reports (§12.2). ok is false for a claim state that is
// progress rather than failure: Reserved means the address is already held and
// the NAD is still being minted, which no user action can shorten.
func vmUnderlayFailureReason(reason string) (string, bool) {
	switch reason {
	case ipamv1alpha1.ReasonPoolNotFound, ipamv1alpha1.ReasonRangeInvalid, ipamv1alpha1.ReasonRangeFullyExcluded:
		// A pool that does not exist, or whose range cannot be read, is the pool
		// being unusable rather than this environment's address running out.
		return vmReasonIPPoolNotReady, true
	case ipamv1alpha1.ReasonRangeExhausted:
		return vmReasonIPPoolExhausted, true
	case ipamv1alpha1.ReasonNamespaceNotAllowed, ipamv1alpha1.ReasonTemplateMissing,
		ipamv1alpha1.ReasonNADNotOwned, ipamv1alpha1.ReasonMultusMissing,
		ipamv1alpha1.ReasonAddressUnavailable, ipamv1alpha1.ReasonAddressOutOfRange,
		ipamv1alpha1.ReasonAddressExcluded, ipamv1alpha1.ReasonExactNotAllowed,
		ipamv1alpha1.ReasonAllocationInvalid:
		return vmReasonUnderlayUnavailable, true
	}
	return "", false
}

// vmUnderlayMessage reports what stands between the environment and its
// address: IPAM's reason and sentence, with the objects in the way named after
// them, because the reader's next step is to go and look at one (§12.2).
func vmUnderlayMessage(claim *ipamv1alpha1.IPClaim, ready *metav1.Condition) string {
	if ready == nil {
		return fmt.Sprintf("IPAM has not recorded a verdict on IPClaim %s/%s yet", claim.Namespace, claim.Name)
	}
	message := fmt.Sprintf("IPAM reports %s on IPClaim %s/%s: %s", ready.Reason, claim.Namespace, claim.Name, ready.Message)
	if len(claim.Status.Blockers) > 0 {
		names := make([]string, 0, len(claim.Status.Blockers))
		for _, blocker := range claim.Status.Blockers {
			names = append(names, blocker.Kind+" "+blocker.Name)
		}
		message = fmt.Sprintf("%s (in the way: %s)", message, strings.Join(names, ", "))
	}
	return message
}

// vmUnderlayGateway is the gateway of the pool the address came from: the
// default route the guest's underlay interface is given. An empty string means
// the fact is not knowable — the pool is gone, or the kind is not served —
// which is not an error: the claim has already reported anything the user must
// act on, and the gateway only disambiguates two default routes.
//
// The read goes through APIReader: IPPool is not watched by this controller, so
// it has no informer to serve a cached answer, and a pool the claim has just
// used is exactly the one not to read from a cache.
func (r *VMEnvironmentReconciler) vmUnderlayGateway(ctx context.Context, poolRef string) string {
	if r.APIReader == nil {
		return ""
	}
	var pool ipamv1alpha1.IPPool
	if err := r.APIReader.Get(ctx, types.NamespacedName{Name: poolRef}, &pool); err != nil {
		if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			ctrl.LoggerFrom(ctx).V(1).Info("Could not read IPPool gateway", "pool", poolRef, "error", err.Error())
		}
		return ""
	}
	if pool.Spec.NADTemplate == nil {
		return ""
	}
	return pool.Spec.NADTemplate.Gateway
}

// ipClaimKindServed reports whether the cluster serves IPAM's IPClaim kind,
// without failing startup when it does not.
func ipClaimKindServed(mapper meta.RESTMapper) bool {
	if mapper == nil {
		return false
	}
	_, err := mapper.RESTMapping(ipamv1alpha1.GroupVersion.WithKind("IPClaim").GroupKind(), ipamv1alpha1.GroupVersion.Version)
	return err == nil
}
