package renderer

import (
	"maps"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
)

const (
	overridePrefillReplicas   = "prefillReplicas"
	overrideReplicaPlacement  = "replicaPlacement"
	overrideNodeSelector      = "nodeSelector"
	overrideExtendedResources = "extendedResources"
	overrideRolloutSurge      = "rolloutSurge"
	overrideScheduler         = "scheduler"
	bootstrapAsset            = "bootstrap"
	// extendedResourcesTemplate is the shipped declaration that forwards the
	// override to the role's extended resources.
	extendedResourcesTemplate = "{{ overrides.extendedResources }}"
	// rdmaResource is an RDMA extended resource a role requests alongside its
	// GPU, distinct from every vendor's GPU resource.
	rdmaResource = "rdma/ib_shared_devices"
	// acmeResource is a GPU resource a site-defined catalog entry declares: a
	// name the renderer does not hard-code, so only the catalog can supply it.
	acmeResource = "acme.example/gpu"
	// metaxResource and nvidiaResource are the whole-card GPU resources the
	// vendor device plugins publish for gpuPerPod.
	metaxResource  = "metax-tech.com/gpu"
	nvidiaResource = "nvidia.com/gpu"
	// sgpuResource is the MetaX shared-slice resource an sGPU profile declares
	// through extendedResources instead of gpuPerPod.
	sgpuResource = "metax-tech.com/sgpu"
	// decodeRole is the second GPU role of a PD separation.
	decodeRole = "decode"
	// routerRole is the CPU-only endpoint role of a PD separation.
	routerRole = "router"
	// prefillRole is the first GPU role of a PD separation.
	prefillRole = "prefill"
	// nodePoolLabel and nodePoolValue are the node-pool label pair the
	// nodeSelector table entries pin a service to.
	nodePoolLabel = "node-pool"
	nodePoolValue = "inference"
	// assetDataKey is the single asset data key of the render specs.
	assetDataKey = "key"
	// assetDataValue is the single asset data value of the render specs.
	assetDataValue = "value"
)

const (
	metaxModelC500  = "MXC500"
	metaxModelC550  = "MXC550"
	nvidiaModelH200 = "H200"
	nvidiaModelH20  = "H20"
	// tHeadModelM890P is the board type T-Head's device plugin advertises; its
	// label carries the board rather than a "<domain>/gpu.product" model name.
	tHeadModelM890P = "ZW-M890P"
	// metaxModelC900 is a model outside the declared model lists of the specs.
	metaxModelC900 = "MXC900"
	hostnameLabel  = "kubernetes.io/hostname"

	// Product labels of the fixture vendors: the node label key each device
	// plugin writes the GPU model to (the catalog declares the same key).
	metaxProductLabel  = "metax-tech.com/gpu.product"
	nvidiaProductLabel = "nvidia.com/gpu.product"
	tHeadProductLabel  = "board-type"
)

func envValue(name, value string) aiv1alpha1.EnvVar {
	return aiv1alpha1.EnvVar{Name: name, Value: &value}
}

func stringPtr(s string) *string { return &s }

// envOf returns the value of the first env entry with the given name.
func envOf(env []aiv1alpha1.EnvVar, name string) string {
	for _, e := range env {
		if e.Name == name && e.Value != nil {
			return *e.Value
		}
	}
	return ""
}

// countName counts the env entries with the given name.
func countName(env []aiv1alpha1.EnvVar, name string) int {
	n := 0
	for _, e := range env {
		if e.Name == name {
			n++
		}
	}
	return n
}

// names returns the env entry names in order.
func names(env []aiv1alpha1.EnvVar) []string {
	out := make([]string, len(env))
	for i, e := range env {
		out[i] = e.Name
	}
	return out
}

func renderProfile() *aiv1alpha1.InferenceRuntimeProfile {
	return &aiv1alpha1.InferenceRuntimeProfile{
		Spec: aiv1alpha1.InferenceRuntimeProfileSpec{
			ModelRequirements: aiv1alpha1.ModelRequirements{Architectures: []string{"deepseek_v4"}, Quantization: []string{"w8a8"}},
			Vars:              map[string]string{"launcher": "sglang"},
			Assets: []aiv1alpha1.Asset{
				{Name: bootstrapAsset, ConfigMapRef: &aiv1alpha1.AssetConfigMapRef{Name: "cm-bootstrap"}, Mount: &aiv1alpha1.AssetMount{Path: "/opt/bootstrap", Mode: 0755}},
			},
			Overrides: []aiv1alpha1.Override{
				{Name: overridePrefillReplicas, Type: aiv1alpha1.OverrideTypeInteger, Default: &apiextensionsv1.JSON{Raw: []byte("1")}},
				{Name: overrideMode, Type: aiv1alpha1.OverrideTypeString, Default: &apiextensionsv1.JSON{Raw: []byte(`"pd"`)}},
				{Name: overrideReplicaPlacement, Type: aiv1alpha1.OverrideTypeString, Default: &apiextensionsv1.JSON{Raw: []byte(`"preferred"`)}},
				{Name: overrideNodeSelector, Type: aiv1alpha1.OverrideTypeString, Default: &apiextensionsv1.JSON{Raw: []byte(`""`)}},
			},
			// The templated declaration the shipped bundles use, so the fixture
			// exercises a policy that comes from an override rather than a literal.
			PodAntiAffinity: &aiv1alpha1.PodAntiAffinity{Policy: "{{ overrides.replicaPlacement }}", TopologyKey: hostnameLabel},
			// Likewise the shipped nodeSelector declaration, whose empty default
			// adds no selector to any role.
			NodeSelector: "{{ overrides.nodeSelector }}",
			Roles: []aiv1alpha1.Role{
				{
					Name:     routerRole,
					Workload: aiv1alpha1.Workload{Kind: aiv1alpha1.WorkloadKindDeployment, Replicas: ptrTo(intstr.FromString("{{ overrides.prefillReplicas }}"))},
					PodTemplate: aiv1alpha1.PodTemplate{
						Image: "registry.local/router:v1",
						Env: []aiv1alpha1.EnvVar{
							envValue("LAUNCHER", "{{ profile.vars.launcher }}"),
							envValue("MODEL_NAME", "{{ model.name }}"),
							envValue("SERVICE", "{{ service.name }}.{{ service.namespace }}"),
							envValue("PEER", "http://{{ roles.prefill.serviceName }}:30000"),
							envValue("PUBLISH", "{{ route.publish }}"),
							envValue("MODEL_PATH", "{{ model.path }}"),
						},
						Mounts: []aiv1alpha1.ModelMount{{Model: modelMain, At: "/workspace/model", ReadOnly: true}},
					},
				},
				{
					Name:     prefillRole,
					Workload: aiv1alpha1.Workload{Kind: aiv1alpha1.WorkloadKindLeaderWorkerSet, Group: &aiv1alpha1.WorkloadGroup{Size: intstr.FromString("{{ overrides.prefillReplicas }}"), StartupPolicy: aiv1alpha1.StartupPolicyLeaderCreated}},
					PodTemplate: aiv1alpha1.PodTemplate{
						Image:  "registry.local/engine:v1",
						Env:    []aiv1alpha1.EnvVar{envValue("NNODES", "{{ role.group.size }}"), envValue("ROLE", "{{ role.name }}")},
						Mounts: []aiv1alpha1.ModelMount{{Model: modelMain, At: "/workspace/model", ReadOnly: true}},
					},
				},
			},
			Endpoint: aiv1alpha1.EndpointSpec{Role: routerRole},
		},
	}
}

func renderISVC() *aiv1alpha1.InferenceService {
	return &aiv1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "dsv4-flash-pd", Namespace: "project-a"},
		Spec: aiv1alpha1.InferenceServiceSpec{
			ModelRefs:  map[string]string{prefillRole: "deepseek-v4-flash-w8a8-v1"},
			ProfileRef: "sglang-dsv4-pd",
			Overrides:  map[string]apiextensionsv1.JSON{overridePrefillReplicas: {Raw: []byte("3")}},
		},
	}
}

func renderModel() *aiv1alpha1.ModelVersion {
	return &aiv1alpha1.ModelVersion{
		Spec: aiv1alpha1.ModelVersionSpec{Model: "deepseek-v4-flash", Version: "w8a8-v1", Architecture: "deepseek_v4", Quantization: "w8a8"},
	}
}

// roleModels maps every role of the profile to mv: the single-model fixture
// every role of the service serves.
func roleModels(p *aiv1alpha1.InferenceRuntimeProfile, mv *aiv1alpha1.ModelVersion) map[string]*aiv1alpha1.ModelVersion {
	models := make(map[string]*aiv1alpha1.ModelVersion, len(p.Spec.Roles))
	for _, role := range p.Spec.Roles {
		models[role.Name] = mv
	}
	return models
}

var _ = Describe("Render", func() {
	It("renders all variable namespaces and resolves workload structure", func() {
		res := Render(renderISVC(), renderProfile(), roleModels(renderProfile(), renderModel()), map[string]map[string]string{bootstrapAsset: {assetDataKey: assetDataValue}}, nil, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Overrides).To(Equal(map[string]string{overridePrefillReplicas: "3", overrideMode: "pd", overrideReplicaPlacement: "preferred", overrideNodeSelector: ""}))
		Expect(res.PodAntiAffinityPolicy).To(Equal("preferred"), "the profile default resolves through the templated declaration")

		Expect(res.Roles).To(HaveLen(2))
		router := res.Roles[0]
		Expect(router.Name).To(Equal(routerRole))
		Expect(router.Replicas).To(Equal(int64(3)))
		Expect(router.GroupSize).To(Equal(int64(0)))
		Expect(router.PodTemplate.Env[0].Value).To(Equal(stringPtr("sglang")))
		Expect(router.PodTemplate.Env[1].Value).To(Equal(stringPtr("deepseek-v4-flash")))
		Expect(router.PodTemplate.Env[2].Value).To(Equal(stringPtr("dsv4-flash-pd.project-a")))
		Expect(router.PodTemplate.Env[3].Value).To(Equal(stringPtr("http://dsv4-flash-pd-prefill:30000")))
		Expect(router.PodTemplate.Env[4].Value).To(Equal(stringPtr("false")))
		Expect(router.PodTemplate.Env[5].Value).To(Equal(stringPtr("/workspace/model")))

		prefill := res.Roles[1]
		Expect(prefill.GroupSize).To(Equal(int64(3)))
		Expect(prefill.PodTemplate.Env[0].Value).To(Equal(stringPtr("3")))
		Expect(prefill.PodTemplate.Env[1].Value).To(Equal(stringPtr(prefillRole)))

		Expect(res.Assets).To(Equal(map[string]map[string]string{bootstrapAsset: {assetDataKey: assetDataValue}}))
	})

	It("echoes the resolved asset sources", func() {
		sources := map[string]string{bootstrapAsset: "cm-bootstrap-v2"}
		res := Render(renderISVC(), renderProfile(), roleModels(renderProfile(), renderModel()), nil, nil, nil, sources)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.AssetSources).To(Equal(sources))
	})

	It("resolves a templated gpuPerPod to a concrete Int without mutating the input", func() {
		p := renderProfile()
		tpl := intstr.FromString("{{ overrides.prefillReplicas }}")
		p.Spec.Roles[1].PodTemplate.Resources = &aiv1alpha1.PodResources{GPUPerPod: &tpl}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), map[string]map[string]string{bootstrapAsset: {assetDataKey: assetDataValue}}, nil, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		// prefillReplicas resolves to "3" in renderISVC.
		Expect(res.Roles[1].PodTemplate.Resources.GPUPerPod.Type).To(Equal(intstr.Int))
		Expect(res.Roles[1].PodTemplate.Resources.GPUPerPod.IntValue()).To(Equal(3))
		// The input profile is not mutated: its template stays a string.
		Expect(p.Spec.Roles[1].PodTemplate.Resources.GPUPerPod.Type).To(Equal(intstr.String))
	})

	It("rejects a templated gpuPerPod that does not resolve to a positive integer", func() {
		p := renderProfile()
		// mode resolves to "pd" (a string), which is not a positive integer.
		tpl := intstr.FromString("{{ overrides.mode }}")
		p.Spec.Roles[1].PodTemplate.Resources = &aiv1alpha1.PodResources{GPUPerPod: &tpl}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), map[string]map[string]string{bootstrapAsset: {assetDataKey: assetDataValue}}, nil, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonInvalidOverride))
	})

	Describe("workload rollout", func() {
		rolloutISVC := func() *aiv1alpha1.InferenceService {
			isvc := renderISVC()
			isvc.Spec.Overrides = map[string]apiextensionsv1.JSON{
				overridePrefillReplicas: {Raw: []byte("3")},
				overrideRolloutSurge:    {Raw: []byte("2")},
			}
			return isvc
		}
		rolloutProfile := func(r *aiv1alpha1.Rollout) *aiv1alpha1.InferenceRuntimeProfile {
			p := renderProfile()
			p.Spec.Overrides = append(p.Spec.Overrides, aiv1alpha1.Override{
				Name: overrideRolloutSurge, Type: aiv1alpha1.OverrideTypeInteger,
				Default: &apiextensionsv1.JSON{Raw: []byte("2")},
			})
			p.Spec.Roles[1].Workload.Rollout = r
			return p
		}
		renderRollout := func(r *aiv1alpha1.Rollout) Result {
			p := rolloutProfile(r)
			return Render(rolloutISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		}

		It("leaves the rollout nil when the role declares none", func() {
			res := renderRollout(nil)
			Expect(res.Errors).To(BeEmpty())
			Expect(res.Roles[1].Rollout).To(BeNil())
		})

		It("keeps literal integer values and percentages", func() {
			surge, unavailable := intstr.FromInt(0), intstr.FromInt(1)
			res := renderRollout(&aiv1alpha1.Rollout{MaxSurge: &surge, MaxUnavailable: &unavailable})
			Expect(res.Errors).To(BeEmpty())
			Expect(res.Roles[1].Rollout.MaxSurge.IntValue()).To(Equal(0))
			Expect(res.Roles[1].Rollout.MaxUnavailable.IntValue()).To(Equal(1))

			pct := intstr.FromString("25%")
			res = renderRollout(&aiv1alpha1.Rollout{MaxSurge: &pct})
			Expect(res.Errors).To(BeEmpty())
			Expect(res.Roles[1].Rollout.MaxSurge.StrVal).To(Equal("25%"))
		})

		It("canonicalizes a signed percentage", func() {
			plus := intstr.FromString("+25%")
			res := renderRollout(&aiv1alpha1.Rollout{MaxSurge: &plus})
			Expect(res.Errors).To(BeEmpty())
			Expect(res.Roles[1].Rollout.MaxSurge.Type).To(Equal(intstr.String))
			Expect(res.Roles[1].Rollout.MaxSurge.StrVal).To(Equal("25%"))

			negZero := intstr.FromString("-0%")
			res = renderRollout(&aiv1alpha1.Rollout{MaxSurge: &negZero})
			Expect(res.Errors).To(BeEmpty())
			Expect(res.Roles[1].Rollout.MaxSurge.StrVal).To(Equal("0%"))
		})

		It("resolves a templated value through overrides", func() {
			tpl := intstr.FromString("{{ overrides.rolloutSurge }}")
			res := renderRollout(&aiv1alpha1.Rollout{MaxSurge: &tpl})
			Expect(res.Errors).To(BeEmpty())
			Expect(res.Roles[1].Rollout.MaxSurge.Type).To(Equal(intstr.Int))
			Expect(res.Roles[1].Rollout.MaxSurge.IntValue()).To(Equal(2))
		})

		DescribeTable("rejects invalid values with InvalidRollout",
			func(r *aiv1alpha1.Rollout) {
				res := renderRollout(r)
				Expect(res.Errors).To(HaveLen(1))
				Expect(res.Errors[0].Reason).To(Equal(ReasonInvalidRollout))
			},
			Entry("a template resolving to a non-integer", &aiv1alpha1.Rollout{
				MaxSurge: ptrTo(intstr.FromString("{{ overrides.mode }}")),
			}),
			Entry("a negative integer", &aiv1alpha1.Rollout{
				MaxSurge: ptrTo(intstr.FromInt(-1)),
			}),
			Entry("both zero", &aiv1alpha1.Rollout{
				MaxSurge: ptrTo(intstr.FromInt(0)), MaxUnavailable: ptrTo(intstr.FromInt(0)),
			}),
			Entry("both resolving to zero percent", &aiv1alpha1.Rollout{
				MaxSurge: ptrTo(intstr.FromString("0%")), MaxUnavailable: ptrTo(intstr.FromString("0%")),
			}),
			Entry("a one-sided zero unavailable (the default surge is zero too)", &aiv1alpha1.Rollout{
				MaxUnavailable: ptrTo(intstr.FromInt(0)),
			}),
			Entry("a one-sided zero-percent unavailable", &aiv1alpha1.Rollout{
				MaxUnavailable: ptrTo(intstr.FromString("0%")),
			}),
			Entry("a percentage above 100", &aiv1alpha1.Rollout{
				MaxSurge: ptrTo(intstr.FromString("150%")),
			}),
		)

		It("accepts a one-sided zero surge (the default unavailable is one)", func() {
			tpl := intstr.FromInt(0)
			res := renderRollout(&aiv1alpha1.Rollout{MaxSurge: &tpl})
			Expect(res.Errors).To(BeEmpty())
			Expect(res.Roles[1].Rollout.MaxSurge.IntValue()).To(Equal(0))
		})
	})

	It("parses a literal extendedResources list into a resource map", func() {
		p := renderProfile()
		p.Spec.Roles[1].PodTemplate.Resources = &aiv1alpha1.PodResources{
			GPUPerPod:         ptrTo(intstr.FromInt32(8)),
			ExtendedResources: "rdma/ib_shared_devices=2,example.com/foo=1",
		}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[1].ExtendedResources).To(Equal(map[string]int64{
			rdmaResource:      2,
			"example.com/foo": 1,
		}))
	})

	It("resolves a stringList override into several extended resource pairs", func() {
		p := renderProfile()
		p.Spec.Overrides = append(p.Spec.Overrides, aiv1alpha1.Override{
			Name:    overrideExtendedResources,
			Type:    aiv1alpha1.OverrideTypeStringList,
			Default: &apiextensionsv1.JSON{Raw: []byte(`["rdma/ib_shared_devices=2"]`)},
		})
		p.Spec.Roles[1].PodTemplate.Resources = &aiv1alpha1.PodResources{
			GPUPerPod:         ptrTo(intstr.FromInt32(8)),
			ExtendedResources: extendedResourcesTemplate,
		}
		isvc := renderISVC()
		isvc.Spec.Overrides[overrideExtendedResources] = apiextensionsv1.JSON{
			Raw: []byte(`["rdma/roce_shared_devices=4","example.com/foo=1"]`),
		}
		res := Render(isvc, p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[1].ExtendedResources).To(Equal(map[string]int64{
			"rdma/roce_shared_devices": 4,
			"example.com/foo":          1,
		}))
		// The input profile keeps the template; the render resolves a copy.
		Expect(p.Spec.Roles[1].PodTemplate.Resources.ExtendedResources).To(Equal(extendedResourcesTemplate))
	})

	It("enables host networking on every role that requests the RoCE resource", func() {
		p := renderProfile()
		p.Spec.Overrides = append(p.Spec.Overrides, aiv1alpha1.Override{
			Name:    overrideExtendedResources,
			Type:    aiv1alpha1.OverrideTypeStringList,
			Default: &apiextensionsv1.JSON{Raw: []byte(`[]`)},
		})
		p.Spec.Roles[1].PodTemplate.Resources = &aiv1alpha1.PodResources{
			ExtendedResources: extendedResourcesTemplate,
		}
		decode := p.Spec.Roles[1].DeepCopy()
		decode.Name = decodeRole
		p.Spec.Roles = append(p.Spec.Roles, *decode)

		isvc := renderISVC()
		isvc.Spec.Overrides[overrideExtendedResources] = apiextensionsv1.JSON{
			Raw: []byte(`["rdma/roce_shared_devices=4"]`),
		}
		res := Render(isvc, p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles).To(HaveLen(3))
		// Both GPU roles of the PD separation request RoCE.
		for _, role := range res.Roles[1:] {
			Expect(role.PodTemplate.HostNetwork).To(Equal(ptrTo(true)), "%s requests RoCE", role.Name)
			Expect(role.PodTemplate.DNSPolicy).To(Equal(corev1.DNSClusterFirstWithHostNet), "%s requests RoCE", role.Name)
		}
		// The router requests no extended resource at all.
		Expect(res.Roles[0].PodTemplate.HostNetwork).To(BeNil())
		Expect(res.Roles[0].PodTemplate.DNSPolicy).To(BeEmpty())
	})

	It("leaves host networking alone when the role requests no RoCE", func() {
		p := renderProfile()
		p.Spec.Roles[1].PodTemplate.Resources = &aiv1alpha1.PodResources{
			ExtendedResources: "rdma/ib_shared_devices=2",
		}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[1].ExtendedResources).To(Equal(map[string]int64{rdmaResource: 2}))
		Expect(res.Roles[1].PodTemplate.HostNetwork).To(BeNil())
		Expect(res.Roles[1].PodTemplate.DNSPolicy).To(BeEmpty())
	})

	It("accepts an uppercase name part and a 63-byte name like Kubernetes does", func() {
		p := renderProfile()
		longName := "example.com/" + strings.Repeat("a", 63)
		p.Spec.Roles[1].PodTemplate.Resources = &aiv1alpha1.PodResources{
			ExtendedResources: "rdma/HCA=1," + longName + "=1",
		}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[1].ExtendedResources).To(Equal(map[string]int64{"rdma/HCA": 1, longName: 1}))
	})

	It("adds no extended resource for an empty resolved value", func() {
		p := renderProfile()
		p.Spec.Overrides = append(p.Spec.Overrides, aiv1alpha1.Override{
			Name:    overrideExtendedResources,
			Type:    aiv1alpha1.OverrideTypeStringList,
			Default: &apiextensionsv1.JSON{Raw: []byte(`[]`)},
		})
		p.Spec.Roles[1].PodTemplate.Resources = &aiv1alpha1.PodResources{
			ExtendedResources: extendedResourcesTemplate,
		}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[1].ExtendedResources).To(BeNil())
	})

	It("rejects a variable outside overrides in extendedResources", func() {
		p := renderProfile()
		p.Spec.Roles[1].PodTemplate.Resources = &aiv1alpha1.PodResources{
			ExtendedResources: "{{ model.name }}=2",
		}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonPhaseViolation))
	})

	It("resolves a templated schedulerName from an override", func() {
		p := renderProfile()
		p.Spec.Overrides = append(p.Spec.Overrides, aiv1alpha1.Override{
			Name:    overrideScheduler,
			Type:    aiv1alpha1.OverrideTypeString,
			Default: &apiextensionsv1.JSON{Raw: []byte(`"metax-gpu-scheduler"`)},
		})
		p.Spec.Roles[1].PodTemplate.SchedulerName = "{{ overrides.scheduler }}"
		isvc := renderISVC()
		isvc.Spec.Overrides[overrideScheduler] = apiextensionsv1.JSON{Raw: []byte(`"volcano"`)}
		res := Render(isvc, p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[1].PodTemplate.SchedulerName).To(Equal("volcano"))
	})

	It("rejects a variable outside overrides in schedulerName", func() {
		p := renderProfile()
		p.Spec.Roles[1].PodTemplate.SchedulerName = "{{ profile.vars.launcher }}"
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonPhaseViolation))
	})

	DescribeTable("rejects an invalid extendedResources declaration",
		func(value string) {
			p := renderProfile()
			p.Spec.Roles[1].PodTemplate.Resources = &aiv1alpha1.PodResources{
				ExtendedResources: value,
			}
			res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
			Expect(res.Errors).To(HaveLen(1))
			Expect(res.Errors[0].Reason).To(Equal(ReasonInvalidOverride))
		},
		Entry("missing count", "rdma/ib_shared_devices"),
		Entry("zero count", "rdma/ib_shared_devices=0"),
		Entry("negative count", "rdma/ib_shared_devices=-1"),
		Entry("non-integer count", "rdma/ib_shared_devices=two"),
		Entry("name without a domain prefix", "ib_shared_devices=2"),
		Entry("cpu collision", "cpu=2"),
		Entry("memory collision", "memory=2"),
		Entry("vendor GPU collision", "nvidia.com/gpu=2"),
		Entry("T-Head GPU collision", "alibabacloud.com/ppu=2"),
		Entry("AMD GPU collision", "amd.com/gpu=2"),
		Entry("reserved requests. prefix", "requests.example.com/foo=2"),
		Entry("name part longer than 63 bytes", "example.com/"+strings.Repeat("a", 64)+"=1"),
		Entry("trailing comma leaves an empty pair", "rdma/ib_shared_devices=2,"),
		Entry("a comma-only value is not an empty declaration", ","),
		Entry("duplicate name", "rdma/ib_shared_devices=2,rdma/ib_shared_devices=3"),
	)

	// gpuPrefill marks the prefill role as the GPU role of the fixture profile.
	gpuPrefill := func(p *aiv1alpha1.InferenceRuntimeProfile) {
		p.Spec.Roles[1].PodTemplate.Resources = &aiv1alpha1.PodResources{GPUPerPod: ptrTo(intstr.FromInt32(8))}
	}

	// gpuRuntimes is the resolved runtime map of the fixture when only the GPU
	// role resolved a GPU type.
	gpuRuntimes := func(productLabel, gpuType string) map[string]RoleRuntime {
		return map[string]RoleRuntime{prefillRole: {ProductLabel: productLabel, GPUType: gpuType}}
	}

	It("rejects an extended resource that collides with a catalog GPU resource", func() {
		// The catalog declares the resource a GPU pod requests, so a name equal
		// to it would overwrite the gpuPerPod request in the pod spec
		// (buildPodSpec writes the additional resources last). The fixed vendor
		// list cannot catch a catalog-declared resource outside it.
		p := renderProfile()
		gpuPrefill(p)
		p.Spec.Roles[1].PodTemplate.Resources.ExtendedResources = acmeResource + "=1"
		runtimes := map[string]RoleRuntime{
			prefillRole: {Resource: acmeResource, ProductLabel: "acme.example/gpu.product", GPUType: "ACME9000"},
		}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, runtimes, map[string]bool{acmeResource: true}, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonInvalidOverride))
		Expect(res.Errors[0].Msg).To(ContainSubstring(`"acme.example/gpu"`))
	})

	It("rejects a catalog GPU resource on a CPU-only role", func() {
		// A role without gpuPerPod resolves no GPU type and carries no product-
		// label pin, so requesting a catalog GPU through extendedResources would
		// grant it a device the platform never constrained to a model.
		p := renderProfile()
		p.Spec.Roles[0].PodTemplate.Resources = &aiv1alpha1.PodResources{ExtendedResources: acmeResource + "=1"}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, map[string]bool{acmeResource: true}, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonInvalidOverride))
		Expect(res.Errors[0].Msg).To(ContainSubstring(`"acme.example/gpu"`))
	})

	It("accepts a distinct extended resource on a role with a catalog GPU resource", func() {
		p := renderProfile()
		gpuPrefill(p)
		p.Spec.Roles[1].PodTemplate.Resources.ExtendedResources = rdmaResource + "=2"
		runtimes := map[string]RoleRuntime{
			prefillRole: {Resource: acmeResource, ProductLabel: "acme.example/gpu.product", GPUType: "ACME9000"},
		}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, runtimes, map[string]bool{acmeResource: true}, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[1].ExtendedResources).To(Equal(map[string]int64{rdmaResource: 2}))
	})

	It("rejects a whole-card GPU resource declared on a GPU role without gpuPerPod", func() {
		p := renderProfile()
		p.Spec.Roles[1].PodTemplate.Resources = &aiv1alpha1.PodResources{ExtendedResources: nvidiaResource + "=1"}
		runtimes := map[string]RoleRuntime{
			prefillRole: {Resource: nvidiaResource, ProductLabel: nvidiaProductLabel, GPUType: nvidiaModelH200},
		}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, runtimes, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonInvalidOverride))
		Expect(res.Errors[0].Msg).To(ContainSubstring(nvidiaResource))
	})

	It("pins an extended-resource GPU role to its model", func() {
		p := renderProfile()
		p.Spec.Roles[1].PodTemplate.Resources = &aiv1alpha1.PodResources{
			ExtendedResources: sgpuResource + "=1,metax-tech.com/vcore=50",
		}
		runtimes := map[string]RoleRuntime{
			prefillRole: {Resource: metaxResource, ProductLabel: metaxProductLabel, GPUType: metaxModelC500},
		}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, runtimes, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[1].ExtendedResources).To(Equal(map[string]int64{sgpuResource: 1, "metax-tech.com/vcore": 50}))
		Expect(res.Roles[1].PodTemplate.NodeSelector).To(Equal(map[string]string{metaxProductLabel: metaxModelC500}))
		Expect(res.Roles[0].PodTemplate.NodeSelector).To(BeEmpty(), "the CPU-only router role is not constrained to GPU nodes")
	})

	It("reports ModelSchedulingConflict when an extended-resource GPU role pins another product type", func() {
		p := renderProfile()
		p.Spec.Roles[1].PodTemplate.Resources = &aiv1alpha1.PodResources{ExtendedResources: sgpuResource + "=1"}
		p.Spec.Roles[1].PodTemplate.NodeSelector = map[string]string{metaxProductLabel: metaxModelC900}
		runtimes := map[string]RoleRuntime{
			prefillRole: {Resource: metaxResource, ProductLabel: metaxProductLabel, GPUType: metaxModelC500},
		}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, runtimes, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonModelSchedulingConflict))
		Expect(res.Roles[1].PodTemplate.NodeSelector).To(Equal(map[string]string{metaxProductLabel: metaxModelC900}))
	})

	It("injects the role's gpuType as the product-label nodeSelector on the GPU role only", func() {
		p := renderProfile()
		gpuPrefill(p)
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, gpuRuntimes(metaxProductLabel, metaxModelC500), nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[0].PodTemplate.NodeSelector).To(BeEmpty(), "the CPU-only router role is not constrained to GPU nodes")
		Expect(res.Roles[1].PodTemplate.NodeSelector).To(Equal(map[string]string{metaxProductLabel: metaxModelC500}))
	})

	It("injects the gpuType under the runtime vendor's product label", func() {
		p := renderProfile()
		gpuPrefill(p)
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, gpuRuntimes(nvidiaProductLabel, nvidiaModelH200), nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[1].PodTemplate.NodeSelector).To(Equal(map[string]string{nvidiaProductLabel: nvidiaModelH200}))
	})

	It("injects the gpuType under T-Head's own board-type label", func() {
		p := renderProfile()
		gpuPrefill(p)
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, gpuRuntimes(tHeadProductLabel, tHeadModelM890P), nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[1].PodTemplate.NodeSelector).To(Equal(map[string]string{tHeadProductLabel: tHeadModelM890P}))
	})

	It("reports ModelSchedulingConflict when the role nodeSelector pins another product type", func() {
		p := renderProfile()
		gpuPrefill(p)
		p.Spec.Roles[1].PodTemplate.NodeSelector = map[string]string{metaxProductLabel: metaxModelC900}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, gpuRuntimes(metaxProductLabel, metaxModelC500), nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonModelSchedulingConflict))
		Expect(res.Errors[0].Msg).To(ContainSubstring("contradicts"))
		// The contradictory role is not mutated into an unsatisfiable merge.
		Expect(res.Roles[1].PodTemplate.NodeSelector).To(Equal(map[string]string{metaxProductLabel: metaxModelC900}))
	})

	It("accepts an identical nodeSelector pin and merges the selector", func() {
		p := renderProfile()
		gpuPrefill(p)
		p.Spec.Roles[1].PodTemplate.NodeSelector = map[string]string{nvidiaProductLabel: nvidiaModelH200, "pool": "gpu"}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, gpuRuntimes(nvidiaProductLabel, nvidiaModelH200), nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[1].PodTemplate.NodeSelector).To(Equal(map[string]string{nvidiaProductLabel: nvidiaModelH200, "pool": "gpu"}))
	})

	It("ignores the vendor label pin on a CPU-only role", func() {
		// A role without gpuPerPod runs anywhere and is never constrained to
		// GPU-model nodes (design §3.2: the constraint guards model placement).
		p := renderProfile()
		p.Spec.Roles[0].PodTemplate.NodeSelector = map[string]string{metaxProductLabel: metaxModelC900}
		runtimes := map[string]RoleRuntime{
			prefillRole: {ProductLabel: metaxProductLabel, GPUType: metaxModelC500},
			routerRole:  {ProductLabel: nvidiaProductLabel, GPUType: nvidiaModelH200},
		}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, runtimes, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[0].PodTemplate.NodeSelector).To(Equal(map[string]string{metaxProductLabel: metaxModelC900}))
	})

	It("judges the nodeSelector conflict against the role's own runtime", func() {
		p := renderProfile()
		gpuPrefill(p)
		decode := p.Spec.Roles[1].DeepCopy()
		decode.Name = decodeRole
		p.Spec.Roles = append(p.Spec.Roles, *decode)
		runtimes := map[string]RoleRuntime{
			prefillRole: {ProductLabel: metaxProductLabel, GPUType: metaxModelC500},
			decodeRole:  {ProductLabel: nvidiaProductLabel, GPUType: nvidiaModelH200},
		}
		// A pin equal to the role's own gpuType is consistent…
		p.Spec.Roles[2].PodTemplate.NodeSelector = map[string]string{nvidiaProductLabel: nvidiaModelH200}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, runtimes, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		// …and one naming another product type is the reported conflict, even
		// when it is the gpuType of the prefill role.
		p.Spec.Roles[2].PodTemplate.NodeSelector = map[string]string{nvidiaProductLabel: metaxModelC500}
		res = Render(renderISVC(), p, roleModels(p, renderModel()), nil, runtimes, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonModelSchedulingConflict))
	})

	It("injects nothing for a CPU-only role's runtime", func() {
		// L1 rejects a gpuTypes entry for a CPU-only role; the renderer must
		// still not constrain a role without gpuPerPod.
		p := renderProfile()
		gpuPrefill(p)
		runtimes := map[string]RoleRuntime{
			prefillRole: {ProductLabel: metaxProductLabel, GPUType: metaxModelC500},
			routerRole:  {ProductLabel: nvidiaProductLabel, GPUType: nvidiaModelH200},
		}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, runtimes, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[0].PodTemplate.NodeSelector).To(BeEmpty())
		// The GPU role still gets its runtime constraint.
		Expect(res.Roles[1].PodTemplate.NodeSelector).To(HaveKeyWithValue(metaxProductLabel, metaxModelC500))
	})

	It("renders model variables per role", func() {
		p := renderProfile()
		p.Spec.Roles[0].PodTemplate.Env = []aiv1alpha1.EnvVar{envValue("QUANTIZATION", "{{ model.quantization }}")}
		p.Spec.Roles[1].PodTemplate.Env = []aiv1alpha1.EnvVar{envValue("QUANTIZATION", "{{ model.quantization }}")}
		w4 := renderModel()
		w4.Spec.Quantization = "w4a8"
		w8 := renderModel()

		res := Render(renderISVC(), p, map[string]*aiv1alpha1.ModelVersion{routerRole: w4, prefillRole: w8}, nil, nil, nil, nil)

		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[0].PodTemplate.Env).To(ContainElement(envValue("QUANTIZATION", "w4a8")))
		Expect(res.Roles[1].PodTemplate.Env).To(ContainElement(envValue("QUANTIZATION", "w8a8")))
	})

	It("renders asset data with the single distinct model and rejects a heterogeneous service", func() {
		p := renderProfile()
		mv := renderModel()
		assetData := map[string]map[string]string{bootstrapAsset: {"name": "{{ model.name }}"}}

		res := Render(renderISVC(), p, roleModels(p, mv), assetData, nil, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Assets[bootstrapAsset]["name"]).To(Equal("deepseek-v4-flash"))

		mv.Name = "deepseek-v4-flash-w8a8-v1"
		other := renderModel()
		other.Name = "deepseek-v4-flash-w4a8-v1"
		other.Spec.Version = "w4a8-v1"
		models := map[string]*aiv1alpha1.ModelVersion{routerRole: mv, prefillRole: other}
		res = Render(renderISVC(), p, models, assetData, nil, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonModelAmbiguous))
	})

	It("reports ModelNotAssigned for a role without an entry that references model variables", func() {
		p := renderProfile()
		// The router role references {{ model.name }} and {{ model.path }};
		// with only the prefill entry the renderer must name the missing role.
		res := Render(renderISVC(), p, map[string]*aiv1alpha1.ModelVersion{prefillRole: renderModel()}, nil, nil, nil, nil)
		Expect(res.Errors).NotTo(BeEmpty())
		Expect(res.Errors[0].Reason).To(Equal(ReasonModelNotAssigned))
		Expect(res.Errors[0].Msg).To(ContainSubstring(routerRole))

		// The same role without model references renders: an entry is required
		// only to consume the model.
		p.Spec.Roles[0].PodTemplate.Env = nil
		res = Render(renderISVC(), p, map[string]*aiv1alpha1.ModelVersion{prefillRole: renderModel()}, nil, nil, nil, nil)
		Expect(res.Errors).To(BeEmpty())
	})

	It("sets UsesCredentials from the role's own model", func() {
		p := renderProfile()
		p.Spec.Roles[0].PodTemplate.Env = []aiv1alpha1.EnvVar{envValue("CREDS", "{{ model.credentialsPath }}")}
		p.Spec.Roles[0].PodTemplate.Mounts = nil
		p.Spec.Roles[1].PodTemplate.Env = nil
		s3 := renderModel()
		s3.Spec.Storage = aiv1alpha1.ModelStorage{
			Strategy: aiv1alpha1.StorageStrategyS3,
			S3:       &aiv1alpha1.S3Storage{URI: "s3://bucket/model", CredentialsRef: &aiv1alpha1.S3CredentialsRef{Name: "creds"}},
		}
		host := renderModel()
		host.Spec.Storage = aiv1alpha1.ModelStorage{
			Strategy: aiv1alpha1.StorageStrategyHostPath,
			HostPath: &aiv1alpha1.HostPathStorage{Path: "/models/deepseek-v4-flash"},
		}

		res := Render(renderISVC(), p, map[string]*aiv1alpha1.ModelVersion{routerRole: s3, prefillRole: host}, nil, nil, nil, nil)

		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[0].UsesCredentials).To(BeTrue())
		Expect(res.Roles[1].UsesCredentials).To(BeFalse())
	})

	It("injects the runtime image when the profile leaves it empty", func() {
		p := renderProfile()
		p.Spec.Roles[1].PodTemplate.Image = ""
		runtimes := map[string]RoleRuntime{
			prefillRole: {ProductLabel: metaxProductLabel, GPUType: metaxModelC500, Image: "registry.local/catalog:v2"},
		}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, runtimes, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[1].PodTemplate.Image).To(Equal("registry.local/catalog:v2"))
		// A role without a runtime image keeps its profile image.
		Expect(res.Roles[0].PodTemplate.Image).To(Equal("registry.local/router:v1"))
	})

	It("keeps the explicit image", func() {
		p := renderProfile()
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, gpuRuntimes(metaxProductLabel, metaxModelC500), nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[1].PodTemplate.Image).To(Equal("registry.local/engine:v1"))
	})

	It("defaults replicas to 1 when unset", func() {
		p := renderProfile()
		p.Spec.Roles[0].Workload.Replicas = nil
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[0].Replicas).To(Equal(int64(1)))
	})

	// userPlacement sets the user's value for the replicaPlacement override.
	userPlacement := func(v string) func(*aiv1alpha1.InferenceRuntimeProfile, *aiv1alpha1.InferenceService) {
		return func(_ *aiv1alpha1.InferenceRuntimeProfile, isvc *aiv1alpha1.InferenceService) {
			isvc.Spec.Overrides[overrideReplicaPlacement] = apiextensionsv1.JSON{Raw: []byte(strconv.Quote(v))}
		}
	}
	// dropUserPlacement unsets it, so the profile's default applies.
	dropUserPlacement := func(_ *aiv1alpha1.InferenceRuntimeProfile, isvc *aiv1alpha1.InferenceService) {
		delete(isvc.Spec.Overrides, overrideReplicaPlacement)
	}
	// policyTemplate writes a raw policy template in place of the fixture's.
	policyTemplate := func(tmpl string) func(*aiv1alpha1.InferenceRuntimeProfile, *aiv1alpha1.InferenceService) {
		return func(p *aiv1alpha1.InferenceRuntimeProfile, _ *aiv1alpha1.InferenceService) {
			p.Spec.PodAntiAffinity.Policy = aiv1alpha1.PodAntiAffinityPolicy(tmpl)
		}
	}

	// noError is the wantReason of the entries that render without an error.
	noError := ErrorReason("")

	DescribeTable("resolves the podAntiAffinity policy",
		func(mutate func(*aiv1alpha1.InferenceRuntimeProfile, *aiv1alpha1.InferenceService), wantPolicy string, wantReason ErrorReason) {
			p := renderProfile()
			isvc := renderISVC()
			mutate(p, isvc)
			res := Render(isvc, p, roleModels(p, renderModel()), nil, nil, nil, nil)
			if wantReason == noError {
				Expect(res.Errors).To(BeEmpty())
				Expect(res.PodAntiAffinityPolicy).To(Equal(wantPolicy))
				return
			}
			Expect(res.Errors).To(HaveLen(1))
			Expect(res.Errors[0].Reason).To(Equal(wantReason))
			Expect(res.PodAntiAffinityPolicy).To(BeEmpty(), "a policy that does not resolve is no policy, never a half-resolved one")
		},
		Entry("the user's value wins over the default", userPlacement("preferred"), "preferred", noError),
		Entry("required", userPlacement("required"), "required", noError),
		Entry("none", userPlacement("none"), "none", noError),
		Entry("the profile default applies when the user sets nothing", dropUserPlacement, "preferred", noError),
		Entry("an undeclared policy is required, as it was before the field existed", policyTemplate(""), "required", noError),
		Entry("a literal policy needs no override", policyTemplate("preferred"), "preferred", noError),
		Entry("surrounding whitespace is tolerated", policyTemplate("required\n"), "required", noError),
		Entry("a token outside the three policies is rejected", policyTemplate("{{ overrides.mode }}"), "", ReasonInvalidOverride),
		Entry("an undeclared override is rejected", policyTemplate("{{ overrides.undeclared }}"), "", ReasonUnknownPlaceholder),
		Entry("a namespace outside overrides is rejected", policyTemplate("{{ service.name }}"), "", ReasonPhaseViolation),
	)

	It("reports no policy when the profile declares no podAntiAffinity", func() {
		p := renderProfile()
		p.Spec.PodAntiAffinity = nil
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.PodAntiAffinityPolicy).To(BeEmpty(), "the controller injects only what the profile declares")
	})

	// userNodeSelector sets the user's value for the nodeSelector override.
	userNodeSelector := func(v string) func(*aiv1alpha1.InferenceRuntimeProfile, *aiv1alpha1.InferenceService) {
		return func(_ *aiv1alpha1.InferenceRuntimeProfile, isvc *aiv1alpha1.InferenceService) {
			isvc.Spec.Overrides[overrideNodeSelector] = apiextensionsv1.JSON{Raw: []byte(strconv.Quote(v))}
		}
	}
	// dropUserNodeSelector unsets it, so the profile's empty default applies.
	dropUserNodeSelector := func(_ *aiv1alpha1.InferenceRuntimeProfile, isvc *aiv1alpha1.InferenceService) {
		delete(isvc.Spec.Overrides, overrideNodeSelector)
	}
	// nodeSelectorTemplate writes a raw template in place of the fixture's.
	nodeSelectorTemplate := func(tmpl string) func(*aiv1alpha1.InferenceRuntimeProfile, *aiv1alpha1.InferenceService) {
		return func(p *aiv1alpha1.InferenceRuntimeProfile, _ *aiv1alpha1.InferenceService) {
			p.Spec.NodeSelector = tmpl
		}
	}

	// The GPU role carries the gpuType pin as well, so each entry states the two
	// selectors apart: what the pair adds, and what the resolved runtime adds on
	// top of it.
	DescribeTable("merges the service-level node selector",
		func(mutate func(*aiv1alpha1.InferenceRuntimeProfile, *aiv1alpha1.InferenceService), want map[string]string, wantReason ErrorReason) {
			p := renderProfile()
			isvc := renderISVC()
			gpuPrefill(p)
			mutate(p, isvc)
			res := Render(isvc, p, roleModels(p, renderModel()), nil, gpuRuntimes(metaxProductLabel, metaxModelC500), nil, nil)
			if wantReason != noError {
				Expect(res.Errors).To(HaveLen(1))
				Expect(res.Errors[0].Reason).To(Equal(wantReason))
				return
			}
			Expect(res.Errors).To(BeEmpty())
			router := map[string]string{}
			maps.Copy(router, want)
			gpu := map[string]string{metaxProductLabel: metaxModelC500}
			maps.Copy(gpu, want)
			// One selector covers the service: the CPU-only router is pinned to
			// the same nodes as the GPU roles.
			Expect(res.Roles[0].PodTemplate.NodeSelector).To(Equal(router))
			Expect(res.Roles[1].PodTemplate.NodeSelector).To(Equal(gpu))
		},
		Entry("the user's pair reaches every role", userNodeSelector("node-pool=inference"), map[string]string{nodePoolLabel: nodePoolValue}, noError),
		Entry("the empty default adds no selector", dropUserNodeSelector, nil, noError),
		Entry("an empty user value adds no selector", userNodeSelector(""), nil, noError),
		Entry("surrounding whitespace is tolerated", userNodeSelector(" node-pool=inference "), map[string]string{nodePoolLabel: nodePoolValue}, noError),
		Entry("a literal pair needs no override", nodeSelectorTemplate("node-pool=inference"), map[string]string{nodePoolLabel: nodePoolValue}, noError),
		Entry("a pair repeating the model pin is consistent", userNodeSelector(metaxProductLabel+"="+metaxModelC500), map[string]string{metaxProductLabel: metaxModelC500}, noError),
		Entry("an empty literal adds no selector", nodeSelectorTemplate(""), nil, noError),
		Entry("a key without a value is rejected", userNodeSelector("node-pool"), nil, ReasonInvalidOverride),
		Entry("a missing value is rejected", userNodeSelector("node-pool="), nil, ReasonInvalidOverride),
		Entry("a missing key is rejected", userNodeSelector("=inference"), nil, ReasonInvalidOverride),
		Entry("a value that is not a label value is rejected", userNodeSelector("node-pool=in ference"), nil, ReasonInvalidOverride),
		Entry("a key that is not a label key is rejected", userNodeSelector("node pool=inference"), nil, ReasonInvalidOverride),
		Entry("an item without a value is rejected", userNodeSelector("node-pool=inference,gpu"), nil, ReasonInvalidOverride),
		Entry("a template resolving to a bare key is rejected", nodeSelectorTemplate("{{ overrides.mode }}"), nil, ReasonInvalidOverride),
		Entry("a namespace outside overrides is rejected", nodeSelectorTemplate("{{ service.name }}"), nil, ReasonPhaseViolation),
		Entry("an undeclared override is rejected", nodeSelectorTemplate("{{ overrides.undeclared }}"), nil, ReasonUnknownPlaceholder),
		Entry("a pair contradicting the resolved gpuType is reported", userNodeSelector(metaxProductLabel+"="+metaxModelC550), nil, ReasonModelSchedulingConflict),
	)

	// stringListNodeSelector declares the fixture's nodeSelector override as a
	// stringList and sets the user's value to the given JSON array.
	stringListNodeSelector := func(p *aiv1alpha1.InferenceRuntimeProfile, isvc *aiv1alpha1.InferenceService, value string) {
		for i := range p.Spec.Overrides {
			if p.Spec.Overrides[i].Name == overrideNodeSelector {
				p.Spec.Overrides[i].Type = aiv1alpha1.OverrideTypeStringList
				p.Spec.Overrides[i].Default = &apiextensionsv1.JSON{Raw: []byte(`[]`)}
			}
		}
		isvc.Spec.Overrides[overrideNodeSelector] = apiextensionsv1.JSON{Raw: []byte(value)}
	}

	It("renders a stringList nodeSelector as a required nodeAffinity In term", func() {
		p := renderProfile()
		gpuPrefill(p)
		isvc := renderISVC()
		stringListNodeSelector(p, isvc, `["kubernetes.io/hostname=worker-a","kubernetes.io/hostname=worker-b"]`)
		res := Render(isvc, p, roleModels(p, renderModel()), nil, gpuRuntimes(metaxProductLabel, metaxModelC500), nil, nil)
		Expect(res.Errors).To(BeEmpty())
		want := []NodeAffinityRequirement{{Label: hostnameLabel, Values: []string{"worker-a", "worker-b"}}}
		Expect(res.Roles[0].NodeAffinityRequirements).To(Equal(want))
		Expect(res.Roles[1].NodeAffinityRequirements).To(Equal(want))
		Expect(res.Roles[0].PodTemplate.NodeSelector).To(BeEmpty(), "several values cannot be a nodeSelector entry")
		Expect(res.Roles[1].PodTemplate.NodeSelector).To(Equal(map[string]string{metaxProductLabel: metaxModelC500}))
	})

	It("lets a role's stringList node selector win a shared key", func() {
		p := renderProfile()
		gpuPrefill(p)
		p.Spec.NodeSelector = "kubernetes.io/hostname=worker-a,kubernetes.io/hostname=worker-b"
		p.Spec.Roles[1].NodeSelector = "{{ overrides.nodeSelector }}"
		isvc := renderISVC()
		stringListNodeSelector(p, isvc, `["kubernetes.io/hostname=worker-c"]`)
		res := Render(isvc, p, roleModels(p, renderModel()), nil, gpuRuntimes(metaxProductLabel, metaxModelC500), nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[0].NodeAffinityRequirements).To(Equal([]NodeAffinityRequirement{{Label: hostnameLabel, Values: []string{"worker-a", "worker-b"}}}))
		Expect(res.Roles[0].PodTemplate.NodeSelector).To(BeEmpty())
		Expect(res.Roles[1].NodeAffinityRequirements).To(BeEmpty(), "the role replaces the key with a single value")
		Expect(res.Roles[1].PodTemplate.NodeSelector).To(Equal(map[string]string{hostnameLabel: "worker-c", metaxProductLabel: metaxModelC500}))
	})

	It("drops a podTemplate entry shadowed by a multi-value selection", func() {
		p := renderProfile()
		gpuPrefill(p)
		p.Spec.Roles[1].PodTemplate.NodeSelector = map[string]string{nodePoolLabel: "cpu"}
		isvc := renderISVC()
		stringListNodeSelector(p, isvc, `["node-pool=gpu-a","node-pool=gpu-b"]`)
		res := Render(isvc, p, roleModels(p, renderModel()), nil, gpuRuntimes(metaxProductLabel, metaxModelC500), nil, nil)
		Expect(res.Errors).To(BeEmpty())
		// The fixed equality would AND with the In term and match no node.
		Expect(res.Roles[1].PodTemplate.NodeSelector).To(Equal(map[string]string{metaxProductLabel: metaxModelC500}))
		Expect(res.Roles[1].NodeAffinityRequirements).To(Equal([]NodeAffinityRequirement{{Label: nodePoolLabel, Values: []string{"gpu-a", "gpu-b"}}}))
	})

	It("keeps the gpuType pin when a multi-value selection covers the product label", func() {
		p := renderProfile()
		gpuPrefill(p)
		isvc := renderISVC()
		stringListNodeSelector(p, isvc, `["`+metaxProductLabel+`=`+metaxModelC500+`","`+metaxProductLabel+`=`+metaxModelC550+`"]`)
		res := Render(isvc, p, roleModels(p, renderModel()), nil, gpuRuntimes(metaxProductLabel, metaxModelC500), nil, nil)
		Expect(res.Errors).To(BeEmpty())
		// Dropping the pin would let the role land on the other selected model.
		Expect(res.Roles[1].PodTemplate.NodeSelector).To(Equal(map[string]string{metaxProductLabel: metaxModelC500}))
		Expect(res.Roles[1].NodeAffinityRequirements).To(Equal([]NodeAffinityRequirement{{Label: metaxProductLabel, Values: []string{metaxModelC500, metaxModelC550}}}))
	})

	It("keeps the gpuType pin on an extended-resource GPU role under a multi-value selection", func() {
		p := renderProfile()
		p.Spec.Roles[1].PodTemplate.Resources = &aiv1alpha1.PodResources{ExtendedResources: sgpuResource + "=1"}
		isvc := renderISVC()
		stringListNodeSelector(p, isvc, `["`+metaxProductLabel+`=`+metaxModelC500+`","`+metaxProductLabel+`=`+metaxModelC550+`"]`)
		runtimes := map[string]RoleRuntime{
			prefillRole: {Resource: metaxResource, ProductLabel: metaxProductLabel, GPUType: metaxModelC500},
		}
		res := Render(isvc, p, roleModels(p, renderModel()), nil, runtimes, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[1].PodTemplate.NodeSelector).To(Equal(map[string]string{metaxProductLabel: metaxModelC500}))
	})

	It("reports a multi-value product-label selection that excludes the gpuType", func() {
		p := renderProfile()
		gpuPrefill(p)
		isvc := renderISVC()
		stringListNodeSelector(p, isvc, `["`+metaxProductLabel+`=`+metaxModelC550+`","`+metaxProductLabel+`=`+metaxModelC900+`"]`)
		res := Render(isvc, p, roleModels(p, renderModel()), nil, gpuRuntimes(metaxProductLabel, metaxModelC500), nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonModelSchedulingConflict))
	})

	It("merges no selector when the profile declares no nodeSelector", func() {
		p := renderProfile()
		gpuPrefill(p)
		p.Spec.NodeSelector = ""
		isvc := renderISVC()
		isvc.Spec.Overrides[overrideNodeSelector] = apiextensionsv1.JSON{Raw: []byte(`"node-pool=inference"`)}
		res := Render(isvc, p, roleModels(p, renderModel()), nil, gpuRuntimes(metaxProductLabel, metaxModelC500), nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(res.Roles[0].PodTemplate.NodeSelector).To(BeEmpty(), "a profile that declares no nodeSelector merges nothing, whatever the user sets")
		Expect(res.Roles[1].PodTemplate.NodeSelector).To(Equal(map[string]string{metaxProductLabel: metaxModelC500}))
	})

	// The service-level selector is the fixture's templated pair, so every
	// entry states the role's own contribution against what the role would
	// carry without it: the service pair, plus the gpuType pin on the GPU role.
	DescribeTable("merges a role's own node selector",
		func(rolePair string, wantPrefill map[string]string, wantReason ErrorReason) {
			p := renderProfile()
			gpuPrefill(p)
			p.Spec.NodeSelector = "node-pool=inference"
			p.Spec.Roles[1].NodeSelector = rolePair
			res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, gpuRuntimes(metaxProductLabel, metaxModelC500), nil, nil)
			if wantReason != noError {
				Expect(res.Errors).To(HaveLen(1))
				Expect(res.Errors[0].Reason).To(Equal(wantReason))
				return
			}
			Expect(res.Errors).To(BeEmpty())
			Expect(res.Roles[0].PodTemplate.NodeSelector).To(Equal(map[string]string{nodePoolLabel: nodePoolValue}), "a role's selector applies to that role alone")
			Expect(res.Roles[1].PodTemplate.NodeSelector).To(Equal(wantPrefill))
		},
		Entry("a role's pair merges with the service-level one", "gpu-pool=decode", map[string]string{nodePoolLabel: nodePoolValue, "gpu-pool": "decode", metaxProductLabel: metaxModelC500}, noError),
		Entry("a role's pair wins a shared key", "node-pool=decode", map[string]string{nodePoolLabel: "decode", metaxProductLabel: metaxModelC500}, noError),
		Entry("an empty role pair adds nothing", "", map[string]string{nodePoolLabel: nodePoolValue, metaxProductLabel: metaxModelC500}, noError),
		Entry("a role's pair repeating the gpuType pin is consistent", metaxProductLabel+"="+metaxModelC500, map[string]string{nodePoolLabel: nodePoolValue, metaxProductLabel: metaxModelC500}, noError),
		Entry("a role's pair contradicting the resolved gpuType is reported", metaxProductLabel+"="+metaxModelC550, nil, ReasonModelSchedulingConflict),
		Entry("a role's bare key is rejected", "{{ overrides.mode }}", nil, ReasonInvalidOverride),
		Entry("a role's template outside overrides is rejected", "{{ service.name }}", nil, ReasonPhaseViolation),
	)

	It("names the role in a role-level node selector error", func() {
		p := renderProfile()
		p.Spec.Roles[1].NodeSelector = "{{ overrides.mode }}"
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Msg).To(ContainSubstring(`role "prefill" nodeSelector`))
	})

	It("fails with UnknownPlaceholder for unknown variables", func() {
		p := renderProfile()
		p.Spec.Roles[0].PodTemplate.Env = append(p.Spec.Roles[0].PodTemplate.Env, envValue("BAD", "{{ bogus.x }}"))
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonUnknownPlaceholder))
	})

	It("fails with PhaseViolation for role-level variables in asset data", func() {
		p := renderProfile()
		p.Spec.Assets[0].ConfigMapRef = &aiv1alpha1.AssetConfigMapRef{Name: "cm-bootstrap"}
		res := Render(renderISVC(), p, roleModels(p, renderModel()), map[string]map[string]string{bootstrapAsset: {"script": "{{ role.group.size }}"}}, nil, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonPhaseViolation))
	})

	It("reports asset errors in deterministic key order", func() {
		// The asset data map iterates in unspecified order; the rendered
		// condition reason is Errors[0], so rendering must sort the keys.
		res := Render(renderISVC(), renderProfile(), roleModels(renderProfile(), renderModel()), map[string]map[string]string{
			bootstrapAsset: {
				"z": "{{ overrides.undeclared }}",
				"a": "{{ role.group.size }}",
			},
		}, nil, nil, nil)
		Expect(res.Errors).To(HaveLen(2))
		Expect(res.Errors[0].Reason).To(Equal(ReasonPhaseViolation)) // key "a" renders first
		Expect(res.Errors[1].Reason).To(Equal(ReasonUnknownPlaceholder))
	})

	It("fails with PhaseViolation for non-override variables in workload structure", func() {
		p := renderProfile()
		p.Spec.Roles[0].Workload.Replicas = ptrTo(intstr.FromString("{{ model.name }}"))
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonPhaseViolation))
	})

	It("fails with ModelNotMounted when a role references model.path without a mount", func() {
		p := renderProfile()
		p.Spec.Roles[0].PodTemplate.Mounts = nil
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonModelNotMounted))
	})

	It("fails with InvalidOverride when replicas do not resolve to an integer", func() {
		p := renderProfile()
		p.Spec.Roles[0].Workload.Replicas = ptrTo(intstr.FromString("{{ overrides.mode }}"))
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonInvalidOverride))
	})

	It("rejects replicas beyond the Kubernetes int32 range", func() {
		p := renderProfile()
		p.Spec.Roles[0].Workload.Replicas = ptrTo(intstr.FromString("2147483648"))
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonInvalidOverride))
		Expect(res.Errors[0].Msg).To(ContainSubstring("int32"))
	})

	It("rejects a group size beyond the Kubernetes int32 range", func() {
		p := renderProfile()
		p.Spec.Roles[1].Workload.Group.Size = intstr.FromString("-2147483649")
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonInvalidOverride))
		Expect(res.Errors[0].Msg).To(ContainSubstring("int32"))
	})

	It("fails with UnknownPlaceholder for role.group.size in a Deployment role", func() {
		p := renderProfile()
		p.Spec.Roles[0].PodTemplate.Env = append(p.Spec.Roles[0].PodTemplate.Env, envValue("BAD", "{{ role.group.size }}"))
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonUnknownPlaceholder))
	})

	It("does not mutate the input profile", func() {
		p := renderProfile()
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(BeEmpty())
		Expect(p.Spec.Roles[0].PodTemplate.Env[0].Value).To(Equal(stringPtr("{{ profile.vars.launcher }}")))
		Expect(p.Spec.Roles[1].PodTemplate.Env[0].Value).To(Equal(stringPtr("{{ role.group.size }}")))
	})

	It("fails with UnknownPlaceholder for overrides variables with extra segments", func() {
		p := renderProfile()
		p.Spec.Roles[0].PodTemplate.Env = append(p.Spec.Roles[0].PodTemplate.Env, envValue("BAD", "{{ overrides.prefillReplicas.extra }}"))
		res := Render(renderISVC(), p, roleModels(p, renderModel()), nil, nil, nil, nil)
		Expect(res.Errors).To(HaveLen(1))
		Expect(res.Errors[0].Reason).To(Equal(ReasonUnknownPlaceholder))
	})

	Context("user env", func() {
		It("rejects an env entry naming an unknown role", func() {
			isvc := renderISVC()
			isvc.Spec.Env = []aiv1alpha1.UserEnvVar{{Name: "A", Value: "1", Roles: []string{decodeRole}}}

			res := Render(isvc, renderProfile(), roleModels(renderProfile(), renderModel()), nil, nil, nil, nil)
			Expect(res.Errors).To(HaveLen(1))
			Expect(res.Errors[0].Reason).To(Equal(ReasonUnknownEnvRole))
			Expect(res.Errors[0].Msg).To(ContainSubstring("decode"))
		})

		It("applies env only to the listed roles", func() {
			isvc := renderISVC()
			isvc.Spec.Env = []aiv1alpha1.UserEnvVar{
				{Name: "A", Value: "prefill-value", Roles: []string{prefillRole}},
				{Name: "A", Value: "router-value", Roles: []string{routerRole}},
			}

			res := Render(isvc, renderProfile(), roleModels(renderProfile(), renderModel()), nil, nil, nil, nil)
			Expect(res.Errors).To(BeEmpty())
			Expect(envOf(res.Roles[1].PodTemplate.Env, "A")).To(Equal("prefill-value"))
			Expect(envOf(res.Roles[0].PodTemplate.Env, "A")).To(Equal("router-value"))
		})

		It("replaces a profile env value in place and appends new names sorted", func() {
			p := renderProfile()
			p.Spec.Roles[1].PodTemplate.Env = append(p.Spec.Roles[1].PodTemplate.Env, envValue("NCCL_IB_HCA", "mlx5_1"))
			isvc := renderISVC()
			isvc.Spec.Env = []aiv1alpha1.UserEnvVar{
				{Name: "Z_LAST", Value: "z", Roles: []string{prefillRole}},
				{Name: "NCCL_IB_HCA", Value: "mlx5_3", Roles: []string{prefillRole}},
				{Name: "A_FIRST", Value: "a", Roles: []string{prefillRole}},
			}

			res := Render(isvc, p, roleModels(p, renderModel()), nil, nil, nil, nil)
			Expect(res.Errors).To(BeEmpty())

			env := res.Roles[1].PodTemplate.Env
			Expect(names(env)).To(ContainElement("NCCL_IB_HCA"))
			Expect(countName(env, "NCCL_IB_HCA")).To(Equal(1))
			Expect(envOf(env, "NCCL_IB_HCA")).To(Equal("mlx5_3"))
			Expect(names(env)[len(env)-2:]).To(Equal([]string{"A_FIRST", "Z_LAST"}))
		})
	})
})

var _ = Describe("routeVars", func() {
	It("reports an unpublished route and the defaults when spec.route is unset", func() {
		vars := routeVars(nil)
		Expect(vars).To(HaveLen(4))
		Expect(vars).To(HaveKeyWithValue("publish", "false"))
		Expect(vars).To(HaveKeyWithValue("modelName", ""))
		Expect(vars).To(HaveKeyWithValue("timeoutSeconds", "0"))
		Expect(vars).To(HaveKeyWithValue("idleTimeoutSeconds", "300"))
	})

	It("defaults the timeouts of a route that declares none", func() {
		// 0 disables the total-duration cap; the idle cap keeps its 300s default.
		vars := routeVars(&aiv1alpha1.RouteSpec{AIGatewayRouter: aiv1alpha1.AIGatewayRouterPublic, ModelName: "flash"})
		Expect(vars).To(HaveLen(4))
		Expect(vars).To(HaveKeyWithValue("publish", "true"))
		Expect(vars).To(HaveKeyWithValue("modelName", "flash"))
		Expect(vars).To(HaveKeyWithValue("timeoutSeconds", "0"))
		Expect(vars).To(HaveKeyWithValue("idleTimeoutSeconds", "300"))
	})

	It("renders the declared route values", func() {
		route := &aiv1alpha1.RouteSpec{
			AIGatewayRouter:    aiv1alpha1.AIGatewayRouterPrivate,
			ModelName:          "qwen38-27b",
			TimeoutSeconds:     ptrTo(int64(3600)),
			IdleTimeoutSeconds: ptrTo(int64(120)),
		}
		vars := routeVars(route)
		Expect(vars).To(HaveLen(4))
		Expect(vars).To(HaveKeyWithValue("publish", "true"))
		Expect(vars).To(HaveKeyWithValue("modelName", "qwen38-27b"))
		Expect(vars).To(HaveKeyWithValue("timeoutSeconds", "3600"))
		Expect(vars).To(HaveKeyWithValue("idleTimeoutSeconds", "120"))
	})
})
