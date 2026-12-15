package controller

import (
	"context"
	"sync"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

// Cache index field names shared by the controllers. They are registered once
// per manager by registerSharedIndexes; controllers must not call IndexField
// with these names themselves.
const (
	// modelRefsIndexKey is the cache index field for the values of
	// InferenceService.spec.modelRefs: every distinct ModelVersion the service
	// references, so a ModelVersion's usedBy rebuild and watch find the
	// service through any role entry.
	modelRefsIndexKey = "spec.modelRefs"

	// profileRefIndexKey is the cache index field for InferenceService.spec.profileRef.
	profileRefIndexKey = "spec.profileRef"

	// assetConfigMapRefIndexKey is the cache index field for
	// InferenceRuntimeProfile assets[].configMapRef.name.
	assetConfigMapRefIndexKey = "assets[].configMapRef.name"

	// assetSourceStatusIndexKey is the cache index field for
	// InferenceService status.assets[].source. It backs the source-ConfigMap
	// watch: a source resolved through the GPU catalog is recorded only in the
	// service's status, so the profile index cannot find the service.
	assetSourceStatusIndexKey = "status.assets[].source"

	// credentialsRefIndexKey is the cache index field for
	// ModelVersion storage.s3.credentialsRef.name.
	credentialsRefIndexKey = "storage.s3.credentialsRef.name"

	// credentialsCopySourceIndexKey is the cache index field for the source
	// Secrets recorded in InferenceService status.credentialsCopies. It backs
	// the source-Secret watch for retired copies: once a model leaves
	// spec.modelRefs, the modelRefs index no longer finds the service, but its
	// ledger still authorizes the copy that keeps rotating.
	credentialsCopySourceIndexKey = "status.credentialsCopies[].source"

	// aigatewayRouterIndexKey is the cache index field for
	// InferenceService.spec.route.aigatewayRouter, holding the selected shared
	// route name for published services. It backs the shared catalog route
	// watches: an edit to either route re-enqueues exactly the services attached
	// to it, whose rules must be reconciled against the edited object.
	aigatewayRouterIndexKey = "spec.route.aigatewayRouter"
)

var (
	registerIndexesOnce sync.Once
	registerIndexesErr  error
)

// registerSharedIndexes registers the reverse-lookup cache indexes shared by
// the ModelVersion, InferenceRuntimeProfile and InferenceService controllers.
// It is guarded by sync.Once because client-go rejects a second registration
// of the same index name with "indexer conflict"; every controller calls it
// from SetupWithManager and the first call wins.
func registerSharedIndexes(mgr ctrl.Manager) error {
	registerIndexesOnce.Do(func() {
		registerIndexesErr = registerAllIndexes(mgr)
	})
	return registerIndexesErr
}

func registerAllIndexes(mgr ctrl.Manager) error {
	ctx := context.Background()
	if err := mgr.GetCache().IndexField(ctx, &aiv1alpha1.InferenceService{}, modelRefsIndexKey,
		func(o client.Object) []string {
			return sortedModelRefs(o.(*aiv1alpha1.InferenceService).Spec.ModelRefs)
		}); err != nil {
		return err
	}
	if err := mgr.GetCache().IndexField(ctx, &aiv1alpha1.InferenceService{}, profileRefIndexKey,
		func(o client.Object) []string {
			return []string{o.(*aiv1alpha1.InferenceService).Spec.ProfileRef}
		}); err != nil {
		return err
	}
	// Only published services contribute to the index; the key is the selected
	// route name, so either shared-route watch finds exactly its own services.
	if err := mgr.GetCache().IndexField(ctx, &aiv1alpha1.InferenceService{}, aigatewayRouterIndexKey,
		func(o client.Object) []string {
			isvc := o.(*aiv1alpha1.InferenceService)
			if !isvc.Spec.Route.Published() {
				return nil
			}
			return []string{string(isvc.Spec.Route.AIGatewayRouter)}
		}); err != nil {
		return err
	}
	// The sources recorded in status are the ones actually copied — including
	// entrypoints a catalog slot resolved to, which no profile names. Empty
	// sources are skipped and repeated sources collapsed, so a service that
	// resolves two assets to the same ConfigMap indexes it once.
	if err := mgr.GetCache().IndexField(ctx, &aiv1alpha1.InferenceService{}, assetSourceStatusIndexKey,
		func(o client.Object) []string {
			isvc := o.(*aiv1alpha1.InferenceService)
			sources := make([]string, 0, len(isvc.Status.Assets))
			seen := make(map[string]struct{}, len(isvc.Status.Assets))
			for _, asset := range isvc.Status.Assets {
				if asset.Source == "" {
					continue
				}
				if _, ok := seen[asset.Source]; ok {
					continue
				}
				seen[asset.Source] = struct{}{}
				sources = append(sources, asset.Source)
			}
			return sources
		}); err != nil {
		return err
	}
	if err := mgr.GetCache().IndexField(ctx, &aiv1alpha1.InferenceService{}, credentialsCopySourceIndexKey,
		func(o client.Object) []string {
			isvc := o.(*aiv1alpha1.InferenceService)
			sources := make([]string, 0, len(isvc.Status.CredentialsCopies))
			seen := make(map[string]struct{}, len(isvc.Status.CredentialsCopies))
			for _, copy := range isvc.Status.CredentialsCopies {
				if copy.Source == "" {
					continue
				}
				if _, ok := seen[copy.Source]; ok {
					continue
				}
				seen[copy.Source] = struct{}{}
				sources = append(sources, copy.Source)
			}
			return sources
		}); err != nil {
		return err
	}
	if err := mgr.GetCache().IndexField(ctx, &aiv1alpha1.InferenceRuntimeProfile{}, assetConfigMapRefIndexKey,
		func(o client.Object) []string {
			irp := o.(*aiv1alpha1.InferenceRuntimeProfile)
			refs := make([]string, 0, len(irp.Spec.Assets))
			for _, asset := range irp.Spec.Assets {
				if name := assetSourceName(asset); name != "" {
					refs = append(refs, name)
				}
			}
			return refs
		}); err != nil {
		return err
	}
	// Only S3 ModelVersions with a credentialsRef participate; the index entry
	// must stay empty for every other storage strategy.
	return mgr.GetCache().IndexField(ctx, &aiv1alpha1.ModelVersion{}, credentialsRefIndexKey,
		func(o client.Object) []string {
			mv := o.(*aiv1alpha1.ModelVersion)
			if mv.Spec.Storage.Strategy != aiv1alpha1.StorageStrategyS3 ||
				mv.Spec.Storage.S3 == nil || mv.Spec.Storage.S3.CredentialsRef == nil {
				return nil
			}
			return []string{mv.Spec.Storage.S3.CredentialsRef.Name}
		})
}
