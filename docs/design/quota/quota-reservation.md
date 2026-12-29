# 配额预占（Reservation）与 ProjectQuota / QuotaReservation CRD 设计（M6 后续版本）

关联：

- Epic：`suanova/cubestack#490`（M6 配额与准入）；Story：#688（配额预占（Reservation）与 `ProjectQuota` / `QuotaReservation` CRD）
- v1 主设计：[`quota-admission.md`](quota-admission.md)（无独立 Reservation；使用无状态预检 + `ResourceQuota` 最终原子守卫）
- M7 消费方：`docs/design/isvc/scaling.md`（[PR #671](https://github.com/suanova/cubestack/pull/671)，§9.3 `QuotaProvider` / `QuotaReservation` 接口留口，§9.2 预算/回退语义）
- 相关契约：IAM《统一身份与授权设计文档》§7 Quota Allocation / §A.3.5；M1 IAM（#540、Portal 授权 #543、迁移与契约 #545）

本文设计 M6 后续版本的配额预占：用 `ProjectQuota`（只读投影）与 `QuotaReservation`（预占申请）两个 CRD，让 operator/控制器**运行时不调用 IAM HTTP API**，通过 K8s 对象完成配额视图读取与预占/释放；IAM DB 仍是唯一事实源与仲裁账本，`ResourceQuota` 仍是 K8s 资源维度的最终原子守卫。v1 不实现本文内容。

## 1. 目标与非目标

目标：

1. **运行时与 IAM HTTP API 解耦**：operator 只 watch/读写 K8s 对象；不依赖 IAM HTTP API 地址、网络策略或同步请求延迟。
2. **预占语义完整**：按 owner/轮次聚合的原子预占（`used + 未消耗预占 + 本次需求 ≤ effective_limit`）、幂等、TTL/续租/过期、失败/缩容/休眠释放、与 `ResourceQuota.status.used` 对账、防重复计数。
3. **保持唯一事实源**：IAM DB 保留配额配置、额度分配与预占账本；`ProjectQuota` 是投影，`QuotaReservation` 是申请通道；IAM 控制器是唯一仲裁者。
4. **与 M7 接口契约兼容**：通过 #671 §9.3 的 `QuotaProvider` / `QuotaReservation` 接入，不修改 ISVC API、evaluator、status/condition 与事件流程。
5. **可升级、可回滚**：从 v1「无 Reservation + ResourceQuota 预检」平滑切换到 CRD 预占，不需要迁移历史账本。

非目标：

- v1 的配额模型、准入预检、看板、告警与审批实现（见 [`quota-admission.md`](quota-admission.md)）。
- 把配额事实源迁移到 K8s CRD；不引入第二套配额账本。
- 用 CRD 替代 namespace `ResourceQuota` 的 K8s admission 能力。
- 并发请求数等网关/CubeRouter 执行点的 enforcement 实现（Reservation 可为其提供准入记账，但执行点仍在 CubeRouter）；M3 数据空间的实际写入仍由每 PVC 的 CephFS subvolume quota 约束（超限时文件系统报 `EDQUOT`/`ENOSPC`，数据空间文件服务路径映射为 `507 DATA_SPACE_FULL`，见 PR #683），不作为项目配额维度。
- IAM HTTP API 形式的 Reservation（本方案明确不依赖它；如未来改走 HTTP，仅替换传输适配器）。
- Phase 3 的队列、优先级与抢占；跨集群配额。

## 2. 典型使用场景（Use Cases）

### UC1 M7 decode 自动扩容前预占

- **前置**：ISVC `llm` 的 decode 当前 1 副本，策略要求扩到 3；profile 已确定每副本 1 张 `nvidia.com/gpu`，本轮 delta 为 `requests.nvidia.com/gpu: 2` 等维度。
- **操作**：controller 先读 `ProjectQuota` 做快速预检（不调 IAM API），汇总本轮全部 role/PVC 的 delta 后创建一个 `QuotaReservation`（`ownerKey=<isvc-uid>/scaleup-0001`、幂等键、TTL、聚合 `requests`）。
- **行为**：IAM 控制器 watch 到申请，在 IAM DB 事务中校验 `used + 未消耗预占 + 本次需求 ≤ effective_limit`，写入预占账本并回写 `status.phase=Approved` 与 `reservationID`/`expiresAt`；controller 观察到 Approved 后 apply workload（复用现有 Scaling 路径），Pod 创建时 `ResourceQuota` admission 作为最终原子守卫；扩容收敛/被接受后 controller 删除预占对象（或按约定释放），`used` 由 `ResourceQuota.status.used` 回写并正常反映。
- **失败时**：任一维度不足 → 整轮 `Rejected`，controller 写 `ConditionScalingReady=False, reason=QuotaExceeded` 与 `InferenceScalingEvent(outcome=Rejected)`，保持当前副本，不静默排队；admission 拒绝按 M7 既有回退逻辑处理并释放预占（见 UC5）。

### UC2 PD 多角色唤醒的整轮原子预占

- **前置**：PD 服务处于 Sleeping；首个请求触发唤醒，需要同时拉起 `prefill`、`decode`、`router` 以及新建模型 PVC；按维度汇总后需要 GPU 2 卡、CPU/内存/存储各若干。
- **行为**：controller 把全部 role 与新建 PVC 的 delta 汇总成一个 `QuotaReservation` 提交（不是逐 role 各自预占）；IAM 控制器一次校验所有维度：任一维度不足则整轮 `Rejected`，服务保持 Sleeping，不会先拉起部分 role；全部通过则 `Approved`，controller 按 M7 唤醒顺序 apply，全部 Ready 后进入 Awake。
- **失败时**：唤醒中途失败或超时，controller 删除/释放预占并恢复所有 role 到字面量 0（保持 Sleeping）；不会留下半组运行副本或泄漏预占。

### UC3 TTL/过期、controller 崩溃与幂等重试

- **行为**：controller 创建 `QuotaReservation` 后崩溃重启。IAM 控制器在 `expiresAt` 到期（或 controller 重试时显式释放）后把预占置为 `Revoking` 并进入栅栏（保留账本占用，不给其他预占）；栅栏满足且无待确认 handoff 后转 `Expired` 释放，不长期阻塞其他项目；若 controller 已 apply workload 或观察到归属资源，则保持占用直到用量 handoff 确认（或 controller 恢复后回滚/确认，见 §3.4）。controller 重启后使用同一 `ownerKey` + `idempotencyKey` 重试：若原预占仍有效则拿回同一 `reservationID` 与状态（不重复扣减）；若已撤销/过期则重新创建新的一轮。重复创建不会产生多份预占。

### UC4 `ProjectQuota` 陈旧 / IAM 控制器不可用（fail closed）

- **前置**：`ProjectQuota` 缺失、`Ready=False`、`observedGeneration` 落后于对象 `metadata.generation`、`lastSyncedAt` 超过陈旧阈值或 IAM 控制器不可达。
- **行为**：controller 的 `QuotaProvider.Snapshot` 返回 not-ready；扩容/唤醒不执行，写 `ConditionScalingReady=False, reason=QuotaUnavailable`（不是 `QuotaExceeded`），现有副本继续服务，不静默放行、不静默排队。IAM 控制器恢复后更新 `ProjectQuota`，controller 下一次评估重新预检/预占。`QuotaReservation` 处于 Pending 超时同样按 `QuotaUnavailable` 失败并释放/过期清理。

### UC5 预占通过后 admission 竞态拒绝

- **前置**：预占已 Approved，但并发期间其他工作负载/Pod 使 `ResourceQuota.status.used` 上升；controller apply 扩容后，Pod 创建被 K8s `exceeded quota` 拒绝。
- **行为**：`ResourceQuota` admission 仍阻止实际超订；controller 识别 `exceeded quota`，写 `QuotaExceeded` 条件/事件与可读原因，恢复 `spec.replicas` 到 `status.scaling.roles[role].lastAcceptedReplicas`（唤醒失败恢复到 0 并保持 Sleeping），收掉失败扩容产生的多余副本；删除/释放对应 `QuotaReservation`。已有正常副本继续服务。

### UC6 非 `ResourceQuota` 维度（扩展场景）

- **前置**：项目对 `concurrency`（或型号级 GPU）设置额度并启用预占准入。
- **行为**：`QuotaReservation` 携带这些扩展维度；IAM 控制器仍按 IAM DB 账本仲裁，扣减/释放预占；实际执行点分别在 CubeRouter 限流（或型号级 GPU 执行点）读取 IAM 账本/用量并执行拒绝。**边界**：这些维度没有 K8s `ResourceQuota` 原子守卫，Reservation 账本是准入层唯一并发记账；若用量上报不可用，不能声称硬约束成立（见 §7 待决问题）。M3 数据空间的实际数据用量（CSI/Ceph 观测）不属于项目配额维度，仍由每 PVC 的 CephFS quota 约束。

## 3. 总体设计与决定

### 3.1 分层与职责

| 层 | 对象 | 职责 |
| --- | --- | --- |
| 消费方 | operator（M7、DE、VM、训练等控制器） | 读 `ProjectQuota` 做预检；按 owner/轮次创建 `QuotaReservation`；等待 Approved/Rejected/Revoking/Expired；apply workload（apply 前实时校验预占）；提交 handoff 确认；失败/缩容/休眠时释放；不写 status、不直接访问 IAM HTTP API。 |
| 投影 CRD | `ProjectQuota`（namespace 级，只读投影） | 由 IAM 控制器从 IAM DB 维护；暴露完整配额视图（维度、已生效上限、used、保底/弹性/借用、版本、条件）供 controller 读取。 |
| 申请 CRD | `QuotaReservation`（namespace 级，短生命周期） | 由 controller 创建；spec 表达 ownerKey、幂等键、TTL 与按维度聚合的 requests；status 由 IAM 控制器写入 phase/decision/expiresAt。 |
| 仲裁者 | IAM K8s Controller + IAM DB Quota 模块 | 唯一写 status 与预占账本；串行化跨项目/组织/共享池的预占与释放；按版本/UID/observedGeneration 同步 `ProjectQuota`；处理 TTL/过期、崩溃恢复、对账与审计。 |
| 最终守卫 | namespace `ResourceQuota` + K8s admission | K8s 资源维度（Pod/PVC）的最终原子约束，继续由 IAM 控制器派生；预占不替代它。 |
| 外部系统 | CubeRouter / M5 / M11（M3 负责数据空间 PVC 与用量观测） | 非 K8s 维度用量与执行点、告警与用量账本；存储实际写入由 M3/CephFS quota 约束。 |

### 3.2 已确认的决定

| # | 决定 |
| --- | --- |
| D1 | **两个 CRD 是传输与投影，不是事实源。** IAM DB 继续保存配额分配与预占账本；`ProjectQuota` 由 IAM 控制器从 DB 发布，`QuotaReservation` 由 IAM 控制器在 DB 事务中仲裁后回写状态。**为什么不用 CRD 做事实源**：org 级跨项目不变量、共享池与 `committed` 公式需要单一串行仲裁；etcd 不提供跨对象事务，operator 直接改 CR 会形成双写与竞态；现有 IAM 的 rollout/operations/audit 都在 DB 边界内。**为什么还要 CRD**：operator 不依赖 IAM HTTP API 可达性，K8s watch/cache/ownerRef 与声明式对象更适合 controller 模式，并避免把传输错误/HTTP 状态泄漏到 ISVC API。 |
| D2 | **拆成两个 CRD：`ProjectQuota` 与 `QuotaReservation`，生命周期不同。** `ProjectQuota` 每项目一个、长期存在、只读投影；`QuotaReservation` 每次扩容/唤醒/创建一轮一个、短生命周期、可 GC。**为什么不合一个**：读模型与写申请的所有权/保留/回收/权限差别大；合并会导致频繁预占修改长期配额对象、增大 spec/status 冲突和误改风险。 |
| D3 | **IAM 控制器是唯一仲裁者，串行处理预占。** 同一 project/org/共享池的预占与释放由 IAM 控制器按 DB 事务或单队列串行校验 `used + 未消耗预占 + 本次需求 ≤ effective_limit`；operator 只提交申请并等待结果，不能自行批准或修改 status。**为什么**：并发预占必须线性化；只有集中账本才能守住 org/共享池不变量。 |
| D4 | **`QuotaReservation` 聚合整轮、幂等且带 TTL。** controller 在 apply 前把本轮所有 role + 新建 PVC 的 delta 按维度汇总成**一个** Reservation（任一维度不足整轮拒绝）；`ownerKey` 标识逻辑归属（如 `<namespace>/<isvc-uid>`），`idempotencyKey` 保证重试不重复预占；`ttlSeconds` 由 controller 声明、IAM 控制器计算 `expiresAt`，允许在 `Pending/Approved` 期间有限续租；到期进入 `Revoking` 栅栏阶段，栅栏完成（确认无在途 apply 且无残留归属资源，或 handoff 确认）后才释放并写 `Expired`，对象删除写 `Released`（见 §3.4；删除路径由 IAM 控制器 finalizer 在移除对象前按同一 handoff/栅栏规则释放账本：有归属资源走 handoff，无资源按撤销确认或栅栏释放；若删除事件已发生，reconcile 以 DB 中缺失对象为准清理残留预占）。**为什么**：与 M7 §9.2 步骤 3 的「按维度汇总后一次检查」及 PD 唤醒全有或全无一致；TTL 解决 controller 崩溃后的占用泄漏。 |
| D5 | **预占持有采用保守对账，宁可短暂保守拒绝、不可超订。** 预占 `Approved` 后在未释放前计入占用；controller 在 workload 被接受/Ready 或失败/缩容/休眠时发起释放。**handoff 确认不依赖聚合值变化**：controller 在观察到本轮 Pod/PVC 已被 API server 接受后，通过受 VAP 白名单约束的字段（如 `spec.handoff.resources[]`，列出 `kind/namespace/name/uid`，仅允许本项目 namespace 且 owner 归属匹配的对象；或同类 annotation）提交预占专属握手确认；非 K8s 维度由用量提供方返回带 `reservationID`/`ownerKey` 的计数确认。IAM 控制器只在该确认上让 `active_hold` 失效：它核验所列对象存在、归属正确且 requests 覆盖 `granted`，并用**同一观察快照**核对 `ResourceQuota.status.used` 与 namespace 内活跃 Pod/PVC 逐对象求和一致（保证该 `used` 快照收录了这些对象，而非更早回写；聚合值不变不能单独作为释放依据）；随后在**同一个 IAM DB 事务**中写入该 `used` 快照并释放 `active_hold`（转 `Released`）。无法核验（对象在计入前消失、快照未收敛、controller 崩溃）时 hold 保持并按 §3.4 的过期栅栏/对账规则收尾，不会无限持有；handoff 前 `used` 与预占可能重叠（保守拒绝），但不会超订。**为什么不在批准时就按 `used` 自动抵消**：`ResourceQuota.status.used` 异步且只有聚合值，无法可靠归属到单个 owner；显式对象级握手 + 同事务切换给出可验证的顺序，同时保留简单保守语义。 |
| D6 | **`ProjectQuota` 必须带版本/就绪语义，读取过期时 fail closed。** status 包含 `sourceVersion`/`observedGeneration`、`lastSyncedAt`、`Ready` condition 与 `resourceQuotaRef`（含 UID）。两个计数相互独立：controller 读取时校验 `Ready=True`、`observedGeneration == metadata.generation`（投影已处理当前对象）且 `lastSyncedAt` 未超过陈旧阈值（可配）；`sourceVersion` 标识 IAM DB 配额版本，仅用于关联与审计，不与 `observedGeneration` 比较。任一校验失败则不扩容并写 `QuotaUnavailable`。**为什么**：投影是异步缓存；不能把陈旧视图当作实时可用额度。即使投影陈旧导致预检通过，Reservation 的 DB 仲裁与 `ResourceQuota` admission 仍是最终安全网。 |
| D7 | **不依赖 IAM HTTP API，但仍依赖 IAM 控制面。** operator 只访问 K8s API server；IAM 控制器（已有部署）watch CR 并访问 IAM DB。IAM 控制器不可用时预占停在 Pending/失败 → fail closed，不静默放行；不把配额事实源迁入 operator。 |
| D8 | **与 `ResourceQuota` 并存，不替代。** 预占只负责创建前/并发准入的账本；Pod/PVC 实际创建仍由 `ResourceQuota` admission 最终原子守卫，admission 拒绝仍按 #671 §9.2 回退（恢复 `lastAcceptedReplicas`/0、释放预占、写 `QuotaExceeded`）。**为什么**：直接 kubectl/非 Portal BFF（Backend for Frontend）路径以及并发竞态仍可能绕过预检，K8s guard 是最后防线。 |
| D9 | **升级是适配层切换，不迁移历史账本。** v1 的 `QuotaProvider` 读 `ResourceQuota`、无 Reservation；v2 新增两个 CRD 与 IAM 控制器 reconciler，operator 通过配置/装配切换 `QuotaProvider` 读 `ProjectQuota`、`QuotaReservation` 写 CR。Reservation 账本是 IAM DB 增量表，不影响旧 `desired/applied/used` rollout；回滚时关闭 Reservation 客户端并让 TTL 清理未决预占，`ResourceQuota` 始终保留。**为什么**：v1 已把接口与决策语义留口，v2 不改变 ISVC API/evaluator；切换是 transport/provider 适配而非配额模型重写。 |
| D10 | **非 `ResourceQuota` 维度可复用同一账本，但必须声明执行点。** 并发数、型号级 GPU 等可使用同一 Reservation 账本与维度键；它们没有 K8s `ResourceQuota` 的最终守卫，执行由 CubeRouter/对应执行点承担；没有可靠用量来源的维度不得在文档/验收中声称硬约束。M3 数据空间实际写入不由 Reservation 记账（由每 PVC CephFS quota 约束，文件服务路径映射为 `507 DATA_SPACE_FULL`，PR #683）。 |

### 3.3 CRD 设计

#### 3.3.1 `ProjectQuota`

- 名字：`ProjectQuota`，group/version 建议 `ai.cubestack.io/v1alpha1`（与现有 CRD 一致；最终以 API 组约定为准）。
- 作用域：namespaced，每项目 namespace 一个固定名（如 `cubestack-project-quota`），带 `ai.cubestack.io/project-id` 标签。
- 所有权：IAM 控制器创建/更新 status；spec 不接受用户写入（或仅保留空 spec / `projectID` 关联信息）；RBAC 仅允许 IAM 控制器写、operator 只读。
- 示例：

```yaml
apiVersion: ai.cubestack.io/v1alpha1
kind: ProjectQuota
metadata:
  name: cubestack-project-quota
  namespace: cs-prj-01ja
  labels:
    ai.cubestack.io/project-id: prj_01JA
spec:
  projectID: prj_01JA
status:
  observedGeneration: 1
  sourceVersion: 7
  lastSyncedAt: "2026-01-01T00:00:01Z"
  resourceQuotaRef:
    name: cubestack-quota
    uid: "..."
  dimensions:
    requests.cpu:
      guaranteed: "8000m"
      elasticLimit: "12000m"
      effectiveLimit: "10000m"
      applied: "10000m"
      used: "3000m"
    requests.memory:
      guaranteed: "32Gi"
      elasticLimit: "48Gi"
      effectiveLimit: "32Gi"
      applied: "32Gi"
      used: "12Gi"
    requests.nvidia.com/gpu:
      guaranteed: "8"
      elasticLimit: "12"
      effectiveLimit: "12"
      applied: "12"
      used: "10"
    requests.storage:
      guaranteed: "100Gi"
      elasticLimit: "100Gi"
      effectiveLimit: "100Gi"
      applied: "100Gi"
      used: "20Gi"
  borrow:
    enabled: true
    active:
      requests.nvidia.com/gpu: "4"
  reservations:
    activeCount: 1
    activeByDimension:
      requests.nvidia.com/gpu: "2"
  conditions:
    - type: Ready
      status: "True"
      reason: ProjectionSynced
      message: ""
```

- 字段语义：`sourceVersion` 来自 IAM DB 配额版本（用于关联/审计，不与 `observedGeneration` 比较）；`observedGeneration` 为控制器处理到的 `ProjectQuota` 对象 generation，须与对象自身 `metadata.generation` 比较；`lastSyncedAt` 为最近一次从 IAM DB 同步的时间，是陈旧判定依据；`Ready=False` 表示投影未同步/配额未就绪/rollout 异常；`effectiveLimit` 为已生效上限（与 `applied`/`ResourceQuota.spec.hard` 一致，含生效借用）；`used` 与 IAM 回写一致；`reservations.activeByDimension` 为未消耗预占汇总，供可观测但不作为 controller 自行仲裁依据。
- `ProjectQuota` 不是 M7 的强制替代：M7 `QuotaProvider` 可在 v2 读取它（获取完整模型与版本），也可继续读取 `ResourceQuota` 做最终 hard/used 预检；两者在 DB 同版本同步，若不一致以 `ResourceQuota` 与 IAM DB 仲裁为准。

#### 3.3.2 `QuotaReservation`

- 名字：`QuotaReservation`，group/version 同 API 组；namespaced，位于申请项目 namespace。
- 所有权：controller（operator）创建/更新有限字段/删除；**status 仅 IAM 控制器可写**；带 ownerReference 指向所属工作负载对象（如 `InferenceService`），对象删除触发释放/级联回收。
- 示例：

```yaml
apiVersion: ai.cubestack.io/v1alpha1
kind: QuotaReservation
metadata:
  name: isvc-llm-0001-scaleup
  namespace: cs-prj-01ja
  labels:
    ai.cubestack.io/project-id: prj_01JA
  ownerReferences:
    - apiVersion: ai.cubestack.io/v1alpha1
      kind: InferenceService
      name: llm
      uid: "..."
spec:
  projectID: prj_01JA
  ownerKey: "<isvc-uid>/scaleup-0001"
  idempotencyKey: "llm-<uid>-gen3-0001"
  ttlSeconds: 300
  requests:
    requests.cpu: "4000m"
    requests.memory: "8Gi"
    requests.nvidia.com/gpu: "2"
    requests.storage: "20Gi"
status:
  phase: Approved        # Pending / Approved / Rejected / Revoking / Expired / Released
  reservationID: qr_01JABC
  expiresAt: "2026-01-01T00:05:00Z"
  decidedAt: "2026-01-01T00:00:02Z"
  granted:
    requests.cpu: "4000m"
    requests.memory: "8Gi"
    requests.nvidia.com/gpu: "2"
    requests.storage: "20Gi"
  violations: []
  message: ""
```

- phase 语义：
  - `Pending`：对象已创建，尚未被 IAM 控制器评估；
  - `Approved`：预占已记入 IAM DB 账本，`reservationID`/`expiresAt` 生效，持有时计入 `used + reservations`；
  - `Rejected`：任一维度不足/校验失败，整轮拒绝，`violations` 带维度/已用/上限/需求/超额与可读 message；
  - `Revoking`：TTL 到期触发撤销批准（`status.revokedAt` 记录撤销时刻，栅栏开始）；预占不再可用于 apply，但额度仍计入 `active_hold`，不释放给其他预占；
  - `Expired`：栅栏完成且无待确认 handoff 后释放账本占用并标记（终态）；若已 apply workload 或观察到归属该预占/ownerKey 的资源，则转 handoff 路径保持占用直到用量计入或 controller 回滚确认；controller 观察到 `Revoking`/`Expired` 后不得再 apply 或继续扩容，并应回滚已 apply 但未完成的创建；
  - `Released`：handoff 确认完成，或 controller 显式取消/删除预占且 IAM 确认无归属资源（或栅栏完成）后置为已释放；对象可由 ownerRef/GC 清理。
- 幂等：`(namespace, idempotencyKey)` 唯一；重复创建返回同一对象/状态；controller 重试不会重复扣减。
- TTL/续租：`spec.ttlSeconds` 在创建时设置；controller 可在 `Pending/Approved` 期间通过受 VAP 白名单约束的字段（如调大 `ttlSeconds` 或续租 annotation）延长，超过最大 TTL 拒绝；apply 进行中的 controller 应续租，避免在途创建期间过期；到期由 IAM 控制器按 `Revoking`/`Expired` 规则处理，不依赖 controller 存活。
- RBAC/VAP：operator SA 仅可 `get/list/watch ProjectQuota`、`create/get/list/watch/update(有限字段)/delete QuotaReservation`；不能写 `ProjectQuota.status` 或 `QuotaReservation.status`；VAP 校验 spec 字段合法性/不可变字段、ownerReference/标签归属、允许的更新字段（含续租与 handoff 确认）；IAM 控制器持有 status 写入权限，并为 `QuotaReservation` 添加 finalizer 以在删除前释放账本（异常删除由 reconcile 清理）。

### 3.4 状态机、对账与竞态

```
(controller create)        (IAM controller transaction)             (controller)
[Pending] ──evaluate──▶ [Approved] ──apply/ready/failure/delete──▶ [Released]
    │                       │
    ├─violation──▶ [Rejected]└─ttl elapsed──▶ [Revoking] ──fence satisfied──▶ [Expired]
    └─ttl elapsed──▶ [Expired]                                 └─handoff confirmed──▶ [Released]
```

- **准入公式（每 project、每维度）**：`used + Σ active_hold + requested ≤ effective_limit`。`active_hold` 为 IAM DB 中未释放预占（`Approved` 未 `Released` 的，以及 `Revoking` 栅栏期间的；进入 `Expired`/`Released` 后不再计入）。任一维度不足整轮 `Rejected`。
- **握手确认与释放（handoff）**：
  - controller 在观察到本轮 workload 的 Pod/PVC 已被 API server 接受/Ready 后（非 K8s 维度：用量提供方确认计数），提交预占专属 handoff 确认（`spec.handoff.resources[]` 或同类 annotation，VAP 限定仅本项目 namespace 且 owner 归属匹配；每条带 `kind/name/uid`），并调用删除/释放或交由 TTL。
  - IAM 控制器不把 `ResourceQuota.status.used` 的变化或“保持不变”当作 handoff 证明；它按确认里的对象逐一核验：对象存在、归属项目 namespace/owner workload、requests 覆盖 `granted`；同时用**同一观察快照**核对 `ResourceQuota.status.used` 与 namespace 内活跃 Pod/PVC 逐对象求和一致（保证该 `used` 快照不是更早的回写并收录了这些对象；即使并发旧 Pod 结束使聚合值不变也能正确确认）。非 K8s 维度要求用量提供方返回带 `reservationID`/`ownerKey` 的计数确认。
  - 确认完成后，IAM 控制器在**同一个 IAM DB 事务**中写入该 `used` 快照并释放 `active_hold`（转 `Released`），因此不存在 hold 已失效而 `used` 尚未计入的窗口。确认前保持 hold（与 `used` 短暂重叠，保守不超订）；确认失败（对象在计入前消失、快照未收敛、controller 崩溃）则保持并按下方 `Revoking` 栅栏规则收尾，不会无限持有。
  - admission 拒绝：controller 按 M7 回退（`lastAcceptedReplicas`/0）；无成功资源时无需 handoff，撤销确认后按栅栏规则释放；事件/condition 仍为 `QuotaExceeded`。
- **过期栅栏（`Revoking` → `Expired`）**：
  - 到期进入 `Revoking`（记录 `revokedAt`），批准立即失效但额度继续占用，只有通过栅栏后才转 `Expired` 释放，不会让新预占抢先拿到旧预占尚未栅栏化的容量。
  - **controller 侧防陈旧 apply**：每次 apply/重试前必须从 API server 实时重读预占（不用缓存），校验 phase 仍为 `Approved`、未过 `expiresAt`、UID/epoch 匹配；apply 到 workload/Pod 模板的资源带 `quota-reservation` UID/epoch 归属标识，观察到 `Revoking`/`Expired` 即停止并回滚。已发出的 apply 请求受 API server 请求超时上界约束。
  - **IAM 控制器侧释放条件**（任一满足）：(a) 对确认中/观察到的归属资源完成 handoff 确认（转 `Released`，同事务切换 used）；(b) 收到 controller 的撤销确认（确认已停止 apply、无在途请求与待重试）且未观察到归属资源；(c) 无确认时，栅栏窗口（≥ API server 最大请求超时 + controller 重试退避，可配）届满且期间未观察到任何归属该预占/ownerKey 的资源创建。栅栏期间若出现迟到的归属资源（含异步工作负载控制器随后创建的 Pod/PVC），不释放，转 handoff 等待计入或 controller 回滚后确认；期间额度不对其他预占开放。
  - 未被账本计入的残留 Pod/PVC 仍由 `ResourceQuota` admission 兜底并按 UC5 回退；直接 kubectl 等绕过 operator 契约的路径不属于预占保证范围，仍只受 `ResourceQuota` 最终守卫。
  - controller 崩溃/对象被删：IAM 控制器根据 CR 缺失/周期 reconcile 按上述 `Revoking` 栅栏规则处理（无撤销确认时等栅栏窗口届满且无归属资源），恢复后 controller 幂等重试。
- **并发仲裁**：IAM 控制器对同一 project/org/共享池的 Reservation 处理串行化（DB 事务/行锁或单队列），保证两个并发申请不会同时通过最后一个额度；org 不变量仍由配置变更路径校验（预占不得突破 `effective_limit`；借用上限/共享池对有效上限的约束见 v1 文档 §4.4）。
- **对象缺失/陈旧**：
  - `ProjectQuota` 缺失/`Ready=False`/`observedGeneration` 与对象自身 `metadata.generation` 不一致（投影未处理当前对象）/`lastSyncedAt` 超过陈旧阈值 → `QuotaUnavailable`，不 apply；`sourceVersion` 仅表示 IAM DB 配额版本，不参与该比较。
  - `QuotaReservation` Pending 超过等待超时 → `QuotaUnavailable`（不是 `QuotaExceeded`），不 apply；controller 释放/删除对象；恢复后重建。
- **与 `ResourceQuota` 的关系**：`ResourceQuota` 继续由 IAM 控制器按 IAM DB 的 applied/effective limit 派生；预占批准不直接修改 `ResourceQuota.spec.hard`；K8s admission 永远是 Pod/PVC 的最终原子守卫。

### 3.5 与 M7 `QuotaProvider` / `QuotaReservation` 接口映射

#671 §9.3 的 Go 接口保持不变（或仅在不影响 evaluator/status/event 的前提下内部扩展）：

- `QuotaProvider.Snapshot(ctx, namespace) (QuotaSnapshot, error)`：v2 实现读 `ProjectQuota`（controller-runtime cache），映射 `Ready`、`Limit`（`effectiveLimit`）、`Used` 与 `ProjectID`；`Ready=False`/缺失/`observedGeneration` 落后于 `metadata.generation`/`lastSyncedAt` 陈旧返回错误或 `Ready=false`，由 evaluator 输出 `QuotaUnavailable`。可保留 `ResourceQuota` provider 作为回退/交叉校验。
- `QuotaReservation.Reserve(ctx, req) (QuotaDecision, error)`：v2 实现为创建 `QuotaReservation`（由 `ownerKey` + 幂等键确定名字/查找已有对象），等待/触发 requeue 直到 `Approved`/`Rejected`/`Revoking`/`Expired`/超时（`Revoking`/`Expired` 视为未获批，不 apply）；映射 `QuotaDecision{Allowed, Project, Dimension, Used, Limit, Requested, Message}`；Pending 不无限阻塞 reconcile，返回待重试/requeue 状态。
- `QuotaReservation.Release(ctx, ownerKey) error`：提交 handoff 确认并删除/标记释放该 owner 的活动预占（幂等）；缩容、休眠、失败、角色移除时调用。
- M7 接入流程：在 apply 前对整轮聚合 delta 先读 `ProjectQuota` 快速预检，再 `Reserve`；`Rejected` → `QuotaExceeded` + 事件；`QuotaUnavailable`/超时 → `QuotaUnavailable`；`Approved` → 实时校验未撤销后走现有 apply 与 admission 兜底；Pod/PVC 被接受后提交 handoff 确认并 `Release`。ISVC API、evaluator 算法（D5 max-of-desired）、status/conditions、`InferenceScalingEvent` 结构不变。

### 3.6 升级与回滚路径（从 v1 到 v2）

1. 安装两个 CRD 与 RBAC/VAP（Helm/安装包）；确保 IAM 控制器升级为支持 Reservation reconciler 与 `ProjectQuota` 发布。
2. IAM 控制器开始同步 `ProjectQuota`；此时 operator 仍使用 v1 `ResourceQuota` provider（不开启 Reservation），无行为变化。
3. operator 通过配置/装配开关切换 `QuotaProvider` 到 `ProjectQuota`（可选先观察/只读校验），再启用 `QuotaReservation`；新增扩容/唤醒走 CR 预占；v1 已有的 `ResourceQuota` 预检/admission 兜底保持。
4. 回滚：关闭 Reservation 开关并切回 ResourceQuota provider；未决 `QuotaReservation` 由 TTL 过期或 IAM 控制器释放；`ResourceQuota` 仍由 IAM 控制器维护，不影响运行中服务。
5. 不需要迁移历史账本：v1 无预占记录；预占表为 IAM DB 增量表；`ProjectQuota` 可从现有 DB 重建（投影）。

## 4. 权限与审计

- CRD 读写遵循最小权限（见 §3.3.2）：operator 只读投影、提交/删除自己的预占；仅 IAM 控制器写 status 与账本；VAP 校验字段/归属/不可变字段。
- 配额预占/释放与 IAM 配置变更写入 IAM 审计（system 来源、owner/project、维度、数量、结果、request_id）；K8s 侧保留对象/事件用于排查；用户看到的门户/API 审计仍归 M1 IAM。
- 非项目成员/越权工作负载不能伪造预占或读取其他项目 `ProjectQuota`（namespace/标签归属 + M1 IAM 校验；CRD 自身的 RBAC 与 VAP 兜底）。

## 5. 失败模式与恢复

| 场景 | 行为 |
| --- | --- |
| IAM 控制器不可用 / `ProjectQuota` 陈旧 | controller fail closed（`QuotaUnavailable`），不 apply；现有副本不变；恢复后重新评估。 |
| `QuotaReservation` Pending 超时 | 按 `QuotaUnavailable` 失败并释放/过期清理；不阻塞永久。 |
| controller 崩溃/重启 | 预占在 IAM DB 中按 TTL/周期 reconcile 进入 `Revoking` 栅栏并按 §3.4 规则收尾（handoff 确认、撤销确认或栅栏窗口届满且无归属资源）；controller 用相同幂等键重试拿回同一预占或新建；不重复扣减。 |
| 到期时仍有在途 apply/迟到资源 | 进入 `Revoking` 保留占用；controller 实时重读预占，不得基于陈旧 `Approved` apply；栅栏完成前额度不对其他预占开放；迟到的归属资源转 handoff 等待计入或回滚确认；残留 Pod/PVC 由 `ResourceQuota` admission 兜底。 |
| 预占后 admission 拒绝 | K8s `ResourceQuota` 守卫生效；controller 写 `QuotaExceeded`、恢复 `lastAcceptedReplicas`/0、无归属资源时撤销确认后释放预占；已有副本继续服务。 |
| 预占后缩容/休眠/删除 ISVC | controller 释放预占（ownerRef 级联 + Release），IAM 确认无归属资源后释放；TTL 兜底；`used` 随 Pod/PVC 结束回落。 |
| 并发预占最后一个额度 | IAM 控制器串行事务只批准一个；其余 `Rejected`（含维度/已用/上限/需求）。 |
| 投影与 DB 短暂不一致 | 不信任陈旧投影；Reservation 以 DB 仲裁为准；`ResourceQuota` admission 最终守卫。 |
| 非 K8s 维度用量源不可用 | 该维度不得声明硬约束；Reservation 可保留/拒绝由 IAM 账本语义决定，但需在文档/状态中显示未知，不伪造 0。 |

## 6. 测试与验收

- **CRD/RBAC/VAP**：schema 生成与校验、字段不可变/归属/白名单更新、status 权限隔离、ownerRef 级联回收。
- **仲裁**：并发预占同项目/跨项目/共享池个最后额度只通过一个；整轮聚合拒绝；幂等重试不重复扣减；`used + active_hold + requested ≤ effective_limit`；释放/过期后额度恢复。
- **对账与竞态**：预占→workload→handoff 确认→同事务写 `used` 并释放全链路；对象级握手核验（归属/requests/一致快照）；聚合 `used` 不变但旧 Pod 结束+新 Pod 启动时仍能正确确认；`used` 快照落后于活跃对象时不释放；重复计数窗口保守拒绝不超订；过期时已 apply workload 的栅栏与释放等待；admission 拒绝回退恢复 `lastAcceptedReplicas`/0；PVC 拒绝按 `QuotaExceeded`。
- **生命周期**：controller 崩溃恢复、TTL 到期/续租上限（含 `Revoking` 栅栏：陈旧 `Approved` 不得 apply、在途 apply 结算、controller 撤销确认、栅栏窗口届满释放、迟到资源转 handoff/回滚）、对象删除/ownerRef GC、`ProjectQuota` 缺失/`observedGeneration` 落后/`lastSyncedAt` 陈旧 fail closed。
- **M7 集成**：`QuotaProvider` 读 `ProjectQuota`、`QuotaReservation.Reserve/Release` 注入；多 role 唤醒整轮拒绝保持 Sleeping；ISVC API/evaluator/status/events 回归不变；admission 竞态兜底回归。
- **升级/回滚**：v1 provider → v2 provider/Reservation 切换；未决预占 TTL 清理；切回 v1 不影响运行负载；`ResourceQuota` 始终生效。
- **真实集群验证**：带 `ProjectQuota`/`QuotaReservation` 的走查（含 TTL/失败释放/并发预占/唤醒整轮拒绝），并保留 v1 8 卡第 9 卡拒绝与门户/告警回归。

## 7. 待决问题

| # | 问题 | 影响 / 需要谁确认 |
| --- | --- | --- |
| O1 | CRD 的 API 组/版本/命名与是否随 operator Helm chart 一起发布；IAM 控制器与 operator 的版本兼容矩阵（先装 CRD → 升 IAM 控制器 → 切 operator 的顺序与前置检查）。 | 实施前与 installer/Helm/发布负责人确认。 |
| O2 | `ProjectQuota` 是否完全取代 M7 的 `ResourceQuota` provider，还是保留两者交叉校验；是否还需要把非 K8s 维度（数据/并发/型号）投影给 operator（operator 本身不校验这些维度）。 | 与 M7 #499 实现对齐。 |
| O3 | 预占消费/释放的触发点与 per-owner 用量归因：是否接受保守双计窗口，还是需要根据 Pod/PVC owner 标签统计 per-owner used 来缩短窗口。 | 性能/实现复杂度评审。 |
| O4 | 默认/最大 TTL、等待超时与续租语义；是否需要单独的 `QuotaReservation` 过期事件/指标。 | 与 M7 缩容到零/PD 唤醒时长对齐（大模型冷启动可能分钟级）。 |
| O5 | 非 K8s 维度的用量提供方与执行点：`concurrency` 的 CubeRouter 限流/租约、型号级 GPU 的归属统计（项目级实际数据用量配额见 `quota-admission.md` O3，不在 v1/本设计范围）；无可靠来源前是否关闭其硬约束。 | 需 CubeRouter/M11 owner 确认。 |
| O6 | 预占是否需要暴露给门户/审计可查询视图（配额预占时间线/释放原因），以及与 M5 告警/事件的关系。 | 产品/可观测性评审。 |
