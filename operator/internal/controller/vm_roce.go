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
	"net"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/suanova/cubestack/api/ipam/v1alpha1"
	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	// vmRoCEIPClaimSuffix names the address-only claim holding the guest's RoCE
	// address. Unlike the underlay's claim it mints no NAD: the RoCE network is
	// the cluster administrator's shared SR-IOV NAD, named below.
	vmRoCEIPClaimSuffix = "-roce-ip"

	// vmRoCEInterfaceName is the VMI interface and netplan key for the passthrough
	// VF. It follows pod and underlay in the fixed interface order (design §9.1).
	vmRoCEInterfaceName = "roce"

	// vmRoCEPoolLabelKey and vmRoCEPoolLabelValue mark the cluster-scoped IPPool
	// that supplies RoCE addresses. A RoCE pool also has to allow the project's
	// namespace in spec.namespaces, like any other pool.
	vmRoCEPoolLabelKey   = "ai.cubestack.io/roce-pool"
	vmRoCEPoolLabelValue = "true"

	// vmRoCEDefaultPrefixLength is the prefix length used when the RoCE
	// pool carries no nadTemplate subnet to derive one from. A RoCE pool is
	// address-only — the shared NAD carries no IPAM — so most have no template.
	vmRoCEDefaultPrefixLength = 24

	// vmRoCEMTU is the MTU written to the guest VF and the netplan entry. The
	// RoCE MTU is derived from the netdev MTU; the host PFs are 1500 by default.
	vmRoCEMTU = 1500

	// defaultVMRoCEResource is the extended resource the SR-IOV device plugin
	// advertises for the RoCE VFs. An install whose SriovNetworkNodePolicy uses
	// another resource name overrides it with --vm-roce-resource.
	defaultVMRoCEResource = "mellanox.com/roce_vf"

	// defaultVMRoCENetwork is the namespace-qualified name of the shared NAD the
	// platform's SR-IOV policy backs. The NAD must carry the
	// k8s.v1.cni.cncf.io/resourceName annotation matching the resource above.
	defaultVMRoCENetwork = "cubestack-system/vm-roce-network"

	// vmRoCENADResourceAnnotation is the Multus/SR-IOV annotation on the shared
	// NAD naming the extended resource whose allocation the CNI plugin consumes.
	vmRoCENADResourceAnnotation = "k8s.v1.cni.cncf.io/resourceName"

	// vmReasonRoCEUnavailable is written on PlatformReady when the environment
	// asked for RoCE but the platform cannot give it a VF or an address. It is a
	// Pending state, not a spec error: the pool, NAD or device policy is the
	// administrator's to fix (design §12.2).
	vmReasonRoCEUnavailable = "RdmaUnavailable"

	// vmRoCEUpScriptPath is where cloud-init writes the idempotent guest script
	// that brings the VF up. The guest image ships no roce-up of its own.
	vmRoCEUpScriptPath = "/usr/local/bin/roce-up"
)

// networkAttachmentDefinitionGVK is Multus's NAD kind. The controller reads the
// shared RoCE NAD as an unstructured object so it needs no Multus Go dependency.
var networkAttachmentDefinitionGVK = schema.GroupVersionKind{
	Group:   "k8s.cni.cncf.io",
	Version: "v1",
	Kind:    "NetworkAttachmentDefinition",
}

// vmRoCEState is one pass's verdict on the environment's RoCE attachment.
type vmRoCEState struct {
	// requested is whether the spec asks for RoCE. False leaves PlatformReady
	// alone.
	requested bool
	// ready is whether a VF resource is advertised and the address is bound.
	ready bool
	// address is the assigned guest IPv4 address.
	address string
	// prefixLength is the CIDR prefix length the guest configures on the VF.
	prefixLength int
	// mtu is the MTU the guest configures on the VF.
	mtu int
	// reason and message are written on PlatformReady.
	reason  string
	message string
}

// vmRoCEAttachment is what the VM and cloud-init renderers need to attach the
// VF and configure it in the guest. A nil attachment means no RoCE interface.
type vmRoCEAttachment struct {
	// NAD is the namespace-qualified shared NAD the VMI's multus network names.
	NAD string
	// Resource is the extended resource requested for the VF.
	Resource string
	// Address, PrefixLength and MTU configure the guest-side interface. Address
	// is empty while the address is not assigned yet.
	Address      string
	PrefixLength int
	MTU          int
}

// vmRoCESpec reports whether the environment requests a RoCE VF. InfiniBand is
// refused earlier by the spec gate, so only roce reaches here as a request.
func vmRoCESpec(env *aiv1alpha1.VMEnvironment) bool {
	if env.Spec.Network == nil || !env.Spec.Network.RDMAEnabled {
		return false
	}
	return env.Spec.Network.RDMAType != aiv1alpha1.RDMATypeInfiniBand
}

// vmRoCEIPClaimName is the address-only claim that holds the guest's RoCE
// address.
func vmRoCEIPClaimName(env *aiv1alpha1.VMEnvironment) string {
	return derivedName(env.Name, vmRoCEIPClaimSuffix)
}

// vmRoCERequestAttachment builds the render attachment for an environment that
// asked for RoCE, without waiting for an address. It is what a stop renders
// with, and the base the ready state carries its address on.
func vmRoCERequestAttachment(env *aiv1alpha1.VMEnvironment, cfg VMEnvironmentControllerConfig) *vmRoCEAttachment {
	if !vmRoCESpec(env) {
		return nil
	}
	cfg = cfg.defaulted()
	return &vmRoCEAttachment{NAD: cfg.RoCENetwork, Resource: cfg.RoCEResource, PrefixLength: vmRoCEDefaultPrefixLength, MTU: vmRoCEMTU}
}

// vmRoCEAttachmentFor merges the pass's state onto the request attachment.
func vmRoCEAttachmentFor(env *aiv1alpha1.VMEnvironment, cfg VMEnvironmentControllerConfig, state vmRoCEState) *vmRoCEAttachment {
	attachment := vmRoCERequestAttachment(env, cfg)
	if attachment == nil {
		return nil
	}
	attachment.Address = state.address
	if state.prefixLength > 0 {
		attachment.PrefixLength = state.prefixLength
	}
	if state.mtu > 0 {
		attachment.MTU = state.mtu
	}
	return attachment
}

// reconcileRoCE converges the environment's RoCE VF availability and guest
// address. Every failure is PlatformReady=False / RdmaUnavailable: a missing
// project RoCE pool, a missing shared NAD, no node advertising the resource,
// exhausted VFs or IPAM refusing the claim are all the administrator's to fix
// and none is a spec error (design §5.2, §8.2, §12.2).
func (r *VMEnvironmentReconciler) reconcileRoCE(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	vmi *unstructured.Unstructured,
) (vmRoCEState, error) {
	if !vmRoCESpec(env) {
		return vmRoCEState{}, nil
	}
	cfg := r.Config.defaulted()
	if !ipClaimKindServed(r.RESTMapper) {
		return vmRoCEState{requested: true, reason: vmReasonRoCEUnavailable,
			message: "The cluster does not serve IPAM IPClaims; install the IPAM CRDs to attach environments to RoCE"}, nil
	}

	pool, problem, err := r.vmRoCEPool(ctx, env)
	if err != nil {
		return vmRoCEState{requested: true}, err
	}
	if problem != "" {
		return vmRoCEState{requested: true, reason: vmReasonRoCEUnavailable, message: problem}, nil
	}

	problem, err = r.vmRoCENADCheck(ctx, cfg.RoCENetwork, cfg.RoCEResource)
	if err != nil {
		return vmRoCEState{requested: true}, err
	}
	if problem != "" {
		return vmRoCEState{requested: true, reason: vmReasonRoCEUnavailable, message: problem}, nil
	}

	problem, err = r.vmRoCECapacityCheck(ctx, env, vmi, cfg.RoCEResource)
	if err != nil {
		return vmRoCEState{requested: true}, err
	}
	if problem != "" {
		return vmRoCEState{requested: true, reason: vmReasonRoCEUnavailable, message: problem}, nil
	}

	name := vmRoCEIPClaimName(env)
	var claim ipamv1alpha1.IPClaim
	err = r.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: name}, &claim)
	switch {
	case apierrors.IsNotFound(err):
		made := ipamv1alpha1.IPClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace, Labels: vmLabels(env.Name)},
			Spec:       ipamv1alpha1.IPClaimSpec{PoolRef: pool.Name},
		}
		if err := ctrl.SetControllerReference(env, &made, r.Scheme); err != nil {
			return vmRoCEState{requested: true}, err
		}
		if err := r.Create(ctx, &made); err != nil && !apierrors.IsAlreadyExists(err) {
			return vmRoCEState{requested: true}, err
		}
		return vmRoCEState{requested: true, reason: reasonPlatformNotReady,
			message: fmt.Sprintf("Waiting for IPAM to assign a RoCE address from pool %q", pool.Name)}, nil
	case err != nil:
		return vmRoCEState{requested: true}, err
	}

	if !vmOwnedBy(&claim, env) {
		return vmRoCEState{requested: true, reason: vmReasonRoCEUnavailable,
			message: fmt.Sprintf("IPClaim %s/%s exists and belongs to another owner", env.Namespace, name)}, nil
	}
	if claim.Spec.PoolRef != pool.Name {
		return vmRoCEState{requested: true, reason: vmReasonRoCEUnavailable,
			message: fmt.Sprintf("The environment's RoCE address was claimed from pool %q, and a claim cannot be moved to pool %q; a pool change needs a new environment",
				claim.Spec.PoolRef, pool.Name)}, nil
	}
	if claim.Spec.NAD != "" {
		return vmRoCEState{requested: true, reason: vmReasonRoCEUnavailable,
			message: fmt.Sprintf("IPClaim %s/%s names NAD %q, but a RoCE address claim must be address-only; clear spec.nad, or delete the claim and let the environment make a new one",
				env.Namespace, name, claim.Spec.NAD)}, nil
	}

	ready := meta.FindStatusCondition(claim.Status.Conditions, ipamv1alpha1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue {
		reason := reasonPlatformNotReady
		if ready != nil && ready.Status == metav1.ConditionFalse && ready.Reason != ipamv1alpha1.ReasonReserved {
			reason = vmReasonRoCEUnavailable
		}
		message := vmUnderlayMessage(&claim, ready)
		message, err = r.reportDuplicateAddress(ctx, env, &claim, message, vmRoCEDuplicateAddressAnnotation)
		if err != nil {
			return vmRoCEState{requested: true}, err
		}
		return vmRoCEState{requested: true, address: claim.Status.AssignedIP, reason: reason, message: message}, nil
	}

	prefixLength := vmRoCEPrefixLength(pool)
	message := fmt.Sprintf("The virtualization platform is ready; the RoCE address is %s/%d from pool %q",
		claim.Status.AssignedIP, prefixLength, pool.Name)
	message, err = r.reportDuplicateAddress(ctx, env, &claim, message, vmRoCEDuplicateAddressAnnotation)
	if err != nil {
		return vmRoCEState{requested: true}, err
	}
	return vmRoCEState{requested: true, ready: true, address: claim.Status.AssignedIP,
		prefixLength: prefixLength, mtu: vmRoCEMTU, reason: reasonReady, message: message}, nil
}

// vmRoCEPool finds the single RoCE pool that serves the environment's
// namespace. A pool is a RoCE pool when it carries the label
// ai.cubestack.io/roce-pool=true, and serves the namespace when
// spec.namespaces lists it. Zero pools or more than one are administrator
// mistakes reported as RdmaUnavailable rather than guessed at.
func (r *VMEnvironmentReconciler) vmRoCEPool(ctx context.Context, env *aiv1alpha1.VMEnvironment) (*ipamv1alpha1.IPPool, string, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var pools ipamv1alpha1.IPPoolList
	err := reader.List(ctx, &pools, client.MatchingLabels{vmRoCEPoolLabelKey: vmRoCEPoolLabelValue})
	if meta.IsNoMatchError(err) {
		return nil, "The cluster does not serve IPAM IPPools; install the IPAM CRDs to attach environments to RoCE", nil
	}
	if err != nil {
		return nil, "", err
	}
	var names []string
	var found *ipamv1alpha1.IPPool
	for i := range pools.Items {
		pool := &pools.Items[i]
		if !slices.Contains(pool.Spec.Namespaces, env.Namespace) {
			continue
		}
		names = append(names, pool.Name)
		if found == nil {
			found = pool
		}
	}
	if len(names) == 0 {
		return nil, fmt.Sprintf("No IPPool labelled %s=%s allows namespace %q; an administrator must create one for the project's RoCE addresses",
			vmRoCEPoolLabelKey, vmRoCEPoolLabelValue, env.Namespace), nil
	}
	if len(names) > 1 {
		slices.Sort(names)
		return nil, fmt.Sprintf("Multiple IPPools labelled %s=%s allow namespace %q (%s); exactly one RoCE pool may serve a namespace",
			vmRoCEPoolLabelKey, vmRoCEPoolLabelValue, env.Namespace, strings.Join(names, ", ")), nil
	}
	if problem := vmRoCEAddressOnlyPrefixProblem(found); problem != "" {
		return nil, problem, nil
	}
	return found, "", nil
}

// vmRoCEAddressOnlyPrefixProblem rejects an address-only RoCE pool whose range
// crosses a /24 boundary. With no nadTemplate.subnet there is no fabric prefix
// to read, so the guest gets vmRoCEDefaultPrefixLength; a range spanning two
// /24s would put guests on different connected subnets.
func vmRoCEAddressOnlyPrefixProblem(pool *ipamv1alpha1.IPPool) string {
	if pool == nil || pool.Spec.NADTemplate != nil {
		return ""
	}
	start, err := netip.ParseAddr(pool.Spec.Range.Start)
	if err != nil {
		return ""
	}
	end, err := netip.ParseAddr(pool.Spec.Range.End)
	if err != nil || !start.Is4() || !end.Is4() {
		return ""
	}
	startPrefix, err := start.Prefix(24)
	if err != nil {
		return ""
	}
	endPrefix, err := end.Prefix(24)
	if err != nil || startPrefix == endPrefix {
		return ""
	}
	return fmt.Sprintf("RoCE pool %q has no nadTemplate.subnet and its range %s-%s spans more than one /24, so guests would receive different connected subnets under the /24 default; use a range inside one /24 or set nadTemplate.subnet",
		pool.Name, pool.Spec.Range.Start, pool.Spec.Range.End)
}

// vmRoCENADCheck reports why the shared RoCE NAD is unusable, or "" when it
// exists and names resource. The NAD is cluster-administrator configuration the
// platform only reads; its absence or resource mismatch is RdmaUnavailable, not
// a failed environment.
func (r *VMEnvironmentReconciler) vmRoCENADCheck(ctx context.Context, network, resource string) (string, error) {
	if !networkAttachmentDefinitionKindServed(r.RESTMapper) {
		return "The cluster does not serve Multus NetworkAttachmentDefinitions; install Multus/SR-IOV to attach environments to RoCE", nil
	}
	namespace, name, _ := strings.Cut(network, "/")
	nad := &unstructured.Unstructured{}
	nad.SetGroupVersionKind(networkAttachmentDefinitionGVK)
	err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, nad)
	switch {
	case apierrors.IsNotFound(err):
		return fmt.Sprintf("NetworkAttachmentDefinition %s does not exist; an administrator must create the shared RoCE NAD", network), nil
	case meta.IsNoMatchError(err):
		return "The cluster does not serve Multus NetworkAttachmentDefinitions; install Multus/SR-IOV to attach environments to RoCE", nil
	case err != nil:
		return "", err
	}
	annotated := nad.GetAnnotations()[vmRoCENADResourceAnnotation]
	switch {
	case annotated == "":
		return fmt.Sprintf("NetworkAttachmentDefinition %s has no %s annotation; an administrator must set it to %q to match --vm-roce-resource",
			network, vmRoCENADResourceAnnotation, resource), nil
	case annotated != resource:
		return fmt.Sprintf("NetworkAttachmentDefinition %s is annotated %s=%q, which does not match the manager's --vm-roce-resource %q; an administrator must align them",
			network, vmRoCENADResourceAnnotation, annotated, resource), nil
	}
	return "", nil
}

// vmRoCECapacityCheck reports why no RoCE VF can be given to the environment:
// no schedulable node matching its selector advertises the resource (a wrong
// resource name, an absent SR-IOV policy, or a lost node), or every advertised
// VF on those nodes is already requested by a pod. Both leave the environment
// Pending with RdmaUnavailable (acceptance 8; design §5.2, §12.2). A healthy
// VMI already running on a Ready node keeps that node eligible even when it is
// cordoned or a selector label drifted: the guest still holds its VF, and only
// replacement placement is restricted. A NotReady guest node stays excluded.
func (r *VMEnvironmentReconciler) vmRoCECapacityCheck(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	vmi *unstructured.Unstructured, resource string,
) (string, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var nodes corev1.NodeList
	if err := reader.List(ctx, &nodes); err != nil {
		return "", err
	}
	selector := vmEffectiveNodeSelector(env, r.Config.GPUModelLabel)
	tolerated := vmGPUToleratedTaintKey(env)
	guestNode := ""
	if vmi != nil && vmiPhase(vmi) == vmiPhaseRunning {
		guestNode = vmiNode(vmi)
	}
	eligible := make(map[string]struct{}, len(nodes.Items))
	var total int64
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if node.Name != guestNode || !vmNodeReady(node) {
			if !vmNodeMatchesSelector(node, selector) || !vmNodeSchedulable(node, tolerated) {
				continue
			}
		}
		eligible[node.Name] = struct{}{}
		if quantity, ok := node.Status.Allocatable[corev1.ResourceName(resource)]; ok {
			total += quantity.Value()
		}
	}
	if total == 0 {
		return fmt.Sprintf("No schedulable node matching the environment's node selector advertises the extended resource %q; check the SR-IOV node policy and the manager's --vm-roce-resource", resource), nil
	}
	var pods corev1.PodList
	if err := reader.List(ctx, &pods); err != nil {
		return "", err
	}
	used := vmRoCERequests(&pods, env, resource, eligible)
	if used >= total {
		return fmt.Sprintf("All %d %s device(s) advertised by the eligible nodes are in use; no RoCE VF is free", total, resource), nil
	}
	return "", nil
}

// vmGPUAndRoCECommonNodeCheck reports why no schedulable node matching the
// environment's selector can host both its requested GPU cards and a RoCE VF,
// or "" when at least one node can. The GPU and RoCE capacity checks each find
// a node for their own resource; a virtual machine needs both on the same node,
// so their eligible node sets must intersect before PlatformReady reports
// ready. The selector and scheduling rules match those checks, and the
// environment's own launcher pod does not count against its own capacity.
func (r *VMEnvironmentReconciler) vmGPUAndRoCECommonNodeCheck(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	cfg VMEnvironmentControllerConfig, vmi *unstructured.Unstructured,
) (string, error) {
	req, descriptor, gpu := vmGPUActiveDescriptor(env)
	if !gpu || !vmRoCESpec(env) {
		return "", nil
	}
	cfg = cfg.defaulted()
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var nodes corev1.NodeList
	if err := reader.List(ctx, &nodes); err != nil {
		return "", err
	}
	var pods corev1.PodList
	if err := reader.List(ctx, &pods); err != nil {
		return "", err
	}
	selector := vmEffectiveNodeSelector(env, cfg.GPUModelLabel)
	guestNode := ""
	if vmi != nil && vmiPhase(vmi) == vmiPhaseRunning {
		guestNode = vmiNode(vmi)
	}
	roceResource := cfg.RoCEResource
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if !vmNodeMatchesSelector(node, selector) {
			continue
		}
		if node.Name != guestNode || !vmNodeReady(node) {
			if !vmNodeSchedulable(node, descriptor.deviceResource) {
				continue
			}
		}
		gpuFree := vmNodeGPUAllocatable(node, descriptor.deviceResource) -
			vmGPUAllocatedOnNode(&pods, env, node.Name, descriptor.deviceResource)
		if gpuFree < int64(req.count) {
			continue
		}
		roceFree := vmNodeGPUAllocatable(node, roceResource) -
			vmRoCERequests(&pods, env, roceResource, map[string]struct{}{node.Name: {}})
		if roceFree < 1 {
			continue
		}
		return "", nil
	}
	selectorText := ""
	if len(selector) > 0 {
		selectorText = fmt.Sprintf(" matching the environment's node selector %s", vmFormatNodeSelector(selector))
	}
	return fmt.Sprintf("No schedulable node%s has both %d free %s card(s) and a free %s VF; the GPU and RoCE VF must be placed on the same node",
		selectorText, req.count, descriptor.deviceResource, roceResource), nil
}

// vmRoCERequests sums the resource requested by pods that can still hold a
// device on an eligible node: completed pods no longer occupy one, a pod the
// scheduler has not bound to a node holds none, a pod bound to a node that is
// not ready or does not match the environment's selector holds none the
// environment can use, and the environment's own pods are excluded so a guest
// that already holds its VF still sees capacity. A terminating pod is counted
// until its object is gone, because the scheduler keeps counting its request
// until then.
func vmRoCERequests(pods *corev1.PodList, env *aiv1alpha1.VMEnvironment, resource string, eligible map[string]struct{}) int64 {
	var used int64
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		if pod.Spec.NodeName == "" {
			continue
		}
		if _, ok := eligible[pod.Spec.NodeName]; !ok {
			continue
		}
		if pod.Namespace == env.Namespace && pod.Labels[vmEnvironmentLabelKey] == env.Name {
			continue
		}
		for j := range pod.Spec.Containers {
			if quantity, ok := pod.Spec.Containers[j].Resources.Requests[corev1.ResourceName(resource)]; ok {
				used += quantity.Value()
			}
		}
	}
	return used
}

// vmRoCEPrefixLength derives the guest's prefix length from the pool's
// nadTemplate subnet when the pool has one, falling back to /24 for the usual
// address-only RoCE pool.
func vmRoCEPrefixLength(pool *ipamv1alpha1.IPPool) int {
	if pool != nil && pool.Spec.NADTemplate != nil {
		if _, network, err := net.ParseCIDR(pool.Spec.NADTemplate.Subnet); err == nil {
			ones, _ := network.Mask.Size()
			return ones
		}
	}
	return vmRoCEDefaultPrefixLength
}

// networkAttachmentDefinitionKindServed reports whether the cluster serves
// Multus's NAD kind, without failing startup when it does not.
func networkAttachmentDefinitionKindServed(mapper meta.RESTMapper) bool {
	if mapper == nil {
		return false
	}
	_, err := mapper.RESTMapping(networkAttachmentDefinitionGVK.GroupKind(), networkAttachmentDefinitionGVK.Version)
	return err == nil
}

// vmRoCEUpArgs renders the arguments handed to the guest's roce-up script:
// the address with its prefix, then the MTU.
func vmRoCEUpArgs(roce *vmRoCEAttachment) string {
	return fmt.Sprintf("%s/%d %d", roce.Address, roce.PrefixLength, roce.MTU)
}

// vmRoCEUpCommand is the cloud-init runcmd line that invokes the guest script
// with its parameters and records its output.
func vmRoCEUpCommand(roce *vmRoCEAttachment) string {
	return fmt.Sprintf("%s %s 2>&1 | tee /var/log/roce-up.log", vmRoCEUpScriptPath, vmRoCEUpArgs(roce))
}

// vmRoCEUpScript is the idempotent guest-side script written by cloud-init.
// It installs linux-modules-extra and loads mlx5_ib when the image lacks the
// module, finds the VF by its mlx5_core driver, sets the MTU and brings it up,
// and adds the address only when it is not already present. Every step is safe
// to repeat on a later boot.
func vmRoCEUpScript() string {
	return strings.Join([]string{
		"#!/bin/sh",
		"# Configure the RoCE VF passed through to this guest (cubestack).",
		"set -u",
		`ADDR="${1:?usage: roce-up <address>/<prefix> [mtu]}"`,
		`MTU="${2:-1500}"`,
		`log() { echo "roce-up: $*"; }`,
		`if ! modprobe mlx5_ib 2>/dev/null; then`,
		`  log "mlx5_ib unavailable; installing linux-modules-extra-$(uname -r)"`,
		`  apt-get update -qq || true`,
		`  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "linux-modules-extra-$(uname -r)" || log "warning: linux-modules-extra install failed"`,
		`  depmod -a 2>/dev/null || true`,
		`  modprobe mlx5_ib || log "warning: mlx5_ib is still unavailable"`,
		`fi`,
		`vf=""`,
		`i=0`,
		`while [ "$i" -lt 40 ]; do`,
		`  for net in /sys/class/net/*; do`,
		`    driver=$(basename "$(readlink "$net/device/driver" 2>/dev/null)" 2>/dev/null)`,
		`    if [ "$driver" = "mlx5_core" ]; then vf=$(basename "$net"); break; fi`,
		`  done`,
		`  [ -n "$vf" ] && break`,
		`  i=$((i + 1))`,
		`  sleep 3`,
		`done`,
		`if [ -z "$vf" ]; then log "no mlx5_core interface found"; exit 1; fi`,
		`ip link set "$vf" mtu "$MTU"`,
		`ip link set "$vf" up`,
		`if ip -4 addr show dev "$vf" | grep -qF " ${ADDR%/*}/"; then`,
		`  log "$ADDR already on $vf"`,
		`else`,
		`  ip addr add "$ADDR" dev "$vf"`,
		`fi`,
		`ip -br addr show dev "$vf"`,
		`ibv_devinfo -v 2>&1 | head -n 40 || true`,
	}, "\n")
}

// validateVMRoCEConfig rejects a RoCE resource or shared NAD name the cluster
// could not honour. The resource name reaches the VirtualMachine verbatim, so it
// must be a qualified name; the NAD name is namespace/name the renderer writes
// into the VMI's multus network.
func validateVMRoCEConfig(cfg VMEnvironmentControllerConfig) error {
	if errs := validation.IsQualifiedName(cfg.RoCEResource); len(errs) > 0 {
		return fmt.Errorf("--vm-roce-resource must be a qualified extended resource name, got %q: %s",
			cfg.RoCEResource, strings.Join(errs, "; "))
	}
	namespace, name, ok := strings.Cut(cfg.RoCENetwork, "/")
	if !ok || namespace == "" || name == "" {
		return fmt.Errorf("--vm-roce-nad must be namespace/name, got %q", cfg.RoCENetwork)
	}
	if errs := validation.IsDNS1123Subdomain(namespace); len(errs) > 0 {
		return fmt.Errorf("--vm-roce-nad namespace %q is invalid: %s", namespace, strings.Join(errs, "; "))
	}
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return fmt.Errorf("--vm-roce-nad name %q is invalid: %s", name, strings.Join(errs, "; "))
	}
	return nil
}
