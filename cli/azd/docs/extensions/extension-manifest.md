# Extension manifest reference

[Extension documentation](extension-framework.md) | [Architecture overview](../../../../docs/architecture/extension-framework.md)

Every extension describes itself in an `extension.yaml` manifest. This page lists the schema properties and capabilities you can declare, with examples for dependencies, extension packs, providers, MCP servers, and platform-specific settings.

## Extension manifest

Each extension must declare an `extension.yaml` file that describes the metadata for the extension and the capabilities that it supports. This metadata is used within the extension registry to provide details to developers when searching for and installing extensions.

A [JSON schema](../../extensions/extension.schema.json) is available to support authoring extension manifests.

### Schema properties

**Required Properties:**
- `id`: Unique identifier for the extension
- `version`: Semantic version following MAJOR.MINOR.PATCH format
- `displayName`: Human-readable name of the extension
- `description`: Detailed description of the extension

Each manifest must include either `capabilities` or `dependencies`. Extension packs may omit `capabilities`
when they declare `dependencies` instead and have no executable.

**Optional Properties:**
- `namespace`: Command namespace for grouping extension commands
- `entryPoint`: Executable or script that serves as the entry point
- `capabilities`: Array of extension capabilities (see below)
- `usage`: Instructions on how to use the extension
- `examples`: Array of usage examples with name, description, and usage
- `tags`: Keywords for categorization and filtering
- `dependencies`: Other extensions this extension depends on
- `providers`: List of providers this extension registers
- `platforms`: Platform-specific metadata
- `mcp`: Model Context Protocol server configuration
- `requiredAzdVersion`: Semver constraint on the azd CLI version required to use this extension (e.g. `>= 1.24.0`, `^1.23.4`, `< 2.0.0`). When set, azd filters out incompatible versions during install/upgrade and warns when the latest version cannot be used.

### Extension capabilities

Extensions can declare the following capabilities in their manifest:

- **`custom-commands`**: Expose new command groups and commands to azd
- **`lifecycle-events`**: Subscribe to azd project and service lifecycle events
- **`mcp-server`**: Provide Model Context Protocol tools for AI agents
- **`service-target-provider`**: Provide custom service deployment targets
- **`framework-service-provider`**: Provide custom language frameworks and build systems
- **`provisioning-provider`**: Provide a custom infrastructure provisioning experience (alternative to Bicep / Terraform)
- **`infra-generation-provider` (beta)**: [Write infrastructure sources and return a replacement infrastructure entry](extension-capabilities.md#infrastructure-generation-providers-infra-generation-provider-beta) for azd to validate and save
- **`add-provider` (beta)**: [Advertise extension-provided add items](extension-capabilities.md#add-providers-add-provider-beta) over the beta protocol
- **`validation-provider`**: Contribute validation checks to azd's provision validation and future validation pipelines
- **`metadata`**: Provide comprehensive metadata about commands and configuration schemas

Telemetry is not a capability. Internal telemetry is currently available to
Microsoft-built extensions in this repository after a privacy review and
publication to the official `azd` registry. Those extensions can call the
stable telemetry gRPC service using request and response types from
`pkg/azdext` or `pkg/azdext/contracts/v1`, and events are recorded when the configured source
matches the verified official `azd` registry name, type, and normalized URL —
see [Extension Telemetry](./extension-telemetry.md). Published versions that
depend on the stable service should set `requiredAzdVersion: ">=1.36.0"`
and consume the published azd SDK v1.36.0 or later.

### Complete extension manifest example

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/Azure/azure-dev/refs/heads/main/cli/azd/extensions/extension.schema.json

id: microsoft.azd.demo
namespace: demo
displayName: Demo Extension
description: This extension provides examples of the azd extension framework.
usage: azd demo <command> [options]
version: 0.1.0
entryPoint: demo

capabilities:
  - custom-commands
  - lifecycle-events
  - service-target-provider
  - framework-service-provider
  - validation-provider
  - mcp-server
  - metadata

examples:
  - name: context
    description: Displays the current azd project & environment context.
    usage: azd demo context
  - name: prompt
    description: Display prompt capabilities.
    usage: azd demo prompt
  - name: deploy-vm
    description: Deploy application to virtual machine using custom service target.
    usage: azd demo deploy-vm

tags:
  - demo
  - example
  - development

dependencies:
  - id: microsoft.azd.core
    version: "^1.0.0"

providers:
  - name: demo-vm
    type: service-target
    description: Custom VM deployment target for demonstration purposes
  - name: rust-framework
    type: framework-service
    description: Custom Rust language framework support

platforms:
  windows:
    executable: demo.exe
  linux:
    executable: demo
  darwin:
    executable: demo

mcp:
  serve:
    args: ["mcp", "serve"]
    env: ["DEMO_CONFIG=production"]
```

### Extension dependencies

Extensions can declare dependencies on other extensions using the `dependencies` array:

```yaml
dependencies:
  - id: microsoft.azd.ai.builder
    version: "^1.2.0"
  - id: contoso.custom.tools
    version: "~2.1.0"
```

Dependencies support semantic versioning constraints:
- `^1.0.0`: Compatible with version 1.x.x
- `~1.2.0`: Compatible with version 1.2.x
- `>=1.0.0 <2.0.0`: Range specification

azd installs or upgrades to the highest published version that satisfies the dependency constraint.
Pre-release versions follow standard semver constraint rules: a constraint must include a pre-release comparator to match pre-release versions.
For example, `>=0.1.0` does not match `0.1.31-preview`; use `>=0.1.0-0` or a pre-release range such as `~0.1.0-preview` when preview versions should be eligible.

### Extension packs

An extension pack is an extension manifest that groups related extensions so users can install them with one command. Packs declare `dependencies` but do not provide an executable, command namespace, or runtime capabilities of their own. Use a pack when you want to publish a curated set of extensions, such as a product family or scenario bundle, without asking users to install each extension separately.

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/Azure/azure-dev/refs/heads/main/cli/azd/extensions/extension.schema.json

id: contoso.ai
displayName: Contoso AI Extension Pack
description: Installs the Contoso AI azd extensions.
version: 0.1.0

dependencies:
  - id: contoso.ai.agents
    version: "~0.1.0-preview"
  - id: contoso.ai.models
    version: "~0.1.0-preview"
```

Pack manifests must include at least one dependency. They may omit `capabilities`, `namespace`, `entryPoint`, `usage`, and `examples` when the pack has no commands of its own. Installing a pack installs its dependencies recursively from the same extension source as the pack. Dependency versions in the manifest support semver constraints, but command-line `--version` values for `azd extension install` and `azd extension update` are exact versions.

Updating a pack updates the pack and, by default, reconciles installed dependencies to the highest published versions that satisfy the pack's declared dependency constraints. This dependency reconciliation still runs when the pack itself is already current, because an unchanged pack can point to a dependency range with newer matching versions. Users can disable automatic dependency updates with `azd extension update <pack-id> --no-dependency-updates`.

Uninstalling a pack also removes its unused dependency installs after confirmation. Explicit and shared installations stay. See [uninstall flow](./extension-resolution-and-versioning.md#uninstall-flow) for ownership, confirmation, and protection rules.

### Provider registration

When your extension provides custom service targets or framework services, declare them in the `providers` section:

```yaml
providers:
  - name: azure-vm
    type: service-target
    description: Deploy applications to Azure Virtual Machines
  - name: go-gin
    type: framework-service
    description: Support for Go applications using the Gin framework
```

This metadata helps azd understand what providers your extension offers and enables proper capability validation.

### Model Context Protocol (MCP) configuration

For extensions that provide AI agent tools, configure the MCP server:

```yaml
capabilities:
  - mcp-server

mcp:
  serve:
    args: ["mcp", "serve"]
    env:
      - "API_KEY=${API_KEY}"
      - "LOG_LEVEL=info"
```

The `mcp.serve.args` specifies the command arguments to start your MCP server, while `env` sets additional environment variables.

### Platform-specific configuration

Extensions can provide platform-specific metadata for different operating systems:

```yaml
platforms:
  windows:
    executable: myext.exe
    installScript: install.ps1
  linux:
    executable: myext
    installScript: install.sh
  darwin:
    executable: myext
    installScript: install.sh
```

### Basic extension manifest example

Here's a simple extension manifest for getting started:

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/Azure/azure-dev/refs/heads/main/cli/azd/extensions/extension.schema.json

id: microsoft.azd.demo
namespace: demo
displayName: Demo Extension
description: This extension provides examples of the azd extension framework.
usage: azd demo <command> [options]
version: 0.1.0
capabilities:
  - custom-commands
  - lifecycle-events
examples:
  - name: context
    description: Displays the current `azd` project & environment context.
    usage: azd demo context
  - name: prompt
    description: Display prompt capabilities.
    usage: azd demo prompt
```

The following is an example of an [extension manifest](../../extensions/microsoft.azd.demo/extension.yaml).

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/Azure/azure-dev/refs/heads/main/cli/azd/extensions/extension.schema.json

id: microsoft.azd.demo
namespace: demo
displayName: Demo Extension
description: This extension provides examples of the azd extension framework.
usage: azd demo <command> [options]
version: 0.6.0
language: go
capabilities:
  - custom-commands
  - lifecycle-events
  - mcp-server
  - service-target-provider
  - framework-service-provider
  - metadata
providers:
  - name: demo
    type: service-target
    description: Deploys application components to demo
examples:
  - name: context
    description: Displays the current `azd` project & environment context.
    usage: azd demo context
  - name: prompt
    description: Display prompt capabilities.
    usage: azd demo prompt
```
