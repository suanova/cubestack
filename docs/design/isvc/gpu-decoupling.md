# InferenceRuntimeProfile 与 GPU 解耦设计

关联 issue：`suanova/model-collection#53`（bundle 按引擎/模型重组 + GPU→引擎目录）

本文描述 InferenceRuntimeProfile / InferenceService 的 API 变更、controller 的解析行为、GPU 目录格式，以及两个仓库（`cubestack`、`medicine-bundles`）的改动清单。

## 1. 目标

1. **profile 不携带 GPU 事实**：不写 `accelerator`、镜像、GPU nodeSelector；profile 只描述"怎么服务"——引擎、拓扑、probe、overrides、asset 槽位。
2. **用户按 role 选择 GPU 类型**：ISVC 上 `gpuTypes` 指定每个 GPU role 的卡型；controller 从平台 GPU 目录解析 vendor、镜像、GPU 资源名、节点型号约束。
3. **目标场景**：用户用一份 ISVC 表达"deepseek-v4 跑在 MXC550 上、用 sglang、PD 分离"：

```yaml
spec:
  modelRef: deepseek-v4-flash-w8a8
  profileRef: sglang-deepseek-v4-pd
  gpuTypes:
    prefill: MXC550
    decode: MXC550
  overrides: {prefillReplicas: 1, decodeReplicas: 1, rdmaDevices: mlx5_1}
```

4. **新 GPU 类型只改目录**：新增卡型、更新引擎镜像/entrypoint 不需要改任何模型或 profile。

## 2. 现状与耦合点

当前 profile 同时承担"怎么服务"和"跑在哪"：

| 耦合点 | 现状 | 问题 |
| --- | --- | --- |
| `spec.accelerator` | 必填 `{vendor, models}`，决定 GPU 资源名与型号 nodeSelector | 同一份服务配置无法被不同 GPU 复用 |
| `roles[].accelerator` | 按 role 覆盖，用于异构 PD（#306） | 异构只能由 profile 作者预定义，用户无法选择 |
| `spec.engine.version` | 引擎版本写进 profile | 版本实际由镜像决定，双份事实 |
| `roles[].podTemplate.image` | 每 role 必填写死镜像 | 换 GPU 厂商必须复制整份 profile |
| `roles[].nodeSelector` | 写死 `metax-tech.com/gpu.product: {{ overrides.*_metax_model }}` | GPU 型号选择散落在 override 里，且绑定厂商 |
| `spec.modelRequirements` | 模型兼容门禁 | 共享 profile 写 `['*']` 后形同虚设 |
| `assets[].configMapRef` | profile 写死 entrypoint CM 名 | CM 是模型/引擎产物，profile 不应携带 |

调研结论（`model-collection` 现有 11 个 bundle）：

- vLLM 的 entrypoint 脚本 **不含任何厂商相关行**；厂商差异只在镜像、GPU 资源名、product label。
- sglang 的差异集中在 fabric env（已 CUDA/MACA 双写）与模型特定 flag/workaround。
- 把 11 份脚本逐行对比后，差异来源从大到小是：**模型不同 > 引擎构建版本不同 > 运行模式（tp/pd）不同 > GPU 厂商不同**。也就是说，脚本之所以千差万别，主要不是因为换了 GPU，而是因为换了模型：parser、量化、speculative 算法、workaround 都是模型级差异；vLLM 脚本里没有任何厂商相关行，sglang 也只有一段 RDMA/集合通信环境变量与厂商有关。7 个 sglang bundle 用了 4 个不同构建（0.5.12 ×2、0.5.13、0.5.14），vLLM 统一在一个镜像。
- operator 对 entrypoint CM 只做占位符渲染、复制、哈希，不解析 shell；引擎知识全部在 bundle 里。

## 3. 总体设计

### 3.1 分层

| 分层 | 对象 | 携带什么 | 期望职责 |
| --- | --- | --- | --- |
| 模型 | ModelVersion | storage / architecture / quantization | 描述"模型是什么"：产物在哪、怎么存、什么架构与量化。不携带引擎、镜像、GPU 或拓扑信息 |
| 运行时 | InferenceRuntimeProfile | `engine.name`、roles 拓扑、probe、common overrides、asset 槽位（无 source） | 描述"这一族模型怎么服务"：引擎、拓扑、探针、用户可调参数。不携带具体 checkpoint、镜像、GPU 事实 |
| 服务 | InferenceService | `modelRef`、`profileRef`、`gpuTypes`（role → 卡型）、overrides | 描述"这一次部署"：选哪个模型、哪份运行时、每个 GPU role 用哪种卡、用户参数。不定义拓扑与引擎细节 |
| 平台 | 运行时目录（ConfigMap） | GPU 类型 pattern → vendor、引擎构建（镜像 + entrypoint CM 槽位映射） | 描述"平台上有哪些运行时产物"：卡型到 vendor / 构建 / 入口的映射，由 installer 维护。不承载模型事实 |
| 平台 | Controller | 无 spec（读取上述对象） | 把三层声明合成为工作负载：解析 gpuTypes 与目录、注入镜像 / 资源名 / 节点约束 / entrypoint source、校验并回显解析结果 |

### 3.2 已确认的决定

| # | 决定 |
| --- | --- |
| D1 | 保留 `profileRef`（A 方案）；engine 属于 profile，ISVC 不新增 engine 字段 |
| D2 | ISVC 新增 `gpuTypes: {<role>: <gpuType>}`；key 必须恰好覆盖 profile 中请求 GPU 的 role，无默认值、无通配 |
| D3 | profile 删除 `spec.accelerator`；GPU 型号约束改由 controller 按 role 注入 |
| D4 | `roles[].podTemplate.image` 改为可选；空时由目录按 role 的 GPU 类型注入 |
| D5 | `assets[].configMapRef` 改为可选；空表示槽位，source 由目录按 (引擎构建, 槽位名) 解析 |
| D6 | 运行时目录为 `cubestack-system/cubestack-gpu-catalog` ConfigMap（GPU 类型 + 引擎构建 + entrypoint），由 installer 维护 |
| D7 | 目录条目把镜像与 entrypoint CM 绑定到同一个"引擎构建"（build），保证脚本与镜像同一构建线 |
| D8 | profile 定位为**模型族**：族由 `modelRequirements`（architectures + quantization）声明；族内共享一份 profile，per-checkpoint 例外单独出 profile 或走 `custom` |
| D9 | `modelRequirements` **保留**：它既是"族"的唯一定义，也是 resolve 门禁与控制台过滤依据 |
| D10 | `engine.version` **可选**，语义为**构建线**（如 `0.5.14`、`0.5.12-h3-patch`），不含 MACA/厂商信息。省略时由目录决定：该卡型上该引擎恰好一条线则用之，多条则用该引擎条目的 `default`，无 `default` → 解析失败；显式指定则 pin 到该线 |
| D11 | 删除 `roles[].accelerator`（#306 的 profile 侧部分回退）：异构只由 ISVC `gpuTypes` 表达 |
| D12 | 目录变更即滚动存量服务（与 asset 源 CM 变更一致）；需要固定的 profile 用显式 `engine.version` pin 构建线 |

### 3.3 待决

无。原 O1–O5 的结论已并入 §3.2（D8–D12）与正文。

## 4. API 设计

### 4.1 InferenceService

```go
type InferenceServiceSpec struct {
    // ... modelRef, profileRef, overrides, env, route 不变

    // GpuTypes maps a role name to the GPU product type that role runs on.
    // Keys must equal the set of roles in the resolved profile that request
    // GPUs (podTemplate.resources.gpuPerPod is set); missing or extra keys fail
    // resolution. Values are concrete product types (e.g. MXC550), never
    // patterns, and must resolve through the platform GPU catalog.
    // +optional
    // +kubebuilder:validation:MaxProperties=16
    GpuTypes map[string]string `json:"gpuTypes,omitempty"`
}
```

规则：

- `gpuTypes` 的 key 集合必须**恰好等于** profile 中 `gpuPerPod > 0` 的 role 集合：
  - 缺 key → `Resolved=False, reason=GPUTypeMismatch`，message 列出缺失 role；
  - 多 key（含 CPU-only role）→ 同样 `GPUTypeMismatch`。
- value 必须是具体型号；含 `*` 等通配字符 → `GPUTypeInvalid`。
- value 未命中目录任何条目 → `GPUTypeNotFound`。
- 异构 PD 由 per-role 取值表达：`prefill: MXC550, decode: MXC900`。

Status 增加回显（排障必需，profile 不再能看到最终镜像）：

```go
type RuntimeStatus struct {
    Engine string `json:"engine"`           // profile.spec.engine.name
    Build  string `json:"build,omitempty"`  // 目录构建 ID，如 sglang-0.5.14-maca-3.8.2.122
    Image  string `json:"image,omitempty"`  // 解析出的引擎镜像
}

type RoleStatus struct {
    // ... 现有字段
    GPUType string `json:"gpuType,omitempty"` // 该 role 解析出的卡型；CPU role 为空
    Image   string `json:"image,omitempty"`   // 该 role 实际镜像
}
```

`status.assets[].source` 已回显 entrypoint CM 名，保留。

`Runtime.Build/Image` 只在服务内所有带镜像的 role 解析到同一构建时填写；异构（多个构建）时留空，以 `roles[].image` 为准（每个 role 的解析结果始终是权威值）。

新增 `Resolved=False` 的 reason：

| reason | 触发 |
| --- | --- |
| `GPUTypeMismatch` | gpuTypes 的 role 集合与 profile 不一致 |
| `GPUTypeInvalid` | value 不是具体型号 |
| `GPUTypeNotFound` | value 未命中 GPU 目录 |
| `EngineUnavailable` | 目录条目中没有 profile 的引擎 |
| `EngineVersionUnavailable` | profile 显式指定的构建线在该卡型的引擎条目中不存在 |
| `EngineVersionRequired` | `engine.version` 省略，且该卡型上该引擎有多条线但没有 `default` |
| `EntrypointNotFound` | 引擎构建缺少 profile 声明的 asset 槽位 |
| `ImageAmbiguous` | CPU-only role 未显式声明 image，且服务解析出多个构建 |
| `EntrypointBuildMismatch` | role 的显式 image 与目录构建镜像不一致，但某个 asset 槽位的 source 来自该构建 |
| `GPUTypeRequired` | 迁移期 `gpuTypes` 缺失且无法从旧 accelerator 推导（见 §10） |
| `CatalogInvalid` | 目录 ConfigMap 缺失或 YAML 解析失败 |
| `GPUInteropUnsupported` | PD 各 role 解析出的构建 KV 互通组不同（见 §4.4） |

### 4.2 InferenceRuntimeProfile

删除/调整：

| 字段 | 变更 |
| --- | --- |
| `spec.accelerator` | **删除**（D3） |
| `spec.engine.name` | 保留，必填；用于目录查询与 status 回显 |
| `spec.engine.version` | **可选（D10）**：语义为**构建线**（如 `0.5.14`、`0.5.12-h3-patch`），不含 MACA/GPU 信息。省略 = 跟随目录（恰好一条线或目录的 `default`）；显式写 = pin 到该线。之所以可选：镜像统一后多数引擎只有一条线，写版本是冗余；同时给需要固定验证线的 profile 保留显式选择。不采用 flavor 进 `engine.name` |
| `roles[].accelerator` | **删除（D11）**：异构只由 ISVC `gpuTypes` 表达；#306 的 profile 侧字段、VAP 规则与 renderer 分支一并回退 |
| `roles[].podTemplate.image` | 改为可选（D4） |
| `assets[].configMapRef` | 改为可选（D5）；有值 = 显式 source（custom 逃生口），无值 = 目录槽位 |
| `spec.modelRequirements` | **保留（D9）**：声明 profile 服务的模型族（architectures + quantization），resolve 继续做门禁；"族"由它定义，不需要新字段；控制台用它把模型与 profile 对上 |
| printcolumn `Vendor` | 删除（字段已不存在）；保留 `Engine` |

asset 槽位语义：

```yaml
assets:
- name: prefill                 # 槽位名，同时是目录 entrypoints 的 key
  mount: {path: /scripts/prefill, mode: 0755}
- name: entrypoint
  mount: {path: /scripts, mode: 0755}
```

- 无 `configMapRef` 时，controller 从 `目录.builds[build].entrypoints[<asset.name>]` 取 CM 名；缺失 → `EntrypointNotFound`。
- 有 `configMapRef` 时行为与今天完全一致（`custom` 引擎的逃生口）。

本设计中「请求 GPU 的 role」定义为 `podTemplate.resources.gpuPerPod` 字段存在（非 nil），而不是渲染后的数值：该字段允许模板，渲染阶段已强制解析为正整数（renderer 现有校验），因此字段存在与实际请求 > 0 张卡等价，resolve 阶段无需渲染 override 即可判定集合。

`podTemplate.image` 注入规则：

- 有显式值 → 使用显式值（兼容存量 profile / custom）。
- 混用校验：role 显式声明 image，而它挂载的某个 asset 槽位无 `configMapRef`（source 来自目录构建）时，显式 image 必须等于该 role 解析出的构建镜像；不等 → `Resolved=False, reason=EntrypointBuildMismatch`。不在目录中的自定义镜像，必须为它用到的所有槽位显式声明 source。
- 空 + role 请求 GPU → 该 role 解析出的构建镜像。
- 空 + CPU-only role → 服务内 GPU role 解析出的唯一构建镜像（即使这些 GPU role 的 image/source 都显式，也为 CPU role 解析一次）；多个构建 → CPU role 必须显式声明 image（否则 `Resolved=False, reason=ImageAmbiguous`），避免 router 静默跑在错误厂商的镜像上。
- 全 CPU 的 profile：`gpuTypes` 必须为空，所有 role 的 image 与全部 asset source 必须显式声明，不查询目录。
- `custom` 引擎：显式 image + 显式 source；目录只需为该卡型提供 `vendor`（`engines` 可缺省该引擎），不触发 `EngineUnavailable`。

### 4.3 profile 的定位：模型族

profile 服务的是**一族模型**，不是单个 checkpoint，也不是所有模型。族的定义就是 profile 的 `modelRequirements`：`architectures` + `quantization` 列出它支持的集合，resolve 用 ModelVersion 的 `architecture` / `quantization` 做门禁。

族内共享的参数以字面量写入 `podTemplate.env`；族内随 checkpoint 变化的量用 `{{ model.* }}` 参数化。渲染器目前已经暴露四个模型变量（`render.go` 的 `modelVars`）：`model.name`（即 `spec.model`）、`model.version`、`model.architecture`、`model.quantization`——不需要新的 API 字段。

```yaml
# sglang-deepseek-v4-pd：DeepSeek-V4 族，w8a8/fp16 都支持
spec:
  engine: {name: sglang, version: 0.5.14}    # 可选：构建线；镜像统一后可省略
  modelRequirements:
    architectures: [deepseek_v4]
    quantization: [w8a8, fp16]
  roles:
  - name: prefill
    podTemplate:
      env:
      - {name: MODEL_PATH, value: '{{ model.path }}'}
      - {name: TOOL_CALL_PARSER, value: deepseekv4}     # 族常量
      - {name: REASONING_PARSER, value: deepseek-v4}    # 族常量
      - {name: QUANTIZATION, value: '{{ model.quantization }}'}  # 族内可变
```

约束：

- 引擎参数映射（如 `w8a8` → `--quantization w8a8_int8`）留在 launcher 脚本里；operator 不解释这些值。
- **per-checkpoint 例外**（某 checkpoint 有独有 workaround、或与族内其他成员行为不一致）：单独出一份 profile（名字带 checkpoint），或走 `custom` 引擎。不用 overrides 硬凑——engine 事实不该让最终用户填。
- 不同族之间共享的是 **entrypoint launcher**（目录按构建索引）与 overrides 结构，不是 profile 对象本身。
- **不使用 ModelVersion 字段，也不用 installer 目录承载模型参数**：目录是平台事实（GPU/构建/入口），模型事实归模型仓库作者；放进目录会让每新增模型都需要平台侧改目录，形成跨团队瓶颈，且 ModelVersion 名版本化且不可变，目录键不稳定。

### 4.4 运行时目录（GPU 与引擎构建）

ConfigMap：`cubestack-system/cubestack-gpu-catalog`，installer 维护。

「目录」就是这个 ConfigMap：它承载 GPU 类型映射、引擎构建（镜像）和 entrypoint 槽位索引，所以严格说是**运行时目录**，不只是 GPU。`builds[*].entrypoints[*]` 的值是 **`cubestack-system` 中 entrypoint ConfigMap 的名字**（不是脚本内容）；controller 仍按现有流程读取该 CM 的 data、渲染占位符并复制为 `<isvc>-<slot>`。这些 entrypoint CM 的归属见 §8.4：按 issue #53 放在 medicine-bundles 的 `engines/` 下时，目录（installer）与模型仓库必须同版本发布；改由 installer 一并下发则目录自包含，但脚本离开模型仓库。

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: cubestack-gpu-catalog
  namespace: cubestack-system
data:
  catalog.yaml: |
    builds:
      sglang-0.5.14-maca-3.8.2.122:
        engine: sglang
        version: "0.5.14"              # 构建线，与 profile 的 engine.version 对应
        image: harbor.isuanova.com/suanova/sglang:0.5.14-maca.ai3.8.2.122-torch2.10-py312-ubuntu22.04-amd64
        kvInteropGroup: metax-maca-3.8   # 可选；PD 跨 role 校验
        entrypoints:
          entrypoint: sglang-0.5.14-tp-entrypoint
          prefill: sglang-0.5.14-pd-prefill-entrypoint
          decode: sglang-0.5.14-pd-decode-entrypoint
          router: sglang-0.5.14-pd-router-entrypoint
      sglang-0.5.12-h3-maca-3.8.2.7:
        engine: sglang
        version: "0.5.12-h3-patch"
        image: harbor.isuanova.com/suanova/sglang:0.5.12-maca.ai3.8.2.7-torch2.10-py312-ubuntu22.04-amd64-h3-patch
        entrypoints:
          entrypoint: sglang-0.5.12-h3-tp-entrypoint
      vllm-0.27.0-maca-3.8.2.302:
        engine: vllm
        version: "0.27.0"
        image: harbor.isuanova.com/suanova/vllm-metax:0.27.0-maca.ai3.8.2.302-torch2.10-py312-ubuntu22.04-amd64
        entrypoints:
          entrypoint: vllm-0.27.0-tp-entrypoint
          prefill: vllm-0.27.0-pd-prefill-entrypoint
          decode: vllm-0.27.0-pd-decode-entrypoint
          router: vllm-0.27.0-pd-router-entrypoint
    gpuTypes:
    - pattern: "MXC5*"          # glob，匹配型号 label 的值
      vendor: metax
      engines:
        sglang:
          default: "0.5.14"          # version 省略时的选择；只有一条线时可不写
          versions:
            "0.5.14": sglang-0.5.14-maca-3.8.2.122
            "0.5.12-h3-patch": sglang-0.5.12-h3-maca-3.8.2.7
        vllm:
          versions:
            "0.27.0": vllm-0.27.0-maca-3.8.2.302
    - pattern: "MXC550-PL"      # 精确条目优先于 glob
      vendor: metax
      engines:
        sglang:
          versions:
            "0.5.14": sglang-0.5.14-maca-3.8.2.122
```

解析规则：

1. 用户值必须精确等于一个具体型号（不允许 glob 输入）；目录用 pattern 匹配该值。UI 的候选值来自节点的 vendor product label（§8.3），不是目录 pattern。
2. 匹配优先级：精确 key > 最长/最具体的 pattern；多命中且无法裁决 → `GPUTypeNotFound`（message 列出命中的 pattern）。
3. `vendor` 决定 GPU 扩展资源名与 product label key（metax → `metax-tech.com/gpu` / `metax-tech.com/gpu.product`）；product label **的 value 是用户提供的具体型号**，不注入 pattern。
4. 构建选择：`engine.version` 显式指定 → 取 `engines[engine].versions[version]`，不存在报 `EngineVersionUnavailable`；省略 → 该引擎条目恰好一条线则用之，多条则取 `default`，无 `default` 报 `EngineVersionRequired`；引擎缺失报 `EngineUnavailable`（message 列出可用线与 default）。
5. PD 场景（profile 含 prefill/decode role）各 role 解析出的构建若 `kvInteropGroup` 不同 → `GPUInteropUnsupported`（可选校验，v1 可先只记录）。
6. 引擎/构建解析按需触发：任一 role 的 image 为空，或任一 asset 槽位没有显式 source 时查询 `builds`。GPU role 用自身的 `(gpuType, engine, version)`；CPU role 的 image 为空时用服务内 GPU role 解析出的唯一构建。image 与 source 都显式的 role 不依赖构建，但 GPU role 仍必须命中 `gpuTypes`（vendor 与节点约束的来源）。
7. 一个服务内各 GPU role 解析出的构建必须给出相同的 entrypoint 槽位映射（同一槽位 → 同一 CM）；不同则 `GPUInteropUnsupported`（v1 不支持跨脚本契约的异构 PD）。

同一 `(pattern, engine)` 下可并存多条构建线（当前 sglang 有 4 个构建），由 `versions` 映射；`default` 决定省略 version 时的选择。镜像统一后多数引擎只剩一条线，此时 version 可省略、`default` 也可不写。

新增 watch：目录 ConfigMap 变化时，重算所有引用它的 ISVC（通过 profile 反查），并按 §5.5 处理。

## 5. Controller 行为

### 5.1 resolve 顺序

1. profile / model 存在性、asset 源（显式或目录槽位）、model 兼容性（若保留 modelRequirements）。
2. `gpuTypes` 校验：key 集合 = profile 的 GPU role 集合。
3. 逐 role：gpuType → 目录条目 → vendor；再按 `(engine, engine.version 或 default)` → 构建；构建 → 镜像、entrypoint 槽位。
4. 记录解析结果（供 render 与 status 使用）；任何失败写入 `Resolved=False` 与首个 reason，message 汇总全部失败（沿用现有聚合方式）。

### 5.2 渲染与注入

- renderer 的 `EffectiveAccelerator(profile.Spec.Accelerator)` 改为消费 resolve 结果中的 per-role accelerator（vendor + 单一型号）：单型号 → `podTemplate.nodeSelector[productLabel] = gpuType`；不再有 `roles[].accelerator` 与 `accelerator.models` 多值 `In` 分支。
- `buildPodSpec` 的 vendor 参数来自 resolve 结果（原为 `role.EffectiveAccelerator(...).Vendor`）。
- 服务级/role 级 `nodeSelector` 与 product label 的冲突校验保留：同一 key 值不等于该 role 的 gpuType → `ModelSchedulingConflict`（建议改名 `GPUSchedulingConflict`，可暂不重命名）。
- asset 渲染流程不变：controller 取目录指向的源 CM 数据 → renderer 渲染占位符 → 复制 `<isvc>-<slot>`。

### 5.3 模板哈希与滚动

- 解析出的镜像、entrypoint CM 名与内容都进入 pod template hash / asset hash：目录变更 → 渲染结果变化 → 下一次 reconcile 滚动。
- `status.assets[].source` 记录实际使用的 entrypoint CM 名。

### 5.4 校验时机

- CRD/VAP 层：`gpuTypes` key/value 格式、profile 字段结构（如 asset 必须声明 mount 或 envFrom）。
- resolve 层：role 集合匹配、目录命中、引擎/槽位存在性、CPU role 镜像歧义、KV 互通。
- 原因：profile 名/角色集合在 CRD 层不可见，只能在 resolve 时校验。

### 5.5 升级语义（D12）

**目录变更即滚动存量服务**（D12），与今天 asset 源 CM 变更的行为一致：目录或其指向的 entrypoint 源 CM 变化 → 重新解析/渲染 → 模板 hash 变化 → 下一次 reconcile 滚动。`status.runtime` 与 `roles[].image` 回显解析结果，便于审计。需要固定在验证线上的 profile 显式写 `engine.version`，不跟随目录默认；注意它只固定**构建线**，不固定线内构建——installer 把该线映射到新镜像或 entrypoint 时仍按 D12 滚动。要固定到精确构建 ID，v1 不提供。

## 6. 目标场景（sglang PD on MXC550）

```yaml
apiVersion: ai.cubestack.io/v1alpha1
kind: InferenceService
metadata:
  name: dsv4-pd
spec:
  modelRef: deepseek-v4-flash-w8a8
  profileRef: sglang-deepseek-v4-pd
  gpuTypes:
    prefill: MXC550
    decode: MXC550
  overrides:
    prefillReplicas: 1
    decodeReplicas: 1
    rdmaDevices: mlx5_1
```

controller 解析链：

1. `profileRef=sglang-pd` → engine=sglang，roles={prefill,decode,router}，GPU roles={prefill,decode}。
2. `gpuTypes` 覆盖检查通过。
3. `MXC550` → 目录 pattern `MXC5*` → vendor=metax，构建 `sglang-0.5.14-maca-3.8.2.122`。
4. 注入：prefill/decode 镜像、`metax-tech.com/gpu`、`metax-tech.com/gpu.product=MXC550`；router 使用同一构建镜像（CPU role，唯一构建）。
5. asset 槽位 `prefill/decode/router` → 该构建的三个 entrypoint CM → 渲染、复制、挂载。
6. 模型参数（parser 等）来自 profile 的 `podTemplate.env`（§4.3），由模型仓库的 base + overlay 生成。

### 6.1 PD 扩缩容（1P1D → 2P3D，本次不实现）

本节记录已知限制，**不在本次改动范围内**：数量字段本身不改 API，但 PD 多副本依赖 router 多端点发现，见下文。

数量本身不改 API：`gpuTypes` 按 role，与副本数正交；副本数走 overrides：

```yaml
overrides: {prefillReplicas: 2, decodeReplicas: 3}
```

前提与限制：

1. **profile 必须把 replicas 模板化**：`workload.replicas: '{{ overrides.prefillReplicas }}'`。今天所有 PD bundle 都写死 `replicas: 1`，这是 bundle 侧改动，不涉及 CRD。
2. **operator 已具备的部分**：LWS replicas 可模板化；角色 Service 只选 leader（worker 不进流量）；另有 headless Service 用于逐 Pod 发现。
3. **PD router 是真正的缺口**：现有 router 脚本只接受一个 prefill URL + 一个 decode URL（ClusterIP）。多副本时 ClusterIP 会把 prefill 请求与 KV bootstrap 连接分散到不同 Pod，KV 交接可能失败。需要二选一：
   - 路由器自身支持 K8s/端点服务发现并持续 watch；
   - 或启动时解析 headless Service（过滤 leader）的 A 记录，展开多个 `--prefill <url> <bootstrap>` / `--decode <url>`；扩容后是否自动生效取决于实现（可能需要重启 router）。
4. 多副本的 GPU 容量、放置（anti-affinity / nodeSelector）与 PD 比例由 overrides 控制，调度器负责放置。

结论：**改数量在 API 层已经好改；能否真正跑 2P3D 取决于 router 的多端点能力**，应作为独立验收场景，不要默认今天就能扩。

### 6.2 sgl-router 能力与 CR 的对应关系（后续）

sgl-router（`sgl-project/sglang` 的 `sgl-router`）的部署模型与我们的 role 结构对得上：router 是一个 Deployment role，prefill/decode 的角色 Service 就是它的 worker 池。逐项对照：

| sgl-router 能力 | CR 现状 | 结论 |
| --- | --- | --- |
| 静态 worker（`--worker-urls`，或旧的 `--prefill/--decode`） | command/args/env + 角色 Service | 今天可用；现有 bundle 的 1P1D router 已验证 |
| K8s EndpointSlice 发现（`--service-discovery` + `--prefill-selector` / `--decode-selector`） | 角色 Service 带 `ai.cubestack.io/inference-service` / `ai.cubestack.io/role` 标签，EndpointSlice 继承 Service 标签 | **缺 ServiceAccount**：需给 PodTemplate 增加 `serviceAccountName`，并由平台预置 SA + Role（`get/list/watch endpointslices`） |
| 长度分桶（`--bucket-config`，组内 `worker_services: namespace/name`） | bucket JSON 作为 asset CM 挂载；`worker_services` 可用 `{{ service.namespace }}/{{ service.name }}-<role>` 渲染 | **不需要 CRD 改动**；profile 加一个 `router-buckets` 槽位即可 |
| Peer bootstrap（`--kv-peer-selector`，需要 `POD_NAME/POD_NAMESPACE/POD_IP`） | Env 支持 `fieldRef`；router Service 的 EndpointSlice 存在；Deployment 滚动固定 `maxUnavailable: 1` | env/Service 够用；`maxUnavailable: 0`（先起新副本预热）需要 per-role 滚动策略 |
| 健康 / 指标 | httpGet probe、ServiceMonitor、命名端口 | 支持 |
| 多端口 / gRPC | 多容器端口 + 多 Service 端口 | 支持 |
| 路由策略、admission、affinity、KV signals | 全部是 flag / env / 文件 | 支持（由 profile env 与 asset 提供） |

需要补的两处（与 §6.1 的 PD 多副本一起做，不在本次范围）：

1. `PodTemplate.serviceAccountName`（可选）。SA + Role/RoleBinding 可以沿用 DevEnvironment activity-agent 的模式由 operator 按 ISVC 创建，或由 installer 在目标 namespace 预置；两种都需要单独设计 RBAC 归属。
2. per-role Deployment 滚动策略（至少 `maxSurge` / `maxUnavailable`），peer bootstrap 要求 `maxUnavailable: 0`。

注意 CLI 版本差异：当前 bundle 的 router 是镜像里内置的旧 `sglang_router`（`--pd-disaggregation --prefill <url> <bootstrap> --decode <url>`）；上游 `sgl-router` main 已改为 `--service-discovery` + selector（不再接受 `--pd-disaggregation`）。CR 只传命令与参数，不关心具体 flag；但目录的"构建"必须绑定镜像与 entrypoint，两者版本要对上。

结论：**bucket 的表达不需要动 API，真正的前置是多端点发现（§6.1）与 SA/RBAC（本节）**。

## 7. 方案取舍记录（备选方案）

已定：profile 定位为模型族（D8），族内参数放 profile env，族内可变项用 `{{ model.* }}`；不新增 ModelVersion 字段，也不使用命名推导。跨族共享的是 entrypoint launcher。

| 方案 | 结论 | 原因 |
| --- | --- | --- |
| S. 族级 profile env + 目录索引共享 launcher（采用） | profile 按模型族划分；launcher 按构建共享 | 无新 API；模型事实归模型仓库；operator 仍不懂引擎 |
| C. ModelVersion engineHints | 不采用 | 模型对象保持纯产物；hints 是额外 API 与校验面 |
| P. 每模型 CM + 名字推导 | 不需要 | entrypoint 已按构建共享并由目录索引，无需跨仓库命名契约 |

issue #53 的"一份 profile 服务多个模型"按族达成：同族所有 checkpoint 共用一份 profile；per-checkpoint 例外单独出 profile。带 patch 的模型继续走 `custom` 引擎（显式 `configMapRef` + 显式 `image`），保留逃生口。

## 8. 改动清单

### 8.1 operator / API

| 文件 | 改动 |
| --- | --- |
| `api/v1alpha1/inferenceservice_types.go` | 新增 `Spec.GpuTypes`；`Status.Runtime`、`RoleStatus.GPUType/Image` |
| `api/v1alpha1/inferenceruntimeprofile_types.go` | 删除 `Spec.Accelerator`、`Role.Accelerator`、`EffectiveAccelerator`（D11）；`PodTemplate.Image` 可选；`Asset.ConfigMapRef` 可选；`Engine.Version` 可选，语义为构建线（D10）；`ModelRequirements` 保留；printcolumn 调整 |
| `api/v1alpha1/zz_generated.deepcopy.go` | 重新生成 |
| `config/crd/bases/`、`helm/cubestack-controller-manager-chart/` | `make manifests` 重新生成 |

### 8.2 operator / 控制器

| 文件 | 改动 |
| --- | --- |
| 新增 `internal/controller/gpucatalog.go` | 目录 ConfigMap 读取、YAML 解析、glob 匹配与优先级、构建/entrypoint 解析、错误类型 |
| `internal/controller/resolve.go` | gpuTypes 覆盖校验；逐 role 目录解析；entrypoint 槽位解析；新增 reason |
| `internal/renderer/render.go` | 去掉 `profile.Spec.Accelerator`；per-role accelerator 来自 resolve；删除多型号 `In` 分支 |
| `internal/controller/podspec.go` | vendor 来自 resolve；镜像注入（空 image 时） |
| `internal/controller/apply.go` | `desiredWorkload` 使用解析结果；hash 纳入镜像/entrypoint |
| `internal/controller/assets.go` | source 来自目录槽位（显式优先）；watch 目录 CM 与 entrypoint 源 CM |
| `internal/controller/inferenceservice_controller.go`、`indexes.go` | 目录 CM 变更 → 反查 profile → enqueue 相关 ISVC |
| `internal/controller/conditions.go` | 新增 reason 常量 |
| 测试 | 目录解析单测、resolve envtest（缺/多 role、未知卡型、缺引擎/槽位、异构、CPU role 镜像歧义）、renderer 单测、VAP 测试 |

### 8.3 web

| 文件 | 改动 |
| --- | --- |
| `web/app/api/inferenceservices/options/route.ts` | 返回**集群节点上的具体 GPU 型号**（按 vendor product label 去重，复用现有 `nodes[].gpuModels`）与 profile 的 GPU role；目录的 pattern 不作为候选值 |
| `web/app/api/inferenceservices/route.ts` | `roleGpuModel/roleVendor` 改为读 ISVC `gpuTypes` + status；不再依赖 profile.accelerator |
| `web/app/inference-services/page.tsx` | `GpuTypeSelect` 按 GPU role 启用，候选值来自节点上的具体型号；创建/更新时发送 `gpuTypes` |

### 8.4 medicine-bundles

| 改动 | 说明 |
| --- | --- |
| 目录重组 | `engines/<engine>/<mode>/<family>/profile.yaml`（族级 profile）、`engines/<engine>/<mode>/entrypoint-cm.yaml`（构建级 launcher）、`models/<model>/modelversion.yaml`（按 issue #53，增加族维度） |
| profile | 按模型族组织：删除 `accelerator`、`podTemplate.image`、GPU 型号 nodeSelector 与 `*_metax_model` overrides；`engine.version` 可选（D10）；asset 只留槽位；族常量写 `podTemplate.env`，族内可变项用 `{{ model.* }}`；per-checkpoint 例外单独出 profile |
| entrypoint | 每构建一份 common launcher，由目录索引；模型差异由 profile env 提供 |
| 示例 | `isvc.example.yaml` 增加 `gpuTypes` |
| 校验 | `kubectl kustomize` 通过；profile 内 grep 不到 `accelerator`/`image`；模型/运行时目录 grep 不到厂商字眼 |

### 8.5 installer / VAP / 文档

| 位置 | 改动 |
| --- | --- |
| `cubestack-installer`（或 operator chart） | 下发 `cubestack-gpu-catalog` ConfigMap；升级流程同步镜像/entrypoint |
| `operator/config/vap/inferenceruntimeprofile_policy.yaml` | 放宽命名规则；删除 accelerator/image 必填规则；`engine.version` 改为可选并校验构建线格式（禁止 MACA/厂商词）；asset source 可选规则；删除 role accelerator 规则（D11） |
| `operator/config/vap/inferenceservice_policy.yaml` | `gpuTypes` key/value 格式 |
| `docs/design/isvc/api.md` | 同步 profile/ISVC 语义、reason 列表、status 字段 |

## 9. 验收标准

1. `make manifests generate` 无 diff；`make test` 通过；envtest 覆盖 §8.2 列出的 resolve 场景。
2. 集群 e2e：dsv4 + `sglang-pd` + `gpuTypes: {prefill: MXC550, decode: MXC550}` 服务 Ready，流量正常。
3. 异构 e2e：`decode` 换卡型后，两 role 分别落在对应型号节点。
4. 目录变更（换镜像或 entrypoint CM）→ 存量服务按模板哈希滚动。
5. 错误路径：缺 role、多 role、未知卡型、缺引擎、缺槽位均得到对应 reason 与可读 message。
6. 存量迁移：旧 profile（含 accelerator/image）在新 CRD 下的行为符合迁移说明（§10）。

## 10. 迁移与非目标

迁移分三步发布：

1. **兼容发布**（新字段先上，旧字段仍可读）：CRD 增加 `gpuTypes`；controller 在 `gpuTypes` 缺失时按旧 profile 的 `EffectiveAccelerator(role)` 推导 per-role 型号——单值直接使用；多值时优先取该 role `nodeSelector` 中 product label 的 override 值（现有 bundle 都用 `{{ overrides.*_metax_model }}` 表达实际选择），仍无法确定则 `Resolved=False, reason=GPUTypeRequired`，要求人工指定。
2. **迁移窗口**：为每个 ISVC 写入推导出的 `gpuTypes`，并切到新格式 profile；`status.runtime` 回显解析结果供核对。
3. **清理发布**：全部服务迁移完成后，删除 `accelerator` / `roles[].accelerator` 字段、VAP 规则与推导逻辑。

注意：

- 存量 profile 的 `podTemplate.image` 显式值继续可用；CRD 删除字段后旧 spec 的 accelerator 会被裁剪，因此第 1 步必须先于清理发布。
- 全 CPU 或使用自定义镜像的服务，在第 1 步就要补显式 image / source，否则会命中新规则。

非目标：

- 不改 DevEnvironment 的 GPU 选择（`GPUSpec` 独立演进）。
- 不引入 GPU 目录 CRD（先用 ConfigMap；需要 schema 校验时再升级）。
- 不改变模型存储（PVC/S3/Static）与渲染管线结构。
- 不解决跨厂商 PD 的 KV 互通实现，只做目录声明与解析期校验。
- PD 多副本（1P1D → 2P3D、router 多端点发现）不在本次范围，见 §6.1。
