# VMEnvironment P2 acceptance runbook

This directory holds the cluster-side harness for issue **#526** (P2 acceptance
e2e on a real cluster): the `vmacceptance` package used by the Ginkgo specs in
`test/e2e/vm_acceptance_*_test.go`, the evidence collector and this runbook.

The specs cover the twenty P2 acceptance items of the requirements document plus
the verification ledger V-1..V-14. They run against a cluster somebody else
owns — the operator, KubeVirt, CDI, Envoy Gateway and the console proxy are
already installed — and every environment they create lives in a run namespace
they create and delete. Installing components, and the portal UI's own
acceptance, are out of scope.

Nothing in this directory claims a live result. The live rows are pending until
a run against the acceptance cluster writes them (`VM_E2E_EVIDENCE`) and the
table plus the manual procedures below are recorded in the issue. A `SKIP`
row, a run made with `VM_E2E_SKIP_PREFLIGHT=1`, and a `MANUAL` row without the
hand-performed step are **not** closure.

## Running

```sh
export KUBECONFIG=/path/to/acceptance.kubeconfig
export VM_E2E_IMAGE=<ready VMImage name>          # required
export VM_E2E_EVIDENCE=/tmp/vm-acceptance.md

make -C operator vm-e2e                           # all vm-acceptance specs
make -C operator vm-e2e VM_E2E_LABELS='acceptance:01'
make -C operator vm-e2e VM_E2E_LABELS='vm-acceptance && !disruptive && !fault-injection'
make -C operator vm-e2e-list                      # dry run, no cluster, no KUBECONFIG
make -C operator vm-e2e-cleanup                   # delete namespaces of an interrupted run
```

`make -C operator vm-e2e` sets `VM_E2E=1`; `TestE2E`'s default label filter
excludes `vm-acceptance` for the same reason it excludes `devenv-conformance`:
forgetting the make target must land on the cheap side. `VM_E2E_KUBECONFIG`
defaults to `$(KUBECONFIG)`; `VM_E2E_LABELS` to `vm-acceptance`; `VM_E2E_TIMEOUT`
(`go test -timeout`) to `240m`.

The suite prints every preflight result, then creates `vm-e2e-<run id>` (or
`VM_E2E_NAMESPACE` if set) with the run label `e2e.cubestack.io/run=vm-acceptance`
and privileged Pod Security (RDMA environments need it). At the end it deletes
every environment in the namespace first (so the controller's cleanup path runs),
then the namespace, then prints the evidence table to stdout and writes it to
`VM_E2E_EVIDENCE` when that is set.

If any preflight check fails, `BeforeSuite` fails with the list. Fix the
cluster; `VM_E2E_SKIP_PREFLIGHT=1` continues for debugging only, and its rows
are inconclusive.

### Labels

Defined in `labels.go` and mirrored in the Makefile comment:

| Label | Meaning |
|---|---|
| `vm-acceptance` | every acceptance spec |
| `acceptance:NN` | one acceptance item, 01..20 |
| `device:gpu` / `device:rdma` / `device:underlay` | needs the corresponding fixture |
| `feature:migration` (on the item 17 success case) | needs a second node |
| `disruptive` | item 15 deletes controller pods, the VM object and the SSH Service |
| `fault-injection` | item 14 injects create/schedule/import/passthrough/boot faults |
| `manual-step` | items 16 and 18 are manual procedures |

### Environment variables

Each variable is declared in `suite.go` or `preflight.go`; the defaults are the
values below.

| Variable | Default | Purpose |
|---|---|---|
| `VM_E2E_IMAGE` | (none — preflight fails) | Base VMImage: Ready, not deprecated, guest has sshd, `user` with sudo NOPASSWD, `python3`, `findmnt`/util-linux, `pciutils`, `ibv_devinfo`, `ib_write_bw` for the device items |
| `VM_E2E_PROXY` | direct | SOCKS5 URL (`socks5h://127.0.0.1:1080`) for a cluster reached through a jump host |
| `VM_E2E_PLATFORM_NAMESPACE` | `cubestack-system` | Platform namespace (console proxy default) |
| `VM_E2E_NAMESPACE` | `vm-e2e-<run id>` | Run namespace. Pin it when IPPool `spec.namespaces` must name it in advance |
| `VM_E2E_RUN_ID` | timestamp `0102-150405` | Suffix for the default namespace |
| `VM_E2E_UP_TIMEOUT` | `15m` | Create-to-Ready budget per environment (NFR budget is 5m; the timeout leaves room to observe progress) |
| `VM_E2E_STOP_TIMEOUT` | `5m` | Stopped budget |
| `VM_E2E_ALLOW_KIND` | unset | `1` admits a `kind-*` context; otherwise preflight refuses kind |
| `VM_E2E_CPU` / `VM_E2E_MEMORY` | `2` / `4Gi` | Default environment resources |
| `VM_E2E_TIMING_SAMPLES` | `1` | Item 1 create-to-Ready samples; set `20` for the P95 record |
| `VM_E2E_START_SAMPLES` | `1` | Item 6 Stopped-to-Running samples; set `20` for the P95 record |
| `VM_E2E_UNDERLAY_POOL` | unset | IPPool for items 6, 9, 13, 17's underlay cases |
| `VM_E2E_RDMA_POOL` | unset | RoCE IPPool; when unset preflight picks the sole `ai.cubestack.io/roce-pool=true` pool that lists the run namespace |
| `VM_E2E_SHARED_PVC` | unset | Bound RWX Filesystem PVC in the run namespace, items 11 and 12 |
| `VM_E2E_FAILING_IMAGE` | unset | VMImage whose import fails, items 10 and 14 |
| `VM_E2E_NO_AGENT_IMAGE` | unset | VMImage that declares `guestAgent: true` but never connects the agent, item 14 boot timeout |
| `VM_E2E_GPU_IMAGE` | `VM_E2E_IMAGE` | Guest image with `pciutils` and the MACA driver/`mx-smi`, items 7 and 14 passthrough |
| `VM_E2E_EVIDENCE` | unset | Path for the Markdown evidence table |
| `VM_E2E_SKIP_PREFLIGHT` | unset | `1` logs preflight failures and continues (inconclusive) |

Record the P95 evidence with:

```sh
VM_E2E_TIMING_SAMPLES=20 VM_E2E_START_SAMPLES=20 \
  make -C operator vm-e2e VM_E2E_LABELS='acceptance:01 || acceptance:06'
```

Item 1's summary reports the samples, min/avg/max/P95 and the observed maximum
`status.systemDisk.importProgress`; it asserts the phase carries a
`lastTransitionTime` and that the environment reports `importProgress` while the
system disk imports (polled every 500 ms). Item 6 reports the same distribution
for Stopped-to-Running plus the `/data` marker survival check.

### Preflight preconditions

The preflight reads the controller manager Deployment's flags rather than
assuming them: `--gateway-name`, `--gateway-namespace`, `--vm-disk-storage-class`,
`--vm-boot-timeout`, `--vm-roce-resource`, `--vm-roce-nad`, `--vm-gpu-model-label`,
`--console-proxy-namespace`. It then checks: not a kind context; the required
CRDs; KubeVirt `Deployed`; the Gateway `Accepted`+`Programmed` with an address;
Gateway `allowedListeners.namespaces.from: All` (the API default `None` refuses
every ListenerSet, so no SSH or L4 port is ever programmed); the base VMImage
Ready and not deprecated; the system-disk StorageClass; at least one Ready
schedulable node (and its `metax-tech.com/vfio-gpu` and RoCE resource totals);
the console proxy Deployment `cubestack-vm-console-proxy` available; the
underlay and RoCE pools admit the run namespace and are `Available`; TCP
reachability to the Gateway address (through `VM_E2E_PROXY` when set).

## Fixtures

The base image is a catalogue `VMImage` (`GuestAgent: true` so items 2 and 5 see
`GuestReady=True`). The guest runs sshd and the platform installs the user
`user` with passwordless sudo; the platform mints the SSH client key into
`status.sshClientKeySecret`.

**Underlay pool** (items 6, 9, 13, 17). An IPPool with `spec.namespaces` naming
the run namespace (pin `VM_E2E_NAMESPACE` first) and a `nadTemplate`
(cnv-bridge); `allowExact` left true unless you want item 9's non-exact
branch. The range must have free addresses and be disjoint from other NADs on
the same subnet:

```yaml
apiVersion: ipam.cubestack.io/v1alpha1
kind: IPPool
metadata:
  name: vm-e2e-underlay
spec:
  range: {start: 10.66.3.221, end: 10.66.3.240}
  allowExact: true
  namespaces: [vm-e2e-acceptance]
  nadTemplate:
    subnet: 10.66.3.0/24
    gateway: 10.66.3.254
    type: cnv-bridge
    bridge: br0
    macspoofchk: false
```

**RoCE pool** (item 8). An IPPool labelled `ai.cubestack.io/roce-pool: "true"`
listing the run namespace (or point `VM_E2E_RDMA_POOL` at one), with a
`nadTemplate` for the RoCE network. Two nodes/VFs must advertise the RoCE
resource (`VM_E2E_RDMA_POOL`/preflight reports the count), and the guest image
must include `rdma-core` (`ibv_devinfo`) and `perftest` (`ib_write_bw`).

**Shared PVC** (items 11, 12). A Bound `ReadWriteMany` `Filesystem` PVC in the
run namespace; name it in `VM_E2E_SHARED_PVC`. The suite never creates or
deletes it.

**Failing image** (items 10, 14). A VMImage whose source cannot be imported
(for example a registry tag that does not exist), Ready=False is fine; the
controller must surface `ImportFailed`. Create it with `minSystemDisk` no larger
than the suite's default 20Gi or the item sizes the disk from the catalogue.

**No-agent image** (item 14 boot timeout). A VMImage declaring `guestAgent: true`
whose guest never runs or connects the agent (for example sshd boots but
qemu-guest-agent is absent), with `minSystemDisk` ≤ 20Gi. The spec asserts the
declaration; if it is `guestAgent: false`, the controller would not wait for
the agent and the spec fails with that explanation.

**GPU image** (item 7). Optional; defaults to `VM_E2E_IMAGE`. Must contain
`pciutils` (`lspci`), the MACA driver and `mx-smi`. The node must expose
`metax-tech.com/vfio-gpu` (KubeVirt `permittedHostDevices` matching 9999:4001).
On a single-card cluster item 7 also checks that a second environment is
`Pending` with `InsufficientGpu` and no VMI.

## Item matrix

| Item | What the spec does | Fixture / skip condition | Manual half |
|---:|---|---|---|
| 1 | Create-to-Ready samples, `importProgress`, phase `lastTransitionTime`, P95 ≤ 5m | — | — |
| 2 | Phase/condition/endpoint consistency while Running and Stopped, stable over 3 s | — | — |
| 3 | `vnc`/`serial` endpoints, console HTTPRoute exists, unauthenticated proxy GET 401 and foreign `Origin` 403 | — | **M3**: portal browser VNC/serial login |
| 4 | Status SSH address, key login as `user`, host key unchanged across stop/start | — | — |
| 5 | Stop removes VMI and virt-launcher pods; VM/root PVC kept; phase Stopped | — | — |
| 6 | Restart data marker and Stopped-to-Running P95 ≤ 3m; underlay fixed IP across stop/start | `VM_E2E_UNDERLAY_POOL` for the underlay case | — |
| 7 | One hostDevice `vfio-gpu`, launcher requests 1 card, guest `lspci` 9999:4001 exactly once, `mx-smi`, single-card exclusivity | GPU node (`GPUCapacity ≥ 1`), `VM_E2E_GPU_IMAGE` for pciutils+MACA | — |
| 8 | Both guests `ibv_devinfo` `PORT_ACTIVE`, RoCE v2 GID, `ib_write_bw` Gb/sec | RoCE pool + `RoCECapacity ≥ 2`, perftest in image | — |
| 9 | Underlay claim/NAD created, duplicate Exact claim rejected, delete frees claim/NAD/route, address reusable | `VM_E2E_UNDERLAY_POOL` | — |
| 10 | Imported root disk boots, SSH works; failing image yields Failed `ImportFailed` in phase, StorageReady and systemDisk | `VM_E2E_FAILING_IMAGE` for the failure case | — |
| 11 | Owned block data disk mounts and survives stop/start; shared RWX filesystem mounts and survives | `VM_E2E_SHARED_PVC` for the shared case | — |
| 12 | Delete stops guest before deleting owned disk; owned non-retained removed; retained root+data kept without ownerRef and reused by a same-name environment; shared PVC untouched; no leftover derived objects | `VM_E2E_SHARED_PVC` for the shared check | — |
| 13 | Second project namespace: SSH Service and launcher pod unreachable in both directions; underlay address unreachable from the other project | `VM_E2E_UNDERLAY_POOL` for the underlay probe | **M13**: portal cross-project console/SSH/app authorization |
| 14 | Create refusal (`SystemDiskTooSmall`), unschedulable `Pending`, import `ImportFailed`, GPU `Pending` with `InsufficientGpu`/`GpuNotReadyOnNode`/`GpuUnavailable`, boot timeout `GuestBootTimeout` — each with reason and message and non-empty status | `VM_E2E_FAILING_IMAGE`, `VM_E2E_NO_AGENT_IMAGE`; passthrough case skips at `GPUCapacity ≥ 8` | — |
| 15 | Controller pod restart, VM deletion, SSH Service deletion converge to exactly one VM/VMI/pod with no orphans; deleting the environment leaves nothing | `disruptive`; kills the controller manager pods | — |
| 16 | Manual | `manual-step` | **M16**: air-gapped install and upgrade drill |
| 17 | Stopped request rejected (`NotRunning` or the `LiveMigratable=False` reason); single-node request rejected (`NoCompatibleNode`/`SubnetMismatch`); multi-node live migration to another node with host key, disk content and underlay IP intact, or explicit refusal | second node for success; `LiveMigratable=False` skips with the reason; underlay pool optional | — |
| 18 | Manual | `manual-step` | **M18**: node-failure rebuild (VM-DEV-29, #524/#700) |
| 19 | Online grow refused `StopRequiredForResize`; stopped shrink refused `ShrinkNotSupported`; stopped grow accepted; guest root/blockdev and PVC requests grow | — | — |
| 20 | Port `ssh` -> `PortCollision`; `Bad_Name` -> `PortNameInvalid`; `sctp` rejected at admission; HTTP 200, TCP echo, UDP echo (UDP skipped under a TCP-only SOCKS proxy) | Direct route to the Gateway for UDP | — |

Notes:

- Item 13's automated probe asserts that project A cannot reach project B's
  SSH Service or launcher pod and vice versa. If the deployed controller does
  not render isolation between project namespaces, this spec fails, and that
  failure is the item's result — do not weaken the probe.
- Item 17's success case needs a base image whose system disk is `ReadWriteMany`
  `Block` (otherwise `LiveMigratable=False/DiskNotShared` and the spec records a
  `SKIP` row with that reason). The no-target refusal case runs only on a
  single-node cluster. A rejected request that names `NoCompatibleNode` or
  `SubnetMismatch` satisfies the item's "or explicit refusal" clause and is
  recorded as `PASS` with the reason and message.
- Item 14's passthrough fault asks for `GPUCapacity+1` cards. On a cluster with
  8 cards that would hit the per-environment limit of 8 (a create-time refusal),
  so the spec records a `SKIP` row instead.
- Item 20's UDP probe needs a direct route to the Gateway: `VM_E2E_PROXY` is a
  SOCKS5 proxy and forwards TCP only, so the UDP case records a `SKIP` row with
  that reason.
- Every environment is deleted by `DeferCleanup` even when a spec fails midway;
  an interrupted binary may leave its namespace — `make -C operator vm-e2e-cleanup`
  removes it by the run label.

## Manual procedures

### M3 — portal VNC and serial login (item 3)

The automated half proves the endpoints are published, the console HTTPRoute
exists, and the console proxy refuses unauthenticated requests (401) and
mismatched origins (403). In the portal (Project UI, out of scope of this
suite), with a Running environment:

1. Open the environment's VNC console; log in as `user` and run a command.
2. Open the serial console; log in and run a command.
3. Confirm both return to the console after closing and reopening the browser tab.

Record: portal version/URL, environment name, date/time, what was typed in each
console, and any errors.

### M13 — portal cross-project authorization (item 13)

Run the automated item 13 first (it proves the L3 path between the two project
namespaces is blocked).

1. Log in to the portal as a user who can see only project B.
2. Try to open project A's console (VNC/serial), SSH endpoint and application
   port link directly (paste the URL, do not rely on the menu).
3. Confirm each is denied with an authorization error, not a blank page or a
   connection to the guest.
4. When the cluster has underlay pools, also confirm project B's guest cannot
   reach project A's underlay address (`ping`/TCP 22 from the guest) and note
   the pool/VLAN topology used.

Record: both project namespaces, the identity used, the URLs tried, the exact
response for each, and the underlay pool/VLAN result.

### M16 — air-gapped install and upgrade drill (item 16)

This is a cluster-level drill, not a per-environment spec.

1. On a cluster with no internet access, install CubeStack and the platform
   components from the offline bundle/registry (see the installer and the
   release notes). Confirm no image pull or chart fetch reaches outside the
   cluster.
2. Create an environment (the suite's `VM_E2E_IMAGE` works), wait until
   Running/Ready, write a marker on its root disk, and start a port probe.
3. Stop a second environment so one is Running and one is Stopped.
4. Run the upgrade to the next CubeStack version with the documented procedure.
5. Confirm: both environments keep their state (Running stays Running, Stopped
   stays Stopped), addresses, host keys and marker data; the controller manager
   and KubeVirt/CDI versions report the new version; no manual recreation or
   patch was needed.
6. Record: starting and ending versions, bundle names, commands, `kubectl get`
   before/after output, marker/SSH results, and every manual step taken (the
   requirement is **no manual steps**; any needed step is a finding).

### M18 — node-failure rebuild (item 18)

Automatic rebuild after node failure per VM-DEV-29 is being implemented by the
pending change (#524/#700). Until that merges and is deployed, record item 18
as a known limitation in the operations doc and in the issue.

Once deployed:

1. Create an environment and record its node, VirtualMachine/VMI UIDs, pod,
   SSH address, underlay IP (if any) and a disk marker.
2. Fail the guest's node (power off, or drain and cordon — note which).
3. Observe the environment: it must leave Ready with a reason, then rebuild on
   a healthy node with a new VM/VMI/pod, the same underlay address (if static)
   and the disk data intact; no manual delete is allowed.
4. Record: failure mode, time to detect, phase/conditions during the outage,
   time to Ready again, new node, UID changes, address/marker checks, and any
   step that was needed by hand.

## Verification ledger (V-1 .. V-14)

The #526 acceptance criterion names V-1..V-13; V-14 is also in the design.
Statuses below are what the repository and prior verification currently
support. Rows marked *live pending* need a real-cluster run recorded in the
issue; a row that stays pending must instead be recorded as a **known
limitation** in the operations doc before #526 closes.

| Item | Subject | Current status / evidence |
|---|---|---|
| V-1 | CDI cross-namespace golden clone | **Closed.** CDI v1.65.0 clones a PVC across namespaces (`source.pvc.namespace`) in ~6 s and the VM boots; direct clone for #514. Exercised live by items 1 and 10 |
| V-2 | virtiofs shared data volume | **Verified with a gate requirement.** Passed on KubeVirt v1.9.1 (writable both ways, live-migrates under masquerade); requires the alpha `EnableVirtioFsStorageVolumes` feature gate — record as a known limitation/requirement in the operations doc. Exercised by item 11's shared case |
| V-3 | MetaX GPU model label and hostDevices rendering | Unit-tested; live `lspci`/`mx-smi` is acceptance item 7 (**live pending**) |
| V-4 | RoCE VF auto address, guest `ibv_devinfo`, two-VM `ib_write_bw` | Automated as item 8 (**live pending**) |
| V-5 | Unpinned CPU model live migration | `LiveMigratable=False` with `CpuModelUnpinned` unit-tested (`internal/controller/vm_migration_test.go`); item 17 checks the condition live (**live pending**) |
| V-6 | Console proxy with a hung guest or stopped sshd | **Open.** No automated spec covers a hung guest/stopped sshd; verify manually via the serial/VNC console and record or document as a known limitation |
| V-7 | IPv4 underlay static-pool address across stop/start and migration | Automated as items 6 (underlay case) and 17 (**live pending**) |
| V-8 | Concurrent L4 port allocation | Unit: `internal/controller/portalloc_test.go` ("does not let a second caller read the pool while the first holds it (V-8)") |
| V-9 | Concurrent claims on the same pool, single-writer discipline | Unit: `internal/controller/ipam/ipclaim_controller_test.go` ("gives every claim in a pool its own address"); live workload check pending |
| V-10 | Audit `DuplicateAddress` without a race | Unit: `internal/controller/ipam/audit_test.go`; live check pending |
| V-11 | NAD holding the same address during migration: no audit `DuplicateAddress`/`OrphanedNAD` | **Live pending** — audit `audit_test.go` covers duplicate and orphaned NADs in envtest; the migration-time NAD overlap needs a real-cluster record |
| V-12 | Deleting an environment removes its address from the NIC; no duplicate ARP | Partly covered by items 9 and 12 (claim and NAD gone after delete); duplicate-ARP observation on the wire is **live pending** |
| V-13 | `spec.exclude` online remedy: `Available=False / RangeFullyExcluded` | Unit: `internal/controller/ipam/ippool_controller_test.go`; live check pending |
| V-14 | Underlay return-route ownership | **Completed** 2026-12-12 on cs1 (real machine, KubeVirt v1.10.0); evidence in the PR #616 discussion |

## What to paste into #526

1. The Markdown table from `VM_E2E_EVIDENCE` for the full
   `VM_E2E_LABELS='vm-acceptance'` run (with `VM_E2E_TIMING_SAMPLES=20` and
   `VM_E2E_START_SAMPLES=20`), noting the commit/tag under test, cluster,
   KubeVirt/CDI versions and image names.
2. The manual evidence for M3, M13, M16 and M18 with dates, versions and exact
   results.
3. For any `SKIP` row: either re-run with its fixture or explain why the item
   does not apply.
4. The V-table with each pending row closed by its evidence or recorded as a
   known limitation in the operations doc.
