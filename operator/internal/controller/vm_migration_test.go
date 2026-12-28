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
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ipamv1alpha1 "github.com/suanova/cubestack/api/ipam/v1alpha1"
	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	vmMigrationTestRequest  = "2026-12-28T10:00:00Z"
	vmMigrationTestRequest2 = "2026-12-28T10:05:00Z"
	vmMigrationNodeA        = "node-a"
	vmMigrationNodeB        = "node-b"
	vmMigrationNodeC        = "node-c"
	vmMigrationCPUModel     = "SierraForest"
	vmMigrationOtherModel   = "SapphireRapids"
	vmMigrationUnderlayIP   = "10.66.3.211"
	vmMigrationOutsideIP    = "10.66.4.20"
	vmMigrationSubnet       = "10.66.3.0/24"
	vmMigrationPoolKey      = "pool"
	vmMigrationZoneKey      = "zone"
	vmMigrationNone         = "None"
	vmMigrationLauncherName = "launcher"
	vmMigrationMessageField = "message"
	vmMigrationNodeNameKey  = "nodeName"
)

func registerVMMigrationKind() {
	if !testScheme.Recognizes(virtualMachineInstanceMigrationGVK) {
		testScheme.AddKnownTypeWithName(virtualMachineInstanceMigrationGVK, &unstructured.Unstructured{})
	}
}

// newMigrationReconciler wires a reconciler over an in-memory client and counts
// creation attempts of migration objects, so the dedupe assertions can tell a
// repeated pass does not even try to create a second object.
func newMigrationReconciler(objs ...client.Object) (*VMEnvironmentReconciler, client.Client, chan string, *atomic.Int32) {
	var creates atomic.Int32
	c := fake.NewClientBuilder().WithScheme(testScheme).
		WithStatusSubresource(&aiv1alpha1.VMEnvironment{}, &ipamv1alpha1.IPClaim{}).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetObjectKind().GroupVersionKind() == virtualMachineInstanceMigrationGVK {
					creates.Add(1)
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).Build()
	recorder := events.NewFakeRecorder(50)
	r := &VMEnvironmentReconciler{
		Client:    c,
		APIReader: c,
		Scheme:    testScheme,
		Recorder:  recorder,
		Config: VMEnvironmentControllerConfig{
			DiskStorageClass: testVMDiskStorageClass,
			StopGrace:        time.Second,
		},
	}
	return r, c, recorder.Events, &creates
}

func migrationTestNode(name, ip string, labels map[string]string, cpu, memory string) *corev1.Node {
	allocatable := corev1.ResourceList{}
	if cpu != "" {
		allocatable[corev1.ResourceCPU] = resource.MustParse(cpu)
	}
	if memory != "" {
		allocatable[corev1.ResourceMemory] = resource.MustParse(memory)
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Status: corev1.NodeStatus{
			Allocatable: allocatable,
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	if ip != "" {
		node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}
	}
	return node
}

func migrationTestVMI(env *aiv1alpha1.VMEnvironment, node string) *unstructured.Unstructured {
	vmi := virtualMachineInstanceFor(env)
	vmi.SetUID("vmi-uid")
	vmi.Object[statusField] = map[string]any{phaseField: vmiPhaseRunning, vmMigrationNodeNameKey: node}
	return vmi
}

func migrationTestVM(env *aiv1alpha1.VMEnvironment) *unstructured.Unstructured {
	vm := newVirtualMachineForGuestWithMigration(env, true, nil, nil, nil, nil, true)
	ExpectWithOffset(1, ctrl.SetControllerReference(env, vm, testScheme)).To(Succeed())
	return vm
}

func migrationStateFor(vm, vmi *unstructured.Unstructured,
	nodes []corev1.Node, liveMigratable bool, reason, message string,
) vmRuntimeState {
	return vmRuntimeState{
		vm:                    vm,
		vmi:                   vmi,
		nodes:                 nodes,
		storagePhase:          diskPhaseReady,
		liveMigratable:        liveMigratable,
		liveMigratableReason:  reason,
		liveMigratableMessage: message,
		bootTimeout:           time.Hour,
		now:                   time.Now(),
	}
}

func migrationTestEnv() *aiv1alpha1.VMEnvironment {
	env := vmTestEnvironment()
	env.Annotations = map[string]string{vmMigrateRequestedAnnotation: vmMigrationTestRequest}
	env.Status.Phase = &aiv1alpha1.VMPhase{Name: aiv1alpha1.VMPhaseRunning, Reason: reasonRunning, Message: "The guest is running"}
	env.Status.IP = vmMigrationUnderlayIP
	return env
}

func cpuLabels(model string, features ...string) map[string]string {
	labels := map[string]string{
		vmCPUHostModelLabelPrefix + model:       autoStoppedValue,
		vmCPUVendorLabelPrefix + "GenuineIntel": autoStoppedValue,
	}
	for _, feature := range features {
		labels[vmCPURequiredFeatureLabelPrefix+feature] = autoStoppedValue
	}
	return labels
}

var _ = Describe("VMEnvironment live migration preconditions", func() {
	BeforeEach(registerVMMigrationKind)

	Describe("the four LiveMigratable checks", func() {
		It("reports DiskNotShared for a system disk that is not ReadWriteMany Block", func() {
			migratable, reason, message := vmLiveMigratable(false, nil, false, true)
			Expect(migratable).To(BeFalse())
			Expect(reason).To(Equal(reasonDiskNotShared))
			Expect(message).To(ContainSubstring("system disk"))

			block := corev1.PersistentVolumeBlock
			filesystem := corev1.PersistentVolumeFilesystem
			Expect(vmSystemDiskShared(nil)).To(BeTrue(), "a claim not created yet takes the platform's RWX Block shape")
			Expect(vmSystemDiskShared(&corev1.PersistentVolumeClaim{Spec: corev1.PersistentVolumeClaimSpec{
				VolumeMode: &block, AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			}})).To(BeTrue())
			Expect(vmSystemDiskShared(&corev1.PersistentVolumeClaim{Spec: corev1.PersistentVolumeClaimSpec{
				VolumeMode: &block, AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			}})).To(BeFalse())
			Expect(vmSystemDiskShared(&corev1.PersistentVolumeClaim{Spec: corev1.PersistentVolumeClaimSpec{
				VolumeMode: &filesystem, AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			}})).To(BeFalse())
			Expect(vmSystemDiskShared(&corev1.PersistentVolumeClaim{Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			}})).To(BeFalse(), "an unset volume mode defaults to Filesystem")
		})

		It("reports SharedFilesystem for a virtiofs disk and DiskNotShared for an unshared data disk", func() {
			filesystem := corev1.PersistentVolumeFilesystem
			block := corev1.PersistentVolumeBlock

			migratable, reason, message := vmLiveMigratable(true, []vmDataDiskAttachment{
				{Name: "shared-data", VolumeMode: filesystem},
			}, false, true)
			Expect(migratable).To(BeFalse())
			Expect(reason).To(Equal(reasonSharedFilesystem))
			Expect(message).To(ContainSubstring("shared-data"))

			migratable, reason, message = vmLiveMigratable(true, []vmDataDiskAttachment{
				{Name: "block-data", VolumeMode: block, Exists: true, AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}},
			}, false, true)
			Expect(migratable).To(BeFalse())
			Expect(reason).To(Equal(reasonDiskNotShared))
			Expect(message).To(ContainSubstring("block-data"))

			migratable, _, _ = vmLiveMigratable(true, []vmDataDiskAttachment{
				{Name: "shared-block", VolumeMode: block, Exists: true, AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}},
			}, false, true)
			Expect(migratable).To(BeTrue())
		})

		It("reports CpuModelUnpinned when target nodes do not share the host-model CPU", func() {
			env := vmTestEnvironment()
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			nodes := []corev1.Node{
				*migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, cpuLabels(vmMigrationCPUModel, "sse4_2"), "16", "32Gi"),
				*migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, cpuLabels(vmMigrationOtherModel, "sse4_2"), "16", "32Gi"),
			}
			Expect(vmCPUMigrationCompatible(nodes, env, VMEnvironmentControllerConfig{}, vmi)).To(BeFalse())

			migratable, reason, message := vmLiveMigratable(true, nil, false, false)
			Expect(migratable).To(BeFalse())
			Expect(reason).To(Equal(reasonCPUModelUnpinned))
			Expect(message).To(ContainSubstring("CPU model"))
		})

		It("allows homogeneous host-model nodes and treats unlabelled nodes as unknown", func() {
			env := vmTestEnvironment()
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			same := []corev1.Node{
				*migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, cpuLabels(vmMigrationCPUModel, "sse4_2", "avx2"), "16", "32Gi"),
				*migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, cpuLabels(vmMigrationCPUModel, "avx2", "sse4_2"), "16", "32Gi"),
			}
			Expect(vmCPUMigrationCompatible(same, env, VMEnvironmentControllerConfig{}, vmi)).To(BeTrue())

			differentFeatures := []corev1.Node{
				same[0],
				*migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, cpuLabels(vmMigrationCPUModel, "sse4_2"), "16", "32Gi"),
			}
			Expect(vmCPUMigrationCompatible(differentFeatures, env, VMEnvironmentControllerConfig{}, vmi)).To(BeFalse())

			unlabelled := []corev1.Node{
				*migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, nil, "16", "32Gi"),
				*migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, nil, "16", "32Gi"),
			}
			Expect(vmCPUMigrationCompatible(unlabelled, env, VMEnvironmentControllerConfig{}, vmi)).To(BeTrue())

			// The nodeSelector limits the pool the verdict considers.
			env.Spec.NodeSelector = map[string]string{vmMigrationPoolKey: "a"}
			filtered := []corev1.Node{
				*migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, cpuLabels(vmMigrationCPUModel), "16", "32Gi"),
				*migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, cpuLabels(vmMigrationOtherModel), "16", "32Gi"),
			}
			filtered[0].Labels[vmMigrationPoolKey] = "a"
			filtered[1].Labels[vmMigrationPoolKey] = "b"
			Expect(vmCPUMigrationCompatible(filtered, env, VMEnvironmentControllerConfig{}, vmi)).To(BeTrue())
		})

		It("compares targets against the source node even when the source no longer matches the selector", func() {
			env := vmTestEnvironment()
			env.Spec.NodeSelector = map[string]string{vmMigrationPoolKey: "a"}
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			source := migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, cpuLabels(vmMigrationCPUModel), "16", "32Gi")
			mismatched := migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, cpuLabels(vmMigrationOtherModel), "16", "32Gi")
			mismatched.Labels[vmMigrationPoolKey] = "a"
			Expect(vmCPUMigrationCompatible([]corev1.Node{*source, *mismatched}, env,
				VMEnvironmentControllerConfig{}, vmi)).To(BeFalse())

			matching := migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, cpuLabels(vmMigrationCPUModel), "16", "32Gi")
			matching.Labels[vmMigrationPoolKey] = "a"
			Expect(vmCPUMigrationCompatible([]corev1.Node{*source, *matching}, env,
				VMEnvironmentControllerConfig{}, vmi)).To(BeTrue())
		})

		It("renders evictionStrategy LiveMigrate only when all four checks pass and None otherwise", func() {
			env := vmTestEnvironment()
			for _, tc := range []struct {
				name           string
				systemShared   bool
				passthrough    bool
				cpuCompatible  bool
				strategy       string
				expectedReason string
			}{
				{"all met", true, false, true, "LiveMigrate", "LiveMigratable"},
				{"system disk", false, false, true, vmMigrationNone, reasonDiskNotShared},
				{"passthrough", true, true, true, vmMigrationNone, reasonPassthroughDevices},
				{"CPU model", true, false, false, vmMigrationNone, reasonCPUModelUnpinned},
			} {
				migratable, reason, _ := vmLiveMigratable(tc.systemShared, nil, tc.passthrough, tc.cpuCompatible)
				Expect(reason).To(Equal(tc.expectedReason), tc.name)
				vm := newVirtualMachineForGuestWithMigration(env, true, nil, nil, nil, nil, migratable)
				strategy, _, err := unstructured.NestedString(vm.Object, specField, "template", specField, "evictionStrategy")
				Expect(err).NotTo(HaveOccurred(), tc.name)
				Expect(strategy).To(Equal(tc.strategy), tc.name)
			}
		})

		It("reports that a restart is required when a running guest keeps an old eviction strategy", func() {
			env := vmTestEnvironment()
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			Expect(unstructured.SetNestedField(vmi.Object, vmEvictionStrategyLiveMigrate,
				specField, "evictionStrategy")).To(Succeed())
			message := vmEvictionStrategyNote(vmi, false, "The guest cannot be live-migrated")
			Expect(message).To(ContainSubstring("The guest cannot be live-migrated"))
			Expect(message).To(ContainSubstring("restart is required"))
			Expect(message).To(ContainSubstring(vmEvictionStrategyLiveMigrate))
			Expect(message).To(ContainSubstring(vmEvictionStrategyNone))

			Expect(vmEvictionStrategyNote(vmi, true, "The guest can be live-migrated")).To(Equal("The guest can be live-migrated"))
			unlabelled := migrationTestVMI(env, vmMigrationNodeA)
			Expect(vmEvictionStrategyNote(unlabelled, false, "base")).To(Equal("base"))
			Expect(vmEvictionStrategyNote(nil, false, "base")).To(Equal("base"))
		})
	})

	Describe("request-time checks", func() {
		It("refuses NoCompatibleNode and keeps LiveMigratable True when no target matches", func() {
			env := migrationTestEnv()
			env.Spec.NodeSelector = map[string]string{vmMigrationZoneKey: "a"}
			vm := migrationTestVM(env)
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			nodeA := migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, map[string]string{vmMigrationZoneKey: "a"}, "16", "32Gi")
			nodeB := migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, map[string]string{vmMigrationZoneKey: "b"}, "16", "32Gi")
			r, c, _, creates := newMigrationReconciler(vm)

			desired := env.DeepCopy()
			_, err := r.observeAndPublish(ctx, desired, env,
				migrationStateFor(vm, vmi, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(desired.Status.Migration).NotTo(BeNil())
			Expect(desired.Status.Migration.State).To(Equal(vmMigrationStateRejected))
			Expect(desired.Status.Migration.Reason).To(Equal(reasonNoCompatibleNode))
			Expect(desired.Status.Migration.Message).To(ContainSubstring("node selector"))
			Expect(creates.Load()).To(Equal(int32(0)))
			migratable := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionLiveMigratable)
			Expect(migratable).NotTo(BeNil())
			Expect(migratable.Status).To(Equal(metav1.ConditionTrue))

			mig := newVMIMigrationObject()
			Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{
				Namespace: env.Namespace, Name: vmMigrationObjectName(env, vmMigrationTestRequest),
			}, mig))).To(BeTrue())
		})

		It("refuses NoCompatibleNode when the only matching node lacks free CPU or memory", func() {
			env := migrationTestEnv()
			vm := migrationTestVM(env)
			nodeA := migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, nil, "16", "32Gi")
			nodeB := migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, nil, "2", "4Gi")
			r, _, _, _ := newMigrationReconciler(vm)

			reason, message, err := r.vmMigrationTargetRefusal(ctx, env, []corev1.Node{*nodeA, *nodeB}, vmMigrationNodeA)
			Expect(err).NotTo(HaveOccurred())
			Expect(reason).To(Equal(reasonNoCompatibleNode))
			Expect(message).To(ContainSubstring("enough free CPU and memory"))

			// Occupied capacity counts against the target: a node large enough on
			// paper, with pods requesting nearly all of it, cannot host the guest.
			nodeB = migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, nil, "16", "32Gi")
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "resident", Namespace: env.Namespace},
				Spec: corev1.PodSpec{
					NodeName: vmMigrationNodeB,
					Containers: []corev1.Container{{Name: runtimeWorkerRole, Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("14"),
							corev1.ResourceMemory: resource.MustParse("30Gi"),
						},
					}}},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			r, _, _, _ = newMigrationReconciler(vm, pod)
			reason, _, err = r.vmMigrationTargetRefusal(ctx, env, []corev1.Node{*nodeA, *nodeB}, vmMigrationNodeA)
			Expect(err).NotTo(HaveOccurred())
			Expect(reason).To(Equal(reasonNoCompatibleNode))

			// The guest's own launcher pod does not block its target.
			sourcePod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: vmMigrationLauncherName, Namespace: env.Namespace,
					Labels: map[string]string{virtLauncherLabel: virtLauncherLabelValue},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: virtualMachineInstanceGVK.GroupVersion().String(),
						Kind:       virtualMachineInstanceGVK.Kind,
						Name:       env.Name,
						UID:        "vmi-uid",
						Controller: ptr(true),
					}},
				},
				Spec: corev1.PodSpec{
					NodeName: vmMigrationNodeB,
					Containers: []corev1.Container{{Name: runtimeWorkerRole, Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("16"),
							corev1.ResourceMemory: resource.MustParse("32Gi"),
						},
					}}},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			r, _, _, _ = newMigrationReconciler(vm, sourcePod)
			reason, _, err = r.vmMigrationTargetRefusal(ctx, env, []corev1.Node{*nodeA, *nodeB}, vmMigrationNodeA)
			Expect(err).NotTo(HaveOccurred())
			Expect(reason).To(BeEmpty())
		})

		It("refuses SubnetMismatch for an underlay target outside the pool subnet and keeps LiveMigratable True", func() {
			env := migrationTestEnv()
			env.Spec.Network = &aiv1alpha1.VMNetworkSpec{Underlay: &aiv1alpha1.VMUnderlaySpec{Pool: vmTestUnderlayPool}}
			pool := underlayTestPool()
			pool.Spec.NADTemplate.Subnet = vmMigrationSubnet
			vm := migrationTestVM(env)
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			nodeA := migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, nil, "16", "32Gi")
			nodeB := migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, nil, "16", "32Gi")
			r, c, _, creates := newMigrationReconciler(vm, pool)

			desired := env.DeepCopy()
			_, err := r.observeAndPublish(ctx, desired, env,
				migrationStateFor(vm, vmi, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(desired.Status.Migration).NotTo(BeNil())
			Expect(desired.Status.Migration.State).To(Equal(vmMigrationStateRejected))
			Expect(desired.Status.Migration.Reason).To(Equal(reasonSubnetMismatch))
			Expect(desired.Status.Migration.Message).To(ContainSubstring(vmMigrationNodeB))
			Expect(creates.Load()).To(Equal(int32(0)))
			migratable := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionLiveMigratable)
			Expect(migratable).NotTo(BeNil())
			Expect(migratable.Status).To(Equal(metav1.ConditionTrue))

			mig := newVMIMigrationObject()
			Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{
				Namespace: env.Namespace, Name: vmMigrationObjectName(env, vmMigrationTestRequest),
			}, mig))).To(BeTrue())
		})

		It("accepts an underlay target on the same subnet", func() {
			env := migrationTestEnv()
			env.Spec.Network = &aiv1alpha1.VMNetworkSpec{Underlay: &aiv1alpha1.VMUnderlaySpec{Pool: vmTestUnderlayPool}}
			pool := underlayTestPool()
			pool.Spec.NADTemplate.Subnet = vmMigrationSubnet
			vm := migrationTestVM(env)
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			nodeA := migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, nil, "16", "32Gi")
			nodeB := migrationTestNode(vmMigrationNodeB, "10.66.3.212", nil, "16", "32Gi")
			r, c, _, creates := newMigrationReconciler(vm, pool)

			desired := env.DeepCopy()
			_, err := r.observeAndPublish(ctx, desired, env,
				migrationStateFor(vm, vmi, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(desired.Status.Migration).NotTo(BeNil())
			Expect(desired.Status.Migration.State).To(Equal(vmMigrationStatePending))
			Expect(creates.Load()).To(Equal(int32(1)))
			mig := newVMIMigrationObject()
			Expect(c.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: vmMigrationObjectName(env, vmMigrationTestRequest)}, mig)).To(Succeed())
			Expect(vmOwnedBy(mig, env)).To(BeTrue())
		})
	})

	Describe("annotation and processing", func() {
		It("creates one migration object and marks the request processed", func() {
			env := migrationTestEnv()
			vm := migrationTestVM(env)
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			nodeA := migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, nil, "16", "32Gi")
			nodeB := migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, nil, "16", "32Gi")
			r, c, _, creates := newMigrationReconciler(vm)

			desired := env.DeepCopy()
			_, err := r.observeAndPublish(ctx, desired, env,
				migrationStateFor(vm, vmi, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(creates.Load()).To(Equal(int32(1)))
			Expect(desired.Status.Migration).NotTo(BeNil())
			Expect(desired.Status.Migration.State).To(Equal(vmMigrationStatePending))
			Expect(desired.Status.Migration.SourceNode).To(Equal(vmMigrationNodeA))
			Expect(desired.Status.Node).To(Equal(vmMigrationNodeA))

			mig := newVMIMigrationObject()
			Expect(c.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: vmMigrationObjectName(env, vmMigrationTestRequest)}, mig)).To(Succeed())
			Expect(vmOwnedBy(mig, env)).To(BeTrue())
			Expect(mig.GetLabels()).To(HaveKeyWithValue(vmEnvironmentLabelKey, env.Name))
			vmiName, _, err := unstructured.NestedString(mig.Object, specField, vmMigrationVMINameField)
			Expect(err).NotTo(HaveOccurred())
			Expect(vmiName).To(Equal(env.Name))

			storedVM := newVirtualMachineObject()
			Expect(c.Get(ctx, client.ObjectKeyFromObject(vm), storedVM)).To(Succeed())
			Expect(storedVM.GetAnnotations()[vmMigrateProcessedAnnotation]).To(Equal(vmMigrationTestRequest))

			// The same annotation on the next pass is a no-op.
			env2 := env.DeepCopy()
			env2.Status = *desired.Status.DeepCopy()
			desired2 := env2.DeepCopy()
			_, err = r.observeAndPublish(ctx, desired2, env2,
				migrationStateFor(storedVM, vmi, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(creates.Load()).To(Equal(int32(1)), "a repeated pass must not create a second migration")
			Expect(desired2.Status.Migration.State).To(Equal(vmMigrationStatePending))
			Expect(desired2.Status.Migration.LastTransitionTime).To(Equal(desired.Status.Migration.LastTransitionTime))
		})

		It("does not recreate a rejected request on a repeated pass", func() {
			env := migrationTestEnv()
			vm := migrationTestVM(env)
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			r, c, emitted, creates := newMigrationReconciler(vm)

			state := migrationStateFor(vm, vmi, nil, false, reasonPassthroughDevices,
				"The guest has a passthrough device (GPU or RoCE VF), which cannot be live-migrated")
			desired := env.DeepCopy()
			_, err := r.observeAndPublish(ctx, desired, env, state, vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(creates.Load()).To(Equal(int32(0)))
			Expect(desired.Status.Migration).NotTo(BeNil())
			Expect(desired.Status.Migration.State).To(Equal(vmMigrationStateRejected))
			Expect(desired.Status.Migration.Reason).To(Equal(reasonPassthroughDevices))
			Expect(desired.Status.Phase).NotTo(BeNil())
			Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseRunning))
			migratable := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionLiveMigratable)
			Expect(migratable).NotTo(BeNil())
			Expect(migratable.Status).To(Equal(metav1.ConditionFalse))
			Expect(migratable.Reason).To(Equal(reasonPassthroughDevices))

			r.emitVMTransition(env, desired, false)
			Eventually(emitted).Should(Receive(And(
				ContainSubstring(corev1.EventTypeWarning), ContainSubstring(reasonMigrationRejected))))

			storedVM := newVirtualMachineObject()
			Expect(c.Get(ctx, client.ObjectKeyFromObject(vm), storedVM)).To(Succeed())
			Expect(storedVM.GetAnnotations()[vmMigrateProcessedAnnotation]).To(Equal(vmMigrationTestRequest))

			env2 := env.DeepCopy()
			env2.Status = *desired.Status.DeepCopy()
			desired2 := env2.DeepCopy()
			_, err = r.observeAndPublish(ctx, desired2, env2,
				migrationStateFor(storedVM, vmi, nil, false, reasonPassthroughDevices,
					"The guest has a passthrough device (GPU or RoCE VF), which cannot be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(creates.Load()).To(Equal(int32(0)))
			Expect(desired2.Status.Migration).To(Equal(desired.Status.Migration))
		})

		It("records migration progress, updates status.node on success, and emits Migrated", func() {
			env := migrationTestEnv()
			vm := migrationTestVM(env)
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			nodeA := migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, nil, "16", "32Gi")
			nodeB := migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, nil, "16", "32Gi")
			r, c, emitted, creates := newMigrationReconciler(vm)

			desired := env.DeepCopy()
			_, err := r.observeAndPublish(ctx, desired, env,
				migrationStateFor(vm, vmi, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(creates.Load()).To(Equal(int32(1)))

			mig := newVMIMigrationObject()
			Expect(c.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: vmMigrationObjectName(env, vmMigrationTestRequest)}, mig)).To(Succeed())
			mig.Object[statusField] = map[string]any{
				phaseField: vmMigrationRunningPhase,
				vmMigrationStateField: map[string]any{
					vmMigrationSourceNodeField: vmMigrationNodeA,
					vmMigrationTargetNodeField: vmMigrationNodeB,
				},
			}
			Expect(c.Update(ctx, mig)).To(Succeed())

			storedVM := newVirtualMachineObject()
			Expect(c.Get(ctx, client.ObjectKeyFromObject(vm), storedVM)).To(Succeed())
			envStatus := env.DeepCopy()
			envStatus.Status = *desired.Status.DeepCopy()
			running := envStatus.DeepCopy()
			_, err = r.observeAndPublish(ctx, running, envStatus,
				migrationStateFor(storedVM, vmi, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(running.Status.Migration.State).To(Equal(vmMigrationStateRunning))
			Expect(running.Status.Migration.TargetNode).To(Equal(vmMigrationNodeB))

			// KubeVirt finishes: the object reports Succeeded and the VMI is on
			// the target node with the same guest address.
			Expect(c.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: vmMigrationObjectName(env, vmMigrationTestRequest)}, mig)).To(Succeed())
			mig.Object[statusField] = map[string]any{
				phaseField: vmMigrationSucceededPhase,
				vmMigrationStateField: map[string]any{
					vmMigrationSourceNodeField: vmMigrationNodeA,
					vmMigrationTargetNodeField: vmMigrationNodeB,
					vmMigrationCompletedField:  true,
				},
			}
			Expect(c.Update(ctx, mig)).To(Succeed())
			movedVMI := migrationTestVMI(env, vmMigrationNodeB)
			before := running.DeepCopy()
			after := before.DeepCopy()
			_, err = r.observeAndPublish(ctx, after, before,
				migrationStateFor(storedVM, movedVMI, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(after.Status.Migration.State).To(Equal(vmMigrationStateSucceeded))
			Expect(after.Status.Migration.SourceNode).To(Equal(vmMigrationNodeA))
			Expect(after.Status.Migration.TargetNode).To(Equal(vmMigrationNodeB))
			Expect(after.Status.Node).To(Equal(vmMigrationNodeB), "status.node follows the guest to the target")
			Expect(after.Status.IP).To(Equal(vmMigrationUnderlayIP), "the guest address is unchanged")
			r.emitVMTransition(before, after, false)
			Eventually(emitted).Should(Receive(And(
				ContainSubstring(corev1.EventTypeNormal), ContainSubstring(reasonMigrated))))
		})

		It("records a failed migration and emits MigrationFailed", func() {
			env := migrationTestEnv()
			vm := migrationTestVM(env)
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			nodeA := migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, nil, "16", "32Gi")
			nodeB := migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, nil, "16", "32Gi")
			r, c, emitted, _ := newMigrationReconciler(vm)

			desired := env.DeepCopy()
			_, err := r.observeAndPublish(ctx, desired, env,
				migrationStateFor(vm, vmi, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			mig := newVMIMigrationObject()
			Expect(c.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: vmMigrationObjectName(env, vmMigrationTestRequest)}, mig)).To(Succeed())
			mig.Object[statusField] = map[string]any{
				phaseField: vmMigrationFailedPhase,
				vmMigrationStateField: map[string]any{
					vmMigrationSourceNodeField: vmMigrationNodeA,
					vmMigrationFailedField:     true,
				},
				conditionsField: []any{map[string]any{
					typeField: "Failed", "status": string(corev1.ConditionTrue), vmMigrationMessageField: "target node became unreachable",
				}},
			}
			Expect(c.Update(ctx, mig)).To(Succeed())
			storedVM := newVirtualMachineObject()
			Expect(c.Get(ctx, client.ObjectKeyFromObject(vm), storedVM)).To(Succeed())
			envStatus := env.DeepCopy()
			envStatus.Status = *desired.Status.DeepCopy()
			after := envStatus.DeepCopy()
			_, err = r.observeAndPublish(ctx, after, envStatus,
				migrationStateFor(storedVM, vmi, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(after.Status.Migration.State).To(Equal(vmMigrationStateFailed))
			Expect(after.Status.Migration.Reason).To(Equal(reasonMigrationFailed))
			Expect(after.Status.Migration.Message).To(ContainSubstring("target node became unreachable"))
			Expect(after.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseRunning))
			r.emitVMTransition(envStatus, after, false)
			Eventually(emitted).Should(Receive(And(
				ContainSubstring(corev1.EventTypeWarning), ContainSubstring(reasonMigrationFailed))))
		})

		It("refuses a request while the guest is not running", func() {
			env := migrationTestEnv()
			vm := migrationTestVM(env)
			r, _, _, creates := newMigrationReconciler(vm)
			desired := env.DeepCopy()
			_, err := r.observeAndPublish(ctx, desired, env,
				migrationStateFor(vm, nil, nil, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(creates.Load()).To(Equal(int32(0)))
			Expect(desired.Status.Migration).NotTo(BeNil())
			Expect(desired.Status.Migration.State).To(Equal(vmMigrationStateRejected))
			Expect(desired.Status.Migration.Reason).To(Equal(reasonMigrationNotRunning))
		})

		It("refuses an existing migration object it does not own or that targets another guest", func() {
			env := migrationTestEnv()
			vm := migrationTestVM(env)
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			nodeA := migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, nil, "16", "32Gi")
			nodeB := migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, nil, "16", "32Gi")

			foreign := newVMIMigrationObjectFor(env, vmMigrationTestRequest)
			r, c, _, creates := newMigrationReconciler(vm, foreign)
			desired := env.DeepCopy()
			_, err := r.observeAndPublish(ctx, desired, env,
				migrationStateFor(vm, vmi, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).To(HaveOccurred())
			var conflict vmNameConflict
			Expect(nameConflictOf(err, &conflict)).To(BeTrue())
			Expect(desired.Status.Migration).To(BeNil())
			Expect(creates.Load()).To(Equal(int32(0)))
			storedVM := newVirtualMachineObject()
			Expect(c.Get(ctx, client.ObjectKeyFromObject(vm), storedVM)).To(Succeed())
			Expect(storedVM.GetAnnotations()[vmMigrateProcessedAnnotation]).To(BeEmpty())

			mismatched := newVMIMigrationObjectFor(env, vmMigrationTestRequest)
			Expect(ctrl.SetControllerReference(env, mismatched, testScheme)).To(Succeed())
			Expect(unstructured.SetNestedField(mismatched.Object, "another-guest",
				specField, vmMigrationVMINameField)).To(Succeed())
			r, c, _, creates = newMigrationReconciler(vm, mismatched)
			desired = env.DeepCopy()
			_, err = r.observeAndPublish(ctx, desired, env,
				migrationStateFor(vm, vmi, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).To(HaveOccurred())
			Expect(nameConflictOf(err, &conflict)).To(BeTrue())
			Expect(desired.Status.Migration).To(BeNil())
			Expect(creates.Load()).To(Equal(int32(0)))
			storedVM = newVirtualMachineObject()
			Expect(c.Get(ctx, client.ObjectKeyFromObject(vm), storedVM)).To(Succeed())
			Expect(storedVM.GetAnnotations()[vmMigrateProcessedAnnotation]).To(BeEmpty())
		})

		It("does not let a stored result from another request stand in for a rejected one", func() {
			env := migrationTestEnv()
			env.Annotations[vmMigrateRequestedAnnotation] = vmMigrationTestRequest2
			env.Status.Migration = &aiv1alpha1.VMMigrationStatus{
				Request: vmMigrationTestRequest, State: vmMigrationStateSucceeded,
				SourceNode: vmMigrationNodeA, TargetNode: vmMigrationNodeB,
			}
			vm := migrationTestVM(env)
			annotations := vm.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			annotations[vmMigrateProcessedAnnotation] = vmMigrationTestRequest2
			vm.SetAnnotations(annotations)
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			r, _, _, creates := newMigrationReconciler(vm)

			desired := env.DeepCopy()
			_, err := r.observeAndPublish(ctx, desired, env,
				migrationStateFor(vm, vmi, nil, false, reasonPassthroughDevices,
					"The guest has a passthrough device (GPU or RoCE VF), which cannot be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(creates.Load()).To(Equal(int32(0)))
			Expect(desired.Status.Migration).NotTo(BeNil())
			Expect(desired.Status.Migration.Request).To(Equal(vmMigrationTestRequest2))
			Expect(desired.Status.Migration.State).To(Equal(vmMigrationStateRejected))
			Expect(desired.Status.Migration.Reason).To(Equal(reasonPassthroughDevices))
		})

		It("keeps a rejection recorded in status when the VM was not observed yet", func() {
			env := migrationTestEnv()
			vm := migrationTestVM(env)
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			nodeA := migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, nil, "16", "32Gi")
			nodeB := migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, nil, "16", "32Gi")
			r, c, _, creates := newMigrationReconciler(vm)

			desired := env.DeepCopy()
			_, err := r.observeAndPublish(ctx, desired, env,
				migrationStateFor(nil, nil, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(creates.Load()).To(Equal(int32(0)))
			Expect(desired.Status.Migration).NotTo(BeNil())
			Expect(desired.Status.Migration.State).To(Equal(vmMigrationStateRejected))
			Expect(desired.Status.Migration.Request).To(Equal(vmMigrationTestRequest))
			Expect(desired.Status.Migration.Reason).To(Equal(reasonMigrationNotRunning))

			storedVM := newVirtualMachineObject()
			Expect(c.Get(ctx, client.ObjectKeyFromObject(vm), storedVM)).To(Succeed())
			Expect(storedVM.GetAnnotations()[vmMigrateProcessedAnnotation]).To(BeEmpty())
			env2 := env.DeepCopy()
			env2.Status = *desired.Status.DeepCopy()
			desired2 := env2.DeepCopy()
			_, err = r.observeAndPublish(ctx, desired2, env2,
				migrationStateFor(storedVM, vmi, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(creates.Load()).To(Equal(int32(0)))
			Expect(desired2.Status.Migration.State).To(Equal(vmMigrationStateRejected))
		})

		It("does not replay the historical target over later node observations", func() {
			env := migrationTestEnv()
			vm := migrationTestVM(env)
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			nodeA := migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, nil, "16", "32Gi")
			nodeB := migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, nil, "16", "32Gi")
			nodeC := migrationTestNode(vmMigrationNodeC, "10.66.3.213", nil, "16", "32Gi")
			r, c, _, _ := newMigrationReconciler(vm)

			desired := env.DeepCopy()
			_, err := r.observeAndPublish(ctx, desired, env,
				migrationStateFor(vm, vmi, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())

			mig := newVMIMigrationObject()
			Expect(c.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: vmMigrationObjectName(env, vmMigrationTestRequest)}, mig)).To(Succeed())
			mig.Object[statusField] = map[string]any{
				phaseField: vmMigrationSucceededPhase,
				vmMigrationStateField: map[string]any{
					vmMigrationSourceNodeField: vmMigrationNodeA,
					vmMigrationTargetNodeField: vmMigrationNodeB,
					vmMigrationCompletedField:  true,
				},
			}
			Expect(c.Update(ctx, mig)).To(Succeed())
			storedVM := newVirtualMachineObject()
			Expect(c.Get(ctx, client.ObjectKeyFromObject(vm), storedVM)).To(Succeed())

			envStatus := env.DeepCopy()
			envStatus.Status = *desired.Status.DeepCopy()
			succeeded := envStatus.DeepCopy()
			_, err = r.observeAndPublish(ctx, succeeded, envStatus,
				migrationStateFor(storedVM, migrationTestVMI(env, vmMigrationNodeB), []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(succeeded.Status.Migration.State).To(Equal(vmMigrationStateSucceeded))
			Expect(succeeded.Status.Node).To(Equal(vmMigrationNodeB))

			envStopped := env.DeepCopy()
			envStopped.Status = *succeeded.Status.DeepCopy()
			stopped := envStopped.DeepCopy()
			_, err = r.observeAndPublish(ctx, stopped, envStopped,
				migrationStateFor(storedVM, nil, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(stopped.Status.Node).To(BeEmpty())

			envRestart := env.DeepCopy()
			envRestart.Status = *succeeded.Status.DeepCopy()
			restarted := envRestart.DeepCopy()
			_, err = r.observeAndPublish(ctx, restarted, envRestart,
				migrationStateFor(storedVM, migrationTestVMI(env, vmMigrationNodeC), []corev1.Node{*nodeA, *nodeB, *nodeC}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(restarted.Status.Node).To(Equal(vmMigrationNodeC))
		})

		It("does not restore the migration target when the guest stopped before completion was observed", func() {
			env := migrationTestEnv()
			vm := migrationTestVM(env)
			vmi := migrationTestVMI(env, vmMigrationNodeA)
			nodeA := migrationTestNode(vmMigrationNodeA, vmMigrationUnderlayIP, nil, "16", "32Gi")
			nodeB := migrationTestNode(vmMigrationNodeB, vmMigrationOutsideIP, nil, "16", "32Gi")
			r, c, _, _ := newMigrationReconciler(vm)

			desired := env.DeepCopy()
			_, err := r.observeAndPublish(ctx, desired, env,
				migrationStateFor(vm, vmi, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())

			mig := newVMIMigrationObject()
			Expect(c.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: vmMigrationObjectName(env, vmMigrationTestRequest)}, mig)).To(Succeed())
			mig.Object[statusField] = map[string]any{
				phaseField: vmMigrationSucceededPhase,
				vmMigrationStateField: map[string]any{
					vmMigrationSourceNodeField: vmMigrationNodeA,
					vmMigrationTargetNodeField: vmMigrationNodeB,
					vmMigrationCompletedField:  true,
				},
			}
			Expect(c.Update(ctx, mig)).To(Succeed())
			storedVM := newVirtualMachineObject()
			Expect(c.Get(ctx, client.ObjectKeyFromObject(vm), storedVM)).To(Succeed())

			envStopped := env.DeepCopy()
			envStopped.Status = *desired.Status.DeepCopy()
			stopped := envStopped.DeepCopy()
			_, err = r.observeAndPublish(ctx, stopped, envStopped,
				migrationStateFor(storedVM, nil, []corev1.Node{*nodeA, *nodeB}, true, "LiveMigratable", "The guest can be live-migrated"),
				vmRouteState{ready: true}, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(stopped.Status.Migration.State).To(Equal(vmMigrationStateSucceeded))
			Expect(stopped.Status.Migration.TargetNode).To(Equal(vmMigrationNodeB))
			Expect(stopped.Status.Node).To(BeEmpty())
		})
	})

	Describe("migration object and watch", func() {
		It("derives a deterministic, valid object name per request", func() {
			env := migrationTestEnv()
			first := newVMIMigrationObjectFor(env, vmMigrationTestRequest)
			again := newVMIMigrationObjectFor(env, vmMigrationTestRequest)
			second := newVMIMigrationObjectFor(env, vmMigrationTestRequest2)
			Expect(first.GetName()).To(Equal(again.GetName()))
			Expect(first.GetName()).NotTo(Equal(second.GetName()))
			Expect(first.GetName()).To(MatchRegexp(`^[a-z]([-a-z0-9]*[a-z0-9])?$`))
			Expect(len(first.GetName())).To(BeNumerically("<=", 63))
			Expect(first.GetAnnotations()[vmMigrateRequestedAnnotation]).To(Equal(vmMigrationTestRequest))
		})

		It("maps a migration object to its environment and reports the kind as served", func() {
			env := migrationTestEnv()
			mig := newVMIMigrationObjectFor(env, vmMigrationTestRequest)
			reqs := vmEnqueueForInstance(ctx, mig)
			Expect(reqs).To(HaveLen(1))
			Expect(reqs[0].Namespace).To(Equal(env.Namespace))
			Expect(reqs[0].Name).To(Equal(env.Name))

			mapper := meta.NewDefaultRESTMapper(nil)
			Expect(virtualMachineInstanceMigrationKindServed(mapper)).To(BeFalse())
			mapper.Add(virtualMachineInstanceMigrationGVK, meta.RESTScopeNamespace)
			Expect(virtualMachineInstanceMigrationKindServed(mapper)).To(BeTrue())
		})
	})
})
