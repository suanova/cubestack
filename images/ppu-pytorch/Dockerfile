# Cubestack 'ppu-pytorch' DevEnvironment image — the T-Head PPU family.
#
# Serves BOTH modes from one container, selected at run time by CUBSTACK_TYPE (which the
# controller injects from spec.type, common/entrypoint.sh):
#   jupyter  JupyterLab on 8888 (the jupyter type's main port, which readiness probes), plus
#            sshd on the unprivileged 2222 when the operator mounted the ssh host key
#   ssh      sshd alone on 2222, no notebook process
#
# One image rather than two is what keeps the offline package small: the ssh sibling added
# nothing but a baked mode, which CUBSTACK_TYPE now states at run time.
#
# Neither stock-native nor distro-native: the vendor base compiles its own python 3.12 into
# /usr/local (so the image's `python3` is not Ubuntu's), installs the SAIL build of torch 2.13.0
# and triton with it from the vendor's own index, and drops the PPU SDK 2.2.1 and PCCL under
# /usr/local rather than onto dpkg's search path. It ships the platform account — uid/gid 1000
# 'ubuntu', home /home/ubuntu — and that account is in the `video` group, which the alixpu device
# nodes require: stock ubuntu:24.04 puts it there, and the vendor's own `usermod -a -G video` adds
# its build account (root) beside it. The base ships no openssh-server at all.
#
# So this Dockerfile adds the platform layer the cpu-pytorch family image defines — openssh-server,
# the shared entrypoint, the shared jupyter launcher and the sshd drop-in — on top of the vendor's
# python/torch/PPU stack. The account is not a preference: the shared sshd drop-in is a non-root
# configuration (Port 2222, UsePAM no, AllowUsers pinned to that one account), and a non-root sshd
# can only serve the uid it runs as.
#
# Not used: the base's ENTRYPOINT (/opt/t-head/entrypoint.sh) is displaced below. It prints the SDK
# and python banner, sources the SDK's and PCCL's envsetup.sh, exports UMD_PLATFORM_TYPE and
# HGGC_DRIVER_CANDIDATE, warns about the /dev/alixpu* nodes it does not find, runs `ppu-smi -q`, and
# execs its own arguments (a bare /bin/bash when it has none) — informative, but not something a
# DevEnvironment's pod log is for, and the entrypoint that decides what a Cubestack container runs
# is the platform's. The two envsetup chains it sources are the base's own ENV restated — PPU_SDK,
# PPU_PATH, PPU_HOME, PPU_VERSION, PCCL_PATH, PATH, LD_LIBRARY_PATH and LIBRARY_PATH are all baked
# by the base, and the two scripts add nothing beyond ASIGHT_HOME and the ppu-smi lib directory,
# both for the vendor's own tools rather than for torch. The two variables the entrypoint exports
# are baked as ENV below, so displacing it costs no entry point — exec, ssh session or notebook —
# the runtime constants the vendor's own container had.
#
# No key staging: the operator mounts two Secret entries and sshd reads them in place —
#   ssh_host_ed25519_key -> /etc/ssh/ssh_host_ed25519_key   (host identity, subPath file)
#   authorized_keys      -> /run/ssh/authorized_keys        (platform keys, directory mount)
#
# Build context MUST be images/ (not this directory) so common/ is COPYable — run it from images/
# and pass `.`, which is what images/Makefile's build-ppu-pytorch does. `-f` is resolved against the
# current directory rather than the context, so the Dockerfile is named relative to that, not to the
# context argument.
#   docker build --platform linux/amd64 -f ppu-pytorch/Dockerfile \
#     -t harbor.isuanova.com/suanova/ppu-pytorch:<tag> .
#   (or: make -C images build-ppu-pytorch)

# The platform registry's mirrored copy of the vendor package, which is what a bare `docker build`
# resolves. It carries the digest as well as the tag, the same pin BASE_ARGS substitutes in
# images/Makefile, so a bare build and a published one descend from identical base layers.
# images/Makefile is where the base is bumped; this default and BASE_ARGS name it, so bump both.
#
# The mirror serves a single-arch manifest (linux/amd64) rather than an index, and the vendor
# publishes this package per architecture, so this image is amd64-only — see PPU_PLATFORM in the
# Makefile.
ARG PPU_BASE=harbor.isuanova.com/mirrors/download.t-head.cn/docker_release/pytorch:sdk2.2.1-2.13.0-ubuntu24.04-hggcrt3-py312-20261123@sha256:d339b143cdb53f9ae686d2c6fb501c295e41da2025e66c285552339bd305764b
FROM ${PPU_BASE}

# The vendor image runs as root (config.User is unset); step up for the overlay steps.
USER root

# Optional apt mirror override for CN/offline builds; empty = upstream.
ARG APT_MIRROR=""
RUN if [ -n "$APT_MIRROR" ]; then \
      sed -i -E "s#https?://(archive|ports)\.ubuntu\.com/(ubuntu|ubuntu-ports)#${APT_MIRROR}#g" \
        /etc/apt/sources.list /etc/apt/sources.list.d/*.sources 2>/dev/null || true; \
    fi

ARG DEBIAN_FRONTEND=noninteractive
# sudo is installed but grants nothing by default: the base ships the account with a locked password
# and in the sudo group, and installing sudo brings the /etc/sudoers rule that group names, so the
# overlay drops the membership (below). spec.runtime.sudo is what supplies the NOPASSWD rule by uid
# (images/README.md, image-contract.md).
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      openssh-server \
      sudo \
      tini \
    && rm -rf /var/lib/apt/lists/*

# JupyterLab onto the vendor's interpreter, never a second one: the point of this image is that the
# torch a notebook imports is the SAIL build the vendor installed with that interpreter.
#
# No PATH correction, unlike the MACA image: that base hid its interpreter under /opt/conda and
# published it nowhere, while this one compiled python into /usr/local and its PATH already leads
# there — /usr/local/bin ahead of /usr/bin — so `python3` is the vendor's 3.12.3 and Ubuntu's own
# python3 is never reached. The step calls bare `python3` so that it installs into that interpreter;
# what a PATH that strayed would do is put JupyterLab onto a second one *quietly* rather than fail
# the build. The entry points are pinned where they can be measured, in the smoke: the notebook's
# resolved kernel command must be this interpreter, and the ssh session must carry the image's
# environment.
#
# The base also sets PIP_INDEX_URL to the vendor's own index, which proxies the public packages its
# own build installs, so an unpinned build resolves jupyterlab through it. PIP_INDEX_URL as a build
# arg names another index instead (CN/offline builds).
ARG PIP_INDEX_URL=""
RUN set -eu; \
    pip_args=""; \
    if [ -n "$PIP_INDEX_URL" ]; then pip_args="--index-url $PIP_INDEX_URL"; fi; \
    python3 -m pip install --no-cache-dir $pip_args jupyterlab

# Platform account: literal 'ubuntu', uid/gid 1000, home /home/ubuntu — the identity every family
# image ships, so one account names them all and a DevEnvironment states it once
# (spec.runtime.user: ubuntu). The vendor base already ships exactly that account, so only the
# ~/.ssh placeholder is added: the workspace PVC mounts at the home, so nothing durable is baked
# under it, and ~/.ssh exists so the account's own `ssh-copy-id` target exists when no PVC is
# attached.
#
# The base's group memberships are deliberately not flattened. `video` is kept: the vendor adds
# it for the alixpu device nodes ("PPU device require running user with video group" is the
# comment on its own usermod, which names the account it builds as - root), and stock ubuntu:24.04
# puts `ubuntu` there in the first place. `sudo` is dropped: the platform grants sudo
# through spec.runtime.sudo alone.
#
# That membership is why USER below names the account rather than numbering it: a numeric
# `USER uid:gid` gives the process no supplementary groups at all — /etc/group is not consulted —
# so a bare `docker run` would start the notebook without `video`. The platform does not depend on
# this line: it always states runAsUser and runAsGroup numerically, and containerd resolves a
# numeric runAsUser against the image's /etc/passwd and merges the image's /etc/group, so uid 1000
# is given `video` there too (CRI's supplemental-groups policy defaults to Merge). The name keeps
# the image's own default as well.
RUN install -d -o 1000 -g 1000 -m 700 /home/ubuntu/.ssh \
    && gpasswd -d ubuntu sudo >/dev/null

# No host keys in the image: identity comes from the mounted Secret, and their absence is what tells
# the entrypoint ssh is not enabled. The vendor base ships no sshd at all, so there are none to
# remove today — the removal is here because the invariant belongs to this image rather than to the
# base, and a base that started shipping keys would silently enable ssh in every jupyter
# environment.
# /run/sshd is the privilege separation directory a *root* sshd requires and a non-root one never
# consults - the apt package relies on the init system to create it, which a container has none of
# (see common/sshd/10-devenv.conf).
RUN rm -f /etc/ssh/ssh_host_* \
    && mkdir -p -m 0700 /run/sshd

# Before the drop-in below, which reads its variables out of this build's environment: a variable a
# session has to carry is read then and there, so it has to be set by now.
#
# The vendor's PATH, LD_LIBRARY_PATH and LIBRARY_PATH are inherited from the base and the PPU SDK's
# lib directories are in the loader's own configuration (/etc/ld.so.conf.d), so nothing has to be
# added to reach the stack: together they are what put torch and `ppu-smi` on the account's search
# path, which a non-root login needs exactly as the vendor's root shell did. What is added is the
# two runtime constants the displaced entrypoint exported, and the home.
ENV CUBESTACK_IMAGE=jupyter \
    UMD_PLATFORM_TYPE=1 \
    HGGC_DRIVER_CANDIDATE=UMD \
    HOME=/home/ubuntu

# The vendor's entrypoint is displaced, so the platform supplies both the entrypoint and the jupyter
# launch chain it hands off to — the latter shared with the other family images,
# common/jupyter/start-jupyter.sh.
COPY common/entrypoint.sh /usr/local/bin/cubestack-entrypoint.sh
COPY common/jupyter/start-jupyter.sh /usr/local/bin/start-jupyter.sh
# Shared sshd config (common/), installed by the script that also owns its placeholders: this
# image's ssh login account (which must match USER below) and the session environment. The vendor's
# interpreter and loader paths, the PPU SDK variables its runtime reads, and the two runtime
# constants above are named here so that an ssh session carries what the container runs with —
# sshd replaces a session's environment, so anything not named is simply absent (see the drop-in
# and the script).
ARG SSH_USER=ubuntu
COPY common/sshd/10-devenv.conf /etc/ssh/sshd_config.d/10-devenv.conf
COPY common/sshd/install-dropin.sh /tmp/install-dropin.sh
RUN chmod +x /usr/local/bin/cubestack-entrypoint.sh /usr/local/bin/start-jupyter.sh \
    && sh /tmp/install-dropin.sh "${SSH_USER}" \
         PATH LD_LIBRARY_PATH LIBRARY_PATH PPU_SDK PPU_PATH PPU_HOME PPU_VERSION PCCL_PATH \
         UMD_PLATFORM_TYPE HGGC_DRIVER_CANDIDATE \
    && rm -f /tmp/install-dropin.sh

WORKDIR /home/ubuntu
USER ubuntu
EXPOSE 8888 2222
ENTRYPOINT ["tini", "-g", "--", "/usr/local/bin/cubestack-entrypoint.sh"]
CMD ["/usr/local/bin/start-jupyter.sh"]
