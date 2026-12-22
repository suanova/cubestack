# InferenceService 弹性伸缩设计（M7）

关联：

- Epic：`suanova/cubestack#495`（M7 推理服务弹性伸缩）；Story：#496（显式副本与 PD 独立伸缩）、#497（基于指标的自动伸缩与边界）、#498（缩容到零与冷启动）、#499（伸缩事件与配额保护）
- 依赖：IAM Quota Allocation（project↔namespace 1:1、ResourceQuota 派生；M6 #490/#491/#492 后续补充配额模型与准入服务）；M1 IAM（#540、Portal 授权 #543、迁移与契约 #545）；M11 可观测口径；指标采集扩展 #629
- 相关设计：[`api.md`](api.md)、[`gpu-decoupling.md`](gpu-decoupling.md)、[`pd-multireplica.md`](pd-multireplica.md)、[`gateway.md`](gateway.md)

本文设计 InferenceService 的显式副本、按指标自动伸缩、缩容到零、伸缩事件时间线，以及扩容前的容量预检与配额保护。

## 1. 目标与非目标

目标：

1. **显式副本数**：标准服务可设显式副本数；PD 分离服务的 `prefill` / `decode` 角色可分别设定、独立伸缩。
2. **自动伸缩**：按 QPS / 并发数 / 队列长度 / GPU 利用率（单选或组合）自动扩缩；支持最小/最大副本、冷却与稳定窗口、指标缺失降级。
3. **扩容前保护**：扩容前做容量预检与项目配额预检；不足时给出可读原因，不静默排队，不静默 Pending。
4. **缩容到零（可选、默认关闭）**：空闲释放全部卡；首个请求自动拉起；记录并公示冷启动耗时。
5. **可追溯**：每次副本变化有事件记录（时间、副本变化、触发原因、指标快照、结果），门户可按服务查看时间线；权限与审计满足规划文档 §六完成定义。

非目标：

- M6 的配额模型、申请审批、看板本身。
- Phase 3 的队列、优先级、抢占（配额不足或容量不足时明确拒绝，不做静默排队）。
- Phase 3 ④ 的就绪门禁、健康探测与自愈；⑥ 的模型评估与性能基准。
- 把 HPA / KEDA 作为执行器，或引入 metrics-adapter。伸缩决策在 operator 内完成，只是多指标组合的算法语义参考 HPA（§6）。
- 修改 GPU 目录与模型 bundle 的常规流程；但 profile 需声明每个角色允许的可伸缩边界（§5.2）。
- 跨厂商 PD 的 KV 互通、PD 版本线变更编排（见 `pd-multireplica.md`）。
- 慢启动服务的异步任务/队列模型（例如冷启动 10 分钟的服务，见 §10 与待决 O4）。

## 2. 典型使用场景（Use Cases）

以下场景用于说明各条设计规则如何组合落地；角色名、数值与指标为示例。

### UC1 标准服务设置显式副本（管理员授权范围内）

- **前置**：profile 的该 role 声明边界 `workload.minReplicas: 1` / `maxReplicas: 4`，默认副本 1。
- **操作**：用户在门户或 kubectl 设置 `spec.replicas: {<role>: 3}`。
- **行为**：controller 校验 3 在 profile 边界内，计算 effective replicas=3，走现有 Scaling 路径把 Deployment/LWS 调到 3；Pod 模板与 template-hash 不变，不触发滚动；`status.roles[].replicas` 回显 3，写 `Manual` 伸缩事件。
- **失败时**：若设为 5 或未知 role，L2 返回 `ReplicaBoundsExceeded` / `InvalidReplicas`，现有负载不变；非项目成员通过门户修改被 M1 授权拒绝并记录审计。

### UC2 PD 服务 decode 自动伸缩（prefill 固定）

- **配置**：
  ```yaml
  spec:
    gpuTypes: {prefill: MXC550, decode: MXC550}
    replicas:
      prefill: 2
    autoscaling:
      roles:
        decode:
          minReplicas: 1
          maxReplicas: 8
          metrics:
            - {type: Concurrency, target: 16}
            - {type: QueueLength, target: 4}
          scaleUpCooldownSeconds: 60
          scaleDownAfterSeconds: 300
  ```
- **行为**：流量上升时，decode 的并发/队列指标各自换算期望副本并取最大值；若任一指标要求 4 副本，controller 在当前 decode 副本 Ready 且冷却结束后，先做容量预检与配额预检（读取 namespace ResourceQuota），再扩容 decode；prefill 保持 2 副本不受影响。扩缩事件记录触发指标快照与 from/to 副本。
- **回落**：停止压测后，所有指标持续 300s 指向更低目标，decode 逐步缩回 `minReplicas: 1`，缩容后 Pod 结束，ResourceQuota 用量自然回落（本期无独立预占）。
- **异常**：若 Prometheus 不可达或任一配置指标缺样本，本轮不扩缩，写 `MetricsUnavailable`，不会把缺失当成 0 误缩容。

### UC3 扩容被容量预检或配额拦住

- **容量不足**：decode 目标从 1 扩到 3 需要 2 张 MXC550，匹配节点当前可调度余量只有 0 张；controller 在 apply 前返回 `InsufficientCapacity`，message 给出 role、gpuType、所需 2 卡/可用 0 卡，decode 副本不变并记录 `Rejected` 事件；不会产生 Pending Pod。
- **配额不足**：namespace 的 ResourceQuota 中 GPU 上限 8 卡、已用 7 卡，本次 decode 扩容需要 2 卡；controller 预检发现 `used + delta > limit`，保持当前副本，写 `QuotaExceeded`（含 namespace/project-id、维度、已用/上限、需求）与事件，门户展示可读提示；不静默排队、不绕过 ResourceQuota。管理员在 IAM 调整 project quota 并下发到 ResourceQuota 后，下一次评估重新预检并继续扩容。
- **顺序**：容量预检与配额预检都在 apply 之前；容量预检失败不再做配额预检，配额预检拒绝不写 workload。真正 Pod 创建时由 K8s ResourceQuota admission 做最终原子守卫（并发扩容的兜底见 §9.2）。

### UC4 低峰服务缩容到零与首请求唤醒

- **前置**：低频测试服务使用冷启动较快的模型（实测冷启动满足产品可接受阈值），profile 边界允许 0；用户显式开启：
  ```yaml
  spec:
    autoscaling:
      scaleToZero:
        enabled: true
        idleSeconds: 1800
  ```
- **休眠**：服务 Ready 且无 `status.rollout`，引擎指标显示 QPS/并发/队列持续为 0 达 1800s；controller 把全部 role 缩到 0，Pod 结束后 ResourceQuota 用量自然释放（本期无独立预占），状态置 `Sleeping`，写 `ScaleToZero` 事件。
- **唤醒**：首个请求到达 activator 的 `<isvc>-<endpointRole>-wake` Service；activator 保持请求并与并发首请求一起等待，只触发一次唤醒；controller 通过容量预检与配额预检后按 awake 目标拉起全部 role（PD 依次拉起 prefill/decode/router 并等 ISVC Ready），状态置 `Awake` 后 activator 转发请求，用户收到首 token；status/事件记录 `lastWakeDurationSeconds` 与 `lastFirstTokenSeconds`，门户展示实测值。
- **慢启动服务**：若实测冷启动为 10 分钟级，门户展示实测值并强提示/按 O4 策略限制开启；该场景不作为「可接受时间返回首 token」的验收承诺，必要时保持 `minReplicas >= 1` 或走后续异步需求。

### UC5 版本线升级期间的伸缩暂停

- PD 服务切换 `profileRef` 触发版本线变更，`status.rollout` 进入 `Draining`：drain gate 把 endpoint role 副本置 0；自动伸缩与缩容到零暂停，不会试图恢复 router 或唤醒休眠服务；停流窗口内请求按既有设计返回 503。
- `Upgrading` 阶段 prefill/decode 按新模板滚动，`Restoring` 阶段恢复 router；序列完成清空 `status.rollout` 后，自动伸缩按当前有效副本和指标恢复评估。
- 若用户同时开启 `scaleToZero`，线变更期间不触发休眠/唤醒；如唤醒请求到达，返回可读的停流错误而非卡住或放量错误版本。

### UC6 指标异常排障、时间线与越权访问

- 某服务指标采集异常（Pod 不可用导致 series 消失），服务在门户显示 `ScalingReady=False, reason=MetricsUnavailable` 与最近一次指标/决策；时间线中只有状态变化时才出现的 `Skipped` 事件，避免事件风暴；运维据此定位 exporter/Prometheus 问题，期间副本保持不变。
- 用户 A 修改了项目 P 的 `spec.replicas`：M1 审计记录操作者、时间、源 IP、修改对象与结果；B 不属于项目 P，访问 P 的伸缩配置、时间线或尝试修改均被拒绝（返回形状按 IAM 契约且不泄露资源是否存在）。
- 自动伸缩产生的扩缩事件在时间线中显示 `trigger=Autoscale` 与 metric 快照，不携带伪造的用户身份；操作者归属仍以 M1 审计为准。

## 3. 现状与缺口

| 方面 | 当前基线 | 缺口 |
| --- | --- | --- |
| 副本模型 | profile 的 `roles[].workload.replicas` 支持 override 模板；现有 PD profile 用 `prefillReplicas` / `decodeReplicas` 独立调节角色副本。controller 按 role reconcile Deployment / LWS，仅副本变化走 `scaleWorkload`，不触发 Pod 滚动（`hash.go` 不含 replicas overrides）。版本线变更的 drain gate 可把 endpoint role 临时置 0。门户 scale 面板可编辑 profile 声明的 integer override。 | ISVC 没有 API 原生的副本数字段；标准 profile 若未声明 replicas override 就无法独立设定副本；没有统一的 role 可伸缩边界；纯容量不足只表现为 Pod Pending，没有预检与可读原因。 |
| 自动伸缩 | ServiceMonitor 按 role 抓引擎 endpoint 端口的 `/metrics`（PD prefill/decode 可采，router 默认排除；多 metrics 端口/router 指标见 #629）；门户已通过 Perses 代理查询 Prometheus 展示 QPS/p95/TPS。 | 没有自动伸缩策略与决策器；operator 不访问 Prometheus；没有并发/队列/GPU 利用率口径；没有冷却、边界、指标缺失降级。 |
| 缩容到零 | 无。 | 零副本时 Service 没有 Endpoints，网关和内部客户端会连接失败；缺少请求保持/唤醒代理、空闲判定、冷启动度量；`prefill` / `decode` / router 整链拉起没有编排。 |
| 伸缩事件 | 无伸缩事件模型。 | Kubernetes Event 保留时间短且没有指标快照；需要可查询、可保留的时间线与门户视图。 |
| 预检与配额 | 节点 GPU 占用统计在 VM 相关逻辑中有先例；IAM Quota Allocation 以 IAM DB 为事实源、由 IAM K8s 控制器派生 namespace `ResourceQuota`（project↔namespace 1:1）；M6 准入/预留接口（#492）尚待实现。 | 没有扩容前容量预检；没有从 ResourceQuota 读取配额并预检的实现；GPU 目录无显存容量字段，模型无 VRAM 需求字段；并发请求数/存储数据用量/GPU 按型号等维度与 ResourceQuota 能力差异需对齐。 |
| 权限与审计 | 门户 API 仅会话认证（htpasswd）；资源级授权在 M1 IAM（#540/#543），写操作审计尚无统一链路。 | 非项目成员无法被资源级拒绝；写操作缺少「谁、何时、源 IP、对什么、结果」的审计记录。 |

## 4. 总体设计

### 4.1 分层与职责

| 层 | 对象 | 职责 |
| --- | --- | --- |
| 用户 / Portal | InferenceService、Portal BFF | 声明显式副本、自动伸缩策略、缩容到零开关；查看当前指标、决策原因与伸缩时间线。权限与审计经 M1 IAM。 |
| 管理端 | InferenceRuntimeProfile | 声明每个 role 的可伸缩边界（min/max）、默认副本模板；管理员通过边界授权用户可以设定的范围。 |
| 控制面 | InferenceService controller（含伸缩 evaluator） | 校验并解析副本/策略；周期评估指标；调用容量预检与配额预检（接口可替换，当前读 namespace ResourceQuota）；计算 effective replicas；经现有 apply 路径写入 Deployment/LWS；写 status、condition 与伸缩事件。 |
| 代理层 | activator（缩容到零专用，operator 托管） | 仅在缩容到零开启的服务前保持/代理请求；触发幂等唤醒；等待服务 Ready 后转发；记录首字节耗时。不直接修改 workload 副本。 |
| 指标 | Prometheus + ServiceMonitor | 采集各 role 引擎 metrics；operator 通过可配置的 Prometheus API 查询。 |
| 配额 | IAM Quota Allocation + namespace `ResourceQuota` | IAM DB 管 org/project 分配；IAM 控制器派生 ResourceQuota；M7 只读预检，不调 IAM API、不写 ResourceQuota；K8s ResourceQuota admission 做最终原子守卫。后续 M6 配额 CR/准入服务可通过内部接口替换。 |
| 记录 | `InferenceScalingEvent` CRD + 审计 | 伸缩决策与结果的事件时间线；用户写操作审计由 M1/Portal 审计链路记录。 |

### 4.2 已确认的决定

| # | 决定 |
| --- | --- |
| D1 | **副本写入权唯一归 InferenceService controller**。所有副本变化（显式设定、自动伸缩、缩容到零、版本线 drain gate）都由 controller 计算 effective replicas 后走现有 `applyWorkloadsGated` → `scaleWorkload`/`updateWorkload` 落地。HPA/KEDA/activator 不直接改 Deployment/LWS 的 `spec.replicas`。版本线 drain gate 优先级最高；`status.rollout` 进行中暂停自动伸缩与缩容到零。**为什么不用原生 HPA**：HPA 直接写 workload 的 `spec.replicas` / scale 子资源，与 controller 每轮从 profile/spec 计算 desired replicas 的单一写入模型冲突（下一轮 reconcile 会把副本改回去）；HPA 不感知项目配额预检（namespace ResourceQuota）、扩容前容量预检、PD 角色联动、`status.rollout` 的 drain gate 优先级、缩到零与请求唤醒，也没有本设计要求的指标快照事件和可读降级；且 custom/external metrics 还需要额外的 Prometheus Adapter 组件。多指标组合只在算法语义上参考 HPA（D5）。 |
| D2 | **`spec.replicas` 作为 API 原生字段**：`InferenceService.spec.replicas`（role → 副本数）。未设置的 role 继续使用 profile 渲染出的 replicas（含现有 override 模板）。设置了 `spec.replicas` 的 role 以该值为准，模板渲染值仅作为默认值来源；存量 PD profile 的 `prefillReplicas` / `decodeReplicas` 继续可用。 |
| D3 | **可伸缩边界归 profile**。role 需能解析出 `[minReplicas, maxReplicas]` 才允许通过 `spec.replicas` 或 `spec.autoscaling` 调整该 role。边界来源见 §5.2；未授权的 role 只能使用渲染默认值。ISVC 的显式值和策略边界必须落在 profile 边界内。 |
| D4 | **自动伸缩策略声明在 ISVC**（`spec.autoscaling.roles.<role>`），由 controller 周期评估。评估结果（当前有效副本、决策、指标快照、冷却时间）只写 ISVC status；autoscaler 不改写用户 spec，不改写 overrides，不触发 Pod 滚动。 |
| D5 | **多指标组合采用 max-of-desired**：每个指标按「每副本目标」独立换算期望副本，多个指标取最大值；任一指标超过阈值即可扩，全部指标低于阈值才缩；结果钳制在 min/max；受冷却与缩容稳定窗口约束（扩缩冷却从上次扩容收敛、全部目标副本 Ready 后起算）；上一个扩缩未收敛（新增副本未 Ready）前不继续扩。组合语义参考 HPA，但执行器是 operator 自己（不引入 HPA/KEDA）。 |
| D6 | **指标统一经 operator 的 metrics provider 查询 Prometheus**。复用现有 ServiceMonitor 的 role Service 标签（`service=<isvc>-<role>`）；引擎指标族由 per-engine 映射表维护；任一已配置指标缺失/采集异常/Prometheus 不可达时，本轮不做扩缩并给可读 condition/事件。GPU 利用率口径与 M11 对齐（O3）。 |
| D7 | **扩容前做可调度容量预检**：按 role 解析出的 GPU 类型、节点约束、`groupSize × gpuPerPod`、CPU/内存与节点可调度余量估算；不足时阻止扩容并给出可读原因。显存（VRAM）预检需要目录/模型需求数据扩展，作为独立能力（O1），不与可调度容量预检混为一谈。 |
| D8 | **配额先由 namespace ResourceQuota 承担**：按 IAM 文档 project↔namespace 1:1，ResourceQuota 由 IAM 控制器派生；M7 不调用 IAM API、不修改 ResourceQuota，扩容前直接读 namespace ResourceQuota 预检（used + delta ≤ hard），拒绝时保持当前副本并写 `QuotaExceeded` condition/事件与可读提示（namespace/project-id、维度、已用/上限、本次需求），不静默排队；Pod 创建时由 K8s ResourceQuota admission 做最终原子守卫。本期**不做独立预占/Reservation**；controller 内保留 `QuotaProvider` 与可选 `QuotaReservation` 接口，待 M6 提供配额 CR/准入服务后替换/补全预占与释放。 |
| D9 | **伸缩事件为独立可查询记录**：新增 namespaced CRD `InferenceScalingEvent`（ownerRef → ISVC），记录时间、role、from/to、触发来源、指标快照、结果与可读原因；常规可见性仍写 Kubernetes Event。门户按服务展示时间线。**为什么引入该 CRD**：Kubernetes Event 默认 TTL 短、没有指标快照与结构化 from/to/result 字段，无法可靠按服务分页查询历史；把事件放进 ISVC status 会让对象不断膨胀、每次事件都产生 status 更新冲突，且难以独立分页与按时间清理；Prometheus 指标不适合承载业务事件、结果与访问控制语义。独立 CRD 可按 label 按服务列表/分页、用 ownerRef 级联回收、独立保留/清理策略，并纳入与 ISVC 一致的 M1/Portal 权限；用户写操作的「谁/源 IP」审计仍由 M1 审计链路负责，不把该事件当通用审计日志。 |
| D10 | **缩容到零为服务级可选开关，默认关闭**。需为开启的服务托管 activator；请求到达时保持请求（流式安全）并单次幂等唤醒；等待状态回到 Awake 且 ISVC Ready（PD 含全部角色依赖）后转发；休眠前先进入 `Draining` 由所有可能接流量的 activator Pod（含滚动过程中的旧/新 Pod）停止放行新请求并逐个确认 drain epoch 与在途请求为空，全部确认后才缩到 0；空闲判定要求指标持续空闲达到 `idleSeconds`；冷启动耗时按服务记录并公示；与最小副本 > 0、profile 不允许 awake 至少 1 副本等配置冲突时拒绝。 |
| D11 | **权限与审计接入 M1 IAM**：Portal 路由按项目成员与角色校验（非成员不可读/写伸缩配置与事件，错误不泄露资源是否存在）；写操作产生审计记录（谁、何时、源 IP、对什么、结果）。operator 自动产生的伸缩事件来源标记为 system，仍进入事件时间线。 |
| D12 | **默认与兼容**：未配置伸缩字段的服务行为与现有完全一致；显式/自动副本变化不改变 Pod 模板 hash，不触发滚动（沿用 `api.md` §5.1 的 template-hash 规则：仅副本变化不触发滚动）；`status.roles[].replicas` 回显有效期望副本，`status.scaling` 记录评估明细。 |

## 5. API 设计

### 5.1 InferenceServiceSpec

```go
type InferenceServiceSpec struct {
    // ... modelRefs, profileRef, overrides, env, route, gpuTypes 不变

    // Replicas maps a role name to its explicit desired replica count. Keys
    // must name roles of the resolved profile. A role configured under
    // autoscaling.roles must not also set Replicas. Values must fall within
    // the profile's replica bounds for that role.
    // +optional
    // +kubebuilder:validation:MaxProperties=16
    Replicas map[string]int64 `json:"replicas,omitempty"`

    // Autoscaling configures metric-based scaling per role and optional
    // scale-to-zero for the whole service.
    // +optional
    Autoscaling *AutoscalingSpec `json:"autoscaling,omitempty"`
}

type AutoscalingSpec struct {
    // Roles lists per-role autoscaling policies. Keys must name roles of the
    // resolved profile; a role absent here uses its static replicas.
    // +optional
    // +kubebuilder:validation:MaxProperties=16
    Roles map[string]RoleAutoscaling `json:"roles,omitempty"`

    // ScaleToZero puts the whole service to sleep after idleSeconds with no
    // requests and wakes it on the first request. Disabled by default.
    // +optional
    ScaleToZero *ScaleToZeroSpec `json:"scaleToZero,omitempty"`
}

type RoleAutoscaling struct {
    // MinReplicas is the lower bound the evaluator may choose. Without
    // scaleToZero it must be >= 1; with scaleToZero it must be 0.
    MinReplicas int64 `json:"minReplicas"`

    // MaxReplicas is the upper bound the evaluator may choose.
    MaxReplicas int64 `json:"maxReplicas"`

    // Metrics are combined as max-of-desired: each metric independently
    // computes a desired replica count and the maximum wins.
    // +kubebuilder:validation:MinItems=1
    // +kubebuilder:validation:MaxItems=4
    Metrics []ScalingMetric `json:"metrics"`

    // ScaleUpCooldownSeconds is the minimum interval between the previous
    // scale-up settling (all target replicas Ready) and the next scale-up.
    // Defaults to 60.
    // +optional
    ScaleUpCooldownSeconds *int64 `json:"scaleUpCooldownSeconds,omitempty"`

    // ScaleDownAfterSeconds is how long every metric must continuously
    // indicate a smaller desired count before scaling down. Defaults to 300.
    // +optional
    ScaleDownAfterSeconds *int64 `json:"scaleDownAfterSeconds,omitempty"`
}

// ScalingMetricType is one supported autoscaling signal.
// +kubebuilder:validation:Enum=QPS;Concurrency;QueueLength;GPUUtilization
type ScalingMetricType string

const (
    ScalingMetricQPS            ScalingMetricType = "QPS"
    ScalingMetricConcurrency    ScalingMetricType = "Concurrency"
    ScalingMetricQueueLength    ScalingMetricType = "QueueLength"
    ScalingMetricGPUUtilization ScalingMetricType = "GPUUtilization"
)

type ScalingMetric struct {
    // Type is the metric family to query through the operator metrics provider.
    Type ScalingMetricType `json:"type"`

    // Target is the per-replica target, in the unit of the metric:
    // QPS (requests/s per replica), Concurrency (requests per replica),
    // QueueLength (queued requests per replica), GPUUtilization (percent per
    // replica). Must be > 0.
    Target float64 `json:"target"`
}

type ScaleToZeroSpec struct {
    // Enabled turns on scale-to-zero for this service. Defaults to false.
    // +optional
    Enabled bool `json:"enabled,omitempty"`

    // IdleSeconds is how long the service must be idle before scaling to 0.
    // Defaults to 900.
    // +optional
    // +kubebuilder:validation:Minimum=60
    // +kubebuilder:validation:Maximum=86400
    IdleSeconds *int64 `json:"idleSeconds,omitempty"`
}
```

示例（PD 服务，decode 自动伸缩、prefill 显式 2 副本）：

```yaml
spec:
  profileRef: sglang-deepseek-v4-pd
  modelRefs: {prefill: deepseek-v4-flash, decode: deepseek-v4-flash}
  gpuTypes: {prefill: MXC550, decode: MXC550}
  replicas:
    prefill: 2
  autoscaling:
    roles:
      decode:
        minReplicas: 1
        maxReplicas: 8
        metrics:
          - {type: Concurrency, target: 16}
          - {type: QueueLength, target: 4}
        scaleUpCooldownSeconds: 60
        scaleDownAfterSeconds: 300
```

### 5.2 InferenceRuntimeProfile：role 可伸缩边界

```go
type Workload struct {
    // ... kind, replicas, group, rollout 不变

    // MinReplicas / MaxReplicas bound the replicas of this role. They must be
    // set together. A role without bounds cannot be resized through
    // InferenceService.spec.replicas or spec.autoscaling, except for the
    // legacy single-override rule described in the design.
    // +optional
    MinReplicas *int64 `json:"minReplicas,omitempty"`
    // +optional
    MaxReplicas *int64 `json:"maxReplicas,omitempty"`
}
```

边界解析规则（L2，渲染阶段）：

1. profile 显式声明 `workload.minReplicas` / `maxReplicas` 时，取这两个值；二者必须同时存在且 `0 <= min <= max`；渲染出的默认 replicas 必须落在范围内，否则 profile 解析失败（`ReplicaBoundsExceeded`）。
2. 未声明时，若 `workload.replicas` 模板**恰好只引用一个 integer override**（如 `{{ overrides.decodeReplicas }}`），且该 override 同时声明了 `min` / `max`，沿用该 override 的 min/max（兼容现有 PD profile）。
3. 其余情况（固定值、无 override 或模板引用多个参数）：边界固定为渲染出的默认 replica 数，即不允许通过新字段调整副本；需 admin 更新 profile 声明边界后才能开启显式副本或自动伸缩。

说明：

- 可伸缩授权始终由 profile 决定（`api.md` 的「管理员定义经过验证的配置，用户只能在授权范围内调整」）。
- 缩容到零要求服务内每个 role 的 profile 边界 `minReplicas <= 0`（profile 显式声明 0 或覆盖它的 override 允许 0），否则 ISVC 开启 `scaleToZero` 时按 `ScaleToZeroConflict` 拒绝。
- 存量 `overrides` 路径仍按 override 声明的 min/max 校验；若同一 role 同时设置了 `spec.replicas`，以 `spec.replicas` 为有效副本，override 值不再影响该 role 的副本数（但其余模板仍正常渲染）。

### 5.3 Status

```go
type InferenceServiceStatus struct {
    // ... 现有字段不变

    // Scaling reports the effective scaling state of services that configure
    // replicas or autoscaling.
    // +optional
    Scaling *ScalingStatus `json:"scaling,omitempty"`
}

type ScalingStatus struct {
    // Roles maps role name to its latest scaling evaluation.
    // +optional
    Roles map[string]RoleScalingStatus `json:"roles,omitempty"`

    // ScaleToZero reports the sleep/wake state when scaleToZero is configured.
    // +optional
    ScaleToZero *ScaleToZeroStatus `json:"scaleToZero,omitempty"`
}

type RoleScalingStatus struct {
    // ObservedMetrics are the latest values/targets the evaluator used.
    // +optional
    ObservedMetrics []MetricValue `json:"observedMetrics,omitempty"`

    // LastDecision is the latest evaluation outcome (e.g. Steady, ScaleUp,
    // ScaleDown, Cooldown, MetricsUnavailable, QuotaExceeded, PrecheckFailed).
    // +optional
    LastDecision string `json:"lastDecision,omitempty"`

    // Message is a human-readable explanation of LastDecision.
    // +optional
    Message string `json:"message,omitempty"`

    // LastScaleTime is the time of the last applied scale change.
    // +optional
    LastScaleTime *metav1.Time `json:"lastScaleTime,omitempty"`

    // ScaleUpSettledAt is when the previous scale-up converged (all desired
    // replicas became Ready). scaleUpCooldownSeconds is measured from this
    // time; nil until the current scale-up converges.
    // +optional
    ScaleUpSettledAt *metav1.Time `json:"scaleUpSettledAt,omitempty"`

    // LastAcceptedReplicas is the last replica target that converged (pods
    // admitted and ready) before the current target. It is used to restore
    // the workload when a later scale-up is rejected by quota admission.
    // During a scale-to-zero wake it is not updated per role; all roles are
    // updated together only when the service reaches Awake.
    // +optional
    LastAcceptedReplicas *int64 `json:"lastAcceptedReplicas,omitempty"`

    // ScaleDownSince is when the current lower-desired observation began;
    // cleared when the desired count returns to the current replicas.
    // +optional
    ScaleDownSince *metav1.Time `json:"scaleDownSince,omitempty"`
}

type MetricValue struct {
    Type       ScalingMetricType `json:"type"`
    Value      float64           `json:"value"`
    Target     float64           `json:"target"`
    ObservedAt metav1.Time       `json:"observedAt"`
}

type ScaleToZeroStatus struct {
    // State is Awake, Draining, Sleeping or Waking (present when scaleToZero
    // is configured). Draining is the sleep-intent transition: every activator
    // Pod stops admitting new requests and reports its drain epoch and
    // in-flight count before the controller commits replicas to zero.
    // +optional
    State string `json:"state,omitempty"`

    // DrainEpoch increments on each entry into Draining. The controller
    // queries every activator Pod's local drain-status endpoint for this
    // epoch and its in-flight count before committing Sleeping.
    // +optional
    DrainEpoch int64 `json:"drainEpoch,omitempty"`

    // LastActivity is the last time non-idle traffic was observed.
    // +optional
    LastActivity *metav1.Time `json:"lastActivity,omitempty"`

    // LastWakeDurationSeconds is wake trigger -> all roles Ready.
    // +optional
    LastWakeDurationSeconds *float64 `json:"lastWakeDurationSeconds,omitempty"`

    // LastFirstTokenSeconds is first held request -> first response byte
    // reported by the activator.
    // +optional
    LastFirstTokenSeconds *float64 `json:"lastFirstTokenSeconds,omitempty"`
}
```

`status.roles[].replicas` 继续回显每个 role 的有效期望副本数（effective desired），`status.roles[].readyReplicas` 为已就绪数；`status.scaling` 只保存评估明细与决策，不重复拓扑。`status.scaling` 出现表示服务配置了 `replicas` 或 `autoscaling`；普通服务的 status 形状不变。

### 5.4 校验分层

沿用 `api.md` 的 L0 / L1 / L2 分层：

| 层 | 规则 |
| --- | --- |
| L0（CRD schema） | `replicas` 值非负、map 数量上限；`autoscaling.roles` 值非负、metrics 1–4 条、类型枚举、`target > 0`；冷却/稳定窗口/空闲时长的数值范围；profile 的 `minReplicas`/`maxReplicas` 非负。 |
| L1（VAP，静态 CEL） | profile：`minReplicas` 与 `maxReplicas` 必须同时设置，`min <= max`。ISVC：`spec.replicas` 的 key 与 `spec.autoscaling.roles` 的 key 不得重叠；每个 role 的 `minReplicas <= maxReplicas`；开启 `scaleToZero` 时所有 role 策略的 `minReplicas == 0` 且 `maxReplicas >= 1`（必须允许至少 1 个 awake 副本），未开启时所有策略的 `minReplicas >= 1`。 |
| L2（controller / render，需看 profile 与目录） | role 名必须存在于解析出的 profile；显式副本与策略 min/max 必须落在 profile 边界内（`ReplicaBoundsExceeded`），未知 role 报 `InvalidReplicas` / `InvalidAutoscaling`；显式 0 副本仅当 profile 边界允许 0；开启 `scaleToZero` 时：显式 awake 副本（若设置）必须 ≥ 1，且**每个 role（包括没有自动伸缩策略的 static role）** 的 profile 边界必须同时允许睡眠 0 与至少 1 个 awake 副本（`minReplicas <= 0` 且 `maxReplicas >= 1`），且**每个 role 的有效 awake 目标必须 ≥ 1**（有显式 `spec.replicas` 时用该值；有 autoscaling 策略时唤醒目标至少为 1；否则 profile 渲染默认值必须 ≥ 1）；任何 role 的 profile 最大副本为 0（或固定为 0）按 `ScaleToZeroConflict` 拒绝；策略中的指标类型必须被解析引擎的指标映射支持（`UnsupportedMetric`）。 |

上述 L2 错误统一走现有渲染失败路径：`Rendered=False`，新增 reason：`InvalidReplicas`、`InvalidAutoscaling`、`ReplicaBoundsExceeded`、`UnsupportedMetric`、`ScaleToZeroConflict`，message 给出具体 role 与合法范围。

### 5.5 伸缩状态 Condition

新增条件类型 `ConditionScalingReady`（InferenceService）：

| status | reason | 触发 |
| --- | --- | --- |
| True | `Scaling` | 伸缩配置有效，最近一次评估已执行（扩缩、稳态或冷却中）。 |
| False | `QuotaExceeded` | 扩容前配额预检被 namespace ResourceQuota 拒绝，或 K8s 配额 admission 拒绝 Pod；message 含 namespace/project-id、维度、已用/上限、本次需求。 |
| False | `QuotaUnavailable` | 配额视图不可用/未就绪（ResourceQuota 存在但未生效或读取失败，或 project namespace 的 ResourceQuota 缺失）；fail closed，不放行扩容。 |
| False | `InsufficientCapacity` | 可调度容量预检失败；message 含 role、gpuType、所需/可用卡数或 CPU/内存。 |
| False | `MetricsUnavailable` | 配置的指标缺失、采集异常或 Prometheus 不可达；本轮不扩缩。 |
| False | `WakeFailed` | 缩容到零后的唤醒失败（预检/配额/Pod 问题/等待超时）；message 给出可读原因。 |

`ConditionScalingReady=False` 不改变 `Ready` / `Phase` 对现有副本的判定：服务现有副本仍可 Ready，只是被阻止继续扩容或处于失败/等待状态，门户与 `kubectl describe` 能看到原因。

## 6. 自动伸缩算法

### 6.1 指标与目标语义

指标按 role 维度查询，使用 ServiceMonitor 注入的 `service=<isvc>-<role>` 与 `namespace=<ns>` 标签；PD 的 prefill 与 decode 各自独立查询。查询窗口固定为滚动 2 分钟（实现中可配置常量），采样过旧或查询失败视为缺失。

| 指标 | 采集与聚合（PromQL 语义） | Target 单位 | 期望副本换算 |
| --- | --- | --- | --- |
| `QPS` | `sum(rate(<engineRequestsTotal>{namespace="<ns>",service="<isvc>-<role>"}[2m]))`；引擎指标族沿用现有映射（vLLM `vllm:request_success_total`，SGLang `sglang:num_requests_total`） | 每副本每秒请求数 | `ceil(totalQPS / target)` |
| `Concurrency` | 各引擎的 running/current requests gauge 之和（具体指标族按引擎映射表核实） | 每副本并发请求数 | `ceil(totalConcurrency / target)` |
| `QueueLength` | 各引擎的 waiting/queued requests gauge 之和（具体指标族按引擎映射表核实） | 每副本排队请求数 | `ceil(totalQueue / target)` |
| `GPUUtilization` | 该 role 的平均 GPU 利用率（%）；节点级 DCGM / mx 指标目前没有 Pod/role 归属，口径见 O3 | 每副本平均利用率（%） | `ceil(currentDesired * avgUtil / target)` |

补充规则：

- 引擎指标映射表按引擎名维护在 operator 侧（与门户共享同一份语义），包含指标族、类型（counter/gauge/histogram）和是否支持；配置了未映射的指标类型时在 L2 报 `UnsupportedMetric`，而不是运行时静默无数据。
- PD 的 router 角色默认不被 ServiceMonitor 采集（见 #629）；本设计的 PD 自动伸缩按 prefill/decode 引擎指标决策，不依赖 router 指标。若后续把 router 队列纳入决策，需依赖 #629 的多 metrics 端口能力。
- 任一已配置指标缺少样本（包括目标 Pod 不可用导致 series 消失）或 Prometheus 查询失败时，**整轮跳过该 role 的扩缩**，写 `MetricsUnavailable`，不得把缺失当成 0 触发缩容。零流量与指标缺失必须可区分（有样本且值为 0 才算零流量）。
- `scaleToZero` 的空闲判定也使用引擎指标（见 §10），指标不可用时 fail safe 不缩容。

### 6.2 评估流程

1. **暂停条件**：`status.rollout != nil`（PD 版本线变更的 Draining/Upgrading/Restoring）或线变更 drain gate 生效时，暂停自动伸缩与缩容到零；有效副本由现有 gate 决定。服务未 Ready、模板在滚动（存在 rollout）时不做缩容/扩缩决定，等待收敛。
2. **查询指标**：对配置了 `autoscaling.roles` 且不在暂停条件的 role 查询全部已配置指标（单次查询超时上限约 2s）。
3. **换算期望副本**：按 §6.1 对每个指标计算 `desired_m`；`raw = max(desired_m)`；`target = clamp(raw, minReplicas, maxReplicas)`。开启 `scaleToZero` 时，评估器在 awake 状态的下限按 `max(minReplicas, 1)` 取（缩到 0 只由空闲状态机触发，见 §10）。
4. **扩缩判定**：
   - `target > currentDesired`：只有当前 `readyReplicas >= currentDesired`、不处于上一次扩容未收敛状态（controller 发起扩容时清除 `scaleUpSettledAt`，直到目标副本全部 Ready 才记录），且（若 `scaleUpSettledAt` 非空）距该收敛时间已过 `scaleUpCooldownSeconds` 才允许扩容；否则记录 `Cooldown` 或等待 Ready 的原因，不改副本。
   - `target < currentDesired`：首次观察到更低目标时记录 `status.scaling.roles[role].scaleDownSince`；若目标回到 `>= currentDesired` 则清除；只有持续低于当前值达到 `scaleDownAfterSeconds` 才缩容。
   - `target == currentDesired`：清除 `scaleDownSince`，记录 `Steady`。
5. **扩容前检查**：需要扩容且目标大于当前值时，按本轮涉及的每个 role 的增量（新目标相对当前有效副本）计算资源占用；容量预检（§8）逐 role 按顺序检查并扣减本轮前面 role 已占用的容量，配额预检（§9，读取 namespace ResourceQuota）**按维度汇总本轮所有 role 的增量后一次检查**。任一失败：保持当前有效副本，写 condition/事件并结束本轮；不写 workload。顺序固定为：配置校验 → rollout 检查 → 指标评估 → 容量预检 → 配额预检 → apply。
6. **执行**：调用现有 apply 路径的副本更新（仅 replicas 变化，不更新 Pod 模板）；成功后更新 status、伸缩事件与 `lastScaleTime`，扩容时先清除 `scaleUpSettledAt`。副本收敛（目标副本全部 Ready）时记录 `scaleUpSettledAt`（冷却从该时刻起算）并把 `lastAcceptedReplicas` 更新为该目标；但 scale-to-zero 唤醒（`Waking`）期间不按 role 更新 `lastAcceptedReplicas`，直到整个服务进入 `Awake` 才统一更新为唤醒目标（失败按字面量 0 回退，见 §10.3）；失败则本轮报错重试；Pod 创建若被 ResourceQuota admission 以 `exceeded quota` 拒绝，按 §9.2 写 `QuotaExceeded`、恢复 `lastAcceptedReplicas` 对应目标并缩掉失败扩容创建的副本，不继续扩容。
7. **周期调度**：伸缩配置存在的服务由 controller 设置周期性 `RequeueAfter`（默认评估间隔 15s，operator 可配置）；同时继续响应 Service/Workload/ISVC 相关 watch 事件。下一次 `RequeueAfter` 取「下一次周期性评估时间（`now + 评估间隔`）」与「最近一个尚未到期的冷却/缩容窗口到期时间」的较早者，确保调度时间在将来；已到期的窗口在本轮立即评估，不重复立即 requeue。

### 6.3 决策结果与事件

每次评估把 `LastDecision`、`Message`、`ObservedMetrics` 写入 status；真正执行副本变化或被准入拒绝时写 `InferenceScalingEvent`（§7）与 Kubernetes Event：

- 扩缩成功：`trigger=Autoscale`、`outcome=Applied`、`from/to` 与 `metrics` 快照；
- 配额拒绝：`outcome=Rejected`、reason `QuotaExceeded`；
- 容量不足：`outcome=Rejected`、reason `InsufficientCapacity`；
- 指标缺失：`outcome=Skipped`、reason `MetricsUnavailable`（同一原因持续存在时去重，只在状态变化时产生新事件）。

## 7. 伸缩事件与时间线

### 7.1 `InferenceScalingEvent` CRD

namespaced，ownerRef 指向 InferenceService，controller 为唯一写入者（用户直接改 spec 引发的 `Manual` 事件也由 controller 根据 spec 变化产生）。

```yaml
apiVersion: ai.cubestack.io/v1alpha1
kind: InferenceScalingEvent
metadata:
  namespace: <isvc namespace>
  name: <generated>
  labels:
    ai.cubestack.io/inference-service: <isvc>
  ownerReferences:
    - controller: true
      kind: InferenceService
      apiVersion: ai.cubestack.io/v1alpha1
spec:
  inferenceService: <isvc>
  time: "2026-12-21T...Z"
  role: decode              # 空字符串表示服务级事件（如唤醒失败）
  fromReplicas: 2
  toReplicas: 4
  trigger: Autoscale        # Manual | Autoscale | ScaleToZero | Wake | Rollout
  reason: QueueThreshold    # 机器可读原因，如 QPSThreshold / ConcurrencyThreshold
  message: "..."            # 可读说明；拒绝时含项目/维度/已用/上限/需求或所需/可用资源
  metrics:                  # 触发时的指标快照（可空）
    - type: QueueLength
      value: 12.0
      target: 4.0
  outcome: Applied          # Applied | Rejected | Failed | Skipped
```

规则：

- 每次**实际副本变化**至少一条事件（按 role）；准入/预检拒绝、指标不可用等未变更结果的失败在状态变化或新原因出现时记录，持续相同原因去重，避免事件风暴。
- 保留与清理：每个 ISVC 默认保留最近 100 条（或 7 天，按先到者清理），由 controller 定期清理；ISVC 删除时靠 ownerRef 级联回收。
- 同步写 Kubernetes Event（`Normal`/`Warning`，reason 对应 `ScalingApplied` / `QuotaExceeded` / `InsufficientCapacity` / `MetricsUnavailable` / `WakeFailed`），方便 `kubectl describe` 排障。

### 7.2 查询与门户

- 门户新增按服务查询事件的时间线接口（namespace/name 过滤、时间倒序、分页）；返回事件字段与可读描述；权限与 ISVC 读权限一致（§11）。
- 推理服务页面新增：当前有效副本/就绪副本、当前指标值与目标、最近决策原因、扩缩时间线；缩容到零开启时显示最近冷启动耗时与唤醒耗时。
- 时间线展示的触发原因与指标快照来自事件对象；写操作的操作者与源 IP 来自 M1 审计记录（§11），不在事件对象中伪造用户身份。

## 8. 扩容前容量预检

容量预检在配额预检之前执行，只针对扩容（副本数增加/唤醒），缩容不预检。

### 8.1 可调度容量预检

按 role 计算一个副本的资源足迹：

- Pod 数：LeaderWorkerSet 为 `groupSize`；Deployment 为 1；
- 每 Pod 的资源请求取自渲染后的 Pod 模板（`podTemplate.resources` 及 `extendedResources`）：CPU、内存与全部 extended resources 请求；GPU role 的 `gpuPerPod` 映射到 role 解析出的 `gpuType` 在 GPU 目录中的 `resource`；CPU-only role（如 PD router）没有 GPU 请求，也没有 `gpuType`。
- 新副本需求 = 增量副本数 × Pod 数 × 每 Pod 请求。

候选节点与余量：

- **GPU role**（`gpuPerPod > 0` 或 Pod 请求 GPU 扩展资源）：节点满足 GPU 目录 `productLabel=<gpuType>` 的型号约束，同时满足 profile 的 `nodeSelector` / `podAntiAffinity` 与 role 的 `podTemplate.nodeSelector` 的静态要求；若 GPU role 的 `gpuType` 在目录中不能解析，按 `InsufficientCapacity` 拒绝并给出原因。
- **CPU-only role**（无 GPU 请求、无 `gpuType`，如 PD router）：不做 GPU/型号匹配，不得因缺少 `gpuType` 被拒绝；按 role 的 `nodeSelector` / affinity 等静态放置要求与 CPU/内存（及其他非 GPU extended resources）请求检查候选节点。
- 所有候选节点需 Ready、未 cordon（unschedulable 为 false）。
- 节点可用余量 = `status.allocatable` − 该节点上已有 Pod 的 requests 之和（按 Pod 资源请求语义聚合，包含 running 与尚未终止的 Pod；CPU/内存/扩展资源分别计算）。
- GPU role 的 `gpuType` 不能解析、或任意 role 的候选节点集合为空，按 `InsufficientCapacity` 拒绝并给出原因（CPU-only role 使用 CPU/内存等实际请求维度，不因无 gpuType 判断）。

判定与原因：

- 满足「候选节点总余量 ≥ 新副本需求」且「至少一个候选节点能容纳单个 Pod 的请求」才通过；这是保守的容量检查，不模拟完整调度器（anti-affinity/topology 等仍可能让 Pod Pending）。通过后若调度仍因其他原因失败，沿用现有 Pod 问题汇总机制暴露，不继续自动扩容。
- **同一轮多 role 不能复用同一份空闲容量**：扩容/唤醒涉及多个 role 时按顺序模拟占用——每检查完一个 role，就从其候选节点的可用余量中扣除该 role 本轮新增的 CPU/内存/扩展资源请求，后续 role 只能使用扣除后的余量。例如 PD 唤醒时 prefill 与 decode 各需 1 卡而只有 1 卡可调度空余，检查第二个 role 时余量已为 0，容量预检失败并整轮拒绝（不需要完整调度器模拟）。
- 预检失败时写 `ConditionScalingReady=False, reason=InsufficientCapacity`，message 包含 role、gpuType/resource、所需卡数（或 CPU/内存）、候选节点可用总数，例如：`role decode (MXC550) needs 2 cards (2 replicas × 1 group × 1 card), only 0 schedulable on matching nodes`；同时写 `InferenceScalingEvent`（`outcome=Rejected`, reason=`InsufficientCapacity`）。
- 预检读取节点与 Pod 的权限由 operator 现有 RBAC 提供（或按需补充），不引入新的写操作；预检结果不持久化，只反映本轮决策。

### 8.2 显存（VRAM）预检

当前 GPU 目录条目只有 `pattern/vendor/resource/productLabel/engines`，没有每卡显存容量；`ModelRequirements` 只有 architectures/quantization，没有模型或 role 的 VRAM 需求。因此：**本期只把可调度 GPU 容量预检作为 F1 的必做项**；显存口径预检作为扩展能力（待决 O1）——需要目录增加显存容量字段（源头在 GPU 目录维护仓库）与模型/role 的显存需求声明，再对齐 M11 的三口径 GPU 数据。在补齐数据前，不伪造显存计算。

## 9. 配额预检与保护（ResourceQuota）

### 9.1 当前配额模型

配额采用 IAM《统一身份与授权设计文档》的 Quota Allocation 模型：

- **project ↔ namespace 1:1**：每个 project 对应一个 IAM 生成的 namespace（`cs-prj-<short-id>`），namespace 带 `ai.cubestack.io/project-id` 标签。
- **事实源在 IAM DB**：org/project 额度分配、`desired` / `applied` / `used` 与单项目 rollout 状态由 IAM Quota Allocation 管理；IAM K8s 控制器把 project 额度派生为 namespace 内的 `ResourceQuota`：
  - `requests.cpu`、`requests.memory`、`requests.storage`、`requests.<resource_key>`（GPU 等扩展资源，`resource_key` 来自 `GET /v1/quota/resource-types`）；
  - `applied` 以控制器观察到 ResourceQuota UID 匹配、`status.hard` 与目标一致为准；`namespace_ready` 包含 ResourceQuota 存在且生效等条件。
- **M7 不调用 IAM API、不修改 ResourceQuota**：ISVC controller 只读本 namespace 的 `ResourceQuota` 作为运行时配额视图；ResourceQuota 由 IAM K8s 控制器维护；M7 不内置第二套配额账本。
- **本期可覆盖的算力维度**：CPU requests、内存 requests、GPU 扩展资源 requests（按 `resource_key`）、PVC 存储 requests。能力边界与缺口见 §9.4。

### 9.2 扩容前预检与最终守卫

扩容前（手动 `spec.replicas`、自动伸缩、缩容到零唤醒、新建带副本需求的服务）由 controller 做配额预检：

1. 读取 ISVC 所在 namespace 的 `ResourceQuota`：
   - **只要 namespace 存在 ResourceQuota，无论是否带 `ai.cubestack.io/project-id` 标签，都用它做预检**；要求 `status.hard` 已生效且与 `spec.hard` 一致；存在但未就绪/读取失败按 fail closed 拒绝扩容，写 `ConditionScalingReady=False, reason=QuotaUnavailable`。
   - namespace 没有 ResourceQuota 时：带 `ai.cubestack.io/project-id` 标签（project namespace）按 fail closed 拒绝，写 `QuotaUnavailable`；不带标签（存量/非 IAM 管理的 namespace）视为未配置项目配额，不限额，保持存量服务行为。
2. 计算本轮资源足迹：
   - **算力**：对扩容/唤醒涉及的每个 role，按 replicas 增量 × Pod 数（LWS 为 `groupSize`，Deployment 为 1）× 每 Pod 请求计算；请求取自渲染后的 Pod 模板的**全部 requests**：`requests.cpu`、`requests.memory` 以及所有 extended resources（GPU `gpuPerPod` 映射的 resource、`rdma/ib_shared_devices` 等任意 `podTemplate.resources.extendedResources` 请求），逐项映射到 ResourceQuota 的 `requests.<resource_key>` 维度，不能只算 CPU/内存/GPU。
   - **存储**：若本轮 provisioning 将新建 Dynamic/Static 模型 PVC，在创建 PVC 之前把将新建 PVC 的 `spec.resources.requests.storage` 汇总计入 `requests.storage`；已存在并复用的 PVC 不重复计费。存储不足同样在 PVC 创建前按 `QuotaExceeded` 拒绝，而不是落到 `PVCCreateFailed`。
3. **按维度汇总本轮所有 role/PVC 的 delta 后一次检查**（不是多个 role 各自对同一份 `used` 分别检查）：`used + sum(delta) <= limit`（`used = ResourceQuota.status.used`，`limit = status.hard` / `spec.hard`）。任一维度不足即**整轮**拒绝（例如 PD 唤醒时 prefill 与 decode 各需 1 卡而仅剩 1 卡，汇总需 2 卡，整轮拒绝且保持 Sleeping，不会先拉起一个 role）：
   - 写 `ConditionScalingReady=False, reason=QuotaExceeded`，message 含 namespace/project-id、维度、已用/上限、本次需求；
   - 写 `InferenceScalingEvent`（`outcome=Rejected`，reason `QuotaExceeded`）与 Kubernetes Event；
   - 不更新 workload，保持当前有效副本（唤醒失败保持 Sleeping），不静默排队。
4. 预检通过后按 §6.2 顺序 apply。**K8s ResourceQuota admission 是最终原子守卫**：Pod/PVC 创建时由 API server 检查 ResourceQuota，防止并发扩容超订；`status.used` 异步更新，预检读取可能滞后，最终以 admission 结果为准。
5. **并发竞态与 admission 拒绝兜底**：预检通过后，实际 Pod **或 PVC** 创建仍可能被 ResourceQuota 以 `exceeded quota` 拒绝（并发扩容/其他工作负载占用导致 `status.used` 滞后）。controller 从 Pod/ReplicaSet/LWS 失败事件、PVC 创建错误或其状态中识别 `exceeded quota` 后：
   - 写 `QuotaExceeded` condition/事件，不继续扩容；
   - Pod 创建被拒：将受影响 workload 的 `spec.replicas` 恢复到本轮扩容前的 `status.scaling.roles[role].lastAcceptedReplicas`（该 role 上一次被集群接受的目标）；唤醒失败时所有 role 恢复到字面量 0 并保持 Sleeping，避免部分 role 运行；
   - reconcile 已由失败扩容创建的额外 Pod/副本：随目标回退缩掉并等待终止，不把它们计为已接受副本；已有正常副本继续服务；
   - provisioning 创建模型 PVC 被拒：同样转 `QuotaExceeded`（不归类为 `PVCCreateFailed`），停止 provisioning、不继续创建后续资源，待配额恢复后重试；PVC 对象未创建，无需回退副本。
   本步只覆盖预检后的残余竞态；无独立预占时这是已知代价，需要更强语义时通过 §9.3 的 Reservation 接口在 M6 阶段补齐。

**本期不做独立配额预占（Reservation）**：与 IAM 文档 §7.3「不做 Reservation」一致，M7 不维护 service 级预占账本；缩容/休眠后 ResourceQuota 用量随 Pod 结束自然释放，扩容前重新预检。

### 9.3 接口留口（后续 M6 可替换）

controller 的伸缩决策只依赖以下内部抽象；当前实现是 ResourceQuota provider，后续若配额改为 CR 或 M6 提供统一准入服务，只替换 provider/admission 实现，不改 evaluator、status 与事件流程：

```go
// QuotaSnapshot is the runtime quota view of a project namespace.
type QuotaSnapshot struct {
    Namespace string
    ProjectID string            // ai.cubestack.io/project-id label（可为空：非项目 namespace）
    Ready     bool              // ResourceQuota 存在且 status.hard 已生效
    Limit     map[string]int64  // requests.cpu (millicore), requests.memory (bytes), requests.<resource_key> for all extended resources, requests.storage (bytes)
    Used      map[string]int64  // 同上；当前取 ResourceQuota.status.used
}

type QuotaRequest struct {
    Namespace string
    OwnerKey  string            // <namespace>/<isvc>（或按 M6 契约到 role 粒度）
    // Requests maps ResourceQuota-style keys to amounts: requests.cpu
    // (millicore), requests.memory (bytes), requests.<resource_key> for all
    // extended resources (GPU, RDMA, ...), requests.storage (bytes).
    Requests  map[string]int64
}

type QuotaDecision struct {
    Allowed                 bool
    Project                 string // namespace/project-id（或后续 M6 返回的项目名）
    Dimension               string // requests.cpu / requests.memory / requests.<resource_key> ...
    Used, Limit, Requested  int64
    Message                 string
}

// QuotaProvider reads the namespace's runtime quota view.
// Current implementation: reads the namespace ResourceQuota via the K8s client.
// Future: may read an M6 quota CR or a cached admission service view.
type QuotaProvider interface {
    Snapshot(ctx context.Context, namespace string) (QuotaSnapshot, error)
}

// Optional reservation hook for M6 (no-op in the ResourceQuota phase).
// When M6 provides a quota CR/admission service, implement this and call it
// before apply; Release/reconcile on scale-down/rollback/role removal.
type QuotaReservation interface {
    // Reserve must treat the request for one scale-up/wake round atomically:
    // callers pass the aggregate requirements of all roles in the round.
    Reserve(ctx context.Context, req QuotaRequest) (QuotaDecision, error)
    Release(ctx context.Context, ownerKey string) error
}
```

- **当前路径**：`QuotaProvider.Snapshot` + 纯函数 `CheckQuota(snapshot, aggregateDelta)`；本轮所有 role/PVC 的 delta 按维度汇总后再传入（§9.2 步骤 3），不能逐 role 各自使用同一份 `Used` 分别通过；不装配 `QuotaReservation`（nil 表示不预占，依赖 ResourceQuota admission 最终守卫）。
- **后续 M6 就绪**：实现 `QuotaProvider`（读 M6 配额 CR/服务）与可选的 `QuotaReservation`（预占/释放、幂等对账），在 controller 装配处注入即可；evaluator、status/condition、事件与门户契约保持不变。接口变动只在内部装配层，不改变 ISVC API。
- operator 关键路径不依赖 IAM HTTP API 可达性；需要项目展示名时由门户/事件展示层解析，或由 provider 返回。

### 9.4 维度边界与缺口

- **已覆盖**：`requests.cpu`、`requests.memory`、`requests.storage`（仅 namespace 内 PVC requests）、`requests.<resource_key>`（GPU 等扩展资源）。
- **不覆盖 / 需后续确认**：
  - 「并发请求数」配额维度（IAM 当前配额模型也无此项）：需要网关/CubeRouter 限流与指标计量，并与 M7 `Concurrency` 指标口径对齐（O2）；
  - 存储的数据用量（S3/对象存储/数据空间，超出 PVC requests）：属于 M3/M6 范围（O8）；
  - GPU 按型号区分：ResourceQuota 以 `resource_key` 区分；若多个 GPU 型号共用同一扩展资源名，原生 ResourceQuota 无法分型号计量，需要 `quota_resource_types`/设备资源设计配合（O8）；
  - 弹性配额/保底额度/共享池借用、申请审批：IAM 当前模型未包含（规划文档 M6 F2/F5/F6 的差异项，O8）；
  - 多 namespace 项目：本设计按 IAM 文档采用 project↔namespace 1:1；若未来改为多 namespace，`QuotaProvider` 需聚合多个 namespace 的配额视图（接口保留扩展空间）。
- M7 不校验 org 级额度（`org_quota_limits`），由 IAM Quota Allocation 在 project 配额变更时校验；M7 只读取已经下发到 namespace 的 applied/used 视图。

## 10. 缩容到零与冷启动

### 10.1 适用性

- 服务级开关 `spec.autoscaling.scaleToZero.enabled`，**默认关闭**；关闭时行为与现有服务完全一致，不创建 activator，不改变 endpoint。
- 只在 profile 边界允许 0 时才能开启：开启时每个 role（包括没有自动伸缩策略的 static role）的 profile 边界必须同时允许睡眠 0 与至少 1 个 awake 副本（`minReplicas <= 0` 且 `maxReplicas >= 1`），且每个 role 的**有效 awake 目标**必须 ≥ 1（有显式 `spec.replicas` 时用该值；有 autoscaling 策略时唤醒目标至少为 1；否则 profile 渲染默认值必须 ≥ 1，若显式副本/自动策略覆盖了默认 0 则允许）；任何 role 的自动伸缩策略 `minReplicas` 必须为 0 且 `maxReplicas >= 1`；显式 awake 副本必须 ≥ 1。违反（包括 role 的 profile 最大副本为 0 或无策略 static role 的有效 awake 目标为 0）按 `ScaleToZeroConflict` 拒绝。
- 冷启动缓慢（例如 10 分钟）的服务：同步首请求需要等待整段启动，受客户端/网关超时与交互体验限制。设计不承诺所有服务都能在「可接受时间」返回首 token：
  - 门户必须展示该服务的实测冷启动/唤醒耗时与「开启后首个请求会等待」的提示；
  - 平台可配置可接受阈值（O4），超过阈值的服务不得默认开启/应强提示，慢启动服务默认不建议开启；验收只对达标服务要求「可接受时间内首 token」；
  - 若产品要求支持 10 分钟级冷启动的按需拉起，需要另立异步排队/结果轮询或定时预唤醒需求，不在本设计范围。

（规划文档 F4 正文写「空闲后可缩到 1」，本设计按 Epic/D10 的「缩到 0」为准；首请求唤醒后回到 ≥1 的 awake 目标。）

### 10.2 端点与 activator

为保持 `gateway.md` 的目录路由和 `status.endpoint.internal` 语义，同时不破坏引擎指标采集：

- **原有 role Service 不变**：`<isvc>-<role>` 继续选择该 role 的 leader Pod，供 ServiceMonitor 采集引擎 `/metrics`，也供 PD router/内部组件访问 prefill/decode；`ServiceMonitor` 的选择器排除 activator Service。
- **新增 activator Service**：`<isvc>-<endpointRole>-wake`，选择 activator Pod；仅当 `scaleToZero.enabled` 时存在。
- **入口重定向**：开启缩容到零时，网关 `Backend` 的 FQDN 与 `status.endpoint.internal`（以及 `status.endpoint.public` 的对外入口）指向 `<isvc>-<endpointRole>-wake.<ns>.svc:<port>`；关闭时指回原 role Service。PD 的 endpoint role 是 router，因此 activator 在 router 前持有请求；prefill/decode 的 Service 不变。
- **activator**：operator 管理的小型 CPU-only Deployment（默认 1 副本，可配置），不请求 GPU；它：
  1. 收到请求时若服务处于 Sleeping 或 Draining：保持请求（支持 SSE/流式转发与客户端断开），通过 ISVC annotation `ai.cubestack.io/wake-requested-at` 幂等触发唤醒（Draining 时同时取消休眠）；并发首请求只触发一次唤醒。
  2. 每次放行前以**实时/非缓存读取**（direct GET，或带 resourceVersion 的强一致读取）确认 ISVC 状态：只有 `status.scaling.scaleToZero.state == Awake` 且 `Ready=True`、不处于 `status.rollout` 时才把请求转发到原 endpoint role Service；不得仅凭可能过期的本地 watch cache 放行（watch 仅用于尽快感知唤醒/休眠状态）。`Waking` 时所有并发请求一起等待并保持请求；`Draining`/`Sleeping` 时停止转发新请求（保持请求并触发 `wake-requested-at` 取消休眠）；休眠态即使 Ready 也没有后端 Endpoints，不能仅凭 Ready 放行。
  3. 唤醒失败（预检/配额拒绝、Pod 问题、等待失败）时返回可读的 503/JSON 原因，不无限静默挂起；由 controller 清除失败原因并回到 Sleeping（可被后续请求重试）。
  4. 记录「首个保持请求到达 → 首字节返回」耗时（TTFB），写入 ISVC annotation `ai.cubestack.io/last-first-token-seconds`，由 controller 转入 status 与事件（冷启动度量）。
  5. 在 `Draining` 期间停止放行新请求、等待自身在途请求完成，并在 Pod IP 上暴露本地只读状态端点（如 `GET /scale-drain-status?epoch=<drainEpoch>`，返回该 Pod 的 `{podUID, epoch, inflight}`）。**controller 直接对每个可能接到流量的 activator Pod 的 Pod IP/状态端口发起查询**（不经过 Service），校验返回的 `podUID` 与所查询 Pod 的 UID 一致、`epoch` 等于当前 `status.scaling.scaleToZero.drainEpoch`、`inflight == 0`。上报绑定到被查询的 Pod 本身，不依赖共享 annotation 键，因此一个 activator Pod 无法代替/伪造另一个 Pod 的确认。查询失败、超时、UID/epoch 不匹配或 `inflight > 0` 均视为未完成；无法列出 activator Pod 时 fail safe 不提交休眠（见 §10.3）。
- activator 的 SA/RBAC 由 operator 按 ISVC 管理（沿用 `pd-multireplica.md` §5.3 的 managed RBAC 约定）：资源级 RBAC 仅授予所属 ISVC 的 get/watch 与 patch（以及读取后端端点/ISVC 状态所需的只读权限）。**Kubernetes RBAC 不能限制 patch 的字段范围**，因此同时由 operator 下发 ValidatingAdmissionPolicy（VAP，随 `config/vap` 生成并同步到 Helm chart）：对匹配 activator ServiceAccount 的 ISVC 修改只允许新增/修改白名单 annotations（`ai.cubestack.io/wake-requested-at`、`ai.cubestack.io/last-first-token-seconds`），拒绝任何 `spec` 变更、labels/finalizers/ownerReferences/其他 annotations 的修改；status 子资源另由 RBAC 禁止。VAP 与 operator 配置同步生成（见 `operator/AGENTS.md`），不授予通用 RBAC。休眠确认不复用 ISVC annotation，避免共享写入/伪造问题。

### 10.3 状态机与空闲判定

服务级状态机（`status.scaling.scaleToZero.state`）：`Awake` → `Draining` → `Sleeping` → `Waking` → `Awake`；`Draining` 期间收到新请求可取消休眠回到 `Awake`（或继续 `Waking`）。

- **进入休眠（Awake → Draining → Sleeping）**：满足全部条件才启动休眠，并最终把全部 role 的 effective replicas 置 0：
  - `scaleToZero.enabled`、服务所有 role Ready、`status.rollout == nil`；
  - 没有进行中的唤醒/扩缩；
  - 引擎指标显示 QPS、并发、队列长度持续为 0 达到 `idleSeconds`（有样本且为 0；指标缺失/Prometheus 不可达时不判定空闲，不缩容）；
  - 不存在 `minReplicas > 0` 的策略（由配置校验保证）。
  - 满足条件后 controller 递增 `status.scaling.scaleToZero.drainEpoch` 并置 `state=Draining`（休眠意图）：所有 activator Pod 观察后停止转发新请求（新请求被保持并触发 `wake-requested-at` 取消休眠），等待各自在途请求完成，并通过本地 drain-status 端点返回 `{podUID, epoch, inflight}`；
  - **休眠提交前置条件**（controller 记录本次检查时 ISVC、activator Deployment、activator Service/EndpointSlice 的 `resourceVersion`）：
    - activator Deployment 处于稳定状态（observedGeneration 已收敛，无滚动中/新创建未 Ready/终止中的 Pod，desired/updated/ready 副本一致）；
    - 当前 activator Service 的 EndpointSlice（含 terminating 端点）以及 Deployment 期望的每个 activator Pod 都经 Pod IP 直连查询确认：返回的 `podUID` 与所查询 Pod 一致、`epoch` 等于本次 `drainEpoch`、且 `inflight == 0`（旧 epoch/查询失败/超时视为未完成）；
    - 没有被新请求取消休眠（`wake-requested-at`），没有进行中的 rollout/扩缩。
  - **提交原子性**：controller 以上述观察到的 ISVC `resourceVersion` 乐观锁写入 `state=Sleeping`（先关闭放行门）；若写入冲突，或 activator Deployment / EndpointSlice 的 `resourceVersion` 与检查时不一致（例如有新 activator Pod 加入或发生滚动），则**取消提交**，不缩容，回到 `Awake` 重新评估。`state=Sleeping` 写成功后才把全部 role 缩到 0（收敛到 0 时 `lastAcceptedReplicas` 记为 0）；缩 0 失败下轮重试，期间新请求仍被 activator 保持/唤醒。
  - 仍有任一 activator Pod 未确认、查询失败或 `inflight > 0` 时保持 `Draining` 等待；activator Pod 集合变化/滚动、新请求到达时取消本次休眠回到 `Awake`/`Waking`（待稳定后再重新评估），不缩容；activator 不可用、无法列出 activator Pod 或本地状态端点不可达时 fail safe 不提交休眠，保持 `Awake`（不冒请求打到已删除后端的风险）。
  - 在途请求完成前不会缩 0；客户端断开的请求按完成/取消从在途计数移除。
- **休眠期间**：所有 role 副本为 0，Pod 结束后 ResourceQuota 用量自然回落（§9 无独立预占）；写 `ScaleToZero` 事件；activator 仍 Ready 以接收首请求。Kubernetes Event/状态可见。
- **唤醒（Sleeping → Waking → Awake）**：首个请求触发后，controller：
  - 依据 awake 目标计算各 role 副本：显式 `spec.replicas`（若有）或 profile 默认值，均 clamp 到 profile 边界和策略 max；被 autoscaling 管理的 role 取 `max(1, 策略 min)`（实际唤醒目标至少 1，随后按指标评估继续扩缩）；
  - 依次执行容量预检（§8）与配额预检（§9，按本轮全部 role 的 delta 汇总检查）；失败则保持 Sleeping，所有 role 目标恢复为**字面量 0**（不读取可能已被部分收敛 role 更新的 `lastAcceptedReplicas`），不出现部分角色运行，写 `WakeFailed`/`QuotaExceeded`/`InsufficientCapacity` condition 与事件；activator 返回可读错误；
  - 通过后走现有 apply/依赖就绪门禁依次创建/拉起全部 role；等 ISVC `Ready=True` 后标记 `Awake`（此时才把所有 role 的 `lastAcceptedReplicas` 更新为唤醒目标），activator 开始转发；
  - 记录 `lastWakeDurationSeconds`（唤醒触发 → Ready）与 `lastFirstTokenSeconds`（activator 报告的首字节耗时）；写 `Wake` 事件。
- **与版本线变更互斥**：`status.rollout != nil` 时不休眠、不唤醒（唤醒请求按停流窗口返回 503，符合 `pd-multireplica.md` §7.1 的 Drain 语义）；线变更结束且条件满足后恢复空闲计时。
- **请求取消/失败**：客户端断开不阻塞其他请求；唤醒已触发则继续完成（或按 idle 判定重新休眠），不出现部分角色单独为零的中间态放量。

### 10.4 冷启动度量与展示

- `lastWakeDurationSeconds`：controller 记录，反映调度+拉镜像+加载模型到全部 Ready 的控制面耗时。
- `lastFirstTokenSeconds`：activator 记录首请求等待到首字节的时间，更接近用户感知；非流式响应的首字节可能晚于真正首 token，验收测试同时用客户端/网关实测首 token 数值记录。
- 门户服务详情展示最近值、历史事件（时间线中 Wake 事件带 metrics/耗时）与开启前的提示；超过产品阈值时阻止或强提示（O4）。

## 11. 权限与审计

- **读/写授权**：M7 的所有门户接口（伸缩配置 PATCH、事件时间线查询、缩容到零开关）都必须经过 M1 IAM 的 `authorize`/成员校验（Feature #540、Epic #543）；非项目成员读取/修改一律拒绝；无权限统一 404/403 遵循 IAM 契约且不泄露资源是否存在。前端隐藏按钮不是授权依据；直接操作 K8s CR 的路径由 Kubernetes RBAC 保护。
- **审计**：用户发起的写操作（修改 `spec.replicas` / `autoscaling` / `scaleToZero`、切换开关）由 Portal BFF 通过 M1 审计链路记录：谁、何时、源 IP、对什么（namespace/name/字段变化）、结果；审计失败不应静默成功（按 IAM 契约处理）。operator 自动伸缩/缩容到零的副本变化由 `InferenceScalingEvent` 记录，来源为系统（`trigger=Autoscale/ScaleToZero/Wake`），不是伪造的人类操作者；人工通过 kubectl 修改 CR 时事件记为 `trigger=Manual`，其身份归属由 Kubernetes 审计/运维记录提供。
- **事件可见性**：伸缩事件与 ISVC 采用相同项目成员读权限；门户查询接口必须过滤/拒绝非成员；事件对象本身是对集群内 CRD 的读取，依赖 K8s RBAC 与 BFF 授权双重约束。
- 权限/审计的验收依赖 M1 落地（#540/#543/#545）；M7 接口按契约预留并在验收前完成联调，不自行建立第二套账户/角色体系。

## 12. 失败模式

| 现象 | 原因 | 可见性 / 处理 |
| --- | --- | --- |
| 副本不变，出现 MetricsUnavailable | Prometheus 不可达、指标族未采到、样本过期 | `ConditionScalingReady=False` + Warning Event + 事件 `Skipped`；本轮不扩缩，不把缺失当 0 |
| 扩容被拦住，提示项目配额不足 | namespace ResourceQuota 预检拒绝（used + delta > hard） | `QuotaExceeded` condition/事件含 namespace/project-id、维度、已用/上限、本次需求；有效副本不变，不静默排队 |
| 预检通过但并发扩容实际创建 Pod 被拒 | K8s ResourceQuota admission 返回 `exceeded quota` | 识别并写 `QuotaExceeded`；workload 目标恢复到 `lastAcceptedReplicas` 并缩掉失败扩容创建的副本；已有副本继续服务，不继续扩容 |
| 扩容被拦住，提示容量不足 | 预检无足够 GPU/CPU/内存余量或节点不匹配 | `InsufficientCapacity` message 含所需/可用；不更新 workload |
| 配额视图不可用/未就绪 | ResourceQuota 存在但未生效/读取失败，或 project namespace 的 ResourceQuota 缺失 | fail closed，`QuotaUnavailable`，不放行扩容，重试后恢复 |
| provisioning 创建模型 PVC 被配额拒绝 | PVC 创建返回 `exceeded quota` | 识别并转 `QuotaExceeded`（不归为 `PVCCreateFailed`），停止 provisioning，配额恢复后重试 |
| 扩容后 Pod 一直 Pending | 预检通过但调度/拓扑/其他约束失败 | 沿用现有 Pod 问题汇总与 `Progressing`；不继续自动扩容；按原因修正后继续 |
| 缩容到零后首请求失败/无限等待 | 唤醒被拒、启动失败、Pod 问题 | activator 返回可读 503；`WakeFailed` condition/事件；保持/回到 Sleeping；不放量错误版本 |
| 缩容到零永不休息 | 指标缺失、有在途请求、rollout 进行中、空闲未满 | 按条件暂停休眠；门户显示最后活跃时间与原因；不误缩容 |
| 缩容到零与最小副本冲突、profile 未授权 0 | 配置错误 | `Rendered=False` + `ScaleToZeroConflict`，不改现有负载 |
| 扩容与版本线变更同时发生 | `status.rollout` 进行中 | 自动伸缩/缩零暂停；drain gate 保持 endpoint 0；版本线完成后再评估 |

## 13. 测试与验收

单元测试（Go）/ 组件测试 / 真实集群验证：

- **API 与校验**：CRD schema、VAP 静态规则、L2 解析（未知 role、边界越界、指标不支持、scaleToZero 冲突）；profile 边界声明/继承/默认固定规则。
- **副本 reconcile**：标准模式、PD 模式 prefill/decode 独立显式副本；纯副本变化不触发滚动；override 与显式字段优先级；`status.roles[].replicas` 回显。
- **容量预检**：节点上已有 Pod 请求计数、GPU role 型号匹配、CPU-only role（无 `gpuType`）通过 CPU/内存与放置检查而不被 GPU 规则误拒、同一轮多 role 按顺序扣减共享空闲容量（PD prefill/decode 共用 1 卡时整轮拒绝）、CPU/内存不足、LWS groupSize 乘数、成功/失败分支与可读文案。
- **自动伸缩 evaluator**：各指标公式、max-of-desired 组合、min/max 钳制、冷却从上次扩容收敛（`scaleUpSettledAt`）起算、缩容稳定窗口、新副本未就绪暂停、下一次评估调度时间在将来、指标缺失/Prometheus 失败降级、PD 按角色独立决策、与 `status.rollout` 互斥。
- **缩容到零**：空闲判定（含在途请求/指标缺失边界）、Awake/Draining/Sleeping/Waking 状态机（含 Draining 期间新请求取消休眠、任一 activator Pod 本地状态端点未确认/UID 或 epoch 不匹配/inflight 未清零/activator 滚动中不缩 0、ISVC 或 activator Deployment/EndpointSlice resourceVersion 变化时取消提交、多副本 activator 各自直连查询校验、端点不可达 fail safe）、并发首请求只触发一次唤醒、开关关闭回归、冲突校验（有效 awake 目标规则、profile max=0/static role 不允许 awake 1）、冷启动计时（fake clock）、唤醒失败返回与恢复、唤醒期间不按 role 更新 `lastAcceptedReplicas` 且失败按字面量 0 回退；activator VAP 白名单字段校验测试。
- **事件与配额**：事件记录完整性、去重与保留清理、ownerRef 级联；QuotaProvider 抽象与 ResourceQuota 实现（无标签但存在 ResourceQuota 也生效、`spec.hard`/`status.used` 读取、全部 extended resources 与新建 PVC storage 维度映射、未就绪/缺失 fail closed）、按维度汇总本轮多 role delta（含 PD 唤醒整轮拒绝）、配额通过/拒绝分支、并发扩容 admission 竞态兜底（Pod 与 PVC `exceeded quota` 均转 `QuotaExceeded`；恢复 `lastAcceptedReplicas` 并缩掉失败扩容副本；PVC 不归 `PVCCreateFailed`）、提示文案与 i18n；留口验证：用 fake `QuotaReservation` 验证后续 M6 预占/释放路径可插入而不改 evaluator。
- **权限与审计**：Portal 路由非成员拒绝（读/写/事件）、错误形状不泄露资源、审计记录字段完整（依赖 M1 契约）。
- **真实集群验证**：用可控冷启动的中小模型跑「压测扩副本 → 停止回落」与「空闲缩 0 → 首请求拉起 → 首 token」并记录实测数值；PD 服务验证 prefill/decode 独立伸缩与 decode 扩容预检；配额不足阻断验证（ResourceQuota 预检拒绝）；10min 冷启动大模型记录实测值作为不推荐开启/非承诺场景的依据；与 M1 集成后跑通越权拒绝；若 M6 后续提供配额 CR/准入服务，再补预占/释放集成验证。
- **压测脚本**：提供可重复的负载生成与观测脚本，输出压测时副本曲线、回落时间、冷却窗口行为与首 token 实测值。

## 14. 待决问题

| # | 问题 | 影响 / 需要谁确认 |
| --- | --- | --- |
| O1 | 显存（VRAM）预检的数据模型：GPU 目录增加每卡显存容量（源在 GPU 目录仓库）、模型/role 的显存需求字段由谁声明；与 M11 三口径 GPU 数据对齐。 | 是否本期扩展；需要目录维护方/M11 owner 确认。 |
| O2 | 「并发请求数」配额维度与 M7 `Concurrency` 指标是否共用计量源；IAM Quota Allocation 当前未包含该维度。 | 与 M6 #491/#492 及 IAM 配额 owner 对齐。 |
| O3 | GPU 利用率口径：节点级 DCGM / mx 指标如何归属到 role/Pod；M11 的三口径数据何时可用；是否需要 #629 的 router/多端口 metrics。 | 决定 `GPUUtilization` 指标何时可启用；MVP 可先支持引擎 QPS/并发/队列。 |
| O4 | 缩容到零的「可接受首 token 时间」阈值与资质策略：是否按实测冷启动设服务级门槛/管理员确认；规划文档 F4「缩到 1」是否为笔误。 | 产品确认；慢启动（10min 级）服务的开启指引与验收范围。 |
| O5 | M6 后续配额 CR/准入服务（及可选 Reservation）的契约与接入排期；当前先按 IAM 文档用 namespace ResourceQuota 只读预检 + K8s admission 最终守卫，接口见 §9.3。 | 待 M6 #492 明确；M7 内部保留 `QuotaProvider` / `QuotaReservation` 留口；M1 权限/审计按 #540/#543/#545。 |
| O6 | operator 连接 Prometheus 的地址发现与配置（新增 flag + Helm values，或经 Perses 代理）；集群未安装 Prometheus / ServiceMonitor CRD 时的降级展示。 | 实施前与 installer/helm 对齐。 |
| O7 | `InferenceScalingEvent` 保留条数/天数与门户分页上限；是否需要跨服务聚合视图。 | 实施时可按默认（100 条 / 7 天）先落地并留配置。 |
| O8 | IAM 配额模型与 ResourceQuota 能力的差异项：GPU 按型号粒度（`resource_key` 是否能区分型号）、存储数据用量/S3、并发请求数、弹性配额/借用、多 namespace 项目是否纳入后续 M6。 | 需 IAM/M6 owner 确认范围；当前 M7 只覆盖 ResourceQuota 可表达的 CPU/内存/GPU resource_key/PVC 存储。 |
