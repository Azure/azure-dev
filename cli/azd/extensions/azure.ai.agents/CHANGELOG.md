# Release History

<!-- cspell:ignore Deeksharma JerryYangKai kseager vebudumu yiliuTo Yimin -->

## 1.5.0 (2026-12-24)

### Breaking Changes

- [[#11217]](https://github.com/Azure/azure-dev/pull/11217) Remove support for inline `egressPolicy.mode` in hosted agent definitions; configure enforcement in the RAI policy referenced by `policies[].raiPolicyName` instead.
- [[#11217]](https://github.com/Azure/azure-dev/pull/11217) Fix `azd ai agent optimize deploy` to reject a latest remote agent version that still contains `egressPolicy.mode`; deploy a new version without that field before retrying.

### Bugs Fixed

- [[#11233]](https://github.com/Azure/azure-dev/pull/11233) Fix `azd ai agent doctor` to reject invalid Foundry project endpoints before connecting, report redirects without following them, and omit URL credentials, query strings, and fragments from diagnostics.

## 1.4.0 (2026-12-17)

### Features Added

- [[#11147]](https://github.com/Azure/azure-dev/pull/11147) Add hosted agent identity token protection via `egressPolicy.credentialRules` inline in `azure.yaml` or via a service-root `$ref` definition, sending `egress_policy` with the `EgressCredentialRules=V1Preview` header, validating policy settings, and surfacing redacted policy changes in deployment previews.

### Bugs Fixed

- [[#11047]](https://github.com/Azure/azure-dev/pull/11047) Fix `azd ai agent init` to avoid scaffolding or falling back to an ancestor project when a local `azure.yaml` or `azure.yml` cannot be read, returning a structured compatibility error when an older azd host omits project error reasons.
- [[#11128]](https://github.com/Azure/azure-dev/pull/11128) Fix `azd ai agent init` to stay scoped to the current working directory, reject running beneath an ancestor `azure.yaml` or `azure.yml` with recovery guidance instead of mutating or reusing the parent project, and require a local manifest or explicit init flags in `--no-prompt` mode before authentication.

### Other Changes

- [[#11181]](https://github.com/Azure/azure-dev/pull/11181) Update Go to v1.27.5, which honors `SSL_CERT_FILE` and `SSL_CERT_DIR` instead of the OS certificate store on Windows and macOS when set.

## 1.3.1 (2026-12-10)

### Bugs Fixed

- [[#11119]](https://github.com/Azure/azure-dev/pull/11119) Fix `azd ai agent add` for hosted source-container agents to default `language: docker` and `docker.remoteBuild: true` in `azure.yaml`, omitting `remoteBuild` when the Foundry project uses private networking (including via local `$ref` includes).
- [[#11097]](https://github.com/Azure/azure-dev/pull/11097) Fix copyable shell command hints across agent commands to quote arguments safely across POSIX shells, PowerShell, and `cmd.exe`, label POSIX-only fallbacks, and suppress commands containing control or invisible format characters.

### Other Changes

- [[#11075]](https://github.com/Azure/azure-dev/pull/11075) Add the `ext.agent.memory.snapshot` telemetry marker on `agent.phase.completed` events for hosted agent deployments with memory snapshots enabled.

## 1.3.0 (2026-12-03)

### Features Added

- [[#11025]](https://github.com/Azure/azure-dev/pull/11025) Add `azd ai agent tasks list` and `azd ai agent tasks show` to inspect hosted-agent Tasks with filtering, cursor pagination, and JSON or summary table output.
- [[#11066]](https://github.com/Azure/azure-dev/pull/11066) Make long-running agent invocation (`azd ai agent invoke --long-running`, `--no-wait`, and `azd ai agent invocations`) available without the preview flag.
- [[#11054]](https://github.com/Azure/azure-dev/pull/11054) Add `--goal` and `--target-model` to `azd ai agent optimize` for cost optimization, align requests and `Cost/task` output with the GA v1 API, and target the local agent project for `--config` runs. Thanks @Zyysurely for the contribution!

### Bugs Fixed

- [[#11000]](https://github.com/Azure/azure-dev/pull/11000) Fix non-HTTP deploy and agent errors to show actionable hints, validate and normalize `FOUNDRY_PROJECT_ENDPOINT` upfront, and scrub URL credentials and raw error bodies from errors and `--debug` logs.
- [[#10999]](https://github.com/Azure/azure-dev/pull/10999) Fix prompt-agent skill resolution to use only explicit `skills:` entries backed by sibling `azure.ai.skill` services, removing automatic `skills/` directory scanning.
- [[#10986]](https://github.com/Azure/azure-dev/pull/10986) Fix hosted-agent code packaging to always exclude `.env`, `.env.*`, `.azure/`, and `.git/` even when a custom `.agentignore` is present, warning during predeploy if explicit negation patterns re-include them.
- [[#10977]](https://github.com/Azure/azure-dev/pull/10977) Fix `azd deploy` allowing prompt agents to deploy before required Foundry projects or model deployments are provisioned, and show `azd up` or `azd deploy` in `azd ai agent init` next steps based on provisioning state.
- [[#10744]](https://github.com/Azure/azure-dev/pull/10744) Fix prompt-agent memory store creation to resolve `${VAR}` references and `AI_PROJECT_DEPLOYMENT_BINDINGS` for `memory.chatModel` and `memory.embeddingModel`, stopping before creation when a bound deployment is skipped.

### Other Changes

- [[#11027]](https://github.com/Azure/azure-dev/pull/11027) Improve `azd ai agent init` model selection across hosted and prompt agents to share a single `gpt-5.4-mini` default menu with catalog auto-picking and reject `--model-deployment` without an existing project upfront.

## 1.2.0 (2026-11-17)

### Features Added

- [[#10901]](https://github.com/Azure/azure-dev/pull/10901) Make Voice and prompt-voice agents available without the preview flag, including hosted Voice conversation engines and `invocations_ws`.

### Bugs Fixed

- [[#10878]](https://github.com/Azure/azure-dev/pull/10878) Fix Foundry environment reference discovery silently skipping unsupported shell operators and nested defaults; agent initialization now rejects them before writing project files.
- [[#10915]](https://github.com/Azure/azure-dev/pull/10915) Fix Bicep infrastructure exports to omit AKS-only resources and parameters when AKS hosting is not configured. Thanks @yiliuTo for the contribution!

### Other Changes

- [[#10971]](https://github.com/Azure/azure-dev/pull/10971) Raise the default model deployment capacity from 50 to 250, limited by SKU bounds and available quota.
- [[#10954]](https://github.com/Azure/azure-dev/pull/10954) Avoid unnecessary HTTP 409 responses when redeploying existing prompt agents.

## 1.1.0 (2026-11-12)

### Features Added

- [[#10743]](https://github.com/Azure/azure-dev/pull/10743) Export default Application Insights monitoring in Bicep and Terraform templates generated for new Foundry projects, with opt-in existing Application Insights connections for adopted projects. Thanks @kseager for the contribution!
- [[#10819]](https://github.com/Azure/azure-dev/pull/10819) Support private Application Insights monitoring for network-isolated Foundry projects, including hosted-agent Monitoring Metrics Publisher role grants during deployment. Thanks @kseager for the contribution!
- [[#10879]](https://github.com/Azure/azure-dev/pull/10879) Add Foundry Azure Policy preflight checks across agent initialization, deployment, and doctor diagnostics with Foundry Govern portal links.
- [[#10888]](https://github.com/Azure/azure-dev/pull/10888) Add actionable Foundry Govern guidance for runtime HTTP 403 Azure Policy denials during agent deployment and verify policy-assignment read access.
- [[#10894]](https://github.com/Azure/azure-dev/pull/10894) Add `--context-id` to `azd ai agent invoke` to resume earlier A2A conversations and surface returned context IDs, task IDs, and task states in default output. Thanks @adamra-msft for the contribution!

### Bugs Fixed

- [[#10865]](https://github.com/Azure/azure-dev/pull/10865) Fix missing extension `User-Agent` headers on direct remote agent invocation, lifecycle, and metadata requests while preserving skill attribution and custom client headers. Thanks @adamra-msft for the contribution!
- [[#10867]](https://github.com/Azure/azure-dev/pull/10867) Fix remote agent protocol selection and session management to validate against live Foundry endpoint metadata instead of local YAML definitions. Thanks @adamra-msft for the contribution!
- [[#10887]](https://github.com/Azure/azure-dev/pull/10887) Fix Foundry project and Azure OpenAI endpoint resolution for accounts with custom subdomains across agent initialization, adoption, infrastructure export, and doctor checks.

## 1.0.0 (2026-11-05)

### Breaking Changes

- [[#10813]](https://github.com/Azure/azure-dev/pull/10813) Require `AZD_ALPHA_ENABLE_AGENTS_RBAC_WARNINGS=true` to retain developer RBAC warnings in final deployment output and JSON messages while keeping role checks and automatic role assignment enabled.
- [[#10792]](https://github.com/Azure/azure-dev/pull/10792) Align registry provisioning with source-build behavior: a bare `image` no longer suppresses registry creation, so use `docker.imagePassthrough: true` or the supported `AZD_AGENT_SKIP_ACR=true` setting with a nonempty image for prebuilt deployment.

### Features Added

- [[#10809]](https://github.com/Azure/azure-dev/pull/10809) Add terminal-only local A2A 0.3 agent execution and invocation without launching Inspector, including custom ports and JSON or streaming output.
- [[#10760]](https://github.com/Azure/azure-dev/pull/10760) Add config-driven skill optimization from traces, candidate inspection, per-skill publication outcomes, and report downloads without automatically applying or deploying generated skills. Thanks @vebudumu for the contribution!

### Bugs Fixed

- [[#10559]](https://github.com/Azure/azure-dev/pull/10559) Reject invalid hosted-agent resource settings before deployment or local startup instead of silently substituting defaults.
- [[#10815]](https://github.com/Azure/azure-dev/pull/10815) Fix agent deployment failing with HTTP 403 on newly provisioned projects by waiting for Foundry User role assignments to propagate.
- [[#10832]](https://github.com/Azure/azure-dev/pull/10832) Fix new-project Bicep exports failing to compile because referenced registry and Foundry project modules were missing. Thanks @yiliuTo for the contribution!
- [[#10838]](https://github.com/Azure/azure-dev/pull/10838) Fix skill optimization trace connections to use the service-supported `application_insights` type. Thanks @vebudumu for the contribution!

### Other Changes

- [[#10836]](https://github.com/Azure/azure-dev/pull/10836) Remove extension-wide Preview and Beta labels from command help and extension descriptions while preserving notices for independently gated features.

## 1.0.0-beta.23 (2026-10-29)

### Features Added

- [[#10182]](https://github.com/Azure/azure-dev/pull/10182) Expose `--harness` for `azd ai agent init`.

### Bugs Fixed

- [[#10561]](https://github.com/Azure/azure-dev/pull/10561) Fix A2A 0.3 invocation output to show completed task answers instead of generic lifecycle messages.
- [[#10715]](https://github.com/Azure/azure-dev/pull/10715) Fix prompt-agent deployment and invocation accepting invalid paths or modules in later infrastructure layers after an earlier layer matches.
- [[#10553]](https://github.com/Azure/azure-dev/pull/10553) Fix hosted-agent activation failure and timeout diagnostics to identify the attempted version and clarify that a timeout does not confirm deployment failure.
- [[#10675]](https://github.com/Azure/azure-dev/pull/10675) Fix developer RBAC warnings disappearing from final deployment output, including JSON output and deployments that later fail.

## 1.0.0-beta.22 (2026-10-23)

### Breaking Changes

- [[#10631]](https://github.com/Azure/azure-dev/pull/10631) Replace singular `toolbox` declarations with the plural `toolboxes` list and reject the former spelling with migration guidance.
- [[#10640]](https://github.com/Azure/azure-dev/pull/10640) Require separate opt-ins for managed harness, voice, and long-running invocation previews through `AZD_ALPHA_ENABLE_AGENTS_MANAGED_HARNESS=true`, `AZD_ALPHA_ENABLE_AGENTS_VOICE=true`, and `AZD_ALPHA_ENABLE_AGENTS_LONG_RUNNING=true`, respectively.
- [[#10660]](https://github.com/Azure/azure-dev/pull/10660) Replace legacy `azd ai agent eval` workflows with migration guidance to `azd ai eval` from the `azure.ai.evaluations` extension. Thanks @Zyysurely for the contribution!
- [[#10660]](https://github.com/Azure/azure-dev/pull/10660) Remove legacy agent evaluation configuration from optimization and require a standalone optimization API request for `--config`, using `--eval` or `--eval-config` to reuse evaluation configuration. Thanks @Zyysurely for the contribution!

### Features Added

- [[#10515]](https://github.com/Azure/azure-dev/pull/10515) Add Voice Agent telephony deployment through GA binding APIs with safe reconciliation of existing bindings and transfer targets.
- [[#10660]](https://github.com/Azure/azure-dev/pull/10660) Update agent optimization to the GA v1 API and add evaluation service selection through `--eval` and `--eval-config`, including file-backed definitions. Thanks @Zyysurely for the contribution!

### Bugs Fixed

- [[#10563]](https://github.com/Azure/azure-dev/pull/10563) Fix adopted prompt agents to use each environment's selected model deployments during deployment and invocation, including after infrastructure ejection.
- [[#10563]](https://github.com/Azure/azure-dev/pull/10563) Fix `azd ai agent init --model-deployment` to replace the selected template deployment without provisioning the original and reject ambiguous or conflicting model selectors before writing project files.
- [[#10631]](https://github.com/Azure/azure-dev/pull/10631) Fix prompt-agent deployment to attach every declared toolbox with an authenticated Foundry project connection instead of ignoring references or failing invocation with HTTP 401.
- [[#10651]](https://github.com/Azure/azure-dev/pull/10651) Fix Copilot harness initialization to use live region policies with embedded fallback, including support for West US and Central US.
- [[#10651]](https://github.com/Azure/azure-dev/pull/10651) Fix generated and adopted Copilot harness initialization to reject mismatched project and model deployment locations before model selection.
- [[#10526]](https://github.com/Azure/azure-dev/pull/10526) Fix initialization to always show a shell-safe `cd` hint when scaffolding into a subdirectory, including folders that already exist.
- [[#10502]](https://github.com/Azure/azure-dev/pull/10502) Fix legacy agent projects to honor per-environment `AI_PROJECT_DEPLOYMENTS` settings and prompt for model deployments in a new environment while preserving YAML defaults in no-prompt mode.
- [[#10660]](https://github.com/Azure/azure-dev/pull/10660) Fix optimization candidate application and deployment to preserve baseline tools, skills, and explicit empty values. Thanks @Zyysurely for the contribution!

### Other Changes

- [[#10548]](https://github.com/Azure/azure-dev/pull/10548) Add step-level timing telemetry to `azd ai agent init` to help diagnose slow initialization without recording user input or resource names.
- [[#10571]](https://github.com/Azure/azure-dev/pull/10571) Update the minimum supported azd version to `1.37.0`.
- [[#10683]](https://github.com/Azure/azure-dev/pull/10683) Read preview opt-ins only from the extension process environment and list the supported switches in root help.

## 1.0.0-beta.21 (2026-10-19)

### Features Added

- [[#10511]](https://github.com/Azure/azure-dev/pull/10511) Add Microsoft Copilot preview harness and toolset names while retaining legacy GitHub Copilot definitions.

### Bugs Fixed

- [[#10462]](https://github.com/Azure/azure-dev/pull/10462) Fix hosted-agent resource errors to identify the affected service, effective CPU and memory settings, and deployment retry guidance.
- [[#10320]](https://github.com/Azure/azure-dev/pull/10320) Fix post-deployment evaluation setup guidance to appear only when no evaluation service is declared and remain visible when local README guidance is shown.

### Other Changes

- [[#10467]](https://github.com/Azure/azure-dev/pull/10467) Move saved agent runtime state to extension-owned files with automatic legacy-state migration and cross-process locking to prevent lost updates.
- [[#10511]](https://github.com/Azure/azure-dev/pull/10511) Update Copilot requests to use the Microsoft Copilot preview service contract, requiring the corresponding service rollout.

## 1.0.0-beta.20 (2026-10-15)

### Features Added

- [[#10408]](https://github.com/Azure/azure-dev/pull/10408) Add schema and agent-kind validation for file-backed agent definitions, rejecting entry files outside the project.
- [[#10410]](https://github.com/Azure/azure-dev/pull/10410) Add dependency planning for file-backed agents across Projects, Connections, Toolboxes, Skills, and hosted Voice services while preserving unrelated dependencies.
- [[#10411]](https://github.com/Azure/azure-dev/pull/10411) Add agent service declaration planning that preserves unrelated authored fields and stores project-relative definition references.
- [[#10412]](https://github.com/Azure/azure-dev/pull/10412) Add `azd ai agent add <name> --file <path>` to add or update file-backed agent services in an existing project without rewriting unchanged configuration.
- [[#10366]](https://github.com/Azure/azure-dev/pull/10366) Add read-only hosted-agent configuration comparison through `azd deploy --preview`, with grouped text and JSON changes and credential protection. Thanks @Siglud for the contribution!

### Bugs Fixed

- [[#10397]](https://github.com/Azure/azure-dev/pull/10397) Fix prompt-agent services rejecting local JSON root `$ref` definitions.
- [[#10409]](https://github.com/Azure/azure-dev/pull/10409) Fix prompt-agent Connection references to resolve by service key or effective resource name and use the matching service for deployment dependencies.
- [[#10425]](https://github.com/Azure/azure-dev/pull/10425) Fix remote OpenAPI discovery creating extra Foundry sessions by binding metadata requests to the completed invocation's session.
- [[#10445]](https://github.com/Azure/azure-dev/pull/10445) Fix initialization prompts advertising an unavailable `?` hint by displaying environment-variable storage guidance before input.
- [[#10441]](https://github.com/Azure/azure-dev/pull/10441) Fix Voice Agent reads to use the stable API contract without the preview feature header.
- [[#10395]](https://github.com/Azure/azure-dev/pull/10395) Fix deployment for users without role-assignment permission by checking developer access during predeploy and treating denied grants as warnings.
- [[#10395]](https://github.com/Azure/azure-dev/pull/10395) Fix teardown failing when deployed prompt-agent instructions or skills are no longer valid locally.
- [[#10450]](https://github.com/Azure/azure-dev/pull/10450) Fix generated GitHub Copilot harness initialization selecting unsupported Foundry regions.
- [[#10470]](https://github.com/Azure/azure-dev/pull/10470) Fix adopted GitHub Copilot harness templates, including referenced definitions, selecting unsupported Foundry projects or regions.
- [[#10366]](https://github.com/Azure/azure-dev/pull/10366) Fix agent deployment silently dropping list-valued metadata tags. Thanks @Siglud for the contribution!
- [[#9878]](https://github.com/Azure/azure-dev/pull/9878) Fix hosted code-agent deployment to read `AZURE_LOCATION` from the CI process environment when it is absent from the azd environment.

### Other Changes

- [[#10391]](https://github.com/Azure/azure-dev/pull/10391) Improve post-initialization guidance by highlighting the `cd` command consistently with azd commands.

## 1.0.0-beta.19 (2026-10-08)

### Breaking Changes

- [[#10314]](https://github.com/Azure/azure-dev/pull/10314) Rename prompt-memory and GitHub Copilot toolset authoring properties to camelCase, maintaining consistency across properties and extensions, and reject the former snake_case spellings.

### Features Added

- [[#10313]](https://github.com/Azure/azure-dev/pull/10313) Add `--template`/`-t` as the canonical option for agent initialization templates while retaining `--manifest`/`-m` as a deprecated alias.
- [[#10276]](https://github.com/Azure/azure-dev/pull/10276) Increase the hosted-agent session idle timeout maximum to 240 minutes. Thanks @Deeksharma for the contribution!
- [[#10284]](https://github.com/Azure/azure-dev/pull/10284) Add kind-aware endpoint display and reporting for hosted, prompt, and voice agents while limiting endpoint and card updates to hosted agents.

### Bugs Fixed

- [[#9791]](https://github.com/Azure/azure-dev/pull/9791) Fix invocation moderation to require a field name for `textField` so output screening is not silently skipped. Thanks @amitbhave10 for the contribution!
- [[#10283]](https://github.com/Azure/azure-dev/pull/10283) Fix Doctor and lifecycle checks to validate agent definitions according to their agent kind.

### Other Changes

- [[#10072]](https://github.com/Azure/azure-dev/pull/10072) Add operation classifications to existing agent usage telemetry.
- [[#10236]](https://github.com/Azure/azure-dev/pull/10236) Add usage telemetry for selected remote agent invocation protocols and modes.

## 1.0.0-beta.18 (2026-09-30)

### Breaking Changes

- [[#10137]](https://github.com/Azure/azure-dev/pull/10137) Require runtime agent definitions in `azure.yaml` or through an explicit root `$ref`, rejecting `AGENT_DEFINITION_PATH`, nested agent `config:` blocks, and implicit standalone-file discovery.
- [[#10140]](https://github.com/Azure/azure-dev/pull/10140) Require unified `azure.yaml` project documents for agent initialization and remove standalone manifest adoption and the `sample list --type agent` filter.
- [[#10164]](https://github.com/Azure/azure-dev/pull/10164) Remove legacy AgentManifest support from diagnostics and next-step guidance; move agent definitions to direct `azure.yaml` service properties or an explicit root `$ref`.
- [[#10218]](https://github.com/Azure/azure-dev/pull/10218) Require azd `>=1.34.2`.

### Features Added

- [[#10106]](https://github.com/Azure/azure-dev/pull/10106) Add `azd ai agent state-stores` commands to inspect existing stores and list, read, set, and delete their JSON items.
- [[#10127]](https://github.com/Azure/azure-dev/pull/10127) Add project managed identity storage-permission diagnostics to `azd ai agent doctor` for Storage connections bound to the project capability host. Thanks @Yimin-Jin for the contribution!

### Bugs Fixed

- [[#10152]](https://github.com/Azure/azure-dev/pull/10152) Fix local Activity Playground routing to use `/activity/messages` for current protocols while preserving `/api/messages` for legacy v1 agents.

## 1.0.0-beta.17 (2026-09-24)

### Features Added

- [[#10030]](https://github.com/Azure/azure-dev/pull/10030) Delegate Foundry project and model deployment authoring to the `azure.ai.projects` extension while preserving agent initialization and adoption flows.
- [[#10155]](https://github.com/Azure/azure-dev/pull/10155) Add versioned skill references to prompt-agent manifests while preserving string shorthand for local skills.

### Bugs Fixed

- [[#10056]](https://github.com/Azure/azure-dev/pull/10056) Fix `--new-session` to also start a new conversation for local and remote Responses invocations.
- [[#10134]](https://github.com/Azure/azure-dev/pull/10134) Fix prompt-agent invocation, including GitHub Copilot harness agents, to use Foundry conversations instead of previous response IDs.
- [[#10159]](https://github.com/Azure/azure-dev/pull/10159) Fix `azd ai agent optimize deploy --candidate` for prompt agents, including GitHub Copilot harness agents. Thanks @YoYoJa for the contribution!

### Other Changes

- [[#10057]](https://github.com/Azure/azure-dev/pull/10057) Improve `azd ai agent` help formatting, examples, and environment guidance. Thanks @Siglud for the contribution!
- [[#10114]](https://github.com/Azure/azure-dev/pull/10114) Update gRPC to v1.83.2
- [[#10128]](https://github.com/Azure/azure-dev/pull/10128) Update OpenTelemetry Go to v1.45.0

## 1.0.0-beta.16 (2026-09-17)

### Breaking Changes

- [[#9997]](https://github.com/Azure/azure-dev/pull/9997) Rename the Agent toolbox and connection composition commands to `azd ai agent toolbox add` and `azd ai agent connection add`, and replace standalone Agent deployment with `azd deploy <service>`. Thanks @JerryYangKai for the contribution!
- [[#9948]](https://github.com/Azure/azure-dev/pull/9948) Replace the hosted Voice `modelType` and `targetAgent` configuration with `conversationEngine` to match the service contract.

### Features Added

- [[#9890]](https://github.com/Azure/azure-dev/pull/9890) Make voice agent initialization, configuration, help, and discovery available as a public preview without an environment-variable gate.
- [[#9901]](https://github.com/Azure/azure-dev/pull/9901) Add Invocations protocol support to the shared `invocations show` and `invocations cancel` lifecycle commands.
- [[#10028]](https://github.com/Azure/azure-dev/pull/10028) Add platform latency diagnostics to supported remote agent invocations, enabled by default with a `--debug-latency=false` opt-out. Thanks @Yimin-Jin for the contribution!

### Bugs Fixed

- [[#10002]](https://github.com/Azure/azure-dev/pull/10002) Fix prompt-agent optimization to use the deployed agent as its baseline and apply candidate model, instructions, and matching function tools to `azure.yaml`. Thanks @YoYoJa for the contribution!

## 1.0.0-beta.15 (2026-09-10)

### Breaking Changes

- [[#9900]](https://github.com/Azure/azure-dev/pull/9900) Replace `azd ai agent invoke --background` and `--resumable`, plus the public `responses` command group, with unified `--long-running` and `invocations` lifecycle commands.

### Features Added

- [[#9805]](https://github.com/Azure/azure-dev/pull/9805) Add declarative `kind: prompt` services across agent initialization and lifecycle management.
- [[#9697]](https://github.com/Azure/azure-dev/pull/9697) Add hosted voice agent deployment with managed voice wrappers and configurable voice settings.
- [[#9804]](https://github.com/Azure/azure-dev/pull/9804) Add Foundry-side ACS and Twilio telephony bindings for prompt voice agents.
- [[#9905]](https://github.com/Azure/azure-dev/pull/9905) Prompt for a Foundry project name when agent initialization creates a new project.

### Bugs Fixed

- [[#9559]](https://github.com/Azure/azure-dev/pull/9559) Fix agent infrastructure ejection to reject concrete connection credentials and remove credentials from existing container registry endpoints.
- [[#9719]](https://github.com/Azure/azure-dev/pull/9719) Fix agent optimization to advance the local baseline after deploying a successful candidate. Thanks @YoYoJa for the contribution!
- [[#9808]](https://github.com/Azure/azure-dev/pull/9808) Fix remote agent invocation to detect the deployed protocol when the local agent definition is missing or stale.

## 1.0.0-beta.14 (2026-09-04)

### Breaking Changes

- [[#9781]](https://github.com/Azure/azure-dev/pull/9781) Change `azd ai agent add` to manage typed service dependencies from `azure.yaml` instead of editing agent definition files directly. Thanks @JerryYangKai for the contribution!

### Features Added

- [[#9703]](https://github.com/Azure/azure-dev/pull/9703) Add attached resumable Responses invocation through `azd ai agent invoke --resumable`.
- [[#9728]](https://github.com/Azure/azure-dev/pull/9728) Allow hosted agent session idle timeouts as low as 120 seconds. Thanks @Deeksharma for the contribution!
- [[#9735]](https://github.com/Azure/azure-dev/pull/9735) Add local Connection and Toolbox definitions with standalone deploy workflows and dependency-aware Agent deployment. Thanks @JerryYangKai for the contribution!
- [[#9789]](https://github.com/Azure/azure-dev/pull/9789) Update Digital Worker agent and Microsoft 365 publishing contracts with configurable permission scopes and access boundaries.

### Bugs Fixed

- [[#9720]](https://github.com/Azure/azure-dev/pull/9720) Make AI extension prompts deterministic in no-prompt mode so automation receives explicit results instead of interactive prompts.
- [[#9678]](https://github.com/Azure/azure-dev/pull/9678) Honor disabled Connection services before agent initialization and tool discovery.
- [[#9741]](https://github.com/Azure/azure-dev/pull/9741) Preserve connection audience and connector name during agent infrastructure synthesis.
- [[#9809]](https://github.com/Azure/azure-dev/pull/9809) Add unified Toolbox diagnostics to Doctor and next-step guidance.
- [[#9846]](https://github.com/Azure/azure-dev/pull/9846) Fix agent deploy and endpoint update from creating authorization defaults when configuration omits them.

### Other Changes

- [[#9825]](https://github.com/Azure/azure-dev/pull/9825) Update gRPC to v1.83.1 to address the GHSA-vp52-pcj8-j9qc security advisory.

## 1.0.0-beta.13 (2026-08-27)

### Features Added

- [[#9586]](https://github.com/Azure/azure-dev/pull/9586) Add support for private non-ACR registry connections when authoring and deploying hosted agents.
- [[#9634]](https://github.com/Azure/azure-dev/pull/9634) Update prompt voice agents to use the unified Agents API with versioned voice endpoints.
- [[#9655]](https://github.com/Azure/azure-dev/pull/9655) Add advanced prompt voice settings for audio, turn detection, modalities, tools, and service features.
- [[#9683]](https://github.com/Azure/azure-dev/pull/9683) Add editable Bicep and Terraform infrastructure ejection for existing Foundry projects while preserving ownership of existing resources.

### Bugs Fixed

- [[#9680]](https://github.com/Azure/azure-dev/pull/9680) Fix Doctor and next-step diagnostics for unified Foundry connections and invalid connection conditions.

### Other Changes

- [[#9726]](https://github.com/Azure/azure-dev/pull/9726) Add Microsoft Foundry Skill User-Agent attribution to extension requests when enabled.

## 1.0.0-beta.12 (2026-08-24)

### Features Added

- [[#9596]](https://github.com/Azure/azure-dev/pull/9596) Add invocation moderation configuration for RAI policies used with the `invocations` protocol.
- [[#9610]](https://github.com/Azure/azure-dev/pull/9610) Add end-to-end Digital Worker deployment, packaging, and Microsoft 365 publishing workflows.

### Bugs Fixed

- [[#9596]](https://github.com/Azure/azure-dev/pull/9596) Reject agent manifests that declare multiple `rai_policy` entries instead of silently discarding additional policies.
- [[#9679]](https://github.com/Azure/azure-dev/pull/9679) Prompt users to provision after agent initialization adds a standalone Foundry connection service.

## 1.0.0-beta.11 (2026-08-20)

### Features Added

- [[#9444]](https://github.com/Azure/azure-dev/pull/9444) Add the `max_concurrent_agent_runs` optimize YAML option to run agent evaluations in parallel.
- [[#9472]](https://github.com/Azure/azure-dev/pull/9472) Add `initialization_parameters` to evaluator configuration in optimize YAML files.
- [[#9612]](https://github.com/Azure/azure-dev/pull/9612) Support `sessionConfiguration.idleTimeoutSeconds` for hosted agent services in `azure.yaml`.

### Bugs Fixed

- [[#9563]](https://github.com/Azure/azure-dev/pull/9563) Fix Doctor and next-step guidance for toolboxes declared as standalone `azure.ai.toolbox` services.
- [[#9600]](https://github.com/Azure/azure-dev/pull/9600) Report local agent process failures instead of reporting that the agent stopped successfully.
- [[#9636]](https://github.com/Azure/azure-dev/pull/9636) Preserve actionable structured errors returned through nested azd host calls.

## 1.0.0-beta.10 (2026-08-13)

### Features Added

- [[#9332]](https://github.com/Azure/azure-dev/pull/9332) Add `azd ai agent pack` and `azd ai agent publish` commands for packaging and publishing Teams activity agents. Thanks @v1212 for the contribution!
- [[#9457]](https://github.com/Azure/azure-dev/pull/9457) Allow `azd ai agent init --infra` to add isolated Foundry infrastructure alongside existing project infrastructure by using layers.

### Bugs Fixed

- [[#9517]](https://github.com/Azure/azure-dev/pull/9517) Fix `azd ai agent monitor <agent-name>` outside an azd project while preserving project-aware resolution when available.
- [[#9531]](https://github.com/Azure/azure-dev/pull/9531) Fix inconsistent Doctor and next-step environment diagnostics across inline `azure.yaml`, deprecated `config:`, and legacy agent manifests.
- [[#9543]](https://github.com/Azure/azure-dev/pull/9543) Preserve specific Activity Agent deployment failures for endpoint, Azure Bot, and Teams channel operations. Thanks @jayzhang for the contribution!
- [[#9497]](https://github.com/Azure/azure-dev/pull/9497) Fix Activity Agent deployments to reuse the Azure Bot already bound to the agent identity and persist the resolved bot name. Thanks @jayzhang for the contribution!
- [[#9491]](https://github.com/Azure/azure-dev/pull/9491) Preserve actionable hosted-agent deployment errors and remediation guidance.

### Other Changes

- [[#9370]](https://github.com/Azure/azure-dev/pull/9370) Update agent guidance to use the renamed `azd extension update` command. Thanks @hyoshis for the contribution!

## 1.0.0-beta.9 (2026-08-06)

### Features Added

- [[#9079]](https://github.com/Azure/azure-dev/pull/9079) Add service-scoped environment support for Foundry agent services while preserving project-wide fallback behavior.
- [[#9366]](https://github.com/Azure/azure-dev/pull/9366) Add an `--inspector-port` option to `azd ai agent run` so multiple local agents can use separate Inspector ports.

### Bugs Fixed

- [[#9326]](https://github.com/Azure/azure-dev/pull/9326) Validate Foundry dependencies before creating an agent version and provide actionable guidance when resources are not ready.
- [[#9367]](https://github.com/Azure/azure-dev/pull/9367) Fix Foundry network environment references to apply shared defaults, escaping, and unresolved-variable validation consistently during synthesis.
- [[#9397]](https://github.com/Azure/azure-dev/pull/9397) Stop agent lifecycle hooks from rewriting user-authored `azure.yaml` while preserving resolved deployment defaults.
- [[#9404]](https://github.com/Azure/azure-dev/pull/9404) Fix `azd ai agent init` re-prompting for agent settings when an existing `azure.yaml` already defines the agent.
- [[#9407]](https://github.com/Azure/azure-dev/pull/9407) Allow `azd ai agent init --infra` to continue through existing projects without a Foundry service and reject unsupported infrastructure layouts before mutation.
- [[#9422]](https://github.com/Azure/azure-dev/pull/9422) Restrict unified manifest adoption in `azd ai agent init` to manifests that declare an `azure.ai.agent` service.
- [[#9438]](https://github.com/Azure/azure-dev/pull/9438) Clarify agent initialization output by naming the agent added to `azure.yaml`.
- [[#9439]](https://github.com/Azure/azure-dev/pull/9439) Validate hosted-agent environment variable names before deployment and report actionable errors for invalid names.

## 1.0.0-beta.8 (2026-07-30)

### Features Added

- [[#9314]](https://github.com/Azure/azure-dev/pull/9314) Add `max_stalls` early-stopping option to the prompt-optimization YAML config and API. When N consecutive full validation-set evaluations produce no improvement, the optimizer stops early to save cost. Omitting `max_stalls` uses the service default (5). This is a YAML-only setting; no CLI flag is exposed. Thanks @imatiach-msft for the contribution!
- [[#9327]](https://github.com/Azure/azure-dev/pull/9327) Default new agents to `invocations` protocol version `2.0.0` (previously `1.0.0`). Existing manifests that pin `1.0.0` are unaffected.

### Bugs Fixed

- [[#9365]](https://github.com/Azure/azure-dev/pull/9365) Fix error message suggesting the removed `azd ai agent project set` command; the suggestion now correctly directs to `azd ai project set` (provided by the `azure.ai.projects` extension).
- [[#9328]](https://github.com/Azure/azure-dev/pull/9328) Fix RAI policy validation error referencing the legacy `rai_policy_name` key instead of the unified `azure.yaml` key `raiPolicyName`.
- [[#9291]](https://github.com/Azure/azure-dev/pull/9291) Fix `azd ai agent init --infra` not generating infrastructure after unified-manifest adoption or bare-definition reuse, including when invoked below the project root.
- [[#9290]](https://github.com/Azure/azure-dev/pull/9290) Fix default agent init model still pointing to deprecated `gpt-4.1-mini`; the interactive model-selection default is now `gpt-5.4-mini`.
- [[#9212]](https://github.com/Azure/azure-dev/pull/9212) Fix `azd ai agent init` not prompting for unset `${VAR}` environment references in adopted Foundry service configuration; prompted values are now persisted to the active azd environment with credential-like inputs masked.
- [[#9211]](https://github.com/Azure/azure-dev/pull/9211) Fix `azd ai agent init` replacing the full service block when resolving container defaults, which discarded service hooks and image templates in `azure.yaml`.
- [[#9280]](https://github.com/Azure/azure-dev/pull/9280) Fix `azd ai agent init` not preserving executable permissions on downloaded `.sh` files.
- [[#9237]](https://github.com/Azure/azure-dev/pull/9237) Fix `azd ai agent run` ignoring `uv.lock`; locked Python agent projects now use `uv sync --locked` instead of falling through to pip.

## 1.0.0-beta.7 (2026-07-23)

### Features Added

- [[#9009]](https://github.com/Azure/azure-dev/pull/9009) `azd ai agent init` now offers `invocations_ws` as a selectable agent protocol (including for bring-your-own-image `--image` init), while `responses` remains the default.
- [[#9204]](https://github.com/Azure/azure-dev/pull/9204) Add `eastus`, `italynorth`, `uaenorth`, `southcentralus`, `switzerlandwest`, `ukwest`, `westeurope`, `westcentralus`, and `japanwest` to the list of supported hosted agent regions.

### Bugs Fixed

- [[#9149]](https://github.com/Azure/azure-dev/pull/9149) Fix `azd ai agent run` and `azd deploy` not consistently resolving agent definitions declared inline in `azure.yaml`, via the deprecated `config:` block, or through local `$ref` files.
- [[#9171]](https://github.com/Azure/azure-dev/pull/9171) Fix modern Python agent projects (using `pyproject.toml`) being incorrectly routed to container deployment and prompted for an unnecessary Azure Container Registry during code deploy.
- [[#9205]](https://github.com/Azure/azure-dev/pull/9205) Fix `azd deploy` failing with HTTP 403 when the signed-in user's role (for example a subscription-inherited Owner or Azure AI Developer) lacked Cognitive Services data-plane access; the deploy-time RBAC check now recognizes only roles that grant it and auto-assigns the Foundry User role when needed.
- [[#9225]](https://github.com/Azure/azure-dev/pull/9225) Fix `azd ai agent init` accepting stale Azure Container Registry connections from an existing Foundry project; init now validates discovered registries against ARM and clears missing ones instead of deferring the failure until publish.
- [[#9254]](https://github.com/Azure/azure-dev/pull/9254) Fix `azd ai agent doctor` failing valid projects whose agent definition is declared inline in `azure.yaml`; the definition check now uses the same resolver as run and deploy.
- [[#9264]](https://github.com/Azure/azure-dev/pull/9264) Fix `azd ai agent doctor` reporting a false pass for an inline or `$ref` agent definition with an unsupported kind; resolved non-hosted definitions are now validated, while valid `workflow` definitions still pass.

### Other Changes

- [[#9133]](https://github.com/Azure/azure-dev/pull/9133) Foundry project provisioning has moved to the `azure.ai.projects` extension. Update `azure.ai.agents` and `azure.ai.projects` together, since mixing versions can cause both extensions to register the same `microsoft.foundry` provider.

## 1.0.0-beta.6 (2026-07-16)

### Features Added

- [[#9046]](https://github.com/Azure/azure-dev/pull/9046) `azd provision` now creates Foundry connections declared as `host: azure.ai.connection` services in `azure.yaml` at provision time via the `microsoft.foundry` synthesizer, for both greenfield and brownfield projects. Connection category, target, authentication type, credentials, and metadata are all supported. `azd deploy` for `host: azure.ai.connection` services is now a no-op; provision is the single source of truth.
- [[#9107]](https://github.com/Azure/azure-dev/pull/9107) Add `centralus` region to the list of supported hosted agent regions.
- [[#8942]](https://github.com/Azure/azure-dev/pull/8942) `azd deploy` can now carry over the current hosted-agent session across deploys. When `AZD_AGENT_RESUME_SESSION_ON_DEPLOY` is set to a truthy value, the session is stopped before deploy and re-pointed at the newly deployed version so the next invocation resumes with its `/home/session` volume intact instead of minting a fresh session.

### Bugs Fixed

- [[#9114]](https://github.com/Azure/azure-dev/pull/9114) Fix `azd ai agent invoke` failing with "agent name is required" on brownfield projects where the hosted agent name is written inline in the `azure.ai.agent` service config rather than emitted as a deployed environment output. The agent name is now seeded from the inline/config definition, with the deployed environment variable retaining precedence.
- [[#9007]](https://github.com/Azure/azure-dev/pull/9007) Add a preflight validation check that detects an immutable resource-group region conflict before provisioning. When the target resource group already exists in a different region than `AZURE_LOCATION`, the check surfaces the mismatch during azd's validation phase with clear remediation guidance instead of a slow deploy-time ARM `InvalidResourceGroupLocation` error.

### Other Changes

- [[#9112]](https://github.com/Azure/azure-dev/pull/9112) Terraform infrastructure eject now synthesizes `azure.ai.connection` services into Foundry project connection resources, preserving their category, target, authentication type, credentials, and metadata.
- [[#9049]](https://github.com/Azure/azure-dev/pull/9049) Switch the `invocations_ws` agent endpoint from the preview dispatcher form to the GA path-based route. `azd deploy` now registers `AGENT_{KEY}_INVOCATIONS_WS_ENDPOINT` (and `azd ai agent show` displays `Endpoint (invocations_ws)`) as `wss://<account>.services.ai.azure.com/api/projects/<project>/agents/<agent>/endpoint/protocols/invocations_ws?api-version=v1`, carrying the project and agent as path segments to mirror the HTTP `invocations` route. The previous form embedded them as `project_name`/`agent_name` query parameters on a single literal `/api/projects/agents/...` path.
- [[#9103]](https://github.com/Azure/azure-dev/pull/9103) Pin internal azd module dependency to released version.

## 1.0.0-beta.5 (2026-07-09)

### Features Added

- [[#9043]](https://github.com/Azure/azure-dev/pull/9043) Add `--client-header` to `azd ai agent invoke` for sending custom `x-client-*` request headers in `"Name: Value"` format (repeatable). The responses and invocations protocols forward the `x-client-*` header family to the agent; other header names are rejected, and the flag is not supported with the `a2a` protocol (which does not propagate `x-client-*` headers). Managed headers (`Authorization`, `Content-Type`, user identity) always take precedence.
- [[#8939]](https://github.com/Azure/azure-dev/pull/8939) Add native support for the Activity protocol to `azd ai agent`. `azd ai agent init` can now scaffold an Activity-protocol agent (defaulting to the service-recommended version `2.0.0`), `azd deploy` provisions a companion Azure Bot Service registration authenticated with `BotServiceRbac` and prints Microsoft Teams setup guidance, and `azd down` tears the bot down. Both init-from-code and init-from-manifest flows are supported.
- [[#8983]](https://github.com/Azure/azure-dev/pull/8983) `azd ai agent run` now supports activity-protocol agents in a pure-local inner loop — no Foundry deploy, no Azure Bot, no Teams sideload required. An M365 Agents Playground integration is available for local testing. Thanks @v1212 for the contribution!
- [[#8989]](https://github.com/Azure/azure-dev/pull/8989) Add `a2a` protocol support to `azd ai agent invoke`. A plain message is wrapped in a JSON-RPC 2.0 `message/send` request, `--input-file` sends a complete JSON-RPC request, and `--output raw` dumps the response verbatim. A2A is remote-only (not available with `--local`).
- [[#9003]](https://github.com/Azure/azure-dev/pull/9003) Improve `azd ai agent optimize` with live-updating candidate rows, phase-aware progress indicators, azure.yaml inline/config agent detection, and `--output json` support for `optimize status`. Thanks @Zyysurely for the contribution!

### Bugs Fixed

- [[#9012]](https://github.com/Azure/azure-dev/pull/9012) Fix `azd ai agent run` failing with `Python 3.13+ is required` when a compatible Python is installed but not first on `PATH`. When falling back to `pip`, azd now probes multiple interpreters (including the Windows `py -3` launcher, which selects the newest installed Python 3) and checks each one's version, selecting the first that satisfies the runtime instead of hard-failing on whichever `python` appears first on `PATH`.
- [[#9044]](https://github.com/Azure/azure-dev/pull/9044) Fix `azd ai agent invoke --local` failing with `could not connect to localhost:<port>` when run immediately after `azd ai agent run`, because the agent's listener binds a few seconds after `run` starts. `invoke --local` now retries connection-refused errors with backoff for up to 60s, and `azd ai agent run` waits up to 90s (covering slow interpreter startup and agent-stack imports before the server binds) for the port to accept connections before printing its "Agent ready" signal.
- [[#9041]](https://github.com/Azure/azure-dev/pull/9041) Update RBAC callouts in developer role checks and `azd ai doctor` to use the renamed Foundry built-in role names (`Foundry User`, `Foundry Project Manager`, `Foundry Account Owner`; formerly `Azure AI User`/`Project Manager`/`Account Owner`). The suggested `az role assignment create` commands now reference the role by its GUID so they keep working regardless of the display-name rollout.
- [[#9022]](https://github.com/Azure/azure-dev/pull/9022) Fix `azd down` on a Foundry (`microsoft.foundry`) project failing outright without `--force`. It now prompts for confirmation (naming the resource group to be deleted, defaulting to "no") like the built-in Bicep provider, and only falls back to requiring `--force` when there is no interactive terminal (for example under `--no-prompt` or in CI).
- [[#8987]](https://github.com/Azure/azure-dev/pull/8987) Fix `azd ai agent init -m <manifest>` not prompting for the agent name. The prompt default and project folder are now derived from the manifest's `template.name` (falling back to the top-level `name`), matching the interactive and template flows.
- [[#8981]](https://github.com/Azure/azure-dev/pull/8981) Fix `azd ai agent init -m <azure.yaml> --deploy-mode container` not resolving a container registry when adopting a unified Foundry `azure.yaml` on an existing Foundry project, which made `azd deploy` fail with `could not determine container registry endpoint`. The deploy mode is now resolved before Foundry project setup, so a container agent wires `AZURE_CONTAINER_REGISTRY_ENDPOINT` (or is signaled to create one on provision) while code deploy and `--image` still skip ACR.
- [[#9051]](https://github.com/Azure/azure-dev/pull/9051) Fix `azd ai agent init` with "Use an existing Foundry project" not stamping the `endpoint:` field on the `azure.ai.project` service in `azure.yaml`, which caused `azd up` to provision a brand-new account/project instead of reusing the selected one.

### Other Changes

- [[#8866]](https://github.com/Azure/azure-dev/pull/8866) Remove `Foundry-Features: *=V1Preview` opt-in headers now that Foundry hosted-agents, code-agents, and toolbox APIs are GA.

## 1.0.0-beta.4 (2026-07-03)

### Bugs Fixed

- [[#8947]](https://github.com/Azure/azure-dev/pull/8947) Fix brownfield Foundry provisioning failing with `InvalidTemplate` when a deploy reconciled model deployments without creating a container registry. `projectName` is now always passed to the brownfield template, so the existing project reference stays valid on the non-ACR path.

## 1.0.0-beta.3 (2026-07-03)

### Features Added

- [[#8852]](https://github.com/Azure/azure-dev/pull/8852) Provision Foundry memory stores during `azd deploy`. Declare one or more memory stores under the agent service's `memoryStores` list in `azure.yaml` (with `chatModel`, `embeddingModel`, and optional extraction/retention `options`), and azd creates them in the Foundry project before deploying the agent. Provisioning is idempotent: existing stores are left unchanged, so deployments are safe to re-run. azd does not update an existing store; if a declared definition diverges from the live store, deploy warns which `azure.yaml` change(s) were not applied.
- [[#8952]](https://github.com/Azure/azure-dev/pull/8952) `azd ai agent init` now routes unified `azure.yaml` templates selected from the template picker through the Foundry adoption flow, so choosing one downloads the `azure.yaml` and its sibling files and scaffolds the project instead of failing while trying to `git clone` a file URL.

### Bugs Fixed

- [[#8941]](https://github.com/Azure/azure-dev/pull/8941) Fix hosted agent deploys failing for users who lack `Microsoft.Authorization/roleAssignments/write`: the extension no longer assigns the redundant `Azure AI User` role to each per-agent managed identity after deploy, since Microsoft Foundry now grants that permission internally. Thanks @m5i-work for the contribution!
- [[#8926]](https://github.com/Azure/azure-dev/pull/8926) Fix `--deploy-mode`, `--runtime`, and `--entry-point` being silently ignored when `azd ai agent init -m <azure.yaml>` adopts a unified Foundry `azure.yaml`; the flags now apply `code_configuration` to the agent service, and an explicit `--deploy-mode` overrides a sample's pre-configured deploy mode.
- [[#8933]](https://github.com/Azure/azure-dev/pull/8933) Fix `azd ai agent init -m <azure.yaml>` returning early after scaffolding without running subscription selection, Foundry project setup, or model deployment verification, which left an environment that could not provision without manual configuration.

## 1.0.0-beta.2 (2026-07-01)

### Bugs Fixed

- [[#8901]](https://github.com/Azure/azure-dev/pull/8901) Remove duplicate service-target provider claims from the `azure.ai.agents` extension manifest for hosts now owned by the split Foundry extensions (`azure.ai.projects`, `azure.ai.connections`, `azure.ai.toolboxes`). Thanks @huimiu for the contribution!
- [[#8586]](https://github.com/Azure/azure-dev/issues/8586) `azd ai agent files upload` now accepts `[agent] [file]` positional arguments, mirroring `azd ai agent invoke [agent] [message]`. The first positional is the agent name and the second is the file to upload (with a single positional, it is the file, or the agent when `--file/-f` already supplies the file). This fixes the previous trap where passing the agent name as the positional left the agent unset and, in multi-service projects without `-n/--agent-name`, hung silently on the interactive agent picker in non-TTY contexts.

## 1.0.0-beta.1 (2026-06-30)

### Features Added

- [[#8885]](https://github.com/Azure/azure-dev/pull/8885) `azd ai agent init -m <pointer>` now adopts a sample's unified `azure.yaml` as the project manifest when the pointer (local path or GitHub URL) resolves to one — that is, a manifest whose `services:` declare Foundry hosts (`azure.ai.project` / `azure.ai.agent` / `azure.ai.connection` / `azure.ai.toolbox`). The sample's `azure.yaml` and the files it references are placed at the project root via azd's native template adoption, and the services it already declares are not re-derived or duplicated under `src/<agent>/`. Pointing `-m` at an agent manifest (top-level `template:`) keeps the existing generate-from-manifest behavior, and adoption falls back to that path when a sample ships no `azure.yaml`. Adoption requires an empty target directory; adopting into a directory that already has a project `azure.yaml` is not yet supported.
- [[#8818]](https://github.com/Azure/azure-dev/pull/8818) `azd ai agent init` now writes each Foundry resource as its own `azure.yaml` service entry instead of bundling everything into the agent service. Model deployments become a single `azure.ai.project` service, each connection becomes an `azure.ai.connection` service, and each toolbox becomes an `azure.ai.toolbox` service, all wired to the agent through `uses:`. The `azure.ai.project`, `azure.ai.connection`, and `azure.ai.toolbox` hosts are now owned by their sibling extensions (`azure.ai.projects`, `azure.ai.connections`, `azure.ai.toolboxes`) as real deploy-time service targets. The agents extension no longer registers them as no-op hosts, and toolboxes are reconciled at `azd deploy` by the `azure.ai.toolbox` target rather than created during `azd provision`.
- [[#8780]](https://github.com/Azure/azure-dev/pull/8780) Add a `--call-id` flag to `azd ai agent invoke` that sends the `x-agent-foundry-call-id` header on `--local` invocations only. It is ignored for remote Foundry requests.
- [[#8879]](https://github.com/Azure/azure-dev/pull/8879) `azd deploy`/`azd up` now warn when two or more `azure.ai.agent` services resolve to the same Foundry agent `name`. Foundry identifies an agent by its name, so such services deploy to the same agent and overwrite each other; the warning names the colliding services so each can be given a unique name in `azure.yaml`. Deploy still proceeds.
- [[#8881]](https://github.com/Azure/azure-dev/pull/8881) Add `azd ai agent sessions stop <session-id>` to stop a running hosted agent session while preserving its persistent filesystem. Unlike `sessions delete`, the session is retained and can be resumed by a later invocation. Stopping an already-stopped session is idempotent and succeeds without error. Thanks @harsheet-shah for the contribution!
- [[#8869]](https://github.com/Azure/azure-dev/pull/8869) Add option to select an existing deployment when choosing a different model during `azd ai agent init`.
- [[#8874]](https://github.com/Azure/azure-dev/pull/8874) Increase default model deployment capacity from 10 to 50 for agents.
- [[#8754]](https://github.com/Azure/azure-dev/pull/8754) Add PR gate tests for the `azd ai agent` extension. Thanks @v1212 for the contribution!
- [[#8758]](https://github.com/Azure/azure-dev/pull/8758) Add live golden-path (Tier 2) pipeline for the `azd ai agent` extension. Thanks @v1212 for the contribution!
- [[#8788]](https://github.com/Azure/azure-dev/pull/8788) Migrate predeploy/postdeploy to service-level event handlers in the agents extension.
- [[#8890]](https://github.com/Azure/azure-dev/pull/8890) Bump `requiredAzdVersion` to `>=1.27.0` for all AI/Foundry extensions.

### Breaking Changes

- [[#8868]](https://github.com/Azure/azure-dev/pull/8868) `azd ai agent init` now defaults to **code deploy** (ZIP upload) instead of container deploy for Python and .NET projects. This affects `--no-prompt` runs without an explicit `--deploy-mode` flag. To preserve the previous behavior, pass `--deploy-mode container`. When code deploy is selected from a GitHub sample template, any Dockerfile and .dockerignore from the sample are removed from the scaffolded directory.
- [[#8780]](https://github.com/Azure/azure-dev/pull/8780) Replace the per-command Foundry isolation-key flags (`--user-isolation-key`, `--chat-isolation-key`, and the session-ownership `--isolation-key`) with a single `--user-identity` flag with no backward-compatible flag retention.

### Bugs Fixed

- [[#8883]](https://github.com/Azure/azure-dev/pull/8883) `azd up` now prompts for an Azure subscription and location when `AZURE_SUBSCRIPTION_ID` or `AZURE_LOCATION` is not set, matching core `azd up`, instead of failing. Under `--no-prompt` it still returns an actionable `azd env set ...` error. Fixes [[#8859]](https://github.com/Azure/azure-dev/issues/8859).
- [[#8880]](https://github.com/Azure/azure-dev/pull/8880) Fix ACR not created/linked for hosted container agents on existing Foundry projects. `azd provision` now connects to an existing Foundry project when the `azure.ai.project` service sets `endpoint:` (bring-your-own) instead of failing with a brownfield error, and `azd down` leaves a bring-your-own project in place because azd did not create it.
- [[#8769]](https://github.com/Azure/azure-dev/pull/8769) Reprompt on invalid agent name instead of crashing.
- [[#8770]](https://github.com/Azure/azure-dev/pull/8770) Avoid double agent service prompt in `azd ai agent invoke`.
- [[#8771]](https://github.com/Azure/azure-dev/pull/8771) Allow `--local` with a named agent in `azd ai agent invoke`.
- [[#8787]](https://github.com/Azure/azure-dev/pull/8787) Use venv for pip fallback in `azd ai agent run`.
- [[#8829]](https://github.com/Azure/azure-dev/pull/8829) Update container deploy schema to use `protocol_versions` and `container_configuration`. Thanks @v1212 for the contribution!
- [[#8867]](https://github.com/Azure/azure-dev/pull/8867) Fix placeholder warning to reference `azure.yaml` instead of `agent.yaml`.
- [[#8876]](https://github.com/Azure/azure-dev/pull/8876) Fix `azd ai agent init --image` azure.yaml output. Thanks @m5i-work for the contribution!
- [[#8789]](https://github.com/Azure/azure-dev/pull/8789) Update agent models to match TypeSpec definition.

## 0.1.41-preview (2026-06-19)

- [[#8731]](https://github.com/Azure/azure-dev/pull/8731) Improve the post-deploy `Next:` guidance with a stacked layout that puts each command on its own line above its description, adds a blank line between suggestions, and highlights `azd` commands. The new layout applies across deploy, `azd ai agent show`, `init`, and `doctor`. Thanks @therealjohn for the contribution!
- [[#8645]](https://github.com/Azure/azure-dev/pull/8645) Detect VNET-injected Foundry accounts during `azd ai agent init` and skip remote builds up front so hosted container agents use local builds without a failing remote-build attempt first. Thanks @m5i-work for the contribution!
- [[#8714]](https://github.com/Azure/azure-dev/pull/8714) Show a tracing disclaimer when `azd ai agent init` connects or adds an Application Insights connection. Thanks @therealjohn for the contribution!
- [[#8685]](https://github.com/Azure/azure-dev/pull/8685) Default `azd ai agent run` local Python virtual environments to Python >= 3.13 so local runs match the minimum supported Foundry runtime. Thanks @therealjohn for the contribution!
- [[#8732]](https://github.com/Azure/azure-dev/pull/8732) Update the Application Insights tracing disclaimer shown during `azd ai agent init` with revised wording and a `Learn more` link. Thanks @therealjohn for the contribution!

## 0.1.40-preview (2026-06-15)

- [[#8641]](https://github.com/Azure/azure-dev/pull/8641) Fix optimize/eval handling for array-valued mutations, resolve `dataset.local_uri` relative to the agent project, and align optimize test schema data with the current API format. Thanks @Zyysurely for the contribution!
- [[#8625]](https://github.com/Azure/azure-dev/pull/8625) Show server response timing after successful `azd ai agent invoke` calls, including total latency and time to first byte, while keeping failure and `--output raw` flows unchanged. Thanks @VBhadauria for the contribution!
- [[#8624]](https://github.com/Azure/azure-dev/pull/8624) Add Python bundled-mode guidance after `azd ai agent init` and block `azd deploy` with clear remediation when bundled dependencies were not installed into the source directory. Thanks @v1212 for the contribution!

## 0.1.39-preview (2026-06-11)

- [[#8602]](https://github.com/Azure/azure-dev/pull/8602) Support Foundry `${{...}}` server-side expressions during `azd ai agent` environment-variable expansion, so values that mix azd `${VAR}` references with Foundry `${{...}}` expressions (and `${VAR:-default}` forms) resolve correctly instead of being dropped. Thanks @huimiu for the contribution!
- [[#8589]](https://github.com/Azure/azure-dev/pull/8589) Align `azd ai agent optimize` and `eval` with the V2Preview optimization API, including snake_case payloads, the new `agent_optimization_jobs` endpoints, a required `optimization_model`, and a Strategy column in the results table. Thanks @Zyysurely for the contribution!
- [[#8576]](https://github.com/Azure/azure-dev/pull/8576) Add `azd ai agent code download` command to download (and optionally extract) the deployed source code of a code-based hosted agent, with SHA-256 verification. Thanks @v1212 for the contribution!
- [[#8574]](https://github.com/Azure/azure-dev/pull/8574) Add `azd ai agent endpoint show` command to display the live endpoint configuration, and warn before `azd ai agent endpoint update` applies a breaking authorization isolation-key-source change. Thanks @v1212 for the contribution!
- [[#8566]](https://github.com/Azure/azure-dev/pull/8566) Rename `azd ai agent eval init` to `eval generate` (keeping a hidden, deprecated `init`), honor the `-e`/`--environment` flag in optimize/eval flows, resolve relative `--dataset` paths against the current directory, and reconcile stale agent versions from the environment. Thanks @Zyysurely for the contribution!
- [[#8519]](https://github.com/Azure/azure-dev/pull/8519) Add `azd ai agent delete` command to delete a hosted agent and all of its versions, with `--force` to terminate active sessions. Thanks @v1212 for the contribution!

## 0.1.38-preview (2026-06-05)

- [[#8532]](https://github.com/Azure/azure-dev/pull/8532) Fix Agent Inspector auto-launch for slow-starting local agents by waiting for the local agent port instead of timing out after 30 seconds. Thanks @anchenyi for the contribution!
- [[#8529]](https://github.com/Azure/azure-dev/pull/8529) Update `azd ai agent init` to write a salted `AZURE_RESOURCE_GROUP` value to `.env`, reducing resource group collisions when recreating projects. Thanks @banrahan for the contribution!
- [[#8521]](https://github.com/Azure/azure-dev/pull/8521) Add generic `policies` (`rai_policy`) support to the `agent.yaml` manifest for hosted agents so users can attach governance policies via `rai_policy_name`. Thanks @amitbhave10 for the contribution!
- [[#8522]](https://github.com/Azure/azure-dev/pull/8522) Fix `azd ai agent init` from a manifest in the current directory when the target project is created in a subdirectory. Thanks @v1212 for the contribution!

## 0.1.37-preview (2026-06-01)

- [[#8512]](https://github.com/Azure/azure-dev/pull/8512) Normalize connection auth `AgenticIdentity` values to the ARM-required `AgenticIdentityToken`.
- [[#8508]](https://github.com/Azure/azure-dev/pull/8508) Add `Foundry-Features: HostedAgents=V1Preview` on all Foundry data-plane endpoint requests to prevent preview feature failures.
- [[#8488]](https://github.com/Azure/azure-dev/pull/8488) Add a resource-token salt to avoid 404 failures when recreating AI agents.

## 0.1.36-preview (2026-05-30)

- [[#8500]](https://github.com/Azure/azure-dev/pull/8500) workaround: api-version query param for non-conformant openai agent endpoints

## 0.1.35-preview (2026-05-29)

- [[#8406]](https://github.com/Azure/azure-dev/pull/8406) Add `--output raw` (`-o raw`) flag to `azd ai agent invoke` to dump the unmodified server response (status line, headers, and body verbatim) to stdout. Useful for debugging server behavior and inspecting response headers such as the agent version. Friendly summary lines (`Session:`, `Invocation:`, `Trace ID:`, `Version:`) are suppressed in raw mode.
- [[#8403]](https://github.com/Azure/azure-dev/pull/8403) Add `invocations_ws` as a displayable agent protocol. `azd deploy` now registers the callable Foundry data-plane WebSocket URL (`wss://<account>.services.ai.azure.com/api/projects/agents/endpoint/protocols/invocations_ws?api-version=v1&project_name=<project>&agent_name=<agent>`) as `AGENT_{KEY}_INVOCATIONS_WS_ENDPOINT`, and `azd ai agent show` displays it as `Endpoint (invocations_ws)`. Previously, `invocations_ws` agents fell back to the legacy resource URL labeled `Endpoint (Agent)`.
- [[#8358]](https://github.com/Azure/azure-dev/pull/8358) Add full OAuth2 fields and connector-name support to `azd ai agent connection create`, including validation for managed-connector vs bring-your-own OAuth2 flows.
- [[#8326]](https://github.com/Azure/azure-dev/pull/8326) Reuse an existing local `agent.yaml` definition during `azd ai agent init` instead of prompting to overwrite or failing in no-prompt mode.
- [[#8364]](https://github.com/Azure/azure-dev/pull/8364) Adapt `azd ai agent optimize` to the updated optimize service request/response contract, including the new `optimizationConfig` model.
- [[#8389]](https://github.com/Azure/azure-dev/pull/8389) Honor `.azdignore` during `azd ai agent init` template and manifest materialization flows.
- [[#8378]](https://github.com/Azure/azure-dev/pull/8378) Update environment-variable parsing behavior for `azd ai agent run`.
- [[#8394]](https://github.com/Azure/azure-dev/pull/8394) Remove the broken `doctor` model-deployments check that produced false failures from manifest alias names.
- [[#8393]](https://github.com/Azure/azure-dev/pull/8393) Improve post-init/run `Next:` guidance for toolbox scenarios and standardize local invoke examples.
- [[#8398]](https://github.com/Azure/azure-dev/pull/8398) Add `germanywestcentral` and `canadaeast` to the hosted-agent supported regions list.
- [[#8400]](https://github.com/Azure/azure-dev/pull/8400) Show connection metadata key/value pairs in `azd ai agent connection show` table output.
- [[#8405]](https://github.com/Azure/azure-dev/pull/8405) Fix YAML tags to use snake_case (`agent_endpoint`, `agent_card`) so agent endpoint settings are correctly loaded from `agent.yaml`.
- [[#8363]](https://github.com/Azure/azure-dev/pull/8363) Allow `azd ai agent init --no-prompt` to defer Azure/model setup when Azure context variables are missing.
- [[#8347]](https://github.com/Azure/azure-dev/pull/8347) Use `api-version=v1` for hosted agent endpoint protocol and session requests.
- [[#8422]](https://github.com/Azure/azure-dev/pull/8422) Remove the hardcoded code-deploy region allowlist and use dynamic hosted-agent region resolution.
- [[#8392]](https://github.com/Azure/azure-dev/pull/8392) Improve optimize config YAML deserialization/UX and align generation endpoint calls to `2025-11-15-preview`.
- [[#8426]](https://github.com/Azure/azure-dev/pull/8426) Add opinionated defaults for manifest-driven `azd ai agent init -m` to reduce interactive prompts.
- [[#8441]](https://github.com/Azure/azure-dev/pull/8441) Fix hosted-agent deploy failures on `CreateAgentVersion` by including `Foundry-Features: HostedAgents=V1Preview` on v1 requests.
- [[#8479]](https://github.com/Azure/azure-dev/pull/8479) Add dependency on `azure.ai.inspector`, for handling with `azd ai agent run`.
- [[#8482]](https://github.com/Azure/azure-dev/pull/8482) Improve ACR publish error handling by classifying permission-denied failures and surfacing actionable RBAC/code-deploy remediation guidance.

### Breaking Changes
- [[#8210]](https://github.com/Azure/azure-dev/pull/8210) Update sample-based init flow to create a new folder during `azd ai agent init`.
- [[#8357]](https://github.com/Azure/azure-dev/pull/8357) Migrate connection CRUD commands from `azure.ai.agents` to the `azure.ai.connections` extension.

## 0.1.34-preview (2026-05-22)

- [[#8264]](https://github.com/Azure/azure-dev/pull/8264) Launch Agent Inspector automatically on `azd ai agent run`. Use `--no-inspector` to opt out. Requires the `azure.ai.inspector` extension.
- [[#8327]](https://github.com/Azure/azure-dev/pull/8327) Add `RemoteA2A` connection kind and expand auth type support for `azd ai agent connection create`, including OAuth2, user Entra token, project managed identity, and agentic identity token auth types.
- [[#8321]](https://github.com/Azure/azure-dev/pull/8321) Introduce `AZURE_AI_DEPLOYMENTS_LOCATION` to decouple model/project deployment location from resource group location (`AZURE_LOCATION`), fixing provisioning failures when a Foundry project and resource group are in different regions.
- [[#8324]](https://github.com/Azure/azure-dev/pull/8324) Add `--deploy-mode`, `--runtime`, `--entry-point`, and `--dep-resolution` flags to `azd ai agent init` for non-interactive code deploy support in CI/CD pipelines.
- [[#8198]](https://github.com/Azure/azure-dev/pull/8198) Add `azd ai agent doctor` diagnostics command with checks for project setup, environment variables, authentication, Foundry reachability, hosted agent status, and more. Add context-aware `Next:` guidance across init, run, invoke, show, and deploy-hook flows.
- [[#8306]](https://github.com/Azure/azure-dev/pull/8306) Add `azd ai agent eval` and `azd ai agent optimize` command families for evaluating and iteratively optimizing AI agents.
- [[#8332]](https://github.com/Azure/azure-dev/pull/8332) Add handling to update agent endpoint details when an agent is redeployed to a new endpoint.

## 0.1.33-preview (2026-05-21)

- [[#8299]](https://github.com/Azure/azure-dev/pull/8299) Don't fail `azd ai agent init` when Foundry agent existence checks error.
- [[#8298]](https://github.com/Azure/azure-dev/pull/8298) Use the selected agent name for service entry when resolving Foundry name conflicts.
- [[#8292]](https://github.com/Azure/azure-dev/pull/8292) Decouple Foundry project selection from model configuration during agent init.
- [[#8271]](https://github.com/Azure/azure-dev/pull/8271) Remove the 0.25 CPU option for hosted agents.
- [[#8266]](https://github.com/Azure/azure-dev/pull/8266) Add `azd ai agent sample list` and improve non-interactive `azd ai agent init`.
- [[#8245]](https://github.com/Azure/azure-dev/pull/8245) Rename the project endpoint environment variable to `FOUNDRY_PROJECT_ENDPOINT`.
- [[#8242]](https://github.com/Azure/azure-dev/pull/8242) Skip ACR creation and startup command configuration for code deploy.
- [[#8233]](https://github.com/Azure/azure-dev/pull/8233) Allow `azd ai agent invoke` to target specific versions.
- [[#8206]](https://github.com/Azure/azure-dev/pull/8206) Support header isolation keys for agent sessions.
- [[#8189]](https://github.com/Azure/azure-dev/pull/8189) Add naming safeguards for `azd ai agent init`.
- [[#7898]](https://github.com/Azure/azure-dev/pull/7898) Remove the hardcoded invoke suggestion from `azd ai agent run`.

### Breaking Changes

- [[#8293]](https://github.com/Azure/azure-dev/pull/8293) Remove deprecated runtimes (Python 3.11/3.12 and .NET 8/9) from `azd ai agent init`.
- [[#8243]](https://github.com/Azure/azure-dev/pull/8243) Migrate project endpoint commands to the new scaffold.

## 0.1.32-preview (2026-05-18)

- [[#8223]](https://github.com/Azure/azure-dev/pull/8223) Add `.agentignore` support for controlling which files are excluded from agent code-deploy ZIP packaging. Uses `.gitignore` syntax with sensible defaults generated during `azd ai agent init`.
- [[#8222]](https://github.com/Azure/azure-dev/pull/8222) Add post-init validation to check .NET runtime compatibility with project TargetFramework and show guidance when mismatched.
- [[#7865]](https://github.com/Azure/azure-dev/pull/7865) Improve `azd ai agent invoke` trace ID handling for consistent responses, including deduping comma-folded request IDs.
- [[#8184]](https://github.com/Azure/azure-dev/pull/8184) Default `azd ai agent show` output to table format.
- [[#8182]](https://github.com/Azure/azure-dev/pull/8182) Add guidance for deploying with private ACR images.
- [[#8181]](https://github.com/Azure/azure-dev/pull/8181) Increase timeout used by `azd ai agent invoke`.
- [[#8175]](https://github.com/Azure/azure-dev/pull/8175) Wait for deployed agents to reach active state before command completion.
- [[#8174]](https://github.com/Azure/azure-dev/pull/8174) Add `azd ai agent connection` commands and credential resolution for local run. (will be removed in a future release)
- [[#8162]](https://github.com/Azure/azure-dev/pull/8162) Add `azd ai agent project` commands for managing Foundry project endpoints. (will be removed in a future release)
- [[#8161]](https://github.com/Azure/azure-dev/pull/8161) Add .NET code deploy support (dotnet 8/9/10 runtimes).
- [[#8146]](https://github.com/Azure/azure-dev/pull/8146) Support code deploy zip uploads.
- [[#8104]](https://github.com/Azure/azure-dev/pull/8104) Add support for deploying from an existing ACR image.
- [[#8075]](https://github.com/Azure/azure-dev/pull/8075) Show featured templates first during `azd ai agent init`.

## 0.1.31-preview (2026-05-07)

- [[#8096]](https://github.com/Azure/azure-dev/pull/8096) Fix for bug introduced with #8034. Properly storing root agent endpoint since sessions are independent of protocol.
- [[#8038]](https://github.com/Azure/azure-dev/pull/8038) Fix MCP tool field mapping to correctly include `url` values from tool definitions. Fixes mapping for toolbox tools to connections.

## 0.1.30-preview (2026-05-06)

- [[#8028]](https://github.com/Azure/azure-dev/pull/8028) Add `--agent-endpoint` flag to `azd ai agent invoke` to invoke a deployed agent from any directory without needing an azd project or environment. Thanks @antriksh30 for the contribution!
- [[#7999]](https://github.com/Azure/azure-dev/pull/7999) Add A2A endpoint protocol and agent card metadata support for agent deployments. Thanks @adamra-msft for the contribution!
- [[#8027]](https://github.com/Azure/azure-dev/pull/8027) Add playground URL and per-protocol endpoint URLs to `azd ai agent show` output. Thanks @Nathandrake229 for the contribution!
- [[#8034]](https://github.com/Azure/azure-dev/pull/8034) Move session and conversation ID tracking to the global azd user config, enabling session state to persist across directories and project relocations.
- [[#7947]](https://github.com/Azure/azure-dev/pull/7947) Fix `flag redefined` panics on `azd ai agent show`, `azd ai agent files list`, and `azd ai agent files stat` caused by duplicate `--output`/`-o` flag registration.
- [[#7968]](https://github.com/Azure/azure-dev/pull/7968) Fix agent templates URL used by `azd ai agent init` to use the correct `aka.ms` redirect after release.

### Breaking Changes

- [[#8040]](https://github.com/Azure/azure-dev/pull/8040) Remove prompt agent and `azureml://` registry support; prompt agent configurations in `azure.yaml` are no longer recognized.

## 0.1.29-preview (2026-04-30)

- [[#7984]](https://github.com/Azure/azure-dev/pull/7984) Fix `postdeployHandler` to skip post-deploy processing when the project has no hosted agent services, preventing errors on non-agent projects.
- [[#7974]](https://github.com/Azure/azure-dev/pull/7974) Update post-deploy output to display the agent invocation endpoint URL.
- [[#7966]](https://github.com/Azure/azure-dev/pull/7966) Update the `aka.ms` redirect URL used to fetch the agent templates list.
- [[#7921]](https://github.com/Azure/azure-dev/pull/7921) Update `azd ai agent init` to load agent templates from the unified awesome-azd `templates.json` manifest, filtered by the `extension.ai.agent` type discriminator.

## 0.1.28-preview (2026-04-28)

- [[#7930]](https://github.com/Azure/azure-dev/pull/7930) Fetch the hosted-agent supported regions list at runtime from a remote JSON manifest with an embedded fallback, replacing the hardcoded list; region data can now be updated without cutting an extension release.

## 0.1.27-preview (2026-04-22)

- [[#7880]](https://github.com/Azure/azure-dev/pull/7880) Remove ACR endpoint pre-check from the package step; packaging no longer fails early when `AZURE_CONTAINER_REGISTRY_ENDPOINT` is absent, allowing provisioning to create the registry first for new projects.

## 0.1.26-preview (2026-04-21)

- [[#7843]](https://github.com/Azure/azure-dev/pull/7843) When `azd ai agent init` uses an existing Azure AI project, set `USE_EXISTING_AI_PROJECT=true` so downstream Bicep provisioning skips creating the project, roles, and connections again.
- [[#7835]](https://github.com/Azure/azure-dev/pull/7835) Add validation for missing container registry endpoints in agent service configuration.
- [[#7790]](https://github.com/Azure/azure-dev/pull/7790) Improve `azd ai agent monitor` output: render each SSE log event as a single compact, color-coded line (`HH:MM:SS  <stream>  <message>`) with session-metadata events rendered as `session <state> (v<version>, last accessed: ...)`. Add `--utc` flag to display timestamps in UTC instead of local time, and `--raw` flag to preserve the previous raw SSE output.
- [[#7834]](https://github.com/Azure/azure-dev/pull/7834) Implement flexible timestamp parsing for `modified_time` values in JSON responses.

### Breaking Changes

- [[#7764]](https://github.com/Azure/azure-dev/pull/7764) Remove `container.scale` configuration (`minReplicas`/`maxReplicas`) from `azure.yaml`. Scale settings are no longer supported for hosted agents. Remove any `container.scale` section from your service configuration.

## 0.1.25-preview (2026-04-20)

- [[#7811]](https://github.com/Azure/azure-dev/pull/7811) Fix agent deployment RBAC checks to show warnings instead of blocking deployment when role assignment issues are encountered.
- [[#7808]](https://github.com/Azure/azure-dev/pull/7808) Add Azure AI Project Manager and Azure AI Account Owner as accepted roles in the developer RBAC role-assignment-write preflight check.
- [[#7807]](https://github.com/Azure/azure-dev/pull/7807) Fix `azd ai agent invoke` to use the correct endpoint for creating conversations.

## 0.1.24-preview (2026-04-17)

- [[#7765]](https://github.com/Azure/azure-dev/pull/7765) Improve invalid manifest error messaging to guide users to check for a required `template` field.
- [[#7763]](https://github.com/Azure/azure-dev/pull/7763) Fix developer RBAC pre-flight gaps by auto-assigning Azure AI User when missing, adding an explicit role-assignment-write check, and handling ABAC-enabled ACR registries.
- [[#7747]](https://github.com/Azure/azure-dev/pull/7747) Update agent identity RBAC resolution to read identity information from the agent version instead of relying on graph lookup.

### Breaking Changes

- [[#7741]](https://github.com/Azure/azure-dev/pull/7741) Remove `-e` shorthand for `--environment` on `azd ai agent init`; use `--environment` instead to avoid collision with azd global `-e/--environment`.

## 0.1.23-preview (2026-04-16)

- [[#7753]](https://github.com/Azure/azure-dev/pull/7753) Fix `azd ai agent init` to pass the current directory as a positional argument to `azd init`, resolving failures caused by a missing `cwd` assumption in the underlying azd call.
- [[#7729]](https://github.com/Azure/azure-dev/pull/7729) Fix `azd ai agent run` for .NET agents.
- [[#7574]](https://github.com/Azure/azure-dev/pull/7574) Add `azd ai agent sessions` command group for listing, creating, and deleting agent sessions; improve `azd ai agent files` commands with positional argument support; rename `--session` flag to `--session-id` across all commands.
- [[#7725]](https://github.com/Azure/azure-dev/pull/7725) Improve `--protocol` flag handling in `azd ai agent invoke` to correctly resolve the protocol when multiple protocols are configured.
- [[#7640]](https://github.com/Azure/azure-dev/pull/7640) Add toolbox (MCP) support: provision MCP toolbox connections via `FOUNDRY_TOOLBOX_*` environment variables and add OAuth connection fields (`authorizationUrl`, `tokenUrl`, `refreshUrl`, `scopes`, `audience`, `connectorName`) to connection resources in `azure.yaml`.
- [[#7614]](https://github.com/Azure/azure-dev/pull/7614) Fail fast on `azd ai agent init` when the user is not logged in, before any file-modifying operations begin.
- [[#7679]](https://github.com/Azure/azure-dev/pull/7679) Add `--protocol` flag to `azd ai agent invoke` to explicitly select between `responses` and `invocations` protocols when multiple are configured; return a clear error when `invocations` is requested but not enabled.
- [[#7675]](https://github.com/Azure/azure-dev/pull/7675) Add unit tests and testdata for the extension, covering agent YAML mapping, registry API helpers, API model serialization, and command utilities.

## 0.1.22-preview (2026-04-10)

- [[#7633]](https://github.com/Azure/azure-dev/pull/7633) Fix `azd ai agent init` to correctly set `AZURE_AI_MODEL_DEPLOYMENT_NAME` when initializing from a manifest, template, or `--model`/`--model-deployment` flags.
- [[#7635]](https://github.com/Azure/azure-dev/pull/7635) Fix `azd ai agent invoke` to persist an explicitly passed `--session-id` so that subsequent `azd ai agent monitor` calls can reuse the session without error.
- [[#7636]](https://github.com/Azure/azure-dev/pull/7636) Add positional argument support to `azd ai agent init`; passing a URL, manifest path, or source directory is now auto-disambiguated and equivalent to using `--manifest` or `--src`.
- [[#7645]](https://github.com/Azure/azure-dev/pull/7645) Fix `azd ai agent init -m` when adding to an existing azd project: reuse the Foundry project from the environment, show a message when an existing azd project is detected, and prompt to resolve service name collisions.

### Breaking Changes

- [[#7651]](https://github.com/Azure/azure-dev/pull/7651) Switch agent identity RBAC from a shared project-level identity to per-agent identities (`{account}-{project}-{agentName}-AgentIdentity`), add developer RBAC pre-flight checks before deploy, and remove Cognitive Services OpenAI User and Monitoring Metrics Publisher role assignments; set `AZD_AGENT_SKIP_ROLE_ASSIGNMENTS=true` to skip all role assignments in CI/CD environments.

## 0.1.21-preview (2026-04-09)

- [[#7484]](https://github.com/Azure/azure-dev/pull/7484) Detect an `agent.manifest.yaml` in the current directory and prompt to use it when running `azd ai agent init`.
- [[#7464]](https://github.com/Azure/azure-dev/pull/7464) Prompt for agent communication protocol (responses or invocations) when using `azd ai agent init` with local code.
- [[#7415]](https://github.com/Azure/azure-dev/pull/7415) Filter `azd ai agent init` prompts to only show locations and models supported for agent scenarios.
- [[#7410]](https://github.com/Azure/azure-dev/pull/7410) Fix `azd ai agent init --project-id` when `agent.yaml` does not contain a model resource.
- [[#7545]](https://github.com/Azure/azure-dev/pull/7545) Update agent endpoint handling to use the latest Foundry agent service endpoints.
- [[#7538]](https://github.com/Azure/azure-dev/pull/7538) Fix `azd ai agent invoke` streaming output to print each SSE data object on its own line.
- [[#7576]](https://github.com/Azure/azure-dev/pull/7576) Add validation to `azd ai agent init` to ensure the manifest path points to a file, not a directory.
- [[#7553]](https://github.com/Azure/azure-dev/pull/7553) Update `azd ai agent init` to stop writing `AZURE_AI_PROJECT_ENDPOINT` and `AZURE_OPENAI_ENDPOINT` to `agent.yaml`; `azd ai agent run` now translates `AZURE_AI_*` env vars to `FOUNDRY_*` equivalents for local agent processes.
- [[#7596]](https://github.com/Azure/azure-dev/pull/7596) Reduce noisy output during `azd ai agent init` by redirecting internal log statements to the debug log file; verbose details are now only visible when `--debug` is used.
- [[#7607]](https://github.com/Azure/azure-dev/pull/7607) Fix `azd ai agent init` container resource selection to save the chosen CPU/memory tier into `agent.yaml` and pre-select the existing tier on reruns; remove stale replica mention from post-init message.
- [[#7589]](https://github.com/Azure/azure-dev/pull/7589) Fix `azd ai agent init` to prompt for an existing Foundry project when the agent manifest contains no model resources.

## 0.1.20-preview (2026-04-02)

- [[#7422]](https://github.com/Azure/azure-dev/pull/7422) Add `/invocations` API support to `azd ai agent invoke`, enabling agents to accept arbitrary input passed directly to the agent.
- [[#7341]](https://github.com/Azure/azure-dev/pull/7341) Fix `azd ai agent init` writing unnecessary `scale` configuration for vnext-hosted agents, which is now skipped when vnext is enabled. Thanks @spboyer for the contribution!

## 0.1.19-preview (2026-03-31)

- [[#7327]](https://github.com/Azure/azure-dev/pull/7327) Fix `azd ai agent init` reruns to reuse an existing azd environment instead of failing when a previous attempt already created it.
- [[#7332]](https://github.com/Azure/azure-dev/pull/7332) Improve `azd ai agent init` performance when discovering existing Foundry projects, including faster `--project-id` validation.
- [[#7355]](https://github.com/Azure/azure-dev/pull/7355) Update generated Application Insights environment variables to reuse the selected connection and avoid redundant connection creation during deployment.
- [[#7373]](https://github.com/Azure/azure-dev/pull/7373) Fix `postdeploy` hook failures in projects without hosted agents so unrelated azd projects no longer error during deploy.

## 0.1.18-preview (2026-03-23)

- [[#7147]](https://github.com/Azure/azure-dev/pull/7147) Add `azd ai agent init` support for initializing from an agent template.

## 0.1.17-preview (2026-03-20)

- [[#7214]](https://github.com/Azure/azure-dev/pull/7214) Add ASCII art banner with Foundry branding and version info displayed at extension startup.
- [[#7217]](https://github.com/Azure/azure-dev/pull/7217) Update container settings to use discrete CPU and memory options, and remove min/max replicas prompts.

## 0.1.16-preview (2026-03-18)

- [[#7141]](https://github.com/Azure/azure-dev/pull/7141) Add `azd ai agent files` command group with `upload`, `download`, `list`, and `remove` subcommands for managing session-scoped files on hosted agent sandboxes.
- [[#7175]](https://github.com/Azure/azure-dev/pull/7175) Improve input validation, error handling, and path safety across the extension, including hardened path resolution, sensitive data redaction in error paths, and WebSocket origin validation.

### Breaking Changes

- [[#7181]](https://github.com/Azure/azure-dev/pull/7181) Update `azd ai agent show` and `azd ai agent monitor` commands to read agent name and version from the azd service entry, removing the requirement to pass them as parameters.

## 0.1.15-preview (2026-03-13)

- [[#7080]](https://github.com/Azure/azure-dev/pull/7080) Fix authentication failures (`AADSTS70043`/`AADSTS700082`) for multi-tenant and guest users by using `UserTenantId` for credential resolution

## 0.1.14-preview (2026-03-10)

- [[#7026]](https://github.com/Azure/azure-dev/pull/7026) Add `azd ai agent run` and `azd ai agent invoke` commands for running agents locally and invoking agents via a /responses call
- [[#6980]](https://github.com/Azure/azure-dev/pull/6980) Add `--model-deployment` parameter to `azd ai agent init` and fix agent init in copilot/CI scenarios
- [[#6979]](https://github.com/Azure/azure-dev/pull/6979) Detect and classify auth errors from azd core for improved error telemetry

## 0.1.13-preview (2026-03-04)

- [[#6957]](https://github.com/Azure/azure-dev/pull/6957) Fix unmarshal error during `azd ai agent init`

## 0.1.12-preview (2026-02-27)

- [[#6892]](https://github.com/Azure/azure-dev/pull/6892) Fix selected model check during `azd ai agent init` from code to correctly handle existing versus new model deployments
- [[#6909]](https://github.com/Azure/azure-dev/pull/6909) Add `AZURE_AI_PROJECT_ENDPOINT` to default agent environment variables and improve `AZURE_AI_MODEL_DEPLOYMENT_NAME` env var handling
- [[#6895]](https://github.com/Azure/azure-dev/pull/6895) Add `azd ai agent logs` and `azd ai agent status` commands for viewing agent run logs and deployment status
- [[#6901]](https://github.com/Azure/azure-dev/pull/6901) Add structured error handling with improved service error mapping for more informative error messages

## 0.1.11-preview (2026-02-24)

- [[#6828]](https://github.com/Azure/azure-dev/pull/6828) Add new "init from code" flow allowing users to run `azd ai agent init` without an existing project, template, or manifest
- [[#6867]](https://github.com/Azure/azure-dev/pull/6867) Add default model selection for the basic init flow

## 0.1.10-preview (2026-02-19)

- [[#6749]](https://github.com/Azure/azure-dev/pull/6749) Add "Choose a different model (all regions)" option during model selection recovery
- [[#6749]](https://github.com/Azure/azure-dev/pull/6749) Display quota availability info in model deployment prompts
- [[#6749]](https://github.com/Azure/azure-dev/pull/6749) Improve `AZURE_AI_PROJECT_ID` and deployment capacity validation

## 0.1.9-preview (2026-02-05)

- [[#6631]](https://github.com/Azure/azure-dev/pull/6631) Add support for downloading manifests from public repositories without authentication
- [[#6665]](https://github.com/Azure/azure-dev/pull/6665) Fix manifest download path handling when path contains slashes
- [[#6670]](https://github.com/Azure/azure-dev/pull/6670) Simplify `azd ai agent init` to use `--minimal` flag, reducing prompts
- [[#6672]](https://github.com/Azure/azure-dev/pull/6672) Block attempts to use extension with prompt agents (not yet supported)
- [[#6683]](https://github.com/Azure/azure-dev/pull/6683) Fix panic when parsing `agent.yaml` files without a `template` field
- [[#6693]](https://github.com/Azure/azure-dev/pull/6693) Fix unsafe DefaultAzureCredential usage
- [[#6695]](https://github.com/Azure/azure-dev/pull/6695) Display agent endpoint as plain text with documentation link instead of clickable hyperlink
- [[#6730]](https://github.com/Azure/azure-dev/pull/6730) Improve model selection handling when model is unavailable in current region

## 0.1.8-preview (2026-01-26)

- [[#6611]](https://github.com/Azure/azure-dev/pull/6611) Statically link the Linux amd64 binary for compatibility with older Linux versions

## 0.1.6-preview (2026-01-22)

- [[#6541]](https://github.com/Azure/azure-dev/pull/6541) Add metadata capability
- [[#6541]](https://github.com/Azure/azure-dev/pull/6541) Support `AZD_EXT_DEBUG=true` for debugging

## 0.1.5-preview (2026-01-12)

- [[#6468]](https://github.com/Azure/azure-dev/pull/6468) Add support for retrieving existing Application Insights connections when using `--project-id`
- [[#6482]](https://github.com/Azure/azure-dev/pull/6482) Improve `azd ai agent init -m` validation

## 0.1.4-preview (2025-12-15)

- [[#6326]](https://github.com/Azure/azure-dev/pull/6326) Fix correlation ID propagation and improve tracing for API calls
- [[#6343]](https://github.com/Azure/azure-dev/pull/6343) Improve `azd ai agent init` completion message to recommend `azd up` first
- [[#6344]](https://github.com/Azure/azure-dev/pull/6344) Rename `AI_FOUNDRY_PROJECT_APP_ID` environment variable to `AZURE_AI_PROJECT_PRINCIPAL_ID`
- [[#6366]](https://github.com/Azure/azure-dev/pull/6366) Fix manifest URL path when branch name contains "/"

## 0.1.3-preview (2025-12-03)

- Improve agent service debug logging via `AZD_EXT_DEBUG` env var and `--debug` flag

## 0.1.2-preview (2025-11-20)

- Update extension name and descriptions
- Update user facing text to use Microsoft Foundry

## 0.1.1-preview (2025-11-17)

- Fix min and max replicas not being set during agent deployment
- Fix `azd show` not displaying agent endpoint
- Polish user prompts and messages

## 0.1.0-preview (2025-11-14)

- Apply defaults instead of prompting in event handlers
- Process model resources as parameters
- Update env var generation to support multi-agent projects
- Polish error messages
- Improve local manifest handling
- Fix agent playground URL generation
- Fix panic when container settings is nil

## 0.0.7 (2025-11-13)

- Add prompting for container resources
- Add "preview" label to extension name and command descriptions
- Show agent playground URL post-deploy
- Support fetching ACR connections from existing AI Foundry projects
- Fix environment variable references
- Improve agent name validation

## 0.0.6 (2025-11-11)

- Add support for using existing AI model deployments
- Add `--project-id` flag for initializing using existing AI Foundry projects
- Fix agent definition handling for saved templates

## 0.0.5 (2025-11-06)

- Add support for tools
- Improve defaulting logic and --no-prompt support
- Fix remote build support

## 0.0.4 (2025-11-05)

- Add support for --no-prompt and --environment flags in `azd ai agent init`
- Include operation ID in timeout error
- Fix env vars not being included in agent create request

## 0.0.3 (2025-11-04)

- Add support for latest MAML format
- Fix agent endpoint handling for prompt agents

## 0.0.2 (2025-10-31)

- Add --host flag to `azd ai agent init`
- Rename host type to `azure.ai.agent`
- Store model information in service config
- Display agent endpoint on successful deploy
- Improve error handling
- Fix panic when no default model capacity is returned

## 0.0.1 (2025-10-28)

- Initial release
