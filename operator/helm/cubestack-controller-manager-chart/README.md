# cubestack-controller-manager-chart

The CubeStack operator chart: installs the `ai.cubestack.io` CRDs
(ModelVersion, InferenceRuntimeProfile, InferenceService, DevEnvironment,
Dataset), their L1 validating admission policies (VAPs) and bindings, the
`ipam.cubestack.io` CRDs (`ippools.ipam.cubestack.io`,
`ipclaims.ipam.cubestack.io`), and the controller manager. `Dataset` is a
spec-only registry CRD without a controller. InferenceService workloads are
LeaderWorkerSets, but the chart installs only the `ai.cubestack.io` and
`ipam.cubestack.io` CRDs — the `leaderworkerset.x-k8s.io` /
`disaggregatedset.x-k8s.io` CRDs come with the upstream LeaderWorkerSet
controller prerequisite below.

## Prerequisites

- Kubernetes **>= 1.30** (ValidatingAdmissionPolicy support).
- **gateway-api CRDs** installed in the cluster. The manager watches
  Gateway/HTTPRoute/TCPRoute/UDPRoute at startup and fails to boot without these
  CRDs.
  The chart does not install them. Example for a kind cluster:

  ```bash
  GW_VER="$(awk '$1=="sigs.k8s.io/gateway-api" {print $2}' operator/go.mod)"
  kubectl apply -f "$(go env GOMODCACHE)/sigs.k8s.io/gateway-api@${GW_VER}/config/crd/standard"
  ```

- **Envoy Gateway >= v1.9.1**, which provides the `EnvoyProxy` CRD *and* the
  controller that programs the Gateway, so the CRDs must be in place before the
  chart can be installed. v1.9.1 is the version ListenerSet reconciliation is
  verified on — an older one accepts the Gateway but never programs the
  ListenerSets, so no L4 listener ever appears. The Gateway you create below
  names the `eg` GatewayClass that this install creates:

  ```bash
  helm install eg oci://docker.io/envoyproxy/gateway-helm --version v1.9.1 \
    -n envoy-gateway-system --create-namespace
  ```

- **A GatewayClass that carries an `EnvoyProxy`.** The dataplane behind the
  Gateway — its Service type and the proxy image — is whatever the `EnvoyProxy`
  referenced by that class's `spec.parametersRef` says. A class with no
  `parametersRef` gets Envoy Gateway's built-in defaults: a `LoadBalancer`
  Service, which never gets an address on a cluster with no load-balancer
  controller (nothing is published at all), and the proxy image pulled from
  `docker.io` (unreachable on a cluster with no egress to Docker Hub, so the
  proxy pods go `ImagePullBackOff`). Point the `eg` class at one before you
  create the Gateway, and set **both** settings in it:

  ```yaml
  apiVersion: gateway.envoyproxy.io/v1alpha1
  kind: EnvoyProxy
  metadata:
    name: cubestack-dataplane
    namespace: envoy-gateway-system
  spec:
    provider:
      type: Kubernetes
      kubernetes:
        envoyDeployment:
          container:
            # Must be an image your nodes can pull, at the tag matching the
            # Envoy Gateway version above.
            image: registry.cubestack.io:5000/envoyproxy/envoy:distroless-v1.39.1
        envoyService:
          # NodePort is what makes a cluster with no load-balancer controller
          # work (see the L4 port pool section).
          type: NodePort
  ---
  apiVersion: gateway.networking.k8s.io/v1
  kind: GatewayClass
  metadata:
    name: eg
  spec:
    controllerName: gateway.envoyproxy.io/gatewayclass-controller
    parametersRef:
      group: gateway.envoyproxy.io
      kind: EnvoyProxy
      name: cubestack-dataplane
      namespace: envoy-gateway-system
  ```

  The image has to be restated here rather than left to Envoy Gateway's global
  `envoy-gateway-config` provider block: an `EnvoyProxy` is a provider config in
  its own right, so an image mirrored globally is not guaranteed to reach a
  class that has one. Spelling it out works either way.

- **A Gateway, and the `ClientTrafficPolicy` that goes with it.** The chart
  creates neither. The manager boots without them (it only needs the gateway-api
  CRDs) and reports `RouteReady=False, reason=GatewayNotFound` for every
  `spec.route.aigatewayRouter` service until the Gateway exists, but nothing the
  operator publishes or exposes carries traffic without one. Create both before
  or after installing the chart — the operator picks them up either way:

  ```yaml
  apiVersion: gateway.networking.k8s.io/v1
  kind: Gateway
  metadata:
    name: cubestack-gateway        # must match gateway.name
    namespace: envoy-gateway-system  # must match gateway.namespace
  spec:
    gatewayClassName: eg           # the class established above
    # ListenerSets contributed by tenant namespaces (one per DevEnvironment) are
    # rejected unless the Gateway opts in: the API default is "None", which
    # refuses every one of them.
    allowedListeners:
      namespaces:
        from: All
    listeners:
      - name: http
        port: 80
        protocol: HTTP
        # Routes from every namespace may attach; allowedRoutes.kinds is left
        # unset so the API derives them from the protocol (HTTPRoute, GRPCRoute).
        allowedRoutes:
          namespaces:
            from: All
  ---
  apiVersion: gateway.envoyproxy.io/v1alpha1
  kind: ClientTrafficPolicy
  metadata:
    name: cubestack-gateway-ai
    namespace: envoy-gateway-system
  spec:
    targetRefs:
      - group: gateway.networking.k8s.io
        kind: Gateway
        name: cubestack-gateway     # must match gateway.name
    connection:
      bufferLimit: 50Mi
    http2:
      initialStreamWindowSize: 16Mi
      initialConnectionWindowSize: 24Mi
  ```

  The `ClientTrafficPolicy` is a prerequisite of the Agent Router path, not a
  tuning extra: a published request's body is buffered whole so the model name
  can be read out of it, which the API's 32KiB `bufferLimit` default is too
  small for, and the HTTP/2 flow-control windows are raised above the CRD
  defaults. Without it large requests fail at the Gateway.

  `allowedListeners` is what admits the per-environment ListenerSets (see the
  L4 port pool section); `from: All` also means who may contribute a listener
  is decided by RBAC alone — anyone who can create a `ListenerSet` in their own
  namespace can publish a listener on this Gateway. If the cluster's tenants are
  not mutually trusted, select the namespaces explicitly instead.

  The names and namespace above are the defaults the chart expects, so a Gateway
  created this way needs no `--set` at all. Create it elsewhere and point the
  chart at it with `gateway.name` / `gateway.namespace`. `operator/test/e2e/assets/gateway.yaml`
  is the same pair, applied by the operator's own end-to-end setup.

- The **Agent Router** (`ai-gateway-controller` v1.1.0, namespace
  `ai-gateway-system`) running in the cluster, which provides the
  `AIGatewayRoute` / `AIServiceBackend` CRDs a published model catalog entry is
  written into. The manager degrades without it instead of failing: a service
  with a non-empty `spec.route.aigatewayRouter` reports `RouteReady=False,
  reason=AgentRouterUnavailable` and no catalog entry is created.

- The **two shared catalog routes**, in `gateway.namespace`: the
  `AIGatewayRoute`s `cubestack-ai-gateway` (public) and
  `cubestack-ai-gateway-private` (private) serve all four catalog paths —
  `/v1/chat/completions`, `/v1/completions`, `/v1/responses`, `/v1/messages`
  and `/v1/images/generations` — through each service's OpenAI-schema
  `AIServiceBackend`; the Agent Router's ext_proc translates `/v1/messages`
  from Anthropic to OpenAI and back. Services select a visibility with
  `spec.route.aigatewayRouter` and the paths they expose with
  `spec.route.paths`. The operator creates either object when it is missing and
  owns their `spec.rules` entirely: on every reconcile it rebuilds the rules
  from every published service, so rules added by hand are overwritten. The
  rule set caps the catalog at 15 models; a service that does not fit reports
  `RouteReady=False, reason=CatalogFull`.

  Rules are matched on the `x-ai-eg-model` request header, which ext_proc
  derives from the request body's `model` field — clients do not send it.
  Cross-namespace references are authorized by the per-service `ReferenceGrant`
  the operator creates, which covers both hops the catalog makes into the
  service's namespace: the shared route's reference to the `AIServiceBackend`s,
  and the child `HTTPRoute` the Agent Router expands that route into
  referencing the `Backend`. No platform-wide grant is assumed.

  The plain `HTTPRoute`s `cubestack-openai-paths` / `-private` are retired: the
  operator clears their rules (or deletes them when it created them). Path-based
  plain routes bypassed the ext_proc model lookup and buffered whole responses,
  so nothing is served through them any more.

- The **upstream LeaderWorkerSet controller** running in the cluster, which
  provides the `leaderworkerset.x-k8s.io` / `disaggregatedset.x-k8s.io` CRDs
  as well as the controller: the manifest below is the pinned lws module's
  `config/default` and includes its CRDs. Without the controller,
  LeaderWorkerSet workloads never materialize pods, so InferenceServices can
  never reach `Ready=True`. Install it from the pinned lws version in
  `operator/go.mod`, e.g. via the operator's `make -C operator helm-e2e-setup`
  (provisions a kind cluster) or the upstream lws release manifests:

  ```bash
  LWS_VER="$(awk '$1=="sigs.k8s.io/lws" {print $2}' operator/go.mod)"
  kubectl apply --server-side -f \
    "$(go env GOMODCACHE)/sigs.k8s.io/lws@${LWS_VER}/config/default"
  ```

  No cert-manager is required: LWS v0.10.0 manages its own webhook
  certificates.

## Install

From a fresh checkout, run `make -C operator helm-crds-sync` first: the chart
directory's `crds/` is not committed — it is populated from
`operator/config/crd/bases` at package/install time (`helm-crds-sync` is a
prereq of `helm-package` and `helm-e2e-install`, so packaged charts and the
`helm-e2e-*` flow already contain the CRDs).

```bash
helm install cubestack ./helm/cubestack-controller-manager-chart -n cubestack-system --create-namespace
```

The platform GPU catalog is not part of the chart. The controller reads
`cubestack-system/cubestack-gpu-catalog` (key `catalog.yaml`) and treats it as
platform data owned by the installer: the installer creates it with the
platform's GPU types, engine builds and entrypoint mappings, and owns its
lifecycle across upgrades. Without it, services whose profiles request GPUs
fail resolution with `CatalogInvalid` ("GPU catalog ConfigMap
cubestack-system/cubestack-gpu-catalog not found").

`operator/config/catalog/` carries a minimal example for clusters without an
installer: `kubectl apply -k operator/config/catalog`. Copy its shape into the
installer's own source of truth rather than editing the cluster object.

The catalog only names the engine entrypoint ConfigMaps
(`builds[*].entrypoints`); the chart does not ship those ConfigMaps either. The
platform installer — or the model bundle that owns the engine build — must
create them in `cubestack-system` before services resolve through the catalog.
Installing them after the catalog is safe with the current controller (missing
slot sources are polled), but ordering them first avoids a transient
resolution failure on rollout.

### Install from the OCI registry

The chart is published to the team's Harbor registry as an OCI artifact. The
prerequisites above still apply — gateway-api CRDs and the upstream
LeaderWorkerSet controller must already be installed (the chart installs the
`ai.cubestack.io` and `ipam.cubestack.io` CRDs only):

```bash
helm install cubestack oci://harbor.isuanova.com/suanova/cubestack-controller-manager-chart \
  --version 0.1.0 -n cubestack-system --create-namespace
```

### Image overrides

The default image is `harbor.isuanova.com/suanova/cubestack-controller-manager:latest`
(the team's registry). Override repository and tag with `--set`:

```bash
helm install cubestack ./helm/cubestack-controller-manager-chart -n cubestack-system \
  --create-namespace \
  --set image.repository=myregistry.example.com/cubestack \
  --set image.tag=v1.2.3
```

`image.pullPolicy` sets the manager container's `imagePullPolicy` and defaults
to `IfNotPresent`. Local kind testing therefore works with the `:latest`
default: the built image is kind-loaded into the cluster, and `IfNotPresent`
makes the loaded image win over the registry instead of the kubelet's `Always`
default for `latest` tags triggering a remote pull. Set it to `Always` where
the tag is mutable and a re-pushed image should be picked up without the pod
being deleted:

```bash
helm install cubestack ./helm/cubestack-controller-manager-chart -n cubestack-system \
  --create-namespace --set image.pullPolicy=Always
```

### Replicas and scheduling

`replicaCount` sets the manager Deployment's replica count. The manager is
leader-elected, so a second replica is a hot standby rather than extra
capacity: it serves nothing until the leader's lease expires, then takes over.
One replica is a single point of failure; use 2 or more for an HA control
plane:

```bash
helm install cubestack ./helm/cubestack-controller-manager-chart -n cubestack-system \
  --create-namespace --set replicaCount=2
```

`nodeSelector` and `tolerations` are rendered into both the manager and the
console proxy pod specs when set, and omitted otherwise. `affinity` applies only
to the manager pod spec; it is how the platform's HA switch keeps manager
replicas apart, writing required hostname anti-affinity with the selector
`control-plane: controller-manager`, which needs at least as many nodes as
replicas or the extra pods stay `Pending`.

```bash
helm install cubestack ./helm/cubestack-controller-manager-chart -n cubestack-system \
  --create-namespace --set replicaCount=2 \
  --set-json 'affinity={"podAntiAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":[{"topologyKey":"kubernetes.io/hostname","labelSelector":{"matchLabels":{"control-plane":"controller-manager"}}}]}}'
```

### Console proxy

The chart also installs `cubestack-vm-console-proxy`, a stateless Deployment of
the same image running `--mode=console-proxy`. It verifies the portal's session
cookie, checks project access with one `SubjectAccessReview`, and forwards the
VNC and serial console websockets at `/dev/<ns>/<name>/console/{vnc,serial}` to
KubeVirt. The portal console supplies the browser client for those endpoints.
The manager publishes each VMEnvironment's console route to it through
`--console-proxy-namespace`, which the chart renders as the release namespace.

`consoleProxy.replicaCount` scales the proxy independently of the manager's
`replicaCount`; the proxy is not leader-elected and keeps no state.
`nodeSelector` and `tolerations` apply to both Deployments, while
`consoleProxy.affinity` applies only to the proxy pod spec; the proxy uses the
same `image.*` values as the manager. When scaling the proxy above one replica,
set required hostname anti-affinity selecting the proxy's own pods:

```bash
helm install cubestack ./helm/cubestack-controller-manager-chart -n cubestack-system \
  --create-namespace --set consoleProxy.replicaCount=2 \
  --set-json 'consoleProxy.affinity={"podAntiAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":[{"topologyKey":"kubernetes.io/hostname","labelSelector":{"matchLabels":{"control-plane":"vm-console-proxy"}}}]}}'
```

The proxy signs no cookies — it only verifies the ones the portal mints with
`SESSION_SECRET`. `consoleProxy.sessionSecret.name` and
`consoleProxy.sessionSecret.key` name the portal's Secret and the key inside
it, defaulting to `cubestack-portal-session-secret` / `session-secret` (the
Secret the portal chart installs for a release named `cubestack-portal` in
the same namespace). On a cluster without that portal release, create the
Secret (or point these values at an existing one) before installing the
chart; otherwise the proxy pod stays in `ContainerCreating` waiting for it:

```bash
helm install cubestack ./helm/cubestack-controller-manager-chart -n cubestack-system \
  --create-namespace \
  --set consoleProxy.sessionSecret.name=cubestack-portal-session-secret \
  --set consoleProxy.sessionSecret.key=session-secret
```

The proxy authorizes each connection with a `SubjectAccessReview` for the
session's `sub` (the htpasswd username) asking for `get` on the target
`VMEnvironment`. Portal usernames therefore need that grant in the namespace
that hosts the environment; the portal chart's ServiceAccount permissions do
not apply to them. For example:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: vm-console-viewer
  namespace: <project>
rules:
- apiGroups: ["ai.cubestack.io"]
  resources: ["vmenvironments"]
  verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: <user>-vm-console
  namespace: <project>
subjects:
- kind: User
  name: <user>
  apiGroup: rbac.authorization.k8s.io
roleRef:
  kind: Role
  name: vm-console-viewer
  apiGroup: rbac.authorization.k8s.io
```

Without a binding for the user, the proxy rejects the console with `403`
even though the portal can display the environment. The chart also ships
the `vmenvironments-console-proxy-ai-cubestack-io` ValidatingAdmissionPolicy,
which restricts the proxy ServiceAccount's cluster-wide `patch` grant to the
`ai.cubestack.io/console-session-at` annotation.

If the proxy Deployment is missing or has no available replica, the manager
reports `RouteReady=False` with reason `ConsoleProxyUnavailable` and a Warning
event; running environments stay up and their SSH endpoints keep working.

### Upgrading an existing release

Helm installs the CRDs in this chart's `crds/` directory once, on `helm install`,
and never manages them again: `helm upgrade` neither updates nor deletes them,
and `helm uninstall` leaves them behind (see Uninstall). A release upgraded to a
chart whose CRDs carry new fields therefore keeps the schema it was installed
with, and the API server **prunes** a field the stored schema does not know — the
write succeeds, the field is gone, and the manager reads it as unset. Nothing
reports a difference between what the release believes it installed and what the
cluster holds.

That is true of every field added since the release was installed, not only of
the ones a given version adds. Apply the CRDs before upgrading:

```bash
make -C operator helm-crds-sync
kubectl apply --server-side --force-conflicts -f operator/helm/cubestack-controller-manager-chart/crds/
helm upgrade cubestack ./operator/helm/cubestack-controller-manager-chart -n cubestack-system
```

`--force-conflicts` is needed because Helm's `crds/` install field-manages the
CRDs it creates; a server-side apply without it is rejected on an existing
release. The `ipam.cubestack.io` CRDs come from the same `crds/` directory and
are covered by those commands. Apply them before `helm upgrade`: the
installer's upgrade does the same CRD pre-apply before its `helm upgrade`, and
applying only afterwards would let the old schemas prune fields written by the
new manager. Existing `IPPool` and `IPClaim` objects are cluster data rather than
Helm-managed resources, so they survive the apply and the upgrade. Spell the
CRDs by full name — `ippools.ipam.cubestack.io` and
`ipclaims.ipam.cubestack.io` — because the bare plural `ippools` also names
Whereabouts' `ippools.whereabouts.cni.cncf.io`. To apply just the IPAM pair:

```bash
make -C operator helm-crds-sync
kubectl apply --server-side --force-conflicts \
  -f operator/helm/cubestack-controller-manager-chart/crds/ipam.cubestack.io_ippools.yaml \
  -f operator/helm/cubestack-controller-manager-chart/crds/ipam.cubestack.io_ipclaims.yaml
kubectl get crd ippools.ipam.cubestack.io ipclaims.ipam.cubestack.io
helm upgrade cubestack ./operator/helm/cubestack-controller-manager-chart -n cubestack-system
```

Without a checkout, `helm show crds` reads the same files out of a published
chart:

```bash
helm show crds oci://harbor.isuanova.com/suanova/cubestack-controller-manager-chart \
  --version 2.0.0 | kubectl apply --server-side --force-conflicts -f -
helm upgrade cubestack oci://harbor.isuanova.com/suanova/cubestack-controller-manager-chart \
  --version 2.0.0 -n cubestack-system
```

### Upgrading from a chart that created the Gateway

**Upgrading a release installed from a chart that still shipped the Gateway
deletes it**, along with its `ClientTrafficPolicy` and, from an even earlier
release, the `EnvoyProxy` it tracked. Helm removes the resources a release owns
that have dropped out of its manifest, and this chart now carries neither
object. The flag the manager receives changes too: `--gateway-namespace` used to
follow the release namespace, and now follows `gateway.namespace` —
`envoy-gateway-system` by default.

Every published InferenceService route and every DevEnvironment ListenerSet goes
`GatewayNotFound` the moment the old release's objects are pruned, and nothing
recovers until a Gateway matching `gateway.name` / `gateway.namespace` exists.

Where the platform Gateway goes decides whether the upgrade has a gap. The old
chart put both objects in the **release namespace** (`cubestack-gateway` and
`cubestack-gateway-ai`), and the release still owns them until the upgrade prunes
them — so no second Gateway may take their place there beforehand:

- **Move them to `envoy-gateway-system`** (the default, and where Envoy Gateway
  itself runs): create the platform Gateway and its `ClientTrafficPolicy` there
  before upgrading. They collide with nothing the release owns, the old pair is
  pruned harmlessly, and both `gateway.name` and `gateway.namespace` already
  default to the new location — no `--set` needed. No gap in service. This is
  what to do by default.
- **Keep them in the release namespace**: they cannot pre-exist under those
  names — the release owns them, and the upgrade deletes them either way. Either
  accept a gap between the upgrade finishing and your recreating them, or
  pre-create a Gateway under a *different* name in that namespace, with a
  `ClientTrafficPolicy` (under a new name too — `cubestack-gateway-ai` is
  release-owned there as well) `targetRefs`-ing it, and pass `--set
  gateway.name=<that name> --set gateway.namespace=<release namespace>`: the
  namespace flag is needed either way, since the manager's default is
  `envoy-gateway-system`. Only the pre-create route avoids the gap.

The `ClientTrafficPolicy` may live wherever you like — it reaches the Gateway
through its `targetRefs`, which name the Gateway's namespace — so only the
Gateway's own name and namespace have to match what the manager is told.

Whichever you pick, the YAML's `allowedListeners` and `allowedRoutes` opt-ins are
what the deleted Gateway carried — leave them out and the Gateway comes up but
every ListenerSet is rejected.

To see what the upgrade will remove, compare the release's stored manifest with
the new render. `kubectl diff` cannot show this on its own: a resource Helm is
about to delete is simply absent from the new manifest, so it never reaches the
diff.

```bash
helm get manifest cubestack -n cubestack-system > /tmp/before.yaml
helm template cubestack ./helm/cubestack-controller-manager-chart -n cubestack-system > /tmp/after.yaml
diff /tmp/before.yaml /tmp/after.yaml
```

Export the objects first if you want them back afterwards: the deleted Gateway
is not recoverable from the release, and `helm rollback` restores a manifest that
recreates it only because the old chart still contains it.

**An earlier release of this chart tracked an `EnvoyProxy` of its own
(`cubestack-gateway-proxy`), and upgrades delete it**, since the chart no longer
carries one. The dataplane does not fall back to that object's settings but
to Envoy Gateway's defaults — `LoadBalancer`, and the proxy image from
`docker.io`. Before upgrading a release that owned one, create the class-level
`EnvoyProxy` under Prerequisites (the `eg` class's `parametersRef`) and confirm
the Gateway is served by it, or the cluster's environments lose their published
addresses on a cluster with no load-balancer controller and the proxy pods go
`ImagePullBackOff` on one that cannot reach Docker Hub. Check with:

```bash
kubectl get gatewayclass eg -o jsonpath='{.spec.parametersRef}{"\n"}'
kubectl -n envoy-gateway-system get envoyproxy
```

### Gateway configuration (publishing)

A non-empty `spec.route.aigatewayRouter` on an InferenceService publishes it
into the Agent Router model catalog: `cubestack-ai-gateway` (public) or
`cubestack-ai-gateway-private` (private). The catalog objects of the service
attach to the platform Gateway, which serves the shared catalog hostname.
**The chart does not create that Gateway or the two shared routes** — the
platform does (Prerequisites), and this section is about pointing the operator
at the Gateway. One HTTP listener on :80 that routes from any
namespace may attach to, plus the `allowedListeners` opt-in the per-environment
ListenerSets need (see the L4 section), is what the Gateway has to carry for the
operator's objects to work.

The proxy fleet behind it — its Service type, its image, its scaling — belongs
to the `EnvoyProxy` the Gateway's GatewayClass references (Prerequisites), which
the platform owns and every Gateway of that class shares. That is deliberate:
two Gateways of one class must not disagree about how their shared dataplane is
exposed.

The `ClientTrafficPolicy` that carries the connection buffer and HTTP/2
flow-control windows the Agent Router's request translation needs — it buffers
a whole request body to read the model name out of it, which the API's 32KiB
default is too small for — is the platform's as well, and travels with the
Gateway (the YAML under Prerequisites includes it). Only the cluster's Envoy
Gateway controller reads it, so on a cluster without one it is inert.

`gateway.name` and `gateway.namespace` are the pair several readers have to
agree on: they are the `--gateway-name` / `--gateway-namespace` the manager
receives, and they are how the DevEnvironment controller finds the Gateway its
ListenerSets attach to. Both must match the Gateway the platform created — a
mismatch is not an error the chart can report, only `RouteReady=False,
reason=GatewayNotFound` on every published service, and ListenerSets that never
attach.

Every value in the block below is a manager flag. Nothing here is written into a
Gateway API object, because the chart writes none:

- **The one flag that always renders** — `namespace`. A Gateway is identified by
  name *and* namespace, but the two do not behave alike when empty: an omitted
  `--gateway-namespace` falls back inside the manager to `envoy-gateway-system`,
  which is the convention but not necessarily where this platform put the
  Gateway, so the chart always renders it, under a `| default` guard — a release
  that rendered a bare flag is still pointed at `gateway.namespace`.
- **Flags an empty value omits** — `name`, `catalogHostname`,
  `dataplaneNamespace`. Omitting `catalogHostname` just leaves
  `status.endpoint.public` unset (display only, not a publish gate);
  omitting `name` is not a switch either (see the table) — leave `name` set.
  The catalog route is not a flag: it comes from each service's
  `spec.route.aigatewayRouter`, and publishing is on when that route exists.

| Key | Manager flag | Default | Notes |
|---|---|---|---|
| `gateway.name` | `--gateway-name` | `cubestack-gateway` | Names the platform's Gateway — the object the operator publishes through and attaches ListenerSets to. Leave it set. Empty = flag omitted, and the two controllers then disagree: publishing is off (`RouteReady=False`, `GatewayNotConfigured`), while the DevEnvironment controller falls back to the manager's own built-in name, `cubestack-gateway` — looked for in whatever namespace `gateway.namespace` gave it, since that flag renders either way. |
| `gateway.namespace` | `--gateway-namespace` | `envoy-gateway-system` | Namespace of that Gateway object — **not** where its dataplane pods run (`dataplaneNamespace`). Always rendered. Must match where the platform created the Gateway; `envoy-gateway-system` is where Envoy Gateway and the `eg` class live, so it is the conventional home unless the Gateway was put elsewhere. |
| `gateway.catalogHostname` | `--gateway-catalog-hostname` | `""` | Empty = flag omitted. Display only: surfaced in `status.endpoint.public` so the Agent Router can advertise the catalog's host. It does not gate publishing — publishing is on when the service's `spec.route.aigatewayRouter` names a route the platform installed. |
| `gateway.dataplaneNamespace` | `--gateway-dataplane-namespace` | `envoy-gateway-system` | Names the namespace the Gateway's dataplane pods run in. **Not** a publishing switch. Two things read it: environment pods admit ingress from that Gateway, and the controller looks up the dataplane Service there to learn which port each listener is reachable on. Empty = flag omitted: environments stay default-deny inbound, and endpoint addresses fall back to assuming the listener port is the reachable one — true of a LoadBalancer or ClusterIP dataplane, not of a NodePort one. |

`dataplaneNamespace` is the key here the **DevEnvironment** controller is
affected by most: the namespace is where its NetworkPolicy allowance points and
where it finds the dataplane Service. That dataplane namespace is not the
Gateway's own namespace — Envoy Gateway runs the proxy pods separately from the
one holding the `Gateway` object, though both are `envoy-gateway-system` in the
platform convention. Whether the port
published for a listener is the listener's own port or the nodePort it was
renumbered onto is decided by that class's `EnvoyProxy`, not by anything here.
`name` and `namespace` reach that controller too, as the Gateway its ListenerSets
attach to; `catalogHostname` configures the InferenceService publishing path
(display only, it surfaces the public address). Each service's
`spec.route.aigatewayRouter` chooses which pre-installed route the operator
edits a rule in.

The defaults are the platform convention — `cubestack-gateway` in
`envoy-gateway-system`, with the shared routes `cubestack-ai-gateway` and
`cubestack-ai-gateway-private` in that namespace — so an install against a
platform that followed the Prerequisites works out of the box: publishing is on
as long as the platform has installed the route a service selects. Set the
catalog hostname only to surface the public address
in `status.endpoint.public`:

```bash
helm install cubestack ./helm/cubestack-controller-manager-chart -n cubestack-system \
  --create-namespace --set gateway.catalogHostname=ai.example.com
```

Pass `--set` again on `helm upgrade` (or use a `--values` file) — the flags
are rendered by the chart, so an upgrade never resets them. When upgrading a
release that was created by an older chart, drop `--reuse-values` (or pass
the `gateway.*` keys explicitly): reused values are the release's stored
values and do not pick up these new chart defaults.

Renaming the Gateway here — `--set gateway.name=...`, or `gateway.namespace` —
does not move or create anything: the chart owns neither object, so the change
only points the operator at a different Gateway. If nothing is there under the
new name, every environment loses its published address until one is. Change the
value and the object together, or create the Gateway under the new name before
upgrading.

The kustomize deployment (`make deploy`) sets the same `--gateway-name` /
`--gateway-namespace` args in `operator/config/manager/manager.yaml`, as
literals rather than values: `cubestack-gateway` in `envoy-gateway-system`.
The catalog route is selected per service by `spec.route.aigatewayRouter`, so
publishing is on as long as the platform installed the route a service selects;
`--gateway-catalog-hostname` and `--gateway-dataplane-namespace`
are left to your overlay there, so a kustomize install keeps environment pods
default-deny inbound and surfaces no public address until a hostname is added.
Like the chart, it creates
no Gateway and no `ClientTrafficPolicy`: both are the platform's, and the
reference shape is `operator/test/e2e/assets/gateway.yaml`.

### L4 port pool (DevEnvironment exposure)

Each DevEnvironment that exposes `ssh` or a `spec.ports[]` entry of type `tcp`
or `udp` takes one port from a cluster-wide pool. The manager learns the range
through two flags, fed by the `l4PortRange.*` values — these always render:

| Key | Manager flag | Default |
|---|---|---|
| `l4PortRange.start` | `--l4-port-range-start` | `20000` |
| `l4PortRange.end` | `--l4-port-range-end` | `20999` |

A port is allocated to the lowest free number in the range and stays with the
environment across restarts. `tcp` and `udp` draw on the same numbering — one
number is held by one protocol, so a udp port never shares a number with a tcp
one. Each allocated port becomes a listener the
environment's own `ListenerSet` declares on the platform Gateway. **Nothing has
to pre-publish the range**: Envoy Gateway adds the port of every accepted
listener to the proxy Service it manages for the Gateway, and where that
Service is a `NodePort` — a property of the class's `EnvoyProxy`, see
Prerequisites — it also assigns the nodePort. The controller reads the
dataplane Service back (see `gateway.dataplaneNamespace`) and publishes the port
it is actually reachable on in `status.endpoints[].address`, keeping the pool
port in `listenerPort`. Widen the range as the number of environments grows —
the pool, not the Service, is what runs out.

Two things have to be in place for a listener to take effect, once per cluster:

- The Gateway must admit the ListenerSets. **The one under Prerequisites does**:
  `spec.allowedListeners` is set to `from: All`, because the API default
  (`from: None`) denies every ListenerSet, which comes back `Accepted=False` /
  `NotAllowed` — surfaced on the environment as `RouteReady=False` /
  `ListenerNotAccepted`, which names the reason rather than hanging. Who may
  publish is settled by RBAC, not by that selector — anyone able to create a
  ListenerSet in their own namespace can contribute a listener — so a Gateway
  with a namespace selector instead is an equally valid setup.
- The `ListenerSet` CRD (`gateway.networking.k8s.io/v1`) must be installed, and
  the Envoy Gateway version must reconcile ListenerSets (v1.9.1 or newer — see
  the prerequisites). The controller probes for each Gateway API kind and only
  watches the ones the cluster serves, so a cluster without it still runs and
  still publishes HTTP; its L4 environments report `RouteReady=False` /
  `GatewayAPINotInstalled`. An Envoy Gateway that is too old leaves the object
  accepted by the API server but unprogrammed, so no listener appears and the
  environment never reaches `RouteReady=True`.

```bash
helm install cubestack ./helm/cubestack-controller-manager-chart -n cubestack-system \
  --create-namespace --set l4PortRange.start=20000 --set l4PortRange.end=29999
```

The kustomize deployment (`make deploy`) carries the same two args in
`operator/config/manager/manager.yaml`.

### Host port pool (RoCE / host-network environments)

A RoCE DevEnvironment runs with `hostNetwork`, so its notebook server and sshd
bind ports on the node itself rather than on a pod address. Fixed ports would
make the node exclusive to one environment; the manager instead allocates both
per environment from a second cluster-wide pool, fed by the `hostPortRange.*`
values — these always render:

| Key | Manager flag | Default |
|---|---|---|
| `hostPortRange.start` | `--host-port-range-start` | `21000` |
| `hostPortRange.end` | `--host-port-range-end` | `29999` |

The notebook port is allocated for every host-network environment; the sshd
port only when `spec.ssh` is enabled and the type is not `ssh`, whose single
service keeps one port. An allocated port stays with the environment across
restarts and is published in `status.hostPorts`. `status.hostPorts` is absent
for an environment on the pod network, which keeps the type's fixed ports. Keep
the range clear of the L4 pool above and of the ports the node's own services
use: a port number has to be unique across the whole pool, so the allocation is
cluster-wide and the width of the range bounds how many host-network
environments can run.

```bash
helm install cubestack ./helm/cubestack-controller-manager-chart -n cubestack-system \
  --create-namespace --set hostPortRange.start=21000 --set hostPortRange.end=29999
```

The kustomize deployment (`make deploy`) carries the same two args in
`operator/config/manager/manager.yaml`.

### RDMA (DevEnvironment accelerator fabric)

A DevEnvironment asks for RDMA with `spec.network`. The manager learns which
extended resources to request from two flags, fed by the `rdma.*` values —
these always render:

| Key | Manager flag | Default |
|---|---|---|
| `rdma.ibResource` | `--rdma-ib-resource` | `rdma/ib_shared_devices` |
| `rdma.roceResource` | `--rdma-roce-resource` | `rdma/roce_shared_devices` |

The `rdma/` prefix is the device plugin's own default — its `resourcePrefix`,
which is literally `rdma` when unset — so a ConfigMap that leaves it alone needs
no change. The rest of each name is this platform's: no convention exists for
naming an RDMA resource after its fabric, and the plugin's own several-pools
example distinguishes them by instance instead (`hca_shared_devices_a` and
`_b`). The pair here is deliberately symmetric, because the fabric is what the
user selects (via `spec.network.rdmaType`), and two fabrics are two pools.

The names still have to match what the cluster advertises: the plugin learns
them from its own ConfigMap, which is a prerequisite and not part of this chart.
A shared-device plugin instance carries one `resourceName` and one `ifNames`
selector, so a cluster serving both fabrics runs two instances, and the plugin
has to be configured with an `rdmaHcaMax` large enough to hand the same HCA to
every RDMA environment at once: each environment requests one device.

`spec.network.rdmaType` names the fabric. What the platform does to attach an
environment to it differs by fabric, and is worth planning for before offering
RDMA to tenants:

- An `infiniband` environment is confined by the `NetworkPolicy` the manager
  gives every environment.
- A `roce` environment is not. The manager writes the policy for it too, but it
  cannot apply to the way a RoCE environment is attached, so traffic reaches and
  leaves it as the node's own: a user who can create a RoCE environment can
  reach whatever the node can. Its ports are counted against the node rather
  than the environment, so two RoCE environments claiming the same one are not
  placed together.

Either kind runs with an `IPC_LOCK` capability the manager adds for it, which
is what pins the memory RDMA registration needs. That is outside both the
Baseline and the Restricted Pod Security Standard, so the namespace must
enforce `privileged` for these pods to be admitted.

That split belongs to this build rather than to the API: a later release could
attach RoCE environments another way — Multus with SR-IOV virtual functions,
say — without `spec.network` or this chart's values changing. Read `rdmaType`
as the fabric a user asks for, and this section as what the current
implementation does about it.

```bash
helm install cubestack ./helm/cubestack-controller-manager-chart -n cubestack-system \
  --create-namespace --set rdma.ibResource=example.com/ib
```

The kustomize deployment (`make deploy`) carries the same two args in
`operator/config/manager/manager.yaml`.

### IPAM (IPPool / IPClaim)

The chart installs the `ipam.cubestack.io/v1alpha1` CRDs alongside the
`ai.cubestack.io` group:

- `ippools.ipam.cubestack.io` — cluster-scoped address pools. It has no short
  name; `ippools` alone is ambiguous with Whereabouts'
  `ippools.whereabouts.cni.cncf.io`.
- `ipclaims.ipam.cubestack.io` — namespaced address requests, optionally
  minting a per-claim NetworkAttachmentDefinition (short name `ipc`).

No extra component or flag is needed: the chart's manager Deployment runs the
`IPPool` and `IPClaim` reconcilers, and its audit sweep is leader-elected, so
even with `replicaCount` above 1 only the current leader runs the audit. Check
that both CRDs exist after install:

```bash
kubectl get crd ippools.ipam.cubestack.io ipclaims.ipam.cubestack.io
```

Sample objects are in `operator/config/samples/ipam_v1alpha1_ippool.yaml` and
`operator/config/samples/ipam_v1alpha1_ipclaim.yaml`.

### VM environments (VMEnvironment)

A VMEnvironment's root disk is a CDI clone of its VMImage's golden disk, and the
manager needs to know where that clone may be bound and how the guest is driven.
Nine flags carry that, fed by `vm.*` values — these always render:

| Key | Manager flag | Default |
|---|---|---|
| `vm.diskStorageClass` | `--vm-disk-storage-class` | `ceph-rbd-ephemeral` |
| `vm.stopGrace` | `--vm-stop-grace` | `120s` |
| `vm.bootTimeout` | `--vm-boot-timeout` | `10m` |
| `vm.rebuildTimeout` | `--vm-rebuild-timeout` | `15m` |
| `vm.dnsServers` | `--vm-dns-servers` | `10.233.0.3` |
| `vm.ntpServers` | `--vm-ntp-servers` | `ntp.aliyun.com` |
| `vm.clusterCIDRs` | `--vm-cluster-cidrs` | `10.233.0.0/18,10.233.64.0/18` |
| `vm.roceResource` | `--vm-roce-resource` | `mellanox.com/roce_vf` |
| `vm.roceNetwork` | `--vm-roce-nad` | `cubestack-system/vm-roce-network` |

An optional tenth value, `vm.gpuModelLabel`, renders `--vm-gpu-model-label`
only when non-empty. It overrides the node label key each GPU vendor's model is
matched against; empty (the default) uses the vendor's own label —
`nvidia.com/gpu.product`, `metax-tech.com/gpu.product`, `board-type` (T-Head),
or `amd.com/gpu.product-name` (AMD).

`diskStorageClass` defaults to `ceph-rbd-ephemeral`, the installer's ephemeral
RBD class; golden-image imports use its immediate sibling
`ceph-rbd-ephemeral-immediate`. It must name the storage class the platform's
KubeVirt and CDI install was configured with: the clone is bound `ReadWriteMany`
and `Block`, so a guest's disk can be attached on another node during a live
migration. Pointing it at a class without those properties does not fail the
install — it fails the first environment, where the clone cannot bind and the
failure is reported in `status.systemDisk`.

A live migration is offered only when the system disk is ReadWriteMany Block, no
passthrough device or virtiofs disk is attached, and the nodes the guest can
land on share a host-model CPU signature. P2 does not pin `cpu.model`, and
KubeVirt's host-model migration selects a target node by the source node's
`host-model-cpu.node.kubevirt.io/*`, required-feature and CPU-vendor labels, so
a cross-generation pool is reported as `LiveMigratable=False` with reason
`CpuModelUnpinned` instead of accepting a migration KubeVirt would fail (V-5).
When every check passes the guest renders `evictionStrategy: LiveMigrate`,
otherwise `None`; a request that fails a request-time check (`NoCompatibleNode`,
`SubnetMismatch`, or a non-running guest) is refused in `status.migration`
without creating a `VirtualMachineInstanceMigration`.

`stopGrace` is how long a guest that was asked to stop is given to shut down
before the manager destroys it (and records `status.lastStop.forced`). A guest
that ignores ACPI is force-stopped when the window closes; set it to the
longest a guest you run should plausibly take. `rebuildTimeout` is how long a
guest waiting to reschedule after its node failed stays `Pending` with the
unavailable cause (disk, address or device) before the environment escalates to
`Failed/RebuildTimeout` and raises a Warning event. `bootTimeout` is how long an
environment may wait for the guest agent before it reports `GuestBootTimeout`
instead of staying `Starting` forever.

`dnsServers`, `ntpServers` and `clusterCIDRs` are lists; each renders as one
comma-separated argument. The first two reach the guest through cloud-init; the
DNS default is the cluster's own service address, which a masquerade guest
reaches.

`clusterCIDRs` are the cluster's own ranges — service and pod — written into the
guest's netplan as routes on the pod interface, and they matter only to an
environment with an `underlay`. There the pool's gateway is the guest's default
route and the fabric behind it forwards node addresses rather than the cluster's,
so a reply the guest sent a cluster client through the underlay would reach
nothing; the guest's own resolver sits in one of those ranges too, so without
these routes it has an address it cannot resolve names on. Set them to your
cluster's CIDRs; the default is the reference install's.

`vm.roceResource` and `vm.roceNetwork` configure RoCE VF passthrough for
environments that ask for it with `spec.network.rdmaEnabled: true` and
`rdmaType: roce`. InfiniBand is refused with `RdmaTypeNotSupported` (delivered
in P3). Before such an environment can start, an administrator must provision:

- An SR-IOV node policy advertising the VF resource. `resourceName: roce_vf`
  advertises `mellanox.com/roce_vf`; if the policy uses another name, set
  `vm.roceResource` to match it.
- A shared SR-IOV NetworkAttachmentDefinition at `vm.roceNetwork`
  (`cubestack-system/vm-roce-network` by default), annotated
  `k8s.v1.cni.cncf.io/resourceName` with the same resource name. It carries no
  `ipam` block; the guest address comes from IPAM through the platform.
- An IPPool labelled `ai.cubestack.io/roce-pool: "true"` whose
  `spec.namespaces` lists the project namespace — exactly one such pool per
  namespace. Its range supplies the guest's RoCE address, which cloud-init hands
  to the in-guest `roce-up` script. A pool without `nadTemplate.subnet` gives
  guests a `/24` prefix, so its range must lie inside one `/24`; a wider range
  needs a `nadTemplate.subnet` (or a pool split per `/24`).

A missing RoCE pool, shared NAD, advertised resource, free VF, or a NAD whose
`k8s.v1.cni.cncf.io/resourceName` annotation is missing or names a different
resource leaves the environment `Pending` with `PlatformReady=False`, reason
`RdmaUnavailable`, and a message naming what to fix; it is not a spec error.
When the environment also requests a GPU, one node must have both the free GPU
cards and a free RoCE VF; otherwise it stays `Pending` with `RdmaUnavailable`
and a message saying the two devices must be placed on the same node.
Common guest problems: `ibv_devinfo` reports no device when the image lacks
`mlx5_ib` — the `roce-up` script installs `linux-modules-extra` for the running
kernel and runs `modprobe mlx5_ib`, which needs the guest to reach a package
mirror; and a resource name that the nodes do not advertise leaves the request
unmatched (`No node advertises the extended resource ...`) until
`vm.roceResource`, the NAD's `resourceName` annotation and the node policy agree.

#### GPU passthrough

An environment requesting `spec.resources.gpu.vendor` gets whole cards passed
through to its guest. Four vendors are supported: `nvidia`, `metax`, `thead`
and `amd`. Omitting `vendor` defaults to `nvidia` (the API default), which is an
active NVIDIA passthrough request — not a fallback, and the controller never
rewrites the requested vendor. Whole cards are exclusive: the request cannot be
shared, and a card is released when the environment stops. The controller
renders one `hostDevices` entry per card (`gpu0`, `gpu1`, ..., with the vendor's
device resource as `deviceName`); KubeVirt has no count field.

| Vendor | `deviceName` (resource) | Model label | PCI vendor | KubeVirt provider |
|---|---|---|---|---|
| `nvidia` | `nvidia.com/gpu` | `nvidia.com/gpu.product` | `10de` | external (`externalResourceProvider: true`) |
| `metax` | `metax-tech.com/vfio-gpu` | `metax-tech.com/gpu.product` | `9999` | external (`externalResourceProvider: true`) |
| `thead` | `alibabacloud.com/ppu` | `board-type` | `1ded` | built-in KubeVirt host-device plugin (`externalResourceProvider` unset or false) |
| `amd` | `amd.com/gpu` | `amd.com/gpu.product-name` | `1002` | built-in KubeVirt host-device plugin (`externalResourceProvider` unset or false) |

The resource and label mappings for NVIDIA, T-Head and AMD follow the
DevEnvironment pod mappings and are **assumed** until each is verified against
that vendor's hardware. MetaX's `metax-tech.com/vfio-gpu` resource,
`metax-tech.com/gpu.product` label, `9999:4001` PCI selector and
`externalResourceProvider: true` provider mode are verified on the reference
cluster.

The supported guest matrix is Ubuntu 22.04 or 24.04 LTS Server, amd64, for all
four vendors. A request for an unsupported vendor, a MetaX model other than
MXC500, or a guest OS outside that matrix is rejected before creation with
`Accepted=False`, reason `GuestDriverUnsupported`, and a message naming the
unsupported vendor, model or guest; the requested vendor is never rewritten.
vGPU/MIG and NUMA placement are out of scope.

`spec.resources.gpu.model` is optional. For MetaX it must be `MXC500`
(case-insensitive) and an omitted model defaults to `MXC500`. For NVIDIA,
T-Head and AMD the model string is accepted as written and matched against the
vendor's model label (an omitted model pins no model label). The model is
matched against the vendor label in the table above, or against
`vm.gpuModelLabel` when that override is set. If `spec.nodeSelector` also sets
that key to a different value, the model wins and the `Accepted` condition
message says so; every other selector is kept as written.

Before a GPU environment can start, an administrator must provision:

- Host GPU binding and resource advertisement: cards are bound to `vfio-pci`,
  and each GPU node advertises the vendor's extended resource listed above
  (`nvidia.com/gpu`, `metax-tech.com/vfio-gpu`, `alibabacloud.com/ppu`, or
  `amd.com/gpu`). On MetaX the MetaX GPU operator binds the cards and its device
  plugin advertises `metax-tech.com/vfio-gpu`.
- KubeVirt `spec.configuration.permittedHostDevices.pciHostDevices` must carry
  an entry with `resourceName` equal to that `deviceName`, the provider mode
  from the table (`externalResourceProvider: true` for NVIDIA and MetaX; unset
  or false for T-Head and AMD so KubeVirt's built-in host-device plugin serves
  them), and a `pciVendorSelector` in `vendor-id:device-id` form (two
  four-digit hexadecimal fields, each optionally `0x`-prefixed). The vendor id
  is `10de` for NVIDIA, `9999` for MetaX, `1ded` for T-Head, and `1002` for
  AMD. MetaX additionally requires the MXC500 device id: `9999:4001`.

Unmet GPU prerequisites leave the environment `Pending` with
`PlatformReady=False` and a diagnostic reason, never `Failed`:
`InsufficientGpu` when the matching node's allocatable cards minus those
already requested leave fewer than `count` free; `GpuNotReadyOnNode` when no
ready, schedulable node matches the node selector and model label or no
matching node advertises the GPU resource; and `GpuUnavailable` when the KubeVirt
permitted list lacks an entry for that resource and provider mode or its PCI
selector does not match the requested card (for MetaX MXC500, or a request that
omits `model`, the selector must be `9999:4001`; a stale `9999:4000` entry is
refused rather than silently keeping the card away from the guest). Free
capacity is computed per node against the scheduler's view of allocated cards,
so the scheduler stays authoritative. A passthrough GPU guest is not
live-migratable: the controller renders `evictionStrategy: None` and sets
`LiveMigratable=False` with reason `PassthroughDevices`.

The guest driver is **not baked into any golden image**. The compatibility
matrix is **Guest OS × vendor × version**: this release accepts Ubuntu 22.04 or
24.04 LTS Server (amd64) with whole-card passthrough of any of the four vendors,
and each vendor's driver packages ship offline with the installer / internal
repository alongside the host payload. Install the package in each GPU guest.
For MetaX, for example:

```bash
sudo ./metax-driver-<version>-deb-x86_64.run -- -f   # DKMS builds the metax module
sudo modprobe metax
mx-smi
```

DKMS compiles the module for the running guest kernel, so a guest kernel
upgrade requires reinstalling the driver once. Acceptance is proven in the
guest by `lspci -nn | grep -i <vendor-id>` (PCI passthrough succeeded) **and**
the vendor's SMI tool showing the attached cards (driver ready); `lspci` alone
is not enough. Record of V-3/Q-VM6: `hostDevices` rendering, per-vendor
model-label mapping and provider-mode checks are covered by controller unit
tests; the label key default is configurable through `vm.gpuModelLabel`, and
live `lspci` + vendor SMI verification against NVIDIA, MetaX, T-Head and AMD
GPU clusters remains an operational acceptance step. Hardware verification is
still owed for the assumed NVIDIA, T-Head and AMD resource and label mappings;
until then those three vendors are enabled on the assumption that the cluster's
GPU operators follow the DevEnvironment mappings above.

The KubeVirt install itself is a prerequisite, not part of this chart: the
manager requires KubeVirt v1.10 or newer, CDI, and the port allocation the
shared Gateway provides (the `gateway.*` and `l4PortRange.*` values above).

```bash
helm install cubestack ./helm/cubestack-controller-manager-chart -n cubestack-system \
  --create-namespace --set vm.diskStorageClass=my-rbd-class
```

The kustomize deployment (`make deploy`) carries the same `vm.*` args in
`operator/config/manager/manager.yaml`, without the optional
`--vm-gpu-model-label` override (each vendor's own model label is used).

## Uninstall

```bash
helm uninstall cubestack -n cubestack-system
```

Helm uninstall removes the release's objects (Deployment, RBAC, VAPs, ...) but
**not the CRDs** — CRDs are cluster-scoped
and intentionally left in place so custom resources survive a reinstall. Delete
the chart's `ai.cubestack.io` and `ipam.cubestack.io` CRDs explicitly if you want
them gone (all custom resources must be removed first):

```bash
kubectl delete crd modelversions.ai.cubestack.io inferenceruntimeprofiles.ai.cubestack.io \
  inferenceservices.ai.cubestack.io devenvironments.ai.cubestack.io \
  ippools.ipam.cubestack.io ipclaims.ipam.cubestack.io
```

Uninstalling does **not** take the platform Gateway down: the chart never owned
it, so its lifecycle is unaffected. What stops is the operator — published
catalog entries and per-environment ListenerSets are no longer reconciled, and
the gateway objects the manager created for them stay until the custom resources
that own them are deleted.

The `leaderworkerset.x-k8s.io` / `disaggregatedset.x-k8s.io` CRDs belong to the
LeaderWorkerSet controller prerequisite (see above) rather than the chart;
delete them only when removing that prerequisite too:

```bash
kubectl delete crd leaderworkersets.leaderworkerset.x-k8s.io \
  disaggregatedsets.disaggregatedset.x-k8s.io \
  disaggregatedsetrolescalers.disaggregatedset.x-k8s.io
```

## Publishing to Harbor (maintainers)

CI (`.github/workflows/ci-operator-chart.yml`) pushes the chart to
`oci://harbor.isuanova.com/suanova` automatically on `main` when chart-relevant
paths change. To publish manually, from `operator/`:

```bash
make helm-package   # regenerates chart resources from config/, then packages
helm registry login harbor.isuanova.com -u <CI_BOT_NAME> -p <CI_BOT_PASSWORD>
helm push helm/cubestack-controller-manager-chart/cubestack-controller-manager-chart-0.1.0.tgz oci://harbor.isuanova.com/suanova
```

The OCI version tag comes from the Chart.yaml `version` — CI derives the
pushed tgz name from it, so a bump needs no workflow edit. Bump chart versions
in one commit: update the Chart.yaml `version` **and** the version literals in
this README (the OCI install `--version` above and the manual push path in
this section). Re-pushing the same version overwrites the existing tag.

## Generated content — do not hand-edit

`templates/` and `vap.yaml` are generated from the kustomize sources in
`operator/config/` by `operator/hack/update-helm-resources.sh`:

- VAPs: `operator/config/vap/*.yaml` (concatenated with `---` separators)
- RBAC / Deployment / Service / Role: `kustomize build operator/config/default`
  with namespace and image rewritten to Helm values

No Gateway API objects are generated: the platform supplies those
(Prerequisites), and the chart only renders the manager flags that point at them.

The `crds/` directory is NOT stored in the repo — it is populated at package
or install time by copying `operator/config/crd/bases` into the chart
(`make -C operator helm-crds-sync`, a prereq of `helm-package` and
`helm-e2e-install`), so it always matches `config/` by construction. The chart
installs only the `ai.cubestack.io` and `ipam.cubestack.io` CRDs; the
`leaderworkerset.x-k8s.io` / `disaggregatedset.x-k8s.io` CRDs come with the
LeaderWorkerSet controller prerequisite — see above.

To change chart content, edit the sources under `operator/config/` and run
`make -C operator helm-resources-update`, then commit the regenerated chart.
CI (`make -C operator helm-resources-check`) fails when the committed chart is
out of sync with the sources.
