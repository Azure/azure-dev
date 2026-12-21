# Extension SDK reference

This document is the API reference for the `azdext` SDK helpers introduced in [PR #6856](https://github.com/Azure/azure-dev/pull/6856). These helpers eliminate boilerplate that every azd extension must otherwise implement manually, covering command scaffolding, MCP server construction, typed argument parsing, security policy, and service-target base implementations.

> **Package import:** `"github.com/azure/azure-dev/cli/azd/pkg/azdext"`

---

## Table of contents

- [Entry Point & Lifecycle](#entry-point--lifecycle)
  - [Run](#run)
  - [RunOption / WithPreExecute](#runoption--withpreexecute)
  - [Structured deploy messages](#structured-deploy-messages)
- [Command Scaffolding](#command-scaffolding)
  - [NewExtensionRootCommand](#newextensionrootcommand)
  - [ExtensionCommandOptions](#extensioncommandoptions)
  - [ExtensionContext](#extensioncontext)
  - [Command launch settings](#command-launch-settings)
  - [NewListenCommand](#newlistencommand)
  - [Project lifecycle follow-up](#project-lifecycle-follow-up)
  - [NewMetadataCommand](#newmetadatacommand)
  - [NewVersionCommand](#newversioncommand)
- [MCP Server Builder](#mcp-server-builder)
  - [NewMCPServerBuilder](#newmcpserverbuilder)
  - [MCPServerBuilder Methods](#mcpserverbuilder-methods)
  - [MCPToolHandler](#mcptoolhandler)
  - [MCPToolOptions](#mcptooloptions)
- [Typed Argument Parsing](#typed-argument-parsing)
  - [ToolArgs](#toolargs)
  - [ParseToolArgs](#parsetoolargs)
- [MCP Result Helpers](#mcp-result-helpers)
  - [MCPTextResult](#mcptextresult)
  - [MCPJSONResult](#mcpjsonresult)
  - [MCPErrorResult](#mcperrorresult)
- [MCP Security Policy](#mcp-security-policy)
  - [NewMCPSecurityPolicy](#newmcpsecuritypolicy)
  - [DefaultMCPSecurityPolicy](#defaultmcpsecuritypolicy)
  - [MCPSecurityPolicy Methods](#mcpsecuritypolicy-methods)
  - [SSRFSafeRedirect](#ssrfsaferedirect)
- [Service Target Providers](#service-target-providers)
  - [ServiceTargetProvider Interface](#servicetargetprovider-interface)
  - [BaseServiceTargetProvider](#baseservicetargetprovider)
- [Extension Host](#extension-host)
  - [NewExtensionHost](#newextensionhost)
  - [ExtensionHost Methods](#extensionhost-methods)
- [Infrastructure generation (beta)](#infrastructure-generation-beta)
- [Add providers (beta)](#add-providers-beta)
- [Client & Utilities](#client--utilities)
  - [AzdClient](#azdclient)
  - [ConfigHelper](#confighelper)
  - [TokenProvider](#tokenprovider)
  - [Logger](#logger)
  - [Output](#output)
  - [Runtime Utilities](#runtime-utilities)
    - [Shell Helpers](#shell-helpers)
    - [Tool Discovery Helpers](#tool-discovery-helpers)
    - [Interactive/TUI Helpers](#interactivetui-helpers)
    - [Atomic File Helpers](#atomic-file-helpers)
- [Error Handling](#error-handling)
  - [LocalError](#localerror)
  - [ServiceError](#serviceerror)
  - [ToolError](#toolerror)
  - [LocalErrorCategory](#localerrorcategory)

---

## Entry point & lifecycle

### Run

```go
func Run(rootCmd *cobra.Command, opts ...RunOption)
```

`Run` is the **recommended entry point** for all azd extensions. It handles the
full lifecycle that every extension needs:

1. Reads `FORCE_COLOR` environment variable and configures `color.NoColor`.
2. Silences cobra's built-in error output (extensions control error display).
3. Creates a context with OpenTelemetry trace propagation from `TRACEPARENT`/`TRACESTATE`.
4. Injects the gRPC access token via `WithAccessToken`.
5. Executes the cobra command tree.
6. On failure, reports the error to azd via gRPC `ReportError` for structured telemetry.
7. Displays the error and any suggestion text to stderr.
8. Calls `os.Exit(1)` on failure.

**Usage:**

```go
func main() {
    rootCmd := cmd.NewRootCommand()
    azdext.Run(rootCmd)
}
```

### Structured deploy messages

Service-level `predeploy` and `postdeploy` handlers can return structured,
non-blocking info and warning messages on the stable
`ServiceHandlerStatus.messages` field. Each message requires a kind and text,
and can include a suggestion and links.

Register a response handler on the extension host:

```go
host.WithServiceEventResponseHandler(
    "postdeploy",
    func(_ context.Context, args *azdext.ServiceEventArgs) (
        *azdext.ServiceEventResponse, error,
    ) {
        return &azdext.ServiceEventResponse{
            Messages: []*azdext.ServiceEventMessage{{
                Kind:       azdext.ServiceEventMessageKind_SERVICE_EVENT_MESSAGE_KIND_WARNING,
                Message:    "Review the service access policy.",
                Suggestion: "Update the policy before the next deployment.",
            }},
        }, nil
    },
    nil,
)
```

Structured messages target stable support in azd 1.40.0. Once published,
extensions that rely on them must use SDK v1.40.0 or later and set
`requiredAzdVersion: ">=1.40.0"`. Older hosts ignore the messages and
continue the deployment.

The SDK sends only valid messages. A nil message, an unspecified kind, empty
text, or a link without a URL is dropped and fails the handler with a
validation error. The host displays returned messages after the deployment
table and includes them in the `messages` array of deploy/up JSON results.
Messages returned alongside a handler error are retained, while the error
still fails the deployment. Use `WithServiceEventHandler` for other service
lifecycle events. Each event can have only one service handler across
`WithServiceEventHandler`, `WithServiceEventResponseHandler`, and
`WithBetaServiceEventHandler`.

`WithBetaServiceEventHandler` and the `BetaServiceEvent*` types are deprecated
but remain source-compatible and keep using the beta event stream. Migrate to
the stable API by replacing `BetaServiceEventResponse` with
`ServiceEventResponse`, `[]azdext.BetaServiceEventMessage` with
`[]*azdext.ServiceEventMessage`, and the beta kinds with the
`ServiceEventMessageKind_SERVICE_EVENT_MESSAGE_KIND_*` constants.
See the [gRPC services reference](extension-grpc-services.md#event-service)
for the host behavior and the demo implementation.

### RunOption / WithPreExecute

```go
type RunOption func(*runConfig)

func WithPreExecute(fn func(ctx context.Context, cmd *cobra.Command) error) RunOption
```

`WithPreExecute` registers a hook that runs **after** context creation but
**before** command execution. If the hook returns a non-nil error, `Run` prints
it and exits. This is useful for extensions that need special setup such as
dual-mode host detection or working-directory changes.

**Usage:**

```go
func main() {
    rootCmd := cmd.NewRootCommand()
    azdext.Run(rootCmd, azdext.WithPreExecute(func(ctx context.Context, cmd *cobra.Command) error {
        // Validate prerequisites
        if _, err := exec.LookPath("docker"); err != nil {
            return fmt.Errorf("docker is required: %w", err)
        }
        return nil
    }))
}
```

---

## Command scaffolding

### NewExtensionRootCommand

```go
func NewExtensionRootCommand(opts ExtensionCommandOptions) (*cobra.Command, *ExtensionContext)
```

Creates a root `cobra.Command` pre-configured for azd extensions. It
automatically:

- Registers azd's global flags (`--debug`, `--no-prompt`, `--cwd`,
  `-e`/`--environment`, `--output`).
- Reads `AZD_*` environment variables set by the azd framework.
- Sets up OpenTelemetry trace context from `TRACEPARENT`/`TRACESTATE` env vars.
- Calls `WithAccessToken()` on the command context.

The returned command has `PersistentPreRunE` configured to populate the
`ExtensionContext` before any subcommand runs.

**Usage:**

```go
rootCmd, extCtx := azdext.NewExtensionRootCommand(azdext.ExtensionCommandOptions{
    Name:    "my-extension",
    Version: "1.0.0",
    Short:   "My custom azd extension",
})

// Add subcommands
rootCmd.AddCommand(newServeCommand(extCtx))

azdext.Run(rootCmd)
```

### Command launch settings

An extension's command metadata can include a `launch` object to control only
how azd launches that command. Set `launch.noAzdEnvironment` to `true` for a
command that does not need the selected azd environment:

```json
{"name":["connection","add"],"launch":{"noAzdEnvironment":true}}
```

This is host-consumed JSON metadata, not an SDK helper. Extensions using a
released SDK without support for generating the object can add it in their
metadata command's JSON output. The settings apply to the marked command, not its
descendants. The host honors them starting with azd 1.37.0; extensions
that rely on skipping environment loading should require that host version.
Aliases on parent or child commands select the same metadata as their
canonical names.
Recognized azd global flags and their values may appear between command
segments without changing the selected launch settings. Resolution stops at
`--` or an unknown extension flag rather than treating its value as a command.

When `noAzdEnvironment` is `true`, azd skips loading the selected environment,
resolving its Key Vault references, and injecting its variables before starting
the extension. Inherited parent-process environment variables and azd
launch/protocol variables are still passed. Explicit Environment gRPC calls
are unaffected. Omitting `launch` or setting `noAzdEnvironment` to `false`
preserves the default environment loading, resolution, and injection.

### ExtensionCommandOptions

```go
type ExtensionCommandOptions struct {
    Name    string // Extension name (used as cobra Use field)
    Version string // Extension version
    Use     string // Overrides the default Use string (defaults to Name)
    Short   string // Short description
    Long    string // Long description
}
```

### ExtensionContext

```go
type ExtensionContext struct {
    Debug        bool   // --debug flag value
    NoPrompt     bool   // --no-prompt flag value
    Cwd          string // --cwd flag value
    Environment  string // -e/--environment flag value
    OutputFormat string // --output flag value
}

func (ec *ExtensionContext) Context() context.Context
```

`Context()` returns a `context.Context` with the tracing span and access token
already injected. Use this context for all downstream calls (gRPC, HTTP,
Azure SDK).

### NewListenCommand

```go
func NewListenCommand(configure func(host *ExtensionHost)) *cobra.Command
```

Creates the standard `listen` command for lifecycle-event extensions. The
`configure` callback receives an `ExtensionHost` to register service targets,
framework services, and event handlers before the host starts its gRPC listener.

If `configure` is nil, the host runs with no custom registrations.

**Usage:**

```go
rootCmd.AddCommand(azdext.NewListenCommand(func(host *azdext.ExtensionHost) {
    host.WithServiceTarget("myhost", func() azdext.ServiceTargetProvider {
        return &MyProvider{}
    })
    host.WithProjectEventHandler("preprovision", myHandler)
}))
```

### Project lifecycle follow-up

The preview API exposes generated clients rather than a project handler
wrapper. Use `client.EventsBeta().EventStream(ctx)` to open the beta
bidirectional stream, send a `SubscribeProjectEvent` message for a project
`post*` event, and wait for a matching `SubscribeProjectEventResponse`
before signaling `Extension().Ready`. A subscription error must prevent the
extension from becoming ready. Process each `InvokeProjectHandler` with its
`invocation_id`; while the handler is active, call:

```go
_, err := client.CommandResult().SetFollowUp(ctx, &v1beta.SetFollowUpRequest{
    InvocationId: invocation.GetInvocationId(),
    Text:         "Next: azd show",
})
```

Use an authenticated context for both RPCs. Handle the returned error before
replying with `ProjectHandlerStatus` on the stream, using the invocation
message's `request_id` for correlation. Handle stream errors and cancellation;
send status `completed` only when processing succeeds.

The first subscription selects the beta event stream mode. New clients must
set a nonempty `request_id` on that subscription, retain request IDs on later
subscriptions, and echo each project invocation's ID in its status message.
Request-ID mode rejects later subscriptions or project statuses without an
ID; service statuses continue to use service and event correlation. A first
subscription without `request_id` uses legacy stable-event behavior for
compatibility; that mode has no beta subscription acknowledgement or invocation
ID and cannot use the beta follow-up API.

The host stages the latest contribution for that invocation and commits it
only after a successful handler status. Failed, cancelled, disconnected, or
incomplete invocations are discarded. Call `SetFollowUp` with empty `Text`
to clear a contribution. Calls outside a project `post*` invocation return
an error. Stable `Events()` handlers and default language scaffolds do not
expose this preview capability.

This preview API requires an azd host that provides beta
`CommandResultService` and invocation IDs. For a published extension that uses
it, set `requiredAzdVersion` to the first released azd version containing
`CommandResultService`. For the current release line, use:

```yaml
requiredAzdVersion: ">=1.35.0"
```

This filters extension versions during install and update. It does not prevent
already-installed extensions or extensions from non-registry sources from
running on an older host. The beta subscription response confirms that the
host installed the handler; extensions using the raw beta client must wait
for that response before signaling `Ready`. A missing acknowledgement can
also indicate a slow host or connection; it does not by itself prove that
the host lacks support. See [Extension Resolution and
Versioning](./extension-resolution-and-versioning.md#azd-version-compatibility)
for the compatibility behavior.

The host appends committed text to the parent command's human-readable
completion message and combines contributions from multiple extensions in a
deterministic order. The text is not included in JSON output. Within a custom
workflow, a later command step replaces an earlier result from that extension.
Within one command, lifecycle events use the stable order restore, build,
package, provision, publish, deploy. Concurrent layers of the same event
resolve by stable layer identity, not completion time.

### NewMetadataCommand

```go
func NewMetadataCommand(
    schemaVersion, extensionId string,
    rootCmdProvider func() *cobra.Command,
) *cobra.Command
```

Creates the standard hidden `metadata` command that outputs extension command
metadata for IntelliSense/discovery. `rootCmdProvider` returns the root command
to introspect.

### NewVersionCommand

```go
func NewVersionCommand(extensionId, version string, outputFormat *string) *cobra.Command
```

Creates the standard `version` command. Pass a pointer to the output-format
string so JSON output is supported when `--output json` is used.

---

## MCP server builder

### NewMCPServerBuilder

```go
func NewMCPServerBuilder(name, version string) *MCPServerBuilder
```

Creates a new builder for an MCP (Model Context Protocol) server. The builder
provides a fluent API to configure tools, resources, rate limiting, security
policies, and instructions.

### MCPServerBuilder methods

| Method | Signature | Description |
|--------|-----------|-------------|
| `WithRateLimit` | `(burst int, refillRate float64) *MCPServerBuilder` | Configure a token-bucket rate limiter. `burst` = max concurrent requests; `refillRate` = tokens/second. |
| `WithSecurityPolicy` | `(policy *MCPSecurityPolicy) *MCPServerBuilder` | Attach a security policy and expose it through `SecurityPolicy`. Handlers must explicitly validate relevant arguments. |
| `WithInstructions` | `(instructions string) *MCPServerBuilder` | Set system instructions that guide AI clients on how to use the server's tools. |
| `WithResourceCapabilities` | `(subscribe, listChanged bool) *MCPServerBuilder` | Enable resource support. |
| `WithPromptCapabilities` | `(listChanged bool) *MCPServerBuilder` | Enable prompt support. |
| `WithServerOption` | `(opt server.ServerOption) *MCPServerBuilder` | Add a raw `mcp-go` server option for capabilities not directly exposed by the builder. |
| `AddTool` | `(name string, handler MCPToolHandler, opts MCPToolOptions, params ...mcp.ToolOption) *MCPServerBuilder` | Register a tool with the server. The handler receives parsed `ToolArgs` (not raw `mcp.CallToolRequest`). |
| `AddResources` | `(resources ...server.ServerResource) *MCPServerBuilder` | Register static resources. |
| `Build` | `() *server.MCPServer` | Create the configured MCP server. |
| `SecurityPolicy` | `() *MCPSecurityPolicy` | Return the configured security policy, or `nil`. |

`WithSecurityPolicy` does not automatically validate tool arguments. The
builder cannot identify which arguments contain URLs or file paths, so each
handler must retrieve the policy through `SecurityPolicy()` and explicitly call
`CheckURL` or `CheckPath` for every relevant argument.

**Usage:**

```go
mcpServer := azdext.NewMCPServerBuilder("my-ext", "1.0.0").
    WithRateLimit(10, 2.0).
    WithSecurityPolicy(azdext.DefaultMCPSecurityPolicy()).
    WithInstructions("Use these tools to manage Azure resources.").
    AddTool("list_resources", listHandler, azdext.MCPToolOptions{
        Description: "List Azure resources in a resource group",
    },
        mcp.WithString("resourceGroup", mcp.Required(), mcp.Description("Resource group name")),
        mcp.WithString("subscription", mcp.Description("Subscription ID")),
    ).
    Build()
```

### MCPToolHandler

```go
type MCPToolHandler func(ctx context.Context, args ToolArgs) (*mcp.CallToolResult, error)
```

Handler function for MCP tools. The `args` parameter provides typed access to
tool arguments (see [ToolArgs](#toolargs)).

### MCPToolOptions

```go
type MCPToolOptions struct {
    Description string
    Title       string
    ReadOnly    bool
    Idempotent  bool
    Destructive bool
}
```

| Field | Description |
|-------|-------------|
| `Description` | Human-readable description of what the tool does. |
| `Title` | Display title exposed through the MCP title annotation. |
| `ReadOnly` | Sets the MCP read-only hint, indicating that the tool does not modify its environment. |
| `Idempotent` | Sets the MCP idempotent hint, indicating that repeated calls with the same arguments have no additional effect. |
| `Destructive` | Sets the MCP destructive hint, indicating that the tool may perform destructive updates. |

---

## Typed argument parsing

### ToolArgs

Wraps parsed MCP tool arguments for typed, safe access. JSON numbers from MCP
requests arrive as `float64`; the `RequireInt`/`OptionalInt` methods handle
conversion automatically.

| Method | Signature | Description |
|--------|-----------|-------------|
| `RequireString` | `(key string) (string, error)` | Returns a string or error if missing/wrong type. |
| `OptionalString` | `(key, defaultValue string) string` | Returns a string or the default. |
| `RequireInt` | `(key string) (int, error)` | Returns an int or error if missing/wrong type. |
| `OptionalInt` | `(key string, defaultValue int) int` | Returns an int or the default. |
| `OptionalBool` | `(key string, defaultValue bool) bool` | Returns a bool or the default. |
| `OptionalFloat` | `(key string, defaultValue float64) float64` | Returns a float64 or the default. |
| `Has` | `(key string) bool` | True if the key exists in the arguments. |
| `Raw` | `() map[string]interface{}` | Returns the underlying argument map. |

### ParseToolArgs

```go
func ParseToolArgs(request mcp.CallToolRequest) ToolArgs
```

Extracts the arguments map from an MCP `CallToolRequest`.

**Usage:**

```go
func listHandler(ctx context.Context, args azdext.ToolArgs) (*mcp.CallToolResult, error) {
    rg, err := args.RequireString("resourceGroup")
    if err != nil {
        return azdext.MCPErrorResult("missing required argument: %v", err), nil
    }
    sub := args.OptionalString("subscription", "")
    limit := args.OptionalInt("limit", 50)

    // ... perform operation ...

    return azdext.MCPJSONResult(results), nil
}
```

---

## MCP result helpers

### MCPTextResult

```go
func MCPTextResult(format string, args ...interface{}) *mcp.CallToolResult
```

Creates a text-content `CallToolResult` using `fmt.Sprintf` formatting.

### MCPJSONResult

```go
func MCPJSONResult(data interface{}) *mcp.CallToolResult
```

Marshals `data` to JSON and creates a text-content `CallToolResult`. Returns an
error result if marshaling fails.

### MCPErrorResult

```go
func MCPErrorResult(format string, args ...interface{}) *mcp.CallToolResult
```

Creates an error `CallToolResult` with `IsError` set to `true`.

---

## MCP security policy

The `MCPSecurityPolicy` validates URLs and file paths used by MCP tool calls to
help mitigate SSRF, directory traversal, and data exfiltration. Handlers must
invoke the checks explicitly; attaching a policy does not inspect arguments or
configure an HTTP transport.

### NewMCPSecurityPolicy

```go
func NewMCPSecurityPolicy() *MCPSecurityPolicy
```

Creates an empty security policy. Chain methods to build up the desired rules.

### DefaultMCPSecurityPolicy

```go
func DefaultMCPSecurityPolicy() *MCPSecurityPolicy
```

Returns a policy with recommended defaults:

- Cloud metadata endpoints blocked (AWS, GCP, Azure IMDS).
- RFC 1918 private networks blocked.
- HTTPS required (except localhost/127.0.0.1).
- Common sensitive header names marked for callers to block or redact
  (`Authorization`, `Cookie`, `X-Api-Key`, etc.); the policy does not modify requests.

### MCPSecurityPolicy methods

| Method | Signature | Description |
|--------|-----------|-------------|
| `BlockMetadataEndpoints` | `() *MCPSecurityPolicy` | Block cloud metadata service endpoints (`169.254.169.254`, `fd00:ec2::254`, `metadata.google.internal`, etc.). |
| `BlockPrivateNetworks` | `() *MCPSecurityPolicy` | Block RFC 1918 private networks, loopback, link-local, CGNAT (RFC 6598), and deprecated IPv6 transition mechanisms. |
| `RequireHTTPS` | `() *MCPSecurityPolicy` | Require HTTPS for all URLs except `localhost`/`127.0.0.1`. |
| `RedactHeaders` | `(headers ...string) *MCPSecurityPolicy` | Mark header names for `IsHeaderBlocked`; callers must enforce blocking/redaction. |
| `ValidatePathsWithinBase` | `(basePaths ...string) *MCPSecurityPolicy` | Restrict file paths to the given base directories. Resolves symlinks and blocks `../` traversal. |
| `OnBlocked` | `(fn func(violation string)) *MCPSecurityPolicy` | Register a callback for blocked URL or path checks. The callback receives a human-readable violation for audit logging and must not block. |
| `CheckURL` | `(rawURL string) error` | Validate a URL against the policy. Returns `nil` if allowed. |
| `CheckPath` | `(path string) error` | Validate a file path against the policy. |
| `IsHeaderBlocked` | `(header string) bool` | Check if a header name is in the redacted set. |

**Usage:**

```go
policy := azdext.NewMCPSecurityPolicy().
    BlockMetadataEndpoints().
    BlockPrivateNetworks().
    RequireHTTPS().
    RedactHeaders("Authorization", "X-Custom-Secret").
    ValidatePathsWithinBase("/home/user/project")

if err := policy.CheckURL(userProvidedURL); err != nil {
    return azdext.MCPErrorResult("URL blocked by security policy"), nil
}
```

`CheckURL` resolves DNS at validation time, but does not validate or pin the
address used by a later HTTP connection. A hostname can resolve to a public
address during validation and a private address during dialing (DNS rebinding).
For requests, restrict destinations to fixed hosts whose service and DNS
administration you trust and prevent redirects from escaping that trust
boundary, as in the [walkthrough](extension-e2e-walkthrough.md#step-4-build-an-mcp-server-with-tools).
If arbitrary untrusted hosts must be supported, use a transport that validates
the actual dial addresses and connects only to those validated addresses;
`CheckURL` alone is insufficient. Policy errors can contain raw URLs, so do not
return or log them without removing embedded credentials, query strings, and
fragments.

### SSRFSafeRedirect

```go
func SSRFSafeRedirect(req *http.Request, via []*http.Request) error
```

An `http.Client.CheckRedirect` helper that checks redirect targets for SSRF. It
rejects redirects to cloud metadata endpoints, localhost, private or loopback
IP addresses, and hostnames that resolve to blocked addresses. It also rejects
HTTPS-to-HTTP downgrades, DNS resolution failures, and redirect chains of 10 or
more requests.

```go
client := &http.Client{
    Timeout:       10 * time.Second,
    CheckRedirect: azdext.SSRFSafeRedirect,
}
```

This helper neither checks the initial request nor pins dial addresses. Its DNS
checks have the same validation-to-dial race as `CheckURL`, and it does not enforce
a caller's trusted-host allowlist. It is not complete SSRF protection for
attacker-controlled hosts; use the same trusted-destination or validated-dial
transport boundary described above, including on every redirect.

---

## Service target providers

### ServiceTargetProvider interface

```go
type ServiceTargetProvider interface {
    Initialize(ctx context.Context, serviceConfig *ServiceConfig) error
    Endpoints(ctx context.Context, serviceConfig *ServiceConfig, targetResource *TargetResource) ([]string, error)
    GetTargetResource(ctx context.Context, subscriptionId string, serviceConfig *ServiceConfig, defaultResolver func() (*TargetResource, error)) (*TargetResource, error)
    Package(ctx context.Context, serviceConfig *ServiceConfig, serviceContext *ServiceContext, progress ProgressReporter) (*ServicePackageResult, error)
    Publish(ctx context.Context, serviceConfig *ServiceConfig, serviceContext *ServiceContext, targetResource *TargetResource, publishOptions *PublishOptions, progress ProgressReporter) (*ServicePublishResult, error)
    Deploy(ctx context.Context, serviceConfig *ServiceConfig, serviceContext *ServiceContext, targetResource *TargetResource, progress ProgressReporter) (*ServiceDeployResult, error)
}
```

### BaseServiceTargetProvider

```go
type BaseServiceTargetProvider struct{}
```

Provides **no-op default implementations** for all `ServiceTargetProvider`
methods. Extensions should embed this struct and override only the methods they
need.

**Usage:**

```go
type MyProvider struct {
    azdext.BaseServiceTargetProvider // embed defaults
    client *azdext.AzdClient
}

// Override only what you need
func (p *MyProvider) Package(ctx context.Context, sc *azdext.ServiceConfig,
    sctx *azdext.ServiceContext, progress azdext.ProgressReporter,
) (*azdext.ServicePackageResult, error) {
    progress.Report("Packaging...")
    // custom packaging logic
    return &azdext.ServicePackageResult{PackagePath: "/out/app.tar.gz"}, nil
}
```

---

## Extension host

### NewExtensionHost

```go
func NewExtensionHost(client *AzdClient) *ExtensionHost
```

Creates an `ExtensionHost` that manages service targets, framework services,
and event handlers. The host starts a gRPC listener and blocks until azd shuts
down the connection.

### ExtensionHost methods

| Method | Signature | Description |
|--------|-----------|-------------|
| `Client` | `() *AzdClient` | Returns the underlying gRPC client. |
| `WithServiceTarget` | `(host string, factory ServiceTargetFactory) *ExtensionHost` | Register a custom deployment target. |
| `WithServiceTargetPreview` | `(host string, factory ServiceTargetFactory) *ExtensionHost` | Register a deployment target and stable read-only preview; provider also implements `ServiceTargetPreviewProvider`. Targets azd 1.37.0. |
| `WithBetaServiceTargetPreview` | `(host string, factory ServiceTargetFactory) *ExtensionHost` | Deprecated beta preview registration; retained with the `preview.ServiceTargetPreviewProvider` interface. |
| `WithFrameworkService` | `(language string, factory FrameworkServiceFactory) *ExtensionHost` | Register a custom language/framework build service. |
| `WithBetaInfraGenerationProvider` | `(name string, provider BetaInfraGenerationProvider) *ExtensionHost` | Register a beta source generator that writes files and returns a replacement infrastructure entry. |
| `WithProjectEventHandler` | `(eventName string, handler ProjectEventHandler) *ExtensionHost` | Register a project-level lifecycle event handler. |
| `WithServiceEventHandler` | `(eventName string, handler ServiceEventHandler, options *ServiceEventOptions) *ExtensionHost` | Register a service-level lifecycle event handler (with optional filtering). |
| `Run` | `(ctx context.Context) error` | Start the host and block until shutdown. |

---

## Infrastructure generation (beta)

`InfraGenerationService` exists only in `contracts/v1beta` and is exposed by
`AzdClient.InfraGenerationBeta()`. Go extensions
register an `azdext.BetaInfraGenerationProvider` with
`host.WithBetaInfraGenerationProvider("resources", generator)` and declare both
the `infra-generation-provider` capability and a provider of that type and name
in their manifest. Generation does not require the provisioning capability.

```go
type BetaInfraGenerationProvider interface {
    Generate(context.Context, *v1beta.InfraGenerateRequest) (*v1beta.InfraGenerateResponse, error)
}
```

The request includes the project directory, infrastructure entry, planned
project-relative output directory, and an explicit `*v1beta.InfraGenerateOptions`.
Core uses `infra/<name>` (or `infra` for an unnamed entry) and ignores the
input entry's `path` when choosing the export destination. Extensions should
use the request's `output_path` as the destination. The directory name replaces
control characters and `<>:"/\|?*` with underscores and removes trailing periods and spaces.
On Windows, reserved device names are prefixed with `_` using Go's `filepath.IsLocal` check.
A name reduced to empty becomes `_`. The YAML entry name is unchanged.
Options are required, and the SDK rejects `nil`. Before invoking generators,
`azd infra generate` resolves providers and validates all extension entries.
Planned output directories must be distinct when compared case-insensitively,
regardless of the operating system.
For non-empty planned output folders, it then asks before overwriting. With
`--no-prompt`, those folders cause an error unless `--force` is set.
`options.force` is true if the user passed `--force` or approved the overwrite.
Extensions own file writes, path safety, and overwrite handling. They must not
silently overwrite existing files when `force` is false.
The resources extension refuses existing destinations with guidance to use
`--force`; it does not prompt. Built-in generation retains core's overwrite prompts.

`Generate` writes all sources before returning a required `entry`
(`v1beta.ProvisioningOptions`) describing the replacement `provider`, `path`,
`module`, and provider-specific `config`. The provider need not be Bicep.
An optional `name` must match the original entry. Runtime fields and returned
deployment-stack settings are rejected. Core preserves the original identity,
hooks, dependencies, and deployment stacks and applies the returned provider
fields after all generators succeed. Extensions must leave project configuration
unchanged and must not authenticate or initialize a provisioning provider.

Core validates replacement paths and project configuration, detects changes to
the original entries, and saves the replacements together while preserving
unrelated edits and YAML comments. On generation failure it does not replace
entries. Files already written by extensions are not rolled back if generation
or configuration saving fails. The response carries no file contents, and
there is no completion callback.

The SDK's host starts the stream before registration, registers handlers, and
waits for registration acknowledgment before signaling readiness. Core enforces
the installed extension's capability and declared provider ownership.

## Add providers (beta)

These excerpts use the beta SDK and protocol.

**`extension.yaml`** — no `providers` entry is required.

```yaml
capabilities:
  - add-provider
```

**`listen.go`** — register an interactive item with a handler of type `func(context.Context, string) error`.

```go
import (
    "context"

    "github.com/azure/azure-dev/cli/azd/pkg/azdext"
    "github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta"
)

func listen(ctx context.Context, host *azdext.ExtensionHost) error {
    items := []*v1beta.AddItem{
        {Id: "storage", DisplayName: "Storage account"},
    }
    host.WithBetaAddProvider("Data", items, addStorage)
    return host.Run(ctx)
}
```

`host.Run` registers the Add provider once on its stream. After azd acknowledges
registration, the listener serves Add items on that same stream alongside its
other configured capabilities, such as lifecycle event handlers or deployment
targets. For example, a request for `storage` calls `addStorage(ctx, "storage")`.

If azd returns gRPC `Unimplemented`, for example because the azd version does
not support the Add provider protocol, `host.Run` skips Add and continues with
its other configured capabilities. Any other registration error stops the listener.

An Add handler should return promptly when its context is canceled. If azd
does not receive an acknowledgment within the cancellation grace period, it
stops invoking that provider's Add items. The stream closes through normal RPC
teardown.

## Client & utilities

### AzdClient

```go
func NewAzdClient(opts ...AzdClientOption) (*AzdClient, error)
```

gRPC client connecting to the azd framework. Auto-discovers the socket via
`AZD_SERVER`. Provides typed accessors for all framework services:

| Accessor | Returns |
|----------|---------|
| `Project()` | `ProjectServiceClient` |
| `ProjectBeta()` | `v1beta.ProjectServiceClient` (preview) |
| `Environment()` | `EnvironmentServiceClient` |
| `UserConfig()` | `UserConfigServiceClient` |
| `Prompt()` | `PromptServiceClient` |
| `Deployment()` | `DeploymentServiceClient` |
| `Events()` | `EventServiceClient` |
| `EventsBeta()` | `v1beta.EventServiceClient` (preview) |
| `CommandResult()` | `v1beta.CommandResultServiceClient` (preview) |
| `Compose()` | `v1beta.ComposeServiceClient` (preview) |
| `InfraGenerationBeta()` | `v1beta.InfraGenerationServiceClient` (preview) |
| `Workflow()` | `WorkflowServiceClient` |
| `ServiceTarget()` | `ServiceTargetServiceClient` |
| `BetaServiceTarget()` | `v1beta.ServiceTargetServiceClient` (deprecated for deployment preview; use `ServiceTarget()`) |
| `FrameworkService()` | `FrameworkServiceClient` |
| `Container()` | `ContainerServiceClient` |
| `Extension()` | `ExtensionServiceClient` |
| `Account()` | `AccountServiceClient` |
| `AccountBeta()` | `v1beta.AccountServiceClient` (deprecated; use `Account()`) |
| `Ai()` | `AiModelServiceClient` |
| `Copilot()` | `v1beta.CopilotServiceClient` (preview) |
| `Telemetry()` | `TelemetryServiceClient` (stable since azd 1.36.0) |

Always call `defer client.Close()` after creation.

`ProjectBeta().Get()` can return a `google.rpc.ErrorInfo` status detail in the
`azd.project` domain. Extract it from the returned error with
`azdext.ProjectErrorReason(status.Convert(err))`:

- `PROJECT_NOT_FOUND`: project discovery found no project.
- `PROJECT_READ_FAILED`: project loading or conversion failed. Use the existing
  status message to diagnose the underlying failure.

The beta route is the opt-in; no request metadata is required. Stable
`Project().Get()` behavior is unchanged. The beta detail preserves the RPC
status code, message, and existing details. Older hosts may omit the detail.
A missing or unrecognized reason
is inconclusive; do not treat it as `PROJECT_NOT_FOUND`.

#### Service configuration persistence

Use existing `Project().AddService` to add or replace one complete service.
Use `SetServiceConfigValue`, `SetServiceConfigSection`, and `UnsetServiceConfig`
to update only managed fields of an existing service. Service names are literal
keys, including dots; the path within a service uses dot notation.

The host validates the resulting configuration, normalizes known path fields,
and atomically saves YAML without converting unrelated raw fields through
typed structs.
Untouched empty mappings, large integers, and literal environment templates
remain intact. Values explicitly sent through protobuf `Struct` still have
protobuf numeric precision limits; avoid reading and resending entire services
when updating a few fields. An empty section can be sent explicitly to persist
`env: {}`. Each mutation is locked separately; several RPCs are not one
transaction, and there is no snapshot precondition.

AddService's environment values retain their existing expanded-literal
semantics. Use a targeted service setter for raw `${VAR}` templates rather
than passing them as AddService environment literals.

`CommandResult()`, `Compose()`, `Copilot()`, `EventsBeta()`, and `ProjectBeta()`
are preview accessors. Import
`github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta` for their
request, response, and enum types. Beta-only methods and types are not
exposed through the stable `azdext` contract facade.

#### Graduated contract status

| Capability | Stable API | Stable since | Beta status | Minimum `requiredAzdVersion` |
|---|---|---|---|---|
| Extension usage telemetry | `Telemetry().ReportUsage`, `azdext.ReportUsageRequest/Response` | 1.36.0 | Service, method, and messages deprecated; route retained | `>=1.36.0` |
| Current Azure principal | `Account().GetCurrentPrincipal`, `azdext.GetCurrentPrincipalRequest/Response`, `azdext.PrincipalType` | 1.36.0 | Method, messages, enum, and `AccountBeta()` deprecated; route retained | `>=1.36.0` |
| Deployment preview | `WithServiceTargetPreview`, `azdext.ServiceTargetPreviewProvider`, `ServiceTarget().Stream`, stable preview messages and `supports_preview` | 1.37.0 (target) | Preview messages/fields and beta SDK helpers deprecated; route and Go source compatibility retained | `>=1.37.0` |
| Structured service deploy messages | `WithServiceEventResponseHandler`, `azdext.ServiceEventResponse`, `azdext.ServiceEventMessage`, `azdext.ServiceEventMessageKind`, `ServiceHandlerStatus.messages` | 1.40.0 (target) | Message fields, messages, enum, and beta SDK helpers deprecated; route and Go source compatibility retained | `>=1.40.0` |

The deployment preview graduation targets host and SDK 1.37.0; its
[audit](https://github.com/Azure/azure-dev/issues/10625) records actual release
completion. Use only a published SDK pin. Implement the stable optional provider
as `Preview(context.Context, *azdext.ServiceConfig) (*azdext.ServiceDeployPreviewResult, error)`.
The SDK creates a fresh provider without `Initialize` and uses a dedicated
stable stream; ordinary deployment behavior is unchanged. Migrate beta provider
signatures, imports, registration calls, mocks, and test servers together.
Deprecated beta clients and provider interfaces remain usable, including when
recompiling against the new SDK.

Upgrading to the 1.36.0 SDK intentionally changes `Telemetry()` from a beta to
a stable return type; replace `v1beta.ReportUsageRequest/Response` with
`azdext.ReportUsageRequest/Response` (or `contracts/v1` types), including mocks
implementing the shared Foundry telemetry `Client` interface. There is no
`TelemetryBeta()` accessor. Already-built beta extensions continue working
with new hosts, and extensions pinned to older SDKs are unaffected until they
upgrade. See [contract versioning](contract-versioning.md#october-2026-graduation-azd-1360)
for deprecated route retention and direct beta client construction.

#### AccountService

`Account().GetCurrentPrincipal(ctx, &azdext.GetCurrentPrincipalRequest{SubscriptionId: subscriptionID})` returns the current identity's `ObjectId` in the subscription's resource tenant and its `PrincipalType` enum. Use stable types from `azdext` or `contracts/v1`. Use both values for role assignments instead of decoding access tokens in the extension. The subscription ID is required, and no active environment is needed. Require azd 1.36.0 or later; the equivalent beta method and `AccountBeta()` accessor are deprecated.

See [GetCurrentPrincipal](extension-grpc-services.md#getcurrentprincipal) for the enum mapping, guest-user behavior, and host compatibility requirements.

#### TelemetryService

`Telemetry().ReportUsage(ctx, &azdext.ReportUsageRequest{EventName: "deploy.completed", Attributes: attributes})`
lets an authenticated extension report a named usage event. The runtime request
contains a bounded `map[string]string` of attributes and does not carry
classification, purpose, or endpoint metadata. Telemetry is available to
eligible official-registry installations.

For first-party extensions in this repository, that runtime wire shape does not
permit ad hoc attribute keys. Every attribute must be statically discoverable,
and its final `ext.*` name must have a reviewed `fields.AttributeKey`
declaration in `cli/azd/extensions/telemetry/fields.go`. The declaration supplies
the classification, purpose, and endpoint metadata enforced during repository
validation. See
[Declare and validate attributes](./extension-telemetry.md#declare-and-validate-attributes).

The host writes `extension.id`, `extension.version`, and `extension.source`
from the signed claims and the installed record, and `extension.event` from the
caller's event name, so an extension cannot assert which extension it is. Every
caller-supplied key is prefixed with `ext.` and can never overwrite a host
field. Accepted events are recorded on a dedicated `ext.usage` span that shares
the command's trace, so downstream queries join it to the originating command
on `operation_Id`. The runtime request cannot choose the span, classification,
purpose, hashing, or aggregation; first-party classification and purpose come
from the reviewed source declaration instead.

Two outcomes are not errors: a report from an extension installed from any
other source, and a report past the limit of 100 recorded events per `azd`
invocation. Both return a successful response with `Accepted` set to `false`,
so the same code path runs during local development and in production. Run
`azd --debug` to see which applied.

```go
resp, err := client.Telemetry().ReportUsage(ctx, &azdext.ReportUsageRequest{
    EventName:  "deploy.completed",
    Attributes: map[string]string{"deploy.mode": "container"},
})
if err != nil {
    log.Printf("telemetry unavailable: %v", err)
} else if !resp.Accepted {
    log.Printf("telemetry was not accepted by the azd host")
}
```

The host bounds shape only: at most 32 attributes, event name and keys at most
128 UTF-8 bytes, and values at most 512 UTF-8 bytes. It does not inspect what a
value means, so keeping values low cardinality and free of customer content is
the extension author's responsibility. See
[Extension Telemetry](./extension-telemetry.md) for the full rules and review
process.

For a published extension version that depends on this service, set
`requiredAzdVersion` to the first azd release that includes the stable `TelemetryService`.
This is the normal compatibility mechanism used when resolving installs and
updates:

```yaml
requiredAzdVersion: ">=1.36.0"
```

The call remains best-effort for already-installed extensions and extensions
from non-registry sources, which may still run on an older host and receive
`Unimplemented`. Treat any failure as a no-op and never let it change command
behavior. Report an event immediately after the fact it represents is known,
rather than waiting until the command completes, so a later unrelated failure
does not lose the signal.

#### Foundry telemetry reporter

Microsoft Foundry extensions should use the shared reporter from
`pkg/foundry/telemetry` instead of repeating generated-client error handling in
each independently released extension:

```go
import "github.com/azure/azure-dev/cli/azd/pkg/foundry/telemetry"

reporter := telemetry.NewReporter(client.Telemetry(), nil)
reporter.Report(ctx, telemetry.Event{
    Name: "deploy.completed",
    Attributes: map[string]string{
        "deploy.mode": "container",
    },
})
```

The reporter applies a one-second timeout, never retries, and never returns an
error to product code. Rejected reports, unavailable hosts, and transport
failures cannot change command behavior. Debug diagnostics contain only the
event name and gRPC status code, never attribute values or raw transport error
details.

The shared reporter owns transport behavior only. Event names, attribute keys,
and bounded values remain owned and reviewed by each Foundry extension. Use
`telemetry.Options` to provide a shorter timeout or an `azdext.Logger` in tests.

### ConfigHelper

```go
func NewConfigHelper(client *AzdClient) (*ConfigHelper, error)
```

Provides read/write access to azd user and environment configuration:

| Method | Description |
|--------|-------------|
| `GetUserString(ctx, path)` | Read a string from user config. |
| `GetUserJSON(ctx, path, out)` | Unmarshal user config into a struct. |
| `SetUserJSON(ctx, path, value)` | Write a value to user config. |
| `UnsetUser(ctx, path)` | Remove a user config key. |
| `GetEnvString(ctx, path)` | Read a string from env config. |
| `GetEnvJSON(ctx, path, out)` | Unmarshal env config into a struct. |
| `SetEnvJSON(ctx, path, value)` | Write a value to env config. |
| `UnsetEnv(ctx, path)` | Remove an env config key. |

Utility functions:

- `MergeJSON(base, override)` — Shallow-merge two JSON maps.
- `DeepMergeJSON(base, override)` — Deep recursive merge.
- `ValidateConfig(path, data, validators...)` — Validate config data.
- `RequiredKeys(keys...)` — Returns a `ConfigValidator` that checks for required keys.

### TokenProvider

```go
func NewTokenProvider(ctx context.Context, client *AzdClient, opts *TokenProviderOptions) (*TokenProvider, error)
```

Obtains Azure access tokens for authenticated API calls. Implements
`azcore.TokenCredential` semantics.

| Method | Description |
|--------|-------------|
| `GetToken(ctx, options)` | Returns an `azcore.AccessToken`. |
| `TenantID()` | Returns the resolved tenant ID. |

### Logger

```go
func NewLogger(component string, opts ...LoggerOptions) *Logger
```

Structured logging with component tagging, backed by `slog`:

| Method | Description |
|--------|-------------|
| `Debug(msg, args...)` | Log at DEBUG level. |
| `Info(msg, args...)` | Log at INFO level. |
| `Warn(msg, args...)` | Log at WARN level. |
| `Error(msg, args...)` | Log at ERROR level. |
| `With(args...)` | Create a child logger with additional fields. |
| `WithComponent(name)` | Create a child logger for a sub-component. |
| `WithOperation(name)` | Create a child logger tagged with an operation name. |
| `Slogger()` | Return the underlying `*slog.Logger`. |

Call `azdext.SetupLogging(LoggerOptions{Debug: true})` during initialization to
configure the global log level.

### Output

```go
func NewOutput(opts OutputOptions) *Output
```

Format-aware output (text or JSON):

| Method | Description |
|--------|-------------|
| `IsJSON()` | True if output format is JSON. |
| `Success(fmt, args...)` | Print a success message (green). |
| `Warning(fmt, args...)` | Print a warning (yellow). |
| `Error(fmt, args...)` | Print an error (red). |
| `Info(fmt, args...)` | Print informational text. |
| `Message(fmt, args...)` | Print plain text. |
| `JSON(data)` | Marshal and print JSON. |
| `Table(headers, rows)` | Print a formatted table. |

### Runtime utilities

These helpers are intended to remove common extension boilerplate for shell execution, tool checks, TTY detection, and safe file writes.

#### Shell helpers

| API | Description |
|-----|-------------|
| `DetectShell()` | Detects the current shell using `SHELL`, `PSModulePath`, `ComSpec`, then platform defaults. |
| `ShellCommand(ctx, script)` | Builds an `exec.Cmd` using detected shell conventions (`cmd /C`, `pwsh -Command`, `<shell> -c`). |
| `ShellCommandWith(ctx, info, script)` | Same as `ShellCommand` but uses explicit `ShellInfo` for deterministic behavior/testing. |
| `IsInteractiveTerminal(f)` / `IsStdinTerminal()` / `IsStdoutTerminal()` | Terminal detection helpers. |

#### Tool discovery helpers

| API | Description |
|-----|-------------|
| `LookupTool(name)` | Looks up tools on `PATH` and also checks the current project directory for local wrappers (for example `./mvnw`). |
| `LookupTools(names...)` | Batch lookup for multiple tools. |
| `RequireTools(names...)` | Returns a typed error when required tools are missing. |
| `PrependPATH` / `AppendPATH` / `PATHContains` | Cross-platform `PATH` mutation and detection helpers. |

#### Interactive/TUI helpers

| API | Description |
|-----|-------------|
| `DetectInteractive()` | Detects TTY mode (`full` / `limited` / `none`), `AZD_NO_PROMPT`, CI, and known agent environments. |
| `InteractiveInfo.CanPrompt()` | Safe prompt gate (`stdin/stdout tty`, not no-prompt, not CI). Agent detection is informational and does not disable prompts in an interactive terminal. |
| `InteractiveInfo.CanColorize()` | Color output gate honoring `FORCE_COLOR` and `NO_COLOR`. |

#### Atomic file helpers

| API | Description |
|-----|-------------|
| `WriteFileAtomic(path, data, perm)` | Writes via temp-file + atomic rename, with Windows rename retry behavior. |
| `CopyFileAtomic(src, dst, perm)` | Atomic copy via `WriteFileAtomic`. |
| `BackupFile(path, suffix)` | Creates an atomic backup file (`.bak` by default). |
| `EnsureDir(dir, perm)` | Convenience wrapper around `os.MkdirAll` with extension-prefixed errors. |

---

## Error handling

### LocalError

```go
type LocalError struct {
    Message    string
    Code       string
    Category   LocalErrorCategory
    CauseTypes []string
    Suggestion string
}
```

Represents an error originating within the extension. The `Suggestion` field
provides actionable guidance displayed to the user. `CauseTypes` contains
bounded diagnostic labels for unexpected fallback errors; it is extension-
provided input and does not determine the error classification. The host
normalizes these values at both gRPC boundaries by removing generic wrappers,
duplicates, unsafe names, and values beyond the 16-item limit. For telemetry,
the host records these labels only as case-insensitive hashes in
`error.extension.cause_types`; they are never added to the reflected
`error.chain.types` or used as `error.type`.

`CauseTypes` transport is available only in the
`azd.extensions.v1beta.ExtensionError` contract. The stable
`azdext.WrapError` helper uses the frozen `v1` contract and does not serialize
this preview field.

### ServiceError

```go
type ServiceError struct {
    Message     string
    ErrorCode   string
    StatusCode  int
    ServiceName string
    Suggestion  string
}
```

Represents an error from an Azure service call.

### ToolError

```go
type ToolError struct {
    Message    string
    Err        error
    ToolName   string
    Kind       ToolErrorKind
    ExitCode   *int
    Suggestion string
    Links      []errorhandler.ErrorLink
}
```

Represents a failure from an external tool or subprocess. `Kind` is either
`ToolErrorKindMissing` when the tool was not found or `ToolErrorKindFailed`
when the tool ran and returned an error. `ExitCode` is populated only for a
failed invocation that returned a process exit code. For telemetry, the host
normalizes `ToolName` by taking the basename from either POSIX or Windows
paths, removing the executable extension, and lowercasing it. Only 1-64 ASCII
characters matching `[a-z0-9_-]` are accepted; invalid or oversized values
are recorded as `other`. This normalization does not change the displayed
error.

Structured tool metadata transport is available only through
`azd.extensions.v1beta.ExtensionError`. The frozen `v1` contract preserves
the tool origin, message, suggestion, and links, but not the preview tool
detail.

### LocalErrorCategory

```go
type LocalErrorCategory string

const (
    LocalErrorCategoryValidation    LocalErrorCategory = "validation"
    LocalErrorCategoryAuth          LocalErrorCategory = "auth"
    LocalErrorCategoryDependency    LocalErrorCategory = "dependency"
    LocalErrorCategoryCompatibility LocalErrorCategory = "compatibility"
    LocalErrorCategoryUser          LocalErrorCategory = "user"
    LocalErrorCategoryInternal      LocalErrorCategory = "internal"
    LocalErrorCategoryLocal         LocalErrorCategory = "local"
)
```

Error categories enable structured telemetry classification and targeted error
guidance. Use `WrapError(err)` to convert a `LocalError`, `ServiceError`, or
`ToolError` to the gRPC `ExtensionError` proto for reporting.

`WrapError` produces the stable `v1` message. Extensions using the preview
`cause_types` or `tool_error` fields must construct and send the generated
`v1beta.ExtensionError` through the `v1beta.ExtensionService` client.

---

## See also

- [Extension Framework](./extension-framework.md) — Landing page for focused extension guides.
- [gRPC Services Reference](./extension-grpc-services.md) — Host service operations, messages, and examples.
- [Extension Migration Guide](./extension-migration-guide.md) — Migrate from pre-#6856 patterns to new SDK helpers.
- [Extension End-to-End Walkthrough](./extension-e2e-walkthrough.md) — Build a complete extension from scratch.
- [Custom Language Frameworks](./custom-language-frameworks.md) — Implement custom language framework providers.
- [Extension Style Guide](./extensions-style-guide.md) — Design guidelines and best practices.
