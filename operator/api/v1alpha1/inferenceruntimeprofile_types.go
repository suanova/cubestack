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

package v1alpha1

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// AcceleratorVendor identifies the GPU vendor; the controller maps it to a
// Kubernetes GPU extended resource name.
// +kubebuilder:validation:Enum=metax;nvidia;thead;amd
type AcceleratorVendor string

const (
	// AcceleratorVendorMetax maps to the metax-tech.com/gpu extended resource.
	AcceleratorVendorMetax AcceleratorVendor = "metax"

	// AcceleratorVendorNvidia maps to the nvidia.com/gpu extended resource.
	AcceleratorVendorNvidia AcceleratorVendor = "nvidia"

	// AcceleratorVendorTHead maps to the alibabacloud.com/ppu extended resource,
	// one whole PPU card, and to the board-type node label its device plugin
	// names the board on.
	AcceleratorVendorTHead AcceleratorVendor = "thead"

	// AcceleratorVendorAMD maps to the amd.com/gpu extended resource, one whole
	// card, and to the amd.com/gpu.product-name node label its device plugin
	// names the card on.
	AcceleratorVendorAMD AcceleratorVendor = "amd"
)

// Engine identifies the inference engine and its validated version.
type Engine struct {
	// Name is the inference engine name, e.g. sglang.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Version is the engine build line, e.g. 0.5.14 or 0.5.12-h3-patch; it
	// carries no MACA or vendor information. Absent means the version follows
	// the GPU catalog.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Version string `json:"version,omitempty"`
}

// ModelRequirements declares which model architectures and quantizations this
// profile supports; used for the model compatibility check at resolve time.
type ModelRequirements struct {
	// Architectures lists the supported model architectures, e.g. deepseek_v4.
	// +kubebuilder:validation:MinItems=1
	Architectures []string `json:"architectures"`

	// Quantization lists the supported weight quantization methods, e.g. w8a8.
	// +kubebuilder:validation:MinItems=1
	Quantization []string `json:"quantization"`
}

// AssetMount specifies how a rendered ConfigMap is mounted as files.
type AssetMount struct {
	// Path is the absolute path where the ConfigMap files are mounted.
	// +kubebuilder:validation:Pattern="^/"
	Path string `json:"path"`

	// Mode is the file mode applied to the mounted files, e.g. 0755.
	Mode int32 `json:"mode"`
}

// AssetConfigMapRef names the source ConfigMap of an asset.
type AssetConfigMapRef struct {
	// Name is the source ConfigMap name. Assets are always read from the
	// cubestack-system namespace, so no namespace needs to be specified.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// Asset declares a ConfigMap template used by the profile. The controller
// renders its data with service-level variables and creates a copy named
// <isvc>-<name> in the service namespace.
// +kubebuilder:validation:XValidation:rule="(has(self.mount) ? 1 : 0) + (has(self.envFrom) ? 1 : 0) == 1",message="exactly one of mount or envFrom must be set"
type Asset struct {
	// Name is the asset alias, unique within the profile; the rendered
	// ConfigMap is named <isvc>-<name>.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// ConfigMapRef names the source ConfigMap. Absent means the slot source is
	// resolved per service from the GPU catalog's engine build entrypoints.
	// +optional
	ConfigMapRef *AssetConfigMapRef `json:"configMapRef,omitempty"`

	// Mount mounts the rendered ConfigMap as files at the declared path.
	// +optional
	Mount *AssetMount `json:"mount,omitempty"`

	// EnvFrom injects the rendered ConfigMap keys as environment variables.
	// +optional
	EnvFrom *bool `json:"envFrom,omitempty"`
}

// OverrideType is the parameter type of an override.
// +kubebuilder:validation:Enum=integer;string;stringList;boolean
type OverrideType string

const (
	// OverrideTypeInteger is a numeric parameter.
	OverrideTypeInteger OverrideType = "integer"

	// OverrideTypeString is a string parameter.
	OverrideTypeString OverrideType = "string"

	// OverrideTypeStringList is a list-of-strings parameter. It resolves to the
	// list's entries joined with commas, which is how templates embed it; the
	// entries therefore must not contain commas themselves.
	OverrideTypeStringList OverrideType = "stringList"

	// OverrideTypeBoolean is a boolean parameter.
	OverrideTypeBoolean OverrideType = "boolean"
)

// Override declares a user-adjustable parameter. Users provide values in
// InferenceService.spec.overrides; parameters without a user value use Default.
type Override struct {
	// Name is the parameter name, used as the key in InferenceService.spec.overrides.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Type is the parameter type, deciding how override values are parsed.
	Type OverrideType `json:"type"`

	// Enum lists the acceptable values. For a stringList parameter every
	// element of the list must be one of the values.
	// +optional
	// +kubebuilder:validation:items:Schemaless
	Enum []apiextensionsv1.JSON `json:"enum,omitempty"`

	// Min is the minimum value for numeric parameters.
	// +optional
	Min *int64 `json:"min,omitempty"`

	// Max is the maximum value for numeric parameters.
	// +optional
	Max *int64 `json:"max,omitempty"`

	// Default is the value used when the user does not provide the parameter.
	// +optional
	Default *apiextensionsv1.JSON `json:"default,omitempty"`

	// Description explains the parameter's purpose to users.
	// +optional
	Description string `json:"description,omitempty"`
}

// WorkloadKind is the workload type of a role.
// +kubebuilder:validation:Enum=LeaderWorkerSet;Deployment
type WorkloadKind string

const (
	// WorkloadKindLeaderWorkerSet hosts model inference; each instance group
	// consists of a leader and several workers.
	WorkloadKindLeaderWorkerSet WorkloadKind = "LeaderWorkerSet"

	// WorkloadKindDeployment is an auxiliary role without groups, e.g. a
	// CPU-only router; each replica is an independent Pod.
	WorkloadKindDeployment WorkloadKind = "Deployment"
)

// Workload defines the instance count and in-group topology of a role.
type Workload struct {
	// Kind selects the workload type.
	Kind WorkloadKind `json:"kind"`

	// Replicas is the number of instance groups (LeaderWorkerSet) or Pods
	// (Deployment). May be a template referencing overrides.
	// +optional
	Replicas *intstr.IntOrString `json:"replicas,omitempty"`

	// Group is the in-group topology, required when kind is LeaderWorkerSet.
	// +optional
	Group *WorkloadGroup `json:"group,omitempty"`

	// Rollout configures the update strategy of this role's workload.
	// Defaults keep today's maxSurge=0 / maxUnavailable=1 for both kinds.
	// +optional
	Rollout *Rollout `json:"rollout,omitempty"`
}

// Rollout configures a role workload's rolling update.
type Rollout struct {
	// MaxSurge is the maximum number of extra Pods (Deployment) or instance
	// groups (LeaderWorkerSet) scheduled above the desired count during an
	// update. Defaults to 0. May reference overrides.
	// +optional
	MaxSurge *intstr.IntOrString `json:"maxSurge,omitempty"`

	// MaxUnavailable is the maximum number that can be unavailable during an
	// update. Defaults to 1. May reference overrides.
	// +optional
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`
}

// StartupPolicy is the in-group startup order.
// +kubebuilder:validation:Enum=LeaderCreated
type StartupPolicy string

const (
	// StartupPolicyLeaderCreated creates the leader first, then the workers.
	StartupPolicyLeaderCreated StartupPolicy = "LeaderCreated"
)

// WorkloadGroup defines the LeaderWorkerSet group topology.
type WorkloadGroup struct {
	// Size is the number of Pods per group, including the leader. May be a
	// template referencing overrides; 1 is a single-Pod group.
	Size intstr.IntOrString `json:"size"`

	// StartupPolicy is the group startup order; v1alpha1 fixes it to LeaderCreated.
	StartupPolicy StartupPolicy `json:"startupPolicy"`
}

// PodTemplate is the platform-supported subset of a Pod template. Only the
// fields below are allowed, plus platform fields such as gpuPerPod, mounts and
// envFromAssets, to avoid bypassing platform constraints.
type PodTemplate struct {
	// Image is the container image. Empty means the GPU catalog injects the
	// image per role according to its GPU type.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image,omitempty"`

	// ImagePullPolicy is the image pull policy.
	// +optional
	// +kubebuilder:validation:Enum=Always;Never;IfNotPresent
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// WorkingDir is the container working directory.
	// +optional
	WorkingDir string `json:"workingDir,omitempty"`

	// ImagePullSecrets references private registry pull secrets.
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// ServiceAccountName is the ServiceAccount the role's Pods run as. Empty
	// uses the namespace's default ServiceAccount. Roles that call the
	// Kubernetes API (e.g. an sgl-router doing EndpointSlice discovery) point
	// this at a ServiceAccount that carries the required RBAC.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*)?$`
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// KubernetesAPI requests platform-managed RBAC for this role's Pods.
	// +optional
	KubernetesAPI *KubernetesAPIAccess `json:"kubernetesAPI,omitempty"`

	// Command is the container command; supports {{ }} rendering.
	// +optional
	Command []string `json:"command,omitempty"`

	// Args are the container arguments; supports {{ }} rendering.
	// +optional
	Args []string `json:"args,omitempty"`

	// Env lists environment variables, each with either a static value or a fieldRef.
	// +optional
	Env []EnvVar `json:"env,omitempty"`

	// EnvFromAssets injects the listed rendered ConfigMaps as environment variables.
	// +optional
	EnvFromAssets []string `json:"envFromAssets,omitempty"`

	// Resources declares CPU, memory and per-Pod GPU requests.
	// +optional
	Resources *PodResources `json:"resources,omitempty"`

	// SecurityContext is the supported Pod security context subset.
	// +optional
	SecurityContext *PodSecurityContext `json:"securityContext,omitempty"`

	// TerminationGracePeriodSeconds is the grace period before forced termination;
	// defaults to 30.
	// +optional
	// +kubebuilder:default:=30
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`

	// Mounts declares the model volume mounts of the role.
	// +optional
	Mounts []ModelMount `json:"mounts,omitempty"`

	// Volumes lists additional volumes from the supported subset, e.g. shm
	// emptyDir or InfiniBand hostPath.
	// +optional
	Volumes []Volume `json:"volumes,omitempty"`

	// NodeSelector constrains scheduling to the declared node labels, e.g. a
	// node pool with the pre-distributed model.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// SchedulerName names the scheduler that places the role's pods, when
	// something other than the cluster's default should, e.g. volcano. Omitted,
	// the default scheduler places them.
	//
	// It decides who picks the node, not which nodes may be picked: the
	// placement the profile states elsewhere — nodeSelector, the accelerator
	// constraint — travels on the pod, and a scheduler that ignores it places
	// the pods where the profile did not ask for them to be. A name nothing
	// answers to is not an error and leaves nothing to read: no scheduler looks
	// at the pod at all, so the service stays Pending and only the
	// PodScheduled condition says it was never placed.
	//
	// May be a template referencing overrides, e.g. '{{ overrides.scheduler }}',
	// so a service can choose its scheduler through spec.overrides. Only
	// overrides.* is allowed in this field: which scheduler a cluster runs is
	// the site's fact, not the profile's. An empty resolved value leaves the
	// cluster's default scheduler to place the pods.
	// +optional
	// +kubebuilder:validation:Pattern="^([^{}]*|[{]{2}[^{}]*[}]{2})$"
	SchedulerName string `json:"schedulerName,omitempty"`

	// Ports lists the container ports.
	// +optional
	Ports []ContainerPort `json:"ports,omitempty"`

	// Probes defines the startup, readiness and liveness probes.
	// +optional
	Probes *Probes `json:"probes,omitempty"`

	// HostNetwork uses the host network namespace. When enabled the controller
	// backfills ports[].containerPort as hostPort.
	// +optional
	HostNetwork *bool `json:"hostNetwork,omitempty"`

	// DNSPolicy is the Pod DNS policy.
	// +optional
	// +kubebuilder:validation:Enum=ClusterFirst;Default;ClusterFirstWithHostNet;None
	DNSPolicy corev1.DNSPolicy `json:"dnsPolicy,omitempty"`

	// Labels are passed through to the Pods.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Annotations are passed through to the Pods, e.g. Prometheus annotations.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

// KubernetesAPIAccess requests platform-managed RBAC for a role's Pods.
type KubernetesAPIAccess struct {
	// ServiceDiscovery grants get/list/watch on endpointslices in the
	// service namespace (worker discovery, e.g. sgl-router).
	// +optional
	ServiceDiscovery bool `json:"serviceDiscovery,omitempty"`
}

// EnvVar is an environment variable with either a static value or a fieldRef.
// +kubebuilder:validation:XValidation:rule="(has(self.value) ? 1 : 0) + (has(self.fieldRef) ? 1 : 0) == 1",message="exactly one of value or fieldRef must be set"
type EnvVar struct {
	// Name is the environment variable name.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Value is the static value; may contain templates.
	// +optional
	Value *string `json:"value,omitempty"`

	// FieldRef selects a downward API field, e.g. status.hostIP.
	// +optional
	FieldRef *ObjectFieldSelector `json:"fieldRef,omitempty"`
}

// ObjectFieldSelector selects a downward API field.
type ObjectFieldSelector struct {
	// FieldPath is the path of the field to select, e.g. status.hostIP.
	// +kubebuilder:validation:MinLength=1
	FieldPath string `json:"fieldPath"`
}

// PodResources specifies CPU, memory and per-Pod GPU requests. The
// extendedResources pairs are validated at render time, after any override
// placeholder resolves (L2).
type PodResources struct {
	// CPU is written to requests.cpu.
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`

	// Memory is written to requests.memory.
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`

	// GPUPerPod is the number of GPUs per Pod, mapped to the vendor's extended
	// resource and written to both requests and limits. May be a template
	// referencing overrides; the resolved value must be a positive integer.
	// +optional
	GPUPerPod *intstr.IntOrString `json:"gpuPerPod,omitempty"`

	// ExtendedResources lists additional extended resources written to both
	// requests and limits like gpuPerPod. The value is a comma-separated list
	// of "name=count" pairs, and may be a template referencing overrides, e.g.
	// '{{ overrides.extendedResources }}'. Only overrides.* is allowed in this
	// field: which extended resource a cluster advertises — an InfiniBand or a
	// RoCE fabric, for example — is the site's fact, not the profile's. A
	// stringList override supplies several pairs, one per entry. Each resolved
	// pair is validated at render time: the name must be a domain-qualified
	// extended resource name that does not collide with cpu, memory or the GPU
	// resource of either supported vendor, and the count must be a positive
	// integer. A bad pair fails the render with InvalidOverride, and an empty
	// resolved value adds no resource.
	//
	// Declaring extendedResources also makes the role a GPU role for catalog
	// resolution: gpuTypes must name it, and the catalog supplies the vendor,
	// engine build and image. The declared resource list is used as written;
	// gpuPerPod is not involved, so no whole-card resource is injected.
	// +optional
	// +kubebuilder:validation:Pattern="^([^{}=]+=[1-9][0-9]*(,[^{}=]+=[1-9][0-9]*)*|[{]{2}[^{}]*[}]{2})$"
	ExtendedResources string `json:"extendedResources,omitempty"`
}

// UnmarshalJSON accepts the map-shaped extendedResources written by profiles
// created before the field became a string. The profile spec is immutable, so
// such an object is only ever read back; canonicalizing the map here keeps the
// controller's informer able to decode it without a conversion webhook. New
// writes must use the string shape: the CRD schema rejects the map.
func (r *PodResources) UnmarshalJSON(data []byte) error {
	type plain PodResources
	aux := struct {
		ExtendedResources json.RawMessage `json:"extendedResources,omitempty"`
		*plain
	}{plain: (*plain)(r)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if len(aux.ExtendedResources) == 0 {
		return nil
	}
	var s string
	if err := json.Unmarshal(aux.ExtendedResources, &s); err == nil {
		r.ExtendedResources = s
		return nil
	}
	var legacy map[string]int64
	if err := json.Unmarshal(aux.ExtendedResources, &legacy); err != nil {
		return fmt.Errorf("extendedResources must be a name=count string or a name→count map: %w", err)
	}
	names := slices.Sorted(maps.Keys(legacy))
	pairs := make([]string, 0, len(names))
	for _, name := range names {
		pairs = append(pairs, fmt.Sprintf("%s=%d", name, legacy[name]))
	}
	r.ExtendedResources = strings.Join(pairs, ",")
	return nil
}

// PodSecurityContext is the supported subset of a Pod security context.
type PodSecurityContext struct {
	// Privileged runs the container in privileged mode.
	// +optional
	Privileged *bool `json:"privileged,omitempty"`

	// RunAsUser is the user ID of the container process.
	// +optional
	RunAsUser *int64 `json:"runAsUser,omitempty"`

	// RunAsGroup is the group ID of the container process.
	// +optional
	RunAsGroup *int64 `json:"runAsGroup,omitempty"`
}

// ModelMount declares the model volume mount of a role. v1alpha1 supports a
// single main model; the profile fixes the in-container path while the
// ModelVersion fixes the storage strategy.
// +kubebuilder:validation:XValidation:rule="self.model == 'main' && self.readOnly == true",message="model must be 'main' and readOnly must be true"
type ModelMount struct {
	// Model is the model key; v1alpha1 fixes it to main.
	// +kubebuilder:validation:Enum=main
	Model string `json:"model"`

	// At is the in-container mount path.
	// +kubebuilder:validation:Pattern="^/"
	At string `json:"at"`

	// ReadOnly is fixed to true in v1alpha1; the model volume does not support writes.
	ReadOnly bool `json:"readOnly"`
}

// Volume is a supported subset of Kubernetes Volumes: emptyDir and hostPath.
// Each volume is mounted into the container at its At path.
// +kubebuilder:validation:XValidation:rule="(has(self.emptyDir) ? 1 : 0) + (has(self.hostPath) ? 1 : 0) == 1",message="exactly one of emptyDir or hostPath must be set"
type Volume struct {
	// Name is the volume name.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// At is the in-container mount path of the volume.
	// +kubebuilder:validation:Pattern="^/"
	At string `json:"at"`

	// EmptyDir is an empty directory volume, e.g. a Memory-backed /dev/shm.
	// +optional
	EmptyDir *EmptyDirVolume `json:"emptyDir,omitempty"`

	// HostPath is a host path volume, e.g. for InfiniBand devices.
	// +optional
	HostPath *HostPathVolume `json:"hostPath,omitempty"`
}

// EmptyDirVolume is an emptyDir volume.
type EmptyDirVolume struct {
	// Medium is the storage medium: "" is the node default (disk), Memory is
	// tmpfs. An 8Gi Memory-backed /dev/shm fits the vLLM TP>1 SHM transport.
	// +optional
	// +kubebuilder:validation:Enum="";Memory
	Medium string `json:"medium,omitempty"`

	// SizeLimit is the maximum size of the volume.
	// +optional
	SizeLimit *resource.Quantity `json:"sizeLimit,omitempty"`
}

// PodAntiAffinityPolicy is the placement strength of the service-wide
// podAntiAffinity term. The values byte-match the tokens a profile is expected
// to carry in its replicaPlacement override, so the field can be templated from
// it verbatim: policy: '{{ overrides.replicaPlacement }}'.
type PodAntiAffinityPolicy string

const (
	// PodAntiAffinityPolicyRequired is the hard spread: no two pods of the
	// service may share the topology domain
	// (requiredDuringSchedulingIgnoredDuringExecution). It is what an unset
	// policy means, so a profile that predates this field keeps its hard
	// constraint.
	PodAntiAffinityPolicyRequired PodAntiAffinityPolicy = "required"

	// PodAntiAffinityPolicyPreferred is the soft spread: the scheduler is asked
	// to spread the service's pods across the topology domains but may co-locate
	// them when there are too few (preferredDuringSchedulingIgnoredDuringExecution).
	PodAntiAffinityPolicyPreferred PodAntiAffinityPolicy = "preferred"

	// PodAntiAffinityPolicyNone injects no anti-affinity term at all: the
	// service's pods may share a topology domain.
	PodAntiAffinityPolicyNone PodAntiAffinityPolicy = "none"
)

// PodAntiAffinity is the supported pod anti-affinity subset: one term spreading
// this service's pods across the given topology domains, with the placement
// strength selected by Policy. A required Policy gives the scheduler a hard
// constraint: no two pods carrying the service label may share a topology
// domain. A preferred Policy asks for the same spread but lets the scheduler
// co-locate the pods when the domains are too few. A none Policy injects no
// term at all.
type PodAntiAffinity struct {
	// Policy is the placement strength of the term: required (the default when
	// unset, and the behaviour of every profile written before this field
	// existed) is a hard constraint, preferred is a soft one, and none injects
	// no term. It may be a template referencing overrides, e.g.
	// '{{ overrides.replicaPlacement }}'; the rendered token is validated when
	// the service is rendered, and a value that is not one of the three fails
	// the render with InvalidOverride rather than falling back to required.
	// +optional
	// +kubebuilder:validation:Pattern="^(required|preferred|none|[{]{2}[^{}]*[}]{2})$"
	Policy PodAntiAffinityPolicy `json:"policy,omitempty"`

	// TopologyKey is the domain across which the service's pods must be
	// spread, e.g. kubernetes.io/hostname. Must be a valid Kubernetes label
	// key: an optional lowercase DNS prefix followed by a lowercase name.
	// Required even when Policy is none, where it is simply unused.
	// +kubebuilder:validation:Pattern="^([a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*[/])?[a-z0-9]([-a-z0-9_.]*[a-z0-9])?$"
	TopologyKey string `json:"topologyKey"`
}

// HostPathVolume is a hostPath volume.
type HostPathVolume struct {
	// Path is the absolute host path.
	// +kubebuilder:validation:Pattern="^/"
	Path string `json:"path"`
}

// ContainerPort declares a container port.
type ContainerPort struct {
	// Name is the port name, referenced by service targetPort.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// ContainerPort is the port number.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	ContainerPort int32 `json:"containerPort"`
}

// Probes defines the startup, readiness and liveness probes.
type Probes struct {
	// Startup is the startup probe.
	// +optional
	Startup *Probe `json:"startup,omitempty"`

	// Readiness is the readiness probe.
	// +optional
	Readiness *Probe `json:"readiness,omitempty"`

	// Liveness is the liveness probe.
	// +optional
	Liveness *Probe `json:"liveness,omitempty"`
}

// Probe is a probe with exactly one of httpGet, tcpSocket or exec.
// +kubebuilder:validation:XValidation:rule="(has(self.httpGet) ? 1 : 0) + (has(self.tcpSocket) ? 1 : 0) + (has(self.exec) ? 1 : 0) == 1",message="exactly one of httpGet, tcpSocket or exec must be set"
type Probe struct {
	// HTTPGet performs an HTTP GET probe.
	// +optional
	HTTPGet *HTTPGetAction `json:"httpGet,omitempty"`

	// TCPSocket performs a TCP connect probe.
	// +optional
	TCPSocket *TCPSocketAction `json:"tcpSocket,omitempty"`

	// Exec runs a command inside the container.
	// +optional
	Exec *ExecAction `json:"exec,omitempty"`

	// InitialDelaySeconds is the delay before the first probe.
	// +optional
	InitialDelaySeconds *int32 `json:"initialDelaySeconds,omitempty"`

	// PeriodSeconds is the probe period.
	// +optional
	PeriodSeconds *int32 `json:"periodSeconds,omitempty"`

	// TimeoutSeconds is the probe timeout.
	// +optional
	TimeoutSeconds *int32 `json:"timeoutSeconds,omitempty"`

	// FailureThreshold is the consecutive failure count before giving up.
	// +optional
	FailureThreshold *int32 `json:"failureThreshold,omitempty"`
}

// HTTPGetAction performs an HTTP GET probe.
type HTTPGetAction struct {
	// Path is the HTTP path.
	// +optional
	Path string `json:"path,omitempty"`

	// Port is the port to probe, either a number or a container port name.
	Port intstr.IntOrString `json:"port"`
}

// TCPSocketAction performs a TCP connect probe.
type TCPSocketAction struct {
	// Port is the port to probe, either a number or a container port name.
	Port intstr.IntOrString `json:"port"`
}

// ExecAction runs a command inside the container: the probe succeeds when the
// command exits 0. It is the only probe type that can tell apart pods whose
// runtime role differs within one workload — e.g. a LeaderWorkerSet group in
// which the workers run the engine's headless side and serve no HTTP port.
type ExecAction struct {
	// Command is the command line run inside the container.
	// +kubebuilder:validation:MinItems=1
	Command []string `json:"command"`
}

// RoleService defines the Kubernetes Service of a role.
type RoleService struct {
	// Ports lists the Service ports.
	// +optional
	Ports []ServicePort `json:"ports,omitempty"`

	// Headless additionally creates a headless Service <isvc>-<role>-hl
	// (ClusterIP: None) for per-Pod discovery.
	// +optional
	Headless *bool `json:"headless,omitempty"`

	// Labels are added to the role's ClusterIP Service, and therefore to its
	// EndpointSlices, so a router's discovery selector can include every pool
	// of one stage (e.g. ai.cubestack.io/stage=prefill). The headless sibling
	// does not carry them: its EndpointSlice includes every worker.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// MetricsPorts names the Service ports that serve Prometheus metrics at
	// /metrics. Every listed port becomes a ServiceMonitor endpoint, and a
	// role that lists any port is scraped even when it is the profile endpoint
	// role — the PD router exposes /metrics on its API port and must not be
	// dropped just because other roles share that port. Roles that list no
	// port keep the legacy behavior: they are scraped only when their Service
	// declares endpoint.portName and they are not the excluded endpoint role.
	// +optional
	// +listType=set
	// +kubebuilder:validation:items:MinLength=1
	MetricsPorts []string `json:"metricsPorts,omitempty"`
}

// ServicePort is a Service port.
type ServicePort struct {
	// Name is the port name, referenced by endpoint.portName.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Port is the Service port number.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`

	// TargetPort is the target port, either a number or a container port name.
	// +optional
	TargetPort *intstr.IntOrString `json:"targetPort,omitempty"`
}

// Role defines one workload of the profile. The generated resources are named
// <isvc>-<role>; the role name is the reference anchor for endpoint.role,
// dependsOn and templates.
type Role struct {
	// Name is the role name, unique within the profile.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// DependsOn lists roles that must be ready before this one is created,
	// forming a DAG.
	// +optional
	DependsOn []string `json:"dependsOn,omitempty"`

	// Workload defines the instance count and in-group topology.
	Workload Workload `json:"workload"`

	// PodTemplate is the Pod template of the role.
	PodTemplate PodTemplate `json:"podTemplate"`

	// NodeSelector additionally constrains this role's pods to the nodes
	// carrying the declared labels. The value is a comma-separated list of
	// Kubernetes label pairs, "key=value[,key=value...]", and may be a template
	// referencing overrides, e.g. '{{ overrides.prefill_nodeSelector }}'. The
	// console renders such a template as a single- or multi-select node picker
	// and writes kubernetes.io/hostname=<node> for each selected node, so end
	// users choose nodes rather than composing pairs. A resolved entry that is
	// not a valid pair fails the render with InvalidOverride. When a key has
	// several values the selection becomes a required nodeAffinity In term,
	// since a nodeSelector map cannot express "either node". It is merged into
	// the role's podTemplate.nodeSelector after the profile-level
	// spec.nodeSelector, so it wins on a key conflict, and an empty value adds
	// no selector at all. Unlike spec.nodeSelector it applies to this role
	// only — the per-role knob of a profile whose roles may live in different
	// node pools.
	// +optional
	// +kubebuilder:validation:Pattern="^([^{}=]+=[^{}=]+(,[^{}=]+=[^{}=]+)*|[{]{2}[^{}]*[}]{2})$"
	NodeSelector string `json:"nodeSelector,omitempty"`

	// Service defines the role's Kubernetes Service.
	// +optional
	Service *RoleService `json:"service,omitempty"`
}

// EndpointSpec selects the role serving as the service endpoint.
type EndpointSpec struct {
	// Role is the endpoint role name; it must exist in roles and define a service.
	// +kubebuilder:validation:MinLength=1
	Role string `json:"role"`

	// PortName is the endpoint Service port name; defaults to http.
	// +optional
	// +kubebuilder:default:=http
	PortName string `json:"portName,omitempty"`
}

// ReadinessPolicy aggregates the service readiness condition.
// +kubebuilder:validation:XValidation:rule="self.requireAllRoles == true",message="requireAllRoles is fixed to true in v1alpha1"
type ReadinessPolicy struct {
	// RequireAllRoles requires all roles' workloads and Pods to be ready
	// before the InferenceService is marked Ready; fixed to true in v1alpha1.
	// +kubebuilder:default:=true
	RequireAllRoles bool `json:"requireAllRoles"`
}

// InferenceRuntimeProfileSpec defines the desired state of InferenceRuntimeProfile.
type InferenceRuntimeProfileSpec struct {
	// Engine identifies the inference engine and its validated version.
	Engine Engine `json:"engine"`

	// ModelRequirements declares the supported model architectures and quantizations.
	ModelRequirements ModelRequirements `json:"modelRequirements"`

	// Vars are admin-defined template constants, referenced as {{ profile.vars.<key> }}.
	// +optional
	Vars map[string]string `json:"vars,omitempty"`

	// Assets lists the ConfigMap templates used by the profile.
	// +optional
	Assets []Asset `json:"assets,omitempty"`

	// Overrides declares the user-adjustable parameters.
	// +optional
	Overrides []Override `json:"overrides,omitempty"`

	// Roles defines the workloads of the profile.
	// +kubebuilder:validation:MinItems=1
	Roles []Role `json:"roles"`

	// Endpoint selects the role serving as the service endpoint.
	Endpoint EndpointSpec `json:"endpoint"`

	// NodeSelector additionally constrains every pod of this service (of every
	// role) to the nodes carrying the declared labels. The value is a
	// comma-separated list of Kubernetes label pairs, "key=value[,key=value...]",
	// and may be a template referencing overrides, e.g.
	// '{{ overrides.nodeSelector }}'; the console renders such a template as a
	// single- or multi-select node picker and writes
	// kubernetes.io/hostname=<node> for each selected node, so end users choose
	// nodes rather than composing pairs. A resolved entry that is not a valid
	// pair fails the render with InvalidOverride. When a key has several values
	// the selection becomes a required nodeAffinity In term, since a
	// nodeSelector map cannot express "either node". It is a string rather than
	// a map because the label's key belongs to the cluster and not to the
	// profile: a site that splits its nodes into pools names the pool itself,
	// whereas the keys of podTemplate.nodeSelector are fixed by the profile
	// author. The pairs are merged into every role's nodeSelector — a plain AND
	// with the per-role GPU type pin, which they must not contradict — and an
	// empty value adds no selector at all, which is what every profile that
	// leaves the field unset does. A role's own nodeSelector merges after this
	// one, so it wins on a shared key.
	// +optional
	// +kubebuilder:validation:Pattern="^([^{}=]+=[^{}=]+(,[^{}=]+=[^{}=]+)*|[{]{2}[^{}]*[}]{2})$"
	NodeSelector string `json:"nodeSelector,omitempty"`

	// PodAntiAffinity places this service's pods (of every role) across the
	// given topology domains, with the strength selected by Policy: a required
	// policy keeps no two pods of the service on one domain, a preferred policy
	// spreads them only where the domains allow it, and a none policy places
	// them freely. The label selector is fixed by the platform to the service
	// itself.
	// +optional
	PodAntiAffinity *PodAntiAffinity `json:"podAntiAffinity,omitempty"`

	// ReadinessPolicy aggregates the service readiness condition.
	// +optional
	ReadinessPolicy *ReadinessPolicy `json:"readinessPolicy,omitempty"`
}

// InferenceRuntimeProfileStatus defines the observed state of InferenceRuntimeProfile.
type InferenceRuntimeProfileStatus struct {
	// UsedBy lists the InferenceServices currently referencing this
	// InferenceRuntimeProfile.
	// +optional
	UsedBy []ObjectRef `json:"usedBy,omitempty"`

	// conditions represent the current state of the InferenceRuntimeProfile resource.
	// Each condition has a unique type and reflects the status of a specific aspect of the resource.
	//
	// Standard condition types include (see conditions.go for the constants):
	// - ConditionAssetsResolved: explicit assets[].configMapRef.name exist in cubestack-system
	//   (catalog slot assets resolve per service through the GPU catalog)
	// - ConditionInUse: the InferenceRuntimeProfile is referenced by at least one InferenceService
	//
	// The status of each condition is one of True, False, or Unknown.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=irp
// +kubebuilder:printcolumn:name="Engine",type=string,JSONPath=".spec.engine.name"

// InferenceRuntimeProfile is the Schema for the inferenceruntimeprofiles API
type InferenceRuntimeProfile struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of InferenceRuntimeProfile
	// +required
	Spec InferenceRuntimeProfileSpec `json:"spec"`

	// status defines the observed state of InferenceRuntimeProfile
	// +optional
	Status InferenceRuntimeProfileStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// InferenceRuntimeProfileList contains a list of InferenceRuntimeProfile
type InferenceRuntimeProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []InferenceRuntimeProfile `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &InferenceRuntimeProfile{}, &InferenceRuntimeProfileList{})
		return nil
	})
}
