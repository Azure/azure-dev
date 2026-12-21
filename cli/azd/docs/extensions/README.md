# Extensions

Implementation details for building, publishing, and maintaining azd extensions.
Start with the [extension framework](extension-framework.md) page to choose the guide you need.
For system design and boundaries, see the [extension framework architecture](../../../../docs/architecture/extension-framework.md).

| Page | What you will find |
|---|---|
| [Extension framework](extension-framework.md) | The entry point for extension guidance, including legacy section links. |
| [End-to-end walkthrough](extension-e2e-walkthrough.md) | A complete worked example that builds a resource-tagging extension with the `azdext` SDK. |
| [Managing extensions](extension-management.md) | Registry setup and the source, list, show, install, uninstall, and update commands. |
| [Extension development](extension-development.md) | Supported languages, root commands, tracing, authenticated gRPC calls, and lifecycle subscriptions. |
| [Capabilities and providers](extension-capabilities.md) | Declaring and implementing capabilities, metadata, the host builder, and deployment preview. |
| [Building and publishing](extension-developer-workflow.md) | Developer extension commands, project layout, testing, releases, and publishing. |
| [Extension manifest reference](extension-manifest.md) | Manifest schema properties, dependencies, packs, providers, MCP, and platform configuration. |
| [gRPC services reference](extension-grpc-services.md) | Service operations, requests, responses, and streaming messages. |
| [SDK reference](extension-sdk-reference.md) | API reference for the `azdext` Go SDK helpers. |
| [Custom language frameworks](custom-language-frameworks.md) | Adding restore, build, and package support for languages azd doesn't support natively. |
| [Resolution and versioning](extension-resolution-and-versioning.md) | Source resolution, version constraints, compatibility checks, installation, and troubleshooting. |
| [Contract versioning](contract-versioning.md) | Stable and beta gRPC contract channels, code generation, and compatibility policy. |
| [Extension telemetry](extension-telemetry.md) | Emitting approved telemetry from first-party extensions. |
| [Migration guide](extension-migration-guide.md) | Before-and-after patterns for moving from legacy code to the SDK helpers. |
| [Extension style guide](extensions-style-guide.md) | Design guidelines for command integration, flags, and a consistent user experience. |

The [former custom language frameworks page](extension-framework-services.md) now points to its new location.

Return to the [CLI implementation docs](../README.md).
