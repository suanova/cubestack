# PD 多副本与 PD Router 集成设计

关联：
- 主设计：[`gpu-decoupling.md`](gpu-decoupling.md)（GPU 与运行时解耦，D1–D12）
- sglang 侧：[sgl-router](https://github.com/sgl-project/sglang/tree/main/sgl-router)

本文设计 PD 多副本（1P1D → NP MD）及其 router 集成，覆盖 sglang 与 vLLM 两种引擎：CR 层的原语（副本数、Service/EndpointSlice、SA、滚动策略）是引擎无关的，router 的实现与配置按引擎区分。

## 1. 目标与非目标

目标：

1. 同一份 PD profile 通过 overrides 把 prefill/decode 副本数从 1P1D 扩到 NP MD（如 2P3D）。
2. router 自动发现 prefill/decode 的所有副本（不再只认一个 ClusterIP URL）。
3. 支持 sgl-router 的长度分桶（bucket）与 router 滚动预热（peer bootstrap）。
4. 补通用 CRD 能力：`PodTemplate.serviceAccountName`、`PodTemplate.kubernetesAPI`、per-role rollout strategy、`RoleService.labels`，以及版本线变更所需的 ISVC status 字段（§5.6）。

非目标：

- 不改 GPU/运行时解耦的既有决策（D1–D12）。
- 不做跨厂商 PD 的 KV 互通。
- 不做自动伸缩；副本数可由 ISVC overrides 手动给，自动伸缩设计见 [`scaling.md`](scaling.md)。
- 不为 router 之外的 role 设计通用 RBAC 授权（范围见 §5.3）。

## 2. 现状与缺口

已具备（主设计确认）：

- 角色 Service 只选 leader（`operator/internal/controller/resources.go` 的 `roleSelectorLabels`），worker 不进流量；角色声明 `service.headless: true` 时另有 headless Service `<isvc>-<role>-hl`。
- LWS/Deployment 的 replicas 可由 overrides 模板化。
- 现状限制：现有 PD bundle 都写死 `replicas: 1`；Deployment 与 LWS 的滚动策略写死 `maxSurge: 0 / maxUnavailable: 1`（`resources.go:286`、`resources.go:259`）。

缺口：

1. router 脚本只接受一个 prefill URL + 一个 decode URL（ClusterIP）。对 **sglang**，多副本时 prefill 请求与 KV bootstrap 连接可能落到不同 Pod，KV 交接失败（正确性缺口）；对 **vLLM** 的 proxy，prefill 响应自带该 Pod 的地址，正确性不受影响，但负载可能不均（见 §3.2）。
2. `PodTemplate` 没有 `serviceAccountName`（`operator/api/v1alpha1/inferenceruntimeprofile_types.go:219` 起的 `PodTemplate`）；sgl-router 的 EndpointSlice 发现要求 SA 具有 `endpointslices` 读权限。
3. 滚动策略不可配；peer bootstrap 要求 router 先起新副本（`maxUnavailable: 0`），当前固定值做不到。
4. PD 判定只认名字恰好为 `prefill` / `decode` 的角色（`profileHasPDRoles`，`runtime_resolve.go:488`），覆盖不了多池 profile；识别规则见 §5.7。
5. RBAC 归属：operator 按 ISVC 管理（P7，见 §5.3）。

## 3. Router 形态与能力映射

两种引擎的 router 形态不同：sglang 用 sgl-router（独立二进制），vLLM 目前用 bundle 自带的小型 proxy。CR 只负责把 router 作为 role 跑起来，不内建任何一种 router 的语义。

### 3.1 sglang：sgl-router

sgl-router 的部署模型与我们的 role 结构对得上：router 是一个 Deployment role，prefill/decode 的角色 Service 就是它的 worker 池。

| sgl-router 能力 | CR 现状 | 结论 |
| --- | --- | --- |
| 静态 worker（`--worker-urls`，或旧的 `--prefill/--decode`） | command/args/env + 角色 Service | 今天可用；现有 bundle 的 1P1D router 已验证 |
| K8s EndpointSlice 发现（`--service-discovery` + `--prefill-selector` / `--decode-selector`） | 角色 Service 带 `ai.cubestack.io/inference-service` / `ai.cubestack.io/role` 标签，EndpointSlice 继承 Service 标签 | 缺 ServiceAccount（§5.1、§5.3） |
| 长度分桶（`--bucket-config`，组内 `worker_services: namespace/name`） | bucket JSON 作为 asset CM 挂载；`worker_services` 可用 `{{ service.namespace }}/{{ service.name }}-<role>` 渲染 | 不需要 CRD 改动（§6.2） |
| Peer bootstrap（`--kv-peer-selector`，需要 `POD_NAME/POD_NAMESPACE/POD_IP`） | Env 支持 `fieldRef`；router Service 的 EndpointSlice 存在 | env/Service 够用；滚动策略需可配（§5.2） |
| 健康 / 指标 | httpGet probe、ServiceMonitor、命名端口 | 支持 |
| 多端口 / gRPC | 多容器端口 + 多 Service 端口 | 支持 |
| 路由策略、admission、affinity、KV signals | 全部是 flag / env / 文件 | 支持（由 profile env 与 asset 提供） |

注意 CLI 版本差异：当前 bundle 的 router 是镜像里内置的旧 `sglang_router`（`--pd-disaggregation --prefill <url> <bootstrap> --decode <url>`）；上游 `sgl-router` main 已改为 `--service-discovery` + selector，不再接受 `--pd-disaggregation`。CR 只传命令与参数，不关心具体 flag；但目录的"构建"必须绑定镜像与 entrypoint（主设计 D7），两者版本要对上。

### 3.2 vLLM：bundle 自带的 PD proxy

当前 `metax-vllm-dsv4-flash-pd`（llm-bundles 仓库，按模型族与引擎目录组织）的 router 是一个约 200 行的 Python proxy（`proxy.py`），按 vLLM 的 PD 握手工作：

1. 把请求发给 prefill（`max_tokens=1` + `kv_transfer_params.do_remote_decode=true`）；
2. prefill 的响应带回 `kv_transfer_params`（`remote_host`、`remote_port`、`remote_block_ids` 等，指向**处理该请求的那个 prefill Pod**）；
3. proxy 把原始请求连同这些参数转给 decode，decode 按 `remote_host:port` 直接拉 KV。

关键差异：**vLLM 的握手把 prefill Pod 的地址放在响应里，多副本时 router 不需要预先知道每个 Pod**。任意一个 prefill 响应、任意一个 decode 拉取，KV 都能对上。所以 vLLM 的 2P3D 在**正确性**上比 sglang 更容易：现有 proxy + ClusterIP Service 就能工作，剩余问题是**负载是否均匀**（aiohttp 连接池会让请求偏向少数副本）和**健康剔除**。

vLLM 侧的两种演进：

- **A. 扩展现有 proxy**：可选地 watch EndpointSlices（需要 §5.1/§5.3 的 SA 与 RBAC）做健康剔除与 round-robin / least-load；bucket 不是 vLLM 的概念，不需要引入。
- **B. 采用 vLLM 生态的 gateway/router**（如 llm-d / Gateway API Inference Extension）：把发现与调度交给外部组件，但它会引入自己的 CRD 与部署模型，需要单独评估，不在本文范围。

结论：vLLM 多副本**不依赖** sgl-router 的发现 / bucket / peer bootstrap；CR 层只需要 P1（副本数 overrides）与可选的 P6（滚动策略）。P5/P7 只有在扩展现有 proxy 做 EndpointSlice 发现时才需要。

### 3.3 版本约束（两种引擎通用）

PD 的 KV 交接按引擎版本兼容：同一服务的 prefill/decode 必须是**同一条 `engine.version` 线**（主设计 §4.4 的 `PDVersionMismatch`），只有 vendor/镜像可以按 role 不同。跨厂商还要满足目录的 `kvInteropGroup`（否则 `GPUInteropUnsupported`）。sglang 的 `--pd-version-group-label` 只解决同版本内的配对，不能跨版本；vLLM 的 NixlConnector 同理。

## 4. 设计决策

| # | 决策 |
| --- | --- |
| P1 | 副本数走 overrides：PD profile 把 `workload.replicas` 模板化为 `{{ overrides.prefillReplicas }}` / `{{ overrides.decodeReplicas }}`，并声明 min/max。bundle 侧改动，不涉及 CRD。对 sglang 与 vLLM 都适用。 |
| P2 | router 发现方式按实现选：sgl-router 用 EndpointSlice 发现（`--service-discovery` + selector）；vLLM 现有 proxy 依赖 prefill 响应里的 Pod 地址，多副本正确性不需要发现。 |
| P3 | bucket 仅用于 sgl-router：profile 声明 `router-buckets` 槽位挂载 `buckets.json`，组内 `worker_services` 用 `{{ service.namespace }}/{{ service.name }}-<role>` 渲染；分池时用 `roles[].service.labels` 打 stage 标签（§5.4），selector 按 stage 覆盖全部池。vLLM 不引入该概念。 |
| P4 | sgl-router 的 peer bootstrap：router pod 用 `fieldRef` 注入 `POD_NAME/POD_NAMESPACE/POD_IP`，加 `--kv-peer-selector kubernetes.io/service-name={{ service.name }}-router`，滚动策略设 `maxUnavailable: 0` + `maxSurge: 1`。vLLM proxy 无状态，不需要预热。 |
| P5 | `PodTemplate` 新增可选 `serviceAccountName`（任何做 EndpointSlice 发现的 router 需要；vLLM 现有 proxy 可留空）。 |
| P6 | `Workload` 新增可选 `rollout: {maxSurge, maxUnavailable}`，Deployment 与 LWS 都适用；默认保持 `0 / 1`。 |
| P7 | 发现所需的 SA + Role/RoleBinding 由 **operator 按 ISVC 管理**（opt-in：`podTemplate.kubernetesAPI.serviceDiscovery: true`），只授予 `endpointslices` 的 get/list/watch；自带 SA 用 `serviceAccountName`，两者互斥。 |
| P8 | vLLM 多副本先沿用现有 proxy + ClusterIP；是否换成外部 gateway/router 另行评估，不在本次范围。 |
| P9 | 版本线变更由 **operator 编排停流升级**：检测到 PD 服务的目标构建线变化时，按 `drain（router 缩到 0）→ 升级 prefill/decode → restore（router 恢复）` 执行；状态存 `status.rollout`，"上次成功应用的线"存顶层 `status.appliedEngineVersion`（§5.6），失败保持停流并报 `PDLineChangeFailed`。operator 在角色的 ClusterIP Service 上注入 `ai.cubestack.io/engine-version=<构建线>`，sgl-router 用 `--pd-version-group-label` 作为稳态防呆；单个 Service 滚动仍会混 Pod，因此不能只靠标签。 |

## 5. CRD 变更

### 5.1 PodTemplate.serviceAccountName

```go
// ServiceAccountName is the ServiceAccount the role's Pods run as. Empty
// uses the namespace's default ServiceAccount. Roles that call the
// Kubernetes API (e.g. an sgl-router doing EndpointSlice discovery) point
// this at a ServiceAccount that carries the required RBAC.
// +optional
// +kubebuilder:validation:MaxLength=253
// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*)?$`
ServiceAccountName string `json:"serviceAccountName,omitempty"`
```

- 写入 `corev1.PodSpec.ServiceAccountName`。
- resolve 时校验该 SA 在 ISVC namespace 存在；不存在 → `Resolved=False, reason=ServiceAccountNotFound`（名字和 namespace 写进 message），避免 Pod 起来后才失败。
- 只声明 SA，不隐含任何权限；RBAC 归属见 §5.3。
- 该字段用于**自带 SA** 的场景；平台代管的发现权限用 §5.3 的 `kubernetesAPI.serviceDiscovery`，两者互斥。vLLM 现有 proxy 两者都不需要。

### 5.2 Workload.rollout

```go
type Workload struct {
    // ... kind, replicas, group 不变

    // Rollout configures the update strategy of this role's workload.
    // Defaults keep today's maxSurge=0 / maxUnavailable=1 for both kinds.
    // +optional
    Rollout *Rollout `json:"rollout,omitempty"`
}

type Rollout struct {
    // MaxSurge is the maximum number of extra Pods (Deployment) or instance
    // groups (LeaderWorkerSet) scheduled above the desired count during an
    // update. Defaults to 0.
    // +optional
    MaxSurge *intstr.IntOrString `json:"maxSurge,omitempty"`

    // MaxUnavailable is the maximum number that can be unavailable during an
    // update. Defaults to 1.
    // +optional
    MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`
}
```

- Deployment 写入 `spec.strategy.rollingUpdate`；LWS 写入 `spec.rolloutStrategy.rollingUpdateConfiguration`（LWS v0.10 的字段名，见 `sigs.k8s.io/lws api/leaderworkerset/v1/leaderworkerset_types.go`）。
- 值支持 `{{ overrides.* }}` 模板（与 `workload.replicas`、`group.size` 相同：仅 overrides 命名空间），在 workload 结构渲染阶段解析。
- 默认不变：未声明时仍为 `maxSurge: 0 / maxUnavailable: 1`。
- 校验：VAP/CRD 校验静态部分（负数、非百分比字符串拒绝）；模板解析后的值在渲染时校验（不能同时为 0，Kubernetes 允许 `maxSurge: 0 / maxUnavailable: 1` 但不允许两者皆 0），失败报 `InvalidRollout`。
- peer bootstrap 的 router 设 `maxUnavailable: 0`、`maxSurge: 1`（Kubernetes 不允许两者同时为 0）。

### 5.3 SA + Role/RoleBinding：operator 管理（P7）

任何做 EndpointSlice 发现的 router（当前是 sgl-router；未来若扩展 vLLM proxy 也适用）都要求 router pod 的 SA 在目标 namespace 拥有 `get/list/watch endpointslices`。**决定：由 operator 按 ISVC 创建和管理**，理由：

- namespace 是动态的（web 允许用户输入新 namespace），installer 预置会漏；
- 已有先例：DevEnvironment 的 activity-agent 就是 operator 管理 SA/Role/RoleBinding（`devenvironment_controller.go:3214` 的 `reconcileActivityAgentRBAC`），机制可复用；
- 用户不需要懂 RBAC。

opt-in 采用显式字段：

```go
// KubernetesAPI requests platform-managed RBAC for this role's Pods.
// +optional
KubernetesAPI *KubernetesAPIAccess `json:"kubernetesAPI,omitempty"`

type KubernetesAPIAccess struct {
    // ServiceDiscovery grants get/list/watch on endpointslices in the
    // service namespace (worker discovery, e.g. sgl-router).
    // +optional
    ServiceDiscovery bool `json:"serviceDiscovery,omitempty"`
}
```

- `serviceDiscovery: true` 时，operator 创建并维护：
  - ServiceAccount `<isvc>-<role>`；
  - Role `<isvc>-<role>-endpointslices`：仅 `get/list/watch endpointslices`；
  - RoleBinding 把 Role 绑到该 SA；
  - PodSpec 的 `serviceAccountName` 设为该 SA（用户不需要再写 `serviceAccountName`）。
- `kubernetesAPI` 与显式 `serviceAccountName` **互斥**（VAP）：前者表示平台代管，后者表示自带 SA（RBAC 由用户或平台另行提供）。
- 生命周期：ISVC 删除时由 ownerRef 回收；**role 被移除或 `serviceDiscovery` 关闭时**，controller 主动删除该 role 的 managed SA/Role/RoleBinding（现有 `cleanupOrphanWorkloads` 只清 Deployment/LWS/Service，需要扩展）。只删除 operator 自己创建的 SA，绝不删除用户用 `serviceAccountName` 指定的 SA。清理按 controller ownerRef 识别归属（不依赖可变 labels），并按 kind+name 判定是否仍为 desired；若仍有运行中（含 terminating）Pod 使用该 managed SA，则暂缓删除并定时重试，等旧 Pod 退出后再回收。controller 监听自己拥有的 SA/Role/RoleBinding，被删除或改动后会重建/修正。
- 创建走与 workload 相同的 `applyResource` 约定：同名的既有 SA/Role/RoleBinding 若不由本 ISVC 拥有，controller 不碰它，报 `ServiceAccountNotFound` 之外的显式错误（`ManagedRBACConflict`，见 §5.5）而不是覆盖。
- operator 的 ClusterRole 已具备 serviceaccounts / roles / rolebindings 的全部动词（`operator/config/rbac/role.yaml`，DevEnvironment activity-agent 在用）；需要新增的是 **`discovery.k8s.io/endpointslices` 的 get/list/watch**——创建授予该权限的 Role 时，Kubernetes 要求创建者本身持有这些权限（否则需要 `escalate`）。
- 只授予 `endpointslices` 读权限，不做通用 RBAC 授权。

### 5.4 RoleService.labels（bucket 分池）

bucket 分池（如 short/long 各一套 prefill/decode）意味着同一阶段有多个 role（`prefill-short`、`prefill-long`…），它们的 `ai.cubestack.io/role` 标签各不相同，单一 selector 覆盖不到全部池。解决：给角色的 Service 增加可配置标签，分池用同一个 **stage** 标签。

```go
type RoleService struct {
    // ... Ports 不变

    // Labels are added to the role's Service, and therefore to its
    // EndpointSlices, so a router's discovery selector can include every
    // pool of one stage (e.g. ai.cubestack.io/stage=prefill).
    // +optional
    Labels map[string]string `json:"labels,omitempty"`
}
```

- Service 标签由平台 managed labels 与 `role.service.labels` 合并，只作用于角色的 ClusterIP Service（headless Service 不合并，其 EndpointSlice 包含全部 worker，不能进入发现范围）。
- 平台保留键（`ai.cubestack.io/inference-service`、`ai.cubestack.io/role`、`ai.cubestack.io/profile`、`ai.cubestack.io/managed-by`、`ai.cubestack.io/engine-version`、`ai.cubestack.io/headless`）不允许用户设置；校验按**固定键集合**拒绝（profile VAP），不是拒绝整个 `ai.cubestack.io/` 前缀——`ai.cubestack.io/stage` 这类标签正是留给用户的。`headless` 必须保留：operator 用它把 headless Service 从 ServiceMonitor 的 selector 中排除，用户覆盖会让监控静默丢失。
- **所有 PD profile（单池与多池）**都给 prefill/decode 阶段的 Service 设置 `service.labels: {ai.cubestack.io/stage: prefill}`（decode 同理）；否则按 stage 的 selector 匹配不到 worker。多池时每个池的 Service 都打同一个阶段标签。
- VAP：`ai.cubestack.io/stage` 的值只能是 `prefill` / `decode`，且带该标签的角色必须声明 `service`。PD 判定本身也用这个标签（§5.7）。
- operator 另外在角色的 ClusterIP Service 上注入平台保留标签 `ai.cubestack.io/engine-version=<该 role 解析出的构建线>`（P9），供 router 做同线配对。
- router selector 使用 `ai.cubestack.io/inference-service=<isvc>,ai.cubestack.io/stage=prefill` / `decode`，从而覆盖该阶段的所有池。
- `worker_services` 仍按具体 Service 名引用（`<isvc>-prefill-short` 等）。

### 5.5 Conditions / reasons

| reason | 触发 | 条件 |
| --- | --- | --- |
| `ServiceAccountNotFound` | `serviceAccountName` 非空，但该 SA 在 ISVC namespace 不存在 | `Resolved=False` |
| `ManagedRBACConflict` | `kubernetesAPI.serviceDiscovery: true`，但同名的 SA/Role/RoleBinding 已存在且不由本 ISVC 拥有 | `Provisioned=False` |
| `ManagedRBACFailed` | managed discovery RBAC 的创建/更新/清理失败（非同名冲突错误） | `Provisioned=False` |
| `InvalidRollout` | `rollout` 的模板解析后不满足 Kubernetes 约束（如两者为 0、负数、非法百分比） | `Rendered=False` |
| `PDLineChange` | 版本线变更编排进行中（设计约定的停流窗口），router 已 drain、尚未 restore | `Ready=False` |
| `PDLineChangeFailed` | 版本线变更编排停在内某阶段（apply 出错，或阶段内 role 持续报 Pod 问题），服务保持停流；controller 继续按 reconcile 重试，问题消失后自动推进 | `Ready=False` |

RBAC 权限缺失无法在 resolve 阶段低成本检测（需要 SubjectAccessReview）；表现为 router crashloop / 请求失败，由 `Ready=False` 与 Pod 事件暴露，文档中给出排查命令。

### 5.6 ISVC status：appliedEngineVersion 与 rollout

```go
// InferenceServiceStatus gains:
// AppliedEngineVersion is the engine build line (the profile's
// engine.version semantics, e.g. 0.5.14) the service's workloads were last
// applied with. It is seeded by the first successful apply of a PD profile
// and advances when a line-change sequence completes Restore. Outside a
// sequence a successful apply also writes the current line, which equals the
// applied line — a differing line would have entered the sequence first. It
// is top-level, not under status.runtime: the runtime echo is rebuilt from
// the current resolution each reconcile and is cleared when the profile
// temporarily fails to resolve — a transient outage must not erase the
// baseline and turn the next line switch into a "first apply". Non-PD
// services leave it empty: nothing gates on it. The value is the resolved
// build's version line (declared engine.version or the catalog default), not
// status.runtime.build, which is a build ID and stays empty when roles
// resolve different builds (heterogeneous vendors).
AppliedEngineVersion string `json:"appliedEngineVersion,omitempty"`

// Status.Rollout tracks an in-flight line-change sequence of a PD service.
type RolloutStatus struct {
    // Phase is the current step: Draining | Upgrading | Restoring.
    Phase RolloutPhase `json:"phase"`

    // TargetLine is the build line the sequence is converging to; it follows
    // the current resolution when the user switches profileRef mid-sequence.
    TargetLine string `json:"targetLine"`

    // StartedAt is when the sequence entered Draining.
    StartedAt metav1.Time `json:"startedAt"`
}
```

写入点：`appliedEngineVersion` 在 apply 成功（`WorkloadsApplied=True`）且当前不在 line-change 序列内时写入当前解析出的构建线——首次 apply 即播种，不等全部 Ready（否则"已在服务但未收敛"的 PD 服务切版本线会走普通滚动、混线）。**空值不等于没有工作负载**：存量 PD 服务（升级前创建、字段尚未写入）可能已有运行中的 prefill/decode；此时不能把当前目标线当成基线播种——先同时检查现存 GPU workload 与匹配本服务 GPU role Service 的 Pod：只有两者都不存在才算首次创建；存在 workload 或仍有 serving/terminating Pod（workload 对象可能先于其 Pod 被垃圾回收），就必须检查实际在服务的 Pod（含 terminating）镜像与（若仍存在的）workload Pod 模板镜像（role Service 上已有 `ai.cubestack.io/engine-version` 标签时优先取该标签）并按目录解析构建线：只有在服务的 Pod 与模板全部落在同一条线且该线等于目标线时才按普通 apply 并补写字段；若任意 serving Pod 与模板不同线（存量服务正处于滚动中）、workload 已不存在但仍有其他线的 Pod、或 live 线无法解析，不得接受匹配基线，必须按 §7.1 进入 line-change（Drain）后再升级。`status.rollout` 只由编排状态机写入与清空（§7.1），跨 reconcile 持久化。

### 5.7 PD 阶段的识别

现有 `profileHasPDRoles`（`operator/internal/controller/runtime_resolve.go:488`）只认名字恰好为 `prefill` / `decode` 的角色，覆盖不了多池（`prefill-short` 等）。识别规则改为：

1. 角色带 `ai.cubestack.io/stage: prefill|decode` 的 Service 标签（§5.4）→ 以标签为准；
2. 没有 stage 标签的角色 → 回退到名字精确匹配（`prefill` / `decode`），兼容存量单池 profile。

profile 同时含 prefill 与 decode 阶段即为 PD profile：`PDVersionMismatch` / `PDVersionUnverified` / `GPUInteropUnsupported` 校验与 P9 编排都用这个判定。VAP 已限定标签取值与 `service` 前提（§5.4），冲突（同名角色既叫 `prefill` 又打 `decode` 标签）以标签为准。

## 6. Router 配置形态

### 6.1 sgl-router（sglang）

router role 的命令/参数（由 profile env 与 asset 提供，operator 不解释）：

```bash
sgl-router \
  --model-id "{{ model.name }}" \
  --chat-routing reorg --policy cache_aware \
  --service-discovery \
  --service-discovery-namespace "{{ service.namespace }}" \
  --prefill-selector "ai.cubestack.io/inference-service={{ service.name }},ai.cubestack.io/stage=prefill" \
  --decode-selector "ai.cubestack.io/inference-service={{ service.name }},ai.cubestack.io/stage=decode" \
  --bucket-config /scripts/router-buckets/buckets.json \
  --kv-peer-selector "kubernetes.io/service-name={{ service.name }}-router" \
  --pd-version-group-label ai.cubestack.io/engine-version \
  --kv-bootstrap-seed-required \
  --shutdown-drain-secs 30 \
  --termination-grace-secs 300 \
  --pd-one-token-on-prefill-only
```

peer bootstrap 需要的 env（`fieldRef`，现有 PodTemplate 已支持）：

```yaml
env:
- {name: POD_NAME,      fieldRef: {fieldPath: metadata.name}}
- {name: POD_NAMESPACE, fieldRef: {fieldPath: metadata.namespace}}
- {name: POD_IP,        fieldRef: {fieldPath: status.podIP}}
```

bucket 文件作为 asset 槽位 `router-buckets` 挂载（`buckets.json` 可含 `{{ service.namespace }}` / `{{ service.name }}` 占位符）：

```json
{
  "ttft_slo": "slo_first",
  "buckets": [
    {
      "id": "short",
      "max_input_tokens": 4096,
      "prefill": {"worker_services": ["{{ service.namespace }}/{{ service.name }}-prefill"]},
      "decode":  {"worker_services": ["{{ service.namespace }}/{{ service.name }}-decode"]}
    }
  ]
}
```

注意：

- `worker_services` 按 Service 的 `namespace/name` 匹配 EndpointSlice（`kubernetes.io/service-name` 标签）；需要分池（如 short/long 各一套）时，profile 增加对应 role（`prefill-short`、`decode-short`…），并给同一阶段所有池的 Service 打同一个 `ai.cubestack.io/stage: prefill|decode` 标签（§5.4），selector 用 stage 才能覆盖全部池；**单池同样要打 stage 标签**，否则 selector 匹配不到。bucket 文件引用具体的 `<isvc>-<role>`。
- selector 依赖角色 Service 上的标签：Kubernetes 的 EndpointSlice 控制器把 Service 标签复制到 EndpointSlice（保留键 `kubernetes.io/service-name`、`endpointslice.kubernetes.io/managed-by`、`service.kubernetes.io/headless` 除外），所以 Service 上的 `ai.cubestack.io/stage` 会出现在对应 EndpointSlice 上，selector 行为成立。
- `--policy cache_aware`（配合 `--chat-routing reorg`）是使用 KV 前缀树的策略；`--kv-peer-selector` 复制的正是这棵树，`round_robin` 不会用到它。bucket 分组可以各自覆盖 policy。
- `--pd-version-group-label ai.cubestack.io/engine-version` 在稳态下按构建线配对（一个 Service 一条线时有效）。注意单个 Service 在滚动期间会同时包含旧/新 Pod，而标签是 Service 级的，不能单独保证不混线；版本线变更按 §7 停流/蓝绿。
- readiness 探针必须用 `/readyz`，并把 `failureThreshold × periodSeconds` 覆盖 peer bootstrap 超时（默认 `--kv-bootstrap-timeout-ms 600000`），否则新副本会在 bootstrap 完成前被标记 Ready、旧副本被摘除。
- `--kv-bootstrap-seed-required` 在有兄弟副本时把 `/readyz` 最多保持 503 `max(3 × --kv-bootstrap-timeout-ms, 60s)`，超时后仍会放行（冷启动）。它是**有界延迟**，不是无限期失败；不接受冷启动时要另外设计更强的就绪判定。
- 滚动排空：`--shutdown-drain-secs`（默认 30）加上在途流式请求必须装进 Pod 的 `terminationGracePeriodSeconds`；router role 显式设置 `terminationGracePeriodSeconds`，并把 `--termination-grace-secs` 设成同一个值。长流式请求按最坏时长配置，否则旧 Pod 终止会切断连接。
- router role 的建议配置：`replicas: 2`（可选）、`rollout: {maxSurge: 1, maxUnavailable: 0}`、`terminationGracePeriodSeconds: 300`、`kubernetesAPI: {serviceDiscovery: true}`（不要同时写 `serviceAccountName`）。

### 6.2 vLLM PD proxy（当前）

现有 proxy 只需要两个 Service 地址与端口（profile 的 `roles.<name>.serviceName` 模板）：

```yaml
env:
- {name: PREFILL_URL, value: 'http://{{ roles.prefill.serviceName }}:8000'}
- {name: DECODE_URL,  value: 'http://{{ roles.decode.serviceName }}:8000'}
```

- ClusterIP Service 即可；多副本正确性由 prefill 响应里的 `remote_host` 保证（§3.2）。
- 需要更均匀的负载或健康剔除时，再扩展 proxy 做 EndpointSlice 发现；届时才需要发现权限（§5.3：`kubernetesAPI.serviceDiscovery` 或自带 SA + RBAC）。
- 没有 bucket、peer bootstrap 这类概念；router role 无状态，滚动策略保持默认即可。

## 7. 扩缩容路径

1. profile 把 `prefillReplicas` / `decodeReplicas` 声明为 integer override（含 min/max），`workload.replicas` 模板化。
2. ISVC 只改 overrides：`{prefillReplicas: 2, decodeReplicas: 3}`；controller 走现有 Scaling 路径更新 LWS replicas。
3. 角色 Service 只选 leader，EndpointSlice 自动纳入新副本的 leader Pod；router 的 EndpointSlice watch 自动发现，无需重启。
4. GPU 容量与放置由 `gpuPerPod × replicas`、`nodeSelector`、anti-affinity 与目录的型号约束决定；容量不足表现为 Pending，不引入新 API。
5. vLLM：现有 proxy + ClusterIP 下扩缩容即可生效；aiohttp 连接池可能让流量偏向旧副本，观察各副本 metrics，必要时重启 router 或扩展 proxy 调度。
6. 版本线切换（两种引擎）：必须停流/蓝绿——由 operator 编排，见 §7.1。sglang 的 `--pd-version-group-label` 只在"一个 Service 一条线"时可靠；单个 Service 的滚动会混有旧/新 Pod，而标签是 Service 级的。后续可用按版本拆分的 Service 实现无停机升级，v1 不做。

### 7.1 版本线变更的编排（P9）

目标：PD 服务在构建线变化时**从不服务跨线配对**。由 operator 编排，顺序固定：

1. **检测**：resolve 出的构建 `version`（构建线）与当前运行线不同，且 profile 是 PD（§5.7）→ 进入 line-change 模式，而不是普通滚动。当前运行线以 `status.appliedEngineVersion` 为准；该字段为空时不能直接当作首次创建：先检查现存 GPU workload 与匹配本服务 GPU role Service 的 Pod——两者都不存在（首次创建）→ 不触发，apply 成功后播种当前线；存在 workload 或仍有 serving/terminating Pod（workload 可先于 Pod 被回收）→ 同时检查 workload 的 Pod 模板镜像与正在服务的 Pod 镜像（含 terminating，role Service 已有 `ai.cubestack.io/engine-version` 标签时优先取它）按目录解析当前构建线；只有模板（若 workload 存在）与全部 serving Pod 都解析为同一条线、且该线等于目标线时才按普通 apply 并补写字段；若任意 serving Pod 在另一条线（例如存量服务正在滚动，模板已是 B 线而 A 线 Pod 仍在服务）、workload 已不存在但仍有其他线的 Pod、或 live 线无法解析，则按本节进入 line-change（先 Drain 再升级）。PD profile 建议显式写 `engine.version`，让线变化总是显式且可预测。
2. **Drain**：**endpoint role（PD profile 的 router）**的期望副本临时置 0；等待 router Pod 全部退出（尊重 drain / grace）；副本数归零不等于 Pod 已退出，必须等包括 terminating 在内的 router Pod 对象全部消失（或进入 Succeeded/Failed 终态）后才进入 Upgrading。网关 route 仍指向服务，此窗口请求返回 503，即设计约定的停流窗口。
3. **Upgrade**：按新渲染结果更新 prefill/decode 的 workload；等待两侧全部副本 Ready 且旧 generation 退出。
4. **Restore**：router 副本恢复为渲染值；等待 Ready；清空 `status.rollout`，更新 `status.appliedEngineVersion`。

状态与失败：

- `status.rollout: {phase, targetLine, startedAt}` 跨 reconcile 持久化，controller 重启后从当前 phase 继续。
- **失败判定是就绪门 + 持续重试，没有超时**：阶段不因时间流逝失败。Draining 等 router 副本归零且所有 router Pod（含 terminating）退出；Upgrading 等 prefill/decode 全部 Ready 且旧 generation 退出；Restoring 等 router Ready。阶段内 apply 出错或 role 持续报 Pod 问题（Pending / ImagePull / CrashLoop，沿用现有 pod problems 汇总）时置 `Ready=False, reason=PDLineChangeFailed` 作为可见性，但不冻结状态机——问题消失后自动继续推进。GPU 排队长不会误报死锁。
- **router 在 drain 之后、prefill/decode 全部 Ready 之前绝不恢复**，这是"从不服务跨线配对"的不变量。用户回滚 profileRef 后，`targetLine` 跟随当前解析结果，同一序列把两侧带回旧线后再恢复 router；若目标线在 Restoring 阶段变化，必须先回到 Draining（router 重新缩 0），不能在 router 仍服务时直接更新 prefill/decode。**PD 判定变化不得中途清空进行中的序列**：若 Draining/Upgrading 期间 profile 不再被判定为 PD（例如移除了多池角色的 stage 标签且角色名不是字面 `prefill`/`decode`），`status.rollout` 必须保留，endpoint 继续按 gate 保持 0，直到 prefill/decode 采纳目标模板并就绪、序列完成 Restore 后才清空。
- 非 PD 服务、或同一条线内的镜像 / entrypoint 变化：仍走普通滚动，不进入该序列。
- vLLM 同样适用：proxy 也是 router role，drain / restore 相同；区别只是不依赖版本分组标签。

## 8. 失败模式

| 现象 | 根因 | 可见性 |
| --- | --- | --- |
| router crashloop，日志 `forbidden ... endpointslices`（做发现的 router） | SA/RBAC 未就绪 | `Ready=False`；Pod 事件与日志 |
| router Ready 但没有流量 | selector 不匹配（标签/命名空间错误） | `/health_generate` 失败；Pod 日志 |
| 扩容后新副本不被使用 | EndpointSlice 未就绪或 selector 未覆盖新 role | router 日志与 metrics |
| vLLM 请求集中在少数副本 | aiohttp 连接池 / ClusterIP 会话保持 | router 日志与各副本 metrics；必要时扩展 proxy |
| 滚动期间请求失败 | `maxUnavailable > 0` 且无 peer bootstrap | 配置检查（§5.2） |
| resolve 阶段失败 | SA 不存在 / rollout 非法 | `Resolved=False`，对应 reason |

## 9. 验收标准

1. 2P3D e2e：同一 profile，ISVC 只改 overrides，router 自动发现 2 个 prefill + 3 个 decode，KV 交接无错误。
2. bucket 分层：short/long 两档按 `worker_services` 路由到对应池。
3. router 滚动：`maxUnavailable: 0` + `--kv-bootstrap-seed-required` + `/readyz` 探针下，新副本在 bootstrap 成功或达到 seed 等待上限后 Ready；`--shutdown-drain-secs` + `terminationGracePeriodSeconds` 覆盖在途请求，滚动期间连接不被切断。
4. 版本线切换：operator 按 §7.1 执行 drain → upgrade → restore；停流窗口内不产生跨线配对；阶段卡住时保持停流并报 `PDLineChangeFailed`，问题消失后自动推进。
5. SA/RBAC 缺失时，`ServiceAccountNotFound` 或 Pod 日志能直接定位。
6. 扩缩容不需要重建 profile/ISVC（只改 overrides）。
7. vLLM 2P3D：现有 proxy + ClusterIP 下请求正确（KV 拉取成功），并记录负载分布。

## 10. 与主设计的关系

- 沿用 [`gpu-decoupling.md`](gpu-decoupling.md) 的 D1–D12：`gpuTypes`、运行时目录、构建线、profile 族、asset 槽位。
- 本文同时覆盖 sglang 与 vLLM：sgl-router 的 bucket / peer bootstrap 仅适用于 sglang 路线；vLLM 的 router 选型（现有 proxy vs 外部 gateway）见 §3.2 与 P8。
- 本文的 P5/P6/P7、§5.4 的 `RoleService.labels` 与 §5.6 的 status 字段是主设计之外的增量 CRD 能力；P7 已定（operator 代管 SA/RBAC）。
- 主设计 §6.1 指向本文。
