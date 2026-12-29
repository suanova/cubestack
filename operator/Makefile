# Image URL to use all building/pushing image targets
IMG ?= harbor.isuanova.com/suanova/cubestack-controller-manager:latest
# activityAgentImage in internal/controller/assets.go: the image the idle-timeout
# sidecar runs. Read out of the source for the same reason PERMISSION_INIT_IMAGE
# is — what the controller names is what has to exist, and a second copy of the
# reference here is one that can drift from it. The e2e builds this image and
# loads it into the kind node under this reference; the sidecar's IfNotPresent
# policy, the manager's own, then takes the node's copy.
#
# It names the reference twice: what docker-build-activity-agent tags and pushes,
# and — through the build arg of the same name — what docker-build bakes into the
# manager. Those have to be one value. Two images built from two commits that
# name each other by a tag either of them can move is the drift this whole
# arrangement exists to remove, and `latest` is exactly that tag.
#
# The pattern allows a leading `var`, because it is one: the build overrides it.
ACTIVITY_AGENT_IMAGE ?= $(shell sed -n 's/^[[:space:]]*\(var[[:space:]]*\)\{0,1\}activityAgentImage[[:space:]]*=[[:space:]]*"\(.*\)"$$/\2/p' internal/controller/assets.go)
# YEAR defines the year value used for substituting the YEAR placeholder in the boilerplate header.
YEAR ?= $(shell date +%Y)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./..."

.PHONY: generate-check
generate-check: manifests generate ## Fail if generated code or manifests drift from the API sources.
	git diff --exit-code || { echo "generated files out of date — run: make manifests generate"; exit 1; }
	test -z "$$(git ls-files --others --exclude-standard -- config/crd/bases)" || { echo "untracked generated CRDs — run: make manifests generate and commit them"; exit 1; }

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use -i $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# kubectl kuberc is disabled by default for test isolation; enable with:
# - KUBECTL_KUBERC=true
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= cubestack-test-e2e

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_CLUSTER)"*) \
			echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation." ;; \
		*) \
			echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
			$(KIND) create cluster --name $(KIND_CLUSTER) ;; \
	esac

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	@status=0; \
	trap '$(MAKE) cleanup-test-e2e || true' EXIT; \
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -ginkgo.v || status=$$?; \
	exit $$status

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

# ---- Helm-based e2e (dedicated kind cluster, independent of test-e2e) ----
KIND_CLUSTER_HELM ?= cubestack-helm-e2e
# kubectl/helm pinned to the dedicated cluster regardless of the ambient
# kubeconfig context.
HELM_E2E_KUBECTL = $(KUBECTL) --context kind-$(KIND_CLUSTER_HELM)
HELM_E2E_HELM = $(HELM) --kube-context kind-$(KIND_CLUSTER_HELM)
HELM_NAMESPACE ?= cubestack-system
# Envoy Gateway version whose CRDs the helm e2e installs. The chart does not
# ship an EnvoyProxy — the dataplane belongs to the EnvoyProxy the GatewayClass
# references, which the platform owns — but the CRDs are part of the same
# install a real cluster would have (README, Prerequisites), so the kind cluster
# gets them and a platform-style class-level EnvoyProxy would be accepted here.
# Pinned because it is v1alpha1 and churns between EG minors; v1.9.1 is the
# version the chart README verifies ListenerSet reconciliation against.
ENVOY_GATEWAY_VERSION ?= v1.9.1
# Where the Envoy Gateway controller — and, with it, the class-level EnvoyProxy
# the e2e applies — lives. The chart's gateway.dataplaneNamespace defaults to
# this same namespace, and the manager reads the dataplane Service from there to
# decide how an endpoint is addressed: it looks for a NodePort dataplane and
# renumbers every port onto its nodePort. The e2e configures a LoadBalancer one
# instead, so the manager finds none and publishes each port as itself.
ENVOY_GATEWAY_NAMESPACE ?= envoy-gateway-system
# Envoy Gateway's chart, controller image, and the proxy image its dataplane
# runs — served from the platform registry rather than Docker Hub. The runner
# reaches harbor.isuanova.com on the internal network, and Docker Hub's
# anonymous pull limits are a CI failure this stays clear of. They live in the
# shared mirrors project, where a repo is named for its upstream reference with
# the upstream host as the first path segment — <mirrors>/<host>/<path> — so a
# reference here reads as its upstream one with harbor.isuanova.com/mirrors/
# prefixed.
#
# The controller's tag is ENVOY_GATEWAY_VERSION itself, so chart and controller
# cannot disagree. The proxy's is NOT derivable from it: Envoy Gateway compiles
# the envoy build it ships with into its binary and publishes the pairing only
# in its release compatibility matrix, so it is pinned here next to the version
# it belongs to and has to be re-checked whenever that moves.
#
# All three are set to a mirrored copy, so moving ENVOY_GATEWAY_VERSION means
# running hack/mirror-e2e-images.sh before the e2e can pass.
ENVOY_GATEWAY_CHART ?= oci://harbor.isuanova.com/mirrors/docker.io/envoyproxy/gateway-helm
ENVOY_GATEWAY_IMAGE ?= harbor.isuanova.com/mirrors/docker.io/envoyproxy/gateway:$(ENVOY_GATEWAY_VERSION)
ENVOY_PROXY_IMAGE ?= harbor.isuanova.com/mirrors/docker.io/envoyproxy/envoy:distroless-v1.39.1
# Split on the LAST colon so registries with a port (reg:5000/img:tag) work, as
# HELM_E2E_IMAGE_REPO/TAG below do.
ENVOY_GATEWAY_IMAGE_REPO = $(shell echo '$(ENVOY_GATEWAY_IMAGE)' | sed -E 's/:[^:]*$$//')
ENVOY_GATEWAY_IMAGE_TAG = $(shell echo '$(ENVOY_GATEWAY_IMAGE)' | sed -E 's/^.*://')
# The chart archive, fetched once and read by both phases below. `helm show crds` and
# `helm upgrade` each resolve the OCI reference on their own, and the second one is not
# free even with Helm's cache warm — measured 64.6s then 21.7s for the same digest on the
# e2e runner. The version is in the filename so a bump cannot silently reuse the previous
# chart, and the file is kept between runs, which also makes the re-install that
# `helm-e2e-verify` triggers a no-op here.
ENVOY_GATEWAY_CHART_TGZ ?= $(LOCALBIN)/envoy-gateway-chart-$(ENVOY_GATEWAY_VERSION).tgz
HELM_CHART_DIR ?= helm/cubestack-controller-manager-chart
ECHO_IMG ?= example.com/cubestack-e2e-echo:v0.0.1
# Whether the helm-e2e install prepares the InferenceService surface: the
# LeaderWorkerSet controller and the echo worker image. The DevEnvironment
# conformance suite never creates an InferenceService, so its CI job sets this
# to 0 and skips both. The LeaderWorkerSet CRDs are still installed either way:
# the manager watches LeaderWorkerSet at startup, and registering a watch on a
# kind the cluster does not serve aborts controller startup.
HELM_E2E_INFERENCE ?= 1
HELM_RELEASE ?= cubestack
# --- DevEnvironment image the e2e environment runs ---
# The published cpu-pytorch image, pulled from Harbor by helm-e2e-images, retagged
# locally and loaded into the kind node. The e2e therefore runs the image a
# deployment would pull rather than one built from this tree. That gives up the
# same-commit guarantee on purpose: an operator change that needs a new image
# contract lands after the image change is merged and `:latest` has moved, and an
# image rename is a two-repo ordered change.
#
# The tag is deliberately not `:latest`. The container carries no
# ImagePullPolicy and the CRD has no field for one, so Kubernetes applies the
# default — Always for `:latest`, IfNotPresent for any other tag — and only the
# latter uses the loaded copy without a registry round trip. The `:latest` tag is
# what is pulled on this side; the pod never names it.
#
# The repository is anonymously readable, so pulling it needs no Harbor login —
# unlike pushing it.
DEV_ENV_IMAGE ?= harbor.isuanova.com/suanova/cpu-pytorch:e2e
# What helm-e2e-images pulls from Harbor before retagging it to DEV_ENV_IMAGE:
# the published channel tag, which main moves on every merge that changes the
# image.
DEV_ENV_IMAGE_SOURCE ?= harbor.isuanova.com/suanova/cpu-pytorch:latest
# The tag the conformance suite composes its image references with. Kept apart
# from DEV_ENV_IMAGE because the suite takes a registry and a tag, pairing them
# with each catalogue entry's repository.
DEV_ENV_IMAGE_TAG ?= e2e
# The platform the kind node runs. A kind node matches the docker daemon's
# architecture, which on an arm64 laptop is not the amd64 these images publish
# as — and an image loaded for the wrong one fails at container start with an
# exec format error, not at load. The published cpu-pytorch manifest carries
# linux/amd64 only, so the environment image can only be pulled for an amd64
# node (what CI runs). Override for the other builds deliberately.
DEV_ENV_PLATFORM ?= linux/$(shell uname -m | sed -e 's/x86_64/amd64/' -e 's/aarch64/arm64/')
# Where helm-e2e-images puts the host-compiled binaries it packages. The
# Dockerfiles in hack/e2e/ copy only the binary their build context carries, so
# nothing else in the tree is sent to the daemon.
HELM_E2E_BIN_DIR ?= $(LOCALBIN)/helm-e2e-bin
HELM_E2E_GOOS = $(firstword $(subst /, ,$(DEV_ENV_PLATFORM)))
# GOARCH is the second component; a platform variant (linux/amd64/v3) is not a
# Go architecture and is passed only to the container build.
HELM_E2E_GOARCH = $(word 2,$(subst /, ,$(DEV_ENV_PLATFORM)))
# permissionInitImage in internal/controller/assets.go: the busybox the
# workspace-ownership init container runs. Read out of the source rather than
# restated, so a change there cannot leave this loading a reference nothing pulls:
# the init container fails closed, so the environment would never start.
#
# The pattern allows a leading `var`, like ACTIVITY_AGENT_IMAGE: the chart
# overrides the reference at install time, so it is a variable, not a const.
PERMISSION_INIT_IMAGE ?= $(shell sed -n 's/^[[:space:]]*\(var[[:space:]]*\)\{0,1\}permissionInitImage[[:space:]]*=[[:space:]]*"\(.*\)"$$/\2/p' internal/controller/assets.go)
# What the images below are built FROM: `<the Dockerfile's build arg>=<the
# platform registry's copy, pinned by digest>=<the upstream reference that copy
# mirrors>`. The copies live in the shared mirrors project, each repo named for
# the upstream reference it holds — so the middle field reads as the third with
# harbor.isuanova.com/mirrors/ prefixed.
#
# Every Dockerfile defaults its base to upstream and takes it as a --build-arg,
# the way APT_MIRROR and PIP_INDEX_URL already work in cubestack-images — a laptop
# build, and the offline deployment in docs/design/devenv-images/decision.md §5,
# must not be made to need harbor. It is this middle field the e2e substitutes, so
# pulls come from the registry the runner reaches instead of Docker Hub and GCR.
# The third field is what hack/mirror-e2e-images.sh copies to it.
#
# The middle field names its base by tag *and* digest, and the digest is what the
# build resolves. A mirrored tag is movable — re-mirroring repoints it — so on the
# tag alone one revision could build different base layers on two days under one
# published tag, which is the reproducibility that tag is supposed to carry. The
# digest is the mirror's index digest, so a node still resolves its own platform's
# manifest and nothing here narrows what PLATFORMS can publish. GOLANG_BASE is the
# one exception: the mirror holds only golang:1.27's amd64 manifest, so that entry
# pins a single-platform digest and will not build on an arm64 host until the
# multi-arch index is pushed to it.
#
# Bumping a base is therefore a decision rather than a side effect: read the new
# digest, update it here, then re-run hack/mirror-e2e-images.sh, which fails if a
# mirrored tag no longer hashes to the digest it is listed under. The
# cubestack-images repository pins its own bases independently in
# <image>/image.mk; the two repositories' pins need not match.
#
# The build arg's name is not derivable from the reference, so it is stated
# rather than inferred. A base bumped in a Dockerfile but not here still builds;
# it just resolves upstream again, which is why hack/mirror-e2e-images.sh checks
# this list's shape rather than trusting it.
#
# One whole-line assignment on purpose: hack/mirror-e2e-images.sh reads it with a
# single-line sed, so a backslash continuation would silently truncate the map.
BASE_MIRRORS = GOLANG_BASE=harbor.isuanova.com/mirrors/docker.io/library/golang:1.27@sha256:8aa2821993207ae840ce09e4223217efcd14e01f71525db734faf4232bd59999=golang:1.27 DISTROLESS_BASE=harbor.isuanova.com/mirrors/gcr.io/distroless/static:nonroot@sha256:e2e927ec666bae08560abb3c55d0659eceabb657f56b6782ab500a9fc7f555e3=gcr.io/distroless/static:nonroot PYTHON_BASE=harbor.isuanova.com/mirrors/docker.io/library/python:3.12-alpine@sha256:c4634f578a412db396771b61b064c6e546c9d6414c7fb5b1b05d5871f1885f7b=python:3.12-alpine

# $(1) = a Dockerfile's build arg name -> the --build-arg flag that points it at
# the mirror. An image reference never contains '=', so splitting on it yields
# the three fields unambiguously.
base_arg = $(foreach m,$(filter $(1)=%,$(BASE_MIRRORS)),--build-arg $(firstword $(subst =, ,$(m)))=$(word 2,$(subst =, ,$(m))))
# Manager image for the helm e2e flow. Defaults to the same registry image as
# the top-of-file IMG default; the chart Deployment template bakes
# imagePullPolicy=IfNotPresent, so the kind-loaded image wins over the
# registry even for the :latest tag. Derives from IMG when the caller sets
# IMG explicitly (command line or environment).
ifeq ($(origin IMG),file)
HELM_E2E_IMG ?= harbor.isuanova.com/suanova/cubestack-controller-manager:latest
else
HELM_E2E_IMG ?= $(IMG)
endif
# Split on the LAST colon so registries with a port (reg:5000/img:tag) work.
HELM_E2E_IMAGE_REPO = $(shell echo '$(HELM_E2E_IMG)' | sed -E 's/:[^:]*$$//')
HELM_E2E_IMAGE_TAG = $(shell echo '$(HELM_E2E_IMG)' | sed -E 's/^.*://')

# The cluster bootstrap is a graph of independent pieces rather than one serial
# recipe, so `make helm-e2e-install -jN` creates the cluster once and then lets
# the Envoy Gateway chain, MetalLB, the LeaderWorkerSet CRDs/controller and the
# workspace StorageClass proceed together. The Gateway waits for both its class
# and MetalLB because its dataplane is a LoadBalancer Service; nothing else has
# a cross-step ordering requirement.
.PHONY: helm-e2e-setup
helm-e2e-setup: helm-e2e-setup-gateway helm-e2e-setup-storage helm-e2e-setup-lws ## Create the dedicated kind cluster and platform prerequisites

.PHONY: helm-e2e-setup-kind
helm-e2e-setup-kind: ## Create the dedicated kind cluster for helm e2e if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { echo "Kind is not installed. Please install Kind manually."; exit 1; }
	@if $(KIND) get clusters | grep -Fxq "$(KIND_CLUSTER_HELM)"; then \
		echo "Kind cluster '$(KIND_CLUSTER_HELM)' already exists. Skipping creation."; \
	else \
		echo "Creating Kind cluster '$(KIND_CLUSTER_HELM)'..."; \
		$(KIND) create cluster --name $(KIND_CLUSTER_HELM); \
	fi

.PHONY: helm-e2e-setup-crds
helm-e2e-setup-crds: helm-e2e-setup-kind
	@echo "Installing gateway-api CRDs (the manager watches Gateway/HTTPRoute/TCPRoute)..." ; \
	GW_VER="$$(awk '$$1=="sigs.k8s.io/gateway-api" {print $$2}' go.mod)"; \
	[ -n "$$GW_VER" ] || { echo "sigs.k8s.io/gateway-api not found in go.mod"; exit 1; }; \
	go mod download sigs.k8s.io/gateway-api; \
	GW_CRD_DIR="$$(go env GOMODCACHE)/sigs.k8s.io/gateway-api@$${GW_VER}/config/crd/standard"; \
	[ -d "$$GW_CRD_DIR" ] || { echo "gateway-api CRD dir not found: $${GW_CRD_DIR}"; exit 1; }; \
	$(HELM_E2E_KUBECTL) apply -f "$${GW_CRD_DIR}"
	@mkdir -p "$(LOCALBIN)" ; \
	[ -f "$(ENVOY_GATEWAY_CHART_TGZ)" ] || { \
		echo "Fetching the Envoy Gateway chart $(ENVOY_GATEWAY_VERSION) once for both phases below..." ; \
		TMP="$$(mktemp -d)" ; \
		$(HELM) pull $(ENVOY_GATEWAY_CHART) --version $(ENVOY_GATEWAY_VERSION) -d "$$TMP" >/dev/null ; \
		mv "$$TMP"/*.tgz "$(ENVOY_GATEWAY_CHART_TGZ)" ; \
		rmdir "$$TMP" ; \
	}
	# The Envoy Gateway bundle also carries the gateway-api CRDs, and installing
	# those here is denied by gateway-api's own safe-upgrades VAP: the step above
	# already installed the standard channel from the pinned go module. Keep only
	# the group the chart's objects belong to.
	# --server-side is required, not stylistic: the envoyproxies and
	# securitypolicies CRDs are too big for client-side apply's 256KB
	# last-applied-configuration annotation.
	@echo "Installing Envoy Gateway CRDs (the platform prerequisite's API surface)..." ; \
	$(HELM) show crds "$(ENVOY_GATEWAY_CHART_TGZ)" \
		| awk 'BEGIN { buf = "---\n" } /^---[[:space:]]*$$/ { if (keep) printf "%s", buf; buf = "---\n"; keep = 0; next } \
			{ buf = buf $$0 "\n"; if ($$0 == "  group: gateway.envoyproxy.io") keep = 1 } \
			END { if (keep) printf "%s", buf }' \
		| $(HELM_E2E_KUBECTL) apply --server-side -f -

.PHONY: helm-e2e-setup-envoy-gateway
helm-e2e-setup-envoy-gateway: helm-e2e-setup-crds
	# The CRDs above are the API surface; this is the controller that programs
	# the Gateway. Without it the platform Gateway applied below is accepted by
	# the API server and never served, so nothing an environment publishes is
	# reachable.
	# --skip-crds is required: the chart's crds/ also carries the gateway-api
	# CRDs installed from the pinned go module above, and re-applying those is
	# denied by gateway-api's own safe-upgrades ValidatingAdmissionPolicy.
	# 8m rather than 5m: the chart's certgen Job pulls its image from the
	# registry mirror, and a successful install already takes ~4m under CI load.
	@echo "Installing the Envoy Gateway controller for the platform Gateway..." ; \
	$(HELM) upgrade --install eg "$(ENVOY_GATEWAY_CHART_TGZ)" \
		--set deployment.envoyGateway.image.repository=$(ENVOY_GATEWAY_IMAGE_REPO) \
		--set deployment.envoyGateway.image.tag=$(ENVOY_GATEWAY_IMAGE_TAG) \
		--kube-context kind-$(KIND_CLUSTER_HELM) \
		--namespace $(ENVOY_GATEWAY_NAMESPACE) --create-namespace \
		--skip-crds --wait --timeout 8m ; \
	$(HELM_E2E_KUBECTL) rollout status deployment/envoy-gateway -n $(ENVOY_GATEWAY_NAMESPACE) --timeout=3m

.PHONY: helm-e2e-setup-gatewayclass
helm-e2e-setup-gatewayclass: helm-e2e-setup-envoy-gateway
	# The class that says what the dataplane is. A GatewayClass with no
	# parametersRef still works, but gets Envoy Gateway's built-in defaults; the
	# e2e points it at the EnvoyProxy above so the proxy Service is a
	# LoadBalancer MetalLB can address. Waits for Accepted=True, which is where a
	# missing or malformed parametersRef surfaces rather than at the first
	# unreachable endpoint.
	@echo "Applying the GatewayClass + EnvoyProxy prerequisite..." ; \
	sed "s#__ENVOY_PROXY_IMAGE__#$(ENVOY_PROXY_IMAGE)#" test/e2e/assets/envoyproxy-gatewayclass.yaml \
		| $(HELM_E2E_KUBECTL) apply -f - && \
	$(HELM_E2E_KUBECTL) wait --for=condition=Accepted gatewayclass/eg --timeout=2m

.PHONY: helm-e2e-setup-metallb
helm-e2e-setup-metallb: helm-e2e-setup-kind
	# Before the Gateway, because the Gateway needs it: the e2e EnvoyProxy's
	# Service is a LoadBalancer, and with nothing to assign an address the
	# dataplane never comes up and the Gateway parks at Programmed=False
	# (AddressNotAssigned) for as long as you care to wait. Installing it here
	# lets it proceed in parallel with the Envoy Gateway install.
	@echo "Installing MetalLB (the address the Gateway's dataplane is reachable on)..." ; \
	KIND_CLUSTER_HELM="$(KIND_CLUSTER_HELM)" KUBECTL="$(KUBECTL)" DOCKER="$(CONTAINER_TOOL)" hack/install-metallb.sh

.PHONY: helm-e2e-setup-gateway
helm-e2e-setup-gateway: helm-e2e-setup-gatewayclass helm-e2e-setup-metallb
	# The Gateway itself, which the chart no longer ships: without one there is
	# nothing for the manager to publish InferenceService routes to or to attach
	# environment ListenerSets to, and verify-devenv.sh has no address to reach an
	# environment at. The asset is the shape the chart README documents as a
	# platform prerequisite, applied here so the cluster the e2e runs against
	# looks like one that followed it. Waits for Programmed, not just Accepted:
	# the class controller accepting the object only means Envoy Gateway took it
	# on, not that the dataplane behind it is up — and the verifies below need it
	# serving. MetalLB is a prerequisite of this target for the same wait's sake:
	# the e2e EnvoyProxy's Service is a LoadBalancer, so without it Envoy Gateway
	# parks the Gateway at Programmed=False (AddressNotAssigned) and this never
	# passes.
	@echo "Applying the platform Gateway + ClientTrafficPolicy..." ; \
	$(HELM_E2E_KUBECTL) apply -f test/e2e/assets/gateway.yaml && \
	$(HELM_E2E_KUBECTL) wait --for=condition=Accepted gateway/cubestack-gateway \
		-n $(ENVOY_GATEWAY_NAMESPACE) --timeout=2m && \
	$(HELM_E2E_KUBECTL) wait --for=condition=Programmed gateway/cubestack-gateway \
		-n $(ENVOY_GATEWAY_NAMESPACE) --timeout=3m

.PHONY: helm-e2e-setup-storage
helm-e2e-setup-storage: helm-e2e-setup-kind
	# kind installs local-path-provisioner with the cluster; wait for it before
	# the script below asks whether it is Available, so this can run beside the
	# rest of the bootstrap instead of after it.
	@echo "Waiting for kind's local-path provisioner..." ; \
	$(HELM_E2E_KUBECTL) rollout status deployment/local-path-provisioner \
		-n local-path-storage --timeout=2m
	# kind ships no cephfs; this gives the name the controller hardcodes to a
	# provisioner kind already has, configured for the ReadWriteMany the
	# workspace claim asks for. See the script for why a StorageClass alone is
	# not enough.
	@echo "Creating the workspace StorageClass..." ; \
	KIND_CLUSTER_HELM="$(KIND_CLUSTER_HELM)" KUBECTL="$(KUBECTL)" \
		hack/install-workspace-storageclass.sh

.PHONY: helm-e2e-setup-lws
helm-e2e-setup-lws: helm-e2e-setup-kind
	# The manager registers a LeaderWorkerSet watch unconditionally, and
	# controller-runtime aborts startup when a watched kind is not served, so
	# the CRDs are installed even when the conformance job skips the controller.
	# Only InferenceService tests create LeaderWorkerSets, and conformance never
	# does, so HELM_E2E_INFERENCE=0 stops after the CRDs.
	@if [ "$(HELM_E2E_INFERENCE)" = "0" ]; then \
		echo "Installing LeaderWorkerSet CRDs only (HELM_E2E_INFERENCE=0 skips the controller)..." ; \
		LWS_VER="$$(awk '$$1=="sigs.k8s.io/lws" {print $$2}' go.mod)"; \
		[ -n "$$LWS_VER" ] || { echo "sigs.k8s.io/lws not found in go.mod"; exit 1; }; \
		go mod download sigs.k8s.io/lws; \
		LWS_CRD_DIR="$$(go env GOMODCACHE)/sigs.k8s.io/lws@$${LWS_VER}/config/crd/bases"; \
		[ -d "$$LWS_CRD_DIR" ] || { echo "lws CRD dir not found: $${LWS_CRD_DIR}"; exit 1; }; \
		$(HELM_E2E_KUBECTL) apply --server-side -f "$${LWS_CRD_DIR}"; \
	else \
		echo "Provisioning the upstream LeaderWorkerSet controller (image from the platform registry, manifests from the pinned lws go module)..." ; \
		KIND_CLUSTER_HELM="$(KIND_CLUSTER_HELM)" KIND="$(KIND)" KUBECTL="$(KUBECTL)" hack/install-lws-controller.sh ; \
	fi

# Everything below needs a docker daemon and nothing needs a cluster, so the
# pieces can run while helm-e2e-setup is still building the cluster. The load
# is the only part that needs the cluster and it lives in
# helm-e2e-images-load, which waits for both helm-e2e-setup and every piece
# here. Serially this is still correct: it is an ordering that permits overlap,
# not one that requires it. CI runs `helm-e2e-install -j6` so the cluster
# bootstrap, the Go image builds, the echo build and the image pulls overlap.
.PHONY: helm-e2e-images
helm-e2e-images: helm-e2e-images-build helm-e2e-images-echo helm-e2e-images-pull ## Build the manager and activity-agent images, build the echo image when needed, and pull the environment and init container images (needs a docker daemon, no cluster)

# The Go binaries are built on the host rather than inside the golang base. CI's
# setup-go action restores the module and build caches, so the compile here has
# everything warm; the production Dockerfiles' builder stage has neither cache
# and pays a full `go build -a` on every run. The packaging Dockerfiles under
# hack/e2e/ copy just the one binary from this directory and use the same
# distroless base the production images do.
.PHONY: helm-e2e-images-build
helm-e2e-images-build:
	@[ -n "$(ACTIVITY_AGENT_IMAGE)" ] || { echo "activityAgentImage not found in internal/controller/assets.go"; exit 1; }
	@mkdir -p "$(HELM_E2E_BIN_DIR)"
	CGO_ENABLED=0 GOOS=$(HELM_E2E_GOOS) GOARCH=$(HELM_E2E_GOARCH) \
		go build -ldflags "-X github.com/suanova/cubestack/internal/controller.activityAgentImage=$(ACTIVITY_AGENT_IMAGE)" \
		-o "$(HELM_E2E_BIN_DIR)/manager" ./cmd/main.go
	# The idle-timeout sidecar, built to name the same reference the manager
	# above was just built to name.
	CGO_ENABLED=0 GOOS=$(HELM_E2E_GOOS) GOARCH=$(HELM_E2E_GOARCH) \
		go build -o "$(HELM_E2E_BIN_DIR)/activity-agent" ./cmd/activity-agent/main.go
	$(CONTAINER_TOOL) build --platform $(DEV_ENV_PLATFORM) $(call base_arg,DISTROLESS_BASE) \
		-f hack/e2e/Dockerfile.manager -t $(HELM_E2E_IMG) "$(HELM_E2E_BIN_DIR)"
	$(CONTAINER_TOOL) build --platform $(DEV_ENV_PLATFORM) $(call base_arg,DISTROLESS_BASE) \
		-f hack/e2e/Dockerfile.activity-agent -t $(ACTIVITY_AGENT_IMAGE) "$(HELM_E2E_BIN_DIR)"

.PHONY: helm-e2e-images-echo
helm-e2e-images-echo:
	@if [ "$(HELM_E2E_INFERENCE)" = "0" ]; then \
		echo "HELM_E2E_INFERENCE=0: skipping the echo image (only InferenceService uses it)"; \
	elif [ -f test/e2e/assets/echo/Dockerfile ]; then \
		$(CONTAINER_TOOL) build --platform $(DEV_ENV_PLATFORM) $(call base_arg,PYTHON_BASE) \
			-f test/e2e/assets/echo/Dockerfile -t $(ECHO_IMG) test/e2e/assets/echo; \
	else \
		echo "echo image not present yet (created by a later task) — skipping echo build"; \
	fi

.PHONY: helm-e2e-images-pull
helm-e2e-images-pull:
	# The init container's image is hardcoded in the controller, so the tag has to
	# be the one it names; upstream busybox carries the same tag, so pulling the
	# platform registry's copy needs no re-tagging. Its tag is an immutable
	# version rather than :latest, so the default IfNotPresent policy takes the
	# local copy once it is loaded and the init container starts with no registry
	# round trip.
	@[ -n "$(PERMISSION_INIT_IMAGE)" ] || { echo "permissionInitImage not found in internal/controller/assets.go"; exit 1; } ; \
	echo "Pulling $(PERMISSION_INIT_IMAGE) (busybox, for the workspace init container)..." ; \
	for attempt in 1 2 3; do \
		$(CONTAINER_TOOL) pull --platform "$(DEV_ENV_PLATFORM)" "$(PERMISSION_INIT_IMAGE)" && break ; \
		if [ $$attempt -eq 3 ]; then exit 1; fi ; \
		echo "Pull failed (attempt $$attempt/3); retrying..." ; \
		sleep 10 ; \
	done
	# The environment's own image, pulled from Harbor (see DEV_ENV_IMAGE). Only
	# the cpu-pytorch image is involved — the environment is a jupyter one, and the
	# same image serves ssh from the controller's CUBSTACK_TYPE, since its
	# entrypoint starts sshd when the operator mounts the ssh material; the
	# vendor images are neither built nor pulled. The repository is anonymously
	# readable, so no registry login is needed.
	@for attempt in 1 2 3; do \
		$(CONTAINER_TOOL) pull --platform "$(DEV_ENV_PLATFORM)" "$(DEV_ENV_IMAGE_SOURCE)" && break ; \
		if [ $$attempt -eq 3 ]; then exit 1; fi ; \
		echo "Pull failed (attempt $$attempt/3); retrying..." ; \
		sleep 10 ; \
	done
	$(CONTAINER_TOOL) tag "$(DEV_ENV_IMAGE_SOURCE)" "$(DEV_ENV_IMAGE)"

.PHONY: helm-e2e-images-load
helm-e2e-images-load: helm-e2e-setup helm-e2e-images ## Load the built and pulled images into the kind cluster
	# The echo image is skipped when HELM_E2E_INFERENCE=0 or its Dockerfile is
	# absent, so the load skips on the same conditions. The helper saves each
	# image for the node's platform first: kind's own docker-image path re-exports
	# whatever multi-arch index the tag carries, which the node cannot import when
	# the other platforms were never fetched (see hack/load-image-into-kind.sh).
	@images="$(HELM_E2E_IMG) $(ACTIVITY_AGENT_IMAGE) $(PERMISSION_INIT_IMAGE) $(DEV_ENV_IMAGE)"; \
	if [ "$(HELM_E2E_INFERENCE)" != "0" ] && [ -f test/e2e/assets/echo/Dockerfile ]; then images="$(ECHO_IMG) $$images"; fi; \
	KIND="$(KIND)" DOCKER="$(CONTAINER_TOOL)" \
		hack/load-image-into-kind.sh "$(KIND_CLUSTER_HELM)" $$images

# The codegen prerequisites below are for someone running this target against a
# tree they just edited. CI already runs the same three targets — `generate-check`
# in the generate-drift job — and the same govet, since golangci-lint enables it,
# in the lint job; both are gated by the identical `changes` filter, so neither
# can be skipped when this one runs. Running them here as well only moves their
# cost onto the job that is already the critical path: ~107s, mostly `go vet ./...`
# compiling every package with a cold build cache. Set to 0 to skip them.
# The CRD sync is not in this list and runs either way: the chart's crds/ is not
# committed, so nothing else produces it.
HELM_E2E_CODEGEN ?= 1
ifeq ($(HELM_E2E_CODEGEN),1)
HELM_E2E_CODEGEN_TARGETS := helm-e2e-codegen

# One step, not four prerequisites. `manifests` writes config/crd/bases and `generate`
# writes zz_generated.*.go; this run has two readers of what they wrote — the CRD sync,
# which copies that directory into the chart, and fmt/vet, which compile the package.
# Nothing in a flat prerequisite list orders a reader after its writer: under -j make
# starts whichever of them a free slot reaches first, so `manifests` can be halfway
# through rewriting a CRD at the moment the sync copies it. One serial step removes the
# question. -j1 rather than a plain `$(MAKE)`: a sub-make joins the parent's jobserver
# and would stay parallel.
.PHONY: helm-e2e-codegen
helm-e2e-codegen:
	$(MAKE) -j1 manifests generate fmt vet
endif

# The host builds compile the zz_generated files `generate` writes; order them
# after codegen so a parallel install cannot read a partly written file.
helm-e2e-images-build: $(HELM_E2E_CODEGEN_TARGETS)

.PHONY: helm-e2e-crds-sync
# The CRD sync as helm-e2e-install needs it: after the codegen, never beside it. It is a
# target of its own rather than an edge on helm-crds-sync because helm-package needs that
# one, and packaging a chart has no business regenerating Go code — least of all on a knob
# named HELM_E2E_*. Expressing the ordering as an edge is what makes it hold under -j;
# listing both as prerequisites of one target would not.
helm-e2e-crds-sync: $(HELM_E2E_CODEGEN_TARGETS)
	$(MAKE) helm-crds-sync

.PHONY: helm-e2e-install
# helm-e2e-images-load is the join point: it needs the cluster (helm-e2e-setup) and the
# images (helm-e2e-images), and loads only once both exist — so under -j those two run
# together and nothing loads into a cluster that is still being created.
helm-e2e-install: helm-e2e-setup helm-e2e-images-load helm-e2e-crds-sync ## Install the operator via helm into the dedicated kind cluster
	# The console proxy's Deployment mounts the portal's session Secret; this
	# harness installs the operator chart alone, so seed the same Secret the
	# portal chart would create or the proxy pod never leaves ContainerCreating.
	@echo "Creating the throwaway portal session secret the console proxy reads..." ; \
	$(HELM_E2E_KUBECTL) create namespace $(HELM_NAMESPACE) --dry-run=client -o yaml | $(HELM_E2E_KUBECTL) apply -f - >/dev/null && \
	$(HELM_E2E_KUBECTL) create secret generic cubestack-portal-session-secret -n $(HELM_NAMESPACE) \
		--from-literal=session-secret=$$(openssl rand -hex 32) \
		--dry-run=client -o yaml | $(HELM_E2E_KUBECTL) apply -f - >/dev/null
	$(HELM_E2E_HELM) upgrade --install $(HELM_RELEASE) $(HELM_CHART_DIR) \
		--namespace $(HELM_NAMESPACE) --create-namespace \
		--set image.repository=$(HELM_E2E_IMAGE_REPO) \
		--set image.tag=$(HELM_E2E_IMAGE_TAG) \
		--wait --timeout 5m
	@echo "manager rollout status:"
	$(HELM_E2E_KUBECTL) rollout status deployment/cubestack-controller-manager -n $(HELM_NAMESPACE) --timeout=3m

.PHONY: helm-e2e-crd-check
helm-e2e-crd-check: ## Verify chart CRDs plus the prerequisite lws/gateway CRDs, VAPs and RBAC (phase-1 acceptance)
	@set -e; \
	echo "CRDs:"; $(HELM_E2E_KUBECTL) get crd | grep -E "ai\.cubestack\.io|ipam\.cubestack\.io|leaderworkerset\.x-k8s\.io|disaggregatedset\.x-k8s\.io"; \
	for crd in devenvironments.ai.cubestack.io inferenceruntimeprofiles.ai.cubestack.io inferenceservices.ai.cubestack.io modelversions.ai.cubestack.io ippools.ipam.cubestack.io ipclaims.ipam.cubestack.io leaderworkersets.leaderworkerset.x-k8s.io disaggregatedsets.disaggregatedset.x-k8s.io disaggregatedsetrolescalers.disaggregatedset.x-k8s.io; do \
		$(HELM_E2E_KUBECTL) get crd $$crd >/dev/null || { echo "MISSING CRD: $$crd"; exit 1; }; \
	done; \
	echo "VAPs:"; $(HELM_E2E_KUBECTL) get validatingadmissionpolicy | grep -E "modelversions|inferenceservices|inferenceruntimeprofiles"; \
	echo "VAP bindings:"; $(HELM_E2E_KUBECTL) get validatingadmissionpolicybinding | grep -E "modelversions|inferenceservices|inferenceruntimeprofiles"; \
	echo "RBAC:"; $(HELM_E2E_KUBECTL) get clusterrole cubestack-manager-role >/dev/null; \
	$(HELM_E2E_KUBECTL) get clusterrole cubestack-metrics-reader >/dev/null; \
	$(HELM_E2E_KUBECTL) get clusterrolebinding cubestack-manager-rolebinding >/dev/null; \
	$(HELM_E2E_KUBECTL) get sa cubestack-controller-manager -n $(HELM_NAMESPACE) >/dev/null; \
	$(HELM_E2E_KUBECTL) auth can-i update devenvironments.ai.cubestack.io \
		--as=system:serviceaccount:$(HELM_NAMESPACE):cubestack-controller-manager -n $(HELM_NAMESPACE) | grep -qx yes \
		|| { echo "manager SA cannot update DevEnvironments (the controller adds and removes its finalizer with Update)"; exit 1; }; \
	for verb in patch update; do \
		$(HELM_E2E_KUBECTL) auth can-i $$verb inferenceservices.ai.cubestack.io \
			--as=system:serviceaccount:$(HELM_NAMESPACE):cubestack-controller-manager -n $(HELM_NAMESPACE) | grep -qx yes \
			|| { echo "manager SA cannot $$verb InferenceServices (the controller adds its catalog finalizer with Patch and removes it with Update)"; exit 1; }; \
	done; \
	echo "platform Gateway the chart points at (the release does not create it):"; \
	$(HELM_E2E_KUBECTL) get gateway cubestack-gateway -n $(ENVOY_GATEWAY_NAMESPACE) >/dev/null \
		|| { echo "MISSING: no platform Gateway in $(ENVOY_GATEWAY_NAMESPACE) — the chart expects one to exist (chart README, Prerequisites)"; exit 1; }
	# The chart ships no Gateway and no ClientTrafficPolicy: the platform owns
	# both, and the asset helm-e2e-setup applied stands in for it. Either object
	# appearing in the release namespace means a template outlived the removal.
	# No EnvoyProxy here either: a Gateway carrying one of its own replaces its
	# class's provider config rather than merging with it, so a release-shipped
	# one would silently override whatever the platform configured for the class.
	@set -e; \
	for kind in gateway clienttrafficpolicy; do \
		[ -z "$$($(HELM_E2E_KUBECTL) get $$kind -n $(HELM_NAMESPACE) -o name 2>/dev/null)" ] \
			|| { echo "the release created a $$kind in $(HELM_NAMESPACE): the chart must ship neither"; exit 1; }; \
	done; \
	[ -z "$$($(HELM_E2E_KUBECTL) get envoyproxy -n $(HELM_NAMESPACE) -o name 2>/dev/null)" ] \
		|| { echo "the release shipped an EnvoyProxy of its own — the dataplane belongs to the GatewayClass"; exit 1; }; \
	[ -z "$$($(HELM_E2E_KUBECTL) get gateway cubestack-gateway -n $(ENVOY_GATEWAY_NAMESPACE) -o jsonpath='{.spec.infrastructure}')" ] \
		|| { echo "Gateway/cubestack-gateway carries spec.infrastructure: the dataplane belongs to the GatewayClass's EnvoyProxy"; exit 1; }; \
	$(HELM_E2E_KUBECTL) get deploy cubestack-controller-manager -n $(HELM_NAMESPACE) -o jsonpath='{.spec.template.spec.containers[0].args}' \
		| grep -q -- "--gateway-name=cubestack-gateway" \
		|| { echo "the manager was not told the Gateway's name: gateway.name must reach --gateway-name, or it publishes through a Gateway that is not there"; exit 1; }; \
	$(HELM_E2E_KUBECTL) get deploy cubestack-controller-manager -n $(HELM_NAMESPACE) -o jsonpath='{.spec.template.spec.containers[0].args}' \
		| grep -q -- "--gateway-namespace=$(ENVOY_GATEWAY_NAMESPACE)" \
		|| { echo "the manager was not told where the Gateway is: --gateway-namespace must render gateway.namespace ($(ENVOY_GATEWAY_NAMESPACE)), or it looks for the object in another namespace"; exit 1; }; \
	echo "schema validation (invalid MV must be rejected):"; \
	if printf '%s\n' 'apiVersion: ai.cubestack.io/v1alpha1' 'kind: ModelVersion' 'metadata:' '  name: e2e-invalid-should-fail' 'spec:' '  model: x' | $(HELM_E2E_KUBECTL) apply -f -; then \
		echo "ERROR: invalid ModelVersion was accepted — CRD schema not enforced"; \
		exit 1; \
	fi
	@echo "helm-e2e-crd-check: OK"

.PHONY: helm-e2e-verify
helm-e2e-verify: helm-e2e-setup helm-e2e-install ## Full gpu-less happy path: ISVC to Ready=True with rendered-arg assertion
	@set -e; \
	KIND_NODE="$$($(KIND) get nodes --name $(KIND_CLUSTER_HELM) 2>/dev/null || echo $(KIND_CLUSTER_HELM)-control-plane)"; \
	echo "pre-creating the HostPath model directory on the kind node (HostPathDirectory)"; \
	docker exec $$KIND_NODE mkdir -p /mnt/cubestack-e2e-model; \
	$(HELM_E2E_KUBECTL) create ns demo --dry-run=client -o yaml | $(HELM_E2E_KUBECTL) apply -f - >/dev/null; \
	$(HELM_E2E_KUBECTL) apply -f test/e2e/assets/modelversion.yaml >/dev/null; \
	$(HELM_E2E_KUBECTL) apply -f test/e2e/assets/inferenceruntimeprofile.yaml >/dev/null; \
	$(HELM_E2E_KUBECTL) apply -f test/e2e/assets/inferenceservice.yaml >/dev/null; \
	echo "waiting for the rendered override to reach the pod logs (up to 4m)..."; \
	# Poll-before-wait is deliberate: the log poll guarantees a pod from this \
	# spec exists before kubectl wait, which would otherwise early-return on a \
	# stale Ready=True from a previous spec. Do not reorder. \
	POD=""; \
	for i in $$(seq 1 80); do \
		for p in $$($(HELM_E2E_KUBECTL) get pods -n demo -l leaderworkerset.sigs.k8s.io/name=e2e-service-router -o jsonpath='{.items[*].metadata.name}' 2>/dev/null); do \
			if $(HELM_E2E_KUBECTL) logs -n demo $$p 2>/dev/null | grep -q "ECHO_ARGV:--verbosity=9"; then POD=$$p; break 2; fi; \
		done; \
		sleep 3; \
	done; \
	[ -n "$$POD" ] || { echo "rendered arg --verbosity=9 not found in any e2e-service-router pod log within 4m"; $(HELM_E2E_KUBECTL) get pods -n demo; exit 1; }; \
	echo "rendered arg asserted in pod $$POD"; \
	echo "waiting for ISVC Ready (gpu-less, up to 4m)..."; \
	$(HELM_E2E_KUBECTL) wait --for=condition=Ready inferenceservice/e2e-service -n demo --timeout=4m; \
	echo "condition dump:"; \
	$(HELM_E2E_KUBECTL) get inferenceservice e2e-service -n demo -o jsonpath='{range .status.conditions[*]}{.type}={.status} {end}'; echo; \
	echo "asserting hostPath volume mount:"; \
	$(HELM_E2E_KUBECTL) get pod -n demo $$POD -o jsonpath='{range .spec.volumes[*]}{.name}={.hostPath.path}{"\n"}{end}' | grep -q "/mnt/cubestack-e2e-model" || { echo "hostPath volume missing"; exit 1; }; \
	$(HELM_E2E_KUBECTL) get endpoints -n demo e2e-service-router -o jsonpath='{.subsets[0].addresses}' | grep -q . || { echo "no ready endpoints"; exit 1; }; \
	echo "helm-e2e-verify: OK"

# Takes no prerequisites, like helm-e2e-crd-check: it asserts against a cluster a
# previous target built. Depending on helm-e2e-install here would re-run setup,
# the image pulls and the chart install a third time in the one CI job that runs
# all of them.
.PHONY: helm-e2e-devenv-verify
helm-e2e-devenv-verify: ## Create a real DevEnvironment and assert Jupyter and SSH answer through the Gateway's VIP
	KIND_CLUSTER_HELM="$(KIND_CLUSTER_HELM)" KUBECTL="$(KUBECTL)" DEV_ENV_IMAGE="$(DEV_ENV_IMAGE)" \
		hack/verify-devenv.sh

# The conformance suite's CPU selection by label. It is the whole matrix minus the
# eight vendor rows (test/e2e/devenv_conformance_test.go's `environments`), so every
# environment it brings up runs the one image helm-e2e-images-load put on the node.
# A new vendor row has to be added here too. A row that leaks fails loudly rather
# than silently: its image is not on the node, so the pull fails and the
# environment never starts.
#
# The two cases elsewhere that name a vendor image — E1 and N4 — are not excluded
# by this: E1 is refused before a workload is rendered and N4's pod is
# unschedulable, so neither pulls.
#
# The idle-timeout case is included too. Its sidecar is a second image, so
# helm-e2e-images builds it and helm-e2e-images-load puts it on the node under
# the reference the manager names; the sidecar's IfNotPresent policy — the
# manager's own — then takes that copy. No capability label is needed.
#
# The shard expressions. A spec runs in its tier's shard unless it carries a
# shard label (devenv.LabelShard), which moves it; negating the other two is
# what makes that a move rather than a copy into two shards at once.
DEVENV_E2E_SHARD_p0 = (p0 || shard:p0) && !shard:p1 && !shard:p2
DEVENV_E2E_SHARD_p1 = (p1 || shard:p1) && !shard:p0 && !shard:p2
DEVENV_E2E_SHARD_p2 = (p2 || shard:p2) && !shard:p0 && !shard:p1

# One line, because Ginkgo's tokenizer skips spaces but not a newline: a
# backslash continuation would put one inside the filter.
DEVENV_E2E_CPU_LABELS ?= devenv-conformance && !image:maca-pytorch-ssh && !image:maca-pytorch-jupyter && !image:cuda-pytorch-ssh && !image:cuda-pytorch-jupyter && !image:ppu-pytorch-ssh && !image:ppu-pytorch-jupyter && !image:rocm-pytorch-ssh && !image:rocm-pytorch-jupyter$(if $(DEVENV_E2E_PRIORITY), && $(DEVENV_E2E_SHARD_$(DEVENV_E2E_PRIORITY)))

# Optional shard, `p0`, `p1` or `p2`. Every spec in the selection above runs in
# exactly one of them (96, 84 and 13 of them today), so the shards partition
# it: CI runs one job per shard, in parallel, and the suite's wall time is the
# longest leg rather than the whole. Empty runs the selection in one pass. A
# spec that names no shard would silently not run, which is why the split is
# stated as a partition rather than a filter; an unknown value here leaves the
# filter unterminated, and Ginkgo refuses that rather than selecting nothing.
DEVENV_E2E_PRIORITY ?=
# go test's hard stop for that selection, and how long one environment gets to
# reach Running. The latter is well under the suite's 20m default because the
# image is on the node: past a few seconds, a bring-up that is still going is
# stuck rather than pulling.
DEVENV_E2E_CPU_TIMEOUT      ?= 60m
DEVENV_E2E_CPU_UP_TIMEOUT   ?= 6m
# The registry the suite composes image references from, read out of DEV_ENV_IMAGE
# so the suite and verify-devenv.sh cannot point at different registries. The
# repository and tag are the suite's own catalogue: only the host is shared.
DEV_ENV_IMAGE_REGISTRY ?= $(firstword $(subst /, ,$(DEV_ENV_IMAGE)))

# Takes no prerequisites, like helm-e2e-devenv-verify and helm-e2e-crd-check: it
# asserts against the cluster a previous target built. DEVENV_E2E_TAG is what
# makes Image.Ref() name the loaded copy, and a non-latest tag is also what makes
# Kubernetes default imagePullPolicy to IfNotPresent — so the node's copy is used
# without a registry round trip. Together with DEVENV_E2E_PRELOADED_IMAGES there
# is no credential to copy, which is why no Secret has to exist in the cluster.
#
# KUBECONFIG is the kind cluster's own, not the ambient one: every other helm-e2e
# target names its cluster with --context, and the suite reads the current context
# rather than taking one, so a kubeconfig is how it is pointed at the same place.
# Without this the target would run against whichever cluster the caller happens
# to be on.
#
# DEVENV_E2E_PRIORITY narrows the selection to one shard (`p0`, `p1` or `p2`);
# empty means the whole selection. CI sets it once per parallel job.
#
# -ginkgo.v prints each spec's duration. It is what gives a CI run per-spec
# timings, and the shard partition above is balanced against them rather than
# guessed from the suite total.
.PHONY: helm-e2e-devenv-conformance
helm-e2e-devenv-conformance: ## Run the CPU-image conformance cases against the helm-e2e kind cluster
	@config=$$(mktemp); trap 'rm -f "$$config"' EXIT; \
	$(KIND) get kubeconfig --name $(KIND_CLUSTER_HELM) >"$$config"; \
	KUBECONFIG="$$config" \
	DEVENV_E2E=1 \
	DEVENV_E2E_ALLOW_KIND=1 \
	DEVENV_E2E_PRELOADED_IMAGES=1 \
	DEVENV_E2E_REGISTRY=$(DEV_ENV_IMAGE_REGISTRY) \
	DEVENV_E2E_TAG=$(DEV_ENV_IMAGE_TAG) \
	DEVENV_E2E_UP_TIMEOUT=$(DEVENV_E2E_CPU_UP_TIMEOUT) \
		go test -tags=e2e ./test/e2e/ -v -timeout $(DEVENV_E2E_CPU_TIMEOUT) \
		-ginkgo.v \
		-ginkgo.label-filter='$(DEVENV_E2E_CPU_LABELS)'

.PHONY: helm-e2e-uninstall
helm-e2e-uninstall: ## Uninstall the helm release; CRDs intentionally remain
	$(HELM_E2E_HELM) uninstall $(HELM_RELEASE) --namespace $(HELM_NAMESPACE)

.PHONY: helm-e2e-cleanup
helm-e2e-cleanup: ## Delete the dedicated kind cluster
	@$(KIND) delete cluster --name $(KIND_CLUSTER_HELM)

# ---- DevEnvironment conformance suite (an existing cluster, never one we build) ----
#
# Not a CI target. The helm-e2e family above builds the cluster its subject runs
# on; this one runs against a cluster someone else owns — their Gateway, their L4
# port pool, their storage class, their pulls — and creates and destroys real
# environments in a real namespace. CI invokes targets by name with no wildcard,
# so a target nothing references is inert, and this is deliberately referenced by
# nothing.
#
# The CI-owned counterpart is helm-e2e-devenv-conformance above: the same suite,
# the same specs, against the kind cluster the job built. The two are separate
# targets because the cluster is — this one's preflight refuses a kind context,
# and that one hands the suite the opt-ins a preloaded, self-built cluster needs.
#
#   make -C operator devenv-e2e KUBECONFIG=~/.kube/kubeconfig.cs3
#   make -C operator devenv-e2e-list
#   make -C operator devenv-e2e-cleanup KUBECONFIG=~/.kube/kubeconfig.cs3
#
# KUBECONFIG falls through to the ambient one, and the targets pass it explicitly
# rather than using --context: the point is to run against whichever cluster the
# caller names, including one not in the kubeconfig's context list.
#
# DEVENV_E2E_LABELS is a Ginkgo label filter and the only selection mechanism —
# there is no per-family or per-case variable, because Ginkgo's filter language
# already has one:
#
#   DEVENV_E2E_LABELS='devenv-conformance && p0'
#   DEVENV_E2E_LABELS='devenv-conformance && identity:root'
#   DEVENV_E2E_LABELS='devenv-conformance && image:cpu-pytorch-jupyter'
#
# It duplicates the constants in test/e2e/devenv/labels.go, which a Makefile cannot
# import. Keep the two adjacent in review and do not add a third copy.
#
# Everything else the suite needs comes from the environment, which make passes
# through to the recipe — it is not repeated here because the file that declares
# each one also declares its default. The one worth knowing about: DEVENV_E2E_PROXY
# takes a SOCKS5 URL (socks5h://127.0.0.1:1080) for a cluster whose addresses a
# workstation reaches only through a proxy. Without it the suite dials the
# Gateway's address directly, which is right on a node and wrong here.
#
# DEVENV_E2E_TIMEOUT is go test's -timeout, and it is a hard stop rather than a
# per-case budget: when it expires the binary panics mid-run and the namespaces it
# had open are left behind (see devenv-e2e-cleanup). Sizing it is therefore about
# the whole selection, and the full twenty-environment matrix is a slow thing —
# each environment pulls its image, waits for a pod, and C4 restarts the pod and
# stops and starts the environment before its cases are done. Eight of the ten
# images are vendor builds of tens of gigabytes. The default is the full matrix
# with room to spare; a narrower filter finishes long before it and pays nothing.
DEVENV_E2E_KUBECONFIG ?= $(KUBECONFIG)
DEVENV_E2E_LABELS     ?= devenv-conformance
DEVENV_E2E_TIMEOUT    ?= 240m

.PHONY: devenv-e2e
devenv-e2e: ## Run the DevEnvironment conformance cases against an existing cluster (KUBECONFIG=...)
	DEVENV_E2E=1 KUBECONFIG="$(DEVENV_E2E_KUBECONFIG)" \
		go test -tags=e2e ./test/e2e/ -v -timeout $(DEVENV_E2E_TIMEOUT) \
		-ginkgo.label-filter='$(DEVENV_E2E_LABELS)'

# Ginkgo's dry run reports what a filter selects and exits before BeforeSuite, so
# this reads no cluster, needs no KUBECONFIG and deliberately does not set
# DEVENV_E2E: passing it would imply the target needs a cluster it does not.
#
# -v is go test's, not Ginkgo's: without it the package's output is swallowed on
# success and the target prints nothing at all.
.PHONY: devenv-e2e-list
devenv-e2e-list: ## Print what a label filter would run, without a cluster
	go test -tags=e2e ./test/e2e/ -v -ginkgo.dry-run -ginkgo.v \
		-ginkgo.label-filter='$(DEVENV_E2E_LABELS)'

# For a run that was killed before its teardown: the suite names every namespace it
# makes devenv-e2e-<run id> and labels it, so the leftovers are findable without
# knowing the run id. Deleting the namespace takes the environments with it and
# skips the controller's withdrawal path, which is the right trade for a rescue.
.PHONY: devenv-e2e-cleanup
devenv-e2e-cleanup: ## Delete namespaces left behind by an interrupted run
	$(KUBECTL) --kubeconfig "$(DEVENV_E2E_KUBECONFIG)" \
		delete namespaces -l e2e.cubestack.io/run=devenv-conformance --wait=false

# The VMEnvironment P2 acceptance cases (test/e2e/vmacceptance/README.md). Like
# devenv-e2e they run against a cluster somebody else owns and opt in twice: the
# target sets VM_E2E=1, and TestE2E's default filter excludes vm-acceptance.
#
# VM_E2E_LABELS is a Ginkgo label filter over the labels declared in
# test/e2e/vmacceptance/labels.go:
#
#   VM_E2E_LABELS='acceptance:01'
#   VM_E2E_LABELS='vm-acceptance && device:gpu'
#   VM_E2E_LABELS='vm-acceptance && !disruptive && !fault-injection'
#
# Everything else (VM_E2E_IMAGE, VM_E2E_PROXY, the optional fixtures) comes from
# the environment; suite.go declares each one and its default.
VM_E2E_KUBECONFIG ?= $(KUBECONFIG)
VM_E2E_LABELS     ?= vm-acceptance
VM_E2E_TIMEOUT    ?= 240m

.PHONY: vm-e2e
vm-e2e: ## Run the VMEnvironment P2 acceptance cases against an existing cluster (KUBECONFIG=...)
	VM_E2E=1 KUBECONFIG="$(VM_E2E_KUBECONFIG)" \
		go test -tags=e2e ./test/e2e/ -v -timeout $(VM_E2E_TIMEOUT) \
		-ginkgo.label-filter='$(VM_E2E_LABELS)'

.PHONY: vm-e2e-list
vm-e2e-list: ## Print what a VM_E2E_LABELS filter would run, without a cluster
	go test -tags=e2e ./test/e2e/ -v -ginkgo.dry-run -ginkgo.v \
		-ginkgo.label-filter='$(VM_E2E_LABELS)'

.PHONY: vm-e2e-cleanup
vm-e2e-cleanup: ## Delete namespaces left behind by an interrupted VM acceptance run
	$(KUBECTL) --kubeconfig "$(VM_E2E_KUBECONFIG)" \
		delete namespaces -l e2e.cubestack.io/run=vm-acceptance --wait=false

.PHONY: helm-crds-sync
helm-crds-sync: ## Copy the CRDs from config/crd/bases into the chart (crds/ is not committed)
	rm -rf $(HELM_CHART_DIR)/crds
	mkdir -p $(HELM_CHART_DIR)/crds
	cp config/crd/bases/*.yaml $(HELM_CHART_DIR)/crds/

.PHONY: helm-resources-update
helm-resources-update: ## Regenerate chart resources from config/ sources
	hack/update-helm-resources.sh

.PHONY: helm-resources-check
helm-resources-check: ## Fail if chart resources are out of sync with config/ sources
	hack/update-helm-resources.sh && git diff --exit-code -- helm hack/update-helm-resources.sh || { echo "chart resources out of date — run: make helm-resources-update"; exit 1; }

# Version overrides for the packaged chart; empty leaves helm to take both from
# Chart.yaml. CI sets them — see .github/workflows/ci-operator-chart.yml.
HELM_CHART_VERSION ?=
HELM_CHART_APP_VERSION ?=
HELM_PACKAGE_VERSION_ARGS = $(if $(HELM_CHART_VERSION),--version $(HELM_CHART_VERSION)) $(if $(HELM_CHART_APP_VERSION),--app-version $(HELM_CHART_APP_VERSION))

.PHONY: helm-package
helm-package: helm-resources-update helm-crds-sync ## Package the chart as a tgz next to the chart (distributable artifact)
	# helm package embeds any pre-existing *.tgz it finds in the chart dir —
	# drop stale archives first so re-runs stay clean and deterministic.
	rm -f $(HELM_CHART_DIR)/*.tgz
	$(HELM) package $(HELM_CHART_DIR) --destination $(HELM_CHART_DIR) $(HELM_PACKAGE_VERSION_ARGS)

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	"$(GOLANGCI_LINT)" run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager cmd/main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build $(BASE_ARGS) --build-arg ACTIVITY_AGENT_IMAGE=$(ACTIVITY_AGENT_IMAGE) -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# The idle-timeout sidecar. Separate from the manager's build because it is a
# second image with its own Dockerfile and its own entrypoint, and the controller
# names it by its own reference; the two share only their bases.
#
# ACTIVITY_AGENT_IMAGE is read out of assets.go, so a build here produces the
# image the controller will actually ask for. The guard is the same as the init
# container's: an empty value means the sed found nothing, and building
# ":latest" would push an image nothing looks for.
.PHONY: docker-build-activity-agent
docker-build-activity-agent: ## Build docker image with the DevEnvironment activity agent.
	@[ -n "$(ACTIVITY_AGENT_IMAGE)" ] || { echo "activityAgentImage not found in internal/controller/assets.go"; exit 1; }
	$(CONTAINER_TOOL) build $(BASE_ARGS) -f Dockerfile.activity-agent -t $(ACTIVITY_AGENT_IMAGE) .

.PHONY: docker-push-activity-agent
docker-push-activity-agent: ## Push the activity agent image.
	@[ -n "$(ACTIVITY_AGENT_IMAGE)" ] || { echo "activityAgentImage not found in internal/controller/assets.go"; exit 1; }
	$(CONTAINER_TOOL) push $(ACTIVITY_AGENT_IMAGE)

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	# copy existing Dockerfile and insert --platform=${BUILDPLATFORM} into Dockerfile.cross, and preserve the original Dockerfile
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross
	builder="cubestack-builder-$$$$"; \
	trap '$(CONTAINER_TOOL) buildx rm "$$builder" >/dev/null 2>&1 || true; rm -f Dockerfile.cross' EXIT; \
	$(CONTAINER_TOOL) buildx create --name "$$builder" --use; \
	$(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --build-arg ACTIVITY_AGENT_IMAGE=$(ACTIVITY_AGENT_IMAGE) --tag ${IMG} -f Dockerfile.cross .

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	cd config/consoleproxy && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default > dist/install.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" apply -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -; else echo "No CRDs to delete; skipping."; fi

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	cd config/consoleproxy && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
HELM ?= helm
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.1
CONTROLLER_TOOLS_VERSION ?= v0.21.0

#ENVTEST_VERSION is the controller-runtime version to use for setup-envtest, derived from go.mod
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v")

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.13.2
.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@if [ -z "$$(ls -d "$(LOCALBIN)"/k8s/* 2>/dev/null)" ]; then \
		echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."; \
		"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path || { \
			echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
			exit 1; \
		}; \
	fi

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.

# vanilla golangci-lint binary, installed once per version
$(LOCALBIN)/golangci-lint-$(GOLANGCI_LINT_VERSION):
	@mkdir -p "$(LOCALBIN)"
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

# golangci-lint with module plugins, built once per version (or when .custom-gcl.yml changes).
# Without .custom-gcl.yml this is a symlink to the vanilla binary.
$(LOCALBIN)/golangci-lint-custom-$(GOLANGCI_LINT_VERSION): $(LOCALBIN)/golangci-lint-$(GOLANGCI_LINT_VERSION) $(if $(wildcard .custom-gcl.yml),.custom-gcl.yml,)
	@if [ -f .custom-gcl.yml ]; then \
		echo "Building custom golangci-lint with plugins..."; \
		"$(LOCALBIN)/golangci-lint-$(GOLANGCI_LINT_VERSION)" custom --destination $(LOCALBIN) --name golangci-lint-custom; \
		mv -f $(LOCALBIN)/golangci-lint-custom $@; \
	else \
		ln -sf "$(LOCALBIN)/golangci-lint-$(GOLANGCI_LINT_VERSION)" $@; \
	fi

$(GOLANGCI_LINT): $(LOCALBIN)/golangci-lint-custom-$(GOLANGCI_LINT_VERSION)
	@ln -sf "$<" "$(GOLANGCI_LINT)"

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef
