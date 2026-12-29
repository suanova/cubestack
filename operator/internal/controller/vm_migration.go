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
	"encoding/hex"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ipamv1alpha1 "github.com/suanova/cubestack/api/ipam/v1alpha1"
	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	// vmMigrateRequestedAnnotation is the user's request to live-migrate the
	// guest. Its value is an RFC 3339 timestamp; the VM carries the timestamp
	// it has already processed, which is what makes a repeated reconcile a
	// no-op.
	vmMigrateRequestedAnnotation = "ai.cubestack.io/migrate-requested-at"

	// vmMigrateProcessedAnnotation is the migration request the controller has
	// already acted on, whether it accepted or rejected it.
	vmMigrateProcessedAnnotation = "ai.cubestack.io/migrate-processed-at"

	// vmMigrationObjectInfix separates the environment name from the request
	// digest in the derived VirtualMachineInstanceMigration name.
	vmMigrationObjectInfix = "-mig-"

	// The two request-time refusal reasons. They reject one request and never
	// change LiveMigratable: the guest itself is still movable, just not now.
	reasonNoCompatibleNode = "NoCompatibleNode"
	reasonSubnetMismatch   = "SubnetMismatch"
	// reasonMigrationNotRunning refuses a request with no running guest to move.
	reasonMigrationNotRunning = "NotRunning"

	// The VMMigrationStatus state values.
	vmMigrationStatePending   = "Pending"
	vmMigrationStateRunning   = "Running"
	vmMigrationStateSucceeded = "Succeeded"
	vmMigrationStateFailed    = "Failed"
	vmMigrationStateRejected  = "Rejected"

	// The eviction strategies the VirtualMachine template renders.
	vmEvictionStrategyLiveMigrate = "LiveMigrate"
	vmEvictionStrategyNone        = "None"

	// The event reasons §12.1 names for migration transitions.
	reasonMigrated          = "Migrated"
	reasonMigrationFailed   = "MigrationFailed"
	reasonMigrationRejected = "MigrationRejected"

	// KubeVirt's node labels describing a node's host-model CPU. Two nodes
	// without the same model and required-feature set cannot take a
	// host-model guest from each other. The prefix is KubeVirt's own; the
	// controller only reads these labels to report the precondition and never
	// writes them.
	vmCPUHostModelLabelPrefix         = "host-model-cpu.node.kubevirt.io/"
	vmCPURequiredFeatureLabelPrefix   = "host-model-required-features.node.kubevirt.io/"
	vmCPUVendorLabelPrefix            = "cpu-vendor.node.kubevirt.io/"
	vmMigrationVMINameField           = "vmiName"
	vmMigrationStateField             = "migrationState"
	vmMigrationSourceNodeField        = "sourceNode"
	vmMigrationTargetNodeField        = "targetNode"
	vmMigrationEndTimestampField      = "endTimestamp"
	vmMigrationCompletedField         = "completed"
	vmMigrationFailedField            = "failed"
	vmMigrationSucceededPhase         = "Succeeded"
	vmMigrationFailedPhase            = "Failed"
	vmMigrationRunningPhase           = "Running"
	vmMigrationPendingMessage         = "The migration is pending"
	vmMigrationRunningMessage         = "The migration is running"
	vmMigrationSucceededFallback      = "The guest was migrated"
	vmMigrationFailedFallback         = "KubeVirt reported a failed migration"
	vmMigrationRejectedFallback       = "the guest cannot be live-migrated"
	vmMigrationNotRunningMessage      = "The guest is not running on a node, so it cannot be live-migrated"
	vmMigrationNoNodeMessagePlain     = "No other ready, schedulable node can host the guest"
	vmMigrationInsufficientResources  = "No matching node has enough free CPU and memory for the guest"
	vmMigrationUnknownSubnetReason    = "The underlay subnet of pool %q is not known, so no target node can be shown to share the guest's layer-2 segment"
	vmMigrationOffSubnetReason        = "Node %s is not on underlay subnet %s of pool %q"
	vmMigrationSelectorMismatchReason = "No other ready, schedulable node matches the environment's node selector %s"
)

// vmListNodes reads the cluster's nodes through the direct reader, matching
// ::vmGPUNodeCheck. The list is used for the CPU compatibility verdict and the
// migration target check.
func (r *VMEnvironmentReconciler) vmListNodes(ctx context.Context) ([]corev1.Node, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	if reader == nil {
		return nil, nil
	}
	var nodes corev1.NodeList
	if err := reader.List(ctx, &nodes); err != nil {
		return nil, err
	}
	return nodes.Items, nil
}

// vmSystemDiskShared reports whether the system disk can follow the guest
// during a live migration: its claim must be a ReadWriteMany Block volume. A
// claim that does not exist yet reports the shape the platform creates it
// with, so a not-yet-cloned environment is not marked immovable.
func vmSystemDiskShared(claim *corev1.PersistentVolumeClaim) bool {
	if claim == nil {
		return true
	}
	if claim.Spec.VolumeMode == nil || *claim.Spec.VolumeMode != corev1.PersistentVolumeBlock {
		return false
	}
	return slices.Contains(claim.Spec.AccessModes, corev1.ReadWriteMany)
}

// vmCPUSignature is the host-model CPU fingerprint KubeVirt requires a target
// node to share with the source for an unpinned guest.
type vmCPUSignature struct {
	model    string
	vendor   string
	features []string
}

func vmNodeCPUSignature(node *corev1.Node) (vmCPUSignature, bool) {
	var sig vmCPUSignature
	for key := range node.Labels {
		switch {
		case strings.HasPrefix(key, vmCPUHostModelLabelPrefix):
			sig.model = strings.TrimPrefix(key, vmCPUHostModelLabelPrefix)
		case strings.HasPrefix(key, vmCPURequiredFeatureLabelPrefix):
			sig.features = append(sig.features, strings.TrimPrefix(key, vmCPURequiredFeatureLabelPrefix))
		case strings.HasPrefix(key, vmCPUVendorLabelPrefix):
			sig.vendor = strings.TrimPrefix(key, vmCPUVendorLabelPrefix)
		}
	}
	if sig.model == "" && sig.vendor == "" && len(sig.features) == 0 {
		return sig, false
	}
	slices.Sort(sig.features)
	return sig, true
}

func (s vmCPUSignature) same(other vmCPUSignature) bool {
	return s.model == other.model && s.vendor == other.vendor && slices.Equal(s.features, other.features)
}

// vmCPUMigrationCompatible reports whether every schedulable node the guest can
// land on shares the source node's host-model CPU signature. KubeVirt refuses a
// host-model migration between unlike CPU models (V-5), so a heterogeneous pool
// is reported as CpuModelUnpinned instead of letting the request fail after it
// is accepted. A pool with no host-model labels (an envtest cluster, or a
// KubeVirt that does not publish them) is treated as compatible: there is no
// evidence of a mismatch to refuse on.
func vmCPUMigrationCompatible(nodes []corev1.Node, env *aiv1alpha1.VMEnvironment,
	cfg VMEnvironmentControllerConfig, vmi *unstructured.Unstructured,
) bool {
	selector := vmEffectiveNodeSelector(env, cfg.GPUModelLabel)
	tolerated := vmGPUToleratedTaintKey(env)
	sourceNode := ""
	if vmi != nil {
		sourceNode = vmiNode(vmi)
	}
	// The source node is resolved by name before the selector is applied: the
	// guest still runs there if the node lost the selector label, and its CPU
	// model is what the targets are compared against.
	var candidates []*corev1.Node
	var source *corev1.Node
	for i := range nodes {
		node := &nodes[i]
		if node.Name == sourceNode {
			source = node
		}
		if !vmNodeMatchesSelector(node, selector) || !vmNodeSchedulable(node, tolerated) {
			continue
		}
		candidates = append(candidates, node)
	}
	reference := source
	if reference == nil {
		if len(candidates) <= 1 {
			return true
		}
		reference = candidates[0]
	}
	refSig, refKnown := vmNodeCPUSignature(reference)
	for _, candidate := range candidates {
		if candidate.Name == reference.Name {
			continue
		}
		sig, known := vmNodeCPUSignature(candidate)
		if known != refKnown {
			return false
		}
		if known && !refSig.same(sig) {
			return false
		}
	}
	return true
}

// vmMigrationTargetRefusal reports the request-time precondition that stops the
// guest migrating now, or "" when a target exists. It never changes the
// LiveMigratable condition: these are facts about this moment, not the guest.
func (r *VMEnvironmentReconciler) vmMigrationTargetRefusal(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	nodes []corev1.Node, sourceNode string,
) (string, string, error) {
	cfg := r.Config.defaulted()
	selector := vmEffectiveNodeSelector(env, cfg.GPUModelLabel)
	tolerated := vmGPUToleratedTaintKey(env)
	var candidates []*corev1.Node
	for i := range nodes {
		node := &nodes[i]
		if node.Name == sourceNode || !vmNodeMatchesSelector(node, selector) || !vmNodeSchedulable(node, tolerated) {
			continue
		}
		candidates = append(candidates, node)
	}
	if len(candidates) == 0 {
		if len(selector) > 0 {
			return reasonNoCompatibleNode,
				fmt.Sprintf(vmMigrationSelectorMismatchReason, vmFormatNodeSelector(selector)), nil
		}
		return reasonNoCompatibleNode, vmMigrationNoNodeMessagePlain, nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var pods corev1.PodList
	if reader != nil {
		if err := reader.List(ctx, &pods); err != nil {
			return "", "", err
		}
	}
	var fitting []*corev1.Node
	for _, node := range candidates {
		if vmNodeFreeForGuest(node, &pods, env) {
			fitting = append(fitting, node)
		}
	}
	if len(fitting) == 0 {
		return reasonNoCompatibleNode, fmt.Sprintf("%s (%s CPU, %s memory)",
			vmMigrationInsufficientResources, env.Spec.Resources.CPU, env.Spec.Resources.Memory), nil
	}
	underlay := vmUnderlaySpec(env)
	if underlay == nil {
		return "", "", nil
	}
	subnet, err := r.vmUnderlaySubnet(ctx, underlay.Pool)
	if err != nil {
		return "", "", err
	}
	if subnet == "" {
		return reasonSubnetMismatch, fmt.Sprintf(vmMigrationUnknownSubnetReason, underlay.Pool), nil
	}
	for _, node := range fitting {
		if !vmNodeOnSubnet(node, subnet) {
			return reasonSubnetMismatch, fmt.Sprintf(vmMigrationOffSubnetReason, node.Name, subnet, underlay.Pool), nil
		}
	}
	return "", "", nil
}

// vmUnderlaySubnet reads the pool's subnet. Like ::vmUnderlayGateway, the read
// goes through APIReader because IPPool is not watched by this controller.
func (r *VMEnvironmentReconciler) vmUnderlaySubnet(ctx context.Context, poolRef string) (string, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	if reader == nil {
		return "", nil
	}
	var pool ipamv1alpha1.IPPool
	if err := reader.Get(ctx, types.NamespacedName{Name: poolRef}, &pool); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return "", nil
		}
		return "", err
	}
	if pool.Spec.NADTemplate == nil {
		return "", nil
	}
	return pool.Spec.NADTemplate.Subnet, nil
}

func vmNodeOnSubnet(node *corev1.Node, subnet string) bool {
	prefix, err := netip.ParsePrefix(subnet)
	if err != nil {
		return false
	}
	ip := vmNodeInternalIP(node)
	if ip == "" {
		return false
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	return prefix.Contains(addr)
}

func vmNodeInternalIP(node *corev1.Node) string {
	for i := range node.Status.Addresses {
		if node.Status.Addresses[i].Type == corev1.NodeInternalIP {
			return node.Status.Addresses[i].Address
		}
	}
	return ""
}

func vmNodeFreeForGuest(node *corev1.Node, pods *corev1.PodList, env *aiv1alpha1.VMEnvironment) bool {
	wantCPU := vmResourceQuantity(env.Spec.Resources.CPU)
	wantMemory := vmResourceQuantity(env.Spec.Resources.Memory)
	allocCPU := node.Status.Allocatable[corev1.ResourceCPU]
	allocMemory := node.Status.Allocatable[corev1.ResourceMemory]
	usedCPU, usedMemory := vmNodePodRequests(pods, env, node.Name)
	freeCPU := allocCPU.DeepCopy()
	freeCPU.Sub(usedCPU)
	freeMemory := allocMemory.DeepCopy()
	freeMemory.Sub(usedMemory)
	return freeCPU.Cmp(wantCPU) >= 0 && freeMemory.Cmp(wantMemory) >= 0
}

func vmResourceQuantity(raw string) resource.Quantity {
	if raw == "" {
		return resource.Quantity{}
	}
	quantity, err := resource.ParseQuantity(raw)
	if err != nil {
		return resource.Quantity{}
	}
	return quantity
}

func vmNodePodRequests(pods *corev1.PodList, env *aiv1alpha1.VMEnvironment, nodeName string) (resource.Quantity, resource.Quantity) {
	var cpu, memory resource.Quantity
	if pods == nil {
		return cpu, memory
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName != nodeName {
			continue
		}
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		if vmPodIsEnvironmentLauncher(pod, env) {
			continue
		}
		podCPU, podMemory := vmPodResourceRequests(pod)
		cpu.Add(podCPU)
		memory.Add(podMemory)
	}
	return cpu, memory
}

// vmPodResourceRequests applies Kubernetes' scheduling request semantics: the
// sum of regular containers and restartable init sidecars, and for each
// non-restartable init container its own request plus the restartable sidecars
// started before it, taking the larger of that peak and the steady-state total.
// Pod overhead is added as the scheduler does.
func vmPodResourceRequests(pod *corev1.Pod) (resource.Quantity, resource.Quantity) {
	var regularCPU, regularMemory, restartCPU, restartMemory, initPeakCPU, initPeakMemory resource.Quantity
	add := func(container *corev1.Container, cpu, memory *resource.Quantity) {
		if value, ok := container.Resources.Requests[corev1.ResourceCPU]; ok {
			cpu.Add(value)
		}
		if value, ok := container.Resources.Requests[corev1.ResourceMemory]; ok {
			memory.Add(value)
		}
	}
	for i := range pod.Spec.Containers {
		add(&pod.Spec.Containers[i], &regularCPU, &regularMemory)
	}
	for i := range pod.Spec.InitContainers {
		init := &pod.Spec.InitContainers[i]
		if init.RestartPolicy != nil && *init.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			add(init, &regularCPU, &regularMemory)
			add(init, &restartCPU, &restartMemory)
			continue
		}
		peakCPU := restartCPU.DeepCopy()
		peakMemory := restartMemory.DeepCopy()
		add(init, &peakCPU, &peakMemory)
		if peakCPU.Cmp(initPeakCPU) > 0 {
			initPeakCPU = peakCPU
		}
		if peakMemory.Cmp(initPeakMemory) > 0 {
			initPeakMemory = peakMemory
		}
	}
	if initPeakCPU.Cmp(regularCPU) > 0 {
		regularCPU = initPeakCPU
	}
	if initPeakMemory.Cmp(regularMemory) > 0 {
		regularMemory = initPeakMemory
	}
	if value, ok := pod.Spec.Overhead[corev1.ResourceCPU]; ok {
		regularCPU.Add(value)
	}
	if value, ok := pod.Spec.Overhead[corev1.ResourceMemory]; ok {
		regularMemory.Add(value)
	}
	return regularCPU, regularMemory
}

func vmMigrationObjectName(env *aiv1alpha1.VMEnvironment, request string) string {
	digest := sha256.Sum256([]byte(request))
	return derivedName(env.Name, vmMigrationObjectInfix+hex.EncodeToString(digest[:4]))
}

func newVMIMigrationObjectFor(env *aiv1alpha1.VMEnvironment, request string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		apiVersionField: virtualMachineInstanceMigrationGVK.GroupVersion().String(),
		kindField:       virtualMachineInstanceMigrationGVK.Kind,
		metadataField: map[string]any{
			nameField:      vmMigrationObjectName(env, request),
			namespaceField: env.Namespace,
			labelsField:    stringMap(vmLabels(env.Name)),
			annotationsField: map[string]any{
				vmMigrateRequestedAnnotation: request,
			},
		},
		specField: map[string]any{
			vmMigrationVMINameField: env.Name,
		},
	}}
}

func newVMIMigrationObject() *unstructured.Unstructured {
	migration := &unstructured.Unstructured{}
	migration.SetGroupVersionKind(virtualMachineInstanceMigrationGVK)
	return migration
}

// reconcileVMMigration processes the user's migration annotation. The request
// is evaluated once: a matching processed marker on the VM makes every later
// pass a no-op. When accepted, one VirtualMachineInstanceMigration object is
// created under a deterministic name, so a retry after a partial write cannot
// create a second. When refused, nothing is created and the refusal is
// recorded in status.migration, leaving the phase untouched.
func (r *VMEnvironmentReconciler) reconcileVMMigration(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment, state vmRuntimeState) error {
	requested := env.Annotations[vmMigrateRequestedAnnotation]
	processed := ""
	if state.vm != nil {
		processed = state.vm.GetAnnotations()[vmMigrateProcessedAnnotation]
	}
	request := requested
	if request == "" {
		request = processed
	}
	if request == "" {
		return nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	if reader != nil {
		existing := newVMIMigrationObjectFor(env, request)
		err := reader.Get(ctx, client.ObjectKeyFromObject(existing), existing)
		switch {
		case err == nil:
			if !vmOwnedBy(existing, env) {
				return &vmNameConflictError{conflict: vmNameConflict{
					kind: virtualMachineInstanceMigrationGVK.Kind, name: existing.GetName(),
					message: fmt.Sprintf("%s %s/%s already exists and is not controlled by this environment",
						virtualMachineInstanceMigrationGVK.Kind, existing.GetNamespace(), existing.GetName()),
				}}
			}
			if vmiName, _, _ := unstructured.NestedString(existing.Object, specField, vmMigrationVMINameField); vmiName != env.Name {
				return &vmNameConflictError{conflict: vmNameConflict{
					kind: virtualMachineInstanceMigrationGVK.Kind, name: existing.GetName(),
					message: fmt.Sprintf("%s %s/%s already exists for VirtualMachineInstance %q, not %q",
						virtualMachineInstanceMigrationGVK.Kind, existing.GetNamespace(), existing.GetName(), vmiName, env.Name),
				}}
			}
			r.publishVMMigrationFromObject(desired, state, existing, request)
			if requested != "" && processed != requested {
				return r.markVMMigrationProcessed(ctx, env, state.vm, requested)
			}
			return nil
		case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		default:
			return err
		}
	}
	if requested == "" {
		return nil
	}
	if vmMigrationRecorded(&desired.Status, requested, processed) {
		return nil
	}
	if !state.liveMigratable {
		return r.rejectVMMigration(ctx, env, desired, state, requested,
			state.liveMigratableReason, state.liveMigratableMessage)
	}
	if state.vmi == nil || vmiPhase(state.vmi) != vmiPhaseRunning || vmiNode(state.vmi) == "" {
		return r.rejectVMMigration(ctx, env, desired, state, requested,
			reasonMigrationNotRunning, vmMigrationNotRunningMessage)
	}
	sourceNode := vmiNode(state.vmi)
	reason, message, err := r.vmMigrationTargetRefusal(ctx, env, state.nodes, sourceNode)
	if err != nil {
		return err
	}
	if reason != "" {
		return r.rejectVMMigration(ctx, env, desired, state, requested, reason, message)
	}
	migration := newVMIMigrationObjectFor(env, requested)
	if err := ctrl.SetControllerReference(env, migration, r.Scheme); err != nil {
		return err
	}
	if _, err := r.createVMObject(ctx, env, virtualMachineInstanceMigrationGVK.Kind, migration,
		func() client.Object { return newVMIMigrationObjectFor(env, requested) }); err != nil {
		return err
	}
	r.publishVMMigrationFromObject(desired, state, migration, requested)
	return r.markVMMigrationProcessed(ctx, env, state.vm, requested)
}

// vmMigrationRecorded reports whether the stored migration status is the
// result for this request, so a retry need not evaluate it again. A rejection
// the controller could not stamp on the VM — the VM was not observed yet — is
// still recorded in the status, and must not be accepted later unchanged.
func vmMigrationRecorded(status *aiv1alpha1.VMEnvironmentStatus, requested, processed string) bool {
	migration := status.Migration
	if requested == "" || migration == nil || migration.Request != requested {
		return false
	}
	if processed == requested {
		return true
	}
	switch migration.State {
	case vmMigrationStateRejected, vmMigrationStateSucceeded, vmMigrationStateFailed:
		return true
	}
	return false
}

func (r *VMEnvironmentReconciler) rejectVMMigration(ctx context.Context, env, desired *aiv1alpha1.VMEnvironment,
	state vmRuntimeState, request, reason, message string,
) error {
	sourceNode := ""
	if state.vmi != nil {
		sourceNode = vmiNode(state.vmi)
	}
	setVMMigrationStatus(&desired.Status, aiv1alpha1.VMMigrationStatus{
		Request:    request,
		State:      vmMigrationStateRejected,
		SourceNode: sourceNode,
		Reason:     reason,
		Message:    message,
	})
	return r.markVMMigrationProcessed(ctx, env, state.vm, request)
}

func (r *VMEnvironmentReconciler) markVMMigrationProcessed(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	vm *unstructured.Unstructured, request string,
) error {
	if vm == nil || request == "" {
		return nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	if reader == nil {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := newVirtualMachineObject()
		if err := reader.Get(ctx, client.ObjectKeyFromObject(vm), latest); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		if !vmOwnedBy(latest, env) {
			return nil
		}
		annotations := latest.GetAnnotations()
		if annotations[vmMigrateProcessedAnnotation] == request {
			return nil
		}
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[vmMigrateProcessedAnnotation] = request
		latest.SetAnnotations(annotations)
		return r.Update(ctx, latest)
	})
}

func (r *VMEnvironmentReconciler) publishVMMigrationFromObject(desired *aiv1alpha1.VMEnvironment,
	state vmRuntimeState, migration *unstructured.Unstructured, request string,
) {
	phase, _, _ := unstructured.NestedString(migration.Object, statusField, phaseField)
	stateName := vmMigrationStateForPhase(phase)
	completed, _, _ := unstructured.NestedBool(migration.Object, statusField, vmMigrationStateField, vmMigrationCompletedField)
	failed, _, _ := unstructured.NestedBool(migration.Object, statusField, vmMigrationStateField, vmMigrationFailedField)
	if stateName == vmMigrationStatePending && completed {
		stateName = vmMigrationStateSucceeded
	}
	if stateName == vmMigrationStatePending && failed {
		stateName = vmMigrationStateFailed
	}
	sourceNode, _, _ := unstructured.NestedString(migration.Object, statusField, vmMigrationStateField, vmMigrationSourceNodeField)
	targetNode, _, _ := unstructured.NestedString(migration.Object, statusField, vmMigrationStateField, vmMigrationTargetNodeField)
	if state.vmi != nil && sourceNode == "" {
		sourceNode = vmiNode(state.vmi)
	}
	old := desired.Status.Migration
	sameRequest := old != nil && old.Request == request
	if sameRequest && old.State == stateName {
		if sourceNode == "" {
			sourceNode = old.SourceNode
		}
		if targetNode == "" {
			targetNode = old.TargetNode
		}
	}
	next := aiv1alpha1.VMMigrationStatus{
		Request:    request,
		State:      stateName,
		SourceNode: sourceNode,
		TargetNode: targetNode,
		Message:    vmMigrationMessage(migration, stateName, sourceNode, targetNode),
	}
	if stateName == vmMigrationStateFailed {
		next.Reason = reasonMigrationFailed
	}
	// The target node is written only on the pass that sees the migration
	// complete while the guest still exists: later passes observe the guest's
	// node from the VMI, so a stop clearing it or a restart on another node is
	// not overwritten by a historical target.
	justSucceeded := state.vmi != nil && stateName == vmMigrationStateSucceeded &&
		(!sameRequest || old.State != vmMigrationStateSucceeded)
	setVMMigrationStatus(&desired.Status, next)
	if justSucceeded && targetNode != "" {
		desired.Status.Node = targetNode
	}
}

// vmEvictionStrategyFor is the eviction strategy the VirtualMachine template
// renders for the migration verdict.
func vmEvictionStrategyFor(migratable bool) string {
	if migratable {
		return vmEvictionStrategyLiveMigrate
	}
	return vmEvictionStrategyNone
}

// vmEvictionStrategyNote appends the restart requirement to the migration
// verdict message when a running guest still carries an eviction strategy
// different from the one its template now renders. KubeVirt copies the
// template's evictionStrategy into the VMI when it starts and keeps it for the
// instance's lifetime, so the template update alone does not change how a node
// drain treats this guest.
func vmEvictionStrategyNote(vmi *unstructured.Unstructured, migratable bool, message string) string {
	if vmi == nil || vmiPhase(vmi) != vmiPhaseRunning {
		return message
	}
	actual, _, _ := unstructured.NestedString(vmi.Object, specField, "evictionStrategy")
	if actual == "" {
		return message
	}
	desired := vmEvictionStrategyFor(migratable)
	if actual == desired {
		return message
	}
	return fmt.Sprintf("%s; the running guest keeps evictionStrategy %s until it is restarted, so a restart is required to apply %s",
		message, actual, desired)
}

func vmMigrationStateForPhase(phase string) string {
	switch phase {
	case vmMigrationRunningPhase:
		return vmMigrationStateRunning
	case vmMigrationSucceededPhase:
		return vmMigrationStateSucceeded
	case vmMigrationFailedPhase:
		return vmMigrationStateFailed
	default:
		return vmMigrationStatePending
	}
}

func vmMigrationMessage(migration *unstructured.Unstructured, stateName, sourceNode, targetNode string) string {
	switch stateName {
	case vmMigrationStateRunning:
		if sourceNode != "" && targetNode != "" {
			return fmt.Sprintf("The guest is migrating from %s to %s", sourceNode, targetNode)
		}
		return vmMigrationRunningMessage
	case vmMigrationStateSucceeded:
		if sourceNode != "" && targetNode != "" {
			return fmt.Sprintf("The guest migrated from %s to %s", sourceNode, targetNode)
		}
		return vmMigrationSucceededFallback
	case vmMigrationStateFailed:
		return nonEmpty(vmMigrationFailureMessage(migration), vmMigrationFailedFallback)
	default:
		return vmMigrationPendingMessage
	}
}

func vmMigrationFailureMessage(migration *unstructured.Unstructured) string {
	conditions, _, _ := unstructured.NestedSlice(migration.Object, statusField, conditionsField)
	var readyMessage string
	for _, raw := range conditions {
		condition, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		conditionType, _ := condition[typeField].(string)
		message, _ := condition["message"].(string)
		status, _ := condition["status"].(string)
		if conditionType == vmMigrationFailedPhase && status == string(corev1.ConditionTrue) && message != "" {
			return message
		}
		if conditionType == vmiConditionReady && status == string(corev1.ConditionFalse) && message != "" {
			readyMessage = message
		}
	}
	return readyMessage
}

func setVMMigrationStatus(status *aiv1alpha1.VMEnvironmentStatus, next aiv1alpha1.VMMigrationStatus) {
	now := metav1.Now()
	if old := status.Migration; old != nil && old.State == next.State {
		next.LastTransitionTime = old.LastTransitionTime
		if next.LastTransitionTime.IsZero() {
			next.LastTransitionTime = now
		}
	} else {
		next.LastTransitionTime = now
	}
	status.Migration = &next
}

func vmMigrationInProgress(migration *aiv1alpha1.VMMigrationStatus) bool {
	return migration != nil &&
		(migration.State == vmMigrationStatePending || migration.State == vmMigrationStateRunning)
}
