# Release History

## 0.4.0 (2026-12-23)

### Features Added

- Add the `agents` package for Foundry project data-plane agent listing, Digital Worker metadata reads, voice-first deletion ordering, and forced deletion. It preserves service error status and codes without logging response bodies and does not call Microsoft Graph. [[#11199]](https://github.com/Azure/azure-dev/pull/11199)

## 0.3.0 (2026-12-17)

### Features Added

- Add the `filerefs` package for handle-confined (`os.Root`) project file reading and recursive `$ref` YAML/JSON include resolution (`Open`, `Root`, `Document`, `Resolve`, `WithPathKeys`) with shallow sibling overlays, per-file path rebasing, canonical cycle detection, bounded reads and YAML complexity, and credential/path-redacted `*ferrors.Error` diagnostics. [[#11131]](https://github.com/Azure/azure-dev/pull/11131)

### Other Changes

- Upgrade the module Go version directive to `go 1.27.5` to align with `cli/azd` and first-party extensions. [[#11181]](https://github.com/Azure/azure-dev/pull/11181)
- Promote `go.yaml.in/yaml/v3` and `golang.org/x/sys` to direct module dependencies for `filerefs`. [[#11131]](https://github.com/Azure/azure-dev/pull/11131)

## 0.2.1 (2026-12-07)

### Features Added

- Add the `telemetry` package for best-effort usage reporting with a caller-provided transport, timeout and cancellation handling, and debug logs that omit attribute values and raw transport errors. [[#11053]](https://github.com/Azure/azure-dev/pull/11053)

## 0.2.0 (2026-11-13)

### Features Added

- Add `policy` package for shared Foundry Azure Policy inventory loading, caching, candidate/model/tool/image/agent-kind evaluation, Foundry Govern portal deep links, and runtime data-plane policy error classification.
- Add Azure Policy validation error codes to `ferrors` (`CodeAgentPolicyBlocked`, `CodeAgentKindBlockedByPolicy`, `CodeContainerImageBlockedByPolicy`, `CodeModelBlockedByPolicy`, `CodeToolBlockedByPolicy`, `CodeToolboxBlockedByPolicy`).

## 0.1.0 (2026-11-11)

### Features Added

- Add `access` package for ARM-first Foundry project data-plane access preparation, role equivalence checks, idempotent role assignment, and bounded propagation/sync polling.
- Add `ferrors` package for portable typed errors across Foundry extensions.
