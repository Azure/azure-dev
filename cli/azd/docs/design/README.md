# Design

Detailed implementation designs for specific azd features.
Check each design's status before treating it as current behavior.

| Page | What you will find |
|---|---|
| [Alpha feature toggle](alpha-feature-toggle.md) | The original design for gating experimental functionality behind alpha feature flags. |
| [azd update and channel management](azd-update.md) | The design for self-updating azd and choosing between stable and daily channels. |
| [Extension flag architecture](extension-flag-architecture.md) | The contract for global flags and how azd dispatches flags to extensions. |
| [Provision validation](provision-validation.md) | Client-side checks that analyze the compiled template before every `azd provision`. |

For cross-cutting decisions, see the [architecture decision records](../../../../docs/architecture/README.md).
For larger feature specifications, see [Specs](../../../../docs/specs/README.md).

Return to the [CLI implementation docs](../README.md).
