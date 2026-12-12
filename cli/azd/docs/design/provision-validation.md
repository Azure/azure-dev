# Provision Validation

Local provision validation is a client-side check that runs automatically before every `azd provision` deployment. It analyzes the compiled ARM template and a Bicep deployment snapshot to detect common issues — such as missing permissions.

## When It Runs

The validation pipeline executes inside `BicepProvider.Deploy()`, after the Bicep module has been compiled and parameters resolved, but **before** the template is sent to Azure for server-side validation or deployment.

```
azd provision
  │
  ├── Compile Bicep module  →  ARM template + parameters
  ├── ► Local provision validation  ← runs here
  │     ├── Parse ARM template (schema, contentVersion, resources)
  │     ├── Generate Bicep snapshot (resolved resource graph)
  │     ├── Analyze resources (derive properties)
  │     └── Run registered check functions
  ├── Server-side ARM preflight (Azure ValidatePreflight API)
  └── Deploy
```

The user can disable local provision validation by setting `validation.provision` to `"off"` in their azd user configuration:

```bash
azd config set validation.provision off
```

> **Note:** `validation.provision` controls only azd's *local* (client-side) provision
> validation described in this document. The separate `provision.preflight` config key
> controls the *server-side* ARM preflight call (`azd config set provision.preflight off`).
> The two are independent.

## Bicep Snapshots

Local provision validation depends on the `bicep snapshot` command (available in modern Bicep CLI versions). The snapshot produces a **fully resolved deployment graph**: all template expressions are evaluated, conditions are applied, copy loops are expanded, and nested deployments are flattened into a single flat list of predicted resources.

### Why Snapshots Instead of Manual Parsing

An ARM template as compiled by `bicep build` still contains unresolved expressions like `"[parameters('location')]"`, conditional resources, and nested deployment modules. Manually parsing these would require reimplementing the ARM expression evaluator. The Bicep snapshot command does this natively and returns the final, concrete set of resources that would be deployed.

Advantages of snapshots over manual template parsing:

| Aspect | Manual Parsing | Bicep Snapshot |
|---|---|---|
| Expression resolution | Not possible (e.g. `[concat(...)]`) | Fully resolved |
| Nested deployments | Must recursively extract | Flattened automatically |
| Conditional resources | Cannot evaluate `condition` expressions | Excluded when false |
| Copy loops | Cannot expand `copy` blocks | Expanded to individual resources |
| Resource IDs | Symbolic names only | Resolved resource IDs |

### How Snapshots Are Generated

1. **Determine and stage the parameters file.** If the module path is a `.bicepparam` file, azd reads it as the source input. Otherwise, azd generates a `.bicepparam` file from the resolved ARM parameters using `generateBicepParam()`. Snapshot always runs against a private copy in a dedicated owner-only temporary directory outside the project workspace. Local `using` paths are rewritten relative to the private copy; registry and template-spec references are preserved unchanged. Local `import ... from` and `extends` targets are rebased to preserve their original source locations. Literal file dependencies used by parameter-file functions such as `loadJsonContent()` and `loadTextContent()`, including calls inside string interpolations, are copied into the private directory with owner-only permissions, and only their path literals are rewritten.

2. **Build snapshot options and preserve project context.** The deployment target (`infra.Deployment`) provides scope information:
   - **Subscription-scoped deployments** → `--subscription-id` and `--location` flags.
   - **Resource-group-scoped deployments** → `--subscription-id` and `--resource-group` flags.
   - Snapshot runs with the original project directory as its working directory. The configuration discovered from the original parameter file is copied beside the staged input, rather than passed as a global `--config` override; source modules can therefore continue discovering their own configurations.
   - For `.bicepparam` inputs without `BICEP_PARAMETERS_OVERRIDES`, snapshot receives the same azd environment as `bicep build-params`, so `readEnvironmentVariable(...)` resolves consistently. When overrides are configured, azd generates a parameter file in the private directory from the resolved ARM parameters returned by `build-params`, because `bicep snapshot` does not apply `BICEP_PARAMETERS_OVERRIDES` itself. For `.bicep` inputs, azd likewise generates the parameter file from resolved deployment parameters. If overrides coincide with populated secure parameters, local snapshot validation is skipped rather than writing secret values to disk. The environment used by `build-params` is reused for snapshot evaluation; `AZURE_PRINCIPAL_ID` is injected during compilation when it is not already present, and snapshot does not resolve the principal again. Raw Bicep command output is excluded from debug logs because compiler diagnostics can contain environment-derived secrets. In debug mode, successful build and build-params commands retain warning diagnostic codes and source line/column only; diagnostic text and resolved values are not logged. On Windows, the private staging directory must be on the template's volume because Bicep requires a relative `using` path. azd checks the system temp and user-profile directories for a verified location on that volume; if none is available, set `AZD_BICEP_SNAPSHOT_TEMP_DIR` to an existing protected writable directory on the template volume.

3. **Invoke `bicep snapshot`.** The Bicep CLI generates a `<basename>.snapshot.json` file inside the private staging directory. Existing snapshot baselines are copied into that directory for validate mode and remain untouched in the workspace. azd reads the generated snapshot into memory and removes the private directory. The directory uses restrictive Unix permissions or a protected Windows DACL, so Bicep can safely reopen its output path without relying on mutable workspace ancestry or file locks.

4. **Parse the snapshot.** The JSON output contains a `predictedResources` array — each entry is a fully resolved resource with type, apiVersion, name, location, properties, and so on.

```
┌──────────────────────────┐
│  main.bicep              │
│  + parameters            │
└──────────┬───────────────┘
           │
    generateBicepParam()
           │
           ▼
┌──────────────────────────┐
│  validation-*.bicepparam  │  (temporary)
└──────────┬───────────────┘
           │
    bicep snapshot --subscription-id ... --resource-group ...
           │
           ▼
┌──────────────────────────┐
│  validation-*.snapshot.json│
│  {                       │
│    "predictedResources": │
│    [                     │
│      { type, name, ... } │
│      { type, name, ... } │
│    ]                     │
│  }                       │
└──────────────────────────┘
```

## Check Pipeline

The validation system uses a pluggable pipeline of check functions. Each check receives a `validationContext` containing:

- **`Console`** — for user interaction (prompts, messages).
- **`Props`** — derived properties from the resource analysis (e.g. `HasRoleAssignments`).
- **`ResourcesSnapshot`** — the raw JSON from `bicep snapshot`.
- **`SnapshotResources`** — the parsed `[]armTemplateResource` list from the snapshot.

Checks are registered via `AddCheck()` before calling `validate()`. They run in registration order. Each check is a `ProvisionValidationCheck{RuleID, Fn}`, where `Fn` returns:

- `nil` (or an empty slice) — nothing to report (check passed).
- `[]ProvisionValidationCheckResult`, each with a `Severity` (`ProvisionValidationCheckWarning` or `ProvisionValidationCheckError`) and a `Message`. A single check may emit multiple results.

### Adding a New Check

To add a new validation check:

```go
validator.AddCheck(ProvisionValidationCheck{
    RuleID: "some_provider_problematic_resource",
    Fn: func(ctx context.Context, valCtx *validationContext) ([]ProvisionValidationCheckResult, error) {
        // Inspect valCtx.SnapshotResources, valCtx.Props, etc.
        var results []ProvisionValidationCheckResult
        for _, res := range valCtx.SnapshotResources {
            if strings.EqualFold(res.Type, "Microsoft.SomeProvider/problematicResource") {
                results = append(results, ProvisionValidationCheckResult{
                    Severity: ProvisionValidationCheckWarning,
                    Message:  "This resource type requires additional configuration.",
                })
            }
        }
        return results, nil // empty slice = nothing to report
    },
})
```

### Built-in Checks

| Check | What It Does | Severity |
|---|---|---|
| Missing role assignment permissions | Checks `roleAssignments/write` permission when a snapshot assignment explicitly targets the deployment subscription. Diagnostic: `role_assignment_missing`. | Critical warning |
| Unverified role assignment scope | Reports assignments whose target scopes are not covered by the deployment-subscription permission lookup. Diagnostic: `role_assignment_scope_unverified`. | Warning |
| Conditional role assignment permissions | Warns when all roles granting the required permission have ABAC conditions. Diagnostic: `role_assignment_conditional`. | Warning |
| Reserved resource names | Checks predicted resource names against Azure's reserved-word restrictions. Diagnostic: `reserved_resource_name`. | Warning |
| AI model availability | Checks whether the requested model, SKU, and version exist in the deployment location's catalog. Diagnostic: `ai_model_not_found`. | Warning |
| AI model quota | Checks aggregate requested capacity against available quota in each deployment location. Diagnostic: `ai_model_quota_exceeded`. | Warning |

## UX Presentation

Results are displayed using the `ProvisionValidationReport` UX component (`pkg/output/ux/provision_validation_report.go`), which implements the standard `UxItem` interface. The report groups and orders findings: all warnings appear first, followed by all errors.

Regular warnings use `(!) Warning:`. The built-in missing-role-permission finding uses a bold yellow `(!) Critical warning:` heading only when a snapshot role assignment explicitly targets the subscription scope checked by the permission lookup. Matching subscription scopes is case-insensitive and ignores trailing slashes. A successful subscription check also covers resource-group and resource scopes beneath that subscription through RBAC inheritance. When the subscription check does not find permission, those child scopes produce a regular unverified-scope warning because a narrower assignment may still grant access. Cross-subscription, tenant, management-group, unresolved, and absent scopes always produce that regular warning because their permissions were not checked. The unverified-scope finding does not assert missing permissions or likely deployment failure. The lookup remains subscription-only, and Azure remains authoritative for other assignment scopes. A report containing both checked and unchecked assignment scopes can contain both a critical missing-permission finding and a regular unverified-scope finding. Critical warnings retain warning severity and labeled principal, subscription, and required-permission details: they are advisory, not blocking errors. Conditional-permission and extension findings remain regular warnings.

Warning details, suggestions, and reference links are indented four spaces relative to the heading. Warning blocks are separated by a blank line, and suggestions begin after a blank line. Warning-only reports end with a yellow total immediately above confirmation: `2 critical warnings found.` when all warnings are critical, `2 warnings found (1 critical).` for mixed warnings, or `2 warnings found.` for regular-only warnings. A single finding uses `1 critical warning found.` or `1 warning found.`.

Totals count findings in the current report, including critical warnings. They do not combine the provider-agnostic and Bicep validation phases or separate layers. Reports containing blocking errors cancel without a confirmation or a warning-only total. The existing JSON report envelope and warning/error counts are unchanged.

## Scenarios

### Scenario 1: No Issues Found

All registered checks pass. No output is printed from the validation step. The deployment proceeds directly to server-side validation and then Azure deployment.

```
Validating deployment (✓) Done:

Creating/Updating resources ...
```

### Scenario 2: Warnings Only

One or more checks return warnings but no errors. The warnings are displayed and the user is prompted with `Proceed with deployment anyway?`. When all warnings are regular, the default is **Yes** — pressing Enter continues deployment.

```
Validating deployment

(!) Warning: Insufficient quota for model "gpt-4o" (SKU: GlobalStandard) in eastus2
    Requested: 1000 · Available: 100

    Suggestion: Reduce the requested capacity to 100 or change your deployment location via azd env set AZURE_LOCATION <location>. You can also request a quota increase in the Azure portal.
    • https://learn.microsoft.com/azure/quotas/quickstart-increase-quota-portal

1 warning found.
? Proceed with deployment anyway? [Y/n]
```

When the report contains a critical missing-role-permission warning at a checked assignment scope, the prompt changes to `Deployment will likely fail. Proceed anyway?` with a bold yellow message. The `?` marker, `[y/N]` choices, and answer retain azd's standard blue prompt styling. The default is **No**, even when other regular warnings are also present:

```
Validating deployment

(!) Critical warning: Missing role assignment permissions
    Deployment will likely fail.
    Principal ID: principal-123
    Subscription: subscription-456
    Required permission: Microsoft.Authorization/roleAssignments/write

    Suggestion: Ensure you have the 'Role Based Access Control Administrator', 'User Access Administrator', 'Owner', or a custom role with 'Microsoft.Authorization/roleAssignments/write' assigned to your account.

(!) Warning: Another validation finding
    Supporting details from that finding.

2 warnings found (1 critical).
? Deployment will likely fail. Proceed anyway? [y/N]
```

An explicit **Yes** continues deployment despite any warning, including a critical warning. **No** cancels with exit code 0 (an intentional cancel, not a failure).

With `--no-prompt` (including automatically enabled non-interactive mode), critical warnings cancel provisioning with an error and exit code 1, not a success message. Resolve the critical warnings, or rerun interactively without `--no-prompt` to explicitly confirm deployment. Telemetry records `validation.provision.outcome=canceled_by_no_prompt`, distinct from an interactive No (`canceled_by_user`, exit code 0). Regular-only warnings still proceed. Provider-agnostic preview validation uses `Proceed with the preview anyway?`; Bicep preview does not add local validation checks.

Outside no-prompt mode, exhausted or invalid final piped input cannot silently accept the critical confirmation's default No: it produces a prompt error and exit code 1 (`error` telemetry outcome). A valid final `y`/`n` token, with or without a newline, is accepted; an entered empty line explicitly accepts the default. Regular confirmations retain their existing EOF default behavior.

### Scenario 3: Errors Only

One or more checks return errors. The errors are displayed and the deployment is **immediately canceled** — the user is not prompted. The CLI exits with a zero exit code.

```
Validating deployment

(x) Failed: critical configuration error detected in template

Validation detected errors, provisioning canceled.
```

Note: the exit code is **zero** because the provision validation **successfully** detected problems and intentionally canceled the deployment. This is not an unexpected internal failure — the CLI completed its task (validating and reporting errors) without encountering any execution errors itself.

### Scenario 4: Warnings and Errors

When the report contains both warnings and errors, warnings are listed first and errors second. Because errors are present the deployment is canceled immediately — the warning prompt is skipped.

```
Validating deployment

(!) Critical warning: Missing role assignment permissions
    Deployment will likely fail.
    Principal ID: principal-123
    Subscription: subscription-456
    Required permission: Microsoft.Authorization/roleAssignments/write

    Suggestion: Ensure you have the 'Role Based Access Control Administrator', 'User Access Administrator', 'Owner', or a custom role with 'Microsoft.Authorization/roleAssignments/write' assigned to your account.

(x) Failed: required parameter 'storageAccountName' is missing from
the deployment.

Validation detected errors, provisioning canceled.
```

### Scenario 5: Check Function Returns an Error

If a check function itself fails (returns a Go `error` rather than `[]ProvisionValidationCheckResult`), this is treated as an infrastructure failure. The CLI reports it as a hard error and exits with a non-zero code. This is distinct from a check returning a result with `ProvisionValidationCheckError` severity — that case means "we successfully detected a problem in the template", while an error return means "something went wrong while trying to run the check".

```
ERROR: local provision validation failed: validation check failed: <underlying error>
```

## Exit Code Behavior

The exit code distinguishes intentional interactive cancellation from failures that automation must not treat as successful provisioning.

An interactive No retains exit code 0. Critical warnings in no-prompt mode instead produce an error and exit code 1 because deployment cannot proceed without interactive confirmation. Failures in the validation machinery also produce a non-zero exit code. The existing exit-code-0 behavior for error-severity findings is unchanged by this critical-warning change.

| Outcome | Exit Code | Rationale |
|---|---|---|
| No issues | 0 | Deployment proceeds and succeeds. |
| Warnings only, user continues | 0 | User acknowledged warnings; deployment proceeds. |
| Warnings only, user declines | 0 | User chose to cancel; intentional, not a failure. |
| Critical warning, `--no-prompt` | 1 | Interactive confirmation is required; automatic cancellation must fail CI rather than report success. |
| Critical warning, exhausted stdin without a valid response | 1 | Missing confirmation input is a prompt failure, not an intentional user cancellation. |
| Regular warnings only, `--no-prompt` | 0 | Default Yes allows deployment to proceed. |
| Errors detected | 0 | Validation successfully detected problems and canceled provisioning. |
| Check function error | 1 | Internal failure running a check (the `validate` function returned a non-nil error). |

For parallel provisioning layers, intentional cancellation is successful only when every joined layer error is a validation-cancellation result. A real failure in any layer remains an error even when another layer cancels.
Cancellation is propagated before lifecycle wrappers run post-provision handlers or layer post-hooks, so those post actions do not execute when deployment was canceled during validation.

## File Layout

```
pkg/
├── infra/provisioning/bicep/
│   ├── provision_validation.go          # Core pipeline, ARM types, parseTemplate, analyzeResources
│   ├── provision_validation_test.go     # Unit tests for parsing, analysis, check pipeline
│   ├── role_assignment_check_test.go  # Tests for the role assignment check
│   ├── generate_bicep_param_test.go   # Tests for .bicepparam generation
│   └── bicep_provider.go          # validateProvision() integration, checkRoleAssignmentPermissions
├── infra/provisioning/
│   └── validation_dispatcher.go   # ValidationCheckDispatcher interface (DI decoupling)
├── output/ux/
│   ├── provision_validation_report.go        # ProvisionValidationReport UxItem
│   └── provision_validation_report_test.go   # Tests for ProvisionValidationReport
└── tools/bicep/
    └── bicep.go                   # Snapshot() method, SnapshotOptions builder
```

## Extension-Provided Checks

Extensions can contribute validation checks to the local provision validation
pipeline using the `validation-provider` capability. This allows extensions to
inspect the Bicep deployment data (ARM template, snapshot, parameters, location) and
return additional warnings or errors that are merged into the validation report.

### How It Works

1. The extension declares `validation-provider` in its `extension.yaml` capabilities.
2. During startup, the extension registers one or more checks with a `check_type`
   (e.g., `"arm-provision"`) and a stable `rule_id`.
3. When `BicepProvider.validateProvision()` runs, after the built-in checks complete,
   it dispatches to all extension-registered checks matching `check_type: "arm-provision"`.
4. Each extension check receives a context map with:
   - `resources_snapshot` — Bicep snapshot JSON (`predictedResources`)
   - `predicted_resources` — Parsed resource array from the snapshot
   - `arm_template` — Compiled ARM template JSON
   - `arm_parameters` — Resolved ARM parameters JSON
   - `env_location` — Azure location string
5. The extension returns `ValidationCheckResult` items (severity, message, suggestion, links)
   which are appended to the validation report.

### Extension Code Example

```go
// In your extension's listen command:
host := azdext.NewExtensionHost(azdClient).
    WithValidationCheck(azdext.ValidationCheckRegistration{
        CheckType: "arm-provision",
        RuleID:    "my_naming_rule",
        Factory: func() azdext.ValidationCheckProvider {
            return &MyNamingCheck{}
        },
    })

// The check implementation:
type MyNamingCheck struct{}

func (c *MyNamingCheck) Validate(
    ctx context.Context,
    valCtx *azdext.ValidationContext,
    req *azdext.ValidationCheckRequest,
) (*azdext.ValidationCheckResponse, error) {
    resources, err := valCtx.ParsePredictedResources()
    if err != nil || len(resources) == 0 {
        return &azdext.ValidationCheckResponse{}, nil
    }

    // Inspect resources, return results...
    return &azdext.ValidationCheckResponse{
        Results: results,
    }, nil
}
```

### Failure Handling

If an extension check returns an error (the `Validate` method fails), the error is
logged as a warning but does **not** block the deployment. Only the extension's
results are omitted. Built-in check failures still follow the standard error behavior
described above.

### Future Check Types

The `check_type` field is designed for extensibility. Two check types are
currently supported — `"arm-provision"` (Bicep-only, ARM-rich context) and
`"provision"` (provider-agnostic, lean context; see below). Future check types
(e.g., `"project-config"`, `"auth"`) can be added without changing the protocol.
Each check type defines its own context keys.

## Provider-Agnostic Provision Checks (`"provision"`)

The `"arm-provision"` dispatch above only runs for **Bicep**-provisioned
deployments, because its context is built from the compiled ARM template and
Bicep snapshot. Extensions that ship their own provisioning provider (e.g.
`microsoft.foundry`, the `demo` provider) — as well as the core Terraform
provider — never route through `BicepProvider`, so an `"arm-provision"` check
registered by such an extension would be dead code.

To let a check run **before provisioning regardless of the provider**, register
it under the `"provision"` check type instead. The provider-agnostic dispatch is
exposed as `provisioning.Manager.RunProvisionValidation()` and is invoked **once
per `azd provision` / `azd up`** by the command layer, before the layer
execution graph runs — not inside `Manager.Deploy()`/`Manager.Preview()`.
Multi-layer provisioning (`infra.layers[]`) runs each layer's `Deploy` through
its own `Manager` concurrently, so dispatching per-`Deploy` would fire the
checks — and any warning confirmation prompt — once per layer with an identical,
env-scoped context. Hoisting the call to the action guarantees a single
dispatch and a single prompt:

```
azd provision
  │
  ├── ► Provider-agnostic "provision" validation  ← runs once, all providers
  │        (provisionLayersGraph / up graph, before the layer graph)
  │
  ├── per-layer graph (may run layers concurrently)
  │     └── provider.Deploy()
  │           └── (Bicep only) "arm-provision" validation
  └── ...
```

On cancel (an error-severity finding, or a declined warning),
`RunProvisionValidation` returns `provisioning.ErrProvisionValidationCanceled`;
the action passes it through `wrapProvisionError`, which emits the shared
"Provisioning was cancelled." UX and maps it to `internal.ErrAbortedByUser`
(exit code 0). Any other error (a failure of the confirmation prompt itself) is
returned as-is, while a passing or skipped run returns `nil`. Both the deploy
and `--preview` paths route through the same single call.

### Lean, Provider-Agnostic Context

Because Terraform and extension providers do not produce an ARM template, the
`"provision"` context is intentionally lean and carries **no** template,
parameters, or resource snapshot. Each check receives:

- `env_name` — the azd environment name
- `subscription_id` — the target Azure subscription id
- `env_location` — the Azure location string
- `resource_group` — the target resource group name (empty for subscription-scoped)
- `target_scope` — `"subscription"` or `"resourceGroup"`

Typed accessors (`EnvName()`, `SubscriptionID()`, `EnvLocation()`,
`ResourceGroup()`, `TargetScope()`) are available on `azdext.ValidationContext`.

### Shared Behavior

The `"provision"` dispatch reuses the same machinery as `"arm-provision"`:
parallel dispatch, the uniform provision validation report, severity/cancel
semantics (WARNING prompts to continue; ERROR cancels with exit code 0), an
equivalent 60s dispatch timeout (`provisionValidationTimeout` in
`provision_validation.go`, mirroring the Bicep path's
`extensionValidationTimeout`), and the `validation.provision` config gate (`off`
disables both dispatch sites). Registration still requires the
`validation-provider` capability.

Both dispatch sites use the same warning layout, per-report totals, and confirmation
wording. Extension findings remain regular warnings and default to Yes. Only the
built-in Bicep missing-role-permission finding at a checked assignment scope sets critical warning metadata,
which changes that report's confirmation default to No, including with `--no-prompt`.

### Extension Code Example

```go
host := azdext.NewExtensionHost(azdClient).
    WithValidationCheck(azdext.ValidationCheckRegistration{
        CheckType: azdext.ValidationCheckTypeProvision, // "provision"
        RuleID:    "resource_group_location",
        Factory: func() azdext.ValidationCheckProvider {
            return &MyLocationCheck{}
        },
    })
```

### Registering Both Check Types

An extension can register **both** check types at once — they are independent and
both fire when applicable. The `microsoft.azd.demo` extension does exactly this as
a reference:

- `demo_warning` under `"arm-provision"` — inspects the Bicep snapshot; runs only
  for Bicep and is skipped gracefully when no snapshot is available.
- `demo_provision_warning` under `"provision"` — reads the lean provision context;
  runs before provisioning for every provider, including the demo provider.

Because registrations are keyed by `check_type` + `rule_id`, the same extension can
safely register a check under each type.
