# Azure Developer CLI documentation

<!-- cspell:ignore doccheck -->

> Documentation for contributors and coding agents working on the Azure Developer CLI (`azd`).

For end-user documentation, see [aka.ms/azd](https://aka.ms/azd). For template examples, see [awesome-azd](https://azure.github.io/awesome-azd/).

Before designing a change, read the [guiding principles](../cli/azd/docs/style-guidelines/guiding-principles.md) for command design and choosing between core and extensions. For extension user experience and code standards, use the [extensions style guide](../cli/azd/docs/extensions/extensions-style-guide.md).

The principles page owns the [extension-versus-core decision framework](../cli/azd/docs/style-guidelines/guiding-principles.md#choose-between-core-and-an-extension) and [design and PR review checklist](../cli/azd/docs/style-guidelines/guiding-principles.md#design-and-pr-review-checklist). The [contract versioning guide](../cli/azd/docs/extensions/contract-versioning.md) owns host API compatibility policy; the [CLI contribution guide](../cli/azd/CONTRIBUTING.md) owns contribution mechanics. Link these sources rather than copying their rules into new guides.

---

## Concepts

Core mental models, terminology, and feature lifecycle. Browse the [concepts index](concepts/README.md).

- [Glossary](concepts/glossary.md) — Key terms and concepts used throughout the codebase
- [Feature Stages](concepts/feature-stages.md) — How features graduate from alpha → beta → stable
- [Alpha Features](concepts/alpha-features.md) — How experimental features are gated and discovered

## Guides

Task-oriented how-tos for common contributor workflows. Browse the [guides index](guides/README.md).

- [Contributing](../CONTRIBUTING.md) — How to build, test, lint, and submit changes
- [Release Canvas](guides/release-canvas.md) — Follow core releases with private shared tracking and Azure DevOps evidence
- [Tracking and Recovering a Core Release](guides/releasing-azd.md) — Find publishing runs, build an end-to-end roadmap, and troubleshoot release failures
- [Adding a New Command](guides/adding-a-new-command.md) — End-to-end walkthrough for new CLI commands
- [Creating an Extension](guides/creating-an-extension.md) — How to build and publish an azd extension
- [Observability and Tracing](guides/observability.md) — Adding telemetry, traces, and debugging
- [Feature Telemetry Guide](guides/feature-telemetry.md) — End-to-end guide for instrumenting telemetry in new features
- [Telemetry privacy checklist](specs/metrics-audit/privacy-review-checklist.md). Contributor steps, maintainer approval coverage, and PR review guidance
- [Telemetry Overview](guides/telemetry-overview.md) — Product-facing overview of azd telemetry metrics
- [Evaluation Scenario CI](guides/evaluation-scenario-ci.md) — Offline package acceptance and the opt-in internal live quality gate

## Reference

Schemas, flags, environment variables, and configuration details. Browse the [reference index](reference/README.md).

- [Environment Variables](reference/environment-variables.md) — Curated summary of common variables, with a link to the canonical reference
- [azure.yaml Schema](reference/azure-yaml-schema.md) — Project configuration file reference
- [Feature Status](reference/feature-status.md) — Current maturity status of all features
- [Telemetry Data Reference](reference/telemetry-data.md) — Consumer guide to emitted telemetry, feature mappings, and analysis nuances
- [Network Endpoints](reference/network-endpoints.md) — External hosts `azd` contacts at runtime (for firewall allowlisting)

## Architecture

System overviews, design context, and decision records. Browse the [architecture index](architecture/README.md).

- [System Overview](architecture/system-overview.md) — High-level architecture and code organization
- [Command Execution Model](architecture/command-execution-model.md) — How commands are registered, resolved, and run
- [Extension Framework](architecture/extension-framework.md) — gRPC-based extension system architecture
- [Provisioning Pipeline](architecture/provisioning-pipeline.md) — How infrastructure provisioning works
- [Telemetry Architecture](architecture/telemetry.md) — How azd collects and exports telemetry
- [ADR-001: Extension Telemetry Events](architecture/adr-001-extension-telemetry-events.md) — Why extensions report named events with dynamic attributes
- [ADR Template](architecture/adr-template.md) — Template for lightweight architecture decision records

## Specs

Detailed feature designs and the telemetry audit. Browse the [specs index](specs/README.md).

- [Parallel execution](specs/exegraph/README.md) — Dependency-aware parallel provisioning and deployment
- [Performance foundations](specs/perf-foundations/README.md) — Targeted optimizations for multi-service deployment latency
- [Telemetry audit](specs/metrics-audit/README.md) — Telemetry schema, command coverage, privacy review, and recurring audits

## CLI implementation docs

Implementation details for azd core, grouped by topic. Browse the [CLI implementation docs index](../cli/azd/docs/README.md).

- [Authentication and networking](../cli/azd/docs/auth-and-networking/README.md) — Login, credential storage, and proxies
- [Commands](../cli/azd/docs/commands/README.md) — Error suggestions and completion spec generation
- [Deployment](../cli/azd/docs/deployment/README.md) — Bicep parameters, provision state, and pipelines
- [Design](../cli/azd/docs/design/README.md) — Detailed designs for specific features
- [Engineering](../cli/azd/docs/engineering/README.md) — Concurrency, module versioning, and dependency policy
- [Environment](../cli/azd/docs/environment/README.md) — Environment variables and secrets
- [Extensions](../cli/azd/docs/extensions/README.md) — Extension development, SDK, gRPC, manifests, and versioning
- [Integrations](../cli/azd/docs/integrations/README.md) — External authentication and prompting protocols
- [Observability](../cli/azd/docs/observability/README.md) — Tracing implementation
- [Project](../cli/azd/docs/project/README.md) — Hooks and template file exclusion
- [Testing](../cli/azd/docs/testing/README.md) — Functional test recording and code coverage

Pages that moved out of the `cli/azd/docs/` root are listed in [legacy implementation doc paths](../cli/azd/docs/legacy-paths.md).

## Style guide

Core CLI and extension user experience, code standards, and design principles. Browse the [style guide index](../cli/azd/docs/style-guidelines/README.md).

- [Guiding principles](../cli/azd/docs/style-guidelines/guiding-principles.md) — Command design and choosing between core and an extension
- [azd style guide](../cli/azd/docs/style-guidelines/azd-style-guide.md) — Core CLI code and user experience standards
- [Extension style guide](../cli/azd/docs/extensions/extensions-style-guide.md) — Extension command, flag, and user experience guidelines

The style guides stay at their existing paths in `cli/azd/docs/style-guidelines/` and `cli/azd/docs/extensions/`.

---

## Where do new docs go?

| You want to document… | Put it in… |
|---|---|
| A new term or concept | `docs/concepts/glossary.md` |
| A how-to for contributors | `docs/guides/` |
| A configuration reference | `docs/reference/` |
| A system design or ADR | `docs/architecture/` |
| A detailed feature specification or audit | `docs/specs/` |
| Authentication or networking implementation | `cli/azd/docs/auth-and-networking/` |
| IDE and host integration protocols | `cli/azd/docs/integrations/` |
| Environment variables and secrets | `cli/azd/docs/environment/` |
| Project hooks and template file handling | `cli/azd/docs/project/` |
| Provisioning, Bicep parameter substitution, and deployment pipelines | `cli/azd/docs/deployment/` |
| Command implementation and completion generation | `cli/azd/docs/commands/` |
| Tracing implementation | `cli/azd/docs/observability/` |
| Test recording and code coverage | `cli/azd/docs/testing/` |
| Concurrency, SDK versioning, dependency policy, and API migrations | `cli/azd/docs/engineering/` |
| Detailed implementation design | `cli/azd/docs/design/` |
| Extension development details | `cli/azd/docs/extensions/` |
| Core CLI user experience and code standards | `cli/azd/docs/style-guidelines/` |

Link each new page from its folder's `README.md` so readers can reach it from this hub.
Add implementation pages to the matching topic directory, not the `cli/azd/docs/` root.
The old root Markdown paths are compatibility pointers; update their topic pages instead.

## Related documentation

- [AGENTS.md](../AGENTS.md) — AI agent coding instructions
- [cli/azd/AGENTS.md](../cli/azd/AGENTS.md) — CLI handbook for core and extension work
- [cli/azd/docs/](../cli/azd/docs/README.md) — Detailed implementation-level documentation
- [cli/azd/docs/style-guidelines/](../cli/azd/docs/style-guidelines/): Core CLI user experience and code standards
- [cli/azd/docs/extensions/](../cli/azd/docs/extensions/): Extension framework details, user experience guidance, and code standards

## Checking documentation links

From the repository root, run `go -C "cli/azd" run ./tools/doccheck -root "../.." -strict-reachability`.
CI uses this check to catch broken local Markdown and HTML links, broken Markdown anchors, and pages
in `docs/` and `cli/azd/docs/` that are unreachable from this index. It does not check external URLs,
links inside code examples, or the generated CLI reference in `cli/azd/docs/md/`. Omit `-strict-reachability`
to report unreachable pages as warnings locally.

To check HTTP URLs on a specific page, use the existing
[link verification script](../eng/common/scripts/Verify-Links.ps1) with PowerShell 7:

```powershell
& ".\eng\common\scripts\Verify-Links.ps1" -urls ".\docs\README.md" -recursive:$false
```

By default, HTTP 400, 404, and selected DNS errors fail this manual check; other HTTP errors and
request exceptions may be reported without failing.
