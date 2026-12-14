# AGENTS.md

This file applies ONLY to the `fileservice/` directory.

For platform-wide principles, see `../AGENTS.md`.

## Project Structure

```text
cmd/cubestack-api/main.go        Process entry: config, resolver, HTTP server, drain
internal/config/config.go        FILE_SERVICE_* env parsing (a zero value is rejected)
internal/kube/client.go          Get-only PVC/PV reads
internal/resolve/                PVC → PV → space directory, plus the per-replica cache
internal/vfs/                    One space directory: path checks, listing, walk, write primitives
internal/store/                  Bytes served and written: list, preview, download, zip, upload, sweep
internal/httpapi/                Internal API: routes, limits, error codes
helm/cubestack-api-chart/        Deployment, Service, RBAC, NetworkPolicy, static volume
docs/verify-on-cluster.md        Real-cluster verification runbook
```

## Rules

- The Go module is independent of `operator/` (its own `go.mod`); keep it that way.
- Comments and identifiers in English; a block comment states why, in ≤3 lines.
- The service never writes to Kubernetes — PVC/PV `get` only, no list/watch, no Secret.
- Serve only regular files and directories; refuse symlinks and device/FIFO/socket
  entries (design §7.1). A mutate may remove an entry it would not serve (a
  symlink inside a directory being deleted), but never follows one.
- The parent mount is read-write: the write path commits uploads through it, and
  the path/symlink/owner checks in vfs and store are what bound it. Making it
  read-only again takes the write endpoints with it, so it is a deliberate change.
- A commit is `link` + `unlink`, never `renameat2`: measured on this cluster's
  CephFS, `RENAME_NOREPLACE` answers EINVAL for any real rename.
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
