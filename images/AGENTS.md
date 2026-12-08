# AGENTS.md

This file applies ONLY to the `images/` directory.

For platform-wide principles, see `../AGENTS.md`.

## Scope

Container images that back the DevEnvironment `type` contract served by the
`operator/` (see `operator/internal/controller/devenvironment_controller.go`,
`docs/design/devenv-images/image-contract.md` and
`docs/design/devenv-images/decision.md`). There is **one image per (accelerator, stack) cell** the
platform ships a build for, named `<accelerator>-<stack>` (decision doc §5.1); today that is one
image in each accelerator family, every one of them on the `pytorch` stack. Each image serves
**both** runtime modes:

- **`cpu-pytorch`** — CPU, on `ubuntu:24.04`: the platform layer plus `python3`/pip, the CPU build of
  PyTorch and JupyterLab on the system interpreter, and the shared launcher.
- **`maca-pytorch`** — GPU, on a vendor Metax MACA base.
- **`cuda-pytorch`** — GPU, on the vendor's NVIDIA NGC PyTorch base.
- **`ppu-pytorch`** — GPU, on the vendor's T-Head PPU base: the platform layer plus JupyterLab, on the
  interpreter and SAIL torch build that base already ships.

The mode (`jupyter` vs `ssh`) is **not** baked per image: the controller injects `CUBSTACK_TYPE`
from `spec.type`, and `common/entrypoint.sh` runs JupyterLab or sshd from it. The images exist per
accelerator because offline installs ship every image, and splitting a family again by mode would
repeat its whole base for a delta of a few MB — see `images/README.md`.

All four ship the **same layout**, so the platform is configured identically for each: account
`ubuntu`, uid/gid **1000:1000**, home/workdir **`/home/ubuntu`** (the platform default, so no spec
needs a `runAsGroup` override). A vendor-base image is where the overlay's size varies most, because
what the base already ships is what decides it. The MACA base ships the account (`ubuntu` 1000:1000
at `/home/ubuntu`) and an sshd, but no `ENTRYPOINT` and no launcher at all, so the platform layer
there is the entrypoint, the sshd drop-in and the launch chain. The NGC PyTorch base ships the
account (`ubuntu` 1000:1000 at `/home/ubuntu` — the
platform default layout exactly), an `ENTRYPOINT`, JupyterLab, and an interpreter with torch already
in it, so its overlay adds the sshd layer and the launcher and nothing else. The T-Head PPU base is a
third shape again: the account (`ubuntu` 1000:1000 at `/home/ubuntu`, already in the `video` group
the device nodes want — kept by naming that account rather than numbering it, since a numeric
`USER uid:gid` carries no supplementary groups) and an `ENTRYPOINT`, one interpreter with the
vendor's SAIL torch — compiled
into `/usr/local` rather than the distro's — but neither an sshd nor JupyterLab, so its overlay is the
sshd layer, the launcher and the `pip install jupyterlab` step, and it displaces the vendor
entrypoint's two runtime constants into the image's `ENV`. Two consequences for a
new image either way: the account the image runs under is the one the shared sshd drop-in is written
for (the drop-in is a non-root configuration, so a base that ships none gets it added and a base
that ships one must keep it), and the launch chain none of the bases provides is shared under
`common/` rather than written per image.

Every image:
- never sets command/args (the controller provides none) — the image ENTRYPOINT decides what
  runs (`common/entrypoint.sh`): the mode is `CUBSTACK_TYPE` (controller-injected from `spec.type`,
  falling back to the baked `CUBESTACK_IMAGE` when run by hand); mode `ssh` runs sshd and never a
  notebook; mode `jupyter` starts sshd only when the ssh host key is mounted, then hands off to the
  shared launcher. An unknown mode exits non-zero rather than guessing
- satisfies readiness = TCP listening on the image's main port (jupyter `8888`, ssh `2222`; or
  `CUBSTACK_MAIN_PORT` / `CUBSTACK_SSH_PORT` when the controller sets them for an environment on the
  node's network) — and therefore an ssh-type environment must expose no notebook on 8888
- reads the operator's ssh Secrets **directly off Secret mounts**, with no staging:
  `ssh_host_ed25519_key` at `/etc/ssh/ssh_host_ed25519_key` (a `subPath` file mount, since sshd wants
  one exact path) and the authorized-keys entry at the absolute `/run/ssh/authorized_keys` (a
  whole-Secret directory mount, whose `items` rename the selected entry to that filename) — outside
  `$HOME`, since a workspace claim may cover the home and the account may not be able to write it. The
  two files come from two Secrets (the controller's host-key Secret, and the user's or the controller's
  authorized-keys Secret), but the image sees only the two paths. The host key is a `subPath` mount and
  therefore frozen at container start; the authorized keys are an ordinary Secret mount, so a rotation
  reaches a running container without a restart. The mounted host key is also the ssh-enabled signal —
  images ship no host keys of their own
- accepts its account, uid/gid, and home being named in the DevEnvironment spec
  (`spec.runtime.user`, `spec.runtime.securityContext`, `spec.storage.mountPath`) — `images/README.md`
  gives the values per image

## Rules

- **Build context is `images/`** for every Dockerfile. Build with
  `make -C images build` (or `docker build -f <img>/Dockerfile ... images/`). The shared logic under
  `common/` is `COPY`ed into each image from this context.
- **Name the platform on every build.** `make -C images build` builds `$(PLATFORM)`, default
  `linux/amd64` — the architecture the cluster's nodes run. A bare `docker build` resolves a
  multi-arch base (ubuntu) to the **host** architecture instead, which is how an
  arm64-only image was once published and then failed on every amd64 node with *no match for platform
  in manifest*. Check what a registry actually received with
  `docker buildx imagetools inspect --raw <ref>` rather than assuming the build host's architecture.
  A vendor base published per architecture cannot follow `$(PLATFORM)` at all: it has no layers for any
  other architecture to build from, so each vendor image names its own — `build-maca-pytorch`
  (and its `push-` form) takes `$(MACA_PLATFORM)`, `build-cuda-pytorch` takes `$(CUDA_PLATFORM)`,
  `build-ppu-pytorch` takes `$(PPU_PLATFORM)` — and each
  publishes a single-platform index. The three read alike but say so differently: the MACA package
  states it in the tag (`-amd64` is part of the tag, not a multi-arch index), while the NGC PyTorch and
  PPU tags do not, and their mirrors carry an amd64 manifest alone. That exception belongs to the
  image, not the host — do not fold it back into `PLATFORMS`.
- **Keep ignore rules in `images/.dockerignore`** (deny-by-default). Docker only honors the
  context-root ignore file; a per-subdir `.dockerignore` is inert and misleading.
- **Shared runtime logic lives in `common/`**: `entrypoint.sh` (mode selection + optional sshd +
  hand-off to the image CMD), `sshd/` (the drop-in, where the mount contract's paths are fixed, and
  the installer that fills it in) and `jupyter/` (the launcher, which expands `NOTEBOOK_ARGS` into
  `--ServerApp.base_url` — one launcher for all four family images rather than a copy per family,
  since it reads the base's environment rather than naming it). The drop-in carries two per-family
  placeholders: the ssh login
  account `@SSH_USER@` (`ARG SSH_USER`) and the session environment `@SSH_ENV@`, which
  `sshd/install-dropin.sh` builds from the variable names each Dockerfile passes it, read out of the
  build shell's environment — i.e. the image's own by then: the base's, plus whatever the overlay has
  set, which is how `maca-pytorch` gets `/opt/conda/bin` onto a session's `PATH`. A placeholder is
  needed because sshd's `SetEnv`
  *replaces* the session environment, so a fixed literal would hide whichever family's toolchain it did
  not name; and it reaches past `PATH`, since the vendor images need their loader and compiler
  variables there too (`MACA_CLANG_PATH` / `LD_LIBRARY_PATH` for one, `CUDA_HOME` / `LD_LIBRARY_PATH`
  for another, `PPU_SDK` / `PCCL_PATH` and `UMD_PLATFORM_TYPE` / `HGGC_DRIVER_CANDIDATE` for the
  third). A missed `@SSH_USER@` fails *closed* (sshd denies every login, and the smoke says
  so); a missed `@SSH_ENV@` fails *quiet*, so the installer fails the build instead — keep every
  Dockerfile that copies the drop-in calling it. Dockerfiles assemble packages, the overlay deltas, and
  the substitutions. The drop-in admits the family account **only**: `root` is admitted by
  `entrypoint.sh` at startup, and only when the container runs as `uid 0`. Keep that split — a
  non-root sshd cannot setuid to root, so baking `root` in makes a non-root environment accept a
  root key and then die with *Failed to set uids to 0.*, where a refusal at authentication belongs.
- **The ssh material is mounted, never baked or staged.** Changing the mount paths means changing the
  drop-in (`HostKey`, `AuthorizedKeysFile`) *and* `images/README.md`'s contract table together, plus
  the operator's mount. Key material must stay readable by the container uid: the operator renders
  `0644` for a non-root `sshd` and `0600` when `securityContext.runAsUser: 0`, because a root `sshd`
  rejects `0644` root-owned files as too open, while a non-root one cannot read `0600` files it does
  not own. Changing the mode means changing that rendering in the controller too.
- **Never commit secrets, private keys, or tokens.** Smoke-generated keys live only under `hack/` at
  runtime (`mktemp -d`) and are cleaned up.
- **English** code comments, commit messages, and docs.
- Reproducible bases only; no floating tags, and every base the build resolves is pinned by digest.
  Every build resolves `FROM` this platform's mirrored copies of the upstream bases by default
  (`BASE_ARGS`), so the published image descends from the base the platform serves. The tag names
  that base; the digest is what the build resolves, because
  `operator/hack/mirror-e2e-images.sh` repoints those tags when someone here re-mirrors — on the
  tag alone the same revision could publish different base layers. Bumping a base is therefore a
  deliberate step: read the new digest, update `images/Makefile` and `BASE_MIRRORS` in
  `operator/Makefile` together, then re-run the mirror script, which fails if a mirrored tag no
  longer hashes to the digest it is listed under. Override with `BASE_ARGS=` to resolve `FROM`
  upstream instead, unpinned.
  The vendor bases are pinned the same way but stop at `images/Makefile`: they are mirrored as they
  stand under `$(REGISTRY)/$(MIRROR_PROJECT)/<vendor host>/…` rather than re-published under
  `$(PROJECT)`, so they have no `BASE_MIRRORS` entry and `BASE_ARGS=` reaches no upstream for them — a
  vendor build overridden that way needs an explicit `--build-arg MACA_BASE=<ref>` or
  `--build-arg CUDA_BASE=<ref>`.
  `APT_MIRROR` / `PIP_INDEX_URL` stay explicit build args, and nothing baked into the running
  image assumes a mirror.

## Build & smoke

```bash
make -C images build    # builds every image ($(PLATFORM), default linux/amd64), tagged
                        # $(REGISTRY)/$(PROJECT)/<image>:$(TAG)
make -C images smoke    # local Docker smoke: both the jupyter and the ssh mode of each image
make -C images push TAG=<tag>   # builds each image for every $(PLATFORMS) (default
                                # linux/amd64 linux/arm64) and pushes it as one multi-arch
                                # index carrying :TAG and :latest
make -C images build PLATFORM=linux/arm64   # another architecture (explicit opt-in)
make -C images smoke-maca-pytorch # one image: --cpu-pytorch / --maca-pytorch / --cuda-pytorch /
                                 # --ppu-pytorch select one
```

`PLATFORM` takes a single value; a list fails in `check-platform` with that reason. On a host of a
different architecture the build (and the smoke's throwaway containers) run emulated — slower, but
they exercise the artifact that is actually published. The **vendor images** all ignore this and
build their own single platform, `linux/amd64` by default, on every host and for every publish — see
the platform rule. Their published names are the other exception: the tag carries the vendor
axis read out of the base package with `$(TAG)` after it, not `$(TAG)` alone — `MACA_TAG`, three axes
(`3.8.5.2-py312-torch2.8`), `PPU_TAG`, three too (`sdk2.2.1-py312-torch2.13.0`), and `CUDA_TAG`, the
NGC release on its own (`26.10`), because that release
pins python, torch and CUDA together instead of naming them as separable axes (README, Publish;
decision doc §5).

`PLATFORMS` is the publish list for the same reason, and `make push PLATFORMS=linux/amd64` narrows it
back to one. `push` is a `buildx build --push`, so it needs a builder that can do more than one
platform (Docker Desktop's can; otherwise `docker buildx create --use` plus QEMU) — `push-maca-pytorch`,
`push-cuda-pytorch` and `push-ppu-pytorch` are the targets that do not, since a single-platform push
builds on any builder. It does **not** push the
image the local smoke ran — buildx cannot load a multi-platform result and push it in one invocation,
so it builds a fresh one from the same source.

`make -C images smoke` is the acceptance gate, and which images it covers is a rule rather than a
hand-kept list: `hack/changed-images.sh` answers "which images does this diff reach", and
`ci-operator.yml` asks it — in place of a paths filter — what a pull request must smoke. Each image
depends on its own directory, on `common/`, on the `Makefile` and `.dockerignore`, and on the CI that
builds and publishes it — the publish workflow and the `changed-images` action both workflows delegate
to, which is what picks the diff base and the flags that size a publishing leg; a Dockerfile
never `COPY`s from a sibling image's directory, which is what makes the
answer derivable from a changed path alone, and `make -C images check-deps` is what asserts that
convention rather than assuming it. A changed path under `images/` the rule does not recognise
selects **every** image and says so on stderr — over-selecting costs a rebuild, under-selecting
ships a stale image — and markdown selects nothing. It returns two selections, not one: the images
to smoke are a superset of the images to build, because a change to `hack/smoke.sh` — or to the smoke
workflow that runs it — rebuilds nothing while re-verifying everything. `make -C images check-select` runs the rule's fixtures, and
`ci-operator.yml`'s `images-check` job runs both checks.

`images-smoke` builds and smokes exactly that selection, on a pull request or a `release-*` push —
the run which gates the content, since on `main` it would smoke the tree the pull request already
smoked — and a change that reaches no image skips it. It runs **one job per base image** — with one
image per base today that is one job per image, so a CUDA-only pull request schedules one runner,
not four, and a base the change did not reach has no leg at all. The grouping is kept because it is
the axis a leg is *sized* on, and because it is what would keep two images of one base from unpacking
it twice if a base ever gained a second image; the *different* vendor bases never share a leg,
because one runner cannot hold them all (see the disk paragraph below). A merge is what `ci-images.yml`
publishes, as
**one job per image**, and it asks the same rule: the selection *is* the job matrix, so an image the
merge did not reach has no job at all rather than a skipped one, claims no runner and enters no
concurrency group. Each leg smokes the image it is about to publish and then withholds `:latest`
unless main's copy of what that image is built from still matches this commit's — those paths read
from `changed-images.sh paths <image>` rather than written out, so a job's trigger paths, its gate
and its `retag-latest` set are one set by construction, and a gate cannot withhold a tag that no
later run would move. A `vX.Y.Z` tag publishes every image at the version it names and moves no
`:latest`; it does so without consulting the rule, a release being no kind of change. The smoke
itself needs no cluster and no registry credentials: every image is built for linux/amd64 and run as
throwaway containers on 127.0.0.1.

That last point is where the vendor images are expensive: `maca-pytorch`'s base is a 10.5 GiB
pull and about **33 GB unpacked**, `cuda-pytorch`'s about **38.6 GB**, `ppu-pytorch`'s a 4.7 GiB
pull and about **18.7 GB** — that is what a runner has to
hold, twice over, if the image the smoke built and the one `push` builds land in different stores.
That is what the steps answer: a vendor leg reclaims the runner's preinstalled SDKs first
(`.github/actions/reclaim-disk`, because ~31 GB free is less than any of these images), and smokes
*before* `Set up Buildx`, so `docker build` loads into the engine's builder — the store `docker run`
reads — and then pushes **out of that same builder**, because a vendor build is single-platform and
the default `docker` driver both pushes one and builds in the engine's store. The push reads back
what the smoke just pulled and built instead of repeating both (a second pull of that base measured
at 590s, and the build it feeds). `Drop what the smoke built`, `Set up QEMU` and `Set up Buildx` are
the CPU legs' steps and all three are keyed off the same `vendor` flag the selector puts on each
matrix leg: they exist because the container driver `Set up Buildx` installs builds in a store of its
own — which the CPU image needs for its amd64+arm64 index, and which a vendor leg would need a second
copy of its base, tens of GB, to keep. Nothing pays that cost unless it can change a vendor image. One job
per image is what keeps it that way: a merge that reaches only a CPU image, only the smoke harness or
only markdown schedules no vendor build at all, and each vendor image gets a whole runner's disk
rather than sharing one. The reclaim and the long timeout are the vendor legs' alone too — the CPU
image is a fraction of that base (`cpu-pytorch` is well under a gigabyte). The other side of that split is
that the vendor images no longer share a runner's layer store, so a merge reaching two of them runs
their base's pull on two runners in parallel where one lane ran it twice on one; the exchange is the
disk, the CPU legs' 1m41s and the fact that a merge reaching one of them pays for one. Every image is
still in the `build` / `smoke` / `push` aggregators, because an image that is never built is never
checked and a local `make smoke` still means all four, which is every vendor base unpacked on one
machine (~90 GB) — if that cost ever outweighs the coverage, the lever is to drop the vendor images'
`build-` targets from the aggregators and run `smoke-maca-pytorch` / `smoke-cuda-pytorch` /
`smoke-ppu-pytorch` by hand — not to leave their `push-` forms out of `push`, which would publish
nothing.
