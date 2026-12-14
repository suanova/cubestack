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

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
	"github.com/suanova/cubestack/internal/renderer"
)

// resolveResult carries the referenced objects and the outcome of the Resolved
// checks. failures is non-empty when the service does not resolve; reason is
// the first failing check's reason (see design §3.3).
type resolveResult struct {
	profile      *aiv1alpha1.InferenceRuntimeProfile
	model        *aiv1alpha1.ModelVersion
	assets       map[string]map[string]string // asset name → source ConfigMap data
	assetSources map[string]string            // asset name → source ConfigMap name
	runtimes     map[string]renderer.RoleRuntime
	gpuResources map[string]bool  // every gpuTypes[].resource the catalog declares
	buildID      string           // set only when every GPU role agrees on one build
	build        *gpuCatalogBuild // set only when every GPU role agrees on one build
	// slotSourceMissing records that an asset source resolved from a catalog
	// slot (no explicit configMapRef) points at a ConfigMap that does not
	// exist. Unlike an explicit source, no profile index maps that ConfigMap to
	// the service, and the unresolved status clears status.assets (the
	// source-status index), so only a poll can notice its recreation.
	slotSourceMissing bool
	failures          []string
	reason            string
}

// resolved reports whether all reference checks passed.
func (rr *resolveResult) resolved() bool { return len(rr.failures) == 0 }

// resolve runs the Resolved checks in order: profile exists, model exists and
// is compatible, the model storage is compatible with the profile's consumption
// mode, the runtime resolves through the GPU catalog, every resolved asset
// source exists in cubestack-system, and Static/S3 model storage is resolved.
// All checks that can run do so and the message aggregates every failure;
// reason is the first one (design §3.3).
//
// The effective reason priority for combined failures follows that execution
// order: ProfileNotFound → ModelNotFound → ModelIncompatible →
// ModelStorageIncompatible → resolveRuntimes' own stage order → AssetNotFound
// → ModelStorageUnresolved. The resolver's stages, short-circuiting between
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

	model := &aiv1alpha1.ModelVersion{}
	if err := r.Get(ctx, types.NamespacedName{Name: isvc.Spec.ModelRef}, model); err != nil {
		if apierrors.IsNotFound(err) {
			rr.failures = append(rr.failures, fmt.Sprintf("ModelRef %q does not exist", isvc.Spec.ModelRef))
			if rr.reason == "" {
				rr.reason = "ModelNotFound"
			}
		} else {
			return nil, err
		}
	} else {
		rr.model = model
	}

	if rr.profile != nil && rr.model != nil {
		if !slices.Contains(rr.profile.Spec.ModelRequirements.Architectures, rr.model.Spec.Architecture) ||
			!slices.Contains(rr.profile.Spec.ModelRequirements.Quantization, rr.model.Spec.Quantization) {
			rr.failures = append(rr.failures, fmt.Sprintf(
				"Model %s/%s is not supported by profile %s (requires architecture in %v and quantization in %v)",
				rr.model.Spec.Architecture, rr.model.Spec.Quantization, rr.profile.Name,
				rr.profile.Spec.ModelRequirements.Architectures, rr.profile.Spec.ModelRequirements.Quantization))
			if rr.reason == "" {
				rr.reason = "ModelIncompatible"
			}
		}

		// S3 storage is consumed by URI, never by a mounted volume: a profile
		// declaring podTemplate mounts[] is incompatible with an S3 ModelVersion.
		// Checked before the asset sources so the reason priority follows the
		// documented order (design §3.3 Resolved).
		if rr.model.Spec.Storage.Strategy == aiv1alpha1.StorageStrategyS3 {
			for _, role := range rr.profile.Spec.Roles {
				if len(role.PodTemplate.Mounts) > 0 {
					rr.failures = append(rr.failures, fmt.Sprintf(
						"ModelVersion %s uses S3 storage but profile %s declares podTemplate mounts[] (an S3 engine consumes the model by URI, design §4.5)",
						rr.model.Name, rr.profile.Name))
					if rr.reason == "" {
						rr.reason = "ModelStorageIncompatible"
					}
					break
				}
			}
		}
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
				} else {
					return nil, err
				}
			} else {
				rr.assets[asset.Name] = cm.Data
			}
		}
	}

	// Static/S3 strategy: require StorageResolved=True on the ModelVersion
	// (the storage unit resolved by the storage-side integration or patched
	// manually; design §3.3 Resolved). This check runs last so the reason
	// priority follows the documented order: ProfileNotFound → ModelNotFound
	// → ModelIncompatible → ModelStorageIncompatible → the GPU runtime
	// reasons → AssetNotFound → ModelStorageUnresolved.
	if rr.model != nil && (rr.model.Spec.Storage.Strategy == aiv1alpha1.StorageStrategyStatic ||
		rr.model.Spec.Storage.Strategy == aiv1alpha1.StorageStrategyS3) {
		if !meta.IsStatusConditionTrue(rr.model.Status.Conditions, aiv1alpha1.ConditionStorageResolved) {
			rr.failures = append(rr.failures, fmt.Sprintf(
				"ModelVersion %s storage is not resolved (StorageResolved is not True)",
				rr.model.Name))
			if rr.reason == "" {
				rr.reason = "ModelStorageUnresolved"
			}
		}
	}

	return rr, nil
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
// catalog is read when the profile has a GPU role or any role declares
// extendedResources: an all-CPU profile with explicit images and sources and
// no extended resource resolves without one (design §4.2). A profile that
// declares extendedResources reads the catalog for its resource set alone — a
// missing ConfigMap contributes no GPU names and does not fail the profile.
// A transient read failure is returned for every profile that reads the
// catalog, so Reconcile retries with backoff: proceeding with an empty
// resource set would let an extendedResources pair name a catalog GPU without
// gpuPerPod's product-type pin. A missing or structurally invalid catalog for
// a GPU profile is recorded by the resolver as a Resolved failure
// (CatalogInvalid).
func (r *InferenceServiceReconciler) resolveRuntime(ctx context.Context, isvc *aiv1alpha1.InferenceService, rr *resolveResult) error {
	var catalog *gpuCatalog
	var catalogErr error
	gpuProfile := profileRequestsGPU(rr.profile)
	if gpuProfile || profileDeclaresExtendedResources(rr.profile) {
		catalog, catalogErr = r.loadGPUCatalog(ctx)
		if catalogErr != nil && !isCatalogParseError(catalogErr) {
			return catalogErr
		}
		if catalogErr != nil && !gpuProfile {
			// An all-CPU profile: the unparsable catalog contributes no
			// resource names, and nothing else in the resolution needs it.
			catalog, catalogErr = nil, nil
		}
	}
	resolved := resolveRuntimes(isvc, rr.profile, catalog, catalogErr)
	rr.assetSources = resolved.assetSources
	rr.runtimes = resolved.runtimes
	rr.gpuResources = resolved.gpuResources
	rr.buildID = resolved.buildID
	rr.build = resolved.build
	rr.failures = append(rr.failures, resolved.failures...)
	if rr.reason == "" {
		rr.reason = resolved.reason
	}
	return nil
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
