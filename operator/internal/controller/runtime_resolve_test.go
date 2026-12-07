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
	"errors"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"
	"github.com/suanova/cubestack/internal/renderer"
)

// The runtime resolution fixtures: a platform catalog with metax and nvidia
// builds, and profiles for the PD, single-GPU, custom and all-CPU shapes.
const (
	runtimeGPUTypeMetax   = "MXC550"
	runtimeGPUTypeMetaxPL = "MXC550-PL"
	runtimeGPUTypeNvidia  = "H200"
	runtimeGPUTypeAlt     = "MXC900"
	runtimeGPUTypeUnknown = "B200"

	runtimeEngine       = "sglang"
	runtimeEngineCustom = "custom"
	runtimeVersion      = "0.5.14"

	runtimeMainBuildID    = "sglang-0.5.14-maca"
	runtimeMainImage      = "registry.example/sglang:0.5.14-maca"
	runtimeNvidiaImage    = "registry.example/sglang:0.5.14-nvidia"
	runtimeCustomImage    = "registry.example/custom:1"
	runtimeCustomSource   = "custom-entrypoint"
	runtimeRouterImage    = "registry.example/router:stable"
	runtimeEngineVLLM     = "vllm"
	runtimeEntrypointSlot = "entrypoint"
	runtimeEntrypointCM   = "sglang-0.5.14-entrypoint"

	runtimePrefillRole = "prefill"
	runtimeDecodeRole  = "decode"
	runtimeRouterRole  = "router"
	runtimeWorkerRole  = "worker"
	runtimeWorkerA     = "worker-a"
	runtimeWorkerB     = "worker-b"
	runtimeServerRole  = "server"

	runtimeTestNamespace = "default"
)

const runtimeCatalogYAML = `
builds:
  sglang-0.5.14-maca:
    engine: sglang
    version: "0.5.14"
    image: registry.example/sglang:0.5.14-maca
    kvInteropGroup: metax-maca-3.8
    entrypoints:
      entrypoint: sglang-0.5.14-entrypoint
      prefill: sglang-0.5.14-prefill
      decode: sglang-0.5.14-decode
      router: sglang-0.5.14-router
  sglang-0.5.12-maca:
    engine: sglang
    version: "0.5.12-h3-patch"
    image: registry.example/sglang:0.5.12-maca
    kvInteropGroup: metax-maca-3.8
    entrypoints:
      entrypoint: sglang-0.5.12-entrypoint
      prefill: sglang-0.5.12-prefill
      decode: sglang-0.5.12-decode
      router: sglang-0.5.12-router
  sglang-0.5.14-nvidia:
    engine: sglang
    version: "0.5.14"
    image: registry.example/sglang:0.5.14-nvidia
    kvInteropGroup: nvidia-cuda-12.8
    entrypoints:
      entrypoint: sglang-0.5.14-nvidia-entrypoint
      prefill: sglang-0.5.14-nvidia-prefill
      decode: sglang-0.5.14-nvidia-decode
      router: sglang-0.5.14-nvidia-router
gpuTypes:
- pattern: "MXC5*"
  vendor: metax
  engines:
    sglang:
      default: "0.5.14"
      versions:
        "0.5.14": sglang-0.5.14-maca
        "0.5.12-h3-patch": sglang-0.5.12-maca
- pattern: "MXC550-PL"
  vendor: metax
  engines:
    sglang:
      versions:
        "0.5.14": sglang-0.5.14-maca
- pattern: "H200"
  vendor: nvidia
  engines:
    sglang:
      versions:
        "0.5.14": sglang-0.5.14-nvidia
`

func mustGPUCatalog(raw string) *gpuCatalog {
	catalog, err := parseGPUCatalog(map[string]string{gpuCatalogKey: raw})
	if err != nil {
		panic(err)
	}
	return catalog
}

var runtimeCatalog = mustGPUCatalog(runtimeCatalogYAML)

// vendorOnlyCatalog carries a vendor but no engine builds: a fully explicit
// role or a custom engine must resolve against it without an engine lookup.
func vendorOnlyCatalog() *gpuCatalog {
	return &gpuCatalog{GPUTypes: []gpuCatalogType{{
		Pattern: runtimeGPUTypeMetaxPL,
		Vendor:  aiv1alpha1.AcceleratorVendorMetax,
	}}}
}

// interopCatalog is a cross-vendor catalog whose two builds share the same
// entrypoint slots and the given kvInteropGroup ("" for none).
func interopCatalog(kvInteropGroup string) *gpuCatalog {
	build := func(image string) gpuCatalogBuild {
		return gpuCatalogBuild{
			Engine:         runtimeEngine,
			Version:        runtimeVersion,
			Image:          image,
			KVInteropGroup: kvInteropGroup,
			Entrypoints: map[string]string{
				runtimeEntrypointSlot: "shared-entrypoint",
				runtimePrefillRole:    "shared-prefill",
				runtimeDecodeRole:     "shared-decode",
				runtimeRouterRole:     "shared-router",
			},
		}
	}
	return &gpuCatalog{
		Builds: map[string]gpuCatalogBuild{
			"sglang-metax":  build("registry.example/sglang:metax"),
			"sglang-nvidia": build(runtimeNvidiaImage),
		},
		GPUTypes: []gpuCatalogType{
			{
				Pattern: runtimeGPUTypeMetax,
				Vendor:  aiv1alpha1.AcceleratorVendorMetax,
				Engines: map[string]gpuCatalogEngine{runtimeEngine: {
					Versions: map[string]string{runtimeVersion: "sglang-metax"},
				}},
			},
			{
				Pattern: runtimeGPUTypeNvidia,
				Vendor:  aiv1alpha1.AcceleratorVendorNvidia,
				Engines: map[string]gpuCatalogEngine{runtimeEngine: {
					Versions: map[string]string{runtimeVersion: "sglang-nvidia"},
				}},
			},
		},
	}
}

// dualBuildCatalog maps two metax GPU types to two builds with identical
// entrypoint slots, so only the build version line and image differ. The first
// build is always the main line (runtimeVersion).
func dualBuildCatalog(secondVersion string) *gpuCatalog {
	entrypoints := map[string]string{
		runtimeEntrypointSlot: "shared-entrypoint",
		runtimePrefillRole:    "shared-prefill",
		runtimeDecodeRole:     "shared-decode",
		runtimeRouterRole:     "shared-router",
	}
	return &gpuCatalog{
		Builds: map[string]gpuCatalogBuild{
			"build-a": {
				Engine:         runtimeEngine,
				Version:        runtimeVersion,
				Image:          "registry.example/sglang:a",
				KVInteropGroup: "metax-maca-3.8",
				Entrypoints:    entrypoints,
			},
			"build-b": {
				Engine:         runtimeEngine,
				Version:        secondVersion,
				Image:          "registry.example/sglang:b",
				KVInteropGroup: "metax-maca-3.8",
				Entrypoints:    entrypoints,
			},
		},
		GPUTypes: []gpuCatalogType{
			{
				Pattern: runtimeGPUTypeMetax,
				Vendor:  aiv1alpha1.AcceleratorVendorMetax,
				Engines: map[string]gpuCatalogEngine{runtimeEngine: {
					Versions: map[string]string{runtimeVersion: "build-a"},
				}},
			},
			{
				Pattern: runtimeGPUTypeAlt,
				Vendor:  aiv1alpha1.AcceleratorVendorMetax,
				Engines: map[string]gpuCatalogEngine{runtimeEngine: {
					Versions: map[string]string{secondVersion: "build-b"},
				}},
			},
		},
	}
}

func danglingBuildCatalog() *gpuCatalog {
	return &gpuCatalog{
		Builds: map[string]gpuCatalogBuild{},
		GPUTypes: []gpuCatalogType{{
			Pattern: runtimeGPUTypeMetaxPL,
			Vendor:  aiv1alpha1.AcceleratorVendorMetax,
			Engines: map[string]gpuCatalogEngine{runtimeEngine: {
				Versions: map[string]string{runtimeVersion: "sglang-missing"},
			}},
		}},
	}
}

func runtimeTestISVC(gpuTypes map[string]string) *aiv1alpha1.InferenceService {
	return &aiv1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: runtimeTestNamespace},
		Spec:       aiv1alpha1.InferenceServiceSpec{GpuTypes: gpuTypes},
	}
}

func runtimeTestProfile(name, engine, version string, assets []aiv1alpha1.Asset, roles ...aiv1alpha1.Role) *aiv1alpha1.InferenceRuntimeProfile {
	return &aiv1alpha1.InferenceRuntimeProfile{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: aiv1alpha1.InferenceRuntimeProfileSpec{
			Engine: aiv1alpha1.Engine{Name: engine, Version: version},
			Assets: assets,
			Roles:  roles,
		},
	}
}

func testGPURole(name, image string) aiv1alpha1.Role {
	perPod := intstr.FromInt(8)
	return aiv1alpha1.Role{
		Name: name,
		PodTemplate: aiv1alpha1.PodTemplate{
			Image:     image,
			Resources: &aiv1alpha1.PodResources{GPUPerPod: &perPod},
		},
	}
}

func testCPURole(name, image string) aiv1alpha1.Role {
	return aiv1alpha1.Role{Name: name, PodTemplate: aiv1alpha1.PodTemplate{Image: image}}
}

func testSlotAsset(name string) aiv1alpha1.Asset {
	return aiv1alpha1.Asset{Name: name, Mount: &aiv1alpha1.AssetMount{Path: "/scripts/" + name}}
}

func testExplicitAsset(name, source string) aiv1alpha1.Asset {
	return aiv1alpha1.Asset{
		Name:         name,
		ConfigMapRef: &aiv1alpha1.AssetConfigMapRef{Name: source},
		Mount:        &aiv1alpha1.AssetMount{Path: "/scripts/" + name},
	}
}

func testPDAssets() []aiv1alpha1.Asset {
	return []aiv1alpha1.Asset{
		testSlotAsset(runtimeEntrypointSlot),
		testSlotAsset(runtimePrefillRole),
		testSlotAsset(runtimeDecodeRole),
		testSlotAsset(runtimeRouterRole),
	}
}

// testExplicitPDAssets declares every PD slot against the main metax build.
func testExplicitPDAssets() []aiv1alpha1.Asset {
	return []aiv1alpha1.Asset{
		testExplicitAsset(runtimeEntrypointSlot, runtimeEntrypointCM),
		testExplicitAsset(runtimePrefillRole, "sglang-0.5.14-prefill"),
		testExplicitAsset(runtimeDecodeRole, "sglang-0.5.14-decode"),
		testExplicitAsset(runtimeRouterRole, "sglang-0.5.14-router"),
	}
}

func testPDProfile(assets []aiv1alpha1.Asset, routerImage string) *aiv1alpha1.InferenceRuntimeProfile {
	return runtimeTestProfile("sglang-pd", runtimeEngine, "", assets,
		testGPURole(runtimePrefillRole, ""),
		testGPURole(runtimeDecodeRole, ""),
		testCPURole(runtimeRouterRole, routerImage))
}

func testSingleGPUProfile(image string, assets []aiv1alpha1.Asset) *aiv1alpha1.InferenceRuntimeProfile {
	return runtimeTestProfile("sglang-single", runtimeEngine, "", assets, testGPURole(runtimeWorkerRole, image))
}

func testCustomProfile(image string) *aiv1alpha1.InferenceRuntimeProfile {
	return runtimeTestProfile("sglang-custom", runtimeEngineCustom, "", []aiv1alpha1.Asset{
		testExplicitAsset(runtimeEntrypointSlot, runtimeCustomSource),
	}, testGPURole(runtimeWorkerRole, image))
}

func testCPUProfile(image string, assets []aiv1alpha1.Asset) *aiv1alpha1.InferenceRuntimeProfile {
	return runtimeTestProfile("cpu-profile", runtimeEngine, "", assets, testCPURole(runtimeServerRole, image))
}

var _ = Describe("runtime resolution", func() {
	type runtimeCase struct {
		isvc       *aiv1alpha1.InferenceService
		profile    *aiv1alpha1.InferenceRuntimeProfile
		catalog    *gpuCatalog
		catalogErr error
	}

	DescribeTable("reports the first failure reason",
		func(tc runtimeCase, wantReason, wantMessage string) {
			rr := resolveRuntimes(tc.isvc, tc.profile, tc.catalog, tc.catalogErr)

			Expect(rr.reason).To(Equal(wantReason))
			if wantReason == "" {
				Expect(rr.failures).To(BeEmpty())
				return
			}
			Expect(rr.failures).NotTo(BeEmpty())
			if wantMessage != "" {
				Expect(strings.Join(rr.failures, "\n")).To(ContainSubstring(wantMessage))
			}
		},
		Entry("missing a GPU role key",
			runtimeCase{
				isvc:    runtimeTestISVC(map[string]string{runtimePrefillRole: runtimeGPUTypeMetax}),
				profile: testPDProfile(testPDAssets(), ""),
				catalog: runtimeCatalog,
			},
			reasonGPUTypeMismatch, "missing roles: "+runtimeDecodeRole),
		Entry("extra CPU-role key",
			runtimeCase{
				isvc: runtimeTestISVC(map[string]string{
					runtimePrefillRole: runtimeGPUTypeMetax,
					runtimeDecodeRole:  runtimeGPUTypeMetax,
					runtimeRouterRole:  runtimeGPUTypeMetax,
				}),
				profile: testPDProfile(testPDAssets(), ""),
				catalog: runtimeCatalog,
			},
			reasonGPUTypeMismatch, "unexpected roles: "+runtimeRouterRole),
		Entry("glob value",
			runtimeCase{
				isvc: runtimeTestISVC(map[string]string{
					runtimePrefillRole: "MXC5*",
					runtimeDecodeRole:  runtimeGPUTypeMetax,
				}),
				profile: testPDProfile(testPDAssets(), ""),
				catalog: runtimeCatalog,
			},
			reasonGPUTypeInvalid, "wildcard characters are not allowed"),
		Entry("empty value",
			runtimeCase{
				isvc: runtimeTestISVC(map[string]string{
					runtimePrefillRole: "",
					runtimeDecodeRole:  runtimeGPUTypeMetax,
				}),
				profile: testPDProfile(testPDAssets(), ""),
				catalog: runtimeCatalog,
			},
			reasonGPUTypeInvalid, "is empty"),
		Entry("unknown product type",
			runtimeCase{
				isvc: runtimeTestISVC(map[string]string{
					runtimePrefillRole: runtimeGPUTypeMetax,
					runtimeDecodeRole:  runtimeGPUTypeUnknown,
				}),
				profile: testPDProfile(testPDAssets(), ""),
				catalog: runtimeCatalog,
			},
			reasonGPUTypeNotFound, runtimeGPUTypeUnknown),
		Entry("GPU profile without a catalog",
			runtimeCase{
				isvc: runtimeTestISVC(map[string]string{
					runtimePrefillRole: runtimeGPUTypeMetax,
					runtimeDecodeRole:  runtimeGPUTypeMetax,
				}),
				profile: testPDProfile(testPDAssets(), ""),
			},
			reasonCatalogInvalid, "GPU catalog ConfigMap cubestack-system/cubestack-gpu-catalog not found"),
		Entry("malformed catalog",
			runtimeCase{
				isvc: runtimeTestISVC(map[string]string{
					runtimePrefillRole: runtimeGPUTypeMetax,
					runtimeDecodeRole:  runtimeGPUTypeMetax,
				}),
				profile:    testPDProfile(testPDAssets(), ""),
				catalogErr: errors.New("bad yaml"),
			},
			reasonCatalogInvalid, "GPU catalog is invalid: bad yaml"),
		Entry("PD roles on different version lines",
			runtimeCase{
				isvc: runtimeTestISVC(map[string]string{
					runtimePrefillRole: runtimeGPUTypeMetax,
					runtimeDecodeRole:  runtimeGPUTypeAlt,
				}),
				profile: testPDProfile(testPDAssets(), runtimeRouterImage),
				catalog: dualBuildCatalog("0.5.12-h3-patch"),
			},
			reasonPDVersionMismatch, "0.5.12-h3-patch"),
		Entry("PD GPU role fully explicit",
			runtimeCase{
				isvc: runtimeTestISVC(map[string]string{
					runtimePrefillRole: runtimeGPUTypeMetax,
					runtimeDecodeRole:  runtimeGPUTypeMetax,
				}),
				profile: fullyExplicitPrefillPDProfile(),
				catalog: runtimeCatalog,
			},
			reasonPDVersionUnverified, runtimePrefillRole),
		Entry("cross-vendor PD without kvInteropGroup",
			runtimeCase{
				isvc: runtimeTestISVC(map[string]string{
					runtimePrefillRole: runtimeGPUTypeMetax,
					runtimeDecodeRole:  runtimeGPUTypeNvidia,
				}),
				profile: testPDProfile(testPDAssets(), runtimeRouterImage),
				catalog: interopCatalog(""),
			},
			reasonGPUInteropUnsupported, "kvInteropGroup"),
		Entry("builds with different slot mappings",
			runtimeCase{
				isvc: runtimeTestISVC(map[string]string{
					runtimePrefillRole: runtimeGPUTypeMetax,
					runtimeDecodeRole:  runtimeGPUTypeNvidia,
				}),
				profile: testPDProfile(testPDAssets(), runtimeRouterImage),
				catalog: runtimeCatalog,
			},
			reasonGPUInteropUnsupported, "asset slot"),
		Entry("catalog version maps to an undefined build",
			runtimeCase{
				isvc:    runtimeTestISVC(map[string]string{runtimeWorkerRole: runtimeGPUTypeMetaxPL}),
				profile: testSingleGPUProfile("", nil),
				catalog: danglingBuildCatalog(),
			},
			reasonCatalogInvalid, "sglang-missing"),
		Entry("custom engine without image",
			runtimeCase{
				isvc:    runtimeTestISVC(map[string]string{runtimeWorkerRole: runtimeGPUTypeMetaxPL}),
				profile: testCustomProfile(""),
				catalog: vendorOnlyCatalog(),
			},
			reasonEngineUnavailable, runtimeEngineCustom),
		Entry("custom engine with explicit image and sources",
			runtimeCase{
				isvc:    runtimeTestISVC(map[string]string{runtimeWorkerRole: runtimeGPUTypeMetaxPL}),
				profile: testCustomProfile(runtimeCustomImage),
				catalog: vendorOnlyCatalog(),
			},
			"", ""),
	)

	It("resolves an all-CPU fully explicit profile without a catalog", func() {
		profile := testCPUProfile("registry.example/cpu:1", []aiv1alpha1.Asset{
			testExplicitAsset(runtimeEntrypointSlot, runtimeCustomSource),
		})

		rr := resolveRuntimes(runtimeTestISVC(nil), profile, nil, nil)

		Expect(rr.failures).To(BeEmpty())
		Expect(rr.reason).To(BeEmpty())
		Expect(rr.runtimes).To(HaveKeyWithValue(runtimeServerRole, renderer.RoleRuntime{
			Image: "registry.example/cpu:1",
		}))
		Expect(rr.assetSources).To(HaveKeyWithValue(runtimeEntrypointSlot, runtimeCustomSource))
		Expect(rr.buildID).To(BeEmpty())
		Expect(rr.build).To(BeNil())
	})

	It("reports ImageAmbiguous when an all-CPU role has no image", func() {
		profile := testCPUProfile("", []aiv1alpha1.Asset{
			testExplicitAsset(runtimeEntrypointSlot, runtimeCustomSource),
		})

		rr := resolveRuntimes(runtimeTestISVC(nil), profile, nil, nil)

		Expect(rr.reason).To(Equal(reasonImageAmbiguous))
		Expect(strings.Join(rr.failures, "\n")).To(ContainSubstring(runtimeServerRole))
	})

	It("reports EntrypointNotFound, not CatalogInvalid, for an all-CPU slot without a source", func() {
		profile := testCPUProfile("registry.example/cpu:1", []aiv1alpha1.Asset{
			testSlotAsset(runtimeEntrypointSlot),
		})

		rr := resolveRuntimes(runtimeTestISVC(nil), profile, nil, nil)

		Expect(rr.reason).To(Equal(reasonEntrypointNotFound))
		Expect(strings.Join(rr.failures, "\n")).To(ContainSubstring(runtimeEntrypointSlot))
	})

	It("injects the build image into a GPU role and the unique build image into the CPU router", func() {
		profile := testPDProfile(testPDAssets(), "")
		isvc := runtimeTestISVC(map[string]string{
			runtimePrefillRole: runtimeGPUTypeMetax,
			runtimeDecodeRole:  runtimeGPUTypeMetax,
		})

		rr := resolveRuntimes(isvc, profile, runtimeCatalog, nil)

		Expect(rr.failures).To(BeEmpty())
		Expect(rr.runtimes).To(HaveKeyWithValue(runtimePrefillRole, renderer.RoleRuntime{
			Vendor:  aiv1alpha1.AcceleratorVendorMetax,
			GPUType: runtimeGPUTypeMetax,
			Image:   runtimeMainImage,
			Line:    runtimeVersion,
		}))
		Expect(rr.runtimes).To(HaveKeyWithValue(runtimeDecodeRole, renderer.RoleRuntime{
			Vendor:  aiv1alpha1.AcceleratorVendorMetax,
			GPUType: runtimeGPUTypeMetax,
			Image:   runtimeMainImage,
			Line:    runtimeVersion,
		}))
		Expect(rr.runtimes).To(HaveKeyWithValue(runtimeRouterRole, renderer.RoleRuntime{
			Image: runtimeMainImage,
		}))
		Expect(rr.assetSources).To(Equal(map[string]string{
			runtimeEntrypointSlot: runtimeEntrypointCM,
			runtimePrefillRole:    "sglang-0.5.14-prefill",
			runtimeDecodeRole:     "sglang-0.5.14-decode",
			runtimeRouterRole:     "sglang-0.5.14-router",
		}))
		Expect(rr.buildID).To(Equal(runtimeMainBuildID))
		Expect(rr.build).NotTo(BeNil())
		Expect(rr.build.Image).To(Equal(runtimeMainImage))
	})

	It("reports ImageAmbiguous when the CPU role faces several builds", func() {
		profile := testPDProfile(testPDAssets(), "")
		isvc := runtimeTestISVC(map[string]string{
			runtimePrefillRole: runtimeGPUTypeMetax,
			runtimeDecodeRole:  runtimeGPUTypeAlt,
		})

		rr := resolveRuntimes(isvc, profile, dualBuildCatalog(runtimeVersion), nil)

		Expect(rr.reason).To(Equal(reasonImageAmbiguous))
		Expect(strings.Join(rr.failures, "\n")).To(ContainSubstring(runtimeRouterRole))
	})

	It("resolves an asset slot from the build entrypoints", func() {
		profile := testSingleGPUProfile("", []aiv1alpha1.Asset{testSlotAsset(runtimeEntrypointSlot)})
		isvc := runtimeTestISVC(map[string]string{runtimeWorkerRole: runtimeGPUTypeMetaxPL})

		rr := resolveRuntimes(isvc, profile, runtimeCatalog, nil)

		Expect(rr.failures).To(BeEmpty())
		Expect(rr.assetSources).To(HaveKeyWithValue(runtimeEntrypointSlot, runtimeEntrypointCM))
		Expect(rr.runtimes[runtimeWorkerRole].Image).To(Equal(runtimeMainImage))
		Expect(rr.buildID).To(Equal(runtimeMainBuildID))
	})

	It("pins the engine version line declared by the profile", func() {
		profile := runtimeTestProfile("sglang-pinned", runtimeEngine, "0.5.12-h3-patch", nil,
			testGPURole(runtimeWorkerRole, ""))
		isvc := runtimeTestISVC(map[string]string{runtimeWorkerRole: runtimeGPUTypeMetax})

		rr := resolveRuntimes(isvc, profile, runtimeCatalog, nil)

		Expect(rr.failures).To(BeEmpty())
		Expect(rr.buildID).To(Equal("sglang-0.5.12-maca"))
		Expect(rr.build).NotTo(BeNil())
		Expect(rr.build.Version).To(Equal("0.5.12-h3-patch"))
		Expect(rr.runtimes[runtimeWorkerRole].Image).To(Equal("registry.example/sglang:0.5.12-maca"))
	})

	It("reports EntrypointNotFound for a slot the build lacks", func() {
		profile := testSingleGPUProfile("", []aiv1alpha1.Asset{testSlotAsset("extra")})
		isvc := runtimeTestISVC(map[string]string{runtimeWorkerRole: runtimeGPUTypeMetaxPL})

		rr := resolveRuntimes(isvc, profile, runtimeCatalog, nil)

		Expect(rr.reason).To(Equal(reasonEntrypointNotFound))
		Expect(strings.Join(rr.failures, "\n")).To(ContainSubstring(`asset slot "extra"`))
	})

	It("reports EntrypointBuildMismatch for an explicit image against catalog slots", func() {
		profile := testSingleGPUProfile(runtimeCustomImage, []aiv1alpha1.Asset{testSlotAsset(runtimeEntrypointSlot)})
		isvc := runtimeTestISVC(map[string]string{runtimeWorkerRole: runtimeGPUTypeMetaxPL})

		rr := resolveRuntimes(isvc, profile, runtimeCatalog, nil)

		Expect(rr.reason).To(Equal(reasonEntrypointBuildMismatch))
		Expect(strings.Join(rr.failures, "\n")).To(ContainSubstring(runtimeCustomImage))
	})

	It("reports EntrypointBuildMismatch for an injected image against an explicit slot", func() {
		profile := testSingleGPUProfile("", []aiv1alpha1.Asset{
			testExplicitAsset(runtimeEntrypointSlot, runtimeCustomSource),
		})
		isvc := runtimeTestISVC(map[string]string{runtimeWorkerRole: runtimeGPUTypeMetaxPL})

		rr := resolveRuntimes(isvc, profile, runtimeCatalog, nil)

		Expect(rr.reason).To(Equal(reasonEntrypointBuildMismatch))
		Expect(strings.Join(rr.failures, "\n")).To(ContainSubstring(runtimeCustomSource))
	})

	It("reports EntrypointBuildMismatch when a CPU role inherits a build its explicit slots do not belong to", func() {
		profile := runtimeTestProfile("sglang-cpu-inherit", runtimeEngine, "", []aiv1alpha1.Asset{
			testExplicitAsset(runtimeEntrypointSlot, runtimeCustomSource),
		}, testGPURole(runtimeWorkerRole, runtimeCustomImage), testCPURole(runtimeRouterRole, ""))
		isvc := runtimeTestISVC(map[string]string{runtimeWorkerRole: runtimeGPUTypeMetax})

		rr := resolveRuntimes(isvc, profile, runtimeCatalog, nil)

		Expect(rr.reason).To(Equal(reasonEntrypointBuildMismatch))
		Expect(strings.Join(rr.failures, "\n")).To(ContainSubstring(runtimeRouterRole))
		Expect(strings.Join(rr.failures, "\n")).To(ContainSubstring(runtimeCustomSource))
	})

	It("trusts a fully explicit non-PD GPU role", func() {
		profile := testSingleGPUProfile(runtimeCustomImage, []aiv1alpha1.Asset{
			testExplicitAsset(runtimeEntrypointSlot, runtimeCustomSource),
		})
		isvc := runtimeTestISVC(map[string]string{runtimeWorkerRole: runtimeGPUTypeMetaxPL})

		rr := resolveRuntimes(isvc, profile, vendorOnlyCatalog(), nil)

		Expect(rr.failures).To(BeEmpty())
		Expect(rr.runtimes).To(HaveKeyWithValue(runtimeWorkerRole, renderer.RoleRuntime{
			Vendor:  aiv1alpha1.AcceleratorVendorMetax,
			GPUType: runtimeGPUTypeMetaxPL,
			Image:   runtimeCustomImage,
		}))
		Expect(rr.assetSources).To(HaveKeyWithValue(runtimeEntrypointSlot, runtimeCustomSource))
		Expect(rr.buildID).To(BeEmpty())
		Expect(rr.build).To(BeNil())
	})

	It("allows cross-vendor PD with the same kvInteropGroup", func() {
		profile := testPDProfile(testPDAssets(), runtimeRouterImage)
		isvc := runtimeTestISVC(map[string]string{
			runtimePrefillRole: runtimeGPUTypeMetax,
			runtimeDecodeRole:  runtimeGPUTypeNvidia,
		})

		rr := resolveRuntimes(isvc, profile, interopCatalog("interop-v1"), nil)

		Expect(rr.failures).To(BeEmpty())
		Expect(rr.runtimes[runtimePrefillRole].Vendor).To(Equal(aiv1alpha1.AcceleratorVendorMetax))
		Expect(rr.runtimes[runtimePrefillRole].Image).To(Equal("registry.example/sglang:metax"))
		Expect(rr.runtimes[runtimeDecodeRole].Vendor).To(Equal(aiv1alpha1.AcceleratorVendorNvidia))
		Expect(rr.runtimes[runtimeDecodeRole].Image).To(Equal(runtimeNvidiaImage))
		Expect(rr.runtimes[runtimeRouterRole].Image).To(Equal(runtimeRouterImage))
		Expect(rr.buildID).To(BeEmpty())
		Expect(rr.build).To(BeNil())
	})

	It("sets buildID and build only when all GPU roles agree", func() {
		profile := runtimeTestProfile("hetero", runtimeEngine, "", nil,
			testGPURole(runtimeWorkerA, ""),
			testGPURole(runtimeWorkerB, ""))

		rr := resolveRuntimes(runtimeTestISVC(map[string]string{
			runtimeWorkerA: runtimeGPUTypeMetax,
			runtimeWorkerB: runtimeGPUTypeMetax,
		}), profile, runtimeCatalog, nil)

		Expect(rr.failures).To(BeEmpty())
		Expect(rr.buildID).To(Equal(runtimeMainBuildID))
		Expect(rr.build).NotTo(BeNil())
		Expect(rr.build.Image).To(Equal(runtimeMainImage))
		Expect(rr.runtimes[runtimeWorkerA].Image).To(Equal(runtimeMainImage))
		Expect(rr.runtimes[runtimeWorkerB].Image).To(Equal(runtimeMainImage))

		rr = resolveRuntimes(runtimeTestISVC(map[string]string{
			runtimeWorkerA: runtimeGPUTypeMetax,
			runtimeWorkerB: runtimeGPUTypeAlt,
		}), profile, dualBuildCatalog(runtimeVersion), nil)

		Expect(rr.failures).To(BeEmpty())
		Expect(rr.buildID).To(BeEmpty())
		Expect(rr.build).To(BeNil())
		Expect(rr.runtimes[runtimeWorkerA].Image).To(Equal("registry.example/sglang:a"))
		Expect(rr.runtimes[runtimeWorkerB].Image).To(Equal("registry.example/sglang:b"))
	})

	It("resolves a build for CPU image inheritance even when the GPU role is fully explicit", func() {
		profile := runtimeTestProfile("mixed", runtimeEngine, "", []aiv1alpha1.Asset{
			// The explicit slot must still belong to the build the CPU role
			// inherits (design §4.2), so it names the build's own entrypoint.
			testExplicitAsset(runtimeEntrypointSlot, runtimeEntrypointCM),
		},
			testGPURole(runtimeWorkerRole, runtimeCustomImage),
			testCPURole(runtimeRouterRole, ""))
		isvc := runtimeTestISVC(map[string]string{runtimeWorkerRole: runtimeGPUTypeMetaxPL})

		rr := resolveRuntimes(isvc, profile, runtimeCatalog, nil)

		Expect(rr.failures).To(BeEmpty())
		Expect(rr.runtimes[runtimeWorkerRole].Image).To(Equal(runtimeCustomImage))
		Expect(rr.runtimes[runtimeRouterRole].Image).To(Equal(runtimeMainImage))
		Expect(rr.buildID).To(Equal(runtimeMainBuildID))
	})

	It("resolves a custom engine GPU role using the catalog only for its vendor", func() {
		profile := testCustomProfile(runtimeCustomImage)
		isvc := runtimeTestISVC(map[string]string{runtimeWorkerRole: runtimeGPUTypeMetaxPL})

		rr := resolveRuntimes(isvc, profile, vendorOnlyCatalog(), nil)

		Expect(rr.failures).To(BeEmpty())
		Expect(rr.runtimes).To(HaveKeyWithValue(runtimeWorkerRole, renderer.RoleRuntime{
			Vendor:  aiv1alpha1.AcceleratorVendorMetax,
			GPUType: runtimeGPUTypeMetaxPL,
			Image:   runtimeCustomImage,
		}))
		Expect(rr.assetSources).To(HaveKeyWithValue(runtimeEntrypointSlot, runtimeCustomSource))
		Expect(rr.buildID).To(BeEmpty())
		Expect(rr.build).To(BeNil())
	})

	It("uses the documented reason strings", func() {
		Expect([]string{
			reasonGPUTypeMismatch,
			reasonGPUTypeInvalid,
			reasonGPUTypeNotFound,
			reasonEngineUnavailable,
			reasonEngineVersionUnavailable,
			reasonEngineVersionRequired,
			reasonEntrypointNotFound,
			reasonImageAmbiguous,
			reasonEntrypointBuildMismatch,
			reasonPDVersionMismatch,
			reasonPDVersionUnverified,
			reasonGPUInteropUnsupported,
			reasonCatalogInvalid,
		}).To(Equal([]string{
			"GPUTypeMismatch",
			"GPUTypeInvalid",
			"GPUTypeNotFound",
			"EngineUnavailable",
			"EngineVersionUnavailable",
			"EngineVersionRequired",
			"EntrypointNotFound",
			"ImageAmbiguous",
			"EntrypointBuildMismatch",
			"PDVersionMismatch",
			"PDVersionUnverified",
			"GPUInteropUnsupported",
			"CatalogInvalid",
		}))
	})
})

func fullyExplicitPrefillPDProfile() *aiv1alpha1.InferenceRuntimeProfile {
	profile := testPDProfile(testExplicitPDAssets(), runtimeRouterImage)
	profile.Spec.Roles[0].PodTemplate.Image = runtimeCustomImage
	return profile
}

// multiPoolProfile is a multi-pool PD profile: two prefill pools and one
// decode pool, identified by the service stage label (design §5.7). decodeName
// lets a spec drop the label and give the decode role a name that is not the
// literal "decode", which must stop the profile from being treated as PD.
func multiPoolProfile(decodeName string, labelDecode bool) *aiv1alpha1.InferenceRuntimeProfile {
	role := func(name, stage string) aiv1alpha1.Role {
		perPod := intstr.FromInt(8)
		r := aiv1alpha1.Role{
			Name: name,
			Workload: aiv1alpha1.Workload{
				Kind:     aiv1alpha1.WorkloadKindDeployment,
				Replicas: ptrTo(intstr.FromInt(1)),
			},
			PodTemplate: aiv1alpha1.PodTemplate{
				Resources: &aiv1alpha1.PodResources{GPUPerPod: &perPod},
			},
		}
		if stage != "" {
			r.Service = &aiv1alpha1.RoleService{Labels: map[string]string{stageLabelKey: stage}}
		}
		return r
	}
	decodeStage := ""
	if labelDecode {
		decodeStage = runtimeDecodeRole
	}
	return runtimeTestProfile("sglang-pd-multi", runtimeEngine, "", nil,
		role(testPrefillShortRole, runtimePrefillRole),
		role(testPrefillLongRole, runtimePrefillRole),
		role(decodeName, decodeStage))
}

// multiPoolEnvProfile is multiPoolProfile shaped for envtest: the API schema
// requires modelRequirements and an endpoint role, which the pure resolver
// tests never touch.
func multiPoolEnvProfile(decodeName string, labelDecode bool) *aiv1alpha1.InferenceRuntimeProfile {
	profile := multiPoolProfile(decodeName, labelDecode)
	profile.Spec.ModelRequirements = aiv1alpha1.ModelRequirements{
		Architectures: []string{gpuResolveArchitecture},
		Quantization:  []string{gpuResolveQuantization},
	}
	profile.Spec.Endpoint = aiv1alpha1.EndpointSpec{Role: decodeName}
	return profile
}

var _ = Describe("PD stage identification", func() {
	It("prefers the service stage label over the role name", func() {
		role := testGPURole(runtimePrefillRole, "")
		role.Service = &aiv1alpha1.RoleService{Labels: map[string]string{stageLabelKey: runtimeDecodeRole}}
		Expect(roleStage(&role)).To(Equal(runtimeDecodeRole))
	})

	It("falls back to the literal role name without a label", func() {
		prefill := testGPURole(runtimePrefillRole, "")
		Expect(roleStage(&prefill)).To(Equal(runtimePrefillRole))
		decode := testGPURole(runtimeDecodeRole, "")
		Expect(roleStage(&decode)).To(Equal(runtimeDecodeRole))
		other := testGPURole("router", "")
		Expect(roleStage(&other)).To(BeEmpty())
	})

	It("treats a labeled multi-pool profile as PD and enforces one version line", func() {
		profile := multiPoolProfile(runtimeDecodeRole, true)
		rr := resolveRuntimes(
			runtimeTestISVC(map[string]string{
				testPrefillShortRole: runtimeGPUTypeMetax,
				testPrefillLongRole:  runtimeGPUTypeAlt,
				runtimeDecodeRole:    runtimeGPUTypeMetax,
			}),
			profile, dualBuildCatalog("0.5.12-h3-patch"), nil)
		Expect(rr.reason).To(Equal(reasonPDVersionMismatch))
		Expect(strings.Join(rr.failures, "\n")).To(ContainSubstring("0.5.12-h3-patch"))
	})

	It("does not treat a profile without a decode stage as PD", func() {
		// The decode role carries neither the stage label nor the literal name,
		// so the two prefill pools' different lines are not cross-checked.
		profile := multiPoolProfile("decode-worker", false)
		rr := resolveRuntimes(
			runtimeTestISVC(map[string]string{
				testPrefillShortRole: runtimeGPUTypeMetax,
				testPrefillLongRole:  runtimeGPUTypeAlt,
				"decode-worker":      runtimeGPUTypeMetax,
			}),
			profile, dualBuildCatalog("0.5.12-h3-patch"), nil)
		Expect(rr.reason).To(BeEmpty())
		Expect(rr.failures).To(BeEmpty())
	})
})

var _ = Describe("resolved engine line", func() {
	It("echoes the shared build line of a PD profile", func() {
		rr := resolveRuntimes(
			runtimeTestISVC(map[string]string{
				runtimePrefillRole: runtimeGPUTypeMetax,
				runtimeDecodeRole:  runtimeGPUTypeMetax,
			}),
			testPDProfile(testPDAssets(), runtimeRouterImage), runtimeCatalog, nil)
		Expect(rr.failures).To(BeEmpty())
		Expect(rr.line).To(Equal(runtimeVersion))
	})

	It("echoes the line of a cross-vendor PD profile that shares it", func() {
		rr := resolveRuntimes(
			runtimeTestISVC(map[string]string{
				runtimePrefillRole: runtimeGPUTypeMetax,
				runtimeDecodeRole:  runtimeGPUTypeNvidia,
			}),
			testPDProfile(testPDAssets(), runtimeRouterImage), interopCatalog("metax-maca-3.8"), nil)
		Expect(rr.failures).To(BeEmpty())
		Expect(rr.line).To(Equal(runtimeVersion))
	})

	It("leaves the line empty for a non-PD profile", func() {
		rr := resolveRuntimes(
			runtimeTestISVC(map[string]string{runtimeWorkerRole: runtimeGPUTypeMetax}),
			testSingleGPUProfile("", nil), runtimeCatalog, nil)
		Expect(rr.failures).To(BeEmpty())
		Expect(rr.line).To(BeEmpty())
	})
})
