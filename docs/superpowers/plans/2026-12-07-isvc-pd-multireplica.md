# ISVC PD 多副本与版本线编排实现计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 实现 `docs/design/isvc/pd-multireplica.md`：给 InferenceRuntimeProfile 增加 `PodTemplate.serviceAccountName` / `PodTemplate.kubernetesAPI` / `Workload.rollout` / `RoleService.labels`，由 operator 代管发现用 SA/RBAC，并按 stage 标签识别 PD 阶段；随后实现 P9 版本线变更的 drain → upgrade → restore 编排。

**Architecture:** PR1（Task 1–6）只加引擎中立的 CRD 原语与 SA/RBAC 代管，不改变任何已有默认行为；PR2（Task 7–12）加 ISVC status 字段（顶层 `appliedEngineVersion`、`rollout`）、Service 的 `engine-version` 标签与编排状态机。编排是 `Reconcile` 里的一个门（apply gate）：Draining 只把 endpoint role 缩到 0，Upgrading 只回填 prefill/decode、router 保持 0，Restoring 才恢复 router；状态机只依据 workload 的已采纳模板 hash 与就绪数推进，没有超时。

**Tech Stack:** Go 1.27 / kubebuilder / controller-runtime / Ginkgo+Gomega / envtest / kustomize + helm chart（由 `config/` 生成）。

**Spec:** `docs/design/isvc/pd-multireplica.md`（§4 P1–P9、§5 CRD 变更、§5.6 status、§5.7 PD 阶段识别、§7.1 编排）；主设计 `docs/design/isvc/gpu-decoupling.md`（D1–D12）。

## Global Constraints

- **范围只限 `operator/`** 与文档 `docs/design/isvc/api.md`、`docs/design/isvc/pd-multireplica.md`。不改 `web/`、`cubestack-installer`、llm-bundles。
- **bundle 侧不在本计划**：P1 副本模板、stage 标签实体、bucket 文件、router flags 都在 llm-bundles 仓库；验收 §9 的集群 e2e（2P3D、bucket、vLLM 2P3D）不在本计划，PR 描述中注明外部依赖。
- **两个 PR，分开 review 与回滚**：
  - PR1：分支 `feat/isvc-pd-primitives`，从 `main` 起。Task 1–6。
  - PR2：分支 `feat/isvc-pd-linechange`，从 PR1 分支起（PR1 合入后 rebase 到 `main` 再改 PR base）。Task 7–12。
  - 不要直接提交到 `main`。
- 代码注释、条件 reason、错误 message 全部英文（AGENTS.md）。
- 改 `*_types.go` 或 markers 后必须运行 `cd operator && make manifests generate`；改 `config/` 后必须运行 `make -C operator helm-resources-update` 并提交生成物。
- 测试：`cd operator && make test`（含 envtest）。lint：`make lint`。生成物检查：`make generate-check`、`make helm-resources-check`。
- 设计文档是 WHAT 的依据，当前代码是 HOW 的依据；实现中发现文档与代码冲突时，以代码为准并同步更新文档（项目已定）。
- profile `spec` 不可变：测试里切换行为一律新建 profile/ISVC，不原地改 profile spec。
- 本计划文件在 `docs/superpowers/` 下（被 `.gitignore` 忽略），随 PR1 首个提交用 `git add -f docs/superpowers/plans/2026-12-07-isvc-pd-multireplica.md` 入库。

## Review Focus

- **rollout 未声明时行为不变**：Deployment/LWS 仍是 `maxSurge: 0 / maxUnavailable: 1`；模板解析后两者同时为 0 必须 `Rendered=False, reason=InvalidRollout`，不能把非法值写进 workload。
- **managed RBAC 不碰外来对象**：同名 SA/Role/RoleBinding 已存在但不归本 ISVC 时，必须 `Provisioned=False, reason=ManagedRBACConflict`；role 移除或开关关闭时只删 operator 自己创建的三个对象。
- **stage 标签只进 ClusterIP Service**：headless 兄弟 Service 的 EndpointSlice 含全部 worker，绝不能带 stage/engine-version 标签；保留键（含 `ai.cubestack.io/headless`）在 VAP 拒绝，controller 合并时平台标签永远优先。
- **appliedEngineVersion 的基线安全**：它在顶层 status，profile 短暂解析失败不得清空；编排进行中不得推进；为空时不得直接当作首次——先检查 live GPU workloads 确定当前运行线，只有不存在 GPU workload 才算首次（不触发编排，apply 成功后播种）。
- **编排期间不串线**：Draining 阶段不得应用 prefill/decode 的模板变更；router 在 prefill/decode 全部采纳新模板并 Ready 之前不得恢复。

---

## PR1：CRD 原语 + SA/RBAC 代管

### Task 1: `PodTemplate.serviceAccountName`

**Files:**
- Modify: `operator/api/v1alpha1/inferenceruntimeprofile_types.go`（`PodTemplate`，约 :219–322）
- Modify: `operator/internal/controller/podspec.go`（`buildPodSpec`，:78）
- Modify: `operator/internal/controller/resolve.go`（`resolve`，在 `resolveRuntime` 之后）
- Test: `operator/internal/controller/podspec_test.go`、`operator/internal/controller/resolve_gpu_test.go`

**Interfaces:**
- Produces: `PodTemplate.ServiceAccountName string`；resolve 失败 reason `ServiceAccountNotFound`；`resolve` 在 runtime 解析之后、asset 读取之前校验每个 `serviceAccountName` 非空的 role（`kubernetesAPI` 的发现 role 例外由 Task 2 在字段存在后加入）。

- [ ] **Step 1: 加 API 字段**

在 `PodTemplate` 里加（放在 `ImagePullSecrets` 之后）：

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

- [ ] **Step 2: 写失败测试**

`podspec_test.go`：`buildPodSpec` 返回的 `PodSpec.ServiceAccountName` 等于 `pt.ServiceAccountName`（空时为空）。

`resolve_gpu_test.go`（沿用现有 catalog fixture）：profile 的 router role 声明 `podTemplate.serviceAccountName = "missing-sa"`，ISVC resolve 后 `Resolved=False`、reason `ServiceAccountNotFound`、message 含 SA 名与 namespace；在 `testNamespace` 创建该 SA 后 reason 消失。

- [ ] **Step 3: 跑测试确认失败**

Run: `cd operator && make test`（或聚焦 `go test ./internal/controller -run TestControllers -ginkgo.focus="ServiceAccountName"`，需先 `make setup-envtest` 并带 `KUBEBUILDER_ASSETS`）
Expected: FAIL（字段不存在）。

- [ ] **Step 4: 实现**

`podspec.go` 的 `corev1.PodSpec{...}` 增加 `ServiceAccountName: pt.ServiceAccountName`。

`resolve.go` 在 `r.resolveRuntime(...)` 之后加：

```go
	if rr.profile != nil {
		for _, role := range rr.profile.Spec.Roles {
			sa := role.PodTemplate.ServiceAccountName
			if sa == "" {
				continue
			}
			account := &corev1.ServiceAccount{}
			err := r.Get(ctx, types.NamespacedName{Namespace: isvc.Namespace, Name: sa}, account)
			if apierrors.IsNotFound(err) {
				rr.failures = append(rr.failures, fmt.Sprintf(
					"ServiceAccount %q of role %q not found in namespace %q", sa, role.Name, isvc.Namespace))
				if rr.reason == "" {
					rr.reason = "ServiceAccountNotFound"
				}
			} else if err != nil {
				return nil, err
			}
		}
	}
```

（Task 2 加上 `KubernetesAPI` 字段后，把跳过条件扩为 `sa == "" || serviceDiscoveryEnabled(role)`：operator 代管 SA 的 role 不要求用户预先声明同名账号。）

（`resolve` 的 reason 优先级注释同步加 `ServiceAccountNotFound`，位置在 runtime reasons 与 AssetNotFound 之间。）

- [ ] **Step 5: 跑测试确认通过**

Run: `cd operator && make test`
Expected: PASS。

- [ ] **Step 6: 生成并提交**

```bash
(cd operator && make manifests generate && make helm-resources-update)
git add operator && git commit -m "feat(isvc): add PodTemplate.serviceAccountName"
```

### Task 2: `PodTemplate.kubernetesAPI` + operator 代管 SA/Role/RoleBinding

**Files:**
- Modify: `operator/api/v1alpha1/inferenceruntimeprofile_types.go`（`PodTemplate` 同 Task 1 位置）
- Modify: `operator/internal/controller/resolve.go`（`validateRoleServiceAccounts` 跳过 `serviceDiscoveryEnabled` 的 role）
- Create: `operator/internal/controller/managed_rbac.go`
- Modify: `operator/internal/controller/inferenceservice_controller.go`（Reconcile 的 provision 段，约 :270–290）
- Modify: `operator/internal/controller/apply.go`（`desiredWorkload`，约 :395–420）
- Modify: `operator/config/vap/inferenceruntimeprofile_policy.yaml`
- Test: `operator/internal/controller/managed_rbac_test.go`（新建，envtest）、`operator/api/v1alpha1/inferenceruntimeprofile_vap_test.go`

**Interfaces:**
- Produces: `PodTemplate.KubernetesAPI *KubernetesAPIAccess`；`KubernetesAPIAccess{ServiceDiscovery bool}`；`managedRBACName(isvcName, roleName string) string`（=`<isvc>-<role>`）；`managedRoleName(isvcName, roleName string) string`（=`<isvc>-<role>-endpointslices`）；`reconcileManagedRBAC(ctx, isvc, profile) error`；reason `ManagedRBACConflict`。

- [ ] **Step 1: 加 API 字段与 VAP 互斥规则**

`PodTemplate` 里加：

```go
	// KubernetesAPI requests platform-managed RBAC for this role's Pods.
	// +optional
	KubernetesAPI *KubernetesAPIAccess `json:"kubernetesAPI,omitempty"`
```

```go
// KubernetesAPIAccess requests platform-managed RBAC for a role's Pods.
type KubernetesAPIAccess struct {
	// ServiceDiscovery grants get/list/watch on endpointslices in the
	// service namespace (worker discovery, e.g. sgl-router).
	// +optional
	ServiceDiscovery bool `json:"serviceDiscovery,omitempty"`
}
```

VAP 追加：

```yaml
  - expression: "object.spec.roles.all(r, !(has(r.podTemplate.serviceAccountName) && has(r.podTemplate.kubernetesAPI)))"
    message: "podTemplate.serviceAccountName and podTemplate.kubernetesAPI are mutually exclusive"
    reason: Invalid
```

- [ ] **Step 2: 写失败测试**

`managed_rbac_test.go`（envtest，参照 `activity_rbac_test.go` 的写法）：
1. 建 profile，router role 带 `kubernetesAPI: {serviceDiscovery: true}`；建 ISVC 并 reconcile。断言：SA `<isvc>-<role>`、Role `<isvc>-<role>-endpointslices`（rules 恰为 `discovery.k8s.io/endpointslices` get/list/watch）、RoleBinding 存在且 subject 指向该 SA，三者的 controller ownerRef 指向 ISVC，带 `managedByLabelKey` 与 `inferenceServiceLabelKey`。
2. 断言 router 的 Deployment/LWS pod spec `serviceAccountName == <isvc>-<role>`（profile 的 `serviceAccountName` 为空）。
3. 先手工创建同名 SA（无 ownerRef），再 reconcile：`Provisioned=False`、reason `ManagedRBACConflict`，且该 SA 未被改写（比对 UID / 内容）。
4. 切到不含 `kubernetesAPI` 的新 profile（ISVC 换 profileRef）：三个 managed 对象被删除，用户自建的同名 SA 不受影响。

VAP 测试：同一 role 同时声明 `serviceAccountName` 与 `kubernetesAPI` → Create 被拒，message 含 "mutually exclusive"。

- [ ] **Step 3: 运行确认失败**

Run: `cd operator && make test`
Expected: FAIL（类型与函数不存在）。

- [ ] **Step 4: 实现 `managed_rbac.go`**

```go
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch

const endpointslicesGroup = "discovery.k8s.io"

func managedRBACName(isvcName, roleName string) string { return isvcName + "-" + roleName }
func managedRoleName(isvcName, roleName string) string { return isvcName + "-" + roleName + "-endpointslices" }

func serviceDiscoveryEnabled(role *aiv1alpha1.Role) bool {
	return role.PodTemplate.KubernetesAPI != nil && role.PodTemplate.KubernetesAPI.ServiceDiscovery
}

func desiredManagedRBAC(isvc *aiv1alpha1.InferenceService, profile *aiv1alpha1.InferenceRuntimeProfile) []client.Object
```

- SA：`ObjectMeta{Name: managedRBACName, Namespace, Labels: managedLabels(...)}`。
- Role：名字 `managedRoleName`，rules `{APIGroups: [endpointslicesGroup], Resources: ["endpointslices"], Verbs: ["get","list","watch"]}`。
- RoleBinding：名字同 Role，`RoleRef` 指向该 Role，subject 为 SA。
- `reconcileManagedRBAC`：按 label（`managedByLabelKey: managedByValue`、`inferenceServiceLabelKey: isvc.Name`）List 三种对象，删除 ownerRef 指向本 ISVC 但不在 desired 集合里的；对 desired 的对象 Get→NotFound Create / `ensureOwned` 失败返回 `managedRBACConflictErr` / `managedRBACDrifted` 为真才 Update（Role 比 rules，RoleBinding 比 roleRef+subjects，SA 不比任何字段）。
- 新错误类型：

```go
type managedRBACConflictErr struct{ err error }
func (e managedRBACConflictErr) Error() string { return e.err.Error() }
func (e managedRBACConflictErr) Unwrap() error { return e.err }
```

`apply.go` 的 `desiredWorkload`：在 `buildPodSpec` 之后、hash 之前，若 `serviceDiscoveryEnabled(role)` 则 `podSpec.ServiceAccountName = managedRBACName(isvc.Name, role.Name)`。

`resolve.go` 的 `validateRoleServiceAccounts` 跳过 `serviceDiscoveryEnabled(role)` 的 role（operator 代管该账号，不要求用户预先创建）。

`inferenceservice_controller.go` 在 `provisionModelCredentials` 之后、`setProvisionedCondition(..., "", nil)` 之前调用 `reconcileManagedRBAC`；冲突时 `setProvisionedCondition(&desired.Status.Conditions, "ManagedRBACConflict", err)`、`writeStatus()`、`return ctrl.Result{}, err`。

- [ ] **Step 5: 跑测试确认通过**

Run: `cd operator && make test`
Expected: PASS。

- [ ] **Step 6: 生成并提交**

```bash
(cd operator && make manifests generate && make helm-resources-update)
git add operator && git commit -m "feat(isvc): manage router discovery RBAC per InferenceService"
```

### Task 3: `Workload.rollout`

**Files:**
- Modify: `operator/api/v1alpha1/inferenceruntimeprofile_types.go`（`Workload`，:183–195）
- Modify: `operator/internal/renderer/render.go`（`RenderedRole`、role 循环；新增 `resolveRollout`）
- Modify: `operator/internal/renderer/overrides.go`（新增 `ReasonInvalidRollout`）
- Modify: `operator/internal/controller/resources.go`（`desiredLWS` :244–271、`desiredDeployment` :276–298）
- Modify: `operator/config/vap/inferenceruntimeprofile_policy.yaml`
- Test: `operator/internal/renderer/render_test.go`、`operator/internal/controller/resources_test.go`、`operator/api/v1alpha1/inferenceruntimeprofile_vap_test.go`

**Interfaces:**
- Produces: `Workload.Rollout *Rollout`，`Rollout{MaxSurge, MaxUnavailable *intstr.IntOrString}`；`renderer.RenderedRole.Rollout *aiv1alpha1.Rollout`（值已解析）；渲染错误 reason `InvalidRollout`。

- [ ] **Step 1: 加 API 类型**

```go
type Workload struct {
	// ... Kind, Replicas, Group 不变

	// Rollout configures the update strategy of this role's workload.
	// Defaults keep today's maxSurge=0 / maxUnavailable=1 for both kinds.
	// +optional
	Rollout *Rollout `json:"rollout,omitempty"`
}

type Rollout struct {
	// MaxSurge is the maximum number of extra Pods (Deployment) or instance
	// groups (LeaderWorkerSet) scheduled above the desired count during an
	// update. Defaults to 0. May reference overrides.
	// +optional
	MaxSurge *intstr.IntOrString `json:"maxSurge,omitempty"`

	// MaxUnavailable is the maximum number that can be unavailable during an
	// update. Defaults to 1. May reference overrides.
	// +optional
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`
}
```

VAP 追加（静态部分；模板串放行）：

```yaml
  - expression: "object.spec.roles.all(r, !has(r.workload.rollout) || ((!has(r.workload.rollout.maxSurge) || (type(r.workload.rollout.maxSurge) == int ? r.workload.rollout.maxSurge >= 0 : r.workload.rollout.maxSurge.matches('^([0-9]+%|[{]{2}[^{}]*[}]{2})$'))) && (!has(r.workload.rollout.maxUnavailable) || (type(r.workload.rollout.maxUnavailable) == int ? r.workload.rollout.maxUnavailable >= 0 : r.workload.rollout.maxUnavailable.matches('^([0-9]+%|[{]{2}[^{}]*[}]{2})$'))) && !(has(r.workload.rollout.maxSurge) && has(r.workload.rollout.maxUnavailable) && type(r.workload.rollout.maxSurge) == int && type(r.workload.rollout.maxUnavailable) == int && r.workload.rollout.maxSurge == 0 && r.workload.rollout.maxUnavailable == 0)))"
    message: "workload.rollout values must be non-negative integers or percentages, and not both zero"
    reason: Invalid
```

- [ ] **Step 2: 写失败测试**

renderer（`render_test.go`）：给 role 设 `Workload.Rollout`，表驱动：
1. 无 rollout → `RenderedRole.Rollout == nil`；
2. 字面量 `{0, 1}` → 原样保留；
3. `maxSurge: "25%"` → 保留百分比；
4. `maxSurge: "{{ overrides.rolloutSurge }}"`（override integer `2`）→ 解析为 `intstr.FromInt32(2)`；
5. 模板解析为 `"abc"` → error `InvalidRollout`；
6. `{-1, 1}` → `InvalidRollout`；
7. `{0, 0}` → `InvalidRollout`；
8. 模板解析为 `"0%"` 且另一字段 0 → `InvalidRollout`。

resources（`resources_test.go`）：`desiredDeployment` 带 `rr.Rollout{maxSurge: "25%", maxUnavailable: 0}` → `spec.strategy.rollingUpdate` 对应；`rr.Rollout == nil` → 仍为 `0/1`。`desiredLWS` 同理写 `RolloutStrategy.RollingUpdateConfiguration`（注意 LWS v0.10 字段是值类型 `intstr.IntOrString`，不是指针）。

VAP：负数、`"abc"`、两者皆 0 的字面量被拒；`"{{ overrides.x }}"` 放行。

- [ ] **Step 3: 运行确认失败**

Run: `cd operator && make test`
Expected: FAIL。

- [ ] **Step 4: 实现渲染与写入**

`overrides.go` 加：

```go
	// ReasonInvalidRollout marks a workload.rollout value that does not resolve
	// to a non-negative integer/percentage or resolves to both zero.
	ReasonInvalidRollout ErrorReason = "InvalidRollout"
```

`RenderedRole` 加 `Rollout *aiv1alpha1.Rollout`。

`render.go` 新增：

```go
// resolveRollout renders the role's rollout strategy and validates the
// resolved values: non-negative integers or percentages, and not both zero.
func resolveRollout(ctx *renderContext, roleName string, in *aiv1alpha1.Rollout, errs []Error) (*aiv1alpha1.Rollout, []Error)
```

role 循环里在 `resolveReplicas` 之后调用：`rr.Rollout, res.Errors = resolveRollout(ctx, role.Name, role.Workload.Rollout, res.Errors)`。

解析规则：`Type == Int` 直接用；字符串先 `renderString(..., workloadAllowed)`，再接受 `^\d+$`（转 `intstr.FromInt32`）或 `^\d+%$`（保留字符串），其余 `InvalidRollout`；负数拒绝；两字段都解析为 0（含 `"0%"`）→ `InvalidRollout`。

`resources.go`：`desiredDeployment` 用 `rr.Rollout` 覆盖 `MaxSurge`/`MaxUnavailable`（nil 保持原默认）；`desiredLWS` 用 `rer.Rollout` 写 `RollingUpdateConfiguration`，缺省仍 `0/1`。

- [ ] **Step 5: 跑测试确认通过**

Run: `cd operator && make test`
Expected: PASS。

- [ ] **Step 6: 生成并提交**

```bash
(cd operator && make manifests generate && make helm-resources-update)
git add operator && git commit -m "feat(isvc): make workload rollout strategy configurable"
```

### Task 4: `RoleService.labels`

**Files:**
- Modify: `operator/api/v1alpha1/inferenceruntimeprofile_types.go`（`RoleService`，:627）
- Modify: `operator/internal/controller/resources.go`（`desiredService` :104–107）
- Modify: `operator/config/vap/inferenceruntimeprofile_policy.yaml`
- Test: `operator/internal/controller/resources_test.go`、`operator/api/v1alpha1/inferenceruntimeprofile_vap_test.go`

**Interfaces:**
- Produces: `RoleService.Labels map[string]string`，只合并进 ClusterIP Service（`desiredService`），不合并 headless；平台 managed labels 在冲突时覆盖用户值。

- [ ] **Step 1: 加 API 字段与 VAP 规则**

```go
type RoleService struct {
	// ... Ports, Headless 不变

	// Labels are added to the role's ClusterIP Service, and therefore to its
	// EndpointSlices, so a router's discovery selector can include every pool
	// of one stage (e.g. ai.cubestack.io/stage=prefill). The headless sibling
	// does not carry them: its EndpointSlice includes every worker.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
}
```

VAP 两条：

```yaml
  - expression: "object.spec.roles.all(r, !has(r.service) || !has(r.service.labels) || r.service.labels.all(k, !(k in ['ai.cubestack.io/inference-service','ai.cubestack.io/role','ai.cubestack.io/profile','ai.cubestack.io/managed-by','ai.cubestack.io/engine-version','ai.cubestack.io/headless'])))"
    message: "service.labels must not set platform-reserved keys"
    reason: Invalid
  - expression: "object.spec.roles.all(r, !has(r.service) || !has(r.service.labels) || !('ai.cubestack.io/stage' in r.service.labels) || r.service.labels['ai.cubestack.io/stage'] in ['prefill','decode'])"
    message: "service.labels[ai.cubestack.io/stage] must be prefill or decode"
    reason: Invalid
```

- [ ] **Step 2: 写失败测试**

`resources_test.go`：role 带 `Service.Labels{"ai.cubestack.io/stage": "prefill"}` → `desiredService` 的 labels 含该键；`desiredHeadlessService` 不含；用户给保留键时（直接构造 profile 绕过 VAP）managed 值获胜。

VAP 测试：保留键被拒；`stage: other` 被拒；`stage: prefill` 放行。

- [ ] **Step 3: 运行确认失败**

Run: `cd operator && make test`
Expected: FAIL。

- [ ] **Step 4: 实现合并**

`desiredService` 在 `desiredServiceWithSelector` 之后合并：对 `role.Service.Labels` 逐键写入，跳过已存在的键（managed labels 已占位），即：

```go
svc := desiredServiceWithSelector(isvc, role, roleSelectorLabels(isvc.Name, role), scheme)
if role.Service != nil {
	for k, v := range role.Service.Labels {
		if _, reserved := svc.Labels[k]; !reserved {
			svc.Labels[k] = v
		}
	}
}
return svc
```

- [ ] **Step 5: 跑测试确认通过**

Run: `cd operator && make test`
Expected: PASS。

- [ ] **Step 6: 生成并提交**

```bash
(cd operator && make manifests generate && make helm-resources-update)
git add operator && git commit -m "feat(isvc): allow labels on a role's ClusterIP Service"
```

### Task 5: PD 阶段识别（§5.7）

**Files:**
- Modify: `operator/internal/controller/runtime_resolve.go`（`profileHasPDRoles` :486–499）
- Test: `operator/internal/controller/runtime_resolve_test.go`、`operator/internal/controller/resolve_gpu_test.go`

**Interfaces:**
- Produces: `roleStage(role *aiv1alpha1.Role) string`（stage 标签优先，回退到名字 `prefill`/`decode`）；`profileHasPDRoles` 改用它，`PDVersionMismatch` / `PDVersionUnverified` / `GPUInteropUnsupported` 与 P9 的 PD 判定自动覆盖多池。

- [ ] **Step 1: 写失败测试**

`resolve_gpu_test.go`：多池 profile（`prefill-short`、`prefill-long`、`decode`）中 `prefill-*` 的 Service 带 `ai.cubestack.io/stage: prefill`、`decode` 带 `stage: decode`，两个 prefill 池 `engine.version` 解析出不同构建线 → `PDVersionMismatch`；把 `decode` 的 stage 标签去掉且名字不是 `decode`/`prefill` → 不再判为 PD（无 PD 版本校验）。

单元测试：同名 role `prefill` 带 `stage: decode` → 以标签为准（算 decode）；无标签的 `prefill`/`decode` 名字回退。

- [ ] **Step 2: 运行确认失败**

Run: `cd operator && make test`
Expected: FAIL。

- [ ] **Step 3: 实现**

```go
const stageLabelKey = "ai.cubestack.io/stage"

// roleStage reports the PD stage of a role: the service.labels stage value
// when present, else the role name when it is literally prefill or decode
// (profiles written before the stage label existed).
func roleStage(role *aiv1alpha1.Role) string {
	if role.Service != nil {
		if stage := role.Service.Labels[stageLabelKey]; stage != "" {
			return stage
		}
	}
	switch role.Name {
	case "prefill", "decode":
		return role.Name
	}
	return ""
}
```

`profileHasPDRoles` 改为检查两个 stage 是否都出现。

- [ ] **Step 4: 跑测试确认通过**

Run: `cd operator && make test`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add operator && git commit -m "feat(isvc): identify PD stages by the service stage label"
```

### Task 6: PR1 收尾

- [ ] **Step 1: 全量检查**

```bash
cd operator && make generate-check && make helm-resources-check && make test && make lint
```

- [ ] **Step 2: 提交并开 PR**

```bash
git push -u origin feat/isvc-pd-primitives
gh pr create --base main --head feat/isvc-pd-primitives \
  --title "feat(isvc): PD multi-replica CRD primitives and managed discovery RBAC" \
  --body "实现 docs/design/isvc/pd-multireplica.md 的 P5/P6/P7 与 §5.4/§5.7。primitives-only：不改变现有默认行为。bundle 侧与集群 e2e 依赖 llm-bundles，另行交付。"
```

PR 描述末尾加 `🤖 Generated with [Claude Code](https://claude.com/claude-code)`。

---

## PR2：P9 版本线变更编排

### Task 7: ISVC status 字段

**Files:**
- Modify: `operator/api/v1alpha1/inferenceservice_types.go`（`InferenceServiceStatus` :360；新增类型）
- Test: `operator/internal/controller/inferenceservice_controller_test.go`

**Interfaces:**
- Produces: `InferenceServiceStatus.AppliedEngineVersion string`、`InferenceServiceStatus.Rollout *RolloutStatus`；`RolloutPhase`（`Draining`/`Upgrading`/`Restoring`）；`RolloutStatus{Phase RolloutPhase; TargetLine string; StartedAt metav1.Time}`。

- [ ] **Step 1: 加类型**

```go
// RolloutPhase is one step of a PD line-change sequence.
type RolloutPhase string

const (
	RolloutPhaseDraining  RolloutPhase = "Draining"
	RolloutPhaseUpgrading RolloutPhase = "Upgrading"
	RolloutPhaseRestoring RolloutPhase = "Restoring"
)

// RolloutStatus tracks an in-flight line-change sequence of a PD service.
type RolloutStatus struct {
	// Phase is the current step.
	Phase RolloutPhase `json:"phase"`

	// TargetLine is the build line the sequence is converging to; it follows
	// the current resolution when the user switches profileRef mid-sequence.
	TargetLine string `json:"targetLine"`

	// StartedAt is when the sequence entered Draining.
	StartedAt metav1.Time `json:"startedAt"`
}
```

`InferenceServiceStatus` 增加：

```go
	// AppliedEngineVersion is the engine build line the service's workloads
	// were last applied with. Top-level on purpose: the runtime echo is
	// rebuilt from the current resolution each reconcile and cleared when the
	// profile temporarily fails to resolve, and a transient outage must not
	// erase this baseline. Empty for non-PD services.
	// +optional
	AppliedEngineVersion string `json:"appliedEngineVersion,omitempty"`

	// Rollout tracks an in-flight PD line-change sequence.
	// +optional
	Rollout *RolloutStatus `json:"rollout,omitempty"`
```

- [ ] **Step 2: 生成并提交**

```bash
(cd operator && make manifests generate && make helm-resources-update)
git add operator && git commit -m "feat(isvc): add appliedEngineVersion and rollout status fields"
```

（类型本身由 Task 9/10 的行为测试覆盖；此任务只验证 `make generate-check` 无 diff。）

### Task 8: 解析构建线 + Service `engine-version` 标签

**Files:**
- Modify: `operator/internal/controller/runtime_resolve.go`（`runtimeResolution` :53；`validatePDRuntimes` :406；`resolveRoleImages`）
- Modify: `operator/internal/controller/resolve.go`（`resolveResult` 与 `resolveRuntime`）
- Modify: `operator/internal/renderer/runtime.go`（`RoleRuntime` 加 `Line`）
- Modify: `operator/internal/controller/resources.go`（`desiredService` 注入 `ai.cubestack.io/engine-version`）
- Modify: `operator/internal/controller/apply.go`（`applyService`/`applyWorkloads` 传线）
- Modify: `operator/internal/controller/resources_test.go`（既有 `desiredService(isvc(), role(), scheme)` 三处调用改为带 line 的新签名）
- Test: `operator/internal/controller/resolve_gpu_test.go`、`operator/internal/controller/resources_test.go`

**Interfaces:**
- Produces: `runtimeResolution.line string`（PD 各 role 的共同构建线，恰有一条时设置）、`resolveResult.line string`、`renderer.RoleRuntime.Line string`（GPU role 解析出的构建线，CPU role 为空）；常量 `engineVersionLabelKey = "ai.cubestack.io/engine-version"`；`applyService(ctx, isvc, role, line string) error`、`desiredService(isvc, role, line string, scheme) *corev1.Service`。

- [ ] **Step 1: 写失败测试**

`resolve_gpu_test.go`：PD 服务 resolve 后 `resolved.line == "0.5.12"`（目录声明的线）；异构 vendor 但同线时同样有值；非 PD 为空。
`resources_test.go`：`desiredService(isvc, role, "0.5.12", scheme)` 的 labels 含 `ai.cubestack.io/engine-version: 0.5.12`；line 为空时不注入；headless 不注入。

- [ ] **Step 2: 运行确认失败**

Run: `cd operator && make test`
Expected: FAIL。

- [ ] **Step 3: 实现**

- `runtimeResolution` 加 `line string`；`validatePDRuntimes` 在 `len(versions) == 1` 时写 `rr.line`（取唯一的 key）。
- `resolveRoleImages`：GPU role 的 `renderer.RoleRuntime{..., Line: rb.build.Version}`（`hasBuild` 时）；CPU role 保持空。
- `resolveRuntime` 复制 `rr.line = resolved.line`；`resolveResult` 加字段。
- `resources.go` 加 `engineVersionLabelKey`，`desiredService` 在 line 非空时 `svc.Labels[engineVersionLabelKey] = line`。
- `applyWorkloads` 调用 `r.applyService(ctx, isvc, role, rt.Line)`；`applyService` 透传给 `desiredService`。

- [ ] **Step 4: 跑测试确认通过**

Run: `cd operator && make test`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
(cd operator && make manifests generate && make helm-resources-update)
git add operator && git commit -m "feat(isvc): label role Services with the resolved engine version line"
```

### Task 9: 状态机纯函数

**Files:**
- Create: `operator/internal/controller/linechange.go`
- Test: `operator/internal/controller/linechange_test.go`（新建）

**Interfaces:**
- Produces:
  - `nextLineChange(isvc *aiv1alpha1.InferenceService, pd bool, line string, live lineBaseline) *aiv1alpha1.RolloutStatus`，`lineBaseline{present bool; line string}`（`present` 表示已存在 GPU workload 或仍匹配本服务 GPU role Service 的 Pod，含 terminating；`line` 为空表示 serving Pod 跨线或无法解析）
  - `advanceLineChange(current *aiv1alpha1.RolloutStatus, roles []aiv1alpha1.RoleStatus, updated map[string]bool, targetReady map[string]bool, endpointPods int, endpointRole string) *aiv1alpha1.RolloutStatus`
  - `lineChangeGate(status *aiv1alpha1.RolloutStatus, endpointRole string) *applyGate`，`applyGate{onlyRole string; replicas map[string]int64}`。

- [ ] **Step 1: 写失败测试**

表驱动 `linechange_test.go`：
1. 无已有 `Rollout` 时 `pd=false` 或 `line=""` → `nextLineChange` 返回 nil；已有 `Rollout` 且 phase 为 Draining/Upgrading 时，`pd=false` 或 `line=""` 不清空它（保留序列，endpoint 继续由 gate 保持 0），直到非 endpoint `targetReady` 后正常进入 Restoring 并完成。
2. `appliedEngineVersion=""`：`live.present=false` → nil（首次不触发）；`live.present=true` 且 `live.line` 与目标线不同（含 `live.line==""` 的跨线/无法解析，以及 workload 已不存在但仍有旧 line 的 Pod）→ `{Draining, target}`；`live.line == line` → nil（普通 apply 后播种）。
3. `appliedEngineVersion="0.5.12"`、`line="0.5.13"` → `{Draining, 0.5.13}`（StartedAt 非零）。
4. 已有 `Rollout` → `TargetLine` 更新为当前 line（回滚时跟随）；原 phase 为 `Restoring` 时回到 `Draining`（router 重新缩 0 后才能更新 worker），其余 phase 保持。
5. `advanceLineChange`：Draining 且 endpoint `Replicas=0, ReadyReplicas=0` 且 `endpointPods=0`（没有剩余 router Pod，包括 terminating）→ Upgrading；否则保持 Draining。
6. Upgrading 且所有非 endpoint role 的 `targetReady=true`（目标模板的副本已就绪，而非旧模板副本的 `readyReplicas`）且 `updated` 不含任何非 endpoint role → Restoring；任一 role 本轮被更新过或目标模板副本未就绪 → 保持 Upgrading。
7. Restoring 且所有 role `Ready=true` 且 endpoint 本轮未被更新 → nil（序列完成）；否则保持。
8. `lineChangeGate`：Draining → `onlyRole=endpoint`、`replicas[endpoint]=0`；Upgrading → `onlyRole=""`、`replicas[endpoint]=0`；Restoring/nil → nil。

- [ ] **Step 2: 运行确认失败**

Run: `cd operator && make test`
Expected: FAIL。

- [ ] **Step 3: 实现**

按 Interfaces 定义；`nextLineChange` 在目标线变化且当前 phase 为 `Restoring` 时把 phase 重置为 `Draining`（避免 router 仍服务时更新 worker）；`appliedEngineVersion` 为空时只能用传入的 `lineBaseline` 决定基线：`present=false` 视为首次，`present=true` 时只有 `live.line == line` 才接受为匹配基线，否则进入 Draining。**已有 `status.Rollout` 时 `pd=false` 不得清空序列**：Draining/Upgrading 阶段保留原 `Rollout`（`line` 非空时更新 `TargetLine`，否则保持原值），gate 继续把 endpoint 保持 0，`advanceLineChange` 照常推进，直到非 endpoint `targetReady` 后进入 Restoring 并完成——即使 PD 判定在滚动中途消失，router 也不能在 prefill/decode 采纳新模板并就绪前恢复。`advanceLineChange` 的 `Restoring` 判定只认 `targetReady`——由 workload 状态计算：`observedGeneration == metadata.generation`、`updatedReplicas == 期望副本数`、`readyReplicas == 期望副本数`（PVC 门仍保留），不能只看 `readyReplicas`；Draining 判定还必须要求 `endpointPods==0`（包括 terminating Pod），副本数归零不足以推进。`roleReady` 保持不变供普通聚合使用。`applyGate` 类型放同文件：

```go
// applyGate constrains one apply pass during a line-change sequence.
type applyGate struct {
	// onlyRole, when set, restricts workload applies to that role.
	onlyRole string
	// replicas overrides a role's desired replicas (the endpoint during
	// Draining/Upgrading).
	replicas map[string]int64
}
```

- [ ] **Step 4: 跑测试确认通过**

Run: `cd operator && make test`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add operator && git commit -m "feat(isvc): add PD line-change state machine helpers"
```

### Task 10: apply gate 与 Reconcile 编排

**Files:**
- Modify: `operator/internal/controller/apply.go`（`applyWorkloads` :90；新增 `applyWorkloadsGated`；`applyResult` 加 `Updated map[string]bool`）
- Modify: `operator/internal/controller/inferenceservice_controller.go`（`Reconcile`，apply 段与条件聚合段）
- Modify: `operator/internal/controller/aggregate.go`（`setReadyCondition` 之后的可覆盖点，或新增 `setLineChangeReadyCondition`）
- Test: `operator/internal/controller/inferenceservice_controller_test.go`、`operator/internal/controller/apply_test.go`

**Interfaces:**
- Consumes: Task 8 的 `resolved.line`、Task 9 的 `nextLineChange`/`advanceLineChange`/`lineChangeGate`。
- Produces: `applyWorkloadsGated(ctx, isvc, profile, rendered, model, runtimes, gate *applyGate) ([]aiv1alpha1.RoleStatus, *applyResult, error)`；原 `applyWorkloads` 成为 `gate=nil` 的包装（现有测试不变）；`ProgressingLineChange ProgressingReason = "LineChange"`（`aggregate.go` 常量）。

- [ ] **Step 1: 写失败测试**

envtest（`inferenceservice_controller_test.go`，沿用 catalog fixture）：
1. 建 PD profile（`engine.version: 0.5.12`）+ ISVC，reconcile，把 router Deployment 与 prefill/decode LWS 的 status 置 ready（参照 `apply_test.go:262` 的写法）。断言 `status.appliedEngineVersion == "0.5.12"`，`status.rollout == nil`。
2. 新建 profile（`engine.version: 0.5.13`），ISVC 换 profileRef，reconcile。断言 `status.rollout.phase == Draining`、`targetLine == "0.5.13"`；router Deployment `spec.replicas == 0`；prefill/decode 的 pod template hash 未变（仍指旧 image）。
3. 把 router Deployment status `readyReplicas=1`（模拟尚未退出）→ 仍 Draining；置 `readyReplicas=0`、`replicas=0` → reconcile 后 `phase == Upgrading`，prefill/decode 模板更新为新 image，router 仍 0。
4. prefill 未 ready → 保持 Upgrading；全部置 ready（两种 role）→ reconcile 后 `phase == Restoring`，router `spec.replicas` 回到渲染值。
5. router 置 ready → reconcile 后 `status.rollout == nil`、`status.appliedEngineVersion == "0.5.13"`、Ready=True。
6. 失败可见性：Upgrading 阶段把 prefill 的 readyReplicas 置 0 并给其 Pod 制造问题（或在 apply 路径注入错误）→ `Ready=False, reason=PDLineChangeFailed`，`status.rollout` 保持，下一次 reconcile 在问题消失后自动推进。
7. 非 PD 服务不产生 `appliedEngineVersion`/`rollout`。
8. Draining 阶段 Ready 不得为 True（服务停流窗口），reason 为 `PDLineChange`。

`apply_test.go`：`applyWorkloadsGated` 在 `onlyRole=router` 时只更新 router；`replicas[router]=0` 使 desiredWorkload 的 replicas 为 0 且 status echo 一致；`Updated` 只在模板 hash 变化或 replicas 变化时包含该 role。

- [ ] **Step 2: 运行确认失败**

Run: `cd operator && make test`
Expected: FAIL。

- [ ] **Step 3: 实现 gate**

`applyWorkloads` 改为包装：

```go
func (r *InferenceServiceReconciler) applyWorkloads(...) ([]aiv1alpha1.RoleStatus, *applyResult, error) {
	return r.applyWorkloadsGated(ctx, isvc, profile, rendered, model, runtimes, nil)
}
```

`applyWorkloadsGated` 的 role 循环：
- `desiredPrefixes`/`desiredKinds` 照常对所有 role 登记；
- 若 `gate != nil && gate.onlyRole != "" && role.Name != gate.onlyRole` → 只计算 `roleStatus` 后 `continue`（跳过 applyService 与 workload 变更）；
- 复制 `rr` 到本地 `effective`，若 `gate.replicas[role.Name]` 存在则改 `effective.Replicas`；之后的 `desiredWorkload`、`roleReady`、`roleStatus` 全用 `effective`；
- `applyResult.Updated` 在 update/scale 分支置 `Updated[role.Name] = true`。

- [ ] **Step 4: 实现 Reconcile 编排**

在 `applyWorkloads` 之前：

```go
	pd := profileHasPDRoles(resolved.profile)
	line := resolved.line
	live := r.inspectLiveLine(ctx, &isvc, resolved.profile)
	desired.Status.Rollout = nextLineChange(&isvc, pd, line, live)
	gate := lineChangeGate(desired.Status.Rollout, resolved.profile.Spec.Endpoint.Role)
```

`live` 的获得方式：列出该 ISVC 的 GPU role workload，同时列出匹配本服务 GPU role Service 的 Pod（含 terminating）——GPU workload 对象可能先于其 Pod 被垃圾回收。两者都不存在 → `lineBaseline{present: false}`（首次）；只要 workload 或 Pod 存在，读取 serving Pod 镜像与（若仍存在的）workload 的 Pod 模板镜像（role Service 已有 `ai.cubestack.io/engine-version` 标签时优先取它），逐个通过目录解析构建线：所有镜像一致 → `{present: true, line: 该线}`，任一 serving Pod 与模板跨线、workload 已不存在但仍有其他线 Pod、或无法解析 → `{present: true, line: ""}`。这样 `appliedEngineVersion` 为空且 workload 已消失但旧 Pod 仍在服务时，也不会被误判为首次创建或匹配基线。`endpointPods` 统计 endpoint role 的 Pod（含 terminating），用于 Draining 判定。

调用 `r.applyWorkloadsGated(..., gate)`。apply 成功后：`targetReady` 从每个非 endpoint workload 的 status 计算——`observedGeneration == metadata.generation`、`updatedReplicas == 期望副本数`、`readyReplicas == 期望副本数`（PVC 门仍保留）；只有目标模板的副本全部就绪才为 true，旧模板副本的 `readyReplicas` 不能推进 `Restoring`。

```go
	if desired.Status.Rollout != nil {
		advanced := advanceLineChange(desired.Status.Rollout, rolesStatus, applyRes.Updated, targetReady, endpointPods, resolved.profile.Spec.Endpoint.Role)
		if advanced == nil {
			desired.Status.AppliedEngineVersion = desired.Status.Rollout.TargetLine
		}
		desired.Status.Rollout = advanced
	} else if pd && line != "" && len(applyRes.WaitingDependencies) == 0 {
		desired.Status.AppliedEngineVersion = line
	}
```

条件：
- 编排进行中（`desired.Status.Rollout != nil`）：`Progressing=True, reason=LineChange`；`Ready=False, reason=PDLineChange`；若 `problems` 非空 → reason `PDLineChangeFailed`；`res.RequeueAfter = workloadNotReadyRequeueInterval`（除非已有更短的）。
- apply 错误路径：若 `desired.Status.Rollout != nil`，先 `Ready=False, reason=PDLineChangeFailed` 再写 status、返回 err。
- `setReadyCondition` 之后再覆盖（新 helper `setLineChangeReadyCondition`），保证默认聚合不变时行为不变。

- [ ] **Step 5: 跑测试确认通过**

Run: `cd operator && make test`
Expected: PASS。

- [ ] **Step 6: 提交**

```bash
git add operator && git commit -m "feat(isvc): orchestrate PD engine line changes with drain/restore"
```

### Task 11: 文档同步

**Files:**
- Modify: `docs/design/isvc/pd-multireplica.md`（§5.5 加 `PDLineChange` 进度 reason 一行）
- Modify: `docs/design/isvc/api.md`（§3.2 profile 字段表：`serviceAccountName`、`kubernetesAPI`、`rollout`、`service.labels`；§3.3 ISVC status：`appliedEngineVersion`、`rollout`；reason 表补 `ServiceAccountNotFound`/`ManagedRBACConflict`/`InvalidRollout`/`PDLineChange`/`PDLineChangeFailed`）

**Interfaces:** 无代码接口。

- [ ] **Step 1: 改文档**

在 `pd-multireplica.md` §5.5 表格加：

```markdown
| `PDLineChange` | 版本线变更编排进行中（设计约定的停流窗口），router 已 drain、尚未 restore | `Ready=False` |
```

`api.md` 按上列字段与 reason 更新对应表格（只描述语义与归属，不写实现状态/日期）。

- [ ] **Step 2: 提交**

```bash
git add docs && git commit -m "docs(isvc): document PD rollout fields and line-change reasons"
```

### Task 12: PR2 收尾

- [ ] **Step 1: 全量检查**

```bash
cd operator && make generate-check && make helm-resources-check && make test && make lint
```

- [ ] **Step 2: 提交并开 PR**

```bash
git push -u origin feat/isvc-pd-linechange
gh pr create --base feat/isvc-pd-primitives --head feat/isvc-pd-linechange \
  --title "feat(isvc): PD engine line-change orchestration" \
  --body "实现 docs/design/isvc/pd-multireplica.md 的 P9：drain → upgrade → restore，appliedEngineVersion 基线与 engine-version Service 标签。基于 #<pr1>，先生成后重定向到 main。"
```

PR 描述末尾加 `🤖 Generated with [Claude Code](https://claude.com/claude-code)`。

---

## Self-Review

- **Spec coverage**：P5→Task 1，P7→Task 2，P6→Task 3，§5.4→Task 4，§5.7→Task 5，§5.6→Task 7/8/10，P9→Task 8/9/10，§5.5 reason→Task 10/11。P1/P2/P3/P4/P8 明确是 bundle 侧，不在本计划（Global Constraints）。
- **类型一致性**：`applyGate`、`managedRBACName`/`managedRoleName`、`engineVersionLabelKey`、`stageLabelKey`、`resolved.line`、`RoleRuntime.Line`、`applyResult.Updated` 在任务间名称一致。
- **Review Focus 均有测试**：rollout 默认值/非法值→Task 3；managed RBAC 冲突→Task 2；stage 标签只进 ClusterIP→Task 4；appliedEngineVersion 基线→Task 10 测试 1/5/7；编排不串线→Task 10 测试 2/3/4。
- **已知外部依赖**：llm-bundles 的 profile 改动与集群 e2e（§9 验收 1–4、7）不在计划内，PR 描述注明。
