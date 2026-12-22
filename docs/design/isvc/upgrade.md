# InferenceService 升级与版本线切换（讨论整理）

关联：M7 推理服务弹性伸缩（Epic `#495`、设计 `docs/design/isvc/scaling.md`）；PD 多副本与版本线变更设计 [`pd-multireplica.md`](pd-multireplica.md)；API 设计 [`api.md`](api.md)；目录路由设计 [`gateway.md`](gateway.md)。

本文整理 InferenceService 生产升级相关的现状、能力边界、零中断版本线升级的可行性讨论，以及「双 ISVC + CubeRouter 稳定模型别名/权重切流」的蓝绿方案草案。部分内容仍待评审定稿；本文不属于 M7 的实现范围（M7 只定义 `status.rollout` 期间自动伸缩暂停的交互约束）。

## 1. 目标与范围

- 说明同版本线更新与跨版本线升级的差异，以及当前代码/API 能做到什么。
- 记录慢启动模型（如启动约 10 分钟）在生产环境升级时的风险和可选升级方式。
- 评估在不修改 CubeStack 代码/API 的前提下，利用 CubeRouter 的模型别名与渠道权重实现不停服升级的可行性、前提与待决问题。
- 不涉及具体代码实现；未来若需要平台原生的并行新线池/切流 API，需另立设计。

## 2. 概念区分

### 2.1 扩缩容 vs 滚动更新

| | 扩缩容（Scaling） | 滚动更新（RollingUpdate / Rollout） |
| --- | --- | --- |
| 修改字段 | `spec.replicas` | Pod 模板（镜像、命令/参数、env、挂载、asset 内容等） |
| 行为 | 增加/删除 Pod 或 LWS 实例组；已有 Pod 不动 | 按更新策略逐步用新模板 Pod 替换旧模板 Pod |
| 服务影响 | 新增 Pod Ready 后加入 Endpoints | 旧 Pod 会被删除/重建，可能触发模型重新加载 |
| 本项目判定 | template-hash 不变、仅 replicas 变化 | template-hash 变化 |

说明：

- LWS 的 `spec.replicas` 是实例组数量，每组含 `groupSize` 个 Pod（leader + workers）；Deployment 的 `spec.replicas` 是 Pod 数量。
- `operator/internal/controller/apply.go` 的 `applyRoleWorkload` 按 `ai.cubestack.io/template-hash`（由渲染后的 Pod 模板、asset 内容、模型存储配置算出，不含 replicas）判断走 `updateWorkload`（滚动，`Progressing=Rollout`）还是 `scaleWorkload`（只改副本，`Progressing=Scaling`）。
- 模板变化时按依赖顺序等待 role 收敛再推进下一 role；已有依赖收敛门控，避免依赖未就绪时下游滚动。

### 2.2 同线更新 vs 跨版本线升级

- **版本线**：`InferenceRuntimeProfile` 的 `engine.version`（结合 GPU 目录解析出的构建线），如 `0.5.14`。同一版本线的镜像/entrypoint/配置变更属于同线更新；不同版本线之间是跨版本线升级。
- **PD 约束**：PD 服务的 prefill 与 decode 必须处在同一 `engine.version` 构建线，KV 交接才能配对；跨线混跑可能产生错误配对。因此 PD 的跨版本线升级不能简单依赖单个 Service 的滚动更新（`pd-multireplica.md` §7.1）。
- **ModelVersion**：具体模型权重版本（如 `deepseek-v4.1-flash-0731` / `-1207`）。更换 `modelRefs`（ModelVersion）与更换 `profileRef`（engine 版本线/运行配置）是两类变化：前者主要改变模型权重/存储（模板变化滚动），后者可能触发 engine 构建线变化（PD 进入 line-change 停流编排）。

## 3. 现有机制

### 3.1 每 role 的 RollingUpdate 可配置性

profile 的 `roles[].workload.rollout` 可配置 `maxSurge` / `maxUnavailable`：

```yaml
roles:
  - name: decode
    workload:
      rollout:
        maxSurge: 1
        maxUnavailable: 0
```

- 字段类型支持非负整数、百分比（≤100）或 `{{ overrides.* }}` 模板；写入 Deployment 的 `spec.strategy.rollingUpdate` 与 LWS 的 `spec.rolloutStrategy.rollingUpdateConfiguration`。
- 未声明时默认保持 `maxSurge: 0 / maxUnavailable: 1`（先删后建；replicas=1 时等价于停掉重建）。
- VAP + renderer（`resolveRollout`）校验：拒绝负数、超过 100% 的百分比，以及解析后两项同时为 0 的组合；违规报 `InvalidRollout`。
- LWS 的 `maxSurge: 1` 会多起**一整个实例组**（`groupSize` 个 Pod 及其 GPU），不只是多一个 Pod。
- `maxSurge` 需要额外的可调度 GPU/节点容量；`maxSurge: 1 / maxUnavailable: 0` 且无额外容量时，新 Pod 可能 Pending，旧 Pod 继续服务但滚动无法推进。
- 就绪探针必须反映「模型已加载、可服务」；否则新 Pod 过早 Ready 会提前接流。

### 3.2 PD 版本线变更编排（当前行为）

PD 服务的目标构建线与已应用构建线不一致时，operator 执行（`status.rollout`）：

1. **Draining**：endpoint role（PD 的 router）副本临时置 0，等待 router 全部 Pod（含 terminating）退出，停流；
2. **Upgrading**：更新 prefill/decode 到新模板/新线，按各自 RollingUpdate 策略替换，等待全部 Ready 且旧 generation 退出；
3. **Restoring**：恢复 router 副本并等待 Ready，清空 `status.rollout`，更新 `appliedEngineVersion`。

不变量：router 在 drain 后、prefill/decode 全部就绪前绝不恢复，即**不服务跨线配对**。线变更期间请求按停流窗口返回 503；自动伸缩/缩容到零在 `status.rollout != nil` 时暂停（M7 `scaling.md` UC5）。失败保持停流并报 `PDLineChangeFailed`，问题消失后继续推进。

当前 line-change 判定针对 PD 服务且只按 engine 构建线比较；非 PD 服务或同一构建线内的镜像/entrypoint 变化走普通滚动更新。

## 4. 生产升级场景与建议

### 4.1 同版本线兼容更新（非 PD，或 PD 同线更新）

- **有额外 GPU 容量**：配置 `maxSurge: 1 / maxUnavailable: 0`，先生成新 Pod/实例组，等其 Ready 后删旧 Pod，实现滚动期不中断；PD 同线场景需管理员确认新旧构建同属兼容构建线。
- **无额外容量、有多副本**：保持 `maxSurge: 0 / maxUnavailable: 1`（或按比例），用副本冗余换可用性；升级期间容量降级，慢启动时降级持续时间较长。
- **无额外容量且单副本**：原地滚动无法同时零中断和快速升级；需提前腾出额外 GPU，或安排维护窗口。
- 无状态 router 角色建议 `replicas >= 2`、`maxSurge: 1 / maxUnavailable: 0`（`pd-multireplica.md` §3.1）。
- 仅在真正兼容的同构建线内使用；把不兼容的新版本挂到同一构建线来绕过停流属于破坏兼容性契约，不作为跨版本线升级方案。

### 4.2 PD 跨版本线升级

- 按当前 line-change 编排，存在**停流窗口 ≈ 新 prefill/decode 启动到 Ready 的时间**。对启动约 10 分钟的模型，窗口约为 10 分钟以上。
- 缓解手段：镜像预拉取、模型缓存、提前准备 GPU 容量、选择维护窗口；停流窗口内请求返回 503。
- 回滚：切回旧 `profileRef` 后，同一 line-change 序列按新目标线重新 drain/upgrade/restore，仍需停流窗口。
- 该窗口受「PD 不混线」不变量约束，调整 `maxSurge` 不能消除。

### 4.3 非 PD 跨版本线升级

- 非 PD 服务的新旧 Pod 各自包含完整引擎与模型，不依赖 prefill/decode 跨 Pod 配对；模板变化走普通 RollingUpdate。
- 配置 `maxSurge: 1 / maxUnavailable: 0` 且有额外容量时可零中断；无额外容量时按 §4.1 降级处理。

## 5. 零中断版本线升级：当前代码/API 的可行性

### 5.1 单 ISVC 原地切换

- 保持 ISVC 名字/`route.modelName` 不变，修改 `spec.profileRef`（或 `modelRefs`）即可切换版本，**无需新建 ISVC**；客户端名称可保持稳定。
- 但 ISVC 只有一个 desired state，同一时刻只有一代 workload：
  - PD 跨 engine 版本线 → 触发 line-change 停流；
  - 同线模板变化 → 普通滚动，需额外容量与合适策略。
- 因此单 ISVC 原地切换无法做到跨版本线零中断或灰度。

### 5.2 两个 ISVC 并行（蓝绿预热）

- 用两个不同名字的 ISVC（旧线 `ds-0731`、新线 `ds-1207`）可以并行部署：新 ISVC 为首次创建，不触发 line-change；旧 ISVC 继续服务；等新 ISVC Ready 后再切流。
- 需要 **2 倍 GPU/配额**，直到旧池排空删除；每个 ISVC 内部仍是单线完整池，满足 PD 同线不变量。

### 5.3 当前 CubeStack API 的切流阻塞

- **目录路由 `route.modelName` 唯一**：同一共享路由（public/private 各自内）中 `route.modelName` 唯一，先占用者保留；新 ISVC 用同名会 `RouteReady=False, reason=ModelNameConflict`。同一目录模型名不能同时挂两个 ISVC。
- **无权重/灰度/别名**：共享 `AIGatewayRoute` 的 rules 由 operator 按全部已发布 ISVC 全量重建，每个规则只指向单个 `<isvc>-backend`（`Weight` 固定为 1）；没有多后端权重、灰度、别名对象；人工修改共享路由会被下一次 reconcile 覆盖。
- **public / private 路由独立**：同一 `modelName` 可分别存在于两条路由，但入口/访问面不同，不是同一入口的透明切换。
- **内部端点无稳定别名**：`<isvc>-<role>.<ns>.svc` 绑 ISVC 名；跨 ISVC 切换需改造客户端或平台外 LB/DNS。
- **改名/取消发布再发布非原子**：先撤旧再让新占用同一模型名会有失败窗口；没有原子切流与回滚 API。
- 结论：**不动 CubeStack 代码/API，无法做到平台原生的「稳定模型名 + 并行新线池 + 零中断原子切流」**。可以预热新池，但切流需要平台外组件/额外设计。

### 5.4 后续平台原生能力的需求（待独立设计）

若未来要在 CubeStack 内实现，需要至少覆盖：稳定模型别名/路由身份、多代际并行池（每池内部保持 PD 同线）、权重/灰度与健康切流、原子切换与回滚、旧池排空、双池期间配额/容量计量、状态/事件/审计/门户。形态可选：

- ISVC 内部引入 revision/多代际与流量配置；或
- 新增稳定模型别名/路由对象，指向一个或多个具体 ISVC 代际（更贴合当前「ISVC = 一次具体部署」的语义与命名/line-change 不变量）。

## 6. 讨论方案：双 ISVC + CubeRouter 蓝绿切换

### 6.1 方案概述

利用 CubeRouter 作为对外稳定模型名与流量切换层，CubeStack 只负责具体代际的 ISVC：

- **CubeStack 侧**：部署两个 ISVC，例如 `ds-0731`（旧 `ModelVersion` + 旧 profile）和 `ds-1207`（新 `ModelVersion` + 新 profile）。两者可发布成不同 `route.modelName`（或只提供内部 endpoint 给 CubeRouter）。新 ISVC 首次创建，不触发 line-change；等其 Ready 后接入流量。
- **CubeRouter 侧**：对外模型名 `ds-flash`；配置两个渠道分别指向旧/新 ISVC 入口，渠道的模型映射将 `ds-flash` 映射到对应 ISVC 的实际模型名（CubeStack 目录的 `route.modelName` 或引擎 served model name）。通过优先级/权重分配流量：
  - 初始可将新渠道权重设为 0 或很小（如 90/10 金丝雀）；
  - 验证通过后逐步提高新渠道权重至 100%，旧渠道权重降到 0 并禁用；
  - 观察期结束、旧池流量排空后删除旧渠道与旧 ISVC。
- 回滚：将权重/优先级切回旧渠道；旧 ISVC 在观察期内保持可用。

### 6.2 可行性与优点

- CubeRouter 现有能力包含：模型映射（客户端模型名 → 上游模型名）、同优先级渠道按权重随机分配、优先级选择、连续失败自动禁用、重试机制（具体阈值与重试行为需按部署核实）。
- 对 10 分钟冷启动模型：旧 ISVC 完全不滚动；新 ISVC 提前加载到 Ready 后才获得流量，**无需滚动更新或停流窗口**（双倍容量换取零中断）。
- 两个 ISVC 各自是单线完整池，PD 的 prefill/decode 同线不变量由每个 ISVC 内部保证；跨版本线只发生在 CubeRouter 渠道切换上。
- 不需要修改 CubeStack 代码/API，即可获得稳定别名、权重灰度、快速回滚。

### 6.3 前提与风险/待确认事项

1. **双倍资源与配额**：并行期间 GPU/配额约 2 倍；需与 M6 配额预占、M7 伸缩/容量预检配合；确认旧池释放时机。
2. **对外唯一入口与别名归属**：客户端需通过 CubeRouter 的 `ds-flash` 访问；直接访问 CubeStack 目录 `route.modelName` 的客户端无法获得别名/切流。需明确对外唯一模型入口，避免 CubeStack 目录名与 CubeRouter 模型名两套别名体系并存。
3. **网络与鉴权**：CubeRouter 渠道到 CubeStack 入口（Gateway 或内部 Service）需网络可达、鉴权明确；走 PD 内部端点时指向 router 角色 Service；跨集群需额外暴露与安全策略。
4. **上游模型名与协议对齐**：`model_mapping` 目标值必须与 CubeStack 入口期望的模型名一致（目录 `route.modelName` 或引擎 served model name）；OpenAI/Anthropic 协议与路径（如 `/v1/messages`）需确认 CubeRouter 渠道类型/翻译链支持。
5. **切流传播与在途请求**：CubeRouter 权重/优先级变更到 channel cache 生效有延迟；灰度期间同一模型请求随机落到不同版本（输出可能不同），需产品接受；旧渠道需等流量归零、在途请求排空（SSE 长请求）后再禁用/删除旧 ISVC。
6. **失败兜底**：确认 CubeRouter 重试与自动禁用阈值；新渠道异常时旧渠道能否作为 fallback；放量前需对新 ISVC 做就绪与冒烟验证。
7. **可观测性与计量口径**：CubeStack 监控/计量按 ISVC `ds-0731`、`ds-1207` 分开记录，CubeRouter 侧按 `ds-flash` 记账；需约定聚合/对账口径，以及 CubeRouter 用户/Key/权限与 M1/M6 项目体系的衔接。
8. **版本兼容与代际边界**：新 ISVC 独立验证 prefill/decode 版本线/权重一致；另注意当前 PD line-change 只检测 engine 构建线，换 `modelRefs`（同 engine 线、不同 ModelVersion 权重）走普通滚动而非停流，PD 权重版本是否需要同代际切换需进一步确认。
9. **适用范围**：该方案解决跨代际切换（蓝绿/金丝雀）；同一 ISVC 的同线小更新仍可由 RollingUpdate 完成，两者是互补关系。

### 6.4 操作流程草案

1. 创建新代 ISVC（新 `ModelVersion`/新 profile，命名如 `ds-1207`），等待 `Ready=True` 并做冒烟验证（含 PD 两侧）。
2. 在 CubeRouter 为 `ds-flash` 新增新渠道，配置模型映射到新 ISVC 上游模型名，设置低权重或备用优先级；开启/核对自动禁用与重试策略。
3. 监控错误率、延迟、输出质量；逐步提高新渠道权重，进行灰度。
4. 新渠道权重到 100% 后，旧渠道权重置 0/禁用，保留 fallback 观察期。
5. 确认旧渠道流量归零且在途请求排空后，删除旧渠道与旧 ISVC，释放 GPU/配额。
6. 任一步异常：将权重/优先级切回旧渠道；必要时禁用/删除新渠道与新 ISVC。

## 7. 待决问题

- 对外唯一模型入口归 CubeRouter 还是 CubeStack 目录（或两者如何分工）；稳定别名/权重能力长期放在哪一层。
- 若未来需要 CubeStack 原生并行新线池与原子切流，采用 ISVC 多代际还是独立别名/路由对象，API 形状与配额/事件/权限模型如何设计。
- PD 权重版本（`modelRefs`）切换是否也必须整代停流/蓝绿；line-change 判定是否只看 engine 线。
- CubeRouter 渠道管理与 CubeStack ISVC 生命周期是否要自动化联动（当前可能纯运维手工），以及审计/权限/计量如何打通。
- 灰度策略默认值（权重步长、观察时长、自动禁用阈值、是否保留旧池 fallback）。
