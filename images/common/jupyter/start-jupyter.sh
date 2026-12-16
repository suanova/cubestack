#!/usr/bin/env bash
# Cubestack jupyter launch chain, shared by all four family images: cpu-pytorch, cuda-pytorch,
# maca-pytorch and ppu-pytorch.
#
# This is the image CMD. common/entrypoint.sh has already started sshd when the operator mounted
# the ssh host key, and hands off here (mode jupyter). No base ships a usable launcher — the
# ubuntu one has no notebook server at all, the MACA and PPU ones ship no jupyter, and the CUDA
# one ships JupyterLab but no command that starts it — so this is the platform's. It replaces
# docker-stacks'
# start.sh, which the retired CPU image ran. The controller injects the same two variables for
# every family:
#
#   JUPYTER_TOKEN  the operator injects it (a secretKeyRef to <env>-jupyter-token) for every
#                  jupyter-type environment, and jupyter-server reads that variable itself.
#
#   NOTEBOOK_ARGS  the platform's flag channel. The controller puts
#                  `--ServerApp.base_url=<webPath>` in it, and jupyter does NOT read the
#                  variable — a launcher has to expand it. Word-splitting is the point of the
#                  unquoted expansion below, which is why shellcheck is silenced for that line:
#                  quoting it would pass the whole string as one flag.
#
#   CUBSTACK_MAIN_PORT  the port to serve on, set only for a host-network environment, where the
#                  operator allocates one per environment instead of using 8888.
#
# --ServerApp.root_dir is the workspace: $HOME is the account's home, where the platform mounts
# the PVC, so a user's notebooks land on durable storage rather than in the image.
set -euo pipefail

# Which account that is depends on the uid, and the image bakes only one of the two: /home/ubuntu
# is the home of the uid-1000 account this overlay creates, while a root container's home is root's
# own, /root — the home the platform derives for a root environment and mounts the workspace at,
# and the one an ssh session already gets from the passwd database. Without this a root environment
# would keep serving the account this image bakes: jupyter's root_dir and its runtime directory
# both follow $HOME, so the notebooks would land on the container's filesystem while the PVC at
# /root went unused.
#
# The guard is what keeps a declared HOME authoritative. /home/ubuntu is a value only this image
# bakes, so anything else came from the spec (the controller passes spec.runtime.env through), and
# it is the value the platform mounted the claim at — overriding it would orphan the mount. It is
# also the one home a root environment here cannot declare, a declared /home/ubuntu being
# indistinguishable from the image's default: a root environment that wants its workspace
# elsewhere names the home it wants.
if [ "$(id -u)" = 0 ] && [ "${HOME:-}" = /home/ubuntu ]; then
  export HOME=/root
fi

# Enter the home as well as naming it root_dir. The two are not the same lever: root_dir is what the
# file browser and the kernels are served from, while a process the server spawns inherits *its*
# working directory — and a terminal is such a process. jupyter_server_terminals spawns one with the
# cwd the create request carries, JupyterLab's request carries none, so the pty gets whatever
# directory this one is in: the image's WORKDIR, /home/ubuntu, wherever the environment runs. A root
# environment would then open every shell in the account this image bakes, on the container's own
# filesystem, with the workspace at /root unused — the same failure the guard above exists to
# prevent, one level down. A declared HOME is entered too, for the same reason it is served.
#
# No guard: a HOME that is not there is a root_dir that is not there, which the server refuses on
# its own.
cd "$HOME"

# shellcheck disable=SC2086
# The port to serve on. 8888 is the platform's fixed one and what an environment on the pod
# network gets; a host-network environment (an RDMA one) binds the node's ports, so the operator
# states the port it allocated through CUBSTACK_MAIN_PORT. It cannot come through NOTEBOOK_ARGS
# instead: jupyter merges repeated assignments of one trait into a list and refuses to start, so
# the flag below has to carry the value rather than be overridden further down the command line.
#
# An allocated port is not the launcher's to move. Jupyter's default is 50 retries, so a port
# some process outside the platform already listens on would leave the server on a neighbouring
# number while the probe and the Service still follow the allocated one — and a TCP probe that
# passes against the foreign listener reports an environment running that nothing reaches.
# Refusing to start is the failure that names the port. On the pod network the port is the
# image's own and the default retry keeps a restart from failing over a socket it just released.
exec jupyter lab \
  --ip=0.0.0.0 \
  --port="${CUBSTACK_MAIN_PORT:-8888}" \
  ${CUBSTACK_MAIN_PORT:+--ServerApp.port_retries=0} \
  --no-browser \
  --ServerApp.allow_remote_access=True \
  --ServerApp.root_dir="$HOME" \
  ${NOTEBOOK_ARGS:-}
