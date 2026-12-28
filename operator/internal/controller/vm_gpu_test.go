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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	gpuTestNodeName      = "gpu-node-a"
	gpuTestModel         = "MXC500"
	gpuTestLowerModel    = "mxc500"
	gpuTestOtherModel    = "other-model"
	gpuTestHostnameLabel = "kubernetes.io/hostname"
	gpuTestSelector      = "9999:4001"
	vmTestZoneLabel      = "example.com/zone"
)

func gpuEnvironment() *aiv1alpha1.VMEnvironment {
	env := vmTestEnvironment()
	env.Spec.Resources.GPU = &aiv1alpha1.GPUSpec{
		Vendor: aiv1alpha1.AcceleratorVendorMetax,
		Model:  gpuTestModel,
		Count:  ptrTo(int32(1)),
	}
	return env
}

func gpuTestEntry(selector string, external bool) map[string]any {
	return map[string]any{
		"pciVendorSelector":        selector,
		"resourceName":             vmGPUDeviceResource,
		"externalResourceProvider": external,
	}
}

func gpuTestKubeVirt(entries ...map[string]any) *unstructured.Unstructured {
	kv := testKubeVirtInstallation()
	if len(entries) == 0 {
		return kv
	}
	raw := make([]any, 0, len(entries))
	for _, entry := range entries {
		raw = append(raw, entry)
	}
	kv.Object["spec"] = map[string]any{
		"configuration": map[string]any{
			"permittedHostDevices": map[string]any{"pciHostDevices": raw},
		},
	}
	return kv
}

func gpuTestNode(cards int64, labels map[string]string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: gpuTestNodeName, Labels: labels},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceName(vmGPUDeviceResource): *resource.NewQuantity(cards, resource.DecimalSI),
			},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

func gpuTestPod(name, namespace string, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
		Spec: corev1.PodSpec{
			NodeName: gpuTestNodeName,
			Containers: []corev1.Container{{
				Name: "worker",
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceName(vmGPUDeviceResource): resource.MustParse("1"),
				}},
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func gpuTestLauncherPod(namespace, envName string) *corev1.Pod {
	pod := gpuTestPod("own", namespace, vmLabels(envName))
	pod.Labels[virtLauncherLabel] = virtLauncherLabelValue
	pod.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: virtualMachineInstanceGVK.GroupVersion().String(),
		Kind:       virtualMachineInstanceGVK.Kind,
		Name:       envName,
		UID:        "vmi-uid",
		Controller: ptrTo(true),
	}}
	return pod
}

func gpuTestPlatform(kv *unstructured.Unstructured) []client.Object {
	platform := underlayPlatform()
	platform[1] = kv
	return platform
}

func registerVMGPUKind() {
	if !testScheme.Recognizes(kubeVirtGVK) {
		testScheme.AddKnownTypeWithName(kubeVirtGVK, &unstructured.Unstructured{})
	}
}

var _ = Describe("VMEnvironment GPU passthrough", func() {
	BeforeEach(registerVMGPUKind)

	Describe("rendering", func() {
		It("renders one hostDevices entry per requested whole card", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Count = ptrTo(int32(2))
			vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)

			devices, found, err := unstructured.NestedSlice(vm.Object,
				"spec", "template", "spec", "domain", "devices", "hostDevices")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(devices).To(HaveLen(2))
			names := make([]string, 0, len(devices))
			for _, raw := range devices {
				entry := raw.(map[string]any)
				names = append(names, entry["name"].(string))
				Expect(entry).To(HaveKeyWithValue("deviceName", vmGPUDeviceResource))
			}
			Expect(names).To(Equal([]string{"gpu0", "gpu1"}))
		})

		It("defaults an omitted count to one hostDevice", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Count = nil
			vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)

			devices, found, err := unstructured.NestedSlice(vm.Object,
				"spec", "template", "spec", "domain", "devices", "hostDevices")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(devices).To(HaveLen(1))
			Expect(devices[0]).To(Equal(map[string]any{"name": "gpu0", "deviceName": vmGPUDeviceResource}))
		})

		It("maps the GPU model onto the configured model label and keeps other selectors", func() {
			env := gpuEnvironment()
			env.Spec.NodeSelector = map[string]string{gpuTestHostnameLabel: gpuTestNodeName}
			vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)

			selector, _, err := unstructured.NestedStringMap(vm.Object,
				"spec", "template", "spec", "nodeSelector")
			Expect(err).NotTo(HaveOccurred())
			Expect(selector).To(Equal(map[string]string{
				gpuTestHostnameLabel:   gpuTestNodeName,
				defaultVMGPUModelLabel: gpuTestModel,
			}))
		})

		It("writes a case-variant model as the canonical MXC500 selector value", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Model = gpuTestLowerModel
			vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)

			selector, _, err := unstructured.NestedStringMap(vm.Object,
				"spec", "template", "spec", "nodeSelector")
			Expect(err).NotTo(HaveOccurred())
			Expect(selector).To(Equal(map[string]string{defaultVMGPUModelLabel: gpuTestModel}))
		})

		It("pins an omitted model to the default MXC500 selector value", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Model = ""
			vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)

			selector, _, err := unstructured.NestedStringMap(vm.Object,
				"spec", "template", "spec", "nodeSelector")
			Expect(err).NotTo(HaveOccurred())
			Expect(selector).To(Equal(map[string]string{defaultVMGPUModelLabel: gpuTestModel}))
		})

		It("honours a chart-configured model label key", func() {
			env := gpuEnvironment()
			vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil, "example.com/gpu-model")

			selector, _, err := unstructured.NestedStringMap(vm.Object,
				"spec", "template", "spec", "nodeSelector")
			Expect(err).NotTo(HaveOccurred())
			Expect(selector).To(Equal(map[string]string{"example.com/gpu-model": gpuTestModel}))
		})

		It("lets the GPU model win over a conflicting nodeSelector entry", func() {
			env := gpuEnvironment()
			env.Spec.NodeSelector = map[string]string{defaultVMGPUModelLabel: testGPUModelMXC550}
			vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)

			selector, _, err := unstructured.NestedStringMap(vm.Object,
				"spec", "template", "spec", "nodeSelector")
			Expect(err).NotTo(HaveOccurred())
			Expect(selector).To(Equal(map[string]string{defaultVMGPUModelLabel: gpuTestModel}))
		})

		It("omits hostDevices for an environment without a supported GPU", func() {
			env := vmTestEnvironment()
			vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)

			_, found, err := unstructured.NestedSlice(vm.Object,
				"spec", "template", "spec", "domain", "devices", "hostDevices")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeFalse())
		})

		It("renders a NoSchedule toleration for the GPU device resource only when a GPU is requested", func() {
			env := gpuEnvironment()
			vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)

			tolerations, found, err := unstructured.NestedSlice(vm.Object,
				"spec", "template", "spec", "tolerations")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(tolerations).To(Equal([]any{map[string]any{
				"key":      vmGPUDeviceResource,
				"operator": "Exists",
				"effect":   "NoSchedule",
			}}))

			plain := newVirtualMachineWithRoCE(vmTestEnvironment(), true, nil, nil, nil, nil)
			_, found, err = unstructured.NestedSlice(plain.Object,
				"spec", "template", "spec", "tolerations")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeFalse())
		})

		It("bounds host-device expansion defensively", func() {
			Expect(vmGPUHostDevices(1_000_000_000)).To(HaveLen(int(vmGPUMaxCount)))
		})

		It("renders evictionStrategy None for a passthrough GPU guest", func() {
			env := gpuEnvironment()
			vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)

			strategy, _, err := unstructured.NestedString(vm.Object,
				"spec", "template", "spec", "evictionStrategy")
			Expect(err).NotTo(HaveOccurred())
			Expect(strategy).To(Equal("None"))
		})

		It("keeps evictionStrategy None while a running guest still holds a passthrough device", func() {
			env := vmTestEnvironment()
			vm := newVirtualMachineForGuest(env, true, nil, nil, nil, nil, true)

			strategy, _, err := unstructured.NestedString(vm.Object,
				"spec", "template", "spec", "evictionStrategy")
			Expect(err).NotTo(HaveOccurred())
			Expect(strategy).To(Equal("None"))
		})
	})

	Describe("guest driver support matrix", func() {
		image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})

		It("accepts MetaX on Ubuntu 22.04 amd64", func() {
			Expect(vmGPUFindings(gpuEnvironment(), image)).To(BeEmpty())
		})

		It("accepts MetaX on Ubuntu 24.04 amd64", func() {
			env := gpuEnvironment()
			image24 := image.DeepCopy()
			image24.Spec.OSVersion = "24.04"
			Expect(vmGPUFindings(env, image24)).To(BeEmpty())
		})

		It("refuses nvidia without rewriting the vendor", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Vendor = aiv1alpha1.AcceleratorVendorNvidia
			findings := vmGPUFindings(env, image)
			Expect(findings).To(HaveLen(1))
			Expect(findings[0].reason).To(Equal(reasonGuestDriverUnsupported))
			Expect(findings[0].message).To(ContainSubstring("the VM form currently supports `vendor: metax` only"))
			Expect(env.Spec.Resources.GPU.Vendor).To(Equal(aiv1alpha1.AcceleratorVendorNvidia))
		})

		It("refuses an unset vendor because the API default is nvidia", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Vendor = ""
			findings := vmSpecFindings(env, image, nil, nil, nil, nil)
			Expect(findings).To(HaveLen(1))
			Expect(findings[0].reason).To(Equal(reasonGuestDriverUnsupported))
			Expect(findings[0].message).To(ContainSubstring("the VM form currently supports `vendor: metax` only"))
		})

		It("refuses a guest OS outside the matrix", func() {
			env := gpuEnvironment()
			for _, mutate := range []func(*aiv1alpha1.VMImage){
				func(img *aiv1alpha1.VMImage) { img.Spec.OSVersion = "20.04" },
				func(img *aiv1alpha1.VMImage) { img.Spec.OS = "rhel" },
				func(img *aiv1alpha1.VMImage) { img.Spec.Architecture = "arm64" },
			} {
				bad := image.DeepCopy()
				mutate(bad)
				findings := vmGPUFindings(env, bad)
				Expect(findings).To(HaveLen(1))
				Expect(findings[0].reason).To(Equal(reasonGuestDriverUnsupported))
			}
		})

		It("refuses a MetaX model outside the supported matrix", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Model = testGPUModelMXC550
			findings := vmGPUFindings(env, image)
			Expect(findings).To(HaveLen(1))
			Expect(findings[0].reason).To(Equal(reasonGuestDriverUnsupported))
			Expect(findings[0].message).To(ContainSubstring(testGPUModelMXC550))
		})

		It("refuses a GPU count above the supported maximum", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Count = ptrTo(vmGPUMaxCount + 1)
			findings := vmGPUFindings(env, image)
			Expect(findings).To(HaveLen(1))
			Expect(findings[0].reason).To(Equal(reasonNotSupported))
			Expect(findings[0].message).To(ContainSubstring("supported maximum"))
		})
	})

	Describe("model and nodeSelector conflict notice", func() {
		It("reports that the model wins on the Accepted condition message", func() {
			env := gpuEnvironment()
			env.Spec.NodeSelector = map[string]string{defaultVMGPUModelLabel: testGPUModelMXC550}
			message := vmAcceptedConditionMessage(env, VMEnvironmentControllerConfig{})
			Expect(message).To(ContainSubstring(gpuTestModel))
			Expect(message).To(ContainSubstring(testGPUModelMXC550))
			Expect(message).To(ContainSubstring("the model wins"))
		})

		It("leaves the accepted message unchanged without a conflict", func() {
			env := gpuEnvironment()
			Expect(vmAcceptedConditionMessage(env, VMEnvironmentControllerConfig{})).To(Equal("The spec is applied as written"))
		})

		It("does not report a conflict between a case variant and the canonical selector value", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Model = gpuTestLowerModel
			env.Spec.NodeSelector = map[string]string{defaultVMGPUModelLabel: gpuTestModel}
			Expect(vmAcceptedConditionMessage(env, VMEnvironmentControllerConfig{})).To(Equal("The spec is applied as written"))
		})

		It("reports the canonical model when overriding a case-variant selector value", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Model = gpuTestLowerModel
			env.Spec.NodeSelector = map[string]string{defaultVMGPUModelLabel: gpuTestLowerModel}
			message := vmAcceptedConditionMessage(env, VMEnvironmentControllerConfig{})
			Expect(message).To(ContainSubstring(`spec.resources.gpu.model "MXC500" overrides`))
			Expect(message).To(ContainSubstring("the model wins"))
		})

		It("reports the default MXC500 override when the model is omitted", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Model = ""
			env.Spec.NodeSelector = map[string]string{defaultVMGPUModelLabel: testGPUModelMXC550}
			message := vmAcceptedConditionMessage(env, VMEnvironmentControllerConfig{})
			Expect(message).To(ContainSubstring(gpuTestModel))
			Expect(message).To(ContainSubstring("the model wins"))
		})
	})

	Describe("diagnostics", func() {
		It("does nothing when the environment requests no GPU", func() {
			env := vmTestEnvironment()
			r, _, _ := newLifecycleReconciler(env)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.requested).To(BeFalse())
		})

		It("reports GpuUnavailable when KubeVirt has no externalResourceProvider entry", func() {
			env := gpuEnvironment()
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt())
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.requested).To(BeTrue())
			Expect(state.ready).To(BeFalse())
			Expect(state.reason).To(Equal(vmReasonGpuUnavailable))
			Expect(state.message).To(ContainSubstring(vmGPUDeviceResource))
		})

		It("reports GpuUnavailable when the entry does not set externalResourceProvider", func() {
			env := gpuEnvironment()
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, false)))
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonGpuUnavailable))
		})

		It("reports GpuUnavailable when the PCI selector does not match MetaX", func() {
			env := gpuEnvironment()
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry("10de:2330", true)))
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonGpuUnavailable))
			Expect(state.message).To(ContainSubstring("PCI"))
		})

		It("reports GpuUnavailable when the MetaX selector is a stale product id", func() {
			env := gpuEnvironment()
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry("9999:4000", true)))
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonGpuUnavailable))
			Expect(state.message).To(ContainSubstring(vmMetaxMXC500PCIProduct))
		})

		It("validates the MXC500 PCI selector when the model is omitted", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Model = ""
			node := gpuTestNode(1, nil)
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry("9999:4000", true)), node)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonGpuUnavailable))
			Expect(state.message).To(ContainSubstring(vmMetaxMXC500PCIProduct))
		})

		It("accepts a model-less request with the MXC500 PCI selector and node", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Model = ""
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.ready).To(BeTrue())
		})

		It("rejects a model-less request on a node labelled with another model", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Model = ""
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestOtherModel})
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonGpuNotReadyOnNode))
		})

		It("reports GpuNotReadyOnNode when the matching node has a blocking taint", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			node.Spec.Taints = []corev1.Taint{{Key: "dedicated", Value: "metax", Effect: corev1.TaintEffectNoSchedule}}
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonGpuNotReadyOnNode))

			node.Spec.Taints[0].Effect = corev1.TaintEffectNoExecute
			r, _, _ = newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node)
			state, err = r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonGpuNotReadyOnNode))

			node.Spec.Taints[0].Effect = corev1.TaintEffectPreferNoSchedule
			r, _, _ = newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node)
			state, err = r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.ready).To(BeTrue())
		})

		It("accepts a NoSchedule taint on the GPU resource the launcher requests", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			node.Spec.Taints = []corev1.Taint{{Key: vmGPUDeviceResource, Effect: corev1.TaintEffectNoSchedule}}
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.ready).To(BeTrue())

			node.Spec.Taints[0].Effect = corev1.TaintEffectNoExecute
			r, _, _ = newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node)
			state, err = r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonGpuNotReadyOnNode))
		})

		It("accepts a case-variant model against an MXC500 node label", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Model = gpuTestLowerModel
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.ready).To(BeTrue())
		})

		It("requires a selector label to exist even when the requested value is empty", func() {
			env := gpuEnvironment()
			env.Spec.NodeSelector = map[string]string{vmTestZoneLabel: ""}
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonGpuNotReadyOnNode))

			node.Labels[vmTestZoneLabel] = ""
			r, _, _ = newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node)
			state, err = r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.ready).To(BeTrue())
		})

		It("accepts the 0x-prefixed PCI selector form", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry("0x9999:0x4001", true)), node)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.ready).To(BeTrue())
		})

		It("reports GpuNotReadyOnNode when no matching node advertises the resource", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestOtherModel})
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonGpuNotReadyOnNode))
		})

		It("reports GpuNotReadyOnNode when the node has no allocatable GPU resource", func() {
			env := gpuEnvironment()
			node := gpuTestNode(0, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonGpuNotReadyOnNode))
		})

		It("reports GpuNotReadyOnNode when the matching node is not Ready", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonGpuNotReadyOnNode))
			Expect(state.message).To(ContainSubstring("ready, schedulable"))
		})

		It("reports GpuNotReadyOnNode when the matching node is cordoned", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			node.Spec.Unschedulable = true
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonGpuNotReadyOnNode))
			Expect(state.message).To(ContainSubstring("ready, schedulable"))
		})

		It("keeps a running guest's cordoned node eligible for capacity", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			node.Spec.Unschedulable = true
			own := gpuTestLauncherPod(env.Namespace, env.Name)
			vmi := rebuildTestVMI(env, gpuTestNodeName, nil)
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node, own)
			state, err := r.reconcileVMGPU(ctx, env, vmi)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.ready).To(BeTrue())
		})

		It("does not count a running guest's node that no longer matches the selector", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestOtherModel})
			own := gpuTestLauncherPod(env.Namespace, env.Name)
			vmi := rebuildTestVMI(env, gpuTestNodeName, nil)
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node, own)
			state, err := r.reconcileVMGPU(ctx, env, vmi)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonGpuNotReadyOnNode))
			Expect(state.message).To(ContainSubstring("No node matches"))
		})

		It("does not keep a running guest's node eligible when it is NotReady", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}
			own := gpuTestLauncherPod(env.Namespace, env.Name)
			vmi := rebuildTestVMI(env, gpuTestNodeName, nil)
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node, own)
			state, err := r.reconcileVMGPU(ctx, env, vmi)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonGpuNotReadyOnNode))
		})

		It("reports InsufficientGpu when every card on the matching node is allocated", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			occupant := gpuTestPod("occupant", "other", nil)
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node, occupant)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonInsufficientGpu))
		})

		It("counts a terminating pod that still holds a card", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			occupant := gpuTestPod("occupant", "other", nil)
			now := metav1.Now()
			occupant.DeletionTimestamp = &now
			occupant.Finalizers = []string{"keep-for-test"}
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node, occupant)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonInsufficientGpu))
		})

		It("counts init-container and restartable-sidecar GPU requests", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			occupant := gpuTestPod("occupant", "other", nil)
			occupant.Spec.Containers = nil
			occupant.Spec.InitContainers = []corev1.Container{{
				Name: "loader",
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceName(vmGPUDeviceResource): resource.MustParse("1"),
				}},
			}}
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node, occupant)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonInsufficientGpu))

			Always := corev1.ContainerRestartPolicyAlways
			occupant.Spec.InitContainers = []corev1.Container{{
				Name:          "sidecar",
				RestartPolicy: &Always,
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceName(vmGPUDeviceResource): resource.MustParse("1"),
				}},
			}}
			r, _, _ = newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node, occupant)
			state, err = r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonInsufficientGpu))
		})

		It("does not sum sequential init containers into one pod's request", func() {
			pod := gpuTestPod("sequential", "other", nil)
			pod.Spec.Containers = nil
			pod.Spec.InitContainers = []corev1.Container{
				{Name: "first", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceName(vmGPUDeviceResource): resource.MustParse("1"),
				}}},
				{Name: "second", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceName(vmGPUDeviceResource): resource.MustParse("1"),
				}}},
			}
			Expect(vmPodGPURequest(pod)).To(Equal(int64(1)))

			pod.Spec.InitContainers = append(pod.Spec.InitContainers, corev1.Container{
				Name: "third", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceName(vmGPUDeviceResource): resource.MustParse("1"),
				}},
			})
			Expect(vmPodGPURequest(pod)).To(Equal(int64(1)))
		})

		It("reports InsufficientGpu when count exceeds the free cards on one node", func() {
			env := gpuEnvironment()
			env.Spec.Resources.GPU.Count = ptrTo(int32(2))
			node := gpuTestNode(2, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			occupant := gpuTestPod("occupant", "other", nil)
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node, occupant)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonInsufficientGpu))
		})

		It("reports Ready when the node has free cards and excludes the environment's own launcher pod", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			own := gpuTestLauncherPod(env.Namespace, env.Name)
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node, own)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.requested).To(BeTrue())
			Expect(state.ready).To(BeTrue())
		})

		It("counts a pod that carries the environment label without being its launcher", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			foreign := gpuTestPod("foreign", env.Namespace, vmLabels(env.Name))
			r, _, _ := newLifecycleReconciler(env, gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true)), node, foreign)
			state, err := r.reconcileVMGPU(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonInsufficientGpu))
		})
	})

	Describe("watch mapping", func() {
		It("enqueues every environment when a node's scheduling inputs change", func() {
			gpu := gpuEnvironment()
			gpu.Name = "gpu-watch-env"
			other := vmTestEnvironment()
			other.Name = "cpu-watch-env"
			other.UID = "cpu-watch-uid"
			c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(gpu, other).Build()
			r := &VMEnvironmentReconciler{Client: c}

			reqs := r.enqueueVMEnvironmentsForNode(ctx, gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel}))
			Expect(reqs).To(HaveLen(2))
			names := []string{reqs[0].Name, reqs[1].Name}
			Expect(names).To(ConsistOf(gpu.Name, other.Name))
			for _, req := range reqs {
				Expect(req.Namespace).To(Equal(gpu.Namespace))
			}
		})

		It("ignores node updates that cannot change GPU scheduling", func() {
			oldNode := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			heartbeat := oldNode.DeepCopy()
			heartbeat.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.1"}}
			Expect(vmGPUNodeChanged(oldNode, heartbeat)).To(BeFalse())

			relabelled := oldNode.DeepCopy()
			relabelled.Labels["metax-tech.com/sku"] = "gpu-node-relabelled"
			Expect(vmGPUNodeChanged(oldNode, relabelled)).To(BeTrue())

			cordined := oldNode.DeepCopy()
			cordined.Spec.Unschedulable = true
			Expect(vmGPUNodeChanged(oldNode, cordined)).To(BeTrue())

			tainted := oldNode.DeepCopy()
			tainted.Spec.Taints = []corev1.Taint{{Key: "dedicated", Value: "metax", Effect: corev1.TaintEffectNoSchedule}}
			Expect(vmGPUNodeChanged(oldNode, tainted)).To(BeTrue())

			notReady := oldNode.DeepCopy()
			notReady.Status.Conditions[0].Status = corev1.ConditionFalse
			Expect(vmGPUNodeChanged(oldNode, notReady)).To(BeTrue())

			resized := oldNode.DeepCopy()
			resized.Status.Allocatable[corev1.ResourceName(vmGPUDeviceResource)] = resource.MustParse("2")
			Expect(vmGPUNodeChanged(oldNode, resized)).To(BeTrue())
		})

		It("maps an ordinary GPU-holding pod to every GPU environment and ignores other pods", func() {
			gpu := gpuEnvironment()
			gpu.Name = "gpu-watch-env"
			other := vmTestEnvironment()
			other.Name = "cpu-watch-env"
			other.UID = "cpu-watch-uid"
			c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(gpu, other).Build()
			r := &VMEnvironmentReconciler{Client: c}

			reqs := r.enqueueForVMPod(ctx, gpuTestPod("occupant", "other", nil))
			Expect(reqs).To(HaveLen(1))
			Expect(reqs[0].Name).To(Equal(gpu.Name))

			cpuPod := gpuTestPod("cpu", "other", nil)
			cpuPod.Spec.Containers[0].Resources.Requests = nil
			Expect(r.enqueueForVMPod(ctx, cpuPod)).To(BeEmpty())
		})
	})

	Describe("whole pass", func() {
		It("keeps a running environment Pending with the GPU diagnostic and renders no VM", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			occupant := gpuTestPod("occupant", "other", nil)
			kv := gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true))
			objs := append(gpuTestPlatform(kv), env, node, occupant)
			r, c := roceFullReconciler(objs...)
			desired := env.DeepCopy()
			_, err := r.reconcile(ctx, env, desired)
			Expect(err).NotTo(HaveOccurred())

			verdict := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionPlatformReady)
			Expect(verdict).NotTo(BeNil())
			Expect(verdict.Status).To(Equal(metav1.ConditionFalse))
			Expect(verdict.Reason).To(Equal(vmReasonInsufficientGpu))
			Expect(desired.Status.Phase).NotTo(BeNil())
			Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhasePending))

			stored := newVirtualMachineObject()
			Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(env), stored))).To(BeTrue(),
				"nothing is rendered while the GPU prerequisite is unmet")
		})

		It("refuses an excessive GPU count on a stopped environment and renders no VM", func() {
			env := gpuEnvironment()
			env.Spec.Running = false
			env.Spec.Resources.GPU.Count = ptrTo(vmGPUMaxCount + 1)
			objs := append(gpuTestPlatform(gpuTestKubeVirt()), env)
			r, c := roceFullReconciler(objs...)
			desired := env.DeepCopy()
			_, err := r.reconcile(ctx, env, desired)
			Expect(err).NotTo(HaveOccurred())

			accepted := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionAccepted)
			Expect(accepted).NotTo(BeNil())
			Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
			Expect(accepted.Reason).To(Equal(reasonNotSupported))
			Expect(accepted.Message).To(ContainSubstring("supported maximum"))

			stored := newVirtualMachineObject()
			Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(env), stored))).To(BeTrue())
		})

		It("reports a ready GPU guest as not live-migratable and renders evictionStrategy None", func() {
			env := gpuEnvironment()
			node := gpuTestNode(1, map[string]string{defaultVMGPUModelLabel: gpuTestModel})
			kv := gpuTestKubeVirt(gpuTestEntry(gpuTestSelector, true))
			objs := append(gpuTestPlatform(kv), env, node)
			r, c := roceFullReconciler(objs...)
			desired := env.DeepCopy()
			_, err := r.reconcile(ctx, env, desired)
			Expect(err).NotTo(HaveOccurred())

			migratable := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionLiveMigratable)
			Expect(migratable).NotTo(BeNil())
			Expect(migratable.Status).To(Equal(metav1.ConditionFalse))
			Expect(migratable.Reason).To(Equal(reasonPassthroughDevices))

			stored := newVirtualMachineObject()
			Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
			strategy, _, err := unstructured.NestedString(stored.Object,
				"spec", "template", "spec", "evictionStrategy")
			Expect(err).NotTo(HaveOccurred())
			Expect(strategy).To(Equal("None"))
		})

		It("keeps a running guest that still holds its GPU not live-migratable after the spec drops it", func() {
			env := vmTestEnvironment()
			vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)
			ownedBy(vm, env)
			vmi := instanceCarryingDisks(gpuEnvironment(), nil)
			objs := append(gpuTestPlatform(gpuTestKubeVirt()), env, vm, vmi)
			r, _ := roceFullReconciler(objs...)
			desired := env.DeepCopy()
			_, err := r.reconcile(ctx, env, desired)
			Expect(err).NotTo(HaveOccurred())

			migratable := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionLiveMigratable)
			Expect(migratable).NotTo(BeNil(), "status: %+v", desired.Status)
			Expect(migratable.Status).To(Equal(metav1.ConditionFalse))
			Expect(migratable.Reason).To(Equal(reasonPassthroughDevices))
		})

		It("reports a restart as required when a running guest keeps a stale eviction strategy", func() {
			env := vmTestEnvironment()
			vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)
			ownedBy(vm, env)
			vmi := instanceCarryingDisks(gpuEnvironment(), nil)
			Expect(unstructured.SetNestedField(vmi.Object, vmEvictionStrategyLiveMigrate,
				specField, "evictionStrategy")).To(Succeed())
			vmi.Object[statusField] = map[string]any{phaseField: vmiPhaseRunning, vmMigrationNodeNameKey: gpuTestNodeName}
			objs := append(gpuTestPlatform(gpuTestKubeVirt()), env, vm, vmi)
			r, _ := roceFullReconciler(objs...)
			desired := env.DeepCopy()
			_, err := r.reconcile(ctx, env, desired)
			Expect(err).NotTo(HaveOccurred())

			migratable := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionLiveMigratable)
			Expect(migratable).NotTo(BeNil(), "status: %+v", desired.Status)
			Expect(migratable.Status).To(Equal(metav1.ConditionFalse))
			Expect(migratable.Message).To(ContainSubstring("restart is required"))
		})
	})
})
