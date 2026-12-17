# Feature Status

Current maturity stage for each Azure Developer CLI feature. This page owns the current status inventory; [Feature Stages](../concepts/feature-stages.md) owns stage definitions and graduation criteria.

The initial feature-stage assessment was made for azd `1.21.1`. Later-added entries and contract graduations reflect their own release milestones. Update this table when a feature changes stage.

## Commands

| Feature | Stage |
|---|---|
| `add` | Beta |
| `auth` | Stable |
| `config` | Stable |
| `deploy` | Stable |
| `down` | Stable |
| `env` | Stable |
| `env unset` | Beta |
| `help` | Stable |
| `infra generate` | Beta |
| `init` | Stable |
| `monitor` | Beta |
| `package` | Beta |
| `pipeline` | Beta |
| `provision` | Stable |
| `restore` | Beta |
| [`resources add` (extension)](../../cli/azd/extensions/azure.resources/README.md#add-resources-interactively) | Preview |
| `show` | Stable |
| `template` | Beta |
| `up` | Stable |
| `update` | Beta |
| `version` | Stable |

## Languages

| Language | Stage |
|---|---|
| Python | Stable |
| JavaScript / TypeScript | Stable |
| Java | Stable |
| .NET (C#) | Stable |

## Infrastructure as Code

| Provider | Stage |
|---|---|
| Bicep | Stable |
| Terraform | Beta |

## Hosting Targets

| Host | Stage |
|---|---|
| Azure App Service | Stable |
| Azure Static Web Apps | Stable |
| Azure Storage static website | Beta |
| Azure Container Apps | Stable |
| Azure Functions | Stable |
| Azure Kubernetes Service (AKS) | Beta |
| Azure AI | Beta |

## Clients

| Client | Stage |
|---|---|
| VS Code Extension | Beta |
| Codespaces | Beta |
| Cloud Shell | Beta |
| Visual Studio | Alpha |

## CI/CD

| Platform | Stage |
|---|---|
| GitHub Actions | Stable |
| Azure Pipelines | Stable |

## Advanced Features

| Feature | Stage |
|---|---|
| Resource Group Deployments | Beta |
| Layered Provisioning | Beta |
| Deployment Preview (`deploy --preview`) | Beta |
| Deployment Stacks | Alpha |
| Extensions | Stable |

Subscription-scoped Deployment Stacks reconcile `ResourceNotFound` or HTTP 404
errors from deployment polling with direct stack reads for up to ten minutes,
at five-second intervals. Missing stacks are retried only during the first two
minutes. Recovery requires a successful stack whose last-modified timestamp is
at or after the current deployment request; stale or missing metadata does not
count as success. Confirmed stack failures remain errors. Debug logs include
the failed request's method, URL without query parameters, HTTP status, error
code, and correlation ID for service-side investigation.

## Extension gRPC Contracts

| Capability | Contract stage | Stable since | Beta status |
|---|---|---|---|
| Extension usage telemetry (`TelemetryService.ReportUsage`) | Stable v1 | azd 1.36.0 | Deprecated; wire route retained |
| Current Azure principal (`AccountService.GetCurrentPrincipal`) | Stable v1 | azd 1.36.0 | Deprecated; wire route retained |
| Deployment preview (`ServiceTargetService.Stream`) | Stable v1 | azd 1.37.0 | Preview messages/fields deprecated; wire route and Go SDK compatibility retained |
| Structured service lifecycle messages (`ServiceHandlerStatus.messages`) | Stable v1 | azd 1.40.0 (target) | Beta messages deprecated; beta `EventStream` override and Go SDK compatibility retained |
| Infrastructure generation (`InfraGenerationService.Stream`) | Beta-only | — | Beta service |

The deployment preview contract graduation does not change the CLI feature stage
in Advanced Features above. Host and SDK 1.37.0 shipped on October 21, 2026; see the
[second graduation audit](https://github.com/Azure/azure-dev/issues/10625).
Structured service lifecycle messages target azd 1.40.0 and are not released yet; see the
[third graduation audit](https://github.com/Azure/azure-dev/issues/10934).

These are contract graduations, not a change to the overall Extensions feature stage
or telemetry eligibility/privacy policy. The minimum azd runtime version for stable
consumers depends on the capabilities they use:

- Extension usage telemetry or current Azure principal: `requiredAzdVersion: ">=1.36.0"`.
- Deployment preview: `requiredAzdVersion: ">=1.37.0"`.
- Structured service lifecycle messages: `requiredAzdVersion: ">=1.40.0"` (target; older hosts ignore the messages).

Extensions using multiple capabilities must meet the highest applicable minimum and
retain any stricter existing requirement.

`requiredAzdVersion` constrains the azd runtime version, not the Go SDK dependency.
Pin the SDK separately to a published module release containing the stable APIs in use.
See [contract lifecycle and SDK migration](../../cli/azd/docs/extensions/contract-versioning.md).
