# PD 多副本与 sgl-router 集成设计

关联：
- 主设计：[`gpu-decoupling.md`](gpu-decoupling.md)（GPU 与运行时解耦，D1–D12）
- 上游：[sgl-router](https://github.com/sgl-project/sglang/tree/main/sgl-router)

本文设计 PD 多副本（1P1D → NP MD）、sgl-router 的服务发现 / bucket / 滚动预热，以及为此需要的两处 CRD 能力。**本次不实现**，实现顺序由后续计划决定。

## 1. 目标与非目标

目标：

1. 同一份 PD profile 通过 overrides 把 prefill/decode 副本数从 1P1D 扩到 NP MD（如 2P3D）。
2. router 自动发现 prefill/decode 的所有副本（不再只认一个 ClusterIP URL）。
3. 支持 sgl-router 的长度分桶（bucket）与 router 滚动预热（peer bootstrap）。
4. 补两处通用 CRD 能力：`PodTemplate.serviceAccountName`、per-role rollout strategy。

非目标：

- 不改 GPU/运行时解耦的既有决策（D1–D12）。
- 不做跨厂商 PD 的 KV 互通。
- 不做 HPA/自动扩缩；副本数仍由 ISVC overrides 手动给。
- 不为 router 之外的 role 设计通用 RBAC 授权（范围见 §5.3）。

## 2. 现状与缺口

已具备（主设计确认）：

- 角色 Service 只选 leader（`operator/internal/controller/resources.go` 的 `roleSelectorLabels`），worker 不进流量；另有 headless Service `<isvc>-<role>-hl`。
- LWS/Deployment 的 replicas 可由 overrides 模板化。
- 现状限制：现有 PD bundle 都写死 `replicas: 1`；Deployment 与 LWS 的滚动策略写死 `maxSurge: 0 / maxUnavailable: 1`（`resources.go:286`、`resources.go:259`）。

缺口：

1. router 脚本只接受一个 prefill URL + 一个 decode URL（ClusterIP）。多副本时 ClusterIP 会把 prefill 请求与 KV bootstrap 连接分散到不同 Pod，KV 交接可能失败。
2. `PodTemplate` 没有 `serviceAccountName`（`operator/api/v1alpha1/inferenceruntimeprofile_types.go:226`）；sgl-router 的 EndpointSlice 发现要求 SA 具有 `endpointslices` 读权限。
3. 滚动策略不可配；peer bootstrap 要求 router 先起新副本（`maxUnavailable: 0`），当前固定值做不到。
4. RBAC 归属未定（见 §5.3）。

## 3. sgl-router 能力映射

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

## 4. 设计决策

| # | 决策 |
| --- | --- |
| P1 | 副本数走 overrides：PD profile 把 `workload.replicas` 模板化为 `{{ overrides.prefillReplicas }}` / `{{ overrides.decodeReplicas }}`，并声明 min/max。bundle 侧改动，不涉及 CRD。 |
| P2 | router 使用 EndpointSlice 发现：`--service-discovery --service-discovery-namespace {{ service.namespace }}`，selector 用角色 Service 的标签（`ai.cubestack.io/inference-service={{ service.name }},ai.cubestack.io/role=prefill/decode`）。 |
| P3 | bucket 走 asset：profile 声明 `router-buckets` 槽位，挂载 `buckets.json`；组内 `worker_services` 用 `{{ service.namespace }}/{{ service.name }}-<role>` 渲染。 |
| P4 | peer bootstrap：router pod 用 `fieldRef` 注入 `POD_NAME/POD_NAMESPACE/POD_IP`，加 `--kv-peer-selector kubernetes.io/service-name={{ service.name }}-router`；router role 的滚动策略设为 `maxUnavailable: 0` + `maxSurge: 1`。 |
| P5 | `PodTemplate` 新增可选 `serviceAccountName`。 |
| P6 | `Workload` 新增可选 `rollout: {maxSurge, maxUnavailable}`，Deployment 与 LWS 都适用；默认保持 `0 / 1`。 |
| P7 | SA + Role/RoleBinding 的归属**待定**（§5.3），推荐方案见该节。 |

## 5. CRD 变更

### 5.1 PodTemplate.serviceAccountName

```go
// ServiceAccountName is the ServiceAccount the role's Pods run as. Empty
// uses the namespace's default ServiceAccount. Roles that call the
// Kubernetes API (e.g. an sgl-router doing EndpointSlice discovery) point
// this at a ServiceAccount that carries the required RBAC.
// +optional
// +kubebuilder:validation:MaxLength=253
// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
ServiceAccountName string `json:"serviceAccountName,omitempty"`
```

- 写入 `corev1.PodSpec.ServiceAccountName`。
- resolve 时校验该 SA 在 ISVC namespace 存在；不存在 → `Resolved=False, reason=ServiceAccountNotFound`（名字和 namespace 写进 message），避免 Pod 起来后才失败。
- 只声明 SA，不隐含任何权限；RBAC 归属见 §5.3。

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

- Deployment 写入 `spec.strategy.rollingUpdate`；LWS 写入 `spec.rolloutStrategy.rollingUpdate`。
- 默认不变：未声明时仍为 `maxSurge: 0 / maxUnavailable: 1`。
- 校验：沿用 Kubernetes 规则（不能同时为 0；百分比或整数；非负）。CRD/VAP 校验静态部分，渲染时校验模板解析后的值。
- peer bootstrap 的 router 设 `maxUnavailable: 0`、`maxSurge: 1`（Kubernetes 不允许两者同时为 0）。

### 5.3 SA + Role/RoleBinding 的归属（待定）

sgl-router 的发现与 peer bootstrap 都要求 router pod 的 SA 在目标 namespace 拥有 `get/list/watch endpointslices`。SA 本身由 §5.1 指定；**谁创建 SA 和它的 Role/RoleBinding 需要单独拍板**：

| 方案 | 做法 | 代价 |
| --- | --- | --- |
| A. operator 按 ISVC 创建（推荐） | 为 opt-in 的 role 创建 `<isvc>-<role>` SA + Role（固定 `endpointslices` 读权限）+ RoleBinding，ownerRef 指向 ISVC，删除即回收。已有先例：DevEnvironment 的 activity-agent 就是 operator 管理 SA/Role/RoleBinding（`devenvironment_controller.go:3199`） | operator 需要创建 SA/Role/RoleBinding 的 RBAC；需要一个新的 opt-in 信号（见下） |
| B. installer 预置 | 在每个可能承载 ISVC 的 namespace 预置共享 SA + Role/RoleBinding | namespace 是动态的（web 允许用户输入新 namespace），预置会漏 |
| C. 用户/管理员自建 | profile 只引用 SA 名 | 用户需要懂 RBAC，体验差 |

推荐 A。opt-in 信号有两个候选，需在实现前定：

- 新字段 `podTemplate.kubernetesAPI: {serviceDiscovery: true}`：语义明确，operator 只授予固定权限；
- 或把 `<isvc>-<role>` 作为约定名，`serviceAccountName` 留空且 role 声明了某个能力时由 operator 生成——更隐式，不推荐。

无论哪种，**只授予 `endpointslices` 的 `get/list/watch`**，不做通用 RBAC 授权。

### 5.4 Conditions / reasons

| reason | 触发 |
| --- | --- |
| `ServiceAccountNotFound` | `serviceAccountName` 非空，但该 SA 在 ISVC namespace 不存在 |
| `InvalidRollout` | `rollout` 的模板解析后不满足 Kubernetes 约束（如两者为 0、负数、非法百分比） |

RBAC 权限缺失无法在 resolve 阶段低成本检测（需要 SubjectAccessReview）；表现为 router crashloop / 请求失败，由 `Ready=False` 与 Pod 事件暴露，文档中给出排查命令。

## 6. Router 配置形态

router role 的命令/参数（由 profile env 与 asset 提供，operator 不解释）：

```bash
sgl-router \
  --model-id "{{ model.name }}" \
  --service-discovery \
  --service-discovery-namespace "{{ service.namespace }}" \
  --prefill-selector "ai.cubestack.io/inference-service={{ service.name }},ai.cubestack.io/role=prefill" \
  --decode-selector "ai.cubestack.io/inference-service={{ service.name }},ai.cubestack.io/role=decode" \
  --bucket-config /scripts/router-buckets/buckets.json \
  --kv-peer-selector "kubernetes.io/service-name={{ service.name }}-router" \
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

- `worker_services` 按 Service 的 `namespace/name` 匹配 EndpointSlice（`kubernetes.io/service-name` 标签）；需要分池（如 short/long 各一套）时，profile 增加对应 role（`prefill-short`、`decode-short`…），Service 名随之变化，bucket 文件引用对应的 `<isvc>-<role>`。
- selector 依赖角色 Service 上的 `ai.cubestack.io/*` 标签；实现时需验证 sgl-router 的 selector 匹配的是 EndpointSlice 标签（文档称继承自 Service），如有偏差，改用 Service 上可配置的标签并在 profile 中显式声明。
- router role 的建议配置：`replicas: 2`（可选）、`rollout: {maxSurge: 1, maxUnavailable: 0}`、`serviceAccountName: <operator 管理的 SA>`。

## 7. 扩缩容路径

1. profile 把 `prefillReplicas` / `decodeReplicas` 声明为 integer override（含 min/max），`workload.replicas` 模板化。
2. ISVC 只改 overrides：`{prefillReplicas: 2, decodeReplicas: 3}`；controller 走现有 Scaling 路径更新 LWS replicas。
3. 角色 Service 只选 leader，EndpointSlice 自动纳入新副本的 leader Pod；router 的 EndpointSlice watch 自动发现，无需重启。
4. GPU 容量与放置由 `gpuPerPod × replicas`、`nodeSelector`、anti-affinity 与目录的型号约束决定；容量不足表现为 Pending，不引入新 API。

## 8. 失败模式

| 现象 | 根因 | 可见性 |
| --- | --- | --- |
| router crashloop，日志 `forbidden ... endpointslices` | SA/RBAC 未就绪 | `Ready=False`；Pod 事件与日志 |
| router Ready 但没有流量 | selector 不匹配（标签/命名空间错误） | `/health_generate` 失败；Pod 日志 |
| 扩容后新副本不被使用 | EndpointSlice 未就绪或 selector 未覆盖新 role | router 日志与 metrics |
| 滚动期间请求失败 | `maxUnavailable > 0` 且无 peer bootstrap | 配置检查（§5.2） |
| resolve 阶段失败 | SA 不存在 / rollout 非法 | `Resolved=False`，对应 reason |

## 9. 验收标准

1. 2P3D e2e：同一 profile，ISVC 只改 overrides，router 自动发现 2 个 prefill + 3 个 decode，KV 交接无错误。
2. bucket 分层：short/long 两档按 `worker_services` 路由到对应池。
3. router 滚动：`maxUnavailable: 0` 下新副本完成 peer bootstrap 后才 Ready，滚动期间请求不中断。
4. SA/RBAC 缺失时，`ServiceAccountNotFound` 或 Pod 日志能直接定位。
5. 扩缩容不需要重建 profile/ISVC（只改 overrides）。

## 10. 与主设计的关系

- 沿用 [`gpu-decoupling.md`](gpu-decoupling.md) 的 D1–D12：`gpuTypes`、运行时目录、构建线、profile 族、asset 槽位。
- 本文的 P5/P6 是主设计之外的增量 CRD 能力；P7 未定，是进入实现前的最后一个决策。
- 主设计 §6.1 指向本文；本次 GPU 解耦的验收不包含本文任何一项。
