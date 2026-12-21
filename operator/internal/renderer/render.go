package renderer

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/validate/content"
	"k8s.io/apimachinery/pkg/util/intstr"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	// modelMain is the model name of the primary model mount.
	modelMain = "main"
	// overridesNamespace is the variable namespace of the resolved overrides.
	overridesNamespace = "overrides"
	// roceResource is the shared RDMA resource a RoCE fabric requests. Unlike
	// an InfiniBand device, RoCE reaches the host's RDMA NIC through the host
	// network namespace, so a Pod requesting it needs host networking.
	roceResource = "rdma/roce_shared_devices"
)

// Result is the outcome of a full render: resolved overrides, per-role
// workload structure and rendered pod templates, rendered asset data, and the
// resolved source ConfigMap of every asset. Errors is empty when the render
// succeeds; any error means the Rendered condition is False with the first
// error's reason.
type Result struct {
	Overrides map[string]string
	Roles     []RenderedRole
	Assets    map[string]map[string]string
	Errors    []Error

	// AssetSources is the source ConfigMap name of every asset, keyed by asset
	// name. It is the controller-resolved source (an explicit configMapRef or a
	// catalog entrypoint slot) and is hashed into the pod template so a catalog
	// repoint to a different source rolls the workload even when the rendered
	// content is identical.
	AssetSources map[string]string

	// PodAntiAffinityPolicy is the rendered placement policy of the profile's
	// podAntiAffinity (design §3.2): "required", "preferred" or "none". It is
	// empty when the profile declares no podAntiAffinity at all; a declared
	// podAntiAffinity whose policy is unset renders as "required", the
	// behaviour of every profile written before the policy existed.
	PodAntiAffinityPolicy string
}

// RenderedRole is one profile role with the workload structure resolved and
// the pod template's templated fields rendered. GroupSize is 0 for Deployments.
type RenderedRole struct {
	Name        string
	Replicas    int64
	GroupSize   int64
	PodTemplate aiv1alpha1.PodTemplate

	// Rollout is the resolved rollout strategy of the role's workload; nil
	// keeps the fixed maxSurge=0 / maxUnavailable=1 default. Values are
	// resolved from overrides and validated at render time.
	Rollout *aiv1alpha1.Rollout

	// UsesCredentials is true when the role's pod template referenced
	// {{ model.credentialsPath }}: the controller injects the S3 credentials
	// volume only into these roles (design §4.5).
	UsesCredentials bool

	// NodeAffinityRequirements are the multi-value node selections resolved
	// from the service-level and role-level nodeSelector templates: the
	// controller renders each as a required nodeAffinity In term. A selection
	// naming one value per label is a plain podTemplate.nodeSelector entry
	// instead, because a nodeSelector map can only express equality.
	NodeAffinityRequirements []NodeAffinityRequirement

	// ExtendedResources is the resolved podTemplate.resources.extendedResources
	// declaration: the extended resource name → count map the controller writes
	// to the container's requests and limits. Nil when the role declares none
	// or the resolved value is empty.
	ExtendedResources map[string]int64
}

// NodeAffinityRequirement is a required nodeAffinity In term: the node's label
// value must be one of Values.
type NodeAffinityRequirement struct {
	Label  string
	Values []string
}

// Render renders the full profile for one InferenceService: validates and
// resolves the overrides, resolves the workload structure (replicas, group
// size), renders the pod template templated fields, and renders the asset
// data in the service-level context. models maps each role to its resolved
// ModelVersion (absent for a role without a spec.modelRefs entry); a role's
// {{ model.* }} resolves from its own entry, while the service-level asset
// context resolves only when the service has one distinct model. runtimes is
// the controller's resolved per-role runtime (vendor, GPU type and effective
// image); gpuResources is the extended resource name of every GPU type the
// platform catalog declares, so an extendedResources pair can never request a
// GPU outside gpuPerPod; and assetSources is the resolved source ConfigMap of
// every asset, echoed into Result for the controller's hashing.
func Render(isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, models map[string]*aiv1alpha1.ModelVersion, assetData map[string]map[string]string, runtimes map[string]RoleRuntime, gpuResources map[string]bool, assetSources map[string]string) Result {
	res := Result{
		Overrides:    map[string]string{},
		Assets:       make(map[string]map[string]string),
		AssetSources: assetSources,
	}

	overrides, errs := ResolveOverrides(profile.Spec.Overrides, isvc.Spec.Overrides)
	res.Overrides = overrides
	res.Errors = append(res.Errors, errs...)
	res.Errors = append(res.Errors, validateUserEnvRoles(profile, isvc.Spec.Env)...)

	routeVars := routeVars(isvc.Spec.Route)
	serviceVars := serviceVars(isvc)

	// Pre-build the per-role serviceName map for roles.<name>.serviceName.
	serviceNames := make(map[string]string, len(profile.Spec.Roles))
	for _, role := range profile.Spec.Roles {
		serviceNames[role.Name] = fmt.Sprintf("%s-%s", isvc.Name, role.Name)
	}

	declared := make(map[string]bool, len(profile.Spec.Overrides))
	for _, ov := range profile.Spec.Overrides {
		declared[ov.Name] = true
	}

	ctx := &renderContext{
		overrides:    overrides,
		declared:     declared,
		service:      serviceVars,
		route:        routeVars,
		profileVars:  profile.Spec.Vars,
		serviceNames: serviceNames,
	}

	// The placement policy and the node selector are each a single profile-level
	// value — one declaration covers every role — so they are rendered once here
	// rather than per role.
	res.PodAntiAffinityPolicy, res.Errors = resolvePodAntiAffinity(ctx, profile.Spec.PodAntiAffinity, res.Errors)
	var serviceSelector nodeSelection
	serviceSelector, res.Errors = resolveNodeSelector(ctx, "", profile.Spec.NodeSelector, res.Errors)

	// Roles: structure first, then pod template. Errors accumulate; later
	// fields are still rendered so the message aggregates all failures.
	for i := range profile.Spec.Roles {
		role := profile.Spec.Roles[i]
		rr := RenderedRole{Name: role.Name, PodTemplate: role.PodTemplate}
		// The runtime's effective image is the controller's decision: when it
		// resolved one it wins over the profile's declared image.
		rt := runtimes[role.Name]
		if rt.Image != "" {
			rr.PodTemplate.Image = rt.Image
		}
		rr.Replicas, res.Errors = resolveReplicas(ctx, role.Name, role.Workload.Replicas, res.Errors)
		rr.Rollout, res.Errors = resolveRollout(ctx, role.Name, role.Workload.Rollout, res.Errors)

		roleV := &roleVars{name: role.Name}
		if role.Workload.Kind == aiv1alpha1.WorkloadKindLeaderWorkerSet && role.Workload.Group != nil {
			rr.GroupSize, res.Errors = resolveReplicas(ctx, role.Name, &role.Workload.Group.Size, res.Errors)
			roleV.groupSize = strconv.FormatInt(rr.GroupSize, 10)
		}
		for _, m := range role.PodTemplate.Mounts {
			if m.Model == modelMain {
				roleV.modelPath = m.At
				break
			}
		}
		// The role's {{ model.* }} and model.path/credentialsPath resolve from
		// its own spec.modelRefs entry. A role without an entry has no model:
		// referencing any model variable is ModelNotAssigned.
		roleModel := models[role.Name]
		setModelContext(ctx, roleModel)
		// S3 strategy: the engine consumes the model by URI — the role never
		// mounts it, and {{ model.path }} resolves to the uri for the role's
		// model. (A profile declaring mounts[] with a role's S3 ModelVersion
		// is rejected at Resolved, so the two never combine here.)
		if roleV.modelPath == "" && roleModel != nil &&
			roleModel.Spec.Storage.Strategy == aiv1alpha1.StorageStrategyS3 && roleModel.Spec.Storage.S3 != nil {
			roleV.modelPath = roleModel.Spec.Storage.S3.URI
		}
		ctx.role = roleV
		rr.PodTemplate, res.Errors = renderPodTemplate(ctx, rr.PodTemplate, res.Errors)
		rr.ExtendedResources, res.Errors = resolveExtendedResources(ctx, role.Name, rr.PodTemplate.Resources, gpuResources, res.Errors)
		// RoCE reaches the host's RDMA device through the host network
		// namespace, so a role that requests the RoCE resource gets host
		// networking and the DNS policy that keeps cluster DNS working there.
		// The rule follows the role's own resolved extendedResources: in a PD
		// profile both prefill and decode request it, a standard profile
		// applies it to its single GPU role, and a role requesting something
		// else (or no extended resource at all, such as the router) is left on
		// the pod network.
		if n, ok := rr.ExtendedResources[roceResource]; ok && n > 0 {
			hostNetwork := true
			rr.PodTemplate.HostNetwork = &hostNetwork
			rr.PodTemplate.DNSPolicy = corev1.DNSClusterFirstWithHostNet
		}
		rr.UsesCredentials = roleV.usesCredentials
		// The service-level selection merges before the role-level one so that a
		// pair naming the vendor product label goes through the conflict rule
		// below; the role-level selection wins a shared key. Materialization
		// happens after injectModelSelector so the conflict rule sees the
		// multi-value selections too.
		var roleSelector nodeSelection
		roleSelector, res.Errors = resolveNodeSelector(ctx, role.Name, role.NodeSelector, res.Errors)
		selector := mergeNodeSelections(serviceSelector, roleSelector)
		res.Errors = injectModelSelector(&rr, rt, selector, res.Errors)
		// A multi-value selection replaces any podTemplate entry for the same
		// key: keeping it would AND an equality with the In term, which no node
		// can satisfy. The gpuType pin is the exception — it is what keeps the
		// role on its GPU type when the selection spans several.
		modelPinLabel := ""
		if roleRequestsGPU(&rr, rt) {
			modelPinLabel = rt.ProductLabel
		}
		for label, values := range selector {
			if len(values) > 1 && label != modelPinLabel {
				delete(rr.PodTemplate.NodeSelector, label)
			}
		}
		finalizeNodeSelector(&rr, selector)
		// A role that will receive the injected S3 credentials volume must not
		// declare a podTemplate volume of the same name: the pod template would
		// carry two volumes named model-credentials and Kubernetes would reject
		// it at apply time (design §4.5).
		if roleV.usesCredentials {
			for _, v := range rr.PodTemplate.Volumes {
				if v.Name == aiv1alpha1.ModelCredentialsVolumeName {
					res.Errors = append(res.Errors, Error{
						Reason: ReasonReservedVolumeName,
						Msg:    fmt.Sprintf("role %q declares volume %q which is reserved for the S3 credentials copy", role.Name, v.Name),
					})
					break
				}
			}
		}
		mergeUserEnv(&rr.PodTemplate, isvc.Spec.Env, role.Name)
		res.Roles = append(res.Roles, rr)
	}
	ctx.role = nil
	// Assets: service-level context only, so {{ model.* }} in asset data
	// resolves only when the whole service agrees on one ModelVersion.
	serviceModel, single := singleDistinctModel(models)
	setModelContext(ctx, serviceModel)
	ctx.modelPresent = single

	// Assets: service-level context only. Errors from the overrides and role
	// phases accumulate into res.Errors; each asset string only appends. The
	// asset data keys are sorted so the error order — and therefore the
	// Rendered condition reason — is deterministic across reconciles.
	for _, asset := range profile.Spec.Assets {
		data := assetData[asset.Name]
		keys := make([]string, 0, len(data))
		for k := range data {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		rendered := make(map[string]string, len(data))
		for _, k := range keys {
			var errs []Error
			rendered[k], errs = renderString(ctx, data[k], assetAllowed)
			res.Errors = append(res.Errors, errs...)
		}
		res.Assets[asset.Name] = rendered
	}

	return res
}

// serviceVars are the service-level variables: name and namespace.
func serviceVars(isvc *aiv1alpha1.InferenceService) map[string]string {
	return map[string]string{"name": isvc.Name, "namespace": isvc.Namespace}
}

func modelVars(model *aiv1alpha1.ModelVersion) map[string]string {
	return map[string]string{
		"name":         model.Spec.Model,
		"version":      model.Spec.Version,
		"architecture": model.Spec.Architecture,
		"quantization": model.Spec.Quantization,
	}
}

// modelVarsOf returns the model.<name> values of mv, empty when mv is nil.
func modelVarsOf(mv *aiv1alpha1.ModelVersion) map[string]string {
	if mv == nil {
		return map[string]string{}
	}
	return modelVars(mv)
}

// singleDistinctModel returns the service's only distinct ModelVersion. ok is
// false when the role map carries several distinct models (or none): the
// service-level contexts then have no single model to resolve model.* from.
func singleDistinctModel(models map[string]*aiv1alpha1.ModelVersion) (*aiv1alpha1.ModelVersion, bool) {
	var one *aiv1alpha1.ModelVersion
	for _, mv := range models {
		if mv == nil {
			continue
		}
		if one == nil {
			one = mv
			continue
		}
		if mv.Name != one.Name {
			return nil, false
		}
	}
	return one, one != nil
}

// routeVars renders the route.<name> variables of the templates. The defaults
// mirror the RouteSpec CRD defaults: an unset timeoutSeconds caps nothing and
// an unset idleTimeoutSeconds bounds the stream at 300s.
func routeVars(route *aiv1alpha1.RouteSpec) map[string]string {
	if route == nil {
		return map[string]string{"publish": "false", "modelName": "", "timeoutSeconds": "0", "idleTimeoutSeconds": "300"}
	}
	timeout := "0"
	if route.TimeoutSeconds != nil {
		timeout = strconv.FormatInt(*route.TimeoutSeconds, 10)
	}
	idle := "300"
	if route.IdleTimeoutSeconds != nil {
		idle = strconv.FormatInt(*route.IdleTimeoutSeconds, 10)
	}
	return map[string]string{
		"publish":            strconv.FormatBool(route.Published()),
		"modelName":          route.ModelName,
		"timeoutSeconds":     timeout,
		"idleTimeoutSeconds": idle,
	}
}

// renderContext carries the variable namespaces of one render.
type renderContext struct {
	overrides    map[string]string
	declared     map[string]bool
	service      map[string]string
	model        map[string]string
	route        map[string]string
	profileVars  map[string]string
	serviceNames map[string]string
	// modelPresent reports whether the current context has a model: the role's
	// own spec.modelRefs entry in a role context, or the service's single
	// distinct model in the service-level (asset data) context. A context
	// without one resolves no model.* variable (ModelNotAssigned in a role,
	// ModelAmbiguous in asset data).
	modelPresent bool
	// storageStrategy and s3CredentialsSet describe the current model's
	// storage for model.path/model.credentialsPath.
	storageStrategy  aiv1alpha1.StorageStrategy
	s3CredentialsSet bool
	// role is the role currently being rendered; nil in service-level
	// contexts (asset data).
	role *roleVars
}

// setModelContext points the render context at mv: the model.<name> values and
// the storage facts behind model.path/model.credentialsPath. A nil mv leaves
// the context without a model.
func setModelContext(ctx *renderContext, mv *aiv1alpha1.ModelVersion) {
	ctx.model = modelVarsOf(mv)
	ctx.modelPresent = mv != nil
	ctx.storageStrategy = ""
	ctx.s3CredentialsSet = false
	if mv == nil {
		return
	}
	ctx.storageStrategy = mv.Spec.Storage.Strategy
	ctx.s3CredentialsSet = mv.Spec.Storage.Strategy == aiv1alpha1.StorageStrategyS3 &&
		mv.Spec.Storage.S3 != nil && mv.Spec.Storage.S3.CredentialsRef != nil
}

// mergeNodeSelections combines the service-level and role-level selections:
// the service-level one applies to every role (which nodes the service runs on
// is a property of the service, and a CPU-only role quietly left off the pool
// the service was pinned to would be a surprise rather than a feature), and the
// role-level one wins a shared key. Values are kept as a list here — whether
// they become a nodeSelector entry or a nodeAffinity term is decided in
// finalizeNodeSelector.
func mergeNodeSelections(base, override nodeSelection) nodeSelection {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	merged := make(nodeSelection, len(base)+len(override))
	maps.Copy(merged, base)
	maps.Copy(merged, override)
	return merged
}

// finalizeNodeSelector materializes a rendered selection into the pod template:
// a key with one value is a nodeSelector entry (equality), a key with several
// values is a required nodeAffinity In term (a nodeSelector map cannot express
// "one of"). Keys are sorted so the rendered result is deterministic.
func finalizeNodeSelector(rr *RenderedRole, sel nodeSelection) {
	if len(sel) == 0 {
		return
	}
	keys := make([]string, 0, len(sel))
	for k := range sel {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, label := range keys {
		values := sel[label]
		if len(values) == 1 {
			if rr.PodTemplate.NodeSelector == nil {
				rr.PodTemplate.NodeSelector = make(map[string]string, len(sel))
			}
			rr.PodTemplate.NodeSelector[label] = values[0]
			continue
		}
		rr.NodeAffinityRequirements = append(rr.NodeAffinityRequirements, NodeAffinityRequirement{Label: label, Values: values})
	}
}

// roleRequestsGPU reports whether the role requests GPUs, and so must be
// constrained to its model's nodes: through gpuPerPod, or through the GPU
// resource its runtime resolved (an sGPU profile declaring its slice in
// extendedResources). A CPU-only role — no resolved GPU type, hence no
// resolved resource either — stays unconstrained.
func roleRequestsGPU(rr *RenderedRole, rt RoleRuntime) bool {
	if rt.GPUType == "" {
		return false
	}
	if rr.PodTemplate.Resources != nil && rr.PodTemplate.Resources.GPUPerPod != nil {
		return true
	}
	return rt.Resource != ""
}

// injectModelSelector pins the role's scheduling to its resolved GPU type
// (design §3.2/§5.2: the gpuType is the single product value the catalog
// resolved): it merges a nodeSelector entry on the catalog entry's product
// label into the pod template. A node selector pinning that label to another
// value is a ModelSchedulingConflict: the merge would render a pod that can
// never be scheduled, and the immutable profile must fail at the Rendered
// stage. The pin may be the role's own podTemplate.nodeSelector, the
// service-level or role-level nodeSelector template (single value or a
// multi-value selection, whose In term is AND-combined with the pin). A
// role that requests no GPUs (no gpuPerPod and no resolved GPU resource, or no
// resolved GPU type) is left unconstrained.
func injectModelSelector(rr *RenderedRole, rt RoleRuntime, sel nodeSelection, errs []Error) []Error {
	if !roleRequestsGPU(rr, rt) {
		return errs
	}
	label := rt.ProductLabel
	gpuType := rt.GPUType

	if pinned, ok := rr.PodTemplate.NodeSelector[label]; ok && pinned != gpuType {
		return append(errs, Error{
			Reason: ReasonModelSchedulingConflict,
			Msg: fmt.Sprintf("role %q node selector pins %q to %q, which contradicts the resolved GPU type %q",
				rr.Name, label, pinned, gpuType),
		})
	}

	// A selection on the product label is either a map pin (one value, checked
	// above after materialization) or a nodeAffinity In term (several values).
	// The term is AND-combined with the GPU type pin, so it must contain the
	// gpuType or the pod could never be scheduled.
	if selected, ok := sel[label]; ok {
		if len(selected) == 1 {
			if selected[0] != gpuType {
				return append(errs, Error{
					Reason: ReasonModelSchedulingConflict,
					Msg: fmt.Sprintf("role %q node selector pins %q to %q, which contradicts the resolved GPU type %q",
						rr.Name, label, selected[0], gpuType),
				})
			}
		} else if !slices.Contains(selected, gpuType) {
			return append(errs, Error{
				Reason: ReasonModelSchedulingConflict,
				Msg: fmt.Sprintf("role %q node selector restricts %q to %v, none of which is the resolved GPU type %q",
					rr.Name, label, selected, gpuType),
			})
		}
	}

	if rr.PodTemplate.NodeSelector == nil {
		rr.PodTemplate.NodeSelector = map[string]string{}
	}
	rr.PodTemplate.NodeSelector[label] = gpuType
	return errs
}

// roleVars are the role-level variables of the current role.
type roleVars struct {
	name      string
	groupSize string // "" for Deployment roles
	modelPath string // "" when the role declares no model:main mount
	// usesCredentials is set when the role referenced {{ model.credentialsPath }}
	// and it resolved: the role then needs the S3 credentials volume injected.
	usesCredentials bool
}

// allowedFunc reports whether a variable namespace is allowed in the current
// field context; it also decides the PhaseViolation error.
type allowedFunc func(namespace string) bool

// workloadAllowed allows only overrides in workload structure fields.
func workloadAllowed(namespace string) bool { return namespace == overridesNamespace }

// assetAllowed allows only the service-level namespaces in asset data.
func assetAllowed(namespace string) bool {
	switch namespace {
	case "model", "service", overridesNamespace, "profile", "route":
		return true
	}
	return false
}

// podTemplateAllowed allows the full variable set.
func podTemplateAllowed(namespace string) bool { return true }

// renderString substitutes every {{ path }} placeholder in s, resolving the
// variable against the context and the field's allowed namespaces.
func renderString(ctx *renderContext, s string, allowed allowedFunc) (string, []Error) {
	var b strings.Builder
	b.Grow(len(s))
	var errs []Error
	rest := s
	for {
		open := strings.Index(rest, "{{")
		if open < 0 {
			b.WriteString(rest)
			break
		}
		b.WriteString(rest[:open])
		afterOpen := rest[open+2:]
		close := strings.Index(afterOpen, "}}")
		if close < 0 {
			errs = append(errs, Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("unclosed placeholder in %q", s)})
			b.WriteString(rest[open:])
			break
		}
		path := strings.TrimSpace(afterOpen[:close])
		value, err := resolve(ctx, path, allowed)
		if err != nil {
			errs = append(errs, *err)
			b.WriteString(rest[open : open+2+close+2])
		} else {
			b.WriteString(value)
		}
		rest = afterOpen[close+2:]
	}
	return b.String(), errs
}

// resolve resolves one dotted variable path against the context.
func resolve(ctx *renderContext, path string, allowed allowedFunc) (string, *Error) {
	parts := strings.Split(path, ".")
	if len(parts) < 2 || parts[0] == "" {
		return "", &Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("invalid placeholder %q", path)}
	}
	ns := parts[0]
	if !allowed(ns) {
		return "", &Error{Reason: ReasonPhaseViolation, Msg: fmt.Sprintf("variable %q is not allowed in this context", path)}
	}

	switch ns {
	case overridesNamespace:
		return resolveOverridesVar(ctx, parts, path)
	case "service":
		return resolveServiceVar(ctx, parts, path)
	case "model":
		return resolveModelVar(ctx, parts, path)
	case "route":
		return resolveRouteVar(ctx, parts, path)
	case "profile":
		return resolveProfileVar(ctx, parts, path)
	case "role":
		return resolveRoleVar(ctx, path)
	case "roles":
		return resolveRolesVar(ctx, parts, path)
	default:
		return "", &Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("unknown variable namespace %q", ns)}
	}
}

// resolveOverridesVar resolves an overrides.<name> variable.
func resolveOverridesVar(ctx *renderContext, parts []string, path string) (string, *Error) {
	if len(parts) != 2 {
		return "", &Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("unknown variable %q", path)}
	}
	if v, ok := ctx.overrides[parts[1]]; ok {
		return v, nil
	}
	if !ctx.declared[parts[1]] {
		return "", &Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("override %q is not declared by the profile", parts[1])}
	}
	return "", &Error{Reason: ReasonInvalidOverride, Msg: fmt.Sprintf("override %q has no value (no user value and no default)", parts[1])}
}

// resolveServiceVar resolves a service.<name> variable.
func resolveServiceVar(ctx *renderContext, parts []string, path string) (string, *Error) {
	if len(parts) != 2 {
		return "", &Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("unknown variable %q", path)}
	}
	if v, ok := ctx.service[parts[1]]; ok {
		return v, nil
	}
	return "", &Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("unknown variable %q", path)}
}

// resolveModelVar resolves a model.<name> variable; model.path is resolved
// per-role from the role's model:main mount.
func resolveModelVar(ctx *renderContext, parts []string, path string) (string, *Error) {
	if len(parts) != 2 {
		return "", &Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("unknown variable %q", path)}
	}
	if parts[1] == "path" {
		if ctx.role == nil {
			return "", &Error{Reason: ReasonPhaseViolation, Msg: fmt.Sprintf("variable %q is not available in this context", path)}
		}
		if !ctx.modelPresent {
			return "", &Error{Reason: ReasonModelNotAssigned, Msg: fmt.Sprintf("role %q references {{ model.path }} but has no spec.modelRefs entry", ctx.role.name)}
		}
		if ctx.role.modelPath == "" {
			return "", &Error{Reason: ReasonModelNotMounted, Msg: fmt.Sprintf("role %q references {{ model.path }} but declares no model:main mount", ctx.role.name)}
		}
		return ctx.role.modelPath, nil
	}
	if parts[1] == "credentialsPath" {
		if ctx.role == nil {
			return "", &Error{Reason: ReasonPhaseViolation, Msg: fmt.Sprintf("variable %q is not available in this context", path)}
		}
		if !ctx.modelPresent {
			return "", &Error{Reason: ReasonModelNotAssigned, Msg: fmt.Sprintf("role %q references {{ model.credentialsPath }} but has no spec.modelRefs entry", ctx.role.name)}
		}
		if ctx.storageStrategy != aiv1alpha1.StorageStrategyS3 {
			return "", &Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("role %q references {{ model.credentialsPath }} but the model storage strategy is not S3", ctx.role.name)}
		}
		if !ctx.s3CredentialsSet {
			return "", &Error{Reason: ReasonModelCredentialsUnresolved, Msg: fmt.Sprintf("role %q references {{ model.credentialsPath }} but the ModelVersion sets no storage.s3.credentialsRef", ctx.role.name)}
		}
		ctx.role.usesCredentials = true
		return aiv1alpha1.ModelCredentialsFilePath, nil
	}
	if v, ok := ctx.model[parts[1]]; ok {
		return v, nil
	}
	if !ctx.modelPresent {
		if ctx.role != nil {
			return "", &Error{Reason: ReasonModelNotAssigned, Msg: fmt.Sprintf("role %q references %q but has no spec.modelRefs entry", ctx.role.name, path)}
		}
		return "", &Error{Reason: ReasonModelAmbiguous, Msg: fmt.Sprintf(
			"variable %q is not available in asset data: the service does not resolve exactly one distinct model", path)}
	}
	return "", &Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("unknown variable %q", path)}
}

// resolveRouteVar resolves a route.<name> variable.
func resolveRouteVar(ctx *renderContext, parts []string, path string) (string, *Error) {
	if len(parts) != 2 {
		return "", &Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("unknown variable %q", path)}
	}
	if v, ok := ctx.route[parts[1]]; ok {
		return v, nil
	}
	return "", &Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("unknown variable %q", path)}
}

// resolveProfileVar resolves a profile.vars.<name> variable.
func resolveProfileVar(ctx *renderContext, parts []string, path string) (string, *Error) {
	if len(parts) == 3 && parts[1] == "vars" {
		if v, ok := ctx.profileVars[parts[2]]; ok {
			return v, nil
		}
	}
	return "", &Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("unknown variable %q", path)}
}

// resolveRoleVar resolves a role.<name> variable of the current role.
func resolveRoleVar(ctx *renderContext, path string) (string, *Error) {
	if ctx.role == nil {
		return "", &Error{Reason: ReasonPhaseViolation, Msg: fmt.Sprintf("variable %q is not available in this context", path)}
	}
	switch path {
	case "role.name":
		return ctx.role.name, nil
	case "role.group.size":
		if ctx.role.groupSize == "" {
			return "", &Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("role %q has no group size", ctx.role.name)}
		}
		return ctx.role.groupSize, nil
	}
	return "", &Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("unknown variable %q", path)}
}

// resolveRolesVar resolves a roles.<name>.serviceName variable.
func resolveRolesVar(ctx *renderContext, parts []string, path string) (string, *Error) {
	if len(parts) == 3 && parts[2] == "serviceName" {
		if v, ok := ctx.serviceNames[parts[1]]; ok {
			return v, nil
		}
	}
	return "", &Error{Reason: ReasonUnknownPlaceholder, Msg: fmt.Sprintf("unknown variable %q", path)}
}

// resolveReplicas renders a workload structure field (replicas or group size)
// and parses it as an integer. Only overrides.* is allowed in these fields.
func resolveReplicas(ctx *renderContext, roleName string, field *intstr.IntOrString, errs []Error) (int64, []Error) {
	if field == nil {
		return 1, errs // default replicas
	}
	if field.Type == intstr.Int {
		return int64(field.IntValue()), errs
	}
	rendered, renderErrs := renderString(ctx, field.StrVal, workloadAllowed)
	errs = append(errs, renderErrs...)
	if len(renderErrs) > 0 {
		return 0, errs
	}
	n, err := strconv.ParseInt(strings.TrimSpace(rendered), 10, 64)
	if err != nil {
		return 0, append(errs, Error{Reason: ReasonInvalidOverride, Msg: fmt.Sprintf("replicas of role %q does not resolve to an integer: %q", roleName, rendered)})
	}
	// The value lands in an int32 spec field (Deployment and LWS both use
	// *int32 for replicas and size); out-of-range values would wrap silently.
	if n > math.MaxInt32 || n < math.MinInt32 {
		return 0, append(errs, Error{Reason: ReasonInvalidOverride, Msg: fmt.Sprintf("replicas of role %q value %d exceeds the Kubernetes int32 range", roleName, n)})
	}
	return n, errs
}

// resolveRollout renders the role's rollout strategy and validates the values
// Kubernetes actually receives: the declared fields are resolved, the defaults
// (maxSurge 0, maxUnavailable 1) are applied to the missing ones, and the
// effective pair must not be zero/zero — Kubernetes rejects that combination.
// Percentages are integers no greater than 100 (both Deployment validation and
// the LWS webhook reject more; LWS rejects it for either field). A nil rollout
// stays nil so the controller writes its fixed default. Only overrides.* is
// allowed in the templated form, like the other workload structure fields.
func resolveRollout(ctx *renderContext, roleName string, in *aiv1alpha1.Rollout, errs []Error) (*aiv1alpha1.Rollout, []Error) {
	if in == nil {
		return nil, errs
	}
	type resolved struct {
		value    *intstr.IntOrString
		declared bool
		num      int64
	}
	out := &aiv1alpha1.Rollout{}
	resolve := func(field *intstr.IntOrString, name string) (resolved, bool) {
		if field == nil {
			return resolved{}, true
		}
		var value *intstr.IntOrString
		var num int64
		if field.Type == intstr.Int {
			if field.IntValue() < 0 {
				errs = append(errs, Error{Reason: ReasonInvalidRollout, Msg: fmt.Sprintf(
					"rollout.%s of role %q is negative: %d", name, roleName, field.IntValue())})
				return resolved{}, false
			}
			v := intstr.FromInt32(int32(field.IntValue()))
			value, num = &v, int64(field.IntValue())
		} else {
			rendered, renderErrs := renderString(ctx, field.StrVal, workloadAllowed)
			errs = append(errs, renderErrs...)
			if len(renderErrs) > 0 {
				return resolved{}, false
			}
			token := strings.TrimSpace(rendered)
			if pct, ok := strings.CutSuffix(token, "%"); ok {
				if n, err := strconv.ParseInt(pct, 10, 32); err == nil && n >= 0 {
					if n > 100 {
						errs = append(errs, Error{Reason: ReasonInvalidRollout, Msg: fmt.Sprintf(
							"rollout.%s of role %q is a percentage above 100: %q", name, roleName, rendered)})
						return resolved{}, false
					}
					v := intstr.FromString(strconv.FormatInt(n, 10) + "%")
					value, num = &v, n
				}
			} else if n, err := strconv.ParseInt(token, 10, 32); err == nil && n >= 0 {
				v := intstr.FromInt32(int32(n))
				value, num = &v, n
			}
			if value == nil {
				errs = append(errs, Error{Reason: ReasonInvalidRollout, Msg: fmt.Sprintf(
					"rollout.%s of role %q does not resolve to a non-negative integer or percentage: %q", name, roleName, rendered)})
				return resolved{}, false
			}
		}
		return resolved{value: value, declared: true, num: num}, true
	}
	surge, okSurge := resolve(in.MaxSurge, "maxSurge")
	unavailable, okUnavailable := resolve(in.MaxUnavailable, "maxUnavailable")
	if !okSurge || !okUnavailable {
		return nil, errs
	}
	out.MaxSurge, out.MaxUnavailable = surge.value, unavailable.value
	// The effective pair after the controller's defaults: maxSurge 0 and
	// maxUnavailable 1 when the profile leaves them unset.
	effectiveSurge, effectiveUnavailable := int64(0), int64(1)
	if surge.declared {
		effectiveSurge = surge.num
	}
	if unavailable.declared {
		effectiveUnavailable = unavailable.num
	}
	if effectiveSurge == 0 && effectiveUnavailable == 0 {
		errs = append(errs, Error{Reason: ReasonInvalidRollout, Msg: fmt.Sprintf(
			"rollout of role %q resolves maxSurge and maxUnavailable to zero; Kubernetes rejects that combination", roleName)})
		return nil, errs
	}
	return out, errs
}

// resolvePodAntiAffinity renders the profile's podAntiAffinity.policy template
// and validates the resolved token (design §3.2). Only overrides.* is allowed in
// this field, exactly like the workload structure fields: how a service spreads
// is a user knob, not something derived from the service. A profile that
// declares no podAntiAffinity renders empty — the controller then injects
// nothing — while a declared one whose policy is unset renders as "required",
// the behaviour of every profile written before the field existed.
func resolvePodAntiAffinity(ctx *renderContext, aa *aiv1alpha1.PodAntiAffinity, errs []Error) (string, []Error) {
	if aa == nil {
		return "", errs
	}
	rendered, renderErrs := renderString(ctx, string(aa.Policy), workloadAllowed)
	errs = append(errs, renderErrs...)
	if len(renderErrs) > 0 {
		return "", errs
	}
	policy := aiv1alpha1.PodAntiAffinityPolicy(strings.TrimSpace(rendered))
	switch policy {
	case "", aiv1alpha1.PodAntiAffinityPolicyRequired:
		return string(aiv1alpha1.PodAntiAffinityPolicyRequired), errs
	case aiv1alpha1.PodAntiAffinityPolicyPreferred, aiv1alpha1.PodAntiAffinityPolicyNone:
		return string(policy), errs
	default:
		return "", append(errs, Error{
			Reason: ReasonInvalidOverride,
			Msg:    fmt.Sprintf("podAntiAffinity.policy does not resolve to required, preferred or none: %q", rendered),
		})
	}
}

// nodeSelection is one rendered nodeSelector template: label key → accepted
// values, in input order and deduplicated. A key with one value becomes a
// nodeSelector entry; several values become a required nodeAffinity In term.
type nodeSelection map[string][]string

// resolveNodeSelector renders a nodeSelector template and parses the resolved
// value as one or more comma-separated key=value label pairs (design §3.2). It
// serves both the profile-level spec.nodeSelector (roleName == "") and a
// role's own nodeSelector (roleName != "", used in the error message). Only
// overrides.* is allowed in this field, like the workload structure fields and
// the placement policy: which nodes a service runs on is the fact the site
// brings to the profile, not something derived from the service or from the
// model. An empty resolved value — what a profile whose nodeSelector override
// carries the empty default gets — adds no selector at all, and so does an
// absent field. A stringList override resolves to several pairs, one per
// entry; commas are not legal in label values, so splitting on them is
// unambiguous. Each pair is checked with the same rules the apiserver applies
// to a pod's nodeSelector — content.IsLabelKey for the key and
// content.IsLabelValue for the value, the two functions pkg/util/validation
// re-exports as the deprecated IsQualifiedName and IsValidLabelValue: a pair
// that cannot be a node selector fails the render with InvalidOverride, so a
// typo surfaces on the Rendered condition instead of leaving every replica
// Pending on a node that can never match. That the key exists on some node is
// not checked here or anywhere else — the per-role GPU type constraint is
// matched by the scheduler too, not by the operator, which reads no Node.
func resolveNodeSelector(ctx *renderContext, roleName, field string, errs []Error) (nodeSelection, []Error) {
	if field == "" {
		return nil, errs
	}
	rendered, renderErrs := renderString(ctx, field, workloadAllowed)
	errs = append(errs, renderErrs...)
	if len(renderErrs) > 0 {
		return nil, errs
	}
	resolved := strings.TrimSpace(rendered)
	if resolved == "" {
		return nil, errs
	}
	subject := "nodeSelector"
	if roleName != "" {
		subject = fmt.Sprintf("role %q nodeSelector", roleName)
	}
	sel := make(nodeSelection)
	for item := range strings.SplitSeq(resolved, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		key, value, ok := strings.Cut(item, "=")
		if !ok || key == "" || value == "" {
			return nil, append(errs, Error{
				Reason: ReasonInvalidOverride,
				Msg:    fmt.Sprintf("%s does not resolve to a key=value label pair: %q", subject, item),
			})
		}
		if problems := content.IsLabelKey(key); len(problems) > 0 {
			return nil, append(errs, Error{
				Reason: ReasonInvalidOverride,
				Msg:    fmt.Sprintf("%s key %q is not a valid Kubernetes label key: %s", subject, key, problems[0]),
			})
		}
		if problems := content.IsLabelValue(value); len(problems) > 0 {
			return nil, append(errs, Error{
				Reason: ReasonInvalidOverride,
				Msg:    fmt.Sprintf("%s value %q is not a valid Kubernetes label value: %s", subject, value, problems[0]),
			})
		}
		if !slices.Contains(sel[key], value) {
			sel[key] = append(sel[key], value)
		}
	}
	return sel, errs
}

// resolveExtendedResources renders a role's extendedResources declaration and
// parses the resolved value as one or more comma-separated name=count pairs
// (design §3.2). It mirrors resolveNodeSelector: only overrides.* is allowed,
// because which extended resource a cluster advertises — an InfiniBand or a
// RoCE fabric, for example — is the site's fact, not something derived from
// the service or the model. A stringList override resolves to several pairs,
// one per entry. An empty resolved value adds no resource, and so does an
// absent field. Each pair is checked after resolution: the name must be a
// domain-qualified extended resource name that does not collide with cpu,
// memory, any catalog-declared GPU resource or the standard vendor GPU
// resources, and the count must be a positive integer. A bad pair fails the
// render with InvalidOverride, so a typo surfaces on the Rendered condition
// instead of leaving every replica Pending on a resource no node can satisfy.
// gpuResources is the extended resource name of every catalog GPU type: a role
// must not request a GPU through extendedResources, whichever role it is —
// gpuPerPod owns the GPU request and its scheduling constraint.
func resolveExtendedResources(ctx *renderContext, roleName string, resources *aiv1alpha1.PodResources, gpuResources map[string]bool, errs []Error) (map[string]int64, []Error) {
	if resources == nil || resources.ExtendedResources == "" {
		return nil, errs
	}
	rendered, renderErrs := renderString(ctx, resources.ExtendedResources, workloadAllowed)
	errs = append(errs, renderErrs...)
	if len(renderErrs) > 0 {
		return nil, errs
	}
	resolved := strings.TrimSpace(rendered)
	if resolved == "" {
		return nil, errs
	}
	subject := fmt.Sprintf("role %q extendedResources", roleName)
	out := make(map[string]int64)
	for item := range strings.SplitSeq(resolved, ",") {
		item = strings.TrimSpace(item)
		name, count, ok := strings.Cut(item, "=")
		if !ok || name == "" || count == "" {
			return nil, append(errs, Error{
				Reason: ReasonInvalidOverride,
				Msg:    fmt.Sprintf("%s does not resolve to a name=count pair: %q", subject, item),
			})
		}
		if msg := validateExtendedResourceName(name, gpuResources); msg != "" {
			return nil, append(errs, Error{
				Reason: ReasonInvalidOverride,
				Msg:    fmt.Sprintf("%s name %q %s", subject, name, msg),
			})
		}
		n, parseErr := strconv.ParseInt(strings.TrimSpace(count), 10, 64)
		if parseErr != nil || n < 1 {
			return nil, append(errs, Error{
				Reason: ReasonInvalidOverride,
				Msg:    fmt.Sprintf("%s count of %q must be a positive integer: %q", subject, name, count),
			})
		}
		if _, dup := out[name]; dup {
			return nil, append(errs, Error{
				Reason: ReasonInvalidOverride,
				Msg:    fmt.Sprintf("%s lists %q more than once", subject, name),
			})
		}
		out[name] = n
	}
	return out, errs
}

// validateExtendedResourceName reports why name cannot be an extended resource
// name, or "" when it can. The rules mirror the ones the VAP applied while the
// field was a map: a qualified name (content.IsLabelKey, the function
// pkg/util/validation re-exports as IsQualifiedName) with a domain prefix, not
// a native resource, not a catalog-declared GPU resource (gpuPerPod owns
// those) and not the reserved requests. prefix. gpuResources is the extended
// resource name of every catalog GPU type, so the check covers any vendor's or
// a site-defined name, not only the role's own: buildPodSpec writes the
// additional resources after the gpuPerPod request, so a matching name would
// silently replace the GPU count on a GPU role — and on a CPU-only role it
// would grant a GPU the platform never pinned to a product type. The standard
// vendor names stay rejected even when the catalog does not declare them,
// because requesting a GPU through extendedResources would bypass gpuPerPod's
// scheduling constraints.
func validateExtendedResourceName(name string, gpuResources map[string]bool) string {
	if gpuResources[name] {
		return fmt.Sprintf("must not collide with the GPU resource %q the catalog declares", name)
	}
	switch name {
	case "cpu", "memory":
		return "must not collide with the native resource"
	case "nvidia.com/gpu", "metax-tech.com/gpu", "alibabacloud.com/ppu", "amd.com/gpu":
		return "must not collide with the vendor GPU resource gpuPerPod requests"
	}
	if !strings.Contains(name, "/") {
		return "must be a domain-qualified extended resource name, e.g. rdma/ib_shared_devices"
	}
	if strings.HasPrefix(name, "requests.") {
		return `must not start with "requests."`
	}
	if problems := content.IsLabelKey(name); len(problems) > 0 {
		return fmt.Sprintf("must be a domain-qualified extended resource name: %s", problems[0])
	}
	return ""
}

// renderPodTemplate renders the templated fields of a pod template: command,
// args, env[].value, nodeSelector values, labels values and annotations
// values (design §3.2: the full variable set is available in pod templates),
// and schedulerName, which — like extendedResources — admits only overrides so
// a service can choose its scheduler through spec.overrides.
func renderPodTemplate(ctx *renderContext, pt aiv1alpha1.PodTemplate, errs []Error) (aiv1alpha1.PodTemplate, []Error) {
	render := func(s string) string {
		v, renderErrs := renderString(ctx, s, podTemplateAllowed)
		errs = append(errs, renderErrs...)
		return v
	}
	pt.Command = renderEach(pt.Command, render)
	pt.Args = renderEach(pt.Args, render)
	// Copy the env slice (and each value) before rendering: the renderer must
	// not mutate its input, whose env values share memory with pt.Env.
	pt.Env = append([]aiv1alpha1.EnvVar(nil), pt.Env...)
	for i := range pt.Env {
		if pt.Env[i].Value != nil {
			v := render(*pt.Env[i].Value)
			pt.Env[i].Value = &v
		}
	}
	pt.NodeSelector = renderMap(pt.NodeSelector, render)
	pt.Labels = renderMap(pt.Labels, render)
	pt.Annotations = renderMap(pt.Annotations, render)
	// schedulerName is a site fact like extendedResources: only overrides.* is
	// allowed, and the CRD Pattern admits a literal or one whole-value
	// placeholder.
	renderedScheduler, renderErrs := renderString(ctx, pt.SchedulerName, workloadAllowed)
	errs = append(errs, renderErrs...)
	pt.SchedulerName = renderedScheduler

	// gpuPerPod may be a template referencing overrides (e.g. the tensor-
	// parallel size of a profile whose pod must be granted as many GPUs as the
	// engine shards the model across). Resolve it to a concrete Int so
	// buildPodSpec reads a plain count. A plain-Int value is left as-is. Copy
	// the resources struct first: pt.Resources is shared with the input
	// profile and the renderer must not mutate it.
	if pt.Resources != nil && pt.Resources.GPUPerPod != nil && pt.Resources.GPUPerPod.Type == intstr.String {
		res := *pt.Resources
		rendered, renderErrs := renderString(ctx, pt.Resources.GPUPerPod.StrVal, podTemplateAllowed)
		errs = append(errs, renderErrs...)
		if len(renderErrs) == 0 {
			n, perr := strconv.ParseInt(strings.TrimSpace(rendered), 10, 64)
			if perr != nil || n < 1 {
				errs = append(errs, Error{Reason: ReasonInvalidOverride, Msg: fmt.Sprintf("gpuPerPod of role %q does not resolve to a positive integer: %q", ctx.role.name, rendered)})
			} else {
				v := intstr.FromInt32(int32(n))
				res.GPUPerPod = &v
				pt.Resources = &res
			}
		}
	}
	return pt, errs
}

func renderEach(items []string, render func(string) string) []string {
	out := make([]string, len(items))
	for i, s := range items {
		out[i] = render(s)
	}
	return out
}

func renderMap(m map[string]string, render func(string) string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = render(v)
	}
	return out
}
