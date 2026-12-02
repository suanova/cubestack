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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	// vmEnvironmentLabelKey is the label every object derived for a VM
	// environment carries. It is the environment's own label, distinct from the
	// container form's, and is how the platform finds the environment's
	// objects — including the filesystem devices KubeVirt derives from the VMI
	// template — without walking owner references across kinds.
	vmEnvironmentLabelKey = "ai.cubestack.io/vm-environment"

	// vmManagedByValue marks the objects the VM environment controller manages.
	vmManagedByValue = "vmenvironment-controller"

	// vmDiskRoleLabelKey names the role a disk object plays. A retained disk
	// carries no owner reference, so this label — with the environment's own —
	// is what lets a same-name rebuild tell its disk from an unrelated one
	// (design §4.5).
	vmDiskRoleLabelKey = "ai.cubestack.io/role"

	// vmSystemDiskRoleValue marks the system disk's DataVolume. The retained
	// disk contract gives a user data disk the same label with the value
	// vm-data-disk (design §4.5).
	vmSystemDiskRoleValue = "vm-system-disk"

	// vmSystemDiskName is the name status.systemDisk uses for the one disk the
	// environment does not name itself.
	vmSystemDiskName = "system"

	// vmRootDiskSuffix names the system disk's claim and the DataVolume that
	// populates it. The suffix keeps it distinguishable from the environment
	// itself, whose name a same-named VM already takes.
	vmRootDiskSuffix = "-rootdisk"

	// vmCloudInitSuffix names the Secret holding userdata and networkdata.
	vmCloudInitSuffix = "-cloudinit"

	// vmSSHClientKeySuffix names the Secret holding the keypair the platform
	// mints when the user brings no keys of their own.
	vmSSHClientKeySuffix = "-ssh-client-key"

	// vmSSHPasswordSuffix names the Secret holding the login password the
	// platform mints when password auth is on and the spec names no Secret.
	vmSSHPasswordSuffix = "-ssh-password"

	// vmSSHPasswordKey is the data key the minted password Secret holds the
	// password under.
	vmSSHPasswordKey = "password"

	// vmSSHDropInPath is the sshd drop-in the controller always writes. It sorts
	// first in sshd_config.d, so the image's own drop-ins — cloud-init's
	// 50-cloud-init.conf in particular — cannot override the password decision.
	vmSSHDropInPath = "/etc/ssh/sshd_config.d/00-cubestack.conf"

	// maxVMSSHPasswordBytes is the password ceiling: a longer secret is refused
	// rather than hashed.
	maxVMSSHPasswordBytes = 128

	// vmMintedPasswordLength is the length of the password the platform mints.
	vmMintedPasswordLength = 24

	// vmSSHServiceSuffix names the Service in front of the guest's sshd. The
	// environment's own name belongs to the VirtualMachine, and the container
	// form uses that same name for its Service, so the VM Service takes one.
	vmSSHServiceSuffix = "-ssh"

	// maxServiceNameLength is what a Service name may be: a DNS-1035 label, not
	// the DNS subdomain an object's name usually is. Derived names are bounded
	// to it (see vmSSHServiceName).
	maxServiceNameLength = 63

	// vmListenerSetSuffix names the VM form's ListenerSet. It must stay outside
	// the container form's name space, which is <environment>-l4: because this
	// suffix does not end in "-l4", no DevEnvironment name derives it.
	vmListenerSetSuffix = "-vm-listeners"

	// vmGuestUser is the non-root account cloud-init creates in the guest.
	vmGuestUser = "user"

	// vmSSHPort is the guest's sshd port. The Service, the route and the
	// published address all speak it; only the container form moves sshd off 22.
	vmSSHPort = 22

	// vmCloudInitUserDataKey and vmCloudInitNetworkDataKey are the keys KubeVirt
	// reads from the cloud-init Secret: cloudInitNoCloud's secretRef form fixes
	// these names, so they are not ours to choose.
	vmCloudInitUserDataKey    = "userdata"
	vmCloudInitNetworkDataKey = "networkdata"

	// vmSpecHashAnnotation records the hash of the VirtualMachine's desired
	// pod-affecting spec. The server and KubeVirt's webhook default fields this
	// controller does not write, so the object is compared by this hash rather
	// than by DeepEqual.
	vmSpecHashAnnotation = "ai.cubestack.io/vm-spec-hash"

	// vmRestartRequestedAnnotation is the user's request to restart the guest.
	// Its value is an RFC 3339 timestamp; the VM carries the timestamp it has
	// already processed, which is what makes a repeated reconcile a no-op.
	vmRestartRequestedAnnotation = "ai.cubestack.io/restart-requested-at"

	// vmRestartProcessedAnnotation is the restart request the controller has
	// already carried out.
	vmRestartProcessedAnnotation = "ai.cubestack.io/restart-processed-at"

	// vmStopRequestedAnnotation records when the controller first asked for a
	// stop. It is what bounds the graceful-stop window; without it every
	// reconcile would restart the clock and a wedged guest would never be
	// force-stopped.
	vmStopRequestedAnnotation = "ai.cubestack.io/stop-requested-at"

	// vmForceStopRequestedAnnotation records the stop request whose force
	// delete is being issued. It is written before the delete, so a delete is
	// never issued without its intent recorded first. Its value is the
	// request's own timestamp: a later stop is not mistaken for this one.
	vmForceStopRequestedAnnotation = "ai.cubestack.io/force-stop-requested-at"

	// vmForceStopAcceptedAnnotation records the stop request whose force delete
	// the API server accepted. The intent marker alone is not evidence of a
	// kill — a rejected or failed delete leaves only that one — so the
	// completed stop's classification reads this marker.
	vmForceStopAcceptedAnnotation = "ai.cubestack.io/force-stop-accepted-at"

	// vmStopCompletedOutcomeAnnotation is how the stop's recorded completion
	// ended: vmStopOutcomeGraceful, vmStopOutcomeForced, or
	// vmStopOutcomeUnconfirmed when a force was attempted but its acceptance
	// was never recorded. It is written together with the completion time so a
	// retry after a failed status write keeps the outcome, not only the instant.
	vmStopCompletedOutcomeAnnotation = "ai.cubestack.io/stop-completed-outcome"

	// vmStopCompletedAnnotation is when the controller first observed the stop
	// complete. It is written before the status record so a retry after a failed
	// status write records the same instant, and it is cleared together with the
	// other stop markers once that record is stored.
	vmStopCompletedAnnotation = "ai.cubestack.io/stop-completed-at"

	// vmStopCompletedForAnnotation is the stop request the completion above
	// belongs to. A completion is replayed only for the request that produced
	// it: the VM can still carry one from a stop whose markers a later pass has
	// not cleared when a new stop begins.
	vmStopCompletedForAnnotation = "ai.cubestack.io/stop-completed-for"

	// The recorded outcomes of a completed stop. Unconfirmed is a force that was
	// attempted but whose acceptance no pass ever recorded; the guest may or may
	// not have been killed, so the record claims neither.
	vmStopOutcomeGraceful    = "graceful"
	vmStopOutcomeForced      = "forced"
	vmStopOutcomeUnconfirmed = "unconfirmed"

	// kubeVirtAPIGroup is the API group KubeVirt's objects live in. The
	// controllers write them as unstructured objects, so the group is a string
	// here rather than a Go package's constant.
	kubeVirtAPIGroup = "kubevirt.io"

	// Field names of the unstructured objects the VM controllers render and
	// observe. The same shapes are built in several places, so each name is
	// declared once.
	apiVersionField  = "apiVersion"
	kindField        = "kind"
	namespaceField   = "namespace"
	labelsField      = "labels"
	annotationsField = "annotations"
	specField        = "spec"
	statusField      = "status"
	storageField     = "storage"
	conditionsField  = "conditions"
	typeField        = "type"
	phaseField       = "phase"
	resourcesField   = "resources"
	requestsField    = "requests"
)

// virtualMachineGVK is KubeVirt's VirtualMachine. The operator writes it as an
// unstructured object, so it takes no build dependency on KubeVirt's API
// module and a cluster without KubeVirt can still run every other controller.
var virtualMachineGVK = schema.GroupVersionKind{
	Group:   kubeVirtAPIGroup,
	Version: "v1",
	Kind:    "VirtualMachine",
}

// virtualMachineInstanceGVK is the VMI KubeVirt creates from a VirtualMachine.
var virtualMachineInstanceGVK = schema.GroupVersionKind{
	Group:   kubeVirtAPIGroup,
	Version: "v1",
	Kind:    "VirtualMachineInstance",
}

// kubeVirtGVK is the cluster's KubeVirt installation, whose status reports the
// running version.
var kubeVirtGVK = schema.GroupVersionKind{
	Group:   kubeVirtAPIGroup,
	Version: "v1",
	Kind:    "KubeVirt",
}

// vmLabels are the labels every object derived for an environment carries.
func vmLabels(name string) map[string]string {
	return map[string]string{
		vmEnvironmentLabelKey: name,
		managedByLabelKey:     vmManagedByValue,
	}
}

func vmRootDiskName(env *aiv1alpha1.VMEnvironment) string {
	return env.Name + vmRootDiskSuffix
}

func vmCloudInitSecretName(env *aiv1alpha1.VMEnvironment) string {
	return env.Name + vmCloudInitSuffix
}

func vmSSHClientKeySecretName(env *aiv1alpha1.VMEnvironment) string {
	return env.Name + vmSSHClientKeySuffix
}

func vmSSHPasswordSecretName(env *aiv1alpha1.VMEnvironment) string {
	return env.Name + vmSSHPasswordSuffix
}

// vmSSHServiceName is the DNS-1035 label of the Service in front of the guest's
// sshd. The environment's own name is a DNS subdomain: it may start with a
// digit, carry dots, or run well past the 63 characters a Service name allows.
// The prefix makes the first character a letter; a name that still cannot be a
// label is cut and given a digest of the whole, as goldenDataVolumeName does for
// long image names, so two derived names cannot collapse onto one Service.
func vmSSHServiceName(env *aiv1alpha1.VMEnvironment) string {
	name := "vm-" + env.Name
	if len(name)+len(vmSSHServiceSuffix) <= maxServiceNameLength && !strings.Contains(name, ".") {
		return name + vmSSHServiceSuffix
	}
	sum := sha256.Sum256([]byte(name))
	digest := hex.EncodeToString(sum[:4])
	keep := maxServiceNameLength - len(vmSSHServiceSuffix) - 1 - len(digest)
	prefix := strings.ReplaceAll(name, ".", "-")
	if len(prefix) > keep {
		prefix = prefix[:keep]
	}
	prefix = strings.TrimRight(prefix, "-")
	return prefix + "-" + digest + vmSSHServiceSuffix
}

// vmSSHEnabled reports whether the environment exposes SSH. The field defaults
// to true; a nil pointer means the API server has not defaulted it yet, which
// is the same answer.
func vmSSHEnabled(env *aiv1alpha1.VMEnvironment) bool {
	return env.Spec.SSH == nil || env.Spec.SSH.Enabled == nil || *env.Spec.SSH.Enabled
}

// newSystemDiskDataVolume renders the clone of the image's golden disk into the
// environment's namespace.
//
// It is a DataVolume of the controller's own rather than a
// VirtualMachine.spec.dataVolumeTemplates entry: KubeVirt authorises a template
// clone with the VM's service account, and a tenant's default account has no
// rights in the platform namespace the golden disk lives in — KubeVirt refuses
// the clone outright. Cloning with the operator's identity is the path V-1
// verified, and it lets the disk's progress be observed before the VM exists.
func newSystemDiskDataVolume(env *aiv1alpha1.VMEnvironment, goldenPVC, storageClass string) *unstructured.Unstructured {
	labels := vmLabels(env.Name)
	labels[vmDiskRoleLabelKey] = vmSystemDiskRoleValue
	dv := &unstructured.Unstructured{Object: map[string]any{
		apiVersionField: dataVolumeGVK.GroupVersion().String(),
		kindField:       dataVolumeGVK.Kind,
		metadataField: map[string]any{
			nameField:      vmRootDiskName(env),
			namespaceField: env.Namespace,
			labelsField:    stringMap(labels),
		},
		specField: map[string]any{
			"source": map[string]any{
				"pvc": map[string]any{
					nameField:      goldenPVC,
					namespaceField: systemNamespace,
				},
			},
			storageField: map[string]any{
				// ReadWriteMany is what live migration requires: a root disk
				// that cannot be attached to a second node makes the guest
				// immovable (design §7.1).
				"accessModes":      []any{string(corev1.ReadWriteMany)},
				"volumeMode":       string(corev1.PersistentVolumeBlock),
				"storageClassName": storageClass,
				resourcesField: map[string]any{
					requestsField: map[string]any{
						storageField: env.Spec.SystemDisk.Size.String(),
					},
				},
			},
		},
	}}
	return dv
}

// newCloudInitSecret renders the Secret KubeVirt mounts as cloud-init's
// userdata and networkdata. userdata creates the login account, installs its
// keys and, when passwordHash is set, its password; netplan configuration goes
// in networkdata, because userdata's network section only ever yields DHCP
// without DNS (design §7.6).
func newCloudInitSecret(env *aiv1alpha1.VMEnvironment, authorizedKeys []string, passwordHash string, dnsServers, ntpServers []string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vmCloudInitSecretName(env),
			Namespace: env.Namespace,
			Labels:    vmLabels(env.Name),
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			vmCloudInitUserDataKey:    []byte(vmUserData(env, authorizedKeys, passwordHash, ntpServers)),
			vmCloudInitNetworkDataKey: []byte(vmNetworkData(dnsServers)),
		},
	}
}

// vmUserData renders cloud-config for the guest's first boot. It is applied
// once: cloud-init's instance-id comes from the VM's firmware UUID, so a stop
// or restart does not re-run it — only a recreated system disk does.
//
// Password auth is driven by two separate entries because the image decides
// both independently: ssh_pwauth and chpasswd set the account up, while the
// sshd drop-in decides whether sshd accepts it. The drop-in is written in both
// states so the choice is the platform's, never the image's.
func vmUserData(env *aiv1alpha1.VMEnvironment, authorizedKeys []string, passwordHash string, ntpServers []string) string {
	var b strings.Builder
	b.WriteString("#cloud-config\n")
	fmt.Fprintf(&b, "hostname: %s\n", env.Name)
	b.WriteString("preserve_hostname: false\n")
	b.WriteString("users:\n")
	fmt.Fprintf(&b, "  - name: %s\n", vmGuestUser)
	b.WriteString("    shell: /bin/bash\n")
	b.WriteString("    groups: [sudo]\n")
	b.WriteString("    sudo: ['ALL=(ALL) NOPASSWD:ALL']\n")
	// The guest's sshd runs either way; this line decides whether an account
	// exists to log into.
	if len(authorizedKeys) > 0 {
		b.WriteString("    ssh_authorized_keys:\n")
		// Each key is a YAML string. A key's trailing comment can read as a
		// mapping — `ssh-ed25519 AAAA team: laptop` — which cloud-init drops
		// instead of installing.
		encoded, _ := yaml.Marshal(authorizedKeys)
		for line := range strings.SplitSeq(strings.TrimSuffix(string(encoded), "\n"), "\n") {
			b.WriteString("      " + line + "\n")
		}
	}
	if passwordHash != "" {
		b.WriteString("chpasswd:\n")
		// cloud-init defaults expire to true, and since 22.3 that expires
		// hashed passwords too: without this the first login would demand a
		// change, which a noninteractive login cannot do.
		b.WriteString("  expire: false\n")
		b.WriteString("  users:\n")
		fmt.Fprintf(&b, "    - name: %s\n", vmGuestUser)
		// The value is already a SHA-512 crypt hash: `type: hash` is what keeps
		// cloud-init from hashing it a second time.
		fmt.Fprintf(&b, "      password: '%s'\n", passwordHash)
		b.WriteString("      type: hash\n")
		b.WriteString("ssh_pwauth: true\n")
	} else {
		b.WriteString("ssh_pwauth: false\n")
	}
	b.WriteString("disable_root: true\n")
	b.WriteString("write_files:\n")
	fmt.Fprintf(&b, "  - path: %s\n", vmSSHDropInPath)
	b.WriteString("    owner: root:root\n")
	b.WriteString("    permissions: '0644'\n")
	b.WriteString("    content: |\n")
	if passwordHash != "" {
		b.WriteString("      PasswordAuthentication yes\n")
	} else {
		b.WriteString("      PasswordAuthentication no\n")
	}
	b.WriteString("      PermitRootLogin no\n")
	if len(ntpServers) > 0 {
		b.WriteString("ntp:\n")
		b.WriteString("  enabled: true\n")
		b.WriteString("  servers:\n")
		for _, server := range ntpServers {
			fmt.Fprintf(&b, "    - %s\n", server)
		}
	}
	return b.String()
}

// vmNetworkData renders netplan for the guest's pod-network interface. The
// interface is matched by driver rather than name: the guest's kernel names a
// virtio NIC differently across images, and a name that does not exist leaves
// the guest with no configuration at all. DNS is set here explicitly — the
// pod network's DHCP answer is not guaranteed to carry it (design §9.3).
func vmNetworkData(dnsServers []string) string {
	var b strings.Builder
	b.WriteString("version: 2\n")
	b.WriteString("ethernets:\n")
	b.WriteString("  default:\n")
	b.WriteString("    match:\n")
	b.WriteString("      driver: virtio_net\n")
	b.WriteString("    dhcp4: true\n")
	if len(dnsServers) > 0 {
		b.WriteString("    nameservers:\n")
		b.WriteString("      addresses:\n")
		for _, server := range dnsServers {
			fmt.Fprintf(&b, "        - %s\n", server)
		}
	}
	return b.String()
}

// newVirtualMachine renders the VirtualMachine that runs the guest. Its system
// disk is the DataVolume's claim, and its only interface is the pod network:
// data disks, underlay, RDMA and passthrough devices belong to later stories
// and are refused by the spec gate until then.
func newVirtualMachine(env *aiv1alpha1.VMEnvironment, running bool) *unstructured.Unstructured {
	requests := map[string]any{"memory": env.Spec.Resources.Memory}
	if env.Spec.Resources.CPU != "" {
		requests["cpu"] = env.Spec.Resources.CPU
	}

	templateSpec := map[string]any{
		"domain": map[string]any{
			resourcesField: map[string]any{requestsField: requests},
			"devices": map[string]any{
				"disks": []any{
					map[string]any{nameField: "rootdisk", "disk": map[string]any{"bus": "virtio"}},
					map[string]any{nameField: "cloudinit", "disk": map[string]any{"bus": "virtio"}},
				},
				"interfaces": []any{
					map[string]any{nameField: "default", "masquerade": map[string]any{}},
				},
			},
		},
		"networks": []any{
			map[string]any{nameField: "default", "pod": map[string]any{}},
		},
		"volumes": []any{
			map[string]any{
				nameField: "rootdisk",
				"persistentVolumeClaim": map[string]any{
					"claimName": vmRootDiskName(env),
				},
			},
			map[string]any{
				nameField: "cloudinit",
				"cloudInitNoCloud": map[string]any{
					"secretRef":            map[string]any{nameField: vmCloudInitSecretName(env)},
					"networkDataSecretRef": map[string]any{nameField: vmCloudInitSecretName(env)},
				},
			},
		},
		// The system disk is ReadWriteMany, so the guest can be moved off a
		// node that is about to go away instead of being killed with it.
		"evictionStrategy": "LiveMigrate",
	}
	if len(env.Spec.NodeSelector) > 0 {
		templateSpec["nodeSelector"] = stringMap(env.Spec.NodeSelector)
	}
	if env.Spec.SchedulerName != "" {
		templateSpec["schedulerName"] = env.Spec.SchedulerName
	}

	return &unstructured.Unstructured{Object: map[string]any{
		apiVersionField: virtualMachineGVK.GroupVersion().String(),
		kindField:       virtualMachineGVK.Kind,
		metadataField: map[string]any{
			nameField:      env.Name,
			namespaceField: env.Namespace,
			labelsField:    stringMap(vmLabels(env.Name)),
			annotationsField: map[string]any{
				vmSpecHashAnnotation: vmSpecHash(templateSpec, running),
			},
		},
		specField: map[string]any{
			"running": running,
			"template": map[string]any{
				metadataField: map[string]any{
					// The VMI and the virt-launcher pod inherit these. The
					// environment label is how the VMI's events are routed back
					// to this resource.
					labelsField: stringMap(vmLabels(env.Name)),
				},
				specField: templateSpec,
			},
		},
	}}
}

// vmSpecHash is the digest of the fields applyVirtualMachine compares. It is
// computed from the desired object, never from the stored one, so the server's
// or KubeVirt's defaults cannot make two successive renders disagree.
func vmSpecHash(templateSpec map[string]any, running bool) string {
	payload := map[string]any{"running": running, "template": templateSpec}
	encoded, err := json.Marshal(payload)
	if err != nil {
		// The map is built here from typed inputs; it cannot contain a value
		// encoding/json rejects.
		return ""
	}
	return assetDataHash(map[string]string{specField: string(encoded)})
}

// stringMap copies a map into the map[string]any shape an unstructured object
// takes.
func stringMap(in map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// newVMSSHService renders the Service the gateway and the guest's users reach
// sshd through. Its selector is KubeVirt's own domain label, which the
// virt-launcher pod carries.
func newVMSSHService(env *aiv1alpha1.VMEnvironment) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vmSSHServiceName(env),
			Namespace: env.Namespace,
			Labels:    vmLabels(env.Name),
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"kubevirt.io/domain": env.Name},
			Ports: []corev1.ServicePort{{
				Name:       sshPortName,
				Protocol:   corev1.ProtocolTCP,
				Port:       vmSSHPort,
				TargetPort: intstr.FromInt(vmSSHPort),
			}},
		},
	}
}
