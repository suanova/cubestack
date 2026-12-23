# CubeStack Inference API 设计

本文档通过定义三个 CRD 在 Kubernetes 上部署和维护 LLM 推理服务：

- **InferenceService** (`namespaced`)：用户提交的服务部署请求
- **InferenceRuntimeProfile** (`cluster-scoped`) ：管理员验证过的运行配置组合
- **ModelVersion** (`cluster-scoped`)： 模型版本信息与存储配置

## 1. 架构总览

```
   (admin)                                 (user)
   assets (模板, immutable)        InferenceService (namespaced) 
        │                                        │ 
        ▼                                        ▼ 
   InferenceRuntimeProfile ◄──────┐       ModelVersion ◄─────────────┐
   (cluster-scoped)               │       (cluster-scoped)           │
        └────────────┬────────────┘────────────┘                     │
                     ▼                                               │
            inference-operator   ◄───────────────────────────────────┘
            解析 → 校验 → 渲染 → 创建
                     │
                     ▼
   用户 namespace 内生成的资源（全部带 ownerReference → InferenceService）:
     <isvc>-<role>            工作负载（LWS / Deployment / Service）
     <isvc>-<assets>          ConfigMap
     <isvc>-model-main[-<mv>] 模型的 PVC（单模型保持 <isvc>-model-main）

- assets 指模型服务需要的脚本，以 ConfigMap 保存于 cubestack-system namespace
- isvc 为 InferenceService 的缩写，<isvc> 表示 InferenceService 的名称
- role 为在 isvc 中定义的模型服务的工作负载
```


### 1.1 角色分工

| 角色 | 操作对象 | 职责 |
|---|---|---|
| 管理员 | `InferenceRuntimeProfile`、 `ModelVersion`、asset | 定义推理服务并维护模型目录与存储配置 |
| 用户 | `InferenceService` | 通过选择模型和 Profile 部署推理服务 |
| Operator | All | Reconcile 相关资源与维护资源状态 |

**核心原则**：管理员定义**经过验证的**推理服务配置，用户只能在**管理员授权的范围内**调整参数并部署推理服务。

## 2. 校验

校验分三层执行：对象的字段约束、对象的语义约束和引用对象间的存在性与兼容性。

### 2.1 分层

| 层 | 职责 | 工具 |
|---|---|---|
| L0 | 对象的字段约束：字段类型、required、枚举、静态格式与范围 | CRD structural schema |
| L1 | 对象自身语义：跨字段、同对象引用、命名规则、不可变约束 | Validating Admission Policy（VAP） |
| L2 | 引用对象间的存在性与兼容性、override 值、渲染合法性 | Controller + status conditions |

### 2.2 校验失败处理规则

- 发现失败后停止：L2 按渲染管线顺序执行。某一步失败后，Controller 不再创建或更新后续资源。
- 保留当前有效配置：校验或渲染失败的新配置不会写入集群；已存在的工作负载和创建资源保持上一次有效状态。对应的 condition 需要说明失败原因。

## 3. API 设计

### 3.1 ModelVersion

`ModelVersion`（`cluster-scoped`）：模型的唯一注册记录，承载兼容校验所需的模型属性与存储配置。

```yaml
apiVersion: ai.cubestack.io/v1alpha1
kind: ModelVersion
metadata:
  name: deepseek-v4-flash-w8a8-v1
spec:
  model: deepseek-v4-flash
  version: w8a8-v1
  architecture: deepseek_v4
  quantization: w8a8
  meta:
    launcherSpec: deepseek-v4-flash
  storage:
    strategy: HostPath
    hostPath:
      path: /workspace/wnma/model/DeepSeek-V4-Flash-FlexSMQ-AWQ-W8A8
    # Or:
    # strategy: Dynamic
    # dynamic:
    #   storageClassName: juicefs-model-cache
    #   subPath: models/deepseek-v4-flash/w8a8-v1
    #   capacity: 320Gi
    # Or:
    # strategy: Static
    # static:
    #   storageClassName: cephfs-model-static
    #   capacity: 2Ti
    # Or:
    # strategy: S3
    # s3:
    #   uri: s3://model-registry/deepseek-v4-flash/w8a8-v1
    #   credentialsRef:
    #     name: s3-model-registry-ro
```

#### 命名规则与不可变性

| 规则 | 内容 |
|---|---|
| 命名绑定（CREATE） | `.metadata.name == .spec.model + '-' + .spec.version`，或以 `<model>-<version>-` 为前缀（尾接区分后缀，见「同名内容的追加注册」）。|
| `spec` 不可变（UPDATE） | 通过 VAP 强制 `spec` 不可变（`object.spec == oldObject.spec`）。管理员需要变更模型内容时，必须创建新的 `ModelVersion` 对象。`metadata` 不受该规则限制，可继续用于维护 `annotation`、`label` 等可变信息。 |

**同名内容的追加注册**

同一份模型内容（`model` 与 `version` 均相同）可以有多个注册：内容在多个存储位置/方式各有一份（如 cephfs 的 `HostPath` 副本与 S3 副本）时，每个副本都需要一个能被 `InferenceService` 分别引用的 `ModelVersion`。首个注册使用裸名 `<model>-<version>`；追加注册在名字末尾加简短区分后缀，例如 `qwen38-27b-fp16` 之外再注册 `qwen38-27b-fp16-s3`。后缀是命名约定，平台不校验其内容——各注册区别的事实来源始终是 `spec.storage`；后缀也不进入内容寻址，`storage.s3.uri` 仍按 `<bucket>/<prefix>/<model>/<version>` 约定（见 S3 策略小节）。

**同名重建** 

VAP 校验无法防止 DELETE+CREATE 组合操作，平台允许该组合操作，管理员在删除操作前应检查 `ModelVersion` 的状态，（见删除正在使用的 ModelVersion）。`Static` 策略下还需注意存储侧残留：subvolume 的删除不在 `ModelVersion` 删除流程内，同名重建前必须确认同名 subvolume 已被清理，否则重建的服务会通过 `getpath` 挂载到旧数据。

#### 字段

| 字段 | 类型 | 校验规则 | 说明 |
|---|---|---|---|
| `model` | string | L0：必填 | 模型语义名称；与 `version` 一起决定 `metadata.name`（见命名规则）。 |
| `version` | string | L0：必填 | 模型版本。模型名称可能包含 `-`（如 `deepseek-v4-flash`），不能可靠地从 `metadata.name` 反向解析，因此必须显式保存在 `spec` 中，避免与对象名重复维护同一信息后出现不一致。 |
| `architecture` | string | L0：必填；L2：作为 InferenceRuntimeProfile `modelRequirements` 兼容校验的输入 | 模型的架构标识，来自 HuggingFace 或内部 `config.json` 中的 `model_type`，例如 `deepseek_v4` / `glm4`。当前在模型注册时记录，未来可由模型导入流程自动提取并填充；同时作为 `model.architecture` 提供给渲染上下文。 |
| `quantization` | string | L0：必填；L2：兼容校验输入 | 模型的权重量化方式，例如 `w8a8`。不同的量化方式可能需要特定的推理引擎和 GPU 才能正常运行，因此参与模型兼容性校验。 |
| `meta` | map | L0：可选 | 管理员维护的自由 map，用于处理厂商 launcher 所需名称与 `architecture` 不一致的情况。若 launcher 直接使用架构名，Profile 模板应直接引用 `{{ model.architecture }}`，避免重复维护同一信息。 |
| `storage.strategy` | enum（`HostPath`\|`Dynamic`\|`Static`\|`S3`） | L0：必填、枚举；strategy 与对应配置块 oneOf | 供给方式：`HostPath`（模型已预分发到节点）、`Dynamic`（controller 在用户 namespace 创建 PVC，由 StorageClass 动态供给；原 `PVC` 值在 v1alpha1 内更名为 `Dynamic`）、`Static`（引用管理员预建的 CephFS subvolume，controller 解析后渲染静态 PV/PVC，见下文 Static 策略小节）、`S3`（模型数据在 S3 对象前缀，引用传递 URI 与凭据，引擎自行拉取，见下文 S3 策略小节）。 |
| `storage.hostPath.path` | string | L0：绝对路径；仅 `strategy: HostPath` 时必填 | 预分发模型根目录；多机 `workload.group.size>1` 时要求组内全部节点已预分发该模型。 |
| `storage.dynamic.storageClassName` | string | L0：仅 `strategy: Dynamic` 时必填 | 引用平台管理员预先创建的 StorageClass（动态供给）。 |
| `storage.dynamic.subPath` | string | L0：仅 `strategy: Dynamic` 时必填 | 共享存储内的模型目录；同一 StorageClass 下按 `<model>/<version>` 组织。生效前提：动态供给出的卷能看到共享根目录及其中已预放的模型目录。 |
| `storage.dynamic.capacity` | Quantity (k8s) | L0：仅 `strategy: Dynamic` 时必填 | 创建 PVC 时写入 `spec.resources.requests.storage`。模型大小是否装得下由平台管理员在注册时保证，controller 不做校验。 |
| `storage.static.storageClassName` | string | L0：仅 `strategy: Static` 时必填 | no-provisioner StorageClass，作为静态 PV/PVC 的绑定匹配键。 |
| `storage.static.capacity` | Quantity (k8s) | L0：仅 `strategy: Static` 时必填 | 管理员声明的模型容量：渲染为静态 PV capacity 与 PVC request，并在解析时校验 `capacity ≤ subvolume quota`（见 Static 策略小节）。 |
| `storage.s3.uri` | string | L0：仅 `strategy: S3` 时必填、`s3://` scheme | 模型数据所在的 S3 前缀，约定 `<bucket>/<prefix>/<model>/<version>`（与存储单元命名不变量一致）。平台不供给数据通路：无节点预分发要求、任意节点可调度。引擎以 URI 为模型源直接拉取（vLLM/SGLang 系引擎对 `s3://` 源的原生支持），下载落点与缓存策略属引擎内部实现、平台不感知——Pod 每次重建均需重新拉取，下载与加载耗时计入服务启动时间，探针阈值与中断预算见 §4.3 与 §5.2。 |
| `storage.s3.credentialsRef.name` | string | L0：仅 `strategy: S3` 时可选 | 读取凭据 Secret 的名称，Secret 位于 `cubestack-system`（平台持有，应按 `uri` 前缀授予只读 scope）。缺省表示匿名读或依赖节点级身份。设置时 controller 将其复制为用户 namespace 的 `<isvc>-model-main-<mv>-credentials`（单一 distinct 模型时为 `<isvc>-model-main-credentials`） 并注入引用 `{{ model.credentialsPath }}` 的 role（见 S3 策略小节）；轮换 = 原地更新 Secret 内容（引用不变、不触发滚动），更换引用 = 新建 `ModelVersion`。 |

#### 存储与 PVC 创建规则

当 `storage.strategy` 为 `Dynamic` 或 `Static` 时，controller 在 `InferenceService` 所在的 namespace 中创建模型 PVC，并遵循以下规则。

- PVC 命名按 distinct 模型数：服务只有一个 distinct 模型时为 `<isvc>-model-main`；多于一个时每个模型一份 `<isvc>-model-main-<mv>`（同名模型恰好一份，按 MV 名去重）;
- PVC 设置 `ownerReference` 指向对应的 `InferenceService`;
- PVC 固定使用 `accessModes: [ReadOnlyMany]`；
- `InferenceRuntimeProfile` 中的 `mounts[]` 已规定模型卷必须以 `readOnly: true` 挂载，因此模型 PVC 不支持写入数据；
- 删除 `InferenceService` 时，Kubernetes 会根据 ownerReference 回收该 PVC；
- PVC 的创建和删除仅管理 PVC 对象本身，不影响底层模型数据。`Dynamic` 依赖其 StorageClass/存储的回收语义不随 PVC 删除回收共享数据（由平台管理员保证）；`Static` 由静态 PV 的 `Retain` 与 subvolume 生命周期保证。

**切换模型与 PVC 归属**：claim 名由 distinct 模型数决定，所以 `modelRefs` 的变更会重命名 claim。旧 claim 不随重命名删除——ownerRef 仍指向本服务，保留至服务删除（模型 PVC 不参与残留资源清理，见 §5.1）。**生成名归属本服务专属**：平台按 `<isvc>` 派生 PVC/Secret 名，两个不同服务（如 `svc-model-main-alpha` 单模型 与 `svc` 的模型 `alpha-model-main`）理论上可能派生出同名资源。Controller 对已存在的自有资源（ownerRef 指向本服务）才复用；同名但 controller ownerRef 指向**别的**服务（或没有 controller ownerRef）时，Provisioning 以 `Provisioned=False`（`PVCCreateFailed`/`SecretCopyFailed`，message 为 `not controlled by InferenceService`）失败并重试，绝不接管、更不删除他人资源——接管会在对方删除时被 GC 连带回收本服务仍在使用的卷。清理孤儿资源（残留资源清理，§5.1）同样按 ownerRef + `managed-by` 标签过滤，不会跨服务删除。由此：

- **单模型 → 异构**（A → {A, B}）：保留的 `<isvc>-model-main` 仍绑定 A 的存储，新增 `<isvc>-model-main-A` 与 `<isvc>-model-main-B`。`Static` 下新 claim 是新的消费者，按 Static 策略小节的规则各自需要一个 Available 静态 PV（一个 PV 只能绑定一个 PVC；同 rootPath 的多个 PV 语义等价，任一 Available PV 均可绑定）——PV 的创建主体属存储侧（§7 TODO），平台不自动补齐。
- **异构 → 单模型**（{A, B} → B）：期望名回到 `<isvc>-model-main`。若该服务曾以单模型形态存在过，保留的旧 claim 与期望名重名，而其存储身份仍属于当时的模型 A：`Static` 下 selector 指向 A 的 PV，与 B 不同 → `Provisioned=False, reason=StorageIdentityChanged`，直到删除并重建服务（替换路径是 §5.1 目标行为）；`Dynamic` 下 A 与 B 的 `storageClassName` 相同则复用该 claim——模型目录由 role 的 `subPath` 选择（共享根目录前提），存储类不同则同样 `StorageIdentityChanged`。服务若从未以单模型形态存在过（直接以 {A, B} 创建），`<isvc>-model-main` 是全新 claim，无冲突。凭据 Secret 副本没有该身份约束（内容按源重新同步），切换后自愈。

#### Static 策略 

`Static` 引用管理员/存储管理的 Controller 预建的专用存储单元（当前后端为 CephFS subvolume）。存储侧机制——供给流程、`getpath` 解析与 quota 读取、静态 PV 属性、平台常量与生命周期——由模型存储设计文档承载，本文只约定 API 契约：

- **粒度不变量**：一个 `ModelVersion` 对应一个存储单元，存储单元名 = `metadata.name`（`<model>-<version>`，或带区分后缀的追加注册形式，见命名规则），不设显式字段；与 `spec` 不可变一致——模型内容或存储变更 = 新建 `ModelVersion` = 新建存储单元。
- **`status.rootPath`**：存储侧解析出的真实路径（含存储生成的 uuid），按解析产物归 status 的约定由 controller 回显，不由管理员填写；服务渲染静态 PV 时消费。
- **`StorageResolved`（Static）**：存储单元可解析且满足声明——存在（`SubvolumeNotFound`）、quota 已设置（`QuotaNotSet`）、`spec.static.capacity ≤ quota`（`CapacityExceedsQuota`）、Ceph 不可达（`CephUnavailable`，退避重试）。
- **渲染契约**：controller 在用户 namespace 创建 ROX PVC（ownerRef → isvc），通过 `spec.selector` 匹配静态 PV 标签 `ai.cubestack.io/model-version: <mv-name>` 绑定（叠加 `storageClassName` 匹配）。Kubernetes 中一个 PV 只能绑定一个 PVC，因此同一 `ModelVersion` 的每个并发消费者各自需要一个静态 PV；同一存储单元的多个 PV 语义等价（同 rootPath、同 StorageClass），任一 Available PV 均可绑定。volumeMount 不带 `subPath`——存储单元即模型根目录（`subPath` 是 `Dynamic` 的卷内寻址字段，见 §4.5）。静态 PV 的创建主体与 Released 回收见 §7 TODO。

**配置变更与滚动更新**

- 模型存储配置会参与 `template-hash` 的计算，包括 `strategy` 以及对应配置块中的字段：`Dynamic` 为 `storageClassName`、`subPath`、`capacity`；`Static` 为 `storageClassName`、`capacity`；`S3` 为 `uri`（`credentialsRef` 不参与——凭据轮换是原地更新 Secret 内容，不应触发滚动）。
- 当模型存储配置发生变化时，渲染后的工作负载配置也会发生变化，因此按模板变更处理并触发滚动更新；上述滚动更新以 PVC 可原地变更为前提，`storageClassName` 变化、`capacity` 缩小等情形需要整体重建，处理规则见 §5.1。

#### S3 策略

`S3` 表示模型数据已就位于对象存储的某个前缀（`storage.s3.uri`）。与 `Static` 不同，平台**不供给数据通路**：没有 subvolume、静态 PV 那样的存储单元物化步骤，controller 只传递"位置 + 身份"（URI 与凭据），由推理引擎以 URI 自行拉取；引擎内部是否有缓存属引擎实现，平台不感知。本节（S3 直连，引擎按 URI 自行拉取）只约定 API 契约；存储侧设计（operator 配置段与凭据根约定、controller 存在性检查的自身凭据来源、带宽特征、数据完整性）需在模型存储设计中展开——该文档现有 §7 的 S3 懒加载缓存 CSI 是 **Static 契约的后端变体**，与本节是两条独立设计线，不可混读。endpoint、region 等平台坐标不进 `spec`（同 Static 的 CephFS 坐标约定）。

- **粒度不变量与完整性**：一个 `ModelVersion` 对应一个 `uri` 前缀。对象存储前缀可被覆盖，而 `spec` 不可变只是 API 对象属性——覆盖前缀数据对 API 层不可见，完整性兜底（revision 入前缀约定、manifest/etag 校验）归入模型导入管线（§7 TODO）。
- **`credentialsRef` 与轮换**：凭据 Secret 由平台在 `cubestack-system` 持有并按 `uri` 前缀授予只读 scope。轮换 = 原地更新 Secret 内容，引用名不变，不触发任何滚动；更换引用（换 bucket/凭据集）= 存储变更 = 新建 `ModelVersion`。因此该引用虽位于不可变的 `spec` 中，不与不可变约束冲突。
- **`StorageResolved`（S3）**：每次 reconcile 校验——`uri` 前缀可列举且**非空**（数据已就位；前缀不存在或为空对象均为 `DataNotFound`）；`credentialsRef` 设置时其 Secret 存在（否则 `CredentialNotFound`）；S3 不可达为 `S3Unavailable`（退避重试）。
- **渲染契约**：不生成模型 volume/volumeMount，`{{ model.path }}` 解析为 `spec.storage.s3.uri`（见 §4.5）。`credentialsRef` 设置时，controller 在服务 namespace 创建凭据 Secret 副本 `<isvc>-model-main[-<mv>]-credentials`（ownerRef → isvc，命名对齐模型 PVC；内容原样复制，平台不解释内容格式，约定单键 `credentials` 以便挂载为单文件），并注入引用 `{{ model.credentialsPath }}` 的 role（readOnly 挂载到平台固定路径）。声明 `mounts[]` 的 Profile 与 `S3` 策略的 ModelVersion 不兼容，在 `Resolved` 阶段拒绝（`ModelStorageIncompatible`）。
- **副本生命周期与同步**：controller 监听 `credentialsRef` 指向的源 Secret，内容变化时重新同步副本（副本 annotation 记录源名称与源 resourceVersion，并回显到 InferenceService 的 `status.model.credentials`，见 §3.3）；同步失败置 `Provisioned=False, reason=SecretCopyFailed`。凭据副本内容不参与 template-hash（轮换不触发滚动，见 §5.1）；与模型 PVC 一样不参与残留资源清理，保留至 isvc 删除时由 GC 回收。轮换对运行中 Pod 不即时生效：副本随源更新，但引擎通常在启动时读取凭据，运行中 Pod 保持旧凭据直至下次重启/重建；凭据被撤销时运行中 Pod 不感知，重启后才生效。删除 `ModelVersion` 不影响源 Secret 与桶内数据。副本与源 Secret 的绑定记录在 `InferenceService.status.credentialsCopies` 账本中：模型退出 `spec.modelRefs` 后，仍存在的副本按账本继续接收轮换，直到服务删除时由 GC 一并回收。

#### Status

ModelVersion 的 status 主要帮助管理员确认：

- 存储策略引用的外部资源是否可用（`Dynamic` 的 StorageClass、`Static` 的 subvolume 与 quota、`S3` 的数据前缀与凭据 Secret）？
- 当前有哪些服务正在引用该模型版本，是否适合删除或弃用？

```yaml
status:
  # 存储单元标识：仅 Static 为 controller 解析回显的真实路径（含 uuid）；Dynamic/HostPath/S3 为空
  rootPath: /volumes/models/deepseek-v4-flash-w8a8-v1/6f0e...
  usedBy:
  - namespace: project-a
    name: dsv4-flash-pd
  - namespace: project-b
    name: glm52-demo
  conditions:
  - type: StorageResolved
    status: "True"
  - type: InUse
    status: "True"
    reason: ReferencedByServices
    message: "Referenced by 2 InferenceService"
```

| 字段/条件 | 语义 |
|---|---|
| `rootPath` | 存储单元标识。仅 `Static` 策略非空：controller 通过 subvolume `getpath` 解析出的真实路径（含 uuid），供服务渲染静态 PV 使用；`Dynamic`/`HostPath`/`S3` 下为空（S3 无存储侧解析产物，`uri` 已在 spec 中，不回显）。 |
| `StorageResolved` | `Dynamic`：引用的 `storageClassName` 是否存在。`Static`：subvolume 是否可解析且满足声明——getpath 成功、quota 已设置、`spec.static.capacity ≤ quota`（reason 见 Static 策略小节）。`S3`：`uri` 前缀可列举、`credentialsRef`（若设置）指向的 Secret 存在（reason 见 S3 策略小节）。`HostPath` 恒为 `True`，因为 Controller 无法在集群范围内确认每个节点上的目录是否存在；相关错误会在服务的 condition 和 Pod 事件中显示。 |
| `usedBy[]` | 正在引用该 ModelVersion 的 InferenceService 列表。条目固定为 `{namespace, name}`，kind 为 `InferenceService`。Controller 会完整重建该列表；将来需要支持其他引用者时，可扩展为 `{group, kind, namespace, name}`。 |
| `InUse` | 是否存在引用该 ModelVersion 的服务。`True` 仅作为删除或弃用前的警告，不阻止删除。 |

#### 删除正在使用的 ModelVersion

在 `v1alpha1` 中不使用 `finalizer` 阻止删除正在被 InferenceService 引用的 ModelVersion。删除 ModelVersion 不会立即修改已经创建的 `LWS`/`Deployment`、`Service`、`ConfigMap` 等资源，因此现有 Pod 可以继续运行。Controller 只会在后续 reconcile 时重新解析 `modelRefs`。如果此时引用的 `ModelVersion` 已被删除，`InferenceService` 将显示：`Resolved=False, reason=ModelNotFound` 同时 Controller 不再创建或更新后续资源。

删除 `ModelVersion` 同样不触发任何存储侧清理：`Static` 策略的 subvolume 与静态 PV、`Dynamic` 策略的共享存储数据、`S3` 策略的桶内数据与源 Secret 均保持不变，由管理员按存储流程清理（自动化见 §7 TODO）。

因此，`v1alpha1` 中仅通过 `usedBy` 和 `InUse` 提示对象仍被引用，不阻止删除。管理员删除 `ModelVersion` 前，应根据 `usedBy` 确认没有服务仍依赖该版本。后续版本可以在不改变现有引用语义的前提下，通过 `finalizer` 增加对正在使用的 `ModelVersion` 的删除保护。

#### Controller 行为

Controller 监听 `ModelVersion` 及其引用关系的变化并维护 `ModelVersion` 的 `status`。

### 3.2 InferenceRuntimeProfile

`InferenceRuntimeProfile` (`cluster-scoped`)：经过验证的引擎、拓扑、启动脚本槽位和可配置参数的组合。Profile 只描述"怎么服务"——引擎、拓扑、probe、overrides、asset 槽位；不携带 GPU 事实与镜像：卡型由 InferenceService 选择，镜像与 entrypoint source 由 controller 通过 GPU 目录解析（§3.3、§4）。

```yaml
apiVersion: ai.cubestack.io/v1alpha1
kind: InferenceRuntimeProfile
metadata:
  name: sglang-dsv4-pd
  annotations:
    ai.cubestack.io/description: "SGLang PD Disaggregation"
spec:

  engine:
    name: sglang
    version: 0.5.14          # 可选：构建线；省略时跟随 GPU 目录

  modelRequirements:
    architectures: [deepseek_v4]
    quantization: [w8a8]

  vars:
    prefillHca: "mlx5_0,mlx5_1"
    decodeHca: "mlx5_0,mlx5_1"

  assets:
  - name: entrypoint        # 槽位：无 configMapRef，source 由 GPU 目录按构建解析
    mount:
      path: /scripts
      mode: 0755
  - name: prefill
    mount:
      path: /scripts/prefill
      mode: 0755

  overrides:
  - name: prefillReplicas
    type: integer
    min: 1
    max: 8
    default: 1
    description: "prefill LWS array"
  - name: decodeReplicas
    type: integer
    min: 1
    max: 16
    default: 1
    description: "decode LWS array"
  - name: groupSize
    type: integer
    enum: [1, 2, 4]
    default: 1
    description: "prefill/decode group pod counts"

  roles:
  - name: router
    dependsOn: [prefill, decode]   # 启动参数引用这两个 role 的 Service
    workload:
      kind: Deployment             # CPU-only 流量入口，无组概念
      replicas: 1
    podTemplate: {...}
    service:
      ports:
      - name: http          # endpoint.portName 默认引用的端口名
        port: 8001
        targetPort: http
      metricsPorts: [http]  # sgl-router: /metrics 与 API 共用端口，显式声明才纳入采集
  - name: prefill
    dependsOn: []
    workload:
      kind: LeaderWorkerSet
      replicas: "{{ overrides.prefillReplicas }}"
      group:
        size: "{{ overrides.groupSize }}"
        startupPolicy: LeaderCreated
    podTemplate: {...}
    service: {...}
  - name: decode
    dependsOn: []
    workload:
      kind: LeaderWorkerSet
      replicas: "{{ overrides.decodeReplicas }}"
      group:
        size: "{{ overrides.groupSize }}"
        startupPolicy: LeaderCreated
    podTemplate: {...}
    service: {...}

  endpoint:
    role: router
  readinessPolicy:
    requireAllRoles: true
```

#### 命名规则与不可变性

| 规则 | 内容 |
|---|---|
| 命名（CREATE） | 名称格式为 `<engine>-<profile>`，例如 `sglang-dsv4-pd`。`engine` 必须与 `spec.engine.name` 一致；`profile` 由管理员填写，用于说明模型兼容范围和拓扑，例如 `dsv4-pd`。VAP 校验名称前缀 `<engine>-`，且只在 CREATE 时校验：策略部署前创建的存量对象即使名称不带该前缀也仍可做 metadata 更新（`spec` 仍受不可变约束）。 |
| `spec` 不可变（UPDATE） | 通过 VAP 强制 `InferenceRuntimeProfile` 的 `spec` 不可变。修改运行配置时，管理员需要创建新的 `InferenceRuntimeProfile` 并使用新的名称（例如在名称末尾增加版本标识），再修改 InferenceService 的 `profileRef` 完成迁移。`metadata` 不受该规则限制，可继续用于维护 `annotation`、`label` 等可变信息。 |

**同名重建** 

VAP 校验无法防止 DELETE+CREATE 组合操作，平台允许该组合操作，管理员在删除操作前应检查 `InferenceRuntimeProfile` 的状态（见删除正在使用的 InferenceRuntimeProfile）。

#### 字段

##### engine

| 字段 | 类型 | 校验规则 | 说明 |
|---|---|---|---|
| `name` | string | L0：必填 | 引擎名，例如 `sglang` / `vllm`。用于 GPU 目录查询（`gpuTypes[].engines.<name>`）与 status 回显（`status.runtime.engine`）。 |
| `version` | string | L0：可选；L1：构建线格式 `^[0-9]+[.][0-9]+[.][0-9]+([-.][a-zA-Z0-9]+)*$`，且不含 MACA/厂商词（`maca`/`metax`/`nvidia`/`cuda`/`rocm`）；该 L1 规则在 CREATE 与 UPDATE 上都执行 | 引擎构建线（build line），例如 `0.5.14`、`0.5.12-h3-patch`；不携带 MACA 或厂商信息。省略 = 跟随 GPU 目录：该卡型上该引擎恰好一条构建线则用它，否则取目录条目的 `default`；没有 `default` 时由 Profile 的 asset 槽位名裁决（恰好一条构建的 `entrypoints` 声明了 Profile 的至少一个槽位），仍不唯一 → `Resolved=False, reason=EngineVersionRequired`；显式指定 = pin 到该构建线，目录中不存在时 `EngineVersionUnavailable`。显式指定只固定构建线，不固定线内构建：installer 更新该线映射的镜像或 entrypoint 时服务仍按模板 hash 滚动（§5.1）。版本是服务级事实：一个 PD 服务的全部 role 必须解析到同一条构建线（`PDVersionMismatch`）。 |

##### modelRequirements

`modelRequirements` 用于声明 `InferenceRuntimeProfile` 支持哪些模型架构和量化方式。Controller 在解析引用阶段校验（`Resolved`）：模型的 `architecture` 必须包含在 `architectures` 中，`quantization` 必须包含在 `quantization` 中。任一条件不满足时，服务会被标记为 `Resolved=False, reason=ModelIncompatible`，不会继续部署。

**为什么按架构限制**

- 不使用精确模型名：`InferenceRuntimeProfile` 的 spec 不可变。如果同一架构的微调版本（例如 `-instruct`）也需要单独创建 `InferenceRuntimeProfile`，维护成本高。
- 不使用宽泛的系列名：例如 `deepseek` 是产品系列名，不能说明技术兼容性。V2、V3、V4 的 `model_type` 分别为 `deepseek_v2`、`deepseek_v3`、`deepseek_v4`，彼此可能不兼容；推理引擎和厂商 launcher 也是按架构提供支持。
- 使用架构名：架构名来自上游 `config.json`，是引擎和 launcher 实际使用的兼容标识。管理员可以通过增减 `architectures` 列表中的项来控制支持范围。

**适用范围**

此校验只避免明显不兼容的模型组合，不保证模型一定能以当前 `InferenceRuntimeProfile` 的资源配置稳定运行。同一架构的不同尺寸模型（例如 flash 与 pro）可能因 `InferenceRuntimeProfile` 固定的 TP、GPU 数量或显存配置不足而发生 OOM。这类情况需要在发布时验证：为新的尺寸模型创建新的 `InferenceRuntimeProfile` 版本，先以不设置 `spec.route.aigatewayRouter` 的方式创建服务进行影子验证，确认就绪后再迁移。因此，`InferenceRuntimeProfile` 仍应按模型尺寸档维护；架构和量化校验负责阻止已知不兼容的模型进入部署流程。

##### assets[]

`assets[]` 定义 `InferenceRuntimeProfile` 使用的 `ConfigMap` 模板。每个 asset 是一个槽位，source 由 controller 依次确定：该服务解析出的构建声明了该槽位（`entrypoints[<asset.name>]`）时用构建的映射，并**覆盖** `configMapRef`；否则用 `configMapRef`；两者都没有 → `EntrypointNotFound`（§3.3、§4.4）。覆盖是服务级的：asset 对所有 role 生效，所以只要任一经解析出的构建声明了该槽位，它就替换 `configMapRef`。`custom` 引擎不采用构建声明的槽位映射（缺 `podTemplate.image` 时只向目录取镜像，§4.4）；所有 role 镜像都显式且每个 asset 都有 `configMapRef` 的非 PD 服务不解析构建。两者都不会发生覆盖。Controller 读取 `cubestack-system` 中的源 `ConfigMap`，以服务级变量渲染其 data，并在服务所在 `namespace` 创建副本。Pod 使用的是该副本，源 `ConfigMap` 不会被修改。

| 字段 | 类型 | 校验规则 | 说明 |
|---|---|---|---|
| `name` | string | L0：必填；L1：Profile 内唯一 | 该 asset 在 Profile 内的别名，供 `envFromAssets[]` 等引用；同时是 GPU 目录 `builds.<build>.entrypoints` 的槽位 key。渲染后的 ConfigMap 名称为 `<isvc>-<name>`。 |
| `configMapRef.name` | string | L0：可选；L1：声明时必须是合法的 ConfigMap 名（小写 DNS 子域，版本后缀可选） | 显式 source（custom 引擎或固定脚本的逃生口）。固定从 `cubestack-system` 读取，因此不需要也不允许指定 namespace。构建声明了该槽位时，source 取构建的映射并**覆盖**此值；构建未声明该槽位时使用此值；两者都没有 → `Resolved=False, reason=EntrypointNotFound`。 |
| `mount` / `envFrom` | object / bool | L0：二选一（oneOf） | `mount` 指定 `path` 和 `mode`，将副本作为文件挂载；`envFrom: true` 将副本中的键值作为环境变量注入。两种方式都对所有 role 的 Pod 生效。 |

**约束**

- 显式声明的源 ConfigMap 必须是合法的 ConfigMap 名（小写 DNS 子域；版本后缀可选，L1，VAP 只校验 `configMapRef`）；目录槽位解析出的 source 由 installer 维护，不经过该命名规则。
- 源 ConfigMap 必须设置 `immutable: true`（L2，`AssetsResolved` 对显式引用校验；VAP 无法查看其他对象）。
- ConfigMap 的 data 值可以使用 `{{ }}` 占位符。渲染时只能使用服务级上下文，不能使用 `role.*` 等 role 级变量，确保所有 Pod 得到相同的内容。
- Controller 校验解析出的源 ConfigMap 是否存在（L2，`Resolved`）；VAP 校验显式引用名称是否符合命名规范（L1）。

##### overrides[]

`overrides[]` 用于声明用户可以调整的参数。Profile 定义每个参数的名称、类型和取值范围；用户在 `InferenceService.spec.overrides` 中提供具体值。未提供的参数使用 `default`。

| 字段 | 类型 | 校验规则 | 说明 |
|---|---|---|---|
| `name` | string | L0：必填；L1：同一 Profile 内唯一 | 参数名称，也是用户在 `spec.overrides` 中使用的 key。 |
| `type` | enum | L0：必填、枚举（`integer` \| `string` \| `stringList` \| `boolean`） | 参数类型，决定 override 值的解析方式。`stringList` 的取值为字符串数组，解析后按原顺序以逗号连接成一个字符串（模板中直接通过 `{{ overrides.<name> }}` 引用），因此元素本身不能包含逗号；设置 `enum` 时按元素逐一校验。 |
| `enum` | list | L0：可选；L1：不能与 `min`、`max` 同时使用 | 可接受的值列表。`stringList` 为每个元素的可接受值。 |
| `min` / `max` | number | L0：可选；L1：与 `enum` 互斥 | 数值参数的最小值和最大值。 |
| `default` | scalar \| list | L0：可选；L1：设置 `enum` 时 `default` 必须属于 `enum`（`stringList` 为每个元素都属于 `enum`，VAP 校验）；`type` 符合性与 `min` / `max` 边界在 L2 解析时校验 | 用户未提供该参数时使用的值。 |
| `description` | string | L0：可选 | 向用户说明参数的用途和推荐取值。 |

**使用规则**

用户只能填写 Profile 中已声明的参数。Controller 会拒绝未知参数、类型不匹配的值，以及超出 `enum` 或数值范围的值；校验通过后，解析出的值可通过 `{{ overrides.<name> }}` 在 Profile 模板中引用。`stringList` 参数由此可以把多个值送入同一个模板字段（例如服务级 `spec.nodeSelector` 中用逗号分隔的多个 `key=value`）。

##### roles[] 公共字段

| 字段 | 类型 | 校验规则 | 说明 |
|---|---|---|---|
| `name` | string | L0：必填；L1：同一 Profile 内唯一 | role 名，作为引用锚点：`endpoint.role`、`dependsOn` 和模板 `{{ roles.<name>.* }}` 均按名引用；生成的资源名中也包含它（`<isvc>-<role>`）。 |
| `dependsOn` | list | L1：引用的 role 名必须存在；L2：依赖构成 DAG（拓扑排序时检测循环） | role 间的启动依赖，构成 DAG。Controller 按拓扑序创建并做就绪门控（见 §4.3）。 |

Profile 中**请求 GPU 的 role** 由 `podTemplate.resources.gpuPerPod` 字段是否存在定义，而不是渲染后的数值：该字段允许模板，渲染阶段已强制解析为正整数，因此"字段存在"与实际请求 > 0 张卡等价。InferenceService 的 `spec.gpuTypes` 必须恰好覆盖这个集合（§3.3）。

**PD 判定**：以角色 Service 的 `ai.cubestack.io/stage: prefill|decode` 标签为准（§3.2 `roles[].service.labels`）；未打标签的角色回退到名字恰好是 `prefill`/`decode` 的旧约定。`PDVersionMismatch`、`PDVersionUnverified`、`GPUInteropUnsupported` 校验与版本线变更编排都以该判定为准，因此多池 profile（`prefill-short` 等）只要打标签同样按 PD 校验。

##### roles[].podTemplate

`podTemplate` 是平台支持的 Pod 模板子集，不等同于原生 `PodTemplateSpec`。只允许下表中的字段，并提供 `gpuPerPod`、`mounts[]`、`envFromAssets[]` 等平台字段，以避免通过任意 `hostPath`、`initContainer` 或特权配置绕过平台约束。

**模板和运行期变量**

Controller 将此模板按 `workload.kind` 写入对应位置：`LeaderWorkerSet` 写入 `leaderWorkerTemplate.workerTemplate`（`leaderTemplate` 留空，由 LWS 继承该模板），`Deployment` 写入 `spec.template.spec`。因此，LWS 同一组的 leader 和 worker 使用相同的模板。Pod 之间的差异，例如 rank 或 leader 地址，必须使用 kubelet 或运行期注入的变量（如 `$(LWS_WORKER_INDEX)`），不能由 `{{ }}` 模板生成。启动入口不同的引擎（如 Ray head/worker）后续通过 `leaderPatch` 支持。

**渲染规则**

`command`、`args`、`env[].value`、`nodeSelector`、`labels`、`annotations`、`schedulerName` 和 `resources.extendedResources` 的字符串值都可以使用 `{{ }}`。可用变量仅限 `model.*`、`service.*`、`overrides.*`、`role.*`、`roles.<name>.*`、`profile.*` 和 `route.*`；其中 `schedulerName` 与 `resources.extendedResources` 不能与其他文本拼接，只能写完整字面量或单个 `{{ ... }}` 占位符，且仅允许 `overrides.*`（集群的调度器与扩展资源属于站点事实）。使用未知变量时，Controller 将设置 `Rendered=False`。字段名和 map 的 key 必须是字面量，不能使用模板。渲染完成后，Controller 会再次校验结果是否符合 Kubernetes 的格式要求。

| 字段 | 类型 | 校验规则 | 说明 |
|---|---|---|---|
| `image` | string | L0：可选 | 容器镜像。为空时由 GPU 目录注入该 role 解析出的构建镜像（`custom` 引擎同样如此：取目录中该卡型 `engines.custom` 的构建，§4.4）；有显式值时优先使用，且在该构建已被解析的非 `custom` 情形必须等于构建镜像，否则 `EntrypointBuildMismatch`（§3.3、§4.4）。 |
| `imagePullPolicy` / `workingDir` | - | — | 与 Kubernetes 含义相同。 |
| `imagePullSecrets[]` | list | — | 与 Kubernetes 含义相同，用于引用私有镜像仓库的拉取凭证。 |
| `serviceAccountName` | string | L0：可选，DNS-1123 subdomain（≤253） | 该 role 的 Pod 运行所用的 ServiceAccount。为空使用 namespace 默认账号；声明后 Controller 在 resolve 阶段校验该账号存在，不存在报 `Resolved=False, reason=ServiceAccountNotFound`（创建账号后由轮询自愈）。只声明账号，不隐含权限。与 `kubernetesAPI` 互斥（VAP）。 |
| `kubernetesAPI` | object | L0：可选；L1：与 `serviceAccountName` 互斥 | `{serviceDiscovery: bool}`。为 `true` 时 Controller 按 ISVC 代管发现所需的 RBAC：创建 ServiceAccount `<isvc>-<role>`、Role `<isvc>-<role>-endpointslices`（仅 `discovery.k8s.io/endpointslices` get/list/watch）与对应 RoleBinding，并把 Pod 的 `serviceAccountName` 设为该账号；role 移除或开关关闭时回收。同名对象已存在但不归本 ISVC 时报 `Provisioned=False, reason=ManagedRBACConflict`，不覆盖。 |
| `command` / `args` | list | — | 支持 `{{ }}` 渲染，也支持运行期的 `$()` 和 `${}` 变量。 |
| `env[]` | list | L0：`value` 与 `fieldRef` 二选一 | `{name, value}` 或 `{name, fieldRef}`。`value` 支持 `{{ }}` 和 `$()`；后者可引用通过 `envFrom` 注入的环境变量。 |
| `envFromAssets[]` | list[asset 别名] | — | 将渲染后的指定 ConfigMap 以 `envFrom` 方式注入 Pod。 |
| `resources` | object | L0：`extendedResources` 只能是逗号分隔的 `name=count` 对或单个 `{{ ... }}` 占位符（Pattern）。L2：渲染后每对须解析为域限定扩展资源名（`domain/name`）、不得与 `cpu`/`memory`/GPU 目录声明的任一 GPU 扩展资源名（`gpuTypes[].resource`）冲突，count 为正整数，否则 `InvalidOverride` | `{cpu, memory, gpuPerPod, extendedResources?}`。`cpu` 和 `memory` 写入 requests；`gpuPerPod` 按 GPU 厂商映射为扩展资源，并同时写入 requests 和 limits；`extendedResources` 是逗号分隔的 `name=count` 字符串，可整体引用 `{{ overrides.* }}`（`stringList` 每个元素一项），解析后每项同时写入 requests 和 limits（与 `gpuPerPod` 语义一致），用于 RDMA 等附加扩展资源；空值不注入任何资源。之所以是 string 而非 map：扩展资源名属于集群（站点用 IB 还是 RoCE、设备插件把它命名成什么），不是 Profile 的事实，而 map 的 key 不能模板化。 |
| `securityContext` | object | — | `{privileged?, runAsUser?, runAsGroup?}`。三个字段可分别设置。 |
| `terminationGracePeriodSeconds` | int | L0：可选，默认 30 | 需要等待连接摘流或 checkpoint 写入时可适当增大。 |
| `mounts[]` | list | L0：`model` 固定 `main`、`readOnly` 固定 `true` | 模型挂载声明：`{model: main, at: <容器内路径>, readOnly: true}`。Profile 指定容器内挂载位置，ModelVersion 指定模型的存储方式。仅卷类策略（`HostPath`/`Dynamic`/`Static`）声明；`S3` 策略以 URI 消费模型，不声明 `mounts[]`（§4.5）。 |
| `volumes[]` | list | L0：仅支持 Kubernetes Volume 的受控子集；每项 `at` 必填（`^/`），`emptyDir`/`hostPath` 二选一；`emptyDir.medium` 枚举 `""`\|`Memory`。L1：同一 role 内 `at` 唯一（VAP） | 附加卷，每项 `{name, at, emptyDir{medium?, sizeLimit?} \| hostPath{path}}`。Controller 为每项生成一个 volume 和一个**可写** volumeMount（挂到 `at`，与只读的模型/资产卷不同）。典型用途：`emptyDir{medium: Memory, sizeLimit: 8Gi}` 提供 `/dev/shm`（vLLM TP>1 的 SHM transport 需大于容器默认 64Mi），`hostPath` 挂 InfiniBand 设备。负 `sizeLimit` 由 K8s 原生 Pod 校验拒绝（工作负载创建时浮出）。 |
| `nodeSelector` | map | L0：可选 | 多机使用 HostPath 时，用于限定到已预分发模型的节点池。多个 role 共用的约束可引用 `{{ profile.vars.* }}`。只有管理员明确希望用户决定调度位置时，才应引用 `{{ overrides.* }}`。 |
| `schedulerName` | string | L0：可选；只能是完整字面量或单个 `{{ ... }}` 占位符（Pattern） | 指定放置 Pod 的调度器（如 volcano），为空时使用集群默认调度器。可整体引用 `{{ overrides.* }}`（如 `{{ overrides.scheduler }}`），让每个服务经 `spec.overrides` 选择调度器；仅允许 `overrides.*`，渲染结果为空时使用集群默认调度器。它只决定"谁来选节点"，不改变 Pod 上的 `nodeSelector`、型号约束等放置条件；没有调度器响应该名字不会报错，Pod 会一直 Pending，只能从 `PodScheduled` condition 看出未被放置。 |
| `ports[]` | list | — | 容器端口：`{name, containerPort}`。 |
| `probes` | object | L0：仅支持 `httpGet` / `tcpSocket` / `exec`（三者取一） | `startup`、`readiness`、`liveness` 探针，以及 `path`、`port`、`command`、`periodSeconds`、`timeoutSeconds`、`failureThreshold`、`initialDelaySeconds`。大模型启动较慢时，应设置足够大的 `failureThreshold`，例如 180。`exec` 在容器内运行命令、退出码 0 为通过，是唯一能在组内按运行期角色分流的探针类型：`LeaderWorkerSet` 组里 worker 跑引擎的 headless 侧、不监听任何固定端口，唯有 `exec`（配合 `$(LWS_WORKER_INDEX)` 这类运行期变量）能表达它的就绪——用 `httpGet` 会让 worker 永远不就绪，而组就绪要求 leader 与 worker 都就绪。 |
| `hostNetwork` / `dnsPolicy` | - | L1：启用 `hostNetwork` 时，`dnsPolicy` 必须为 `ClusterFirstWithHostNet` | 与 Kubernetes 含义相同。典型动机是 GPU role 的 RDMA/bootstrap 数据面（如 PD 分离的 prefill/decode，见部署基线）；纯 HTTP 入口 role（如 router）不应使用——其流量经 Service 与网关转发，不依赖节点 IP。启用 `hostNetwork` 时 Controller 自动把 `ports[].containerPort` 回填为 `hostPort`，使调度器能对 host 端口记账；注意固定端口意味着同节点端口独占：绑定相同端口的两个实例（即使属于不同 InferenceService）不能调度到同一节点。 |
| `labels` | map | L0：可选；L1：禁止 `ai.cubestack.io/*` 前缀 | 原样传递给 Pod。可供 NetworkPolicy、admission webhook、Kyverno 或计费系统按标签选择 Pod；若与 Controller 生成的 selector 标签冲突，以 Controller 的值为准。 |
| `annotations` | map | L0：可选 | 原样传递给 Pod。Profile 可在此定义 Prometheus 注解和端口，也可填写外部平台所需的注解。 |

**hostPort 回填的边界**：`hostNetwork` 开启时的自动回填只覆盖显式声明在 `ports[]` 中的端口。引擎在运行期监听但未声明的端口（例如厂商 launcher 隐式使用的 bootstrap/管理端口）不会被调度器记录，同节点仍可能冲突。因此使用 `hostNetwork` 的 Profile 必须把引擎实际监听的端口全部声明在 `ports[]` 中；Controller 无法自动发现遗漏，这属于 Profile 的运维约束。

##### roles[].service

`service` 定义当前 role 的 Kubernetes Service。Controller 为**声明了 `service` 字段**的 role 创建名称为 `<isvc>-<role>` 的普通 Service（Kubernetes 拒绝无端口的 ClusterIP Service，因此未声明 `service`——即没有端口列表——的 role 不生成 Service）；其他 role 可通过 `{{ roles.<name>.serviceName }}` 获取该 Service 名称并访问它。`endpoint.role` 的 L1 规则要求端点 role 必须声明 `service`，因此端点 Service 总是存在。

| 字段 | 类型 | 校验规则 | 说明 |
|---|---|---|---|
| `ports[]` | list | L0：`{name, port, targetPort}` | Service 端口列表。`targetPort` 可以直接引用 `podTemplate.ports[]` 中定义的容器端口名。 |
| `headless` | bool | L0：可选 | 设为 `true` 时，额外创建无头 Service `<isvc>-<role>-hl>`（`ClusterIP: None`），供需要直接发现各个 Pod 的场景使用。 |
| `labels` | map | L0：可选；L1：禁止平台保留键（`ai.cubestack.io/inference-service`、`ai.cubestack.io/role`、`ai.cubestack.io/profile`、`ai.cubestack.io/managed-by`、`ai.cubestack.io/engine-version`、`ai.cubestack.io/headless`）；`ai.cubestack.io/stage` 只允许 `prefill`/`decode` | 附加到该 role 的 ClusterIP Service（因此进入其 EndpointSlice），供发现型 router 按标签选择。平台标签冲突时平台值优先；headless 兄弟 Service 不合并这些标签（其 EndpointSlice 含全部 worker）。`ai.cubestack.io/stage` 是 PD 阶段标签（§3.3 PD 判定）。 |
| `metricsPorts` | list | L0：可选；元素为非空 Service 端口名，去重（`listType=set`） | 需要抓取 `/metrics` 的 Service 端口名，应指向 `ports[].name`；不存在的端口名不会产生 target（不报错，指标缺失）。每个列出的端口都会生成一条 ServiceMonitor endpoint；声明了至少一个端口的 role 即使同时是 `endpoint.role` 也不会被排除。旧 Profile 不声明时行为不变：仅按 `endpoint.portName` 抓取且仍排除共享同名端口的 endpoint role。sgl-router 的 `/metrics` 与 API 共用 `http` 端口，因此写 `metricsPorts: [http]`。 |

##### roles[].workload

`workload` 定义当前 role 的实例数量和组内拓扑。v1 支持两种 kind：

- `LeaderWorkerSet`：承载模型推理的 role。每个实例组由一个 leader 和若干 worker 组成；`group.size: 1` 表示单 Pod 组。
- `Deployment`：无组概念的辅助 role，如 PD 分离的 router（CPU-only 流量入口，不承载模型、不占 GPU），每个 replica 是独立 Pod。

| 字段 | 类型 | 校验规则 | 说明 |
|---|---|---|---|
| `kind` | enum | L0：必填、枚举（`LeaderWorkerSet` \| `Deployment`）；L1：`kind` 与子字段的 oneOf（`LeaderWorkerSet` ⇒ `group` 必填；`Deployment` ⇒ 仅允许 `replicas`，出现 `group` 将被拒绝） | 工作负载类型，由 Controller 使用固定映射创建对应资源。`workload` 下可用的子字段由 `kind` 决定。 |
| `replicas` | int \| template | — | `LeaderWorkerSet` 时为实例组数量，`Deployment` 时为 Pod 数量。可使用 `{{ overrides.* }}` 模板，让管理员明确声明的参数控制副本数。 |
| `rollout` | object | L0：可选；L1：值须为非负整数、整数百分比或单个 `{{ ... }}` 占位符，且字面量不可同时为 0；L2：解析后不可同时为 0（`InvalidOverride`→ 渲染期 `InvalidRollout`） | `{maxSurge, maxUnavailable}`，写 Deployment 的 `strategy.rollingUpdate` 与 LWS 的 `rolloutStrategy.rollingUpdateConfiguration`。支持 `{{ overrides.* }}` 模板；未声明时保持 `0/1`（先杀后建）。peer bootstrap 的 router 需要 `maxUnavailable: 0` + `maxSurge: 1`。 |

**`workload.group`（仅 `kind: LeaderWorkerSet`，必填）**：

| 字段 | 类型 | 校验规则 | 说明 |
|---|---|---|---|
| `size` | int \| template | L0：必填 | 每个实例组的 Pod 数量，包含 leader。可使用 `{{ overrides.* }}` 模板；值为 1 时为单 Pod 组。 |
| `startupPolicy` | enum | L0：v1 固定 `LeaderCreated` | 组内启动顺序：`LeaderCreated` 即先创建 leader，再创建 worker。 |

**更新策略**：默认 `LeaderWorkerSet` 为 `rolloutStrategy: RollingUpdate{maxSurge: 0, maxUnavailable: 1}`，`Deployment` 为 `strategy: RollingUpdate{maxSurge: 0, maxUnavailable: 1}`——先杀后建、不并发绑定 host 端口，即使 podTemplate 启用 hostNetwork 固定端口也同样安全（前提是 `hostPort` 已声明，见 `podTemplate.hostNetwork` 字段说明）。role 可通过 `workload.rollout` 覆盖两者。`replicas = 1` 时两种 kind 的默认更新都等价于全停重建。更新中断影响见 §5.2。

##### roles[].nodeSelector

`roles[].nodeSelector`（可选，string）为该 role 追加节点选择标签对，用于 PD 分离等逐 role 调度场景，例如 prefill 与 decode 位于不同节点池，或同一 vendor 的不同型号分别钉定到不同 role。

| 规则 | 内容 |
|---|---|
| 语法 | 与 Profile 级 `spec.nodeSelector` 相同：逗号分隔的 `key=value` 字面量列表或单个 `{{ overrides.* }}` 占位符；其它模板命名空间仍被拒绝。L2 渲染后每一项都须解析为合法 K8s label 键值对，否则 `InvalidOverride`（错误信息带 role 名）；空值不注入任何选择器，因此可以安全地把它绑定到一个默认为空的 override（`stringList` 的默认空列表同样如此）。 |
| 合并顺序 | 在 `podTemplate.nodeSelector` 与 Profile 级 `spec.nodeSelector` 之后并入，同一 key 冲突时以本字段为准；同一个 key 有多个值时追加 required `nodeAffinity` 的 `In` 表达式；随后与按 `gpuTypes` 解析出的 GPU 类型钉定一并做冲突检查（`ModelSchedulingConflict`）。 |
| 作用范围 | 只作用于声明它的 role；服务级 `spec.nodeSelector` 仍作用于全部 role，本字段只能在它的基础上追加或覆盖单个 key，不能移除它。 |
| 典型用法 | PD 分离 Bundle 声明 `prefill_nodeSelector` / `decode_nodeSelector` 两个 override（节点池），分别由 prefill 与 decode role 的 `nodeSelector` 模板引用；GPU 型号不再经 override 选择，由 InferenceService 的 `spec.gpuTypes` 按 role 指定。门户把 scalar 的 `*_nodeSelector` 渲染为节点下拉、把 `stringList` 的渲染为节点多选，用户只需选择节点，由门户自动写入 `kubernetes.io/hostname=<node>`。 |

##### 其他字段

这些字段作用于整个 Profile，而不是单个 role。

| 字段 | 类型 | 校验规则 | 说明 |
|---|---|---|---|
| `vars` | map | L0：可选 | 管理员定义的模板常量。可在模板中通过 `{{ profile.vars.<key> }}` 引用，适合存放多个 role 共用的配置。 |
| `endpoint.role` | string | L0：必填；L1：必须存在于 `roles`，且该 role 须定义 `service` | 作为服务对外端点的 role 名称。Controller 以该 role 的 Service 作为内部端点（InferenceService 的 `status.endpoint.internal`）；设置 `spec.route.aigatewayRouter` 时，它同时是模型目录条目的后端（目录对象的 endpoints 指向该 Service）。渲染后 Service 的可解析性由 `EndpointReady` 校验（见 §3.3）。 |
| `endpoint.portName` | string | L0：可选，默认 `http`；L2：渲染后须存在于端点 Service 的端口中（`EndpointReady`） | 对外端点使用的 Service 端口名，与 `endpoint.role` 一起确定目录条目后端的端口。 |
| `readinessPolicy.requireAllRoles` | bool | L0：v1alpha1 固定 `true` | 服务就绪条件的聚合方式：所有 role 的工作负载和 Pod 都就绪后，InferenceService 才会标记为 Ready。 |
| `nodeSelector` | string | L0：可选；只能是逗号分隔的 `key=value` 字面量列表或单个 `{{ ... }}` 占位符（同 `podAntiAffinity.policy`，用 pattern 而非 `enum`：精确匹配会在 CREATE 时拒绝占位符）；L2：渲染后每一项都须解析为一个合法 K8s label 键值对，否则 `InvalidOverride` 且 Rendered=False；若该键是厂商型号 label 而与某个 role 解析出的 GPU 类型不一致（多值时为全部值都不包含它，即无交集），则 `ModelSchedulingConflict` | 服务级节点选择：若干 `key=value` 标签对，声明一次即并入**全部 role**。之所以是 string 而不是 map，是因为标签的**键属于集群、不属于 Profile**——站点把 GPU 节点分成若干资源池，池名是站点的事实，Profile 作者无从预知，且 Profile 的 `spec` 一经创建不可修改；而 `podTemplate.nodeSelector` 的键由 Profile 作者写死，map 的 key 也不参与模板渲染（§3.2）。同一个 key 只有一个值时写入 PodSpec `nodeSelector`；同一个 key 有多个值时写入 required `nodeAffinity` 的 `In` 表达式（`nodeSelector` 的 map 无法表达“或”）。取值从集群自身读取（`kubectl get nodes --show-labels`），**默认为空 = 不注入任何选择器**，与本字段引入前的调度行为完全一致；因此它只能收窄可选节点集。门户把绑定到该 override 的 `nodeSelector`（scalar）渲染为节点下拉、`stringList` 渲染为节点多选：用户只需选择节点，由门户自动写入 `kubernetes.io/hostname=<node>`，无需手工填写标签对。与 `podTemplate.nodeSelector`、`roles[].nodeSelector` 和 GPU 类型钉定按 K8s AND 语义合并（§3.3）。一个服务只有一个该值；需要按 role 区分时使用 `roles[].nodeSelector`（见上）。 |
| `podAntiAffinity` | object | L0：可选；`topologyKey` 必填且为合法 K8s label key；`policy` 可选，只能取 `required`/`preferred`/`none` 之一或单个 `{{ ... }}` 占位符（不能是 `enum`——精确匹配会在 CREATE 时拒绝占位符，故用 pattern 校验）；L2：`policy` 渲染后须解析为三者之一，否则 `InvalidOverride` 且 Rendered=False（不回退为 `required`） | 同服务 Pod 反亲和：`{policy, topologyKey}`。`policy` 选择强度：`required`（硬约束，`requiredDuringSchedulingIgnoredDuringExecution`，**默认值**，也是本字段引入前的行为）要求本服务**全部 role** 的 Pod（leader/worker、跨组、跨 role）在声明的拓扑域内互不共置；`preferred`（软约束，权重 100）在拓扑域足够时同样分散，域不足时允许共置，不会为等空闲节点而 Pending；`none` 不注入任何反亲和项。声明一次，Controller 将其注入每个 role 的 PodSpec。labelSelector 由平台固定为本服务（`ai.cubestack.io/inference-service`），不可自定义——用于多副本组异机/异域散布；单副本无效果。与 GPU 类型钉定的 nodeSelector/nodeAffinity（§3.3）按 K8s AND 语义叠加：`none` 只移除反亲和项，不影响 nodeAffinity。`policy` 可写模板（如 `{{ overrides.replicaPlacement }}`）交由 override 控制。`topologyKey` 在 `none` 下必填但不起作用。 |

#### Status

InferenceRuntimeProfile 与 ModelVersion 都是由管理员注册、供 InferenceService 引用的配置对象。它们的 status 主要说明两件事：

- Profile 引用的资源是否仍然可用？
- 当前有哪些服务正在引用该 Profile，是否适合删除或弃用？

```yaml
status:
  usedBy:
  - namespace: project-a
    name: dsv4-flash-pd
  - namespace: project-b
    name: glm52-demo
  conditions:
  - type: AssetsResolved
    status: "True"
  - type: InUse
    status: "True"
    reason: ReferencedByServices
    message: "Referenced by 2 InferenceService"
```

| 字段/条件 | 语义 |
|---|---|
| `AssetsResolved` | Profile 的显式 asset 引用是否可用。每个声明了 `configMapRef` 的 asset，其源 ConfigMap 都必须存在于 `cubestack-system` 且设置 `immutable: true`；否则为 `False`，reason 为 `AssetNotFound` 或 `ConfigMapNotImmutable`（包括源 ConfigMap 被错误删除的情况）。无 `configMapRef` 的 asset 是目录槽位，source 按服务从 GPU 目录解析，不在本 condition 检查范围内；profile 没有显式引用时恒为 `True`。此 condition 不依赖服务存在，可提前发现问题。服务解析时仍会再次校验解析出的源 ConfigMap，避免读取和使用之间源对象被删除。 |
| `usedBy[]` | 正在引用该 Profile 的 InferenceService 列表。Controller 基于 `InferenceService.spec.profileRef` 维护该反向索引。 |
| `InUse` | 是否存在引用该 Profile 的服务。`True` 仅表示警告，不阻止删除；条目格式与 ModelVersion 的 `usedBy` 一致，kind 固定为 `InferenceService`。 |

#### 删除正在使用的 InferenceRuntimeProfile

删除 `InferenceRuntimeProfile` 不会立即修改已经创建的 LWS/Deployment、Service、ConfigMap 等资源，因此现有 Pod 可以继续运行。`InferenceRuntimeProfile` 仅在 Controller 后续 reconcile 时用于解析和渲染配置；此时如果找不到 Profile，服务会显示 `Resolved=False, reason=ProfileNotFound`，且不会继续更新。更重要的是，`InferenceRuntimeProfile` 是升级和回滚的版本引用：删除旧 `InferenceRuntimeProfile` 后，服务在升级失败时无法再切回原来的配置。因此，删除前除了确认 `InUse=False`，还应确认它不再是任何服务的回滚目标。`v1alpha1` 与 `ModelVersion` 一样，只提供警告和运维约束；`finalizer` 留待后续实现。

#### Controller 行为

Controller 监听 `InferenceRuntimeProfile` 及其引用关系的变化并维护 `InferenceRuntimeProfile` 的 `status`。

### 3.3 InferenceService

`InferenceService` (namespaced)：选模型、选套餐、调整授权范围内的参数、决定要不要公开发布。

```yaml
apiVersion: ai.cubestack.io/v1alpha1
kind: InferenceService
metadata:
  name: dsv4-flash-pd
  namespace: project-a
spec:
  modelRefs:                 # 每个 role 服务的模型；key 必须是 Profile 的 role
    prefill: deepseek-v4-flash-w8a8-v1
    decode: deepseek-v4-flash-w8a8-v1
  profileRef: sglang-dsv4-pd
  gpuTypes:                  # 每个 GPU role 的卡型；key 集合必须等于 Profile 的 GPU role 集合
    prefill: MXC550
    decode: MXC550
  overrides:
    prefillReplicas: 1
    decodeReplicas: 2
    maxModelLen: 131072
  route:
    aigatewayRouter: cubestack-ai-gateway   # public；private 用 cubestack-ai-gateway-private
    modelName: dsv4-flash     # 目录模型名：客户端请求体的 model 字段填该值
    paths:                    # 目录上暴露的客户端路径；省略 = 全部
      - /v1/chat/completions
      - /v1/messages
    timeoutSeconds: 0         # 0 = 不设总时长上限（默认；控制台不再设置）
    idleTimeoutSeconds: 300   # 无进展上限（默认；控制台不再设置）
```

异构权重（如 prefill 用 W4A8、decode 用 W8A8-int8）只体现在 `modelRefs` 的条目上：每个条目引用一个独立的 ModelVersion，Profile 的 `modelRequirements` 必须同时接受两者。

```yaml
spec:
  modelRefs:
    prefill: deepseek-v4-flash-w4a8-v1
    decode: deepseek-v4-flash-w8a8-int8-v1
```

#### 字段

| 字段 | 类型 | 校验规则 | 说明 |
|---|---|---|---|
| `spec.modelRefs` | map[string]string | L0：必填、`MinProperties=1`、`MaxProperties=16`；L1：key/value 非空，value 为对象名格式；L2：① key 必须是 Profile 中存在的 role，② 所有条目必须同属一个 `spec.model`，③ 声明了 `podTemplate.mounts[]` 的 role 必须有条目（以上 `ModelRefMismatch`），④ 每个条目引用的 ModelVersion 都存在（`ModelNotFound`） | 每个 role 服务的 ModelVersion：`{<role>: <ModelVersion 名>}`。没有默认值——异构场景漏列 role 必须显式失败，而不是静默回落到别的权重。ModelVersion 的 spec 不可变，修改某个条目就是该 role 的模型版本切换。role 上下文中的 `{{ model.* }}` 按该 role 的条目解析；服务级上下文（asset data、`status.model`）只在全服务只有一个 distinct 模型时有定义（见 §4.5），且 asset data 中只有模型属性可用——`{{ model.path }}`/`{{ model.credentialsPath }}` 是 role 作用域变量，在 asset data 中引用为 `PhaseViolation`。 |
| `spec.profileRef` | string | L0：必填、对象名格式；L2：引用存在性（`Resolved`） | 引用 InferenceRuntimeProfile。Profile 的 spec 不可变，因此修改此字段就是切换运行配置版本，用于升级或回滚。 |
| `spec.gpuTypes` | map[string]string | L0：可选、`MaxProperties=16`；L1：key/value 非空，value 不含 `*`/`?` 通配符；L2：key 集合必须**恰好等于** Profile 中请求 GPU（声明了 `podTemplate.resources.gpuPerPod`）的 role 集合，value 必须命中 GPU 目录（`Resolved`） | 每个 GPU role 的卡型：`{<role>: <具体型号>}`，例如 `{prefill: MXC550, decode: MXC900}`。value 必须是具体产品型号而不是目录 pattern；解析链为 `gpuTypes` → GPU 目录条目（`resource`/`productLabel` 与构建）→ 引擎构建（`engine.version` 构建线）→ per-role 镜像与 entrypoint 槽位（§4.1）。缺 key 或多 key（含 CPU-only role）→ `GPUTypeMismatch`；空值或通配 → `GPUTypeInvalid`；未命中目录或匹配歧义 → `GPUTypeNotFound`。全 CPU 的 profile 必须为空（省略），且所有 role 必须显式声明 `image`、所有 asset 必须显式声明 source（此时没有构建可供继承或解析）。 |
| `spec.overrides` | map | L2：key 和 value 对照 Profile 的 `overrides[]` 声明校验（`Rendered`），未知 key 或不合法的值在 reconcile 时被拒绝 | 用户填写的可调参数。 |
| `spec.env` | []object | L0：`name` 匹配 `^[A-Za-z_][A-Za-z0-9_]*$`；`value` 为字面量；`roles` 非空且去重；L1：拒绝 `KUBERNETES_`/`CUBESTACK_` 前缀与 `LD_PRELOAD`、`LD_LIBRARY_PATH`、`PYTHONPATH`、`PYTHONSTARTUP`、`BASH_ENV`，以及同一 role 内的重名；L2：每个 role 必须存在于解析后的 Profile（`Rendered`） | 用户环境变量逃生通道。按 role 合并进渲染后的 `podTemplate.env`，同名覆盖 Profile 值；不参与 `status.profile.revision`，变更触发受影响 role 的滚动。 |
| `spec.route.aigatewayRouter` | string | L0：可选，枚举 `cubestack-ai-gateway` / `cubestack-ai-gateway-private` | 发布到平台模型目录（Agent Router）的哪条共享路由：`cubestack-ai-gateway`（public）或 `cubestack-ai-gateway-private`（private）。已发布服务成为所选目录里的一个模型：同一目录共享一个入口 hostname，客户端用请求体里的 `model` 字段选服务。空值（或省略 `spec.route`）= 未发布，只提供 ClusterIP 内部端点。 |
| `spec.route.modelName` | string | L0：`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`（首字符字母数字，可含 `.` `_` `/` `-`，长度 ≤128）；L1：`aigatewayRouter` 非空时必填；L2：所选路由内的唯一性（`RouteReady`） | 目录模型名，即客户端请求体 `model` 字段要填的值，也是已发布服务在所选目录里的身份。与引擎的 served model name 解耦（目录条目把请求的 model 改写为引擎名）：同一模型的不同版本（fp16 / w8a8）能以各自的目录名共存，客户端只认目录名，`model` 不等于所选路由里任何已发布服务的目录名时返回 404。public 与 private 两条路由各自独立，同一目录名可同时存在于两条路由。未发布时可省略，省略后引擎使用 ModelVersion 的 `spec.model`；未发布服务使用各自的 ClusterIP，不会相互影响。 |
| `spec.route.paths` | []string | L0：可选，`MaxItems=4`、数组按集合处理（`listType=set`），枚举 `/v1/chat/completions`、`/v1/responses`、`/v1/messages`、`/v1/images` | 本服务在模型目录上暴露的客户端路径，可多选。省略 = 暴露全部四条（兼容字段引入前的服务）；显式空列表 = 不暴露任何路径。`/v1/messages` 由 Agent Router 处理（请求体 `model` 选模型），其余三条走平台的普通 HTTPRoute，客户端需在请求里带 `x-ai-eg-model: <目录模型名>` header。控制台在发布时默认全选，且至少保留一条。 |
| `spec.route.timeoutSeconds` | int | L0：可选，范围 0–86400，默认 0（0 = 不设总时长上限） | 单个请求的**总时长**上限，单位秒，包含全部流式分片。字段仍由 CRD/operator 支持，控制台不再提供输入，创建时使用默认值。 |
| `spec.route.idleTimeoutSeconds` | int | L0：可选，范围 1–86400，默认 300 | 单个请求的**无进展**上限，单位秒：上游连续这么久没有发出任何字节即切断。非流式生成在响应完成前不发送任何字节，因此一直被它计时——非流式长生成的实际上限由它决定（要更久就调大）；流式只要有字节流动就不受它约束，其时长的上限由 `timeoutSeconds` 决定。字段仍由 CRD/operator 支持，控制台不再提供输入，创建时使用默认值。 |

`spec.env` 是服务级的逃生通道：只支持字面量 `value`，不提供 `*` 通配，`roles` 必须显式列出（单 role profile 由控制台自动填充），且不受 bundle 验证覆盖。Profile 若希望 Pod env 能覆盖脚本内的默认值，entrypoint 应写成 `${VAR:-默认值}`；脚本显式 `export` 同名变量时，脚本在运行期胜出。

##### gpuTypes 与调度

`spec.gpuTypes` 只声明"每个 GPU role 用哪种卡"；vendor、引擎构建、镜像与 entrypoint 槽位由 controller 通过 GPU 目录解析。

**GPU 目录条目与设备插件契约**：GPU 目录（`cubestack-system/cubestack-gpu-catalog` 的 `catalog.yaml`）用 `gpuTypes[].pattern` 匹配用户提供的具体型号——精确 pattern 优先，否则最长（最具体）的 glob 胜出；同等具体的多个 pattern 同时命中属于歧义（`GPUTypeNotFound`）。命中的条目直接声明设备契约，controller 按条目注入：

| 条目字段 | 注入内容 |
|---|---|
| `resource`（必填） | `gpuPerPod` 的 requests/limits 资源名，如 `metax-tech.com/gpu`、`alibabacloud.com/ppu`；必须是带域名前缀的 qualified name |
| `productLabel`（必填） | 型号钉定的节点 label key，值为 `gpuTypes` 的具体型号；如 `metax-tech.com/gpu.product`、`board-type` |

`vendor` 是条目上的身份字符串，只用于跨厂商 PD 的 `kvInteropGroup` 判断与排障，不参与调度。新增加速器厂商因此只需要 installer 在目录里加条目，operator 不需要发版。

**型号钉定与调度约束**：GPU 扩展资源通常只区分厂商，不区分具体型号——在混合部署 C500 与 C550 的 MetaX 集群中，两类节点都提供 `metax-tech.com/gpu`。没有型号钉定时，一个针对 C500 验证的 profile 可能被调度到 C550 节点。因此 controller 对请求 GPU 的 role 注入 `nodeSelector[<目录条目的 productLabel>] = <gpuTypes 的具体型号>`，把兼容性校验范围与实际调度范围对齐；CPU-only role（如 router）不受型号约束，可调度到任意节点。若集群中没有符合钉定条件的节点，Pod 保持 Pending 并由 Kubernetes 调度事件说明原因，而不是落到不兼容的卡型上。

自动钉定与管理员声明的节点选择按 Kubernetes 原生 AND 语义合并。涉及 GPU 型号 label 的声明有三处：`podTemplate.nodeSelector`（Profile 手写）、服务级 `spec.nodeSelector`（值来自 override，并入全部 role）、`roles[].nodeSelector`（逐 role 追加）。若其中任意一处把该条目的 productLabel 钉到与解析出的 GPU 类型不同的值（多值选择时其全部值都不包含该型号），调度结果永远无法满足，Controller 判为 `Rendered=False, reason=ModelSchedulingConflict`；等价声明（如 `metax-tech.com/gpu.product: MXC550` 且该 role 的 `gpuTypes` 也是 `MXC550`）与注入一致，不报错。取值是**语法**校验而非**存在性**校验：标签是否真的存在于某个节点由调度器匹配，Operator 不读 Node。

**与多节点 HostPath 的关系**：使用 HostPath 时，模型需预分发到该服务可能调度到的节点。管理员应保证该服务 `gpuTypes` 实际解析到的具体型号所在节点均已完成对应模型的预分发（而不是目录 pattern 覆盖的全部型号），使预分发范围与钉定后的实际调度范围一致。

#### Status

```yaml
status:
  observedGeneration: 3                    # 已处理到的 InferenceService generation
  phase:
    name: Progressing                      # Pending / Progressing / Ready / Failed
    reason: Reconciling                    # 当前 phase 的原因
    lastTransitionTime: "2026-09-01T06:12:03Z"
  profile:
    name: sglang-dsv4-pd        # 解析结果回显
    revision: a1b2c3...         # 最后一次成功应用时的 Profile spec 与 asset 内容综合 hash；同名重建检测的基线
  runtime:                      # GPU 目录解析结果回显
    engine: sglang
    build: sglang-0.5.14-maca-3.8.2.122       # 全部 GPU role 解析到同一构建时才回显
    image: harbor.isuanova.com/suanova/sglang:0.5.14-maca.ai3.8.2.122-torch2.10-py312-ubuntu22.04-amd64
  model:
    name: deepseek-v4-flash
    version: w8a8-v1  # 回显自解析出的 ModelVersion（非用户输入字段）
    credentials:      # 仅 S3 策略：凭据副本已同步到的源版本（审计链，无内容 hash）
      source: s3-model-registry-ro
      resourceVersion: "123456"
  credentialsCopies:  # 凭据副本账本：controller 写入的副本名 → 可信源 Secret 绑定
  - name: dsv4-flash-pd-model-main-credentials
    source: s3-model-registry-ro
  conditions:
  - type: Resolved
    status: "True"
  - type: Rendered
    status: "True"
  - type: Provisioned
    status: "True"
  - type: WorkloadsApplied
    status: "True"
  - type: EndpointReady
    status: "True"
  - type: RouteReady
    status: "False"
  - type: Ready
    status: "False"
    reason: RolesNotReady
    message: "decode not ready (0/2)"
  - type: Progressing
    status: "True"
    reason: Reconciling
    message: "Deploying for the first time：decode (1/2)"
  - type: Customized
    status: "False"
    reason: NoUserEnvironment
  roles:              # 解析后的拓扑，供计费和配额读取
  - name: router
    kind: Deployment
    replicas: 1
    workloadName: dsv4-flash-pd-router
    serviceName: dsv4-flash-pd-router
    readyReplicas: 1
    ready: true
    image: harbor.isuanova.com/suanova/sglang:0.5.14-maca.ai3.8.2.122-torch2.10-py312-ubuntu22.04-amd64
  - name: prefill
    kind: LeaderWorkerSet
    replicas: 1
    groupSize: 1
    workloadName: dsv4-flash-pd-prefill
    serviceName: dsv4-flash-pd-prefill
    readyReplicas: 1
    ready: true
    gpuType: MXC550    # 该 role 解析出的卡型；CPU-only role 为空
    image: harbor.isuanova.com/suanova/sglang:0.5.14-maca.ai3.8.2.122-torch2.10-py312-ubuntu22.04-amd64
  - name: decode
    kind: LeaderWorkerSet
    replicas: 2
    groupSize: 1
    workloadName: dsv4-flash-pd-decode
    serviceName: dsv4-flash-pd-decode
    readyReplicas: 0
    ready: false
    gpuType: MXC550
    image: harbor.isuanova.com/suanova/sglang:0.5.14-maca.ai3.8.2.122-torch2.10-py312-ubuntu22.04-amd64
  endpoint:
    internal: "dsv4-flash-pd-router.project-a.svc:8001"
    public: "https://ai.cubestack.dev"     # 仅 aigatewayRouter 非空：模型目录的共享入口；模型名见 spec.route.modelName
  assets:             # 创建来源与内容 hash（审计链）
  - name: entrypoint
    source: sglang-0.5.14-tp-entrypoint   # 目录槽位解析出的源 ConfigMap
    hash: sha256:9f2c...
```

**observedGeneration**: 表示 Controller 已处理到的 InferenceService generation；若该值小于 `metadata.generation`，则当前 status 可能仍对应旧 spec。`roles[].replicas` 表示期望实例组数量（Deployment 时为 Pod 数量），`roles[].readyReplicas` 表示当前就绪的实例组数量；`ready` 是该 role 是否已就绪的汇总结果。`groupSize` 仅 `kind: LeaderWorkerSet` 的 role 出现，Deployment 的 role 没有该字段。`S3` 策略下 `status.model.credentials` 回显凭据副本已同步到的源 Secret 名称与 resourceVersion（仅单一 distinct 模型）；`roles[].credentials` 是逐 role 的同一回显，异构服务的每一份凭据副本都可在对应 role 上审计，无需读 Secret annotation。源 Secret 轮换后 controller 重新同步副本并更新该回显，同步失败由 `Provisioned=False, reason=SecretCopyFailed` 反映。`status.runtime` 回显 GPU 目录解析结果：`engine` 在 Profile 解析成功时填写；`build`/`image` 仅当服务内全部 GPU role 解析到同一构建时填写，异构（多个构建）时留空，以 `roles[].image` 为准。`roles[].gpuType` 是该 role 解析出的卡型（CPU-only role 为空），`roles[].image` 是该 role 的实际镜像（显式 image 或构建注入值），`roles[].model` 是该 role 解析出的 ModelVersion 名。`status.model` 只在服务所有条目指向同一个 distinct 模型时回显，异构时留空，以 `roles[].model` 为准。`status.credentialsCopies` 是 controller 写入的 S3 凭据副本账本（副本名 → 可信源 Secret）：源 Secret 轮换时，controller 按账本继续同步所有仍存在的副本，包括模型已退出 `spec.modelRefs`、但被旧工作负载或运行中 Pod 仍挂载的副本；副本自身的 annotation、名称与 ownerReference 不作为授权依据，命名空间内伪造的副本/工作负载不会被同步。账本副本的同步独立于引用解析与期望副本的 provisioning，在服务暂时 unresolved 或后续阶段失败时也会执行；同步失败不改写 `Provisioned`，以 Warning Event 上报并安排重试，不阻断新模板 apply。`status.appliedEngineVersion` 是 PD 服务最近一次成功应用（首次 apply 或 restore 完成）的构建线；它位于顶层而非 `status.runtime`，因为 runtime 回显每轮按当前解析重建、Profile 短暂解析失败会被清空，而该基线必须保留。`status.rollout` 记录进行中的 PD 版本线变更：`{phase: Draining|Upgrading|Restoring, targetLine, startedAt}`，`targetLine` 跟随当前解析结果（序列中回滚 profileRef 会重定向同一序列），编排语义见 pd-multireplica.md §7.1；非 PD 服务两个字段都不出现。

下表中 `Resolved`、`Rendered`、`EndpointReady`、`RouteReady` 即 §2.1 中的 L2 校验点；`Provisioned` 和 `WorkloadsApplied` 标记生成步骤（§4.1 步骤 4–5）的应用结果：

| Condition | 检查 | 失败 reason 示例 |
|---|---|---|
| `Resolved` | 引用解析与运行时解析：`profileRef` 指向的 Profile 存在；`modelRefs` 的每个条目指向的 ModelVersion 都存在，且逐个满足 Profile 的 `modelRequirements`；每个模型的存储策略与该 role 的消费方式兼容（`S3` 模型不能搭配声明 `mounts[]` 的 role）；条目必须同属一个 `spec.model`、key 必须是 Profile 的 role、有 `mounts[]` 的 role 必须有条目；`spec.gpuTypes` 的 key 集合恰好等于 Profile 的 GPU role 集合，value 命中 GPU 目录，`engine` + `engine.version`（构建线）解析出的构建给出每个 role 的镜像与每个 asset 槽位的 source；解析出的源 ConfigMap 都存在于 `cubestack-system`。`Static` 与 `S3` 存储策略额外要求 ModelVersion 的 `StorageResolved=True`（Static 下即 `status.rootPath` 已解析并回显），否则 `Resolved=False, reason=ModelStorageUnresolved`，不创建模型 PVC、凭据 Secret 副本与工作负载。各项校验全部执行，任一失败即为 `False`：reason 按下文 reason 表的顺序取第一个失败项，`message` 汇总全部失败。Profile 对象上的 `AssetsResolved` 预检（§3.2）不依赖服务存在，用于提前发现问题；服务解析时仍会再次校验，避免源对象在两次操作之间被删除。 | `ProfileNotFound`、`ModelRefMismatch`、`ModelNotFound`、`ModelIncompatible`、`ModelStorageIncompatible`、`GPUTypeMismatch`、`GPUTypeInvalid`、`GPUTypeNotFound`、`CatalogInvalid`、`EngineUnavailable`、`EngineVersionRequired`、`EngineVersionUnavailable`、`EntrypointNotFound`、`EntrypointBuildMismatch`、`ImageAmbiguous`、`PDVersionMismatch`、`PDVersionUnverified`、`GPUInteropUnsupported`、`ServiceAccountNotFound`、`AssetNotFound`、`ModelStorageUnresolved` |
| `Rendered` | override 值合法；`spec.env` 的每个 role 都存在于 Profile；Phase 1 只使用允许的变量；所有占位符都在允许的变量范围内；引用 `{{ model.* }}` 的 role 在 `modelRefs` 中必须有条目（否则 `ModelNotAssigned`）；`{{ model.path }}` 要求该 role 的模型为挂载消费（仅卷类策略；`S3` 模型无挂载、解析为 `storage.s3.uri`，不要求 `mounts[]`）、`{{ model.credentialsPath }}` 要求该 role 的模型设置 `storage.s3.credentialsRef`；asset data 引用 `{{ model.* }}` 时：模型属性（`name`/`version`/`architecture`/`quantization`）要求全服务只有一个 distinct 模型（否则 `ModelAmbiguous`），`path`/`credentialsPath` 是 role 作用域变量，asset data 引用即 `PhaseViolation`（见 §4.5）。 | `UnknownOverride`、`InvalidOverride`、`PhaseViolation`、`UnknownPlaceholder`、`ModelNotMounted`、`ModelNotAssigned`、`ModelAmbiguous`、`ModelCredentialsUnresolved`、`UnknownEnvRole`、`ModelSchedulingConflict`、`InvalidRollout` |
| `Provisioned` | 渲染后的 asset ConfigMap、模型 PVC、S3 凭据 Secret 副本（§3.1 S3 策略）与 `kubernetesAPI.serviceDiscovery` 代管的 SA/Role/RoleBinding 已在服务 namespace 中创建成功；源 Secret 轮换后副本的重新同步同样由该 condition 反映。仅指对象创建/同步成功；PVC 的绑定与存储供给由存储系统完成，其异常通过 Pod 事件体现。已存在的自有模型 PVC 的存储身份（`storageClassName`/`selector`）与解析出的 ModelVersion 不一致时同样置 False——`modelRefs` 切换后保留的旧 claim 与新的期望名重名即属此情形（见 §3.1「切换模型与 PVC 归属」）。 | `AssetConfigMapFailed`、`PVCCreateFailed`、`StorageIdentityChanged`、`SecretCopyFailed`、`ManagedRBACConflict` |
| `WorkloadsApplied` | 期望配置已完整写入 Service 与工作负载（LWS/Deployment），即渲染结果已下发到期望版本。只表示配置已应用，不表示就绪：滚动更新期间保持 `True`，Pod 未就绪由 `Ready` 与 `roles[]` 反映。 | `ServiceApplyFailed`、`WorkloadApplyFailed` |
| `EndpointReady` | 无论是否发布，内部端点都必须实际可访问：`endpoint.role` 渲染后指向存在的 role，该 role 的 Service 中存在名为 `endpoint.portName`（默认 `http`）的端口，且该 Service 至少有一个就绪的后端端点（对应 Pod 已通过就绪探针）。该 condition 决定 `status.endpoint.internal` 是否有效；`RouteReady` 仅在它为 True 后才在网关上创建路由。 | `EndpointRoleNotFound`、`EndpointPortNotFound`、`EndpointNotReady` |
| `RouteReady` | 仅覆盖模型目录里的条目。`aigatewayRouter` 非空时，`modelName` 在**所选路由**已发布服务中唯一，且 operator 全量维护的共享对象里已写入本服务的 rule：暴露任一目录路径时，共享 `AIGatewayRoute`（`cubestack-ai-gateway` 或 `cubestack-ai-gateway-private`）里有一条指向 `<isvc>-backend`（OpenAI schema，承接全部四个路径）的 rule，本服务的 owned 对象已生成：EG `Backend` `<isvc>-endpoint`、`AIServiceBackend` `<isvc>-backend`（OpenAI）与 `<isvc>-anthropic`（Anthropic，仅供原生出口，不被共享 rule 引用），跨 namespace 引用由 `ReferenceGrant` `<isvc>-grant` 授权。接受判定 = **所选共享 `AIGatewayRoute` `Accepted=True`** 且 **本服务 `<isvc>-backend` `Accepted=True`** 且本服务的 rule 仍在路由里，缺一即 False（依赖 `EndpointReady=True`）。`modelName` 与所选路由里他人冲突时，保留先占用者当前有效的 rule，本服务保持 False。等待接受期间为 `False`，reason 为 `GatewayNotAccepted`；集群未安装 Agent Router CRD 时降级为 `False`，reason 为 `AgentRouterUnavailable`；平台 Gateway 未配置（`--gateway-name` 为空）时降级为 `False`，reason 为 `GatewayNotConfigured`；本服务的 rule 放不进共享对象（`AIGatewayRoute` 15 条上限）时降级为 `False`，reason 为 `CatalogFull`。`aigatewayRouter` 为空时为 `True`，reason 为 `NotPublished`，表示未请求发布目录条目。 | `ModelNameConflict`、`GatewayNotAccepted`、`AgentRouterUnavailable`、`GatewayNotConfigured`、`CatalogFull`、`EndpointNotReady` |
| `Ready` | 按 `readinessPolicy.requireAllRoles` 聚合。v1 要求所有 role 的工作负载（LWS/Deployment）和 Pod 都就绪。PD 服务的版本线变更期间（`status.rollout` 非空）强制为 `False`：进行中为 `PDLineChange`，阶段内 Pod 有问题时为 `PDLineChangeFailed`（见 §7.1 与 pd-multireplica.md）。 | `RolesNotReady`（message 包含各 role 的状态）、`PDLineChange`、`PDLineChangeFailed` |
| `Progressing` | spec 变更后，Controller 是否仍在应用期望配置。该条件与 `Ready` 独立。 | `True`：`Reconciling`、`Rollout`、`Scaling` 或 `LineChange`（PD 版本线变更编排中）；`False`：`Converged` |
| `ProfileDeprecated`（警示） | 引用的 Profile 带有 deprecated label（`ai.cubestack.io/deprecated`）。 | 不阻断；提示迁移 |
| `ProfileDrifted`（警示） | `profileRef` 未变，但当前内容 hash 与 `status.profile.revision` 不同，通常由删除后以相同名称重新创建 Profile 引起。该 hash 也覆盖目录解析出的 entrypoint asset 内容，因此目录重新指向使 entrypoint 内容变化时，服务在 adopt 新 revision 前会先出现该警示。 | 不阻断；审计告警 |
| `Customized`（警示） | `spec.env` 非空时为 `True, reason=UserEnvironment`，message 列出变量名与 role（上限 8192 字符，超出时截断并给出省略数量）；否则 `False, reason=NoUserEnvironment`。 | 不阻断；不参与 phase 判定 |

**Resolved 的 reason 优先级**（多个检查同时失败时取第一个，`message` 汇总全部失败）：

| 顺序 | reason | 触发 |
|---|---|---|
| 1 | `ProfileNotFound` | `profileRef` 指向的 Profile 不存在 |
| 2 | `ModelRefMismatch` | `modelRefs` 的 key 不是 Profile 的 role、条目跨不同 `spec.model`、或有 `mounts[]` 的 role 漏列（message 区分三种情形并列出违规 key/role） |
| 3 | `ModelNotFound` | `modelRefs` 某个条目指向的 ModelVersion 不存在（message 带 role） |
| 4 | `ModelIncompatible` | 某个 role 的模型 `architecture`/`quantization` 不满足 Profile 的 `modelRequirements`（message 带 role 与模型） |
| 5 | `ModelStorageIncompatible` | `S3` 模型搭配了声明 `mounts[]` 的 role |
| 6 | `GPUTypeMismatch` | `gpuTypes` 的 key 集合与 Profile 的 GPU role 集合不相等（缺失或多出，message 列出 role） |
| 7 | `GPUTypeInvalid` | value 为空或含 `*`/`?`/`[` 通配字符 |
| 8 | `CatalogInvalid` | GPU 目录 ConfigMap 缺失或 `catalog.yaml` 不可解析（仅在 Profile 含 GPU role 时查询目录） |
| 9 | `GPUTypeNotFound` | value 未命中任何目录 pattern，或命中多个同等具体的 pattern |
| 10 | `PDVersionUnverified` | PD 的 GPU role 完全显式（image 与全部 asset source 都显式），构建线无法验证；`custom` 引擎的 PD 同样无法验证 |
| 11 | `EngineUnavailable` | 目录中该卡型没有 Profile 的引擎；`custom` 引擎下为某个 role 缺 image 且没有可解析的目录条目，或该卡型没有 `custom` 引擎（缺 image 回退解析的其余失败见 12–14） |
| 12 | `EngineVersionRequired` | `engine.version` 省略，该卡型上该引擎的构建线不是恰好一条、目录条目没有 `default`，且没有恰好一条构建的 `entrypoints` 声明了 Profile 的槽位（含零条线） |
| 13 | `EngineVersionUnavailable` | 显式 `engine.version` 不在该卡型该引擎的 `versions` 中 |
| 14 | `CatalogInvalid` | 目录条目引用的 build ID 未在 `builds` 中定义（构建解析阶段） |
| 15 | `EntrypointNotFound` | 构建缺少 Profile 声明的 asset 槽位，或没有可用的构建来解析槽位；`custom` 引擎下为 asset 缺显式 `configMapRef` |
| 16 | `GPUInteropUnsupported` | 同一服务解析出的多个构建把同一槽位映射到不同 ConfigMap |
| 17 | `EntrypointBuildMismatch` | 同一 role 的显式 image 与它解析出的构建镜像不同（槽位 source 由构建声明时始终取构建的，不再与 profile 冲突） |
| 18 | `ImageAmbiguous` | CPU-only role 未显式声明 image，且服务内没有唯一可继承的构建 |
| 19 | `PDVersionMismatch` | PD 各 role 解析出的构建不属于同一条构建线（`engine.version`） |
| 20 | `GPUInteropUnsupported` | 跨 vendor PD 的构建 `kvInteropGroup` 缺失或彼此不一致 |
| 21 | `ServiceAccountNotFound` | role 显式声明的 `serviceAccountName` 在服务 namespace 不存在（未启用 `kubernetesAPI.serviceDiscovery` 的 role 才检查） |
| 22 | `AssetNotFound` | 解析出的源 ConfigMap（显式引用或目录槽位）不在 `cubestack-system` |
| 23 | `ModelStorageUnresolved` | `Static`/`S3` 存储策略的 ModelVersion `StorageResolved` 不为 `True` |

构建解析阶段按 Profile 的 role 顺序逐个访问：同一 role 先记录 `PDVersionUnverified`（若命中），再调用构建解析并依次记录 `EngineUnavailable` → `EngineVersionRequired` → `EngineVersionUnavailable` → `CatalogInvalid`；`custom` 引擎缺 image 时走同一套构建解析（`EngineUnavailable` → `EngineVersionRequired` → `EngineVersionUnavailable` → `CatalogInvalid`），随后是 PD（`PDVersionUnverified`）→ 缺槽位（`EntrypointNotFound`）。跨 role 时以先访问到的失败为准。`GPUTypeRequired` 不属于本 API：实现是终态语义，没有从旧 `accelerator` 推导 `gpuTypes` 的迁移路径——GPU role 存在而 `gpuTypes` 缺失或多出时直接报 `GPUTypeMismatch`。`ModelSchedulingConflict` 不在此表：它属于 `Rendered`（见 §3.3「gpuTypes 与调度」）。

**Progressing 与 Ready**：

- `Progressing=True, reason=Reconciling` 表示 Controller 正在首次创建服务所需资源，或正在处理不属于滚动更新和扩缩容的变更，例如生成路由。
- `Progressing=True, reason=Rollout` 表示 Pod 模板变化，工作负载正在滚动更新（LWS 与 Deployment 均为 RollingUpdate，见 §4.3）。
- `Progressing=True, reason=Scaling` 表示只修改副本数，不更新 Pod 模板。
- `Progressing=False, reason=Converged` 表示期望配置已应用完成，但不表示服务一定健康；此时仍可能 `Ready=False`。
- `Ready=True, Progressing=False` 表示服务稳定可用；`Ready=True, Progressing=True` 表示服务在更新中但仍可用；`Ready=False, Progressing=True` 表示服务正在启动；`Ready=False, Progressing=False` 表示配置已应用，但服务尚未就绪。
- 如果渲染失败，新的配置不会写入已创建的资源。此时 `Progressing=False`，`Ready` 继续反映当前部署的实际状态。
- `Rendered` 单独表示配置是否已成功渲染。渲染在一次 reconcile 中同步完成，因此不使用 `Progressing=True, reason=Rendering`。
- 资源创建或工作负载应用的 API 级失败由 `Provisioned` / `WorkloadsApplied` 表示，`Progressing` 的 reason 不承载失败语义。

**Phase**：`status.phase` 是上述 conditions 的汇总，不引入新的观察——写它的那次 reconcile 就写了它所读的 conditions，因此渲染 phase 的客户端与读 conditions 的客户端不会对同一个服务给出不同结论。消费方是 `kubectl get isvc` 的 `PHASE` / `REASON` 两列，以及门户的服务列表（状态 chip 与筛选）。

判定按下表**从前往后**取第一条命中；每次 reconcile 依据该轮（或沿用上轮）的 conditions 重算，`reason` 每次重写，`lastTransitionTime` 仅在 `name` 变化时前移：

| 优先级 | 判定 | `name` | `reason` |
|---|---|---|---|
| 1 | `Resolved` → `Rendered` → `Provisioned` → `WorkloadsApplied` 中第一个为 `False` 的 condition（`WaitingForDependencies` 除外，见下） | `Failed` | 该 condition 自己的 reason |
| 2 | `Ready=True` | `Ready` | `Ready` |
| 3 | `Ready=False` 且 `Progressing=True` | `Progressing` | `Progressing` 的 reason（`Reconciling` / `Rollout` / `Scaling`） |
| 4 | `Ready=False` 且 `Progressing≠True` | `Failed` | `RolesNotReady` |
| — | 没有 `Ready` condition：尚未得出任何结论 | 字段缺省，等同 `Pending` | — |

- **优先级 1 的例外**：`WorkloadsApplied=False, reason=WaitingForDependencies`（role 在等尚未就绪的依赖）不是失败。这一轮写下的 `Progressing` 正是 `Reconciling`（§4.1 步骤 5），因此跳过它、按优先级 3 判定为 `Progressing`。少了这个例外，每个正常启动的服务都会被读作 `Failed`。
- **为什么前四条排在 `Ready` 之前**：这四条失败路径都在聚合 `Ready` / `Progressing` 之前就结束了本轮 reconcile，两个 condition 还是上一轮的陈旧值（全新对象上则根本不存在）。只看 `Ready` 会把「首次 apply 失败」读成「尚无结论」。
- **`EndpointReady` / `RouteReady` 不参与判定**：`aigatewayRouter` 为空时 `RouteReady` 本就是 `True/NotPublished`，路由未发布不构成故障；内部端点尚未可达已被 `Progressing` 覆盖。
- **`Pending`**：枚举里的第四个取值，语义是「Controller 还没有给出结论」。当前实现中这一状态表现为 `phase` 字段缺省而不是 `name: Pending`——一次走到结尾的 reconcile 一定已经写了 `Ready`，而读失败的早退路径按设计不写 status。因此客户端应把「`phase` 缺省」与 `Pending` 等同看待（门户的「准备中」筛选即如此）。

#### Controller 行为

Controller 监听 `InferenceService` 及其引用关系的变化、解析引用、渲染、创建维护工作负载和聚合各个资源的 status。

### 3.4 RBAC

- `InferenceRuntimeProfile` / `ModelVersion`：平台管理员可写（create/update/delete）；用户可读（get/list）；controller 需要 get/list/watch 和 status 写权限；
- `cubestack-system` namespace 下的 `ConfigMap`：平台管理员可写（create/update/delete）；controller 需要 get/list/watch 和 status 写权限；
- `InferenceService`：用户可在各自 namespace 创建；
- 设置 `spec.route.aigatewayRouter` 的服务，Controller 需要在服务 namespace 创建 owned 目录对象的权限（get/list/watch/create/update/patch/delete）：`gateway.envoyproxy.io` 的 `backends`、`aigateway.envoyproxy.io` 的 `aiservicebackends` 与 `gateway.networking.k8s.io` 的 `referencegrants`。对平台共享的两条 `AIGatewayRoute` 需要 get/list/watch/create/update/patch：缺失时补建，存在时全量重写 `spec.rules`；平台预装的对象不 delete。已退役的 `HTTPRoute` `cubestack-openai-paths[-private]` 仍需 get/update/delete：operator 自己创建（带 managed-by 标签）的删除，平台预装的清空 `spec.rules`（`HTTPRoute` 的 `spec.rules` 至少一条，清空后落到 CRD 默认的不引用任何 backend 的 catch-all）。另外需要 `gateway.networking.k8s.io` 的 `httproutes` 删除权限——清理 owner 为本服务的旧 per-model hostname 路由，两种发布状态都执行（见模型目录发布设计 D1/D2）。
- Controller 需要在用户 namespace 下创建 LWS/Deployment/Service/ConfigMap/PVC 的权限。
- `Static` 策略下，controller 需要读取 operator 配置引用的 Ceph 凭据（rook-ceph namespace 中的 Secret/ConfigMap）并访问 Ceph mon，用于 subvolume 的 `getpath` 与 quota 只读解析。
- 静态 PV 的 controller 自动化（§7 TODO）落地后，controller 还需要 `persistentvolumes` 的 create/delete 权限。
- `S3` 策略下，controller 需要读取 `ModelVersion.storage.s3.credentialsRef` 指向的 `cubestack-system` Secret（get/list/watch），并在用户 namespace 创建凭据 Secret 副本 `<isvc>-model-main[-<mv>]-credentials`。
- 平台安全前提：用户 namespace 的 RBAC 不直接授予 Pod/PVC 创建权限，模型存储只能通过 InferenceService 渲染出的只读挂载访问。`Dynamic` 引用的模型 StorageClass 是集群级资源，其访问边界依赖该前提；`Static` 的写入入口（模型下载）只存在于平台侧存储流程，不出现在用户 namespace。`S3` 策略的凭据会进入消费模型的 Pod——以只读 Secret 卷挂载（不经环境变量、不出现在 Pod spec 明文中），凭据本身应按 `uri` 前缀授予只读 scope，使泄露影响限定在单个模型的数据读取。

## 4. 渲染与资源创建

### 4.1 渲染管线总览

```
输入: InferenceService + InferenceRuntimeProfile + ModelVersion + GPU 目录 / asset 源 ConfigMap
        │
        ▼
 1) 解析引用        profileRef / modelRefs
        │
        ▼
 2) 解析运行时      gpuTypes[role] → GPU 目录条目（vendor）
                    → engine + engine.version（构建线）→ 引擎构建
                    → per-role 镜像 / asset entrypoint 槽位 source
        │ (Resolved)
        ▼
 3) 渲染            按 profile 声明校验用户值 + 填默认值
                    workload 结构字段 {{ overrides.* }}
                    podTemplate/asset data/endpoint 静态解析
        │ (Rendered)
        ▼
 4) 创建资源        asset ConfigMap / 模型 PVC / S3 凭据 Secret 副本 → 用户 ns（ownerRef → isvc）
         │ (Provisioned)
 5) 创建工作负载     Service + 工作负载（LWS/Deployment）
                    - 按 dependsOn DAG 拓扑序创建；被依赖 role 就绪后才创建依赖 role
                    - template-hash 比较 → 创建 / 滚动更新 / 扩缩容 / 跳过
        │ (WorkloadsApplied)
        ▼
 6) 端点可达性      endpoint.role 的 Service endpoints ≥ 1 ready
        │ (EndpointReady)
        ▼
 7) 目录发布        仅 aigatewayRouter 非空且 EndpointReady=True
                    - modelName 全平台唯一性（冲突保留先占用者的 rule，本服务 False）
                    - 创建/更新 owned 对象（Backend / 两个 AIServiceBackend / 一个 ReferenceGrant）
                    - 按 spec.route.paths 用全部已发布服务全量重建共享 AIGatewayRoute 与
                      HTTPRoute 的 spec.rules
                    - 等待接受（共享路由 Accepted 与本服务 AIServiceBackend Accepted 均 True）
        │ (RouteReady)
        ▼
 8) 聚合 status     roles[] / endpoint / revision / observedGeneration
        |
      Ready (readinessPolicy)
```

失败语义分两类：

- **生成步骤（1-5）**：任何一步失败，置对应 condition（False + reason），不生成/不更新后续资源。
- **收敛步骤（6–8）**：失败只影响自身 condition（如 `EndpointNotReady`、`ModelNameConflict`），不阻塞其他 role 的 status 聚合，也不回滚已创建的资源。

**运行时解析链（步骤 2）**：按下列顺序逐层收窄，任何一步失败即 `Resolved=False`（reason 优先级见 §3.3）：

| 层 | 来源 | 携带内容 | 职责 |
|---|---|---|---|
| 服务 | `InferenceService.spec.gpuTypes` | `{<role>: <具体 GPU 型号>}` | 用户选择每个 GPU role 的卡型；key 集合必须恰好等于 Profile 的 GPU role 集合 |
| 平台 | GPU 目录 `cubestack-system/cubestack-gpu-catalog` | `gpuTypes[].pattern → vendor`、`engines.<engine>.versions`（构建线 → build ID） | installer 维护：平台上有哪些卡型、每种卡型可跑哪些引擎构建 |
| 构建 | 目录 `builds.<buildID>` | 构建线（`version`）、`image`、`entrypoints[<槽位>]`、可选 `kvInteropGroup` | 一次构建的镜像与 entrypoint ConfigMap 绑定在同一条构建线上 |
| 服务（回显） | `status.runtime`、`status.roles[].gpuType`/`.image` | 解析结果 | 排障与审计：Profile 看不到最终镜像 |

解析顺序：`gpuTypes` 校验 → 型号匹配目录条目（vendor）→ `engine` + `engine.version`（构建线）解析构建 → 构建给出每个 role 的镜像与每个 asset 槽位的 source。`podTemplate.image` 显式时优先于构建镜像，但必须等于该构建镜像；asset 槽位由构建声明时取构建 source 并覆盖 `configMapRef`（作用于全部 role），构建未声明时用 `configMapRef`（`EntrypointBuildMismatch` 见 §3.3 reason 表）。`custom` 引擎省略 `podTemplate.image` 时按同一条链解析该卡型 `custom` 引擎的构建取镜像，但 asset 槽位始终用 profile 自己的 `configMapRef`（自定义构建的 entrypoint 映射不参与），profile 因此仍不必写镜像。

**路由生命周期**："端点可达后再配路由"仅约束首次创建。目录条目创建后，其生命周期跟随 Service：即使 `EndpointReady` 后续变为 False（如滚动更新期间 endpoints 抖动），也不删除已创建的目录对象，由 Agent Router 的健康检查完成摘流；否则滚动期间删除条目会让该模型在目录入口直接 `404`。

### 4.2 替换规则

| 语法 | 执行者 | 时机 | 适用值 |
|---|---|---|---|
| `{{ ctx }}` | Controller | reconcile 渲染期 | 静态值（模型/路由/服务/解析后拓扑/解析后 overrides） |
| `$(ENV)` | kubelet | Pod 启动期 | 引用已注入 env（含 envFrom 创建的 asset 与 LWS 注入变量） |
| `${ENV}`（bash 内） | shell | 进程启动期 | 脚本文本内的运行期引用 |
| `fieldRef` | kubelet | Pod 启动期 | `status.hostIP` 等 downward API |

如：

```yaml
env:
- {name: NNODES,      value: "{{ role.group.size }}"}    # Controller 替换：role 静态拓扑（仅 LWS role）
- {name: RANK,        value: "$(LWS_WORKER_INDEX)"}      # 运行期：per-Pod 身份
- {name: HOST_IP,     fieldRef: status.hostIP}           # 运行期：downward API
- {name: PD_HCA_LIST, value: "$(PREFILL_HCA_LIST)"}      # 运行期：引用 envFrom asset 注入的 key
```

**`spec.env` 的合并**：Profile 渲染完成后，按 role 合并用户变量——以该 role 渲染后的 `podTemplate.env` 为基础，同名变量原位覆盖 Profile 的值，新变量按 name 排序追加；role 不在条目的 `roles` 中则完全不变。合并结果进入 Pod 模板 hash，因此只有受影响的 role 滚动；`spec.env` 的书写顺序不影响渲染结果。

### 4.3 生成资源规约

| 生成资源 | 命名 | 标签 |
|---|---|---|
| LWS（`kind: LeaderWorkerSet` 的 role） | `<isvc>-<role>` | `ai.cubestack.io/{inference-service, role, profile, managed-by: inference-Controller}` |
| Deployment（`kind: Deployment` 的 role） | `<isvc>-<role>` | 同上 |
| Service（声明 `service` 的 role） | `<isvc>-<role>`（headless：`<isvc>-<role>-hl`） | 同上；无 `service` 声明的 role 不生成 Service（§3.2） |
| 创建 ConfigMap | `<isvc>-<asset>` | + `ai.cubestack.io/asset` |
| 模型 PVC | `<isvc>-model-main[-<mv>]` | + `ai.cubestack.io/model` |
| S3 凭据 Secret 副本 | `<isvc>-model-main[-<mv>]-credentials`（仅 `storage.strategy: S3` 且 `credentialsRef` 设置时） | 同模型 PVC |
| ServiceMonitor（仅集群提供 `monitoring.coreos.com` CRD 时） | `<isvc>` | `ai.cubestack.io/{inference-service, managed-by: inference-Controller}` + `app.kubernetes.io/part-of: cubestack-observability` |

全部带 ownerReference → InferenceService（GC 与 reconcile 归属）。

**派生名长度**：上表所有名称都是 `<isvc>` 加固定后缀（`<mv>` 来自 ModelVersion 命名），须落在 Kubernetes 253 字符的 DNS subdomain 限制内；平台不截断、不加 hash 后缀。最长的派生名是 S3 凭据 Secret `<isvc>-model-main-<mv>-credentials`（12 字符的 `-model-main-` 与 12 字符的 `-credentials` 夹住服务名与模型名），服务与模型命名应为此预留空间。L1 VAP 对每个 `modelRefs` 条目校验 `len(isvc) + len(mv) + 24 ≤ 253`（`modelRefs derived names must fit 253 characters`），准入即拒绝——`modelRefs` 可变，暂为单模型的服务之后也可能切到异构形态，因此按异构形态的最长名称校验收紧是必要的。`role` 名派生的 `<isvc>-<role>` 名称不经此校验，超限时由 apiserver 在创建时拒绝，浮现为 `Provisioned=False`/`WorkloadsApplied=False`。

**ServiceMonitor 抓取约定**：Controller 为每个 InferenceService 生成一个 ServiceMonitor，路径固定 `/metrics`，且只选择本 namespace 内本服务的 Service。endpoint 端口取 `endpoint.portName`（默认 `http`）；每个 role 在 `service.metricsPorts` 中列出的端口各生成一条 endpoint，端口去重。selector 覆盖两类 role Service：声明了 `metricsPorts` 的 role，以及未声明时按旧规则声明了 `endpoint.portName` 的 role。旧规则仍会在 endpoint role 之外还有别的 role 声明同名端口时排除 endpoint role（旧 `sglang_router` 的 `/metrics` 是 404，其拓扑是聚合层）；显式声明了 `metricsPorts` 的 endpoint role（如 sgl-router 的 router）不再被排除。因此旧 Profile 不声明 `metricsPorts` 时行为不变；要让 PD router 被采集，必须在 router 的 `service` 上写 `metricsPorts: [http]`（或其实际指标端口名）。引擎暴露指标的端口仍须与 `endpoint.portName` 同名（或写进 `metricsPorts`），端口名不一致的 role Service 不会被选中（不报错，指标缺失）。selector 排除 headless Service（`<isvc>-<role>-hl`）：其 selector 不做 leader 过滤，endpoints 含组内 worker，而 worker 不服务该 role 的端点（§3.2 `roles[].service.headless`）。抓取结果通过 relabel 把 Service 名写入 `service` 标签，供 Grafana 的 `$service` 变量读取（prometheus-operator 默认只注入 `job`）。集群未安装 prometheus-operator 时不生成该对象，也不影响服务本体；CRD 后装时后续调谐会补建。

#### role 到工作负载字段映射

**LWS (`kind: LeaderWorkerSet`)**

| profile | LWS | 备注 |
|---|---|---|
| `workload.replicas` | `spec.replicas` | 组数 |
| `workload.group.size` | `leaderWorkerTemplate.size` | 组内 Pod 数（含 leader） |
| `workload.group.startupPolicy` | `spec.startupPolicy` | v1alpha1 固定 `LeaderCreated` |
| `podTemplate` | `leaderWorkerTemplate.workerTemplate` | leader 继承（§3.2 同模板） |
| —（固定值） | `restartPolicy: RecreateGroupOnPodRestart` | 引擎进程组语义：组内一进程死全组重建 |
| —（固定值） | `networkConfig.subdomainPolicy: UniquePerReplica` | 稳定主机名（分布式发现） |
| —（固定值，不开放） | `rolloutStrategy: RollingUpdate{maxSurge: 0, maxUnavailable: 1}` | GPU 集群 surge 不现实；replicas=1 时等价 Recreate |
| 调度约束 | `podTemplate.nodeSelector`（Profile 手写）、`spec.nodeSelector`（服务级，值来自 override）、`roles[].nodeSelector`（逐 role）与按 role 的 `gpuTypes` 解析出的 GPU 类型钉定（§3.3）四者合并 | K8s 原生 AND：nodeSelector 与 nodeAffinity 交集。服务级值默认为空则不注入；同一 key 的多个值转换成 required `nodeAffinity` 的 `In`；L2 冲突即 Rendered=False：渲染结果非法为 `InvalidOverride`，把厂商型号 label 钉到该 role 解析出的 GPU 类型之外为 `ModelSchedulingConflict` |

**Deployment(`kind: Deployment`)**

| profile | Deployment | 备注 |
|---|---|---|
| `workload.replicas` | `spec.replicas` | Pod 数 |
| `podTemplate` | `spec.template.spec` | — |
| —（固定值，不开放） | `strategy: RollingUpdate{maxSurge: 0, maxUnavailable: 1}` | 与 LWS 同一策略：先杀后建不产生并发端口绑定；`replicas=1` 时等价 Recreate |
| 调度约束 | 同 LWS 的合并规则 | — |

**Service 映射**：`service.ports[]`（targetPort 可取容器端口名）；`service.headless: true` 额外生成 `<isvc>-<role>-hl`（ClusterIP: None）。**selector 按 workload 类型区分**：`LeaderWorkerSet` role 的 Service 只选组长——selector 在 Controller 标签之外追加 `leaderworkerset.sigs.k8s.io/worker-index: "0"`。组内只有 leader 提供该 role 的端点，worker 跑引擎的 headless 侧（如 vLLM 多机 PP/TP 的 `--headless`），把流量分摊给整组会打到不接请求的 Pod；反过来若让 worker 探针失败以躲开流量，则组永不就绪（LWS 组就绪 = leader 就绪 ∧ worker 就绪）。headless Service **保持不过滤**，按 Pod 发现正是它的用途。`Deployment` role 与 `group.size=1` 的 LWS role 行为不变（后者唯一 Pod 的 worker-index 同样是 0）。Service 名即 `roles.<name>.serviceName` 上下文值，供跨 role 发现：`http://{{ roles.prefill.serviceName }}:30000`。未声明 `service` 的 role 没有 Service，`roles.<name>.serviceName` 指向不存在的对象——引用方应只依赖声明了 `service` 的 role。

**资源映射**：`gpuPerPod` → 该 role 经 GPU 目录解析出的 vendor 映射的资源名（metax → `metax-tech.com/gpu`，nvidia → `nvidia.com/gpu`）的 requests+limits；`cpu`/`memory` → requests。镜像：`podTemplate.image` 为空时取该 role 解析出的构建镜像，显式 image 优先（构建一致性校验见 §3.3、§4.4）。

**依赖顺序**：`dependsOn` 构成 DAG，创建按拓扑序执行，且采用**就绪门控**——被依赖 role 的工作负载就绪后，才创建依赖它的 role。这样避免依赖方（如 router）在被依赖方尚未可用时启动，空转并产生误导性的失败探针。被依赖 role 未就绪时，依赖 role 不计入 Ready（`requireAllRoles` 聚合）。更新时同样按拓扑序执行：被依赖的 role 先更新，端点 role 最后更新（§5.1）。

### 4.4 asset 创建规则

- 每个 asset 的源 ConfigMap 按以下顺序确定：该服务解析出的构建声明了该槽位（`entrypoints[<asset 别名>]`）时用它；否则用 `assets[].configMapRef.name`；两者都没有 → `EntrypointNotFound`（`custom` 引擎不采用构建声明的槽位映射：asset 源始终是 `configMapRef`）。同一服务解析出多个构建时，所有声明了该槽位的构建必须映射到同一个 ConfigMap（不同 → `Resolved=False, reason=GPUInteropUnsupported`）。
- Controller 只读取 `cubestack-system` 中的源 ConfigMap，不会修改它。显式 `configMapRef` 必须是合法的 ConfigMap 名（L1，VAP；版本后缀可选）且源 ConfigMap 设置 `immutable: true`（L2，`AssetsResolved`）；目录槽位的 source 由 installer 维护，命名不经过 Profile VAP。渲染 data 后，在服务所在 namespace 创建副本 `<isvc>-<asset 别名>`。
- 副本的 ownerReference 指向 InferenceService；annotation 记录源名称和 data hash，并在 `status.assets` 中回显。源 ConfigMap 名（显式或目录解析）参与 asset hash：目录把槽位重指到内容相同的另一个 ConfigMap 时同样触发滚动。
- `mount` 类型的副本以 `defaultMode: <mode>` 只读挂载到声明的路径，对所有 role 生效。生成的卷名固定为 `asset-<asset 别名>`，因此 asset 别名必须是 DNS label（只能小写字母、数字和 `-`，不能含 `.`）：`asset-`、`model-` 是平台保留卷名前缀（模型卷 `model-<key>` 与 S3 凭据卷固定名同理），`podTemplate.volumes` 不得声明以它们开头或与平台固定卷名同名的卷名（同名卷会在工作负载创建时被 apiserver 拒绝，报错浮现在工作负载 reconcile 失败中）。
- `envFrom` 类型的副本作为环境变量注入所有 role 的 Pod。
- 如果解析出的源 ConfigMap 被删除，Controller 会在下一次 reconcile 时设置 `Resolved=False, reason=AssetNotFound`（message 注明来源是显式引用还是目录槽位）。

### 4.5 模型挂载组合规则

模型挂载由两个输入组合而成，各管一侧：

| 输入 | 维护者 | 职责 |
|---|---|---|
| `ModelVersion.storage` | 平台管理员 | 模型物理上存在哪里、以什么方式提供：节点本地 HostPath（已预分发）、共享存储动态 PVC（`Dynamic`）、预建存储单元的静态 PV（`Static`），或 S3 对象前缀的引用传递（`S3`：URI + 凭据，引擎自行拉取）。 |
| `roles[].podTemplate.mounts[]` | Profile 管理员 | 模型在容器内出现的位置（`at`）。推理引擎的 launcher 通常硬编码模型路径，因此 `at` 必须与引擎期望一致——这是引擎契约。 |

v1alpha1 每个服务只有一个主模型：`mounts[].model` 固定为 `main`；多模型（`models.<key>`）已预留（见 TODO）。下文资源与卷名中的 `<key>` 即模型 key，v1 恒为 `main`。

**渲染规则**（按 role）：卷类策略（`HostPath`/`Dynamic`/`Static`）对 `mounts[]` 的每一项，Controller 生成一个 volume 和一个 volumeMount；`S3` 策略无模型卷，见下行：

| strategy | 生成的 volume | 生成的 volumeMount |
|---|---|---|
| HostPath | `hostPath{path: storage.hostPath.path, type: Directory}`，卷名 `model-<key>` | `{name: model-<key>, mountPath: at, readOnly: true}` |
| Dynamic | `persistentVolumeClaim{claimName: <isvc>-model-main[-<mv>]}`；PVC 由 Controller 在用户 ns 创建（accessModes 固定 `ReadOnlyMany`；`storageClassName`/`capacity` 来自 ModelVersion；ownerRef → isvc） | 同左，另加 `subPath: storage.dynamic.subPath`（共享存储内的模型目录 `<model>/<version>`） |
| Static | `persistentVolumeClaim{claimName: <isvc>-model-main[-<mv>]}`；PVC 由 Controller 在用户 ns 创建（ownerRef → isvc），通过 `selector` 匹配 PV 标签 `ai.cubestack.io/model-version` 绑定到指向 `status.rootPath` 的静态 PV（`Retain`；PV 创建主体见 §7 TODO） | 同 HostPath：不带 `subPath`——subvolume 即模型根目录 |
| S3 | 无模型卷。`credentialsRef` 设置时，为引用 `{{ model.credentialsPath }}` 的 role 注入 secret 卷 `secret{secretName: <isvc>-model-main[-<mv>]-credentials}`（平台凭据副本，§3.1 S3 策略） | 模型无 volumeMount；凭据卷以 readOnly 挂载到平台固定路径；`{{ model.path }}` 解析为 `storage.s3.uri` |

- `readOnly` 在 v1 固定为 `true`：模型卷只读，不支持通过该 API 写入模型数据（§3.1）。
- 生成的 volume/volumeMount 作用于该 role 的所有 Pod（LWS 的 leader 与 worker 共享同一模板，见 §3.2）。
- 不需要模型的 role（如 PD 分离的 router）不声明 `mounts[]`，也就不会有模型卷。

**`{{ model.* }}` 的上下文**：role 上下文（podTemplate）按该 role 在 `modelRefs` 中的条目解析；未列条目且引用了任何 `{{ model.* }}` 的 role 报 `Rendered=False, reason=ModelNotAssigned`。服务级上下文（asset data）只有模型属性（`model.name`/`version`/`architecture`/`quantization`）在单一 distinct 模型时有定义，异构时引用即 `Rendered=False, reason=ModelAmbiguous`；`{{ model.path }}` 与 `{{ model.credentialsPath }}` 是 role 作用域的变量，asset data 没有 role 上下文，引用即 `Rendered=False, reason=PhaseViolation`——asset 内容对所有 role 只渲染一份，一个挂载路径（或一份凭据的注入与否）无法同时满足挂载方式不同的多个 role。`status.model` 同样只在单一 distinct 模型时回显。

**`{{ model.path }}`**：按 role 解析（取该 role 的模型）："引擎视角模型位置"。卷类策略（`HostPath`/`Dynamic`/`Static`）下等于该 role 的 `mounts[]` 中 `model: main` 一项的 `at`，供模板引用模型路径而不硬编码；`S3` 策略下等于 `storage.s3.uri`。卷类策略下引用 `{{ model.path }}` 但未声明 `model: main` 挂载的 role，Controller 设置 `Rendered=False, reason=ModelNotMounted`；`S3` 策略的 ModelVersion 与声明 `mounts[]` 的 Profile 在 `Resolved` 阶段拒绝（`ModelStorageIncompatible`）——挂载与 URI 是两种引擎契约，不允许渲染期静默切换。同一 ModelVersion 被多个 role 引用时各 role 按自己的 `mounts[]` 解析，`at` 不同也合法；asset data 不可引用该变量（见上）。

**`{{ model.credentialsPath }}`**：按 role 解析（取该 role 的模型；该模型不是 `S3` 策略时不可用）。S3 凭据文件的平台固定路径（约定 `/var/run/cubestack/model-credentials`，**单文件**：源 Secret 约定单键 `credentials`，Controller 以 volumeMount `items` 映射为单文件；内容格式平台不解释——AWS 系、自建 S3（MinIO 等）或其他对象存储的凭据表示均由源 Secret 的内容决定）；Controller 只对引用该变量的 role 注入凭据 Secret 卷（readOnly；副本与同步见 §3.1 S3 策略）——凭据卷注入是逐 role 的：同一 ModelVersion 被多个 role 引用时，只有引用该变量的 role 得到卷，未引用的 role 不带；asset data 不可引用该变量（见上），因此不存在"asset 指向一个 Pod 里不存在的文件"的组合。引擎侧如何消费该文件由 Profile 的 `args`/`env` 接线（按其 SDK/CLI 的凭据文件机制指向此路径），endpoint、region 等坐标同样由 Profile env 静态传入。需要凭据的 role 通常同时引用两个变量：`{{ model.path }}` 传 URI、`{{ model.credentialsPath }}` 接线凭据。`storage.s3.credentialsRef` 未设置时引用该变量，Controller 设置 `Rendered=False, reason=ModelCredentialsUnresolved`。

**多机 HostPath**：`workload.group.size>1` 时，组内所有节点都必须已预分发该模型；`nodeSelector` 和 GPU 型号节点池用于限制可调度节点（与 §3.1 `storage.hostPath.path` 说明一致）。

## 5. 更新与升级

### 5.1 升级方式与更新判断

ModelVersion 与 InferenceRuntimeProfile 的 spec 均不可变（§3.1、§3.2），因此"升级"不是修改对象，而是切换引用：

| 升级动作 | 操作 |
|---|---|
| 模型升级 / 回滚 | 管理员创建新的 ModelVersion（存储策略属于 spec，变更存储也必须新建对象）；用户修改 `spec.modelRefs` 中对应 role 的条目指向新版本。 |
| 运行配置升级 / 回滚 | 管理员创建新的 InferenceRuntimeProfile（名称带版本标识，见 §3.2 命名规则）；用户修改 `spec.profileRef` 指向新版本。 |
| 参数调整 | 用户在 Profile 授权的 `overrides[]` 范围内修改 `spec.overrides`；是否触发工作负载更新由 template-hash 判断，见下文。 |
| 服务级 env 调整 | 用户修改 `spec.env`；env 属于渲染后的 Pod 模板，按 template-hash 判断并滚动受影响的 role。 |

**template-hash**：Controller 每次 reconcile 完整渲染后，为每个 role 的工作负载计算 template-hash，写入 Pod 模板 annotation（`ai.cubestack.io/template-hash` 及分项 hash），据此决定创建、滚动、扩缩容或跳过（§4.1 步骤 5）。hash 的输入包括：

- 渲染后的 Pod 模板（LWS 为 `leaderWorkerTemplate.workerTemplate`，Deployment 为 `spec.template.spec`，含模板的 labels 与 annotations）；
- 创建的 asset 内容 hash——必须参与计算，否则 ConfigMap 更新后不会有任何滚动，故障重建的 Pod 可能使用新脚本但保留旧模板配置；
- 模型存储配置 hash——存储配置变化会使渲染后的工作负载配置随之变化，因此按模板变更处理并触发滚动更新（§3.1）。该项按 role 计算，取该 role 在 `modelRefs` 中条目的模型存储配置，仅对消费模型的 role 参与计算：卷类策略下为声明 `mounts[]` 的 role，`S3` 策略下为引用 `{{ model.path }}` 的 role；不消费模型的 role（如 router）不因模型存储变化而重启。`S3` 的凭据 Secret 副本内容不参与 hash（轮换不触发滚动）。

已解析 override 不单独参与综合 hash：渲染后的 Pod 模板已内嵌被引用的 override 值（模板变化由 Pod 模板 hash 覆盖），只影响 asset 数据的 override 由 asset 内容 hash 覆盖。因此"仅副本数变化"（如 `workload.replicas` 绑定 `{{ overrides.* }}` 时只改该 override）不会改变综合 hash，按扩缩容处理而非滚动。`spec.env` 同理：它已合并进渲染后的 Pod 模板，由第一条输入覆盖，不单独参与综合 hash；`status.profile.revision` 只覆盖 Profile 与 asset 内容，env 不改变它。

比较的是**最终渲染结果**，而非 Profile 字段本身：例如用户值覆盖了被修改的默认值时，渲染结果未变，就不触发滚动，只更新 `status.profile.revision`。存储配置中的容量字段（`storage.dynamic.capacity` / `storage.static.capacity`）是 `resource.Quantity` 类型，参与 hash 前必须先解析并取规范序列化值（如 `1024Mi` 归一化为 `1Gi`），避免语义等量的不同书写被误判为存储配置变更。

按变更类型，Controller 的处理方式如下：

| isvc 变更 | template-hash | 处理方式 |
|---|---|---|
| 仅副本数变化 | 不变 | 只更新各工作负载的 `spec.replicas`，不触发滚动（`Progressing=Scaling`）。 |
| 模板变化（切换 `modelRefs` 条目 / `profileRef`，或修改影响模板的 override、`route.modelName` 等） | 变化 | 按下文的更新顺序按 role 逐个更新（`Progressing=Rollout`）；涉及 PVC 重建的存储变更除外，见下文。 |
| role / asset 集合变化（切换到拓扑不同的 Profile） | —— | 新增资源按拓扑序创建并做就绪门控（§4.3）；不再期望的旧资源按下文规则清理。 |

**模型存储配置变更与 PVC**：模型存储配置参与 template-hash（§3.1），变更按模板更新处理。但 PVC 的部分字段创建后不可原地修改，滚动更新无法覆盖所有情形，需按下表处理（**目标行为**——当前实现仅按模板变更滚动更新工作负载，PVC 对象本身创建后不更新，见 §7 TODO）。下表适用于 `Dynamic`；`Static` 的静态 PV/PVC 变更处理见 §7 TODO：

| 存储变更 | 处理方式 |
|---|---|
| `subPath` 变化 | 只在 volumeMount 中体现，随 Pod 模板滚动更新，PVC 对象不变。 |
| `capacity` 增大（`storageClassName` 不变） | 原地扩容 PVC 后滚动更新；前提是对应 StorageClass 开启 `allowVolumeExpansion`，否则按下一条重建。 |
| `storageClassName` 变化、`capacity` 缩小 | PVC 无法原地修改，滚动更新也不可行——新 Pod 必须在新 PVC 就绪后才能启动，而旧 PVC 受 `pvc-protection` 保护，在被 Pod 使用期间无法删除。Controller 按整体重建执行：先删除引用该 PVC 的工作负载，待 Pod 释放后删除并重建 PVC，再按新模板重新创建工作负载。重建只管理 PVC 对象本身，不影响共享存储内的模型数据（§3.1）；但服务在重建期间完全不可用，属计划内中断，灰度计划应将其计入（§5.2）。 |
| `HostPath` ↔ `Dynamic` 互切 | 渲染出的 volume 结构不同，按模板变化滚动；切换到 `Dynamic` 时新建 PVC，切出后旧 PVC 按残留资源清理规则保留。 |
| `S3` ↔ 其他策略互切 | 渲染产物结构不同（无模型卷、新增凭据 Secret 卷），按模板变化滚动；切到 `S3` 时创建凭据 Secret 副本，切出后副本与模型 PVC 一样不参与清理，保留至 isvc 删除。 |

**更新顺序**：模板变化时按 role 逐个更新：**被依赖的 role 先更新，端点 role 最后更新**（与创建时的拓扑序一致，见 §4.3）。一个 role 的工作负载更新完成且就绪后，才更新下一个（**目标行为**——当前实现已对模板变化的 role 做依赖收敛门控：其 `dependsOn` 依赖未采用新模板且未就绪时该 role 的滚动等待；无依赖关系的 role 仍并行滚动，全局串行推进见 §7 TODO）；单个 role 内由该工作负载自身完成更新（LWS 与 Deployment 均为 `RollingUpdate{maxSurge: 0, maxUnavailable: 1}`，固定策略见 §4.3）。

**校验或渲染失败**：新配置不会写入集群，已存在的有效配置保持不变（见 §2.2）。

**残留资源清理**：`profileRef` 切换后，若新旧 Profile 的 role 集合或 asset 集合不同（例如新拓扑去掉了某个 role），不再被期望的旧资源（`<isvc>-<旧 role>` 的工作负载与 Service、`<isvc>-<旧 asset>` ConfigMap）会变成孤儿——ownerRef 仍指向 InferenceService，GC 只在 isvc 删除时生效。Controller 在每次渲染成功后，对比期望资源集与现存的自有资源（ownerRef 指向本 isvc 且带 `managed-by: inference-Controller` 标签），删除多余项；被删除 role 的服务随之立即终止，可用性影响见 §5.2。模型 PVC 不参与清理，保留至 isvc 删除时由 GC 回收。

### 5.2 升级过程中的可用性

本设计的更新不保证零中断；它保证**更新顺序确定、影响可预期**。单个 role 在更新期间是否可用，由该 role 工作负载的固定更新策略（§4.3）与副本数共同决定：

| 工作负载 | 更新策略 | `replicas = 1` | `replicas ≥ 2` |
|---|---|---|---|
| `LeaderWorkerSet` | `RollingUpdate{maxSurge: 0, maxUnavailable: 1}` | 重载模型期间该 role 完全不可用 | 逐组更新：容量降级，但通常不停止服务 |
| `Deployment` | `RollingUpdate{maxSurge: 0, maxUnavailable: 1}` | 完全不可用（等价 Recreate） | 逐个更新：容量降级，但通常不停止服务 |

由此可以预判每种升级路径的服务影响：

- **更新 LWS role**（模型或运行配置升级，如 prefill/decode）：`replicas ≥ 2` 时通常不中断；`replicas = 1` 时是一次计划内中断。PD 场景下整条流水线的可用性取决于冗余最少的 role：prefill 为单副本时，即使 decode 有冗余，prefill 更新期间整条流水线也会停止生成。
- **更新端点 role**（如 PD router）：端点 role 按 §5.1 的顺序最后更新，其更新窗口发生在升级流程的末段。router 为 CPU-only HTTP 入口，流量经 Service 与网关转发，不应使用 hostNetwork（见 §3.2 `podTemplate.hostNetwork`），因此与 LWS 使用相同的滚动策略：`replicas ≥ 2` 时更新不停止服务，`replicas = 1` 时是计划内中断（等价 Recreate）。
- **拓扑变化**（切换到 role 集合不同的 Profile）：被清理的旧 role 立即终止（§5.1）；若它在数据路径上（例如端点 role 更名），服务从旧 role 删除到新 role 就绪之间中断。
- **修改公开名称（`modelName`）**：改变的是客户端请求体里的 `model` 值，目录入口 hostname 不变。旧目录名在新条目生效后立即失效，该 model 名的请求返回 404，客户端必须改用新名。另外，若 Profile 的模板引用了 `{{ route.modelName }}`（模板 hash 随之变化，触发滚动），滚动期间新目录名的请求仍可能命中尚未更新的旧 Pod，直到全部 Pod 更新完成前返回 404。
- **回滚耗时与升级相当**：滚动过程中切回旧版本会再次触发完整滚动。大模型加载通常需要数十分钟，因此灰度计划应把升级和可能回滚的时间都计入中断预算；回滚还要求旧 ModelVersion 与旧 InferenceRuntimeProfile 仍然存在（见 §3.1、§3.2 的删除注意事项）。

**结论**：v1alpha1 可以通过冗余在更新时保留 LWS role 的服务能力——关键 role（尤其是 PD 的 prefill）应配置至少两个副本。但以下情形仍是计划内中断：单副本 role 更新、拓扑变化中被清理的 role，以及需要整体重建的 PVC 存储变更（§5.1）。完整零中断需要 `maxSurge = 1`（更新期间占用双倍 GPU）或服务级蓝绿切流（新旧两套服务并存、由网关按权重切流），两者都需要额外的 GPU 容量或网关能力，不在 v1alpha1 范围内。

## 6. API 演进

### 6.1 变更分类

| 变更 | 兼容性 | 处置 |
|---|---|---|
| 新增可选字段 | 向后兼容 | 同 apiVersion 内合入，存量对象与客户端零动作 |
| 枚举扩值 | 向后兼容（写方仅 Controller/管理员，旧值路径不受影响） | 同增量 |
| 渲染上下文新增命名空间/字段 | 向后兼容，但属 API 契约变更需评审，需遵循 "未知占位符 = 渲染失败" 的封闭性契约 | 同增量 + 评审 |
| condition type / reason 新增 | 向后兼容 | 同增量 |
| 删除/重命名字段、改变字段语义、收紧校验规则（如可选变更为必填） | **breaking** | 新 apiVersion + 并存 served + 迁移公告。注意 K8s 仅在写入时校验（ratcheting）：存量对象不受收紧影响，但"同样的值老对象能跑、新写入被拒"会造成困惑，故归入 breaking |

### 6.2 版本升级

- `v1alpha1` 可随时变更，不保证兼容，但变更须公告；
- 等真实多用户使用稳定后升 `beta`。

**GPU 解耦升级的 operator 注意**：

- **Profile VAP 的校验时机不同**：命名规则 `<engine>-` 前缀只在 CREATE 时校验，策略部署前创建的存量对象即使名称不带该前缀也仍可继续做 metadata 更新；但 `engine.version` 的构建线规则（格式 + 禁止 MACA/厂商 token）在 CREATE 与 UPDATE 上都会执行。存量 profile 若在 `engine.version` 写入了厂商 token（如 `vendor-0.5.12-rc1`），连 metadata-only 更新都会被 VAP 拒绝。升级前需把这些 profile 重建为构建线写法（如 `0.5.12`），并同步迁移引用它的 `profileRef`。
- **`gpuTypes` 没有兼容推导**：GPU role 存在而 `spec.gpuTypes` 缺失（或多出 key）时直接 `Resolved=False, reason=GPUTypeMismatch`——实现是终态语义，没有从旧 `accelerator` 推导的迁移路径，`GPUTypeRequired` 不属于本 API。升级后需为每个引用 GPU profile 的存量服务写入逐 role 卡型；候选值取节点 vendor product label 上的具体型号。
- **GPU 目录与 controller 必须同一次发布升级**：目录条目的 `resource` / `productLabel` 是必填字段，新 controller 遇到缺少它们的旧目录直接 `CatalogInvalid`；目录是严格解码（`UnmarshalStrict`），旧 controller 遇到带新字段的目录同样 `CatalogInvalid`。因此没有"先升目录"或"先升 controller"的兼容顺序：installer 必须把 `cubestack-gpu-catalog` ConfigMap 与 operator 镜像/Chart 作为同一次发布同时更新（目录由 installer 维护，不由 Chart 安装，见 `operator/config/catalog/`）。升级窗口内 GPU 服务 `Resolved=False, reason=CatalogInvalid`、工作负载停止更新，但已运行的 Pod 不受影响；两侧都更新后下一次 reconcile 恢复。回滚同样必须成对回滚。
- **GPU 目录与构建线**：`cubestack-system/cubestack-gpu-catalog` 由 installer 维护，目录 ConfigMap 变化会触发所有服务的 reconcile。影响该服务解析结果的部分（镜像、entrypoint CM 名/内容）进入模板 hash 并滚动服务，无关条目不滚动（§4.4、§5.1）；需要固定构建线的 profile 显式写 `engine.version`——它只固定构建线，不固定线内构建。

## 7. TODO

- [ ] ModelVersion：支持模型溯源，如新增 `source{registry, repo, revision}` 记录来源，revision 可以考虑使用 HuggingFace/ModelScope 的 revision commit ID（与模型导入管线合并考虑）。
- [ ] ModelVersion：支持更多的模型存储策略，如 puller sidecar / image volume，以及节点缓存（S3 拉取到节点本地缓存后直接挂载节点路径——HostPath 家族的自动化演进，与 Static 的共享存储单元形状不同，设计要点见模型存储设计文档待办）。
- [ ] S3 直连策略（`storage.strategy: S3`，API 契约见 §3.1 / §4.5）的存储侧设计，在模型存储设计文档另起一节展开（与该文档 §7 的 S3 懒加载缓存 CSI——Static 契约的后端变体——区分，勿混读）：operator 配置段（endpoint 与凭据根约定）、controller 存在性检查的自身凭据来源（区别于消费侧 `credentialsRef`）、凭据 Secret 的 scope 管理与轮换流程、每 Pod 全量拉取的带宽特征、数据完整性（前缀 revision 约定、manifest/etag 校验，与模型导入管线合并考虑）。
- [ ] Static（CephFS 静态供给）的剩余实现项（API 与消费侧设计已完成，见 §3.1）：静态 PV 的 controller 自动创建与回收（需集群级 PV RBAC 与 Released PV 回收；PV 携带 `ai.cubestack.io/model-version` 标签供 PVC selector 绑定，契约见 §3.1）；subvolume 删除重建（uuid 变化、`status.rootPath` 更新）后的 PV 重建流程；operator 与 Ceph 的只读集成（go-ceph FSAdmin 的 `getpath` 与 quota 读取，凭据复用 rook-ceph 既有 Secret，网络可达 mon）。
- [ ] 静态 PV 自动化的目标设计需要在模型存储设计文档中展开：PV 创建/回收的时机与策略、与当前手工 runbook 的过渡与共存。
- [ ] 模型导入管线（Static 供给侧自动化，目标设计待展开）：`spec.source{registry, repo, revision}` 下载来源声明；供给状态机（创建/确认 subvolume 与 quota → 下载 → 校验 → `DataReady`）；subvolume 内 manifest（记录 ModelVersion UID + revision）校验，防止同名重建后 `getpath` 挂载到旧数据；下载载体选型（Job vs puller sidecar）。当前由平台管理员按存储供给流程手工完成。
- [ ] ModelVersion 删除的存储清理：finalizer + `subvolume rm`（与导入管线共享 go-ceph 基础设施）；"无消费者"的精确定义（`usedBy` 为空 + 无 Bound 消费者 PV，Released PV 的处理待定）；Ceph 不可达时 finalizer 的失败语义（避免永久阻塞对象删除）。当前为手工 runbook（同名重建的存储侧残留规则见 §3.1）。
- [ ] 平台验证（`Dynamic` 前提）：确认模型 StorageClass（如 JuiceFS）的实际供给机制满足"动态供给出的卷可见共享根目录及其中已预放的 `<model>/<version>`"，且 reclaimPolicy 在 PVC 删除时不会回收共享数据——§3.1 存储与 PVC 创建规则的两条安全前提依赖该验证。
- [ ] 模型存储配置变更的 PVC 处理（§5.1 表格，`Dynamic`）：`capacity` 增大的原地扩容（依赖 StorageClass 的 `allowVolumeExpansion`），以及 `storageClassName` 变化 / `capacity` 缩小的整体重建（先删除引用该 PVC 的工作负载 → 待 Pod 释放后删除并重建 PVC → 按新模板重建工作负载）。当前实现仅按模板变更滚动更新工作负载，PVC 对象本身创建后不更新（create-only）。
- [ ] 更新顺序的全局串行推进（§5.1）：无依赖关系的 role 也逐个滚动——一个 role 的工作负载更新完成且就绪后，才更新下一个——使中断窗口可预测（§5.2）。**依赖收敛门控已实现**（模板变化的 role 等待其 `dependsOn` 依赖采用新模板且就绪，幂等推进无需跨 reconcile 状态）；剩余差距仅是无依赖关系 role 的并行滚动 vs 全局串行。
- [ ] ModelVersion / InferenceRuntimeProfile 的 in-use finalizer：组织对象仍被引用时删除。
- [ ] InferenceRuntimeProfile：增加 leaderPatch：为 leader 和 worker 提供差异化配置，通过受控合并写入 LWS `leaderTemplate`。仅在两者启动入口不同（如 Ray head/worker、MPI launcher）或 leader 资源不同的引擎中使用。
- [ ] InferenceService：多模型挂载（`mounts[].model` 的多 key 形态，§4.5 已预留；当前固定 `main`）与每 role 独立模型引用（异构厂商的引擎可能需要不同权重格式或量化时，prefill/decode 挂载不同的模型制品）。两者相互关联，需要一起做独立的 API 设计。
