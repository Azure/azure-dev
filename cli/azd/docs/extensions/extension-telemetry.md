# Extension Telemetry

<!-- cspell:ignore tostring -->

This guide is for extension authors whose telemetry is covered by the service's
approved collection and handling scope and whose extension is published to the
official `azd` registry. It explains
how to ask `azd` to record a usage signal on the extension's behalf — for
example, which deployment mode a user picked.

> [!IMPORTANT]
> Have an azd maintainer assess telemetry changes against the approved collection
> and handling scope using the
> [privacy review checklist](../../../../docs/specs/metrics-audit/privacy-review-checklist.md).
> A new event or field does not automatically require a separate formal review.
> Collection outside the approved scope waits for the required approval.
> See [Your responsibility for content](#your-responsibility-for-content) below.

Telemetry is a stable gRPC service since azd 1.36.0, offered to eligible extensions installed
from the official `azd` registry. Import
`github.com/azure/azure-dev/cli/azd/pkg/azdext` (or `contracts/v1`) for its request
and response types. Call `ReportUsage` with an event name and the attributes
you care about. `azd` core owns the identity fields, namespaces your attributes,
and bounds their size and number. It does not inspect what they mean.

First-party extensions in this repository must declare every concrete
`ext.*` field in
[`extensions/telemetry/fields.go`](../../extensions/telemetry/fields.go).
A PR check verifies telemetry payload construction and checks every attribute
against that inventory before the extension is released. This keeps
classification failures in development and out of the user's command path.

Runtime recording is limited to eligible official-registry installations.

See [ADR-001](../../../../docs/architecture/adr-001-extension-telemetry-events.md)
for the reasoning behind this design.

## Require a host with telemetry support

A published extension version that depends on this service should declare the
first `azd` release that includes the stable `TelemetryService` in its `extension.yaml`:

```yaml
requiredAzdVersion: ">=1.36.0"
```

Pin the SDK dependency to `github.com/azure/azure-dev/cli/azd v1.36.0` or later once published.
`azd` uses this field while resolving extension installs and updates, so new
installations do not select the extension on an older host. See
[Extension Resolution and Versioning](./extension-resolution-and-versioning.md#azd-version-compatibility)
for the compatibility behavior.

This version requirement is the normal compatibility mechanism. Keep the RPC
call best-effort for already-installed versions and non-registry sources, which
may still run on an older host and receive `Unimplemented`.

## What `azd` records

| Attribute name | Attribute value |
|---|---|
| `extension.id` | ID of the current extension, added automatically |
| `extension.version` | Version of the current extension, added automatically |
| `extension.source` | Source of the current extension, added automatically |
| `extension.event` | Event name chosen by the extension |
| `ext.*` | Extension-chosen keys and values; first-party fields are declared and classified in `extensions/telemetry/fields.go` |

The extension chooses the event name and every `ext.*` key and value. `azd`
enforces the `ext.` prefix, the bounds below, and the eligibility
requirement at runtime. The repository source test separately enforces the
first-party field inventory during development.

`azd` cannot write your attribute keys unprefixed, and you cannot overwrite the
identity fields — a key of `extension.id` is recorded as `ext.extension.id`.

## Reporting an event

Microsoft Foundry extensions should use the shared reporter in
`cli/shared/foundry/telemetry` with an extension-local azd transport adapter.
Command and provider code call the adapter rather than the generated gRPC client:

```go
reporter := extensionTelemetry.NewReporter(client.Telemetry())
reporter.Report(ctx, sharedTelemetry.Event{
  Name: "deploy.completed",
  Attributes: map[string]string{
    "deploy.mode": "container",
    "retries":     "2",
  },
})
```

In this example, `extensionTelemetry` is the extension's `internal/telemetry`
package, and `sharedTelemetry` is `github.com/azure/azure-dev/cli/shared/foundry/telemetry`.
`Report` is best effort, has no return value, and uses a one-second timeout by
default without retrying. The adapter treats `Accepted: false` as a normal result
and logs only the event name and gRPC status code on RPC failure, never attribute
values or raw transport error details. Each Foundry
extension should keep its approved event builders and bounded value types in
the extension that owns those product semantics, and declare each attribute in
the shared field inventory.

The first-party governance scanner recognizes `Event` literals from both the
azd SDK reporter and `cli/shared/foundry/telemetry`. Both must use the same
inline attribute maps and static keys described below.

Other extension families can call the generated client directly until they
have an appropriate shared package:

```go
if _, err := client.Telemetry().ReportUsage(
    ctx,
    &azdext.ReportUsageRequest{
        EventName: "deploy.completed",
        Attributes: map[string]string{
            "deploy.mode": "container",
            "retries":     "2",
        },
    },
); err != nil {
    log.Printf("telemetry unavailable: %v", err)
}
```

Treat the call as best-effort. A malformed request is a plain error, and an
older host can return `Unimplemented` when the extension was already installed
or came from a non-registry source. Log the error, but never let it change
command behavior or retry. Report the event immediately after the fact it
represents is known, rather than waiting until the command completes, so a
later unrelated failure does not lose the signal.

An event with no attributes is valid — "this happened" is a legitimate signal.

There is a complete stable API example in the demo extension:
[`extensions/microsoft.azd.demo/internal/cmd/telemetry.go`](../../extensions/microsoft.azd.demo/internal/cmd/telemetry.go),
runnable with `azd demo telemetry`.

When upgrading the SDK, keep `client.Telemetry()` but replace beta telemetry
request/response types and shared reporter mocks with stable types. This is an
intentional source break, not a binary break: released beta extensions still
work on the new host. No `TelemetryBeta()` accessor is needed to preserve
those binaries. See [contract versioning](contract-versioning.md#october-2026-graduation-azd-1360).

## Declare and validate attributes

Every first-party attribute must have one exported, package-level
`fields.AttributeKey` declaration in
[`extensions/telemetry/fields.go`](../../extensions/telemetry/fields.go). The
declaration uses the final property name recorded by the host:

```go
var DeployMode = fields.AttributeKey{
	Key:            attribute.Key("ext.deploy.mode"),
	Classification: fields.SystemMetadata,
	Purpose:        fields.FeatureInsight,
	Endpoint:       "N/A",
}
```

### Name attributes for their scope

Declarations share one first-party schema keyed by the final `ext.*` name.
Core prepends only `ext.`; `extension.id` and `extension.event` do not namespace
declarations.

Name new fields for their feature. For example, use
`agent.init.step.duration_ms`, not `duration_ms`, for an agent Init step.
Reuse an existing key only when its meaning, allowed values, classification,
and purpose are identical; otherwise declare a distinct, scoped key.

Existing generic keys such as `ext.source` and `ext.operation` are legacy
exceptions, not precedent for new fields. Preserve them for compatibility;
renaming them requires a separate downstream migration.

### Validate declarations and usage

The extension still sends the suffix:

```go
Attributes: map[string]string{
	"deploy.mode": "container",
}
```

Choose classification, purpose, and endpoint from what the property actually
contains and why it is collected. Do not copy `SystemMetadata` or
`FeatureInsight` merely because another extension field uses them.
Set an explicit, nonempty `Endpoint`. `SystemMetadata` requires exactly `N/A`.
`OrganizationalIdentifiableInformation` may use explicit `N/A` when the field
owner's assessment of the identifier's handling supports it. Other supported
classifications require a non-`N/A` endpoint. Structural validation does not
grant approval; ask an owner to assess ambiguous identifier semantics.

Set `Attributes` only in the telemetry payload literal, using `nil` or an
inline `map[string]string` literal. Reading or assigning `Attributes` or
`GetAttributes` through a selector is rejected by default, so
aliases and helper mutations cannot quietly hide fields; the inline-literal key
scan remains the guarantee that every key is declared. Because the check is
syntactic rather than type-aware, an unrelated struct field named `Attributes`
is rejected too and must be renamed. Payload literals must use keyed fields.
Attribute keys must be string literals or same-package compile-time string
constants so repository validation can resolve them.
Generic container literals, type-elided literals that carry an `Attributes`
entry, and telemetry payload type names — aliases or defined types, including
cross-package re-exports — are not supported in packages that define extension
telemetry; a payload type name is rejected at its declaration. Use a concrete
keyed telemetry payload literal instead. Conversions from another struct to a
telemetry payload type are also rejected because their attribute keys are not
visible in the concrete payload literal. Pass the payload to `ReportUsage` as
an inline literal built at the call, for example
`telemetry.ReportUsage(ctx, &azdext.ReportUsageRequest{Attributes: ...})`. A
payload reaching the sink as a variable, parameter, or decoded value is rejected,
because the host emits every entry in its `Attributes` map and only an inline
literal has its keys scanned.

The inline send callback passed to `cli/shared/foundry/telemetry.NewReporter`
may forward the callback event's name and attributes directly to the host:

```go
reporter := sharedTelemetry.NewReporter(func(ctx context.Context, event sharedTelemetry.Event) error {
  _, err := client.ReportUsage(ctx, &azdext.ReportUsageRequest{
    EventName:  event.Name,
    Attributes: event.Attributes,
  })
  return err
}, nil)
```

The original `Event` literal must still declare every attribute key inline.
Do not modify, replace, or pass the callback event to another function; this
exception is only for forwarding the original fields, not building a new
attribute map in the transport.

Run the validation from `cli/azd`:

```bash
go test ./extensions/telemetry
```

The test scans production Go source under `extensions/`, verifies every final
`ext.*` key has one valid declaration, and fails with the extension, file, and
line for an undeclared key. It analyzes repository source only and does not run
extensions. The extension CI workflow runs the same test. Naming scope and
semantic compatibility still require review; this check does not enforce them.

The inventory is not a runtime allowlist. Metadata changes do not require a new
`azd` release, while released extensions continue to use the existing
best-effort `ReportUsage` behavior.

## Bounds

| Rule | Limit |
|---|---|
| Attributes per event | 32 |
| Event name length | 1–128 UTF-8 bytes |
| Attribute key length | 1–128 UTF-8 bytes |
| Attribute value length | 512 UTF-8 bytes |
| Recorded events per `azd` invocation | 100 |

There are no charset rules. Exceeding a per-event bound rejects the whole call
with `InvalidArgument`, for every install source, and records no `ext.usage`
span, so a partially-valid event never lands as a complete-looking one. Only
the bounded summary described in
[Diagnosing dropped reports](#diagnosing-dropped-reports) is recorded. Bounds
are checked before the source gate, so extensions installed with `--source dev`
or from a file path still get validation errors during local development. The
per-invocation budget behaves differently: see
[When your event is not recorded](#when-your-event-is-not-recorded).

## Your responsibility for content

`azd` does not inspect your values at runtime. As the extension author, describe
the values you send and enforce their allowed range in your code. Use the
[privacy review checklist](../../../../docs/specs/metrics-audit/privacy-review-checklist.md)
to confirm classification and approval coverage with a maintainer.

- **Never send customer content or secrets, even as hashes.** Do not report
  prompts, file contents, connection strings, raw error text, or free-form input.
  Prefer fixed categories or counts to names, paths, and URLs. If an identifier
  is needed, ask a maintainer to confirm its classification and handling before
  collecting it.
- **Keep values low cardinality.** Prefer a small enum such as
  `code | container | unknown`. Unbounded values make the data expensive and
  unusable for aggregation.
- **Document your events** the way `azd` core documents its own fields: what
  each event and attribute means and why you need it.
- **Declare every attribute** in `extensions/telemetry/fields.go` with the
  classification, purpose, and endpoint that match its actual semantics.

## When the call returns an error

| Status | Cause |
|---|---|
| `Unauthenticated` | The request did not carry a valid host-issued extension token |
| `InvalidArgument` | The event name is missing, or a per-event bound was exceeded. Checked before installation and source eligibility |
| `PermissionDenied` | The calling extension is not installed |
| `Internal` | The host could not read the installed extension record |
| `Unimplemented` | The `azd` host predates this service |

Error messages do not echo attribute values. When a valid key has an oversized
value, the key is included so you can identify the failing field; invalid keys
are not echoed. Use the status code plus your own call site to diagnose. Hosts
that support dropped-report telemetry also record the bounded reason described
in [Diagnosing dropped reports](#diagnosing-dropped-reports).

## When your event is not recorded

The following outcomes are deliberately **not** errors. The call succeeds and
`ReportUsageResponse.Accepted` is `false`:

| Cause | Why |
|---|---|
| The extension is not eligible for telemetry recording | Recording is limited to reviewed official-registry installations |
| The host could not verify the configured registry source | The event is dropped when source eligibility cannot be determined |
| The per-invocation event budget is spent | `ReportUsage` can be called in a loop, and the per-event bounds do not limit how many events arrive |

Run `azd` with `--debug` to see which one applied. Hosts that support
dropped-report telemetry also record the bounded reason described in
[Diagnosing dropped reports](#diagnosing-dropped-reports).

This means **your events are not recorded while you develop locally**, because
an extension installed with `--source dev` or from a file path does not pass the
gate. You can still verify your integration end to end: the call succeeds and
`Accepted` comes back `false`. Because it is not an error, your code runs the
same path in development as in production — do not branch on `Accepted`.

## Diagnosing dropped reports

`azd` aggregates rejected and dropped calls on the command span that hosted the
extension. It records two fields:

| Attribute | Meaning |
|---|---|
| `extension.usage.dropped` | Unique `<extension-id-or-unattributed>@<reason>` values for the invocation |
| `extension.usage.dropped.count` | Total reports dropped during the invocation |

The reason is always one of these host-defined values:

| Reason | Cause |
|---|---|
| `event_name_invalid` | The event name is missing or exceeds 128 UTF-8 bytes |
| `attribute_count_exceeded` | The report contains more than 32 attributes |
| `attribute_key_invalid` | An attribute key is empty or exceeds 128 UTF-8 bytes |
| `attribute_value_too_long` | An attribute value exceeds 512 UTF-8 bytes |
| `not_installed` | The calling extension is not installed |
| `lookup_failed` | `azd` could not read the installed extension record |
| `source_check_failed` | `azd` could not verify the configured registry source |
| `source_ineligible` | The configured source is not the verified official registry |
| `budget_exhausted` | The invocation has already recorded 100 extension usage events |
| `unauthenticated` | The request did not contain validated extension claims |

No event name, key, value, source, or other caller-controlled content is copied
into the signal. Repeated failures add to the count but do not add duplicate
values to the list, so a reporting loop cannot create an unbounded property.
The extension ID appears only after `azd` verifies the installed record against
the official registry source. Earlier failures use the fixed value
`unattributed`.

Use this query to find how many invocations were affected by each extension and
reason:

```kusto
requests
| where isnotempty(tostring(customDimensions["extension.usage.dropped"]))
| extend dropped = parse_json(tostring(customDimensions["extension.usage.dropped"]))
| mv-expand dropped
| extend parts = split(tostring(dropped), "@")
| summarize affected_invocations=dcount(operation_Id)
    by extension_id=tostring(parts[0]), reason=tostring(parts[1])
```

To inspect total volume separately, sum
`customMeasurements["extension.usage.dropped.count"]`. The fields appear only
on the command span that hosted the extension; synthetic phase spans created by
`azd up`, workflow step command spans, and VS RPC spans do not copy them. The count covers all reasons in an invocation, so do
not assign it to one reason when the list contains several values.

Accepted `ext.usage` spans and the command span share `operation_Id`. Use that
field with `extension.id` to compare affected invocations with invocations that
successfully recorded at least one report.

For a long-running server command, such as `azd vs-server`, the invocation ends
when the `azd` process exits. Its aggregate therefore covers the process
lifetime rather than one RPC.

## Where the data lands

Each accepted event becomes an `ext.usage` span carrying `extension.id`,
`extension.version`, `extension.source`, `extension.event`, and one `ext.<key>`
attribute per entry in your map. The span shares the command's trace, so it
joins to the originating command on `operation_Id` in Application Insights:

```kusto
requests
| where name == "ext.usage"
| where customDimensions["extension.id"] == "contoso.tools"
| where customDimensions["extension.event"] == "deploy.completed"
| summarize count() by tostring(customDimensions["ext.deploy.mode"])
```
