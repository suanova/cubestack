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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// Slots the selector specs below share.
	catalogTP8Slot    = "tp8-entrypoint"
	catalogSharedSlot = "shared"
)

// gpuCatalogExample is the runtime catalog from design §4.4: three engine
// builds, one glob GPU type (MXC5*) and one exact GPU type (MXC550-PL).
const gpuCatalogExample = `
builds:
  sglang-0.5.14-maca-3.8.2.122:
    engine: sglang
    version: "0.5.14"
    image: harbor.isuanova.com/suanova/sglang:0.5.14-maca.ai3.8.2.122-torch2.10-py312-ubuntu22.04-amd64
    kvInteropGroup: metax-maca-3.8
    entrypoints:
      entrypoint: sglang-0.5.14-tp-entrypoint
      prefill: sglang-0.5.14-pd-prefill-entrypoint
      decode: sglang-0.5.14-pd-decode-entrypoint
      router: sglang-0.5.14-pd-router-entrypoint
  sglang-0.5.12-h3-maca-3.8.2.7:
    engine: sglang
    version: "0.5.12-h3-patch"
    image: harbor.isuanova.com/suanova/sglang:0.5.12-maca.ai3.8.2.7-torch2.10-py312-ubuntu22.04-amd64-h3-patch
    entrypoints:
      entrypoint: sglang-0.5.12-h3-tp-entrypoint
  vllm-0.27.0-maca-3.8.2.302:
    engine: vllm
    version: "0.27.0"
    image: harbor.isuanova.com/suanova/vllm-metax:0.27.0-maca.ai3.8.2.302-torch2.10-py312-ubuntu22.04-amd64
    entrypoints:
      entrypoint: vllm-0.27.0-tp-entrypoint
      prefill: vllm-0.27.0-pd-prefill-entrypoint
      decode: vllm-0.27.0-pd-decode-entrypoint
      router: vllm-0.27.0-pd-router-entrypoint
gpuTypes:
- pattern: "MXC5*"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
  engines:
    sglang:
      default: "0.5.14"
      versions:
        "0.5.14": sglang-0.5.14-maca-3.8.2.122
        "0.5.12-h3-patch": sglang-0.5.12-h3-maca-3.8.2.7
    vllm:
      versions:
        "0.27.0": vllm-0.27.0-maca-3.8.2.302
- pattern: "MXC550-PL"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
  engines:
    sglang:
      versions:
        "0.5.14": sglang-0.5.14-maca-3.8.2.122
`

var _ = Describe("GPU catalog", func() {
	parse := func(raw string) *gpuCatalog {
		GinkgoHelper()
		catalog, err := parseGPUCatalog(map[string]string{gpuCatalogKey: raw})
		Expect(err).NotTo(HaveOccurred())
		return catalog
	}

	It("prefers an exact pattern over a glob", func() {
		catalog := parse(gpuCatalogExample)

		entry, msg := catalog.matchGPUType("MXC550-PL")

		Expect(msg).To(BeEmpty())
		Expect(entry).NotTo(BeNil())
		Expect(entry.Pattern).To(Equal("MXC550-PL"))
		Expect(entry.Vendor).To(Equal("metax"))
	})

	It("matches a glob and reports the longest match", func() {
		catalog := parse(gpuCatalogExample)

		entry, msg := catalog.matchGPUType("MXC550")
		Expect(msg).To(BeEmpty())
		Expect(entry).NotTo(BeNil())
		Expect(entry.Pattern).To(Equal("MXC5*"))

		catalog = parse(`
gpuTypes:
- pattern: "MXC5*"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
- pattern: "MXC55*"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
`)

		entry, msg = catalog.matchGPUType("MXC550")
		Expect(msg).To(BeEmpty())
		Expect(entry).NotTo(BeNil())
		Expect(entry.Pattern).To(Equal("MXC55*"))
	})

	It("reports an ambiguous match", func() {
		catalog := parse(`
gpuTypes:
- pattern: "MXC5?0"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
- pattern: "MXC55*"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
`)

		entry, msg := catalog.matchGPUType("MXC550")

		Expect(entry).To(BeNil())
		Expect(msg).To(ContainSubstring("MXC5?0"))
		Expect(msg).To(ContainSubstring("MXC55*"))
	})

	It("accepts an arbitrary vendor with an explicit device contract", func() {
		catalog := parse(`
gpuTypes:
- pattern: "M890P*"
  vendor: thead
  resource: alibabacloud.com/ppu
  productLabel: board-type
`)

		entry, msg := catalog.matchGPUType("M890P")

		Expect(msg).To(BeEmpty())
		Expect(entry).NotTo(BeNil())
		Expect(entry.Vendor).To(Equal("thead"))
		Expect(entry.Resource).To(Equal("alibabacloud.com/ppu"))
		Expect(entry.ProductLabel).To(Equal("board-type"))
	})

	It("rejects a wildcard input", func() {
		catalog := parse(gpuCatalogExample)

		for _, value := range []string{"*", "MXC5*", "MXC5?", "MXC5[0-9]"} {
			entry, msg := catalog.matchGPUType(value)
			Expect(entry).To(BeNil(), value)
			Expect(msg).NotTo(BeEmpty(), value)
		}
	})

	It("resolves an explicit version", func() {
		catalog := parse(gpuCatalogExample)
		entry, msg := catalog.matchGPUType("MXC550")
		Expect(msg).To(BeEmpty())

		buildID, build, reason, msg := catalog.resolveBuild(entry, testLauncher, "0.5.12-h3-patch", nil)
		Expect(reason).To(BeEmpty())
		Expect(msg).To(BeEmpty())
		Expect(buildID).To(Equal("sglang-0.5.12-h3-maca-3.8.2.7"))
		Expect(build).NotTo(BeNil())
		Expect(build.Engine).To(Equal(testLauncher))
		Expect(build.Version).To(Equal("0.5.12-h3-patch"))
		Expect(build.Image).To(ContainSubstring("h3-patch"))
		Expect(build.Entrypoints).To(HaveKeyWithValue("entrypoint", "sglang-0.5.12-h3-tp-entrypoint"))

		buildID, build, reason, msg = catalog.resolveBuild(entry, testLauncher, "0.5.14", nil)
		Expect(reason).To(BeEmpty())
		Expect(msg).To(BeEmpty())
		Expect(buildID).To(Equal("sglang-0.5.14-maca-3.8.2.122"))
		Expect(build.KVInteropGroup).To(Equal("metax-maca-3.8"))
		Expect(build.Entrypoints).To(HaveKeyWithValue("prefill", "sglang-0.5.14-pd-prefill-entrypoint"))
	})

	It("rejects a version the entry does not list", func() {
		catalog := parse(gpuCatalogExample)
		entry, msg := catalog.matchGPUType("MXC550")
		Expect(msg).To(BeEmpty())

		buildID, build, reason, msg := catalog.resolveBuild(entry, testLauncher, "9.9.9", nil)

		Expect(reason).To(Equal("EngineVersionUnavailable"))
		Expect(buildID).To(BeEmpty())
		Expect(build).To(BeNil())
		Expect(msg).To(ContainSubstring("0.5.14"))
		Expect(msg).To(ContainSubstring("0.5.12-h3-patch"))
	})

	It("uses the single line when version is empty", func() {
		catalog := parse(gpuCatalogExample)
		entry, msg := catalog.matchGPUType("MXC550-PL")
		Expect(msg).To(BeEmpty())

		buildID, build, reason, msg := catalog.resolveBuild(entry, testLauncher, "", nil)

		Expect(reason).To(BeEmpty())
		Expect(msg).To(BeEmpty())
		Expect(build).NotTo(BeNil())
		Expect(buildID).To(Equal("sglang-0.5.14-maca-3.8.2.122"))
	})

	It("uses default when several lines exist", func() {
		catalog := parse(gpuCatalogExample)
		entry, msg := catalog.matchGPUType("MXC550")
		Expect(msg).To(BeEmpty())

		buildID, build, reason, msg := catalog.resolveBuild(entry, testLauncher, "", nil)

		Expect(reason).To(BeEmpty())
		Expect(msg).To(BeEmpty())
		Expect(build).NotTo(BeNil())
		Expect(buildID).To(Equal("sglang-0.5.14-maca-3.8.2.122"))
	})

	It("requires a version when no build declares a profile slot", func() {
		catalog := parse(`
builds:
  sglang-1.0: {engine: sglang, version: "1.0", image: registry/sglang:1.0}
  sglang-1.1: {engine: sglang, version: "1.1", image: registry/sglang:1.1}
gpuTypes:
- pattern: "MXC900"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
  engines:
    sglang:
      versions:
        "1.0": sglang-1.0
        "1.1": sglang-1.1
`)
		entry, msg := catalog.matchGPUType("MXC900")
		Expect(msg).To(BeEmpty())

		buildID, build, reason, msg := catalog.resolveBuild(entry, testLauncher, "", []string{catalogTP8Slot})

		Expect(reason).To(Equal("EngineVersionRequired"))
		Expect(buildID).To(BeEmpty())
		Expect(build).To(BeNil())
		Expect(msg).To(ContainSubstring("1.0"))
		Expect(msg).To(ContainSubstring("1.1"))
		Expect(msg).To(ContainSubstring("default"))
		Expect(msg).To(ContainSubstring(catalogTP8Slot))
	})

	It("picks the line whose build declares a profile slot when there is no default", func() {
		catalog := parse(`
builds:
  sglang-1.0:
    engine: sglang
    version: "1.0"
    image: registry/sglang:1.0
    entrypoints:
      qwen38-entrypoint: sglang-qwen38-entrypoint
  sglang-1.1:
    engine: sglang
    version: "1.1"
    image: registry/sglang:1.1
    entrypoints:
      tp8-entrypoint: sglang-tp8-entrypoint
gpuTypes:
- pattern: "MXC900"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
  engines:
    sglang:
      versions:
        "1.0": sglang-1.0
        "1.1": sglang-1.1
`)
		entry, msg := catalog.matchGPUType("MXC900")
		Expect(msg).To(BeEmpty())

		buildID, build, reason, msg := catalog.resolveBuild(entry, testLauncher, "", []string{catalogTP8Slot})

		Expect(reason).To(BeEmpty())
		Expect(msg).To(BeEmpty())
		Expect(buildID).To(Equal("sglang-1.1"))
		Expect(build.Version).To(Equal("1.1"))
	})

	It("refuses to pick between lines that both declare a profile slot", func() {
		catalog := parse(`
builds:
  sglang-1.0: {engine: sglang, version: "1.0", image: registry/sglang:1.0, entrypoints: {shared: cm-a}}
  sglang-1.1: {engine: sglang, version: "1.1", image: registry/sglang:1.1, entrypoints: {shared: cm-b}}
gpuTypes:
- pattern: "MXC900"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
  engines:
    sglang:
      versions:
        "1.0": sglang-1.0
        "1.1": sglang-1.1
`)
		entry, msg := catalog.matchGPUType("MXC900")
		Expect(msg).To(BeEmpty())

		buildID, build, reason, msg := catalog.resolveBuild(entry, testLauncher, "", []string{catalogSharedSlot})

		Expect(reason).To(Equal("EngineVersionRequired"))
		Expect(buildID).To(BeEmpty())
		Expect(build).To(BeNil())
		Expect(msg).To(ContainSubstring("1.0, 1.1"))
	})

	It("prefers the default over a slot match", func() {
		catalog := parse(`
builds:
  sglang-1.0: {engine: sglang, version: "1.0", image: registry/sglang:1.0}
  sglang-1.1: {engine: sglang, version: "1.1", image: registry/sglang:1.1, entrypoints: {tp8-entrypoint: cm}}
gpuTypes:
- pattern: "MXC900"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
  engines:
    sglang:
      default: "1.0"
      versions:
        "1.0": sglang-1.0
        "1.1": sglang-1.1
`)
		entry, msg := catalog.matchGPUType("MXC900")
		Expect(msg).To(BeEmpty())

		buildID, _, reason, msg := catalog.resolveBuild(entry, testLauncher, "", []string{catalogTP8Slot})
		Expect(reason).To(BeEmpty())
		Expect(msg).To(BeEmpty())
		Expect(buildID).To(Equal("sglang-1.0"))
	})

	It("reports a missing engine", func() {
		catalog := parse(gpuCatalogExample)
		entry, msg := catalog.matchGPUType("MXC550-PL")
		Expect(msg).To(BeEmpty())

		buildID, build, reason, msg := catalog.resolveBuild(entry, "vllm", "", nil)

		Expect(reason).To(Equal("EngineUnavailable"))
		Expect(buildID).To(BeEmpty())
		Expect(build).To(BeNil())
		Expect(msg).To(ContainSubstring(testLauncher))
	})

	It("reports a dangling build reference", func() {
		catalog := &gpuCatalog{
			Builds: map[string]gpuCatalogBuild{},
			GPUTypes: []gpuCatalogType{{
				Pattern:      "MXC550",
				Vendor:       testVendorMetax,
				Resource:     testResourceMetax,
				ProductLabel: testProductLabelMetax,
				Engines: map[string]gpuCatalogEngine{
					testLauncher: {Versions: map[string]string{"0.5.14": "sglang-missing"}},
				},
			}},
		}

		buildID, build, reason, msg := catalog.resolveBuild(&catalog.GPUTypes[0], testLauncher, "0.5.14", nil)

		Expect(reason).To(Equal("CatalogInvalid"))
		Expect(buildID).To(BeEmpty())
		Expect(build).To(BeNil())
		Expect(msg).To(ContainSubstring("sglang-missing"))
	})

	It("rejects a version line that points at another engine's build", func() {
		catalog := &gpuCatalog{
			Builds: map[string]gpuCatalogBuild{
				"vllm-0.27.0": {Engine: runtimeEngineVLLM, Version: "0.27.0", Image: "registry/vllm:0.27.0"},
			},
			GPUTypes: []gpuCatalogType{{
				Pattern:      testGPUModelMXC550,
				Vendor:       testVendorMetax,
				Resource:     testResourceMetax,
				ProductLabel: testProductLabelMetax,
				Engines: map[string]gpuCatalogEngine{
					runtimeEngine: {Versions: map[string]string{runtimeVersion: "vllm-0.27.0"}},
				},
			}},
		}

		buildID, build, reason, msg := catalog.resolveBuild(&catalog.GPUTypes[0], runtimeEngine, runtimeVersion, nil)

		Expect(reason).To(Equal("CatalogInvalid"))
		Expect(buildID).To(BeEmpty())
		Expect(build).To(BeNil())
		Expect(msg).To(ContainSubstring(`declared as engine "vllm" version "0.27.0"`))
	})

	It("rejects a version line that points at another version's build", func() {
		catalog := &gpuCatalog{
			Builds: map[string]gpuCatalogBuild{
				"sglang-old": {Engine: runtimeEngine, Version: "0.5.12-h3-patch", Image: "registry/sglang:0.5.12"},
			},
			GPUTypes: []gpuCatalogType{{
				Pattern:      testGPUModelMXC550,
				Vendor:       testVendorMetax,
				Resource:     testResourceMetax,
				ProductLabel: testProductLabelMetax,
				Engines: map[string]gpuCatalogEngine{
					runtimeEngine: {Versions: map[string]string{runtimeVersion: "sglang-old"}},
				},
			}},
		}

		buildID, build, reason, msg := catalog.resolveBuild(&catalog.GPUTypes[0], runtimeEngine, runtimeVersion, nil)

		Expect(reason).To(Equal("CatalogInvalid"))
		Expect(buildID).To(BeEmpty())
		Expect(build).To(BeNil())
		Expect(msg).To(ContainSubstring(`declared as engine "sglang" version "0.5.12-h3-patch"`))
	})

	It("resolves a container image back to its build line", func() {
		catalog := parse(gpuCatalogExample)

		line, ok := catalog.buildLineForImage("harbor.isuanova.com/suanova/sglang:0.5.14-maca.ai3.8.2.122-torch2.10-py312-ubuntu22.04-amd64")
		Expect(ok).To(BeTrue())
		Expect(line).To(Equal("0.5.14"))
		_, ok = catalog.buildLineForImage("registry.example/unknown:1")
		Expect(ok).To(BeFalse())
		_, ok = catalog.buildLineForImage("")
		Expect(ok).To(BeFalse())

		ambiguous := &gpuCatalog{Builds: map[string]gpuCatalogBuild{
			"a": {Version: "0.5.14", Image: "registry/shared:1"},
			"b": {Version: "0.5.15", Image: "registry/shared:1"},
		}}
		_, ok = ambiguous.buildLineForImage("registry/shared:1")
		Expect(ok).To(BeFalse())
	})

	It("classifies parse errors apart from transient read errors", func() {
		Expect(isCatalogParseError(&catalogParseError{err: errors.New("bad catalog")})).To(BeTrue())
		Expect(isCatalogParseError(errors.New("connection refused"))).To(BeFalse())
		Expect(isCatalogParseError(nil)).To(BeFalse())
	})

	It("accepts an unreferenced build with an invalid version line", func() {
		catalog := parse(`
builds:
  sglang-unused:
    engine: sglang
    version: "0.5.14-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    image: registry/sglang:unused
gpuTypes:
- pattern: "MXC5*"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
`)
		Expect(catalog).NotTo(BeNil())
	})

	DescribeTable("rejects a malformed catalog",
		func(data map[string]string, want string) {
			_, err := parseGPUCatalog(data)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(want))
		},
		Entry("missing the catalog key", map[string]string{"not-catalog": "x"}, gpuCatalogKey),
		Entry("an empty document", map[string]string{gpuCatalogKey: ""}, "neither builds nor gpuTypes"),
		Entry("a misspelled top-level key", map[string]string{gpuCatalogKey: "build:\n  sglang-0.5.14:\n    engine: sglang\n"}, "unknown field"),
		Entry("invalid YAML", map[string]string{gpuCatalogKey: "builds: [unterminated"}, "parsing GPU catalog"),
		Entry("an empty pattern", map[string]string{gpuCatalogKey: `
gpuTypes:
- pattern: ""
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
`}, "empty pattern"),
		Entry("an empty vendor", map[string]string{gpuCatalogKey: `
gpuTypes:
- pattern: "MXC5*"
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
`}, "empty vendor"),
		Entry("a missing resource", map[string]string{gpuCatalogKey: `
gpuTypes:
- pattern: "MXC5*"
  vendor: metax
  productLabel: metax-tech.com/gpu.product
`}, "resource"),
		Entry("a resource without a domain prefix", map[string]string{gpuCatalogKey: `
gpuTypes:
- pattern: "MXC5*"
  vendor: metax
  resource: gpu
  productLabel: metax-tech.com/gpu.product
`}, "resource"),
		Entry("a resource in the reserved requests. namespace", map[string]string{gpuCatalogKey: `
gpuTypes:
- pattern: "MXC5*"
  vendor: metax
  resource: requests.example.com/gpu
  productLabel: metax-tech.com/gpu.product
`}, "resource"),
		Entry("a resource in the native kubernetes.io/ namespace", map[string]string{gpuCatalogKey: `
gpuTypes:
- pattern: "MXC5*"
  vendor: metax
  resource: kubernetes.io/gpu
  productLabel: metax-tech.com/gpu.product
`}, "resource"),
		Entry("a resource containing the native kubernetes.io/ namespace", map[string]string{gpuCatalogKey: `
gpuTypes:
- pattern: "MXC5*"
  vendor: metax
  resource: vendor.kubernetes.io/gpu
  productLabel: metax-tech.com/gpu.product
`}, "resource"),
		Entry("a missing productLabel", map[string]string{gpuCatalogKey: `
gpuTypes:
- pattern: "MXC5*"
  vendor: metax
  resource: metax-tech.com/gpu
`}, "productLabel"),
		Entry("an invalid productLabel", map[string]string{gpuCatalogKey: `
gpuTypes:
- pattern: "MXC5*"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: "not a label"
`}, "productLabel"),
		Entry("a default that is not a version", map[string]string{gpuCatalogKey: `
gpuTypes:
- pattern: "MXC5*"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
  engines:
    sglang:
      default: "0.5.9"
      versions:
        "0.5.14": sglang-0.5.14
`}, `default "0.5.9"`),
		Entry("a duplicate pattern", map[string]string{gpuCatalogKey: `
gpuTypes:
- pattern: "MXC550"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
- pattern: "MXC550"
  vendor: nvidia
  resource: nvidia.com/gpu
  productLabel: nvidia.com/gpu.product
`}, `share the pattern "MXC550"`),
		Entry("a malformed glob", map[string]string{gpuCatalogKey: `
gpuTypes:
- pattern: "MXC[5"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
`}, "not a valid glob"),
		Entry("a build without an image", map[string]string{gpuCatalogKey: `
builds:
  sglang-0.5.14:
    engine: sglang
    version: "0.5.14"
`}, `build "sglang-0.5.14"`),
		Entry("a referenced version line that is not a valid label value", map[string]string{gpuCatalogKey: `
builds:
  sglang-long:
    engine: sglang
    version: "0.5.14-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    image: registry/sglang:long
gpuTypes:
- pattern: "MXC5*"
  vendor: metax
  resource: metax-tech.com/gpu
  productLabel: metax-tech.com/gpu.product
  engines:
    sglang:
      versions:
        "0.5.14-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": sglang-long
`}, `valid Kubernetes label value`),
		Entry("an empty entrypoint value", map[string]string{gpuCatalogKey: `
builds:
  sglang-0.5.14:
    engine: sglang
    version: "0.5.14"
    image: registry/sglang:0.5.14
    entrypoints:
      prefill: ""
`}, `build "sglang-0.5.14" entrypoint "prefill"`),
		Entry("an empty entrypoint slot name", map[string]string{gpuCatalogKey: `
builds:
  sglang-0.5.14:
    engine: sglang
    version: "0.5.14"
    image: registry/sglang:0.5.14
    entrypoints:
      "": sglang-0.5.14-prefill
`}, `build "sglang-0.5.14" has an entrypoint with an empty slot name`),
	)
})
