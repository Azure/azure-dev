# Extension development

[Extension documentation](extension-framework.md) | [Architecture overview](../../../../docs/architecture/extension-framework.md)

Use this page as you write an extension's code. It covers supported languages, root commands, tracing, error reporting, and calling back into `azd` over gRPC.

## Developing extensions

The following guide will help you develop and ship extensions for `azd`.

### Prerequisites

1. [Create a fork](https://github.com/Azure/azure-dev/fork) of the `azure/azure-dev` repo for extension development.
2. Clone your forked repo or open in a codespace.
3. Navigate to the `cli/azd/extensions` directory in your favorite terminal.
4. Install the `azd` [Developer Extension](extension-developer-workflow.md#developer-extension)

### Supported languages

`azd` extensions can be built in any programming language but starter templates are included for the following:

- Go (Best support)
- Dotnet (C#)
- Python
- JavaScript
- TypeScript (Coming Soon)

Each language has different build times and integration capabilities:

| Language | Build Time | Platform Support | Integration Level |
|----------|------------|------------------|-------------------|
| Go       | Fast (~15s)| All platforms    | Full native support |
| Dotnet   | Medium (~60s)| All platforms  | Strong integration |
| Python   | Slower (~4m) | All platforms  | Good integration   |
| JavaScript| Medium (~90s)| All platforms | Basic integration  |

The build process automatically creates binaries for multiple platforms and architectures:
- Windows (AMD64, ARM64)
- Linux (AMD64, ARM64)
- macOS/Darwin (AMD64, ARM64)

> [!NOTE]
> Build times may vary depending on your hardware and extension complexity.

### Building a root command

Go extensions should build their cobra root command using `azdext.NewExtensionRootCommand`. The helper registers the flags and environment-variable handling that `azd` standardizes across all extensions, so extension authors do not need to declare them manually (and avoid name collisions with `azd`'s reserved global flags).

```go
import "github.com/azure/azure-dev/cli/azd/pkg/azdext"

func NewRootCommand() *cobra.Command {
  rootCmd, extCtx := azdext.NewExtensionRootCommand(azdext.ExtensionCommandOptions{
    Name:  "agent",
    Use:   "agent <command> [options]",
    Short: "Manage AI agents.",
  })

  rootCmd.AddCommand(newShowCommand(extCtx))
  // ... other subcommands
  return rootCmd
}
```

`NewExtensionRootCommand` automatically:

- Registers the standard persistent flags: `--debug`, `--no-prompt`, `-C/--cwd`, `-e/--environment`, `-o/--output`, plus the hidden `--trace-log-file` / `--trace-log-url` flags.
- Reads the matching `AZD_DEBUG`, `AZD_NO_PROMPT`, `AZD_CWD`, and `AZD_ENVIRONMENT` environment variables that `azd` sets when launching the extension, and applies them when the corresponding flag was not passed explicitly.
- Honors `--cwd`/`AZD_CWD` by changing the process working directory before the command runs.
- Extracts W3C trace context from `TRACEPARENT` / `TRACESTATE` and calls `azdext.WithAccessToken` so the command's `cmd.Context()` is ready to use with the gRPC client.

The returned `*ExtensionContext` is the recommended way to read these values inside subcommand `RunE` handlers — do not redeclare any of the standard flags on subcommands.

```go
type ExtensionContext struct {
  Debug        bool
  NoPrompt     bool
  Cwd          string
  Environment  string
  OutputFormat string
}
```

Pass `extCtx` into each subcommand factory and read from it inside `RunE`:

```go
func newShowCommand(extCtx *azdext.ExtensionContext) *cobra.Command {
  cmd := &cobra.Command{
    Use: "show",
    RunE: func(cmd *cobra.Command, args []string) error {
      if extCtx.NoPrompt {
        // skip interactive prompts
      }
      // use extCtx.Environment, extCtx.OutputFormat, etc.
      return nil
    },
  }
  return cmd
}
```

#### Per-subcommand flag options

The persistent `-o/--output` flag is shared across the whole command tree, but different subcommands often support different output formats (for example a `list` subcommand may support `json` and `table`, while a `version` subcommand only supports `json`). Use `azdext.RegisterFlagOptions` to declare the allowed values and per-command default for any inherited persistent flag without redeclaring it:

```go
listCmd := &cobra.Command{
  Use:  "list",
  RunE: runList,
}
azdext.RegisterFlagOptions(listCmd, azdext.FlagOptions{
  Name:          "output",
  AllowedValues: []string{"json", "table"},
  Default:       "json",
})
```

A single `RegisterFlagOptions` declaration drives all of the following:

- **Help text.** `myext list --help` renders the flag as `-o, --output string   The output format (supported: json, table) (default "json")`.
- **Metadata.** `azd ext metadata` (and the JSON snapshot extensions ship in their package) populates `flag.validValues` and `flag.default` for the subcommand from the same declaration.
- **Parse-time validation.** Invocations that pass an unsupported value (e.g. `myext list --output yaml`) are rejected by the SDK with a descriptive error before `RunE` runs.
- **Shell completion.** Tab-completing `myext list --output ` offers the registered allowed values.
- **Default substitution.** When the user does not pass `--output`, the SDK writes the per-command default into `extCtx.OutputFormat` before `RunE` runs, so subcommands can read `extCtx.OutputFormat` directly without their own resolution logic.

Sibling and parent commands continue to render the SDK default help text and behavior. The helper generalizes to any inherited persistent flag (passing the flag name as the second argument); it is most commonly used for `--output`.

### Distributed tracing

`azd` uses OpenTelemetry and W3C Trace Context for distributed tracing. `azd` sets `TRACEPARENT` in the environment when it launches the extension process.

The recommended approach is to use `azdext.Run`, which automatically creates a trace-aware context, injects the access token, reports structured errors, and handles `os.Exit`:

```go
func main() {
  azdext.Run(cmd.NewRootCommand())
}
```

For lifecycle-listener extensions, `azdext.NewListenCommand` sets up trace context and access token automatically within its handler.

> **Note:** `azdext.NewContext()` is deprecated. Use `azdext.Run` for custom-command extensions
> or `azdext.NewListenCommand`/`azdext.NewExtensionRootCommand` for lifecycle listeners.
> `NewContext` remains available for backward compatibility but new extensions should not use it.

To correlate Azure SDK calls with the parent trace, add the correlation policy to your client options:

```go
import "github.com/azure/azure-dev/cli/azd/pkg/azsdk"

clientOptions := &policy.ClientOptions{
    PerCallPolicies: []policy.Policy{
        azsdk.NewMsCorrelationPolicy(),
    },
}
```

### Invoking extension commands

When `azd` invokes an extension command, the following steps occur:

1. `azd` starts a gRPC server on a random port.
2. `azd` invokes your command, passing all arguments and flags:
    - An environment variable named `AZD_SERVER` is set with the server address and random port (e.g., `localhost:12345`).
    - An `azd` access token environment variable `AZD_ACCESS_TOKEN` is set which is a JWT token signed with a randomly generated key good for the lifetime of the command. The token includes claims that identify each unique extensions and its supported capabilities.
    - Additional environment variables from the current `azd` environment are also set.
3. The extension command can communicate with `azd` through [extension framework gRPC services](extension-grpc-services.md#grpc-services).
4. `azd` waits for the extension command to complete:
    - If the extension succeeds, `azd` exits with code `0`.
    - If the extension returns a positive exit code, `azd` reports the operation as an error and exits with the same code. For example, an extension can use code `2` for a quality gate breach and code `1` for an operational failure so scripts can distinguish them.
    - If invocation fails before an extension exit code is available, `azd` exits with code `1`.

Structured error reporting preserves the extension's exit code while providing diagnostics and telemetry classification. These exit-code rules apply to directly invoked extension commands, not lifecycle event handlers or service target providers.

To enable interaction with `azd` from within the extension, the extension must leverage a gRPC client and connect to the server using the address specified in the `AZD_SERVER` environment variable.

The gRPC client must also include an `authorization` parameter with the value from `AZD_ACCESS_TOKEN`; otherwise, requests will fail due to invalid authorization. Extensions must declare their supported capabilities within the extension registry otherwise certain service operations may fail with a permission denied error.

### Structured error reporting (custom commands)

For custom command execution, extensions can provide richer telemetry by reporting a structured error to
the azd host via the `ExtensionService.ReportError` gRPC call before exiting with a non-zero status code.

For Go extensions, the recommended approach is to use `azdext.Run`, which handles context creation, structured error
reporting, suggestion rendering, and `os.Exit` automatically:

```go
func main() {
  azdext.Run(cmd.NewRootCommand())
}
```

Alternatively, you can use `azdext.ReportError` directly for lower-level control
(note: `NewContext` is deprecated — prefer `Run` for new extensions):

```go
func main() {
  ctx := azdext.NewContext()  // Deprecated: prefer azdext.Run
  ctx = azdext.WithAccessToken(ctx)
  rootCmd := cmd.NewRootCommand()

  if err := rootCmd.ExecuteContext(ctx); err != nil {
    _ = azdext.ReportError(ctx, err)
    os.Exit(1)
  }
}
```

Use typed extension errors to control telemetry mapping:

```go
return &azdext.LocalError{
  Message:    "invalid configuration: missing required field 'name'",
  Code:       "invalid_config",
  Category:   "validation",
  Suggestion: "Ensure your azure.yaml has a 'name' field defined.",
}
```

```go
return &azdext.ServiceError{
  Message:     "request failed",
  ErrorCode:   "TooManyRequests",
  StatusCode:  429,
  ServiceName: "openai.azure.com",
  Suggestion:  "Wait a moment and retry the request, or increase your rate limit.",
}
```

Current telemetry result code conventions:

- Service errors: `ext.service.<service>.<statusCode>`
- Local domain categories:
  - `validation` -> `ext.validation.<code>`
  - `auth` -> `ext.auth.<code>`
  - `dependency` -> `ext.dependency.<code>`
  - `compatibility` -> `ext.compatibility.<code>`
  - `user` -> `ext.user.<code>`
  - `internal` -> `ext.internal.<code>`
- Unknown local categories fall back to `ext.local.<code>`.

#### Go

For extensions built using Go, the `azdext` package provides an `AzdClient` which acts as the gRPC client.

#### Other languages

For extensions authored in other programming languages, use the
[stable or beta gRPC proto files](contract-versioning.md) to generate clients
in your preferred language.

### How to set `azd` access token on requests

The following example shows how an outgoing Go context can be constructed with the `azd` access token.

```go
// WithAccessToken sets the access token for the `azd` client into a new Go context.
func WithAccessToken(ctx context.Context, params ...string) context.Context {
    tokenValue := strings.Join(params, "")
    if tokenValue == "" {
        tokenValue = os.Getenv("AZD_ACCESS_TOKEN")
    }

    md := metadata.Pairs("authorization", tokenValue)
    return metadata.NewOutgoingContext(ctx, md)
}
```

### How to call `azd` gRPC service

```go
// Create a new context that includes the azd access token
ctx := azdext.WithAccessToken(cmd.Context())

// Create a new azd client
// The constructor function automatically constructs the address
// from the `AZD_SERVER` environment variable but can be overridden if required.
azdClient, err := azdext.NewAzdClient()
if err != nil {
    return fmt.Errorf("failed to create azd client: %w", err)
}

defer azdClient.Close()

getProjectResponse, err := azdClient.Project().Get(ctx, &azdext.EmptyRequest{})
if err != nil {
    // No project found
    return err
}

// Print out the `azd` project name
fmt.Println(getProjectResponse.Project.Name)
```

### How to subscribe to lifecycle events

The following is an example of subscribing to project & service lifecycle events within an `azd` template.

In this example the extension is leveraging the `azdext.NewExtensionHost` constructor. This provides a fluent API to register event handlers, service target providers, and other extension capabilities in a unified way.

Other languages will need to manually handle the different message types invoked by the service.

```go
// Create a new context that includes the azd access token.
ctx := azdext.WithAccessToken(cmd.Context())

// Create a new azd client.
azdClient, err := azdext.NewAzdClient()
if err != nil {
    return fmt.Errorf("failed to create azd client: %w", err)
}
defer azdClient.Close()

// Create an extension host and register event handlers using the fluent API
host := azdext.NewExtensionHost(azdClient).
    WithProjectEventHandler("preprovision", func(ctx context.Context, args *azdext.ProjectEventArgs) error {
        // This is your event handler code
        for i := 1; i <= 20; i++ {
            fmt.Printf("%d. Doing important work in extension...\n", i)
            time.Sleep(250 * time.Millisecond)
        }

        return nil
    }).
    WithServiceEventHandler("prepackage", func(ctx context.Context, args *azdext.ServiceEventArgs) error {
        // Access service context with artifacts from previous phases
        fmt.Printf("Processing service: %s\n", args.Service.Name)

        // Check build artifacts from previous build phase
        if len(args.ServiceContext.Build) > 0 {
            fmt.Printf("Found %d build artifacts:\n", len(args.ServiceContext.Build))
            for _, artifact := range args.ServiceContext.Build {
                fmt.Printf("  - %s (kind: %s)\n", artifact.Path, artifact.Kind)
            }
        }

        // Check restore artifacts
        if len(args.ServiceContext.Restore) > 0 {
            fmt.Printf("Found %d restore artifacts:\n", len(args.ServiceContext.Restore))
            for _, artifact := range args.ServiceContext.Restore {
                fmt.Printf("  - %s\n", artifact.Path)
            }
        }

        // Perform your custom packaging logic here
        for i := 1; i <= 10; i++ {
            fmt.Printf("%d. Preparing package for %s...\n", i, args.Service.Name)
            time.Sleep(250 * time.Millisecond)
        }

        return nil
    }, &azdext.ServiceEventOptions{
        // Optionally filter your subscription by service host and/or language
        Host: "containerapp",
        Language: "python",
    }).
    WithServiceEventHandler("postdeploy", func(ctx context.Context, args *azdext.ServiceEventArgs) error {
        // Access deployment results
        fmt.Printf("Service %s deployment completed\n", args.Service.Name)

        // Check deployment artifacts
        for _, artifact := range args.ServiceContext.Deploy {
            if artifact.Kind == azdext.ARTIFACT_KIND_ENDPOINT {
                fmt.Printf("Service endpoint: %s\n", artifact.Path)
            } else if artifact.Kind == azdext.ARTIFACT_KIND_DEPLOYMENT {
                fmt.Printf("Deployment ID: %s\n", artifact.Path)
            }
        }

        return nil
    }, nil)

// Start the extension host
// This is a blocking call and will not return until the server connection is closed.
if err := host.Run(ctx); err != nil {
    return fmt.Errorf("failed to run extension: %w", err)
}

```

## Developer artifacts

`azd` uses versioned gRPC contracts for communication between core and
extensions. See [Extension contract versioning](contract-versioning.md) for
the stable and beta channel policy.

- Stable proto files @ [grpc/proto/azd/extensions/v1](../../grpc/proto/azd/extensions/v1/)
- Beta proto files @ [grpc/proto/azd/extensions/v1beta](../../grpc/proto/azd/extensions/v1beta/)
- Generation details @ [Extension protobuf contracts](../../grpc/README.md)

To regenerate the checked-in Go, Python, and JavaScript gRPC clients:

- Ensure Docker or WSL Containers is available.
- Run `go tool mage generateProtos` from `cli/azd`.

The Mage target runs the pinned protobuf toolchain in a container. See
[Extension protobuf contracts](../../grpc/README.md) for its generated
artifacts and the Buf compatibility checks.
