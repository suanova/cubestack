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
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
	"github.com/suanova/cubestack/internal/renderer"
)

// resolveResult carries the referenced objects and the outcome of the Resolved
// checks. failures is non-empty when the service does not resolve; reason is
// the first failing check's reason (see design §3.3).
type resolveResult struct {
	profile *aiv1alpha1.InferenceRuntimeProfile
	model   *aiv1alpha1.ModelVersion
	// models maps every profile role that names a model in spec.modelRefs to
	// its resolved ModelVersion. Roles without an entry are absent (they
	// cannot consume the model); model is the single distinct model when the
	// service has exactly one, nil otherwise (a heterogeneous service has no
	// service-level model).
	models       map[string]*aiv1alpha1.ModelVersion
	assets       map[string]map[string]string // asset name → source ConfigMap data
	assetSources map[string]string            // asset name → source ConfigMap name
	runtimes     map[string]renderer.RoleRuntime
	gpuResources map[string]bool  // every gpuTypes[].resource the catalog declares
	catalog      *gpuCatalog      // the resolved GPU catalog, for live-line inspection
	buildID      string           // set only when every GPU role agrees on one build
	build        *gpuCatalogBuild // set only when every GPU role agrees on one build
	line         string           // shared engine build line of a PD profile
	// slotSourceMissing records that an asset source resolved from a catalog
	// slot (no explicit configMapRef) points at a ConfigMap that does not
	// exist. Unlike an explicit source, no profile index maps that ConfigMap to
	// the service, and the unresolved status clears status.assets (the
	// source-status index), so only a poll can notice its recreation.
	slotSourceMissing bool
	// serviceAccountMissing records that a role's declared serviceAccountName
	// does not exist. No object this controller watches changes when the account
	// is created later, so only a poll can notice it.
	serviceAccountMissing bool
	failures              []string
	reason                string
}

// resolved reports whether all reference checks passed.
func (rr *resolveResult) resolved() bool { return len(rr.failures) == 0 }

// validateRoleServiceAccounts records a failure for every role whose declared
// serviceAccountName does not exist in the service namespace. Roles the
// operator manages (kubernetesAPI.serviceDiscovery) are skipped — the
// controller creates that account itself. A missing account heals by polling
// (serviceAccountMissing), since no watched object changes when it appears.
func (r *InferenceServiceReconciler) validateRoleServiceAccounts(ctx context.Context, isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile, rr *resolveResult) error {
	for i := range profile.Spec.Roles {
		role := &profile.Spec.Roles[i]
		sa := role.PodTemplate.ServiceAccountName
		if sa == "" || serviceDiscoveryEnabled(role) {
			continue
		}
		account := &corev1.ServiceAccount{}
		err := r.Get(ctx, types.NamespacedName{Namespace: isvc.Namespace, Name: sa}, account)
		if apierrors.IsNotFound(err) {
			rr.failures = append(rr.failures, fmt.Sprintf(
				"ServiceAccount %q of role %q not found in namespace %q", sa, role.Name, isvc.Namespace))
			if rr.reason == "" {
				rr.reason = "ServiceAccountNotFound"
			}
			rr.serviceAccountMissing = true
		} else if err != nil {
			return err
		}
	}
	return nil
}

// modelRefsShapeFailures returns the ModelRefMismatch failures of the
// spec.modelRefs role-set rules: every key must name a profile role, and every
// role that mounts the model must have an entry.
func modelRefsShapeFailures(isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile) []string {
	var failures []string
	roles := make(map[string]bool, len(profile.Spec.Roles))
	for i := range profile.Spec.Roles {
		roles[profile.Spec.Roles[i].Name] = true
	}
	var unknown []string
	for key := range isvc.Spec.ModelRefs {
		if !roles[key] {
			unknown = append(unknown, key)
		}
	}
	slices.Sort(unknown)
	if len(unknown) > 0 {
		failures = append(failures, fmt.Sprintf(
			"modelRefs names roles not in profile %s: %s", profile.Name, strings.Join(unknown, ", ")))
	}
	var missing []string
	for i := range profile.Spec.Roles {
		role := &profile.Spec.Roles[i]
		if len(role.PodTemplate.Mounts) == 0 {
			continue
		}
		if _, ok := isvc.Spec.ModelRefs[role.Name]; !ok {
			missing = append(missing, role.Name)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		failures = append(failures, fmt.Sprintf(
			"roles of profile %s that mount the model have no modelRefs entry: %s", profile.Name, strings.Join(missing, ", ")))
	}
	return failures
}

// sortedModelRefs returns the distinct ModelVersion names of spec.modelRefs,
// sorted so messages and selections are deterministic.
func sortedModelRefs(modelRefs map[string]string) []string {
	seen := make(map[string]bool, len(modelRefs))
	refs := make([]string, 0, len(modelRefs))
	for _, ref := range modelRefs {
		if seen[ref] {
			continue
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	slices.Sort(refs)
	return refs
}

// distinctModels returns the distinct ModelVersions of a role map, sorted by
// name; nil entries are ignored.
func distinctModels(models map[string]*aiv1alpha1.ModelVersion) []*aiv1alpha1.ModelVersion {
	seen := make(map[string]bool, len(models))
	out := make([]*aiv1alpha1.ModelVersion, 0, len(models))
	for _, mv := range models {
		if mv == nil || seen[mv.Name] {
			continue
		}
		seen[mv.Name] = true
		out = append(out, mv)
	}
	slices.SortFunc(out, func(a, b *aiv1alpha1.ModelVersion) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// resolve runs the Resolved checks in order: profile exists, model exists and
// is compatible, the model storage is compatible with the profile's consumption
// mode, the runtime resolves through the GPU catalog, every resolved asset
// source exists in cubestack-system, and Static/S3 model storage is resolved.
// All checks that can run do so and the message aggregates every failure;
// reason is the first one (design §3.3).
//
// The effective reason priority for combined failures follows that execution
// order: ProfileNotFound → ModelRefMismatch → ModelNotFound →
// ModelIncompatible → ModelStorageIncompatible → resolveRuntimes' own stage
// order → ServiceAccountNotFound → AssetNotFound → ModelStorageUnresolved.
// The resolver's stages, short-circuiting between
// them (runtime_resolve.go), record:
//
//	GPUTypeMismatch → GPUTypeInvalid → CatalogInvalid (catalog missing or
//	unparsable) → GPUTypeNotFound → build resolution, in the order the GPU
//	roles are visited (PDVersionUnverified, then resolveBuild's return order:
//	EngineUnavailable, EngineVersionRequired, EngineVersionUnavailable,
//	CatalogInvalid) → asset sources (EntrypointNotFound,
//	GPUInteropUnsupported) → images (EntrypointBuildMismatch, ImageAmbiguous)
//	→ PD validation (PDVersionMismatch, GPUInteropUnsupported).
//
// Its first recorded failure is therefore the reason reported when several of
// its checks would fail.
func (r *InferenceServiceReconciler) resolve(ctx context.Context, isvc *aiv1alpha1.InferenceService) (*resolveResult, error) {
	rr := &resolveResult{assets: map[string]map[string]string{}}

	profile := &aiv1alpha1.InferenceRuntimeProfile{}
	if err := r.Get(ctx, types.NamespacedName{Name: isvc.Spec.ProfileRef}, profile); err != nil {
		if apierrors.IsNotFound(err) {
			rr.failures = append(rr.failures, fmt.Sprintf("ProfileRef %q does not exist", isvc.Spec.ProfileRef))
			rr.reason = "ProfileNotFound"
		} else {
			return nil, err
		}
	} else {
		rr.profile = profile
	}

	// spec.modelRefs: one ModelVersion per role, no default. Validate the
	// role-set rules before fetching so an invalid spec reports
	// ModelRefMismatch ahead of ModelNotFound (design §3.3 reason priority).
	if rr.profile != nil {
		rr.failures = append(rr.failures, modelRefsShapeFailures(isvc, rr.profile)...)
		if rr.reason == "" && len(rr.failures) > 0 {
			rr.reason = "ModelRefMismatch"
		}
	}

	// Fetch every distinct entry. Sorted order keeps the messages and the
	// single-model echo deterministic.
	refs := sortedModelRefs(isvc.Spec.ModelRefs)
	modelsByRef, missingRefs, err := r.fetchModelVersions(ctx, refs)
	if err != nil {
		return nil, err
	}
	reportModelFamilyFailures(rr, isvc, refs, modelsByRef, missingRefs)

	rr.models = make(map[string]*aiv1alpha1.ModelVersion, len(refs))
	if rr.profile != nil {
		// Resolve every listed role's model first, then run the compatibility
		// checks across all roles and only then the storage checks: the
		// documented reason priority (ModelIncompatible before
		// ModelStorageIncompatible) must not depend on which role happens to
		// declare a failure first (design §3.3).
		type roleModel struct {
			role  *aiv1alpha1.Role
			model *aiv1alpha1.ModelVersion
		}
		listed := make([]roleModel, 0, len(rr.profile.Spec.Roles))
		for i := range rr.profile.Spec.Roles {
			role := &rr.profile.Spec.Roles[i]
			mv, ok := modelsByRef[isvc.Spec.ModelRefs[role.Name]]
			if !ok {
				continue
			}
			rr.models[role.Name] = mv
			listed = append(listed, roleModel{role: role, model: mv})
		}

		for _, entry := range listed {
			if !slices.Contains(rr.profile.Spec.ModelRequirements.Architectures, entry.model.Spec.Architecture) ||
				!slices.Contains(rr.profile.Spec.ModelRequirements.Quantization, entry.model.Spec.Quantization) {
				rr.failures = append(rr.failures, fmt.Sprintf(
					"ModelVersion %s of role %q is not supported by profile %s: architecture %q and quantization %q must be in %v / %v",
					entry.model.Name, entry.role.Name, rr.profile.Name, entry.model.Spec.Architecture, entry.model.Spec.Quantization,
					rr.profile.Spec.ModelRequirements.Architectures, rr.profile.Spec.ModelRequirements.Quantization))
				if rr.reason == "" {
					rr.reason = "ModelIncompatible"
				}
			}
		}

		for _, entry := range listed {
			// S3 storage is consumed by URI, never by a mounted volume: a role
			// that mounts the model cannot use an S3 ModelVersion. Checked
			// before the asset sources so the reason priority follows the
			// documented order (design §3.3 Resolved).
			if entry.model.Spec.Storage.Strategy == aiv1alpha1.StorageStrategyS3 && len(entry.role.PodTemplate.Mounts) > 0 {
				rr.failures = append(rr.failures, fmt.Sprintf(
					"ModelVersion %s of role %q uses S3 storage but the role declares podTemplate mounts[] (an S3 engine consumes the model by URI, design §4.5)",
					entry.model.Name, entry.role.Name))
				if rr.reason == "" {
					rr.reason = "ModelStorageIncompatible"
				}
			}
		}
	}

	// The service-level model echo: only a service whose spec.modelRefs entries
	// agree on one distinct ModelVersion has one. Read the requested refs, not
	// the resolved role map, so a heterogeneous spec with one entry missing
	// does not publish the surviving model as the service echo (design §3.3).
	// Per-role consumption reads rr.models.
	if len(refs) == 1 {
		rr.model = modelsByRef[refs[0]]
	}

	if rr.profile != nil {
		// Runtime resolution precedes the asset reads: the asset source of a
		// catalog slot comes from the resolved build, and the resolver's
		// failures take precedence over AssetNotFound (see the priority list
		// in the function comment). A missing model does not block runtime
		// resolution.
		if err := r.resolveRuntime(ctx, isvc, rr); err != nil {
			return nil, err
		}
	}

	if rr.profile != nil {
		if err := r.resolveAssetSources(ctx, rr); err != nil {
			return nil, err
		}
	}

	reportStorageUnresolved(rr)

	return rr, nil
}

// resolveAssetSources reads the source ConfigMap of every asset the runtime
// resolution gave a source. A missing ConfigMap is recorded as AssetNotFound
// (and slotSourceMissing when only a poll can notice its recreation); any other
// read error is returned for a retried reconcile.
func (r *InferenceServiceReconciler) resolveAssetSources(ctx context.Context, rr *resolveResult) error {
	for _, asset := range rr.profile.Spec.Assets {
		source := rr.assetSources[asset.Name]
		if source == "" {
			// An unresolved catalog slot: the runtime resolution already
			// recorded why no source was available.
			continue
		}
		cm := &corev1.ConfigMap{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: systemNamespace, Name: source}, cm); err != nil {
			if apierrors.IsNotFound(err) {
				origin, poll := assetMissingOrigin(asset, source)
				if poll {
					rr.slotSourceMissing = true
				}
				rr.failures = append(rr.failures, fmt.Sprintf(
					"Asset source ConfigMap %q (%s) not found in %s", source, origin, systemNamespace))
				if rr.reason == "" {
					rr.reason = "AssetNotFound"
				}
				continue
			}
			return err
		}
		rr.assets[asset.Name] = cm.Data
	}
	return nil
}

// reportStorageUnresolved records the Static/S3 storage requirement: every
// distinct ModelVersion the service consumes must have StorageResolved=True
// (the storage unit resolved by the storage-side integration or patched
// manually; design §3.3 Resolved). This check runs last so the reason priority
// follows the documented order: ProfileNotFound → ModelRefMismatch →
// ModelNotFound → ModelIncompatible → ModelStorageIncompatible → the GPU
// runtime reasons → AssetNotFound → ModelStorageUnresolved.
func reportStorageUnresolved(rr *resolveResult) {
	for _, mv := range distinctModels(rr.models) {
		if mv.Spec.Storage.Strategy != aiv1alpha1.StorageStrategyStatic &&
			mv.Spec.Storage.Strategy != aiv1alpha1.StorageStrategyS3 {
			continue
		}
		if !meta.IsStatusConditionTrue(mv.Status.Conditions, aiv1alpha1.ConditionStorageResolved) {
			rr.failures = append(rr.failures, fmt.Sprintf(
				"ModelVersion %s storage is not resolved (StorageResolved is not True)", mv.Name))
			if rr.reason == "" {
				rr.reason = "ModelStorageUnresolved"
			}
		}
	}
}

// fetchModelVersions reads every referenced ModelVersion. A missing object is
// returned in missingRefs (reported later, after the family check, so the
// reason priority follows the documented order); any other read error is
// returned for a retried reconcile.
func (r *InferenceServiceReconciler) fetchModelVersions(ctx context.Context, refs []string) (map[string]*aiv1alpha1.ModelVersion, []string, error) {
	modelsByRef := make(map[string]*aiv1alpha1.ModelVersion, len(refs))
	var missingRefs []string
	for _, ref := range refs {
		if errs := validation.IsDNS1123Subdomain(ref); len(errs) > 0 {
			// Values are validated by the VAP, but a malformed reference must
			// still resolve to a failure rather than a retried BadRequest.
			missingRefs = append(missingRefs, ref)
			continue
		}
		mv := &aiv1alpha1.ModelVersion{}
		if err := r.Get(ctx, types.NamespacedName{Name: ref}, mv); err != nil {
			if apierrors.IsNotFound(err) {
				missingRefs = append(missingRefs, ref)
				continue
			}
			return nil, nil, err
		}
		modelsByRef[ref] = mv
	}
	return modelsByRef, missingRefs, nil
}

// reportModelFamilyFailures records the two modelRefs failures that need no
// per-role analysis: entries spanning different spec.model values
// (ModelRefMismatch) and entries whose ModelVersion does not exist
// (ModelNotFound, naming the roles that reference it).
func reportModelFamilyFailures(rr *resolveResult, isvc *aiv1alpha1.InferenceService, refs []string, modelsByRef map[string]*aiv1alpha1.ModelVersion, missingRefs []string) {
	// All entries must belong to one model family: heterogeneous services
	// vary quantization or storage, never the model itself.
	var family string
	var familyConflicts []string
	for _, ref := range refs {
		mv, ok := modelsByRef[ref]
		if !ok {
			continue
		}
		if family == "" {
			family = mv.Spec.Model
			continue
		}
		if mv.Spec.Model != family {
			familyConflicts = append(familyConflicts, fmt.Sprintf("%s=%s", ref, mv.Spec.Model))
		}
	}
	if len(familyConflicts) > 0 {
		rr.failures = append(rr.failures, fmt.Sprintf(
			"modelRefs entries span different models; all entries must share one spec.model (%s; conflicting: %s)",
			family, strings.Join(familyConflicts, ", ")))
		if rr.reason == "" {
			rr.reason = "ModelRefMismatch"
		}
	}

	for _, ref := range missingRefs {
		var roles []string
		for roleName, roleRef := range isvc.Spec.ModelRefs {
			if roleRef == ref {
				roles = append(roles, roleName)
			}
		}
		slices.Sort(roles)
		rr.failures = append(rr.failures, fmt.Sprintf(
			"ModelRefs entry %q (roles: %s) does not exist", ref, strings.Join(roles, ", ")))
		if rr.reason == "" {
			rr.reason = "ModelNotFound"
		}
	}
}

// assetMissingOrigin names a missing asset source in the failure message and
// reports whether only a poll can notice its recreation. The profile index maps
// configMapRef names; any other source (a catalog slot, or a build mapping that
// replaced the ref) lives only in status.assets, which an unresolved service
// clears, so no watch can attribute it back to the service.
func assetMissingOrigin(asset aiv1alpha1.Asset, source string) (origin string, poll bool) {
	if asset.ConfigMapRef != nil && asset.ConfigMapRef.Name == source {
		return fmt.Sprintf("configMapRef of asset %q", asset.Name), false
	}
	return fmt.Sprintf("catalog entrypoint of asset %q", asset.Name), true
}

// resolveRuntime merges the per-role runtime resolution into rr. The GPU
// catalog is read when the profile has a GPU role; an all-CPU profile with
// explicit images and sources resolves without one (design §4.2). A transient
// read failure is returned so Reconcile retries with backoff. A missing or
// structurally invalid catalog for a GPU profile is recorded by the resolver
// as a Resolved failure (CatalogInvalid).
func (r *InferenceServiceReconciler) resolveRuntime(ctx context.Context, isvc *aiv1alpha1.InferenceService, rr *resolveResult) error {
	var catalog *gpuCatalog
	var catalogErr error
	if profileRequestsGPU(rr.profile) {
		catalog, catalogErr = r.loadGPUCatalog(ctx)
		if catalogErr != nil && !isCatalogParseError(catalogErr) {
			return catalogErr
		}
	}
	resolved := resolveRuntimes(isvc, rr.profile, catalog, catalogErr)
	rr.assetSources = resolved.assetSources
	rr.runtimes = resolved.runtimes
	rr.catalog = catalog
	rr.gpuResources = resolved.gpuResources
	rr.buildID = resolved.buildID
	rr.build = resolved.build
	rr.line = resolved.line
	rr.failures = append(rr.failures, resolved.failures...)
	if rr.reason == "" {
		rr.reason = resolved.reason
	}
	// A role that declares its own ServiceAccount must find it in the service
	// namespace before any Pod starts: a Pod admitted with a missing account
	// stays Pending with an error only its events explain.
	return r.validateRoleServiceAccounts(ctx, isvc, rr.profile, rr)
}

// loadGPUCatalog reads and parses the platform GPU catalog ConfigMap
// cubestack-system/cubestack-gpu-catalog. A missing ConfigMap is (nil, nil):
// only profiles with GPU roles require the catalog, so its absence is not an
// error here. A ConfigMap that exists but cannot be parsed is (nil,
// *catalogParseError), which resolveRuntimes reports as CatalogInvalid; any
// other error is a transient read failure the caller returns for a retry.
func (r *InferenceServiceReconciler) loadGPUCatalog(ctx context.Context) (*gpuCatalog, error) {
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: systemNamespace, Name: gpuCatalogName}, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	catalog, err := parseGPUCatalog(cm.Data)
	if err != nil {
		return nil, &catalogParseError{err: err}
	}
	return catalog, nil
}

// setResolvedCondition sets the Resolved condition from the resolve outcome.
func setResolvedCondition(conditions *[]metav1.Condition, rr *resolveResult) {
	if rr.resolved() {
		meta.SetStatusCondition(conditions, metav1.Condition{
			Type:    aiv1alpha1.ConditionResolved,
			Status:  metav1.ConditionTrue,
			Reason:  "Resolved",
			Message: "References resolve and the model is compatible",
		})
		return
	}
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type:    aiv1alpha1.ConditionResolved,
		Status:  metav1.ConditionFalse,
		Reason:  rr.reason,
		Message: strings.Join(rr.failures, "; "),
	})
}
