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

// resolve runs the Resolved checks in order: profile exists, model exists and
// is compatible, the model storage is compatible with the profile's consumption
// mode, the runtime resolves through the GPU catalog, every resolved asset
// source exists in cubestack-system, and Static/S3 model storage is resolved.
// All checks that can run do so and the message aggregates every failure;
// reason is the first one (design §3.3).
//
// The effective reason priority for combined failures follows that execution
// order: ProfileNotFound → ModelNotFound → ModelIncompatible →
// ModelStorageIncompatible → resolveRuntimes' own stage order →
// ServiceAccountNotFound → AssetNotFound → ModelStorageUnresolved. The
// resolver's stages, short-circuiting between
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
					origin := fmt.Sprintf("catalog entrypoint of asset %q", asset.Name)
					if asset.ConfigMapRef != nil {
						origin = fmt.Sprintf("configMapRef of asset %q", asset.Name)
					} else {
						// A catalog slot source: no index maps its recreation to
						// the service, so Reconcile must poll for it.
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

// resolveRuntime merges the per-role runtime resolution into rr. The GPU
// catalog is read only when the profile has a GPU role: an all-CPU profile with
// explicit images and sources resolves without one (design §4.2), so a
// transient catalog read failure must not delay it. For profiles that need the
// catalog, a transient read failure is returned so Reconcile retries with
// backoff; a missing or structurally invalid catalog is recorded by the
// resolver as a Resolved failure (CatalogInvalid).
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
