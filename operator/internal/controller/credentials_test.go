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
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	credTestStale   = "stale"
	credTestLegit   = "legit"
	credTestForeign = "foreign"
)

func createCredSource(name, data string) *corev1.Secret {
	src := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: systemNamespace},
		Data:       map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte(data)},
	}
	Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, src))).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, src) })
	return src
}

func createCredISVC(name string) *aiv1alpha1.InferenceService {
	isvc := validInferenceService(name, testModelRef)
	Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, isvc) })
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(isvc), isvc)).To(Succeed())
	return isvc
}

func createOwnedCredCopy(isvc *aiv1alpha1.InferenceService, name, annotationSource string) {
	copy := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNamespace,
			Labels:    map[string]string{managedByLabelKey: managedByValue},
			Annotations: map[string]string{
				credentialsSourceAnnotationKey:  annotationSource,
				credentialsVersionAnnotationKey: "1",
			},
		},
		Data: map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte(credTestStale)},
	}
	Expect(ctrl.SetControllerReference(isvc, copy, testScheme)).To(Succeed())
	Expect(k8sClient.Create(ctx, copy)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, copy) })
}

func createCredWorkload(isvc *aiv1alpha1.InferenceService, secretName string) {
	live := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      isvc.Name + "-" + testApplyPrefillRole,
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
							SecretName: secretName,
						}},
					}},
				},
			},
		},
	}
	Expect(ctrl.SetControllerReference(isvc, live, testScheme)).To(Succeed())
	Expect(k8sClient.Create(ctx, live)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, live) })
}

var _ = Describe("provisionModelCredentials", func() {
	BeforeEach(func() { ensureSystemNamespace() })

	It("keeps syncing a retired credentials copy recorded in the ledger", func() {
		srcA := createCredSource("cred-ledger-src-a", "rotated-a")
		srcB := createCredSource("cred-ledger-src-b", "b")
		isvc := createCredISVC("cred-ledger")
		legacyName := isvc.Name + "-model-main-credentials"
		createOwnedCredCopy(isvc, legacyName, srcB.Name)

		mvB := validS3ModelVersion("cred-ledger-b", srcB.Name)
		mvC := validS3ModelVersion("cred-ledger-c", srcB.Name)
		r := &InferenceServiceReconciler{Client: k8sClient, Scheme: testScheme}
		ledger := []aiv1alpha1.ModelCredentialsCopyStatus{{Name: legacyName, Source: srcA.Name}}
		isvc.Status.CredentialsCopies = ledger
		Expect(r.syncLedgerCredentialCopies(ctx, isvc)).To(Succeed())

		got := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: legacyName, Namespace: testNamespace}, got)).To(Succeed())
		Expect(got.Data).To(Equal(srcA.Data))
		Expect(got.Annotations[credentialsVersionAnnotationKey]).To(Equal(srcA.ResourceVersion))

		_, gotLedger, err := r.provisionModelCredentials(ctx, isvc, map[string]*aiv1alpha1.ModelVersion{
			testApplyPrefillRole: mvB,
			testApplyDecodeRole:  mvC,
		}, ledger)
		Expect(err).NotTo(HaveOccurred())
		Expect(gotLedger).To(ContainElements(
			aiv1alpha1.ModelCredentialsCopyStatus{Name: legacyName, Source: srcA.Name},
			aiv1alpha1.ModelCredentialsCopyStatus{Name: modelCredentialsSecretName(isvc.Name, mvB.Name, true), Source: srcB.Name},
			aiv1alpha1.ModelCredentialsCopyStatus{Name: modelCredentialsSecretName(isvc.Name, mvC.Name, true), Source: srcB.Name},
		))
	})

	It("ignores copies the ledger does not authorize", func() {
		srcForeign := createCredSource("cred-unauth-src-foreign", credTestForeign)
		mvOther := validS3ModelVersion("cred-unauth-other", srcForeign.Name)
		Expect(k8sClient.Create(ctx, mvOther)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, mvOther) })

		isvc := createCredISVC("cred-unauth")
		copyName := modelCredentialsSecretName(isvc.Name, mvOther.Name, true)
		createOwnedCredCopy(isvc, copyName, srcForeign.Name)
		createCredWorkload(isvc, copyName)

		r := &InferenceServiceReconciler{Client: k8sClient, Scheme: testScheme}
		Expect(r.syncLedgerCredentialCopies(ctx, isvc)).To(Succeed())

		got := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: copyName, Namespace: testNamespace}, got)).To(Succeed())
		Expect(got.Data).To(Equal(map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte(credTestStale)}))
	})

	It("takes a retired copy's source from the ledger, not the copy annotation", func() {
		srcLegit := createCredSource("cred-tamper-legit", credTestLegit)
		srcForeign := createCredSource("cred-tamper-foreign", credTestForeign)
		isvc := createCredISVC("cred-tamper")
		mvOld := validS3ModelVersion("cred-tamper-old", srcLegit.Name)
		copyName := modelCredentialsSecretName(isvc.Name, mvOld.Name, true)
		createOwnedCredCopy(isvc, copyName, srcForeign.Name)

		r := &InferenceServiceReconciler{Client: k8sClient, Scheme: testScheme}
		isvc.Status.CredentialsCopies = []aiv1alpha1.ModelCredentialsCopyStatus{{Name: copyName, Source: srcLegit.Name}}
		Expect(r.syncLedgerCredentialCopies(ctx, isvc)).To(Succeed())

		got := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: copyName, Namespace: testNamespace}, got)).To(Succeed())
		Expect(got.Data).To(Equal(srcLegit.Data))
		Expect(got.Annotations[credentialsVersionAnnotationKey]).To(Equal(srcLegit.ResourceVersion))
	})

	It("collects errors from independent desired copies and still syncs the others", func() {
		srcB := createCredSource("cred-aggr-src-b", "b")
		isvc := createCredISVC("cred-aggr")
		mvA := validS3ModelVersion("cred-aggr-a", "cred-aggr-missing-src")
		mvB := validS3ModelVersion("cred-aggr-b", srcB.Name)
		r := &InferenceServiceReconciler{Client: k8sClient, Scheme: testScheme}

		echoes, _, err := r.provisionModelCredentials(ctx, isvc, map[string]*aiv1alpha1.ModelVersion{
			testApplyPrefillRole: mvA,
			testApplyDecodeRole:  mvB,
		}, nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("cred-aggr-missing-src"))

		got := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: modelCredentialsSecretName(isvc.Name, mvB.Name, true), Namespace: testNamespace}, got)).To(Succeed())
		Expect(got.Data).To(Equal(srcB.Data))
		Expect(echoes).To(HaveKey(mvB.Name))
	})

	It("reports a retired copy failure without blocking desired copies", func() {
		srcGood := createCredSource("cred-retired-src-good", "good")
		badSource := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cred-retired-src-bad", Namespace: systemNamespace},
			Data:       map[string][]byte{testForeignDataKey: []byte("x")},
		}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, badSource))).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, badSource) })

		isvc := createCredISVC("cred-retired")
		legacyName := isvc.Name + "-model-main-credentials"
		createOwnedCredCopy(isvc, legacyName, badSource.Name)
		mvB := validS3ModelVersion("cred-retired-b", srcGood.Name)
		mvC := validS3ModelVersion("cred-retired-c", srcGood.Name)
		recorder := events.NewFakeRecorder(10)
		r := &InferenceServiceReconciler{Client: k8sClient, Scheme: testScheme, Recorder: recorder}
		ledger := []aiv1alpha1.ModelCredentialsCopyStatus{{Name: legacyName, Source: badSource.Name}}

		_, gotLedger, err := r.provisionModelCredentials(ctx, isvc, map[string]*aiv1alpha1.ModelVersion{
			testApplyPrefillRole: mvB,
			testApplyDecodeRole:  mvC,
		}, ledger)
		Expect(err).NotTo(HaveOccurred())
		Expect(gotLedger).To(ContainElement(aiv1alpha1.ModelCredentialsCopyStatus{Name: legacyName, Source: badSource.Name}))

		desired := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: modelCredentialsSecretName(isvc.Name, mvB.Name, true), Namespace: testNamespace}, desired)).To(Succeed())
		Expect(desired.Data).To(Equal(srcGood.Data))

		isvc.Status.CredentialsCopies = gotLedger
		Expect(r.syncLedgerCredentialCopies(ctx, isvc)).To(MatchError(ContainSubstring("must contain data key")))
		Eventually(recorder.Events, "5s").Should(Receive(ContainSubstring("SecretCopyFailed")))
		got := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: legacyName, Namespace: testNamespace}, got)).To(Succeed())
		Expect(got.Data).To(Equal(map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte(credTestStale)}))
	})

	It("keeps the previous ledger binding when provisioning a desired copy fails", func() {
		srcA := createCredSource("cred-bind-src-a", "a")
		isvc := createCredISVC("cred-bind")
		legacyName := isvc.Name + "-model-main-credentials"
		createOwnedCredCopy(isvc, legacyName, srcA.Name)

		mvB := validS3ModelVersion("cred-bind-b", "cred-bind-missing-src")
		r := &InferenceServiceReconciler{Client: k8sClient, Scheme: testScheme}
		ledger := []aiv1alpha1.ModelCredentialsCopyStatus{{Name: legacyName, Source: srcA.Name}}
		_, gotLedger, err := r.provisionModelCredentials(ctx, isvc, map[string]*aiv1alpha1.ModelVersion{
			testApplyDecodeRole: mvB,
		}, ledger)
		Expect(err).To(HaveOccurred())
		Expect(gotLedger).To(Equal(ledger))

		// A rotation of the preserved source still reaches the existing copy
		// while the failed desired provisioning is retried.
		Eventually(func() error {
			got := &corev1.Secret{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(srcA), got); err != nil {
				return err
			}
			got.Data = map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("rotated-a")}
			return k8sClient.Update(ctx, got)
		}, "5s", "100ms").Should(Succeed())
		_, gotLedger, err = r.provisionModelCredentials(ctx, isvc, map[string]*aiv1alpha1.ModelVersion{
			testApplyDecodeRole: mvB,
		}, gotLedger)
		Expect(err).To(HaveOccurred())
		Expect(gotLedger).To(Equal(ledger))

		isvc.Status.CredentialsCopies = gotLedger
		Expect(r.syncLedgerCredentialCopies(ctx, isvc)).To(Succeed())
		got := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: legacyName, Namespace: testNamespace}, got)).To(Succeed())
		Expect(got.Data).To(Equal(map[string][]byte{aiv1alpha1.ModelCredentialsKey: []byte("rotated-a")}))
	})

	It("syncs ledger copies during an unresolved reconcile and requeues on failure", func() {
		src := createCredSource("cred-early-src", "fresh")
		isvc := validInferenceService("cred-early", testModelRef)
		isvc.Spec.ProfileRef = "cred-early-missing-profile"
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, isvc) })
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(isvc), isvc)).To(Succeed())
		legacyName := isvc.Name + "-model-main-credentials"
		createOwnedCredCopy(isvc, legacyName, src.Name)

		Eventually(func() error {
			got := &aiv1alpha1.InferenceService{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(isvc), got); err != nil {
				return err
			}
			got.Status.CredentialsCopies = []aiv1alpha1.ModelCredentialsCopyStatus{{Name: legacyName, Source: src.Name}}
			return k8sClient.Status().Update(ctx, got)
		}, "5s", "100ms").Should(Succeed())

		_, err := reconcileISVC(ctx, isvc.Name)
		Expect(err).NotTo(HaveOccurred())
		got := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: legacyName, Namespace: testNamespace}, got)).To(Succeed())
		Expect(got.Data).To(Equal(src.Data))

		badSource := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cred-early-bad-src", Namespace: systemNamespace},
			Data:       map[string][]byte{testForeignDataKey: []byte("x")},
		}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, badSource))).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, badSource) })
		Eventually(func() error {
			got := &aiv1alpha1.InferenceService{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(isvc), got); err != nil {
				return err
			}
			got.Status.CredentialsCopies = []aiv1alpha1.ModelCredentialsCopyStatus{{Name: legacyName, Source: badSource.Name}}
			return k8sClient.Status().Update(ctx, got)
		}, "5s", "100ms").Should(Succeed())
		res, err := reconcileISVC(ctx, isvc.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(credentialsCopyRetryInterval))
	})

	It("enqueues a service whose credentials-copy ledger references a rotated source", func() {
		isvc := createCredISVC("cred-watch")
		sourceName := "cred-watch-retired-src"
		Eventually(func() error {
			got := &aiv1alpha1.InferenceService{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(isvc), got); err != nil {
				return err
			}
			got.Status.CredentialsCopies = []aiv1alpha1.ModelCredentialsCopyStatus{{
				Name:   isvc.Name + "-model-main-credentials",
				Source: sourceName,
			}}
			return k8sClient.Status().Update(ctx, got)
		}, "5s", "100ms").Should(Succeed())

		r := &InferenceServiceReconciler{Client: testMgr.GetClient(), Scheme: testScheme}
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: sourceName, Namespace: systemNamespace}}
		Eventually(func(g Gomega) {
			names := map[string]bool{}
			for _, req := range r.enqueueForSourceCredentialsSecret(ctx, secret) {
				names[req.Name] = true
			}
			g.Expect(names).To(HaveKey(isvc.Name))
		}, "5s", "100ms").Should(Succeed())
	})
})
