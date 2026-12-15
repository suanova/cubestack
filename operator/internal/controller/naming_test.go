package controller

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

var _ = Describe("derivedName", func() {
	It("uses the pair as written when it is a legal name", func() {
		Expect(derivedName("dev-1", "-rootdisk")).To(Equal("dev-1-rootdisk"))
		Expect(derivedName(vmTestEnvName, vmRootDiskSuffix)).To(Equal(vmTestEnvName + vmRootDiskSuffix))

		// The bound is each label, not the whole: a dotted pair whose labels fit is
		// used as written, even though the pair is longer than one label.
		dotted := strings.Repeat("a", 40) + "." + strings.Repeat("b", 40)
		Expect(derivedName(dotted, goldenDataVolumeSuffix)).To(Equal(dotted + goldenDataVolumeSuffix))
	})

	It("bounds a pair that is longer than a label and keeps two apart", func() {
		// 63 characters is what the VMEnvironment CRD allows, so the pair below is
		// one label of 78: it has to be shortened, and not in a way that collapses
		// two names sharing a prefix onto one object.
		long := strings.Repeat("a", derivedNameLimit)
		first := derivedName(long, "-ssh-client-key")
		Expect(len(first)).To(BeNumerically("<=", derivedNameLimit))
		Expect(validation.IsDNS1123Subdomain(first)).To(BeEmpty())
		Expect(first).To(HaveSuffix("-ssh-client-key"))
		Expect(derivedName(long[:len(long)-1]+"b", "-ssh-client-key")).NotTo(Equal(first))
		Expect(derivedName(long, "-ssh-client-key")).To(Equal(first), "one name derives one object")
	})

	It("bounds every name derived for an environment at the cap", func() {
		env := vmTestEnvironment()
		env.Name = strings.Repeat("a", derivedNameLimit)
		names := []string{
			vmRootDiskName(env),
			vmCloudInitSecretName(env),
			vmSSHClientKeySecretName(env),
			vmSSHPasswordSecretName(env),
			vmIPClaimName(env),
			vmUnderlayNADName(env),
			vmListenerSetName(env),
			vmDataDiskPVCName(env, strings.Repeat("d", 32)),
		}
		for _, name := range names {
			Expect(validation.IsDNS1123Subdomain(name)).To(BeEmpty(), name)
			Expect(len(name)).To(BeNumerically("<=", derivedNameLimit), name)
		}
		// The Service is the one derived object whose name is the stricter DNS-1035
		// label, which no dot and no leading digit may enter.
		Expect(validation.IsDNS1035Label(vmSSHServiceName(env))).To(BeEmpty())

		devenv := &aiv1alpha1.DevEnvironment{ObjectMeta: metav1.ObjectMeta{Name: env.Name, Namespace: testNamespace}}
		names = []string{
			activityAgentServiceAccountName(devenv),
			sshHostKeySecretName(devenv),
			sshClientKeySecretName(devenv),
			sshLegacySecretName(devenv),
			jupyterTokenSecretName(devenv),
			webRouteName(devenv),
			listenerSetName(devenv),
		}
		for _, name := range names {
			Expect(validation.IsDNS1123Subdomain(name)).To(BeEmpty(), name)
			Expect(len(name)).To(BeNumerically("<=", derivedNameLimit), name)
		}

		// The pod is not one of them: it is the StatefulSet's name with the ordinal
		// appended, which no rule of the platform's may shorten — a shortened pod
		// name is a pod that does not exist, and ::environmentPod and the activity
		// agent's Role both name this one. A name long enough to leave no room for
		// the ordinal is a StatefulSet that cannot render its pod, which the name
		// cap owns rather than this derivation.
		Expect(podName(devenv)).To(Equal(env.Name + "-0"))
	})
})
