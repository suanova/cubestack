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
	"fmt"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// isvcVAPPath is the L1 ValidatingAdmissionPolicy manifest for
// InferenceService, loaded from config/vap so the tests exercise the
// deployed artifact rather than a duplicate definition.
var isvcVAPPath = filepath.Join("..", "..", "config", "vap", "inferenceservice_policy.yaml")

// isvcVAPProbeName is an InferenceService that publishes without a
// route.modelName, used to detect whether the InferenceService VAP is
// currently enforcing.
const isvcVAPProbeName = "vap-probe-isvc"

// probeISVCVAPRejects reports whether the InferenceService VAP is currently
// enforcing: it creates a published service whose route omits modelName,
// which the VAP must reject. Returns false (and cleans up) while the VAP is
// not yet active or already removed, since VAP enforcement is registered
// asynchronously by the apiserver.
func probeISVCVAPRejects() bool {
	probe := validInferenceService(isvcVAPProbeName)
	probe.Spec.Route = &RouteSpec{AIGatewayRouter: AIGatewayRouterPublic}
	err := k8sClient.Create(ctx, probe)
	if err == nil {
		Expect(k8sClient.Delete(ctx, probe)).To(Succeed())
		return false
	}
	if apierrors.IsAlreadyExists(err) {
		Expect(k8sClient.Delete(ctx, probe)).To(Succeed())
		return false
	}
	return true
}

// setupISVCVAP creates the InferenceService VAP and its binding from the
// manifest, deleting any leftover from a previous run first, and waits until
// the VAP is actually enforced.
func setupISVCVAP() {
	objs, err := loadVAPObjects(isvcVAPPath)
	Expect(err).NotTo(HaveOccurred())
	Expect(objs).To(HaveLen(2), "expected VAP and binding in %s", isvcVAPPath)

	for _, obj := range objs {
		_ = k8sClient.Delete(ctx, obj)
	}
	for _, obj := range objs {
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
	}

	Eventually(probeISVCVAPRejects, "15s", "200ms").Should(BeTrue(), "InferenceService VAP did not become enforcing")
}

// cleanupISVCVAP deletes the InferenceService VAP and its binding and waits
// until enforcement stops, so the L0 tests (which create services without
// modelName) are unaffected regardless of spec order.
func cleanupISVCVAP() {
	objs, err := loadVAPObjects(isvcVAPPath)
	Expect(err).NotTo(HaveOccurred())
	for _, obj := range objs {
		_ = k8sClient.Delete(ctx, obj)
	}

	Eventually(probeISVCVAPRejects, "15s", "200ms").Should(BeFalse(), "InferenceService VAP is still enforcing after removal")
}

var _ = Describe("InferenceService L1 admission", func() {
	Context("route modelName", func() {
		It("rejects a published service without route.modelName", func() {
			setupISVCVAP()
			defer cleanupISVCVAP()

			for _, router := range []AIGatewayRouterName{AIGatewayRouterPublic, AIGatewayRouterPrivate} {
				isvc := validInferenceService("published-no-name-" + string(router))
				isvc.Spec.Route = &RouteSpec{AIGatewayRouter: router}
				err := k8sClient.Create(ctx, isvc)
				Expect(err).To(HaveOccurred())
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
				Expect(err.Error()).To(ContainSubstring("route.modelName is required"))
			}
		})

		It("rejects updating a service to publish without route.modelName", func() {
			isvc := validInferenceService("update-to-publish")
			isvc.Spec.Route = &RouteSpec{}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, isvc) }()

			setupISVCVAP()
			defer cleanupISVCVAP()

			isvc.Spec.Route.AIGatewayRouter = AIGatewayRouterPrivate
			err := k8sClient.Update(ctx, isvc)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring("route.modelName is required"))
		})

		It("accepts a published service with route.modelName", func() {
			setupISVCVAP()
			defer cleanupISVCVAP()

			isvc := validInferenceService("published-with-name")
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
		})

		It("accepts an unpublished service without route.modelName", func() {
			setupISVCVAP()
			defer cleanupISVCVAP()

			isvc := validInferenceService("unpublished-no-name")
			isvc.Spec.Route = &RouteSpec{}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
		})

		It("accepts a service without route", func() {
			setupISVCVAP()
			defer cleanupISVCVAP()

			isvc := validInferenceService("no-route")
			isvc.Spec.Route = nil
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
		})
	})

	Context("user env", func() {
		It("rejects a reserved prefix or a code-loading name", func() {
			setupISVCVAP()
			defer cleanupISVCVAP()

			for i, name := range []string{"KUBERNETES_SERVICE_HOST", "CUBESTACK_ROLE", "LD_PRELOAD", "LD_LIBRARY_PATH", "PYTHONPATH", "PYTHONSTARTUP", "BASH_ENV"} {
				isvc := validInferenceService(fmt.Sprintf("env-reserved-%d", i))
				isvc.Spec.Env = []UserEnvVar{{Name: name, Value: "x", Roles: []string{testPrefillRole}}}
				err := k8sClient.Create(ctx, isvc)
				Expect(err).To(HaveOccurred())
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
				Expect(err.Error()).To(ContainSubstring("spec.env"))
			}
		})

		It("rejects the same name for the same role", func() {
			setupISVCVAP()
			defer cleanupISVCVAP()

			isvc := validInferenceService("env-duplicate-role")
			isvc.Spec.Env = []UserEnvVar{
				{Name: "A", Value: "1", Roles: []string{testPrefillRole}},
				{Name: "A", Value: "2", Roles: []string{testPrefillRole, testDecodeRole}},
			}
			err := k8sClient.Create(ctx, isvc)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring("spec.env"))
		})

		It("accepts the same name for disjoint role sets", func() {
			setupISVCVAP()
			defer cleanupISVCVAP()

			isvc := validInferenceService("env-disjoint-roles")
			isvc.Spec.Env = []UserEnvVar{
				{Name: "A", Value: "1", Roles: []string{testPrefillRole}},
				{Name: "A", Value: "2", Roles: []string{testDecodeRole}},
			}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
		})
	})

	Context("gpuTypes", func() {
		It("accepts a concrete product type per role", func() {
			setupISVCVAP()
			defer cleanupISVCVAP()

			isvc := validInferenceService("gpu-types-concrete")
			isvc.Spec.GpuTypes = map[string]string{
				testPrefillRole: testModelMXC500,
				testDecodeRole:  testModelMXC500,
			}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
		})

		It("rejects a wildcard product type", func() {
			setupISVCVAP()
			defer cleanupISVCVAP()

			for i, pattern := range []string{"MXC5*", "MXC5?", "MXC5[0-9]"} {
				isvc := validInferenceService(fmt.Sprintf("gpu-types-pattern-%d", i))
				isvc.Spec.GpuTypes = map[string]string{testPrefillRole: pattern}
				err := k8sClient.Create(ctx, isvc)
				Expect(err).To(HaveOccurred())
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
				Expect(err.Error()).To(ContainSubstring("gpuTypes must map role names to non-empty concrete product types"))
			}
		})

		It("rejects whitespace-only role names and product types", func() {
			setupISVCVAP()
			defer cleanupISVCVAP()

			blankKey := validInferenceService("gpu-types-blank-key")
			blankKey.Spec.GpuTypes = map[string]string{"  ": testModelMXC500}
			err := k8sClient.Create(ctx, blankKey)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring("gpuTypes must map role names to non-empty concrete product types"))

			blankValue := validInferenceService("gpu-types-blank-value")
			blankValue.Spec.GpuTypes = map[string]string{testPrefillRole: "   "}
			err = k8sClient.Create(ctx, blankValue)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring("gpuTypes must map role names to non-empty concrete product types"))
		})
	})

	Context("modelRefs", func() {
		It("accepts per-role ModelVersion names", func() {
			setupISVCVAP()
			defer cleanupISVCVAP()

			isvc := validInferenceService("model-refs-valid")
			isvc.Spec.ModelRefs = map[string]string{
				testPrefillRole: "w4a8-v1",
				testDecodeRole:  testModelRef,
			}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
		})

		It("rejects a ModelVersion name that is not an object name", func() {
			setupISVCVAP()
			defer cleanupISVCVAP()

			for i, value := range []string{"DeepSeek-V4", testModelArchitecture, "deepseek v4"} {
				isvc := validInferenceService(fmt.Sprintf("model-refs-bad-value-%d", i))
				isvc.Spec.ModelRefs = map[string]string{testPrefillRole: value}
				err := k8sClient.Create(ctx, isvc)
				Expect(err).To(HaveOccurred(), value)
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
				Expect(err.Error()).To(ContainSubstring("modelRefs must map role names to ModelVersion names"))
			}
		})

		It("rejects whitespace-only role names", func() {
			setupISVCVAP()
			defer cleanupISVCVAP()

			isvc := validInferenceService("model-refs-blank-key")
			isvc.Spec.ModelRefs = map[string]string{"  ": testModelRef}
			err := k8sClient.Create(ctx, isvc)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring("modelRefs must map role names to ModelVersion names"))
		})

		It("rejects a service and model name pair whose derived resource names exceed 253 characters", func() {
			setupISVCVAP()
			defer cleanupISVCVAP()

			// The longest derived name is <isvc>-model-main-<mv>-credentials:
			// 253 - len("-model-main-") - len("-credentials") = 229 characters
			// shared between the service and model names. Each DNS label also
			// stays within 63 chars: the junction label is the isvc tail (33) +
			// "-model-main-" (12) + the mv head (6) + "-credentials" (12) = 63.
			serviceName := strings.Repeat("a", 40) + "." + strings.Repeat("b", 40) + "." + strings.Repeat("c", 33)
			modelName := strings.Repeat("d", 6) + "." + strings.Repeat("e", 63) + "." + strings.Repeat("f", 43)
			Expect(len(serviceName) + len(modelName)).To(Equal(229))
			isvc := validInferenceService(serviceName)
			isvc.Spec.ModelRefs = map[string]string{testPrefillRole: modelName}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed(), "boundary case must be accepted")
			Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())

			// One character longer on the model name overflows the derived
			// credentials Secret name.
			isvc = validInferenceService(serviceName)
			isvc.Spec.ModelRefs = map[string]string{testPrefillRole: modelName + "n"}
			err := k8sClient.Create(ctx, isvc)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring("modelRefs derived names must fit 253 characters"))
		})

		It("rejects a derived name whose concatenated DNS label exceeds 63 characters", func() {
			setupISVCVAP()
			defer cleanupISVCVAP()

			// 38 + len("-model-main-") + 1 + len("-credentials") = 63: accepted.
			isvc := validInferenceService(strings.Repeat("a", 38))
			isvc.Spec.ModelRefs = map[string]string{testPrefillRole: "m"}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed(), "63-character label boundary must be accepted")
			Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())

			// One character more on the service name overflows the 63-char label.
			isvc = validInferenceService(strings.Repeat("a", 39))
			isvc.Spec.ModelRefs = map[string]string{testPrefillRole: "m"}
			err := k8sClient.Create(ctx, isvc)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring("modelRefs derived names must fit 63-character DNS labels"))
		})
	})
})
