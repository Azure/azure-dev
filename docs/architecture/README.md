# Architecture

Learn how azd is organized, how its main execution paths work, and why design decisions were made.

| Page | What you will find |
|---|---|
| [System overview](system-overview.md) | Entry points, major components, and code organization. |
| [Command execution model](command-execution-model.md) | How command descriptors become commands, resolve dependencies, and execute middleware and actions. |
| [Extension framework](extension-framework.md) | The gRPC extension architecture and links to detailed extension development guidance. |
| [Provisioning pipeline](provisioning-pipeline.md) | How azd creates and updates infrastructure through its provisioning stages. |
| [Telemetry architecture](telemetry.md) | How azd collects, exports, and transmits telemetry. |
| [ADR-001: Extension telemetry events](adr-001-extension-telemetry-events.md) | The proposed decision for named extension usage events and source-declared fields. |
| [ADR template](adr-template.md) | A template and procedure for recording a decision's context, consequences, and alternatives. |

Return to the [documentation hub](../README.md).
