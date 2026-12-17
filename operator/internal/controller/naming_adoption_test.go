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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	appsv1 "k8s.io/api/apps/v1"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

// longVMAdoptionEnvironment is a VMEnvironment whose name is long enough that
// every derived pair in these specs is shortened by derivedName, so the bounded
// name and the legacy unbounded name differ.
func longVMAdoptionEnvironment() *aiv1alpha1.VMEnvironment {
	env := vmTestEnvironment()
	env.Name = "vm-" + strings.Repeat("a", 52)
	env.Spec.SSH = &aiv1alpha1.VMSSHSpec{PasswordAuth: &aiv1alpha1.VMSSHPasswordAuth{}}
	env.Spec.DataDisks = []aiv1alpha1.VMDataDisk{
		vmTestDataDisk(vmTestDataDiskName, vmTestQuantity(vmTestDataDiskSize)),
	}
	return env
}

var _ = Describe("lookupDerivedName", func() {
	const suffix = "-ssh-client-key"
	const name = "lookup-" + "lllllllllllllllllllllllllllllllllllllllllllllll"
	bounded := derivedName(name, suffix)
	legacy := name + suffix
	secretObj := func() client.Object { return &corev1.Secret{} }
	claimObj := func() client.Object { return &corev1.PersistentVolumeClaim{} }

	newReader := func(objs ...client.Object) client.Reader {
		return fake.NewClientBuilder().WithScheme(testScheme).WithObjects(objs...).Build()
	}

	It("returns the bounded name when neither name has an object", func() {
		Expect(bounded).NotTo(Equal(legacy))
		got, err := lookupDerivedName(context.Background(), newReader(), testNamespace, name, suffix, secretObj)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(bounded))
	})

	It("adopts the legacy object when the bounded name is absent", func() {
		legacySecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: legacy, Namespace: testNamespace}}
		got, err := lookupDerivedName(context.Background(), newReader(legacySecret), testNamespace, name, suffix, secretObj)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(legacy))
	})

	It("prefers the bounded object when both names exist", func() {
		boundedSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: bounded, Namespace: testNamespace}}
		legacySecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: legacy, Namespace: testNamespace}}
		got, err := lookupDerivedName(context.Background(), newReader(boundedSecret, legacySecret), testNamespace, name, suffix, secretObj)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(bounded))
	})

	It("checks every kind under the bounded name before adopting a legacy one", func() {
		boundedClaim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: bounded, Namespace: testNamespace}}
		legacySecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: legacy, Namespace: testNamespace}}
		got, err := lookupDerivedName(context.Background(), newReader(boundedClaim, legacySecret), testNamespace, name, suffix,
			secretObj, claimObj)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(bounded))
	})

	It("skips the read when the pair is already a legal name", func() {
		reader := fake.NewClientBuilder().WithScheme(testScheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("unexpected read")
			},
		}).Build()
		got, err := lookupDerivedName(context.Background(), reader, testNamespace, "dev-1", suffix, secretObj)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("dev-1" + suffix))
	})
})

var _ = Describe("VMEnvironment derived-name adoption", func() {
	It("adopts the legacy system disk, data disk claim and minted Secrets", func() {
		env := longVMAdoptionEnvironment()
		legacyRoot := env.Name + vmRootDiskSuffix
		legacyCloudInit := env.Name + vmCloudInitSuffix
		legacyClientKey := env.Name + vmSSHClientKeySuffix
		legacyPassword := env.Name + vmSSHPasswordSuffix
		legacyDataDisk := env.Name + vmDataDiskInfix + vmTestDataDiskName

		for _, pair := range []struct{ name, suffix string }{
			{legacyRoot, vmRootDiskSuffix},
			{legacyCloudInit, vmCloudInitSuffix},
			{legacyClientKey, vmSSHClientKeySuffix},
			{legacyPassword, vmSSHPasswordSuffix},
			{legacyDataDisk, vmDataDiskInfix + vmTestDataDiskName},
		} {
			Expect(derivedName(env.Name, pair.suffix)).NotTo(Equal(pair.name))
		}

		disk := newSystemDiskDataVolume(env, "golden-ubuntu", testVMDiskStorageClass)
		disk.SetName(legacyRoot)
		ownedBy(disk, env)
		rootClaim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: legacyRoot, Namespace: env.Namespace, Labels: vmLabels(env.Name),
		}}
		cdiOwnsClaim(rootClaim, disk)
		cloudInit := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: legacyCloudInit, Namespace: env.Namespace, Labels: vmLabels(env.Name)},
			Data:       map[string][]byte{vmCloudInitUserDataKey: []byte("#cloud-config\n")},
		}
		ownedBy(cloudInit, env)
		clientKey := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: legacyClientKey, Namespace: env.Namespace, Labels: vmLabels(env.Name)},
			Data: map[string][]byte{
				sshClientKeyKey:    []byte(testVMSSHKey),
				sshClientPubKeyKey: []byte(testVMSSHKey),
			},
		}
		ownedBy(clientKey, env)
		password := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: legacyPassword, Namespace: env.Namespace, Labels: vmLabels(env.Name)},
			Data:       map[string][]byte{vmSSHPasswordKey: []byte("legacy-password")},
		}
		ownedBy(password, env)
		dataClaim := vmTestBoundClaim(legacyDataDisk, env.Namespace, vmTestDataDiskSize, vmTestDataDiskSize)
		dataClaim.Labels = vmLabels(env.Name)
		ownedBy(dataClaim, env)

		r, c, _ := newLifecycleReconciler(env, disk, rootClaim, cloudInit, clientKey, password, dataClaim)
		Expect(r.resolveDerivedNames(ctx, env)).To(Succeed())

		Expect(vmRootDiskName(env)).To(Equal(legacyRoot))
		Expect(newSystemDiskDataVolume(env, "golden-ubuntu", testVMDiskStorageClass).GetName()).To(Equal(legacyRoot))
		Expect(vmCloudInitSecretName(env)).To(Equal(legacyCloudInit))
		Expect(newCloudInitSecretWithRoCE(env, nil, "", nil, nil, nil, nil, nil).Name).To(Equal(legacyCloudInit))
		Expect(vmSSHClientKeySecretName(env)).To(Equal(legacyClientKey))
		Expect(vmSSHPasswordSecretName(env)).To(Equal(legacyPassword))
		Expect(vmDataDiskPVCName(env, vmTestDataDiskName)).To(Equal(legacyDataDisk))
		Expect(vmGeneratedSecretNames(env)).To(HaveKey(legacyCloudInit))
		Expect(vmGeneratedSecretNames(env)).To(HaveKey(legacyClientKey))
		Expect(vmGeneratedSecretNames(env)).To(HaveKey(legacyPassword))

		desired := env.DeepCopy()
		keys, blocker, err := r.reconcileSSHKeyMaterial(ctx, env, desired)
		Expect(err).NotTo(HaveOccurred())
		Expect(blocker).To(BeNil())
		Expect(keys).To(Equal([]string{testVMSSHKey}))
		Expect(desired.Status.SSHClientKeySecret).NotTo(BeNil())
		Expect(desired.Status.SSHClientKeySecret.Name).To(Equal(legacyClientKey))

		passwordDesired := env.DeepCopy()
		hash, blocker, err := r.reconcileSSHPassword(ctx, env, passwordDesired)
		Expect(err).NotTo(HaveOccurred())
		Expect(blocker).To(BeNil())
		Expect(hash).NotTo(BeEmpty())
		Expect(passwordDesired.Status.SSHPasswordSecret).NotTo(BeNil())
		Expect(passwordDesired.Status.SSHPasswordSecret.Name).To(Equal(legacyPassword))

		attachments, err := r.vmDataDiskAttachments(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(attachments).To(HaveLen(1))
		Expect(attachments[0].PVCName).To(Equal(legacyDataDisk))
		Expect(attachments[0].Exists).To(BeTrue())

		Expect(r.collectVMDataDiskOrphans(ctx, env)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(dataClaim), &corev1.PersistentVolumeClaim{})).To(Succeed(),
			"the adopted legacy claim is in the spec's desired set and is not swept as an orphan")

		for _, bounded := range []struct {
			name string
			into client.Object
		}{
			{derivedName(env.Name, vmCloudInitSuffix), &corev1.Secret{}},
			{derivedName(env.Name, vmSSHClientKeySuffix), &corev1.Secret{}},
			{derivedName(env.Name, vmSSHPasswordSuffix), &corev1.Secret{}},
			{derivedName(env.Name, vmDataDiskInfix+vmTestDataDiskName), &corev1.PersistentVolumeClaim{}},
		} {
			err := c.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: bounded.name}, bounded.into)
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), bounded.name)
		}
	})

	It("uses the bounded name when no legacy object exists", func() {
		env := longVMAdoptionEnvironment()
		r, _, _ := newLifecycleReconciler(env)
		Expect(r.resolveDerivedNames(ctx, env)).To(Succeed())

		Expect(vmRootDiskName(env)).To(Equal(derivedName(env.Name, vmRootDiskSuffix)))
		Expect(vmCloudInitSecretName(env)).To(Equal(derivedName(env.Name, vmCloudInitSuffix)))
		Expect(vmSSHClientKeySecretName(env)).To(Equal(derivedName(env.Name, vmSSHClientKeySuffix)))
		Expect(vmSSHPasswordSecretName(env)).To(Equal(derivedName(env.Name, vmSSHPasswordSuffix)))
		Expect(vmDataDiskPVCName(env, vmTestDataDiskName)).To(Equal(derivedName(env.Name, vmDataDiskInfix+vmTestDataDiskName)))
	})

	It("removes the adopted legacy system disk and claim on deletion", func() {
		env := deletingEnvironment("vm-" + strings.Repeat("b", 52))
		legacyRoot := env.Name + vmRootDiskSuffix
		Expect(derivedName(env.Name, vmRootDiskSuffix)).NotTo(Equal(legacyRoot))

		disk := newSystemDiskDataVolume(env, goldenDataVolumeName(vmLoopImageName), testVMDiskStorageClass)
		disk.SetName(legacyRoot)
		disk.SetUID(types.UID("dv-" + env.Name))
		ownedBy(disk, env)
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: legacyRoot, Namespace: env.Namespace, Labels: vmLabels(env.Name),
		}}
		cdiOwnsClaim(claim, disk)

		r, c, _ := newLifecycleReconciler(env, disk, claim)
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(vmStopPollInterval))
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(disk), disk))).To(BeTrue())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(claim), claim))).To(BeTrue())
	})
})

var _ = Describe("DevEnvironment derived-name adoption", func() {
	It("adopts the legacy managed Secrets and removes them with the environment", func() {
		name := "de-" + strings.Repeat("a", 52)
		for _, suffix := range []string{
			sshHostKeySecretSuffix, sshClientKeySecretSuffix, sshLegacySecretSuffix, jupyterTokenSecretSuffix,
		} {
			Expect(derivedName(name, suffix)).NotTo(Equal(name + suffix))
		}

		env := validDevEnvironment(name)
		env.Spec.Type = aiv1alpha1.DevEnvironmentTypeVSCode
		env.Spec.SSH = &aiv1alpha1.SSHSpec{Enabled: false}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		defer deleteEnv(name)

		stored := &aiv1alpha1.DevEnvironment{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, envKey(name), stored)).To(Succeed())
			g.Expect(stored.UID).NotTo(BeEmpty())
		}, "15s", "200ms").Should(Succeed())

		hostPriv, hostPub, err := generateSSHKeyPair()
		Expect(err).NotTo(HaveOccurred())
		hostKey := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name + sshHostKeySecretSuffix, Namespace: testNamespace},
			Data: map[string][]byte{
				sshHostKeyKey:    hostPriv,
				sshHostPubKeyKey: hostPub,
			},
		}
		Expect(ctrl.SetControllerReference(stored, hostKey, testScheme)).To(Succeed())
		Expect(k8sClient.Create(ctx, hostKey)).To(Succeed())

		clientPriv, clientPub, err := generateSSHKeyPair()
		Expect(err).NotTo(HaveOccurred())
		clientKey := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name + sshClientKeySecretSuffix, Namespace: testNamespace},
			Data: map[string][]byte{
				sshClientKeyKey:    clientPriv,
				sshClientPubKeyKey: clientPub,
			},
		}
		Expect(ctrl.SetControllerReference(stored, clientKey, testScheme)).To(Succeed())
		Expect(k8sClient.Create(ctx, clientKey)).To(Succeed())

		tokenSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name + jupyterTokenSecretSuffix, Namespace: testNamespace},
			Data:       map[string][]byte{jupyterTokenKey: []byte("legacy-token-value")},
		}
		Expect(ctrl.SetControllerReference(stored, tokenSecret, testScheme)).To(Succeed())
		Expect(k8sClient.Create(ctx, tokenSecret)).To(Succeed())

		updateEnvSpec(name, func(e *aiv1alpha1.DevEnvironment) {
			e.Spec.Type = aiv1alpha1.DevEnvironmentTypeJupyter
			e.Spec.SSH = &aiv1alpha1.SSHSpec{Enabled: true}
		})

		Eventually(func(g Gomega) {
			observed := &aiv1alpha1.DevEnvironment{}
			g.Expect(k8sClient.Get(ctx, envKey(name), observed)).To(Succeed())
			g.Expect(observed.Status.SSHClientKeySecret).NotTo(BeNil())
			g.Expect(observed.Status.SSHClientKeySecret.Name).To(Equal(name + sshClientKeySecretSuffix))
			g.Expect(observed.Status.JupyterTokenSecret).NotTo(BeNil())
			g.Expect(observed.Status.JupyterTokenSecret.Name).To(Equal(name + jupyterTokenSecretSuffix))
		}, "15s", "200ms").Should(Succeed())

		persisted := &aiv1alpha1.DevEnvironment{}
		Expect(k8sClient.Get(ctx, envKey(name), persisted)).To(Succeed())
		for _, annotation := range []string{
			devEnvResolvedSSHHostKeyAnnotation, devEnvResolvedSSHClientKeyAnnotation,
			devEnvResolvedSSHLegacyKeysAnnotation, devEnvResolvedJupyterTokenAnnotation,
		} {
			Expect(persisted.Annotations).NotTo(HaveKey(annotation), "the resolution is per-pass and never persisted")
		}

		liveHost := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(hostKey), liveHost)).To(Succeed())
		Expect(liveHost.Data[sshHostKeyKey]).To(Equal(hostPriv), "the adopted host identity is kept")
		liveClient := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clientKey), liveClient)).To(Succeed())
		Expect(liveClient.Data[sshClientKeyKey]).To(Equal(clientPriv), "the adopted client key is kept")
		liveToken := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tokenSecret), liveToken)).To(Succeed())
		Expect(liveToken.Data[jupyterTokenKey]).To(Equal([]byte("legacy-token-value")), "the adopted token is kept")

		for _, suffix := range []string{
			sshHostKeySecretSuffix, sshClientKeySecretSuffix, sshLegacySecretSuffix, jupyterTokenSecretSuffix,
		} {
			bounded := derivedName(name, suffix)
			err := k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: bounded}, &corev1.Secret{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), bounded)
		}

		Expect(k8sClient.Delete(ctx, stored)).To(Succeed())
		Eventually(func(g Gomega) {
			for _, secret := range []*corev1.Secret{hostKey, clientKey, tokenSecret} {
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), secret.Name)
			}
		}, "15s", "200ms").Should(Succeed())
	})
})

// failingSecretReader fails Secret reads so a derived-name lookup error can be
// injected while other reads still succeed.
type failingSecretReader struct {
	client.Reader
}

func (r failingSecretReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Secret); ok {
		return errors.New("secret lookup unavailable")
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

var _ = Describe("derived-name resolution errors during deletion", func() {
	It("withdraws a DevEnvironment's workload and routes before failing on Secret lookup", func() {
		name := "de-" + strings.Repeat("c", 52)
		now := metav1.Now()
		env := validDevEnvironment(name)
		env.UID = types.UID("de-adoption-uid")
		env.DeletionTimestamp = &now
		env.Finalizers = []string{devEnvFinalizer}
		sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace}}
		Expect(ctrl.SetControllerReference(env, sts, testScheme)).To(Succeed())
		route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
			Name: "de-adoption-route", Namespace: env.Namespace,
			Labels: map[string]string{devEnvironmentLabelKey: name},
		}}
		Expect(ctrl.SetControllerReference(env, route, testScheme)).To(Succeed())

		c := fake.NewClientBuilder().WithScheme(testScheme).
			WithStatusSubresource(&aiv1alpha1.DevEnvironment{}).
			WithObjects(env, sts, route).Build()
		r := &DevEnvironmentReconciler{
			Client:    c,
			APIReader: failingSecretReader{Reader: c},
			Scheme:    testScheme,
		}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).To(MatchError(ContainSubstring("secret lookup unavailable")))

		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(sts), &appsv1.StatefulSet{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(route), &gatewayv1.HTTPRoute{}))).To(BeTrue())
		stored := &aiv1alpha1.DevEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Status.Phase).NotTo(BeNil())
		Expect(stored.Status.Phase.Name).To(Equal(aiv1alpha1.PhaseTerminating))
		Expect(stored.Finalizers).To(ContainElement(devEnvFinalizer))
	})

	It("retains the DevEnvironment NetworkPolicy until its pods are gone", func() {
		name := "de-cleanup-isolation"
		now := metav1.Now()
		env := validDevEnvironment(name)
		env.UID = types.UID("de-cleanup-uid")
		env.DeletionTimestamp = &now
		env.Finalizers = []string{devEnvFinalizer}
		sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: env.Namespace, UID: types.UID("de-cleanup-sts-uid"),
		}}
		Expect(ctrl.SetControllerReference(env, sts, testScheme)).To(Succeed())
		np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace}}
		Expect(ctrl.SetControllerReference(env, np, testScheme)).To(Succeed())
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: name + "-0", Namespace: env.Namespace,
			Labels: map[string]string{devEnvironmentLabelKey: name},
		}}
		Expect(ctrl.SetControllerReference(sts, pod, testScheme)).To(Succeed())
		foreignPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: name + "-foreign", Namespace: env.Namespace,
			Labels: map[string]string{devEnvironmentLabelKey: name},
		}}

		c := fake.NewClientBuilder().WithScheme(testScheme).
			WithStatusSubresource(&aiv1alpha1.DevEnvironment{}).
			WithObjects(env, sts, np, pod, foreignPod).Build()
		r := &DevEnvironmentReconciler{Client: c, APIReader: c, Scheme: testScheme}

		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(devEnvCleanupPollInterval))
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(sts), &appsv1.StatefulSet{}))).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(np), &networkingv1.NetworkPolicy{})).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})).To(Succeed())
		stored := &aiv1alpha1.DevEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Finalizers).To(ContainElement(devEnvFinalizer))
		Expect(stored.Annotations[devEnvStatefulSetUIDsAnnotation]).To(Equal(string(sts.UID)))

		// The StatefulSet is gone now; its pods are still recognized through the
		// UID cleanup recorded.
		result, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(devEnvCleanupPollInterval))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(np), &networkingv1.NetworkPolicy{})).To(Succeed())

		Expect(c.Delete(ctx, pod)).To(Succeed())
		result, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(np), &networkingv1.NetworkPolicy{}))).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(foreignPod), &corev1.Pod{})).To(Succeed(),
			"a foreign pod carrying the environment label does not hold the deletion")
	})

	It("recognizes pods of a managed StatefulSet after it disappears before cleanup", func() {
		name := "de-cleanup-recorded-uid"
		env := validDevEnvironment(name)
		env.UID = types.UID("de-cleanup-recorded-uid-env")
		env.Finalizers = []string{devEnvFinalizer}
		sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: env.Namespace, UID: types.UID("de-cleanup-recorded-sts-uid"),
		}}
		Expect(ctrl.SetControllerReference(env, sts, testScheme)).To(Succeed())
		np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace}}
		Expect(ctrl.SetControllerReference(env, np, testScheme)).To(Succeed())

		c := fake.NewClientBuilder().WithScheme(testScheme).
			WithStatusSubresource(&aiv1alpha1.DevEnvironment{}).
			WithObjects(env, sts).Build()
		r := &DevEnvironmentReconciler{Client: c, APIReader: c, Scheme: testScheme}

		// Normal reconciliation records the managed StatefulSet's UID while it
		// still exists.
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		stored := &aiv1alpha1.DevEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Annotations[devEnvStatefulSetUIDsAnnotation]).To(Equal(string(sts.UID)))

		// The StatefulSet disappears before cleanup runs; its pod is still
		// recognized through the recorded UID.
		Expect(c.Delete(ctx, sts)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(np), &networkingv1.NetworkPolicy{})).To(Succeed())
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: name + "-0", Namespace: env.Namespace,
			Labels: map[string]string{devEnvironmentLabelKey: name},
		}}
		Expect(ctrl.SetControllerReference(sts, pod, testScheme)).To(Succeed())
		Expect(c.Create(ctx, pod)).To(Succeed())
		Expect(c.Delete(ctx, env)).To(Succeed())

		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(devEnvCleanupPollInterval))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(np), &networkingv1.NetworkPolicy{})).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Finalizers).To(ContainElement(devEnvFinalizer))
	})

	It("keeps the earlier StatefulSet UID when the managed StatefulSet is recreated", func() {
		name := "de-cleanup-recreated-sts"
		env := validDevEnvironment(name)
		env.UID = types.UID("de-cleanup-recreated-env")
		env.Finalizers = []string{devEnvFinalizer}
		first := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: env.Namespace, UID: types.UID("de-cleanup-first-sts-uid"),
		}}
		Expect(ctrl.SetControllerReference(env, first, testScheme)).To(Succeed())
		np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace}}
		Expect(ctrl.SetControllerReference(env, np, testScheme)).To(Succeed())

		c := fake.NewClientBuilder().WithScheme(testScheme).
			WithStatusSubresource(&aiv1alpha1.DevEnvironment{}).
			WithObjects(env, first).Build()
		r := &DevEnvironmentReconciler{Client: c, APIReader: c, Scheme: testScheme}

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Delete(ctx, first)).To(Succeed())
		second := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: env.Namespace, UID: types.UID("de-cleanup-second-sts-uid"),
		}}
		Expect(ctrl.SetControllerReference(env, second, testScheme)).To(Succeed())
		Expect(c.Create(ctx, second)).To(Succeed())
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())

		stored := &aiv1alpha1.DevEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Annotations[devEnvStatefulSetUIDsAnnotation]).To(ContainSubstring(string(first.UID)))
		Expect(stored.Annotations[devEnvStatefulSetUIDsAnnotation]).To(ContainSubstring(string(second.UID)))

		// A pod of the earlier StatefulSet still holds cleanup after the
		// recreated one is gone.
		Expect(c.Delete(ctx, second)).To(Succeed())
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: name + "-0", Namespace: env.Namespace,
			Labels: map[string]string{devEnvironmentLabelKey: name},
		}}
		Expect(ctrl.SetControllerReference(first, pod, testScheme)).To(Succeed())
		Expect(c.Create(ctx, pod)).To(Succeed())
		Expect(c.Delete(ctx, env)).To(Succeed())

		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(devEnvCleanupPollInterval))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(np), &networkingv1.NetworkPolicy{})).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Finalizers).To(ContainElement(devEnvFinalizer))
	})

	It("retains isolation when the StatefulSet is deleted before its UID is recorded", func() {
		name := "de-cleanup-interrupted"
		env := validDevEnvironment(name)
		env.UID = types.UID("de-cleanup-interrupted-env")
		env.Finalizers = []string{devEnvFinalizer}
		sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: env.Namespace, UID: types.UID("de-cleanup-interrupted-sts-uid"),
			Finalizers: []string{devEnvStatefulSetUIDFinalizer},
		}}
		Expect(ctrl.SetControllerReference(env, sts, testScheme)).To(Succeed())
		np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace}}
		Expect(ctrl.SetControllerReference(env, np, testScheme)).To(Succeed())
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: name + "-0", Namespace: env.Namespace,
			Labels: map[string]string{devEnvironmentLabelKey: name},
		}}
		Expect(ctrl.SetControllerReference(sts, pod, testScheme)).To(Succeed())

		c := fake.NewClientBuilder().WithScheme(testScheme).
			WithStatusSubresource(&aiv1alpha1.DevEnvironment{}).
			WithObjects(env, sts, np, pod).Build()
		r := &DevEnvironmentReconciler{Client: c, APIReader: c, Scheme: testScheme}

		// The UID-record finalizer holds the StatefulSet after an external delete
		// that lands between its creation and the environment annotation.
		Expect(c.Delete(ctx, sts)).To(Succeed())
		held := &appsv1.StatefulSet{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(sts), held)).To(Succeed())
		Expect(held.DeletionTimestamp).NotTo(BeNil())
		Expect(c.Delete(ctx, env)).To(Succeed())

		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(devEnvCleanupPollInterval))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(np), &networkingv1.NetworkPolicy{})).To(Succeed())
		stored := &aiv1alpha1.DevEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Finalizers).To(ContainElement(devEnvFinalizer))
		Expect(stored.Annotations[devEnvStatefulSetUIDsAnnotation]).To(ContainSubstring(string(sts.UID)))

		Expect(c.Delete(ctx, pod)).To(Succeed())
		result, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(np), &networkingv1.NetworkPolicy{}))).To(BeTrue())
	})

	It("holds a newly created StatefulSet until its UID is recorded", func() {
		name := "de-cleanup-create-interrupted"
		env := validDevEnvironment(name)
		env.UID = types.UID("de-cleanup-create-interrupted-env")
		env.Finalizers = []string{devEnvFinalizer}
		interrupted := false
		c := fake.NewClientBuilder().WithScheme(testScheme).
			WithStatusSubresource(&aiv1alpha1.DevEnvironment{}).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if sts, ok := obj.(*appsv1.StatefulSet); ok && sts.UID == "" {
						sts.UID = types.UID("de-cleanup-create-interrupted-sts-uid")
					}
					return cl.Create(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object,
					patch client.Patch, opts ...client.PatchOption,
				) error {
					data, err := patch.Data(obj)
					if err == nil && strings.Contains(string(data), devEnvStatefulSetUIDsAnnotation) && !interrupted {
						interrupted = true
						return errors.New("uid record interrupted")
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).
			WithObjects(env).Build()
		r := &DevEnvironmentReconciler{Client: c, APIReader: c, Scheme: testScheme}

		// The UID record is interrupted right after the StatefulSet is created.
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).To(HaveOccurred())
		sts := &appsv1.StatefulSet{}
		Expect(c.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: name}, sts)).To(Succeed())
		Expect(sts.Finalizers).To(ContainElement(devEnvStatefulSetUIDFinalizer))

		// An external delete before the next pass is held by the finalizer, and
		// cleanup still recognizes the pod through the recorded UID.
		Expect(c.Delete(ctx, sts)).To(Succeed())
		held := &appsv1.StatefulSet{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(sts), held)).To(Succeed())
		Expect(held.DeletionTimestamp).NotTo(BeNil())
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: name + "-0", Namespace: env.Namespace,
			Labels: map[string]string{devEnvironmentLabelKey: name},
		}}
		Expect(ctrl.SetControllerReference(sts, pod, testScheme)).To(Succeed())
		Expect(c.Create(ctx, pod)).To(Succeed())
		Expect(c.Delete(ctx, env)).To(Succeed())

		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(devEnvCleanupPollInterval))
		Expect(c.Get(ctx, client.ObjectKey{Namespace: env.Namespace, Name: name}, &networkingv1.NetworkPolicy{})).To(Succeed())
		stored := &aiv1alpha1.DevEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Finalizers).To(ContainElement(devEnvFinalizer))
		Expect(stored.Annotations[devEnvStatefulSetUIDsAnnotation]).To(ContainSubstring(string(sts.UID)))
	})

	It("does not wait for pods of a same-name StatefulSet the environment does not control", func() {
		name := "de-cleanup-foreign-sts"
		now := metav1.Now()
		env := validDevEnvironment(name)
		env.UID = types.UID("de-cleanup-foreign-sts-uid")
		env.DeletionTimestamp = &now
		env.Finalizers = []string{devEnvFinalizer}
		foreignSTS := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: env.Namespace, UID: types.UID("foreign-sts-uid"),
		}}
		np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace}}
		Expect(ctrl.SetControllerReference(env, np, testScheme)).To(Succeed())
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: name + "-0", Namespace: env.Namespace,
			Labels: map[string]string{devEnvironmentLabelKey: name},
		}}
		Expect(ctrl.SetControllerReference(foreignSTS, pod, testScheme)).To(Succeed())

		c := fake.NewClientBuilder().WithScheme(testScheme).
			WithStatusSubresource(&aiv1alpha1.DevEnvironment{}).
			WithObjects(env, foreignSTS, np, pod).Build()
		r := &DevEnvironmentReconciler{Client: c, APIReader: c, Scheme: testScheme}

		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())
		stored := &aiv1alpha1.DevEnvironment{}
		err = c.Get(ctx, client.ObjectKeyFromObject(env), stored)
		if err != nil {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		} else {
			Expect(stored.Finalizers).NotTo(ContainElement(devEnvFinalizer))
		}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(foreignSTS), &appsv1.StatefulSet{})).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})).To(Succeed())
	})

	It("does not wait for an orphan pod left by a same-name StatefulSet that is gone", func() {
		name := "de-cleanup-orphan-sts"
		now := metav1.Now()
		env := validDevEnvironment(name)
		env.UID = types.UID("de-cleanup-orphan-sts-uid")
		env.DeletionTimestamp = &now
		env.Finalizers = []string{devEnvFinalizer}
		np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace}}
		Expect(ctrl.SetControllerReference(env, np, testScheme)).To(Succeed())
		goneSTS := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: env.Namespace, UID: types.UID("gone-foreign-sts-uid"),
		}}
		orphan := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: name + "-0", Namespace: env.Namespace,
			Labels: map[string]string{devEnvironmentLabelKey: name},
		}}
		Expect(ctrl.SetControllerReference(goneSTS, orphan, testScheme)).To(Succeed())

		c := fake.NewClientBuilder().WithScheme(testScheme).
			WithStatusSubresource(&aiv1alpha1.DevEnvironment{}).
			WithObjects(env, np, orphan).Build()
		r := &DevEnvironmentReconciler{Client: c, APIReader: c, Scheme: testScheme}

		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())
		stored := &aiv1alpha1.DevEnvironment{}
		err = c.Get(ctx, client.ObjectKeyFromObject(env), stored)
		if err != nil {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		} else {
			Expect(stored.Finalizers).NotTo(ContainElement(devEnvFinalizer))
		}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(orphan), &corev1.Pod{})).To(Succeed())
	})

	It("records Terminating and withdraws a VMEnvironment's routes before failing on Secret lookup", func() {
		env := deletingEnvironment("vm-" + strings.Repeat("c", 52))
		set := &gatewayv1.ListenerSet{ObjectMeta: metav1.ObjectMeta{
			Name: vmListenerSetName(env), Namespace: env.Namespace, Labels: vmLabels(env.Name),
		}}
		ownedBy(set, env)

		c := fake.NewClientBuilder().WithScheme(testScheme).
			WithStatusSubresource(&aiv1alpha1.VMEnvironment{}).
			WithObjects(env, set).Build()
		r := &VMEnvironmentReconciler{
			Client:    c,
			APIReader: failingSecretReader{Reader: c},
			Scheme:    testScheme,
		}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env)})
		Expect(err).To(MatchError(ContainSubstring("secret lookup unavailable")))

		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(set), &gatewayv1.ListenerSet{}))).To(BeTrue())
		stored := &aiv1alpha1.VMEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(env), stored)).To(Succeed())
		Expect(stored.Status.Phase).NotTo(BeNil())
		Expect(stored.Status.Phase.Name).To(Equal(aiv1alpha1.VMPhaseTerminating))
		Expect(stored.Finalizers).To(ContainElement(vmFinalizer))
	})

	It("records a StatefulSet UID without overwriting the pass's spec snapshot", func() {
		name := "de-uid-record-snapshot"
		snapshot := validDevEnvironment(name)
		snapshot.UID = types.UID("de-uid-record-snapshot-env")
		newer := snapshot.DeepCopy()
		newer.Spec.Image = "registry.local/newer-image:1"
		c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(newer).Build()
		r := &DevEnvironmentReconciler{Client: c, Scheme: testScheme}

		Expect(r.recordDevEnvStatefulSetUIDs(ctx, snapshot,
			[]types.UID{types.UID("de-uid-record-snapshot-sts")})).To(Succeed())
		Expect(snapshot.Spec.Image).To(Equal(testDevImage))
		Expect(snapshot.Annotations[devEnvStatefulSetUIDsAnnotation]).To(Equal("de-uid-record-snapshot-sts"))
		stored := &aiv1alpha1.DevEnvironment{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(snapshot), stored)).To(Succeed())
		Expect(stored.Spec.Image).To(Equal("registry.local/newer-image:1"))
		Expect(stored.Annotations[devEnvStatefulSetUIDsAnnotation]).To(Equal("de-uid-record-snapshot-sts"))
	})

	It("removes the UID guard even when the cached StatefulSet predates it", func() {
		name := "de-delete-stale-guard"
		env := validDevEnvironment(name)
		env.UID = types.UID("de-delete-stale-guard-env")
		env.Spec.Storage.PVCRetention = aiv1alpha1.PVCRetentionDelete
		sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: env.Namespace, UID: types.UID("de-delete-stale-guard-sts"),
		}}
		Expect(ctrl.SetControllerReference(env, sts, testScheme)).To(Succeed())
		stale := sts.DeepCopy()
		c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(env, sts).Build()
		stored := &appsv1.StatefulSet{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(sts), stored)).To(Succeed())
		stored.Finalizers = append(stored.Finalizers, devEnvStatefulSetUIDFinalizer)
		Expect(c.Update(ctx, stored)).To(Succeed())
		r := &DevEnvironmentReconciler{
			Client: staleStatefulSetClient{Client: c, stale: stale}, APIReader: c, Scheme: testScheme,
		}

		Expect(r.deleteStatefulSet(ctx, env)).To(Succeed())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(sts), &appsv1.StatefulSet{}))).To(BeTrue())
	})

	It("deletes the StatefulSet only with the UID precondition it verified", func() {
		name := "de-delete-uid-precondition"
		env := validDevEnvironment(name)
		env.UID = types.UID("de-delete-uid-precondition-env")
		env.Spec.Storage.PVCRetention = aiv1alpha1.PVCRetentionDelete
		sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: env.Namespace, UID: types.UID("de-delete-uid-precondition-sts"),
		}}
		Expect(ctrl.SetControllerReference(env, sts, testScheme)).To(Succeed())
		var precondition *metav1.Preconditions
		c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(env, sts).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
					opts ...client.DeleteOption) error {
					delOpts := (&client.DeleteOptions{}).ApplyOptions(opts)
					precondition = delOpts.Preconditions
					return cl.Delete(ctx, obj, opts...)
				},
			}).Build()
		r := &DevEnvironmentReconciler{Client: c, APIReader: c, Scheme: testScheme}

		Expect(r.deleteStatefulSet(ctx, env)).To(Succeed())
		Expect(precondition).NotTo(BeNil())
		Expect(precondition.UID).NotTo(BeNil())
		Expect(*precondition.UID).To(Equal(sts.UID))
	})

	It("adds the UID guard to a matching StatefulSet without dropping its annotations", func() {
		name := "de-uid-guard-annotations"
		env := validDevEnvironment(name)
		env.UID = types.UID("de-uid-guard-annotations-env")
		r := &DevEnvironmentReconciler{Scheme: testScheme}
		sts := r.desiredStatefulSet(env)
		sts.UID = types.UID("de-uid-guard-annotations-sts")
		sts.Annotations = map[string]string{
			stsSpecHashAnnotationKey:    r.stsSpecHash(env),
			"example.com/operator-note": "keep",
		}
		Expect(ctrl.SetControllerReference(env, sts, testScheme)).To(Succeed())
		c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(env, sts).Build()
		r.Client = c
		r.APIReader = c

		uid, holds, err := r.applyStatefulSet(ctx, env)
		Expect(err).NotTo(HaveOccurred())
		Expect(uid).To(Equal(sts.UID))
		Expect(holds).To(BeTrue())
		got := &appsv1.StatefulSet{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(sts), got)).To(Succeed())
		Expect(got.Annotations).To(HaveKeyWithValue("example.com/operator-note", "keep"))
		Expect(got.Annotations).To(HaveKeyWithValue(stsSpecHashAnnotationKey, r.stsSpecHash(env)))
		Expect(got.Finalizers).To(ContainElement(devEnvStatefulSetUIDFinalizer))
	})
})

// staleStatefulSetClient serves a StatefulSet snapshot that predates the UID
// guard from Get, modeling an informer cache that has not observed the guard
// write yet.
type staleStatefulSetClient struct {
	client.Client
	stale *appsv1.StatefulSet
}

func (c staleStatefulSetClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object,
	opts ...client.GetOption,
) error {
	if sts, ok := obj.(*appsv1.StatefulSet); ok {
		c.stale.DeepCopyInto(sts)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}
