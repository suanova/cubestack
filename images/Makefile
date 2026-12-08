# Images workspace Makefile — build, smoke & publish the DevEnvironment base images.
# Build context is this directory (see AGENTS.md). Each image has one name: build and
# smoke work on one platform in the local store, and push publishes that name plus
# :latest as a single multi-arch index (PLATFORMS); PUSH_LATEST=0 withholds :latest,
# and retag-latest moves it afterwards for a caller that has to decide later. buildx
# cannot load locally and push in one step, so the published layers are a fresh build
# of the same source rather than the very image the local smoke accepted.

CONTAINER_TOOL ?= docker

# The architecture every published image must run on: the cluster's nodes are amd64, and the
# machine building them may not be. The cpu-pytorch family's Dockerfile starts from a multi-arch base,
# and without --platform `docker build` resolves that base to the *host* architecture — so a build
# on an arm64 host publishes an arm64-only image and every amd64 node then fails to pull it ("no
# match for platform in manifest"). Naming the platform makes the build independent of the host;
# PLATFORM=linux/arm64 is the explicit opt-in to build for another one.
# `docker buildx imagetools inspect --raw <ref>` shows what a registry received.
PLATFORM ?= linux/amd64

# What `make push` publishes, as one multi-arch index per image: a node then pulls the
# manifest for its own architecture rather than the builder's, which is the difference
# between an amd64-only publish and one an arm64 laptop can run. `make push
# PLATFORMS=linux/amd64` narrows it back to a single platform.
#
# Needs a builder that can build more than one platform — Docker Desktop's can; on a
# plain docker install run `docker buildx create --use` first (and install QEMU, e.g.
# the docker/setup-qemu-action in CI) or the build fails on the non-native platform.
PLATFORMS ?= linux/amd64 linux/arm64

# One --platform flag per entry. Derives nothing from PLATFORM: build/smoke and publish
# are separate flows and neither should quietly change the other's targets.
PLATFORMS_ARG = $(foreach p,$(PLATFORMS),--platform $(p))

# The MACA image is single-platform by construction, not by preference: its vendor base is
# published per architecture (`-amd64` is part of the package tag, not a multi-arch index), so
# there is no arm64 layer to build an arm64 manifest from and asking buildx for one could only
# fail. It is therefore kept out of PLATFORMS and named here — publishing it is a one-platform
# push, which buildx supports.
MACA_PLATFORM ?= linux/amd64

# The cuda-pytorch image is single-platform for the same reason and by the same mechanism: its vendor base
# is published per architecture too — the mirror serves one linux/amd64 manifest — so there is no
# arm64 layer to build an arm64 manifest from either. Kept out of PLATFORMS and named here.
CUDA_PLATFORM ?= linux/amd64

# The ppu-pytorch image is single-platform for the same reason: the T-Head package is amd64 and the
# mirror serves one linux/amd64 manifest, so there is no arm64 layer to build an arm64 manifest from
# either. Kept out of PLATFORMS and named here.
PPU_PLATFORM ?= linux/amd64

# Buildkit's provenance and SBOM attestations are off. Harbor rejects an index carrying
# them with a 404 on the manifest PUT — "artifact ... not found" — even when every
# manifest it references resolves on its own (seen 2026-09-21 publishing
# suanova/jupyter-minimal, where the same index without them pushed fine). They are
# metadata a customer does not pull, so dropping them costs nothing.
BUILDX_ATTEST = --provenance=false --sbom=false

# Optional mirror overrides for CN/offline builds (empty = upstream). TORCH_INDEX_URL is
# separate from PIP_INDEX_URL because the CPU image installs PyTorch from its own CPU wheel
# index, which is not PyPI; empty keeps the Dockerfile's default
# (https://download.pytorch.org/whl/cpu).
APT_MIRROR     ?=
PIP_INDEX_URL  ?=
TORCH_INDEX_URL ?=

# Base-image build args, defaulting to the platform registry's mirrored copies of the upstream
# bases. Building from the platform's copy is what keeps the published image descended from
# the base the platform serves, and it is the only copy that resolves where upstream is
# unreachable. They live in the shared MIRROR_PROJECT, each under its upstream reference with
# the upstream host as the first path segment — the same rule hack/mirror-e2e-images.sh
# mirrors under, and the same refs operator/Makefile's BASE_MIRRORS names. Each is named by
# tag *and* digest, and the digest is what the build resolves:
# the mirrored tag is movable — operator/hack/mirror-e2e-images.sh repoints it when someone
# here re-mirrors — so on the tag alone one commit could publish different base layers on two
# days under the same TAG, which is the reproducibility that TAG is supposed to carry. The
# digest is the mirror's index digest, so each platform still resolves its own manifest and
# PLATFORMS is not narrowed. Bumping a base is deliberate: read the new digest, update it here
# and in operator/Makefile's BASE_MIRRORS (the map the e2e's own builds and the mirror script
# read — the two must name the same bases), then re-run the mirror script, which fails if a
# mirrored tag no longer hashes to the digest it is listed under. Pass `BASE_ARGS=` to resolve
# FROM upstream instead, unpinned — which covers the ubuntu base only: no vendor base has an
# upstream a build here reaches, so a MACA, CUDA or PPU build needs an explicit
# `--build-arg MACA_BASE=<ref>` / `--build-arg CUDA_BASE=<ref>` / `--build-arg PPU_BASE=<ref>`
# in its place.
BASE_ARGS ?= \
	--build-arg UBUNTU_BASE=$(UBUNTU_BASE) \
	--build-arg MACA_BASE=$(MACA_BASE) \
	--build-arg CUDA_BASE=$(CUDA_BASE) \
	--build-arg PPU_BASE=$(PPU_BASE)

# Base release of the cpu-pytorch family image — the CPU image, built on plain ubuntu:<version>.
# It selects the build base and nothing else; it is looked up in UBUNTU_BASE_DIGESTS below, so
# a release and its digest can never be chosen apart.
UBUNTU_VERSION ?= 24.04

# The pinned base, one entry per supported Ubuntu release, as <version>=<digest of the
# platform registry's copy>. A release with no entry has no base to build from: its tag would
# carry another release's digest, which the build resolves — so it would either fail the pull
# or build a release the image does not claim. `make build-cpu-pytorch UBUNTU_VERSION=26.04`
# stops in check-ubuntu-base instead, until 26.04 is mirrored and pinned here.
UBUNTU_BASE_DIGESTS = 24.04=sha256:fe81560990fae86dc4743202b2cb4d3df98d0bcf949173cecef15ce1127ef852

UBUNTU_BASE_DIGEST = $(patsubst $(UBUNTU_VERSION)=%,%,$(filter $(UBUNTU_VERSION)=%,$(UBUNTU_BASE_DIGESTS)))
UBUNTU_BASE = $(REGISTRY)/$(MIRROR_PROJECT)/docker.io/library/ubuntu:$(UBUNTU_VERSION)@$(UBUNTU_BASE_DIGEST)

# The MACA base, pinned the same way and for the same reason: the mirrored tag is movable and
# the package is rebuilt upstream, so the digest is what the build resolves. It differs from the
# bases above in one respect — it is not under $(PROJECT). The Metax package was mirrored as it
# stands, into MIRROR_PROJECT, so there is no suanova/ copy to name; the vendor package keeps
# its upstream path and the platform owns only the host serving it. Spelled out rather than
# derived from $(PROJECT) so that stays visible.
#
# A table rather than an inline digest, for the reason UBUNTU_BASE_DIGESTS gives: MACA_PACKAGE
# selects the base *and* is read for the tag, so a package bumped on its own would carry its name
# onto the previous package's digest — and the digest is what the build resolves, so the published
# reference would claim a package its layers do not come from. One entry per mirrored package; a
# package with no entry stops in check-maca-pytorch instead. Nothing mirrors the vendor bases, so the
# entry is added by hand.
MACA_PACKAGE = maca-pytorch:3.8.5.2-torch2.8-py312-ubuntu24.04-amd64
MACA_BASE_DIGESTS = maca-pytorch:3.8.5.2-torch2.8-py312-ubuntu24.04-amd64=sha256:210a29faead61b85b536485f9eb48bc5e782c671a835ec30f141f0e20a3cadce
MACA_BASE_DIGEST = $(patsubst $(MACA_PACKAGE)=%,%,$(filter $(MACA_PACKAGE)=%,$(MACA_BASE_DIGESTS)))
MACA_BASE = $(REGISTRY)/$(MIRROR_PROJECT)/cr.metax-tech.com/public-library/$(MACA_PACKAGE)@$(MACA_BASE_DIGEST)

# The CUDA base, pinned the same way and outside $(PROJECT) for the same reason: NVIDIA's PyTorch
# package was mirrored as it stands. It differs from MACA_PACKAGE in shape — the upstream host is
# the first path segment of the *upstream* reference and the tag is nvcr.io's own release name,
# not a vendor package rebuilt per architecture.
#
# A table rather than an inline digest, the way UBUNTU_VERSION is looked up in UBUNTU_BASE_DIGESTS:
# CUDA_PACKAGE selects the base *and* is read for the tag, so a release bumped on its own would
# carry its name onto the previous release's digest — and the digest is what the build resolves,
# so the published reference would claim a release its layers do not come from. One entry per
# mirrored release; a release with no entry stops in check-cuda-pytorch instead. Nothing mirrors the
# vendor bases, so the entry is added by hand.
CUDA_PACKAGE = pytorch:26.10-py3
CUDA_BASE_DIGESTS = pytorch:26.10-py3=sha256:e0f31cd806303e97b656f583182472d811f4170a437e6008c714a0cbbf08c0bd
CUDA_BASE_DIGEST = $(patsubst $(CUDA_PACKAGE)=%,%,$(filter $(CUDA_PACKAGE)=%,$(CUDA_BASE_DIGESTS)))
CUDA_BASE = $(REGISTRY)/$(MIRROR_PROJECT)/nvcr.io/nvidia/$(CUDA_PACKAGE)@$(CUDA_BASE_DIGEST)

# The PPU base, pinned the same way and outside $(PROJECT) for the same reason as the other two: the
# T-Head package was mirrored as it stands, under the vendor host as the first path segment of the
# upstream reference. It differs from the other two in shape: its tag is the vendor's own build name,
# sdk2.2.1-2.13.0-ubuntu24.04-hggcrt3-py312-20261123 — the PPU SDK release, the torch release, the
# distro, the HGCRT runtime, the python and the vendor's build date in one tag — rather than a vendor
# release name of our own choosing.
#
# A table rather than an inline digest, for the reason UBUNTU_BASE_DIGESTS gives: PPU_PACKAGE selects
# the base *and* is read for the tag, so a package bumped on its own would carry its name onto the
# previous package's digest — and the digest is what the build resolves, so the published reference
# would claim a package its layers do not come from. One entry per mirrored package; a package with no
# entry stops in check-ppu-pytorch instead. Nothing mirrors the vendor bases, so the entry is added by
# hand.
PPU_PACKAGE = pytorch:sdk2.2.1-2.13.0-ubuntu24.04-hggcrt3-py312-20261123
PPU_BASE_DIGESTS = pytorch:sdk2.2.1-2.13.0-ubuntu24.04-hggcrt3-py312-20261123=sha256:d339b143cdb53f9ae686d2c6fb501c295e41da2025e66c285552339bd305764b
PPU_BASE_DIGEST = $(patsubst $(PPU_PACKAGE)=%,%,$(filter $(PPU_PACKAGE)=%,$(PPU_BASE_DIGESTS)))
PPU_BASE = $(REGISTRY)/$(MIRROR_PROJECT)/download.t-head.cn/docker_release/$(PPU_PACKAGE)@$(PPU_BASE_DIGEST)

APT_MIRROR_ARG    = $(if $(APT_MIRROR),--build-arg APT_MIRROR=$(APT_MIRROR))
PIP_INDEX_URL_ARG = $(if $(PIP_INDEX_URL),--build-arg PIP_INDEX_URL=$(PIP_INDEX_URL))
TORCH_INDEX_URL_ARG = $(if $(TORCH_INDEX_URL),--build-arg TORCH_INDEX_URL=$(TORCH_INDEX_URL))

# Publishing coordinates (decision doc §5). One name per image family: a build is tagged at the
# reference it will be published under, and push publishes that same name plus :latest as
# one multi-arch index. TAG defaults to the short commit SHA, so a bare `make build` yields a
# traceable, non-floating reference. It names the last commit, not the working tree, and is
# resolved per make invocation — pass an explicit TAG if a commit lands between build and
# push (§5 schemes). Publishing an older commit moves :latest backwards.
# Authenticate first: docker login $(REGISTRY).
#
# TAG has no fallback: a build must name a real commit, so there is nothing to
# substitute when git metadata is missing (a source tarball). git rev-parse then
# yields nothing and every reference would end at the ':'; check-tag fails with
# that reason instead, rather than inventing a non-reproducible tag.
REGISTRY ?= harbor.isuanova.com
PROJECT  ?= suanova
# Where the third-party bases the images are built FROM are mirrored. A project of its
# own rather than PROJECT, which names the images this workspace publishes: the bases are
# shared platform-wide — the e2e's builds and this one resolve the same refs — and the
# project is not this workspace's to own.
MIRROR_PROJECT ?= mirrors
TAG      ?= $(shell git rev-parse --short HEAD 2>/dev/null)

# One repository per (accelerator, stack) cell, named <accelerator>-<stack>. The mode (jupyter
# or ssh) is chosen at run time by CUBSTACK_TYPE, so there is no image-per-mode axis; the stack
# is baked in, because a framework is what the base is and two frameworks cannot share one
# interpreter's pins.
#
# `cpu-pytorch` is the CPU cell: `cpu` says there is no accelerator (select it by omitting
# spec.resources.gpu), `pytorch` says which framework it carries — the CPU build, from
# TORCH_VERSION below. Its base is plain ubuntu:<UBUNTU_VERSION> (above) and plain python3, which
# are build details the repository name does not repeat. It was `minimal` (named for its size)
# and then `cpu-base`; `base` means "the family with no framework", which is not what this is.
CPU_PYTORCH_REPO = $(REGISTRY)/$(PROJECT)/cpu-pytorch
# The vendor families are named `maca-pytorch`, `cuda-pytorch` and `ppu-pytorch`: they carry the vendor's
# stack on top of the vendor base, and a base package bump (MACA_PACKAGE / CUDA_PACKAGE / PPU_PACKAGE
# below) moves the layers without moving the name.
MACA_REPO   = $(REGISTRY)/$(PROJECT)/maca-pytorch
CUDA_REPO   = $(REGISTRY)/$(PROJECT)/cuda-pytorch
PPU_REPO    = $(REGISTRY)/$(PROJECT)/ppu-pytorch

# The CPU image's tag carries the stack axes it was built from, derived rather than typed for
# the same reason the vendor tags are: a deployment naming this image should be able to tell
# what it runs. There is no vendor release to read, so the axes come from the two build inputs
# that fix the stack — TORCH_VERSION, read here so the tag cannot name a torch the image was
# not built from, and CPU_PYTHON, which is the base release's python3 and has to move with
# UBUNTU_VERSION above. The commit still ends the tag, so re-building the overlay on an
# unchanged stack moves the reference instead of redefining it.
TORCH_VERSION   ?= 2.6.0
CPU_PYTHON      ?= py312
TORCH_AXIS       = torch$(word 1,$(subst ., ,$(TORCH_VERSION))).$(word 2,$(subst ., ,$(TORCH_VERSION)))
CPU_TAG_AXES     = $(CPU_PYTHON)-$(TORCH_AXIS)
CPU_TAG         ?= $(CPU_TAG_AXES)-$(TAG)

# The MACA image's tag carries the vendor axes a user picks between (decision doc §5), not only the
# commit: this is the one base the platform does not choose, and the vendor package version is the
# compatibility contract of the whole stack, so a deployment naming it should say what it is. Read
# out of MACA_PACKAGE rather than written twice, the way UBUNTU_VERSION is looked up in
# UBUNTU_BASE_DIGESTS: 'maca-pytorch:3.8.5.2-torch2.8-py312-ubuntu24.04-amd64' becomes
# '3.8.5.2-py312-torch2.8', so the tag cannot name a base the image was not built from. The
# vendor's field order is its own — §5 puts the python axis first — and the distro/arch fields are
# dropped: the vendor's Ubuntu release is not our pin, and the package is amd64-only, which
# MACA_PLATFORM already states. The commit still ends the tag, so re-building this overlay on an
# unchanged base moves the reference instead of redefining it.
MACA_PKG_FIELDS  = $(subst -, ,$(lastword $(subst :, ,$(MACA_PACKAGE))))
MACA_PKG_VERSION = $(word 1,$(MACA_PKG_FIELDS))
MACA_PKG_PY      = $(filter py%,$(MACA_PKG_FIELDS))
MACA_PKG_TORCH   = $(filter torch%,$(MACA_PKG_FIELDS))
MACA_TAG_AXES    = $(MACA_PKG_VERSION)-$(MACA_PKG_PY)-$(MACA_PKG_TORCH)
MACA_TAG        ?= $(MACA_TAG_AXES)-$(TAG)

# The cuda-pytorch image's tag carries its vendor release for the same reason, and is derived the same way —
# but the NGC tag has a different shape, so the derivation is not the same one. `pytorch:26.10-py3`
# encodes no torch axis: the release *is* the combination of python, torch and CUDA, pinned
# together upstream, which is why the whole compatibility contract is the release. What is read out
# of CUDA_PACKAGE is therefore just its version field, '26.10', giving '<release>-<sha>'. The
# remaining field is dropped rather than appended: '-py3' names a python the release already
# fixes, with one interpreter in the image for it to be ambiguous about.
CUDA_PKG_VERSION = $(firstword $(subst -, ,$(lastword $(subst :, ,$(CUDA_PACKAGE)))))
CUDA_TAG        ?= $(CUDA_PKG_VERSION)-$(TAG)

# The ppu-pytorch image's tag carries its vendor axes for the same reason, read out of PPU_PACKAGE the
# way MACA_TAG is — but the vendor's tag has a field order and a spelling of its own, so the
# derivation is not the same one. `pytorch:sdk2.2.1-2.13.0-ubuntu24.04-hggcrt3-py312-20261123` becomes
# 'sdk2.2.1-py312-torch2.13.0': the PPU SDK release is the compatibility contract of the whole stack and
# what a user picks between, the python axis comes first as §5 puts it, and the torch release needs the
# name the vendor's bare field does not carry. The distro, HGCRT and build-date fields are dropped —
# the distro is a build input rather than an axis, HGCRT is what the SDK release numbers, and the date
# is the vendor's build stamp. The commit still ends the tag, so re-building this overlay on an
# unchanged base moves the reference instead of redefining it.
PPU_PKG_FIELDS  = $(subst -, ,$(lastword $(subst :, ,$(PPU_PACKAGE))))
PPU_PKG_SDK     = $(word 1,$(PPU_PKG_FIELDS))
PPU_PKG_TORCH   = $(word 2,$(PPU_PKG_FIELDS))
PPU_PKG_PY      = $(filter py%,$(PPU_PKG_FIELDS))
PPU_TAG_AXES    = $(PPU_PKG_SDK)-$(PPU_PKG_PY)-torch$(PPU_PKG_TORCH)
PPU_TAG        ?= $(PPU_TAG_AXES)-$(TAG)

IMG_CPU_PYTORCH ?= $(CPU_PYTORCH_REPO):$(CPU_TAG)
IMG_MACA    ?= $(MACA_REPO):$(MACA_TAG)
IMG_CUDA    ?= $(CUDA_REPO):$(CUDA_TAG)
IMG_PPU     ?= $(PPU_REPO):$(PPU_TAG)

# The moving publish tag: added by `make push`, never produced by `make build`, so a
# local :latest means it came from a publish.
LATEST_CPU_PYTORCH = $(CPU_PYTORCH_REPO):latest
LATEST_MACA    = $(MACA_REPO):latest
LATEST_CUDA    = $(CUDA_REPO):latest
LATEST_PPU     = $(PPU_REPO):latest

# Whether `make push` also moves :latest. A caller that may not move it — CI, which
# only moves :latest when the run's commit is still the head of main — passes
# PUSH_LATEST=0 and calls `make retag-latest` once it knows: buildx cannot load
# locally and push in one step, so asking this Makefile for both would rebuild the
# whole index a second time. See .github/workflows/ci-images.yml.
PUSH_LATEST ?= 1

LATEST_ARG_CPU_PYTORCH = $(if $(filter 1,$(PUSH_LATEST)),-t $(LATEST_CPU_PYTORCH))
LATEST_ARG_MACA    = $(if $(filter 1,$(PUSH_LATEST)),-t $(LATEST_MACA))
LATEST_ARG_CUDA    = $(if $(filter 1,$(PUSH_LATEST)),-t $(LATEST_CUDA))
LATEST_ARG_PPU     = $(if $(filter 1,$(PUSH_LATEST)),-t $(LATEST_PPU))

.PHONY: help check-tag check-platform check-platforms check-push-latest check-ubuntu-base check-cpu-pytorch check-maca-pytorch check-cuda-pytorch check-ppu-pytorch check-deps check-select build build-cpu-pytorch build-maca-pytorch build-cuda-pytorch build-ppu-pytorch \
	smoke smoke-cpu-pytorch smoke-maca-pytorch smoke-cuda-pytorch smoke-ppu-pytorch push push-cpu-pytorch push-maca-pytorch push-cuda-pytorch push-ppu-pytorch retag-latest \
	retag-latest-cpu-pytorch retag-latest-maca-pytorch retag-latest-cuda-pytorch retag-latest-ppu-pytorch print-images

.DEFAULT_GOAL := help

# Every build/smoke/push target funnels through build-cpu-pytorch, build-maca-pytorch or build-cuda-pytorch, so this
# is the one place a missing TAG has to be caught.
check-tag:
	@test -n "$(TAG)" || { \
		echo "make -C images: TAG is empty - 'git rev-parse --short HEAD' returned nothing" >&2; \
		echo "                (not a git checkout?); pass TAG=<tag> explicitly." >&2; \
		exit 1; }

# `docker build` loads what it builds into the local store, so it takes exactly one
# platform, and a list would surface as an opaque BuildKit error about the driver. That
# is what build/smoke want: one image they can run. Publishing several is a different
# flow with its own guard below.
check-platform:
	@test -n "$(PLATFORM)" || { \
		echo "make -C images: PLATFORM is empty - name the platform the images run on (e.g. linux/amd64)." >&2; \
		exit 1; }
	@case "$(PLATFORM)" in \
		*,*) echo "make -C images: PLATFORM takes one platform, not a list (got '$(PLATFORM)')." >&2; \
		     echo "                To publish several at once, use 'make push PLATFORMS=<list>'." >&2; \
		     exit 1;; \
	esac

check-platforms:
	@test -n "$(PLATFORMS)" || { \
		echo "make -C images: PLATFORMS is empty - name what to publish (e.g. linux/amd64 linux/arm64)." >&2; \
		exit 1; }
	@for p in $(PLATFORMS); do \
		case "$$p" in \
			*/*) ;; \
			*) echo "make -C images: PLATFORMS entry '$$p' is not <os>/<arch> (e.g. linux/amd64)." >&2; exit 1;; \
		esac; \
	done

# LATEST_ARG_* read any value other than 1 as "do not move :latest", which is the
# wrong answer for the one a human reaches for: PUSH_LATEST=true would publish and
# silently leave :latest behind. Name the two accepted values instead.
check-push-latest:
	@case "$(PUSH_LATEST)" in \
		1 | 0) ;; \
		*) echo "make -C images: PUSH_LATEST is '$(PUSH_LATEST)' - expected 1 (also move :latest) or 0 (leave it)." >&2; \
		   exit 1;; \
	esac

# UBUNTU_VERSION selects the base the cpu-pytorch image is built from, so a release misspelled or not
# yet pinned would build against a tag carrying another release's digest — a base the image does
# not claim. Only the defaulted BASE_ARGS is guarded — that one is this file's own pin, and the
# lookup is what has to answer. A caller-supplied BASE_ARGS is the caller's own base, pinned or
# upstream (`BASE_ARGS=`) as they chose, and this file has nothing to check it against.
check-ubuntu-base:
	@test "$(origin BASE_ARGS)" != file || test -n "$(UBUNTU_BASE_DIGEST)" || { \
		echo "make -C images: UBUNTU_VERSION=$(UBUNTU_VERSION) has no pinned base in UBUNTU_BASE_DIGESTS." >&2; \
		echo "                Add '<version>=sha256:<digest>' for the mirror's copy of that release, and" >&2; \
		echo "                re-run operator/hack/mirror-e2e-images.sh if it is not mirrored yet." >&2; \
		echo "                Or pass BASE_ARGS= to build FROM upstream, unpinned." >&2; \
		exit 1; }

# TORCH_VERSION is read for the tag too, and the derivation takes its first two fields — so a
# value that does not parse would publish 'py312-torch.-<sha>', a tag claiming a framework
# version it cannot name. Stop instead; the fix is TORCH_VERSION itself.
check-cpu-pytorch:
	@case "$(TORCH_VERSION)" in \
		[0-9]*.[0-9]*) ;; \
		*) echo "make -C images: TORCH_VERSION='$(TORCH_VERSION)' is not <major>.<minor>[.<patch>]." >&2; \
		   echo "                The published tag is built from its first two fields." >&2; \
		   exit 1;; \
	esac
	@test -n "$(CPU_PYTHON)" || { \
		echo "make -C images: CPU_PYTHON is empty - name the interpreter axis (e.g. py312)." >&2; \
		exit 1; }

# MACA_TAG is read out of MACA_PACKAGE, so a vendor package whose tag carries only one of the two
# axes would publish a name with an empty field — '4.0--torch2.5-<sha>' — claiming less than the
# image is (and a vendor rename is the one thing a base bump can bring). Stop instead of publishing
# it; the fix is the derivation above.
#
# The package also selects the base, so that lookup is checked too — and likewise only for the
# defaulted BASE_ARGS, since a caller who passed their own chose their own base. Unlike
# check-ubuntu-base, the message here does not offer `BASE_ARGS=` as the way out: that resolves
# FROM upstream, and there is no upstream of a vendor base a build here reaches — which is what
# the BASE_ARGS comment above says of MACA already. It would land the caller on a floating tag
# in exactly the case this guard exists to stop.
check-maca-pytorch:
	@test -n "$(MACA_PKG_VERSION)" && test -n "$(MACA_PKG_PY)" && test -n "$(MACA_PKG_TORCH)" || { \
		echo "make -C images: cannot read the vendor axes out of MACA_PACKAGE=$(MACA_PACKAGE)." >&2; \
		echo "                Expected <version>-torch<ver>-py<python>-<distro>-<arch>." >&2; \
		exit 1; }
	@test "$(origin BASE_ARGS)" != file || test -n "$(MACA_BASE_DIGEST)" || { \
		echo "make -C images: MACA_PACKAGE=$(MACA_PACKAGE) has no pinned base in MACA_BASE_DIGESTS." >&2; \
		echo "                Add '<package>=sha256:<digest>' for the mirror's copy of that package," >&2; \
		echo "                then verify the digest against the mirror rather than the tag." >&2; \
		exit 1; }

# CUDA_TAG is read out of CUDA_PACKAGE too, and its derivation reads only the first field of the
# tag — so a re-tagged or renamed release whose version cannot be picked out would publish
# '-<sha>', a name with no vendor release in it at all. Stop instead; the fix is the derivation
# above.
#
# The package also selects the base, so that lookup is checked the way check-ubuntu-base checks
# its release — and likewise only for the defaulted BASE_ARGS: a caller who passed their own chose
# their own base, and this file has nothing to check it against. The message differs from that
# guard's in one respect, the same one check-maca-pytorch differs in: `BASE_ARGS=` resolves FROM
# upstream, and this base is a mirrored copy with no upstream a build here reaches.
check-cuda-pytorch:
	@test -n "$(CUDA_PKG_VERSION)" || { \
		echo "make -C images: cannot read the vendor release out of CUDA_PACKAGE=$(CUDA_PACKAGE)." >&2; \
		echo "                Expected <release>-py<python>, e.g. pytorch:26.10-py3." >&2; \
		exit 1; }
	@test "$(origin BASE_ARGS)" != file || test -n "$(CUDA_BASE_DIGEST)" || { \
		echo "make -C images: CUDA_PACKAGE=$(CUDA_PACKAGE) has no pinned base in CUDA_BASE_DIGESTS." >&2; \
		echo "                Add '<package>=sha256:<digest>' for the mirror's copy of that release," >&2; \
		echo "                then verify the digest against the mirror rather than the tag." >&2; \
		exit 1; }

# PPU_TAG is read out of PPU_PACKAGE too, and its derivation reads the vendor tag's first two fields —
# so a re-tagged or renamed package would publish '-py312-torch-<sha>', a name with no vendor release in
# it at all. Stop instead; the fix is the derivation above. The SDK field is spelled with its own prefix
# by the vendor, so it needs no shape check; the torch field is bare and positional, so it has one.
#
# The package also selects the base, so that lookup is checked the way check-ubuntu-base checks its
# release — and likewise only for the defaulted BASE_ARGS: a caller who passed their own chose their own
# base, and this file has nothing to check it against. The message differs from that guard's in one
# respect, the same one check-maca-pytorch and check-cuda-pytorch differ in: `BASE_ARGS=` resolves FROM
# upstream, and this base is a mirrored copy with no upstream a build here reaches.
check-ppu-pytorch:
	@test -n "$(PPU_PKG_SDK)" && test -n "$(PPU_PKG_PY)" || { \
		echo "make -C images: cannot read the vendor axes out of PPU_PACKAGE=$(PPU_PACKAGE)." >&2; \
		echo "                Expected <ppu-sdk>-<torch>-<distro>-<hgcrt>-<python>-<date>." >&2; \
		exit 1; }
	@case "$(PPU_PKG_TORCH)" in \
		[0-9]*.[0-9]*) ;; \
		*) echo "make -C images: PPU_PACKAGE=$(PPU_PACKAGE) names a torch that does not parse ('$(PPU_PKG_TORCH)')." >&2; \
		   echo "                The published tag is built from that field." >&2; \
		   exit 1;; \
	esac
	@test "$(origin BASE_ARGS)" != file || test -n "$(PPU_BASE_DIGEST)" || { \
		echo "make -C images: PPU_PACKAGE=$(PPU_PACKAGE) has no pinned base in PPU_BASE_DIGESTS." >&2; \
		echo "                Add '<package>=sha256:<digest>' for the mirror's copy of that package," >&2; \
		echo "                then verify the digest against the mirror rather than the tag." >&2; \
		exit 1; }

# The two assertions the image-selection rule rests on. Neither builds anything — no
# registry, no network, no cluster — so both run in a moment, here and in CI.
#
# check-deps is the convention hack/changed-images.sh reads an image's inputs out of: a
# Dockerfile COPYs from common/ and from its own directory, never from a sibling's. The
# rule is sound only while that holds, and a violation is invisible without this.
#
# check-select is the rule's own fixtures, including the equivalence between the paths
# that select an image and the pathspec its `:latest` gate diffs against.
check-deps: ## Assert no Dockerfile reads from outside common/ and its own directory
	hack/check-dockerfile-copies.sh

check-select: ## Run the image-selection rule's fixtures
	hack/changed-images.test.sh

build: build-cpu-pytorch build-maca-pytorch build-cuda-pytorch build-ppu-pytorch ## Build every image

build-cpu-pytorch: check-tag check-platform check-ubuntu-base check-cpu-pytorch ## Build the CPU (cpu-pytorch) image
	$(CONTAINER_TOOL) build --platform "$(PLATFORM)" $(BASE_ARGS) $(APT_MIRROR_ARG) $(PIP_INDEX_URL_ARG) $(TORCH_INDEX_URL_ARG) \
		--build-arg UBUNTU_VERSION=$(UBUNTU_VERSION) --build-arg TORCH_VERSION=$(TORCH_VERSION) \
		-f cpu-pytorch/Dockerfile -t $(IMG_CPU_PYTORCH) .

# MACA_PLATFORM, not PLATFORM: the maca-pytorch image has no arm64 base to build from, so it stays
# amd64 on every host rather than following the platform the cpu-pytorch image builds for.
build-maca-pytorch: check-tag check-maca-pytorch ## Build the Metax (maca-pytorch) image (linux/amd64 only)
	$(CONTAINER_TOOL) build --platform "$(MACA_PLATFORM)" $(BASE_ARGS) $(APT_MIRROR_ARG) $(PIP_INDEX_URL_ARG) \
		-f maca-pytorch/Dockerfile -t $(IMG_MACA) .

# CUDA_PLATFORM, for the same reason.
#
# No PIP_INDEX_URL_ARG: this overlay installs nothing from pip — the NGC base carries its own
# jupyter stack.
build-cuda-pytorch: check-tag check-cuda-pytorch ## Build the NVIDIA (cuda-pytorch) image (linux/amd64 only)
	$(CONTAINER_TOOL) build --platform "$(CUDA_PLATFORM)" $(BASE_ARGS) $(APT_MIRROR_ARG) \
		-f cuda-pytorch/Dockerfile -t $(IMG_CUDA) .

# PPU_PLATFORM, for the same reason. PIP_INDEX_URL_ARG is here because this base's JupyterLab is a pip
# install onto the vendor's interpreter, as on MACA.
build-ppu-pytorch: check-tag check-ppu-pytorch ## Build the T-Head (ppu-pytorch) image (linux/amd64 only)
	$(CONTAINER_TOOL) build --platform "$(PPU_PLATFORM)" $(BASE_ARGS) $(APT_MIRROR_ARG) $(PIP_INDEX_URL_ARG) \
		-f ppu-pytorch/Dockerfile -t $(IMG_PPU) .

smoke: build ## Build and run the full local Docker smoke
	IMG_CPU_PYTORCH=$(IMG_CPU_PYTORCH) IMG_MACA=$(IMG_MACA) IMG_CUDA=$(IMG_CUDA) IMG_PPU=$(IMG_PPU) hack/smoke.sh

smoke-cpu-pytorch: build-cpu-pytorch ## Build and smoke only the cpu-pytorch image
	IMG_CPU_PYTORCH=$(IMG_CPU_PYTORCH) IMG_MACA=$(IMG_MACA) IMG_CUDA=$(IMG_CUDA) IMG_PPU=$(IMG_PPU) hack/smoke.sh --cpu-pytorch

smoke-maca-pytorch: build-maca-pytorch ## Build and smoke only the Metax (maca-pytorch) image
	IMG_CPU_PYTORCH=$(IMG_CPU_PYTORCH) IMG_MACA=$(IMG_MACA) IMG_CUDA=$(IMG_CUDA) IMG_PPU=$(IMG_PPU) hack/smoke.sh --maca-pytorch

smoke-cuda-pytorch: build-cuda-pytorch ## Build and smoke only the NVIDIA (cuda-pytorch) image
	IMG_CPU_PYTORCH=$(IMG_CPU_PYTORCH) IMG_MACA=$(IMG_MACA) IMG_CUDA=$(IMG_CUDA) IMG_PPU=$(IMG_PPU) hack/smoke.sh --cuda-pytorch

smoke-ppu-pytorch: build-ppu-pytorch ## Build and smoke only the T-Head (ppu-pytorch) image
	IMG_CPU_PYTORCH=$(IMG_CPU_PYTORCH) IMG_MACA=$(IMG_MACA) IMG_CUDA=$(IMG_CUDA) IMG_PPU=$(IMG_PPU) hack/smoke.sh --ppu-pytorch

push: push-cpu-pytorch push-maca-pytorch push-cuda-pytorch push-ppu-pytorch ## Publish every image (TAG + :latest)

push-cpu-pytorch: check-tag check-platforms check-push-latest check-ubuntu-base check-cpu-pytorch ## Publish the cpu-pytorch image as a multi-arch index (TAG, and :latest unless PUSH_LATEST=0)
	$(CONTAINER_TOOL) buildx build $(PLATFORMS_ARG) $(BUILDX_ATTEST) $(BASE_ARGS) $(APT_MIRROR_ARG) $(PIP_INDEX_URL_ARG) $(TORCH_INDEX_URL_ARG) \
		--build-arg UBUNTU_VERSION=$(UBUNTU_VERSION) --build-arg TORCH_VERSION=$(TORCH_VERSION) \
		-f cpu-pytorch/Dockerfile -t $(IMG_CPU_PYTORCH) $(LATEST_ARG_CPU_PYTORCH) --push .

# check-platforms would be checking PLATFORMS, which this target deliberately does not read;
# MACA_PLATFORM is the whole of what it publishes, and PLATFORMS_ARG is what would break it.
push-maca-pytorch: check-tag check-maca-pytorch check-push-latest ## Publish the Metax (maca-pytorch) image (linux/amd64 only, TAG and :latest unless PUSH_LATEST=0)
	$(CONTAINER_TOOL) buildx build --platform "$(MACA_PLATFORM)" $(BUILDX_ATTEST) $(BASE_ARGS) $(APT_MIRROR_ARG) $(PIP_INDEX_URL_ARG) \
		-f maca-pytorch/Dockerfile -t $(IMG_MACA) $(LATEST_ARG_MACA) --push .

push-cuda-pytorch: check-tag check-cuda-pytorch check-push-latest ## Publish the NVIDIA (cuda-pytorch) image (linux/amd64 only, TAG and :latest unless PUSH_LATEST=0)
	$(CONTAINER_TOOL) buildx build --platform "$(CUDA_PLATFORM)" $(BUILDX_ATTEST) $(BASE_ARGS) $(APT_MIRROR_ARG) \
		-f cuda-pytorch/Dockerfile -t $(IMG_CUDA) $(LATEST_ARG_CUDA) --push .

# check-platforms would be checking PLATFORMS, which this target deliberately does not read; PPU_PLATFORM
# is the whole of what it publishes, and PLATFORMS_ARG is what would break it. The same shape as the two
# other vendor pushes.
push-ppu-pytorch: check-tag check-ppu-pytorch check-push-latest ## Publish the T-Head (ppu-pytorch) image (linux/amd64 only, TAG and :latest unless PUSH_LATEST=0)
	$(CONTAINER_TOOL) buildx build --platform "$(PPU_PLATFORM)" $(BUILDX_ATTEST) $(BASE_ARGS) $(APT_MIRROR_ARG) $(PIP_INDEX_URL_ARG) \
		-f ppu-pytorch/Dockerfile -t $(IMG_PPU) $(LATEST_ARG_PPU) --push .

# Repoint :latest at a TAG already in the registry rather than rebuilding: imagetools
# writes an index naming the same manifests, so this cannot publish anything the build
# did not produce. It is how a caller that withheld :latest from `push` moves it after
# deciding to. Needs no PLATFORMS: nothing is built.
#
# RETAG names the images to move. A caller that published only some of them must not move
# the rest: the ref a skipped image would name is one this run never pushed, so its retag
# would fail on a missing manifest, and a tag that another run published is that run's to
# move. Defaults to every image, which is what a human means.
RETAG ?= cpu-pytorch maca-pytorch cuda-pytorch ppu-pytorch

retag-latest: $(addprefix retag-latest-,$(RETAG)) ## Repoint :latest at an already-published TAG (no rebuild; RETAG names the images)
retag-latest-cpu-pytorch: check-tag
	$(CONTAINER_TOOL) buildx imagetools create -t $(LATEST_CPU_PYTORCH) $(IMG_CPU_PYTORCH)
retag-latest-maca-pytorch: check-tag
	$(CONTAINER_TOOL) buildx imagetools create -t $(LATEST_MACA) $(IMG_MACA)
retag-latest-cuda-pytorch: check-tag
	$(CONTAINER_TOOL) buildx imagetools create -t $(LATEST_CUDA) $(IMG_CUDA)
retag-latest-ppu-pytorch: check-tag
	$(CONTAINER_TOOL) buildx imagetools create -t $(LATEST_PPU) $(IMG_PPU)

# The references `push-<image>` publishes, one `name=<ref>` per line, for a caller that
# has just pushed them and needs to resolve their digests: the release pin records the
# digest a tag resolved to (cubestack-release components/dev-lab.yaml), and naming the
# tag anywhere else would let the two drift the first time an axis moves. Prints, pushes
# nothing.
print-images: check-tag ## Print the references a publish is about, as name=ref lines (TAG)
	@printf '%s\n' \
		'cpu-pytorch=$(IMG_CPU_PYTORCH)' \
		'maca-pytorch=$(IMG_MACA)' \
		'cuda-pytorch=$(IMG_CUDA)' \
		'ppu-pytorch=$(IMG_PPU)'

help: ## Show this help message
	@grep -E '^[a-zA-Z0-9_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2}'
