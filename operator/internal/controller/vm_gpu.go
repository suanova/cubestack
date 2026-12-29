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
	// vmGPUHostDeviceNamePrefix names each whole-card passthrough entry. KubeVirt
	// has no count field, so count cards render as count hostDevices entries.
	vmGPUHostDeviceNamePrefix = "gpu"

	// vmGPUMaxCount is the default bound on the whole cards one environment may
	// request; each vendor descriptor carries its own maxCount. The spec gate
	// refuses anything larger before a render expands the hostDevices list;
	// vmGPUHostDevices clamps defensively for callers that bypass the gate.
	vmGPUMaxCount int32 = 8

	// reasonGuestDriverUnsupported refuses a GPU request the guest-driver matrix
	// does not cover. It is a spec error, never silently rewritten.
	reasonGuestDriverUnsupported = "GuestDriverUnsupported"

	// The three GPU platform diagnostics (design §8.1). All leave the
	// environment Pending, never Failed.
	vmReasonInsufficientGpu   = "InsufficientGpu"
	vmReasonGpuNotReadyOnNode = "GpuNotReadyOnNode"
	vmReasonGpuUnavailable    = "GpuUnavailable"

	// Guest-driver support matrix shared by every supported vendor.
	vmGPUGuestOSUbuntu    = "ubuntu"
	vmGPUGuestVersion2204 = "22.04"
	vmGPUGuestVersion2404 = "24.04"
	vmGPUGuestArchAmd64   = "amd64"
)

// vmGPUVendorDescriptor describes how one accelerator vendor is passed through
// to a guest: the extended resource KubeVirt resolves a hostDevice's deviceName
// against, the node label key a card's model is written under, the PCI vendor
// and product ids KubeVirt's permittedHostDevices entry must select, the guest
// OS/driver support matrix, and whether the resource is advertised by an
// external device plugin (externalResourceProvider: true) or by KubeVirt's own
// built-in PCI host-device plugin (the entry omits/false it).
//
// A PCI product map also bounds the models a vendor supports: an empty map
// leaves the model open (validated by the node label), while a non-empty one
// accepts only the listed models, canonicalised to their map spelling.
type vmGPUVendorDescriptor struct {
	vendor                   aiv1alpha1.AcceleratorVendor
	displayName              string
	deviceResource           string
	modelLabel               string
	pciVendorID              string
	pciProducts              map[string]string
	defaultModel             string
	maxCount                 int32
	externalResourceProvider bool
	guestOS                  string
	guestVersions            []string
	guestArchitecture        string
}

// vmGPUVendorDescriptors is the single source of truth for the VM form's GPU
// passthrough contract.
//
// The device resource and model label for NVIDIA, T-Head and AMD are assumed
// from the DevEnvironment mappings (vendorResource / vendorProductLabel) until
// each vendor's VFIO contract is verified on hardware. MetaX carries its
// verified vfio-gpu resource, which differs from the container GPU resource.
// MetaX and NVIDIA advertise their passthrough resource through an external
// device plugin; T-Head and AMD have no such KubeVirt plugin yet and use
// KubeVirt's built-in PCI host-device plugin.
var vmGPUVendorDescriptors = []vmGPUVendorDescriptor{
	{
		vendor:                   aiv1alpha1.AcceleratorVendorNvidia,
		displayName:              "NVIDIA",
		deviceResource:           "nvidia.com/gpu",
		modelLabel:               "nvidia.com/gpu.product",
		pciVendorID:              "10de",
		maxCount:                 vmGPUMaxCount,
		externalResourceProvider: true,
		guestOS:                  vmGPUGuestOSUbuntu,
		guestVersions:            []string{vmGPUGuestVersion2204, vmGPUGuestVersion2404},
		guestArchitecture:        vmGPUGuestArchAmd64,
	},
	{
		vendor:                   aiv1alpha1.AcceleratorVendorMetax,
		displayName:              "MetaX",
		deviceResource:           "metax-tech.com/vfio-gpu",
		modelLabel:               "metax-tech.com/gpu.product",
		pciVendorID:              "9999",
		pciProducts:              map[string]string{"MXC500": "4001"},
		defaultModel:             "MXC500",
		maxCount:                 vmGPUMaxCount,
		externalResourceProvider: true,
		guestOS:                  vmGPUGuestOSUbuntu,
		guestVersions:            []string{vmGPUGuestVersion2204, vmGPUGuestVersion2404},
		guestArchitecture:        vmGPUGuestArchAmd64,
	},
	{
		vendor:                   aiv1alpha1.AcceleratorVendorTHead,
		displayName:              "T-Head",
		deviceResource:           "alibabacloud.com/ppu",
		modelLabel:               "board-type",
		pciVendorID:              "1ded",
		maxCount:                 vmGPUMaxCount,
		externalResourceProvider: false,
		guestOS:                  vmGPUGuestOSUbuntu,
		guestVersions:            []string{vmGPUGuestVersion2204, vmGPUGuestVersion2404},
		guestArchitecture:        vmGPUGuestArchAmd64,
	},
	{
		vendor:                   aiv1alpha1.AcceleratorVendorAMD,
		displayName:              "AMD",
		deviceResource:           "amd.com/gpu",
		modelLabel:               "amd.com/gpu.product-name",
		pciVendorID:              "1002",
		maxCount:                 vmGPUMaxCount,
		externalResourceProvider: false,
		guestOS:                  vmGPUGuestOSUbuntu,
		guestVersions:            []string{vmGPUGuestVersion2204, vmGPUGuestVersion2404},
		guestArchitecture:        vmGPUGuestArchAmd64,
	},
}

// vmGPUVendorDescriptorFor looks up the descriptor for a spec vendor.
func vmGPUVendorDescriptorFor(vendor string) (vmGPUVendorDescriptor, bool) {
	for i := range vmGPUVendorDescriptors {
		if string(vmGPUVendorDescriptors[i].vendor) == vendor {
			return vmGPUVendorDescriptors[i], true
		}
	}
	return vmGPUVendorDescriptor{}, false
}

// vmGPUSupportedVendors lists the supported vendors for a refusal message.
func vmGPUSupportedVendors() string {
	names := make([]string, 0, len(vmGPUVendorDescriptors))
	for i := range vmGPUVendorDescriptors {
		names = append(names, string(vmGPUVendorDescriptors[i].vendor))
	}
	return strings.Join(names, ", ")
}

// modelLabelKey is the node label key a model is pinned under: the configured
// override when one is set, otherwise the vendor's own label.
func (d vmGPUVendorDescriptor) modelLabelKey(override string) string {
	if override != "" {
		return override
	}
	return d.modelLabel
}

// canonicalModel trims a requested model and returns the descriptor's spelling
// for a case variant of a known model, so validation, the node label selector
// and PCI product lookup all use the value the node label carries.
func (d vmGPUVendorDescriptor) canonicalModel(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	for known := range d.pciProducts {
		if strings.EqualFold(model, known) {
			return known
		}
	}
	return model
}

// requestedModel is the model a request resolves to: an omitted model takes the
// vendor's default card when the descriptor names one, otherwise it stays
// open.
func (d vmGPUVendorDescriptor) requestedModel(req *vmGPURequest) string {
	model := d.canonicalModel(req.model)
	if model == "" {
		return d.defaultModel
	}
	return model
}

// supportsModel reports whether the model is in the vendor's support matrix. A
// vendor with no product map accepts any model; the matcher is the node label.
func (d vmGPUVendorDescriptor) supportsModel(model string) bool {
	if len(d.pciProducts) == 0 {
		return true
	}
	_, ok := d.pciProducts[model]
	return ok
}

// supportedModels renders the descriptor's model list for a refusal message.
func (d vmGPUVendorDescriptor) supportedModels() string {
	models := make([]string, 0, len(d.pciProducts))
	for model := range d.pciProducts {
		models = append(models, model)
	}
	slices.Sort(models)
	return strings.Join(models, ", ")
}

// expectedPCIProduct is the PCI product id the requested model reports, or ""
// when the descriptor carries no product id for it. An omitted model resolves
// to the vendor's default model before lookup.
func (d vmGPUVendorDescriptor) expectedPCIProduct(model string) string {
	model = d.canonicalModel(model)
	if model == "" {
		model = d.defaultModel
	}
	return d.pciProducts[model]
}

// guestDriverSupported reports whether the image's guest OS, version and
// architecture are covered by the vendor's guest-driver matrix (design §7.7).
func (d vmGPUVendorDescriptor) guestDriverSupported(os, version, architecture string) bool {
	return strings.EqualFold(os, d.guestOS) &&
		strings.EqualFold(architecture, d.guestArchitecture) &&
		slices.Contains(d.guestVersions, version)
}

// guestMatrix renders the vendor's guest matrix for a refusal message.
func (d vmGPUVendorDescriptor) guestMatrix() string {
	versions := strings.Join(d.guestVersions, ", ")
	if len(d.guestVersions) > 1 {
		versions = strings.Join(d.guestVersions[:len(d.guestVersions)-1], ", ") +
			" and " + d.guestVersions[len(d.guestVersions)-1]
	}
	osName := d.guestOS
	if osName != "" {
		osName = strings.ToUpper(osName[:1]) + osName[1:]
	}
	return fmt.Sprintf("%s %s (%s)", osName, versions, d.guestArchitecture)
}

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

// vmGPUActiveDescriptor returns the environment's GPU request and the matching
// vendor descriptor when the request names a supported vendor.
func vmGPUActiveDescriptor(env *aiv1alpha1.VMEnvironment) (*vmGPURequest, vmGPUVendorDescriptor, bool) {
	req := vmGPUSpec(env)
	if req == nil {
		return nil, vmGPUVendorDescriptor{}, false
	}
	descriptor, ok := vmGPUVendorDescriptorFor(req.vendor)
	if !ok {
		return req, vmGPUVendorDescriptor{}, false
	}
	return req, descriptor, true
}

// vmGPUActive reports whether the environment asks for a GPU the VM form
// supports. A nil or unsupported request renders no passthrough devices.
func vmGPUActive(env *aiv1alpha1.VMEnvironment) bool {
	_, _, ok := vmGPUActiveDescriptor(env)
	return ok
}

// vmGPUToleratedTaintKey is the device resource whose NoSchedule taint the
// rendered VM template tolerates: the active vendor's resource, or "" when the
// environment requests no supported GPU.
func vmGPUToleratedTaintKey(env *aiv1alpha1.VMEnvironment) string {
	_, descriptor, ok := vmGPUActiveDescriptor(env)
	if !ok {
		return ""
	}
	return descriptor.deviceResource
}

// vmGPUFindings validates the request against the vendor descriptor's support
// matrix: supported vendors, the vendor's model list when bounded, and a guest
// OS/version/architecture in the vendor's driver matrix. A request outside the
// matrix is refused before creation with GuestDriverUnsupported; the vendor is
// never rewritten.
func vmGPUFindings(env *aiv1alpha1.VMEnvironment, image *aiv1alpha1.VMImage) []vmSpecFinding {
	req := vmGPUSpec(env)
	if req == nil {
		return nil
	}
	var findings []vmSpecFinding
	descriptor, supported := vmGPUVendorDescriptorFor(req.vendor)
	if !supported {
		findings = append(findings, vmSpecFinding{reason: reasonGuestDriverUnsupported,
			message: fmt.Sprintf("spec.resources.gpu.vendor %q is unsupported: supported vendors are %s", req.vendor, vmGPUSupportedVendors())})
	} else if model := descriptor.canonicalModel(req.model); model != "" && !descriptor.supportsModel(model) {
		findings = append(findings, vmSpecFinding{reason: reasonGuestDriverUnsupported,
			message: fmt.Sprintf("spec.resources.gpu.model %q is unsupported: vendor %s supports %s only", req.model, req.vendor, descriptor.supportedModels())})
	}
	maxCount := vmGPUMaxCount
	if supported {
		maxCount = descriptor.maxCount
	}
	if req.count > maxCount {
		findings = append(findings, vmSpecFinding{reason: reasonNotSupported,
			message: fmt.Sprintf("spec.resources.gpu.count %d exceeds the supported maximum of %d whole cards", req.count, maxCount)})
	}
	if image == nil || !supported {
		return findings
	}
	if !descriptor.guestDriverSupported(image.Spec.OS, image.Spec.OSVersion, image.Spec.Architecture) {
		findings = append(findings, vmSpecFinding{reason: reasonGuestDriverUnsupported,
			message: fmt.Sprintf("guest OS %s/%s (%s) is outside the guest-driver support matrix for vendor %s; supported guests are %s",
				image.Spec.OS, image.Spec.OSVersion, image.Spec.Architecture, req.vendor, descriptor.guestMatrix())})
	}
	return findings
}

// vmEffectiveNodeSelector is the selector the VMI pod is rendered with: the
// spec's nodeSelector with the GPU model label added, overriding a conflicting
// entry because the model is the more specific request (design §8.4). A vendor
// with a default model pins an omitted model to it; a vendor without one leaves
// an omitted model open.
func vmEffectiveNodeSelector(env *aiv1alpha1.VMEnvironment, modelLabelOverride string) map[string]string {
	selector := make(map[string]string, len(env.Spec.NodeSelector)+1)
	maps.Copy(selector, env.Spec.NodeSelector)
	req, descriptor, ok := vmGPUActiveDescriptor(env)
	if !ok {
		return selector
	}
	model := descriptor.requestedModel(req)
	if model == "" {
		return selector
	}
	selector[descriptor.modelLabelKey(modelLabelOverride)] = model
	return selector
}

// vmGPUModelSelectorConflict describes a nodeSelector entry the GPU model
// overrides, or "" when there is no conflict.
func vmGPUModelSelectorConflict(env *aiv1alpha1.VMEnvironment, modelLabelOverride string) string {
	req, descriptor, ok := vmGPUActiveDescriptor(env)
	if !ok {
		return ""
	}
	model := descriptor.requestedModel(req)
	if model == "" {
		return ""
	}
	modelLabel := descriptor.modelLabelKey(modelLabelOverride)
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
	if conflict := vmGPUModelSelectorConflict(env, cfg.GPUModelLabel); conflict != "" {
		message += "; " + conflict
	}
	return message
}

// vmGPUHostDevices renders one hostDevices entry per requested whole card for
// the vendor's device resource.
func vmGPUHostDevices(deviceResource string, count, maxCount int32) []any {
	if count < 1 {
		count = 1
	}
	// Defensive bound: the spec gate refuses a larger count, but this helper
	// must never expand an unbounded list when called directly.
	if count > maxCount {
		count = maxCount
	}
	devices := make([]any, 0, count)
	for i := int32(0); i < count; i++ {
		devices = append(devices, map[string]any{
			nameField:    fmt.Sprintf("%s%d", vmGPUHostDeviceNamePrefix, i),
			"deviceName": deviceResource,
		})
	}
	return devices
}

// vmGPUKubeVirtCheck reports why the KubeVirt installation cannot resolve the
// vendor's GPU resource, or "" when permittedHostDevices has an entry for that
// resource with the vendor's provider mode (externalResourceProvider: true for
// an external device plugin, unset/false for KubeVirt's built-in PCI plugin)
// and a PCI selector matching the vendor and, when the descriptor knows it, the
// requested model's product id. A missing entry or a mismatching selector is
// GpuUnavailable: the administrator's configuration is wrong, not the
// environment's spec.
func (r *VMEnvironmentReconciler) vmGPUKubeVirtCheck(ctx context.Context, cfg VMEnvironmentControllerConfig,
	req *vmGPURequest, descriptor vmGPUVendorDescriptor,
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
		if resourceName, _ := entry["resourceName"].(string); resourceName != descriptor.deviceResource {
			continue
		}
		external, _ := entry["externalResourceProvider"].(bool)
		if external != descriptor.externalResourceProvider {
			continue
		}
		selector, _ := entry["pciVendorSelector"].(string)
		selectors = append(selectors, selector)
	}
	if len(selectors) == 0 {
		if descriptor.externalResourceProvider {
			return fmt.Sprintf("KubeVirt permittedHostDevices has no %s entry with externalResourceProvider: true; an administrator must add one with the card's PCI ID (%s vendor 0x%s)",
				descriptor.deviceResource, descriptor.displayName, descriptor.pciVendorID), nil
		}
		return fmt.Sprintf("KubeVirt permittedHostDevices has no %s entry for KubeVirt's built-in host-device plugin (externalResourceProvider unset or false); an administrator must add one with the card's PCI ID (%s vendor 0x%s)",
			descriptor.deviceResource, descriptor.displayName, descriptor.pciVendorID), nil
	}
	expectedProduct := descriptor.expectedPCIProduct(req.model)
	if slices.ContainsFunc(selectors, func(selector string) bool {
		vendor, product, ok := vmGPUParsePCISelector(selector)
		return ok && vendor == descriptor.pciVendorID && (expectedProduct == "" || product == expectedProduct)
	}) {
		return "", nil
	}
	if expectedProduct != "" && slices.ContainsFunc(selectors, func(selector string) bool {
		vendor, _, ok := vmGPUParsePCISelector(selector)
		return ok && vendor == descriptor.pciVendorID
	}) {
		return fmt.Sprintf("KubeVirt permittedHostDevices entry for %s has PCI selector(s) %s, which do not match the requested %s %s hardware (expected %s:%s); correct pciVendorSelector to the card's PCI ID",
			descriptor.deviceResource, strings.Join(selectors, ", "), descriptor.displayName,
			descriptor.requestedModel(req), descriptor.pciVendorID, expectedProduct), nil
	}
	return fmt.Sprintf("KubeVirt permittedHostDevices entry for %s has PCI selector(s) %s, which do not match a %s device (vendor 0x%s); correct pciVendorSelector to the card's PCI ID",
		descriptor.deviceResource, strings.Join(selectors, ", "), descriptor.displayName, descriptor.pciVendorID), nil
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

// vmGPUNodeCheck reports why a node cannot give the environment its cards, or
// "" when one matching ready, schedulable node has count free. A healthy VMI
// already running on a matching Ready node keeps that node eligible even when
// it is cordoned: only replacement placement is blocked. A node without the
// vendor's device resource is GpuNotReadyOnNode; a node whose cards are all
// allocated is InsufficientGpu.
func (r *VMEnvironmentReconciler) vmGPUNodeCheck(ctx context.Context, env *aiv1alpha1.VMEnvironment,
	cfg VMEnvironmentControllerConfig, req *vmGPURequest, descriptor vmGPUVendorDescriptor,
	vmi *unstructured.Unstructured,
) (string, string, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var nodes corev1.NodeList
	if err := reader.List(ctx, &nodes); err != nil {
		return "", "", err
	}
	resource := descriptor.deviceResource
	selector := vmEffectiveNodeSelector(env, cfg.GPUModelLabel)
	guestNode := ""
	if vmi != nil && vmiPhase(vmi) == vmiPhaseRunning {
		guestNode = vmiNode(vmi)
	}
	var candidates []*corev1.Node
	matched := false
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if !vmNodeMatchesSelector(node, selector) {
			continue
		}
		matched = true
		if (node.Name == guestNode && vmNodeReady(node)) || vmNodeSchedulable(node, resource) {
			candidates = append(candidates, node)
		}
	}
	if !matched {
		if len(selector) > 0 {
			return vmReasonGpuNotReadyOnNode, fmt.Sprintf("No node matches the environment's node selector %s, so no node can supply %s",
				vmFormatNodeSelector(selector), resource), nil
		}
		return vmReasonGpuNotReadyOnNode, fmt.Sprintf("No node advertises %s; the node must enable IOMMU and bind the GPU to vfio-pci", resource), nil
	}
	if len(candidates) == 0 {
		if len(selector) > 0 {
			return vmReasonGpuNotReadyOnNode, fmt.Sprintf("No ready, schedulable node whose taints the VM pod tolerates matches the environment's node selector %s, so no node can supply %s",
				vmFormatNodeSelector(selector), resource), nil
		}
		return vmReasonGpuNotReadyOnNode, fmt.Sprintf("No ready, schedulable node whose taints the VM pod tolerates advertises %s; the node must enable IOMMU and bind the GPU to vfio-pci", resource), nil
	}

	free := map[string]int64{}
	var total int64
	for _, node := range candidates {
		quantity, ok := node.Status.Allocatable[corev1.ResourceName(resource)]
		if !ok || quantity.Value() <= 0 {
			continue
		}
		total += quantity.Value()
		free[node.Name] = quantity.Value()
	}
	if total == 0 {
		return vmReasonGpuNotReadyOnNode, fmt.Sprintf("No matching node advertises %s; the node must have IOMMU enabled, the GPU bound to vfio-pci, and KubeVirt permittedHostDevices covering the card's PCI ID", resource), nil
	}

	var pods corev1.PodList
	if err := reader.List(ctx, &pods); err != nil {
		return "", "", err
	}
	for _, node := range candidates {
		if _, ok := free[node.Name]; !ok {
			continue
		}
		free[node.Name] -= vmGPUAllocatedOnNode(&pods, env, node.Name, resource)
	}
	var best int64
	for _, available := range free {
		if available > best {
			best = available
		}
	}
	if best < int64(req.count) {
		return vmReasonInsufficientGpu, fmt.Sprintf("Only %d of the %d requested %s card(s) are free on the best matching node; wait for cards to be released",
			best, req.count, resource), nil
	}
	return "", "", nil
}

// vmNodeSchedulable reports whether the scheduler can place the rendered VM pod
// on the node: the node is not cordoned, reports Ready, and carries no
// NoSchedule or NoExecute taint the pod would need a toleration for. tolerated
// is the device resource whose NoSchedule taint the rendered template tolerates.
func vmNodeSchedulable(node *corev1.Node, tolerated string) bool {
	return !node.Spec.Unschedulable && vmNodeReady(node) && vmNodeTaintsTolerated(node, tolerated)
}

// vmNodeTaintsTolerated reports whether the scheduler can place the rendered VM
// pod on the node. For a GPU environment the VM template carries an explicit
// Exists/NoSchedule toleration for that vendor's device resource, so a
// NoSchedule taint on that key does not block placement. Any other NoSchedule
// or NoExecute taint keeps the scheduler away. PreferNoSchedule is only a
// preference and does not block placement.
func vmNodeTaintsTolerated(node *corev1.Node, tolerated string) bool {
	for i := range node.Spec.Taints {
		taint := node.Spec.Taints[i]
		if taint.Effect == corev1.TaintEffectNoSchedule && tolerated != "" && taint.Key == tolerated {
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

// vmNodeGPUAllocatable is the node's advertised whole-card capacity for the
// given device resource.
func vmNodeGPUAllocatable(node *corev1.Node, resource string) int64 {
	quantity, ok := node.Status.Allocatable[corev1.ResourceName(resource)]
	if !ok {
		return 0
	}
	return quantity.Value()
}

// vmNodeGPUAllocatableChanged reports whether a node's advertised capacity
// changed for any supported vendor's device resource.
func vmNodeGPUAllocatableChanged(oldNode, newNode *corev1.Node) bool {
	for i := range vmGPUVendorDescriptors {
		resource := vmGPUVendorDescriptors[i].deviceResource
		if vmNodeGPUAllocatable(oldNode, resource) != vmNodeGPUAllocatable(newNode, resource) {
			return true
		}
	}
	return false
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
		vmNodeGPUAllocatableChanged(oldNode, newNode)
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
	if !vmPodRequestsAnyGPUResource(pod) {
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

// vmPodRequestsAnyGPUResource reports whether the pod requests a card of any
// supported vendor's device resource.
func vmPodRequestsAnyGPUResource(pod *corev1.Pod) bool {
	for i := range vmGPUVendorDescriptors {
		if vmPodGPURequest(pod, vmGPUVendorDescriptors[i].deviceResource) > 0 {
			return true
		}
	}
	return false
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

// vmGPUAllocatedOnNode sums the given GPU resource requested by pods that can
// still hold a card on the node: completed, unbound and this environment's own
// virt-launcher pods are excluded. A terminating pod is counted until its object
// is gone, because the device is released only when the pod terminates; its
// deletion timestamp alone does not free the card.
func vmGPUAllocatedOnNode(pods *corev1.PodList, env *aiv1alpha1.VMEnvironment, nodeName, resource string) int64 {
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
		used += vmPodGPURequest(pod, resource)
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

// vmPodGPURequest computes the given GPU resource a pod requests with
// Kubernetes' scheduling semantics (KEP-753): the sum of regular containers and
// restartable init sidecars, and for each non-restartable init container its
// own request plus the restartable sidecars started before it, taking the
// larger of that peak and the steady-state total. Pod overhead is added as the
// scheduler does.
func vmPodGPURequest(pod *corev1.Pod, resource string) int64 {
	var regular, restartableInit, initPeak int64
	for j := range pod.Spec.Containers {
		regular += vmContainerGPURequest(&pod.Spec.Containers[j], resource)
	}
	for j := range pod.Spec.InitContainers {
		init := &pod.Spec.InitContainers[j]
		request := vmContainerGPURequest(init, resource)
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
	if overhead, ok := pod.Spec.Overhead[corev1.ResourceName(resource)]; ok {
		request += overhead.Value()
	}
	return request
}

// vmContainerGPURequest is one container's request for the given GPU resource.
func vmContainerGPURequest(container *corev1.Container, resource string) int64 {
	if quantity, ok := container.Resources.Requests[corev1.ResourceName(resource)]; ok {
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
	req, descriptor, ok := vmGPUActiveDescriptor(env)
	if !ok {
		return vmGPUState{}, nil
	}
	cfg := r.Config.defaulted()
	problem, err := r.vmGPUKubeVirtCheck(ctx, cfg, req, descriptor)
	if err != nil {
		return vmGPUState{requested: true}, err
	}
	if problem != "" {
		return vmGPUState{requested: true, reason: vmReasonGpuUnavailable, message: problem}, nil
	}
	reason, message, err := r.vmGPUNodeCheck(ctx, env, cfg, req, descriptor, vmi)
	if err != nil {
		return vmGPUState{requested: true}, err
	}
	if reason != "" {
		return vmGPUState{requested: true, reason: reason, message: message}, nil
	}
	return vmGPUState{requested: true, ready: true, reason: reasonReady,
		message: fmt.Sprintf("The virtualization platform is ready; %d %s device(s) are available for this environment",
			req.count, descriptor.deviceResource)}, nil
}

// validateVMGPUConfig rejects a --vm-gpu-model-label value that is not a label
// key: the controller writes it into the VMI pod's nodeSelector verbatim. An
// empty value is valid and selects each vendor's own model label.
func validateVMGPUConfig(cfg VMEnvironmentControllerConfig) error {
	if cfg.GPUModelLabel == "" {
		return nil
	}
	if errs := validation.IsQualifiedName(cfg.GPUModelLabel); len(errs) > 0 {
		return fmt.Errorf("--vm-gpu-model-label must be a node label key, got %q: %s",
			cfg.GPUModelLabel, strings.Join(errs, "; "))
	}
	return nil
}
