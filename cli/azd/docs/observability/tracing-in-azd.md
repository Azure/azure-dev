# Tracing in `azd`

<!-- cspell:ignore Kusto predeploy pwsh -->

## Overview

`azd` uses [OpenTelemetry](https://opentelemetry.io/docs/concepts/signals/traces/) to collect usage, performance, and reliability telemetry.
Internally, `azd` defines its own wrapper package — [`cli/azd/internal/tracing`](../../internal/tracing) — which simplifies working with the standard OpenTelemetry library.

Start with the [privacy review checklist](../../../../docs/specs/metrics-audit/privacy-review-checklist.md) before changing what is collected.

For the contributor workflow, including how to view traces locally, start with the
[Observability and Tracing guide](../../../../docs/guides/observability.md). This page provides the full implementation detail.

All `azd` commands automatically create a **root command event** with a namespace prefix of `cmd.` (for example, `cmd.provision`, `cmd.up`, etc.).

---

## Background Concepts

- **Trace** – Represents an entire operation or command (e.g., running `azd up`).
- **Span** (also **Event**) – Represents a single unit of work within that operation (e.g., deploying resources).
- **Span attribute** – Metadata attached to a specific span (e.g., environment name, subscription ID).
- **Resource attribute** – Metadata describing the azd process that produced every span (e.g., CLI version, OS type).

For general OpenTelemetry background, see the official [Traces documentation](https://opentelemetry.io/docs/concepts/signals/traces/).

---

## How to Add New Attributes or Events

### 1. Identify What You Want to Add

Decide whether you are adding:

* A new **attribute** (metadata attached to a span), or
* A new **event** (a time-stamped span representing an operation or milestone).

| Type          | File to Update                                           | Description                          |
| ------------- | -------------------------------------------------------- | ------------------------------------ |
| **Attribute** | [`fields.go`](../../internal/tracing/fields/fields.go) | Defines standardized attribute keys. |
| **Event**     | [`events.go`](../../internal/tracing/events/events.go) | Defines standardized event names.    |

### 2. Recording a New Event

Use the `tracing.Start` helper to start a new span:

```go
ctx, span := tracing.Start(ctx, events.MyNewEvent)
// ... your logic here
span.EndWithStatus(err)
```

* `span.End()` marks completion of the event.
* `span.EndWithStatus(err)` sets an appropriate error code if something failed.
* Timing and duration are automatically recorded.

Use `EndWithStatus` rather than putting raw error messages in a status description.
The Application Insights exporter records that description as the response code.

> Note: Traces are automatically exported and uploaded asynchronously. Simply logging the span will be sufficient.

### 3. Adding Attributes

You can set attributes in different ways depending on scope:

| Method                                         | Scope                   | Usage                                                                         |
| ---------------------------------------------- | ----------------------- | ----------------------------------------------------------------------------- |
| `tracing.*UsageAttribute`                      | Root command span       | For attributes that apply to the entire command (e.g., environment, service). |
| `span.SetAttributes(...)`                      | Current span            | For attributes specific to the current operation.                             |
| `tracing.SetGlobalAttributes(...)`             | All spans               | To attach a property globally across all spans.                               |
| `tracing.SetBaggageInContext(ctx, key, value)` | Current and child spans | Propagates an attribute across child contexts.                                |

Example:

```go
tracing.SetUsageAttributes(fields.StringHashed(fields.EnvNameKey, envName))
```

This example sets a usage attribute to be included in the root command event.

Resource attributes are not an azd telemetry extensibility point. Although the embedded OpenTelemetry SDK reads
`OTEL_RESOURCE_ATTRIBUTES` and `OTEL_SERVICE_NAME`, azd wraps each trace exporter so it receives the canonical
resource. Values from these environment variables are therefore not included in the telemetry queue,
`--trace-log-file`, or `--trace-log-url`. This policy does not change span attributes created through the APIs above,
including first-party extension `ext.*` usage attributes.

---

## Existing Event Taxonomy

The following events already exist in [`events.go`](../../internal/tracing/events/events.go). Use them instead of
adding new events for extension and hook lifecycle telemetry.

| Event | Lifecycle | Attributes to expect | Sample row |
| ----- | --------- | -------------------- | ---------- |
| `ext.run` | Running an installed extension command through `azd`. | Command attributes such as `cmd.entry`, `cmd.flags`, `cmd.args.count`, plus `extension.installed` on the root span. | `name=ext.run`, `cmd.entry=cmd.ai.chat`, `cmd.flags=["model"]`, `cmd.args.count=0` |
| `ext.install` | Installing one extension version. | `extension.id`, `extension.version`, and `extension.source.category`. On failure the span uses OpenTelemetry status `Error`; `EndWithStatus` derives the status description from the error type. | `name=ext.install`, `extension.id=microsoft.azd.ai`, `extension.version=1.2.0`, `extension.source.category=azd`, `status=Ok` |
| `ext.update` | Updating one extension attempt. Failed dependency reconciliation emits a failed child span with `extension.id` and `extension.dependency_of`. | `extension.id`, `extension.version.from`, `extension.version.to`, `extension.source.category`, `extension.update.duration_ms`, `extension.update.outcome`. | `name=ext.update`, `extension.id=microsoft.azd.ai`, `extension.version.from=1.1.0`, `extension.version.to=1.2.0`, `extension.source.category=azd`, `extension.update.outcome=updated` |
| `ext.uninstall` | One extension removal attempt, requested by name or triggered by unused dependency cleanup. | `extension.id`, `extension.version`, and `extension.source.category`. Status records success or failure. | `name=ext.uninstall`, `extension.id=microsoft.azd.ai`, `extension.version=1.2.0`, `extension.source.category=azd`, `status=Ok` |
| `ext.promote` | Promoting an extension registry entry, such as dev to main. | `extension.id`, `extension.version.from`, `extension.version.to`, `extension.source.category.from`, `extension.source.category.to`. | `name=ext.promote`, `extension.id=microsoft.azd.ai`, `extension.source.category.from=dev`, `extension.source.category.to=azd`, `status=Ok` |
| `hooks.exec` | Executing a project, layer, or service lifecycle hook. | `hooks.name`, `hooks.type`, `hooks.kind`; status description uses hook-specific codes such as `hook.validation_failed`. | `name=hooks.exec`, `hooks.name=predeploy`, `hooks.type=service`, `hooks.kind=sh`, `status=Ok` |

`ext.uninstall` combines requested removals and automatic dependency cleanup without a field that distinguishes them. Internal removals during updates do not emit this event.

### Extension Attributes

Extension telemetry attributes are defined in [`fields.go`](../../internal/tracing/fields/fields.go).

| Attribute | Description | Example |
| --------- | ----------- | ------- |
| `extension.id` | Extension identifier. | `microsoft.azd.ai` |
| `extension.version` | Installed extension version. | `1.2.0` |
| `extension.installed` | Installed extensions on a command span, each formatted as `id@version`. | `["microsoft.azd.ai@1.2.0"]` |
| `extension.installed.source.category` | Installed extension source categories, each formatted as `id@category`. | `["microsoft.azd.ai@azd"]` |
| `extension.version.from` | Version before an update or promotion. | `1.1.0` |
| `extension.version.to` | Version after an update or promotion. | `1.2.0` |
| `extension.source.category` | Fixed source category used for an install, update, uninstall, or source registration. | `azd` |
| `extension.source.category.from` | Fixed source category before a promotion. | `dev` |
| `extension.source.category.to` | Fixed source category after a promotion. | `azd` |
| `extension.update.duration_ms` | Update duration in milliseconds. | `1532` |
| `extension.update.outcome` | Update result status. | `upgraded` |

### Hook Attributes

`hooks.exec` spans should include the hook name and scope as soon as they are known, then add the executor kind after hook
validation succeeds.

| Attribute | Description | Example |
| --------- | ----------- | ------- |
| `hooks.name` | Matched built-in lifecycle name only. `azd hooks run` omits unmatched names; all hook spans omit unknown names and their hashes. | `predeploy` |
| `hooks.type` | Hook run scope. | `project`, `layer`, or `service` |
| `hooks.kind` | Executor kind used to run the hook. | `sh`, `pwsh`, `python`, `js`, `ts`, or `dotnet` |

### Error Attribute Conventions

Use `MapError` from [`internal/cmd/errors.go`](../../internal/cmd/errors.go) for command, extension, JSON-RPC, MCP, and
agent spans so that error status and attributes stay consistent.

| Convention | Description | Example |
| ---------- | ----------- | ------- |
| Span status | Failed spans mapped through `MapError` set OpenTelemetry status `Error`; the status description is the primary error code. Codes use stable families such as `auth.*`, `ext.*`, `internal.*`, `service.*`, `tool.*`, or `user.*`. Extension cancellation is normalized to `user.canceled`; `ext.run.failed` is reserved for non-cancellation process failures. | `ext.run.failed`, `service.arm.deployment.failed`, `user.canceled` |
| `error.category` | Broad local error category, used when the error is local rather than returned by an external service. | `auth` |
| `error.code` | Normalized local or extension error code. | `invalid_payload` |
| `error.type` | Go error type for unclassified or suggestion-wrapped errors. | `*os.PathError` |
| `error.service.name` | External service name after `fields.ErrorKey` prefixes `service.name` for error details. Only set this when an external service returned the error. | `arm`, `aad`, `storage` |
| `error.service.errorCode` | Error code returned by an external service, after `fields.ErrorKey` prefixes `service.errorCode`. For ARM deployment errors this is a JSON array describing the nested error chain (see below). | `AuthorizationFailed` |
| `error.service.statusCode` | Status code returned by an external service, after `fields.ErrorKey` prefixes `service.statusCode`. | `403` |

For nested ARM deployment failures, `MapError` walks the inner error tree and encodes each level as an entry in the
JSON array stored on `error.service.errorCode`. Each entry has the shape
`{"error.code": "<code>", "error.arm.frame_index": <n>}`, where `error.arm.frame_index` is the depth in the nested
chain (0 for the outermost error). For example:

```json
[
  {"error.code": "InvalidTemplateDeployment", "error.arm.frame_index": 0},
  {"error.code": "AuthorizationFailed", "error.arm.frame_index": 1}
]
```

Do not attach arbitrary user input or secrets to `error.*` attributes. Prefer the standardized field constants from
`fields.go`; if you need to include a service-related field on an error span, pass it through `fields.ErrorKey` so it is
reported under the `error.` namespace.

---

## 🧪 Observing New Traces

### 1. Local Observation

You can log traces to a file during local development:

```bash
azd up --trace-log-file trace.json
```

Then open the file in your favorite text editor.

The file contains azd's filtered exported resource, so it can be used to verify which resource fields azd exports.
Its stdouttrace JSON format is not byte-identical to the Application Insights envelope format.

### 2. Remote Observation (Released Builds)

When using a released (`daily` or `official`) build of `azd`, traces are automatically uploaded to the shared **DevCli Kusto cluster**.

> **Note:** Newly added attributes or events may require **classification** in the **Data Catalog portal** before they appear in dashboards or reports.

---

## Examples - Previous Work

These example PRs include adding both new spans and events and can be used as reference.

- [#2707](https://github.com/Azure/azure-dev/commit/9b48d014444a56a975d29eb7ecb7bdaad5290dda#diff-feb2d561d3f1e4b74cd988e268b873ce48501f00f29ea6433d37a0f7fb63b705)
- [#5957](https://github.com/Azure/azure-dev/commit/9a6eabe61d07f05f0621d6455a21ee4c8b11d885)

---

## Quick Reference

| Task                  | API                           | Notes                                   |
| --------------------- | ------------------------------------ | --------------------------------------- |
| Start a span          | `tracing.Start(ctx, events.MyEvent)` | Returns a `Span` object.                |
| End a span            | `span.End()`                         | Marks completion of span.               |
| End with status       | `span.EndWithStatus(err)`            | Records success/failure automatically.  |
| Set attribute         | `span.SetAttributes(...)`            | Attach metadata to the span.            |
| Set global attributes | `tracing.SetGlobalAttributes(...)`   | Affects all spans.                      |
| Add root attributes   | `tracing.*UsageAttribute`            | For top-level command attributes.       |

---

## General Tips

* Keep attribute names **consistent and descriptive**. Follow OpenTelemetry naming best practices. Use constants from `fields.go`.
* Always **end spans** and **set status** for the ones you start; otherwise, they appear as incomplete traces.
* Do not attach customer content or secrets. Before adding identifiers, have a maintainer confirm their classification and handling. Follow the [privacy review checklist](../../../../docs/specs/metrics-audit/privacy-review-checklist.md) and the field's documented hashing rules.
* Use trace logs locally to verify correctness before merging changes.

---

**Next Steps:**

* Explore the [`tracing` package](../../internal/tracing) for more helpers and conventions.
* Learn about [OpenTelemetry Trace Context](https://opentelemetry.io/docs/concepts/context/) to understand how trace IDs propagate through the CLI.

---

## Tool Command Telemetry

The `azd tool` command group emits telemetry that captures **per-operation outcomes** for install, update, check, and show. The first-run telemetry contract remains defined for a possible future experience but is not currently emitted. All active attributes are attached as **usage attributes** via `tracing.SetUsageAttributes`, which means they appear on the user's actual command span (e.g. `cmd.tool.install`) rather than on a separate child span.

### Dormant First-Run Experience

The first-run middleware (`cmd/middleware/tool_first_run.go`) is not registered in the command middleware chain, so the following reserved attributes are not currently emitted. The definitions remain documented to support a future redesign without changing the telemetry contract.

| Attribute | Type | Emitted when | Notes |
| --- | --- | --- | --- |
| `tool.firstrun.skip_reason` | string | First-run was bypassed | One of `env_var`, `no_prompt`, `ci_cd`, `non_interactive`, `already_completed`, `config_error`. The alpha-disabled and child-action skip paths are intentionally silent because the user has no opportunity to opt in. |
| `tool.firstrun.opt_in` | bool | User answered the welcome prompt | `true` = accepted, `false` = declined. |
| `tool.firstrun.tools_detected` | int | Opt-in = `true` | Count of built-in tools already installed locally. |
| `tool.firstrun.tools_offered` | int | Opt-in = `true` | Count of recommended tools offered for installation. `0` when nothing is missing. |
| `tool.firstrun.tools_selected` | int | At least one tool was offered | Count of tools the user kept selected. |
| `tool.firstrun.tools_selected_names` | string | At least one tool selected | Comma-separated **sorted** built-in tool IDs (low-cardinality, no PII). Sorting collapses permutations of the same set into a single canonical value. |
| `tool.firstrun.tools_deselected_names` | string | User deselected at least one offered tool | Comma-separated **sorted** built-in tool IDs. |
| `tool.firstrun.outcome` | string | First-run flow ran to a terminal state | One of `completed` (full flow succeeded), `declined` (user declined the opt-in), `cancelled` (user interrupted a prompt), `detect_failed` (tool detection failed), `install_failed` (install batch errored). Mutually exclusive with `tool.firstrun.skip_reason` — `skip_reason` is set only when the flow never ran. Replaces the prior `tool.firstrun.completed` bool, which was not filterable for the failure and decline cases. |
| `tool.firstrun.install_success_count` | int | First-run installed tools | Number of tools that succeeded during the first-run batch install. Mirrors `tool.install.success_count` but is namespaced so a subsequent `azd tool install` action on the same span does not overwrite it. |
| `tool.firstrun.install_failure_count` | int | First-run installed tools | Number of tools that failed during the first-run batch install. |
| `tool.firstrun.install_failed_ids` | string | First-run had at least one failure | Comma-separated **sorted** tool IDs whose first-run install failed. |
| `tool.firstrun.install_duration_ms` | int | First-run installed tools | Wall-clock duration of the first-run install batch in milliseconds. |

### Per-Operation Attributes

The `tool install` / `tool update` / `tool check` / `tool show` actions emit:

| Attribute | Type | Emitted by | Notes |
| --- | --- | --- | --- |
| `tool.id` | string | Single-target install / update / show (`len(ids) == 1`) | The built-in tool identifier. Mutually exclusive with `tool.ids`. |
| `tool.ids` | string | Multi-target batch install / update (`len(ids) > 1`) | Comma-separated **sorted** built-in tool IDs. Mutually exclusive with `tool.id` — single-tool operations emit only `tool.id`. Sorting keeps attribute cardinality bounded (set vs permutation). |
| `tool.dry_run` | bool | install / update | Reflects the `--dry-run` flag. |
| `tool.install.strategy` | string | Single-target install / update | E.g. `winget`, `brew`, `manual`. |
| `tool.install.success` | bool | Single-target install / update | Whether the per-tool operation succeeded. |
| `tool.install.success_count` | int | Batch install / update | Number of tools that succeeded. |
| `tool.install.failure_count` | int | Batch install / update | Number of tools that failed. |
| `tool.install.failed_ids` | string | At least one failure | Comma-separated **sorted** tool IDs whose operation failed. **Only tool IDs are recorded — error messages flow through the global error middleware (`error.message`).** When the batch call itself errors before any per-tool result is produced, the count of failed IDs may be **less than `failure_count`** (failures are synthesized from the requested set, but a synthesized entry with no `Tool` reference is omitted from the ID list to avoid emitting "unknown"). |
| `tool.install.duration_ms` | int | Batch install / update | Wall-clock duration of the operation in milliseconds. Per-tool durations are intentionally **not** emitted: the cardinality cost would be `O(tools × installs)` for limited diagnostic value, and the aggregate captures the only number actionable at fleet scale. Per-tool durations remain available in the in-process `InstallResult.Duration` for local logging / dry-run reporting. |
| `tool.update.from_version` | string | Single-target update | Pre-update installed version. Captured via detection on both the explicit-args (`azd tool update <id>`) and auto-detect (`azd tool update`) paths. Unset only when detection failed or the tool was not previously installed. |
| `tool.update.to_version` | string | Single-target update succeeded | Post-update installed version. Only emitted when the update succeeded — on failure `InstalledVersion` is either the unchanged pre-update value or empty, which would be ambiguous against `from_version`. |
| `tool.check.updates_available` | int | `tool check` | Count of tools whose `UpdateAvailable` is `true`. |

> **PII rule:** Never include free-form error strings, file paths, or user input in tool telemetry.  Stick to built-in tool IDs and semver-style version strings.  Error messages are already captured by the global error middleware on the same span.

### Coverage Test

Every new `tool` subcommand must be classified in `cmd/telemetry_test.go` (either `commandsWithSpecificTelemetry` or `commandsWithOnlyGlobalTelemetry`), and any new field constant added to `internal/tracing/fields/fields.go` should have a sub-assertion in `TestTelemetryFieldConstants`.
