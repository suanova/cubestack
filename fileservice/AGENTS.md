# AGENTS.md

This file applies ONLY to the `fileservice/` directory.

For platform-wide principles, see `../AGENTS.md`.

## Project Structure

```text
cmd/cubestack-api/main.go        Process entry: config, resolver, HTTP server, drain
internal/config/config.go        FILE_SERVICE_* env parsing (a zero value is rejected)
internal/kube/client.go          Get-only PVC/PV reads
internal/resolve/                PVC → PV → space directory, plus the per-replica cache
internal/vfs/                    One space directory: path checks, listing, walk
internal/store/                  Bytes served: list, preview, download, zip
internal/httpapi/                Internal API: routes, limits, error codes
helm/cubestack-api-chart/        Deployment, Service, RBAC, NetworkPolicy, static volume
docs/verify-on-cluster.md        Real-cluster verification runbook
```

## Rules

- The Go module is independent of `operator/` (its own `go.mod`); keep it that way.
- Comments and identifiers in English; a block comment states why, in ≤3 lines.
- The service never writes to Kubernetes — PVC/PV `get` only, no list/watch, no Secret.
- Serve only regular files and directories; refuse symlinks and device/FIFO/socket
  entries (design §7.1).
- The parent mount is read-only until a write path lands; flipping it is a
  deliberate change, not a side effect.
- Chart knobs: every numeric one must stay positive, and `values.yaml` mirrors the
  binary's defaults. The runbook installs from the chart, so keep them in step.
- Every scan is bounded (entries, depth, time, concurrency). Never add an unbounded
  walk or an unbounded response.

## Commands

```bash
make build          # bin/cubestack-api
make test           # unit tests, no cluster needed
make lint           # golangci-lint
make helm-template  # render the chart
```
