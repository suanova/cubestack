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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	ipamv1alpha1 "github.com/suanova/cubestack/api/ipam/v1alpha1"
	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	vmTestNodeName           = "node-a"
	vmTestRoCEMissingMessage = "no RoCE pool"
	vmTestRoCEPool           = "vm-test-roce-pool"
	vmTestRoCEAddress        = "10.57.128.21"
	vmTestRoCEOther          = "vm-test-roce-pool-other"
	roceTestOwnPodName       = "own-virt-launcher"
)

// roceTestAttachment is the attachment of a ready environment: a shared NAD, the
// resource, and the address IPAM assigned.
func roceTestAttachment() *vmRoCEAttachment {
	return &vmRoCEAttachment{
		NAD:          defaultVMRoCENetwork,
		Resource:     defaultVMRoCEResource,
		Address:      vmTestRoCEAddress,
		PrefixLength: vmRoCEDefaultPrefixLength,
		MTU:          vmRoCEMTU,
	}
}

// roceEnvironment is the minimal environment asking for a RoCE VF.
func roceEnvironment() *aiv1alpha1.VMEnvironment {
	env := vmTestEnvironment()
	env.Spec.Network = &aiv1alpha1.VMNetworkSpec{RDMAEnabled: true, RDMAType: aiv1alpha1.RDMATypeRoCE}
	return env
}

// roceTestPool is the RoCE pool that serves the environment's namespace.
func roceTestPool() *ipamv1alpha1.IPPool {
	return &ipamv1alpha1.IPPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:   vmTestRoCEPool,
			Labels: map[string]string{vmRoCEPoolLabelKey: vmRoCEPoolLabelValue},
		},
		Spec: ipamv1alpha1.IPPoolSpec{
			Range:      ipamv1alpha1.IPRange{Start: "10.57.128.1", End: "10.57.128.254"},
			Namespaces: []string{testNamespace},
		},
	}
}

// roceTestNAD is the shared SR-IOV NetworkAttachmentDefinition the VMI names.
func roceTestNAD() *unstructured.Unstructured {
	nad := &unstructured.Unstructured{}
	nad.SetGroupVersionKind(networkAttachmentDefinitionGVK)
	nad.SetNamespace("cubestack-system")
	nad.SetName("vm-roce-network")
	nad.SetAnnotations(map[string]string{vmRoCENADResourceAnnotation: defaultVMRoCEResource})
	nad.Object["spec"] = map[string]any{
		"config": `{"cniVersion":"1.0.0","name":"vm-roce-network","type":"sriov","vlan":0,"logLevel":"info"}`,
	}
	return nad
}

// roceTestNode is a schedulable node advertising the given number of RoCE VFs.
func roceTestNode(count int64) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: vmTestNodeName},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceName(defaultVMRoCEResource): *resource.NewQuantity(count, resource.DecimalSI),
			},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

// roceTestClaim is the address-only claim the controller creates, as IPAM leaves
// it: no NAD and bound to the RoCE pool.
func roceTestClaim(env *aiv1alpha1.VMEnvironment) *ipamv1alpha1.IPClaim {
	claim := &ipamv1alpha1.IPClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vmRoCEIPClaimName(env),
			Namespace: env.Namespace,
			Labels:    vmLabels(env.Name),
		},
		Spec: ipamv1alpha1.IPClaimSpec{PoolRef: vmTestRoCEPool},
	}
	ownedBy(claim, env)
	claim.Status.AssignedIP = vmTestRoCEAddress
	return claim
}

// roceReconciler is the in-memory reconciler with IPAM, Multus and the core
// kinds served.
func roceReconciler(objs ...client.Object) (*VMEnvironmentReconciler, client.Client) {
	r, c, _ := underlayReconciler(objs...)
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(ipamv1alpha1.GroupVersion.WithKind("IPClaim"), meta.RESTScopeNamespace)
	mapper.Add(ipamv1alpha1.GroupVersion.WithKind("IPPool"), meta.RESTScopeRoot)
	mapper.Add(networkAttachmentDefinitionGVK, meta.RESTScopeNamespace)
	r.RESTMapper = mapper
	return r, c
}

// roceFullReconciler adds the KubeVirt kinds a whole pass renders, on top of
// the kinds reconcileRoCE reads.
func roceFullReconciler(objs ...client.Object) (*VMEnvironmentReconciler, client.Client) {
	r, c := roceReconciler(objs...)
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(ipamv1alpha1.GroupVersion.WithKind("IPClaim"), meta.RESTScopeNamespace)
	mapper.Add(ipamv1alpha1.GroupVersion.WithKind("IPPool"), meta.RESTScopeRoot)
	mapper.Add(networkAttachmentDefinitionGVK, meta.RESTScopeNamespace)
	mapper.Add(virtualMachineGVK, meta.RESTScopeNamespace)
	mapper.Add(dataVolumeGVK, meta.RESTScopeNamespace)
	r.RESTMapper = mapper
	r.Config.KubeVirtNamespace = testKubeVirtNamespace
	r.Config.KubeVirtName = testKubeVirtName
	return r, c
}

// roceTestBaseObjects is the smallest object set that lets reconcileRoCE reach
// its claim step: a RoCE environment, its pool, the shared NAD and one node
// advertising a VF.
func roceTestBaseObjects(env *aiv1alpha1.VMEnvironment) []client.Object {
	return []client.Object{env, roceTestPool(), roceTestNAD(), roceTestNode(1)}
}

// combinedPlacementEnvironment asks for both a GPU (with no model pinned) and a
// RoCE VF, the case where the two attachments must share a node.
func combinedPlacementEnvironment() *aiv1alpha1.VMEnvironment {
	env := gpuEnvironmentFor(aiv1alpha1.AcceleratorVendorNvidia, "")
	env.Spec.Network = &aiv1alpha1.VMNetworkSpec{RDMAEnabled: true, RDMAType: aiv1alpha1.RDMATypeRoCE}
	return env
}

// combinedPlacementNode advertises the given GPU cards and RoCE VFs.
func combinedPlacementNode(name string, gpus, vfs int64) *corev1.Node {
	allocatable := corev1.ResourceList{}
	if gpus > 0 {
		allocatable[corev1.ResourceName("nvidia.com/gpu")] = *resource.NewQuantity(gpus, resource.DecimalSI)
	}
	if vfs > 0 {
		allocatable[corev1.ResourceName(defaultVMRoCEResource)] = *resource.NewQuantity(vfs, resource.DecimalSI)
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Allocatable: allocatable,
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

// registerRoCEKind teaches the fake client's scheme Multus's NAD kind, which the
// in-memory tests store as an unstructured object.
func registerRoCEKind() {
	if !testScheme.Recognizes(networkAttachmentDefinitionGVK) {
		testScheme.AddKnownTypeWithName(networkAttachmentDefinitionGVK, &unstructured.Unstructured{})
	}
}

var _ = Describe("VMEnvironment RoCE VF passthrough", func() {
	BeforeEach(registerRoCEKind)

	Describe("rendering", func() {
		It("attaches the VF interface, its multus network and the extended resource", func() {
			env := roceEnvironment()
			roce := roceTestAttachment()
			vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, roce)

			domain := vm.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["domain"].(map[string]any)
			interfaces := domain["devices"].(map[string]any)["interfaces"].([]any)
			last := interfaces[len(interfaces)-1].(map[string]any)
			Expect(last["name"]).To(Equal(vmRoCEInterfaceName))
			Expect(last).To(HaveKey("sriov"))
			Expect(last["sriov"]).To(Equal(map[string]any{}))

			templateSpec := vm.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
			networks := templateSpec["networks"].([]any)
			lastNetwork := networks[len(networks)-1].(map[string]any)
			Expect(lastNetwork["name"]).To(Equal(vmRoCEInterfaceName))
			Expect(lastNetwork["multus"]).To(Equal(map[string]any{"networkName": defaultVMRoCENetwork}))

			resources := domain["resources"].(map[string]any)
			Expect(resources["requests"]).To(HaveKeyWithValue(defaultVMRoCEResource, "1"))
			Expect(resources["limits"]).To(HaveKeyWithValue(defaultVMRoCEResource, "1"))
		})

		It("keeps the interface order pod, underlay, roce", func() {
			env := roceEnvironment()
			env.Spec.Network.Underlay = &aiv1alpha1.VMUnderlaySpec{Pool: vmTestUnderlayPool}
			vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, roceTestAttachment())
			domain := vm.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["domain"].(map[string]any)
			interfaces := domain["devices"].(map[string]any)["interfaces"].([]any)
			names := make([]string, 0, len(interfaces))
			for _, raw := range interfaces {
				names = append(names, raw.(map[string]any)["name"].(string))
			}
			Expect(names).To(Equal([]string{vmPodInterfaceName, vmUnderlayInterfaceName, vmRoCEInterfaceName}))
		})

		It("leaves a non-RoCE environment unchanged", func() {
			env := vmTestEnvironment()
			vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)
			domain := vm.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["domain"].(map[string]any)
			interfaces := domain["devices"].(map[string]any)["interfaces"].([]any)
			Expect(interfaces).To(HaveLen(1))
			Expect(domain["resources"].(map[string]any)).NotTo(HaveKey("limits"))
			Expect(vm.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["networks"].([]any)).To(HaveLen(1))
		})

		It("renders the netplan entry matched by driver with the guest address", func() {
			env := roceEnvironment()
			data := vmNetworkDataWithRoCE(env, []string{testVMDNSServer}, nil, roceTestAttachment())
			var parsed struct {
				Ethernets map[string]struct {
					Match struct {
						Driver string `json:"driver"`
					} `json:"match"`
					DHCP4     bool     `json:"dhcp4"`
					AcceptRA  bool     `json:"accept-ra"`
					Addresses []string `json:"addresses"`
					MTU       int      `json:"mtu"`
				} `json:"ethernets"`
			}
			Expect(yaml.Unmarshal([]byte(data), &parsed)).To(Succeed())
			entry, ok := parsed.Ethernets[vmRoCEInterfaceName]
			Expect(ok).To(BeTrue(), data)
			Expect(entry.Match.Driver).To(Equal("mlx5_core"))
			Expect(entry.DHCP4).To(BeFalse())
			Expect(entry.AcceptRA).To(BeFalse())
			Expect(entry.Addresses).To(Equal([]string{vmTestRoCEAddress + "/24"}))
			Expect(entry.MTU).To(Equal(vmRoCEMTU))
		})

		It("omits the netplan entry and the script while the address is not assigned", func() {
			env := roceEnvironment()
			pending := &vmRoCEAttachment{NAD: defaultVMRoCENetwork, Resource: defaultVMRoCEResource,
				PrefixLength: vmRoCEDefaultPrefixLength, MTU: vmRoCEMTU}
			Expect(vmNetworkDataWithRoCE(env, nil, nil, pending)).NotTo(ContainSubstring(vmRoCEInterfaceName + ":"))
			user := vmUserDataWithRoCE(env, nil, "", nil, nil, pending)
			Expect(user).NotTo(ContainSubstring(vmRoCEUpScriptPath))
			Expect(user).NotTo(ContainSubstring(vmRoCEUpScriptPath + " "))
		})

		It("writes the idempotent roce-up script, runs it with the generated arguments, and keeps it in the log", func() {
			env := roceEnvironment()
			roce := roceTestAttachment()
			user := vmUserDataWithRoCE(env, nil, "", nil, nil, roce)

			var parsed struct {
				WriteFiles []struct {
					Path        string `json:"path"`
					Permissions string `json:"permissions"`
					Content     string `json:"content"`
				} `json:"write_files"`
				Runcmd []any `json:"runcmd"`
			}
			Expect(yaml.Unmarshal([]byte(user), &parsed)).To(Succeed())
			var script string
			for _, file := range parsed.WriteFiles {
				if file.Path == vmRoCEUpScriptPath {
					script = file.Content
					Expect(file.Permissions).To(Equal("0755"))
				}
			}
			Expect(script).NotTo(BeEmpty())
			Expect(script).To(ContainSubstring("modprobe mlx5_ib"))
			Expect(script).To(ContainSubstring("linux-modules-extra"))
			Expect(script).To(ContainSubstring(`= "mlx5_core"`))
			Expect(script).To(ContainSubstring(`ip addr add "$ADDR" dev "$vf"`))
			Expect(script).To(ContainSubstring("grep -qF"))

			Expect(parsed.Runcmd).To(HaveLen(2))
			Expect(strings.TrimSpace(parsed.Runcmd[1].(string))).To(Equal("/usr/local/bin/roce-up 10.57.128.21/24 1500 2>&1 | tee /var/log/roce-up.log"))
		})

		It("generates the roce-up arguments from the attachment", func() {
			roce := roceTestAttachment()
			Expect(vmRoCEUpArgs(roce)).To(Equal("10.57.128.21/24 1500"))
			Expect(vmRoCEUpCommand(roce)).To(Equal("/usr/local/bin/roce-up 10.57.128.21/24 1500 2>&1 | tee /var/log/roce-up.log"))
		})

		It("changes the firmware UUID when the RoCE attachment changes", func() {
			env := roceEnvironment()
			without := vmFirmwareUUIDWithRoCE(env, nil, nil, nil, nil)
			attached := roceTestAttachment()
			with := vmFirmwareUUIDWithRoCE(env, nil, nil, nil, attached)
			Expect(with).NotTo(Equal(without))
			Expect(vmFirmwareUUIDWithRoCE(env, nil, nil, nil, attached)).To(Equal(with))

			moved := *attached
			moved.Address = "10.57.128.22"
			Expect(vmFirmwareUUIDWithRoCE(env, nil, nil, nil, &moved)).NotTo(Equal(with))
		})
	})

	Describe("InfiniBand rejection", func() {
		It("rejects rdmaType=infiniband with RdmaTypeNotSupported and the documented message", func() {
			env := vmTestEnvironment()
			env.Spec.Network = &aiv1alpha1.VMNetworkSpec{
				RDMAEnabled: true, RDMAType: aiv1alpha1.RDMATypeInfiniBand,
			}
			image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
			findings := vmSpecFindings(env, image, nil, nil, nil, nil)
			Expect(findings).To(HaveLen(1))
			Expect(findings[0].reason).To(Equal(reasonRdmaTypeNotSupported))
			Expect(findings[0].message).To(Equal("InfiniBand VF passthrough is not supported in P2; delivered in P3"))

			r, _, _ := newLifecycleReconciler()
			desired := env.DeepCopy()
			handled, err := r.vmSpecGate(ctx, env, desired, image, nil, nil, nil, nil, nil, r.Config.defaulted(), time.Now())
			Expect(err).NotTo(HaveOccurred())
			Expect(handled).To(BeTrue())
			accepted := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionAccepted)
			Expect(accepted).NotTo(BeNil())
			Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
			Expect(accepted.Reason).To(Equal(reasonRdmaTypeNotSupported))
			Expect(accepted.Message).To(Equal("InfiniBand VF passthrough is not supported in P2; delivered in P3"))
			Expect(desired.Status.Phase).NotTo(BeNil())
			Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		})
	})

	Describe("reconcileRoCE", func() {
		It("does nothing when the environment does not ask for RoCE", func() {
			env := vmTestEnvironment()
			r, _, _ := underlayReconciler(env)
			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.requested).To(BeFalse())
			Expect(state.ready).To(BeFalse())
		})

		It("reports RdmaUnavailable when no project RoCE pool exists", func() {
			env := roceEnvironment()
			pool := roceTestPool()
			pool.Spec.Namespaces = []string{"another-namespace"}
			r, c := roceReconciler(env, pool, roceTestNAD(), roceTestNode(1))

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.requested).To(BeTrue())
			Expect(state.ready).To(BeFalse())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring(vmRoCEPoolLabelKey))
			Expect(state.message).To(ContainSubstring(testNamespace))

			var claims ipamv1alpha1.IPClaimList
			Expect(c.List(ctx, &claims)).To(Succeed())
			Expect(claims.Items).To(BeEmpty())
		})

		It("keeps a running environment Pending with RdmaUnavailable when it cannot get a VF", func() {
			env := roceEnvironment()
			objs := append(underlayPlatform(), env)
			r, c := roceFullReconciler(objs...)
			desired := env.DeepCopy()
			_, err := r.reconcile(ctx, env, desired)
			Expect(err).NotTo(HaveOccurred())

			verdict := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionPlatformReady)
			Expect(verdict).NotTo(BeNil())
			Expect(verdict.Status).To(Equal(metav1.ConditionFalse))
			Expect(verdict.Reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(verdict.Message).To(ContainSubstring(vmRoCEPoolLabelKey))
			Expect(desired.Status.Phase).NotTo(BeNil())
			Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhasePending))

			// Nothing was rendered for a guest that cannot get its VF.
			stored := newVirtualMachineObject()
			Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(env), stored))).To(BeTrue())
		})

		It("reports RdmaUnavailable when no RoCE pool is labelled", func() {
			env := roceEnvironment()
			pool := roceTestPool()
			pool.Labels = nil
			r, _ := roceReconciler(env, pool, roceTestNAD(), roceTestNode(1))

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
		})

		It("reports RdmaUnavailable when multiple RoCE pools serve the namespace", func() {
			env := roceEnvironment()
			other := roceTestPool()
			other.Name = vmTestRoCEOther
			r, _ := roceReconciler(env, roceTestPool(), other, roceTestNAD(), roceTestNode(1))

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring(vmTestRoCEPool))
			Expect(state.message).To(ContainSubstring(vmTestRoCEOther))
		})

		It("reports RdmaUnavailable when the shared NAD is missing", func() {
			env := roceEnvironment()
			r, _ := roceReconciler(env, roceTestPool(), roceTestNode(1))

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring(defaultVMRoCENetwork))
			Expect(state.message).To(ContainSubstring("does not exist"))
		})

		It("reports RdmaUnavailable when the shared NAD has no resource annotation", func() {
			env := roceEnvironment()
			nad := roceTestNAD()
			nad.SetAnnotations(nil)
			r, _ := roceReconciler(env, roceTestPool(), nad, roceTestNode(1))

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring(vmRoCENADResourceAnnotation))
			Expect(state.message).To(ContainSubstring(defaultVMRoCEResource))
		})

		It("reports RdmaUnavailable when the shared NAD names another resource", func() {
			env := roceEnvironment()
			nad := roceTestNAD()
			nad.SetAnnotations(map[string]string{vmRoCENADResourceAnnotation: "mellanox.com/other"})
			r, _ := roceReconciler(env, roceTestPool(), nad, roceTestNode(1))

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring("mellanox.com/other"))
			Expect(state.message).To(ContainSubstring(defaultVMRoCEResource))
			Expect(state.message).To(ContainSubstring("--vm-roce-resource"))
		})

		It("reports RdmaUnavailable when an address-only pool spans more than one /24", func() {
			env := roceEnvironment()
			pool := roceTestPool()
			pool.Spec.Range = ipamv1alpha1.IPRange{Start: "10.57.128.10", End: "10.57.129.200"}
			r, _ := roceReconciler(env, pool, roceTestNAD(), roceTestNode(1))

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring(vmTestRoCEPool))
			Expect(state.message).To(ContainSubstring("more than one /24"))
		})

		It("reports RdmaUnavailable when no node advertises the resource", func() {
			env := roceEnvironment()
			r, _ := roceReconciler(env, roceTestPool(), roceTestNAD(), roceTestNode(0))

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring(defaultVMRoCEResource))
			Expect(state.message).To(ContainSubstring("--vm-roce-resource"))
		})

		It("does not count a node tainted on the GPU resource for a RoCE-only environment", func() {
			env := roceEnvironment()
			node := roceTestNode(1)
			node.Spec.Taints = []corev1.Taint{{Key: gpuTestDeviceResource, Effect: corev1.TaintEffectNoSchedule}}
			r, _ := roceReconciler(env, roceTestPool(), roceTestNAD(), node)

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring("No schedulable node"))
		})

		It("counts a node tainted on the GPU resource when the environment requests a GPU", func() {
			env := gpuEnvironment()
			env.Spec.Network = &aiv1alpha1.VMNetworkSpec{RDMAEnabled: true, RDMAType: aiv1alpha1.RDMATypeRoCE}
			node := roceTestNode(1)
			node.Labels = map[string]string{gpuTestModelLabel: gpuTestModel}
			node.Spec.Taints = []corev1.Taint{{Key: gpuTestDeviceResource, Effect: corev1.TaintEffectNoSchedule}}
			r, _ := roceReconciler(env, roceTestPool(), roceTestNAD(), node)

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).NotTo(Equal(vmReasonRoCEUnavailable))
		})

		It("reports RdmaUnavailable when every VF is in use", func() {
			env := roceEnvironment()
			holder := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "other-vm-pod", Namespace: testNamespace},
				Spec: corev1.PodSpec{
					NodeName: vmTestNodeName,
					Containers: []corev1.Container{{
						Name: launcherContainerName,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceName(defaultVMRoCEResource): resource.MustParse("1")},
						},
					}},
				},
			}
			r, _ := roceReconciler(env, roceTestPool(), roceTestNAD(), roceTestNode(1), holder)

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring("no RoCE VF is free"))
		})

		It("counts an init container's VF request", func() {
			env := roceEnvironment()
			holder := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "init-vm-pod", Namespace: testNamespace},
				Spec: corev1.PodSpec{
					NodeName: vmTestNodeName,
					InitContainers: []corev1.Container{{
						Name: "prepare-vf",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceName(defaultVMRoCEResource): resource.MustParse("1")},
						},
					}},
				},
			}
			r, _ := roceReconciler(env, roceTestPool(), roceTestNAD(), roceTestNode(1), holder)

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring("no RoCE VF is free"))
		})

		It("counts a terminating pod that still holds a VF", func() {
			env := roceEnvironment()
			now := metav1.Now()
			holder := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "terminating-vm-pod", Namespace: testNamespace,
					DeletionTimestamp: &now, Finalizers: []string{"keep-for-test"},
				},
				Spec: corev1.PodSpec{
					NodeName: vmTestNodeName,
					Containers: []corev1.Container{{
						Name: launcherContainerName,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceName(defaultVMRoCEResource): resource.MustParse("1")},
						},
					}},
				},
			}
			r, _ := roceReconciler(env, roceTestPool(), roceTestNAD(), roceTestNode(1), holder)

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring("no RoCE VF is free"))
		})

		It("does not count an unscheduled pod as occupying a VF", func() {
			env := roceEnvironment()
			unscheduled := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "unschedulable-pod", Namespace: testNamespace},
				Spec: corev1.PodSpec{
					NodeSelector: map[string]string{gpuTestHostnameLabel: "no-such-node"},
					Containers: []corev1.Container{{
						Name: launcherContainerName,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceName(defaultVMRoCEResource): resource.MustParse("1")},
						},
					}},
				},
			}
			r, c := roceReconciler(append(roceTestBaseObjects(env), unscheduled)...)

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(reasonPlatformNotReady))
			var claim ipamv1alpha1.IPClaim
			Expect(c.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: vmRoCEIPClaimName(env)}, &claim)).To(Succeed())
		})

		It("does not count the environment's own pods as consuming its VF", func() {
			env := roceEnvironment()
			own := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: roceTestOwnPodName, Namespace: testNamespace,
					Labels: vmLabels(env.Name),
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: launcherContainerName,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceName(defaultVMRoCEResource): resource.MustParse("1")},
					},
				}}},
			}
			objs := append(roceTestBaseObjects(env), own)
			r, c := roceReconciler(objs...)

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).NotTo(Equal(vmReasonRoCEUnavailable))

			var claim ipamv1alpha1.IPClaim
			Expect(c.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: vmRoCEIPClaimName(env)}, &claim)).To(Succeed())
		})

		It("creates an address-only claim owned by the environment and waits for IPAM", func() {
			env := roceEnvironment()
			r, c := roceReconciler(roceTestBaseObjects(env)...)

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.requested).To(BeTrue())
			Expect(state.ready).To(BeFalse())
			Expect(state.reason).To(Equal(reasonPlatformNotReady))
			Expect(state.message).To(ContainSubstring(vmTestRoCEPool))

			claim := &ipamv1alpha1.IPClaim{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: vmRoCEIPClaimName(env)}, claim)).To(Succeed())
			Expect(claim.Spec.PoolRef).To(Equal(vmTestRoCEPool))
			Expect(claim.Spec.NAD).To(BeEmpty())
			Expect(claim.Labels).To(HaveKeyWithValue(vmEnvironmentLabelKey, env.Name))
			Expect(vmOwnedBy(claim, env)).To(BeTrue())
		})

		It("reports the bound address and the pool's prefix length", func() {
			env := roceEnvironment()
			claim := roceTestClaim(env)
			setUnderlayClaimReady(claim, metav1.ConditionTrue, ipamv1alpha1.ReasonBound, "address bound")
			pool := roceTestPool()
			pool.Spec.NADTemplate = &ipamv1alpha1.NADTemplate{Subnet: "10.57.128.0/25", Gateway: "10.57.128.1", Bridge: "br0"}
			objs := []client.Object{env, pool, roceTestNAD(), roceTestNode(1), claim}
			r, _ := roceReconciler(objs...)

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.requested).To(BeTrue())
			Expect(state.ready).To(BeTrue())
			Expect(state.address).To(Equal(vmTestRoCEAddress))
			Expect(state.prefixLength).To(Equal(25))
			Expect(state.mtu).To(Equal(vmRoCEMTU))
			Expect(state.reason).To(Equal(reasonReady))
			Expect(state.message).To(ContainSubstring(vmTestRoCEAddress + "/25"))
			Expect(state.message).To(ContainSubstring(vmTestRoCEPool))
		})

		It("maps IPAM's reserved wait to Pending and its failures to RdmaUnavailable", func() {
			env := roceEnvironment()
			claim := roceTestClaim(env)
			setUnderlayClaimReady(claim, metav1.ConditionFalse, ipamv1alpha1.ReasonReserved, "address reserved")
			r, _ := roceReconciler(append(roceTestBaseObjects(env), claim)...)

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.ready).To(BeFalse())
			Expect(state.reason).To(Equal(reasonPlatformNotReady))

			setUnderlayClaimReady(claim, metav1.ConditionFalse, ipamv1alpha1.ReasonRangeExhausted, "range exhausted")
			r, _ = roceReconciler(append(roceTestBaseObjects(env), claim)...)
			state, err = r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring(ipamv1alpha1.ReasonRangeExhausted))
		})

		It("reports RdmaUnavailable when the claim belongs to another owner", func() {
			env := roceEnvironment()
			claim := roceTestClaim(env)
			claim.OwnerReferences = nil
			r, _ := roceReconciler(append(roceTestBaseObjects(env), claim)...)

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring("another owner"))
		})

		It("reports RdmaUnavailable when the claim names a NAD", func() {
			env := roceEnvironment()
			claim := roceTestClaim(env)
			claim.Spec.NAD = "some-nad"
			r, _ := roceReconciler(append(roceTestBaseObjects(env), claim)...)

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring("address-only"))
		})

		It("reports RdmaUnavailable when the claim came from a different pool", func() {
			env := roceEnvironment()
			claim := roceTestClaim(env)
			claim.Spec.PoolRef = vmTestRoCEOther
			r, _ := roceReconciler(append(roceTestBaseObjects(env), claim)...)

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring(vmTestRoCEOther))
			Expect(state.message).To(ContainSubstring(vmTestRoCEPool))
		})

		It("reports that the IPAM CRDs are missing when IPClaims are not served", func() {
			env := roceEnvironment()
			r, _, _ := newLifecycleReconciler(env)
			r.RESTMapper = meta.NewDefaultRESTMapper(nil)

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring("IPAM"))
		})

		It("does not count a cordoned node for a start without a running guest", func() {
			env := roceEnvironment()
			node := roceTestNode(1)
			node.Spec.Unschedulable = true
			r, _ := roceReconciler(env, roceTestPool(), roceTestNAD(), node)

			state, err := r.reconcileRoCE(ctx, env, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.ready).To(BeFalse())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(state.message).To(ContainSubstring("No schedulable node"))
		})

		It("keeps a running guest's cordoned node eligible for capacity", func() {
			env := roceEnvironment()
			claim := roceTestClaim(env)
			setUnderlayClaimReady(claim, metav1.ConditionTrue, ipamv1alpha1.ReasonBound, "address bound")
			node := roceTestNode(1)
			node.Spec.Unschedulable = true
			own := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: roceTestOwnPodName, Namespace: testNamespace,
					Labels: vmLabels(env.Name),
				},
				Spec: corev1.PodSpec{
					NodeName: vmTestNodeName,
					Containers: []corev1.Container{{
						Name: launcherContainerName,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceName(defaultVMRoCEResource): resource.MustParse("1")},
						},
					}},
				},
			}
			vmi := rebuildTestVMI(env, vmTestNodeName, nil)
			r, _ := roceReconciler(env, roceTestPool(), roceTestNAD(), node, claim, own)

			state, err := r.reconcileRoCE(ctx, env, vmi)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.ready).To(BeTrue())
			Expect(state.reason).To(Equal(reasonReady))
			Expect(state.address).To(Equal(vmTestRoCEAddress))
		})
		It("keeps a running guest's Ready node eligible after a selector label drifts", func() {
			env := roceEnvironment()
			env.Spec.NodeSelector = map[string]string{vmTestZoneLabel: "zone-a"}
			claim := roceTestClaim(env)
			setUnderlayClaimReady(claim, metav1.ConditionTrue, ipamv1alpha1.ReasonBound, "address bound")
			node := roceTestNode(1)
			node.Labels = map[string]string{vmTestZoneLabel: "zone-b"}
			own := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: roceTestOwnPodName, Namespace: testNamespace,
					Labels: vmLabels(env.Name),
				},
				Spec: corev1.PodSpec{
					NodeName: vmTestNodeName,
					Containers: []corev1.Container{{
						Name: launcherContainerName,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceName(defaultVMRoCEResource): resource.MustParse("1")},
						},
					}},
				},
			}
			vmi := rebuildTestVMI(env, vmTestNodeName, nil)
			r, _ := roceReconciler(env, roceTestPool(), roceTestNAD(), node, claim, own)

			state, err := r.reconcileRoCE(ctx, env, vmi)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.ready).To(BeTrue())
			Expect(state.reason).To(Equal(reasonReady))
			Expect(state.address).To(Equal(vmTestRoCEAddress))
		})

		It("does not keep a running guest's node eligible when it is NotReady", func() {
			env := roceEnvironment()
			node := roceTestNode(1)
			node.Status.Conditions[0].Status = corev1.ConditionFalse
			own := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: roceTestOwnPodName, Namespace: testNamespace,
					Labels: vmLabels(env.Name),
				},
				Spec: corev1.PodSpec{
					NodeName: vmTestNodeName,
					Containers: []corev1.Container{{
						Name: launcherContainerName,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceName(defaultVMRoCEResource): resource.MustParse("1")},
						},
					}},
				},
			}
			vmi := rebuildTestVMI(env, vmTestNodeName, nil)
			r, _ := roceReconciler(env, roceTestPool(), roceTestNAD(), node, own)

			state, err := r.reconcileRoCE(ctx, env, vmi)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.ready).To(BeFalse())
			Expect(state.reason).To(Equal(vmReasonRoCEUnavailable))
		})
	})

	Describe("GPU and RoCE common node", func() {
		It("reports no common node when the GPU and a free RoCE VF are on different nodes", func() {
			env := combinedPlacementEnvironment()
			r, _, _ := newLifecycleReconciler(env,
				combinedPlacementNode("gpu-only", 1, 0),
				combinedPlacementNode("roce-only", 0, 1))

			problem, err := r.vmGPUAndRoCECommonNodeCheck(ctx, env, r.Config, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(problem).To(ContainSubstring("same node"))
			Expect(problem).To(ContainSubstring("nvidia.com/gpu"))
			Expect(problem).To(ContainSubstring(defaultVMRoCEResource))
		})

		It("accepts a node that has both a free GPU and a free RoCE VF", func() {
			env := combinedPlacementEnvironment()
			r, _, _ := newLifecycleReconciler(env, combinedPlacementNode("both", 1, 1))

			problem, err := r.vmGPUAndRoCECommonNodeCheck(ctx, env, r.Config, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(problem).To(BeEmpty())
		})

		It("counts per-node VF use so global totals cannot mask a split", func() {
			env := combinedPlacementEnvironment()
			holder := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "vf-holder", Namespace: testNamespace},
				Spec: corev1.PodSpec{
					NodeName: "gpu-node",
					Containers: []corev1.Container{{
						Name: launcherContainerName,
						Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
							corev1.ResourceName(defaultVMRoCEResource): resource.MustParse("1"),
						}},
					}},
				},
			}
			r, _, _ := newLifecycleReconciler(env,
				combinedPlacementNode("gpu-node", 1, 1),
				combinedPlacementNode("roce-node", 0, 1),
				holder)

			problem, err := r.vmGPUAndRoCECommonNodeCheck(ctx, env, r.Config, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(problem).To(ContainSubstring("same node"))
		})

		It("counts a VF held by an init container on the common node", func() {
			env := combinedPlacementEnvironment()
			holder := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "init-vf-holder", Namespace: testNamespace},
				Spec: corev1.PodSpec{
					NodeName: "both",
					InitContainers: []corev1.Container{{
						Name: "prepare-vf",
						Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
							corev1.ResourceName(defaultVMRoCEResource): resource.MustParse("1"),
						}},
					}},
				},
			}
			r, _, _ := newLifecycleReconciler(env, combinedPlacementNode("both", 1, 1), holder)

			problem, err := r.vmGPUAndRoCECommonNodeCheck(ctx, env, r.Config, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(problem).To(ContainSubstring("same node"))
		})

		It("reports RdmaUnavailable and renders nothing when no node can host both", func() {
			env := combinedPlacementEnvironment()
			claim := roceTestClaim(env)
			setUnderlayClaimReady(claim, metav1.ConditionTrue, ipamv1alpha1.ReasonBound, "address bound")
			platform := underlayPlatform()
			platform[1] = gpuTestKubeVirt(gpuTestEntry("10de:2330", true, "nvidia.com/gpu"))
			objs := append(platform, env, roceTestPool(), roceTestNAD(), claim,
				combinedPlacementNode("gpu-only", 1, 0),
				combinedPlacementNode("roce-only", 0, 1))
			r, c := roceFullReconciler(objs...)
			desired := env.DeepCopy()

			_, err := r.reconcile(ctx, env, desired)
			Expect(err).NotTo(HaveOccurred())

			verdict := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionPlatformReady)
			Expect(verdict).NotTo(BeNil())
			Expect(verdict.Status).To(Equal(metav1.ConditionFalse))
			Expect(verdict.Reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(verdict.Message).To(ContainSubstring("same node"))
			Expect(desired.Status.Phase).NotTo(BeNil())
			Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhasePending))
			stored := newVirtualMachineObject()
			Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(env), stored))).To(BeTrue())
		})
	})

	Describe("attachment", func() {
		It("builds no attachment unless the spec asks for RoCE", func() {
			env := vmTestEnvironment()
			Expect(vmRoCERequestAttachment(env, VMEnvironmentControllerConfig{})).To(BeNil())
			ib := vmTestEnvironment()
			ib.Spec.Network = &aiv1alpha1.VMNetworkSpec{
				RDMAEnabled: true, RDMAType: aiv1alpha1.RDMATypeInfiniBand,
			}
			Expect(vmRoCERequestAttachment(ib, VMEnvironmentControllerConfig{})).To(BeNil())
		})

		It("carries the default NAD, resource, prefix and MTU", func() {
			attachment := vmRoCERequestAttachment(roceEnvironment(), VMEnvironmentControllerConfig{})
			Expect(attachment).NotTo(BeNil())
			Expect(attachment.NAD).To(Equal(defaultVMRoCENetwork))
			Expect(attachment.Resource).To(Equal(defaultVMRoCEResource))
			Expect(attachment.Address).To(BeEmpty())
			Expect(attachment.PrefixLength).To(Equal(vmRoCEDefaultPrefixLength))
			Expect(attachment.MTU).To(Equal(vmRoCEMTU))
		})

		It("merges the ready state's address, prefix and MTU onto the request", func() {
			state := vmRoCEState{requested: true, ready: true, address: vmTestRoCEAddress, prefixLength: 25, mtu: 9000}
			attachment := vmRoCEAttachmentFor(roceEnvironment(), VMEnvironmentControllerConfig{}, state)
			Expect(attachment.Address).To(Equal(vmTestRoCEAddress))
			Expect(attachment.PrefixLength).To(Equal(25))
			Expect(attachment.MTU).To(Equal(9000))
		})
	})

	Describe("configuration", func() {
		It("validates the resource name and the namespace-qualified NAD", func() {
			cfg := VMEnvironmentControllerConfig{
				RoCEResource: defaultVMRoCEResource,
				RoCENetwork:  defaultVMRoCENetwork,
			}.defaulted()
			Expect(validateVMRoCEConfig(cfg)).To(Succeed())

			bad := cfg
			bad.RoCEResource = "not a resource"
			Expect(validateVMRoCEConfig(bad)).To(MatchError(ContainSubstring("--vm-roce-resource")))

			bad = cfg
			bad.RoCENetwork = "no-namespace"
			Expect(validateVMRoCEConfig(bad)).To(MatchError(ContainSubstring("--vm-roce-nad")))

			bad = cfg
			bad.RoCENetwork = "ns/BAD_NAME"
			Expect(validateVMRoCEConfig(bad)).To(MatchError(ContainSubstring("--vm-roce-nad")))
		})
	})

	Describe("platform verdict", func() {
		platformReady := vmPlatformState{ready: true, reason: reasonReady, message: "platform ready"}
		platformFailed := vmPlatformState{ready: false, reason: "PlatformNotReady", message: "no KubeVirt"}

		It("keeps the platform verdict when RoCE is not requested", func() {
			ready, reason, message := vmNetworkVerdict(platformFailed, vmUnderlayState{}, vmRoCEState{}, vmGPUState{})
			Expect(ready).To(BeFalse())
			Expect(reason).To(Equal("PlatformNotReady"))
			Expect(message).To(Equal("no KubeVirt"))
		})

		It("uses the RoCE verdict when RoCE is the only attachment", func() {
			roce := vmRoCEState{requested: true, ready: false, reason: vmReasonRoCEUnavailable, message: vmTestRoCEMissingMessage}
			ready, reason, message := vmNetworkVerdict(platformReady, vmUnderlayState{}, roce, vmGPUState{})
			Expect(ready).To(BeFalse())
			Expect(reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(message).To(Equal(vmTestRoCEMissingMessage))
		})

		It("keeps a failed underlay as the verdict when both are requested", func() {
			underlay := vmUnderlayState{requested: true, ready: false, reason: vmReasonUnderlayUnavailable, message: "no underlay pool"}
			roce := vmRoCEState{requested: true, ready: false, reason: vmReasonRoCEUnavailable, message: vmTestRoCEMissingMessage}
			ready, reason, message := vmNetworkVerdict(platformReady, underlay, roce, vmGPUState{})
			Expect(ready).To(BeFalse())
			Expect(reason).To(Equal(vmReasonUnderlayUnavailable))
			Expect(message).To(Equal("no underlay pool"))
		})

		It("reports a RoCE failure when the underlay is ready", func() {
			underlay := vmUnderlayState{requested: true, ready: true, reason: reasonReady, message: "underlay ready"}
			roce := vmRoCEState{requested: true, ready: false, reason: vmReasonRoCEUnavailable, message: vmTestRoCEMissingMessage}
			ready, reason, message := vmNetworkVerdict(platformReady, underlay, roce, vmGPUState{})
			Expect(ready).To(BeFalse())
			Expect(reason).To(Equal(vmReasonRoCEUnavailable))
			Expect(message).To(Equal(vmTestRoCEMissingMessage))
		})
	})
})
