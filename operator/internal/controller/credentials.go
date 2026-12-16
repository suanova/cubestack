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
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

// Annotation keys of the S3 credentials copy (design §3.1 S3 strategy): the
// audit chain records which source version the copy was synced from, echoed
// into InferenceService status.model.credentials.
const (
	credentialsSourceAnnotationKey  = "ai.cubestack.io/credentials-source"
	credentialsVersionAnnotationKey = "ai.cubestack.io/credentials-source-version"
)

// credentialSource returns the source credentials Secret of a model that
// needs an S3 credentials copy, or false when the model needs none.
func credentialSource(model *aiv1alpha1.ModelVersion) (string, bool) {
	if model.Spec.Storage.Strategy != aiv1alpha1.StorageStrategyS3 ||
		model.Spec.Storage.S3 == nil || model.Spec.Storage.S3.CredentialsRef == nil {
		return "", false
	}
	return model.Spec.Storage.S3.CredentialsRef.Name, true
}

// provisionModelCredentials creates or syncs the S3 credentials Secret copy of
// every distinct S3 model the service resolves (design §3.1 S3 strategy): content copied verbatim from the source Secret in
// cubestack-system, ownerRef to the service, annotations recording the source
// name and resourceVersion. Rotation of the source Secret re-syncs the copy;
// the copy is create/update-only — never deleted here, the ownerRef GC removes
// it with the service. The returned map is keyed by ModelVersion name and
// holds the synced source echo of every model that has one; a service with a
// single distinct model additionally mirrors it into status.model.credentials
// (design §3.3).
//
// The ledger is the controller-written status record of every credentials copy
// this service has provisioned and its trusted source. Copies still present
// after their models leave spec.modelRefs keep syncing from the ledger until
// the service is deleted, so retiring workloads and running Pods continue to
// receive rotations (design §3.3).
func (r *InferenceServiceReconciler) provisionModelCredentials(
	ctx context.Context,
	isvc *aiv1alpha1.InferenceService,
	models map[string]*aiv1alpha1.ModelVersion,
	ledger []aiv1alpha1.ModelCredentialsCopyStatus,
) (map[string]*aiv1alpha1.ModelCredentialsStatus, []aiv1alpha1.ModelCredentialsCopyStatus, error) {
	distinct := distinctModels(models)
	multi := len(distinct) > 1
	echoes := make(map[string]*aiv1alpha1.ModelCredentialsStatus, len(distinct))
	ledgerByCopy := make(map[string]string, len(ledger)+len(distinct))
	for _, entry := range ledger {
		ledgerByCopy[entry.Name] = entry.Source
	}

	var errs []error
	for _, model := range distinct {
		sourceName, ok := credentialSource(model)
		if !ok {
			continue
		}
		name := modelCredentialsSecretName(isvc.Name, model.Name, multi)
		status, err := r.provisionModelCredential(ctx, isvc, model, name)
		if err != nil {
			errs = append(errs, fmt.Errorf("credentials copy %s: %w", name, err))
			continue
		}
		ledgerByCopy[name] = sourceName
		if status != nil {
			echoes[model.Name] = status
		}
	}

	var newLedger []aiv1alpha1.ModelCredentialsCopyStatus
	if len(ledgerByCopy) > 0 {
		newLedger = make([]aiv1alpha1.ModelCredentialsCopyStatus, 0, len(ledgerByCopy))
		for name, source := range ledgerByCopy {
			newLedger = append(newLedger, aiv1alpha1.ModelCredentialsCopyStatus{Name: name, Source: source})
		}
		slices.SortFunc(newLedger, func(a, b aiv1alpha1.ModelCredentialsCopyStatus) int {
			return strings.Compare(a.Name, b.Name)
		})
	}
	return echoes, newLedger, errors.Join(errs...)
}

// syncLedgerCredentialCopies syncs every credentials copy recorded in the
// controller's status ledger from its trusted source. It runs independently of
// resolution, rendering and desired provisioning so retired copies keep
// rotating when an earlier stage fails; per-copy failures emit Warning Events
// and are returned so the reconcile retries without blocking the pass.
func (r *InferenceServiceReconciler) syncLedgerCredentialCopies(ctx context.Context, isvc *aiv1alpha1.InferenceService) error {
	var errs []error
	for _, entry := range isvc.Status.CredentialsCopies {
		if err := r.syncLedgerCredentialCopy(ctx, isvc, entry); err != nil {
			r.reportLedgerCredentialSyncError(isvc, entry.Name, err)
			errs = append(errs, fmt.Errorf("credentials copy %s: %w", entry.Name, err))
		}
	}
	return errors.Join(errs...)
}

// syncLedgerCredentialCopy refreshes a credentials copy from the
// controller-written ledger (design §3.1 S3). The source comes only from the
// ledger, never from the copy's name, annotations or owner references.
func (r *InferenceServiceReconciler) syncLedgerCredentialCopy(ctx context.Context, isvc *aiv1alpha1.InferenceService, entry aiv1alpha1.ModelCredentialsCopyStatus) error {
	copy := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Name: entry.Name, Namespace: isvc.Namespace}, copy); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if owner := metav1.GetControllerOf(copy); owner == nil || owner.UID != isvc.UID {
		return nil
	}
	return r.syncCredentialCopy(ctx, copy, entry.Source)
}

// reportLedgerCredentialSyncError surfaces a ledger-copy sync failure as a
// Warning Event. The reconcile still applies desired changes and requeues for
// a retry, so a stuck copy cannot block the workloads that retire it.
func (r *InferenceServiceReconciler) reportLedgerCredentialSyncError(isvc *aiv1alpha1.InferenceService, copyName string, err error) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, "SecretCopyFailed", "SyncCredentialsCopies",
		"credentials copy %s: %v", copyName, err)
}

// syncCredentialCopy refreshes a credentials copy from a validated source
// Secret. A missing source is left untouched: there is nothing left to rotate
// into the copy.
func (r *InferenceServiceReconciler) syncCredentialCopy(ctx context.Context, copy *corev1.Secret, sourceName string) error {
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
		copy.Annotations[credentialsSourceAnnotationKey] == source.Name &&
		copy.Annotations[credentialsVersionAnnotationKey] == source.ResourceVersion {
		return nil
	}
	updated := copy.DeepCopy()
	updated.Data = source.Data
	updated.Type = secretType
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	updated.Annotations[credentialsSourceAnnotationKey] = source.Name
	updated.Annotations[credentialsVersionAnnotationKey] = source.ResourceVersion
	return r.Update(ctx, updated)
}

// provisionModelCredential syncs one model's credentials copy.
func (r *InferenceServiceReconciler) provisionModelCredential(ctx context.Context, isvc *aiv1alpha1.InferenceService, model *aiv1alpha1.ModelVersion, secretName string) (*aiv1alpha1.ModelCredentialsStatus, error) {
	sourceName, ok := credentialSource(model)
	if !ok {
		return nil, nil
	}

	source := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: systemNamespace, Name: sourceName}, source); err != nil {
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
