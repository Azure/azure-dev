# BYO AKS Terraform 支持实现计划

<!-- cspell:ignore BYOAKS kubelet kubeletidentity tfvars tfstate katagen azurerm azapi tftest envsubst OIDC Kata tonumber uuidv -->

## 1. 目标与范围

### 1.1 产品目标

本文档仅为 Foundry BYO AKS（使用已有 AKS 集群运行 Hosted Agent）增加 Terraform 导出、置备、部署和销毁支持。新增行为必须由有效的 `agentHosting` 配置触发；未配置 `agentHosting` 时，普通 Foundry Terraform、普通 Hosted Agent、Bicep、`microsoft.foundry`、Existing Project 及其他命令路径的生成文件、校验、警告、网络请求、遥测与生命周期行为均不得改变。

MVP 完成后，用户应能从包含 `agentHosting.clusterResourceId` 的 Greenfield Foundry 项目导出一套单层、公共网络的原生 Terraform 模块，并通过标准 `azd provision` / `azd deploy` / `azd down` 完成完整生命周期。生成的 `.tf` 必须能够脱离 `azd` 由标准 Terraform CLI 执行。

### 1.2 能力交集原则

BYO AKS Terraform 的支持范围取以下能力的交集：

1. Bicep BYO AKS 已支持的产品能力；
2. 普通 Foundry Terraform 已有的实现方式与边界；
3. Terraform、`azurerm` / `azapi` 以及 azd Core 已有的原生技术能力；
4. 本文档明确选择的交付范围。

Bicep BYO AKS 是能力上限而非最低交付标准。即使 Bicep 支持某项能力，只要普通 Foundry Terraform 尚不支持（例如私有 `network:` 自动导出）、实现需要模拟 ARM/Bicep 专有行为或超出现有 Terraform/Core 边界，Terraform 路径即可保持不支持并延续现有明确拒绝行为。

### 1.3 共享组件使用原则

- 可以复用、抽取或参数化现有 Terraform 模板写入、环境变量展开、监控、ACR、路径安全、合成和生命周期组件。
- 共享组件中的新增分支必须由 BYO AKS Terraform 条件显式启用；默认分支必须保持现有行为。
- 普通 `templates/terraform/` 保持不变；BYO AKS 的差异资源图放入 `templates/terraform-byo-aks/`，共享 outputs、Monitoring 等生成 helper。未配置 `agentHosting` 时生成的文件集合和内容必须通过回归测试证明不变。
- 如果发现阻塞 BYO AKS 的通用缺陷，应作为独立 Issue/PR 修复；若通用修改范围过大，则在扩展内采用 BYO AKS 专用适配，不在本计划中顺便扩展普通 Terraform、Bicep 或其他 Hosted Agent 场景。

### 1.4 Terraform 实现原则

1. 资源创建、数据读取、重试、模块内依赖排序和状态管理由 Terraform 及 `azurerm` / `azapi` 的原生声明式能力完成，包括 `variable.validation`、`data`、`lifecycle.precondition`、`retry`、`locks` 和 `depends_on`。
2. 所有托管资源的 `count` / `for_each` 只由静态输入决定，不根据实时 `data` 查询动态跳过资源创建，避免第二次 `plan` 发生资源删除翻转。
3. 不在 Go 中解析或求值通用 HCL，也不在 `validation-provider` 中重复 Terraform 的部署校验。
4. 所有实现限制在 `cli/azd/extensions/azure.ai.agents/` 与 `cli/azd/extensions/azure.ai.projects/`（含 `synthesis/`），不要求修改 azd Core。
5. 不静默降级、不自动切换 Provider，也不在不支持的输入下回退为公共网络或其他部署模式。

---

## 2. 支持范围总览

### 2.1 MVP 必须支持

| 维度 | MVP 支持范围 |
|---|---|
| 项目类型 | Greenfield Foundry Account / Project |
| 基础设施布局 | 单层 Foundry-only Terraform |
| AKS | 用户提供一个符合前置要求的已有 AKS `clusterResourceId` |
| 网络 | 仅公共网络；出现 `network:` 时明确拒绝 |
| 支撑资源 | 默认新建 Storage、Hosting Management Identity 和 Workload Identity |
| Agent 输入 | 源码容器构建，以及使用 `docker.imagePassthrough: true` 的公开或私有预构建镜像 |
| ACR | 源码容器需要时由模板新建独立 Premium ACR，并把拉取权限授予 AKS Kubelet |
| 监控 | 复用普通 Foundry Terraform 已有 App Insights 监控实现与边界 |
| 模型部署 | 支持现有模型部署列表，并为 BYO Account 使用兼容的 Preview API |
| 生命周期 | `plan`、`apply`、`deploy`、二次 `plan` 零漂移、`destroy`；外部 AKS 必须保留 |
| 功能门禁 | `AZD_ALPHA_ENABLE_AGENTS_BYO_AKS=true` |

### 2.2 Follow-up Enhancements

以下增强在 MVP 稳定后按产品需求实现，不阻塞 BYO AKS Terraform 的初始支持：

- `codeConfiguration` / ZIP Code 在 BYO AKS 上的产品确认与真实端到端验证；
- 客户自带 `storageAccountResourceId`；
- 客户自带 `hostingManagementIdentityResourceId`；
- 客户自带 `workloadIdentityResourceId`。

对应 Follow-up 实现前，Terraform 导出遇到 `codeConfiguration` 或任一非空支撑资源 ID 必须明确报错，不能静默忽略或改为其他部署模式。

### 2.3 明确不支持

| 能力 | 结论 | 原因或 Workaround |
|---|---|---|
| 私有 `network:` 自动导出 | 不支持 | 普通 Foundry Terraform 当前不支持；继续返回 `infra_eject_network_unsupported` |
| Existing Project `endpoint:` 后挂载 AKS | 不支持 | 超出当前 Greenfield BYO AKS 创建模型；使用新环境和新 Account |
| 自动创建或修改 AKS | 不支持 | BYO AKS 的前提是客户已准备集群 |
| 多层 `infra.layers` 与自动 `dependsOn` | 不支持 | AKS 由外部 IaC 创建，通过环境变量传入 `AKS_CLUSTER_ID` |
| 源码构建使用外部 ACR、`reuse-connect` 和 ABAC | 不支持 | 普通 Greenfield Terraform 当前也不支持；源码构建使用模板新建 ACR |
| 任意已有/手写 Terraform 的 `init`、`adopt`、`project add` 纳管 | 不支持 | 属于通用 Terraform 兼容功能，应独立规划 |
| 自定义 `infra.path` 自动发现 | 不支持 | 使用生成器提供的标准单层目录 |
| `doctor` / `nextstep` 解析通用 `.tf` outputs | 不支持 | 首次 `provision` 后 Terraform outputs 会写入 azd 环境 |
| 远程 AKS/Kubelet `doctor` | 不支持 | MVP 由 Terraform `precondition` 提供部署前校验 |
| Bicep 动态 RBAC 查重跳过 | 不支持 | 遵循 tfstate 所有权；需要接管已有分配时使用 `terraform import` |
| 私网 VMSS 网卡和子网重叠检查 | 不支持 | Private Network 本身不在范围内 |
| ARM `accountPurge` 恢复状态机 | 不支持 | `azd down --purge` 是 Core Terraform 通用缺口 |
| `TerraformProvider.State()`、认证、Pipeline 等 Core 改进 | 不在本计划 | 作为独立 Core Issue/PR 处理 |

---

## 3. MVP：单层公共网络 BYO AKS Terraform

### 3.1 触发条件与隔离边界

BYO AKS Terraform 模板只在以下条件全部满足时生成：

1. 用户显式选择 `--infra=terraform`；
2. 项目恰好包含一个不带 `endpoint:` 的 Greenfield `azure.ai.project` 服务，合成结果 `Result.Hosting != nil`，且 `agentHosting.clusterResourceId` 有效；
3. 项目使用新的单层导出目录，不存在已有 Terraform 文件、`infra.layers` 或其他基础设施层；
4. 项目未配置 `network:`、源码构建外部 ACR 选择、客户自带支撑资源或其他 MVP 不支持的输入；
5. Foundry 目标 Resource Group 是由该 Terraform 模块新建的专用资源组，并且其完整作用域（Subscription + Resource Group）与 AKS Resource Group 不同。

若 `Result.Hosting == nil`，继续走现有普通 Terraform 导出路径，不得产生任何额外文件、变量、校验、API 版本变化或生命周期行为。MVP 必须保存普通 Terraform 导出基线并做文件列表及内容回归比较。

MVP 不迁移已有普通 Terraform，也不支持复用或导入已有 Foundry 目标 Resource Group。普通 Account 与 BYO AKS Account 不支持在同一 Terraform state 中原地切换；用户必须使用新环境和干净导出目录。导出流程不尝试解析 state，也不查询 Resource Group 内已有资源。

BYO AKS Terraform 目录必须写入独立模板标记，例如 `.azd-foundry` 中的 `terraform-byo-aks-v1`。若 `azure.yaml` 使用 `provider: terraform` 并声明 `agentHosting`，但当前目录没有匹配的 BYO AKS 模板标记，`azd provision` / `azd provision --preview` 必须在 Terraform 执行前拒绝，并指引用户使用新环境从干净项目重新运行 `azd ai agent init --infra=terraform`。不通过解析 `.tf` 判断模板类型。

AKS Resource Group 不得由该 Terraform 模块管理。即使 AKS 不在 tfstate 中，销毁 `azurerm_resource_group` 仍会删除该组内的外部资源；因此 AKS 与 Foundry 目标 Resource Group 位于同一 Subscription 且 Resource Group 名称相同时，必须在导出或 plan 前失败。

### 3.2 BYO AKS 专用模板集合

现有 `templates/terraform/` 不修改。`templates/terraform-byo-aks/` 只保存与普通 Foundry 不同的文件，例如 `main.tf`、`variables.tf`、`provider.tf`、`byo-aks.tf` 和 `container-registry.tf`；outputs 与 Monitoring 继续使用现有生成 helper。`init_infra.go` 仅在 `Result.Hosting != nil` 时选择 BYO 差异模板。

模板要求：

- `hashicorp/azurerm ~> 4.0`；
- `Azure/azapi ~> 2.7`；
- 所有 BYO AKS Terraform 模式统一使用 `required_version = ">= 1.11.0, < 2.0.0"`；
- Foundry Account、Project 和模型部署使用 BYO AKS 所需的 `2026-07-15-preview`；
- Project Connection 保持 `2025-04-01-preview`；
- 保留 `azurerm_resource_group.this`、`azapi_resource.foundry_account` 和 `azapi_resource.project` 资源地址，以兼容共享 outputs 与 Monitoring helper；
- Account 名称使用独立的 `aks-` 前缀，避免与普通 Account 原地切换；
- 不暴露可将同一 Terraform state 从普通 Account 原地切换为 BYO AKS 的 `enabled` 变量。

### 3.3 输入契约

MVP 的 `agent_hosting` Terraform 变量仅包含：

```hcl
variable "agent_hosting" {
  type = object({
    cluster_resource_id = string
  })
}
```

`main.tfvars.json` 将 `agentHosting.clusterResourceId` 写入该对象并保留 `${AKS_CLUSTER_ID}` 占位符。客户直接使用 Terraform CLI 时必须提供已解析的具体值或对应 `TF_VAR_*`。

若 YAML 中提供 Storage 或 Identity 的可选资源 ID，MVP 导出必须在写文件前明确拒绝，并指向 Follow-up Enhancement 的支持状态。

BYO 模板还声明 `tenant_id`，`main.tfvars.json` 使用 `${AZURE_TENANT_ID}`。AKS 可以位于与 Foundry Account 不同的 Subscription，但必须属于该 Tenant。模板从 Cluster Resource ID 提取 AKS Subscription ID，并复用现有 Terraform 外部资源模式，在目标 Subscription 上执行 AKS 读取和角色分配。部署身份必须同时具备 Foundry Subscription 的资源创建权限和 AKS Subscription 的读取及角色分配权限；跨 Tenant AKS 明确不支持。直接使用 Terraform CLI 时也必须提供具体 Tenant ID。

### 3.4 默认支撑资源与 RBAC

MVP 创建：

- 一个 StorageV2 Hot Storage Account；
- 一个 Hosting Management User-Assigned Identity；
- 一个 Workload User-Assigned Identity。

Storage 保持 Bicep 默认安全属性：禁 HNS、禁共享密钥、禁匿名 Blob、仅 HTTPS、最低 TLS 1.2；不支持 ZRS 的区域使用 `Standard_LRS`，其他区域使用 `Standard_ZRS`。

模板创建以下角色分配：

- Hosting Identity 对 AKS 的 Reader；
- Hosting Identity 对 AKS 的 Kubernetes Extension Contributor；
- Hosting Identity 对 Workload Identity 的联邦凭证管理角色；
- Workload Identity 对 Storage 的 Storage Blob Data Contributor。

每项角色分配必须在目标资源所在 Subscription 执行：AKS 角色位于 AKS Subscription，Federation 和 Storage 角色位于对应 Identity 或 Storage 所在 Subscription。Federation 内置角色按名称在目标 Subscription 解析，不假设固定 GUID；其他已知内置角色使用对应目标 Subscription 的 Role Definition ID。具体 Terraform data source 和 Provider alias 组织由实现阶段决定。

角色分配使用稳定名称并由 tfstate 管理。MVP 不扫描并动态跳过已有角色；若客户在模板外预建同一分配，应使用 `terraform import` 接管或删除冲突分配后重试。MVP 创建的 Storage 和 Identity 位于 Foundry Subscription；客户自带 Storage/Identity 及其跨 Subscription 授权留给 Follow-up。

### 3.5 BYO AKS Account、Project 与模型

Terraform 使用 `azapi_resource` 创建带 `ManagedCluster` Hosting Configuration 的 AIServices Account，并引用：

- 外部 AKS Cluster ID；
- 模板创建的 Storage Account；
- Hosting Management Identity；
- Workload Identity。

Project 和模型部署必须指向 BYO AKS Account。

资源顺序与 Bicep 保持一致：默认支撑资源和角色分配完成后创建 Account，同一 Account 下的模型部署通过 AzAPI `locks` 串行化，全部模型完成后再创建 Project；源码容器场景的 Registry Connection 在 Project 和 Kubelet Pull Role 完成后创建。

通过资源引用和必要的 `depends_on` 表达上述正向依赖，Terraform 自动按反向依赖销毁。外部 AKS 仅作为读取目标和角色分配作用域，不声明为受管资源。

MVP 不预设 Account 的错误重试规则。只有真实 Azure 验证确认存在 RBAC 传播瞬态失败时，才增加窄匹配、有界的 AzAPI `retry`；确定性权限或配置错误不得重试。

### 3.6 公共网络 AKS 前置检查

通过只读 Terraform data source 读取 AKS Cluster 与 Agent Pools，并使用 Terraform `precondition` 严格对齐当前 BYO AKS Bicep/Go 的公共网络前置条件：

1. AKS `sku.name` 为 `Base`，不额外限制 Pricing Tier；
2. Kubernetes 版本不低于 1.31；
3. `networkPlugin == azure`，且使用 Overlay，或 Cluster 的每个 `agentPoolProfile` 都具有非空 `podSubnetID`；
4. 使用支持的 Azure、Calico 或 Cilium Network Policy；
5. 集群使用 Managed Identity，Kubelet Object ID 非空；
6. OIDC Issuer 已启用且 URL 非空；
7. Workload Identity 已启用；
8. 存在 System Pool；
9. 至少一个 User Pool 同时满足：使用 AzureLinux/AzureLinux3、`KataVmIsolation`、节点数不少于 1、节点镜像不低于 `AKSAzureLinux-V3katagen2-202608.14.0`，且具有 `agents.ai.azure.com/sandbox-node=true` 标签；不同 Pool 的条件不能组合判定通过。

检查基于 ARM 控制面，不增加当前 BYO AKS 契约之外的 `provisioningState`、`powerState` 或 Kubernetes 节点内部 Ready 要求。Private Network 专用的 VMSS 网卡遍历不实现。每项规则均需包含通过和失败测试，并与现有 Bicep/Go 校验保持一致。

### 3.7 Agent 部署形式与 ACR

- 预构建镜像且启用 `docker.imagePassthrough: true`：不创建 ACR。公开镜像可直接使用；私有镜像沿用 Agent Deploy 层已有的 `registryConnectionId`，引用 Foundry Project 中已有或由 `azure.ai.connection` sibling 创建的 Connection。
- 源码容器构建：保留现有 `docker.remoteBuild: true` 远程构建和 `docker.remoteBuild: false` 本地构建行为，二者复用同一套 Terraform 基础设施。模板新建独立 Premium ACR，并将拉取角色授予 AKS Kubelet Identity，而不是 Project Identity。

模板新建 ACR 的 Project Connection 仍使用 Project Principal ID 作为 `credentials.clientId`，使 Foundry 可以解析该 Connection。对于私有预构建镜像，Terraform 不创建或修改外部 Registry、不自动授予 Kubelet 权限，也不验证 Registry 到 AKS 的网络连通性；客户必须提前满足这些条件。

MVP 不允许通过 `AZURE_CONTAINER_REGISTRY_RESOURCE_ID` 或 `--acr-resource-id` 为源码构建选择外部 ACR。该限制不适用于预构建镜像的 `registryConnectionId`。

MVP 不承诺 `codeConfiguration` / ZIP Code；命中时必须在写文件前明确拒绝，并指向 Follow-up 的产品确认与验证状态。

### 3.8 Monitoring

复用普通 Foundry Terraform 已有的 Monitoring 合成和文件生成逻辑，不增加 BYO AKS 专用监控资源。MVP 支持默认创建、显式关闭和连接已有 Application Insights 三种模式，保证 BYO AKS 只改变 Account Hosting，而不改变 Monitoring 契约。

BYO Writer 复用 helper 生成的 Monitoring 文件和变量，但始终保留 BYO 专用 `provider.tf`；不使用 helper 返回的普通 `provider.tf` 覆盖 BYO 的 Terraform/AzAPI 版本要求或跨 Subscription Provider 配置。

### 3.9 Outputs 与部署契约

复用普通 Foundry Terraform 的完整标准 outputs：

- `AZURE_RESOURCE_GROUP`
- `AZURE_FOUNDRY_RESOURCE_GROUP`
- `AZURE_AI_PROJECT_ID`
- `AZURE_AI_ACCOUNT_NAME`
- `AZURE_AI_PROJECT_NAME`
- `AZURE_OPENAI_ENDPOINT`
- `FOUNDRY_PROJECT_ENDPOINT`

源码容器构建时还输出：

- `AZURE_CONTAINER_REGISTRY_ENDPOINT`
- `AZURE_CONTAINER_REGISTRY_RESOURCE_ID`
- `AZURE_AI_PROJECT_ACR_CONNECTION_NAME`

私有预构建镜像使用外部 `registryConnectionId` 时不输出 ACR 环境变量，因为 Terraform 不管理该 Registry。这些 outputs 由 azd Core Terraform Provider 在 `provision` 成功后写入 azd 环境。MVP 不修改 `doctor` / `nextstep` 的通用 `.tf` output 发现逻辑；首次 provision 前出现的手工变量提示属于已知 UX 限制，不阻塞置备。

### 3.10 Preview 门禁

`AZD_ALPHA_ENABLE_AGENTS_BYO_AKS=true` 只从当前进程环境读取；`azd env set` 和 service `env:` 不启用该开关，CI 必须显式设置。

- Agents 扩展在 BYO AKS Terraform 导出写文件前执行门禁；
- Projects 扩展在 `preprovision` 中执行 `azd provision` / `azd up` 的硬门禁；
- Projects 扩展注册 `ValidationCheckTypeProvision` 只读检查，覆盖 `azd provision --preview` 并在普通 provision 前提前报告。

导出门禁在用户请求 `--infra=terraform` 且合成结果 `Result.Hosting != nil` 时生效。Provision / Preview 门禁只在 Terraform Provider、有效 `agentHosting` 和 `terraform-byo-aks-v1` 模板标记同时存在时生效。上述检查不改变 Bicep、`microsoft.foundry` 或普通 Terraform 的现有门禁路径，不解析 Terraform、不访问 Azure、不修改文件。

`azd deploy` 和 `azd down` 不要求该开关，确保已部署 Agent 可更新且资源可清理。用户直接运行标准 `terraform plan/apply/destroy` 时不经过扩展门禁；生成的 Terraform 模块仍必须能够独立运行。

---

## 4. Follow-up Enhancements

以下增强在 MVP 稳定后按产品需求实现，不阻塞 MVP 发布。

### 4.1 `codeConfiguration` / ZIP Code

通用 Agent schema、打包和部署路径已经实现 `codeConfiguration`，但当前仓库缺少 BYO AKS Account 上的真实端到端部署证据。将其纳入正式支持前需要：

- 产品侧确认 BYO AKS Hosting Configuration 支持 Code/ZIP 运行时；
- 使用 BYO AKS Terraform 创建的 Project 完成 package、deploy、invoke 真实验证；
- 确认该模式不需要 ACR 或其他未声明的支撑资源；
- 验证失败和回退行为不影响源码容器主路径。

### 4.2 客户自带支撑资源

目标是对齐当前 Bicep 支持的三个可选输入：

- `storageAccountResourceId`
- `hostingManagementIdentityResourceId`
- `workloadIdentityResourceId`

三项可独立组合；引用的资源不由 Terraform 创建或修改。实现时必须验证资源 ID、类型、状态和必要安全属性，在目标资源作用域创建所需 Role Assignment，并支持同 Tenant 跨 Subscription。已有角色通过 `terraform import` 或显式所有权配置处理，不根据实时查询动态改变资源数量。具体变量 schema、data source、Provider alias 和静态开关设计在 Follow-up 实现时确定。

---

## 5. 验收场景

### 5.1 非 BYO AKS 回归隔离

- 普通 Terraform 导出的文件列表和每个文件内容与变更前完全相同；
- Bicep、`microsoft.foundry` 和 Existing Project 行为不变；
- 非 BYO AKS 项目不增加生命周期错误、Azure 读取或遥测；
- 普通 Terraform 的 ACR、Monitoring、`init`、`adopt`、`project add`、`doctor` 和 `nextstep` 行为不变。

### 5.2 Preview 门禁

- 未设置开关时，导出和 Provision 硬门禁明确报告 `feature_not_enabled` 与需要设置的环境变量；Preview 返回错误级别 Validation 结果并阻止 Terraform Plan；
- 导出门禁不修改 `azure.yaml` 或创建 `infra/`；运行时门禁不修改已有基础设施文件、不运行 Terraform、不调用 Azure 写 API；
- 开关不影响非 BYO AKS 项目。

### 5.3 公共网络导出

- 单层 Greenfield 项目成功导出 BYO AKS 专用 Terraform；
- 导出目录包含 `terraform-byo-aks-v1` 模板标记；
- `main.tfvars.json` 包含 `agent_hosting.cluster_resource_id`；
- Account、Project、Models、Storage、Identities 和 RBAC 图完整；
- 标准 outputs 与普通 Foundry Terraform 保持一致；
- 未生成任何 Private Network 资源。

### 5.4 Agent 部署形式

- 本地和远程源码容器构建均使用同一套独立 Premium ACR、Project Connection 和 Kubelet Pull Role；
- Project Identity 不获得 BYO AKS ACR Pull Role；
- 公开预构建镜像不生成 ACR；
- 私有预构建镜像保留标准 `registryConnectionId` 路径，并验证 Terraform 不创建或修改其外部 Registry；
- `codeConfiguration` / ZIP Code 和源码构建外部 ACR 选择在 MVP 中被明确拒绝。

### 5.5 Monitoring 与 ACR 组合

- 默认 Monitoring、显式关闭 Monitoring 和复用已有 Application Insights 均生成正确文件与变量；
- 默认/关闭 Monitoring 分别覆盖无 ACR 和模板新建 ACR 场景；
- 模板新建 ACR 时生成完整 ACR outputs，无 ACR 或私有预构建镜像场景不生成 ACR outputs；
- BYO 专用 `provider.tf` 不被 Monitoring helper 的普通 Provider 文件覆盖。

### 5.6 集群预检

- 每项公共网络 AKS 前置要求均有通过和失败用例；
- K8s 与 Kata 镜像版本使用数值比较，而非字符串字典序；
- 检查失败指向 `https://aka.ms/byo-aks-onboarding-prerequisites`；
- 不执行私网 VMSS 网卡遍历。

### 5.7 Terraform 生命周期

- `terraform validate` 和离线 `tftest.hcl` 通过；
- 真实 Azure 首次 `apply` 成功；
- 紧接的第二次 `plan` 为零变更；
- `destroy` 清理模板受管资源，但外部 AKS 保持不变；
- AKS 与 Foundry 目标 Resource Group 的完整作用域相同时在导出或 plan 前失败；
- MVP 使用新建的专用 Foundry Resource Group，不复用或导入已有 Resource Group；
- 同 Tenant 跨 Subscription AKS 的读取和角色分配成功，跨 Tenant 输入明确失败；
- 中途失败后可安全重试。

### 5.8 MVP 明确拒绝的输入

- `network:`；
- `endpoint:` Existing Project；
- 已有 Terraform 文件、普通 Terraform state 或需要迁移的普通 Foundry Account；
- `provider: terraform` 与 `agentHosting` 同时存在，但目录缺少 `terraform-byo-aks-v1` 模板标记；
- 其他 `infra.layers`；
- AKS 与 Foundry 目标 Resource Group 的完整作用域相同；
- 跨 Tenant AKS；
- `codeConfiguration` / ZIP Code；
- 源码构建使用 `AZURE_CONTAINER_REGISTRY_RESOURCE_ID` 或 `--acr-resource-id` 选择外部 ACR；
- MVP 中非空的 Storage / Identity 资源 ID。

YAML 和本地配置中的不支持项必须在导出写文件前拒绝。Tenant、AKS 和 Agent Pool 等云端事实可以通过 Terraform Plan 执行只读查询，但必须在 Azure 写操作前失败。所有拒绝均需提供可执行的替代建议。

---

## 6. Preview 期间与转正前工作

### 6.1 MVP 发布前真实 Azure 验证

- Terraform `apply` 成功，紧接的第二次 `plan` 为零变更；
- 源码容器 package、publish、deploy 和 invoke 成功；
- 至少验证一次同 Tenant 跨 Subscription AKS 的读取和角色分配；
- `destroy` 成功并确认外部 AKS 保留。

### 6.2 单元与离线 Terraform 验证

- Monitoring 默认创建、显式关闭和复用已有 Application Insights；
- 无 ACR 与模板新建 ACR；
- 公开和私有预构建镜像配置；
- 所有明确拒绝场景；
- 普通 Terraform 导出文件列表和内容保持不变。

### 6.3 Preview 转正前

- 在 Projects `preprovision` 的 BYO AKS Terraform 分支复用现有 `agent.hosting.selected=byo_aks` 事件。该事件表示用户选择并开始尝试 Provision，不表示部署成功；Preview 和普通 Terraform 不上报，也不增加 ARM 查询。
- 至少补充一个预构建镜像真实 Azure 场景。
- 记录不支持场景和错误信息，确认文档、CLI 输出与实际行为一致。
- 根据 Preview 反馈评估各 Follow-up Enhancement；没有明确需求时可以保持不实现。

---

## 7. 独立 Core 事项

以下通用 Terraform/Core 事项不是 MVP 依赖，也不是 Follow-up 承诺；如需改进，应通过独立 Issue/PR 处理，不夹带在本计划的功能 PR 中：

- Terraform layer 自动依赖分析；
- `TerraformProvider.State()` 收集 `azapi` 资源；
- `azd auth login` 与 Terraform Provider 认证体验；
- `azd pipeline config` 的 Terraform 版本和扩展预览变量透传。

用户文档需记录当前 Core Terraform 不处理 `azd down --purge`：正常 `destroy` 不受影响；同名软删除资源阻止重建时，用户需手工 purge 或更换资源命名 salt。
