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
	"fmt"
	"slices"
	"strings"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
	"github.com/suanova/cubestack/internal/renderer"
)

// Runtime resolution failure reasons (design §4.1). reasonCatalogInvalid is
// declared in gpucatalog.go next to the parser that already returns it.
const (
	reasonGPUTypeMismatch          = "GPUTypeMismatch"
	reasonGPUTypeInvalid           = "GPUTypeInvalid"
	reasonGPUTypeNotFound          = "GPUTypeNotFound"
	reasonEngineUnavailable        = "EngineUnavailable"
	reasonEngineVersionUnavailable = "EngineVersionUnavailable"
	reasonEngineVersionRequired    = "EngineVersionRequired"
	reasonEntrypointNotFound       = "EntrypointNotFound"
	reasonImageAmbiguous           = "ImageAmbiguous"
	reasonEntrypointBuildMismatch  = "EntrypointBuildMismatch"
	reasonPDVersionMismatch        = "PDVersionMismatch"
	reasonPDVersionUnverified      = "PDVersionUnverified"
	reasonGPUInteropUnsupported    = "GPUInteropUnsupported"
)

// customEngine is the escape hatch engine: the profile owns its asset sources
// and may carry its own images instead of inheriting them from the catalog
// (design §4.2). A role that omits podTemplate.image still resolves the
// catalog's custom-engine build for its GPU type, so a custom profile stays
// GPU-unaware; that build supplies an image only, never an asset source.
const customEngine = "custom"

// routerRole is the CPU role of a PD profile. Its image comes from
// ::routerImage when the platform sets one, because the router is its own
// image rather than part of an engine build (design §4.4 rule 8).
const routerRole = "router"

// routerImageFor returns the platform-injected router image when the role is
// the router role of a profile that has GPU roles; empty means "resolve as
// usual". An all-CPU profile keeps its fully-explicit rule (design §4.4), and
// an unset ::routerImage leaves the role inheriting a build image.
func routerImageFor(role *aiv1alpha1.Role, hasGPURoles bool) string {
	if !hasGPURoles || role.Name != routerRole {
		return ""
	}
	return routerImage
}

// roleNeedsBuildImage reports whether a CPU role that is not fully explicit
// still has to inherit an image from a GPU role's build. The PD router does
// not: the platform may inject its image.
func roleNeedsBuildImage(role *aiv1alpha1.Role, hasGPURoles bool) bool {
	if roleRequestsGPU(role) || role.PodTemplate.Image != "" {
		return false
	}
	return routerImageFor(role, hasGPURoles) == ""
}

// runtimeResolution is the outcome of resolving isvc.spec.gpuTypes through the
// GPU catalog: the per-role runtime facts, the extended resource name of every
// catalog GPU type, the source ConfigMap of every asset, and the failures to
// report on the Resolved condition. BuildID and Build are set only when every
// GPU role resolved to the same build.
type runtimeResolution struct {
	runtimes     map[string]renderer.RoleRuntime
	gpuResources map[string]bool   // every gpuTypes[].resource the catalog declares
	assetSources map[string]string // asset name -> source ConfigMap name
	buildID      string            // set only when every GPU role agrees on one build
	build        *gpuCatalogBuild
	failures     []string
	reason       string
}

// fail records one failure; the first recorded one decides the reason.
func (rr *runtimeResolution) fail(reason, msg string) {
	if rr.reason == "" {
		rr.reason = reason
	}
	rr.failures = append(rr.failures, msg)
}

// gpuRole is one profile role that requests GPUs, with the catalog entry its
// GPU type resolved to.
type gpuRole struct {
	role    *aiv1alpha1.Role
	gpuType string
	entry   *gpuCatalogType
}

// roleBuild is the engine build one GPU role resolved to.
type roleBuild struct {
	id    string
	build *gpuCatalogBuild
}

// roleRequestsGPU reports whether the role requests GPUs: whole cards through
// podTemplate.resources.gpuPerPod, or an accelerator resource such as
// metax-tech.com/sgpu through extendedResources. gpuPerPod is judged by field
// presence, not its rendered value: the renderer already rejects a non-positive
// count (design §4.2).
func roleRequestsGPU(role *aiv1alpha1.Role) bool {
	resources := role.PodTemplate.Resources
	if resources == nil {
		return false
	}
	return resources.GPUPerPod != nil || resources.ExtendedResources != ""
}

// profileRequestsGPU reports whether any role of the profile requests GPUs.
// Only such a profile consults the GPU catalog: an all-CPU profile with
// explicit images and sources resolves without one (design §4.2).
func profileRequestsGPU(profile *aiv1alpha1.InferenceRuntimeProfile) bool {
	for i := range profile.Spec.Roles {
		if roleRequestsGPU(&profile.Spec.Roles[i]) {
			return true
		}
	}
	return false
}

// resolveRuntimes resolves the per-role GPU type, engine build, image and asset
// sources of isvc against profile and the platform GPU catalog (design
// §4.1/§4.4). It is pure: catalogErr reports a catalog that exists but could
// not be parsed, while a nil catalog with a nil error means the ConfigMap is
// missing. Failures aggregate; reason is the first one.
func resolveRuntimes(isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, catalog *gpuCatalog, catalogErr error) runtimeResolution {
	rr := runtimeResolution{
		runtimes:     map[string]renderer.RoleRuntime{},
		assetSources: map[string]string{},
	}
	engine := profile.Spec.Engine.Name
	version := profile.Spec.Engine.Version

	// Rule 2: gpuTypes must name exactly the profile's GPU roles.
	gpuRoles := make([]*aiv1alpha1.Role, 0, len(profile.Spec.Roles))
	for i := range profile.Spec.Roles {
		if roleRequestsGPU(&profile.Spec.Roles[i]) {
			gpuRoles = append(gpuRoles, &profile.Spec.Roles[i])
		}
	}
	if missing, unexpected := gpuTypeKeyDiff(gpuRoles, isvc.Spec.GpuTypes); len(missing) > 0 || len(unexpected) > 0 {
		rr.fail(reasonGPUTypeMismatch, gpuTypeKeyMessage(profile.Name, missing, unexpected))
		return rr
	}

	// Rule 3: every value must be a concrete product type.
	invalid := false
	for _, role := range gpuRoles {
		value := isvc.Spec.GpuTypes[role.Name]
		switch {
		case value == "":
			rr.fail(reasonGPUTypeInvalid, fmt.Sprintf("gpuTypes[%q] is empty; set a concrete GPU product type", role.Name))
			invalid = true
		case strings.ContainsAny(value, "*?["):
			rr.fail(reasonGPUTypeInvalid, fmt.Sprintf(
				"gpuTypes[%q] = %q is not a concrete GPU product type: wildcard characters are not allowed", role.Name, value))
			invalid = true
		}
	}
	if invalid {
		return rr
	}

	// Rule 4: the catalog is required only when the profile has GPU roles.
	if len(gpuRoles) > 0 && catalog == nil {
		if catalogErr != nil {
			rr.fail(reasonCatalogInvalid, fmt.Sprintf("GPU catalog is invalid: %v", catalogErr))
		} else {
			rr.fail(reasonCatalogInvalid, fmt.Sprintf("GPU catalog ConfigMap %s/%s not found", systemNamespace, gpuCatalogName))
		}
		return rr
	}
	// Every resource the catalog declares is a GPU device: the renderer rejects
	// an extendedResources pair naming any of them, whichever role carries it,
	// so a GPU request can only come from gpuPerPod. A catalog that does not
	// cover the service's own types still contributes its resources here.
	rr.gpuResources = catalogGPUResources(catalog)

	// Rule 5: resolve each GPU type to its catalog entry and report every miss.
	targets := make([]gpuRole, 0, len(gpuRoles))
	notFound := false
	for _, role := range gpuRoles {
		gpuType := isvc.Spec.GpuTypes[role.Name]
		entry, msg := catalog.matchGPUType(gpuType)
		if entry == nil {
			rr.fail(reasonGPUTypeNotFound, msg)
			notFound = true
			continue
		}
		targets = append(targets, gpuRole{role: role, gpuType: gpuType, entry: entry})
	}
	if notFound {
		return rr
	}

	if engine == customEngine {
		resolveCustomRuntimes(isvc, profile, targets, catalog, &rr)
		return rr
	}

	isPD := profileHasPDRoles(profile)
	allAssetsExplicit := allAssetSourcesExplicit(profile)
	cpuImageMissing := false
	for i := range profile.Spec.Roles {
		if roleNeedsBuildImage(&profile.Spec.Roles[i], len(targets) > 0) {
			cpuImageMissing = true
			break
		}
	}

	// Rule 6: resolve a build for every GPU role that needs one. A fully
	// explicit PD GPU role cannot have its build line verified; any other
	// build resolution failure stops the remaining validation.
	slots := profileAssetNames(profile)
	roleBuilds := make(map[string]roleBuild, len(targets))
	for _, target := range targets {
		role := target.role
		fullyExplicit := role.PodTemplate.Image != "" && allAssetsExplicit
		if isPD && fullyExplicit {
			rr.fail(reasonPDVersionUnverified, fmt.Sprintf(
				"PD role %q is fully explicit (image and every asset source); its engine build line cannot be verified", role.Name))
			continue
		}
		needsBuild := role.PodTemplate.Image == "" || !allAssetsExplicit || isPD || cpuImageMissing
		if !needsBuild {
			continue
		}
		id, build, reason, msg := catalog.resolveBuild(target.entry, engine, version, slots)
		if reason != "" {
			rr.fail(reason, fmt.Sprintf("role %q: %s", role.Name, msg))
			return rr
		}
		roleBuilds[role.Name] = roleBuild{id: id, build: build}
	}

	builds := resolvedBuilds(targets, roleBuilds)

	// Rule 7: resolve every asset source from the explicit ref or the builds.
	resolveAssetSources(profile, builds, &rr)

	// Rule 8: resolve the effective image of every role.
	resolveRoleImages(profile, targets, roleBuilds, builds, &rr)

	// Rule 9: verify the PD version line and cross-vendor KV interoperability.
	if isPD {
		validatePDRuntimes(targets, roleBuilds, builds, &rr)
	}

	// Rule 10: echo a single build only when every GPU role agrees on it.
	setAgreedBuild(targets, roleBuilds, &rr)

	// Rule 11: runtimes is complete; assetSources was filled by rule 7.
	return rr
}

// catalogGPUResources returns the extended resource name of every GPU type the
// catalog declares, or nil when the catalog was not read (an all-CPU profile).
func catalogGPUResources(catalog *gpuCatalog) map[string]bool {
	if catalog == nil {
		return nil
	}
	resources := make(map[string]bool, len(catalog.GPUTypes))
	for _, gpuType := range catalog.GPUTypes {
		resources[gpuType.Resource] = true
	}
	return resources
}

// resolveCustomRuntimes validates a custom-engine profile: every asset source
// must be explicit, PD roles have no build reference in v1, and a role without
// an image inherits the catalog's custom-engine build for its GPU type. The
// catalog contributes that image only: a custom build's entrypoints are never
// consulted, so every asset keeps the profile's own source.
func resolveCustomRuntimes(isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, targets []gpuRole, catalog *gpuCatalog, rr *runtimeResolution) {
	entries := make(map[string]*gpuCatalogType, len(targets))
	for _, target := range targets {
		entries[target.role.Name] = target.entry
	}

	// Rule 6 for the custom engine: a missing image resolves the custom-engine
	// build of the role's GPU type, so the profile stays GPU-unaware. Roles
	// with no catalog entry (CPU roles included) cannot resolve a build; find
	// them first so their failure keeps the message aggregated while still
	// being recorded when the first such role is visited.
	missing := make(map[string]bool, len(profile.Spec.Roles))
	missingImages := make([]string, 0, len(profile.Spec.Roles))
	for i := range profile.Spec.Roles {
		role := &profile.Spec.Roles[i]
		if role.PodTemplate.Image != "" {
			continue
		}
		if _, ok := entries[role.Name]; !ok || catalog == nil {
			missing[role.Name] = true
			missingImages = append(missingImages, role.Name)
		}
	}
	missingMsg := fmt.Sprintf(
		"custom engine requires podTemplate.image on every role whose GPU type resolves no %q build in the GPU catalog; missing: %s",
		customEngine, strings.Join(missingImages, ", "))
	missingRecorded := false
	roleBuilds := make(map[string]roleBuild, len(profile.Spec.Roles))
	for i := range profile.Spec.Roles {
		role := &profile.Spec.Roles[i]
		if role.PodTemplate.Image != "" {
			continue
		}
		entry := entries[role.Name]
		if missing[role.Name] {
			if !missingRecorded {
				rr.fail(reasonEngineUnavailable, missingMsg)
				missingRecorded = true
			}
			continue
		}
		// A custom build's entrypoints are never consulted, so pass no slots:
		// only an explicit version, a single line, or the default picks one.
		id, build, reason, msg := catalog.resolveBuild(entry, customEngine, profile.Spec.Engine.Version, nil)
		if reason != "" {
			rr.fail(reason, fmt.Sprintf("role %q: %s", role.Name, msg))
			continue
		}
		roleBuilds[role.Name] = roleBuild{id: id, build: build}
	}

	if profileHasPDRoles(profile) {
		rr.fail(reasonPDVersionUnverified, "custom engine PD roles have no build reference in v1; the build line cannot be verified")
		return
	}

	missingSources := make([]string, 0, len(profile.Spec.Assets))
	for _, asset := range profile.Spec.Assets {
		if asset.ConfigMapRef == nil {
			missingSources = append(missingSources, asset.Name)
		}
	}
	if len(missingSources) > 0 {
		rr.fail(reasonEntrypointNotFound, fmt.Sprintf(
			"custom engine requires an explicit configMapRef on every asset; missing: %s", strings.Join(missingSources, ", ")))
	}
	if len(rr.failures) > 0 {
		return
	}

	for _, asset := range profile.Spec.Assets {
		rr.assetSources[asset.Name] = asset.ConfigMapRef.Name
	}
	// Rule 8 for the custom engine: an explicit image wins, otherwise the
	// catalog build resolved above supplies it.
	for i := range profile.Spec.Roles {
		role := &profile.Spec.Roles[i]
		image := role.PodTemplate.Image
		if image == "" {
			if rb, ok := roleBuilds[role.Name]; ok {
				image = rb.build.Image
			}
		}
		roleRuntime := renderer.RoleRuntime{Image: image}
		if entry, ok := entries[role.Name]; ok {
			roleRuntime.Resource = entry.Resource
			roleRuntime.ProductLabel = entry.ProductLabel
			roleRuntime.GPUType = isvc.Spec.GpuTypes[role.Name]
		}
		rr.runtimes[role.Name] = roleRuntime
	}
	// Rule 10 for the custom engine: echo a single build when every GPU role
	// resolved one, so status names the image line a custom profile ran on.
	setAgreedBuild(targets, roleBuilds, rr)
}

// profileAssetNames returns the profile's asset slot names in declared order.
func profileAssetNames(profile *aiv1alpha1.InferenceRuntimeProfile) []string {
	names := make([]string, 0, len(profile.Spec.Assets))
	for _, asset := range profile.Spec.Assets {
		names = append(names, asset.Name)
	}
	return names
}

// sourcesFromProfile reports whether every asset's resolved source is still the
// profile's own configMapRef. A build that declares a slot replaces the ref, so
// from then on the image-and-source pair is the build's to guarantee.
func sourcesFromProfile(profile *aiv1alpha1.InferenceRuntimeProfile, rr *runtimeResolution) bool {
	for _, asset := range profile.Spec.Assets {
		if asset.ConfigMapRef == nil || rr.assetSources[asset.Name] != asset.ConfigMapRef.Name {
			return false
		}
	}
	return true
}

// resolveAssetSources fills assetSources. The catalog owns the source of every
// slot a resolved build declares: that mapping belongs to the build, so it wins
// over the profile's own configMapRef and keeps image and script on one build
// line. A build that declares no mapping makes no claim, and the profile's
// configMapRef supplies the source instead.
func resolveAssetSources(profile *aiv1alpha1.InferenceRuntimeProfile, builds []roleBuild, rr *runtimeResolution) {
	for _, asset := range profile.Spec.Assets {
		var source string
		declared, conflict := false, false
		pairs := make([]string, 0, len(builds))
		for _, rb := range builds {
			cm, ok := rb.build.Entrypoints[asset.Name]
			if !ok {
				continue
			}
			if !declared {
				source, declared = cm, true
			} else if cm != source {
				conflict = true
			}
			pairs = append(pairs, fmt.Sprintf("%s=%s", rb.id, cm))
		}
		if conflict {
			rr.fail(reasonGPUInteropUnsupported, fmt.Sprintf(
				"GPU builds map asset slot %q to different ConfigMaps: %s", asset.Name, strings.Join(pairs, ", ")))
			continue
		}
		if declared {
			rr.assetSources[asset.Name] = source
			continue
		}
		if asset.ConfigMapRef != nil {
			rr.assetSources[asset.Name] = asset.ConfigMapRef.Name
			continue
		}
		rr.fail(reasonEntrypointNotFound, fmt.Sprintf(
			"asset slot %q has no configMapRef and no resolved build declares it", asset.Name))
	}
}

// resolveRoleImages fills every role's runtime. The source of every slot a
// build declares now comes from the build (resolveAssetSources), so the only
// remaining build-consistency question is an explicit image that disagrees with
// the build it resolved: image and script must belong to one build line.
func resolveRoleImages(profile *aiv1alpha1.InferenceRuntimeProfile, targets []gpuRole, roleBuilds map[string]roleBuild, builds []roleBuild, rr *runtimeResolution) {
	fromProfile := sourcesFromProfile(profile, rr)
	for _, target := range targets {
		role := target.role
		rb, hasBuild := roleBuilds[role.Name]
		if role.PodTemplate.Image != "" && hasBuild && !fromProfile &&
			role.PodTemplate.Image != rb.build.Image {
			rr.fail(reasonEntrypointBuildMismatch, fmt.Sprintf(
				"role %q declares image %q but build %s provides %q", role.Name, role.PodTemplate.Image, rb.id, rb.build.Image))
		}

		image := role.PodTemplate.Image
		if image == "" && hasBuild {
			image = rb.build.Image
		}
		rr.runtimes[role.Name] = renderer.RoleRuntime{Resource: target.entry.Resource, ProductLabel: target.entry.ProductLabel, GPUType: target.gpuType, Image: image}
	}

	for i := range profile.Spec.Roles {
		role := &profile.Spec.Roles[i]
		if roleRequestsGPU(role) {
			continue
		}
		image := role.PodTemplate.Image
		// The router role runs its own image when the platform names one;
		// only an unset ::routerImage falls back to inheriting a build image.
		// An all-CPU profile keeps its explicit-image rule: with no GPU role
		// there is no PD router to supply, so the injection cannot apply.
		if image == "" {
			image = routerImageFor(role, len(targets) > 0)
		}
		if image == "" {
			switch len(builds) {
			case 1:
				image = builds[0].build.Image
			case 0:
				rr.fail(reasonImageAmbiguous, fmt.Sprintf(
					"role %q has no image and no GPU role resolved a build to inherit from; set podTemplate.image", role.Name))
			default:
				ids := make([]string, 0, len(builds))
				for _, rb := range builds {
					ids = append(ids, rb.id)
				}
				rr.fail(reasonImageAmbiguous, fmt.Sprintf(
					"role %q has no image and the GPU roles resolved %d builds (%s); set podTemplate.image",
					role.Name, len(builds), strings.Join(ids, ", ")))
			}
		}
		rr.runtimes[role.Name] = renderer.RoleRuntime{Image: image}
	}
}

// validatePDRuntimes verifies that every resolved PD build belongs to the same
// engine version line and, across vendors, that they share a KV interop group.
func validatePDRuntimes(targets []gpuRole, roleBuilds map[string]roleBuild, builds []roleBuild, rr *runtimeResolution) {
	if len(builds) == 0 {
		return
	}

	versions := map[string]bool{}
	versionPairs := make([]string, 0, len(targets))
	for _, target := range targets {
		rb, ok := roleBuilds[target.role.Name]
		if !ok {
			continue
		}
		versions[rb.build.Version] = true
		versionPairs = append(versionPairs, fmt.Sprintf("%s=%q", target.role.Name, rb.build.Version))
	}
	if len(versions) > 1 {
		rr.fail(reasonPDVersionMismatch, fmt.Sprintf(
			"PD roles resolved different engine version lines: %s", strings.Join(versionPairs, ", ")))
	}

	vendors := map[string]bool{}
	groups := map[string]bool{}
	groupPairs := make([]string, 0, len(targets))
	for _, target := range targets {
		rb, ok := roleBuilds[target.role.Name]
		if !ok {
			continue
		}
		vendors[target.entry.Vendor] = true
		groups[rb.build.KVInteropGroup] = true
		groupPairs = append(groupPairs, fmt.Sprintf("%s=%q", rb.id, rb.build.KVInteropGroup))
	}
	if len(vendors) < 2 {
		return
	}
	if groups[""] || len(groups) > 1 {
		rr.fail(reasonGPUInteropUnsupported, fmt.Sprintf(
			"PD builds spanning several vendors must share one non-empty kvInteropGroup; got %s", strings.Join(groupPairs, ", ")))
	}
}

// setAgreedBuild echoes a single build when every GPU role resolved it. CPU
// roles do not take part; heterogeneous GPU roles leave the echo empty.
func setAgreedBuild(targets []gpuRole, roleBuilds map[string]roleBuild, rr *runtimeResolution) {
	var agreed roleBuild
	ok := len(targets) > 0
	for i, target := range targets {
		rb, hasBuild := roleBuilds[target.role.Name]
		if !hasBuild || (i > 0 && rb.id != agreed.id) {
			ok = false
			break
		}
		if i == 0 {
			agreed = rb
		}
	}
	if ok {
		rr.buildID = agreed.id
		rr.build = agreed.build
	}
}

// resolvedBuilds returns the distinct builds resolved by the GPU roles, in
// profile role order, so every build-derived check is deterministic.
func resolvedBuilds(targets []gpuRole, roleBuilds map[string]roleBuild) []roleBuild {
	builds := make([]roleBuild, 0, len(targets))
	seen := map[string]bool{}
	for _, target := range targets {
		rb, ok := roleBuilds[target.role.Name]
		if !ok || seen[rb.id] {
			continue
		}
		seen[rb.id] = true
		builds = append(builds, rb)
	}
	return builds
}

// profileHasPDRoles reports whether the profile declares both a prefill and a
// decode role.
func profileHasPDRoles(profile *aiv1alpha1.InferenceRuntimeProfile) bool {
	hasPrefill, hasDecode := false, false
	for _, role := range profile.Spec.Roles {
		switch role.Name {
		case "prefill":
			hasPrefill = true
		case "decode":
			hasDecode = true
		}
	}
	return hasPrefill && hasDecode
}

// allAssetSourcesExplicit reports whether every asset declares a ConfigMapRef.
func allAssetSourcesExplicit(profile *aiv1alpha1.InferenceRuntimeProfile) bool {
	for _, asset := range profile.Spec.Assets {
		if asset.ConfigMapRef == nil {
			return false
		}
	}
	return true
}

// gpuTypeKeyDiff returns the GPU roles missing from gpuTypes and the gpuTypes
// entries naming a role that does not request GPUs, both sorted.
func gpuTypeKeyDiff(gpuRoles []*aiv1alpha1.Role, gpuTypes map[string]string) (missing, unexpected []string) {
	roles := make(map[string]bool, len(gpuRoles))
	missing = make([]string, 0, len(gpuRoles))
	unexpected = make([]string, 0, len(gpuTypes))
	for _, role := range gpuRoles {
		roles[role.Name] = true
		if _, ok := gpuTypes[role.Name]; !ok {
			missing = append(missing, role.Name)
		}
	}
	for name := range gpuTypes {
		if !roles[name] {
			unexpected = append(unexpected, name)
		}
	}
	slices.Sort(missing)
	slices.Sort(unexpected)
	return missing, unexpected
}

func gpuTypeKeyMessage(profileName string, missing, unexpected []string) string {
	var parts []string
	if len(missing) > 0 {
		parts = append(parts, "missing roles: "+strings.Join(missing, ", "))
	}
	if len(unexpected) > 0 {
		parts = append(parts, "unexpected roles: "+strings.Join(unexpected, ", "))
	}
	return fmt.Sprintf("gpuTypes must exactly match the GPU roles of profile %q (%s)", profileName, strings.Join(parts, "; "))
}
