# Foundry Routines

Manage Microsoft Foundry Routines from your terminal.

Requires azd 1.37.0 or later.

Foundry routine API requests do not follow HTTP redirects.

## Extension telemetry API

Extension code can report best-effort usage events through the shared
`pkg/foundry/telemetry` package:

```go
reporter := telemetry.NewReporter(azdClient.Telemetry(), nil)
reporter.Report(ctx, telemetry.Event{
  Name: "routine.operation.completed",
  Attributes: map[string]string{
    "operation": "dispatch",
  },
})
```

The example is illustrative; this extension does not currently emit a product
usage event. Add an event only after its product question, bounded values,
documentation, and privacy review are agreed. Before emitting, declare each
`ext.*` attribute in `cli/azd/extensions/telemetry/fields.go` — reuse an existing
declaration only when its meaning, allowed values, classification, and purpose are
identical, otherwise declare a distinct key — as enforced by
`go test ./extensions/telemetry`.

`Report` has no return value and never changes command or service-target
behavior. It uses a one-second timeout, does not retry, and does not log
attribute values or transport error details. Put approved event builders and
finite-value types in `internal/telemetry/events.go`; do not call `ReportUsage`
directly. Never include routine names, definitions, schedules, inputs, outputs,
IDs, endpoints, paths, URLs, or other customer content. The azd host records
events only for extensions installed from the official registry.

## Configure the Foundry project endpoint

Routine commands and `azd deploy` resolve the Foundry project endpoint from
the active azd environment. `FOUNDRY_PROJECT_ENDPOINT` is the canonical
environment key; `AZURE_AI_PROJECT_ENDPOINT` is still accepted as a legacy
fallback. Provisioning a Foundry project normally populates the canonical
key.

Check or set the active environment value with:

```bash
azd env get-value FOUNDRY_PROJECT_ENDPOINT
azd env set FOUNDRY_PROJECT_ENDPOINT https://<account>.services.ai.azure.com/api/projects/<project>
```

When an active environment is selected, azd also falls back to its shell
value for an endpoint key that is not stored in `.env`. The legacy key is tried
only after a successful empty canonical lookup. If both keys are read
successfully but are empty, or no active environment is available, routine
commands try the global project context configured by
`azd ai project set <endpoint>`, the legacy agent context, and then the
`FOUNDRY_PROJECT_ENDPOINT` shell variable. Once an active environment is found,
a failed lookup of either endpoint key stops the operation rather than
selecting another project. Remote routine commands can override discovery with
`--project-endpoint`; `azd deploy` uses the project and environment configuration.

## Add a routine to azure.yaml

Use `routine add` to declare a local YAML or JSON routine manifest in the
current project's `azure.yaml`. The command only updates local project
configuration; run `azd deploy <name>` or `azd up` to create or update the
routine in Microsoft Foundry.

```bash
azd ai routine add nightly-summary --file ./routines/nightly-summary.yaml
azd deploy nightly-summary
```

The manifest must be inside the azd project. The command writes a portable
`$ref`, produces the same declaration when repeated, and adds `uses:` when the
manifest invokes an `azure.ai.agent` service in the same project. Existing
service fields not owned by the routines extension are preserved. Convert or
remove an inline routine service before replacing it with a file-backed
declaration.

## Reference a routine manifest

An `azure.ai.routine` service can load its routine definition from a local YAML
or JSON file. Properties beside `$ref` override values from the referenced file.

```yaml
services:
  nightly-summary:
    host: azure.ai.routine
    $ref: ./routines/nightly-summary.yaml
    enabled: false
```

References are resolved during `azd deploy`. Remote URLs are not supported.

## Choose a dispatch identity

Routines use the agent identity by default. Set
`authorization.identity: creator` in a YAML/JSON routine manifest to dispatch
with the creator identity:

```yaml
authorization:
  identity: creator
```

Creator identity is the Microsoft Entra user or service principal that makes
the initial create request, not necessarily the manifest author or a later
editor. For `azd deploy` or `azd up`, it is the identity azd authenticates as
when it first creates the routine; later updates preserve that identity.

The create command also accepts `--dispatch-identity` with `agent` or `creator`
(default: `agent`). When creating from a manifest, an explicitly supplied flag
overrides the manifest; otherwise the manifest value is used. Inline
`host: azure.ai.routine` services accept the same object at the service level
(excerpt):

```yaml
services:
  nightly-summary:
    host: azure.ai.routine
    authorization:
      identity: creator
```

File-backed services read the same field from the referenced manifest.

Dispatch identity is create-only. When an existing routine is upserted, an
omitted identity preserves its saved value and a different requested identity
is rejected. This applies to `create --force`, manifest-based `update`, and
`azd deploy`/`azd up`. Delete and recreate the routine to change it.

The default table summaries from `create`, `show`, and `update` include the
dispatch identity. Use `--output json` for machine-readable output.

## Select a tenant for remote commands

Remote routine commands use the tenant resolved by azd from the active
environment or `AZURE_SUBSCRIPTION_ID`; without either, azd uses the signed-in
user's home tenant. To select a tenant explicitly, use the root
`--tenant-id` flag:

```bash
azd ai routine --tenant-id <tenant-id> create nightly-summary --file ./routine.yaml
```

An explicit tenant takes precedence over azd's environment and subscription
context. This is useful when the project endpoint is configured separately
from the subscription, including guest-user access. For guest users, use the
subscription's user-access tenant rather than its resource tenant. The flag
applies to remote routine commands; local commands such as `add` and `context`
reject it.

## Author a routine manifest

Extension-owned routine properties use camelCase in `azure.yaml` and in YAML or
JSON files loaded through `$ref` or `--file`. During deployment, the extension
translates them to the Foundry API's snake_case fields.

```yaml
description: Summarize repository activity every weekday.
enabled: true
triggers:
  default:
    type: schedule
    cronExpression: "0 9 * * 1-5"
    timeZone: America/Los_Angeles
action:
  type: invoke_agent_responses_api
  agentName: summarizer
  conversation: existing-conversation
  input:
    topic: ${SUMMARY_TOPIC}
```

GitHub issue triggers use `connectionId` and `issueEvent`; custom triggers use
`eventName`. Actions can use `agentEndpointId` instead of `agentName`, and
invocations-API actions can continue a session with `sessionId`.

The contents of `triggers.<name>.parameters` and `action.input` are
service/provider-owned payloads. Their property names are passed through
unchanged, including snake_case properties required by those external
contracts. Trigger and action `type` values such as `github_issue` and
`invoke_agent_responses_api` also remain unchanged.

## Timeout configuration

Routine read API calls default to a 30-second HTTP request timeout.
Routine write API calls default to a two-minute timeout to allow cold
recurring routine creates to finish AgentIdentity binding. Override both
defaults with the root `--timeout` flag, using Go duration syntax:

```bash
azd ai routine --timeout 3m create my-routine ...
```

Set `AZURE_AI_ROUTINES_HTTP_TIMEOUT` to apply the same override when
the extension runs without command flags, such as during `azd deploy`
service target upserts. The `--timeout` flag wins when both are
provided.
