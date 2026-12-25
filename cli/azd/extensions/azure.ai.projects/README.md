# Foundry Projects

<!-- cspell:ignore strconv Kata katagen kubelet -->

Manage Microsoft Foundry Project resources from your terminal.

Requires azd 1.37.0 or later. Deployment preview uses the stable v1 API.

## Extension telemetry API

Extension code can report best-effort usage events through the shared
`cli/shared/foundry/telemetry` package and the azd transport adapter in
`internal/telemetry`:

```go
reporter := extensionTelemetry.NewReporter(azdClient.Telemetry())
reporter.Report(ctx, foundryTelemetry.Event{
  Name: "project.operation.completed",
  Attributes: map[string]string{
    "operation": "provision",
  },
})
```

The example is illustrative. Project/deployment add commands and the Foundry
Provision provider report [operation and internal step timings](../azure.ai.agents/docs/phase-telemetry.md)
through the existing reporter, including authoring delegated by agent Init.
When Foundry provisioning resolves effective BYO AKS hosting
(`agentHosting.enabled=true`), `Deploy` also reports `agent.hosting.selected`
with `ext.agent.hosting.mode="byo_aks"`, without resource IDs or cluster metadata.
Existing provisioning span attributes remain unchanged. Add an event only after its product question, bounded
values, documentation, and privacy review are agreed. Before emitting, declare each
`ext.*` attribute in `cli/azd/extensions/telemetry/fields.go` — reuse an existing
declaration only when its meaning, allowed values, classification, and purpose are
identical, otherwise declare a distinct key — as enforced by
`go test ./extensions/telemetry`.

`Report` has no return value and never changes command or provider behavior. It
uses a one-second timeout, does not retry, and does not log attribute values or
transport error details. Put approved event builders and finite-value types in
`internal/telemetry/events.go`; do not call `ReportUsage` directly from command,
service-target, or provisioning code. Never include project endpoints, ARM IDs,
deployment names, resource names, paths, URLs, or other customer content. The azd
host records events only for extensions installed from the official registry.

## Non-interactive automation

See the shared [AI extension non-interactive input reference](../ai-non-interactive.md)
for every prompt's flag, environment/configuration input, or deterministic
no-prompt behavior.

## `azure.yaml` ownership

This extension owns `host: azure.ai.project` services and the `microsoft.foundry` provisioning provider. A project service carries account-level settings such as an existing project endpoint, model deployments, and private networking.

```yaml
infra:
  provider: microsoft.foundry

services:
  my-project:
    host: azure.ai.project
    endpoint: https://my-account.services.ai.azure.com/api/projects/my-project
    deployments:
      - name: gpt-4.1-mini
        model:
          format: OpenAI
          name: gpt-4.1-mini
          version: "2025-04-14"
        sku:
          name: GlobalStandard
          capacity: 50
```

When `endpoint` is omitted, `azd provision` creates a Foundry account and project. When it is set, provisioning reuses that project and reconciles the declarations that can be applied to an existing account.

For embedded infrastructure, the active azd environment's `AI_PROJECT_DEPLOYMENTS`
JSON array overrides the portable `deployments` defaults in `azure.yaml`. A value
of `[]` intentionally disables managed model deployments. When unset or blank,
interactive provisioning selects models for the current subscription and location
and saves the complete list to that environment; `--no-prompt` (or
`AZD_NO_PROMPT=true`) saves the YAML defaults unchanged. Invalid non-blank values
produce an error rather than being overwritten. `azd ai project deployment add`
also seeds or updates this environment list. Ejected infrastructure retains
user-owned deployment parameters.

When `azd ai project add` changes the configured project identity, it clears the
previous `AI_PROJECT_DEPLOYMENTS` override, including `[]` and malformed values,
before deployment reconciliation. Reconciliation then starts from the current
`azure.yaml` declarations instead of the previous project's list. Selecting the
same project preserves the override and its validation rules. If replacement
fails, the previous environment values are restored.

Endpoint-only setup (`--project-endpoint`) validates the old override before this
cleanup. Malformed values fail validation, and a non-empty deployment list blocks
switching to a different project endpoint. Use `--project-id` to replace the
project and reconcile managed deployments, or `--new-project` to configure a new
project. An override of `[]` does not itself block endpoint-only replacement;
other endpoint-only validation still applies.

Embedded provisioning also initializes a missing or blank
`AZURE_AI_MODEL_DEPLOYMENT_NAME` from the first effective deployment, including
in a newly created environment. Existing runtime defaults are preserved,
including names of reused deployments; an empty deployment list does not
initialize a runtime default.
For on-disk infrastructure, set `AZURE_AI_MODEL_DEPLOYMENT_NAME` explicitly
with `azd env set` or publish it as an infrastructure output. azd does not
guess this runtime default from YAML or environment deployment lists that
the on-disk parameters override.

Existing-project reuse is rechecked after preprovision hooks so a deployment
list supplied by a hook is provisioned rather than silently skipped.

Adopting an existing project reconciles the active environment's effective
deployment list with reuse, "Choose a different model" (any existing deployment
or a catalog model), and skip choices, including an explicit `[]` when no
managed deployments remain. Ejecting infrastructure seeds the generated Bicep
or Terraform deployment parameters from that effective list. Subsequent edits
to those parameter files remain authoritative.

An explicit "Choose a different model" selection also updates
`AZURE_AI_MODEL_DEPLOYMENT_NAME`, even when the previous default still exists.
With multiple alternative selections, the first becomes the runtime default.
Other adoption choices retain the existing default-selection behavior.

`AI_PROJECT_DEPLOYMENT_BINDINGS` stores environment-local adoption bindings as a
JSON object, for example `{"template-chat":"existing-chat"}`. Each declaration
retains its own selected deployment independently of the global runtime default;
an empty target records Skip. Declaration names are matched case-insensitively,
and updates preserve existing declaration-key spelling. Targets that differ only
by case are equivalent; genuinely conflicting targets for case-equivalent keys
are rejected. Prompt-agent deploy and invoke honor these explicit
bindings even after infrastructure ejection. Bindings are cleared when the
environment switches to a different project. Legacy environments without bindings
retain the single-missing-declaration fallback and reject ambiguous replacements.
Adding a managed deployment with `azd ai project deployment add` resets that
declaration's binding to its managed name. For hand-edited agent bindings,
update the JSON object with `azd env set AI_PROJECT_DEPLOYMENT_BINDINGS '<json>'`,
or set it to `'{}'` to clear explicit bindings.

### Application Insights

New Foundry projects automatically receive a workspace-backed Application
Insights component and a project-scoped `AppInsights` connection during normal
provisioning. This includes projects created directly with `azd ai project add`
and projects created for agents. No additional command, flag, or connection
service is required. Existing projects are unchanged unless monitoring is
explicitly configured; upgrading an environment does not opt an existing project
into monitoring.

To bring your own component, add the optional project setting:

```yaml
infra:
  provider: microsoft.foundry
services:
  my-project:
    host: azure.ai.project
    monitoring:
      applicationInsightsResourceId: /subscriptions/<subscription-id>/resourceGroups/<resource-group>/providers/Microsoft.Insights/components/<component>
```

The component must already reference an accessible Log Analytics workspace.
It can belong to another resource group or subscription that the deploying
identity can read. Provisioning references it without changing its tags,
authentication, network settings, retention, or workspace, and creates only a
missing project connection. Credentials are resolved during deployment, not
stored in generated parameter files or azd environment outputs. A compatible
existing project or shared account connection is preserved, including
Managed Identity or Microsoft Entra authentication.

Creating a new Application Insights component for an existing project is not
supported; an existing project must set `applicationInsightsResourceId` to
enable monitoring.
To skip new monitoring setup, use:

```yaml
services:
  my-project:
    host: azure.ai.project
    monitoring:
      enabled: false
```

For embedded infrastructure, this opt-out does not delete or disable an existing
component, workspace, or connection. It also does not relinquish an existing
azd-owned supporting resource group's cleanup binding.

New connections use ApiKey authentication, are scoped to one project, and are
named `azd-appinsights-<project-name-hash>` to stay within resource name limits.
No monitoring RBAC roles are added. Each user who queries traces needs the
Log Analytics Reader role on the Application Insights resource; azd does not
grant it.
Discovery rejects conflicting destinations, protected names, ambiguous sharing,
unreadable resources, and authentication or ingestion policies that would need
to be weakened. ApiKey setup does not enable local authentication. A new
project with a `network:` block that uses your own agent subnet gets a private
monitoring path that matches the Foundry samples: the component disables public
ingestion and keeps public query enabled, and azd adds an Azure Monitor Private
Link Scope (ingestion Private Only, query Open), an `azuremonitor` private
endpoint, and the four Azure Monitor private DNS zones. Ingestion is private
only; trace reads are not restricted to the private network. Right after a
fresh deployment, private ingestion can return 403 for a while (observed up to
about 20 minutes) before traces start to arrive. Live testing confirmed that
Foundry service-side traces from a deployed prompt agent were read from inside
the network without any post-deployment change.
With your own agent subnet you can also connect an existing component
(`reuse-connect`): azd builds its own Private Link Scope, private endpoint and
DNS zones and links the component and its workspace to the scope, without
modifying the component. The component must keep local authentication enabled.
azd does not re-update a component it does not own; if ingestion returns 403
after provisioning, touching the component (for example, updating a tag) can
clear it.
Unsupported private-network cases never block provisioning: shared private DNS zones (`network.dns`), a virtual network that already has an
Azure Monitor private endpoint (azd does not adopt an existing scope or
endpoint), or a network azd cannot inspect skip automatic monitoring and azd
prints a warning (also on stderr). With managed egress (no `agentSubnet`), azd
also adds two outbound rules to the managed network and grants the account
identity the Azure AI Enterprise Network Connection Approver role on the
resource group so the managed private endpoints are approved:
`ampls-monitor-rule` (target `azuremonitor`) lets the agent runtime reach the
Private Link Scope, and `foundry-account-pe` (target `account`, to the account
itself) is required for hosted agents, which otherwise fail with
`Public access is disabled`. The hosted agent's own identity also needs
`Monitoring Metrics Publisher` on the Application Insights component to export
telemetry. That identity exists only after the agent is deployed, so
`azd deploy` in the agents extension grants it, then updates a tag on the
component so Application Insights refreshes its cached ingestion authorization
(best effort, only for azd-created components on the private path; set
`AZD_AGENT_SKIP_ROLE_ASSIGNMENTS=true` to skip it; on skip or failure the
deploy note carries a warning with the `az role assignment create` command). If you set no
`isolationMode`, azd uses `AllowInternetOutbound` so the managed network exists.
Ejected or hand-authored Bicep that bypasses
azd's checks never creates the private path unless
`monitoringPrivateLinkApproved` is set. Set `monitoring.enabled: false` to opt
out silently.

**Impact on a shared virtual network.** The Azure Monitor private DNS zones and
Private Link Scope change Azure Monitor routing for the whole virtual network,
not only this project. With ingestion Private Only, any workload in the network
(or in a network sharing its DNS zones) can send telemetry only to Application
Insights or Log Analytics resources that are in the scope; telemetry to
resources outside it stops arriving. A virtual network can use only one Private
Link Scope, so to keep other workloads' telemetry, add their Application
Insights components or Log Analytics workspaces as scoped resources of the
Private Link Scope that azd created. To avoid any change to Azure Monitor
routing, set `monitoring.enabled: false`. Check for existing workloads before
you provision. Other monitoring failures can fail normal provisioning; there is
no second best-effort deployment or agent deployment repair hook.

Monitoring creates billable Azure resources and can store agent telemetry,
including application-supplied content. Review your application's telemetry,
data handling, and retention requirements before deployment. Newly created
workspaces start with 30-day retention; existing workspaces are not changed.
The normal `AZURE_APPLICATION_INSIGHTS_RESOURCE_ID`,
`AZURE_APPLICATION_INSIGHTS_APP_ID`,
`AZURE_LOG_ANALYTICS_WORKSPACE_RESOURCE_ID`,
`AZURE_AI_PROJECT_APPINSIGHTS_CONNECTION_NAME`, and
`AZD_FOUNDRY_MONITORING_MODE` outputs describe provisioning configuration, not
proof that an agent has emitted or ingested traces.

#### Ejected infrastructure

Monitoring is part of the main infrastructure graph, not an orphan template or
a separate deployment. Before ejection, `azure.yaml` controls monitoring.
After ejection, the Bicep files and their parameters, or Terraform files and
their variables, are authoritative. Changing stale YAML monitoring values does
not override those files. General configuration loading still requires valid
YAML and resolvable local references, even for values no longer used by IaC.

Generated Bicep calls `modules/monitoring.bicep`; Terraform declares monitoring
in `monitoring.tf`. Monitoring modes are `none`, `create`, `reuse-connect`, and
`already-connected`. The last mode references compatible external monitoring
without managing its connection. Creating monitoring for a new project shares
the normal supporting resource group used by ACR rather than creating a separate
monitoring resource group. Native/Bicep preview uses normal ARM What-If.

Monitoring-enabled Terraform exports require Terraform 1.11 or later and AzAPI
2.7 or later (existing-project exports retain their higher provider baseline).
They use an ephemeral credential read and a write-only connection field.
Previously native-created resources are not implicitly imported into Terraform;
reference the component explicitly for reuse or perform a deliberate state
handoff. Terraform resources have normal removal and destroy semantics:
changing managed monitoring to `none` or deleting its declarations can schedule
resource deletion, unlike the embedded-provider YAML opt-out. Review the plan
before applying changes. A reuse-only existing-project export cannot switch to
creation until its owned supporting resource-group graph is declared.

Export-time discovery selects a stable graph, and Terraform rechecks effective
connections and policy during planning/apply. Managed resource counts do not
depend on whether a connection happens to exist. Neither ARM nor Terraform
provides a transaction across discovery and concurrent connection changes:
avoid creating different monitoring connections concurrently with provisioning.

### Deployment preview

`azd deploy --preview` performs no work for an `azure.ai.project` service, just
like its normal package/publish/deploy lifecycle. The provider returns no readable
message and does not emit an unsupported-preview warning. It does not read Azure
resources, initialize deployment state, or perform provisioning.

The host still displays its own per-service progress line, for example
`Done: Previewing service ai-project`. The provider message is empty and omitted
from host JSON; `data` contains `status: "noOp"`, `scope: "deployment"`, and
`infrastructurePreviewed: false`. This is not a comparison of project resources,
model deployments, networking, or RBAC; those remain provisioning-owned.

### Developer access

The built-in provisioning template does not assign a role to the developer. Before deploying a prompt, hosted, or voice agent, the agent extension checks project access and attempts to grant Foundry User when needed. If that grant is denied, it warns and deployment continues; an administrator may need to assign the role.

User-authored on-disk Bicep templates can still declare their own role assignments. Supply any required `principalId` and `principalType` values in the template's parameter file; the provider does not generate them.

### Existing AKS hosting

The BYO AKS preview is **disabled by default**. To enable project initialization, adoption, provisioning, and provisioning preview in your shell or CI:

```bash
export AZD_ALPHA_ENABLE_AGENTS_BYO_AKS=true
```

In PowerShell:

```powershell
$env:AZD_ALPHA_ENABLE_AGENTS_BYO_AKS = 'true'
```

The independent `agents.byo_aks` switch uses the process environment. If the variable is absent, BYO AKS use is disabled. When explicitly set, only `1`, `t`, `T`, `true`, `TRUE`, or `True` enable it; empty, false, and invalid values disable it. `alpha.all`, other preview switches, and service `env:` entries do not override this switch. Ordinary Agents extension commands may receive selected azd environment values injected by the host. The Projects provisioning listener does not receive that injection: `azd provision` and `azd provision --preview` require the switch in the current shell or CI process environment. `azd env set` alone does not enable it. Foundry provisioning without effective AKS hosting does not require this switch.

The generated account, project and model deployment resources use API `2025-06-01` without AKS hosting. Only the BYO AKS path uses `2026-07-15-preview`; both paths return the same standard project, endpoint and registry outputs.

Accounts use `cog-<resourceToken>` without AKS hosting and `aks-cog-<resourceToken>` with AKS hosting. The selected account name is also its custom subdomain and is used in Project IDs, endpoints, registry connections, and private endpoints. Storage, managed identity, and registry names are derived from the shared resource token.

Agents init/adoption checks inline and referenced project configuration. The Projects provider also requires this switch for `azd provision` and `azd provision --preview` when effective AKS hosting is enabled through `agentHosting` or locally resolved `agentHostingConfigurations` on an active Foundry account in the compiled template. Within the provider entry points, a disabled preview returns the `feature_not_enabled` compatibility error with the variable to set, before provider credential initialization or BYO AKS, role, or identity reads. Foundry provider initialization, infrastructure state and parameter queries, synthesis, validation checks, lifecycle hooks, Bicep eject, and `azd down` do not check this switch.

Provision and preview inspect both the template's effective `agentHosting` value after parameter merging, including template defaults when no value is supplied, and the compiled Foundry account's `agentHostingConfigurations` resolved through locally supported template expressions. On-disk deployment parameters can override the hosting selections from `azure.yaml`, enable hosting without a YAML declaration, or disable hosting; custom templates that configure locally resolvable `agentHostingConfigurations` without declaring `agentHosting` still run the BYO AKS preview gate, preflight, and declared-binding pipeline (runtime references and unsupported ARM constructs remain outside local detection, and provider-managed root or recovered container registry routing rejects fallback-only BYO unless a new Foundry account sets `agentHosting.enabled=true`; custom child modules remain responsible for their own pull grants). When declared, `agentHosting` requires a literal hosting object with a readable `enabled` flag and cluster resource ID; managed identity IDs are read only when needed for an automatic binding. Additional object properties are passed to ARM unchanged. YAML configuration retains its own field and resource-ID validation.

Set `agentHosting.clusterResourceId` on the `azure.ai.project` service to use an existing AKS cluster when creating a **new** Foundry account and project:

```yaml
infra:
  provider: microsoft.foundry
services:
  ai-project:
    host: azure.ai.project
    agentHosting:
      clusterResourceId: ${AKS_CLUSTER_ID}
```

`agentHosting` does not require a `network` block or additional subnets. Omit `network` for public networking, or supply it to use the standard account network injection and private-endpoint resources. Both ordinary Foundry and existing AKS hosting reject automatic ACR creation with private account networking. Use prebuilt images, code/ZIP deployments, or select an external registry for source builds. Selecting an external registry does not change or verify its network connectivity.

Use an existing AKS cluster configured for Foundry agent hosting. When the provider can resolve the effective Foundry account, its hosting configuration, and the selected AKS cluster's resource ID, it reads the cluster and its AgentPool children to check the Foundry hosting prerequisites. It verifies the actual kubelet principal object ID even when `includeAcr` is false or the user supplied a kubelet binding. The provider resolves the built-in federation role when that deployment binding is needed. These checks do not create or reconfigure AKS, inspect Kubernetes node Ready conditions, or test runtime connectivity.

Checks that depend on unresolved template values are recorded as `SKIPPED`. Provision and preview can continue if no required binding depends on those values and the other mandatory checks pass. To run the cluster checks, make the effective Foundry account, its hosting configuration, and the selected cluster's complete AKS resource ID resolvable before deployment. A successful ARM what-if does not mean the skipped checks passed.

The default resource graph creates:

- One StorageV2 account (`st<resourceToken>`), with shared keys, anonymous blobs, and insecure transport disabled.
- Separate hosting-management and workload user-assigned managed identities.
- When an Agent requires building a container image, one native azd Container Registry (`cr<resourceToken>`) and its Project connection, or a selected external registry and connection. New BYO AKS deployments grant registry pull access only to the AKS kubelet identity, not the Project identity. Upgrades retain any Project grants created by older versions; see [legacy registry access](#legacy-byo-aks-registry-access). A project without such an Agent does not automatically create a registry; pre-built images and code/ZIP configurations follow the standard Foundry ACR selection.
- Hosting-management Reader and Kubernetes Extension Contributor roles on the existing cluster, federation-management permission on the workload identity, and workload Storage Blob Data Contributor permission on the storage account.

The account receives a `ManagedCluster` / `default` hosting configuration. Its data-plane access follows the optional `network` configuration. **Storage uses a public authenticated endpoint. An ACR is automatically created only without account network isolation and also uses a public authenticated endpoint.** The cluster must be able to reach the selected stores. Registry creation uses API `2023-07-01` and relies on the default registry RBAC mode. ARM authorizes resource creation and role assignments when executing the deployment.

Storage and the two identities can each be supplied independently using complete ARM resource IDs:

```yaml
agentHosting:
  clusterResourceId: ${AKS_CLUSTER_ID}
  storageAccountResourceId: ${STORAGE_ACCOUNT_ID}
  hostingManagementIdentityResourceId: ${HOSTING_IDENTITY_ID}
  workloadIdentityResourceId: ${WORKLOAD_IDENTITY_ID}
```

Omit any supporting-resource field to retain its default creation/update path. Empty or null Storage and identity selections also retain their defaults, including when an environment variable resolves to an empty value. Undefined variables without a default are rejected, and `clusterResourceId` must resolve to a nonempty cluster resource ID. A supplied resource is referenced without a Storage or identity PUT, reconfiguration, or owner tag. Registry selection follows the standard Foundry rules; `agentHosting` does not accept a registry resource ID. An existing `endpoint:` cannot receive hosting. `${VAR}` inputs resolve from the active azd environment, including in `$ref` service definitions; a cluster ID is not a Kubernetes context name.

Agents using pre-built images retain their standard registry-connection and authentication requirements; azd does not automatically grant the AKS cluster access to an external registry.

For missing principal bindings declared by the template, the provider uses metadata matching the identities selected by the actual compiled Foundry hosting configuration, not the original selector parameters. An identity whose principal is required by an automatic binding is read even when the template also creates or updates it; this metadata read does not change its lifecycle. Default identities that use ARM resource references for their principals retain that path without an existence GET. For identities created or updated by the template, automatic binding usage is inferred from the locally resolved compiled plan: custom templates using constructs outside local static evaluation (such as `copy` comprehensions, user-defined functions, nested child-resource conditions, or late-bound branches) can conservatively trigger a preflight identity read or omit an automatic binding. For an existing identity, provide `hostingPrincipalId` or `workloadPrincipalId` explicitly in deployment parameters when needed; for a newly created identity, reference that identity's `properties.principalId` directly in Bicep or ARM (passing it to role-assignment modules as needed) rather than relying on pre-deployment lookup. The kubelet binding uses preflight's AKS metadata. Required bindings fail if matching preflight evidence is unavailable or the principal ID is not a GUID. A missing federation-role binding is resolved in the actual workload identity's subscription when the compiled plan identifies that scope, including when its name is unresolved. For an unambiguous single-account hosting configuration whose workload scope is not locally resolved, it uses the effective supplied workload identity's subscription, or the deployment subscription when that identity is omitted; when the target account or its hosting configuration cannot be uniquely resolved locally, missing automatic federation-role bindings fail before deployment or what-if rather than guessing another account or subscription. Explicit bindings take precedence; applicable preflight evidence reads still run.

After local validation, preview opt-in, and credential initialization, preflight collects resource
and authorization evidence. Required bindings must resolve successfully before they are merged
and ARM deployment or what-if can proceed.
Role assignments and built-in role-name lookups are cached within that preparation.
Role validation compares built-in role IDs, without reading role-definition permissions.
The federation-role binding resolves the built-in role name on demand in the target subscription. When the compiled plan proves that no active resource or output consumes the parameter, its default satisfies the parameter contract, and deployment-grant deduplication does not need the role ID, the provider leaves it unfilled and skips the role-name lookup. This includes the built-in template's inactive grant-creation branches when all three supporting resources are supplied; their resource and required-permission checks still run. Unknown conditions or incomplete dependency evaluation retain automatic resolution and its errors. Explicit deployment parameters take precedence.

`azd provision --preview` resolves the host bindings and returns the standard ARM what-if changes without creating resources. `azd provision` uses the same ARM deployment path as a project without AKS hosting. The Bicep template derives names for omitted supporting resources and creates them with the required grants. Successful provisioning returns the standard Project ID, endpoint and registry outputs used by `azd deploy`. Registry outputs are empty when no registry is selected.

`azd down` uses the standard Foundry teardown path, including its confirmation and `--force` behavior. It deletes model deployments and the target resource group with all resources inside it, including pre-existing resources; cleanup is not limited to resources created by the ARM deployment. An existing AKS cluster, network, supplied Storage, or supplied identity in the target resource group is deleted along with the group. Resources in other resource groups are outside this group-deletion scope. Infrastructure layers retain the standard Foundry resource-group ownership checks.

When a deployed BYO AKS account's hosting-management identity is in the same subscription and target resource group, teardown deletes its model deployments, then explicitly deletes and waits for all its Projects and the account before deleting the group. The hosting identity remains available until Foundry cleanup finishes and is removed with the group, not by a separate identity deletion. This ordering uses the deployed account's hosting configuration and identity resource IDs, including custom names; current YAML or the preview switch does not select it. Other accounts and existing-project reuse retain their standard teardown behavior.

This ordered cleanup requires `Microsoft.CognitiveServices/accounts/projects/read`, `Microsoft.CognitiveServices/accounts/projects/delete`, and `Microsoft.CognitiveServices/accounts/delete` in addition to the existing teardown permissions. Resource-group Owner and Contributor normally include these operations; a custom role allowing only resource-group deletion may not. If a Project or account deletion fails, times out, or is canceled, teardown stops without deleting the group or hosting identity.

Before the first ordered Project or account deletion, the extension saves the target group's complete account purge scope (resource IDs, names, and locations) and any verified create-mode registry binding in `extensions.ai-projects.accountPurge`, bound to the environment, infrastructure layer, subscription, and resource group. A save failure prevents that deletion. A later `azd down --purge` merges still-live accounts with this saved scope and purges both previously deleted and remaining accounts after group deletion, including when the group is already absent. When the original registry binding is unavailable, the saved binding supports teardown retry without reading the deleted Project's identity. If the group still exists, retry also verifies registry creation through the original deployment history rather than relying on the saved binding alone. Failures, cancellation, timeouts, and partial purge retain the recovery record. Recovery reads the group's existence and, when a repeated purge returns not found, reads the exact soft-deleted account; only a `ResourceNotFound` response from that lookup confirms absence. The caller needs permission for these reads.

Running `azd down` without `--purge` does not permanently purge soft-deleted Cognitive Services accounts. When teardown completes successfully, it clears the recovery record and invalidates the Foundry outputs and resource-group ownership keys, so a later `azd down --purge` cannot use the saved scope. If permanent cleanup is required, include `--purge` in the invocation that completes teardown, or purge the soft-deleted accounts manually afterward. If cleanup fails after a recovery record is saved, the record is retained, but a retry still depends on initialization inputs and recovery steps being available. Ordinary Foundry teardown without an ordered-cleanup recovery record does not require these state writes or additional soft-deleted-account lookups.

Before changing cloud resources, Foundry provisioning checks for a retained
`extensions.ai-projects.accountPurge` record and asks whether to continue, with No
as the default. Declining or canceling stops provisioning; `--no-prompt` fails
with recovery guidance instead of accepting the risk. Confirming preserves the
record without loading its registry binding into provisioning state or reconciling
it with new resources. Complete the previous `azd down` (with `--purge` if needed),
or, only if recovery is no longer needed, remove the record with
`azd env config unset extensions.ai-projects.accountPurge --environment "<environment>"`.
Removing the record does not clean up cloud resources and discards its recovery information.

Embedded provisioning and Bicep eject are supported through `microsoft.foundry`. The preview also supports a public-network, single-layer Terraform MVP for a Greenfield project when `agentHosting.clusterResourceId` is configured and `AZD_ALPHA_ENABLE_AGENTS_BYO_AKS=true` is set in the process environment. Run `azd ai agent init --infra=terraform` from a clean project and new environment; the generated module is marked `terraform-byo-aks-v1`, creates the default Storage account and hosting/workload identities, and is provisioned by azd Core's Terraform provider. Provision and provision preview require the preview switch when the standard generated BYO marker is present; deploy and down do not require the switch.

The generated Terraform directory, `main.tfvars.json`, and `.azd-foundry` marker form the on-disk provision contract. `azure.yaml` is the export input and continues to control Agent package and deployment, but infrastructure-related YAML edits do not rewrite ejected Terraform. Edit the generated HCL or tfvars directly, or remove the generated infrastructure and export it again. Moving the generated module into infrastructure layers or editing/removing its marker is unsupported. Provision and preview apply the marker-based preview check through client-side provision validation; setting the user configuration `validation.provision=off` explicitly disables that validation, just as running Terraform directly bypasses extension checks.

The BYO AKS Terraform MVP supports local and remote source-container builds through a new Premium ACR with kubelet-only pull access, plus public or private prebuilt images selected with `docker.imagePassthrough: true`. Export does not support `network:`, Existing Project, infrastructure layers, custom infrastructure paths, `azd ai project add --infra=terraform`, `codeConfiguration`, externally selected source-build registries, or supplied Storage/identity resource IDs. Adding those settings to `azure.yaml` after export does not update the generated Terraform. The AKS cluster may be in another subscription in the same tenant, but it must not share the Terraform-managed Foundry resource group. Terraform destroy deletes the dedicated Foundry resource group and everything inside it; the external AKS cluster is retained because export and plan reject placing it in that managed resource group. Run `azd down` before deleting the external AKS cluster so Terraform can refresh the cluster and remove the role assignments it manages there. azd Core does not implement `azd down --purge` for Terraform, so purge soft-deleted accounts manually or use a different resource-name salt when required.

On-disk Bicep templates and explicit parameters control resource naming, creation and authorization for both default and supplied supporting resources. Bicep compilation, ARM JSON parsing and Foundry Connection compatibility checks apply to on-disk infrastructure. ARM validates the resulting deployment; custom templates are responsible for the resources and grants they declare.

Bicep eject includes AKS parameters, preview account resources and `byo-*` modules only when `agentHosting` is configured; enabling the preview switch alone does not include them. Projects without AKS retain the standard networking, monitoring and registry modules. The shared `synthesis/templates/main.bicep.tmpl`, `modules/resources.bicep.tmpl` and `modules/acr.bicep.tmpl` sources render both modes. After editing them, run `go generate` from `synthesis/` with Bicep on PATH to regenerate the full embedded provisioning graph.

For a non-AKS Bicep export, adding `agentHosting` to `azure.yaml` later is rejected unless the on-disk template declares `agentHosting`. Regenerate or update the exported Foundry Bicep graph with AKS support first, preserving any custom edits. Hosting overrides in on-disk parameter files likewise require a template that declares `agentHosting`.

BYO AKS uses the standard Foundry resource-group creation/update behavior. The deployment applies the configured location and tags; an existing target resource group's location must match the deployment location.

The provider fills `federatedIdentityRoleDefinitionId`, the selected identities' required `hostingPrincipalId` / `workloadPrincipalId` bindings, and `byoAksExistingRoleAssignmentKeys` only when the template declares the parameter and the user has not provided it. The same rule applies to `kubeletObjectId` when `includeAcr=true`. Explicit parameter values and envelopes take precedence, with parameter names matched ignoring case. With BYO AKS and `includeAcr=true`, an explicit `kubeletObjectId` must be supplied once in a value envelope containing a literal principal object ID GUID matching the actual kubelet identity read from the effective AKS cluster. Invalid inputs or mismatches fail before registry access preparation; matching values are forwarded unchanged. When `includeAcr=false`, this additional binding validation does not apply. Other explicit bindings retain their existing forwarding behavior. User parameters absent from the template are also forwarded so ARM reports the error. Location, resource-name salt and resource-group parameters follow the normal on-disk parameter precedence and ARM validation.

Provision and preview run read-only preflight for every detected BYO AKS plan, including plans that supply only AKS and create all supporting resources. Checks cover resource existence and identity metadata, subscription owning tenants, supplied-identity grants, AKS hosting prerequisites, and the selected existing Agent subnet. Ordinary Foundry projects without effective AKS hosting do not enter this pipeline.

| Checks | Required evidence |
|---|---|
| `aks-type` | AKS Standard cluster with explicit `sku.name=Base`; AKS Automatic and other names fail, and missing type evidence blocks preflight as `UNVERIFIED`. The `sku.tier` pricing tier is not restricted. |
| `aks-version`, `aks-cni`, `aks-identity`, `aks-federation` | Actual running Kubernetes version at least 1.31; Azure CNI with case-insensitive plugin/mode matching, using Overlay or a nonempty cluster `agentPoolProfiles` list with `podSubnetID` on every pool, including System pools; supported managed cluster identity and kubelet object ID; enabled OIDC with issuer and Workload Identity. |
| `system-pool` | At least one System child pool exists. |
| `agent-pool`, `agent-image`, `agent-label` | One complete User Agent pool has Azure Linux, KataVmIsolation, at least one node, an `AKSAzureLinux-V3katagen2-` image at least `202608.14.0`, and `agents.ai.azure.com/sandbox-node=true`. When an existing Agent subnet is selected, the chosen pool must also pass the required Node subnet checks. Configuration and network checks use the same pool; requirements cannot be combined across different pools. If no pool satisfies all required checks, configuration scores select a diagnostic candidate only; mandatory failures still block provisioning. |
| `network-policy` | Azure or Calico network policy, or the supported Cilium dataplane. |
| `agent-subnet` | The selected existing `network.agentSubnet` is private IPv4, at least /27, contained in its VNet, non-overlapping with the selected AKS Node subnet, and delegated to `Microsoft.App/environments`. Agent and Node subnet reads must return the requested resource ID. The Agent subnet's provisioning state is not required. New or unselected Agent subnets are not applicable; unrelated Node subnets are not compared. |

Determinate mandatory failures, including nonexistent references, incompatible configuration and missing required role assignments, block deployment and ARM what-if. Blocking errors group short, deduplicated reasons by resource category and link to the [hosting prerequisites](https://aka.ms/byo-aks-onboarding-prerequisites). These short reasons list only unmet or unverifiable requirements, without resource identifiers, actual values, or per-check descriptions. Unknown evidence is distinguished from explicitly disabled or incompatible settings. If the child-pool list cannot be read, `system-pool`, `agent-pool`, `agent-image`, and `agent-label` remain `UNVERIFIED`; a successfully read list with no required pools produces `FAIL`. Cluster-level checks still use the available cluster metadata. An unresolved local template-plan dependency records only its dependent check as `SKIPPED`, not `PASS`, retaining the resource ID or template/module position in the preflight evidence. Later independent checks still run, and other mandatory failures still block deployment.

Preflight returns blocking errors with their underlying causes. When reads, authentication, SDK client initialization, or evidence collection or parsing cannot complete, `Details` includes each available underlying error's complete text, with duplicate diagnostics removed. Confirmed unmet requirements retain their short reasons without these diagnostics. URL user information, query strings, and fragments are removed before errors leave BYO preparation. Preflight does not render check reports or publish them to command output, progress, or logs.

The error includes `requirements (https://aka.ms/byo-aks-onboarding-prerequisites)` as plain text in terminal, JSON, and log output.

On interactive terminals, provisioning updates its current progress line while preparing the template, checking AKS and supporting resources, checking required permissions, and resolving deployment identity and role bindings. During resource checks, that same line names the active reads or current validation. Concurrent reads are listed together and removed individually as they finish; finishing a read does not mean its checks passed. These messages identify current work, not successful check results.

Supplied Storage must have a successful provisioning state, StorageV2 kind, Hot tier, HNS disabled, HTTPS-only transport, and TLS 1.2 or later. When account properties are available, an omitted `isHnsEnabled` is treated as `false`. Missing HTTPS and TLS properties use the Storage API's documented defaults. Preflight does not change supplied Storage settings.

The three identity-role checks run only when the hosting-management identity, workload identity, and Storage are all supplied. In that case the template does not create these role assignments, and missing required roles block provision and preview:

| Check | Identity and target | Accepted built-in roles |
|---|---|---|
| `hosting-aks` | Hosting-management identity on AKS | Reader and Kubernetes Extension Contributor; Owner or Contributor can satisfy either requirement. |
| `hosting-federation` | Hosting-management identity on the workload identity | Managed Identity Federated Identity Credential Contributor, Owner, or Contributor. |
| `workload-blob` | Workload identity on Storage | Storage Blob Data Contributor or Storage Blob Data Owner; ordinary Owner and Contributor do not qualify. |

Assignments returned by the target scope's `atScope()` query, including inherited assignments, are accepted when the principal and role IDs match and `condition` is empty. Validation does not separately reject `conditionVersion` or delegated-managed-identity metadata, recheck scope ancestry, or infer equivalent permissions from custom roles or combinations of roles. Unreadable or incomplete assignment evidence blocks the checks.

A role-check `PASS` means a matching assignment with an accepted built-in role and no condition was found. It does not establish effective access: preflight does not evaluate deny assignments or execute the required operations. Actual operations may still be denied despite the matching assignment.

When any of the three supporting-resource selections is omitted, these role checks do not run. The built-in template instead creates all four standard role assignments: Reader and Kubernetes Extension Contributor on AKS, federation-management access on the workload identity, and Storage Blob Data Contributor on Storage. This can add grants on supplied resources without reconfiguring or recreating those resources. The deploying principal must be authorized to create the role assignments at each target scope and submit nested deployments (`Microsoft.Resources/deployments/write`) in the corresponding target resource groups, including the AKS resource group. Skipping existing role assignments does not skip their enclosing nested deployments or remove that deployment-permission requirement.

Previously ejected BYO AKS templates are not guaranteed compatible with these grant-creation rules. Regenerate the infrastructure with the current extension, or update the authorization modules to the current rules while preserving authored customizations; old authorization modules are not automatically migrated.

Before that deployment or preview, the provider reads existing assignments at the three target scopes and supplies lowercased `scope|principalId|roleGuid` keys through `byoAksExistingRoleAssignmentKeys`. Only unconditional assignments produce keys; each exact unconditional assignment is skipped regardless of its assignment name. When the selected identity's principal ID is known, a matching conditional assignment without matching unconditional evidence blocks preparation. The final command error names the managed identity category and required role whose assignment has a condition. A resource administrator must review and, if approved, remove the existing condition or replace the assignment with an unconditional grant; creating another assignment for the same principal, scope and role under a different ID conflicts with the existing assignment. azd does not modify existing conditions. Unrelated conditional assignments do not block this check. A new identity whose principal ID is not locally available retains ARM grant creation, but conditional assignments are never used to suppress it. Inherited assignments at a different scope and substitute roles do not suppress a standard assignment at the target. An initial 404 for an omitted target or a target whose creation/reference selection cannot be determined is allowed; other read failures or incomplete assignment data stop preparation rather than being treated as an empty list. When the target resource ID is known, its duplicate-assignment lookup runs even if its creation/reference selection cannot be determined. An unresolved target resource ID leaves its duplicate-assignment check `SKIPPED`; the lookup is skipped and the custom template retains its grant-creation behavior. Explicit key bindings retain normal parameter precedence.

Preflight reads supplied supporting resources for their applicable checks and reads selected identities when their metadata is needed for automatic deployment bindings. It does not issue identity or Storage resource GETs merely to check the existence of default supporting resources; ARM retains their ordinary creation/update path. Default-resource existence does not gate preparation, but a required principal binding needs readable metadata with a matching resource ID. The separate role-assignment queries described above still run when needed for deployment deduplication, including at default target scopes.

Preflight uses current Azure state, not a persisted deployment journal. With all three resources supplied, missing required roles block retries as well as initial deployment. With any selection omitted, retries retain the template's grant-creation path and refresh existing-assignment keys. Omitted Storage retains the deterministic `st<resourceToken>` name and ordinary ARM creation/update path even if it already exists; current existence does not convert it into a supplied reference or establish ownership.

Subscription responses are shared only within one preparation. Template scope resolution validates the actual returned ARM ID, while preflight independently validates the top-level owning `tenantId` for every relevant subscription. Each deployment or preview refreshes this evidence.

For both default and supplied supporting resources, preflight identifies resources from the actual compiled ARM template and merged parameters, including local nested modules, resolvable conditions, names, resource scopes, and the selected Agent subnet. Custom templates with multiple Foundry accounts select the target account from the `AZURE_AI_ACCOUNT_NAME` output before resolving its `ManagedCluster` hosting configuration; if the selected account or its hosting configuration cannot be uniquely resolved locally, preflight retains that uncertainty instead of falling back to another account. Lifecycle classification excludes same-type candidates whose known scopes cannot match the selected resource; unresolved names in those scopes do not affect its classification. Candidates with potentially matching or unresolved scopes retain their dependent uncertainty. It does not compare the template against a standard-template digest or substitute standard names for rewritten resources.

The local plan adapter is bounded, not a general ARM interpreter. Nested-deployment expression scope follows the containing template's `languageVersion`: `2.0` defaults to `inner`, while earlier templates default to `outer`. The adapter supports only inner-scoped evaluation, including the ARM 2.0 default; those nested templates use their own `deployment().name`. Ordinary `reference()` returns resource properties; `reference(..., 'Full')` returns the full resource shape. Runtime-only reference properties, unavailable linked templates, unexpanded `copy` comprehensions (such as variable, output, or property-level `copy` loops, named `copyIndex` overloads, or resource `copy` counts above 128), and other unsupported expressions remain unresolved; dependent checks are recorded as `SKIPPED`. Supported constant `uniqueString` and `guid` expressions use the existing azd-managed Bicep tool. Failures evaluating these functions, including Bicep download or execution failures, stop preparation for deployment and preview. Explicit deployment bindings (`kubeletObjectId`, `hostingPrincipalId`, `workloadPrincipalId`, `federatedIdentityRoleDefinitionId`, and `byoAksExistingRoleAssignmentKeys`) retain their normal precedence when an automatic binding cannot be resolved locally.

#### Legacy BYO AKS registry access

Upgrading or re-ejecting templates does not automatically revoke `AcrPull`
assignments previously created for the Foundry Project identity. ARM incremental
deployment leaves those assignments in place even though the current template
no longer creates them for BYO AKS. azd does not automatically delete or migrate
these legacy grants.

A resource administrator can review the registry's **Access control (IAM)** role
assignments in the Azure portal. Identify the Foundry Project's managed identity
principal ID and distinguish it from the selected AKS cluster's kubelet object ID.
Before removing an old Project `AcrPull` assignment, confirm its registry scope,
principal and role, verify that the kubelet has the required pull access, and
check that no other workload relies on the Project grant. Remove only the
specific assignment approved for removal; do not remove the Project identity
or registry connection, which remain necessary for project association and
binding recovery.

### Infrastructure layers

For projects that use `infra.layers`, declare exactly one layer with
`provider: microsoft.foundry` and leave the root provider available for the
other layers:

```yaml
infra:
  provider: bicep
  layers:
    - name: foundry
      path: infra/foundry
      provider: microsoft.foundry
```

When `azd ai project add --infra` is used with layers, infrastructure is
ejected into the Foundry layer's configured path and module. The root
`microsoft.foundry` provider cannot be combined with named layers.

When `project add` migrates a legacy Foundry service, retired
`network.mode`, `network.byo`, and `network.managed` fields are rejected
instead of being copied into the new project service. Rewrite the block using
the current `peSubnet` schema (and `agentSubnet` or `isolationMode` as needed)
before retrying.

## Project authoring

Add or adopt a Foundry project in the current azd workspace. If `azure.yaml`
is missing, the command first creates a minimal azd project:

```sh
azd ai project add
azd ai project deployment add --model <model-name>
azd provision
```

`project deployment add` creates the azd workspace and Foundry project
configuration when they are missing, then adds the deployment. In automation,
provide the project identity and Azure environment values required by
`project add`; incomplete non-interactive input fails before the deployment is
changed.

Managed deployment resolution requires one Azure location. Pass `--location`,
set `AZURE_AI_DEPLOYMENTS_LOCATION`, or set `AZURE_LOCATION`. Interactive runs
prompt for a location when none is configured; `--no-prompt` returns actionable
guidance instead of searching all subscription regions.

Use `--force` with an explicit `--project-id` or `--project-endpoint` when
replacing a different configured project. The command rejects `--force`
without an explicit target instead of silently ignoring the flag.

Use `--new-project` for greenfield setup instead of adopting a workspace
project endpoint or project ID:

```sh
azd ai project add --new-project
```

`--new-project` cannot be combined with `--project-id` or
`--project-endpoint`. If the environment already has a deployed registry
binding, repeating setup preserves that project identity. Use a new azd
environment to create another project.
Setup restores a missing subscription from the deployed project binding and
rejects a conflicting `AZURE_SUBSCRIPTION_ID` before changing configuration.

### Reuse an external container registry

This preview is **off by default**. Enable the shared process switch before
running either the projects or agents extension:

```sh
export AZD_ALPHA_ENABLE_FOUNDRY_ACR_REUSE=true
```

In PowerShell, use `$env:AZD_ALPHA_ENABLE_FOUNDRY_ACR_REUSE = 'true'`.
Set the same variable in each CI job that operates on the reused registry.
The switch uses `strconv.ParseBool`; `on` and `yes` do not enable it.
Core `azd config` alpha settings do not enable this preview. The evaluator
reads the current process, including values already injected by the azd host;
it does not open dotenv files itself.

With the switch off, reuse setup and all reuse lifecycle operations fail with
enablement guidance before changing project files, environment values, saved
context, or Azure resources. This includes **preview, down, recovery, and
eject**, even if the environment already has a reuse binding or unfinished
access cleanup and its legacy registry variables are absent. Re-enable the
switch to clean up; turning it off does not delete or convert ownership.
Ordinary automatic registry creation and existing project connection workflows
without new reuse intent remain available.

The source-build demand consistency correction is always on: a bare `image`
still requests automatic registry provisioning when package/deploy would build
from source. Without opt-in, fresh create returns normal outputs without a
binding-only project identity lookup, canonical binding config write, or new
mode write. Saved create bindings retain immutable identity validation and
maintenance. Recovered create ownership remains available for safe operations
without newly persisting or unsetting a transient binding while off. Ordered
BYO AKS cleanup retains verified create-mode registry evidence in its scoped
`extensions.ai-projects.accountPurge` record for teardown retries; provisioning
does not read that record as a canonical registry binding.

Legacy existing-project `reuse-connect` environments without canonical reuse
bindings or pending operations remain supported without the switch. Canonical
reuse and pending operations are checked before the existing-project exemption.
New greenfield reuse intent still requires opt-in.

Guards and lifecycle operations honor `--environment` (forwarded by the host
as `AZD_ENVIRONMENT`) before the saved default. Environment values, registry
bindings, and pending operations come from that same selected environment.
An unreadable explicit selection is an error, not a fallback to the default.

For greenfield reuse, project hooks also check `existingAcrResourceId` in the active on-disk
`main.parameters.json` or `main.bicepparam`, using the configured Foundry
path and module for a root or named layer. Removing environment aliases,
saved bindings, and pending state does not bypass this check. JSON values
use the host environment's `${VAR}` substitutions; `.bicepparam` takes
precedence and its expressions are resolved by Bicep. Disabled preflight
retains normal Bicep installation and module restoration. Dependency caches
may be populated before evaluation, but rejected reuse does not change
project files, environment/config values, saved context, or Azure resources.
Invalid parameters remain errors rather than being treated as non-reuse.

Provider initialization and `azd down` do not compile infrastructure.
Down checks recorded environment selectors, bindings, pending cleanup, and
recovered deployment facts instead of current parameter files. Recorded
reuse still requires the switch; a source-only selector that has not been
deployed does not block teardown. On-disk provisioning keeps automatic Bicep setup,
even while the preview is off.

The registry build validation rule reports the same enablement guidance
before registry lookups. The prepackage, preprovision, and predeploy hooks
enforce the gate independently of optional provision validation.

For source-built hosted agents in a new Foundry project, select an existing
Azure Container Registry by its full ARM resource ID:

```sh
azd ai project add --new-project --acr-resource-id "/subscriptions/<subscription-id>/resourceGroups/<external-resource-group>/providers/Microsoft.ContainerRegistry/registries/<registry-name>"
```

This is supported with Bicep only. The registry must be in the Foundry project's
subscription (`AZURE_SUBSCRIPTION_ID`) and outside every resource group managed
by azd, not just the Foundry group, because `azd down` deletes those groups.
`AZURE_RESOURCE_GROUP` does not identify every group an application template can
create. Reuse therefore requires Foundry-only infrastructure: a non-Foundry root
deployment or any non-Foundry infrastructure layer is rejected, even when the
registry is outside the groups named in environment values.
Cross-subscription registry reuse is not supported. You are responsible for
registry network connectivity and appropriate image push permissions.

An external source-build registry selection supports `agentHosting`. Before
provisioning, the provider checks the selected AKS kubelet identity for a matching
registry pull role assignment and creates a missing grant during ARM deployment.
Classic registries use `AcrPull`; ABAC registries use Container Registry Repository
Reader. New BYO AKS deployments grant pull access only to the kubelet identity;
ordinary Foundry hosting continues to use the Project identity. Existing Project
grants from older BYO AKS deployments are retained as described under
[legacy registry access](#legacy-byo-aks-registry-access). The Project connection
continues to use the Project identity as its Managed Identity credential and
retains the registry address and resource ID for discovery and binding recovery.
The connection does not itself grant registry access or supply the kubelet's credentials.
Existing registry networking is not modified, and the provider does not perform
a connectivity or image-pull test. You must make the registry reachable from AKS.
Creating missing grants requires role-assignment write permission and nested
deployment permission on the registry resource group.
When account network isolation is enabled, source builds require an explicitly
selected external registry; automatic registry creation is rejected before deployment.
With isolation disabled, both automatic creation and external reuse are supported.
This external source-build registry path applies to `microsoft.foundry` and Bicep. The BYO AKS Terraform MVP always creates its own Premium ACR for source builds and rejects `AZURE_CONTAINER_REGISTRY_RESOURCE_ID` or equivalent external source-build selection.
Re-eject existing BYO AKS Bicep templates to obtain the kubelet-only access
contract; older ejected templates are rejected when registry access is enabled.

On teardown, the external registry and pre-existing grants are retained. Only
verified environment-owned grants and their deployment records are removed.
If multiple environments share one AKS kubelet identity and registry, a grant
created by one environment may also be used by another; deleting the owning
environment can remove that shared access.

Embedded and currently generated ejected Bicep keep the
`microsoft.foundry` provider, which enforces the switch for provision, preview,
and down. **Manually changing `infra.provider` to core `bicep` is unsupported**:
its preview skips extension lifecycle hooks, so it is outside this enforcement
contract. Arbitrary direct Bicep/ARM execution is also outside the contract.
Do not change the provider to bypass the switch.

For an ABAC registry (`AbacRepositoryPermissions`), source-built hosted agents
must use local Docker builds with `docker.remoteBuild: false`. Hosted source
initialization normally enables remote builds unless network injection requires
local builds. The current ACR Quick Build request does not authenticate the
source registry, so ABAC external-registry reuse with
`docker.remoteBuild: true` is rejected before provisioning. Repository Writer
permission alone does not make that remote request supported. Use local Docker
with Repository Writer push permission, a prebuilt image, or a classic RBAC
registry instead. Code deployments, prebuilt images, and project-only selections
without source-build demand do not trigger this remote-build restriction.
The subscription and teardown-scope restrictions still apply to the selector.

An `image` value alone does not select a prebuilt deployment: source build is
the default, including with `--no-prompt`. To use an existing image, set
`docker.imagePassthrough: true` together with a nonempty image. Add
`registryConnectionId` when a private registry connection is needed; it also
requires `docker.imagePassthrough: true`. The legacy environment value
`AZD_AGENT_SKIP_ACR=true` also selects prebuilt deployment when the expanded
image is nonempty.

An authored service-level `docker` block takes precedence over the entire
`config.docker` block, including through `$ref`. In particular, an explicit
service-level `docker.remoteBuild: false` retains local builds even when
`config.docker.remoteBuild` is `true`.

The registry and its images remain externally owned and are retained by
`azd down`. Default and JSON output identify the selected registry and its
external ownership.

`project add --output json` includes an optional `containerRegistry` object
when a registry resource ID is available. Its `resourceId` is the registry ARM
ID. Its `externallyOwned` boolean is `true` for a reused registry or an
already-connected registry on an existing project, and `false` for a registry
managed by azd. Externally owned registries are retained by `azd down`.
The object is omitted when no registry is known. This is an additive change:
`schemaVersion` remains `1`, and existing fields retain their names and meanings.
JSON consumers should tolerate unknown optional fields.

Setting `AZURE_CONTAINER_REGISTRY_RESOURCE_ID` with `azd env set` selects the
same external-registry workflow and reports the same ownership. A registry
is not considered azd-managed merely because it is in the deployment resource
group. Existing azd-created registries retain their deployed binding or matching
legacy outputs; legacy ownership is verified against the previous Azure
deployment before provisioning or deleting the group. Unreadable environment
state or unverified ownership stops the operation instead of creating a
replacement registry.
For a deployed binding, `azd env refresh` also retains its registry ID,
endpoint, and connection when the latest deployment has empty registry
outputs. Refreshing does not change the binding or registry access.
Project-only provisioning retains an azd-created registry's name and the
verified nested creation deployment in root deployment tags. Recovery reads
that creation operation again; the tags alone never establish ownership.
Missing creation history blocks recovery and teardown rather than permitting
an unverified deletion.
An unused external-registry selection also survives refresh when the latest
deployment has empty registry outputs, even if a source-built agent was added
to `azure.yaml` after that deployment.
The external-registry build checks apply to `reuse-connect` selections, not
azd-created registries retained through a `create` binding or matching legacy
outputs. Managed registries can remain inside the Foundry resource group.
Legacy full outputs and partial-deployment project connections do not establish
registry ownership on their own: recovery requires a successful creation
operation for that exact registry in the environment's owning deployment
history, including nested deployments and all operation pages. Read operations
do not establish ownership and do not invalidate a successful creation operation
elsewhere in that history. Missing or ambiguous evidence stops
recovery and teardown before ownership is saved or resources or access grants
are deleted.

With an external registry selection, prompted subscription and location choices
are saved only after the final template, parameters, deployment scope, and
remote-build compatibility pass validation. Build demand is recomputed using
those prompted values, including environment-dependent service conditions.
This applies to embedded and on-disk Bicep, local and remote builds, JSON
parameter files, and `.bicepparam` files, including custom root and
infrastructure-layer routes. An invalid final selection leaves those choices
unpersisted.

On-disk Bicep registry/network compatibility is checked after merging authored
parameters and resolving effective template defaults. Registry selectors supplied
only in JSON, `.bicepparam`, or a template default are honored. Setting
`includeAcr` or `enableNetworkIsolation` to `false` in the effective deployment
parameters remains authoritative.
Registry access parameter declarations are matched ignoring case, including
the owned-grant recovery metadata, consistent with ARM parameter matching.
For BYO AKS, the provider resolves `acrPullPrincipalId` from the effective
`kubeletObjectId` binding, which must be a literal principal object ID GUID.
The registry binding retains the Project identity separately from the pull
identity. Provision and preview reject changes to an external registry's bound
pull identity rather than transferring an existing access operation.
When creating an ACR, a declared `enableNetworkIsolation` parameter must have a
literal boolean value for local compatibility checks; ARM expressions are not
evaluated locally.

Before provisioning, the flag overrides environment defaults and saves
`AZURE_CONTAINER_REGISTRY_RESOURCE_ID` with `AZD_FOUNDRY_ACR_MODE=reuse-connect`.
You can select a registry before adding agents; the selection remains pending
until a source-built agent requires it, including across project-only provisioning,
environment refresh, and teardown. Configured project or account names do not
discard an unused selection. Source initialization validates the selector and
rejects unknown application teardown scopes before changing files or environment
values.
Interactive setup validates the selection against the final chosen subscription
and planned teardown group before scaffolding a new project or environment.
The validated subscription is reused without a second selection prompt.
An explicit empty value,
an existing project selector, or a manifest containing only code, prebuilt-image, or
non-container agents is rejected. Without a selector, source builds continue
to create a registry automatically.
An unused `AZURE_RESOURCE_GROUP` value does not add a teardown group when only
a Foundry layer is configured.

Project-only Bicep eject retains the registry selection without writing an
`includeAcr: false` override. Adding a source-built agent later lets the provider
enable registry access from the new build demand. In an older project-only
parameters file, remove the generated `parameters.includeAcr` object if it only
reflects that earlier lack of demand. An intentional user-authored `false`
override remains authoritative.
That override controls infrastructure creation, not the service's build mode.
Remote source builds still validate the selected or bound registry's ABAC
compatibility when `includeAcr` is `false`.

Removing source-build demand does not release an existing registry binding.
Recovery can use the deployed project connection even when no azd-owned grants
exist. After a failed connection deployment, verified access-operation parameters
allow `azd down` to clean up owned grants before removing deployment evidence.
An unused selector with no connection or owned access operation remains pending.

Once a project has a deployed registry binding, registry migration is not
supported. Repeating setup with the same selection preserves the deployed
project identity and ownership whether ordinary project and registry ID outputs
are present or absent. Explicit `--project-id` or `--project-endpoint` adoption
cannot convert this environment's owned project to an existing-project target.
Bicep eject uses the binding's recorded registry ID when no registry
environment-variable reference is available. Use a new azd environment to choose
a different registry; do not clear internal mode or ownership state to bypass
this check.

Provisioning preview checks existing pull access using the same read-only access
plan as deployment. It does not create access grants or persist pending access
operations.

Registry access operations persist their role together with the ownership token.
If the permission mode changes before a retry, azd retires the previous operation
only after its deployments have completed and only removes grants with exact
ownership proof. It then plans a fresh operation for the current role.
If the mode changes during deployment, azd preserves the deployed grant's exact
ownership and verifies effective pull access before reporting success. Missing
access returns retry or cleanup guidance instead of a successful deployment
result; administrator-managed grants are not changed.
Re-eject older Foundry Bicep templates before provisioning an external registry
so their access-operation contract accepts the persisted role and owned-grant
recovery metadata.

If local registry lifecycle state is lost, azd can recover owned grants from
retained deployment access-operation metadata. Repeated provisioning retains
all owned grants, including earlier pull roles after a permission-mode change
and grants from before a project-only provision. Recovery verifies the registry,
project principal, role, and ownership marker before recording a grant.
An already-deleted grant still allows cleanup of its verified deployment records.
Recovered bindings are saved before cleanup even for azd-created registries or
when there are no owned grants. If the resource group is deleted but retirement
of the root deployment fails, the saved binding allows a retry without reading
the deleted project. Failure to save recovery state prevents destructive cleanup.
Mismatched or unreadable grant ownership stops teardown. Legacy deployments
without access-operation metadata do not authorize deleting registry grants.

If deployment fails or is canceled, resource-group and registry-access ownership
recovery are attempted independently. Recovery errors are reported without
preventing the other ownership record from being recovered.

Successful `azd down` also removes this environment's subscription-level Foundry
deployment record before clearing registry lifecycle state, so provisioning again
does not try to recover the deleted project. Failed cleanup preserves recovery
state for a retry. Removing the deployment record does not delete external
resources. Custom deployment roles must allow
`Microsoft.Resources/deployments/delete` at the project subscription scope.

To use an existing project in automation, initialize it with its full ARM
resource ID. This stores the project identity in the active azd environment
and allows managed deployment declarations to be reconciled:

```sh
azd ai project add --project-id "<project-resource-id>"
azd ai project deployment add --model <model-name>
```

Project selection resolves the endpoint from Azure Resource Manager rather than
assuming the account resource name is its DNS prefix. Azure custom subdomains
are supported for adoption and generated Bicep/Terraform infrastructure; arbitrary
domains and reverse proxies are not. Missing endpoint metadata falls back to the
account's custom subdomain, then its resource name; failed lookups and invalid
metadata remain errors, except one compatibility case: if account metadata is
forbidden (HTTP 403), the extension accepts a valid ARM-advertised endpoint
that still matches the selected project. Missing or invalid advertised
endpoints, and all other account lookup failures, remain errors.
`project deployment add` also verifies the configured endpoint against ARM
metadata, so custom subdomains remain valid when adding managed deployment
declarations. Rerunning `project add --project-id` for the same project repairs
stale endpoints without clearing registry or deployment bindings.
Selecting a different configured project clears the old project-bound state,
even when agent initialization has already saved the newly selected ARM ID.
Provisioning with resource declarations verifies that the endpoint belongs to
that ARM project before making changes; provider initialization remains offline.

For on-disk Bicep under `microsoft.foundry`, omitted `projectResourceId` and
`projectEndpoint` parameters default to the initialized environment values ahead
of template `defaultValue` entries, and explicit parameter values must resolve to
literal strings that still match the initialized project unless
`azd ai project add --project-id <resource-id>` is rerun. Exported Bicep also
includes a read-only identity-validation deployment that every resource-changing
module and supporting resource group depends on. A mismatch fails that deployment
before those resources are changed. Its deployment-history record can remain.

Teardown also verifies this identity before cleanup. If the project or account
has already been deleted, teardown leaves project connections untouched and
continues cleaning up only ownership-verified supporting resources. Other lookup
failures stop cleanup.

An endpoint-only project is suitable for configuration that does not manage
resources on the existing project. If managed deployments are already
declared, endpoint-only setup stops before clearing the project ID.
Use the full project resource ID before adding managed deployments.

To reconcile deployments or a pending container registry on an existing project, set the project's full ARM resource ID in the active azd environment:

```sh
azd env set AZURE_AI_PROJECT_ID "/subscriptions/<subscription-id>/resourceGroups/<resource-group>/providers/Microsoft.CognitiveServices/accounts/<account>/projects/<project>"
```

`azd ai agent init` sets this value when initialized against an existing project. An endpoint-only service with no resources to reconcile does not require it.

Split `host: azure.ai.connection` services are reconciled during deploy by the
`azure.ai.connections` extension, never by Project provisioning. This applies
to embedded templates and newly ejected Bicep/Terraform alike. Project synthesis
does not read Connection or Toolbox payloads, environments, or credentials.
The system ACR connection and generated system AppInsights connection remain
Project-owned.

### Breaking migration

Upgrade the related Foundry extensions together. On-disk Bicep whose compiled
template declares generic Foundry Connection resources (including inline nested
deployments) is rejected with migration guidance. Remove those resources, their
associated parameters and aggregate readiness outputs, or regenerate the IaC
after saving custom changes. Unrelated user-owned parameters named `connections`
or `connectionCredentials` are allowed and retain normal parameter substitution;
parameter names alone do not identify the removed Foundry contract. Linked
templates are not fetched or inspected by this validation.

Only generated system ACR and AppInsights connections with their expected name,
target, project identity, and resource ID wiring are exempt. Other `ContainerRegistry` connections,
including those using `ManagedIdentity`, belong in `azure.ai.connection` services.
Preserve that generated wiring when customizing ejected Bicep, or regenerate it.

Update previously ejected Terraform manually as well, including any
required state handoff to avoid destroying resources when removing declarations.
Extension upgrades do not automatically rewrite user-owned IaC.

Declare Connections and Toolboxes as independent services, keep Agent `uses`
dependencies, and run `azd deploy --all` after provisioning the Project. See the
[Connections migration guide](../azure.ai.connections/README.md#breaking-migration).

## Eject existing-project infrastructure

Generate editable infrastructure for an existing Foundry project with its full
ARM resource ID:

```sh
azd ai project add --project-id "<project-resource-id>" --infra
azd ai project add --project-id "<project-resource-id>" --infra=terraform
```

The default format is Bicep. The generated infrastructure references the
existing account and project without taking ownership of them. It manages only
declared model deployments, system ACR and explicitly enabled monitoring
connections, and any required registry or monitoring resources. Endpoint-only setup cannot eject infrastructure; rerun
`project add` with the full project resource ID.

When an agent needs a registry, ejection preserves the registry state selected
during initialization: it creates a registry when none exists, connects an
existing registry when needed, or references an existing project connection
without managing it. Terraform registry output is always named
`container-registry.tf`; Bicep uses `modules/container-registry.bicep`.
Greenfield ejection persists `AZD_FOUNDRY_ACR_MODE` in the azd environment.
On-disk Foundry initialization also records the mode for previously ejected
projects, preserving external registry reuse during provisioning and `azd down`.
Before writing generated files, existing registry endpoints are normalized to
remove URL credentials, query parameters, and fragments.

Project ejection does not read or emit split Connection payloads or credentials,
including values loaded from a local `$ref`. Keep those on `azure.ai.connection`
services, reconciled by the Connections extension during deployment.

Terraform ejection does not support private networking and cannot adopt a
registry already created by the `microsoft.foundry` provider. After ejection,
future `azd provision` runs use the generated files. To add another managed
model deployment after ejection, edit the generated Bicep
`<module>.parameters.json` or Terraform `<module>.tfvars.json` file directly,
then run `azd provision`; `project deployment add` does not update ejected
parameter files.

When provisioning reports insufficient Cognitive Services quota, check usage for the target region with
`az cognitiveservices usage list --location <region>` or request a quota increase in the Azure portal. If an
existing Foundry project should be reused instead, configure its endpoint and set `AZURE_AI_PROJECT_ID` to the
full project resource ID before retrying.

The `azd ai project set`, `show`, and `unset` commands manage the default Foundry project endpoint context. Use `azd ai project add` to author the project service in `azure.yaml`.

## Azure Policy model deployment checks

When targeting an existing Foundry project (`AZURE_AI_PROJECT_ID`), `azd provision` / `azd up` and `azd ai project deployment add` evaluate effective model deployments against the Cognitive Services account's ARM `evaluateDeploymentPolicies` endpoint before submitting deployment changes.

- **Blocking pre-checks (`provision`, `up`, `project deployment add`)**: Assignments with a `Deny` effect fail fast with a validation error (`model_blocked_by_policy`) and a Foundry Portal Govern deep link for the blocking assignment. Assignments with an `Audit` effect are treated as non-blocking. Transport, authentication, or service errors during preflight evaluation fail open so ARM remains the final authority.
- **Brownfield reconciliation warnings (`project add`)**: Adopting an existing project via `azd ai project add` evaluates reconciled and retained deployments and prints a non-blocking warning to `stderr` (suppressed when `--output` is `json` or `none`) if any deployment is denied by Azure Policy.
- **Opting out of client-side pre-checks**: Set `AZD_AI_AGENT_SKIP_POLICY_CHECKS=true` (or the legacy alias `AZD_AGENT_SKIP_POLICY_CHECKS=true`) in the active `azd` environment or OS environment:

  ```sh
  azd env set AZD_AI_AGENT_SKIP_POLICY_CHECKS true
  ```

  Values are parsed with `strconv.ParseBool`, and values set in the active `azd` environment take precedence over OS environment variables. Skipping client-side pre-checks only bypasses local preflight calls; server-side Azure Policy enforcement in ARM still applies during deployment.
