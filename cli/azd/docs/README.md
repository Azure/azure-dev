# CLI implementation documentation

Find implementation details for azd core, grouped by topic.
For contributor concepts, guides, reference, and architecture, start at the [documentation hub](../../../docs/README.md).

| Topic | What you will find |
|---|---|
| [Authentication and networking](auth-and-networking/README.md) | Login methods, credential storage, and proxy configuration. |
| [Commands](commands/README.md) | Error suggestion handling and Fig completion spec generation. |
| [Deployment](deployment/README.md) | Bicep parameter substitution, provision state and cancellation, and manual pipeline setup. |
| [Design](design/README.md) | Detailed designs for alpha toggles, `azd update`, extension flags, and provision validation. |
| [Engineering](engineering/README.md) | Concurrency contracts, Go module versioning, dependency synchronization, and API migrations. |
| [Environment](environment/README.md) | The canonical environment-variable reference and Key Vault–backed environment secrets. |
| [Extensions](extensions/README.md) | Extension development, the SDK and gRPC references, manifests, versioning, and extension style. |
| [Integrations](integrations/README.md) | Protocols that let IDEs and hosts supply authentication and prompting. |
| [Observability](observability/README.md) | How azd collects OpenTelemetry traces. |
| [Project](project/README.md) | Hook executors and `.azdignore` template file exclusion. |
| [Style guidelines](style-guidelines/README.md) | Core CLI and extension user experience, code standards, and design principles. |
| [Testing](testing/README.md) | Functional test recording and code coverage measurement. |

Add new implementation pages to the matching topic folder and its index, not to this folder's root.
Pages that used to live here now redirect to their topic folders; see [legacy paths](legacy-paths.md).
