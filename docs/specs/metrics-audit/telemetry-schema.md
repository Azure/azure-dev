# Telemetry Schema Reference

This document is the authoritative reference for all telemetry events, fields, classifications,
and data pipeline details in the Azure Developer CLI (`azd`).

For contributor steps and approval coverage, use the [privacy review checklist](privacy-review-checklist.md).

This page is the contributor reference and source of truth for event and field definitions. The
[telemetry data reference](../../reference/telemetry-data.md) is the consumer reference: it explains how emitted data
appears in Application Insights, feature-to-telemetry mappings, and analysis nuances. Where the two pages overlap,
this page is authoritative. When you add or change an event or field, update this page first, then update the data
reference so both pages stay in sync.

## Events

Events are defined in `cli/azd/internal/tracing/events/events.go`. Each event is emitted as an
OpenTelemetry span name or event name.

| Constant | Value | Description |
|----------|-------|-------------|
| `CommandEventPrefix` | `cmd.` | Prefix for all command events (via `GetCommandEventName`) |
| `VsRpcEventPrefix` | `vsrpc.` | Prefix for VS Code JSON-RPC events |
| `McpEventPrefix` | `mcp.` | Prefix for MCP tool invocation events |
| `PackBuildEvent` | `tools.pack.build` | Cloud Native Buildpacks build event |
| `AgentTroubleshootEvent` | `agent.troubleshoot` | Agent troubleshooting event |
| `ExtensionRunEvent` | `ext.run` | Extension execution event |
| `ExtensionInstallEvent` | `ext.install` | Extension install/upgrade event |
| `ExtensionUpdateEvent` | `ext.update` | Single extension update attempt |
| `ExtensionUninstallEvent` | `ext.uninstall` | Single extension uninstall attempt, by name or as a no-longer-required dependency |
| `ExtensionPromoteEvent` | `ext.promote` | Extension registry promotion (e.g., dev → main) |
| `ExtensionUsageEvent` | `ext.usage` | One usage event reported by an extension through the telemetry service |
| `CopilotInitializeEvent` | `copilot.initialize` | Copilot initialization event |
| `CopilotSessionEvent` | `copilot.session` | Copilot session lifecycle event |
| `ProvisionValidationEvent` | `validation.provision` | Local provision validation outcome |
| `HooksExecEvent` | `hooks.exec` | Lifecycle hook execution |
| `AksPostprovisionSkipEvent` | `aks.postprovision.skip` | AKS postprovision hook skipped (cluster not yet available) |
| `ArmDeploySubscriptionEvent` | `arm.deploy.subscription` | ARM subscription-scope deploy |
| `ArmDeployResourceGroupEvent` | `arm.deploy.resourcegroup` | ARM resource-group-scope deploy |
| `ArmStackDeploySubscriptionEvent` | `arm.stack.deploy.subscription` | Deployment stack at subscription scope |
| `ArmStackDeployResourceGroupEvent` | `arm.stack.deploy.resourcegroup` | Deployment stack at resource-group scope |
| `ArmWhatIfSubscriptionEvent` | `arm.whatif.subscription` | What-if preview at subscription scope |
| `ArmWhatIfResourceGroupEvent` | `arm.whatif.resourcegroup` | What-if preview at resource-group scope |
| `ArmValidateSubscriptionEvent` | `arm.validate.subscription` | Template validation at subscription scope |
| `ArmValidateResourceGroupEvent` | `arm.validate.resourcegroup` | Template validation at resource-group scope |
| `DeployAppServiceZipEvent` | `deploy.appservice.zip` | App Service zip-deploy attempt |
| `ContainerCredentialsEvent` | `container.credentials` | Container registry credential lookup |
| `ContainerPublishEvent` | `container.publish` | Container image publish (push) |
| `ContainerRemoteBuildEvent` | `container.remotebuild` | Azure-side remote container build |
| `ExeGraphRunEvent` | `exegraph.run` | Root span for executing an entire graph |
| `ExeGraphStepEvent` | `exegraph.step` | Single step execution within the graph |
| `AspireUnsupportedAppHostEvent` | `aspire.apphost.unsupported` | Detected an unsupported Aspire polyglot (non-C#) AppHost during app detection |

## Fields

Core fields are defined in `cli/azd/internal/tracing/fields/fields.go`. Each field has classification
and purpose metadata used by the data pipeline. First-party extension `ext.*` usage fields are declared in
`cli/azd/extensions/telemetry/fields.go` (not in the core fields directory) and are documented under
[Extension-contributed usage attributes](#extension-contributed-usage-attributes).

### Application-Level (Resource Attributes)

These are set once at process startup via `resource.New()` and attached to every span.
At export time, azd replaces the provider resource with this canonical resource. This is required because the
OpenTelemetry Go SDK reads `OTEL_RESOURCE_ATTRIBUTES` and `OTEL_SERVICE_NAME` while configuring the provider.
Environment-provided resource fields, including `service.instance.id`, are not included in resources exported to the
Application Insights queue, `--trace-log-file`, or `--trace-log-url`. Span attributes are unchanged by this policy.

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Service name | `service.name` | SystemMetadata | PerformanceAndHealth | Always `"azd"` |
| Service version | `service.version` | SystemMetadata | FeatureInsight | Build version string |
| OS type | `os.type` | SystemMetadata | FeatureInsight | e.g. `linux`, `windows`, `darwin` |
| OS version | `os.version` | SystemMetadata | PerformanceAndHealth | Kernel / build version |
| Host architecture | `host.arch` | SystemMetadata | PerformanceAndHealth | e.g. `amd64`, `arm64` |
| Runtime version | `process.runtime.version` | SystemMetadata | PerformanceAndHealth | Go version |
| Machine ID | `machine.id` | EndUserPseudonymizedInformation | BusinessInsight | Cached MAC address hash, or a cached random UUID when no valid MAC address is available |
| Dev Device ID | `machine.devdeviceid` | EndUserPseudonymizedInformation | BusinessInsight | SQM User ID |
| Execution environment | `execution.environment` | SystemMetadata | BusinessInsight | Bounded execution-context value; see allowed values below |
| Installer | `service.installer` | SystemMetadata | FeatureInsight | How azd was installed |

The canonical resource also includes the OpenTelemetry SDK's standard metadata. These keys are SDK-managed rather
than azd `fields.AttributeKey` declarations. Their classification and purpose below reflect reviewed telemetry
metadata rather than declarations in the azd source:

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| SDK name | `telemetry.sdk.name` | SystemMetadata | PerformanceAndHealth | Always `opentelemetry` |
| SDK language | `telemetry.sdk.language` | SystemMetadata | PerformanceAndHealth | Always `go` |
| SDK version | `telemetry.sdk.version` | SystemMetadata | PerformanceAndHealth | OpenTelemetry Go SDK version |

#### Execution environment allowed values

`execution.environment` contains one base environment and may include semicolon-separated modifiers:

- Local and hosted environments: `Desktop`, `Visual Studio`, `Visual Studio Code`,
  `VS Code Azure GitHub Copilot`, `Azure CloudShell`, `GitHub Codespaces`.
- AI coding agents: `Antigravity`, `Claude Code`, `Claude Code Desktop`, `Claude Code VSCode`, `Codex`,
  `Codex Desktop`, `Cursor`, `GitHub Copilot CLI`, `GitHub Copilot App`, `GitHub Copilot VSCode`,
  `GitHub Copilot Cloud Agent`, `Gemini`, `OpenCode`, `Pi`.
- CI environments: `UnknownCI`, `Azure Pipelines`, `GitHub Actions`, `AppVeyor`, `Bamboo`,
  `BitBucket Pipelines`, `Travis CI`, `Circle CI`, `GitLab CI`, `Jenkins`, `AWS CodeBuild`,
  `TeamCity`, `JetBrains Space`.
- Optional modifiers: `Azure App Spaces Portal`, `Microsoft Foundry Skill`, `agency` (in this order).

`agency` indicates a non-empty `AGENCY_SESSION_ID` environment variable. It is additive to the primary environment, including Copilot attribution, and does not depend on agent detection being enabled. Only the fixed enum value is emitted; the session ID is not emitted or hashed. The existing `SystemMetadata` classification and `BusinessInsight` purpose are unchanged.

### Experimentation

| Field | OTel Key | Classification | Purpose |
|-------|----------|----------------|---------|
| Assignment context | `exp.assignmentContext` | SystemMetadata | FeatureInsight |

### Identity and Account Context

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Object ID | `user_AuthenticatedId` | — | — | From Application Insights contracts |
| Tenant ID | `ad.tenant.id` | OrganizationalIdentifiableInformation | BusinessInsight | Entra ID tenant |
| Account type | `ad.account.type` | SystemMetadata | BusinessInsight | `"User"` or `"Service Principal"` |
| Subscription ID | `ad.subscription.id` | OrganizationalIdentifiableInformation | PerformanceAndHealth | Azure subscription |

### Project Context (azure.yaml)

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Template ID | `project.template.id` | SystemMetadata | FeatureInsight | **Hashed** |
| Template version | `project.template.version` | SystemMetadata | FeatureInsight | **Hashed** |
| Project name | `project.name` | OrganizationalIdentifiableInformation | FeatureInsight | **Hashed** |
| Service hosts | `project.service.hosts` | SystemMetadata | FeatureInsight | List of host types |
| Service targets | `project.service.targets` | SystemMetadata | FeatureInsight | List of deploy targets |
| Service languages | `project.service.languages` | SystemMetadata | FeatureInsight | List of languages |
| Service language | `project.service.language` | SystemMetadata | PerformanceAndHealth | Single service language |
| Platform type | `platform.type` | SystemMetadata | FeatureInsight | e.g. `aca`, `aks` |

### Config and Environment

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Feature flags | `config.features` | SystemMetadata | FeatureInsight | Active feature flags |
| Environment name | `env.name` | OrganizationalIdentifiableInformation | FeatureInsight | **Hashed** |

### Command Entry-Point

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Flags | `cmd.flags` | SystemMetadata | FeatureInsight | Which flags were passed |
| Argument count | `cmd.args.count` | SystemMetadata | FeatureInsight | **Measurement** |
| Entry point | `cmd.entry` | SystemMetadata | FeatureInsight | How the command was invoked |

### Error Attributes

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Error category | `error.category` | SystemMetadata | PerformanceAndHealth | |
| Error code | `error.code` | SystemMetadata | PerformanceAndHealth | |
| Error type | `error.type` | SystemMetadata | PerformanceAndHealth | ResultCode or Go type for the classified error |
| Error chain types | `error.chain.types` | SystemMetadata | PerformanceAndHealth | At most 16 host-reflected Go error type names, outermost first |
| Extension cause types | `error.extension.cause_types` | SystemMetadata | PerformanceAndHealth | Case-insensitive hashes of at most 16 normalized extension-provided diagnostic type labels received through `v1beta`; not an end-user identifier and never used as `error.type`. Syntax/length bounds are not a content allowlist |
| Mapper source type | `error.mapper.source.type` | SystemMetadata | PerformanceAndHealth | Sanitized Go source type on a mapper conversion failure |
| Mapper destination type | `error.mapper.destination.type` | SystemMetadata | PerformanceAndHealth | Sanitized Go destination type on a mapper conversion failure |

Error classification is handled by `MapError` in `internal/cmd/errors.go`, which categorizes
errors into: update errors, auth errors, service (Azure) errors, deployment errors, extension
errors, tool errors, sentinel errors, and network errors. Each receives an `error.code`,
`error.category`, and contextual attributes.

Generic-only error chains now use the catch-all ResultCode `internal.unclassified` instead of
the previous `internal.errors_errorString`. Use `error.chain.types` to inspect the concrete
wrapper types behind that bucket. Host-originated gRPC statuses use
`internal.grpc.<status>` when no more specific mapping applies, and mapper conversion failures
use `internal.mapper_conversion` with the mapper type fields above. Structured extension
tool failures use `tool.<name>.missing` or `tool.<name>.failed`. The removed `error.inner` and
`error.frame` attributes were not emitted by azd spans.

### Service Attributes

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Service host | `service.host` | SystemMetadata | PerformanceAndHealth | |
| Service name | `service.name` | SystemMetadata | PerformanceAndHealth | |
| Status code | `service.statusCode` | SystemMetadata | PerformanceAndHealth | **Measurement or string** — numeric HTTP/service status codes are measurements; AAD authentication errors emit string OAuth statuses such as `invalid_grant` |
| Method | `service.method` | SystemMetadata | PerformanceAndHealth | |
| Error code | `service.errorCode` | SystemMetadata | PerformanceAndHealth | String; ARM deployment errors encode JSON objects with `error.code` and `error.arm.frame_index` |
| Correlation ID | `service.correlationId` | SystemMetadata | PerformanceAndHealth | |

### Tool Attributes

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Tool name | `tool.name` | SystemMetadata | PerformanceAndHealth | Stable identifier; core missing-tool display names use a fixed mapping and unknown names become `other`; extension-provided names are limited to 1-64 ASCII characters from `[a-z0-9_-]`; multiple missing tools remain comma-separated |
| Tool exit code | `tool.exitCode` | SystemMetadata | PerformanceAndHealth | **Measurement** |

### Performance

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Interaction time | `perf.interact_time` | SystemMetadata | PerformanceAndHealth | **Measurement** — time to first user prompt |
| Provision duration | `perf.provision_duration_ms` | SystemMetadata | PerformanceAndHealth | **Measurement** — wall-clock provisioning phase duration (ms) |
| Deploy duration | `perf.deploy_duration_ms` | SystemMetadata | PerformanceAndHealth | **Measurement** — wall-clock deploy phase duration (ms). Excludes package/publish (run concurrently with provision) |
| Total duration | `perf.total_duration_ms` | SystemMetadata | PerformanceAndHealth | **Measurement** — total wall-clock for the entire up-graph execution |

### Pack (Buildpacks)

`tools.pack.build` records service language, duration, and status. Builder image/tag
values are not recorded, including built-in defaults and hashes of custom values.
Custom builder selection still works. Older clients and historical copies need
separate ingestion and retention handling.

### Aspire

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| AppHost language | `aspire.apphost.language` | SystemMetadata | FeatureInsight | Fixed enum (`typescript`/`python`/`go`/`java`/`rust`); not hashed; not a measurement. Emitted on `aspire.apphost.unsupported`. |

### MCP

| Field | OTel Key | Classification | Purpose |
|-------|----------|----------------|---------|
| Client name | `mcp.client.name` | SystemMetadata | FeatureInsight |
| Client version | `mcp.client.version` | SystemMetadata | FeatureInsight |

### Init

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Init method | `init.method` | SystemMetadata | FeatureInsight | template/app/project/environment/copilot |
| Detected databases | `appinit.detected.databases` | SystemMetadata | FeatureInsight | |
| Detected services | `appinit.detected.services` | SystemMetadata | FeatureInsight | |
| Confirmed databases | `appinit.confirmed.databases` | SystemMetadata | FeatureInsight | |
| Confirmed services | `appinit.confirmed.services` | SystemMetadata | FeatureInsight | |
| Modify add count | `appinit.modify_add.count` | SystemMetadata | FeatureInsight | **Measurement** |
| Modify remove count | `appinit.modify_remove.count` | SystemMetadata | FeatureInsight | **Measurement** |
| Last step | `appinit.lastStep` | SystemMetadata | FeatureInsight | |

### Remote Build

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Remote build count | `container.remoteBuild.count` | SystemMetadata | FeatureInsight | **Measurement** |
| Publish remote build | `container.remotebuild` | SystemMetadata | FeatureInsight | Bool — whether a remote (ACR) build was requested (the configured `Docker.RemoteBuild` preference) rather than a local build. Not hashed; not a measurement. |

### AKS

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Skip reason | `skip.reason` | SystemMetadata | FeatureInsight | Bounded enum (`cluster_not_provisioned`); never raw error text. Emitted on `aks.postprovision.skip`. Not hashed; not a measurement. |

### JSON-RPC

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| RPC method | `rpc.method` | SystemMetadata | FeatureInsight | |
| Request ID | `rpc.jsonrpc.request_id` | SystemMetadata | PerformanceAndHealth | |
| Error code | `rpc.jsonrpc.error_code` | SystemMetadata | PerformanceAndHealth | **Measurement** |

### Agent

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Fix attempts | `agent.fix.attempts` | SystemMetadata | FeatureInsight | **Measurement** |

### Extensions

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Extension ID | `extension.id` | SystemMetadata | FeatureInsight | |
| Extension version | `extension.version` | SystemMetadata | FeatureInsight | |
| Extension event | `extension.event` | SystemMetadata | FeatureInsight | Extension-defined usage event or failed-invocation event |
| Legacy gRPC call count | `extension.grpc.legacy_call_count` | SystemMetadata | FeatureInsight | **Measurement** — number of unary calls or streams opened through the temporary `/azdext.*` compatibility bridge during one command |
| Dropped extension usage reports | `extension.usage.dropped` | SystemMetadata | PerformanceAndHealth | Not hashed. Unique `<extension-id-or-unattributed>@<reason>` entries per invocation. The extension ID is included only after official-source admission; earlier failures use fixed `unattributed`, and reasons are host-defined: `event_name_invalid`, `attribute_count_exceeded`, `attribute_key_invalid`, `attribute_value_too_long`, `not_installed`, `lookup_failed`, `source_check_failed`, `source_ineligible`, `budget_exhausted`, `unauthenticated` |
| Dropped extension usage report count | `extension.usage.dropped.count` | SystemMetadata | PerformanceAndHealth | **Measurement** — total dropped reports in the invocation |
| Extension installed | `extension.installed` | SystemMetadata | FeatureInsight | List of installed extensions, each formatted `id@version` |
| Installed extension source category | `extension.installed.source.category` | SystemMetadata | FeatureInsight | List formatted `id@category`; categories: `azd`, `dev`, `nightly`, `local`, `bundle`, `other`, `unknown` |
| Extension version from | `extension.version.from` | SystemMetadata | FeatureInsight | Installed version before an update |
| Extension version to | `extension.version.to` | SystemMetadata | FeatureInsight | Target version after an update |
| Extension source category | `extension.source.category` | SystemMetadata | FeatureInsight | Allowed values: `azd`, `dev`, `nightly`, `local`, `bundle`, `other`, `unknown` |
| Extension source kind | `extension.source.kind` | SystemMetadata | FeatureInsight | Allowed values: `none`, `registered`, `location` |
| Extension source category from | `extension.source.category.from` | SystemMetadata | FeatureInsight | Category before a promotion; allowed values: `azd`, `dev`, `nightly`, `local`, `bundle`, `other`, `unknown` |
| Extension source category to | `extension.source.category.to` | SystemMetadata | FeatureInsight | Category after a promotion; allowed values: `azd`, `dev`, `nightly`, `local`, `bundle`, `other`, `unknown` |
| Update duration | `extension.update.duration_ms` | SystemMetadata | PerformanceAndHealth | **Measurement** — time in ms for one update |
| Update outcome | `extension.update.outcome` | SystemMetadata | FeatureInsight | Update result status |
| Dependency of | `extension.dependency_of` | SystemMetadata | FeatureInsight | Parent extension for a dependency update |
| Dependency update count | `extension.dependency_update_count` | SystemMetadata | FeatureInsight | Recursive dependency update count |

#### Extension-contributed usage attributes

An extension reports a named event with an attribute map, and `azd` records it
on an `ext.usage` span alongside `extension.id`, `extension.version`,
`extension.source`, and `extension.event`. Failed extension commands use
`extension.id` and `extension.version` on the failed `ext.run` span, but do
not set `extension.event` or create an `ext.usage` span. Failed lifecycle
hooks and service-target operations use the enclosing `cmd.*` span and include
the extension ID, version, and host-defined event. Service-target
values are `service_target.initialize`, `service_target.package`,
`service_target.publish`, `service_target.deploy`, `service_target.endpoints`,
and `service_target.get_target_resource`.

First-party fields are declared as exported `AttributeKey` variables in
`cli/azd/extensions/telemetry/fields.go`. Declarations are keyed by final OTel
field name and may be reused by multiple first-party extensions when the
meaning, allowed values, classification, and purpose are identical. The
extension column lists the current emitter, not an exclusive owner. The current
declarations are listed below; entries marked pending reserve a contract without
enabling runtime reporting.

The agents extension also supplies `extension.event=agent.init.step` on
`ext.usage` for completed `azd ai agent init` business steps. It buffers timings
and reports on return, including error and cancellation returns. The host span's
duration measures reporting, while `ext.agent.init.step.duration_ms` measures the step. No new
command completion, per-step outcome, category, or summary event is emitted.

| Current extension | OTel Key | Classification | Purpose | Endpoint | Hashed | Measurement | Allowed values / event |
|-----------|----------|----------------|---------|----------|--------|-------------|------------------------|
| `microsoft.azd.demo` | `ext.demo.mode` | SystemMetadata | FeatureInsight | `N/A` | No | No | `sample` on `demo.telemetry.reported` |
| `microsoft.azd.demo` | `ext.demo.outcome` | SystemMetadata | FeatureInsight | `N/A` | No | No | `completed` on `demo.telemetry.reported` |
| `azure.ai.agents` | `ext.agent.kind` | SystemMetadata | FeatureInsight | `N/A` | No | No | `hosted`, `prompt`, `prompt-voice`, `voice`, `workflow`, or `unknown` on `agent.context.resolved` |
| `azure.ai.agents` | `ext.agent.harness` | SystemMetadata | FeatureInsight | `N/A` | No | No | `none`, `github_copilot_preview`, `microsoft_copilot_preview`, or `other` on `agent.context.resolved`; preserves the recognized Copilot harness name after lowercasing and trimming whitespace. Empty values emit `none`; unrecognized values emit `other` |
| `azure.ai.agents` | `ext.agent.operation` | SystemMetadata | FeatureInsight | `N/A` | No | No | Fixed extension command path on `agent.context.resolved` |
| `azure.ai.agents` | `ext.agent.container.mode` | SystemMetadata | FeatureInsight | `N/A` | No | No | Optional for hosted agents on `agent.context.resolved`: `build`, `code`, `passthrough`, `passthrough_auth`, or `unknown` (including deployment-definition overrides that cannot be resolved in this project context); omitted for non-hosted agents |
| `azure.ai.agents` (pending) | `ext.agent.memory.snapshot` | SystemMetadata | FeatureInsight | `N/A` | No | No | **Pending Agents implementation**: fixed string `true` only on the existing hosted provider Deploy `agent.phase.completed` after resolving a definition with snapshots explicitly enabled. Use the same event's phase outcome/duration/attempt ID, never a whole-command result. All other events omit it; absence does not mean disabled |
| `azure.ai.agents` | `ext.agent.invoke.protocol` | SystemMetadata | FeatureInsight | `N/A` | No | No | Currently `responses`, `invocations`, or `a2a` on `agent.invoke.selected`; emitted from the resolved invocable protocol, with no separate telemetry allowlist |
| `azure.ai.agents` | `ext.agent.invoke.long_running` | SystemMetadata | FeatureInsight | `N/A` | No | No | String-encoded boolean `true` or `false` on `agent.invoke.selected` |
| `azure.ai.agents` | `ext.agent.invoke.no_wait` | SystemMetadata | FeatureInsight | `N/A` | No | No | String-encoded boolean `true` or `false` on `agent.invoke.selected` |
| `azure.ai.agents` | `ext.agent.init.step.id` | SystemMetadata | PerformanceAndHealth | `N/A` | No | No | Fixed business-step identifier on `agent.init.step`; vocabulary below |
| `azure.ai.agents` | `ext.agent.init.step.sequence` | SystemMetadata | PerformanceAndHealth | `N/A` | No | No | String-encoded start order, 1–96 within one Init invocation, on `agent.init.step`; repeated calls retain their ID and get new sequence numbers |
| `azure.ai.agents` | `ext.agent.init.step.duration_ms` | SystemMetadata | PerformanceAndHealth | `N/A` | No | No | Nonnegative monotonic elapsed milliseconds, string encoded with three decimal places, on `agent.init.step`; convert to a number for percentiles |
| `azure.ai.agents` / `azure.ai.projects` | `ext.agent.phase.name` | SystemMetadata | PerformanceAndHealth | `N/A` | No | No | String enum: `project_authoring`, `model_deployment_authoring`, `provision`, `package`, `publish`, `deploy`; both phase events |
| `azure.ai.agents` / `azure.ai.projects` | `ext.agent.phase.scope` | SystemMetadata | PerformanceAndHealth | `N/A` | No | No | String enum: `command` (projects authoring handler) or `provider` (extension method); both phase events |
| `azure.ai.agents` / `azure.ai.projects` | `ext.agent.phase.attempt_id` | SystemMetadata | PerformanceAndHealth | `N/A` | No | No | Generated opaque random string per invocation, not derived from user/resource identifiers; both phase events |
| `azure.ai.agents` / `azure.ai.projects` | `ext.agent.phase.start_time` | SystemMetadata | PerformanceAndHealth | `N/A` | No | No | UTC RFC3339Nano string at actual phase start; `agent.phase.completed` |
| `azure.ai.agents` / `azure.ai.projects` | `ext.agent.phase.end_time` | SystemMetadata | PerformanceAndHealth | `N/A` | No | No | UTC RFC3339Nano string at actual return, captured before reporting; `agent.phase.completed` |
| `azure.ai.agents` / `azure.ai.projects` | `ext.agent.phase.duration_ms` | SystemMetadata | PerformanceAndHealth | `N/A` | No | No | Nonnegative inclusive monotonic elapsed milliseconds, string encoded with three decimal places; `agent.phase.completed` |
| `azure.ai.agents` / `azure.ai.projects` | `ext.agent.phase.outcome` | SystemMetadata | PerformanceAndHealth | `N/A` | No | No | String enum: `success`, `error`, `canceled`, `timeout`, for the observed operation only; `agent.phase.completed` |
| `azure.ai.agents` / `azure.ai.projects` | `ext.agent.phase.step.id` | SystemMetadata | PerformanceAndHealth | `N/A` | No | No | Fixed string identifier from the phase-step vocabulary below; `agent.phase.step` |
| `azure.ai.agents` / `azure.ai.projects` | `ext.agent.phase.step.sequence` | SystemMetadata | PerformanceAndHealth | `N/A` | No | No | String-encoded integer start order, 1-24 per attempt; repeated IDs get new sequences; `agent.phase.step` |
| `azure.ai.agents` / `azure.ai.projects` | `ext.agent.phase.step.start_offset_ms` | SystemMetadata | PerformanceAndHealth | `N/A` | No | No | Nonnegative monotonic offset from phase start in milliseconds, string encoded with three decimal places; `agent.phase.step` |
| `azure.ai.agents` / `azure.ai.projects` | `ext.agent.phase.step.duration_ms` | SystemMetadata | PerformanceAndHealth | `N/A` | No | No | Nonnegative inclusive monotonic step elapsed milliseconds, string encoded with three decimal places; `agent.phase.step` |
| `azure.ai.agents` / `azure.ai.projects` | `ext.agent.phase.step.dropped_count` | SystemMetadata | PerformanceAndHealth | `N/A` | No | No | String-encoded nonnegative integer counting step starts beyond the local 24-step buffer, not transport/host loss; `agent.phase.completed` |
| `azure.ai.projects` | `ext.agent.hosting.mode` | SystemMetadata | FeatureInsight | `N/A` | No | No | `byo_aks` on `agent.hosting.selected`. Field registration alone does not emit; runtime collection requires an `azure.ai.projects` release implementing this contract. Emitted once per Foundry provision `Deploy` after template-source resolution when effective `agentHosting.enabled=true` is resolved from `azure.yaml`, `$ref`, or on-disk parameters, before `Deploy`-time validation (ACR checks, preview gate, on-disk resource-ID checks), preflight, and ARM deploy; pre-`Deploy` and template-resolution failures and outdated on-disk templates missing `agentHosting` do not emit |
| `azure.ai.agents` | `ext.route` | SystemMetadata | FeatureInsight | `N/A` | No | No | `inspector`, `playground`, or `suppressed` on `local_client.route.selected` |
| `azure.ai.inspector` | `ext.stage` | SystemMetadata | FeatureInsight | `N/A` | No | No | `ui_ready` on `inspector.funnel.stage` |
| `azure.ai.inspector` | `ext.outcome` | SystemMetadata | FeatureInsight | `N/A` | No | No | `succeeded` on `inspector.funnel.stage` |
| `azure.ai.dataset` | `ext.operation` | SystemMetadata | FeatureInsight | `N/A` | No | No | `create`, `update`, or `unknown` on `dataset.published` |
| `azure.ai.evaluations` | `ext.source` | SystemMetadata | FeatureInsight | `N/A` | No | No | `traces`, `dataset`, or `unknown` on `init.completed` |

Product classification fields are bounded enums for `FeatureInsight`. Init and
phase timing fields use `PerformanceAndHealth`. All twelve `ext.agent.phase.*`
properties are un-hashed strings with endpoint `N/A` and `IsMeasurement=false`,
including numeric-looking counts, offsets, and durations. Convert those strings
to numbers for analysis; they are not native measurements.
`SystemMetadata` and `FeatureInsight` are not defaults for an unknown or future
`ext.*` field.

The `ext.agent.init.step.id` vocabulary is: `input_validation`, `ai_service_check`,
`authentication`, `init_mode_selection`, `template_selection`, `template_loading`,
`template_staging`, `project_scaffolding`, `agent_name_selection`,
`agent_configuration`, `deploy_mode_selection`, `code_configuration`,
`protocol_selection`, `subscription_selection`, `location_selection`,
`foundry_project_selection`, `model_selection`, `model_deployment_selection`,
`prompt_agent_configuration`, `rai_policy_configuration`,
`environment_configuration`, `project_configuration`, `project_authoring`,
`model_deployment_authoring`, `file_generation`, and `infra_generation`.
Steps include loading, interaction, validation, and internal retries. Nested
durations are inclusive and must not be summed to calculate Init duration.
Project authoring delegated to the projects extension is measured from Init;
standalone project commands do not emit these events. Reporting is bounded by a
96-step local buffer, a one-second batch deadline, and the host's shared 100-event
invocation budget. Missing rows do not establish non-execution. Full command
success and duration remain on the existing completion record, correlated by
operation ID. Event emission and the detailed guide are introduced separately in
[the agent Init implementation PR](https://github.com/Azure/azure-dev/pull/10548);
the field declarations alone do not enable reporting.

<a id="reserved-project-and-provider-phase-timing-contract"></a>

#### Project and provider phase timing contract

Agents and Projects implement `agent.phase.completed` and `agent.phase.step`
on `ext.usage` in source. Release availability and ingestion are verified separately.
Both events share phase name, scope, and attempt ID. The completion carries actual
start/end, phase duration/outcome, and local dropped count; steps carry ID,
sequence, start offset, and duration. Field registration alone emits neither event.

Scopes are `command` for the projects extension's project-add and
deployment-add handlers (`project_authoring`, `model_deployment_authoring`),
`provider` for Foundry provisioning `Deploy` (`provision`), and `provider` for the
agents extension's `Package`, `Publish`, and `Deploy` methods. The latter methods
are shared by `up` and standalone workflows; they do not measure whole core
commands, provider initialization, or subsequent hooks.

The `ext.agent.phase.step.id` vocabulary is: `project_resolution`,
`subscription_selection`, `location_selection`, `azure_query`,
`deployment_reconciliation`, `configuration_save`, `configuration_loading`,
`validation`, `credential_acquisition`, `template_resolution`,
`template_compilation`, `resource_lookup`, `resource_deployment_submit`,
`resource_deployment_wait`, `code_packaging`, `image_build`, `image_packaging`,
`image_push`, `artifact_upload`, `deploy_context_resolution`,
`dependency_validation`, `agent_create_or_update`, `agent_activation_wait`,
`endpoint_update`, and `voice_telephony_configuration`.

Durations include loading, interaction, validation, and retries within the measured
operation. Nested intervals are inclusive, not additive, including nesting under
existing Init authoring steps. Join by operation ID, extension ID, and attempt ID;
there is no cross-command journey or started-event contract. A successful provider
no-op can produce a completion without a generation/deployment step. Completion
reporting precedes buffered steps, within a shared one-second deadline per attempt.
The local 24-step buffer and host-wide 100-event budget can lose rows;
`step.dropped_count` describes only local clipping. Missing rows are unknown, not
zero. Use actual times and string-encoded durations, not reporting span timing.
Existing command records remain authoritative for counts, success, and duration.

#### Extension usage rules and event contracts


The following rules define the runtime and source-governance boundaries:

| Rule | Enforcement |
|------|-------------|
| Eligibility | Only eligible official-registry installations produce `ext.usage` spans. A valid call from any other source succeeds without producing an `ext.usage` span, while the command-span drop fields are still recorded |
| Key namespace | Every caller-supplied key is prefixed with `ext.` by the host, so it can never overwrite a host-owned attribute |
| Size | At most 32 attributes per event; event name and keys at most 128 UTF-8 bytes; values at most 512 UTF-8 bytes |
| Volume | At most 100 `ext.usage` spans per `azd` invocation across all extensions; calls beyond that produce no `ext.usage` span, while the command-span drop fields are still recorded |
| Drop observability | Rejected and dropped calls append one unique `<extension-id-or-unattributed>@<reason>` value to `extension.usage.dropped` on the hosting command span and increment `extension.usage.dropped.count`. IDs appear only after official-source admission; earlier failures use fixed `unattributed`. Synthetic `azd up` phase spans, workflow step command spans, and VS RPC spans do not copy these fields. Reasons are fixed by the host, and no caller-controlled event or attribute content is copied |
| Values | Not enumerated or pattern-checked. The extension author owns what a value means and is responsible for keeping it low cardinality and free of customer content |
| Classification | Each first-party field has an explicit source declaration based on its actual semantics; the runtime does not assign one classification to the whole `ext.*` class |
| Purpose | Each first-party field declares its actual collection purpose; `FeatureInsight` is not applied automatically. Command-span drop fields use `PerformanceAndHealth` |
| Identity | The host supplies extension identity and source context; the request cannot override those fields |
| Repository validation | `go test ./extensions/telemetry` rejects undeclared fields, dynamic keys, invalid metadata, and unsupported classifications before release |
| Review | Extension telemetry follows the same documented classification and content rules as core fields. Official-registry admission remains the runtime boundary |

<!-- cspell:ignore byom -->

First-party event contracts:

The pending Agents extension change refines outcome classification using request
termination state: nil returned errors stay `success`; explicit deadline/network
timeouts stay `timeout`; other errored returns on terminated requests are `timeout`
for deadline causes and `canceled` otherwise. Remaining errors use the returned-error
classifier, with observed polling timeouts changing only `error` to `timeout`.
Projects continues to use returned errors and the polling marker without the
request-state refinement. These rules are independent of snapshot attribution
and do not replace the original business error.

| Extension | `extension.event` | Trigger | Extension attributes |
|-----------|-------------------|---------|----------------------|
| `azure.ai.projects` | `agent.hosting.selected` | Foundry provision `Deploy` resolves effective `agentHosting.enabled=true` from `azure.yaml`, `$ref`, or on-disk parameters after template-source resolution. Field registration alone does not emit; runtime collection requires an `azure.ai.projects` release implementing this contract. Once per `Deploy` before `Deploy`-time validation (ACR checks, the `AZD_ALPHA_ENABLE_AGENTS_BYO_AKS` preview gate, on-disk resource-ID checks), preflight, and ARM deploy, including later failures. Failures before `Deploy` template-source resolution (`Initialize`/synthesis validation for invalid `azure.yaml`/`$ref` hosting IDs, brownfield `endpoint` + `agentHosting`, or embedded ACR/network conflicts, plus pre-provision checks and template resolution failures) do not emit. Excludes `Preview` (`azd provision --preview`), non-BYO projects, outdated on-disk templates missing `agentHosting`, `enabled=false` overrides, and malformed `agentHosting` inputs | `ext.agent.hosting.mode`: `byo_aks`. No resource IDs, cluster metadata, paths, or outcomes; correlate outcomes on `operation_Id` with `cmd.provision`, `cmd.up`, or `agent.phase.completed`, and container packaging with `agent.context.resolved` |
| `azure.ai.agents` | `agent.context.resolved` | An agent command or lifecycle operation resolves an `azure.ai.agent` service; one event per distinct kind/harness/container-mode classification in the invocation, before the corresponding operation completes | `ext.agent.kind`: `hosted`, `prompt`, `prompt-voice`, `voice`, `workflow`, or `unknown`; `ext.agent.harness`: `none`, `github_copilot_preview`, `microsoft_copilot_preview`, or `other`; `ext.agent.operation`: fixed extension command path; optional `ext.agent.container.mode` on hosted agents: `build`, `code`, `passthrough`, `passthrough_auth`, or `unknown`. `build` does not distinguish ACR ownership; `passthrough` does not prove an image is public; `passthrough_auth` records a configured Foundry registry connection, not successful authentication. No identifiers or customer content |
| `azure.ai.agents` / `azure.ai.projects` | `agent.phase.completed` | Observed authoring handler or provider method returns, including error/cancellation/timeout | `ext.agent.phase.name`, `.scope`, `.attempt_id`, `.start_time`, `.end_time`, `.duration_ms`, `.outcome`, `.step.dropped_count`; string properties as declared above, not a core command completion. `ext.agent.memory.snapshot` and the Agents-only outcome refinement are pending the Agents extension change |
| `azure.ai.agents` / `azure.ai.projects` | `agent.phase.step` | Completed business steps buffered until phase return | `ext.agent.phase.name`, `.scope`, `.attempt_id`, `.step.id`, `.step.sequence`, `.step.start_offset_ms`, `.step.duration_ms`; all strings, no step outcomes or customer content |
| `azure.ai.agents` | `agent.invoke.selected` | A remote `invoke` passes input and protocol validation and resolves its target; project-backed routes must resolve a hosted agent, while explicit `--agent-endpoint` routes have no project kind to verify. Once per selected route before the invoke request, including later failures. Resolution can authenticate or probe a brownfield agent first, so earlier failures are not counted. Local and non-hosted project routes are excluded | `ext.agent.invoke.protocol`: resolved invocable protocol (currently `responses`, `invocations`, or `a2a`); `ext.agent.invoke.long_running` and `ext.agent.invoke.no_wait`: string-encoded `true` or `false`. Long-running/no-wait modes are remote Responses only; `no_wait=true` requires `long_running=true`. No names, IDs, endpoints, prompts, or outcomes |
| `microsoft.azd.demo` | `demo.telemetry.reported` | The user runs `azd demo telemetry` | `ext.demo.mode`: fixed enum `sample`; `ext.demo.outcome`: fixed enum `completed` |
| `azure.ai.agents` | `local_client.route.selected` | `azd ai agent run` resolves the service and protocol profile; this precedes client availability, agent startup, and client launch | `ext.route`: fixed enum `inspector`, `playground`, or `suppressed`; suppression takes precedence |
| `azure.ai.agents` | `agent.operation.v1.<operation>.<category>.<telephony>` | Extension init fails in RunE or succeeds in post-run after the original context report; also agent preprovision/predeploy hooks. Deduplicated by the complete operation/classification tuple | **No extension attributes.** Existing `extension.event` encodes operation (`init`, `provision`, `deploy`), category (`hosted`, `hosted_invocations_ws`, `prompt`, `workflow`, `voice_managed`, `voice_byom`, `voice_hosted_wrapper`, `unknown`) and telephony (`none`, `enabled`, `unknown`). All values are allowlisted. Join existing command results; marker success is not business success. |
| `azure.ai.inspector` | `inspector.funnel.stage` | The Inspector SPA sends `setViewReady` after mounting | `ext.stage`: fixed enum `ui_ready`; `ext.outcome`: fixed enum `succeeded`; this does not indicate agent connection |
| `azure.ai.evaluations` | `init.completed` | `azd ai eval init` has written an eval scaffold to disk; one event per successful init | `ext.source`: fixed enum `traces`, `dataset`, or `unknown`, where `unknown` absorbs an unrecognized source so the attribute cannot widen into an open set; carries no eval names, dataset identifiers, paths, or trace content |
| `azure.ai.dataset` | `dataset.published` | `azd ai dataset create` or `azd ai dataset update` has registered a dataset version; one event per successful publish | `ext.operation`: fixed enum `create`, `update`, or `unknown`, where `unknown` absorbs an unrecognized verb so the attribute cannot widen into an open set; carries no dataset names, versions, row content, or file paths |

Because `ext.usage` spans share the command's trace, they join the originating
command in Kusto on `operation_Id`. See
[ADR-001](../../architecture/adr-001-extension-telemetry-events.md) for
the design rationale and
[Extension Telemetry](../../../cli/azd/docs/extensions/extension-telemetry.md)
for the author-facing rules.

#### What this class does and does not guarantee

The source inventory is not a runtime allowlist. When governing this data,
treat `(extension.id, extension.version, key)` as the authoritative filter
rather than assuming the client enforced the reviewed set on its own.

### Update

| Field | OTel Key | Classification | Purpose |
|-------|----------|----------------|---------|
| Update channel | `update.channel` | SystemMetadata | FeatureInsight |
| Install method | `update.installMethod` | SystemMetadata | FeatureInsight |
| From version | `update.fromVersion` | SystemMetadata | FeatureInsight |
| To version | `update.toVersion` | SystemMetadata | FeatureInsight |
| Update result | `update.result` | SystemMetadata | FeatureInsight |

### Copilot Session

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Session ID | `copilot.session.id` | SystemMetadata | FeatureInsight | |
| Is new session | `copilot.session.isNew` | SystemMetadata | FeatureInsight | |
| Message count | `copilot.session.messageCount` | SystemMetadata | FeatureInsight | **Measurement** |

### Copilot Init

| Field | OTel Key | Classification | Purpose |
|-------|----------|----------------|---------|
| Is first run | `copilot.init.isFirstRun` | SystemMetadata | FeatureInsight |
| Reasoning effort | `copilot.init.reasoningEffort` | SystemMetadata | FeatureInsight |
| Model | `copilot.init.model` | SystemMetadata | FeatureInsight |
| Consent scope | `copilot.init.consentScope` | SystemMetadata | FeatureInsight |

### Copilot Message

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Mode | `copilot.mode` | SystemMetadata | FeatureInsight | |
| Model | `copilot.message.model` | SystemMetadata | FeatureInsight | |
| Input tokens | `copilot.message.inputTokens` | SystemMetadata | PerformanceAndHealth | **Measurement** |
| Output tokens | `copilot.message.outputTokens` | SystemMetadata | PerformanceAndHealth | **Measurement** |
| AI credits | `copilot.message.aiCredits` | SystemMetadata | BusinessInsight | **Measurement** |
| Duration (ms) | `copilot.message.durationMs` | SystemMetadata | PerformanceAndHealth | **Measurement** |

### Copilot Consent

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Approved count | `copilot.consent.approvedCount` | SystemMetadata | FeatureInsight | **Measurement** |
| Denied count | `copilot.consent.deniedCount` | SystemMetadata | FeatureInsight | **Measurement** |

## Command-Specific Fields

The following fields are defined in `fields.go`.

| Field | OTel Key | Classification | Purpose | Values |
|-------|----------|----------------|---------|--------|
| Auth method | `auth.method` | SystemMetadata | FeatureInsight | `browser`, `device-code`, `service-principal-secret`, `service-principal-certificate`, `federated-github`, `federated-azure-pipelines`, `federated-oidc`, `managed-identity`, `external`, `oneauth`, `check-status` |
| Auth cache-clear failed | `auth.cache_clear_failed` | SystemMetadata | PerformanceAndHealth | Fixed enum (`auth`, `subscriptions`) identifying which cache failed to clear during the pre-login cleanup. Emitted on the `auth login` usage event. Not hashed; not a measurement. |
| Env count | `env.count` | SystemMetadata | FeatureInsight | **Measurement** — number of environments |
| Env unset outcome | `env.unset.outcome` | SystemMetadata | FeatureInsight | Fixed enum: `success`, `no_change`, `user_declined`, `failed`. `success` requires a fully successful removal save. Not hashed; not a measurement. Emitted on `cmd.env.unset` when the action runs, including validation failures. |
| Env unset removed count | `env.unset.removed_count` | SystemMetadata | FeatureInsight | **Measurement** — distinct keys removed by a fully successful save; zero for declined, no-change, or failed commands. Not hashed; contains no key names or values. |
| Env unset missing count | `env.unset.missing_count` | SystemMetadata | FeatureInsight | **Measurement** — distinct requested keys observed missing before or after confirmation. Zero before keys are inspected. Not hashed; contains no key names or values. |
| Hooks name | `hooks.name` | SystemMetadata | FeatureInsight | Raw, matched built-in lifecycle name only. Unknown arguments and their hashes are omitted. Known values: `prebuild`, `postbuild`, `predeploy`, `postdeploy`, `predown`, `postdown`, `preinfracreate`, `postinfracreate`, `preinfradelete`, `postinfradelete`, `prepackage`, `postpackage`, `preprovision`, `postprovision`, `prepublish`, `postpublish`, `prerestore`, `postrestore`, `preup`, `postup` |
| Hooks type | `hooks.type` | SystemMetadata | FeatureInsight | `project`, `service`, `layer` |
| Hooks kind | `hooks.kind` | SystemMetadata | FeatureInsight | Executor used to run the hook. Values: `sh`, `pwsh`, `python`, `js`, `ts`, `dotnet` |
| Pipeline provider | `pipeline.provider` | SystemMetadata | FeatureInsight | Provider display name: `GitHub`, `Azure DevOps`; omitted if the command fails before a provider is selected. |
| Pipeline provider source | `pipeline.provider.source` | SystemMetadata | FeatureInsight | Non-hashed, non-measurement enum: `flag`, `azure_yaml`, `env`, `detected`, `prompt`; emitted with the provider. |
| Pipeline auth | `pipeline.auth` | SystemMetadata | FeatureInsight | Non-hashed, non-measurement enum: `federated`, `client-credentials`, `skip`; omitted until selected. Older versions emitted the flag input, not the resolved option. |
| Pipeline auth identity | `pipeline.auth.identity` | SystemMetadata | FeatureInsight | Non-hashed, non-measurement enum: `msi`, `app-registration`, `none`; emitted with the auth option. |
| Pipeline auth source | `pipeline.auth.source` | SystemMetadata | FeatureInsight | Non-hashed, non-measurement enum: `flag`, `prompt`, `env`, `default`; emitted with the auth option. `prompt` includes confirming a legacy method. `default` is implicit federation when reusing an app registration without a saved method. |
| Pipeline step | `pipeline.step` | SystemMetadata | PerformanceAndHealth | Non-hashed, non-measurement enum: `provider_resolution`, `infra`, `pre_check`, `auth`, `definition`, `git_remote`, `credentials`, `variables`, `ci_pipeline`, `push`. Records the last stage reached; omitted if the command fails before provider resolution. `infra` covers infrastructure preparation, including loading it, starting provisioning-provider extensions, and reading provider parameters; `pre_check` includes provider sign-in; `credentials` covers the identity and connecting the pipeline to Azure; `variables` covers merging project values and Key Vault access; `ci_pipeline` covers provider pipeline setup, including uploading project variables and secrets. |
| Infra provider | `infra.provider` | SystemMetadata | FeatureInsight | provision/up/down: sorted, de-duplicated string slice of resolved providers — `bicep`/`terraform`/`arm`/`pulumi` verbatim, `custom` for any other (extension) provider (raw name not emitted); multi-layer projects that combine providers record each distinct value (e.g. `["bicep","terraform"]`). `infra generate`/`synth`: the value read from azure.yaml's `infra.provider` directly as a single string (`bicep`/`terraform`/`arm`/`pulumi`, `auto` when unset, or `custom` for any other (extension) provider — raw name not emitted) |

### App Service Deploy

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Deploy attempt | `deploy.appservice.attempt` | SystemMetadata | PerformanceAndHealth | **Measurement** — retry attempt number for App Service zip deploy |
| Deploy linux | `deploy.appservice.linux` | SystemMetadata | FeatureInsight | Whether the deploy targets a Linux web app |

### Tool Management

Telemetry for active `azd tool` install / upgrade / check operations and the dormant
first-run field contract. Only built-in tool IDs (e.g. `az-cli`) and version strings are
captured — no file paths, no user-identifiable data, no raw error text.

#### Dormant tool first-run (reserved)

The first-run middleware is not currently registered, so these fields are not emitted. They
remain defined to support a possible future redesign without changing the telemetry contract.

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Skip reason | `tool.firstrun.skip_reason` | SystemMetadata | FeatureInsight | Why the first-run flow was bypassed. Values: `env_var`, `no_prompt`, `ci_cd`, `non_interactive`, `already_completed`, `config_error` |
| Opt-in | `tool.firstrun.opt_in` | SystemMetadata | FeatureInsight | Whether the user accepted the first-run prompt |
| Tools detected | `tool.firstrun.tools_detected` | SystemMetadata | FeatureInsight | **Measurement** — built-in tools already installed at first-run |
| Tools offered | `tool.firstrun.tools_offered` | SystemMetadata | FeatureInsight | **Measurement** — number of recommended tools offered |
| Tools selected | `tool.firstrun.tools_selected` | SystemMetadata | FeatureInsight | **Measurement** — number the user selected to install |
| Tools selected (names) | `tool.firstrun.tools_selected_names` | SystemMetadata | FeatureInsight | Comma-separated **built-in tool IDs** the user selected (e.g. `az-cli,vscode-bicep,github-copilot-cli`). Not user input — drawn from a fixed catalog |
| Tools deselected (names) | `tool.firstrun.tools_deselected_names` | SystemMetadata | FeatureInsight | Comma-separated built-in tool IDs the user deselected |
| Outcome | `tool.firstrun.outcome` | SystemMetadata | FeatureInsight | Terminal state. Values: `completed`, `declined`, `cancelled`, `detect_failed`, `install_failed`. Mutually exclusive with `skip_reason` |
| Install success count | `tool.firstrun.install_success_count` | SystemMetadata | FeatureInsight | **Measurement** — first-run-scoped counterpart of `tool.install.success_count` |
| Install failure count | `tool.firstrun.install_failure_count` | SystemMetadata | FeatureInsight | **Measurement** — first-run-scoped counterpart of `tool.install.failure_count` |
| Install failed IDs | `tool.firstrun.install_failed_ids` | SystemMetadata | FeatureInsight | Comma-separated built-in tool IDs whose first-run install failed |
| Install duration | `tool.firstrun.install_duration_ms` | SystemMetadata | FeatureInsight | **Measurement** — first-run-scoped install duration in ms |

#### Tool install / upgrade / check

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Tool ID | `tool.id` | SystemMetadata | FeatureInsight | Built-in tool ID for single-tool operations. Values drawn from a fixed catalog (e.g. `az-cli`, `vscode-bicep`, `github-copilot-cli`, `azure-mcp-server`) |
| Tool IDs | `tool.ids` | SystemMetadata | FeatureInsight | Comma-separated built-in tool IDs for batch operations |
| Dry run | `tool.dry_run` | SystemMetadata | FeatureInsight | Whether `--dry-run` was specified |
| Install strategy | `tool.install.strategy` | SystemMetadata | FeatureInsight | Install backend. Values come from `strategy.PackageManager` (e.g., `winget`, `brew`, `apt`, `npm`, `code`); `command` for command-based installs with no package manager; `manual` when the named package manager is unavailable on the platform |
| Install success | `tool.install.success` | SystemMetadata | FeatureInsight | Whether a single-target install/upgrade succeeded |
| Install success count | `tool.install.success_count` | SystemMetadata | FeatureInsight | **Measurement** — number of tools that succeeded in a batch |
| Install failure count | `tool.install.failure_count` | SystemMetadata | FeatureInsight | **Measurement** — number of tools that failed in a batch |
| Install failed IDs | `tool.install.failed_ids` | SystemMetadata | FeatureInsight | Comma-separated built-in tool IDs whose install/upgrade failed. Per-tool error messages are intentionally not captured |
| Install duration | `tool.install.duration_ms` | SystemMetadata | FeatureInsight | **Measurement** — total install/upgrade duration in ms |
| Update from version | `tool.update.from_version` | SystemMetadata | FeatureInsight | Prior version (single-target updates) |
| Update to version | `tool.update.to_version` | SystemMetadata | FeatureInsight | New version after a successful update |
| Updates available | `tool.check.updates_available` | SystemMetadata | FeatureInsight | **Measurement** — number of installed tools with an available upgrade |

### Provision Validation

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Outcome | `validation.provision.outcome` | SystemMetadata | FeatureInsight | Values: `passed`, `warnings_accepted`, `canceled_by_errors`, `canceled_by_user`, `canceled_by_no_prompt` (critical warnings require interactive confirmation; command fails), `skipped`, `error` |
| Diagnostic IDs | `validation.provision.diagnostics` | SystemMetadata | FeatureInsight | List of diagnostic IDs emitted by provision validation checks (fixed code-defined enum, e.g. `role_assignment_missing`, `role_assignment_scope_unverified`, `role_assignment_conditional`) |
| Rule IDs | `validation.provision.rules` | SystemMetadata | FeatureInsight | List of rule IDs that were executed (fixed code-defined enum, e.g. `role_assignment_permissions`) |
| Extension rule IDs | `validation.provision.extension_rules` | SystemMetadata | FeatureInsight | List of rule IDs from extension-provided validation checks (fixed code-defined enum) |
| Check type | `validation.provision.check_type` | SystemMetadata | FeatureInsight | Dispatch site: `arm-provision` (Bicep provider) or `provision` (provider-agnostic). Both share `validation.provision`; on Bicep provisions both fire, so consumers must group/filter by this to avoid double-counting |
| Warning count | `validation.provision.warning.count` | SystemMetadata | FeatureInsight | **Measurement** |
| Error count | `validation.provision.error.count` | SystemMetadata | FeatureInsight | **Measurement** |

### Provision

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Cancellation | `provision.cancellation` | SystemMetadata | FeatureInsight | How a Ctrl+C interrupt during `azd provision` / `azd up` was handled. Values: `none`, `leave_running`, `canceled`, `cancel_timed_out`, `cancel_timed_out_nested`, `cancel_raced_succeeded`, `cancel_raced_failed`, `cancel_raced_deleted`, `cancel_too_late`, `cancel_failed` |

### Execution Graph (Scheduler)

The execution graph powers the parallel `up` / `provision` / `deploy` engine.

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Step count | `exegraph.step.count` | SystemMetadata | PerformanceAndHealth | **Measurement** — total number of steps in the graph |
| Max concurrency | `exegraph.max_concurrency` | SystemMetadata | PerformanceAndHealth | **Measurement** — effective concurrency limit used for the run |
| Package concurrency | `exegraph.package_concurrency` | SystemMetadata | PerformanceAndHealth | **Measurement** — resolved package phase concurrency limit; `0` means no dedicated phase limit |
| Provision concurrency | `exegraph.provision_concurrency` | SystemMetadata | PerformanceAndHealth | **Measurement** — resolved provision phase concurrency limit; `0` means no dedicated phase limit |
| Deploy concurrency | `exegraph.deploy_concurrency` | SystemMetadata | PerformanceAndHealth | **Measurement** — resolved deploy phase concurrency limit; `0` means no dedicated phase limit |
| Error policy | `exegraph.error_policy` | SystemMetadata | PerformanceAndHealth | `fail_fast` or `continue_on_error` |
| Step name | `exegraph.step.name` | OrganizationalIdentifiableInformation | PerformanceAndHealth | **Hashed** via `fields.StringHashed`. Structured service/layer object identifier from `azure.yaml`, not script or configuration contents |
| Step deps | `exegraph.step.deps` | OrganizationalIdentifiableInformation | PerformanceAndHealth | **Hashed slice** via `fields.StringSliceHashed`. References to other service/layer steps |
| Step tags | `exegraph.step.tags` | SystemMetadata | PerformanceAndHealth | Fixed internal vocabulary set by azd code (e.g., `provision`, `deploy`, `package`, `cmdhook`, `event`); emitted raw because it does not contain user input |
| Step timeout | `exegraph.step.timeout_s` | SystemMetadata | PerformanceAndHealth | **Measurement** — per-step timeout in seconds, when set |

Step names and dependencies continue to be emitted as hashes. Their classification correction does not activate client-side filtering; downstream metadata deployment is a separate step. Counts, tags, concurrency and timing remain SystemMetadata.

### Multi-Layer Provision

Telemetry for the `infra.layers[]` parallel provisioning feature, emitted from `internal/cmd/provision_graph.go`.

| Field | OTel Key | Classification | Purpose | Notes |
|-------|----------|----------------|---------|-------|
| Layer count | `provision.layer.count` | SystemMetadata | PerformanceAndHealth | **Measurement** — total number of `infra.layers[]` declared in `azure.yaml` for the current run; 0 or 1 means single-layer (the legacy path) |
| Max parallel | `provision.layer.max_parallel` | SystemMetadata | PerformanceAndHealth | **Measurement** — largest number of layers scheduled in a single dependency level after static analysis (maximum *achievable* parallelism, distinct from the configured `exegraph.max_concurrency` cap) |
| Safe-fallback count | `provision.layer.safe_fallback_count` | SystemMetadata | PerformanceAndHealth | **Measurement** — layers that triggered the safe-by-default detector fallback (forced to depend on all earlier layers) |
| Explicit dependsOn count | `provision.layer.explicit_dependson_count` | SystemMetadata | PerformanceAndHealth | **Measurement** — layers that used the explicit `infra.layers[].dependsOn` schema |

## Privacy concepts

These concepts help describe a proposed field. Use the [privacy review checklist](privacy-review-checklist.md) to confirm approval coverage with a maintainer.

- **Classify the data, not just its name or type.** A fixed event name does not make all its properties SystemMetadata. Describe what each value means, where it comes from, and the full range of supported inputs. A package identifier, an organization identifier, and a prompt are not interchangeable just because all three are strings.
- **Opaque does not mean anonymous.** A GUID or hash can still be linked to a person or organization through other data. A stable hash can also be matched against known values.
- **An endpoint tag is an identifier type, not a network address.** `AttributeKey.Endpoint` tells the data pipeline what kind of identifier a value represents, such as `AzureSubscriptionId`. Use an existing tag that matches the identifier, and ask a maintainer when the type is unclear.
- **Client hashing and platform handling are separate.** Record the client-side hashing rule and confirm the platform's identifier handling with its owner.

## Data classifications

Classifications are defined in `cli/azd/internal/tracing/fields/fields.go` and describe the metadata used to configure downstream handling. The declaration alone does not filter exports or establish storage, retention, or access controls.

| Classification | Description |
|----------------|-------------|
| `PublicPersonalData` | Data the user has made public (e.g. GitHub username) |
| `SystemMetadata` | Non-personal system/environment metadata |
| `CallstackOrException` | Stack traces and exception details |
| `CustomerContent` | Customer-authored content such as files, prompts, or messages. Avoid collecting it; GDPR processing drops it |
| `EndUserPseudonymizedInformation` | Pseudonymized user identifiers (hashed MACs, device IDs) |
| `OrganizationalIdentifiableInformation` | Organization-level identifiers (subscription IDs, tenant IDs) |

## Purposes

Each field is tagged with one or more purposes that govern its permitted use.

| Purpose | Description |
|---------|-------------|
| `FeatureInsight` | Understanding feature adoption and usage patterns |
| `BusinessInsight` | Business metrics (active users, organizations, growth) |
| `PerformanceAndHealth` | Performance monitoring, error rates, reliability |

## Hashing

Follow each field's value-handling rules below. Hashing helpers are in `cli/azd/internal/tracing/fields/key.go`.
Hashing changes representation, not classification.
Some fields record fixed values or validated identifiers raw. Unknown values may need to be omitted rather than hashed.

| Function | Behavior |
|----------|----------|
| `CaseInsensitiveHash(value string) string` | Lowercases, then SHA-256 hashes |
| `StringHashed(k AttributeKey, v string) attribute.KeyValue` | Creates an OTel attribute with a case-insensitive SHA-256 hash |
| `StringSliceHashed(k AttributeKey, v []string) attribute.KeyValue` | Hashes each element in a string slice independently |

Fields that are hashed:

- `project.template.id`
- `project.template.version`
- `project.name`
- `env.name`
- `exegraph.step.name` (embeds user-chosen service / layer names from `azure.yaml`)
- `exegraph.step.deps` (each entry is another step name and therefore embeds user-chosen identifiers)

`hooks.name` is never hashed. Matched built-in lifecycle names are recorded raw, and unknown or unmatched manual-command arguments are omitted.

Builder image/tag values are not emitted, either raw or hashed.
The builder setting still controls the build.

The environment data stores record a UUID-valued `ad.subscription.id` raw and hash a value that does not parse as a UUID.
Preserve this conditional handling in `pkg/environment/local_file_data_store.go` and `pkg/environment/storage_blob_data_store.go`.

## Data Pipeline

```
┌──────────────┐    ┌─────────────────────┐    ┌──────────────┐    ┌──────────────────┐
│  OTel Spans  │───▶│ App Insights        │───▶│  Disk Queue  │───▶│ Azure Monitor /  │
│  (in-process)│    │ Exporter (custom)   │    │  (~/.azd/)   │    │ Kusto            │
└──────────────┘    └─────────────────────┘    └──────────────┘    └──────────────────┘
                                                       │
                                                       ▼
                                               ┌──────────────┐
                                               │  telemetry   │
                                               │  upload cmd  │
                                               └──────────────┘
```

1. **Instrumentation**: Commands create OTel spans with attributes via `tracing.Start` and `SetUsageAttributes`.
2. **Resource policy**: A shared exporter wrapper replaces the provider resource with the canonical azd resource.
3. **Export**: A custom Application Insights exporter converts spans to App Insights envelopes.
4. **Queue**: Envelopes are written to disk under `~/.azd/telemetry/`.
5. **Upload**: The `azd telemetry upload` command (run as a background process) reads the queue and sends data to Azure Monitor.
6. **Analysis**: Data flows into Kusto tables for dashboards and analysis via LENS jobs and cooked tables.

## Telemetry Metadata Declarations

Runtime emission is separate from telemetry metadata. Repository tooling reads
explicit field and event declarations rather than inferring metadata from
arbitrary instrumentation calls. Raw attribute keys bypass that declaration
contract and are rejected by `TestNoRawTelemetryAttributes`
(`cli/azd/cmd/telemetry_test.go`).

### Resource attributes

Core azd telemetry has a fixed resource schema. Do not add fields through `OTEL_RESOURCE_ATTRIBUTES`, `OTEL_SERVICE_NAME`, or another OpenTelemetry resource detector.
The exporter boundary removes environment-provided resource fields from Application Insights, trace-file, and OTLP exports.
It does not filter span attributes or inspect extension `ReportUsage` values. Declare and validate those fields through their own contracts below.

### Field declaration contract

For a field to participate in telemetry metadata it must be:

- an **exported**, **package-level** `var` (not a `const`, not function-local, not unexported), and
- typed exactly **`AttributeKey`** (the struct declared in `fields.go`).

Repository tooling uses these `AttributeKey` members:

| `AttributeKey` member | Metadata |
|-----------------------|----------|
| `Key` | The dotted OTel key (a string literal, `attribute.Key("…")`, or a string const). |
| `Classification` | One of the six [Data Classifications](#data-classifications). |
| `Purpose` | One or more [Purposes](#purposes). |
| `Endpoint` | Identifier-handling metadata required by the selected classification. |
| `IsMeasurement` | `true` for numeric values (routed to the Measurements column); `false` (default) for Properties. |

Core field declarations live in `internal/tracing/fields`. First-party
extension declarations live in `extensions/telemetry/fields.go` and use the
same `AttributeKey` metadata model. Follow the declaration style in the owning
package; repository tests enforce the supported source forms. Field
declarations apply across events and are not tied to a single event.

An explicitly declared `Endpoint: "N/A"` is valid for `OrganizationalIdentifiableInformation`
when the field owner's identifier-handling assessment supports it. Structural acceptance does not establish approval coverage.

Track declaration changes, metadata deployment, and downstream verification separately using the [audit process](audit-process.md#retained-copies-and-rollout).

### Event declaration contract

For an event to participate in telemetry metadata its constant must be:

- an **exported** `const` with a **string** value in the `events` package, and
- named with a Go identifier that **contains the substring `Event`** (e.g. `PackBuildEvent`). A
  constant whose identifier omits `Event` is not included in repository metadata.

An identifier that **ends with `Prefix`** (e.g. `CommandEventPrefix`) registers a **prefix group**:
any emitted event name starting with that prefix is classified under it. Every other event constant
registers an exact event name. (Note: this `Event`/`Prefix` rule is about the Go **identifier**; the
string **value** still follows the `prefix.noun.verb` naming convention.)
