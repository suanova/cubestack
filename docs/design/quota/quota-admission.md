# CubeStack 配额与准入设计（M6）

关联：

- Epic：`suanova/cubestack#490`（M6 配额与准入）；Story：#491（项目配额模型与额度分配）、#492（创建前配额准入校验与释放）、#493（配额看板与高使用率告警）、#494（配额申请与审批）
- 后续版本：[`quota-reservation.md`](quota-reservation.md)（#688：`ProjectQuota` / `QuotaReservation` CRD 预占设计）
- 相关设计：IAM《统一身份与授权设计文档》§7 Quota Allocation / §A.3.5；`docs/design/isvc/scaling.md`（M7 弹性伸缩，[PR #671](https://github.com/suanova/cubestack/pull/671)，§9 配额预检与保护）；规划文档 v3.0 M6 / M3 / M5 / M11；M3 一期设计（数据与存储管理设计文档：`requests.storage` + CephFS subvolume quota）；M1 IAM（#540、Portal 授权 #543、迁移与契约 #545）

本文设计 M6 配额与准入 v1：配额模型与维度口径、创建前准入预检与释放、保底/弹性上限与共享池借用、配额看板与告警、配额申请与审批。**本期不做独立 Reservation（预占账本）**，更强并发语义与 `ProjectQuota` / `QuotaReservation` CRD 放在后续版本，见 [`quota-reservation.md`](quota-reservation.md)。

## 1. 目标与非目标

目标：

1. **唯一事实源**：沿用 IAM Quota Allocation，配额配置与 org/project 分配以 IAM DB 为事实源；project ↔ namespace 1:1，K8s 执行面由 IAM 控制器派生 namespace `ResourceQuota`。
2. **清晰的维度口径**：CPU、内存、GPU/加速器（按 `resource_key`，及型号扩展）、PVC 卷容量（`requests.storage`）、并发请求数逐类定义计量口径与执行边界，互不串算。实际写入字节由每个 PVC 的 CephFS subvolume quota 约束（项目级数据用量只作观测，不参与项目配额扣减，见 §3.2 / §9 O3）。
3. **创建前保护**：所有资源创建路径先做配额预检，超额时给出可读拒绝原因（项目名、维度、已用/上限、本次需求）；K8s 资源维度由 `ResourceQuota` admission 做最终原子守卫；删除资源后配额及时释放。
4. **额度分配模型**：项目支持保底额度 + 弹性上限；共享池借用开关默认关闭，借用/归还可记录；有效上限经既有 rollout 同步到 `ResourceQuota.spec.hard`。
5. **可运营**：门户配额看板与准入使用同一数据源，使用率 ≥90% 触发告警并有恢复通知；配额申请 → 审批 → 生效全流程可追溯；权限与审计满足规划文档 §六完成定义。

非目标：

- 独立配额预占（Reservation）与 `ProjectQuota` / `QuotaReservation` CRD（后续版本，见 [`quota-reservation.md`](quota-reservation.md)）。
- 把配额事实源迁移到 K8s 自定义资源；不新增作为事实源的配额 CRD。
- 用自定义对象替代 `ResourceQuota` 的 K8s admission 能力；本期不改变 M7 当前「直接读 namespace `ResourceQuota` 预检」的路径。
- M3 的存储卷 / 数据本身与 NFS / Lustre 后端纳管；M7 的伸缩策略实现；Phase 3 的队列、优先级与抢占；Phase 4 计费与预算。
- 项目级实际数据用量配额：v1 的存储配额维度是 PVC 声明容量 `requests.storage`；每个 PVC 的实际写入由 CephFS subvolume quota 约束（超限时文件系统报 `EDQUOT`/`ENOSPC`，经数据空间文件服务的路径映射为 `507 DATA_SPACE_FULL`，PR #683），项目级实际用量仅作 M3/M11 观测，不纳入 v1 项目配额扣减（若后续产品要求实际用量计入项目配额，需另立设计，见 §9 O3）。
- CubeRouter 侧项目额度 / 限流实现（#502 等独立工作项）；多级审批流；配额自动回收。

## 2. 典型使用场景（Use Cases）

以下场景用于说明规则如何组合落地；项目名、数值与资源键为示例。

### UC1 超额创建被拒绝并给出可读原因

- **前置**：项目 `P1` 的 GPU 配额为 8 卡，已应用到 namespace `ResourceQuota`，当前 `used=8`。
- **操作**：项目成员在门户创建需要 1 张 GPU 的开发环境（或推理服务）。
- **行为**：Portal BFF（Backend for Frontend，面向前端的后端）在创建 CR 之前调用统一准入预检，按维度计算本次需求为 `requests.nvidia.com/gpu=1`；预检发现 `used(8) + requested(1) > effective_limit(8)`，拒绝请求，返回 `422 quota_exceeded`，结构化详情含 `project_id/name`、维度、`used=8`、`limit=8`、`requested=1`、`excess=1`；门户展示本地化文案：「项目 P1 的 GPU 配额已用 8/8 卡，本次需要 1 卡（超出 1 卡）」。
- **失败时**：资源对象不会被创建；若预检与并发的边界情况导致对象已创建，最终由 `ResourceQuota` admission 拦截并在状态/事件中返回等价的可读原因（见 UC6）。非项目成员在调用预检前即被授权校验拒绝，错误不泄露项目/资源是否存在。

### UC2 删除资源后配额及时释放

- **前置**：项目 `P1` 的 GPU 配额 8 卡、已用 8 卡；用户删除一个占用 2 卡（或 1 卡）的开发环境。
- **操作**：删除 DevEnvironment（或卷 / 训练作业 / 推理服务 / 虚拟机）。
- **行为**：工作负载与 Pod/PVC 终止后，K8s 回收请求量，`ResourceQuota.status.used` 下降；IAM 控制器在 reconcile 中将 `used` 回写 IAM 配额视图；门户看板数字随之下降，后续预检使用新的 `used` 通过。本期没有独立预占账本，不需要额外的释放动作。

### UC3 配额看板与 ≥90% 告警/恢复

- **前置**：项目 `P1` 的某维度有效上限为 10，已用 9。
- **行为**：门户看板显示已用 9、剩余 1、使用率 90%，且数字与准入预检使用同一份 IAM 配额视图（K8s 维度与 `ResourceQuota` 一致，误差 0）。使用率首次达到 90% 时，配额告警评估组件向 M5 告警渠道发送一条告警；持有状态避免每次刷新重复发送。之后已用降到 8（80%）时发送恢复通知并清除告警状态。
- **边界**：89% 不告警；100% / 超额告警；`limit=0` 且 `used=0` 不告警，`limit=0` 且 `used>0` 视为 100% 超额告警；非成员查看看板被拒。

### UC4 配额申请 → 审批 → 生效

- **操作**：项目管理员为项目 `P1` 提交 GPU 8 → 12 的扩容申请（含当前额度、申请额度与理由）。
- **审批**：组织管理员在门户审批；通过后 IAM 以 `version` 乐观锁校验并复用 `PUT project quota` 的更新与单项目 rollout：写 `desired`，IAM 控制器将 `ResourceQuota.spec.hard` 更新到 12，观察到 `status.hard` 生效后回写 `applied`。
- **生效**：`applied` 更新后，准入预检与门户立即采用新上限 12；申请与审批全过程写入审计（谁、何时、源 IP、对象、before/after、结果、request_id），并通过 M5 通知申请人。
- **异常**：若项目已有未完成 rollout，返回 `409 quota_rollout_in_progress`；若审批时配额版本已被其他管理员修改，返回版本冲突并提示重新校验，不静默覆盖；驳回时额度不变且申请人可见原因。

### UC5 保底额度、弹性上限与共享池借用/归还

- **前置**：组织 GPU 上限 32；项目 A 保底 8，项目 B 保底 8 且开启借用开关、弹性上限 12；共享池 = 32 - Σ(保底) = 16，允许 B 最多借用 4。
- **借用**：低峰期为 B 授予 4 卡借用，生成借用记录（来源共享池/组织、维度、数量、时间、状态 active）；B 的有效上限变为 12，经 rollout 更新 `ResourceQuota.spec.hard=12`，此后准入与 M7 预检都看到 12。
- **归还**：B 已用回落到 4 后发起归还 4；有效上限目标回到 8，IAM 控制器立即把 `ResourceQuota.spec.hard` 更新为 8 并进入 `waiting_for_usage_reduction`；待 `applied ≤ 8` 且 `used ≤ 8` 后才将借用记录状态置为 `returned`，共享池恢复可用。
- **失败时**：借用开关默认关闭；关闭时借用请求被拒；共享池不足或超过项目弹性上限时拒绝，整组织不变量校验失败返回 422。

### UC6 并发创建竞态（v1 无独立 Reservation 的边界）

- **前置**：项目 `P1` 剩余 1 张 GPU；两个并发请求分别创建需要 1 张 GPU 的环境。
- **行为**：两个请求的无状态预检都可能读到 `used=L-1` 并同时通过；两个 CR 都创建后，由 operator 生成 Pod，API server 的 `ResourceQuota` admission 原子地只放行其中一个 Pod，另一个 Pod 创建被 `exceeded quota` 拒绝；对应控制器/operator 将失败归因为 `QuotaExceeded`，恢复该工作负载到上一个被接受的副本数/目标并收掉多余副本，已有正常副本继续服务。
- **边界**：本期预检不落预占账本，因此并发场景的失败可能异步暴露，两个创建请求可能都已进入 CR 阶段；K8s 资源维度不会超订。并发请求数、型号级 GPU、共享池借用等不在 `ResourceQuota` 内的维度不具备该原子兜底，需后续版本 Reservation 或对应执行点解决。

### UC7 非成员访问与审计

- **操作**：用户 A 属于项目 `P1`，读取/申请配额并触发审批；用户 B 不属于 `P1`，尝试查看看板、提交申请或审批。
- **行为**：B 的请求均被 M1 IAM 授权拒绝，响应不泄露项目或资源是否存在；A 的写操作（创建资源触发预检拒绝不改变状态，但配额变更/申请/审批等写操作）在 IAM 审计中记录 `actor_id`、`action`、目标、before/after、结果、源 IP、`request_id`；system 发起的 rollout/控制器动作标记为 system 来源。

## 3. 配额模型与计量口径

### 3.1 规则来源与事实源

沿用 IAM《统一身份与授权设计文档》§7 Quota Allocation / §A.3.5 的模型，不引入第二套配额账本：

- **事实源**：IAM DB 中的 `quota_resource_types`、`org_quota_limits`、`project_quota_allocations`、`quota_rollouts`。
- **归属**：project ↔ namespace 1:1（namespace `cs-prj-<short-id>`，带 `ai.cubestack.io/project-id` 标签）。
- **派生执行面**：IAM K8s 控制器把 project 额度写为 namespace 内的 `ResourceQuota`（`requests.cpu`、`requests.memory`、`requests.storage`、`requests.<resource_key>`）；`applied` 以控制器观察到 Namespace UID、ResourceQuota UID 匹配且 `status.hard` 与目标一致为准。
- **组织不变量**：`committed_i = max(desired_i, applied_i, used_i)`；扩容/创建校验 `Σ max(newDesired_i, applied_i, used_i) ≤ orgLimit`；同一 project 同时只允许一个未完成 rollout；缩容进入 `waiting_for_usage_reduction`，直到 `applied ≤ desired` 且 `used ≤ desired` 才释放。
- **默认零而非无限**：`quota_resource_types` 中所有 enabled 类型必须显式出现；未申请的 GPU 类型写 `requests.<resource_key>: "0"`；`gpus: []` 表示所有 GPU 类型为 0；`PUT` 是全量替换，省略不等于无限。
- **资源目录**：`resource_key` 来自 `GET /v1/quota/resource-types`，门户不硬编码；需要覆盖集群实际启用的加速器资源名（如 `nvidia.com/gpu`、`metax-tech.com/gpu` 等）。

### 3.2 维度、单位、用量来源与执行点

| 维度 | 维度键 / 单位 | 有效上限来源 | 用量（used）来源 | 执行点 | v1 范围 |
| --- | --- | --- | --- | --- | --- |
| CPU（requests） | `requests.cpu` / millicore | IAM `applied`（`ResourceQuota.status.hard`） | `ResourceQuota.status.used` 经 IAM 控制器回写 | 创建前预检 + `ResourceQuota` admission | 纳入 |
| 内存（requests） | `requests.memory` / byte | 同上 | 同上 | 同上 | 纳入 |
| GPU/加速器 | `requests.<resource_key>` / 卡数（如 `nvidia.com/gpu`、`metax-tech.com/gpu`） | 同上 | 同上 | 同上 | 纳入（catalog 需覆盖集群启用的 resource key） |
| GPU 按型号（扩展） | 以 GPU 目录型号（`productLabel` / 型号标识）为键的卡数 | IAM 型号维度（扩展字段） | 由工作负载渲染出的型号归属统计（解析 CR/profile 的 gpuType/model） | 预检尽力约束；`ResourceQuota` 只能兜住同一 `resource_key` 的聚合上限；硬隔离需设备插件独立 resource key / DRA 或后续版本 Reservation | 定义模型与预检边界；原子硬约束见后续版本 |
| 卷存储容量 | `requests.storage` / byte | IAM `applied`（`ResourceQuota.status.hard`） | `ResourceQuota.status.used`（namespace 内 PVC requests 汇总；保留 PVC 继续占容量） | 创建/扩容 PVC 前预检 + `ResourceQuota` admission | 纳入（新建 PVC 的 storage delta 计入预检；M3 数据空间 PVC 创建前调用） |
| 数据实际用量（非项目配额维度） | 单 PVC 实际字节（M3 `usage` 观测） | 每个 PVC 的 CephFS subvolume quota（动态供给卷由存储后端按 PVC `requests.storage` 设置；Static 模型卷的预建 subvolume quota 可能大于 PVC request，且卷对工作负载只读） | M3 经 CSI/Ceph 指标读取；未知不填 0 | 达到 quota 时 CephFS 拒绝 `EDQUOT`/`ENOSPC`：文件服务的上传/写入路径映射为 `507 DATA_SPACE_FULL`（PR #683），容器直接写挂载卷得到文件系统错误；`ResourceQuota` 不感知实际字节 | 仅观测展示（M3/M11）；项目级实际用量配额不在 v1 |
| 并发请求数 | `concurrency` / 并发请求数（与 M7 `Concurrency` 指标对齐） | IAM 配额维度（模型/展示） | 网关 / CubeRouter 并发或限流指标 | CubeRouter 限流/并发控制；属独立工作项（#502 等） | 定义模型与口径；enforcement 在 CubeRouter 工作项 |

说明：

- **不交叉串算**：各类维度独立累计与比较；不会把 CPU 的需求折算到内存或 GPU 维度。缺失/未启用的维度按 IAM 规则显式为 0，不视为无限。
- **GPU 按型号**：多个型号共用同一扩展资源名（如多个 NVIDIA 型号都使用 `nvidia.com/gpu`）时，原生 `ResourceQuota` 无法按型号计量。本设计保留按型号的模型与预检边界；跨型号的原子硬约束不在 `ResourceQuota` 能力内，需在后续版本通过 Reservation 账本或设备资源拆分解决。
- **存储容量与数据用量**：`ResourceQuota` 的 `requests.storage` 约束项目内所有 PVC **声明的容量之和**（保留 PVC 继续占容量），不感知文件实际字节；每个 PVC 的写入受其 CephFS subvolume quota 约束（达到 quota 时 CephFS 报 `EDQUOT`/`ENOSPC`，文件服务路径映射为 `507 DATA_SPACE_FULL`，PR #683）。对由存储后端按 PVC `requests.storage` 设置 subvolume quota 的卷（如动态供给的 workspace / 数据空间 PVC），可写入的数据总量上限 ≤ 该 PVC 声明容量，因此这些卷合计可写入数据总量上限 ≤ 所有 PVC 声明容量之和 ≤ 项目存储配额。例外：`Static` 模型 PVC 绑定的预建 subvolume 只校验 `capacity ≤ quota`（`docs/design/isvc/api.md`），quota 可大于 PVC 声明容量；但该卷以 `ReadOnlyMany` 只读挂载，写入入口只在平台侧存储流程。上传/写入不会改变 `requests.storage` 用量，也不会扣减项目配额；原规划「数据用量计入项目配额」属于独立第三层（项目级实际用量账本 + 上传前准入），不在 v1 范围（§9 O3）。
- **并发请求数**：与 M7 `Concurrency` 指标口径对齐（#671 O2）；Epic 明确 CubeRouter 侧项目额度为独立工作项，本设计只定义与 M6 配额模型共享的维度键与展示/准入边界，不实现网关限流。

### 3.3 有效上限、期望值与已生效值

- `desired`：IAM 中期望的配额目标（经审批/变更写入）；`applied`：IAM 控制器确认 `ResourceQuota` 的 `status.hard` 与 UID 均已生效的目标；`used`：K8s 维度来自 `ResourceQuota.status.used`，非 K8s 维度来自各自计量源。
- **准入与展示统一使用已生效上限**：`effective_limit` 以 `applied` 为准（含生效的借用额度）；`desired > applied` 的 rollout 进行中状态不视为可用额度，预检返回 `quota_rollout_in_progress` / `not_ready`，不按 `desired` 放行。
- 门户同时展示 `desired`、`applied`、`used`、`rollout_state`，但使用率计算与告警分母取 `effective_limit`。
- 项目 namespace 的 `ResourceQuota` 缺失或未就绪（`namespace_ready=false`）时，准入 fail closed（返回 `not_ready` / 503）；未带项目标签且没有 `ResourceQuota` 的存量 namespace 不属于项目配额管理范围（M7 将其视为无限，保持存量行为）。

### 3.4 错误码与可读拒绝

创建前预检被拒时返回 `quota_exceeded`（HTTP 422），并带结构化详情：

```json
{
  "code": "quota_exceeded",
  "message": "project quota exceeded",
  "details": {
    "project_id": "prj_01JA",
    "project_name": "LLM 推理",
    "dimension": "requests.nvidia.com/gpu",
    "dimension_display": "GPU",
    "used": 8,
    "limit": 8,
    "requested": 1,
    "excess": 1,
    "violations": [
      {"dimension": "requests.nvidia.com/gpu", "used": 8, "limit": 8, "requested": 1, "excess": 1}
    ]
  }
}
```

- 可读文案模板（由门户/调用方按结构化字段本地化 i18n）：`项目 {project_name} 的 {dimension_display} 配额已用 {used}/{limit}，本次需要 {requested}（超出 {excess}）`。单位按维度显示（卡、核/millicore、GiB/byte、并发数）。
- 其他错误：`quota_rollout_in_progress`（409，项目配额 rollout 未完成）；`not_ready` / `unavailable`（503，namespace/配额未就绪或依赖不可用）；权限失败沿用 M1 IAM 的 `permission_denied` / `not_found`（不泄露资源是否存在）。
- K8s admission 的 `exceeded quota` 由控制器/operator 归因为 `QuotaExceeded`（M7 condition 语义），message 同样包含 namespace/project-id、维度、已用/上限、本次需求。
- **与存储空间满区分**：项目存储配额不足（建/扩 PVC 超出 `requests.storage`）返回 `quota_exceeded`；单个 PVC 实际写入超过其 CephFS quota 时由文件服务返回 `507 DATA_SPACE_FULL`（M3/文件服务错误码，PR #683），不属于项目 `quota_exceeded`。

## 4. 总体设计

### 4.1 分层与职责

| 层 | 对象 | 职责 |
| --- | --- | --- |
| 用户 / Portal | 门户配额页、申请/审批页、创建资源页面 | 调用 IAM 授权与配额 API；创建资源前调用准入预检；展示看板、告警状态与审批流。 |
| Portal BFF（Backend for Frontend） | PEP | 按 M1 IAM 校验项目成员与角色；代用户调用 IAM 配额查询/预检/申请/审批接口；执行 K8s CRUD；写操作审计。 |
| 配额控制面 | IAM API + IAM DB（Quota 模块） | 配额模型与账本、org 不变量、单 rollout 状态机、保底/弹性/借用记录、准入预检接口、申请审批、审计；不直接写业务 CR。 |
| K8s 派生 | IAM K8s Controller + namespace `ResourceQuota` | Project↔Namespace、ResourceQuota 创建/更新/回写 applied/used；K8s admission 对 Pod/PVC 做最终原子守卫。 |
| 工作负载控制面 | operator（DevEnv / VM / ISVC / 训练等） | 渲染并创建 Pod/PVC；在创建/扩容前调用预检（或读取 ResourceQuota）；处理 admission 拒绝回退与可读状态/事件；M7 保留 `QuotaProvider` / `QuotaReservation` 接口留口。 |
| 外部计量/通知 | M3（数据空间 PVC、用量观测）、CubeRouter（并发）、M5（告警渠道）、M11（用量账本） | 提供非 K8s 维度用量与执行点；承接告警通知与后续计费/对账数据。 |

### 4.2 已确认的决定

| # | 决定 |
| --- | --- |
| D1 | **配额事实源保留在 IAM DB，不新增配额事实源 CRD。** project↔namespace 1:1、ResourceQuota 派生沿用 IAM 文档 §7.4。**为什么不用 CRD 做事实源**：org 级跨项目不变量、`committed` 公式、单 rollout、操作/审计都在 IAM DB 的事务边界内；etcd 无法对跨项目/跨对象做事务，改用 CRD 会形成双写或需要把整套账本迁移；后续版本的 `ProjectQuota` / `QuotaReservation` 只做投影/申请通道（见 [`quota-reservation.md`](quota-reservation.md)）。 |
| D2 | **v1 准入分层：创建前无状态预检 + `ResourceQuota` admission 最终原子守卫；不做独立 Reservation。** 与 IAM 文档 §7.3「不做 Reservation」和 M7 #671 当前设计一致。**代价**：并发创建时预检可能同时通过，K8s 维度由 admission 兜底并异步暴露 `QuotaExceeded`；并发数、型号级 GPU、共享池借用等非 `ResourceQuota` 维度没有该原子兜底。需要更强语义时由后续版本 Reservation 替换/补全，不改 ISVC API。 |
| D3 | **准入与展示使用已生效上限 `applied`（有效上限），不按未生效的 `desired` 放行。** `PUT project quota`/审批只改变 `desired`，IAM 控制器把目标写到 `ResourceQuota.spec.hard` 并回写 `applied` 后才在准入/看板中生效；rollout 进行中返回 `quota_rollout_in_progress`/`not_ready`。**为什么**：避免预检按新额度放行而 K8s admission 仍按旧 `hard` 拒绝 Pod，并保证门户与准入口径完全一致（误差 0 卡）。 |
| D4 | **维度按执行点分层，不强行塞进 `ResourceQuota`。** CPU/内存/GPU `resource_key`/PVC `requests.storage` 由 `ResourceQuota` 硬约束；数据实际写入由 M3 数据空间的每 PVC CephFS subvolume quota 约束（`DATA_SPACE_FULL`），项目级实际数据用量不在 v1 配额维度内；并发请求数归 CubeRouter 限流执行点；GPU 型号维度先做模型与预检边界，硬隔离依赖设备资源拆分或后续 Reservation。**为什么**：ResourceQuota 只能表达 requests-based K8s 资源，无法表达文件实际字节、网关并发或同 resource key 的型号细分；把不可执行维度伪装成已硬约束会造成验收假象。 |
| D5 | **保底额度 + 弹性上限 + 共享池借用模型落在 IAM DB，有效上限经 rollout 同步到 ResourceQuota；借用开关默认关闭。** 共享池派生口径为 `orgLimit - Σ guaranteed`（不占用其他项目保底）；`effective_limit = guaranteed + active_borrow ≤ elastic_limit`，活动借用之和不超过共享池；借用/归还记录保留来源与状态；归还走 `waiting_for_usage_reduction`，`used` 未回落前不释放。**为什么不直接把 `ResourceQuota.spec.hard` 设为弹性上限**：那会让 K8s admission 在共享池耗尽时仍允许项目消费，绕过借用账本；也不在本期用 Reservation 来做借用，因为借用是额度分配变更，复用现有 rollout/单项目锁更简单。 |
| D6 | **配额申请与审批放在 IAM（DB + API），不在门户本地存储。** 申请单状态机与配额账本同库，通过/驳回复用 `PUT project quota` 的事务、版本与 rollout 状态机；审批权限沿用 IAM 角色（仅 org_admin / platform_admin 可改配额，project_admin / project_user 可申请）；审批与变化写入 IAM `audit_events`。**为什么**：配额事实源、权限、审计、幂等/并发冲突都已在 IAM；放门户会形成第二套状态与越权/审计缺口。 |
| D7 | **看板与告警与准入共用同一份 IAM 配额视图，告警评估状态持久化。** K8s 维度的 `used` 直接取 `ResourceQuota.status.used` 的 IAM 回写值，不做二次估算；使用率为 `used / effective_limit`；≥90% 触发告警并去重，回落到阈值以下发恢复通知；告警通过 M5 渠道/路由发送。**为什么**：满足「门户与集群实际误差 0 卡」与只看板的告警口径一致性，避免门户、预检、告警三套数字。 |
| D8 | **权限与审计接入 M1 IAM。** 项目成员可读本项目配额/看板/申请；资源创建预检需项目成员且具备创建权限（project_admin / project_user）；配额修改与审批仅 org_admin / platform_admin；非成员一律拒绝且错误不泄露资源是否存在。写操作审计记录 `actor_id / action / target / before / after / result / source IP / request_id`；控制器系统动作标记 system。 |
| D9 | **兼容与演进。** 现有 `PUT/GET project quota` 形状保持向后兼容：未携带保底/弹性字段时按 `guaranteed = elastic_limit = desired`、借用关闭解释；已有 `desired/applied/used` 与单 rollout 机制不变；`resource_key` 目录扩展只做增量。门户 access-control 配额页从本地数据切换为 IAM API 驱动；后续版本通过 `QuotaProvider` / `QuotaReservation` 接口把预检/预占替换为 `ProjectQuota` / `QuotaReservation` CRD，不改变 ISVC API、evaluator 与事件流程。 |

### 4.3 准入校验、有效上限与释放

**创建前预检（无状态，不落预占）：**

1. 调用方在创建资源（DevEnvironment / PVC 卷 / 训练作业 / InferenceService / VMEnvironment 等）前，按渲染规则计算本次请求的维度增量：`requests.cpu`、`requests.memory`、`requests.<resource_key>`（含全部 extended resources，如 RDMA）、新建 PVC 的 `requests.storage`；扩展维度按各自口径（`gpu_model:*`、`concurrency`）。M3 数据空间 PVC 创建前同样以 `requests.storage` 调预检；文件上传不调用项目配额预检（由 CephFS quota 约束）。
2. 调用统一准入预检接口（见 §5）。预检读取 IAM 项目配额视图：`effective_limit` 取 `applied`，`used` 取 IAM 回写的当前用量；按维度检查 `used + requested ≤ effective_limit`。任一维度不足即整次请求拒绝，返回全部违规维度及可读详情。
3. 预检通过后创建/更新资源 CR。K8s 维度最终由 API server 的 `ResourceQuota` admission 在 Pod/PVC 创建时做原子守卫：并发/滞后导致超限时 admission 返回 `exceeded quota`。
4. 工作负载控制面（operator）识别 admission 的 `exceeded quota`（Pod/ReplicaSet/LWS 失败事件、PVC 创建错误或状态）后：写 `QuotaExceeded` 条件/事件与可读信息；恢复该工作负载到上一次被接受的副本目标（M7 场景使用 `status.scaling.roles[role].lastAcceptedReplicas`，唤醒失败恢复字面量 0 并保持 Sleeping）；收掉失败扩容产生的多余副本/PVC；不静默重试越界。

**释放与对账：**

- 删除资源后，Pod/PVC 终止使 `ResourceQuota.status.used` 下降；IAM 控制器把 `used` 回写 IAM DB，预检与看板随即反映释放结果。M3 数据空间删除/工作区保留遵循原生 PVC 行为：保留 PVC 继续占 `requests.storage` 与 CephFS quota，删除 PVC 后容量与数据按 CSI 回收策略释放（M3 设计 §6）。
- 文件上传/写入使单个 PVC 实际字节增长，达到该 PVC 的 CephFS quota 时由 CephFS 拒绝（`EDQUOT`/`ENOSPC`）：经数据空间文件服务的上传/写入路径映射为 `507 DATA_SPACE_FULL`（PR #683）；容器进程直接写挂载的 workspace PVC 只会得到文件系统错误，不产生 HTTP 响应。无论哪种路径，它都不改变 `ResourceQuota.status.used`（后者只计 `requests.storage`），也不触发项目配额释放/扣减。
- 本期不维护预占账本，因此没有「预占泄漏」路径；创建失败/回滚的资源在 admission 侧被拒绝或对象被回收，`used` 自然保持一致。M7 的模型 PVC 创建失败按 `QuotaExceeded` 归类，不归为 `PVCCreateFailed`。
- 用量与集群实际对账：K8s 维度以 `ResourceQuota.status.used` 为唯一 `used` 来源；门户、告警、预检使用同一 IAM 视图，避免各自从节点/Pod 重新估算造成偏差。

**并发竞态（v1 边界）**：预检是读操作，两个并发请求可能同时通过；`ResourceQuota` admission 保证 K8s 资源不超订，但失败可能在 CR 创建之后异步呈现；非 `ResourceQuota` 维度没有该原子守卫。该限制是 v1 的明确取舍，后续版本通过 [`quota-reservation.md`](quota-reservation.md) 的预占账本补齐创建前原子语义。

### 4.4 保底、弹性上限与共享池借用

**模型（每项目、每维度）：**

- `guaranteed`（保底额度）：项目在任何时候可用的基础额度，计入组织保底占用；`Σ guaranteed_i ≤ orgLimit`。
- `elastic_limit`（弹性上限）：项目开启借用后可达的最大有效上限，满足 `elastic_limit ≥ guaranteed`。
- `borrow.enabled`：项目借用开关，默认关闭。关闭时不可借用，`effective_limit = guaranteed`。
- 共享池（每维度、每组织）：`pool = orgLimit - Σ guaranteed_i`；活动借用总额不得超过 `pool`；任何时刻 `Σ (guaranteed_i + active_borrow_i) ≤ orgLimit`。
- 借用记录（`quota_borrows` 或同模块表）：`borrow_id, org_id, project_id, dimension, amount, source_pool, state(pending/active/returning/returned/cancelled), created_by, created_at, returned_at`，记录来源与归还。
- 有效上限：`effective_limit = guaranteed + Σ active_borrow ≤ elastic_limit`；作为 `desired` 的有效目标写入配额 rollout，IAM 控制器继续更新 `ResourceQuota.spec.hard`，并保留既有 `committed` / 单 rollout / `waiting_for_usage_reduction` 语义。
- 归还：发起归还后借用状态进入 `returning`；目标 `effective_limit` 下调，若 `used` 高于新目标则 rollout 保持 `waiting_for_usage_reduction`，直到 `applied ≤ desired` 且 `used ≤ desired`；归还完成写 `returned`。

**借用行为：**

- 借用是配额分配变更（受权限与审计约束），不是 Pod 级预占；每次借用/归还都产生审计记录与借用记录。
- 本期定义借用模型、开关与记录；低峰期自动借用策略（何时借、借多少、自动归还）可后续在相同账本上实现，不改变本节的额度不变量与 rollout 语义。
- 借用开关关闭时，任何借用请求被拒；共享池不足或超过 `elastic_limit` 返回 422 `quota_exceeded`（带项目/维度详情）。

### 4.5 看板与 ≥90% 告警

- **数据源**：门户看板读取 IAM `GET /v1/projects/{id}/quota`（以及项目列表/组织视图），展示每维度 `guaranteed / elastic_limit / effective_limit / used / 剩余 / 使用率`、借用状态与 rollout 状态（`desired/applied/used/status.state`）。K8s 维度 `used` 与准入使用同一回写值，保证误差 0 卡。
- **使用率**：`utilization = used / effective_limit`（`effective_limit > 0`）；`effective_limit = 0 && used > 0` 显示超额/100% 告警；`effective_limit = 0 && used = 0` 不告警。剩余 = `effective_limit - used`（负数按超额展示告警）。
- **告警规则**：每个 `(project, dimension)` 使用率首次达到 ≥90% 触发一次告警；持续 ≥90% 不重复发送（去重/滞回）；回落到 <90% 时发送恢复通知并清除状态。状态持久化（重启不重复/不丢失恢复），通知通过 M5 的渠道与路由（按项目与严重级）。
- **非 K8s 维度**：并发数在网关指标可用时接入同一看板与告警口径；数据源不可用时显示 `unknown`，不伪造 0 或不告警。M3 数据空间的实际数据用量（CSI/Ceph 指标）是独立观测口径，不等于项目配额维度，不参与 `used / effective_limit` 项目配额使用率与 ≥90% 项目配额告警（如页面展示需标注为空间实际用量/观测值，未知不填 0）。
- **权限**：项目成员可看本项目管理看板；非成员被 M1 IAM 拒绝且不泄露资源是否存在。

### 4.6 配额申请与审批

**申请单模型：**

| 字段 | 说明 |
| --- | --- |
| `request_id` | 唯一标识 |
| `project_id` / `org_id` | 归属项目与组织 |
| `requester_id` | 申请人（项目成员：project_admin / project_user） |
| `status` | `pending` / `approved` / `rejected` / `cancelled` |
| `current` | 提交时的配额快照（维度、版本） |
| `requested` | 申请的目标额度（维度增量或全量目标；含保底/弹性变更时一并表达） |
| `reason` | 申请理由 |
| `reviewer_id` / `review_comment` | 审批人与意见 |
| `operation_id` / `applied_version` | 审批通过后关联的配额更新 operation / rollout 版本 |
| `created_at` / `updated_at` | 审计时间 |

**流程与规则：**

1. 项目成员提交申请；服务端记录当前配额快照与版本，校验参数与维度合法性（未知/重复 `resource_key`、负数、省略必填维度 → 400）。
2. org_admin / platform_admin 在门户审批：
   - **通过**：在 IAM DB 事务中校验项目配额当前版本与 org 不变量，复用 `PUT project quota` 的更新逻辑写 `desired`（含单 rollout 检查，已有未完成 rollout 返回 `quota_rollout_in_progress`），产生 `operation_id`；申请状态置 `approved`；IAM 控制器完成 rollout 后 `applied` 生效，准入/看板采用新上限。若版本冲突，返回 409 并提示重新校验，不静默覆盖。
   - **驳回**：写审批人/意见与审计，额度不变，申请人可查询原因与通知。
3. 幂等与并发：提交/审批接口支持幂等键；重复审批同一申请返回当前状态；并发审批以版本/状态条件更新保证只有一个成功；同一项目并发申请在审批时按实时版本重新校验。
4. 通知与审计：状态变化通过 M5 通知申请人/审批人；所有写操作写 IAM 审计（who/when/source IP/target/before/after/result/request_id）。

## 5. API 与数据模型

### 5.1 既有接口与兼容扩展

沿用 IAM 文档 §A.3.5 的接口路径与语义，做向后兼容的增量扩展（OpenAPI 同步更新）：

- `GET /v1/organizations/{org_id}/quota`：返回 `limit` / `allocated` / `committed` / `available`（沿用）。共享池按 `limit - Σ guaranteed` 计算，并在/或新增字段暴露共享池与活动借用；`committed` 公式延续 `max(desired, applied, used)`。
- `PUT /v1/organizations/{org_id}/quota`：校验 `org_limit ≥ Σ committed`；同时校验 `org_limit ≥ Σ guaranteed`；不足返回 422 `quota_below_allocated` / `quota_exceeded`。
- `GET /v1/projects/{project_id}/quota`：返回 `desired` / `applied` / `used` / `version` / `status`（沿用），并增加：
  - `guaranteed` / `elastic_limit` / `effective_limit`（每维度）；
  - `borrow`（`enabled`、活动借用摘要）；
  - `effective_limit = applied`（用于准入与看板）。
- `PUT /v1/projects/{project_id}/quota`：请求体保留原有 `cpu_millicores` / `memory_bytes` / `storage_bytes` / `gpus[]` / `version` 字段；新增可选 `guaranteed` / `elastic_limit` / `borrow.enabled`（或等价嵌套结构）。省略新字段时按 D9 兼容解释（`guaranteed = elastic_limit = desired`，借用关闭）。校验：`elastic_limit ≥ guaranteed ≥ 0`、GPU `resource_key` 唯一且来自目录、全量替换语义（省略不等于无限）、组织不变量；返回 202 + `operation_id`，同项目未完成 rollout 返回 409 `quota_rollout_in_progress`。
- `GET /v1/quota/resource-types`：返回 `resource_key` / `vendor` / `display_name` / `enabled`；扩展覆盖集群实际启用的加速器资源键，并可按需增加型号信息（与 GPU 目录对齐）。
- 新增借用接口（模型与记录；路径以 OpenAPI 契约为准）：
  - `POST /v1/projects/{project_id}/quota/borrows`（org_admin/platform_admin）：申请借用共享池额度，写借用记录并触发有效上限 rollout；
  - `GET /v1/projects/{project_id}/quota/borrows`：查询借用来源/状态/归还记录；
  - `POST /v1/projects/{project_id}/quota/borrows/{borrow_id}/return`：发起归还，进入 `waiting_for_usage_reduction` 直至满足释放条件。

### 5.2 统一准入预检接口

- **面向 Portal BFF（Backend for Frontend，OBO）**：`POST /v1/projects/{project_id}/quota/check`
  - 权限：项目成员且具备资源创建权限（project_admin / project_user）；只读成员/非成员拒绝（不泄露项目存在性）。
  - 请求：
    ```json
    {
      "owner_key": "devenv/venv-123",
      "resource_kind": "DevEnvironment",
      "requests": {
        "requests.cpu": "4000m",
        "requests.memory": "8Gi",
        "requests.nvidia.com/gpu": "1",
        "requests.storage": "20Gi"
      }
    }
    ```
    `requests` 的键与 `QuotaRequest` / `ResourceQuota` 维度键一致（CPU millicore、memory/storage byte、extended resource 卡数；扩展维度按约定键如 `gpu_model:<model>`、`concurrency`；实际文件写入不在此预检内）。调用方必须按维度汇总本次请求（多 role/PVC 场景不能逐项分别用同一份 `used` 检查）。
  - 响应：`200` 返回 `QuotaDecision` 形状：
    ```json
    {
      "allowed": false,
      "project_id": "prj_01JA",
      "project_name": "LLM 推理",
      "version": 7,
      "violations": [
        {"dimension": "requests.nvidia.com/gpu", "used": 8, "limit": 8, "requested": 1, "excess": 1,
         "message": "项目 LLM 推理 的 GPU 配额已用 8/8 卡，本次需要 1 卡（超出 1 卡）"}
      ]
    }
    ```
    `limit` 为 `effective_limit`（即 `applied`，已含生效借用）；`allowed=true` 时 `violations=[]`（无预占、无状态变化）。
  - 错误：项目 namespace/配额未就绪 → 503 `not_ready`；rollout 未完成且无法确定有效上限 → 409 `quota_rollout_in_progress`；依赖不可用 → 503 `unavailable`。
- **内部 service-only（供 M7 / 后续服务复用，与 #671 §9.3 留口对齐）**：`POST /v1/internal/quota/check`（service-only，mTLS/service token）。请求可带 `namespace` 或 `project_id` + `owner_key` + `requests`（与 `QuotaRequest` 的 `Requests` 键一致）；响应同一 `QuotaDecision` 语义。**v1 中 M7 当前路径仍直接读 namespace `ResourceQuota` 预检，不依赖本接口可达性**；接口为后续 `QuotaProvider` / `QuotaReservation` 预留契约，不在 v1 引入预占。

### 5.3 申请/审批接口（OBO）

- `POST /v1/projects/{project_id}/quota-requests`：提交申请（项目成员）；返回申请单。
- `GET /v1/projects/{project_id}/quota-requests` / `GET /v1/quota-requests/{request_id}`：查询本项目管理申请（项目成员）或单条（申请人/管理员）；非项目成员不可见。
- `POST /v1/quota-requests/{request_id}/approve`：审批通过（org_admin / platform_admin）；body 含 `version`（申请快照/项目配额版本）与可选 `comment`；复用配额更新事务并返回 `202` + `operation_id`；版本冲突 409、rollout 冲突 409 `quota_rollout_in_progress`。
- `POST /v1/quota-requests/{request_id}/reject`：驳回（org_admin / platform_admin）；body 含 `comment`；返回申请单。
- `POST /v1/quota-requests/{request_id}/cancel`：申请人/管理员取消（仅 `pending`）。
- 所有接口支持 `Idempotency-Key`；响应带 `X-Request-Id`；写操作写审计。

### 5.4 数据结构增量

- IAM Quota 模块新增/扩展：
  - `project_quota_allocations`：保留 `desired/applied/used/version/rollout_state`；扩展保底/弹性/借用视图或关联表；
  - `quota_borrows`（借用记录：来源/金额/状态/时间/操作者）；
  - `quota_requests`（申请单状态机与关联 operation）；
  - `quota_resource_types` 扩展 `resource_key` 目录（含集群实际加速器）及可选型号元数据；
  - 复用 `quota_rollouts` 单项目 rollout 锁与 `operations` / `audit_events`。
- `ResourceQuota` 仍是派生执行面：`requests.cpu`、`requests.memory`、`requests.storage`、`requests.<resource_key>`，未申请/未启用维度显式写 `0`；`ResourceQuota` 上可保留项目 ID 标签用于关联与归属校验。

## 6. 权限与审计

| 操作 | 调用方 / 权限 | 审计 |
| --- | --- | --- |
| 读取项目配额 / 看板 | 项目成员（project_admin / project_user）或继承的 org/platform admin；非成员拒绝且不泄露存在性 | 读请求可按 IAM 策略记录/采样 |
| 提交配额申请 | 项目成员（project_admin / project_user） | 记录申请人、项目、维度、before/after 目标、理由、request_id |
| 审批 / 驳回申请 | org_admin / platform_admin | 记录审批人、意见、结果、源 IP、request_id |
| 修改 org/project 配额、借用/归还 | org_admin / platform_admin | 记录 before/after、版本、operation_id、结果 |
| 创建前准入预检 | 具备创建权限的项目成员（BFF OBO）；内部 service-only 供系统调用 | 拒绝结果可审计（控制面全量/敏感采样按 IAM 规则） |
| K8s ResourceQuota 派生与回写 | IAM K8s Controller（system） | 以 system 来源记录，不伪装为用户操作 |

- 撤权与角色继承遵循 M1 IAM：每次请求由 IAM 检查当前有效角色（撤权即时生效），SpiceDB 只保存资源归属，不参与角色判断；非成员错误形状不泄露资源是否存在。
- 审计记录字段沿用 IAM `audit_events`：`event_id, actor_id, actor_type, service_id, action, target_type, target_id, org_id, project_id, before, after, result, request_id, authz_version, ip, user_agent, created_at`；append-only、默认保留 90 天。

## 7. 失败模式与边界

| 场景 | 行为 |
| --- | --- |
| IAM 配额视图不可用 / namespace 未就绪 | 预检 fail closed（503 `not_ready`/`unavailable`），不按无限额度放行；已有运行负载不变。 |
| 配额 rollout 未完成（`desired > applied`） | 准入使用 `applied` 有效上限；返回 `quota_rollout_in_progress` / `not_ready`，不提前放行未生效额度。 |
| `ResourceQuota` admission 拒绝 Pod/PVC | 控制器/operator 识别 `exceeded quota`，写 `QuotaExceeded` 条件/事件与可读原因；恢复 `lastAcceptedReplicas`/0 并收掉多余副本；PVC 创建被拒按 `QuotaExceeded` 处理、停止 provisioning。 |
| 并发创建竞态（无 Reservation） | K8s 维度由 `ResourceQuota` admission 保证不超订，失败异步呈现；非 K8s 维度无原子兜底，见 [`quota-reservation.md`](quota-reservation.md) 后续增强。 |
| 删除资源 / 删项目 | 删除资源后 `ResourceQuota.status.used` 下降并由 IAM 回写；删除项目软删后不立即释放，namespace 删除且 `used=0` 后释放（IAM 文档 §7.3）。 |
| 审批/配置并发冲突 | 版本乐观锁冲突 409；同项目未完成 rollout 409 `quota_rollout_in_progress`；不静默覆盖或重复应用。 |
| 共享池借用耗尽 / 弹性上限超限 | 借用请求 422 `quota_exceeded`；项目有效上限不得超过 `elastic_limit`；归还期间 `used` 高于目标时保持 `waiting_for_usage_reduction`。 |
| 告警评估组件重启 | 告警状态持久化；重启后不重复发送已激活告警，恢复通知不丢失。 |

## 8. 测试与验收

单元测试 / 组件测试 / 真实集群验证：

- **配额模型与 API**：维度配置/读取、GPU `resource_key` 与型号边界、保底/弹性边界（0、恰好等于、超额、`elastic < guaranteed` 拒绝）、借用开关默认关闭/开启/归还状态机、组织不变量与单 rollout 拒绝、向后兼容旧请求体；存储维度为 `requests.storage`（含保留 PVC 占容量）。
- **准入预检与可读拒绝**：8 卡配额第 9 卡拒绝（提示项目名/维度/已用/上限/本次需求）、各维度通过/拒绝、零/无限额与缺失维度、rollout 未完成返回 `quota_rollout_in_progress`/`not_ready`、非项目成员/只读成员拒绝、多 role delta 汇总（不能逐项使用同一 `used`）。
- **释放与对账**：删除开发环境/卷后 `used` 回落与 IAM 回写；创建失败/回滚无残留；门户与 `ResourceQuota` 误差 0 卡；admission 拒绝回退（`lastAcceptedReplicas`/0）与事件/条件；M3 数据空间上传超 CephFS quota 返回 `DATA_SPACE_FULL` 且不改变项目 `ResourceQuota` 用量。
- **看板与告警**：使用率边界 89%/90%/100%/超额、极限 0/无限额/缺失源、触发去重、恢复通知、重启持久化、非成员拒绝、与准入口径一致。
- **申请审批**：状态流转、审批原子性与 rollout、版本/rollout 冲突、并发重复提交/审批、越权审批、跨项目不可见、审计字段完整性。
- **权限与审计**：非项目成员对所有读写接口一律拒绝且错误不泄露资源存在性；写操作审计完整；system 动作来源标记。
- **真实集群验证**：项目 8 卡配额下第 9 卡被拒绝；删除环境/卷后释放；门户与集群数字一致；≥90% 告警送达与恢复；申请→审批→生效全流程；借用/归还与 rollout 等待行为；M7 配额保护（预检 + admission 回退）回归。
- **后续版本留口**：用 fake `QuotaReservation` 验证接入 M7 路径时不改 ISVC API/evaluator/事件流程（与 #671 §13 对齐）。

## 9. 待决问题

| # | 问题 | 影响 / 需要谁确认 |
| --- | --- | --- |
| O1 | 保底/弹性/借用在 IAM 现有 `desired/applied/used` 与 OpenAPI 上的具体字段命名与兼容形态（`guaranteed`/`elastic_limit`/`borrow.enabled` vs 嵌套对象）；`org_quota_limits`/`committed` 公式如何纳入保底与活动借用。 | 需 IAM 配额 owner 与契约维护者确认后落到 OpenAPI。 |
| O2 | GPU 按型号：是否要求硬隔离；若要求，采用设备插件独立 resource key、DRA，还是放到后续 Reservation 账本；`GET /v1/quota/resource-types` 是否返回型号维度。 | 需 GPU 目录/M6 owner 与设备插件方确认。 |
| O3 | 项目级实际数据用量配额是否在后续版本引入：v1 遵循 M3 一期设计（`requests.storage` + 每 PVC CephFS quota，实际用量仅观测）；若产品仍要求「实际用量计入项目配额、上传前拒绝」，需 M3 上报 used bytes 并在上传路径增加准入/预占（或调整 CephFS 项目级配额），需 M3/M6 联合评审。 | 产品/架构确认；不阻塞 v1。 |
| O4 | 并发请求数配额与 CubeRouter 项目额度（#502 等）的责任边界：M6 是否只存模型与展示，限流/拒绝由 CubeRouter 执行。 | 需 CubeRouter/M6 owner 与 M7 O2 对齐。 |
| O5 | 自动借用策略（低峰期自动借/还）是否在 v1 之后实现；本期借用操作是仅管理员手动还是提供调度策略。 | 产品/架构确认。 |
| O6 | 后续版本 `ProjectQuota` / `QuotaReservation` CRD 的推进时机与 owner（见 [`quota-reservation.md`](quota-reservation.md)）。 | 下一阶段评审；不影响 v1 验收。 |
