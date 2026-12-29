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

	// vmDataDiskRoleValue marks a data disk's claim.
	vmDataDiskRoleValue = "vm-data-disk"

	// vmRetainAnnotation records, on a claim the platform created, whether the
	// spec asked for it to outlive the environment. A data disk removed from the
	// spec can no longer be looked up there, so the claim carries the decision
	// itself.
	vmRetainAnnotation = "ai.cubestack.io/retain"

	// vmDataDiskInfix separates the environment name from the disk name in a
	// claim the platform creates (design §7.4).
	vmDataDiskInfix = "-data-"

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

	// The annotations below carry, in memory for one reconcile pass only, the
	// names a pass resolved for derived objects that may still exist under the
	// unbounded pre-bound name (::lookupDerivedName). They are never persisted on
	// the environment: every pass resolves them afresh from the objects present,
	// so the cluster is the record and deleting an annotation cannot strand a
	// disk or identity.
	vmResolvedRootDiskAnnotation       = "internal.cubestack.io/resolved-root-disk"
	vmResolvedCloudInitAnnotation      = "internal.cubestack.io/resolved-cloud-init"
	vmResolvedSSHClientKeyAnnotation   = "internal.cubestack.io/resolved-ssh-client-key"
	vmResolvedSSHPasswordAnnotation    = "internal.cubestack.io/resolved-ssh-password"
	vmResolvedDataDiskClaimsAnnotation = "internal.cubestack.io/resolved-data-disk-claims"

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

	// vmDataDiskSignatureAnnotation records the data disks the VM was rendered
	// with (::vmDataDiskSignature). A mount path reaches the guest through
	// cloud-init rather than the VM template, so this is how a later pass knows
	// what the guest was configured with.
	vmDataDiskSignatureAnnotation = "ai.cubestack.io/data-disk-signature"

	// vmInstanceDataDiskSignatureAnnotation records the data disks the surviving
	// instance carries when the VirtualMachine that recorded them was deleted while
	// that instance kept running. Nothing then says what the guest is running, and
	// the pass that recreates the record can only render the spec's disks: its own
	// signature would be the spec compared with itself, so a disk change under the
	// running guest would apply at the next start with no stop by the user. The
	// instance is what remains, so the disks it carries are read from it
	// (::vmTemplateDataDisks) and recorded here; the comparison prefers this record
	// over the render's (::vmStoredDataDiskSignature), and an explicit stop releases
	// it (::vmRefusalLifted).
	vmInstanceDataDiskSignatureAnnotation = "ai.cubestack.io/instance-data-disk-signature"

	// vmDiskChangeRefusedAnnotation latches a data disk change the spec gate
	// refused under a running guest. ::quarantineVM stops the VM to enforce that
	// refusal, so the stored running flag no longer says the guest had the old
	// template: without the latch the next pass would take the stopped VM as
	// permission to apply the change and restart the guest with disks the user
	// never stopped it for. The refusal holds until the user reverts the change
	// (the signatures match again) or stops the environment, which lets a
	// stopped pass apply the template.
	vmDiskChangeRefusedAnnotation = "ai.cubestack.io/disk-change-refused"

	// vmDiskChangeRefusedValue is the latch annotation's value. The presence of
	// the annotation is the latch; the value only makes it readable.
	vmDiskChangeRefusedValue = "true"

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
	busField         = "bus"
	diskField        = "disk"
	claimNameField   = "claimName"

	// virtioBusValue and the two device names are what KubeVirt's renderer
	// always writes for the root disk and the cloud-init seed; the data disk
	// signature reads them back.
	virtioBusValue        = "virtio"
	vmRootDiskDeviceName  = "rootdisk"
	vmCloudInitDeviceName = "cloudinit"

	// vmFstabBeginMarker and vmFstabEndMarker delimit the platform-managed
	// section of the guest's /etc/fstab. The boot script rebuilds everything
	// between them and leaves the user's own entries alone.
	vmFstabBeginMarker = "# BEGIN cubestack-disks"
	vmFstabEndMarker   = "# END cubestack-disks"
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

// virtualMachineInstanceMigrationGVK is KubeVirt's live-migration object for a
// running VirtualMachineInstance.
var virtualMachineInstanceMigrationGVK = schema.GroupVersionKind{
	Group:   kubeVirtAPIGroup,
	Version: "v1",
	Kind:    "VirtualMachineInstanceMigration",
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

// vmResolvedDerivedName returns the name resolved for env this pass, or the
// bounded derivation when no resolution ran (unit tests and the unchanged short
// names, where the two agree).
func vmResolvedDerivedName(env *aiv1alpha1.VMEnvironment, annotation, suffix string) string {
	if env != nil && env.Annotations != nil {
		if name := env.Annotations[annotation]; name != "" {
			return name
		}
	}
	return derivedName(env.Name, suffix)
}

func vmRootDiskName(env *aiv1alpha1.VMEnvironment) string {
	return vmResolvedDerivedName(env, vmResolvedRootDiskAnnotation, vmRootDiskSuffix)
}

func vmCloudInitSecretName(env *aiv1alpha1.VMEnvironment) string {
	return vmResolvedDerivedName(env, vmResolvedCloudInitAnnotation, vmCloudInitSuffix)
}

func vmSSHClientKeySecretName(env *aiv1alpha1.VMEnvironment) string {
	return vmResolvedDerivedName(env, vmResolvedSSHClientKeyAnnotation, vmSSHClientKeySuffix)
}

func vmSSHPasswordSecretName(env *aiv1alpha1.VMEnvironment) string {
	return vmResolvedDerivedName(env, vmResolvedSSHPasswordAnnotation, vmSSHPasswordSuffix)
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

// newCloudInitSecretWithRoCE renders the Secret KubeVirt mounts as cloud-init's
// userdata and networkdata. userdata creates the login account, installs its
// keys and, when passwordHash is set, its password; with roce attached it also
// writes and runs the guest-side RoCE setup. A nil roce leaves the rendering
// exactly as without RoCE; a non-nil one whose address is not assigned yet still
// rotates the instance-id through the firmware UUID below, so the address is
// picked up on a later boot. netplan configuration goes in networkdata, because
// userdata's network section only ever yields DHCP without DNS (design §7.6).
func newCloudInitSecretWithRoCE(env *aiv1alpha1.VMEnvironment, authorizedKeys []string, passwordHash string, dnsServers, ntpServers, clusterCIDRs []string,
	disks []vmDataDiskAttachment, roce *vmRoCEAttachment,
) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vmCloudInitSecretName(env),
			Namespace: env.Namespace,
			Labels:    vmLabels(env.Name),
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			vmCloudInitUserDataKey:    []byte(vmUserDataWithRoCE(env, authorizedKeys, passwordHash, ntpServers, disks, roce)),
			vmCloudInitNetworkDataKey: []byte(vmNetworkDataWithRoCE(env, dnsServers, clusterCIDRs, roce)),
		},
	}
}

// vmUserDataWithRoCE renders cloud-config for the guest, with the RoCE setup
// when roce is attached. cloud-init applies it once per
// instance, and KubeVirt derives the instance-id from the VM's firmware UUID;
// ::vmFirmwareUUIDWithRoCE changes that UUID whenever the disk boot script changes, so
// a disk added, removed or re-mounted while the environment is stopped is
// picked up on the next boot while an unchanged spec keeps the guest's
// identity.
//
// Password auth is driven by two separate entries because the image decides
// both independently: ssh_pwauth and chpasswd set the account up, while the
// sshd drop-in decides whether sshd accepts it. The drop-in is written in both
// states so the choice is the platform's, never the image's.
func vmUserDataWithRoCE(env *aiv1alpha1.VMEnvironment, authorizedKeys []string, passwordHash string, ntpServers []string,
	disks []vmDataDiskAttachment, roce *vmRoCEAttachment,
) string {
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
	if roce != nil && roce.Address != "" {
		fmt.Fprintf(&b, "  - path: %s\n", vmRoCEUpScriptPath)
		b.WriteString("    owner: root:root\n")
		b.WriteString("    permissions: '0755'\n")
		b.WriteString("    content: |\n")
		for line := range strings.SplitSeq(vmRoCEUpScript(), "\n") {
			if line == "" {
				b.WriteString("\n")
				continue
			}
			b.WriteString("      " + line + "\n")
		}
	}
	if len(ntpServers) > 0 {
		b.WriteString("ntp:\n")
		b.WriteString("  enabled: true\n")
		b.WriteString("  servers:\n")
		for _, server := range ntpServers {
			fmt.Fprintf(&b, "    - %s\n", server)
		}
	}
	// The guest steps are idempotent and repeat on every boot, which is what
	// bootcmd is for. The script that reaches the guest is the one cloud-init
	// applied for its instance-id, so a changed disk set also changes that
	// identity (::vmFirmwareUUIDWithRoCEWithRoCE) and the new seed is read on the next boot.
	if boot := vmBootCommands(disks); len(boot) > 0 {
		b.WriteString("bootcmd:\n")
		for _, command := range boot {
			writeYAMLBlockScalar(&b, command)
		}
	}
	// The host-key step has to run after cloud-init's ssh module, which is what
	// deletes and regenerates the keys for a new instance-id. Under the default
	// cloud.cfg that module runs in cloud_init_modules, while runcmd's module
	// only writes its script; scripts-user executes that script in
	// cloud_final_modules, after ssh, so runcmd is where the restore belongs.
	b.WriteString("runcmd:\n")
	writeYAMLBlockScalar(&b, vmSSHHostKeyCommand())
	if roce != nil && roce.Address != "" {
		writeYAMLBlockScalar(&b, vmRoCEUpCommand(roce))
	}
	return b.String()
}

// writeYAMLBlockScalar writes one shell script as a literal block in a
// two-space-indented list.
func writeYAMLBlockScalar(b *strings.Builder, command string) {
	b.WriteString("  - |\n")
	for line := range strings.SplitSeq(command, "\n") {
		if line == "" {
			b.WriteString("\n")
			continue
		}
		b.WriteString("    " + line + "\n")
	}
}

// vmDiskSerialMaxLength is the most bytes virtio-blk reports to the guest
// (VIRTIO_BLK_ID_BYTES). A longer serial is truncated by the device, and udev
// then names the disk after the truncated value.
const vmDiskSerialMaxLength = 20

// vmDiskSerial is the virtio-blk serial the guest sees. A name that fits is
// used as is; a longer one is replaced by a digest of the whole name, not a
// prefix: two accepted names can share their first 20 characters, and a
// truncated serial would give two disks the same guest identity.
func vmDiskSerial(name string) string {
	if len(name) <= vmDiskSerialMaxLength {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return "cs" + hex.EncodeToString(sum[:9])
}

// vmDiskDevicePath is where a disk's serial shows up in the guest. KubeVirt
// exposes the serial as a virtio-blk serial, and udev's persistent-storage
// rules turn it into this stable name, which is why the controller never keys
// a mount on the kernel's own vdX ordering.
func vmDiskDevicePath(serial string) string {
	return "/dev/disk/by-id/virtio-" + serial
}

// vmFirmwareUUIDWithRoCE is the guest's SMBIOS UUID, which KubeVirt hands to
// cloud-init as the instance-id. It must change whenever what cloud-init
// applies per
// instance does: user-data and networkdata are each applied once per instance,
// so without this a disk added, removed or re-mounted while the environment is
// stopped would never reach the guest — and nor would an underlay attached to a
// guest that has already booted, whose interface would stay unconfigured for
// want of its netplan entry, nor a corrected resolver list or set of cluster
// ranges, which the pod interface carries. Hashing the environment, the boot
// script, the interface set and the values the netplan states keeps the identity
// stable for an unchanged spec, including across a stop and start.
//
// The values are hashed rather than the rendered netplan: what has to change the
// instance-id is a change in what the guest is asked to apply, and hashing the
// rendering would also make a cosmetic change to it — a reordered line, a
// reworded comment — restart every guest's per-instance configuration.
func vmFirmwareUUIDWithRoCE(env *aiv1alpha1.VMEnvironment, disks []vmDataDiskAttachment, dnsServers, clusterCIDRs []string,
	roce *vmRoCEAttachment,
) string {
	// The interface set is part of the seed for the same reason the boot script
	// is: the netplan is rendered from it, and cloud-init will not re-apply
	// networkdata to an instance it has already configured. The MAC addresses
	// cannot change under it — they are derived from the environment's own
	// identity (::vmInterfaceMAC) — so the set is the whole difference.
	interfaces := vmPodInterfaceName
	if vmUnderlaySpec(env) != nil {
		interfaces += "\n" + vmUnderlayInterfaceName
	}
	seed := []string{string(env.UID), strings.Join(vmBootCommands(disks), "\n"), interfaces,
		strings.Join(dnsServers, ","), strings.Join(clusterCIDRs, ",")}
	if roce != nil {
		// The RoCE attachment only extends the seed when it is present, so an
		// environment without RoCE keeps the instance-id it already had.
		seed = append(seed, vmRoCESeed(roce))
	}
	sum := sha256.Sum256([]byte(strings.Join(seed, "\n")))
	// Mark the digest as a name-based UUID so it is a valid SMBIOS value.
	sum[6] = (sum[6] & 0x0f) | 0x50
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

// vmRoCESeed is the part of the instance-id seed that makes a changed RoCE
// attachment or guest address reach the guest: cloud-init applies user-data and
// networkdata once per instance-id.
func vmRoCESeed(roce *vmRoCEAttachment) string {
	return fmt.Sprintf("%s,%s,%s,%s/%d,%d", vmRoCEInterfaceName, roce.NAD, roce.Resource, roce.Address, roce.PrefixLength, roce.MTU)
}

// vmBootCommands renders the per-boot guest steps: format an owned empty disk,
// grow the root filesystem and the owned data disks, and mount what the spec
// asks for. They repeat on every boot, because a disk can be added or grown
// while the environment is stopped and a one-shot step would never see it
// (design §7.3). Every block is guarded on its own device and every step is safe
// to repeat. The fstab entries are written as one managed section that is
// rebuilt each boot, so a mount path the spec no longer has cannot linger. The
// SSH host-key step runs later, in runcmd (::vmSSHHostKeyCommand).
func vmBootCommands(disks []vmDataDiskAttachment) []string {
	commands := []string{strings.Join([]string{
		`udevadm settle --timeout=30 >/dev/null 2>&1 || true`,
		"root=" + vmDiskDevicePath(vmRootDiskDeviceName),
		`if [ -e "$root" ]; then`,
		`  growpart "$root" 1 >/dev/null 2>&1 || true`,
		`  part="$root"`,
		`  [ -e "$root-part1" ] && part="$root-part1"`,
		`  fstype=$(blkid -s TYPE -o value "$part" 2>/dev/null)`,
		`  case "$fstype" in`,
		`    ext*) resize2fs "$part" >/dev/null 2>&1 || true ;;`,
		`    xfs) xfs_growfs / >/dev/null 2>&1 || true ;;`,
		`  esac`,
		`fi`,
	}, "\n")}
	for _, disk := range disks {
		if block := vmDiskBootBlock(disk); block != "" {
			commands = append(commands, block)
		}
	}
	return append(commands, vmDiskFstabCommand(disks))
}

// vmDiskBootBlock is one disk's per-boot preparation: it creates the mount
// point and, for an owned writable disk, formats and grows it. An external
// claim is never formatted or grown — its filesystem is the user's. The fstab
// entry is written by ::vmDiskFstabCommand once every device is ready.
func vmDiskBootBlock(disk vmDataDiskAttachment) string {
	if disk.MountPath == "" {
		return ""
	}
	mkdir := "mkdir -p " + disk.MountPath
	if disk.VolumeMode == corev1.PersistentVolumeFilesystem {
		return mkdir
	}
	dev := vmDiskDevicePath(vmDiskSerial(disk.Name))
	// cloud-init does not order bootcmd after udev, and the by-id link exists
	// only once udev has processed the virtio device. The settle waits for it,
	// bounded. A device that is still missing leaves a mount path the previous
	// boot's directory may still hold on the root filesystem, where applications
	// would write silently: the path is removed, or made unwritable when it has
	// content, and the condition is reported on stderr.
	lines := []string{
		`udevadm settle --timeout=30 >/dev/null 2>&1 || true`,
		"dev=" + dev, `if [ -e "$dev" ]; then`}
	if disk.Owned && !disk.ReadOnly {
		// Only a probe that positively finds nothing on the whole device
		// formats it. A partition table (as a whole-device TYPE would report
		// as empty) and an unreadable disk are both left alone, so a disk the
		// user laid out outside the platform is never wiped. The filesystem
		// carries no label: ext4 limits one to 16 bytes and a disk name may be
		// 32, and nothing keys on it — the fstab row uses the UUID.
		lines = append(lines,
			`  blank=$(wipefs -n "$dev" 2>/dev/null)`,
			`  if [ $? -eq 0 ] && [ -z "$blank" ]; then mkfs.ext4 -F "$dev"; fi`,
			`  resize2fs "$dev" >/dev/null 2>&1 || true`)
	}
	lines = append(lines,
		"  "+mkdir,
		"else",
		`  echo "cubestack: `+dev+` is absent; `+disk.MountPath+` is not a mount point" >&2`,
		`  rmdir `+disk.MountPath+` >/dev/null 2>&1 || chmod 000 `+disk.MountPath+` >/dev/null 2>&1 || true`,
		"fi")
	return strings.Join(lines, "\n")
}

// vmDiskFstabCommand rebuilds the platform-managed section of /etc/fstab from
// the disks the spec has now, leaving every entry outside the markers alone. It
// runs even when the section is empty, so clearing the last mountPath removes
// the rows the previous boot wrote. The section is replaced rather than edited
// in place: appending would keep a mount path the spec no longer has.
func vmDiskFstabCommand(disks []vmDataDiskAttachment) string {
	lines := []string{
		fmt.Sprintf(`sed '/^%s$/,/^%s$/d' /etc/fstab > /etc/fstab.cubestack`, vmFstabBeginMarker, vmFstabEndMarker),
		`echo '` + vmFstabBeginMarker + `' >> /etc/fstab.cubestack`,
	}
	for _, disk := range disks {
		if disk.MountPath == "" {
			continue
		}
		options := "defaults,nofail"
		if disk.ReadOnly {
			options = "ro,nofail"
		}
		if disk.VolumeMode == corev1.PersistentVolumeFilesystem {
			lines = append(lines, fmt.Sprintf(`echo '%s %s virtiofs %s 0 0' >> /etc/fstab.cubestack`,
				disk.Name, disk.MountPath, options))
			continue
		}
		// The UUID exists only once the device is attached, so the row is built
		// at boot; a disk missing this boot is simply left out.
		dev := vmDiskDevicePath(vmDiskSerial(disk.Name))
		lines = append(lines,
			`uuid=$(blkid -s UUID -o value `+dev+` 2>/dev/null)`,
			fmt.Sprintf(`if [ -n "$uuid" ]; then echo "UUID=$uuid %s %s %s 0 2" >> /etc/fstab.cubestack; fi`,
				disk.MountPath, vmDiskFSType(disk), options))
	}
	lines = append(lines,
		`echo '`+vmFstabEndMarker+`' >> /etc/fstab.cubestack`,
		`cat /etc/fstab.cubestack > /etc/fstab`,
		`rm -f /etc/fstab.cubestack`,
		// A filesystem first mounted by this boot is not in systemd's fstab
		// view yet; an already-mounted one is skipped.
		`mount -a || true`)
	return strings.Join(lines, "\n")
}

// vmSSHHostKeyCommand keeps the environment's own SSH host keys across a disk
// change. cloud-init's ssh module deletes them whenever it applies user-data
// for a new instance-id (::vmFirmwareUUIDWithRoCE changes with the disk set). Under the
// default cloud.cfg that module runs in cloud_init_modules, before scripts-user
// executes the runcmd script in cloud_final_modules, where this step lives.
// The first boot copies the keys the module generated aside, so two
// environments from the same image never share one and no key the image shipped
// survives; a later boot restores the snapshot over the keys that boot
// generated and reloads sshd, because the restored files replace the ones it
// started with.
func vmSSHHostKeyCommand() string {
	return strings.Join([]string{
		"mkdir -p /var/lib/cubestack",
		"if ls /var/lib/cubestack/ssh_host_* >/dev/null 2>&1; then",
		"  cp -p /var/lib/cubestack/ssh_host_* /etc/ssh/ 2>/dev/null || true",
		"  systemctl reload ssh >/dev/null 2>&1 || systemctl reload sshd >/dev/null 2>&1 || true",
		"elif ls /etc/ssh/ssh_host_* >/dev/null 2>&1; then",
		"  cp -p /etc/ssh/ssh_host_* /var/lib/cubestack/ 2>/dev/null || true",
		"fi",
	}, "\n")
}

// vmDiskFSType is the filesystem an owned disk is formatted with. An external
// claim's filesystem is the user's, so it is left to the kernel's detection.
func vmDiskFSType(disk vmDataDiskAttachment) string {
	if disk.Owned {
		return "ext4"
	}
	return "auto"
}

// vmNetworkDataWithRoCE renders netplan for the guest's interfaces. The
// interfaces are matched by MAC address rather than by driver or name: the guest's kernel names
// a virtio NIC differently across images, a name that does not exist leaves the
// guest with no configuration at all, and an underlay environment has two virtio
// NICs that a driver match cannot tell apart. The MAC addresses are the ones the
// VirtualMachine asks for (::vmInterfaceMAC), so each definition selects exactly
// one interface. DNS is set on the pod interface alone — the pod network's DHCP
// answer is not guaranteed to carry it (design §9.3) — and the two default
// routes DHCP hands out are ordered by the metrics below rather than left to
// whichever answer arrived last. clusterCIDRs are the cluster's own ranges
// (::vmPodClusterRoutes).
func vmNetworkDataWithRoCE(env *aiv1alpha1.VMEnvironment, dnsServers, clusterCIDRs []string,
	roce *vmRoCEAttachment,
) string {
	var b strings.Builder
	b.WriteString("version: 2\n")
	b.WriteString("ethernets:\n")
	// The platform states the guest's resolver, so when it states one no interface
	// accepts the servers the network's answer offers; the servers themselves go on
	// the pod interface, the one the platform states its resolver for. With none
	// stated — the operator left the guest's resolver configuration alone — every
	// interface keeps its answer's, which is the only resolver the guest then has.
	refuseDHCPDNS := len(dnsServers) > 0
	vmNetworkEntry(&b, vmPodInterfaceName, vmInterfaceMAC(env, vmPodInterfaceName), dnsServers, vmPodRouteMetric, refuseDHCPDNS,
		vmPodClusterRoutes(env, clusterCIDRs))
	if vmUnderlaySpec(env) != nil {
		// The underlay interface keeps DHCP, which is what this binding expects of
		// the guest: the NAD's static IPAM assigns the claimed address to the
		// pod-side interface the bridge plugin creates, and the bridge binding —
		// not the IPAM plugin — answers DHCP for it out of that address, so the
		// guest is configured for what the binding serves (§9.1, verified there).
		// The answer carries the pool's gateway, which is the guest's second
		// default route and the effective one that PlatformReady reports (§9.3).
		vmNetworkEntry(&b, vmUnderlayInterfaceName, vmInterfaceMAC(env, vmUnderlayInterfaceName), nil, vmUnderlayRouteMetric, refuseDHCPDNS, nil)
	}
	if roce != nil && roce.Address != "" {
		// The passthrough VF is matched by driver: it is the guest's only
		// mlx5_core device, and KubeVirt gives a passthrough interface no MAC for
		// netplan to key on. The address is static because the shared SR-IOV NAD
		// carries no IPAM (design §7.6, §8.2).
		fmt.Fprintf(&b, "  %s:\n", vmRoCEInterfaceName)
		b.WriteString("    match:\n")
		b.WriteString("      driver: mlx5_core\n")
		b.WriteString("    dhcp4: false\n")
		b.WriteString("    accept-ra: false\n")
		b.WriteString("    addresses:\n")
		fmt.Fprintf(&b, "      - %s/%d\n", roce.Address, roce.PrefixLength)
		fmt.Fprintf(&b, "    mtu: %d\n", roce.MTU)
	}
	return b.String()
}

// vmPodClusterRoutes are the routes the pod interface carries beyond the answer
// it is configured from, and they exist only because an underlay takes the
// default route away from it. A destination the guest has no on-link route for is
// then reached through the pool's gateway (§9.3), and the reply to a pod-network
// client — a console session, an ssh connection, an application port, all of them
// dialled from the cluster — is addressed off-link and leaves the guest by the
// underlay, whose fabric forwards node addresses and does not route the pod or
// service CIDRs, so nothing carries it back. The cluster's own ranges are what
// those clients and the DNS service the platform names as the guest's resolver
// live in, so routing them by the pod interface's gateway — which is on-link, and
// which reaches the cluster through the binding's own NAT — keeps the pod path
// the one the platform needs (design §9.1) without moving the default.
func vmPodClusterRoutes(env *aiv1alpha1.VMEnvironment, clusterCIDRs []string) []vmRoute {
	if vmUnderlaySpec(env) == nil {
		return nil
	}
	routes := make([]vmRoute, 0, len(clusterCIDRs))
	for _, cidr := range clusterCIDRs {
		routes = append(routes, vmRoute{To: cidr, Via: vmPodGatewayIP})
	}
	return routes
}

// vmRoute is one netplan route: the destination it applies to and the gateway it
// is laid via.
type vmRoute struct {
	To  string
	Via string
}

// The metrics that order the guest's two default routes against each other.
// Both interfaces are configured by DHCP and each answer carries a default
// route, so the metric is what chooses between them; without one the guest's
// default gateway is whichever interface DHCP configured last. The underlay's
// gateway is the pool's, which is the effective default gateway the platform
// reports on PlatformReady (design §9.3), so it takes the lower metric.
const (
	vmUnderlayRouteMetric = 100
	vmPodRouteMetric      = 200
)

// The pod network's virtual CIDR and the gateway KubeVirt derives from it: the
// masquerade binding generates the guest's pod-side interface — its address, its
// gateway and the answer that interface is configured with — from that range.
// The platform states the range in the VirtualMachine rather than leaving it to
// the binding's default, because the routes the guest carries name the gateway,
// which makes it a value this platform has to know rather than one it may
// assume. KubeVirt splits the range by taking its second address as the gateway
// and its third as the guest's, and the two constants here are that pair.
const (
	vmPodNetworkCIDR = "10.0.2.0/24"
	vmPodGatewayIP   = "10.0.2.1"
)

// vmNetworkEntry renders one netplan interface definition: matched by MAC, with
// DHCP as the only address source, its default route ordered by routeMetric
// against the other interface's, dnsServers written on it when the caller has
// any to state for that interface, the answer's own servers refused when
// refuseDHCPDNS says so (::vmNetworkDataWithRoCE decides both, once, for every
// interface), and routes added on top of what the answer brings.
func vmNetworkEntry(b *strings.Builder, name, mac string, dnsServers []string, routeMetric int, refuseDHCPDNS bool,
	routes []vmRoute,
) {
	fmt.Fprintf(b, "  %s:\n", name)
	b.WriteString("    match:\n")
	fmt.Fprintf(b, "      macaddress: %s\n", mac)
	b.WriteString("    dhcp4: true\n")
	b.WriteString("    dhcp4-overrides:\n")
	fmt.Fprintf(b, "      route-metric: %d\n", routeMetric)
	if refuseDHCPDNS {
		// Left at its default, netplan merges the two resolver configurations and
		// the guest ends up resolving through whichever one the network happened
		// to hand back (design §9.3).
		b.WriteString("      use-dns: false\n")
	}
	if len(dnsServers) > 0 {
		b.WriteString("    nameservers:\n")
		b.WriteString("      addresses:\n")
		for _, server := range dnsServers {
			fmt.Fprintf(b, "        - %s\n", server)
		}
	}
	if len(routes) > 0 {
		b.WriteString("    routes:\n")
		for _, route := range routes {
			fmt.Fprintf(b, "      - to: %s\n", route.To)
			fmt.Fprintf(b, "        via: %s\n", route.Via)
		}
	}
}

// newVirtualMachineWithRoCE renders the VirtualMachine that runs the guest. Its
// system disk is the DataVolume's claim; each data disk is attached from its claim and
// presented the way that claim's volume mode allows — a Block claim as a raw
// virtio-blk disk, a Filesystem claim as a virtiofs filesystem. The pod network
// is always there; an underlay environment gets a second interface on the NAD
// its IPClaim minted, and a RoCE VF is attached as a multus SR-IOV interface
// with its extended resource request. A supported GPU request renders one
// hostDevices entry per whole card and pins the model's node label; InfiniBand
// and unsupported accelerators are refused by the spec gate. dnsServers and
// clusterCIDRs are the platform's own values for what the guest applies once per
// instance, and reach no further than the guest's identity
// (::vmFirmwareUUIDWithRoCEWithRoCE).
func newVirtualMachineWithRoCE(env *aiv1alpha1.VMEnvironment, running bool, disks []vmDataDiskAttachment,
	dnsServers, clusterCIDRs []string, roce *vmRoCEAttachment, gpuModelLabel ...string,
) *unstructured.Unstructured {
	return newVirtualMachineForGuest(env, running, disks, dnsServers, clusterCIDRs, roce,
		vmHasPassthroughDevices(env, roce), gpuModelLabel...)
}

// newVirtualMachineForGuest renders the VirtualMachine with an explicit
// passthrough verdict. The controller passes the running instance's observed
// verdict when it still carries a removed GPU or RoCE VF, so the eviction
// strategy matches the device the guest actually holds until it restarts.
func newVirtualMachineForGuest(env *aiv1alpha1.VMEnvironment, running bool, disks []vmDataDiskAttachment,
	dnsServers, clusterCIDRs []string, roce *vmRoCEAttachment, passthrough bool, gpuModelLabel ...string,
) *unstructured.Unstructured {
	migratable, _, _ := vmLiveMigratable(true, disks, passthrough, true)
	return newVirtualMachineForGuestWithMigration(env, running, disks, dnsServers, clusterCIDRs, roce, migratable, gpuModelLabel...)
}

// newVirtualMachineForGuestWithMigration renders the VirtualMachine with an
// explicit live-migration verdict, used by the controller to choose the
// eviction strategy from the same four checks that publish LiveMigratable.
func newVirtualMachineForGuestWithMigration(env *aiv1alpha1.VMEnvironment, running bool, disks []vmDataDiskAttachment,
	dnsServers, clusterCIDRs []string, roce *vmRoCEAttachment, migratable bool, gpuModelLabel ...string,
) *unstructured.Unstructured {
	requests := map[string]any{"memory": env.Spec.Resources.Memory}
	if env.Spec.Resources.CPU != "" {
		requests["cpu"] = env.Spec.Resources.CPU
	}
	domainResources := map[string]any{requestsField: requests}
	if roce != nil {
		// An extended resource must be requested and limited in equal amount;
		// KubeVirt passes a domain resource on to the virt-launcher pod.
		requests[roce.Resource] = "1"
		domainResources["limits"] = map[string]any{roce.Resource: "1"}
	}

	deviceDisks := []any{
		// The serial is what udev turns into /dev/disk/by-id/virtio-rootdisk,
		// which is how the guest's boot script finds the root device instead of
		// trusting the kernel's vdX ordering.
		map[string]any{nameField: vmRootDiskDeviceName, "serial": vmRootDiskDeviceName,
			diskField: map[string]any{busField: virtioBusValue}},
		map[string]any{nameField: vmCloudInitDeviceName, diskField: map[string]any{busField: virtioBusValue}},
	}
	var filesystems []any
	volumes := []any{
		map[string]any{
			nameField: vmRootDiskDeviceName,
			"persistentVolumeClaim": map[string]any{
				claimNameField: vmRootDiskName(env),
			},
		},
		map[string]any{
			nameField: vmCloudInitDeviceName,
			"cloudInitNoCloud": map[string]any{
				"secretRef":            map[string]any{nameField: vmCloudInitSecretName(env)},
				"networkDataSecretRef": map[string]any{nameField: vmCloudInitSecretName(env)},
			},
		},
	}
	for _, disk := range disks {
		volumes = append(volumes, map[string]any{
			nameField: disk.Name,
			"persistentVolumeClaim": map[string]any{
				claimNameField: disk.PVCName,
			},
		})
		if disk.VolumeMode == corev1.PersistentVolumeFilesystem {
			filesystems = append(filesystems, map[string]any{nameField: disk.Name, "virtiofs": map[string]any{}})
			continue
		}
		// The serial is the guest's stable identity for the disk; without it the
		// mount would follow the kernel's vdX ordering. The read-only flag
		// belongs to KubeVirt's DiskTarget, which is the nested disk object.
		target := map[string]any{busField: virtioBusValue}
		if disk.ReadOnly {
			target["readonly"] = true
		}
		entry := map[string]any{nameField: disk.Name, "serial": vmDiskSerial(disk.Name), diskField: target}
		deviceDisks = append(deviceDisks, entry)
	}

	// The pod network is first and always present: the console, the SSH endpoint
	// and the application ports are published over it, so no underlay problem can
	// take away the path to the guest (design §9.1). The MAC addresses are what
	// the guest's netplan matches on (::vmInterfaceMAC).
	//
	// Its virtual CIDR is stated rather than left to the binding's default when
	// there is an underlay, because the guest's netplan names the gateway derived
	// from it (::vmPodNetworkCIDR).
	podNetwork := map[string]any{}
	if vmUnderlaySpec(env) != nil {
		podNetwork["vmNetworkCIDR"] = vmPodNetworkCIDR
	}
	interfaces := []any{
		map[string]any{nameField: vmPodInterfaceName, "macAddress": vmInterfaceMAC(env, vmPodInterfaceName),
			"masquerade": map[string]any{}},
	}
	networks := []any{
		map[string]any{nameField: vmPodInterfaceName, "pod": podNetwork},
	}
	if vmUnderlaySpec(env) != nil {
		interfaces = append(interfaces, map[string]any{
			nameField:    vmUnderlayInterfaceName,
			"macAddress": vmInterfaceMAC(env, vmUnderlayInterfaceName),
			"bridge":     map[string]any{},
		})
		networks = append(networks, map[string]any{
			nameField: vmUnderlayInterfaceName,
			"multus":  map[string]any{"networkName": vmUnderlayNetworkName(env)},
		})
	}
	if roce != nil {
		// The passthrough VF comes last in the fixed interface order (design
		// §9.1). It is the cluster's shared SR-IOV NAD; the resource request
		// selects the device plugin pool backing it.
		interfaces = append(interfaces, map[string]any{
			nameField: vmRoCEInterfaceName,
			"sriov":   map[string]any{},
		})
		networks = append(networks, map[string]any{
			nameField: vmRoCEInterfaceName,
			"multus":  map[string]any{"networkName": roce.NAD},
		})
	}

	devices := map[string]any{
		"disks":      deviceDisks,
		"interfaces": interfaces,
	}
	if req, descriptor, ok := vmGPUActiveDescriptor(env); ok {
		devices["hostDevices"] = vmGPUHostDevices(descriptor.deviceResource, req.count, descriptor.maxCount)
	}
	if len(filesystems) > 0 {
		devices["filesystems"] = filesystems
	}

	// A guest that fails any of the four LiveMigratable checks must not hold a
	// node that is being drained: evictionStrategy None removes it rather than
	// attempting a migration that cannot succeed. With no blocker the system
	// disk's ReadWriteMany claim keeps the guest movable, and a drain migrates
	// it. The same verdict drives the LiveMigratable condition (::vmLiveMigratable).
	// KubeVirt copies this strategy into the VMI when it starts and keeps it
	// until the guest restarts; a stale value on a running guest is reported
	// (::vmEvictionStrategyNote).
	eviction := vmEvictionStrategyFor(migratable)
	templateSpec := map[string]any{
		"domain": map[string]any{
			// The firmware UUID is also the cloud-init instance-id. Deriving it
			// from the disk boot script is what makes a changed script reach the
			// guest on its next boot (::vmFirmwareUUIDWithRoCEWithRoCE).
			"firmware":     map[string]any{"uuid": vmFirmwareUUIDWithRoCE(env, disks, dnsServers, clusterCIDRs, roce)},
			resourcesField: domainResources,
			"devices":      devices,
		},
		"networks":         networks,
		"volumes":          volumes,
		"evictionStrategy": eviction,
	}
	modelLabel := ""
	if len(gpuModelLabel) > 0 {
		modelLabel = gpuModelLabel[0]
	}
	if _, descriptor, ok := vmGPUActiveDescriptor(env); ok {
		// GPU hosts are commonly tainted on the device resource so only pods
		// requesting a card land there. Render the toleration explicitly rather
		// than relying on the ExtendedResourceToleration admission plugin, which
		// may be disabled.
		templateSpec["tolerations"] = []any{
			map[string]any{
				"key":      descriptor.deviceResource,
				"operator": "Exists",
				"effect":   "NoSchedule",
			},
		}
	}
	if selector := vmEffectiveNodeSelector(env, modelLabel); len(selector) > 0 {
		templateSpec["nodeSelector"] = stringMap(selector)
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
				vmSpecHashAnnotation:          vmSpecHash(templateSpec, running),
				vmDataDiskSignatureAnnotation: vmDataDiskSignature(disks),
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
// the guest through: ssh when it is enabled, plus every spec.ports entry with
// its declared guest port as both Service port and targetPort. KubeVirt's
// VirtualMachineInstanceIDLabel (vmi.kubevirt.io/id) is the stable label on
// virt-launcher pods for Service selectors; kubevirt.io/domain is an annotation
// and vm.kubevirt.io/name is deprecated. The CRD caps the environment name at a
// DNS-1035 label, so the VMI name — and the label value — is env.Name verbatim.
func newVMSSHService(env *aiv1alpha1.VMEnvironment) *corev1.Service {
	var ports []corev1.ServicePort
	seen := map[string]bool{}
	add := func(sp corev1.ServicePort) {
		key := servicePortKey(sp.Port, sp.Protocol)
		if seen[key] {
			return
		}
		seen[key] = true
		ports = append(ports, sp)
	}
	if vmSSHEnabled(env) {
		add(corev1.ServicePort{
			Name:       sshPortName,
			Protocol:   corev1.ProtocolTCP,
			Port:       vmSSHPort,
			TargetPort: intstr.FromInt(vmSSHPort),
		})
	}
	for _, p := range env.Spec.Ports {
		add(corev1.ServicePort{
			Name:       p.Name,
			Protocol:   portProtocol(p),
			Port:       p.ContainerPort,
			TargetPort: intstr.FromInt32(p.ContainerPort),
		})
	}
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vmSSHServiceName(env),
			Namespace: env.Namespace,
			Labels:    vmLabels(env.Name),
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"vmi.kubevirt.io/id": env.Name},
			Ports:    ports,
		},
	}
}
