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
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

const (
	gpuCatalogName = "cubestack-gpu-catalog"
	gpuCatalogKey  = "catalog.yaml"

	// reasonCatalogInvalid is the Resolved reason for a structurally invalid
	// catalog (design §4.1).
	reasonCatalogInvalid = "CatalogInvalid"
)

// gpuCatalog is the parsed platform runtime catalog (design §4.4): the engine
// builds available on the platform and the GPU types that can run them.
type gpuCatalog struct {
	Builds   map[string]gpuCatalogBuild `json:"builds"`
	GPUTypes []gpuCatalogType           `json:"gpuTypes"`
}

// gpuCatalogBuild is one engine build: an image pinned to an engine version
// line, plus the entrypoint ConfigMap for each profile asset slot.
type gpuCatalogBuild struct {
	Engine         string            `json:"engine"`
	Version        string            `json:"version"`
	Image          string            `json:"image"`
	KVInteropGroup string            `json:"kvInteropGroup"`
	Entrypoints    map[string]string `json:"entrypoints"`
}

// gpuCatalogType maps a GPU type pattern to its device contract and the engine
// versions available on it. Resource and productLabel are the device plugin's
// contract — the extended resource name a GPU pod requests and the node label
// key that carries the model — so supporting a new accelerator vendor is a
// catalog change with no operator code change. Vendor is an identity string
// only: it groups builds for the cross-vendor PD KV interop rule and names the
// vendor in diagnostics.
type gpuCatalogType struct {
	Pattern      string                      `json:"pattern"`
	Vendor       string                      `json:"vendor"`
	Resource     string                      `json:"resource"`
	ProductLabel string                      `json:"productLabel"`
	Engines      map[string]gpuCatalogEngine `json:"engines"`
}

// gpuCatalogEngine is the set of version lines available for one engine on a
// GPU type, keyed by build line and mapping each line to a build ID.
type gpuCatalogEngine struct {
	Default  string            `json:"default"`
	Versions map[string]string `json:"versions"` // version line -> build ID
}

// parseGPUCatalog parses the catalog ConfigMap data. Structural problems
// (missing catalog.yaml, YAML error, empty, malformed or duplicate pattern,
// empty vendor, invalid resource or productLabel, default not in versions,
// empty entrypoint slot or ConfigMap name) are returned as errors and surface
// as CatalogInvalid.
func parseGPUCatalog(data map[string]string) (*gpuCatalog, error) {
	raw, ok := data[gpuCatalogKey]
	if !ok {
		return nil, fmt.Errorf("GPU catalog ConfigMap %s has no %q key", gpuCatalogName, gpuCatalogKey)
	}

	catalog := &gpuCatalog{}
	// Strict: a misspelled top-level key (e.g. `build:` for `builds:`) must
	// fail loudly instead of unmarshalling into an empty catalog.
	if err := yaml.UnmarshalStrict([]byte(raw), catalog); err != nil {
		return nil, fmt.Errorf("parsing GPU catalog: %w", err)
	}
	if len(catalog.Builds) == 0 && len(catalog.GPUTypes) == 0 {
		return nil, fmt.Errorf("GPU catalog defines neither builds nor gpuTypes")
	}

	seenPatterns := make(map[string]int, len(catalog.GPUTypes))
	for i, gpuType := range catalog.GPUTypes {
		if gpuType.Pattern == "" {
			return nil, fmt.Errorf("GPU catalog gpuTypes[%d] has an empty pattern", i)
		}
		if _, err := path.Match(gpuType.Pattern, ""); err != nil {
			return nil, fmt.Errorf("GPU catalog gpuTypes[%d] pattern %q is not a valid glob: %v", i, gpuType.Pattern, err)
		}
		if prev, ok := seenPatterns[gpuType.Pattern]; ok {
			return nil, fmt.Errorf(
				"GPU catalog gpuTypes[%d] and gpuTypes[%d] share the pattern %q; patterns must be unique",
				prev, i, gpuType.Pattern)
		}
		seenPatterns[gpuType.Pattern] = i
		if gpuType.Vendor == "" {
			return nil, fmt.Errorf("GPU catalog gpuTypes[%d] (%q) has an empty vendor", i, gpuType.Pattern)
		}
		if errs := validation.IsQualifiedName(gpuType.Resource); len(errs) > 0 || !strings.Contains(gpuType.Resource, "/") {
			return nil, fmt.Errorf(
				"GPU catalog gpuTypes[%d] (%q) has an invalid resource %q: an extended resource name must be a qualified name with a domain prefix",
				i, gpuType.Pattern, gpuType.Resource)
		}
		// A qualified name is not yet a resource the apiserver accepts: an
		// extended resource may not live in a native namespace. Mirror
		// k8s.io/kubernetes' helper.IsExtendedResourceName — the requests.
		// prefix is reserved for the standard requests.<resource> names, and
		// any name in the kubernetes.io/ namespace is native — so that a typo
		// surfaces as CatalogInvalid instead of a pod admission failure.
		if strings.HasPrefix(gpuType.Resource, corev1.DefaultResourceRequestsPrefix) ||
			strings.Contains(gpuType.Resource, corev1.ResourceDefaultNamespacePrefix) {
			return nil, fmt.Errorf(
				"GPU catalog gpuTypes[%d] (%q) has an invalid resource %q: an extended resource name must not use a native or reserved namespace",
				i, gpuType.Pattern, gpuType.Resource)
		}
		if errs := validation.IsQualifiedName(gpuType.ProductLabel); len(errs) > 0 {
			return nil, fmt.Errorf(
				"GPU catalog gpuTypes[%d] (%q) has an invalid productLabel %q: must be a valid label key",
				i, gpuType.Pattern, gpuType.ProductLabel)
		}
		for engine, entry := range gpuType.Engines {
			if entry.Default == "" {
				continue
			}
			if _, ok := entry.Versions[entry.Default]; !ok {
				return nil, fmt.Errorf(
					"GPU catalog gpuTypes[%d] (%q) engine %q default %q is not one of its versions",
					i, gpuType.Pattern, engine, entry.Default)
			}
		}
	}

	for id, build := range catalog.Builds {
		if build.Engine == "" || build.Version == "" || build.Image == "" {
			return nil, fmt.Errorf("GPU catalog build %q must set engine, version and image", id)
		}
		for slot, cm := range build.Entrypoints {
			if slot == "" {
				return nil, fmt.Errorf("GPU catalog build %q has an entrypoint with an empty slot name", id)
			}
			if cm == "" {
				return nil, fmt.Errorf("GPU catalog build %q entrypoint %q has an empty ConfigMap name", id, slot)
			}
		}
	}
	// A build's version line is written to the role Service label, but only
	// builds an engine versions map actually references can be resolved onto
	// one; an unreferenced build must not make the whole catalog unusable.
	for i := range catalog.GPUTypes {
		engines := catalog.GPUTypes[i].Engines
		for _, engine := range slices.Sorted(maps.Keys(engines)) {
			entry := engines[engine]
			for _, line := range slices.Sorted(maps.Keys(entry.Versions)) {
				id := entry.Versions[line]
				build, ok := catalog.Builds[id]
				if !ok {
					continue // resolveBuild reports the missing build as CatalogInvalid
				}
				if errs := validation.IsValidLabelValue(build.Version); len(errs) > 0 {
					return nil, fmt.Errorf(
						"GPU catalog build %q (engine %q, version line %q) has invalid version %q: the version line must be a valid Kubernetes label value (%s)",
						id, engine, line, build.Version, strings.Join(errs, "; "))
				}
			}
		}
	}

	return catalog, nil
}

// matchGPUType resolves a concrete product type to its catalog entry. An exact
// pattern wins; otherwise the longest glob (path.Match) wins; multiple matches
// of equal length are ambiguous. The message is non-empty on failure.
func (c *gpuCatalog) matchGPUType(gpuType string) (*gpuCatalogType, string) {
	if strings.ContainsAny(gpuType, "*?[") {
		return nil, fmt.Sprintf("GPU type %q is not a concrete product type: wildcard characters are not allowed", gpuType)
	}

	for i := range c.GPUTypes {
		if c.GPUTypes[i].Pattern == gpuType {
			return &c.GPUTypes[i], ""
		}
	}

	matches := make([]*gpuCatalogType, 0, len(c.GPUTypes))
	for i := range c.GPUTypes {
		pattern := c.GPUTypes[i].Pattern
		if pattern == gpuType {
			continue
		}
		if matched, err := path.Match(pattern, gpuType); err == nil && matched {
			matches = append(matches, &c.GPUTypes[i])
		}
	}

	switch len(matches) {
	case 0:
		return nil, fmt.Sprintf("GPU type %q matches no GPU catalog entry", gpuType)
	case 1:
		return matches[0], ""
	}

	// The longest (most specific) pattern wins; a tie at the winning length is
	// ambiguous because the catalog does not define a precedence among equals.
	best, ambiguous := matches[0], false
	for _, match := range matches[1:] {
		switch {
		case len(match.Pattern) > len(best.Pattern):
			best, ambiguous = match, false
		case len(match.Pattern) == len(best.Pattern):
			ambiguous = true
		}
	}
	if !ambiguous {
		return best, ""
	}

	longest := make([]string, 0, len(matches))
	for _, match := range matches {
		if len(match.Pattern) == len(best.Pattern) {
			longest = append(longest, match.Pattern)
		}
	}
	slices.Sort(longest)
	return nil, fmt.Sprintf(
		"GPU type %q matches multiple GPU catalog patterns of equal specificity: %s",
		gpuType, strings.Join(longest, ", "))
}

// catalogParseError marks a GPU catalog that exists but cannot be parsed or
// validated. loadGPUCatalog wraps parse failures in it so the reconciler can
// tell them from a transient API read error: only the former is a status
// reason (CatalogInvalid); a read error is returned for a retried reconcile.
type catalogParseError struct{ err error }

func (e *catalogParseError) Error() string { return e.err.Error() }

func (e *catalogParseError) Unwrap() error { return e.err }

// isCatalogParseError reports whether err came from parsing the catalog.
func isCatalogParseError(err error) bool {
	var parseErr *catalogParseError
	return errors.As(err, &parseErr)
}

// resolveBuild resolves a build for (entry, engine, version). slots are the
// profile's asset names: with no version, no default and several lines, the
// one line whose build declares any of those slots picks itself. reason is ""
// on success, else one of EngineUnavailable, EngineVersionUnavailable,
// EngineVersionRequired, CatalogInvalid.
func (c *gpuCatalog) resolveBuild(t *gpuCatalogType, engine, version string, slots []string) (buildID string, build *gpuCatalogBuild, reason, msg string) {
	if t == nil {
		return "", nil, reasonCatalogInvalid, "no GPU catalog entry given"
	}

	entry, ok := t.Engines[engine]
	if !ok {
		return "", nil, reasonEngineUnavailable, fmt.Sprintf(
			"GPU type %q has no %q engine (available engines: %s)",
			t.Pattern, engine, sortedMapKeys(t.Engines))
	}

	// Resolve the version line: an explicit version pins one, otherwise the
	// engine entry must name a single line, or a default, or hold exactly one
	// line whose build declares one of the profile's slots.
	line := version
	switch {
	case version != "":
	case len(entry.Versions) == 1:
		for v := range entry.Versions {
			line = v
		}
	case entry.Default != "":
		line = entry.Default
	default:
		// No default to fall back on. The profile's slot names are the other
		// discriminator: a build that declares one of them carries a script
		// the profile asks for, so it is the line the profile was written
		// against. Ambiguity is an error, not a guess.
		matches := c.linesDeclaringSlots(entry.Versions, slots)
		switch len(matches) {
		case 1:
			line = matches[0]
		case 0:
			return "", nil, reasonEngineVersionRequired, fmt.Sprintf(
				"GPU type %q engine %q has no default version, engine.version is empty and none of the versions (%s) declares the profile's entrypoint slots (%s); set engine.version",
				t.Pattern, engine, sortedMapKeys(entry.Versions), sortedList(slots))
		default:
			return "", nil, reasonEngineVersionRequired, fmt.Sprintf(
				"GPU type %q engine %q has no default version and engine.version is empty, and several versions (%s) declare the profile's entrypoint slots; set engine.version",
				t.Pattern, engine, strings.Join(matches, ", "))
		}
	}

	id, ok := entry.Versions[line]
	if !ok {
		return "", nil, reasonEngineVersionUnavailable, fmt.Sprintf(
			"GPU type %q engine %q has no version %q (available versions: %s)",
			t.Pattern, engine, line, sortedMapKeys(entry.Versions))
	}

	resolved, ok := c.Builds[id]
	if !ok {
		return "", nil, reasonCatalogInvalid, fmt.Sprintf(
			"GPU type %q engine %q version %q references build %q, which is not defined in the catalog",
			t.Pattern, engine, line, id)
	}
	if resolved.Engine == "" || resolved.Version == "" || resolved.Image == "" {
		return "", nil, reasonCatalogInvalid, fmt.Sprintf(
			"GPU catalog build %q must set engine, version and image", id)
	}
	// A build ID must denote the build the mapping claims: a version line that
	// points at another engine or another version line would otherwise inject
	// that build's image and entrypoints into this profile.
	if resolved.Engine != engine || resolved.Version != line {
		return "", nil, reasonCatalogInvalid, fmt.Sprintf(
			"GPU type %q engine %q version %q references build %q, which is declared as engine %q version %q",
			t.Pattern, engine, line, id, resolved.Engine, resolved.Version)
	}

	return id, &resolved, "", ""
}

// buildLineForImage resolves a container image to the engine version line of
// the catalog build it names. ok is false when no build carries the image or
// when several builds with different lines share it (the image cannot identify
// one line).
func (c *gpuCatalog) buildLineForImage(image string) (string, bool) {
	if c == nil || image == "" {
		return "", false
	}
	line := ""
	for _, build := range c.Builds {
		if build.Image != image {
			continue
		}
		if line == "" {
			line = build.Version
			continue
		}
		if line != build.Version {
			return "", false
		}
	}
	return line, line != ""
}

// linesDeclaringSlots returns, sorted, the version lines whose build declares
// at least one of slots in its entrypoints.
func (c *gpuCatalog) linesDeclaringSlots(versions map[string]string, slots []string) []string {
	var lines []string
	for line, id := range versions {
		build, ok := c.Builds[id]
		if !ok {
			continue
		}
		for _, slot := range slots {
			if _, declared := build.Entrypoints[slot]; declared {
				lines = append(lines, line)
				break
			}
		}
	}
	slices.Sort(lines)
	return lines
}

// sortedList returns items sorted alphabetically, or "none" for an empty
// slice, for use in error messages.
func sortedList(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	out := slices.Clone(items)
	slices.Sort(out)
	return strings.Join(out, ", ")
}

// sortedMapKeys returns the keys of m sorted alphabetically, or "none" for an
// empty map, for use in error messages.
func sortedMapKeys[V any](m map[string]V) string {
	if len(m) == 0 {
		return "none"
	}
	return strings.Join(slices.Sorted(maps.Keys(m)), ", ")
}
