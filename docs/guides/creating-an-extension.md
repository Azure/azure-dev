<!-- cspell:ignore waza evals -->

# Creating an extension

This guide covers how to create, build, and publish an Azure Developer CLI extension using Go. For Microsoft-authored extensions, use the Go version declared in the [repository's `go.mod`](../../cli/azd/go.mod), which the `--internal` scaffold matches. The `azd x init` command also offers extension templates for .NET (C#), Python, and JavaScript.

## Design before implementation

Start with the [extension-versus-core decision framework](../../cli/azd/docs/style-guidelines/guiding-principles.md#choose-between-core-and-an-extension), the authoritative home for choosing a boundary, reusing the extension host, and designing composable public APIs. Record your proposal using its [design and PR review checklist](../../cli/azd/docs/style-guidelines/guiding-principles.md#design-and-pr-review-checklist) before implementation.

Use the [extensions style guide](../../cli/azd/docs/extensions/extensions-style-guide.md) to plan commands, flags, help, and errors. Read [contract versioning](../../cli/azd/docs/extensions/contract-versioning.md) before choosing APIs for calling azd, and identify the published software development kit (SDK) and minimum azd version your extension needs.

You can develop a community-authored or organization-internal extension in your own repository. Microsoft-authored extension development happens in `Azure/azure-dev`; the repository directory and CI instructions below apply to that work. The [root contribution guide](../../CONTRIBUTING.md) routes repository contributors to build, test, submission, and agent guidance.

## Overview

This guide is the getting-started path. For a complete worked example that builds an extension with custom commands, an MCP server, and lifecycle event handlers, follow the [extension end-to-end walkthrough](../../cli/azd/docs/extensions/extension-e2e-walkthrough.md). For how the framework works, see the [extension framework architecture](../architecture/extension-framework.md).

azd extensions use a gRPC-based framework to add functionality. The extension framework is [generally available (GA)](https://devblogs.microsoft.com/azure-sdk/azd-extension-framework-ga/); individual extensions you create may still be experimental or pre-release until you publish a stable version. Extensions can provide:

- **Custom commands** — Expose new command groups and commands to azd
- **Lifecycle events** — Subscribe to project and service lifecycle events (pre/post provision, deploy, etc.)
- **MCP server** — Provide Model Context Protocol tools for AI agents
- **Framework service providers** — Add build/restore support for new languages
- **Service target providers** — Add deployment support for new Azure hosting targets
- **Provisioning providers** — Add custom infrastructure provisioning support
- **Infrastructure generation providers (beta)** — Export source files through `azd infra generate`, independently of provisioning
- **Metadata** — Provide metadata about commands and capabilities

## Prerequisites

- A fork of the [azure-dev](https://github.com/Azure/azure-dev) repository for Microsoft-authored extension contributions
- The `azd` Developer Extension installed (`azd extension install microsoft.azd.extensions`)

## Getting started

### 1. Create the extension

For a community-authored or organization-internal extension, run the scaffold from the directory where you want to create the extension:

```bash
mkdir -p "my-extensions"
cd "my-extensions"
azd x init
```

For a Microsoft-authored extension, run the internal scaffold from the root of your `Azure/azure-dev` checkout:

```bash
azd x init --internal
```

Follow the prompts to provide an extension ID, name, namespace, and capabilities. Select Go for the community or organization-internal scaffold; the internal scaffold also asks for code owners. For example, with the ID `my.extension`, the first command creates `my.extension` under the current directory, while the internal scaffold creates it under `cli/azd/extensions/` and adds repository CI and ownership files.

The scaffold builds, packages, publishes to a local extension source, and installs the extension. For the community-authored or organization-internal example, change into the generated directory:

```bash
cd "my.extension"
```

For the Microsoft-authored example, change into the generated directory from the repository root:

```bash
cd "cli/azd/extensions/my.extension"
```

<a id="2-define-extensionyaml"></a>

### 2. Review extension.yaml

Edit the generated `extension.yaml` manifest to reflect your extension's metadata and capabilities. Keep the other generated fields, including `requiredAzdVersion`, and update the minimum version if your extension needs newer host APIs.

### 3. Implement the extension

Implement the required interfaces for your declared capabilities. See [capabilities and providers](../../cli/azd/docs/extensions/extension-capabilities.md) for registration guidance, the [SDK service target interface](../../cli/azd/docs/extensions/extension-sdk-reference.md#servicetargetprovider-interface) for current service target method signatures, and the [gRPC services reference](../../cli/azd/docs/extensions/extension-grpc-services.md) for host services your extension can call.

If your extension creates role assignments, use the stable [`Account().GetCurrentPrincipal`](../../cli/azd/docs/extensions/extension-grpc-services.md#getcurrentprincipal) method with the target subscription ID and request types from `azdext` or `contracts/v1`. The host resolves the resource-tenant object ID and principal type without returning an access token. Pin the published azd SDK to v1.36.0 or later and set `requiredAzdVersion: ">=1.36.0"` before replacing an existing lookup. The equivalent beta API is deprecated.

Extensions that resolve local Foundry configuration `$ref` files should use [`foundry.ResolveFileRefs`](../../cli/azd/pkg/foundry/includes.go). Each referenced file must contain exactly one YAML or JSON object; additional documents, trailing content, arrays, and scalars are rejected. Resolution retains YAML value types, aliases, and sibling overlays. Pass only the selected configuration when unrelated references should remain unopened. Extensions must consume an SDK release containing this validation before their binaries enforce it.

The generated Go scaffold currently pins SDK v1.30.0 and uses the frozen legacy bridge. Before using the stable `v1` APIs described here, upgrade its `github.com/azure/azure-dev/cli/azd` dependency to a published SDK v1.34.1 or later that contains the APIs you need, run `go mod tidy`, and run `azd x build` to rebuild and reinstall. Keep `requiredAzdVersion` at `>=1.34.1` or raise it for APIs that need a newer host. With the updated SDK, `EventManager` uses stable `v1`.
Go extensions can return structured messages from service
`predeploy`/`postdeploy` handlers with
`ExtensionHost.WithServiceEventResponseHandler` (azd 1.40.0 or later). See
[contract versioning](../../cli/azd/docs/extensions/contract-versioning.md)
for compatibility and the deprecated beta route.

For infrastructure generation, declare `infra-generation-provider` in both
`capabilities` and the corresponding `providers[].type`, and register an
`azdext.BetaInfraGenerationProvider` with `ExtensionHost.WithBetaInfraGenerationProvider`.
Core includes `InfraGenerateOptions` in generation requests. Write source files
inside `Generate`, honoring `InfraGenerateOptions.force`, and return the
replacement provider entry after all writes succeed. Leave
project configuration unchanged: core validates and saves the returned provider,
path, module, and configuration while preserving hooks and dependency edges.
See the [SDK reference](../../cli/azd/docs/extensions/extension-sdk-reference.md#infrastructure-generation-beta)
for the beta contract and host/version requirements.

For an add provider, declare `add-provider` in `capabilities` without adding a
`providers` entry. In your `listen` command, register items on the SDK host
before calling `Run`:

```go
// Import v1beta from github.com/azure/azure-dev/cli/azd/pkg/azdext/contracts/v1beta.
host.WithBetaAddProvider("Data", []*v1beta.AddItem{
    {Id: "storage", DisplayName: "Storage account"},
}, func(ctx context.Context, itemID string) error {
    return addStorage(ctx, itemID)
})
return host.Run(ctx)
```

This registers the [beta protocol](../../cli/azd/docs/extensions/extension-sdk-reference.md#add-providers-beta).
[`azd add` command routing](https://github.com/Azure/azure-dev/pull/11014) is separate.

### 4. Build

```bash
# Using the developer extension
azd x build

# Or build directly
go build
```

<a id="5-register-in-the-main-extension-registry"></a>
<a id="6-publish-to-the-dev-registry-first-recommended"></a>

### 5. Publish and share

Choose the publishing path for your extension:

- **Microsoft-authored:** Submit to the azd dev registry first. Once the extension is stable and meets the quality bar, submit it to the main registry.
- **Community-authored or organization-internal:** Host your own registry for now, or use a self-contained bundle for private distribution. For registry-backed publishing with publicly downloadable GitHub release assets, follow the [publishing workflow](../../cli/azd/docs/extensions/extension-developer-workflow.md#publishing-workflow) to package and release your extension. Create a registry file containing `{"schemaVersion":"1.0","extensions":[]}`, then replace the workflow's final command with `azd x publish --repo owner/repo --registry "<path-to-registry.json>"`. Host the updated file and provide its file path or URL to your users. See [extension sources](../../cli/azd/docs/extensions/extension-resolution-and-versioning.md#extension-sources) for source formats and registration.

  The GitHub publishing path downloads release assets without GitHub credentials, even when `gh` is logged in. For private distribution, create a [self-contained bundle](../../cli/azd/docs/extensions/extension-resolution-and-versioning.md#self-contained-bundles) with `azd x pack --bundle`, share the `.zip` through an access-controlled channel, and have recipients install a local copy with `azd extension install "<path-to-bundle.zip>"`. Updating a bundle-installed extension requires installing a newer bundle.

#### Microsoft-authored extensions: dev registry

For Microsoft-authored extensions, publish to the **dev (experimental) registry** first to gather feedback:

1. Add your extension entry to `cli/azd/extensions/registry.dev.json` in a PR to the [azure-dev](https://github.com/Azure/azure-dev) repository.
2. Your entry must pass schema validation (CI checks this automatically) and include all required metadata — `id`, `namespace`, `displayName`, `versions` with artifacts and SHA256/SHA512 checksums.
3. Users can then install your extension by adding the dev source and installing from it:

   ```bash
   azd extension source add -n dev -t url -l "https://aka.ms/azd/extensions/registry/dev"
   azd extension install my.extension --source dev
   ```

4. Once your extension is stable and meets the quality bar, submit a follow-up PR to add it to `cli/azd/extensions/registry.json`. Users who installed from the dev registry can be automatically promoted to the main registry on `azd extension update` when the [promotion conditions](../../cli/azd/docs/extensions/extension-resolution-and-versioning.md#update-and-devmain-promotion) are met.

> [!NOTE]
> Extensions in the dev registry have no stability guarantees, are unsigned, and are not covered by Azure support. This is expected and appropriate for pre-release testing. See the [Dev/Experimental Extension Registry](../../cli/azd/docs/extensions/extension-resolution-and-versioning.md#devexperimental-extension-registry) guide for full details.

#### Microsoft-authored extensions: main registry

When your extension is stable and ready for production use, add an entry to `cli/azd/extensions/registry.json` with version, capabilities, and download URLs.

`ext-registry-ci` validates `requiredAzdVersion` for added or modified versions in both registries against [the latest published azd version](https://aka.ms/azure-dev/versions/cli/latest). This endpoint is updated by the core release pipeline's final `PublishVersionTxt` stage. Extension binaries may be published earlier, but registry updates must wait for core publishing to finish. Rerun the workflow once publishing completes.

<a id="first-party-user-contract-review"></a>

## Microsoft-authored extension user contract review

The PR reviewer applies the
[`extension-user-contract-review` skill](../../.github/skills/extension-user-contract-review/SKILL.md)
through `azd-code-reviewer` for additions or removals of commands, positional parameters, flags, and YAML schema
components. Behavior-only changes such as defaults, validation, prompts, output, and runtime semantics remain part
of normal code review and do not receive experiences-spec tracking comments. This replaces the standalone extension
user-contract review workflow; the checks run when the PR reviewer runs, not as a separate Actions job.

Each distinct in-scope addition or removal gets an inline thread requesting a link to its approved experiences spec
PR. Reply in that finding's thread with the spec link, even when the change is intentional. The reviewer reuses
links provided by the PR author or repository collaborators in that same thread and avoids repeating existing
findings, including those posted by the former workflow.

Comments for additions and modifications use RIGHT-side new-file line numbers. Deletion-only changes, including
removed commands or entire files, use LEFT-side deleted lines with old-file line numbers. The reviewer preserves
the side and coordinates in its returned comments; a host that cannot publish LEFT-side comments receives an
explicit blocked status rather than a comment on unrelated surviving code.

Repository-wide and extension-specific reviewer instructions require this pass before the general review lenses,
including on fork PRs. The skill accounts for every changed extension file and audits that findings survive triage.
The review summary reports completion with inspected-file, new-comment, and existing-thread counts, or an explicit
blocked status when evidence or output capacity is missing. These are instructions to the reviewing agent, not a
deterministic merge gate: they cannot force a host to invoke review or guarantee that a model detects every change.

The skill includes a [behavioral evaluation suite](../../.github/skills/extension-user-contract-review/evals/eval.yaml)
that invokes the parent reviewer and checks the returned inline comments. From the repository root, run
`waza check .github/skills/extension-user-contract-review` for static readiness and
`waza run .github/skills/extension-user-contract-review/evals/eval.yaml` for real-agent cases.
The latter requires Copilot authentication and consumes model usage; it does not post GitHub comments.

<a id="first-party-ci-builds"></a>

## Microsoft-authored extension CI builds

Microsoft-authored extensions built with the repository's shared script use a thin `ci-build.ps1` wrapper in the extension directory. The wrapper calls [`cli/azd/extensions/scripts/ci-build.ps1`](../../cli/azd/extensions/scripts/ci-build.ps1), which owns the common build flags, target policy, coverage, record builds, and error handling. The Microsoft-authored extension generation template creates the wrapper. Keep the shared script in the checkout when building an extension.

Run the script from the extension directory with an explicit output filename:

```powershell
./ci-build.ps1 -OutputFileName bin/my-extension-linux-amd64 -Version 0.1.0 -SourceVersion abc123
```

The default version comes from the extension's own `version.txt`. Wrappers pass the actual linker packages through `-VersionPackages`, use `-VersionOnly` when commit and build-date fields do not exist, and retain any required version-output format or native argument mode. Document non-obvious exceptions beside the affected code and test them.

The scripts resolve the effective target through `go env GOOS GOARCH`. Linux amd64 builds disable cgo to avoid inheriting the build agent's GLIBC requirement, as addressed by [Azure/azure-dev#10393](https://github.com/Azure/azure-dev/pull/10393). ARM64 and non-Linux builds preserve the caller's cgo settings, including the macOS ARM64 pipeline's `CGO_ENABLED=1`. The scripts restore cgo environment state after building and leave `GOEXPERIMENT` unchanged.

`-CodeCoverageEnabled` adds coverage instrumentation. `-BuildRecordMode` builds both the production binary and a second binary with the `record` tag. Record filenames add `-record` on Linux/macOS or insert `-record` before `.exe` on Windows. Coverage applies to both binaries when both switches are supplied. Release jobs build a separate binary without either switch.

From the repository root, run the build-contract tests:

```powershell
Invoke-Pester -Path ./eng/scripts/Test-ExtensionBuildScripts.Tests.ps1 -CI
```

The tests check each wrapper's native argument boundaries, metadata, switch forwarding, and failure propagation. The full build-policy matrix runs once against the shared script. Changes to the shared script trigger all extension release pipelines; include its path in both `trigger` and `pr` filters when adding a pipeline. Real native and cross-build jobs still need to validate dependency compatibility and artifact startup. These repository CI scripts are not required for extensions developed outside `azure-dev`.

## Command-level lifecycle follow-up

Beta project `post*` handlers can contribute next-step guidance to the
parent command's human-readable completion message. Use the preview
`EventsBeta()` client to subscribe and receive an invocation ID, then call
`CommandResult().SetFollowUp` while processing that invocation.

For published extensions using this preview API, set `requiredAzdVersion`
to `>=1.35.0` for the current release line. See the
[SDK reference](../../cli/azd/docs/extensions/extension-sdk-reference.md#project-lifecycle-follow-up)
for host compatibility, subscription errors, and how contributions from
multiple handlers and workflow steps are resolved.

## Extension design guidelines

- **Extend existing command categories** — Use verb-first structure (e.g., `azd add <resource>`)
- **Reuse parameter patterns** — Use established flags like `--subscription`, `--name`, `--type`
- **Integrate with help** — Make your extension discoverable through `azd help`
- **Error handling** — Use `ServiceError` for Azure API errors and `LocalError` for client-side errors
- **Telemetry** — Follow the [extension telemetry guide](../../cli/azd/docs/extensions/extension-telemetry.md);
  Microsoft-authored extension `ReportUsage` attributes must be declared and classified in
  `cli/azd/extensions/telemetry/fields.go`
- **Deployment preview** — To support `azd deploy --preview`, register the host with
  `WithServiceTargetPreview` and implement `azdext.ServiceTargetPreviewProvider`
  using stable `azdext.ServiceConfig` and `azdext.ServiceDeployPreviewResult`.
  This [stable v1 contract](../../cli/azd/docs/extensions/extension-capabilities.md#deployment-preview)
  targets host and SDK 1.37.0. Once published, pin SDK v1.37.0 or later and set
  `requiredAzdVersion: ">=1.37.0"`. Deprecated beta APIs remain supported.
  A preview runs on a fresh provider without `Initialize` and must not build,
  deploy, or persist deployment state.

## Detailed reference

Commands that do not need the selected azd environment can emit
`"launch": {"noAzdEnvironment": true}` on their command metadata. These launch
settings are per-command, not inherited; they skip loading the selected azd
environment, resolving its Key Vault references, and injecting its variables.
Inherited parent-process environment variables and azd launch/protocol variables
are still passed, and explicit Environment gRPC calls are unaffected. Omitting
`launch` or setting `noAzdEnvironment` to `false` preserves the default behavior. Require
azd 1.37.0 or later when relying on this behavior. See
[command launch settings](../../cli/azd/docs/extensions/extension-sdk-reference.md#command-launch-settings).

Use `Project().AddService` for complete service creation or replacement.
For updates, prefer service-specific setters for the fields your extension
owns, leaving unknown fields host-side. The host preserves unrelated raw YAML,
including empty mappings, literal templates, and large integers. Explicitly
send an empty section when `env: {}` is required. A sequence of RPCs is not
transactional. See
[service configuration persistence](../architecture/extension-framework.md#service-configuration-persistence).

Treat failed mutating RPCs as uncertain unless the host confirms completion.
For `Project.AddService`, use the optional
[save-failure acknowledgment](../architecture/extension-framework.md#project-service-save-acknowledgment),
the read-only beta `GetAddServiceCapabilities` RPC, a fresh typed operation ID,
and local ownership checks before compensating local edits. Only an explicit
unsupported response or `Unimplemented` from the capability RPC selects the stable
host path. Never retry a failed mutating RPC on another channel. Unacknowledged failures
require retention and explicit inspection guidance rather than status-code-based
rollback; do not trust custom metadata/trailers as a substitute for the typed API.
The acknowledgment covers completed pre-save rejections only on host builds
that implement that behavior. It proves that the operation cannot write later;
it does not replace a root-file comparison or ownership checks.

For comprehensive extension development documentation, see:

- [Extension Framework](../../cli/azd/docs/extensions/extension-framework.md) — Landing page for focused extension guides
- [Extension End-to-End Walkthrough](../../cli/azd/docs/extensions/extension-e2e-walkthrough.md) — Complete worked example
- [Custom Language Frameworks](../../cli/azd/docs/extensions/custom-language-frameworks.md) — Adding language/framework support
- [Extensions Style Guide](../../cli/azd/docs/extensions/extensions-style-guide.md) — Design guidelines and best practices
