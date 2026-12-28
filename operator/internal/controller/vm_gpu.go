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
	"maps"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	// defaultVMGPUModelLabel is the node label key the MetaX GPU operator writes
	// a card's model to. An install whose operator uses another key overrides it
	// with --vm-gpu-model-label (Q-VM6).
	defaultVMGPUModelLabel = "metax-tech.com/gpu.product"

	// vmGPUDeviceResource is the extended resource MetaX's device plugin exposes
	// for cards bound to vfio-pci. KubeVirt resolves a hostDevice's deviceName to
	// this resource through its permittedHostDevices configuration.
	vmGPUDeviceResource = "metax-tech.com/vfio-gpu"

	// vmGPUHostDeviceNamePrefix names each whole-card passthrough entry. KubeVirt
	// has no count field, so count cards render as count hostDevices entries.
	vmGPUHostDeviceNamePrefix = "gpu"

	// vmMetaxPCIVendorID is the PCI vendor id MetaX devices report, without the
	// 0x prefix. KubeVirt's permittedHostDevices selectors may spell it either
	// way.
	vmMetaxPCIVendorID = "9999"

	// vmMetaxMXC500Model and vmMetaxMXC500PCIProduct name the only card in the
	// support matrix and the PCI product id it reports. The permittedHostDevices
	// selector must carry that product id: a stale product id silently keeps the
	// card away from the guest, so it is GpuUnavailable, not ready.
	vmMetaxMXC500Model      = "MXC500"
	vmMetaxMXC500PCIProduct = "4001"

	// vmGPUMaxCount bounds the whole cards one environment may request. The
	// spec gate refuses anything larger before a render expands the hostDevices
	// list; vmGPUHostDevices clamps defensively for callers that bypass the gate.
	vmGPUMaxCount int32 = 8

	// reasonGuestDriverUnsupported refuses a GPU request the guest-driver matrix
	// does not cover. It is a spec error, never silently rewritten.
	reasonGuestDriverUnsupported = "GuestDriverUnsupported"

	// The three GPU platform diagnostics (design §8.1). All leave the
	// environment Pending, never Failed.
	vmReasonInsufficientGpu   = "InsufficientGpu"
	vmReasonGpuNotReadyOnNode = "GpuNotReadyOnNode"
	vmReasonGpuUnavailable    = "GpuUnavailable"
)

// vmGPURequest is the environment's accelerator request, with the API's
// defaults applied: an omitted vendor is nvidia and an omitted count is one.
type vmGPURequest struct {
	vendor string
	model  string
	count  int32
}

// vmGPUState is one pass's verdict on the environment's GPU request.
type vmGPUState struct {
	// requested is whether the spec asks for a supported GPU. False leaves
	// PlatformReady alone.
	requested bool
	// ready is whether the platform can give the environment the cards it asks
	// for.
	ready bool
	// reason and message are written on PlatformReady.
	reason  string
	message string
}

// vmGPUSpec reads the environment's accelerator request, applying the defaults
// the API server would. A nil gpu block asks for no accelerator.
func vmGPUSpec(env *aiv1alpha1.VMEnvironment) *vmGPURequest {
	gpu := env.Spec.Resources.GPU
	if gpu == nil {
		return nil
	}
	req := &vmGPURequest{vendor: string(gpu.Vendor), model: gpu.Model, count: 1}
	if req.vendor == "" {
		req.vendor = string(aiv1alpha1.AcceleratorVendorNvidia)
	}
	if gpu.Count != nil && *gpu.Count > 0 {
		req.count = *gpu.Count
	}
	return req
}

// vmGPUActive reports whether the environment asks for a GPU the VM form
// supports. A nil or unsupported request renders no passthrough devices.
func vmGPUActive(env *aiv1alpha1.VMEnvironment) bool {
	req := vmGPUSpec(env)
	return req != nil && req.vendor == string(aiv1alpha1.AcceleratorVendorMetax)
}

// vmGPUFindings validates the supported guest-driver matrix: MetaX MXC500 only,
// on Ubuntu 22.04 or 24.04 amd64. A request outside the matrix is refused before
// creation with GuestDriverUnsupported; the vendor is never rewritten.
func vmGPUFindings(env *aiv1alpha1.VMEnvironment, image *aiv1alpha1.VMImage) []vmSpecFinding {
	req := vmGPUSpec(env)
	if req == nil {
		return nil
	}
	var findings []vmSpecFinding
	if req.vendor != string(aiv1alpha1.AcceleratorVendorMetax) {
		findings = append(findings, vmSpecFinding{reason: reasonGuestDriverUnsupported,
			message: fmt.Sprintf("spec.resources.gpu.vendor %q is unsupported: the VM form currently supports `vendor: metax` only", req.vendor)})
	} else if model := strings.TrimSpace(req.model); model != "" && !strings.EqualFold(model, vmMetaxMXC500Model) {
		findings = append(findings, vmSpecFinding{reason: reasonGuestDriverUnsupported,
			message: fmt.Sprintf("spec.resources.gpu.model %q is unsupported: the VM form currently supports MetaX %s only", req.model, vmMetaxMXC500Model)})
	}
	if req.count > vmGPUMaxCount {
		findings = append(findings, vmSpecFinding{reason: reasonNotSupported,
			message: fmt.Sprintf("spec.resources.gpu.count %d exceeds the supported maximum of %d whole cards", req.count, vmGPUMaxCount)})
	}
	if image == nil {
		return findings
	}
	if !vmGuestDriverSupported(image.Spec.OS, image.Spec.OSVersion, image.Spec.Architecture) {
		findings = append(findings, vmSpecFinding{reason: reasonGuestDriverUnsupported,
			message: fmt.Sprintf("guest OS %s/%s (%s) is outside the guest-driver support matrix; supported guests are Ubuntu 22.04 and 24.04 (amd64)",
				image.Spec.OS, image.Spec.OSVersion, image.Spec.Architecture)})
	}
	return findings
}

// vmGuestDriverSupported reports whether the image's guest OS, version and
// architecture are covered by the VM GPU support matrix (design §7.7).
func vmGuestDriverSupported(os, version, architecture string) bool {
	if !strings.EqualFold(os, "ubuntu") || !strings.EqualFold(architecture, "amd64") {
		return false
	}
	switch version {
	case "22.04", "24.04":
		return true
	default:
		return false
	}
}

// vmGPUModelLabelKey is the node label key the GPU model is written under,
// configured by the chart and defaulted here.
func vmGPUModelLabelKey(cfg VMEnvironmentControllerConfig) string {
	cfg = cfg.defaulted()
	return cfg.GPUModelLabel
}

// vmGPUModelCanonical returns a requested MetaX model in the support matrix's
// spelling: a case variant of MXC500 is written MXC500 so the node label
// selector and conflict reporting use the value the node label carries.
func vmGPUModelCanonical(model string) string {
	model = strings.TrimSpace(model)
	if strings.EqualFold(model, vmMetaxMXC500Model) {
		return vmMetaxMXC500Model
	}
	return model
}

// vmGPURequestedModel is the MetaX model a request resolves to: an omitted model
// asks for the only supported card, MXC500, exactly as validation and the PCI
// selector check treat it. A case variant is canonicalised to the spelling the
// node label carries.
func vmGPURequestedModel(req *vmGPURequest) string {
	model := vmGPUModelCanonical(req.model)
	if model == "" {
		return vmMetaxMXC500Model
	}
	return model
}

// vmEffectiveNodeSelector is the selector the VMI pod is rendered with: the
// spec's nodeSelector with the GPU model label added, overriding a conflicting
// entry because the model is the more specific request (design §8.4). An omitted
// model resolves to MXC500, so it is pinned to MXC500 nodes like an explicit
// request.
func vmEffectiveNodeSelector(env *aiv1alpha1.VMEnvironment, modelLabel string) map[string]string {
	selector := make(map[string]string, len(env.Spec.NodeSelector)+1)
	maps.Copy(selector, env.Spec.NodeSelector)
	req := vmGPUSpec(env)
	if req != nil && req.vendor == string(aiv1alpha1.AcceleratorVendorMetax) {
		if modelLabel == "" {
			modelLabel = defaultVMGPUModelLabel
		}
		selector[modelLabel] = vmGPURequestedModel(req)
	}
	return selector
}

// vmGPUModelSelectorConflict describes a nodeSelector entry the GPU model
// overrides, or "" when there is no conflict.
func vmGPUModelSelectorConflict(env *aiv1alpha1.VMEnvironment, modelLabel string) string {
	req := vmGPUSpec(env)
	if req == nil || req.vendor != string(aiv1alpha1.AcceleratorVendorMetax) {
		return ""
	}
	if modelLabel == "" {
		modelLabel = defaultVMGPUModelLabel
	}
	model := vmGPURequestedModel(req)
	selected, ok := env.Spec.NodeSelector[modelLabel]
	if !ok || selected == model {
		return ""
	}
	return fmt.Sprintf("spec.resources.gpu.model %q overrides spec.nodeSelector[%q]=%q; the model wins",
		model, modelLabel, selected)
}

// vmAcceptedConditionMessage is the Accepted=True message: the as-written
// sentence, plus the GPU model override notice when one applies.
func vmAcceptedConditionMessage(env *aiv1alpha1.VMEnvironment, cfg VMEnvironmentControllerConfig) string {
	message := "The spec is applied as written"
	if conflict := vmGPUModelSelectorConflict(env, vmGPUModelLabelKey(cfg)); conflict != "" {
		message += "; " + conflict
	}
	return message
}

// vmGPUHostDevices renders one hostDevices entry per requested whole card.
func vmGPUHostDevices(count int32) []any {
	if count < 1 {
		count = 1
	}
	// Defensive bound: the spec gate refuses a larger count, but this helper
	// must never expand an unbounded list when called directly.
	if count > vmGPUMaxCount {
		count = vmGPUMaxCount
	}
	devices := make([]any, 0, count)
	for i := int32(0); i < count; i++ {
		devices = append(devices, map[string]any{
			nameField:    fmt.Sprintf("%s%d", vmGPUHostDeviceNamePrefix, i),
			"deviceName": vmGPUDeviceResource,
		})
	}
	return devices
}

// vmGPUKubeVirtCheck reports why the KubeVirt installation cannot resolve the
// GPU resource, or "" when it has a MetaX permittedHostDevices entry with
// externalResourceProvider set. A missing entry or a selector that does not
// match MetaX hardware is GpuUnavailable: the administrator's configuration is
// wrong, not the environment's spec.
func (r *VMEnvironmentReconciler) vmGPUKubeVirtCheck(ctx context.Context, cfg VMEnvironmentControllerConfig,
	req *vmGPURequest,
) (string, error) {
	kubeVirt := &unstructured.Unstructured{}
	kubeVirt.SetGroupVersionKind(kubeVirtGVK)
	err := r.Get(ctx, types.NamespacedName{Namespace: cfg.KubeVirtNamespace, Name: cfg.KubeVirtName}, kubeVirt)
	switch {
	case meta.IsNoMatchError(err), apierrors.IsNotFound(err):
		return fmt.Sprintf("KubeVirt installation %s/%s is not available; install KubeVirt to pass GPUs through",
			cfg.KubeVirtNamespace, cfg.KubeVirtName), nil
	case err != nil:
		return "", err
	}
	raw, _, err := unstructured.NestedSlice(kubeVirt.Object, "spec", "configuration", "permittedHostDevices", "pciHostDevices")
	if err != nil {
		return "", err
	}
	var selectors []string
	for _, item := range raw {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if resourceName, _ := entry["resourceName"].(string); resourceName != vmGPUDeviceResource {
			continue
		}
		if external, _ := entry["externalResourceProvider"].(bool); !external {
			continue
		}
		selector, _ := entry["pciVendorSelector"].(string)
		selectors = append(selectors, selector)
	}
	if len(selectors) == 0 {
		return fmt.Sprintf("KubeVirt permittedHostDevices has no %s entry with externalResourceProvider: true; an administrator must add one with the card's PCI ID (MetaX vendor 0x%s)",
			vmGPUDeviceResource, vmMetaxPCIVendorID), nil
	}
	expectedProduct := vmGPUExpectedPCIProduct(req.model)
	if slices.ContainsFunc(selectors, func(selector string) bool {
		vendor, product, ok := vmGPUParsePCISelector(selector)
		return ok && vendor == vmMetaxPCIVendorID && (expectedProduct == "" || product == expectedProduct)
	}) {
		return "", nil
	}
	if slices.ContainsFunc(selectors, vmGPUPCISelectorIsMetaX) {
		model := strings.TrimSpace(req.model)
		if model == "" {
			model = vmMetaxMXC500Model
		}
		return fmt.Sprintf("KubeVirt permittedHostDevices entry for %s has PCI selector(s) %s, which do not match the requested MetaX %s hardware (expected %s:%s); correct pciVendorSelector to the card's PCI ID",
			vmGPUDeviceResource, strings.Join(selectors, ", "), model, vmMetaxPCIVendorID, expectedProduct), nil
	}
	return fmt.Sprintf("KubeVirt permittedHostDevices entry for %s has PCI selector(s) %s, which do not match a MetaX device (vendor 0x%s); correct pciVendorSelector to the card's PCI ID",
		vmGPUDeviceResource, strings.Join(selectors, ", "), vmMetaxPCIVendorID), nil
}

// vmGPUExpectedPCIProduct returns the PCI product id the requested model
// reports, or "" when the model has none in the support matrix. An omitted
// model takes the only supported card, MXC500, so it is validated the same way
// as a request that names it.
func vmGPUExpectedPCIProduct(model string) string {
	model = strings.TrimSpace(model)
	if model == "" || strings.EqualFold(model, vmMetaxMXC500Model) {
		return vmMetaxMXC500PCIProduct
	}
	return ""
}

// vmGPUParsePCISelector splits a KubeVirt pciVendorSelector into its
// lower-cased vendor and product halves, tolerating an optional 0x prefix and
// surrounding whitespace.
func vmGPUParsePCISelector(selector string) (string, string, bool) {
	parts := strings.Split(strings.TrimSpace(selector), ":")
	if len(parts) != 2 {
		return "", "", false
	}
	vendor := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(parts[0])), "0x")
	product := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(parts[1])), "0x")
	if len(vendor) != 4 || len(product) != 4 {
		return "", "", false
	}
	if _, err := strconv.ParseUint(vendor, 16, 16); err != nil {
		return "", "", false
	}
	if _, err := strconv.ParseUint(product, 16, 16); err != nil {
		return "", "", false
	}
	return vendor, product, true
}

// vmGPUPCISelectorIsMetaX reports whether a KubeVirt pciVendorSelector names a
// MetaX PCI device: vendor 9999 and a 4-digit hexadecimal product id, with an
// optional 0x prefix on either half.
func vmGPUPCISelectorIsMetaX(selector string) bool {
	vendor, _, ok := vmGPUParsePCISelector(selector)
	return ok && vendor == vmMetaxPCIVendorID
}

// vmGPUNodeCheck reports why a node cannot give the environment its cards, or
// "" when one matching ready, schedulable node has count free. A healthy VMI
// already running on a Ready node keeps that node eligible even when it is
// cordoned: only replacement placement is blocked. A node without the device
// resource is GpuNotReadyOnNode; a node whose cards are all allocated is
// InsufficientGpu.
func (r *VMEnvironmentReconciler) vmGPUNodeCheck(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	cfg VMEnvironmentControllerConfig, req *vmGPURequest, vmi *unstructured.Unstructured,
) (string, string, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var nodes corev1.NodeList
	if err := reader.List(ctx, &nodes); err != nil {
		return "", "", err
	}
	selector := vmEffectiveNodeSelector(env, vmGPUModelLabelKey(cfg))
	guestNode := ""
	if vmi != nil && vmiPhase(vmi) == vmiPhaseRunning {
		guestNode = vmiNode(vmi)
	}
	var candidates []*corev1.Node
	matched := false
	for i := range nodes.Items {
		node := &nodes.Items[i]
		guest := node.Name == guestNode && vmNodeReady(node)
		if !guest && !vmNodeMatchesSelector(node, selector) {
			continue
		}
		matched = true
		if guest || vmNodeSchedulable(node, vmGPUActive(env)) {
			candidates = append(candidates, node)
		}
	}
	if !matched {
		if len(selector) > 0 {
			return vmReasonGpuNotReadyOnNode, fmt.Sprintf("No node matches the environment's node selector %s, so no node can supply %s",
				vmFormatNodeSelector(selector), vmGPUDeviceResource), nil
		}
		return vmReasonGpuNotReadyOnNode, fmt.Sprintf("No node advertises %s; the node must enable IOMMU and bind the GPU to vfio-pci", vmGPUDeviceResource), nil
	}
	if len(candidates) == 0 {
		if len(selector) > 0 {
			return vmReasonGpuNotReadyOnNode, fmt.Sprintf("No ready, schedulable node whose taints the VM pod tolerates matches the environment's node selector %s, so no node can supply %s",
				vmFormatNodeSelector(selector), vmGPUDeviceResource), nil
		}
		return vmReasonGpuNotReadyOnNode, fmt.Sprintf("No ready, schedulable node whose taints the VM pod tolerates advertises %s; the node must enable IOMMU and bind the GPU to vfio-pci", vmGPUDeviceResource), nil
	}

	free := map[string]int64{}
	var total int64
	for _, node := range candidates {
		quantity, ok := node.Status.Allocatable[corev1.ResourceName(vmGPUDeviceResource)]
		if !ok || quantity.Value() <= 0 {
			continue
		}
		total += quantity.Value()
		free[node.Name] = quantity.Value()
	}
	if total == 0 {
		return vmReasonGpuNotReadyOnNode, fmt.Sprintf("No matching node advertises %s; the node must have IOMMU enabled, the GPU bound to vfio-pci, and KubeVirt permittedHostDevices covering the card's PCI ID", vmGPUDeviceResource), nil
	}

	var pods corev1.PodList
	if err := reader.List(ctx, &pods); err != nil {
		return "", "", err
	}
	for _, node := range candidates {
		if _, ok := free[node.Name]; !ok {
			continue
		}
		free[node.Name] -= vmGPUAllocatedOnNode(&pods, env, node.Name)
	}
	var best int64
	for _, available := range free {
		if available > best {
			best = available
		}
	}
	if best < int64(req.count) {
		return vmReasonInsufficientGpu, fmt.Sprintf("Only %d of the %d requested %s card(s) are free on the best matching node; wait for cards to be released",
			best, req.count, vmGPUDeviceResource), nil
	}
	return "", "", nil
}

// vmNodeSchedulable reports whether the scheduler can place the rendered VM pod
// on the node: the node is not cordoned, reports Ready, and carries no
// NoSchedule or NoExecute taint the pod would need a toleration for.
func vmNodeSchedulable(node *corev1.Node, gpu bool) bool {
	return !node.Spec.Unschedulable && vmNodeReady(node) && vmNodeTaintsTolerated(node, gpu)
}

// vmNodeTaintsTolerated reports whether the scheduler can place the rendered VM
// pod on the node. Only a GPU environment's VM template carries an explicit
// Exists/NoSchedule toleration for vmGPUDeviceResource, so a NoSchedule taint on
// that key does not block placement when gpu is true. Any other NoSchedule or
// NoExecute taint keeps the scheduler away. PreferNoSchedule is only a
// preference and does not block placement.
func vmNodeTaintsTolerated(node *corev1.Node, gpu bool) bool {
	for i := range node.Spec.Taints {
		taint := node.Spec.Taints[i]
		if gpu && taint.Effect == corev1.TaintEffectNoSchedule && taint.Key == vmGPUDeviceResource {
			continue
		}
		if taint.Effect == corev1.TaintEffectNoSchedule || taint.Effect == corev1.TaintEffectNoExecute {
			return false
		}
	}
	return true
}

// vmNodeReady reports whether the node's Ready condition is true.
func vmNodeReady(node *corev1.Node) bool {
	for i := range node.Status.Conditions {
		if node.Status.Conditions[i].Type == corev1.NodeReady {
			return node.Status.Conditions[i].Status == corev1.ConditionTrue
		}
	}
	return false
}

// vmNodeGPUAllocatable is the node's advertised whole-GPU capacity.
func vmNodeGPUAllocatable(node *corev1.Node) int64 {
	quantity, ok := node.Status.Allocatable[corev1.ResourceName(vmGPUDeviceResource)]
	if !ok {
		return 0
	}
	return quantity.Value()
}

// vmGPUNodeChanged reports whether a node update can change a scheduling or
// live-migration verdict: its labels (including the host-model CPU signature
// and node selectors), cordon state, readiness, GPU capacity, or taints. Node
// heartbeat updates leave these unchanged and do not wake the environments.
func vmGPUNodeChanged(oldNode, newNode *corev1.Node) bool {
	return !apiequality.Semantic.DeepEqual(oldNode.Labels, newNode.Labels) ||
		oldNode.Spec.Unschedulable != newNode.Spec.Unschedulable ||
		!apiequality.Semantic.DeepEqual(oldNode.Spec.Taints, newNode.Spec.Taints) ||
		vmNodeReady(oldNode) != vmNodeReady(newNode) ||
		vmNodeGPUAllocatable(oldNode) != vmNodeGPUAllocatable(newNode)
}

// enqueueVMEnvironmentsForNode maps a relevant node change to every
// environment. Beyond GPU placement, a node's host-model CPU labels,
// readiness, schedulability and pool membership decide the live-migration
// verdict and rendered eviction strategy of CPU-only environments too.
func (r *VMEnvironmentReconciler) enqueueVMEnvironmentsForNode(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.enqueueAllVMEnvironments(ctx, obj)
}

// enqueueForVMPod maps a pod change to the environments it affects: a
// virt-launcher pod wakes its own environment through its VMI reference, and an
// ordinary pod that requests GPU device resources wakes every GPU environment
// because creating, finishing or deleting it can free cards another environment
// is waiting for.
func (r *VMEnvironmentReconciler) enqueueForVMPod(ctx context.Context, obj client.Object) []reconcile.Request {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}
	reqs := vmEnqueueForLauncherPod(ctx, obj)
	if vmPodGPURequest(pod) <= 0 {
		return reqs
	}
	seen := make(map[types.NamespacedName]struct{}, len(reqs))
	for _, req := range reqs {
		seen[req.NamespacedName] = struct{}{}
	}
	for _, req := range r.enqueueGPUEnvironments(ctx) {
		if _, ok := seen[req.NamespacedName]; ok {
			continue
		}
		seen[req.NamespacedName] = struct{}{}
		reqs = append(reqs, req)
	}
	return reqs
}

// enqueueGPUEnvironments lists the environments whose spec requests a GPU.
func (r *VMEnvironmentReconciler) enqueueGPUEnvironments(ctx context.Context) []reconcile.Request {
	list := &aiv1alpha1.VMEnvironmentList{}
	if err := r.List(ctx, list); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		if !vmGPUActive(&list.Items[i]) {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: list.Items[i].Namespace, Name: list.Items[i].Name}})
	}
	return reqs
}

// vmNodeMatchesSelector reports whether a node carries every label in the
// selector. An absent label never matches, even when the selector asks for the
// empty string; an explicitly present empty value does.
func vmNodeMatchesSelector(node *corev1.Node, selector map[string]string) bool {
	for key, value := range selector {
		got, ok := node.Labels[key]
		if !ok || got != value {
			return false
		}
	}
	return true
}

// vmFormatNodeSelector renders a selector deterministically for messages.
func vmFormatNodeSelector(selector map[string]string) string {
	entries := make([]string, 0, len(selector))
	for key, value := range selector {
		entries = append(entries, fmt.Sprintf("%s=%s", key, value))
	}
	slices.Sort(entries)
	return strings.Join(entries, ",")
}

// vmGPUAllocatedOnNode sums the GPU resource requested by pods that can still
// hold a card on the node: completed, unbound and this environment's own
// virt-launcher pods are excluded. A terminating pod is counted until its object
// is gone, because the device is released only when the pod terminates; its
// deletion timestamp alone does not free the card.
func vmGPUAllocatedOnNode(pods *corev1.PodList, env *aiv1alpha1.VMEnvironment, nodeName string) int64 {
	var used int64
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
		used += vmPodGPURequest(pod)
	}
	return used
}

// vmPodIsEnvironmentLauncher reports whether the pod is the virt-launcher pod
// of this environment's VMI. The environment label alone is not proof: an
// unrelated pod may carry the same label and still hold a card that must count.
// The VMI controller reference identifies the launcher exactly, as it does in
// the watch that maps a launcher back to its environment.
func vmPodIsEnvironmentLauncher(pod *corev1.Pod, env *aiv1alpha1.VMEnvironment) bool {
	if pod.Namespace != env.Namespace || pod.Labels[virtLauncherLabel] != virtLauncherLabelValue {
		return false
	}
	owner := metav1.GetControllerOf(pod)
	return owner != nil && owner.Kind == virtualMachineInstanceGVK.Kind && owner.Name == env.Name
}

// vmPodGPURequest computes the GPU resource a pod requests with Kubernetes'
// scheduling semantics (KEP-753): the sum of regular containers and restartable
// init sidecars, and for each non-restartable init container its own request
// plus the restartable sidecars started before it, taking the larger of that
// peak and the steady-state total. Pod overhead is added as the scheduler does.
func vmPodGPURequest(pod *corev1.Pod) int64 {
	var regular, restartableInit, initPeak int64
	for j := range pod.Spec.Containers {
		regular += vmContainerGPURequest(&pod.Spec.Containers[j])
	}
	for j := range pod.Spec.InitContainers {
		init := &pod.Spec.InitContainers[j]
		request := vmContainerGPURequest(init)
		if init.RestartPolicy != nil && *init.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			regular += request
			restartableInit += request
			continue
		}
		if peak := restartableInit + request; peak > initPeak {
			initPeak = peak
		}
	}
	request := max(regular, initPeak)
	if overhead, ok := pod.Spec.Overhead[corev1.ResourceName(vmGPUDeviceResource)]; ok {
		request += overhead.Value()
	}
	return request
}

// vmContainerGPURequest is one container's GPU resource request.
func vmContainerGPURequest(container *corev1.Container) int64 {
	if quantity, ok := container.Resources.Requests[corev1.ResourceName(vmGPUDeviceResource)]; ok {
		return quantity.Value()
	}
	return 0
}

// reconcileVMGPU converges the environment's whole-card GPU availability. Every
// failure is PlatformReady=False with one of the three diagnostics and leaves
// the environment Pending, never Failed (design §8.1).
func (r *VMEnvironmentReconciler) reconcileVMGPU(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	vmi *unstructured.Unstructured,
) (vmGPUState, error) {
	req := vmGPUSpec(env)
	if req == nil || req.vendor != string(aiv1alpha1.AcceleratorVendorMetax) {
		return vmGPUState{}, nil
	}
	cfg := r.Config.defaulted()
	problem, err := r.vmGPUKubeVirtCheck(ctx, cfg, req)
	if err != nil {
		return vmGPUState{requested: true}, err
	}
	if problem != "" {
		return vmGPUState{requested: true, reason: vmReasonGpuUnavailable, message: problem}, nil
	}
	reason, message, err := r.vmGPUNodeCheck(ctx, env, cfg, req, vmi)
	if err != nil {
		return vmGPUState{requested: true}, err
	}
	if reason != "" {
		return vmGPUState{requested: true, reason: reason, message: message}, nil
	}
	return vmGPUState{requested: true, ready: true, reason: reasonReady,
		message: fmt.Sprintf("The virtualization platform is ready; %d %s device(s) are available for this environment",
			req.count, vmGPUDeviceResource)}, nil
}

// validateVMGPUConfig rejects a --vm-gpu-model-label value that is not a label
// key: the controller writes it into the VMI pod's nodeSelector verbatim.
func validateVMGPUConfig(cfg VMEnvironmentControllerConfig) error {
	cfg = cfg.defaulted()
	if errs := validation.IsQualifiedName(cfg.GPUModelLabel); len(errs) > 0 {
		return fmt.Errorf("--vm-gpu-model-label must be a node label key, got %q: %s",
			cfg.GPUModelLabel, strings.Join(errs, "; "))
	}
	return nil
}
