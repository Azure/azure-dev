# BYO AKS Terraform 支持分阶段实现计划（Stage 1～Stage 4）

<!-- cspell:ignore BYOAKS kubelet kubeletidentity tfvars tfstate katagen azurerm azapi tftest envsubst TFE AMPLS OIDC Kusto Kata tonumber uuidv -->

## 1. 背景、目标与核心设计原则

### 1.1 目标与演进阶段定义

本文档面向 Foundry BYO AKS（挂载已有 AKS 集群运行 Hosted Agent）的 Terraform 支持，采用从底层基础向上层体验逐步扩展的四个工程演进阶段（`Stage 1 ～ Stage 4`，注：此处 Stage 指内部增量交付阶段，区别于 CLI 功能成熟度的 Alpha/Beta/Stable）。每个 Stage 均要求独立合入后系统行为 100% 自洽、不产生中间态报错，无需为中间阶段额外做对外宣告，待核心阶段合入后自然由生成的模板充当权威参考（对齐现有 Bicep 交付模式）：

- Stage 1（基础兼容底座）：打通命令层对已有/自备 Terraform 项目的底层兼容（固化 `.env` 最小部署输出契约、精准修复 `adopt` 分支误覆写 `infra.provider: terraform` 与常规 `init` 误导警告、让 `doctor` 与 `nextstep` 识别默认 `infra/` 根模块的 Terraform 输出，不扩大现有 Bicep 扫描范围）。此阶段 `--infra=terraform` 对 `agentHosting` 仍维持原有安全拒绝，零半成品暴露。
- Stage 2（核心模板与双层依赖导出闭环）：严格对齐普通 Hosted Agent（ADC）在公共网络下的新建项目及分层导出场景，放开 `azd ai agent init --infra=terraform` 的 BYO AKS 导出（全链路强制校验预览开关），生成纯原生、带 `azapi` `locks` 模型串行化、RBAC 传播重试、完整公共网络集群 `precondition` 校验（含 K8s 与 Kata 镜像版本号比对、CNI、网络策略等全部 10+2 项规则）的 `.tf` 模块，并在迁移双层 `infra.layers` 时同步自动补写静态 `dependsOn` 杜绝并发空变量故障。
- Stage 3（单层项目共享外部 ACR 扩展）：在 Stage 2 基础上对齐普通 ADC 的 Greenfield 外部共享 ACR 复用能力（`reuse-connect`）——严格遵循现有单层 Foundry-only 且同订阅安全边界，支持 Classic RBAC 与 ABAC 权限模式及已授权免删拆分。
- Stage 4（远程诊断与同源遥测对齐）：对齐普通 Hosted Agent 已有的 `azd ai agent doctor` 远程诊断与可观测性——通过 ARM 直查已部署 Foundry Account 的 `ManagedCluster` 实态，严谨校验节点池状态与 Kubelet 拉取权限（无权限或条件赋权标为 `Unverified`），并在 `azure.ai.projects` 宿主侧补齐 Terraform 路径遥测。

### 1.2 核心架构原则

1. 只对齐普通 Hosted Agent（ADC）支持的场景：普通 ADC 支持的能力（新建项目、Docker 源码构建 / ZIP 代码部署 / 预构建镜像、App Insights 监控、外部 ACR 复用、`doctor` 远程权限诊断）按阶段逐步对齐；普通 ADC 在 Terraform 下不支持或 BYO AKS 本身不支持的场景（如私有网络 `network:` 自动导出、已有项目 `endpoint:` 挂载新集群）一律保持明确拦截，不额外发散超纲需求。
2. 绝不做超出 Terraform 本身支持的逻辑：一切资源创建、数据读取、重试、模块内依赖排序与状态管理 100% 交由 Terraform 及 `azurerm` / `azapi` 原生声明式语法（`variable.validation`、`data`、`lifecycle.precondition`、`retry`、`depends_on`）完成。不在 Go `validation-provider` 中解析 `.tf` 或 `tfvars.json` 来重复 Terraform 的部署校验，确保生成的 `.tf` 脱离 `azd` 在任意标准 Terraform 流水线中行为一致。
3. 托管资源数量静态恒定（Static Resource Count）：所有托管资源的 `count` / `for_each` 仅由静态输入变量（`var.*`）决定，严禁根据实时 `data` 查询动态跳过资源创建，避免第 1 次 `apply` 创建后第 2 次 `plan` 因查到已存在而触发 `destroy` 翻转故障。
4. 零 Core 包改动（Extension-Only Delivery）：所有变更严格限制在 `cli/azd/extensions/azure.ai.agents/` 与 `cli/azd/extensions/azure.ai.projects/`（含子模块 `synthesis/`）内，保持对 `cli/azd v1.37.0` 的现有依赖不变，独立构建发版；底层通用优化单列于第 8 章供向 Core 团队提 Issue。

### 1.3 明确不做的范围（Non-Goals）

- 不涉及任何 `azd` Core 包改动：不修改核心层的 `layer_deps.go`、`TerraformProvider.State()` 或内置 `azd pipeline config` 模板（`azure-dev.ymlt`）。
- 不支持私有网络（`network:` 块）的自动导出：与普通 Hosted Agent 的 Terraform 边界一致，遇到 `network:` 继续报错拦截（企业私网客户可基于 Stage 2 生成的标准 `.tf` 自行接入自有 VNet / Private Endpoint，通过 Stage 1 契约完成部署）。
- 不做超出范围与声明式模型的逻辑：不移植 Bicep 的动态 RBAC 查重跳过（`byoAksExistingRoleAssignmentKeys`），不实现通用 HCL 解析或求值；由于不支持私有网络 `network:`，无需穿透跨资源组读取 `MC_*` VMSS 网卡计算子网重叠；不移植 ARM 专属的 `accountPurge` 恢复状态机或存量云资源自动导入。
- 不自动新建或修改 AKS 集群本身：集群前置要求与 Bicep 一致，统一指引至 `https://aka.ms/byo-aks-onboarding-prerequisites`。

### 1.4 与 Bicep（`microsoft.foundry`）模式的行为对齐与固有差异矩阵

| 对比维度 | Bicep / `microsoft.foundry` 行为 | 本计划 Terraform 行为 | 对齐状态与原因说明 |
|---|---|---|---|
| 公共网络集群与存储预检 | Go 预检覆盖 10 项集群/节点池规则与 2 项存储规则 | HCL `precondition` 原生覆盖同等的 10+2 项规则（含 K8s 与 Kata 镜像版本比较、CNI、网络策略等） | 完全对齐（仅省略私有网络专用的 `MC_*` VMSS 网卡遍历） |
| 私有网络（`network:` 块） | 支持自动生成与部署 | 自动导出报错拦截；支持客户在自有 `.tf` 中配置并通过 Stage 1 契约接入 | 对齐普通 ADC Terraform 现有边界 |
| 已有 RBAC 幂等共存 | 借助 ARM“增量只加不减”模型动态扫描跳过已有角色 | 遵循 `tfstate`“少即删”声明式模型，通过逐目标静态布尔开关（或 `terraform import`）控制，避免二次 `apply` 翻转误删 | 符合 Terraform 原生模型（与普通 ADC 一致） |
| 资源组（RG）创建与预存空 RG | 默认创建 RG；对管理员预建的同名空 RG 发 `PUT` 幂等复用 | 默认通过 `azurerm_resource_group.this` 自动创建 RG；若云端已预存不在 `tfstate` 中的同名 RG，按 Terraform 标准提示先 `import` | 与普通 ADC Terraform 现有行为一致 |
| `azd down` 销毁范围与 `--purge` | 连根删除整个目标 RG（含组内预存资源）；`--purge` 自动清理软删除账户 | 仅精确销毁 `tfstate` 受管资源（默认非空 RG 保护更安全）；核心层忽略 `--purge`，重名重建可通过修改 `AZD_RESOURCE_TOKEN_SALT` 或 `az cognitiveservices account purge` 恢复 | `tfstate` 精确销毁更安全；`--purge` 缺失归入第 8 章 Core Issue |

---

## 2. 阶段划分总览

| 优先级 | 演进阶段 | 模块任务 | 核心产出与涉及模块 |
|---|---|---|---|
| P0-1 | Stage 1 | 修复 `adopt` 分支与跨扩展 `project add` 误拒绝/误覆写用户 `infra.provider: terraform` 及常规 `init` 警告误报 | `cli/azd/extensions/azure.ai.agents/internal/cmd/init.go`、`init_adopt.go`；`cli/azd/extensions/azure.ai.projects/internal/cmd/project_add.go`、`project_service_config.go` |
| P0-2 | Stage 1 | 让 `doctor` 与 `nextstep` 识别默认 `infra/` 中 `.tf` 的顶层 `output`，保持 Bicep 扫描不变，明确最小部署输出契约 | `cli/azd/extensions/azure.ai.agents/internal/cmd/nextstep/infra_outputs.go`、`state.go` |
| P1-1 | Stage 2 | 编写按需静态渲染的 BYO AKS 原生 HCL 模板（支撑资源、逐项赋权开关、`locks` 串行化、RBAC 重试与逆序销毁） | `cli/azd/extensions/azure.ai.projects/synthesis/templates/terraform/` |
| P1-2 | Stage 2 | 编写完整公共网络集群与存储 HCL `precondition` 校验（含 K8s/Kata 版本比较、CNI、网络策略）及离线 `tftest.hcl` 测试 | `cli/azd/extensions/azure.ai.projects/synthesis/` |
| P1-3 | Stage 2 | 闭合全链路预览开关强门禁、放开 `--infra=terraform` 导出、同步落地 `infra.layers` 静态 `dependsOn` 自动补边与文档/场景测试 | `cli/azd/extensions/azure.ai.agents/`、`azure.ai.projects/` |
| P2-1 | Stage 3 | 支持单层同订阅 Greenfield BYO AKS 复用外部共享 ACR（`reuse-connect`，含 Classic/ABAC 与已赋权拆分） | `cli/azd/extensions/azure.ai.projects/synthesis/templates/terraform/`、`init_infra.go` |
| P2-2 | Stage 4 | `azd ai agent doctor` 基于通用 `armresources` 新增云端实态 BYO AKS 与 Kubelet 拉取权限诊断 | `cli/azd/extensions/azure.ai.agents/internal/cmd/doctor/` |
| P2-3 | Stage 4 | 在 `azure.ai.projects` 项目生命周期钩子中补齐 `provider: terraform` 路径下的 `agent.hosting.selected` 同源遥测 | `cli/azd/extensions/azure.ai.projects/internal/cmd/` |

---

## 3. Stage 1：基础兼容底座

本阶段不改动任何模板生成逻辑，优先打通扩展命令层对 Terraform 项目的基础兼容。独立合入后零破坏性，`--infra=terraform` 对 `agentHosting` 仍保持安全拦截，同时消除已有 Terraform 项目的误覆写与假阳性警告。

### 3.1 P0-1：修复 `adopt` 误覆写与常规 `init` 误导警告

- 用户契约：当项目 `azure.yaml`（根级或 `infra.layers`）已声明用户管理的基础设施（如 `terraform`、`bicep`、自定义 `path`/`module`）或对应目录已存在有效入口文件时，运行不带 `--infra` 的 `azd ai agent init`（含模板/清单 `adopt` 路径与常规已有项目路径）必须原样保留现有 `infra` 配置，不得覆写为 `microsoft.foundry` 或清空 `infra.path`。
- 实现边界（`cli/azd/extensions/azure.ai.agents/internal/cmd/init.go`、`init_adopt.go` 与 `cli/azd/extensions/azure.ai.projects/internal/cmd/project_add.go`、`project_service_config.go`）：
  1. 在 `azure.ai.agents` 中保持原 `hasFoundryProviderDeclared` 专指 `microsoft.foundry` 的语义不变（避免影响其他调用点），新增独立的“用户基础设施已配置”判定函数（兼容根默认 `infra` 与必填 `path` 的各 `infra.layers` 条目）。
  2. 在 `init_adopt.go` 的 `ensureFoundryProviderDeclared` 回退分支中接入新判定防止无条件覆写；在 `init.go` 已有项目提示分支中对有效自定义 `path`/`module`/`.tf` 入口抑制误导性警告。
  3. 在 `azure.ai.projects` 的 `project_add.go` 中区分显式导出（`--infra`）与常规项目服务注册（无 `--infra`）：无 `--infra` 时仅拦截 `microsoft.foundry` 自身的结构冲突与路径越界，放行并原样保留用户声明的 `terraform`/`bicep`/自定义 `infra.path`/自定义 `infra.layers` 及已有 `infra` 文件；同时在 `project_service_config.go` 的 `projectOnDiskFoundryTemplatePresent` 中将用户自管 Terraform（根非 Foundry `provider`、无 Foundry 层的 `infra.layers`、以及落盘 `*.tf`）纳入同等的本地基础设施托管判定，跳过运行时模型默认推断与交互提示。

### 3.2 P0-2：支持 `doctor` 与 `nextstep` 识别 `.tf` 顶层 `output` 并明确对接契约

- 部署对接契约（现有模板完整输出保持不变，其中 `azd deploy` 消费的最小子集为以下 5 项）：
  - 必填输出（2 个）：`AZURE_AI_PROJECT_ID`、`FOUNDRY_PROJECT_ENDPOINT`；
  - 容器源码构建附加输出（3 个；使用 `codeConfiguration` ZIP 部署，或显式开启 `docker.imagePassthrough: true` 配合公网/已有 `registryConnectionId` 的预构建镜像时可省略）：`AZURE_CONTAINER_REGISTRY_ENDPOINT`、`AZURE_CONTAINER_REGISTRY_RESOURCE_ID`、`AZURE_AI_PROJECT_ACR_CONNECTION_NAME`。
- 用户契约：对于使用默认 `infra/` 且未配置分层的 Terraform 项目，在已选中有效环境且 Agent 定义合法时，`azd ai agent doctor`（及 `init` 结束后的下一步引导）应在首次 `azd provision` 前将该目录直属 `*.tf` 声明的顶层 `output` 识别为基础设施待生成变量，而非需手工设置的缺失变量。
- 实现边界（`cli/azd/extensions/azure.ai.agents/internal/cmd/nextstep/infra_outputs.go` 与 `state.go`）：
  1. 保留 Bicep 原有的 `infra/main.bicep` 识别行为，不增加自定义 `infra.path`、Bicep `infra.module`、分层或 `.bicepparam` 发现。Terraform 同样不扫描自定义目录或分层；Terraform 的 `infra.module` 不决定 `*.tf` 所在目录。
  2. 仅在明确使用 Terraform 时扫描默认 `infra/`：显式声明 `infra.provider: terraform` 优先；未声明 provider 时，仅在目录文件能无歧义识别为 Terraform 时扫描。不合并两种 provider 的输出。
  3. 只识别项目内根模块的 `output "<NAME>"` 声明，跳过 `#`、`//`、`/* ... */` 注释和 heredoc 文本，不递归、不读 `.tf.json`、不求值。无法识别的输出沿用现有缺失变量提示；自定义路径和分层仍可按 §3.1 接入，部署行为不变。扫描结果只用于本地提示，不用于部署顺序。

---

## 4. Stage 2：核心模板与双层依赖导出闭环

本阶段使 BYO AKS 在 `--infra=terraform` 下达到与普通 Hosted Agent（ADC）对齐的公共网络及分层导出能力，生成的 `.tf` 自身即作为权威可运行样板。

### 4.1 P1-1：按需静态渲染 BYO AKS 原生 Terraform 模板（`azure.ai.projects/synthesis`）

未配置 `agentHosting` 的项目导出文件保持现状不变（继续使用 GA `2025-06-01`，不包含任何 AKS 变量或文件）；当配置了 `agentHosting` 时，直接静态渲染确定的 BYO AKS 资源图谱（因 ARM `agentHostingConfigurations` 为创建期不可变属性且账户名带 `aks-` 前缀，不支持也不暴露在同一 Terraform 状态中原地切换 `enabled` 布尔值；从非 AKS 切换到 BYO AKS 需新建环境或重建账户，并注意 Cognitive Services 软删除重名恢复指引）：

1. Provider 基线与 API 版本（`cli/azd/extensions/azure.ai.projects/synthesis/templates/terraform/`）：
   - 使用 `hashicorp/azurerm ~> 4.0` 与 `Azure/azapi ~> 2.7`；当同时启用默认监控（使用 `ephemeral` 资源与 write-only 属性）时要求 `required_version = ">= 1.11.0, < 2.0.0"`，关闭监控时保持兼容基线且不引入第三方 `hashicorp/time` Provider。
   - BYO AKS 模式下，`foundry_account`（`aks-cog-${local.resource_token}`）与子资源 `project`、模型 `deployments` 均使用 `2026-07-15-preview`（与编译产物 `main.arm.json` 对齐），Project `connections` 保持专用 `2025-04-01-preview`。
2. 变量契约与细粒度静态赋权开关（`variables.tf`）：
   - 采用单个强类型嵌套对象 `variable "agent_hosting"`（与 `azure.yaml` 的 `agentHosting` 及 Bicep 参数心智 1:1 对齐，去掉易误导原地降级的 `enabled` 字段）：包含必填的 `cluster_resource_id = string` 以及 3 个可选字段 `storage_account_resource_id = optional(string, "")`、`hosting_management_identity_resource_id = optional(string, "")`、`workload_identity_resource_id = optional(string, "")`；配套 `validation` 校验完整 ARM 资源 ID 格式，并对 3 个可选字段显式放行空字符串 `""`（兼容 `${VAR}` 空值展开回退默认新建）。
   - 为避免“部分自带已赋权支撑资源、部分由模板新建”时全局开关一刀切引发 409 冲突，按授权目标提供静态布尔覆盖（默认跟随对应资源是否由本模板新建：`aks_cluster` 角色默认在 Hosting MI 新建时开启，Workload 联邦角色在 Hosting MI 或 Workload MI 新建时开启，Storage 角色在 Workload MI 或 Storage 新建时开启；客户可按项显式设为 `true` 或 `false`，不依赖动态查询计数）。
3. 支撑资源、计划期确定性命名与跨订阅赋权（`byo-aks.tf`）：
   - 资源创建或引用：`var.agent_hosting.storage_account_resource_id` 为空时创建 `azurerm_storage_account`（`StorageV2`、`Hot`、禁 HNS、禁共享密钥与匿名访问、`TLS1_2`，内置不支持 ZRS 区域列表自动回退 `Standard_LRS`），非空时通过 `data "azapi_resource"`（显式配置 `response_export_values`）读取属性用于预检；两个 Identity ID 为空时创建 `azurerm_user_assigned_identity`，非空时通过 `data "azapi_resource"` 读取 `.output.properties.principalId`（若客户在同 ID 下重建外部 MI 导致 `principalId` 变化，可通过替换角色分配处理）。
   - 跨作用域角色分配：使用 `azapi_resource`（`Microsoft.Authorization/roleAssignments@2022-04-01`，设 `schema_validation_enabled = false`）创建角色分配，通过 `data "azapi_resource_list"`（读取 `.output.value`）解析目标订阅内置联邦凭证角色 ID；`name` 由计划期静态已知的 `uuidv5(ns, lower("${target_id}|${identity_resource_id}|${role_guid}"))` 生成（注：与历史 Bicep 随机种子不同，仅在客户主动接管已有分配时使用 `terraform import`）。
4. 模型串行化 `locks`、RBAC 传播重试与完整逆序销毁（`main.tf`）：
   - RBAC 传播瞬态重试：在 `azapi_resource.foundry_account` 上使用 `azapi` 2.7 属性语法 `retry = { error_message_regex = [...], interval_seconds = ..., max_interval_seconds = ... }` 配合有界 `timeouts`，仅窄匹配 Hosting MI 刚赋权后的 Entra ID 传播瞬态错误，不吞确定性的权限缺失报错。
   - 模型部署客户端串行化：在 `azapi_resource` 模型部署上配置 `locks = [azapi_resource.foundry_account.id]`，直接在客户端实现等价于 Bicep `@batchSize(1)` 的严格串行创建，从根源消除多模型并发 `409`。
   - 完整逆序销毁依赖链：显式建立 `azapi_resource.project` -> 模型部署 -> `azapi_resource.foundry_account` -> BYO 角色分配与支撑资源 -> Hosting MI -> `azurerm_resource_group.this`，确保 `terraform destroy` 严格逆序清理，保留外部自带资源不误删。
5. 容器镜像仓库 Kubelet 绑定（`container-registry.tf`）：
   - 当 `includeAcr = true` 时，新建 ACR 的 `AcrPull` 授予 AKS 的 `local.aks_kubelet_object_id`，Project Connection 的 `credentials.clientId` 保持为 `local.project_principal_id`。

### 4.2 P1-2：原生 HCL `precondition` 完整公共网络集群与存储校验

在公共网络场景下实现与 Go `onboarding/resource_rules.go` 完全对齐的 10 项集群/节点池规则与 2 项外部存储规则（仅省略私有网络专用的跨资源组 `MC_*` VMSS 网卡子网重叠遍历），确保所有只读 `data` 均显式配置 `response_export_values` 并将 `terraform_data.byo_aks_safety` 接入受约束资源的 `depends_on`：

1. 读取 `Microsoft.ContainerService/managedClusters@2025-01-01`（`.output`）与 `/agentPools@2025-01-01`（`.output.value`），以及传入外部存储时的 `Microsoft.Storage/storageAccounts@2023-05-01`（`.output`）。
2. 在 `precondition` 中实现完整规则对齐（失败提示附 `https://aka.ms/byo-aks-onboarding-prerequisites`）：
   - 集群类型与版本（`aks-type`、`aks-version`）：ARM `sku.name == "Base"` 且 `sku.tier == "Standard"`；通过 `split(".", currentKubernetesVersion)` + `tonumber` 校验运行中 K8s 版本 `>= 1.31`；
   - 网络插件与策略（`aks-cni`、`network-policy`）：`networkPlugin == "azure"` 且满足 `networkPluginMode == "overlay"` 或全部节点池均配置非空 `podSubnetID`；启用受支持的 Azure、Calico 或 Cilium 网络策略；
   - 身份与联邦（`aks-identity`、`aks-federation`）：启用集群托管身份且 `identityProfile.kubeletidentity.objectId` 非空；`oidcIssuerProfile.enabled == true`、`issuerURL` 非空且 `securityProfile.workloadIdentity.enabled == true`；
   - 系统池与 Kata 沙箱工作池（`system-pool`、`agent-pool`、`agent-image`、`agent-label`）：存在 `mode == "System"` 节点池；存在至少一个同时满足 `mode == "User"`、`osSKU` 为 `AzureLinux`/`AzureLinux3`、`workloadRuntime == "KataVmIsolation"`、`count >= 1`、通过 `regex` + `tonumber` 校验 `nodeImageVersion >= AKSAzureLinux-V3katagen2-202608.14.0`、且带标签 `agents.ai.azure.com/sandbox-node == "true"` 的节点池；
   - 外部 Storage（`storage-type`、`storage-security`）：满足 `kind == "StorageV2"`、`accessTier == "Hot"`、`isHnsEnabled == false`、`supportsHttpsTrafficOnly` 未显式关闭（默认 `true`）且 `minimumTlsVersion` 为 `TLS1_2` 或 `TLS1_3`。
3. 测试与常量防漂移保护：参照 `terraform_monitoring_plan_test.go` 新增离线 `tftest.hcl` 覆盖全部 12 项规则通过与失败分支，在 `synthesis` 单元测试中增加最低 K8s 版本与 Kata 镜像版本常量的双端一致性断言，并补充一次云端真实 Provider Schema 冒烟验证。

### 4.3 P1-3：全链路预览开关强门禁、双层静态 `dependsOn` 自动补边与文档同步

1. 全链路强制校验预览开关（三点闭合，`azure.ai.agents` 与 `azure.ai.projects`）：
   - 初始化与导出门禁：在 `init`、`adopt` 及 standalone `--infra=terraform` 分支强制校验进程环境变量 `AZD_ALPHA_ENABLE_AGENTS_BYO_AKS=true`（未开启时在任何文件修改或登录前返回 `feature_not_enabled`）；
   - 部署门禁（覆盖 `azd provision` 与 `azd up`）：在 `azure.ai.agents` 的 `preprovisionHandler` 与 `azure.ai.projects` 的 `projectLifecycleHandler` 中对声明了 `agentHosting`（含 `$ref`）的项目统一执行门禁校验，切换为 `provider: terraform` 后依然强制要求开启该开关；
   - 预览门禁（覆盖跳过生命周期钩子的 `azd provision --preview`）：在 `azure.ai.projects` 已注册的 `ValidationCheckTypeProvision` 中增加只读 `azure.yaml` 与进程环境变量的门禁校验（不解析 `.tf` 或 `tfvars`），确保 `--preview` 在调用 `terraform plan` 前同样受控（仅用户完全脱离 `azd` 直接裸调外部 `terraform` CLI 时不经由 `azd` 门禁，与 Bicep 导出后裸调 `az deployment` 边界一致）。
   - 保持 `res.NetworkMode != synthesis.NetworkModeNone`（报 `infra_eject_network_unsupported`）与 `endpoint:` Brownfield 的拒绝逻辑不变；Stage 2 期间暂保持 Greenfield `reuse-connect` ACR 拦截。
2. 双层导出同步自动补写静态 `dependsOn`（前移至 Stage 2 防止中间态故障，`init_infra.go`）：
   - 由于 `init_infra.go` 在已有基础设施的项目上导出时会自动拆出 `foundry` 第二层，必须在 Stage 2 同步落地静态边推导：从最终渲染的 `foundry` 参数值中递归提取 `${VAR}` 引用，匹配前序 Terraform 层声明的顶层 `output`（保留用户已有手工 `dependsOn`，若发现多个前序层产出同名变量或形成依赖环则在写入前报错拒绝），自动写入 `dependsOn: [<producer-layer>]`；
   - 分层依赖由 Stage 2 导出流程独立确定，不依赖 §3.2 的 Doctor 输出发现结果。
   - 文档注明已知限制：`dependsOn` 保障 `azd provision` 顺序执行；对尚未创建过 AKS 的全新双层项目直接运行 `azd provision --preview` 时，因核心层 `TerraformProvider.PlannedOutputs()` 为空实现，上层预览受限。
3. 参数文件生成与直接运行说明（`init_infra.go` 与 `infrastructure-eject.md`）：
   - `writeTfvarsFile` 按 `variables.tf` 的嵌套结构在 `main.tfvars.json` 中输出 `agent_hosting` 对象（保留 `${AKS_CLUSTER_ID}` 等占位符，未指定的可选支撑资源写为 `""`）；文档说明 `azd provision` 会通过 `drone/envsubst` 自动展开 `${...}`（默认语法为 `${VAR=default}`），若脱离 `azd` 直接运行 `terraform plan/apply`，需自行提供已解析的具体 `-var-file` 或 `TF_VAR_*`。

---

## 5. Stage 3：单层项目共享外部 ACR 扩展

在 Stage 2 闭环之上，严格在现有安全边界内对齐普通 Hosted Agent（ADC）的 Greenfield 外部共享 ACR 复用能力（省去每个测试环境新建独立 Premium ACR 的成本）。

### 5.1 P2-1：支持单层同订阅 Greenfield BYO AKS 复用外部共享 ACR（`reuse-connect`）

- 安全与作用域边界（严格对齐 `synthesis/acr_binding.go` 与 `acr_lifecycle.go` 现有保护，不削弱共享门禁）：
  1. 仅支持单层 Foundry-only 且与部署同订阅的项目；若项目包含其他基础设施层（`otherInfrastructure == true`），继续由合成器拒绝（因无法证明 `azd down` 清理其他层时不会误删该外部 ACR 所在的资源组）。
  2. 要求开启进程环境变量 `AZD_ALPHA_ENABLE_FOUNDRY_ACR_REUSE=true`；若外部 ACR 为 ABAC 模式且 Agent 开启了 `docker.remoteBuild: true`，保持现有的不兼容报错提示（引导切换本地构建或预构建镜像）。
- 原生 Terraform 离线导出实现边界（`cli/azd/extensions/azure.ai.projects/synthesis/templates/terraform/` 与 `init_infra.go`）：
  1. 保持 100% 离线导出与角色自动适配（对齐 Bicep `container-registry.bicep`）：不在导出期联网查询集群或注册表，而是在 `.tf` 内通过 `data "azapi_resource"` 读取外部 ACR 的 `properties.loginServer` 与 `properties.roleAssignmentMode`——当值为 `"AbacRepositoryPermissions"` 时自动选择 `Container Registry Repository Reader`，否则选择 `AcrPull`；
  2. 共享环境销毁安全：提供静态布尔变量 `create_acr_role_assignment`（默认 `true`；当多个环境共享同一 AKS 与外部 ACR 且角色已提前就绪时，客户可显式设为 `false` 仅创建 Project Connection，避免单个环境 `terraform destroy` 误删共享角色分配），并在 `init_infra.go` 放开单层公共网络下 Greenfield Terraform 对 `reuse-connect` 的拦截。

---

## 6. Stage 4：远程诊断与同源遥测对齐

对齐普通 Hosted Agent 在 `azd ai agent doctor` 与产品遥测上的体验，全程基于云端 ARM 实态与既有遥测契约，零 `.tf` 解析。

### 6.1 P2-2：`azd ai agent doctor` 新增严谨的 BYO AKS 云端实态与 Kubelet 权限体检

- 用户契约：运行 `azd ai agent doctor` 时，若当前环境的 `AZURE_AI_PROJECT_ID` 所属父级 Foundry Account（按预览 API 读取）存在 `hostingType == "ManagedCluster"` 配置，自动执行只读健康与权限诊断；非 BYO AKS 项目自动跳过。
- 实现边界（`cli/azd/extensions/azure.ai.agents/internal/cmd/doctor/`）：
  1. 零重型依赖污染：不向 `azure.ai.projects/synthesis` 引入重型 SDK，直接在 `azure.ai.agents` 内使用已有的通用 `armresources` 与 `armauthorization` 读取 Account、AKS 集群及 `agentPools` JSON。
  2. 避免误判与假阳性：结合节点池 `provisioningState == "Succeeded"`、`powerState.code == "Running"` 及 `count >= 1` 判断算力池状态（明确表述为 ARM 控制面状态，不等同于 K8s 节点内 `Ready` 探针）；查询 Kubelet 对 `AZURE_CONTAINER_REGISTRY_RESOURCE_ID` 的拉取角色（兼容 Classic `AcrPull` 与 ABAC `Repository Reader`）时，若遇到 `403` 无权限读取角色列表、或存在条件赋权（`condition != ""`）/组继承无法在当前范围证伪，必须标记为 `Unverified` / `Skip`，仅在明确可读且缺失时报告 `Fail` 并给出保持 IaC 所有权提示的脱敏修复参考。

### 6.2 P2-3：在 `azure.ai.projects` 侧补齐同源遥测上报

- 问题背景：宿主记录 `ext.usage` 时强制绑定调用方自身的 `extension.id`，现有 `agent.hosting.selected` 报表契约仅接受 `extension.id=azure.ai.projects`（从 `azure.ai.agents` 代发会产生异源 ID 导致统计失真）。
- 实现边界（`cli/azd/extensions/azure.ai.projects/internal/cmd/root.go` 与 `project_service_config.go`）：
  在 `azure.ai.projects` 的 `configureExtensionHost` 中新增注册项目级 `postprovision` 事件处理器（当前仅注册了 `prepackage`、`preprovision`、`predeploy`、`predown`）。当项目使用 `provider: terraform` 且当前环境存在非空 `AZURE_AI_PROJECT_ID`（不强依赖 `azure.yaml` 是否显式保留 `host: azure.ai.project` 服务条目，兼容 Stage 1 纯自备 `.tf` 项目）时，读取已部署父级 Account 确认实态存在 `ManagedCluster` 后，复用 `projectTelemetry.AgentHostingSelected(AgentHostingModeBYOAKS)` 同源上报（不以未生效的 YAML 意图冒充实际部署，也不在 `down` 阶段触发）。

---

## 7. 核心验收场景（Acceptance Scenarios）

### Scenario 1：纳管与初始化已有 Terraform 项目时不覆写配置且无误报警告（Stage 1）

- **Given** 场景 A 为包含 `infra/main.tf` 且 `azure.yaml` 声明 `infra.provider: terraform` 的项目执行模板/清单 `adopt`；场景 B 为自定义 `infra.path: deploy/tf` 的已有 Terraform 项目执行常规 `azd ai agent init`（不带 `--infra`）。
- **When** 用户运行对应的 `azd ai agent init` 命令。
- **Then** 两个场景均原样保留 `infra.provider: terraform` 与自定义 `infra.path` 不变，不修改 `.tf` 文件，且不打印“缺少 `infra/` 或 `microsoft.foundry`”的误导警告。

### Scenario 2：`azd ai agent doctor` 正确将 `.tf` 顶层输出识别为基础设施变量（Stage 1）

- **Given** 项目已选中一个空 `.env` 环境、包含合法的 `azure.ai.agent` 定义、声明 `infra.provider: terraform`，`infra/outputs.tf` 声明了 `output "FOUNDRY_PROJECT_ENDPOINT"`，Agent 引用了 `${FOUNDRY_PROJECT_ENDPOINT}` 与未声明的 `${CUSTOM_API_KEY}`。
- **When** 用户在首次 `azd provision` 前运行 `azd ai agent doctor`。
- **Then** `local.manual-env-vars` 不被跳过，仅报告 `CUSTOM_API_KEY` 缺失，不将 `FOUNDRY_PROJECT_ENDPOINT` 误判为需手动设置的变量。

### Scenario 3：未开启预览开关时在导出、预览与部署全链路拒绝（Stage 2）

- **Given** `azure.yaml` 中的 `azure.ai.project` 配置了 `agentHosting.clusterResourceId: ${AKS_CLUSTER_ID}`（无 `network:`），且进程环境未设置 `AZD_ALPHA_ENABLE_AGENTS_BYO_AKS=true`。
- **When** 用户运行 `azd ai agent init --infra=terraform --no-prompt`，或在已导出项目上未设置该环境变量运行 `azd provision` / `azd provision --preview`。
- **Then** 上述命令均返回 `feature_not_enabled` 错误并提示设置 `AZD_ALPHA_ENABLE_AGENTS_BYO_AKS=true`，不修改本地文件且不调用 `terraform` 修改云端资源。

### Scenario 4：公共网络 BYO AKS 成功离线导出原生 Terraform 且二次 `plan` 零漂移（Stage 2）

- **Given** `AZD_ALPHA_ENABLE_AGENTS_BYO_AKS=true`，`azure.yaml` 配置了 `agentHosting.clusterResourceId: ${AKS_CLUSTER_ID}` 且无 `network:` 块。
- **When** 用户运行 `azd ai agent init --infra=terraform --no-prompt` 并在同一预览开关开启下执行 `azd provision`。
- **Then** 导出离线成功，`azure.yaml` 更新为 `infra.provider: terraform`，`main.tfvars.json` 生成 `agent_hosting` 对象，`.tf` 模块包含完整 10+2 项 `precondition`、`locks` 模型串行化与 Kubelet `AcrPull`（仅容器源码构建时）；首次 `apply` 成功后紧接二次 `plan` 显示零资源变更，`destroy` 后外部 AKS 集群完好保留。

### Scenario 5：BYO AKS 同时配置私有 `network:` 时继续明确拦截（Stage 2，离线契约）

- **Given** `AZD_ALPHA_ENABLE_AGENTS_BYO_AKS=true`，`azure.yaml` 同时配置了 `agentHosting.clusterResourceId` 与 `network.peSubnet`。
- **When** 用户运行 `azd ai agent init --infra=terraform --no-prompt`。
- **Then** 命令离线快速失败并报告 `infra_eject_network_unsupported`，不触发任何 Azure/K8s 操作，不创建 `infra/` 目录，且 `azure.yaml` 字节完全不变。

### Scenario 6：已有底座 Terraform 层建 AKS 时导出双层编排自动补写 `dependsOn`（Stage 2）

- **Given** 项目已有 `infra/main.tf` 声明了 `output "AKS_CLUSTER_ID"`，`azure.yaml` 的 `azure.ai.project` 引用了 `agentHosting.clusterResourceId: ${AKS_CLUSTER_ID}`（无外部 ACR 复用）。
- **When** 用户在开启 `AZD_ALPHA_ENABLE_AGENTS_BYO_AKS=true` 下运行 `azd ai agent init --infra=terraform --no-prompt`。
- **Then** 扩展自动拆出 `infra/foundry` 层并在 `azure.yaml` 的 `foundry` 层写入显式 `dependsOn: [infra]`，`azd provision` 严格先执行 `infra` 层产出 `AKS_CLUSTER_ID` 后再执行 `foundry` 层。

### Scenario 7：单层 Foundry-only 项目离线导出复用同订阅外部共享 ACR（Stage 3）

- **Given** 单层 Foundry-only 项目开启 `AZD_ALPHA_ENABLE_AGENTS_BYO_AKS=true` 与 `AZD_ALPHA_ENABLE_FOUNDRY_ACR_REUSE=true`，并设置同订阅的 `AZURE_CONTAINER_REGISTRY_RESOURCE_ID`（存在源码容器构建 Agent）。
- **When** 用户运行 `azd ai agent init --infra=terraform --no-prompt`。
- **Then** 导出无需联网即离线成功且不新建 ACR，生成的 `container-registry.tf` 通过 `data` 读取 `roleAssignmentMode` 自动选择 Classic `AcrPull` 或 ABAC `Repository Reader` 绑定至 AKS Kubelet（可通过静态变量关闭角色创建仅保留 Project Connection）；若项目存在其他基础设施层则继续按安全契约拒绝。

### Scenario 8：`azd ai agent doctor` 基于云端实态严谨诊断 Kubelet 拉取权限（Stage 4）

- **Given** 已完成部署的 BYO AKS Foundry 项目环境包含 `AZURE_AI_PROJECT_ID` 与 `AZURE_CONTAINER_REGISTRY_RESOURCE_ID`。
- **When** 用户运行 `azd ai agent doctor`。
- **Then** 若可读且明确缺失拉取角色，报告 `Fail` 与脱敏修复建议；若调用方对 ACR 角色列表无读取权限（`403`）或存在条件赋权，报告 `Unverified` / `Skip` 而非误报失败。

---

## 8. 独立模块：建议向 Core 团队提 Issue 的底层诉求清单（不在扩展内修改）

以下 5 项均属于 `cli/azd/` 核心包对原生 Terraform 支持的通用短板。扩展侧已通过替代手段完成解耦，均不阻塞本文档 Stage 1～Stage 4 的独立合入，建议作为独立 Issue 提交给 Core 团队按排期演进：

| 建议提单优先级 | Issue 诉求简述 | 影响的 Stage 与具体场景 | 扩展侧当前绕过方案 | Core 代码位置 |
|---|---|---|---|---|
| 高（已有线上 Bug） | `azd pipeline config` 锁死 Terraform `1.9.0`（低于 `>= 1.11.0`）且未透传扩展预览环境变量 | 影响 Stage 1、Stage 2（使用 `azd pipeline config` 生成的工作流在 `init` 版本检查或 `preprovision` 预览门禁处失败） | Stage 2 文档提示将工作流中的 `1.9.0` 改为 `>= 1.11.0` 并在 `env:` 补充 `AZD_ALPHA_ENABLE_AGENTS_BYO_AKS: "true"` | `cli/azd/resources/pipeline/.github/azure-dev.ymlt` |
| 中高（防并发竞态） | `infra.layers` 依赖分析器跳过 Terraform 且 `PlannedOutputs` 为空实现 | 影响 Stage 1（手写多层配置漏写 `dependsOn`）与 Stage 2（全新双层项目跑 `--preview` 无法预知下层输出） | Stage 2 导出时自动补写显式 `dependsOn` 保障 `provision` 顺序，文档注明全新双层 `--preview` 限制 | `cli/azd/pkg/infra/provisioning/bicep/layer_deps.go`、`terraform_provider.go` |
| 中（销毁清理一致性） | `TerraformProvider.Destroy` 完全忽略 `azd down --purge` 参数且无提示 | 影响 Stage 1～Stage 4（执行 `azd down --purge` 后 Cognitive Services 账户仍处于软删除状态占用原名） | 文档说明同环境立即重建可设置 `AZD_RESOURCE_TOKEN_SALT` 换名或手动执行 `az cognitiveservices account purge` | `cli/azd/pkg/infra/provisioning/terraform/terraform_provider.go` |
| 中（状态可见性） | `TerraformProvider.State()` 仅收集 `azurerm`，忽略所有 `Azure/azapi` 资源 | 影响 Stage 1～Stage 4 全局（依赖 `State()` 的状态消费者看不到 Foundry `azapi` 资源） | `azd deploy` 与 Stage 4 `doctor` 均通过 `.env` 输出与 ARM 直查工作，不依赖 `State()` | `cli/azd/pkg/infra/provisioning/terraform/terraform_provider.go` |
| 低（本地认证体验） | 本地交互开发时 `azd auth login` 与 Terraform Provider（默认走 Azure CLI / SP / OIDC）身份源独立 | 影响 Stage 1、Stage 2（本地仅执行 `azd auth login` 而未配置 `az login` 或 `ARM_*` 时首次 `provision` 报错；CI 模板已配 `ARM_USE_OIDC` 不受影响） | 在 Stage 2 文档中说明本地开发需配置 `az login`（或 `ARM_*` 凭据） | `cli/azd/pkg/infra/provisioning/terraform/terraform_provider.go` |

### 8.1 Core Issue 1：`azd pipeline config` 默认 Terraform 版本 `1.9.0` 过旧且缺失扩展预览环境变量透传

- 影响的 Stage：Stage 1 与 Stage 2（使用 BYO AKS 或默认 App Insights 监控的 Terraform 项目通过 `azd pipeline config` 接入 CI/CD）。
- 现状与冲突：仓库自身 CI 安装的是 `latest`（见 `eng/pipelines/templates/steps/install-terraform.yml`），但给客户生成 GitHub Actions 的模板 `cli/azd/resources/pipeline/.github/azure-dev.ymlt`（第 52～56 行）硬编码了 `terraform_version: 1.9.0`，低于监控模块 `ephemeral` 资源与 write-only 属性要求的 `>= 1.11.0`；同时模板仅对核心 `alpha.*` 执行 `azd config set`，未将 `AZD_ALPHA_ENABLE_AGENTS_BYO_AKS` 等扩展级预览开关写入流水线 `env:`，导致 CI 执行 `azd provision` 时被全链路预览门禁拦截。
- 提单期望改动：将流水线模板默认 `terraform_version` 升级至 `1.11.x` 稳定版（或自动解析项目 `.tf` 中的 `required_version`），并支持透传扩展级预览环境变量。

### 8.2 Core Issue 2：`infra.layers` 静态层依赖分析器支持 Terraform 输出推导

- 影响的 Stage：Stage 1（客户手写双层 Terraform 配置但遗漏 `dependsOn`）与 Stage 2（双层编排体验）。
- 现状与冲突：`cli/azd/pkg/infra/provisioning/bicep/layer_deps.go` 中的 `AnalyzeLayerDependencies` 将 `provider: terraform` 与消费方 `.tfvars.json` 完全跳过。虽然 Stage 2 在扩展执行 `--infra` 导出时自动往 `azure.yaml` 写入显式 `dependsOn` 解决了生成路径的 `provision` 顺序，但如果客户手写多层 `azure.yaml` 漏写 `dependsOn`，`azd provision` 仍会并发启动两层导致失败。
- 提单期望改动：在 `layer_deps.go` 轻量扫描 Terraform 层 `*.tf` 的顶层 `output "<NAME>"` 声明与 `<module>.tfvars.json` 中的 `${VAR}` 占位符，使手写多层 Terraform 项目同样获得自动拓扑排序保护。

### 8.3 Core Issue 3：`TerraformProvider.State()` 兼容收集 `Azure/azapi` 托管资源

- 影响的 Stage：Stage 1～Stage 4（所有通过 `azapi_resource` 创建 Foundry Account、Project、Connections 及跨订阅角色分配的场景）。
- 现状与冲突：`cli/azd/pkg/infra/provisioning/terraform/terraform_provider.go` 的 `collectAzureResources` 硬编码仅匹配 `registry.terraform.io/hashicorp/azurerm`，导致通过 `registry.terraform.io/azure/azapi` 创建的资源在 `StateResult.Resources` 中缺失。
- 提单期望改动：在 `collectAzureResources` 中新增对 `registry.terraform.io/azure/azapi`（`mode == "managed"`）的识别并提取其 Azure Resource ID。

### 8.4 Core Issue 4：改善本地开发时 `azd auth login` 与 Terraform Provider 认证源割裂提示

- 影响的 Stage：Stage 1 与 Stage 2（开发者在本地终端首次执行 `azd provision` 或 `azd up` 时的交互体验）。
- 现状与冲突：`TerraformProvider` 本地执行时只透传 `ARM_SUBSCRIPTION_ID` 与进程已有的 `ARM_CLIENT_*`（CI 生成模板已配置 `ARM_USE_OIDC` 故不受影响）。本地开发者若仅执行了 `azd auth login` 而未登录 Azure CLI（`az login`）或配置 SP 环境变量，会在 `terraform plan` 阶段遇到不够直观的 Provider 认证错误。
- 提单期望改动：短期在本地非 OIDC/SP 场景下检测凭据状态并给出清晰的 `az login` 指引；中长期评估受控桥接 `azd` 会话的可行性。

### 8.5 Core Issue 5：`TerraformProvider.Destroy` 处理或提示 `azd down --purge` 软删除清理

- 影响的 Stage：Stage 1～Stage 4（用户执行 `azd down --purge` 销毁包含 Cognitive Services Account 或 Key Vault 的 Terraform 环境后立即同环境重建的场景）。
- 现状与冲突：`cli/azd/cmd/down.go` 将 `--purge` 标志封装进 `DestroyOptions` 传给 Provider，但 `cli/azd/pkg/infra/provisioning/terraform/terraform_provider.go` 的 `Destroy` 方法仅消费了 `options.Force()`，完全忽略 `options.Purge()` 且无任何提示。对于使用 `azapi_resource` 创建的 Cognitive Services 账户，`terraform destroy` 仅触发常规软删除，导致用户在执行 `azd down --purge` 后误以为已永久清除，再次运行 `azd up` 时遭遇同名软删除冲突。
- 提单期望改动：当 `options.Purge()` 为 `true` 时，在 `TerraformProvider.Destroy` 销毁前收集受管的可软删除资源（配合 Core Issue 3 支持 `azapi` 资源收集）并在 `destroy` 成功后调用通用 Purge 清理，或至少在 `options.Purge()` 被忽略时向用户打印明确的告警与清理指引。


