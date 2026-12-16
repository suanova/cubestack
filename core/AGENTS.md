# AGENTS.md

This file applies ONLY to the `core/` directory.

## Layout

- `helm/cubestack-core-chart/` — the core components chart. In 2.1 the chart
  carries the controller-manager templates and the values under
  `controllerManager:`; the internal API (`cubestack-api`) joins under `api:` in 2.2.
  Kubernetes resource names and selectors are fixed (for example
  `cubestack-controller-manager`, `cubestack-api`) and must not derive from the
  release name.

## Rules

- `templates/` under `helm/cubestack-core-chart/` is generated from `operator/config/`
  by `operator/hack/update-helm-resources.sh`; do not hand-edit generated templates.
- Every chart value stays under its component block (`controllerManager:`,
  later `api:`); global injection paths in the operator catalog mirror that.
- Run `make -C operator helm-resources-update && make -C operator helm-resources-check`
  after changing the generator or `operator/config/`.
