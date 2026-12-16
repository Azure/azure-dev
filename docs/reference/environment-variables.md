# Environment Variables

Summary of commonly used environment variables that configure Azure Developer CLI behavior. These can be set in your shell or CI/CD pipeline.

> [!IMPORTANT]
> The canonical reference is [cli/azd/docs/environment/environment-variables.md](../../cli/azd/docs/environment/environment-variables.md).
> It covers the variables that core azd reads, with accepted values and full behavior. This page is a curated summary;
> when the two differ, the canonical reference wins. Add new variables there first, and add them here only when they are
> useful to most readers. Document extension-only variables in the extension's own documentation.

## Feature Flags

| Variable | Description |
|---|---|
| `AZD_ALPHA_ENABLE_<NAME>` | Enable a specific alpha feature; uppercase its ID and replace dots with underscores (for example, `aks.helm` becomes `AZD_ALPHA_ENABLE_AKS_HELM`) |

## Configuration

| Variable | Description |
|---|---|
| `AZD_CONFIG_DIR` | Override the default user configuration directory |
| `AZURE_DEV_COLLECT_TELEMETRY` | Set to `no` to disable telemetry collection |
| `AGENCY_SESSION_ID` | Set by Agency. A non-empty value adds the fixed `agency` telemetry modifier without replacing agent attribution or changing prompting. The session ID is not emitted. See the [canonical reference](../../cli/azd/docs/environment/environment-variables.md#telemetry--tracing). |
| `OTEL_RESOURCE_ATTRIBUTES` | Read by the OpenTelemetry SDK but not supported for customizing azd telemetry; its values are not included in resources exported by azd |
| `OTEL_SERVICE_NAME` | Does not override the exported azd service name, which is always `azd` |

## Behavior

| Variable | Description |
|---|---|
| `AZD_PLATFORM_TYPE` | Process-environment fallback used only when neither `azure.yaml` nor user config supplies a `platform` section. Supports `devcenter` or `default`; unsupported values warn and fall back to `default`. |
| `AZD_DEMO_MODE` | When set, hides PII (e.g., subscription IDs) in output |
| `AZD_FORCE_TTY` | Force terminal detection mode (`true` forces TTY mode, `false` forces non-TTY mode) |
| `AZD_IN_CLOUDSHELL` | Indicates azd is running in Azure Cloud Shell |
| `AZD_SKIP_UPDATE_CHECK` | Skip the periodic update availability check |
| `AZD_DEBUG_LOG` | Enable debug file logging |

## Tool Path Overrides

Override the path to external tools that azd invokes:

| Variable | Description |
|---|---|
| `AZD_BICEP_TOOL_PATH` | Path to the Bicep CLI binary |
| `AZD_GH_TOOL_PATH` | Path to the GitHub CLI binary |
| `AZD_PACK_TOOL_PATH` | Path to the Cloud Native Buildpacks (`pack`) binary |

## GitHub Repository Access

Used by `azd init --template` when checking GitHub repository metadata before cloning:

| Variable | Description |
|---|---|
| `GH_TOKEN` / `GITHUB_TOKEN` | Authenticate repository metadata requests to `github.com` and GitHub Enterprise Cloud `*.ghe.com` hosts |
| `GH_HOST` / `GITHUB_SERVER_URL` | Identify a GitHub Enterprise host for repository metadata checks |
| `GH_ENTERPRISE_TOKEN` / `GITHUB_ENTERPRISE_TOKEN` | Authenticate repository metadata requests to a recognized GitHub Enterprise Server host |

## Build Configuration

| Variable | Description |
|---|---|
| `AZD_BUILDER_IMAGE` | Builder image for Dockerfile-less container builds |

## Provisioning

| Variable | Description |
|---|---|
| `AZD_DEPLOYMENT_ID_FILE` | Absolute path to a file where `azd` writes ARM deployment resource IDs in NDJSON format (one JSON line per layer) during Bicep provisioning. The file is truncated at the start of each run; each layer appends `{"deploymentId":"...","layer":"<name>"}`. Enables external tooling (e.g., VS Code extension) to track all in-flight deployments without scraping console output. See [cli/azd/docs/environment/environment-variables.md](../../cli/azd/docs/environment/environment-variables.md) for the full contract. |

## IDE Integration

Set by IDE hosts (VS Code, Visual Studio) when spawning azd as a subprocess. Users do not set these manually.

| Variable | Description |
|---|---|
| `AZD_AUTH_ENDPOINT` | Authentication endpoint URL set by IDE hosts for integrated authentication. Supports `https://host:port`, `unix:/path/to/socket`, and Windows named pipes as `npipe:<pipe-name>`, `npipe://./pipe/<pipe-name>`, or `npipe:////./pipe/<pipe-name>`. Named-pipe owners and ACLs are validated; the Windows default read-only Everyone/Anonymous ACEs are accepted, but broader access is refused. |
| `AZD_AUTH_KEY` | Authentication key set by IDE hosts for integrated authentication. Required for all schemes (`https:`, `unix:`, `npipe:`). |
| `AZD_AUTH_CERT` | Optional authentication certificate/TLS trust configuration set by IDE hosts. When set, the endpoint must use `https:` and `azd` pins the connection to this certificate. Must NOT be set for `unix:` / `npipe:`. |

For details on the external authentication protocol, see [cli/azd/docs/integrations/external-authentication.md](../../cli/azd/docs/integrations/external-authentication.md).

## See Also

For the canonical reference with full implementation details, see [cli/azd/docs/environment/environment-variables.md](../../cli/azd/docs/environment/environment-variables.md).
