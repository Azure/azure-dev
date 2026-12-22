# AI extension non-interactive input reference

<!-- cspell:ignore Abac ABAC strconv kubelet -->

`azd` may enable no-prompt mode automatically in CI and supported coding-agent
environments. Every prompt in `azure.ai.agents` and `azure.ai.projects` must
therefore have a deterministic alternative.

When adding or changing a prompt, update this table with its flag,
environment/configuration input, or documented default. A required prompt with
no non-interactive equivalent is a bug.

## `azure.ai.agents`

| Command or area | Interactive decision | Non-interactive input | Behavior when omitted in no-prompt mode |
| --- | --- | --- | --- |
| `ai agent init` | azd environment name | Global `--environment` or `AZD_ENVIRONMENT` | Uses the command's documented derived environment name. |
| `ai agent init` | Source or template | `--template` with an `azure.yaml` project document, `--src`, `--image`, or the hidden automation-only `--kind` | Infers the flow from supplied inputs; otherwise returns actionable missing-input guidance. Legacy standalone agent files are rejected with migration guidance. |
| `ai agent init` | Copy a local `azure.yaml` project | `--template` identifies the source `azure.yaml`; `--src` selects the target directory | Copies the project and its referenced files without an additional prompt. |
| `ai agent init` | Foundry project: existing or new | `--project-id` selects an existing project | Creates or defers a new project configuration when no project ID is supplied. |
| `ai agent init` | Azure subscription | `AZURE_SUBSCRIPTION_ID`, or the subscription embedded in `--project-id` | Defers Azure setup with actionable guidance when the value cannot be resolved. |
| `ai agent init` | Azure location | `AZURE_LOCATION`, `AZURE_AI_DEPLOYMENTS_LOCATION`, or the location of `--project-id` | Uses the configured value or defers Azure setup with actionable guidance. |
| `ai agent init` | Agent name | `--agent-name` or adopted service name | Uses the supplied/inferred name; errors when a name is required and cannot be inferred. |
| `ai agent init` | Deployment mode and code settings | `--deploy-mode`, `--runtime`, `--entry-point`, and `--dep-resolution` | Uses documented runtime/dependency defaults where possible; required unresolved values return guidance. |
| `ai agent init` | Protocols | Repeatable `--protocol` | Uses the documented default protocol set. |
| `ai agent init` | Existing model deployment or new model | `--model-deployment`, `--model`, and `--project-id` | Uses the supplied deployment/model; required unresolved model choices return guidance. |
| `ai agent init` | Azure Container Registry connection | `--acr-connection` with `--project-id` or a persisted `AZURE_AI_PROJECT_ID`; persisted `AZURE_AI_PROJECT_ACR_CONNECTION_NAME`; or persisted `AZURE_CONTAINER_REGISTRY_ENDPOINT` / `AZURE_CONTAINER_REGISTRY_RESOURCE_ID` | Reuses persisted state. With multiple remaining connections, selects the first connection alphabetically. With none, creates a registry during provisioning. |
| `ai agent init` | Source-build registry for a new Foundry project | Enable `AZD_ALPHA_ENABLE_FOUNDRY_ACR_REUSE=true`, then use `--acr-resource-id` or persisted `AZURE_CONTAINER_REGISTRY_RESOURCE_ID` | Creates a registry when source builds need one and no reuse intent exists. Reuse intent with the switch off fails without mutation; no registry picker is added. |
| `ai agent init` | Application Insights | Foundry project service configuration | The current init flow delegates creation or reconciliation to the provisioning provider without prompting. |
| `ai agent init` | Values referenced by `${NAME}` in `azure.yaml` | `azd env set NAME value` before running init, or existing azd environment values | Leaves unresolved optional references for explicit configuration and reports required missing values. |
| `ai agent add` | Current project, Agent service key, and definition | Positional `<name>` and required `--file`; optional `--project` and `--source` | Accepts YAML or JSON definitions and writes a service-level root `$ref` to `--file`, relative to the directory containing `azure.yaml`. Runs without prompts or Azure authentication and rejects missing or multiple `azure.ai.project` services before writing. |
| `ai agent deploy` | Build from the Dockerfile or use the configured pre-built image | `azd ai agent init --image <registry/image[:tag]>` persists the image choice; for an existing service with an image, run `azd env set AZD_AGENT_SKIP_ACR true` | Builds a new image from the Dockerfile. |
| `ai agent optimize` | Agent, endpoint, models, dataset, evaluators, and candidate count | Positional agent or `--agent`; `--project-endpoint`; GA v1 `--config`; `--eval-config`; `--eval`; `--dataset` as a local file or `name:version`; `--eval-model`; `--optimize-model`; repeatable `--evaluator`; `--max-candidates` | Uses config and detected project state; required unresolved values and ambiguous evaluation selections fail with guidance. |
| `ai agent optimize` | Instruction and skills directory | GA baseline and optimization-space fields, or detected agent metadata/project directories | Preserves explicit GA request inputs; required unresolved baseline inputs fail with guidance. |
| `ai agent delete` | Destructive confirmation | `--force` | Refuses deletion unless `--force` is present. |

The deprecated `ai agent eval` command group contains migration-only stubs.
Invocations exit non-zero with installation and replacement-command guidance,
without prompts, authentication, service requests, or file changes. Old arguments
are not forwarded; `--help` remains available. Use the standalone
[`azure.ai.evaluations` extension](./azure.ai.evaluations/README.md) for evaluations.

## `azure.ai.projects`

### Shared existing-ACR preview switch

The agents and projects extensions share one default-off process switch,
`AZD_ALPHA_ENABLE_FOUNDRY_ACR_REUSE`. Enable it before setup and in every CI
job that provisions, previews, packages, publishes, deploys, ejects, recovers,
or tears down an environment using the new external-registry capability:

```sh
export AZD_ALPHA_ENABLE_FOUNDRY_ACR_REUSE=true
```

```powershell
$env:AZD_ALPHA_ENABLE_FOUNDRY_ACR_REUSE = 'true'
```

For example, a GitHub Actions job can declare:

```yaml
env:
  AZD_ALPHA_ENABLE_FOUNDRY_ACR_REUSE: 'true'
```

The reader accepts only `strconv.ParseBool` true forms. Missing, empty, false,
invalid, and whitespace-padded values leave it disabled; `on` does not enable
it. It reads the current process, including host injection, not core alpha
configuration or dotenv files directly. A host-injected value can override
the parent shell value; see the [process source boundary](azure.ai.agents/docs/specs/preview-feature-flags.md#evaluator-source-boundary).

With the switch off, valid reuse inputs fail with a structured
`feature_not_enabled` compatibility error naming the switch. Pure local
flag errors, including explicit empty values and conflicts, still win.
No project files, environment/config values, saved context, or Azure resources
are changed. This applies to pending environment selections, canonical reuse
bindings with missing legacy aliases, and unfinished access cleanup. **Down,
preview, recovery, and eject require re-enabling the switch**, even for an
already deployed environment. Disabling it is not a cleanup action and does
not transfer ownership or silently choose registry creation.

Parameter checks retain automatic Bicep installation and module restoration;
only dependency caches may be populated before reuse is rejected. Provider
initialization and `azd down` remain compiler-free. Down checks recorded
environment selectors, bindings, pending cleanup, and recovered deployment
facts instead of current parameter files. A source-only selector that has not
been deployed does not block teardown; recorded reuse still requires the switch.

Automatic registry creation and old existing-project connection, image, and
code workflows remain available when there is no new reuse intent. A verified
legacy azd-created registry ID alone is not reuse intent.

Supported embedded and currently generated ejected Bicep use the
`microsoft.foundry` provider. Retain that provider for mandatory enforcement,
including preview and down. Manually switching the Foundry layer to core
`infra.provider: bicep` is unsupported and outside this contract: core Bicep
preview skips extension lifecycle hooks. Arbitrary direct external IaC
execution is also outside the flag's enforcement contract.

### Registry selection and ownership

For a new Foundry project that builds hosted-agent images from source, pass
`--acr-resource-id "<registry-arm-id>"` to `azd ai agent init`, or use
`azd ai project add --new-project --acr-resource-id "<registry-arm-id>"`.
The projects extension saves the choice in the active environment. An explicit
flag takes precedence over the environment's selection before provisioning. Scripts can
also set `AZURE_CONTAINER_REGISTRY_RESOURCE_ID` with `azd env set` to the full
ARM ID of an existing `Microsoft.ContainerRegistry/registries` resource.
Provisioning reuses it, grants the project identity pull access, and creates the
project connection without changing the registry's networking. Classic registries
receive `AcrPull`; registries with `AbacRepositoryPermissions` receive
`Container Registry Repository Reader` instead (`AcrPull` is not honored there).
ABAC source builds require `docker.remoteBuild: false` on each source-built
agent service and a working local Docker installation. Hosted source
initialization normally enables remote builds unless network injection requires
local builds. The current ACR Quick Build request does not authenticate the source
registry, so provisioning rejects `docker.remoteBuild: true` with an external
ABAC registry before applying infrastructure or recording an access operation.
Repository Writer permission by itself does not make Quick Build supported.
Use local Docker with Repository Writer push permission, a prebuilt image, or a
classic RBAC registry. Prebuilt images, code deployments, legacy project
connections, and project-only selections without build demand do not trigger
this remote-build restriction.

Ensure the registry is reachable from the agent network. The registry must be
in the Foundry project's subscription (`AZURE_SUBSCRIPTION_ID`) and outside every
resource group managed by azd, including the Foundry and application groups,
because `azd down` deletes them. `AZURE_RESOURCE_GROUP` does not describe every
group another infrastructure provider can create. Reuse therefore requires
Foundry-only infrastructure: a non-Foundry root deployment or any non-Foundry layer
is rejected, even if the registry is outside the groups named in environment
values. Cross-subscription reuse is rejected, including environment-only
selections and ejected parameters. This is supported by Bicep, not Terraform
eject in reuse mode. `azd down` never deletes the external registry.

An external source-build registry selection supports `agentHosting`. BYO AKS
uses only the AKS kubelet identity for registry pull grants; ordinary Foundry
hosting uses the Project identity. Existing registry networking is not changed,
so AKS must already be able to reach it. Re-eject older BYO AKS Bicep templates
to obtain the kubelet-only access contract.

With account network isolation enabled, ordinary Foundry and BYO AKS both
reject automatic registry creation before deployment. Select an external
registry for source builds, or use code deployments or prebuilt images.
Registry connections retain the Foundry Project identity as their credential.

Without a selection, provisioning creates a registry only when source builds
need one. Code deployments and prebuilt images do not need a source-build
registry. An `image` value alone still defaults to source build, including with
`--no-prompt`. To select prebuilt deployment, use `docker.imagePassthrough: true`
with a nonempty image. Add `registryConnectionId` when a private registry
connection is needed; it also requires `docker.imagePassthrough: true`.
The legacy environment value `AZD_AGENT_SKIP_ACR=true` also selects prebuilt
deployment when the expanded image is nonempty.
Explicit empty or malformed IDs, code/prebuilt-only configurations,
conflicting connection selectors, and Terraform reuse fail rather than silently
ignoring the selection. No registry picker is added.

Registry selection uses one complete environment snapshot. A failed environment
read stops provisioning rather than falling back to registry creation. A
registry in the Foundry teardown group is rejected even during project-only
setup, unless a deployed binding or matching legacy deployment outputs identify
an azd-created registry. Legacy ownership is verified against Azure deployment
state before provisioning or deleting the group. Environment-only selections
are reported as externally owned just like flag-based selections.
Source initialization validates the retained Foundry group and rejects unknown
application teardown scopes before changing project files or environment values.
Prompted subscription and location choices are applied to final service
conditions and build demand without rereading the registry selection. For
external reuse, those choices remain unpersisted until template, scope, and
remote-build validation succeeds.

Project-only provisioning preserves a pending registry selection until source
builds need it, including after project-only teardown. Configured project or
account names do not discard an unused selection. Project-only Bicep eject
retains the selector without authoring `includeAcr: false`, so later source-built
agents can enable registry access. In an older project-only parameters file,
remove the generated `parameters.includeAcr` object if it only reflects the
earlier lack of demand; retain deliberate user-authored overrides.
Interactive setup revalidates
the selector after resolving the subscription, before saving project services
or environment values.
Provisioning preview checks the same existing pull access as deployment without
creating grants or persisting pending access operations.

After a failed or canceled deployment, ownership recovery for the resource group
and registry access grants is attempted independently. Errors are reported
without skipping the other recovery operation.

A deployed project keeps its registry choice across repeated provisioning.
Registry migration is not supported: changing the selector or resetting
`AZD_FOUNDRY_ACR_MODE` cannot switch a deployed project to another registry.
Setup rejects incompatible explicit selectors before changing project files,
environments, or services, including source init and template adoption. This
also protects legacy deployments with corroborating project and registry
outputs but no canonical binding. A mode or prior selector alone, without a
binding or corroborating outputs, remains mutable setup intent.
Use a separate environment for a different deployment. After a successful
`azd down`, a new deployment can select another registry. Down preserves the
external registry and its images, and removes only access grants and related
resources that azd can establish it owns. Administrator-managed grants remain.
After successful teardown, azd removes this environment's subscription-level
Foundry deployment record before clearing lifecycle state. A subsequent provision
starts a new deployment instead of recovering the deleted project. Cleanup
failures retain the recovery state for retry.
Custom deployment roles need `Microsoft.Resources/deployments/delete` at the
project subscription scope to retire that deployment record.

The deployer needs permission to create role assignments on the external
registry (for example, Owner, User Access Administrator, or Role Based Access
Control Administrator scoped to the registry) to grant the project identity
`AcrPull` or `Container Registry Repository Reader` (for ABAC registries). The
image publisher also needs `AcrPush` (or `Container Registry Repository Writer`
for local Docker pushes to ABAC registries) to push images.

Ejected Bicep parameters include
`existingAcrResourceId = "${AZURE_CONTAINER_REGISTRY_RESOURCE_ID}"` only in reuse
mode, rather than embedding a literal registry ID. Eject uses the established
registry choice when present, otherwise the same registry-ID decision rule.
Create mode supports either Bicep or Terraform eject; reuse mode requires
Bicep eject. Existing deployment bindings also apply to ejected infrastructure;
editing the registry parameter does not enable migration.

| Command or area | Interactive decision | Non-interactive input | Behavior when omitted in no-prompt mode |
| --- | --- | --- | --- |
| `ai project add` | Foundry project: existing or new | `--project-id`, `--project-endpoint`, or `--new-project`; or a saved `AZURE_AI_PROJECT_ID` | Uses the saved project ID, then the endpoint configured in `azure.yaml`; otherwise configures a new project. When the configured endpoint is `${FOUNDRY_PROJECT_ENDPOINT}` and that variable is unset or empty, returns guidance without changing files or environment values. |
| `microsoft.foundry` provisioning | Azure subscription | `AZURE_SUBSCRIPTION_ID` in the active azd environment | Returns actionable missing-subscription guidance. |
| `microsoft.foundry` provisioning | Azure location | `AZURE_LOCATION` in the active azd environment | Returns actionable missing-location guidance. |
| `microsoft.foundry` provisioning | Continue with an unfinished Account cleanup recovery record | Complete the previous `azd down` (`--purge` if needed), or remove `extensions.ai-projects.accountPurge` with `azd env config unset` only if recovery is no longer needed | Fails before Foundry resource changes with recovery guidance. Interactive confirmation defaults to No; accepting preserves the record without importing its registry binding. |
| Projects provisioning and legacy agents provisioning | Model deployments for the current subscription/location | `AI_PROJECT_DEPLOYMENTS` JSON array in the active azd environment (`[]` means no deployments) | With `--no-prompt` / `AZD_NO_PROMPT=true`, saves YAML deployments unchanged when unset or blank. Existing environment overrides are preserved; embedded infrastructure uses them instead of YAML defaults. Ejected user parameters retain precedence. |
| `azd down` with `microsoft.foundry` | Delete the Foundry resource group | `azd down --force` | Refuses deletion and instructs the caller to pass `--force`. |
