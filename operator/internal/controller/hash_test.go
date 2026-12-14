package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

func podSpecWithImage(image string) corev1.PodSpec {
	return corev1.PodSpec{Containers: []corev1.Container{{Name: modelKeyMain, Image: image}}}
}

var _ = Describe("templateHashAnnotations", func() {
	model := func() *aiv1alpha1.ModelVersion {
		return &aiv1alpha1.ModelVersion{Spec: aiv1alpha1.ModelVersionSpec{
			Model: "m", Version: "v1",
			Storage: aiv1alpha1.ModelStorage{
				Strategy: aiv1alpha1.StorageStrategyDynamic,
				Dynamic: &aiv1alpha1.DynamicStorage{
					StorageClassName: "shared", SubPath: "m/v1",
					Capacity: resource.MustParse("1Ti"),
				},
			},
		}}
	}

	It("is stable for identical inputs", func() {
		assets := map[string]map[string]string{"runtime-config": {"K": "v"}}
		a1 := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, map[string]string{"replicas": "2"}, assets, nil, model(), true)
		a2 := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, map[string]string{"replicas": "2"}, assets, nil, model(), true)
		Expect(a1).To(Equal(a2))
	})

	It("changes when the pod template changes", func() {
		a1 := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, nil, nil, nil, model(), true)
		a2 := templateHashAnnotations(podSpecWithImage("img:v2"), nil, nil, nil, nil, nil, model(), true)
		Expect(a1[templateHashAnnotationKey]).NotTo(Equal(a2[templateHashAnnotationKey]))
	})

	It("keeps the combined hash when only resolved overrides change", func() {
		// The rendered pod template already embeds every referenced override,
		// so a replicas-only override change must not roll out (design §5.1
		// scale row): the combined hash stays, the diagnostic overrides hash
		// still tracks the change.
		a1 := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, map[string]string{"mode": "pd"}, nil, nil, model(), true)
		a2 := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, map[string]string{"mode": "normal"}, nil, nil, model(), true)
		Expect(a1[templateHashAnnotationKey]).To(Equal(a2[templateHashAnnotationKey]))
		Expect(a1[templateHashOverridesAnnotationKey]).NotTo(Equal(a2[templateHashOverridesAnnotationKey]))
	})

	It("hashes the storage of the role's own model", func() {
		// The per-role hash carries the storage of that role's model: two
		// models with different storage configurations hash differently, and
		// the same model hashes identically (determinism).
		other := model()
		other.Spec.Storage.Dynamic.SubPath = "m/other"
		other.Spec.Storage.Dynamic.Capacity = resource.MustParse("2Ti")
		a1 := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, nil, nil, nil, model(), true)
		a2 := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, nil, nil, nil, other, true)
		Expect(a1[templateHashStorageAnnotationKey]).NotTo(Equal(a2[templateHashStorageAnnotationKey]))
		Expect(a1[templateHashAnnotationKey]).NotTo(Equal(a2[templateHashAnnotationKey]))

		a3 := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, nil, nil, nil, model(), true)
		Expect(a3).To(Equal(a1))
	})

	It("changes when asset content changes", func() {
		a1 := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, nil, map[string]map[string]string{"c": {"k": "v1"}}, nil, model(), true)
		a2 := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, nil, map[string]map[string]string{"c": {"k": "v2"}}, nil, model(), true)
		Expect(a1[templateHashAnnotationKey]).NotTo(Equal(a2[templateHashAnnotationKey]))
	})

	It("rolls the workload when the catalog repoints a slot to the same content", func() {
		// Review Focus 6: the source ConfigMap name is part of the asset hash, so
		// a catalog change that points a slot at another ConfigMap with identical
		// content still changes the combined hash and rolls the workload.
		assets := map[string]map[string]string{runtimeEntrypointSlot: {"script": "same"}}
		a1 := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, nil, assets, map[string]string{runtimeEntrypointSlot: "cm-a"}, model(), true)
		a2 := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, nil, assets, map[string]string{runtimeEntrypointSlot: "cm-b"}, model(), true)
		Expect(a1[templateHashAssetsAnnotationKey]).NotTo(Equal(a2[templateHashAssetsAnnotationKey]))
		Expect(a1[templateHashAnnotationKey]).NotTo(Equal(a2[templateHashAnnotationKey]))
	})

	It("includes the model storage hash only for mounting roles", func() {
		with := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, nil, nil, nil, model(), true)
		without := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, nil, nil, nil, model(), false)
		Expect(with[templateHashStorageAnnotationKey]).NotTo(Equal(without[templateHashStorageAnnotationKey]))
		Expect(with[templateHashAnnotationKey]).NotTo(Equal(without[templateHashAnnotationKey]))
	})

	It("normalizes equivalent capacity spellings", func() {
		m1 := model()
		m2 := model()
		m2.Spec.Storage.Dynamic.Capacity = resource.MustParse("1024Gi")
		a1 := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, nil, nil, nil, m1, true)
		a2 := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, nil, nil, nil, m2, true)
		Expect(a1).To(Equal(a2))
	})

	It("includes pod labels and annotations in the pod hash", func() {
		a1 := templateHashAnnotations(podSpecWithImage("img:v1"), map[string]string{"l": "1"}, nil, nil, nil, nil, model(), true)
		a2 := templateHashAnnotations(podSpecWithImage("img:v1"), nil, nil, nil, nil, nil, model(), true)
		Expect(a1[templateHashPodAnnotationKey]).NotTo(Equal(a2[templateHashPodAnnotationKey]))
	})
})
