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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

var _ = Describe("provisionModelCredentials", func() {
	BeforeEach(func() { ensureSystemNamespace() })

	It("keeps syncing a credentials copy still mounted by a live workload", func() {
		sourceA := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cred-live-src-a", Namespace: systemNamespace},
			Data:       map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("rotated-a")},
		}
		sourceB := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cred-live-src-b", Namespace: systemNamespace},
			Data:       map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("b")},
		}
		for _, src := range []*corev1.Secret{sourceA, sourceB} {
			Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, src))).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, src) }()
		}

		isvc := validInferenceService("cred-live", "ignored")
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, isvc) }()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(isvc), isvc)).To(Succeed())

		legacyName := isvc.Name + "-model-main-credentials"
		legacy := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      legacyName,
				Namespace: testNamespace,
				Labels:    map[string]string{managedByLabelKey: managedByValue},
				Annotations: map[string]string{
					credentialsSourceAnnotationKey:  sourceA.Name,
					credentialsVersionAnnotationKey: "1",
				},
			},
			Data: map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("stale-a")},
		}
		Expect(ctrl.SetControllerReference(isvc, legacy, testScheme)).To(Succeed())
		Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, legacy) }()

		// The prefill workload is gated on decode and still mounts the legacy
		// single-model copy while the service switches to two distinct models.
		live := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      isvc.Name + "-prefill",
				Namespace: testNamespace,
				Labels:    map[string]string{managedByLabelKey: managedByValue},
			},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{testForeignLabelKey: testApplyPrefillRole}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{testForeignLabelKey: testApplyPrefillRole}},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: mainContainerName, Image: testEngineImage}},
						Volumes: []corev1.Volume{{
							Name: aiv1alpha1.ModelCredentialsVolumeName,
							VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
								SecretName: legacyName,
							}},
						}},
					},
				},
			},
		}
		Expect(ctrl.SetControllerReference(isvc, live, testScheme)).To(Succeed())
		Expect(k8sClient.Create(ctx, live)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, live) }()

		mvA := validS3ModelVersion("cred-live-a", sourceA.Name)
		mvB := validS3ModelVersion("cred-live-b", sourceB.Name)

		r := &InferenceServiceReconciler{Client: k8sClient, Scheme: testScheme}
		_, err := r.provisionModelCredentials(ctx, isvc, map[string]*aiv1alpha1.ModelVersion{
			testApplyPrefillRole: mvA,
			testApplyDecodeRole:  mvB,
		})
		Expect(err).NotTo(HaveOccurred())

		got := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: legacyName, Namespace: testNamespace}, got)).To(Succeed())
		Expect(got.Data).To(Equal(sourceA.Data))
		Expect(got.Annotations[credentialsVersionAnnotationKey]).To(Equal(sourceA.ResourceVersion))
	})

	It("ignores a tampered credentials-source annotation on a legacy live copy", func() {
		legit := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cred-tamper-legit", Namespace: systemNamespace},
			Data:       map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("legit")},
		}
		foreign := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cred-tamper-foreign", Namespace: systemNamespace},
			Data:       map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("foreign")},
		}
		for _, src := range []*corev1.Secret{legit, foreign} {
			Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, src))).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, src) }()
		}

		isvc := validInferenceService("cred-tamper", "ignored")
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, isvc) }()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(isvc), isvc)).To(Succeed())

		legacyName := isvc.Name + "-model-main-credentials"
		legacy := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      legacyName,
				Namespace: testNamespace,
				Labels:    map[string]string{managedByLabelKey: managedByValue},
				Annotations: map[string]string{
					credentialsSourceAnnotationKey:  foreign.Name,
					credentialsVersionAnnotationKey: "1",
				},
			},
			Data: map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("stale")},
		}
		Expect(ctrl.SetControllerReference(isvc, legacy, testScheme)).To(Succeed())
		Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, legacy) }()

		live := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      isvc.Name + "-prefill",
				Namespace: testNamespace,
				Labels:    map[string]string{managedByLabelKey: managedByValue},
			},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{testForeignLabelKey: testApplyPrefillRole}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{testForeignLabelKey: testApplyPrefillRole}},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: mainContainerName, Image: testEngineImage}},
						Volumes: []corev1.Volume{{
							Name: aiv1alpha1.ModelCredentialsVolumeName,
							VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
								SecretName: legacyName,
							}},
						}},
					},
				},
			},
		}
		Expect(ctrl.SetControllerReference(isvc, live, testScheme)).To(Succeed())
		Expect(k8sClient.Create(ctx, live)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, live) }()

		mvA := validS3ModelVersion("cred-tamper-a", legit.Name)
		mvB := validS3ModelVersion("cred-tamper-b", legit.Name)
		r := &InferenceServiceReconciler{Client: k8sClient, Scheme: testScheme}
		_, err := r.provisionModelCredentials(ctx, isvc, map[string]*aiv1alpha1.ModelVersion{
			testApplyPrefillRole: mvA,
			testApplyDecodeRole:  mvB,
		})
		Expect(err).NotTo(HaveOccurred())

		got := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: legacyName, Namespace: testNamespace}, got)).To(Succeed())
		Expect(got.Data).To(Equal(map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("stale")}))
	})

	It("derives a suffixed live copy's source from its ModelVersion, not the annotation", func() {
		source := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cred-suffix-src", Namespace: systemNamespace},
			Data:       map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("rotated")},
		}
		foreign := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cred-suffix-foreign", Namespace: systemNamespace},
			Data:       map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("foreign")},
		}
		for _, src := range []*corev1.Secret{source, foreign} {
			Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, src))).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, src) }()
		}

		mvOld := validS3ModelVersion("cred-suffix-old", source.Name)
		Expect(k8sClient.Create(ctx, mvOld)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, mvOld) }()

		isvc := validInferenceService("cred-suffix", "ignored")
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, isvc) }()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(isvc), isvc)).To(Succeed())

		copyName := modelCredentialsSecretName(isvc.Name, mvOld.Name, true)
		copy := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      copyName,
				Namespace: testNamespace,
				Labels:    map[string]string{managedByLabelKey: managedByValue},
				Annotations: map[string]string{
					credentialsSourceAnnotationKey:  foreign.Name,
					credentialsVersionAnnotationKey: "1",
				},
			},
			Data: map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("stale")},
		}
		Expect(ctrl.SetControllerReference(isvc, copy, testScheme)).To(Succeed())
		Expect(k8sClient.Create(ctx, copy)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, copy) }()

		live := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      isvc.Name + "-prefill",
				Namespace: testNamespace,
				Labels:    map[string]string{managedByLabelKey: managedByValue},
			},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{testForeignLabelKey: testApplyPrefillRole}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{testForeignLabelKey: testApplyPrefillRole}},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: mainContainerName, Image: testEngineImage}},
						Volumes: []corev1.Volume{{
							Name: aiv1alpha1.ModelCredentialsVolumeName,
							VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
								SecretName: copyName,
							}},
						}},
					},
				},
			},
		}
		Expect(ctrl.SetControllerReference(isvc, live, testScheme)).To(Succeed())
		Expect(k8sClient.Create(ctx, live)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, live) }()

		// The service now resolves a different model; the old suffixed copy is
		// still mounted by the live workload and must sync from mvOld's source.
		mvNow := validS3ModelVersion("cred-suffix-now", source.Name)
		r := &InferenceServiceReconciler{Client: k8sClient, Scheme: testScheme}
		_, err := r.provisionModelCredentials(ctx, isvc, map[string]*aiv1alpha1.ModelVersion{
			testApplyDecodeRole: mvNow,
		})
		Expect(err).NotTo(HaveOccurred())

		got := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: copyName, Namespace: testNamespace}, got)).To(Succeed())
		Expect(got.Data).To(Equal(source.Data))
		Expect(got.Annotations[credentialsVersionAnnotationKey]).To(Equal(source.ResourceVersion))
	})
})
