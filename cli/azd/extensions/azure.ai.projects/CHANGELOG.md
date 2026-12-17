# Release History

<!-- cspell:ignore kseager -->

## 1.1.4 (2026-12-17)

### Bugs Fixed

- [[#11176]](https://github.com/Azure/azure-dev/pull/11176) Fix BYO AKS deployment previews to skip reading the previous Foundry project identity when the last successful deployment recorded a project and no container registry state requires recovery. Thanks @jessiezhu-m for the contribution!
- [[#11048]](https://github.com/Azure/azure-dev/pull/11048) Fix BYO AKS provisioning and previews to detect locally resolvable `agentHostingConfigurations` from compiled custom Bicep templates when `agentHosting.enabled` is false or undeclared, enforce the `agents.byo_aks` preview gate before authentication, and reject unsupported provider-managed container registry routing in fallback BYO mode. Thanks @jessiezhu-m for the contribution!

### Other Changes

- [[#11181]](https://github.com/Azure/azure-dev/pull/11181) Update Go to v1.27.5, which honors `SSL_CERT_FILE` and `SSL_CERT_DIR` instead of the OS certificate store on Windows and macOS when set.

## 1.1.3 (2026-12-10)

### Bugs Fixed

- [[#11050]](https://github.com/Azure/azure-dev/pull/11050) Fix BYO AKS preflight account selection to honor `AZURE_AI_ACCOUNT_NAME`, isolate account matching from unresolved or conditional module outputs, and require a proven workload identity scope before resolving `federatedIdentityRoleDefinitionId`. Thanks @jessiezhu-m for the contribution!

## 1.1.2 (2026-12-03)

### Bugs Fixed

- [[#11037]](https://github.com/Azure/azure-dev/pull/11037) Fix `azd down` for BYO AKS Foundry accounts to delete Foundry projects and accounts before removing their same-group hosting identity, save recovery state for retries, and prompt before provisioning when unfinished cleanup state remains. Thanks @yiliuTo for the contribution!
- [[#11049]](https://github.com/Azure/azure-dev/pull/11049) Fix BYO AKS automatic `hostingPrincipalId` and `workloadPrincipalId` binding detection to derive requirements from the compiled ARM deployment plan. Thanks @jessiezhu-m for the contribution!
- [[#11036]](https://github.com/Azure/azure-dev/pull/11036) Fix provisioning to reject `agentHosting` when the on-disk Bicep template does not declare an `agentHosting` parameter instead of silently dropping it. Thanks @jessiezhu-m for the contribution!
- [[#10977]](https://github.com/Azure/azure-dev/pull/10977) Fix `predeploy` so `azd deploy` no longer prompts for or seeds `AI_PROJECT_DEPLOYMENTS` and `AZURE_AI_MODEL_DEPLOYMENT_NAME` before provisioning.

### Other Changes

- [[#10974]](https://github.com/Azure/azure-dev/pull/10974) Add usage telemetry for BYO AKS hosting selection during Foundry provisioning without recording resource IDs or cluster metadata.
- [[#10998]](https://github.com/Azure/azure-dev/pull/10998) Remove verbose BYO AKS preflight reports in favor of concise grouped prerequisite failures, preserve full error details across host serialization, and redact credentials from BYO error URLs. Thanks @yiliuTo for the contribution!

## 1.1.1 (2026-11-17)

### Bugs Fixed

- [[#10915]](https://github.com/Azure/azure-dev/pull/10915) Fix Bicep infrastructure exports to omit AKS-only resources and parameters when AKS hosting is not configured. Thanks @yiliuTo for the contribution!

### Other Changes

- [[#10971]](https://github.com/Azure/azure-dev/pull/10971) Raise the default model deployment capacity from 10 to 250, limited by SKU bounds and available quota.

## 1.1.0 (2026-11-12)

### Features Added

- [[#10743]](https://github.com/Azure/azure-dev/pull/10743) Provision workspace-backed Application Insights and a project `AppInsights` connection by default for new Foundry projects, and support connecting an existing Application Insights component via `monitoring.applicationInsightsResourceId`. Thanks @kseager for the contribution!
- [[#10819]](https://github.com/Azure/azure-dev/pull/10819) Add private Application Insights monitoring through Azure Monitor Private Link Scopes for customer-VNet and managed-VNet Foundry projects. Thanks @kseager for the contribution!
- [[#10902]](https://github.com/Azure/azure-dev/pull/10902) Add Azure Policy preflight checks and Foundry Govern remediation links for model deployments during `azd ai project deployment add`, `azd ai project add`, and `azd provision`.

### Bugs Fixed

- [[#10887]](https://github.com/Azure/azure-dev/pull/10887) Fix Foundry project and Azure OpenAI endpoint resolution for accounts with custom subdomains across project adoption, model deployment authoring, provisioning, and teardown.

## 1.0.0 (2026-11-05)

### Breaking Changes

- [[#10792]](https://github.com/Azure/azure-dev/pull/10792) Align registry provisioning with source-build behavior: a bare `image` no longer suppresses registry creation, so use `docker.imagePassthrough: true` or the supported `AZD_AGENT_SKIP_ACR=true` setting with a nonempty image for prebuilt deployment.

### Bugs Fixed

- [[#10844]](https://github.com/Azure/azure-dev/pull/10844) Fix `azd down` rejecting azd-created container registries when deployment history also contains read operations.

### Other Changes

- [[#10836]](https://github.com/Azure/azure-dev/pull/10836) Remove Preview labels from command help and extension descriptions.

## 1.0.0-beta.16 (2026-10-29)

### Bugs Fixed

- [[#10713]](https://github.com/Azure/azure-dev/pull/10713) Fix Foundry project replacement reusing model deployment settings from the previous project.

## 1.0.0-beta.15 (2026-10-23)

### Bugs Fixed

- [[#10563]](https://github.com/Azure/azure-dev/pull/10563) Fix template adoption to offer existing deployments and catalog models for every declared deployment while preserving per-environment selections without rewriting `azure.yaml`.
- [[#10502]](https://github.com/Azure/azure-dev/pull/10502) Fix Foundry provisioning to honor per-environment `AI_PROJECT_DEPLOYMENTS` settings, prompt for model deployments in a new environment, and preserve YAML defaults in no-prompt mode.
- [[#10502]](https://github.com/Azure/azure-dev/pull/10502) Fix `azd ai project deployment add` to persist the complete deployment list in the active environment and preserve other deployments when replacing an entry.

### Other Changes

- [[#10571]](https://github.com/Azure/azure-dev/pull/10571) Update the minimum supported azd version to `1.37.0`.

## 1.0.0-beta.14 (2026-10-15)

### Breaking Changes

- [[#9878]](https://github.com/Azure/azure-dev/pull/9878) Require azd `>=1.36.0` for Foundry pipeline configuration support.
- [[#10395]](https://github.com/Azure/azure-dev/pull/10395) Remove generated developer-role assignments and `principalId`/`principalType` parameters from Foundry provisioning; custom templates requiring those parameters must supply their own values.

### Features Added

- [[#9878]](https://github.com/Azure/azure-dev/pull/9878) Add Foundry provisioning inputs for `azd pipeline config` so generated pipelines retain project, subscription, resource group, and location context.
- [[#10366]](https://github.com/Azure/azure-dev/pull/10366) Add an explicit deployment no-op result for Project services in `azd deploy --preview` without an unsupported-provider warning. Thanks @Siglud for the contribution!

### Bugs Fixed

- [[#10395]](https://github.com/Azure/azure-dev/pull/10395) Fix Foundry provisioning failing for contributors without permission to assign developer roles while preserving project-identity container registry access.
- [[#10393]](https://github.com/Azure/azure-dev/pull/10393) Fix Linux amd64 binaries requiring the build agent's GLIBC version so the extension can start on Debian Bullseye.

## 1.0.0-beta.13 (2026-09-30)

### Breaking Changes

- [[#10218]](https://github.com/Azure/azure-dev/pull/10218) Require azd `>=1.34.2` for host-based Foundry principal resolution.

### Bugs Fixed

- [[#10218]](https://github.com/Azure/azure-dev/pull/10218) Fix Foundry provisioning principal resolution for guest users and service principals by using the azd host account API.

### Other Changes

- [[#10104]](https://github.com/Azure/azure-dev/pull/10104) Improve `azd ai project` help formatting, examples, and configuration and environment guidance. Thanks @Siglud for the contribution!

## 1.0.0-beta.12 (2026-09-24)

### Features Added

- [[#10030]](https://github.com/Azure/azure-dev/pull/10030) Add project and model deployment reconciliation so the Agents extension can delegate ownership of `azure.ai.project` authoring.

### Bugs Fixed

- [[#10008]](https://github.com/Azure/azure-dev/pull/10008) Fix cross-tenant Foundry provisioning to grant the deploying identity access to the target project.

### Other Changes

- [[#10114]](https://github.com/Azure/azure-dev/pull/10114) Update gRPC to v1.83.2 to address the GHSA-2v4p-qf9q-27wj security advisory.
- [[#10128]](https://github.com/Azure/azure-dev/pull/10128) Update OpenTelemetry Go to v1.45.0 to address the GHSA-8wmf-6v46-5gfg security advisory.

## 1.0.0-beta.11 (2026-09-17)

### Breaking Changes

- [[#9997]](https://github.com/Azure/azure-dev/pull/9997) Stop provisioning generic Foundry Connections through Project infrastructure and delegate their deployment to the `azure.ai.connections` extension. Thanks @JerryYangKai for the contribution!

## 1.0.0-beta.10 (2026-09-10)

### Features Added

- [[#9559]](https://github.com/Azure/azure-dev/pull/9559) Add `azd ai project add` and project-aware deployment authoring for new, adopted, and endpoint-only Foundry projects.

### Bugs Fixed

- [[#9805]](https://github.com/Azure/azure-dev/pull/9805) Fix existing Foundry project endpoints that use environment references during provisioning, infrastructure ejection, and resource group location checks.

## 1.0.0-beta.9 (2026-09-04)

### Features Added

- [[#9735]](https://github.com/Azure/azure-dev/pull/9735) Update Foundry project synthesis to support extension-owned Connection definitions and deployment. Thanks @JerryYangKai for the contribution!

### Bugs Fixed

- [[#9720]](https://github.com/Azure/azure-dev/pull/9720) Make Foundry provisioning prompts deterministic in no-prompt mode.
- [[#9678]](https://github.com/Azure/azure-dev/pull/9678) Honor `condition` on Foundry connection services before provisioning.
- [[#9741]](https://github.com/Azure/azure-dev/pull/9741) Preserve connection audience and connector name during Foundry project synthesis.
- [[#9729]](https://github.com/Azure/azure-dev/pull/9729) Provide resource-specific quota guidance only for Cognitive Services errors, with generic guidance otherwise.

### Other Changes

- [[#9825]](https://github.com/Azure/azure-dev/pull/9825) Update gRPC to v1.83.1 to address the GHSA-vp52-pcj8-j9qc security advisory.

## 1.0.0-beta.8 (2026-08-27)

### Features Added

- [[#9683]](https://github.com/Azure/azure-dev/pull/9683) Add editable Bicep and Terraform infrastructure ejection for existing Foundry projects while preserving ownership of existing resources.

## 1.0.0-beta.7 (2026-08-24)

### Other Changes

- [[#9580]](https://github.com/Azure/azure-dev/pull/9580) Update the azd extension SDK dependency to v1.31.0 for extension telemetry compatibility.

## 1.0.0-beta.6 (2026-08-13)

### Features Added

- [[#9457]](https://github.com/Azure/azure-dev/pull/9457) Support Foundry provisioning as an isolated infrastructure layer with layer paths, virtual outputs, ownership tracking, repeat provisioning, and teardown behavior.

## 1.0.0-beta.5 (2026-08-06)

### Features Added

- [[#9079]](https://github.com/Azure/azure-dev/pull/9079) Add service-scoped environment support to Foundry project provisioning while preserving raw templates and project-wide fallback behavior.

### Bugs Fixed

- [[#9326]](https://github.com/Azure/azure-dev/pull/9326) Publish Foundry dependency readiness state so agent deployments can fail early with actionable guidance when resources are not ready.
- [[#9367]](https://github.com/Azure/azure-dev/pull/9367) Fix Foundry project synthesis so network environment references use shared defaults, escaping, and unresolved-variable validation.

## 1.0.0-beta.4 (2026-07-30)

### Bugs Fixed

- [[#9292]](https://github.com/Azure/azure-dev/pull/9292) Fix Foundry ARM deployment names exceeding ARM's 64-character limit when long azd environment names are used. Long environment-name segments are now truncated while retaining deterministic environment and project-path hashes for uniqueness.

## 1.0.0-beta.3 (2026-07-23)

### Features Added

- [[#9133]](https://github.com/Azure/azure-dev/pull/9133) The `azure.ai.projects` extension now owns Foundry project provisioning through the `microsoft.foundry` provider, including updating deployments and connections on existing projects (set `AZURE_AI_PROJECT_ID` to the project ARM resource ID), using the customer VNet region for private endpoints, and blocking automatic Azure Container Registry creation for private-network projects. Release it together with `azure.ai.agents`, since mixing versions can cause both extensions to register the same provider.

### Bugs Fixed

- [[#9149]](https://github.com/Azure/azure-dev/pull/9149) Fix Foundry project synthesis and provisioning not consistently resolving configuration declared inline in `azure.yaml`, via the deprecated `config:` block, or through local `$ref` files.

## 1.0.0-beta.2 (2026-07-09)

### Other Changes

- [[#9027]](https://github.com/Azure/azure-dev/pull/9027) Bump `golang.org/x/crypto` to v0.53.0 (and transitively `golang.org/x/net` to v0.55.0) to address security advisories.

## 1.0.0-beta.1 (2026-06-30)

### Features Added

- [[#8818]](https://github.com/Azure/azure-dev/pull/8818) The `azure.ai.projects` extension now registers the `azure.ai.project` service-target host so `azd deploy`/`azd up` can walk the Foundry project service in `azure.yaml`. The project and its model deployments are provisioned by the built-in `microsoft.foundry` Bicep provider, so the deploy step is a no-op that owns the host.
- [[#8890]](https://github.com/Azure/azure-dev/pull/8890) Bump `requiredAzdVersion` to `>=1.27.0`.
- [[#8651]](https://github.com/Azure/azure-dev/pull/8651) Update Go to 1.26.4 and bump golang.org/x/crypto and golang.org/x/net. Thanks @hemarina for the contribution!

## 0.1.0-preview (2026-05-28)

Initial preview release of the Foundry Projects extension.

### Features Added

- Added `azd ai project set <endpoint>` to persist a default Foundry project endpoint to the azd global config (`~/.azd/config.json`). Other AI extensions resolve this endpoint when no azd environment variable or explicit flag is available.
- Added `azd ai project show` to display the currently resolved Foundry project endpoint and the source that provided it, for easy debugging.
- Added `azd ai project unset` to clear the persisted Foundry project endpoint from global config (idempotent — safe to run when no endpoint is set).
- Endpoint resolution uses a 5-level cascade: explicit `--project-endpoint` flag → active azd environment's `FOUNDRY_PROJECT_ENDPOINT` → global config (`extensions.ai-projects.context.endpoint`) → host `FOUNDRY_PROJECT_ENDPOINT` environment variable → actionable structured error.
- One-time auto-migration from the legacy `extensions.ai-agents.project.context` key (written by the removed `azd ai agent project set` command) into the new `extensions.ai-projects.context` key.
- All commands support `--output table` (default) and `--output json` for machine-readable output.