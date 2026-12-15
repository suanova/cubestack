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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

// Annotation keys of the S3 credentials copy (design §3.1 S3 strategy): the
// audit chain records which source version the copy was synced from, echoed
// into InferenceService status.model.credentials.
const (
	credentialsSourceAnnotationKey  = "ai.cubestack.io/credentials-source"
	credentialsVersionAnnotationKey = "ai.cubestack.io/credentials-source-version"
)

// provisionModelCredentials creates or syncs the S3 credentials Secret copy of
// every distinct S3 model the service resolves (design §3.1 S3 strategy): content copied verbatim from the source Secret in
// cubestack-system, ownerRef to the service, annotations recording the source
// name and resourceVersion. Rotation of the source Secret re-syncs the copy;
// the copy is create/update-only — never deleted here, the ownerRef GC removes
// it with the service. The returned map is keyed by ModelVersion name and
// holds the synced source echo of every model that has one; a service with a
// single distinct model additionally mirrors it into status.model.credentials
// (design §3.3).
func (r *InferenceServiceReconciler) provisionModelCredentials(ctx context.Context, isvc *aiv1alpha1.InferenceService, models map[string]*aiv1alpha1.ModelVersion) (map[string]*aiv1alpha1.ModelCredentialsStatus, error) {
	distinct := distinctModels(models)
	multi := len(distinct) > 1
	echoes := make(map[string]*aiv1alpha1.ModelCredentialsStatus, len(distinct))
	desired := make(map[string]bool, len(distinct))
	trustedSources := make(map[string]bool, len(distinct))
	for _, model := range distinct {
		name := modelCredentialsSecretName(isvc.Name, model.Name, multi)
		status, err := r.provisionModelCredential(ctx, isvc, model, name)
		if err != nil {
			return nil, err
		}
		if status != nil {
			echoes[model.Name] = status
			desired[name] = true
			trustedSources[model.Spec.Storage.S3.CredentialsRef.Name] = true
		}
	}
	if err := r.syncLiveCredentialCopies(ctx, isvc, desired, trustedSources); err != nil {
		return nil, err
	}
	return echoes, nil
}

// syncLiveCredentialCopies keeps every credentials copy still mounted by the
// service's existing workloads in sync with its source Secret. A modelRefs
// change can rename the copies (the distinct-model naming rule) before a
// dependency-gated workload adopts its new template; until it retires, the
// copy it mounts must keep receiving rotations (design §3.1).
func (r *InferenceServiceReconciler) syncLiveCredentialCopies(ctx context.Context, isvc *aiv1alpha1.InferenceService, desired, trustedSources map[string]bool) error {
	names, err := r.liveCredentialSecretNames(ctx, isvc)
	if err != nil {
		return err
	}
	for _, name := range names {
		if desired[name] {
			continue
		}
		copy := &corev1.Secret{}
		if err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: isvc.Namespace}, copy); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if owner := metav1.GetControllerOf(copy); owner == nil || owner.UID != isvc.UID {
			continue
		}
		sourceName, err := r.liveCredentialSource(ctx, isvc.Name, name, copy, trustedSources)
		if err != nil {
			return err
		}
		if sourceName == "" {
			continue
		}
		if err := r.syncLiveCredentialCopy(ctx, copy, sourceName); err != nil {
			return err
		}
	}
	return nil
}

// liveCredentialSource resolves the source Secret name of a live credentials
// copy from trusted platform objects; the copy's own annotations are mutable
// in the user namespace and cannot be trusted on their own. A suffixed copy
// names its ModelVersion, whose credentialsRef supplies the source. The
// legacy single-model name carries no ModelVersion: it accepts its recorded
// source only when that source belongs to one of the service's resolved
// models.
func (r *InferenceServiceReconciler) liveCredentialSource(ctx context.Context, isvcName, copyName string, copy *corev1.Secret, trustedSources map[string]bool) (string, error) {
	if copyName == isvcName+"-model-main-credentials" {
		source := copy.Annotations[credentialsSourceAnnotationKey]
		if trustedSources[source] {
			return source, nil
		}
		return "", nil
	}
	prefix := isvcName + "-model-main-"
	const suffix = "-credentials"
	if !strings.HasPrefix(copyName, prefix) || !strings.HasSuffix(copyName, suffix) {
		return "", nil
	}
	mvName := strings.TrimSuffix(strings.TrimPrefix(copyName, prefix), suffix)
	if mvName == "" {
		return "", nil
	}
	mv := &aiv1alpha1.ModelVersion{}
	if err := r.Get(ctx, client.ObjectKey{Name: mvName}, mv); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}
	if mv.Spec.Storage.Strategy != aiv1alpha1.StorageStrategyS3 ||
		mv.Spec.Storage.S3 == nil || mv.Spec.Storage.S3.CredentialsRef == nil {
		return "", nil
	}
	return mv.Spec.Storage.S3.CredentialsRef.Name, nil
}

// liveCredentialSecretNames returns the credentials Secret names mounted by
// the service's existing workloads.
func (r *InferenceServiceReconciler) liveCredentialSecretNames(ctx context.Context, isvc *aiv1alpha1.InferenceService) ([]string, error) {
	var deps appsv1.DeploymentList
	if err := r.List(ctx, &deps, client.InNamespace(isvc.Namespace), client.MatchingLabels{managedByLabelKey: managedByValue}); err != nil {
		return nil, err
	}
	var lws leaderworkersetv1.LeaderWorkerSetList
	if err := r.List(ctx, &lws, client.InNamespace(isvc.Namespace), client.MatchingLabels{managedByLabelKey: managedByValue}); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	add := func(obj client.Object) {
		owner := metav1.GetControllerOf(obj)
		if owner == nil || owner.UID != isvc.UID {
			return
		}
		pt, ok := workloadPodTemplate(obj)
		if !ok {
			return
		}
		for i := range pt.Spec.Volumes {
			v := &pt.Spec.Volumes[i]
			if v.Name == aiv1alpha1.ModelCredentialsVolumeName && v.Secret != nil && v.Secret.SecretName != "" {
				seen[v.Secret.SecretName] = true
			}
		}
	}
	for i := range deps.Items {
		add(&deps.Items[i])
	}
	for i := range lws.Items {
		add(&lws.Items[i])
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	slices.Sort(names)
	return names, nil
}

// syncLiveCredentialCopy refreshes a live-workload credentials copy from the
// validated source Secret.
func (r *InferenceServiceReconciler) syncLiveCredentialCopy(ctx context.Context, copy *corev1.Secret, sourceName string) error {
	source := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: systemNamespace, Name: sourceName}, source); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if _, ok := source.Data[aiv1alpha1.ModelCredentialsKey]; !ok {
		return fmt.Errorf("source credentials Secret %q in %s must contain data key %q",
			source.Name, systemNamespace, aiv1alpha1.ModelCredentialsKey)
	}
	secretType := source.Type
	if secretType == "" {
		secretType = corev1.SecretTypeOpaque
	}
	if apiequality.Semantic.DeepEqual(copy.Data, source.Data) &&
		copy.Type == secretType &&
		copy.Annotations[credentialsVersionAnnotationKey] == source.ResourceVersion {
		return nil
	}
	updated := copy.DeepCopy()
	updated.Data = source.Data
	updated.Type = secretType
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	updated.Annotations[credentialsVersionAnnotationKey] = source.ResourceVersion
	return r.Update(ctx, updated)
}

// provisionModelCredential syncs one model's credentials copy.
func (r *InferenceServiceReconciler) provisionModelCredential(ctx context.Context, isvc *aiv1alpha1.InferenceService, model *aiv1alpha1.ModelVersion, secretName string) (*aiv1alpha1.ModelCredentialsStatus, error) {
	if model.Spec.Storage.Strategy != aiv1alpha1.StorageStrategyS3 ||
		model.Spec.Storage.S3 == nil || model.Spec.Storage.S3.CredentialsRef == nil {
		return nil, nil
	}

	source := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: systemNamespace, Name: model.Spec.Storage.S3.CredentialsRef.Name}, source); err != nil {
		return nil, err
	}
	// The single-key contract is enforced here rather than at the mount: the
	// pod volume maps the key to the fixed single file, so a source Secret
	// without it would only fail at kubelet time.
	if _, ok := source.Data[aiv1alpha1.ModelCredentialsKey]; !ok {
		return nil, fmt.Errorf("source credentials Secret %q in %s must contain data key %q",
			source.Name, systemNamespace, aiv1alpha1.ModelCredentialsKey)
	}

	secretType := source.Type
	if secretType == "" {
		secretType = corev1.SecretTypeOpaque
	}
	name := secretName
	copy := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: isvc.Namespace,
			Labels: map[string]string{
				inferenceServiceLabelKey: isvc.Name,
				modelLabelKey:            modelKeyMain,
				profileLabelKey:          isvc.Spec.ProfileRef,
				managedByLabelKey:        managedByValue,
			},
			Annotations: map[string]string{
				credentialsSourceAnnotationKey:  source.Name,
				credentialsVersionAnnotationKey: source.ResourceVersion,
			},
		},
		Type: secretType,
		Data: source.Data,
	}
	if err := ctrl.SetControllerReference(isvc, copy, r.Scheme); err != nil {
		return nil, err
	}

	existing := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{Name: copy.Name, Namespace: copy.Namespace}, existing)
	switch {
	case apierrors.IsNotFound(err):
		if err := r.Create(ctx, copy); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		// A same-name Secret not controlled by this service must never be
		// accepted silently: the pod volumes would consume a foreign secret.
		if err := ensureOwned(existing, isvc.UID); err != nil {
			return nil, err
		}
		// Re-sync on content or source-version change (rotation). Compare the
		// copy's actual data, not the annotation: an in-place edit of the copy
		// must still be repaired.
		if !apiequality.Semantic.DeepEqual(existing.Data, copy.Data) ||
			existing.Annotations[credentialsSourceAnnotationKey] != source.Name ||
			existing.Annotations[credentialsVersionAnnotationKey] != source.ResourceVersion {
			copy.ResourceVersion = existing.ResourceVersion
			if err := r.Update(ctx, copy); err != nil {
				return nil, err
			}
		}
	}

	return &aiv1alpha1.ModelCredentialsStatus{Source: source.Name, ResourceVersion: source.ResourceVersion}, nil
}

// addCredentialsVolume injects the S3 credentials Secret volume of
// <isvc>-model-<key>-credentials into the pod spec of a role that referenced
// {{ model.credentialsPath }} (design §4.5): the single credentials key is
// mounted read-only as the fixed file ModelCredentialsFilePath.
func addCredentialsVolume(spec *corev1.PodSpec, secretName string) {
	volume := corev1.Volume{
		Name: aiv1alpha1.ModelCredentialsVolumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: secretName,
				// 0444: the engine container may run as a non-root user.
				DefaultMode: ptr(int32(0444)),
				Items: []corev1.KeyToPath{
					{Key: aiv1alpha1.ModelCredentialsKey, Path: aiv1alpha1.ModelCredentialsFile},
				},
			},
		},
	}
	spec.Volumes = append(spec.Volumes, volume)
	spec.Containers[0].VolumeMounts = append(spec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name:      aiv1alpha1.ModelCredentialsVolumeName,
		MountPath: aiv1alpha1.ModelCredentialsDir,
		ReadOnly:  true,
	})
}
