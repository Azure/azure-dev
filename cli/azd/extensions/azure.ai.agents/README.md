# Azure Developer CLI (azd) Agents Extension

<!-- cspell:ignore strconv kubelet -->
## Project monitoring

New Foundry projects created for agents automatically provision and connect
Application Insights through the normal Project infrastructure graph.
Existing projects are not opted in automatically. Optional BYO and opt-out
settings belong to the `host: azure.ai.project` service, not the agent
definition or a separate Connection service. Provisioning outputs are
configuration, not a trace-ingestion readiness guarantee; deploying an agent
does not repair monitoring.

See [Project Application Insights configuration](../azure.ai.projects/README.md#application-insights)
for costs and data handling, existing-connection preservation, policy
requirements, and Bicep/Terraform ejection and cleanup semantics.

## Preview feature switches

### Agent Blueprint endpoint authorization

For a hosted agent, edit `agentEndpoint.authorizationSchemes` in the existing
`azure.yaml` and deploy normally. No new init flow or invoke option is required
to deploy this configuration. Include all schemes the endpoint must retain:
the service replaces the complete authorization array when it is supplied.

```yaml
services:
  hosted-agent:
    host: azure.ai.agent
    kind: hosted
    name: blueprint-agent
    agentEndpoint:
      authorizationSchemes:
        - type: AzureRbac
          isolationKeySource:
            kind: Entra
        - type: AgentBlueprint
          isolationKeySource:
            kind: Entra
          tokenValidationRules:
            allowedClients:
              - "11111111-1111-1111-1111-111111111111"
            requiredScopes: [access_agent]
```

Replace the example client ID with the application that obtains users' Blueprint
tokens. Deploy uses Foundry management credentials; it does not register clients,
grant consent or change the credential used by `azd ai agent invoke`. That command
continues to request the Foundry scope. Applications must acquire their own
Blueprint token using a preauthorized/consented client and call the stable agent
endpoint. Defaults are `api://<blueprint-client-id>/access_agent`, but custom
Blueprint resource URIs/scopes must use their configured values.

Keep `AzureRbac` (or its existing `Entra` alias) during preview for Foundry
development clients and routines. An authorized Blueprint runtime caller does not
need a Foundry RBAC role; management operations still do. Do not configure both
`AzureRbac` and `Entra` aliases on the same endpoint.

`tokenValidationRules` accepts `allowedAudiences`, `allowedTenants`,
`allowedClients`, `allowedPrincipals` and `requiredScopes` (up to 10 values each).
Omitted/null values use service defaults. **Empty allow lists intentionally block
all requests**; empty `requiredScopes` is invalid. Required scopes are permission
names, not full OAuth scope URIs. The service defaults audience/tenant to the
backing Blueprint and required scope to `access_agent`, so a new deployment need
not know its generated Blueprint ID in advance. These lists restrict incoming
tokens; they do not authorize a client to obtain a token or grant downstream access.

For app-only Header isolation, both `isolationKeySource.allowedClients` and
`tokenValidationRules.allowedClients` must be nonempty; see the service reference
for caller requirements. Header isolation is not delegated-user OBO.

After deploying, `azd ai agent show` displays the returned Blueprint ID and the
environment records `AGENT_<SERVICE_KEY>_BLUEPRINT_CLIENT_ID` (for example,
`AGENT_HOSTED_AGENT_BLUEPRINT_CLIENT_ID`). Missing IDs clear the prior value.
User delegation, credential rules and downstream consent are separate features.

See [Configure agent endpoint authorization](https://learn.microsoft.com/azure/foundry/agents/how-to/configure-agent-endpoint-authorization)
for client setup, defaults, token-validation semantics and verification.

### Hosted agent token protection

Hosted agents can declare `egressPolicy.credentialRules` to keep agent-identity
tokens out of the sandbox. Configure the definition inline in `azure.yaml`, or
use an explicit root `$ref` to an agent definition containing the same camelCase
fields. No additional init step is required. Then run `azd deploy` as usual.
The extension sends `egress_policy.credential_rules` and automatically adds
`EgressCredentialRules=V1Preview` to the `Foundry-Features` request header.

```yaml
services:
  reports:
    host: azure.ai.agent
    kind: hosted
    name: reports-agent
    image: your-registry.azurecr.io/reports-agent:v1
    protocols:
      - protocol: responses
        version: 2.0.0
    policies:
      - type: rai_policy
        raiPolicyName: /subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/example-rg/providers/Microsoft.CognitiveServices/accounts/example-account/raiPolicies/example-policy
    egressPolicy:
      credentialRules:
        - name: read-reports
          type: entra
          identity: agent
          resource: https://storage.azure.com
          mode: mask
          destinations:
            - match:
                - host: example.blob.core.windows.net
                  path: /reports/*
                  methods: [GET]
```

This preview supports hosted `entra` and `entra_wildcard` rules with
`identity: agent`, not user delegation or connection credentials. Every declared
protocol must be version 2.0.0 or later. Omitted protocols retain the hosted
Responses 2.0.0 default. Use the agent endpoint, not project-level Responses.
The service must enable the feature for the subscription and region; BYO AKS
is not supported. The example is configuration only, not a runnable agent image.

The agent identity still needs permission on the target, such as **Storage Blob
Data Reader**. The attached RAI policy must separately allow the network request.
Credential rules do not open network access or grant target permissions. By
default the egress policy mode is `enforced`; explicitly set
`egressPolicy.mode: audit` to preserve auditing when the RAI policy is in Audit
mode. A RAI policy in Enforce mode still enforces requests.

`mask` returns a placeholder and the platform injects the real token outside the
sandbox for matching HTTPS requests on port 443. Path and method restrictions are
best effort. Keep roles and destinations narrow: sandbox code can still use the
approved permissions, and responses are not scrubbed. Never approve a target that
echoes authentication headers or returns credentials that the agent must not read.
Explicit `mode: real` returns a real token to the sandbox and loses this protection
for that resource; it is not a fallback when a masked request fails.

Rules belong to an immutable agent version. After deployment, test a new session
on the new routed version: confirm that the token is a placeholder without
printing it, that the approved Blob read works, and that an unapproved destination
does not receive the real token. Removing the policy from the definition and
redeploying creates a new version without these rules; existing versions and
sessions are not rewritten. User Blueprint-token invocation and downstream OBO
are separate from this preview and are not enabled by these settings.

Omitted or empty `credentialRules` preserve the existing token-delivery behavior
and do not enable token protection. An otherwise empty `egressPolicy` is omitted
from the deployment request. Explicit `egressPolicy.mode` is still sent, with the
preview header, even without credential rules.

### Other preview capabilities

All six preview capabilities are off by default. Each switch is controlled independently.

| Feature ID | Scope | Environment variable |
| --- | --- | --- |
| `agents.managed_harness` | Prompt agents using `microsoft_copilot_preview` or legacy `github_copilot_preview` harnesses | `AZD_ALPHA_ENABLE_AGENTS_MANAGED_HARNESS` |
| `agents.a2a` | A2A init selection, explicit wire versions, and the 1.0 message default; existing A2A 0.3 invocation remains available without opt-in | `AZD_ALPHA_ENABLE_AGENTS_A2A` |
| `agents.memory_snapshot` | Hosted agent memory snapshot opt-in | `AZD_ALPHA_ENABLE_AGENTS_MEMORY_SNAPSHOT` |
| `agents.byo_aks` | [Existing AKS project initialization, adoption, provisioning, and provisioning preview](../azure.ai.projects/README.md#existing-aks-hosting) | `AZD_ALPHA_ENABLE_AGENTS_BYO_AKS` |
| `foundry.acr_reuse` | External ACR reuse in new Foundry projects, including preview and cleanup | `AZD_ALPHA_ENABLE_FOUNDRY_ACR_REUSE` |
| `agents.rbac_warnings` | Retained developer RBAC deployment warnings through the beta event API | `AZD_ALPHA_ENABLE_AGENTS_RBAC_WARNINGS` |

Override a switch in your shell or CI before running azd:

```bash
export AZD_ALPHA_ENABLE_AGENTS_MANAGED_HARNESS=true
export AZD_ALPHA_ENABLE_AGENTS_A2A=true
export AZD_ALPHA_ENABLE_AGENTS_MEMORY_SNAPSHOT=true
export AZD_ALPHA_ENABLE_AGENTS_BYO_AKS=true
export AZD_ALPHA_ENABLE_FOUNDRY_ACR_REUSE=true
export AZD_ALPHA_ENABLE_AGENTS_RBAC_WARNINGS=true
```

When a variable is absent, its feature is off.
When explicitly set, only `1`, `t`, `T`, `true`, `TRUE`, or `True` enable a feature.
False, empty, and invalid values disable it, including BYO AKS.
The evaluator reads only the current process environment, without querying
azd config or loading dotenv files. For lifecycle listeners, the host does
not flatten the selected environment's `.azure/<env>/.env` into the extension
for these switches, so persisted `azd env set` values do not enable or
override the listener. Direct `azd ai agent ...` commands still receive
selected-environment values after shell/CI values, so a persisted dotenv value
can override a shell opt-in for those commands.
The Projects provisioning listener likewise requires the BYO AKS switch in
the current shell or CI process environment for `azd provision` and
`azd provision --preview`; `azd env set` alone does not enable it.

User config keys such as `alpha.all`, and the former
`AZD_FOUNDRY_EXT_ENABLE_*` variables, do not enable these previews. Ordinary
hosted and plain prompt agents without BYO AKS hosting or new ACR reuse intent
need no opt-in.

Root help always lists the canonical switches and their scopes. While a
feature is off, its command-specific flags and help sections are hidden.
Enabling a feature preserves the existing help without adding new text or
revealing flags that were already hidden, including `--harness`.
Hidden commands still run. Using a disabled preview fails with a
`feature_not_enabled` error that names the preview feature ID and suggests
setting its canonical variable to `true` in the shell or CI.

Checks cover preview flags on init and invoke, `agent add` definitions,
existing and staged project definitions, the selected service for invoke, run,
optimize submissions, optimize deploy, optimize apply, and endpoint update,
provisioning, and package, publish, and deploy. Voice, prompt-voice, and hosted
voice bridge initialization and deployment are always available. Protocol selection completes before project or
environment creation; ordinary protocols and the no-prompt Responses default
need no additional feature check. Template catalogs do not identify
capabilities, so templates are checked after staging and before adoption.
Explicit remote `--template` inputs are staged and checked before Azure
authentication, including `$ref` definitions. Adoption reuses that directory.

BYO AKS checks cover inline and referenced project configuration during init/adoption. The Projects provider also requires the BYO AKS switch for `azd provision` and `azd provision --preview` when effective AKS hosting is enabled through `agentHosting` or locally resolved `agentHostingConfigurations` on an active Foundry account. Foundry provider initialization, validation checks, lifecycle hooks, and Bicep eject do not check the BYO AKS switch. Ordinary Foundry provisioning without AKS hosting is unchanged.

The RBAC warnings switch controls retention only, not whether checks run.
With it off, `predeploy` uses the stable event API and prints warnings and
suggestions in hook output. The host can discard that output while deployment
progress suppresses the previewer; the stable path does not guarantee warning
visibility or retention after deployment.
With it on, `predeploy` uses the beta event API so the host can retain warnings
in final output and JSON `messages`.

### Enforcement limits

- An explicit HTTP `--agent-endpoint` stays unclassified. The extension does
  not query its remote definition, so the managed harness check does not cover
  that route. Text invoke does not
  accept voice WebSocket endpoints.
- Existing agent read and cleanup commands stay available with agent-kind previews off. This includes
  show, endpoint show, invocations show, follow, and cancel, delete, and down.
  BYO AKS infrastructure state queries, Bicep eject, and teardown do not require its switch to be enabled.
  BYO AKS infrastructure uses the standard Foundry `azd down`
  path, which deletes the target resource group and all resources inside it.
  External ACR reuse is stricter: preview, down, recovery, and eject require
  `AZD_ALPHA_ENABLE_FOUNDRY_ACR_REUSE=true`, including for a BYO AKS project.
  Tasks inspection is also available without a CLI preview opt-in.
- These checks do not govern requests from the evaluations or routines
  extensions.

See [the design](docs/specs/preview-feature-flags.md) for source and error semantics.

## Experimental Voice definition overlay

Voice services may opt in to forward-compatible GA definition fields with
`definition_overlay` (or inline `definitionOverlay`). The value is an object whose
local `$ref` values resolve relative to the containing YAML or JSON document.
Overlay references have the same trust boundary and relative-path behavior as
existing `$ref` references; only reference files you trust.
The overlay can only add missing keys; objects recurse, while existing scalar or
array keys conflict even when values match. New arrays are allowed. Null values
and the reserved root keys `kind`, `model_type`, `model`,
`conversation_engine`, and `sub_protocol` (`subProtocol`, case-insensitively)
are rejected. Protocol selection must use the typed `subProtocol` field. The
overlay is not OpenAPI-validated and must use GA wire names. Prompt and hosted
agents do not accept this property.

## Hosted agent deployment preview

Hosted-agent `container.resources` settings are checked locally against the schema before
defaults are applied. Unknown fields, wrong types, empty/null values, and malformed CPU/memory
strings are rejected; omitted fields retain their independent defaults. Valid resource strings
are passed to Foundry for SKU, pairing, and regional availability validation.
Invalid service settings also stop `azd ai agent run` before command selection, rather than
discarding an authored `startupCommand` and falling back to auto-detection.

With azd 1.37.0 or later and an existing environment bound to a Microsoft Foundry
project, use the core deployment command:

```bash
azd deploy <service> --preview --no-prompt
azd deploy <service> --preview --no-prompt --output json
```

Preview supports `host: azure.ai.agent`, `kind: hosted` definitions declared at
service level in unified `azure.yaml`. Legacy `agent.yaml`/`agent.manifest.yaml`
projects, whole agent-file references, deprecated nested `config`, and
`AGENT_DEFINITION_PATH` overrides return an unsupported error with migration
guidance. Local references to individual fields or fragments remain supported.
Unused legacy files do not override an inline definition. Prompt, voice, and
workflow agent definitions are outside this preview's scope. There is no
standalone `azd ai agent deploy` or `--dry-run` command.

The provider reads the latest remote agent version and compares the declared,
in-scope properties with its configuration, using normal deployment normalization. It
reports `create` on a missing agent, `update` for known differences, `noChange`
when the in-scope known configuration matches, or `unknown` when it matches but
an in-scope input or image-source choice is unresolved.

Comparison and output are limited to six groups: metadata (name, description,
and `metadata` tags), protocols, resources (CPU/memory), environment variables,
model deployment reference, and container image/build-push intent. Code settings,
session settings, content safety, endpoint settings, agent cards, and unavailable
artifact contents are not compared or reported, and do not affect change counts
or statuses. Additions show the desired value, updates show `before -> after`,
and removals show the old value followed by `(removed)`.

Absent properties and empty groups are omitted from both readable and structured
changes. Field/fragment references retain their effective authored presence.
Normalization-only defaults, including undeclared CPU/memory, protocols, and
`enableVnextExperience` metadata, do not create differences. Declared zero, false,
and empty values are not treated as absent; normal value normalization and
credential sanitization still apply. Remote-only optional metadata/environment/image properties
remain real removals when the new request removes them.

Ordinary in-scope values are visible, including descriptions, metadata, protocol
versions, CPU/memory, and literal service environment bindings. There is no
blanket redaction based on a property's name or free-text type. Tags are shown
as logical lists or scalar strings; false, zero, and empty values keep their types.
Fields outside the six groups remain excluded.

Credential protection is targeted at environment-resolution boundaries.
Preview reads the effective authored source, including references, to distinguish
literal environment bindings from `${VAR}` substitutions. Substituted bindings
and remote-only bindings without authored provenance remain protected; the
public model deployment identifier remains visible. Foundry `${{...}}`
expressions stay unevaluated and visible. Known resolved values and protected
previous remote binding values are also removed if embedded in descriptions,
metadata, tags, or other displayed strings. Current source cannot recover
historical secret provenance when a binding is now literal; it does not guess
sensitivity from names.
Canonical field paths, map keys, and service/agent identifiers are not subjected
to secret-substring replacement; a short credential cannot corrupt their names.
URL usernames/passwords, query strings, and fragments are always stripped, and
terminal control characters are neutralized. Keep credentials in environment
substitutions rather than inline configuration. Sanitization affects display
only, not comparison.

Agent tags belong under the service's `metadata.tags`, not project/resource
provisioning tags. Both ordinary deployment and preview accept a string or a
list of strings:

<!-- azd:doc-example partial -->
```yaml
services:
  my-agent:
    host: azure.ai.agent
    metadata:
      tags:
        - customer-support
        - responses
```

Foundry agent metadata is a string-valued dictionary. The extension stores a
tag list as a JSON array string at `metadata.tags`, preserving commas and empty
items; existing string values are unchanged. List additions/removals therefore
appear as an `update: metadata.tags` change. Removing the entire `tags` property
reports `remove: metadata.tags` if the latest remote version contains it.
Explicit `tags: []` and `tags: ""` remain present values, not missing properties.
Invalid tag types fail instead of silently disappearing. Preview decodes the
known JSON string-list form for display: additions show all desired tags,
updates show the old and new lists, and removals show the previous tags. JSON
uses the same sanitized logical arrays or scalar strings. Explicit empty lists
and strings remain `[]` and `""`. Comparison uses the actual values before
sanitization, so different credentials still produce a change even when their
display values are both redacted.

Preview compares against the latest deployed version, not a previous local
file revision. A deleted local tag that was never deployed cannot appear as a
remote removal; a missing remote agent reports creation and only additions.
If the remote version has no tags, preview reports `add` with the full desired
list, not individual removals from a previous local edit.

For example:

```text
  Metadata:
    update: description: "A basic responses agent." -> "A helpful responses agent."
    update: metadata.tags: ["retained","removed"] -> ["retained","added"]
  Resources:
    update: definition.cpu: "0.5" -> "2"
  Environment variables:
    update: definition.environment_variables.MODE: "production" -> "development"
    add: definition.environment_variables.API_KEY: "[redacted]"
  Container image:
    build: true
    push: true
```

Image passthrough compares the configured image reference, including a private
registry connection. The Container image group and optional JSON `containerImage`
intent are change-only: creating a container-based agent or changing its known
image/registry configuration can include relevant build/push intent. Unchanged
container configuration is omitted, even if normal deployment would always
rebuild. A changed passthrough image shows its sanitized reference diff and
`build: false` / `push: false`; a relevant container build reports true/true,
including remote builds, without inventing a resulting tag/digest.

Code-only services have no container intent or synthetic false/false section;
code packaging and upload content remain excluded. Switching from a deployed
container definition to code can still report removal of the old image reference.
If a normal interactive deployment would ask whether to build or use a configured
image that differs from the deployed reference, the image choice and build/push
intent remain unknown even when there are no other differences. An unchanged
configured reference still omits container intent. With `--no-prompt`, the normal default is
build. The legacy `AZD_AGENT_SKIP_ACR=true` marker selects a configured pre-built
image.

Equal image tags do not prove their mutable content is unchanged. Unset `${VAR}`
inputs in service `env` or a selected passthrough `image` remain unknown rather
than empty-value changes; explicit empty values and `${VAR:-default}` retain
their ordinary meanings. Foundry `${{...}}` expressions are preserved, not
evaluated or resolved to credentials.

The existing host JSON envelope contains `timestamp` and `services`. Provider
results are at `services.<service>.data`, with `service`, `agent`, `status`,
`changes` (each has `group`, `path`, `operation` and the applicable sanitized
`before`/`after` values), `unknown`, and `notes`. Optional `containerImage` has
boolean `build`/`push` intent for relevant container changes (null when a relevant
image-source choice is unresolved); it is absent for code-only and unchanged
container configurations. JSON
uses the same sanitized values as readable output.
Create, update, no-change, and unknown previews succeed; configuration,
authentication, permission, connectivity, and malformed-response errors fail.
`noChange` describes only the declared, in-scope configuration and actual optional
removals, not normalization-only defaults or artifact content equivalence:
ordinary deploy still creates a new agent version.

### Read-only boundary and inherited host limitations

The provider runs on a fresh instance without `Initialize`, uses only project,
environment, and tenant reads plus the Foundry agent GET, and returns output to
the host. Before credential creation or remote calls, it requires an HTTPS project
endpoint whose parsed hostname is exactly `ai.azure.com` or a subdomain ending in
`.ai.azure.com`; suffix lookalikes and other domains are rejected without echoing
the endpoint. It never calls deployment writes, prompts, builds, uploads, provisioning,
or extension-owned state persistence. Normal deployment remains on the stable
service-target lifecycle. Sensitive provider values are redacted and
credential-bearing URLs are sanitized; provider errors do not echo raw API bodies
or authored values.

The `azure.ai.project` provider returns a silent deployment no-op preview, so a
project dependency does not produce an unsupported-preview warning. The host
still displays its per-service progress line; project JSON explicitly marks
deployment as a no-op, not an infrastructure comparison.

The unchanged azd host skips package/publish/deploy and deployment hooks, but its
ordinary project/environment-loading path still runs. Environment selection or
loading can prompt, download remote environment state, or save host-managed
environment defaults before the provider is called. This is not a host-wide
no-filesystem-writes guarantee; use an already initialized, selected local
environment with `--no-prompt`. Services filtered out by conditions are not
previewed. Hosts without a preview provider skip that service with a warning;
skipped services are absent from JSON results. Preview does not evaluate
infrastructure/dependency changes or deployment readiness, and compares the latest
version, not necessarily the version receiving endpoint traffic. The host rejects
`--timeout` and non-empty `--from-package` with `--preview`.

Offline regression coverage includes an
[integration runner against the unchanged main host](tests/host-preview/README.md).
The optional [live preview scenario](tests/cli-interactive-tester-scenarios/tier2/2.17a-deploy-preview.yaml)
is driven through `foundry-extension-scenario-orchestrator`; its setup incurs Azure
cost and is not run automatically.

## Extension telemetry API

Requires azd 1.37.0 or later. Telemetry, deployment preview, and developer RBAC
principal lookup use stable v1 APIs, including `Account().GetCurrentPrincipal`.
The service `predeploy` listener uses the stable event API by default. Enabling
`AZD_ALPHA_ENABLE_AGENTS_RBAC_WARNINGS=true` opts it into the beta
structured-message API to retain RBAC warnings; `postdeploy` and project
listeners remain stable.

Extension code reports best-effort usage events through the shared
`cli/shared/foundry/telemetry` reporter. The azd transport adapter and
extension-owned event builders live in `internal/telemetry`:

```go
reporter := extensionTelemetry.NewReporter(azdClient.Telemetry())
reporter.Report(ctx, extensionTelemetry.LocalClientRouteSelected(route))
```

`Report` has no return value and never changes the command result. It applies a
one-second timeout, never retries, and writes only the event name and gRPC status
code to the debug log when reporting fails. Attribute values and transport error
details are not logged.

Define event names, attribute keys, and bounded values in
`internal/telemetry/events.go`. Do not call `ReportUsage` directly from command
or provider code. Events must contain low-cardinality product metadata only;
never include prompts, responses, resource or service names, IDs, paths, URLs,
connection values, or other customer content. The azd host records events only
for extensions installed from the official registry.

Init also records [business-step elapsed times](docs/init-telemetry.md), including
loading and interaction together. The other events are documented under
[Agent context telemetry](#agent-context-telemetry),
[Snapshot deployment telemetry](#snapshot-deployment-telemetry),
[Operation classification markers](#operation-classification-markers),
[Remote invoke adoption telemetry](#remote-invoke-adoption-telemetry), and
[Local client route telemetry](#local-client-route-telemetry).

Package, Publish, and Deploy provider methods also report
[operation and step timings](docs/phase-telemetry.md). These cover the same
extension methods called by `azd up` and standalone commands, not whole-command
durations. The projects extension reports its internal authoring and Provision
provider timings using the same schema.

### Agent context telemetry

When azd telemetry is enabled, the extension reports `agent.context.resolved`
for each distinct agent classification involved in an invocation. The event
contains only bounded classifications (including a container mode for hosted agents):

| Attribute | Values | Description |
|---|---|---|
| `ext.agent.kind` | `hosted`, `prompt`, `prompt-voice`, `voice`, `workflow`, `unknown` | Resolved agent kind. |
| `ext.agent.operation` | Extension command path | Operation sharing the event's trace. |
| `ext.agent.container.mode` | `build`, `code`, `passthrough`, `passthrough_auth`, `unknown` | Optional for hosted agents. Classifies the configured deployment path; `passthrough_auth` means a registry connection is configured for auth. |

The event is correlated with other telemetry from the same azd invocation by
the OpenTelemetry operation ID. A project with multiple agent classifications
reports one row for each distinct classification; it does
not count individual agents or prove a deployment succeeded. `build` includes
both azd-created and existing ACR destinations. Ambiguous legacy or invalid
hosted configurations, and those with an `AGENT_DEFINITION_PATH` override,
are reported as `unknown`. The event never includes agent names, service keys,
registry connections, image references, paths, URLs, prompts, or other customer content.

### Snapshot deployment telemetry

Hosted provider Deploy reuses `agent.phase.completed`, adding
`ext.agent.memory.snapshot=true` only after resolving a hosted definition with
snapshots explicitly enabled. Use `ext.agent.phase.outcome` on the same record
to count observed deployment results, not snapshot capture or restore outcomes.
See [phase telemetry](docs/phase-telemetry.md) for scope and reporting limits.

### Remote invoke adoption telemetry

`agent.invoke.selected` reports the selected mode once a remote invoke has
resolved its protocol and target. For project-backed routes, only hosted-agent
services are counted; an explicit `--agent-endpoint` has no project service kind
to verify. The event runs before the invoke request, not necessarily before
authentication: protocol or target resolution can check whether a brownfield
agent exists in Foundry. Failures before resolution are not counted, while
later request failures do not prevent the usage report. Local and non-hosted
project routes (prompt, voice, workflow) are excluded.

| Attribute | Values | Description |
|---|---|---|
| `ext.agent.invoke.protocol` | `responses`, `invocations`, `a2a` (currently) | Resolved invocable protocol. |
| `ext.agent.invoke.long_running` | `true`, `false` | String-encoded choice of `--long-running`; supported for remote Responses only. |
| `ext.agent.invoke.no_wait` | `true`, `false` | String-encoded choice of `--no-wait`; requires `--long-running`. |

This records command-path adoption, not whether the service accepted or
completed work. No prompt, agent name, endpoint, or service response is sent.

### Operation classification markers

Init, provision and deploy also emit bounded
`agent.operation.v1.<operation>.<category>.<telephony>` values in the existing
`extension.event` field of `ext.usage`, with no additional attributes. Existing
`agent.context.resolved` and command results are unchanged. See
[operation statistics](docs/operation-telemetry.md) for the vocabulary, query and
coverage limits. Marker success must not be used as command success.

## Non-interactive automation

See the shared [AI extension non-interactive input reference](../ai-non-interactive.md)
for every prompt's flag, environment/configuration input, or deterministic
no-prompt behavior.

## Project storage diagnostics

Run `azd ai agent doctor` to check project managed identity permissions for the
Storage connections named in the project capability host's `storageConnections`.
The `Project storage permissions` check resolves those names from project
connections or account connections shared with the project, using Storage
resource IDs rather than probing arbitrary endpoints. Unbound connections are
ignored. Projects without a capability host or Storage bindings are skipped.
Unreadable or incomplete capability host metadata produces a warning. See
[capability hosts](https://learn.microsoft.com/azure/foundry/agents/concepts/capability-hosts)
for the project storage binding model.

The check recognizes direct assignments of Storage Blob Data Contributor,
Storage Blob Data Owner, and equivalent built-in roles with Blob read, write,
and delete data permissions, accounting for `NotDataActions`. Assignments can
be inherited from an ancestor scope. Supported project-identity authentication
includes AAD and ProjectManagedIdentity connections.

Connections using account keys, SAS, or a separate service principal are skipped.
Missing metadata, unsupported identity selection, unreadable assignments, and
unresolved custom or conditional permissions produce a warning instead
of a missing-permission claim. Container-scoped Blob grants also produce a warning
when the project's exact container access cannot be verified; the check does not
recommend expanding those grants to the entire account. Unrecognized role
definitions are read as needed. Managed identity group memberships are not
resolved by this check: when sufficient direct permissions are absent, it warns
that group access remains unverified instead of claiming permissions are missing.
Invalid bound connection or identity configuration still fails the check.

The check never reads connection secrets, accesses
blob data, or creates role assignments. A pass does not verify network access.

Use `--debug` for per-connection findings and `--unredacted` to include identity
and resource identifiers when sharing them is safe. `--local-only` skips this
remote check along with the other remote diagnostics.

## Foundry Azure Policy preflight and diagnostics

When bound to a Microsoft Foundry project, the extension evaluates active Azure
Policy assignments (`Deny` effect) for agent kinds, container images/registries,
models, and tools:

- `azd ai agent init` emits a non-blocking warning when a policy assignment on
  the selected project would block the configured agent.
- `azd package` / `azd deploy` / `azd up` run a preflight check before packaging
  and deployment, and again on the resolved container image before creating a
  hosted agent version. Transient query failures fail open so the Microsoft
  Foundry service remains authoritative.
- `azd ai agent doctor` runs the `remote.policy` check (`--unredacted` includes
  full ARM scopes and Foundry Govern portal links).

To skip client-side Azure Policy preflight checks during packaging and
deployment, set `AZD_AI_AGENT_SKIP_POLICY_CHECKS` to a boolean value accepted by
`strconv.ParseBool` (`1`, `t`, `T`, `true`, `TRUE`, `True`; defaults to
`false`). Values in the active `azd` environment take precedence over the
process environment (`AZD_AGENT_SKIP_POLICY_CHECKS` is also accepted as a
backward-compatible alias). Skipping client-side preflight does not bypass
server-side Azure Policy enforcement by Microsoft Foundry.

## Choosing a Foundry project name

During interactive `azd ai agent init`, azd prompts for the name of a new
Microsoft Foundry project. If the current azd environment name is valid for
the generated infrastructure, it is offered as the default. The name must be
3-32 characters, start with a letter or number, and contain only letters,
numbers, or hyphens.

To configure the name, set it in the active azd environment before running
init:

```bash
azd env set AZURE_AI_PROJECT_NAME my-foundry-project
```

An existing `AZURE_AI_PROJECT_NAME` value is offered as the default during
interactive new-project setup. `--no-prompt` remains non-interactive and keeps
its existing automatic environment-name fallback.

## Composing Agent Dependencies

Use the Agent command surface to attach existing Toolbox or Connection services
to an Agent service in `azure.yaml`:

```bash
azd ai agent toolbox add support-tools --agent research-agent
azd ai agent connection add search-connection --agent research-agent
```

These commands add the dependency service key to `services.<agent>.uses`. They
do not create or deploy the dependency. Toolbox and Connection configuration and
lifecycle behavior remain owned by the `azure.ai.toolboxes` and
`azure.ai.connections` extensions.

**Breaking change:** the dependency type now precedes the verb:
`azd ai agent <toolbox|connection> add <service> --agent <agent>`.
The previous `azd ai agent add <type> ...` form is no longer supported for
dependency attachment. The root `azd ai agent add <service> --file <path>`
command adds or updates one Agent service. Attach dependencies with the
Toolbox or Connection commands above.

If a toolbox is declared inline on an agent, move its definition to an
independent `azure.ai.toolbox` service before deployment. If the new service key
differs from the original toolbox name (for example, `My Tools` becomes
`MyTools`), replace the inline entry in the agent's `toolboxes` list with the
new service key. Then attach that service with the command above and run `azd deploy`.
The add command only updates the agent's `uses` list; it does not rewrite
`toolboxes`, create the service, or deploy it.

Bundled `connections` and full `toolboxes` definitions on `azure.ai.agent` are
not supported, including definitions loaded through `$ref`. Move connections
to `azure.ai.connection` services and attach them through `uses`. Agent
`toolboxes` accepts strings or name-only objects referencing local
`azure.ai.toolbox` services, including name-only objects loaded through local
`$ref` files (with an optional `name` override). Referenced full definitions
remain unsupported. To reuse an external toolbox, set `endpoint` on
its split toolbox service instead of setting a legacy MCP environment marker.
Run `azd deploy --all` to reconcile these dependencies before their agents;
`azd provision` does not create Connections or Toolboxes. Unified projects must
declare Connection and Toolbox resources as sibling services. Agent runtime
`toolConnections` and environment references remain agent-owned.

The legacy singular `toolbox` field is not supported; use `toolboxes` to
reference local `azure.ai.toolbox` service keys.

For harnessed prompt agents, each Toolbox service key becomes its generated MCP
`server_label`. To customize approval or tool options, add an MCP entry under
`tools` with that service key as its `server_label` and omit `server_url`; azd
fills the deployed endpoint and authenticated connection. An existing MCP entry
with the exact deployed URL keeps its authored label and options, while azd sets
its authentication connection. A different explicit URL is not automatically
repinned: remove it to follow the Toolbox service, or use a distinct label to
keep it as an independent tool. Conflicting labels fail before connection setup.
References to the same endpoint share one attachment. Configure at most one MCP
entry for that endpoint or its service keys; competing overrides are rejected
before connection setup rather than silently merging their options.

Prompt agents (`kind: prompt`) may also declare `connections` as a list of
local `azure.ai.connection` service keys or effective resource names. An
effective name comes from the service's `name` after resolving local `$ref`
files; absent or blank names fall back to the service key. An exact service-key
match takes precedence over a resource-name match. These are references, not
resource definitions: the matching service key must be in `uses` and deployed
to the same project before the prompt agent. Connection objects remain
unsupported on any agent.

## Deploying Agents

Deploy Agents through the normal azd project lifecycle:

- `azd deploy <service>` deploys the selected `azure.ai.agent` service.
- `azd deploy --all` deploys all services, with ordering defined by `uses`.
- `azd up` provisions and deploys the project.

### Code deployment packaging and `.agentignore`

A hosted agent deployed from source code (`codeConfiguration`) is uploaded to
the Foundry project as a ZIP archive of its service directory. A `.agentignore`
file in that directory controls which files the archive leaves out. It uses
`.gitignore` syntax, and only the file at the service root is read. .NET agents
with `dependencyResolution: bundled` upload `dotnet publish` output instead, so
`.agentignore` does not apply to them.

Without a `.agentignore`, azd leaves out a built-in default set: azd tooling
files, secrets and local state, language caches and dependency folders (such as
`__pycache__/`, `.venv/`, `bin/`, `obj/`, and `node_modules/`), and Docker
files. `azd ai agent init` writes the same defaults to a new `.agentignore` so
you can edit them.

When a `.agentignore` exists, its patterns replace the built-in defaults, except
for two sets that azd always applies before your patterns:

- Paths that commonly hold secrets or local state: `.env`, `.env.*`, `.azure/`
  (which holds azd environment values), and `.git/`.
- azd-managed resource definitions and generated Teams app files:
  `connection.yaml`, `connection.yml`, `toolbox.yaml`, `toolbox.yml`,
  `appPackage.zip`, `.appPackage.zip.azd-generated`, and `TEAMS_APP_SETUP.md`.

Because later patterns win, a negation in `.agentignore` can still re-include
one of these paths, for example `!.env`. Do this only when the agent must deploy
the file. If a negation re-includes `.env` files, `.azure/`, or `.git/`,
the beta `predeploy` check returns a warning listing the paths in the package.
When retained warnings are enabled, azd displays it after the deployment graph
finishes, so it may appear after the package has been uploaded. Otherwise, it is
available only in hook output, which the host may discard. See the
[retained developer RBAC warnings](#retained-developer-rbac-warnings) for details.

To ship files that the defaults leave out, edit the generated `.agentignore`
rather than starting an empty one. For example, to keep Python bytecode in a
`bundled` package, delete the `__pycache__/` and `*.pyc` lines, or append:

```gitignore
!__pycache__/
!*.pyc
```

A `.agentignore` that contains only those two lines also ships bytecode, but it
drops the other built-in defaults, such as `.venv/` and `node_modules/`. Only
the two always-applied sets above still apply.

### Retained developer RBAC warnings

With azd 1.37.0 or later, enable `AZD_ALPHA_ENABLE_AGENTS_RBAC_WARNINGS=true`
in your shell or CI before deploying to retain developer RBAC warnings from
the service `predeploy` check in the final `azd deploy` / `azd up` output,
including when a later deployment step fails. In PowerShell, use
`$env:AZD_ALPHA_ENABLE_AGENTS_RBAC_WARNINGS = 'true'`.
This preview is off by default; absent, false, empty, or invalid values keep
the stable event API and warnings in hook output only, without retained JSON
`messages`. The host can discard stable hook output while deployment progress
suppresses the previewer. Enable the switch to retain warnings in final output
and JSON `messages`; this extension does not change host output handling.
RBAC checks, automatic role assignment, and skip
rules still run as before. Warnings are non-blocking: a warning does not
change the deployment exit code, and deployment errors still fail the command.

This covers Foundry User checks and failed automatic assignment, hosted-agent
role-assignment-write checks, and Container Registry access checks (including
classic and ABAC role guidance). Incomplete checks that already emitted a warning
are also retained. Early exits for missing or invalid `AZURE_AI_PROJECT_ID`,
`LookupTenant` failure, or credential construction failure remain silent.
Prompt and voice agents keep only the applicable Foundry
checks; hosted-only checks and the existing skip behavior are unchanged.

With the preview enabled, automation can use `--no-prompt --output json`
and consume the host's `messages` entries. Each retained warning has `kind: warning`, `extensionId:
azure.ai.agents`, the service key, `event: predeploy`, a `message`, and any
`suggestion`. Messages are scoped to each service invocation, not deduplicated
across services. No new prompt is introduced. Transport diagnostics include only
safe status information, not raw response bodies or credentials.

This does not retain every extension log or hook message, and it does not change
the read-only `azd deploy --preview` path, which skips deployment hooks.
The opt-in [RBAC warning scenario](tests/cli-interactive-tester-scenarios/tier2/2.17b-deploy-rbac-warnings.yaml)
requires an externally prepared restricted test identity and explicit Azure cost
consent through `foundry-extension-scenario-orchestrator`; it is not run automatically.

### Deployment guidance

After a successful deployment, endpoint guidance recommends the standalone
`azd extension install azure.ai.evaluations` followed by `azd ai eval init`
when `azure.yaml` does not
declare an `azure.ai.eval` service. When an evaluation service is already
declared, the setup guidance is omitted. This note never recommends any
nested `azd ai agent eval` subcommand. A service README replaces the invocation
documentation link, not the evaluation setup guidance.

**Deprecated:** `azd ai agent eval` commands only display migration guidance
and exit non-zero; `--help` remains available. Use `azd ai eval` from
`azure.ai.evaluations` instead. Old arguments are not forwarded, and legacy
evaluation configuration is not automatically converted.

`azd ai eval init` scaffolds evaluation configuration; follow the
[evaluations guide](../azure.ai.evaluations/README.md) for deployment and run steps.
The `azd ai agent show <service>` and `azd ai agent invoke <service>` next steps
use the local service key from `azure.yaml`, which can differ from the deployed
agent name shown in the endpoint.

For adopted prompt agents, deploy and invoke resolve the template model against
the active environment's deployment choices. `AI_PROJECT_DEPLOYMENT_BINDINGS` is
an environment-local JSON object mapping each template deployment name to its
selected deployment name. An empty target records an explicit skip. These
names are matched case-insensitively, and updates preserve existing declaration-key
spelling. Targets that differ only by case are equivalent; genuinely conflicting
targets for keys that differ only by case are rejected. Bindings
preserve independent choices for multiple declarations and take
precedence over the project-wide runtime default. A skipped model, an ambiguous
legacy replacement, or malformed deployment configuration returns an error
rather than silently using another model. Model-resolution failures do not block
`azd ai agent show` or `azd ai agent delete`.

When adopting a template with `azd ai agent init --model-deployment`, init selects
the template declaration to replace before copying project files or creating an
environment. An ambiguous `--no-prompt` request or a cancelled replacement picker
leaves the target unchanged. Template variable references in the selected
declaration name are expanded against the final environment when applying the
binding, with persisted values taking precedence over process values.

For on-disk Bicep or Terraform infrastructure, deployment parameters are
authoritative, not `AI_PROJECT_DEPLOYMENTS`. Ejection seeds deployment parameters
from the adoption choices, and explicit per-declaration bindings remain effective
after ejection. Without such a binding, deploy and invoke expand the agent's
authored model without inferring replacements from the managed deployment list.
Set the agent's model explicitly or use
`${AZURE_AI_MODEL_DEPLOYMENT_NAME}` for an environment-specific choice.

Deploy and invoke validate every configured layer's path and module before
accepting on-disk infrastructure. An invalid later layer returns an error
naming its index and field, even when an earlier layer matches.

**Breaking change:** `azd ai agent deploy [path]` has been removed. The extension
still implements Agent deployment as a service target invoked by core azd;
there is no separate definition-file deployment or sibling-Toolbox orchestration
path in the Agent command tree.

For an existing agent source project, declare an `azure.ai.agent` service in
`azure.yaml` with its source directory and deployment settings. The definition
can be inline or referenced using `$ref`, following the service schema; declare
core-owned fields such as `host`, `project`, `language`, and `uses` in
`azure.yaml`. Deploy by **service name**, not by a definition-file path. A
sibling `toolbox.yaml` is not automatically deployed: declare a Toolbox service
and add it to `uses`. Deploy dependencies first or use `azd deploy --all`; a
targeted Agent deployment does not deploy its dependencies automatically.

### Endpoint command support

Endpoint behavior depends on the agent `kind` declared inline or through `$ref`:

| Agent kind | `endpoint show` | `endpoint update` | Deployment endpoint reporting |
| --- | --- | --- | --- |
| `hosted` | Shows the live endpoint/card configuration | Updates endpoint/card configuration | Reports configured protocol URLs |
| `prompt` | Shows the deployed Responses endpoint | Not supported | Reports the deployed Responses endpoint |
| `voice`, `prompt-voice` | Shows the deployed voice WebSocket endpoint | Not supported | Reports the deployed voice WebSocket endpoint |
| `workflow` | Not supported | Not supported | Not supported |

For JSON output, `endpoint show` includes `name` and `kind`. Hosted agents retain
the `agent_endpoint` and `agent_card` fields; prompt and voice agents return their
callable URLs in `endpoints`.

The command validates the agent definition before reading deployment state.
Missing, unknown, or malformed kinds return a structured validation error rather
than falling back to hosted-agent behavior. Hosted Activity and session
capabilities do not change the agent kind and follow the hosted behavior above.

## Initializing an A2A hosted agent

Enable `AZD_ALPHA_ENABLE_AGENTS_A2A=true` in your shell or CI before initializing
an A2A hosted agent. With the preview off, init hides the `a2a` choice and rejects
explicit `--protocol a2a` selections (including repeated or comma-separated flags)
before authentication or writes. Responses remains the no-prompt default.
`invocations_ws` is always available. Existing declarations are not gated during
deployment or lifecycle operations by this init selection check.

Foundry forwards requests directly to A2A hosted agents instead of converting them
to Responses requests. Select `a2a` during init and deselect `responses` if your
agent does not support it. For non-interactive initialization:

```bash
azd ai agent init --src . --agent-name my-a2a-agent --protocol a2a \
  --deploy-mode code --runtime python_3_13 --entry-point app.py \
  --dep-resolution remote_build --no-prompt
```

Selecting only `a2a` generates:

<!-- azd:doc-example partial -->
```yaml
services:
  my-a2a-agent:
    host: azure.ai.agent
    kind: hosted
    name: my-a2a-agent
    protocols:
      - protocol: a2a
        version: 1.0.0
    agentEndpoint:
      protocols: [a2a]
```

`protocols` declares the agent's implementation; `agentEndpoint.protocols` enables
its A2A endpoint. Foundry uses declaration `1.0.0`; public A2A requests use `1.0`.

Your agent must serve:

- `POST /a2a` and `POST /invocations/a2a` (hosted routing varies by runtime)
- `GET /invocations/a2a/.well-known/agent-card.json`
- `GET /readiness`

Init writes configuration, not an A2A server. Service onboarding and region support
are required separately.

## Invoking agents over A2A

Without the `agents.a2a` preview, messages and files use A2A 0.3. File bytes
are sent unchanged; omit `--a2a-version`, which requires the preview:

```bash
azd ai agent invoke -p a2a "Hello!"
azd ai agent invoke -p a2a -f a2a-request-0.3.json
```

Enable `AZD_ALPHA_ENABLE_AGENTS_A2A=true` in your shell or CI for the
version-selection behavior below. This changes the message default to 1.0
and requires an explicit supported version for every A2A file invocation.

Use `-p a2a` (`--protocol a2a`) with `--a2a-version` to invoke a deployed
agent using public A2A version `1.0` or `0.3` through its Foundry A2A endpoint:

```bash
# Explicitly select the public A2A request version
azd ai agent invoke -p a2a --a2a-version 1.0 "Hello!"
azd ai agent invoke -p a2a --a2a-version 0.3 "Hello!"
```

These are public A2A protocol versions, not Foundry API versions or deployed
agent versions. See the pinned [A2A 1.0 versioning specification](https://a2a-protocol.org/v1.0.0/specification/#36-versioning)
and [A2A 0.3 specification](https://a2a-protocol.org/v0.3.0/specification/).

For plain messages, azd composes both the version-specific JSON-RPC body and
the `A2A-Version` header. Because azd controls both, `1.0` is a convenience
default when `--a2a-version` is omitted. A deployed hosted A2A implementation must
support `1.0` (`1.0.0` in deployment YAML) and match the requested wire version,
regardless of other protocols. For automatic remote protocol selection and A2A enablement
checks, azd reads the current Foundry endpoint configuration when the caller can
read agent metadata. Local working-tree definitions and saved deployment protocol
lists are not authoritative for deployed capabilities. Saved endpoints can still
provide routing hints, but only currently enabled protocols are selected when live
configuration is available. Explicit Responses/Invocations requests and lifecycle
commands skip this capability metadata read. Lifecycle commands use the protocol
saved with the current invocation for the selected target, so protocol changes
or an explicit `invoke --version` do not redirect them to older work. Current
work is tracked independently of session versions, and printed follow commands
include the accepted Response ID. Older state with one saved work type can be
inferred; if it contains both Response and Invocation IDs without a current
selection, pass `--protocol` explicitly. Saved endpoint routing is only a fallback
when no saved invocation identifies a protocol.

A prompt agent's public endpoint must enable both `a2a` and `responses`; declaring
a hosted implementation protocol in local YAML does not publish that endpoint.
Optional metadata inspection is limited to five seconds, or a shorter invocation
timeout. If metadata cannot be read, such as for an endpoint-only consumer without
`agents/read`, azd leaves validation to Foundry rather than treating the read
failure as a disabled protocol. Use `--protocol` explicitly when routing is
ambiguous. If `--version` matches the saved deployment, azd can retain its single
saved protocol while it remains enabled, even when a newer agent version is latest.
An explicit `--version` uses version-scoped session/conversation state and cannot
reuse a session cached under a different saved deployment version. `sessions create`
uses the same version mapping, so `invoke --version` reuses a session created for
that version. `sessions delete` clears matching session IDs across the selected
target's version caches without changing saved conversations or invocation IDs.
Full-agent deletion clears that target's remote version caches and legacy imports,
without clearing other agents or local state. Select competing unmarked legacy
invocation records with explicit `--protocol` and `--id` rather than guessing which is newer.
Version-specific compatibility remains enforced by Foundry for the
selected version or session, not inferred from the latest working-tree source.
Request and file-argument validation remain blocking. Translation availability
and restrictions can vary by service rollout.

```bash
azd ai agent invoke -p a2a "Hello!"
```

With the preview disabled, plain messages use A2A 0.3. To preserve that behavior after enabling it, use
`azd ai agent invoke -p a2a --a2a-version 0.3 "Hello!"`.

Formatted A2A output prints the returned **Context ID** instead of a session summary.
Tasks also show their **Task ID** and **State**, retaining the protocol's native enum
spellings. Failed, canceled, and rejected send Tasks return an error rather than
displaying partial artifacts as completed answers; their IDs and text or structured
status-message diagnostics remain available for inspection.
Input-required and auth-required states show the agent's prompt for follow-up.
Successful `tasks/cancel` (0.3) and `CancelTask` (1.0) requests instead return success
with the canceled Task's IDs, state, and any status detail, not partial artifacts.
Successful `tasks/get` (0.3) and `GetTask` (1.0) lookups also return success for
failed, canceled, or rejected Tasks, showing IDs, state, and status detail instead
of formatting partial artifacts as completed answers.

Use `--context-id` to return to an earlier context after using another one. For an
Echo agent, prepare two first-turn request files from the JSON-RPC examples below:
give them distinct request/message IDs and omit `message.contextId`. Record their
returned Context IDs as A and B, and confirm they differ before continuing:

```bash
azd ai agent invoke echo -p a2a --a2a-version 1.0 -f start-a.json --output raw
azd ai agent invoke echo -p a2a --a2a-version 1.0 -f start-b.json --output raw
azd ai agent invoke echo -p a2a --a2a-version 1.0 --context-id "<context-a>" "Return to A"
azd ai agent invoke echo -p a2a --a2a-version 1.0 --context-id "<context-b>" "Return to B"
```

The follow-ups must return A and B respectively, with fresh Task IDs and the expected
Echo replies. Context selection provides correlation/routing, not automatic model
memory; an executor must manage its own conversation state. First-turn context
creation and hosted-session affinity are service-owned contracts. Do not assume
`--new-session` creates a new A2A context.

`--context-id` works with A2A 0.3 and 1.0, including local invocation. It is an
opaque A2A conversation identifier, not a Foundry session ID. When it is provided,
azd omits cached session routing so Foundry can resolve the selected context.
Explicit `--session-id` or `--version` still selects caller-specified hosted routing;
omit those flags when the context should select its own session. Authorization,
expiration, and agent-specific context support remain enforced by the service.
If the response omits a context ID, azd does not invent one from another identifier.

The flag is for plain A2A messages only. Do not combine it with `--input-file`,
`--conversation-id`, `--new-session`, or `--new-conversation`. For complete
JSON-RPC files, put `contextId` in `params.message`; the file is still sent unchanged.
For hosted files, an embedded context ID alone does not bypass the cached session.
Omit `--version` and pass `--new-session` to omit that cached route, or use
`--session-id` to select the matching hosted session explicitly. These hosted
routing flags remain unsupported with `--local`.
Raw output keeps the original response, including its `contextId`, without adding
ID/state summaries. Other protocols keep their existing session/conversation flags.
This feature adds no context-reset flag or new local context-persistence mechanism.

Generated 0.3 requests leave execution and output modes unspecified, preserving the
non-blocking default. A Task may still be in progress; azd prints the initial response
without polling. A2A 1.0 uses its [synchronous default](https://a2a-protocol.org/v1.0.0/specification/#322-sendmessageconfiguration),
waiting for a terminal state or an input/authentication request.

**File input requires an explicit version.** When using `--input-file` (`-f`)
with A2A, always pass `--a2a-version 0.3` or `--a2a-version 1.0`, even when
A2A hosted agent YAML declares a version. No heuristic infers the version
from agent configuration or the request body.

The file must contain a complete public JSON-RPC request for the selected A2A
version, not a version envelope. The CLI sends the file bytes unchanged; it
does not wrap, rewrite, or convert the body. The caller must match the body
to `--a2a-version`, which selects the `A2A-Version` header.

Formatted output supports non-streaming JSON-RPC responses. For streaming methods
(`message/stream` or `SendStreamingMessage`), use `--output raw` to stream the SSE
response without parsing it.

For example, save this complete A2A 1.0 request as `a2a-request-1.0.json`:

```json
{
  "jsonrpc": "2.0",
  "id": "hello-1",
  "method": "SendMessage",
  "params": {
    "message": {
      "messageId": "hello-message-1",
      "role": "ROLE_USER",
      "parts": [{"text": "Hello!"}]
    },
    "configuration": {
      "acceptedOutputModes": ["text/plain"],
      "returnImmediately": false
    }
  }
}
```

```bash
azd ai agent invoke -p a2a --a2a-version 1.0 --input-file a2a-request-1.0.json
```

For A2A 0.3, save this request as `a2a-request-0.3.json` instead:

```json
{
  "jsonrpc": "2.0",
  "id": "hello-1",
  "method": "message/send",
  "params": {
    "message": {
      "kind": "message",
      "messageId": "hello-message-1",
      "role": "user",
      "parts": [{"kind": "text", "text": "Hello!"}]
    }
  }
}
```

```bash
azd ai agent invoke -p a2a --a2a-version 0.3 --input-file a2a-request-0.3.json
```

`--a2a-version` is valid only for A2A; do not use it with Responses or
Invocations. It is separate from `--version`, which continues to select a
**deployed agent version**, not an A2A protocol version. `--version` is not
supported for local A2A invocation.

### Local A2A invocation

Run your A2A server with `azd ai agent run`, then invoke it from another terminal:

```bash
azd ai agent run --port 9090
# In another terminal, with AZD_ALPHA_ENABLE_AGENTS_A2A=true:
azd ai agent invoke --local -p a2a --port 9090 --a2a-version 1.0 "Hello!"
azd ai agent invoke --local -p a2a --port 9090 --a2a-version 1.0 -f a2a-request-1.0.json
```

Requests go directly to `http://localhost:<port>/a2a` (default port `8088`,
configurable with `--port`). Your local server must expose `POST /a2a`.
This fixed route is an azd local transport convention, not a path mandated by
the A2A specification. Redirects and alternate routes are not followed.

Existing A2A version rules apply locally, and request files are sent unchanged.
Local A2A sends no Foundry authentication or routing headers and persists no
session state. For continuity, use `--context-id` with a plain message, or provide
A2A `contextId`/`taskId` in a request file.
These flags are unsupported: `--session-id`, `--new-session`, `--conversation-id`,
`--new-conversation`, `--version`, `--user-identity`, `--call-id`, and `--client-header`.
Platform diagnostics are unavailable; omit `--debug-latency` or set it to `false`.

Use `--output raw` for streaming replies. `--timeout` covers the request and response
(default 1800 seconds; `0` disables it); startup connection retries have a separate
60-second limit. Timeout or Ctrl+C stops the HTTP request, not the A2A task.

For completed Tasks in **both A2A 0.3 and 1.0**, default output prefers answer
artifacts over generic status messages such as “Done.” Tasks awaiting completion prefer status
messages so prompts and progress remain visible, falling back to
artifacts when no status text is present. History is the final text fallback.
Use `--output raw` to inspect the complete HTTP response and JSON-RPC envelope.

A2A hosted-agent session affinity is service-controlled, even with a session or
context ID. In-memory task stores may return `TaskNotFound` on later requests.

## Long-running invocations

Long-running agent invocation is generally available without a preview opt-in.
`invoke --long-running`, `invoke --no-wait`, and the `invocations` command group
are always discoverable in help. This graduation applies to the CLI capability;
service, protocol, subscription, and regional availability requirements remain unchanged.

```bash
azd ai agent invoke "Hello" --long-running --no-wait
azd ai agent invocations show
azd ai agent invocations follow
azd ai agent invocations cancel
```

`--long-running` continues service-side execution after disconnection and remains
remote Responses-only. `--no-wait` requires `--long-running` and returns after
receiving the Response ID. Explicit `--timeout` and `--output raw` remain
unsupported with `--long-running`. Lifecycle protocol support, authentication,
ID selection, persistence, replay, and cancellation behavior are unchanged; see
[long-running invocation primitives](docs/specs/long-running-agent-invoke.md).

## Invoke latency diagnostics

Remote Hosted Agent `azd ai agent invoke` calls using Responses or Invocations
request platform latency diagnostics by default. Successful calls show a compact
summary after the client timing line, for example:

```text
Client elapsed: 9.172s
Platform latency (cold): response headers 8859 ms
  preprocess 178 ms | infra 1439 ms | readiness 4493 ms | container 2749 ms
```

Use `azd ai agent invoke --debug-latency=false "Hello"` to disable collection and
the summary. The setting is independent of the global `--debug` logging flag.
`--output raw` includes the returned HTTP headers without adding a formatted
summary. Local, prompt-agent, and A2A invokes do not request platform diagnostics.
Explicitly enabling diagnostics with `--debug-latency` or `--debug-latency=true`
on these routes is rejected after route resolution. Omit the flag or use
`--debug-latency=false` to invoke them without platform diagnostics.

`Client elapsed` measures the client-observed invocation duration, including
response reading. It replaces the previous `Server responded in ... (first byte: ...)`
line and remains available when platform diagnostics are disabled or unavailable.
Neither timing includes CLI startup, token acquisition, or separate
conversation/session creation. The platform values describe the original
invocation up to response headers. Response headers are not
the first response body byte or the first model token. Container response time
also includes request forwarding, connections, retries, and policy buffering; it
is not a model-only inference measurement.

Warm requests omit infrastructure setup and container readiness instead of
reporting zero. Missing fields are not synthesized. Background Responses
(`--long-running`, including `--no-wait`) and `202` Invocations show platform
overhead only. With `--no-wait`, the summary describes request setup, not completion
of background work. Existing invocation polling can pick up the original POST's
persisted metrics, without an additional request. Unavailable or invalid diagnostics
do not turn a successful agent call into an error. This summary does not wait for
trailers or change SSE termination.

## Running Local Agents

`azd ai agent run` starts the selected agent locally. A2A-only agents open no
browser client; once ready, azd suggests a local invocation command with the
selected port and preview-compatible wire version. `--inspector-port` is rejected
because no Inspector is opened.

Other agents retain their existing client routing: Activity uses Microsoft 365
Agents Playground; other profiles use Agent Inspector. Client launch is
best-effort: if unavailable, the agent keeps running.

Use `--no-client` to run only the local agent process for any profile
(`--no-inspector` remains a deprecated alias):

```bash
azd ai agent run --no-client
```

## Publishing a Digital Worker

An Activity-protocol hosted agent can be published as a Microsoft 365 Digital
Worker. Declare the Digital Worker settings on the `azure.ai.agent` service in
`azure.yaml`, deploy the agent, and then publish it:

```yaml
services:
  my-digital-worker:
    host: azure.ai.agent
    project: src/my-digital-worker
    language: python
    kind: hosted
    name: my-digital-worker
    protocols:
      - protocol: activity
        version: 2.0.0
    activity:
      digitalWorkerType: m365
      publish:
        publishScope: tenant
        agentDisplayName: My Digital Worker
        optionalPermissionScopes:
          - resourceAppId: ea9ffc3e-8a23-4a7d-836d-234d7c7565c1
            scopes:
              - McpServers.Mail.All
              - McpServers.Calendar.All
        accessBoundaries:
          - read.1on1.developers
          - write.1on1.developers
```

The `activity.publish` block is shared Microsoft 365 app publish metadata for
Activity agents. When `digitalWorkerType` is `m365`, azd enforces tenant scope
and sends `digital_worker_type: m365` when creating the agent. Omit
`digitalWorkerType` for simple mode.
After deployment, the service-returned Digital Worker type controls pack and
publish behavior. The publish request sets `publishAsAutopilot` automatically;
the publish block itself is optional.

`optionalPermissionScopes` selects additional Microsoft 365 permissions such as
WorkIQ MCP scopes. `accessBoundaries` accepts the supported
`read.1on1.developers`, `write.1on1.developers`,
`read.group.developers`, and `write.group.developers` values. Omitting
`accessBoundaries` preserves the current service configuration; an explicit
empty array clears it.

```bash
azd deploy
azd ai agent publish
```

For simple Activity agents, `publishScope` accepts `shared` or `tenant`. For an
`m365` Digital Worker, `publishScope` is always `tenant`.
An explicit `azd ai agent publish --scope <scope>` overrides the configured
value where allowed by the use case. Use `--display-name` and `--app-version`
to override the corresponding configured publish metadata for one command
invocation. Repeat `--optional-permission-scope <resource-app-id>=<scope>` or
`--access-boundary <boundary>` to replace the configured values for one
publication. Use `--clear-access-boundaries` to send an explicit empty array and
clear existing boundaries.

The Agent Inspector UI binds port `8087` by default. Use `--inspector-port` to
move it, which is what you need when running two agents side by side or when a
stale process still holds the default port:

```bash
azd ai agent run --port 9091 --inspector-port 9002
```

`--inspector-port` is rejected when it cannot be honored:

- with `--no-client` (or the deprecated `--no-inspector`), since no local client
  is opened and the port would go unused;
- for A2A-only agents, which never open Agent Inspector; and
- for agents that use Agent Inspector, when it matches `--port`, since the agent
  binds that address first and the inspector would then fail to bind it.

azd also warns, without failing the run, when `--inspector-port` cannot take
effect: activity-protocol agents open the Microsoft 365 Agents Playground
rather than the Agent Inspector.
For Inspector profiles, `--port 8087` on its own also warns about a collision
with the inspector's default UI port.

### Local client route telemetry

When installed from the official registry, the extension reports the
`local_client.route.selected` usage event after `azd ai agent run` resolves the
service and protocol profile. Its `ext.route` attribute is exactly one of:

- `inspector` for a non-activity agent that is not A2A-only;
- `playground` for an activity-protocol agent; or
- `suppressed` for A2A-only agents, or when `--no-client` or the deprecated
  `--no-inspector` is set.

The event is emitted before checking client availability, starting the local
agent, or launching a client. It records route selection, not successful client
launch.

## Initializing a Project

When selecting an existing Microsoft Foundry project, init reads its project
endpoint and the account's custom subdomain from Azure Resource Manager. The
custom subdomain can differ from the account resource name; the ARM project ID
always keeps the real account name. These resolved endpoints are also used for
connection discovery and saved environment values. Missing endpoint metadata
uses the account's custom subdomain, then the account name as a compatibility
fallback. Failed metadata lookups or invalid endpoints stop initialization
instead of guessing, except one compatibility case: if account metadata is
forbidden (HTTP 403), init accepts a valid ARM-advertised project endpoint that
still matches the selected project. Missing or invalid advertised endpoints, and
all other account lookup failures, remain errors. Only Azure
`*.services.ai.azure.com` project endpoints are supported, not arbitrary
domains or reverse proxies.

Exporting an existing project with `--infra=bicep` or `--infra=terraform`
also verifies the configured endpoint against its ARM project before writing
infrastructure files, including when exporting an already initialized project.
Export requires Azure read access to the project and uses the same HTTP 403
account-read fallback as `init` when the project advertises a valid matching
endpoint; provisioning the exported Bicep or Terraform templates requires read
access to both the project and account.

The exported Bicep validates the final project ID and endpoint parameters in a
read-only deployment before its resource-changing modules and supporting resource
group can run. Mismatches fail without changing those resources, although the
validation deployment's history can remain. Keep both parameters consistent when
editing the generated files or switching environments.

When `azd ai agent init` scaffolds into a subdirectory, the `Next:` block starts
with `cd <folder>` before the provisioning command, even if that folder already
existed. Run the `cd` command first: init does not change your shell's working
directory. Initializing in the current directory does not need a `cd` hint.

For paths requiring shell-specific quoting, the block labels alternatives for
POSIX shells, PowerShell, and cmd.exe. Run only the navigation command for your
shell, then continue with the remaining steps. If cmd.exe cannot safely express
the path (for example, it contains `%` or `!`), use the PowerShell alternative.
Drive-qualified paths also show these alternatives so cmd.exe switches drives.
PowerShell alternatives preserve both straight and smart apostrophes literally.
Paths containing smart double quotes also use the shell-specific alternatives.
The same applies to paths starting with a Unicode dash that PowerShell treats
as a parameter prefix.

Run command hints labeled `POSIX shell` in a shell such as Bash or Zsh. In
`azd ai agent sample list --output json`, `initCommand` is empty if the source
needs shell-specific quoting or cannot be displayed safely. When invoking the
CLI without a shell, pass `manifestUrl` or `repoUrl` as one argument to the
corresponding init command.

### Initialization failures

Init checks for a project manifest in the selected project directory before
asking the host to load it. If a manifest exists but the host cannot load it,
Init reports the error instead of scaffolding. A missing or unknown reason from
the host does not mean the project is missing. If the host cannot confirm
project discovery or does not support the beta lookup, follow the upgrade
guidance, then retry from the intended directory. When scaffolding a new project
from code or a prebuilt image, Init also checks the actual destination and
refuses to scaffold over an existing `azure.yaml` or `azure.yml`.

### Environment reference validation

`azd ai agent init` validates environment references before scaffolding or
saving environment values, including with `--no-prompt`. Generated resource
service `env:` blocks use the same check. Errors name the service and field
path, including array indices and `$ref` targets.

Supported forms are `${VAR}`, `${VAR:-default}` (with a literal default or
`${{...}}`), `$${VAR}` for literal text, and `${{...}}` for Foundry
expressions. Shell operators (`${VAR:=x}`, `${VAR:+alt}`, `${VAR:?message}`,
`${VAR#prefix}`, `${VAR:0:3}`) and nested references (`${OUTER:-${INNER}}`)
are rejected; use a single `${VAR}` or a literal default instead.

Discovery checks only provider-expanded fields: agent
`environmentVariables[*].value`; connection `target`, `credentials`,
`metadata`, `audience`, `authorizationUrl`, `tokenUrl`, `refreshUrl`,
`connectorName`, and `scopes`; project network VNet IDs and DNS subscription;
routine `action.input`; and toolbox `endpoint` and `tools`. Generated service
`env:` blocks scan the same connection and toolbox fields. Skill fields,
toolbox descriptions, connection `category` and `authType`, hooks, and other
hosts stay literal.

## Migrating Legacy Agent Configuration

New Foundry agent projects keep the agent definition directly on the
`azure.ai.agent` service entry in `azure.yaml`. Older projects may still have the
definition in an `agent.yaml`/`agent.yml` file, an AgentManifest file, or under
the service's `config:` block. Runtime commands reject those implicit and nested
sources with migration guidance.

For an existing azd project, `azd ai agent add <name> --file <path>`
validates a direct definition and adds or updates only that Agent service.
The positional service key is not the Foundry Agent identity in the definition.
The command does not adopt another project, authenticate to Azure, create
resources, copy source files, or deploy. For full sample or project adoption,
use the `azd ai agent init --template <path>` workflow.

The definition may be YAML or JSON and must use a supported direct Agent kind:
`prompt`, `hosted` (including code deployment), `voice`, or the `prompt-voice`
compatibility name. The service stores a root `$ref` relative to the directory
containing `azure.yaml`; nested references resolve relative to the file that
declares them. The project must declare exactly one `azure.ai.project` service
before the command writes. `--project` can confirm that service key, and
`--source` overrides the Agent service's project directory with an existing
directory inside the current project.

When adding or updating a service, the command rejects numeric scalar tokens
that cannot survive the project API's double-precision representation without
changing their value. Quote YAML dates and timestamps, such as
`apiVersion: "2025-01-01"`,
to keep them as strings. Scalar token checks cover the entire project document,
including top-level extension fields and dependency service properties, because
the project API saves the whole file. Validation failures and unchanged
declarations leave the project tree untouched; the shared Agent authoring lock
lives in the user cache.

Move a direct agent definition to service-level properties in `azure.yaml`:

```yaml
services:
  my-agent:
    host: azure.ai.agent
    project: .
    kind: hosted
    name: my-agent
    description: My hosted agent
```

Alternatively, keep a direct definition in a separate file and reference it
explicitly from the service with a root `$ref`, for example
`$ref: ./definitions/agent.json`. Prompt, hosted (including code deploy), voice,
and prompt-voice agents support YAML or JSON definitions. The basename can be
anything, including a legacy-looking name such as `agent.yaml`; prompt-agent
references accept `.yaml`, `.yml`, and `.json` extensions. The file content must
be a supported direct agent definition. An `agent.manifest.yaml` template wrapper
must first be converted or extracted.

Prompt-agent root references must stay within the project directory and resolve
relative to the directory holding `azure.yaml`, not the service's `project`
directory. Nested `$ref` includes and relative instructions
paths inside a definition resolve relative to that file. Hosted code packaging
still uses the service's `project` directory. Keep core service fields such as
`project`, `language`, `image`, `docker`, and `env` in `azure.yaml`, not in the
root reference target.

### Environment variables under `config:`

Older projects could also set environment variables in an `env:` block nested
under the service's `config:`. That position is no longer read: azd takes the
service environment only from the service-level `env:`. Runtime commands fail
when an agent service still carries a non-empty `config:` block. Move those
environment values to the service-level `env:` before running the agent.

Move them up one level to fix it:

<!-- azd:doc-example partial -->
```yaml
services:
  my-agent:
    host: azure.ai.agent
    project: .
    env:
      API_KEY: ${SECRET}
      LOG_LEVEL: debug
```

Hosted Agent Service environment variable names must start with a letter or
underscore and contain only letters, digits, or underscores. For example,
`API_KEY` is valid, while `api-key` is not. `azd deploy` validates these names
before contacting Foundry Agent Service.

## Prompt agent memory

Prompt agents can declare one memory store for azd to provision and attach
through a memory-search tool. Prompt memory properties use camelCase:

```yaml
services:
  my-agent:
    host: azure.ai.agent
    kind: prompt
    name: my-agent
    model: gpt-5-mini
    instructions: Remember useful details from earlier conversations.
    memory:
      store: conversation-memory
      chatModel: gpt-5-mini
      embeddingModel: text-embedding-3-small
      scope: "{{$userId}}"
      updateDelay: 300
      maxMemories: 5
      options:
        chatSummaryEnabled: true
        userProfileEnabled: true
        proceduralMemoryEnabled: false
        defaultTtlSeconds: 2592000
        userProfileDetails: Remember stable preferences.
```

Before creating the store, `memory.chatModel` and `memory.embeddingModel` resolve
environment references and deployment bindings just like the agent's `model`.
Reused or replacement deployments use their reconciled names; a binding that
skips either model stops deployment before store creation.

## Content safety policies

A hosted or prompt agent can be bound to an Azure AI Content Safety (RAI) policy so every
request and response it handles is screened by that policy. Declare it with a
`policies` list on the `azure.ai.agent` service entry in `azure.yaml`:

```yaml
services:
  my-agent:
    host: azure.ai.agent
    project: .
    kind: hosted
    name: my-agent
    policies:
      - type: rai_policy
        raiPolicyName: /subscriptions/<subscription-id>/resourceGroups/<resource-group>/providers/Microsoft.CognitiveServices/accounts/<account-name>/raiPolicies/<policy-name>
```

For prompt agents, use the same `policies` entry with `kind: prompt`:

```yaml
services:
  my-agent:
    host: azure.ai.agent
    kind: prompt
    model: gpt-4.1-mini
    instructions: You are a helpful assistant.
    policies:
      - type: rai_policy
        raiPolicyName: /subscriptions/<subscription-id>/resourceGroups/<resource-group>/providers/Microsoft.CognitiveServices/accounts/<account-name>/raiPolicies/<policy-name>
```

`policies` is optional. For hosted agents, it applies to both deploy modes —
container images and code deploys (`codeConfiguration`) alike.

Details:

- `type` is required. `rai_policy` is currently the only supported value.
- `raiPolicyName` is required for `rai_policy` and takes the **full ARM resource
  ID** of the policy, not its short name. Built-in policies such as
  `Microsoft.DefaultV2` still need the full ID, with the account that hosts them
  in the path.
- Create or list policies on the Foundry account first — azd does not create the
  policy, it only associates the agent with an existing one. For prompt and
  managed agents, `azd ai agent init` lists the policies on the selected account
  and can bind one for you; see `--rai-policy`.

## Voice agents

The azd Voice authoring and lifecycle experience is generally available and no
longer requires `AZD_ALPHA_ENABLE_AGENTS_VOICE`. This graduation applies to the
CLI feature gate; individual models, protocols, service features, subscriptions,
and regions can still have their own preview status and availability requirements.

Use the existing commands to discover options and create a managed prompt voice agent:

```bash
azd ai agent --help
azd ai agent init --help
azd ai agent init --kind prompt-voice --agent-name support-voice --model gpt-realtime
```

Run the deployment commands from the generated project directory containing
`azure.yaml`:

```bash
azd provision
azd deploy
```

### Managed prompt voice

The following `azure.yaml` example uses a service-hosted model; no separate model
deployment is required. `kind: voice` and the compatibility alias
`kind: prompt-voice` are both accepted. Initialization retains its existing
`prompt-voice` output; changing the kind is not required.

```yaml
name: support-voice
services:
  ai-project:
    host: azure.ai.project
  support-voice:
    host: azure.ai.agent
    kind: voice
    name: support-voice
    uses:
      - ai-project
    modelType: managed
    model:
      id: gpt-realtime
    instructions: You are a concise customer support assistant.
    voice: en-US-AvaNeural
infra:
  provider: microsoft.foundry
```

### Bring your own model deployment (BYOM)

For an existing compatible deployment in your Foundry resource, use
`modelType: self_deployed` and set `model.id` to its **deployment name**, not
necessarily its model name. Replace the endpoint and deployment name below with
your own values. The referenced deployment must exist before agent deployment;
setting these fields does not create a model deployment.

```yaml
name: support-voice-byom
services:
  ai-project:
    host: azure.ai.project
    endpoint: https://example.services.ai.azure.com/api/projects/example-project
  support-voice-byom:
    host: azure.ai.agent
    kind: voice
    name: support-voice-byom
    uses:
      - ai-project
    modelType: self_deployed
    model:
      id: my-realtime-deployment
    instructions: You are a concise customer support assistant.
    voice: en-US-AvaNeural
infra:
  provider: microsoft.foundry
```

Edit existing voice settings in `azure.yaml`; `--voice` applies when initializing
a new prompt voice agent and is rejected when the chosen init flow cannot use it.
Advanced settings such as `audio`, `structuredInputs`, `tools`, `greeting`, and
`avatar` are described by the
[agent service schema](schemas/azure.ai.agent.json).
Use `audio.input.format.rate` or `audio.output.format.rate` only for PCM sample
rate (`24000`); omit format rate for G.711. Use `audio.output.speed` for speech
speed. Legacy `handoff` and `audio.output.voice.rate` values are unsupported by
the GA API.
See [hosted voice wrappers](#hosted-voice-wrapper-service-preview) for `conversationEngine`
and [telephony bindings](#prompt-voice-telephony-bindings) for phone-provider setup.

To try a prompt voice agent or hosted voice wrapper, open your project in the
[Microsoft Foundry portal](https://ai.azure.com). `azd ai agent invoke` does not
implement voice conversations; recognized voice services receive portal guidance.
Programmatic clients use the voice WebSocket endpoint with a Voice Live client.
Use the project-level `azd deploy` workflow above for voice services.

### GPT Live voice agent (preview)

GPT Live is an advanced native Live protocol under the same service `kind: voice`.
It is initialized from a complete manifest, like Hosted Voice, so the existing
prompt voice init flow and flags remain unchanged:

```bash
azd ai agent init -t ./schemas/examples/gpt-live.azure.yaml
azd provision
azd deploy
```

The manifest references an **existing compatible GPT Live model deployment**.
The deployment and the subscription-scoped GPT Live service gate must already be
available; azd does not infer Live from a model name or provision the model in
this example.

```yaml
name: gpt-live-agent
services:
  ai-project:
    host: azure.ai.project
  gpt-live-agent:
    host: azure.ai.agent
    kind: voice
    name: gpt-live-agent
    uses:
      - ai-project
    subProtocol: live
    modelType: self_deployed
    model:
      id: gpt-live-1
    instructions: You are a concise spoken English teacher. Always delegate grammar correction requests before answering.
    store: false
    audio:
      format:
        type: audio/pcm
        rate: 24000
      output:
        voice: marin
    delegation:
      type: responses
      responses:
        model: gpt-5.6-terra
        instructions: Return concise grammar guidance for the spoken teacher.
infra:
  provider: microsoft.foundry
```

The persisted definition uses the service discriminator `sub_protocol: live`.
GPT Live is self-deployed only and uses native audio, template greeting, structured
inputs, and `client`, `responses`, or `foundry_managed_agent` delegation. It is
mutually exclusive with Voice Live-only fields such as `conversationEngine`,
avatar, telephony, STT/VAD settings, root tools, handoff, and output modalities.

GPT Live clients connect to
`/agents/{name}/endpoint/protocols/voice/live/sessions?api-version=v1` and use the
native Live event protocol. `azd ai agent invoke` is not a native audio client;
use a GPT Live-compatible client or Dashboard. Do not use the ordinary
`/endpoint/protocols/voice` route for this definition.

## Prompt voice telephony bindings

Prompt voice agents can declare Foundry-side telephony bindings in `azure.yaml`.
This lets `azd deploy` bind an existing phone-provider route to the deployed
agent. Telephony is only supported for voice services. Use `kind: voice` for new
managed voice agents; `kind: prompt-voice` remains a compatibility alias.

```yaml
services:
  support-voice:
    host: azure.ai.agent
    kind: voice
    name: support-voice
    model:
      id: gpt-realtime
    telephony:
      bindings:
        - provider: twilio
          identifier: "+14255550123"
          connection: telephony-twilio
        - provider: acs
          identifier: "28:orgid:00000000-0000-0000-0000-000000000001"
          connection: telephony-acs
```

Prerequisites:

- The phone provider account/resource and phone number already exist.
- The Foundry project connection named by `connection` already exists.
- Provider-side callbacks, such as Twilio webhooks or ACS Event Subscriptions,
  are configured by the user/admin.

Supported providers and identifiers:

- `twilio`: use a Twilio phone number in E.164 format, such as `+14255550123`.
- `acs`: use `28:orgid:<guid>` for Teams Phone Extensibility Resource Accounts
  (the YAML provider name remains `acs` for compatibility). azd maps this to the
  canonical `teams_phone_extensibility` provider and sends the GUID as
  `resource_account_object_id`. Legacy `4:+<E.164>` ACS-purchased-number IDs are
  rejected during authoring validation because the canonical GA contract cannot deploy them.

Deploy lists every page of canonical bindings and matches provider identities
without deriving binding IDs. If exactly one active remote binding matches the
YAML, deploy continues. Missing bindings are created with repeatability headers.
Drift or duplicate matches fail safely instead of changing or deleting remote
routing. Existing per-binding `transferTargets` YAML remains migration-compatible:
omitting it leaves the singleton unmanaged, while an explicit empty list manages
an empty singleton. Multiple declarations must describe the same named targets
(order does not matter). azd validates supported `pstn`, `teams`, and `sip`
destinations locally. After binding reconciliation it validates the singleton;
it replaces a drifted singleton only when this deployment created a binding, and
uses the current ETag. Otherwise drift, unknown remote destination kinds, and
unconfirmed writes fail safely with manual-reconciliation guidance.

Cleanup: delete telephony bindings before deleting test agents. The service may
leave bindings behind when an agent is deleted, so do not rely on agent deletion
as binding cleanup.

List bindings to obtain the service-generated opaque ID and ETag, then delete the
binding before deleting the agent:

```bash
curl \
  -H "Authorization: Bearer $TOKEN" \
  "$PROJECT_ENDPOINT/agents/$AGENT_NAME/telephony/bindings?api-version=v1"

curl -X DELETE \
  -H "Authorization: Bearer $TOKEN" \
  -H "If-Match: $BINDING_ETAG" \
  "$PROJECT_ENDPOINT/agents/$AGENT_NAME/telephony/bindings/$BINDING_ID?api-version=v1"
```

Treat `BINDING_ID` as opaque: URL-escape the value returned by the list API and
do not construct it from the provider or phone number. Use the item `etag` from
the list response (or the `ETag` header from binding GET) as `BINDING_ETAG`.

### Moderating invocations-protocol traffic

For hosted agents that expose the `invocations` protocol, the RAI policy alone is not
enough: the content-safety proxy needs to be told **where the text lives** in the
request and response bodies. Without that it has nothing to submit to the policy,
so no content is actually screened. Supply an `invocationsModeration` block on the
`rai_policy` entry:

```yaml
services:
  my-agent:
    host: azure.ai.agent
    project: .
    kind: hosted
    name: my-agent
    protocols:
      - protocol: invocations
        version: "1.0.0"
    policies:
      - type: rai_policy
        raiPolicyName: /subscriptions/<subscription-id>/resourceGroups/<resource-group>/providers/Microsoft.CognitiveServices/accounts/<account-name>/raiPolicies/<policy-name>
        invocationsModeration:
          responseMode: both
          inputContentType: json
          outputContentType: json
          inputPaths:
            - $.input
          outputPaths:
            - $.output
          streamSelectors:
            - eventType: response.output_text.delta
              textField: delta
```

Fields:

| Field | Required | Description |
| --- | --- | --- |
| `responseMode` | yes | `non_streaming`, `streaming`, or `both`. |
| `inputContentType` | no | `json` (default) or `text`. |
| `outputContentType` | no | `json` (default) or `text`. |
| `inputPaths` | when `inputContentType` is `json` or omitted (it defaults to `json`) | Selector expressions locating the request text. |
| `outputPaths` | when `responseMode` includes non-streaming and `outputContentType` is `json` or omitted (it defaults to `json`) | Selector expressions locating the buffered response text. |
| `streamSelectors` | when `responseMode` includes streaming and `outputContentType` is `json` or omitted (it defaults to `json`) | `eventType` (required) and `textField` per server-sent event frame. See [Selectors and field names](#selectors-and-field-names). |

#### Selectors and field names

`inputPaths` and `outputPaths` are **selector expressions**. They support `$` for
the document root, dotted members, array indexes, and `[*]` wildcards — for
example `$.messages[*].content`. They are not a full JSONPath implementation.

`textField` is **not** a selector: when provided, it is the non-empty, exact
**name of a field** on the matched event payload, with no surrounding whitespace.
Write `delta`, not `$.delta`, `""`, or `" delta"`. It defaults to `delta` when
omitted.

`eventType` is matched exactly, with no surrounding whitespace, against the value
of the `type` field *inside* the event's `data:` payload, not against the SSE
`event:` line. So for a frame like

```text
data: {"type": "response.output_text.delta", "delta": "Hi"}
```

the selector is `eventType: response.output_text.delta` with `textField: delta`.

> **Why this matters:** a `textField` that names no field on the payload yields no
> text, so that event contributes nothing to moderation. A `$.`-prefixed or
> whitespace-padded value therefore silently disables screening for every frame it
> applies to. azd rejects those values for this reason.

`invocationsModeration` is only valid on a `hosted` agent whose `protocols` list
includes `invocations`. Declaring it elsewhere — on another agent kind, or on an
`invocations_ws`-only agent, which does not go through the content-safety HTTP
proxy — fails validation rather than silently deploying a policy that never runs.

> **Understanding `responseMode`:** it declares which response *shapes* the
> container can produce, **not** "input and output". Input is always moderated.
> For the output side the proxy inspects the actual response `Content-Type` and
> runs exactly one gate: the SSE gate for `text/event-stream`, the buffered gate
> otherwise. Use `both` only for containers that genuinely answer both ways —
> if a response arrives in a shape `responseMode` did not declare, the request
> fails closed rather than skipping moderation.

Set `inputContentType`/`outputContentType` to `text` when the body is plain text;
the whole body is then moderated and no paths are needed for that direction.

### Reuse a source-build registry

Existing ACR reuse is a **default-off preview**, shared with the projects
extension. Set `AZD_ALPHA_ENABLE_FOUNDRY_ACR_REUSE=true` in the process running
azd. For PowerShell:

```powershell
$env:AZD_ALPHA_ENABLE_FOUNDRY_ACR_REUSE = 'true'
```

For POSIX shells use `export AZD_ALPHA_ENABLE_FOUNDRY_ACR_REUSE=true`; set the
same variable in CI jobs. Only `strconv.ParseBool` true forms enable it, not
`on`, `yes`, or core `azd config` alpha settings. Host-injected process values
are honored; the evaluator does not open dotenv files.

When disabled, `--acr-resource-id` and its help examples are hidden but still
parse and return explicit enablement guidance. Greenfield environment-only selections,
saved reuse bindings without legacy aliases, and unfinished access operations
also require the switch. Re-enable it for **preview, down, recovery, and
eject**, as well as setup, provision, package, publish, and deploy using reuse.
Disabled operations leave project files, environment values, saved context,
and Azure resources unchanged; they never fall back to creating a registry.
Automatic registry creation and code, prebuilt-image, and old connection
workflows without new reuse intent remain available. Other preview switches
cannot enable ACR reuse.

A bare `image` still defaults to source build and requests automatic registry
provisioning with the switch off; the provision/deploy consistency correction
is always on. Fresh create preserves normal outputs without a binding-only
project identity lookup, canonical binding creation, or new mode write off.
Saved create bindings retain identity validation and maintenance. Recovered
create ownership remains usable for safe operations, but is not newly
serialized or unset as persisted state while off.

Legacy existing-project `reuse-connect` environments without canonical reuse
bindings or pending operations retain their existing behavior without opt-in.
Canonical reuse and pending operations are checked before this exemption.
Template initialization checks the destination environment's pending state
without inheriting unrelated state from the caller's environment.

For greenfield reuse, the pre-operation check includes `existingAcrResourceId` present only in
generated/ejected `main.parameters.json` or `main.bicepparam` on a supported
`microsoft.foundry` root or layer, including custom paths and module names.
It runs before project hooks or independent package, publish, and deploy
handlers mutate state. JSON `${VAR}` substitutions use the host environment;
`.bicepparam` takes precedence and Bicep resolves its expressions. Parameter
checks retain normal Bicep installation and module restoration. Dependency
caches may be populated, but rejected reuse does not change project files,
environment/config values, saved context, or Azure resources. Invalid
parameters remain errors rather than being treated as non-reuse.

Provider initialization and `azd down` remain compiler-free. Down uses
recorded environment selectors, bindings, pending cleanup, and recovered
deployment facts instead of current parameter files. Recorded reuse still
requires the switch; a source-only selector that has not been deployed does
not block teardown. Non-reuse provisioning retains automatic Bicep setup.

The provision validation rule also honors this switch before registry
lookups. Mandatory lifecycle hooks, including prepackage, and independent
agent operations still enforce it when optional validation is skipped.

For hosted-container source builds in a new Foundry project, select an existing
registry during setup:

```powershell
azd ai agent init --src . --acr-resource-id "<registry-arm-id>"
```

Alternatively, save the registry in the active azd environment:

```sh
azd env set AZURE_CONTAINER_REGISTRY_RESOURCE_ID "<full-registry-arm-id>"
```

The projects extension saves the selection in the active azd environment.
`azd ai project add --new-project --acr-resource-id "<registry-arm-id>"` provides
the same project-level setup. Before provisioning, a setup flag overrides the environment's
`AZURE_CONTAINER_REGISTRY_RESOURCE_ID`; without either input, provisioning creates
a registry only when source builds need one. Setup displays the selected registry
as externally owned without introducing a registry picker.

Environment-only selections use the same validation, persisted reuse mode, and
ownership output. When reusing agent configuration, explicit and retained
selections require hosted-container source builds and supported Bicep
infrastructure before setup changes any files or environment values.
An unreadable environment stops selection rather than
defaulting to a new registry. A same-group registry ID alone is not evidence
that azd owns the registry. A deployed registry binding remains authoritative
when legacy registry output variables are missing.

Registry selection requires a Projects extension that accepts
`project add --new-project --acr-resource-id`. Init checks these flags with
captured command help before changing project files or environment values.
The help probe runs the Projects executable registered with the invoking
azd host, not another `azd` found on `PATH`.
The check does not print help into quiet or JSON output. An unsupported
extension or a failed capability check stops setup; flows without a selector
continue to work with older Projects versions.

Conflict messages identify the explicit flag, saved environment selector, or
deployed binding. Saved selectors also prevent selecting voice initialization
interactively. Use source builds or a separate environment for an incompatible
configuration; do not remove a deployed binding to bypass validation.
Source initialization checks the planned environment's local `.azure` state
even when a previous partial init did not leave an `azure.yaml` file.

The selector cannot be combined with `--image`, `--registry-connection`,
`--acr-connection`, `--project-id`, or code/prompt/voice deployment. Existing
connection-selection flows keep their meanings. Repeated provisioning retains
the deployed registry; switching an already provisioned project's registry is
not supported.

When adopting a template, init rejects an existing Foundry project endpoint
before scaffolding. Interactive source, template, and existing-configuration
setup check the chosen subscription against the registry before creating
project files or saving environment values. The new environment name, whether
explicitly requested or derived from the target directory (the current directory
for source init without a new folder), also determines the root or Foundry-layer
teardown group during preflight.
A successful preflight carries that subscription into setup without asking again.
Headless setup with missing Azure context continues to defer configuration.
Template adoption resolves the planned environment in the target directory,
including any retained target state from a partial initialization; it does not
inherit a different project's active environment or registry selection.
Saved registry selections receive the same input validation and subscription
preflight as an explicit flag. Template adoption rejects conflicting CLI inputs,
including explicit empty values, before scaffolding. Saved selections retain
container source-build mode when adopting a service without deployment
configuration.

Reuse supports embedded Bicep and Bicep eject, not Terraform. The registry must
be in the Foundry project's subscription (`AZURE_SUBSCRIPTION_ID`) and outside
every resource group managed by azd, including the Foundry group and application
groups, because `azd down` deletes them. `AZURE_RESOURCE_GROUP` cannot establish
all groups managed by another provider's templates. Reuse therefore requires
Foundry-only infrastructure; a non-Foundry root deployment or any non-Foundry
infrastructure layer is rejected even if the registry is outside the groups
named in environment values. Cross-subscription registry reuse is not supported.
azd preserves the external registry, images, and
administrator-managed grants, and cleans up only
access grants and related resources it can establish it owns. Customers manage
network reachability and image-publisher push permissions. See
[non-interactive configuration](../ai-non-interactive.md#azureaiprojects).

An external source-build registry selection supports `agentHosting`. The
Projects provider checks and grants image-pull access to the AKS kubelet
identity only; ordinary Foundry hosting uses the Project identity. Existing
registry network settings are retained, and customers must ensure AKS can reach
the registry. Re-eject older BYO AKS Bicep templates for the kubelet-only access
contract. See [Projects registry reuse](../azure.ai.projects/README.md#reuse-an-external-container-registry).

Both ordinary Foundry and BYO AKS reject automatic registry creation when account
network isolation is enabled. Select an external registry for source builds in
that case. Registry connections continue to use the Foundry Project identity,
separately from the kubelet's pull grants.

An `image` value alone still defaults to a source build, including with
`--no-prompt`. Explicit prebuilt selection requires
`docker.imagePassthrough: true` with a nonempty image. Add `registryConnectionId`
when a private registry connection is needed; it also requires
`docker.imagePassthrough: true`.
When importing a template with an ACR selection, init preserves this source-build
intent instead of converting an image-only service to prebuilt. Without an ACR
selection, template init retains its existing image-to-prebuilt behavior.
The legacy environment value `AZD_AGENT_SKIP_ACR=true` also selects prebuilt
deployment when the expanded image is nonempty.

A project-only Bicep eject retains a pending registry selection without freezing
`includeAcr` to `false`; later source-built agents determine demand at provision
time. Remove an older generated `parameters.includeAcr` object if it only records
the absence of agents at eject time. Deliberate user-authored overrides are
preserved.

Keep the generated Foundry layer on `microsoft.foundry`, including after
Bicep eject. Manually switching it to core `infra.provider: bicep` is
unsupported and outside this flag's enforcement contract, as is running
external IaC directly. Core Bicep preview does not run extension lifecycle
hooks; it cannot provide this extension's mandatory gate.

For an external ABAC registry, source builds require local Docker:
set `docker.remoteBuild: false` on each source-built agent service and grant the
image publisher Container Registry Repository Writer push permission.
Template adoption preserves an authored Docker block, including a block
containing only `remoteBuild: false`, and adds `project: .` when it is missing.
Hosted source initialization normally sets `docker.remoteBuild: true` unless
network injection requires local builds. That remote Quick Build path is not
supported with ABAC registry reuse: its current request does not authenticate the
source registry, and Repository Writer permission alone does not fix the request.
Provisioning rejects this combination. Use local Docker, a prebuilt image, or a
classic RBAC registry instead. Prebuilt images, code deployments, legacy project
connections, and unused project-only selections do not trigger the ABAC
remote-build restriction; selector scope and `agentHosting` validation still
apply.

### Hosted voice wrapper (service preview)

A hosted voice wrapper keeps Voice Live responsible for VAD, speech-to-text,
and text-to-speech while routing conversation logic to a hosted agent in the
same Foundry project. Hosted Voice samples use the same sample `azure.yaml`
flow as other current Hosted Agent and `invocations_ws` samples:

```powershell
azd ai agent init -t .\path\to\azure.yaml
```

The local path can be replaced with its public GitHub URL after the sample is
published.

When the sample project is already present with its `azure.yaml`, run
`azd ai agent init` from the project directory to reuse the existing azd
configuration before provisioning and deployment.

Run init from a project root containing `azure.yaml` or `azure.yml`, or from a
directory outside any existing project. Init refuses to run in a subdirectory
of a parent project. Without a local project, `--no-prompt` requires an explicit
template, source directory, or agent-defining input.

The sample `azure.yaml` contains both services and references the target by its
service name:

```yaml
services:
  ai-project:
    host: azure.ai.project

  voice-target:
    host: azure.ai.agent
    project: ./src/voice-target
    language: csharp
    kind: hosted
    name: voice-target
    uses:
      - ai-project
    protocols:
      - protocol: voice_conversation_engine
        version: 1.0.0
    container:
      resources:
        cpu: "1"
        memory: 2Gi
    codeConfiguration:
      runtime: dotnet_10
      entryPoint: VoiceHostedAgent.dll
      dependencyResolution: bundled

  voice-target-voice:
    host: azure.ai.agent
    kind: voice
    name: voice-target-voice
    uses:
      - ai-project
      - voice-target
    conversationEngine:
      type: hosted_agent
      name: voice-target
      version: deployed
    greeting:
      type: template
      text: Hello, how can I help?
    store: false
```

The `uses` edge deploys the target before the wrapper. `conversationEngine`
points at the hosted target service, and `version: deployed` pins the wrapper
to the target version produced by the current azd environment.

The target must be active. New targets declare `voice_conversation_engine/1.0.0`.
For backward compatibility, azd also accepts the existing `invocations_ws/1.0.0`
contract with both `voiceLiveCompatible=true` and `bridgeProtocolVersion=1.0`
metadata. This preserves existing Hosted Voice manifests without making the two
protocol endpoints interchangeable.
The target and wrapper are available without a Voice feature flag, including
the dedicated `voice_conversation_engine` and legacy `invocations_ws` paths.
Configure the conversation engine through the complete manifest shown above;
this protocol is not offered by the Hosted Agent init protocol picker.
`invocations_ws` remains an independent Hosted Agent protocol and does not
substitute for the conversation-engine endpoint. Model, instructions, tools,
and other conversation controls belong to the target;
the wrapper owns audio, voice, store, avatar, and greeting configuration.

## Invocations metadata discovery

For project-backed remote `azd ai agent invoke --protocol invocations` calls,
azd optionally caches `/invocations/docs/openapi.json` **after** the invocation
response has been handled successfully. For SSE and long-running invocations,
discovery follows stream completion or terminal success, respectively. The GET
uses the invocation's effective `agent_session_id`, including a server-assigned
ID from a fresh invocation. If no session ID is available, azd skips discovery
rather than sending a request without one. Explicit `--agent-endpoint` calls
do not use project metadata discovery.

Metadata failures do not replace a completed invocation's result.
Remote metadata redirects are not followed: 3xx responses are optional discovery
failures, so redirects cannot forward caller headers or drop the session binding.
Failure categories appear only with `--debug`. Interactive, non-raw invocations
show `Checking optional OpenAPI metadata...` during discovery; timing and `Next:`
guidance follow discovery. Redirected and raw output contain no metadata progress.
Raw response handling remains unchanged, including its
existing treatment of agent-error bodies.

Remote discovery has separate 10-second bounds for configuration RPCs and the
HTTP request; those waits can total up to 20 seconds after the agent's response.
An earlier caller deadline or cancellation takes precedence. Synchronous
filesystem operations are not covered by those network/RPC bounds. Invocation
timing excludes discovery.

Successful metadata is cached as `.azure/<env>/openapi-<agent>-remote.json`.
A cache hit avoids another metadata request. Missing or failed metadata is not
cached, so a 404 can be probed again on a later invocation. This does not remove
sessions created by earlier azd versions.

Local discovery keeps its existing behavior: a GET without a session ID before the POST,
refreshed on every call, with no new identity or custom headers on the GET.
The local POST still carries its own session and configured headers.

## Session idle timeout

A hosted agent's runtime session sandbox is suspended by Foundry after a period
of inactivity. The default is 900 seconds. Override it with
`sessionConfiguration.idleTimeoutSeconds` on the `azure.ai.agent` service entry
in `azure.yaml`:

```yaml
services:
  my-agent:
    host: azure.ai.agent
    project: .
    kind: hosted
    name: my-agent
    sessionConfiguration:
      idleTimeoutSeconds: 300
```

`sessionConfiguration` applies to both deploy modes — container images and code
deploys (`codeConfiguration`) alike. It is optional; when omitted, the setting
is left out of the service request and Foundry applies its default (900
seconds).

Details:

- `idleTimeoutSeconds` must be between **120 and 14400** seconds (**2–240 minutes**, inclusive).
  Values outside that range are rejected at deploy time and by schema
  validation.

## Memory snapshots

Use an `azure.ai.agents` extension build or release that includes this setting.
The feature flag is off by default. Enable it explicitly before deploying:

```bash
export AZD_ALPHA_ENABLE_AGENTS_MEMORY_SNAPSHOT=true
```

In PowerShell, use `$env:AZD_ALPHA_ENABLE_AGENTS_MEMORY_SNAPSHOT="true"`.
Opt in on a hosted agent service in `azure.yaml`:

```yaml
services:
  my-agent:
    host: azure.ai.agent
    project: .
    kind: hosted
    name: my-agent
    enableMemorySnapshot: true
```

Deploy with `azd deploy` or `azd up`. Code and container-image deployments support
this boolean setting, including referenced definitions. Omission preserves
existing behavior; explicit `true` or `false` maps to `definition.enable_memory_snapshot`.
The feature flag is required only for `true`. Missing or disabled flags reject the
deployment rather than silently ignoring the setting.
Unset `AZD_ALPHA_ENABLE_AGENTS_MEMORY_SNAPSHOT` or set it to `false` to disable the feature.

The subscription and region must be enabled for the preview, and the hosting SDK
must support snapshot hooks. Python code deployment and invocation were verified
with `azure-ai-agentserver-core==2.3.0b1` and `azure-ai-agentserver-responses==2.4.0b1`.
Update dependencies and lock files yourself; rebuild container images when applicable.
azd does not upgrade SDKs or retry a rejected deployment with snapshots disabled.
After deployment, verify the agent with `azd ai agent invoke my-agent "Hello"`.
Snapshot opt-in does not add a separate activation wait budget. On activation
failure, timeout, or cancellation, use the attempted-version link in the error;
the environment may still refer to the previous successful deployment. Stopping
the client wait does not cancel provisioning in Azure, and an activation timeout
does not confirm that the version failed. Inspect that version's status before
deploying again, since another deploy creates a new version.

Snapshots reuse version initialization; they are not conversation or session-state
backups. Snapshot capture, restore, and persistence guarantees belong to the hosting
SDK and service.

## Tasks inspection

Inspect existing hosted-agent Tasks with `azd ai agent tasks list` and
`azd ai agent tasks show <task-id>`. Both are generally available without a CLI
preview opt-in:

```bash
azd ai agent tasks list --agent-name support-agent --output table
azd ai agent tasks show 'task-id-from-list' --output table
```

Tasks discovery and list/show operations remain available regardless of the legacy
`AZD_ALPHA_ENABLE_AGENTS_LONG_RUNNING` value, with no preview notice. Pure argument
validation runs before target resolution, authentication, or service calls inside
the extension. This is not a host-wide no-authentication guarantee: before launching
direct extension commands, azd loads the selected environment and can resolve its
Key Vault references, including references unrelated to Tasks. CLI availability does
not grant service-side access or project permissions.

### Target selection

By default, commands read the selected azd environment (`--environment/-e`
overrides the current one), not workspace defaults or shell endpoint variables.
List resolves a deployed agent service from that environment; `--agent-name/-n`
can name a local service or a deployed agent. A single deployed service is selected
automatically. Multiple candidates prompt for an agent service; use an explicit
name with `--no-prompt` for automation. No Task picker or implicit Task selection
is performed.

`--project-endpoint/-p` overrides the environment project. Use an HTTPS Foundry
project URL ending in `/api/projects/<project>` with no credentials, query, or
fragment, not an agent endpoint. For list with an explicit project, only local
services deployed to that same project are candidates; a remote deployed agent
name can be supplied directly. Show is project-scoped: an explicit project
endpoint and exact Task ID need no local service or agent name. With an explicit
endpoint, show does not look up or validate a local environment for targeting;
the global `--environment` can still affect host-injected settings such as the
preview switch, but does not redirect that project-scoped read. Outside a
checkout, supply both endpoint and deployed agent name for list, or endpoint and
Task ID for show:

```bash
azd ai agent tasks list \
  --project-endpoint https://my-account.services.ai.azure.com/api/projects/my-project \
  --agent-name support-agent --no-prompt --output table
azd ai agent tasks show 'task-id-from-list' \
  --project-endpoint https://my-account.services.ai.azure.com/api/projects/my-project \
  --output table
```

### List filters and pagination

| List flag | Behavior |
| --- | --- |
| `--limit` | Page size, 1–100; default 20 |
| `--order` | Service-defined `asc` or `desc`; default `desc` |
| `--after` | Opaque `last_id` from the preceding JSON response |
| `--session-id` | Exact session ID filter |
| `--status` | `pending`, `in_progress`, `suspended`, or `completed` |
| `--source-type` | Source type filter, passed to the service |
| `--lease-owner` | Lease owner filter |
| `--has-error` | Explicit `true` or `false` error-presence filter |
| `--lease-expired` | Explicit `true` or `false` expired-lease filter |
| `--tag` | Repeatable `key:value` equality filter; split at the first colon, with nonempty key and value |
| `--omit-attachment-values` | Omit attachment values in list JSON when `true`; table always omits them |

Omitted boolean filters are not sent; `--has-error=false` and
`--lease-expired=false` are different from leaving them out. For example:

```bash
azd ai agent tasks list --agent-name support-agent --environment dev \
  --limit 10 --order desc --status in_progress --session-id 'session-id' \
  --source-type 'source-type-from-service' --lease-owner 'worker-id' \
  --has-error=false --lease-expired=false \
  --tag 'team:support' --tag 'route:queue:priority' \
  --omit-attachment-values --output json
```

Each invocation returns **one page**, never an automatically aggregated inventory.
If `has_more` is true, copy JSON `last_id` unchanged into `--after` on the next
call, keeping the same project, agent, filters, order, and limit. Do not construct
a cursor from a Task ID, decode it, or URL-encode it yourself. Table output
provides a continuation hint, not a cursor. For example, after a JSON list with
`--limit 10 --order desc --omit-attachment-values`:

```bash
azd ai agent tasks list --agent-name support-agent --limit 10 --order desc \
  --omit-attachment-values --after 'opaque-last_id-from-previous-response' --output json
```

### Output, privacy, and live semantics

`--output/-o json` is the default for both commands. For scripts, specify
`--output json` explicitly: older azd hosts can append extension-update notices
to stdout when the output flag is omitted, independently of the extension's JSON
default. JSON preserves the service object, including unknown fields, page metadata, and attachment values unless
list explicitly requests their omission. Treat JSON as potentially sensitive:
it can contain customer content, attachment values, error details, and identifiers.
`--omit-attachment-values` is list-only and is not general redaction. Avoid copying
raw JSON into shared logs or issues; `show` has no attachment-omission switch.

`--output table` uses only summary metadata: ID, status, agent, session, and
updated time, plus created/started/completed times, lease owner/expiry, and error presence
for show. It excludes attachment values, tags, error bodies, and arbitrary extra
fields. List table requests attachment omission even if
`--omit-attachment-values=false` was supplied. Displayed service text is escaped
and bounded for terminal safety. Identifiers and lease metadata may still be
sensitive; table output does not hide identities. Tasks HTTP diagnostics avoid raw
response/error bodies, Task IDs, filters, and opaque cursors in SDK request logs;
this does not protect output you explicitly capture or shell history. Reads are
bounded by a local 32 MiB response safety cap (not a service contract limit).
If a page exceeds it, request fewer records or omit attachment values.

These are read-only, live service reads, not a local cache or workflow engine.
List uses the selected agent as a server-side filter; show fetches the exact
project-scoped ID without an agent filter. They do not create, update, cancel,
resume, lease, or run Tasks, invoke agents, or persist a selected Task. They do
not provide polling, watch, delete, `--all`, protocol/version selectors, or
invocation lifecycle aliases. Status/order/filter meaning and availability are
controlled by the hosted-agent Tasks service; CLI availability alone does not establish
support for every agent or protocol. Reads can change between calls, so pages
are not promised to be a stable snapshot. A 403 can indicate missing preview
access or permissions; `hosted_agent_required` specifically means the target
requires a hosted agent rather than a prompt agent. A 404 can indicate a missing
Task or an unavailable route/API version. Check the project and service availability rather than
assuming every 404 proves the Task does not exist.

## State Stores

Use `azd ai agent state-stores` to inspect existing Foundry State Stores and read,
replace, or delete their JSON object items. Select a store once, or supply `--store`
for a one-off item operation. Store creation, updates, and deletion are not included.

See [State Store commands and examples](docs/state-stores.md) for selection,
conditional writes with ETags, and pagination. Editing state does not resume or
stop agent work.

## Session carry-over across deploys

For A2A hosted agents, [session-affinity limitations](#invoking-agents-over-a2a) still apply.

When a hosted agent is redeployed, Foundry assigns the agent a **new version** and
sessions are bound to the version they were created on. By default, the first
`azd ai agent invoke` after a deploy starts a brand-new session on the new
version, dropping the previous session (including any state on its persistent
`/home/session` volume).

Set the `AZD_AGENT_RESUME_SESSION_ON_DEPLOY` environment variable to a truthy
value to opt in to **session carry-over**. When enabled, `azd deploy` captures
the current session before deploying, stops it, and re-points the newly deployed
version's session pointer at it, so the next `azd ai agent invoke` resumes the
same session on the new code with its `/home/session` volume intact.

```bash
# Enable session carry-over for this azd process
export AZD_AGENT_RESUME_SESSION_ON_DEPLOY=true
azd deploy
```

Details:

- **Accepted truthy values** (case-insensitive, surrounding whitespace ignored):
  `1`, `true`, `yes`, `on`. Any other value (or unset) leaves carry-over
  **disabled**, which is the default.
- Carry-over is always **best-effort** and never fails a deploy. If any step
  fails (for example, the previous session was already deleted), azd silently
  falls back to the default behavior and the next invoke starts a fresh session
  on the new version.

## Customize infrastructure

Use `azd ai agent init --infra` to generate editable Foundry Bicep or Terraform. Existing project infrastructure is preserved as a separate layer. See [Customize Foundry infrastructure with `--infra`](docs/infrastructure-eject.md) for migration behavior, file-conflict rules, resource-group ownership, layer dependencies, and limitations.

## Private container registry connections

A hosted agent can reference a pre-built image in a private registry through a
Foundry project connection. The image must be fully qualified, and
`docker.imagePassthrough: true` is required so azd preserves the remote image
reference instead of pulling, building, or publishing it.

The Foundry connection must use metadata understood by the hosted-agent service
and credentials that let the Foundry project identity authenticate to the
registry. For OAuth token exchange, configure the registry's identity provider,
audience, token endpoint, and project-identity binding before deploying.

### External connection

For a connection that already exists in the Foundry project, set
`registryConnectionId` to its Foundry name or resource ID. An external connection
does not belong in `uses`:

```yaml
services:
  existing-project:
    host: azure.ai.project
    endpoint: https://example.services.ai.azure.com/api/projects/example-project

  private-image-agent:
    host: azure.ai.agent
    uses:
      - existing-project
    kind: hosted
    name: private-image-agent
    image: registry.example.com/team/agent:v1
    docker:
      imagePassthrough: true
    registryConnectionId: production-registry
    protocols:
      - protocol: invocations
        version: 1.0.0
```

You can create the external connection before deployment with
`azd ai connection create`, or create it through the Foundry portal or API. The
connection must exist on the selected project before `azd deploy` runs.

### Declarative sibling connection

To let the Connections extension reconcile the connection during `azd deploy`,
declare an `azure.ai.connection` sibling and add its service key to the agent's
`uses` list. Set `registryConnectionId` to the actual Foundry connection name.
In this example, the sibling omits `name`, so its service key is also its Foundry
connection name. If the sibling declares a different `name`, use that name in
`registryConnectionId` while keeping the service key in `uses`:

```yaml
services:
  existing-project:
    host: azure.ai.project
    endpoint: https://example.services.ai.azure.com/api/projects/example-project

  private-registry:
    host: azure.ai.connection
    uses:
      - existing-project
    category: CustomKeys
    target: https://registry.example.com
    authType: CustomKeys
    credentials:
      keys:
        audience: ${REGISTRY_AUDIENCE}
        tokenEndpoint: /oauth/token
        body.provider_name: ${REGISTRY_PROVIDER}
    metadata:
      type: registry_connection
      mode: oauth_token_exchange

  private-image-agent:
    host: azure.ai.agent
    uses:
      - existing-project
      - private-registry
    kind: hosted
    name: private-image-agent
    image: registry.example.com/team/agent:v1
    docker:
      imagePassthrough: true
    registryConnectionId: private-registry
    protocols:
      - protocol: invocations
        version: 1.0.0
```

Set the referenced credential environment values, run `azd provision` for the
Project, then run `azd deploy --all` to deploy the connection before the agent.
Provisioning alone does not create the connection. Omitting the sibling from
`uses`, disabling it with a deployment
condition, or omitting image passthrough causes validation to fail before agent
deployment.

## Private networking for `host: azure.ai.project`

Foundry project services can be provisioned as network-secured, VNet-bound accounts by adding a `network:` block to the `host: azure.ai.project` service in `azure.yaml`. The `azure.ai.projects` extension owns that service and the `microsoft.foundry` provider; this extension still authors the block during agent init. See [Private networking for `host: azure.ai.project`](docs/private-networking.md) for the schema reference, BYO-image requirements, and VNet deployment cheatsheet.

For an existing AKS cluster, set `agentHosting.clusterResourceId` on that project service. [Existing AKS hosting](../azure.ai.projects/README.md#existing-aks-hosting) describes default or independently supplied Storage and hosting/workload identities, read-only preflight, required grants, and lifecycle limitations. A native registry is created only when an Agent requires building a container image and the Foundry account uses public networking. Foundry networking is optional through `network:`. Private account networking rejects automatic registry creation, including with AKS hosting; select an external registry for source builds, or use prebuilt images with `docker.imagePassthrough: true` or code/ZIP deployments without automatic registry creation. Customers must ensure build and AKS access to an external registry. Terraform eject is not supported for this mode.

## Cost optimization

Without `--config`, pass `--goal reduce_cost` to search for cheaper models that
preserve quality, and list the candidate deployments with `--target-model`
(repeatable or comma-separated). Interactive runs ask for the goal when `--goal`
is omitted; choosing **Reduce cost** asks you to select at least one target model
other than the current model. The other confirmed baseline parts (instructions,
skills, tools) are still optimized, so you still choose an optimization model.
With `--no-prompt`, `--goal reduce_cost` requires `--target-model`. `--target-model`
also works with the default quality goal to include model search.

```bash
azd ai agent optimize --goal reduce_cost --target-model gpt-4.1-mini --target-model gpt-4.1-nano
```

`--goal` and `--target-model` cannot be combined with `--config`. In a request
file, set `optimization_configuration.goal: reduce_cost` in an agent or prompt
optimization `--config` file instead.
List the alternative models in `agent_optimization_space.model_search_space`; the
service validates the search space against the goal. Results show a `Cost/task` column
whenever candidates report a measured cost.

```yaml
optimization_configuration:
  type: agent_optimization
  goal: reduce_cost
  agent_optimization_space:
    target_attributes: [model]
    model_search_space: [gpt-4.1-mini, gpt-4.1-nano]
```

## Optimization request files and the local agent

In an azd project, an agent or prompt optimization `--config` request targets the
local agent service: the one selected with `--agent`, the one whose deployed name
matches the request, or the only agent service. Its deployed name and version
replace the request's `target_configuration`, with a warning when they differ.
When the deployed name differs from the request's agent and `--agent` is not
set, azd asks you to confirm the local agent; with `--no-prompt`, it continues
after the warning.
For hosted agents, the local baseline (`.agent_configs/baseline`, then `skills/`)
replaces authored `baseline_agent_configuration` values, including with
`--no-prompt`; authored values fill only parts the local project lacks, and
`AZURE_AI_MODEL_DEPLOYMENT_NAME` is used only when neither names a model.
Outside an azd project, the request is sent as authored. Skill optimization
requests keep their authored target unless `--agent` selects a service.

When `--project-endpoint` targets a different Foundry project than the azd
environment's `FOUNDRY_PROJECT_ENDPOINT`, a `--config` request is sent as authored
and the job is not recorded in the local environment or baseline. The output shows
`optimize status` and `optimize deploy` commands that include `--project-endpoint`
instead of local evaluation links or `optimize apply`. Combining that
endpoint with `--agent`, or omitting `--config`, is rejected because the local agent
and baseline belong to the environment's project. When azd cannot list model
deployments for the target project, pass `--target-model` instead of using the
picker.

Optimization runs your agent, so its tools and permissions may be used during
optimization. See
[Optimize agent instructions, skills, tools, and models](https://learn.microsoft.com/azure/foundry/agents/how-to/optimize-agent-targets).

## Skill optimization from traces

Use the existing optimization job API to learn reusable skills from recorded agent
traces. This flow publishes skill versions; it does not automatically attach them
to an agent, deploy an agent version, or update your local agent baseline.
Skill runs update the global last-job shortcut for `optimize status`, but preserve
the per-agent job/candidate state used by agent apply, deploy, and promotion.

Copy [examples/skill-optimization.yaml](examples/skill-optimization.yaml), then
set your deployed agent name/version, optimizer deployment, and trace window.
The window is half-open (`start_time` inclusive, `end_time` exclusive). Use integer
Unix timestamps in **seconds**, not milliseconds or quoted numbers, and set
`max_traces` from 1 to 100. Omitting `max_traces` retains the service default.
New fixed-window requests accept only integer Unix seconds; ISO strings,
floating-point values, and quoted numeric strings are rejected before authentication.
Job responses can contain ISO strings or Unix seconds; both formats are
preserved when reading jobs and listing results. Unix input requires the backend
Unix-timestamp compatibility update to be deployed; it does not require the later
Unix-response format change.

```powershell
azd ai agent optimize --config skill-optimization.yaml `
  --project-endpoint "https://<resource>.services.ai.azure.com/api/projects/<project>" `
  --no-wait

azd ai agent optimize status <job-id> --watch --project-endpoint <project-endpoint>
```

In an initialized azd project, the project endpoint can be resolved from the
environment instead. Explicit identities and version pins in the request remain
authoritative unless you supply an agent override; a warning names the local agent
when they differ. Skill optimization reads the Foundry skills referenced in the
request, so it warns when the local agent project has a `skills/` directory, whose
files are neither uploaded nor updated.

The service owns trace selection, conversation context, and attribution of existing
human annotations and automated/rubric assessments. These recorded assessments do
not require `--eval`, a new evaluation run, or a dataset supplied by azd.
Skill requests reject the agent-search flags `--dataset`, `--eval-model`,
`--evaluator`, and `--max-candidates`. To explicitly request fresh assessment,
author `evaluation_configuration` with an `evaluation_model` and exactly one
evaluator: either one existing entry in `evaluators` or
`evaluator_generation_configuration` (`type: agent_traces`, optional `prompt` and
`trace_window`). This requires a registered target agent; `training_set` is
not accepted. The CLI never injects evaluation into skill requests.
Optionally set `optimization_configuration.training_split_ratio` (greater than 0
and less than 1; service default 0.7) to control how selected traces are split
between learning and validation. `optimization_model_configuration.model` accepts
a deployment name or an admin-connected `connection/deployment` reference.

### Other trace and baseline inputs

For explicit trace selection, replace the fixed window with:

```yaml
trace_window:
  type: trace_ids
  trace_ids: ["trace-operation-id-1", "trace-operation-id-2"]
  lookback_hours: 168
```

The service resolves the selected conversations within the lookback horizon.
The IDs must be unique, with 1 to 100 IDs; do not combine this variant with fixed
timestamps or `max_traces`.

Optional `skill_references` context supplies exact existing skill versions:

```yaml
type: skill_references
skill_references:
  - type: foundry_skill
    name: existing-procedure
    version: "2"
```

The top-level `optimization_configuration.additional_skills` array remains
supported. References from both forms are combined; conflicting versions and
more than 20 distinct explicit skill references are rejected.

For traces without a registered Foundry target, omit `target_configuration`
and supply this field alongside `trace_window` in the `agent_traces` context:

```yaml
trace_connection_configuration:
  type: application_insights
  resource_id: /subscriptions/<subscription>/resourceGroups/<group>/providers/Microsoft.Insights/components/<component>
  agent_name: exact-emitted-telemetry-service-name
```

The component must be authorized and linked to the project. `agent_name` is the
exact emitted telemetry service identity, not a KQL expression. Omit it when
`target_configuration` is present. Agentless requests do not support new
evaluation execution.

### Inspect outcomes and download the report

Candidate lists contain summaries. Inspect the full candidate to get individual
skill outcomes, rationale, execution steps, resolved context, and declared files:

```powershell
azd ai agent optimize status <job-id> --candidate <candidate-id> `
  --project-endpoint <project-endpoint> --output json

azd ai agent optimize download <job-id> --candidate <candidate-id> `
  --file <files-path> --target-path trace-analysis.json `
  --project-endpoint <project-endpoint>
```

Pass `files[].path` from candidate details unchanged; do not prepend a storage
directory. The default local filename is the basename of that path. Downloads
never overwrite existing files, including files created after input validation.
Use another `--target-path` if the destination already exists.

Each `output.skill_results` entry reports `created`, `no_change`, `rejected`,
`pending`, `failed`, or `publication_unknown`. Only `created` confirms a published
output version; `no_change` retains the input baseline rather than inventing a new
version. Inspect individual outcomes even when the overall job succeeds. An
uncertain publication must be verified before retrying.

`optimize apply` and `optimize deploy` do not treat skill results as agent
configuration files. Attach the desired published skill versions explicitly.
`status --candidate` is a one-time detail read and cannot be combined with `--watch`.
Human-readable output escapes terminal control characters in service-provided text,
preserving ordinary text, newlines, and tabs. JSON output retains the original values.

### Local verification

From the extension directory, the focused offline tests exercise request
serialization, validation before authentication, a local HTTP job lifecycle,
skill publication outcomes, and report download:

```powershell
go test .\internal\pkg\agents\optimize_api .\internal\cmd -run 'Skill|OptimizeDownload'
```

Build and register the extension using the local development workflow below.
Use a dedicated `AZD_CONFIG_DIR` when testing installs or configuration changes.
The existing `--endpoint` flag can target a local optimization API's complete
route base instead of `--project-endpoint`; use trusted HTTPS and the normal
authorized development credentials.

Testing a local CLI against a cloud project exercises that project's deployed
backend, not an unreleased local backend branch. The offline tests do not invoke
agents, submit live optimization jobs, or publish skills to Azure.

## Local Development

### Prerequisites

1. **Install developer kit extension** (if not already installed):
   ```bash
   azd ext install microsoft.azd.extensions
   ```

   > **Note**: If you encounter an error about the extension not being in the registry, verify you have the default source configured:
   > ```bash
   > azd ext source list
   > ```
   > If missing, add it:
   > ```bash
   > azd ext source add -n azd -t url -l "https://aka.ms/azd/extensions/registry"
   > ```

### Building and Installing

1. **Navigate to the extension directory**:
   ```bash
   cd cli/azd/extensions/azure.ai.agents
   ```

2. **Initial setup** (first time only):
   ```bash
   azd x build
   azd x pack
   azd x publish
   ```

3. **Install the extension**:
   ```bash
   azd ext install azure.ai.agents
   ```

4. **For subsequent development** (after initial setup):
   ```bash
   azd x watch
   ```
   This automatically watches for file changes, rebuilds, and installs updates locally.

   Or for manual builds:
   ```bash
   azd x build
   ```
   This builds and automatically installs the updated extension.

> [!NOTE]
> The `pack` and `publish` steps are only required for the first time setup. For ongoing development, `azd x watch` or `azd x build` handles all updates automatically.
