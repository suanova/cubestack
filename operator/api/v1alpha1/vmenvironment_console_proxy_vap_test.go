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

package v1alpha1

import (
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var consoleProxyVAPPath = filepath.Join("..", "..", "config", "vap", "vmenvironment_console_proxy_policy.yaml")

const (
	typesMergePatch           = "application/merge-patch+json"
	consoleProxyUser          = "system:serviceaccount:cubestack-system:cubestack-vm-console-proxy"
	consoleProxyOtherNSUser   = "system:serviceaccount:other-ns:cubestack-vm-console-proxy"
	consoleProxyWrongNameUser = "system:serviceaccount:cubestack-system:other-service-account"
	consoleProxyDenial        = "console-session activity annotation"
)

// consoleProxyVAPActive reports whether the proxy policy currently rejects a
// spec patch. Returns false while the apiserver has not yet registered the
// policy, since VAP enforcement is asynchronous.
func consoleProxyVAPActive(proxyClient client.Client) bool {
	probe := validVMEnvironment("vap-probe-console-proxy")
	if err := k8sClient.Create(ctx, probe); err != nil {
		return false
	}
	defer func() { _ = k8sClient.Delete(ctx, probe) }()

	patch := []byte(`{"spec":{"image":"console-proxy-vap-probe"}}`)
	err := proxyClient.Patch(ctx, probe, client.RawPatch(typesMergePatch, patch))
	return apierrors.IsInvalid(err)
}

var _ = Describe("VMEnvironment console proxy admission", func() {
	It("limits the console proxy ServiceAccount to the activity annotation", func() {
		objs, err := loadVAPObjects(consoleProxyVAPPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(objs).To(HaveLen(2), "expected VAP and binding in %s", consoleProxyVAPPath)

		for _, obj := range objs {
			_ = k8sClient.Delete(ctx, obj)
		}
		for _, obj := range objs {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		defer func() {
			for _, obj := range objs {
				_ = k8sClient.Delete(ctx, obj)
			}
		}()

		scheme := runtime.NewScheme()
		utilruntime.Must(AddToScheme(scheme))
		utilruntime.Must(admissionregistrationv1.AddToScheme(scheme))
		utilruntime.Must(rbacv1.AddToScheme(scheme))
		admin, err := client.New(cfg, client.Options{Scheme: scheme})
		Expect(err).NotTo(HaveOccurred())

		impersonate := func(user string) client.Client {
			rc := rest.CopyConfig(cfg)
			rc.Impersonate = rest.ImpersonationConfig{UserName: user}
			c, err := client.New(rc, client.Options{Scheme: scheme})
			Expect(err).NotTo(HaveOccurred())
			return c
		}
		proxy := impersonate(consoleProxyUser)

		By("granting the impersonated identities patch access so only the VAP gates them")
		role := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "console-proxy-vap-test"},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{"ai.cubestack.io"},
				Resources: []string{"vmenvironments", "vmenvironments/status"},
				Verbs:     []string{"get", "patch", "update"},
			}},
		}
		binding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "console-proxy-vap-test"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.UserKind, Name: consoleProxyUser},
				{Kind: rbacv1.UserKind, Name: consoleProxyOtherNSUser},
				{Kind: rbacv1.UserKind, Name: consoleProxyWrongNameUser},
				{Kind: rbacv1.UserKind, Name: "alice"},
			},
		}
		Expect(admin.Create(ctx, role)).To(Succeed())
		Expect(admin.Create(ctx, binding)).To(Succeed())
		defer func() {
			_ = admin.Delete(ctx, binding)
			_ = admin.Delete(ctx, role)
		}()

		Eventually(func() bool { return consoleProxyVAPActive(proxy) }, "15s", "200ms").
			Should(BeTrue(), "console proxy VAP did not become enforcing")

		vme := validVMEnvironment("console-proxy-vap")
		Expect(k8sClient.Create(ctx, vme)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, vme) }()

		By("allowing the console session annotation")
		Expect(proxy.Patch(ctx, vme.DeepCopy(), client.RawPatch(typesMergePatch,
			[]byte(`{"metadata":{"annotations":{"ai.cubestack.io/console-session-at":"2026-12-15T00:00:00Z"}}}`)))).To(Succeed())

		By("rejecting spec changes")
		err = proxy.Patch(ctx, vme.DeepCopy(), client.RawPatch(typesMergePatch,
			[]byte(`{"spec":{"image":"console-proxy-vap-other"}}`)))
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
		Expect(err.Error()).To(ContainSubstring(consoleProxyDenial))

		By("rejecting labels")
		err = proxy.Patch(ctx, vme.DeepCopy(), client.RawPatch(typesMergePatch,
			[]byte(`{"metadata":{"labels":{"injected":"true"}}}`)))
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
		Expect(err.Error()).To(ContainSubstring(consoleProxyDenial))

		By("rejecting other annotations")
		err = proxy.Patch(ctx, vme.DeepCopy(), client.RawPatch(typesMergePatch,
			[]byte(`{"metadata":{"annotations":{"injected":"true"}}}`)))
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
		Expect(err.Error()).To(ContainSubstring(consoleProxyDenial))

		By("rejecting status changes")
		err = proxy.Status().Patch(ctx, vme.DeepCopy(), client.RawPatch(typesMergePatch,
			[]byte(`{"status":{"lastActivityTime":"2026-12-15T00:00:00Z"}}`)))
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
		Expect(err.Error()).To(ContainSubstring(consoleProxyDenial))

		By("leaving other identities unrestricted")
		for _, user := range []string{"alice", consoleProxyWrongNameUser} {
			Expect(impersonate(user).Patch(ctx, vme.DeepCopy(), client.RawPatch(typesMergePatch,
				[]byte(`{"metadata":{"labels":{"patched-by":"test"}}}`)))).To(Succeed())
		}

		By("matching the ServiceAccount in any namespace")
		otherNS := impersonate(consoleProxyOtherNSUser)
		expectDenied := otherNS.Patch(ctx, vme.DeepCopy(), client.RawPatch(typesMergePatch,
			[]byte(`{"spec":{"image":"console-proxy-vap-other"}}`)))
		Expect(expectDenied).To(HaveOccurred())
		Expect(apierrors.IsInvalid(expectDenied)).To(BeTrue(), "expected Invalid error, got: %v", expectDenied)
		Expect(expectDenied.Error()).To(ContainSubstring(consoleProxyDenial))

	})
})
