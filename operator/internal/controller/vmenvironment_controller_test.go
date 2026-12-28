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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GehirnInc/crypt/sha512_crypt"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	ipamv1alpha1 "github.com/suanova/cubestack/api/ipam/v1alpha1"
	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	// vmTestEnvName names the environment the render and decision specs build.
	vmTestEnvName = "vm-env-test"

	// vmTestImageName is the catalogue entry every spec references.
	vmTestImageName = "ubuntu-22.04-server"

	// vmTestSecondDiskName is a second data disk in the disk-change specs.
	vmTestSecondDiskName = "more"

	// vmNotInCatalogue is an image reference the catalogue does not hold, so
	// the spec gate refuses it.
	vmNotInCatalogue = "not-in-the-catalogue"

	// The envtest loop's own names, distinct from the render specs' so a
	// partially converged object from one cannot satisfy the other.
	vmLoopEnvName   = "vm-loop"
	vmLoopImageName = "vm-loop-image"

	// vmTestDiskSize is the system disk both specs ask for.
	vmTestDiskSize = "40Gi"

	// testMemorySize is the guest memory the render specs ask for and the
	// DevEnvironment specs render, named once for goconst.
	testMemorySize = "8Gi"

	// testVMDiskStorageClass is the class the suite creates and the controller
	// is configured with. It is deliberately not the production default, so a
	// rendered disk proves the flag reached it.
	testVMDiskStorageClass = "test-vm-rbd"

	// testKubeVirtNamespace and testKubeVirtName locate the KubeVirt object the
	// platform preflight reads, which the suite creates with a status version.
	testKubeVirtNamespace = "kubevirt"
	testKubeVirtName      = "kubevirt"

	// testKubeVirtVersion is the version the suite's KubeVirt reports: the
	// floor itself, so a preflight that demanded more would fail the loop.
	testKubeVirtVersion = "v1.10.0"

	// testVMDNSServer and testVMNTPServer are the values the suite's controller
	// is configured with; the cloud-init specs read them back out.
	testVMDNSServer = "10.0.0.53"
	testVMNTPServer = "ntp.test"

	// testVMServiceCIDR and testVMPodCIDR are the cluster ranges the suite's
	// controller is configured with: the pod interface of an environment with an
	// underlay routes them, and every in-cluster client of the guest lives in one.
	testVMServiceCIDR = "10.1.0.0/18"
	testVMPodCIDR     = "10.1.64.0/18"

	// vmTestGatewayName is the Gateway the VM specs publish their SSH route on.
	// It is deliberately not the DevEnvironment specs' own test gateway: those
	// create theirs per spec and fail if one already exists, and Ginkgo runs the
	// two files in an order the suite does not pin.
	vmTestGatewayName = "vm-test-gw"

	// The unstructured field names the specs read back, named once because
	// goconst counts a package's test files together.
	runningField = "running"
	// vmiConditionAgentConnected is the VMI condition KubeVirt sets once the
	// guest agent reports in.
	vmiConditionAgentConnected = "AgentConnected"
	// dvPhaseSucceeded is CDI's terminal phase for a completed import.
	dvPhaseSucceeded = "Succeeded"
	// observedKubeVirtVersionField is the status field carrying the version the
	// platform preflight compares with its floor.
	observedKubeVirtVersionField = "observedKubeVirtVersion"
	// testLoopMemory is the guest memory the minimal-loop specs ask for.
	testLoopMemory = "2Gi"

	// testVMSSHKey is an authorized key the render specs install; its content
	// is irrelevant beyond appearing in the rendered user data.
	testVMSSHKey = "ssh-ed25519 AAAA test"
	// testVMPasswordSecretName is the user-supplied Secret the password specs
	// create and reference.
	testVMPasswordSecretName = "team-password"

	// creationLockMessage is the CRD's refusal text for a field fixed at
	// creation.
	creationLockMessage = "fixed at creation"
)

// testVMStopGrace bounds a stop in the suite. It is short enough that the
// forced-stop spec does not wait for the production default.
var testVMStopGrace = 2 * time.Second

// vmTestEnvironment builds the environment the render specs use.
func vmTestEnvironment() *aiv1alpha1.VMEnvironment {
	return &aiv1alpha1.VMEnvironment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vmTestEnvName,
			Namespace: testNamespace,
			UID:       types.UID("vm-test-uid"),
		},
		Spec: aiv1alpha1.VMEnvironmentSpec{
			Image:   vmTestImageName,
			Running: true,
			Resources: aiv1alpha1.ResourcesSpec{
				CPU:    "4",
				Memory: testMemorySize,
			},
			SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize)},
		},
	}
}

// testKubeVirtInstallation is the KubeVirt CR an in-memory pass reads the
// platform's version from, which is what makes the platform ready for it.
func testKubeVirtInstallation() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		apiVersionField: kubeVirtGVK.GroupVersion().String(),
		kindField:       kubeVirtGVK.Kind,
		metadataField: map[string]any{
			nameField: testKubeVirtName, namespaceField: testKubeVirtNamespace},
		statusField: map[string]any{observedKubeVirtVersionField: testKubeVirtVersion},
	}}
}

// recoveredRecordDiskChange drives the timeline in which a VirtualMachine is
// deleted while an instance it started survives and the spec's disks are edited
// in the same window, over three passes on its own reconciler, and asserts each
// stage: the recreated record holds the disks the instance carries rather than
// the spec's, the pass after the instance's stop refuses the change with the
// record left stopped, and the stop the user asks for releases it and renders
// the spec (::vmUnrecordedDiskChange). The disks the instance carries are the
// caller's to choose, and an instance that runs none is one of the cases.
func recoveredRecordDiskChange(env *aiv1alpha1.VMEnvironment, ran []vmDataDiskAttachment) {
	readyImage := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
	meta.SetStatusCondition(&readyImage.Status.Conditions, metav1.Condition{
		Type: aiv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonReady,
	})
	vmi := instanceCarryingDisks(env, ran)

	// Only the platform the pass needs: the record and the disks' claims are what
	// the pass creates (::reconcileDataDisks). No claim is pre-created, so the one
	// the spec asks for is resolved by the pass itself.
	kubeVirt := testKubeVirtInstallation()
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(virtualMachineGVK, meta.RESTScopeNamespace)
	mapper.Add(dataVolumeGVK, meta.RESTScopeNamespace)
	r, c, _ := newLifecycleReconciler(readyImage, kubeVirt, vmi,
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: testVMDiskStorageClass}})
	r.RESTMapper = mapper
	r.Config.KubeVirtNamespace = testKubeVirtNamespace
	r.Config.KubeVirtName = testKubeVirtName

	// Pass one: the record is recreated — stopped, and holding the disks the
	// instance runs rather than the ones the spec asks for.
	desired := env.DeepCopy()
	_, err := r.reconcile(ctx, env, desired)
	Expect(err).NotTo(HaveOccurred())

	stored := newVirtualMachineObject()
	Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
	Expect(stored.GetAnnotations()).To(HaveKeyWithValue(
		vmInstanceDataDiskSignatureAnnotation, vmInstanceDataDiskSignature(vmi)),
		"the recreated record holds the instance's disks — none is a set like any other, and its presence is what makes it a record")
	Expect(stored.GetAnnotations()).NotTo(HaveKey(vmDataDiskSignatureAnnotation),
		"and the render's own record of the spec's disks is dropped with it")
	Expect(vmStoredRunning(stored)).To(BeFalse(),
		"the record is written stopped, so the change waits for the user's stop")
	Expect(stored.GetAnnotations()[vmStopRequestedAnnotation]).NotTo(BeEmpty())

	// The instance goes down — the recreated record is stopped, so KubeVirt stops
	// the guest. Pass two is then the pass the report describes: nothing is
	// running, the record disagrees with the spec, and with the disks read back
	// from the render instead of the instance it would say the guest is on the
	// spec's set and start it onto the change.
	Expect(c.Delete(ctx, vmi)).To(Succeed())

	desired = env.DeepCopy()
	_, err = r.reconcile(ctx, env, desired)
	Expect(err).NotTo(HaveOccurred())
	accepted := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionAccepted)
	Expect(accepted).NotTo(BeNil())
	Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
	Expect(accepted.Reason).To(Equal(reasonStopRequiredForDiskChange))

	stored = newVirtualMachineObject()
	Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
	Expect(stored.GetAnnotations()).To(HaveKeyWithValue(vmDiskChangeRefusedAnnotation, vmDiskChangeRefusedValue))
	Expect(stored.GetAnnotations()).To(HaveKey(vmInstanceDataDiskSignatureAnnotation),
		"what the guest ran outlives the instance and keeps the change from landing")
	Expect(vmStoredRunning(stored)).To(BeFalse(),
		"a stopped guest is not restarted onto disks the user never stopped it for")

	// Pass three: the stop the user asks for is what the refusal waits for — the
	// record of the instance is released and the spec's disks are rendered.
	env.Spec.Running = false
	desired = env.DeepCopy()
	_, err = r.reconcile(ctx, env, desired)
	Expect(err).NotTo(HaveOccurred())

	stored = newVirtualMachineObject()
	Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
	Expect(stored.GetAnnotations()).NotTo(HaveKey(vmDiskChangeRefusedAnnotation))
	Expect(stored.GetAnnotations()).NotTo(HaveKey(vmInstanceDataDiskSignatureAnnotation),
		"the stop releases the disks the instance left behind")
	resolved, err := r.vmDataDiskAttachments(ctx, env)
	Expect(err).NotTo(HaveOccurred())
	Expect(stored.GetAnnotations()).To(HaveKeyWithValue(
		vmDataDiskSignatureAnnotation, vmDataDiskSignature(resolved)))
	Expect(vmStoredRunning(stored)).To(BeFalse())
}

// kubeVirtVMSchema is the schema KubeVirt v1.10.0 generates for its own
// VirtualMachine CRD. The release does not ship the CRD as a file — virt-operator
// builds it in code — so the schema is vendored from the release's generator,
// and it is what the API server applies on a cluster running that version.
func kubeVirtVMSchema() *apiextensions.JSONSchemaProps {
	payload, err := os.ReadFile(filepath.Join("..", "..", "testdata", "kubevirt-crds", "virtualmachine-v1.10.0-schema.yaml"))
	Expect(err).NotTo(HaveOccurred())
	var stored apiextensionsv1.CustomResourceValidation
	Expect(yaml.Unmarshal(payload, &stored)).To(Succeed())
	var validation apiextensions.CustomResourceValidation
	Expect(apiextensionsv1.Convert_v1_CustomResourceValidation_To_apiextensions_CustomResourceValidation(&stored, &validation, nil)).To(Succeed())
	return validation.OpenAPIV3Schema
}

var _ = Describe("VMEnvironment rendering", func() {
	env := vmTestEnvironment()

	It("defaults the system disk to the installer's ephemeral storage class", func() {
		cfg := VMEnvironmentControllerConfig{}.defaulted()
		Expect(cfg.DiskStorageClass).To(Equal("ceph-rbd-ephemeral"))

		dv := newSystemDiskDataVolume(env, "golden-ubuntu", cfg.DiskStorageClass)
		storageClass, _, err := unstructured.NestedString(dv.Object, "spec", "storage", "storageClassName")
		Expect(err).NotTo(HaveOccurred())
		Expect(storageClass).To(Equal("ceph-rbd-ephemeral"))
	})

	It("clones the system disk from the golden image in the platform namespace", func() {
		dv := newSystemDiskDataVolume(env, "golden-ubuntu", testVMDiskStorageClass)

		Expect(dv.GetName()).To(Equal(vmRootDiskName(env)))
		Expect(dv.GetNamespace()).To(Equal(testNamespace))
		Expect(dv.GetLabels()).To(HaveKeyWithValue(vmEnvironmentLabelKey, vmTestEnvName))

		source, _, _ := unstructured.NestedStringMap(dv.Object, "spec", "source", "pvc")
		Expect(source).To(Equal(map[string]string{nameField: "golden-ubuntu", namespaceField: systemNamespace}))

		storageClass, _, _ := unstructured.NestedString(dv.Object, "spec", "storage", "storageClassName")
		Expect(storageClass).To(Equal(testVMDiskStorageClass))
		volumeMode, _, _ := unstructured.NestedString(dv.Object, "spec", "storage", "volumeMode")
		Expect(volumeMode).To(Equal(string(corev1.PersistentVolumeBlock)))
		accessModes, _, _ := unstructured.NestedStringSlice(dv.Object, "spec", "storage", "accessModes")
		Expect(accessModes).To(Equal([]string{string(corev1.ReadWriteMany)}))
		size, _, _ := unstructured.NestedString(dv.Object, "spec", "storage", "resources", "requests", "storage")
		Expect(size).To(Equal(vmTestDiskSize))
	})

	It("renders a VM whose root volume is the cloned claim and whose only network is the pod network", func() {
		vm := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)

		Expect(vm.GetName()).To(Equal(vmTestEnvName))
		Expect(vm.GetLabels()).To(HaveKeyWithValue(vmEnvironmentLabelKey, vmTestEnvName))
		running, _, _ := unstructured.NestedBool(vm.Object, "spec", runningField)
		Expect(running).To(BeTrue())

		eviction, _, _ := unstructured.NestedString(vm.Object, "spec", "template", "spec", "evictionStrategy")
		Expect(eviction).To(Equal("LiveMigrate"))

		requests, _, _ := unstructured.NestedStringMap(vm.Object, "spec", "template", "spec", "domain", "resources", "requests")
		Expect(requests).To(Equal(map[string]string{"cpu": "4", "memory": testMemorySize}))

		volumes, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "volumes")
		Expect(volumes).To(HaveLen(2))
		root := volumes[0].(map[string]any)
		Expect(root).To(HaveKeyWithValue(nameField, "rootdisk"))
		claim, _, _ := unstructured.NestedStringMap(root, "persistentVolumeClaim")
		Expect(claim).To(Equal(map[string]string{"claimName": vmRootDiskName(env)}))

		cloudInit := volumes[1].(map[string]any)
		Expect(cloudInit).To(HaveKeyWithValue(nameField, "cloudinit"))
		userDataRef, _, _ := unstructured.NestedStringMap(cloudInit, "cloudInitNoCloud", "secretRef")
		networkDataRef, _, _ := unstructured.NestedStringMap(cloudInit, "cloudInitNoCloud", "networkDataSecretRef")
		Expect(userDataRef).To(Equal(map[string]string{nameField: vmCloudInitSecretName(env)}))
		Expect(networkDataRef).To(Equal(map[string]string{nameField: vmCloudInitSecretName(env)}))

		interfaces, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "domain", "devices", "interfaces")
		Expect(interfaces).To(HaveLen(1))
		Expect(interfaces[0]).To(HaveKeyWithValue(nameField, "default"))
		Expect(interfaces[0]).To(HaveKey("masquerade"))

		networks, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "networks")
		Expect(networks).To(HaveLen(1))
		Expect(networks[0]).To(HaveKeyWithValue(nameField, "default"))
		Expect(networks[0]).To(HaveKey("pod"))
	})

	It("records a spec hash that changes with the running state", func() {
		running := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)
		stopped := newVirtualMachineWithRoCE(env, false, nil, nil, nil, nil)
		runningHash, _, _ := unstructured.NestedString(running.Object, metadataField, "annotations", vmSpecHashAnnotation)
		stoppedHash, _, _ := unstructured.NestedString(stopped.Object, metadataField, "annotations", vmSpecHashAnnotation)
		Expect(runningHash).NotTo(BeEmpty())
		Expect(stoppedHash).NotTo(Equal(runningHash))
	})

	It("renders each authorized key as a YAML string", func() {
		secret := newCloudInitSecretWithRoCE(env, []string{
			"ssh-ed25519 AAAA team: laptop",
			"ssh-ed25519 BBBB",
		}, "", []string{testVMDNSServer}, []string{testVMNTPServer}, nil, nil, nil)
		userData := string(secret.Data[vmCloudInitUserDataKey])

		// A key's comment that reads as a mapping has to stay a string, or
		// cloud-init drops the entry.
		Expect(userData).To(ContainSubstring("      - 'ssh-ed25519 AAAA team: laptop'\n"))
		Expect(userData).To(ContainSubstring("      - ssh-ed25519 BBBB\n"))

		var parsed struct {
			Users []map[string]any `json:"users"`
		}
		Expect(yaml.Unmarshal([]byte(userData), &parsed)).To(Succeed())
		Expect(parsed.Users).To(HaveLen(1))
		Expect(parsed.Users[0]["ssh_authorized_keys"]).To(ConsistOf("ssh-ed25519 AAAA team: laptop", "ssh-ed25519 BBBB"))
	})

	It("puts the netplan configuration and DNS in networkdata, not in userdata", func() {
		secret := newCloudInitSecretWithRoCE(env, []string{testVMSSHKey}, "", []string{testVMDNSServer}, []string{testVMNTPServer}, nil, nil, nil)
		userData := string(secret.Data[vmCloudInitUserDataKey])
		networkData := string(secret.Data[vmCloudInitNetworkDataKey])

		Expect(userData).To(ContainSubstring("#cloud-config"))
		Expect(userData).To(ContainSubstring("name: " + vmGuestUser))
		Expect(userData).To(ContainSubstring(testVMSSHKey))
		Expect(userData).To(ContainSubstring("ssh_pwauth: false"))
		Expect(userData).To(ContainSubstring("disable_root: true"))
		Expect(userData).To(ContainSubstring(testVMNTPServer))
		// The network section belongs in networkdata: userdata's own is DHCP
		// without DNS, which is the state the design forbids.
		Expect(userData).NotTo(ContainSubstring(testVMDNSServer))

		Expect(networkData).To(ContainSubstring("version: 2"))
		// The interface is matched by the MAC the VirtualMachine asks for, not by
		// driver: an underlay environment has two virtio NICs a driver match cannot
		// tell apart (::vmInterfaceMAC).
		Expect(networkData).To(ContainSubstring("macaddress: " + vmInterfaceMAC(env, vmPodInterfaceName)))
		Expect(networkData).To(ContainSubstring("dhcp4: true"))
		Expect(networkData).To(ContainSubstring(testVMDNSServer))
	})

	It("writes the sshd drop-in with password authentication off by default", func() {
		secret := newCloudInitSecretWithRoCE(env, []string{testVMSSHKey}, "", []string{testVMDNSServer}, []string{testVMNTPServer}, nil, nil, nil)
		userData := string(secret.Data[vmCloudInitUserDataKey])

		Expect(userData).To(ContainSubstring("ssh_pwauth: false\n"))
		Expect(userData).NotTo(ContainSubstring("chpasswd:"))
		// The drop-in is written in this state too: leaving it out would hand
		// the password decision to the image's own 50-cloud-init.conf.
		Expect(userData).To(ContainSubstring("  - path: " + vmSSHDropInPath + "\n"))
		Expect(userData).To(ContainSubstring("      PasswordAuthentication no\n"))
		Expect(userData).To(ContainSubstring("      PermitRootLogin no\n"))
	})

	It("carries only the password hash and enables password authentication", func() {
		const plaintext = "correct horse battery staple"
		hash, err := vmPasswordHash(env, []byte(plaintext))
		Expect(err).NotTo(HaveOccurred())

		secret := newCloudInitSecretWithRoCE(env, []string{testVMSSHKey}, hash, []string{testVMDNSServer}, []string{testVMNTPServer}, nil, nil, nil)
		userData := string(secret.Data[vmCloudInitUserDataKey])

		Expect(userData).To(ContainSubstring("ssh_pwauth: true\n"))
		Expect(userData).To(ContainSubstring("chpasswd:\n  expire: false\n  users:\n    - name: " + vmGuestUser + "\n"))
		Expect(userData).To(ContainSubstring("      password: '" + hash + "'\n"))
		// `type: hash` is what keeps cloud-init from hashing the value again.
		Expect(userData).To(ContainSubstring("      type: hash\n"))
		Expect(userData).To(ContainSubstring("      PasswordAuthentication yes\n"))
		Expect(userData).To(ContainSubstring("      PermitRootLogin no\n"))
		Expect(userData).NotTo(ContainSubstring(plaintext))

		// The shape matters as much as the text: cloud-init only skips the
		// second hash when the entry is typed as one, and only skips expiring
		// the password when expire says so.
		var parsed struct {
			SSHPwauth bool `json:"ssh_pwauth"`
			Chpasswd  struct {
				Expire *bool            `json:"expire"`
				Users  []map[string]any `json:"users"`
			} `json:"chpasswd"`
			WriteFiles []map[string]any `json:"write_files"`
		}
		Expect(yaml.Unmarshal([]byte(userData), &parsed)).To(Succeed())
		Expect(parsed.SSHPwauth).To(BeTrue())
		Expect(parsed.Chpasswd.Expire).To(HaveValue(BeFalse()))
		Expect(parsed.Chpasswd.Users).To(HaveLen(1))
		Expect(parsed.Chpasswd.Users[0]).To(HaveKeyWithValue("name", vmGuestUser))
		Expect(parsed.Chpasswd.Users[0]).To(HaveKeyWithValue("password", hash))
		Expect(parsed.Chpasswd.Users[0]).To(HaveKeyWithValue("type", "hash"))
		Expect(parsed.WriteFiles).To(HaveLen(1))
		Expect(parsed.WriteFiles[0]).To(HaveKeyWithValue("path", vmSSHDropInPath))
		Expect(parsed.WriteFiles[0]["content"]).To(ContainSubstring("PasswordAuthentication yes"))
	})

	It("hashes the password once, under a salt that is stable across passes", func() {
		first, err := vmPasswordHash(env, []byte("hunter2"))
		Expect(err).NotTo(HaveOccurred())
		second, err := vmPasswordHash(env, []byte("hunter2"))
		Expect(err).NotTo(HaveOccurred())

		Expect(second).To(Equal(first), "a random salt would rewrite the cloud-init Secret every pass")
		Expect(first).To(HavePrefix("$6$"))
		Expect(sha512_crypt.New().Verify(first, []byte("hunter2"))).To(Succeed())
	})

	It("renders the SSH Service on the guest's sshd port", func() {
		svc := newVMSSHService(env)
		Expect(svc.GetName()).To(Equal(vmSSHServiceName(env)))
		Expect(svc.Spec.Selector).To(Equal(map[string]string{"vmi.kubevirt.io/id": vmTestEnvName}))
		Expect(svc.Spec.Ports).To(HaveLen(1))
		Expect(svc.Spec.Ports[0].Name).To(Equal(sshPortName))
		Expect(svc.Spec.Ports[0].Port).To(Equal(int32(vmSSHPort)))
	})

	It("writes the environment label back onto a Service that lost it", func() {
		service := newVMSSHService(env)
		ownedBy(service, env)
		service.SetLabels(map[string]string{"unrelated": "label"})
		service.Spec.SessionAffinity = corev1.ServiceAffinityClientIP

		r, c, _ := newLifecycleReconciler(service)
		Expect(r.applyVMSSHService(ctx, env)).To(Succeed())

		stored := &corev1.Service{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(service), stored)).To(Succeed())
		Expect(stored.GetLabels()).To(HaveKeyWithValue(vmEnvironmentLabelKey, env.Name),
			"the teardown's lists select the Service by this label")
		Expect(stored.GetLabels()).To(HaveKeyWithValue("unrelated", "label"),
			"the controller keeps a label another writer added")
		Expect(stored.Spec.SessionAffinity).To(Equal(corev1.ServiceAffinityClientIP),
			"the update writes only the fields the controller authors")
	})

	It("derives a Service name the API server accepts for any object name", func() {
		long := strings.Repeat("lab", 40)
		names := []string{vmTestEnvName, "1" + vmTestEnvName, "lab.example", long, long + "-b"}
		seen := map[string]string{}
		for _, envName := range names {
			named := vmTestEnvironment()
			named.Name = envName
			name := vmSSHServiceName(named)
			// A Service name is a DNS-1035 label, not the subdomain the
			// environment's own name may be.
			Expect(name).To(MatchRegexp(`^[a-z]([-a-z0-9]*[a-z0-9])?$`), "derived from %q", envName)
			Expect(len(name)).To(BeNumerically("<=", maxServiceNameLength), "derived from %q", envName)
			Expect(seen).NotTo(HaveKey(name), "two names collapsed onto one Service")
			seen[name] = envName
		}
	})

	It("names the VM ListenerSet outside the container form's name space", func() {
		named := vmTestEnvironment()
		named.Name = "lab"
		// A DevEnvironment named "lab-vm" derives "lab-vm-l4"; the VM form for
		// "lab" must not land on it.
		Expect(vmListenerSetName(named)).NotTo(Equal("lab-vm" + l4ListenerSetSuffix))
		Expect(vmListenerSetName(named)).NotTo(HaveSuffix(l4ListenerSetSuffix))
	})

	// envtest's KubeVirt CRDs preserve unknown fields, so a bad field name
	// passes there. Decoding into KubeVirt v1.10.0's own types with unknown
	// fields refused is what proves the rendered object is one KubeVirt
	// understands; the OpenAPI schema that release generates is then applied
	// on top, since required fields and value constraints live only there.
	It("renders a VirtualMachine that passes KubeVirt v1.10.0's OpenAPI schema validation", func() {
		rendered := newVirtualMachineWithRoCE(vmTestEnvironment(), true, nil, nil, nil, nil)
		payload, err := json.Marshal(rendered.Object)
		Expect(err).NotTo(HaveOccurred())

		var vm kubevirtv1.VirtualMachine
		decoder := json.NewDecoder(bytes.NewReader(payload))
		decoder.DisallowUnknownFields()
		Expect(decoder.Decode(&vm)).To(Succeed())
		Expect(vm.Spec.Running).NotTo(BeNil())
		Expect(*vm.Spec.Running).To(BeTrue())
		Expect(vm.Spec.Template).NotTo(BeNil())

		// The OpenAPI schema the API server validates a custom resource
		// against. ValidateCustomResource applies those type and value
		// constraints; CEL rules are not evaluated here, so this spec proves
		// schema compatibility, not admission.
		schema := kubeVirtVMSchema()
		Expect(schema.Properties).To(HaveKey("spec"), "the vendored schema is the CRD's, not an empty one")
		validator, _, err := apiservervalidation.NewSchemaValidator(schema)
		Expect(err).NotTo(HaveOccurred())
		Expect(apiservervalidation.ValidateCustomResource(nil, rendered.Object, validator)).To(BeEmpty())

		// The validator is live: the schema requires a template.
		broken := rendered.DeepCopy()
		unstructured.RemoveNestedField(broken.Object, "spec", "template")
		Expect(apiservervalidation.ValidateCustomResource(nil, broken.Object, validator)).NotTo(BeEmpty())

		// The schema does not police unknown names — the server prunes them —
		// which is why the typed decode above keeps that job.
		extra := rendered.DeepCopy()
		Expect(unstructured.SetNestedField(extra.Object, "bogus", "spec", "notAField")).To(Succeed())
		Expect(apiservervalidation.ValidateCustomResource(nil, extra.Object, validator)).To(BeEmpty())
	})
})

var _ = Describe("VMEnvironment SSH password", func() {
	resolve := func(env *aiv1alpha1.VMEnvironment) (string, *aiv1alpha1.VMEnvironment, *vmAssetBlocker, error) {
		r := &VMEnvironmentReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: testScheme}
		desired := env.DeepCopy()
		hash, blocked, err := r.reconcileSSHPassword(ctx, env, desired)
		return hash, desired, blocked, err
	}

	It("reports PasswordSecretMissing until the Secret the spec names exists", func() {
		env := vmTestEnvironment()
		env.Name = vmTestEnvName + "-pw-missing"
		env.Spec.SSH = &aiv1alpha1.VMSSHSpec{PasswordAuth: &aiv1alpha1.VMSSHPasswordAuth{
			PasswordSecret: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: testVMPasswordSecretName},
				Key:                  vmSSHPasswordKey,
			},
		}}

		_, desired, blocked, err := resolve(env)
		Expect(err).NotTo(HaveOccurred())
		Expect(blocked).NotTo(BeNil())
		Expect(blocked.reason).To(Equal("PasswordSecretMissing"))
		Expect(blocked.message).To(ContainSubstring(testVMPasswordSecretName))
		Expect(desired.Status.SSHPasswordSecret).To(BeNil())

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: testVMPasswordSecretName, Namespace: testNamespace},
			Data:       map[string][]byte{vmSSHPasswordKey: []byte("s3cret")},
		}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, secret))).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, secret)
		})

		hash, _, blocked, err := resolve(env)
		Expect(err).NotTo(HaveOccurred())
		Expect(blocked).To(BeNil())
		Expect(hash).To(HavePrefix("$6$"))
	})

	It("mints a 24-character password once and records only its reference", func() {
		env := vmTestEnvironment()
		env.Name = vmTestEnvName + "-pw-minted"
		env.Spec.SSH = &aiv1alpha1.VMSSHSpec{PasswordAuth: &aiv1alpha1.VMSSHPasswordAuth{}}
		name := env.Name + vmSSHPasswordSuffix
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}})
		})

		hash, desired, blocked, err := resolve(env)
		Expect(err).NotTo(HaveOccurred())
		Expect(blocked).To(BeNil())
		Expect(desired.Status.SSHPasswordSecret).To(Equal(&corev1.SecretReference{Name: name, Namespace: testNamespace}))

		var secret corev1.Secret
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, &secret)).To(Succeed())
		password := secret.Data[vmSSHPasswordKey]
		Expect(password).To(HaveLen(vmMintedPasswordLength))
		Expect(sha512_crypt.New().Verify(hash, password)).To(Succeed())

		statusJSON, err := json.Marshal(desired.Status)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(statusJSON)).NotTo(ContainSubstring(string(password)))

		// A second pass hashes the stored password, not a fresh one.
		again, _, _, err := resolve(env)
		Expect(err).NotTo(HaveOccurred())
		Expect(again).To(Equal(hash))
	})

	It("reports PasswordSecretMissing when the minted Secret loses its entry", func() {
		env := vmTestEnvironment()
		env.Name = vmTestEnvName + "-pw-minted-gone"
		env.Spec.SSH = &aiv1alpha1.VMSSHSpec{PasswordAuth: &aiv1alpha1.VMSSHPasswordAuth{}}
		name := env.Name + vmSSHPasswordSuffix
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}})
		})

		_, _, blocked, err := resolve(env)
		Expect(err).NotTo(HaveOccurred())
		Expect(blocked).To(BeNil())

		// An emptied entry is not a password the platform can hash; it is the
		// entry going away, which the user fixes by restoring it.
		var secret corev1.Secret
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, &secret)).To(Succeed())
		secret.Data = nil
		Expect(k8sClient.Update(ctx, &secret)).To(Succeed())

		_, desired, blocked, err := resolve(env)
		Expect(err).NotTo(HaveOccurred())
		Expect(blocked).NotTo(BeNil())
		Expect(blocked.reason).To(Equal("PasswordSecretMissing"))
		Expect(desired.Status.SSHPasswordSecret).NotTo(BeNil())
	})

	DescribeTable("refuses a password that is empty or over the ceiling",
		func(password string) {
			env := vmTestEnvironment()
			env.Name = vmTestEnvName + "-pw-invalid"
			env.Spec.SSH = &aiv1alpha1.VMSSHSpec{PasswordAuth: &aiv1alpha1.VMSSHPasswordAuth{
				PasswordSecret: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "invalid-password"},
					Key:                  vmSSHPasswordKey,
				},
			}}
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "invalid-password", Namespace: testNamespace},
				Data:       map[string][]byte{vmSSHPasswordKey: []byte(password)},
			}
			Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, secret))).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, secret) })
			_, _, blocked, err := resolve(env)
			Expect(err).NotTo(HaveOccurred())
			Expect(blocked).NotTo(BeNil())
			Expect(blocked.reason).To(Equal("PasswordInvalid"))
			Expect(blocked.message).To(ContainSubstring("128"))
		},
		Entry("empty", ""),
		Entry("one byte over the ceiling", strings.Repeat("a", maxVMSSHPasswordBytes+1)),
	)

	It("refuses a minted-password name another workload controls", func() {
		env := vmTestEnvironment()
		env.Name = vmTestEnvName + "-pw-conflict"
		env.Spec.SSH = &aiv1alpha1.VMSSHSpec{PasswordAuth: &aiv1alpha1.VMSSHPasswordAuth{}}
		name := env.Name + vmSSHPasswordSuffix
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: testNamespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "Secret", Name: "someone-else", UID: types.UID("someone-else"),
			}},
		}}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, secret))).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, secret)
		})

		r := &VMEnvironmentReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: testScheme}
		var conflict vmNameConflict
		Expect(nameConflictOf(r.checkNameConflicts(ctx, env, nil), &conflict)).To(BeTrue())
		Expect(conflict.name).To(Equal(name))
	})

	It("passes PasswordSecretMissing and PasswordInvalid through AssetsReady and heals", func() {
		ensureLoopImage()
		name := vmLoopEnvName + "-pw"
		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: aiv1alpha1.VMEnvironmentSpec{
				Image:      vmLoopImageName,
				Running:    true,
				Resources:  aiv1alpha1.ResourcesSpec{Memory: testLoopMemory},
				SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize)},
				SSH: &aiv1alpha1.VMSSHSpec{PasswordAuth: &aiv1alpha1.VMSSHPasswordAuth{
					PasswordSecret: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: testVMPasswordSecretName},
						Key:                  vmSSHPasswordKey,
					},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		DeferCleanup(func() {
			deleteVMEnvironment(name)
			_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: testVMPasswordSecretName, Namespace: testNamespace}})
		})
		markVMLoopDiskReady(name)

		expectAssetsReason := func(reason string) {
			Eventually(func(g Gomega) {
				got := &aiv1alpha1.VMEnvironment{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
				condition := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionAssetsReady)
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(condition.Reason).To(Equal(reason))
				g.Expect(got.Status.Phase).NotTo(BeNil())
				g.Expect(got.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhasePending))
				g.Expect(got.Status.Endpoints).To(BeEmpty())
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		}
		expectAssetsReason("PasswordSecretMissing")

		const plaintext = "team-password-value"
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: testVMPasswordSecretName, Namespace: testNamespace},
			Data:       map[string][]byte{vmSSHPasswordKey: {}},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		expectAssetsReason("PasswordInvalid")

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
			secret.Data[vmSSHPasswordKey] = []byte(plaintext)
			g.Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionAssetsReady)).To(BeTrue())
			g.Expect(got.Status.SSHPasswordSecret).To(BeNil())

			var rendered corev1.Secret
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name + vmCloudInitSuffix}, &rendered)).To(Succeed())
			userData := string(rendered.Data[vmCloudInitUserDataKey])
			g.Expect(userData).To(ContainSubstring("ssh_pwauth: true\n"))
			g.Expect(userData).To(ContainSubstring("      type: hash\n"))
			g.Expect(userData).NotTo(ContainSubstring(plaintext))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("mints a password the status points at without putting the plaintext in the CR", func() {
		ensureLoopImage()
		name := vmLoopEnvName + "-pw-minted-loop"
		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: aiv1alpha1.VMEnvironmentSpec{
				Image:      vmLoopImageName,
				Running:    true,
				Resources:  aiv1alpha1.ResourcesSpec{Memory: testLoopMemory},
				SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize)},
				SSH:        &aiv1alpha1.VMSSHSpec{PasswordAuth: &aiv1alpha1.VMSSHPasswordAuth{}},
			},
		}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})
		markVMLoopDiskReady(name)

		secretName := name + vmSSHPasswordSuffix
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(got.Status.SSHPasswordSecret).NotTo(BeNil())
			g.Expect(got.Status.SSHPasswordSecret.Name).To(Equal(secretName))

			var secret corev1.Secret
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: secretName}, &secret)).To(Succeed())
			g.Expect(secret.Data[vmSSHPasswordKey]).To(HaveLen(vmMintedPasswordLength))

			stored, err := json.Marshal(got)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(string(stored)).NotTo(ContainSubstring(string(secret.Data[vmSSHPasswordKey])))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})
})

var _ = Describe("VMEnvironment start, stop and restart decisions", func() {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

	vmWith := func(running bool, annotations map[string]string) *unstructured.Unstructured {
		vm := newVirtualMachineWithRoCE(vmTestEnvironment(), running, nil, nil, nil, nil)
		vm.SetAnnotations(annotations)
		return vm
	}
	vmi := newVMIObject()
	vmi.SetName(vmTestEnvName)
	ownVMI(vmi)

	It("starts a stopped VM when the spec asks for it", func() {
		env := vmTestEnvironment()
		running, _, stop := vmRunningDecision(env, vmWith(false, nil), nil, now)
		Expect(running).To(BeTrue())
		Expect(stop).To(BeEmpty())
	})

	It("stops a running VM and records the clock the grace window is measured from", func() {
		env := vmTestEnvironment()
		env.Spec.Running = false
		running, _, stop := vmRunningDecision(env, vmWith(true, nil), vmi, now)
		Expect(running).To(BeFalse())
		Expect(stop).To(Equal(now.Format(time.RFC3339)))
	})

	It("keeps a stop idempotent: a VM already stopped gets no new clock", func() {
		env := vmTestEnvironment()
		env.Spec.Running = false
		running, _, stop := vmRunningDecision(env, vmWith(false, nil), nil, now)
		Expect(running).To(BeFalse())
		Expect(stop).To(BeEmpty())
	})

	// A record removed mid-stop is recreated with running=false, but the
	// instance it left behind still needs a force deadline.
	It("arms a fresh clock when a live instance outlives its VM record", func() {
		env := vmTestEnvironment()
		env.Spec.Running = false
		_, _, stop := vmRunningDecision(env, nil, vmi, now)
		Expect(stop).To(Equal(now.Format(time.RFC3339)))
	})

	It("arms no clock for an environment that was never started", func() {
		env := vmTestEnvironment()
		env.Spec.Running = false
		_, _, stop := vmRunningDecision(env, nil, nil, now)
		Expect(stop).To(BeEmpty())
	})

	// A same-name instance another workload started is not this environment's
	// guest; arming a clock for it would let the grace window expire into a kill.
	It("arms no clock for an instance this environment does not control", func() {
		env := vmTestEnvironment()
		env.Spec.Running = false
		foreign := newVMIObject()
		foreign.SetName(vmTestEnvName)
		_, _, stop := vmRunningDecision(env, nil, foreign, now)
		Expect(stop).To(BeEmpty())
	})

	It("preserves an in-flight stop's clock rather than restarting it", func() {
		env := vmTestEnvironment()
		env.Spec.Running = false
		recorded := now.Add(-time.Minute).Format(time.RFC3339)
		_, _, stop := vmRunningDecision(env, vmWith(true, map[string]string{vmStopRequestedAnnotation: recorded}), vmi, now)
		Expect(stop).To(Equal(recorded))
	})

	It("clears a stale stop clock once the guest is meant to run again", func() {
		env := vmTestEnvironment()
		running, _, stop := vmRunningDecision(env, vmWith(true, map[string]string{vmStopRequestedAnnotation: now.Format(time.RFC3339)}), vmi, now)
		Expect(running).To(BeTrue())
		Expect(stop).To(BeEmpty())
	})

	It("restarts in two steps and records the request so it does not repeat", func() {
		env := vmTestEnvironment()
		requested := now.Format(time.RFC3339)
		env.Annotations = map[string]string{vmRestartRequestedAnnotation: requested}

		// First step: the running VM is stopped, and the stop clock is armed.
		running, processed, stop := vmRunningDecision(env, vmWith(true, nil), vmi, now)
		Expect(running).To(BeFalse())
		Expect(processed).To(BeEmpty())
		Expect(stop).To(Equal(requested))

		// The instance is still there: the VM stays stopped.
		running, processed, _ = vmRunningDecision(env, vmWith(false, map[string]string{vmStopRequestedAnnotation: requested}), vmi, now)
		Expect(running).To(BeFalse())
		Expect(processed).To(BeEmpty())

		// The instance is gone: start, and record the request as processed.
		running, processed, _ = vmRunningDecision(env, vmWith(false, map[string]string{vmStopRequestedAnnotation: requested}), nil, now)
		Expect(running).To(BeTrue())
		Expect(processed).To(Equal(requested))

		// The recorded request makes the next pass a no-op.
		running, processed, _ = vmRunningDecision(env, vmWith(true, map[string]string{vmRestartProcessedAnnotation: requested}), vmi, now)
		Expect(running).To(BeTrue())
		Expect(processed).To(Equal(requested))
	})

	// The record can disappear during a restart while the guest it controls
	// survives. The recreated VM is halted with a fresh deadline, and the
	// restart is spent only once that guest is gone; with both objects absent,
	// the start is immediate.
	It("holds a restart while the instance of a lost record is still going", func() {
		env := vmTestEnvironment()
		requested := now.Format(time.RFC3339)
		env.Annotations = map[string]string{vmRestartRequestedAnnotation: requested}

		running, processed, stop := vmRunningDecision(env, nil, vmi, now)
		Expect(running).To(BeFalse())
		Expect(processed).To(BeEmpty())
		Expect(stop).To(Equal(requested))

		running, processed, _ = vmRunningDecision(env, nil, nil, now)
		Expect(running).To(BeTrue())
		Expect(processed).To(Equal(requested))
	})
})

var _ = Describe("VMEnvironment VM annotation merge", func() {
	vmWith := func(annotations map[string]string) *unstructured.Unstructured {
		vm := newVirtualMachineWithRoCE(vmTestEnvironment(), false, nil, nil, nil, nil)
		vm.SetAnnotations(annotations)
		return vm
	}

	// A stop request's key has whole-second precision, so a new request can
	// carry the same value as the one an earlier completion names. The new
	// request drops that completion with it.
	It("drops a completion left by an earlier stop when a new request is written", func() {
		earlier := time.Date(2026, 11, 30, 9, 59, 59, 0, time.UTC).Format(time.RFC3339)
		existing := vmWith(map[string]string{
			vmStopCompletedAnnotation:        earlier,
			vmStopCompletedOutcomeAnnotation: vmStopOutcomeForced,
			vmStopCompletedForAnnotation:     earlier,
		})
		desired := vmWith(map[string]string{vmStopRequestedAnnotation: earlier})

		merged, changed := vmMergedAnnotations(existing, desired)
		Expect(changed).To(BeTrue())
		Expect(merged).To(HaveKeyWithValue(vmStopRequestedAnnotation, earlier))
		Expect(merged).NotTo(HaveKey(vmStopCompletedAnnotation))
		Expect(merged).NotTo(HaveKey(vmStopCompletedOutcomeAnnotation))
		Expect(merged).NotTo(HaveKey(vmStopCompletedForAnnotation))
	})

	// A retry of the same stop must still find its own completion: it is that
	// record which keeps the stop from being dated or outcomed twice.
	It("keeps the completion of the request already in flight", func() {
		requested := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC).Format(time.RFC3339)
		existing := vmWith(map[string]string{
			vmStopRequestedAnnotation:        requested,
			vmStopCompletedAnnotation:        requested,
			vmStopCompletedOutcomeAnnotation: vmStopOutcomeGraceful,
			vmStopCompletedForAnnotation:     requested,
		})
		desired := vmWith(map[string]string{vmStopRequestedAnnotation: requested})

		merged, changed := vmMergedAnnotations(existing, desired)
		Expect(changed).To(BeFalse())
		Expect(merged).To(HaveKeyWithValue(vmStopCompletedOutcomeAnnotation, vmStopOutcomeGraceful))
		Expect(merged).To(HaveKeyWithValue(vmStopCompletedForAnnotation, requested))
	})
})

var _ = Describe("VMEnvironment phase derivation", func() {
	env := vmTestEnvironment()
	now := time.Now()

	var vmi *unstructured.Unstructured
	BeforeEach(func() {
		vmi = newVMIObject()
	})

	It("reports Stopped whenever the spec does not ask for a running guest", func() {
		env := vmTestEnvironment()
		env.Spec.Running = false
		phase, _, _ := deriveVMPhase(env, vmRuntimeState{now: now})
		Expect(phase).To(Equal(aiv1alpha1.VMPhaseStopped))
	})

	It("reports Running once the VMI runs and its agent is connected", func() {
		vmi.Object["status"] = map[string]any{
			phaseField: vmiPhaseRunning,
			conditionsField: []any{
				map[string]any{typeField: vmiConditionReady, statusField: string(metav1.ConditionTrue)},
				map[string]any{typeField: vmiConditionAgentConnected, statusField: string(metav1.ConditionTrue)},
			},
		}
		phase, _, _ := deriveVMPhase(env, vmRuntimeState{
			vmi: vmi, storagePhase: diskPhaseReady, guestAgentExpected: true, now: now, bootTimeout: time.Minute,
		})
		Expect(phase).To(Equal(aiv1alpha1.VMPhaseRunning))
	})

	It("reports GuestBootTimeout when the agent never connects", func() {
		vmi.Object["status"] = vmiStatusRunningAt(now.Add(-time.Hour))
		phase, reason, _ := deriveVMPhase(env, vmRuntimeState{
			vmi: vmi, storagePhase: diskPhaseReady, guestAgentExpected: true, now: now, bootTimeout: time.Minute,
		})
		Expect(phase).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(reason).To(Equal("GuestBootTimeout"))
	})

	It("keeps a guest inside the boot timeout Pending on its agent", func() {
		vmi.Object["status"] = vmiStatusRunningAt(now.Add(-time.Second))
		phase, _, _ := deriveVMPhase(env, vmRuntimeState{
			vmi: vmi, storagePhase: diskPhaseReady, guestAgentExpected: true, now: now, bootTimeout: time.Minute,
		})
		Expect(phase).To(Equal(aiv1alpha1.VMPhaseRunning))
	})

	It("reports a paused guest as Failed", func() {
		vmi.Object["status"] = map[string]any{
			phaseField:      vmiPhaseRunning,
			conditionsField: []any{map[string]any{typeField: "Paused", statusField: string(metav1.ConditionTrue)}},
		}
		phase, reason, _ := deriveVMPhase(env, vmRuntimeState{vmi: vmi, storagePhase: diskPhaseReady, now: now})
		Expect(phase).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(reason).To(Equal("VMPaused"))
	})

	It("waits on an importing disk before looking at the guest", func() {
		phase, reason, _ := deriveVMPhase(env, vmRuntimeState{storagePhase: diskPhaseImporting, now: now})
		Expect(phase).To(Equal(aiv1alpha1.VMPhasePending))
		Expect(reason).To(Equal(diskPhaseImporting))
	})

	It("reports a waiting claim with the storage reason, not an import", func() {
		// A claim that has not bound is a different cause from a clone still
		// importing: StorageReady already says DiskNotBound for it.
		phase, reason, _ := deriveVMPhase(env, vmRuntimeState{
			storagePhase: diskPhasePending, storageMessage: "Waiting for PersistentVolumeClaim team/bulk to bind", now: now,
		})
		Expect(phase).To(Equal(aiv1alpha1.VMPhasePending))
		Expect(reason).To(Equal(reasonDiskNotBound))
	})

	It("reports an import failure with the importer's own message", func() {
		phase, reason, message := deriveVMPhase(env, vmRuntimeState{
			storagePhase: diskPhaseFailed, storageMessage: "no space left", now: now,
		})
		Expect(phase).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(reason).To(Equal("ImportFailed"))
		Expect(message).To(Equal("no space left"))
	})

	It("keeps a missing platform Pending and a missing storage class Failed", func() {
		phase, reason, _ := deriveVMPhase(env, vmRuntimeState{platformPending: true, now: now})
		Expect(phase).To(Equal(aiv1alpha1.VMPhasePending))
		Expect(reason).To(Equal("PlatformNotReady"))

		phase, reason, _ = deriveVMPhase(env, vmRuntimeState{platformFatal: true, now: now})
		Expect(phase).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(reason).To(Equal("StorageUnavailable"))
	})

	It("reports a crash-looping launcher as Failed and an unpullable one as Pending", func() {
		phase, reason, message := deriveVMPhase(env, vmRuntimeState{
			storagePhase: diskPhaseReady, now: now,
			launcher: &vmLauncherFault{reason: reasonVMCrashLoop, message: "the container exited 1"},
		})
		Expect(phase).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(reason).To(Equal(reasonVMCrashLoop))
		Expect(message).To(Equal("the container exited 1"))

		phase, reason, _ = deriveVMPhase(env, vmRuntimeState{
			storagePhase: diskPhaseReady, now: now,
			launcher: &vmLauncherFault{reason: reasonLauncherImageUnavailable, pending: true},
		})
		Expect(phase).To(Equal(aiv1alpha1.VMPhasePending))
		Expect(reason).To(Equal(reasonLauncherImageUnavailable))
	})

	It("reports a pause before the boot deadline, since a paused guest cannot boot", func() {
		status := vmiStatusRunningAt(now.Add(-time.Hour))
		status[conditionsField] = []any{map[string]any{typeField: "Paused", statusField: string(metav1.ConditionTrue)}}
		vmi.Object["status"] = status
		phase, reason, _ := deriveVMPhase(env, vmRuntimeState{
			vmi: vmi, storagePhase: diskPhaseReady, guestAgentExpected: true, now: now, bootTimeout: time.Minute,
		})
		Expect(phase).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(reason).To(Equal("VMPaused"))
	})

	It("does not count an instance with no Running transition as booted too long", func() {
		vmi.Object["status"] = map[string]any{phaseField: vmiPhaseRunning}
		phase, _, _ := deriveVMPhase(env, vmRuntimeState{
			vmi: vmi, storagePhase: diskPhaseReady, guestAgentExpected: true, now: now, bootTimeout: time.Minute,
		})
		Expect(phase).To(Equal(aiv1alpha1.VMPhaseRunning))
	})

	It("measures the deadline from the latest Running transition after a restart", func() {
		vmi.Object["status"] = map[string]any{
			phaseField: vmiPhaseRunning,
			vmiPhaseTransitionsField: []any{
				map[string]any{phaseField: vmiPhaseRunning, vmiPhaseTransitionTimestampField: now.Add(-2 * time.Hour).Format(time.RFC3339)},
				map[string]any{phaseField: "Failed", vmiPhaseTransitionTimestampField: now.Add(-90 * time.Minute).Format(time.RFC3339)},
				map[string]any{phaseField: vmiPhaseRunning, vmiPhaseTransitionTimestampField: now.Add(-time.Second).Format(time.RFC3339)},
			},
		}
		phase, _, _ := deriveVMPhase(env, vmRuntimeState{
			vmi: vmi, storagePhase: diskPhaseReady, guestAgentExpected: true, now: now, bootTimeout: time.Minute,
		})
		Expect(phase).To(Equal(aiv1alpha1.VMPhaseRunning))
	})

	It("heals a boot timeout once the agent connects", func() {
		status := vmiStatusRunningAt(now.Add(-time.Hour))
		status[conditionsField] = []any{
			map[string]any{typeField: vmiConditionAgentConnected, statusField: string(metav1.ConditionTrue)},
		}
		vmi.Object["status"] = status
		phase, _, _ := deriveVMPhase(env, vmRuntimeState{
			vmi: vmi, storagePhase: diskPhaseReady, guestAgentExpected: true, now: now, bootTimeout: time.Minute,
		})
		Expect(phase).To(Equal(aiv1alpha1.VMPhaseRunning))
	})
})

var _ = Describe("VMEnvironment launcher faults", func() {
	waitingPod := func(reason, message string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "virt-launcher-vm"},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name:  launcherContainerName,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: message}},
			}}},
		}
	}

	It("classifies a crash loop as Failed with the container's own message", func() {
		fault := launcherFault([]*corev1.Pod{waitingPod(launcherCrashLoopBackOff, "back-off 40s restarting")})
		Expect(fault).NotTo(BeNil())
		Expect(fault.reason).To(Equal(reasonVMCrashLoop))
		Expect(fault.pending).To(BeFalse())
		Expect(fault.message).To(Equal("back-off 40s restarting"))
	})

	It("classifies an image that cannot be pulled as Pending", func() {
		for _, reason := range []string{"ImagePullBackOff", "ErrImagePull", "InvalidImageName", "RegistryUnavailable"} {
			fault := launcherFault([]*corev1.Pod{waitingPod(reason, "")})
			Expect(fault).NotTo(BeNil(), reason)
			Expect(fault.reason).To(Equal(reasonLauncherImageUnavailable), reason)
			Expect(fault.pending).To(BeTrue(), reason)
			Expect(fault.message).NotTo(BeEmpty(), "a default message stands in when the container gives none")
		}
	})

	It("ignores a launcher that is merely starting, and one that does not exist", func() {
		Expect(launcherFault(nil)).To(BeNil())
		starting := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:  launcherContainerName,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}}}
		Expect(launcherFault([]*corev1.Pod{starting})).To(BeNil())
	})

	It("does not report an injected sidecar's crash loop as the guest's", func() {
		pod := waitingPod("", "")
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: "istio-proxy", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason: launcherCrashLoopBackOff, Message: "sidecar keeps exiting"}}},
			{Name: launcherContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
		}
		Expect(launcherFault([]*corev1.Pod{pod})).To(BeNil())
	})

	It("lets a launcher that is serving the guest outrank a fault in another pod", func() {
		serving := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "virt-launcher-vm-source", CreationTimestamp: metav1.Now()},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name:  launcherContainerName,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}}},
		}
		target := waitingPod("ImagePullBackOff", "")
		target.Name = "virt-launcher-vm-target"
		target.CreationTimestamp = metav1.NewTime(serving.CreationTimestamp.Add(time.Minute))
		Expect(launcherFault([]*corev1.Pod{target, serving})).To(BeNil(),
			"a migration target that cannot start does not make a running guest faulty")
	})

	It("reports the newest fault, so the API's list order cannot decide", func() {
		source := waitingPod(launcherCrashLoopBackOff, "old")
		source.Name = "virt-launcher-vm-source"
		target := waitingPod("ImagePullBackOff", "new")
		target.Name = "virt-launcher-vm-target"
		target.CreationTimestamp = metav1.NewTime(source.CreationTimestamp.Add(time.Minute))

		Expect(launcherFault([]*corev1.Pod{source, target}).reason).To(Equal(reasonLauncherImageUnavailable))
		Expect(launcherFault([]*corev1.Pod{target, source}).reason).To(Equal(reasonLauncherImageUnavailable))
	})
})

var _ = Describe("VMEnvironment guest readiness", func() {
	runningVMI := func(agent bool) *unstructured.Unstructured {
		conditions := []any{
			map[string]any{typeField: vmiConditionReady, statusField: string(metav1.ConditionTrue)},
		}
		if agent {
			conditions = append(conditions, map[string]any{typeField: vmiConditionAgentConnected, statusField: string(metav1.ConditionTrue)})
		}
		vmi := newVMIObject()
		vmi.Object["status"] = map[string]any{phaseField: vmiPhaseRunning, conditionsField: conditions}
		return vmi
	}

	guestReady := func(status *aiv1alpha1.VMEnvironmentStatus) *metav1.Condition {
		return meta.FindStatusCondition(status.Conditions, aiv1alpha1.ConditionGuestReady)
	}

	It("waits for the agent before looking at the channel", func() {
		env := vmTestEnvironment()
		status := aiv1alpha1.VMEnvironmentStatus{}
		setGuestReadyCondition(&status, env, runningVMI(false), true, vmSSHProbeState{probed: true}, aiv1alpha1.VMPhaseRunning)
		Expect(guestReady(&status).Status).To(Equal(metav1.ConditionFalse))
		Expect(guestReady(&status).Reason).To(Equal(reasonWaitingForAgent))
	})

	It("reports SshdNotRunning while the guest's SSH service refuses connections", func() {
		env := vmTestEnvironment()
		status := aiv1alpha1.VMEnvironmentStatus{}
		setGuestReadyCondition(&status, env, runningVMI(true), true,
			vmSSHProbeState{probed: true, message: "connection refused"}, aiv1alpha1.VMPhaseRunning)
		Expect(guestReady(&status).Status).To(Equal(metav1.ConditionFalse))
		Expect(guestReady(&status).Reason).To(Equal(reasonSshdNotRunning))
		Expect(guestReady(&status).Message).To(Equal("connection refused"))
	})

	It("reports the guest ready once the agent and the channel are both up", func() {
		env := vmTestEnvironment()
		status := aiv1alpha1.VMEnvironmentStatus{}
		setGuestReadyCondition(&status, env, runningVMI(true), true,
			vmSSHProbeState{probed: true, reachable: true}, aiv1alpha1.VMPhaseRunning)
		Expect(guestReady(&status).Status).To(Equal(metav1.ConditionTrue))
	})

	It("does not require the channel when SSH is disabled", func() {
		disabled := false
		env := vmTestEnvironment()
		env.Spec.SSH = &aiv1alpha1.VMSSHSpec{Enabled: &disabled}
		status := aiv1alpha1.VMEnvironmentStatus{}
		setGuestReadyCondition(&status, env, runningVMI(true), true,
			vmSSHProbeState{probed: true, message: "connection refused"}, aiv1alpha1.VMPhaseRunning)
		Expect(guestReady(&status).Status).To(Equal(metav1.ConditionTrue))
	})

	It("keeps polling a running SSH-enabled environment after a successful probe", func() {
		env := vmTestEnvironment()
		desired := env.DeepCopy()
		result, err := (&VMEnvironmentReconciler{}).observeAndPublish(ctx, desired, env, vmRuntimeState{
			vmi: runningVMI(true), storagePhase: diskPhaseReady,
			guestAgentExpected: true, ssh: vmSSHProbeState{probed: true, reachable: true},
			now: time.Now(), bootTimeout: time.Hour,
		}, vmRouteState{ready: true}, true, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(vmPollInterval),
			"nothing else announces an sshd that stops later")
		Expect(guestReady(&desired.Status).Status).To(Equal(metav1.ConditionTrue))
	})

	It("reports a guest that has not started as not running", func() {
		env := vmTestEnvironment()
		status := aiv1alpha1.VMEnvironmentStatus{}
		setGuestReadyCondition(&status, env, nil, true, vmSSHProbeState{}, aiv1alpha1.VMPhasePending)
		Expect(guestReady(&status).Status).To(Equal(metav1.ConditionFalse))
		Expect(guestReady(&status).Reason).To(Equal("NotRunning"))
	})

	It("carries the boot timeout into GuestReady rather than a bare NotRunning", func() {
		env := vmTestEnvironment()
		status := aiv1alpha1.VMEnvironmentStatus{Phase: &aiv1alpha1.VMPhase{
			Name: aiv1alpha1.VMPhaseFailed, Reason: reasonGuestBootTimeout,
			Message: "The guest agent did not connect within 1m0s",
		}}
		setGuestReadyCondition(&status, env, runningVMI(false), true, vmSSHProbeState{}, aiv1alpha1.VMPhaseFailed)
		Expect(guestReady(&status).Status).To(Equal(metav1.ConditionFalse))
		Expect(guestReady(&status).Reason).To(Equal(reasonGuestBootTimeout))
		Expect(guestReady(&status).Message).To(ContainSubstring("did not connect"))
	})

	// The probe is the only evidence the channel works, so it is what the
	// condition follows; without a guest agent an enabled channel still decides.
	It("probes the SSH Service only while the instance runs and SSH is enabled", func() {
		env := vmTestEnvironment()
		var probed []string
		r := &VMEnvironmentReconciler{SSHProbe: func(_ context.Context, address string) error {
			probed = append(probed, address)
			return errors.New("connection refused")
		}}

		vmi := runningVMI(true)
		state := r.vmSSHChannelState(context.Background(), env, vmi)
		Expect(probed).To(Equal([]string{vmSSHServiceName(env) + "." + testNamespace + ".svc:22"}))
		Expect(state.probed).To(BeTrue())
		Expect(state.reachable).To(BeFalse())

		notRunning := newVMIObject()
		notRunning.Object["status"] = map[string]any{phaseField: "Pending"}
		Expect(r.vmSSHChannelState(context.Background(), env, notRunning)).To(Equal(vmSSHProbeState{}))
		Expect(r.vmSSHChannelState(context.Background(), env, nil)).To(Equal(vmSSHProbeState{}))

		disabled := false
		env.Spec.SSH = &aiv1alpha1.VMSSHSpec{Enabled: &disabled}
		Expect(r.vmSSHChannelState(context.Background(), env, vmi)).To(Equal(vmSSHProbeState{}))
		Expect(probed).To(HaveLen(1), "only the running, enabled case reaches the network")
	})
})

var _ = Describe("VMEnvironment lifecycle events", func() {
	newEnv := func(phase aiv1alpha1.VMPhaseName, reason, message string) *aiv1alpha1.VMEnvironment {
		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: vmTestEnvName, Namespace: testNamespace},
		}
		if phase != "" {
			env.Status.Phase = &aiv1alpha1.VMPhase{Name: phase, Reason: reason, Message: message}
		}
		return env
	}
	newReconciler := func() (*VMEnvironmentReconciler, chan string) {
		recorder := events.NewFakeRecorder(10)
		return &VMEnvironmentReconciler{Recorder: recorder}, recorder.Events
	}

	It("announces a start once, on the transition into Running", func() {
		r, emitted := newReconciler()
		stored := newEnv("", "", "")
		running := newEnv(aiv1alpha1.VMPhaseRunning, reasonRunning, "The guest is running")

		r.emitVMTransition(stored, running, false)
		Expect(emitted).To(HaveLen(1))
		Expect(<-emitted).To(ContainSubstring(eventReasonStarted))

		r.emitVMTransition(running.DeepCopy(), running.DeepCopy(), false)
		Expect(emitted).To(BeEmpty(), "a pass that re-observes Running is not a new start")
	})

	It("does not announce a stop for an environment that never started", func() {
		r, emitted := newReconciler()
		stored := newEnv("", "", "")
		stopped := newEnv(aiv1alpha1.VMPhaseStopped, eventReasonStopped, "The environment is stopped")

		r.emitVMTransition(stored, stopped, false)
		Expect(emitted).To(BeEmpty())

		r.emitVMTransition(newEnv(aiv1alpha1.VMPhaseRunning, reasonRunning, ""), stopped, false)
		Expect(<-emitted).To(ContainSubstring(eventReasonStopped))
	})

	It("does not announce a stop for a spec refused before any guest existed", func() {
		r, emitted := newReconciler()
		stored := newEnv(aiv1alpha1.VMPhaseFailed, reasonImageNotAllowed, "VMImage is not in the catalogue")
		stopped := newEnv(aiv1alpha1.VMPhaseStopped, eventReasonStopped, "The environment is stopped")

		r.emitVMTransition(stored, stopped, false)
		Expect(emitted).To(BeEmpty())

		// A guest that ran and later failed leaves the VM record behind; that is
		// the evidence the Stopped event needs.
		r.emitVMTransition(stored, stopped, true)
		Expect(<-emitted).To(ContainSubstring(eventReasonStopped))
	})

	It("does not decide the Stopped event on a failed VM read", func() {
		readErr := errors.New("the VM could not be read")
		reader := fake.NewClientBuilder().WithScheme(testScheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
				opts ...client.GetOption,
			) error {
				return readErr
			},
		}).Build()
		r := &VMEnvironmentReconciler{Client: reader}
		stored := newEnv(aiv1alpha1.VMPhaseFailed, reasonGuestBootTimeout, "the guest agent did not connect")
		stopped := newEnv(aiv1alpha1.VMPhaseStopped, eventReasonStopped, "The environment is stopped")

		// An unknown answer must reach the caller: once Stopped is stored, the
		// next pass treats it as the old phase and the event is lost for good.
		provisioned, err := r.vmWasProvisioned(ctx, stored, stopped)
		Expect(err).To(MatchError(readErr))
		Expect(provisioned).To(BeFalse())
	})

	It("warns once when the boot deadline is crossed", func() {
		r, emitted := newReconciler()
		stored := newEnv("", "", "")
		failed := newEnv(aiv1alpha1.VMPhaseFailed, reasonGuestBootTimeout, "The guest agent did not connect within 1m0s")

		r.emitVMTransition(stored, failed, false)
		event := <-emitted
		Expect(event).To(ContainSubstring(corev1.EventTypeWarning))
		Expect(event).To(ContainSubstring(reasonGuestBootTimeout))

		r.emitVMTransition(failed.DeepCopy(), failed.DeepCopy(), false)
		Expect(emitted).To(BeEmpty(), "the deadline is re-evaluated every pass, but it is news once")
	})

	It("announces the disk becoming ready and its import failing", func() {
		r, emitted := newReconciler()
		stored := newEnv("", "", "")

		importing := newEnv(aiv1alpha1.VMPhasePending, diskPhaseImporting, "The system disk is being prepared")
		setVMCondition(&importing.Status.Conditions, aiv1alpha1.ConditionStorageReady, true, diskPhaseReady, "The system disk is ready")
		r.emitVMTransition(stored, importing, false)
		Expect(<-emitted).To(ContainSubstring(reasonImported))

		r.emitVMTransition(importing.DeepCopy(), importing.DeepCopy(), false)
		Expect(emitted).To(BeEmpty())

		failed := newEnv(aiv1alpha1.VMPhaseFailed, reasonImportFailed, "no space left")
		setVMCondition(&failed.Status.Conditions, aiv1alpha1.ConditionStorageReady, false, reasonImportFailed, "no space left")
		r.emitVMTransition(stored, failed, false)
		event := <-emitted
		Expect(event).To(ContainSubstring(corev1.EventTypeWarning))
		Expect(event).To(ContainSubstring(reasonImportFailed))
		Expect(event).To(ContainSubstring("no space left"))
	})

	It("announces the guest becoming ready once", func() {
		r, emitted := newReconciler()
		stored := newEnv(aiv1alpha1.VMPhaseRunning, reasonRunning, "The guest is running")
		ready := stored.DeepCopy()
		setVMCondition(&ready.Status.Conditions, aiv1alpha1.ConditionGuestReady, true, "GuestAgentConnected", "The guest agent is connected")

		r.emitVMTransition(stored, ready, false)
		Expect(<-emitted).To(ContainSubstring(reasonGuestReady))

		r.emitVMTransition(ready.DeepCopy(), ready.DeepCopy(), false)
		Expect(emitted).To(BeEmpty())
	})
})

var _ = Describe("VMEnvironment spec gate", func() {
	image := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})

	It("accepts a spec the controller can apply", func() {
		Expect(vmSpecFindings(vmTestEnvironment(), image, nil, nil, nil, nil)).To(BeEmpty())
	})

	It("refuses an image that is not in the catalogue", func() {
		findings := vmSpecFindings(vmTestEnvironment(), nil, nil, nil, nil, nil)
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal("ImageNotAllowed"))
	})

	It("withholds published endpoints when the gate blocks", func() {
		env := vmTestEnvironment()
		env.Name = vmTestEnvName + "-gate-endpoints"
		env.Status.Endpoints = []aiv1alpha1.Endpoint{{
			Name: sshPortName, Address: vmTestGatewayIP, ListenerPort: 30022,
		}}
		foreign := newVMIObject()
		foreign.SetName(env.Name)
		foreign.SetNamespace(testNamespace)
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, foreign)
		})

		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme}
		desired := env.DeepCopy()
		handled, err := r.vmSpecGate(ctx, env, desired, image, nil, nil, nil, nil, nil, r.Config.defaulted(), time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(handled).To(BeTrue())
		Expect(desired.Status.Endpoints).To(BeEmpty(),
			"a phase that is no longer Running publishes no address")
		accepted := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionAccepted)
		Expect(accepted).NotTo(BeNil())
		Expect(accepted.Reason).To(Equal("NameConflict"))
	})

	It("does not let a port-pool read block a stop, but blocks a start on it", func() {
		readErr := errors.New("the port pool could not be read")
		reader := fake.NewClientBuilder().WithScheme(testScheme).WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList,
				opts ...client.ListOption,
			) error {
				return readErr
			},
		}).Build()
		r := &VMEnvironmentReconciler{Client: reader}
		cfg := r.Config.defaulted()

		env := vmTestEnvironment()
		env.Spec.Ports = []aiv1alpha1.PortSpec{{
			Name: vmTestPortPostgres, Type: aiv1alpha1.PortTypeTCP, ContainerPort: 5432,
		}}

		env.Spec.Running = false
		desired := env.DeepCopy()
		handled, err := r.vmSpecGate(ctx, env, desired, image, nil, nil, nil, nil, nil, cfg, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(handled).To(BeFalse(), "the stop is left to the lifecycle")
		accepted := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionAccepted)
		Expect(accepted).NotTo(BeNil())
		Expect(accepted.Status).To(Equal(metav1.ConditionTrue))

		env.Spec.Running = true
		desired = env.DeepCopy()
		handled, err = r.vmSpecGate(ctx, env, desired, image, nil, nil, nil, nil, nil, cfg, time.Now())
		Expect(err).To(MatchError(readErr))
		Expect(handled).To(BeFalse())

		// The stop half of a restart is also a stop: the pool read must not hold
		// it either.
		restarting := env.DeepCopy()
		restarting.Annotations = map[string]string{
			vmRestartRequestedAnnotation: time.Now().UTC().Format(time.RFC3339),
		}
		storedVM := newVirtualMachineForGuest(restarting, true, nil, nil, nil, nil, false)
		desired = restarting.DeepCopy()
		handled, err = r.vmSpecGate(ctx, restarting, desired, image, storedVM, nil, nil, nil, nil, cfg, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(handled).To(BeFalse(), "the stop half of a restart is left to the lifecycle")
		accepted = meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionAccepted)
		Expect(accepted).NotTo(BeNil())
		Expect(accepted.Status).To(Equal(metav1.ConditionTrue))
	})

	It("does not let a probe read block a stop, but blocks a start on it", func() {
		probeErr := errors.New("the Secret probe could not be read")
		newReader := func(objs ...client.Object) client.Client {
			return fake.NewClientBuilder().WithScheme(testScheme).WithObjects(objs...).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
						opts ...client.GetOption,
					) error {
						if _, ok := obj.(*corev1.Secret); ok {
							return probeErr
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).Build()
		}
		requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)

		// A start reports the probe error: the conflict check must pass before
		// anything is applied.
		starting := vmTestEnvironment()
		starting.Status.Endpoints = []aiv1alpha1.Endpoint{{
			Name: sshPortName, Address: vmTestSSHEndpoint, ListenerPort: 20000,
		}}
		vm := newVirtualMachineForGuest(starting, true, nil, nil, nil, nil, false)
		Expect(controllerutil.SetControllerReference(starting, vm, testScheme)).To(Succeed())
		vmi := newVMIObject()
		vmi.SetName(starting.Name)
		vmi.SetNamespace(starting.Namespace)
		vmi.SetLabels(vmLabels(starting.Name))
		vmi.SetUID(types.UID("vm-probe-read-vmi"))
		ownVMI(vmi)
		r := &VMEnvironmentReconciler{Client: newReader(vm, vmi)}
		desired := starting.DeepCopy()
		handled, err := r.vmSpecGate(ctx, starting, desired, image, vm, nil, vmi, nil, nil, r.Config.defaulted(), time.Now())
		Expect(err).To(MatchError(probeErr))
		Expect(handled).To(BeFalse())
		Expect(desired.Status.Endpoints).To(Equal(starting.Status.Endpoints),
			"a start blocked on the read leaves what was published alone")

		// A stop still withdraws the guest, enforces its force-stop deadline and
		// clears its endpoints, then returns the read error so nothing is applied.
		stopping := vmTestEnvironment()
		stopping.Spec.Running = false
		stopping.Status.Endpoints = starting.Status.Endpoints
		stoppedVM := newVirtualMachineForGuest(stopping, false, nil, nil, nil, nil, false)
		stoppedVM.SetAnnotations(map[string]string{vmStopRequestedAnnotation: requested.Format(time.RFC3339)})
		Expect(controllerutil.SetControllerReference(stopping, stoppedVM, testScheme)).To(Succeed())
		stoppedVMI := newVMIObject()
		stoppedVMI.SetName(stopping.Name)
		stoppedVMI.SetNamespace(stopping.Namespace)
		stoppedVMI.SetLabels(vmLabels(stopping.Name))
		stoppedVMI.SetUID(types.UID("vm-probe-read-stopped-vmi"))
		ownVMI(stoppedVMI)
		reader := newReader(stoppedVM, stoppedVMI)
		r = &VMEnvironmentReconciler{Client: reader}
		desired = stopping.DeepCopy()
		cfg := VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}
		handled, err = r.vmSpecGate(ctx, stopping, desired, image, stoppedVM, nil, stoppedVMI, nil, nil, cfg, time.Now())
		Expect(err).To(MatchError(probeErr))
		Expect(handled).To(BeFalse())
		Expect(desired.Status.Endpoints).To(BeEmpty())
		Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseStopped))
		Expect(apierrors.IsNotFound(reader.Get(ctx, client.ObjectKeyFromObject(stoppedVMI), newVMIObject()))).
			To(BeTrue(), "the force-stop deadline was enforced despite the failed probe read")
	})

	It("enforces the stop before returning a guest Service write failure", func() {
		requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
		env := vmTestEnvironment()
		env.Spec.Running = false
		env.Status.Endpoints = []aiv1alpha1.Endpoint{{
			Name: sshPortName, Address: vmTestSSHEndpoint, ListenerPort: 20000,
		}}
		vm := newVirtualMachineForGuest(env, false, nil, nil, nil, nil, false)
		vm.SetAnnotations(map[string]string{vmStopRequestedAnnotation: requested.Format(time.RFC3339)})
		Expect(controllerutil.SetControllerReference(env, vm, testScheme)).To(Succeed())
		vmi := newVMIObject()
		vmi.SetName(env.Name)
		vmi.SetNamespace(env.Namespace)
		vmi.SetLabels(vmLabels(env.Name))
		vmi.SetUID(types.UID("vm-service-failure-vmi"))
		ownVMI(vmi)

		readyImage := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
		meta.SetStatusCondition(&readyImage.Status.Conditions, metav1.Condition{
			Type: aiv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonReady,
		})
		svcErr := errors.New("the Service could not be written")
		c := fake.NewClientBuilder().WithScheme(testScheme).
			WithStatusSubresource(&aiv1alpha1.VMEnvironment{}, &ipamv1alpha1.IPClaim{}).
			WithObjects(readyImage, testKubeVirtInstallation(), vmi,
				&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: testVMDiskStorageClass}}, vm).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*corev1.Service); ok {
						return svcErr
					}
					return cl.Create(ctx, obj, opts...)
				},
			}).Build()
		mapper := meta.NewDefaultRESTMapper(nil)
		mapper.Add(virtualMachineGVK, meta.RESTScopeNamespace)
		mapper.Add(dataVolumeGVK, meta.RESTScopeNamespace)
		r := &VMEnvironmentReconciler{
			Client: c, APIReader: c, Scheme: testScheme, Recorder: events.NewFakeRecorder(20),
			Config: VMEnvironmentControllerConfig{
				DiskStorageClass:  testVMDiskStorageClass,
				StopGrace:         time.Second,
				KubeVirtNamespace: testKubeVirtNamespace,
				KubeVirtName:      testKubeVirtName,
			},
		}
		r.RESTMapper = mapper

		desired := env.DeepCopy()
		_, err := r.reconcile(ctx, env, desired)
		Expect(err).To(MatchError(svcErr))
		Expect(desired.Status.Endpoints).To(BeEmpty(),
			"a stopped environment keeps no published address when the Service write fails")
		Expect(desired.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(vmi), newVMIObject()))).
			To(BeTrue(), "the force-stop deadline was enforced before the Service error returned")
	})

	It("blocks a start on a failed Node list but lets a stop withdraw the guest", func() {
		nodeErr := errors.New("the Node list could not be read")
		newClient := func(objs ...client.Object) client.Client {
			return fake.NewClientBuilder().WithScheme(testScheme).
				WithStatusSubresource(&aiv1alpha1.VMEnvironment{}, &ipamv1alpha1.IPClaim{}).
				WithObjects(objs...).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*corev1.NodeList); ok {
							return nodeErr
						}
						return c.List(ctx, list, opts...)
					},
				}).Build()
		}
		readyImage := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
		meta.SetStatusCondition(&readyImage.Status.Conditions, metav1.Condition{
			Type: aiv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonReady,
		})
		mapper := meta.NewDefaultRESTMapper(nil)
		mapper.Add(virtualMachineGVK, meta.RESTScopeNamespace)
		mapper.Add(dataVolumeGVK, meta.RESTScopeNamespace)
		newReconciler := func(c client.Client) *VMEnvironmentReconciler {
			r := &VMEnvironmentReconciler{
				Client: c, APIReader: c, Scheme: testScheme, Recorder: events.NewFakeRecorder(20),
				Config: VMEnvironmentControllerConfig{
					DiskStorageClass:  testVMDiskStorageClass,
					StopGrace:         time.Second,
					KubeVirtNamespace: testKubeVirtNamespace,
					KubeVirtName:      testKubeVirtName,
				},
			}
			r.RESTMapper = mapper
			return r
		}
		storageClass := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: testVMDiskStorageClass}}

		// A start is blocked on the read: nothing is rendered from a pass that
		// could not evaluate the CPU verdict.
		starting := vmTestEnvironment()
		c := newClient(readyImage, testKubeVirtInstallation(), storageClass)
		r := newReconciler(c)
		desired := starting.DeepCopy()
		_, err := r.reconcile(ctx, starting, desired)
		Expect(err).To(MatchError(nodeErr))
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Namespace: starting.Namespace, Name: starting.Name}, newVirtualMachineObject()))).
			To(BeTrue(), "a start blocked on the Node list renders no VirtualMachine")

		// A stop still withdraws the guest and enforces an expired deadline.
		requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
		stopping := vmTestEnvironment()
		stopping.Spec.Running = false
		vm := newVirtualMachineForGuest(stopping, true, nil, nil, nil, nil, false)
		vm.SetAnnotations(map[string]string{vmStopRequestedAnnotation: requested.Format(time.RFC3339)})
		Expect(controllerutil.SetControllerReference(stopping, vm, testScheme)).To(Succeed())
		vmi := newVMIObject()
		vmi.SetName(stopping.Name)
		vmi.SetNamespace(stopping.Namespace)
		vmi.SetLabels(vmLabels(stopping.Name))
		vmi.SetUID(types.UID("vm-node-list-stop-vmi"))
		ownVMI(vmi)
		c = newClient(readyImage, testKubeVirtInstallation(), storageClass, vm, vmi)
		r = newReconciler(c)
		desired = stopping.DeepCopy()
		_, err = r.reconcile(ctx, stopping, desired)
		Expect(err).To(MatchError(nodeErr))
		storedVM := newVirtualMachineObject()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(vm), storedVM)).To(Succeed())
		Expect(vmStoredRunning(storedVM)).To(BeFalse(), "the stop write still lands")
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(vmi), newVMIObject()))).
			To(BeTrue(), "the stop deadline was enforced before the Node list error returned")
	})

	It("finishes the stop a refused disk change asks for", func() {
		// The refusal stops the guest, and the gate returns before the lifecycle —
		// including the force-stop deadline that bounds the graceful window. The
		// clock here belongs to a stop already in flight, the stop half of a
		// restart, that the guest ignored: the refusal is latched onto it, and the
		// deadline must still be enforced although no lifecycle pass reaches it
		// (::finishQuarantinedVMStop).
		env := vmTestEnvironment()
		env.Name = vmTestEnvName + "-gate-refused-stop"
		requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
		vm := newVirtualMachineWithRoCE(env, false, nil, nil, nil, nil)
		vm.SetAnnotations(map[string]string{vmStopRequestedAnnotation: requested.Format(time.RFC3339)})
		Expect(controllerutil.SetControllerReference(env, vm, testScheme)).To(Succeed())
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, vm)
		})
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), vm)).To(Succeed())

		// The instance KubeVirt started for it, still up past the window.
		vmi := newVMIObject()
		vmi.SetName(env.Name)
		vmi.SetNamespace(env.Namespace)
		vmi.SetLabels(vmLabels(env.Name))
		ownVMI(vmi)
		Expect(k8sClient.Create(ctx, vmi)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, vmi)
		})
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vmi), vmi)).To(Succeed())

		// The disk the user added while the guest ran.
		size := resource.MustParse(vmTestDataDiskSize)
		disks := []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, Owned: true, Size: &size, Requested: &size,
		}}

		recorder := events.NewFakeRecorder(4)
		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme, Recorder: recorder}
		desired := env.DeepCopy()
		// The suite's short grace stands in for the production window, which is
		// longer than a spec waits.
		cfg := VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}
		handled, err := r.vmSpecGate(ctx, env, desired, image, vm, nil, vmi, nil, disks, cfg, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(handled).To(BeTrue(), "a refused spec stops the pass before the lifecycle")

		accepted := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionAccepted)
		Expect(accepted).NotTo(BeNil())
		Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
		Expect(accepted.Reason).To(Equal(reasonStopRequiredForDiskChange))

		// The guest ignored its graceful window, so the deadline was met here:
		// the instance is gone.
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(vmi), newVMIObject()))).
			To(BeTrue(), "the force delete the gate would otherwise never reach was issued")
		Expect(desired.Status.Stopping).To(BeTrue(),
			"the delete is asynchronous, so the stop stays in flight until a pass reads the instance as gone")

		stored := newVirtualMachineObject()
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: env.Name}, stored)).To(Succeed())
		Expect(stored.GetAnnotations()).To(HaveKeyWithValue(vmDiskChangeRefusedAnnotation, vmDiskChangeRefusedValue),
			"the refusal is latched, and the stop is what enforces it")
		Expect(stored.GetAnnotations()).To(HaveKeyWithValue(vmStopRequestedAnnotation, requested.Format(time.RFC3339)),
			"the clock belongs to the stop in flight and is not restarted")
	})

	It("refuses a deprecated image for a new environment but not for one that already cloned it", func() {
		deprecated := testVMImage(vmTestImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
		deprecated.Spec.Deprecated = true
		cloned := newSystemDiskDataVolume(vmTestEnvironment(), goldenDataVolumeName(deprecated.Name), testVMDiskStorageClass)
		Expect(vmSpecFindings(vmTestEnvironment(), deprecated, nil, nil, nil, nil)).To(HaveLen(1))
		Expect(vmSpecFindings(vmTestEnvironment(), deprecated, cloned, nil, nil, nil)).To(BeEmpty())
	})

	It("refuses a system disk below the image's floor", func() {
		env := vmTestEnvironment()
		env.Spec.SystemDisk.Size = resource.MustParse("10Gi")
		findings := vmSpecFindings(env, image, nil, nil, nil, nil)
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal("SystemDiskTooSmall"))
	})

	It("refuses a shrink but grows only while stopped", func() {
		env := vmTestEnvironment()
		claim := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: vmRootDiskName(env), Namespace: env.Namespace},
			Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(vmTestDiskSize)},
			}},
		}

		env.Spec.SystemDisk.Size = resource.MustParse("20Gi")
		findings := vmSpecFindings(env, image, nil, claim, nil, nil)
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal(reasonShrinkNotSupported))

		env.Spec.SystemDisk.Size = resource.MustParse("60Gi")
		findings = vmSpecFindings(env, image, nil, claim, nil, nil)
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal(reasonStopRequiredForResize))

		env.Spec.Running = false
		Expect(vmSpecFindings(env, image, nil, claim, nil, nil)).To(BeEmpty())
	})

	It("refuses a data disk change under a running guest", func() {
		env := vmTestEnvironment()
		size := resource.MustParse("100Gi")
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{{Name: vmTestDataDiskName, Size: &size}}
		attached := []vmDataDiskAttachment{{Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, Owned: true, Size: &size, Requested: &size}}
		vm := newVirtualMachineWithRoCE(env, true, attached, nil, nil, nil)

		Expect(vmSpecFindings(env, image, nil, nil, vm, attached)).To(BeEmpty())

		// A new disk on a running guest is a hotplug this story does not do.
		second := size.DeepCopy()
		env.Spec.DataDisks = append(env.Spec.DataDisks, aiv1alpha1.VMDataDisk{Name: vmTestSecondDiskName, Size: &second})
		attached = []vmDataDiskAttachment{
			attached[0],
			{Name: vmTestSecondDiskName, PVCName: vmDataDiskPVCName(env, vmTestSecondDiskName),
				VolumeMode: corev1.PersistentVolumeBlock, Owned: true, Size: &second, Requested: &second},
		}
		findings := vmSpecFindings(env, image, nil, nil, vm, attached)
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal(reasonStopRequiredForDiskChange))
	})

	It("does not mistake a stopped VM for a disk change under a running guest", func() {
		env := vmTestEnvironment()
		size := resource.MustParse("100Gi")
		attached := []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, Owned: true, Size: &size, Requested: &size,
		}}
		// The stored VM is stopped, so no guest is attached to a disk set: a
		// change and the start can arrive in one edit, and the render pass
		// writes the new template before it starts the VM.
		stopped := newVirtualMachineWithRoCE(env, false, attached, nil, nil, nil)
		second := size.DeepCopy()
		added := []vmDataDiskAttachment{
			attached[0],
			{Name: vmTestSecondDiskName, PVCName: vmDataDiskPVCName(env, vmTestSecondDiskName),
				VolumeMode: corev1.PersistentVolumeBlock, Owned: true, Size: &second, Requested: &second},
		}

		Expect(vmSpecFindings(env, image, nil, nil, stopped, added)).To(BeEmpty())

		// A refusal the gate issued is latched on the VM, and the stop it
		// enforced is not permission to apply the change: the latched refusal
		// holds until the user reverts the change or stops the environment.
		latched := stopped.DeepCopy()
		annotations := latched.GetAnnotations()
		annotations[vmDiskChangeRefusedAnnotation] = vmDiskChangeRefusedValue
		latched.SetAnnotations(annotations)
		findings := vmSpecFindings(env, image, nil, nil, latched, added)
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal(reasonStopRequiredForDiskChange))
	})

	It("refuses disk edits while the old owned VMI remains during restart's stop half", func() {
		env := vmTestEnvironment()
		size := resource.MustParse(vmTestDataDiskSize)
		attached := []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, Owned: true, Size: &size, Requested: &size,
		}}
		stoppingVM := newVirtualMachineWithRoCE(env, false, attached, nil, nil, nil)
		second := size.DeepCopy()
		changed := append(append([]vmDataDiskAttachment(nil), attached...), vmDataDiskAttachment{
			Name: vmTestSecondDiskName, PVCName: vmDataDiskPVCName(env, vmTestSecondDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, Owned: true, Size: &second, Requested: &second,
		})
		vmi := newVMIObject()
		vmi.SetName(env.Name)
		vmi.SetNamespace(env.Namespace)
		ownVMI(vmi)

		findings := vmSpecFindingsWithGuest(env, image, nil, nil, stoppingVM, changed, vmi)
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal(reasonStopRequiredForDiskChange))

		// An explicit stop remains the user's authorization to reshape disks.
		env.Spec.Running = false
		Expect(vmSpecFindingsWithGuest(env, image, nil, nil, stoppingVM, changed, vmi)).To(BeEmpty())
	})

	It("does not read a lost VM record as an empty disk set", func() {
		env := vmTestEnvironment()
		size := resource.MustParse(vmTestDataDiskSize)
		disks := []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, Owned: true, Size: &size, Requested: &size,
		}}
		second := size.DeepCopy()
		changed := append(append([]vmDataDiskAttachment(nil), disks...), vmDataDiskAttachment{
			Name: vmTestSecondDiskName, PVCName: vmDataDiskPVCName(env, vmTestSecondDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, Owned: true, Size: &second, Requested: &second,
		})
		vmi := newVMIObject()
		vmi.SetName(env.Name)
		vmi.SetNamespace(env.Namespace)
		ownVMI(vmi)

		// The record is gone while the instance it started survives. Nothing says
		// what the guest runs, so a spec on its own cannot be a change: this pass's
		// stop is what makes the lifecycle recreate the record the next pass reads.
		// Refusing here would block that recovery, and a spec read as an empty set
		// would refuse a disk set no guest ever had.
		Expect(vmSpecFindingsWithGuest(env, image, nil, nil, nil, changed, vmi)).To(BeEmpty())
		Expect(vmSpecFindingsWithGuest(env, image, nil, nil, nil, disks, vmi)).To(BeEmpty())

		// The refusal is only about the missing record: with the record back, a
		// change under a running guest is refused as before.
		stored := newVirtualMachineWithRoCE(env, true, disks, nil, nil, nil)
		findings := vmSpecFindingsWithGuest(env, image, nil, nil, stored, changed, vmi)
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal(reasonStopRequiredForDiskChange))
	})

	It("keeps a disk change under a surviving instance refused across the recovered record", func() {
		// The record is deleted while the instance it started survives, and the
		// spec's disks are edited in the same window. Nothing then says what the
		// guest runs, and the pass that recreates the record can only render the
		// spec: recorded as the spec asks, the next pass would compare the spec with
		// itself and the guest would restart onto the change with no stop by the
		// user (::vmUnrecordedDiskChange).
		env := vmTestEnvironment()

		// The disk the guest was started with, and the one the user added while the
		// record was missing.
		size := vmTestQuantity(vmTestDataDiskSize)
		ran := []vmDataDiskAttachment{{
			Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, MountPath: vmTestDataDiskPath,
			Owned: true, Size: size, Requested: size,
		}}
		kept := vmTestDataDisk(vmTestDataDiskName, size)
		kept.MountPath = vmTestDataDiskPath
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			kept,
			vmTestDataDisk(vmTestSecondDiskName, vmTestQuantity(vmTestDataDiskSize)),
		}

		recoveredRecordDiskChange(env, ran)
	})

	It("refuses a disk added to an instance that was running without any", func() {
		// The same window, with an instance that runs no data disks at all: the
		// record of what it carries is an empty set. An empty record is a record,
		// and read as the absence of one it would let the added disk start with no
		// stop by the user (::vmInstanceRecorded).
		env := vmTestEnvironment()
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			vmTestDataDisk(vmTestSecondDiskName, vmTestQuantity(vmTestDataDiskSize)),
		}

		recoveredRecordDiskChange(env, nil)
	})

	It("keeps a latched disk removal refused if an external claim is missing", func() {
		env := vmTestEnvironment()
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{{
			Name: vmTestSecondDiskName, Type: aiv1alpha1.VMDataDiskShared, PVCName: vmTestMissingClaim,
		}}
		storedDisks := []vmDataDiskAttachment{
			{Name: vmTestSharedDiskName, PVCName: vmTestSharedClaim, VolumeMode: corev1.PersistentVolumeFilesystem},
			{Name: vmTestSecondDiskName, PVCName: vmTestMissingClaim, VolumeMode: corev1.PersistentVolumeBlock},
		}
		stored := newVirtualMachineWithRoCE(env, true, storedDisks, nil, nil, nil)
		annotations := stored.GetAnnotations()
		annotations[vmDiskChangeRefusedAnnotation] = vmDiskChangeRefusedValue
		stored.SetAnnotations(annotations)
		remaining := []vmDataDiskAttachment{{
			Name: vmTestSecondDiskName, PVCName: vmTestMissingClaim, VolumeMode: corev1.PersistentVolumeFilesystem,
		}}
		// The desired set removes dataset but still references a different, absent
		// claim. Even with its mode unresolved, the signature must expose the
		// removal.
		finding, found := vmDiskChangeFinding(env, stored, remaining)
		Expect(found).To(BeTrue())
		Expect(finding.reason).To(Equal(reasonStopRequiredForDiskChange))

		// The refusal has to stop the pass, not just report itself: the removed
		// disk's claim is collected after the gate, so a pass that got through
		// would delete a volume the user never stopped the guest for.
		Expect(controllerutil.SetControllerReference(env, stored, testScheme)).To(Succeed())
		drop := vmTestOwnedClaim(env, vmTestSharedDiskName)
		Expect(controllerutil.SetControllerReference(env, drop, testScheme)).To(Succeed())
		r, c, _ := newLifecycleReconciler(stored, drop, image)
		desired := env.DeepCopy()
		_, err := r.reconcile(ctx, env, desired)
		Expect(err).NotTo(HaveOccurred())
		accepted := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionAccepted)
		Expect(accepted).NotTo(BeNil())
		Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
		Expect(accepted.Reason).To(Equal(reasonStopRequiredForDiskChange))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(drop), &corev1.PersistentVolumeClaim{})).To(Succeed())

		// The control: the same pass over a spec whose signatures match the stored
		// VM, with no refusal latched, does reach the collector — which is what
		// makes the survival above the gate's doing rather than the collector's.
		collects := env.DeepCopy()
		collects.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			{Name: vmTestSharedDiskName, Type: aiv1alpha1.VMDataDiskShared, PVCName: vmTestSharedClaim},
			{Name: vmTestSecondDiskName, Type: aiv1alpha1.VMDataDiskShared, PVCName: vmTestMissingClaim},
		}
		unlatched := newVirtualMachineWithRoCE(env, true, storedDisks, nil, nil, nil)
		Expect(controllerutil.SetControllerReference(env, unlatched, testScheme)).To(Succeed())
		control, controlClient, _ := newLifecycleReconciler(unlatched, drop, image)
		controlDesired := collects.DeepCopy()
		_, err = control.reconcile(ctx, collects, controlDesired)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(controlClient.Get(ctx, client.ObjectKeyFromObject(drop),
			&corev1.PersistentVolumeClaim{}))).To(BeTrue())
	})

	It("detects known added disks before deferring an unknown external mode", func() {
		env := vmTestEnvironment()
		stored := newVirtualMachineWithRoCE(env, true, nil, nil, nil, nil)
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{{
			Name: vmTestSharedDiskName, Type: aiv1alpha1.VMDataDiskShared, PVCName: vmTestSharedClaim,
		}}
		disks := []vmDataDiskAttachment{{
			Name: vmTestSharedDiskName, PVCName: vmTestSharedClaim, VolumeMode: corev1.PersistentVolumeFilesystem,
		}}
		finding, found := vmDiskChangeFinding(env, stored, disks)
		Expect(found).To(BeTrue())
		Expect(finding.reason).To(Equal(reasonStopRequiredForDiskChange))

		// The same unresolved claim, by itself, is not evidence of a shape change:
		// its eventual volume mode remains unknown until it exists.
		unchanged := newVirtualMachineWithRoCE(env, true, []vmDataDiskAttachment{{
			Name: vmTestSharedDiskName, PVCName: vmTestSharedClaim, VolumeMode: corev1.PersistentVolumeBlock,
		}}, nil, nil, nil)
		finding, found = vmDiskChangeFinding(env, unchanged, disks)
		Expect(found).To(BeFalse())
	})

	It("does not mistake a missing claim's provisional mode for a disk edit", func() {
		env := vmTestEnvironment()
		stored := newVirtualMachineWithRoCE(env, true, []vmDataDiskAttachment{{
			Name: vmTestSharedDiskName, PVCName: vmTestSharedClaim,
			VolumeMode: corev1.PersistentVolumeBlock,
		}}, nil, nil, nil)
		// The claim has not been created yet, so the resolver can only guess
		// Filesystem while the stored VM says Block: not a change the user made.
		missing := []vmDataDiskAttachment{{
			Name: vmTestSharedDiskName, PVCName: vmTestSharedClaim,
			VolumeMode: corev1.PersistentVolumeFilesystem,
		}}
		Expect(vmSpecFindings(env, image, nil, nil, stored, missing)).To(BeEmpty())

		// Once the claim exists its real mode is compared, and a real change is
		// still refused under a running guest.
		missing[0].Exists = true
		findings := vmSpecFindings(env, image, nil, nil, stored, missing)
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal(reasonStopRequiredForDiskChange))
	})

	It("refuses a read-only Filesystem claim", func() {
		env := vmTestEnvironment()
		disks := []vmDataDiskAttachment{{
			Name: vmTestSharedDiskName, PVCName: vmTestSharedClaim,
			VolumeMode: corev1.PersistentVolumeFilesystem, ReadOnly: true, Exists: true,
		}}

		findings := vmSpecFindings(env, image, nil, nil, nil, disks)
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal(reasonReadOnlyFilesystem))

		// A Block claim can be read-only, and a writable Filesystem claim stays
		// supported.
		disks[0].VolumeMode = corev1.PersistentVolumeBlock
		Expect(vmSpecFindings(env, image, nil, nil, nil, disks)).To(BeEmpty())
		disks[0].VolumeMode = corev1.PersistentVolumeFilesystem
		disks[0].ReadOnly = false
		Expect(vmSpecFindings(env, image, nil, nil, nil, disks)).To(BeEmpty())
	})

	It("refuses a data disk mount path change under a running guest", func() {
		env := vmTestEnvironment()
		size := resource.MustParse("100Gi")
		disk := vmDataDiskAttachment{Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, Owned: true, Size: &size, Requested: &size, MountPath: "/data/one"}
		vm := newVirtualMachineWithRoCE(env, true, []vmDataDiskAttachment{disk}, nil, nil, nil)
		Expect(vmSpecFindings(env, image, nil, nil, vm, []vmDataDiskAttachment{disk})).To(BeEmpty())

		// The mount path reaches the guest only through cloud-init, which a new
		// instance-id re-reads on the next boot: under a running guest the change
		// would be recorded and never applied, so it is refused until stopped.
		moved := []vmDataDiskAttachment{disk}
		moved[0].MountPath = "/data/two"
		findings := vmSpecFindings(env, image, nil, nil, vm, moved)
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal(reasonStopRequiredForDiskChange))
	})

	It("refuses a re-added disk whose retention differs from its claim's record", func() {
		env := vmTestEnvironment()
		size := resource.MustParse("100Gi")
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{{Name: vmTestDataDiskName, Size: &size}}
		disk := vmDataDiskAttachment{Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, Owned: true, Exists: true, Size: &size, Requested: &size,
			Retained: true, RetainKnown: true}
		findings := vmSpecFindings(env, image, nil, nil, nil, []vmDataDiskAttachment{disk})
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal(reasonRetainFixed))

		// A record that matches the spec is the normal pass.
		disk.Retained = false
		Expect(vmSpecFindings(env, image, nil, nil, nil, []vmDataDiskAttachment{disk})).To(BeEmpty())

		// A claim the platform does not own is not governed by its record: the
		// annotation may have been written for whatever created the claim.
		external := disk
		external.Owned = false
		external.Retained = true
		Expect(vmSpecFindings(env, image, nil, nil, nil, []vmDataDiskAttachment{external})).To(BeEmpty())
	})

	It("refuses a data disk shrink and a grow while running", func() {
		env := vmTestEnvironment()
		size := resource.MustParse("200Gi")
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{{Name: vmTestDataDiskName, Size: &size}}
		current := resource.MustParse("100Gi")
		attached := []vmDataDiskAttachment{{Name: vmTestDataDiskName, PVCName: vmDataDiskPVCName(env, vmTestDataDiskName),
			VolumeMode: corev1.PersistentVolumeBlock, Owned: true, Size: &size, Requested: &current}}

		findings := vmSpecFindings(env, image, nil, nil, nil, attached)
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal(reasonStopRequiredForResize))

		small := resource.MustParse("50Gi")
		attached[0].Size = &small
		findings = vmSpecFindings(env, image, nil, nil, nil, attached)
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal(reasonShrinkNotSupported))
	})

	It("refuses an image change once the disk is cloned", func() {
		env := vmTestEnvironment()
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName("another-image"), testVMDiskStorageClass)
		findings := vmSpecFindings(env, image, disk, nil, nil, nil)
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal("ImageChangeUnsupported"))
	})

	It("does not adopt a retained disk another controller owns", func() {
		env := vmTestEnvironment()
		env.Spec.SystemDisk.Retain = true
		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(image.Name), testVMDiskStorageClass)
		disk.SetOwnerReferences([]metav1.OwnerReference{{Name: "someone-else", UID: types.UID("someone-else")}})
		probe := vmNameProbe{kind: "DataVolume", retained: true, role: vmSystemDiskRoleValue}
		Expect(vmRetainedDiskProbe(probe, disk, env)).To(BeFalse())

		disk.SetOwnerReferences(nil)
		Expect(vmRetainedDiskProbe(probe, disk, env)).To(BeTrue())

		// A disk retained before the role label existed is still adoptable; one
		// carrying a different role is this environment's other disk.
		disk.SetLabels(map[string]string{vmEnvironmentLabelKey: env.Name})
		Expect(vmRetainedDiskProbe(probe, disk, env)).To(BeTrue())
		disk.SetLabels(map[string]string{vmEnvironmentLabelKey: env.Name, vmDiskRoleLabelKey: vmDataDiskRoleValue})
		Expect(vmRetainedDiskProbe(probe, disk, env)).To(BeFalse())
	})

	It("refuses the fields later stories own instead of silently dropping them", func() {
		env := vmTestEnvironment()
		// The underlay, RoCE, GPU passthrough and application ports are
		// implemented; InfiniBand still belongs to a later story.
		env.Spec.Network = &aiv1alpha1.VMNetworkSpec{
			RDMAEnabled: true, RDMAType: aiv1alpha1.RDMATypeInfiniBand,
			Underlay: &aiv1alpha1.VMUnderlaySpec{Pool: "rdma-pool"},
		}
		findings := vmSpecFindings(env, image, nil, nil, nil, nil)
		Expect(findings).To(HaveLen(1))
		Expect(findings[0].reason).To(Equal(reasonRdmaTypeNotSupported))
		Expect(findings[0].message).To(Equal("InfiniBand VF passthrough is not supported in P2; delivered in P3"))
	})

	It("accepts password authentication now that it is implemented", func() {
		env := vmTestEnvironment()
		env.Spec.SSH = &aiv1alpha1.VMSSHSpec{PasswordAuth: &aiv1alpha1.VMSSHPasswordAuth{}}
		Expect(vmSpecFindings(env, image, nil, nil, nil, nil)).To(BeEmpty())
	})
})

var _ = Describe("VMEnvironment retain is fixed at creation", func() {
	It("refuses to flip retain once the environment exists", func() {
		env := createVMLoopEnvironment(vmLoopEnvName+"-retain-fixed", false)
		DeferCleanup(func() {
			deleteVMEnvironment(vmLoopEnvName + "-retain-fixed")
		})

		patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"systemDisk":{"retain":true}}}`))
		err := k8sClient.Patch(ctx, env, patch)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected the CRD to refuse the change: %v", err)
		Expect(err.Error()).To(ContainSubstring(creationLockMessage))
	})
})

var _ = Describe("VMEnvironment password authentication is fixed at creation", func() {
	createdEnv := func(name string, passwordAuth *aiv1alpha1.VMSSHPasswordAuth) *aiv1alpha1.VMEnvironment {
		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: aiv1alpha1.VMEnvironmentSpec{
				Image:      vmLoopImageName,
				Resources:  aiv1alpha1.ResourcesSpec{Memory: testLoopMemory},
				SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize)},
				SSH:        &aiv1alpha1.VMSSHSpec{PasswordAuth: passwordAuth},
			},
		}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})
		return env
	}

	It("refuses to enable it once the environment exists", func() {
		env := createVMLoopEnvironment(vmLoopEnvName+"-password-added", false)
		DeferCleanup(func() {
			deleteVMEnvironment(vmLoopEnvName + "-password-added")
		})

		patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"ssh":{"passwordAuth":{}}}}`))
		err := k8sClient.Patch(ctx, env, patch)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected the CRD to refuse the change: %v", err)
		Expect(err.Error()).To(ContainSubstring(creationLockMessage))
	})

	It("refuses to disable it once the environment exists", func() {
		env := createdEnv(vmLoopEnvName+"-password-removed", &aiv1alpha1.VMSSHPasswordAuth{})

		patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"ssh":{"passwordAuth":null}}}`))
		err := k8sClient.Patch(ctx, env, patch)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected the CRD to refuse the change: %v", err)
		Expect(err.Error()).To(ContainSubstring(creationLockMessage))
	})

	It("refuses to repoint the password Secret", func() {
		env := createdEnv(vmLoopEnvName+"-password-repointed", &aiv1alpha1.VMSSHPasswordAuth{
			PasswordSecret: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: testVMPasswordSecretName},
				Key:                  vmSSHPasswordKey,
			},
		})

		patch := client.RawPatch(types.MergePatchType,
			[]byte(`{"spec":{"ssh":{"passwordAuth":{"passwordSecret":{"name":"another-secret","key":"password"}}}}}`))
		err := k8sClient.Patch(ctx, env, patch)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected the CRD to refuse the change: %v", err)
		Expect(err.Error()).To(ContainSubstring(creationLockMessage))
	})
})

var _ = Describe("VMEnvironment underlay is fixed at creation", func() {
	attachedEnv := func(name string, underlay *aiv1alpha1.VMUnderlaySpec) *aiv1alpha1.VMEnvironment {
		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: aiv1alpha1.VMEnvironmentSpec{
				Image:      vmLoopImageName,
				Resources:  aiv1alpha1.ResourcesSpec{Memory: testLoopMemory},
				SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize)},
				Network:    &aiv1alpha1.VMNetworkSpec{Underlay: underlay},
			},
		}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})
		return env
	}

	It("refuses to attach it once the environment exists", func() {
		env := createVMLoopEnvironment(vmLoopEnvName+"-underlay-added", false)
		DeferCleanup(func() {
			deleteVMEnvironment(vmLoopEnvName + "-underlay-added")
		})

		patch := client.RawPatch(types.MergePatchType,
			[]byte(`{"spec":{"network":{"underlay":{"pool":"`+vmTestUnderlayPool+`"}}}}`))
		err := k8sClient.Patch(ctx, env, patch)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected the CRD to refuse the change: %v", err)
		Expect(err.Error()).To(ContainSubstring(creationLockMessage))
	})

	It("refuses to detach it once the environment exists", func() {
		env := attachedEnv(vmLoopEnvName+"-underlay-removed",
			&aiv1alpha1.VMUnderlaySpec{Pool: vmTestUnderlayPool})

		patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"network":{"underlay":null}}}`))
		err := k8sClient.Patch(ctx, env, patch)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected the CRD to refuse the change: %v", err)
		Expect(err.Error()).To(ContainSubstring(creationLockMessage))
	})

	It("refuses to point it at another pool", func() {
		env := attachedEnv(vmLoopEnvName+"-underlay-repointed",
			&aiv1alpha1.VMUnderlaySpec{Pool: vmTestUnderlayPool})

		patch := client.RawPatch(types.MergePatchType,
			[]byte(`{"spec":{"network":{"underlay":{"pool":"another-pool"}}}}`))
		err := k8sClient.Patch(ctx, env, patch)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected the CRD to refuse the change: %v", err)
		Expect(err.Error()).To(ContainSubstring(creationLockMessage))
	})
})

var _ = Describe("KubeVirt version floor", func() {
	It("accepts the floor and anything newer", func() {
		Expect(kubeVirtVersionAtLeast("v1.10.0")).To(BeTrue())
		Expect(kubeVirtVersionAtLeast("1.10.0")).To(BeTrue())
		Expect(kubeVirtVersionAtLeast("v1.12.1")).To(BeTrue())
	})

	It("refuses anything older or unparseable", func() {
		Expect(kubeVirtVersionAtLeast("v1.9.1")).To(BeFalse())
		Expect(kubeVirtVersionAtLeast("not-a-version")).To(BeFalse())
	})
})

var _ = Describe("VMEnvironment platform preflight", func() {
	BeforeEach(registerVMGPUKind)

	mapperFor := func(withKubeVirt, withCDI bool) meta.RESTMapper {
		mapper := meta.NewDefaultRESTMapper(nil)
		if withKubeVirt {
			mapper.Add(virtualMachineGVK, meta.RESTScopeNamespace)
		}
		if withCDI {
			mapper.Add(dataVolumeGVK, meta.RESTScopeNamespace)
		}
		return mapper
	}

	check := func(mapper meta.RESTMapper, objs ...client.Object) vmPlatformState {
		r, _, _ := newLifecycleReconciler(objs...)
		r.RESTMapper = mapper
		return r.vmPlatformCheck(ctx, r.Config.defaulted())
	}

	storageClass := func() *storagev1.StorageClass {
		return &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: testVMDiskStorageClass}}
	}

	It("names the component whose kind the cluster does not serve", func() {
		const (
			missingKubeVirt = "The cluster does not serve KubeVirt VirtualMachines; install KubeVirt to run VM environments"
			missingCDI      = "The cluster does not serve CDI DataVolumes; install CDI to clone VM images"
		)
		cases := []struct {
			mapper meta.RESTMapper
			want   string
		}{
			{mapperFor(false, false), missingKubeVirt},
			{mapperFor(false, true), missingKubeVirt},
			{mapperFor(true, false), missingCDI},
		}
		for _, tc := range cases {
			state := check(tc.mapper)
			Expect(state.ready).To(BeFalse(), tc.want)
			Expect(state.fatal).To(BeFalse(), tc.want)
			Expect(state.reason).To(Equal(reasonPlatformNotReady), tc.want)
			Expect(state.message).To(Equal(tc.want))
		}
	})

	It("reports the missing component on the PlatformReady condition", func() {
		cases := []struct {
			name   string
			mapper meta.RESTMapper
			want   string
		}{
			{"KubeVirt absent", mapperFor(false, true),
				"The cluster does not serve KubeVirt VirtualMachines; install KubeVirt to run VM environments"},
			{"CDI absent", mapperFor(true, false),
				"The cluster does not serve CDI DataVolumes; install CDI to clone VM images"},
		}
		for _, tc := range cases {
			r, _, _ := newLifecycleReconciler()
			r.RESTMapper = tc.mapper
			env := vmTestEnvironment()
			desired := env.DeepCopy()
			_, _, _, _, _, _, handled, err := r.reconcilePlatformStorageAndNetwork(ctx, env, desired,
				nil, nil, nil, r.Config.defaulted(), nil, nil, time.Now())
			Expect(err).NotTo(HaveOccurred(), tc.name)
			Expect(handled).To(BeTrue(), tc.name)

			cond := meta.FindStatusCondition(desired.Status.Conditions, aiv1alpha1.ConditionPlatformReady)
			Expect(cond).NotTo(BeNil(), tc.name)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse), tc.name)
			Expect(cond.Reason).To(Equal(reasonPlatformNotReady), tc.name)
			Expect(cond.Message).To(Equal(tc.want), tc.name)
		}
	})

	It("reports a missing KubeVirt installation, version and storage class", func() {
		mapper := mapperFor(true, true)

		state := check(mapper)
		Expect(state.reason).To(Equal(reasonPlatformNotReady))
		Expect(state.message).To(Equal("KubeVirt is not deployed in kubevirt"))

		noVersion := testKubeVirtInstallation()
		delete(noVersion.Object, statusField)
		state = check(mapper, noVersion, storageClass())
		Expect(state.reason).To(Equal(reasonPlatformNotReady))
		Expect(state.message).To(Equal("KubeVirt has not reported its version yet"))

		old := testKubeVirtInstallation()
		old.Object[statusField] = map[string]any{observedKubeVirtVersionField: "v1.9.1"}
		state = check(mapper, old, storageClass())
		Expect(state.reason).To(Equal(reasonPlatformNotReady))
		Expect(state.message).To(Equal("KubeVirt v1.9.1 is below the required 1.10.0"))

		state = check(mapper, testKubeVirtInstallation())
		Expect(state).To(Equal(vmPlatformState{
			fatal:   true,
			reason:  "StorageUnavailable",
			message: `StorageClass "test-vm-rbd" does not exist`,
		}))
	})

	It("is ready with both kinds, a supported KubeVirt installation and the storage class", func() {
		state := check(mapperFor(true, true), testKubeVirtInstallation(), storageClass())
		Expect(state).To(Equal(vmPlatformState{
			ready:   true,
			reason:  reasonReady,
			message: "The virtualization platform is ready",
		}))
	})
})

var _ = Describe("VMEnvironment minimal loop", func() {
	// The platform the controller expects: the suite creates the storage class
	// and the KubeVirt object; the Gateway is this spec's own.
	It("goes from creation to Running, Ready and an SSH endpoint", func() {
		gateway := &gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: vmTestGatewayName, Namespace: testNamespace},
			Spec: gatewayv1.GatewaySpec{
				GatewayClassName: "test-class",
				Listeners: []gatewayv1.Listener{{
					Name:     DefaultEndpointPortName,
					Port:     gatewayv1.PortNumber(80),
					Protocol: gatewayv1.HTTPProtocolType,
				}},
			},
		}
		Expect(k8sClient.Create(ctx, gateway)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, gateway)
		})
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gateway), gateway)).To(Succeed())
			gateway.Status.Addresses = []gatewayv1.GatewayStatusAddress{{
				Type: ptrTo(gatewayv1.IPAddressType), Value: testGatewayIP,
			}}
			g.Expect(k8sClient.Status().Update(ctx, gateway)).To(Succeed())
		}, 5*time.Second, 100*time.Millisecond).Should(Succeed())

		// The image controller owns the catalogue entry's status, so the spec
		// does not write it: it reports the golden import CDI would run, and
		// waits for the controller to record Ready. A hand-written condition
		// would race the controller, which rewrites Ready=False/Importing on
		// every reconcile for as long as the golden disk is not Succeeded.
		ensureLoopImage()

		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: vmLoopEnvName, Namespace: testNamespace},
			Spec: aiv1alpha1.VMEnvironmentSpec{
				Image:      vmLoopImageName,
				Running:    true,
				Resources:  aiv1alpha1.ResourcesSpec{CPU: "2", Memory: testLoopMemory},
				SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize)},
			},
		}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		DeferCleanup(func() {
			deleteVMEnvironment(vmLoopEnvName)
		})

		// The clone CDI would run: envtest has no importer, so the spec writes
		// the status the importer would.
		ensureVMRootDiskClaim(vmLoopEnvName)
		dv := newDataVolumeObject()
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: testNamespace, Name: vmLoopEnvName + vmRootDiskSuffix,
			}, dv)).To(Succeed())
			dv.Object["status"] = map[string]any{phaseField: dvPhaseSucceeded}
			g.Expect(k8sClient.Status().Update(ctx, dv)).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		vm := newVirtualMachineObject()
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: testNamespace, Name: vmLoopEnvName,
			}, vm)).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(vm.GetOwnerReferences()).To(HaveLen(1))
		Expect(vm.GetOwnerReferences()[0].UID).To(Equal(env.UID))

		// The instance KubeVirt would create once the VM is started.
		vmi := newVMIObject()
		vmi.SetName(vmLoopEnvName)
		vmi.SetNamespace(testNamespace)
		vmi.SetLabels(vmLabels(vmLoopEnvName))
		ownVMI(vmi)
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, vmi))).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vmi), vmi)).To(Succeed())
		// The status is written through the subresource, as KubeVirt does once
		// the guest is up.
		vmi.Object["status"] = map[string]any{
			phaseField: vmiPhaseRunning,
			"nodeName": "test-node",
			conditionsField: []any{
				map[string]any{typeField: vmiConditionReady, statusField: string(metav1.ConditionTrue)},
				map[string]any{typeField: vmiConditionAgentConnected, statusField: string(metav1.ConditionTrue)},
			},
		}
		Expect(k8sClient.Status().Update(ctx, vmi)).To(Succeed())

		Eventually(func(g Gomega) {
			// Stand in for the gateway controller: admit the listener, then the
			// route attached to it, and the console HTTPRoute's parent.
			stampListenerSet(g, vmListenerSetName(env), true, "", "")
			routes := &gatewayv1.TCPRouteList{}
			g.Expect(k8sClient.List(ctx, routes, client.InNamespace(testNamespace),
				client.MatchingLabels{vmEnvironmentLabelKey: vmLoopEnvName})).To(Succeed())
			for i := range routes.Items {
				route := &routes.Items[i]
				wanted := gatewayRouteParents(route.Spec.ParentRefs[0], route.Generation, true, "", "")
				if !routesEqual(route.Status.Parents, wanted) {
					route.Status.Parents = wanted
					g.Expect(k8sClient.Status().Update(ctx, route)).To(Succeed())
				}
			}
			consoleRoutes := &gatewayv1.HTTPRouteList{}
			g.Expect(k8sClient.List(ctx, consoleRoutes, client.InNamespace(testNamespace),
				client.MatchingLabels{vmEnvironmentLabelKey: vmLoopEnvName})).To(Succeed())
			for i := range consoleRoutes.Items {
				route := &consoleRoutes.Items[i]
				wanted := gatewayRouteParents(route.Spec.ParentRefs[0], route.Generation, true, "", "")
				if !routesEqual(route.Status.Parents, wanted) {
					route.Status.Parents = wanted
					g.Expect(k8sClient.Status().Update(ctx, route)).To(Succeed())
				}
			}

			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(got.Status.Phase).NotTo(BeNil())
			g.Expect(got.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseRunning),
				"phase reason %s: %s; conditions: %+v", got.Status.Phase.Reason, got.Status.Phase.Message, got.Status.Conditions)
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionReady)).To(BeTrue())
			platform := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionPlatformReady)
			g.Expect(platform).NotTo(BeNil())
			g.Expect(platform.Status).To(Equal(metav1.ConditionTrue),
				"PlatformReady must clear with the suite's KubeVirt and CDI fixtures: %s: %s", platform.Reason, platform.Message)
			g.Expect(platform.Reason).To(Equal(reasonReady))
			for _, conditionType := range []aiv1alpha1.ConditionType{
				aiv1alpha1.ConditionAccepted, aiv1alpha1.ConditionPlatformReady,
				aiv1alpha1.ConditionAssetsReady, aiv1alpha1.ConditionStorageReady,
				aiv1alpha1.ConditionPodScheduled, aiv1alpha1.ConditionGuestReady,
				aiv1alpha1.ConditionRouteReady, aiv1alpha1.ConditionLiveMigratable,
				aiv1alpha1.ConditionReady,
			} {
				g.Expect(meta.FindStatusCondition(got.Status.Conditions, conditionType)).NotTo(BeNil(),
					conditionType)
			}
			g.Expect(got.Status.Node).To(Equal("test-node"))
			g.Expect(got.Status.SystemDisk).NotTo(BeNil())
			g.Expect(got.Status.SystemDisk.Phase).To(Equal(diskPhaseReady))
			g.Expect(got.Status.Endpoints).To(HaveLen(3))
			g.Expect(got.Status.Endpoints[0].Name).To(Equal(sshPortName))
			g.Expect(strings.HasPrefix(got.Status.Endpoints[0].Address, "ssh://"+vmGuestUser+"@"+testGatewayIP+":")).To(BeTrue())
			g.Expect(got.Status.Endpoints[0].ListenerPort).To(BeNumerically(">=", testL4PortRangeStart))
			consoleBase := testGatewayIP + ":80/dev/" + testNamespace + "/" + vmLoopEnvName + "/console"
			g.Expect(got.Status.Endpoints[1]).To(Equal(aiv1alpha1.Endpoint{
				Name: "vnc", Address: "vnc://" + consoleBase + "/vnc",
			}))
			g.Expect(got.Status.Endpoints[2]).To(Equal(aiv1alpha1.Endpoint{
				Name: "serial", Address: "serial://" + consoleBase + "/serial",
			}))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		// The minted keypair is recorded and its public half reached cloud-init.
		got := &aiv1alpha1.VMEnvironment{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
		Expect(got.Status.SSHClientKeySecret).NotTo(BeNil())
		Expect(got.Status.SSHClientKeySecret.Name).To(Equal(vmLoopEnvName + vmSSHClientKeySuffix))

		// §12.1's transitions reached the event stream. The recorder posts
		// asynchronously, so the list is polled rather than read once.
		Eventually(func(g Gomega) {
			eventList := &eventsv1.EventList{}
			g.Expect(k8sClient.List(ctx, eventList, client.InNamespace(testNamespace))).To(Succeed())
			reasons := make([]string, 0, len(eventList.Items))
			for i := range eventList.Items {
				if eventList.Items[i].Regarding.Name == vmLoopEnvName {
					reasons = append(reasons, eventList.Items[i].Reason)
				}
			}
			g.Expect(reasons).To(ContainElements(
				eventReasonCreated, eventReasonStarted, reasonImported, reasonGuestReady))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("attaches the underlay only once the claim holds an address", func() {
		// The pool the address comes from. It is also what names the guest's
		// effective default route once an underlay exists (§9.3), so the status
		// message is asserted against its gateway.
		pool := &ipamv1alpha1.IPPool{
			ObjectMeta: metav1.ObjectMeta{Name: vmTestUnderlayPool},
			Spec: ipamv1alpha1.IPPoolSpec{
				Range:      ipamv1alpha1.IPRange{Start: vmTestUnderlayAddress, End: vmTestUnderlayAddress},
				Namespaces: []string{testNamespace},
				NADTemplate: &ipamv1alpha1.NADTemplate{
					Subnet: "10.66.3.0/24", Gateway: vmTestUnderlayGateway, Bridge: "br0",
				},
			},
		}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pool))).To(Succeed())
		})

		ensureLoopImage()
		name := vmLoopEnvName + "-underlay"
		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: aiv1alpha1.VMEnvironmentSpec{
				Image:      vmLoopImageName,
				Running:    true,
				Resources:  aiv1alpha1.ResourcesSpec{Memory: testLoopMemory},
				SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize)},
				Network:    &aiv1alpha1.VMNetworkSpec{Underlay: &aiv1alpha1.VMUnderlaySpec{Pool: vmTestUnderlayPool}},
			},
		}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})

		// The clone CDI would run: envtest has no importer, so the spec writes the
		// status the importer would.
		ensureVMRootDiskClaim(name)
		dv := newDataVolumeObject()
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: testNamespace, Name: name + vmRootDiskSuffix,
			}, dv)).To(Succeed())
			dv.Object[statusField] = map[string]any{phaseField: dvPhaseSucceeded}
			g.Expect(k8sClient.Status().Update(ctx, dv)).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		// The claim is the environment's own, named for it, and asks for the NAD
		// the VirtualMachine's second interface will name.
		claim := &ipamv1alpha1.IPClaim{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: testNamespace, Name: name + vmIPClaimSuffix,
			}, claim)).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(claim.Spec.PoolRef).To(Equal(vmTestUnderlayPool))
		Expect(claim.Spec.NAD).To(Equal(name + vmUnderlayNADSuffix))
		Expect(vmOwnedBy(claim, env)).To(BeTrue())

		// Storage is ready and the address is not, which is the window the
		// ordering exists for: a VM rendered here would come up without the
		// interface, because its NAD is minted by the claim that has not bound.
		vm := newVirtualMachineObject()
		Consistently(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: testNamespace, Name: name,
			}, vm))
		}, 2*time.Second, 100*time.Millisecond).Should(BeTrue())

		// The platform condition carries one composed verdict, and a pass stores it
		// only when something about it changed: an address that stays unready renews
		// nothing and writes nothing. A transition time that moved on every pass
		// would be a status write on every pass — and on this controller's watch a
		// status write is another pass.
		var settled time.Time
		Eventually(func(g Gomega) {
			stored := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
			condition := meta.FindStatusCondition(stored.Status.Conditions, aiv1alpha1.ConditionPlatformReady)
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			settled = condition.LastTransitionTime.Time
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		Consistently(func(g Gomega) {
			stored := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
			condition := meta.FindStatusCondition(stored.Status.Conditions, aiv1alpha1.ConditionPlatformReady)
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.LastTransitionTime.Time.Equal(settled)).To(BeTrue(),
				"the platform condition's transition time was renewed: %s", condition.LastTransitionTime)
		}, 2*time.Second, 100*time.Millisecond).Should(Succeed())

		// An annotation on the spec wakes the controller without touching the
		// condition: the pass finds no difference and stores none. A condition
		// composed from two verdicts within the pass would flip the status twice,
		// meta.SetStatusCondition renews the transition time on each flip, and the
		// pass would end by storing a status whose only difference is a timestamp.
		probe := &aiv1alpha1.VMEnvironment{}
		var updateErr error
		for range 3 {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), probe)).To(Succeed())
			probe.SetAnnotations(map[string]string{"e2e.cubestack.io/probe": "one-pass"})
			updateErr = k8sClient.Update(ctx, probe)
			if updateErr == nil || !apierrors.IsConflict(updateErr) {
				break
			}
		}
		Expect(updateErr).NotTo(HaveOccurred())
		Consistently(func(g Gomega) {
			after := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), after)).To(Succeed())
			condition := meta.FindStatusCondition(after.Status.Conditions, aiv1alpha1.ConditionPlatformReady)
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.LastTransitionTime.Time.Equal(settled)).To(BeTrue(),
				"a pass over an unchanged verdict renewed the transition time: %s", condition.LastTransitionTime)
		}, 2*time.Second, 100*time.Millisecond).Should(Succeed())

		// IPAM's half, stood in for: the address, and the verdict that the NAD
		// carrying it exists — Ready=True is the claim's own promise that it does.
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
			claim.Status.AssignedIP = vmTestUnderlayAddress
			meta.SetStatusCondition(&claim.Status.Conditions, metav1.Condition{
				Type: ipamv1alpha1.ConditionReady, Status: metav1.ConditionTrue,
				Reason: ipamv1alpha1.ReasonBound, Message: "address bound",
			})
			g.Expect(k8sClient.Status().Update(ctx, claim)).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, vm)).To(Succeed())
			networks, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "networks")
			g.Expect(networks).To(HaveLen(2))
			multus, _, _ := unstructured.NestedStringMap(networks[1].(map[string]any), "multus")
			g.Expect(multus).To(HaveKeyWithValue("networkName", testNamespace+"/"+name+vmUnderlayNADSuffix))

			// status.ip is the product's own statement of the address, and the
			// gateway the pool decides is where the design puts it.
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(got.Status.IP).To(Equal(vmTestUnderlayAddress))
			platformState := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionPlatformReady)
			g.Expect(platformState).NotTo(BeNil())
			g.Expect(platformState.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(platformState.Message).To(ContainSubstring(vmTestUnderlayGateway))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	// The address gate blocks a start, not a stop: taking a guest down needs no
	// network, and waiting for one would leave an environment the user is done
	// with running. The underlay is attached at creation, so an environment whose
	// address is unavailable while a guest runs got there by losing the address,
	// never by gaining one: the claim is bound, the guest comes up, and the claim
	// then goes back to unready.
	It("stops an environment whose address is not available", func() {
		ensureLoopImage()
		name := vmLoopEnvName + "-underlay-stop"
		env := createVMLoopUnderlayEnvironment(name)
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})
		markVMLoopDiskReady(name)

		// The address, written the way IPAM writes it: no IPAM controller runs in
		// this suite, so the spec puts the claim the environment made into the
		// state a bound one has.
		claim := &ipamv1alpha1.IPClaim{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: testNamespace, Name: name + vmIPClaimSuffix,
			}, claim)).To(Succeed())
			claim.Status.AssignedIP = vmTestUnderlayAddress
			setUnderlayClaimReady(claim, metav1.ConditionTrue, ipamv1alpha1.ReasonBound, "address bound")
			g.Expect(k8sClient.Status().Update(ctx, claim)).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		waitForVMState(name, true)

		// The address is unavailable from here on: the claim holds it while its
		// network is minted again, which Reserved is what IPAM writes. Running with
		// the address unavailable is what the gate is for: nothing is rendered, and
		// the guest keeps the address it already holds (§10.4).
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
			setUnderlayClaimReady(claim, metav1.ConditionFalse, ipamv1alpha1.ReasonReserved,
				"the address is held while the network carrying it is minted again")
			g.Expect(k8sClient.Status().Update(ctx, claim)).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		waitForVMState(name, true)

		requestStop(env)

		// The stop reaches the guest, and the environment is Stopped while
		// PlatformReady still reports the address as what stands in the way.
		waitForVMState(name, false)
		Eventually(func(g Gomega) {
			stored := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
			g.Expect(stored.Status.Phase).NotTo(BeNil())
			g.Expect(stored.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseStopped))
			condition := meta.FindStatusCondition(stored.Status.Conditions, aiv1alpha1.ConditionPlatformReady)
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("reports a failed import with the reason the design names", func() {
		// The design's StorageReady vocabulary is ImportFailed; the disk's own
		// phase token (Failed) stays in status.systemDisk.
		ensureLoopImage()
		name := vmLoopEnvName + "-import-failed"
		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: aiv1alpha1.VMEnvironmentSpec{
				Image:      vmLoopImageName,
				Running:    true,
				Resources:  aiv1alpha1.ResourcesSpec{Memory: testLoopMemory},
				SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize)},
			},
		}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})

		disk := newDataVolumeObject()
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: testNamespace, Name: name + vmRootDiskSuffix,
			}, disk)).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		disk.Object[statusField] = map[string]any{phaseField: cdiPhaseFailed}
		Expect(k8sClient.Status().Update(ctx, disk)).To(Succeed())

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(got.Status.Phase).NotTo(BeNil())
			g.Expect(got.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
			g.Expect(got.Status.Phase.Reason).To(Equal(reasonImportFailed))
			storage := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionStorageReady)
			g.Expect(storage).NotTo(BeNil())
			g.Expect(storage.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(storage.Reason).To(Equal(reasonImportFailed))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("keeps a stopped environment stopped when its system disk cannot be imported", func() {
		// A failed clone blocks a start, but it must not skip a stop: the
		// failure is reported on StorageReady and the environment still
		// reports the phase its lifecycle is in.
		ensureLoopImage()
		name := vmLoopEnvName + "-stop-import-failed"
		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: aiv1alpha1.VMEnvironmentSpec{
				Image:      vmLoopImageName,
				Running:    false,
				Resources:  aiv1alpha1.ResourcesSpec{Memory: testLoopMemory},
				SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize)},
			},
		}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})

		disk := newDataVolumeObject()
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: testNamespace, Name: name + vmRootDiskSuffix,
			}, disk)).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		disk.Object[statusField] = map[string]any{phaseField: cdiPhaseFailed}
		Expect(k8sClient.Status().Update(ctx, disk)).To(Succeed())

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			storage := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionStorageReady)
			g.Expect(storage).NotTo(BeNil())
			g.Expect(storage.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(storage.Reason).To(Equal(reasonImportFailed))
			g.Expect(got.Status.Phase).NotTo(BeNil())
			g.Expect(got.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseStopped))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("withholds the endpoint and reports AuthorizedKeysMissing until the Secret exists", func() {
		// This spec runs alone too, so it arranges the image rather than
		// inheriting it from the spec above.
		ensureLoopImage()
		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: vmLoopEnvName + "-keys", Namespace: testNamespace},
			Spec: aiv1alpha1.VMEnvironmentSpec{
				Image:      vmLoopImageName,
				Running:    true,
				Resources:  aiv1alpha1.ResourcesSpec{Memory: testLoopMemory},
				SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize)},
				SSH: &aiv1alpha1.VMSSHSpec{AuthorizedKeysSecret: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "team-ssh-keys"},
					Key:                  "authorized_keys",
				}},
			},
		}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		DeferCleanup(func() {
			deleteVMEnvironment(vmLoopEnvName + "-keys")
			_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: env.Spec.SSH.AuthorizedKeysSecret.Name, Namespace: testNamespace,
			}})
		})
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(meta.IsStatusConditionFalse(got.Status.Conditions, aiv1alpha1.ConditionAssetsReady)).To(BeTrue())
			cond := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionAssetsReady)
			g.Expect(cond.Reason).To(Equal("AuthorizedKeysMissing"))
			g.Expect(got.Status.Phase).NotTo(BeNil())
			g.Expect(got.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhasePending))
			g.Expect(got.Status.Endpoints).To(BeEmpty())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		// The environment heals once the Secret appears with the named key.
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "team-ssh-keys", Namespace: testNamespace},
			Data:       map[string][]byte{"authorized_keys": []byte("ssh-ed25519 AAAA team")},
		}))).To(Succeed())
		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionAssetsReady)).To(BeTrue())
			g.Expect(got.Status.SSHClientKeySecret).To(BeNil())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("leaves a retained system disk out of the environment's collection", func() {
		ensureLoopImage()
		name := vmLoopEnvName + "-retain"
		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: aiv1alpha1.VMEnvironmentSpec{
				Image:      vmLoopImageName,
				Running:    false,
				Resources:  aiv1alpha1.ResourcesSpec{Memory: testLoopMemory},
				SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize), Retain: true},
			},
		}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})

		disk := newDataVolumeObject()
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: testNamespace, Name: name + vmRootDiskSuffix,
			}, disk)).To(Succeed())
			g.Expect(disk.GetOwnerReferences()).To(BeEmpty())
			g.Expect(disk.GetLabels()).To(HaveKeyWithValue(vmEnvironmentLabelKey, name))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		// The disk carries no owner reference, so the name probe has to accept
		// it as this environment's own rather than call it a conflict. The first
		// reconcile accepted the spec before the disk existed, so the generation
		// is advanced and the assertion waits for a pass that read the disk.
		latest := &aiv1alpha1.VMEnvironment{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), latest)).To(Succeed())
		latest.Spec.SchedulerName = "default-scheduler"
		Expect(k8sClient.Update(ctx, latest)).To(Succeed())
		generation := latest.Generation

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(got.Status.ObservedGeneration).To(Equal(generation))
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionAccepted)).To(BeTrue())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	// A graceful stop is recorded when the instance is observed gone, not when
	// the stop was requested: the record's At is the completion time.
	It("records a graceful stop once the guest goes down and then clears the markers", func() {
		ensureLoopImage()
		name := vmLoopEnvName + "-stop"
		env := createVMLoopEnvironment(name, true)
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})
		markVMLoopDiskReady(name)
		waitForVMState(name, true)
		createVMLoopInstance(name)

		requestStop(env)

		// The stop clock is armed on the VM before the guest goes down. This is
		// the transition the completion below keys on.
		Eventually(func(g Gomega) {
			stored := newVirtualMachineObject()
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, stored)).To(Succeed())
			running, _, _ := unstructured.NestedBool(stored.Object, specField, runningField)
			g.Expect(running).To(BeFalse())
			g.Expect(stored.GetAnnotations()).To(HaveKey(vmStopRequestedAnnotation))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		// The guest shuts down.
		Expect(k8sClient.Delete(ctx, &unstructured.Unstructured{Object: map[string]any{
			apiVersionField: virtualMachineInstanceGVK.GroupVersion().String(),
			kindField:       virtualMachineInstanceGVK.Kind,
			metadataField:   map[string]any{nameField: name, namespaceField: testNamespace},
		}})).To(Succeed())

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(got.Status.LastStop).NotTo(BeNil())
			g.Expect(got.Status.LastStop.Forced).To(BeFalse())
			g.Expect(got.Status.LastStop.Reason).To(Equal("UserRequested"))
			g.Expect(got.Status.Stopping).To(BeFalse())
		}, 20*time.Second, 100*time.Millisecond).Should(Succeed())

		// The markers go only after the stored status carries the record.
		Eventually(func(g Gomega) {
			stored := newVirtualMachineObject()
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, stored)).To(Succeed())
			g.Expect(stored.GetAnnotations()).NotTo(HaveKey(vmStopRequestedAnnotation))
			g.Expect(stored.GetAnnotations()).NotTo(HaveKey(vmStopCompletedAnnotation))
			g.Expect(stored.GetAnnotations()).NotTo(HaveKey(vmStopCompletedOutcomeAnnotation))
			g.Expect(stored.GetAnnotations()).NotTo(HaveKey(vmForceStopRequestedAnnotation))
			g.Expect(stored.GetAnnotations()).NotTo(HaveKey(vmForceStopAcceptedAnnotation))
		}, 20*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	// A stop that a failed status write left recorded only on the VM keeps the
	// completion time that write persisted, rather than taking a new one. The
	// call is made directly so no live pass can clear the marker underneath it.
	It("records the completion time an interrupted stop already persisted", func() {
		env := vmTestEnvironment()
		env.Spec.Running = false
		completed := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
		requested := completed.Add(-2 * time.Minute).Format(time.RFC3339)
		vm := newVirtualMachineWithRoCE(env, false, nil, nil, nil, nil)
		vm.SetAnnotations(map[string]string{
			vmStopRequestedAnnotation:        requested,
			vmStopCompletedAnnotation:        completed.Format(time.RFC3339),
			vmStopCompletedOutcomeAnnotation: vmStopOutcomeGraceful,
			vmStopCompletedForAnnotation:     requested,
		})

		r := &VMEnvironmentReconciler{Scheme: testScheme}
		desired := env.DeepCopy()
		_, recorded, err := r.reconcileStop(ctx, env, desired, vm, nil, false, requested,
			VMEnvironmentControllerConfig{}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(recorded).To(BeTrue())
		Expect(desired.Status.LastStop).NotTo(BeNil())
		Expect(desired.Status.LastStop.At.Time.Equal(completed)).To(BeTrue(),
			"recorded %s, want the persisted completion %s", desired.Status.LastStop.At.Time, completed)
	})

	// A completion is replayed only for the request that produced it: the VM
	// can still carry one from an earlier stop whose markers no pass has cleared
	// when a new stop begins.
	It("does not replay a completion left by an earlier stop", func() {
		earlier := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
		requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
		env, vm := createStopFixture(vmTestEnvName+"-stop-replay", map[string]string{
			vmStopRequestedAnnotation:        requested.Format(time.RFC3339),
			vmStopCompletedAnnotation:        earlier.Format(time.RFC3339),
			vmStopCompletedOutcomeAnnotation: vmStopOutcomeForced,
			vmStopCompletedForAnnotation:     earlier.Add(-time.Minute).Format(time.RFC3339),
		})

		recorder := events.NewFakeRecorder(4)
		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme, Recorder: recorder}
		desired := env.DeepCopy()
		_, recorded, err := r.reconcileStop(ctx, env, desired, vm, nil, false, requested.Format(time.RFC3339),
			VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(recorded).To(BeTrue())
		Expect(desired.Status.LastStop).NotTo(BeNil())
		Expect(desired.Status.LastStop.Forced).To(BeFalse(), "the earlier stop was forced, this one was not")
		Expect(desired.Status.LastStop.Reason).To(Equal("UserRequested"))
		Expect(desired.Status.LastStop.At.Time).To(BeTemporally(">=", requested))
		Expect(recorder.Events).To(BeEmpty(), "the earlier stop's kill is not this stop's")

		stored := newVirtualMachineObject()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), stored)).To(Succeed())
		Expect(stored.GetAnnotations()).To(HaveKeyWithValue(vmStopCompletedForAnnotation, requested.Format(time.RFC3339)))
		Expect(stored.GetAnnotations()).To(HaveKeyWithValue(vmStopCompletedOutcomeAnnotation, vmStopOutcomeGraceful))
	})

	// The guest can go down between the pass that read it and the delete. That
	// is not a kill: nothing was forced, no Warning is raised, and the stop is
	// recorded as the user's own.
	It("does not record a delete that finds the guest already gone as a kill", func() {
		requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second).Format(time.RFC3339)
		env, vm := createStopFixture(vmTestEnvName+"-stop-gone", map[string]string{
			vmStopRequestedAnnotation: requested,
		})

		// The instance the pass observed no longer exists when the delete runs.
		observed := newVMIObject()
		observed.SetName(vm.GetName())
		observed.SetNamespace(testNamespace)
		ownVMI(observed)
		observed.SetUID(types.UID("gone-vmi-uid"))

		recorder := events.NewFakeRecorder(4)
		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme, Recorder: recorder}
		desired := env.DeepCopy()
		returned, recorded, err := r.reconcileStop(ctx, env, desired, vm, observed, false, requested,
			VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(recorded).To(BeTrue())
		Expect(returned).To(BeNil(), "the instance is gone")
		Expect(desired.Status.LastStop).NotTo(BeNil())
		Expect(desired.Status.LastStop.Forced).To(BeFalse())
		Expect(desired.Status.LastStop.Reason).To(Equal("UserRequested"))
		Expect(recorder.Events).To(BeEmpty(), "a guest that stopped itself was not killed")

		// The outcome is persisted with the completion time, so a retry after a
		// failed status write cannot turn this stop into a forced one.
		stored := newVirtualMachineObject()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), stored)).To(Succeed())
		Expect(stored.GetAnnotations()).To(HaveKeyWithValue(vmStopCompletedOutcomeAnnotation, vmStopOutcomeGraceful))
	})

	// A force accepted by an earlier pass stays a kill even if this pass's
	// delete finds the instance gone: finalization completed between the read
	// and the delete.
	It("keeps an earlier accepted force a kill when the instance is gone", func() {
		requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second).Format(time.RFC3339)
		env, vm := createStopFixture(vmTestEnvName+"-stop-accepted", map[string]string{
			vmStopRequestedAnnotation:      requested,
			vmForceStopRequestedAnnotation: requested,
			vmForceStopAcceptedAnnotation:  requested,
		})

		// The instance this pass observed no longer exists when the delete runs.
		observed := newVMIObject()
		observed.SetName(vm.GetName())
		observed.SetNamespace(testNamespace)
		ownVMI(observed)
		observed.SetUID(types.UID("finalized-vmi-uid"))

		recorder := events.NewFakeRecorder(4)
		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme, Recorder: recorder}
		desired := env.DeepCopy()
		returned, recorded, err := r.reconcileStop(ctx, env, desired, vm, observed, false, requested,
			VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(recorded).To(BeTrue())
		Expect(returned).To(BeNil())
		Expect(desired.Status.LastStop).NotTo(BeNil())
		Expect(desired.Status.LastStop.Forced).To(BeTrue())
		Expect(desired.Status.LastStop.Reason).To(Equal("Forced"))
		Expect(recorder.Events).To(HaveLen(1))
	})

	// An intent whose acceptance was never recorded is not a kill: the guest
	// may have gone down on its own, and the record says the outcome is
	// unknown rather than claiming either.
	It("records an unconfirmed force as such, without a Warning", func() {
		requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second).Format(time.RFC3339)
		env, vm := createStopFixture(vmTestEnvName+"-stop-unconfirmed", map[string]string{
			vmStopRequestedAnnotation:      requested,
			vmForceStopRequestedAnnotation: requested,
		})

		recorder := events.NewFakeRecorder(4)
		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme, Recorder: recorder}
		desired := env.DeepCopy()
		_, recorded, err := r.reconcileStop(ctx, env, desired, vm, nil, false, requested,
			VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(recorded).To(BeTrue())
		Expect(desired.Status.LastStop).NotTo(BeNil())
		Expect(desired.Status.LastStop.Forced).To(BeFalse())
		Expect(desired.Status.LastStop.Reason).To(Equal("ForceUnconfirmed"))
		Expect(recorder.Events).To(BeEmpty())

		stored := newVirtualMachineObject()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), stored)).To(Succeed())
		Expect(stored.GetAnnotations()).To(HaveKeyWithValue(vmStopCompletedOutcomeAnnotation, vmStopOutcomeUnconfirmed))
	})

	// The warning belongs to the recorded stop and is raised once: a retry
	// after a failed status write reads the persisted outcome and stays quiet.
	It("warns once when a kill is recorded and not again on a retry", func() {
		requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second).Format(time.RFC3339)
		env, vm := createStopFixture(vmTestEnvName+"-stop-warn", map[string]string{
			vmStopRequestedAnnotation:      requested,
			vmForceStopRequestedAnnotation: requested,
			vmForceStopAcceptedAnnotation:  requested,
		})

		recorder := events.NewFakeRecorder(4)
		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme, Recorder: recorder}
		desired := env.DeepCopy()
		_, recorded, err := r.reconcileStop(ctx, env, desired, vm, nil, false, requested,
			VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(recorded).To(BeTrue())
		Expect(desired.Status.LastStop).NotTo(BeNil())
		Expect(desired.Status.LastStop.Forced).To(BeTrue())
		Expect(desired.Status.LastStop.Reason).To(Equal("Forced"))
		Expect(recorder.Events).To(HaveLen(1))
		Expect(<-recorder.Events).To(ContainSubstring("did not stop within"))

		// A retry the failed status write causes starts from a status without
		// the record; the completion is already persisted, so it is re-recorded
		// silently.
		stored := newVirtualMachineObject()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), stored)).To(Succeed())
		retry := env.DeepCopy()
		_, recorded, err = r.reconcileStop(ctx, env, retry, stored, nil, false, requested,
			VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(recorded).To(BeTrue())
		Expect(retry.Status.LastStop).NotTo(BeNil())
		Expect(retry.Status.LastStop.Forced).To(BeTrue())
		Expect(recorder.Events).To(BeEmpty(), "a retry re-records the stop without warning")
	})

	// The stop half of a restart ends in the pass that already starts the guest
	// again, so its completion is reported here instead of by the stop record.
	It("warns for the kill that ends the stop half of a restart", func() {
		requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second).Format(time.RFC3339)
		env := vmTestEnvironment()
		env.Spec.Running = true
		env.Name = vmTestEnvName + "-restart-kill"
		vm := newVirtualMachineWithRoCE(env, false, nil, nil, nil, nil)
		vm.SetAnnotations(map[string]string{
			vmForceStopRequestedAnnotation: requested,
			vmForceStopAcceptedAnnotation:  requested,
		})
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, vm)
		})
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), vm)).To(Succeed())

		recorder := events.NewFakeRecorder(4)
		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme, Recorder: recorder}
		_, recorded, err := r.reconcileStop(ctx, env, env.DeepCopy(), vm, nil, true, "",
			VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(recorded).To(BeTrue())
		Expect(recorder.Events).To(HaveLen(1))
		Expect(<-recorder.Events).To(ContainSubstring("did not stop within"))

		// The persisted completion is the one-shot guard: the retry the clear
		// requeues stays silent.
		stored := newVirtualMachineObject()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), stored)).To(Succeed())
		_, recorded, err = r.reconcileStop(ctx, env, env.DeepCopy(), stored, nil, true, "",
			VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(recorded).To(BeFalse())
		Expect(recorder.Events).To(BeEmpty())
	})

	// A delete is never issued while the VM that records the stop is missing:
	// the next pass recreates it, and the guest is then stopped with the
	// record in place.
	It("refuses the force delete when the VM that records it is gone", func() {
		requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second).Format(time.RFC3339)
		env := vmTestEnvironment()
		env.Spec.Running = false
		env.Name = vmTestEnvName + "-stop-no-record"

		observed := newVMIObject()
		observed.SetName(env.Name)
		observed.SetNamespace(testNamespace)
		ownVMI(observed)
		Expect(k8sClient.Create(ctx, observed)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, observed)
		})

		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme}
		_, _, err := r.reconcileStop(ctx, env, env.DeepCopy(), nil, observed, false, requested,
			VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}, time.Now())
		Expect(err).To(MatchError(errVMForceStopUnrecorded))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(observed), newVMIObject())).To(Succeed())
	})

	// The force is recorded before it is issued. When that write fails there is
	// no record to lose: the delete is not attempted, and the guest is left for
	// the next pass.
	It("leaves the guest alive when the force cannot be recorded", func() {
		requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second).Format(time.RFC3339)
		env, vm := createStopFixture(vmTestEnvName+"-stop-unrecorded", map[string]string{
			vmStopRequestedAnnotation: requested,
		})

		observed := newVMIObject()
		observed.SetName(vm.GetName())
		observed.SetNamespace(testNamespace)
		ownVMI(observed)
		Expect(k8sClient.Create(ctx, observed)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, observed)
		})
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(observed), observed)).To(Succeed())

		r := &VMEnvironmentReconciler{
			Client: failingUpdateClient{Client: k8sClient, err: errors.New("the record write failed")},
			Scheme: testScheme,
		}
		_, _, err := r.reconcileStop(ctx, env, env.DeepCopy(), vm, observed, false, requested,
			VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}, time.Now())
		Expect(err).To(MatchError(ContainSubstring("the record write failed")))

		// The record is the precondition for the delete.
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(observed), newVMIObject())).To(Succeed())
		stored := newVirtualMachineObject()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), stored)).To(Succeed())
		Expect(stored.GetAnnotations()).NotTo(HaveKey(vmForceStopRequestedAnnotation))
	})

	// The acceptance is written against a freshly read VM: a status update
	// between the intent write and the delete's return is ordinary, and must
	// not cost the stop its record.
	It("records the acceptance after the VM changed under it", func() {
		requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second).Format(time.RFC3339)
		env, vm := createStopFixture(vmTestEnvName+"-stop-accept-race", map[string]string{
			vmStopRequestedAnnotation:      requested,
			vmForceStopRequestedAnnotation: requested,
		})
		stale := vm.DeepCopy()

		// A status update lands while the delete is in flight.
		vm.SetLabels(map[string]string{"example.com/observed": "while-deleting"})
		Expect(k8sClient.Update(ctx, vm)).To(Succeed())

		observed := newVMIObject()
		observed.SetName(vm.GetName())
		observed.SetNamespace(testNamespace)
		ownVMI(observed)
		Expect(k8sClient.Create(ctx, observed)).To(Succeed())

		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme}
		_, _, err := r.reconcileStop(ctx, env, env.DeepCopy(), stale, observed, false, requested,
			VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}, time.Now())
		Expect(err).NotTo(HaveOccurred())

		stored := newVirtualMachineObject()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), stored)).To(Succeed())
		Expect(stored.GetAnnotations()).To(HaveKeyWithValue(vmForceStopAcceptedAnnotation, requested))
	})

	// The evidence of a kill belongs to the VM the intent is on. A replacement
	// carries the same name but a different UID, and does not inherit it.
	It("does not attach the acceptance to a replacement VM", func() {
		requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second).Format(time.RFC3339)
		env, vm := createStopFixture(vmTestEnvName+"-stop-accept-replaced", map[string]string{
			vmStopRequestedAnnotation:      requested,
			vmForceStopRequestedAnnotation: requested,
		})
		replaced := vm.DeepCopy()
		replaced.SetUID(types.UID("replaced-vm-uid"))

		observed := newVMIObject()
		observed.SetName(vm.GetName())
		observed.SetNamespace(testNamespace)
		ownVMI(observed)
		Expect(k8sClient.Create(ctx, observed)).To(Succeed())

		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme}
		_, _, err := r.reconcileStop(ctx, env, env.DeepCopy(), replaced, observed, false, requested,
			VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}, time.Now())
		Expect(err).NotTo(HaveOccurred())

		stored := newVirtualMachineObject()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), stored)).To(Succeed())
		Expect(stored.GetAnnotations()).NotTo(HaveKey(vmForceStopAcceptedAnnotation))
	})

	// The completion is dated when the instance is observed gone, not when the
	// pass began: a long pass can start before the stop was even requested.
	It("dates a completion after the instance was observed gone", func() {
		requested := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
		env, vm := createStopFixture(vmTestEnvName+"-stop-late", map[string]string{
			vmStopRequestedAnnotation: requested.Format(time.RFC3339),
		})
		before := time.Now().Truncate(time.Second)

		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme}
		desired := env.DeepCopy()
		// The pass began ten minutes before the stop was requested.
		_, recorded, err := r.reconcileStop(ctx, env, desired, vm, nil, false, requested.Format(time.RFC3339),
			VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}, requested.Add(-10*time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(recorded).To(BeTrue())
		Expect(desired.Status.LastStop).NotTo(BeNil())
		Expect(desired.Status.LastStop.At.Time).To(BeTemporally(">=", before),
			"recorded %s, want a time taken after the observation", desired.Status.LastStop.At.Time)
	})

	// The request bounds the completion from below, so a clock that reads
	// earlier than the request cannot date the stop before the ask.
	It("never dates a completion before the stop request", func() {
		requested := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
		env, vm := createStopFixture(vmTestEnvName+"-stop-future", map[string]string{
			vmStopRequestedAnnotation: requested.Format(time.RFC3339),
		})

		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme}
		desired := env.DeepCopy()
		_, recorded, err := r.reconcileStop(ctx, env, desired, vm, nil, false, requested.Format(time.RFC3339),
			VMEnvironmentControllerConfig{StopGrace: testVMStopGrace}, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(recorded).To(BeTrue())
		Expect(desired.Status.LastStop).NotTo(BeNil())
		Expect(desired.Status.LastStop.At.Time).To(BeTemporally("==", requested))
	})

	// A guest that ignores the stop past the grace window is killed, and the
	// record says so.
	It("force-stops a guest that ignores the stop and records the kill", func() {
		ensureLoopImage()
		name := vmLoopEnvName + "-forced"
		env := createVMLoopEnvironment(name, true)
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})
		markVMLoopDiskReady(name)
		waitForVMState(name, true)
		createVMLoopInstance(name)

		requestStop(env)

		// Only the controller deletes the instance: the guest ignores the stop.
		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, newVMIObject())
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}, 25*time.Second, 200*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(got.Status.LastStop).NotTo(BeNil())
			g.Expect(got.Status.LastStop.Forced).To(BeTrue())
			g.Expect(got.Status.LastStop.Reason).To(Equal("Forced"))
		}, 20*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	// An instance another workload owns is never deleted, however long the stop
	// waits: the name alone does not make it this environment's guest.
	It("refuses to force-stop an instance it does not control", func() {
		foreign := newVMIObject()
		foreign.SetName(vmLoopEnvName + "-foreign-guest")
		foreign.SetNamespace(testNamespace)
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, foreign)
		})
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), foreign)).To(Succeed())

		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme}
		_, err := r.forceStopVMI(ctx, foreign)
		Expect(err).To(MatchError(ContainSubstring("not controlled by this environment's VirtualMachine")))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), newVMIObject())).To(Succeed())
	})

	// The preflight refuses the environment outright rather than stopping a
	// guest another workload started.
	It("reports a same-name instance another workload owns as a name conflict", func() {
		env := vmTestEnvironment()
		env.Name = vmLoopEnvName + "-vmi-conflict"
		foreign := newVMIObject()
		foreign.SetName(env.Name)
		foreign.SetNamespace(testNamespace)
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, foreign)
		})

		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme}
		var conflict vmNameConflict
		Expect(nameConflictOf(r.checkNameConflicts(ctx, env, nil), &conflict)).To(BeTrue())
		Expect(conflict.kind).To(Equal("VirtualMachineInstance"))
		Expect(conflict.name).To(Equal(env.Name))
	})

	// A claim under the derived name is only this environment's while the
	// DataVolume that made it is there to match; cloning over it otherwise
	// would bind whatever data it holds.
	It("reports a same-name system disk claim no DataVolume backs as a name conflict", func() {
		env := vmTestEnvironment()
		env.Name = vmLoopEnvName + "-claim-conflict"
		claim := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmRootDiskName(env), Namespace: testNamespace, Labels: vmLabels(env.Name),
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
				VolumeMode:       ptrTo(corev1.PersistentVolumeBlock),
				StorageClassName: ptrTo(testVMDiskStorageClass),
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(vmTestDiskSize)},
				},
			},
		}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, claim))).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, claim)
		})

		r := &VMEnvironmentReconciler{Client: k8sClient, Scheme: testScheme}
		var conflict vmNameConflict
		Expect(nameConflictOf(r.checkNameConflicts(ctx, env, nil), &conflict)).To(BeTrue())
		Expect(conflict.kind).To(Equal("PersistentVolumeClaim"))
		Expect(conflict.name).To(Equal(vmRootDiskName(env)))
	})

	// A data-disk claim is adopted by reference, so the conflict check must see
	// it as it is: a cache that has not yet observed a newly appeared foreign
	// claim would let the pass add this environment's reference to it.
	It("checks a data-disk claim through the API reader, not the cache", func() {
		env := vmTestEnvironment()
		env.Name = vmLoopEnvName + "-data-claim-cache"
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			vmTestDataDisk(vmTestDataDiskName, vmTestQuantity(vmTestDataDiskSize)),
		}
		claim := vmTestBoundClaim(vmDataDiskPVCName(env, vmTestDataDiskName), env.Namespace, vmTestDataDiskSize, vmTestDataDiskSize)
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, claim))).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, claim)
		})

		// An empty cached client is a cache that has not observed the claim; the
		// API reader is the one that has it.
		r, _, _ := newLifecycleReconciler()
		r.APIReader = k8sClient
		var conflict vmNameConflict
		Expect(nameConflictOf(r.checkNameConflicts(ctx, env, nil), &conflict)).To(BeTrue())
		Expect(conflict.kind).To(Equal("PersistentVolumeClaim"))
		Expect(conflict.name).To(Equal(vmDataDiskPVCName(env, vmTestDataDiskName)))
	})

	It("reuses only a retained data-disk claim with the role label", func() {
		env := vmTestEnvironment()
		env.Name = vmLoopEnvName + "-retained-data-probe"
		env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
			vmTestDataDisk(vmTestDataDiskName, vmTestQuantity(vmTestDataDiskSize)),
		}
		claim := vmTestOwnedClaim(env, vmDataDiskPVCName(env, vmTestDataDiskName))
		claim.Annotations = map[string]string{vmRetainAnnotation: vmTestRetainedValue}
		claim.OwnerReferences = nil
		delete(claim.Labels, vmDiskRoleLabelKey)
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, claim))).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, claim) })

		r := &VMEnvironmentReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: testScheme}
		var conflict vmNameConflict
		Expect(nameConflictOf(r.checkNameConflicts(ctx, env, nil), &conflict)).To(BeTrue())
		Expect(conflict.kind).To(Equal(persistentVolumeClaimKind))

		claim.Labels[vmDiskRoleLabelKey] = vmDataDiskRoleValue
		Expect(k8sClient.Update(ctx, claim)).To(Succeed())
		Expect(nameConflictOf(r.checkNameConflicts(ctx, env, nil), &conflict)).To(BeFalse())
	})

	// The message has to name that Secret; reading the (absent) selector would
	// take the reconcile down before it could report anything.
	DescribeTable("reports the minted key Secret when it holds no public key",
		func(name string, ssh *aiv1alpha1.VMSSHSpec) {
			ensureLoopImage()
			env := &aiv1alpha1.VMEnvironment{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
				Spec: aiv1alpha1.VMEnvironmentSpec{
					Image:      vmLoopImageName,
					Running:    true,
					Resources:  aiv1alpha1.ResourcesSpec{Memory: testLoopMemory},
					SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize)},
					SSH:        ssh,
				},
			}
			Expect(k8sClient.Create(ctx, env)).To(Succeed())
			DeferCleanup(func() {
				deleteVMEnvironment(name)
			})

			// envtest runs no importer, so the spec writes the clone's outcome.
			ensureVMRootDiskClaim(name)
			disk := newDataVolumeObject()
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{
					Namespace: testNamespace, Name: name + vmRootDiskSuffix,
				}, disk)).To(Succeed())
				disk.Object[statusField] = map[string]any{phaseField: dvPhaseSucceeded}
				g.Expect(k8sClient.Status().Update(ctx, disk)).To(Succeed())
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

			// The controller mints the pair; stripping its public half is the
			// state this spec is about.
			secretName := name + vmSSHClientKeySuffix
			Eventually(func(g Gomega) {
				var secret corev1.Secret
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: secretName}, &secret)).To(Succeed())
				delete(secret.Data, sshClientPubKeyKey)
				g.Expect(k8sClient.Update(ctx, &secret)).To(Succeed())
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.VMEnvironment{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
				condition := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionAssetsReady)
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.Reason).To(Equal("AuthorizedKeysMissing"))
				g.Expect(condition.Message).To(ContainSubstring(secretName))
				g.Expect(condition.Message).To(ContainSubstring(sshClientPubKeyKey))
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		},
		Entry("with spec.ssh omitted", vmLoopEnvName+"-minted", nil),
		Entry("with spec.ssh but no authorizedKeysSecret", vmLoopEnvName+"-minted-ssh", &aiv1alpha1.VMSSHSpec{}),
	)

	// The gate's order is observable: a stopped environment stays Stopped
	// whatever its spec says, and Accepted still carries the finding so the
	// user can act on it.
	DescribeTable("records a spec finding without overriding the phase the spec asks for",
		func(name string, running bool, wantPhase aiv1alpha1.VMPhaseName) {
			env := &aiv1alpha1.VMEnvironment{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
				Spec: aiv1alpha1.VMEnvironmentSpec{
					Image:      vmNotInCatalogue,
					Running:    running,
					Resources:  aiv1alpha1.ResourcesSpec{Memory: testLoopMemory},
					SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize)},
				},
			}
			Expect(k8sClient.Create(ctx, env)).To(Succeed())
			DeferCleanup(func() {
				deleteVMEnvironment(name)
			})

			Eventually(func(g Gomega) {
				got := &aiv1alpha1.VMEnvironment{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
				accepted := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionAccepted)
				g.Expect(accepted).NotTo(BeNil())
				g.Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(accepted.Reason).To(Equal(reasonImageNotAllowed))
				g.Expect(got.Status.Phase).NotTo(BeNil())
				g.Expect(got.Status.Phase.Name).To(Equal(wantPhase))
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		},
		Entry("a stopped environment stays Stopped", vmLoopEnvName+"-stopped-finding", false, aiv1alpha1.VMPhaseStopped),
		Entry("a running environment fails", vmLoopEnvName+"-running-finding", true, aiv1alpha1.VMPhaseFailed),
	)

	// A Stopped event needs a guest behind it. A refused spec never rendered a
	// VM, so the stop that follows is not a stop of anything.
	It("does not announce a stop for a spec that never created a guest", func() {
		name := vmLoopEnvName + "-never-created"
		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: aiv1alpha1.VMEnvironmentSpec{
				Image:      vmNotInCatalogue,
				Running:    true,
				Resources:  aiv1alpha1.ResourcesSpec{Memory: testLoopMemory},
				SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize)},
			},
		}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(got.Status.Phase).NotTo(BeNil())
			g.Expect(got.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		requestStop(env)

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(got.Status.Phase).NotTo(BeNil())
			g.Expect(got.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseStopped))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		// Events are delivered asynchronously: give the recorder time to publish
		// anything it emitted before asserting silence.
		Consistently(func() []eventsv1.Event {
			return listVMEvents(name, eventReasonStopped)
		}, 2*time.Second, 200*time.Millisecond).Should(BeEmpty())
	})

	// A finding outranks a conflict: it is what the user has to fix, and the
	// conflict may clear once the environment is corrected.
	It("reports a spec finding ahead of a name conflict", func() {
		name := vmLoopEnvName + "-finding-conflict"
		foreign := newVMIObject()
		foreign.SetName(name)
		foreign.SetNamespace(testNamespace)
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, foreign)
		})

		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: aiv1alpha1.VMEnvironmentSpec{
				Image:      vmNotInCatalogue,
				Running:    true,
				Resources:  aiv1alpha1.ResourcesSpec{Memory: testLoopMemory},
				SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize)},
			},
		}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			accepted := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionAccepted)
			g.Expect(accepted).NotTo(BeNil())
			g.Expect(accepted.Reason).To(Equal(reasonImageNotAllowed), "message: %s", accepted.Message)
			g.Expect(got.Status.Phase).NotTo(BeNil())
			g.Expect(got.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseFailed))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	// A stop must reach the environment's own guest even while a conflict keeps
	// the pass from reaching the lifecycle. The status already says Stopped, so
	// leaving the guest up would make the record a lie.
	It("stops the environment's own guest when a stop meets a name conflict", func() {
		ensureLoopImage()
		name := vmLoopEnvName + "-stopped-conflict"
		env := createVMLoopEnvironment(name, true)
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})
		markVMLoopDiskReady(name)
		waitForVMState(name, true)

		// Another workload starts an instance under the environment's name after
		// this environment's guest is already up.
		foreign := newVMIObject()
		foreign.SetName(name)
		foreign.SetNamespace(testNamespace)
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, foreign)
		})

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			accepted := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionAccepted)
			g.Expect(accepted).NotTo(BeNil())
			g.Expect(accepted.Reason).To(Equal("NameConflict"))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		requestStop(env)

		// The environment's own record is stopped; the conflicting instance is
		// another workload's and is left alone.
		waitForVMState(name, false)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), newVMIObject())).To(Succeed())
	})

	// The launcher pod is identified by its label and its controller reference,
	// not by its name alone: a pod left behind by another instance must not be
	// read as this guest's.
	It("finds the instance's own virt-launcher pod", func() {
		env := vmTestEnvironment()
		vmi := newVMIObject()
		vmi.SetName("launcher-vm")
		vmi.SetUID(types.UID("launcher-vm-uid"))

		launcherPod := func(name string, ownerUID types.UID, labels map[string]string) *corev1.Pod {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: name, Namespace: testNamespace, Labels: labels,
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: virtualMachineInstanceGVK.GroupVersion().String(),
						Kind:       virtualMachineInstanceGVK.Kind,
						Name:       vmi.GetName(),
						UID:        ownerUID,
						Controller: ptrTo(true),
					}},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: launcherContainerName, Image: "test"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			DeferCleanup(func() {
				_ = client.IgnoreNotFound(k8sClient.Delete(ctx, pod))
			})
			return pod
		}

		labels := map[string]string{virtLauncherLabel: virtLauncherLabelValue}
		foreign := launcherPod("virt-launcher-launcher-vm-old", types.UID("another-vmi-uid"), labels)
		owed := launcherPod("virt-launcher-launcher-vm-new", vmi.GetUID(), labels)
		// An ownerless pod whose name sorts ahead of the owed one: the name
		// prefix alone must not identify it, or the lookup would read another
		// launcher's state as this guest's.
		stray := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "virt-launcher-launcher-vm-a-stray", Namespace: testNamespace, Labels: labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: launcherContainerName, Image: "test"}}},
		}
		Expect(k8sClient.Create(ctx, stray)).To(Succeed())
		DeferCleanup(func() {
			_ = client.IgnoreNotFound(k8sClient.Delete(ctx, stray))
		})

		r := &VMEnvironmentReconciler{Client: k8sClient}
		pods, err := r.vmLauncherPods(ctx, env, vmi)
		Expect(err).NotTo(HaveOccurred())
		Expect(pods).To(HaveLen(1), "only the pod owned by this instance is a launcher")
		Expect(pods[0].Name).To(Equal(owed.Name), "the pod owned by another instance is %s", foreign.Name)
		Expect(vmEnqueueForLauncherPod(ctx, stray)).To(BeEmpty(),
			"a launcher without KubeVirt's controller reference maps to no environment")

		fault, err := r.vmLauncherFaultState(ctx, env, vmi)
		Expect(err).NotTo(HaveOccurred())
		Expect(fault).To(BeNil(), "a pod with no container status is not a fault")

		pods, err = r.vmLauncherPods(ctx, env, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(pods).To(BeEmpty(), "no instance, no launcher")

		// The watch maps a launcher pod back through the instance's controller
		// reference; any other pod is not this controller's concern.
		requests := vmEnqueueForLauncherPod(ctx, owed)
		Expect(requests).To(HaveLen(1))
		Expect(requests[0].NamespacedName).To(Equal(types.NamespacedName{
			Namespace: testNamespace, Name: vmi.GetName()}))
		Expect(vmEnqueueForLauncherPod(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: testNamespace},
		})).To(BeEmpty())
	})

	// A conflict is not permanent: the pass that reports it creates and deletes
	// nothing, so removing the conflicting object is all it takes to heal.
	It("heals a name conflict once the conflicting object is gone", func() {
		ensureLoopImage()
		name := vmLoopEnvName + "-conflict-heal"
		foreign := newVMIObject()
		foreign.SetName(name)
		foreign.SetNamespace(testNamespace)
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, foreign)
		})

		env := createVMLoopEnvironment(name, false)
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			accepted := meta.FindStatusCondition(got.Status.Conditions, aiv1alpha1.ConditionAccepted)
			g.Expect(accepted).NotTo(BeNil())
			g.Expect(accepted.Reason).To(Equal("NameConflict"))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, newVirtualMachineObject())).
			ToNot(Succeed(), "a conflicted pass renders no VM")

		Expect(k8sClient.Delete(ctx, foreign)).To(Succeed())
		// Advance the generation so the assertion waits for a pass that ran after
		// the deletion: the foreign instance carried no label the watch maps back.
		latest := &aiv1alpha1.VMEnvironment{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), latest)).To(Succeed())
		latest.Labels = map[string]string{"test-case": "healed"}
		Expect(k8sClient.Update(ctx, latest)).To(Succeed())

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionAccepted)).To(BeTrue())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("deletes the environment, its derived objects and a non-retained disk", func() {
		ensureLoopImage()
		name := vmLoopEnvName + "-delete"
		env := createVMLoopEnvironment(name, false)
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})
		markVMLoopDiskReady(name)

		disk := newDataVolumeObject()
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name + vmRootDiskSuffix}, disk)).To(Succeed())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		Expect(k8sClient.Delete(ctx, env)).To(Succeed())
		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(env), &aiv1alpha1.VMEnvironment{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the finalizer holds the object until cleanup is done")
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: testNamespace, Name: name + vmRootDiskSuffix}, newDataVolumeObject()))).To(BeTrue())
			// The claim's delete is requested; its removal is then the PVC
			// protection controller's to finish, and envtest runs none.
			claim := &corev1.PersistentVolumeClaim{}
			err := k8sClient.Get(ctx, client.ObjectKey{
				Namespace: testNamespace, Name: name + vmRootDiskSuffix}, claim)
			g.Expect(apierrors.IsNotFound(err) || claim.DeletionTimestamp != nil).To(BeTrue(),
				"the claim is deleted or deleting: err=%v deletionTimestamp=%v", err, claim.DeletionTimestamp)
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{
				Namespace: testNamespace, Name: vmCloudInitSecretName(env)}, &corev1.Secret{}))).To(BeTrue())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("keeps a retained disk and adopts it when the name is reused", func() {
		ensureLoopImage()
		name := vmLoopEnvName + "-reuse"
		env := &aiv1alpha1.VMEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: aiv1alpha1.VMEnvironmentSpec{
				Image:      vmLoopImageName,
				Running:    false,
				Resources:  aiv1alpha1.ResourcesSpec{Memory: testLoopMemory},
				SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize), Retain: true},
			},
		}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		DeferCleanup(func() {
			deleteVMEnvironment(name)
		})
		markVMLoopDiskReady(name)

		disk := newDataVolumeObject()
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name + vmRootDiskSuffix}, disk)).To(Succeed())
			g.Expect(disk.GetLabels()).To(HaveKeyWithValue(vmDiskRoleLabelKey, vmSystemDiskRoleValue))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		uid := disk.GetUID()

		Expect(k8sClient.Delete(ctx, env)).To(Succeed())
		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(env), &aiv1alpha1.VMEnvironment{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(disk), newDataVolumeObject())).To(Succeed(),
			"a retained disk outlives the environment")

		rebuilt := env.DeepCopy()
		rebuilt.ResourceVersion = ""
		rebuilt.UID = ""
		rebuilt.DeletionTimestamp = nil
		rebuilt.Finalizers = nil
		Expect(k8sClient.Create(ctx, rebuilt)).To(Succeed())

		Eventually(func(g Gomega) {
			got := &aiv1alpha1.VMEnvironment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rebuilt), got)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, aiv1alpha1.ConditionAccepted)).To(BeTrue())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		adopted := newDataVolumeObject()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(disk), adopted)).To(Succeed())
		Expect(adopted.GetUID()).To(Equal(uid), "the retained disk is adopted, not cloned again")
	})
})

// createStopFixture installs the VM record a stop annotates. The environment is
// kept in memory and in the stopped state: these specs drive reconcileStop
// directly, so no live pass can race the record they assert on.
func createStopFixture(name string, annotations map[string]string) (*aiv1alpha1.VMEnvironment, *unstructured.Unstructured) {
	env := vmTestEnvironment()
	env.Name = name
	env.Spec.Running = false
	vm := newVirtualMachineWithRoCE(env, false, nil, nil, nil, nil)
	vm.SetAnnotations(annotations)
	Expect(k8sClient.Create(ctx, vm)).To(Succeed())
	DeferCleanup(func() {
		_ = k8sClient.Delete(ctx, vm)
	})
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), vm)).To(Succeed())
	return env, vm
}

// failingUpdateClient refuses every Update, standing in for the API error that
// would otherwise be raised by a conflicted write.
type failingUpdateClient struct {
	client.Client
	err error
}

func (c failingUpdateClient) Update(context.Context, client.Object, ...client.UpdateOption) error {
	return c.err
}

// vmLoopEnvSpec is the loop environment's spec: the smallest environment the
// controller provisions a guest for. network is the underlay it is created with,
// if any.
func vmLoopEnvSpec(running bool, network *aiv1alpha1.VMNetworkSpec) aiv1alpha1.VMEnvironmentSpec {
	return aiv1alpha1.VMEnvironmentSpec{
		Image:      vmLoopImageName,
		Running:    running,
		Resources:  aiv1alpha1.ResourcesSpec{Memory: testLoopMemory},
		SystemDisk: aiv1alpha1.VMSystemDisk{Size: resource.MustParse(vmTestDiskSize)},
		Network:    network,
	}
}

// createVMLoopEnvironment creates an environment of the minimal-loop image in
// the running state the caller asks for.
func createVMLoopEnvironment(name string, running bool) *aiv1alpha1.VMEnvironment {
	env := &aiv1alpha1.VMEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec:       vmLoopEnvSpec(running, nil),
	}
	Expect(k8sClient.Create(ctx, env)).To(Succeed())
	return env
}

// createVMLoopUnderlayEnvironment is the same environment with an underlay
// already attached. The underlay is fixed at creation (the CRD's CEL rule), so an
// environment that is to carry a layer-2 address has to be created with one; it
// cannot be attached to a running environment later.
func createVMLoopUnderlayEnvironment(name string) *aiv1alpha1.VMEnvironment {
	env := &aiv1alpha1.VMEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec: vmLoopEnvSpec(true, &aiv1alpha1.VMNetworkSpec{
			Underlay: &aiv1alpha1.VMUnderlaySpec{Pool: vmTestUnderlayPool},
		}),
	}
	Expect(k8sClient.Create(ctx, env)).To(Succeed())
	return env
}

// ensureVMRootDiskClaim creates the claim the CDI clone would leave beside a
// Succeeded DataVolume. The controller re-clones a disk whose claim is gone, so
// the claim must exist before the spec fakes the clone's outcome. CDI makes the
// DataVolume the claim's controller; the teardown relies on that reference as
// the claim's provenance, so the fixture writes it too.
func ensureVMRootDiskClaim(name string) {
	disk := newDataVolumeObject()
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{
			Namespace: testNamespace, Name: name + vmRootDiskSuffix,
		}, disk)).To(Succeed())
	}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: name + vmRootDiskSuffix, Namespace: testNamespace, Labels: vmLabels(name),
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: dataVolumeGVK.GroupVersion().String(), Kind: dataVolumeGVK.Kind,
			Name: disk.GetName(), UID: disk.GetUID(), Controller: ptrTo(true),
		}},
	}}
	err := k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), claim)
	if apierrors.IsNotFound(err) {
		claim.Spec = corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			VolumeMode:       ptrTo(corev1.PersistentVolumeBlock),
			StorageClassName: ptrTo(testVMDiskStorageClass),
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(vmTestDiskSize)},
			},
		}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, claim))).To(Succeed())
		return
	}
	Expect(err).NotTo(HaveOccurred())
}

// markVMLoopDiskReady writes the status CDI's importer would, so provisioning
// gets past the storage gate.
func markVMLoopDiskReady(name string) {
	ensureVMRootDiskClaim(name)
	disk := newDataVolumeObject()
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name + vmRootDiskSuffix}, disk)).To(Succeed())
		disk.Object[statusField] = map[string]any{phaseField: dvPhaseSucceeded}
		g.Expect(k8sClient.Status().Update(ctx, disk)).To(Succeed())
	}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
}

// waitForVMState waits until the controller has created the VM and written the
// running state the spec asks for.
func waitForVMState(name string, running bool) {
	Eventually(func(g Gomega) {
		stored := newVirtualMachineObject()
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, stored)).To(Succeed())
		got, _, _ := unstructured.NestedBool(stored.Object, specField, runningField)
		g.Expect(got).To(Equal(running))
	}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
}

// requestStop asks the environment to stop.
func requestStop(env *aiv1alpha1.VMEnvironment) {
	Eventually(func(g Gomega) {
		latest := &aiv1alpha1.VMEnvironment{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), latest)).To(Succeed())
		latest.Spec.Running = false
		g.Expect(k8sClient.Update(ctx, latest)).To(Succeed())
	}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
}

// vmiStatusRunningAt is the status KubeVirt writes for a running instance whose
// current boot began at t.
func vmiStatusRunningAt(t time.Time) map[string]any {
	return map[string]any{
		phaseField: vmiPhaseRunning,
		vmiPhaseTransitionsField: []any{map[string]any{
			phaseField:                       vmiPhaseRunning,
			vmiPhaseTransitionTimestampField: t.Format(time.RFC3339),
		}},
	}
}

// createVMLoopInstance simulates the instance KubeVirt creates for a running VM.
func createVMLoopInstance(name string) {
	vmi := newVMIObject()
	vmi.SetName(name)
	vmi.SetNamespace(testNamespace)
	vmi.SetLabels(vmLabels(name))
	ownVMI(vmi)
	Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, vmi))).To(Succeed())
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vmi), vmi)).To(Succeed())
	vmi.Object[statusField] = map[string]any{
		phaseField: vmiPhaseRunning,
		"nodeName": "test-node",
		conditionsField: []any{
			map[string]any{typeField: vmiConditionReady, statusField: string(metav1.ConditionTrue)},
			map[string]any{typeField: vmiConditionAgentConnected, statusField: string(metav1.ConditionTrue)},
		},
	}
	Expect(k8sClient.Status().Update(ctx, vmi)).To(Succeed())
}

// ownVMI gives the instance the controller owner reference KubeVirt writes on
// the VMI it starts for the environment's VirtualMachine. The UID is synthetic:
// ownership is judged by kind and name, so a record recreated under the same
// name still owns the guest it left behind.
func ownVMI(vmi *unstructured.Unstructured) {
	vmi.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: virtualMachineGVK.GroupVersion().String(),
		Kind:       virtualMachineGVK.Kind,
		Name:       vmi.GetName(),
		UID:        types.UID("vm-" + vmi.GetName()),
		Controller: ptrTo(true),
	}})
}

// ensureLoopImage creates the catalogue entry the minimal-loop specs use and
// drives its golden import to Ready. The image controller owns the entry's
// status, so the spec fakes the importer's outcome instead of writing Ready
// itself, which the controller would rewrite while the disk is not Succeeded.
func ensureLoopImage() {
	Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: systemNamespace},
	}))).To(Succeed())
	image := testVMImage(vmLoopImageName, aiv1alpha1.VMImageSource{Registry: vmImageTestRegistry})
	Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, image))).To(Succeed())
	goldenName := goldenDataVolumeName(vmLoopImageName)
	Eventually(func(g Gomega) {
		g.Expect(systemDataVolume(goldenName)).NotTo(BeNil())
	}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	setDataVolumeStatus(goldenName, dvPhaseSucceeded, "100.0%", "")
	Eventually(func(g Gomega) {
		stored := &aiv1alpha1.VMImage{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(image), stored)).To(Succeed())
		g.Expect(meta.IsStatusConditionTrue(stored.Status.Conditions, aiv1alpha1.ConditionReady)).To(BeTrue())
	}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
}

// listVMEvents returns the events.k8s.io/v1 Events recorded for the named
// VMEnvironment with the given reason. Events accumulate in the test namespace
// across specs under the shared manager, so assertions filter by the unique
// environment name.
func listVMEvents(name, reason string) []eventsv1.Event {
	var evts eventsv1.EventList
	if err := k8sClient.List(ctx, &evts, client.InNamespace(testNamespace)); err != nil {
		return nil
	}
	out := []eventsv1.Event{}
	for _, e := range evts.Items {
		if e.Regarding.Name == name && e.Regarding.Kind == "VMEnvironment" && e.Reason == reason {
			out = append(out, e)
		}
	}
	return out
}

// deleteVMEnvironment removes an environment and the objects derived for it.
// envtest runs no garbage collector, so the controller's owner references do
// not cascade into deletion. The sweep repeats: a reconcile that read the
// environment before it was deleted can still write a route or a listener
// after the first pass, and those keep their port in the shared ledger. The
// routes and listeners matter beyond this file — the DevEnvironment pool specs
// require the namespace to hold none.
func deleteVMEnvironment(name string) {
	_ = k8sClient.Delete(ctx, &aiv1alpha1.VMEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
	})

	label := client.MatchingLabels{vmEnvironmentLabelKey: name}
	Eventually(func(g Gomega) {
		routes := &gatewayv1.TCPRouteList{}
		g.Expect(k8sClient.List(ctx, routes, client.InNamespace(testNamespace), label)).To(Succeed())
		for i := range routes.Items {
			g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &routes.Items[i]))).To(Succeed())
		}

		udpRoutes := &gatewayv1.UDPRouteList{}
		g.Expect(k8sClient.List(ctx, udpRoutes, client.InNamespace(testNamespace), label)).To(Succeed())
		for i := range udpRoutes.Items {
			g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &udpRoutes.Items[i]))).To(Succeed())
		}

		consoleRoutes := &gatewayv1.HTTPRouteList{}
		g.Expect(k8sClient.List(ctx, consoleRoutes, client.InNamespace(testNamespace), label)).To(Succeed())
		for i := range consoleRoutes.Items {
			g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &consoleRoutes.Items[i]))).To(Succeed())
		}

		sets := &gatewayv1.ListenerSetList{}
		g.Expect(k8sClient.List(ctx, sets, client.InNamespace(testNamespace), label)).To(Succeed())
		for i := range sets.Items {
			g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &sets.Items[i]))).To(Succeed())
		}

		services := &corev1.ServiceList{}
		g.Expect(k8sClient.List(ctx, services, client.InNamespace(testNamespace), label)).To(Succeed())
		for i := range services.Items {
			g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &services.Items[i]))).To(Succeed())
		}

		secrets := &corev1.SecretList{}
		g.Expect(k8sClient.List(ctx, secrets, client.InNamespace(testNamespace), label)).To(Succeed())
		for i := range secrets.Items {
			g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &secrets.Items[i]))).To(Succeed())
		}

		for _, object := range []*unstructured.Unstructured{newVirtualMachineObject(), newVMIObject()} {
			object.SetName(name)
			object.SetNamespace(testNamespace)
			g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, object))).To(Succeed())
		}
		disk := newDataVolumeObject()
		disk.SetName(name + vmRootDiskSuffix)
		disk.SetNamespace(testNamespace)
		g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, disk))).To(Succeed())

		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: name + vmRootDiskSuffix, Namespace: testNamespace,
		}}
		g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, claim))).To(Succeed())

		// The sweep is only done when a fresh read finds nothing left.
		leftRoutes := &gatewayv1.TCPRouteList{}
		g.Expect(k8sClient.List(ctx, leftRoutes, client.InNamespace(testNamespace), label)).To(Succeed())
		g.Expect(leftRoutes.Items).To(BeEmpty())
		leftUDPRoutes := &gatewayv1.UDPRouteList{}
		g.Expect(k8sClient.List(ctx, leftUDPRoutes, client.InNamespace(testNamespace), label)).To(Succeed())
		g.Expect(leftUDPRoutes.Items).To(BeEmpty())
		leftConsoleRoutes := &gatewayv1.HTTPRouteList{}
		g.Expect(k8sClient.List(ctx, leftConsoleRoutes, client.InNamespace(testNamespace), label)).To(Succeed())
		g.Expect(leftConsoleRoutes.Items).To(BeEmpty())
		leftSets := &gatewayv1.ListenerSetList{}
		g.Expect(k8sClient.List(ctx, leftSets, client.InNamespace(testNamespace), label)).To(Succeed())
		g.Expect(leftSets.Items).To(BeEmpty())
	}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
}

// routesEqual reports whether two route-parent lists carry the same content.
func routesEqual(got, want []gatewayv1.RouteParentStatus) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if !conditionSetsEqual(got[i].Conditions, want[i].Conditions) {
			return false
		}
	}
	return true
}

func conditionSetsEqual(got, want []metav1.Condition) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i].Type != want[i].Type || got[i].Status != want[i].Status ||
			got[i].Reason != want[i].Reason || got[i].ObservedGeneration != want[i].ObservedGeneration {
			return false
		}
	}
	return true
}
