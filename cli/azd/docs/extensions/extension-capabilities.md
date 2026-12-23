# Extension capabilities and providers

[Extension documentation](extension-framework.md) | [Architecture overview](../../../../docs/architecture/extension-framework.md)

Capabilities define what an extension can do in `azd`, such as handling lifecycle events, deploying services, or generating infrastructure. This page explains how to implement each capability, register it with the extension host, and declare it in `extension.yaml`.

## Capabilities

Extensions can provide different types of capabilities:

### Event handlers

Extensions can register handlers for project and service lifecycle events (e.g., `preprovision`, `prepackage`, `predeploy`). These handlers execute custom logic at specific points in the `azd` workflow. The `ExtensionHost` is the preferred way to wire handlers and manage the long-lived connection.

**Example:**
```go
host := azdext.NewExtensionHost(azdClient).
  WithProjectEventHandler(
    "preprovision",
    func(ctx context.Context, args *azdext.ProjectEventArgs) error {
      // Custom logic before provisioning
      return nil
    },
  ).
  WithServiceEventHandler(
    "prepackage",
    func(ctx context.Context, args *azdext.ServiceEventArgs) error {
      // Custom packaging logic
      return nil
    },
    nil,
  )

if err := host.Run(ctx); err != nil {
  return fmt.Errorf("failed to run extension: %w", err)
}
```

#### Command-level follow-up text

Successful beta project `post*` handlers may provide command-level guidance
by calling `CommandResult().SetFollowUp` with the invocation ID from
`EventsBeta()` before sending a completed project handler status.

azd appends committed text to the parent command's human-readable completion
message; JSON output is unchanged. Published extensions using this preview
API should set `requiredAzdVersion` to `>=1.35.0` for the current release
line. See [Project lifecycle follow-up](extension-sdk-reference.md#project-lifecycle-follow-up)
for beta stream subscription and host compatibility requirements, clearing contributions,
and how multiple handlers and workflow steps are resolved.

### Service target providers

Extensions can implement custom service targets that handle the full deployment lifecycle (package, publish, deploy) for specialized Azure services or custom deployment patterns. `ExtensionHost` handles registration and readiness by default.

**Recommended:**
```go
// Register a factory; the extension host creates a provider instance when needed
host := azdext.NewExtensionHost(azdClient).
  WithServiceTarget("customtype", func() azdext.ServiceTargetProvider {
    return project.NewCustomServiceTargetProvider(azdClient)
  })

// Run blocks until the azd server shuts down the connection
if err := host.Run(ctx); err != nil {
  return fmt.Errorf("failed to run extension: %w", err)
}
```

`WithServiceTarget` takes an `azdext.ServiceTargetFactory`, a `func() azdext.ServiceTargetProvider`, rather than a provider instance.

A service target provider must implement the `azdext.ServiceTargetProvider` interface:

```go
type ServiceTargetProvider interface {
    Initialize(ctx context.Context, serviceConfig *ServiceConfig) error
    Endpoints(ctx context.Context, serviceConfig *ServiceConfig, targetResource *TargetResource) ([]string, error)
    GetTargetResource(
        ctx context.Context,
        subscriptionId string,
        serviceConfig *ServiceConfig,
        defaultResolver func() (*TargetResource, error),
    ) (*TargetResource, error)
    Package(
        ctx context.Context,
        serviceConfig *ServiceConfig,
        serviceContext *ServiceContext,
        progress ProgressReporter,
    ) (*ServicePackageResult, error)
    Publish(
        ctx context.Context,
        serviceConfig *ServiceConfig,
        serviceContext *ServiceContext,
        targetResource *TargetResource,
        publishOptions *PublishOptions,
        progress ProgressReporter,
    ) (*ServicePublishResult, error)
    Deploy(
        ctx context.Context,
        serviceConfig *ServiceConfig,
        serviceContext *ServiceContext,
        targetResource *TargetResource,
        progress ProgressReporter,
    ) (*ServiceDeployResult, error)
}
```

### Metadata

Extensions with the `metadata` capability provide comprehensive metadata about their commands and configuration schemas. This enables:

- **CLI Help Integration**: Rich help text and usage information for extension commands
- **IntelliSense Support**: IDE autocompletion for extension flags and arguments
- **Configuration Validation**: JSON Schema-based validation for extension configuration
- **Environment Variable Documentation**: Clear documentation of environment variables used by the extension

When an extension with the `metadata` capability is installed, `azd` automatically invokes the extension's `metadata` command to fetch and cache command metadata.

**Implementing Metadata Support:**

**Step 1: Add the capability** to your `extension.yaml`:

```yaml
capabilities:
  - custom-commands
  - metadata
```

**Step 2: Create a hidden `metadata` command** that outputs JSON to stdout:

```go
func newMetadataCommand() *cobra.Command {
    return &cobra.Command{
        Use:    "metadata",
        Short:  "Generate extension metadata",
        Hidden: true,
        RunE: func(cmd *cobra.Command, args []string) error {
            rootCmd := cmd.Root()

            // Use the helper to generate metadata from Cobra commands
            metadata := azdext.GenerateExtensionMetadata(
                "1.0",           // schema version
                "my.extension",  // extension id (must match extension.yaml)
                rootCmd,
            )

            // Add configuration schemas (optional)
            metadata.Configuration = generateConfigurationMetadata()

            jsonBytes, err := json.MarshalIndent(metadata, "", "  ")
            if err != nil {
                return err
            }

            fmt.Println(string(jsonBytes))
            return nil
        },
    }
}
```

**Step 3: Define configuration schemas** using Go types with JSON schema tags:

```go
import (
    "github.com/azure/azure-dev/cli/azd/pkg/extensions"
    "github.com/invopop/jsonschema"
)

// Define configuration structures using Go types
type GlobalConfig struct {
    APIKey  string `json:"apiKey"  jsonschema:"required,description=API key,minLength=10"`
    Timeout int    `json:"timeout" jsonschema:"minimum=1,maximum=300,default=60"`
    Debug   bool   `json:"debug"   jsonschema:"description=Enable debug logging"`
}

type ProjectConfig struct {
    ProjectName string   `json:"projectName" jsonschema:"required,description=Project name"`
    Environment string   `json:"environment" jsonschema:"enum=dev,enum=staging,enum=prod"`
    Features    []string `json:"features"    jsonschema:"description=Enabled features"`
}

type ServiceConfig struct {
    Port     int               `json:"port"     jsonschema:"required,minimum=1,maximum=65535"`
    HostName string            `json:"hostName" jsonschema:"description=Service hostname"`
    Labels   map[string]string `json:"labels"   jsonschema:"description=Service labels"`
}

func generateConfigurationMetadata() *extensions.ConfigurationMetadata {
    return &extensions.ConfigurationMetadata{
        // Generate schemas automatically from Go types
        Global:  jsonschema.Reflect(&GlobalConfig{}),
        Project: jsonschema.Reflect(&ProjectConfig{}),
        Service: jsonschema.Reflect(&ServiceConfig{}),
        // Document environment variables
        EnvironmentVariables: []extensions.EnvironmentVariable{
            {
                Name:        "MY_EXT_API_KEY",
                Description: "API key for service integration",
                Example:     "sk-abc123xyz456",
            },
            {
                Name:        "MY_EXT_LOG_LEVEL",
                Description: "Logging verbosity level",
                Default:     "info",
                Example:     "debug",
            },
        },
    }
}
```

**Metadata Schema Structure:**

The metadata JSON includes:

- **`schemaVersion`**: Version of the metadata schema (e.g., "1.0")
- **`id`**: Extension identifier (must match `extension.yaml`)
- **`commands`**: Array of command definitions with:
  - `name`: Command path as array (e.g., `["demo", "context"]`)
  - `short`: Brief one-line description
  - `long`: Detailed description (markdown supported)
  - `usage`: Usage template string
  - `examples`: Example usages with description and command
  - `args`: Positional arguments with name, description, required flag
  - `flags`: Command flags with name, shorthand, type, default, and validValues. `valueOptional` marks a value-taking flag that can be used without an explicit value.
  - `subcommands`: Nested subcommand definitions
  - `hidden`, `aliases`, `deprecated`: Optional command metadata
- **`configuration`**: Optional configuration schemas:
  - `global`: JSON Schema for global-level configuration
  - `project`: JSON Schema for project-level configuration
  - `service`: JSON Schema for service-level configuration
  - `environmentVariables`: Array of environment variable documentation

**Pre-packaged Metadata:**

Extensions can include a pre-packaged `metadata.json` file in their distribution. If present in the extension directory, `azd` uses it directly instead of invoking the `metadata` command. This is useful for:

- Faster installation (no need to run the extension)
- Extensions in languages that have slower startup times
- Ensuring consistent metadata across installations

### Complete extension host builder pattern

The `ExtensionHost` provides a fluent builder API that allows you to register all extension capabilities in a single, unified pattern. This is the **recommended approach** for extension development as it handles all service registration, readiness signaling, and lifecycle management automatically.

**Complete Example - Registering All Extension Capabilities:**

```go
func newListenCommand() *cobra.Command {
    return &cobra.Command{
        Use:   "listen",
        Short: "Starts the extension and listens for events.",
        RunE: func(cmd *cobra.Command, args []string) error {
            // Create a new context that includes the azd access token.
            ctx := azdext.WithAccessToken(cmd.Context())

            // Create a new azd client.
            azdClient, err := azdext.NewAzdClient()
            if err != nil {
                return fmt.Errorf("failed to create azd client: %w", err)
            }
            defer azdClient.Close()

            // Register all extension capabilities using the builder pattern
            host := azdext.NewExtensionHost(azdClient).
                // Register a custom service target for specialized deployments
                WithServiceTarget("demo", func() azdext.ServiceTargetProvider {
                    return project.NewDemoServiceTargetProvider(azdClient)
                }).
                // Register a custom framework service for language support
                WithFrameworkService("rust", func() azdext.FrameworkServiceProvider {
                    return project.NewDemoFrameworkServiceProvider(azdClient)
                }).
                // Register project-level event handlers
                WithProjectEventHandler("preprovision", func(ctx context.Context, args *azdext.ProjectEventArgs) error {
                    fmt.Printf("Preparing provisioning for project: %s\n", args.Project.Name)
                    // Perform pre-provisioning logic
                    return nil
                }).
                WithProjectEventHandler("predeploy", func(ctx context.Context, args *azdext.ProjectEventArgs) error {
                    fmt.Printf("Preparing deployment for project: %s\n", args.Project.Name)
                    // Perform pre-deployment validation
                    return nil
                }).
                WithProjectEventHandler("postdeploy", func(ctx context.Context, args *azdext.ProjectEventArgs) error {
                    fmt.Printf("Deployment completed for project: %s\n", args.Project.Name)
                    // Perform post-deployment tasks (e.g., health checks, notifications)
                    return nil
                }).
                // Register service-level event handlers with optional filtering
                WithServiceEventHandler("prepackage", func(ctx context.Context, args *azdext.ServiceEventArgs) error {
                    fmt.Printf("Packaging service: %s\n", args.Service.Name)

                    // Access artifacts from previous phases
                    if len(args.ServiceContext.Build) > 0 {
                        fmt.Printf("Found %d build artifacts\n", len(args.ServiceContext.Build))
                    }

                    return nil
                }, nil). // No filtering - applies to all services
                WithServiceEventHandler("postpackage", func(ctx context.Context, args *azdext.ServiceEventArgs) error {
                    fmt.Printf("Package completed for service: %s\n", args.Service.Name)

                    // Check package artifacts
                    for _, artifact := range args.ServiceContext.Package {
                        fmt.Printf("Package artifact: %s\n", artifact.Path)
                    }

                    return nil
                }, &azdext.ServiceEventOptions{
                    // Optional: Filter to only handle specific service types
                    Host:     "containerapp",
                    Language: "python",
                })

            // Start the extension host - this blocks until shutdown
            if err := host.Run(ctx); err != nil {
                return fmt.Errorf("failed to run extension: %w", err)
            }

            return nil
        },
    }
}
```

**Key Benefits of the Builder Pattern:**

1. **Unified Registration**: Register all capabilities in one place
2. **Automatic Lifecycle Management**: ExtensionHost handles readiness signaling and shutdown
3. **Fluent API**: Chain multiple registrations for clean, readable code
4. **Type Safety**: Compile-time checking of provider interfaces
5. **Centralized Configuration**: All extension behavior defined in one location

**Extension Capabilities You Can Register:**

- **Service Target Providers**: Custom deployment targets (e.g., VMs, custom Azure services)
- **Framework Service Providers**: Language/framework-specific build and package logic
- **Project Event Handlers**: Project-level lifecycle events (preprovision, predeploy, etc.)
- **Service Event Handlers**: Service-level lifecycle events with optional filtering

**Event Handler Filtering:**

Service event handlers support optional filtering to only handle specific service types:

```go
WithServiceEventHandler("prepackage", handler, &azdext.ServiceEventOptions{
    Host:     "containerapp",  // Only handle Container App services
    Language: "python",        // Only handle Python services
})
```

<a id="capabilities-1"></a>

## Capability reference

### Current capabilities

The following lists the current capabilities available to `azd` extensions:

#### Extension commands (`custom-commands`)

> Extensions must declare the `custom-commands` capability in their `extension.yaml` file.

Extensions can register commands under a namespace or command group within `azd`.
For example, installing the AI extension adds a new `ai` command group.

#### Lifecycle events (`lifecycle-events`)

> Extensions must declare the `lifecycle-events` capability in their `extension.yaml` file.

Extensions can subscribe to project and service lifecycle events (both pre and post events) for:

- build
- restore
- package
- provision
- deploy

Your extension _**must**_ include a `listen` command to subscribe to these events.
`azd` will automatically invoke your extension during supported commands to establish bi-directional communication.

> [!NOTE]
> Provision lifecycle events (`preprovision`, `postprovision`) are **not** fired when running `azd provision --preview`.

#### Service target providers (`service-target-provider`)

> Extensions must declare the `service-target-provider` capability in their `extension.yaml` file.

Extensions can provide custom service targets that handle the full deployment lifecycle (package, publish, deploy) for specialized Azure services or custom deployment patterns. Examples include:

- Custom VM deployment targets
- Specialized container platforms
- Edge computing platforms
- Custom cloud providers

#### Framework service providers (`framework-service-provider`)

> Extensions must declare the `framework-service-provider` capability in their `extension.yaml` file.

Extensions can provide custom language and framework support for build, restore, and package operations. Examples include:

- Custom language support (Rust, PHP, etc.)
- Framework-specific build systems
- Custom package managers
- Specialized build toolchains

#### Provisioning providers (`provisioning-provider`)

> Extensions must declare the `provisioning-provider` capability in their `extension.yaml` file.

Extensions can provide a custom infrastructure provisioning experience as an alternative to the built-in Bicep and Terraform providers. Each provider is registered under a name (via `WithProvisioningProvider`) that must match the `infra.provider` value in `azure.yaml`. Examples include:

- Provisioning without an on-disk `infra/` directory (templates synthesized from `azure.yaml`)
- Custom deployment engines or resource orchestration
- Provider-managed state and outputs

A provisioning provider implements the full lifecycle (`Initialize`, `State`, `Deploy`, `Preview`, `Destroy`, `EnsureEnv`, `Parameters`, `PlannedOutputs`). Two aspects of its `State` method matter beyond `azd provision`/`up`:

- `azd env refresh` calls `State` to pull the latest deployment outputs into the local `.env`. Because `env refresh` is read-only and does not run infrastructure, `State` must read persisted deployment state on its own (for example, by querying the deployment in Azure) rather than depending on an on-disk template being compiled first.
- When no deployment exists yet, `State` should return an **empty** state result rather than an error, so `env refresh` can report that there is nothing to refresh yet and exit successfully instead of failing.

For a non-blocking warning during `Deploy`, `Preview`, or `Destroy`, send a
progress message prefixed with `Warning: `. The host prints it as a warning
instead of replacing the current spinner text. Other progress messages describe
the operation in progress.

> [!NOTE]
> Commands such as `azd env refresh` do not run the full extension lifecycle. When a project's `infra.provider` names an extension-provided provider, `azd` starts only that extension on demand to resolve the provider, then stops it once the operation completes.

#### Infrastructure generation providers (`infra-generation-provider`, beta)

Extensions can independently opt into `azd infra generate` by declaring the
`infra-generation-provider` capability and a `providers` entry with the same
type and provider name. Register an `azdext.BetaInfraGenerationProvider` through
`ExtensionHost.WithBetaInfraGenerationProvider`.

For `azd infra generate`, core starts only installed extensions declaring a
generation provider used by the project's infrastructure entries. This capability
alone does not start an extension for other commands. Already registered
generators are reused, and listeners started by generation remain running until
generation finishes.

The native beta-only `InfraGenerationService.Stream` carries registration and
generation requests/results. Generation takes an explicitly present
`InfraGenerateOptions` message containing `force`, matching `--force`. The
extension writes its sources within the project and returns a replacement
provider entry with its provider, path, module, and configuration. It does not
initialize provisioning, authenticate, or modify project configuration. Core
validates and saves the replacement entries after all generators succeed,
preserving their identity, hooks, and dependency edges. Extensions own overwrite
handling. The resources extension requires `--force` for existing destinations,
while built-in generation retains core's overwrite prompts. Failures are reported
explicitly, and files already written remain available. No completion callback is
sent.

See [Infrastructure generation](extension-sdk-reference.md#infrastructure-generation-beta)
for the SDK interface and host/version requirements.

#### Add providers (`add-provider`, beta)

Declare `add-provider` in `extension.yaml` to advertise add items through
`AddProviderService.Stream` in the `v1beta` contract. No `providers` entry is
required. The protocol is available in beta, but `azd add` does not route to
extension providers yet.

See [Add providers](extension-sdk-reference.md#add-providers-beta) for Go
registration examples.

#### Model Context Protocol server (`mcp-server`)

> Extensions must declare the `mcp-server` capability in their `extension.yaml` file.

Extensions can provide AI agent tools through the Model Context Protocol, enabling:

- Custom AI tools and integrations
- Specialized knowledge bases
- Azure service automation for AI agents
- Custom development workflows for AI-assisted development

#### Validation provider (`validation-provider`)

> Extensions must declare the `validation-provider` capability in their `extension.yaml` file.

Extensions can contribute validation checks to azd's validation pipeline. Currently
supported check types:

- **`arm-provision`** — Bicep-only checks run during `azd provision` before
  deployment. The extension receives the Bicep snapshot, ARM template, ARM
  parameters, and Azure location as context. These only fire for Bicep-provisioned
  deployments.
- **`provision`** — Provider-agnostic checks run immediately before provisioning,
  regardless of the provider (Bicep, Terraform, or extension-provided providers such
  as `microsoft.foundry` and `demo`). The context is lean — environment name,
  subscription id, location, resource group, and target scope — and carries **no**
  ARM template. Use this check type when your check must run for a non-Bicep provider.

Future check types (e.g., `project-config`, `auth`) can be added without protocol
changes.

**Example:**

```go
host := azdext.NewExtensionHost(azdClient).
    WithValidationCheck(azdext.ValidationCheckRegistration{
        CheckType: azdext.ValidationCheckTypeProvision, // provider-agnostic
        RuleID:    "my_location_rule",
        Factory: func() azdext.ValidationCheckProvider {
            return &MyLocationCheck{}
        },
    })
```

See [`provision-validation.md`](../design/provision-validation.md#extension-provided-checks)
for full details on the check interface and context keys.

### Future considerations

Future ideas include:

- Registration of pluggable providers for:
  - Infrastructure providers (e.g., Pulumi)
  - Source control providers (e.g., GitLab)
  - Pipeline providers (e.g., TeamCity)
---

## Deployment preview

`azd deploy --preview` asks each selected service's target to describe the
changes a deployment would make. Nothing is packaged, published, or deployed,
service targets are not initialized, and deploy hooks do not run. Services whose
host does not support preview are reported and skipped. The flag cannot be
combined with `--from-package` or `--timeout`.

Core built-in service targets resolve their Azure resource before generating the
preview. Extension service targets receive the effective service configuration
through the contract below and can perform their own read-only lookups as needed.

Extension service targets opt in through the **stable v1** contract, targeting
azd 1.37.0. Register the host with `ExtensionHost.WithServiceTargetPreview`
instead of `WithServiceTarget`, and implement `azdext.ServiceTargetPreviewProvider`
alongside `azdext.ServiceTargetProvider`:

```go
host.WithServiceTargetPreview("my.host", func() azdext.ServiceTargetProvider {
    return &MyProvider{}
})

func (p *MyProvider) Preview(
    ctx context.Context,
    serviceConfig *azdext.ServiceConfig,
) (*azdext.ServiceDeployPreviewResult, error)
```

`WithServiceTargetPreview` registers the host on the stable service target
stream exactly like `WithServiceTarget`, so normal deployments are unchanged.
It also registers the host on a dedicated v1 stream that carries only
`RegisterServiceTargetRequest` (with `supports_preview`) and the preview
request and response messages. Registration does not invoke the factory.
The preview registration is sent after the stable registration succeeds and is
best effort: azd versions without deployment preview reject it, and the service
target keeps working with preview reported as unsupported.

For each preview request the SDK creates a fresh provider from the factory and
calls only `Preview`; `Initialize` and the deployment instance cache are not used.
`Preview` must not build, package, publish, deploy, or persist deployment state.
`ServiceDeployPreviewResult` carries a human-readable `Message`, shown in text
output, and a `Data` struct, returned under `services.<name>.data` with
`--output json`. Redact secrets from both. Provider errors, missing `Preview`
implementations, and nil results fail the command.

New stable consumers must use the published SDK v1.37.0 or later and declare
`requiredAzdVersion: ">=1.37.0"`. Do not pin the target SDK until it is published.
The deprecated `WithBetaServiceTargetPreview`, `preview.ServiceTargetPreviewProvider`,
`BetaServiceTarget()`, and beta preview envelope/types remain source-compatible.
Already-built extensions still use the retained beta route, which delegates to
the same stable host implementation. No beta removal date is set.
See the [second graduation record](contract-versioning.md#october-2026-second-graduation-target-azd-1370)
for release and consumer migration tracking. Structured predeploy/postdeploy
messages graduate separately, targeting azd 1.40.0.
